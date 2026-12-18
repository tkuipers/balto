package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	m "balto/internal/machine"
	"balto/internal/pgtest"
)

// A test run that was cancelled, or taken over because it took too long, must change nothing when it ends.
func TestLateTestRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, _ := pgtest.DB(t)
	clock := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	s := New(db, Config{Now: func() time.Time { return clock }})
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	token, err := s.AddWorker(ctx, "w")
	ok(err)
	w, err := s.Connect(ctx, token, Protocol, []m.Model{{Name: "x", Family: "x", Strength: m.Cheap}})
	ok(err)
	_, err = s.CreateProject(ctx, "p")
	ok(err)
	run, piece, err := s.StartRun(ctx, "p", Spec{Title: "t", Requirements: []Requirement{{Text: "one"}}})
	ok(err)
	args := map[m.Duty][2]string{
		m.Design:     {"submit_plan", `{"interface":"i","approach":"a"}`},
		m.PlanReview: {"submit_plan_review", `{"pass":true}`},
		m.Tests:      {"submit_tests", `{"done":true,"tests":[{"kind":"hidden","requirement":1,"body":{"input":"1","expected":"2"}}]}`},
		m.CheckTests: {"submit_test_check", `{}`},
		m.WrongAnswers: {"submit_wrong_answers",
			`{"answers":[{"requirement":1,"solution":{"table":{"1":"3"}}}]}`},
		m.Build: {"submit_result", `{"solution":{"table":{"1":"2"}}}`},
	}
	for range 4 {
		jobs, err := s.Claim(ctx, w, 5)
		ok(err)
		for _, j := range jobs {
			a, err := s.Tool(ctx, w, j.Token, "c", args[j.Duty][0], json.RawMessage(args[j.Duty][1]))
			ok(err)
			if !a.OK {
				t.Fatal(a.Error)
			}
		}
	}
	state := func() m.State {
		d, err := s.Piece(ctx, piece)
		ok(err)
		return d.State
	}

	slow, err := s.claimRun(ctx)
	ok(err)
	if again, err := s.claimRun(ctx); err != nil || again != nil {
		t.Fatalf("one run was given out twice: %v %v", again, err)
	}
	clock = clock.Add(6 * time.Minute)
	second, err := s.claimRun(ctx)
	ok(err)
	if second == nil || second.ID != slow.ID {
		t.Fatal("a run that took too long was not tried again")
	}
	finish := func(w *work) {
		t.Helper()
		f, err := w.run(ctx, 1, 1)
		ok(err)
		ok(s.finishRun(ctx, w, f))
	}
	finish(slow)
	if st := state(); st != m.Testing {
		t.Fatalf("the late run moved the piece to %s", st)
	}
	ok(s.SetRun(ctx, run, "cancel"))
	finish(second)
	if st := state(); st != m.Withdrawn {
		t.Fatalf("the cancelled run moved the piece to %s", st)
	}
}
