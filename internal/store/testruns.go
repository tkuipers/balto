package store

import "time"

// PutResult records how a test went in a run. If it is recorded already, again
// says whether this replaces it; otherwise the first stays.
func PutResult(tx *Tx, r TestResult, again bool) error {
	q := "insert into test_results (run_id, test_id, passed, failure, got) values (?, ?, ?, ?, ?) on conflict do nothing"
	if again {
		q = `insert into test_results (run_id, test_id, passed, failure, got) values (?, ?, ?, ?, ?)
			on conflict (run_id, test_id) do update set passed = excluded.passed, failure = excluded.failure, got = excluded.got`
	}
	_, err := tx.exec(q, r.RunID, r.TestID, r.Passed, r.Failure, r.Got)
	return err
}

// Waiting reports whether a test run is queued, or running past its lease.
func Waiting(tx *Tx, now time.Time) (bool, error) {
	return value[bool](tx, "select exists (select 1 from test_runs where status = 'queued' or (status = 'running' and lease_until <= ?))", now)
}

// checkedRun is true in SQL for a project w whose code may be run.
const claimable = `select t.id from test_runs t join pieces p on p.id = t.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
	where (r.status = 'active' or (r.status = 'planning' and p.kind = 'setup')) and ` + checked + `
		and (t.status = 'queued' or (t.status = 'running' and t.lease_until <= ?))
		and (t.purpose = 'proving' or not exists (select 1 from pieces q join runs u on u.id = q.run_id
			where u.project_id = r.project_id and q.kind = 'setup' and q.state not in ('accepted', 'withdrawn')))
		and (t.purpose <> 'landing' or not exists (select 1 from test_runs o join pieces q on q.id = o.piece_id join runs u on u.id = q.run_id
			where u.project_id = r.project_id and o.purpose = 'landing' and o.id <> t.id and o.status in ('queued', 'running')
				and ((o.id < t.id and u.status = 'active') or (o.status = 'running' and o.lease_until > ?))))
	order by t.id limit 1`

// ClaimRun takes the oldest test run that may start, and leases it until until.
// Nothing of a project is run until its code is checked, and nothing but a
// recipe's proof while its recipe is being worked out. A project lands one piece
// at a time, in the order they became ready. It returns ErrNotFound if none may start.
func ClaimRun(tx *Tx, now, until time.Time) (*TestRun, error) {
	id, err := value[int64](tx, claimable, now, now)
	if err != nil {
		return nil, err
	}
	if _, err := tx.exec("update test_runs set status = 'running', lease = lease + 1, lease_until = ? where id = ?", until, id); err != nil {
		return nil, err
	}
	return Get[TestRun](tx, id)
}

// RunGround is what a test run needs to know about its result and project.
type RunGround struct {
	Solution   []byte
	Failing    string
	Kind       string
	Project    int64
	Base, Stub string
	Finishing  bool   // the piece has pieces that are not withdrawn
	RecipeBase string // the commit that the project's recipe was proved on
	Recipe     []byte // the project's proved recipe, if any
}

func GroundOf(tx *Tx, result int64) (g RunGround, err error) {
	err = tx.one(`select r.solution, r.failing, j.kind, j.id, p.base, p.stub, exists (select 1 from pieces where parent_id = p.id and state <> 'withdrawn'),
			j.recipe_base, (select solution from results where id = j.recipe_id)
		from results r join pieces p on p.id = r.piece_id
		join runs u on u.id = p.run_id join projects j on j.id = u.project_id where r.id = ?`, []any{result},
		&g.Solution, &g.Failing, &g.Kind, &g.Project, &g.Base, &g.Stub, &g.Finishing, &g.RecipeBase, &g.Recipe)
	return
}

// WrongAnswers lists the wrong answers of a piece's current breaker, by id.
func WrongAnswers(tx *Tx, piece int64) ([]WrongAnswer, error) {
	return list[WrongAnswer](tx, "select a.* from wrong_answers a join pieces p on p.wrong_attempt = a.attempt_id where p.id = ? order by a.id", piece)
}

// Tested lists the numbers of the requirements of a piece's latest spec that code can test.
func Tested(tx *Tx, piece int64) ([]int, error) {
	return list[int](tx, `select number from requirements where not judged and spec_id =
		(select id from specs where piece_id = ? order by version desc limit 1) order by number`, piece)
}

// FinishRun ends a test run, if this lease of it still counts. It reports whether it did.
func FinishRun(tx *Tx, id int64, lease int, status string, now time.Time) (bool, error) {
	n, err := SetWhere[TestRun](tx, Where{"id": id, "lease": lease, "status": "running"}, Fields{"status": status, "ended_at": now})
	return n > 0, err
}
