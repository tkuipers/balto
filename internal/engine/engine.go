// Package engine applies the state machine's decisions to the database.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	m "balto/internal/machine"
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

// Lock locks a piece for a change and loads it. whole also locks its project
// and run against every other change; accepting work needs that. Locks are
// always taken in the order project, run, piece, job.
func Lock(ctx context.Context, tx pgx.Tx, id int64, whole bool) (*Piece, error) {
	p := &Piece{ID: id}
	err := tx.QueryRow(ctx, `select r.id, r.project_id, j.kind, j.kind <> 'toy' and not (j.trusted <> '' and j.trusted = j.seen)
		from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id where p.id = $1`, id).
		Scan(&p.RunID, &p.ProjectID, &p.Work, &p.Snap.Unchecked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	strength := "share"
	if whole {
		strength = "no key update"
		if _, err := tx.Exec(ctx, "select 1 from projects where id = $1 for no key update", p.ProjectID); err != nil {
			return nil, err
		}
	}
	if err := tx.QueryRow(ctx, "select status from runs where id = $1 for "+strength, p.RunID).Scan(&p.RunStatus); err != nil {
		return nil, err
	}
	s := &p.Snap
	if err := tx.QueryRow(ctx, `select kind, state, left_state, guidance, failed, lost, plan_id, plan_ok, tests_attempt, tests_ok,
			wrong_attempt, result_id, audit_attempt, audit_ok, judges_ok, description_id, replied, signed, pinned_spec, changes_id, base, stub, unread,
			parent_id, depth, check_only
		from pieces where id = $1 for no key update`, id).
		Scan(&p.Kind, &s.State, &s.Left, &p.Guidance, &s.Failed, &s.Lost, &p.PlanID, &s.Have.PlanOK, &p.TestsAttempt, &s.Have.TestsOK,
			&p.WrongAttempt, &p.ResultID, &p.AuditAttempt, &s.Have.AuditOK, &s.Have.JudgesOK, &p.DescID,
			&s.Have.Replied, &s.Have.Signed, &p.PinnedSpec, &p.ChangesID, &p.Base, &p.Stub, &s.Unread,
			&p.Parent, &p.Depth, &s.CheckOnly); err != nil {
		return nil, err
	}
	// The rest is asked in one trip to the database.
	rest := &pgx.Batch{}
	rest.Queue(`select exists (select from piece_after a join pieces b on b.id = a.after_id where a.piece_id = $1 and b.state <> 'accepted'),
			exists (select from pieces where parent_id = $1 and state <> 'withdrawn')`, id)
	rest.Queue(`select s.id, coalesce((select array_agg(number order by number) from requirements
			where spec_id = s.id and judged), '{}')
		from specs s where piece_id = $1 order by version desc limit 1`, id)
	rest.Queue(`select duty, slot from jobs where piece_id = $1 and status in ('ready', 'leased')
		order by id for no key update`, id)
	answers := tx.SendBatch(ctx, rest)
	defer answers.Close()
	if err := answers.QueryRow().Scan(&s.Blocked, &p.Finishing); err != nil {
		return nil, err
	}
	s.Have.Plan, s.Have.Tests, s.Have.Wrong = p.PlanID != nil, p.TestsAttempt != nil, p.WrongAttempt != nil
	s.Have.Result, s.Have.Desc = p.ResultID != nil, p.DescID != nil
	s.Have.Audit, s.Have.Changes = p.AuditAttempt != nil, p.ChangesID != nil
	s.Late, s.Setup = p.Work != "toy", p.Kind == "setup"
	if err := answers.QueryRow().Scan(&p.SpecID, &s.Judged); err != nil && !(p.Kind == "plan" && errors.Is(err, pgx.ErrNoRows)) {
		return nil, err
	}
	rows, err := answers.Query()
	if err != nil {
		return nil, err
	}
	if s.Live, err = pgx.CollectRows(rows, pgx.RowToStructByPos[m.JobKey]); err != nil {
		return nil, err
	}
	if err := answers.Close(); err != nil {
		return nil, err
	}
	if p.Kind == "plan" {
		s.Judged = nil
		// A repository may hold work that Balto has no record of, so it always counts as a change.
		if err := tx.QueryRow(ctx, `select exists (select from projects where id = $1 and kind <> 'toy') or exists (select from pieces o
			join runs r on r.id = o.run_id where r.project_id = $1 and o.kind = 'goal' and o.state <> 'withdrawn')`, p.ProjectID).Scan(&s.Change); err != nil {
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

// Apply is the only place where a piece's state changes. The caller holds the locks from Lock.
func Apply(ctx context.Context, tx pgx.Tx, p *Piece, c Change, now time.Time) error {
	if c.Event.Kind == m.LandingPassed || c.Event.Kind == m.RecipeProved {
		problems, err := AcceptProblems(ctx, tx, p.ID)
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
	exec := func(sql string, args ...any) {
		if err == nil {
			_, err = tx.Exec(ctx, sql, args...)
		}
	}
	end := func(j m.JobKey, status, outcome, reason string) {
		exec(`update attempts set ended_at = $1, outcome = $2, reason = $3 where ended_at is null and job_id =
			(select id from jobs where piece_id = $4 and duty = $5 and slot = $6 and status in ('ready', 'leased'))`,
			now, outcome, reason, p.ID, j.Duty, j.Slot)
		exec(`update jobs set status = $1 where piece_id = $2 and duty = $3 and slot = $4 and status in ('ready', 'leased')`,
			status, p.ID, j.Duty, j.Slot)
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
		err = requeue(ctx, tx, p.ID, *j, c.Outcome, c.Reason, "", true, now)
	}
	for _, j := range d.Cancel {
		end(j, "cancelled", "cancelled", "no longer needed")
	}
	for _, j := range d.Create {
		exec("insert into jobs (piece_id, duty, slot, created_at, ready_at) values ($1, $2, $3, $4, $4)", p.ID, j.Duty, j.Slot, now)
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
	if h.JudgesOK == nil {
		h.JudgesOK = []int{}
	}
	exec(`update pieces set state = $2, left_state = $3, failed = $4, lost = $5, plan_id = $6, plan_ok = $7, tests_attempt = $8,
			wrong_attempt = $9, result_id = $10, audit_ok = $11, judges_ok = $12, description_id = $13, tests_ok = $14,
			audit_attempt = $15, replied = $16, signed = $17, pinned_spec = $18, changes_id = $19,
			base = $20, stub = $21, unread = $22 where id = $1`,
		p.ID, a.State, a.Left, a.Failed, a.Lost, p.PlanID, h.PlanOK, p.TestsAttempt,
		p.WrongAttempt, p.ResultID, h.AuditOK, h.JudgesOK, p.DescID, h.TestsOK,
		p.AuditAttempt, h.Replied, h.Signed, p.PinnedSpec, p.ChangesID, p.Base, p.Stub, a.Unread)
	if a.State == m.HandedOff || a.State == m.Withdrawn {
		exec("update conversations set closed = true where piece_id = $1", p.ID)
	}
	var by *int64
	if c.Attempt != 0 {
		by = &c.Attempt
	}
	exec(`insert into transitions (piece_id, at, event, from_state, to_state, charged, attempt_id, reason, detail)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, p.ID, now, c.Event.Kind, from, a.State, d.Charge, by, c.Reason, c.Detail)

	if from != a.State {
		exec(`update test_runs set status = 'cancelled', ended_at = $2 where piece_id = $1 and status in ('queued', 'running')`, p.ID, now)
	}
	if purpose := m.WantRun(a); purpose != ran || from != a.State {
		if purpose != "" {
			exec(`insert into test_runs (piece_id, purpose, result_id, tests_attempt, created_at) values ($1, $2, $3, $4, $5)`,
				p.ID, purpose, p.ResultID, p.TestsAttempt, now)
		}
	}
	p.Snap = a
	if a.State == m.Accepted && err == nil {
		if p.Kind == "setup" && a.CheckOnly {
			// Only the code was checked: the project's recipe stays as it is.
			var kept bool
			if err == nil {
				err = tx.QueryRow(ctx, "select recipe_id is not null from projects where id = $1", p.ProjectID).Scan(&kept)
			}
			if err == nil && !kept {
				err = fmt.Errorf("piece %d only checked the code, but the project has no proved recipe", p.ID)
			}
		} else if p.Kind == "setup" {
			// From now on, everything in the project is built and tested this way.
			exec("update projects set recipe_id = $2, recipe_base = $3, recipe_version = recipe_version + 1 where id = $1", p.ProjectID, p.ResultID, p.Base)
		} else {
			err = writeFacts(ctx, tx, p)
		}
		if err == nil {
			err = wake(ctx, tx, p, now)
		}
		if p.Kind == "goal" {
			exec("update runs set status = 'finished', finished_at = $2 where id = $1", p.RunID, now)
		}
	}
	return err
}

// wake starts what waited for a piece that has just been accepted: the pieces that
// come after it, and its parent once all of its pieces are accepted. Accepting
// locks the project, so no two pieces of one run are accepted at the same time.
func wake(ctx context.Context, tx pgx.Tx, p *Piece, now time.Time) error {
	rows, err := tx.Query(ctx, "select piece_id from piece_after where after_id = $1 order by piece_id", p.ID)
	if err != nil {
		return err
	}
	next, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range next {
		q, err := Lock(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if q.Snap.State != m.Designing || q.Snap.Blocked || len(q.Snap.Live) > 0 || q.Snap.Have.Plan {
			continue
		}
		if err := Apply(ctx, tx, q, Change{Event: m.Event{Kind: m.Unblocked}, Reason: fmt.Sprintf("piece %d is accepted", p.ID)}, now); err != nil {
			return err
		}
	}
	if p.Parent == nil {
		return nil
	}
	var all bool
	if err := tx.QueryRow(ctx, "select not exists (select from pieces where parent_id = $1 and state not in ('accepted', 'withdrawn'))", *p.Parent).Scan(&all); err != nil || !all {
		return err
	}
	parent, err := Lock(ctx, tx, *p.Parent, false)
	if err != nil || parent.Snap.State != m.Waiting {
		return err
	}
	return Apply(ctx, tx, parent, Change{Event: m.Event{Kind: m.PiecesAccepted}, Reason: "every one of its pieces is accepted"}, now)
}

// requeue ends a job's attempt and offers the job again, later each time if delay is set.
func requeue(ctx context.Context, tx pgx.Tx, piece int64, j m.JobKey, outcome, reason, avoid string, delay bool, now time.Time) error {
	var job int64
	if err := tx.QueryRow(ctx, `select id from jobs where piece_id = $1 and duty = $2 and slot = $3 and status in ('ready', 'leased')`,
		piece, j.Duty, j.Slot).Scan(&job); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "update attempts set ended_at = $2, outcome = $3, reason = $4 where job_id = $1 and ended_at is null",
		job, now, outcome, reason); err != nil {
		return err
	}
	ready := now
	if delay {
		var before int
		if err := tx.QueryRow(ctx, "select count(*) from attempts where job_id = $1 and outcome in ('lost', 'outage')", job).Scan(&before); err != nil {
			return err
		}
		ready = now.Add(min(FirstDelay<<min(max(before-1, 0), 20), MaxDelay))
	}
	_, err := tx.Exec(ctx, "update jobs set status = 'ready', ready_at = $2, avoid = $3 where id = $1", job, ready, avoid)
	return err
}

// Release offers a job again without using an attempt. avoid names a model that should not get it next.
func Release(ctx context.Context, tx pgx.Tx, p *Piece, j m.JobKey, outcome, reason, avoid string, delay bool, now time.Time) error {
	return requeue(ctx, tx, p.ID, j, outcome, reason, avoid, delay, now)
}

// ActiveTests selects the tests that count for piece $1: QA's current ones, and
// every auditor test that gives steady results. All of them must have passed the
// check that they ask only for what the spec says.
const ActiveTests = `select t.* from tests t join pieces p on p.id = t.piece_id
	where t.piece_id = $1 and t.fair and (t.attempt_id = p.tests_attempt or t.valid)`

// AcceptProblems reads the stored evidence for a piece afresh and lists what is
// missing. It ignores the piece's state and flags, so that a mistake in the
// state machine cannot get anything accepted.
func AcceptProblems(ctx context.Context, tx pgx.Tx, piece int64) ([]string, error) {
	var setup bool
	if err := tx.QueryRow(ctx, "select kind = 'setup' from pieces where id = $1", piece).Scan(&setup); err != nil {
		return nil, err
	}
	checks := []struct{ problem, sql string }{
		{"there is no current result", `select not exists (select from pieces p join results r on r.id = p.result_id and r.piece_id = p.id where p.id = $1)`},
		{"the plan was not approved", `select not exists (select from pieces p join verdicts v on v.plan_id = p.plan_id and v.duty = 'plan_review' and v.passed where p.id = $1)`},
		{"a requirement has no test", `select exists (select from requirements q where not q.judged
			and q.spec_id = (select id from specs where piece_id = $1 order by version desc limit 1)
			and not exists (select from (` + ActiveTests + `) t where t.requirement = q.number))`},
		{"the tests were not tested against wrong answers", `select not exists (select from pieces p join runs u on u.id = p.run_id join projects j on j.id = u.project_id
			join test_runs r on r.piece_id = p.id and r.purpose = case j.kind when 'toy' then 'testing' else 'breaking' end and r.status = 'passed' and r.result_id = p.result_id and r.tests_attempt = p.tests_attempt where p.id = $1)`},
		{"a test has not passed on this result", `select exists (select from (` + ActiveTests + `) t where not exists (
			select from test_results o join test_runs r on r.id = o.run_id join pieces p on p.id = r.piece_id
			where o.test_id = t.id and o.passed and r.purpose = 'landing' and r.status = 'passed' and r.result_id = p.result_id))`},
		{"a judged requirement lacks two passing judges", `select exists (select from requirements q where q.judged
			and q.spec_id = (select id from specs where piece_id = $1 order by version desc limit 1)
			and 2 > (select count(distinct v.slot) from verdicts v join pieces p on p.id = v.piece_id
				where p.id = $1 and v.duty = 'judge' and v.passed and v.result_id = p.result_id and v.slot / 2 = q.number))`},
		{"the audit did not pass on this result", `select not exists (select from pieces p join verdicts v on v.piece_id = p.id
			and v.duty = 'audit' and v.passed and v.result_id = p.result_id where p.id = $1)`},
		{"the audit's own tests were not checked", `select exists (select from tests t join pieces p on p.id = t.piece_id and t.attempt_id = p.audit_attempt
			where p.id = $1 and t.valid and t.fair is null)`},
		{"a test is waiting for a ruling", `select exists (select from tests where piece_id = $1 and questioned)`},
		{"the description was not checked", `select not exists (select from pieces p join descriptions d on d.id = p.description_id and d.result_id = p.result_id
			join verdicts v on v.description_id = d.id and v.duty = 'check_description' and v.passed where p.id = $1)`},
		{"an objection is open", `select exists (select from objections where piece_id = $1 and closed_by is null)`},
		{"the run was cancelled", `select r.status = 'cancelled' from runs r join pieces p on p.run_id = r.id where p.id = $1`},
		{"a piece of it is not accepted", `select exists (select from pieces where parent_id = $1 and state not in ('accepted', 'withdrawn'))`},
		{"a piece that it comes after is not accepted", `select exists (select from piece_after a join pieces b on b.id = a.after_id where a.piece_id = $1 and b.state <> 'accepted')`},
		{"the project has no proved recipe", `select j.kind <> 'toy' and j.recipe_id is null from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id where p.id = $1`},
	}
	if setup {
		checks = []struct{ problem, sql string }{
			{"there is no current recipe", `select not exists (select from pieces p join results r on r.id = p.result_id and r.piece_id = p.id where p.id = $1)`},
			{"the server has not proved the recipe", `select not exists (select from pieces p join test_runs r on r.piece_id = p.id and r.purpose = 'proving'
				and r.status = 'passed' and r.result_id = p.result_id where p.id = $1)`},
			{"the run was cancelled", `select r.status = 'cancelled' from runs r join pieces p on p.run_id = r.id where p.id = $1`},
		}
	}
	var found []string
	for _, c := range checks {
		var bad bool
		if err := tx.QueryRow(ctx, c.sql, piece).Scan(&bad); err != nil {
			return nil, fmt.Errorf("checking whether %s: %w", c.problem, err)
		}
		if bad {
			found = append(found, c.problem)
		}
	}
	return found, nil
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

func writeFacts(ctx context.Context, tx pgx.Tx, p *Piece) error {
	var f Facts
	if err := tx.QueryRow(ctx, "select interface from plans where id = $1", p.PlanID).Scan(&f.Interface); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `select q.number, q.text, q.judged,
			(select count(*) from (`+ActiveTests+`) t where t.requirement = q.number and t.kind in ('example', 'hidden')),
			(select count(*) from (`+ActiveTests+`) t where t.requirement = q.number and t.kind in ('blind', 'targeted'))
		from requirements q where q.spec_id = $2 order by q.number`, p.ID, p.SpecID)
	if err != nil {
		return err
	}
	var r Requirement
	var judged bool
	var qa, auditor int
	if _, err := pgx.ForEachRow(rows, []any{&r.Number, &r.Text, &judged, &qa, &auditor}, func() error {
		r.How = fmt.Sprintf("%d QA tests and %d auditor tests", qa, auditor)
		if judged {
			r.How = "judged by two auditors"
			f.NotTested = append(f.NotTested, fmt.Sprintf("requirement %d was judged, not tested", r.Number))
		}
		f.Requirements = append(f.Requirements, r)
		return nil
	}); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `select duty, independence from verdicts where piece_id = $1 and passed
		and (plan_id = $2 or result_id = $3 or description_id = $4) order by id`, p.ID, p.PlanID, p.ResultID, p.DescID)
	if err != nil {
		return err
	}
	if f.Independence, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Check]); err != nil {
		return err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "update descriptions set facts = $2 where id = $1", p.DescID, b)
	return err
}
