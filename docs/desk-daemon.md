# Supervised background desk daemon

The supervised background desk daemon is an **opt-in** operator-facing `pi --mode rpc` supervisor for reconnectable thin clients (such as a web UI or the thin terminal client `quartermaster desk attach`). The existing in-process Pi desk TUI (`quartermaster desk`) remains the default (`[desk] daemon = false`) and is completely unchanged unless you explicitly opt in.

## Separation from Layer 2 (`quartermaster-exec`)

The desk daemon owns the operator-facing desk layer (`QUARTERMASTER_LAYER=desk`) and never shares state, locks, sessions, sockets, or identity with the Layer 2 background coordinator (`quartermaster-exec`, `QUARTERMASTER_LAYER=exec`):

| Resource | Desk daemon (Layer 1) | `quartermaster-exec` (Layer 2) |
| --- | --- | --- |
| Directory | `<state>/desk/daemon/` (`0700`) | `<state>/coordinator/exec/` (`0700`) |
| Exclusive lease | `<state>/desk/daemon/lease` (`0600`) | `<state>/coordinator/exec/lease` (`0600`) |
| Metadata | `<state>/desk/daemon/daemon.json` | `<state>/coordinator/exec.json` |
| Control socket | `<state>/pi/control/desk-daemon.sock` (`0600` + `.token`) | `<state>/pi/control/coordinator-exec.sock` |
| Sessions | `<state>/desk/daemon/sessions/` | `<state>/coordinator/exec/sessions/` |
| UI event stream | `<state>/desk/daemon/ui-events.jsonl` (`0600`, fsynced) | n/a |
| Input journal | `<state>/desk/daemon/inputs/<input_id>.json` (`0600`) | `<state>/coordinator/exec/requests/` |
| Image attachments | `<state>/desk/daemon/attachments/<id>.{blob,json}` (`0700`/`0600`) | n/a |
| Process layer | `QUARTERMASTER_LAYER=desk` | `QUARTERMASTER_LAYER=exec` |

Layer 2 callers (`QUARTERMASTER_LAYER=exec`) are refused all `quartermaster desk daemon` and `quartermaster desk attach` commands (as well as `quartermaster desk` when `[desk] daemon = true`) by the operator fence.

## Ownership, fencing, and settled rotation

- **Exclusive flock lease:** One supervisor holds `<state>/desk/daemon/lease` across its entire lifetime, including in-place model-session rotations. The Pi child does not inherit the lease descriptor.
- **PID and start-time fencing:** `daemon.json` records supervisor and child PIDs with OS start times (`sameProcess`), refusing startup if a previous Pi child is still alive or if ownership cannot be proven after an interrupted launch.
- **Settled between-turn rotation (`rotate`):** Replaces only the Pi model session (fresh session by default to clear model context, or `--resume` to restart on the saved session) while keeping the exclusive lease, control socket, and UI event stream (`stream_id` and monotonic `seq`) continuous. Rotation refuses with `unsettled` (`409`) whenever a turn, admitted/in-flight input, active tool, compaction, extension dialog, pending wake, wake receipt in flight, or non-empty Pi `get_state` queue is active.

## Disposable model sessions

With `[desk] disposable_sessions = true` (the default), the desk does not keep one long model session. Once a turn settles, `rotate_idle_seconds` (default 0) pass, and nothing is queued, in flight, being steered, compacting, waiting on an extension dialog or pending as a wake, the daemon rotates to a fresh model session through the settled rotation above (reason `disposable`). Pi's own `get_state` must agree it is idle; if it does not, the daemon tries again up to three times, 2 s apart, and otherwise waits for the next turn. Inputs that arrive during the rotation are admitted and wait for the fresh session. Clients mark each rotation as a `session_rotated` divider.

The fresh session's first prompt carries the last three operator exchanges verbatim (each operator message, including messages steered into its turn and, for a [reply](#replies-to-an-earlier-message), the header and quote it was sent under, and the desk's final reply, each clipped to 4,000 bytes keeping its start and end) under a `[quartermaster.desk-recent]` header, ahead of the usual `[quartermaster.desk-handoff]` header and the new message. A follow-up such as "enable it" therefore still resolves. An automated turn — a delegation result the daemon admitted itself, told apart by its `quartermaster-` client or its `handoff-`/`wake-` input id, as the Web UI tells it apart — is not an exchange and never takes one of the three slots, however many results land in a row. The latest one rides in a slot of its own, in time order with the exchanges and labelled `[automated … — not the operator]`, so the fresh session still knows what just landed without reading it as something the operator said. It is dropped once a fresh session accepts a prompt carrying it; the delegations themselves and the desk view keep the rest as live state. A message the operator steers into a running result turn still becomes an exchange of its own, with the turn's reply carried on both sides. A `carry.json` written before the slots were separate can hold results among the exchanges: the daemon moves the latest into the automated slot and drops the rest when it loads the file. Everything else (tasks, delegations, memories, `quartermaster context --view desk`) comes from the stores, as before. Tool output and attachments do not cross over. The exchanges are kept in `<state>/desk/daemon/carry.json` (`0600`), so a daemon restart between a rotation and its first prompt keeps them. If that prompt is refused, its delivery is unknown, or pi handles it without a model turn, the next prompt carries them again. A message starting with `/` goes without them, because pi expands commands, skills and templates only at the start of a message; the next prompt carries them instead. A manual fresh rotation (`rotate`, `/new`) or `start --fresh` forgets the exchanges and the automated turn, since the operator asked for a clean context. A parallel lane gets the same carry, labelled the same way, and reading the automated turn there does not consume it for the main lane.

Whether the session is fresh or not, a desk prompt also carries a `[quartermaster.desk-settled]` block ahead of the handoff header: the decisions answered in the last 72 hours with the reason when one was recorded, and the memory proposals waiting on the operator ([the decision ledger](desk.md#the-decision-ledger) has the bounds and the failure behaviour). The carry and the block answer different questions — the carry is the conversation, the block is what the stores say was settled — so a manual fresh rotation forgets the exchanges and still gets the block. Parallel lanes get it too, read before either lane takes the daemon's locks, since a store read shouldn't hold the daemon up. A message starting with `/` goes bare, the way it goes without the carry.

Every fresh session starts pi with the same arguments, environment, working directory and `AGENTS.md`, so the system prompt and tool definitions stay byte-identical across sessions and the carried exchanges come after them. Pi sends its session id as the provider's prompt-cache key, so a session's first call does not reuse the previous session's cache entry. Later calls in the same turn hit their own session's cache.

A disposable desk never asks pi to compact (`compact_at_tokens` is unused), and no session lives long enough to reach pi's own threshold. If a fresh session fails to start, the daemon restarts pi on the session it was leaving, appends a `rotation_failed` notice and tries again after the next turn. It does not stop the desk. If the daemon is stopped in the middle of a disposable rotation, it records the rotation as pending and the next start finishes it. Each rotation leaves its pi session file in `<state>/desk/daemon/sessions/`. Pi writes that file at the session's first entry, so a rotated session that never took a turn has no file yet; a daemon restart then begins fresh instead of refusing to start. A saved session that did take a turn still requires its file, or an explicit `start --fresh`.

Rollback: set `[desk] disposable_sessions = false` and restart the desk daemon (`systemctl --user restart quartermaster-desk-daemon`, or `quartermaster desk daemon stop` then `start`). The desk then keeps one session and compacts at `compact_at_tokens`, as before.

## Ending the turn at a delegation hand-off

With `[desk] end_turn_at_handoff = true` (the default whenever `daemon = true`), the desk guide has the desk delegate with `quartermaster desk ask "<goal>"` without `--wait`, tell the operator the work is delegated, and end its turn. A delegated prompt no longer holds the desk for as long as Layer 2 works, and prompts sent meanwhile are answered at once instead of queueing behind it.

The daemon reads each hand-off from the line `desk ask` prints (`delegated <id> to ...; follow it with ...`) and, when the turn settles, records the delegation with the operator's request (the turn's messages, including steered ones and a reply's header and quote, clipped to 4,000 bytes) in `<state>/desk/daemon/handoffs.json` (`0600`). When the delegation parks or finishes, the daemon admits an automated input (client `quartermaster-handoff`, id `handoff-<delegation>-<state>`) whose text starts with `[quartermaster.delegation-result]`, quotes the operator's request and carries the result as `desk wait` prints it: the status, and for a finished delegation the live `check:` lines and the `ack:` command. It runs as an ordinary turn, after any running one (it is never steered in), so the reply answers what was asked. Done, blocked, needs-you and canceled results each start one turn; each parked transition starts one, and a delegation that resumes and finishes starts another. A result turn that delegates again carries the original request forward.

A finished delegation's desk wake makes the daemon look at once; a parked one has no desk event, so pending hand-offs are also read every 15 s. The input id makes a result admitted once, across restarts; hand-offs whose delegation never parks or finishes are dropped after 7 days, and at most 32 are followed. A turn interrupted before it settles records no hand-off, and a `desk ask --wait` (the output says `waiting up to`) is not a hand-off: its turn already answers with the result. Either way the result still reaches the desk view and the next prompt's handoff header.

Rollback: set `[desk] end_turn_at_handoff = false` and restart the desk daemon (`systemctl --user restart quartermaster-desk-daemon`, or `quartermaster desk daemon stop` then `start`). The restart rewrites the desk guide back to `desk ask --wait`, and the daemon stops noting hand-offs; `handoffs.json` is left as it is and is read again if the setting is turned back on.

## Model-free wakeups and ack-filtered handoff

- Wakeups (`op: "wake"` on `desk-daemon.sock`, or opt-in `desk-inbox.sock` compatibility when `[desk] inbox_socket = true` and no live in-process desk TUI owns that socket) advance only the daemon's durable wake watermark and drain between turns via `pendingDeskWake` and `renderDeskHandoff`.
- **Zero idle model turns and zero empty deltas:** A wake never prompts Pi when idle. If `(wake_ack, through]` has no remaining pending work (for example, already acknowledged or cleared), no UI event is written and `wake_ack` does not advance. Non-empty deltas append a strictly render-only `handoff_refs` UI card before advancing `wake_ack`.
- **Next-turn handoff:** When a user submits a prompt, current unacknowledged desk references are attached as data only (capped at 16 references plus overflow count; omitting `desk ack`-acknowledged completions and never carrying command bodies, options, tap links, choices, or approvals).

## Render-only UI event stream and cursor resume

`<state>/desk/daemon/ui-events.jsonl` (`0600`) is an append-only, fsynced JSONL log identified by a persistent `stream_id` and strictly monotonic `seq` (`1, 2, ...`).

- **Strictly render-only:** Records submitted inputs (`input_admitted`, with the resolved `reply_to` when the input replies to an earlier message) and state transitions (`input_state`), turn lifecycle (`turn_start`, `turn_end`), streaming deltas and completed replies (`assistant_thinking_delta`, `assistant_text_delta`, `assistant_message`), redacted tool summaries (`tool_start`, `tool_update`, `tool_end`), wake reference cards (`handoff_refs`), acknowledgements (`desk_ack`), rotation markers (`session_rotated`), and notices (`daemon_notice`). Replaying events from a cursor or loading a snapshot never replays commands, sends `coordinator ask`, executes tools, or grants/replays approvals.
- **Cursor resume and reset:** Clients fetch a `snapshot` (returning `stream_id`, `base_seq`, `last_seq`, formatted `cursor = "<stream_id>:<last_seq>"`, recent events, inputs, uncertain inputs, and live handoff refs) and tail `events` from `(stream_id, after_seq)`. Mismatched `stream_id`, cursors ahead of `last_seq`, expired cursors below `base_seq - 1`, or slow-consumer overflows return an explicit `reset_required` signal (HTTP `410 Gone` on initial SSE connect or SSE `event: reset_required` mid-stream) so the client reloads `snapshot`.

## Client-owned unsent drafts and idempotent input admission

- **Unsent drafts stay on the client:** The daemon never stores or mutates unsent editor buffers and rejects empty submissions.
- **Durable admission before acknowledgement:** Each submission carries a client-generated `input_id` and optional `client_id`. Text-only clients use the `submit` socket operation. Image submissions use `submit_with_attachments` with optional text and 1–4 validated `attachment_ids` from `<state>/desk/daemon/attachments/`. An older daemon rejects this operation rather than admitting a caption without its images; update the daemon before retrying. A [reply](#replies-to-an-earlier-message) uses `submit_reply`, with or without images, for the same reason. The daemon hashes the payload (including attachment IDs and the reply reference when present; a text-only payload's hash is the SHA-256 of its text, as it always was) with SHA-256 and atomically persists `<state>/desk/daemon/inputs/<input_id>.json` (`0600`, fsynced) plus the `input_admitted` UI event (metadata only — never raw base64 in `ui-events.jsonl` or `events.jsonl`) before acknowledging admission, then loads and base64-encodes `images` into Pi's `prompt` RPC command at dispatch time.
  - Equal `(input_id, payload_sha256)` retry returns the existing durable record with `deduped: true` (`200 OK`) and never re-submits to Pi.
  - Conflicting payload for an existing `input_id` is rejected with `conflict` (`409 Conflict`).
  - Process crash or Pi exit while an input is `inflight` or `accepted` transitions it to `uncertain` (recording read-only `session_confirmed` provenance) and holds it for explicit reconciliation (`inputs` / `reconcile`) without ever automatically re-sending it to the model.

## Replies to an earlier message

An input may carry `reply_to`, naming the timeline message it replies to by the ID the UI event stream already keys that message on: `{"turn_id": "turn-…"}` for a desk message (a routed command's `code-…` turn included) or `{"input_id": "…"}` for an operator or automated input, never both. Those IDs are in every event of the message, so they hold across daemon restarts, model-session rotations and a rewrite of a damaged `ui-events.jsonl` under a new `stream_id`. An optional `quote` (up to 16 KiB) is the part of the message the operator selected.

- **Checked at admission:** The daemon reads the message out of its own UI event stream, as clients render it: an input's admitted text, or a turn's finished messages without their `[tool call: …]` lines, then any text still streaming. A reference the stream does not hold, or a message with no text, is refused with `bad_request` (`400`) and nothing is admitted. The reference is part of the payload hash, so a retry with a different `reply_to` (or with none) is a `conflict`; an equal retry dedupes before the reference is looked up again.
- **The quote:** `quote` is used when it is part of the message, compared after normalising line endings, surrounding space and runs of blank lines, and then on letters and digits alone, because a selection is made in the rendered message, where the Markdown markup is gone and the whitespace has moved. Anything else is ignored. The quote is then bounded to 8 lines and 600 characters with an ellipsis; without a usable `quote` it is that bounded start of the message. It comes from the stream, so it is as redacted as the timeline.
- **What is stored and shown:** The input record and its `input_admitted` event keep the text as typed and a resolved `reply_to`: the ID, `who` (`desk`, `you` or `system`), `at` (when the message was sent) and the bounded `quote`. Clients render the reference from that; `quartermaster desk attach` shows it as a `↪ replying to …` line above the text.
- **What the model reads:** Wherever the input goes to the model (the prompt, a steer into a running turn, the carried exchanges of a disposable session, a delegation hand-off's request) the daemon writes `[replying to the desk's message from HH:MM (<id>)]` (or `my message`, `an automated update`; the time is the daemon host's), the quote as a Markdown blockquote, a blank line, and the operator's text. A session that no longer holds the original therefore still has the context.
- **Never a command:** An input with `reply_to` is not routed (see below), whatever its text, and starts with the header, so pi does not expand a `/` in it. It is chat input like any other and answers nothing but the conversation.
- **Mixed builds:** A daemon built before `submit_reply` refuses the operation, and the client reports that the daemon is older and must be restarted; the text is never admitted without its reference. A client built before `reply_to` (an open page from the previous build) keeps sending the header and quote inside the text through `submit`, which is admitted as plain text as before, and the Web UI still reads that header when it draws the history. Such a client ignores `reply_to` on events and shows a newer client's reply as its text alone.

## Steering a running turn

A message sent while the desk is in a turn is steered into that turn: pi delivers it after the current tool calls, before the next model call, so it reaches the model in seconds and is answered in that turn's reply. A message starting with `/` waits for the turn instead, since pi would expand it. `/queue <text>` in attach also waits for the turn to end, and `/stop` stops the current turn (never the daemon).

The daemon counts a steer as delivered when pi's `queue_update` shows it has left the steering queue, and completes the input with the turn. If the turn ends first, the daemon takes the steer back with `clear_queue` and sends it as a new prompt. A steer whose fate is unknown is held as uncertain, never resent. `[desk] queue_input = true` turns steering off.

## Parallel lanes

The main lane runs one model session and one turn at a time, so a message about one task waits behind a long turn about another. An input submitted with mode `parallel` (`--parallel` on `desk daemon submit`, `/parallel <text>` in attach, `/parallel `, `Alt+Enter` or **Run alongside** in the Web UI) runs at once in a lane of its own instead:

- **Admission:** it is admitted and persisted like any other input (`inputs/<id>.json`, with `mode: "parallel"` and its `lane`), and its events in `ui-events.jsonl` and `events.jsonl` carry the lane, so clients show one timeline. It is never routed, steered or queued behind the main lane.
- **The lane:** a short-lived pi started with the main child's arguments, environment, working directory and AGENTS.md (so its system prompt and tools are byte-identical and share the prompt cache), plus `QM_DESK_LANE=<lane>`. Its first prompt is a lane header, the main conversation's last exchanges (as a disposable session carries them), any lane results not yet folded back, and the message. The pi is stopped once its turn settles.
- **Cap:** at most `[desk] parallel_lanes` (default 15; `0` refuses `parallel` inputs) run at once. More wait, oldest first, in a parallel queue and start as lanes free; they never fall into the main queue. `desk daemon status` reports `parallel_running`, `parallel_queued` and `parallel_cap`.
- **Fold-back:** when a lane's turn completes, what it was asked and its final reply (each bounded like carried exchanges) are saved in `foldback.json` and put ahead of the main lane's next prompt under `[quartermaster.desk-lanes]`, so the desk neither contradicts nor redoes them. They are dropped once pi accepts that prompt into a turn, and survive a restart until then.
- **Per-task locks:** the main child runs with `QM_DESK_LANE=main` while lanes are on. With `QM_DESK_LANE` set, the commands that change a task (`close`, `dispatch`, `answer`, `resolve`, `resume` and the changing verbs of `task`; notes are not locked) hold an exclusive lock on `<state>/desk/locks/<task>.lock` for their whole run. One that cannot take it within 30 seconds fails with `task <id> is being changed by another desk lane; retry after it finishes`. Without `QM_DESK_LANE` (workers, the operator, the ticker) nothing is locked.
- **Rotation and shutdown:** lanes are not part of the main lane's settled check, so a main rotation neither waits for nor stops them. Stopping the daemon stops every lane's pi and marks a lane input that had not settled uncertain. On start, a parallel input never sent goes back to the parallel queue (or is rejected if lanes have since been turned off), and one in flight or accepted is held uncertain, never resent.

## Commands answered without a model call

With `[desk] route_inputs = true` (the default), four exact commands typed into the desk are answered in code, without a model call:

| Command | What runs |
| --- | --- |
| `status` (or `status?`) | `quartermaster context --view desk`, and its output is the reply |
| `ack <id> [<id>...]` | the daemon's own ack, as the Web UI's ack button does (up to 16 ids, each one a pending delegation result or alert) |
| `answer <task> <n>` | `quartermaster answer <task> <n> --expect <hash> ... --by <operator>`, the command the desk view's `then:` line shows, for the task's one live card that has option `n` (`answer quartermaster-exec <n>` answers Layer 2's own question) |
| `close <task> --reason <text>` | `quartermaster close <task> --reason "<text>" --by <operator>`; the reason may be quoted |

The grammar is exact. The message must be one line with no images and no `reply_to`, the verb first and nothing after the command. A message starting with `/` belongs to pi and is never routed, and neither is a delegation's automated result turn. Anything else goes to the model unchanged, and so does a command that does not resolve: an id with nothing pending, a task with no live card, two live cards, an option the card does not have, a `RUN:` command, or a free-text question. A bare `2` or `yes` always goes to the model, because it may answer the model's own question rather than a card.

The router adds no authority. `answer`, `close` and `status` run the same `quartermaster` command the desk guide tells the model to run, with the desk model's environment and working directory, so every guard applies as it does to the model: the expected hash, task ownership, a card that needs a passkey (refused; confirm it on its tap page), and `close`'s checks. A refusal is the reply, marked as an error, and nothing retries it. With `[tap] self_host_webauthn = true`, where closing from the Web UI needs a fresh passkey, `close` goes to the model too.

A command is routed only while the desk is idle: no turn running, nothing in flight, queued or being steered, and no model-session rotation under way. Otherwise it goes to the model as usual. While a routed command runs, the daemon treats it as the input in flight, so a message sent meanwhile waits for it and turns stay in order. The input is recorded in flight before the command starts. If the daemon stops mid-command, or the command runs past two minutes, the input is held as `uncertain` for reconciliation and never run again.

In the timeline a routed command is a turn like any other: the operator's message, a turn whose id starts with `code-`, and a reply from provider `quartermaster`, model `no model call`, with reason `handled_without_model` on its events. With disposable sessions the exchange is carried into the next fresh session like a model turn's. `quartermaster desk metrics` counts a routed input in its prompt totals (by source and state) but not in its timings, since it never reached the model.

Rollback: set `[desk] route_inputs = false` and restart the desk daemon (`systemctl --user restart quartermaster-desk-daemon`, or `quartermaster desk daemon stop` then `start`). Every message then goes to the model, as before.

## CLI commands and opt-in config

All commands require operator authority (refused under `QUARTERMASTER_LAYER=exec`):

```text
quartermaster desk attach [--start] [--wait 30s] [--limit N] [--client ID] [--show-activity] [--show-thinking] [--responses-only] [--keybinds default|emacs|vim]
quartermaster desk [--direct] [--no-start]    # when [desk] daemon = true
quartermaster desk daemon start [--fresh] [--wait 30s] [--json]
quartermaster desk daemon stop [--wait 30s]
quartermaster desk daemon status [--json]
quartermaster desk daemon install [--no-start] [--json]
quartermaster desk daemon uninstall [--json]
quartermaster desk daemon rotate [--resume] [--reason R] [--wait 30s] [--json]
quartermaster desk daemon snapshot [--limit N] [--json]
quartermaster desk daemon events [--stream-id ID] [--after-seq N] [--limit N] [--follow] [--json]
quartermaster desk daemon submit --id <input_id> [--client ID] [--attach <image> ...] [--parallel|--queue] [--json] [text]
quartermaster desk daemon wake [--through <stamp>] [--json]
quartermaster desk daemon ack <id>... [--json]
quartermaster desk daemon inputs [--id <input_id>] [--uncertain] [--json]
quartermaster desk daemon reconcile <input_id> [--decision D] [--note N] [--json]
```

Optional `[desk]` settings in `config.toml` (defaults shown):

```toml
[desk]
daemon = false
context_headroom_tokens = 0
compact_at_tokens = 0  # 0: compact between turns past 100000 context tokens; negative: leave it to pi (only with disposable_sessions = false)
disposable_sessions = true  # true (default): fresh model session after each settled turn, carrying the last 3 exchanges; false: one long session
rotate_idle_seconds = 0     # wait this long after a settled turn before a disposable rotation
parallel_lanes = 15    # run up to this many parallel inputs at once, each in its own short-lived session; 0: off (at most 64)
queue_input = false    # true: hold messages sent during a turn until it ends (no steering)
end_turn_at_handoff = true  # true (default): end the desk turn when it delegates and start a new one with the result; false: wait in `desk ask --wait`
route_inputs = true    # true (default): answer status, ack, answer and close without a model call; false: every message goes to the model
inbox_socket = false
keybinds = "emacs"     # "emacs" (default), "vim", or "default"
responses_only = true  # true (default): hide thinking & tool activity on startup; false: opt in to full activity
```

### Opt-in `[desk] daemon = true` behavior

- When `[desk] daemon = false` (the default), bare `quartermaster desk` opens or focuses the existing in-process desk session unchanged. You can still attach explicitly at any time with `quartermaster desk attach` (which connects if the daemon is running, starts it first if `--start` is passed, or prints offline guidance if stopped).
- When `[desk] daemon = true`, bare `quartermaster desk` attaches to the supervised background desk daemon, starting it cleanly if stopped unless `--no-start` is passed. Pass `quartermaster desk --direct [--agent K]` to bypass the background daemon and open the in-process desk session instead.

## Timing prompts (`quartermaster desk metrics`)

`quartermaster desk metrics [--since 24h|Nd|YYYY-MM-DD] [--sessions N] [--json]` reports where desk prompts spend their time and how many tokens each agent role spends, from records already kept: each input's admitted, sent, accepted and completed times (`inputs/*.json`), the stamped pi RPC transcript (`events.jsonl`, then the rotated `events.jsonl.1`), and the agents' session records (below). It is read-only, prints aggregates only (never a prompt's, message's or tool call's text), and is not refused under `QUARTERMASTER_LAYER=exec`, so Layer 2 can run it too.

For the prompts submitted in the window it shows:

- prompts by source (web or tty, from the client id) and state;
- submit to accepted, split into prompts that came in while the desk was idle and those that queued behind a running turn, a compaction or another prompt;
- accepted to completed (p50, p90, max), and model calls and tool calls per completed prompt. Each call counts toward one prompt: the latest-accepted prompt whose window holds it. Tool calls count every execution, a `codemode` call and each call inside it alike;
- delegated prompts (their window holds a `quartermaster desk|coordinator ask`), prompts that only checked Layer 2 (`status` or `wait`), and prompts the desk answered alone, each with its accepted-to-completed time;
- the desk's busy time, the union of the prompts' windows (a steered prompt's window lies inside the turn's and counts once), split into categories. An instant in two counts toward the first in this order, so the categories add up to the busy time:
  - `compaction`;
  - `layer2_ask`, `layer2_wait`, `layer2_status`: tool calls running `quartermaster desk|coordinator ask|wait|status`;
  - `tool_<kind>`: other tool calls by kind (`codemode`, `bash`, `read`, `edit`, `write`, `grep`, `find`, `ls`, `web`, `mcp`, `other`). A codemode call's inner calls count before it, so `tool_codemode` is only its own time;
  - `model_first_event` (the request going out, pi's `message.timestamp`, to `message_start`), `model_streaming` (`message_start` to `message_end`), and `turn_setup` (the turn's start to the request);
  - `model_session`: a model call that only the desk's session record has, before the event log (not split);
  - `before_turn` (the prompt accepted, its turn not yet started), `after_turn` (the turn ended, the prompt not yet completed), and `between_turns` (a prompt open with no turn running);
  - unattributed: `in_turn_unrecorded` (a turn running with no step recorded) and `no_record` (no event and no session record covers it). The report gives their share.

  The five coarse parts of earlier reports (compaction, Layer 2 ask/status/wait, other tools, model calls, other) are still printed and in the JSON's `busy.parts`, each a group of the categories. Desk turns outside any prompt window (a turn a wakeup started) are reported apart;
- compactions started in the window, by reason, with their durations and how many overlapped a prompt.

For the delegations created in the window (not counting the supervisor's desk actions) it shows p50, p90 and max for each hop: created to delivered, delivered to Layer 2's first reply, that reply to the desk's ack, and created to ack. *Delivered* is when Layer 2 got the delegation: a pi-rpc Layer 2's `queued -> running` event, or for a herdr-backed Layer 2 the moment the ticker hands it a queued brief, which stamps every delegation still queued. *Replied* is Layer 2's first parked or final event, not counting the ticker parking a stalled delegation or a cancel. *Acked* is `quartermaster desk ack` (or the daemon's ack) archiving the delegation's result. The delivered and acked stamps go to an append-only `<state>/desk/delegation-stamps.jsonl` beside the store, so they need no store schema change; a delegation created before them has neither.

### Session records and tokens

The event log rotates within about a day, so a longer window holds prompts it no longer covers. Unless `[desk] metrics_sessions = false`, the report also reads the agents' session records, which keep the whole session:

- for the desk's busy time before the event log's oldest stamp, the desk's pi sessions (`<state>/desk/daemon/sessions`): each assistant message from its request for its `durationMs` (`model_session`), and each tool result for its `durationMs` up to its timestamp, by kind, with the Layer 2 call its command or code makes. Those calls count toward their prompts too, a codemode call once (its inner calls are not recorded there);
- for tokens, every role's sessions with a call in the window: pi sessions of the desk, of the pi-rpc coordinator (`<state>/coordinator/exec/sessions`, and `exec/tasks/sessions` for its task lanes) and of each pi worker (`<state>/rpc/<task>/sessions`); and Claude Code transcripts (`~/.claude/projects`, or `$CLAUDE_CONFIG_DIR/projects`), whose role is the working directory they record: the coordinator's home, the desk's directory, or a worktree under the worktree root (a worker; its task comes from the worker record when one is left, else the worktree's name). Codex sessions are not read.

For each role and each session (most tokens first; `--sessions N` lists N a role in the text report, 0 all, and `--json` always lists all) it gives the model calls, fresh input, cache read, cache write and output tokens, and context per call (the prompt a call sent: input plus cache read and write) at p50, p90 and max. A Claude Code message is written once per content block with the same usage, so it counts once. Side calls, a Claude Code session's subagents' and a pi session's compaction summaries, add to the token totals but not to the calls or the context per call.

`[desk] metrics_sessions = false` rolls this back: the report reads only the inputs and the event log, as before, and leaves `tokens` out of `--json`.

## Round trips per prompt

A desk model call costs about 5.5 s whatever it reads, plus about 3.5 s per 100k prompt tokens and 2 s per 1k output tokens (97% of its prompt tokens are cache reads). So the number of calls per prompt sets a prompt's latency more than the context's size. Over 58 web prompts before the blocking wait, 45% of the desk's model calls polled Layer 2 (`desk status`, `sleep`), 12% re-read the desk view (2.3 times per prompt), and verifying and acknowledging a result took several more calls (`task show`, `gh`, `desk ack`). To cut them:

- With `[desk] end_turn_at_handoff = false`, the desk follows a delegation with one blocking call, `desk ask --wait` (then `desk wait <id>` after exit 6), never by polling. By default it ends its turn at the hand-off instead (see *Ending the turn at a delegation hand-off*).
- When a wait ends on a finished delegation, `desk ask --wait` and `desk wait` also print `check:` lines, read live as the wait ends: each task the delegation names (up to 6) with its status and title, and each pull request its typed result, its summary or those tasks' latest notes name (up to 4, read side by side within 15 s) with its state, head, review decision and checks; then the `ack:` command while its result waits in the desk inbox. With `--json` they are under `check`. What can't be read is printed as unreadable, not left out. `coordinator ask --wait` prints no check.
- The prompt's `[quartermaster.desk-handoff]` header lists what is pending; with no header nothing is, so the desk reads `quartermaster context --view desk` once, when the header lists something or the operator asks how things stand.
- After a compaction, pi's quartermaster extension no longer puts the worker's `quartermaster task prime` into the desk session, whose guide is in its system prompt: while it did, the desk searched memories on most prompts.

With disposable sessions (the default, see above) the desk does not compact at all; the rest of this paragraph applies with `disposable_sessions = false`. `compact_at_tokens` stays at 100,000. The supervisor's compactions run between turns, take about 45 s and leave about 35k tokens, so the context runs from about 35k to a little past 100k. A 70k budget, the lowest a 35k floor allows, would save about 0.5 s per model call and compact twice as often. The 250 s compactions seen before the budget existed were pi's own threshold compactions, with no instructions: one session compacted 35 times back to back, each time from about 445k tokens, each summarizing about 220k tokens into a 12k-token summary.

## Running as a background service

To keep `quartermaster desk daemon serve-desk` online across crashes, logins, and reboots, install the managed user service (requires `coordinator_mode = "delegated"`, `pi` as the desk agent, and `~/.local/bin/quartermaster` from `quartermaster configure`):

```sh
# If you previously started a detached daemon manually, stop it first so the
# service manager can acquire the exclusive lease cleanly:
quartermaster desk daemon stop

# Install, reload, enable, and start the user service:
quartermaster desk daemon install
```

Optional `[desk]` toggles in `config.toml` (`serve-desk` still runs cleanly for `quartermaster desk attach` and `/inbox` even if both stay `false`):

```toml
[desk]
daemon = true         # bare `quartermaster desk` attaches to the daemon
inbox_socket = true   # accept desk-inbox.sock wakeups when no in-process desk TUI owns it
```

- **Linux (`systemd --user`):** Writes `~/.config/systemd/user/quartermaster-desk-daemon.service` and `quartermaster-desk-daemon.service.d/quartermaster.conf` (resolved `quartermaster` binary path, `PATH` including `pi` and mise shims, the tasks directory under both spellings when not using the PostgreSQL store, plus `QUARTERMASTER_CONFIG_DIR`/`QUARTERMASTER_STATE_DIR`/`QUARTERMASTER_STORE` when set), then runs `systemctl --user daemon-reload` and `systemctl --user enable --now quartermaster-desk-daemon.service` (pass `--no-start` to stage the unit without enabling or starting it). Re-running `install` while the service is already active refreshes the files and runs `daemon-reload` + `enable --now` without interrupting an active Pi turn; run `systemctl --user restart quartermaster-desk-daemon.service` between turns to apply updated `PATH` or `Environment=` values.
  - **Ordering and restart safety:** Orders `After=quartermaster-postgres.service` without `Requires=` so non-PostgreSQL setups start cleanly, enables under `WantedBy=default.target`, uses `Restart=on-failure` (`RestartSec=3s`, `StartLimitBurst=5` per `300s`) so crashes and unexpected Pi exits restart automatically while an explicit `quartermaster desk daemon stop` exits `0` without causing a restart loop, and sets `KillMode=mixed` with `TimeoutStopSec=45s` so `SIGTERM` reaches only the supervisor to close Pi's stdin cleanly via EOF and settle `daemon.json` and the flock lease.
  - **Stay online across logouts and reboots:** Enable systemd user lingering once with `loginctl enable-linger "$USER"`. Inspect service state and logs with `systemctl --user status quartermaster-desk-daemon.service` and `journalctl --user -u quartermaster-desk-daemon.service -f`.
- **macOS (`launchd`):** Writes `~/Library/LaunchAgents/com.travisjeffery.quartermaster.desk-daemon.plist` (`KeepAlive.SuccessfulExit = false`, `ThrottleInterval = 3`, `ExitTimeOut = 45`, logs under `~/Library/Logs/quartermaster-desk-daemon.log`) and loads it with `launchctl bootstrap`.
- **Rollback / uninstall:** Run `quartermaster desk daemon uninstall` (idempotent). On Linux it disables and stops `quartermaster-desk-daemon.service`, removes the unit and managed drop-in, and runs `systemctl --user daemon-reload`; on macOS it runs `launchctl bootout` and removes the plist. Uninstalling never deletes `<state>/desk/daemon/` history or sessions, and setting `[desk] daemon = false` returns bare `quartermaster desk` to the in-process desk TUI.

## Thin terminal client (`quartermaster desk attach`)

`quartermaster desk attach` connects to `<state>/pi/control/desk-daemon.sock` (with its `0600` `.token`) via `DeskDaemonClient` so desktop terminal sessions and remote `/inbox` web clients share the exact same live background desk daemon session and streaming conversation simultaneously.

- **Cursor resume and automatic resync:** Loads `snapshot` on connect, follows live `events` (`follow: true`) from `(stream_id, after_seq)`, and automatically resyncs from a fresh `snapshot` on `reset_required` (e.g. slow consumer or cursor mismatch) or reconnect after daemon restart. While the daemon is down the client says so and keeps redialling with backoff (250ms, capped at 3s); going live clears that message, so the status line never describes a restart that already ended. The daemon advertises its idle heartbeat period in the stream's `ready` frame (`heartbeat_ms`), and a stream silent for three periods counts as dead however open the socket looks — the client drops it and reconnects rather than showing Live over a wedged daemon. A daemon too old to advertise a period gets the 15s default.
- **Responses-only default & opt-in full activity rendering:** By default (`[desk] responses_only = true` when omitted), `quartermaster desk attach` starts in non-destructive **responses-only** mode, hiding both assistant thinking lines and tool-execution rows while retaining all underlying segments in memory; active thinking/tool-only turns show a minimal `working…` indicator until response text arrives, and settled thinking/tool-only turns omit empty assistant blocks. Opt in to full activity on startup with `--show-activity`, `--responses-only=false`, `[desk] responses_only = false`, or `--show-thinking` (which also reveals activity and expands thinking), or toggle live at any time with `Ctrl-O`, `/responses`, `/activity`, or `Ctrl-T` / `/thinking` without reconnecting. Full activity mode displays user inputs with durable state badges (`admitted`, `running`, `done`, `failed`, `uncertain`, `reconciled`) and, on a [reply](#replies-to-an-earlier-message) sent from the Web UI, a `↪ replying to …` line (shown in both modes; attach has no reply command of its own), muted/collapsible assistant thinking deltas (`Ctrl-T` or `/thinking`), streaming assistant text deltas and finalized replies, redacted tool start/update/end summaries, render-only `handoff_refs` cards, `desk_ack` entries, `session_rotated` dividers, and daemon notices.
- **Client-owned draft durability and idempotent retry:** Unsent composer drafts remain strictly client-side and survive incoming stream events, reconnects, snapshot resets, and context rotations. Each draft receives a stable `input_id` that is reused automatically on retry after a failed/unconfirmed submit so the daemon deduplicates (`deduped: true`) without double-sending to the model. Editing a draft after a failed attempt rotates to a fresh `input_id` to prevent payload conflicts.
- **Hard authority wall:** Strictly a chat client. It enforces the operator fence (`QUARTERMASTER_LAYER=exec` refused), never answers operator approval prompts or decision cards (use `quartermaster board` or `quartermaster answer`), and never stops the background desk daemon.
- **Client commands and shortcuts:**
  - `/new [--resume] [reason]` — request settled between-turn model context rotation (`op: "rotate"`) while keeping earlier timeline history visible.
  - `/reconcile [<input_id> [decision] [note]]` — list uncertain inputs, explicitly reconcile one without auto-resending, or use `/reconcile copy-text <input_id>` to copy just its text under a fresh `input_id`. Listing does not remove staged images. Copying text refuses while images are staged; reattach any original images before sending.
  - `/ack [<id>...]` — list pending handoff references or acknowledge relayed delegation results / manual desk notices.
  - `/status` — fetch and display live daemon status.
  - `/responses [on|off|all]` / `/activity [on|off]` (`Ctrl-O`) — toggle or set responses-only mode (default on; hides thinking lines and tool-execution rows while retaining all segments in memory; works across `default`, `emacs`, and `vim` keybind modes).
  - `/thinking` (`Ctrl-T`) — expand or collapse muted assistant thinking deltas; when responses-only is active, turning thinking on also reveals full activity so thinking is immediately visible.
  - `/keybinds [default|emacs|vim]` — show or switch the composer keybind mode at runtime (`[DEFAULT]`, `[EMACS]`, or `[VIM INSERT]`/`[VIM NORMAL]` badge in the status line).
  - `/attach [<path>|paste|rm N|clear]` / `/unattach [N|all]` — attach a local image file (PNG, JPEG, **still** WebP, or GIF; up to 5 MiB, max 4 per message), paste a clipboard image, or remove staged attachments.
  - **Image paste & pending attachment chips:** Press `Alt+V` or `Ctrl-V` (across `default`, `emacs`, and `vim` modes) to paste an image directly from the system clipboard (`wl-paste` on Wayland, `xclip`/`xsel` on X11, `pngpaste`/`osascript` on macOS), or paste/drop a local image file path via bracketed paste (auto-attached if the file exists and validates as a supported image, otherwise inserted cleanly as text). Staged attachments appear as compact removable chips above the composer (`Ctrl-X`, `Backspace` on an empty prompt, or `/unattach` removes them), support image-only submission with empty text, and render as `[image #N]` indicators in the timeline.
  - `/resync` (`Ctrl-R`) — reload snapshot and reconnect the live stream (preserving any unsent draft).
  - `/detach` (or `Ctrl-C`, plus `Esc` when idle outside `vim` mode) — detach cleanly while leaving the background desk daemon running untouched.
  - `Enter` sends, `Alt+Enter` / `Ctrl-J` inserts a newline, `PgUp` / `PgDn` scrolls history, `Ctrl-G` returns to live follow, and `//<text>` sends literal text starting with `/`.
- **Selectable composer keybind modes (`[desk] keybinds`, `--keybinds`, `/keybinds`):**
  - `emacs` (default): readline-style editing (`Ctrl-A`/`E` line start/end, `Ctrl-B`/`F` char, `Alt-B`/`F` word, `Ctrl-P`/`N` multiline navigation or timeline scroll, `Ctrl-D` forward-delete when non-empty or detach when empty, `Ctrl-K`/`U`/`W`, `Alt-Backspace`, `Alt-D` kill to kill-ring, `Ctrl-Y` yank, `Alt-Y` yank-pop).
  - `vim`: modal editing starting in `INSERT` with `[VIM INSERT]` / `[VIM NORMAL]` badges (`I>` / `N>` prompt and block cursor in `NORMAL`). `Esc` enters `NORMAL` instead of detaching (detach via `/detach` or `Ctrl-C` when idle). Supports motions (`h/j/k/l`, `w/b/e`, `0/^/$`, `gg/G`), insert entry (`i/a/I/A/o/O`), operators/edits (`x/X`, `dd/dw/D`, `cc/cw/C/S`, `yy/Y`, `p/P`, `u`, operator+motion combos), count prefixes (`3l`, `2dw`, `d2w`, `2dd`, `2yy`, `2p`, `2u`), timeline scrolling in `NORMAL` (`Ctrl-U`/`Ctrl-D`, `Ctrl-B`/`Ctrl-F`, `Ctrl-Y`/`Ctrl-E`, plus `k`/`j`/`gg`/`G` when the composer is single-line/empty), UTF-8 rune safety, and bracketed paste without executing Normal commands.
  - `default`: clean standard line editing (arrows, `Home`/`End`, `Ctrl-Left`/`Ctrl-Right`, `Backspace`/`Delete`, `Tab`, `Alt+Enter` newline) without Emacs or Vim chord overrides.

## Local socket protocol and HTTP/SSE projection helpers

- Local clients connect to `<state>/pi/control/desk-daemon.sock` (`0600`) with the token from `<state>/pi/control/desk-daemon.sock.token` (`0600`). Requests are single JSON lines supporting `status`, `snapshot`, `events` (`follow: false` batch or `follow: true` NDJSON stream), `submit`, `submit_with_attachments`, `submit_reply`, `inputs`, `reconcile`, `rotate`, `wake`, `ack`, and `stop`.
- Go servers mounting a remote UI (such as a Tailnet-authenticated server) can reuse `DeskDaemonClient` and `DeskDaemonHTTPProjection` (`ServeStatus`, `ServeSnapshot`, `ServeEventsSSE`, `ServeSubmit`, `ServeInputs`, `ServeReconcile`, `ServeRotate`, `ServeAck`) with a per-tick `AuthorizeTick` revocation hook and standard SSE `Last-Event-ID` cursor resume.
