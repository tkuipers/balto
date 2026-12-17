# Stage 1b: from a prompt to many pieces

Status: waiting for Tyler's approval. No code yet.

## What you get

You give Balto a prompt instead of a spec. It asks what it needs to know, shows you a spec and a first plan, and starts once you approve. It can then split work into pieces, build them in the right order, combine them, and get itself unstuck. Agents are still fake, so it costs nothing to run.

```
balto run start demo "Make a converter: small 1=I 5=V, large 50=L 100=C"
balto needs                      # everything waiting for you
balto run answer 1               # answer its questions, one by one
balto run show 1                 # your words beside the spec, its assumptions, and the first pieces
balto run approve 1              # or: balto run revise 1 "leave out the large ones"
balto tree 1                     # every piece and its state
```

## The planning phase

1. **You give a prompt**, on the command line or in a file.
2. **The architect asks questions**, only about things that would change the result. Each comes with the answer it would choose, so you can accept that and move on.
3. **It writes the spec**: numbered requirements, what is out of scope, and what it assumed. Each requirement names the words of yours that it comes from.
4. **A fresh auditor compares the spec with your words**, and sends it back if something is missing or added.
5. **The architect plans the first level**: one piece, or a split with its reason. An auditor reviews it.
6. **You approve, or send it back with comments.** After that, the swarm works on its own.

With `--yes`, it asks nothing, writes its assumptions down, and starts once the auditor agrees.

## Choices to approve

1. **One approval**, covering both the spec and the first plan, rather than one for each.
2. **At most 3 rounds of 5 questions** (starting values). After that, it must assume and say so.
3. **Your own words are kept for good.** The finished goal is judged against them as well as against the spec.
4. **A spec file still works**, with `--spec`. It skips the questions, but you still approve the plan.
5. **If the fault is in a piece that is already accepted, the work stops as Stuck** and asks you. Challenging accepted work is 1c.
6. **The three design changes you approved are built here**: the check of tests against the spec, impl starting on a strong model, and a split needing a reason.

## Changes to design.md that this needs

Not made yet. With your approval, I would:

- add the planning phase above as a short section of its own
- add **planning** as a run state, before **proposed**
- add `ask_questions` and `submit_goal_check` to the tool list in R3, and `submit_test_check` for checking tests

**Not in 1b:** challenges, suspects and rechecks (1c), and real agents, code projects, Git, money limits and planted fakes (stage 2).

---

The rest is for whoever builds it. Read design.md sections 5 to 8, and R1 to R4, first. The rules for the code in [stage-1a.md](stage-1a.md) still apply.

## How toy work is split

A solution gets two more fields. `uses` lists accepted pieces, and an input that the table does not hold is looked up in them: that is a link that *refers to*. `copies` lists pieces whose cases were copied into the table: a link that *contains*. The test runner records which pieces each run really looked in, and the server compares that with what was declared.

## New states and duties

| State | Jobs, or what it waits for | On success | On failure |
|---|---|---|---|
| Planning (the goal only) | `plan_goal`, then Tyler's answers if it asked, then `check_goal` | Designing | Planning |
| Designing | `design`: a plan or a split, then `plan_review` | Building, or Waiting on children. The goal waits here until Tyler approves | Designing |
| Waiting on children | Every current child accepted | Building (impl combines) | Designing, if a child shows that the split is wrong |
| Building | As in 1a, then `check_tests` for QA's tests | Testing | Building: `tests`, for the tests set aside |
| Auditing | As in 1a, then `check_tests` for the auditor's own tests before they count. For combined pieces, also `pass_review` by the architect | Describing | Building, or Waiting on children if a cleanup is ordered |
| Parked | Everything it uses accepted | As in section 5 | - |
| Arbitration | `ruling` | As in section 7 | Stuck |

A test that `check_tests` sets aside never reaches impl, and does not count as a failed attempt by impl. If that leaves a requirement without a test, QA writes another.

## New tables

`questions`, `goal_checks`, `links` (declared, and found by a run), `needs` (which piece waits for which), `disputes`, `rulings`, `test_checks`. `pieces` gains a parent, a depth, the step of section 7 it has reached, and its place in the split. `runs` gains the prompt, and `projects` a priority.

The database refuses a child with the wrong run, two rulings on one dispute, and any change to a stored prompt.

## Tasks

Each ends with its tests passing and a commit. I show Tyler the result after tasks 3, 6 and 9.

### 1. Carry the approved changes into 1a's code

`check_tests` for QA's and the auditor's tests, impl strong from the start, and a ruling on a hidden test that fails twice. Until task 7, that ruling can only blame the test or impl.

Tests: a test demanding something the spec never says is set aside, and impl never hears of it. An auditor's test counts only after its check.

### 2. The planning phase

`plan_goal`, questions and answers, `check_goal`, revising, approving and `--yes`. Each requirement's quoted words must appear in the prompt; the server checks that, not a model.

Tests: an invented quote is refused. A fourth round of questions is refused. Nothing is built before approval. Sending it back keeps the earlier answers.

### 3. Commands for planning

`run start`, `answer`, `show`, `revise`, `approve`, and `needs`, all with `--json`.

Tests: the whole planning phase through the real commands, with the server killed between every step.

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

The architect's review of combined work, cleanup pieces, and the last audit of the goal against Tyler's own words.

Tests: the third cleanup without a named rule is refused. A goal that meets its spec but not the prompt fails.

### 9. Sharing the queue, and `balto tree`

Weight by how much work a job unblocks, kept up to date as things change. Project priority, and a minimum share for every active project.

Tests: a blocked job is never given out. A busy project cannot starve another. Claiming stays quick with 100,000 pieces; the time is measured and reported.

### 10. Trying to break it

- The crash-at-every-commit test, on a tree of at least seven pieces.
- 50 real kills, as in 1a.
- 10,000 random runs that also split, park, dispute and cancel. After every step: no accepted piece uses anything unaccepted, no link loops exist, and nothing waits without a reason.
- The code broken on purpose in at least ten ways, to check that the tests notice.

## Done when

Every test passes with the race detector on, the commands above work as shown, and the README is up to date. Then 1c gets its own plan.
