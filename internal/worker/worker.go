// Package worker claims jobs and runs an agent for each.
package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"balto/internal/client"
	m "balto/internal/machine"
	"balto/internal/server"
)

// Call makes one tool call. A refusal is in the answer; an error means the job is over.
type Call func(tool string, args any) (server.Answer, error)

// Env is what an agent's adapter can ask of its worker, for one job.
type Env struct {
	Call  Call
	Files func(ctx context.Context, w io.Writer) error // the job's code, as a tar archive
	Doing func(what string)                            // tells the user what the agent is busy with
	Note  func(kind, text string)                      // "said" for what the agent says, "failed" if what it did last has failed; may be nil
}

// Adapter runs one kind of agent.
type Adapter interface {
	// Can lists what its agents know how to do.
	Can() []server.Can
	// Run returns when the agent has ended. The error says why, if it was not the agent's own doing.
	Run(ctx context.Context, job server.Job, env Env) (server.Used, error)
}

// Gate is an adapter that sometimes should not be given work.
type Gate interface {
	State() server.WorkerState
}

var (
	// ErrOutage is what an adapter returns when the agent could not run through no fault of its own.
	ErrOutage = errors.New("outage")
	// ErrCrash makes the whole worker vanish without a word. Only the fake agent uses it.
	ErrCrash = errors.New("crash")

	errStopped  = errors.New("the server no longer wants this job")
	errShutdown = errors.New("the worker is shutting down")
)

type Worker struct {
	Client    *client.Client
	Models    []m.Model
	Adapter   Adapter
	Slots     int
	Heartbeat time.Duration // default 15 s
	Poll      time.Duration // how often it asks for work when it has none; default 1 s

	session string
	mu      sync.Mutex
	running map[int64]context.CancelCauseFunc
	told    string // the last state reported
}

// Run works until ctx ends, then hands its jobs back. It also returns when the
// server refuses this worker.
func (w *Worker) Run(ctx context.Context) error {
	if w.Heartbeat == 0 {
		w.Heartbeat = 15 * time.Second
	}
	if w.Poll == 0 {
		w.Poll = time.Second
	}
	w.Slots = max(w.Slots, 1)
	w.running = map[int64]context.CancelCauseFunc{}

	// life outlasts ctx, so that jobs can still report to the server while shutting down.
	life, die := context.WithCancelCause(context.Background())
	defer die(nil)
	var hello server.ConnectReply
	if err := w.keepTrying(ctx, "/worker/connect", server.ConnectRequest{Protocol: server.Protocol, Models: w.Models, Can: w.Adapter.Can()}, &hello); err != nil {
		return err
	}
	w.session, w.told = hello.Session, ""

	var jobs sync.WaitGroup
	beat, poll := time.NewTicker(w.Heartbeat), time.NewTicker(w.Poll)
	defer beat.Stop()
	defer poll.Stop()
	for {
		var err error
		select {
		case <-life.Done():
			jobs.Wait()
			return context.Cause(life)
		case <-ctx.Done():
			w.stopAll(errShutdown)
			done := make(chan struct{})
			go func() { jobs.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
			}
			return nil
		case <-beat.C:
			err = w.beat(life)
		case <-poll.C:
			var open bool
			if open, err = w.report(life); open && err == nil {
				err = w.claim(life, &jobs, die)
			}
		}
		var refused *server.Error
		if errors.As(err, &refused) {
			w.stopAll(errStopped)
			die(refused)
		} else if err != nil && life.Err() == nil {
			slog.Warn("cannot reach the server; trying again", "error", err)
		}
	}
}

func (w *Worker) stopAll(why error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, stop := range w.running {
		stop(why)
	}
}

// report tells the server if this worker has stopped or started taking work, and
// returns whether it takes any.
func (w *Worker) report(ctx context.Context) (open bool, err error) {
	gate, ok := w.Adapter.(Gate)
	if !ok {
		return true, nil
	}
	st := gate.State()
	b, _ := json.Marshal(st)
	if string(b) != w.told {
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := w.Client.Call(c, "/worker/report", server.ReportRequest{Session: w.session, State: st}, &server.Empty{}); err != nil {
			return false, err
		}
		w.told = string(b)
	}
	return st.Paused == "", nil
}

func (w *Worker) beat(ctx context.Context) error {
	w.mu.Lock()
	running := slices.Collect(maps.Keys(w.running))
	w.mu.Unlock()
	c, cancel := context.WithTimeout(ctx, w.Heartbeat)
	defer cancel()
	var out server.HeartbeatReply
	if err := w.Client.Call(c, "/worker/heartbeat", server.HeartbeatRequest{Session: w.session, Running: running, Free: w.Slots - len(running)}, &out); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, id := range out.Stop {
		if stop := w.running[id]; stop != nil {
			stop(errStopped)
		}
	}
	return nil
}

func (w *Worker) claim(ctx context.Context, jobs *sync.WaitGroup, die context.CancelCauseFunc) error {
	w.mu.Lock()
	free := w.Slots - len(w.running)
	w.mu.Unlock()
	if free == 0 {
		return nil
	}
	c, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var out server.ClaimReply
	if err := w.Client.Call(c, "/worker/claim", server.ClaimRequest{Session: w.session, Free: free}, &out); err != nil {
		return err
	}
	for _, j := range out.Jobs {
		jctx, stop := context.WithCancelCause(ctx)
		w.mu.Lock()
		w.running[j.Attempt] = stop
		w.mu.Unlock()
		jobs.Go(func() {
			err := w.do(jctx, ctx, j)
			stop(nil)
			if errors.Is(err, ErrCrash) {
				die(ErrCrash)
				return
			}
			w.mu.Lock()
			delete(w.running, j.Attempt)
			w.mu.Unlock()
		})
	}
	return nil
}

// do runs one agent and tells the server how it ended.
func (w *Worker) do(ctx, life context.Context, j server.Job) error {
	run, cancel := context.WithTimeout(ctx, time.Duration(j.LimitSeconds)*time.Second)
	defer cancel()
	tell, told := w.teller(j)
	used, err := w.Adapter.Run(run, j, Env{
		Call: func(tool string, args any) (server.Answer, error) { return w.call(run, j, tool, args) },
		Files: func(ctx context.Context, out io.Writer) error {
			return w.Client.Stream(ctx, "/worker/files", server.DoingRequest{Session: w.session, Token: j.Token}, out)
		},
		Doing: func(what string) { tell("", what) },
		Note:  tell,
	})
	if errors.Is(err, ErrCrash) {
		return err
	}
	told()
	if err != nil && ctx.Err() == nil && run.Err() == nil && !errors.Is(err, ErrOutage) {
		slog.Warn("an agent ended with an error", "duty", j.Duty, "piece", j.Piece, "error", err)
	}
	end := server.EndedRequest{Session: w.session, Token: j.Token, Why: server.EndFinished, Used: used}
	switch {
	case errors.Is(context.Cause(ctx), errStopped):
		return nil
	case errors.Is(context.Cause(ctx), errShutdown):
		end.Why = server.EndStopped
	case errors.Is(run.Err(), context.DeadlineExceeded):
		end.Why = server.EndTimeout
	case errors.Is(err, ErrOutage):
		end.Why, end.Detail = server.EndOutage, strings.TrimPrefix(err.Error(), ErrOutage.Error()+": ")
	}
	return w.keepTrying(life, "/worker/ended", end, &server.Empty{})
}

func (w *Worker) call(ctx context.Context, j server.Job, tool string, args any) (a server.Answer, err error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return a, err
	}
	// The same call id every time, so a call that did arrive is not made twice.
	err = w.keepTrying(ctx, "/worker/tool", server.ToolRequest{Session: w.session, Token: j.Token, CallID: rand.Text(), Tool: tool, Args: raw}, &a)
	return a, err
}

// keepTrying repeats a call until the server answers it or ctx ends.
func (w *Worker) keepTrying(ctx context.Context, path string, in, out any) error {
	for wait := w.Poll; ; wait = min(wait*2, 15*time.Second) {
		err := w.Client.Call(ctx, path, in, out)
		var refused *server.Error
		if err == nil || errors.As(err, &refused) {
			return err
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(wait):
		}
	}
}

// teller returns a function that passes on what an agent does, in order and without
// making it wait, and one that ends this after giving the last of it a moment to
// arrive. It is only for show, so whatever cannot be sent is dropped.
func (w *Worker) teller(j server.Job) (tell func(kind, text string), done func()) {
	ctx, cancel := context.WithCancel(context.Background())
	queue := make(chan server.DoingRequest, 100)
	last := make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		send := func(q server.DoingRequest) {
			c, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			w.Client.Call(c, "/worker/doing", q, &server.Empty{})
		}
		for {
			select {
			case q := <-queue:
				send(q)
			case <-ctx.Done():
				return
			case <-last:
				for {
					select {
					case q := <-queue:
						send(q)
					default:
						return
					}
				}
			}
		}
	}()
	tell = func(kind, text string) {
		select {
		case queue <- server.DoingRequest{Session: w.session, Token: j.Token, Kind: kind, Text: text}:
		default:
		}
	}
	return tell, func() {
		close(last)
		select {
		case <-ended:
		case <-time.After(2 * time.Second):
		}
		cancel()
	}
}
