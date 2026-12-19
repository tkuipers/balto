package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	m "balto/internal/machine"
)

// Desks are the places where work waits for an agent, in the order work passes them.
var Desks = []struct {
	Name   string
	Duties []m.Duty
}{
	{"planner", []m.Duty{m.Plan}},
	{"spec auditor", []m.Duty{m.CheckSpec, m.CheckChanges}},
	{"analyst", []m.Duty{m.Analyse}},
	{"architect", []m.Duty{m.Setup, m.Design}}, // setup: how the project is built and tested
	{"plan reviewer", []m.Duty{m.PlanReview}},
	{"builder", []m.Duty{m.Build}},
	{"test writer", []m.Duty{m.Tests}},
	{"test checker", []m.Duty{m.CheckTests}},
	{"breaker", []m.Duty{m.WrongAnswers}},
	{"auditor", []m.Duty{m.Audit, m.Vet}}, // vet: is the project's code safe to work on?
	{"judge", []m.Duty{m.Judge, m.Ruling}},
	{"writer", []m.Duty{m.Describe, m.CheckDescription}},
}

func deskOf(d m.Duty) string {
	for _, k := range Desks {
		if slices.Contains(k.Duties, d) {
			return k.Name
		}
	}
	return string(d)
}

type (
	// Working is an agent at work.
	Working struct {
		Attempt int64     `json:"attempt"`
		Piece   int64     `json:"piece"`
		Project string    `json:"project"`
		Title   string    `json:"title"`
		Duty    m.Duty    `json:"duty"`
		Doing   string    `json:"doing"`
		Model   string    `json:"model"`
		Since   time.Time `json:"since"`
	}
	// Queued is a job that no agent has started on.
	Queued struct {
		Desk    string    `json:"desk"`
		Duty    m.Duty    `json:"duty"`
		Piece   int64     `json:"piece"`
		Project string    `json:"project"`
		Title   string    `json:"title"`
		Since   time.Time `json:"since"`
		Why     string    `json:"why,omitempty"` // what holds it up, besides the agents being busy
	}
	DeskLine struct {
		Name    string    `json:"name"`
		Working []Working `json:"working"`
		Waiting int       `json:"waiting"`
		Done    int       `json:"done_today"`
	}
	// Testing is a test run by the server itself.
	Testing struct {
		Piece   int64     `json:"piece"`
		Title   string    `json:"title"`
		Purpose string    `json:"purpose"`
		Running bool      `json:"running"`
		Project string    `json:"project"`
		Since   time.Time `json:"since"`
	}
	WorkerNow struct {
		Name   string             `json:"name"`
		Live   bool               `json:"live"`
		Paused string             `json:"paused,omitempty"`
		Until  *time.Time         `json:"paused_until,omitempty"`
		Used   map[string]float64 `json:"used"`
		Busy   int                `json:"busy"`
		Free   int                `json:"free"`
	}
	// RunLine is a run in progress.
	RunLine struct {
		ID    int64  `json:"id"`
		Title string `json:"title"`
	}
	ProjectLine struct {
		Name     string    `json:"name"`
		Repo     string    `json:"repo,omitempty"`
		Open     int       `json:"open"`               // pieces being worked on
		Accepted int       `json:"accepted"`           // pieces that are done
		Planning string    `json:"planning,omitempty"` // the state of its open conversation
		Runs     []RunLine `json:"runs"`               // in progress
	}
	// Overview is the whole swarm at a glance.
	Overview struct {
		Now       time.Time     `json:"now"`
		Desks     []DeskLine    `json:"desks"`
		Queue     []Queued      `json:"queue"` // in the order they will be offered
		Testing   []Testing     `json:"testing"`
		Needs     []Need        `json:"needs"`
		Workers   []WorkerNow   `json:"workers"`
		Projects  []ProjectLine `json:"projects"`
		Landed    int           `json:"landed_today"`
		SentBack  int           `json:"sent_back_today"`
		Stuck     int           `json:"stuck"`
		UserActed *time.Time    `json:"user_last_acted,omitempty"`
	}
)

// titled is SQL for the title of piece p.
const titled = "coalesce((select title from specs where piece_id = p.id order by version desc limit 1), 'a new spec')"

func (s *Server) midnight() time.Time {
	y, mo, d := s.now().Local().Date()
	return time.Date(y, mo, d, 0, 0, 0, 0, time.Local)
}

func working(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]Working, error) {
	rows, err := tx.Query(ctx, "select a.id, p.id, w.name, "+titled+`, a.duty, a.doing, a.model, a.started_at from attempts a join pieces p on p.id = a.piece_id
		join runs r on r.id = p.run_id join projects w on w.id = r.project_id where a.ended_at is null and `+where+" order by a.id", args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Working])
}

func (s *Server) queue(ctx context.Context, tx pgx.Tx) ([]Queued, error) {
	// The order is the one in Claim.
	rows, err := tx.Query(ctx, "with able as (select c.kind, c.duty, v.paused from worker_can c join workers v on v.id = c.worker_id where not v.revoked and v.last_seen > $2) "+
		"select '', j.duty, p.id, w.name, "+titled+`, j.created_at,
			case when r.status = 'paused' then 'paused'
				when j.duty <> 'vet' and not `+checked+` then 'until its code is checked'
				when p.kind <> 'plan' and r.max_attempts <= (select count(*) from attempts a join pieces g on g.id = a.piece_id where g.run_id = r.id and g.kind <> 'plan') then 'at its limit'
				when project_room(w.id) <= 0 then 'over budget'
				when j.ready_at > $1 then 'tries again soon'
				when exists (select from able v where v.kind = w.kind and v.duty in ('', j.duty) and v.paused = '') then ''
				when exists (select from able v where v.kind = w.kind and v.duty in ('', j.duty)) then 'resting'
				else 'no worker can do it' end
		from jobs j join pieces p on p.id = j.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		where j.status = 'ready'
		order by p.kind = 'plan' desc, j.duty in ('plan_review', 'check_tests', 'ruling', 'audit', 'judge', 'check_description') desc, j.ready_at, j.id`, s.now(), s.now().Add(-s.cfg.Silence))
	if err != nil {
		return nil, err
	}
	q, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Queued])
	if err != nil {
		return nil, err
	}
	// A piece that waits for others has no job yet.
	rows, err = tx.Query(ctx, "select '', 'design', p.id, w.name, "+titled+`, p.created_at, 'after ' || string_agg(b.id::text, ', ' order by b.id)
		from pieces p join piece_after a on a.piece_id = p.id join pieces b on b.id = a.after_id and b.state <> 'accepted'
		join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		where p.state = 'designing' and r.status in ('active', 'paused') group by p.id, w.name order by p.id`)
	if err != nil {
		return nil, err
	}
	after, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Queued])
	q = append(q, after...)
	for i := range q {
		q[i].Desk = deskOf(q[i].Duty)
	}
	return q, err
}

func (s *Server) Overview(ctx context.Context) (o Overview, err error) {
	if o.Needs, err = s.Needs(ctx); err != nil {
		return
	}
	needs := o.Needs
	err = s.db.Tx(ctx, "overview", func(tx pgx.Tx) error {
		o = Overview{Now: s.now(), Needs: needs, Desks: make([]DeskLine, len(Desks))}
		for i, d := range Desks {
			o.Desks[i] = DeskLine{Name: d.Name, Working: []Working{}}
		}
		desk := func(d m.Duty) *DeskLine {
			name := deskOf(d)
			return &o.Desks[slices.IndexFunc(o.Desks, func(l DeskLine) bool { return l.Name == name })]
		}
		busy, err := working(ctx, tx, "true")
		if err != nil {
			return err
		}
		for _, w := range busy {
			d := desk(w.Duty)
			d.Working = append(d.Working, w)
		}
		if o.Queue, err = s.queue(ctx, tx); err != nil {
			return err
		}
		for _, q := range o.Queue {
			if !strings.HasPrefix(q.Why, "after ") {
				desk(q.Duty).Waiting++
			}
		}
		rows, err := tx.Query(ctx, "select duty, count(*) from attempts where outcome = 'done' and ended_at >= $1 group by duty", s.midnight())
		if err != nil {
			return err
		}
		var duty m.Duty
		var n int
		if _, err = pgx.ForEachRow(rows, []any{&duty, &n}, func() error { desk(duty).Done += n; return nil }); err != nil {
			return err
		}
		if rows, err = tx.Query(ctx, "select p.id, "+titled+", t.purpose, t.status = 'running', w.name, t.created_at from test_runs t join pieces p on p.id = t.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id where t.status in ('queued', 'running') order by t.id"); err != nil {
			return err
		}
		if o.Testing, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Testing]); err != nil {
			return err
		}
		if rows, err = tx.Query(ctx, `select name, coalesce(last_seen > $1, false), paused, paused_until, usage,
			(select count(*) from attempts where worker_id = w.id and ended_at is null), free from workers w where not revoked order by id`, s.now().Add(-s.cfg.Silence)); err != nil {
			return err
		}
		if o.Workers, err = pgx.CollectRows(rows, pgx.RowToStructByPos[WorkerNow]); err != nil {
			return err
		}
		if rows, err = tx.Query(ctx, `select w.name, w.repo,
			(select count(*) from pieces p join runs r on r.id = p.run_id where r.project_id = w.id and p.kind <> 'plan' and p.state not in ('accepted', 'withdrawn')),
			(select count(*) from pieces p join runs r on r.id = p.run_id where r.project_id = w.id and p.kind <> 'plan' and p.state = 'accepted'),
			coalesce((select p.state from conversations c join pieces p on p.id = c.piece_id where c.project_id = w.id and not c.closed), '')
			from projects w order by w.id`); err != nil {
			return err
		}
		if o.Projects, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (l ProjectLine, err error) {
			err = row.Scan(&l.Name, &l.Repo, &l.Open, &l.Accepted, &l.Planning)
			l.Runs = []RunLine{}
			return
		}); err != nil {
			return err
		}
		if rows, err = tx.Query(ctx, "select w.name, r.id, "+titled+` from runs r join projects w on w.id = r.project_id
			join pieces p on p.id = (select min(id) from pieces where run_id = r.id and kind = 'goal')
			where r.status in ('active', 'paused') and exists (select from pieces g where g.run_id = r.id and g.kind = 'goal' and g.state not in ('accepted', 'withdrawn')) order by r.id`); err != nil {
			return err
		}
		var project string
		var run RunLine
		if _, err = pgx.ForEachRow(rows, []any{&project, &run.ID, &run.Title}, func() error {
			for i := range o.Projects {
				if o.Projects[i].Name == project {
					o.Projects[i].Runs = append(o.Projects[i].Runs, run)
				}
			}
			return nil
		}); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `select (select count(*) from transitions where to_state = 'accepted' and from_state <> 'accepted' and at >= $1),
			(select count(*) from transitions where charged <> '' and at >= $1),
			(select count(*) from pieces where state = 'stuck'),
			(select max(at) from transitions where event in ('opened', 'spoke', 'spec_edited', 'spec_sent', 'signed_off', 'retried'))`, s.midnight()).
			Scan(&o.Landed, &o.SentBack, &o.Stuck, &o.UserActed)
	})
	return
}

type (
	// Finished is an agent's run that is over.
	Finished struct {
		Attempt int64     `json:"attempt"`
		Piece   int64     `json:"piece"`
		Title   string    `json:"title"`
		Outcome string    `json:"outcome"`
		Reason  string    `json:"reason,omitempty"`
		Ended   time.Time `json:"ended"`
		Redone  bool      `json:"redone"` // the same job was needed again later
	}
	DeskDetail struct {
		Name    string     `json:"name"`
		Working []Working  `json:"working"`
		Waiting []Queued   `json:"waiting"`
		Done    []Finished `json:"done"`   // the latest first
		Pieces  int        `json:"pieces"` // pieces this desk has worked on
		OneGo   int        `json:"one_go"` // those it worked on only once
		Usual   float64    `json:"usual_seconds"`
		Models  []string   `json:"models"`
	}
)

func (s *Server) Desk(ctx context.Context, name string) (d DeskDetail, err error) {
	var duties []string
	for _, k := range Desks {
		if k.Name == name {
			for _, x := range k.Duties {
				duties = append(duties, string(x))
			}
		}
	}
	if duties == nil {
		return d, refuse("not_found", "there is no desk called %q", name)
	}
	err = s.db.Tx(ctx, "desk", func(tx pgx.Tx) (err error) {
		d = DeskDetail{Name: name, Waiting: []Queued{}}
		if d.Working, err = working(ctx, tx, "a.duty = any($1)", duties); err != nil {
			return err
		}
		all, err := s.queue(ctx, tx)
		if err != nil {
			return err
		}
		for _, q := range all {
			if q.Desk == name {
				d.Waiting = append(d.Waiting, q)
			}
		}
		rows, err := tx.Query(ctx, "select a.id, p.id, "+titled+`, a.outcome, a.reason, a.ended_at,
				exists (select from attempts b join jobs k on k.id = b.job_id where b.piece_id = a.piece_id and b.duty = a.duty and k.slot = j.slot and b.id > a.id)
			from attempts a join jobs j on j.id = a.job_id join pieces p on p.id = a.piece_id where a.duty = any($1) and a.ended_at is not null order by a.ended_at desc, a.id desc limit 100`, duties)
		if err != nil {
			return err
		}
		if d.Done, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Finished]); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `with w as (select piece_id, max(n) n from (select a.piece_id, a.duty, j.slot, count(*) n from attempts a join jobs j on j.id = a.job_id
				where a.duty = any($1) and a.outcome in ('done', 'failed') group by 1, 2, 3) x group by 1)
			select (select count(*) from w), (select count(*) from w where n = 1),
			coalesce((select percentile_cont(0.5) within group (order by extract(epoch from ended_at - started_at)) from attempts where duty = any($1) and outcome = 'done'), 0)::float8,
			coalesce((select array_agg(distinct model) from (select model from attempts where duty = any($1) order by id desc limit 20) y), '{}')`, duties).
			Scan(&d.Pieces, &d.OneGo, &d.Usual, &d.Models)
	})
	return
}

type (
	// Step is one thing an agent did or said.
	Step struct {
		ID     int64     `json:"id"`
		At     time.Time `json:"at"`
		Kind   string    `json:"kind"` // did or said
		Text   string    `json:"text"`
		Failed bool      `json:"failed,omitempty"`
	}
	// AgentLog is an agent's run, as it happens.
	AgentLog struct {
		Attempt int64      `json:"attempt"`
		Piece   int64      `json:"piece"`
		Project string     `json:"project"`
		Title   string     `json:"title"`
		Duty    m.Duty     `json:"duty"`
		Desk    string     `json:"desk"`
		Model   string     `json:"model"`
		Started time.Time  `json:"started"`
		Ended   *time.Time `json:"ended,omitempty"`
		Outcome string     `json:"outcome,omitempty"`
		Reason  string     `json:"reason,omitempty"`
		Try     int        `json:"try"`
		Why     string     `json:"why,omitempty"` // why an earlier try was not good enough
		Steps   []Step     `json:"steps"`         // the latest, oldest first
	}
)

// maxSteps is how many of an agent's steps are shown (starting value).
const maxSteps = 400

func (s *Server) AgentLog(ctx context.Context, attempt int64) (l AgentLog, err error) {
	err = s.db.Tx(ctx, "agent log", func(tx pgx.Tx) error {
		l = AgentLog{}
		err := tx.QueryRow(ctx, "select a.id, p.id, w.name, "+titled+`, a.duty, a.model, a.started_at, a.ended_at, coalesce(a.outcome, ''), a.reason,
				1 + (select count(*) from attempts b join jobs k on k.id = b.job_id where b.piece_id = a.piece_id and b.duty = a.duty and k.slot = j.slot and b.id < a.id and b.outcome in ('done', 'failed'))
			from attempts a join jobs j on j.id = a.job_id join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id where a.id = $1`, attempt).
			Scan(&l.Attempt, &l.Piece, &l.Project, &l.Title, &l.Duty, &l.Model, &l.Started, &l.Ended, &l.Outcome, &l.Reason, &l.Try)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_found", "there is no agent run %d", attempt)
		} else if err != nil {
			return err
		}
		l.Desk = deskOf(l.Duty)
		if l.Try > 1 {
			err := tx.QueryRow(ctx, "select reason from transitions where piece_id = $1 and charged = $2 and at <= $3 and reason <> '' order by id desc limit 1", l.Piece, l.Duty.Role(), l.Started).Scan(&l.Why)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		rows, err := tx.Query(ctx, "select * from (select id, at, kind, text, failed from steps where attempt_id = $1 order by id desc limit $2) x order by id", attempt, maxSteps)
		if err != nil {
			return err
		}
		l.Steps, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Step])
		return err
	})
	return
}

type (
	ProofTest struct {
		Name   string `json:"name"`
		Source string `json:"source,omitempty"`
		Kind   string `json:"kind"`
		Passed *bool  `json:"passed,omitempty"` // nothing until it has been run on the current solution
	}
	// Proof is how far one requirement has been shown to hold.
	Proof struct {
		Number  int         `json:"number"`
		Text    string      `json:"text"`
		Judged  bool        `json:"judged"` // judged by reading, not tested
		Tests   []ProofTest `json:"tests"`
		Built   bool        `json:"built"`   // the current solution passes all of its tests
		Broken  bool        `json:"broken"`  // its tests noticed every planted bug
		Audited bool        `json:"audited"` // an auditor, or two judges, agree that it holds
	}
)

func proofs(ctx context.Context, tx pgx.Tx, p *engine.Piece, spec Spec) ([]Proof, error) {
	have := p.Snap.Have
	out := make([]Proof, len(spec.Requirements))
	at := map[int]*Proof{}
	for i, r := range spec.Requirements {
		out[i] = Proof{Number: r.Number, Text: r.Text, Judged: r.Judged, Tests: []ProofTest{}, Audited: have.AuditOK && !r.Judged}
		if r.Judged {
			out[i].Audited = slices.Contains(have.JudgesOK, m.JudgeSlots(r.Number)[0]) && slices.Contains(have.JudgesOK, m.JudgeSlots(r.Number)[1])
		}
		at[r.Number] = &out[i]
	}
	rows, err := tx.Query(ctx, `select t.requirement, t.kind, t.body,
			(select q.passed from test_results q join test_runs u on u.id = q.run_id where q.test_id = t.id and u.result_id = g.result_id order by q.run_id desc limit 1)
		from tests t join pieces g on g.id = t.piece_id
		where g.id = $1 and t.fair is not false and t.valid is not false and (t.attempt_id = g.tests_attempt or t.attempt_id = g.audit_attempt) order by t.id`, p.ID)
	if err != nil {
		return nil, err
	}
	var number int
	var kind string
	var body []byte
	var passed *bool
	if _, err = pgx.ForEachRow(rows, []any{&number, &kind, &body, &passed}, func() error {
		if r := at[number]; r != nil {
			t := ProofTest{Kind: kind}
			t.Name, t.Source = readable(body)
			if passed != nil {
				ok := *passed
				t.Passed = &ok
			}
			r.Tests = append(r.Tests, t)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	past := slices.Contains([]m.State{m.Auditing, m.Describing, m.Landing, m.Accepted}, p.Snap.State)
	for i := range out {
		r := &out[i]
		r.Built = past
		if len(r.Tests) > 0 {
			r.Built = !slices.ContainsFunc(r.Tests, func(t ProofTest) bool {
				return t.Passed == nil && t.Kind != "blind" && t.Kind != "targeted" || t.Passed != nil && !*t.Passed
			})
		}
		if !r.Judged && have.Wrong && past {
			r.Broken = true
		}
	}
	return out, nil
}

// readable gives a test a short name and its source, whatever kind of work it is about.
func readable(body []byte) (name, source string) {
	var t struct{ Test, Source string }
	if json.Unmarshal(body, &t) == nil && t.Test != "" {
		return t.Test, t.Source
	}
	name = string(body)
	if r := []rune(name); len(r) > 80 {
		name = string(r[:80]) + "..."
	}
	return name, string(body)
}

// Solution is the latest solution of a piece, finished or not, for the user to read.
func (s *Server) Solution(ctx context.Context, piece int64) (text string, err error) {
	err = s.db.Tx(ctx, "solution", func(tx pgx.Tx) error {
		var raw []byte
		err := tx.QueryRow(ctx, "select solution from results where piece_id = $1 order by id desc limit 1", piece).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_found", "piece %d has no solution yet", piece)
		} else if err != nil {
			return err
		}
		var code struct{ Patch string }
		if text = string(raw); json.Unmarshal(raw, &code) == nil && code.Patch != "" {
			text = code.Patch
		}
		return nil
	})
	return
}
