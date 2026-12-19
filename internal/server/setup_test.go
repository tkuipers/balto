package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"balto/internal/kind"
	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/pgtest"
	"balto/internal/repo"
	"balto/internal/server"
	"balto/internal/toy"
)

// standIn is code without containers: solutions and tests are toys, and the rest
// does what a test tells it to. Its trunk is a real repository.
type standIn struct {
	toy.Kind
	repos *repo.Store

	mu      sync.Mutex
	proof   func(recipe json.RawMessage) (problem, failing string) // nil: every recipe works
	inspect func() (string, error)                                 // nil: nothing is wrong
	inputs  map[string]string                                      // a fingerprint for some commits
	hold    atomic.Bool                                            // pushes are blocked, as by a user's changes
	landing atomic.Int32                                           // landings going on now
	most    atomic.Int32                                           // the most that ever went on at once
	pushed  []string                                               // the pieces that landed, in order
	dir     string                                                 // the user's repository
	real    atomic.Bool                                            // landings are real commits on its trunk
}

func (k *standIn) Late() bool { return true }

func (k *standIn) Inspect(context.Context, kind.Ground, json.RawMessage) (string, error) {
	k.mu.Lock()
	f := k.inspect
	k.mu.Unlock()
	if f == nil {
		return "", nil
	}
	return f()
}

func (k *standIn) CheckRecipe(raw json.RawMessage) error {
	if !json.Valid(raw) || len(raw) == 0 {
		return fmt.Errorf("not a recipe")
	}
	return nil
}

func (k *standIn) Prove(_ context.Context, _ int64, _ string, recipe json.RawMessage) (string, string, error) {
	k.mu.Lock()
	f := k.proof
	k.mu.Unlock()
	if f == nil {
		return "", "", nil
	}
	problem, failing := f(recipe)
	return problem, failing, nil
}

func (k *standIn) Inputs(_ context.Context, _ int64, commit string, _ json.RawMessage) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if v, ok := k.inputs[commit]; ok {
		return v, nil
	}
	return "first", nil
}

func (k *standIn) Rebase(ctx context.Context, g kind.Ground, solution json.RawMessage) (kind.Ground, json.RawMessage, string, error) {
	if n := k.landing.Add(1); n > k.most.Load() {
		k.most.Store(n)
	}
	time.Sleep(20 * time.Millisecond) // so that another landing has time to start, if it could
	head, err := k.repos.Again(ctx, g.Project)
	g.Base = head
	return g, solution, "", err
}

func (k *standIn) Commit(_ context.Context, g kind.Ground, _ json.RawMessage, _ []json.RawMessage, message string) (string, error) {
	if k.real.Load() {
		return git(k.dir, "commit-tree", g.Base+"^{tree}", "-p", g.Base, "-m", message)
	}
	return strings.Fields(message[strings.Index(message, "Piece "):])[1], nil
}

func (k *standIn) Push(_ context.Context, _ int64, commit string) (string, string, error) {
	defer k.landing.Add(-1)
	if k.hold.Load() {
		return kind.Blocked, "held by the test", nil
	}
	if k.real.Load() {
		if _, err := git(k.dir, "update-ref", "refs/heads/main", commit); err != nil {
			return "", "", err
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.pushed = append(k.pushed, commit)
	return kind.Pushed, "", nil
}

func (k *standIn) Landed(_ context.Context, _ int64, commit string) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Contains(k.pushed, commit), nil
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=User", "GIT_AUTHOR_EMAIL=u@u", "GIT_COMMITTER_NAME=User", "GIT_COMMITTER_EMAIL=u@u")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// codeRig is a rig with one project of code, worked on by the stand-in.
type codeRig struct {
	*rig
	k    *standIn
	dir  string // the user's repository
	work string // a worker's session
}

func newCodeRig(t *testing.T) *codeRig {
	together(t)
	db, _ := pgtest.DB(t)
	c := &codeRig{rig: &rig{T: t, db: db, clock: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}, dir: t.TempDir()}
	c.k = &standIn{repos: &repo.Store{Dir: filepath.Join(t.TempDir(), "repos")}, inputs: map[string]string{}, dir: c.dir}
	c.Server = server.New(db, server.Config{Now: func() time.Time { return c.clock }, Repos: c.k.repos, Kinds: map[string]kind.Kind{"code": c.k}})
	gitIn(t, c.dir, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(c.dir, "README"), []byte("hello\n"), 0o644)
	gitIn(t, c.dir, "add", "-A")
	gitIn(t, c.dir, "commit", "-qm", "first")
	_, err := c.AddProject(ctx, server.ProjectRequest{Name: "p", Repo: c.dir})
	c.ok(err)
	token, err := c.AddWorker(ctx, "w")
	c.ok(err)
	c.work, err = c.Connect(ctx, token, server.Protocol, []m.Model{cheapA, strongB}, server.Can{Kind: "code"})
	c.ok(err)
	return c
}

// commit adds a commit to the user's repository, and lets the server see it.
func (c *codeRig) commit(name string) string {
	head := c.commitUnseen(name)
	c.ok(c.Fetch(ctx))
	return head
}

// commitUnseen adds a commit that the server has not fetched yet.
func (c *codeRig) commitUnseen(name string) string {
	os.WriteFile(filepath.Join(c.dir, name), []byte(name), 0o644)
	gitIn(c.T, c.dir, "add", "-A")
	gitIn(c.T, c.dir, "commit", "-qm", name)
	return gitIn(c.T, c.dir, "rev-parse", "HEAD")
}

// jobs does every job on offer, and runs no tests.
func (c *codeRig) jobs() {
	c.Helper()
	jobs, err := c.Claim(ctx, c.work, 20)
	c.ok(err)
	for _, j := range jobs {
		c.do(c.work, j, "")
	}
	c.clock = c.clock.Add(20 * time.Second)
}

// until does every job and test run until done says so.
func (c *codeRig) until(done func() bool) {
	c.Helper()
	for range 80 {
		if done() {
			return
		}
		c.jobs()
		c.tests()
	}
	st, _ := c.Status(ctx)
	var b strings.Builder
	for _, l := range st.Pieces {
		fmt.Fprintf(&b, "\n%d %s %v %v %s: %s", l.Piece, l.State, l.Working, l.Waiting, l.Reason, c.events(l.Piece))
	}
	c.Fatal("it did not happen:", b.String())
}

func (c *codeRig) piece(id int64) server.PieceDetail {
	c.Helper()
	d, err := c.Piece(ctx, id)
	c.ok(err)
	return d
}

func (c *codeRig) setups() []server.PieceLine {
	st, err := c.Status(ctx)
	c.ok(err)
	return slices.DeleteFunc(st.Pieces, func(l server.PieceLine) bool {
		return !strings.Contains(l.Title, "built and tested") || l.State == m.Accepted
	})
}

// Work waits for the project's recipe, which is worked out while the user still
// talks to the planner, and starts once the server has proved it.
func TestWorkWaitsForSetup(t *testing.T) {
	c := newCodeRig(t)
	c.open(server.OpenRequest{Project: "p", Spec: &spec})
	setups := c.setups()
	if len(setups) != 1 || setups[0].State != m.Vetting || setups[0].Status != "planning" {
		t.Fatalf("%+v", setups)
	}
	setup := setups[0].Piece
	c.jobs() // the code is checked first
	jobs, err := c.Claim(ctx, c.work, 20)
	c.ok(err)
	if !slices.ContainsFunc(jobs, func(j server.Job) bool { return j.Duty == m.Setup }) {
		t.Fatalf("no setup job while the run is planned: %v", jobs)
	}
	for _, j := range jobs {
		c.do(c.work, j, "")
	}
	if c.state(setup) != m.Proving {
		t.Fatal(c.state(setup))
	}
	// Signed off before the recipe is proved: the goal waits for it.
	c.ok(c.SignOff(ctx, "p", 1))
	for range 5 {
		c.jobs()
	}
	goals := slices.DeleteFunc(c.goals(), func(l server.PieceLine) bool { return l.Piece == setup })
	if len(goals) != 1 {
		st, _ := c.Status(ctx)
		t.Fatalf("%+v %s", st.Pieces, c.events(2))
	}
	goal := goals[0].Piece
	if c.state(goal) != m.Designing || len(c.piece(goal).After) != 1 || c.piece(goal).After[0] != setup {
		t.Fatalf("%s %+v", c.state(goal), c.piece(goal).After)
	}
	if jobs, err := c.Claim(ctx, c.work, 20); err != nil || len(jobs) != 0 {
		t.Fatalf("work started before the recipe was proved: %v %v", jobs, err)
	}
	c.tests()
	if c.state(setup) != m.Accepted {
		t.Fatal(c.state(setup))
	}
	jobs, err = c.Claim(ctx, c.work, 20)
	c.ok(err)
	if len(jobs) != 1 || jobs[0].Duty != m.Design {
		t.Fatalf("the work did not start once the recipe was proved: %v", jobs)
	}
	c.do(c.work, jobs[0], "")
	c.until(func() bool { return c.state(goal) == m.Accepted })
	if d := c.piece(goal); len(d.Failed) != 0 || d.RunStatus != "finished" {
		t.Fatalf("%+v", d)
	}
	if len(c.setups()) != 0 {
		t.Fatal("another setup for a project that has a recipe")
	}
}

// Accepting a recipe has a check of its own, which reads the stored rows afresh.
func TestSetupFinalCheck(t *testing.T) {
	c := newCodeRig(t)
	c.start(spec)
	setup := c.setups()[0].Piece
	c.jobs() // the code is checked
	c.jobs() // the recipe is handed in, and is not proved yet
	c.ok(c.db.Tx(ctx, "proved?", func(tx pgx.Tx) error {
		p, err := engine.Lock(ctx, tx, setup, true)
		if err != nil {
			return err
		}
		return engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.RecipeProved}}, c.clock)
	}))
	d := c.piece(setup)
	if d.State != m.Stuck || !strings.Contains(d.History[len(d.History)-1].Reason, "has not proved the recipe") {
		t.Fatalf("%s %+v", d.State, d.History[len(d.History)-1])
	}
}

// A recipe that the server cannot prove goes back, with the reason, and uses an attempt.
func TestRecipeRefused(t *testing.T) {
	c := newCodeRig(t)
	refusals := 0
	c.k.proof = func(json.RawMessage) (string, string) {
		if refusals++; refusals == 1 {
			return "the canary's failing test passes", ""
		}
		return "", ""
	}
	_, goal := c.start(spec)
	setup := c.setups()[0].Piece
	c.until(func() bool { return c.state(setup) == m.Accepted })
	d := c.piece(setup)
	if d.Failed[m.Preparer] != 1 || !strings.Contains(c.events(setup), "recipe_refused") {
		t.Fatalf("%v %s", d.Failed, c.events(setup))
	}
	if !slices.ContainsFunc(d.History, func(t server.Transition) bool { return strings.Contains(t.Reason, "canary's failing test passes") }) {
		t.Fatal("the reason was not kept")
	}
	c.until(func() bool { return c.state(goal) == m.Accepted })
}

// A project whose own tests fail is reported as that, and nobody is charged.
func TestBrokenProjectChargesNobody(t *testing.T) {
	c := newCodeRig(t)
	c.k.proof = func(json.RawMessage) (string, string) { return "", "the tests fail: TestOld" }
	_, goal := c.start(spec)
	setup := c.setups()[0].Piece
	recipe := map[string]any{"recipe": map[string]any{"test_all": "x"}}
	c.jobs() // the code is checked

	// Without saying so, the agent is charged: perhaps it is the recipe that is wrong.
	j := c.claim(c.work)[m.Setup]
	if a := c.tool(c.work, j, "submit_recipe", recipe); !a.OK {
		t.Fatal(a.Error)
	}
	c.tests()
	if d := c.piece(setup); d.State != m.Preparing || d.Failed[m.Preparer] != 1 {
		t.Fatalf("%s %v", d.State, d.Failed)
	}
	recipe["failing"] = "TestOld fails on main"
	j = c.claim(c.work)[m.Setup]
	if a := c.tool(c.work, j, "submit_recipe", recipe); !a.OK {
		t.Fatal(a.Error)
	}
	c.tests()
	d := c.piece(setup)
	if d.State != m.Stuck || d.Failed[m.Preparer] != 1 {
		t.Fatalf("%s %v", d.State, d.Failed)
	}
	needs, err := c.Needs(ctx)
	c.ok(err)
	if len(needs) != 1 || !strings.Contains(needs[0].What, "fails its own checks or tests") || !strings.Contains(needs[0].What, fmt.Sprintf("piece %d waits", goal)) {
		t.Fatalf("%+v", needs)
	}
	// The user mends it, and lets it try again.
	c.k.mu.Lock()
	c.k.proof = nil
	c.k.mu.Unlock()
	c.ok(c.Retry(ctx, setup, "fixed TestOld"))
	c.until(func() bool { return c.state(goal) == m.Accepted })
}

// reachLanding works on a goal until it waits to land.
func (c *codeRig) reachLanding(goals ...int64) {
	c.Helper()
	c.until(func() bool {
		for _, g := range goals {
			if c.state(g) != m.Landing {
				return false
			}
		}
		return true
	})
}

// Changed inputs, or a trunk that fails its own tests, lead to a new setup, which
// the landing waits for. Nobody is charged for either.
func TestLandingWaitsForNewSetup(t *testing.T) {
	together(t) // or everything after it waits for these
	for _, why := range []string{"inputs", "trunk", "image"} {
		t.Run(why, func(t *testing.T) {
			c := newCodeRig(t)
			_, goal := c.start(spec)
			c.k.hold.Store(true)
			c.reachLanding(goal)
			if why == "inputs" {
				head := c.commit("lock")
				c.k.mu.Lock()
				c.k.inputs[head] = "second"
				c.k.mu.Unlock()
			} else {
				fails := true
				c.k.mu.Lock()
				c.k.inspect = func() (string, error) {
					switch {
					case fails && why == "trunk":
						return "", &kind.ProjectFault{Detail: "TestOld fails"}
					case fails:
						return "", &kind.RecipeFault{Detail: "the base image is gone"}
					}
					return "", nil
				}
				c.k.proof = func(json.RawMessage) (string, string) {
					fails = false // the user mended it meanwhile
					return "", ""
				}
				c.k.mu.Unlock()
			}
			c.k.hold.Store(false)
			c.clock = c.clock.Add(time.Minute)
			c.tests()
			setups := c.setups()
			if len(setups) != 1 || c.state(goal) != m.Landing {
				t.Fatalf("%+v %s", setups, c.state(goal))
			}
			needs, err := c.Needs(ctx)
			c.ok(err)
			if !slices.ContainsFunc(needs, func(n server.Need) bool { return n.Piece == goal && strings.Contains(n.What, "waits to land") }) {
				t.Fatalf("nothing says why it waits: %+v", needs)
			}
			c.tests()
			if c.state(goal) != m.Landing {
				t.Fatal("landed before the new recipe was proved")
			}
			c.until(func() bool { return c.state(goal) == m.Accepted })
			if d := c.piece(goal); len(d.Failed) != 0 {
				t.Fatalf("somebody was charged: %v", d.Failed)
			}
		})
	}
}

// A feature that breaks an existing test passes its own tests, and is sent back at landing.
func TestLandingRunsEveryTest(t *testing.T) {
	c := newCodeRig(t)
	_, goal := c.start(spec)
	c.k.hold.Store(true)
	c.reachLanding(goal)
	once := true
	c.k.mu.Lock()
	c.k.inspect = func() (string, error) {
		if once {
			once = false
			return "the tests fail:\nTestHello: got Hello Ann", nil
		}
		return "", nil
	}
	c.k.mu.Unlock()
	c.k.hold.Store(false)
	c.clock = c.clock.Add(time.Minute)
	c.until(func() bool { return c.state(goal) == m.Accepted })
	d := c.piece(goal)
	if d.Failed[m.Impl] != 1 || !slices.ContainsFunc(d.History, func(t server.Transition) bool {
		return t.Event == string(m.LandingFailed) && strings.Contains(t.Reason, "TestHello: got Hello Ann")
	}) {
		t.Fatalf("%v %s", d.Failed, c.events(goal))
	}
}

// Landings of one project never run at once, and land in the order they were ready.
func TestLandingsOneAtATime(t *testing.T) {
	c := newCodeRig(t)
	_, first := c.start(spec)
	_, second := c.start(spec)
	c.k.hold.Store(true)
	c.reachLanding(first, second)
	c.k.hold.Store(false)
	c.k.landing.Store(0)
	c.k.most.Store(0)
	c.clock = c.clock.Add(time.Minute)
	for range 20 {
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				_, err := c.TestStep(ctx)
				c.ok(err)
			})
		}
		wg.Wait()
		if c.state(first) == m.Accepted && c.state(second) == m.Accepted {
			break
		}
		c.clock = c.clock.Add(time.Minute)
	}
	if c.k.most.Load() != 1 || !slices.Equal(c.k.pushed, []string{fmt.Sprint(first), fmt.Sprint(second)}) {
		t.Fatalf("at most %d at once; landed %v", c.k.most.Load(), c.k.pushed)
	}
}
