package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/store"
)

// testsToCheck returns the tests that this job compares with the spec.
func (c *call) testsToCheck(ctx context.Context) ([]TestCase, error) {
	attempt := c.p.TestsAttempt
	if c.a.Key == m.AuditTests {
		attempt = c.p.AuditAttempt
	}
	return testCases(store.TestsToCheck(c.tx, attempt))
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
		if err := store.Set[store.Test](c.tx, t.ID, store.Fields{"fair": !bad, "unfair": why, "checked_by": c.a.ID}); err != nil {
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
	have, err := store.ActiveTests(c.tx, c.p.ID)
	covered := map[int]bool{}
	for _, t := range have {
		covered[t.Requirement] = true
	}
	return missing(tested, covered), err
}

// endAudit decides an audit, once it is known which of its own tests are fair.
func (c *call) endAudit(ctx context.Context, audit int64) error {
	row, err := store.First[store.Verdict](c.tx, store.Where{"attempt_id": audit})
	if err != nil {
		return err
	}
	v := Verdict{Pass: row.Passed, Reason: row.Reason}
	if err := json.Unmarshal(row.Evidence, &v.Evidence); err != nil {
		return err
	}
	if err := json.Unmarshal(row.Closes, &v.Closes); err != nil {
		return err
	}
	failed, err := store.AuditFailures(c.tx, audit, c.p.ResultID)
	if err != nil {
		return err
	}
	raised, err := store.Find[store.Objection](c.tx, store.Where{"raised_by": audit}, "id")
	if err != nil {
		return err
	}
	var objections []string
	for _, o := range raised {
		objections = append(objections, o.Body)
	}
	fail := func() error {
		_, err := store.SetWhere[store.Verdict](c.tx, store.Where{"attempt_id": audit}, store.Fields{"passed": false})
		return err
	}
	if len(failed) > 0 || len(objections) > 0 {
		if err := fail(); err != nil {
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
			good, err := store.AnyActive(c.tx, c.p.ID, e.Tests)
			if err != nil {
				return err
			}
			covered[e.Requirement] = covered[e.Requirement] || good
		}
		proven = missing(tested, covered) == 0
	}
	if !proven {
		if err := fail(); err != nil {
			return err
		}
		return c.apply(ctx, m.AuditVoid, 0, "the verdict rested on tests that were set aside")
	}
	for _, o := range v.Closes {
		if err := store.Set[store.Objection](c.tx, o.Objection, store.Fields{"closed_by": audit, "evidence": o.Evidence}); err != nil {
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
	questioned, err := store.Find[store.Test](c.tx, store.Where{"piece_id": c.p.ID, "questioned": true}, "id")
	if err != nil {
		return nil, err
	}
	var open []int64
	for _, q := range questioned {
		open = append(open, q.ID)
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
		if err := store.Rule(c.tx, store.Ruling{AttemptID: c.a.ID, TestID: r.Test, Fault: r.Fault, Quote: r.Quote, Reason: r.Reason}); err != nil {
			return nil, err
		}
		if r.Fault == "impl" {
			what, err := store.LastFailure(c.tx, r.Test)
			if err != nil {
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
	return none{}, engine.Apply(c.tx, c.p, engine.Change{Event: ev, Attempt: c.a.ID, Reason: reason}, c.s.now())
}
