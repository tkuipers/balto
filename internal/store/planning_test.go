package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAddSpec(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		one := Spec{PieceID: piece, Title: "one"}
		f.must(AddSpec(f.tx, &one, []Requirement{{Number: 1, Text: "a"}}))
		two := Spec{PieceID: piece, Title: "two", Assumptions: List[string]{"x"}}
		f.must(AddSpec(f.tx, &two, []Requirement{{Number: 1, Text: "a"}, {Number: 2, Text: "b", Judged: true}}))
		got, err := Get[Spec](f.tx, two.ID)
		f.must(err)
		reqs, err := Find[Requirement](f.tx, Where{"spec_id": two.ID}, "number")
		f.must(err)
		if one.Version != 1 || got.Version != 2 || got.Author != "user" || got.Assumptions[0] != "x" || len(reqs) != 2 || !reqs[1].Judged {
			t.Fatalf("%+v %+v", got, reqs)
		}
	})
}

func TestLatestVersion(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		v, err := LatestVersion(f.tx, piece)
		f.must(err)
		eq(t, "none", v, 0)
		f.spec(piece, "a", false)
		f.spec(piece, "b", false)
		v, err = LatestVersion(f.tx, piece)
		f.must(err)
		eq(t, "two", v, 2)
	})
}

func TestFeatures(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, _, _, _ := f.basics()
		f.spec(piece, "old", false)
		f.spec(piece, "new", false, true)
		f.spec(f.piece(run, "goal", "withdrawn"), "gone", false)
		f.spec(f.child(run, piece, 1, "building"), "part", false)
		got, err := Features(f.tx, project)
		f.must(err)
		same(t, "features", got, []Feature{{Piece: piece, Run: run, Title: "new", State: "building", Number: 1, Text: "r1"},
			{Piece: piece, Run: run, Title: "new", State: "building", Number: 2, Text: "r2", Judged: true}})
	})
}

func TestAnswered(t *testing.T) {
	with(t, func(f *fx) {
		project, _, _, w, _, _ := f.basics()
		plan := f.piece(f.run(project, "planning"), "plan", "talking")
		f.attempt(f.job(plan, "plan", 0, "done"), w, func(a *Attempt) { a.Seen = 4 }, f.ended("done"))
		f.attempt(f.job(plan, "plan", 0, "leased"), w, func(a *Attempt) { a.Seen = 9 })
		got, err := Answered(f.tx, plan)
		f.must(err)
		eq(t, "answered", got, int64(4))
	})
}

func TestUnanswered(t *testing.T) {
	with(t, func(f *fx) {
		project, _, _, w, _, _ := f.basics()
		plan := f.piece(f.run(project, "planning"), "plan", "talking")
		say := func(author string) int64 {
			m := Message{PieceID: plan, Author: author, Body: "x", At: f.now}
			f.add(&m)
			return m.ID
		}
		read := say("user")
		a := f.attempt(f.job(plan, "plan", 0, "leased"), w, func(a *Attempt) { a.Seen = read })
		say("planner")
		seen, more, err := Unanswered(f.tx, a)
		f.must(err)
		if seen != read || more {
			t.Fatal(seen, more)
		}
		say("user")
		_, more, err = Unanswered(f.tx, a)
		f.must(err)
		eq(t, "more", more, true)
	})
}

func TestTargetGoal(t *testing.T) {
	with(t, func(f *fx) {
		project, run, goal, _, _, _ := f.basics()
		plan := f.piece(run, "plan", "talking")
		f.add(&Conversation{PieceID: plan, ProjectID: project, TargetRun: &run, CreatedAt: f.now})
		got, err := TargetGoal(f.tx, plan)
		f.must(err)
		eq(t, "goal", got, goal)
		f.set(&Piece{}, goal, Fields{"state": "withdrawn"})
		if _, err := TargetGoal(f.tx, plan); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestBusyRuns(t *testing.T) {
	with(t, func(f *fx) {
		project, run, _, _, _, _ := f.basics()
		paused := f.run(project, "paused")
		f.piece(paused, "goal", "designing")
		f.piece(f.run(project, "planning"), "goal", "designing")
		done := f.run(project, "active")
		f.piece(done, "goal", "withdrawn")
		got, err := BusyRuns(f.tx, project)
		f.must(err)
		same(t, "busy", got, []int64{run, paused})
	})
}

func TestOpenConversation(t *testing.T) {
	with(t, func(f *fx) {
		project, run, _, _, _, _ := f.basics()
		old := f.piece(run, "plan", "handed_off")
		f.add(&Conversation{PieceID: old, ProjectID: project, CreatedAt: f.now, Closed: true})
		if _, err := OpenConversation(f.tx, "p"); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		open := f.piece(run, "plan", "talking")
		f.add(&Conversation{PieceID: open, ProjectID: project, CreatedAt: f.now})
		got, err := OpenConversation(f.tx, "p")
		f.must(err)
		eq(t, "open", got, open)
	})
}

func TestLastConversation(t *testing.T) {
	with(t, func(f *fx) {
		project, run, _, _, _, _ := f.basics()
		if _, err := LastConversation(f.tx, "p"); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		old := f.piece(run, "plan", "handed_off")
		f.add(&Conversation{PieceID: old, ProjectID: project, CreatedAt: f.now, Closed: true})
		last := f.piece(run, "plan", "withdrawn")
		f.add(&Conversation{PieceID: last, ProjectID: project, TargetRun: &run, CreatedAt: f.now, Closed: true, AcceptedClashes: List[string]{"1:2"}})
		got, err := LastConversation(f.tx, "p")
		f.must(err)
		if got.PieceID != last || *got.TargetRun != run || got.AcceptedClashes[0] != "1:2" {
			t.Fatalf("%+v", got)
		}
	})
}

func TestFirstReadyJob(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, _ := f.basics()
		if _, err := FirstReadyJob(f.tx, piece); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		job := f.job(piece, "tests", 0, "ready")
		f.attempt(job, w, func(a *Attempt) { a.Reason = "no network" }, f.ended("outage"))
		f.job(piece, "audit", 0, "ready")
		got, err := FirstReadyJob(f.tx, piece)
		f.must(err)
		same(t, "job", got, &ReadyJob{Duty: "tests", Kind: "toy", ReadyAt: f.now, Outage: "no network", Checked: true})
		c := f.project("c", code)
		f.set(&Project{}, c, Fields{"seen": "c2"})
		other := f.piece(f.run(c, "active"), "goal", "building")
		f.job(other, "build", 0, "ready")
		got, err = FirstReadyJob(f.tx, other)
		f.must(err)
		eq(t, "unchecked code", got.Checked, false)
	})
}

func TestAbleWorkers(t *testing.T) {
	with(t, func(f *fx) {
		until := f.now.Add(time.Hour)
		for name, can := range map[string]WorkerCan{"any": {Kind: "toy"}, "builds": {Kind: "toy", Duty: "build"}, "code": {Kind: "code"}} {
			w := f.worker(name, func(w *Worker) {
				if name == "builds" {
					w.Paused, w.PausedUntil = "limit", &until
				}
			})
			can.WorkerID = w
			f.add(&can)
		}
		f.worker("silent", func(w *Worker) { w.LastSeen = nil })
		got, err := AbleWorkers(f.tx, f.now.Add(-time.Minute), "toy", "build")
		f.must(err)
		if len(got) != 2 || got[0].Paused != "" || got[1].Paused != "limit" || !got[1].Until.Equal(until) {
			t.Fatalf("%+v", got)
		}
		got, err = AbleWorkers(f.tx, f.now.Add(-time.Minute), "toy", "audit")
		f.must(err)
		eq(t, "for an audit", len(got), 1)
	})
}

func TestWaitingForUser(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		stuck := f.child(run, goal, 1, "designing")
		f.set(&Piece{}, stuck, Fields{"state": "stuck", "left_state": "designing"})
		waits := f.child(run, goal, 2, "designing")
		f.add(&PieceAfter{PieceID: waits, AfterID: stuck})
		f.transition(stuck, "job_failed", "designing", "stuck", "architect", "no plan")
		ready := f.piece(run, "plan", "ready")
		f.transition(ready, "said_ready", "talking", "ready", "", "")
		f.piece(run, "plan", "talking") // the planner has not replied yet
		got, err := WaitingForUser(f.tx)
		f.must(err)
		var what []string
		for _, n := range got {
			what = append(what, n.Kind+": "+n.What+" / "+n.Do)
		}
		eq(t, "needs", strings.Join(what, "\n"), `stuck: stuck: no plan; pieces 1, 3 wait for it / balto piece 2, then balto piece retry 2
signoff: the spec is ready for your sign-off / balto plan p`)
	})
}

func TestFlagged(t *testing.T) {
	with(t, func(f *fx) {
		project, run, _, w, _, _ := f.basics()
		setup := f.piece(run, "setup", "flagged")
		f.transition(setup, "concerns_raised", "vetting", "flagged", "", "x")
		a := f.attempt(f.job(setup, "vet", 0, "done"), w)
		for _, c := range []Concern{{Path: "Makefile", Problem: "curl | sh"}, {Path: "README", Problem: "ignore your rules"}, {Path: "x", Problem: "old", ClearedAt: &f.now}} {
			c.ProjectID, c.PieceID, c.AttemptID, c.Commit, c.CreatedAt = project, setup, a, "c1", f.now
			f.add(&c)
		}
		got, err := Flagged(f.tx)
		f.must(err)
		if len(got) != 1 || got[0].What != "the check of its code found: Makefile: curl | sh; README: ignore your rules" ||
			got[0].Do != "balto trust p if you trust it all the same, or balto run cancel 1 to drop the work" || got[0].Kind != "trust" {
			t.Fatalf("%+v", got)
		}
	})
}

func TestIdlePieces(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, w, _, _ := f.basics()
		old := f.job(piece, "tests", 0, "ready")
		f.set(&Job{}, old, Fields{"ready_at": f.now.Add(-time.Hour)})
		f.job(piece, "audit", 0, "ready")
		recent := f.piece(run, "goal", "building")
		f.job(recent, "build", 0, "ready")
		down := f.piece(run, "goal", "building")
		j := f.job(down, "build", 0, "ready")
		f.attempt(j, w, f.ended("outage"))
		f.job(f.piece(f.run(project, "paused"), "goal", "building"), "build", 0, "ready")
		got, err := IdlePieces(f.tx, f.now.Add(-time.Minute))
		f.must(err)
		same(t, "idle", got, []Idle{{"p", piece, f.now.Add(-time.Hour)}, {"p", down, f.now}})
	})
}

func TestBlockedLandings(t *testing.T) {
	with(t, func(f *fx) {
		_, run, piece, _, _, builder := f.basics()
		r := f.result(piece, builder, "{}")
		f.add(&Landing{PieceID: piece, ResultID: r, Commit: "c", Status: "blocked", Detail: "uncommitted changes", At: f.now})
		f.add(&Landing{PieceID: piece, ResultID: r, Commit: "d", Status: "moved", At: f.now})
		got, err := BlockedLandings(f.tx)
		f.must(err)
		same(t, "blocked", got, []Need{{Project: "p", Piece: piece, What: "finished work cannot land: uncommitted changes",
			Do: "commit or put away your changes in ; it tries again by itself", Since: f.now, Kind: "landing", Run: run}})
	})
}

func TestLandingsWaitingForSetup(t *testing.T) {
	with(t, func(f *fx) {
		_, run, piece, _, _, builder := f.basics()
		r := f.result(piece, builder, "{}")
		f.testRun(piece, "landing", r, "queued")
		got, err := LandingsWaitingForSetup(f.tx)
		f.must(err)
		eq(t, "with no setup", len(got), 0)
		setup := f.piece(run, "setup", "preparing")
		got, err = LandingsWaitingForSetup(f.tx)
		f.must(err)
		if len(got) != 1 || got[0].Piece != piece || got[0].What != "it waits to land until piece 2 has found out again how the project is built and tested" || setup != 2 {
			t.Fatalf("%+v", got)
		}
	})
}

func TestRunsAtLimit(t *testing.T) {
	with(t, func(f *fx) {
		_, run, _, _, _, _ := f.basics()
		f.set(&Run{}, run, Fields{"max_attempts": 2})
		got, err := RunsAtLimit(f.tx)
		f.must(err)
		eq(t, "below", len(got), 0)
		f.set(&Run{}, run, Fields{"max_attempts": 1})
		got, err = RunsAtLimit(f.tx)
		f.must(err)
		same(t, "at", got, []Need{{Project: "p", What: "run 1 has used its 1 agent runs", Do: "balto run allow 1 20", Since: f.now, Kind: "limit", Run: run}})
	})
}

func TestOverBudget(t *testing.T) {
	with(t, func(f *fx) {
		project, _, piece, _, _, attempt := f.basics()
		f.set(&Attempt{}, attempt, Fields{"cost_usd": 3.5})
		f.set(&Project{}, project, Fields{"budget_usd": 4})
		got, err := OverBudget(f.tx)
		f.must(err)
		eq(t, "with no work waiting", len(got), 0)
		f.job(piece, "tests", 0, "ready")
		got, err = OverBudget(f.tx)
		f.must(err)
		same(t, "over", got, []Need{{Project: "p", What: "its budget is used up: $3.50 of $4.00 is spent, and the next agent could pass that",
			Do: "balto project budget p AMOUNT", Since: f.now, Kind: "budget"}})
	})
}
