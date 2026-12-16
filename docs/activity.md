# Harness activity feed

Harness hooks report what each session is doing as it happens, so quartermaster
doesn't have to infer it from transcripts and pane screens. Each hook runs
`quartermaster activity emit`, which records one short row per event.

## What it records

Each event has:

| field | meaning |
| --- | --- |
| `at` | when the hook ran |
| `task` | `$QUARTERMASTER_BEAD` (set for dispatched workers), else empty |
| `pane` | `$HERDR_PANE_ID`, else empty |
| `session_id` | the harness's session id (Codex: `thread-id`), else `pane:<pane>` |
| `harness` | `claude`, `codex`, `pi` or `other` |
| `kind` | `session_start`, `prompt`, `tool_start`, `tool_end`, `waiting_on_user`, `stop`, `notification`, `session_end` |
| `tool` | the tool name, for tool events |
| `summary` | a short description, at most 300 characters |
| `cwd` | the session's working directory |

Claude Code hook events map to kinds like this:

| hook event | kind |
| --- | --- |
| `SessionStart` | `session_start` |
| `UserPromptSubmit` | `prompt` |
| `PreToolUse` / `PostToolUse` | `tool_start` / `tool_end` |
| `Notification` | `waiting_on_user` for a permission or idle prompt, else `notification` |
| `Stop` | `stop` |
| `SessionEnd` | `session_end` |

Codex's `notify` program receives `{"type":"agent-turn-complete", "thread-id": ...}`
as its last argument. emit records that as `stop`.

Any other tool can pipe a generic object to emit, on stdin or as the last
argument:

```json
{"type": "tool_start", "session_id": "abc", "tool": "bash", "summary": "run tests", "cwd": "/src"}
```

`type` takes any kind name, or one of these aliases: `session-start`,
`user-prompt`, `tool-start`, `tool-end`, `approval-requested`, `permission`,
`waiting-on-user`, `turn-complete`, `agent-turn-complete` or `session-end`. An
unknown type is recorded as `notification`. Pass `--harness pi|other` to set the
harness.

Under the Postgres store, events go to `qm_core.activity_events`, and every
insert sends a `pg_notify` on `qm_activity` so the Desk updates immediately.
Without a Postgres store, events are appended to
`<state dir>/activity/events.jsonl`. If a Postgres store is configured but can't
be reached, the event is dropped and logged rather than written to the file, so
the feed is never split across two places. The ticker deletes events older than
7 days, at most once an hour. `quartermaster activity prune [--keep 7d]` does the
same on demand.

## Privacy

Summaries are built from a small set of safe fields, and every summary is passed
through the same secret scrubber as friction reports:

- File tools (Read, Write, Edit, MultiEdit, NotebookEdit): the file path only,
  relative to the session's cwd when it is inside it. emit never records file
  contents or edit strings.
- Bash: the first line of the command, cut to 120 characters, with tokens,
  credentials and authorization headers redacted.
- Grep and Glob: the pattern and path. WebSearch: the query. WebFetch: the URL's
  scheme and host only. Task and Agent: the description.
- Any other tool, including MCP tools: the tool name only.
- Prompts: only their length (`prompt submitted (42 chars)`), never the text.
- Codex turn messages are never recorded.

## emit never breaks a hook

emit always exits 0 and prints nothing. It gives up after 2 seconds, even when
the store hangs or stdin never closes. It ignores flags it doesn't know. Bad
JSON, an unavailable store, a timeout and a panic are all written to
`<state dir>/activity/emit.log`, a log capped at about 1 MB.

## Hooks for dispatched workers

When dispatch starts a Claude Code worker on the local host, it merges the hooks
into `.claude/settings.local.json` in the worker's worktree, or in its workspace
directory for roles without a worktree. The merge keeps every other setting and
every other hook, and it replaces an earlier copy of these hooks, so running it
again changes nothing. In a git checkout, the path is added to the checkout's
`info/exclude`, never to the repository's `.gitignore`, so it never shows up as a
change. If installing the hooks fails, the worker still starts, without its
feed, and the reason is written to `emit.log`. Set
`QUARTERMASTER_ACTIVITY_HOOKS=0` to turn this off.

Workers on remote hosts, and Codex workers, aren't wired automatically.

## Installing hooks for your own sessions

Print the Claude Code settings and merge the `hooks` object into
`~/.claude/settings.json`:

```sh
quartermaster activity hooks --print
```

For Codex, add the printed `notify` line at the top level of
`~/.codex/config.toml`. Codex runs a single `notify` program, so this replaces
any existing `notify` setting:

```sh
quartermaster activity hooks --print --harness codex
```

Sessions you start yourself have no `QUARTERMASTER_BEAD`, so their events have no
task.

## Session states

`quartermaster activity sessions [--since 24h] [--stale 15m] [--json]` folds
each session's latest events into one state:

| state | when |
| --- | --- |
| `waiting_on_user` | the last event was `waiting_on_user`: a permission or idle prompt |
| `working` | the last event was `session_start`, `prompt`, `tool_start` or `tool_end`, within the stale window |
| `stale` | the same, but quiet for longer than `--stale` (default 15m) |
| `idle` | the last event was `stop` |
| `ended` | the last event was `session_end` |

A plain `notification` never changes a session's state. Each session also
reports its task, pane, cwd, the tool it is running now (`tool`, while working),
the last tool it used, its latest summary and its age. Sessions waiting on you
sort first, followed by working, stale, idle and ended sessions, with the most
recent first in each group.

`quartermaster activity [--task T] [--since 1h] [--limit N] [--json]` lists the
raw events.

## Desk

The Activity view on the Desk has a Sessions panel with the same states. A row
that belongs to a task has an **Open** button, which shows that task's session
in a herdr pane on the desk's host (`POST /desk/activity/sessions/open`; see
[workers.md](workers.md)). Apart from that button, the panel is read-only. It loads `GET /desk/activity/sessions` (JSON) and then follows
`GET /desk/activity/sessions/stream`, a Server-Sent Events stream that sends a
new snapshot whenever the feed changes. Under Postgres, the stream wakes on the
`qm_activity` notification. Without it, the stream checks every 3 seconds. If
the stream keeps failing, the panel falls back to polling the JSON every 15
seconds. Both endpoints use the same desk authentication as every other `/desk`
API, accept only GET, and the stream re-checks authentication every time it
wakes.
