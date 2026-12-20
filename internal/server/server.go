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

// now is cut to microseconds, in UTC, so that times read back compare equal.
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
	err = s.db.Write(ctx, "connect", func(tx *store.Tx) error {
		id, err := store.StartSession(tx, hash(workerToken), session, s.now())
		if errors.Is(err, store.ErrNotFound) {
			return refuse(CodeUnauthorized, "unknown worker token")
		} else if err != nil {
			return err
		}
		if _, err := store.Delete[store.WorkerModel](tx, store.Where{"worker_id": id}); err != nil {
			return err
		}
		for i, x := range models {
			if err := store.Add(tx, &store.WorkerModel{WorkerID: id, Position: i, Name: x.Name, Family: x.Family, Strength: string(x.Strength)}); err != nil {
				return err
			}
		}
		if _, err := store.Delete[store.WorkerCan](tx, store.Where{"worker_id": id}); err != nil {
			return err
		}
		for _, c := range can {
			if len(c.Duties) == 0 {
				c.Duties = []m.Duty{""}
			}
			for _, d := range c.Duties {
				if err := store.Add(tx, &store.WorkerCan{WorkerID: id, Kind: c.Kind, Duty: string(d)}); err != nil {
					return err
				}
			}
		}
		old, err = store.LiveAttempts(tx, id)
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

// seen checks a worker's session and records that it is alive.
func (s *Server) seen(tx *store.Tx, session string, free int) (int64, error) {
	id, err := store.Seen(tx, session, s.now(), free)
	if errors.Is(err, store.ErrNotFound) {
		return 0, refuse(CodeReplaced, "this worker was revoked, or connected again from somewhere else")
	}
	return id, err
}

// Claim gives a worker up to free jobs. Only one transaction writes at a time,
// so what it reads cannot be taken by anyone else before it commits.
func (s *Server) Claim(ctx context.Context, session string, free int) ([]Job, error) {
	var got []Job
	err := s.db.Write(ctx, "claim", func(tx *store.Tx) error {
		got = nil
		worker, err := s.seen(tx, session, free)
		if err != nil || free <= 0 {
			return err
		}
		now := s.now()
		offers, err := s.offers(tx, worker, now)
		if err != nil {
			return err
		}
		waiting, err := store.Candidates(tx, worker, now)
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
			need := m.Need{Duty: m.Duty(c.Duty), ImplFailed: c.ImplFailed, Worked: c.Worked, Avoid: c.Avoid, Builder: c.Builder,
				Maker: m.Model{Name: c.MakerModel, Family: c.MakerFamily}}
			model, level, ok := m.Choose(need, offers[worker].models)
			if !ok {
				break
			}
			if level > 1 && now.Sub(c.ReadyAt) < s.cfg.Defer && betterElsewhere(need, level, worker, c.Kind, offers) {
				continue
			}
			job, err := s.assign(tx, c, worker, model, level, now)
			if err != nil {
				return err
			}
			if job != nil {
				got = append(got, *job)
				given[c.Project]++
			}
		}
		return store.Set[store.Worker](tx, worker, store.Fields{"free": free - len(got)})
	})
	return got, err
}

// offer is what a worker has, and what it can be given.
type offer struct {
	models []m.Model
	can    []string // kinds and duties, such as "go/build"; "go/" means all duties
}

// offers lists what this worker offers, and every other one that would take work now.
func (s *Server) offers(tx *store.Tx, worker int64, now time.Time) (map[int64]offer, error) {
	rows, err := store.Offers(tx, worker, now.Add(-s.cfg.Silence))
	if err != nil {
		return nil, err
	}
	all := map[int64]offer{}
	for _, o := range rows {
		x := m.Model{Name: o.Name, Family: o.Family, Strength: m.Strength(o.Strength)}
		all[o.Worker] = offer{append(all[o.Worker].models, x), slices.Clone(o.Can)}
	}
	return all, nil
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

func (s *Server) assign(tx *store.Tx, c store.Candidate, worker int64, model m.Model, level int, now time.Time) (*Job, error) {
	token, h := newToken()
	job := &Job{Token: token, Piece: c.Piece, Duty: m.Duty(c.Duty), Model: model.Name, LimitSeconds: int(s.cfg.JobLimit.Seconds()), Kind: c.Kind}
	if s.cfg.Repos != nil && c.Kind != "toy" {
		// A check of the code reads the newest commit. A plan starts from the newest
		// trusted one, and the rest of the work from the plan's.
		switch job.Base = c.Base; {
		case s.cfg.Repos.Head(c.Project) == "":
			return nil, nil // not fetched yet since the server started
		case job.Duty == m.Vet:
			job.Base = c.Seen
		case job.Base == "" || job.Duty == m.Design || job.Duty == m.Setup || slices.Contains(m.PlanDuties, job.Duty):
			job.Base = c.Trusted
		}
		if job.Base == "" {
			return nil, nil
		}
	}
	if job.Duty == m.Judge {
		job.Requirement = m.JudgeRequirement(c.Slot)
	}
	var err error
	if job.Try, err = store.Tries(tx, c.Piece, c.Duty, c.Slot); err != nil {
		return nil, err
	}
	if ok, err := store.Lease(tx, c.Job); err != nil || !ok {
		return nil, err
	}
	a := store.Attempt{JobID: c.Job, PieceID: c.Piece, Duty: c.Duty, WorkerID: worker, Model: model.Name, Family: model.Family,
		Strength: string(model.Strength), Independence: level, TokenHash: h, StartedAt: now, Deadline: now.Add(s.cfg.JobLimit), Base: job.Base}
	err = store.Add(tx, &a)
	job.Attempt = a.ID
	return job, err
}

// Heartbeat records which attempts a worker is running, and returns those it should stop.
func (s *Server) Heartbeat(ctx context.Context, session string, running []int64, free int) (stop []int64, err error) {
	var missing []int64
	if running == nil {
		running = []int64{}
	}
	err = s.db.Write(ctx, "heartbeat", func(tx *store.Tx) error {
		worker, err := s.seen(tx, session, free)
		if err != nil {
			return err
		}
		if _, err := store.SetWhere[store.Attempt](tx, store.Where{"worker_id": worker, "ended_at": nil, "listed": false, "id": running},
			store.Fields{"listed": true}); err != nil {
			return err
		}
		listed, err := store.Listed(tx, worker)
		if err != nil {
			return err
		}
		missing = nil
		for _, a := range listed {
			if !slices.Contains(running, a) {
				missing = append(missing, a)
			}
		}
		// One that has handed in its work ends by itself, and then says what it cost.
		live, err := store.Unfinished(tx, worker, running)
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

// loadAttempt reads an attempt by its id, or by its token's hash.
func loadAttempt(tx *store.Tx, id int64, token []byte) (*attempt, error) {
	var r *store.AttemptJob
	var err error
	if token != nil {
		r, err = store.AttemptByToken(tx, token)
	} else {
		r, err = store.AttemptByID(tx, id)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, refuse(CodeRevoked, "this job token is not valid")
	} else if err != nil {
		return nil, err
	}
	return &attempt{ID: r.ID, Job: r.Job, Piece: r.Piece, Worker: r.Worker, Key: m.JobKey{Duty: m.Duty(r.Duty), Slot: r.Slot},
		Model: r.Model, Independence: r.Independence, BlindLocked: r.BlindLocked, Outcome: r.Outcome}, nil
}

// endAttempt reads a live attempt's piece and lets fn end it. It does nothing if the attempt has already ended.
func (s *Server) endAttempt(ctx context.Context, id int64, name string, fn func(*store.Tx, *engine.Piece, *attempt) error) error {
	return s.db.Write(ctx, name, func(tx *store.Tx) error {
		a, err := loadAttempt(tx, id, nil)
		if err != nil || a.Outcome != nil {
			return err
		}
		p, err := engine.Lock(tx, a.Piece)
		if err != nil {
			return err
		}
		return fn(tx, p, a)
	})
}

func (s *Server) lose(ctx context.Context, id int64, reason string) error {
	return s.endAttempt(ctx, id, "lose", func(tx *store.Tx, p *engine.Piece, a *attempt) error {
		return engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.JobLost, Job: a.Key}, Attempt: a.ID, Outcome: "lost", Reason: reason}, s.now())
	})
}

func (s *Server) fail(ctx context.Context, id int64, reason string) error {
	return s.endAttempt(ctx, id, "fail", func(tx *store.Tx, p *engine.Piece, a *attempt) error {
		return engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.JobFailed, Job: a.Key}, Attempt: a.ID, Outcome: "failed", Reason: reason}, s.now())
	})
}

func (s *Server) release(ctx context.Context, id int64, outcome, reason string) error {
	return s.endAttempt(ctx, id, "release", func(tx *store.Tx, p *engine.Piece, a *attempt) error {
		avoid := ""
		if outcome == "outage" {
			avoid = a.Model
		}
		return engine.Release(tx, p, a.Key, outcome, reason, avoid, outcome == "outage", s.now())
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
	err := s.db.Write(ctx, "ended", func(tx *store.Tx) (err error) {
		if a, err = s.authorize(tx, q.Session, q.Token); err != nil {
			return err
		}
		return store.Set[store.Attempt](tx, a.ID, store.Fields{"cost_usd": q.Used.CostUSD, "input_tokens": q.Used.InputTokens,
			"cached_tokens": q.Used.CachedTokens, "output_tokens": q.Used.OutputTokens, "turns": q.Used.Turns, "doing": ""})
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
	return s.db.Write(ctx, "report", func(tx *store.Tx) error {
		w, err := store.SessionWorker(tx, session)
		if errors.Is(err, store.ErrNotFound) {
			return refuse(CodeReplaced, "this worker was revoked, or connected again from somewhere else")
		} else if err != nil {
			return err
		}
		return store.Set[store.Worker](tx, w.ID, store.Fields{"paused": st.Paused, "paused_until": st.Until, "usage": store.Map[float64](st.Usage)})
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
	return s.db.Write(ctx, "doing", func(tx *store.Tx) error {
		a, err := s.authorize(tx, session, token)
		if err != nil || a.Outcome != nil {
			return err
		}
		switch kind {
		case "":
			if _, err = store.SetWhere[store.Attempt](tx, store.Where{"id": a.ID, "ended_at": nil}, store.Fields{"doing": text}); err == nil {
				err = store.Add(tx, &store.Step{AttemptID: a.ID, At: s.now(), Kind: "did", Text: text})
			}
		case "said":
			err = store.Add(tx, &store.Step{AttemptID: a.ID, At: s.now(), Kind: "said", Text: text})
		case "failed":
			err = store.MarkLastFailed(tx, a.ID)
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
	err := s.db.Read(ctx, func(tx *store.Tx) error {
		a, err := s.authorize(tx, session, token)
		if err != nil {
			return err
		}
		if a.Outcome != nil {
			return refuse(CodeRevoked, "this job is over")
		}
		project, base, err = store.AttemptProject(tx, a.ID)
		return err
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
	var all []store.Project
	if err := s.db.Read(ctx, func(tx *store.Tx) (err error) {
		all, err = store.ProjectsWithRepos(tx)
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, p := range all {
		head, err := s.cfg.Repos.Refresh(ctx, p.ID, p.Repo, p.Trunk)
		if err == nil {
			err = s.db.Write(ctx, "look", func(tx *store.Tx) error { return s.look(ctx, tx, p.ID, head) })
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Repo, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) authorize(tx *store.Tx, session, token string) (*attempt, error) {
	w, err := store.SessionWorker(tx, session)
	if errors.Is(err, store.ErrNotFound) {
		return nil, refuse(CodeReplaced, "this worker was revoked, or connected again from somewhere else")
	} else if err != nil {
		return nil, err
	}
	a, err := loadAttempt(tx, 0, hash(token))
	if err == nil && a.Worker != w.ID {
		return nil, refuse(CodeRevoked, "this job token is not valid")
	}
	return a, err
}

// Sweep releases the jobs of silent workers, jobs that never reached their
// worker, and jobs whose worker did not stop them in time. Silence is not
// counted from before this server started.
func (s *Server) Sweep(ctx context.Context) error {
	now := s.now()
	var silent, unlisted, late []int64
	err := s.db.Read(ctx, func(tx *store.Tx) (err error) {
		if silent, err = store.Silent(tx, s.started, now.Add(-s.cfg.Silence)); err != nil {
			return err
		}
		if unlisted, err = store.Unlisted(tx, s.started, now.Add(-s.cfg.Silence)); err != nil {
			return err
		}
		late, err = store.Late(tx, now.Add(-s.cfg.JobGrace))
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
