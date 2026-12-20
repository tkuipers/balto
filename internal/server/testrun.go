package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"balto/internal/engine"
	"balto/internal/kind"
	m "balto/internal/machine"
	"balto/internal/store"
)

type wrongAnswer struct {
	Requirement int
	Solution    json.RawMessage
}

// work is one test run, with everything it needs read in advance.
type work struct {
	ID, Piece, Result int64
	Purpose           string
	Attempt           *int64
	TestsAttempt      *int64
	Lease             int
	finishing         bool   // its pieces have landed, so its tests may already pass without it
	recipeBase        string // the commit that the project's recipe was proved on
	failing           string // for a recipe: what its agent says is wrong with the project itself

	kind     kind.Kind
	ground   kind.Ground
	solution json.RawMessage
	tests    []TestCase
	bodies   []json.RawMessage
	wrong    []wrongAnswer
	tested   []int
}

// findings is what a run found out. At most one of bad and failed is set.
type findings struct {
	results  map[int64]kind.Outcome
	unfit    map[int64]bool // auditor tests that give different results when repeated
	unbroken string         // what is wrong with a late breaker's changes
	bad      string         // what is wrong with the tests
	failed   string         // what is wrong with the solution, safe to show impl
	detail   string         // the same in full, for the operator
}

// Recover queues the test runs that the last server was doing when it ended.
// Only one server is ever active, so at startup nobody else can be doing them.
func (s *Server) Recover(ctx context.Context) error {
	return s.db.Write(ctx, "recover", func(tx *store.Tx) error {
		_, err := store.SetWhere[store.TestRun](tx, store.Where{"status": "running"}, store.Fields{"status": "queued"})
		return err
	})
}

// TestStep does the next waiting test run, if there is one.
func (s *Server) TestStep(ctx context.Context) (bool, error) {
	w, err := s.claimRun(ctx)
	if err != nil || w == nil {
		return false, err
	}
	if lander, ok := w.kind.(kind.Lander); ok && w.Purpose == "landing" {
		return true, s.land(ctx, w, lander)
	}
	if w.Purpose == "proving" {
		return true, s.prove(ctx, w)
	}
	f, err := w.run(ctx, s.cfg.LandingRepeats, s.cfg.Breaks)
	if err != nil {
		return true, s.notRun(ctx, w, err)
	}
	return true, s.finishRun(ctx, w, f)
}

// notRun puts off a run that could not be done. If the recipe no longer works, the
// project's setup is done again first.
func (s *Server) notRun(ctx context.Context, w *work, err error) error {
	var broken *kind.RecipeFault
	if errors.As(err, &broken) {
		err = s.waitForSetup(ctx, w, "the way the project is built and tested no longer works: "+broken.Detail)
	}
	if errors.Is(err, errWaits) {
		return nil
	}
	return errors.Join(err, s.later(ctx, w, s.cfg.Retry))
}

// later gives up on a run for now. The machinery failed, not the work, so it is tried again after a while.
func (s *Server) later(ctx context.Context, w *work, wait time.Duration) error {
	return s.db.Write(ctx, "test later", func(tx *store.Tx) error {
		_, err := store.SetWhere[store.TestRun](tx, store.Where{"id": w.ID, "lease": w.Lease, "status": "running"}, store.Fields{"lease_until": s.now().Add(wait)})
		return err
	})
}

var errIdle = errors.New("no test run is waiting")

// claimRun takes the oldest test run that may start. Nothing of a project is run
// until its code is checked, and nothing but a recipe's proof while its recipe is
// being worked out. A project lands one piece at a time, in the order they became
// ready. Only one transaction writes at a time, so what another claim has just
// taken is always seen.
func (s *Server) claimRun(ctx context.Context) (*work, error) {
	// Most of the time nothing waits, and finding that out needs no writing transaction.
	var waiting bool
	if err := s.db.Read(ctx, func(tx *store.Tx) (err error) {
		waiting, err = store.Waiting(tx, s.now())
		return err
	}); err != nil || !waiting {
		return nil, err
	}
	s.claiming.Lock()
	defer s.claiming.Unlock()
	var w *work
	err := s.db.Write(ctx, "test claim", func(tx *store.Tx) error {
		w = &work{}
		now := s.now()
		r, err := store.ClaimRun(tx, now, now.Add(s.cfg.RunLease))
		if errors.Is(err, store.ErrNotFound) {
			return errIdle // nothing to commit
		}
		if err != nil {
			return err
		}
		w.ID, w.Piece, w.Result, w.Purpose, w.Attempt, w.TestsAttempt, w.Lease = r.ID, r.PieceID, r.ResultID, r.Purpose, r.AttemptID, r.TestsAttempt, r.Lease
		return s.load(ctx, tx, w)
	})
	if errors.Is(err, errIdle) {
		return nil, nil
	}
	return w, err
}

func (s *Server) load(ctx context.Context, tx *store.Tx, w *work) error {
	g, err := store.GroundOf(tx, w.Result)
	if err != nil {
		return err
	}
	w.solution, w.failing, w.ground.Project, w.ground.Base, w.ground.Empty, w.finishing = g.Solution, g.Failing, g.Project, g.Base, g.Stub, g.Finishing
	w.recipeBase, w.ground.Recipe = g.RecipeBase, g.Recipe
	if w.kind, err = s.kind(g.Kind); err != nil {
		return err
	}
	// An audit run tries only that attempt's new tests.
	if w.Purpose == "audit" {
		w.tests, err = testCases(store.Find[store.Test](tx, store.Where{"attempt_id": *w.Attempt, "valid": nil}, "id"))
	} else {
		w.tests, err = testCases(store.ActiveTests(tx, w.Piece))
	}
	if err != nil {
		return err
	}
	for _, t := range w.tests {
		w.bodies = append(w.bodies, t.Body)
	}
	wrong, err := store.WrongAnswers(tx, w.Piece)
	if err != nil {
		return err
	}
	for _, a := range wrong {
		w.wrong = append(w.wrong, wrongAnswer{Requirement: a.Requirement, Solution: a.Solution})
	}
	w.tested, err = store.Tested(tx, w.Piece)
	return err
}

// run does the work without touching the database. An error means that the tests
// could not be run, and says nothing about the work.
func (w *work) run(ctx context.Context, landingRepeats, breaks int) (findings, error) {
	f := findings{results: map[int64]kind.Outcome{}, unfit: map[int64]bool{}}
	if w.Purpose == "breaking" {
		return f, w.breaks(ctx, &f, breaks)
	}
	if w.Purpose != "landing" {
		var err error
		if f.bad, err = w.testTheTests(ctx, &f); f.bad != "" || err != nil {
			return f, err
		}
	}
	if w.Purpose == "testing" {
		// The quick check here; every test of the project runs only before landing.
		problem, err := w.kind.Check(ctx, w.ground, w.solution)
		if err != nil {
			return f, err
		}
		if problem != "" {
			f.failed, f.detail = problem, problem // nothing here is hidden from impl
			return f, nil
		}
	}
	repeats := 1
	if w.Purpose == "landing" {
		repeats = landingRepeats
	}
	runs, err := w.kind.Run(ctx, w.ground, w.solution, w.bodies, repeats)
	if err != nil {
		return f, err
	}
	var safe, full []string
	for i, t := range w.tests {
		if f.unfit[t.ID] {
			continue
		}
		o := failed(runs[i])
		f.results[t.ID] = o
		if o.Failure == "" {
			continue
		}
		all := fmt.Sprintf("requirement %d: %s (%s test %d: %s)", t.Requirement, o.Failure, t.Kind, t.ID, w.kind.Explain(t.Body, o))
		full = append(full, all)
		if t.Kind != "example" {
			all = fmt.Sprintf("requirement %d: %s (hidden test)", t.Requirement, o.Failure)
		}
		safe = append(safe, all)
	}
	f.failed, f.detail = strings.Join(safe, "; "), strings.Join(full, "; ")
	return f, nil
}

// breaks makes sure that each of a late breaker's changes really breaks something,
// and that the tests notice it. The changes are tried side by side, n at a time.
func (w *work) breaks(ctx context.Context, f *findings, n int) error {
	type tried struct {
		problem string
		missed  bool
		err     error
	}
	out := make([]tried, len(w.wrong))
	room := make(chan struct{}, max(n, 1))
	var wg sync.WaitGroup
	for i, b := range w.wrong {
		wg.Go(func() {
			room <- struct{}{}
			defer func() { <-room }()
			t := &out[i]
			if t.problem, t.err = w.kind.Proves(ctx, w.ground, w.solution, b.Solution); t.err != nil || t.problem != "" {
				return
			}
			runs, err := w.kind.Run(ctx, w.ground, b.Solution, w.bodies, 1)
			if t.err = err; err != nil {
				return
			}
			if slices.ContainsFunc(runs, func(r []kind.Outcome) bool { return failed(r).Failure == kind.Rigged }) {
				t.problem = "it stops tests from failing at all"
				return
			}
			t.missed = !slices.ContainsFunc(runs, func(r []kind.Outcome) bool { return failed(r).Failure != "" })
		})
	}
	wg.Wait()
	for _, t := range out {
		if t.err != nil {
			return t.err
		}
	}
	for i, t := range out {
		if t.problem != "" {
			f.unbroken = fmt.Sprintf("change %d, for requirement %d: %s", i+1, w.wrong[i].Requirement, t.problem)
			return nil
		}
	}
	// All of them are reported, so that the tests can be mended in one go.
	var missed []string
	for i, b := range w.wrong {
		if !out[i].missed {
			continue
		}
		if len(missed) == 0 {
			missed = append(missed, fmt.Sprintf("every test passes although requirement %d is broken. The work with the change in it: %s", b.Requirement, b.Solution))
			continue
		}
		var said struct{ Why string }
		json.Unmarshal(b.Solution, &said)
		missed = append(missed, fmt.Sprintf("every test passes although requirement %d is broken: %s", b.Requirement, said.Why))
	}
	if len(missed) > 1 {
		missed[0] = fmt.Sprintf("The tests miss %d faults. The first: %s", len(missed), missed[0])
	}
	f.bad = strings.Join(missed, "\n\n")
	return nil
}

// failed returns the first failure among a test's repeats, or its last pass.
func failed(repeats []kind.Outcome) (o kind.Outcome) {
	for _, o = range repeats {
		if o.Failure != "" {
			return
		}
	}
	return
}

// testTheTests returns what is wrong with the tests, or "". QA sees the text, so
// it must say nothing about the solution. In an audit run it only finds the
// auditor's unfit tests, since those are not QA's to mend.
func (w *work) testTheTests(ctx context.Context, f *findings) (string, error) {
	answers := []json.RawMessage{w.kind.Empty(w.ground)}
	names := []string{"the empty answer"}
	for _, a := range w.wrong {
		if w.kind.Late() {
			break // those are tried later, against the finished work
		}
		answers = append(answers, a.Solution)
		names = append(names, fmt.Sprintf("a wrong answer for requirement %d: %s", a.Requirement, a.Solution))
	}
	audit := w.Purpose == "audit"
	covered := map[int]bool{}
	for _, t := range w.tests {
		covered[t.Requirement] = true
	}
	if r := missing(w.tested, covered); r != 0 && !audit {
		return fmt.Sprintf("requirement %d has no test", r), nil
	}
	for i, a := range answers {
		runs, err := w.kind.Run(ctx, w.ground, a, w.bodies, 2)
		if err != nil {
			return "", err
		}
		rejected := false
		for j, t := range w.tests {
			first, second := runs[j][0].Failure, runs[j][1].Failure
			if first == kind.Rigged || second == kind.Rigged {
				if !audit {
					return fmt.Sprintf("with test %d in place, no test can fail any more: tests must not change how tests are run", t.ID), nil
				}
				f.unfit[t.ID] = true
				continue
			}
			if first != second {
				if !audit {
					return fmt.Sprintf("test %d gives different results when repeated", t.ID), nil
				}
				f.unfit[t.ID] = true
			}
			rejected = rejected || first != ""
		}
		if !rejected && !audit && len(w.tested) > 0 && !(i == 0 && w.finishing) {
			return "every test passes " + names[i], nil
		}
	}
	return "", nil
}

// question counts the hidden tests that failed, and reports whether one has now
// failed twice without a ruling on it.
func question(ctx context.Context, tx *store.Tx, w *work, f findings) (bool, error) {
	var failed []int64
	for _, t := range w.tests {
		if t.Kind != "example" && f.results[t.ID].Failure != "" {
			failed = append(failed, t.ID)
		}
	}
	return store.CountFailures(tx, failed)
}

func (s *Server) finishRun(ctx context.Context, w *work, f findings) error {
	return s.db.Write(ctx, "test done "+w.Purpose, func(tx *store.Tx) error {
		p, err := engine.Lock(tx, w.Piece)
		if err != nil {
			return err
		}
		status := "passed"
		if f.bad != "" || f.failed != "" || f.unbroken != "" {
			status = "failed"
		}
		// A run that was cancelled, or taken over after its lease ran out, changes nothing.
		if ok, err := store.FinishRun(tx, w.ID, w.Lease, status, s.now()); err != nil || !ok {
			return err
		}
		for id, o := range f.results {
			if err := store.PutResult(tx, store.TestResult{RunID: w.ID, TestID: id, Passed: o.Failure == "", Failure: o.Failure, Got: o.Got}, false); err != nil {
				return err
			}
		}
		ev := engine.Change{Reason: f.failed, Detail: f.detail}
		questioned := false
		if w.Purpose == "testing" && f.failed != "" {
			if questioned, err = question(ctx, tx, w, f); err != nil {
				return err
			}
		}
		switch {
		case w.Purpose == "audit":
			for _, t := range w.tests {
				if err := store.Set[store.Test](tx, t.ID, store.Fields{"valid": !f.unfit[t.ID]}); err != nil {
					return err
				}
			}
			return nil // what they found counts once they have been checked against the spec
		case f.unbroken != "":
			ev.Event.Kind, ev.Reason = m.BreaksBad, f.unbroken
		case f.bad != "":
			ev.Event.Kind, ev.Reason = m.TestsBad, f.bad
		case w.Purpose == "breaking":
			ev.Event.Kind = m.BreaksCaught
		case w.Purpose == "landing" && f.failed != "":
			ev.Event.Kind = m.LandingFailed
			ev.Reason = "before landing: " + f.failed
		case w.Purpose == "landing":
			ev.Event.Kind = m.LandingPassed
			if _, err := store.SetWhere[store.Landing](tx, store.Where{"piece_id": w.Piece, "status": []string{"pending", "blocked"}}, store.Fields{"status": "landed"}); err != nil {
				return err
			}
		case questioned:
			ev.Event.Kind, ev.Reason = m.TestQuestioned, "a hidden test has failed twice; an auditor will say whether the test or the work is wrong"
		case f.failed != "":
			ev.Event.Kind = m.SolutionFailed
		default:
			ev.Event.Kind = m.TestingPassed
		}
		return engine.Apply(tx, p, ev, s.now())
	})
}
