package store

import "time"

// Titled is SQL for the title of piece p: its latest spec's.
const titled = "coalesce((select title from specs where piece_id = p.id order by version desc limit 1), 'a new spec')"

// Setting is what a piece belongs to.
type Setting struct {
	RunID, ProjectID int64
	RunStatus        string
	Work             string // the project's kind of work
	Unchecked        bool   // the project's code has commits that nobody has checked
}

// SettingOf reads the run and project of a piece.
func SettingOf(tx *Tx, piece int64) (s Setting, err error) {
	err = tx.one(`select r.id, r.project_id, r.status, j.kind, j.kind <> 'toy' and not (j.trusted <> '' and j.trusted = j.seen)
		from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id where p.id = ?`, []any{piece},
		&s.RunID, &s.ProjectID, &s.RunStatus, &s.Work, &s.Unchecked)
	return
}

// Waits reports whether a piece comes after one that is not accepted yet, and
// whether it has pieces of its own that are not withdrawn.
func Waits(tx *Tx, piece int64) (blocked, split bool, err error) {
	err = tx.one(`select exists (select 1 from piece_after a join pieces b on b.id = a.after_id where a.piece_id = ? and b.state <> 'accepted'),
		exists (select 1 from pieces where parent_id = ? and state <> 'withdrawn')`, []any{piece, piece}, &blocked, &split)
	return
}

// LatestSpec returns a piece's latest spec, and the numbers of its requirements
// that code cannot test. It returns ErrNotFound if the piece has no spec.
func LatestSpec(tx *Tx, piece int64) (spec int64, judged []int, err error) {
	if err = tx.one("select id from specs where piece_id = ? order by version desc limit 1", []any{piece}, &spec); err != nil {
		return
	}
	judged, err = list[int](tx, "select number from requirements where spec_id = ? and judged order by number", spec)
	return
}

// LiveJobs lists a piece's jobs that are ready or leased.
func LiveJobs(tx *Tx, piece int64) ([]Job, error) {
	return Find[Job](tx, Where{"piece_id": piece, "status": []string{"ready", "leased"}}, "id")
}

// HasWork reports whether a project already has work in it: any code, or a goal
// that is not withdrawn.
func HasWork(tx *Tx, project int64) (bool, error) {
	return value[bool](tx, `select exists (select 1 from projects where id = ? and kind <> 'toy') or exists (select 1 from pieces o
		join runs r on r.id = o.run_id where r.project_id = ? and o.kind = 'goal' and o.state <> 'withdrawn')`, project, project)
}

// EndJob ends a piece's live job of this duty and slot, with its live attempt.
func EndJob(tx *Tx, piece int64, duty string, slot int, status, outcome, reason string, now time.Time) error {
	if _, err := tx.exec(`update attempts set ended_at = ?, outcome = ?, reason = ? where ended_at is null and job_id =
		(select id from jobs where piece_id = ? and duty = ? and slot = ? and status in ('ready', 'leased'))`,
		now, outcome, reason, piece, duty, slot); err != nil {
		return err
	}
	_, err := tx.exec("update jobs set status = ? where piece_id = ? and duty = ? and slot = ? and status in ('ready', 'leased')",
		status, piece, duty, slot)
	return err
}

// Requeue ends the live attempt at a piece's live job of this duty and slot,
// and offers the job again at ready. It returns how often the job was lost or
// hit an outage before, counting this time.
func Requeue(tx *Tx, piece int64, duty string, slot int, outcome, reason, avoid string, now time.Time, ready func(lost int) time.Time) error {
	var job int64
	if err := tx.one("select id from jobs where piece_id = ? and duty = ? and slot = ? and status in ('ready', 'leased')",
		[]any{piece, duty, slot}, &job); err != nil {
		return err
	}
	if _, err := tx.exec("update attempts set ended_at = ?, outcome = ?, reason = ? where job_id = ? and ended_at is null",
		now, outcome, reason, job); err != nil {
		return err
	}
	lost, err := Count[Attempt](tx, Where{"job_id": job, "outcome": []string{"lost", "outage"}})
	if err != nil {
		return err
	}
	return Set[Job](tx, job, Fields{"status": "ready", "ready_at": ready(lost), "avoid": avoid})
}

// KeepRecipe makes a result the project's proved recipe, from now on.
func KeepRecipe(tx *Tx, project, result int64, base string) error {
	_, err := tx.exec("update projects set recipe_id = ?, recipe_base = ?, recipe_version = recipe_version + 1 where id = ?", result, base, project)
	return err
}

// AllPiecesDone reports whether every piece of a piece is accepted or withdrawn.
func AllPiecesDone(tx *Tx, parent int64) (bool, error) {
	return value[bool](tx, "select not exists (select 1 from pieces where parent_id = ? and state not in ('accepted', 'withdrawn'))", parent)
}
