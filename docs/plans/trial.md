# Trial: do the checks beat one agent alone?

Status: waiting for Tyler's approval. Nothing has been run with a model yet.

## The question

When one strong agent says it is done, it is often wrong. Do Balto's checks catch that, without rejecting good work, and is it worth the cost? The answer decides what stage 1b builds.

## Why it can be cheap

DeepSWE is a public set of 113 coding tasks, each with a written spec, hidden tests and a correct answer. It also publishes thousands of recorded attempts by real agents, marked right or wrong. So "one agent alone" has already been run for us. Claude Opus 5 at medium effort got 74% of the 68 Python and Go tasks right, at $3.29 each. In the other 26%, it handed in wrong work.

Checked so far, on this machine:

- Ten recorded attempts and reference answers, on two tasks, were graded again. All ten matched the published result.
- If one model fails a task, the same model fails it again 65% of the time, and a model from another company 51% of the time. The plain failure rate is 31%. So a different family helps, but only partly.

## Part 0: pilot on 3 tasks

Run Part 1 on three tasks, to prove that the set-up works and to measure the real cost. Then stop and show Tyler the cost before going on.

## Part 1: do the checks tell right from wrong?

40 Python and Go tasks where recorded attempts by Claude Opus 5 include both right and wrong ones (44 qualify). For each task, take the reference answer, one right attempt and one wrong one.

| Agent run | Sees | For each task |
|---|---|---|
| QA and auditor each write tests | The spec and the original code | 2 |
| Check those tests against the spec | The spec and the tests | 2 |
| Auditor reviews an attempt and runs it | The spec, the code and the attempt | 2, one right and one wrong |

Measured for the tests before their check, the tests after it, the review alone, and all together:

- how much right work is rejected
- how much wrong work is caught

**Go on to Part 2 if**, all together, at most 10% of right work is rejected and at least half of the wrong work is caught. Otherwise stop, and rethink the checks.

## Part 2: does the final result get better?

The same 40 tasks, each starting from one recorded attempt picked at random. Up to three repairs, then the real hidden tests decide.

| Arm | What happens |
|---|---|
| 1. Alone | Nothing. The recorded attempt stands |
| 2. Checks itself | The same model is told to check and fix its own work, with the same spending limit as arm 3 |
| 3. One checker | One independent auditor reviews it, and failures go back for repair |
| 4. Balto's checks | Checked tests from QA and the auditor, plus the review, and failures go back for repair |

Main score: **how often wrong work is called done.** Also: how many tasks end right, how many are never finished, and the cost.

**What the result means, decided in advance:**

- Arm 4 at least halves arm 1's wrong work called done, and beats arms 2 and 3: build 1b as designed.
- Arm 3 does about as well as arm 4: drop QA and the breaker, and keep one checker.
- Arm 2 does about as well as either: the checks are not worth it. Rethink before 1b.

## Cost

A guess until the pilot measures it. It assumes that writing tests or reviewing costs 70% of a full build ($3.29), a repair 50%, and checking tests 15%, and that 40% of attempts need repair. It could be off by a factor of two.

| | Agent runs | At API prices |
|---|---:|---:|
| Part 0 | 18 | $30 |
| Part 1 | 240 | $410 |
| Part 2 | about 270 | $570 |

On the Claude and Codex subscriptions there is no extra bill, but it uses their limits, and the pilot will show how much. A cheap model such as GLM-5.3-Flash would cost about $150 for everything, but would say less about the models Balto will use.

## Rules

- Agents run in containers without internet access, apart from the model itself. They never see the hidden tests, the reference answer, or whether an attempt was right.
- The tasks, attempts and prompts are picked and committed before the first run.
- Checkers come from a different family than Claude where possible.
- Every run is kept, including failed ones. Results are reported whichever way they go.
- The benchmark's own files are not committed to this repo.

## What it cannot show

- Whether splitting work helps. These tasks are each one piece, of about 600 lines. That needs 1b, and larger work.
- Small differences. With 40 tasks, only a gap of about 20 points or more can be trusted.
- The breaker, the technical writer, and rechecks after a revocation.
