package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLiveAttemptsOfRun(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, w, _, a := f.basics()
		f.attempt(f.job(piece, "tests", 0, "done"), w, f.ended("done"))
		other := f.piece(f.run(project, "active"), "goal", "building")
		f.attempt(f.job(other, "build", 0, "leased"), w)
		got, err := LiveAttemptsOfRun(f.tx, run)
		f.must(err)
		same(t, "live", got, []int64{a})
	})
}

func TestOpenPieces(t *testing.T) {
	with(t, func(f *fx) {
		_, run, piece, _, _, _ := f.basics()
		f.piece(run, "goal", "withdrawn")
		f.piece(run, "plan", "handed_off")
		setup := f.piece(run, "setup", "preparing")
		got, err := OpenPieces(f.tx, run)
		f.must(err)
		same(t, "open", got, []int64{piece, setup})
	})
}

func TestOpenSetups(t *testing.T) {
	with(t, func(f *fx) {
		_, run, _, _, _, _ := f.basics()
		setup := f.piece(run, "setup", "preparing")
		f.piece(run, "setup", "withdrawn")
		got, err := OpenSetups(f.tx, run)
		f.must(err)
		same(t, "setups", got, []int64{setup})
	})
}

func TestStatusPieces(t *testing.T) {
	with(t, func(f *fx) {
		_, run, piece, w, _, a := f.basics()
		f.set(&Attempt{}, a, Fields{"doing": "reading"})
		f.spec(piece, "Roman", false)
		f.job(piece, "tests", 0, "ready")
		r := f.result(piece, a, "{}")
		f.testRun(piece, "testing", r, "queued")
		stuck := f.piece(run, "plan", "talking")
		f.set(&Piece{}, stuck, Fields{"state": "stuck", "left_state": "talking"})
		f.transition(stuck, "job_failed", "talking", "stuck", "planner", "it gave up")
		f.piece(run, "plan", "withdrawn")
		got, err := StatusPieces(f.tx)
		f.must(err)
		same(t, "lines", got, []PieceLine{
			{Project: "p", Run: run, Status: "active", Piece: piece, Title: "Roman", State: "building", Working: []string{"build on m (w): reading"}, Waiting: []string{"tests", "testing run"}},
			{Project: "p", Run: run, Status: "active", Piece: stuck, Title: "planning: no spec yet", State: "stuck", Working: []string{}, Waiting: []string{}, Reason: "it gave up"}})
		_ = w
	})
}

func TestStatusWorkers(t *testing.T) {
	with(t, func(f *fx) {
		live := f.worker("live")
		f.add(&WorkerModel{WorkerID: live, Position: 1, Name: "b", Family: "x", Strength: "strong"})
		f.add(&WorkerModel{WorkerID: live, Position: 0, Name: "a", Family: "x", Strength: "cheap"})
		f.worker("gone", func(w *Worker) { w.Revoked = true })
		f.worker("never", func(w *Worker) { w.LastSeen = nil })
		got, err := StatusWorkers(f.tx, f.now.Add(-time.Minute))
		f.must(err)
		same(t, "workers", got, []WorkerLine{{Name: "live", LastSeen: &f.now, Models: []string{"a", "b"}, Live: true},
			{Name: "gone", Revoked: true, LastSeen: &f.now, Models: []string{}}, {Name: "never", Models: []string{}}})
	})
}

func TestHistory(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, a := f.basics()
		f.transition(piece, "created", "", "designing", "", "")
		f.add(&Transition{PieceID: piece, At: f.now, Event: "job_failed", FromState: "building", ToState: "building", Charged: "impl", AttemptID: &a, Reason: "r", Detail: "d"})
		got, err := History(f.tx, piece)
		f.must(err)
		same(t, "history", got, []HistoryLine{{At: f.now, Event: "created", To: "designing"},
			{At: f.now, Event: "job_failed", From: "building", To: "building", Charged: "impl", Model: "m", Reason: "r", Detail: "d"}})
	})
}

func TestUsageLines(t *testing.T) {
	with(t, func(f *fx) {
		_, run, piece, w, _, a := f.basics()
		f.set(&Attempt{}, a, Fields{"cost_usd": 1.5, "input_tokens": 10, "cached_tokens": 5, "output_tokens": 2})
		f.attempt(f.job(piece, "build", 1, "leased"), w, func(a *Attempt) { a.CostUSD, a.InputTokens = 0.5, 1 })
		f.attempt(f.job(piece, "tests", 0, "leased"), w)
		got, err := UsageLines(f.tx)
		f.must(err)
		same(t, "usage", got, []UsageLine{{Project: "p", Run: run, Duty: "build", Model: "m", Times: 2, CostUSD: 2, Input: 11, Cached: 5, Output: 2},
			{Project: "p", Run: run, Duty: "tests", Model: "m", Times: 1}})
	})
}

func TestLimitLines(t *testing.T) {
	with(t, func(f *fx) {
		f.worker("quiet")
		f.worker("busy", func(w *Worker) { w.Usage, w.Paused = Map[float64]{"week": 0.5}, "rest" })
		got, err := LimitLines(f.tx)
		f.must(err)
		same(t, "limits", got, []LimitLine{{Worker: "busy", Used: map[string]float64{"week": 0.5}, Paused: "rest"}})
	})
}

func TestBudgetLines(t *testing.T) {
	with(t, func(f *fx) {
		project, _, _, _, _, a := f.basics()
		f.project("free")
		f.set(&Attempt{}, a, Fields{"cost_usd": 2})
		f.set(&Project{}, project, Fields{"budget_usd": 10})
		got, err := BudgetLines(f.tx)
		f.must(err)
		same(t, "budgets", got, []BudgetLine{{Project: "p", Spent: 2, Budget: 10}})
	})
}

func TestAllowMore(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, w, _, _ := f.basics()
		f.attempt(f.job(piece, "tests", 0, "leased"), w)
		f.set(&Run{}, run, Fields{"max_attempts": 1})
		ok, err := AllowMore(f.tx, run, 5)
		f.must(err)
		r, _ := Get[Run](f.tx, run)
		if !ok || *r.MaxAttempts != 7 { // 2 used, and 5 more
			t.Fatal(ok, *r.MaxAttempts)
		}
		ok, err = AllowMore(f.tx, f.run(project, "active"), 5)
		f.must(err)
		eq(t, "with no limit", ok, false)
	})
}

func TestAfter(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		a, b, c := f.child(run, goal, 1, "designing"), f.child(run, goal, 2, "designing"), f.child(run, goal, 3, "designing")
		f.add(&PieceAfter{PieceID: c, AfterID: b})
		f.add(&PieceAfter{PieceID: c, AfterID: a})
		got, err := After(f.tx, c)
		f.must(err)
		same(t, "after", got, []int64{a, b})
	})
}

func TestAllWorking(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, a := f.basics()
		f.attempt(f.job(piece, "tests", 0, "done"), w, f.ended("done"))
		got, err := AllWorking(f.tx)
		f.must(err)
		same(t, "working", got, []Working{{Attempt: a, Piece: piece, Project: "p", Title: "a new spec", Duty: "build", Model: "m", Since: f.now}})
	})
}

func TestWorkingOn(t *testing.T) {
	with(t, func(f *fx) {
		_, run, piece, w, _, a := f.basics()
		f.attempt(f.job(f.piece(run, "goal", "building"), "build", 0, "leased"), w)
		got, err := WorkingOn(f.tx, piece)
		f.must(err)
		if len(got) != 1 || got[0].Attempt != a {
			t.Fatalf("%+v", got)
		}
	})
}

func TestWorkingAt(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, a := f.basics()
		b := f.attempt(f.job(piece, "tests", 0, "leased"), w)
		f.attempt(f.job(piece, "audit", 0, "leased"), w)
		got, err := WorkingAt(f.tx, []string{"build", "tests"})
		f.must(err)
		if len(got) != 2 || got[0].Attempt != a || got[1].Attempt != b {
			t.Fatalf("%+v", got)
		}
	})
}

func TestQueue(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, w, _, _ := f.basics()
		f.add(&WorkerCan{WorkerID: w, Kind: "toy", Duty: "tests"})
		f.job(piece, "tests", 0, "ready")
		f.job(piece, "audit", 0, "ready")
		soon := f.job(piece, "judge", 2, "ready")
		f.set(&Job{}, soon, Fields{"ready_at": f.now.Add(time.Hour)})
		f.job(f.piece(f.run(project, "paused"), "goal", "building"), "build", 0, "ready")
		a := f.child(run, piece, 1, "building")
		b := f.child(run, piece, 2, "designing")
		f.add(&PieceAfter{PieceID: b, AfterID: a})
		got, err := Queue(f.tx, f.now, f.now.Add(-time.Minute))
		f.must(err)
		var lines []string
		for _, q := range got {
			lines = append(lines, string(q.Duty)+": "+q.Why)
		}
		eq(t, "queue", strings.Join(lines, "; "), "audit: no worker can do it; judge: tries again soon; tests: ; build: paused; design: after "+fmt.Sprint(a))
		f.set(&Project{}, project, Fields{"budget_usd": 0.5})
		got, err = Queue(f.tx, f.now, f.now.Add(-time.Minute))
		f.must(err)
		eq(t, "over budget", got[0].Why, "over budget")
	})
}

func TestDoneSince(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, _ := f.basics()
		f.attempt(f.job(piece, "tests", 0, "done"), w, f.ended("done"))
		f.attempt(f.job(piece, "tests", 1, "done"), w, f.ended("done"))
		f.attempt(f.job(piece, "audit", 0, "failed"), w, f.ended("failed"))
		got, err := DoneSince(f.tx, f.now.Add(-time.Hour))
		f.must(err)
		same(t, "done", got, map[string]int{"tests": 2})
		got, err = DoneSince(f.tx, f.now.Add(time.Hour))
		f.must(err)
		eq(t, "later", len(got), 0)
	})
}

func TestOpenTestRuns(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, a := f.basics()
		r := f.result(piece, a, "{}")
		f.testRun(piece, "testing", r, "running")
		f.testRun(piece, "audit", r, "passed")
		got, err := OpenTestRuns(f.tx)
		f.must(err)
		same(t, "runs", got, []Testing{{Piece: piece, Title: "a new spec", Purpose: "testing", Running: true, Project: "p", Since: f.now}})
	})
}

func TestWorkersNow(t *testing.T) {
	with(t, func(f *fx) {
		_, _, _, w, _, _ := f.basics()
		f.set(&Worker{}, w, Fields{"free": 3, "usage": Map[float64]{"day": 0.25}})
		f.worker("old", func(w *Worker) { w.LastSeen = nil })
		f.worker("gone", func(w *Worker) { w.Revoked = true })
		got, err := WorkersNow(f.tx, f.now.Add(-time.Minute))
		f.must(err)
		same(t, "workers", got, []WorkerNow{{Name: "w", Live: true, Used: map[string]float64{"day": 0.25}, Busy: 1, Free: 3}, {Name: "old", Used: map[string]float64{}}})
	})
}

func TestProjectLines(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, _, _, _ := f.basics()
		f.spec(piece, "Roman", false)
		f.piece(run, "goal", "withdrawn")
		plan := f.piece(f.run(project, "planning"), "plan", "talking")
		f.add(&Conversation{PieceID: plan, ProjectID: project, CreatedAt: f.now})
		f.project("empty")
		got, err := ProjectLines(f.tx)
		f.must(err)
		same(t, "projects", got, []ProjectLine{{Name: "p", Open: 1, Planning: "talking", Runs: []RunLine{{ID: run, Title: "Roman"}}}, {Name: "empty", Runs: []RunLine{}}})
	})
}

func TestSince(t *testing.T) {
	with(t, func(f *fx) {
		_, run, piece, _, _, _ := f.basics()
		f.transition(piece, "landing_passed", "landing", "accepted", "", "")
		f.transition(piece, "solution_failed", "testing", "building", "impl", "x")
		f.transition(piece, "retried", "stuck", "building", "", "")
		stuck := f.piece(run, "goal", "designing")
		f.set(&Piece{}, stuck, Fields{"state": "stuck", "left_state": "designing"})
		got, err := Since(f.tx, f.now.Add(-time.Hour))
		f.must(err)
		same(t, "today", got, Today{Landed: 1, SentBack: 1, Stuck: 1, UserActed: &f.now})
		got, err = Since(f.tx, f.now.Add(time.Hour))
		f.must(err)
		eq(t, "later", got.Landed+got.SentBack, 0)
	})
}

func TestFinishedAt(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, job, a := f.basics()
		f.set(&Attempt{}, a, Fields{"ended_at": f.now, "outcome": "failed", "reason": "bad"})
		f.set(&Job{}, job, Fields{"status": "failed"})
		again := f.attempt(f.job(piece, "build", 0, "done"), w, func(a *Attempt) { t, done := f.now.Add(time.Minute), "done"; a.EndedAt, a.Outcome = &t, &done })
		got, err := FinishedAt(f.tx, []string{"build"})
		f.must(err)
		same(t, "finished", got, []Finished{{Attempt: again, Piece: piece, Title: "a new spec", Outcome: "done", Ended: f.now.Add(time.Minute)},
			{Attempt: a, Piece: piece, Title: "a new spec", Outcome: "failed", Reason: "bad", Ended: f.now, Redone: true}})
	})
}

func TestStatsAt(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, w, job, a := f.basics()
		f.set(&Job{}, job, Fields{"status": "failed"})
		f.set(&Attempt{}, a, Fields{"ended_at": f.now.Add(10 * time.Second), "outcome": "failed"})
		took := func(d time.Duration, model string) func(*Attempt) {
			return func(a *Attempt) {
				end, done := f.now.Add(d), "done"
				a.EndedAt, a.Outcome, a.Model = &end, &done, model
			}
		}
		f.attempt(f.job(piece, "build", 0, "done"), w, took(20*time.Second, "big"))
		other := f.piece(run, "goal", "building")
		f.attempt(f.job(other, "build", 0, "done"), w, took(40*time.Second, "small"))
		_ = project
		got, err := StatsAt(f.tx, []string{"build"})
		f.must(err)
		same(t, "stats", got, DeskStats{Pieces: 2, OneGo: 1, Usual: 30, Models: []string{"big", "m", "small"}})
	})
}

func TestLogOf(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, job, a := f.basics()
		f.set(&Job{}, job, Fields{"status": "failed"})
		f.set(&Attempt{}, a, Fields{"ended_at": f.now, "outcome": "failed", "reason": "bad"})
		again := f.attempt(f.job(piece, "build", 0, "leased"), w)
		got, err := LogOf(f.tx, again)
		f.must(err)
		same(t, "log", got, &AgentLog{Attempt: again, Piece: piece, Project: "p", Title: "a new spec", Duty: "build", Model: "m", Started: f.now, Try: 2})
		first, err := LogOf(f.tx, a)
		f.must(err)
		if first.Try != 1 || first.Outcome != "failed" || first.Ended == nil {
			t.Fatalf("%+v", first)
		}
	})
}

func TestLastReason(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		f.transition(piece, "solution_failed", "testing", "building", "impl", "first")
		f.transition(piece, "solution_failed", "testing", "building", "impl", "second")
		f.transition(piece, "tests_bad", "testing", "building", "qa", "other")
		got, err := LastReason(f.tx, piece, "impl", f.now)
		f.must(err)
		eq(t, "reason", got, "second")
		got, err = LastReason(f.tx, piece, "impl", f.now.Add(-time.Second))
		f.must(err)
		eq(t, "before any", got, "")
	})
}

func TestLastSteps(t *testing.T) {
	with(t, func(f *fx) {
		_, _, _, _, _, a := f.basics()
		for i := range 5 {
			f.add(&Step{AttemptID: a, At: f.now, Kind: "did", Text: string(rune('a' + i))})
		}
		got, err := LastSteps(f.tx, a, 3)
		f.must(err)
		var texts []string
		for _, s := range got {
			texts = append(texts, s.Text)
		}
		eq(t, "steps", strings.Join(texts, ""), "cde")
	})
}

func TestProofTests(t *testing.T) {
	with(t, func(f *fx) {
		piece, _, result := f.evidence()
		p, _ := Get[Piece](f.tx, piece)
		f.test(piece, *p.TestsAttempt, "hidden", 1, func(t *Test) { t.Fair = no() }) // set aside
		unrun := f.test(piece, *p.AuditAttempt, "blind", 1, valid)
		failed := f.test(piece, *p.AuditAttempt, "targeted", 1, valid)
		f.passed(f.testRun(piece, "audit", result, "passed"), failed, false, "x")
		got, err := ProofTests(f.tx, piece)
		f.must(err)
		if len(got) != 3 || !*got[0].Passed || got[1].Passed != nil || *got[2].Passed || got[1].Kind != "blind" || string(got[0].Body) != `{"input":"x"}` {
			t.Fatalf("%+v", got)
		}
		_ = unrun
	})
}

func TestTreeOf(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		a, b := f.child(run, goal, 1, "building"), f.child(run, goal, 2, "designing")
		f.add(&PieceAfter{PieceID: b, AfterID: a})
		got, err := TreeOf(f.tx, goal)
		f.must(err)
		same(t, "tree", got, []TreeLine{{Piece: a, Parent: &goal, Depth: 1, Position: 1, Title: "a new spec", State: "building", After: []int64{}},
			{Piece: b, Parent: &goal, Depth: 1, Position: 2, Title: "a new spec", State: "designing", After: []int64{a}}})
	})
}

func TestTreeOfRun(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		f.piece(run, "plan", "handed_off")
		a := f.child(run, goal, 1, "designing")
		got, err := TreeOfRun(f.tx, run)
		f.must(err)
		if len(got) != 2 || got[0].Piece != goal || got[0].Parent != nil || got[1].Piece != a {
			t.Fatalf("%+v", got)
		}
	})
}
