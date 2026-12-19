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

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	"balto/internal/kind"
	m "balto/internal/machine"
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
	return s.db.Tx(ctx, "recover", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "update test_runs set status = 'queued' where status = 'running'")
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
	return s.db.Tx(ctx, "test later", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "update test_runs set lease_until = $3 where id = $1 and lease = $2 and status = 'running'", w.ID, w.Lease, s.now().Add(wait))
		return err
	})
}

var errIdle = errors.New("no test run is waiting")

// claimRun takes the oldest test run that may start. Nothing of a project is run
// until its code is checked, and nothing but a recipe's proof while its recipe is
// being worked out. A project lands one piece at a time, in the order they became
// ready. One server claims one run at a time, so what another claim has just
// taken is always seen.
func (s *Server) claimRun(ctx context.Context) (*work, error) {
	// Most of the time nothing waits, and finding that out needs no transaction.
	var waiting bool
	if err := s.db.Pool.QueryRow(ctx, "select exists (select from test_runs where status = 'queued' or (status = 'running' and lease_until <= $1))", s.now()).Scan(&waiting); err != nil || !waiting {
		return nil, err
	}
	s.claiming.Lock()
	defer s.claiming.Unlock()
	var w *work
	err := s.db.Tx(ctx, "test claim", func(tx pgx.Tx) error {
		w = &work{}
		now := s.now()
		err := tx.QueryRow(ctx, `update test_runs set status = 'running', lease = lease + 1, lease_until = $2 where id = (
				select t.id from test_runs t join pieces p on p.id = t.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
				where (r.status = 'active' or (r.status = 'planning' and p.kind = 'setup')) and `+checked+`

					and (t.status = 'queued' or (t.status = 'running' and t.lease_until <= $1))
					and (t.purpose = 'proving' or not exists (select from pieces q join runs u on u.id = q.run_id
						where u.project_id = r.project_id and q.kind = 'setup' and q.state not in ('accepted', 'withdrawn')))
					and (t.purpose <> 'landing' or not exists (select from test_runs o join pieces q on q.id = o.piece_id join runs u on u.id = q.run_id
						where u.project_id = r.project_id and o.purpose = 'landing' and o.id <> t.id and o.status in ('queued', 'running')
							and ((o.id < t.id and u.status = 'active') or (o.status = 'running' and o.lease_until > $1))))
				order by t.id limit 1 for no key update of t skip locked)
			returning id, piece_id, result_id, purpose, attempt_id, tests_attempt, lease`, now, now.Add(s.cfg.RunLease)).
			Scan(&w.ID, &w.Piece, &w.Result, &w.Purpose, &w.Attempt, &w.TestsAttempt, &w.Lease)
		if errors.Is(err, pgx.ErrNoRows) {
			return errIdle // nothing to commit
		}
		if err != nil {
			return err
		}
		return s.load(ctx, tx, w)
	})
	if errors.Is(err, errIdle) {
		return nil, nil
	}
	return w, err
}

func (s *Server) load(ctx context.Context, tx pgx.Tx, w *work) error {
	var work string
	err := tx.QueryRow(ctx, `select r.solution, r.failing, j.kind, j.id, p.base, p.stub, exists (select from pieces where parent_id = p.id and state <> 'withdrawn'),
			j.recipe_base, (select solution from results where id = j.recipe_id)
		from results r join pieces p on p.id = r.piece_id
		join runs u on u.id = p.run_id join projects j on j.id = u.project_id where r.id = $1`, w.Result).Scan(&w.solution, &w.failing, &work, &w.ground.Project, &w.ground.Base, &w.ground.Empty, &w.finishing,
		&w.recipeBase, &w.ground.Recipe)
	if err != nil {
		return err
	}
	if w.kind, err = s.kind(work); err != nil {
		return err
	}
	// An audit run tries only that attempt's new tests.
	sql, arg := "select id, kind, requirement, body, already_passes from ("+engine.ActiveTests+") t order by id", w.Piece
	if w.Purpose == "audit" {
		sql, arg = "select id, kind, requirement, body, already_passes from tests where attempt_id = $1 and valid is null order by id", *w.Attempt
	}
	rows, err := tx.Query(ctx, sql, arg)
	if err != nil {
		return err
	}
	if w.tests, err = pgx.CollectRows(rows, pgx.RowToStructByPos[TestCase]); err != nil {
		return err
	}
	for _, t := range w.tests {
		w.bodies = append(w.bodies, t.Body)
	}
	if rows, err = tx.Query(ctx, `select a.requirement, a.solution from wrong_answers a join pieces p on p.wrong_attempt = a.attempt_id
		where p.id = $1 order by a.id`, w.Piece); err != nil {
		return err
	}
	if w.wrong, err = pgx.CollectRows(rows, pgx.RowToStructByPos[wrongAnswer]); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `select number from requirements where not judged and spec_id =
		(select id from specs where piece_id = $1 order by version desc limit 1) order by number`, w.Piece)
	if err != nil {
		return err
	}
	w.tested, err = pgx.CollectRows(rows, pgx.RowTo[int])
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
func question(ctx context.Context, tx pgx.Tx, w *work, f findings) (bool, error) {
	var failed []int64
	for _, t := range w.tests {
		if t.Kind != "example" && f.results[t.ID].Failure != "" {
			failed = append(failed, t.ID)
		}
	}
	tag, err := tx.Exec(ctx, "update tests set failed_times = failed_times + 1 where id = any($1) and not ruled", failed)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	tag, err = tx.Exec(ctx, "update tests set questioned = true where id = any($1) and not ruled and failed_times >= 2", failed)
	return tag.RowsAffected() > 0, err
}

func (s *Server) finishRun(ctx context.Context, w *work, f findings) error {
	return s.db.Tx(ctx, "test done "+w.Purpose, func(tx pgx.Tx) error {
		p, err := engine.Lock(ctx, tx, w.Piece, w.Purpose == "landing")
		if err != nil {
			return err
		}
		status := "passed"
		if f.bad != "" || f.failed != "" || f.unbroken != "" {
			status = "failed"
		}
		// A run that was cancelled, or taken over after its lease ran out, changes nothing.
		tag, err := tx.Exec(ctx, "update test_runs set status = $3, ended_at = $4 where id = $1 and lease = $2 and status = 'running'",
			w.ID, w.Lease, status, s.now())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		for id, o := range f.results {
			if _, err := tx.Exec(ctx, "insert into test_results values ($1, $2, $3, $4, $5) on conflict do nothing", w.ID, id, o.Failure == "", o.Failure, o.Got); err != nil {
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
				if _, err := tx.Exec(ctx, "update tests set valid = $2 where id = $1", t.ID, !f.unfit[t.ID]); err != nil {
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
			if _, err := tx.Exec(ctx, "update landings set status = 'landed' where piece_id = $1 and status in ('pending', 'blocked')", w.Piece); err != nil {
				return err
			}
		case questioned:
			ev.Event.Kind, ev.Reason = m.TestQuestioned, "a hidden test has failed twice; an auditor will say whether the test or the work is wrong"
		case f.failed != "":
			ev.Event.Kind = m.SolutionFailed
		default:
			ev.Event.Kind = m.TestingPassed
		}
		return engine.Apply(ctx, tx, p, ev, s.now())
	})
}
