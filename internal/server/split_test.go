package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/server"
	"balto/internal/store"
	"balto/internal/worker"
)

// splitSpec has three requirements that code can test, and one that is judged.
var splitSpec = server.Spec{Title: "Triple", Requirements: []server.Requirement{
	{Text: "small: sa1=xa1 sb1=xb1"},
	{Text: "medium: sa2=xa2 sb2=xb2"},
	{Text: "large: sa3=xa3 sb3=xb3"},
	{Text: "reads well", Judged: true},
}}

// splitProblems lists every broken rule of splitting in the database.
func splitProblems(db *store.DB) ([]string, error) {
	rows, err := db.Pool.Query(context.Background(), `
		select 'piece ' || p.id || ' is ' || p.state || ' while its piece ' || c.id || ' is ' || c.state from pieces p join pieces c on c.parent_id = p.id
			where p.state <> 'waiting' and c.state not in ('accepted', 'withdrawn')
		union all select 'piece ' || p.id || ' has a job while it waits for piece ' || a.after_id from pieces p join piece_after a on a.piece_id = p.id
			join pieces b on b.id = a.after_id where b.state <> 'accepted' and exists (select from jobs where piece_id = p.id and status in ('ready', 'leased'))
		union all select 'piece ' || p.id || ' waits, but none of its pieces is open' from pieces p
			where p.state = 'waiting' and not exists (select from pieces c where c.parent_id = p.id and c.state not in ('accepted', 'withdrawn'))
		union all select 'piece ' || p.id || ' is designing with no job and nothing to wait for' from pieces p
			where p.state = 'designing' and not exists (select from jobs where piece_id = p.id and status in ('ready', 'leased'))
			and not exists (select from piece_after a join pieces b on b.id = a.after_id where a.piece_id = p.id and b.state <> 'accepted')
		union all select 'run ' || r.id || ' finished before its goal' from runs r join pieces g on g.run_id = r.id and g.kind = 'goal'
			where r.status = 'finished' and g.state <> 'accepted'`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (r *rig) splitRules() {
	r.Helper()
	bad, err := splitProblems(r.db)
	r.ok(err)
	if len(bad) > 0 {
		r.Fatal(strings.Join(bad, "; "))
	}
}

// step does every job on offer, as how says: "" for good work, a rule of the
// fake agent, or skip if how has done the job itself. Then it runs the tests.
func (r *rig) step(session string, how func(server.Job) string) {
	r.Helper()
	jobs, err := r.Claim(ctx, session, 20)
	r.ok(err)
	for _, j := range jobs {
		switch do := how(j); do {
		case "skip":
		case worker.DoSilent:
			r.ok(r.Ended(ctx, server.EndedRequest{Session: session, Token: j.Token, Why: server.EndFinished}))
		default:
			r.do(session, j, do)
		}
		r.splitRules()
	}
	r.tests()
	r.splitRules()
	r.clock = r.clock.Add(20 * time.Second)
}

func splitDesign(j server.Job) string {
	if j.Duty == m.Design {
		return worker.DoSplit
	}
	return ""
}

func (r *rig) tree(run int64) []server.TreeLine {
	r.Helper()
	t, err := r.Tree(ctx, run)
	r.ok(err)
	return t
}

// until steps until done says so.
func (r *rig) stepUntil(session string, how func(server.Job) string, done func() bool) {
	r.Helper()
	for range 120 {
		if done() {
			return
		}
		r.step(session, how)
	}
	r.Fatal("it never happened")
}

func (r *rig) is(piece int64, st m.State) func() bool {
	return func() bool { return r.state(piece) == st }
}

// events lists a piece's transitions with their ids.
func (r *rig) transitions(piece int64) map[string][]int64 {
	r.Helper()
	rows, err := r.db.Pool.Query(ctx, "select event, id from transitions where piece_id = $1 order by id", piece)
	r.ok(err)
	out := map[string][]int64{}
	var ev string
	var id int64
	_, err = pgx.ForEachRow(rows, []any{&ev, &id}, func() error { out[ev] = append(out[ev], id); return nil })
	r.ok(err)
	return out
}

// twoPieces splits a spec into its first two requirements, and finishes all of them.
func twoPieces(s server.Spec) server.Split {
	sp := server.Split{Reason: "too large", Finish: "join them"}
	for i, q := range s.Requirements {
		c := server.Cover{Requirement: i + 1, Finish: true}
		if i < 2 {
			c.Pieces = []int{i + 1}
			sp.Pieces = append(sp.Pieces, server.SplitPiece{Title: fmt.Sprint("part ", i+1), Requirements: []server.Requirement{{Text: q.Text}}})
		}
		sp.Cover = append(sp.Cover, c)
	}
	return sp
}

func TestSplitRefusals(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, goal := r.start(splitSpec)
	j := r.claim(w)[m.Design]
	for _, c := range []struct {
		name, code string
		change     func(*server.Split)
	}{
		{"no reason", "bad_split", func(s *server.Split) { s.Reason = " " }},
		{"one piece", "bad_split", func(s *server.Split) { s.Pieces = s.Pieces[:1]; s.Cover[1].Pieces = nil }},
		{"a requirement not covered", "not_covered", func(s *server.Split) { s.Cover[2].Finish = false }},
		{"a requirement left out", "not_covered", func(s *server.Split) { s.Cover = s.Cover[:3] }},
		{"no such requirement", "bad_split", func(s *server.Split) { s.Cover[0].Requirement = 9 }},
		{"no such piece", "bad_split", func(s *server.Split) { s.Cover[0].Pieces = []int{3} }},
		{"a piece that meets nothing", "bad_split", func(s *server.Split) { s.Cover[1].Pieces = []int{1} }},
		{"a piece as large as its parent", "bad_split", func(s *server.Split) {
			for i := range s.Cover {
				s.Cover[i].Pieces = append(s.Cover[i].Pieces, 1)
			}
		}},
		{"after itself", "bad_split", func(s *server.Split) { s.Pieces[1].After = []int{2} }},
		{"after a later one", "bad_split", func(s *server.Split) { s.Pieces[0].After = []int{2} }},
		{"after one that does not exist", "bad_split", func(s *server.Split) { s.Pieces[1].After = []int{0} }},
		{"a piece with a bad spec", "bad_split", func(s *server.Split) { s.Pieces[1].Title = "" }},
		{"a piece with no requirement", "bad_split", func(s *server.Split) { s.Pieces[1].Requirements = nil }},
		{"a piece too long", "too_long", func(s *server.Split) { s.Pieces[1].OutOfScope = strings.Repeat("word ", 400) }},
	} {
		sp := twoPieces(splitSpec)
		c.change(&sp)
		if a := r.tool(w, j, "submit_split", sp); a.OK || a.Error.Code != c.code {
			t.Errorf("%s: %+v %+v", c.name, a, a.Error)
		}
	}
	if s := r.state(goal); s != m.Designing || len(r.tree(run)) != 1 {
		t.Fatalf("a refused split changed something: %s", s)
	}

	// With one requirement, a piece may well be named for all of them; the reviewer judges that.
	_, one, err := r.StartRun(ctx, "p", server.Spec{Title: "One", Requirements: []server.Requirement{{Text: "one: o1=p1"}}})
	r.ok(err)
	jobs, err := r.Claim(ctx, w, 20)
	r.ok(err)
	i := slices.IndexFunc(jobs, func(j server.Job) bool { return j.Piece == one })
	both := server.Split{Reason: "r", Pieces: []server.SplitPiece{{Title: "a", Requirements: []server.Requirement{{Text: "x: o1=p1"}}},
		{Title: "b", Requirements: []server.Requirement{{Text: "y: o1=p1"}}}}, Cover: []server.Cover{{Requirement: 1, Pieces: []int{1, 2}}}}
	if a := r.tool(w, jobs[i], "submit_split", both); !a.OK {
		t.Fatalf("%+v", a.Error)
	}

	_, err = r.db.Pool.Exec(ctx, "alter table pieces drop constraint placed")
	r.ok(err)
	_, err = r.db.Pool.Exec(ctx, "update pieces set depth = 12 where id = $1", goal)
	r.ok(err)
	if a := r.tool(w, j, "submit_split", twoPieces(splitSpec)); a.OK || a.Error.Code != "too_deep" {
		t.Fatalf("%+v", a.Error)
	}
	if a := r.tool(w, j, "submit_plan", server.Plan{Interface: "i", Approach: "a"}); !a.OK {
		t.Fatal("a piece that is deep enough cannot be planned")
	}
}

// A goal split in three, one of which waits for another, reaches accepted: first its pieces, then itself.
func TestSplitToyWork(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, goal := r.start(splitSpec)
	r.stepUntil(w, splitDesign, r.is(goal, m.Waiting))
	tree := r.tree(run)
	if len(tree) != 4 || tree[0].Piece != goal || tree[3].Depth != 1 || !slices.Equal(tree[3].After, []int64{tree[1].Piece}) {
		t.Fatalf("%+v", tree)
	}
	first, last := tree[1].Piece, tree[3].Piece
	o, err := r.Overview(ctx)
	r.ok(err)
	if i := slices.IndexFunc(o.Queue, func(q server.Queued) bool { return q.Piece == last }); i < 0 || o.Queue[i].Why != fmt.Sprint("after ", first) {
		t.Fatalf("the queue does not say what piece %d waits for: %+v", last, o.Queue)
	}
	d, err := r.Piece(ctx, goal)
	r.ok(err)
	if len(d.Pieces) != 3 || d.SplitReason == "" {
		t.Fatalf("%+v", d)
	}
	sawAfter, sawPieces := false, false
	r.stepUntil(w, func(j server.Job) string {
		if j.Piece == last && j.Duty == m.Design {
			if r.state(first) != m.Accepted {
				t.Fatal("a piece started before what it comes after was accepted")
			}
			var v server.PieceView
			json.Unmarshal(r.tool(w, j, "get_piece", nil).Result, &v)
			sawAfter = len(v.After) == 1 && v.After[0].Piece == first && v.After[0].Interface != "" && v.After[0].Summary != ""
		}
		if j.Piece == goal && j.Duty == m.Design {
			var v server.PieceView
			json.Unmarshal(r.tool(w, j, "get_piece", nil).Result, &v)
			sawPieces = v.Finishing && v.Split != nil && len(v.Pieces) == 3 && v.Pieces[2].Description != ""
		}
		return splitDesign(j)
	}, r.is(goal, m.Accepted))
	if !sawAfter || !sawPieces {
		t.Fatalf("what the agents saw: after %v, pieces %v", sawAfter, sawPieces)
	}
	woke := r.transitions(goal)[string(m.PiecesAccepted)]
	if len(woke) != 1 {
		t.Fatalf("the goal woke %d times", len(woke))
	}
	for _, l := range r.tree(run)[1:] {
		if l.State != m.Accepted || r.transitions(l.Piece)[string(m.LandingPassed)][0] > woke[0] {
			t.Fatalf("piece %d: %s, or accepted after its parent woke", l.Piece, l.State)
		}
	}
	if u := r.transitions(last)[string(m.Unblocked)]; len(u) != 1 || u[0] < r.transitions(first)[string(m.LandingPassed)][0] {
		t.Fatalf("piece %d started at %v", last, u)
	}
	if d, _ := r.Piece(ctx, goal); d.RunStatus != "finished" {
		t.Fatal(d.RunStatus)
	}
}

// A goal is split again after its pieces land, up to three times.
func TestSplitRounds(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, goal := r.start(splitSpec)
	refused := false
	r.stepUntil(w, func(j server.Job) string {
		if j.Piece != goal || j.Duty != m.Design {
			return ""
		}
		var v server.PieceView
		json.Unmarshal(r.tool(w, j, "get_piece", nil).Result, &v)
		if !v.Finishing {
			return worker.DoSplit
		}
		a := r.tool(w, j, "submit_split", twoPieces(v.Spec))
		if a.OK {
			return "skip"
		}
		if a.Error.Code != "split_limit" {
			t.Fatalf("%+v", a.Error)
		}
		refused = true
		return ""
	}, r.is(goal, m.Accepted))
	if n := len(r.tree(run)); !refused || n != 1+3+2+2 {
		t.Fatalf("refused %v, %d pieces", refused, n)
	}
	if n := len(r.transitions(goal)[string(m.PiecesAccepted)]); n != 3 {
		t.Fatalf("woke %d times", n)
	}
}

// Pieces that are each right but put together wrongly never make an accepted parent.
func TestSplitWrongCombination(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, goal := r.start(splitSpec)
	r.stepUntil(w, func(j server.Job) string {
		if j.Piece == goal && j.Duty == m.Build && j.Try == 1 {
			return worker.DoBad
		}
		return splitDesign(j)
	}, r.is(goal, m.Accepted))
	d, err := r.Piece(ctx, goal)
	r.ok(err)
	if d.Failed[m.Impl] != 1 || len(r.transitions(goal)[string(m.SolutionFailed)]) != 1 {
		t.Fatalf("%v", d.Failed)
	}
	// The final check reads afresh that every piece is accepted.
	tree := r.tree(run)
	undo := errors.New("undo")
	for piece, c := range map[int64]struct{ sql, want string }{
		goal:          {"update pieces set state = 'building' where id = $1", "a piece of it is not accepted"},
		tree[3].Piece: {"update pieces set state = 'building' where id = $1", "a piece that it comes after is not accepted"},
	} {
		changed := tree[2].Piece
		if piece == tree[3].Piece {
			changed = tree[1].Piece
		}
		err := r.db.Tx(ctx, "x", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, c.sql, changed)
			r.ok(err)
			got, err := engine.AcceptProblems(ctx, tx, piece)
			r.ok(err)
			if !slices.Contains(got, c.want) {
				t.Errorf("piece %d: %q", piece, got)
			}
			return undo
		})
		if !errors.Is(err, undo) {
			t.Fatal(err)
		}
	}
}

// A stuck piece stops only what waits for it, and the user is told.
func TestSplitStuck(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, goal := r.start(splitSpec)
	position := func(piece int64) (n int) {
		r.db.Pool.QueryRow(ctx, "select coalesce(position, 0) from pieces where id = $1", piece).Scan(&n)
		return
	}
	silent := func(j server.Job) string {
		if j.Duty == m.Design && position(j.Piece) == 1 {
			return worker.DoSilent
		}
		return splitDesign(j)
	}
	r.stepUntil(w, silent, r.is(goal, m.Waiting))
	tree := r.tree(run)
	first, second, last := tree[1].Piece, tree[2].Piece, tree[3].Piece
	r.stepUntil(w, silent, func() bool { return r.state(first) == m.Stuck && r.state(second) == m.Accepted })
	for range 3 {
		r.step(w, silent)
	}
	if r.state(goal) != m.Waiting || r.state(last) != m.Designing {
		t.Fatal(r.state(goal), r.state(last))
	}
	n, err := r.Needs(ctx)
	r.ok(err)
	b, _ := json.Marshal(n)
	if want := fmt.Sprintf("pieces %d, %d wait for it", goal, last); !strings.Contains(string(b), want) {
		t.Fatalf("want %q in %s", want, b)
	}
	r.ok(r.Retry(ctx, first, ""))
	r.stepUntil(w, splitDesign, r.is(goal, m.Accepted))
}

func TestSplitRunControls(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, goal := r.start(splitSpec)
	r.stepUntil(w, splitDesign, r.is(goal, m.Waiting))
	r.ok(r.SetRun(ctx, run, "pause"))
	if jobs, _ := r.Claim(ctx, w, 20); len(jobs) != 0 {
		t.Fatal("a paused run gave out work")
	}
	r.ok(r.SetRun(ctx, run, "resume"))
	r.step(w, splitDesign)
	r.ok(r.SetRun(ctx, run, "cancel"))
	for _, l := range r.tree(run) {
		if l.State != m.Withdrawn {
			t.Fatalf("piece %d is %s", l.Piece, l.State)
		}
	}
	r.splitRules()
}

// A new spec withdraws the pieces that have not landed, keeps those that have, and plans the goal again.
func TestSplitSpecChanged(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, goal := r.start(splitSpec)
	r.stepUntil(w, splitDesign, r.is(goal, m.Waiting))
	second := r.tree(run)[2].Piece
	r.stepUntil(w, splitDesign, r.is(second, m.Accepted))
	landed := map[int64]bool{}
	for _, l := range r.tree(run)[1:] {
		landed[l.Piece] = l.State == m.Accepted
	}
	r.open(server.OpenRequest{Run: run})
	r.tell(w, "huge: sz1=xz1; that's all")
	r.ok(r.SignOff(ctx, "p", r.conv().Draft.Version))
	if c := r.turn(w, nil); c.State != m.HandedOff {
		t.Fatalf("%s %q", c.State, r.last(c))
	}
	if s := r.state(goal); s != m.Designing {
		t.Fatal(s)
	}
	for _, l := range r.tree(run)[1:] {
		if landed[l.Piece] != (l.State == m.Accepted) || !landed[l.Piece] && l.State != m.Withdrawn {
			t.Fatalf("piece %d is %s", l.Piece, l.State)
		}
	}
	r.splitRules()
	r.stepUntil(w, splitDesign, r.is(goal, m.Accepted))
	if d, _ := r.Piece(ctx, goal); len(d.Spec.Requirements) != 5 || !strings.Contains(string(d.Solution), "xz1") {
		t.Fatalf("%+v %s", d.Spec, d.Solution)
	}
}

// When the last two pieces land at the same moment, the parent wakes exactly once.
func TestSplitLastTwoTogether(t *testing.T) {
	r := newRig(t)
	w := r.connect("w", cheapA, strongB)
	run, goal := r.start(splitSpec)
	r.stepUntil(w, splitDesign, r.is(goal, m.Waiting))
	tree := r.tree(run)
	first, last := tree[1].Piece, tree[3].Piece
	r.stepUntil(w, splitDesign, r.is(first, m.Accepted))
	held := func() int {
		_, err := r.db.Pool.Exec(ctx, `update test_runs set status = 'running', lease_until = '3000-01-01' where purpose = 'landing' and status = 'queued' and piece_id <> $1`, first)
		r.ok(err)
		var n int
		r.ok(r.db.Pool.QueryRow(ctx, "select count(*) from test_runs where purpose = 'landing' and lease_until = '3000-01-01'").Scan(&n))
		return n
	}
	for range 120 {
		if held() == 2 {
			break
		}
		jobs, err := r.Claim(ctx, w, 20)
		r.ok(err)
		for _, j := range jobs {
			r.do(w, j, "")
			held()
		}
		r.tests()
		r.clock = r.clock.Add(20 * time.Second)
	}
	_, err := r.db.Pool.Exec(ctx, "update test_runs set status = 'queued', lease_until = null where lease_until = '3000-01-01'")
	r.ok(err)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, err := r.TestStep(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if r.state(tree[2].Piece) != m.Accepted || r.state(last) != m.Accepted {
		t.Fatal("both should have landed")
	}
	if n := len(r.transitions(goal)[string(m.PiecesAccepted)]); n != 1 || r.state(goal) != m.Designing {
		t.Fatalf("woke %d times, now %s", n, r.state(goal))
	}
	r.splitRules()
}
