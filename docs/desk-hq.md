# Desk HQ

`/desk` is one page for the operator's jobs: deciding what only you can decide, tracking work, catching up, and talking to the desk agent. It renders no task data on the server: it reads `/desk.json` (every 20 seconds, with an ETag) and the task-updates feed (every minute), and every answer goes through the signed decision routes, passkey binder and autonomy endpoint. `/desk/hq`, its interim address, redirects to `/desk`. Routes, caching and the security boundary are in the [Desk Web UI reference](desk-web-ui.md).

## Decide

Everything only you can do, one item at a time: prompts, questions, run commands, plans, proposals, ready-to-merge PRs and unacknowledged delegation results (the Catch-up queue). Each item shows its title, the one-line question, the evidence line, why it reached you (the task's blocked summary, e.g. a C7 step above its level), and the choices. The worker's full Details block is behind **Full context**.

| Key | Action |
| --- | --- |
| `Enter` | Take the recommendation (opens the decision sheet preselected; confirm with `Enter` or your passkey). On a ready PR it asks the desk to merge; on a delegation result it acknowledges it. |
| `1`–`9` | Pick that choice. |
| `A` | **Let it decide**: raise the task to the lowest level that clears this wait and hand it to the coordinator (`POST /desk/autonomy` with `resume_coordinator`), which takes the recommendation. Offered only when the server marks the wait resumable (an above-level wait with a class and a recommendation; never a CRITICAL card, RUN command, ready PR or result). L8 and L9 carry the default lease. |
| `L` | Later: move the item to the end of the queue for this tab. |
| `J` / `K` | Next / previous item. |
| `F` | Show or hide the full context. |
| `O` | Open the task page. |
| `X` | **Close task**: close the task behind the decision with a reason (prefilled "Dropped from the desk"), which drops the decision without answering it (`POST /desk/close`; passkey sessions confirm with the passkey). Offered on every decision that lives on its task: prompts, questions, run commands, plans and ready PRs. Delegation results and proposals outlive their task and keep **Acknowledge** / **Dismiss**. |
| `D` / `W` / `U` | Switch to Decide, Work or Updates. |
| `C` | Focus the chat composer (on a narrow screen, open the **Desk** tab). |

Nothing is answered without an explicit keypress or click, and passkey sessions confirm every answer and autonomy change with the passkey.

## Work

Every open task on one line, grouped by its derived state: **Agents working** (working, checks failing), **Shipping** (in review, rolling out, merged but not closed), **Waiting on another task** (blocked on a task, named), **Waiting outside**, **Idle** (no agent is moving it), and **Waiting on you** (ready to merge; these are in Decide). `/` focuses the filter.

## Updates

One feed with one read cursor: the last 24 hours of task updates (urgent ones marked), the steps that **ran without you** (AUTO notes, with their class), and what **changed** since you last cleared. **Mark all read** moves the browser's read time and clears the web Catch-up cursor (`POST /desk/catchup/clear`); it never answers or changes a task.

The header keeps the automation picture in view: the global autonomy level (or **Stopped**), how many steps ran without you, how many agents are working, and how many items need you.

## Chat

The desk chat sits beside the active tab on screens 1100px and wider, and behind the **Desk** tab on narrower ones. It talks to the always-on desk daemon (`quartermaster desk daemon install`); without it the chat reads **Offline** and retries every 10 seconds, and the rest of the page keeps working.

- **What you see:** what you asked and what the desk answered. Thinking and tool calls collapse into one **Working: …** line on the turn in progress. Task IDs link to their task pages.
- **Task context:** the chip above the composer names the task your next message is about, and sending prefixes the message with `<id>: ` (never the desk's own commands: `status`, `ack`, `answer`, `close`). It follows the item in view in Decide. **Ask** on a Work row, or **Ask Desk** / **Nudge / Resume** on a task page, pins it until you send or press **×**; on a narrow screen those links open the **Desk** tab. A nudge also drafts the request for you; nothing is sent until you press **Send** or `Enter`.
- **While the desk is working:** **Send (joins current turn)** steers your message into the running turn.
- **Images:** paste, drop, or use **Image** to attach up to 4 PNG, JPEG, WebP or GIF images per message.
- **Uncertain messages:** if the desk may not have received a message (for example after a crash mid-turn), it is outlined with **Edit and resend** and **Dismiss**. Both clear it; **Edit and resend** puts the text and images back in the composer for you to check and send. Nothing is resent on its own.
- **New context:** starts the desk on a fresh model session between turns; the conversation stays.

The chat can only send messages to the desk. It cannot answer a decision, approve a plan or change autonomy; those stay in Decide, behind their confirmations.
