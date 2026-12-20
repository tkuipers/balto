# Stage 1b: from a conversation to many pieces

Status: approved by Tyler on 2026-12-17. Tasks 1 to 3 are built.

## What you get

You work out a spec with a planner, sign it off, and Balto takes it from there: splitting it into pieces, building them in the right order, combining them, and getting itself unstuck. You can also come back and add to a project, or change work that is not finished yet. Agents are still fake, so it costs nothing to run.

```
balto plan demo                  # talk to the planner; leave and come back any time
balto plan demo --spec           # the spec as it stands
balto plan demo --sign-off       # you are happy with it: hand it over
balto changes demo               # for a change: what the analyst found
balto needs                      # everything waiting for you
balto tree 1                     # every piece and its state
```

**The planner is scripted until stage 2.** 1b builds everything around the conversation: keeping it, continuing it, the growing spec, the cold read and your sign-off. How good it is to talk to can only be judged with a real model.

The two flows are in design.md section 5, "From an idea to a run".

## Choices to approve

1. **A change to a run in progress updates that run.** Its goal gets a new version of the spec. A change to a finished project starts a new run.
2. **In 1b, a change that touches finished work stops and tells you so.** The analyst still lists it, but carrying it out needs 1c.
3. **The 400-word limit on specs does not apply to the one you sign off**, since a whole project will not fit. It still applies to the spec of every piece below it.
4. **A spec you have already written can skip the conversation.** The auditor still reads it cold. Adding `--yes` skips your sign-off too, and the planner then settles what the auditor finds without you (changed on 2026-12-20; see design.md, section 5).
5. **If the fault is in a piece that is already accepted, the work stops as Stuck** and asks you. Challenging accepted work is 1c.
6. **The three design changes you approved are built here**: the check of tests against the spec, impl starting on a strong model, and a split needing a reason.

**Not in 1b:** changing finished work, challenges, suspects and rechecks (1c). Real agents, reading a codebase Balto did not build, Git, money limits and planted fakes (stage 2).

---

The rest is for whoever builds it. Read design.md sections 5 to 8, and R1 to R4, first. The rules for the code in [stage-1a.md](stage-1a.md) still apply.

## How toy work is split

A solution gets two more fields. `uses` lists accepted pieces, and an input that the table does not hold is looked up in them: that is a link that *refers to*. `copies` lists pieces whose cases were copied into the table: a link that *contains*. The test runner records which pieces each run really looked in, and the server compares that with what was declared.

## New states and duties

| State | Jobs, or what it waits for | On success | On failure |
|---|---|---|---|
| Planning (the goal only) | `plan`, one job for each reply, then `check_spec` | Tyler signs off. Then `analyse` and `check_changes` if it is a change. Then Designing | Planning: what was found goes into the conversation |
| Designing | `design`: a plan or a split, then `plan_review` | Building, or Waiting on children | Designing |
| Waiting on children | Every current child accepted | Building (impl combines) | Designing, if a child shows that the split is wrong |
| Building | As in 1a, then `check_tests` for QA's tests | Testing | Building: `tests`, for the tests set aside |
| Auditing | As in 1a, then `check_tests` for the auditor's own tests before they count. For combined pieces, also `pass_review` by the architect | Describing | Building, or Waiting on children if a cleanup is ordered |
| Parked | Everything it uses accepted | As in section 5 | - |
| Arbitration | `ruling` | As in section 7 | Stuck |

A test that `check_tests` sets aside never reaches impl, and does not count as a failed attempt by impl. If that leaves a requirement without a test, QA writes another.

## New tables

`conversations`, `messages`, `spec_checks`, `change_lists`, `links` (declared, and found by a run), `needs` (which piece waits for which), `disputes`, `rulings`, `test_checks`. `pieces` gains a parent, a depth, the step of section 7 it has reached, and its place in the split. `specs` gains who signed it off and when. `projects` gains a priority.

The database refuses a child with the wrong run, two rulings on one dispute, any change to a message once sent, and any change to a spec once signed off.

## Tasks

Each ends with its tests passing and a commit. I show Tyler the result after tasks 3, 6 and 9.

### 1. Carry the approved changes into 1a's code

`check_tests` for QA's and the auditor's tests, impl strong from the start, and a ruling on a hidden test that fails twice. Until task 7, that ruling can only blame the test or impl.

Tests: a test demanding something the spec never says is set aside, and impl never hears of it. An auditor's test counts only after its check.

### 2. The conversation

The server keeps the conversation, and each planner reply is a job, so any worker can continue it. `update_spec` saves a new version each time. `check_spec` gives the auditor the spec alone, without the conversation. Signing off names the exact version that was read, so a late edit by the planner cannot slip in.

Tests: the planner cannot sign off or start a build. Nothing is designed before the sign-off. Findings appear in the conversation. Signing off an old version is refused. A conversation left for a week, with the server restarted, continues where it stopped.

### 3. Changing a project, and the commands

`analyse` and `check_changes`. The list must cover every requirement of the new spec, and account for every existing feature it touches; the server checks both. Then `plan`, `changes` and `needs`, all with `--json`.

Tests: a list with a gap is refused. Work the change does not affect keeps running, and work it does affect stops without using an attempt. Throwing away finished work, or clashing with an earlier requirement, goes back to Tyler. The whole of both flows runs through the real commands, with the server killed between every step.

### 4. Splitting and combining

`submit_split` with a reason, child specs and interfaces, and the table of parent requirements. The server refuses gaps, a child that covers as much as its parent, and a missing reason. Past a depth of 12, it asks for a second review. When all children are accepted, impl combines them, and the result goes through the whole loop against the parent's own tests.

Tests: each refusal. Accepted children with a wrong combination never make an accepted parent.

### 5. Dependencies

`search_accepted`, `get_accepted` and `need_piece`. One check for loops covers both kinds of link. Using something that is not accepted is refused when a result is submitted, and again before accepting.

Tests: loops through either kind of link, and through both. A link that was used but not declared is found. Two pieces accepted at the same moment are checked one after the other.

### 6. Parking, and Waiting on children

A piece parks as soon as something it needs is not accepted. Its agents stop and no attempt is used. It goes back to where the table in section 5 says.

Tests: parking from every working state, and each way back.

### 7. Getting unstuck

Arbitration, disputes and the eight steps of section 7. The step reached is stored, and a ruling can only go further down.

Tests: each kind of fault. Agents that always fail reach Stuck within a fixed number of steps, however deep the tree is. Losing a dispute uses an attempt.

### 8. Cleanups and the goal

The architect's review of combined work, cleanup pieces, and the last audit of the goal against what Tyler said while planning.

Tests: the third cleanup without a named rule is refused. A goal that meets its spec but not what Tyler said fails.

### 9. Sharing the queue, and `balto tree`

Weight by how much work a job unblocks, kept up to date as things change. Project priority, and a minimum share for every active project.

Tests: a blocked job is never given out. A busy project cannot starve another. Claiming stays quick with 100,000 pieces; the time is measured and reported.

### 10. Trying to break it

- The crash-at-every-commit test, on a tree of at least seven pieces.
- 50 real kills, as in 1a.
- 10,000 random runs that also change the spec, split, park, dispute and cancel. After every step: no accepted piece uses anything unaccepted, no link loops exist, and nothing waits without a reason.
- The code broken on purpose in at least ten ways, to check that the tests notice.

## Done when

Every test passes with the race detector on, the commands above work as shown, and the README is up to date. Then 1c gets its own plan.
