package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"balto/internal/client"
	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/pgtest"
	"balto/internal/server"
	"balto/internal/store"
	"balto/internal/worker"
)

func TestMain(t *testing.M) {
	engine.FirstDelay = 5 * time.Millisecond
	if os.Getenv("BALTO_TEST_LOG") == "" { // crashing servers make a great deal of noise
		slog.SetDefault(slog.New(slog.DiscardHandler))
	}
	os.Exit(t.Run())
}

// host is a real server behind HTTP that starts again each time it crashes.
type host struct {
	t       *testing.T
	url     string
	ts      *httptest.Server
	now     atomic.Pointer[server.Server]
	handler atomic.Pointer[http.Handler]
	hook    func(stage, name string) error
	again   chan struct{}
	stop    func()
	close   func()
}

func newHost(t *testing.T, hook func(stage, name string) error) *host {
	first, url := pgtest.DB(t)
	first.Close()
	h := &host{t: t, url: url, hook: hook, again: make(chan struct{}, 1)}
	h.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*h.handler.Load()).ServeHTTP(w, r) }))
	h.start()
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				h.stop()
				return
			case <-h.again:
				h.stop()
				h.start()
			}
		}
	}()
	h.close = sync.OnceFunc(func() { h.ts.Close(); close(quit); <-done })
	t.Cleanup(h.close)
	return h
}

func (h *host) start() {
	db, err := store.Open(ctx, h.url)
	if err != nil {
		h.t.Error(err)
		return
	}
	// The old server's lock goes only when Postgres notices that its connection has closed.
	for err = db.BecomeServer(ctx); errors.Is(err, store.ErrAnotherServer); err = db.BecomeServer(ctx) {
		time.Sleep(time.Millisecond)
	}
	if err != nil {
		h.t.Error(err)
		return
	}
	db.Hook = func(stage, name string) error {
		err := h.hook(stage, name)
		if err != nil {
			h.again <- struct{}{}
		}
		return err
	}
	s := server.New(db, server.Config{Silence: 400 * time.Millisecond, Defer: time.Millisecond}) // a run abandoned by a crash must not wait for its lease
	if err := s.Recover(ctx); err != nil {
		h.t.Error(err)
		return
	}
	handler := s.WorkerHandler()
	h.now.Store(s)
	h.handler.Store(&handler)
	c, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { s.Loop(c, 20*time.Millisecond, 2*time.Millisecond) })
	h.stop = func() { cancel(); wg.Wait(); db.Close() }
}

// retry makes an operator's call again if the server crashed during it.
func (h *host) retry(fn func(*server.Server) error) {
	h.t.Helper()
	for range 400 {
		err := fn(h.now.Load())
		var refused *server.Error
		if err == nil {
			return
		}
		if errors.As(err, &refused) {
			h.t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatal("the server did not come back")
}

func (h *host) work(c context.Context, token string, fake *worker.Fake) error {
	w := &worker.Worker{Client: &client.Client{Base: h.ts.URL, Token: token, HTTP: h.ts.Client()}, Adapter: fake, Slots: 4,
		Models: []m.Model{cheapA, strongB}, Heartbeat: 20 * time.Millisecond, Poll: 8 * time.Millisecond}
	return w.Run(c)
}

func (h *host) wait(piece int64) server.PieceDetail {
	h.t.Helper()
	var d server.PieceDetail
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		h.retry(func(s *server.Server) (err error) { d, err = s.Piece(ctx, piece); return })
		if d.State == m.Accepted || d.State == m.Stuck {
			return d
		}
	}
	b, _ := json.MarshalIndent(d, "", " ")
	h.t.Fatalf("never finished: %s", b)
	return d
}

// setup creates a worker and a run before anything is allowed to crash.
func (h *host) setup() (token string, piece int64) {
	h.t.Helper()
	s := h.now.Load()
	token, err := s.AddWorker(ctx, "w")
	if err == nil {
		_, err = s.CreateProject(ctx, "p")
	}
	if err == nil {
		_, piece, err = s.StartRun(ctx, "p", spec)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return
}

func calm(string, string) error { return nil }

func TestOverHTTP(t *testing.T) {
	for _, c := range []struct {
		name    string
		rules   []worker.Rule
		charged map[m.Role]int
	}{
		{"nothing goes wrong", nil, map[m.Role]int{}},
		{"bad build twice", []worker.Rule{{Duty: m.Build, Try: 1, Do: worker.DoBad}, {Duty: m.Build, Try: 2, Do: worker.DoBad}}, map[m.Role]int{m.Impl: 2}},
		{"silent architect", []worker.Rule{{Duty: m.Design, Try: 1, Do: worker.DoSilent}}, map[m.Role]int{m.Architect: 1}},
		{"outage", []worker.Rule{{Duty: m.Audit, Try: 1, Do: worker.DoOutage}}, map[m.Role]int{}},
		{"worker crash", []worker.Rule{{Duty: m.Describe, Try: 1, Do: worker.DoCrash}}, map[m.Role]int{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t, calm)
			token, piece := h.setup()
			run, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				for run.Err() == nil { // like a service manager, start a crashed worker again
					if err := h.work(run, token, &worker.Fake{Rules: c.rules}); err != nil && !errors.Is(err, worker.ErrCrash) && run.Err() == nil {
						t.Error(err)
						return
					}
				}
			}()
			d := h.wait(piece)
			cancel()
			<-done
			if d.State != m.Accepted || !reflect.DeepEqual(d.Failed, c.charged) {
				t.Fatalf("%s, failed %v", d.State, d.Failed)
			}
		})
	}
}

func TestHangingAgent(t *testing.T) {
	h := newHost(t, calm)
	token, piece := h.setup()
	run, cancel := context.WithCancel(ctx)
	done := make(chan error)
	go func() { done <- h.work(run, token, &worker.Fake{Rules: []worker.Rule{{Do: worker.DoHang}}}) }()
	for {
		st, err := h.now.Load().Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Pieces[0].Working) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel() // shutting the worker down hands the job back
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	d, err := h.now.Load().Piece(ctx, piece)
	st, _ := h.now.Load().Status(ctx)
	if err != nil || len(d.Failed) != 0 || len(st.Pieces[0].Waiting) != 1 {
		t.Fatalf("%v %+v %v", d.Failed, st.Pieces, err)
	}
}

// The server crashes just before, then just after, the first commit, the second, and so on.
func TestCrashAtEveryCommit(t *testing.T) {
	quiet := map[string]bool{"heartbeat": true, "sweep": true, "piece": true, "recover": true}
	for _, stage := range []string{"before", "after"} {
		for lane := range 4 {
			t.Run(fmt.Sprint(stage, " ", lane), func(t *testing.T) {
				t.Parallel()
				crashes := 0
				for n := lane; ; n += 4 {
					var count atomic.Int64
					var armed, crashed atomic.Bool
					var where atomic.Value
					h := newHost(t, func(s, name string) error {
						if s == stage && armed.Load() && !quiet[name] && count.Add(1) == int64(n+1) {
							where.Store(name)
							crashed.Store(true)
							return errors.New("crash")
						}
						return nil
					})
					token, piece := h.setup()
					armed.Store(true)
					run, cancel := context.WithCancel(ctx)
					done := make(chan error)
					go func() { done <- h.work(run, token, &worker.Fake{}) }()
					d := h.wait(piece)
					armed.Store(false)
					cancel()
					if err := <-done; err != nil {
						t.Fatalf("commit %d (%v): %v", n, where.Load(), err)
					}
					h.close()
					if d.State != m.Accepted || len(d.Failed) != 0 {
						for _, x := range d.History {
							t.Log(x.At.Format("05.000"), x.Event, x.From, x.To, x.Charged, x.Reason)
						}
						t.Fatalf("commit %d (%v): %s %v", n, where.Load(), d.State, d.Failed)
					}
					seen := map[string]int{}
					for _, x := range d.History {
						seen[x.Event]++
					}
					for _, once := range []string{"created", "plan_submitted", "plan_approved", "tests_submitted", "wrong_answers_submitted",
						"result_submitted", "testing_passed", "audit_passed", "description_submitted", "description_approved", "landing_passed"} {
						if seen[once] != 1 {
							t.Fatalf("commit %d (%v): %s happened %d times", n, where.Load(), once, seen[once])
						}
					}
					if !crashed.Load() {
						break
					}
					crashes++
				}
				t.Logf("%d crashes", crashes)
				if crashes < 5 {
					t.Fatal("too few to mean anything")
				}
			})
		}
	}
}
