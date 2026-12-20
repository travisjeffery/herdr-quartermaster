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
3. It writes the task's session record to `<state>/workers/<agent>.json`
   before starting anything, so the worker's first hooks have a record to land
   on. The record holds the mode (`headless` or `pane`), the process, the
   worktree, the agent arguments and, once a hook reports it, the session ID.
4. It runs `claude -p <args> --output-format stream-json --verbose` in its own
   process group. The brief goes in on stdin, and the output goes to
   `<state>/workers/<agent>.log`. The worker starts from the dispatcher's
   environment without anything that describes the dispatcher's own terminal
   or session:
   - every `HERDR_*` variable is removed;
   - every `QUARTERMASTER_*` variable is removed, except the state and config
     directories, and the worker's env line then sets its own;
   - `CLAUDECODE`, `CLAUDE_CODE_ENTRYPOINT` and `CLAUDE_CODE_SSE_PORT` are
     removed.

   It also gets `QUARTERMASTER_WORKER_MODE=headless`, so its hooks never
   report a pane.

If the task's last headless session stopped in the same worktree, dispatching
it again resumes that session (`--resume`) with the current brief instead of
starting over. A session past the context budget starts fresh instead (see
[Fresh context](#fresh-context)).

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

## Fresh context

Every resume of a headless worker re-reads its whole session, so a long task
gets more expensive with every call. With `[workers] fresh_context` on (the
default), a worker's context stays near `context_budget_tokens` (default
200000):

- **While it runs**, the worker's env line sets
  `CLAUDE_CODE_AUTO_COMPACT_WINDOW` to the budget. Claude Code then compacts
  the conversation between model calls as it approaches the budget, instead
  of near the model's own window (a 1M-token model otherwise runs to hundreds
  of thousands of tokens). An `[agents.claude] env` entry that sets the window
  itself wins.
- **When it is resumed**, by a message or by dispatching the task again, a
  session that stopped past the budget is not resumed. A fresh session starts
  in the same worktree and branch. Its brief is the task's brief, a
  [shift handoff](shift-handoff.md) (git state, PR, review, milestones,
  acceptance, recent notes) with the old session's last report as its
  progress note, and then the message that resumed it.

A rotation happens only at a safe point: the `claude -p` process has exited,
so no tool call is running; its last hook event was `Stop` or `SessionEnd`,
not a wait on the operator; its transcript ends with an assistant message
that ended its turn, with no tool call or prompt after it; and the task is not
`needs_me`, where a question is waiting on an answer. Anything quartermaster
can't read (no transcript, say) keeps the resume.

Each rotation writes the handoff to `<state>/handoffs/<task>.json` (0600) and
notes `HANDOFF: shift #N (claude) | ... | reason: context budget: ...` on the
task. The progress note is session text, so it stays in the handoff file and
the brief, never in the note. The session record counts `rotations` and keeps
the replaced session in `rotated_from`; its `session_id` is empty until the
fresh session's first hook records the new one.

Pane workers are left alone: someone may be typing in them, and
`quartermaster shift` hands one off by hand. pi-rpc workers get the same
handoff from the same builder: the next prompt admitted at rest past the
budget starts a fresh session instead of going to the old one
([pi-rpc.md](pi-rpc.md#fresh-context)).

To roll back, set `fresh_context = false` under `[workers]`. Workers then
resume as before and Claude Code compacts at its own window. The ticker,
`quartermaster message` and dispatch read the setting on each call. A running
`claude -p` process keeps the window it started with until it exits.

## Closing panes

On each tick, quartermaster checks the panes it manages:

- A worker pane closes once its session has stopped (its last hook event was
  `Stop` or `SessionEnd`), the pane has stayed idle for `idle_close`, nobody
  is focused on it, and the task isn't `needs_me`. The session record keeps
  the session ID, so `focus` can bring the pane back.
- When more than `max_panes` worker panes are open, it closes the ones that
  were used least recently. It only closes a pane whose session stopped more
  than two minutes ago. It never closes a focused pane, a pane whose agent is
  working, or a pane whose task is `needs_me`.
- Only panes that quartermaster opened count toward the cap, meaning a session
  record in pane mode on that same pane. A pane someone opened by hand in the
  workers workspace is never counted or closed.
- If a pane was closed by hand or by the [reaper](configuration.md), the
  session is marked stopped again. A pane that was opened less than 30 seconds
  ago and that herdr doesn't list yet counts as still starting.
- Closing a pane, by anyone, counts as having seen the session. The ticker
  reopens a `needs_me` session only after a new `Stop`. The `SessionEnd`
  that a closed pane fires doesn't count as one.

`quartermaster resolve` refuses to resolve a task whose headless worker is
still running. With `--force`, it first stops the worker's process group and
waits for it to exit: SIGTERM, then SIGKILL after 5 seconds. It sends a signal
only while the pid still belongs to the recorded process. On success, it
removes the session record.

## Configuration

```toml
[herdr]
workers = "headless"                # or "pane" for an interactive pane per worker
max_panes = 6                       # 0 means no cap
workspace = "quartermaster workers" # label of the workspace worker panes open in
idle_close = "10m"                  # "0s" turns off idle closing

[workers]
fresh_context = true                # compact or rotate worker sessions past the budget
context_budget_tokens = 200000      # 0 means 200000; at least 100000
```

Headless workers rely on the worker's agent arguments for permissions
(`[agents.claude] args`, for example a permission mode). A tool call that
needs approval can't be answered in `claude -p`. Open the worker with
`quartermaster focus` to work with it interactively.
