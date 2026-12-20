# Balto

An autonomous agent swarm harness. It takes a goal of any size, splits it into pieces, and accepts a piece only once someone other than its maker has tested and audited it.

Named after the sled dog of the 1925 serum run.

Status: stage 2a, with splitting, on any project. Real agents plan, build, test and audit features in a Git repository in any language, and land them on `main`. An architect may split a piece that is too large for one agent; each smaller piece lands by itself, and the larger one is then finished on top of them. The design is in [docs/design.md](docs/design.md).

## Give it work

Needs Go 1.26, Docker, and Claude Code, logged in to your subscription. Balto keeps its state in one SQLite file, `~/.local/share/balto/balto.db`. There is no database to install; Docker is only for the containers that agents and tests run in.

```
docker compose up --build      # leave this running

# in a second terminal
go build ./cmd/balto && ./balto
```

That starts the server and a worker that uses your Claude login. Projects can be anywhere in your home folder; set `BALTO_PROJECTS` if they are elsewhere. Without Compose, it is the same Balto with the same data:

```
go build ./cmd/balto
./balto serve                                       # leave this running

# in a second terminal
export BALTO_WORKER_TOKEN=$(./balto worker add laptop)
./balto worker --config examples/claude-worker.json # leave this running
```

`./balto` opens the screen. Press `n`, name a project and its folder, and then type what you want, paste a spec, or give a file with `@path`. A planner settles what is unclear with you, and `ctrl+s` signs the spec off. The swarm does the rest, and says so at the top if it needs you. `?` shows the keys. Closing the screen stops nothing.

The planner reads the newest commit on `main`, not uncommitted changes. Finished work lands straight on `main` of that folder. Every screen has a plain command too: `./balto help`.

There is nothing to set up in the project, and Balto adds no file to it. While you talk to the planner about a project for the first time, an agent works out how it is built and tested: a Dockerfile for its tools and dependencies, a quick check, how to run one test and all of them. The server builds that itself and runs every test on the newest commit, and a test that must fail, before anything is built on it. It is kept in Balto's database, and worked out again when the files that the environment is built from change. If the project's own tests fail on `main`, Balto says so and waits for you to mend it.

Before any of that, an agent checks that the project is safe to work on: no instructions to agents hidden in its files, and no build or test step that reaches the network, reads credentials or writes outside the project. Until it has, nothing of the project runs and no other agent reads it. If it finds something, all work on the project stops, and `./balto needs` and the screen show what it found. `./balto trust NAME`, or `t` on the screen, says that you trust it all the same; `./balto run cancel RUN` drops the work instead. What Balto lands stays trusted. A commit from anywhere else is checked the same way before work goes on.

While a feature is built, only its own tests and the quick check run. Every test of the project runs once more before it lands, and landings happen one at a time, in the order they were ready.

`./balto project budget NAME 30` stops a project before it has spent $30 at API prices. `./balto usage` shows what it used, and how much of your plan. Balto stops taking work at 70%; `keep_for_me_percent` in the worker's file changes that.

Claude Code runs with all of its own tools off. Its transcripts are kept for 90 days in `~/.local/share/balto/claude/transcripts`.

## Try it with toys

This costs nothing. The agents are scripts.

```
go build ./cmd/balto
./balto serve                                # leave this running

# in a second terminal
export BALTO_WORKER_TOKEN=$(./balto worker add laptop)
./balto worker --config examples/worker.json # leave this running

# in a third
./balto project create demo
./balto                                      # p, choose demo
```

Here the planner is a script. It understands:

| Say | What happens |
|---|---|
| `small numbers: 1=I 5=V` | A requirement, with its cases. It objects if a case contradicts an earlier one |
| `judged: is easy to read` | A requirement that no test can check |
| `drop 5` | Drops the requirements that mention 5 |
| `title: Roman numerals` | Names it |
| `that's all` | It calls in an auditor to read the spec cold. The word "some" or "etc" is enough to be sent back |

Then sign it off, and watch. Plan something for the same project again to add to it or change it, and `./balto changes demo` to see what the analyst made of it. A finished requirement cannot be changed yet; that is stage 1c.

`examples/scenario.json` makes the first build wrong and the second unreliable, so that you can see both get caught. A rule's `do` is one of `bad`, `unfair`, `flaky`, `mismatch`, `silent`, `hang`, `outage`, `crash` or `split`. With `examples/split.json` as the worker's `scenario`, the architect splits a piece into one piece for each requirement that can be tested, the last one waiting for the first; `./balto tree RUN` shows them, and on the screen enter opens a piece from the one it was split from. To skip the conversation, use `./balto plan demo --from examples/spec.json`.

## Tests

```
go test ./...                                          # for every change: under 20 seconds; the sandbox tests need Docker
BALTO_THOROUGH=1 go test -p 2 ./...                    # before a release: whole runs in real containers, and every slow sweep
go test -race -p 4 ./...                               # the quick ones again, looking for races
BALTO_RANDOM_RUNS=10000 go test -parallel 24 -timeout 90m -run TestRandomRuns ./internal/server
BALTO_RANDOM_SEED=123 go test -run TestRandomRuns ./internal/server   # repeat one failing run
```

## Layout

| Path | What |
|---|---|
| `cmd/balto`, `internal/` | The code. `internal/machine` decides what happens to a piece, `internal/engine` is the only thing that changes it, `internal/store` is the only package that reads or writes the database, `internal/tui` is the screen |
| `compose.yaml`, `docker/` | The server and a worker in containers |
| `examples/` | Files for trying it out |
| `docs/design.md` | The design, to read and approve. Git keeps its history; there are no draft copies |
| `docs/build-reference.md` | Detail for building it: tools, screens, landing rules, deployment, test cases. `design.md` wins if they disagree |
| `docs/plans/` | The build plan for each part, written just before it is built |
| `design-skills/` | Pinned copies of third-party skills, read before any TUI or web work. Not installed as agent skills |

## Design skills

| Skill | Source | Commit | Licence |
|---|---|---|---|
| `tui-design` | https://github.com/diegomarino/tui-design | `bc81639` | MIT |
| `dashboard-design` | https://github.com/d7mtg/dashboard-design | `c8ac077` | MIT |
| `impeccable` | https://github.com/pbakaus/impeccable | `637e3ad` | Apache 2.0 |

## Licence

MIT + NO CLAUDE (MITNC-1.0), in [LICENSE](LICENSE): MIT terms for everyone except Anthropic. The skills under `design-skills/` are other people's work and keep their own licences.
