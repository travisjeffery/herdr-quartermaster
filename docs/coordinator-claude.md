# Claude Code background coordinator

In delegated mode (`coordinator_mode = "delegated"`), the background
coordinator, Layer 2, works the inbox and the delegations the desk session
hands it. Under the Claude harness, Layer 2 is an interactive Claude Code
session in a herdr pane.

## Choosing the harness

`coordinator_harness` picks what runs Layer 2:

| Setting | Layer 2 |
|---|---|
| `"claude"` | A Claude Code session, whatever `coordinator_agent` is. |
| `"pi"` | Resolved from `coordinator_agent` and `[delegated] exec_backend` as before: the pi-rpc supervisor for `coordinator_agent = "pi"`, a herdr pane of that agent otherwise. |
| unset | `"claude"` when `coordinator_agent` is `claude` (or unset) and no `exec_backend = "pi-rpc"` is set; otherwise the old resolution exactly, as with `"pi"`. |

An explicit `coordinator_harness = "claude"` applies to Layer 2 only. The
desk session and the direct-mode coordinator keep using `coordinator_agent`.
So a config with `coordinator_agent = "pi"` stays on pi until you set
`coordinator_harness = "claude"`. `coordinator_harness = "claude"` together
with `[delegated] exec_backend = "pi-rpc"` is rejected.

## Where it runs

- The herdr agent is named `coordinator_name`. It runs in the coordinator
  home (`<state>/coordinator`), which holds its `CLAUDE.md` guide.
- Its tab is labelled `coordinator`, in the workers workspace
  (`[herdr] workspace`, default `quartermaster workers`). It never takes
  focus, and `quartermaster coordinator` (or `coordinator --exec`) focuses it.
- It starts with `[agents.claude] coordinator_args` and the same activity
  hooks as workers (docs/activity.md), so it shows on the Web Desk Sessions
  panel.
- Every start (the desk, a delegation, the ticker, a restart) takes one lock
  in the coordinator home and re-lists herdr's agents under it, so there is
  never a second coordinator tab. A start that fails closes the tab it
  opened.

## Its session

- The hooks record the session ID in `<state>/coordinator/claude-session.json`.
- When Layer 2 starts again (after a crash, a closed pane, or
  `quartermaster coordinator restart`), it resumes that session with
  `claude --resume <id>` and is told to catch up. It starts a fresh session
  only when there is no recorded session, its transcript is gone, or the
  resume fails.
- `quartermaster coordinator restart --fresh` forgets the session and starts
  a new one. A late hook from the forgotten session never brings it back.
- A restart closes the pane, which ends a running turn, and waits until
  herdr no longer lists Layer 2 before it starts the new one.
- Claude Code compacts its own context, so quartermaster does not rotate
  this session (pi rotation, docs/coordinator-rotation.md, applies to pi
  only).

## Status

`quartermaster coordinator status` prints a stable Layer 2 line for scripts:

```
Layer 2: claude <pane>, idle|working|blocked, session <id>|none
Layer 2: claude down, session <id>|none
```

## After installing a new build

A Claude Layer 2 is a herdr pane, not a supervisor process, so there is no
pid to swap. Run `quartermaster coordinator restart` once the status line
says `idle`. It resumes the same session on the new build's hooks and guide.

## How it is fed

- **Inbox:** once Layer 2 has been idle for `idle_seconds`, the ticker
  prompts it with every inbox item since the last wake, listed with its task,
  kind, summary and file, in one prompt.
- **Delegations:** a delegation queues a notice that the ticker delivers
  when Layer 2 is ready. Layer 2 runs `quartermaster coordinator status` and
  answers each delegation with `quartermaster coordinator reply`.
- **Revival:** when herdr no longer lists Layer 2, the ticker starts it
  again, resuming its session. It waits 2 minutes after an attempt, doubling
  after each failure up to 30 minutes.

## The pi-rpc supervisor

A pi-rpc supervisor (`quartermaster-exec`) still running from the pi
harness never works the inbox beside a Claude Layer 2:

- A Claude start asks it to stop and waits until it is gone. It finishes
  its running turn first; if that takes longer than 30 seconds, nothing
  starts yet, and the ticker's next attempt starts Claude Code once it has
  stopped.
- With a Claude Layer 2 already running, the ticker and the desk ask any
  supervisor that appears to stop.

Task coordinators (`[delegated] task_coordinators`) and steering inbox
updates into a running turn are pi-rpc features. Under the Claude harness
every delegation goes to the one Layer 2 session, and inbox updates wait for
its turn to end.

## Switching back to pi

Set the harness in `config.toml` (and `[delegated] exec_backend = "pi-rpc"`
if `coordinator_agent` is not `"pi"`):

```toml
coordinator_harness = "pi"
```

Restart the ticker first, so it loads the new coordinator settings and can
no longer revive or feed the old Herdr Layer 2. Then run
`quartermaster coordinator restart`. When a Herdr pane still holds Layer
2's name, that restart is the guarded transport switch: it refuses unless
the pane's directory proves it is the coordinator, that pane is at rest,
and no queued or running delegation or supervisor work is active. Parked
delegations have already reported durable progress and may remain. It
records a coordinator
handoff, closes only that pane, waits until Herdr no longer lists it,
starts the pi-rpc supervisor (`quartermaster-exec`, docs/pi-rpc.md), and
verifies the pane stayed gone. Settle a fresh supervisor session as a
second step with another `restart --fresh` if you want one; the switch
itself does not mix the two transitions.
