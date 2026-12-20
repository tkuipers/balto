package store

import (
	"fmt"
	"strings"
)

// activeTests selects the tests that count for piece ?: QA's current ones, and
// every auditor test that gives steady results. All of them must have passed the
// check that they ask only for what the spec says.
const activeTests = `select t.* from tests t join pieces p on p.id = t.piece_id
	where t.piece_id = ? and t.fair and (t.attempt_id = p.tests_attempt or t.valid)`

// ActiveTests lists the tests that count for a piece, by id.
func ActiveTests(tx *Tx, piece int64) ([]Test, error) {
	return list[Test](tx, "select * from ("+activeTests+") t order by id", piece)
}

type rule struct{ problem, sql string }

// The final check, each problem with SQL that is true when it is there. Every ? is the piece.
var (
	acceptChecks = []rule{
		{"there is no current result", `select not exists (select 1 from pieces p join results r on r.id = p.result_id and r.piece_id = p.id where p.id = ?)`},
		{"the plan was not approved", `select not exists (select 1 from pieces p join verdicts v on v.plan_id = p.plan_id and v.duty = 'plan_review' and v.passed where p.id = ?)`},
		{"a requirement has no test", `select exists (select 1 from requirements q where not q.judged
			and q.spec_id = (select id from specs where piece_id = ? order by version desc limit 1)
			and not exists (select 1 from (` + activeTests + `) t where t.requirement = q.number))`},
		{"the tests were not tested against wrong answers", `select not exists (select 1 from pieces p join runs u on u.id = p.run_id join projects j on j.id = u.project_id
			join test_runs r on r.piece_id = p.id and r.purpose = case j.kind when 'toy' then 'testing' else 'breaking' end and r.status = 'passed'
				and r.result_id = p.result_id and r.tests_attempt = p.tests_attempt where p.id = ?)`},
		{"a test has not passed on this result", `select exists (select 1 from (` + activeTests + `) t where not exists (
			select 1 from test_results o join test_runs r on r.id = o.run_id join pieces p on p.id = r.piece_id
			where o.test_id = t.id and o.passed and r.purpose = 'landing' and r.status = 'passed' and r.result_id = p.result_id))`},
		{"a judged requirement lacks two passing judges", `select exists (select 1 from requirements q where q.judged
			and q.spec_id = (select id from specs where piece_id = ? order by version desc limit 1)
			and 2 > (select count(distinct v.slot) from verdicts v join pieces p on p.id = v.piece_id
				where p.id = ? and v.duty = 'judge' and v.passed and v.result_id = p.result_id and v.slot / 2 = q.number))`},
		{"the audit did not pass on this result", `select not exists (select 1 from pieces p join verdicts v on v.piece_id = p.id
			and v.duty = 'audit' and v.passed and v.result_id = p.result_id where p.id = ?)`},
		{"the audit's own tests were not checked", `select exists (select 1 from tests t join pieces p on p.id = t.piece_id and t.attempt_id = p.audit_attempt
			where p.id = ? and t.valid and t.fair is null)`},
		{"a test is waiting for a ruling", `select exists (select 1 from tests where piece_id = ? and questioned)`},
		{"the description was not checked", `select not exists (select 1 from pieces p join descriptions d on d.id = p.description_id and d.result_id = p.result_id
			join verdicts v on v.description_id = d.id and v.duty = 'check_description' and v.passed where p.id = ?)`},
		{"an objection is open", `select exists (select 1 from objections where piece_id = ? and closed_by is null)`},
		{"the run was cancelled", `select r.status = 'cancelled' from runs r join pieces p on p.run_id = r.id where p.id = ?`},
		{"a piece of it is not accepted", `select exists (select 1 from pieces where parent_id = ? and state not in ('accepted', 'withdrawn'))`},
		{"a piece that it comes after is not accepted", `select exists (select 1 from piece_after a join pieces b on b.id = a.after_id where a.piece_id = ? and b.state <> 'accepted')`},
		{"the project has no proved recipe", `select j.kind <> 'toy' and j.recipe_id is null from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id where p.id = ?`},
	}
	setupChecks = []rule{
		{"there is no current recipe", `select not exists (select 1 from pieces p join results r on r.id = p.result_id and r.piece_id = p.id where p.id = ?)`},
		{"the server has not proved the recipe", `select not exists (select 1 from pieces p join test_runs r on r.piece_id = p.id and r.purpose = 'proving'
			and r.status = 'passed' and r.result_id = p.result_id where p.id = ?)`},
		{"the run was cancelled", `select r.status = 'cancelled' from runs r join pieces p on p.run_id = r.id where p.id = ?`},
	}
)

// AcceptProblems reads the stored evidence for a piece afresh and lists what is
// missing. It ignores the piece's state and flags, so that a mistake in the
// state machine cannot get anything accepted.
func AcceptProblems(tx *Tx, piece int64) ([]string, error) {
	p, err := Get[Piece](tx, piece)
	if err != nil {
		return nil, err
	}
	checks := acceptChecks
	if p.Kind == "setup" {
		checks = setupChecks
	}
	var found []string
	for _, c := range checks {
		var bad bool
		args := make([]any, strings.Count(c.sql, "?"))
		for i := range args {
			args[i] = piece
		}
		if err := tx.one(c.sql, args, &bad); err != nil {
			return nil, fmt.Errorf("checking whether %s: %w", c.problem, err)
		}
		if bad {
			found = append(found, c.problem)
		}
	}
	return found, nil
}

// RequirementTests is how each requirement of a spec was checked: by how many
// of a piece's tests that count, from QA and from auditors.
type RequirementTests struct {
	Number  int
	Text    string
	Judged  bool
	QA      int
	Auditor int
}

func TestsByRequirement(tx *Tx, piece, spec int64) ([]RequirementTests, error) {
	return list[RequirementTests](tx, `select q.number, q.text, q.judged,
			(select count(*) from (`+activeTests+`) t where t.requirement = q.number and t.kind in ('example', 'hidden')),
			(select count(*) from (`+activeTests+`) t where t.requirement = q.number and t.kind in ('blind', 'targeted'))
		from requirements q where q.spec_id = ? order by q.number`, piece, piece, spec)
}

// PassedChecks lists the duty and independence of every passing verdict on a
// piece's plan, result or description, oldest first.
func PassedChecks(tx *Tx, piece int64, plan, result, desc *int64) ([]Verdict, error) {
	return list[Verdict](tx, `select * from verdicts where piece_id = ? and passed
		and (plan_id = ? or result_id = ? or description_id = ?) order by id`, piece, plan, result, desc)
}
