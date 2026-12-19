package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/repo"
)

// The operator's actions. They are reachable only through the private socket.

func taken(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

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
	err = s.db.Tx(ctx, "create project", func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, "insert into projects (name, created_at, kind, repo, trunk, budget_usd) values ($1, $2, $3, $4, $5, nullif($6::float8, 0)) returning id",
			name, s.now(), work, q.Repo, q.Trunk, q.Budget).Scan(&id)
	})
	if err == nil && q.Repo != "" {
		if err = s.cfg.Repos.Add(ctx, id, q.Repo, q.Trunk); err != nil {
			bad := err
			err = s.db.Tx(ctx, "drop project", func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, "delete from projects where id = $1", id)
				return err
			})
			if err == nil {
				err = refuse("bad_repo", "cannot use that repository: %v", bad)
			}
		} else if err = repo.Welcome(ctx, q.Repo); err == nil {
			// Nothing of it is trusted yet.
			err = s.db.Tx(ctx, "look", func(tx pgx.Tx) error { return s.look(ctx, tx, id, s.cfg.Repos.Head(id)) })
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
	return s.db.Tx(ctx, "set budget", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "update projects set budget_usd = nullif($2::float8, 0) where name = $1", project, usd)
		if err == nil && tag.RowsAffected() == 0 {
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
	err = s.db.Tx(ctx, "add worker", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "insert into workers (name, token_hash, created_at) values ($1, $2, $3)", name, h, s.now())
		return err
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
	err := s.db.Tx(ctx, "revoke worker", func(tx pgx.Tx) error {
		var id int64
		err := tx.QueryRow(ctx, "update workers set revoked = true, free = 0 where name = $1 returning id", name).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_found", "there is no worker called %q", name)
		} else if err != nil {
			return err
		}
		live, err = ids(ctx, tx, "select id from attempts where worker_id = $1 and ended_at is null order by id", id)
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
	err = s.db.Tx(ctx, "start run", func(tx pgx.Tx) error {
		now := s.now()
		err := tx.QueryRow(ctx, "insert into runs (project_id, status, created_at) select id, 'active', $2 from projects where name = $1 returning id",
			project, now).Scan(&run)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_found", "there is no project called %q", project)
		} else if err != nil {
			return err
		}
		piece, err = s.newGoal(ctx, tx, run, spec, nil)
		return err
	})
	return
}

// SetRun pauses, resumes, stops or cancels a run.
func (s *Server) SetRun(ctx context.Context, run int64, action string) error {
	var live []int64
	err := s.db.Tx(ctx, action+" run", func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, "select project_id from runs where id = $1", run).Scan(new(int64))
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_found", "there is no run %d", run)
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "select 1 from projects where id = (select project_id from runs where id = $1) for no key update", run); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, "select status from runs where id = $1 for no key update", run).Scan(&status); err != nil {
			return err
		}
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
			if live, err = ids(ctx, tx, `select a.id from attempts a join pieces p on p.id = a.piece_id
				where p.run_id = $1 and a.ended_at is null order by a.id`, run); err != nil {
				return err
			}
		case "cancel":
			pieces, err := ids(ctx, tx, "select id from pieces where run_id = $1 and state not in ('accepted', 'withdrawn', 'handed_off') order by id", run)
			if err != nil {
				return err
			}
			for _, id := range pieces {
				p, err := engine.Lock(ctx, tx, id, true)
				if err != nil {
					return err
				}
				if err := engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.RunCancelled}, Reason: "the run was cancelled"}, s.now()); err != nil {
					return err
				}
			}
		}
		_, err = tx.Exec(ctx, "update runs set status = $2 where id = $1", run, to)
		return err
	})
	if err != nil {
		return err
	}
	return s.stopAll(ctx, live, "the run was stopped")
}

// Retry takes a piece out of Stuck, with its attempt counts reset.
func (s *Server) Retry(ctx context.Context, piece int64, guidance string) error {
	return s.db.Tx(ctx, "retry", func(tx pgx.Tx) error {
		p, err := engine.Lock(ctx, tx, piece, false)
		if errors.Is(err, engine.ErrNotFound) {
			return refuse("not_found", "there is no piece %d", piece)
		} else if err != nil {
			return err
		}
		if p.Snap.State != m.Stuck {
			return refuse("not_stuck", "piece %d is %s, not stuck", piece, p.Snap.State)
		}
		if guidance != "" {
			if _, err := tx.Exec(ctx, "update pieces set guidance = $2 where id = $1", piece, guidance); err != nil {
				return err
			}
		}
		return engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.Retried}, Reason: guidance}, s.now())
	})
}

type PieceLine struct {
	Project string   `json:"project"`
	Run     int64    `json:"run"`
	Status  string   `json:"run_status"`
	Piece   int64    `json:"piece"`
	Title   string   `json:"title"`
	State   m.State  `json:"state"`
	Working []string `json:"working"` // "build on cheap-1 (laptop)"
	Waiting []string `json:"waiting"` // duties with no worker yet
	Reason  string   `json:"reason,omitempty"`
}

type WorkerLine struct {
	Name     string     `json:"name"`
	Revoked  bool       `json:"revoked"`
	LastSeen *time.Time `json:"last_seen"`
	Models   []string   `json:"models"`
	Live     bool       `json:"live"`
	Paused   string     `json:"paused,omitempty"`
	Until    *time.Time `json:"paused_until,omitempty"`
}

type Status struct {
	Pieces  []PieceLine  `json:"pieces"`
	Workers []WorkerLine `json:"workers"`
}

func (s *Server) Status(ctx context.Context) (st Status, err error) {
	err = s.db.Tx(ctx, "status", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select j.name, r.id, r.status, p.id,
				case p.kind when 'plan' then 'planning: ' else '' end || coalesce((select title from specs where piece_id = p.id order by version desc limit 1), 'no spec yet'), p.state,
				coalesce((select array_agg(a.duty || ' on ' || a.model || ' (' || w.name || ')' || case a.doing when '' then '' else ': ' || a.doing end order by a.id) from attempts a join workers w on w.id = a.worker_id
					where a.piece_id = p.id and a.ended_at is null), '{}'),
				coalesce((select array_agg(duty order by id) from jobs where piece_id = p.id and status = 'ready'), '{}')
					|| coalesce((select array_agg(purpose || ' run' order by id) from test_runs where piece_id = p.id and status in ('queued', 'running')), '{}'),
				case when p.state = 'stuck' then coalesce((select reason from transitions where piece_id = p.id order by id desc limit 1), '') else '' end
			from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id
			where p.kind = 'goal' or p.state not in ('handed_off', 'withdrawn') order by p.id`)
		if err != nil {
			return err
		}
		if st.Pieces, err = pgx.CollectRows(rows, pgx.RowToStructByPos[PieceLine]); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `select name, revoked, last_seen, coalesce((select array_agg(name order by position) from worker_models where worker_id = w.id), '{}'),
			not revoked and coalesce(last_seen > $1, false), paused, paused_until from workers w order by id`, s.now().Add(-s.cfg.Silence))
		if err != nil {
			return err
		}
		st.Workers, err = pgx.CollectRows(rows, pgx.RowToStructByPos[WorkerLine])
		return err
	})
	return
}

type Transition struct {
	At      time.Time `json:"at"`
	Event   string    `json:"event"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Charged string    `json:"charged,omitempty"`
	Model   string    `json:"model,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Detail  string    `json:"detail,omitempty"`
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
	err = s.db.Tx(ctx, "piece", func(tx pgx.Tx) error {
		p, err := engine.Lock(ctx, tx, id, false)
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
		if err := tx.QueryRow(ctx, "select name from projects where id = $1", p.ProjectID).Scan(&d.Project); err != nil {
			return err
		}
		if d.Proof, err = proofs(ctx, tx, p, d.Spec); err != nil {
			return err
		}
		if d.Working, err = working(ctx, tx, "p.id = $1", id); err != nil {
			return err
		}
		d.Parent = p.Parent
		if err := tx.QueryRow(ctx, "select coalesce(array_agg(after_id order by after_id), '{}') from piece_after where piece_id = $1", id).Scan(&d.After); err != nil {
			return err
		}
		if d.Pieces, err = treeLines(ctx, tx, "p.parent_id = $1", id); err != nil {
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
				if err := tx.QueryRow(ctx, "select solution from results where id = $1", p.ResultID).Scan(&d.Solution); err != nil {
					return err
				}
			}
		} else if d.State == m.Accepted {
			d.Description = &Description{}
			if err := tx.QueryRow(ctx, `select d.summary, d.body, d.facts, r.solution from descriptions d join results r on r.id = d.result_id where d.id = $1`, p.DescID).
				Scan(&d.Description.Summary, &d.Description.Body, &d.Facts, &d.Solution); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, "select commit from landings where piece_id = $1 and status = 'landed'", id).Scan(&d.Commit); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		rows, err := tx.Query(ctx, `select t.at, t.event, t.from_state, t.to_state, t.charged, coalesce(a.model, ''), t.reason, t.detail
			from transitions t left join attempts a on a.id = t.attempt_id where t.piece_id = $1 order by t.id`, id)
		if err != nil {
			return err
		}
		d.History, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Transition])
		return err
	})
	return
}
