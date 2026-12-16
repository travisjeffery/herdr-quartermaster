# Task updates on Desk

Open **Activity → Task updates** on your authenticated Desk. Opening the disclosure opts this browser into a live catch-up; closing it turns polling off. Nothing is sent just because someone opens Desk. No push permission, service worker, new credentials, or task selection is required.

**Attention requested** shows a recent decision or blocker that still matches the task's current state. **Routine summary** groups reported milestones, PR transitions and completions by task. A milestone names a phase, not proof it succeeded. Only an `ok` outcome uses success wording. A blocked report can flag attention if the task or worker is still blocked; an earlier report superseded by success is history, not an instruction. Each link opens the existing authenticated task page; nothing here approves, answers, wakes a worker or acknowledges an inbox item. **Mark catch-up read** applies only to this browser and viewer, not to the task or the ticker's delivery receipts.

| Desktop example | Mobile example |
|---|---|
| ![Desktop Desk with one decision, two changes grouped under one task and a completion](images/task-updates/desktop.png) | ![Mobile Desk with text labels, links, read button and private delivery off](images/task-updates/mobile.png) |

Both examples are synthetic. In a visible tab the view checks about every 20 seconds without reloading the page. It cancels the request and clears the rows when the page is hidden, then rechecks access before displaying them on return. A denied response clears the rows and stops retries; unlock or reopen Desk. Unavailable sources are labelled, not interpreted as completed work.

## When Desk is closed

**Private desktop: off** means no background notices from this feature. Browser opt-in and host opt-in are separate. To request generic attention notices on the **ticker machine** while Desk is unfocused or closed, the operator can configure:

```toml
[desktop]
enabled = false          # required: don't also emit detailed legacy toasts

[notify]
enabled = true
private_desktop = true   # default false; no webhook or command required
```

Restart the ticker to load the configuration. On Linux its user session must have `notify-send` and a reachable notification daemon; macOS uses the existing `osascript` adapter. Inspect `quartermaster notify status` (read-only) for `desk-private-attention`. **Configured** is not proof the notifier works; **submitted** is not proof of display or readback. **Queued** means capacity was busy: the ticker keeps the notice until a later pass, discarding resolved episodes. Before submitting, it stores an `attempting` receipt. If interrupted, delivery stays **unconfirmed** rather than inheriting a previous success. An ambiguous or failed attempt is not automatically replayed. Disable `private_desktop` and reload to stop this sink. Existing `[notify]` webhooks/commands, digest and other independent delivery settings are not changed; review those separately. Do not enable the master switch if it would also activate unwanted sinks.

Only a newly detected `needs_me`, `blocked` or `worker_blocked` episode requests a local notice; multiple changes on one ticker pass make one notice. It says **“Attention requested. Open your authenticated Desk to review.”** No question, command, task ID, PR title, URL, token or transcript goes into the OS notification. Use the bookmarked Desk for actionable links. Routine events do not interrupt the desktop. There is no Slack fallback, mobile Web Push or promise that a locked device will display anything.

## Coverage and retention

- The read-only `GET /desk.json?view=task-updates` is a projection of the existing authenticated Desk snapshot and durable device notification feed. It does not add a second task history. The default `/desk.json` is unchanged.
- Only the last 24 hours and up to **12 attention + 12 routine changes** are shown. The source feed retains at most 500 notifications. Old blockers still belong in **Attention needed** even after this catch-up window expires.
- Routine changes include PR green/ready/merged transitions, task closure timestamps, and typed phases from the existing recent fleet milestones (`pr_opened`, `merged`, `applied`, `verified`, `implemented`, `tested`, `deployed`, `progress`). Arbitrary note edits, freshness timestamps, token/heartbeat/wake traffic, and runner chatter aren't updates. The view can't reconstruct intermediate states the ticker never observed, unavailable milestones, or terminal tasks outside Desk's visible snapshot.
- The feed's durable sequence and the task's immutable dated facts identify changes. Re-polling the same records doesn't append rows. Browser storage contains an opt-in flag and a scoped bounded read cursor (opaque IDs and times, no task content). After 128 read IDs the oldest timestamps become a read-through watermark. Clearing storage resets local read state; a browser that disallows storage keeps read state only in memory. Unread is a catch-up count, not an OS delivery count.

## Reproduce the synthetic checks

```sh
out=$(mktemp -d)
GOFLAGS=-buildvcs=false GOAL_PREVIEW_DIR="$out" TASK_UPDATES_PREVIEW_DIR="$out" \
  go test -count=1 -run 'Test(TaskUpdates|GoalActivityPreview)' .
# Use an installed Playwright module (NODE_PATH) and Chromium (CHROMIUM).
node web/inbox/task_updates_preview.cjs "$out"
go build -buildvcs=false -o "$out/quartermaster" .
/usr/bin/python3 tests/task_updates_receiver.py "$out/quartermaster"
```

The browser harness intercepts every request and runs the actual Desk document at desktop and phone sizes. The Linux transport check runs a real `notify-send` against a temporary D-Bus with no service activation, a synthetic receiver, and scratch config/state. It does not use the login session or a real destination. Physical Linux display/clicks, macOS presentation, lock-screen settings and physical phones are not verified by these tests.
