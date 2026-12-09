# Shared thread state

`ThreadState` in `threadstate.go` is the read-only projection of a bead, agent,
selected PR and its checks. It is not a lifecycle transition or permission to
merge. `threadFor` gathers an observation and freezes its derived state; a
changed observation (prompt evidence, dependencies, or a successful resume)
is derived again before rendering. Raw test observations can derive on demand.

## Precedence

First matching row wins. The active-thread order preserves the sidebar's
existing behavior, including ready-to-merge ahead of optional check failures.

| Observation | State |
| --- | --- |
| Agent blocked at a prompt | Waiting on prompt |
| `needs_me`, without an active answered/asking turn | Waiting on command if a current `RUN:` exists, otherwise user |
| Open, unstarted bead with live blocking dependencies | Blocked |
| Open, unstarted bead | Queued (next or backlog) |
| Explicit blocked status | Blocked |
| Selected PR merged (no open children, unless rolling out) | Merged, with a rolling-out facet |
| Merge-policy readiness passes | Delivering, ready |
| Open PR with failing checks | Delivering, failing |
| Working agent | Working |
| Open PR with idle/done agent | Delivering, review |
| Any remaining present agent | Idle |
| No agent | NoAgent |

An open bead's idle agent does not start work. A working or blocked agent does
surface in the board instead of hiding in its backlog. Unknown agent status is
not proof that the agent is absent; dead-process reconciliation is separate.

A known background wake does not answer `needs_me`. The ticker's existing
transcript check supplies `Unprompted`; the snapshot carries that evidence to
other views for the same question, agent status and sequence. The active turn
that asks a question (or a working agent without that evidence) still renders
as working until it settles. Nothing in the projection updates bead status.

## Advisory checks (`ignore_checks`)

Optional top-level `ignore_checks` in `config.toml` excludes configured
advisory or report-only CI check names from blocking failure and pending
readiness checks:

```toml
ignore_checks = [
  "* (report-only)",
  "advisory/*",
  "Coverage Report",
]
```

Each entry matches check names (or status contexts) case-insensitively by exact
match or `path.Match` glob syntax (patterns without `/` allow wildcards to span
`/` in check names such as `CI / Scan (report-only)`).

Fail-closed guarantees:

- `ignore_checks` defaults to empty; nothing is ignored unless configured.
- Empty entries and malformed glob patterns fail config validation closed.
- Ignored checks are excluded from `Checks.Failing`, `Checks.Pending`, and
  `Checks.Passing`, and retained in `IgnoredFailing`, `IgnoredPending`, and
  `IgnoredPassing` for non-blocking display/status output.
- A PR with zero remaining non-ignored passing checks, or with any non-ignored
  failing or pending check, is never classified as green or `ready_for_review`.
- When all non-ignored checks pass and only ignored checks fail or remain
  pending, the PR is not classified as `checks failing`, does not emit
  `checks_failing`, and remains eligible for `ready_for_review`.

## Views

- `classify` maps the shared state to the existing sidebar/board group names.
- The digest maps it to broader sections, with separate merged and rolling-out
  sections. An open PR without an agent does not claim somebody is reviewing it.
- The report shows every active non-waiting thread in flight, including a merged
  PR awaiting close and work with no PR. Waiting threads appear in Needs you,
  not in two contradictory sections. Closed beads remain in Shipped.
- Detail uses its row's state, not a second classification from its slower
  full-bead lookup. That lookup only supplies description and notes.
- Context keeps summarizing no-agent threads, using the same group as the
  other views.

Different collection times or missing evidence can still give different
observations. In particular, digest rollups cannot invent a merge approval:
full gate evidence is retained only when a fresh observation has the same
nonempty head SHA as the ticker's selected PR.

## PR selection and age

`selectPR` is the only ranking function. Candidate sources keep own/current
branch first, then latest noted links first. Open beats merged beats closed or
unknown; among merged PRs, the latest merge wins; other ties keep source order.
Duplicate URLs count once. Selection preserves the entire PR, including gate
and local policy metadata. Cached views consume the ticker's already-selected
PR; a failed detailed fetch must not promote a light noted lookup into a
zero-review lifecycle baseline. A known PR belonging to another thread is a
reference, not this thread's delivery. Detail still exposes reference links.

Display staleness is a `ThreadState` property: waiting over four hours, active
work/delivery over one day, or blocked over seven days since the bead update.
Queued work and observations with no timestamp are not called stale. This is
not the lifecycle policy for releasing claims, verifier evidence, or expiring
an autonomy lease; none of those policies changes here.

`TestThreadStateMatrixAndViews` enumerates bead status × agent status × PR
state/readiness × rolling-out, and checks the sidebar, context, board, detail,
digest and report against that one table. Additional tests cover commands,
background evidence, dependency blocks and selection without losing metadata.

## Real time and resource clocks

`clocks.go` builds a deterministic, point-in-time `ClockSnapshot` from live
state without adding synthetic token caps or altering any enforcement gate:

- **Autonomy lease TTLs:** remaining time on active global and per-bead level
  8/9 leases (rounded down, e.g. `1h42m`, `12m`, `<1m`, or `expired`), shown
  alongside absolute timestamps in `quartermaster autonomy level` and
  `quartermaster context`.
- **Active delegation wait/deadline countdowns:** live countdowns for open
  (`queued`, `running`, `parked`) delegations that carry a persisted `deadline`
  in `spec.json` or an active `WaitDelegation` `--wait` caller (recorded in a
  temporary per-waiter sidecar under `delegations/<id>/waits/` and cleaned up
  on exit). Expired or orphaned wait sidecars from crashed callers are ignored
  so they never shadow subsequent waiters or persisted deadlines, while past
  persisted spec deadlines continue reporting `expired`.
- **Verifier time limit:** per-run timeout and consecutive failure cap sourced
  directly from `[verifier]` (`minutes`, default `15m`, and `max_rounds`,
  default `2`).
- **Rolling-hour autonomy budget headroom:** remaining capacity and next-slot
  rolloff countdown over the 1-hour rolling window read from `journal.jsonl`
  against `[autonomy.budget]` (`dispatches` globally, plus `steps` and
  `applies` per bead, or `unlimited` when a limit is `0`). When `journal.jsonl`
  cannot be read, budget clocks fail closed as `unavailable` (with `remaining`
  omitted) to match autonomy enforcement rather than advertising synthetic full
  headroom.

Where clocks surface:

- **`quartermaster context`:** full text renders lease countdowns, rolling-hour
  budget headroom, verifier run limits, and active delegation waits inside
  `## Autonomy` (plus a per-thread `clocks:` line under `## Threads` only when
  a thread has an active lease, delegation wait/deadline, or rolling-hour step
  usage). Compact text emits a single `clocks:` summary line inside
  `## Autonomy`. JSON exposes structured `autonomy.clocks`, per-lease
  `remaining`/`remaining_seconds`, and per-thread `clocks` without adding
  top-level section keys; compact JSON caps `autonomy.clocks` leases and
  delegations to the 2 soonest entries and sheds `autonomy.clocks` right after
  `Ready` if needed to stay under the 4 KB compact budget.
- **Worker notices (`tellWorker`) and coordinator wakeups (`coordinator_exec.go`, `ticker.go`):**
  attach a single compact `[quartermaster.clocks] ...` metadata line
  immediately after line 1 whenever relevant clocks are active. Worker notices
  include absolute UTC `until` timestamps alongside active lease and delegation
  countdowns so notices queued in `outbox/` never overstate remaining time on
  delayed delivery. Line 1 machine-parsed prefixes (`[quartermaster.inbox]`,
  `[quartermaster.delegation]`, `[quartermaster.delegation-recovery]`,
  `[quartermaster.dialog-answer]`, `[quartermaster autonomy: level ...]`, and
  the non-pi `[quartermaster ticker: ...]` nudge) stay verbatim, and the pi
  coordinator inbox socket (`picoordinator.go`) keeps its watermark-only
  request invariant without per-tick clock scans.
