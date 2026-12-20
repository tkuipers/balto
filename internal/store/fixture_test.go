package store

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// fx builds rows for a test of one named function, in one writing transaction.
type fx struct {
	t   *testing.T
	tx  *Tx
	now time.Time
}

// with runs fn on a new database in memory, in a writing transaction.
func with(t *testing.T, fn func(f *fx)) {
	t.Helper()
	t.Parallel()
	d := memory(t)
	if err := d.Write(ctx, "test", func(tx *Tx) error {
		fn(&fx{t: t, tx: tx, now: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *fx) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fx) add(row any) {
	f.t.Helper()
	f.must(f.tx.g.Create(row).Error)
}

func (f *fx) project(name string, mod ...func(*Project)) int64 {
	f.t.Helper()
	p := Project{Name: name, CreatedAt: f.now, Kind: "toy", Trunk: "main"}
	for _, m := range mod {
		m(&p)
	}
	f.add(&p)
	return p.ID
}

// code makes a project about code, trusted at commit c1.
func code(p *Project) { p.Kind, p.Repo, p.Trusted, p.Seen = "code", "/repo", "c1", "c1" }

func (f *fx) run(project int64, status string) int64 {
	f.t.Helper()
	r := Run{ProjectID: project, Status: status, CreatedAt: f.now}
	f.add(&r)
	return r.ID
}

func (f *fx) piece(run int64, kind, state string, mod ...func(*Piece)) int64 {
	f.t.Helper()
	p := Piece{RunID: run, Kind: kind, State: state, CreatedAt: f.now}
	for _, m := range mod {
		m(&p)
	}
	f.add(&p)
	return p.ID
}

// child makes a piece of a parent, at a place among its pieces.
func (f *fx) child(run, parent int64, at int, state string) int64 {
	return f.piece(run, "piece", state, func(p *Piece) { p.ParentID, p.Position, p.Depth = &parent, &at, 1 })
}

func (f *fx) worker(name string, mod ...func(*Worker)) int64 {
	f.t.Helper()
	w := Worker{Name: name, TokenHash: []byte(rand.Text()), CreatedAt: f.now, Session: "s-" + name, LastSeen: &f.now}
	for _, m := range mod {
		m(&w)
	}
	f.add(&w)
	return w.ID
}

func (f *fx) job(piece int64, duty string, slot int, status string) int64 {
	f.t.Helper()
	j := Job{PieceID: piece, Duty: duty, Slot: slot, Status: status, CreatedAt: f.now, ReadyAt: f.now}
	f.add(&j)
	return j.ID
}

// attempt starts an attempt at a job, by a worker.
func (f *fx) attempt(job, worker int64, mod ...func(*Attempt)) int64 {
	f.t.Helper()
	j, err := Get[Job](f.tx, job)
	f.must(err)
	a := Attempt{JobID: job, PieceID: j.PieceID, Duty: j.Duty, WorkerID: worker, Model: "m", Family: "f", Strength: "cheap",
		TokenHash: []byte(rand.Text()), StartedAt: f.now, Deadline: f.now.Add(time.Hour)}
	for _, m := range mod {
		m(&a)
	}
	f.add(&a)
	return a.ID
}

// ended ends an attempt with an outcome.
func (f *fx) ended(outcome string) func(*Attempt) {
	return func(a *Attempt) { a.EndedAt, a.Outcome = &f.now, &outcome }
}

// spec gives a piece its next spec, with one requirement for each flag, judged if it is set.
func (f *fx) spec(piece int64, title string, judged ...bool) int64 {
	f.t.Helper()
	s := Spec{PieceID: piece, Title: title, CreatedAt: &f.now}
	var reqs []Requirement
	for i, j := range judged {
		reqs = append(reqs, Requirement{Number: i + 1, Text: fmt.Sprintf("r%d", i+1), Judged: j})
	}
	f.must(AddSpec(f.tx, &s, reqs))
	return s.ID
}

func (f *fx) result(piece, attempt int64, solution string) int64 {
	f.t.Helper()
	r := Result{PieceID: piece, AttemptID: attempt, Solution: json.RawMessage(solution), CreatedAt: f.now}
	f.add(&r)
	return r.ID
}

func (f *fx) test(piece, attempt int64, kind string, requirement int, mod ...func(*Test)) int64 {
	f.t.Helper()
	t := Test{PieceID: piece, AttemptID: attempt, Kind: kind, Requirement: requirement, Body: json.RawMessage(`{"input":"x"}`)}
	for _, m := range mod {
		m(&t)
	}
	f.add(&t)
	return t.ID
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

func fair(t *Test)  { t.Fair = yes() }
func valid(t *Test) { t.Valid = yes() }

func (f *fx) testRun(piece int64, purpose string, result int64, status string, mod ...func(*TestRun)) int64 {
	f.t.Helper()
	r := TestRun{PieceID: piece, Purpose: purpose, ResultID: result, Status: status, CreatedAt: f.now}
	for _, m := range mod {
		m(&r)
	}
	f.add(&r)
	return r.ID
}

func (f *fx) passed(run, test int64, ok bool, failure string) {
	f.t.Helper()
	f.must(PutResult(f.tx, TestResult{RunID: run, TestID: test, Passed: ok, Failure: failure}, false))
}

func (f *fx) transition(piece int64, event, from, to, charged, reason string) int64 {
	f.t.Helper()
	t := Transition{PieceID: piece, At: f.now, Event: event, FromState: from, ToState: to, Charged: charged, Reason: reason}
	f.add(&t)
	return t.ID
}

func (f *fx) set(model any, id int64, fields Fields) {
	f.t.Helper()
	f.must(f.tx.g.Model(model).Where("id = ?", id).Updates(map[string]any(fields)).Error)
}

// basics makes a toy project with an active run, a goal that is building, a
// worker, and a build job that the worker is on.
func (f *fx) basics() (project, run, piece, worker, job, attempt int64) {
	project = f.project("p")
	run = f.run(project, "active")
	piece = f.piece(run, "goal", "building")
	worker = f.worker("w")
	job = f.job(piece, "build", 0, "leased")
	attempt = f.attempt(job, worker)
	return
}

func eq[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Errorf("%s:\n got  %s\n want %s", what, g, w)
	}
}
