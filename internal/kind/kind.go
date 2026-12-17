// Package kind says what Balto needs to know about a kind of work. Everything
// else in Balto treats solutions and tests as text it does not understand.
package kind

import (
	"context"
	"encoding/json"
)

// Failures are all that impl may learn about a hidden test.
const (
	Wrong = "wrong answer"
	Crash = "crash"
	Slow  = "too slow"
)

// Outcome is how one test went, once. An empty failure is a pass.
type Outcome struct {
	Failure string
	Got     string
}

type Kind interface {
	// CheckSolution, CheckTest and CheckWrong refuse work that cannot be used at
	// all. The error is shown to the agent that submitted it.
	CheckSolution(solution json.RawMessage) error
	CheckTest(test json.RawMessage) error
	CheckWrong(answer json.RawMessage) error

	// Empty is the solution that does nothing.
	Empty() json.RawMessage

	// Run tries every test on a solution, repeats times each. The result holds
	// the outcomes of each test, in order.
	Run(ctx context.Context, solution json.RawMessage, tests []json.RawMessage, repeats int) ([][]Outcome, error)

	// Explain describes a failed test in full, for those who may see it.
	Explain(test json.RawMessage, o Outcome) string
}
