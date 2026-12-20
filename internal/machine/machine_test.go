package machine

import (
	"math/rand/v2"
	"os"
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
	case Breaking:
		s.Late = true
		s.Have = Have{Plan: true, PlanOK: true, Tests: true, TestsOK: true, Result: true}
	case Testing, Arbitration, Auditing:
		s.Have = Have{Plan: true, PlanOK: true, Tests: true, TestsOK: true, Wrong: true, Result: true}
	case Describing:
		s.Have = Have{Plan: true, PlanOK: true, Tests: true, TestsOK: true, Wrong: true, Result: true, Audit: true, AuditOK: true, JudgesOK: []int{6, 7}}
	case Landing, Accepted:
		s.Have = Have{Plan: true, PlanOK: true, Tests: true, TestsOK: true, Wrong: true, Result: true, Audit: true, AuditOK: true, JudgesOK: []int{6, 7}, Desc: true}
	case Stuck:
		s.Left = Building
		s.Have = Have{Plan: true, PlanOK: true}
	case Preparing, Vetting, Flagged:
		s.Setup, s.Judged = true, nil
	case Proving:
		s.Setup, s.Judged = true, nil
		s.Have.Result = true
	case Talking, CheckingSpec, Ready:
		s.Have.Replied = true
	case Analysing:
		s.Have.Replied, s.Have.Signed, s.Change = true, true, true
	}
	s.Live = Want(s)
	return s
}

// but changes a snapshot and works out its jobs again.
func but(s Snapshot, f func(*Snapshot)) Snapshot {
	f(&s)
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
		{"tests in, others not", at(Building), Event{Kind: TestsSubmitted}, Building, []JobKey{key(CheckTests)}, 0, ""},
		{"tests submitted last", lacking(func(h *Have) { h.Tests, h.TestsOK = false, false }), Event{Kind: TestsSubmitted}, Building, []JobKey{key(CheckTests)}, 0, ""},
		{"last of building: tests checked", lacking(func(h *Have) { h.TestsOK = false }), Event{Kind: TestsFair}, Testing, nil, 0, ""},
		{"unfair tests", lacking(func(h *Have) { h.TestsOK = false }), Event{Kind: TestsUnfair}, Building, []JobKey{key(Tests)}, 0, QA},
		{"test questioned", at(Testing), Event{Kind: TestQuestioned}, Arbitration, []JobKey{key(Ruling)}, 0, ""},
		{"ruled against impl", at(Arbitration), Event{Kind: RuledImpl}, Building, []JobKey{key(Build)}, 0, Impl},
		{"ruled against impl and a test", at(Arbitration), Event{Kind: RuledImpl, NeedTests: true}, Building, []JobKey{key(Tests), key(Build)}, 0, Impl},
		{"ruled against the test", at(Arbitration), Event{Kind: RuledTest}, Testing, nil, 0, ""},
		{"ruled against the only test", at(Arbitration), Event{Kind: RuledTest, NeedTests: true}, Building, []JobKey{key(Tests)}, 0, QA},
		{"last of building: wrong", lacking(func(h *Have) { h.Wrong = false }), Event{Kind: WrongSubmitted}, Testing, nil, 0, ""},
		{"last of building: result", lacking(func(h *Have) { h.Result = false }), Event{Kind: ResultSubmitted}, Testing, nil, 0, ""},
		{"bad tests", at(Testing), Event{Kind: TestsBad}, Building, []JobKey{key(Tests)}, 0, QA},
		{"bad solution", at(Testing), Event{Kind: SolutionFailed}, Building, []JobKey{key(Build)}, 0, Impl},
		{"tested", at(Testing), Event{Kind: TestingPassed}, Auditing, []JobKey{key(Audit), {Judge, 6}, {Judge, 7}}, 0, ""},
		{"audit passed, judges not in", at(Auditing), Event{Kind: AuditPassed, Job: key(Audit)}, Auditing, nil, 0, ""},
		{"audit failed", at(Auditing), Event{Kind: AuditFailed, Job: key(Audit)}, Building, []JobKey{key(Build)}, 2, Impl},
		{"audit with tests", at(Auditing), Event{Kind: AuditSubmitted}, Auditing, []JobKey{AuditTests}, 0, ""},
		{"audit void", but(at(Auditing), func(s *Snapshot) { s.Have.Audit = true }), Event{Kind: AuditVoid, Job: AuditTests}, Auditing, []JobKey{key(Audit)}, 0, Auditor},
		{"spec changed", at(Auditing), Event{Kind: SpecChanged}, Designing, []JobKey{key(Design)}, 3, ""},
		{"spec changed while stuck", at(Stuck), Event{Kind: SpecChanged}, Designing, []JobKey{key(Design)}, 0, ""},

		{"tested, with a late breaker", but(at(Testing), func(s *Snapshot) { s.Late, s.Have.Wrong = true, false }), Event{Kind: TestingPassed}, Breaking, []JobKey{key(WrongAnswers)}, 0, ""},
		{"breaks in", at(Breaking), Event{Kind: WrongSubmitted}, Breaking, nil, 0, ""},
		{"breaks caught", but(at(Breaking), func(s *Snapshot) { s.Have.Wrong = true }), Event{Kind: BreaksCaught}, Auditing, []JobKey{key(Audit), {Judge, 6}, {Judge, 7}}, 0, ""},
		{"breaks that break nothing", but(at(Breaking), func(s *Snapshot) { s.Have.Wrong = true }), Event{Kind: BreaksBad}, Breaking, []JobKey{key(WrongAnswers)}, 0, Breaker},
		{"a break gets past the tests", but(at(Breaking), func(s *Snapshot) { s.Have.Wrong = true }), Event{Kind: TestsBad}, Building, []JobKey{key(Tests)}, 0, QA},
		{"the trunk moved", but(at(Landing), func(s *Snapshot) { s.Late = true }), Event{Kind: Conflict}, Building, []JobKey{key(Build)}, 0, ""},
		{"the trunk moved under the plan", at(Landing), Event{Kind: Conflict, NeedPlan: true}, Designing, []JobKey{key(Design)}, 0, ""},
		{"sent back for the third time", but(at(CheckingSpec), func(s *Snapshot) { s.Unread = 2 }), Event{Kind: SpecUnclear}, Talking, nil, 0, ""},

		{"sent back while the user is away", but(at(CheckingSpec), func(s *Snapshot) { s.Alone, s.Have.Signed = true, true }), Event{Kind: SpecUnclear}, Talking, []JobKey{key(Plan)}, 0, ""},
		{"sent back for the third time while the user is away", but(at(CheckingSpec), func(s *Snapshot) { s.Alone, s.Have.Signed, s.Unread = true, true, 2 }), Event{Kind: SpecUnclear}, Talking, nil, 0, ""},
		{"conversation opened", Snapshot{}, Event{Kind: Opened}, Talking, nil, 0, ""},
		{"the user speaks", at(Talking), Event{Kind: Spoke}, Talking, []JobKey{key(Plan)}, 0, ""},
		{"the user speaks during the reading", at(CheckingSpec), Event{Kind: Spoke}, Talking, []JobKey{key(Plan)}, 1, ""},
		{"planner answers", but(at(Talking), func(s *Snapshot) { s.Have.Replied = false }), Event{Kind: Answered}, Talking, nil, 0, ""},
		{"planner answers, but there is more", but(at(Talking), func(s *Snapshot) { s.Have.Replied = false }), Event{Kind: Answered, More: true}, Talking, []JobKey{key(Plan)}, 0, ""},
		{"planner thinks it is ready", but(at(Talking), func(s *Snapshot) { s.Have.Replied = false }), Event{Kind: SaidReady}, CheckingSpec, []JobKey{key(CheckSpec)}, 0, ""},
		{"nothing unclear, not signed off", at(CheckingSpec), Event{Kind: SpecClear}, Ready, nil, 0, ""},
		{"something unclear", at(CheckingSpec), Event{Kind: SpecUnclear}, Talking, []JobKey{key(Plan)}, 0, ""},
		{"signed off after the reading", at(Ready), Event{Kind: SignedOff, Read: true}, HandedOff, nil, 0, ""},
		{"signed off before the reading", at(Talking), Event{Kind: SignedOff}, CheckingSpec, []JobKey{key(CheckSpec)}, 0, ""},
		{"nothing unclear, signed off", but(at(CheckingSpec), func(s *Snapshot) { s.Have.Signed = true }), Event{Kind: SpecClear}, HandedOff, nil, 0, ""},
		{"a change is signed off", but(at(Ready), func(s *Snapshot) { s.Change = true }), Event{Kind: SignedOff, Read: true}, Analysing, []JobKey{key(Analyse)}, 0, ""},
		{"changes listed", at(Analysing), Event{Kind: ChangesSubmitted}, Analysing, []JobKey{key(CheckChanges)}, 0, ""},
		{"changes approved", but(at(Analysing), func(s *Snapshot) { s.Have.Changes = true }), Event{Kind: ChangesApproved}, HandedOff, nil, 0, ""},
		{"changes need the user", but(at(Analysing), func(s *Snapshot) { s.Have.Changes = true }), Event{Kind: ChangesApproved, Ask: true}, Talking, nil, 0, ""},
		{"the user speaks when the analyst is stuck", Snapshot{State: Stuck, Left: Analysing, Failed: map[Role]int{Analyst: 3}}, Event{Kind: Spoke}, Talking, []JobKey{key(Plan)}, 0, ""},
		{"changes rejected", but(at(Analysing), func(s *Snapshot) { s.Have.Changes = true }), Event{Kind: ChangesRejected}, Analysing, []JobKey{key(Analyse)}, 0, Analyst},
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

		{"split approved", reviewing(), Event{Kind: PlanApproved, Split: true}, Waiting, nil, 0, ""},
		{"every piece accepted", at(Waiting), Event{Kind: PiecesAccepted}, Designing, []JobKey{key(Design)}, 0, ""},
		{"created after another", Snapshot{Blocked: true}, Event{Kind: Created}, Designing, nil, 0, ""},
		{"what it comes after is accepted", Snapshot{State: Designing}, Event{Kind: Unblocked}, Designing, []JobKey{key(Design)}, 0, ""},
		{"no longer wanted", at(Waiting), Event{Kind: NotWanted}, Withdrawn, nil, 0, ""},
		{"no longer wanted while building", at(Building), Event{Kind: NotWanted}, Withdrawn, nil, 3, ""},

		{"setup created", Snapshot{Setup: true}, Event{Kind: Created}, Preparing, []JobKey{key(Setup)}, 0, ""},
		{"recipe handed in", at(Preparing), Event{Kind: RecipeSubmitted}, Proving, nil, 0, ""},
		{"recipe proved", at(Proving), Event{Kind: RecipeProved}, Accepted, nil, 0, ""},
		{"recipe refused", at(Proving), Event{Kind: RecipeRefused}, Preparing, []JobKey{key(Setup)}, 0, Preparer},
		{"the project is broken", at(Proving), Event{Kind: ProjectBroken}, Stuck, nil, 0, ""},
		{"recipe refused by the final check", at(Proving), Event{Kind: LandingRefused}, Stuck, nil, 0, ""},
		{"setup retried", Snapshot{State: Stuck, Left: Preparing, Setup: true}, Event{Kind: Retried}, Preparing, []JobKey{key(Setup)}, 0, ""},

		{"setup of unchecked code created", Snapshot{Setup: true, Unchecked: true}, Event{Kind: Created}, Vetting, []JobKey{key(Vet)}, 0, ""},
		{"nothing unsafe found", at(Vetting), Event{Kind: Vetted}, Preparing, []JobKey{key(Setup)}, 0, ""},
		{"concerns found", at(Vetting), Event{Kind: ConcernsRaised}, Flagged, nil, 0, ""},
		{"no answer from the check", at(Vetting), Event{Kind: JobFailed, Job: key(Vet)}, Vetting, []JobKey{key(Vet)}, 0, Auditor},
		{"the user trusts it", at(Flagged), Event{Kind: Trusted}, Preparing, []JobKey{key(Setup)}, 0, ""},
		{"the user abandons it", at(Flagged), Event{Kind: RunCancelled}, Withdrawn, nil, 0, ""},
		{"outside commits while preparing", at(Preparing), Event{Kind: Untrusted}, Vetting, []JobKey{key(Vet)}, 1, ""},
		{"outside commits while proving", at(Proving), Event{Kind: Untrusted}, Vetting, []JobKey{key(Vet)}, 0, ""},
		{"outside commits while stuck", Snapshot{State: Stuck, Left: Preparing, Setup: true}, Event{Kind: Untrusted}, Stuck, nil, 0, ""},
		{"checked, with the recipe kept", but(at(Vetting), func(s *Snapshot) { s.CheckOnly = true }), Event{Kind: Vetted}, Accepted, nil, 0, ""},
		{"trusted, with the recipe kept", but(at(Flagged), func(s *Snapshot) { s.CheckOnly = true }), Event{Kind: Trusted}, Accepted, nil, 0, ""},
		{"stuck setup retried after outside commits", Snapshot{State: Stuck, Left: Vetting, Setup: true}, Event{Kind: Retried}, Vetting, []JobKey{key(Vet)}, 0, ""},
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
	for i, e := range []Event{{Kind: JudgePassed, Job: JobKey{Judge, 7}}, {Kind: AuditPassed, Job: key(Audit)}, {Kind: JudgePassed, Job: JobKey{Judge, 6}}} {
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
	building := []Kind{TestsSubmitted, WrongSubmitted, ResultSubmitted, JobFailed, JobLost, RunCancelled, SpecChanged}
	talk := []Kind{Spoke, SpecEdited, SpecSent, SignedOff, RunCancelled}
	with := func(a []Kind, b ...Kind) []Kind { return append(slices.Clone(a), b...) }
	positions := []struct {
		name string
		s    Snapshot
		job  JobKey
		ok   []Kind
	}{
		{"new", Snapshot{}, key(Design), []Kind{Created, Opened}},
		{"talking", at(Talking), key(Plan), talk},
		{"answering", but(at(Talking), func(s *Snapshot) { s.Have.Replied = false }), key(Plan), with(talk, Answered, SaidReady, JobFailed, JobLost)},
		{"checking the spec", at(CheckingSpec), key(CheckSpec), with(talk, SpecClear, SpecUnclear, JobFailed, JobLost)},
		{"ready", at(Ready), key(Plan), talk},
		{"analysing", at(Analysing), key(Analyse), []Kind{ChangesSubmitted, JobFailed, JobLost, RunCancelled}},
		{"checking changes", but(at(Analysing), func(s *Snapshot) { s.Have.Changes = true }), key(CheckChanges), []Kind{ChangesApproved, ChangesRejected, JobFailed, JobLost, RunCancelled}},
		{"handed off", at(HandedOff), key(Plan), nil},
		{"stuck conversation", Snapshot{State: Stuck, Left: Analysing}, key(Plan), with(talk, Retried)},
		{"designing", at(Designing), key(Design), []Kind{PlanSubmitted, JobFailed, JobLost, RunCancelled, SpecChanged, Unblocked}},
		{"reviewing", reviewing(), key(PlanReview), []Kind{PlanApproved, PlanRejected, JobFailed, JobLost, RunCancelled, SpecChanged, Unblocked}},
		{"waiting for another piece", but(at(Designing), func(s *Snapshot) { s.Blocked = true }), key(Design), []Kind{RunCancelled, SpecChanged}},
		{"waiting for its pieces", at(Waiting), key(Design), []Kind{PiecesAccepted, RunCancelled, SpecChanged}},
		{"checking tests", but(at(Building), func(s *Snapshot) { s.Have.Tests = true }), key(CheckTests), []Kind{TestsFair, TestsUnfair, WrongSubmitted, ResultSubmitted, JobFailed, JobLost, RunCancelled, SpecChanged}},
		{"breaking", at(Breaking), key(WrongAnswers), []Kind{WrongSubmitted, TestsBad, BreaksCaught, BreaksBad, JobFailed, JobLost, RunCancelled, SpecChanged}},
		{"arbitration", at(Arbitration), key(Ruling), []Kind{RuledImpl, RuledTest, JobFailed, JobLost, RunCancelled, SpecChanged}},
		{"audit not checked yet", but(at(Auditing), func(s *Snapshot) { s.Have.Audit = true }), AuditTests, []Kind{AuditPassed, AuditFailed, AuditVoid, JobFailed, JobLost, RunCancelled, SpecChanged}},
		{"audit without tests", at(Auditing), key(Audit), []Kind{AuditSubmitted, AuditPassed, AuditFailed, AuditVoid, JobFailed, JobLost, RunCancelled, SpecChanged}},
		{"building", at(Building), key(Build), building},
		{"testing", at(Testing), key(Build), []Kind{TestsBad, SolutionFailed, TestQuestioned, TestingPassed, RunCancelled, SpecChanged}},
		{"auditing", at(Auditing), JobKey{Judge, 6}, []Kind{AuditSubmitted, JudgePassed, JudgeFailed, JobFailed, JobLost, RunCancelled, SpecChanged}},
		{"describing", at(Describing), key(Describe), []Kind{DescSubmitted, MismatchReported, JobFailed, JobLost, RunCancelled, SpecChanged}},
		{"checking", checking(), key(CheckDescription), []Kind{DescApproved, DescRejected, JobFailed, JobLost, RunCancelled, SpecChanged}},
		{"landing", at(Landing), key(Build), []Kind{LandingPassed, LandingFailed, LandingRefused, Conflict, RunCancelled, SpecChanged}},
		{"accepted", at(Accepted), key(Build), nil},
		{"stuck", at(Stuck), key(Build), []Kind{Retried, RunCancelled, SpecChanged}},
		{"withdrawn", at(Withdrawn), key(Build), nil},
		{"preparing", at(Preparing), key(Setup), []Kind{RecipeSubmitted, JobFailed, JobLost, RunCancelled, SpecChanged, Untrusted}},
		{"proving", at(Proving), key(Setup), []Kind{RecipeProved, RecipeRefused, ProjectBroken, LandingRefused, RunCancelled, SpecChanged, Untrusted}},
		{"vetting", at(Vetting), key(Vet), []Kind{Vetted, ConcernsRaised, JobFailed, JobLost, RunCancelled, SpecChanged}},
		{"flagged", at(Flagged), key(Vet), []Kind{Trusted, RunCancelled, SpecChanged}},
		{"setup stuck", Snapshot{State: Stuck, Left: Proving, Setup: true}, key(Setup), []Kind{Retried, RunCancelled, SpecChanged, Untrusted}},
	}
	for _, p := range positions {
		for _, k := range Kinds {
			_, err := Next(p.s, Event{Kind: k, Job: p.job})
			want := slices.Contains(p.ok, k)
			if k == NotWanted {
				want = slices.Contains(p.ok, RunCancelled)
			}
			if want != (err == nil) {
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
		if k == RunCancelled || k == NotWanted || k == Retried || k == SpecChanged || k == Opened || k == Unblocked {
			continue
		}
		for _, j := range append(slices.Clone(s.Live), JobKey{}) {
			if _, err := Next(s, Event{Kind: k, Job: j, NeedTests: s.Lost%2 == 1}); err == nil {
				ev = append(ev, Event{Kind: k, Job: j, NeedTests: s.Lost%2 == 1})
			}
		}
	}
	return ev
}

func TestAlwaysEnds(t *testing.T) {
	seeds := uint64(400)
	if os.Getenv("BALTO_THOROUGH") != "" {
		seeds = 4000
	}
	for seed := range seeds {
		r := rand.New(rand.NewPCG(seed, 1))
		s := Snapshot{Judged: []int{2}, Late: seed%2 == 1, Setup: seed%5 == 0, Unchecked: seed%10 == 0, CheckOnly: seed%20 == 0}
		for step := 0; ; step++ {
			// The trunk does not move for ever, and nobody commits for ever.
			ev := slices.DeleteFunc(possible(s), func(e Event) bool { return (e.Kind == Conflict || e.Kind == Untrusted) && r.IntN(4) > 0 })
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
		{"strong impl", Need{Duty: Build}, []Model{a2, a1}, "a1", 0},
		{"cheap writer", Need{Duty: Describe}, []Model{a1, a2}, "a2", 0},
		{"same impl after one", Need{Duty: Build, ImplFailed: 1, Builder: "a1"}, []Model{a1, b1}, "a1", 0},
		{"another impl after two", Need{Duty: Build, ImplFailed: 2, Builder: "a1"}, []Model{a1, b1}, "b1", 0},
		{"only what is there", Need{Duty: Build, ImplFailed: 4, Builder: "a2"}, []Model{a2}, "a2", 0},
		{"avoids the one that broke", Need{Duty: Build, Avoid: "a1"}, []Model{a1, b1}, "b1", 0},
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
