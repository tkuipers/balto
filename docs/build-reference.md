# Balto: build reference

Detail for whoever builds Balto. The design itself is in [design.md](design.md); read that first. If the two ever disagree, design.md wins.

"Section 5" always means a section of design.md. Parts of this file are numbered R1 to R10. Numbers marked "starting value" are guesses to be tuned.

| Stage (section 16) | Needs |
|---|---|
| 1. State machine and queue | R1, R2, R3, R10, Dependencies in R4, and the main tables in R6 |
| 2. Real agents | R4, R5, R6 |
| 3. TUI | R7 |
| 4. Web view | R8 |
| 5. Scale | R9 |

The worker protocol, `balto doctor` and backups are in R9, but are needed as soon as there is something to use them on.

## R1. Terms

- **Uses link**: a record that one result relied on another, and whether it *refers to* it or *contains* a copy of it. Links are recorded each time a result is checked, and those from its latest passed check are the ones that count. A parent refers to a child whose work stays in its own place, such as code on trunk, and contains one whose text was copied in. If unsure, it counts as a copy.
- **Job**: one piece and one duty of a role, such as "QA for piece 12" or "plan review for piece 12". Jobs are what workers claim.
- **Model family**: a label on each model in a worker's configuration, such as Claude or Gemini. It is used to prefer a different family for checking work.
- **Profile**: the quality rules for a kind of work, such as code, research or writing (section 10).

## R2. State machine and queue

### Accepted, Challenged and Suspect

| State | How it gets there | Waiting for | Next |
|---|---|---|---|
| Accepted | Passed the whole loop | Nothing | Challenged or Suspect |
| Challenged | An auditor, another agent or Tyler reports a fault in this result, with evidence | A second, fresh auditor to confirm it | Accepted, if the evidence fails. Otherwise the result is revoked, and the piece goes to Building, or to Designing if the plan or spec caused it |
| Suspect | Something it uses was challenged, revoked or replaced; a test that approved it had a hole; the auditor that accepted it proved unreliable; its spec changed; or an outside commit changed it | Everything it uses to be accepted again, then a recheck (section 9) | Accepted, when every reason is closed. Building, if the recheck fails or it contains a copy of something replaced; the old result is then revoked. Designing, if its spec, its split or an interface it uses has to change |

A suspect piece can also be challenged. If that challenge fails, it returns to Suspect while other reasons remain. If no auditor can finish a challenge or recheck, the piece stays as it is and appears under "Needs you".

### Runs

A run is **planning**, **active**, **paused**, **finished** or **cancelled**. Pause gives out no new work and lets current agents finish. Stop now ends them too, without using up attempts. Cancelling keeps accepted results, and asks whether landed code that nothing calls should stay or be reverted. While a run is planning, only the planner, the business analyst and the auditors who check them work on it.

### Queue

- **Workers claim jobs, not pieces**, so QA, breaker and impl can work on one piece at once. Claims use Postgres row locking (`FOR UPDATE SKIP LOCKED`), so two workers never get the same job.
- **The queue is not stored separately.** It is a query for jobs that are ready, highest weight first. State and queue cannot disagree.
- **Weight**, in order: judging challenges, fixes for revoked results, rechecks, audits and rulings, then everything else. Within each, work that unblocks the most comes first, and branches close to finished come before new ones. Waiting time adds weight within a kind of work, but never moves a job ahead of a more urgent kind. The counts behind weight are kept up to date as things change, not worked out at claim time.
- **Backpressure.** When tests or audits fall behind, the server starts less new building in that project. It never holds back a fix for a revoked result.

### Leases

Leases exist because machines crash, sleep and lose their network, not because workers are distrusted. Agents know nothing about them.

- **One heartbeat per worker**, listing the jobs it is running (starting value: every 15 seconds). Once listed, a job that goes missing from the list is released at once. After a period of silence (starting value: 2 minutes), all of that worker's jobs are released. Silence is not counted while the server itself is down.
- **Job tokens.** Each assignment gets a new random token. The server rejects every call carrying a token that was taken away, so a laptop that wakes up late cannot overwrite newer work. After a job ends normally, its token can only repeat calls already answered.
- **Time limits.** The worker stops any agent that runs past its limit. Test runs have their own lease, time, memory and disk limits.
- **Outages are not failures.** A job that ends because of a provider, login, network, disk or lost machine does not use up an attempt. It is retried with growing delays, then moved to another model if one is available. The exception is a piece that loses three workers: after that it counts, and the piece runs alone with tight limits.

### Test runs

**Solutions never run beside anything they could cheat with.** The test driver and the solution run separately, only the driver can write the result, and a missing result is a failure. Expected answers are never readable by the solution. Linters and build tools also run in test runners, because they can execute code from the repository. The auditor runs code only through `run_in_sandbox`, never in its own container.

**Check settings come from the server.** Test setup and lint, type and build settings are laid over every snapshot. A snapshot that changes them is rejected.

### Limits

New runs start with limits taken from the harness settings, never unlimited by accident. A warning appears at 80%. At a limit, the run pauses cleanly and can resume. Part of each project's limit (starting value: 15%) is kept back for fixing and rechecking accepted work. When a subscription hits its quota, its work moves to another model the project allows, or waits.

## R3. Agent tools

The worker program offers the tools over MCP. Each role gets only its own:

| Role | Tools |
|---|---|
| All | `get_piece`, `search_accepted`, `get_accepted`, `report_accepted`, `dispute` |
| Planner | `get_project`, `send_message`, `update_spec`, `say_ready` |
| Business analyst | `get_project`, `submit_changes` |
| Architect | `submit_plan`, `submit_split`, `request_cleanup`, `pass_review` |
| QA | `submit_tests` |
| Breaker | `submit_wrong_answers`, `submit_fake` |
| Impl | `run_examples`, `submit_result`, `need_piece` |
| Auditor | `submit_spec_check`, `submit_change_check`, `submit_test_check`, `submit_plan_review`, `submit_tests`, `get_solution`, `run_in_sandbox`, `submit_verdict`, `submit_ruling` |
| Technical writer | `submit_description`, `report_mismatch` |

**For files and commands**, inside the job's own container: `list_files`, `read_file` and `search` for everyone who works on code, `write_file` and `edit_file` for those who change it, and `run` for those and for auditors.

- **The server decides who is calling.** It gives each assignment a one-time token and looks up the piece, role, model and attempt from it. Nothing the worker or agent claims about these is believed.
- **Answers are filtered by role.** `get_piece` never shows impl the hidden tests, QA the plan's approach, or the writer impl's history. `get_solution` is refused until the auditor's blind tests are locked.
- **Tools request; the server decides.** Every call is checked against a schema, the role, the word limits and the current state. A rejected call returns a clear reason so the agent can correct it. Repeating the same call returns the same answer.
- **Only tool calls count.** Text saying "done" changes nothing. A run that ends without a submit call is a failed attempt.
- **The work itself is still files.** Impl edits code or documents normally in its own folder. `submit_result` takes a snapshot of that folder, and later edits have no effect on it.
- **Every call is logged** with the piece's state history.

**No shared notes.** A piece keeps its own history of failed attempts, which its next impl and architect can see. Knowledge passes between pieces only through accepted results.

## R4. Code projects

### Starting

- **Repository.** An existing git URL, or a new one. The server keeps its own clone and checks at the start that it can push. It never force-pushes over others' work. A failed push stops landing and appears under "Needs you".
- **Build environment.** The architect drafts a recipe: base image, setup, build, test and check commands, and any services the tests need, such as a database. Tyler sees it before signing off. The server builds it into an image that workers and test runners share. Services run beside the tests on a private network with no way out.
- **Baseline.** Before any agent starts, the server builds the project and runs its existing checks. Failures found then are recorded, and new work must not add to them. If it does not build, no run starts.
- **Existing code is trusted by Tyler's sign-off.** Results that rely on it say so in the facts the server adds.

### Dependencies

- **The server works out what was really used.** For code, it reads imports and the build graph before every test run and landing. For other work, it uses citations and quoted passages. Fetching a result to look at it does not count as using it. Every parent has a link to each child.
- No link finder is perfect, so after any revocation the whole project test suite is run as well.
- The architect declares which pieces need which. One check covers these links and parent-to-child links together, and runs whenever either changes. A link that would form a loop is refused and goes to the architect.
- If impl needs something not yet accepted, its piece is parked. If nobody is building it, the request goes to the parent's architect.

### Landing on trunk

- **Every piece starts from the latest trunk** in its own short-lived working copy, deleted once it lands. If trunk contains suspect or revoked code, nothing that would use that code can start, test or land.
- **Only the server lands code.** Agents have no push access. `submit_result` hands over a snapshot, and the server does the rest. Only example tests land; hidden and auditor tests never do.
- **Until there is a merge queue, one piece lands at a time**: its patch is applied to the newest trunk, everything is tested again, and it is pushed.
- **A merge queue keeps trunk working.** The server brings the piece up to date with trunk and reruns its tests, the tests of everything it uses or is used by, and the project's automatic checks. Pieces are checked in batches unless they change the same file or one uses the other. If a batch fails, it is split until the cause is found, and only that piece goes back.
- **A failing test blocks a landing only if it passes on trunk without the change.** Tests of pieces already suspect do not block the fix they are waiting for.
- **Conflicts go back to impl** with the new trunk, and do not count as failed attempts. If resolving one changes the code, the piece is tested and audited again. After two conflicts, the piece reserves those files for a limited time.
- **Interface changes land beside the old version.** Users move over one at a time, each through the loop. When nothing uses the old one, it is removed. The plan review enforces this for existing code too.
- **Unfinished features can land safely**, because the plan must name anything that takes effect just by being present, such as a migration or a route. Those land together with the parent.
- **`last-good` marks the newest trunk commit where everything is accepted.** There is one for each top-level piece and one for the whole project. It never sits on a commit containing a revoked result or an unchecked outside commit. Deployments use `last-good`, not the tip of trunk.
- **Commits from outside the harness are allowed.** Each becomes a piece with its result already in place, and is tested and audited like any other. Accepted pieces it changes become suspect. If it conflicts with their specs, the architect decides whether the spec should follow. The harness never silently undoes Tyler's change.
- **The server recognises its own commits** by a record saved before each push, never by author or message.
- **The harness does not sign its commits**, whatever the machine's own git settings say, so landing never waits for a key to be unlocked. Commit messages name the piece and carry no AI attribution. Each project can set the commit author.

## R5. Code profile

### Clarity and comments

Correct comments help both models and people; wrong ones mislead both. So comments are neither banned nor encouraged for their own sake. They are held to the same standard as code.

1. **Make the code clear first**, through names, types and structure. A misleading name is as harmful as a wrong comment. There is no fixed limit on function length; the complexity check covers it.
2. **Comment only what the code cannot say**: why it is done this way, what must stay true, units, quirks of outside systems, and approaches that were tried and rejected.
3. **Every public interface has a short description** of its purpose and limits. If the technical writer finds that it does not match the code, the piece goes back to impl.
4. **No narration, change history, or notes about the task.**
5. **A wrong comment is a defect.** The auditor checks names and comments against the code, and a false one fails the audit. When code changes, its comments are checked again.

A project's house rules can override 1 to 4, but not 5.

### Protected files and dependencies

- **Protected files.** Agents cannot change files that give orders to other tools: agent instruction files and hooks, CI workflows, install scripts, editor tasks and git hooks. The server refuses a result that touches one, unless Tyler's approval named it.
- **New dependencies** must be named in the reviewed plan and pinned to an exact version. The server fetches them, with install scripts off, and only versions published at least 14 days ago (starting value).

## R6. Agent adapters and tables

One small interface: start with a prompt, a working folder and a set of tools, stream events, and report usage. Adapters: Claude Code, agy, Codex, and OpenRouter through an existing open-source agent such as OpenCode, so we do not write our own agent loop.

Adapters turn off instruction files, hooks, plugins and personal settings found in the repository or the machine. Existing files such as `CLAUDE.md` are used as input to the house rules instead, so every role works from the same rules.

The prompt, full output, exact model version, usage and reason for ending are kept for every agent run (starting value: 90 days).

**Main tables:** projects, runs, pieces, specs, plans, jobs, tests, results, uses, verdicts, doubts, transitions, landings, workers, models, usage.

## R7. TUI

### Screens

**Before any TUI work, read `design-skills/tui-design/SKILL.md` and follow it.** It is a pinned copy of https://github.com/diegomarino/tui-design (commit bc81639). It is deliberately not installed as a skill; it applies to this project only. Follow its Design branch first (three concepts, then mockups of every screen in each state and size), and write TUI code only after Tyler has approved the mockups. The TUI is built in Go with Bubble Tea v2.

1. **Projects**: the opening screen. Every project, hidden ones included, with its state, what it needs from Tyler, and whether the public can see it. Create, pause, archive and change settings here.
2. **Start a run**: the conversation with the planner on one side, and the spec as it stands on the other. The spec shows its numbered requirements, what is out of scope and what was assumed, and marks what changed since Tyler last looked. Also shown are the auditor's findings, the house rules, the build environment and the limits. Tyler can edit the spec directly, leave and come back, or sign off. For a change to a project, the analyst's list is shown too. A spec that is already written can be sent from a file with `ssh host run <project> < spec.md`; that skips the conversation, but not the auditor. `--yes` then skips the sign-off as well.
3. **Tree**: every piece with its state, collapsible, with counts per branch, search and filters.
4. **Piece**: spec, plan, attempts, test results, audit, description, state history, and what it uses and is used by. Report a problem with an accepted piece here.
5. **Agents**: who is working on what, on which model and machine, with live output. Can show one project or all.
6. **Needs you**: everything that cannot continue without Tyler, across all projects: conversations waiting for a reply or a sign-off, stuck pieces, goal changes, limits reached, expired logins, failed pushes, no worker or model able to do a job, and no trusted auditor. Each entry says what is blocked, since when, and what can be done. If `BALTO_NOTIFY_URL` is set, the server also sends a short message such as "2 items need you", with no names or content.
7. **Health**: queue lengths, whether the recheck backlog is growing, spend against limits, cost per accepted piece by model, revocations, and auditor results.
8. **Workers and models**: each worker's status, token and projects, and the models it offers, with their family, strength and audit record. Models are set up in the worker's own configuration, not here.

When a run finishes, the server writes a **report**: each requirement and how it was checked, what was delivered and where, known limits, assumptions, and cost. `report` and `export` print the report and the output, so they work over SSH too. If something is revoked later, the report says so.

Agent text is stripped of control characters before it is shown, so it cannot affect Tyler's terminal.

Navigation is arrow-key driven. The same actions exist as plain commands for scripting.

### SSH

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

## R8. Web view

**Before any web work, read and follow both skills.** They are pinned copies for this project only, not installed as skills:

1. `design-skills/dashboard-design/SKILL.md` (https://github.com/d7mtg/dashboard-design, commit c8ac077). Decides what the overview shows, how it is laid out, and which charts are used.
2. `design-skills/impeccable/SKILL.md` (https://github.com/pbakaus/impeccable, commit 637e3ad). Decides visual quality, in its Operate mode, and reviews the result with `critique`, `audit` and `harden`.

If they disagree about the overview, dashboard-design wins: clarity before style. Impeccable downloads a helper program and can send usage data, so run it with `IMPECCABLE_NO_TELEMETRY=1`. As with the TUI, Tyler approves mockups before any web code is written.

**Screens**

What each screen shows depends on the run's publish level (the table in section 13).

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
2. **Each run has its own level**, which can only narrow what the project allows. The levels are in section 13.

- **Kept apart from the server.** It runs as its own process (its own pod in Kubernetes) with no keys, no SSH, and no route to the server. Breaking into it gives an attacker nothing beyond what is already public.
- **It has its own small database.** The server copies in only rows that are approved for publishing, so a bug in a page cannot leak anything else. Public addresses use random identifiers, so they reveal no totals.
- **Agent text is shown as plain text or strictly filtered Markdown**, with no raw HTML, scripts or remote images.
- **Live output is filtered for secrets** and delayed (starting value: 60 seconds), so a run can be set back to `private` before a mistake appears. Filters miss things, so `full` is only for work that is meant to be public.
- **Hiding a project or lowering a level takes effect at once**, caches included. It cannot recall what someone has already copied.
- **Built for strangers' traffic.** Pages are cached, requests are rate limited, and live updates are sent from one shared feed, so heavy traffic never slows the swarm.
- The public site is the only part meant to face the internet without a key. It cannot write, cannot reach the server, and can read only data already approved for publishing.

## R9. Deployment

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
- Subscription logins stay on the machine that owns them and are never sent to the server.

- **Every network connection uses post-quantum key exchange**: SSH, workers to the server, and the server to Postgres and file storage where the other side supports it. Our own connections refuse anything weaker; outside services such as git hosts and model providers use it where they support it. The public site offers it but still accepts older browsers, since nothing on it is secret.
- **Algorithms are configuration, not code**, so a weakened one can be replaced quickly. Hybrids are preferred over post-quantum algorithms alone.

## R10. Testing the harness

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
