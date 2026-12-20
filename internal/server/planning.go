package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/store"
)

// Message is one thing said in a conversation.
type Message struct {
	ID     int64     `json:"id"`
	Author string    `json:"author"` // user, planner, auditor, analyst or balto
	Body   string    `json:"body"`
	At     time.Time `json:"at"`
}

func messages(ctx context.Context, tx *store.Tx, piece int64) ([]Message, error) {
	rows, err := store.Find[store.Message](tx, store.Where{"piece_id": piece}, "id")
	out := []Message{}
	for _, r := range rows {
		out = append(out, Message{ID: r.ID, Author: r.Author, Body: r.Body, At: r.At})
	}
	return out, err
}

func (s *Server) say(ctx context.Context, tx *store.Tx, piece int64, author, body string) error {
	return store.Add(tx, &store.Message{PieceID: piece, Author: author, Body: body, At: s.now()})
}

// checkSpec refuses a spec that nothing could be built from. It sets no limit on
// the length: what the user signs off may describe a whole project.
func checkSpec(spec Spec) *Error {
	if strings.TrimSpace(spec.Title) == "" || len(spec.Requirements) == 0 {
		return refuse("bad_spec", "a spec needs a title and at least one requirement")
	}
	for i, r := range spec.Requirements {
		if strings.TrimSpace(r.Text) == "" {
			return refuse("bad_spec", "requirement %d is empty", i+1)
		}
		if r.Number != 0 && r.Number != i+1 {
			return refuse("bad_spec", "requirements are numbered in order; leave the numbers out")
		}
	}
	return nil
}

// saveSpec stores the next version of a piece's spec, with its requirements numbered as given, or in order.
func (s *Server) saveSpec(ctx context.Context, tx *store.Tx, piece int64, spec Spec, author string, from *int64) (id int64, version int, err error) {
	now := s.now()
	row := store.Spec{PieceID: piece, Title: spec.Title, OutOfScope: spec.OutOfScope, Assumptions: spec.Assumptions, Author: author,
		CreatedAt: &now, FromSpec: from}
	var reqs []store.Requirement
	for i, r := range spec.Requirements {
		if r.Number == 0 {
			r.Number = i + 1
		}
		reqs = append(reqs, store.Requirement{Number: r.Number, Text: r.Text, Judged: r.Judged})
	}
	err = store.AddSpec(tx, &row, reqs)
	return row.ID, row.Version, err
}

// newGoal adds a run's goal and starts work on it.
func (s *Server) newGoal(ctx context.Context, tx *store.Tx, run int64, spec Spec, from *int64) (int64, error) {
	r, err := store.Get[store.Run](tx, run)
	if err != nil {
		return 0, err
	}
	// Nothing is built until the project's recipe is proved.
	setup, err := s.setupFor(ctx, tx, r.ProjectID, run, false, "the project has no recipe yet")
	if err != nil {
		return 0, err
	}
	row := store.Piece{RunID: run, Kind: "goal", CreatedAt: s.now()}
	if err := store.Add(tx, &row); err != nil {
		return 0, err
	}
	piece := row.ID
	if _, _, err := s.saveSpec(ctx, tx, piece, spec, "server", from); err != nil {
		return 0, err
	}
	if setup != 0 {
		if err := store.Add(tx, &store.PieceAfter{PieceID: piece, AfterID: setup}); err != nil {
			return 0, err
		}
	}
	p, err := engine.Lock(tx, piece)
	if err != nil {
		return 0, err
	}
	return piece, engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.Created}}, s.now())
}

// Feature is one requirement that a project has already met, or is being built to meet.
type Feature = store.Feature

func (s *Server) features(ctx context.Context, tx *store.Tx, project int64) ([]Feature, error) {
	return store.Features(tx, project)
}

// What agents do in a conversation.

func (c *call) getConversation(ctx context.Context) (v PieceView, err error) {
	id := c.p.SpecID
	if c.a.Key.Duty != m.Plan && c.p.PinnedSpec != nil {
		id = *c.p.PinnedSpec
	}
	if id != 0 {
		if v.Spec, err = c.s.spec(ctx, c.tx, id); err != nil {
			return
		}
		var sp *store.Spec
		if sp, err = store.Get[store.Spec](c.tx, id); err != nil {
			return
		}
		v.Version = sp.Version
	}
	switch c.a.Key.Duty {
	case m.Plan:
		v.Guidance, v.Alone = c.p.Guidance, c.p.Snap.Alone
		if v.Messages, err = messages(ctx, c.tx, c.p.ID); err != nil || len(v.Messages) == 0 {
			return
		}
		if v.Answered, err = store.Answered(c.tx, c.p.ID); err != nil {
			return
		}
		err = store.Set[store.Attempt](c.tx, c.a.ID, store.Fields{"seen": v.Messages[len(v.Messages)-1].ID})
	case m.CheckSpec:
		// The spec alone: it must make sense to somebody who was not there.
	case m.Analyse, m.CheckChanges:
		if v.Existing, err = c.s.features(ctx, c.tx, c.p.ProjectID); err != nil {
			return
		}
		if c.a.Key.Duty == m.CheckChanges {
			v.Changes, err = changeList(ctx, c.tx, *c.p.ChangesID)
			return
		}
		v.Failures, err = store.Reasons(c.tx, c.p.ID, "analyst")
	}
	return
}

func (c *call) updateSpec(ctx context.Context, args []byte) (any, error) {
	var in struct {
		Base int  `json:"base"` // the version this one was made from; 0 for the first
		Spec Spec `json:"spec"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if e := checkSpec(in.Spec); e != nil {
		return nil, e
	}
	latest, err := latestVersion(ctx, c.tx, c.p.ID)
	if err != nil {
		return nil, err
	}
	if in.Base != latest {
		return nil, refuse("stale_spec", "the spec is now at version %d, not %d; read it again before changing it", latest, in.Base)
	}
	_, version, err := c.s.saveSpec(ctx, c.tx, c.p.ID, in.Spec, "planner", nil)
	return map[string]int{"version": version}, err
}

func latestVersion(ctx context.Context, tx *store.Tx, piece int64) (int, error) {
	return store.LatestVersion(tx, piece)
}

// reply ends a planner's job. It answers the user; only the user can end the conversation.
func (c *call) reply(ctx context.Context, args []byte, ready bool) (any, error) {
	var in struct {
		Text string `json:"text"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if strings.TrimSpace(in.Text) == "" {
		return nil, refuse("bad_arguments", "a message cannot be empty")
	}
	seen, more, err := store.Unanswered(c.tx, c.a.ID)
	if err != nil {
		return nil, err
	}
	if seen == 0 {
		return nil, refuse("not_read", "read the conversation with get_piece first")
	}
	kind := m.Answered
	if ready {
		if kind = m.SaidReady; c.p.SpecID == 0 {
			return nil, refuse("no_spec", "there is no spec yet")
		}
		c.p.PinnedSpec = &c.p.SpecID
	}
	if err := c.s.say(ctx, c.tx, c.p.ID, "planner", in.Text); err != nil {
		return nil, err
	}
	return none{}, engine.Apply(c.tx, c.p, engine.Change{Event: m.Event{Kind: kind, More: more}, Attempt: c.a.ID}, c.s.now())
}

// Finding is something a cold reader could not make sense of, or would not know how to test.
type Finding struct {
	Requirement int    `json:"requirement,omitempty"`
	Problem     string `json:"problem"`
}

func (c *call) submitSpecCheck(ctx context.Context, args []byte) (any, error) {
	var in struct {
		Findings []Finding `json:"findings"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if in.Findings == nil {
		in.Findings = []Finding{}
	}
	var said []string
	for _, f := range in.Findings {
		if strings.TrimSpace(f.Problem) == "" {
			return nil, refuse("bad_arguments", "say what the problem is")
		}
		if e := tooLong("a finding", f.Problem, objectionWords); e != nil {
			return nil, e
		}
		line := f.Problem
		if f.Requirement != 0 {
			line = fmt.Sprintf("Requirement %d: %s", f.Requirement, f.Problem)
		}
		said = append(said, line)
	}
	if c.p.PinnedSpec == nil {
		return nil, refuse("no_spec", "there is no spec to check")
	}
	findings, _ := json.Marshal(in.Findings)
	if err := store.Add(c.tx, &store.SpecCheck{AttemptID: c.a.ID, SpecID: *c.p.PinnedSpec, Findings: findings}); err != nil {
		return nil, err
	}
	kind := m.SpecClear
	if len(said) > 0 {
		kind = m.SpecUnclear
		if err := c.s.say(ctx, c.tx, c.p.ID, "auditor", strings.Join(said, "\n")); err != nil {
			return nil, err
		}
		if c.p.Snap.Unread+1 >= m.MaxReadings {
			if err := c.s.say(ctx, c.tx, c.p.ID, "balto", fmt.Sprintf("The spec has come back %d times, so the planner waits for you now.", m.MaxReadings)); err != nil {
				return nil, err
			}
		}
	}
	if err := c.apply(ctx, kind, 0, ""); err != nil {
		return nil, err
	}
	return none{}, c.s.proceed(ctx, c.tx, c.p)
}

// ChangeItem is one line of the analyst's list.
type ChangeItem struct {
	Action      string `json:"action"`                // add, change, remove or keep
	Requirement int    `json:"requirement,omitempty"` // of the new spec
	Piece       int64  `json:"piece,omitempty"`       // the existing feature: its piece,
	Existing    int    `json:"existing,omitempty"`    // and its requirement there
	Why         string `json:"why,omitempty"`

	// Code that Balto has no record of building has no pieces. It is named by where it is.
	Paths []string `json:"paths,omitempty"`
}

// recorded reports whether an item is about a feature that Balto built.
func (i ChangeItem) recorded() bool { return i.Piece != 0 || i.Existing != 0 }

// Clash is an earlier requirement that the new spec contradicts without saying so.
type Clash struct {
	Piece    int64  `json:"piece"`
	Existing int    `json:"existing"`
	Why      string `json:"why"`
}

type ChangeList struct {
	Items   []ChangeItem `json:"items"`
	Clashes []Clash      `json:"clashes"`
	Status  string       `json:"status,omitempty"`
}

func changeList(ctx context.Context, tx *store.Tx, id int64) (*ChangeList, error) {
	row, err := store.Get[store.ChangeList](tx, id)
	if err != nil {
		return nil, err
	}
	l := &ChangeList{Status: row.Status}
	if err := json.Unmarshal(row.Items, &l.Items); err != nil {
		return nil, err
	}
	return l, json.Unmarshal(row.Clashes, &l.Clashes)
}

func find(fs []Feature, piece int64, number int) *Feature {
	for i, f := range fs {
		if f.Piece == piece && f.Number == number {
			return &fs[i]
		}
	}
	return nil
}

// checkList makes sure that nothing is left out: every requirement of the new
// spec, and every existing feature, must be accounted for.
func checkList(l ChangeList, spec Spec, existing []Feature, code bool) *Error {
	covered, seen := map[int]bool{}, map[[2]int64]bool{}
	for i, it := range l.Items {
		n := i + 1
		old := it.recorded()
		if len(it.Paths) > 0 && !code {
			return refuse("bad_list", "item %d: only projects about code have paths", n)
		}
		byPath := code && !old && len(it.Paths) > 0
		switch it.Action {
		case "add":
			if old || it.Requirement == 0 {
				return refuse("bad_list", "item %d: add names a requirement of the new spec, and no existing feature", n)
			}
		case "change":
			if !(old || byPath) || it.Requirement == 0 {
				return refuse("bad_list", "item %d: change names an existing feature, or the paths of existing code, and the requirement that replaces it", n)
			}
		case "remove", "keep":
			if !old && !byPath {
				return refuse("bad_list", "item %d: %s names an existing feature, or the paths of existing code", n, it.Action)
			}
			if byPath && it.Action == "remove" && it.Requirement == 0 {
				return refuse("bad_list", "item %d: say which requirement asks for this code to be removed", n)
			}
		default:
			return refuse("bad_list", "item %d: an action is add, change, remove or keep", n)
		}
		if it.Action != "keep" && it.Action != "add" && strings.TrimSpace(it.Why) == "" {
			return refuse("bad_list", "item %d: say why", n)
		}
		if it.Requirement != 0 {
			if it.Requirement < 0 || it.Requirement > len(spec.Requirements) {
				return refuse("bad_list", "item %d: the new spec has no requirement %d", n, it.Requirement)
			}
			covered[it.Requirement] = true
		}
		if old {
			if find(existing, it.Piece, it.Existing) == nil {
				return refuse("bad_list", "item %d: piece %d has no requirement %d", n, it.Piece, it.Existing)
			}
			k := [2]int64{it.Piece, int64(it.Existing)}
			if seen[k] {
				return refuse("bad_list", "item %d: requirement %d of piece %d is listed twice", n, it.Existing, it.Piece)
			}
			seen[k] = true
		}
	}
	for _, r := range spec.Requirements {
		if !covered[r.Number] {
			return refuse("bad_list", "requirement %d of the new spec is missing from the list", r.Number)
		}
	}
	for _, f := range existing {
		if !seen[[2]int64{f.Piece, int64(f.Number)}] {
			return refuse("bad_list", "the list does not say what happens to requirement %d of piece %d", f.Number, f.Piece)
		}
	}
	for _, c := range l.Clashes {
		if find(existing, c.Piece, c.Existing) == nil || strings.TrimSpace(c.Why) == "" {
			return refuse("bad_list", "a clash names an existing feature and says why")
		}
	}
	return nil
}

func (c *call) submitChanges(ctx context.Context, args []byte) (any, error) {
	var in ChangeList
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if in.Items == nil {
		in.Items = []ChangeItem{}
	}
	if in.Clashes == nil {
		in.Clashes = []Clash{}
	}
	spec, err := c.s.spec(ctx, c.tx, *c.p.PinnedSpec)
	if err != nil {
		return nil, err
	}
	existing, err := c.s.features(ctx, c.tx, c.p.ProjectID)
	if err != nil {
		return nil, err
	}
	code := c.p.Work != "toy"
	if e := checkList(in, spec, existing, code); e != nil {
		return nil, e
	}
	if code {
		mine, err := store.Get[store.Attempt](c.tx, c.a.ID)
		if err != nil {
			return nil, err
		}
		base := mine.Base
		for i, it := range in.Items {
			for _, p := range it.Paths {
				if it.Action != "add" && !c.s.cfg.Repos.Has(ctx, c.p.ProjectID, base, p) {
					return nil, refuse("bad_list", "item %d: there is no %s in the project", i+1, p)
				}
			}
		}
	}
	items, _ := json.Marshal(in.Items)
	clashes, _ := json.Marshal(in.Clashes)
	l := store.ChangeList{PieceID: c.p.ID, AttemptID: c.a.ID, SpecID: *c.p.PinnedSpec, Items: items, Clashes: clashes, Status: "open", At: c.s.now()}
	if err := store.Add(c.tx, &l); err != nil {
		return nil, err
	}
	return none{}, c.apply(ctx, m.ChangesSubmitted, l.ID, "")
}

func (c *call) submitChangeCheck(ctx context.Context, args []byte) (any, error) {
	var in struct {
		Pass   bool   `json:"pass"`
		Reason string `json:"reason"`
	}
	if e := decode(args, &in); e != nil {
		return nil, e
	}
	if e := tooLong("the reason", in.Reason, objectionWords); e != nil {
		return nil, e
	}
	id := *c.p.ChangesID
	status := func(s string) error {
		return store.Set[store.ChangeList](c.tx, id, store.Fields{"status": s})
	}
	if !in.Pass {
		if strings.TrimSpace(in.Reason) == "" {
			return nil, refuse("bad_arguments", "say what is wrong with the list")
		}
		if err := status("rejected"); err != nil {
			return nil, err
		}
		return none{}, c.apply(ctx, m.ChangesRejected, 0, in.Reason)
	}
	ask, err := c.questions(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(ask) > 0 {
		if err := c.s.say(ctx, c.tx, c.p.ID, "analyst", strings.Join(ask, "\n")); err != nil {
			return nil, err
		}
		if err := status("asked"); err != nil {
			return nil, err
		}
		return none{}, engine.Apply(c.tx, c.p, engine.Change{Event: m.Event{Kind: m.ChangesApproved, Ask: true}, Attempt: c.a.ID,
			Reason: "the user has to decide something first"}, c.s.now())
	}
	if err := status("done"); err != nil {
		return nil, err
	}
	if err := c.apply(ctx, m.ChangesApproved, 0, ""); err != nil {
		return nil, err
	}
	return none{}, c.s.proceed(ctx, c.tx, c.p)
}

// questions lists what must go back to the user: a clash that the user has not been told
// about yet, and any change to finished work, which Balto cannot make before stage 1c.
func (c *call) questions(ctx context.Context, list int64) ([]string, error) {
	l, err := changeList(ctx, c.tx, list)
	if err != nil {
		return nil, err
	}
	existing, err := c.s.features(ctx, c.tx, c.p.ProjectID)
	if err != nil {
		return nil, err
	}
	var ask []string
	conv, err := store.First[store.Conversation](c.tx, store.Where{"piece_id": c.p.ID})
	if err != nil {
		return nil, err
	}
	told := []string(conv.AcceptedClashes)
	for _, it := range l.Items {
		f := find(existing, it.Piece, it.Existing)
		if f != nil && f.Finished && (it.Action == "change" || it.Action == "remove") {
			ask = append(ask, fmt.Sprintf("This would %s finished work: %q (piece %d). %s. Balto cannot change finished work yet, so leave this out for now.",
				it.Action, f.Text, f.Piece, strings.TrimSuffix(it.Why, ".")))
		}
	}
	for _, cl := range l.Clashes {
		key := fmt.Sprintf("%d:%d", cl.Piece, cl.Existing)
		f := find(existing, cl.Piece, cl.Existing)
		if f == nil || slices.Contains(told, key) {
			continue
		}
		told = append(told, key)
		ask = append(ask, fmt.Sprintf("This clashes with something you asked for earlier: %q (piece %d). %s. Sign off again if you want it anyway.",
			f.Text, f.Piece, strings.TrimSuffix(cl.Why, ".")))
	}
	_, err = store.SetWhere[store.Conversation](c.tx, store.Where{"piece_id": c.p.ID}, store.Fields{"accepted_clashes": store.List[string](told)})
	return ask, err
}

// proceed records a sign-off once it counts, and hands the work over when
// nothing stands in the way. The caller is in a writing transaction.
func (s *Server) proceed(ctx context.Context, tx *store.Tx, p *engine.Piece) error {
	if p.Snap.State != m.Analysing && p.Snap.State != m.HandedOff {
		return nil
	}
	if _, err := store.SetWhere[store.Spec](tx, store.Where{"id": p.PinnedSpec, "signed_at": nil}, store.Fields{"signed_at": s.now()}); err != nil {
		return err
	}
	if p.Snap.State != m.HandedOff {
		return nil
	}
	spec, err := s.spec(ctx, tx, *p.PinnedSpec)
	if err != nil {
		return err
	}
	adds := spec
	if p.ChangesID != nil {
		l, err := changeList(ctx, tx, *p.ChangesID)
		if err != nil {
			return err
		}
		if adds, err = s.applyChanges(ctx, tx, p, spec, l); err != nil {
			return err
		}
	}
	if len(adds.Requirements) == 0 {
		n, err := store.SetWhere[store.Run](tx, store.Where{"id": p.RunID, "status": "planning"}, store.Fields{"status": "finished", "finished_at": s.now()})
		if err != nil || n == 0 {
			return err
		}
		return s.withdrawSetup(ctx, tx, p.RunID, "nothing is to be built in this run")
	}
	run := p.RunID
	if p.RunStatus != "planning" { // the run it was meant to change ended in the meantime
		r := store.Run{ProjectID: p.ProjectID, Status: "active", CreatedAt: s.now()}
		if err := store.Add(tx, &r); err != nil {
			return err
		}
		run = r.ID
	}
	var most *int
	if n := defaultAttempts; p.Work != "toy" {
		most = &n
	}
	if err := store.Set[store.Run](tx, run, store.Fields{"status": "active", "max_attempts": most}); err != nil {
		return err
	}
	piece, err := s.newGoal(ctx, tx, run, adds, p.PinnedSpec)
	if err != nil {
		return err
	}
	return s.say(ctx, tx, p.ID, "balto", fmt.Sprintf("Handed over as run %d, piece %d.", run, piece))
}

// applyChanges gives every goal in progress that the list affects a new version of
// its spec. It returns what is left for a new goal.
func (s *Server) applyChanges(ctx context.Context, tx *store.Tx, p *engine.Piece, spec Spec, l *ChangeList) (Spec, error) {
	adds := spec
	adds.Requirements = nil
	for _, r := range spec.Requirements {
		// To Balto, whatever is about code that it has no record of is new work. That
		// includes what must stay as it is, since somebody has to make sure of it.
		if slices.ContainsFunc(l.Items, func(it ChangeItem) bool { return it.Requirement == r.Number && !it.recorded() }) {
			r.Number = 0
			adds.Requirements = append(adds.Requirements, r)
		}
	}
	// The goal of the run that this conversation is about, if it is still being built.
	target, err := store.TargetGoal(tx, p.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return adds, err
	}
	affected := map[int64]bool{}
	if target != 0 && len(adds.Requirements) > 0 {
		affected[target] = true
	}
	for _, it := range l.Items {
		if it.recorded() && (it.Action == "change" || it.Action == "remove") {
			affected[it.Piece] = true
		}
	}
	order := []int64{}
	for id := range affected {
		order = append(order, id)
	}
	slices.Sort(order)
	for _, id := range order {
		g, err := engine.Lock(tx, id)
		if err != nil {
			return adds, err
		}
		if g.Snap.State.Final() {
			continue // withdrawn since the list was made
		}
		old, err := s.spec(ctx, tx, g.SpecID)
		if err != nil {
			return adds, err
		}
		touched, last := []int{}, 0
		next := old
		next.Requirements = nil
		for _, r := range old.Requirements {
			last = max(last, r.Number)
			i := slices.IndexFunc(l.Items, func(it ChangeItem) bool { return it.Piece == id && it.Existing == r.Number })
			if i >= 0 && l.Items[i].Action != "keep" {
				touched = append(touched, r.Number)
				if l.Items[i].Action == "remove" {
					continue
				}
				to := spec.Requirements[l.Items[i].Requirement-1]
				r.Text, r.Judged = to.Text, to.Judged
			}
			next.Requirements = append(next.Requirements, r)
		}
		if id == target {
			for _, r := range adds.Requirements {
				last++
				r.Number = last
				next.Requirements = append(next.Requirements, r)
			}
			adds.Requirements = nil
			next.Assumptions = append(next.Assumptions, spec.Assumptions...)
			next.OutOfScope = strings.TrimSpace(next.OutOfScope + " " + spec.OutOfScope)
		}
		if len(next.Requirements) == 0 {
			if err := engine.Apply(tx, g, engine.Change{Event: m.Event{Kind: m.RunCancelled}, Reason: "everything it was for was removed"}, s.now()); err != nil {
				return adds, err
			}
			if err := s.withdrawBelow(ctx, tx, id, m.RunCancelled, "everything it was for was removed"); err != nil {
				return adds, err
			}
			if err := store.Set[store.Run](tx, g.RunID, store.Fields{"status": "cancelled"}); err != nil {
				return adds, err
			}
			continue
		}
		if _, _, err := s.saveSpec(ctx, tx, id, next, "server", p.PinnedSpec); err != nil {
			return adds, err
		}
		// Auditors' tests outlive a result, but not the requirement they were written for.
		if _, err := store.SetWhere[store.Test](tx, store.Where{"piece_id": id, "requirement": touched},
			store.Fields{"fair": false, "unfair": "the spec changed", "questioned": false}); err != nil {
			return adds, err
		}
		if _, err := store.SetWhere[store.Test](tx, store.Where{"piece_id": id}, store.Fields{"questioned": false}); err != nil {
			return adds, err
		}
		if err := engine.Apply(tx, g, engine.Change{Event: m.Event{Kind: m.SpecChanged}, Reason: "the user changed what is wanted"}, s.now()); err != nil {
			return adds, err
		}
		// What has landed stays, and the goal is planned again from the code as it is.
		if err := s.withdrawBelow(ctx, tx, id, m.NotWanted, "the spec of the goal changed"); err != nil {
			return adds, err
		}
		if err := s.say(ctx, tx, p.ID, "balto", fmt.Sprintf("Run %d now works to the new spec.", g.RunID)); err != nil {
			return adds, err
		}
	}
	return adds, nil
}

// What the user does in a conversation.

// Draft is a spec as it stands.
type Draft struct {
	Version  int       `json:"version"`
	Author   string    `json:"author"`
	Spec     Spec      `json:"spec"`
	Read     bool      `json:"read"` // an auditor has read this version cold
	Findings []Finding `json:"findings,omitempty"`
	Signed   bool      `json:"signed"`
}

type Conversation struct {
	Project  string      `json:"project"`
	Piece    int64       `json:"piece"`
	Change   bool        `json:"change"` // about a project that already has work in it
	Target   *int64      `json:"target_run,omitempty"`
	State    m.State     `json:"state"`
	Waiting  string      `json:"waiting_for"`       // you, planner, auditor, analyst or nobody
	Doing    string      `json:"doing,omitempty"`   // what that agent is busy with
	Blocked  string      `json:"blocked,omitempty"` // why nobody has started on it
	Draft    *Draft      `json:"draft,omitempty"`
	Messages []Message   `json:"messages"`
	Changes  *ChangeList `json:"changes,omitempty"`
}

// OpenRequest continues a project's conversation, or starts one.
type OpenRequest struct {
	Project string
	Run     int64 // the run in progress to change; by default, the only one
	New     bool  // not about the run in progress
	Spec    *Spec // a spec that is already written
	Yes     bool  // sign it off as soon as an auditor finds nothing unclear
}

func (s *Server) OpenConversation(ctx context.Context, q OpenRequest) (opened bool, err error) {
	if q.Spec != nil {
		if e := checkSpec(*q.Spec); e != nil {
			return false, e
		}
	} else if q.Yes {
		return false, refuse("bad_request", "only a written spec can be signed off in advance")
	}
	err = s.db.Write(ctx, "open conversation", func(tx *store.Tx) error {
		opened = false
		j, err := store.First[store.Project](tx, store.Where{"name": q.Project})
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_found", "there is no project called %q", q.Project)
		} else if err != nil {
			return err
		}
		project := j.ID
		var piece int64
		open, err := store.First[store.Conversation](tx, store.Where{"project_id": project, "closed": false})
		if err == nil {
			piece = open.PieceID
			if q.Run != 0 || q.New {
				return refuse("already_open", "there is already an open conversation about %s; finish or abandon it first", q.Project)
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		} else if piece, err = s.startConversation(ctx, tx, project, q); err != nil {
			return err
		} else {
			opened = true
		}
		if q.Spec == nil {
			return nil
		}
		p, err := engine.Lock(tx, piece)
		if err != nil {
			return err
		}
		id, _, err := s.saveSpec(ctx, tx, piece, *q.Spec, "user", nil)
		if err != nil {
			return err
		}
		p.PinnedSpec = &id
		kind := m.SpecSent
		if q.Yes {
			kind, p.Snap.Alone = m.SignedOff, true
			if err := store.Set[store.Piece](tx, piece, store.Fields{"alone": true}); err != nil {
				return err
			}
		}
		return s.byUser(ctx, tx, p, m.Event{Kind: kind})
	})
	return
}

// byUser applies something the user did, or says why it cannot be done now.
func (s *Server) byUser(ctx context.Context, tx *store.Tx, p *engine.Piece, e m.Event) error {
	if p.Snap.State == m.Analysing {
		return refuse("signed_off", "you have signed this off, and the analyst is working on it; wait for that, or abandon it")
	}
	return engine.Apply(tx, p, engine.Change{Event: e}, s.now())
}

func (s *Server) startConversation(ctx context.Context, tx *store.Tx, project int64, q OpenRequest) (int64, error) {
	busy, err := store.BusyRuns(tx, project)
	if err != nil {
		return 0, err
	}
	var target *int64
	switch {
	case q.Run != 0:
		if !slices.Contains(busy, q.Run) {
			return 0, refuse("not_found", "run %d is not in progress in this project", q.Run)
		}
		target = &q.Run
	case q.New || len(busy) == 0:
	case len(busy) == 1:
		target = &busy[0]
	default:
		return 0, refuse("which_run", "runs %v are in progress; say which one to change, or that this is something new", busy)
	}
	var run int64
	if target != nil {
		run = *target
	} else {
		r := store.Run{ProjectID: project, Status: "planning", CreatedAt: s.now()}
		if err := store.Add(tx, &r); err != nil {
			return 0, err
		}
		run = r.ID
	}
	// The project's recipe is worked out while the user talks, so that it is ready at the sign-off.
	if _, err := s.setupFor(ctx, tx, project, run, false, "the project has no recipe yet"); err != nil {
		return 0, err
	}
	row := store.Piece{RunID: run, Kind: "plan", CreatedAt: s.now()}
	if err := store.Add(tx, &row); err != nil {
		return 0, err
	}
	piece := row.ID
	if err := store.Add(tx, &store.Conversation{PieceID: piece, ProjectID: project, TargetRun: target, CreatedAt: s.now()}); err != nil {
		return 0, err
	}
	p, err := engine.Lock(tx, piece)
	if err != nil {
		return 0, err
	}
	return piece, engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.Opened}}, s.now())
}

// talk runs fn on a project's open conversation, in one writing transaction.
func (s *Server) talk(ctx context.Context, name, project string, fn func(*store.Tx, *engine.Piece) error) error {
	return s.db.Write(ctx, name, func(tx *store.Tx) error {
		piece, err := store.OpenConversation(tx, project)
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_found", "there is no open conversation about %q", project)
		} else if err != nil {
			return err
		}
		p, err := engine.Lock(tx, piece)
		if err != nil {
			return err
		}
		if p.Snap.State.Final() {
			return refuse("not_found", "that conversation has just ended")
		}
		return fn(tx, p)
	})
}

func (s *Server) Say(ctx context.Context, project, text string) error {
	if strings.TrimSpace(text) == "" {
		return refuse("bad_request", "there is nothing to say")
	}
	return s.talk(ctx, "say", project, func(tx *store.Tx, p *engine.Piece) error {
		if err := s.say(ctx, tx, p.ID, "user", text); err != nil {
			return err
		}
		return s.byUser(ctx, tx, p, m.Event{Kind: m.Spoke})
	})
}

// EditSpec saves the user's own version of the spec.
func (s *Server) EditSpec(ctx context.Context, project string, spec Spec) (version int, err error) {
	if e := checkSpec(spec); e != nil {
		return 0, e
	}
	err = s.talk(ctx, "edit spec", project, func(tx *store.Tx, p *engine.Piece) error {
		if _, version, err = s.saveSpec(ctx, tx, p.ID, spec, "user", nil); err != nil {
			return err
		}
		return s.byUser(ctx, tx, p, m.Event{Kind: m.SpecEdited})
	})
	return
}

// SignOff accepts exactly the version that the user read. If no auditor has read
// that version cold, one does so first, and the sign-off counts only if nothing
// is unclear. Signing off the same version again overrules the auditor.
func (s *Server) SignOff(ctx context.Context, project string, version int) error {
	return s.talk(ctx, "sign off", project, func(tx *store.Tx, p *engine.Piece) error {
		latest, err := latestVersion(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		if latest == 0 {
			return refuse("no_spec", "there is no spec to sign off yet")
		}
		if version != latest {
			return refuse("old_version", "the spec is now at version %d, not %d; read it before you sign it off", latest, version)
		}
		read, err := store.Exists[store.SpecCheck](tx, store.Where{"spec_id": p.SpecID})
		if err != nil {
			return err
		}
		p.PinnedSpec = &p.SpecID
		if err := s.byUser(ctx, tx, p, m.Event{Kind: m.SignedOff, Read: read}); err != nil {
			return err
		}
		return s.proceed(ctx, tx, p)
	})
}

// Abandon ends a conversation without building anything.
func (s *Server) Abandon(ctx context.Context, project string) error {
	return s.talk(ctx, "abandon", project, func(tx *store.Tx, p *engine.Piece) error {
		if err := engine.Apply(tx, p, engine.Change{Event: m.Event{Kind: m.RunCancelled}, Reason: "the user abandoned it"}, s.now()); err != nil {
			return err
		}
		n, err := store.SetWhere[store.Run](tx, store.Where{"id": p.RunID, "status": "planning"}, store.Fields{"status": "cancelled"})
		if err != nil || n == 0 {
			return err
		}
		return s.withdrawSetup(ctx, tx, p.RunID, "the conversation was abandoned")
	})
}

// Conversation shows a project's open conversation, or its last one.
func (s *Server) Conversation(ctx context.Context, project string) (c Conversation, err error) {
	err = s.db.Read(ctx, func(tx *store.Tx) error {
		c = Conversation{Project: project}
		conv, err := store.LastConversation(tx, project)
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_found", "nothing has been planned for %q yet", project)
		} else if err != nil {
			return err
		}
		c.Piece, c.Target = conv.PieceID, conv.TargetRun
		p, err := engine.Lock(tx, c.Piece)
		if err != nil {
			return err
		}
		c.State, c.Change = p.Snap.State, p.Snap.Change
		switch st := p.Snap.State; {
		case st == m.Talking && !p.Snap.Have.Replied:
			c.Waiting = "planner"
		case st == m.CheckingSpec, st == m.Analysing && p.Snap.Have.Changes:
			c.Waiting = "auditor"
		case st == m.Analysing:
			c.Waiting = "analyst"
		case st.Final():
			c.Waiting = "nobody"
		default:
			c.Waiting = "you"
		}
		if c.Waiting != "you" && c.Waiting != "nobody" {
			a, err := store.First[store.Attempt](tx, store.Where{"piece_id": c.Piece, "ended_at": nil}, "id desc")
			if err == nil {
				c.Doing = a.Doing
			} else if errors.Is(err, store.ErrNotFound) {
				c.Blocked, _, err = s.blocked(ctx, tx, c.Piece)
			}
			if err != nil {
				return err
			}
		}
		if c.Messages, err = messages(ctx, tx, c.Piece); err != nil {
			return err
		}
		if p.SpecID != 0 {
			d := &Draft{}
			if d.Spec, err = s.spec(ctx, tx, p.SpecID); err != nil {
				return err
			}
			sp, err := store.Get[store.Spec](tx, p.SpecID)
			if err != nil {
				return err
			}
			d.Version, d.Author, d.Signed = sp.Version, sp.Author, sp.SignedAt != nil
			check, err := store.First[store.SpecCheck](tx, store.Where{"spec_id": p.SpecID}, "attempt_id desc")
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if d.Read = err == nil; d.Read {
				if err := json.Unmarshal(check.Findings, &d.Findings); err != nil {
					return err
				}
			}
			c.Draft = d
		}
		last, err := store.First[store.ChangeList](tx, store.Where{"piece_id": c.Piece}, "id desc")
		if errors.Is(err, store.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		c.Changes, err = changeList(ctx, tx, last.ID)
		return err
	})
	return
}

// blocked says why nobody has started on a piece's waiting jobs, or "".
func (s *Server) blocked(ctx context.Context, tx *store.Tx, piece int64) (why string, soon bool, err error) {
	now := s.now()
	j, err := store.FirstReadyJob(tx, piece)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	duty, kind, ready, outage, ok := j.Duty, j.Kind, j.ReadyAt, j.Outage, j.Checked
	if outage != "" {
		return "an agent could not run: " + outage, false, nil
	}
	if !ok {
		return "nothing of the project is run, and no agent reads it, until its code is checked", true, nil
	}
	if now.Sub(ready) < 5*time.Second {
		return "", false, nil
	}
	able, err := store.AbleWorkers(tx, now.Add(-s.cfg.Silence), kind, duty)
	if err != nil {
		return "", false, err
	}
	if len(able) > 0 && able[0].Paused != "" {
		if why, soon = able[0].Paused, able[0].Until != nil; soon {
			why += "; it goes on at " + able[0].Until.Local().Format("15:04 on 2 January")
		}
	}
	if len(able) == 0 {
		why = fmt.Sprintf("no connected worker can do this (%s, for %s work)", strings.ReplaceAll(duty, "_", " "), kind)
	}
	return why, soon, err
}

// Need is something that cannot go on without the user.
type Need = store.Need

func (s *Server) Needs(ctx context.Context) (needs []Need, err error) {
	err = s.db.Read(ctx, func(tx *store.Tx) error {
		if needs, err = store.WaitingForUser(tx); err != nil {
			return err
		}
		// Only the user clears what a check of the code found.
		flagged, err := store.Flagged(tx)
		if err != nil {
			return err
		}
		needs = append(needs, flagged...)
		return s.waiting(ctx, tx, &needs)
	})
	return
}

// waiting adds the work that nobody can start on, and the runs that have used up their agent runs.
func (s *Server) waiting(ctx context.Context, tx *store.Tx, needs *[]Need) error {
	waiting, err := store.IdlePieces(tx, s.now().Add(-10*time.Second))
	if err != nil {
		return err
	}
	said := map[string]bool{}
	for _, w := range waiting {
		why, soon, err := s.blocked(ctx, tx, w.Piece)
		if err != nil {
			return err
		}
		if why != "" && !said[why] {
			said[why] = true
			kind := "blocked"
			if soon {
				kind = "wait"
			}
			*needs = append(*needs, Need{Project: w.Project, Piece: w.Piece, What: why, Do: "balto status shows the workers", Since: w.Since, Kind: kind})
		}
	}
	for _, more := range []func(*store.Tx) ([]Need, error){store.BlockedLandings, store.LandingsWaitingForSetup, store.RunsAtLimit, store.OverBudget} {
		found, err := more(tx)
		if err != nil {
			return err
		}
		*needs = append(*needs, found...)
	}
	return nil
}
