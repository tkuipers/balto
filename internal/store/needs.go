package store

import (
	"fmt"
	"time"
)

// Need is something that cannot go on without the user.
type Need struct {
	Project string    `json:"project"`
	Piece   int64     `json:"piece,omitempty"`
	What    string    `json:"what"`
	Do      string    `json:"do"`
	Since   time.Time `json:"since"`
	Kind    string    `json:"kind"` // reply, signoff, stuck, trust, landing, limit, budget or blocked; or wait, if it goes on by itself
	Run     int64     `json:"run,omitempty"`
}

// lastChange is the latest transition of piece p.
const lastChange = "join transitions t on t.id = (select max(id) from transitions where piece_id = p.id)"

// WaitingForUser lists the conversations that wait for the user's reply or
// sign-off, and the pieces that are stuck, the longest waiting first.
func WaitingForUser(tx *Tx) ([]Need, error) {
	return list[Need](tx, `select j.name, p.id,
			case p.state when 'ready' then 'the spec is ready for your sign-off' when 'talking' then 'the planner is waiting for your reply'
				else 'stuck: ' || t.reason || coalesce((select '; ' || case when count(*) = 1 then 'piece ' else 'pieces ' end
					|| group_concat(id, ', ') || case when count(*) = 1 then ' waits' else ' wait' end || ' for it'
					from (select id from (select p.parent_id id where p.parent_id is not null
						union select piece_id from piece_after where after_id = p.id) order by id) having count(*) > 0), '') end,
			case when p.state = 'stuck' then 'balto piece ' || p.id || ', then balto piece retry ' || p.id else 'balto plan ' || j.name end,
			t.at, case p.state when 'ready' then 'signoff' when 'talking' then 'reply' else 'stuck' end, r.id
		from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id `+lastChange+`
		where p.state in ('ready', 'stuck') or (p.state = 'talking' and p.replied) order by t.at, t.id`)
}

// Flagged lists the projects whose code a check found unsafe, which only the user can clear.
func Flagged(tx *Tx) ([]Need, error) {
	return list[Need](tx, `select j.name, p.id, 'the check of its code found: ' || coalesce((select group_concat(path || ': ' || problem, '; ')
				from (select c.path, c.problem from concerns c where c.piece_id = p.id and c.cleared_at is null order by c.id)), 'nothing it could name'),
			'balto trust ' || j.name || ' if you trust it all the same, or balto run cancel ' || r.id || ' to drop the work', t.at, 'trust', r.id
		from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id `+lastChange+`
		where p.state = 'flagged' order by t.at, t.id`)
}

// Idle is a piece with work that nobody has started on.
type Idle struct {
	Project string
	Piece   int64
	Since   time.Time
}

// IdlePieces lists the pieces of runs that are going whose ready jobs have waited
// since before before, or hit an outage, the longest waiting first.
func IdlePieces(tx *Tx, before time.Time) ([]Idle, error) {
	return list[Idle](tx, `select w.name, p.id, min(j.ready_at) from jobs j join pieces p on p.id = j.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		where j.status = 'ready' and r.status in ('active', 'planning') and (j.ready_at < ? or exists (select 1 from attempts where job_id = j.id and outcome = 'outage'))
		group by w.name, p.id order by 3`, before)
}

// BlockedLandings lists the finished work that cannot land until the user does something.
func BlockedLandings(tx *Tx) ([]Need, error) {
	return list[Need](tx, `select w.name, l.piece_id, 'finished work cannot land: ' || l.detail, 'commit or put away your changes in ' || w.repo || '; it tries again by itself',
			l.at, 'landing', r.id
		from landings l join pieces p on p.id = l.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id where l.status = 'blocked' order by l.id`)
}

// LandingsWaitingForSetup lists the landings that wait for their project's setup to finish.
func LandingsWaitingForSetup(tx *Tx) ([]Need, error) {
	return list[Need](tx, `select w.name, t.piece_id, 'it waits to land until piece ' || s.id || ' has found out again how the project is built and tested',
			'nothing; it goes on by itself', t.created_at, 'wait', r.id
		from test_runs t join pieces p on p.id = t.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		join pieces s on s.id = (select q.id from pieces q join runs u on u.id = q.run_id where u.project_id = w.id and q.kind = 'setup'
			and q.state not in ('accepted', 'withdrawn') order by q.id limit 1)
		where t.purpose = 'landing' and t.status in ('queued', 'running') order by t.id`)
}

// attemptsOfRun counts the agent runs of run r, but for conversations.
const attemptsOfRun = "(select count(*) from attempts a join pieces g on g.id = a.piece_id where g.run_id = r.id and g.kind <> 'plan')"

// RunsAtLimit lists the active runs that have used all the agent runs they may.
func RunsAtLimit(tx *Tx) ([]Need, error) {
	return list[Need](tx, `select w.name, 0, 'run ' || r.id || ' has used its ' || r.max_attempts || ' agent runs', 'balto run allow ' || r.id || ' 20', r.created_at, 'limit', r.id
		from runs r join projects w on w.id = r.project_id where r.status = 'active'
		and r.max_attempts <= `+attemptsOfRun+` order by r.id`)
}

// OverBudget lists the projects with work waiting whose budget allows no more agents.
func OverBudget(tx *Tx) ([]Need, error) {
	over, _, err := overBudget(tx)
	if err != nil {
		return nil, err
	}
	rows, err := list[struct {
		ID     int64
		Name   string
		Budget float64
		Since  time.Time
	}](tx, `select w.id, w.name, w.budget_usd, min(j.ready_at)
		from projects w join runs r on r.project_id = w.id and r.status in ('active', 'planning') join pieces p on p.run_id = r.id join jobs j on j.piece_id = p.id and j.status = 'ready'
		where w.id in ? group by w.id order by w.id`, over)
	if err != nil {
		return nil, err
	}
	out := []Need{}
	for _, r := range rows {
		s, err := Spent(tx, r.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, Need{Project: r.Name, What: fmt.Sprintf("its budget is used up: $%.2f of $%.2f is spent, and the next agent could pass that", s.Spent, r.Budget),
			Do: "balto project budget " + r.Name + " AMOUNT", Since: r.Since, Kind: "budget"})
	}
	return out, nil
}
