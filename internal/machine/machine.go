// Package machine decides what happens to a piece. It does no I/O.
package machine

import (
	"fmt"
	"maps"
	"slices"
)

type State string

const (
	Designing  State = "designing"
	Building   State = "building"
	Testing    State = "testing"
	Auditing   State = "auditing"
	Describing State = "describing"
	Landing    State = "landing"
	Accepted   State = "accepted"
	Stuck      State = "stuck"
	Withdrawn  State = "withdrawn"
)

var States = []State{Designing, Building, Testing, Auditing, Describing, Landing, Accepted, Stuck, Withdrawn}

type Role string

const (
	Architect Role = "architect"
	QA        Role = "qa"
	Breaker   Role = "breaker"
	Impl      Role = "impl"
	Auditor   Role = "auditor"
	Writer    Role = "writer"
)

type Duty string

const (
	Design           Duty = "design"
	PlanReview       Duty = "plan_review"
	Tests            Duty = "tests"
	WrongAnswers     Duty = "wrong_answers"
	Build            Duty = "build"
	Audit            Duty = "audit"
	Judge            Duty = "judge"
	Describe         Duty = "describe"
	CheckDescription Duty = "check_description"
)

var Duties = []Duty{Design, PlanReview, Tests, WrongAnswers, Build, Audit, Judge, Describe, CheckDescription}

func (d Duty) Role() Role {
	switch d {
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
	Plan, PlanOK         bool
	Tests, Wrong, Result bool
	AuditOK              bool
	JudgesOK             []int
	Desc                 bool
}

type Snapshot struct {
	State  State
	Left   State // where retry returns to; set only when Stuck
	Failed map[Role]int
	Lost   int
	Judged []int // numbers of the requirements that code cannot test
	Live   []JobKey
	Have   Have
}

type Kind string

const (
	Created          Kind = "created"
	PlanSubmitted    Kind = "plan_submitted"
	PlanApproved     Kind = "plan_approved"
	PlanRejected     Kind = "plan_rejected"
	TestsSubmitted   Kind = "tests_submitted"
	WrongSubmitted   Kind = "wrong_answers_submitted"
	ResultSubmitted  Kind = "result_submitted"
	TestsBad         Kind = "tests_bad"
	SolutionFailed   Kind = "solution_failed"
	TestingPassed    Kind = "testing_passed"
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
)

var Kinds = []Kind{Created, PlanSubmitted, PlanApproved, PlanRejected, TestsSubmitted, WrongSubmitted,
	ResultSubmitted, TestsBad, SolutionFailed, TestingPassed, AuditPassed, AuditFailed, JudgePassed,
	JudgeFailed, DescSubmitted, DescApproved, DescRejected, MismatchReported, LandingPassed,
	LandingFailed, LandingRefused, JobFailed, JobLost, RunCancelled, Retried}

// Event is something that happened to a piece. Job is used by JobFailed,
// JobLost and the judge events; other job events imply their job.
type Event struct {
	Kind Kind
	Job  JobKey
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
	PlanSubmitted: Design, PlanApproved: PlanReview, PlanRejected: PlanReview,
	TestsSubmitted: Tests, WrongSubmitted: WrongAnswers, ResultSubmitted: Build,
	AuditPassed: Audit, AuditFailed: Audit, JudgePassed: Judge, JudgeFailed: Judge,
	DescSubmitted: Describe, MismatchReported: Describe,
	DescApproved: CheckDescription, DescRejected: CheckDescription,
}

// serverIn gives the state in which each of the server's own findings is valid.
var serverIn = map[Kind]State{
	TestsBad: Testing, SolutionFailed: Testing, TestingPassed: Testing,
	LandingPassed: Landing, LandingFailed: Landing, LandingRefused: Landing,
}

func (s State) Final() bool { return s == Accepted || s == Withdrawn }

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
	case Designing:
		need(!h.Plan, Design)
		need(h.Plan && !h.PlanOK, PlanReview)
	case Building:
		need(!h.Tests, Tests)
		need(!h.Wrong, WrongAnswers)
		need(!h.Result, Build)
	case Auditing:
		need(!h.AuditOK, Audit)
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
	}
	return w
}

// WantRun names the test run the server itself must do in this state, or "".
func WantRun(s State) string {
	switch s {
	case Testing:
		return "testing"
	case Landing:
		return "landing"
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
	if st, ok := serverIn[e.Kind]; ok && s.State != st {
		return refuse()
	}

	// A new result makes every check of the old one void.
	dropResult := func() {
		h.Result, h.AuditOK, h.JudgesOK, h.Desc = false, false, nil, false
		a.State = Building
	}

	switch e.Kind {
	case Created:
		if s.State != "" {
			return refuse()
		}
		a.State = Designing
	case PlanSubmitted:
		h.Plan = true
	case PlanApproved:
		h.PlanOK = true
		a.State = Building
	case PlanRejected:
		h.Plan = false
		d.Charge = Architect
	case TestsSubmitted:
		h.Tests = true
	case WrongSubmitted:
		h.Wrong = true
	case ResultSubmitted:
		h.Result = true
	case TestsBad:
		h.Tests = false
		a.State = Building
		d.Charge = QA
	case TestingPassed:
		a.State = Auditing
	case AuditPassed:
		h.AuditOK = true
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
		a.Left, a.State = Landing, Stuck
	case JobFailed, JobLost:
		d.Charge = e.Job.Duty.Role()
	case RunCancelled:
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

	if a.State == Building && h.Tests && h.Wrong && h.Result {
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
