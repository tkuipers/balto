package server_test

import (
	"testing"

	m "balto/internal/machine"
	"balto/internal/server"
)

func TestBudget(t *testing.T) {
	r := newRig(t)
	session := r.connect("w", strongA, cheapA, strongB)
	run, _ := r.start(spec)
	why := func() string {
		t.Helper()
		needs, err := r.Needs(ctx)
		r.ok(err)
		for _, n := range needs {
			if n.Kind == "budget" {
				return n.What
			}
		}
		return ""
	}
	pay := func(j server.Job, usd float64) {
		t.Helper()
		r.ok(r.Ended(ctx, server.EndedRequest{Session: session, Token: j.Token, Why: server.EndFinished, Used: server.Used{CostUSD: usd}}))
	}
	if code(r.SetBudget(ctx, "nobody", 5)) != "not_found" || code(r.SetBudget(ctx, "p", -1)) != "bad_request" {
		t.Error("a bad budget was taken")
	}
	r.ok(r.SetBudget(ctx, "p", 0.5)) // less than one agent may cost
	if len(r.claim(session)) != 0 || why() == "" {
		t.Fatal("started an agent that the budget does not allow")
	}
	r.ok(r.SetBudget(ctx, "p", 5))
	design := r.claim(session)[m.Design]
	r.do(session, design, "")
	pay(design, 0.5)
	review := r.claim(session)[m.PlanReview]
	r.do(session, review, "")
	pay(review, 1.5)

	// Three jobs are ready, but there is 3 left, and an agent has cost as much as 1.5.
	if jobs := r.claim(session); len(jobs) != 2 {
		t.Fatalf("%d agents started, instead of 2", len(jobs))
	}
	if why() == "" {
		t.Error("nobody is told that the budget holds up the third")
	}
	if o, err := r.Overview(ctx); err != nil || len(o.Queue) != 1 || o.Queue[0].Why != "over budget" {
		t.Errorf("queue: %+v %v", o.Queue, err)
	}
	u, err := r.Usage(ctx)
	r.ok(err)
	if len(u.Budgets) != 1 || u.Budgets[0].Spent != 2 || u.Budgets[0].Budget != 5 {
		t.Errorf("%+v", u.Budgets)
	}
	r.ok(r.SetBudget(ctx, "p", 0))
	if why() != "" || len(r.claim(session)) != 1 {
		t.Error("still held up without a limit")
	}

	// An agent that was stopped counts as an average one.
	r.ok(r.SetRun(ctx, run, "stop"))
	r.ok(r.SetBudget(ctx, "p", 100))
	if u, err = r.Usage(ctx); err != nil || u.Budgets[0].Spent != 5 {
		t.Errorf("3 stopped agents at 1 each, and 2 spent: %+v %v", u.Budgets, err)
	}
}
