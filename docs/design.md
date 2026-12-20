# Balto: design spec

Date: 2026-12-16. Status: design, for Tyler's review. No code exists yet.
Balto is an autonomous agent swarm harness, named after the sled dog of the 1925 serum run.
Numbers marked "starting value" are guesses to be tuned.

This is the part to read and approve. Build detail (tool lists, screens, deployment, merge queue rules, test cases) is in [build-reference.md](build-reference.md), as R1 to R10. If the two ever disagree, this file wins.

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
- **Uses link**: a record that one result relied on another. It says whether the result *refers to* the other or *contains* a copy of it (R1).

## 4. Roles

| Role | Does | Must not | Starting model |
|---|---|---|---|
| Planner | Talks an idea through with Tyler until the spec is solid, and keeps the spec up to date as they talk | End the conversation, sign off, or start the build | Strong |
| Business analyst | When a project is changed, compares the signed-off spec with what is done and in progress. Lists the features to add, change or remove, what stays, and which work in progress is affected | Change the spec, or decide how anything is built | Strong |
| Architect | For every piece, either splits it (child specs and the interfaces between them) or plans it. Reviews combined work as a whole | Approve results | Strong |
| QA | Writes tests from the spec and interface | See the plan's approach or the solution | Strong |
| Breaker | Writes deliberately wrong answers to prove the tests work, and the fakes that test the auditor. For code, it makes small breaking changes to the finished work | See the tests it is trying to fool, or tell the auditor anything | Strong |
| Impl | Builds from the plan, also when it finishes a piece whose children are done | See hidden tests, edit any test or check setting, decide to split, or describe its own work for others | Strong |
| Auditor | Reads each new spec cold for gaps, and checks the analyst's list. Reviews plans. Checks that tests ask only for what the spec says. Audits results with its own tests, first blind and then aimed at the solution. Judges what code cannot test. Confirms challenges. Settles disputes | Edit QA's tests or the solution. See the solution or QA's tests before its blind tests are locked | Strong |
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

**Choosing models.** Where there is a choice, strong models do the work and the checking. Cheap ones write descriptions and gather information. After two failed attempts, impl moves to a different model. The harness records cost per accepted piece, and how often audits fail, for each model and role. Those numbers decide the assignments over time.

## 5. State machine and queue

### Working on a piece

| State | Waiting for | Next |
|---|---|---|
| Designing | Architect, then a plan review | Building. Waiting on children, if split. Designing again, if the review fails |
| Waiting on children | Every current child to be accepted | Designing, to finish it from the code that is now there. Also if a child shows the split is wrong or incomplete |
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

Reasons a piece becomes **Suspect**: something it uses was challenged, revoked or replaced; a test that approved it had a hole; the auditor that accepted it proved unreliable; its spec changed; or an outside commit changed it. It waits until everything it uses is accepted again, and is then rechecked (section 9). The full table is in R2.

A piece in either state cannot be used, published, deployed or counted as done. Section 9 covers the details.

**Two events at once.** Only one transaction changes anything at a time, so accepting a piece and challenging a result never overlap. A piece is accepted only if every result it uses, and every child, is accepted at that same moment.

Every transition is logged with its reason and evidence. That log explains why any piece was accepted, and lets a run resume after a crash.

### From an idea to a run

Work starts with a conversation, not a prompt that Balto interprets alone. The planner works out *what Tyler wants*, the business analyst *what that means for what already exists*, and the architect *how to build it*.

**A new project**

1. **Tyler brings a rough idea, and the planner talks it through.** It asks, suggests options, points out gaps and contradictions, and says when something will not work. There is no limit on rounds.
2. **The spec grows as they talk.** Tyler can see it at any time and change any part of it.
3. **Tyler decides when it is solid.** The planner can say that it looks ready, but cannot end the conversation or start the build.
4. **A fresh auditor reads the spec cold**, looking for anything unclear, missing or untestable. What it finds goes back into the conversation.
5. **Tyler signs off.** The architect takes over, and the swarm works on its own from there.

**A spec handed over in advance needs nobody.** With a written spec and `--yes`, Tyler has signed off before the auditor reads it. The planner then answers everything the auditor finds by itself, from the code, and writes each choice Tyler might have made differently into the spec as an assumption. The two go back and forth alone until nothing is found, and the build starts. Tyler is asked only if the spec contradicts itself or cannot be built, or after three readings that still found something.

A conversation can stop and continue days later. All of it is kept, so that the finished goal can be judged against what Tyler said.

**A change to a finished or in-progress project**

1. The same conversation, until Tyler signs off on a spec for the change. Work in progress carries on meanwhile.
2. **The business analyst** compares that spec with what is done and what is being built, and lists the features to add, change or remove.
3. **A fresh auditor** checks that the list covers the whole spec and breaks nothing that was meant to stay.
4. **The list goes to the swarm**, starting with the architect. Only the work that the change affects is stopped.

The analyst does not ask Tyler, with one exception. If the change would throw away finished work, or clashes with something Tyler asked for earlier, it goes back into the conversation first.

### Runs

A run is **planning**, **active**, **paused**, **finished** or **cancelled**. Pause gives out no new work and lets current agents finish; stop now ends them too. Cancelling keeps accepted results.

**Repairs outlive the run.** Fixing and rechecking accepted work goes on while the run that made it is paused or finished, and stops only when the project is paused. Work from a cancelled run is repaired only if something still uses it. A finished run whose goal comes into doubt is shown as "finished, goal in doubt".

### Queue

- **Workers claim jobs, not pieces.** A job is one piece and one duty of a role, such as "QA for piece 12", so QA, breaker and impl can work on one piece at once.
- **Dependencies decide what is ready; weight decides what is next.** Weight can never let a blocked job run.
- **Weight**, in order: judging challenges, fixes for revoked results, rechecks, audits and rulings, then everything else. Within each, work that unblocks the most comes first.
- **All projects share one queue.** Each has a priority, and every active project gets a minimum share of the agents.

**If a worker disappears, its jobs go back in the queue.** Each worker sends one heartbeat. After 2 minutes of silence (starting value), its jobs are released, and anything it sends later for them is refused. Outages do not use up an attempt. Details of the queue and leases are in R2.

## 6. The loop for one piece

1. **Design.** The architect plans the piece, or splits it. **One strong agent plus the checks is the default.** A split must give its reason: the piece is too large for one agent to hold, or it has already failed as one piece. An auditor reviews it: does it match the spec, is every requirement checkable, and is the interface small and clear? A split must include a table showing which child, or the combining step, meets each parent requirement. The server rejects one with gaps.
2. **Build and test separately.**
   - **QA** writes *example* tests first, which go to impl straight away. It then writes *hidden* tests.
   - **Breaker** writes wrong answers from the spec and interface: at least one for each requirement, breaking only that requirement. **For code it works later**: once the solution passes its tests, it makes one small change for each requirement that breaks it, and the tests must catch every one.
   - **For code, the plan includes empty versions** of the new functions, which compile but do nothing. So QA can write tests that compile before the feature exists, and those tests must fail on the empty version.
   - **Impl** builds from the plan. It is told that it will not see all the tests and must handle edge cases itself.
   When a piece returns to Building, only the roles whose work must change run again.
3. **Test the tests.** Together, the tests must reject an empty answer and every wrong answer, and each test must give the same result when repeated. If they do not, QA fixes the tests or disputes the wrong answer. A test that something must *stay* true need not reject an empty answer. The server keeps a table of requirements against tests, and nothing can be accepted while a requirement has no check.

   **Check the tests against the spec.** Tests written from a spec often demand things it never said, and would reject good work. So before any test can reject a result, a fresh auditor run reads the spec, interface and tests, but not the solution. It sets aside each test whose expected result the spec does not settle, and QA replaces it. The auditor's own tests in step 5 are checked the same way, by another run.
4. **Run.** The server runs the quick check, the examples and the hidden tests. The project's other tests wait for landing. For automatic checks and examples, impl gets the full output. For a hidden test it gets only the requirement and the kind of failure: wrong answer, crash or too slow. Repeat until all pass.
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

When all children are accepted, the architect plans what is left, from the code that is really there: it finishes the piece, or splits off more, up to 3 rounds (starting value). The combined result goes through the whole loop against the parent's own tests, which QA writes from the parent spec. Accepted children never imply an accepted parent. During the audit, the architect reviews the whole and can order a cleanup, which becomes another child. After two rounds (starting value), a further cleanup must name the rule it enforces.

The run's goal is always judged against what Tyler said in the planning conversation, not only the requirements taken from it.

### Requirements that code cannot test

Two separate auditor runs, as independent as the available models allow, judge them against a written rubric. Both must pass it. Impl sees the rubric, and on failure sees the line, the passage and the reason, since there is no hidden case to protect. Anything taken from a source must quote it. The server saves a copy of the source and checks that the quote is in it.

## 7. Getting unstuck

Impl gets a limited number of failed attempts (starting value: 5, moving to a different model after 2). If the same hidden test fails twice, a fresh auditor rules on that test before impl tries again. Every other role gets 3. Counts are kept per piece and role, and start again after each step below, each new plan and each revoked result. Then, in order:

1. A fresh auditor decides what is at fault: impl, a test, the plan, the spec, or an accepted piece this one uses. Any role can ask for this early by raising a dispute. Losing a dispute counts as a failed attempt.
2. **Impl at fault:** a fresh impl on a different model, given the history of what failed.
3. **Test at fault:** the ruling must quote the spec sentence the test contradicts. QA fixes it. If the test let wrong work through, everything it approved becomes suspect. If it was only too strict, nothing does.
4. **Plan at fault:** the architect writes a new plan, which may split the piece.
5. **Spec at fault:** the parent's architect revises it, and the split review is repeated. Tests for changed requirements are retired and rewritten. A dropped requirement must be given to another piece. Work based on the old version goes back to Designing, or becomes suspect if accepted.
6. **An accepted piece at fault:** it is challenged (section 9), and this piece parks until that is settled.
7. **The parent is broken down a different way.** The new split names the children it keeps. Unaccepted children it does not name are withdrawn; accepted ones stay accepted but are no longer its children. This counts as a step on the parent's own list, so repeated failure climbs to the goal, and then to Tyler.
8. **Last resort:** the piece is marked stuck and appears in the TUI with a summary of what was tried. Tyler can add guidance and retry, edit the spec, choose another model, ask for a different split, or cancel it. Unrelated work continues.

**This cannot loop.** When attempts run out, the ruling may pick only a step below the last one used. If the fault it finds is higher up the list, it goes to step 7. Rulings on early disputes are carried out as ruled and do not move the piece down.

The swarm also stops for Tyler if the spec Tyler signed off would have to change. Changes to how the work is split do not stop the run, but are shown in the TUI.

**Splitting.** A child spec must cover strictly less than its parent. Splits go no deeper than 12 (starting value).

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

**Tyler sets nothing up.** In a repository, `balto` starts whatever is not running, makes the folder a project, and opens the screen. Balto writes no file there, and knows no programming language.

An agent works out how the project is built and tested: its tools, a quick check, how to run one test, and how to run them all. The server proves this before anything relies on it. It builds the environment and runs every test on the newest commit, which must pass, and one test written to fail, which must fail. Balto keeps what was found, and works it out again when it stops being true. If the newest commit fails its own tests, Balto says so and asks Tyler, instead of blaming the work. The plan is in [plans/any-project.md](plans/any-project.md).

**Code is checked before anything trusts it.** A project is trusted up to a commit. When it is adopted, and whenever its trunk has commits that did not come from Balto, the first step of its setup is an agent that reads the code, with nothing but tools to read and a tool to hand in. It looks for prompt injection aimed at agents, for build or test steps that reach the network, read credentials or write outside the project, and for anything else that makes it unsafe to work on unattended. Until it is done, nothing of the project is run, and no other agent reads it. If it finds nothing, the project is trusted at that commit, and a recipe it already has is kept. If it finds anything, all work on the project stops, and the concerns go to Tyler. Only Tyler clears them, by trusting the project all the same, or by dropping the work. What Balto lands on a trusted commit is trusted too, so code that Balto's own agents wrote never needs the check.

### Dependencies

- A piece can use only **accepted** results, through their published description and interface. A parent combining its children gets their full content.
- **The server works out what was really used**, from imports and the build graph for code, and citations for other work. No method is perfect, so after any revocation the whole project test suite is run as well.
- **Using something not accepted is refused**, and so is reaching into another piece's internals.
- The architect declares which pieces need which. A link that would form a loop is refused.
- If impl needs something not yet accepted, its piece is parked.

### Trunk-based development

Code projects use one trunk. Pieces land on it continuously, with no long-lived branches and no human merge step.

- **Every piece starts from the latest trunk**, in its own short-lived working copy.
- **Only the server lands code.** Agents have no push access. Hidden and auditor tests never land.
- **A merge queue keeps trunk working.** Each piece is brought up to date with trunk, and only then are all of the project's tests run on it. Pieces land one at a time, in the order they were ready, and one that fails goes back to its builder with what failed. Checking them in batches comes later.
- **Interface changes land beside the old version**, which is removed when nothing uses it.
- **Wrong code is fixed forward**, at the top of the queue. If nothing uses it, it is reverted at once. If it cannot be fixed, the revert becomes a piece of its own.
- **`last-good` marks the newest trunk commit where everything is accepted.** Deployments use it, not the tip of trunk.
- **Commits from outside the harness are allowed.** Each is checked for safety before anything runs on it, then tested and audited like any other piece, and accepted pieces it changes become suspect. The harness never silently undoes Tyler's change.
- **The harness does not sign its commits**, and they carry no AI attribution.

The full landing rules are in R4.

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
4. **When pieces are combined**: the architect reviews the whole for duplication and clashing styles, and can order a cleanup (section 6).

**House rules** are one file per project, given to the architect, impl and auditor. For an existing codebase, the architect drafts it from the code and Tyler sees it before signing off.

**Profiles** hold the automatic checks and rubric for a kind of work. Code comes first; research and writing follow.

**For code**, comments are only for what the code cannot say, and a wrong comment or misleading name is a defect. Agents cannot change files that give orders to other tools, such as agent instructions, hooks and CI workflows. New dependencies must be in the reviewed plan, pinned, and at least 14 days old (starting value). The full rules are in R5.

## 11. Architecture

- **Server** (Go): the state machine, queue, leases, limits and test runs. It is the only thing that can change a piece's state.
- **SQLite**: all state, plus specs, plans, tests, descriptions and verdicts, in one file in the server's data folder. Only `internal/store` reads or writes it. One transaction writes at a time; reads go on beside it.
- **Git**: code snapshots, as commits in the server's own clone.
- **File store**: snapshots of other work, agent output and saved sources, kept out of the main database so that heavy output cannot slow it.
- **Workers** (the same Go program in worker mode): run on any machine Tyler controls. A worker claims a job, starts an agent in a container, gives it its tools, sends heartbeats, and passes its tool calls to the server.
- **Test runners**: containers with no outside network, on the server side. The deciding run never happens inside a worker.
- **TUI**: a client of the server, so closing it does not stop the run.
- **Web view**: the public site, run as a separate process that never talks to the server.

**Solutions never run beside anything they could cheat with.** The test driver runs separately, only it can write the result, and a solution can never read the expected answers (R2).

**Check settings come from the server.** A snapshot that changes them is rejected.

### Agent tools

**Every agent interaction with the state machine, queue, piece tree and uses links is a tool call. No agent ever reads or edits a file that holds harness state.** No such file exists in its container, and it has no database access.

Each role gets only its own tools, and answers are filtered by role: impl can never fetch the hidden tests, for example. The server works out who is calling from the job's token, checks every call, and decides what happens. The work itself is still ordinary files in the agent's own folder. There are no shared notes; knowledge passes between pieces only through accepted results. The tool list is in R3.

### Agent adapters

Claude Code, agy, Codex, and OpenRouter through an existing open-source agent such as OpenCode, so we do not write our own agent loop. Adapters turn off instruction files, hooks, plugins and personal settings, so every role works from the same house rules. **The agent program runs outside the container, with its own tools switched off.** It can use only the tools Balto gives it, and those work inside a container with no internet. Details are in R6.

### Deployment

The same program runs as the server or as a worker, set up by environment variables, with no configuration files. One server is active at a time: a lock on its data folder refuses a second one. All its state is in that folder, so a restart resumes the run. Workers connect out to the server, so other machines can work for it. Subscription logins stay on the machines that hold them. Details are in R9.

## 12. Limits

Set per run, per project, per login and for the whole harness; the strictest one applies: money (API models), agent runs (subscriptions do not bill per call), wall-clock time, and number of concurrent agents. Each can cover a run, a day or a month, so part of a subscription can be kept for Tyler's own use.

New runs start with limits taken from the harness settings. At a limit, the run pauses cleanly and can resume. Part of each project's limit (starting value: 15%) is kept back for fixing and rechecking accepted work. Details are in R2.

## 13. Interfaces

The TUI controls the swarm. The web view only watches it. Anything private is seen only in the TUI. The web view is the public site: it shows only what has been approved for publishing, and may run slightly behind.

### TUI

The main way to use Balto, built in Go with Bubble Tea v2. Tyler approves mockups before any TUI code is written. Its screens are Projects, Start a run, Tree, Piece, Agents, Needs you, Health, and Workers and models. Each finished run gets a report: how each requirement was checked, what was delivered, known limits, assumptions and cost. Every action also exists as a plain command. The screens are described in R7.

The main screen is about the whole swarm, not one piece: a desk for each role with the work at it and waiting for it, the queue, what needs Tyler, and how much of the plan is used. The swarm should mostly run unattended, so its first line says whether anything needs Tyler. Desks, pieces and conversations open from there.

### TUI over SSH

`ssh` to the server opens the TUI directly, with nothing to install. Keys only, and only post-quantum hybrids, with no fallback; this needs OpenSSH 10.6 or newer on the connecting machine. A session gets the TUI or one of Balto's own commands: no shell, file transfer or port forwarding. Keys come from environment variables. Details are in R7.

### Web view (public, read-only)

For anyone to watch a published run from a browser, with no login: what the agents are doing now, and honest progress. There is no private web view.

It shows progress, the tree, each piece, live agent output and an activity feed. Tyler approves mockups before any web code is written.

**Progress must be accurate.** Only accepted work counts as done. There is no overall percentage while parts of the tree are unplanned. Progress can go backwards, and the page says why.

**Publishing needs two switches**, both set by Tyler in the TUI. The project must be `public`; new ones are `hidden`, and nothing about a hidden project is ever published. Each run then has its own level:

| Level | The public sees |
|---|---|
| `private` (default) | Nothing, not even that the run exists |
| `progress` | Piece titles, the tree, states, counts, and the activity feed |
| `full` | Also specs, plans, accepted results, descriptions, and live output from architect and impl agents |

- **Never public at any level:** hidden and auditor tests, which would let a solution be written to fit them; output from QA, breaker and auditor agents; planted fakes; prompts; evidence; machine names; account details; spend; and any totals that would hint at hidden projects.

The site is a separate process with its own small database, holding only rows approved for publishing. It has no keys and no route to the server. The skills to follow, screens and publishing rules are in R8.

## 14. Safety

- Agents run in containers with only their piece's working copy and a new, empty home folder, destroyed afterwards. Past sessions and other projects are never in reach.
- Network access goes only through an allowlist. Web tools run by the model provider are turned off, because they bypass it.
- Model logins are held by the worker program outside the container wherever the tool allows it. A tool that needs its login inside is marked as less safe in the Workers and models screen.
- Agent output and fetched pages are treated as data, never as instructions to the harness.
- A project's code is checked for prompt injection and unsafe build or test steps before any agent reads it or anything of it runs, and again after every commit that did not come from Balto (section 8). Concerns stop the project until Tyler clears them.
- **Every network connection uses post-quantum key exchange** where the other side supports it, and our own connections refuse anything weaker (R9).
- Keys, tokens and connection strings come from environment variables or Secrets and are never logged or shown to agents.

## 15. Testing the harness

Every state transition is tested with scripted fake agents, at no model cost. That includes crashes at every step, lost workers, challenges arriving at the worst moment, and long random sequences that check nothing accepted ever rests on something unaccepted. The full list of cases is in R10.

## 16. Build order

1. **State machine and queue** with fake agents and plain commands, in three parts, each tested before the next:
   - **1a. One piece, start to finish**: database, states, queue, workers and leases.
   - **1b. Many pieces**: planning with Tyler, adding features and changing unfinished work, splitting, combining, dependencies, parking and getting unstuck.
   - **1c. When accepted work is wrong**: challenges, suspects, revoking and rechecks. Also changing finished work, which needs them.

   **Stage 2a comes before the rest of 1b** ([plans/stage-2a.md](plans/stage-2a.md)): just enough of stage 2 for Balto to work on its own code. Balto then builds the rest of 1b, and what follows, itself.

   Test runs, behaviour comparison and link finding are scripted too. Planted fakes, money limits and the merge queue wait for stage 2.
2. **Real agents**: Claude Code, agy, Codex and OpenRouter, including a real planner, and an analyst that can read a codebase Balto did not build. Adds the code profile, build environments and the merge queue. First on single pieces, then small trees. The local TUI was built first, so that Balto can be watched and given work: the main screen, a desk, a piece, and planning.
3. **The rest of the TUI**: the tree, health, and access over SSH.
4. **Web view**: the public site.
5. **Several machines of workers**: workers on other machines, over encrypted connections, all for the one server.
6. **More profiles**: research and writing. The state machine supports them from stage 1.

## 17. Not included

Workers on strangers' machines, controlling the swarm from the web, and training models.

## 18. Known risks

- **A wrong top-level spec** makes the whole swarm accurately solve the wrong problem. Hence the planning conversation, Tyler's sign-off, and judging the goal against what Tyler said.
- **Shared blind spots**: if all models misread a requirement the same way, every role can agree and be wrong. This is likelier when only one family is connected.
- **Cost per piece** is high: ten agent runs even when nothing fails (design, plan review, QA, test check, breaker, impl, audit, check of the audit's tests, description, description check). Pieces that are too small are wasteful.
- **Rechecks can still be large.** A fault that really changes how something widely used behaves means auditing most of what uses it. If faults are found faster than rechecks finish, new work slows to a stop, because accuracy comes first. The Health screen shows whether the backlog is growing.
- **Stopping early is a judgement, not a proof.** Comparing behaviour can miss a difference. Random full rechecks beyond the stopping point measure how often.
- **The goal is downstream of every piece**, so it can stay accepted only once challenges become rare.
- **The method is not proven.** Research supports the checking, but supports splitting work between agents only when it is large and hard ([evidence.md](evidence.md)).
- **More attempts mean more chances to pass by luck**, which puts more weight on QA and the auditor.
- **Link finders miss things**, such as calls by name or through configuration. Running the whole test suite after a revocation catches some of these, not all.
- **Injected text can still fool a model.** Structured verdicts, fresh runs and different families reduce this but do not remove it. The check of a project's code is a model too, and can miss what it looks for, or be fooled by it.
- **On a single machine**, whoever controls that machine can forge any verdict made on it.
- **Headless agent tools change.** The agy and Claude Code adapters have not been tested yet.
