# Standing scheduled missions

Standing schedules (`[schedules.<name>]` in `config.toml` + `qm-schedule-runner`
driven by systemd timers) let Quartermaster own recurring operational work safely —
nightly post-mortem distillation, daily/weekly reports, or periodic sweeps —
without a resident ticker daemon and without piling up duplicate tasks.

## Rust oneshot runner and systemd timers (v1)

In the Rust reimplementation, the resident ticker is dropped. Each recurring
schedule fires from a systemd user timer invoking the oneshot runner once:

- Template oneshot service: `systemd/quartermaster-schedule@.service`
  (`ExecStart=%h/.local/bin/qm-schedule-runner run %i`, `Type=oneshot`,
  `KillMode=process`)
- Per-schedule timers under `systemd/`:
  - `quartermaster-schedule-daily-distill.timer` (`06:30 America/New_York`, daily)
  - `quartermaster-schedule-daily-infra-report.timer` (`23:30 America/New_York`, daily)
  - `quartermaster-schedule-infra-pr-review.timer` (`*:00 America/New_York`, Mon–Fri)
  - `quartermaster-schedule-infra-team-update.timer` (`07:00 America/New_York`, Mon)
  - `quartermaster-schedule-resolve-linear.timer` (`09:00 America/New_York`, Mon–Fri)

Inspect, dry-run, or manually trigger one schedule from the CLI:

```sh
quartermaster schedules                                        # list configured schedules + qm.schedule_runs watermarks
qm-schedule-runner list --json                                 # machine-readable JSON array
qm-schedule-runner run daily-distill --dry-run                 # read-only preview (zero DB, git, or Herdr mutations)
qm-schedule-runner run daily-distill --dry-run --json          # JSON preview
qm-schedule-runner run daily-distill --no-dispatch             # create task + record run without opening a Herdr pane
qm-schedule-runner run daily-distill                           # run once (dedup, create, dispatch Herdr pane, record run, exit)
qm-schedule-runner run daily-distill --force                   # run even when enabled = false (active-task dedup still applies)
```

Each invocation runs once and exits:
1. Reads `[schedules.<name>]` from `config.toml` (falling back to
   `~/.config/quartermaster/schedules/<name>.md`) and splits any `## Acceptance`
   section into first-class `acceptance_criteria`.
2. Atomically enforces active-task deduplication (`schedule:<name>`) under a
   per-schedule PostgreSQL advisory lock so concurrent fires never pile up
   duplicate tasks.
3. Records the outcome (`dispatched`, `created`, `skipped_active`, `disabled`,
   `error`) in `qm.schedule_runs` and `qm.events`.
4. When `auto_dispatch = true`, claims the task, prepares a git worktree or
   isolated worktree-free role directory (`worktree = false` / built-in
   `reviewer`, `investigator`, `rollout`), launches a Herdr pane with
   `QUARTERMASTER_TASK=<id>` armed, delivers the prime brief, and exits.

## Review hand-off and reconciler

Scheduled workers run with `QUARTERMASTER_TASK=<id>` set, so they cannot
self-close (`close --eval` refuses self-review and `close --attest` is
operator-only). When a worker finishes, its brief instructs it to record
evidence notes and leave a `READY FOR VERIFICATION: <summary>` note (or set
status `needs_me` with a question when operator input is required), and NOT to
call `review start`, `close --eval`, or `close --attest` itself.

Hand-off is decoupled from `qm-schedule-runner` so schedule ticks keep their
configured cadence and `skipped_active` stays untouched. Instead, a separate
short-interval oneshot reconciler runs inside `qm-cli`:

- Oneshot service: `systemd/quartermaster-schedule-reconcile.service`
  (`ExecStart=%h/.local/bin/quartermaster schedules reconcile`,
  `Type=oneshot`, `KillMode=process`)
- Timer: `systemd/quartermaster-schedule-reconcile.timer` (`*:0/5`, every
  5 minutes)

```sh
quartermaster schedules reconcile                 # hand off ready workers & alert on stuck tasks
quartermaster schedules reconcile --dry-run       # preview actions without mutating Herdr or Postgres
quartermaster schedules reconcile --json          # machine-readable report
```

Each reconcile pass:

1. Acquires a dedicated session-level PostgreSQL advisory lock
   (`schedule_reconcile:global`). Overlapping timer/manual runs exit cleanly
   with `skipped_locked: true` instead of double-starting reviews or
   duplicating alerts.
2. Scans all non-closed tasks carrying a `schedule:*` label and never closes
   tasks itself (preserving the no-self-review invariant).
3. Starts an independent review **in-process** (via `review start` with an
   internal `allow_idle_worker` option; no subprocess shelling out) only when
   the worker pane is `idle`, `done`, or `exited` **and** has a current-round
   `READY FOR VERIFICATION` note strictly newer than the latest work dispatch
   and latest review verdict. No elapsed-time grace from dispatch is used, so a
   long-running worker that pauses briefly between turns does not get a
   premature reviewer.
4. Detects stuck scheduled tasks and emits deduplicated `STUCK ACTIVE:` notes
   and `schedule.stuck` events on transition only (never repeating on every
   tick and never writing extra `schedule.evaluated` events or
   `PR:`/`RUN:`/`RAN:` evidence pointers):
   - `task_open` / `dispatch_failed_open` — scheduled task left `open`
   - `task_blocked` — scheduled task in `blocked`
   - `worker_blocked` / `worker_exited_without_readiness` / `no_work_dispatch`
   - `reviewer_idle_without_verdict` / `reviewer_blocked` / `reviewer_exited_without_verdict`
     — reviewer pane stopped without recording a verdict (not treated as still running)
   - `changes_requested_stalled` — reviewer requested changes and no worker is
     active or re-ready after the verdict
   - `review_escalated` / `awaiting_attestation` / `review_passed_unclosed`
   - `review_start_failed` — in-process review launch returned an error
5. Clears the active stuck alert (`schedule.stuck_cleared`) if the task later
   resumes active work or has an independent review started.

Stuck scheduled tasks (including `open`, `blocked`, and `escalated` tasks even
before the next reconciler tick) are surfaced in both `quartermaster catchup`
and `quartermaster schedules`, including `--json`. Tasks paused in `needs_me`
are left for the existing operator queue without `STUCK ACTIVE:` alerts.

## Quick examples

Add `[schedules.<name>]` tables to `~/.config/quartermaster/config.toml`:

```toml
[schedules.nightly-flake-sweep]
cron = "0 2 * * *"
timezone = "America/New_York"
repo = "app"
title = "Nightly flaky-test sweep"
description = """
Run the flaky-test reproduction suite on main, summarize any new flakes, and open a targeted fix PR when a root cause is clear.

## Acceptance
- Latest flaky-test report is recorded in task notes.
- Any identified flake has a minimal fix PR or a clearly scoped follow-up task.
"""
role = "investigator"
priority = 2
labels = ["quality"]
lock = "flake-sweep"
auto_dispatch = true

[schedules.weekly-hygiene]
every = "168h"
title = "Weekly repository hygiene check"
description_file = "~/prompts/weekly-hygiene.md"
priority = 3
labels = ["maintenance"]
auto_dispatch = false

[schedules.weekly-distill]
cron = "0 9 * * MON"
timezone = "UTC"
title = "Weekly post-mortem distillation review"
description = """
Follow the distill skill (`~/.local/state/quartermaster/skills/distill/SKILL.md`) over the last 7 days.

## Acceptance
- A `DISTILL:` note lists the patterns kept and dropped, with evidence.
- Nothing was applied: config, rule and memory changes are proposed in the note for the operator.
"""
role = "investigator"
priority = 3
labels = ["maintenance", "distill"]
auto_dispatch = false
```

Inspect, dry-run, or manually trigger schedules with the oneshot runner:

```sh
quartermaster schedules                               # tabular status + qm.schedule_runs watermarks
qm-schedule-runner list --json                        # machine-readable JSON array
qm-schedule-runner run nightly-flake-sweep --dry-run  # read-only preview with zero mutations
qm-schedule-runner run nightly-flake-sweep --force --dry-run
qm-schedule-runner run nightly-flake-sweep --force --actor human
```

## Configuration (`[schedules.<name>]`)

Schedule names must match `^[a-z0-9][a-z0-9_-]*$`. Every schedule is validated strictly on config load.

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | bool | `true` | Set `false` to pause a schedule without deleting its table. |
| `cron` | string | `""` | Standard 5-field cron expression (`min hour dom mon dow`). Mutually exclusive with `every`. |
| `every` | string | `""` | Positive Go duration string (`>= 1m`, e.g. `"6h"`, `"24h"`, `"168h"`). Mutually exclusive with `cron`. |
| `timezone` | string | local TZ | Optional IANA timezone name (e.g. `"UTC"`, `"America/New_York"`, `"Asia/Tokyo"`). |
| `repo` | string | `""` | Optional repository key configured under `[repos]`; adds `repo:<name>` label. |
| `title` | string | *(required)* | Single-line title for the created task. |
| `description` | string | `""` | Inline task description text. |
| `description_file` | string | `""` | Optional `~`-expanded path whose contents are appended to the task description. Fails closed if unreadable when firing. |
| `role` | string | `""` | Optional built-in or configured `[roles.<name>]` role; adds `role:<name>` label. |
| `agent` | string | `""` | Optional worker agent override (`claude`, `codex`, `muse`, `pi`, `agy`, or `auto`). |
| `priority` | int | `2` | Task priority (`0`–`4`). |
| `labels` | `[]string` | `[]` | Extra task labels. Quartermaster always adds `schedule:<name>`. Forbidden: `schedule:*` and dial-era labels. |
| `lock` | string | `""` | Optional shared resource lock name; adds `lock:<name>` label. |
| `auto_dispatch` | bool | `false` | `false` creates the open task and emits `schedule_created`. `true` dispatches it; a tripped breaker leaves the task open and emits `schedule_due`. |

### Cron and interval semantics

- **5-field cron (`min hour dom mon dow`):** supports `*`, `*/N`, `a`, `a-b`, `a-b/N`, `a/N`, comma lists, 3-letter month/weekday names (`JAN`–`DEC`, `SUN`–`SAT`), and `0` or `7` for Sunday.
- **Day-of-month / day-of-week matching:** follows standard POSIX/Vixie cron rules — when both `dom` and `dow` are restricted (neither is `*`), a day matches if either `dom` or `dow` matches. Impossible calendar dates (such as `0 0 31 2 *`) are rejected at config load.
- **DST and leap years:** evaluated monotonically in the schedule's IANA timezone, skipping nonexistent spring-forward wall-clock minutes and handling leap days cleanly.
- **Intervals (`every`):** a newly configured `every` schedule is due on its first evaluation, then every `every` duration thereafter (`last_fired_at + every`). Editing a `cron` expression or `timezone` re-anchors to the next matching slot without retroactively firing past slots.

## Safety guarantees

### Strict active-task deduplication

Quartermaster always labels scheduled tasks with `schedule:<name>`. Before creating a task, it scans all non-closed tasks (`open`, `in_progress`, `needs_me`, `blocked`) for `schedule:<name>`. If any active task exists:

- No new task is created and no worker is dispatched.
- The outcome is recorded as `skipped_active` with the active task ID.
- Even `quartermaster schedule run <name> --force` enforces active-task deduplication so recurring jobs never pile up duplicate work.

### The schedule is the authorization

Writing a schedule is the decision to run that mission, so dispatch does not re-check it against a number:

- **`auto_dispatch = false` (default):** creates the open task and emits a `schedule_created` inbox event for the coordinator.
- **`auto_dispatch = true`:** creates and dispatches the task with the schedule's configured `agent` and `role`. A tripped circuit breaker, or an autoresearch mission with no spend bound, leaves it `open`, emits `schedule_due` saying why, and records `held`.
- **How far the worker goes** comes from the mission text and the repository profile in its brief, with the usual stop lines. If a mission should approve low-risk pull requests, say so in its description; there is no action allowlist to keep in sync with it.
- Retired `autonomy` and `allow_actions` keys fail config load, so a schedule cannot look capped when it is not.
- **Operator override:** `quartermaster schedule run <name> --force --by <operator>` dispatches as the operator, still honoring active-task deduplication.

### Inbox lifecycle

Both `schedule_created` and `schedule_due` inbox items stay visible in the coordinator inbox while the scheduled task remains `open`, and are archived automatically by `reconcileInbox` once the task is dispatched or closed.

### Durable state and zero-churn ticker integration

- State is persisted atomically (temp file + rename under `<state dir>/schedules.lock`) in `<state dir>/schedules.json`, recording `last_fired_at`, `last_bead_id`, `last_outcome` (`created`, `dispatched`, `skipped_active`, `held`, `error`), `last_error`, and `next_due_at`.
- Inside `Ticker.once`, schedule checks are throttled to at most once per minute. When no schedules are configured or no schedule is due, the ticker spawns **zero subprocesses** and performs **zero disk writes** (neither `schedules.json` nor `schedules.lock` is touched).
- Corrupt `schedules.json` files fail closed rather than silently resetting state and double-firing schedules.
- Every evaluation outcome is audited in `<state dir>/journal.jsonl` under kind `"schedule"`.
