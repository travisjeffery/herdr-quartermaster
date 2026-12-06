# One-shot agent follow-up timers

`quartermaster timer` schedules durable, single-fire follow-up reminders attached
to a bead. It is strictly separate from recurring `[schedules.*]` (which create
new beads on a cadence) and declarative `quartermaster watch` rules (which poll
external conditions).

Typical uses:

- Follow up after a rollout soak window (e.g., verify metrics 30 minutes after a
  deploy).
- Re-check a blocked dependency or maintenance window at a specific UTC time.
- Remind the coordinator or worker to revisit a thread without keeping a session
  or shell loop alive.

## Commands

Schedule a timer with a relative duration (`--in`) or an RFC 3339 timestamp
(`--at`):

```sh
quartermaster timer add --bead app-123 --in 30m --reason "verify post-deploy metrics"
quartermaster timer add --bead app-123 --at 2026-12-06T18:00:00Z --reason "check maintenance window" --json
```

List pending timers (or all timers including fired and canceled):

```sh
quartermaster timer list
quartermaster timer list --bead app-123 --all --json
```

Cancel a pending timer:

```sh
quartermaster timer cancel tmr-0123456789ab
quartermaster timer cancel tmr-0123456789ab --json
```

## Validation and actor scoping

- `--reason` must be non-empty valid UTF-8 (no NUL bytes, up to 500 runes).
- Exactly one of `--in` or `--at` is required. Deadlines must be strictly in the
  future and at most 365 days ahead. `--in` accepts Go durations and day
  prefixes (`30s`, `15m`, `2h`, `7d`, `1d12h`).
- `--bead` must be a valid bead identifier.
- Both the coordinator (Layer 2) and workers can add, list, and cancel timers.
  Inside a worker (`$QUARTERMASTER_BEAD`), `--bead` defaults to the worker's own
  bead, and the worker may only add or cancel timers for its own bead.
  Canceling an already-canceled timer is idempotent; canceling an already-fired
  timer is refused.

## Storage, ticker firing, and safety

- **Durable store:** each timer is stored at `<state dir>/timers/<id>.json`
  (mode `0600` in a `0700` directory) using atomic writes under an exclusive
  `flock` (`<state dir>/timers/lock`). Each record stores `{v, id, bead, due_at,
  created_at, created_by, reason, status, fired_at, canceled_at}`.
- **Ticker integration:** on each tick pass (`p.Now`), any `pending` timer with
  `due_at <= p.Now` emits one idempotent `timer_due` inbox event naming the
  timer ID, bead, due timestamp, and reason, and atomically marks the timer
  `fired` with `fired_at`. Crash recovery checks both unread inbox items and
  `inbox/done` by timer ID so restarts and concurrent ticks never double-fire.
  Canceled timers never fire.
- **Pure wakeup:** firing a timer never auto-answers a `needs_me` question,
  never auto-approves anything, and never mutates bead autonomy or guards.
