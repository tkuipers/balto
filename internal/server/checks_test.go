package server_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	m "balto/internal/machine"
	"balto/internal/server"
	"balto/internal/worker"
)

func (r *rig) events(piece int64) string {
	r.Helper()
	d, err := r.Piece(ctx, piece)
	r.ok(err)
	var e []string
	for _, h := range d.History {
		e = append(e, h.Event)
	}
	return strings.Join(e, " ")
}

// all claims every job on offer and does each in the way given for its duty.
func (r *rig) all(session string, how map[m.Duty]string) {
	r.Helper()
	jobs, err := r.Claim(ctx, session, 20)
	r.ok(err)
	for _, j := range jobs {
		r.do(session, j, how[j.Duty])
	}
	r.tests()
	r.clock = r.clock.Add(time.Minute)
}

func (r *rig) reach(session string, piece int64, st m.State, how map[m.Duty]string) {
	r.Helper()
	for range 40 {
		if r.state(piece) == st {
			return
		}
		r.all(session, how)
	}
	r.Fatalf("never reached %s; %s", st, r.events(piece))
}

// A test that asks for more than the spec says is set aside, and impl never hears of it.
func TestUnfairTestIsSetAside(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	r.reach(w, piece, m.Accepted, map[m.Duty]string{m.Tests: worker.DoUnfair})
	d, _ := r.Piece(ctx, piece)
	if len(d.Failed) != 0 {
		t.Fatalf("somebody was blamed: %v", d.Failed)
	}
	if e := r.events(piece); strings.Contains(e, "solution_failed") || strings.Contains(e, "questioned") {
		t.Fatal(e)
	}
}

// When only unfair tests cover a requirement, QA writes others.
func TestUnfairTestsAreReplaced(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	r.do(w, r.until(w, m.Tests), worker.DoBad)
	r.all(w, nil)
	d, _ := r.Piece(ctx, piece)
	if d.Failed[m.QA] != 1 || !strings.Contains(r.events(piece), "tests_unfair") {
		t.Fatalf("%v %s", d.Failed, r.events(piece))
	}
	r.clock = r.clock.Add(time.Minute)
	if a := r.tool(w, r.claim(w)[m.Tests], "get_piece", nil); !strings.Contains(string(a.Result), "the spec does not say this") {
		t.Fatalf("QA was not told why: %s", a.Result)
	}
}

// An unfair test that its checker missed fails twice, and is then ruled on.
func TestRulings(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	missed := map[m.Duty]string{m.Tests: worker.DoUnfair, m.CheckTests: worker.DoBad}
	r.reach(w, piece, m.Arbitration, missed)
	d, _ := r.Piece(ctx, piece)
	if d.Failed[m.Impl] != 1 {
		t.Fatalf("impl should be charged for the first failure only: %v", d.Failed)
	}
	j := r.claim(w)[m.Ruling]
	var v server.PieceView
	r.ok(json.Unmarshal(r.tool(w, j, "get_piece", nil).Result, &v))
	if len(v.Tests) != 1 || len(v.Solution) == 0 {
		t.Fatalf("%+v", v)
	}
	id := v.Tests[0].ID
	rule := func(fault, quote string) map[string]any {
		return map[string]any{"rulings": []server.RulingOn{{Test: id, Fault: fault, Quote: quote, Reason: "because"}}}
	}
	r.refused(r.tool(w, j, "submit_ruling", map[string]any{}), "bad_arguments")
	r.refused(r.tool(w, j, "submit_ruling", rule("nobody", "ex1=out1")), "bad_arguments")
	r.refused(r.tool(w, j, "submit_ruling", rule("test", "words that are not there")), "bad_quote")
	if a := r.tool(w, j, "submit_ruling", rule("test", "ex1=out1")); !a.OK {
		t.Fatal(a.Error)
	}
	// The same work is tested again, without that test.
	r.reach(w, piece, m.Accepted, nil)
	if e := r.events(piece); strings.Count(e, "result_submitted") != 2 || !strings.Contains(e, "ruled_test testing_passed") {
		t.Fatal(e)
	}
}

// A fair test that fails twice is confirmed once, and not questioned again.
func TestRulingAgainstImpl(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	bad := map[m.Duty]string{m.Build: worker.DoBad}
	r.reach(w, piece, m.Arbitration, bad)
	r.all(w, nil)
	d, _ := r.Piece(ctx, piece)
	if d.Failed[m.Impl] != 2 || d.State != m.Building {
		t.Fatalf("%s %v", d.State, d.Failed)
	}
	r.reach(w, piece, m.Stuck, bad)
	if e := r.events(piece); strings.Count(e, "test_questioned") != 1 {
		t.Fatal(e)
	}
}

// An auditor's own tests count only once they have been checked.
func TestAuditTestsAreChecked(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(spec)
	r.do(w, r.until(w, m.Audit), worker.DoUnfair)
	if s := r.state(piece); s != m.Auditing {
		t.Fatalf("an unchecked test sent the work back: %s", s)
	}
	r.do(w, r.claim(w)[m.CheckTests], "")
	d, _ := r.Piece(ctx, piece)
	if e := r.events(piece); d.State != m.Auditing || d.Failed[m.Auditor] != 1 || d.Failed[m.Impl] != 0 || !strings.HasSuffix(e, "audit_submitted audit_void") {
		t.Fatalf("%s %v %s", d.State, d.Failed, e)
	}
	r.clock = r.clock.Add(time.Minute)
	if _, again := r.claim(w)[m.Audit]; !again {
		t.Fatal("no fresh audit")
	}
}
