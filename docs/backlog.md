# Backlog expiry

A backlog nobody prunes keeps growing until nobody trusts it, and intake pulling from it stops meaning much. So Quartermaster lets the backlog decay. Every task shows its age in plain words, and an open task nobody has touched in about two months, with nothing holding it open, closes itself. The close note says it expired and how to bring it back. Reopening restores the task with its full history: notes are append-only and no task is ever deleted.

Expiry is on by default. It warns before it closes anything, including on an install that upgrades into it with a large backlog.

## What you see

- **Every task's age, in words.** `quartermaster task show`, the board's detail pane and the desk task page say "untouched for 7 weeks". A task on notice adds "expires in 5 days unless touched". On the board that phrase is also on the task's row.
- **The digest.** All expiries since the last digest fold into one line, for example `expired: 12 untouched tasks closed on their own (t-1, t-2, t-3 and 9 more); …`. Tasks that went on notice get one more line, `on notice: …`. The Backlog section counts the tasks on notice, and the headline adds `N expiring`. `quartermaster digest --json` lists every task in full under `expired` (with each close reason) and `expiring` (with each `expires_at`), and counts both in `summary`.
- **The inbox.** A warning pass, and any pass that puts 25 or more tasks on notice at once, raises one `backlog_notice` item for the coordinator.
- **Desk task updates.** An expired task shows as "Expired untouched", not "Task completed".

## When a task expires

Only `open` and `needs_me` tasks expire. A task expires when all of these are true:

1. Nobody has touched it for `expire_after` (default 60 days). Any update counts as a touch: a note, a label, a status change, a reopen.
2. Nothing holds it open (see below).
3. It has been **on notice** for `warn_before` (default 7 days), untouched the whole time.

A task goes on notice `warn_before` before its expiry. A touch while it is on notice takes it off notice, and the clock starts again from that touch.

### What holds a task open

| Held | How |
|---|---|
| Held | a `HOLD` job (`quartermaster job submit -- HOLD <task>`), a `hold` label or any label in `keep_labels`, status `paused`, or a tripped circuit breaker |
| Snoozed | an active `quartermaster snooze` |
| Scheduled | a `schedule:*` label, a `defer_until` still in the future, a pending `quartermaster timer`, or an active `quartermaster watch` |
| Blocked | status `blocked`, or an open task it depends on |
| Blocking | an open task that depends on it, since closing it would unblock that task |
| A parent | open children |
| Being worked | status `in_progress`, a live worker, the `rolling-out` label, or an open PR on its branch |
| Touched recently | updated within `expire_after` |

Every pass re-reads a task just before closing it. If someone touched, claimed or held the task while the pass ran, it stays open. The close itself is guarded too: it only goes through if the task still has the status and update time the pass read. A note added in between keeps the task open.

A `needs_me` task can expire like any other. The warning inbox item counts the tasks on notice that are still waiting on you, so their questions don't close without notice.

## The first pass warns

The first pass on an install only warns. Every task past the notice line goes on notice, nothing closes, and one `backlog_notice` inbox item gives the count and the earliest expiry date. A pass that runs after a gap longer than `warn_before` (expiry was off, or the ticker was down) does the same: it restarts every notice and closes nothing. An install upgrading with a large backlog therefore gets at least a week's warning, in the digest and the inbox, before the first task closes.

Run `quartermaster backlog` before upgrading, or at any time, to see exactly what would happen.

## Commands

```sh
quartermaster backlog                 # dry run: what the next pass would expire, what is on notice (and when it goes), what is held open and why
quartermaster backlog --json
quartermaster backlog run             # one pass now, through the same rules (a first run still only warns)
quartermaster backlog status [--json] # the last pass, and the tasks that expired in the last 30 days
quartermaster task reopen <id> --reason "still matters"   # bring an expired task back
```

The dry run writes nothing and works with expiry off.

To keep a task, touch it (`quartermaster task note <id> "..."`), label it `hold`, snooze it, or HOLD it.

## Configuration

```toml
[backlog]
expire = true            # default true; false turns expiry off (ages still show, `quartermaster backlog` still dry-runs)
expire_after = "60d"     # untouched this long, a task expires; at least 7d (Go durations, Nd, Nw)
warn_before = "7d"       # on notice this long first; at least 1d and at most half of expire_after
keep_labels = ["someday"] # labels that hold a task open besides `hold`
```

Config load refuses an unknown key, an `expire_after` under 7 days, a `warn_before` under a day or over half of `expire_after`, and an empty or padded label.

## How it runs

The ticker runs a pass every hour. Expiry closes come from the ticker and go straight to the task store: an expiry finishes no work, so no verifier has anything to check, and a reopen undoes it. The close reason starts with `expired: `. The store records it as a `Closed: expired: …` note that names the reopen command. Expiries leave no `AUTO:` note, so they don't each get a line in the digest.

Every expiry, failed close and notice batch is journaled under kind `backlog`. A pass expires nothing when the worker list is incomplete, or when holds, timers, watches or circuit breakers can't be read. A close that fails leaves the task on notice, and the next pass tries again.

State lives in `backlog.json` in the state directory, written under `backlog.lock`. It holds when each task went on notice, the touch the notice started from, and the last pass.
