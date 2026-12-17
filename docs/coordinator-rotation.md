# Native coordinator session rotation

In delegated `pi-rpc` mode the supervisor can replace its Pi child without restarting the desk, ticker or workers. No model is asked to summarize, approve or initiate the transition. For the separate operator-facing Pi TUI, see [Desk continuity](desk-continuity.md).

- `quartermaster coordinator restart` restarts Pi with the recorded session file. Both the session ID and file must match. There is no fresh or interactive fallback.
- `quartermaster coordinator restart --fresh` starts a distinct persistent session under the same coordinator home and launch policy. Open deliveries are handed off by reference, with clipped goals, checkpoints and lookup instructions (at most 16 entries).
- `quartermaster coordinator status --json` shows the session, last rotation (reason, usage, source, successor and result), and any delivery hold. The restart command waits for the selected successor's **live** control socket after identification and reconciliation. A timeout is not evidence that the request failed: inspect status before retrying.

A manual request can be refused while delivery, a tool, compaction or another transition is in progress. No abort or force-stop is sent. The owner checks `get_state` under serialized delivery admission, journals the source and mode before stdin EOF, waits for child exit and stdout drain, and keeps the lease across startup. An old supervisor without restart support is left alone. With no recorded session, use the normal coordinator start command instead.

## Disposable main sessions

With `[delegated] disposable_main_sessions = true` and task coordinators enabled, the supervisor asks Pi for a fresh main session after each settled main turn. The switch happens in the same Pi child, so running task-coordinator lanes keep their own children and sessions. Before the switch it proves the main session is settled with an empty queue and journals the rotation. Open main-owned delegations are handed to the fresh session only through the by-reference recovery notice; accepted prompts are never replayed. A cancelled or failed switch keeps the old session usable and retries only on later settled turns, while an outcome that cannot be confirmed holds delivery for inspection. Supervisor compaction is off for the main session in this mode; Pi's own threshold still applies inside a long turn. Roll back by setting the option false and restarting the background coordinator.

## Compaction budget

Pi compacts on its own only near the routed model's window, less its `reserveTokens`. On a large-window model that is hundreds of thousands of tokens, and every turn re-reads the whole context. So once a settled turn's `contextUsage` passes `[delegated] compact_at_tokens` (default 100,000), the supervisor sends pi `compact` before the next prompt, and sends nothing until compaction ends. The desk daemon does the same after a settled turn, with `[desk] compact_at_tokens`. The request asks pi for a short summary that points to tasks, delegations and PRs by id instead of restating them, since the summary is re-read on every later turn. Compactions are at least ten minutes apart, and if one leaves more than half the budget, the next waits for twice what it left. A negative value leaves compaction to pi. Durable state (tasks, notes, memories, delegations) lives outside the conversation, so the summary loses little a coordinator cannot look up again.

## Steering inbox updates

An inbox update that arrives during a turn (often a long delegation) is steered into it rather than held until the turn settles. The steer lists the new items as an inbox wake does, costs no model call of its own, and reaches the coordinator in seconds, before an approval prompt it could answer escalates to the desk. One steer is in flight at a time, and updates arriving meanwhile go in the next. The cursor is acknowledged when pi's `queue_update` shows the steer has left its queue. If the turn settles first, the supervisor takes the steer back with `clear_queue` and delivers the cursor as an ordinary inbox wake. Delegations and recovery notices are never steered. `[delegated] queue_inbox = true` turns steering off.

## Automatic fresh recovery

At a settled turn or before delivering an actual prompt, the supervisor asks Pi for `get_session_stats.contextUsage`. This is a control-plane read, **not** an idle model prompt. It uses the effective routed context window reported by Pi, not lifetime token totals or a hard-coded model limit. A missing, null or mismatched sample is unknown. On a new route the next sample uses the new limit; the supervisor cannot predict a provider failover mid-turn.

The high-water mark reserves space for the complete upcoming prompt (conservative UTF-8 byte estimate) and output. The default output reserve is 20% of the window capped at 8,192 tokens. `[delegated] context_headroom_tokens` overrides the reserve (at most half the current window is used). One request estimated larger than the whole available budget does not by itself trigger rotation. An explicit context overflow or unsuccessful overflow compaction is checked **after** `agent_settled`, not `agent_end`; an ordinary rate limit, auth or availability error is not an overflow signal.

A fresh recovery consumes one attempt. Automatic recovery rearms only after the cooldown (five minutes) and a successful turn with low known usage. If the new session immediately overflows, delivery pauses rather than continually restarting. Inspect `rotation_hold` and the request size/provider; when work is waiting, the ticker's existing outage path can surface the decision. Ordinary successful rotation needs no operator action.

## Recovery boundaries

- Pending receipts and queued asks without a receipt are adopted on startup. Accepted deliveries are **not** reissued. For a write of unknown outcome, a matching message in the original session proves delivery; a missing message does **not** prove non-execution. The handoff points to the uncertain work for verification, not replay. Completed tasks do not enter the recovery prompt. Decisions, approvals, receipts, worker state and saved Pi histories stay in their existing stores.
- A crash after journal commit but before the old child exits does not release session ownership: the next owner checks the recorded child identity as well as the lease. A committed transition can finish after the owner and child are gone. An interrupted or failed successor launch does not spend an unbounded series of fresh attempts. Inspect status and choose an explicit restart. If child ownership cannot be proven, startup refuses rather than launching another writer.
- To disable a bad rollout, revert the source change through the normal release process, **not** by editing `exec.json`, deleting sessions, killing a PID, or changing model/tool settings. This feature does not migrate running legacy owners.
