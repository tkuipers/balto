package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	"balto/internal/kind"
	m "balto/internal/machine"
)

// land tests a piece on the newest commit, and puts it on the trunk. A record is
// written before the push, so whatever happens in between, the next try finds out
// whether the commit arrived, and never pushes it twice.
func (s *Server) land(ctx context.Context, w *work, l kind.Lander) error {
	retry := func(err error) error { return s.notRun(ctx, w, err) }

	done, err := s.arrived(ctx, w, l)
	if err != nil {
		return retry(err)
	}
	if done {
		return s.finishRun(ctx, w, findings{})
	}

	on, moved, conflict, err := l.Rebase(ctx, w.ground, w.solution)
	if err != nil {
		return retry(err)
	}
	if on.Base != "" {
		// Commits that nobody has checked are not run, and work is not landed on them.
		if ok, err := s.trustedAt(ctx, w.ground.Project, on.Base); err != nil {
			return retry(err)
		} else if !ok {
			return retry(s.waitForCheck(ctx, w))
		}
	}
	if conflict != "" {
		return s.conflict(ctx, w, on, conflict)
	}
	rebased := on.Base != w.ground.Base
	w.ground, w.solution = on, moved
	if p, ok := w.kind.(kind.Prover); ok {
		then, err := p.Inputs(ctx, w.ground.Project, w.recipeBase, w.ground.Recipe)
		if err != nil {
			return retry(err)
		}
		now, err := p.Inputs(ctx, w.ground.Project, w.ground.Base, w.ground.Recipe)
		if err != nil {
			return retry(err)
		}
		if then != now {
			return retry(s.waitForSetup(ctx, w, "the files that the project's environment is built from have changed since its recipe was proved"))
		}
	}
	f, err := w.run(ctx, s.cfg.LandingRepeats, s.cfg.Breaks)
	if err == nil && f.failed == "" {
		// Every test of the project, and its check, with the work in it.
		var problem string
		problem, err = w.kind.Inspect(ctx, w.ground, w.solution)
		var fault *kind.ProjectFault
		if errors.As(err, &fault) {
			return retry(s.waitForSetup(ctx, w, "without any work on it, the project's newest commit fails its own checks or tests: "+fault.Detail))
		}
		if problem != "" {
			f.failed, f.detail = problem, problem
		}
	}
	if err != nil {
		return retry(err)
	}
	if f.failed != "" {
		if rebased {
			if err := s.move(ctx, w); err != nil {
				return retry(err)
			}
		}
		return s.finishRun(ctx, w, f)
	}

	var tests []json.RawMessage
	for _, t := range w.tests {
		if t.Kind == "example" { // hidden tests never land
			tests = append(tests, t.Body)
		}
	}
	var title string
	var run int64
	if err := s.db.Tx(ctx, "title", func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "select s.title, p.run_id from specs s join pieces p on p.id = s.piece_id where p.id = $1 order by s.version desc limit 1", w.Piece).Scan(&title, &run)
	}); err != nil {
		return retry(err)
	}
	commit, err := l.Commit(ctx, w.ground, w.solution, tests, fmt.Sprintf("%s\n\nPiece %d of run %d.\n", strings.Join(strings.Fields(title), " "), w.Piece, run))
	if err != nil {
		return retry(err)
	}
	ready, err := s.record(ctx, w, f, commit)
	if err != nil {
		return retry(err)
	}
	if !ready {
		return nil // the piece is gone, or may not be accepted
	}

	how, detail, err := l.Push(ctx, w.ground.Project, commit)
	if err != nil {
		return retry(err)
	}
	if how != kind.Pushed {
		return s.notLanded(ctx, w, how, detail)
	}
	// What Balto landed on a trusted commit is trusted too.
	var seen error
	if s.cfg.Repos != nil {
		seen = s.db.Tx(ctx, "look", func(tx pgx.Tx) error { return s.look(ctx, tx, w.ground.Project, s.cfg.Repos.Head(w.ground.Project)) })
	}
	return errors.Join(s.finishRun(ctx, w, findings{results: f.results}), seen)
}

// waitForSetup makes the project work out its recipe again, unless that is already
// happening, and puts the landing back in the queue, where it waits for that.
func (s *Server) waitForSetup(ctx context.Context, w *work, why string) error {
	err := s.mine(ctx, w, "set up again", func(tx pgx.Tx, p *engine.Piece) error {
		if _, err := s.setupFor(ctx, tx, p.ProjectID, p.RunID, true, why); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "update test_runs set status = 'queued' where id = $1", w.ID)
		return err
	})
	if err != nil {
		return err
	}
	return errWaits
}

// waitForCheck puts a landing back in the queue, where it waits until the
// project's code has been checked.
func (s *Server) waitForCheck(ctx context.Context, w *work) error {
	err := s.mine(ctx, w, "wait for the check", func(tx pgx.Tx, p *engine.Piece) error {
		_, err := tx.Exec(ctx, "update test_runs set status = 'queued' where id = $1", w.ID)
		return err
	})
	if err != nil {
		return err
	}
	return errWaits
}

// errWaits means that a test run has gone back in the queue, and nothing failed.
var errWaits = errors.New("it waits")

// arrived reports whether an earlier try got its commit onto the trunk.
func (s *Server) arrived(ctx context.Context, w *work, l kind.Lander) (bool, error) {
	var commit string
	err := s.db.Tx(ctx, "landing seen", func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "select commit from landings where piece_id = $1 and result_id = $2 and status in ('pending', 'blocked', 'landed')", w.Piece, w.Result).Scan(&commit)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	yes, err := l.Landed(ctx, w.ground.Project, commit)
	if err != nil || yes {
		return yes, err
	}
	return false, s.db.Tx(ctx, "landing dropped", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "update landings set status = 'moved' where piece_id = $1 and status in ('pending', 'blocked')", w.Piece)
		return err
	})
}

// mine runs fn if this run still counts, with the piece and its project locked.
func (s *Server) mine(ctx context.Context, w *work, name string, fn func(pgx.Tx, *engine.Piece) error) error {
	return s.db.Tx(ctx, name, func(tx pgx.Tx) error {
		p, err := engine.Lock(ctx, tx, w.Piece, true)
		if err != nil {
			return err
		}
		var yes bool
		if err := tx.QueryRow(ctx, "select status = 'running' and lease = $2 from test_runs where id = $1 for no key update", w.ID, w.Lease).Scan(&yes); err != nil || !yes {
			return err
		}
		return fn(tx, p)
	})
}

// move puts the piece on the commit that its solution was just tried on.
func (s *Server) move(ctx context.Context, w *work) error {
	return s.mine(ctx, w, "move", func(tx pgx.Tx, p *engine.Piece) error {
		_, err := tx.Exec(ctx, "update pieces set base = $2, stub = $3 where id = $1", p.ID, w.ground.Base, w.ground.Empty)
		return err
	})
}

func (s *Server) conflict(ctx context.Context, w *work, on kind.Ground, why string) error {
	return s.mine(ctx, w, "conflict", func(tx pgx.Tx, p *engine.Piece) error {
		if _, err := tx.Exec(ctx, "update test_runs set status = 'failed', ended_at = $2 where id = $1", w.ID, s.now()); err != nil {
			return err
		}
		p.Base, p.Stub = on.Base, on.Empty
		return engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.Conflict, NeedPlan: on.Base == ""}, Reason: why}, s.now())
	})
}

// record writes down the commit that is about to be pushed. It makes the final
// check first: once something is on the trunk, it is too late for that.
func (s *Server) record(ctx context.Context, w *work, f findings, commit string) (ready bool, err error) {
	err = s.mine(ctx, w, "landing recorded", func(tx pgx.Tx, p *engine.Piece) error {
		ready = false
		for id, o := range f.results {
			if _, err := tx.Exec(ctx, "insert into test_results values ($1, $2, $3, $4, $5) on conflict (run_id, test_id) do update set passed = excluded.passed, failure = excluded.failure, got = excluded.got",
				w.ID, id, o.Failure == "", o.Failure, o.Got); err != nil {
				return err
			}
		}
		// The check wants to see this run passed, which it has; only the push is left.
		if _, err := tx.Exec(ctx, "update test_runs set status = 'passed' where id = $1", w.ID); err != nil {
			return err
		}
		problems, err := engine.AcceptProblems(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		if len(problems) > 0 {
			return engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.LandingPassed}}, s.now()) // which refuses it, and says why
		}
		if _, err := tx.Exec(ctx, "update test_runs set status = 'running' where id = $1", w.ID); err != nil {
			return err
		}
		ready = true
		_, err = tx.Exec(ctx, "insert into landings (piece_id, result_id, commit, at, base) values ($1, $2, $3, $4, $5)", p.ID, w.Result, commit, s.now(), w.ground.Base)
		return err
	})
	return
}

// notLanded puts a landing off: at once if the trunk moved, and for a while if the user has to do something.
func (s *Server) notLanded(ctx context.Context, w *work, how, detail string) error {
	return s.mine(ctx, w, "not landed", func(tx pgx.Tx, p *engine.Piece) error {
		if _, err := tx.Exec(ctx, "update landings set status = $2, detail = $3 where piece_id = $1 and status = 'pending'", p.ID, how, detail); err != nil {
			return err
		}
		until := s.now()
		if how == kind.Blocked {
			until = until.Add(s.cfg.Retry)
		}
		_, err := tx.Exec(ctx, "update test_runs set lease_until = $2 where id = $1", w.ID, until)
		return err
	})
}
