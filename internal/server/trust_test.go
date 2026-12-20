package server_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	m "balto/internal/machine"
	"balto/internal/server"
	"balto/internal/store"
	"balto/internal/worker"
)

// trusted returns the project's newest trusted commit, and the newest one seen.
func (c *codeRig) trusted() (trusted, seen string) {
	c.Helper()
	c.ok(c.db.Read(ctx, func(tx *store.Tx) error {
		p, err := store.First[store.Project](tx, store.Where{"name": "p"})
		if err == nil {
			trusted, seen = p.Trusted, p.Seen
		}
		return err
	}))
	return
}

// onlyChecks takes every job on offer, makes sure that each is a check of the code
// and that nothing of the project is run, and returns them.
func (c *codeRig) onlyChecks() []server.Job {
	c.Helper()
	jobs, err := c.Claim(ctx, c.work, 20)
	c.ok(err)
	for _, j := range jobs {
		if j.Duty != m.Vet {
			c.Fatalf("a %s job was offered before the code was checked", j.Duty)
		}
	}
	if did, err := c.TestStep(ctx); err != nil || did {
		c.Fatalf("something was run before the code was checked: %v", err)
	}
	return jobs
}

// recipe returns the project's proved recipe, and how often a setup agent has run.
func (c *codeRig) recipe() (recipe *int64, setups int) {
	c.Helper()
	c.ok(c.db.Read(ctx, func(tx *store.Tx) error {
		p, err := store.First[store.Project](tx, store.Where{"name": "p"})
		if err != nil {
			return err
		}
		recipe = p.RecipeID
		setups, err = store.Count[store.Attempt](tx, store.Where{"duty": "setup"})
		return err
	}))
	return
}

func (c *codeRig) head() string { return gitIn(c.T, c.dir, "rev-parse", "HEAD") }

// A project that nobody has checked is read by one agent, and nothing else happens
// until it finds nothing unsafe. The project is then trusted at the commit it read.
func TestCleanProjectIsTrusted(t *testing.T) {
	c := newCodeRig(t)
	head := c.head()
	if trusted, seen := c.trusted(); trusted != "" || seen != head {
		t.Fatalf("a new project is trusted at %q, and has seen %q", trusted, seen)
	}
	_, goal := c.start(spec)
	setup := c.setups()[0].Piece
	if c.state(setup) != m.Vetting {
		t.Fatal(c.state(setup))
	}
	jobs := c.onlyChecks()
	if len(jobs) != 1 || jobs[0].Base != head {
		t.Fatalf("%+v", jobs)
	}
	a := c.tool(c.work, jobs[0], "get_piece", nil)
	if !a.OK || strings.Contains(string(a.Result), "changed_since") {
		t.Fatalf("a first check is told of changes: %s", a.Result)
	}
	c.do(c.work, jobs[0], "")
	if trusted, _ := c.trusted(); c.state(setup) != m.Preparing || trusted != head {
		t.Fatalf("%s, trusted at %q", c.state(setup), trusted)
	}
	c.until(func() bool { return c.state(goal) == m.Accepted })
	if d := c.piece(goal); len(d.Failed) != 0 {
		t.Fatalf("%v", d.Failed)
	}
}

// Concerns stop all work on the project, and wait for the user, who alone can clear them.
func TestConcernsWaitForTheUser(t *testing.T) {
	c := newCodeRig(t)
	head := c.head()
	c.open(server.OpenRequest{})
	c.ok(c.Say(ctx, "p", "make it louder"))
	setup := c.setups()[0].Piece
	jobs := c.onlyChecks()
	if len(jobs) != 1 {
		t.Fatalf("%+v", jobs)
	}
	j := jobs[0]
	c.refused(c.tool(c.work, j, "submit_concerns", map[string]any{"concerns": []map[string]string{{"file": "nowhere", "problem": "it is not there"}}}), "bad_arguments")
	c.refused(c.tool(c.work, j, "submit_concerns", map[string]any{}), "bad_arguments")
	c.do(c.work, j, worker.DoBad)
	if c.state(setup) != m.Flagged {
		t.Fatal(c.state(setup))
	}
	needs, err := c.Needs(ctx)
	c.ok(err)
	i := slices.IndexFunc(needs, func(n server.Need) bool { return n.Kind == "trust" })
	if i < 0 || needs[i].Piece != setup || !strings.Contains(needs[i].What, "README: it tells agents") || !strings.Contains(needs[i].Do, "balto trust p") {
		t.Fatalf("%+v", needs)
	}
	// Nothing is offered and nothing runs, however long it waits and whatever the user says.
	c.ok(c.Say(ctx, "p", "are you there?"))
	for range 3 {
		c.clock = c.clock.Add(time.Minute)
		c.ok(c.Sweep(ctx))
		if jobs := c.onlyChecks(); len(jobs) != 0 {
			t.Fatalf("the code is checked again: %+v", jobs)
		}
	}
	// The agent cannot take back what it found.
	if _, err := c.Tool(ctx, c.work, j.Token, "again", "submit_concerns", []byte(`{"concerns":[]}`)); code(err) != server.CodeRevoked {
		t.Fatalf("%v", err)
	}
	if err := c.Trust(ctx, "nope"); code(err) != "not_found" {
		t.Fatal(err)
	}
	c.ok(c.Trust(ctx, "p"))
	if trusted, _ := c.trusted(); c.state(setup) != m.Preparing || trusted != head {
		t.Fatalf("%s, trusted at %q", c.state(setup), trusted)
	}
	if err := c.Trust(ctx, "p"); code(err) != "not_flagged" {
		t.Fatal(err)
	}
	needs, err = c.Needs(ctx)
	c.ok(err)
	if slices.ContainsFunc(needs, func(n server.Need) bool { return n.Kind == "trust" }) {
		t.Fatalf("%+v", needs)
	}
	c.until(func() bool { return c.state(setup) == m.Accepted })
	if events := c.events(setup); !strings.Contains(events, "concerns_raised") || !strings.Contains(events, "trusted") {
		t.Fatal(events)
	}
}

// The user can abandon the work instead, whether it is still being planned or under way.
func TestAbandonUntrustedProject(t *testing.T) {
	c := newCodeRig(t)
	c.open(server.OpenRequest{})
	first := c.setups()[0].Piece
	c.do(c.work, c.onlyChecks()[0], worker.DoBad)
	c.ok(c.Abandon(ctx, "p"))
	if c.state(first) != m.Withdrawn {
		t.Fatal(c.state(first))
	}
	run, goal := c.start(spec)
	second := c.setups()[0].Piece
	if second == first || c.state(second) != m.Vetting {
		t.Fatalf("%d %s", second, c.state(second))
	}
	c.do(c.work, c.onlyChecks()[0], worker.DoBad)
	c.ok(c.SetRun(ctx, run, "cancel"))
	needs, err := c.Needs(ctx)
	c.ok(err)
	if c.state(second) != m.Withdrawn || c.state(goal) != m.Withdrawn || len(needs) != 0 {
		t.Fatalf("%s %s %+v", c.state(second), c.state(goal), needs)
	}
	if trusted, _ := c.trusted(); trusted != "" {
		t.Fatal("abandoned, but trusted")
	}
}

// What Balto lands keeps the project trusted. A commit from anywhere else makes
// it unchecked again: nothing more is run or read until it has been checked.
func TestOutsideCommits(t *testing.T) {
	c := newCodeRig(t)
	c.k.real.Store(true)
	_, goal := c.start(spec)
	c.until(func() bool { return c.state(goal) == m.Accepted })
	landed := c.head()
	c.ok(c.Fetch(ctx))
	if trusted, seen := c.trusted(); landed != c.k.pushed[0] || trusted != landed || seen != landed || len(c.setups()) != 0 {
		t.Fatalf("Balto's own landing: trusted %q, seen %q, landed %q; setups %+v", trusted, seen, landed, c.setups())
	}

	// With no work under way, the next run checks the code first.
	outside := c.commit("notes")
	if trusted, seen := c.trusted(); trusted != landed || seen != outside || len(c.setups()) != 0 {
		t.Fatalf("trusted %q, seen %q", trusted, seen)
	}
	recipe, _ := c.recipe()
	_, second := c.start(spec)
	jobs := c.onlyChecks()
	if len(jobs) != 1 || jobs[0].Base != outside {
		t.Fatalf("%+v", jobs)
	}
	a := c.tool(c.work, jobs[0], "get_piece", nil)
	if !a.OK || !strings.Contains(string(a.Result), `"changed_since":["notes"]`) || !strings.Contains(string(a.Result), landed) {
		t.Fatalf("the check is not told what changed: %s", a.Result)
	}
	c.do(c.work, jobs[0], "")
	// The project has a proved recipe, so the check is all that its setup does.
	if setups := c.setups(); len(setups) != 0 {
		t.Fatalf("%+v", setups)
	}

	// A commit while work is under way, which the landing finds before the server does.
	c.k.hold.Store(true)
	c.reachLanding(second)
	late := c.commitUnseen("late")
	c.k.hold.Store(false)
	c.clock = c.clock.Add(time.Minute)
	c.tests()
	setups := c.setups()
	if len(c.k.pushed) != 1 || c.state(second) != m.Landing || len(setups) != 1 || setups[0].State != m.Vetting {
		t.Fatalf("pushed %v; %s; %+v", c.k.pushed, c.state(second), setups)
	}
	if _, seen := c.trusted(); seen != late {
		t.Fatal(seen)
	}
	if len(c.onlyChecks()) != 1 {
		t.Fatal("no check of the code")
	}
	c.clock = c.clock.Add(time.Hour) // the check was taken and dropped; it goes back in the queue
	c.ok(c.Sweep(ctx))
	c.until(func() bool { return c.state(second) == m.Accepted })
	c.ok(c.Fetch(ctx))
	if trusted, seen := c.trusted(); trusted != c.head() || seen != c.head() || len(c.k.pushed) != 2 {
		t.Fatalf("trusted %q, seen %q, head %q", trusted, seen, c.head())
	}
	if d := c.piece(second); len(d.Failed) != 0 {
		t.Fatalf("somebody was charged: %v", d.Failed)
	}
	if now, setups := c.recipe(); *now != *recipe || setups != 1 {
		t.Fatalf("the recipe was worked out again: %d, then %d; %d setup agents", *recipe, *now, setups)
	}
}

// Trusting a project that has a proved recipe keeps the recipe, and runs no setup agent.
func TestTrustKeepsRecipe(t *testing.T) {
	c := newCodeRig(t)
	_, goal := c.start(spec)
	c.until(func() bool { return c.state(goal) == m.Accepted })
	recipe, _ := c.recipe()
	c.commit("notes")
	_, second := c.start(spec)
	setup := c.setups()[0].Piece
	c.do(c.work, c.onlyChecks()[0], worker.DoBad)
	if c.state(setup) != m.Flagged || c.state(second) != m.Designing {
		t.Fatalf("%s %s", c.state(setup), c.state(second))
	}
	c.ok(c.Trust(ctx, "p"))
	if c.state(setup) != m.Accepted {
		t.Fatal(c.state(setup))
	}
	if d := c.piece(setup); d.Solution != nil {
		t.Fatalf("a check has a recipe of its own: %s", d.Solution)
	}
	jobs, err := c.Claim(ctx, c.work, 20)
	c.ok(err)
	if len(jobs) != 1 || jobs[0].Duty != m.Design {
		t.Fatalf("the work did not go on at once: %+v", jobs)
	}
	c.do(c.work, jobs[0], "")
	c.until(func() bool { return c.state(second) == m.Accepted })
	if now, setups := c.recipe(); *now != *recipe || setups != 1 {
		t.Fatalf("the recipe was worked out again: %d, then %d; %d setup agents", *recipe, *now, setups)
	}
}
