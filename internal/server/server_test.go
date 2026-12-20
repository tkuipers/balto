package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/server"
	"balto/internal/store"
	"balto/internal/testkit"
	"balto/internal/worker"
)

var ctx = context.Background()

var (
	cheapA  = m.Model{Name: "a-cheap", Family: "a", Strength: m.Cheap}
	strongA = m.Model{Name: "a-strong", Family: "a", Strength: m.Strong}
	strongB = m.Model{Name: "b-strong", Family: "b", Strength: m.Strong}
)

// The inputs are unusual so that a leak can be found by searching for them.
var spec = server.Spec{Title: "Double", Requirements: []server.Requirement{
	{Text: "doubles small numbers: ex1=out1 hid1=outh1"},
	{Text: "doubles large numbers: ex2=out2 hid2=outh2"},
	{Text: "is easy to read", Judged: true},
}}

// rig is a server with a clock that only moves when told to.
type rig struct {
	*testing.T
	*server.Server
	db    *store.DB
	clock time.Time
	calls int
}

// together lets a test run beside the others. Each has a database and a clock of
// its own, so nothing is shared.
func together(t *testing.T) {
	if _, already := parallel.LoadOrStore(t, true); !already {
		t.Cleanup(func() { parallel.Delete(t) })
		t.Parallel()
	}
}

var parallel sync.Map

func newRig(t *testing.T) *rig {
	together(t)
	db := testkit.DB(t)
	r := &rig{T: t, db: db, clock: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}
	r.restart()
	return r
}

func (r *rig) restart() {
	r.Server = server.New(r.db, server.Config{Now: func() time.Time { return r.clock }})
}

func (r *rig) ok(err error) {
	r.Helper()
	if err != nil {
		r.Fatal(err)
	}
}

func (r *rig) connect(name string, models ...m.Model) string {
	r.Helper()
	token, err := r.AddWorker(ctx, name)
	r.ok(err)
	s, err := r.Connect(ctx, token, server.Protocol, models)
	r.ok(err)
	return s
}

func (r *rig) start(s server.Spec) (run, piece int64) {
	r.Helper()
	r.CreateProject(ctx, "p")
	run, piece, err := r.StartRun(ctx, "p", s)
	r.ok(err)
	return run, piece
}

func (r *rig) state(piece int64) m.State {
	r.Helper()
	d, err := r.Piece(ctx, piece)
	r.ok(err)
	return d.State
}

// claim takes every job on offer.
func (r *rig) claim(session string) map[m.Duty]server.Job {
	r.Helper()
	jobs, err := r.Claim(ctx, session, 20)
	r.ok(err)
	by := map[m.Duty]server.Job{}
	for _, j := range jobs {
		by[j.Duty] = j
	}
	return by
}

func (r *rig) tool(session string, j server.Job, tool string, args any) server.Answer {
	r.Helper()
	r.calls++
	b, _ := json.Marshal(args)
	a, err := r.Tool(ctx, session, j.Token, fmt.Sprint("c", r.calls), tool, b)
	r.ok(err)
	return a
}

// do lets the fake agent work on a job.
func (r *rig) do(session string, j server.Job, how string) {
	r.Helper()
	r.ok(worker.Work(j, how, func(tool string, args any) (server.Answer, error) {
		return r.tool(session, j, tool, args), nil
	}, func() error { r.tests(); return nil }))
}

func (r *rig) tests() {
	r.Helper()
	for {
		did, err := r.TestStep(ctx)
		r.ok(err)
		if !did {
			return
		}
	}
}

// until works normally until a job of this duty is waiting, and returns it.
func (r *rig) until(session string, duty m.Duty) server.Job {
	r.Helper()
	for range 50 {
		jobs, err := r.Claim(ctx, session, 20)
		r.ok(err)
		if i := slices.IndexFunc(jobs, func(j server.Job) bool { return j.Duty == duty }); i >= 0 {
			return jobs[i]
		}
		for _, j := range jobs {
			r.do(session, j, "")
		}
		r.tests()
		r.clock = r.clock.Add(time.Second)
	}
	r.Fatalf("no %s job came", duty)
	return server.Job{}
}

func (r *rig) finish(session string, piece int64) {
	r.Helper()
	for range 60 {
		if s := r.state(piece); s == m.Accepted || s == m.Stuck || s == m.Withdrawn {
			return
		}
		jobs, err := r.Claim(ctx, session, 20)
		r.ok(err)
		for _, j := range jobs {
			r.do(session, j, "")
		}
		r.tests()
		r.clock = r.clock.Add(20 * time.Second)
	}
	r.Fatal("did not finish")
}

func code(err error) string {
	var e *server.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return fmt.Sprint(err)
}

func (r *rig) refused(a server.Answer, want string) {
	r.Helper()
	if a.OK || a.Error.Code != want {
		r.Fatalf("want a refusal of %s, got %+v %+v", want, a, a.Error)
	}
}

func TestWholeLoop(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, piece := r.start(spec)
	r.finish(w, piece)
	d, err := r.Piece(ctx, piece)
	r.ok(err)
	if d.State != m.Accepted || d.RunStatus != "finished" || d.Run != run || len(d.Failed) != 0 {
		t.Fatalf("%+v", d)
	}
	if len(d.Facts.Requirements) != 3 || d.Facts.Requirements[0].How != "2 QA tests and 2 auditor tests" ||
		d.Facts.Requirements[2].How != "judged by two auditors" || len(d.Facts.NotTested) != 1 || len(d.Facts.Independence) != 5 {
		t.Fatalf("%+v", d.Facts)
	}
}

// With each piece of evidence missing in turn, the final check must refuse.
func TestFinalCheck(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	r.finish(w, piece)
	problems := func(tx *store.Tx) []string {
		p, err := engine.AcceptProblems(tx, piece)
		r.ok(err)
		return p
	}
	undo := errors.New("undo")
	// unrun takes away every result of these tests.
	unrun := func(tx *store.Tx, where store.Where) []int64 {
		tests, err := store.Find[store.Test](tx, where)
		r.ok(err)
		var ids []int64
		for _, t := range tests {
			ids = append(ids, t.ID)
		}
		_, err = store.Delete[store.TestResult](tx, store.Where{"test_id": ids})
		r.ok(err)
		return ids
	}
	for want, change := range map[string]func(*store.Tx) error{
		"": func(*store.Tx) error { return nil },
		"there is no current result": func(tx *store.Tx) error {
			return store.Unchecked(tx, func() error { return store.Set[store.Piece](tx, piece, store.Fields{"result_id": nil}) })
		},
		"the plan was not approved": func(tx *store.Tx) error {
			_, err := store.Delete[store.Verdict](tx, store.Where{"duty": "plan_review"})
			return err
		},
		"a requirement has no test": func(tx *store.Tx) error {
			unrun(tx, store.Where{"piece_id": piece})
			_, err := store.Delete[store.Test](tx, store.Where{"requirement": 2})
			return err
		},
		"the tests were not tested": func(tx *store.Tx) error {
			unrun(tx, store.Where{"piece_id": piece})
			_, err := store.Delete[store.TestRun](tx, store.Where{"purpose": "testing"})
			return err
		},
		"a test has not passed": func(tx *store.Tx) error {
			all, err := store.Find[store.TestResult](tx, store.Where{"passed": []bool{true, false}}, "run_id desc", "test_id")
			r.ok(err)
			_, err = store.SetWhere[store.TestResult](tx, store.Where{"run_id": all[0].RunID, "test_id": all[0].TestID}, store.Fields{"passed": false})
			return err
		},
		"two passing judges": func(tx *store.Tx) error {
			_, err := store.Delete[store.Verdict](tx, store.Where{"duty": "judge", "slot": 7})
			return err
		},
		"the audit did not pass": func(tx *store.Tx) error {
			_, err := store.SetWhere[store.Verdict](tx, store.Where{"duty": "audit"}, store.Fields{"passed": false})
			return err
		},
		"the description was not checked": func(tx *store.Tx) error {
			_, err := store.Delete[store.Verdict](tx, store.Where{"duty": "check_description"})
			return err
		},
		"an objection is open": func(tx *store.Tx) error {
			first, err := store.First[store.Attempt](tx, store.Where{"piece_id": piece}, "id")
			r.ok(err)
			return store.Add(tx, &store.Objection{PieceID: piece, RaisedBy: first.ID, Body: "x"})
		},
		"the run was cancelled": func(tx *store.Tx) error {
			p, err := store.Get[store.Piece](tx, piece)
			r.ok(err)
			return store.Set[store.Run](tx, p.RunID, store.Fields{"status": "cancelled"})
		},
	} {
		err := r.db.Write(ctx, "x", func(tx *store.Tx) error {
			r.ok(change(tx))
			got := problems(tx)
			if want == "" && len(got) > 0 || want != "" && !strings.Contains(strings.Join(got, ";"), want) {
				t.Errorf("%q: got %q", want, got)
			}
			return undo
		})
		if !errors.Is(err, undo) {
			t.Fatal(err)
		}
	}
}

// If the state machine lets a piece through without its evidence, the final check still stops it.
func TestFinalCheckStopsLanding(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	j := r.until(w, m.CheckDescription)
	r.do(w, j, "")
	r.ok(r.db.Write(ctx, "x", func(tx *store.Tx) error {
		_, err := store.SetWhere[store.Verdict](tx, store.Where{"duty": "audit"}, store.Fields{"passed": false})
		return err
	}))
	r.tests()
	d, err := r.Piece(ctx, piece)
	r.ok(err)
	if last := d.History[len(d.History)-1]; d.State != m.Stuck || !strings.Contains(last.Reason, "the audit did not pass") {
		t.Fatalf("%s %+v", d.State, last)
	}
}

func TestGoingWrong(t *testing.T) {
	together(t)
	for _, c := range []struct {
		duty    m.Duty
		do      string
		to      m.State
		charged m.Role
	}{
		{m.PlanReview, worker.DoBad, m.Designing, m.Architect},
		{m.Tests, worker.DoBad, m.Building, m.QA},
		{m.Build, worker.DoBad, m.Building, m.Impl},
		{m.Audit, worker.DoBad, m.Building, m.Impl},
		{m.Judge, worker.DoBad, m.Building, m.Impl},
		{m.Describe, worker.DoMismatch, m.Building, m.Impl},
		{m.CheckDescription, worker.DoBad, m.Describing, m.Writer},
	} {
		t.Run(string(c.duty)+" "+c.do, func(t *testing.T) {
			r := newRig(t)
			w := r.connect("w", cheapA, strongB)
			_, piece := r.start(spec)
			j := r.until(w, c.duty)
			r.do(w, j, c.do)
			// The other jobs that until claimed are lost with the worker, and tried again.
			w = r.connect("w2", cheapA, strongB)
			r.ok(r.RevokeWorker(ctx, "w"))
			if c.to == m.Building && (c.duty == m.Tests || c.duty == m.Build || c.duty == m.Audit) {
				for range 4 {
					if d, _ := r.Piece(ctx, piece); d.Failed[c.charged] > 0 {
						break
					}
					for _, o := range r.claim(w) {
						if o.Duty != m.Judge { // the failed audit may already have cancelled it
							r.do(w, o, "")
						}
					}
					if r.state(piece) == m.Testing {
						break
					}
				}
				r.tests()
			}
			d, err := r.Piece(ctx, piece)
			r.ok(err)
			if d.State != c.to || d.Failed[c.charged] != 1 {
				t.Fatalf("%s, failed %v", d.State, d.Failed)
			}
			r.finish(w, piece)
			if s := r.state(piece); s != m.Accepted {
				t.Fatalf("ended %s", s)
			}
		})
	}
}

// A solution that works only once passes every check but the repeats before landing.
func TestFlakySolutionCannotLand(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	r.do(w, r.until(w, m.Build), worker.DoFlaky)
	w = r.connect("w2", cheapA, strongB)
	r.ok(r.RevokeWorker(ctx, "w"))
	r.finish(w, piece)
	d, _ := r.Piece(ctx, piece)
	failed := slices.ContainsFunc(d.History, func(x server.Transition) bool { return x.Event == "landing_failed" })
	if d.State != m.Accepted || !failed || d.Failed[m.Impl] != 1 {
		t.Fatalf("%s %v landing failed: %v", d.State, d.Failed, failed)
	}
}

// Tests that let a wrong answer through are sent back to QA, whatever the solution does.
func TestWeakTestsGoBack(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	r.do(w, r.until(w, m.Build), "")
	w = r.connect("w2", cheapA, strongB)
	r.ok(r.RevokeWorker(ctx, "w"))
	r.clock = r.clock.Add(time.Minute)
	for _, j := range r.claim(w) {
		how := ""
		if j.Duty == m.WrongAnswers {
			how = worker.DoBad // answers that are right, so no test can reject them
		}
		r.do(w, j, how)
	}
	r.do(w, r.claim(w)[m.CheckTests], "")
	r.tests()
	d, err := r.Piece(ctx, piece)
	r.ok(err)
	last := d.History[len(d.History)-1]
	if last.Event != "tests_bad" || last.Charged != string(m.QA) || !strings.Contains(last.Reason, "every test passes a wrong answer") {
		t.Fatalf("%+v", last)
	}
	if next := r.claim(w); len(next) != 1 || next[m.Tests].Token == "" {
		t.Fatalf("only QA should work again: %v", next)
	}
}

func TestStuckAndRetry(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongA)
	_, piece := r.start(spec)
	for i := 1; i <= 3; i++ {
		j := r.claim(w)[m.Design]
		if j.Try != i {
			t.Fatalf("try %d, want %d", j.Try, i)
		}
		r.ok(r.Ended(ctx, server.EndedRequest{Session: w, Token: j.Token, Why: server.EndFinished}))
	}
	if s := r.state(piece); s != m.Stuck {
		t.Fatal(s)
	}
	r.ok(r.Retry(ctx, piece, "use a table"))
	j := r.claim(w)[m.Design]
	if a := r.tool(w, j, "get_piece", nil); !strings.Contains(string(a.Result), "use a table") {
		t.Fatalf("guidance is missing: %s", a.Result)
	}
	r.do(w, j, "")
	r.finish(w, piece)
	if s := r.state(piece); s != m.Accepted {
		t.Fatal(s)
	}
	if err := r.Retry(ctx, piece, ""); code(err) != "not_stuck" {
		t.Fatal(err)
	}
}

func TestClaimsAreNeverShared(t *testing.T) {
	r := newRig(t)
	runs, workers, tries := 40, 10, 12
	if testkit.Thorough() {
		runs, workers, tries = 200, 20, 200
	}
	for range runs {
		r.start(spec)
	}
	seen := sync.Map{}
	var wg sync.WaitGroup
	var n [20]int
	for i := range workers {
		w := r.connect(fmt.Sprint("w", i), cheapA)
		wg.Go(func() {
			for range tries {
				jobs, err := r.Claim(ctx, w, 3)
				if err != nil {
					t.Error(err)
					return
				}
				for _, j := range jobs {
					if _, dup := seen.LoadOrStore(j.Piece, true); dup {
						t.Errorf("piece %d was claimed twice", j.Piece)
					}
					n[i]++
				}
			}
		})
	}
	wg.Wait()
	total := 0
	for _, x := range n {
		total += x
	}
	if total != runs {
		t.Fatalf("%d of %d jobs were claimed", total, runs)
	}
}

func TestLeases(t *testing.T) {
	r := newRig(t)
	token, _ := r.AddWorker(ctx, "w")
	w, err := r.Connect(ctx, token, server.Protocol, []m.Model{cheapA})
	r.ok(err)
	_, piece := r.start(spec)
	lost := func() int {
		var n int
		r.ok(r.db.Read(ctx, func(tx *store.Tx) error {
			p, err := store.Get[store.Piece](tx, piece)
			if err == nil {
				n = p.Lost
			}
			return err
		}))
		return n
	}
	waiting := func() bool { r.clock = r.clock.Add(time.Hour); return len(r.claim(w)) == 1 }

	// A claim the worker never heard of is offered again, and costs nothing.
	r.claim(w)
	for range 12 {
		r.clock = r.clock.Add(10 * time.Second)
		_, err := r.Heartbeat(ctx, w, nil, 1)
		r.ok(err)
		r.ok(r.Sweep(ctx))
	}
	old := r.claim(w)[m.Design]
	if old.Token == "" || lost() != 0 {
		t.Fatalf("not released: %+v, lost %d", old, lost())
	}

	// A job missing from the list after being on it is released at once.
	if stop, err := r.Heartbeat(ctx, w, []int64{old.Attempt, 999}, 1); err != nil || !slices.Equal(stop, []int64{999}) {
		t.Fatal(stop, err)
	}
	_, err = r.Heartbeat(ctx, w, nil, 1)
	r.ok(err)
	if lost() != 1 {
		t.Fatal("not lost")
	}
	if _, err := r.Tool(ctx, w, old.Token, "late", "get_piece", nil); code(err) != server.CodeRevoked {
		t.Fatalf("late call: %v", err)
	}
	if len(r.claim(w)) != 0 {
		t.Fatal("offered again without a delay")
	}

	// Silence is not counted from before the server started.
	if !waiting() {
		t.Fatal("not offered")
	}
	r.clock = r.clock.Add(10 * time.Minute)
	r.restart()
	r.ok(r.Sweep(ctx))
	if lost() != 1 {
		t.Fatal("lost a job to the server's own downtime")
	}
	r.clock = r.clock.Add(3 * time.Minute)
	r.ok(r.Sweep(ctx))
	if lost() != 2 {
		t.Fatalf("a silent worker kept its job: lost %d", lost())
	}

	// Connecting again loses the old session's jobs. The third loss uses an attempt.
	if !waiting() {
		t.Fatal("not offered")
	}
	w2, err := r.Connect(ctx, token, server.Protocol, []m.Model{cheapA})
	r.ok(err)
	if d, _ := r.Piece(ctx, piece); d.Failed[m.Architect] != 1 {
		t.Fatalf("third loss: %v", d.Failed)
	}
	if _, err := r.Claim(ctx, w, 1); code(err) != server.CodeReplaced {
		t.Fatalf("the old session still works: %v", err)
	}
	if _, err := r.Connect(ctx, "nonsense", server.Protocol, []m.Model{cheapA}); code(err) != server.CodeUnauthorized {
		t.Fatal(err)
	}
	if _, err := r.Connect(ctx, token, server.Protocol+1, []m.Model{cheapA}); code(err) != server.CodeVersion {
		t.Fatal(err)
	}

	// A worker that does not stop a run in time.
	w = w2
	j := r.claim(w)[m.Design]
	for range 63 {
		r.clock = r.clock.Add(30 * time.Second)
		_, err := r.Heartbeat(ctx, w, []int64{j.Attempt}, 0)
		r.ok(err)
		r.ok(r.Sweep(ctx))
	}
	if d, _ := r.Piece(ctx, piece); d.Failed[m.Architect] != 2 {
		t.Fatalf("time limit: %v", d.Failed)
	}
}

func TestOutageTriesAnotherModel(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", strongA, strongB)
	_, piece := r.start(spec)
	j := r.claim(w)[m.Design]
	r.ok(r.Ended(ctx, server.EndedRequest{Session: w, Token: j.Token, Why: server.EndOutage, Detail: "quota"}))
	r.clock = r.clock.Add(time.Minute)
	if next := r.claim(w)[m.Design]; next.Model == j.Model || next.Model == "" {
		t.Fatalf("%s then %s", j.Model, next.Model)
	}
	if d, _ := r.Piece(ctx, piece); len(d.Failed) != 0 {
		t.Fatal(d.Failed)
	}
}

// A worker that would not take the job is nothing to wait for.
func TestDoesNotWaitInVain(t *testing.T) {
	for _, why := range []string{"paused", "other work"} {
		r := newRig(t)
		a := r.connect("a", strongA)
		r.start(spec)
		r.do(a, r.claim(a)[m.Design], "")
		token, err := r.AddWorker(ctx, "b")
		r.ok(err)
		can := server.Can{Kind: "toy"}
		if why == "other work" {
			can.Kind = "go"
		}
		b, err := r.Connect(ctx, token, server.Protocol, []m.Model{strongB}, can)
		r.ok(err)
		_, err = r.Heartbeat(ctx, b, nil, 1)
		r.ok(err)
		if why == "paused" {
			r.ok(r.Report(ctx, b, server.WorkerState{Paused: "the limit is used"}))
		}
		if jobs := r.claim(a); len(jobs) != 1 {
			t.Errorf("%s: waited for a worker that cannot do it", why)
		}
	}
}

func TestWaitsForABetterChecker(t *testing.T) {
	r := newRig(t)
	a := r.connect("a", strongA)
	r.start(spec)
	r.do(a, r.claim(a)[m.Design], "")
	b := r.connect("b", strongB)
	_, err := r.Heartbeat(ctx, b, nil, 1)
	r.ok(err)
	if jobs := r.claim(a); len(jobs) != 0 {
		t.Fatalf("took the review although a better worker was free: %v", jobs)
	}
	r.clock = r.clock.Add(31 * time.Second)
	if jobs := r.claim(a); len(jobs) != 1 {
		t.Fatal("waited too long for a worker that never came")
	}
}

func TestToolsPerDuty(t *testing.T) {
	together(t) // or everything after it waits for these
	all := []string{"get_piece", "submit_plan", "submit_plan_review", "submit_tests", "submit_wrong_answers", "run_examples",
		"submit_result", "get_solution", "submit_verdict", "submit_description", "report_mismatch", "submit_test_check", "submit_ruling"}
	allowed := map[m.Duty]string{
		m.Design: "get_piece submit_plan", m.PlanReview: "get_piece submit_plan_review", m.Tests: "get_piece submit_tests",
		m.CheckTests: "get_piece submit_test_check", m.Ruling: "get_piece submit_ruling",
		m.WrongAnswers: "get_piece submit_wrong_answers", m.Build: "get_piece run_examples submit_result",
		m.Audit: "get_piece submit_tests get_solution submit_verdict", m.Judge: "get_piece get_solution submit_verdict",
		m.Describe: "get_piece submit_description report_mismatch", m.CheckDescription: "get_piece get_solution submit_verdict",
	}
	for _, d := range m.Duties {
		if d == m.Setup || d == m.Vet {
			continue // only code is set up; see setup_test.go and trust_test.go
		}
		t.Run(string(d), func(t *testing.T) {
			r := newRig(t)
			w := r.connect("w", cheapA, strongB)
			_, piece := r.start(spec)
			if d == m.Ruling {
				r.reach(w, piece, m.Arbitration, map[m.Duty]string{m.Build: worker.DoBad})
			}
			j := r.until(w, d)
			for _, tool := range all {
				a := r.tool(w, j, tool, map[string]any{"nonsense": 1})
				notAllowed := !a.OK && a.Error.Code == "not_allowed"
				if want := slices.Contains(strings.Fields(allowed[d]), tool); want == notAllowed {
					t.Errorf("%s calling %s: %+v", d, tool, a.Error)
				}
			}
			r.refused(r.tool(w, j, "dispute", nil), "not_available_yet")
		})
	}
}

func TestRepeatedCall(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	j := r.claim(w)[m.Design]
	plan := json.RawMessage(`{"interface":"i","approach":"a","constraints":""}`)
	first, err := r.Tool(ctx, w, j.Token, "same", "submit_plan", plan)
	r.ok(err)
	again, err := r.Tool(ctx, w, j.Token, "same", "submit_plan", plan)
	if err != nil || !first.OK || !again.OK {
		t.Fatal(first, again, err)
	}
	if _, err := r.Tool(ctx, w, j.Token, "new", "submit_plan", plan); code(err) != server.CodeRevoked {
		t.Fatalf("a finished job could still submit: %v", err)
	}
	if d, _ := r.Piece(ctx, piece); len(d.History) != 2 {
		t.Fatalf("%+v", d.History)
	}
	other := r.connect("other", cheapA)
	if _, err := r.Tool(ctx, other, j.Token, "same", "submit_plan", plan); code(err) != server.CodeRevoked {
		t.Fatalf("another worker used the token: %v", err)
	}
}

// What each agent is shown is searched as raw text.
func TestNothingLeaks(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	secret := server.Spec{Title: "Secrets", Requirements: []server.Requirement{{Text: "maps letters"}}}
	_, piece := r.start(secret)
	test := func(kind, in, out string) map[string]any {
		t := map[string]any{"requirement": 1, "body": map[string]string{"input": in, "expected": out}}
		if kind != "" {
			t["kind"] = kind
		}
		return t
	}
	table := func(kv ...string) map[string]any {
		s := map[string]string{}
		for i := 0; i < len(kv); i += 2 {
			s[kv[i]] = kv[i+1]
		}
		return map[string]any{"solution": map[string]any{"table": s}}
	}
	hides := func(a server.Answer, words ...string) {
		t.Helper()
		for _, x := range words {
			if strings.Contains(string(a.Result), x) {
				t.Errorf("%s leaked in %s", x, a.Result)
			}
		}
	}
	ok := func(a server.Answer) server.Answer {
		t.Helper()
		if !a.OK {
			t.Fatal(a.Error)
		}
		return a
	}
	ok(r.tool(w, r.claim(w)[m.Design], "submit_plan", server.Plan{Interface: "IFACE", Approach: "APPROACH", Constraints: "CONSTRAINT"}))
	ok(r.tool(w, r.claim(w)[m.PlanReview], "submit_plan_review", server.Verdict{Pass: true}))
	jobs := r.claim(w)
	qa, breaker, impl := jobs[m.Tests], jobs[m.WrongAnswers], jobs[m.Build]
	hides(ok(r.tool(w, qa, "get_piece", nil)), "APPROACH", "CONSTRAINT")
	hides(ok(r.tool(w, breaker, "get_piece", nil)), "APPROACH", "CONSTRAINT")

	ok(r.tool(w, qa, "submit_tests", map[string]any{"tests": []any{test("example", "open", "1")}}))
	if a := r.tool(w, impl, "get_piece", nil); !strings.Contains(string(a.Result), "open") {
		t.Error("impl did not get the examples straight away")
	}
	ok(r.tool(w, qa, "submit_tests", map[string]any{"done": true, "tests": []any{
		test("hidden", "HIDDENIN", "HIDDENOUT"), test("hidden", "CRASHIN", "HIDDENOUT"), test("hidden", "SLOWIN", "HIDDENOUT")}}))
	ok(r.tool(w, breaker, "submit_wrong_answers", map[string]any{"answers": []any{
		map[string]any{"requirement": 1, "solution": map[string]any{"table": map[string]string{"open": "2"}}}}}))
	hides(ok(r.tool(w, impl, "get_piece", nil)), "HIDDEN", "CRASHIN", "SLOWIN")
	hides(ok(r.tool(w, impl, "run_examples", table("open", "1"))), "HIDDEN", "CRASHIN", "SLOWIN")
	ok(r.tool(w, impl, "submit_result", table("open", "1", "HIDDENIN", "x", "CRASHIN", "crash", "SLOWIN", "slow")))
	check := r.claim(w)[m.CheckTests]
	a := ok(r.tool(w, check, "get_piece", nil))
	hides(a, "APPROACH", "CONSTRAINT", "solution")
	if !strings.Contains(string(a.Result), "HIDDENIN") {
		t.Error("the test checker cannot see the tests")
	}
	ok(r.tool(w, check, "submit_test_check", nil))
	r.tests()
	impl = r.claim(w)[m.Build]
	a = ok(r.tool(w, impl, "get_piece", nil))
	var v server.PieceView
	r.ok(json.Unmarshal(a.Result, &v))
	failures := strings.Join(v.Failures, "|")
	want := "requirement 1: wrong answer (hidden test); requirement 1: crash (hidden test); requirement 1: too slow (hidden test)"
	if failures != want {
		t.Errorf("impl was told %q", failures)
	}

	right := table("open", "1", "HIDDENIN", "HIDDENOUT", "CRASHIN", "HIDDENOUT", "SLOWIN", "HIDDENOUT")
	ok(r.tool(w, impl, "submit_result", right))
	r.tests()
	audit := r.claim(w)[m.Audit]
	hides(ok(r.tool(w, audit, "get_piece", nil)), "APPROACH", "HIDDEN", "table", "crash")
	r.refused(r.tool(w, audit, "get_solution", nil), "blind_tests_first")
	r.refused(r.tool(w, audit, "submit_verdict", server.Verdict{Pass: true}), "blind_tests_first")
	ok(r.tool(w, audit, "submit_tests", map[string]any{"tests": []any{test("", "HIDDENIN", "HIDDENOUT")}}))
	ok(r.tool(w, audit, "get_solution", nil))
	r.refused(r.tool(w, audit, "submit_verdict", server.Verdict{Pass: true}), "tests_running")
	r.tests()
	ok(r.tool(w, audit, "submit_verdict", server.Verdict{Pass: true, Evidence: []server.Evidence{{Requirement: 1, Tests: []int64{1}}}}))
	ok(r.tool(w, r.claim(w)[m.CheckTests], "submit_test_check", nil))
	writer := r.claim(w)[m.Describe]
	hides(ok(r.tool(w, writer, "get_piece", nil)), "APPROACH", "crash", "wrong answer")

	words := func(n int) string { return strings.TrimSpace(strings.Repeat("word ", n)) }
	long := r.tool(w, writer, "submit_description", server.Description{Summary: words(31), Body: "b"})
	r.refused(long, "too_long")
	if long.Error.Message != "the summary is 31 words; the limit is 30" {
		t.Error(long.Error.Message)
	}
	r.refused(r.tool(w, writer, "submit_description", server.Description{Summary: "s", Body: words(251)}), "too_long")
	ok(r.tool(w, writer, "submit_description", server.Description{Summary: words(30), Body: words(250)}))
	if s := r.state(piece); s != m.Describing {
		t.Fatal(s)
	}
}

func TestAuditRules(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	j := r.until(w, m.Audit)
	blind := func(reqs ...int) map[string]any {
		var ts []any
		for _, q := range reqs {
			ts = append(ts, map[string]any{"requirement": q, "body": map[string]string{"input": fmt.Sprint("ex", q), "expected": fmt.Sprint("out", q)}})
		}
		return map[string]any{"tests": ts}
	}
	r.refused(r.tool(w, j, "submit_tests", blind(1)), "not_covered")
	a := r.tool(w, j, "submit_tests", blind(1, 2))
	var got struct{ Tests []int64 }
	r.ok(json.Unmarshal(a.Result, &got))

	// A test that does not repeat is set aside, and proves nothing. Blind tests cannot be replaced, only added to.
	a = r.tool(w, j, "submit_tests", map[string]any{"tests": []any{map[string]any{"requirement": 1, "body": map[string]string{"input": "ex1", "expected": "random"}}}})
	var unfit struct{ Tests []int64 }
	r.ok(json.Unmarshal(a.Result, &unfit))
	r.tests()
	var kinds string
	r.ok(r.db.Read(ctx, func(tx *store.Tx) error {
		tests, err := store.Find[store.Test](tx, store.Where{"kind": []string{"blind", "targeted"}}, "id")
		var all []string
		for _, t := range tests {
			valid := "?"
			if t.Valid != nil {
				valid = fmt.Sprint(*t.Valid)
			}
			all = append(all, t.Kind+valid)
		}
		kinds = strings.Join(all, " ")
		return err
	}))
	if kinds != "blindtrue blindtrue targetedfalse" {
		t.Fatal(kinds)
	}
	ev := func(one, two int64, judged string) server.Verdict {
		return server.Verdict{Pass: true, Evidence: []server.Evidence{{Requirement: 1, Tests: []int64{one}}, {Requirement: 2, Tests: []int64{two}}, {Requirement: 3, Judgement: judged}}}
	}
	r.refused(r.tool(w, j, "submit_verdict", server.Verdict{Pass: true, Evidence: ev(got.Tests[0], got.Tests[1], "fine").Evidence[:2]}), "not_covered")
	r.refused(r.tool(w, j, "submit_verdict", ev(got.Tests[0], got.Tests[1], "")), "not_covered")
	r.refused(r.tool(w, j, "submit_verdict", ev(got.Tests[1], got.Tests[1], "fine")), "bad_evidence")
	r.refused(r.tool(w, j, "submit_verdict", ev(unfit.Tests[0], got.Tests[1], "fine")), "bad_evidence")
	if a := r.tool(w, j, "submit_verdict", server.Verdict{Reason: "no", Objections: []string{"first objection"}}); !a.OK {
		t.Fatal(a.Error)
	}

	// The objection stays open until a later audit closes it with evidence.
	j = r.until(w, m.Audit)
	r.tool(w, j, "submit_tests", blind(1, 2))
	r.tests()
	a = r.tool(w, j, "get_solution", nil)
	var sol server.SolutionView
	r.ok(json.Unmarshal(a.Result, &sol))
	if len(sol.Objections) != 1 || sol.Objections[0].Text != "first objection" {
		t.Fatalf("%+v", sol.Objections)
	}
	pass := ev(got.Tests[0], got.Tests[1], "fine")
	r.refused(r.tool(w, j, "submit_verdict", pass), "objection_open")
	pass.Closes = []server.Closing{{Objection: sol.Objections[0].ID}}
	r.refused(r.tool(w, j, "submit_verdict", pass), "bad_arguments")
	pass.Closes[0].Evidence = "tried again"
	if a := r.tool(w, j, "submit_verdict", pass); !a.OK {
		t.Fatal(a.Error)
	}
	if s := r.state(piece); s != m.Auditing && s != m.Describing {
		t.Fatal(s)
	}
}

func TestRunControls(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, piece := r.start(spec)
	j := r.claim(w)[m.Design]

	r.ok(r.SetRun(ctx, run, "pause"))
	r.do(w, j, "") // a running job may finish
	if jobs := r.claim(w); len(jobs) != 0 {
		t.Fatal("a paused run gave out work")
	}
	r.ok(r.SetRun(ctx, run, "resume"))
	j = r.claim(w)[m.PlanReview]
	if a, err := r.Tool(ctx, w, j.Token, "answered", "get_piece", nil); err != nil || !a.OK {
		t.Fatal(a, err)
	}
	r.ok(r.SetRun(ctx, run, "stop"))
	if _, err := r.Tool(ctx, w, j.Token, "answered", "get_piece", nil); code(err) != server.CodeRevoked {
		t.Fatalf("a stopped job could still repeat a call: %v", err)
	}
	if _, err := r.Tool(ctx, w, j.Token, "x", "get_piece", nil); code(err) != server.CodeRevoked {
		t.Fatalf("a stopped job could still call: %v", err)
	}
	r.ok(r.SetRun(ctx, run, "resume"))
	j = r.claim(w)[m.PlanReview]
	if d, _ := r.Piece(ctx, piece); j.Token == "" || len(d.Failed) != 0 {
		t.Fatalf("stopping used an attempt: %v", d.Failed)
	}
	r.ok(r.SetRun(ctx, run, "cancel"))
	if _, err := r.Tool(ctx, w, j.Token, "y", "submit_plan_review", json.RawMessage(`{"pass":true}`)); code(err) != server.CodeRevoked {
		t.Fatalf("a cancelled job could still submit: %v", err)
	}
	if s := r.state(piece); s != m.Withdrawn {
		t.Fatal(s)
	}
	if err := r.SetRun(ctx, run, "resume"); code(err) != "run_over" {
		t.Fatal(err)
	}
}

func TestBadSpecs(t *testing.T) {
	r := newRig(t)
	r.CreateProject(ctx, "p")
	for _, s := range []server.Spec{{}, {Title: "x"}, {Title: "x", Requirements: []server.Requirement{{Text: " "}}},
		{Title: strings.Repeat("x ", 401), Requirements: []server.Requirement{{Text: "y"}}}} {
		if _, _, err := r.StartRun(ctx, "p", s); err == nil {
			t.Errorf("took %+v", s)
		}
	}
	if _, _, err := r.StartRun(ctx, "nowhere", spec); code(err) != "not_found" {
		t.Error(err)
	}
}

func TestJudgedOnly(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA)
	_, piece := r.start(server.Spec{Title: "Essay", Requirements: []server.Requirement{{Text: "is clear", Judged: true}}})
	r.finish(w, piece)
	if s := r.state(piece); s != m.Accepted {
		t.Fatal(s)
	}
}
