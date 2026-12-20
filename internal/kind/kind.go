// Package kind says what Balto needs to know about a kind of work. Everything
// else in Balto treats solutions and tests as text it does not understand.
package kind

import (
	"context"
	"encoding/json"
)

// Failures are all that impl may learn about a hidden test.
const (
	Wrong  = "wrong answer"
	Crash  = "crash"
	Slow   = "too slow"
	Rigged = "the tests cannot fail here" // a test that must fail passed beside it, so nothing it says can be trusted
)

// Outcome is how one test went, once. An empty failure is a pass.
type Outcome struct {
	Failure string
	Got     string
}

// Ground is what a piece of work stands on.
type Ground struct {
	Project int64
	Base    string          // for code: the commit it starts from
	Empty   string          // for code: the patch with the plan's empty functions
	Recipe  json.RawMessage // for code: how the project is built and tested
}

type Kind interface {
	// Late reports whether the breaker breaks the finished solution, instead of
	// writing wrong answers before there is one.
	Late() bool

	// CheckSolution, CheckTest and CheckWrong refuse work that cannot be used at
	// all. They must be quick. The error is shown to the agent that submitted it.
	CheckSolution(ctx context.Context, g Ground, solution json.RawMessage) error
	CheckTest(g Ground, test json.RawMessage) error
	CheckWrong(ctx context.Context, g Ground, answer json.RawMessage) error

	// Empty is the solution that does nothing.
	Empty(g Ground) json.RawMessage

	// Run tries every test on a solution, repeats times each. The result holds
	// the outcomes of each test, in order.
	Run(ctx context.Context, g Ground, solution json.RawMessage, tests []json.RawMessage, repeats int) ([][]Outcome, error)

	// Check makes the quick checks, such as formatting and compiling. It returns
	// what is wrong, for impl to read.
	Check(ctx context.Context, g Ground, solution json.RawMessage) (problem string, err error)

	// Inspect makes the automatic checks, such as whether what worked before still
	// does. It returns what is wrong, for impl to read, or a *ProjectFault if the
	// project fails them without the work too.
	Inspect(ctx context.Context, g Ground, solution json.RawMessage) (problem string, err error)

	// Proves checks a late breaker's claim that its change breaks something. It
	// returns why the claim is false, or "".
	Proves(ctx context.Context, g Ground, solution, broken json.RawMessage) (problem string, err error)

	// Explain describes a failed test in full, for those who may see it.
	Explain(test json.RawMessage, o Outcome) string
}

// Fresh is a kind of work whose tests must each go into a file that the project
// does not have yet. A kind that does not implement it has no such rule.
type Fresh interface {
	// Existing returns the path that a test would replace: the test's file, if the
	// tree of commit g.Base has any entry (file, folder, link or submodule) at
	// exactly that path, compared exactly and case-sensitively; otherwise "". The
	// test has already passed CheckTest. err is set, and the path is "", when the
	// repository cannot be read at g.Base, such as when that commit is missing.
	Existing(ctx context.Context, g Ground, test json.RawMessage) (path string, err error)
}

// ProjectFault means that the project itself fails its checks, with or without the work.
type ProjectFault struct{ Detail string }

func (e *ProjectFault) Error() string { return "the project fails its own checks: " + e.Detail }

// RecipeFault means that a recipe that was proved no longer works, such as when its
// image no longer builds.
type RecipeFault struct{ Detail string }

func (e *RecipeFault) Error() string { return "the recipe no longer works: " + e.Detail }

// Prover is a kind of work that must find out how a project is built and tested
// before anything is built in it.
type Prover interface {
	// CheckRecipe refuses a recipe that cannot be used at all. It must be quick.
	CheckRecipe(recipe json.RawMessage) error
	// Prove builds a recipe's environment and tries it on a commit. problem says why
	// the recipe cannot be trusted. If only the project's own tests fail, problem is
	// empty and failing says how.
	Prove(ctx context.Context, project int64, commit string, recipe json.RawMessage) (problem, failing string, err error)
	// Inputs returns a fingerprint of the files that a recipe's environment is built
	// from, as they are in a commit.
	Inputs(ctx context.Context, project int64, commit string, recipe json.RawMessage) (string, error)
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
