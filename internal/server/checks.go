package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	m "balto/internal/machine"
)

// testsToCheck returns the tests that this job compares with the spec.
func (c *call) testsToCheck(ctx context.Context) ([]TestCase, error) {
	attempt := c.p.TestsAttempt
	if c.a.Key == m.AuditTests {
		attempt = c.p.AuditAttempt
	}
	rows, err := c.tx.Query(ctx, "select id, kind, requirement, body, already_passes from tests where attempt_id = $1 and fair is null and valid is not false order by id", attempt)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TestCase])
}

// SetAside is a test that asks for something the spec does not settle.
type SetAside struct {
	Test   int64  `json:"test"`
	Reason string `json:"reason"`
}

func (c *call) submitTestCheck(ctx context.Context, args []byte) (any, error) {
	var in struct {
		SetAside []SetAside `json:"set_aside"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	tests, err := c.testsToCheck(ctx)
	if err != nil {
		return nil, err
	}
	unfair := map[int64]string{}
	for _, s := range in.SetAside {
		if !slices.ContainsFunc(tests, func(t TestCase) bool { return t.ID == s.Test }) {
			return nil, refuse("bad_arguments", "test %d is not one of those to check", s.Test)
		}
		if strings.TrimSpace(s.Reason) == "" {
			return nil, refuse("bad_arguments", "say why test %d is unfair", s.Test)
		}
		if e := tooLong("the reason", s.Reason, objectionWords); e != nil {
			return nil, e
		}
		unfair[s.Test] = s.Reason
	}
	var told []string
	for _, t := range tests {
		why, bad := unfair[t.ID]
		if _, err := c.tx.Exec(ctx, "update tests set fair = $2, unfair = $3, checked_by = $4 where id = $1", t.ID, !bad, why, c.a.ID); err != nil {
			return nil, err
		}
		if bad {
			told = append(told, fmt.Sprintf("test %d was set aside: %s", t.ID, why))
		}
	}
	if c.a.Key == m.AuditTests {
		return none{}, c.endAudit(ctx, *c.p.AuditAttempt)
	}
	lacking, err := c.untested(ctx)
	if err != nil {
		return nil, err
	}
	if lacking != 0 {
		told = append(told, fmt.Sprintf("requirement %d has no test left", lacking))
		return none{}, c.apply(ctx, m.TestsUnfair, 0, strings.Join(told, "; "))
	}
	return none{}, c.apply(ctx, m.TestsFair, 0, strings.Join(told, "; "))
}

// untested returns a requirement that no test covers any more, or 0.
func (c *call) untested(ctx context.Context) (int, error) {
	tested, _, err := c.tested(ctx)
	if err != nil {
		return 0, err
	}
	rows, err := c.tx.Query(ctx, "select distinct requirement from ("+engine.ActiveTests+") t", c.p.ID)
	if err != nil {
		return 0, err
	}
	have, err := pgx.CollectRows(rows, pgx.RowTo[int])
	covered := map[int]bool{}
	for _, r := range have {
		covered[r] = true
	}
	return missing(tested, covered), err
}

// endAudit decides an audit, once it is known which of its own tests are fair.
func (c *call) endAudit(ctx context.Context, audit int64) error {
	var v Verdict
	if err := c.tx.QueryRow(ctx, "select passed, reason, evidence, closes from verdicts where attempt_id = $1", audit).
		Scan(&v.Pass, &v.Reason, &v.Evidence, &v.Closes); err != nil {
		return err
	}
	rows, err := c.tx.Query(ctx, `select 'requirement ' || t.requirement || ': ' || o.failure || ' (hidden test)' from tests t
		join test_results o on o.test_id = t.id and not o.passed join test_runs r on r.id = o.run_id and r.purpose = 'audit' and r.result_id = $2
		where t.attempt_id = $1 and t.fair and t.valid order by t.id`, audit, c.p.ResultID)
	if err != nil {
		return err
	}
	failed, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	rows, err = c.tx.Query(ctx, "select body from objections where raised_by = $1 order by id", audit)
	if err != nil {
		return err
	}
	objections, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(failed) > 0 || len(objections) > 0 {
		if _, err := c.tx.Exec(ctx, "update verdicts set passed = false where attempt_id = $1", audit); err != nil {
			return err
		}
		said := slices.Concat(failed, objections)
		if v.Reason != "" && len(objections) > 0 {
			said = append([]string{v.Reason}, said...)
		}
		return c.apply(ctx, m.AuditFailed, 0, strings.Join(said, "; "))
	}

	// What is left is a pass, or a failure that rested only on unfair tests.
	proven := v.Pass
	if proven {
		tested, _, err := c.tested(ctx)
		if err != nil {
			return err
		}
		covered := map[int]bool{}
		for _, e := range v.Evidence {
			var good bool
			if err := c.tx.QueryRow(ctx, "select exists (select from ("+engine.ActiveTests+") t where t.id = any($2))", c.p.ID, e.Tests).Scan(&good); err != nil {
				return err
			}
			covered[e.Requirement] = covered[e.Requirement] || good
		}
		proven = missing(tested, covered) == 0
	}
	if !proven {
		if _, err := c.tx.Exec(ctx, "update verdicts set passed = false where attempt_id = $1", audit); err != nil {
			return err
		}
		return c.apply(ctx, m.AuditVoid, 0, "the verdict rested on tests that were set aside")
	}
	for _, o := range v.Closes {
		if _, err := c.tx.Exec(ctx, "update objections set closed_by = $2, evidence = $3 where id = $1", o.Objection, audit, o.Evidence); err != nil {
			return err
		}
	}
	return c.apply(ctx, m.AuditPassed, 0, v.Reason)
}

// RulingOn says whether a test or the work is at fault.
type RulingOn struct {
	Test   int64  `json:"test"`
	Fault  string `json:"fault"` // "test" or "impl"
	Quote  string `json:"quote"` // the words of the spec that decide it
	Reason string `json:"reason"`
}

func (c *call) submitRuling(ctx context.Context, args []byte) (any, error) {
	var in struct {
		Rulings []RulingOn `json:"rulings"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	open, err := ids(ctx, c.tx, "select id from tests where piece_id = $1 and questioned order by id", c.p.ID)
	if err != nil {
		return nil, err
	}
	spec, err := c.s.spec(ctx, c.tx, c.p.SpecID)
	if err != nil {
		return nil, err
	}
	squash := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	words := spec.Title + " " + spec.OutOfScope
	for _, r := range spec.Requirements {
		words += " " + r.Text
	}
	words = squash(words)
	var blamed []string
	for _, r := range in.Rulings {
		i := slices.Index(open, r.Test)
		if i < 0 {
			return nil, refuse("bad_arguments", "there is nothing to rule on for test %d", r.Test)
		}
		open = slices.Delete(open, i, i+1)
		if r.Fault != "test" && r.Fault != "impl" {
			return nil, refuse("bad_arguments", "the fault is either test or impl")
		}
		if q := squash(r.Quote); q == "" || !strings.Contains(words, q) {
			return nil, refuse("bad_quote", "quote the exact words of the spec that decide test %d", r.Test)
		}
		if e := tooLong("the reason", r.Reason, rulingWords); e != nil {
			return nil, e
		}
		if _, err := c.tx.Exec(ctx, "insert into rulings values ($1, $2, $3, $4, $5)", c.a.ID, r.Test, r.Fault, r.Quote, r.Reason); err != nil {
			return nil, err
		}
		if _, err := c.tx.Exec(ctx, `update tests set questioned = false, ruled = true, fair = fair and $2,
			unfair = case when $2 then unfair else $3 end where id = $1`, r.Test, r.Fault == "impl", r.Reason); err != nil {
			return nil, err
		}
		if r.Fault == "impl" {
			var what string
			if err := c.tx.QueryRow(ctx, `select 'requirement ' || t.requirement || ': ' || o.failure || ' (hidden test, ruled fair)' from tests t
				join test_results o on o.test_id = t.id and not o.passed where t.id = $1 order by o.run_id desc limit 1`, r.Test).Scan(&what); err != nil {
				return nil, err
			}
			blamed = append(blamed, what)
		}
	}
	if len(open) > 0 {
		return nil, refuse("bad_arguments", "test %d needs a ruling too", open[0])
	}
	lacking, err := c.untested(ctx)
	if err != nil {
		return nil, err
	}
	ev := m.Event{Kind: m.RuledImpl, NeedTests: lacking != 0}
	reason := strings.Join(blamed, "; ")
	if len(blamed) == 0 {
		ev.Kind, reason = m.RuledTest, "the test was wrong, not the work"
	}
	return none{}, engine.Apply(ctx, c.tx, c.p, engine.Change{Event: ev, Attempt: c.a.ID, Reason: reason}, c.s.now())
}
