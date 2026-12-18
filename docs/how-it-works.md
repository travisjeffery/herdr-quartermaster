# How Quartermaster Works

This guide covers Quartermaster's architecture, the coordinator/worker/ticker loop, thread lifecycle, acceptance criteria and the read-only verifier, message formats, features in detail, and a full working-day walkthrough.

For the overview, see [README.md](../README.md). For setup, see [docs/quickstart.md](quickstart.md).

## The pieces

| Piece | What it is | What it owns |
|---|---|---|
| **Task store** (`quartermaster task`, `quartermaster memory`) | Dedicated PostgreSQL store (`quartermaster store init`) | All task state: status, notes, questions, lessons. The only record (`quartermaster bd-compat` serves legacy `bd` callers during transition). |
| **Herdr** | The terminal the agents run in | Panes, agent names and states, worktrees, the sidebar, notifications |
| **Coordinator** | One agent named `quartermaster`, in `~/.local/state/quartermaster/coordinator` | Talking to you, planning, creating beads, dispatching. Never does the work. |
| **Workers** | One agent per bead, named after the bead, in the bead's worktree (or role dir) | Doing the work and keeping their bead current |
| **Ticker** | A background loop (`quartermaster ticker`), started with the plugin | Watching threads, following PRs and runs, prompting workers, the inbox, the sidebar |

An opt-in [headless pi coordinator](pi-headless.md) handles explicitly enrolled native workers' post-merge follow-through independently of the editor, with fenced ownership, durable outcome reconciliation and a local report outbox. It does not change the default Herdr/TUI mode or migrate existing workers.

The coordinator and the ticker never talk to each other directly. The ticker writes events to an **inbox** (files in `~/.local/state/quartermaster/inbox/`) and nudges the coordinator; the coordinator reads the inbox through `quartermaster context`. Everything a worker wants to say goes into its bead.

## The loop

```text
  you ──── talk ────▶ coordinator ── quartermaster dispatch ──▶ worker (own worktree)
   ▲                    ▲     │                                  │  ▲
   │                    │     └── quartermaster context◀┐        │  │ prompts, once idle 60s
   │ notifications      │ nudge                         │ inbox  │  │ (checks, reviews, merge, runs)
   │ + sidebar          │                               │        ▼  │
   └──────────────────── ticker ────────────────────────┴──── reads tasks and herdr every 15s,
                                                              GitHub PRs and runs every 60s (optional)
```

1. **You ask the coordinator for something.** It runs `quartermaster context`, creates beads for the work (`quartermaster task create`, with parents and dependencies), and proposes threads. It waits for your go-ahead.
2. **The coordinator dispatches.** `quartermaster dispatch <bead>` claims the bead, creates a worktree on `<branch_prefix><bead>-<slug>` (or an isolated `<state>/roles/<bead>` directory when the worker's role has `worktree = false`), starts Claude Code, Codex, pi, Muse Code, or Antigravity (`agy`) named after the bead, and sends the **brief**: the bead id and title, the worktree and branch, the Linear key if Linear tracking is enabled, how to report, and your `instructions.md`. If the agent opens on a startup prompt (folder trust), the brief goes to the **outbox** and you're notified; the ticker delivers it once the agent is ready.
3. **The worker works and writes to its bead.** Findings and decisions go in `quartermaster task note`. It notes `PR: <url>` when it opens a PR and any Actions run URL it's waiting on. Where GitHub requires an approving review on the base branch, it turns on auto-merge (`gh pr merge <url> --auto --squash`) once the PR isn't a draft and its merge check passes; on a base branch that requires no approving review, native `--auto` is refused because it can merge immediately without approval. Direct merges and `ready_to_merge` require task authorization, ownership, an independent write-capable reviewer's approval of the exact head within 7 days, complete review and thread evidence, all threads resolved (even outdated ones), and GitHub's required reviews/checks satisfied with no checks pending. A repository with no required review is not consent to merge; unsupported operations and `--admin` never fall back to a bypass. A PR that needs a human decision keeps auto-merge off. When it needs a decision, it writes the question and sets the bead to `needs_me`. When it needs you to run a command, it writes `RUN: <command>` and sets `needs_me`. After a merge with steps left, it adds the `rolling-out` label.
4. **The ticker watches.** Every 15 seconds (`tick_seconds`) it reads the active beads (`in_progress`, `needs_me`, `blocked`) and Herdr's agents, and joins them by name. Every 60 seconds (`gh_seconds`, optional when `forge = "none"` or `gh_seconds = 0`) it also asks GitHub about each bead's PR (found by branch, or by a PR link in the notes) and any Actions runs linked in the notes. It compares each thread with what it saw last time.
5. **The ticker acts on what changed:**
   - **The sidebar:** each worker's row gets its state line, like `review · PR #411 approved · ENG-1024`, and the agent view sorts what needs you to the top.
   - **The worker:** failing checks, new review feedback, a PR ready to merge, auto-merge turned off, a merge or a finished run become a prompt to that worker. GitHub turns auto-merge off when the base branch changes or someone without write access pushes; while the PR is open, not a draft, not waiting on you and its base branch requires an approving review, the worker is asked to turn it back on unless it disabled it intentionally. Prompts wait until the worker has been idle for `idle_seconds`, so they never land in the middle of something, and several are sent together.
   - **The inbox:** each change is also an event file for the coordinator.
   - **You:** entering needs-you, a PR ready to merge, a merge, a failed run or a human review notifies you.
   - **The coordinator:** when there are new events and the coordinator has been idle for `idle_seconds`, the ticker nudges it to run `quartermaster context`.
6. **The coordinator catches up.** It reads the inbox and threads, relays questions and `RUN:` commands to you, passes your answers to the worker (`herdr agent prompt` or `quartermaster tell`), and marks the items handled with `quartermaster inbox done`.
7. **The thread finishes.** After the merge the worker verifies and closes its bead with a reason. The ticker sees it leave the active set and writes a `closed` event, and the coordinator runs `quartermaster resolve` to remove the worktree.

## Finishing a thread

Usually there's nothing to do. When a worker's PR merges, the ticker tells it to verify and close its bead (`quartermaster close <id> --by worker --reason "<what shipped and how it was verified>"`). A `rolling-out` bead is finished first, then closed; a bead with steps after its merge or with no PR passes the [verifier](#acceptance-criteria-and-the-verifier) before it closes. The ticker sees the bead close and writes a `closed` event, and the coordinator runs `quartermaster resolve <bead>`: that removes the bead's worktree and its workspace, closing the worker's pane, and deletes the local branch if the PR merged. At autonomy level 3 or above the ticker resolves on its own once the PR has merged, the bead is closed and the agent is idle.

Other cases:

| Situation | What happens |
|---|---|
| Done without a PR (an investigation, an ops task) | The worker closes its bead with `quartermaster close`, which runs the verifier first; the coordinator runs `quartermaster resolve <id>` (auto-resolve only covers merged PRs) |
| Dropping or parking the work | Tell the coordinator; it closes the bead (`--reason "dropped: …"`) or defers it, then resolves it, with `--force` only if nothing in the worktree is worth keeping |
| Done, but you want the worktree a while longer | Ask the coordinator to hold off on `resolve` |
| Finished worktrees have piled up | `quartermaster sweep`, then `quartermaster sweep --yes` to remove the safe ones |
| Claims nobody is going to finish | `quartermaster stale`, then `quartermaster stale --release` to reopen them |

`resolve` refuses while the bead is still open or its agent is working, unless you pass `--force`, and it only ever removes a linked worktree on that bead's branch (or a `worktree = false` role directory under `<state>/roles/<bead>`), never the main checkout. If the worker ran somewhere other than its own worktree, there's nothing to remove; close its pane.

## Acceptance criteria and the verifier

A PR gets an independent check before it counts: review and required checks. Two kinds of bead have no such check, so the worker that did the work would also be the one saying it is done: one with steps after its merge (a rollout, a deploy, a provision) and one with no PR at all (an audit, a design, an investigation). For those, quartermaster separates the builder from the evaluator.

**Criteria at creation.** The coordinator ends every bead description it writes with 2-4 checkable acceptance criteria, a bullet list under a `## Acceptance` heading: what a reader could confirm from live evidence once the work is done. Workers do the same for beads they create for discovered work.

**Close through quartermaster.** Workers and the coordinator close beads with `quartermaster close <bead> --reason "..." [--by worker|coordinator|<operator>]` (task commands refuse closing). (By default `operator` is `"human"`, and `"human"` / `"operator"` are always accepted; see [docs/configuration.md](configuration.md).) It runs the dial's check for closing (class 3), then sorts the bead:

| Bead | What close does |
|---|---|
| Closed `--by worker` or `--by coordinator`, whatever its notes say (a merged PR, `rolling-out`, Actions runs, or no PR at all) | Runs the verifier first; closes only on a pass, removing `rolling-out`. A noted PR is evidence for the verifier, not a way past it. |
| Closed `--by <operator>` (for example `--by human`, or from the board) | Closes it: you are the evaluator. An in-scope bead gets a `VERIFY: skipped [<operator>]` note. |

**The verifier** is a separate headless agent quartermaster starts in the bead's repository, with a fresh context: the bead's title, description and criteria, and pointers to evidence (its PR and Actions run URLs, `RAN:` results you reported). It never sees the worker's notes or close reason, which are the claim it is checking. It is read-only by construction: the default `[verifier] command` is `claude -p` with no settings files or MCP servers, a read-only tool set (`Read`, `Grep`, `Glob`, `WebFetch` and an allowlist of read-only commands such as `gh pr view`, `gh run view`, `git log`, read-only task inspection, `kubectl get`) and `--permission-mode dontAsk`, which denies anything else instead of stopping at a prompt nobody is watching. It checks each criterion and ends with a verdict; quartermaster notes it on the bead (`VERIFY: pass|fail [verifier] ✓/✗ <criterion> — <evidence>; ...`) and appends it to `journal.jsonl`. Close trusts the journal, not the note, since a note is one `quartermaster task note` away for the worker being checked; a pass in the last hour lets a retried close skip a second run.

For a pi-only installation, explicitly select `[verifier] backend = "pi"`. This opt-in backend starts a fresh, non-persistent pi JSON-mode process with only `read`, `grep`, `find` and `ls`. Shell, generated-code tools, MCP, all extensions (including quartermaster's worker extension), skills, prompt and context discovery are disabled. It supports **filesystem evidence only**; criteria requiring remote APIs or commands come back as uncheckable, rather than silently enabling more tools. No fallback to Claude occurs unless `[verifier] fallback` names it. See the [pi verifier boundary, trials and activation steps](pi-verifier.md).

For beads that verify live cloud state, deployments, HTTP endpoints, or observability queries, you can explicitly opt into `[verifier] mode = "live-readonly"` (with `backend = "claude"` or `backend = "agy"`). Defaults stay strict unless opted in; `live-readonly` enables only validated read-only CLI prefixes/patterns, `GET`/`HEAD`-only HTTP checks, explicit URL domains, and explicit read-only MCP tools while failing closed on writes, mutations, and credential/secret reads, and labels verifier policy blocks separately from live-evidence failures. See [docs/verifier.md](verifier.md).

- **Pass:** the bead closes as usual.
- **Fail:** nothing closes. The failing criteria and their evidence print for whoever ran close (the worker, or the coordinator, which passes them on) and go in a note; the worker fixes them and runs close again.
- **Bounded:** `max_rounds` fails in a row (default 2; a pass resets the count) set the bead to `needs_me` with both sides' evidence, the verifier's findings and the worker's close reason, and a `CLASS: 3` line. You decide: `quartermaster close <bead> --by human --reason "..."` (or your configured `operator`), or send the worker back.
- **Unverifiable:** when the verifier could not check a criterion and none failed (every non-passing criterion is policy-blocked), nothing closes and no round is spent, because the work did not fail. Close tries each backend in `[verifier] fallback`; if none can check it, the bead goes to `needs_me` at once with a `VERIFY: unverifiable` note listing what could not be checked, and while it stays `needs_me` a repeated close does not run the verifier again until the chain, the criteria or the evidence pointers change.
- **No `## Acceptance` section** (beads from before this): the verifier derives 2-4 criteria from the description, checks those, and its note says the criteria were derived. It doesn't block.
- A verifier that fails to run (not installed, provider quota, timed out) spends no round and closes nothing. Close tries each backend in `[verifier] fallback`, then reports the error and journals it as `verify_infra`; the third such failure in a row for one bead raises a single `verify_unavailable` inbox item. See [run outcomes](verifier.md#run-outcomes).

Two closes stay outside it: the ticker's own auto-close of stale beads (`verify`), which acts only on strong evidence it gathered itself, and your closes from the board. Under the PostgreSQL store, guarded closes are enforced at the database layer: `quartermaster task` and `quartermaster bd-compat` refuse closing directly, and only `quartermaster close` commits a close proof.

Workers save what the next worker should know with `quartermaster memory set <key> "<lesson>"` and move their Linear issues as they go (when `tracker = "linear"`), and the coordinator marks inbox items handled. If you close a bead by hand, without the coordinator, do these yourself:

- save anything the next worker should know with `quartermaster memory set <key> "…"`; later sessions find it with `quartermaster memory search <words>`. `quartermaster task prime` inlines no memory bodies: it says how many are stored and, for a worker, names the keys of the few that match its task's title;
- mark its inbox items handled (`quartermaster inbox done <bead>`);
- if Linear tracking is enabled, move its Linear issue to Done (`quartermaster context` lists the moves due).

## Messages and inbox events

Every automated message says it isn't from you, and none approves anything.

| From → to | When | Starts with |
|---|---|---|
| dispatch → worker | Once, at start | `You are the quartermaster worker for bead …` |
| ticker → worker | Checks fail, review feedback, ready to merge, auto-merge turned off, merge, run finished | `[quartermaster: automated, not the user] PR #N …`, or `… <workflow> run <url> …` for a run |
| resume → worker | After `quartermaster resume` | `[quartermaster] You were resumed after your agent exited.` |
| ticker → coordinator | New inbox items and the coordinator is idle | `[quartermaster ticker: automated, not the user, approves nothing] N new inbox item(s).` |
| worker → everyone | Any time | A note on its bead (`quartermaster task note`), or a status change |
| coordinator → worker | Relaying your answer | Whatever it writes with `herdr agent prompt` or `quartermaster tell` |

Inbox event kinds: `needs_you`, `checks_failing`, `new_review`, `ready_for_review` (open, non-draft PR whose reported checks are passing with zero failing and zero pending, mergeable/not conflicting, `REVIEW_REQUIRED`, and zero unresolved review threads from fresh current-head gate evidence; emitted once per head commit), `review_bump` (at most one follow-up reminder per head commit when the exact same PR head stays green and `REVIEW_REQUIRED` past `review_bump_hours` with no new human review), `ready_to_merge` (task-associated, authorized by the advisory dial and owned by the authenticated user, merge state CLEAN, HAS_HOOKS or UNSTABLE, no checks running, no unresolved review thread including outdated threads, complete review/thread evidence, and an independent approval of the head within 7 days; once per head commit). GitHub requirements, task permission and head evidence are separate: an empty review decision satisfies only GitHub's review rule. Missing/failed/partial queries never reuse cached clearance. Successful observations persist between ordinary ticks, for at most two GitHub refresh intervals; the executor always fetches its own evidence before mutation. More than 100 reviews or threads blocks readiness rather than assuming the unseen page is clear. An unavailable/deleted reviewer also blocks with an explicit reason; unknown identity is never counted as an independent approval or discarded as an irrelevant change request. Otherwise the board shows blockers such as `approved but blocked: 3 open threads, missing or stale current-head approval`, `merged`, `auto_merge_off` (GitHub turned off a PR's auto-merge on a review-required base branch), `unsafe_auto_merge` (native auto-merge was newly enabled on a base branch requiring no approving review for an ineligible head; prompts to disable it, never fires on first sight or already-armed PRs, and clears automatically once disarmed or superseded), `run_succeeded`, `run_failed`, `finished` (a worker finished a turn), `agent_gone` (its agent exited), `resumed` (its agent was restarted), `likely_stale`, `auto_closed` (from the stale-bead check or orphan finisher sweep), `orphan_finish` (an agentless merged or completed `rolling-out` bead needing verification or coordinator action), `unblocked` (a blocking dependency bead closed or a referenced upstream/watched PR merged), `watch_triggered` (a declarative watch condition matched), `review_needed` / `review_feedback` (pre-PR / new-head review loop, uncapped by default with optional positive `[review] max_rounds`), `council_done` / `council_failed` (multi-model planning council), `verify_unavailable` (a bead's close verifier failed to run three times in a row with no verdict in between; once per run of failures), and `closed`.

## Features in detail

Every view uses one [derived thread state](thread-state.md): the same waiting, delivery, merged/rolling-out, working, idle, blocked and no-agent precedence, with one PR selector. View state never authorizes a merge or a lifecycle action.

- **Names.** Quartermaster ties a worker to its bead by name: the bead id with dots as dashes (`app-ab12.3` → `app-ab12-3`). Dispatch and resume set it. If something else renames a worker, the ticker renames it back once a minute, when it's the only agent in an active bead's worktree.
- **Needs you.** A thread needs you when its bead is `needs_me` (the question is extracted from its latest unanswered `CRITICAL:` / `QUESTION:` / `RUN:` / `OPTIONS:` note, ignoring trailing housekeeping notes such as `AUTO:` handoffs or `likely_stale rejected`) or its agent is stopped at a permission or question prompt. `quartermaster context`, `quartermaster digest`, and the Web Inbox (`/inbox`) split `needs_me` threads into **Active** (live unparked agent, active approval prompt, updated within `needs_me_parked_days` default 7d, or unsnoozed `CRITICAL:`) vs **Parked / Dormant** (no live agent and older than `needs_me_parked_days`, or explicitly snoozed via `quartermaster snooze <bead> <duration>`), showing active threads first with a parked summary count. Snoozes expire automatically after their duration or earlier when fresh activity arrives on the bead (and can be removed anytime with `quartermaster snooze <bead> --clear`). Activity alone never resumes a `needs_me` bead: a prompt typed into the pane can be an answer or only a readiness or diagnostic check, and the pane and transcript look the same either way, as do a compaction or a finished background task. When the agent wakes after its question settled, the ticker holds the thread in needs you, leaves the bead `needs_me` and does not announce the question again. The bead moves on only on explicit evidence: answer it with the tap, the board or `quartermaster answer`, which records `NEEDS_ME ANSWERED` and sets it to `in_progress`, or answer it in the pane, and the worker sets `in_progress` itself as its brief tells it to. The ticker holds its own prompts to a `needs_me` thread until then, so they never count as your answer.
- **Approval prompts.** For a worker stopped at a permission prompt, the ticker reads the prompt off its screen. The inbox item is debounced: the same prompt (identified by its hash; an unparsable prompt by its blocked episode) must keep showing for `prompt_debounce_seconds` (default 90; 0 turns the debounce off) before the item is written and the coordinator is nudged, so a prompt a judge clears in seconds never wakes anyone. A different prompt on the same worker starts a fresh window; brief detection flaps — up to two ticks, 30 seconds at the default tick — keep the original clock, and a pending prompt is kept in the ticker's state across a restart, so it still surfaces exactly once, at expiry. `needs_me` questions are never debounced, and the sidebar, the board and `quartermaster prompt` still show the prompt as soon as it appears. The inbox item has its title, the command or file, the options, any auto-deny countdown, and a short hash of the prompt text: `app-ab12 is at an approval prompt [bff9292a]: Bash command: … (1 Yes · 2 … · 3 No)`. A new prompt on the same worker is a new item. `quartermaster prompt <bead>` reads it again. `quartermaster answer <bead> <choice> --expect <hash>` answers it, but first reads the screen again and refuses if the prompt there has a different hash, so an answer never lands on a prompt that replaced the one it was meant for. It sends the option's digit (or moves the cursor and presses enter in an unnumbered menu), waits for the prompt to clear, and notes `PROMPT ANSWERED: <choice> to <prompt> [<hash>] by <coordinator|operator>` on the bead. The coordinator answers on its own only for the categories its `coordinator_rules` allow, and relays the rest to you.
- **Answering from your phone.** With `[tap]` on (off by default), that inbox item also carries the prompt's own lines — the actual command — and one signed, one-time link per option, served by the ticker on this machine's Tailscale address only. Tapping a link from a phone named in `[tap] devices` opens the prompt, re-read live, with one button for that option; pressing it answers through the same `--expect` hash check as `answer --by <operator>`, and the note ends `by <operator> via tap (device …)`. A stale, replayed or wrong-device tap is refused and journalled. Only prompts the parser recognizes get links — Muse prompts are not parsed yet. A `needs_me` question written in the `QUESTION:` / `OPTIONS:` / `CLASS:` convention gets the same links on its inbox item; tapping one notes `NEEDS_ME ANSWERED: … by <operator> via tap (device …)`, returns the bead to `in_progress`, and prompts its worker with the answer. Free-text questions are unchanged. The same listener also serves a bookmarkable, mobile-first **Tailnet Web Inbox** at `/inbox` (and `/inbox.json`, with `/` redirecting to `/inbox`; `quartermaster tap url` prints the URL), an on-demand JSON link minter at `GET /tap-links/<bead>` (fresh 15-minute links per call, never persisted or logged), and a cursor-based notification feed at `GET /events?since=<seq>&limit=<N>&event=<kinds>` backed by `<state>/notify/events.json` behind the exact same fail-closed tailnet IP + `tailscale whois` `[tap] devices` allowlist, showing live approval prompts, `needs_me` questions (including `RUN:` commands, free-text notes, and optional structured review cards under `cards/<bead>/`), pending checked execution plans (approved via two-step confirm+POST with signed one-time nonces bound to digest and device), and ready-to-merge PRs. `GET` never mutates state. See [docs/approval-taps.md](approval-taps.md).
- **Commands only you can run** (a classifier denial, an interactive login, a production change) come back as a `RUN: <command>` note on a `needs_me` bead. The sidebar shows `needs you · run command`, the coordinator relays it ready to paste after `!`, and `p` in the board copies it. When you've run it the worker notes `RAN: <command> → <result>`. A `RUN:` only counts while it's one of the bead's last two notes, so an answered command is never offered again.
- **PRs** are found by branch name or by a PR link in the bead's notes, so a bead worked on a differently named branch is still followed.
- **Actions runs** linked in a bead's notes (the latest three) are followed. The worker is told when one succeeds and to continue, and when one fails you're notified and the worker is told to investigate. A running workflow shows on the thread's state line.
- **Watches.** `quartermaster watch` attaches read-only external conditions (`gh-release`, `gh-pr`, `gh-run`, `http`, and opt-in `cmd`) to any non-closed bead. The ticker checks due watches with bounded concurrency, retires watches on closed or expired beads, records one-shot `watch_triggered` inbox events, bead notes and journal entries, and optionally wakes an idle non-`needs_me` worker with an automated non-approving notice. Active watches show in `quartermaster context`. See [docs/watches.md](watches.md).
- **Async coordinator jobs.** `quartermaster job` provides a durable, state-dir-backed async job queue (`jobs/<id>/job.json` + fsynced `events.jsonl`) for the eight coordinator gate verbs (`MERGE`, `DISPATCH`, `CLOSE`, `HOLD`, `RESUME`, `STATUS`, `STOP`, `ANSWER`), with idempotency keys (`--key`), at-most-once answer claims, non-expiring `parked` waits on `needs_me` approvals, crash-window reconciliation in the ticker, and `qm-status` result retrieval without a live coordinator session or extra daemon. See [docs/jobs.md](jobs.md).
- **`rolling-out`.** A worker adds this label when steps remain after its PR merges. The thread then shows **rolling out** instead of **merged**, and the merge prompt says to carry on rather than close.
- **Orphan finisher sweep.** Every `[orphan_finish] interval_seconds` (default 300s), the ticker runs a bounded sweep (`max_per_pass`, default 5) over non-epic `open` and `in_progress` beads with no live agent and no open child beads that have been untouched past `grace_seconds` (default 600s). Parent beads with open children are never classified as `merged` or swept as orphans. When a bead's work ends at its own merged PR (no `rolling-out`, no noted runs, no remaining work noted) and its autonomy check for `close` (class 3) passes, the ticker closes it, removes its clean merged worktree via `resolve`, and emits a deduplicated `auto_closed` event. When a bead is labelled `rolling-out` with all noted post-merge runs completed, requires verification, has work remaining, is below autonomy level 3, or fails to close, the ticker emits a deduplicated `orphan_finish` inbox item naming the bead, PR/runs, and suggested `quartermaster close` or `quartermaster resume` command without retrying infinitely.
- **Blocker-cleared wakeup.** Across ticks, the ticker tracks `blocks` dependencies (`quartermaster task dep`) and upstream/waiting PR URLs referenced in a bead's notes or `gh-pr` watches. When a blocking bead transitions to `closed` or a referenced PR transitions to `MERGED`, it emits a deduplicated `unblocked` event. If the bead has a live idle worker (at rest, not `needs_me`, not held/headless/parked/relaunching) and its autonomy level reaches class 3 (`wake`), the ticker wakes the worker once with the exact cleared blocker (closed bead ID or merged PR URL and commit SHA) and records an `AUTO:` note; otherwise it surfaces `unblocked` to the coordinator inbox. Deduplication state persists in `state.json` across ticker restarts.
- **Headless inbox runner (opt-in).** When `[inbox_runner] enabled = true` (default `false`), the ticker asynchronously launches a single-flight headless coordinator turn for allowlisted non-human-gated inbox items (`ready_for_review`, `review_bump`, `orphan_finish`, `merged`, `closed`, `unblocked`, `checks_failing`, `likely_stale`) once items age past `idle_seconds` and the interactive coordinator is idle past `idle_seconds` or closed — skipping safely whenever the interactive TUI is working or had recent input. Enforces an exclusive `flock` (`inbox-runner.lock`), cooldown, process-group timeout, and persisted per-file `max_attempts` cap (`inbox-runner.json`). Inspect or trigger with `quartermaster inbox-runner status [--json]` and `quartermaster inbox-runner run [--dry-run]`; disable anytime with `enabled = false`. See [docs/inbox-runner.md](inbox-runner.md).
- **Outbound notification sinks and durable event feed.** Sanitized ticker milestones, blockers (including `class` on `needs_me` items), and headless inbox runner outcomes are recorded automatically into a bounded durable ring buffer (`<state>/notify/events.json`, mode `0600`, last 500 events with monotonic `seq`) — even when `[desktop] enabled = false` and no outbound sinks are configured — served via `GET /events?since=<seq>&limit=<N>&event=<kinds>` on the fail-closed tailnet tap server and inspectable locally via `quartermaster notify events [--since <seq>] [--limit <N>] [--event <kinds>] [--json]`. You can also configure opt-in `[[notify.webhooks]]` (JSON envelope or plain text, with `url_env` and `header_envs` so secrets stay out of `config.toml`) and `[[notify.commands]]` (direct argv without shell, JSON on stdin, process-group timeout) under `[notify]` to push notifications independently of `[desktop] enabled = false`. Delivery state and per-sink cooldown queues persist atomically in `<state>/notify/status.json` (0600) so bursts coalesce without dropping across restarts. Inspect or test with `quartermaster notify status [--json]` and `quartermaster notify test [--sink <name>]`. See [docs/notifications.md](notifications.md).
- **Bot reviews** (Codex, CodeRabbit and other GitHub Apps) are told apart from human ones. Both go to the worker; only a human review notifies you.
- **Resume.** Herdr restarts don't relaunch agents. `quartermaster resume` restarts each claimed bead's agent in its worktree (or role dir) with `claude --continue`, `codex resume --last`, `muse resume --last`, `pi --session-id <bead>` (the bead's own pi session, by id) or `agy --continue`, as whichever agent claimed it. `quartermaster context` lists resumable threads, stale claims (in progress, no agent, worktree or PR, untouched 7 days) and other claims separately.
- **Several repos.** Beads labelled `repo:<name>` work in that repo from `repos`; everything else uses `repo`. Dispatch refuses a name that isn't configured.
- **Linear (opt-in).** When `tracker = "linear"`, the bead's issue key comes from its title, or from a `Linear:` note (any note, if `linear_prefixes` is set). It goes in the brief and at the end of the sidebar row. `quartermaster context` lists where each issue should be (In Review while its PR is open, Done once merged) and flags PR titles missing the key.
- **Choosing the agent.** `worker_agent = "auto"` picks Codex only when both agents' usage readings are under 6 hours old and Codex has more left; otherwise Claude. It never picks Muse, pi or agy, which record no usage reading to compare; ask for them with `--agent muse|pi|agy` or `worker_agent = "muse"`, `"pi"` or `"agy"`. See [docs/agents.md](agents.md).
- **Sweep** lists linked worktrees whose PR merged, whose bead is closed, or that git reports prunable. `--yes` removes only the ones that are clean, fully pushed, have no agent in them and whose bead isn't still active. It deletes a local branch only when its PR merged.
- **Stale beads.** Every `verify_minutes` (hourly) the ticker re-checks open beads that have no agent and haven't been touched for `stale_days` (3), looking for evidence their work is already done:
  1. the bead's Linear issue is Done or Canceled (only when `tracker = "linear"` and `LINEAR_API_KEY` or `linear auth login` is available in the ticker's environment);
  2. every PR its notes link is merged, none open;
  3. merged PRs since it was opened mention its Linear key or id, and no more than three beads;
  4. for a bug, the code it quotes was on the default branch when it was opened and none of it is now (a local `git grep`);
  5. a closed bead has the same title, or the same Linear key outside its own family (parent, siblings, children, the same root id).

  Strong evidence closes the bead with a reason citing it, but only at autonomy level 3 or above: (2) when one of the merged PRs is its own (noted `PR: <url>`, or from its branch); and (4) once a run it links has failed and a later run of that workflow passed. Neither closes a bead whose title is rollout-shaped or whose notes after the last PR say work remains ("remaining", "follow-up", "OPEN", "keep open", ...). A `rolling-out`, `needs_me`, `blocked` or epic bead, or one with open children, is never closed. Everything else becomes a `likely_stale` inbox item for the coordinator; a closed one, `auto_closed`.

  A rejected verdict stays rejected: a note saying "likely_stale rejected" or "keep open", the `stale-rejected` label, or verify's own close note on a reopened bead sets aside the evidence present then, and only evidence that appears later counts.

  Passes are incremental. Each starts with one Linear query (if enabled), one GitHub GraphQL query (the linked PRs' state and head, and per repo whose default branch moved, the PRs merged since the last pass, matched against beads locally) and a `git fetch` per repo. A bead is rebuilt only when one of those inputs changed, its bead changed, or its daily full re-check is due (description, per-bead search, failed-run lookup). Only those extra GitHub calls count against `verify_max`; beads over it wait for the next pass. A pass is skipped while fewer than `gh_min_remaining` GraphQL points are left this hour, since the limit is shared with every agent. A verdict is written to the inbox once and again only when it changes. `quartermaster verify` shows what a pass would do; `quartermaster verify <bead>` checks one bead in full.
- **Reporting.** `quartermaster report` prints beads closed in the window with their close reasons and PRs, your PRs merged without a bead, open PRs in flight, and `needs_me` beads with their latest note.
- **The sidebar sort** is a Herdr agent view owned by `plugin:quartermaster`: the coordinator first, with a row summarising what it has to deal with (`coordinator · 2 need you · 1 review · 3 inbox`), then threads by state (needs you first), then agents that aren't on a bead. Herdr drops the view when the plugin is unlinked, uninstalled or disabled.

State lives in `~/.local/state/quartermaster/`: `state.json` (the ticker's memory of each thread), `inbox/` and `inbox/done/` (events), `outbox/` (briefs waiting for an agent), `coordinator/` (its folder), `ticker.log`, `digest.md` and `digest-state.json` (the last digest and what it remembers), and `board.json` (the beads the board last loaded, for its first paint).

## Your first ten minutes

Once installed and configured (see [docs/quickstart.md](quickstart.md) and [docs/commands.md](commands.md#herdr-keys-and-sidebar)), the first ten minutes look like this:

1. **Install and configure it.** `quartermaster store init` initializes the task store, and `quartermaster configure` points quartermaster at your repo.
2. **Open the coordinator** with `prefix+shift+j` (or `quartermaster coordinator`). It starts in a folder of its own, reads `quartermaster context` and gives you a status. The first time, your agent may ask whether to trust that folder; say yes.
3. **Give it something small.** "Add a `--json` flag to the `export` command." It creates a bead, proposes one thread and waits.
4. **Say go.** A new workspace opens with a worktree on `<prefix><bead>-add-a-json-flag`, and an agent named after the bead starts and gets its brief. Its row appears in the sidebar as **working**.
5. **Leave it.** When the worker opens a PR it notes the link on the bead, and from then on the ticker follows it. You'll see **review · PR #N** when it's ready for you.

## A day with quartermaster

What this looks like on a real working day for someone who owns a service and its infrastructure. Bead ids, PR numbers and names are made up.

**9:00: catching up.** You open the coordinator and ask where things stand. It runs `quartermaster context`, which starts like this (trimmed):

```text
1 needs you · 1 checks failing · 2 idle

## Inbox (unhandled; `quartermaster inbox done [bead...]` when dealt with)
- 02:14 app-8zk4 [closed] app-8zk4 closed after PR #402 merged; run `quartermaster resolve app-8zk4` to remove its worktree
- 04:40 app-c71m [checks_failing] PR #405 checks failing: integration-tests

## Threads (bead · state · agent)
- app-3fq1 · needs you · claude idle · Roll the new retry policy out to the worker fleet
  question: Staging has been clean for 12h. Roll to all regions at once, or one region first?
- app-c71m · checks failing · PR #405 (integration-tests) · claude working · Upgrade the HTTP client library
```

Overnight, #405's integration tests failed. The ticker already told that worker, and it's fixing them, so there's nothing for you to do there. #402 merged, and its worker verified the change and closed its bead. You answer the one question: "One region first, then the rest after an hour of clean metrics." The coordinator passes that to the worker, which resets its bead to `in_progress` and carries on. Then the coordinator runs `quartermaster resolve app-8zk4`, which removes the merged thread's worktree and branch.

**9:20: new work from yesterday's incident.** You paste your incident notes: a DNS resolver saturated under load, requests timed out, and the existing alerts said nothing because they watch error rates, not demand. You want an alert on resolver request rate, the connection timeout in the API service raised to match its retry budget, and a timeline written up for the postmortem.

The coordinator creates a parent bead with three children. It notes that the postmortem should cite the alert's threshold, so it adds a dependency and proposes:

> Start now: **app-q2d8** (resolver request-rate alert) and **app-q2d9** (API connection timeout). **app-q2da** (postmortem timeline) waits on app-q2d8. Claude for both? Go?

You say go. Two workspaces open, each on its own branch and worktree, and both rows show **working**.

**10:30: the ticker does the chasing.** The alert worker opens PR #411 and notes the link on its bead. The PR's lint check fails, and the row turns red: **checks failing · PR #411 (lint)**. You don't touch it. Once the worker has sat idle for a minute, the ticker sends it the failing check. It fixes the lint error and pushes, and the row goes back to **working**, then **review · PR #411 checks running**.

On the timeout PR a teammate asks for the new value to be configurable rather than hard-coded. The ticker sees the new review and hands it to that worker, which makes the change, replies on the thread and pushes. You found out from the sidebar, not by refreshing GitHub.

**11:15: a worker needs you.** The alert worker wants to run the dry run of the alert rules against production metrics, and its agent stops at a permission prompt. That's **needs you** at the top of the sidebar. You press `↵` on its row in the board, look at the command, approve it, and go back to what you were doing.

**13:00: one-offs.** A colleague posts a bead id in chat: an intermittent test failure that needs a look. You copy it and press your focus-clipboard key (`quartermaster.focus-clipboard`), and a worker starts on it without going through the coordinator. Anything with a bead can be started from the clipboard or from the board (`prefix+j`, then `c` for Claude, `x` for Codex, `m` for Muse, `i` for pi, or `t` for agy).

**15:30: things land.** #411 is approved and merged. Its row shows **merged**, and the ticker tells the worker, which checks that the rule actually loaded and then closes `app-q2d8`. That unblocks the postmortem bead; the coordinator mentions it in its next status and, when you say so, dispatches it with the alert's final threshold already in the bead notes.

**17:30: wrapping up.** You ask the coordinator what's left. Two threads are in review and one is idle waiting on a teammate. On the board you press `n` on two ready beads to mark them `next` for tomorrow. One lesson from the day, that the resolver needs alerts on demand as well as errors, goes into `quartermaster memory set`, so every future worker that runs `quartermaster task prime` at start-up sees it.

Nothing about the day lived in your head or a scratch file: every thread's state, question, PR and lesson is in beads, and the next morning starts with the same `quartermaster context`.

## See also

- [Interactive board & Decision Queue](board.md) and [board keybindings & tidy view](commands.md#the-board)
- [Configuration & autonomy dial](configuration.md)
- [CLI commands & Herdr setup](commands.md)
- [Agents & worker roles](agents.md)
- [End-to-end delivery loop (review ping-pong & chained rollouts)](workflow-delivery-loop.md)
- [Multi-model planning councils](council.md)
- [Shift handoffs & resource locks](shift-handoff.md)
