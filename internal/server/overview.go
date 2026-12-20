package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"balto/internal/engine"
	m "balto/internal/machine"
	"balto/internal/store"
)

// Desks are the places where work waits for an agent, in the order work passes them.
var Desks = []struct {
	Name   string
	Duties []m.Duty
}{
	{"planner", []m.Duty{m.Plan}},
	{"spec auditor", []m.Duty{m.CheckSpec, m.CheckChanges}},
	{"analyst", []m.Duty{m.Analyse}},
	{"architect", []m.Duty{m.Setup, m.Design}}, // setup: how the project is built and tested
	{"plan reviewer", []m.Duty{m.PlanReview}},
	{"builder", []m.Duty{m.Build}},
	{"test writer", []m.Duty{m.Tests}},
	{"test checker", []m.Duty{m.CheckTests}},
	{"breaker", []m.Duty{m.WrongAnswers}},
	{"auditor", []m.Duty{m.Audit, m.Vet}}, // vet: is the project's code safe to work on?
	{"judge", []m.Duty{m.Judge, m.Ruling}},
	{"writer", []m.Duty{m.Describe, m.CheckDescription}},
}

func deskOf(d m.Duty) string {
	for _, k := range Desks {
		if slices.Contains(k.Duties, d) {
			return k.Name
		}
	}
	return string(d)
}

type (
	Working     = store.Working
	Queued      = store.Queued
	Testing     = store.Testing
	WorkerNow   = store.WorkerNow
	RunLine     = store.RunLine
	ProjectLine = store.ProjectLine
	Finished    = store.Finished
	Step        = store.StepLine
	AgentLog    = store.AgentLog
	ProofTest   struct {
		Name   string `json:"name"`
		Source string `json:"source,omitempty"`
		Kind   string `json:"kind"`
		Passed *bool  `json:"passed,omitempty"` // nothing until it has been run on the current solution
	}
	DeskLine struct {
		Name    string    `json:"name"`
		Working []Working `json:"working"`
		Waiting int       `json:"waiting"`
		Done    int       `json:"done_today"`
	}
	// Overview is the whole swarm at a glance.
	Overview struct {
		Now       time.Time     `json:"now"`
		Desks     []DeskLine    `json:"desks"`
		Queue     []Queued      `json:"queue"` // in the order they will be offered
		Testing   []Testing     `json:"testing"`
		Needs     []Need        `json:"needs"`
		Workers   []WorkerNow   `json:"workers"`
		Projects  []ProjectLine `json:"projects"`
		Landed    int           `json:"landed_today"`
		SentBack  int           `json:"sent_back_today"`
		Stuck     int           `json:"stuck"`
		UserActed *time.Time    `json:"user_last_acted,omitempty"`
	}
)

func (s *Server) midnight() time.Time {
	y, mo, d := s.now().Local().Date()
	return time.Date(y, mo, d, 0, 0, 0, 0, time.Local)
}

func (s *Server) queue(ctx context.Context, tx *store.Tx) ([]Queued, error) {
	q, err := store.Queue(tx, s.now(), s.now().Add(-s.cfg.Silence))
	for i := range q {
		q[i].Desk = deskOf(q[i].Duty)
	}
	return q, err
}

func (s *Server) Overview(ctx context.Context) (o Overview, err error) {
	if o.Needs, err = s.Needs(ctx); err != nil {
		return
	}
	needs := o.Needs
	err = s.db.Read(ctx, func(tx *store.Tx) error {
		o = Overview{Now: s.now(), Needs: needs, Desks: make([]DeskLine, len(Desks))}
		for i, d := range Desks {
			o.Desks[i] = DeskLine{Name: d.Name, Working: []Working{}}
		}
		desk := func(d m.Duty) *DeskLine {
			name := deskOf(d)
			return &o.Desks[slices.IndexFunc(o.Desks, func(l DeskLine) bool { return l.Name == name })]
		}
		busy, err := store.AllWorking(tx)
		if err != nil {
			return err
		}
		for _, w := range busy {
			d := desk(w.Duty)
			d.Working = append(d.Working, w)
		}
		if o.Queue, err = s.queue(ctx, tx); err != nil {
			return err
		}
		for _, q := range o.Queue {
			if !strings.HasPrefix(q.Why, "after ") {
				desk(q.Duty).Waiting++
			}
		}
		done, err := store.DoneSince(tx, s.midnight())
		if err != nil {
			return err
		}
		for duty, n := range done {
			desk(duty).Done += n
		}
		if o.Testing, err = store.OpenTestRuns(tx); err != nil {
			return err
		}
		if o.Workers, err = store.WorkersNow(tx, s.now().Add(-s.cfg.Silence)); err != nil {
			return err
		}
		if o.Projects, err = store.ProjectLines(tx); err != nil {
			return err
		}
		today, err := store.Since(tx, s.midnight())
		o.Landed, o.SentBack, o.Stuck, o.UserActed = today.Landed, today.SentBack, today.Stuck, today.UserActed
		return err
	})
	return
}

type (
	DeskDetail struct {
		Name    string     `json:"name"`
		Working []Working  `json:"working"`
		Waiting []Queued   `json:"waiting"`
		Done    []Finished `json:"done"`   // the latest first
		Pieces  int        `json:"pieces"` // pieces this desk has worked on
		OneGo   int        `json:"one_go"` // those it worked on only once
		Usual   float64    `json:"usual_seconds"`
		Models  []string   `json:"models"`
	}
)

func (s *Server) Desk(ctx context.Context, name string) (d DeskDetail, err error) {
	var duties []string
	for _, k := range Desks {
		if k.Name == name {
			for _, x := range k.Duties {
				duties = append(duties, string(x))
			}
		}
	}
	if duties == nil {
		return d, refuse("not_found", "there is no desk called %q", name)
	}
	err = s.db.Read(ctx, func(tx *store.Tx) (err error) {
		d = DeskDetail{Name: name, Waiting: []Queued{}}
		if d.Working, err = store.WorkingAt(tx, duties); err != nil {
			return err
		}
		all, err := s.queue(ctx, tx)
		if err != nil {
			return err
		}
		for _, q := range all {
			if q.Desk == name {
				d.Waiting = append(d.Waiting, q)
			}
		}
		if d.Done, err = store.FinishedAt(tx, duties); err != nil {
			return err
		}
		stats, err := store.StatsAt(tx, duties)
		d.Pieces, d.OneGo, d.Usual, d.Models = stats.Pieces, stats.OneGo, stats.Usual, stats.Models
		return err
	})
	return
}

// maxSteps is how many of an agent's steps are shown (starting value).
const maxSteps = 400

func (s *Server) AgentLog(ctx context.Context, attempt int64) (l AgentLog, err error) {
	err = s.db.Read(ctx, func(tx *store.Tx) error {
		got, err := store.LogOf(tx, attempt)
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_found", "there is no agent run %d", attempt)
		} else if err != nil {
			return err
		}
		l = *got
		l.Desk = deskOf(l.Duty)
		if l.Try > 1 {
			if l.Why, err = store.LastReason(tx, l.Piece, string(l.Duty.Role()), l.Started); err != nil {
				return err
			}
		}
		l.Steps, err = store.LastSteps(tx, attempt, maxSteps)
		return err
	})
	return
}

type (
	// Proof is how far one requirement has been shown to hold.
	Proof struct {
		Number  int         `json:"number"`
		Text    string      `json:"text"`
		Judged  bool        `json:"judged"` // judged by reading, not tested
		Tests   []ProofTest `json:"tests"`
		Built   bool        `json:"built"`   // the current solution passes all of its tests
		Broken  bool        `json:"broken"`  // its tests noticed every planted bug
		Audited bool        `json:"audited"` // an auditor, or two judges, agree that it holds
	}
)

func proofs(ctx context.Context, tx *store.Tx, p *engine.Piece, spec Spec) ([]Proof, error) {
	have := p.Snap.Have
	out := make([]Proof, len(spec.Requirements))
	at := map[int]*Proof{}
	for i, r := range spec.Requirements {
		out[i] = Proof{Number: r.Number, Text: r.Text, Judged: r.Judged, Tests: []ProofTest{}, Audited: have.AuditOK && !r.Judged}
		if r.Judged {
			out[i].Audited = slices.Contains(have.JudgesOK, m.JudgeSlots(r.Number)[0]) && slices.Contains(have.JudgesOK, m.JudgeSlots(r.Number)[1])
		}
		at[r.Number] = &out[i]
	}
	rows, err := store.ProofTests(tx, p.ID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if r := at[row.Requirement]; r != nil {
			t := ProofTest{Kind: row.Kind, Passed: row.Passed}
			t.Name, t.Source = readable(row.Body)
			r.Tests = append(r.Tests, t)
		}
	}
	past := slices.Contains([]m.State{m.Auditing, m.Describing, m.Landing, m.Accepted}, p.Snap.State)
	for i := range out {
		r := &out[i]
		r.Built = past
		if len(r.Tests) > 0 {
			r.Built = !slices.ContainsFunc(r.Tests, func(t ProofTest) bool {
				return t.Passed == nil && t.Kind != "blind" && t.Kind != "targeted" || t.Passed != nil && !*t.Passed
			})
		}
		if !r.Judged && have.Wrong && past {
			r.Broken = true
		}
	}
	return out, nil
}

// readable gives a test a short name and its source, whatever kind of work it is about.
func readable(body []byte) (name, source string) {
	var t struct{ Test, Source string }
	if json.Unmarshal(body, &t) == nil && t.Test != "" {
		return t.Test, t.Source
	}
	name = string(body)
	if r := []rune(name); len(r) > 80 {
		name = string(r[:80]) + "..."
	}
	return name, string(body)
}

// Solution is the latest solution of a piece, finished or not, for the user to read.
func (s *Server) Solution(ctx context.Context, piece int64) (text string, err error) {
	err = s.db.Read(ctx, func(tx *store.Tx) error {
		last, err := store.First[store.Result](tx, store.Where{"piece_id": piece}, "id desc")
		if errors.Is(err, store.ErrNotFound) {
			return refuse("not_found", "piece %d has no solution yet", piece)
		} else if err != nil {
			return err
		}
		raw := []byte(last.Solution)
		var code struct{ Patch string }
		if text = string(raw); json.Unmarshal(raw, &code) == nil && code.Patch != "" {
			text = code.Patch
		}
		return nil
	})
	return
}
