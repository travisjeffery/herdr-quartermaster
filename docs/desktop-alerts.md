# Worker desktop alerts

The ticker sends local desktop notifications (`notify-send`) for both:

1. **Work that needs you:** questions and stop lines that aren't held for a
   decision batch, workers waiting for approval, and a decision batch with
   decisions waiting. These cards are critical and wait until you dismiss them.
2. **Problems:** blocked tasks and work that stopped and was parked. Quota
   warnings and backup warnings in the hourly digest keep their existing routes.
3. **Finished work:** merged PRs, PRs ready to merge, and tasks that close
   without a merged PR already announced for them. Finished work is quiet,
   except that ready to merge uses ordinary urgency because a person may be
   the next move.

Checks going green don't make a desktop or browser card by default. Green
often lands seconds before ready to merge, so its own card mostly repeats the
next one. The event feed, Desk updates, digest and configured sinks still carry
`pr_green`; set `[desktop] pr_green = true` to restore the card. Routine
progress, heartbeats, worker turns, ordinary red CI that a worker can fix,
backlog expiries and bulk closes don't interrupt you either. A pass that closes
more than 12 followed tasks treats that as an operation you just ran, not as a
pile of individual finishes.

One card covers one coalesced batch. Several tasks pointing at one PR announce
that PR once, a merge replaces that PR's earlier green or ready line, and a task
that closes after its merge was announced doesn't announce itself again. Herdr
doesn't toast a transition the desktop pipeline already has a milestone for; it
still covers failed runs, human review and unsafe auto-merge. Where the daemon
supports it, clicking a card opens the Desk, or the relevant task when one task
is clearly the point. Only a plain HTTP or HTTPS URL without credentials can
ride that click.

Blocker reconciliation runs independently of transition-event suppression,
coordinator inbox delivery, and headless enrollment. It never prompts,
activates, answers, stops, or restarts a worker. Migration parking alone is not
a new approval; an explicitly blocked or `needs_me` task still counts.

PR milestones are derived on thread transitions and baselined on first sight
(and across upgrades via `green_tracked` / `merged_tracked`) so restarting the
ticker never replays historical PR states.

## Configuration

Desktop alerts are configurable under `[desktop]` in
`~/.config/quartermaster/config.toml`:

```toml
[desktop]
enabled = true             # master switch for ticker notify-send alerts
pr_merged = true           # notify when a tracked PR merges
pr_green = false          # optional: checks green & awaiting review (feed and digest always carry it)
pr_ready = true            # notify when an open PR is ready to merge
needs_me = true            # notify when a task enters needs_me or a worker hits an approval prompt
blocked = true             # notify when a task enters blocked status
quota = true               # notify once when a provider's quota is projected to run out before its window resets
task_done = true           # notify when followed work finishes without an announced merged PR
needs_me_summary = true    # include a concise 1-line sanitized question; false also hides the stop-line category
# quiet_hours = "23:00-07:30" # optional local window; holds cards, doesn't drop them
cooldown_seconds = 60      # minimum interval between desktop notifications (coalesces bursts; 0 disables)
```

Negative `cooldown_seconds` and a malformed `quiet_hours` fail closed on config
load. Quiet hours have no default, because guessing when you sleep would silence
the feature for someone working late. During the window, desktop and browser
cards wait rather than disappearing: work still waiting at the end arrives as
one coalesced card, while an episode resolved meanwhile doesn't arrive at all.
Webhook and command sinks aren't held, since they feed automation rather than
your attention. The scheduled decision batch and quota warning still send on the
desktop. Your notification daemon's Do Not Disturb and fullscreen handling apply
on top of all of this, and they win.

`quartermaster notify test --desktop [--kind needs-you|problem|done]` sends one
real card to the local daemon without recording a task, feed event or receipt.
An explicit test ignores quiet hours; Do Not Disturb still belongs to the daemon.
Submission isn't proof that you saw it.

Slack delivery in the hourly digest is unaffected; ticker milestone alerts use
local `notify-send` only. On macOS the adapter still uses `osascript`, which
can't provide urgency, a card that waits, or a click.

## Evidence, not task state

```sh
quartermaster ticker notifications
quartermaster context
quartermaster ticker status
```

`notifications` is read-only JSON. It reports detection, each episode's attempt
count and timestamps, next safe retry, and the latest fixed outcome code. It
also explicitly labels human readback **unknown**. Read the question in the
existing task context; this report is not a second board or an approval API.

| State | Meaning |
| --- | --- |
| `detected` | Current blocker observed and recorded, not submitted yet. |
| `attempting` | Intent fsynced before calling the notifier; submission unknown. |
| `submitted` | Notifier exited zero. This is **not proof of visible display or human readback**. |
| `failed` | Notifier could not start; safe retries may remain. |
| `unknown` | Notifier started but exited nonzero/timed out, or a saved attempt lost its result. It may already have displayed; no automatic replay. |

Records live in `<state>/desktop/notifications.json` (0600, directory 0700).
A separate file lock excludes concurrent tick/notification attempts; saves use
atomic rename and file/directory fsync. The journal is independent of
`state.json`: saving a transition snapshot cannot suppress recovery. A malformed
journal fails closed with an error in the ticker log rather than silently
starting over. Missing worker status does not reset a previously observed
worker blocker; confirmed state changes end the episode. If all agent discovery
fails but the task-store read succeeds, task-level blockers and safe retries still
reconcile; ordinary transitions are skipped and the discovery error remains
visible. If the task store itself is unreadable, reconciliation waits rather than
inventing task state.

Each current episode or milestone gets at most three **safe** attempts:
immediate, after one minute, then after five minutes. Every attempt coalesces
all due episodes and milestones into one concise local notification
(capped at five entries plus a `+N more` count), globally rate-limited by
`[desktop] cooldown_seconds` (default one minute). Bursts arriving during the
cooldown are durably recorded and coalesced into the next notification rather
than dropped. Repeated observations, ticker restarts, and unchanged/missing
prompt hashes cannot reset the retry budget. A confirmed different approval
prompt, a new `needs_me` question (ignoring bookkeeping notes), or a
resolved-then-new blocker creates a new episode. PR milestones settle inactive
once submitted, ambiguous (`unknown`), or retries are exhausted. All active
receipts plus at most 256 inactive receipts are retained; this is an operational
outbox, not an append-only audit history.

First startup may summarize existing current blockers **once**, not one alert
per old inbox event. Historical inbox files are never scanned for desktop
replay. Successful or ambiguous submissions are never retried just because a
question remains unanswered. No desktop notification acknowledges an inbox item
or changes task status. There is no implicit human-readback receipt; actual
visibility/readback must be confirmed separately by the operator.

## Delivery, sanitization, and failure recovery

The adapter uses `notify-send`, the same local desktop convention as the digest,
without requiring a Herdr pane or a headless service. The ticker unit sets
`DBUS_SESSION_BUS_ADDRESS` to the user session bus, matching the digest unit,
rather than relying on libnotify to guess it. It has a three-second
timeout, passes `--` before title and body, uses no shell evaluation, and has
no Slack/email fallback.

- **`needs_me` alerts** include a concise, single-line sanitized
  summary of the live question or `RUN:` reason, plus the stop line in words when one is known. Complete values are sanitized
  before truncation: tap URLs (`/tap/...`, `/tap-links/...`, `/inbox/...`,
  tailnet addresses and `.ts.net` links), generic URLs, signed tokens, bearer
  and basic credentials, API keys, passwords, private keys, cookies, ANSI
  escapes, and control/bidi characters are stripped or redacted so neither
  `notify-send` nor `notifications.json` leaks secrets or tap links. Set
  `[desktop] needs_me_summary = false` to fall back to fixed generic wording.
- **`blocked` and `worker_blocked` alerts** keep fixed generic wording: commands
  awaiting approval, subprocess output, and transcripts never appear on the
  desktop.
- **PR milestone alerts** name `owner/repo#N`, the milestone, and a sanitized
  short PR title where one is available. Cards don't lead with internal task IDs.

The ticker log records failed/unknown outcomes and storage errors with the
report command. For `notifier-unavailable`, restore the executable/PATH and wait
for a remaining scheduled attempt. After exhaustion or an unknown submission,
inspect desktop/session health and the durable report; do **not** delete or
rewrite receipts to force retries. The regular digest remains a separate
summary route. An explicit later manual diagnostic notification is not evidence
that the original submission displayed, and cannot answer the task question.

Other existing ticker notifications still use Herdr; `Herdr.Notify` now returns
its submission errors and the ticker logs them instead of discarding them.
This change does not promise durable retries for unrelated PR/review alerts.

## Tests and rollout

```sh
go build -buildvcs=false ./...
go vet -buildvcs=false ./...
go test -buildvcs=false .
go test -race -buildvcs=false . -run 'TestDesktop|TestHerdrNotify|TestPi|TestRPC'
python3 scripts/pi-coordinator-trial.py --pi /path/to/pi-1.5.2
python3 scripts/pi-coordinator-trial.py --pi /path/to/pi-1.5.2 --tui-mode regular
```

The adapter tests launch real isolated notifier executables, including missing,
successful, nonzero and timeout results; they never submit to the user's
desktop. Unit tests exercise failure/recovery/restart, lost-result uncertainty,
coalescing, budgets, file locking, malformed journals, bounded retention,
parking and task/readback independence. The real pi/PTY trial additionally calls
the Go ack reconciler against a fixture TUI's authenticated endpoint after
archival, verifying no duplicate receipt/model turn and unchanged transcript.

Source/tests/merge are not live repair. See the separate
[merged-only installation and verification plan](notification-rollout.md).
