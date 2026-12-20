package store

// LandedOn returns the commit that Balto made a landing of a project on, for the
// landing that made this commit, or ErrNotFound if Balto did not make it.
func LandedOn(tx *Tx, project int64, commit string) (string, error) {
	return value[string](tx, `select l.base from landings l join pieces p on p.id = l.piece_id join runs r on r.id = p.run_id
		where r.project_id = ? and l."commit" = ? and l.base <> '' order by l.id desc limit 1`, project, commit)
}

// OpenSetup returns a project's first setup piece that is still at work, in a run
// that is not over, or ErrNotFound.
func OpenSetup(tx *Tx, project int64) (int64, error) {
	return value[int64](tx, `select p.id from pieces p join runs r on r.id = p.run_id where r.project_id = ? and p.kind = 'setup'
		and p.state not in ('accepted', 'withdrawn') and r.status in ('planning', 'active', 'paused') order by p.id limit 1`, project)
}

// RunForSetup returns the run of a project that a new setup piece goes in: the
// latest that is not over, preferring one that is not paused. ErrNotFound if none.
func RunForSetup(tx *Tx, project int64) (int64, error) {
	return value[int64](tx, `select id from runs where project_id = ? and status in ('planning', 'active', 'paused')
		order by status = 'paused', id desc limit 1`, project)
}

// Flag returns the latest concern about a project that waits for the user, or ErrNotFound.
func Flag(tx *Tx, project int64) (*Concern, error) {
	return first(list[Concern](tx, `select c.* from concerns c join pieces p on p.id = c.piece_id
		where c.project_id = ? and c.cleared_at is null and p.state = 'flagged' order by c.id desc limit 1`, project))
}
