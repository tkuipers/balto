package store

import (
	"sort"
	"time"

	m "balto/internal/machine"
)

// What the screen shows.

// Working is an agent at work.
type Working struct {
	Attempt int64     `json:"attempt"`
	Piece   int64     `json:"piece"`
	Project string    `json:"project"`
	Title   string    `json:"title"`
	Duty    m.Duty    `json:"duty"`
	Doing   string    `json:"doing"`
	Model   string    `json:"model"`
	Since   time.Time `json:"since"`
}

const working = "select a.id, p.id, w.name, " + titled + `, a.duty, a.doing, a.model, a.started_at from attempts a join pieces p on p.id = a.piece_id
	join runs r on r.id = p.run_id join projects w on w.id = r.project_id where a.ended_at is null`

// AllWorking lists every agent at work.
func AllWorking(tx *Tx) ([]Working, error) {
	return list[Working](tx, working+" order by a.id")
}

// WorkingOn lists the agents at work on a piece.
func WorkingOn(tx *Tx, piece int64) ([]Working, error) {
	return list[Working](tx, working+" and p.id = ? order by a.id", piece)
}

// WorkingAt lists the agents at work on any of these duties.
func WorkingAt(tx *Tx, duties []string) ([]Working, error) {
	return list[Working](tx, working+" and a.duty in ? order by a.id", duties)
}

// Queued is a job that no agent has started on.
type Queued struct {
	Desk    string    `json:"desk"`
	Duty    m.Duty    `json:"duty"`
	Piece   int64     `json:"piece"`
	Project string    `json:"project"`
	Title   string    `json:"title"`
	Since   time.Time `json:"since"`
	Why     string    `json:"why,omitempty"` // what holds it up, besides the agents being busy
}

// Queue lists the jobs that wait for an agent, in the order they will be offered,
// with what holds each up: workers are able if heard from since since. Then
// come the pieces that wait for others, which have no job yet.
func Queue(tx *Tx, now, since time.Time) ([]Queued, error) {
	over, _, err := overBudget(tx)
	if err != nil {
		return nil, err
	}
	// The order is the one in Candidates.
	q, err := list[Queued](tx, "with able as (select c.kind, c.duty, v.paused from worker_can c join workers v on v.id = c.worker_id where not v.revoked and v.last_seen > ?) "+
		"select '', j.duty, p.id, w.name, "+titled+`, j.created_at,
			case when r.status = 'paused' then 'paused'
				when j.duty <> 'vet' and not `+checked+` then 'until its code is checked'
				when p.kind <> 'plan' and r.max_attempts <= `+attemptsOfRun+` then 'at its limit'
				when w.id in ? then 'over budget'
				when j.ready_at > ? then 'tries again soon'
				when exists (select 1 from able v where v.kind = w.kind and v.duty in ('', j.duty) and v.paused = '') then ''
				when exists (select 1 from able v where v.kind = w.kind and v.duty in ('', j.duty)) then 'resting'
				else 'no worker can do it' end
		from jobs j join pieces p on p.id = j.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		where j.status = 'ready'
		order by p.kind = 'plan' desc, j.duty in ('plan_review', 'check_tests', 'ruling', 'audit', 'judge', 'check_description') desc, j.ready_at, j.id`,
		since, over, now)
	if err != nil {
		return nil, err
	}
	after, err := list[Queued](tx, "select '', 'design', p.id, w.name, "+titled+`, p.created_at,
			'after ' || (select group_concat(id, ', ') from (select b.id from piece_after a join pieces b on b.id = a.after_id and b.state <> 'accepted'
				where a.piece_id = p.id order by b.id))
		from pieces p join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		where p.state = 'designing' and r.status in ('active', 'paused')
			and exists (select 1 from piece_after a join pieces b on b.id = a.after_id and b.state <> 'accepted' where a.piece_id = p.id)
		order by p.id`)
	return append(q, after...), err
}

// DoneSince counts the attempts of each duty that ended with their work done since a time.
func DoneSince(tx *Tx, since time.Time) (map[m.Duty]int, error) {
	rows, err := list[struct {
		Duty m.Duty
		N    int
	}](tx, "select duty, count(*) from attempts where outcome = 'done' and ended_at >= ? group by duty", since)
	out := map[m.Duty]int{}
	for _, r := range rows {
		out[r.Duty] += r.N
	}
	return out, err
}

// Testing is a test run by the server itself.
type Testing struct {
	Piece   int64     `json:"piece"`
	Title   string    `json:"title"`
	Purpose string    `json:"purpose"`
	Running bool      `json:"running"`
	Project string    `json:"project"`
	Since   time.Time `json:"since"`
}

// OpenTestRuns lists the test runs that are queued or running.
func OpenTestRuns(tx *Tx) ([]Testing, error) {
	return list[Testing](tx, "select p.id, "+titled+`, t.purpose, t.status = 'running', w.name, t.created_at from test_runs t join pieces p on p.id = t.piece_id
		join runs r on r.id = p.run_id join projects w on w.id = r.project_id where t.status in ('queued', 'running') order by t.id`)
}

type WorkerNow struct {
	Name   string             `json:"name"`
	Live   bool               `json:"live"`
	Paused string             `json:"paused,omitempty"`
	Until  *time.Time         `json:"paused_until,omitempty"`
	Used   map[string]float64 `json:"used"`
	Busy   int                `json:"busy"`
	Free   int                `json:"free"`
}

// WorkersNow lists the workers that are not revoked: live if heard from since since.
func WorkersNow(tx *Tx, since time.Time) ([]WorkerNow, error) {
	return list[WorkerNow](tx, `select name, coalesce(last_seen > ?, false), paused, paused_until, usage,
		(select count(*) from attempts where worker_id = w.id and ended_at is null), free from workers w where not revoked order by id`, since)
}

// RunLine is a run in progress.
type RunLine struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

type ProjectLine struct {
	Name     string    `json:"name"`
	Repo     string    `json:"repo,omitempty"`
	Open     int       `json:"open"`               // pieces being worked on
	Accepted int       `json:"accepted"`           // pieces that are done
	Planning string    `json:"planning,omitempty"` // the state of its open conversation
	Runs     []RunLine `json:"runs"`               // in progress
}

// ProjectLines lists every project, with its runs in progress.
func ProjectLines(tx *Tx) ([]ProjectLine, error) {
	ps, err := list[struct {
		ID             int64
		Name, Repo     string
		Open, Accepted int
		Planning       string
	}](tx, `select w.id, w.name, w.repo,
			(select count(*) from pieces p join runs r on r.id = p.run_id where r.project_id = w.id and p.kind <> 'plan' and p.state not in ('accepted', 'withdrawn')),
			(select count(*) from pieces p join runs r on r.id = p.run_id where r.project_id = w.id and p.kind <> 'plan' and p.state = 'accepted'),
			coalesce((select p.state from conversations c join pieces p on p.id = c.piece_id where c.project_id = w.id and not c.closed), '')
		from projects w order by w.id`)
	if err != nil {
		return nil, err
	}
	runs, err := list[struct {
		Project int64
		RunLine
	}](tx, "select r.project_id, r.id, "+titled+` from runs r
		join pieces p on p.id = (select min(id) from pieces where run_id = r.id and kind = 'goal')
		where r.status in ('active', 'paused') and exists (select 1 from pieces g where g.run_id = r.id and g.kind = 'goal' and g.state not in ('accepted', 'withdrawn')) order by r.id`)
	out := []ProjectLine{}
	for _, p := range ps {
		l := ProjectLine{Name: p.Name, Repo: p.Repo, Open: p.Open, Accepted: p.Accepted, Planning: p.Planning, Runs: []RunLine{}}
		for _, r := range runs {
			if r.Project == p.ID {
				l.Runs = append(l.Runs, r.RunLine)
			}
		}
		out = append(out, l)
	}
	return out, err
}

// Today is what happened since a time, and what the user did last.
type Today struct {
	Landed, SentBack, Stuck int
	UserActed               *time.Time
}

func Since(tx *Tx, since time.Time) (d Today, err error) {
	err = tx.one(`select (select count(*) from transitions where to_state = 'accepted' and from_state <> 'accepted' and at >= ?),
			(select count(*) from transitions where charged <> '' and at >= ?),
			(select count(*) from pieces where state = 'stuck'),
			(select max(at) from transitions where event in ('opened', 'spoke', 'spec_edited', 'spec_sent', 'signed_off', 'retried'))`,
		[]any{since, since}, &d.Landed, &d.SentBack, &d.Stuck, &d.UserActed)
	return
}

// Finished is an agent's run that is over.
type Finished struct {
	Attempt int64     `json:"attempt"`
	Piece   int64     `json:"piece"`
	Title   string    `json:"title"`
	Outcome string    `json:"outcome"`
	Reason  string    `json:"reason,omitempty"`
	Ended   time.Time `json:"ended"`
	Redone  bool      `json:"redone"` // the same job was needed again later
}

// FinishedAt lists the last 100 agent runs of these duties that are over, the latest first.
func FinishedAt(tx *Tx, duties []string) ([]Finished, error) {
	return list[Finished](tx, "select a.id, p.id, "+titled+`, a.outcome, a.reason, a.ended_at,
			exists (select 1 from attempts b join jobs k on k.id = b.job_id where b.piece_id = a.piece_id and b.duty = a.duty and k.slot = j.slot and b.id > a.id)
		from attempts a join jobs j on j.id = a.job_id join pieces p on p.id = a.piece_id where a.duty in ? and a.ended_at is not null
		order by a.ended_at desc, a.id desc limit 100`, duties)
}

// DeskStats is how a desk has done.
type DeskStats struct {
	Pieces int      // pieces it has worked on
	OneGo  int      // those it worked on only once
	Usual  float64  // the median time of a run that got its work done, in seconds
	Models []string // the models of its last 20 runs
}

func StatsAt(tx *Tx, duties []string) (d DeskStats, err error) {
	if err = tx.one(`with w as (select piece_id, max(n) n from (select a.piece_id, a.duty, j.slot, count(*) n from attempts a join jobs j on j.id = a.job_id
			where a.duty in ? and a.outcome in ('done', 'failed') group by 1, 2, 3) x group by 1)
		select (select count(*) from w), (select count(*) from w where n = 1)`, []any{duties}, &d.Pieces, &d.OneGo); err != nil {
		return
	}
	runs, err := list[struct{ Started, Ended time.Time }](tx, "select started_at, ended_at from attempts where duty in ? and outcome = 'done'", duties)
	if err != nil {
		return
	}
	var took []float64
	for _, r := range runs {
		took = append(took, r.Ended.Sub(r.Started).Seconds())
	}
	d.Usual = median(took)
	d.Models, err = list[string](tx, "select distinct model from (select model from attempts where duty in ? order by id desc limit 20) order by model", duties)
	return
}

// median interpolates between the middle two, as percentile_cont does.
func median(x []float64) float64 {
	if len(x) == 0 {
		return 0
	}
	sort.Float64s(x)
	mid := float64(len(x)-1) / 2
	lo := int(mid)
	return x[lo] + (x[min(lo+1, len(x)-1)]-x[lo])*(mid-float64(lo))
}

// AgentLog is an agent's run, as it happens.
type AgentLog struct {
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
	Steps   []StepLine `json:"steps"`         // the latest, oldest first
}

// StepLine is one thing an agent did or said.
type StepLine struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"` // did or said
	Text   string    `json:"text"`
	Failed bool      `json:"failed,omitempty"`
}

// LogOf reads an agent's run, without its steps and desk, or returns ErrNotFound.
func LogOf(tx *Tx, attempt int64) (*AgentLog, error) {
	l, err := first(list[struct {
		Attempt, Piece  int64
		Project, Title  string
		Duty            m.Duty
		Model           string
		Started         time.Time
		Ended           *time.Time
		Outcome, Reason string
		Try             int
	}](tx, "select a.id, p.id, w.name, "+titled+`, a.duty, a.model, a.started_at, a.ended_at, coalesce(a.outcome, ''), a.reason,
			1 + (select count(*) from attempts b join jobs k on k.id = b.job_id where b.piece_id = a.piece_id and b.duty = a.duty and k.slot = j.slot and b.id < a.id and b.outcome in ('done', 'failed'))
		from attempts a join jobs j on j.id = a.job_id join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id where a.id = ?`, attempt))
	if err != nil {
		return nil, err
	}
	return &AgentLog{Attempt: l.Attempt, Piece: l.Piece, Project: l.Project, Title: l.Title, Duty: l.Duty, Model: l.Model, Started: l.Started,
		Ended: l.Ended, Outcome: l.Outcome, Reason: l.Reason, Try: l.Try}, nil
}

// LastReason says why a piece's work was last sent back, as far as it was charged
// to this role, at or before a time; or "".
func LastReason(tx *Tx, piece int64, charged string, before time.Time) (string, error) {
	r, err := first(list[string](tx, "select reason from transitions where piece_id = ? and charged = ? and at <= ? and reason <> '' order by id desc limit 1",
		piece, charged, before))
	if err == ErrNotFound {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return *r, nil
}

// LastSteps lists the last n steps of an attempt, oldest first.
func LastSteps(tx *Tx, attempt int64, n int) ([]StepLine, error) {
	return list[StepLine](tx, "select * from (select id, at, kind, text, failed from steps where attempt_id = ? order by id desc limit ?) order by id", attempt, n)
}

// ProofRow is one test of a piece that counts towards proving a requirement, and
// whether it passed the last time it was run on the current result.
type ProofRow struct {
	Requirement int
	Kind        string
	Body        []byte
	Passed      *bool
}

// ProofTests lists the tests of a piece's current QA and audit that have not been
// set aside or found unusable, by id.
func ProofTests(tx *Tx, piece int64) ([]ProofRow, error) {
	return list[ProofRow](tx, `select t.requirement, t.kind, t.body,
			(select q.passed from test_results q join test_runs u on u.id = q.run_id where q.test_id = t.id and u.result_id = g.result_id order by q.run_id desc limit 1)
		from tests t join pieces g on g.id = t.piece_id
		where g.id = ? and t.fair is not false and t.valid is not false and (t.attempt_id = g.tests_attempt or t.attempt_id = g.audit_attempt) order by t.id`, piece)
}

// TreeLine is one piece of a run, with its place among the others.
type TreeLine struct {
	Piece    int64   `json:"piece"`
	Parent   *int64  `json:"parent,omitempty"`
	Depth    int     `json:"depth"`
	Position int     `json:"position,omitempty"`
	Title    string  `json:"title"`
	State    m.State `json:"state"`
	After    []int64 `json:"after,omitempty"` // the pieces it comes after
}

const treeLine = `select p.id, p.parent_id, p.depth, coalesce(p.position, 0), ` + titled + `, p.state,
	(select json_group_array(after_id) from (select after_id from piece_after where piece_id = p.id order by after_id))
	from pieces p where `

// TreeOf lists the pieces that a piece was split into, by id.
func TreeOf(tx *Tx, parent int64) ([]TreeLine, error) {
	return list[TreeLine](tx, treeLine+"p.parent_id = ? order by p.id", parent)
}

// TreeOfRun lists the pieces of a run, but for conversations, by id.
func TreeOfRun(tx *Tx, run int64) ([]TreeLine, error) {
	return list[TreeLine](tx, treeLine+"p.run_id = ? and p.kind <> 'plan' order by p.id", run)
}
