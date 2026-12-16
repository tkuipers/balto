# dashboard-design

An [Agent Skill](https://skills.sh) that teaches coding agents how to design, critique, and improve dashboards using **Stephen Few's principles** from *Information Dashboard Design*.

When this skill is loaded, your agent will apply the same rigor a professional information designer would: identify the dashboard type, respect the data-pixel ratio, choose the right display media (bullet graphs over gauges, bar graphs over pies), enforce color discipline, and check the work against Few's thirteen classic mistakes.

## When the agent uses it

The skill auto-triggers on any single-screen monitoring or overview surface — not just tasks that use the word "dashboard." It kicks in for:

- Executive overviews, KPI scorecards, sales dashboards
- Admin home screens, ops consoles, call-center monitoring
- Analytics landing pages and reporting views
- Critiquing an existing dashboard or picking between chart types
- Deciding layout, comparisons, or alert styling for data-dense UI

It does **not** apply to detailed lookup reports, deep-dive analytical tools, or plain transactional screens (forms, settings, lists).

## What's inside

```
SKILL.md                          The main skill — principles, workflows, the thirteen mistakes
references/
  mistakes-to-avoid.md            Detailed treatment of each dashboard anti-pattern
  display-media.md                Full library with bullet graph specification
  visual-perception.md            Preattentive attributes, Gestalt, short-term memory limits
  critique-checklist.md           Structured walkthrough for evaluating an existing dashboard
```

The agent pulls in a reference file on demand — for everyday layout or chart-type decisions, `SKILL.md` alone is usually enough.

## Install

### With the `skills` CLI (recommended)

Works with Claude Code, Cursor, Cline, OpenCode, and 40+ other agents:

```bash
npx skills add d7mtg/dashboard-design
```

Add `--global` to install it once for every project on your machine:

```bash
npx skills add d7mtg/dashboard-design --global
```

### Claude Code — manual install

Drop the folder into Claude Code's skills directory.

Project-scoped (only in the current repo):

```bash
mkdir -p .claude/skills
git clone https://github.com/d7mtg/dashboard-design .claude/skills/dashboard-design
```

User-scoped (available in every project):

```bash
mkdir -p ~/.claude/skills
git clone https://github.com/d7mtg/dashboard-design ~/.claude/skills/dashboard-design
```

Restart Claude Code and the skill will load automatically whenever a dashboard-ish task shows up.

### Other agents — manual install

Most agent platforms look for skills in a conventional location (`.agents/skills/`, `skills/`, or the platform's equivalent). Clone the repo into that folder:

```bash
git clone https://github.com/d7mtg/dashboard-design <your-agent-skills-dir>/dashboard-design
```

## Credit

Principles are drawn from Stephen Few's *Information Dashboard Design: Displaying Data for At-a-Glance Monitoring*. Buy the book — this skill is a practical condensation for agent use, not a replacement for Few's own writing.

## License

MIT.
