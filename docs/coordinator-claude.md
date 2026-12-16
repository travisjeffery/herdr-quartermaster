# Claude Code background coordinator

In delegated mode (`coordinator_mode = "delegated"`), the background
coordinator, Layer 2, works the inbox and the delegations the desk session
hands it. With `coordinator_harness = "claude"`, the default for a loaded
config, Layer 2 is an interactive Claude Code session in a herdr pane.

## Where it runs

- The herdr agent is named `coordinator_name`. It runs in the coordinator
  home (`<state>/coordinator`), which holds its `CLAUDE.md` guide.
- Its tab is labelled `coordinator`, in the workers workspace
  (`[herdr] workspace`, default `quartermaster workers`). It never takes
  focus, and `quartermaster coordinator` (or `coordinator --exec`) focuses it.
- It starts with `[agents.claude] coordinator_args` and the same activity
  hooks as workers (docs/activity.md), so it shows on the Web Desk Sessions
  panel.

## Its session

- The hooks record the session ID in `<state>/coordinator/claude-session.json`.
- When Layer 2 starts again (after a crash, a closed pane, or
  `quartermaster coordinator restart`), it resumes that session with
  `claude --resume <id>` and is told to catch up. It starts a fresh session
  only when there is no recorded session, its transcript is gone, or the
  resume fails.
- `quartermaster coordinator restart --fresh` forgets the session and starts
  a new one. A restart closes the pane, which ends a running turn.
- Claude Code compacts its own context, so quartermaster does not rotate
  this session (pi rotation, docs/coordinator-rotation.md, applies to pi
  only).

## How it is fed

- **Inbox:** once Layer 2 has been idle for `idle_seconds`, the ticker
  prompts it with every inbox item since the last wake, listed with its task,
  kind, summary and file, in one prompt.
- **Delegations:** a delegation queues a notice that the ticker delivers
  when Layer 2 is ready. Layer 2 runs `quartermaster coordinator status` and
  answers each delegation with `quartermaster coordinator reply`.
- **Revival:** when herdr no longer lists Layer 2, the ticker starts it
  again, at most every two minutes, resuming its session. If a pi-rpc
  supervisor from `coordinator_harness = "pi"` is still running, the ticker
  stops it first (it finishes its turn), so two coordinators never work one
  inbox.

Task coordinators (`[delegated] task_coordinators`) and steering inbox
updates into a running turn are pi-rpc features. Under the Claude harness
every delegation goes to the one Layer 2 session, and inbox updates wait for
its turn to end.

## Switching back to pi

Set the harness in `config.toml`:

```toml
coordinator_harness = "pi"
```

Then close the Claude Layer 2 pane and run `quartermaster coordinator`. With
`coordinator_agent = "pi"` that starts the pi-rpc supervisor
(`quartermaster-exec`, docs/pi-rpc.md) exactly as before. An explicit
`[delegated] exec_backend = "pi-rpc"` also keeps the pi-rpc supervisor.
