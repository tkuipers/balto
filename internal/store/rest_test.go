package store

import (
	"errors"
	"testing"
	"time"
)

func TestSplits(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		f.transition(piece, "plan_approved", "designing", "waiting", "", "")
		f.transition(piece, "spec_changed", "waiting", "designing", "", "")
		f.transition(piece, "plan_approved", "designing", "waiting", "", "")
		f.transition(piece, "child_stuck", "waiting", "waiting", "", "")
		n, err := Splits(f.tx, piece)
		f.must(err)
		eq(t, "since the spec changed", n, 1)
	})
}

func TestLastPosition(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		n, err := LastPosition(f.tx, goal)
		f.must(err)
		eq(t, "none", n, 0)
		f.child(run, goal, 1, "designing")
		f.child(run, goal, 4, "withdrawn")
		n, err = LastPosition(f.tx, goal)
		f.must(err)
		eq(t, "last", n, 4)
	})
}

func TestAddAfter(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		a, b := f.child(run, goal, 1, "designing"), f.child(run, goal, 2, "designing")
		f.must(AddAfter(f.tx, b, a))
		f.must(AddAfter(f.tx, b, a))
		n, err := Count[PieceAfter](f.tx, Where{"piece_id": b})
		f.must(err)
		eq(t, "once", n, 1)
		if err := AddAfter(f.tx, a, b); err == nil {
			t.Fatal("a piece waits for a later one")
		}
	})
}

func TestBelow(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		a := f.child(run, goal, 1, "waiting")
		f.child(run, goal, 2, "withdrawn")
		deep := f.piece(run, "piece", "designing", func(p *Piece) { at := 1; p.ParentID, p.Position, p.Depth = &a, &at, 2 })
		got, err := Below(f.tx, goal)
		f.must(err)
		same(t, "below", got, []int64{a, deep})
	})
}

func TestSplitProblems(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		got, err := SplitProblems(f.tx)
		f.must(err)
		eq(t, "a building goal with its job", len(got), 0)
		f.set(&Piece{}, goal, Fields{"state": "waiting"})
		got, err = SplitProblems(f.tx)
		f.must(err)
		same(t, "waiting for nothing", got, []string{"piece 1 waits, but none of its pieces is open"})
		a := f.child(run, goal, 1, "designing")
		f.child(run, goal, 2, "designing")
		f.set(&Piece{}, goal, Fields{"state": "building"})
		f.add(&PieceAfter{PieceID: 3, AfterID: a})
		f.job(3, "design", 0, "ready")
		f.must(Set[Run](f.tx, run, Fields{"status": "finished"}))
		got, err = SplitProblems(f.tx)
		f.must(err)
		same(t, "problems", got, []string{"piece 1 is building while its piece 2 is designing", "piece 1 is building while its piece 3 is designing",
			"piece 3 has a job while it waits for piece 2", "piece 2 is designing with no job and nothing to wait for", "run 1 finished before its goal"})
	})
}

func TestPutResult(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, a := f.basics()
		r := f.testRun(piece, "landing", f.result(piece, a, "{}"), "running")
		test := f.test(piece, f.attempt(f.job(piece, "tests", 0, "done"), w), "hidden", 1)
		f.must(PutResult(f.tx, TestResult{RunID: r, TestID: test, Passed: true}, false))
		f.must(PutResult(f.tx, TestResult{RunID: r, TestID: test, Failure: "late"}, false))
		got, _ := First[TestResult](f.tx, Where{"run_id": r})
		eq(t, "the first stays", got.Passed, true)
		f.must(PutResult(f.tx, TestResult{RunID: r, TestID: test, Failure: "again", Got: "x"}, true))
		got, _ = First[TestResult](f.tx, Where{"run_id": r})
		if got.Passed || got.Failure != "again" || got.Got != "x" {
			t.Fatalf("%+v", got)
		}
	})
}

func TestWaiting(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, a := f.basics()
		r := f.result(piece, a, "{}")
		run := f.testRun(piece, "testing", r, "running", func(r *TestRun) { u := f.now.Add(time.Minute); r.LeaseUntil = &u })
		got, err := Waiting(f.tx, f.now)
		f.must(err)
		eq(t, "leased", got, false)
		got, err = Waiting(f.tx, f.now.Add(time.Minute))
		f.must(err)
		eq(t, "lease over", got, true)
		f.set(&TestRun{}, run, Fields{"status": "passed"})
		f.testRun(piece, "audit", r, "queued")
		got, err = Waiting(f.tx, f.now)
		f.must(err)
		eq(t, "queued", got, true)
	})
}

func TestClaimRun(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, w, _, a := f.basics()
		r := f.result(piece, a, "{}")
		if _, err := ClaimRun(f.tx, f.now, f.now.Add(time.Hour)); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		first := f.testRun(piece, "landing", r, "queued")
		other := f.piece(run, "goal", "landing")
		second := f.testRun(other, "landing", f.result(other, f.attempt(f.job(other, "build", 0, "done"), w), "{}"), "queued")
		got, err := ClaimRun(f.tx, f.now, f.now.Add(time.Hour))
		f.must(err)
		if got.ID != first || got.Status != "running" || got.Lease != 1 || !got.LeaseUntil.Equal(f.now.Add(time.Hour)) {
			t.Fatalf("%+v", got)
		}
		// A project lands one piece at a time.
		if _, err := ClaimRun(f.tx, f.now, f.now.Add(time.Hour)); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		// One whose lease ran out is taken again.
		got, err = ClaimRun(f.tx, f.now.Add(time.Hour), f.now.Add(2*time.Hour))
		f.must(err)
		eq(t, "taken again", got.Lease, 2)
		f.set(&TestRun{}, first, Fields{"status": "passed"})
		// Nothing but a recipe's proof while the recipe is being worked out.
		setup := f.piece(run, "setup", "proving")
		proof := f.testRun(setup, "proving", f.result(setup, f.attempt(f.job(setup, "setup", 0, "done"), w), "{}"), "queued")
		got, err = ClaimRun(f.tx, f.now, f.now.Add(time.Hour))
		f.must(err)
		eq(t, "the proof first", got.ID, proof)
		f.set(&Piece{}, setup, Fields{"state": "withdrawn"})
		got, err = ClaimRun(f.tx, f.now, f.now.Add(time.Hour))
		f.must(err)
		eq(t, "then the next landing", got.ID, second)
		_ = project
	})
}

func TestGroundOf(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, w, _, a := f.basics()
		f.set(&Piece{}, piece, Fields{"base": "c1", "stub": "patch"})
		r := f.result(piece, a, `{"table":{}}`)
		g, err := GroundOf(f.tx, r)
		f.must(err)
		same(t, "ground", g, RunGround{Solution: []byte(`{"table":{}}`), Kind: "toy", Project: project, Base: "c1", Stub: "patch"})
		setup := f.piece(run, "setup", "accepted", func(p *Piece) { p.CheckOnly = true })
		recipe := f.result(setup, f.attempt(f.job(setup, "setup", 0, "done"), w), `{"r":1}`)
		f.must(KeepRecipe(f.tx, project, recipe, "c0"))
		f.child(run, piece, 1, "designing")
		g, err = GroundOf(f.tx, r)
		f.must(err)
		if string(g.Recipe) != `{"r":1}` || g.RecipeBase != "c0" || !g.Finishing {
			t.Fatalf("%+v", g)
		}
	})
}

func TestWrongAnswers(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, _ := f.basics()
		old := f.attempt(f.job(piece, "wrong_answers", 0, "done"), w)
		now := f.attempt(f.job(piece, "wrong_answers", 1, "done"), w)
		f.add(&WrongAnswer{PieceID: piece, AttemptID: old, Requirement: 1, Solution: []byte("1")})
		f.add(&WrongAnswer{PieceID: piece, AttemptID: now, Requirement: 2, Solution: []byte("2")})
		f.set(&Piece{}, piece, Fields{"wrong_attempt": now})
		got, err := WrongAnswers(f.tx, piece)
		f.must(err)
		if len(got) != 1 || got[0].Requirement != 2 || string(got[0].Solution) != "2" {
			t.Fatalf("%+v", got)
		}
	})
}

func TestTested(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		f.spec(piece, "old", false, false, false)
		f.spec(piece, "new", false, true, false)
		got, err := Tested(f.tx, piece)
		f.must(err)
		same(t, "tested", got, []int{1, 3})
	})
}

func TestFinishRun(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, a := f.basics()
		run := f.testRun(piece, "testing", f.result(piece, a, "{}"), "running", func(r *TestRun) { r.Lease = 2 })
		ok, err := FinishRun(f.tx, run, 1, "passed", f.now)
		f.must(err)
		eq(t, "an old lease", ok, false)
		ok, err = FinishRun(f.tx, run, 2, "failed", f.now)
		f.must(err)
		got, _ := Get[TestRun](f.tx, run)
		if !ok || got.Status != "failed" || got.EndedAt == nil {
			t.Fatalf("%+v", got)
		}
		ok, err = FinishRun(f.tx, run, 2, "passed", f.now)
		f.must(err)
		eq(t, "twice", ok, false)
	})
}

func TestLandedOn(t *testing.T) {
	with(t, func(f *fx) {
		project, _, piece, _, _, a := f.basics()
		r := f.result(piece, a, "{}")
		f.add(&Landing{PieceID: piece, ResultID: r, Commit: "c2", Base: "c1", Status: "moved", At: f.now})
		f.add(&Landing{PieceID: piece, ResultID: r, Commit: "c3", Base: "", Status: "moved", At: f.now})
		base, err := LandedOn(f.tx, project, "c2")
		f.must(err)
		eq(t, "base", base, "c1")
		for _, c := range []string{"c3", "c4"} {
			if _, err := LandedOn(f.tx, project, c); !errors.Is(err, ErrNotFound) {
				t.Fatal(c, err)
			}
		}
	})
}

func TestOpenSetup(t *testing.T) {
	with(t, func(f *fx) {
		project, run, _, _, _, _ := f.basics()
		if _, err := OpenSetup(f.tx, project); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		f.piece(f.run(project, "cancelled"), "setup", "preparing")
		setup := f.piece(run, "setup", "vetting")
		f.piece(run, "setup", "preparing")
		got, err := OpenSetup(f.tx, project)
		f.must(err)
		eq(t, "setup", got, setup)
	})
}

func TestRunForSetup(t *testing.T) {
	with(t, func(f *fx) {
		project, run, _, _, _, _ := f.basics()
		f.run(project, "paused")
		f.run(project, "finished")
		got, err := RunForSetup(f.tx, project)
		f.must(err)
		eq(t, "not the paused one", got, run)
		if _, err := RunForSetup(f.tx, f.project("other")); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestFlag(t *testing.T) {
	with(t, func(f *fx) {
		project, run, _, w, _, _ := f.basics()
		if _, err := Flag(f.tx, project); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		setup := f.piece(run, "setup", "flagged")
		a := f.attempt(f.job(setup, "vet", 0, "done"), w)
		for _, c := range []string{"c1", "c2"} {
			f.add(&Concern{ProjectID: project, PieceID: setup, AttemptID: a, Commit: c, Path: "x", Problem: "y", CreatedAt: f.now})
		}
		got, err := Flag(f.tx, project)
		f.must(err)
		if got.PieceID != setup || got.Commit != "c2" {
			t.Fatalf("%+v", got)
		}
	})
}
