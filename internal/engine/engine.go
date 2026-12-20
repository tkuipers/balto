// Package engine applies the state machine's decisions to the database.
package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	m "balto/internal/machine"
	"balto/internal/store"
)

// ErrNotFound means the piece does not exist.
var ErrNotFound = errors.New("not found")

// Delays before work that was interrupted is offered again (starting values).
var (
	FirstDelay = 5 * time.Second
	MaxDelay   = 10 * time.Minute
)

type Piece struct {
	ID, RunID, ProjectID   int64
	SpecID                 int64  // the latest version; 0 if a conversation has none yet
	Kind                   string // goal, or plan for a conversation
	Work                   string // the project's kind of work
	RunStatus, Guidance    string
	Base, Stub             string // for code: the commit it stands on, and the plan's empty functions
	Snap                   m.Snapshot
	PlanID, TestsAttempt   *int64
	WrongAttempt, ResultID *int64
	DescID, AuditAttempt   *int64
	PinnedSpec, ChangesID  *int64 // a conversation's: the version being read, and the list of changes
	Parent                 *int64 // the piece it was split from, if any
	Depth                  int    // how many splits it is below the goal
	Finishing              bool   // it was split, and is being finished on top of its pieces
}

// Lock reads a piece for a change, inside the caller's writing transaction. That
// transaction holds the database's write lock, so nothing else changes the piece
// until it ends.
func Lock(tx *store.Tx, id int64) (*Piece, error) {
	row, err := store.Get[store.Piece](tx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	set, err := store.SettingOf(tx, id)
	if err != nil {
		return nil, err
	}
	p := &Piece{ID: id, RunID: set.RunID, ProjectID: set.ProjectID, Work: set.Work, RunStatus: set.RunStatus,
		Kind: row.Kind, Guidance: row.Guidance, PlanID: row.PlanID, TestsAttempt: row.TestsAttempt, WrongAttempt: row.WrongAttempt,
		ResultID: row.ResultID, AuditAttempt: row.AuditAttempt, DescID: row.DescriptionID, PinnedSpec: row.PinnedSpec,
		ChangesID: row.ChangesID, Base: row.Base, Stub: row.Stub, Parent: row.ParentID, Depth: row.Depth}
	s := &p.Snap
	s.State, s.Left, s.Lost, s.Unread, s.CheckOnly, s.Unchecked = m.State(row.State), m.State(row.LeftState), row.Lost, row.Unread, row.CheckOnly, set.Unchecked
	s.Failed = map[m.Role]int{}
	for r, n := range row.Failed {
		s.Failed[m.Role(r)] = n
	}
	s.Have.PlanOK, s.Have.TestsOK, s.Have.AuditOK = row.PlanOK, row.TestsOK, row.AuditOK
	s.Have.JudgesOK = append([]int{}, row.JudgesOK...)
	s.Have.Replied, s.Have.Signed, s.Alone = row.Replied, row.Signed, row.Alone
	if s.Blocked, p.Finishing, err = store.Waits(tx, id); err != nil {
		return nil, err
	}
	s.Have.Plan, s.Have.Tests, s.Have.Wrong = p.PlanID != nil, p.TestsAttempt != nil, p.WrongAttempt != nil
	s.Have.Result, s.Have.Desc = p.ResultID != nil, p.DescID != nil
	s.Have.Audit, s.Have.Changes = p.AuditAttempt != nil, p.ChangesID != nil
	s.Late, s.Setup = p.Work != "toy", p.Kind == "setup"
	p.SpecID, s.Judged, err = store.LatestSpec(tx, id)
	if err != nil && !(p.Kind == "plan" && errors.Is(err, store.ErrNotFound)) {
		return nil, err
	}
	if s.Judged == nil {
		s.Judged = []int{}
	}
	live, err := store.LiveJobs(tx, id)
	if err != nil {
		return nil, err
	}
	s.Live = []m.JobKey{}
	for _, j := range live {
		s.Live = append(s.Live, m.JobKey{Duty: m.Duty(j.Duty), Slot: j.Slot})
	}
	if p.Kind == "plan" {
		s.Judged = nil
		// A repository may hold work that Balto has no record of, so it always counts as a change.
		if s.Change, err = store.HasWork(tx, p.ProjectID); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Change is an event together with what the database needs to record about it.
type Change struct {
	Event    m.Event
	Artifact int64  // the row a submission created
	Attempt  int64  // the attempt that caused it; 0 if the server did
	Outcome  string // how the attempt ended, if not "done"
	Reason   string // shown to the role that must put it right
	Detail   string // shown only to the operator
}

// Apply is the only place where a piece's state changes. The caller has read the piece with Lock, in the same transaction.
func Apply(tx *store.Tx, p *Piece, c Change, now time.Time) error {
	if c.Event.Kind == m.LandingPassed || c.Event.Kind == m.RecipeProved {
		problems, err := store.AcceptProblems(tx, p.ID)
		if err != nil {
			return err
		}
		if len(problems) > 0 {
			c.Event.Kind = m.LandingRefused
			c.Reason = "the final check failed: " + strings.Join(problems, "; ")
			slog.Error("refused to accept a piece that reached the end", "piece", p.ID, "problems", problems)
		}
	}
	from, ran := p.Snap.State, m.WantRun(p.Snap)
	d, err := m.Next(p.Snap, c.Event)
	if err != nil {
		return err
	}
	do := func(f func() error) {
		if err == nil {
			err = f()
		}
	}
	end := func(j m.JobKey, status, outcome, reason string) {
		do(func() error { return store.EndJob(tx, p.ID, string(j.Duty), j.Slot, status, outcome, reason, now) })
	}

	if j := d.Ended; j != nil {
		switch {
		case c.Event.Kind == m.JobFailed || c.Event.Kind == m.JobLost:
			end(*j, "failed", c.Outcome, c.Reason)
		case c.Attempt == 0:
			end(*j, "cancelled", "cancelled", c.Reason)
		default:
			end(*j, "done", "done", "")
		}
	}
	if j := d.Requeue; j != nil && err == nil {
		err = requeue(tx, p.ID, *j, c.Outcome, c.Reason, "", true, now)
	}
	for _, j := range d.Cancel {
		end(j, "cancelled", "cancelled", "no longer needed")
	}
	for _, j := range d.Create {
		do(func() error {
			return store.Add(tx, &store.Job{PieceID: p.ID, Duty: string(j.Duty), Slot: j.Slot, Status: "ready", CreatedAt: now, ReadyAt: now})
		})
	}

	a, h := d.After, d.After.Have
	set := func(col **int64, have bool, kind m.Kind, id int64) {
		if c.Event.Kind == kind {
			*col = &id
		}
		if !have {
			*col = nil
		}
	}
	set(&p.PlanID, h.Plan, m.PlanSubmitted, c.Artifact)
	set(&p.TestsAttempt, h.Tests, m.TestsSubmitted, c.Attempt)
	set(&p.WrongAttempt, h.Wrong, m.WrongSubmitted, c.Attempt)
	set(&p.ResultID, h.Result, m.ResultSubmitted, c.Artifact)
	set(&p.ResultID, h.Result, m.RecipeSubmitted, c.Artifact)
	set(&p.DescID, h.Desc, m.DescSubmitted, c.Artifact)
	set(&p.AuditAttempt, h.Audit, m.AuditSubmitted, c.Attempt)
	set(&p.ChangesID, h.Changes, m.ChangesSubmitted, c.Artifact)
	if h.AuditOK && p.AuditAttempt == nil {
		p.AuditAttempt = &c.Attempt // an audit that had no tests to check
	}
	if c.Event.Kind == m.SpecChanged || (c.Event.Kind == m.Conflict && c.Event.NeedPlan) {
		// Every piece of work so far was made for something else.
		p.PlanID, p.TestsAttempt, p.WrongAttempt, p.ResultID, p.DescID, p.AuditAttempt = nil, nil, nil, nil, nil, nil
	}
	failed := store.Map[int]{}
	for r, n := range a.Failed {
		failed[string(r)] = n
	}
	do(func() error {
		return store.Set[store.Piece](tx, p.ID, store.Fields{"state": string(a.State), "left_state": string(a.Left), "failed": failed,
			"lost": a.Lost, "plan_id": p.PlanID, "plan_ok": h.PlanOK, "tests_attempt": p.TestsAttempt, "wrong_attempt": p.WrongAttempt,
			"result_id": p.ResultID, "audit_ok": h.AuditOK, "judges_ok": store.List[int](h.JudgesOK), "description_id": p.DescID,
			"tests_ok": h.TestsOK, "audit_attempt": p.AuditAttempt, "replied": h.Replied, "signed": h.Signed, "pinned_spec": p.PinnedSpec,
			"changes_id": p.ChangesID, "base": p.Base, "stub": p.Stub, "unread": a.Unread})
	})
	if a.State == m.HandedOff || a.State == m.Withdrawn {
		do(func() error {
			_, err := store.SetWhere[store.Conversation](tx, store.Where{"piece_id": p.ID}, store.Fields{"closed": true})
			return err
		})
	}
	var by *int64
	if c.Attempt != 0 {
		by = &c.Attempt
	}
	do(func() error {
		return store.Add(tx, &store.Transition{PieceID: p.ID, At: now, Event: string(c.Event.Kind), FromState: string(from), ToState: string(a.State),
			Charged: string(d.Charge), AttemptID: by, Reason: c.Reason, Detail: c.Detail})
	})

	if from != a.State {
		do(func() error {
			_, err := store.SetWhere[store.TestRun](tx, store.Where{"piece_id": p.ID, "status": []string{"queued", "running"}},
				store.Fields{"status": "cancelled", "ended_at": now})
			return err
		})
	}
	if purpose := m.WantRun(a); purpose != ran || from != a.State {
		if purpose != "" {
			do(func() error {
				if p.ResultID == nil {
					return fmt.Errorf("piece %d needs a %s run, but has no result", p.ID, purpose)
				}
				return store.Add(tx, &store.TestRun{PieceID: p.ID, Purpose: purpose, ResultID: *p.ResultID, TestsAttempt: p.TestsAttempt,
					Status: "queued", CreatedAt: now})
			})
		}
	}
	p.Snap = a
	if a.State == m.Accepted && err == nil {
		if p.Kind == "setup" && a.CheckOnly {
			// Only the code was checked: the project's recipe stays as it is.
			var j *store.Project
			if j, err = store.Get[store.Project](tx, p.ProjectID); err == nil && j.RecipeID == nil {
				err = fmt.Errorf("piece %d only checked the code, but the project has no proved recipe", p.ID)
			}
		} else if p.Kind == "setup" {
			// From now on, everything in the project is built and tested this way.
			do(func() error { return store.KeepRecipe(tx, p.ProjectID, *p.ResultID, p.Base) })
		} else {
			err = writeFacts(tx, p)
		}
		if err == nil {
			err = wake(tx, p, now)
		}
		if p.Kind == "goal" {
			do(func() error {
				return store.Set[store.Run](tx, p.RunID, store.Fields{"status": "finished", "finished_at": now})
			})
		}
	}
	return err
}

// wake starts what waited for a piece that has just been accepted: the pieces that
// come after it, and its parent once all of its pieces are accepted. Only one
// transaction writes at a time, so no two pieces of one run are accepted at once.
func wake(tx *store.Tx, p *Piece, now time.Time) error {
	next, err := store.Find[store.PieceAfter](tx, store.Where{"after_id": p.ID}, "piece_id")
	if err != nil {
		return err
	}
	for _, n := range next {
		q, err := Lock(tx, n.PieceID)
		if err != nil {
			return err
		}
		if q.Snap.State != m.Designing || q.Snap.Blocked || len(q.Snap.Live) > 0 || q.Snap.Have.Plan {
			continue
		}
		if err := Apply(tx, q, Change{Event: m.Event{Kind: m.Unblocked}, Reason: fmt.Sprintf("piece %d is accepted", p.ID)}, now); err != nil {
			return err
		}
	}
	if p.Parent == nil {
		return nil
	}
	all, err := store.AllPiecesDone(tx, *p.Parent)
	if err != nil || !all {
		return err
	}
	parent, err := Lock(tx, *p.Parent)
	if err != nil || parent.Snap.State != m.Waiting {
		return err
	}
	return Apply(tx, parent, Change{Event: m.Event{Kind: m.PiecesAccepted}, Reason: "every one of its pieces is accepted"}, now)
}

// requeue ends a job's attempt and offers the job again, later each time if delay is set.
func requeue(tx *store.Tx, piece int64, j m.JobKey, outcome, reason, avoid string, delay bool, now time.Time) error {
	return store.Requeue(tx, piece, string(j.Duty), j.Slot, outcome, reason, avoid, now, func(before int) time.Time {
		if !delay {
			return now
		}
		return now.Add(min(FirstDelay<<min(max(before-1, 0), 20), MaxDelay))
	})
}

// Release offers a job again without using an attempt. avoid names a model that should not get it next.
func Release(tx *store.Tx, p *Piece, j m.JobKey, outcome, reason, avoid string, delay bool, now time.Time) error {
	return requeue(tx, p.ID, j, outcome, reason, avoid, delay, now)
}

// AcceptProblems reads the stored evidence for a piece afresh and lists what is
// missing. It ignores the piece's state and flags, so that a mistake in the
// state machine cannot get anything accepted.
func AcceptProblems(tx *store.Tx, piece int64) ([]string, error) {
	return store.AcceptProblems(tx, piece)
}

// Facts are what the server itself adds to a description.
type Facts struct {
	Interface    string        `json:"interface"`
	Requirements []Requirement `json:"requirements"`
	Independence []Check       `json:"independence"`
	NotTested    []string      `json:"not_tested"`
}

type Requirement struct {
	Number int    `json:"number"`
	Text   string `json:"text"`
	How    string `json:"how_checked"`
}

type Check struct {
	Duty  string `json:"duty"`
	Level int    `json:"level"`
}

func writeFacts(tx *store.Tx, p *Piece) error {
	var f Facts
	if p.PlanID == nil || p.DescID == nil {
		return fmt.Errorf("piece %d is accepted without a plan or a description", p.ID)
	}
	plan, err := store.Get[store.Plan](tx, *p.PlanID)
	if err != nil {
		return err
	}
	f.Interface = plan.Interface
	reqs, err := store.TestsByRequirement(tx, p.ID, p.SpecID)
	if err != nil {
		return err
	}
	for _, q := range reqs {
		r := Requirement{Number: q.Number, Text: q.Text, How: fmt.Sprintf("%d QA tests and %d auditor tests", q.QA, q.Auditor)}
		if q.Judged {
			r.How = "judged by two auditors"
			f.NotTested = append(f.NotTested, fmt.Sprintf("requirement %d was judged, not tested", r.Number))
		}
		f.Requirements = append(f.Requirements, r)
	}
	checks, err := store.PassedChecks(tx, p.ID, p.PlanID, p.ResultID, p.DescID)
	if err != nil {
		return err
	}
	f.Independence = []Check{}
	for _, v := range checks {
		f.Independence = append(f.Independence, Check{Duty: v.Duty, Level: v.Independence})
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return store.Set[store.Description](tx, *p.DescID, store.Fields{"facts": string(b)})
}
