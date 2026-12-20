package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSettingOf(t *testing.T) {
	with(t, func(f *fx) {
		project, run, piece, _, _, _ := f.basics()
		s, err := SettingOf(f.tx, piece)
		f.must(err)
		same(t, "toy", s, Setting{RunID: run, ProjectID: project, RunStatus: "active", Work: "toy"})
		// Code with a commit that nobody has checked is unchecked.
		c := f.project("c", code)
		f.set(&Project{}, c, Fields{"seen": "c2"})
		other := f.piece(f.run(c, "paused"), "goal", "designing")
		s, err = SettingOf(f.tx, other)
		f.must(err)
		if !s.Unchecked || s.Work != "code" || s.RunStatus != "paused" {
			t.Fatalf("%+v", s)
		}
	})
}

func TestWaits(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		a, b := f.child(run, goal, 1, "building"), f.child(run, goal, 2, "designing")
		f.add(&PieceAfter{PieceID: b, AfterID: a})
		blocked, split, err := Waits(f.tx, b)
		f.must(err)
		if !blocked || split {
			t.Fatal(blocked, split)
		}
		blocked, split, err = Waits(f.tx, goal)
		f.must(err)
		if blocked || !split {
			t.Fatal(blocked, split)
		}
		f.set(&Piece{}, a, Fields{"state": "accepted", "check_only": true})
		f.set(&Piece{}, b, Fields{"state": "withdrawn"})
		blocked, _, err = Waits(f.tx, b)
		f.must(err)
		_, split, err = Waits(f.tx, goal)
		f.must(err)
		if blocked || !split {
			t.Fatal("an accepted piece still blocks, or a piece of it is not counted", blocked, split)
		}
	})
}

func TestLatestSpec(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		if _, _, err := LatestSpec(f.tx, piece); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		f.spec(piece, "one", false)
		two := f.spec(piece, "two", false, true, false, true)
		id, judged, err := LatestSpec(f.tx, piece)
		f.must(err)
		eq(t, "spec", id, two)
		same(t, "judged", judged, []int{2, 4})
	})
}

func TestLiveJobs(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		f.job(piece, "tests", 0, "ready")
		f.job(piece, "audit", 0, "done")
		live, err := LiveJobs(f.tx, piece)
		f.must(err)
		eq(t, "live", len(live), 2)
		eq(t, "order", live[0].Duty+" "+live[1].Duty, "build tests")
	})
}

func TestHasWork(t *testing.T) {
	with(t, func(f *fx) {
		empty := f.project("empty")
		f.piece(f.run(empty, "planning"), "plan", "talking")
		withdrawn := f.project("withdrawn")
		f.piece(f.run(withdrawn, "cancelled"), "goal", "withdrawn")
		built := f.project("built")
		f.piece(f.run(built, "finished"), "goal", "designing")
		c := f.project("code", code)
		for p, want := range map[int64]bool{empty: false, withdrawn: false, built: true, c: true} {
			got, err := HasWork(f.tx, p)
			f.must(err)
			eq(t, "has work", got, want)
		}
	})
}

func TestEndJob(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, job, attempt := f.basics()
		f.must(EndJob(f.tx, piece, "build", 0, "failed", "failed", "bad", f.now))
		j, err := Get[Job](f.tx, job)
		f.must(err)
		a, err := Get[Attempt](f.tx, attempt)
		f.must(err)
		if j.Status != "failed" || a.EndedAt == nil || *a.Outcome != "failed" || a.Reason != "bad" {
			t.Fatalf("%+v %+v", j, a)
		}
		// A job that has ended is left alone.
		f.must(EndJob(f.tx, piece, "build", 0, "done", "done", "", f.now))
		j, _ = Get[Job](f.tx, job)
		eq(t, "status", j.Status, "failed")
	})
}

func TestRequeue(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, worker, job, attempt := f.basics()
		f.set(&Attempt{}, attempt, Fields{"ended_at": f.now, "outcome": "lost"})
		f.attempt(job, worker)
		var lost int
		f.must(Requeue(f.tx, piece, "build", 0, "outage", "down", "m", f.now, func(n int) time.Time { lost = n; return f.now.Add(time.Minute) }))
		j, err := Get[Job](f.tx, job)
		f.must(err)
		if j.Status != "ready" || !j.ReadyAt.Equal(f.now.Add(time.Minute)) || j.Avoid != "m" || lost != 2 {
			t.Fatalf("%+v, %d lost", j, lost)
		}
		live, err := LiveAttempts(f.tx, worker)
		f.must(err)
		eq(t, "live attempts", len(live), 0)
		if err := Requeue(f.tx, piece, "audit", 0, "", "", "", f.now, nil); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestKeepRecipe(t *testing.T) {
	with(t, func(f *fx) {
		project, run, _, worker, _, _ := f.basics()
		setup := f.piece(run, "setup", "proving")
		a := f.attempt(f.job(setup, "setup", 0, "leased"), worker)
		r := f.result(setup, a, "{}")
		f.must(KeepRecipe(f.tx, project, r, "c1"))
		f.must(KeepRecipe(f.tx, project, r, "c2"))
		p, err := Get[Project](f.tx, project)
		f.must(err)
		if *p.RecipeID != r || p.RecipeBase != "c2" || p.RecipeVersion != 2 {
			t.Fatalf("%+v", p)
		}
	})
}

func TestAllPiecesDone(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		a := f.child(run, goal, 1, "building")
		f.child(run, goal, 2, "withdrawn")
		done, err := AllPiecesDone(f.tx, goal)
		f.must(err)
		eq(t, "with one building", done, false)
		f.set(&Piece{}, a, Fields{"state": "accepted", "check_only": true})
		done, err = AllPiecesDone(f.tx, goal)
		f.must(err)
		eq(t, "with all done", done, true)
	})
}

// evidence builds a goal with everything that accepting it needs: a requirement
// that is tested and one that is judged.
func (f *fx) evidence() (piece, run, result int64) {
	project := f.project("p")
	run = f.run(project, "active")
	piece = f.piece(run, "goal", "landing")
	w := f.worker("w")
	f.spec(piece, "t", false, true)
	at := func(duty string, slot int) int64 {
		return f.attempt(f.job(piece, duty, slot, "done"), w, f.ended("done"))
	}
	planner := at("design", 0)
	plan := Plan{PieceID: piece, AttemptID: planner, Interface: "i", Approach: "a", Constraints: ""}
	f.add(&plan)
	verdict := func(duty string, slot int, mod func(*Verdict)) {
		v := Verdict{PieceID: piece, AttemptID: at(duty, slot), Duty: duty, Slot: slot, Passed: true, Evidence: []byte("[]"), Closes: []byte("[]"), Independence: 2}
		mod(&v)
		f.add(&v)
	}
	verdict("plan_review", 0, func(v *Verdict) { v.PlanID = &plan.ID })
	qa := at("tests", 0)
	test := f.test(piece, qa, "hidden", 1, fair)
	builder := at("build", 0)
	result = f.result(piece, builder, "{}")
	wrong := at("wrong_answers", 0)
	f.testRun(piece, "testing", result, "passed", func(r *TestRun) { r.TestsAttempt = &qa })
	landing := f.testRun(piece, "landing", result, "passed")
	f.passed(landing, test, true, "")
	audit := at("audit", 0)
	verdict("audit", 0, func(v *Verdict) { v.ResultID = &result; v.AttemptID = audit })
	verdict("judge", 4, func(v *Verdict) { v.ResultID = &result }) // requirement 2's two judges
	verdict("judge", 5, func(v *Verdict) { v.ResultID = &result })
	writer := at("describe", 0)
	d := Description{PieceID: piece, ResultID: result, AttemptID: writer, Summary: "s", Body: "b"}
	f.add(&d)
	verdict("check_description", 0, func(v *Verdict) { v.DescriptionID = &d.ID })
	f.set(&Piece{}, piece, Fields{"plan_id": plan.ID, "tests_attempt": qa, "wrong_attempt": wrong, "result_id": result, "audit_attempt": audit, "description_id": d.ID})
	return
}

func TestActiveTests(t *testing.T) {
	with(t, func(f *fx) {
		piece, _, _ := f.evidence()
		w := f.worker("other")
		old := f.attempt(f.job(piece, "tests", 0, "failed"), w, f.ended("failed"))
		f.test(piece, old, "hidden", 1, fair) // QA's earlier tests do not count
		audit := f.attempt(f.job(piece, "audit", 0, "failed"), w, f.ended("failed"))
		steady := f.test(piece, audit, "blind", 1, fair, valid)
		f.test(piece, audit, "blind", 1, fair, func(t *Test) { t.Valid = no() }) // not steady
		f.test(piece, audit, "blind", 1, valid)                                  // not checked against the spec
		tests, err := ActiveTests(f.tx, piece)
		f.must(err)
		eq(t, "tests", len(tests), 2)
		eq(t, "the auditor's", tests[1].ID, steady)
	})
}

func TestAcceptProblems(t *testing.T) {
	with(t, func(f *fx) {
		piece, run, _ := f.evidence()
		problems, err := AcceptProblems(f.tx, piece)
		f.must(err)
		if len(problems) > 0 {
			t.Fatal(problems)
		}
		f.must(Set[Run](f.tx, run, Fields{"status": "cancelled"}))
		f.must(Add(f.tx, &Objection{PieceID: piece, RaisedBy: 1, Body: "x"}))
		problems, err = AcceptProblems(f.tx, piece)
		f.must(err)
		eq(t, "problems", strings.Join(problems, "; "), "an objection is open; the run was cancelled")
		// A setup piece is checked for its recipe instead.
		setup := f.piece(run, "setup", "proving")
		problems, err = AcceptProblems(f.tx, setup)
		f.must(err)
		eq(t, "setup", strings.Join(problems, "; "), "there is no current recipe; the server has not proved the recipe; the run was cancelled")
	})
}

func TestTestsByRequirement(t *testing.T) {
	with(t, func(f *fx) {
		piece, _, _ := f.evidence()
		spec, _, err := LatestSpec(f.tx, piece)
		f.must(err)
		got, err := TestsByRequirement(f.tx, piece, spec)
		f.must(err)
		same(t, "requirements", got, []RequirementTests{{Number: 1, Text: "r1", QA: 1}, {Number: 2, Text: "r2", Judged: true}})
	})
}

func TestPassedChecks(t *testing.T) {
	with(t, func(f *fx) {
		piece, _, _ := f.evidence()
		p, err := Get[Piece](f.tx, piece)
		f.must(err)
		got, err := PassedChecks(f.tx, piece, p.PlanID, p.ResultID, p.DescriptionID)
		f.must(err)
		var duties []string
		for _, v := range got {
			duties = append(duties, v.Duty)
		}
		eq(t, "duties", strings.Join(duties, " "), "plan_review audit judge judge check_description")
		if slices.ContainsFunc(got, func(v Verdict) bool { return !v.Passed }) {
			t.Fatal("a failed check")
		}
	})
}
