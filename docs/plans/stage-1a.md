# Stage 1a: one piece, start to finish

Status: waiting for Tyler's approval. No code yet.

## What you get

You give Balto a spec file. Fake agents plan it, build it, test it, audit it and describe it, and it ends as Accepted or Stuck. You can kill the server or a worker at any moment, and it carries on correctly. No model is called, so it costs nothing to run.

```
balto serve
balto worker add laptop          # prints a token
balto worker --config worker.json
balto project create demo
balto run start demo spec.json   # prints the run's id
balto status
balto piece 1                    # state, attempts, and why each change happened
```

## Choices to approve

1. **A toy kind of work instead of canned test results.** A "solution" is a small table of inputs and outputs, and a test is one input with its expected output. So tests really pass or fail, wrong answers are really wrong, and 1c can really compare old and new behaviour.
2. **Running out of attempts goes straight to Stuck.** Arbitration and the steps in section 7 come in 1b. Until then, `balto piece retry` is the only way out of Stuck.
3. **You write the spec yourself.** Turning a goal into requirements, and approving the proposal, come in 1b.
4. **This machine only.** The server listens for workers only on 127.0.0.1 and refuses any other address. Other machines wait until connections between them are encrypted, in stage 5. Several workers on this machine work now.
5. **Operator commands use a private socket file**, readable only by you, so an agent cannot reach them over the network.

**Not in 1a:** splitting, uses links, Parked, Waiting on children, Arbitration, disputes, Challenged, Suspect, sharing agents between projects, money limits, real agents, containers, MCP, Git, TUI.

---

The rest is for whoever builds it. Read design.md sections 4 to 6, and R2 and R3 of build-reference.md, first.

## Rules for the code

- Go 1.26, module `balto`. Dependencies: `github.com/jackc/pgx/v5` v5.13.0 and nothing else. Postgres 18.
- `internal/machine` does no I/O and never reads the clock. Everything else gets time from an injected clock, and passes it to SQL as a parameter; no query uses `now()`.
- A piece's state changes in one function, `engine.Apply`, in one transaction, together with its log entry and the jobs it creates or cancels.
- Locks are always taken in the order project, run, piece, job.
- Write the failing test first. A task is done when `go vet ./...` and `go test -race ./...` pass. Commit after each task.

## Layout

| Path | Holds |
|---|---|
| `cmd/balto` | Commands, using the standard `flag` package |
| `internal/machine` | States, events, duties, attempt limits, transitions, model choice |
| `internal/store` | Migrations (numbered SQL files, embedded) and queries |
| `internal/engine` | `Apply`, the claim, and the final check before accepting |
| `internal/toy` | The toy solution and test types, and the test runner |
| `internal/server` | HTTP, tool calls, the lease sweeper and the test loop |
| `internal/worker` | The worker loop, the adapter interface and the fake agent |

## States and duties

| State | Jobs, or server work | On success | On failure |
|---|---|---|---|
| Designing | `design`, then `plan_review` | Building | Designing, with a new `design` |
| Building | `tests`, `wrong_answers`, `build`, only those needed | Testing, when all are in | - |
| Testing | Server: test the tests, then test the solution | Auditing | Building: `tests` if the tests are bad, else `build` |
| Auditing | `audit`, plus two `judge` jobs for each requirement that code cannot test | Describing, when all pass | Building: `build` |
| Describing | `describe`, then `check_description` | Landing | Describing again. Building, if the writer reports a mismatch |
| Landing | Server: every test 5 times, then the final check | Accepted, and the run is finished | Building: `build` |
| Stuck | None | The state it left, on `retry`, with counts reset | - |
| Withdrawn | None | - | - |

- Any state that is not final goes to Withdrawn when the run is cancelled, and to Stuck when a role runs out of attempts: 5 for impl, 3 for every other role.
- **What counts as an attempt:** work that fails its check, a run that ends without submitting, and a run past its time limit. A rejected tool call does not; the agent can correct it and call again. An outage does not, until the third lost worker on the same piece.
- A failure is charged to the role that caused it. A failed plan review counts against the architect, and bad tests count against QA.
- If the tests are bad, the solution is not tested against them, and is kept for the next round.

## Tables

`projects`, `runs`, `pieces` (state, state it left, current plan and result), `specs`, `requirements` (number, text, and whether it is tested or judged), `plans`, `jobs` (duty, status, worker, token hash, model, family, deadline), `attempts`, `tests` (kind: example, hidden or auditor; requirement; result it was written against, if any), `wrong_answers`, `results`, `test_runs` (with their own lease), `verdicts` (with how independent the check was), `objections`, `descriptions`, `transitions`, `workers`, `worker_models`, `tool_calls`.

The database itself enforces these, so a bug in the code cannot break them:

- one live job per piece and duty (two for `judge`, numbered)
- `results` and `transitions` refuse updates and deletes
- one answer per job and call id in `tool_calls`
- a piece marked Accepted must have a current result

## Tasks

### 1. Project skeleton and database

Module, commands that print usage, migrations, and a test helper that gives each test its own empty database. `balto serve` uses `BALTO_DATABASE_URL`, or starts `postgres:18` in Docker with a named volume and a generated password, reachable only from this machine.

Tests: migrations run on an empty database, and running them again changes nothing. Each rule in the list above refuses a bad row.

### 2. The state machine

`Next(snapshot, event) (Decision, error)`. The snapshot holds the piece's state, what is already submitted, and its attempt counts. The decision holds the next state, jobs to create, jobs to cancel, the attempt to charge and the reason. An event that does not fit the state is an error, never ignored.

Tests: one for every row of the table above, and every event against every state, so that each pair is either listed or refused. Random valid events always reach Accepted, Stuck or Withdrawn within a fixed number of steps.

### 3. Choosing a model

A function that takes the duty, who has worked on the piece, and the models the worker offers, and returns the best model and its independence level (1 to 4, the order in section 4). Cheap duties prefer cheap models, and impl moves to a strong one after two failed attempts. It always returns a model if the worker has any.

It chooses among the models of the worker that asks. If another connected worker could do a check more independently and has a free slot, the job is left for that worker for up to 30 seconds (starting value).

Tests: each of the four levels, one model doing everything, and a better worker that never claims.

### 4. Applying changes

`engine.Apply` locks, loads the snapshot, calls `Next`, and writes everything in one transaction.

**Accepting has its own check.** Before a piece becomes Accepted, a separate query reads the stored rows again, without trusting the state: the result is the current one, every requirement has a passing test or two passing judges, every test passed on this result, the audit and description checks passed on this result, no objection is open, and the run is not cancelled. If any of these is false, it refuses and logs an error.

Tests: remove each piece of evidence in turn, and accepting is refused every time. Two changes to one piece at once happen one after the other.

### 5. Queue, workers and leases

- Worker calls, as HTTP and JSON: `connect` (with its models), `claim`, `heartbeat`, `tool`, `ended`.
- Worker and job tokens are 32 random bytes. Only their SHA-256 hash is stored.
- Claiming uses `FOR UPDATE SKIP LOCKED`. Order: audits and checks first, then everything else, oldest first within each.
- A sweeper releases jobs as R2 describes. A worker's silence is counted from its last heartbeat or the server's start, whichever is later.
- One active server: a Postgres advisory lock, held on its own connection. If that connection drops, the server exits at once.

Tests: 20 workers claiming 200 jobs never share one. A missed heartbeat, a job missing from the list, a server restart and a late call with an old token each behave as R2 says. A second server refuses to start.

### 6. Tool calls

From R3: `get_piece`, `submit_plan`, `submit_plan_review`, `submit_tests`, `submit_wrong_answers`, `run_examples`, `submit_result`, `get_solution`, `submit_verdict`, `submit_description` and `report_mismatch`. The others are refused as not available yet.

Every call is checked in this order: token, repeated call id, role, schema, word limit, state. A repeated call id returns the stored answer, which is saved in the same transaction as the change it made.

Tests: every tool against every duty. Impl never receives a hidden test, QA never receives the plan's approach, and the writer never receives earlier attempts; these search the raw response text. A summary of 30 words passes and 31 is refused, with the count and limit in the answer.

### 7. Test runs

The toy runner. A solution's output can also be "crash" or "slow", so every kind of failure can be produced.

- **Testing the tests:** the empty answer and every wrong answer must fail, each test must give the same result twice, and every tested requirement must have a test and a wrong answer.
- Impl sees full output for examples. For hidden tests, it sees only the requirement and the kind of failure.
- Test runs are claimed and leased like jobs, so a restarted server picks them up.

Tests: weak tests, an inconsistent test, and each kind of failure. What impl is shown never contains a hidden input or expected output.

### 8. Audit and description

- The `audit` job gets only the spec and interface until its blind tests are submitted. They are then locked, and `get_solution` starts working.
- The server runs auditor tests as they arrive, and refuses a verdict until they finish. Passing a result needs every requirement named with its evidence, and every open objection closed.
- Auditor tests join the hidden tests.
- The writer's text is checked by a separate `check_description` job. The server adds the interface, how each requirement was checked, how independent the checks were, and what was not tested.

Tests: asking for the solution early, changing blind tests after the lock, a verdict that skips a requirement, an objection that stays open across two audits, one judge passing and the other failing.

### 9. Worker and fake agents

An adapter takes a job and a function for making tool calls, and returns when its agent ends. The fake one solves toy specs properly by default. A scenario file can make any attempt go wrong: bad work, no submission, a hang, an outage, or a crash of the whole worker.

Tests: a full run to Accepted through the real HTTP server, and one for each way of going wrong.

### 10. Commands

`project create`; `run start`, `pause`, `resume`, `stop` and `cancel`; `worker add` and `revoke`; `status`; `piece`; and `piece retry` with optional guidance. `status` and `piece` also print JSON with `--json`.

Tests: pause starts nothing new but lets current jobs finish. Stop ends them without using attempts. Cancel withdraws the piece, and its agents' later calls are refused.

### 11. Trying to break it

- **Crash at every commit.** A test hook stops the server just before and just after each commit in a full run. After a restart, the piece must still reach Accepted, with nothing done twice.
- **Real kills.** `balto serve` and a worker are killed with SIGKILL at random moments, 50 times.
- **Random runs.** 10,000 seeded runs mix good work, bad work, lost workers, repeated and late calls, pauses and restarts, using a fake clock. After every step, the check from task 4 must hold for every accepted piece, and no unfinished piece may be left without a job, a test run or a stated reason for waiting. A failure prints its seed. Ordinary test runs do 200 of these; all 10,000 run before 1a is called done.

## Done when

1. Every test above passes, with the race detector on.
2. The commands at the top work as shown, on this machine.
3. The README says how to run them.

Then Tyler tries it, and 1b gets its own plan.
