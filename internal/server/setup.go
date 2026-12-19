package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	"balto/internal/kind"
	m "balto/internal/machine"
)

// setupTitle names every setup piece.
const setupTitle = "Find out how the project is built and tested"

// setupFor returns the setup piece that a project's work must wait for, or 0. It
// makes one in the run if the project has no proved recipe, if its code is not
// checked, or if again is set, and none is at work already.
func (s *Server) setupFor(ctx context.Context, tx pgx.Tx, project, run int64, again bool, why string) (int64, error) {
	var work string
	var proved, unchecked bool
	if err := tx.QueryRow(ctx, "select w.kind, w.recipe_id is not null, not "+checked+" from projects w where w.id = $1", project).Scan(&work, &proved, &unchecked); err != nil {
		return 0, err
	}
	if work == "toy" {
		return 0, nil
	}
	var id int64
	err := tx.QueryRow(ctx, `select p.id from pieces p join runs r on r.id = p.run_id where r.project_id = $1 and p.kind = 'setup'
		and p.state not in ('accepted', 'withdrawn') and r.status in ('planning', 'active', 'paused') order by p.id limit 1`, project).Scan(&id)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return id, err
	}
	if proved && !again && !unchecked {
		return 0, nil
	}
	// With a proved recipe, a piece made only because the code is unchecked just checks it.
	if err := tx.QueryRow(ctx, "insert into pieces (run_id, kind, created_at, check_only) values ($1, 'setup', $2, $3) returning id", run, s.now(), proved && !again).Scan(&id); err != nil {
		return 0, err
	}
	if _, _, err := s.saveSpec(ctx, tx, id, Spec{Title: setupTitle}, "server", nil); err != nil {
		return 0, err
	}
	p, err := engine.Lock(ctx, tx, id, false)
	if err != nil {
		return 0, err
	}
	return id, engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.Created}, Reason: why}, s.now())
}

// withdrawSetup withdraws the setup pieces of a run that will never run.
func (s *Server) withdrawSetup(ctx context.Context, tx pgx.Tx, run int64, reason string) error {
	setups, err := ids(ctx, tx, "select id from pieces where run_id = $1 and kind = 'setup' and state not in ('accepted', 'withdrawn') order by id", run)
	if err != nil {
		return err
	}
	for _, id := range setups {
		p, err := engine.Lock(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if err := engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.RunCancelled}, Reason: reason}, s.now()); err != nil {
			return err
		}
	}
	return nil
}

// getSetup shows a setup job the recipe it handed in last, or the project's, and
// why earlier ones were refused.
func (c *call) getSetup(ctx context.Context, v PieceView) (PieceView, error) {
	v.Guidance = c.p.Guidance
	var last json.RawMessage
	err := c.tx.QueryRow(ctx, "select solution from results where piece_id = $1 order by id desc limit 1", c.p.ID).Scan(&last)
	if err == nil {
		v.Recipe = last
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return v, err
	}
	rows, err := c.tx.Query(ctx, `select reason from transitions where piece_id = $1 and reason <> '' and (charged = $2 or event = 'created') order by id`,
		c.p.ID, m.Preparer)
	if err != nil {
		return v, err
	}
	v.Failures, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return v, err
}

func (c *call) submitRecipe(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		Recipe  json.RawMessage `json:"recipe"`
		Failing string          `json:"failing"` // what is wrong with the project itself, if its own checks or tests fail
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	k, err := c.s.kind(c.p.Work)
	if err != nil {
		return nil, err
	}
	p, ok := k.(kind.Prover)
	if !ok {
		return nil, refuse("not_allowed", "%s work has no recipe", c.p.Work)
	}
	if err := p.CheckRecipe(in.Recipe); err != nil {
		return nil, refuse("bad_recipe", "%v", err)
	}
	if e := tooLong("failing", in.Failing, objectionWords); e != nil {
		return nil, e
	}
	if err := c.tx.QueryRow(ctx, "select base from attempts where id = $1", c.a.ID).Scan(&c.p.Base); err != nil {
		return nil, err
	}
	var id int64
	if err := c.tx.QueryRow(ctx, "insert into results (piece_id, attempt_id, solution, failing, created_at) values ($1, $2, $3, $4, $5) returning id",
		c.p.ID, c.a.ID, in.Recipe, strings.TrimSpace(in.Failing), c.s.now()).Scan(&id); err != nil {
		return nil, err
	}
	return none{}, c.apply(ctx, m.RecipeSubmitted, id, "")
}

// prove builds a recipe's environment and tries it on the commit it was made for.
// A recipe is trusted only once the server itself has done that.
func (s *Server) prove(ctx context.Context, w *work) error {
	p, ok := w.kind.(kind.Prover)
	if !ok {
		return errors.Join(errors.New("this kind of work has no recipe"), s.later(ctx, w, s.cfg.Retry))
	}
	problem, failing, err := p.Prove(ctx, w.ground.Project, w.ground.Base, w.solution)
	if err != nil {
		return errors.Join(err, s.later(ctx, w, s.cfg.Retry))
	}
	ev := engine.Change{Event: m.Event{Kind: m.RecipeProved}}
	switch {
	case problem != "":
		ev.Event.Kind, ev.Reason = m.RecipeRefused, "the server tried the recipe: "+problem
	case failing != "" && w.failing != "":
		ev.Event.Kind = m.ProjectBroken
		ev.Reason = "the project's newest commit fails its own checks or tests, so nothing can be built on it until that is mended. Its agent says: " +
			w.failing + "\n\n" + failing
	case failing != "":
		ev.Event.Kind = m.RecipeRefused
		ev.Reason = "the server tried the recipe on the newest commit, and it fails there: " + failing +
			"\n\nIf the project itself is broken, and not the recipe, hand it in again with failing, and say what is wrong."
	}
	return s.db.Tx(ctx, "test done proving", func(tx pgx.Tx) error {
		piece, err := engine.Lock(ctx, tx, w.Piece, true)
		if err != nil {
			return err
		}
		status := "failed"
		if ev.Event.Kind == m.RecipeProved {
			status = "passed"
		}
		tag, err := tx.Exec(ctx, "update test_runs set status = $3, ended_at = $4 where id = $1 and lease = $2 and status = 'running'", w.ID, w.Lease, status, s.now())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return engine.Apply(ctx, tx, piece, ev, s.now())
	})
}
