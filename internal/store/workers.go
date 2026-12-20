package store

import (
	"math"
	"sort"
	"time"
)

// StartSession gives the worker with this token a new session, and returns its id.
// Whatever its last session was doing is lost. It returns ErrNotFound for an
// unknown or revoked token.
func StartSession(tx *Tx, token []byte, session string, now time.Time) (int64, error) {
	id, err := value[int64](tx, "select id from workers where token_hash = ? and not revoked", token)
	if err != nil {
		return 0, err
	}
	return id, Set[Worker](tx, id, Fields{"session": session, "last_seen": now, "free": 0, "paused": "", "paused_until": nil})
}

// Seen records that the worker of a session is alive, with free slots, and
// returns its id. It returns ErrNotFound if the session is not current.
func Seen(tx *Tx, session string, now time.Time, free int) (int64, error) {
	w, err := sessionWorker(tx, session)
	if err != nil {
		return 0, err
	}
	return w.ID, Set[Worker](tx, w.ID, Fields{"last_seen": now, "free": free})
}

// SessionWorker returns the worker whose current session this is, or ErrNotFound.
func SessionWorker(tx *Tx, session string) (*Worker, error) { return sessionWorker(tx, session) }

func sessionWorker(tx *Tx, session string) (*Worker, error) {
	if session == "" {
		return nil, ErrNotFound
	}
	return First[Worker](tx, Where{"session": session, "revoked": false})
}

// LiveAttempts lists the attempts of a worker that have not ended, by id.
func LiveAttempts(tx *Tx, worker int64) ([]int64, error) {
	return list[int64](tx, "select id from attempts where worker_id = ? and ended_at is null order by id", worker)
}

// Unfinished lists those of these attempts of a worker that have not ended, or
// have handed in their work.
func Unfinished(tx *Tx, worker int64, among []int64) ([]int64, error) {
	return list[int64](tx, "select id from attempts where worker_id = ? and id in ? and (ended_at is null or outcome = 'done') order by id", worker, among)
}

// Listed lists the live attempts of a worker that it has reported running.
func Listed(tx *Tx, worker int64) ([]int64, error) {
	return list[int64](tx, "select id from attempts where worker_id = ? and ended_at is null and listed order by id", worker)
}

// AttemptJob is an attempt with the duty and slot of its job.
type AttemptJob struct {
	ID, Job, Piece, Worker int64
	Duty                   string
	Slot                   int
	Model                  string
	Independence           int
	BlindLocked            bool
	Outcome                *string
}

const attemptJob = `select a.id, a.job_id, a.piece_id, a.worker_id, j.duty, j.slot, a.model, a.independence, a.blind_locked, a.outcome
	from attempts a join jobs j on j.id = a.job_id where `

// AttemptByID reads an attempt with its job, or returns ErrNotFound.
func AttemptByID(tx *Tx, id int64) (*AttemptJob, error) {
	return first(list[AttemptJob](tx, attemptJob+"a.id = ?", id))
}

// AttemptByToken reads the attempt that a job token belongs to, or returns ErrNotFound.
func AttemptByToken(tx *Tx, token []byte) (*AttemptJob, error) {
	return first(list[AttemptJob](tx, attemptJob+"a.token_hash = ?", token))
}

func first[T any](rows []T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	return &rows[0], nil
}

// MarkLastFailed marks the last thing that an attempt did as failed.
func MarkLastFailed(tx *Tx, attempt int64) error {
	_, err := tx.exec("update steps set failed = true where id = (select max(id) from steps where attempt_id = ? and kind = 'did')", attempt)
	return err
}

// AttemptProject returns the project an attempt works for, and the commit it works from.
func AttemptProject(tx *Tx, attempt int64) (project int64, base string, err error) {
	err = tx.one("select r.project_id, a.base from attempts a join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id where a.id = ?",
		[]any{attempt}, &project, &base)
	return
}

// ProjectsWithRepos lists the projects about code, by id.
func ProjectsWithRepos(tx *Tx) ([]Project, error) {
	return list[Project](tx, "select * from projects where repo <> '' order by id")
}

// Silent lists the live attempts of workers that have said nothing since
// before, not counting the time before since.
func Silent(tx *Tx, since, before time.Time) ([]int64, error) {
	return list[int64](tx, `select a.id from attempts a join workers w on w.id = a.worker_id
		where a.ended_at is null and max(coalesce(w.last_seen, ?), ?) <= ? order by a.id`, since, since, before)
}

// Unlisted lists the live attempts that their worker has never reported, since
// before, not counting the time before since.
func Unlisted(tx *Tx, since, before time.Time) ([]int64, error) {
	return list[int64](tx, `select id from attempts where ended_at is null and not listed and max(started_at, ?) <= ? order by id`, since, before)
}

// Late lists the live attempts whose deadline was at or before before.
func Late(tx *Tx, before time.Time) ([]int64, error) {
	return list[int64](tx, "select id from attempts where ended_at is null and deadline <= ? order by id", before)
}

// Offer is one model of a worker that would take work, with what its agents can do.
type Offer struct {
	Worker   int64
	Can      []string // kinds and duties, such as "code/build"; "code/" means all duties
	Name     string
	Family   string
	Strength string
}

// Offers lists the models of this worker, and of every other one that would take
// work now: connected, with free slots, not resting, and heard from since since.
func Offers(tx *Tx, worker int64, since time.Time) ([]Offer, error) {
	return list[Offer](tx, `select w.id, (select json_group_array(kind || '/' || duty) from worker_can where worker_id = w.id), o.name, o.family, o.strength
		from workers w join worker_models o on o.worker_id = w.id
		where w.id = ? or (not w.revoked and w.session <> '' and w.free > 0 and w.paused = '' and w.last_seen > ?) order by w.id, o.position`, worker, since)
}

// Tries counts the attempts at a piece's job of this duty and slot, plus one.
func Tries(tx *Tx, piece int64, duty string, slot int) (int, error) {
	return value[int](tx, `select 1 + count(*) from attempts a join jobs j on j.id = a.job_id
		where j.piece_id = ? and j.duty = ? and j.slot = ?`, piece, duty, slot)
}

// Spending is what a project has spent and may still spend.
type Spending struct {
	Spent float64
	Room  *int // how many more agents may start now; nil if there is no limit
}

// Spent works out what a project has spent, in dollars at API prices. An agent
// that was stopped never said what it cost, so it counts as an average one. With
// a budget, it also works out how many more agents may start: what an agent
// costs is known only at the end, so each is taken to cost as much as the
// dearest so far, and at least a dollar (starting value).
func Spent(tx *Tx, project int64) (s Spending, err error) {
	var sum, avg, dearest float64
	var unpriced, live int
	var budget *float64
	err = tx.one(`select coalesce(sum(a.cost_usd), 0),
			count(*) filter (where a.cost_usd = 0 and a.outcome in ('failed', 'cancelled', 'lost', 'stopped')),
			coalesce(avg(a.cost_usd) filter (where a.cost_usd > 0), 0), coalesce(max(a.cost_usd), 0),
			count(*) filter (where a.ended_at is null), (select budget_usd from projects where id = ?)
		from attempts a join pieces p on p.id = a.piece_id join runs r on r.id = p.run_id where r.project_id = ?`,
		[]any{project, project}, &sum, &unpriced, &avg, &dearest, &live, &budget)
	if err != nil {
		return
	}
	s.Spent = sum + float64(unpriced)*avg
	if budget != nil {
		room := int(math.Floor((*budget-s.Spent)/math.Max(1, dearest))) - live
		s.Room = &room
	}
	return
}

// overBudget lists the projects with a budget that allows no more agents now.
func overBudget(tx *Tx) (over []int64, room map[int64]int, err error) {
	ids, err := list[int64](tx, "select id from projects where budget_usd is not null order by id")
	if err != nil {
		return nil, nil, err
	}
	room = map[int64]int{}
	over = []int64{0} // never an id, so that the list is never empty
	for _, id := range ids {
		s, err := Spent(tx, id)
		if err != nil {
			return nil, nil, err
		}
		room[id] = *s.Room
		if *s.Room <= 0 {
			over = append(over, id)
		}
	}
	return over, room, nil
}

// Candidate is a job that a worker might be given.
type Candidate struct {
	Job, Piece, Run         int64
	Duty                    string
	Slot                    int
	ReadyAt                 time.Time
	Avoid                   string
	ImplFailed              int
	Worked                  []string // the model families that have worked on the piece
	MakerModel, MakerFamily string   // who made what this job checks
	Builder                 string   // the model that built the last result
	Project                 int64
	Kind                    string
	Base                    string
	Trusted, Seen           string // the project's newest trusted commit, and the newest one seen
	Room                    *int   // how many more agents the project's budget allows
}

// checked is true in SQL for a project, named w, whose code may be worked on.
const checked = "(w.kind = 'toy' or (w.trusted <> '' and w.trusted = w.seen))"

// Candidates lists up to 100 jobs that this worker could do now, in the order
// they are offered: conversations first, since the user is waiting, then checks,
// then the oldest. Jobs of a run that is not going, of a project over its budget
// or whose code is not checked, and of a run at its limit of agent runs, are left out.
func Candidates(tx *Tx, worker int64, now time.Time) ([]Candidate, error) {
	over, room, err := overBudget(tx)
	if err != nil {
		return nil, err
	}
	out, err := list[Candidate](tx, `
		select j.id, j.piece_id, p.run_id, j.duty, j.slot, j.ready_at, j.avoid, coalesce(cast(json_extract(p.failed, '$.impl') as integer), 0),
			(select json_group_array(distinct a.family) from attempts a where a.piece_id = p.id
				and (a.outcome is null or a.outcome in ('done', 'failed', 'cancelled'))),
			coalesce(maker.model, ''), coalesce(maker.family, ''),
			coalesce((select model from attempts where piece_id = p.id and duty = 'build' and outcome = 'done' order by id desc limit 1), ''),
			w.id, w.kind, p.base, w.trusted, w.seen, null
		from jobs j
		join pieces p on p.id = j.piece_id
		join runs r on r.id = p.run_id
			and (r.max_attempts is null or p.kind = 'plan' or r.max_attempts > (select count(*) from attempts a join pieces g on g.id = a.piece_id where g.run_id = r.id and g.kind <> 'plan'))
			and (r.status = 'active' or (p.kind = 'plan' and r.status <> 'cancelled') or (p.kind = 'setup' and r.status = 'planning'))
		join projects w on w.id = r.project_id
		left join attempts maker on maker.id = case j.duty
			when 'check_spec' then (select max(id) from attempts where piece_id = p.id and duty = 'plan' and outcome = 'done')
			when 'check_changes' then (select attempt_id from change_lists where id = p.changes_id)
			when 'check_tests' then case j.slot when 0 then p.tests_attempt else p.audit_attempt end
			when 'ruling' then p.tests_attempt
			when 'plan_review' then (select attempt_id from plans where id = p.plan_id)
			when 'audit' then (select attempt_id from results where id = p.result_id)
			when 'judge' then (select attempt_id from results where id = p.result_id)
			when 'check_description' then (select attempt_id from descriptions where id = p.description_id) end
		where j.status = 'ready' and j.ready_at <= ? and w.id not in ?
			and (j.duty = 'vet' or `+checked+`) -- nothing else is offered until the code is checked
			and exists (select 1 from worker_can c where c.worker_id = ? and c.kind = w.kind and c.duty in ('', j.duty))
		order by p.kind = 'plan' desc, -- the user is waiting
			j.duty in ('plan_review', 'check_tests', 'ruling', 'audit', 'judge', 'check_description') desc, j.ready_at, j.id
		limit 100`, now, over, worker)
	for i := range out {
		sort.Strings(out[i].Worked)
		if r, ok := room[out[i].Project]; ok {
			out[i].Room = &r
		}
	}
	return out, err
}

// Lease marks a job as leased, if it is still ready. It reports whether it was.
func Lease(tx *Tx, job int64) (bool, error) {
	n, err := SetWhere[Job](tx, Where{"id": job, "status": "ready"}, Fields{"status": "leased"})
	return n == 1, err
}
