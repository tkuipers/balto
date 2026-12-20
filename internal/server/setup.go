package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"balto/internal/engine"
	"balto/internal/kind"
	m "balto/internal/machine"
	"balto/internal/store"
)

// setupTitle names every setup piece.
const setupTitle = "Find out how the project is built and tested"

// setupFor returns the setup piece that a project's work must wait for, or 0. It
// makes one in the run if the project has no proved recipe, if its code is not
// checked, or if again is set, and none is at work already.
func (s *Server) setupFor(ctx context.Context, tx *store.Tx, project, run int64, again bool, why string) (int64, error) {
	j, err := store.Get[store.Project](tx, project)
	if err != nil {
		return 0, err
	}
	work, proved, unchecked := j.Kind, j.RecipeID != nil, !(j.Kind == "toy" || (j.Trusted != "" && j.Trusted == j.Seen))
	if work == "toy" {
		return 0, nil
	}
	id, err := store.OpenSetup(tx, project)
	if err == nil || !errors.Is(err, store.ErrNotFound) {
		return id, err
	}
	if proved && !again && !unchecked {
		return 0, nil
	}
	// With a proved recipe, a piece made only because the code is unchecked just checks it.
	row := store.Piece{RunID: run, Kind: "setup", CreatedAt: s.now(), CheckOnly: proved && !again}
	if err := store.Add(tx, &row); err != nil {
		return 0, err
	}
	id = row.ID
	if _, _, err := s.saveSpec(ctx, tx, id, Spec{Title: setupTitle}, "server", nil); err != nil {
		return 0, err
	}
	p, err := engine.Lock(tx, id)
	if err != nil {
		return 0, err
	}
	return id, engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.Created}, Reason: why}, s.now())
}

// withdrawSetup withdraws the setup pieces of a run that will never run.
func (s *Server) withdrawSetup(ctx context.Context, tx *store.Tx, run int64, reason string) error {
	setups, err := store.OpenSetups(tx, run)
	if err != nil {
		return err
	}
	for _, id := range setups {
		p, err := engine.Lock(tx, id)
		if err != nil {
			return err
		}
		if err := engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.RunCancelled}, Reason: reason}, s.now()); err != nil {
			return err
		}
	}
	return nil
}

// getSetup shows a setup job the recipe it handed in last, or the project's, and
// why earlier ones were refused.
func (c *call) getSetup(ctx context.Context, v PieceView) (PieceView, error) {
	v.Guidance = c.p.Guidance
	last, err := store.First[store.Result](c.tx, store.Where{"piece_id": c.p.ID}, "id desc")
	if err == nil {
		v.Recipe = last.Solution
	} else if !errors.Is(err, store.ErrNotFound) {
		return v, err
	}
	v.Failures, err = store.SetupReasons(c.tx, c.p.ID, string(m.Preparer))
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
	mine, err := store.Get[store.Attempt](c.tx, c.a.ID)
	if err != nil {
		return nil, err
	}
	c.p.Base = mine.Base
	r := store.Result{PieceID: c.p.ID, AttemptID: c.a.ID, Solution: in.Recipe, Failing: strings.TrimSpace(in.Failing), CreatedAt: c.s.now()}
	if err := store.Add(c.tx, &r); err != nil {
		return nil, err
	}
	return none{}, c.apply(ctx, m.RecipeSubmitted, r.ID, "")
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
	return s.db.Write(ctx, "test done proving", func(tx *store.Tx) error {
		piece, err := engine.Lock(tx, w.Piece)
		if err != nil {
			return err
		}
		status := "failed"
		if ev.Event.Kind == m.RecipeProved {
			status = "passed"
		}
		if ok, err := store.FinishRun(tx, w.ID, w.Lease, status, s.now()); err != nil || !ok {
			return err
		}
		return engine.Apply(tx, piece, ev, s.now())
	})
}
