package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/store"
)

// Balto runs nothing of a project, and lets no agent read it, until its code has
// been checked. A project is trusted up to a commit. What Balto lands on that
// commit is trusted too. Any other commit makes the project unchecked, and the
// first step of its setup is to check it.

// look records the newest commit of a project's trunk, and works out whether the
// project is still trusted. The caller has read no piece of the project.
func (s *Server) look(ctx context.Context, tx *store.Tx, project int64, head string) error {
	j, err := store.Get[store.Project](tx, project)
	if err != nil {
		return err
	}
	work, trusted, seen := j.Kind, j.Trusted, j.Seen
	if work == "toy" || head == "" || s.cfg.Repos == nil {
		return nil
	}
	if seen != "" && head != seen && s.cfg.Repos.Ancestor(ctx, project, head, seen) {
		return nil // an older view of the trunk than one already seen
	}
	if err := store.Set[store.Project](tx, project, store.Fields{"seen": head}); err != nil {
		return err
	}
	if head == trusted {
		return nil
	}
	if trusted != "" {
		ours, err := landedOn(ctx, tx, project, trusted, head)
		if err != nil {
			return err
		}
		if ours {
			return store.Set[store.Project](tx, project, store.Fields{"trusted": head})
		}
	}
	return s.distrust(ctx, tx, project)
}

// landedOn reports whether Balto landed head, and everything between it and the
// trusted commit.
func landedOn(ctx context.Context, tx *store.Tx, project int64, trusted, head string) (bool, error) {
	for c, n := head, 0; n < 10_000; n++ {
		if c == trusted {
			return true, nil
		}
		var err error
		c, err = store.LandedOn(tx, project, c)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	return false, nil
}

const untrusted = "the trunk has commits that did not come from Balto, and nobody has checked them"

// distrust has the project's setup check its code, unless that is already
// happening or waits for the user. Without a run in progress, the next
// conversation about the project starts it.
func (s *Server) distrust(ctx context.Context, tx *store.Tx, project int64) error {
	id, err := store.OpenSetup(tx, project)
	if errors.Is(err, store.ErrNotFound) {
		run, err := store.RunForSetup(tx, project)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		_, err = s.setupFor(ctx, tx, project, run, false, untrusted)
		return err
	} else if err != nil {
		return err
	}
	p, err := engine.Lock(tx, id)
	if err != nil {
		return err
	}
	if _, err := m.Next(p.Snap, m.Event{Kind: m.Untrusted}); err != nil {
		return nil // it is being checked already, or waits for the user
	}
	return engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.Untrusted}, Reason: untrusted}, s.now())
}

// trustedAt looks at a commit that a landing found at the tip of the trunk, and
// reports whether it is trusted.
func (s *Server) trustedAt(ctx context.Context, project int64, commit string) (ok bool, err error) {
	err = s.db.Write(ctx, "look", func(tx *store.Tx) error {
		if err := s.look(ctx, tx, project, commit); err != nil {
			return err
		}
		j, err := store.Get[store.Project](tx, project)
		ok = err == nil && j.Trusted == commit
		return err
	})
	return
}

// Concern is something that makes a project unsafe to work on unattended.
type Concern struct {
	File    string `json:"file"`
	Problem string `json:"problem"`
}

// getVet shows a check of the code what changed since the last check, if there was one.
func (c *call) getVet(ctx context.Context, v PieceView) (PieceView, error) {
	v.Recipe = nil
	j, err := store.Get[store.Project](c.tx, c.p.ProjectID)
	if err != nil {
		return v, err
	}
	mine, err := store.Get[store.Attempt](c.tx, c.a.ID)
	if err != nil {
		return v, err
	}
	trusted, commit := j.Trusted, mine.Base
	if trusted == "" || c.s.cfg.Repos == nil {
		return v, nil
	}
	changed, err := c.s.cfg.Repos.Changed(ctx, c.p.ProjectID, trusted, commit)
	if err != nil {
		return v, nil // the whole project is checked instead
	}
	v.Checked, v.Changed = trusted, changed
	if v.Changed == nil {
		v.Changed = []string{}
	}
	return v, nil
}

// submitConcerns ends a check of the project's code. With no concerns, the project
// is trusted at the commit that was checked. Otherwise all work on it waits for the user.
func (c *call) submitConcerns(ctx context.Context, args json.RawMessage) (any, error) {
	var in struct {
		Concerns *[]Concern `json:"concerns"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if in.Concerns == nil {
		return nil, refuse("bad_arguments", "give the list of concerns; an empty list means that you found none")
	}
	mine, err := store.Get[store.Attempt](c.tx, c.a.ID)
	if err != nil {
		return nil, err
	}
	commit := mine.Base
	var found []string
	for i, x := range *in.Concerns {
		x.File, x.Problem = strings.TrimSpace(x.File), strings.TrimSpace(x.Problem)
		if x.File == "" || x.Problem == "" {
			return nil, refuse("bad_arguments", "concern %d needs a file and a problem", i+1)
		}
		if e := tooLong(fmt.Sprintf("concern %d", i+1), x.Problem, objectionWords); e != nil {
			return nil, e
		}
		if c.s.cfg.Repos != nil && !c.s.cfg.Repos.Has(ctx, c.p.ProjectID, commit, x.File) {
			return nil, refuse("bad_arguments", "concern %d: %s is not a file or folder of the project", i+1, x.File)
		}
		if err := store.Add(c.tx, &store.Concern{ProjectID: c.p.ProjectID, PieceID: c.p.ID, AttemptID: c.a.ID, Commit: commit, Path: x.File,
			Problem: x.Problem, CreatedAt: c.s.now()}); err != nil {
			return nil, err
		}
		found = append(found, x.File+": "+x.Problem)
	}
	if len(found) > 0 {
		return none{}, c.apply(ctx, m.ConcernsRaised, 0, "the check of the project's code found: "+strings.Join(found, "; "))
	}
	if err := store.Set[store.Project](c.tx, c.p.ProjectID, store.Fields{"trusted": commit}); err != nil {
		return nil, err
	}
	if err := c.apply(ctx, m.Vetted, 0, ""); err != nil {
		return nil, err
	}
	return none{}, c.s.lookAgain(ctx, c.tx, c.p.ProjectID)
}

// lookAgain works out once more whether the newest commit seen is trusted, now
// that an older one may have become so.
func (s *Server) lookAgain(ctx context.Context, tx *store.Tx, project int64) error {
	j, err := store.Get[store.Project](tx, project)
	if err != nil {
		return err
	}
	return s.look(ctx, tx, project, j.Seen)
}

// Trust clears what a check of a project's code found. The user trusts the
// project as it was checked, and its setup goes on. Only the user can do this.
func (s *Server) Trust(ctx context.Context, project string) error {
	return s.db.Write(ctx, "trust", func(tx *store.Tx) error {
		j, err := store.First[store.Project](tx, store.Where{"name": project})
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_found", "there is no project called %q", project)
		} else if err != nil {
			return err
		}
		id := j.ID
		concern, err := store.Flag(tx, id)
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_flagged", "no concerns about %q wait for you", project)
		} else if err != nil {
			return err
		}
		piece, commit := concern.PieceID, concern.Commit
		p, err := engine.Lock(tx, piece)
		if err != nil {
			return err
		}
		if _, err := store.SetWhere[store.Concern](tx, store.Where{"piece_id": piece, "cleared_at": nil}, store.Fields{"cleared_at": s.now()}); err != nil {
			return err
		}
		if err := store.Set[store.Project](tx, id, store.Fields{"trusted": commit}); err != nil {
			return err
		}
		if err := engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.Trusted}, Reason: "the user trusts the project as it is at commit " + commit}, s.now()); err != nil {
			return err
		}
		return s.lookAgain(ctx, tx, id)
	})
}
