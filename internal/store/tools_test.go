package store

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestPiecesBefore(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, w, _, _ := f.basics()
		a := f.child(run, goal, 1, "landing")
		b := f.child(run, goal, 2, "designing")
		c := f.child(run, goal, 3, "designing")
		plan := Plan{PieceID: a, AttemptID: f.attempt(f.job(a, "design", 0, "done"), w), Interface: "func A()", Approach: "x"}
		f.add(&plan)
		desc := Description{PieceID: a, ResultID: f.result(a, f.attempt(f.job(a, "build", 0, "done"), w), "{}"), AttemptID: f.attempt(f.job(a, "describe", 0, "done"), w), Summary: "s", Body: "b"}
		f.add(&desc)
		f.set(&Piece{}, a, Fields{"plan_id": plan.ID, "result_id": desc.ResultID, "description_id": desc.ID, "state": "accepted"})
		f.spec(a, "first", false)
		f.add(&PieceAfter{PieceID: c, AfterID: a})
		f.add(&PieceAfter{PieceID: c, AfterID: b})
		got, err := PiecesBefore(f.tx, c)
		f.must(err)
		same(t, "before", got, []PieceInfo{{Piece: a, Position: 1, Title: "first", State: "accepted", Interface: "func A()", Summary: "s", Description: "b"},
			{Piece: b, Position: 2, Title: "a new spec", State: "designing"}})
	})
}

func TestPiecesOf(t *testing.T) {
	with(t, func(f *fx) {
		_, run, goal, _, _, _ := f.basics()
		a := f.child(run, goal, 1, "building")
		f.child(run, goal, 2, "withdrawn")
		got, err := PiecesOf(f.tx, goal)
		f.must(err)
		if len(got) != 1 || got[0].Piece != a || got[0].Interface != "" {
			t.Fatalf("%+v", got)
		}
	})
}

func TestLastSplit(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, _ := f.basics()
		if s, err := LastSplit(f.tx, piece); s != nil || err != nil {
			t.Fatal(s, err)
		}
		split := func(reason string, approved bool) {
			p := Plan{PieceID: piece, AttemptID: f.attempt(f.job(piece, "design", 0, "done"), w), Split: json.RawMessage(`{"reason":"` + reason + `"}`)}
			f.add(&p)
			f.add(&Verdict{PieceID: piece, AttemptID: f.attempt(f.job(piece, "plan_review", 0, "done"), w), Duty: "plan_review", Passed: approved,
				PlanID: &p.ID, Evidence: []byte("[]"), Closes: []byte("[]")})
		}
		split("one", true)
		split("two", false)
		got, err := LastSplit(f.tx, piece)
		f.must(err)
		eq(t, "split", string(got), `{"reason":"one"}`)
	})
}

func TestReasons(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, _, _, _ := f.basics()
		f.transition(piece, "solution_failed", "testing", "building", "impl", "wrong")
		f.transition(piece, "audit_failed", "auditing", "building", "impl", "")
		f.transition(piece, "tests_bad", "testing", "building", "qa", "weak")
		f.transition(piece, "solution_failed", "testing", "building", "impl", "still wrong")
		got, err := Reasons(f.tx, piece, "impl")
		f.must(err)
		same(t, "reasons", got, []string{"wrong", "still wrong"})
	})
}

func TestSetupReasons(t *testing.T) {
	with(t, func(f *fx) {
		_, run, _, _, _, _ := f.basics()
		setup := f.piece(run, "setup", "preparing")
		f.transition(setup, "created", "", "preparing", "", "no recipe yet")
		f.transition(setup, "recipe_refused", "proving", "preparing", "preparer", "it fails")
		f.transition(setup, "untrusted", "preparing", "vetting", "", "new commits")
		got, err := SetupReasons(f.tx, setup, "preparer")
		f.must(err)
		same(t, "reasons", got, []string{"no recipe yet", "it fails"})
	})
}

func TestExamples(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, _ := f.basics()
		// While QA is still at work, its examples so far are shown.
		qa := f.attempt(f.job(piece, "tests", 0, "leased"), w)
		ex := f.test(piece, qa, "example", 1)
		f.test(piece, qa, "hidden", 1)
		f.test(piece, qa, "example", 1, func(t *Test) { t.Fair = no() })
		got, err := Examples(f.tx, piece)
		f.must(err)
		if len(got) != 1 || got[0].ID != ex {
			t.Fatalf("%+v", got)
		}
		// Once QA is done, its tests are those of the piece.
		f.set(&Attempt{}, qa, Fields{"ended_at": f.now, "outcome": "done"})
		f.set(&Piece{}, piece, Fields{"tests_attempt": qa})
		got, err = Examples(f.tx, piece)
		f.must(err)
		eq(t, "examples", len(got), 1)
	})
}

func TestOwnTests(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, builder := f.basics()
		r := f.result(piece, builder, "{}")
		audit := f.attempt(f.job(piece, "audit", 0, "leased"), w)
		good := f.test(piece, audit, "blind", 1, valid)
		bad := f.test(piece, audit, "blind", 1, func(t *Test) { t.Valid = no() })
		f.test(piece, audit, "targeted", 1) // not tried yet
		first := f.testRun(piece, "audit", r, "passed")
		f.passed(first, good, false, "wrong")
		second := f.testRun(piece, "audit", r, "passed")
		f.passed(second, good, true, "")
		got, err := OwnTests(f.tx, audit, &r)
		f.must(err)
		same(t, "own tests", got, []OwnTest{{ID: good, Usable: true, Passed: true}, {ID: bad}})
	})
}

func TestRecipe(t *testing.T) {
	with(t, func(f *fx) {
		project, run, _, w, _, _ := f.basics()
		if r, err := Recipe(f.tx, project); r != nil || err != nil {
			t.Fatal(r, err)
		}
		setup := f.piece(run, "setup", "proving")
		r := f.result(setup, f.attempt(f.job(setup, "setup", 0, "done"), w), `{"check":"make"}`)
		f.must(KeepRecipe(f.tx, project, r, "c1"))
		got, err := Recipe(f.tx, project)
		f.must(err)
		eq(t, "recipe", string(got), `{"check":"make"}`)
	})
}

func TestProves(t *testing.T) {
	with(t, func(f *fx) {
		piece, _, result := f.evidence()
		p, _ := Get[Piece](f.tx, piece)
		qa, _ := Find[Test](f.tx, Where{"attempt_id": *p.TestsAttempt})
		audit := *p.AuditAttempt
		mine := f.test(piece, audit, "blind", 1, valid) // not checked against the spec yet, but the audit's own
		landing, _ := First[TestRun](f.tx, Where{"piece_id": piece, "purpose": "landing"})
		f.passed(landing.ID, mine, true, "")
		failing := f.test(piece, audit, "blind", 1, valid)
		f.passed(landing.ID, failing, false, "wrong")
		for _, c := range []struct {
			test        int64
			requirement int
			want        bool
		}{{qa[0].ID, 1, true}, {qa[0].ID, 2, false}, {mine, 1, true}, {failing, 1, false}} {
			got, err := Proves(f.tx, piece, &result, c.test, c.requirement, audit)
			f.must(err)
			eq(t, "proves", got, c.want)
		}
	})
}

func TestAnyActive(t *testing.T) {
	with(t, func(f *fx) {
		piece, _, _ := f.evidence()
		p, _ := Get[Piece](f.tx, piece)
		qa, _ := Find[Test](f.tx, Where{"attempt_id": *p.TestsAttempt})
		other := f.test(piece, *p.AuditAttempt, "blind", 1)
		for _, c := range []struct {
			tests []int64
			want  bool
		}{{[]int64{qa[0].ID}, true}, {[]int64{other}, false}, {[]int64{other, qa[0].ID}, true}, {nil, false}} {
			got, err := AnyActive(f.tx, piece, c.tests)
			f.must(err)
			eq(t, "any", got, c.want)
		}
	})
}

func TestAuditFailures(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, builder := f.basics()
		r := f.result(piece, builder, "{}")
		audit := f.attempt(f.job(piece, "audit", 0, "done"), w)
		run := f.testRun(piece, "audit", r, "passed")
		f.passed(run, f.test(piece, audit, "blind", 2, fair, valid), false, "wrong answer")
		f.passed(run, f.test(piece, audit, "blind", 1, valid), false, "set aside")
		f.passed(run, f.test(piece, audit, "blind", 1, fair, valid), true, "")
		got, err := AuditFailures(f.tx, audit, &r)
		f.must(err)
		same(t, "failures", got, []string{"requirement 2: wrong answer (hidden test)"})
	})
}

func TestLastFailure(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, builder := f.basics()
		r := f.result(piece, builder, "{}")
		test := f.test(piece, f.attempt(f.job(piece, "tests", 0, "done"), w), "hidden", 3)
		f.passed(f.testRun(piece, "testing", r, "failed"), test, false, "crash")
		f.passed(f.testRun(piece, "testing", r, "failed", func(r *TestRun) { r.Purpose = "landing" }), test, false, "too slow")
		got, err := LastFailure(f.tx, test)
		f.must(err)
		eq(t, "failure", got, "requirement 3: too slow (hidden test, ruled fair)")
		if _, err := LastFailure(f.tx, 99); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestRule(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, _ := f.basics()
		qa := f.attempt(f.job(piece, "tests", 0, "done"), w)
		judge := f.attempt(f.job(piece, "ruling", 0, "leased"), w)
		right := f.test(piece, qa, "hidden", 1, fair, func(t *Test) { t.Questioned = true })
		wrong := f.test(piece, qa, "hidden", 1, fair, func(t *Test) { t.Questioned = true })
		f.must(Rule(f.tx, Ruling{AttemptID: judge, TestID: right, Fault: "impl", Quote: "q", Reason: "r"}))
		f.must(Rule(f.tx, Ruling{AttemptID: judge, TestID: wrong, Fault: "test", Quote: "q", Reason: "asks too much"}))
		a, _ := Get[Test](f.tx, right)
		b, _ := Get[Test](f.tx, wrong)
		if a.Questioned || !a.Ruled || !*a.Fair || a.Unfair != "" || b.Questioned || !b.Ruled || *b.Fair || b.Unfair != "asks too much" {
			t.Fatalf("%+v %+v", a, b)
		}
		if err := Rule(f.tx, Ruling{AttemptID: judge, TestID: right, Fault: "impl", Quote: "q", Reason: "r"}); err == nil {
			t.Fatal("a test was ruled on twice")
		}
	})
}

func TestCountFailures(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, _ := f.basics()
		qa := f.attempt(f.job(piece, "tests", 0, "done"), w)
		a := f.test(piece, qa, "hidden", 1)
		b := f.test(piece, qa, "hidden", 1, func(t *Test) { t.Ruled = true })
		q, err := CountFailures(f.tx, []int64{a, b})
		f.must(err)
		eq(t, "after one", q, false)
		q, err = CountFailures(f.tx, []int64{a, b})
		f.must(err)
		eq(t, "after two", q, true)
		got, _ := Get[Test](f.tx, a)
		ruled, _ := Get[Test](f.tx, b)
		if got.FailedTimes != 2 || !got.Questioned || ruled.FailedTimes != 0 {
			t.Fatalf("%+v %+v", got, ruled)
		}
		if q, err := CountFailures(f.tx, nil); q || err != nil {
			t.Fatal(q, err)
		}
	})
}

func TestTestsToCheck(t *testing.T) {
	with(t, func(f *fx) {
		_, _, piece, w, _, _ := f.basics()
		qa := f.attempt(f.job(piece, "tests", 0, "done"), w)
		todo := f.test(piece, qa, "hidden", 1)
		f.test(piece, qa, "hidden", 1, fair)
		f.test(piece, qa, "hidden", 1, func(t *Test) { t.Valid = no() })
		got, err := TestsToCheck(f.tx, &qa)
		f.must(err)
		if len(got) != 1 || got[0].ID != todo {
			t.Fatalf("%+v", got)
		}
	})
}
