# Headless workers and on-demand panes

By default, quartermaster runs a local Claude Code worker without a herdr pane.
The worker starts as a detached `claude -p` session in its worktree. A pane
opens only when someone wants to see or answer the session. This keeps herdr
from filling up with one workspace per task.

## What dispatch does

For a Claude worker on the local host, dispatch does the following:

1. It creates the task's git worktree directly (`git worktree add`, or
   `git coworktree add` under `[worktrees] cow`). The worktree goes at the path
   herdr would use, `<worktree root>/<repo>/<branch>`. No herdr workspace is
   opened.
2. It installs the activity hooks in the worktree
   ([activity.md](activity.md#hooks-for-dispatched-workers)).
3. It runs `claude -p <args> --output-format stream-json --verbose` in its own
   process group. The brief goes in on stdin, and the output goes to
   `<state>/workers/<agent>.log`.
4. It writes the task's session record to `<state>/workers/<agent>.json`. The
   record holds the mode (`headless` or `pane`), the process, the worktree,
   the agent arguments and, once a hook reports it, the session ID.

While the process runs, quartermaster lists the worker as the task's agent, so
the ticker, the reaper, orphan finishing and a second dispatch all see that
the task has a worker. When the process exits, the worker looks like a pane the
reaper closed: the session can be resumed and the task keeps its state.

Other agent kinds, remote hosts, and dispatches made to watch the worker
(`quartermaster focus` on a task with no session yet) still open a pane.

## Opening a pane

Panes open in one herdr workspace, labeled `quartermaster workers` by default,
with one tab per worker. A pane opens in any of these ways:

- `quartermaster focus <task>`:
  - If the task's pane is open, it focuses that pane.
  - If the task has a stopped session, it opens a tab that runs
    `claude --resume <session id>` and focuses it.
  - If the session is still running headless, it asks for a pane, and the
    ticker opens one when the process exits. `claude -p` takes no input
    mid-turn.
- **Open** on a row of the Web Desk's Sessions panel
  (`POST /desk/activity/sessions/open`) does the same, but it never dispatches
  a new worker.
- The ticker opens a pane, without focusing it, when a stopped session's task
  is `needs_me`. It does this once per stop, and only when it can stay within
  `max_panes` without closing another pane.

A message sent to a stopped headless worker (for example, through
`quartermaster message`) resumes the session headless, with the message as its
prompt. A message sent to a running one is refused until the worker stops.

## Closing panes

On each tick, quartermaster checks the panes it manages:

- A worker pane closes once its session has stopped (its last hook event was
  `Stop` or `SessionEnd`), the pane has stayed idle for `idle_close`, nobody
  is focused on it, and the task isn't `needs_me`. The session record keeps
  the session ID, so `focus` can bring the pane back.
- When more than `max_panes` worker panes are open, it closes the idle ones
  that were used least recently. A focused pane, or a pane whose agent is
  working, is never closed.
- If a pane was closed by hand or by the [reaper](configuration.md), the
  session is marked stopped again.

`quartermaster resolve` refuses to resolve a task whose headless worker is
still running. With `--force`, it stops the worker's process group first. On
success, it removes the session record.

## Configuration

```toml
[herdr]
workers = "headless"                # or "pane" for an interactive pane per worker
max_panes = 6                       # 0 means no cap
workspace = "quartermaster workers" # label of the workspace worker panes open in
idle_close = "10m"                  # "0s" turns off idle closing
```

Headless workers rely on the worker's agent arguments for permissions
(`[agents.claude] args`, for example a permission mode). A tool call that
needs approval can't be answered in `claude -p`. Open the worker with
`quartermaster focus` to work with it interactively.
