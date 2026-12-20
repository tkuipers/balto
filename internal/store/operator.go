package store

import (
	"time"

	m "balto/internal/machine"
)

// LiveAttemptsOfRun lists the attempts at a run's pieces that have not ended.
func LiveAttemptsOfRun(tx *Tx, run int64) ([]int64, error) {
	return list[int64](tx, "select a.id from attempts a join pieces p on p.id = a.piece_id where p.run_id = ? and a.ended_at is null order by a.id", run)
}

// OpenPieces lists the pieces of a run that are not accepted, withdrawn or handed off.
func OpenPieces(tx *Tx, run int64) ([]int64, error) {
	return list[int64](tx, "select id from pieces where run_id = ? and state not in ('accepted', 'withdrawn', 'handed_off') order by id", run)
}

// OpenSetups lists the setup pieces of a run that are not accepted or withdrawn.
func OpenSetups(tx *Tx, run int64) ([]int64, error) {
	return list[int64](tx, "select id from pieces where run_id = ? and kind = 'setup' and state not in ('accepted', 'withdrawn') order by id", run)
}

type PieceLine struct {
	Project string   `json:"project"`
	Run     int64    `json:"run"`
	Status  string   `json:"run_status"`
	Piece   int64    `json:"piece"`
	Title   string   `json:"title"`
	State   m.State  `json:"state"`
	Working []string `json:"working"` // "build on cheap-1 (laptop)"
	Waiting []string `json:"waiting"` // duties with no worker yet
	Reason  string   `json:"reason,omitempty"`
}

// StatusPieces lists every goal, and every other piece that is still wanted, with
// who works on it and what waits.
func StatusPieces(tx *Tx) ([]PieceLine, error) {
	rows, err := list[struct {
		PieceLine
		Runs []string
	}](tx, `select j.name, r.id, r.status, p.id,
			case p.kind when 'plan' then 'planning: ' else '' end || coalesce((select title from specs where piece_id = p.id order by version desc limit 1), 'no spec yet'), p.state,
			(select json_group_array(x) from (select a.duty || ' on ' || a.model || ' (' || w.name || ')' || case a.doing when '' then '' else ': ' || a.doing end x
				from attempts a join workers w on w.id = a.worker_id where a.piece_id = p.id and a.ended_at is null order by a.id)),
			(select json_group_array(duty) from (select duty from jobs where piece_id = p.id and status = 'ready' order by id)),
			case when p.state = 'stuck' then coalesce((select reason from transitions where piece_id = p.id order by id desc limit 1), '') else '' end,
			(select json_group_array(x) from (select purpose || ' run' x from test_runs where piece_id = p.id and status in ('queued', 'running') order by id))
		from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id
		where p.kind = 'goal' or p.state not in ('handed_off', 'withdrawn') order by p.id`)
	out := []PieceLine{}
	for _, r := range rows {
		r.PieceLine.Waiting = append(r.PieceLine.Waiting, r.Runs...)
		out = append(out, r.PieceLine)
	}
	return out, err
}

type WorkerLine struct {
	Name     string     `json:"name"`
	Revoked  bool       `json:"revoked"`
	LastSeen *time.Time `json:"last_seen"`
	Models   []string   `json:"models"`
	Live     bool       `json:"live"`
	Paused   string     `json:"paused,omitempty"`
	Until    *time.Time `json:"paused_until,omitempty"`
}

// StatusWorkers lists every worker, live if it was heard from since since.
func StatusWorkers(tx *Tx, since time.Time) ([]WorkerLine, error) {
	return list[WorkerLine](tx, `select name, revoked, last_seen, (select json_group_array(name) from (select name from worker_models where worker_id = w.id order by position)),
		not revoked and coalesce(last_seen > ?, false), paused, paused_until from workers w order by id`, since)
}

// HistoryLine is one change of a piece's state.
type HistoryLine struct {
	At      time.Time `json:"at"`
	Event   string    `json:"event"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Charged string    `json:"charged,omitempty"`
	Model   string    `json:"model,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Detail  string    `json:"detail,omitempty"`
}

// History lists every change of a piece's state, oldest first, with the model that caused it.
func History(tx *Tx, piece int64) ([]HistoryLine, error) {
	return list[HistoryLine](tx, `select t.at, t.event, t.from_state, t.to_state, t.charged, coalesce(a.model, ''), t.reason, t.detail
		from transitions t left join attempts a on a.id = t.attempt_id where t.piece_id = ? order by t.id`, piece)
}

// UsageLine adds up one duty's agent runs, within one run of a project.
type UsageLine struct {
	Project string  `json:"project"`
	Run     int64   `json:"run"`
	Duty    string  `json:"duty"`
	Model   string  `json:"model"`
	Times   int     `json:"times"`
	CostUSD float64 `json:"cost_usd"`
	Input   int64   `json:"input_tokens"`
	Cached  int64   `json:"cached_tokens"`
	Output  int64   `json:"output_tokens"`
}

// UsageLines adds up the agent runs of every run, by duty and model.
func UsageLines(tx *Tx) ([]UsageLine, error) {
	return list[UsageLine](tx, `select j.name, r.id, a.duty, a.model, count(*), sum(a.cost_usd), sum(a.input_tokens), sum(a.cached_tokens), sum(a.output_tokens)
		from attempts a join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id join projects j on j.id = r.project_id
		group by j.name, r.id, a.duty, a.model order by r.id, min(a.id)`)
}

// LimitLine is how much of a worker's plan is used.
type LimitLine struct {
	Worker string             `json:"worker"`
	Used   map[string]float64 `json:"used"`
	Paused string             `json:"paused,omitempty"`
	Until  *time.Time         `json:"paused_until,omitempty"`
}

// LimitLines lists the workers that are not revoked and have said how much of their plan is used.
func LimitLines(tx *Tx) ([]LimitLine, error) {
	return list[LimitLine](tx, "select name, usage, paused, paused_until from workers where not revoked and usage <> '{}' order by id")
}

// BudgetLine is what a project has spent of its budget, in dollars at API prices.
type BudgetLine struct {
	Project string  `json:"project"`
	Spent   float64 `json:"spent_usd"`
	Budget  float64 `json:"budget_usd"`
}

// BudgetLines lists the projects with a budget, and what they have spent.
func BudgetLines(tx *Tx) ([]BudgetLine, error) {
	ps, err := list[Project](tx, "select * from projects where budget_usd is not null order by id")
	out := []BudgetLine{}
	for _, p := range ps {
		s, err := Spent(tx, p.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, BudgetLine{Project: p.Name, Spent: s.Spent, Budget: *p.BudgetUSD})
	}
	return out, err
}

// AllowMore lets a run that has a limit of agent runs take more more than it
// has used, or than its limit, whichever is more. It reports whether the run had a limit.
func AllowMore(tx *Tx, run int64, more int) (bool, error) {
	n, err := tx.exec(`update runs set max_attempts = ? + max(max_attempts, (select count(*) from attempts a join pieces g on g.id = a.piece_id
		where g.run_id = runs.id and g.kind <> 'plan')) where id = ? and max_attempts is not null`, more, run)
	return n > 0, err
}

// After lists the pieces that a piece comes after.
func After(tx *Tx, piece int64) ([]int64, error) {
	return list[int64](tx, "select after_id from piece_after where piece_id = ? order by after_id", piece)
}
