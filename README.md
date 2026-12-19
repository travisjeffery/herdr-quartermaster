# quartermaster

Run many coding agents in parallel from one conversation.

You talk to one coordinator in [Herdr](https://herdr.dev). It turns what you
want into tasks in Quartermaster's task store (`quartermaster task`), starts a worker for
each task in its own git worktree (or worktree-free role directory), and keeps
watching them for you — so you only step in when a real decision is needed.
Workers are ordinary Claude Code, Codex, pi, Muse Code, or Antigravity (`agy`)
sessions, and their live state shows in Herdr's sidebar.

**Required:** `git`, Herdr 0.9.1+, PostgreSQL (for `quartermaster store init`), and one agent CLI. **Optional:**
GitHub (`gh`), Linear, and Tailscale (`[tap]` mobile approvals). Runs on
**macOS** and **Linux** (amd64/arm64).

![quartermaster coordinator demo: ask the coordinator where things stand, dispatch a worker, and let the ticker surface updates back to the coordinator](docs/images/quartermaster-demo.gif)

<sub>Recorded demo, also as [MP4](docs/images/quartermaster-demo.mp4): ask the
coordinator where things stand, dispatch work, and let the background ticker
push review and merge updates back to the coordinator. Synthetic data recorded
with `scripts/demo/record.sh`; see [the board](docs/board.md) for the TUI.</sub>

## Why it makes you more productive

- **One conversation while workers run in parallel.** Paste incident notes, a
  bug report, or a feature spec into the coordinator. It splits the work into
  tasks with dependencies and acceptance criteria, dispatches workers into
  isolated git worktrees (one task, one branch, one worktree, one named agent),
  and stays free to answer you while they execute.
- **No babysitting CI, reviews, or merges.** A background ticker checks every
  thread on a schedule: failing checks, review comments, finished workflow
  runs, and merged PRs go straight to the right idle worker, while threads that
  actually need you rise to the top of the sidebar and interactive board
  (`prefix+j`).
- **Specialized roles and planning councils.** Mix coding `implementer`s with
  worktree-free `reviewer`, `investigator`, and `rollout` workers, run bounded
  pre-PR implementer ↔ skeptical reviewer ping-pong (`quartermaster review`),
  or ask the coordinator to council a question (read-only seats on different
  models, then a blind chair) before touching code.
- **The task is the authority — step in only for real decisions.** Workers
  do the whole task you wrote, without asking permission for the steps it
  implies. A repository profile (a paragraph in config, careful by default)
  guides work nobody authored by hand, and plain-word stop lines —
  production deletes, secrets, money, outside messages, anything
  irreversible — park at `needs_me` for you, answerable in the coordinator,
  the board's Decision Queue (`Q`), or from your phone over Tailscale.
  ([design](docs/design/task-authority.md))
- **Automated verification, one human line.** The close verifier and
  `review:required` review always run, and their failures go back to the
  worker. You are reached only for stop lines, human-only input,
  product calls no run can settle, dead ends, and exhausted verification
  ([details](docs/configuration.md#automated-verification-and-human-approvals)).
  A criterion passes only on evidence the verifier observed itself, never
  on a transcript or capture of it ([design](docs/design/verification.md)).
- **The task store is the only state; external tools stay optional.** Statuses, notes,
  questions, and memories live in Quartermaster's PostgreSQL task store
  (`quartermaster task` and `quartermaster memory`), so any session — including the
  coordinator after a restart — picks up where things left off. Works cleanly
  with or without GitHub (`forge = "none" | "auto" | "github"`), Linear
  (`tracker = "none"` default), or Tailscale (`[tap]` off by default).

See [A day with quartermaster](docs/how-it-works.md#a-day-with-quartermaster)
for a full working-day walkthrough.

## How it works

| Piece | What it is | What it owns |
|---|---|---|
| **Task store** (`quartermaster task`, `quartermaster memory`) | Dedicated PostgreSQL store (`quartermaster store init`) | All task state: status, notes, questions, memories. The only record. |
| **Herdr** | Terminal multiplexer for agents | Panes, agent names and states, worktrees, sidebar, notifications. |
| **Coordinator** | One agent named `quartermaster` | Talking to you, planning, creating tasks, dispatching. Never does the work. |
| **Workers** | One agent per task (in its worktree or role dir) | Doing the work, updating the task, opening PRs, running rollouts. |
| **Ticker** | Background loop (`quartermaster ticker`) | Watching threads, polling PRs/runs, prompting idle workers, inbox, sidebar. |

The coordinator and ticker never talk directly: the ticker writes events to
`~/.local/state/quartermaster/inbox/` and nudges the coordinator to read them
via `quartermaster context`.

```text
  you ──── talk ────▶ coordinator ── quartermaster dispatch ──▶ worker (own worktree)
   ▲                    ▲     │                                  │  ▲
   │                    │     └── quartermaster context◀┐        │  │ prompts, once idle
   │ notifications      │ nudge                         │ inbox  │  │ (checks, reviews, merge, runs)
   │ + sidebar          │                               │        ▼  │
   └──────────────────── ticker ────────────────────────┴──── reads tasks & herdr (15s),
                                                              GitHub PRs & runs (60s, optional)
```

1. **Plan with the coordinator.** Ask for a change; it runs
   `quartermaster context`, creates tasks (`quartermaster task create`) with `## Acceptance`
   criteria and dependencies, and waits for your go-ahead.
2. **Dispatch.** `quartermaster dispatch <task>` claims the task, creates
   `<branch_prefix><task>-<slug>` (or a private `<state>/roles/<task>` dir for
   `worktree = false` roles), starts the worker, and sends its brief (queuing
   in `outbox/` if the agent opens on a trust prompt).
3. **Workers execute against the task store.** Workers log progress with `quartermaster task note`, link
   `PR: <url>` and Actions runs, set `needs_me` (with
   `QUESTION:`/`OPTIONS:` (plus `STOP:` at a stop line) or `RUN: <cmd>`) when blocked on you, and
   label post-merge work `rolling-out`.
4. **The ticker watches.** Every 15s it joins active tasks with live Herdr
   agents; every 60s (when GitHub forge is enabled) it polls linked PRs,
   checks, reviews, and workflow runs.
5. **The ticker routes changes.** It updates the Herdr sidebar, prompts idle
   workers with failing checks, review feedback, or merge events, writes inbox
   event files, alerts you on decisions or failures, and nudges the idle
   coordinator.
6. **The coordinator catches up.** It reads `quartermaster context`, relays
   questions and `RUN:` commands, forwards your answers to workers, and marks
   inbox items handled (`quartermaster inbox done`).
7. **Verify, merge, and clean up.** After merge (or completion without a PR),
   the worker runs `quartermaster close` — invoking an independent read-only
   verifier on every close the operator does not make — and `quartermaster resolve`
   removes the finished worktree and merged branch.

For full lifecycle details, merge policies, verifier mechanics, message
formats, and every feature in detail, see
[docs/how-it-works.md](docs/how-it-works.md).

## Quickstart

Full 1-page setup guide (including building from source, non-GitHub/non-Linear
configs, and macOS/Linux details): **[docs/quickstart.md](docs/quickstart.md)**.

```sh
# 1. Install the Herdr plugin (prebuilt release binary)
herdr plugin install travisjeffery/herdr-quartermaster --ref v0.8.0

# 2. Initialize the dedicated PostgreSQL task store
quartermaster store init

# 3. Auto-detect config (repo, branch_prefix, agent CLI, forge, tracker = "none")
quartermaster configure

# 4. Open the coordinator (or press prefix+shift+j in Herdr)
quartermaster coordinator
```

To swap a long-running coordinator for a fresh one, have it run `quartermaster coordinator --handoff --notes-file -`, exit it, then run `quartermaster coordinator`: the new session reads the handoff task first.

## Documentation

### Getting started & core workflow
- [Quickstart](docs/quickstart.md) — 5-minute install, guided `configure`, minimal 5-line config, macOS & Linux support.
- [How it works & walkthrough](docs/how-it-works.md) — Thread lifecycle, verifier overview, inbox events, all features in detail, and "A day with quartermaster".
- [Interactive board](docs/board.md) — Needs You Decision Queue (`Q` / `--queue`), responsive mobile/desktop layouts (`L`), mouse/touch, and OSC 52 SSH clipboard.
- [Thread state model](docs/thread-state.md) — Shared derived state precedence across sidebar, board, context, and digest.

### Configuration & CLI reference
- [Configuration & repository profiles](docs/configuration.md) — Complete `config.toml` reference, repository profiles and stop lines, and remote worker hosts.
- [CLI commands, board keys & setup](docs/commands.md) — Full CLI reference, board keybindings & tidy view, Herdr sidebar/keys, hourly digest, install from source, and legacy upgrades.
- [Running the tests](docs/testing.md) — Postgres test clusters on tmpfs, the initdb template, and filters for the root package.
- [Agents & worker setup](docs/agents.md) — Requirements and setup notes for `claude`, `codex`, `pi`, `muse`, `agy`, `pi-rpc`, and worker roles.

### Authority, verification & delivery
- [Read-only verifier](docs/verifier.md) — Independent acceptance-criteria verification on `quartermaster close` (`strict` and `live-readonly`).
- [Worker roles](docs/roles.md) — Built-in (`implementer`, `reviewer`, `investigator`, `rollout`) and custom `[roles.<name>]` presets.
- [Shift handoffs & resource locks](docs/shift-handoff.md) — Fresh-context `quartermaster shift` handoffs and `lock:<name>` shared-resource mutexes.
- [Structured cards](docs/cards.md) — Structured `ask_user` / milestone cards (`quartermaster card`).
- [End-to-end delivery loop](docs/workflow-delivery-loop.md) — Bounded pre-PR `quartermaster review` ping-pong, security-path routing, and auto-chained `quartermaster rollout`.
- [Watches](docs/watches.md) — Declarative per-task external condition watches (`gh-release`, `gh-pr`, `gh-run`, `http`, `cmd`).
- [Standing scheduled missions](docs/schedules.md) — Recurring `[schedules.<name>]` missions (`cron` or `every`), active-task deduplication, `auto_dispatch`, and `quartermaster schedule`.
- [Backlog expiry](docs/backlog.md) — Tasks show their age in plain words. An open task untouched for about 60 days, with nothing holding it open, closes itself after a week on notice. The digest reports it in one line and `quartermaster task reopen` brings it back; the first pass only warns.
- [Backlog intake](docs/intake.md) — Opt-in `[intake]` rules that let the ticker start eligible open tasks (with an `## Acceptance` section) with a capacity cap, failure backoff, and `quartermaster intake`.
- [Login helper](docs/logins.md) — Opt-in `[login] enabled = true` lets a helper task complete a recognised login command a task is waiting on (`RUN:`), within a password-manager mode and vault, and fixed browser rules; `[[logins]]` adds custom commands and overrides; `quartermaster login`.
- [Distill](docs/distill.md) — A baked skill that reads the journal, review loops, verifier results and friction reports and proposes follow-up tasks and config edits.
- [Async coordinator jobs](docs/jobs.md) — Durable state-dir-backed job queue (`quartermaster job`) for coordinator gate verbs.

### Notifications & remote approvals
- [Phone approval taps & Web Inbox](docs/approval-taps.md) — Signed one-time Tailscale approval links and mobile-first `/inbox`.
- [Desktop alerts](docs/desktop-alerts.md) — Event-driven desktop notifications and delivery receipts.
- [Outbound notifications & event feed](docs/notifications.md) — Durable ring-buffer event feed (`GET /events`) plus `[notify]` webhook and command sinks.

### Agent backends
- [Headless workers and on-demand panes](docs/workers.md) — Claude workers run as `claude -p`; panes open on focus, Desk click, or `needs_me`, capped by `[herdr] max_panes`.
- [Claude Code background coordinator](docs/coordinator-claude.md) — with `coordinator_harness = "claude"` (the default when `coordinator_agent` is claude), Layer 2 is a Claude Code session in a herdr pane that resumes its session after a restart; `coordinator restart` replaces the pid swap after an install.
- [pi workers & quota router](docs/pi.md) — Setup, control socket, ask-gate, and virtual-model failover routing.
- [Native pi RPC backend](docs/pi-rpc.md) — Headless local RPC worker backend, board viewer, steering, and retention.
- [Headless pi coordinator](docs/pi-headless.md) — Opt-in headless post-merge coordinator for enrolled native workers.
- [Antigravity (`agy`)](docs/agy.md) — Setup, auth, `--mode auto`, and model selection for `agy` workers.
