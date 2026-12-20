package store

import (
	"encoding/json"

	m "balto/internal/machine"
)

// What agents are shown, read for the tools they call.

// PieceInfo is what others may know of a piece: what it is for, and once it is
// accepted, its interface and description.
type PieceInfo struct {
	Piece       int64   `json:"piece"`
	Position    int     `json:"position,omitempty"`
	Title       string  `json:"title"`
	State       m.State `json:"state"`
	Interface   string  `json:"interface,omitempty"`
	Summary     string  `json:"summary,omitempty"`
	Description string  `json:"description,omitempty"`
}

const pieceInfo = `select p.id, coalesce(p.position, 0), ` + titled + `, p.state, coalesce(l.interface, ''), coalesce(d.summary, ''), coalesce(d.body, '')
	from pieces p left join plans l on l.id = p.plan_id and p.state = 'accepted'
	left join descriptions d on d.id = p.description_id and p.state = 'accepted' where `

// PiecesBefore lists the pieces that a piece comes after.
func PiecesBefore(tx *Tx, piece int64) ([]PieceInfo, error) {
	return list[PieceInfo](tx, pieceInfo+"p.id in (select after_id from piece_after where piece_id = ?) order by p.id", piece)
}

// PiecesOf lists the pieces that a piece was split into, but for withdrawn ones.
func PiecesOf(tx *Tx, parent int64) ([]PieceInfo, error) {
	return list[PieceInfo](tx, pieceInfo+"p.parent_id = ? and p.state <> 'withdrawn' order by p.id", parent)
}

// LastSplit returns the split of a piece that was approved last, or nil.
func LastSplit(tx *Tx, piece int64) (json.RawMessage, error) {
	s, err := first(list[json.RawMessage](tx, `select l.split from plans l where l.piece_id = ? and l.split is not null
		and exists (select 1 from verdicts v where v.plan_id = l.id and v.duty = 'plan_review' and v.passed) order by l.id desc limit 1`, piece))
	if err == ErrNotFound {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return *s, nil
}

// Reasons lists why a piece's work was sent back, oldest first, as far as it was
// charged to this role.
func Reasons(tx *Tx, piece int64, charged string) ([]string, error) {
	return list[string](tx, "select reason from transitions where piece_id = ? and charged = ? and reason <> '' order by id", piece, charged)
}

// SetupReasons lists why a setup piece was made, and why its recipes were refused, oldest first.
func SetupReasons(tx *Tx, piece int64, charged string) ([]string, error) {
	return list[string](tx, "select reason from transitions where piece_id = ? and reason <> '' and (charged = ? or event = 'created') order by id", piece, charged)
}

// Examples lists QA's example tests for a piece that have not been set aside,
// including those of a QA job that has not finished yet.
func Examples(tx *Tx, piece int64) ([]Test, error) {
	return list[Test](tx, `select t.* from tests t join pieces p on p.id = t.piece_id
		where p.id = ? and t.kind = 'example' and t.fair is not false and t.attempt_id = coalesce(p.tests_attempt,
			(select id from attempts where piece_id = p.id and duty = 'tests' and ended_at is null)) order by t.id`, piece)
}

// OwnTest is one of an auditor's own tests, and how it went.
type OwnTest struct {
	ID      int64  `json:"id"`
	Usable  bool   `json:"usable"` // false if it gives different results when repeated
	Passed  bool   `json:"passed"`
	Failure string `json:"failure,omitempty"`
	Got     string `json:"got,omitempty"`
}

// OwnTests returns how an audit's own tests that have been tried went on a result.
func OwnTests(tx *Tx, attempt int64, result *int64) ([]OwnTest, error) {
	return list[OwnTest](tx, `select t.id, t.valid, coalesce(o.passed, false), coalesce(o.failure, ''), coalesce(o.got, '') from tests t
		left join test_results o on o.test_id = t.id and o.run_id = (select max(r.id) from test_runs r join test_results x on x.run_id = r.id
			where x.test_id = t.id and r.result_id = ?)
		where t.attempt_id = ? and t.valid is not null order by t.id`, result, attempt)
}

// Recipe returns the recipe that a project was last proved to work with, or nil.
func Recipe(tx *Tx, project int64) (json.RawMessage, error) {
	r, err := first(list[json.RawMessage](tx, "select r.solution from projects j join results r on r.id = j.recipe_id where j.id = ?", project))
	if err == ErrNotFound {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return *r, nil
}

// Proves reports whether a test proves a requirement on a result: it is a test of
// that requirement that counts for the piece, or a usable one of this audit, and
// it passed on the result.
func Proves(tx *Tx, piece int64, result *int64, test int64, requirement int, audit int64) (bool, error) {
	return value[bool](tx, `select exists (select 1 from (select * from tests where attempt_id = ? and valid union all `+activeTests+`) t
		join test_results o on o.test_id = t.id and o.passed
		join test_runs r on r.id = o.run_id and r.result_id = ? where t.id = ? and t.requirement = ?)`, audit, piece, result, test, requirement)
}

// AnyActive reports whether any of these tests counts for a piece.
func AnyActive(tx *Tx, piece int64, tests []int64) (bool, error) {
	return value[bool](tx, "select exists (select 1 from ("+activeTests+") t where t.id in ?)", piece, tests)
}

// AuditFailures lists the failures of an audit's own fair and usable tests on a
// result, as impl may see them.
func AuditFailures(tx *Tx, audit int64, result *int64) ([]string, error) {
	return list[string](tx, `select 'requirement ' || t.requirement || ': ' || o.failure || ' (hidden test)' from tests t
		join test_results o on o.test_id = t.id and not o.passed join test_runs r on r.id = o.run_id and r.purpose = 'audit' and r.result_id = ?
		where t.attempt_id = ? and t.fair and t.valid order by t.id`, result, audit)
}

// LastFailure says how a test failed last, as impl may see it.
func LastFailure(tx *Tx, test int64) (string, error) {
	return value[string](tx, `select 'requirement ' || t.requirement || ': ' || o.failure || ' (hidden test, ruled fair)' from tests t
		join test_results o on o.test_id = t.id and not o.passed where t.id = ? order by o.run_id desc limit 1`, test)
}

// Rule records a ruling on a questioned test. A test that was at fault is set aside.
func Rule(tx *Tx, r Ruling) error {
	if err := Add(tx, &r); err != nil {
		return err
	}
	impl := r.Fault == "impl"
	_, err := tx.exec(`update tests set questioned = false, ruled = true, fair = fair and ?,
		unfair = case when ? then unfair else ? end where id = ?`, impl, impl, r.Reason, r.TestID)
	return err
}

// CountFailures counts one more failure of each of these tests that has no
// ruling yet, and marks those that have now failed twice as questioned. It
// reports whether any was.
func CountFailures(tx *Tx, tests []int64) (bool, error) {
	n, err := tx.exec("update tests set failed_times = failed_times + 1 where id in ? and not ruled", tests)
	if err != nil || n == 0 {
		return false, err
	}
	n, err = tx.exec("update tests set questioned = true where id in ? and not ruled and failed_times >= 2", tests)
	return n > 0, err
}

// TestsToCheck lists an attempt's tests that have not been compared with the spec
// yet, and are not known to be unusable.
func TestsToCheck(tx *Tx, attempt *int64) ([]Test, error) {
	return list[Test](tx, "select * from tests where attempt_id = ? and fair is null and valid is not false order by id", attempt)
}
