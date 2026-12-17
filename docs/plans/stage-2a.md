# Stage 2a: enough for Balto to build itself

Status: approved by Tyler on 2026-12-17. Tasks 1 to 7 are built; the first real feature has not landed yet. The TUI came next, ahead of steps 3 and 4 below.

## What you get

A planner you can really talk to, and one feature at a time built by real agents, tested for real, and landed in Git. The target is Balto's own repo. Once this works, its first large job is the next task of stage 1b: splitting work into pieces.

```
balto project create balto --repo ~/tk/balto
balto plan balto                 # a real conversation, about real code
balto watch                      # who is doing what, live
balto usage                      # what it has used of your subscription
```

## How agents run

**Claude Code runs on your machine with all of its own tools switched off.** It can use only the tools Balto gives it, and those work inside a container that has no internet. So your login never goes into a container, and an agent cannot touch your files, your network or your settings.

Checked on 2026-12-17: Claude Code 2.1.351 ran this way on your subscription login, with one Balto tool and none of your own instructions. Balto's own tests passed in a container without internet, with Postgres beside it, in 1 minute 53 seconds.

## Choices to approve

1. **Claude Code only, for now.** Checks are then done by a different Claude model, not a different family, and each result says so. Codex would be the next agent to add.
2. **Balto lands straight on `main` in `~/tk/balto`**, unsigned, as the design says. Your folder updates by itself if it has no uncommitted changes. If it has, landing waits and `balto needs` tells you. This sets one Git option in that repo (`receive.denyCurrentBranch = updateInstead`).
3. **The Balto that does the building is a fixed copy** with its own database. Nothing it lands changes the copy that is running. You move to a newer one yourself, with `balto upgrade`.
4. **It keeps part of your subscription for you.** It takes no new jobs once 70% of the five-hour or weekly limit is used (starting value), and carries on after the reset. A run also stops and asks after 60 agent runs (starting value).
5. **The breaker works differently for code.** Writing a whole wrong version of a feature for every requirement would cost as much as building it several times. Instead, once the work passes its tests, the breaker makes one small change for each requirement that breaks it. The tests must catch every one.
6. **The architect's plan includes empty versions of the new functions.** The code compiles but does nothing. QA can then write tests that compile before the feature exists, and those tests must fail on the empty version.
7. **No new dependencies.** They need the internet. A feature that wants one stops and asks you.
8. **Existing code is trusted.** The analyst reads it, and lists which parts a change touches.

**A known gap:** Go tests run in the same process as the code they test, so code written to cheat could fake a pass. The auditor reads every change, but nothing prevents it outright.

**Not here:** splitting, several pieces at once, Codex, agy and OpenRouter, planted fakes, money limits, house rules, other languages, and a full merge queue. One piece lands at a time.

## How we get there

I stop and show you after each of these:

1. **The planner.** You talk to it about a real change to Balto. Nothing is built yet.
2. **A small practice repo.** One feature goes the whole way and lands.
3. **Balto itself.** One small feature that you pick, landed on `main`. This also shows what a feature costs.
4. **Stage 1b task 4**, built by Balto. I only watch and report.

If step 2 or 3 goes badly, we fix the loop before trying anything bigger.

## Changes to the design documents that this needs

Made on 2026-12-17:

- **design.md, section 16:** puts stage 2a before the rest of 1b, and says that Balto builds the rest
- **design.md, sections 4 and 6:** the breaker for code, and the empty versions in the plan
- **design.md, section 11:** agents run outside the container, with only Balto's tools
- **build-reference.md, R3 and R4:** the tools for files and commands, and how one piece lands

---

The rest is for whoever builds it. The rules for the code in [stage-1a.md](stage-1a.md) still apply.

## New parts

| Path | Holds |
|---|---|
| `internal/kind` | What a kind of work can do: check a solution, check a test, run tests. `toy` becomes the first, `gocode` the second |
| `internal/gocode` | Go projects: snapshots, test runs, automatic checks |
| `internal/repo` | The server's own clone, patches and landing |
| `internal/box` | Containers: workspaces for agents, and test runs with their services |
| `internal/claude` | The Claude Code adapter, and one prompt file for each duty |

**A solution is a patch** against a known commit. Postgres keeps it as text, and Git applies it. **A test is a Go test function** in a file of its own, tied to one requirement.

**File tools**, all confined to the job's container: `list_files`, `read_file`, `search`, `write_file`, `edit_file` and `run`. Duties that only read do not get the last three, apart from `run` for auditors. The worker serves them, next to Balto's own tools, through `balto agent-tools`, a small program that Claude Code starts.

## The loop for code

| State | What is new |
|---|---|
| Designing | The plan comes with a patch of empty functions. It must compile |
| Building | QA's tests must compile against that patch, and fail on it. Impl starts from it, and cannot change the declared functions |
| Testing | `gofmt`, `go vet`, the new tests, then every existing test. Failures that were there before are not blamed on impl |
| Breaking (new) | The breaker submits small patches on top of the solution. Each must compile, and at least one test must catch it. If none does, QA writes better tests and the solution is kept |
| Landing | The patch is applied to the newest `main`, everything is tested again, and it is pushed. A conflict goes back to impl, and uses no attempt |

A patch that touches a protected file (R5), `go.mod` or `go.sum` is refused when it is submitted.

## Tasks

### 1. Kinds of work

Move the toy behind the `kind` interface, with no change in behaviour.

Tests: every existing test still passes, unchanged.

### 2. Containers

Workspaces with no network, a memory, CPU and time limit, a user without rights, and nothing from the host but the job's files. Test runs get a private network with the services they need. Left-over containers are removed when the server or worker starts.

Tests: no internet, no host files, no way to reach another job's container. A run that never ends is stopped. Nothing is left behind after a kill.

### 3. The Claude Code adapter

Start it with its own tools off, stream its output to a file, and turn how it ended into finished, outage or timeout. A usage limit counts as an outage until its reset time.

Tests: a stand-in `claude` program that replays recorded output, including limits, crashes and nonsense. The exact command line is checked, so that a change cannot quietly switch tools back on.

### 4. The planner, for real. **Stop 1**

Prompts for the planner, the cold reader, the analyst and the list checker. The planner can read the code but not change it. `balto usage`, and the limits from choice 4.

### 5. Go projects

The server's clone, the build image, the baseline, patches, test runs and automatic checks.

Tests: a patch that breaks an existing test is caught, and one that was already broken is not blamed. Tests that do not compile go back to QA, never to impl.

### 6. The loop for code

Empty functions, Breaking, and the prompts for every other duty.

Tests: the whole loop on a practice repo with scripted agents that edit real files. Every way of going wrong from stage 1a, again with code.

### 7. Landing

One at a time, tested on the newest `main`, then pushed. The server keeps a record before each push, so a crash in the middle neither loses nor repeats one.

Tests: a crash at every step. A commit of yours that arrives in between. A folder with uncommitted changes is never touched.

### 8. Watching, upgrading, and the practice repo. **Stop 2**

`balto watch`, `balto upgrade`, and the first full run with real agents.

### 9. Balto on Balto. **Stop 3**, then **stop 4**

## Done when

Balto has landed one small feature and then stage 1b task 4 on its own `main`, and every test passes there.
