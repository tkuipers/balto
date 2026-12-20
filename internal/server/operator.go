package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/repo"
	"balto/internal/store"
)

// The operator's actions. They are reachable only through the private socket.

func taken(err error) bool { return store.IsConflict(err) }

// CreateProject makes a project for toy work.
func (s *Server) CreateProject(ctx context.Context, name string) (id int64, err error) {
	return s.AddProject(ctx, ProjectRequest{Name: name})
}

// ProjectRequest describes a new project. With a repository, it is about code.
type ProjectRequest struct {
	Name  string `json:"name"`
	Repo  string `json:"repo,omitempty"`
	Trunk string `json:"trunk,omitempty"`
	// Budget is the most it may spend, in dollars at API prices. 0 means no limit.
	Budget float64 `json:"budget_usd,omitempty"`
}

func (s *Server) AddProject(ctx context.Context, q ProjectRequest) (id int64, err error) {
	name, work := q.Name, "toy"
	if q.Trunk == "" {
		q.Trunk = "main"
	}
	if q.Repo != "" {
		if work = "code"; s.cfg.Repos == nil {
			return 0, refuse("bad_request", "this server has nowhere to keep repositories")
		}
	}
	if strings.TrimSpace(name) == "" {
		return 0, refuse("bad_request", "a project needs a name")
	}
	if q.Budget < 0 {
		return 0, refuse("bad_request", "a budget cannot be negative")
	}
	err = s.db.Write(ctx, "create project", func(tx *store.Tx) error {
		p := store.Project{Name: name, CreatedAt: s.now(), Kind: work, Repo: q.Repo, Trunk: q.Trunk}
		if q.Budget != 0 {
			p.BudgetUSD = &q.Budget
		}
		err := store.Add(tx, &p)
		id = p.ID
		return err
	})
	if err == nil && q.Repo != "" {
		if err = s.cfg.Repos.Add(ctx, id, q.Repo, q.Trunk); err != nil {
			bad := err
			err = s.db.Write(ctx, "drop project", func(tx *store.Tx) error {
				_, err := store.Delete[store.Project](tx, store.Where{"id": id})
				return err
			})
			if err == nil {
				err = refuse("bad_repo", "cannot use that repository: %v", bad)
			}
		} else if err = repo.Welcome(ctx, q.Repo); err == nil {
			// Nothing of it is trusted yet.
			err = s.db.Write(ctx, "look", func(tx *store.Tx) error { return s.look(ctx, tx, id, s.cfg.Repos.Head(id)) })
		}
	}
	if taken(err) {
		err = refuse("exists", "there is already a project called %q", name)
	}
	return
}

// SetBudget changes what a project may spend. 0 takes the limit away.
func (s *Server) SetBudget(ctx context.Context, project string, usd float64) error {
	if usd < 0 {
		return refuse("bad_request", "a budget cannot be negative")
	}
	return s.db.Write(ctx, "set budget", func(tx *store.Tx) error {
		var budget *float64
		if usd != 0 {
			budget = &usd
		}
		n, err := store.SetWhere[store.Project](tx, store.Where{"name": project}, store.Fields{"budget_usd": budget})
		if err == nil && n == 0 {
			return refuse("not_found", "there is no project called %q", project)
		}
		return err
	})
}

func (s *Server) AddWorker(ctx context.Context, name string) (token string, err error) {
	if strings.TrimSpace(name) == "" {
		return "", refuse("bad_request", "a worker needs a name")
	}
	token, h := newToken()
	err = s.db.Write(ctx, "add worker", func(tx *store.Tx) error {
		return store.Add(tx, &store.Worker{Name: name, TokenHash: h, CreatedAt: s.now()})
	})
	if taken(err) {
		err = refuse("exists", "there is already a worker called %q", name)
	}
	if err != nil {
		token = ""
	}
	return
}

// RevokeWorker cancels a worker's token. Its jobs go back in the queue and no attempt is used.
func (s *Server) RevokeWorker(ctx context.Context, name string) error {
	var live []int64
	err := s.db.Write(ctx, "revoke worker", func(tx *store.Tx) error {
		w, err := store.First[store.Worker](tx, store.Where{"name": name})
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_found", "there is no worker called %q", name)
		} else if err != nil {
			return err
		}
		if err := store.Set[store.Worker](tx, w.ID, store.Fields{"revoked": true, "free": 0}); err != nil {
			return err
		}
		live, err = store.LiveAttempts(tx, w.ID)
		return err
	})
	if err != nil {
		return err
	}
	return s.stopAll(ctx, live, "the worker was revoked")
}

func (s *Server) stopAll(ctx context.Context, attempts []int64, reason string) error {
	for _, a := range attempts {
		if err := s.release(ctx, a, "stopped", reason); err != nil {
			return err
		}
	}
	return nil
}

// StartRun starts work on a spec at once, without a conversation. Only tests use it.
func (s *Server) StartRun(ctx context.Context, project string, spec Spec) (run, piece int64, err error) {
	if e := checkSpec(spec); e != nil {
		return 0, 0, e
	}
	text := spec.Title + " " + spec.OutOfScope
	for _, r := range spec.Requirements {
		text += " " + r.Text
	}
	if e := tooLong("the spec", text, specWords); e != nil {
		return 0, 0, e
	}
	err = s.db.Write(ctx, "start run", func(tx *store.Tx) error {
		now := s.now()
		j, err := store.First[store.Project](tx, store.Where{"name": project})
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_found", "there is no project called %q", project)
		} else if err != nil {
			return err
		}
		r := store.Run{ProjectID: j.ID, Status: "active", CreatedAt: now}
		if err := store.Add(tx, &r); err != nil {
			return err
		}
		run = r.ID
		piece, err = s.newGoal(ctx, tx, run, spec, nil)
		return err
	})
	return
}

// SetRun pauses, resumes, stops or cancels a run.
func (s *Server) SetRun(ctx context.Context, run int64, action string) error {
	var live []int64
	err := s.db.Write(ctx, action+" run", func(tx *store.Tx) error {
		r, err := store.Get[store.Run](tx, run)
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_found", "there is no run %d", run)
		} else if err != nil {
			return err
		}
		status := r.Status
		if status == "finished" || status == "cancelled" {
			return refuse("run_over", "run %d is already %s", run, status)
		}
		if status == "planning" && action != "cancel" {
			return refuse("planning", "run %d is still being planned", run)
		}
		to := map[string]string{"pause": "paused", "stop": "paused", "resume": "active", "cancel": "cancelled"}[action]
		if to == "" {
			return refuse("bad_request", "unknown action %q", action)
		}
		switch action {
		case "stop":
			if live, err = store.LiveAttemptsOfRun(tx, run); err != nil {
				return err
			}
		case "cancel":
			pieces, err := store.OpenPieces(tx, run)
			if err != nil {
				return err
			}
			for _, id := range pieces {
				p, err := engine.Lock(tx, id)
				if err != nil {
					return err
				}
				if err := engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.RunCancelled}, Reason: "the run was cancelled"}, s.now()); err != nil {
					return err
				}
			}
		}
		return store.Set[store.Run](tx, run, store.Fields{"status": to})
	})
	if err != nil {
		return err
	}
	return s.stopAll(ctx, live, "the run was stopped")
}

// Retry takes a piece out of Stuck, with its attempt counts reset.
func (s *Server) Retry(ctx context.Context, piece int64, guidance string) error {
	return s.db.Write(ctx, "retry", func(tx *store.Tx) error {
		p, err := engine.Lock(tx, piece)
		if errors.Is(err, engine.ErrNotFound) {
			return refuse("not_found", "there is no piece %d", piece)
		} else if err != nil {
			return err
		}
		if p.Snap.State != m.Stuck {
			return refuse("not_stuck", "piece %d is %s, not stuck", piece, p.Snap.State)
		}
		if guidance != "" {
			if err := store.Set[store.Piece](tx, piece, store.Fields{"guidance": guidance}); err != nil {
				return err
			}
			p.Guidance = guidance
		}
		return engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.Retried}, Reason: guidance}, s.now())
	})
}

type (
	PieceLine  = store.PieceLine
	WorkerLine = store.WorkerLine
	Transition = store.HistoryLine
)

type Status struct {
	Pieces  []PieceLine  `json:"pieces"`
	Workers []WorkerLine `json:"workers"`
}

func (s *Server) Status(ctx context.Context) (st Status, err error) {
	err = s.db.Read(ctx, func(tx *store.Tx) error {
		if st.Pieces, err = store.StatusPieces(tx); err != nil {
			return err
		}
		st.Workers, err = store.StatusWorkers(tx, s.now().Add(-s.cfg.Silence))
		return err
	})
	return
}

type PieceDetail struct {
	ID          int64           `json:"id"`
	State       m.State         `json:"state"`
	Run         int64           `json:"run"`
	RunStatus   string          `json:"run_status"`
	Spec        Spec            `json:"spec"`
	Guidance    string          `json:"guidance,omitempty"`
	Failed      map[m.Role]int  `json:"failed_attempts"`
	Solution    json.RawMessage `json:"solution,omitempty"` // only once accepted
	Description *Description    `json:"description,omitempty"`
	Facts       *engine.Facts   `json:"facts,omitempty"`
	Commit      string          `json:"commit,omitempty"` // where it landed
	History     []Transition    `json:"history"`
	Project     string          `json:"project"`
	Proof       []Proof         `json:"proof"`
	Working     []Working       `json:"working"`
	Parent      *int64          `json:"parent,omitempty"`       // the piece it was split from
	After       []int64         `json:"after,omitempty"`        // the pieces it comes after
	Pieces      []TreeLine      `json:"pieces,omitempty"`       // its own pieces, if it was split
	SplitReason string          `json:"split_reason,omitempty"` // why it was split, the last time
}

func (s *Server) Piece(ctx context.Context, id int64) (d PieceDetail, err error) {
	err = s.db.Read(ctx, func(tx *store.Tx) error {
		p, err := engine.Lock(tx, id)
		if errors.Is(err, engine.ErrNotFound) {
			return refuse("not_found", "there is no piece %d", id)
		} else if err != nil {
			return err
		}
		d = PieceDetail{ID: id, State: p.Snap.State, Run: p.RunID, RunStatus: p.RunStatus, Guidance: p.Guidance, Failed: p.Snap.Failed}
		if p.SpecID != 0 {
			if d.Spec, err = s.spec(ctx, tx, p.SpecID); err != nil {
				return err
			}
		}
		j, err := store.Get[store.Project](tx, p.ProjectID)
		if err != nil {
			return err
		}
		d.Project = j.Name
		if d.Proof, err = proofs(ctx, tx, p, d.Spec); err != nil {
			return err
		}
		if d.Working, err = store.WorkingOn(tx, id); err != nil {
			return err
		}
		d.Parent = p.Parent
		if d.After, err = store.After(tx, id); err != nil {
			return err
		}
		if d.Pieces, err = store.TreeOf(tx, id); err != nil {
			return err
		}
		if sp, err := lastSplit(ctx, tx, id); err != nil {
			return err
		} else if sp != nil {
			d.SplitReason = sp.Reason
		}
		if d.State == m.Accepted && p.Kind == "setup" {
			// A piece that only checked the code kept the project's recipe, and has none of its own.
			if p.ResultID != nil {
				if d.Solution, err = solution(tx, p.ResultID); err != nil {
					return err
				}
			}
		} else if d.State == m.Accepted {
			if p.DescID == nil {
				return store.ErrNotFound
			}
			desc, err := store.Get[store.Description](tx, *p.DescID)
			if err != nil {
				return err
			}
			d.Description = &Description{Summary: desc.Summary, Body: desc.Body}
			if len(desc.Facts) > 0 && string(desc.Facts) != "null" {
				d.Facts = &engine.Facts{}
				if err := json.Unmarshal(desc.Facts, d.Facts); err != nil {
					return err
				}
			}
			if d.Solution, err = solution(tx, &desc.ResultID); err != nil {
				return err
			}
		}
		landed, err := store.First[store.Landing](tx, store.Where{"piece_id": id, "status": "landed"})
		if err == nil {
			d.Commit = landed.Commit
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		d.History, err = store.History(tx, id)
		return err
	})
	return
}
