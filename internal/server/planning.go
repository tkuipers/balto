package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"balto/internal/engine"
	m "balto/internal/machine"
)

// Message is one thing said in a conversation.
type Message struct {
	ID     int64     `json:"id"`
	Author string    `json:"author"` // user, planner, auditor, analyst or balto
	Body   string    `json:"body"`
	At     time.Time `json:"at"`
}

func messages(ctx context.Context, tx pgx.Tx, piece int64) ([]Message, error) {
	rows, err := tx.Query(ctx, "select id, author, body, at from messages where piece_id = $1 order by id", piece)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Message])
}

func (s *Server) say(ctx context.Context, tx pgx.Tx, piece int64, author, body string) error {
	_, err := tx.Exec(ctx, "insert into messages (piece_id, author, body, at) values ($1, $2, $3, $4)", piece, author, body, s.now())
	return err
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
func (s *Server) saveSpec(ctx context.Context, tx pgx.Tx, piece int64, spec Spec, author string, from *int64) (id int64, version int, err error) {
	if spec.Assumptions == nil {
		spec.Assumptions = []string{}
	}
	if err = tx.QueryRow(ctx, `insert into specs (piece_id, version, title, out_of_scope, assumptions, author, created_at, from_spec)
		values ($1, 1 + coalesce((select max(version) from specs where piece_id = $1), 0), $2, $3, $4, $5, $6, $7) returning id, version`,
		piece, spec.Title, spec.OutOfScope, spec.Assumptions, author, s.now(), from).Scan(&id, &version); err != nil {
		return
	}
	for i, r := range spec.Requirements {
		if r.Number == 0 {
			r.Number = i + 1
		}
		if _, err = tx.Exec(ctx, "insert into requirements values ($1, $2, $3, $4)", id, r.Number, r.Text, r.Judged); err != nil {
			return
		}
	}
	return
}

// newGoal adds a run's goal and starts work on it.
func (s *Server) newGoal(ctx context.Context, tx pgx.Tx, run int64, spec Spec, from *int64) (int64, error) {
	var project int64
	if err := tx.QueryRow(ctx, "select project_id from runs where id = $1", run).Scan(&project); err != nil {
		return 0, err
	}
	// Nothing is built until the project's recipe is proved.
	setup, err := s.setupFor(ctx, tx, project, run, false, "the project has no recipe yet")
	if err != nil {
		return 0, err
	}
	var piece int64
	if err := tx.QueryRow(ctx, "insert into pieces (run_id, created_at) values ($1, $2) returning id", run, s.now()).Scan(&piece); err != nil {
		return 0, err
	}
	if _, _, err := s.saveSpec(ctx, tx, piece, spec, "server", from); err != nil {
		return 0, err
	}
	if setup != 0 {
		if _, err := tx.Exec(ctx, "insert into piece_after values ($1, $2)", piece, setup); err != nil {
			return 0, err
		}
	}
	p, err := engine.Lock(ctx, tx, piece, false)
	if err != nil {
		return 0, err
	}
	return piece, engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.Created}}, s.now())
}

// Feature is one requirement that a project has already met, or is being built to meet.
type Feature struct {
	Piece    int64   `json:"piece"`
	Run      int64   `json:"run"`
	Title    string  `json:"title"`
	State    m.State `json:"state"`
	Number   int     `json:"requirement"`
	Text     string  `json:"text"`
	Judged   bool    `json:"judged,omitempty"`
	Finished bool    `json:"finished"`
}

func (s *Server) features(ctx context.Context, tx pgx.Tx, project int64) ([]Feature, error) {
	rows, err := tx.Query(ctx, `select p.id, p.run_id, sp.title, p.state, q.number, q.text, q.judged, p.state = 'accepted'
		from pieces p join runs r on r.id = p.run_id and r.project_id = $1
		join specs sp on sp.id = (select id from specs where piece_id = p.id order by version desc limit 1)
		join requirements q on q.spec_id = sp.id
		where p.kind = 'goal' and p.state <> 'withdrawn' order by p.id, q.number`, project)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Feature])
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
		if err = c.tx.QueryRow(ctx, "select version from specs where id = $1", id).Scan(&v.Version); err != nil {
			return
		}
	}
	switch c.a.Key.Duty {
	case m.Plan:
		v.Guidance = c.p.Guidance
		if v.Messages, err = messages(ctx, c.tx, c.p.ID); err != nil || len(v.Messages) == 0 {
			return
		}
		if err = c.tx.QueryRow(ctx, "select coalesce(max(seen), 0) from attempts where piece_id = $1 and duty = 'plan' and outcome = 'done'", c.p.ID).
			Scan(&v.Answered); err != nil {
			return
		}
		_, err = c.tx.Exec(ctx, "update attempts set seen = $2 where id = $1", c.a.ID, v.Messages[len(v.Messages)-1].ID)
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
		var rows pgx.Rows
		if rows, err = c.tx.Query(ctx, "select reason from transitions where piece_id = $1 and charged = 'analyst' and reason <> '' order by id", c.p.ID); err != nil {
			return
		}
		v.Failures, err = pgx.CollectRows(rows, pgx.RowTo[string])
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

func latestVersion(ctx context.Context, tx pgx.Tx, piece int64) (v int, err error) {
	err = tx.QueryRow(ctx, "select coalesce(max(version), 0) from specs where piece_id = $1", piece).Scan(&v)
	return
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
	var seen int64
	var more bool
	if err := c.tx.QueryRow(ctx, `select seen, exists (select from messages where piece_id = a.piece_id and author <> 'planner' and id > a.seen)
		from attempts a where id = $1`, c.a.ID).Scan(&seen, &more); err != nil {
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
	return none{}, engine.Apply(ctx, c.tx, c.p, engine.Change{Event: m.Event{Kind: kind, More: more}, Attempt: c.a.ID}, c.s.now())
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
	if _, err := c.tx.Exec(ctx, "insert into spec_checks values ($1, $2, $3)", c.a.ID, c.p.PinnedSpec, in.Findings); err != nil {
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

func changeList(ctx context.Context, tx pgx.Tx, id int64) (*ChangeList, error) {
	l := &ChangeList{}
	return l, tx.QueryRow(ctx, "select items, clashes, status from change_lists where id = $1", id).Scan(&l.Items, &l.Clashes, &l.Status)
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
		var base string
		if err := c.tx.QueryRow(ctx, "select base from attempts where id = $1", c.a.ID).Scan(&base); err != nil {
			return nil, err
		}
		for i, it := range in.Items {
			for _, p := range it.Paths {
				if it.Action != "add" && !c.s.cfg.Repos.Has(ctx, c.p.ProjectID, base, p) {
					return nil, refuse("bad_list", "item %d: there is no %s in the project", i+1, p)
				}
			}
		}
	}
	var id int64
	if err := c.tx.QueryRow(ctx, "insert into change_lists (piece_id, attempt_id, spec_id, items, clashes, at) values ($1, $2, $3, $4, $5, $6) returning id",
		c.p.ID, c.a.ID, c.p.PinnedSpec, in.Items, in.Clashes, c.s.now()).Scan(&id); err != nil {
		return nil, err
	}
	return none{}, c.apply(ctx, m.ChangesSubmitted, id, "")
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
		_, err := c.tx.Exec(ctx, "update change_lists set status = $2 where id = $1", id, s)
		return err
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
		return none{}, engine.Apply(ctx, c.tx, c.p, engine.Change{Event: m.Event{Kind: m.ChangesApproved, Ask: true}, Attempt: c.a.ID,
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
	var told, ask []string
	if err := c.tx.QueryRow(ctx, "select accepted_clashes from conversations where piece_id = $1", c.p.ID).Scan(&told); err != nil {
		return nil, err
	}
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
	_, err = c.tx.Exec(ctx, "update conversations set accepted_clashes = $2 where piece_id = $1", c.p.ID, told)
	return ask, err
}

// proceed records a sign-off once it counts, and hands the work over when
// nothing stands in the way. The caller holds the project's lock.
func (s *Server) proceed(ctx context.Context, tx pgx.Tx, p *engine.Piece) error {
	if p.Snap.State != m.Analysing && p.Snap.State != m.HandedOff {
		return nil
	}
	if _, err := tx.Exec(ctx, "update specs set signed_at = $2 where id = $1 and signed_at is null", p.PinnedSpec, s.now()); err != nil {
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
		tag, err := tx.Exec(ctx, "update runs set status = 'finished', finished_at = $2 where id = $1 and status = 'planning'", p.RunID, s.now())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return s.withdrawSetup(ctx, tx, p.RunID, "nothing is to be built in this run")
	}
	run := p.RunID
	if p.RunStatus != "planning" { // the run it was meant to change ended in the meantime
		if err := tx.QueryRow(ctx, "insert into runs (project_id, status, created_at) values ($1, 'active', $2) returning id", p.ProjectID, s.now()).Scan(&run); err != nil {
			return err
		}
	}
	var most *int
	if n := defaultAttempts; p.Work != "toy" {
		most = &n
	}
	if _, err := tx.Exec(ctx, "update runs set status = 'active', max_attempts = $2 where id = $1", run, most); err != nil {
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
func (s *Server) applyChanges(ctx context.Context, tx pgx.Tx, p *engine.Piece, spec Spec, l *ChangeList) (Spec, error) {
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
	var target int64
	err := tx.QueryRow(ctx, `select g.id from conversations c join pieces g on g.run_id = c.target_run and g.kind = 'goal'
		where c.piece_id = $1 and g.state not in ('accepted', 'withdrawn')`, p.ID).Scan(&target)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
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
		g, err := engine.Lock(ctx, tx, id, false)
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
			if err := engine.Apply(ctx, tx, g, engine.Change{Event: m.Event{Kind: m.RunCancelled}, Reason: "everything it was for was removed"}, s.now()); err != nil {
				return adds, err
			}
			if err := s.withdrawBelow(ctx, tx, id, m.RunCancelled, "everything it was for was removed"); err != nil {
				return adds, err
			}
			if _, err := tx.Exec(ctx, "update runs set status = 'cancelled' where id = $1", g.RunID); err != nil {
				return adds, err
			}
			continue
		}
		if _, _, err := s.saveSpec(ctx, tx, id, next, "server", p.PinnedSpec); err != nil {
			return adds, err
		}
		// Auditors' tests outlive a result, but not the requirement they were written for.
		if _, err := tx.Exec(ctx, `update tests set fair = false, unfair = 'the spec changed', questioned = false
			where piece_id = $1 and requirement = any($2)`, id, touched); err != nil {
			return adds, err
		}
		if _, err := tx.Exec(ctx, "update tests set questioned = false where piece_id = $1", id); err != nil {
			return adds, err
		}
		if err := engine.Apply(ctx, tx, g, engine.Change{Event: m.Event{Kind: m.SpecChanged}, Reason: "the user changed what is wanted"}, s.now()); err != nil {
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
	err = s.db.Tx(ctx, "open conversation", func(tx pgx.Tx) error {
		opened = false
		var project int64
		err := tx.QueryRow(ctx, "select id from projects where name = $1 for no key update", q.Project).Scan(&project)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_found", "there is no project called %q", q.Project)
		} else if err != nil {
			return err
		}
		var piece int64
		err = tx.QueryRow(ctx, "select piece_id from conversations where project_id = $1 and not closed", project).Scan(&piece)
		if err == nil {
			if q.Run != 0 || q.New {
				return refuse("already_open", "there is already an open conversation about %s; finish or abandon it first", q.Project)
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		} else if piece, err = s.startConversation(ctx, tx, project, q); err != nil {
			return err
		} else {
			opened = true
		}
		if q.Spec == nil {
			return nil
		}
		p, err := engine.Lock(ctx, tx, piece, true)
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
			kind = m.SignedOff
		}
		return s.byUser(ctx, tx, p, m.Event{Kind: kind})
	})
	return
}

// byUser applies something the user did, or says why it cannot be done now.
func (s *Server) byUser(ctx context.Context, tx pgx.Tx, p *engine.Piece, e m.Event) error {
	if p.Snap.State == m.Analysing {
		return refuse("signed_off", "you have signed this off, and the analyst is working on it; wait for that, or abandon it")
	}
	return engine.Apply(ctx, tx, p, engine.Change{Event: e}, s.now())
}

func (s *Server) startConversation(ctx context.Context, tx pgx.Tx, project int64, q OpenRequest) (int64, error) {
	busy, err := ids(ctx, tx, `select r.id from runs r join pieces g on g.run_id = r.id and g.kind = 'goal' and g.state not in ('accepted', 'withdrawn')
		where r.project_id = $1 and r.status in ('active', 'paused') order by r.id`, project)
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
	} else if err := tx.QueryRow(ctx, "insert into runs (project_id, status, created_at) values ($1, 'planning', $2) returning id", project, s.now()).Scan(&run); err != nil {
		return 0, err
	}
	// The project's recipe is worked out while the user talks, so that it is ready at the sign-off.
	if _, err := s.setupFor(ctx, tx, project, run, false, "the project has no recipe yet"); err != nil {
		return 0, err
	}
	var piece int64
	if err := tx.QueryRow(ctx, "insert into pieces (run_id, kind, created_at) values ($1, 'plan', $2) returning id", run, s.now()).Scan(&piece); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "insert into conversations (piece_id, project_id, target_run, created_at) values ($1, $2, $3, $4)", piece, project, target, s.now()); err != nil {
		return 0, err
	}
	p, err := engine.Lock(ctx, tx, piece, true)
	if err != nil {
		return 0, err
	}
	return piece, engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.Opened}}, s.now())
}

// talk runs fn on a project's open conversation, with the whole project locked.
func (s *Server) talk(ctx context.Context, name, project string, fn func(pgx.Tx, *engine.Piece) error) error {
	return s.db.Tx(ctx, name, func(tx pgx.Tx) error {
		var piece int64
		err := tx.QueryRow(ctx, `select c.piece_id from conversations c join projects p on p.id = c.project_id where p.name = $1 and not c.closed`, project).Scan(&piece)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_found", "there is no open conversation about %q", project)
		} else if err != nil {
			return err
		}
		p, err := engine.Lock(ctx, tx, piece, true)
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
	return s.talk(ctx, "say", project, func(tx pgx.Tx, p *engine.Piece) error {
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
	err = s.talk(ctx, "edit spec", project, func(tx pgx.Tx, p *engine.Piece) error {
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
	return s.talk(ctx, "sign off", project, func(tx pgx.Tx, p *engine.Piece) error {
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
		var read bool
		if err := tx.QueryRow(ctx, "select exists (select from spec_checks where spec_id = $1)", p.SpecID).Scan(&read); err != nil {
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
	return s.talk(ctx, "abandon", project, func(tx pgx.Tx, p *engine.Piece) error {
		if err := engine.Apply(ctx, tx, p, engine.Change{Event: m.Event{Kind: m.RunCancelled}, Reason: "the user abandoned it"}, s.now()); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "update runs set status = 'cancelled' where id = $1 and status = 'planning'", p.RunID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return s.withdrawSetup(ctx, tx, p.RunID, "the conversation was abandoned")
	})
}

// Conversation shows a project's open conversation, or its last one.
func (s *Server) Conversation(ctx context.Context, project string) (c Conversation, err error) {
	err = s.db.Tx(ctx, "conversation", func(tx pgx.Tx) error {
		c = Conversation{Project: project}
		err := tx.QueryRow(ctx, `select c.piece_id, c.target_run from conversations c join projects p on p.id = c.project_id
			where p.name = $1 order by c.piece_id desc limit 1`, project).Scan(&c.Piece, &c.Target)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("not_found", "nothing has been planned for %q yet", project)
		} else if err != nil {
			return err
		}
		p, err := engine.Lock(ctx, tx, c.Piece, false)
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
			err := tx.QueryRow(ctx, "select doing from attempts where piece_id = $1 and ended_at is null order by id desc limit 1", c.Piece).Scan(&c.Doing)
			if errors.Is(err, pgx.ErrNoRows) {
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
			var findings []byte
			if err := tx.QueryRow(ctx, `select version, author, signed_at is not null,
				(select findings from spec_checks where spec_id = s.id order by attempt_id desc limit 1) from specs s where id = $1`, p.SpecID).
				Scan(&d.Version, &d.Author, &d.Signed, &findings); err != nil {
				return err
			}
			if d.Read = findings != nil; d.Read {
				if err := json.Unmarshal(findings, &d.Findings); err != nil {
					return err
				}
			}
			c.Draft = d
		}
		var list int64
		err = tx.QueryRow(ctx, "select id from change_lists where piece_id = $1 order by id desc limit 1", c.Piece).Scan(&list)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		c.Changes, err = changeList(ctx, tx, list)
		return err
	})
	return
}

// blocked says why nobody has started on a piece's waiting jobs, or "".
func (s *Server) blocked(ctx context.Context, tx pgx.Tx, piece int64) (why string, soon bool, err error) {
	now := s.now()
	var duty, kind, outage string
	var ready time.Time
	var ok bool
	err = tx.QueryRow(ctx, `select j.duty, w.kind, j.ready_at, coalesce((select reason from attempts where job_id = j.id and outcome = 'outage' order by id desc limit 1), ''),
			j.duty = 'vet' or `+checked+`
		from jobs j join pieces p on p.id = j.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		where j.piece_id = $1 and j.status = 'ready' order by j.id limit 1`, piece).Scan(&duty, &kind, &ready, &outage, &ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	if outage != "" {
		return "an agent could not run: " + outage, false, nil
	}
	if !ok {
		return "nothing of the project is run, and no agent reads it, until its code is checked", true, nil
	}
	if now.Sub(ready) < 5*time.Second {
		return "", false, nil
	}
	rows, err := tx.Query(ctx, `select paused, paused_until from workers v where not revoked and last_seen > $1
		and exists (select from worker_can c where c.worker_id = v.id and c.kind = $2 and c.duty in ('', $3)) order by paused`, now.Add(-s.cfg.Silence), kind, duty)
	if err != nil {
		return "", false, err
	}
	n := 0
	var paused string
	var until *time.Time
	_, err = pgx.ForEachRow(rows, []any{&paused, &until}, func() error {
		if n++; n == 1 && paused != "" {
			if why, soon = paused, until != nil; soon {
				why += "; it goes on at " + until.Local().Format("15:04 on 2 January")
			}
		}
		return nil
	})
	if n == 0 {
		why = fmt.Sprintf("no connected worker can do this (%s, for %s work)", strings.ReplaceAll(duty, "_", " "), kind)
	}
	return why, soon, err
}

// Need is something that cannot go on without the user.
type Need struct {
	Project string    `json:"project"`
	Piece   int64     `json:"piece,omitempty"`
	What    string    `json:"what"`
	Do      string    `json:"do"`
	Since   time.Time `json:"since"`
	Kind    string    `json:"kind"` // reply, signoff, stuck, trust, landing, limit, budget or blocked; or wait, if it goes on by itself
	Run     int64     `json:"run,omitempty"`
}

func (s *Server) Needs(ctx context.Context) (needs []Need, err error) {
	err = s.db.Tx(ctx, "needs", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select j.name, p.id,
				case p.state when 'ready' then 'the spec is ready for your sign-off' when 'talking' then 'the planner is waiting for your reply'
					else 'stuck: ' || t.reason || coalesce('; ' || (select case when count(*) = 1 then 'piece ' else 'pieces ' end || string_agg(id::text, ', ' order by id)
						|| case when count(*) = 1 then ' waits' else ' wait' end || ' for it' from (select p.parent_id id where p.parent_id is not null
							union select piece_id from piece_after where after_id = p.id) x having count(*) > 0), '') end,
				case when p.state = 'stuck' then 'balto piece ' || p.id || ', then balto piece retry ' || p.id else 'balto plan ' || j.name end,
				t.at, case p.state when 'ready' then 'signoff' when 'talking' then 'reply' else 'stuck' end, r.id
			from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id
			join transitions t on t.id = (select max(id) from transitions where piece_id = p.id)
			where p.state in ('ready', 'stuck') or (p.state = 'talking' and p.replied) order by t.at`)
		if err != nil {
			return err
		}
		if needs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Need]); err != nil {
			return err
		}
		// Only the user clears what a check of the code found.
		rows, err = tx.Query(ctx, `select j.name, p.id, 'the check of its code found: ' || coalesce((select string_agg(c.path || ': ' || c.problem, '; ' order by c.id)
				from concerns c where c.piece_id = p.id and c.cleared_at is null), 'nothing it could name'),
				'balto trust ' || j.name || ' if you trust it all the same, or balto run cancel ' || r.id || ' to drop the work', t.at, 'trust', r.id
			from pieces p join runs r on r.id = p.run_id join projects j on j.id = r.project_id
			join transitions t on t.id = (select max(id) from transitions where piece_id = p.id)
			where p.state = 'flagged' order by t.at`)
		if err != nil {
			return err
		}
		flagged, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Need])
		if err != nil {
			return err
		}
		needs = append(needs, flagged...)
		if err := s.waiting(ctx, tx, &needs); err != nil {
			return err
		}
		return nil
	})
	return
}

// waiting adds the work that nobody can start on, and the runs that have used up their agent runs.
func (s *Server) waiting(ctx context.Context, tx pgx.Tx, needs *[]Need) error {
	rows, err := tx.Query(ctx, `select w.name, p.id, min(j.ready_at) from jobs j join pieces p on p.id = j.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		where j.status = 'ready' and r.status in ('active', 'planning') and (j.ready_at < $1 or exists (select from attempts where job_id = j.id and outcome = 'outage'))
		group by w.name, p.id order by 3`, s.now().Add(-10*time.Second))
	if err != nil {
		return err
	}
	type idle struct {
		Project string
		Piece   int64
		Since   time.Time
	}
	waiting, err := pgx.CollectRows(rows, pgx.RowToStructByPos[idle])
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
	rows, err = tx.Query(ctx, `select w.name, l.piece_id, 'finished work cannot land: ' || l.detail, 'commit or put away your changes in ' || w.repo || '; it tries again by itself', l.at, 'landing', r.id
		from landings l join pieces p on p.id = l.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id where l.status = 'blocked' order by l.id`)
	if err != nil {
		return err
	}
	blocked, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Need])
	if err != nil {
		return err
	}
	*needs = append(*needs, blocked...)
	rows, err = tx.Query(ctx, `select w.name, t.piece_id, 'it waits to land until piece ' || s.id || ' has found out again how the project is built and tested',
			'nothing; it goes on by itself', t.created_at, 'wait', r.id
		from test_runs t join pieces p on p.id = t.piece_id join runs r on r.id = p.run_id join projects w on w.id = r.project_id
		join lateral (select q.id from pieces q join runs u on u.id = q.run_id where u.project_id = w.id and q.kind = 'setup'
			and q.state not in ('accepted', 'withdrawn') order by q.id limit 1) s on true
		where t.purpose = 'landing' and t.status in ('queued', 'running') order by t.id`)
	if err != nil {
		return err
	}
	setup, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Need])
	if err != nil {
		return err
	}
	*needs = append(*needs, setup...)
	rows, err = tx.Query(ctx, `select w.name, 0::bigint, 'run ' || r.id || ' has used its ' || r.max_attempts || ' agent runs', 'balto run allow ' || r.id || ' 20', r.created_at, 'limit', r.id
		from runs r join projects w on w.id = r.project_id where r.status = 'active'
		and r.max_attempts <= (select count(*) from attempts a join pieces g on g.id = a.piece_id where g.run_id = r.id and g.kind <> 'plan') order by r.id`)
	if err != nil {
		return err
	}
	over, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Need])
	if err != nil {
		return err
	}
	*needs = append(*needs, over...)
	rows, err = tx.Query(ctx, `select w.name, 0::bigint, 'its budget is used up: ' || to_char(project_spent(w.id), 'FM$999990.00') || ' of ' || to_char(w.budget_usd, 'FM$999990.00') || ' is spent, and the next agent could pass that',
			'balto project budget ' || w.name || ' AMOUNT', min(j.ready_at), 'budget', 0::bigint
		from projects w join runs r on r.project_id = w.id and r.status in ('active', 'planning') join pieces p on p.run_id = r.id join jobs j on j.piece_id = p.id and j.status = 'ready'
		where project_room(w.id) <= 0 group by w.id order by w.id`)
	if err != nil {
		return err
	}
	spent, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Need])
	*needs = append(*needs, spent...)
	return err
}
