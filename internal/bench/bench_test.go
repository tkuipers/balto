package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"balto/internal/box"
	"balto/internal/client"
	"balto/internal/engine"
	"balto/internal/gocode"
	"balto/internal/kind"
	m "balto/internal/machine"
	"balto/internal/pgtest"
	"balto/internal/repo"
	"balto/internal/server"
	"balto/internal/store"
	"balto/internal/worker"
)

type object = map[string]any

func TestMain(t *testing.M) {
	engine.FirstDelay = 10 * time.Millisecond
	os.Exit(t.Run())
}

// practice is a small repository, as the user would have it.
type practice struct {
	*testing.T
	dir string
}

func newPractice(t *testing.T) *practice {
	pgtest.NeedsDocker(t)
	p := &practice{t, t.TempDir()}
	p.write("go.mod", "module example.com/greet\n\ngo 1.26\n")
	p.write("greet.go", "// Package greet says hello.\npackage greet\n\n// Hello greets somebody.\nfunc Hello(name string) string { return \"Hello, \" + name }\n")
	p.write("greet_test.go", "package greet\n\nimport \"testing\"\n\nfunc TestHello(t *testing.T) {\n\tif got := Hello(\"Ann\"); got != \"Hello, Ann\" {\n\t\tt.Fatal(got)\n\t}\n}\n\nfunc TestAlreadyBroken(t *testing.T) { t.Fatal(\"this has been failing for years\") }\n")
	p.git("init", "-q", "-b", "main")
	p.commit("first")
	return p
}

func (p *practice) write(name, body string) {
	p.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, name), []byte(body), 0o644); err != nil {
		p.Fatal(err)
	}
}

func (p *practice) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(p.dir, name))
	return string(b)
}

func (p *practice) git(args ...string) string {
	p.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = p.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=User", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=User", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		p.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func (p *practice) commit(message string) {
	p.Helper()
	p.git("add", "-A")
	p.git("commit", "-qm", message)
}

// script is an agent that follows a program instead of a model. do may take over
// any job; it returns false to have it done properly.
type script struct {
	t     *testing.T
	dir   string
	owner string
	do    func(c *caller, j server.Job) bool
	mu    sync.Mutex
	jobs  []string
}

func (s *script) Can() []server.Can { return []server.Can{{Kind: "go"}} }

func (s *script) Run(ctx context.Context, j server.Job, env worker.Env) (used server.Used, err error) {
	s.mu.Lock()
	s.jobs = append(s.jobs, fmt.Sprintf("%s#%d", j.Duty, j.Try))
	s.mu.Unlock()
	dir := filepath.Join(s.dir, fmt.Sprint(j.Attempt))
	b, err := Open(ctx, dir, s.owner, j, env)
	if err != nil {
		if ctx.Err() == nil {
			s.t.Errorf("%s: %v", j.Duty, err)
		}
		return used, err
	}
	defer b.Close()
	c := &caller{s.t, ctx, b}
	if s.do == nil || !s.do(c, j) {
		c.properly(j)
	}
	return used, ctx.Err()
}

type caller struct {
	t   *testing.T
	ctx context.Context
	*Bench
}

func (c *caller) try(tool string, args any) (string, bool) {
	b, _ := json.Marshal(args)
	text, bad := c.Call(c.ctx, tool, b)
	return text, !bad
}

func (c *caller) ok(tool string, args any) string {
	text, ok := c.try(tool, args)
	if !ok && c.ctx.Err() == nil && !strings.Contains(text, "this job is over") {
		c.t.Errorf("%s was refused: %s", tool, text)
	}
	return text
}

func (c *caller) no(tool string, args any, want string) {
	if text, ok := c.try(tool, args); ok || !strings.Contains(text, want) {
		c.t.Errorf("%s should be refused with %q: %s", tool, want, text)
	}
}

func (c *caller) write(name, body string) { c.ok("write_file", object{"path": name, "body": body}) }

const (
	emptyShout = "package greet\n\n// Shout greets somebody in capitals. Without a name it returns HELLO!\nfunc Shout(name string) string { return \"\" }\n"
	goodShout  = "package greet\n\nimport \"strings\"\n\n// Shout greets somebody in capitals. Without a name it returns HELLO!\nfunc Shout(name string) string {\n\tif name == \"\" {\n\t\treturn \"HELLO!\"\n\t}\n\treturn strings.ToUpper(Hello(name)) + \"!\"\n}\n"
)

func goTest(name, in, want string) string {
	return fmt.Sprintf("package greet\n\nimport \"testing\"\n\nfunc %s(t *testing.T) {\n\tif got := Shout(%q); got != %q {\n\t\tt.Fatalf(\"got %%q\", got)\n\t}\n}\n", name, in, want)
}

var spec = server.Spec{Title: "Shout a greeting", Requirements: []server.Requirement{
	{Text: "Shout(name) returns the greeting in capitals with an exclamation mark, such as HELLO, ANN!"},
	{Text: "Shout of an empty name returns HELLO!"},
	{Text: "The code is easy to read", Judged: true},
}}

func (c *caller) properly(j server.Job) {
	c.ok("get_piece", object{})
	pass := object{"pass": true}
	switch j.Duty {
	case m.Design:
		c.write("shout.go", emptyShout)
		c.ok("submit_plan", object{"interface": "func Shout(name string) string // in shout.go", "approach": "use Hello", "constraints": "leave Hello alone"})
	case m.PlanReview:
		c.ok("submit_plan_review", pass)
	case m.Tests:
		c.write("shout_test.go", goTest("TestShout", "Ann", "HELLO, ANN!"))
		c.write("shout_hidden_test.go", goTest("TestShoutEmpty", "", "HELLO!"))
		c.ok("submit_tests", object{"tests": []object{{"requirement": 1, "kind": "example", "file": "shout_test.go", "test": "TestShout"}}})
		c.ok("submit_tests", object{"tests": []object{{"requirement": 2, "kind": "hidden", "file": "shout_hidden_test.go", "test": "TestShoutEmpty"}}, "done": true})
	case m.CheckTests:
		c.ok("submit_test_check", object{"set_aside": []object{}})
	case m.Build:
		c.write("shout.go", goodShout)
		c.ok("submit_result", object{})
	case m.WrongAnswers:
		c.breakIt(1, "strings.ToUpper(Hello(name))", "strings.ToUpper(Hello(name)+\" \")", "Ann", "HELLO, ANN!")
		c.breakIt(2, "\"HELLO!\"", "\"HELLO, !\"", "", "HELLO!")
		c.ok("submit_wrong_answers", object{})
	case m.Ruling:
		var rulings []object
		for _, t := range c.view.Tests {
			rulings = append(rulings, object{"test": t.ID, "fault": "impl", "quote": "returns HELLO!", "reason": "the spec says so"})
		}
		c.ok("submit_ruling", object{"rulings": rulings})
	case m.Audit:
		// The same names as QA's tests, which must not get in each other's way.
		c.write("shout_test.go", goTest("TestShout", "Bob", "HELLO, BOB!"))
		c.write("more_test.go", goTest("TestShoutEmpty", "", "HELLO!"))
		var mine struct{ Tests []int64 }
		json.Unmarshal([]byte(c.ok("submit_tests", object{"tests": []object{{"requirement": 1, "file": "shout_test.go", "test": "TestShout"}, {"requirement": 2, "file": "more_test.go", "test": "TestShoutEmpty"}}})), &mine)
		v := c.solution()
		var closes []object
		for _, o := range v.Objections {
			closes = append(closes, object{"objection": o.ID, "evidence": "read it again"})
		}
		if len(mine.Tests) == 2 {
			c.ok("submit_verdict", object{"pass": true, "closes": closes, "evidence": []object{{"requirement": 1, "tests": mine.Tests[:1]},
				{"requirement": 2, "tests": mine.Tests[1:]}, {"requirement": 3, "judgement": "it is short"}}})
		}
	case m.Judge, m.CheckDescription:
		c.ok("submit_verdict", object{"pass": true, "reason": "it is short"})
	case m.Describe:
		c.ok("submit_description", object{"summary": "Greets in capitals.", "body": "Shout returns a greeting in capitals."})
	}
}

// solution waits until the auditor's own tests have been run.
func (c *caller) solution() (v server.SolutionView) {
	for c.ctx.Err() == nil {
		text := c.ok("get_solution", object{})
		v = server.SolutionView{}
		var raw struct {
			Running    bool               `json:"own_tests_running"`
			OwnTests   []server.OwnTest   `json:"own_tests"`
			Objections []server.Objection `json:"open_objections"`
		}
		json.Unmarshal([]byte(text), &raw)
		if v.OwnTests, v.Objections = raw.OwnTests, raw.Objections; !raw.Running {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	return
}

func (c *caller) breakIt(requirement int, old, new, in, want string) {
	c.write("proof_test.go", goTest("TestProof", in, want))
	c.ok("edit_file", object{"path": "shout.go", "old": old, "new": new})
	c.ok("submit_break", object{"requirement": requirement, "why": "it is wrong", "proof_file": "proof_test.go", "proof_test": "TestProof"})
}

// shop is a server with one worker, working on a practice repository.
type shop struct {
	*practice
	now   atomic.Pointer[server.Server]
	agent *script
	piece int64
}

func open(t *testing.T, do func(c *caller, j server.Job) bool) *shop { return openCrashing(t, do, nil) }

// openCrashing opens a shop whose server crashes where hook says so, and starts again.
func openCrashing(t *testing.T, do func(c *caller, j server.Job) bool, hook func(stage, name string) error) *shop {
	ctx := context.Background()
	p := newPractice(t)
	first, url := pgtest.DB(t)
	first.Close()
	owner := "bench-test-" + strings.ToLower(filepath.Base(p.dir)) + strings.ReplaceAll(t.Name(), "/", "-")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	h := &shop{practice: p, agent: &script{t: t, dir: t.TempDir(), owner: owner, do: do}}
	repoDir, testDir := filepath.Join(t.TempDir(), "repos"), filepath.Join(t.TempDir(), "testing")
	again := make(chan struct{}, 1)
	begin := func() (stop func()) {
		db, err := store.Open(ctx, url)
		must(err)
		for err = db.BecomeServer(ctx); errors.Is(err, store.ErrAnotherServer); err = db.BecomeServer(ctx) {
			time.Sleep(time.Millisecond)
		}
		must(err)
		if hook != nil {
			db.Hook = func(stage, name string) error {
				err := hook(stage, name)
				if err != nil {
					again <- struct{}{}
				}
				return err
			}
		}
		repos := &repo.Store{Dir: repoDir}
		s := server.New(db, server.Config{Repos: repos, Retry: 500 * time.Millisecond, RunLease: time.Hour, LandingRepeats: 2,
			Kinds: map[string]kind.Kind{"go": &gocode.Kind{Repos: repos, Owner: owner, Dir: testDir}}})
		must(s.Recover(ctx))
		must(s.Fetch(ctx))
		h.now.Store(s)
		run, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Go(func() { s.Loop(run, 100*time.Millisecond, 50*time.Millisecond) })
		return func() { cancel(); wg.Wait(); db.Close() }
	}
	stop := begin()
	s := h.now.Load()
	_, err := s.AddProject(ctx, server.ProjectRequest{Name: "greet", Repo: p.dir})
	must(err)
	token, err := s.AddWorker(ctx, "w")
	must(err)
	_, h.piece, err = s.StartRun(ctx, "greet", spec)
	must(err)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.now.Load().WorkerHandler().ServeHTTP(w, r) }))
	run, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-run.Done():
				stop()
				return
			case <-again:
				stop()
				stop = begin()
			}
		}
	})
	w := &worker.Worker{Client: &client.Client{Base: ts.URL, Token: token, HTTP: ts.Client()}, Adapter: h.agent, Slots: 4, Poll: 50 * time.Millisecond,
		Models: []m.Model{{Name: "big", Family: "x", Strength: m.Strong}, {Name: "small", Family: "x", Strength: m.Cheap}}}
	done := make(chan struct{})
	go func() { w.Run(run); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		wg.Wait()
		ts.Close()
		box.Clean(ctx, owner)
	})
	return h
}

func (h *shop) wait(states ...m.State) server.PieceDetail {
	h.Helper()
	for end := time.Now().Add(6 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		d, err := h.now.Load().Piece(context.Background(), h.piece)
		if errors.Is(err, store.ErrCrashed) {
			continue
		} else if err != nil {
			h.Fatal(err)
		}
		for _, s := range append(states, m.Stuck) {
			if d.State == s {
				return d
			}
		}
		if time.Now().After(end) {
			h.Fatalf("still %s: %s", d.State, history(d))
		}
	}
}

func history(d server.PieceDetail) string {
	var b strings.Builder
	for _, t := range d.History {
		fmt.Fprintf(&b, "%s", t.Event)
		if t.Charged != "" {
			fmt.Fprintf(&b, "(%s: %s)", t.Charged, t.Reason)
		}
		b.WriteString(" ")
	}
	return b.String()
}

func TestAllTheWay(t *testing.T) {
	h := open(t, nil)
	d := h.wait(m.Accepted)
	if d.State != m.Accepted || len(d.Failed) != 0 {
		t.Fatalf("%s %v %s", d.State, d.Failed, history(d))
	}
	// The user's own folder has the work and the example test, and nothing that was hidden.
	if h.read("shout.go") != goodShout || !strings.Contains(h.read("shout_test.go"), "HELLO, ANN!") || h.read("shout_hidden_test.go") != "" || h.read("more_test.go") != "" {
		t.Fatal(h.git("ls-files"))
	}
	if h.git("status", "--porcelain") != "" || h.git("rev-parse", "HEAD") != d.Commit {
		t.Fatalf("%q %s %s", h.git("status", "--porcelain"), h.git("rev-parse", "HEAD"), d.Commit)
	}
	if log := h.git("log", "-1", "--format=%an|%s|%G?|%b"); log != "Balto|Shout a greeting|N|Piece 1 of run 1." {
		t.Fatal(log)
	}
}

// Everybody makes mistakes, and the user keeps working in the same repository.
func TestGoingWrong(t *testing.T) {
	var h *shop
	moved := sync.OnceFunc(func() { // in the middle of it all, the user commits something
		h.practice.write("notes.txt", "mine\n")
		h.commit("notes")
	})
	ready := make(chan struct{})
	h = open(t, func(c *caller, j server.Job) bool {
		<-ready
		switch {
		case j.Duty == m.Design:
			c.no("submit_plan", object{"interface": "", "approach": ""}, "needs an interface")
			c.write("shout.go", "package greet\n\nfunc Shout(name string) string { return 1 }\n")
			c.no("submit_plan", object{"interface": "i", "approach": "a"}, "go build fails")
			c.write("go.mod", "module other\n")
			c.no("submit_plan", object{"interface": "i", "approach": "a"}, "go.mod cannot be changed")
			c.write("go.mod", "module example.com/greet\n\ngo 1.26\n")
		case j.Duty == m.Tests && j.Try == 1:
			c.no("write_file", object{"path": "greet.go", "body": "x"}, "you write tests")
			c.no("edit_file", object{"path": "greet_test.go", "old": "Ann", "new": "Bob"}, "already part of the project")
			c.write("a_test.go", "package greet\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {\n\tif Hello(\"x\") == \"\" {\n\t\tt.Fatal()\n\t}\n}\n")
			old := object{"requirement": 1, "kind": "hidden", "file": "a_test.go", "test": "TestOld"}
			c.no("submit_tests", object{"tests": []object{old}}, "already passes")
			c.write("b_test.go", "package greet\n\nimport \"testing\"\n\nfunc TestNew(t *testing.T) { Whisper() }\n")
			c.no("submit_tests", object{"tests": []object{{"requirement": 1, "kind": "hidden", "file": "b_test.go", "test": "TestNew"}}}, "Whisper")
			c.ok("remove_file", object{"path": "b_test.go"})
			// Weak: nothing here notices when the empty name goes wrong.
			c.write("weak_test.go", "package greet\n\nimport \"testing\"\n\nfunc TestWeak(t *testing.T) {\n\tif Shout(\"\") == \"\" {\n\t\tt.Fatal(\"nothing\")\n\t}\n}\n")
			c.write("shout_test.go", goTest("TestShout", "Ann", "HELLO, ANN!"))
			old["stays_true"] = true
			c.ok("submit_tests", object{"done": true, "tests": []object{old, {"requirement": 1, "kind": "example", "file": "shout_test.go", "test": "TestShout"},
				{"requirement": 2, "kind": "hidden", "file": "weak_test.go", "test": "TestWeak"}}})
			return true
		case j.Duty == m.Build && j.Try == 1:
			if text := c.ok("get_piece", object{}); strings.Contains(text, "TestWeak") || strings.Contains(text, "a_test.go") {
				c.t.Error("impl can see a hidden test")
			}
			c.no("submit_result", object{}, "not built anything")
			return true // and gives up
		case j.Duty == m.Build && j.Try == 2: // it breaks what worked before
			c.write("shout.go", goodShout)
			c.ok("edit_file", object{"path": "greet.go", "old": "Hello, ", "new": "Hello "})
			c.ok("submit_result", object{})
			return true
		case j.Duty == m.Build && j.Try == 3:
			if text := c.ok("get_piece", object{}); !strings.Contains(text, "TestHello") || strings.Contains(text, "TestAlreadyBroken") {
				c.t.Errorf("impl was not told what it broke: %s", text)
			}
			c.write("shout.go", strings.Replace(goodShout, "\tif", "    if", 1))
			c.no("submit_result", object{}, "gofmt")
		case j.Duty == m.WrongAnswers && j.Try == 1:
			c.write("proof_test.go", goTest("TestProof", "", "HELLO!"))
			proof := object{"requirement": 2, "why": "w", "proof_file": "proof_test.go", "proof_test": "TestProof"}
			c.no("submit_break", proof, "have not changed anything")
			c.ok("edit_file", object{"path": "shout.go", "old": "// Shout greets", "new": "// Shout welcomes"})
			c.no("submit_break", proof, "does not show that anything is broken")
			c.ok("edit_file", object{"path": "shout.go", "old": "// Shout welcomes", "new": "// Shout greets"})
			c.no("submit_wrong_answers", object{}, "nothing to hand in")
		case j.Duty == m.Describe:
			moved()
		}
		return false
	})
	close(ready)
	d := h.wait(m.Accepted)
	if d.State != m.Accepted {
		t.Fatalf("%s: %s", d.State, history(d))
	}
	if d.Failed[m.QA] != 1 || !strings.Contains(history(d), "requirement 2 is broken") || !strings.Contains(history(d), "TestHello") {
		t.Fatalf("%v %s", d.Failed, history(d))
	}
	if h.read("notes.txt") != "mine\n" || h.read("shout.go") != goodShout || h.git("log", "--format=%s") != "Shout a greeting\nnotes\nfirst" {
		t.Fatalf("the user's commit did not survive: %s", h.git("log", "--format=%s"))
	}
}

// Work that no longer fits goes back to the builder, and never over what the user has not committed.
func TestLandingWaitsForUser(t *testing.T) {
	var h *shop
	ready := make(chan struct{})
	meddle := sync.OnceFunc(func() {
		h.practice.write("shout.go", "package greet\n\n// Whisper is the user's.\nfunc Whisper() {}\n")
		h.commit("the same file")
	})
	dirty := sync.OnceFunc(func() { h.practice.write("greet.go", h.read("greet.go")+"\n// not committed\n") })
	h = open(t, func(c *caller, j server.Job) bool {
		<-ready
		if j.Duty == m.Describe && j.Try == 1 {
			meddle()
		}
		if j.Duty == m.Design && j.Try == 2 {
			c.write("loud.go", emptyShout)
			c.ok("submit_plan", object{"interface": "func Shout(name string) string // in loud.go", "approach": "a"})
			return true
		}
		if j.Duty == m.Build && h.read("shout.go") != "" {
			c.write("loud.go", goodShout)
			c.ok("submit_result", object{})
			return true
		}
		if j.Duty == m.WrongAnswers && h.read("shout.go") != "" {
			for i, x := range []struct{ old, new, in, want string }{{"+ \"!\"", "+ \"?\"", "Ann", "HELLO, ANN!"}, {"\"HELLO!\"", "\"HELLO\"", "", "HELLO!"}} {
				c.write("proof_test.go", goTest("TestProof", x.in, x.want))
				c.ok("edit_file", object{"path": "loud.go", "old": x.old, "new": x.new})
				c.ok("submit_break", object{"requirement": i + 1, "why": "w", "proof_file": "proof_test.go", "proof_test": "TestProof"})
			}
			c.ok("submit_wrong_answers", object{})
			return true
		}
		if j.Duty == m.Describe && j.Try == 2 {
			dirty()
		}
		return false
	})
	close(ready)
	for end := time.Now().Add(6 * time.Minute); ; time.Sleep(200 * time.Millisecond) {
		n, err := h.now.Load().Needs(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(n) == 1 && strings.Contains(n[0].What, "cannot land") {
			break
		}
		if time.Now().After(end) {
			d, _ := h.now.Load().Piece(context.Background(), h.piece)
			t.Fatalf("%+v %s %s", n, d.State, history(d))
		}
	}
	if !strings.Contains(h.read("greet.go"), "// not committed") || h.read("loud.go") != "" {
		t.Fatal("something was done to a folder with uncommitted changes")
	}
	h.git("checkout", "-q", "greet.go")
	d := h.wait(m.Accepted)
	if d.State != m.Accepted || len(d.Failed) != 0 || !strings.Contains(history(d), "conflict") {
		t.Fatalf("%s %v %s", d.State, d.Failed, history(d))
	}
	if h.read("loud.go") != goodShout || !strings.Contains(h.read("shout.go"), "Whisper") {
		t.Fatal(h.git("log", "--stat"))
	}
}

// However the server dies around a push, the work lands exactly once.
func TestCrashWhileLanding(t *testing.T) {
	for _, at := range []string{"before landing recorded", "after landing recorded", "before test done landing", "after test done landing"} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()
			var crashed atomic.Bool
			h := openCrashing(t, nil, func(stage, name string) error {
				if stage+" "+name == at && !crashed.Swap(true) {
					return errors.New("crash")
				}
				return nil
			})
			d := h.wait(m.Accepted)
			if d.State != m.Accepted || len(d.Failed) != 0 || !crashed.Load() {
				t.Fatalf("%s %v crashed: %v; %s", d.State, d.Failed, crashed.Load(), history(d))
			}
			if log := h.git("log", "--format=%s"); log != "Shout a greeting\nfirst" || h.git("rev-parse", "HEAD") != d.Commit {
				t.Fatalf("%q, and the record says %s", log, d.Commit)
			}
		})
	}
}

// A goal split in two lands as three commits, in order, and the project builds after each.
func TestSplitLandsInOrder(t *testing.T) {
	const loud = "package greet\n\nimport \"strings\"\n\n// Shout greets somebody in capitals. Without a name it returns HELLO!\nfunc Shout(name string) string { return strings.ToUpper(Hello(name)) + \"!\" }\n"
	h := open(t, func(c *caller, j server.Job) bool {
		v := c.view
		switch {
		case v.Spec.Title == spec.Title && j.Duty == m.Design && !v.Finishing:
			c.ok("get_piece", object{})
			c.ok("submit_split", object{"reason": "two people want it at once", "finish": "check that it reads well",
				"pieces": []object{
					{"title": "Shout a name", "requirements": []object{{"text": spec.Requirements[0].Text}}},
					{"title": "Shout no name", "requirements": []object{{"text": spec.Requirements[1].Text}}, "after": []int{1}}},
				"cover": []object{{"requirement": 1, "pieces": []int{1}}, {"requirement": 2, "pieces": []int{2}}, {"requirement": 3, "finish": true}}})
		case v.Spec.Title == spec.Title && j.Duty == m.Design:
			if len(v.Pieces) != 2 || v.Pieces[1].Interface == "" {
				c.t.Errorf("the architect does not see the pieces: %+v", v.Pieces)
			}
			c.ok("submit_plan", object{"interface": "func Shout(name string) string // in shout.go, already there", "approach": "check it"})
		case v.Spec.Title == spec.Title && j.Duty == m.Build:
			c.ok("submit_result", object{}) // the pieces did it all
		case v.Spec.Title == spec.Title:
			if j.Duty == m.CheckTests && !slices.ContainsFunc(v.Tests, func(t server.TestCase) bool { return t.Passes }) {
				c.t.Error("the test checker is not told which tests pass already")
			}
			return false
		case j.Duty == m.Design:
			if v.Spec.Title == "Shout a name" {
				c.write("shout.go", emptyShout)
			} else if len(v.After) != 1 || !strings.Contains(v.After[0].Interface, "Shout") {
				c.t.Errorf("the second piece does not see the first: %+v", v.After)
			}
			c.ok("submit_plan", object{"interface": "func Shout(name string) string // in shout.go", "approach": "use Hello"})
		case j.Duty == m.Tests:
			n := map[string]string{"Shout a name": "1", "Shout no name": "2"}[v.Spec.Title]
			x := map[string][2]string{"1": {"Ann", "HELLO, ANN!"}, "2": {"", "HELLO!"}}[n]
			c.write("shout"+n+"_test.go", goTest("TestShout"+n, x[0], x[1]))
			c.ok("submit_tests", object{"done": true, "tests": []object{{"requirement": 1, "kind": "example", "file": "shout" + n + "_test.go", "test": "TestShout" + n}}})
		case j.Duty == m.Build:
			c.write("shout.go", map[string]string{"Shout a name": loud, "Shout no name": goodShout}[v.Spec.Title])
			c.ok("submit_result", object{})
		case j.Duty == m.WrongAnswers && v.Spec.Title == "Shout a name":
			c.breakIt(1, "strings.ToUpper(Hello(name))", "strings.ToUpper(Hello(name)+\" \")", "Ann", "HELLO, ANN!")
			c.ok("submit_wrong_answers", object{})
		case j.Duty == m.WrongAnswers:
			c.breakIt(1, "\"HELLO!\"", "\"HELLO, !\"", "", "HELLO!")
			c.ok("submit_wrong_answers", object{})
		case j.Duty == m.Audit:
			in, want := "Bob", "HELLO, BOB!"
			if v.Spec.Title == "Shout no name" {
				in, want = "", "HELLO!"
			}
			c.write("audit_test.go", goTest("TestAudit", in, want))
			var mine struct{ Tests []int64 }
			json.Unmarshal([]byte(c.ok("submit_tests", object{"tests": []object{{"requirement": 1, "file": "audit_test.go", "test": "TestAudit"}}})), &mine)
			c.solution()
			if len(mine.Tests) == 1 {
				c.ok("submit_verdict", object{"pass": true, "evidence": []object{{"requirement": 1, "tests": mine.Tests}}})
			}
		default:
			return false
		}
		return true
	})
	var d server.PieceDetail
	for end := time.Now().Add(15 * time.Minute); d.State != m.Accepted; time.Sleep(time.Second) {
		var err error
		if d, err = h.now.Load().Piece(context.Background(), h.piece); err != nil && !errors.Is(err, store.ErrCrashed) {
			t.Fatal(err)
		}
		if d.State == m.Stuck || time.Now().After(end) {
			t.Fatalf("%s: %s", d.State, history(d))
		}
	}
	if log := h.git("log", "--format=%s"); log != "Shout a greeting\nShout no name\nShout a name\nfirst" {
		t.Fatal(log)
	}
	if h.read("shout.go") != goodShout {
		t.Fatal(h.read("shout.go"))
	}
	for _, commit := range strings.Fields(h.git("log", "--format=%H", "-3")) {
		dir := t.TempDir()
		h.git("worktree", "add", "-q", "--detach", dir, commit)
		cmd := exec.Command("go", "vet", "./...")
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "GOFLAGS=-mod=mod", "GOTOOLCHAIN=local")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s does not build: %s", commit, out)
		}
		h.git("worktree", "remove", "--force", dir)
	}
}
