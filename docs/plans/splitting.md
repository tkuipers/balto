# Splitting work into pieces

Status: planned 2026-12-17. This is task 4 of [stage-1b.md](stage-1b.md), brought up to date now that real code is built and landed, with the smallest useful part of tasks 5 and 6: the order between the pieces of one split.

## What you get

The architect can split a piece that is too large for one agent. Each smaller piece goes through the whole loop by itself and lands by itself. Then the larger piece is finished on top of them, and goes through the whole loop against its own tests. Independent pieces are built at the same time, so the queue and the desks fill up.

```
balto tree 1        # every piece of run 1, and its state
```

The screen of a split piece lists its pieces; enter opens one.

## Choices

1. **Not splitting is the default.** A split must say why: the piece is too large for one agent to hold, or it has already failed as one.
2. **The larger piece is planned again once its pieces have landed.** This changes the design, where the builder combines them from the plan made at the split. By then the real code is there, so a short new plan beats an old guess, and the proven loop is used as it is. It costs two more agent runs for each split.
3. **Pieces of a split can wait for each other**, if the architect says so, and only for earlier ones in the list. So there can be no loops.
4. **A piece that gets stuck stops only what waits for it.** Its parent waits, and you are asked. Choosing another split by itself is task 7.
5. **The limit of 60 agent runs stays, for the whole run.** A split job reaches it sooner, and then asks you.

**Not here:** using accepted work from elsewhere (`need_piece`), parking, disputes, cleanups, sharing between projects, and a second review for very deep splits.

---

The rest is for whoever builds it. Read design.md sections 5 and 6 first. The rules for the code in [stage-1a.md](stage-1a.md) apply: `machine.Next` stays pure, `engine.Apply` stays the only place where state changes, locks are taken in the order project, run, piece, job, and no new dependencies.

## The split

A new tool for the architect, `submit_split`, instead of `submit_plan`:

- `reason`
- `pieces`: for each one a title, requirements (text, and whether it is judged), out of scope, and `after`, the numbers of earlier pieces it needs
- `cover`: for each requirement of the parent, which pieces meet it, whether finishing the parent does, or both
- `finish`: what is left to do once they have landed

The server refuses a split, and says why, if:

- there is no reason, or there are fewer than two pieces
- a requirement of the parent is not covered, or a piece covers nothing
- one piece by itself covers everything, which would be the parent again
- `after` names the piece itself, a later one, or one that does not exist
- a piece's spec does not pass `checkSpec`, or is over the usual limit of 400 words
- the parent has been split before and is now being finished

A split is stored like a plan and reviewed by the same duty, `plan_review`. The pieces are created only when it is approved, in the same transaction.

## States

| State | What happens |
|---|---|
| Designing, of a piece that waits for another | No job is offered until every piece named in `after` is accepted. It then starts from the newest trunk |
| Waiting (`waiting`, new), of a split parent | No jobs. When every piece is accepted, in the transaction that accepts the last one, it goes back to Designing, on the newest trunk, marked as being finished |
| Designing, while being finished | The architect sees the parent's spec, the split, and every piece's description and interface, and hands in an ordinary plan. From there on the loop is unchanged |

- **Only the goal at the top finishes the run.** `engine.Apply` now does that for any accepted piece.
- **While a parent is being finished, its tests need not fail on the empty functions**, since its pieces may already meet them, and an empty solution is allowed. The late breaker still has to show that the tests notice a fault.
- **The final check before accepting a parent** reads afresh that every one of its current pieces is accepted.
- **Cancelling a run** withdraws its pieces too. **Changing the spec** of a split goal withdraws the pieces that are not accepted yet, keeps what has landed, and plans the goal again from the start; it may be split again then.
- Everything that means "the goal of a run" by `kind = 'goal'` must be looked at: features and changes, starting a conversation, the projects and runs in the overview, and usage limits.

A piece's agents see the interface and description of the pieces it comes after. They never see another piece's hidden tests, and nobody below sees the parent's tests.

## Storage

Migration `006_splits.sql`: `pieces` gets `parent_id`, `position` and `depth`. `piece_after` holds which piece waits for which. `plans` gets a `split`, empty for an ordinary plan. The state `waiting` is added. The database refuses a child whose parent is in another run.

## What people see

- `balto tree RUN [--json]`
- The piece screen of a split piece: a section with its pieces, each with its state and what it waits for. A piece with a parent names it in the header, and enter or esc moves between them.
- The queue says "after 12" for a piece that waits for another. Such a piece has no job, so the overview has to add it.
- `balto piece` names the parent, the pieces and the reason for the split.

## Prompts

`design.md`: when to split and when not to, with a split explained as the exception, and how to finish a split piece. `plan_review.md`: how to review a split. Is it really too large? Can each piece be tested by itself? Does each leave the project working when it lands alone? Are the pieces that can be built side by side left independent?

## Tests

- Each refusal.
- Toy work: a goal split in three, with one waiting for another, reaches accepted, and the pieces are accepted before the parent is planned again.
- Accepted pieces with a wrong combination never make an accepted parent.
- The same with Go code in the practice repo of `internal/bench`: three commits on the trunk for a split in two, in order, and the project builds after each.
- One piece stuck: its siblings go on, the parent waits, and `balto needs` says so. A retry gets it going again.
- Cancelling, pausing, and changing the spec in the middle of a split.
- Two last pieces accepted at the same moment: the parent wakes exactly once.
- The random runs also split. After every step: no parent is past Waiting while one of its pieces is not accepted, no piece has a job while it waits for another, and nothing waits without a reason.
- A crash at every commit, for a split in three.
- The fake agent gets a way to split, so that this can be tried for free in the screen.

## Done when

Every test passes with the race detector on, and the README and the commands are up to date.
