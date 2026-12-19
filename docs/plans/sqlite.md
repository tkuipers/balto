# SQLite and a real data layer

Status: proposed 2026-12-18. Not started.

## What you get

Balto keeps its state in one SQLite file in its data folder. There is no Postgres container to fetch, start or keep running. All database access goes through one package, `internal/store`, built on GORM. The server no longer writes SQL.

The tests get a database in memory, so most of them need no Docker and no network round trip.

## Why

- The server has 227 SQL statements written where they are used. Nothing above the state machine can be tested without a real database, and the test suite spends nearly all its time on round trips to Postgres.
- Measured on this machine, the same transaction of 10 statements, 3,000 times: 538 µs a statement with pgx and Postgres in Docker, 146 µs with GORM and SQLite in memory, 96 µs with plain SQL on SQLite.
- Of the 227 statements, 152 are plain reads and writes of one table. About 75 are reports, claims and checks across tables.

## Choices to approve

1. **SQLite replaces Postgres.** One file, `balto.db`, in the data folder. Data in an existing Postgres is not carried over; a project is adopted again.
2. **GORM for the data layer.** The 152 plain reads and writes become a handful of general functions on GORM models. The reports and claims stay SQL, run through GORM, each as a named function in `internal/store`. No SQL anywhere else.
3. **A SQLite driver in pure Go**, so that building Balto needs no C compiler. This and GORM are new dependencies.
4. **One writer at a time.** Every transaction that changes something takes SQLite's write lock when it begins. Row locks, skipping locked rows and advisory locks go, and with them the order in which locks are taken. Reads, such as the screen's, go on beside a writer.
5. **One server, by a lock on the data folder.** The count that catches a replaced server stays, checked in every writing transaction.
6. **The database still enforces the rules.** The checks on states and statuses, and the triggers that keep results, transitions, signed specs and messages from changing, are written again for SQLite. The schema is one SQL file, not GORM's automatic one, so that these rules are in it.
7. **Several servers on one database is no longer planned.** Workers on other machines still connect to the one server. Stage 5 in design.md becomes "several machines of workers", and Kubernetes goes from the plan.
8. **It is done in one go, on a branch**, by an Opus agent from this plan, with the existing tests as the proof: the quick suite, the race run, the thorough run and the random runs must all pass before it is merged. A half-moved server cannot work, since one transaction cannot span two databases.

**Not here:** an in-memory fake of the store. With the database in the process, the tests use the real one.

---

The rest is for whoever builds it. Read design.md sections 5, 6 and 14, and the rules for the code in [stage-1a.md](stage-1a.md).

## The store

- `store.Open(path)` opens the file, or `:memory:` for a test, in WAL mode with foreign keys on. One connection writes; a few read.
- `store.Write(ctx, name, fn)` runs `fn` in a writing transaction, begun with the write lock held, and checks the server's count first. `name` identifies the commit to the crash tests, as now. `store.Read(ctx, fn)` is the same for reading.
- Models are plain structs, one for each table. General functions cover: add a row, read a row by id, update fields of a row by id, update with a condition and report how many rows changed, list rows of one table by a filter, delete.
- Every other query is a function with a name that says what it answers, such as `NextJobs`, `NextTestRun`, `Needs`, `Overview`, `Usage`. Each has a test of its own against a database in memory.
- JSON columns stay JSON, as text. Lists that Postgres gathered with `array_agg` are gathered with `json_group_array`, or in Go.
- `fenced`, `project_room` and `project_spent` become Go functions in the store.

## What changes elsewhere

- `engine.Lock` reads the piece inside the caller's writing transaction. It takes no locks of its own. `engine.Apply` stays the only place where state changes.
- `Claim` and `claimRun` no longer skip locked rows: inside the write lock, what they read cannot be taken by anyone else.
- `internal/pgtest` goes. Its template database, its container and its socket go with it. `pgtest.Thorough` moves to a small package of its own.
- `balto serve` no longer starts a Postgres container, and `compose.yaml` loses its database.
- `go.mod` loses pgx.

## Tests

- Every test of the server and the store runs on a database in memory, one for each test.
- The crash tests, the claim tests and the random runs stay as they are, on the real store.
- Two writers at the same moment: the second waits, and neither loses its change. A reader is not held up by a writer.
- A second server on the same data folder is refused. A server that was replaced cannot commit.
- Each database rule is tried: a wrong state, a changed result, a changed transition, a changed signed spec.
- The time of `go test ./...` is measured before and after, and written into this file.

## Done when

Every test passes on SQLite, pgx is gone from `go.mod`, no package but `internal/store` contains SQL, and `balto` in a new folder starts with nothing but Docker for the sandboxes.
