# Any project, with nothing to set up

Status: planned 2026-12-18.

## What you get

You go to a folder and run `balto`. It works on whatever is there, in any language, the way Claude Code or agy does. There is no file to write or keep, and Balto adds nothing to the repository.

Balto still needs Docker, and a Claude Code that is logged in.

## Choices

1. **Balto knows no language.** It runs commands in a container and reads whether they passed. The package for Go goes.
2. **An agent works out how the project is built and tested**, as it would for any task: which tools it needs, a quick check, how to run one test, how to run them all. This is a new job, *setup*, done once for a project, while you talk to the planner.
3. **Balto proves it before trusting it.** It builds the environment and runs every test on the newest commit. They must pass. It also runs one test that the agent wrote to fail, which must fail. A way of testing that cannot fail proves nothing.
4. **Balto keeps what was found**, in its own database. It is worked out again when the files it was built from change, or when it stops working.
5. **A project's newest commit must pass its own tests.** If it does not, Balto says so and asks you, instead of blaming the work.
6. **While a feature is built, only its own tests are run**, and the quick check. All tests run once, when it lands. Landings happen one at a time, in the order they were ready. If that fails, the work goes back to the builder with what failed.
7. **Slow steps run side by side**: planted bugs, sets of tests, and the test runs of different pieces.

**Not here:** adding dependencies during a feature, projects that need secrets or outside services to test, and the one command that starts everything (next).

---

The rest is for whoever builds it. Read design.md sections 5, 6 and 8, and the rules for the code in [stage-1a.md](stage-1a.md).

## The recipe

What setup hands in, and Balto stores for the project:

| Field | Meaning |
|---|---|
| `dockerfile` | Builds the environment: tools and dependencies. This is the only step with the internet |
| `inputs` | The files that the Dockerfile copies in, such as lock files. They are the whole build context, and the image is built again when any of them changes |
| `services` | Containers to run beside it, such as a database, as `box.Service` has them now |
| `env` | Variables for every command |
| `caches` | Folders of the image that commands may write to, such as a compiler's cache. They are kept from one container to the next, for as long as the image stays the same, so that nothing is built twice |
| `check` | A quick command: formatting, compiling, linting. May be empty |
| `test_one` | Runs one test. `{file}`, `{dir}` and `{name}` are filled in, each quoted for the shell |
| `test_all` | Runs every test |
| `tests` | Patterns for the files that are tests, so that a tester writes nothing else |
| `minutes` | How long `test_all` may take |
| `canary` | A test file with one test that passes and one that fails, to prove `test_one` |

The project's files are mounted at `/work`, as now, and are not part of the image. A command passes if it exits with 0. A failure is shown with the end of its output. Past its time it counts as too slow.

## Setup

A piece of a new kind, `setup`, with one job, `setup`, and a server step that proves it:

| State | What happens |
|---|---|
| `preparing` | The agent reads the project, tries things with a tool that builds an image and runs a command in it, and hands in a recipe |
| `proving` | The server builds the image itself and runs `check`, `test_all`, and the two canary tests. Passed: Accepted. Otherwise back to `preparing`, with what failed, and one attempt used |

It is created with the first conversation of a project that has no recipe, in that conversation's run, so that it is ready when you sign off. Every piece of work in the project waits for it, through the same waiting that the pieces of a split use. Its jobs are offered while the run is still being planned. If it gets stuck, you are asked, like for any piece.

A recipe has a version. When a landing finds that `inputs` changed, or `test_all` fails on the newest commit without the work, a new setup piece is made and the landing waits for it.

## One kind of code

`internal/gocode` becomes `internal/code`, and knows only the recipe. `projects.kind` is `code` for every repository; a migration renames `go`. A test is still a file and a name, and a solution is still a patch.

- **Run** fills in `test_one` for each test and each repeat. Sets of tests by different authors each get a folder of their own, as now, and run side by side. Within a set, four tests run at a time (starting value). If one of them takes too long, the set is run again, one test after the other.
- **Check** is the recipe's `check`. It replaces gofmt, build and vet everywhere, also in the agents' bench.
- **Inspect** is `check` and `test_all`. If it fails, `test_all` is run on the commit without the work, once for each commit. If that fails too, the fault is the project's.
- Nothing reads the output of a test tool. `.balto.json` is gone, also from Balto's own repository.
- The tools and prompts of the agents name no language. A tester may write only files that match `tests`.

## The loop

- A `testing` run does the check and the piece's own tests, not all tests.
- A `landing` run repeats the piece's tests, then does Inspect, always, not only after the trunk moved.
- A `breaking` run tries the planted bugs side by side, four at a time (starting value).
- The server does up to three test runs at once (starting value), but only one landing for a project, the oldest first.

## Tests

- A recipe whose `test_all` fails, whose canary does not fail, or whose image does not build is refused, with the reason.
- Work waits for setup, and starts when it is accepted.
- A practice repository in Go and one in another language that the test image has (shell, with `sh` as the test tool, is enough) go the whole way with scripted agents.
- A feature that breaks an existing test passes `testing` and is sent back at landing, with the output.
- A project whose newest commit fails its own tests is reported as that, and nobody is charged an attempt.
- Two landings never run at once for a project, and land in order.
- Changed `inputs` lead to a new setup.
- Existing databases migrate.

## Done when

Every test passes with the race detector on, nothing in `internal` or the prompts names a language outside tests and examples, and the README is up to date.
