// Package machine decides what happens to a piece. It does no I/O.
package machine

import (
	"fmt"
	"maps"
	"slices"
)

type State string

const (
	// States of a conversation with the planner.
	Talking      State = "talking"       // waiting for the user, or for the planner's reply
	CheckingSpec State = "checking_spec" // an auditor is reading the spec cold
	Ready        State = "ready"         // read, and waiting for the sign-off
	Analysing    State = "analysing"     // signed off; working out what a change means
	HandedOff    State = "handed_off"

	// States of a piece of work.
	Designing   State = "designing"
	Building    State = "building"
	Testing     State = "testing"
	Arbitration State = "arbitration"
	Breaking    State = "breaking" // for code: do the tests notice when the solution is broken?
	Auditing    State = "auditing"
	Describing  State = "describing"
	Landing     State = "landing"
	Waiting     State = "waiting"   // split: waits for its pieces to be accepted
	Vetting     State = "vetting"   // setup: an agent checks that the project is safe to work on
	Flagged     State = "flagged"   // setup: the check found concerns, which only the user can clear
	Preparing   State = "preparing" // setup: an agent works out how the project is built and tested
	Proving     State = "proving"   // setup: the server tries what it found
	Accepted    State = "accepted"
	Stuck       State = "stuck"
	Withdrawn   State = "withdrawn"
)

var States = []State{Talking, CheckingSpec, Ready, Analysing, HandedOff, Designing, Building, Testing, Arbitration, Breaking, Auditing, Describing, Landing, Waiting, Vetting, Flagged, Preparing, Proving, Accepted, Stuck, Withdrawn}

type Role string

const (
	Planner   Role = "planner"
	Analyst   Role = "analyst"
	Architect Role = "architect"
	QA        Role = "qa"
	Breaker   Role = "breaker"
	Impl      Role = "impl"
	Auditor   Role = "auditor"
	Writer    Role = "writer"
	Preparer  Role = "preparer" // works out how a project is built and tested
)

type Duty string

const (
	Plan             Duty = "plan" // one reply in a conversation
	CheckSpec        Duty = "check_spec"
	Analyse          Duty = "analyse"
	CheckChanges     Duty = "check_changes"
	Design           Duty = "design"
	PlanReview       Duty = "plan_review"
	Tests            Duty = "tests"
	CheckTests       Duty = "check_tests" // slot 0 for QA's tests, 1 for the auditor's
	WrongAnswers     Duty = "wrong_answers"
	Build            Duty = "build"
	Ruling           Duty = "ruling"
	Audit            Duty = "audit"
	Judge            Duty = "judge"
	Describe         Duty = "describe"
	CheckDescription Duty = "check_description"
	Setup            Duty = "setup"
	Vet              Duty = "vet" // reads a project that nobody has checked, for anything that makes it unsafe to work on
)

// Duties lists the duties of a piece of work, and PlanDuties those of a conversation.
var (
	Duties     = []Duty{Vet, Setup, Design, PlanReview, Tests, CheckTests, WrongAnswers, Build, Ruling, Audit, Judge, Describe, CheckDescription}
	PlanDuties = []Duty{Plan, CheckSpec, Analyse, CheckChanges}
)

func (d Duty) Role() Role {
	switch d {
	case Plan:
		return Planner
	case Analyse:
		return Analyst
	case Design:
		return Architect
	case Tests:
		return QA
	case WrongAnswers:
		return Breaker
	case Build:
		return Impl
	case Describe:
		return Writer
	case Setup:
		return Preparer
	default:
		return Auditor
	}
}

// Limit is how many failed attempts a role gets on one piece.
func Limit(r Role) int {
	if r == Impl {
		return 5
	}
	return 3
}

// LostWorkerLimit is the lost worker from which each loss counts as a failed attempt.
const LostWorkerLimit = 3

// JobKey names a job within a piece. Slot is 0 except for judges.
type JobKey struct {
	Duty Duty
	Slot int
}

// JudgeSlots returns the two judge slots of a requirement.
func JudgeSlots(requirement int) [2]int { return [2]int{requirement * 2, requirement*2 + 1} }

// JudgeRequirement is the inverse of JudgeSlots.
func JudgeRequirement(slot int) int { return slot / 2 }

// Have records which current, unrejected work a piece holds.
type Have struct {
	Plan, PlanOK   bool
	Tests, TestsOK bool // TestsOK: checked against the spec
	Wrong, Result  bool
	Audit, AuditOK bool // Audit: a verdict is in, but its tests are not checked yet
	JudgesOK       []int
	Desc           bool

	// For a conversation.
	Replied bool // nothing that the user said is waiting for an answer
	Signed  bool // the user has signed off on the version being read or analysed
	Changes bool
}

type Snapshot struct {
	State     State
	Left      State // where retry returns to; set only when Stuck
	Failed    map[Role]int
	Lost      int
	Judged    []int // numbers of the requirements that code cannot test
	Change    bool  // a conversation about a project that already has work in it
	Late      bool  // the breaker breaks the finished solution, instead of writing wrong answers beforehand
	Unread    int   // how often an auditor has sent the spec back since the user last did something
	Alone     bool  // a conversation: the user handed over a written spec, signed off in advance, and is asked only as a last resort
	Blocked   bool  // it waits for other pieces to be accepted before it starts
	Setup     bool  // it works out how the project is built and tested, instead of building something
	Unchecked bool  // setup: the project has code that nobody has checked yet
	CheckOnly bool  // setup: the project has a proved recipe, and only its code needs checking
	Live      []JobKey
	Have      Have
}

type Kind string

const (
	Created          Kind = "created"
	Opened           Kind = "opened"
	Spoke            Kind = "spoke"
	Answered         Kind = "answered"
	SaidReady        Kind = "said_ready"
	SpecEdited       Kind = "spec_edited"
	SpecSent         Kind = "spec_sent"
	SignedOff        Kind = "signed_off"
	SpecClear        Kind = "spec_clear"
	SpecUnclear      Kind = "spec_unclear"
	ChangesSubmitted Kind = "changes_submitted"
	ChangesApproved  Kind = "changes_approved"
	ChangesRejected  Kind = "changes_rejected"
	SpecChanged      Kind = "spec_changed"

	PlanSubmitted    Kind = "plan_submitted"
	PlanApproved     Kind = "plan_approved"
	PlanRejected     Kind = "plan_rejected"
	TestsSubmitted   Kind = "tests_submitted"
	TestsFair        Kind = "tests_fair"
	TestsUnfair      Kind = "tests_unfair" // too many were set aside: a requirement has none left
	WrongSubmitted   Kind = "wrong_answers_submitted"
	ResultSubmitted  Kind = "result_submitted"
	TestsBad         Kind = "tests_bad"
	SolutionFailed   Kind = "solution_failed"
	TestQuestioned   Kind = "test_questioned" // a hidden test failed for the second time
	RuledImpl        Kind = "ruled_impl"
	RuledTest        Kind = "ruled_test"
	TestingPassed    Kind = "testing_passed"
	BreaksCaught     Kind = "breaks_caught"
	BreaksBad        Kind = "breaks_bad" // the breaker's changes do not break what they should
	Conflict         Kind = "conflict"   // the trunk has moved, and the solution no longer fits it
	AuditSubmitted   Kind = "audit_submitted"
	AuditVoid        Kind = "audit_void" // the verdict rested on tests that were set aside
	AuditPassed      Kind = "audit_passed"
	AuditFailed      Kind = "audit_failed"
	JudgePassed      Kind = "judge_passed"
	JudgeFailed      Kind = "judge_failed"
	DescSubmitted    Kind = "description_submitted"
	DescApproved     Kind = "description_approved"
	DescRejected     Kind = "description_rejected"
	MismatchReported Kind = "mismatch_reported"
	LandingPassed    Kind = "landing_passed"
	LandingFailed    Kind = "landing_failed"
	LandingRefused   Kind = "landing_refused"
	JobFailed        Kind = "job_failed"
	JobLost          Kind = "job_lost"
	RunCancelled     Kind = "run_cancelled"
	Retried          Kind = "retried"

	RecipeSubmitted Kind = "recipe_submitted"
	RecipeProved    Kind = "recipe_proved"
	RecipeRefused   Kind = "recipe_refused"
	ProjectBroken   Kind = "project_broken" // the project's own tests fail on its newest commit

	Vetted         Kind = "vetted"          // the check found nothing that makes the project unsafe
	ConcernsRaised Kind = "concerns_raised" // the check found something, and the user must decide
	Trusted        Kind = "trusted"         // the user trusts the project, whatever the check found
	Untrusted      Kind = "untrusted"       // the trunk has commits that did not come from Balto

	PiecesAccepted Kind = "pieces_accepted" // every piece of a split is accepted
	Unblocked      Kind = "unblocked"       // every piece that it comes after is accepted
	NotWanted      Kind = "not_wanted"      // its parent is planned again, and no longer needs it
)

var Kinds = []Kind{Opened, Spoke, Answered, SaidReady, SpecEdited, SpecSent, SignedOff, SpecClear, SpecUnclear,
	ChangesSubmitted, ChangesApproved, ChangesRejected, SpecChanged,
	Created, PlanSubmitted, PlanApproved, PlanRejected, TestsSubmitted, TestsFair, TestsUnfair, WrongSubmitted,
	ResultSubmitted, TestsBad, SolutionFailed, TestQuestioned, RuledImpl, RuledTest, TestingPassed, BreaksCaught, BreaksBad, Conflict,
	AuditSubmitted, AuditVoid, AuditPassed, AuditFailed, JudgePassed,
	JudgeFailed, DescSubmitted, DescApproved, DescRejected, MismatchReported, LandingPassed,
	LandingFailed, LandingRefused, JobFailed, JobLost, RunCancelled, Retried, PiecesAccepted, Unblocked, NotWanted,
	RecipeSubmitted, RecipeProved, RecipeRefused, ProjectBroken, Vetted, ConcernsRaised, Trusted, Untrusted}

// Event is something that happened to a piece. Job is needed by JobFailed,
// JobLost, the judge events and the audit results; other job events imply it.
type Event struct {
	Kind Kind
	Job  JobKey

	More      bool // Answered, SaidReady: the user said more while the planner was answering
	Read      bool // SignedOff: an auditor has already read this version
	Ask       bool // ChangesApproved: the user must decide something first
	NeedTests bool // RuledImpl, RuledTest: a requirement has no test left
	NeedPlan  bool // Conflict: the plan no longer fits either
	Split     bool // PlanApproved: the plan splits the piece
}

type Decision struct {
	After   Snapshot
	Ended   *JobKey // the job this event finished
	Requeue *JobKey // the job to offer again as it is
	Create  []JobKey
	Cancel  []JobKey
	Charge  Role // the role that used up an attempt, if any
}

// jobOf gives the job each submission finishes.
var jobOf = map[Kind]Duty{
	Answered: Plan, SaidReady: Plan, SpecClear: CheckSpec, SpecUnclear: CheckSpec,
	ChangesSubmitted: Analyse, ChangesApproved: CheckChanges, ChangesRejected: CheckChanges,
	TestsFair: CheckTests, TestsUnfair: CheckTests, RuledImpl: Ruling, RuledTest: Ruling, AuditSubmitted: Audit,
	PlanSubmitted: Design, PlanApproved: PlanReview, PlanRejected: PlanReview,
	TestsSubmitted: Tests, WrongSubmitted: WrongAnswers, ResultSubmitted: Build,
	JudgePassed: Judge, JudgeFailed: Judge,
	DescSubmitted: Describe, MismatchReported: Describe,
	DescApproved: CheckDescription, DescRejected: CheckDescription,
	RecipeSubmitted: Setup,
	Vetted:          Vet, ConcernsRaised: Vet,
}

// auditEnds are the ways an audit ends. They come from the check of its tests, or
// from the audit itself if it had no tests.
var auditEnds = map[Kind]bool{AuditPassed: true, AuditFailed: true, AuditVoid: true}

// AuditTests is the job that checks the auditor's own tests.
var AuditTests = JobKey{CheckTests, 1}

// serverIn gives the state in which each of the server's own findings is valid.
var serverIn = map[Kind]State{
	TestsBad: Testing, SolutionFailed: Testing, TestQuestioned: Testing, TestingPassed: Testing,
	BreaksCaught: Breaking, BreaksBad: Breaking,
	LandingPassed: Landing, LandingFailed: Landing, LandingRefused: Landing, Conflict: Landing,
	RecipeProved: Proving, RecipeRefused: Proving, ProjectBroken: Proving,
}

func (s State) Final() bool { return s == Accepted || s == Withdrawn || s == HandedOff }

// Planning reports whether this is a state of a conversation that is still open.
func (s State) Planning() bool {
	return s == Talking || s == CheckingSpec || s == Ready || s == Analysing
}

// Want lists the jobs a piece in this position needs.
func Want(s Snapshot) []JobKey {
	var w []JobKey
	need := func(missing bool, d Duty) {
		if missing {
			w = append(w, JobKey{Duty: d})
		}
	}
	h := s.Have
	switch s.State {
	case Talking:
		need(!h.Replied, Plan)
	case CheckingSpec:
		need(true, CheckSpec)
	case Analysing:
		need(!h.Changes, Analyse)
		need(h.Changes, CheckChanges)
	case Designing:
		need(!h.Plan && !s.Blocked, Design)
		need(h.Plan && !h.PlanOK, PlanReview)
	case Building:
		need(!h.Tests, Tests)
		need(h.Tests && !h.TestsOK, CheckTests)
		need(!h.Wrong && !s.Late, WrongAnswers)
		need(!h.Result, Build)
	case Breaking:
		need(!h.Wrong, WrongAnswers)
	case Arbitration:
		need(true, Ruling)
	case Auditing:
		need(!h.AuditOK && !h.Audit, Audit)
		if h.Audit && !h.AuditOK {
			w = append(w, AuditTests)
		}
		for _, r := range s.Judged {
			for _, slot := range JudgeSlots(r) {
				if !slices.Contains(h.JudgesOK, slot) {
					w = append(w, JobKey{Judge, slot})
				}
			}
		}
	case Describing:
		need(!h.Desc, Describe)
		need(h.Desc, CheckDescription)
	case Vetting:
		need(true, Vet)
	case Preparing:
		need(!h.Result, Setup)
	}
	return w
}

// MaxReadings is how often an auditor may send a spec back before the planner
// stops trying to settle it alone, and waits for the user (starting value).
const MaxReadings = 3

// WantRun names the test run the server itself must do in this position, or "".
func WantRun(s Snapshot) string {
	switch s.State {
	case Testing:
		return "testing"
	case Breaking:
		if s.Have.Wrong {
			return "breaking"
		}
	case Landing:
		return "landing"
	case Proving:
		return "proving"
	}
	return ""
}

func (s Snapshot) clone() Snapshot {
	s.Failed = maps.Clone(s.Failed)
	if s.Failed == nil {
		s.Failed = map[Role]int{}
	}
	s.Live = slices.Clone(s.Live)
	s.Judged = slices.Clone(s.Judged)
	s.Have.JudgesOK = slices.Clone(s.Have.JudgesOK)
	return s
}

// Next works out what an event does. An event that does not fit is an error.
func Next(s Snapshot, e Event) (Decision, error) {
	refuse := func() (Decision, error) {
		return Decision{}, fmt.Errorf("%s does not fit a piece in state %q", e.Kind, s.State)
	}
	a := s.clone()
	d := Decision{}
	h := &a.Have

	if duty, ok := jobOf[e.Kind]; ok {
		if duty != Judge {
			e.Job = JobKey{Duty: duty}
		} else if e.Job.Duty != Judge {
			return refuse()
		}
	}
	_, submission := jobOf[e.Kind]
	if auditEnds[e.Kind] {
		submission = true
		if (e.Job != JobKey{Duty: Audit}) && e.Job != AuditTests {
			return refuse()
		}
	}
	if submission || e.Kind == JobFailed || e.Kind == JobLost {
		i := slices.Index(a.Live, e.Job)
		if i < 0 {
			return refuse()
		}
		if e.Kind == JobLost {
			a.Lost++
			if a.Lost < LostWorkerLimit {
				d.After, d.Requeue = a, &e.Job
				return d, nil
			}
		}
		a.Live = slices.Delete(a.Live, i, i+1)
		d.Ended = &e.Job
	}
	if st, ok := serverIn[e.Kind]; ok && s.State != st && !(e.Kind == TestsBad && s.State == Breaking) && !(e.Kind == LandingRefused && s.State == Proving) {
		return refuse()
	}

	// A new result makes every check of the old one void.
	dropResult := func() {
		h.Result, h.Audit, h.AuditOK, h.JudgesOK, h.Desc = false, false, false, nil, false
		h.Wrong = h.Wrong && !s.Late
		a.State = Building
	}
	// The user has signed off on a version that has been read.
	proceed := func() {
		h.Signed, h.Changes = true, false
		if a.State = HandedOff; s.Change {
			a.State = Analysing
		}
	}
	open := s.State == Talking || s.State == CheckingSpec || s.State == Ready || (s.State == Stuck && s.Left.Planning())

	switch e.Kind {
	case Opened:
		if s.State != "" {
			return refuse()
		}
		a.State, h.Replied = Talking, true
	case Spoke, SpecEdited, SpecSent, SignedOff:
		if !open {
			return refuse()
		}
		a.Unread = 0
		if h.Signed = s.Alone; s.State == Stuck { // the user has stepped in, so everybody may try again
			h.Changes, a.Left, a.Failed, a.Lost = false, "", map[Role]int{}, 0
		}
		switch {
		case e.Kind == Spoke:
			a.State, h.Replied = Talking, false
		case e.Kind == SpecEdited:
			a.State = Talking
		case e.Kind == SpecSent:
			a.State = CheckingSpec
		case e.Read:
			proceed()
		default:
			a.State, h.Signed = CheckingSpec, true
		}
	case Answered:
		h.Replied = !e.More
	case SaidReady:
		if h.Replied = !e.More; h.Replied {
			a.State = CheckingSpec
		}
	case SpecClear:
		if a.State = Ready; h.Signed {
			proceed()
		}
	case SpecUnclear:
		a.Unread++
		// Signed off in advance, the planner settles what was found and sends it back
		// by itself, and the sign-off stands until the readings run out.
		a.State, h.Replied, h.Signed = Talking, a.Unread >= MaxReadings, s.Alone && a.Unread < MaxReadings
	case ChangesSubmitted:
		h.Changes = true
	case ChangesApproved:
		if a.State = HandedOff; e.Ask {
			a.State, h.Signed, h.Changes = Talking, false, false
		}
	case ChangesRejected:
		h.Changes = false
		d.Charge = Analyst
	case SpecChanged:
		if s.State == "" || s.State.Final() || s.State.Planning() || s.Left.Planning() {
			return refuse()
		}
		a.State, a.Left, a.Have = Designing, "", Have{}
		a.Failed, a.Lost = map[Role]int{}, 0
	case Created:
		if s.State != "" {
			return refuse()
		}
		if a.State = Designing; s.Setup {
			a.State = Preparing
			if s.Unchecked {
				a.State = Vetting
			}
		}
	case PlanSubmitted:
		h.Plan = true
	case PlanApproved:
		h.PlanOK = true
		if a.State = Building; e.Split {
			a.State, a.Have = Waiting, Have{}
		}
	case PiecesAccepted:
		if s.State != Waiting {
			return refuse()
		}
		a.State, a.Have = Designing, Have{}
		a.Failed, a.Lost = map[Role]int{}, 0
	case Unblocked:
		if s.State != Designing || s.Blocked {
			return refuse()
		}
	case PlanRejected:
		h.Plan = false
		d.Charge = Architect
	case TestsSubmitted:
		h.Tests = true
	case TestsFair:
		h.TestsOK = true
	case TestsUnfair:
		h.Tests = false
		d.Charge = QA
	case TestQuestioned:
		a.State = Arbitration
	case RuledImpl:
		dropResult()
		d.Charge = Impl
		if e.NeedTests {
			h.Tests, h.TestsOK = false, false
		}
	case RuledTest:
		a.State = Building
		if e.NeedTests {
			h.Tests, h.TestsOK = false, false
			d.Charge = QA
		}
	case AuditSubmitted:
		h.Audit = true
	case AuditVoid:
		h.Audit = false
		d.Charge = Auditor
	case WrongSubmitted:
		h.Wrong = true
	case ResultSubmitted:
		h.Result = true
	case TestsBad:
		h.Tests, h.TestsOK = false, false
		a.State = Building
		d.Charge = QA
	case TestingPassed:
		if a.State = Auditing; s.Late {
			a.State = Breaking
		}
	case BreaksCaught:
		a.State = Auditing
	case BreaksBad:
		h.Wrong = false
		d.Charge = Breaker
	case Conflict:
		dropResult()
		if e.NeedPlan {
			a.State, a.Have = Designing, Have{}
		}
	case AuditPassed:
		h.Audit, h.AuditOK = true, true
	case JudgePassed:
		h.JudgesOK = append(h.JudgesOK, e.Job.Slot)
	case SolutionFailed, AuditFailed, JudgeFailed, MismatchReported, LandingFailed:
		dropResult()
		d.Charge = Impl
	case DescSubmitted:
		h.Desc = true
	case DescApproved:
		a.State = Landing
	case DescRejected:
		h.Desc = false
		d.Charge = Writer
	case LandingPassed:
		a.State = Accepted
	case LandingRefused:
		a.Left, a.State = s.State, Stuck
	case RecipeSubmitted:
		h.Result, a.State = true, Proving
	case RecipeProved:
		a.State = Accepted
	case RecipeRefused:
		h.Result, a.State = false, Preparing
		d.Charge = Preparer
	case ProjectBroken:
		h.Result = false
		a.Left, a.State = Preparing, Stuck
	case Vetted:
		if a.State = Preparing; s.CheckOnly {
			a.State = Accepted // the recipe stays as it is
		}
	case ConcernsRaised:
		a.State = Flagged
	case Trusted:
		if s.State != Flagged {
			return refuse()
		}
		if a.State = Preparing; s.CheckOnly {
			a.State = Accepted
		}
	case Untrusted:
		// Whatever was found out so far may rest on code that nobody has checked.
		switch {
		case s.State == Preparing || s.State == Proving:
			h.Result, a.State = false, Vetting
		case s.State == Stuck && s.Setup && (s.Left == Preparing || s.Left == Proving):
			h.Result, a.Left = false, Vetting
		default:
			return refuse()
		}
	case JobFailed, JobLost:
		d.Charge = e.Job.Duty.Role()
	case RunCancelled, NotWanted:
		if s.State.Final() || s.State == "" {
			return refuse()
		}
		a.State, a.Left = Withdrawn, ""
	case Retried:
		if s.State != Stuck {
			return refuse()
		}
		a.State, a.Left = s.Left, ""
		a.Failed, a.Lost = map[Role]int{}, 0
	default:
		return refuse()
	}

	if a.State == Building && h.Tests && h.TestsOK && (h.Wrong || s.Late) && h.Result {
		a.State = Testing
	}
	if a.State == Auditing && h.AuditOK && len(Want(a)) == 0 {
		a.State = Describing
	}
	if d.Charge != "" {
		a.Failed[d.Charge]++
		if a.Failed[d.Charge] >= Limit(d.Charge) {
			a.Left, a.State = a.State, Stuck
		}
	}

	want := Want(a)
	for _, j := range a.Live {
		if !slices.Contains(want, j) {
			d.Cancel = append(d.Cancel, j)
		}
	}
	for _, j := range want {
		if !slices.Contains(a.Live, j) {
			d.Create = append(d.Create, j)
		}
	}
	a.Live = want
	d.After = a
	return d, nil
}
