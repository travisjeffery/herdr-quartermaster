# The desk

`/desk` is one page for an operator whose agents run without waiting. Agents do the task they were given, guided by the repository profile and stopped only by the stop lines; the page is where you clear the few calls only you can make, see what is being worked on, and tell the desk agent what you want. Nothing navigates away: task detail, answers, notes, closing a task all happen in place.

It renders no task data on the server. It reads `/desk.json` (with an ETag), the task-updates feed, the live sessions stream, and `/desk/tasks/<id>.json` for the task in view. One stream, `/desk/stream`, tells it when something changed, and it refetches then; it also re-reads `/desk.json` when a desk turn ends. Without the stream it polls `/desk.json` every 20 seconds and the feed every minute; with it, those polls drop to every 2 and 5 minutes as a safety net. Every answer goes through the signed decision routes and the passkey binder. Routes, caching and the security boundary are in the [Desk Web UI reference](desk-web-ui.md).

## Layout

| Zone | What it holds |
| --- | --- |
| Top bar | The automation picture: how many calls need you, tasks working, shipping, waiting and idle, how many steps ran without you, and any tasks a circuit breaker has paused. Each count jumps to its rows. |
| Navigator (left) | One list. **Needs you** first, then every open task grouped by whose move it is: **Working**, **Shipping** (review, merge, rollout), **Waiting** (another task, or outside), **Idle**. A working task shows what its agent is doing right now. `u` switches the list to **Updates**: what ran without you, what changed since you last cleared, and the last 24 hours. |
| Focus (centre) | The selected item: its decision, then the task (state, worker, pull requests, related tasks, plans, description, acceptance, notes) with its actions. |
| Desk (right) | The conversation with the desk agent. |

One selection drives all three: the focus pane shows it and your next message is about it. On screens narrower than 1180px the focus pane and the chat share the right side; under 760px the page shows one zone at a time, with **Queue**, **Detail** and **Desk** tabs at the bottom.

**Needs you** holds what work is waiting on: approval prompts, questions, plans to approve, pull requests ready to merge and delegation results to acknowledge.

## Clearing a decision

Each decision shows its question, the evidence, why it reached you, and its answers. One action is highlighted, and the bar under the answers says exactly what `Enter` will do.

- The worker's recommendation is highlighted, as a one-off answer.
- A stop-line or CRITICAL card and a `RUN:` command have no default, so `Enter` never pre-arms one. Pick an answer, or run the command yourself.
- A ready PR's default merges it through the job store (`POST /desk/actions`); the page shows the action's state (queued, running, done, or blocked with the reason) and, only when the session cannot give the passkey it needs, drafts the request for the desk instead; a delegation result's default acknowledges it.

Picking an answer only highlights it. Only `Enter`, or **Confirm**, sends anything, and a passkey session then signs that exact answer. The page's snapshot carries no answer links: on confirm it asks the server for the one link that answer needs, which the server mints only after re-reading the live decision. The page then re-reads the decision through that link before posting, cannot abandon an answer once it is on its way, and never resends on an unconfirmed outcome. After an answer the next decision is selected. For a moment after the selection moves on its own (an answer advanced the queue, or a refresh removed the row), `Enter` confirms nothing, so a second press meant for the last item cannot answer the next one.

Clearing a decision doesn't put a confirmation over the next one: the queue advancing and the count dropping are the confirmation, and the server's record of the answer stays on the task. Toasts are for news the page can't show in place, like an action queued or blocked, and there's only ever one of them — the newest replaces what came before. An error is the exception: it stays until you dismiss it (tap it, or its **×**), further errors queue behind it, and routine news waits its turn instead of replacing it. A decision that failed doesn't toast at all; its reason stays in the confirmation strip until you close it.

| Key | Action |
| --- | --- |
| `Enter` | Confirm the highlighted action. |
| `1`–`9` | Highlight that answer. |
| `t` | Answer in your own words. |
| `s` | Skip for now: move the item to the end of the queue for this tab. |
| `f` | Show or hide the worker's full context. |
| `Y` | Copy a `RUN:` command. |
| `n` / `N` | Next / previous decision, from anywhere. |

### The decision ledger

Every decision has a stable ID (`dec-<12hex>`), derived from the installation, its kind, its task and what it is about, so the same decision has the same ID on the page, in `/v1/decisions` and in `quartermaster board --decision`. On the PostgreSQL store each one is also a row in `qm_core.decisions` (migration 13): the ticker opens a row when a decision starts waiting and marks it withdrawn when it goes away unanswered, and every answer path (a tap or the page, the board, `quartermaster answer`, a coordinator answer to a routine question, plan approval, acknowledging a delegation result, and the operator closing the task) records it answered, by whom and how. The ledger records outcomes; it never decides whether an answer is allowed. On the file store IDs are the same and nothing is recorded.

Since migration 16 the row also keeps `reason`, the words that came with the answer when there were any: the operator's note on a choice, or their free text when that was the answer (which the ledger used to record only as the literal `free text`, losing the answer itself), the reason a coordinator or a deadline gave for a routine one, and the reason a task was closed under. A row an answer path inserts before the ticker has opened it now carries the question too, though a row the ticker opened keeps its own wording. Acknowledging a delegation result has no reason to give, and an approval prompt records its summary rather than the command body. Reasons are sanitized to one bounded line the way questions already are, and they stay out of the event log, which carries identifiers rather than what anybody wrote. Rows answered before the migration keep an empty reason, because nobody recorded one.

A desk turn reads that back. Every desk prompt carries a `[quartermaster.desk-settled]` block: the decisions answered in the last 72 hours, newest first, at most eight, each with what was asked, what it settled on, who answered and the reason when there is one, and then the memory proposals still waiting (see `quartermaster memory propose` in [commands](commands.md)). Acknowledgements are left out, since a busy day's acks would crowd out the calls that matter, and the whole block stays inside 3,000 bytes — it divides that between the two sections so a busy three days can't starve the proposals out, and it says how many entries it omitted rather than cutting one in half. Stored text is sanitized to one line again on the way out, so a newline in a proposal can't forge a line of the block. The block is the record of what was decided and it approves nothing new; when the operator changes their mind about one of those calls, that correction is exactly what a memory proposal is for.

The block fails soft. On the file store, against a remote bundle, on a store that hasn't been migrated yet, or on any read error or timeout, the turn simply goes without it, because the desk is worth more than its memory of yesterday. Ledger writes are best effort for the same reason, so an unmigrated store breaks no answer path — it just records nothing until `quartermaster store migrate` runs.

### Decision deadlines

Off by default. With `[decisions] deadline_hours = N` (PostgreSQL store), a needs_me question still open N hours after the decision ledger first saw it waiting (within a ticker pass of being asked) and not CRITICAL, at a stop line, or a `RUN:` command, which always stay with you, is acted on once by the ticker (once per decision: a parked question that comes back, or the same question asked again, then waits as usual):

- `on_timeout = "park"` (the default) snoozes the task for another N hours with the reason `decision deadline`, so the question leaves the queue and comes back after it.
- `on_timeout = "recommend"` answers the worker's recommended option as the coordinator, with an `AUTO:` note saying it fired on a decision deadline, but only when the question passes the same gate a coordinator answer does at that moment: a structured question with a recommendation, not CRITICAL, not a `RUN:` command, not passkey-required, carrying no stop line by marker or by the conservative text screen, and with no tripped breaker. Any other question keeps waiting. **Enabling `recommend` reverses "a wait is a state, not a timeout"** ([coordinator API](design/coordinator-api.md)) for the questions it covers.

The page shows a pending deadline on the decision (`parks at Dec 19, 15:00`, or, only when the gate would take it now, `takes 2 (Retry it) at Dec 19, 15:00`; `catchup.actions[].deadline` in the snapshot), and **Cancel the deadline on this decision** in the palette (`POST /desk/decisions/<id>/deadline` `{"action":"cancel"}`, same guards as the other desk mutations) makes that decision wait as it would with deadlines off. A question asked again in other words is a new decision with its own deadline. Approval prompts, plans, proposals, merges and delegation results have none. A firing claims the decision first, so a cancel either lands before it (and the deadline never fires) or is refused because it already fired. A question whose task has no worker goes dormant after `needs_me_parked_days` (7 by default) and leaves the queue, which withdraws its decision, so a deadline longer than that rarely fires for such a task.

### Decision batches

Off by default. With `[decisions] batch_at = ["07:30", "16:00"]` (any store), a routine question waits for the next batch time instead of interrupting you: it appears at once on every surface you pull from (this page, `quartermaster catchup` and its `--json`, the board's decision queue, `quartermaster inbox --questions`, and `quartermaster context`), marked `held until 07:30` (`catchup.actions[].held_until`, `held_until` in the JSON forms), but it raises no desktop alert and no `[notify]` event. At the batch time the ticker sends one notification per sink saying how many decisions are waiting, how many are new in this batch, and how many steps were decided without you since the last batch, with the desk link where `[tap]` is configured; a batch with nothing waiting still says so. The questions in a batch are not pushed one by one afterwards, and their `held until` mark goes; a question asked after a batch waits for the next one.

A routine question is held, including one with no marker at all. Everything else pushes at once: approval prompts, `CRITICAL:` and stop-line questions (by `STOP:` marker, the text screen, or a dial-era class of 8 or 9), `RUN:` commands, passkey cards, and every alert that is not a `needs_me` question. If a held question stops qualifying, it pushes on the next ticker pass.

Times are local wall-clock in the ticker's time zone. Each time is delivered at most once per calendar day: on a daylight-saving day a time that does not exist (02:30 when clocks jump from 02:00 to 03:00) goes an hour later, at 03:30, and a time that happens twice goes once. A ticker restart never sends a time again, and a time missed while the ticker was down goes once on the first pass after it. Turning batches on, or adding a time, never sends a batch for a time already past that day.

The deadline clock is unchanged: it counts from when the question was asked, not from its batch. Keep `deadline_hours` longer than the longest gap between batch times, so a question is seen in a batch before its deadline acts on it.

## Working with a task

These act on the selected task, whether it is a decision or a row under Work. Each opens a one-line strip at the bottom of the focus pane; `Enter` submits and `Esc` cancels.

| Key | Action |
| --- | --- |
| `e` | Add a note (`POST /desk/tasks/<id>/note`). |
| `x` | Close the task with a reason (`POST /desk/close`). Closing drops the decisions that live on the task. |
| `b` | Draft a nudge to the worker in the chat. |
| `O` | Open the worker's session in a pane on the host (`POST /desk/activity/sessions/open`). |
| `o` | Open the pull request in a new tab. |
| `y` | Copy the task ID. |

A task ID anywhere on the page opens that task here. A modified click opens its own page (`/desk/tasks/<id>`).

## Moving around

| Key | Action |
| --- | --- |
| `j` / `k` | Next / previous row. |
| `J` / `K` | Next / previous section. |
| `g` / `G` | First / last row. |
| `z` | Fold the section. |
| `w` / `u` | Work / Updates. `U` marks Updates as read (`POST /desk/catchup/clear`); it never answers or changes a task. |
| `/` | Filter the list. |
| `Space` | Scroll the focus pane. |
| `Esc` | Back out one step: cancel a strip, drop a pick, clear the filter, clear the selection. |
| `Ctrl K` | Every command by name, plus **Go to** any task. Typing anything else offers to send it to the desk. |
| `?` | The key list. |

## Chat

The chat talks to the always-on desk daemon (`quartermaster desk daemon install`); without it the chat reads **Offline** and retries every 10 seconds, and the rest of the page keeps working.

- **What you see:** what you asked and what the desk answered. Thinking and tool calls collapse into one **Working: …** line on the turn in progress. Automated inputs to the desk (delegation results) show as one collapsed **auto** line. Task IDs open the task here.
- **Task context:** `c` focuses the box. The chip above it names the selected task, and sending prefixes the message with `<id>: ` (never the desk's own commands: `status`, `ack`, `answer`, `close`). Press **×** to send without it.
- **Replies:** `r` replies to the desk's last message. `m` moves a cursor through the messages (`j` / `k`); `r` or `Enter` replies to the one under it, and `y` copies it. From the box, `↑` when it is empty (or `Alt ↑` / `Alt ↓` any time) steps the reply target through the conversation. Select part of a message first to quote only that part. A reply is sent as what you wrote plus a reference to the message. The desk daemon puts a short header and a quote of that message ahead of your text for the model, so a desk session that no longer holds the original still has the context; in the timeline it shows as a reference you can click to jump back.
- **While the desk is working:** **Send (joins this turn)** steers your message into the running turn. When your message is about a different task than the running turn's (the chip's `<id>: `), **Run alongside** sends it to a parallel lane instead.
- **Parallel lanes:** start a message with `/parallel ` (the prefix is dropped), press `Alt+Enter`, or use **Run alongside** to run it at once in a lane of its own, beside the desk's current turn, instead of waiting behind it. Up to `[desk] parallel_lanes` (default 15) lanes run at once; more wait their turn in order. A lane's message and its reply carry a **parallel** badge, each turn in progress has its own **Working: …** line, and the status reads **Ready · 2 parallel** while lanes run. The desk's next ordinary turn is told what each finished lane did. Two lanes never change one task at the same time: a command that would waits for the other to finish.
- **Images:** paste, drop, or use **Image** to attach up to 4 PNG, JPEG, WebP or GIF images per message.
- **Uncertain messages:** if the desk may not have received a message, it is outlined with **Edit and resend** and **Dismiss**. Nothing is resent on its own.
- **New context:** starts the desk on a fresh model session between turns; the conversation stays.

The chat can only send messages to the desk. It cannot answer a decision, or approve a plan. Work with no endpoint of its own (creating a task, resetting a breaker) is asked of the desk: the palette drafts the message and you send it.
