# Balto: design spec

Date: 2026-12-16. Status: design, for Tyler's review. No code exists yet.
Balto is an autonomous agent swarm harness, named after the sled dog of the 1925 serum run.
Numbers marked "starting value" are guesses to be tuned.

## 1. Purpose

A terminal tool that takes a goal of any kind and any size, breaks it into pieces, and has a mostly autonomous swarm of agents solve them. Agents are Claude Code, agy, Codex, or any OpenRouter model. It is a personal learning project first, and may be released later as another agent harness.

Rules, in priority order:

1. Never present or build on a result that has not been accepted.
2. When something accepted turns out to be wrong, recheck everything it could have affected, as deep as accuracy needs.
3. Only then optimise for speed and cost.

## 2. The idea in one paragraph

The core is a state machine fed by a weighted queue. Each piece of work moves through fixed states. Agents are slow, unreliable functions that the state machine calls: they submit a plan, a solution, tests or a verdict through a tool call, and the server checks it and decides the next state. No agent can change a state, so no agent can declare itself finished.

## 3. Terms

- **Project**: a long-lived home for related work, such as one codebase or one research topic. The harness holds many at once (section 8).
- **Run**: work on one goal within a project. A project can have many, one after another or at the same time.
- **Piece**: one unit of work with a spec. Pieces form a tree, and the run's goal is the first piece. A piece is either solved directly or split into child pieces.
- **Spec**: what a piece must do. Numbered requirements, and what is out of scope. Specs have versions.
- **Plan**: how a piece will be done. Its interface, approach, constraints, and the accepted pieces it will use.
- **Result**: one attempt at a piece. Results never change; a fix is a new result. A revoked result stays revoked for ever.
- **Accepted**: the only done state. The current result passed the whole loop in section 6.
- **Uses link**: a record that one result relied on another, and whether it *refers to* it or *contains* a copy of it. Links are recorded each time a result is checked, and those from its latest passed check are the ones that count. A parent refers to a child whose work stays in its own place, such as code on trunk, and contains one whose text was copied in. If unsure, it counts as a copy.
- **Job**: one piece and one duty of a role, such as "QA for piece 12" or "plan review for piece 12". Jobs are what workers claim.
- **Model family**: a label on each model in a worker's configuration, such as Claude or Gemini. It is used to prefer a different family for checking work.
- **Profile**: the quality rules for a kind of work, such as code, research or writing (section 10).

## 4. Roles

| Role | Does | Must not | Starting model |
|---|---|---|---|
| Architect | For every piece, either splits it (child specs and the interfaces between them) or plans it. Reviews combined work as a whole | Approve results | Strong |
| QA | Writes tests from the spec and interface | See the plan's approach or the solution | Strong |
| Breaker | Writes deliberately wrong answers to prove the tests work, and the fakes that test the auditor | See the tests it is trying to fool, or tell the auditor anything | Strong |
| Impl | Builds from the plan, and combines finished children | See hidden tests, edit any test or check setting, decide to split, or describe its own work for others | Cheap |
| Auditor | Reviews plans. Audits results with its own tests, first blind and then aimed at the solution. Judges what code cannot test. Confirms challenges. Settles disputes | Edit QA's tests or the solution. See the solution or QA's tests before its blind tests are locked | Strong |
| Technical writer | Describes an accepted-quality result for others, within a fixed word limit | Change the solution, or see impl's reasoning and past attempts | Cheap |

Everything else (scheduling, leases, running tests, limits, recording links, counting words) is ordinary code, not an agent.

**Every auditor duty is a separate, fresh run.** The run that settles a dispute is never the one that raised it.

**Why the technical writer is separate.** Impl has spent its whole run on its own intentions, and describes what it meant to build. The writer starts clean. It sees the spec, the interface, the test results and the solution, and nothing else, so it can only describe what is there.

**Use what is there.** Each worker is configured with the models it can run, and tells the server when it connects. The server works with whatever is connected at that moment. No number of models or families is ever required, and nothing waits for a model that is not there.

**Prefer an independent check.** When a job checks someone else's work, the server picks the best available, in this order:

1. a model from a family that has not worked on the piece
2. a model from a different family than the one that did the work being checked
3. a different model from the same family
4. the same model, in a fresh run with no memory of the work

Even the last is a real check, because the checker starts clean and writes its blind tests first. But models of one family tend to share blind spots. So each result's facts say how independent its checks were, and the TUI shows it. If a better checker connects later, Tyler can ask for those results to be audited again.

**Choosing models.** Where there is a choice, cheap models go where a later step catches mistakes; strong models go where a mistake would pass silently or spread. After two failed attempts, impl moves up to a stronger model. The harness records cost per accepted piece, and how often audits fail, for each model and role. Those numbers decide the assignments over time.

## 5. State machine and queue

### Working on a piece

| State | Waiting for | Next |
|---|---|---|
| Designing | Architect, then a plan review | Building. Waiting on children, if split. Designing again, if the review fails |
| Waiting on children | Every current child to be accepted | Building (impl combines them). Designing, if a child shows the split is wrong or incomplete |
| Building | Impl, QA and breaker jobs | Testing, when all are in. Arbitration, if impl disputes the plan |
| Testing | Automatic checks and tests, on the server | Auditing. Building, on failure |
| Auditing | Auditor, plus the architect for combined pieces | Describing. Building, on failure. Waiting on children, if a cleanup is ordered |
| Describing | Technical writer, then the auditor checks the text | Landing. Describing again, if the text is wrong. Building, if the writer finds the code's own comments wrong |
| Landing | Code: the merge queue. Other work: the final check, and any outside action | Accepted. Building, on a conflict or a failure it caused |
| Parked | Everything it uses to be accepted | The state it left, if nothing was replaced. Building, if something was. Designing, if an interface changed or something was withdrawn. Never further forward than the state it left |
| Arbitration | A fresh auditor's ruling | Building. Designing, for this piece or its parent. Stuck |
| Stuck | Tyler | Wherever Tyler sends it |
| Withdrawn | Nothing | None. The piece is no longer wanted, and is never counted as done |

From any working state:

- to **Parked**, the moment something it uses stops being accepted. Its agents are stopped, and no attempt is used
- to **Arbitration**, when it runs out of attempts or someone raises a dispute
- to **Withdrawn**, when its parent no longer wants it or its run is cancelled

The working states are Designing, Building, Testing, Auditing, Describing, Landing and Arbitration. Parked, Stuck and Waiting on children can also be withdrawn. A piece in Waiting on children is never parked; it goes on waiting. A piece that has not started because something it needs is unfinished stays in Designing.

### How accepted work becomes unaccepted

Only the server moves a piece out of Accepted, and only for a recorded reason. There are two routes.

**Route 1: this piece itself may be wrong.** It becomes **Challenged**.

**Route 2: something it depends on is in doubt.** It becomes **Suspect**.

```
                evidence that THIS result is wrong
   Accepted ───────────────────────────────────────> Challenged
      ^                                                  │
      │          a second, fresh auditor disagrees       │
      ├──────────────────────────────────────────────────┤
      │                                                  │ agrees
      │                                                  v
      │                                        result REVOKED for ever
      │                                                  │
      └── whole loop again, with a new result <── Building or Designing


        something it USES, or that APPROVED it, is in doubt
   Accepted ───────────────────────────────────────> Suspect
      ^                                                  │
      │              every reason closed                 │
      ├──────────────────────────────────────────────────┤
      │                                                  │ recheck fails
      └── whole loop again, with a new result <───── Building
```

| State | How it gets there | Waiting for | Next |
|---|---|---|---|
| Accepted | Passed the whole loop | Nothing | Challenged or Suspect |
| Challenged | An auditor, another agent or Tyler reports a fault in this result, with evidence | A second, fresh auditor to confirm it | Accepted, if the evidence fails. Otherwise the result is revoked, and the piece goes to Building, or to Designing if the plan or spec caused it |
| Suspect | Something it uses was challenged, revoked or replaced; a test that approved it had a hole; the auditor that accepted it proved unreliable; its spec changed; or an outside commit changed it | Everything it uses to be accepted again, then a recheck (section 9) | Accepted, when every reason is closed. Building, if the recheck fails or it contains a copy of something replaced; the old result is then revoked. Designing, if its spec, its split or an interface it uses has to change |

A piece in either state cannot be used, published, deployed or counted as done. Section 9 covers the details.

A suspect piece can also be challenged. If that challenge fails, it returns to Suspect while other reasons remain. If no auditor can finish a challenge or recheck, the piece stays as it is and appears under "Needs you".

**Two events at once.** Accepting a piece and challenging a result both lock the project first. A piece is accepted only if every result it uses, and every child, is accepted at that same moment.

Every transition is logged with its reason and evidence. That log explains why any piece was accepted, and lets a run resume after a crash.

### Runs

A run is **proposed**, **active**, **paused**, **finished** or **cancelled**. Pause gives out no new work and lets current agents finish. Stop now ends them too, without using up attempts. Cancelling keeps accepted results, and asks whether landed code that nothing calls should stay or be reverted. A proposed run may only design and review its first level.

**Repairs outlive the run.** Fixing and rechecking accepted work goes on while the run that made it is paused or finished, and stops only when the project is paused. Work from a cancelled run is repaired only if something still uses it. A finished run whose goal comes into doubt is shown as "finished, goal in doubt".

### Queue

- **Workers claim jobs, not pieces**, so QA, breaker and impl can work on one piece at once. Claims use Postgres row locking (`FOR UPDATE SKIP LOCKED`), so two workers never get the same job.
- **The queue is not stored separately.** It is a query for jobs that are ready, highest weight first. State and queue cannot disagree.
- **Dependencies decide what is ready; weight decides what is next.** Weight can never let a blocked job run.
- **Weight**, in order: judging challenges, fixes for revoked results, rechecks, audits and rulings, then everything else. Within each, work that unblocks the most comes first, and branches close to finished come before new ones. Waiting time adds weight within a kind of work, but never moves a job ahead of a more urgent kind. The counts behind weight are kept up to date as things change, not worked out at claim time.
- **All projects share one queue.** Each has a priority, and every active project gets a minimum share of the agents.
- **Backpressure.** When tests or audits fall behind, the server starts less new building in that project. It never holds back a fix for a revoked result.

### Leases

Leases exist because machines crash, sleep and lose their network, not because workers are distrusted. Agents know nothing about them.

- **One heartbeat per worker**, listing the jobs it is running (starting value: every 15 seconds). Once listed, a job that goes missing from the list is released at once. After a period of silence (starting value: 2 minutes), all of that worker's jobs are released. Silence is not counted while the server itself is down.
- **Job tokens.** Each assignment gets a new random token. The server rejects every call carrying a token that was taken away, so a laptop that wakes up late cannot overwrite newer work. After a job ends normally, its token can only repeat calls already answered.
- **Time limits.** The worker stops any agent that runs past its limit. Test runs have their own lease, time, memory and disk limits.
- **Outages are not failures.** A job that ends because of a provider, login, network, disk or lost machine does not use up an attempt. It is retried with growing delays, then moved to another model if one is available. The exception is a piece that loses three workers: after that it counts, and the piece runs alone with tight limits.

## 6. The loop for one piece

1. **Design.** The architect splits the piece or plans it. An auditor reviews it: does it match the spec, is every requirement checkable, and is the interface small and clear? A split must include a table showing which child, or the combining step, meets each parent requirement. The server rejects one with gaps.
2. **Build and test separately.**
   - **QA** writes *example* tests first, which go to impl straight away. It then writes *hidden* tests.
   - **Breaker** writes wrong answers from the spec and interface: at least one for each requirement, breaking only that requirement.
   - **Impl** builds from the plan. It is told that it will not see all the tests and must handle edge cases itself.
   When a piece returns to Building, only the roles whose work must change run again.
3. **Test the tests.** Together, the tests must reject an empty answer and every wrong answer, and each test must give the same result when repeated. If they do not, QA fixes the tests or disputes the wrong answer. A test that something must *stay* true need not reject an empty answer. The server keeps a table of requirements against tests, and nothing can be accepted while a requirement has no check.
4. **Run.** The server runs the automatic checks, the examples and the hidden tests. For automatic checks and examples, impl gets the full output. For a hidden test it gets only the requirement and the kind of failure: wrong answer, crash or too slow. Repeat until all pass.
5. **Audit.** Each audit is a fresh run, in this order:
   1. **Blind tests.** The auditor sees only the spec and interface, and writes its own tests. They are locked before it sees anything else, so the code cannot bias them.
   2. **Targeted tests.** It then sees the plan, QA's tests, the solution and any open objections, and adds tests aimed at whatever looks weak.
   3. **Review.** Did the result pass for the right reason, and does it meet the quality rules? The verdict must name, for each requirement, the tests or judgement that prove it.

   The server runs the auditor's tests as they arrive and refuses a verdict until they finish. If one fails, the work returns to impl as in step 4. Valid auditor tests join the hidden set. An objection stays open across audits until one closes it with evidence.
6. **Describe.** The technical writer describes the result for others (below).
7. **Audit the description.** Every claim must match the solution and trace to a test or a judged requirement.
8. **Land.** Code goes through the merge queue (section 8), and all its tests are run several times there (starting value: 5). Any failure counts.
9. **Accept and publish.** Only now can other pieces use it.

### Descriptions

Other agents read descriptions instead of code, so every word is paid for again in every context that loads it.

- **The server counts the words and rejects anything over the limit.** The rejection gives the count and the limit. No model decides what is short enough.
- Limits (starting values): a **summary** of 30 words, and a **description** of 250. Profiles can change them.
- **The writer covers** what it does, how to use it, its limits, and anything surprising.
- **The server adds the facts itself**, outside the limit: the interface, taken from the code; how each requirement was checked; and what was not tested. The writer cannot leave these out or soften them.
- **Agents load only what they need.** Searching returns summaries. Fetching one result returns its description and interface.

The same word-count check applies to specs (400), plans (600), objections (150) and rulings (200). Words are counted by splitting on spaces.

### Combining

When all children are accepted, impl combines them following the plan made at the split. The combined result goes through the whole loop against the parent's own tests, which QA writes from the parent spec. Accepted children never imply an accepted parent. During the audit, the architect reviews the whole and can order a cleanup, which becomes another child. After two rounds (starting value), a further cleanup must name the rule it enforces.

The run's goal is always judged against Tyler's original words, not only the requirements taken from them.

### Requirements that code cannot test

Two separate auditor runs, as independent as the available models allow, judge them against a written rubric. Both must pass it. Impl sees the rubric, and on failure sees the line, the passage and the reason, since there is no hidden case to protect. Anything taken from a source must quote it. The server saves a copy of the source and checks that the quote is in it.

## 7. Getting unstuck

Impl gets a limited number of failed attempts (starting value: 5, moving to a stronger model after 2). Every other role gets 3. Counts are kept per piece and role, and start again after each step below, each new plan and each revoked result. Then, in order:

1. A fresh auditor decides what is at fault: impl, a test, the plan, the spec, or an accepted piece this one uses. Any role can ask for this early by raising a dispute. Losing a dispute counts as a failed attempt.
2. **Impl at fault:** a fresh impl on a different model, given the history of what failed.
3. **Test at fault:** the ruling must quote the spec sentence the test contradicts. QA fixes it. If the test let wrong work through, everything it approved becomes suspect. If it was only too strict, nothing does.
4. **Plan at fault:** the architect writes a new plan, which may split the piece.
5. **Spec at fault:** the parent's architect revises it, and the split review is repeated. Tests for changed requirements are retired and rewritten. A dropped requirement must be given to another piece. Work based on the old version goes back to Designing, or becomes suspect if accepted.
6. **An accepted piece at fault:** it is challenged (section 9), and this piece parks until that is settled.
7. **The parent is broken down a different way.** The new split names the children it keeps. Unaccepted children it does not name are withdrawn; accepted ones stay accepted but are no longer its children. This counts as a step on the parent's own list, so repeated failure climbs to the goal, and then to Tyler.
8. **Last resort:** the piece is marked stuck and appears in the TUI with a summary of what was tried. Tyler can add guidance and retry, edit the spec, choose another model, ask for a different split, or cancel it. Unrelated work continues.

**This cannot loop.** When attempts run out, the ruling may pick only a step below the last one used. If the fault it finds is higher up the list, it goes to step 7. Rulings on early disputes are carried out as ruled and do not move the piece down.

The swarm also stops for Tyler if the original goal, or a top-level piece Tyler approved, would have to change or be removed. Adding a top-level piece does not stop the run, but is shown in the TUI. Runs started with `--yes` stop only for the goal.

**Splitting.** A child spec must cover strictly less than its parent. Past a depth of 12 (starting value), each further split needs a second plan review. There is no hard limit.

## 8. Projects, dependencies and trunk

### Projects

A project holds its runs, accepted results, house rules, profile and settings. Settings are:

- **Visibility**: `hidden` (default) or `public`. This affects only the public site (section 13). The TUI always shows every project, with its visibility marked.
- **Models and workers**: everything connected, unless Tyler limits the project to certain workers or models, for example to keep private code away from a provider.
- **Priority and limits** (sections 5 and 12).
- **Trunk branch**: `main` unless changed, for code projects.

Projects can be active, paused or archived. Archiving stops a project's work but deletes nothing, and archived projects stay listed in the TUI in their own group.

**Work builds up within a project.** A new run can use anything the project has already accepted. Fixing or rechecking accepted work is charged to the project, not to the run that made it.

**Projects are sealed off from each other.** Results, house rules and search never cross from one project to another, and an agent is told nothing about other projects. To reuse something, Tyler adds it to the other project like any other file.

Doubt about a model applies to every project, because the model is the same everywhere.

### Starting a code project

- **Repository.** An existing git URL, or a new one. The server keeps its own clone and checks at the start that it can push. It never force-pushes over others' work. A failed push stops landing and appears under "Needs you".
- **Build environment.** The architect drafts a recipe: base image, setup, build, test and check commands, and any services the tests need, such as a database. Tyler sees it at the first approval. The server builds it into an image that workers and test runners share. Services run beside the tests on a private network with no way out.
- **Baseline.** Before any agent starts, the server builds the project and runs its existing checks. Failures found then are recorded, and new work must not add to them. If it does not build, no run starts.
- **Existing code is trusted by Tyler's first approval.** Results that rely on it say so in the facts the server adds.

### Dependencies

- A piece can use only **accepted** results, through their published description and interface. A parent combining its children gets their full content.
- **The server works out what was really used.** For code, it reads imports and the build graph before every test run and landing. For other work, it uses citations and quoted passages. Fetching a result to look at it does not count as using it. Every parent has a link to each child.
- **Using something not accepted is refused**, and so is reaching into another piece's internals.
- No link finder is perfect, so after any revocation the whole project test suite is run as well.
- The architect declares which pieces need which. One check covers these links and parent-to-child links together, and runs whenever either changes. A link that would form a loop is refused and goes to the architect.
- If impl needs something not yet accepted, its piece is parked. If nobody is building it, the request goes to the parent's architect.

### Trunk-based development

Code projects use one trunk. Pieces land on it continuously, with no long-lived branches and no human merge step.

- **Every piece starts from the latest trunk** in its own short-lived working copy, deleted once it lands. If trunk contains suspect or revoked code, nothing that would use that code can start, test or land.
- **Only the server lands code.** Agents have no push access. `submit_result` hands over a snapshot, and the server does the rest. Only example tests land; hidden and auditor tests never do.
- **A merge queue keeps trunk working.** The server brings the piece up to date with trunk and reruns its tests, the tests of everything it uses or is used by, and the project's automatic checks. Pieces are checked in batches unless they change the same file or one uses the other. If a batch fails, it is split until the cause is found, and only that piece goes back.
- **A failing test blocks a landing only if it passes on trunk without the change.** Tests of pieces already suspect do not block the fix they are waiting for.
- **Conflicts go back to impl** with the new trunk, and do not count as failed attempts. If resolving one changes the code, the piece is tested and audited again. After two conflicts, the piece reserves those files for a limited time.
- **Interface changes land beside the old version.** Users move over one at a time, each through the loop. When nothing uses the old one, it is removed. The plan review enforces this for existing code too.
- **Unfinished features can land safely**, because the plan must name anything that takes effect just by being present, such as a migration or a route. Those land together with the parent.
- **Wrong code is fixed forward**, at the top of the queue. If nothing uses it, it is reverted at once. If it cannot be fixed, the revert becomes a piece of its own.
- **`last-good` marks the newest trunk commit where everything is accepted.** There is one for each top-level piece and one for the whole project. It never sits on a commit containing a revoked result or an unchecked outside commit. Deployments use `last-good`, not the tip of trunk.
- **Commits from outside the harness are allowed.** Each becomes a piece with its result already in place, and is tested and audited like any other. Accepted pieces it changes become suspect. If it conflicts with their specs, the architect decides whether the spec should follow. The harness never silently undoes Tyler's change.
- **The server recognises its own commits** by a record saved before each push, never by author or message.
- **The harness does not sign its commits**, whatever the machine's own git settings say, so landing never waits for a key to be unlocked. Commit messages name the piece and carry no AI attribution. Each project can set the commit author.

### Work that is not code

- The **interface** of a text is the text itself and its sources.
- **Landing** runs the final check that everything used is still accepted. The server then publishes the latest complete version, which plays the part of `last-good`.
- **Agents never act on the outside world.** If a goal includes an action, such as sending a message, the result is the exact action, ready to run. The server runs it once, after the audit. If a crash leaves its outcome unknown, it goes to "Needs you".

## 9. When an accepted result is wrong

### Who can raise it

Any agent that finds a fault in an accepted piece can report it, and so can Tyler, in plain words. A report needs evidence, ideally an input that passes the tests but breaks the spec. An auditor tries to turn a plain-word report into a failing test.

### What happens, in order

Example: C uses B, and B uses A. Someone reports a fault in A.

1. **A becomes Challenged. B and C become Suspect**, at once, however far it goes. Unfinished pieces that use any of them are parked. `last-good` moves back. Nothing is rebuilt or rechecked yet.
2. **A second, fresh auditor checks the evidence.** It is never the run that raised the challenge or the one that first accepted A.
   - **Not confirmed:** A returns to Accepted. B and C are restored without a recheck, because nothing they rely on has changed.
   - **Confirmed:** A's result is revoked for ever. A goes back to Building, or to Designing if the plan or spec caused it.
3. **A goes through the whole loop again** and is accepted with a new result. The evidence becomes one of its tests.
4. **Every test downstream is run**, all the way to the goal, against the new A. This costs no model calls.
5. **B gets a full recheck**, because something it uses directly was replaced.
6. **C gets one only if B now behaves differently.** If B behaves as before, C sees no change, and passing its tests restores it.

### What a recheck is

Two parts, because they cost very different amounts:

- **Tests** are run on everything downstream, however far it goes. They cost machine time but no model calls.
- **A full recheck** adds a fresh audit and a check of the description. The auditor is shown the evidence that started it, and must add a test for how this piece behaves in that case.

**Full rechecks follow the change, and stop where it stops.** A piece gets one when something it uses directly was replaced or now behaves differently. The server decides that, not an agent: it runs the piece with the old and the new version of what it uses, over every test, the evidence and generated inputs, and compares the results. If nothing differs, the pieces above it need only their tests. For text, "behaves differently" means the passages that others use have changed.

**The stopping point is checked too.** Comparing can miss a difference that no input showed. So a random sample of pieces beyond it gets a full recheck anyway (starting value: 1 in 20, and at least one). If any fails, the recheck carries on from there, and for the rest of that fault it no longer stops early.

**One recheck covers every open doubt.** Doubts that arrive while a piece is waiting are handled together. If another arrives during a recheck, that recheck does not clear it. The piece is accepted only when no reasons are left.

**It always waits for what is underneath.** Rechecking B against a broken A would prove nothing.

**The goal is always audited in full**, once, when nothing under it is in doubt.

**Copies are rebuilt, not rechecked.** If a piece contains text or code copied from a revoked result, testing it again would test the old copy.

**A piece that keeps being rechecked is a design problem.** After 5 full rechecks (starting value), the architect looks at whether what it uses should be split behind a narrower interface.

#### Why not audit everything downstream?

Because the cost per piece grows with the project. In a simulation with 1% of pieces faulty, auditing everything downstream took about 2.5 audits per piece at 2,000 pieces and 11 at 32,000, or 82 when pieces were loosely connected. Stopping where behaviour was unchanged stayed at about 0.1 at every size in the modular case, assuming 70% of rechecked pieces behaved as before. Build systems such as Bazel stop the same way.

### Faults that spread sideways

- **A test had a hole.** Every result it ever approved becomes suspect at once, not just those downstream. They are rechecked when QA has fixed the test.
- **The same model may have made the same mistake elsewhere.** Other results by that model get an extra audit, the most relied-on first.

### Testing the auditor

An auditor that approves everything looks the same as a good one when nothing is wrong. So the harness sometimes gives it a result with a known fault (starting value: 1 in 20 audits), and sometimes one known to be good.

- **How fakes are made.** The breaker takes work waiting for its *first* audit and breaks one requirement subtly. A test the auditor never sees confirms the break. Because nothing has been accepted yet, there is no original to look up and compare.
- **The auditor is not told**, and the piece's own state is never affected. Planted results can never be accepted or used.
- **A catch counts only if the verdict names the broken requirement.** Rejecting good work counts against the auditor, so rejecting everything does not look perfect.
- **When one is missed:**
  1. Everything that model accepted since its last catch becomes suspect, along with everything downstream. The most independent auditor available audits what that model accepted. Whatever passes unchanged is restored, and so is everything above it, because nothing has changed.
  2. The model goes on trial. It audits only planted work until it gets 10 in a row right (starting value), then returns.
  3. A model that misses more than 10% over time (starting value) audits only when nothing better is connected. Its results say so, and Tyler is told.
- If every auditor is on trial, accepting waits for the first to pass. If none can, the one with the best record carries on, its results say so, and Tyler is told.

## 10. Quality

Passing tests is not enough to be accepted. Quality is enforced in four places:

1. **Before work**: the plan review checks the interface and approach, when changes are cheapest.
2. **Automatic checks**: for code, these are formatting, linting, types, complexity and duplication. Failing one counts as a failed test. Comments that switch a check off are listed for the auditor.
3. **In the audit**: a written rubric. Is the interface small and clear? Would someone else understand this? Does it follow the house rules?
4. **When pieces are combined**: small pieces can each look fine but duplicate each other or clash in style. The architect reviews the whole and can order a cleanup, which goes through the full loop like any other work.

**House rules** are one file per project, given to the architect, impl and auditor. For an existing codebase, the architect drafts it from the code and Tyler sees it with the first approval.

**Profiles** hold the automatic checks and rubric for a kind of work. Code comes first; research and writing follow.

### Code profile: clarity and comments

Correct comments help both models and people; wrong ones mislead both. So comments are neither banned nor encouraged for their own sake. They are held to the same standard as code.

1. **Make the code clear first**, through names, types and structure. A misleading name is as harmful as a wrong comment. There is no fixed limit on function length; the complexity check covers it.
2. **Comment only what the code cannot say**: why it is done this way, what must stay true, units, quirks of outside systems, and approaches that were tried and rejected.
3. **Every public interface has a short description** of its purpose and limits. If the technical writer finds that it does not match the code, the piece goes back to impl.
4. **No narration, change history, or notes about the task.**
5. **A wrong comment is a defect.** The auditor checks names and comments against the code, and a false one fails the audit. When code changes, its comments are checked again.

A project's house rules can override 1 to 4, but not 5.

### Code profile: protected files and dependencies

- **Protected files.** Agents cannot change files that give orders to other tools: agent instruction files and hooks, CI workflows, install scripts, editor tasks and git hooks. The server refuses a result that touches one, unless Tyler's approval named it.
- **New dependencies** must be named in the reviewed plan and pinned to an exact version. The server fetches them, with install scripts off, and only versions published at least 14 days ago (starting value).

## 11. Architecture

- **Server** (Go): the state machine, queue, leases, limits and test runs. It is the only thing that can change a piece's state.
- **Postgres**: all state, plus specs, plans, tests, descriptions and verdicts.
- **Git**: code snapshots, as commits in the server's own clone.
- **File store**: snapshots of other work, agent output and saved sources, kept out of the main database so that heavy output cannot slow it.
- **Workers** (the same Go program in worker mode): run on any machine Tyler controls. A worker claims a job, starts an agent in a container, gives it its tools, sends heartbeats, and passes its tool calls to the server.
- **Test runners**: containers with no outside network, on the server side. The deciding run never happens inside a worker.
- **TUI**: a client of the server, so closing it does not stop the run.
- **Web view**: the public site, run as a separate process that never talks to the server.

**Solutions never run beside anything they could cheat with.** The test driver and the solution run separately, only the driver can write the result, and a missing result is a failure. Expected answers are never readable by the solution. Linters and build tools also run in test runners, because they can execute code from the repository. The auditor runs code only through `run_in_sandbox`, never in its own container.

**Check settings come from the server.** Test setup and lint, type and build settings are laid over every snapshot. A snapshot that changes them is rejected.

### Agent tools

**Every agent interaction with the state machine, queue, piece tree and uses links is a tool call. No agent ever reads or edits a file that holds harness state.** No such file exists in its container, and it has no database access.

The worker program offers the tools over MCP. Each role gets only its own:

| Role | Tools |
|---|---|
| All | `get_piece`, `search_accepted`, `get_accepted`, `report_accepted`, `dispute` |
| Architect | `submit_proposal`, `submit_plan`, `submit_split`, `request_cleanup`, `pass_review` |
| QA | `submit_tests` |
| Breaker | `submit_wrong_answers`, `submit_fake` |
| Impl | `run_examples`, `submit_result`, `need_piece` |
| Auditor | `submit_plan_review`, `submit_tests`, `get_solution`, `run_in_sandbox`, `submit_verdict`, `submit_ruling` |
| Technical writer | `submit_description`, `report_mismatch` |

- **The server decides who is calling.** It gives each assignment a one-time token and looks up the piece, role, model and attempt from it. Nothing the worker or agent claims about these is believed.
- **Answers are filtered by role.** `get_piece` never shows impl the hidden tests, QA the plan's approach, or the writer impl's history. `get_solution` is refused until the auditor's blind tests are locked.
- **Tools request; the server decides.** Every call is checked against a schema, the role, the word limits and the current state. A rejected call returns a clear reason so the agent can correct it. Repeating the same call returns the same answer.
- **Only tool calls count.** Text saying "done" changes nothing. A run that ends without a submit call is a failed attempt.
- **The work itself is still files.** Impl edits code or documents normally in its own folder. `submit_result` takes a snapshot of that folder, and later edits have no effect on it.
- **Every call is logged** with the piece's state history.

**No shared notes.** A piece keeps its own history of failed attempts, which its next impl and architect can see. Knowledge passes between pieces only through accepted results.

### Agent adapters

One small interface: start with a prompt, a working folder and a set of tools, stream events, and report usage. Adapters: Claude Code, agy, Codex, and OpenRouter through an existing open-source agent such as OpenCode, so we do not write our own agent loop.

Adapters turn off instruction files, hooks, plugins and personal settings found in the repository or the machine. Existing files such as `CLAUDE.md` are used as input to the house rules instead, so every role works from the same rules.

The prompt, full output, exact model version, usage and reason for ending are kept for every agent run (starting value: 90 days).

**Main tables:** projects, runs, pieces, specs, plans, jobs, tests, results, uses, verdicts, doubts, transitions, landings, workers, models, usage.

### Deployment

The same program runs locally or in Kubernetes. Only the surroundings differ, and everything is set by environment variables.

| | Local | Kubernetes |
|---|---|---|
| Database | Postgres in Docker, started automatically | An existing Postgres, by connection string |
| Test runners | Docker containers | One short-lived Job per run, with no outside network |
| File store | A local folder | A persistent volume or S3-compatible storage |
| Operator access | TUI directly, or SSH | SSH |
| Public site | Off unless started | Its own pod behind an HTTPS ingress |

- **One active server.** A database lock makes sure only one copy runs the state machine, even during a rolling update. State is in Postgres, so a restarted pod resumes the run.
- **Models belong to workers.** A worker's own configuration file lists the agent tools and models on that machine, with each model's family and strength. The server learns them when the worker connects, and adjusts as workers come and go.
- **Workers connect out to the server**, never the other way round, so a machine at home can work for a server in a cluster. Each has its own token, can be limited to certain projects, and can be cancelled in the TUI. They speak HTTP and JSON; a worker says which models it can run, and the server picks. If another live worker could do the audit, the machine that built a piece does not audit it.
- **Subscription logins do not go into the cluster.** Workers using Claude Code or agy subscriptions run on the machines that hold those logins. Workers in the cluster use API keys, such as OpenRouter, from Secrets.
- **`balto doctor`** checks the database, containers, disk, keys, workers and every model they offer, and says how to fix what it finds. It also proves that test runners really have no outside network; if they do, no work runs.
- **`balto backup`** saves the database, file store and git clone together. After a restore, old job tokens are refused, and trunk commits the database does not know are treated as outside commits.
- **Upgrades** take a backup first. Workers on a different version get no new work.
- **Clean-up** removes old containers, images and working copies. Specs, tests, accepted results, verdicts and state history are always kept.

## 12. Limits

Set per run, per project, per login and for the whole harness; the strictest one applies: money (API models), agent runs (subscriptions do not bill per call), wall-clock time, and number of concurrent agents. Each can cover a run, a day or a month, so part of a subscription can be kept for Tyler's own use.

New runs start with limits taken from the harness settings, never unlimited by accident. A warning appears at 80%. At a limit, the run pauses cleanly and can resume. Part of each project's limit (starting value: 15%) is kept back for fixing and rechecking accepted work. When a subscription hits its quota, its work moves to another model the project allows, or waits.

## 13. Interfaces

The TUI controls the swarm. The web view only watches it. Anything private is seen only in the TUI. The web view is the public site: it shows only what has been approved for publishing, and may run slightly behind.

### TUI

**Before any TUI work, read `design-skills/tui-design/SKILL.md` and follow it.** It is a pinned copy of https://github.com/diegomarino/tui-design (commit bc81639). It is deliberately not installed as a skill; it applies to this project only. Follow its Design branch first (three concepts, then mockups of every screen in each state and size), and write TUI code only after Tyler has approved the mockups. The TUI is built in Go with Bubble Tea v2.

1. **Projects**: the opening screen. Every project, hidden ones included, with its state, what it needs from Tyler, and whether the public can see it. Create, pause, archive and change settings here.
2. **Start a run**: enter a goal, or send one from a file with `ssh host run <project> < goal.md`. The proposal shows Tyler's own words beside the numbered requirements taken from them, with anything unmatched highlighted; what the architect assumed or found unclear; the top-level pieces and how each will be checked; the house rules; and the limits. Approve, edit, or send it back with comments. `--yes` skips approval, but a fresh auditor must agree that the requirements cover the goal. Lower levels are planned later without asking.
3. **Tree**: every piece with its state, collapsible, with counts per branch, search and filters.
4. **Piece**: spec, plan, attempts, test results, audit, description, state history, and what it uses and is used by. Report a problem with an accepted piece here.
5. **Agents**: who is working on what, on which model and machine, with live output. Can show one project or all.
6. **Needs you**: everything that cannot continue without Tyler, across all projects: plans to approve, stuck pieces, goal changes, limits reached, expired logins, failed pushes, no worker or model able to do a job, and no trusted auditor. Each entry says what is blocked, since when, and what can be done. If `BALTO_NOTIFY_URL` is set, the server also sends a short message such as "2 items need you", with no names or content.
7. **Health**: queue lengths, whether the recheck backlog is growing, spend against limits, cost per accepted piece by model, revocations, and auditor results.
8. **Workers and models**: each worker's status, token and projects, and the models it offers, with their family, strength and audit record. Models are set up in the worker's own configuration, not here.

When a run finishes, the server writes a **report**: each requirement and how it was checked, what was delivered and where, known limits, assumptions, and cost. `report` and `export` print the report and the output, so they work over SSH too. If something is revoked later, the report says so.

Agent text is stripped of control characters before it is shown, so it cannot affect Tyler's terminal.

Navigation is arrow-key driven. The same actions exist as plain commands for scripting.

### TUI over SSH

`ssh` to the server opens the TUI directly. There is nothing to install on the connecting machine. The server program speaks SSH itself, using Charm's Wish v2 library; it does not run `sshd`.

- **Keys only, and only post-quantum ones.** Passwords are refused.
- **Post-quantum throughout, with no fallback:**
  - User keys and the host key must be `ssh-mldsa44-ed25519`, a hybrid of ML-DSA-44 and Ed25519. An attacker has to break both. Create one with `ssh-keygen -t mldsa44-ed25519`.
  - The key exchange must be `mlkem768x25519-sha256`, also a hybrid.
  - The server refuses to start SSH if either environment variable below holds any other type of key.
  - This needs OpenSSH 10.6 or newer on the connecting machine, and Go 1.27 with `golang.org/x/crypto` v0.60 or newer in the build (newer than Wish v2.0.6 asks for by default). Tested on 2026-12-16 with Wish v2.0.6 and x/crypto v0.62: a hybrid key connects; an Ed25519 key and a classical key exchange are both refused.
- **No shell, ever.** A session gets the TUI, or one of the harness's own commands (`ssh host status`). Anything else is refused, and so is file transfer.
- **Configured by environment variables**, so it works with Kubernetes Secrets:
  - `BALTO_SSH_AUTHORIZED_KEYS`: the public keys allowed to connect, one per line. If it is empty, SSH stays off.
  - `BALTO_SSH_HOST_KEY`: the server's own private key. It must stay the same across restarts, or every client warns that the server's identity changed. In Kubernetes the server refuses to start SSH without it; on a local machine one is generated and kept.
  - `BALTO_SSH_ADDRESS`: where to listen.
- **Each connection is its own TUI session.** Several can be open at once, and dropping one does not affect the run.
- **No port forwarding.**
- **Connections that have not logged in are limited** in number and time, so a flood cannot slow the swarm.
- **Editing happens inside the TUI.** It never opens an editor on the server, because that would be a way to get a shell.

### Web view (public, read-only)

For anyone to watch a published run from a browser, with no login: what the agents are doing now, and honest progress. There is no private web view.

**Before any web work, read and follow both skills.** They are pinned copies for this project only, not installed as skills:

1. `design-skills/dashboard-design/SKILL.md` (https://github.com/d7mtg/dashboard-design, commit c8ac077). Decides what the overview shows, how it is laid out, and which charts are used.
2. `design-skills/impeccable/SKILL.md` (https://github.com/pbakaus/impeccable, commit 637e3ad). Decides visual quality, in its Operate mode, and reviews the result with `critique`, `audit` and `harden`.

If they disagree about the overview, dashboard-design wins: clarity before style. Impeccable downloads a helper program and can send usage data, so run it with `IMPECCABLE_NO_TELEMETRY=1`. As with the TUI, Tyler approves mockups before any web code is written.

**Screens**

What each screen shows depends on the run's publish level, below.

1. **Projects**: the list of public projects.
2. **Overview** of one run, on one screen: progress by top-level piece, agents working now, and anything stuck or suspect.
3. **Tree**: the same tree as the TUI, zoomable for very large runs.
4. **Piece**: spec, plan, number of attempts, whether tests and audit passed, the accepted result, description and state history.
5. **Agent**: live output from one architect or impl agent, marked as work in progress, with its piece, role and model. Other roles show only that they are working.
6. **Activity**: a live feed of state changes in plain language, filterable by branch.

**Progress must be accurate**

- **Only accepted work counts as done.** Work being built, tested or audited is shown separately.
- **No overall percentage or finish time while parts of the tree are unplanned**, because the total is not known yet. Show counts of accepted and known pieces, and how many branches are not planned yet.
- **Progress can go backwards.** When work becomes challenged or suspect, the count drops and the view gives a reason from a fixed list, never the logged evidence. Causes that would hint at a hidden project or a planted fake read "routine recheck".
- **Stale data says so.** If the event stream drops, the page shows when it was last updated.

**Read-only by construction**

- The site offers only read endpoints, using a login that cannot write. Nothing on a page can start, stop, approve or change anything.
- Agent containers cannot reach it.
- The pages are built into the same Go program, so there is nothing extra to install.

**What gets published**

Publishing needs two switches, both set by Tyler and shown in the TUI:

1. **The project must be `public`.** New projects are `hidden`. Nothing about a hidden project is ever published, including its name, and its address gives the same "not found" page as one that does not exist. Making a project public asks for confirmation and lists what will become visible.
2. **Each run has its own level**, which can only narrow what the project allows:

| Level | The public sees |
|---|---|
| `private` (default) | Nothing, not even that the run exists |
| `progress` | Piece titles, the tree, states, counts, and the activity feed |
| `full` | Also specs, plans, accepted results, descriptions, and live output from architect and impl agents |

- **Never public at any level:** hidden and auditor tests, which would let a solution be written to fit them; output from QA, breaker and auditor agents; planted fakes; prompts; evidence; machine names; account details; spend; and any totals that would hint at hidden projects.
- **Kept apart from the server.** It runs as its own process (its own pod in Kubernetes) with no keys, no SSH, and no route to the server. Breaking into it gives an attacker nothing beyond what is already public.
- **It has its own small database.** The server copies in only rows that are approved for publishing, so a bug in a page cannot leak anything else. Public addresses use random identifiers, so they reveal no totals.
- **Agent text is shown as plain text or strictly filtered Markdown**, with no raw HTML, scripts or remote images.
- **Live output is filtered for secrets** and delayed (starting value: 60 seconds), so a run can be set back to `private` before a mistake appears. Filters miss things, so `full` is only for work that is meant to be public.
- **Hiding a project or lowering a level takes effect at once**, caches included. It cannot recall what someone has already copied.
- **Built for strangers' traffic.** Pages are cached, requests are rate limited, and live updates are sent from one shared feed, so heavy traffic never slows the swarm.

## 14. Safety

- Agents run in containers with only their piece's working copy and a new, empty home folder, destroyed afterwards. Past sessions and other projects are never in reach.
- Network access goes only through an allowlist. Web tools run by the model provider are turned off, because they bypass it.
- Model logins are held by the worker program outside the container wherever the tool allows it. A tool that needs its login inside is marked as less safe in the Workers and models screen.
- Agent output and fetched pages are treated as data, never as instructions to the harness.
- Subscription logins stay on the machine that owns them and are never sent to the server.
- SSH gives access to the TUI and nothing else: keys only, no shell, no file transfer and no port forwarding.
- The public site is the only part meant to face the internet without a key. It cannot write, cannot reach the server, and can read only data already approved for publishing.
- **Every network connection uses post-quantum key exchange**: SSH, workers to the server, and the server to Postgres and file storage where the other side supports it. Our own connections refuse anything weaker; outside services such as git hosts and model providers use it where they support it. The public site offers it but still accepts older browsers, since nothing on it is secret.
- **Algorithms are configuration, not code**, so a weakened one can be replaced quickly. Hybrids are preferred over post-quantum algorithms alone.
- Keys, tokens and connection strings come from environment variables or Secrets and are never logged or shown to agents.

## 15. Testing the harness

Every state transition is tested with scripted fake agents, at no model cost. Cases include:

- crashes at every step, including halfway through a landing
- expired leases, late output from a worker presumed dead, hung agents and tests, and a piece that kills its worker
- a challenge that is confirmed, one that is not, and a second doubt arriving during a recheck
- a challenge arriving while a dependent piece is in each working state
- a recheck that reaches the run's goal through several levels, one that stops early, and one where the random sample finds a fault beyond the stopping point
- long random sequences of results, reports and lost workers, checking after each step that nothing accepted rests on anything unaccepted
- agents that always fail, which must reach "Needs you" in a limited number of steps
- dependency loops formed while building, and a parent broken down again
- two pieces changing the same file, an interface change, and an outside commit that breaks an accepted piece
- tool calls that are malformed, out of turn, over a word limit or outside the agent's role
- solutions that try to read the tests or fake a result
- anything from a hidden project reaching the public site or another project
- a full disk or lost database connection

**Later, out of interest:** run a set of goals with known answers through a single agent, agy's `/teamwork` and this harness, with cheap and strong impl models, and compare wrong results presented as good, quality, cost and time. This is for learning, and nothing waits for it.

## 16. Build order

1. **State machine and queue** with fake agents and plain commands. Includes projects, runs, splitting, dependencies, challenges, rechecks and the worker protocol. Test runs, behaviour comparison and link finding are scripted too. Planted fakes, money limits and the merge queue wait for stage 2.
2. **Real agents**: Claude Code and agy, with the code profile, build environments and the merge queue, on single pieces and then small trees. Includes a plain `watch` command showing live activity and the tree.
3. **TUI**, locally and over SSH.
4. **Web view**: the public site.
5. **Scale**: Kubernetes, several machines, Codex and OpenRouter.
6. **More profiles**: research and writing. The state machine supports them from stage 1.

## 17. Not included

Workers on strangers' machines, controlling the swarm from the web, and training models.

## 18. Known risks

- **A wrong top-level spec** makes the whole swarm accurately solve the wrong problem. Hence the one approval at the start, and judging the goal against Tyler's original words.
- **Shared blind spots**: if all models misread a requirement the same way, every role can agree and be wrong. This is likelier when only one family is connected.
- **Cost per piece** is high: eight agent runs even when nothing fails (design, plan review, QA, breaker, impl, audit, description, description check). Pieces that are too small are wasteful.
- **Rechecks can still be large.** A fault that really changes how something widely used behaves means auditing most of what uses it. If faults are found faster than rechecks finish, new work slows to a stop, because accuracy comes first. The Health screen shows whether the backlog is growing.
- **Stopping early is a judgement, not a proof.** Comparing behaviour can miss a difference. Random full rechecks beyond the stopping point measure how often.
- **The goal is downstream of every piece**, so it can stay accepted only once challenges become rare.
- **Cheap impl models are a bet.** More attempts also mean more chances to pass by luck, which puts more weight on QA and the auditor.
- **Link finders miss things**, such as calls by name or through configuration. Running the whole test suite after a revocation catches some of these, not all.
- **Injected text can still fool a model.** Structured verdicts, fresh runs and different families reduce this but do not remove it.
- **On a single machine**, whoever controls that machine can forge any verdict made on it.
- **Headless agent tools change.** The agy and Claude Code adapters have not been tested yet.
