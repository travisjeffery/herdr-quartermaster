# Standing scheduled missions

Standing schedules (`[schedules.<name>]` in `config.toml` + `quartermaster schedule`) let Quartermaster own recurring operational work safely — nightly test-flake sweeps, weekly repository hygiene checks, or periodic dependency audits — without piling up duplicate tasks.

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

Inspect, dry-run, or manually trigger schedules from the CLI:

```sh
quartermaster schedule list                           # tabular status, cadence, next due, active task, last outcome
quartermaster schedule list --json                    # machine-readable JSON array
quartermaster schedule check --dry-run                # preview due schedules with zero task or state mutations
quartermaster schedule check --dry-run --json         # JSON preview of due schedules
quartermaster schedule check                          # evaluate due schedules once
quartermaster schedule run nightly-flake-sweep        # run if currently due
quartermaster schedule run nightly-flake-sweep --force --dry-run
quartermaster schedule run nightly-flake-sweep --force --by human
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
