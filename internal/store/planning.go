package store

import (
	"time"

	m "balto/internal/machine"
)

// AddSpec stores the next version of a piece's spec, and sets its id and version.
func AddSpec(tx *Tx, s *Spec, reqs []Requirement) error {
	v, err := LatestVersion(tx, s.PieceID)
	if err != nil {
		return err
	}
	s.Version = v + 1
	if err := Add(tx, s); err != nil {
		return err
	}
	for _, r := range reqs {
		r.SpecID = s.ID
		if err := Add(tx, &r); err != nil {
			return err
		}
	}
	return nil
}

// LatestVersion returns the version of a piece's latest spec, or 0 if it has none.
func LatestVersion(tx *Tx, piece int64) (int, error) {
	return value[int](tx, "select coalesce(max(version), 0) from specs where piece_id = ?", piece)
}

// Feature is one requirement that a project has already met, or is being built to meet.
type Feature struct {
	Piece    int64   `json:"piece"`
	Run      int64   `json:"run"`
	Title    string  `json:"title"`
	State    m.State `json:"state"`
	Number   int     `json:"requirement"`
	Text     string  `json:"text"`
	Judged   bool    `json:"judged,omitempty"`
	Finished bool    `json:"finished"`
}

// Features lists the requirements of every goal of a project that is not withdrawn.
func Features(tx *Tx, project int64) ([]Feature, error) {
	return list[Feature](tx, `select p.id, p.run_id, sp.title, p.state, q.number, q.text, q.judged, p.state = 'accepted'
		from pieces p join runs r on r.id = p.run_id and r.project_id = ?
		join specs sp on sp.id = (select id from specs where piece_id = p.id order by version desc limit 1)
		join requirements q on q.spec_id = sp.id
		where p.kind = 'goal' and p.state <> 'withdrawn' order by p.id, q.number`, project)
}

// Answered returns the last message of a conversation that a planner's finished reply took into account.
func Answered(tx *Tx, piece int64) (int64, error) {
	return value[int64](tx, "select coalesce(max(seen), 0) from attempts where piece_id = ? and duty = 'plan' and outcome = 'done'", piece)
}

// Unanswered returns the last message that a planner's attempt read, and whether
// anyone but a planner has said something since.
func Unanswered(tx *Tx, attempt int64) (seen int64, more bool, err error) {
	err = tx.one(`select seen, exists (select 1 from messages where piece_id = a.piece_id and author <> 'planner' and id > a.seen)
		from attempts a where id = ?`, []any{attempt}, &seen, &more)
	return
}

// TargetGoal returns the goal of the run that a conversation is about, if it is
// still being built, or ErrNotFound.
func TargetGoal(tx *Tx, conversation int64) (int64, error) {
	return value[int64](tx, `select g.id from conversations c join pieces g on g.run_id = c.target_run and g.kind = 'goal'
		where c.piece_id = ? and g.state not in ('accepted', 'withdrawn')`, conversation)
}

// BusyRuns lists the runs of a project in progress whose goal is not finished.
func BusyRuns(tx *Tx, project int64) ([]int64, error) {
	return list[int64](tx, `select r.id from runs r join pieces g on g.run_id = r.id and g.kind = 'goal' and g.state not in ('accepted', 'withdrawn')
		where r.project_id = ? and r.status in ('active', 'paused') order by r.id`, project)
}

// OpenConversation returns the piece of the open conversation about a project, by its name, or ErrNotFound.
func OpenConversation(tx *Tx, project string) (int64, error) {
	return value[int64](tx, "select c.piece_id from conversations c join projects p on p.id = c.project_id where p.name = ? and not c.closed", project)
}

// LastConversation returns the latest conversation about a project, by its name, or ErrNotFound.
func LastConversation(tx *Tx, project string) (*Conversation, error) {
	return first(list[Conversation](tx, `select c.* from conversations c join projects p on p.id = c.project_id
		where p.name = ? order by c.piece_id desc limit 1`, project))
}

// ReadyJob is a piece's oldest job that waits for a worker.
type ReadyJob struct {
	Duty    string
	Kind    string // the project's kind of work
	ReadyAt time.Time
	Outage  string // why an agent could not run, the last time it was tried
	Checked bool   // it may be worked on: the project's code is checked, or this checks it
}

// FirstReadyJob returns a piece's oldest job that waits for a worker, or ErrNotFound.
func FirstReadyJob(tx *Tx, piece int64) (*ReadyJob, error) {
	return first(list[ReadyJob](tx, `select j.duty, w.kind, j.ready_at, coalesce((select reason from attempts where job_id = j.id and outcome = 'outage' order by id desc limit 1), ''),
			j.duty = 'vet' or `+checked+`
		from jobs j join pieces p on p.id = j.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		where j.piece_id = ? and j.status = 'ready' order by j.id limit 1`, piece))
}

// Able is a worker that could do a job, and whether it rests.
type Able struct {
	Paused string
	Until  *time.Time
}

// AbleWorkers lists the workers heard from since since that can do a duty for
// a kind of work, those that do not rest first.
func AbleWorkers(tx *Tx, since time.Time, kind, duty string) ([]Able, error) {
	return list[Able](tx, `select paused, paused_until from workers v where not revoked and last_seen > ?
		and exists (select 1 from worker_can c where c.worker_id = v.id and c.kind = ? and c.duty in ('', ?)) order by paused`, since, kind, duty)
}
