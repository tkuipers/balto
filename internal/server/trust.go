package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	m "balto/internal/machine"
)

// Balto runs nothing of a project, and lets no agent read it, until its code has
// been checked. A project is trusted up to a commit. What Balto lands on that
// commit is trusted too. Any other commit makes the project unchecked, and the
// first step of its setup is to check it.

// checked is true in SQL for a project, named w, whose code may be worked on.
const checked = "(w.kind = 'toy' or (w.trusted <> '' and w.trusted = w.seen))"

// look records the newest commit of a project's trunk, and works out whether the
// project is still trusted. The caller holds no lock on any piece of the project.
func (s *Server) look(ctx context.Context, tx pgx.Tx, project int64, head string) error {
	var work, trusted, seen string
	if err := tx.QueryRow(ctx, "select kind, trusted, seen from projects where id = $1 for no key update", project).Scan(&work, &trusted, &seen); err != nil {
		return err
	}
	if work == "toy" || head == "" || s.cfg.Repos == nil {
		return nil
	}
	if seen != "" && head != seen && s.cfg.Repos.Ancestor(ctx, project, head, seen) {
		return nil // an older view of the trunk than one already seen
	}
	if _, err := tx.Exec(ctx, "update projects set seen = $2 where id = $1", project, head); err != nil {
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
			_, err := tx.Exec(ctx, "update projects set trusted = $2 where id = $1", project, head)
			return err
		}
	}
	return s.distrust(ctx, tx, project)
}

// landedOn reports whether Balto landed head, and everything between it and the
// trusted commit.
func landedOn(ctx context.Context, tx pgx.Tx, project int64, trusted, head string) (bool, error) {
	for c, n := head, 0; n < 10_000; n++ {
		if c == trusted {
			return true, nil
		}
		err := tx.QueryRow(ctx, `select l.base from landings l join pieces p on p.id = l.piece_id join runs r on r.id = p.run_id
			where r.project_id = $1 and l.commit = $2 and l.base <> '' order by l.id desc limit 1`, project, c).Scan(&c)
		if errors.Is(err, pgx.ErrNoRows) {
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
func (s *Server) distrust(ctx context.Context, tx pgx.Tx, project int64) error {
	var id int64
	err := tx.QueryRow(ctx, `select p.id from pieces p join runs r on r.id = p.run_id where r.project_id = $1 and p.kind = 'setup'
		and p.state not in ('accepted', 'withdrawn') and r.status in ('planning', 'active', 'paused') order by p.id limit 1`, project).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		var run int64
		err := tx.QueryRow(ctx, `select id from runs where project_id = $1 and status in ('planning', 'active', 'paused')
			order by status = 'paused', id desc limit 1`, project).Scan(&run)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		_, err = s.setupFor(ctx, tx, project, run, false, untrusted)
		return err
	} else if err != nil {
		return err
	}
	p, err := engine.Lock(ctx, tx, id, true)
	if err != nil {
		return err
	}
	if _, err := m.Next(p.Snap, m.Event{Kind: m.Untrusted}); err != nil {
		return nil // it is being checked already, or waits for the user
	}
	return engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.Untrusted}, Reason: untrusted}, s.now())
}

// trustedAt looks at a commit that a landing found at the tip of the trunk, and
// reports whether it is trusted.
func (s *Server) trustedAt(ctx context.Context, project int64, commit string) (ok bool, err error) {
	err = s.db.Tx(ctx, "look", func(tx pgx.Tx) error {
		if err := s.look(ctx, tx, project, commit); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "select trusted = $2 from projects where id = $1", project, commit).Scan(&ok)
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
	var trusted, commit string
	if err := c.tx.QueryRow(ctx, "select j.trusted, a.base from projects j, attempts a where j.id = $1 and a.id = $2", c.p.ProjectID, c.a.ID).
		Scan(&trusted, &commit); err != nil {
		return v, err
	}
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
	var commit string
	if err := c.tx.QueryRow(ctx, "select base from attempts where id = $1", c.a.ID).Scan(&commit); err != nil {
		return nil, err
	}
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
		if _, err := c.tx.Exec(ctx, "insert into concerns (project_id, piece_id, attempt_id, commit, path, problem, created_at) values ($1, $2, $3, $4, $5, $6, $7)",
			c.p.ProjectID, c.p.ID, c.a.ID, commit, x.File, x.Problem, c.s.now()); err != nil {
			return nil, err
		}
		found = append(found, x.File+": "+x.Problem)
	}
	if len(found) > 0 {
		return none{}, c.apply(ctx, m.ConcernsRaised, 0, "the check of the project's code found: "+strings.Join(found, "; "))
	}
	if _, err := c.tx.Exec(ctx, "update projects set trusted = $2 where id = $1", c.p.ProjectID, commit); err != nil {
		return nil, err
	}
	if err := c.apply(ctx, m.Vetted, 0, ""); err != nil {
		return nil, err
	}
	return none{}, c.s.lookAgain(ctx, c.tx, c.p.ProjectID)
}

// lookAgain works out once more whether the newest commit seen is trusted, now
// that an older one may have become so.
func (s *Server) lookAgain(ctx context.Context, tx pgx.Tx, project int64) error {
	var seen string
	if err := tx.QueryRow(ctx, "select seen from projects where id = $1", project).Scan(&seen); err != nil {
		return err
	}
	return s.look(ctx, tx, project, seen)
}

// Trust clears what a check of a project's code found. The user trusts the
// project as it was checked, and its setup goes on. Only the user can do this.
func (s *Server) Trust(ctx context.Context, project string) error {
	return s.db.Tx(ctx, "trust", func(tx pgx.Tx) error {
		var id int64
		err := tx.QueryRow(ctx, "select id from projects where name = $1 for no key update", project).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_found", "there is no project called %q", project)
		} else if err != nil {
			return err
		}
		var piece int64
		var commit string
		err = tx.QueryRow(ctx, `select c.piece_id, c.commit from concerns c join pieces p on p.id = c.piece_id
			where c.project_id = $1 and c.cleared_at is null and p.state = 'flagged' order by c.id desc limit 1`, id).Scan(&piece, &commit)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_flagged", "no concerns about %q wait for you", project)
		} else if err != nil {
			return err
		}
		p, err := engine.Lock(ctx, tx, piece, true)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "update concerns set cleared_at = $2 where piece_id = $1 and cleared_at is null", piece, s.now()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "update projects set trusted = $2 where id = $1", id, commit); err != nil {
			return err
		}
		if err := engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.Trusted}, Reason: "the user trusts the project as it is at commit " + commit}, s.now()); err != nil {
			return err
		}
		return s.lookAgain(ctx, tx, id)
	})
}
