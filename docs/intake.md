# Backlog intake

Intake (`[intake]` in `config.toml` + `quartermaster intake`) lets the ticker start eligible open backlog tasks on its own, by rule. Without it, a task starts only when the operator or the coordinator dispatches it; only scheduled missions and chained rollouts dispatch themselves. Intake is off by default. The rule itself is the operator's authorization: dispatch does not re-check it against a number, and the repository profile in the brief guides how far the worker goes.

## Quick example

```toml
[intake]
enabled = true            # default false: no pass runs and no state is written
max_active = 4            # start nothing while this many tasks have a working worker, however they were started
max_open = 8              # optional: start nothing while this many tasks intake started are still open
per_pass = 1              # tasks started per pass
interval = "5m"           # how often the ticker runs a pass (at least 1m)

[[intake.rules]]          # tried in order; a task takes the first rule it matches
name = "selected"
labels = ["next"]         # every label must be present
max_priority = 2

[[intake.rules]]
name = "app-bugs"
repos = ["app"]
types = ["bug"]
min_age = "24h"
exclude_labels = ["hold"]
role = "implementer"
add_labels = ["review:required"]
```

Try a rule set before turning it on, and inspect what the ticker did:

```sh
quartermaster intake                  # dry run: what the next pass would start, and why each other open task would not
quartermaster intake --json
quartermaster intake run              # one pass now, through the same gates (needs enabled = true)
quartermaster intake status [--json]  # the last pass, what it started, and tasks in failure backoff
```

The dry run works with `enabled = false` and writes nothing.

## Configuration

### `[intake]`

| Field | Type | Default | Description |
|---|---|---|---|
| `enabled` | bool | `false` | Turns the ticker's pass on. Off, nothing runs and no state is written; the dry run still reports. |
| `max_active` | int | `4` | A pass starts nothing while this many non-closed tasks have a **working** worker (however the task was started), and never starts past it. A worker mid-turn or still starting up counts; one at rest (idle, done, blocked at a prompt, parked) does not, so a worker waiting on review, CI or a decision leaves room. At least 1. |
| `max_open` | int | *(unset: no limit)* | A pass starts nothing while this many non-closed tasks carry intake's `auto-dispatched` label (tasks intake started that are not yet closed), and never starts past it. Bounds how much a quiet stretch can open, whatever the working count. At least 1 when set. |
| `per_pass` | int | `1` | The most tasks one pass starts. At least 1. |
| `interval` | string | `"5m"` | Go duration between passes, at least `1m`. |

### `[[intake.rules]]`

Rules are tried in order and a task takes the first one it matches. A task that matches no rule is never started.

| Field | Type | Default | Description |
|---|---|---|---|
| `name` | string | *(required)* | Unique, `^[a-z0-9][a-z0-9_-]*$`; a started task is labelled `intake:<name>`. |
| `labels` | `[]string` | `[]` | Every label must be on the task. |
| `repos` | `[]string` | `[]` | `[repos]` keys (or the default repo's directory name) the task belongs to. A `repo:` label naming no `[repos]` key matches none. |
| `types` | `[]string` | `[]` | Issue types; a task with no type counts as `task`. |
| `max_priority` | int | *(unset)* | Priority at most this number (0 is highest), 0 to 4. |
| `min_age` | string | `""` | Created at least this long ago (`24h`, `3d`, `1w`). A task with no created time never matches. |
| `exclude_labels` | `[]string` | `[]` | None of these may be on the task. |
| `role` | string | task's `role:` label, else `implementer` | Dispatch role (built-in or `[roles.<name>]`). |
| `agent` | string | role's agent, else `worker_agent` | Worker agent. |
| `add_labels` | `[]string` | `[]` | Put on the task before it is dispatched. |

A rule needs at least one of `labels`, `repos`, `types` or `max_priority`: one without would match the whole backlog. Config load refuses a rule with no selector, an empty or duplicate name, an unknown key in `[intake]` or a rule, a bad `interval` or `min_age`, a retired `level` key (profiles replace rule caps; see docs/design/task-authority.md), `max_active`, `max_open` or `per_pass` below 1, a `repos` entry that is not a `[repos]` key, an unknown `role` or `agent`, and `add_labels` that would change its dispatcher (`next`, `autonomous`, `supervised`, `autonomy:*`, `schedule:*`, `role:*`, `rollout-target:*`) or that are intake's own (`auto-dispatched`, `intake-failed`, `intake:*`).

## Eligibility

These guards always apply and cannot be configured. A task is considered only when all of them hold:

- status `open`, with no assignee;
- ready: no open blocker, not deferred (`defer_until` in the future), not snoozed;
- no `needs:` label, and no `lock:` label held by an `in_progress` task (what dispatch refuses without `--force`);
- a non-empty `## Acceptance` section, read as the verifier reads it (bullet items under the heading). This is the eval gate: a task with nothing to verify is never started automatically;
- not a parent with open children;
- no `schedule:*` label and not a chained `role:rollout` task (schedules and the blocker wakeup dispatch those);
- not already labelled `auto-dispatched` or `intake-failed`.

Intake re-reads each task just before it starts it, and runs every guard again on what it reads.

## What can still hold a task

Eligibility, capacity and backoff are the guards. Beyond them intake holds a task only for an unresolvable role, an autoresearch campaign with no spend bound (money is a stop line, and the bound is what authorizes it), or a tripped circuit breaker. A held task is skipped and journaled once per reason, with no inbox item, and a breaker refusal is not a failure.

There are no rule level caps. If work a rule starts should stop at the pull request, that belongs in the repository's profile, where the worker reads it in words; the dry run's PROFILE column shows which profile each task would get.

## A pass

- **Order:** rule order, then priority, then oldest created.
- **Capacity:** the pass starts nothing when the number of tasks whose worker is working is at or above `max_active`, when `max_open` is set and the number of open tasks intake started is at or above it, or when the worker list could not be read in full. Otherwise it starts at most `per_pass` tasks and never more than `max_active` and `max_open` leave room for. A held task does not use up `per_pass`. The skip reason names the limit (or both) that was hit.
- **Working:** a worker counts as working unless it is at rest: idle or done, or blocked at a prompt (a parked native worker shows as blocked). A worker that is still starting up has no settled status yet and counts as working, so a task the last pass started is not taken for free room by the next.
- **Reporting:** the dry run, `intake run` and `intake status` show both numbers: working of `max_active`, and open intake starts (of `max_open` when it is set). The pass record in `intake.json` keeps the working count under `live`, with `max_active`, `open` and `max_open` beside it.
- **A start:** the rule's `add_labels`, `auto-dispatched` and `intake:<rule>` go on the task, it is dispatched by `ticker`, and it gets the note `AUTO: [ticker] dispatched by intake rule <name> — <why it was eligible>`. That note surfaces in catch-up's "decided without you" and in the digest like any other `AUTO:` step. The coordinator never dispatches an `auto-dispatched` task a second time.
- **Failure:** if the labels or the dispatch fail, the labels intake added are taken off again and the task is skipped for an hour. After three failures it is labelled `intake-failed` and one `intake_failed` inbox item is raised for the coordinator; intake leaves the task alone until the label is removed. A task held by a breaker is not a failure.

## State and journal

- The pass runs from a ticker hook every `interval`. Its state, the last pass and per-task failure counts, lives in `<state dir>/intake.json`, written atomically under `<state dir>/intake.lock`. It does not use or change the store schema. A corrupt `intake.json` fails closed: no pass runs until it is fixed or removed.
- Every outcome is journaled under kind `intake`, with the action `started`, `skipped` (a pass that started nothing because of capacity), `denied` or `failed`.
- With `enabled = false` the hook returns at once: no pass, no journal record, no `intake.json` or `intake.lock`.

## Out of scope

Intake does not write acceptance criteria for tasks that lack them, reprioritise the backlog, or close stale tasks.
