# Balto

An autonomous agent swarm harness. It takes a goal of any size, splits it into pieces, and accepts a piece only once someone other than its maker has tested and audited it.

Named after the sled dog of the 1925 serum run.

Status: design only. No code yet. The design is in [docs/design.md](docs/design.md).

## Layout

| Path | What |
|---|---|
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
