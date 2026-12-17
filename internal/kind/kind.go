// Package kind says what Balto needs to know about a kind of work. Everything
// else in Balto treats solutions and tests as text it does not understand.
package kind

import (
	"context"
	"encoding/json"
)

// Failures are all that impl may learn about a hidden test.
const (
	Wrong   = "wrong answer"
	Crash   = "crash"
	Slow    = "too slow"
	NoBuild = "does not compile" // together with the test
)

// Outcome is how one test went, once. An empty failure is a pass.
type Outcome struct {
	Failure string
	Got     string
}

// Ground is what a piece of work stands on.
type Ground struct {
	Project int64
	Base    string // for code: the commit it starts from
	Empty   string // for code: the patch with the plan's empty functions
}

type Kind interface {
	// Late reports whether the breaker breaks the finished solution, instead of
	// writing wrong answers before there is one.
	Late() bool

	// CheckSolution, CheckTest and CheckWrong refuse work that cannot be used at
	// all. They must be quick. The error is shown to the agent that submitted it.
	CheckSolution(ctx context.Context, g Ground, solution json.RawMessage) error
	CheckTest(test json.RawMessage) error
	CheckWrong(ctx context.Context, g Ground, answer json.RawMessage) error

	// Empty is the solution that does nothing.
	Empty(g Ground) json.RawMessage

	// Run tries every test on a solution, repeats times each. The result holds
	// the outcomes of each test, in order.
	Run(ctx context.Context, g Ground, solution json.RawMessage, tests []json.RawMessage, repeats int) ([][]Outcome, error)

	// Inspect makes the automatic checks, such as whether what worked before still
	// does. It returns what is wrong, for impl to read.
	Inspect(ctx context.Context, g Ground, solution json.RawMessage) (problem string, err error)

	// Proves checks a late breaker's claim that its change breaks something. It
	// returns why the claim is false, or "".
	Proves(ctx context.Context, g Ground, solution, broken json.RawMessage) (problem string, err error)

	// Explain describes a failed test in full, for those who may see it.
	Explain(test json.RawMessage, o Outcome) string
}

// How a push ended.
const (
	Pushed  = "pushed"
	Moved   = "moved"   // somebody else was first; try again on the newest commit
	Blocked = "blocked" // the user has to do something
)

// Lander is a kind of work that is landed on a trunk once it is accepted.
type Lander interface {
	// Rebase moves a solution to the newest commit. conflict says what no longer
	// fits; if that is the plan itself, the new ground has no commit.
	Rebase(ctx context.Context, g Ground, solution json.RawMessage) (on Ground, moved json.RawMessage, conflict string, err error)
	// Commit makes the commit that will land: the solution, and the tests that go with it.
	Commit(ctx context.Context, g Ground, solution json.RawMessage, tests []json.RawMessage, message string) (commit string, err error)
	Push(ctx context.Context, project int64, commit string) (how, detail string, err error)
	// Landed reports whether a commit is on the trunk.
	Landed(ctx context.Context, project int64, commit string) (bool, error)
}
