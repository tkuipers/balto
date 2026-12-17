package machine

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
)

func key(d Duty) JobKey { return JobKey{Duty: d} }

// at builds a consistent snapshot of a piece in a state, with one judged requirement (3).
func at(st State) Snapshot {
	s := Snapshot{State: st, Judged: []int{3}, Failed: map[Role]int{}}
	switch st {
	case Building:
		s.Have = Have{Plan: true, PlanOK: true}
	case Testing, Auditing:
		s.Have = Have{Plan: true, PlanOK: true, Tests: true, Wrong: true, Result: true}
	case Describing:
		s.Have = Have{Plan: true, PlanOK: true, Tests: true, Wrong: true, Result: true, AuditOK: true, JudgesOK: []int{6, 7}}
	case Landing, Accepted:
		s.Have = Have{Plan: true, PlanOK: true, Tests: true, Wrong: true, Result: true, AuditOK: true, JudgesOK: []int{6, 7}, Desc: true}
	case Stuck:
		s.Left = Building
		s.Have = Have{Plan: true, PlanOK: true}
	}
	s.Live = Want(s)
	return s
}

func reviewing() Snapshot {
	s := at(Designing)
	s.Have.Plan = true
	s.Live = Want(s)
	return s
}

func checking() Snapshot {
	s := at(Describing)
	s.Have.Desc = true
	s.Live = Want(s)
	return s
}

func TestTransitions(t *testing.T) {
	lacking := func(f func(*Have)) Snapshot {
		s := at(Testing)
		s.State = Building
		f(&s.Have)
		s.Live = Want(s)
		return s
	}
	cases := []struct {
		name   string
		from   Snapshot
		ev     Event
		to     State
		create []JobKey
		cancel int
		charge Role
	}{
		{"created", Snapshot{}, Event{Kind: Created}, Designing, []JobKey{key(Design)}, 0, ""},
		{"plan submitted", at(Designing), Event{Kind: PlanSubmitted}, Designing, []JobKey{key(PlanReview)}, 0, ""},
		{"plan approved", reviewing(), Event{Kind: PlanApproved}, Building, []JobKey{key(Tests), key(WrongAnswers), key(Build)}, 0, ""},
		{"plan rejected", reviewing(), Event{Kind: PlanRejected}, Designing, []JobKey{key(Design)}, 0, Architect},
		{"tests in, others not", at(Building), Event{Kind: TestsSubmitted}, Building, nil, 0, ""},
		{"last of building: tests", lacking(func(h *Have) { h.Tests = false }), Event{Kind: TestsSubmitted}, Testing, nil, 0, ""},
		{"last of building: wrong", lacking(func(h *Have) { h.Wrong = false }), Event{Kind: WrongSubmitted}, Testing, nil, 0, ""},
		{"last of building: result", lacking(func(h *Have) { h.Result = false }), Event{Kind: ResultSubmitted}, Testing, nil, 0, ""},
		{"bad tests", at(Testing), Event{Kind: TestsBad}, Building, []JobKey{key(Tests)}, 0, QA},
		{"bad solution", at(Testing), Event{Kind: SolutionFailed}, Building, []JobKey{key(Build)}, 0, Impl},
		{"tested", at(Testing), Event{Kind: TestingPassed}, Auditing, []JobKey{key(Audit), {Judge, 6}, {Judge, 7}}, 0, ""},
		{"audit passed, judges not in", at(Auditing), Event{Kind: AuditPassed}, Auditing, nil, 0, ""},
		{"audit failed", at(Auditing), Event{Kind: AuditFailed}, Building, []JobKey{key(Build)}, 2, Impl},
		{"judge failed", at(Auditing), Event{Kind: JudgeFailed, Job: JobKey{Judge, 6}}, Building, []JobKey{key(Build)}, 2, Impl},
		{"described", at(Describing), Event{Kind: DescSubmitted}, Describing, []JobKey{key(CheckDescription)}, 0, ""},
		{"mismatch", at(Describing), Event{Kind: MismatchReported}, Building, []JobKey{key(Build)}, 0, Impl},
		{"description approved", checking(), Event{Kind: DescApproved}, Landing, nil, 0, ""},
		{"description rejected", checking(), Event{Kind: DescRejected}, Describing, []JobKey{key(Describe)}, 0, Writer},
		{"landed", at(Landing), Event{Kind: LandingPassed}, Accepted, nil, 0, ""},
		{"landing failed", at(Landing), Event{Kind: LandingFailed}, Building, []JobKey{key(Build)}, 0, Impl},
		{"landing refused", at(Landing), Event{Kind: LandingRefused}, Stuck, nil, 0, ""},
		{"no submission", at(Building), Event{Kind: JobFailed, Job: key(Tests)}, Building, []JobKey{key(Tests)}, 0, QA},
		{"cancelled", at(Building), Event{Kind: RunCancelled}, Withdrawn, nil, 3, ""},
		{"cancelled while stuck", at(Stuck), Event{Kind: RunCancelled}, Withdrawn, nil, 0, ""},
		{"retried", at(Stuck), Event{Kind: Retried}, Building, []JobKey{key(Tests), key(WrongAnswers), key(Build)}, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, err := Next(c.from, c.ev)
			if err != nil {
				t.Fatal(err)
			}
			if d.After.State != c.to || !reflect.DeepEqual(d.Create, c.create) || len(d.Cancel) != c.cancel || d.Charge != c.charge {
				t.Fatalf("got state %s create %v cancel %v charge %q", d.After.State, d.Create, d.Cancel, d.Charge)
			}
		})
	}
}

func TestAuditFinishesOnlyWithEveryJudge(t *testing.T) {
	s := at(Auditing)
	for i, e := range []Event{{Kind: JudgePassed, Job: JobKey{Judge, 7}}, {Kind: AuditPassed}, {Kind: JudgePassed, Job: JobKey{Judge, 6}}} {
		d, err := Next(s, e)
		if err != nil {
			t.Fatal(err)
		}
		s = d.After
		if want := map[bool]State{true: Describing, false: Auditing}[i == 2]; s.State != want {
			t.Fatalf("after step %d: %s", i, s.State)
		}
	}
}

func TestNewResultVoidsOldChecks(t *testing.T) {
	d, err := Next(at(Landing), Event{Kind: LandingFailed})
	if err != nil {
		t.Fatal(err)
	}
	if h := d.After.Have; h.Result || h.AuditOK || len(h.JudgesOK) > 0 || h.Desc || !h.Tests || !h.Wrong {
		t.Fatalf("%+v", h)
	}
}

// Every event is tried in every position. Those listed are taken; all others are refused.
func TestEveryPair(t *testing.T) {
	building := []Kind{TestsSubmitted, WrongSubmitted, ResultSubmitted, JobFailed, JobLost, RunCancelled}
	positions := []struct {
		name string
		s    Snapshot
		job  JobKey
		ok   []Kind
	}{
		{"new", Snapshot{}, key(Design), []Kind{Created}},
		{"designing", at(Designing), key(Design), []Kind{PlanSubmitted, JobFailed, JobLost, RunCancelled}},
		{"reviewing", reviewing(), key(PlanReview), []Kind{PlanApproved, PlanRejected, JobFailed, JobLost, RunCancelled}},
		{"building", at(Building), key(Build), building},
		{"testing", at(Testing), key(Build), []Kind{TestsBad, SolutionFailed, TestingPassed, RunCancelled}},
		{"auditing", at(Auditing), JobKey{Judge, 6}, []Kind{AuditPassed, AuditFailed, JudgePassed, JudgeFailed, JobFailed, JobLost, RunCancelled}},
		{"describing", at(Describing), key(Describe), []Kind{DescSubmitted, MismatchReported, JobFailed, JobLost, RunCancelled}},
		{"checking", checking(), key(CheckDescription), []Kind{DescApproved, DescRejected, JobFailed, JobLost, RunCancelled}},
		{"landing", at(Landing), key(Build), []Kind{LandingPassed, LandingFailed, LandingRefused, RunCancelled}},
		{"accepted", at(Accepted), key(Build), nil},
		{"stuck", at(Stuck), key(Build), []Kind{Retried, RunCancelled}},
		{"withdrawn", at(Withdrawn), key(Build), nil},
	}
	for _, p := range positions {
		for _, k := range Kinds {
			_, err := Next(p.s, Event{Kind: k, Job: p.job})
			if want := slices.Contains(p.ok, k); want != (err == nil) {
				t.Errorf("%s in %s: allowed=%v, want %v", k, p.name, err == nil, want)
			}
		}
	}
}

func TestAttemptLimits(t *testing.T) {
	for _, c := range []struct {
		d Duty
		n int
	}{{Build, 5}, {Tests, 3}, {WrongAnswers, 3}} {
		s := at(Building)
		for i := 1; i <= c.n; i++ {
			d, err := Next(s, Event{Kind: JobFailed, Job: key(c.d)})
			if err != nil {
				t.Fatal(err)
			}
			s = d.After
			if (s.State == Stuck) != (i == c.n) {
				t.Fatalf("%s: state %s after %d failures", c.d, s.State, i)
			}
		}
		d, err := Next(s, Event{Kind: Retried})
		if err != nil || d.After.State != Building || len(d.After.Failed) != 0 {
			t.Fatalf("retry: %+v %v", d.After, err)
		}
	}
}

func TestThirdLostWorkerCounts(t *testing.T) {
	s := at(Building)
	for i := 1; i <= 4; i++ {
		d, err := Next(s, Event{Kind: JobLost, Job: key(Build)})
		if err != nil {
			t.Fatal(err)
		}
		if counted := d.Charge == Impl; counted != (i >= 3) || (d.Requeue != nil) == counted {
			t.Fatalf("loss %d: %+v", i, d)
		}
		s = d.After
	}
}

func possible(s Snapshot) []Event {
	ev := []Event{}
	for _, k := range Kinds {
		if k == RunCancelled || k == Retried {
			continue
		}
		for _, j := range append(slices.Clone(s.Live), JobKey{}) {
			if _, err := Next(s, Event{k, j}); err == nil {
				ev = append(ev, Event{k, j})
			}
		}
	}
	return ev
}

func TestAlwaysEnds(t *testing.T) {
	for seed := range uint64(4000) {
		r := rand.New(rand.NewPCG(seed, 1))
		s := Snapshot{Judged: []int{2}}
		for step := 0; ; step++ {
			ev := possible(s)
			if len(ev) == 0 {
				if s.State != Accepted && s.State != Stuck {
					t.Fatalf("seed %d: nothing can happen in %s", seed, s.State)
				}
				break
			}
			if step > 400 {
				t.Fatalf("seed %d: still going", seed)
			}
			d, err := Next(s, ev[r.IntN(len(ev))])
			if err != nil {
				t.Fatal(err)
			}
			s = d.After
		}
	}
}

func TestChoose(t *testing.T) {
	a1, a2 := Model{"a1", "a", Strong}, Model{"a2", "a", Cheap}
	b1, c1 := Model{"b1", "b", Strong}, Model{"c1", "c", Cheap}
	audit := Need{Duty: Audit, Worked: []string{"a", "b"}, Maker: a2}
	for _, c := range []struct {
		name  string
		n     Need
		offer []Model
		want  string
		level int
	}{
		{"new family", audit, []Model{a2, a1, b1, c1}, "c1", 1},
		{"other family", audit, []Model{a2, a1, b1}, "b1", 2},
		{"other model", audit, []Model{a2, a1}, "a1", 3},
		{"same model", audit, []Model{a2}, "a2", 4},
		{"cheap impl first", Need{Duty: Build}, []Model{a1, a2}, "a2", 0},
		{"strong impl after two", Need{Duty: Build, ImplFailed: 2}, []Model{a2, a1}, "a1", 0},
		{"only what is there", Need{Duty: Build, ImplFailed: 4}, []Model{a2}, "a2", 0},
		{"avoids the one that broke", Need{Duty: Build, Avoid: "a2"}, []Model{a2, a1}, "a1", 0},
		{"unless it is the only one", Need{Duty: Build, Avoid: "a2"}, []Model{a2}, "a2", 0},
	} {
		m, level, ok := Choose(c.n, c.offer)
		if !ok || m.Name != c.want || level != c.level {
			t.Errorf("%s: got %s at %d", c.name, m.Name, level)
		}
	}
	if _, _, ok := Choose(audit, nil); ok {
		t.Error("chose a model from nothing")
	}
}
