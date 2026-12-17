package server_test

import (
	"strings"
	"testing"

	m "balto/internal/machine"
	"balto/internal/server"
)

func TestEveryDutyHasOneDesk(t *testing.T) {
	seen := map[m.Duty]int{}
	for _, d := range server.Desks {
		for _, x := range d.Duties {
			seen[x]++
		}
	}
	for _, d := range append(append([]m.Duty{}, m.Duties...), m.PlanDuties...) {
		if seen[d] != 1 {
			t.Errorf("%s is at %d desks", d, seen[d])
		}
	}
}

func TestOverview(t *testing.T) {
	r := newRig(t)
	desk := func(o server.Overview, name string) server.DeskLine {
		for _, d := range o.Desks {
			if d.Name == name {
				return d
			}
		}
		t.Fatalf("no desk %s", name)
		return server.DeskLine{}
	}
	look := func() server.Overview {
		t.Helper()
		o, err := r.Overview(t.Context())
		r.ok(err)
		return o
	}
	if o := look(); len(o.Desks) != len(server.Desks) || len(o.Queue) != 0 || o.UserActed != nil {
		t.Fatalf("an empty server shows %+v", o)
	}
	session := r.connect("w", strongA, cheapA, strongB)
	_, piece := r.start(spec)
	o := look()
	if p := o.Projects[0]; p.Open != 1 || len(p.Runs) != 1 || p.Runs[0].Title != spec.Title {
		t.Errorf("project: %+v", p)
	}
	if len(o.Queue) != 1 || o.Queue[0].Desk != "architect" || o.Queue[0].Title != spec.Title || desk(o, "architect").Waiting != 1 {
		t.Fatalf("the plan is not in the queue: %+v", o.Queue)
	}
	job := r.claim(session)[m.Design]
	r.ok(r.Doing(t.Context(), session, job.Token, "", "reading the spec"))
	r.ok(r.Doing(t.Context(), session, job.Token, "failed", ""))
	r.ok(r.Doing(t.Context(), session, job.Token, "said", strings.Repeat("a", 3000)))
	if code(r.Doing(t.Context(), session, job.Token, "sang", "la")) != "bad_request" {
		t.Error("an unknown kind was taken")
	}
	o = look()
	if w := desk(o, "architect").Working; len(w) != 1 || w[0].Doing != "reading the spec" || w[0].Attempt != job.Attempt || len(o.Queue) != 0 {
		t.Fatalf("the architect is not shown at work: %+v", w)
	}
	if len(o.Workers) != 1 || o.Workers[0].Busy != 1 || !o.Workers[0].Live {
		t.Errorf("workers: %+v", o.Workers)
	}
	log, err := r.AgentLog(t.Context(), job.Attempt)
	r.ok(err)
	if len(log.Steps) != 2 || !log.Steps[0].Failed || log.Steps[1].Kind != "said" || len(log.Steps[1].Text) > 2010 || log.Desk != "architect" || log.Try != 1 {
		t.Errorf("log: %+v", log)
	}
	d, err := r.Desk(t.Context(), "architect")
	r.ok(err)
	if len(d.Working) != 1 || len(d.Done) != 0 {
		t.Errorf("desk: %+v", d)
	}
	if _, err := r.Desk(t.Context(), "nobody"); code(err) != "not_found" {
		t.Error("there is a desk called nobody")
	}

	r.do(session, job, "")
	r.finish(session, piece)
	o = look()
	if o.Landed != 1 || desk(o, "builder").Done != 1 || o.Projects[0].Accepted != 1 || o.Projects[0].Open != 0 {
		t.Errorf("after landing: %+v", o)
	}
	p, err := r.Piece(t.Context(), piece)
	r.ok(err)
	if len(p.Proof) != len(spec.Requirements) || p.Project == "" {
		t.Fatalf("proof: %+v", p.Proof)
	}
	for _, x := range p.Proof {
		if !x.Built || !x.Audited || x.Judged != (len(x.Tests) == 0) || x.Broken == x.Judged {
			t.Errorf("accepted, but requirement %d is not proven: %+v", x.Number, x)
		}
	}
	if text, err := r.Solution(t.Context(), piece); err != nil || text == "" {
		t.Errorf("solution: %q %v", text, err)
	}
	if d, err = r.Desk(t.Context(), "builder"); err != nil || d.Pieces != 1 || d.OneGo != 1 || len(d.Done) != 1 || d.Done[0].Redone {
		t.Errorf("builder: %+v %v", d, err)
	}
}
