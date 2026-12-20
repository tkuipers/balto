package server_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	m "balto/internal/machine"
	"balto/internal/server"
	"balto/internal/store"
	"balto/internal/worker"
)

func (r *rig) project() {
	r.Helper()
	if _, err := r.CreateProject(ctx, "p"); err != nil && code(err) != "exists" {
		r.Fatal(err)
	}
}

func (r *rig) conv() server.Conversation {
	r.Helper()
	c, err := r.Conversation(ctx, "p")
	r.ok(err)
	return c
}

// turn lets every agent work until it is the user's turn, or the conversation is over.
func (r *rig) turn(session string, how map[m.Duty]string) server.Conversation {
	r.Helper()
	for range 30 {
		c := r.conv()
		if c.Waiting == "you" || c.Waiting == "nobody" {
			return c
		}
		jobs, err := r.Claim(ctx, session, 20)
		r.ok(err)
		for _, j := range jobs {
			if j.Piece == c.Piece {
				r.do(session, j, how[j.Duty])
			} else {
				r.ok(r.Ended(ctx, server.EndedRequest{Session: session, Token: j.Token, Why: server.EndStopped}))
			}
		}
		r.clock = r.clock.Add(time.Minute)
	}
	r.Fatal("it never became the user's turn")
	return server.Conversation{}
}

func (r *rig) tell(session, text string) server.Conversation {
	r.Helper()
	r.ok(r.Say(ctx, "p", text))
	return r.turn(session, nil)
}

func (r *rig) open(q server.OpenRequest) {
	r.Helper()
	r.project()
	q.Project = "p"
	_, err := r.OpenConversation(ctx, q)
	r.ok(err)
}

func (r *rig) last(c server.Conversation) string {
	r.Helper()
	if len(c.Messages) == 0 {
		r.Fatal("no messages")
	}
	return c.Messages[len(c.Messages)-1].Body
}

// goals returns the pieces of work, leaving out conversations.
func (r *rig) goals() []server.PieceLine {
	r.Helper()
	st, err := r.Status(ctx)
	r.ok(err)
	var g []server.PieceLine
	for _, p := range st.Pieces {
		if !strings.HasPrefix(p.Title, "planning: ") {
			g = append(g, p)
		}
	}
	return g
}

func TestNewProject(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	r.open(server.OpenRequest{})
	if c := r.conv(); c.Waiting != "you" || c.Draft != nil {
		t.Fatalf("%+v", c)
	}
	if c := r.tell(w, "I want a converter"); c.Draft != nil || !strings.Contains(r.last(c), "cases") {
		t.Fatalf("the planner should ask: %q", r.last(c))
	}
	r.tell(w, "small numbers: 1=I 5=V")
	if c := r.tell(w, "also 5=X"); !strings.Contains(r.last(c), "contradicts") || len(c.Draft.Spec.Requirements) != 1 {
		t.Fatalf("the planner should push back: %q", r.last(c))
	}
	c := r.tell(w, "judged: is easy to read; that's all")
	if c.State != m.Ready || len(c.Draft.Spec.Requirements) != 2 || !c.Draft.Read || c.Draft.Signed {
		t.Fatalf("%s %+v", c.State, c.Draft)
	}
	if g := r.goals(); len(g) != 0 {
		t.Fatalf("something was built before the sign-off: %+v", g)
	}
	r.ok(r.SignOff(ctx, "p", c.Draft.Version))
	g := r.goals()
	if len(g) != 1 || g[0].Status != "active" || r.conv().State != m.HandedOff {
		t.Fatalf("%+v", g)
	}
	r.finish(w, g[0].Piece)
	if s := r.state(g[0].Piece); s != m.Accepted {
		t.Fatal(s)
	}
}

// The planner advises. It cannot sign off, start a build, or talk over the user.
func TestPlannerOnlyAdvises(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	r.open(server.OpenRequest{})
	r.ok(r.Say(ctx, "p", "small: 1=I"))
	j := r.claim(w)[m.Plan]
	for _, tool := range []string{"submit_plan", "submit_spec_check", "submit_changes"} {
		r.refused(r.tool(w, j, tool, nil), "not_allowed")
	}
	r.refused(r.tool(w, j, "send_message", map[string]string{"text": "hello"}), "not_read")
	r.tool(w, j, "get_piece", nil)
	r.refused(r.tool(w, j, "say_ready", map[string]string{"text": "ready"}), "no_spec")
	one := server.Spec{Title: "T", Requirements: []server.Requirement{{Text: "small: 1=I"}}}
	update := func(base int) server.Answer {
		return r.tool(w, j, "update_spec", map[string]any{"base": base, "spec": one})
	}
	if a := update(0); !a.OK {
		t.Fatal(a.Error)
	}
	r.refused(update(0), "stale_spec")

	// The user edits the spec and says more while the planner is still answering.
	if v, err := r.EditSpec(ctx, "p", server.Spec{Title: "Mine", Requirements: one.Requirements}); err != nil || v != 2 {
		t.Fatal(v, err)
	}
	r.refused(update(1), "stale_spec")
	r.ok(r.Say(ctx, "p", "large: 50=L"))
	if a := r.tool(w, j, "say_ready", map[string]string{"text": "ready"}); !a.OK {
		t.Fatal(a.Error)
	}
	c := r.conv()
	if c.State != m.Talking || c.Waiting != "planner" {
		t.Fatalf("the planner missed what the user said: %s, waiting for %s", c.State, c.Waiting)
	}
	c = r.turn(w, nil)
	if c.Draft.Spec.Title != "Mine" || len(c.Draft.Spec.Requirements) != 2 {
		t.Fatalf("%+v", c.Draft)
	}
}

func TestSignOffNamesTheVersionRead(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	r.open(server.OpenRequest{})
	if err := r.SignOff(ctx, "p", 1); code(err) != "no_spec" {
		t.Fatal(err)
	}
	r.tell(w, "small: 1=I")
	r.tell(w, "some large ones: 50=L")
	if err := r.SignOff(ctx, "p", 1); code(err) != "old_version" {
		t.Fatalf("signed off an old version: %v", err)
	}

	// Nobody has read version 2 cold, so an auditor does, and finds something.
	r.ok(r.SignOff(ctx, "p", 2))
	if c := r.conv(); c.State != m.CheckingSpec {
		t.Fatal(c.State)
	}
	c := r.turn(w, nil)
	if c.State != m.Talking || c.Draft.Signed || len(c.Draft.Findings) != 1 || !strings.Contains(r.last(c), "not clear") {
		t.Fatalf("%s %+v %q", c.State, c.Draft, r.last(c))
	}
	// The user may overrule the auditor.
	r.ok(r.SignOff(ctx, "p", 2))
	if c := r.conv(); c.State != m.HandedOff || !c.Draft.Signed {
		t.Fatalf("%s %+v", c.State, c.Draft)
	}
	var signed int64
	var said int64
	r.ok(r.db.Read(ctx, func(tx *store.Tx) error {
		specs, err := store.Find[store.Spec](tx, store.Where{}, "id")
		for _, s := range specs {
			if s.SignedAt != nil {
				signed = s.ID
			}
		}
		if err == nil {
			var msg *store.Message
			if msg, err = store.First[store.Message](tx, store.Where{}, "id"); err == nil {
				said = msg.ID
			}
		}
		return err
	}))
	for name, change := range map[string]func(*store.Tx) error{
		"a signed spec's title": func(tx *store.Tx) error { return store.Set[store.Spec](tx, signed, store.Fields{"title": "x"}) },
		"a requirement added to a signed spec": func(tx *store.Tx) error {
			return store.Add(tx, &store.Requirement{SpecID: signed, Number: 9, Text: "x"})
		},
		"a requirement": func(tx *store.Tx) error {
			_, err := store.SetWhere[store.Requirement](tx, store.Where{"spec_id": signed}, store.Fields{"text": "x"})
			return err
		},
		"a message": func(tx *store.Tx) error { return store.Set[store.Message](tx, said, store.Fields{"body": "x"}) },
	} {
		if err := r.db.Write(ctx, "x", change); err == nil {
			t.Errorf("allowed to change %s", name)
		}
	}
	if err := r.Say(ctx, "p", "wait"); code(err) != "not_found" {
		t.Fatal(err)
	}
}

func TestSignedOffWhenNothingIsUnclear(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	written := &server.Spec{Title: "Written", Requirements: []server.Requirement{{Text: "small: 1=I"}}}
	r.open(server.OpenRequest{Spec: written, Yes: true})
	if c := r.turn(w, nil); c.State != m.HandedOff || len(r.goals()) != 1 {
		t.Fatal(c.State)
	}
	// An unclear one comes back, even when signed off in advance.
	r.ok(r.SetRun(ctx, r.goals()[0].Run, "cancel"))
	r.open(server.OpenRequest{Spec: &server.Spec{Title: "Vague", Requirements: []server.Requirement{{Text: "works"}}}, Yes: true})
	if c := r.turn(w, nil); c.State != m.Talking || !strings.Contains(r.last(c), "no way to test") {
		t.Fatalf("%s %q", c.State, r.last(c))
	}
}

// A spec signed off in advance is settled without the user: the planner answers
// what the auditor found, and the spec is handed over once nothing is found.
func TestSettledWithoutTheUser(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	vague := &server.Spec{Title: "Vague", Requirements: []server.Requirement{{Text: "works"}}}
	r.open(server.OpenRequest{Spec: vague, Yes: true})
	r.do(w, r.claim(w)[m.CheckSpec], "")
	if c := r.conv(); c.State != m.Talking || c.Waiting != "planner" {
		t.Fatalf("the findings went to the user: %s, waiting for %s", c.State, c.Waiting)
	}
	j := r.claim(w)[m.Plan]
	if a := r.tool(w, j, "get_piece", nil); !a.OK || !strings.Contains(string(a.Result), `"unattended":true`) {
		t.Fatalf("the planner is not told that the user is away: %s", a.Result)
	}
	clear := server.Spec{Title: "Clear", Requirements: []server.Requirement{{Text: "small: 1=I"}}}
	if a := r.tool(w, j, "update_spec", map[string]any{"base": 1, "spec": clear}); !a.OK {
		t.Fatal(a.Error)
	}
	if a := r.tool(w, j, "say_ready", map[string]string{"text": "settled"}); !a.OK {
		t.Fatal(a.Error)
	}
	if c := r.turn(w, nil); c.State != m.HandedOff || len(r.goals()) != 1 || r.goals()[0].Title != "Clear" {
		t.Fatalf("%s %+v", c.State, r.goals())
	}
}

// If the planner cannot settle it, the user is asked after all, and nothing is built.
func TestUnsettledComesBackToUser(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	vague := &server.Spec{Title: "Vague", Requirements: []server.Requirement{{Text: "works"}}}
	r.open(server.OpenRequest{Spec: vague, Yes: true})
	for range m.MaxReadings - 1 {
		r.do(w, r.claim(w)[m.CheckSpec], "")
		j := r.claim(w)[m.Plan]
		r.tool(w, j, "get_piece", nil)
		if a := r.tool(w, j, "say_ready", map[string]string{"text": "it is fine as it is"}); !a.OK {
			t.Fatal(a.Error)
		}
	}
	r.do(w, r.claim(w)[m.CheckSpec], "")
	if c := r.conv(); c.State != m.Talking || c.Waiting != "you" || len(r.goals()) != 0 {
		t.Fatalf("%s, waiting for %s, %d goals", c.State, c.Waiting, len(r.goals()))
	}
}

// Leaving costs nothing: the conversation goes on after a week and a restart.
func TestLeftForAWeek(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	r.open(server.OpenRequest{})
	r.tell(w, "small: 1=I")
	r.ok(r.Say(ctx, "p", "large: 50=L"))
	r.claim(w) // the planner is thinking when everything stops
	r.clock = r.clock.Add(7 * 24 * time.Hour)
	r.restart()
	r.clock = r.clock.Add(5 * time.Minute)
	r.ok(r.Sweep(ctx))
	if opened, err := r.OpenConversation(ctx, server.OpenRequest{Project: "p"}); err != nil || opened {
		t.Fatalf("started over: %v %v", opened, err)
	}
	r.clock = r.clock.Add(time.Minute)
	w = r.connect("w2", cheapA, strongB)
	if c := r.turn(w, nil); len(c.Draft.Spec.Requirements) != 2 {
		t.Fatalf("%+v", c.Draft)
	}
}

func TestChangeWorkInProgress(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, piece := r.start(server.Spec{Title: "Roman", Requirements: []server.Requirement{{Text: "small: 1=I 5=V"}, {Text: "large: 50=L"}, {Text: "tiny: 0=N"}}})
	_, other := r.start(spec)
	var build server.Job
	jobs := map[int64]server.Job{}
	for range 4 { // both pieces are being built
		got, err := r.Claim(ctx, w, 20)
		r.ok(err)
		for _, j := range got {
			if j.Duty == m.Build {
				jobs[j.Piece] = j
			} else if j.Duty == m.Design || j.Duty == m.PlanReview {
				r.do(w, j, "")
			}
		}
	}
	build = jobs[piece]
	if build.Token == "" || jobs[other].Token == "" {
		t.Fatal("both should be building")
	}

	if _, err := r.OpenConversation(ctx, server.OpenRequest{Project: "p"}); code(err) != "which_run" {
		t.Fatalf("which run is meant? %v", err)
	}
	r.open(server.OpenRequest{Run: run})
	r.tell(w, "large: 50=l; huge: 1000=M; that's all")
	c := r.conv()
	if a := r.tool(w, build, "get_piece", nil); !a.OK {
		t.Fatal("work stopped while the change was still being planned")
	}
	r.ok(r.SignOff(ctx, "p", c.Draft.Version))
	if c = r.conv(); c.State != m.Analysing {
		t.Fatal(c.State)
	}
	if err := r.Say(ctx, "p", "wait"); code(err) != "signed_off" {
		t.Fatal(err)
	}
	if c = r.turn(w, nil); c.State != m.HandedOff {
		t.Fatalf("%s %q", c.State, r.last(c))
	}

	d, err := r.Piece(ctx, piece)
	r.ok(err)
	var got []string
	for _, q := range d.Spec.Requirements {
		got = append(got, q.Text)
	}
	if strings.Join(got, "|") != "small: 1=I 5=V|large: 50=l|tiny: 0=N|huge: 1000=M" || d.State != m.Designing || len(d.Failed) != 0 {
		t.Fatalf("%s %v failed %v", d.State, got, d.Failed)
	}
	if _, err := r.Tool(ctx, w, build.Token, "late", "get_piece", nil); code(err) != server.CodeRevoked {
		t.Fatalf("work on the old spec went on: %v", err)
	}
	if a := r.tool(w, jobs[other], "get_piece", nil); !a.OK {
		t.Fatal("work that the change does not affect was stopped")
	}
	if len(r.goals()) != 2 {
		t.Fatalf("%+v", r.goals())
	}
	r.finish(w, piece)
	if d, _ = r.Piece(ctx, piece); d.State != m.Accepted || !maps(d.Solution, "1000", "M") {
		t.Fatalf("%s %s", d.State, d.Solution)
	}
}

// finished returns a rig whose project holds one finished goal.
func finished(t *testing.T) (*rig, string, int64) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(server.Spec{Title: "Roman", Requirements: []server.Requirement{{Text: "small: 1=I 5=V"}, {Text: "large: 50=L"}}})
	r.finish(w, piece)
	if s := r.state(piece); s != m.Accepted {
		t.Fatal(s)
	}
	return r, w, piece
}

func TestAddToFinishedProject(t *testing.T) {
	r, w, piece := finished(t)
	r.open(server.OpenRequest{})
	r.tell(w, "small: 1=I 5=V; huge: 1000=M; that's all")
	r.ok(r.SignOff(ctx, "p", r.conv().Draft.Version))
	if c := r.turn(w, nil); c.State != m.HandedOff {
		t.Fatal(c.State)
	}
	g := r.goals()
	if len(g) != 2 || g[1].Run == g[0].Run || r.state(piece) != m.Accepted {
		t.Fatalf("%+v", g)
	}
	d, _ := r.Piece(ctx, g[1].Piece)
	if len(d.Spec.Requirements) != 1 || d.Spec.Requirements[0].Text != "huge: 1000=M" {
		t.Fatalf("what is already done was asked for again: %+v", d.Spec.Requirements)
	}
}

func TestFinishedWorkComesBackToUser(t *testing.T) {
	r, w, piece := finished(t)
	r.open(server.OpenRequest{})
	r.tell(w, "large: 50=l; that's all")
	for range 2 { // signing off again does not get round it
		r.ok(r.SignOff(ctx, "p", r.conv().Draft.Version))
		c := r.turn(w, nil)
		if c.State != m.Talking || !strings.Contains(r.last(c), "finished work") || r.state(piece) != m.Accepted {
			t.Fatalf("%s %q", c.State, r.last(c))
		}
	}
	r.tell(w, "huge: 1000=M; drop 50=l; that's all")
	r.ok(r.SignOff(ctx, "p", r.conv().Draft.Version))
	if c := r.turn(w, nil); c.State != m.HandedOff || len(r.goals()) != 2 {
		t.Fatalf("%s %+v", c.State, r.goals())
	}
}

// The user hears of a clash once, and may go ahead anyway.
func TestClash(t *testing.T) {
	r, w, piece := finished(t)
	r.open(server.OpenRequest{})
	r.tell(w, "huge: 1000=M; that's all")
	for i := range 2 {
		r.ok(r.SignOff(ctx, "p", r.conv().Draft.Version))
		j := r.claim(w)[m.Analyse]
		l := server.ChangeList{Items: []server.ChangeItem{{Action: "add", Requirement: 1}, {Action: "keep", Piece: piece, Existing: 1}, {Action: "keep", Piece: piece, Existing: 2}},
			Clashes: []server.Clash{{Piece: piece, Existing: 2, Why: "you wanted 50 to be the largest"}}}
		if a := r.tool(w, j, "submit_changes", l); !a.OK {
			t.Fatal(a.Error)
		}
		c := r.turn(w, nil)
		if want := map[int]m.State{0: m.Talking, 1: m.HandedOff}[i]; c.State != want {
			t.Fatalf("time %d: %s %q", i+1, c.State, r.last(c))
		}
		if i == 0 && !strings.Contains(r.last(c), "clashes") {
			t.Fatal(r.last(c))
		}
	}
}

func TestChangeListMustBeComplete(t *testing.T) {
	r, w, piece := finished(t)
	r.open(server.OpenRequest{})
	r.tell(w, "huge: 1000=M; that's all")
	r.ok(r.SignOff(ctx, "p", r.conv().Draft.Version))
	j := r.claim(w)[m.Analyse]
	add := server.ChangeItem{Action: "add", Requirement: 1}
	keep1, keep2 := server.ChangeItem{Action: "keep", Piece: piece, Existing: 1}, server.ChangeItem{Action: "keep", Piece: piece, Existing: 2}
	for name, items := range map[string][]server.ChangeItem{
		"nothing":                nil,
		"no new requirement":     {keep1, keep2},
		"an existing one left":   {add, keep1},
		"listed twice":           {add, keep1, keep2, keep2},
		"unknown piece":          {add, keep1, keep2, {Action: "keep", Piece: 99, Existing: 1}},
		"unknown requirement":    {add, keep1, keep2, {Action: "add", Requirement: 7}},
		"unknown action":         {add, keep1, {Action: "burn", Piece: piece, Existing: 2}},
		"removed without saying": {add, keep1, {Action: "remove", Piece: piece, Existing: 2}},
	} {
		if a := r.tool(w, j, "submit_changes", server.ChangeList{Items: items}); a.OK || a.Error.Code != "bad_list" {
			t.Errorf("%s: %+v", name, a.Error)
		}
	}
	// A complete list that is wrong is the auditor's to catch, and the analyst tries again.
	r.do(w, j, worker.DoBad)
	if c := r.turn(w, nil); c.State != m.HandedOff {
		t.Fatal(c.State)
	}
	d, _ := r.Piece(ctx, r.conv().Piece)
	if d.Failed[m.Analyst] != 1 {
		t.Fatal(d.Failed)
	}
}

func TestRemovingEverything(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, piece := r.start(server.Spec{Title: "Roman", Requirements: []server.Requirement{{Text: "small: 1=I"}}})
	r.open(server.OpenRequest{})
	r.tell(w, "judged: stop converting; that's all")
	r.ok(r.SignOff(ctx, "p", r.conv().Draft.Version))
	j := r.claim(w)[m.Analyse]
	r.tool(w, j, "submit_changes", server.ChangeList{Items: []server.ChangeItem{{Action: "remove", Requirement: 1, Piece: piece, Existing: 1, Why: "no longer wanted"}}})
	if c := r.turn(w, nil); c.State != m.HandedOff {
		t.Fatal(c.State)
	}
	d, _ := r.Piece(ctx, piece)
	if d.State != m.Withdrawn || d.RunStatus != "cancelled" || d.Run != run {
		t.Fatalf("%s %s", d.State, d.RunStatus)
	}
}

func TestNeeds(t *testing.T) {
	r := newRig(t)
	needs := func() string {
		t.Helper()
		n, err := r.Needs(ctx)
		r.ok(err)
		b, _ := json.Marshal(n)
		return string(b)
	}
	r.open(server.OpenRequest{})
	if n := needs(); !strings.Contains(n, "waiting for your reply") {
		t.Fatal(n)
	}
	r.ok(r.Say(ctx, "p", "small: 1=I; that's all"))
	r.clock = r.clock.Add(time.Minute)
	if n := needs(); !strings.Contains(n, "no connected worker can do this") || strings.Contains(n, "reply") {
		t.Fatal(n)
	}
	w := r.connect("w", cheapA, strongB)
	r.turn(w, nil)
	if n := needs(); !strings.Contains(n, "ready for your sign-off") {
		t.Fatal(n)
	}
	r.ok(r.Abandon(ctx, "p"))
	if n := needs(); n != "[]" && n != "null" {
		t.Fatal(n)
	}
	r.open(server.OpenRequest{}) // and a new one can start
}

// The auditor reads the spec as somebody who was not there.
func TestColdReading(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	r.open(server.OpenRequest{})
	r.tell(w, "small: 1=I")
	r.ok(r.Say(ctx, "p", "SECRETWISH; that's all"))
	r.do(w, r.claim(w)[m.Plan], "")
	a := r.tool(w, r.claim(w)[m.CheckSpec], "get_piece", nil)
	if !a.OK || !strings.Contains(string(a.Result), "1=I") || strings.Contains(string(a.Result), "SECRETWISH") || strings.Contains(string(a.Result), "messages") {
		t.Fatalf("%s", a.Result)
	}
}

// What an auditor wrote for the old wording must not judge the new one.
func TestChangeAfterTheAudit(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	_, piece := r.start(server.Spec{Title: "Roman", Requirements: []server.Requirement{{Text: "small: 1=I"}, {Text: "large: 50=L"}}})
	r.until(w, m.Describe)
	r.open(server.OpenRequest{})
	r.tell(w, "large: 50=l; that's all")
	r.ok(r.SignOff(ctx, "p", r.conv().Draft.Version))
	if c := r.turn(w, nil); c.State != m.HandedOff {
		t.Fatal(c.State)
	}
	r.finish(w, piece)
	d, _ := r.Piece(ctx, piece)
	if d.State != m.Accepted || len(d.Failed) != 0 || !maps(d.Solution, "50", "l") {
		t.Fatalf("%s %v %s", d.State, d.Failed, d.Solution)
	}
}

// maps reports whether a toy solution maps this input to this output.
func maps(solution []byte, input, output string) bool {
	var s struct{ Table map[string]string }
	return json.Unmarshal(solution, &s) == nil && s.Table[input] == output
}
