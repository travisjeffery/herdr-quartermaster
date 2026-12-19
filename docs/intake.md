# Backlog intake

Intake (`[intake]` in `config.toml` + `quartermaster intake`) lets the ticker start eligible open backlog tasks on its own, by rule. Without it, a task starts only when the operator or the coordinator dispatches it; only scheduled missions and chained rollouts dispatch themselves. Intake is off by default, and every start it makes goes through the same autonomy-dial check as any other dispatch the operator did not make.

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
level = 4                 # tasks this rule starts get their own level 4 (never more than the dial gives them)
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
| `level` | int | *(unset)* | 0 to 7. After a successful dispatch the task gets its own level `autonomy:<n>`, where n is the lower of `level` and the level the dial gives the task then. A rule can lower a level, never raise one: see [A rule's level](#a-rules-level). |

A rule needs at least one of `labels`, `repos`, `types` or `max_priority`: one without would match the whole backlog. Config load refuses a rule with no selector, an empty or duplicate name, an unknown key in `[intake]` or a rule, a bad `interval` or `min_age`, a `level` outside 0 to 7, `max_active`, `max_open` or `per_pass` below 1, a `repos` entry that is not a `[repos]` key, an unknown `role` or `agent`, and `add_labels` that would change the task's dial class or level or its dispatcher (`next`, `autonomous`, `supervised`, `autonomy:*`, `schedule:*`, `role:*`, `rollout-target:*`) or that are intake's own (`auto-dispatched`, `intake-failed`, `intake:*`).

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

## The dial

Every start is checked the way a non-operator dispatch is, with the ticker as the actor:

- the class is the dispatch class for the task: 3 when it carries `next`, 5 when it does not, higher for a role's class (a `role:rollout` target, a `role:autoresearch` spend);
- the level is the task's level as the dial sets it: its own `autonomy:N` or the global level, capped by `[autonomy] max` unless a lease lifts it, by `quartermaster autonomy off` (and `[autonomy] enabled = false`), and by a tripped circuit breaker. It does not take the automated human-approval floor that approval checks use for a task without its own level, so an unselected task waits until the dial is at 5;
- `[autonomy.budget] dispatches` applies: once the hour's dispatches are spent, intake starts nothing more until the window moves on;
- dispatch then runs its own check, which journals the dispatch as any other.

A task the dial refuses is skipped and journaled with the reason (once per reason, not every pass). It raises no inbox item.

### A rule's level

A rule with `level` caps the tasks it starts below the dial, for work nobody selected (for example: write code, get reviewed and merge, but stop before any deploy). `add_labels` still refuses `autonomy:*`; `level` is the only way a rule sets one.

- The dispatch is checked against the dial as it stands before the cap: a rule with `level = 4` under a global level of 5 still starts an unselected task (class 5).
- Only after the dispatch succeeds does intake give the task its own level, `autonomy:<n>`, where n is the lower of the rule's `level` and the level the dial gave the task for the dispatch check. It is set the way `quartermaster autonomy level <n> <task>` sets it (the label replaces any other level label, the task gets an audit note, the worker is told), by `ticker`.
- A rule never raises a level: with a global level of 3 and `level = 4` the task gets `autonomy:3`. A task that already has its own level keeps it if it is lower (or equal), and is otherwise lowered to the rule's: `autonomy:6` becomes `autonomy:4`.
- If the label cannot be written after the worker has started, the start still counts as started, and the worker is running at the dial's level. Intake notes this on the task, journals it (action `level_failed`) and raises one `intake_failed` inbox item naming the command that sets the level.
- The dry run's DIAL column shows the level a task would get (`L5 C5 -> L4`, `given_level` in `--json`). The `AUTO:` note, the `started` journal record and the pass record (`given_level`) say which level the task was given.

## A pass

- **Order:** rule order, then priority, then oldest created.
- **Capacity:** the pass starts nothing when the number of tasks whose worker is working is at or above `max_active`, when `max_open` is set and the number of open tasks intake started is at or above it, or when the worker list could not be read in full. Otherwise it starts at most `per_pass` tasks and never more than `max_active` and `max_open` leave room for. A task the dial refuses does not use up `per_pass`. The skip reason names the limit (or both) that was hit.
- **Working:** a worker counts as working unless it is at rest: idle or done, or blocked at a prompt (a parked native worker shows as blocked). A worker that is still starting up has no settled status yet and counts as working, so a task the last pass started is not taken for free room by the next.
- **Reporting:** the dry run, `intake run` and `intake status` show both numbers: working of `max_active`, and open intake starts (of `max_open` when it is set). The pass record in `intake.json` keeps the working count under `live`, with `max_active`, `open` and `max_open` beside it.
- **A start:** the rule's `add_labels`, `auto-dispatched` and `intake:<rule>` go on the task, it is dispatched by `ticker`, and it gets the note `AUTO: [ticker L<n> C<c>] dispatched by intake rule <name> — <why it was eligible>` (with `; given level <n> (rule level <l>)` after the rule name when the rule sets `level`). That note surfaces in catch-up's "decided without you" and in the digest like any other `AUTO:` step. The coordinator never dispatches an `auto-dispatched` task a second time.
- **Failure:** if the labels or the dispatch fail, the labels intake added are taken off again and the task is skipped for an hour. After three failures it is labelled `intake-failed` and one `intake_failed` inbox item is raised for the coordinator; intake leaves the task alone until the label is removed. A dispatch refused by the dial is a denial, not a failure.

## State and journal

- The pass runs from a ticker hook every `interval`. Its state, the last pass and per-task failure counts, lives in `<state dir>/intake.json`, written atomically under `<state dir>/intake.lock`. It does not use or change the store schema. A corrupt `intake.json` fails closed: no pass runs until it is fixed or removed.
- Every outcome is journaled in the autonomy journal under kind `intake`, with the action `started`, `skipped` (a pass that started nothing because of capacity), `denied`, `failed` or `level_failed` (a started task whose rule level could not be given), and the class.
- With `enabled = false` the hook returns at once: no pass, no journal record, no `intake.json` or `intake.lock`.

## Out of scope

Intake does not write acceptance criteria for tasks that lack them, reprioritise the backlog, or close stale tasks.
