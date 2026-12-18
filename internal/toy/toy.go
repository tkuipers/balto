// Package toy is the stage 1 kind of work. A solution is a table of inputs and
// outputs, and a test is one input with the output it should give. Three
// outputs are special: "crash", "slow", and "flaky:x", which gives x only once.
package toy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"balto/internal/kind"
)

type Solution struct {
	Table map[string]string `json:"table"`
}

type Test struct {
	Input    string `json:"input"`
	Expected string `json:"expected"`
}

// Random is an expected output that only half of a test's repeats accept. It
// stands for a badly written test.
const Random = "random"

const (
	Wrong = kind.Wrong
	Crash = kind.Crash
	Slow  = kind.Slow
)

// Empty is the answer that does nothing.
var Empty = Solution{}

func strict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

func ParseSolution(raw []byte) (s Solution, err error) {
	if err = strict(raw, &s); err == nil && s.Table == nil {
		err = fmt.Errorf("a solution needs a table")
	}
	return
}

func ParseTest(raw []byte) (t Test, err error) {
	if err = strict(raw, &t); err == nil && (t.Input == "" || t.Expected == "") {
		err = fmt.Errorf("a test needs an input and an expected output")
	}
	return
}

// Steady reports whether a solution always behaves the same way.
func (s Solution) Steady() bool {
	for _, out := range s.Table {
		if strings.HasPrefix(out, "flaky:") {
			return false
		}
	}
	return true
}

// Run tries one test once. repeat counts from 0. An empty failure is a pass.
func Run(s Solution, t Test, repeat int) (failure, got string) {
	got, ok := s.Table[t.Input]
	if out, flaky := strings.CutPrefix(got, "flaky:"); flaky {
		got = out
		if repeat > 0 {
			got = "crash"
		}
	}
	switch {
	case ok && got == "crash":
		return Crash, got
	case ok && got == "slow":
		return Slow, got
	case t.Expected == Random:
		if repeat%2 == 0 {
			return "", got
		}
		return Wrong, got
	case !ok || got != t.Expected:
		return Wrong, got
	}
	return "", got
}

// Kind is toy work, as the rest of Balto sees it.
type Kind struct{}

func (Kind) Late() bool { return false }

func (Kind) CheckSolution(_ context.Context, _ kind.Ground, raw json.RawMessage) error {
	_, err := ParseSolution(raw)
	return err
}

func (Kind) CheckTest(_ kind.Ground, raw json.RawMessage) error { _, err := ParseTest(raw); return err }

func (Kind) CheckWrong(_ context.Context, _ kind.Ground, raw json.RawMessage) error {
	s, err := ParseSolution(raw)
	if err == nil && !s.Steady() {
		err = fmt.Errorf("a wrong answer must always behave the same way")
	}
	return err
}

func (Kind) Empty(kind.Ground) json.RawMessage { return json.RawMessage(`{"table":{}}`) }

func (Kind) Inspect(context.Context, kind.Ground, json.RawMessage) (string, error) { return "", nil }

func (Kind) Check(context.Context, kind.Ground, json.RawMessage) (string, error) { return "", nil }

func (Kind) Proves(context.Context, kind.Ground, json.RawMessage, json.RawMessage) (string, error) {
	return "", nil
}

func (Kind) Run(_ context.Context, _ kind.Ground, solution json.RawMessage, tests []json.RawMessage, repeats int) ([][]kind.Outcome, error) {
	s, err := ParseSolution(solution)
	if err != nil {
		return nil, err
	}
	out := make([][]kind.Outcome, len(tests))
	for i, raw := range tests {
		t, err := ParseTest(raw)
		if err != nil {
			return nil, err
		}
		for n := range repeats {
			failure, got := Run(s, t, n)
			out[i] = append(out[i], kind.Outcome{Failure: failure, Got: got})
		}
	}
	return out, nil
}

func (Kind) Explain(raw json.RawMessage, o kind.Outcome) string {
	t, _ := ParseTest(raw)
	return fmt.Sprintf("input %q should give %q, got %q", t.Input, t.Expected, o.Got)
}
