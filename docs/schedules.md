# Standing scheduled missions

Standing schedules (`[schedules.<name>]` in `config.toml` + `quartermaster schedule`) let Quartermaster own recurring operational work safely — nightly test-flake sweeps, weekly repository hygiene checks, or periodic dependency audits — without piling up duplicate beads or bypassing the autonomy dial.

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
- Latest flaky-test report is recorded in bead notes.
- Any identified flake has a minimal fix PR or a clearly scoped follow-up bead.
"""
role = "investigator"
priority = 2
labels = ["quality"]
autonomy = 3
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
Run `quartermaster distill scan --since 7d` to refresh pending compounding proposals, summarize newly surfaced items in bead notes, and leave any Class 9 verifier_allow proposals for operator review in /inbox.

## Acceptance
- `quartermaster distill scan --since 7d` completed and its output is summarized in bead notes.
- No Class 9 verifier_allow proposal was applied without explicit operator approval.
"""
role = "investigator"
priority = 3
labels = ["maintenance", "distill"]
autonomy = 3
auto_dispatch = false
```

Inspect, dry-run, or manually trigger schedules from the CLI:

```sh
quartermaster schedule list                           # tabular status, cadence, next due, active bead, last outcome
quartermaster schedule list --json                    # machine-readable JSON array
quartermaster schedule check --dry-run                # preview due schedules with zero bead or state mutations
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
| `title` | string | *(required)* | Single-line title for the created bead. |
| `description` | string | `""` | Inline bead description text. |
| `description_file` | string | `""` | Optional `~`-expanded path whose contents are appended to the bead description. Fails closed if unreadable when firing. |
| `role` | string | `""` | Optional built-in or configured `[roles.<name>]` role; adds `role:<name>` label. |
| `agent` | string | `""` | Optional worker agent override (`claude`, `codex`, `muse`, `pi`, `agy`, or `auto`). |
| `priority` | int | `2` | Bead priority (`0`–`4`). |
| `labels` | `[]string` | `[]` | Extra bead labels. Quartermaster always adds `schedule:<name>`. Forbidden: `schedule:*`, `autonomy:*`, `autonomous`, `supervised` (use `autonomy` instead). |
| `autonomy` | int | *(unset)* | Optional per-bead `autonomy:N` cap (`0`–`[autonomy] max`; never `8` or `9`). |
| `allow_actions` | `[]string` | `[]` | Optional explicit action names from the autonomy action table (e.g. `["approve"]`) authorized for beads matching this schedule even above their standing level. Rejects empty/whitespace entries, duplicates, unknown actions, and class-9 meta/settings actions (`classifier`, `loosen-settings`). |
| `lock` | string | `""` | Optional shared resource lock name; adds `lock:<name>` label. |
| `auto_dispatch` | bool | `false` | `false` creates the open bead and emits `schedule_created`. `true` dispatches only when the autonomy check passes; otherwise leaves the bead open and emits `schedule_due`. |

### Cron and interval semantics

- **5-field cron (`min hour dom mon dow`):** supports `*`, `*/N`, `a`, `a-b`, `a-b/N`, `a/N`, comma lists, 3-letter month/weekday names (`JAN`–`DEC`, `SUN`–`SAT`), and `0` or `7` for Sunday.
- **Day-of-month / day-of-week matching:** follows standard POSIX/Vixie cron rules — when both `dom` and `dow` are restricted (neither is `*`), a day matches if either `dom` or `dow` matches. Impossible calendar dates (such as `0 0 31 2 *`) are rejected at config load.
- **DST and leap years:** evaluated monotonically in the schedule's IANA timezone, skipping nonexistent spring-forward wall-clock minutes and handling leap days cleanly.
- **Intervals (`every`):** a newly configured `every` schedule is due on its first evaluation, then every `every` duration thereafter (`last_fired_at + every`). Editing a `cron` expression or `timezone` re-anchors to the next matching slot without retroactively firing past slots.

## Safety guarantees

### Strict active-bead deduplication

Quartermaster always labels scheduled beads with `schedule:<name>`. Before creating a bead, it scans all non-closed beads (`open`, `in_progress`, `needs_me`, `blocked`) for `schedule:<name>`. If any active bead exists:

- No new bead is created and no worker is dispatched.
- The outcome is recorded as `skipped_active` with the active bead ID.
- Even `quartermaster schedule run <name> --force` enforces active-bead deduplication so recurring jobs never pile up duplicate work.

### Autonomy dial gating

Standing schedules never bypass the autonomy dial or silently raise autonomy:

- **`auto_dispatch = false` (default):** creates the open bead and emits a `schedule_created` inbox event for the coordinator.
- **`auto_dispatch = true`:** creates the bead, then checks Class 3 (`dispatch`, or the higher target/spend class required by `role:rollout` / `role:autoresearch`) against the effective standing level — clamped by `schedule.autonomy`, `[autonomy] max`, `autonomy-off` (`stopCap = 2`), and the rolling-hour dispatch budget.
  - If allowed, dispatches the worker with the schedule's configured `agent` and `role` and records `dispatched`.
  - If denied, leaves the bead `open`, emits a `schedule_due` inbox event explaining why auto-dispatch was held, and records `autonomy_denied`.
- **Never raises autonomy:** if `[schedules.<name>] autonomy = 5` is configured while the global dial is `L2`, the effective level stays `L2` and the created bead is clamped to `autonomy:2`.
- **No unattended L8/L9 or lease escalation:** `autonomy = 8` or `9` is rejected at config load, and if a global `L8` lease (active or not-yet-expired) is present when a schedule fires, Quartermaster ignores the lease, evaluates against the pre-lease standing global level (`Prev`, or `[autonomy] level` if unset, clamped to `min([autonomy] max, 7)`), and pins the created bead to that standing level so it never inherits or retains a lease escalation.
- **Schedule-scoped `allow_actions`:** When a standing mission needs one narrow action above its standing level (for example `allow_actions = ["approve"]` on a scheduled PR review mission capped at `L5`), configure `allow_actions` on `[schedules.<name>]` in `config.toml`:
  - Read strictly from `config.toml` — never from mutable bead labels or descriptions.
  - Matches only when the bead carries the single `schedule:<name>` label for that configured table (multiple distinct `schedule:*` labels or unconfigured names fail closed) and, if the schedule pins a role or repo, the matching sole `role:<role>` / `repo:<repo>` label.
  - Grants only explicit `--action <A>` checks (and matching enforced command actions) listed in `allow_actions`; generic `--class N` checks, bare checks, and other actions of the same class (such as `delete`, `secret`, or `apply`) remain gated at the bead's standing level.
  - Never permits class-9 meta/settings actions (`classifier`, `loosen-settings`) or any action whose resolved class reaches 9 (such as `[autonomy] merge_class = 9`), and always respects `quartermaster autonomy off`, `[autonomy] enabled = false`, circuit breakers, and `[autonomy.budget]`.
  - Audited in `journal.jsonl` and `AUTO:` notes with `schedule:<name> allow_actions` alongside the action's real impact class.
- **Operator override:** `quartermaster schedule run <name> --force --by <operator>` (e.g. `--by human`) authorizes dispatch as the operator while still honoring `schedule.autonomy` caps and active-bead deduplication.

### Inbox lifecycle

Both `schedule_created` and `schedule_due` inbox items stay visible in the coordinator inbox while the scheduled bead remains `open`, and are archived automatically by `reconcileInbox` once the bead is dispatched or closed. Both event kinds are also recognized in `[inbox_runner] kinds` if you explicitly opt in (they are not enabled by default).

### Durable state and zero-churn ticker integration

- State is persisted atomically (temp file + rename under `<state dir>/schedules.lock`) in `<state dir>/schedules.json`, recording `last_fired_at`, `last_bead_id`, `last_outcome` (`created`, `dispatched`, `skipped_active`, `autonomy_denied`, `error`), `last_error`, and `next_due_at`.
- Inside `Ticker.once`, schedule checks are throttled to at most once per minute. When no schedules are configured or no schedule is due, the ticker spawns **zero subprocesses** and performs **zero disk writes** (neither `schedules.json` nor `schedules.lock` is touched).
- Corrupt `schedules.json` files fail closed rather than silently resetting state and double-firing schedules.
- Every evaluation outcome is audited in `<state dir>/journal.jsonl` under kind `"schedule"`.
