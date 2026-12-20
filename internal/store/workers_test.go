package store

import (
	"errors"
	"testing"
	"time"
)

func TestStartSession(t *testing.T) {
	with(t, func(f *fx) {
		w := f.worker("w", func(w *Worker) { w.TokenHash, w.Paused, w.Free = []byte("token"), "tired", 3 })
		f.worker("gone", func(w *Worker) { w.TokenHash, w.Revoked = []byte("old"), true })
		id, err := StartSession(f.tx, []byte("token"), "new", f.now)
		f.must(err)
		got, _ := Get[Worker](f.tx, id)
		if id != w || got.Session != "new" || got.Paused != "" || got.Free != 0 {
			t.Fatalf("%+v", got)
		}
		for _, token := range []string{"old", "nobody"} {
			if _, err := StartSession(f.tx, []byte(token), "x", f.now); !errors.Is(err, ErrNotFound) {
				t.Fatal(token, err)
			}
		}
	})
}

func TestSeen(t *testing.T) {
	with(t, func(f *fx) {
		w := f.worker("w")
		later := f.now.Add(time.Minute)
		id, err := Seen(f.tx, "s-w", later, 2)
		f.must(err)
		got, _ := Get[Worker](f.tx, id)
		if id != w || !got.LastSeen.Equal(later) || got.Free != 2 {
			t.Fatalf("%+v", got)
		}
		if _, err := Seen(f.tx, "", later, 2); !errors.Is(err, ErrNotFound) {
			t.Fatal("an empty session was taken")
		}
	})
}

func TestSessionWorker(t *testing.T) {
	with(t, func(f *fx) {
		w := f.worker("w")
		f.worker("r", func(w *Worker) { w.Revoked = true })
		got, err := SessionWorker(f.tx, "s-w")
		f.must(err)
		eq(t, "worker", got.ID, w)
		for _, s := range []string{"s-r", "", "s-x"} {
			if _, err := SessionWorker(f.tx, s); !errors.Is(err, ErrNotFound) {
				t.Fatal(s, err)
			}
		}
	})
}

func TestLiveAttempts(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, worker, _, attempt := f.basics()
		f.attempt(f.job(piece, "tests", 0, "done"), worker, f.ended("done"))
		live, err := LiveAttempts(f.tx, worker)
		f.must(err)
		same(t, "live", live, []int64{attempt})
	})
}

func TestUnfinished(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, worker, _, attempt := f.basics()
		done := f.attempt(f.job(piece, "tests", 0, "done"), worker, f.ended("done"))
		failed := f.attempt(f.job(piece, "audit", 0, "failed"), worker, f.ended("failed"))
		other := f.attempt(f.job(piece, "describe", 0, "leased"), f.worker("other"))
		got, err := Unfinished(f.tx, worker, []int64{attempt, done, failed, other, 99})
		f.must(err)
		same(t, "unfinished", got, []int64{attempt, done})
		got, err = Unfinished(f.tx, worker, nil)
		f.must(err)
		same(t, "among none", got, []int64{})
	})
}

func TestListed(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, worker, _, unlisted := f.basics()
		listed := f.attempt(f.job(piece, "tests", 0, "leased"), worker, func(a *Attempt) { a.Listed = true })
		f.attempt(f.job(piece, "audit", 0, "done"), worker, func(a *Attempt) { a.Listed = true }, f.ended("done"))
		got, err := Listed(f.tx, worker)
		f.must(err)
		same(t, "listed", got, []int64{listed})
		_ = unlisted
	})
}

func TestAttemptByID(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, worker, _, _ := f.basics()
		job := f.job(piece, "judge", 5, "leased")
		a := f.attempt(job, worker, func(a *Attempt) { a.Independence, a.BlindLocked = 3, true })
		got, err := AttemptByID(f.tx, a)
		f.must(err)
		same(t, "attempt", got, &AttemptJob{ID: a, Job: job, Piece: piece, Worker: worker, Duty: "judge", Slot: 5, Model: "m", Independence: 3, BlindLocked: true})
		if _, err := AttemptByID(f.tx, 99); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestAttemptByToken(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, worker, _, _ := f.basics()
		a := f.attempt(f.job(piece, "tests", 0, "done"), worker, func(a *Attempt) { a.TokenHash = []byte{0, 1, 2} }, f.ended("done"))
		got, err := AttemptByToken(f.tx, []byte{0, 1, 2})
		f.must(err)
		if got.ID != a || *got.Outcome != "done" {
			t.Fatalf("%+v", got)
		}
		if _, err := AttemptByToken(f.tx, []byte{0, 1}); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestMarkLastFailed(t *testing.T) {
	with(t, func(f *fx) {
		_, _, _, _, _, a := f.basics()
		for _, s := range []Step{{Kind: "did", Text: "one"}, {Kind: "did", Text: "two"}, {Kind: "said", Text: "three"}} {
			s.AttemptID, s.At = a, f.now
			f.add(&s)
		}
		f.must(MarkLastFailed(f.tx, a))
		steps, err := Find[Step](f.tx, Where{"attempt_id": a, "failed": true})
		f.must(err)
		if len(steps) != 1 || steps[0].Text != "two" {
			t.Fatalf("%+v", steps)
		}
	})
}

func TestAttemptProject(t *testing.T) {
	with(t, func(f *fx) {
		project, _, _, _, _, a := f.basics()
		f.set(&Attempt{}, a, Fields{"base": "c9"})
		p, base, err := AttemptProject(f.tx, a)
		f.must(err)
		if p != project || base != "c9" {
			t.Fatal(p, base)
		}
	})
}

func TestProjectsWithRepos(t *testing.T) {
	with(t, func(f *fx) {
		f.project("toy")
		c := f.project("code", code)
		got, err := ProjectsWithRepos(f.tx)
		f.must(err)
		if len(got) != 1 || got[0].ID != c || got[0].Repo != "/repo" || got[0].Trunk != "main" {
			t.Fatalf("%+v", got)
		}
	})
}

func TestSilent(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, quiet, _, a := f.basics()
		f.set(&Worker{}, quiet, Fields{"last_seen": f.now.Add(-time.Hour)})
		chatty := f.worker("chatty")
		f.attempt(f.job(piece, "tests", 0, "leased"), chatty)
		got, err := Silent(f.tx, f.now.Add(-2*time.Hour), f.now.Add(-time.Minute))
		f.must(err)
		same(t, "silent", got, []int64{a})
		// Silence before the server started does not count.
		got, err = Silent(f.tx, f.now, f.now.Add(-time.Minute))
		f.must(err)
		same(t, "since the start", got, []int64{})
	})
}

func TestUnlisted(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, worker, _, a := f.basics()
		f.attempt(f.job(piece, "tests", 0, "leased"), worker, func(a *Attempt) { a.Listed = true })
		got, err := Unlisted(f.tx, f.now.Add(-time.Hour), f.now)
		f.must(err)
		same(t, "unlisted", got, []int64{a})
		got, err = Unlisted(f.tx, f.now.Add(time.Second), f.now)
		f.must(err)
		same(t, "since the start", got, []int64{})
	})
}

func TestLate(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, worker, _, a := f.basics()
		f.attempt(f.job(piece, "tests", 0, "leased"), worker, func(a *Attempt) { a.Deadline = f.now.Add(3 * time.Hour) })
		got, err := Late(f.tx, f.now.Add(2*time.Hour))
		f.must(err)
		same(t, "late", got, []int64{a})
	})
}

func TestOffers(t *testing.T) {
	with(t, func(f *fx) {
		me := f.worker("me", func(w *Worker) { w.Free = 0 })
		free := f.worker("free", func(w *Worker) { w.Free = 2 })
		f.worker("resting", func(w *Worker) { w.Free, w.Paused = 2, "limit" })
		f.worker("silent", func(w *Worker) { w.Free, w.LastSeen = 2, nil })
		for i, w := range []int64{me, free, 3, 4} {
			f.add(&WorkerModel{WorkerID: w, Position: 0, Name: "a", Family: "x", Strength: "cheap"})
			f.add(&WorkerModel{WorkerID: w, Position: 1, Name: "b", Family: "y", Strength: "strong"})
			f.add(&WorkerCan{WorkerID: w, Kind: "toy", Duty: []string{"", "build", "", ""}[i]})
		}
		got, err := Offers(f.tx, me, f.now.Add(-time.Minute))
		f.must(err)
		same(t, "offers", got, []Offer{{me, []string{"toy/"}, "a", "x", "cheap"}, {me, []string{"toy/"}, "b", "y", "strong"},
			{free, []string{"toy/build"}, "a", "x", "cheap"}, {free, []string{"toy/build"}, "b", "y", "strong"}})
	})
}

func TestTries(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, worker, job, _ := f.basics()
		f.set(&Job{}, job, Fields{"status": "failed"})
		f.attempt(f.job(piece, "build", 0, "leased"), worker)
		f.attempt(f.job(piece, "build", 1, "leased"), worker)
		n, err := Tries(f.tx, piece, "build", 0)
		f.must(err)
		eq(t, "tries", n, 3)
		n, err = Tries(f.tx, piece, "audit", 0)
		f.must(err)
		eq(t, "first try", n, 1)
	})
}

func TestSpent(t *testing.T) {
	with(t, func(f *fx) {
		project, _, piece, worker, _, _ := f.basics()
		s, err := Spent(f.tx, project)
		f.must(err)
		if s.Spent != 0 || s.Room != nil {
			t.Fatalf("%+v", s)
		}
		cost := func(usd float64, outcome string) func(*Attempt) {
			return func(a *Attempt) { a.CostUSD = usd; f.ended(outcome)(a) }
		}
		f.attempt(f.job(piece, "tests", 0, "done"), worker, cost(2, "done"))
		f.attempt(f.job(piece, "audit", 0, "done"), worker, cost(4, "done"))
		f.attempt(f.job(piece, "describe", 0, "failed"), worker, cost(0, "lost")) // counts as an average one
		budget := 20.0
		f.set(&Project{}, project, Fields{"budget_usd": budget})
		s, err = Spent(f.tx, project)
		f.must(err)
		// 9 spent; each more is taken to cost 4, so 2 more, less the one at work.
		if s.Spent != 9 || s.Room == nil || *s.Room != 1 {
			t.Fatalf("%v %v", s.Spent, *s.Room)
		}
	})
}

func TestCandidates(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, me, _, _ := f.basics()
		f.add(&WorkerCan{WorkerID: me, Kind: "toy"})
		f.add(&WorkerModel{WorkerID: me, Position: 0, Name: "a", Family: "x", Strength: "cheap"})
		build := f.job(piece, "tests", 0, "ready")
		audit := f.job(piece, "audit", 0, "ready")
		plan := f.piece(f.run(project, "planning"), "plan", "talking")
		talk := f.job(plan, "plan", 0, "ready")
		f.job(piece, "describe", 0, "done")
		later := f.job(piece, "judge", 2, "ready")
		f.set(&Job{}, later, Fields{"ready_at": f.now.Add(time.Hour)})
		paused := f.piece(f.run(project, "paused"), "goal", "building")
		f.job(paused, "build", 0, "ready")
		c := f.project("code", code)
		f.set(&Project{}, c, Fields{"seen": "c2"})
		unchecked := f.piece(f.run(c, "active"), "goal", "building")
		f.job(unchecked, "build", 0, "ready")
		got, err := Candidates(f.tx, me, f.now)
		f.must(err)
		var jobs []int64
		for _, c := range got {
			jobs = append(jobs, c.Job)
		}
		// The user waits for the conversation, then come the checks, then the rest.
		same(t, "jobs", jobs, []int64{talk, audit, build})
		if got[1].Run != run || got[1].Kind != "toy" || got[1].Room != nil || len(got[1].Worked) != 1 {
			t.Fatalf("%+v", got[1])
		}
		// Over its budget, a project offers nothing.
		f.set(&Project{}, project, Fields{"budget_usd": 0.5})
		got, err = Candidates(f.tx, me, f.now)
		f.must(err)
		eq(t, "over budget", len(got), 0)
	})
}

func TestLease(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, leased, _ := f.basics()
		ready := f.job(piece, "tests", 0, "ready")
		ok, err := Lease(f.tx, ready)
		f.must(err)
		again, err := Lease(f.tx, leased)
		f.must(err)
		if !ok || again {
			t.Fatal(ok, again)
		}
	})
}
