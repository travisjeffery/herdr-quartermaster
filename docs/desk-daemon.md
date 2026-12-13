# Supervised background desk daemon

The supervised background desk daemon is an **opt-in** operator-facing `pi --mode rpc` supervisor for reconnectable thin clients (such as a web UI or a future thin TUI). The existing in-process Pi desk TUI (`quartermaster desk`) remains the default and is completely unchanged unless you explicitly opt in.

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
| Process layer | `QUARTERMASTER_LAYER=desk` | `QUARTERMASTER_LAYER=exec` |

Layer 2 callers (`QUARTERMASTER_LAYER=exec`) are refused all `quartermaster desk daemon` commands by the operator fence.

## Ownership, fencing, and settled rotation

- **Exclusive flock lease:** One supervisor holds `<state>/desk/daemon/lease` across its entire lifetime, including in-place model-session rotations. The Pi child does not inherit the lease descriptor.
- **PID and start-time fencing:** `daemon.json` records supervisor and child PIDs with OS start times (`sameProcess`), refusing startup if a previous Pi child is still alive or if ownership cannot be proven after an interrupted launch.
- **Settled between-turn rotation (`rotate`):** Replaces only the Pi model session (fresh session by default to clear model context, or `--resume` to restart on the saved session) while keeping the exclusive lease, control socket, and UI event stream (`stream_id` and monotonic `seq`) continuous. Rotation refuses with `unsettled` (`409`) whenever a turn, admitted/in-flight input, active tool, compaction, extension dialog, pending wake, wake receipt in flight, or non-empty Pi `get_state` queue is active.

## Model-free wakeups and ack-filtered handoff

- Wakeups (`op: "wake"` on `desk-daemon.sock`, or opt-in `desk-inbox.sock` compatibility when `[desk] inbox_socket = true` and no live in-process desk TUI owns that socket) advance only the daemon's durable wake watermark and drain between turns via `pendingDeskWake` and `renderDeskHandoff`.
- **Zero idle model turns and zero empty deltas:** A wake never prompts Pi when idle. If `(wake_ack, through]` has no remaining pending work (for example, already acknowledged or cleared), no UI event is written and `wake_ack` does not advance. Non-empty deltas append a strictly render-only `handoff_refs` UI card before advancing `wake_ack`.
- **Next-turn handoff:** When a user submits a prompt, current unacknowledged desk references are attached as data only (capped at 16 references plus overflow count; omitting `desk ack`-acknowledged completions and never carrying command bodies, options, tap links, choices, or approvals).

## Render-only UI event stream and cursor resume

`<state>/desk/daemon/ui-events.jsonl` (`0600`) is an append-only, fsynced JSONL log identified by a persistent `stream_id` and strictly monotonic `seq` (`1, 2, ...`).

- **Strictly render-only:** Records submitted inputs and state transitions (`input_admitted`, `input_state`), turn lifecycle (`turn_start`, `turn_end`), streaming deltas and completed replies (`assistant_thinking_delta`, `assistant_text_delta`, `assistant_message`), redacted tool summaries (`tool_start`, `tool_update`, `tool_end`), wake reference cards (`handoff_refs`), acknowledgements (`desk_ack`), rotation markers (`session_rotated`), and notices (`daemon_notice`). Replaying events from a cursor or loading a snapshot never replays commands, sends `coordinator ask`, executes tools, or grants/replays approvals.
- **Cursor resume and reset:** Clients fetch a `snapshot` (returning `stream_id`, `base_seq`, `last_seq`, formatted `cursor = "<stream_id>:<last_seq>"`, recent events, inputs, uncertain inputs, and live handoff refs) and tail `events` from `(stream_id, after_seq)`. Mismatched `stream_id`, cursors ahead of `last_seq`, expired cursors below `base_seq - 1`, or slow-consumer overflows return an explicit `reset_required` signal (HTTP `410 Gone` on initial SSE connect or SSE `event: reset_required` mid-stream) so the client reloads `snapshot`.

## Client-owned unsent drafts and idempotent input admission

- **Unsent drafts stay on the client:** The daemon never stores or mutates unsent editor buffers and rejects empty submissions.
- **Durable admission before acknowledgement:** Each `submit` carries a client-generated `input_id`, text payload, and optional `client_id`. The daemon hashes the payload with SHA-256 and atomically persists `<state>/desk/daemon/inputs/<input_id>.json` (`0600`, fsynced) plus the `input_admitted` UI event before acknowledging admission.
  - Equal `(input_id, payload_sha256)` retry returns the existing durable record with `deduped: true` (`200 OK`) and never re-submits to Pi.
  - Conflicting payload for an existing `input_id` is rejected with `conflict` (`409 Conflict`).
  - Process crash or Pi exit while an input is `inflight` or `accepted` transitions it to `uncertain` (recording read-only `session_confirmed` provenance) and holds it for explicit reconciliation (`inputs` / `reconcile`) without ever automatically re-sending it to the model.

## CLI commands and opt-in config

All commands require operator authority (refused under `QUARTERMASTER_LAYER=exec`):

```text
quartermaster desk daemon start [--fresh] [--wait 30s] [--json]
quartermaster desk daemon stop [--wait 30s]
quartermaster desk daemon status [--json]
quartermaster desk daemon rotate [--resume] [--reason R] [--wait 30s] [--json]
quartermaster desk daemon snapshot [--limit N] [--json]
quartermaster desk daemon events [--stream-id ID] [--after-seq N] [--limit N] [--follow] [--json]
quartermaster desk daemon submit --id <input_id> [--client ID] [--json] <text>
quartermaster desk daemon wake [--through <stamp>] [--json]
quartermaster desk daemon ack <id>... [--json]
quartermaster desk daemon inputs [--id <input_id>] [--uncertain] [--json]
quartermaster desk daemon reconcile <input_id> [--decision D] [--note N] [--json]
```

Optional `[desk]` settings in `config.toml` (all default off):

```toml
[desk]
daemon = false
context_headroom_tokens = 0
inbox_socket = false
```

## Local socket protocol and HTTP/SSE projection helpers

- Local clients connect to `<state>/pi/control/desk-daemon.sock` (`0600`) with the token from `<state>/pi/control/desk-daemon.sock.token` (`0600`). Requests are single JSON lines supporting `status`, `snapshot`, `events` (`follow: false` batch or `follow: true` NDJSON stream), `submit`, `inputs`, `reconcile`, `rotate`, `wake`, `ack`, and `stop`.
- Go servers mounting a remote UI (such as a Tailnet-authenticated server) can reuse `DeskDaemonClient` and `DeskDaemonHTTPProjection` (`ServeStatus`, `ServeSnapshot`, `ServeEventsSSE`, `ServeSubmit`, `ServeInputs`, `ServeReconcile`, `ServeRotate`, `ServeAck`) with a per-tick `AuthorizeTick` revocation hook and standard SSE `Last-Event-ID` cursor resume.
