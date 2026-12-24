# Phase 5: Review Loop, Systemd Schedule Runner, and Sibling Messaging Lite

Phase 5 delivers three components on top of the clean-slate `qm` schema (now at
migration `0002`), Phase 3 close/verification, and Phase 4 prime/dispatch/focus.
Everything remains a one-shot CLI act, a systemd timer firing a oneshot binary,
or a Postgres store record read on a later session: no daemon, no ticker, no
polling loop, no coordinator/desk LLM layer, and no pi-rpc transport.

## Part 1 — Review loop (`quartermaster-rs review`)

Built directly on Phase 3's `close --eval` and Phase 4's `prime --verify` /
Herdr dispatch without adding a second evaluation store or verifier subprocess
chain:

- **`quartermaster-rs review start <id> [--head <sha>] [--role <role>] [--reviewer-actor <actor>] [--agent <kind>] [--model <model>] [--max-rounds N] [--reset] [--no-dispatch] [--focus] [--json]`** (alias `request`):
  - **Live-worker observation (never intervention):** checks Herdr for the
    task's worker first. If a genuinely live worker is running, reports
    `worker_running` with its observed workspace/pane/status and exits `0`
    without clearing the claim, killing the worker, reclaiming, or forcing a
    review.
  - **Claim preservation & self-review refusal:** never clears the worker's
    claim (`claimed_by`). Refuses any review whose `reviewer_actor` matches the
    task's `claimed_by` or latest `work`-mode dispatch actor.
  - **Fresh reviewing session:** opens/reuses a round in `qm.review_loops` /
    `qm.review_rounds` (head-SHA deduplicated) and launches a fresh Herdr pane
    under a distinct agent name (`rev-<task>-r<round>`), with
    `QUARTERMASTER_TASK=<id>` (keeping the Phase 3 worker attestation fence
    armed), `QUARTERMASTER_ACTOR=<reviewer_actor>`, and the Phase 4
    `prime --verify` brief + 1:1 `EvaluationSkeleton`.
- **`quartermaster-rs review ask <id> <question>... --flagging <finding> [--default <text>] [--within <dur>] [--actor <reviewer>] [--no-doorbell] [--json]`**:
  - Reviewer-asks-before-flagging via the Part 3 `qm.messages` store
    (`kind = 'review_question'`). Enforces an active pending round, distinct
    reviewer actor, mandatory `--flagging`, mandatory default
    (`"I'll flag it as written"`), and at most one question per review round
    (enforced by DB unique index on `round_key`).
  - Optionally rings the worker's live pane with a strictly one-line pointer
    (never the payload).
- **`quartermaster-rs review verdict <id> --eval <file|-> [--head <sha>] [--summary ...] [--later ...] [--weak <why>] [--suggest ...] [--reason ...] [--actor <reviewer>] [--no-doorbell] [--json]`**:
  - Consumes Phase 3's exact `EvaluationInput` JSON through the shared
    transactional `evaluate_close_in_tx` path (also enforcing self-review
    refusal on direct `close --eval`!).
  - **Passed:** writes a `verified` close verdict, closes the task, marks the
    review loop `can_merge`, and cites any round `review_question` exchange
    beside the verdict.
  - **Failed:** keeps the task open, records `cannot_merge`, routes findings to
    the worker via Part 3 `tell` (plus optional one-line doorbell), or
    escalates to `needs_me` if a positive `max_rounds` cap is reached.
  - **Unverifiable (operator-only attestation):** NEVER auto-attests and NEVER
    routes to the worker. Marks the loop `escalated` (`awaiting operator
    attestation`) while keeping task status `open`/`in_progress` so the
    operator's `close --attest` works immediately; `catchup` surfaces the task
    in its **Awaiting operator attestation** section.
- **`quartermaster-rs review status [id] [--all] [--json]`**:
  - Read-only inspection of one task's loop/rounds (including attached
    `review_question` exchanges with lazy deadline projection) or all active
    review loops.

## Part 2 — Schedules as systemd timers (`qm-schedule-runner` + `systemd/`)

- `qm-schedule-runner` executes one schedule once (`qm-schedule-runner run <name>`)
  and exits (plus `qm-schedule-runner list [--json]`):
  - Reads `[schedules.<name>]` from `config.toml` (falling back to
    `$QM_SCHEDULES_DIR/<name>.md`) and splits `## Acceptance` into
    `acceptance_criteria`.
  - Writes on non-dry-run runs (the `QM_ALLOW_LIVE_WRITES` guard was retired
    after cutover); `--dry-run` is strictly read-only on `Store`.
  - Atomically enforces active-task deduplication (`schedule:<name>`) under a
    per-schedule Postgres advisory lock (`skipped_active` when any non-closed
    task carries `schedule:<name>`).
  - Supports both worktree-backed roles and worktree-free roles (`worktree = false`
    or built-in `reviewer`, `investigator`, `rollout` running in an isolated
    `0700` role dir under `$QM_STATE_DIR/roles/<agent>`).
  - Records every run in `qm.schedule_runs` + `qm.events`.
- Repo unit files under `systemd/` (NOT installed, NOT enabled, NOT fired):
  - `systemd/quartermaster-schedule@.service`
  - `systemd/quartermaster-schedule-daily-distill.timer`
  - `systemd/quartermaster-schedule-daily-infra-report.timer`
  - `systemd/quartermaster-schedule-infra-pr-review.timer`
  - `systemd/quartermaster-schedule-infra-team-update.timer`
  - `systemd/quartermaster-schedule-resolve-linear.timer`
  - `systemd/quartermaster-digest.{service,timer}` remain untouched and disabled.

## Part 3 — Sibling messaging lite (migration `0002_messages.sql`)

- Migration `0002_messages` adds `qm.messages` via the checksummed migration
  runner (`CURRENT_SCHEMA_VERSION = 2`), leaving `0001_initial.sql` byte-for-byte
  untouched.
- CLI verbs under `quartermaster-rs msg`:
  - `send` (alias `tell`), `ask`, `propose`, `answer`, `ack`, `broadcast`,
    `withdraw`, `claim` (riding `qm.leases` on `file:<sha256_16>`),
    `release-claim`, `handoff`, `pickup`, `show`, `list`, `settle`, `drain`, `hook`.
- **Delivery path:** `prime` (and dispatch briefs) surfaces pending tells, open
  questions, answered/defaulted outgoing questions, active ancestor plan
  broadcasts, pending/overdue handoffs, active sibling file claims, and folded
  sibling activity (replacing the dropped pushed sibling digest).
- **Hook-driven mid-turn steering (`msg hook` / `--urgent`):** outbound message
  writes (`send`, `ask`, `propose`, `answer`, `broadcast`, `handoff`, and review
  feedback) arm `<state_dir>/inbox-dirty/<task_id>` (`normal` or `urgent`).
  Harness hooks invoke `quartermaster msg hook --client <claude|codex|agy>
  --event <pre-tool-use|post-tool-use|pre-invocation>`: missing/non-urgent flags
  short-circuit with zero DB I/O, `PostToolUse` (Claude/Codex) and
  `PreInvocation` (`agy`) drain undelivered messages once into model context,
  and `PreToolUse` denies the next tool call once when an `--urgent` message is
  queued. Errors fail open so a DB hiccup never wedges a session.
- **Smart Herdr doorbell:** after a store write, `idle` live panes (never
  `blocked`/`stopped`/`failed`) receive a strictly one-line pointer via
  `herdr agent prompt` naming who, which task, message ID, and `msg show` —
  never the payload. `working` panes on hook-steerable harnesses (`claude`,
  `codex`, `agy`) skip terminal paste in favor of hook delivery.
- **Lazy deadline settlement:** read-only commands (`prime`, `catchup`,
  `msg show`, `msg list`, `review status`) project passed deadlines as
  `defaulted`/`expired` without mutating the store; the next write touching
  either task (or `msg settle`) materializes the transition and event durably.
