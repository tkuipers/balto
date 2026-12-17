package server_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/server"
	"balto/internal/worker"
)

// Agents here run as coroutines: each waits for the test to answer its next
// tool call, so the order of everything comes from the seed.
type agent struct {
	job     server.Job
	session string
	ask     chan ask
	answer  chan server.Answer
	gone    chan struct{}
	last    *ask
	lastAns server.Answer
}

type ask struct {
	id, tool string
	args     json.RawMessage
}

var errGone = errors.New("gone")

func newAgent(session string, j server.Job, do string) *agent {
	a := &agent{job: j, session: session, ask: make(chan ask), answer: make(chan server.Answer), gone: make(chan struct{})}
	go func() {
		defer close(a.ask)
		if do == worker.DoSilent {
			return
		}
		n := 0
		worker.Work(j, do, func(tool string, args any) (server.Answer, error) {
			n++
			b, _ := json.Marshal(args)
			select {
			case a.ask <- ask{fmt.Sprint("call", n), tool, b}:
			case <-a.gone:
				return server.Answer{}, errGone
			}
			select {
			case x := <-a.answer:
				return x, nil
			case <-a.gone:
				return server.Answer{}, errGone
			}
		}, func() error { return nil })
	}()
	return a
}

type simWorker struct {
	token, session string
	agents         []*agent
	silent         bool
}

type sim struct {
	*rig
	seed       uint64
	rnd        *rand.Rand
	workers    []*simWorker
	old        []*agent // agents whose worker died or whose job is over
	run, piece int64
	paused     bool
	seen       int64   // the last transition that check has looked at
	state      m.State // and the state it found
}

func (s *sim) must(err error, what string) {
	s.Helper()
	if err != nil {
		s.Fatalf("seed %d: %s: %v", s.seed, what, err)
	}
}

func (s *sim) drop(w *simWorker, i int) {
	a := w.agents[i]
	close(a.gone)
	s.old = append(s.old, a)
	w.agents = slices.Delete(w.agents, i, i+1)
}

func (s *sim) advance(w *simWorker, i int) {
	a := w.agents[i]
	q, more := <-a.ask
	if !more {
		s.must(s.Ended(ctx, w.session, a.job.Token, server.EndFinished, ""), "ended")
		s.drop(w, i)
		return
	}
	ans, err := s.Tool(ctx, w.session, a.job.Token, q.id, q.tool, q.args)
	if code(err) == server.CodeRevoked { // the job was taken away meanwhile
		s.drop(w, i)
		return
	}
	s.must(err, q.tool)
	if !ans.OK && ans.Error.Code != "tests_running" {
		s.Fatalf("seed %d: %s refused: %s", s.seed, q.tool, ans.Error.Message)
	}
	a.last, a.lastAns = &q, ans
	a.answer <- ans
}

func (s *sim) step() {
	r := s.rnd
	w := s.workers[r.IntN(len(s.workers))]
	switch x := r.IntN(100); {
	case x < 45:
		for range 3 {
			if len(w.agents) > 0 && !w.silent {
				s.advance(w, r.IntN(len(w.agents)))
			}
		}
	case x < 60:
		if w.silent {
			return
		}
		jobs, err := s.Claim(ctx, w.session, 3-len(w.agents))
		s.must(err, "claim")
		for _, j := range jobs {
			do := ""
			if r.IntN(100) < 22 {
				options := []string{worker.DoBad, worker.DoSilent}
				if j.Duty == m.Tests || j.Duty == m.Audit {
					options = append(options, worker.DoUnfair, worker.DoUnfair)
				} else if j.Duty == m.Build {
					options = append(options, worker.DoFlaky)
				} else if j.Duty == m.Describe {
					options = append(options, worker.DoMismatch)
				}
				do = options[r.IntN(len(options))]
			}
			w.agents = append(w.agents, newAgent(w.session, j, do))
		}
	case x < 72:
		_, err := s.TestStep(ctx)
		s.must(err, "test")
	case x < 84:
		s.clock = s.clock.Add(time.Duration(r.IntN(25)) * time.Second)
		s.beat()
		s.must(s.Sweep(ctx), "sweep")
	case x < 88: // the same call again, as after a lost reply
		if w.silent {
			return
		}
		for _, a := range w.agents {
			if a.last == nil {
				continue
			}
			ans, err := s.Tool(ctx, w.session, a.job.Token, a.last.id, a.last.tool, a.last.args)
			if code(err) == server.CodeRevoked {
				continue
			}
			s.must(err, "repeat")
			if one, two := asJSON(ans), asJSON(a.lastAns); one != two {
				s.Fatalf("seed %d: a repeated %s got %s, then %s", s.seed, a.last.tool, two, one)
			}
		}
	case x < 91: // a late call from a job that is over
		if len(s.old) > 0 {
			a := s.old[r.IntN(len(s.old))]
			// Until the server notices that a worker has died, its jobs are still its own.
			var over bool
			s.must(s.db.Pool.QueryRow(ctx, "select ended_at is not null from attempts where id = $1", a.job.Attempt).Scan(&over), "over")
			if _, err := s.Tool(ctx, a.session, a.job.Token, fmt.Sprint("late", s.rnd.Int64()), "get_piece", nil); over && err == nil {
				s.Fatalf("seed %d: a late call was answered", s.seed)
			}
		}
	case x < 94: // a worker dies, and may come back at once
		for len(w.agents) > 0 {
			s.drop(w, 0)
		}
		if w.silent = r.IntN(2) == 0; !w.silent {
			s.login(w)
		}
	case x < 96:
		if w.silent {
			w.silent = false
			s.login(w)
		}
	case x < 98:
		s.restart()
	default:
		action := "resume"
		if !s.paused && r.IntN(4) > 0 {
			return
		} else if !s.paused {
			action = []string{"pause", "stop"}[r.IntN(2)]
		}
		if err := s.SetRun(ctx, s.run, action); code(err) != "run_over" {
			s.must(err, action)
			s.paused = !s.paused
		}
	}
}

// asJSON makes answers comparable, since Postgres reorders the keys it stores.
func asJSON(a server.Answer) string {
	var v any
	json.Unmarshal(a.Result, &v)
	b, _ := json.Marshal([]any{a.OK, v, a.Error})
	return string(b)
}

func (s *sim) login(w *simWorker) {
	var err error
	w.session, err = s.Connect(ctx, w.token, server.Protocol, []m.Model{cheapA, strongB}[:1+s.rnd.IntN(2)])
	s.must(err, "connect")
}

func (s *sim) beat() {
	for _, w := range s.workers {
		if w.silent {
			continue
		}
		running := []int64{}
		for _, a := range w.agents {
			running = append(running, a.job.Attempt)
		}
		stop, err := s.Heartbeat(ctx, w.session, running, 3-len(running))
		s.must(err, "heartbeat")
		for i := len(w.agents) - 1; i >= 0; i-- {
			if slices.Contains(stop, w.agents[i].job.Attempt) {
				s.drop(w, i)
			}
		}
	}
}

// check looks for anything that must never be true, each time the piece has changed.
func (s *sim) check() m.State {
	var last int64
	s.must(s.db.Pool.QueryRow(ctx, "select id from transitions where piece_id = $1 order by id desc limit 1", s.piece).Scan(&last), "last change")
	if last == s.seen {
		return s.state
	}
	s.seen, s.state = last, s.look()
	return s.state
}

func (s *sim) look() m.State {
	tx, err := s.db.Pool.Begin(ctx)
	s.must(err, "begin")
	defer tx.Rollback(ctx)
	p, err := engine.Lock(ctx, tx, s.piece, false)
	s.must(err, "lock")
	st := p.Snap.State
	var runs int
	s.must(tx.QueryRow(ctx, "select count(*) from test_runs where piece_id = $1 and purpose <> 'audit' and status in ('queued', 'running')",
		s.piece).Scan(&runs), "runs")
	want := m.Want(p.Snap)
	if len(want) != len(p.Snap.Live) || slices.ContainsFunc(want, func(j m.JobKey) bool { return !slices.Contains(p.Snap.Live, j) }) {
		s.Fatalf("seed %d: a %s piece has jobs %v but needs %v", s.seed, st, p.Snap.Live, want)
	}
	if (runs == 1) != (m.WantRun(st) != "") {
		s.Fatalf("seed %d: a %s piece has %d test runs", s.seed, st, runs)
	}
	if st != m.Accepted && st != m.Stuck && st != m.Withdrawn && len(want)+runs == 0 {
		s.Fatalf("seed %d: a %s piece is waiting for nothing", s.seed, st)
	}
	if (st == m.Accepted) != (p.RunStatus == "finished") {
		s.Fatalf("seed %d: piece %s, run %s", s.seed, st, p.RunStatus)
	}
	if st == m.Accepted {
		problems, err := engine.AcceptProblems(ctx, tx, s.piece)
		s.must(err, "accept check")
		if len(problems) > 0 {
			s.Fatalf("seed %d: accepted, but %s", s.seed, strings.Join(problems, "; "))
		}
	}
	return st
}

var steps atomic.Int64

func (s *sim) play() m.State {
	retried := false
	for range 5000 {
		steps.Add(1)
		s.step()
		switch st := s.check(); st {
		case m.Accepted, m.Withdrawn:
			return st
		case m.Stuck:
			if retried {
				return st
			}
			retried = true
			s.must(s.Retry(ctx, s.piece, "try again"), "retry")
		default:
			if s.paused && s.rnd.IntN(10) == 0 {
				s.must(s.SetRun(ctx, s.run, "resume"), "resume")
				s.paused = false
			}
			if s.rnd.IntN(3000) == 0 {
				s.must(s.SetRun(ctx, s.run, "cancel"), "cancel")
			}
		}
	}
	s.Fatalf("seed %d: did not finish", s.seed)
	return ""
}

func TestRandomRuns(t *testing.T) {
	total, first := 200, uint64(0)
	if v := os.Getenv("BALTO_RANDOM_RUNS"); v != "" {
		total, _ = strconv.Atoi(v)
	}
	if v := os.Getenv("BALTO_RANDOM_SEED"); v != "" { // to repeat one failure
		first, _ = strconv.ParseUint(v, 10, 64)
		total = 1
	}
	const lanes = 24 // they mostly wait for the database
	var ended sync.Map
	t.Run("lanes", func(t *testing.T) {
		for lane := range min(lanes, total) {
			t.Run(fmt.Sprint(lane), func(t *testing.T) {
				t.Parallel()
				r := newRig(t)
				r.CreateProject(ctx, "p")
				var workers []*simWorker
				for i := range 3 {
					token, err := r.AddWorker(ctx, fmt.Sprint("w", i))
					r.ok(err)
					workers = append(workers, &simWorker{token: token})
				}
				for n := lane; n < total; n += lanes {
					s := &sim{rig: r, seed: first + uint64(n), workers: workers}
					s.rnd = rand.New(rand.NewPCG(s.seed, 7))
					for _, w := range workers {
						w.agents, w.silent = nil, false
						s.login(w)
					}
					var err error
					s.run, s.piece, err = r.StartRun(ctx, "p", spec)
					s.must(err, "start")
					c, _ := ended.LoadOrStore(s.play(), &atomic.Int64{})
					c.(*atomic.Int64).Add(1)
					for _, w := range workers {
						for len(w.agents) > 0 {
							s.drop(w, 0)
						}
					}
				}
			})
		}
	})
	t.Logf("%d steps", steps.Load())
	ended.Range(func(k, v any) bool { t.Logf("%s: %d", k, v.(*atomic.Int64).Load()); return true })
}
