# A coordinator per task

Status: phase 1 shipped behind `[delegated] task_coordinators` (default 0, off).

In delegated mode the background coordinator is one pi session. It takes
one prompt at a time. Delegations wait in a FIFO queue while it works. This
design runs a delegation that names a task in a short pi session of its
own, a *task coordinator*. Task coordinators for different tasks run at
the same time. The main session keeps everything else.

## What the data says

One coordinator session, 2026-12-15 22:20Z to 2026-12-16 15:02Z (16.7 hours).
Numbers come from the pi session log, the delivery receipts
(`<exec>/requests/*.json`) and the inbox wake cursors.

| Measure | Value |
| --- | --- |
| Coordinator busy (in a turn) | 12.4 h of 16.7 h (74%) |
| Delegation turns | 26; median 4.2 min, p75 16 min, p90 27 min, max 61 min |
| Model calls per delegation turn | 31.6 (inbox wake: 7.1) |
| Delegations that waited behind another delegation's turn | 11 of 23; median wait 8.4 min, max 43 min, 146 min in all |
| Delegations that waited behind a compaction loop and restart | 3; 404, 178 and 172 min |
| Context per model call in a delegation turn | median 385k tokens before the 100k compaction budget, 107k after |
| Context growth within one delegation turn | median 17k tokens (first to last call); mean over the turn 9k |
| Tokens read per hour | 24.9M, at 71 model calls per hour |
| Inbox wake latency (newest item to prompt) | median 12 s, p90 4 min; 10 of 52 wakes held behind a delegation turn (29 min in all) |
| Delegations that name a task | 19 of 28 prompts; 35 of 51 open delegations |

What a delegation turn does, by command, across the 25 delegation turns:

| Kind | Calls | Delegations using it |
| --- | --- | --- |
| `quartermaster task show` | 366 | 25 |
| `rg`, `grep`, `git diff/log/status` | about 600 | 21 |
| `gh pr`, `gh api` | 252 | 16 |
| `go test` and other builds | 27 runs | several |
| `quartermaster rpc status`, `coordinator status`, `review status` | 439 | 16 to 25 |
| `quartermaster autonomy check` | 148 | 25 |
| `quartermaster dispatch` | 7 | 6 |
| `quartermaster tell` | 20 | 10 |

What this shows:

- The single queue is a real serial bottleneck. Half the delegations
  waited behind another delegation's turn, for 146 minutes in all. A
  replay of the same arrivals and turn lengths with two parallel slots
  gives no waits at all; with one slot it gives 137 minutes.
- One session is also one failure domain. A compaction loop held the
  session for four hours and stalled three delegations for three to seven
  hours each.
- The ~31 calls per delegation are mostly the coordinator checking and
  investigating itself: reading tasks, PRs and diffs, running tests. It
  dispatched a worker in 6 of 25 delegations.
- The cost of each call is the size of the shared session, not the
  delegation. A delegation adds about 17k tokens of its own, but each call
  re-read 107k to 385k.

## Design

### A task coordinator

A task coordinator is a pi RPC child the supervisor starts for one
delegation. It runs in a fresh session under `<exec>/tasks/sessions`. Its
prompt is the delegation prompt the main session would get, plus a short
brief: it owns this task only, it should hand implementation and
investigation to workers, and it must reply before its turn ends. The
operator preferences and clocks header are attached as for any wake.

It ends when its turn settles. If it replied (done, blocked, needs_tj or
parked), nothing more is needed. If the delegation is still open, the
supervisor hands it to the main session as a recovery notice, by
reference. It never sends the delegation again.

A task coordinator pays the fixed prompt again (about 25k tokens on a
fresh session) but stays small. With the measured growth it reads about
25k + 2k brief + 9k = 36k tokens per call, about 1.1M per delegation at
31.6 calls. A delegation in the shared session costs about 3.4M at today's
107k median context, and cost 12M before the compaction budget. So the
per-task session is about three times cheaper per delegation, and keeps
the main session small for the inbox wakes it still handles.

### Routing

The supervisor stays the router. It already owns the delivery queue, the
inbox cursor and every pi child.

- A queued delegation that names a task goes to a task coordinator when
  the cap allows and no task coordinator owns that task. Otherwise it
  waits. Delegations without a task go to the main session as today.
- The main session keeps the inbox, recovery and answers notices.
- An inbox item about a task whose task coordinator is running is steered
  into that turn and left out of the main session's wake. If every new
  item was steered, the main session is not woken. The cursor moves on.
- A steer the task coordinator never used (its turn ended first) goes to
  the main session in a notice of its own. Nothing is dropped.
- While task coordinators run, the main session's inbox wake names the
  tasks they own and tells it to leave them alone.

### Concurrency and conflicts

- `task_coordinators` caps how many run at once (1 to 8). The data says 2
  removes the measured queueing; 3 leaves room for bursts.
- One task coordinator per task. A second delegation for the same task
  waits until the first one's task coordinator ends. Unrelated tasks run
  in parallel.
- Independence is decided by task identity in phase 1. A later phase adds
  a resource graph (see below).
- Each running task coordinator holds a lease file,
  `<exec>/tasks/<hash>.json`, naming the task, the delegation, its pi PID
  and its session.

### Durability and recovery

Task coordinators reuse the delivery receipt. A delegation's receipt goes
pending, intent, then accepted or rejected, exactly as for the main
session. It also records the task (`lane`) and the task coordinator's
session file as provenance. So:

- Intent is written before the prompt is sent. An ambiguous intent is
  settled against the task coordinator's own session file and is never
  replayed.
- A refused prompt is requeued with backoff and ends blocked after five
  refusals, as today.
- A task coordinator that crashes hands its open delegation to the main
  session as a recovery notice. The main session and the supervisor keep
  running.
- On restart, reconciliation reads every receipt, including task
  coordinators'. Pending ones are delivered once. Delivered ones that are
  still open go into the recovery notice.
- Stopping the supervisor waits for running task coordinators to finish
  their turns, as it does for the main session. If one ended with inbox
  items it never used, the supervisor moves the inbox cursor back before
  them, so the next start lists them again.
- Known gap: if the supervisor itself crashes while a task coordinator
  holds unused inbox items, those items are not listed again. The
  delegation itself is still recovered.
- A new supervisor refuses to start while a task coordinator pi from the
  last one is still alive, as it does for the main pi. It removes leases
  whose pi is gone.

## Alternatives

**A thin coordinator that dispatches more to workers.** The data supports
the idea: most delegation calls are the coordinator investigating. But a
prompt change alone does not remove the queue. Even a 10-call delegation
still blocks the next one for minutes, and one bad turn still blocks all.
The task coordinator brief asks for this behavior anyway, so we get both.

**A few long-lived lanes** (say three sessions, tasks hashed onto them).
These keep the cost problem: each lane grows, needs compaction, and can
loop like the main session did. Unrelated tasks hashed to the same lane
still queue behind each other. Short per-task sessions avoid all three.

**A coordinator that lives as long as its task.** There are 35 open
delegations with a task, most parked on workers or the operator. Keeping
a session for each would exhaust any sensible cap and hold idle
processes. Phase 2 resumes a task's coordinator on demand instead.

## Phase 1 (shipped)

Behind `[delegated] task_coordinators = N` (default 0). With 0, nothing
changes.

It does:

- Run delegations that name a task in their own task coordinators, up to
  the cap, one per task.
- Keep untasked delegations, inbox wakes, recovery and answers on the main
  session.
- Steer inbox items about a running task coordinator's task into it, and
  hand unused ones to the main session.
- Use receipts, leases and recovery notices so that a crash or restart
  never delivers a delegation twice.
- Show running task coordinators in `quartermaster coordinator status
  --json` (`exec.task_coordinators`) and stamp their records into the
  supervisor transcript with their task.

It does not:

- Enforce the lease outside the supervisor. The main session or a worker
  can still act on a task a task coordinator owns. The main session is
  only told. (Enforced ownership changes this for Layer 2.)
- Follow up on parked work. Inbox items about a parked delegation go to
  the main session, as today. (Phase 2 changes this.)
- Look past task identity for conflicts.
- Change the desk. Untasked delegations stay on the main session.

## Phase 2: resume on demand (shipped)

On by default with task coordinators; `[delegated] parked_on_main = true`
turns it off.

When inbox items arrive about a task that has no running task coordinator
but has a parked delegation, the supervisor starts a task coordinator for
that delegation instead of waking the main session. Its prompt
(`[quartermaster.task-resume]`) carries the goal, the checkpoint the
delegation parked with, and the new items. It replies done, blocked or
needs_tj if the work is over, or leaves the delegation parked.

- A resume is not a delivery. The delegation's receipt is already
  accepted and does not move, so a resume can never deliver it twice.
- It counts against `task_coordinators`. With no room, or while a pause
  holds lanes back, the items go to the main session as before.
- A queued delegation for the same task takes precedence; the items go to
  the main session meanwhile.
- If the resumed lane can't start, or pi refuses its prompt, the items go
  to the main session in a notice of their own.
- A task is not resumed within a minute of its last task coordinator
  closing, so one whose own last actions raise inbox items can't restart
  itself in a loop. Items in that minute go to the main session.
- A resumed task coordinator that leaves the delegation running, not
  parked or finished, hands it to the main session as a recovery notice,
  like any other task coordinator.
- `quartermaster coordinator status --json` marks it `"resumed": true`.

## Metrics (shipped)

Each task coordinator that closes appends a record to
`<exec>/tasks/runs.jsonl`:
- its task and delegation, and whether it was a resume
- how long the work waited before it started: since the delegation was
  queued, or since the first inbox item that resumed it
- its turn time
- the model calls, context and output tokens and cost in its session
- the delegation's state at close, and whether it went back to the main
  session

`quartermaster coordinator metrics [--since 24h] [--json]` summarizes
them: runs delivered and resumed, peak concurrency, and percentiles of
wait, turn time, calls and tokens. A wait near zero with a peak well
under the cap means the cap is not what holds work back.

## Enforced ownership (shipped)

While a task coordinator runs, a Layer 2 caller that is not that task
coordinator is refused when it acts on the task:
- `quartermaster dispatch`, `tell` and `close` on the task
- `quartermaster coordinator reply` on the delegation it holds

This covers the main coordinator session and the other task
coordinators. The refusal names the owner and says the task's inbox
updates go there. A task coordinator is told apart by
`QUARTERMASTER_COORDINATOR_TASK`, which the supervisor sets on its pi.
Workers, the desk and the operator are not fenced.

The check reads the lane's existing lease file. A lease counts only while
its pi is the process that took it, or for two minutes after it was taken
if no pid was recorded yet, so a crashed task coordinator owns nothing.
The lease stays a local file rather than moving to Postgres: the
supervisor and every coordinator command run on one machine, so the file
is authoritative. A Postgres lease table is worth it once coordinators
run on more than one host.

Not fenced yet: the MCP tools and `work` commands, and beads created
under the task, which the main session has no reason to touch.

## A resource graph (shipped)

Task identity alone decided independence in phase 1. Now two task
coordinators also conflict when their tasks share a resource: a
`lock:<name>` label, or the same `rollout-target:<target>`. A queued
delegation, or a resume, whose task shares a resource with a running
task coordinator waits until it ends, even with room under the cap.
`exec.task_coordinators[].resources` in `coordinator status --json`
lists each running one's resources.

- Resources are read from the task and reused for a minute.
- A task that can't be read has no resources. Dispatch still enforces
  `lock:*` for its workers, and failing closed here would leave the task
  waiting for good.
- Repositories are not resources. Workers use their own worktrees, and
  most tasks share a repository, so serializing on one would undo the
  parallelism. `## Boundaries` is prose; a task that must not overlap
  another says so with a `lock:*` label.

## A router-only main session (shipped, opt-in)

With `[delegated] untasked_lanes = true`, a delegation that names no task
runs in a task coordinator of its own too, keyed `delegation:<id>`, so the
main session only routes: inbox wakes for tasks no task coordinator
holds, recovery notices and dialog answers. Its context stays near the
fixed prompt.

The design first had the desk give every delegation a task. Keying the
lane by the delegation does the same without a task for every quick
question. If the work turns into a task, the task coordinator creates or
finds it and dispatches there.

It is off by default: a quick question loses the main session's
accumulated context and pays a fresh session's fixed prompt. Compare
`coordinator metrics` with the main session's per-wake cost to decide.

## Later phases

None planned. Candidates: a Postgres task lease once coordinators span
hosts; fencing the MCP and `work` paths.

## Turning it on

1. Set `task_coordinators = 3` under `[delegated]` in `config.toml`.
2. Restart the background coordinator so the supervisor reads it.
3. Watch `quartermaster coordinator status --json`: `exec.pending` should
   stay near 0 and `exec.task_coordinators` should list running tasks.

Risks to watch: more parallel model calls (rate limits and cost per
hour), the main session acting on a task a task coordinator owns (only
advisory in phase 1), and parked delegations whose follow-ups still land
on the main session.
