# Balto

An autonomous agent swarm harness. It takes a goal of any size, splits it into pieces, and accepts a piece only once someone other than its maker has tested and audited it.

Named after the sled dog of the 1925 serum run.

Status: stage 1a of the build. One piece goes from a spec to Accepted with fake agents, which call no model and cost nothing. The design is in [docs/design.md](docs/design.md).

## Try it

Needs Go 1.26 and Docker. Balto keeps its own Postgres in a container called `balto-postgres`, or uses the one in `BALTO_DATABASE_URL`.

```
go build ./cmd/balto
./balto serve                                # leave this running

# in a second terminal
export BALTO_WORKER_TOKEN=$(./balto worker add laptop)
./balto worker --config examples/worker.json # leave this running

# in a third
./balto project create demo
./balto run start demo examples/spec.json
./balto status
./balto piece 1
```

The fake agents solve a spec whose requirements list their cases as `input=output`. `examples/scenario.json` makes the first build wrong and the second unreliable, so that you can see both get caught. A rule's `do` is one of `bad`, `flaky`, `mismatch`, `silent`, `hang`, `outage` or `crash`.

## Tests

```
go test -race ./...                                    # needs Docker
BALTO_RANDOM_RUNS=10000 go test -parallel 24 -timeout 90m -run TestRandomRuns ./internal/server
BALTO_RANDOM_SEED=123 go test -run TestRandomRuns ./internal/server   # repeat one failing run
```

## Layout

| Path | What |
|---|---|
| `cmd/balto`, `internal/` | The code. `internal/machine` decides what happens to a piece, `internal/engine` is the only thing that stores it |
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
