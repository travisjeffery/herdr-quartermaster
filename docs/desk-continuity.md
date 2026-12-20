# Desk continuity

In delegated mode the Pi desk stays in its existing terminal pane. Use Pi's **`/new` between settled turns** for a fresh model context. It changes neither Layer 2 nor its workers. The desk refuses the switch while the editor contains a draft, a paste or dialog is open, Pi is processing a turn or committed input, or a notification receipt is in flight. It does not abort, submit, restore, or type anything into the editor. If input preflight failed without starting a turn, check the input first; the existing `/quartermaster-desk-connect` can release that pause. A desk launched with the normal flag rebinds its socket on replacement. A manually connected session needs an explicit connection in the new session.

## What the next turn sees

`quartermaster desk handoff` prints a read-only index of **outstanding** work: open delegation IDs (including parked goals), pending result IDs, and decision event IDs with their original prompt hashes when available. A terminal append waiting for its notification hook is referenced, not resubmitted. The index shows up to 16 references and an overflow count. Use `quartermaster context --view desk` for the full desk view and `quartermaster desk status <id> --json` for a goal, checkpoint or historical result.

The whole handoff, which the in-process desk reads at the start of a turn, also ends with a `[quartermaster.desk-settled]` block: the decisions answered in the last 72 hours with the reason when one was recorded, and the memory proposals waiting on the operator (see [the decision ledger](desk.md#the-decision-ledger)). That's the same block a daemon prompt carries, so both desks start a turn knowing what was settled recently. A wake interval (`--since S --through T`) stays references only, because it's redrawn as a receipt and yesterday's calls aren't part of that delta — and an empty interval still prints nothing at all.

The extension samples this index on a user turn, not on idle timers. It passes the references as data, not a new user prompt or a copy of the old chat. It does not carry command bodies, options, tap links, choices or approvals. A reconnected desk redraws a nonempty index without calling the model. An empty index contributes no message. Old session files, tasks, delegation logs and audit records remain queryable; a resumed transcript still shows its original conversation as history.

| Event | What advances |
| --- | --- |
| A wake arrives on `desk-inbox.sock` | Pending watermark only. The token and addressed **current session file** must match. |
| The editor is clear and the turn has settled | Recheck `(since, through]` with `desk handoff --since S --through T`. Render references in a display-only custom message. If the interval is now empty, write no message or receipt. No idle model turn or settle continuation. |
| Render receipt is durable | The existing journal and ticker can advance delivery. A receipt is **not** a result acknowledgement or an operator decision. |
| Operator has been told the verified result | `quartermaster desk ack <id>` archives its event. The next handoff omits it, even if the old transcript contains its render receipt. Live decision gates still clear through their own resolution rules. |

Always inspect the current decision and require a human choice for that instance. An old `--expect` hash cannot be substituted for the replacement prompt. Redrawing a reference does not send an ask, execute a command or answer a gate. A result rendered just before a crash can legitimately appear as *outstanding* again until acknowledged.

## Ownership and crash boundary

**In-process (implemented):** Pi owns the editor, submitted input queue, turn and session lifecycle. Bracketed paste and unsent text remain client-local. Submitted input is different: a queued or preflight prompt blocks fresh rotation even when the editor looks empty. Persisted inputs keep their Pi session/entry IDs; there is no input replay queue in the desk extension. On process loss, an in-memory draft or not-yet-persisted submit is not recoverable from the event log. Check the old transcript and delegation status for ambiguous work; do not resend based on absence alone. The desk journal reconciles against transcript receipts, and the canonical result/decision stores survive the process. Reopening the same session shows history; `/new` starts without that history. Neither action reruns it.

**Reconnectable client (opt-in supervised background desk daemon):** See [Supervised background desk daemon](desk-daemon.md) for the opt-in daemon (`quartermaster desk daemon start|stop|status|rotate|...`), completely separate from Layer 2 `quartermaster-exec`. Unsent editor buffers stay on the client. Submitted inputs carry a stable `input_id`; the daemon durably records the ID and payload SHA-256 before acknowledging admission (equal retry returns status, conflicting payload returns `409` conflict, mid-turn crash marks the input `uncertain` and holds it for explicit reconciliation without re-sending). Settled between-turn `rotate` replaces only the Pi model session while preserving the append-only render-only UI event stream (`ui-events.jsonl`, resumable by `(stream_id, seq)` cursor or snapshot, with no command or approval channel). The in-process Pi desk TUI remains the default unless explicitly opted in.

## Isolated validation

Run the Node desk policy tests and the Go desk handoff tests. For the actual Pi TUI, build the binary in a scratch directory, then run `python3 scripts/pi-coordinator-trial.py --desk-binary /absolute/path/to/built/quartermaster`. It starts a private PTY with a loopback fixture model, performs same-pane `/new` and crash/reconnect, and checks model requests, persisted inputs and render receipts. It does not use the live desk or coordinator.
