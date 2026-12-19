// Package server runs the state machine for workers and the operator.
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	"balto/internal/kind"
	m "balto/internal/machine"
	"balto/internal/repo"
	"balto/internal/store"
	"balto/internal/toy"
)

// Protocol is the version of the worker protocol. A worker with another version gets no work.
const Protocol = 1

// Config holds the starting values. Zero fields take the defaults.
type Config struct {
	Now            func() time.Time
	Silence        time.Duration // a worker silent for this long has lost its jobs
	JobLimit       time.Duration // how long one attempt may take
	JobGrace       time.Duration // how long after that the server waits for the worker to stop it
	Defer          time.Duration // how long a check waits for a more independent worker
	RunLease       time.Duration // how long one test run may take before another try
	Retry          time.Duration // how long to wait when tests cannot be run, or work cannot land
	LandingRepeats int
	TestRuns       int                  // how many test runs may go on at once
	Breaks         int                  // how many of a breaker's changes are tried at once
	Repos          *repo.Store          // for projects about code; without it there can be none
	Kinds          map[string]kind.Kind // the kinds of work it can test, besides toys
}

type Server struct {
	db       *store.DB
	cfg      Config
	started  time.Time
	claiming sync.Mutex // test runs are claimed one at a time
}

func New(db *store.DB, cfg Config) *Server {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	def(&cfg.Silence, 2*time.Minute)
	def(&cfg.JobLimit, 30*time.Minute)
	def(&cfg.JobGrace, time.Minute)
	def(&cfg.Defer, 30*time.Second)
	def(&cfg.RunLease, 5*time.Minute)
	def(&cfg.Retry, 30*time.Second)
	if cfg.LandingRepeats == 0 {
		cfg.LandingRepeats = 5
	}
	if cfg.TestRuns == 0 {
		cfg.TestRuns = 3
	}
	if cfg.Breaks == 0 {
		cfg.Breaks = 4
	}
	s := &Server{db: db, cfg: cfg}
	s.started = s.now()
	return s
}

func (s *Server) kind(name string) (kind.Kind, error) {
	if name == "toy" {
		return toy.Kind{}, nil
	}
	if k := s.cfg.Kinds[name]; k != nil {
		return k, nil
	}
	return nil, fmt.Errorf("the server cannot test %q work yet", name)
}

// now is cut to what Postgres can store, so that times read back compare equal.
func (s *Server) now() time.Time { return s.cfg.Now().UTC().Truncate(time.Microsecond) }

// Error is a refusal that the caller can act on.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

func refuse(code, format string, a ...any) *Error { return &Error{code, fmt.Sprintf(format, a...)} }

// Codes that tell a worker to stop what it is doing.
const (
	CodeUnauthorized = "unauthorized"
	CodeReplaced     = "replaced"
	CodeRevoked      = "token_revoked"
	CodeVersion      = "wrong_version"
)

func newToken() (string, []byte) {
	b := make([]byte, 32)
	rand.Read(b)
	t := base64.RawURLEncoding.EncodeToString(b)
	return t, hash(t)
}

func hash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// Job is what a worker needs to start an agent. The agent gets the rest through tools.
type Job struct {
	Attempt      int64  `json:"attempt"`
	Token        string `json:"token"`
	Piece        int64  `json:"piece"`
	Duty         m.Duty `json:"duty"`
	Requirement  int    `json:"requirement,omitempty"` // for judges
	Try          int    `json:"try"`                   // 1 the first time this job is tried on this piece
	Model        string `json:"model"`
	LimitSeconds int    `json:"limit_seconds"`
	Kind         string `json:"kind"`
	Base         string `json:"base,omitempty"` // the commit to work from, if this is about code
}

// Can is what a worker's agents know how to do, for one kind of work.
type Can struct {
	Kind   string   `json:"kind"`
	Duties []m.Duty `json:"duties,omitempty"` // none means all
}

// Connect starts a new session for a worker. Whatever its last session was running is lost.
func (s *Server) Connect(ctx context.Context, workerToken string, protocol int, models []m.Model, can ...Can) (session string, err error) {
	if len(can) == 0 {
		can = []Can{{Kind: "toy"}}
	}
	if protocol != Protocol {
		return "", refuse(CodeVersion, "this server speaks protocol %d, and the worker %d", Protocol, protocol)
	}
	if len(models) == 0 {
		return "", refuse("no_models", "the worker offers no models")
	}
	for _, x := range models {
		if x.Name == "" || x.Family == "" || (x.Strength != m.Cheap && x.Strength != m.Strong) {
			return "", refuse("bad_model", "model %q needs a name, a family, and a strength of cheap or strong", x.Name)
		}
	}
	session = rand.Text()
	var old []int64
	err = s.db.Tx(ctx, "connect", func(tx pgx.Tx) error {
		var id int64
		err := tx.QueryRow(ctx, `update workers set session = $2, last_seen = $3, free = 0, paused = '', paused_until = null where token_hash = $1 and not revoked returning id`,
			hash(workerToken), session, s.now()).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse(CodeUnauthorized, "unknown worker token")
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "delete from worker_models where worker_id = $1", id); err != nil {
			return err
		}
		for i, x := range models {
			if _, err := tx.Exec(ctx, "insert into worker_models values ($1, $2, $3, $4, $5)", id, i, x.Name, x.Family, x.Strength); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "delete from worker_can where worker_id = $1", id); err != nil {
			return err
		}
		for _, c := range can {
			if len(c.Duties) == 0 {
				c.Duties = []m.Duty{""}
			}
			for _, d := range c.Duties {
				if _, err := tx.Exec(ctx, "insert into worker_can values ($1, $2, $3)", id, c.Kind, d); err != nil {
					return err
				}
			}
		}
		old, err = ids(ctx, tx, "select id from attempts where worker_id = $1 and ended_at is null order by id", id)
		return err
	})
	if err != nil {
		return "", err
	}
	for _, a := range old {
		if err := s.lose(ctx, a, "the worker restarted"); err != nil {
			return "", err
		}
	}
	return session, nil
}

func ids(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]int64, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// seen checks a worker's session and records that it is alive.
func (s *Server) seen(ctx context.Context, tx pgx.Tx, session string, free int) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, "update workers set last_seen = $2, free = $3 where session = $1 and $1 <> '' and not revoked returning id",
		session, s.now(), free).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, refuse(CodeReplaced, "this worker was revoked, or connected again from somewhere else")
	}
	return id, err
}

type candidate struct {
	Job, Piece, Run         int64
	Duty                    m.Duty
	Slot                    int
	ReadyAt                 time.Time
	Avoid                   string
	ImplFailed              int
	Worked                  []string
	MakerModel, MakerFamily string
	Builder                 string
	Project                 int64
	Kind                    string
	Base                    string
	Room                    *int   // how many more agents the project's budget allows
	Trusted, Seen           string // the project's newest trusted commit, and the newest one seen
}

// Claim gives a worker up to free jobs. It never waits for a lock, so it cannot
// deadlock; whatever another transaction holds is left for the next call.
func (s *Server) Claim(ctx context.Context, session string, free int) ([]Job, error) {
	var got []Job
	err := s.db.Tx(ctx, "claim", func(tx pgx.Tx) error {
		got = nil
		worker, err := s.seen(ctx, tx, session, free)
		if err != nil || free <= 0 {
			return err
		}
		now := s.now()
		offers, err := s.offers(ctx, tx, worker, now)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			select j.id, j.piece_id, p.run_id, j.duty, j.slot, j.ready_at, j.avoid, coalesce((p.failed->>'impl')::int, 0),
				coalesce((select array_agg(distinct a.family) from attempts a where a.piece_id = p.id
					and (a.outcome is null or a.outcome in ('done', 'failed', 'cancelled'))), '{}'),
				coalesce(maker.model, ''), coalesce(maker.family, ''),
				coalesce((select model from attempts where piece_id = p.id and duty = 'build' and outcome = 'done' order by id desc limit 1), ''), w.id, w.kind, p.base, project_room(w.id), w.trusted, w.seen
			from jobs j
			join pieces p on p.id = j.piece_id
			join runs r on r.id = p.run_id
				and (r.max_attempts is null or p.kind = 'plan' or r.max_attempts > (select count(*) from attempts a join pieces g on g.id = a.piece_id where g.run_id = r.id and g.kind <> 'plan'))
				and (r.status = 'active' or (p.kind = 'plan' and r.status <> 'cancelled') or (p.kind = 'setup' and r.status = 'planning'))
			join projects w on w.id = r.project_id
			left join attempts maker on maker.id = case j.duty
				when 'check_spec' then (select max(id) from attempts where piece_id = p.id and duty = 'plan' and outcome = 'done')
				when 'check_changes' then (select attempt_id from change_lists where id = p.changes_id)
				when 'check_tests' then case j.slot when 0 then p.tests_attempt else p.audit_attempt end
				when 'ruling' then p.tests_attempt
				when 'plan_review' then (select attempt_id from plans where id = p.plan_id)
				when 'audit' then (select attempt_id from results where id = p.result_id)
				when 'judge' then (select attempt_id from results where id = p.result_id)
				when 'check_description' then (select attempt_id from descriptions where id = p.description_id) end
			where j.status = 'ready' and j.ready_at <= $1 and coalesce(project_room(w.id), 1) > 0
				and (j.duty = 'vet' or `+checked+`) -- nothing else is offered until the code is checked
				and exists (select from worker_can c where c.worker_id = $2 and c.kind = w.kind and c.duty in ('', j.duty))
			order by p.kind = 'plan' desc, -- the user is waiting
				j.duty in ('plan_review', 'check_tests', 'ruling', 'audit', 'judge', 'check_description') desc, j.ready_at, j.id
			limit 100`, now, worker)
		if err != nil {
			return err
		}
		waiting, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
		if err != nil {
			return err
		}
		given := map[int64]int{}
		for _, c := range waiting {
			if len(got) == free {
				break
			}
			if c.Room != nil && given[c.Project] >= *c.Room {
				continue
			}
			need := m.Need{Duty: c.Duty, ImplFailed: c.ImplFailed, Worked: c.Worked, Avoid: c.Avoid, Builder: c.Builder,
				Maker: m.Model{Name: c.MakerModel, Family: c.MakerFamily}}
			model, level, ok := m.Choose(need, offers[worker].models)
			if !ok {
				break
			}
			if level > 1 && now.Sub(c.ReadyAt) < s.cfg.Defer && betterElsewhere(need, level, worker, c.Kind, offers) {
				continue
			}
			job, err := s.assign(ctx, tx, c, worker, model, level, now)
			if err != nil {
				return err
			}
			if job != nil {
				got = append(got, *job)
				given[c.Project]++
			}
		}
		_, err = tx.Exec(ctx, "update workers set free = $2 where id = $1", worker, free-len(got))
		return err
	})
	return got, err
}

// offer is what a worker has, and what it can be given.
type offer struct {
	models []m.Model
	can    []string // kinds and duties, such as "go/build"; "go/" means all duties
}

// offers lists what this worker offers, and every other one that would take work now.
func (s *Server) offers(ctx context.Context, tx pgx.Tx, worker int64, now time.Time) (map[int64]offer, error) {
	rows, err := tx.Query(ctx, `select w.id, (select array_agg(kind || '/' || duty) from worker_can where worker_id = w.id), o.name, o.family, o.strength from workers w join worker_models o on o.worker_id = w.id
		where w.id = $1 or (not w.revoked and w.session <> '' and w.free > 0 and w.paused = '' and w.last_seen > $2) order by w.id, o.position`,
		worker, now.Add(-s.cfg.Silence))
	if err != nil {
		return nil, err
	}
	all := map[int64]offer{}
	var id int64
	var can []string
	var x m.Model
	_, err = pgx.ForEachRow(rows, []any{&id, &can, &x.Name, &x.Family, &x.Strength}, func() error {
		all[id] = offer{append(all[id].models, x), slices.Clone(can)}
		return nil
	})
	return all, err
}

func betterElsewhere(n m.Need, level int, worker int64, kind string, offers map[int64]offer) bool {
	for id, o := range offers {
		if id == worker || !slices.Contains(o.can, kind+"/") && !slices.Contains(o.can, kind+"/"+string(n.Duty)) {
			continue
		}
		if _, l, ok := m.Choose(n, o.models); ok && l < level {
			return true
		}
	}
	return false
}

func (s *Server) assign(ctx context.Context, tx pgx.Tx, c candidate, worker int64, model m.Model, level int, now time.Time) (*Job, error) {
	// Both rows are read again under a lock, since the list was read without one.
	var ok bool
	err := tx.QueryRow(ctx, `select status = 'active' or (status <> 'cancelled' and (select kind = 'plan' from pieces where id = $2))
			or (status = 'planning' and (select kind = 'setup' from pieces where id = $2))
		from runs where id = $1 for share skip locked`, c.Run, c.Piece).Scan(&ok)
	if err == nil && ok {
		err = tx.QueryRow(ctx, "select status = 'ready' from jobs where id = $1 for no key update skip locked", c.Job).Scan(&ok)
	}
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !ok) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	token, h := newToken()
	job := &Job{Token: token, Piece: c.Piece, Duty: c.Duty, Model: model.Name, LimitSeconds: int(s.cfg.JobLimit.Seconds()), Kind: c.Kind}
	if s.cfg.Repos != nil && c.Kind != "toy" {
		// A check of the code reads the newest commit. A plan starts from the newest
		// trusted one, and the rest of the work from the plan's.
		switch job.Base = c.Base; {
		case s.cfg.Repos.Head(c.Project) == "":
			return nil, nil // not fetched yet since the server started
		case c.Duty == m.Vet:
			job.Base = c.Seen
		case job.Base == "" || c.Duty == m.Design || c.Duty == m.Setup || slices.Contains(m.PlanDuties, c.Duty):
			job.Base = c.Trusted
		}
		if job.Base == "" {
			return nil, nil
		}
	}
	if c.Duty == m.Judge {
		job.Requirement = m.JudgeRequirement(c.Slot)
	}
	if err := tx.QueryRow(ctx, `select 1 + count(*) from attempts a join jobs j on j.id = a.job_id
		where j.piece_id = $1 and j.duty = $2 and j.slot = $3`, c.Piece, c.Duty, c.Slot).Scan(&job.Try); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "update jobs set status = 'leased' where id = $1", c.Job); err != nil {
		return nil, err
	}
	err = tx.QueryRow(ctx, `insert into attempts (job_id, piece_id, duty, worker_id, model, family, strength, independence, token_hash, started_at, deadline, base)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) returning id`,
		c.Job, c.Piece, c.Duty, worker, model.Name, model.Family, model.Strength, level, h, now, now.Add(s.cfg.JobLimit), job.Base).Scan(&job.Attempt)
	return job, err
}

// Heartbeat records which attempts a worker is running, and returns those it should stop.
func (s *Server) Heartbeat(ctx context.Context, session string, running []int64, free int) (stop []int64, err error) {
	var missing []int64
	if running == nil {
		running = []int64{}
	}
	err = s.db.Tx(ctx, "heartbeat", func(tx pgx.Tx) error {
		worker, err := s.seen(ctx, tx, session, free)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update attempts set listed = true where worker_id = $1 and ended_at is null and not listed and id = any($2)`,
			worker, running); err != nil {
			return err
		}
		if missing, err = ids(ctx, tx, `select id from attempts where worker_id = $1 and ended_at is null and listed and id <> all($2) order by id`,
			worker, running); err != nil {
			return err
		}
		// One that has handed in its work ends by itself, and then says what it cost.
		live, err := ids(ctx, tx, "select id from attempts where worker_id = $1 and (ended_at is null or outcome = 'done')", worker)
		if err != nil {
			return err
		}
		stop = slices.DeleteFunc(slices.Clone(running), func(a int64) bool { return slices.Contains(live, a) })
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, a := range missing {
		if err := s.lose(ctx, a, "the worker stopped reporting this job"); err != nil {
			return nil, err
		}
	}
	return stop, nil
}

// attempt is a row of attempts with its job.
type attempt struct {
	ID, Job, Piece, Worker int64
	Key                    m.JobKey
	Model                  string
	Independence           int
	BlindLocked            bool
	Outcome                *string
}

func loadAttempt(ctx context.Context, tx pgx.Tx, where string, arg any) (*attempt, error) {
	a := &attempt{}
	err := tx.QueryRow(ctx, `select a.id, a.job_id, a.piece_id, a.worker_id, j.duty, j.slot, a.model, a.independence, a.blind_locked, a.outcome
		from attempts a join jobs j on j.id = a.job_id where a.`+where+` = $1`, arg).
		Scan(&a.ID, &a.Job, &a.Piece, &a.Worker, &a.Key.Duty, &a.Key.Slot, &a.Model, &a.Independence, &a.BlindLocked, &a.Outcome)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refuse(CodeRevoked, "this job token is not valid")
	}
	return a, err
}

// endAttempt locks a live attempt's piece and lets fn end it. It does nothing if the attempt has already ended.
func (s *Server) endAttempt(ctx context.Context, id int64, name string, fn func(pgx.Tx, *engine.Piece, *attempt) error) error {
	return s.db.Tx(ctx, name, func(tx pgx.Tx) error {
		a, err := loadAttempt(ctx, tx, "id", id)
		if err != nil {
			return err
		}
		p, err := engine.Lock(ctx, tx, a.Piece, false)
		if err != nil {
			return err
		}
		if a, err = loadAttempt(ctx, tx, "id", id); err != nil || a.Outcome != nil {
			return err
		}
		return fn(tx, p, a)
	})
}

func (s *Server) lose(ctx context.Context, id int64, reason string) error {
	return s.endAttempt(ctx, id, "lose", func(tx pgx.Tx, p *engine.Piece, a *attempt) error {
		return engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.JobLost, Job: a.Key}, Attempt: a.ID, Outcome: "lost", Reason: reason}, s.now())
	})
}

func (s *Server) fail(ctx context.Context, id int64, reason string) error {
	return s.endAttempt(ctx, id, "fail", func(tx pgx.Tx, p *engine.Piece, a *attempt) error {
		return engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.JobFailed, Job: a.Key}, Attempt: a.ID, Outcome: "failed", Reason: reason}, s.now())
	})
}

func (s *Server) release(ctx context.Context, id int64, outcome, reason string) error {
	return s.endAttempt(ctx, id, "release", func(tx pgx.Tx, p *engine.Piece, a *attempt) error {
		avoid := ""
		if outcome == "outage" {
			avoid = a.Model
		}
		return engine.Release(ctx, tx, p, a.Key, outcome, reason, avoid, outcome == "outage", s.now())
	})
}

// Why an agent's run ended, as its worker reports it.
const (
	EndFinished = "finished" // the agent ended by itself
	EndTimeout  = "timeout"
	EndOutage   = "outage"
	EndStopped  = "stopped" // the worker is shutting down
)

// Used is what one agent run cost.
type Used struct {
	CostUSD      float64 `json:"cost_usd"` // at API prices, whatever is really paid
	InputTokens  int64   `json:"input_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	Turns        int     `json:"turns"`
}

// EndedRequest reports that an agent is no longer running.
type EndedRequest struct {
	Session string `json:"session"`
	Token   string `json:"token"`
	Why     string `json:"why"`
	Detail  string `json:"detail"`
	Used    Used   `json:"used"`
}

// Ended records what a run cost. If the agent submitted nothing, it also ends its job.
func (s *Server) Ended(ctx context.Context, q EndedRequest) error {
	var a *attempt
	why, detail := q.Why, q.Detail
	err := s.db.Tx(ctx, "ended", func(tx pgx.Tx) (err error) {
		if a, err = s.authorize(ctx, tx, q.Session, q.Token); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `update attempts set cost_usd = $2, input_tokens = $3, cached_tokens = $4, output_tokens = $5, turns = $6, doing = '' where id = $1`,
			a.ID, q.Used.CostUSD, q.Used.InputTokens, q.Used.CachedTokens, q.Used.OutputTokens, q.Used.Turns)
		return err
	})
	if err != nil || a.Outcome != nil {
		return err
	}
	if len(detail) > 500 {
		detail = detail[:500]
	}
	switch why {
	case EndFinished:
		return s.fail(ctx, a.ID, "the run ended without submitting anything")
	case EndTimeout:
		return s.fail(ctx, a.ID, "the run passed its time limit")
	case EndOutage:
		return s.release(ctx, a.ID, "outage", detail)
	case EndStopped:
		return s.release(ctx, a.ID, "stopped", "the worker was shut down")
	}
	return refuse("bad_request", "unknown reason %q", why)
}

// WorkerState is what a worker says about itself.
type WorkerState struct {
	Paused string             `json:"paused"` // why it takes no new work; empty if it does
	Until  *time.Time         `json:"until,omitempty"`
	Usage  map[string]float64 `json:"usage"` // how much of each limit is used, from 0 to 1
}

func (s *Server) Report(ctx context.Context, session string, st WorkerState) error {
	if st.Usage == nil {
		st.Usage = map[string]float64{}
	}
	return s.db.Tx(ctx, "report", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "update workers set paused = $2, paused_until = $3, usage = $4 where session = $1 and $1 <> '' and not revoked",
			session, st.Paused, st.Until, st.Usage)
		if err == nil && tag.RowsAffected() == 0 {
			return refuse(CodeReplaced, "this worker was revoked, or connected again from somewhere else")
		}
		return err
	})
}

// Doing records what an agent is busy with, or with kind "said" something it said.
// With kind "failed", the last thing that it did has failed.
func (s *Server) Doing(ctx context.Context, session, token, kind, text string) error {
	limit := 200
	if kind == "said" {
		limit = 2000
	}
	if r := []rune(text); len(r) > limit {
		text = string(r[:limit]) + "..."
	}
	return s.db.Tx(ctx, "doing", func(tx pgx.Tx) error {
		a, err := s.authorize(ctx, tx, session, token)
		if err != nil || a.Outcome != nil {
			return err
		}
		switch kind {
		case "":
			if _, err = tx.Exec(ctx, "update attempts set doing = $2 where id = $1 and ended_at is null", a.ID, text); err == nil {
				_, err = tx.Exec(ctx, "insert into steps (attempt_id, at, kind, text) values ($1, $2, 'did', $3)", a.ID, s.now(), text)
			}
		case "said":
			_, err = tx.Exec(ctx, "insert into steps (attempt_id, at, kind, text) values ($1, $2, 'said', $3)", a.ID, s.now(), text)
		case "failed":
			_, err = tx.Exec(ctx, "update steps set failed = true where id = (select max(id) from steps where attempt_id = $1 and kind = 'did')", a.ID)
		default:
			err = refuse("bad_request", "unknown kind %q", kind)
		}
		return err
	})
}

// Files writes the code that a job works from, as a tar archive.
func (s *Server) Files(ctx context.Context, session, token string, w io.Writer) error {
	var project int64
	var base string
	err := s.db.Tx(ctx, "files", func(tx pgx.Tx) error {
		a, err := s.authorize(ctx, tx, session, token)
		if err != nil {
			return err
		}
		if a.Outcome != nil {
			return refuse(CodeRevoked, "this job is over")
		}
		return tx.QueryRow(ctx, "select r.project_id, a.base from attempts a join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id where a.id = $1", a.ID).
			Scan(&project, &base)
	})
	if err != nil {
		return err
	}
	if base == "" || s.cfg.Repos == nil {
		return refuse("no_code", "this job is not about code")
	}
	return s.cfg.Repos.Files(ctx, project, base, w)
}

// Fetch brings every clone up to date, and notices commits that nobody has
// checked. A repository that cannot be reached is reported, and the rest go on.
func (s *Server) Fetch(ctx context.Context) error {
	if s.cfg.Repos == nil {
		return nil
	}
	type project struct {
		ID          int64
		Repo, Trunk string
	}
	var all []project
	if err := s.db.Tx(ctx, "projects", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "select id, repo, trunk from projects where repo <> '' order by id")
		if err != nil {
			return err
		}
		all, err = pgx.CollectRows(rows, pgx.RowToStructByPos[project])
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, p := range all {
		head, err := s.cfg.Repos.Refresh(ctx, p.ID, p.Repo, p.Trunk)
		if err == nil {
			err = s.db.Tx(ctx, "look", func(tx pgx.Tx) error { return s.look(ctx, tx, p.ID, head) })
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Repo, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) authorize(ctx context.Context, tx pgx.Tx, session, token string) (*attempt, error) {
	var worker int64
	err := tx.QueryRow(ctx, "select id from workers where session = $1 and $1 <> '' and not revoked", session).Scan(&worker)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, refuse(CodeReplaced, "this worker was revoked, or connected again from somewhere else")
	} else if err != nil {
		return nil, err
	}
	a, err := loadAttempt(ctx, tx, "token_hash", hash(token))
	if err == nil && a.Worker != worker {
		return nil, refuse(CodeRevoked, "this job token is not valid")
	}
	return a, err
}

// Sweep releases the jobs of silent workers, jobs that never reached their
// worker, and jobs whose worker did not stop them in time. Silence is not
// counted from before this server started.
func (s *Server) Sweep(ctx context.Context) error {
	now := s.now()
	since := func(col string) string { return "greatest(" + col + ", $1::timestamptz)" }
	var silent, unlisted, late []int64
	err := s.db.Tx(ctx, "sweep", func(tx pgx.Tx) (err error) {
		if silent, err = ids(ctx, tx, `select a.id from attempts a join workers w on w.id = a.worker_id
			where a.ended_at is null and `+since("w.last_seen")+` <= $2 order by a.id`, s.started, now.Add(-s.cfg.Silence)); err != nil {
			return err
		}
		if unlisted, err = ids(ctx, tx, `select a.id from attempts a where a.ended_at is null and not a.listed
			and `+since("a.started_at")+` <= $2 order by a.id`, s.started, now.Add(-s.cfg.Silence)); err != nil {
			return err
		}
		late, err = ids(ctx, tx, "select id from attempts where ended_at is null and deadline <= $1 order by id", now.Add(-s.cfg.JobGrace))
		return err
	})
	if err != nil {
		return err
	}
	for _, a := range silent {
		if err := s.lose(ctx, a, "the worker went silent"); err != nil {
			return err
		}
	}
	for _, a := range unlisted {
		if err := s.release(ctx, a, "stopped", "the worker never received this job"); err != nil {
			return err
		}
	}
	for _, a := range late {
		if err := s.fail(ctx, a, "the run passed its time limit"); err != nil {
			return err
		}
	}
	return nil
}

// Loop sweeps and runs tests until ctx ends.
func (s *Server) Loop(ctx context.Context, sweepEvery, testEvery time.Duration) {
	sweep, fetch := time.NewTicker(sweepEvery), time.NewTicker(30*time.Second)
	defer sweep.Stop()
	defer fetch.Stop()
	report := func(what string, err error) {
		if err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrCrashed) {
			slog.Error(what, "error", err)
		}
	}
	// Testing real code takes minutes, and nothing else may wait for it. Several
	// test runs go on side by side.
	var testing sync.WaitGroup
	defer testing.Wait()
	for range s.cfg.TestRuns {
		testing.Go(func() {
			test := time.NewTicker(testEvery)
			defer test.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-test.C:
				}
				for ctx.Err() == nil {
					did, err := s.TestStep(ctx)
					report("test run", err)
					if !did || err != nil {
						break
					}
				}
			}
		})
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			report("sweep", s.Sweep(ctx))
		case <-fetch.C:
			report("fetch", s.Fetch(ctx))
		}
	}
}
