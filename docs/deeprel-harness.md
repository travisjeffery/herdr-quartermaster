# Deeprel Stage 2 Fault-Injection Harness

Quartermaster includes a standalone Stage 2 fault-injection adapter under
[`tools/deeprel-target/`](../tools/deeprel-target/) and shrunk replayable fault
cassettes under [`testdata/deeprel/`](../testdata/deeprel/) for exercising real
`quartermaster` worker supervision (`pi-rpc`) and `quartermaster desk daemon
serve-desk` plus the `/inbox/desk/*` HTTP/SSE routes under deterministic fault
injection.

## Isolation Guarantees

Every run executes entirely inside the sandbox directory (`DEEPREL_STATE_DIR`):

- Subprocess environments scrub all ambient `QUARTERMASTER_*`, `BEADS_*`,
  `BD_*`, `HERDR_*`, `PI_*`, and provider credential variables, pinning
  `QUARTERMASTER_STATE_DIR`, `QUARTERMASTER_CONFIG_DIR`, `HOME`, `TMPDIR`, and
  `XDG_*` inside `DEEPREL_STATE_DIR`.
- A deterministic local stub `pi` (`--mode rpc`) and stub tasks command are placed ahead
  of system directories on `PATH`, so no network calls, LLM calls, live host
  state, or running host daemons are ever touched.
- Every spawned background supervisor, stub `pi` process, and loopback
  `/inbox/desk/*` HTTP bridge is tracked in `harness-state.json`, reaped on
  `--op observe`, and guarded by a detached watchdog tied to `DEEPREL_STATE_DIR`
  lifetime so failed or interrupted runs leave zero orphan processes.

## Covered Subsystems and Fault Classes

All six fault classes are exercised across both subsystems with minimal
1-minimal shrunk Cassette v1 files (`*.json`) and strict fault-cassette Schema 1
exports (`*.schema1.json`):

| Cassette | Subsystem | Fault Class | Invariant / Failure Mode |
| --- | --- | --- | --- |
| `rpc-sigkill-lease-recovery` | `pi-rpc` | `SIGKILL` + lease handoff | Inherited lease fences concurrent `rpc serve`; restart preserves session identity |
| `rpc-epipe-stdout-close` | `pi-rpc` | `EPIPE` / stdout EOF | Unexpected child pipe closure transitions to `failed` without replaying intent receipts |
| `rpc-partial-write-events` | `pi-rpc` | Partial write | Torn trailing line in `rpc/<task>/events.jsonl` is trimmed before `O_APPEND` on restart so `rpc output` stays valid JSONL |
| `rpc-duplicate-request-id` | `pi-rpc` | Duplicate `request_id` | Replayed `rpc tell` reconciles durable receipt across restart with at-most-once execution |
| `rpc-stale-socket-recovery` | `pi-rpc` | Stale Unix socket | Orphaned `control.sock` degrades `rpc status` to `disconnected` and is cleaned on restart |
| `desk-sigkill-stale-socket-recovery` | `desk` + `/inbox/desk/*` | `SIGKILL` + stale socket | Mid-turn crash leaves stale `desk-daemon.sock` (`status` reports stale, `POST /inbox/desk/messages` returns 503), restart surfaces `uncertain` input and reconciles without resending |
| `desk-duplicate-input-id` | `desk` + `/inbox/desk/*` | Duplicate `input_id` | Retried `POST /inbox/desk/messages` across restart returns `200 deduped` with at-most-once execution |
| `desk-partial-write-ui-events` | `desk` + `/inbox/desk/*` | Partial write + SSE reset | Truncated non-empty `ui-events.jsonl` rotates `stream_id` on restart so reconnecting SSE clients receive `410 Gone` (`stream_id_mismatch`) instead of silently missing post-restart events |
| `desk-partial-write-transcript` | `desk` | Partial write | Torn trailing line in `desk/daemon/events.jsonl` is trimmed before `O_APPEND` on restart |
| `desk-epipe-child-stdout` | `desk` + `/inbox/desk/*` | `EPIPE` / stdout EOF | Broken child stdout pipe marks active input `uncertain`, exits `failed`, and requires explicit reconcile |
| `desk-sse-cursor-live-gap` | `desk` + `/inbox/desk/*` | SSE cursor gap / reconnect | Live truncation or gap in `ui-events.jsonl` returns `410 Gone` (`stream_gap`) on `/inbox/desk/events` instead of `200 OK` with silent event drops |

## Running Standalone Go Regression Tests

No external `deeprel` binary is required for CI or local Go verification:

```sh
env -u QUARTERMASTER_STATE_DIR -u QUARTERMASTER_CONFIG_DIR \
  -u QUARTERMASTER_TASKS_DIR -u BEADS_DIR \
  go test -race -count=1 -run '^TestDeeprel' .
```

## Running with the `deeprel` CLI

Prebuilding the test binaries once into a temporary `PATH` directory keeps
`deeprel verify`, `deeprel shrink`, and `deeprel replay` fast (if omitted,
`tools/deeprel-target` builds them offline into `DEEPREL_CONTROL_DIR/bin/`):

```sh
TMPBIN=$(mktemp -d)
go build -buildvcs=false -o "$TMPBIN/quartermaster-deeprel-sut" .
go test -c -buildvcs=false -o "$TMPBIN/quartermaster-deeprel-bridge" .
export PATH="$TMPBIN:$PATH"

# Verify fixed behavior (expect status="refuted", exit 0)
deeprel verify \
  --cassette testdata/deeprel/rpc-partial-write-events.json \
  --target tools/deeprel-target \
  --mode fixed \
  --json

# Verify negative control (expect status="confirmed", exit 1)
deeprel verify \
  --cassette testdata/deeprel/rpc-partial-write-events.json \
  --target tools/deeprel-target \
  --mode buggy \
  --json

# Replay minimal Schema 1 export or emit a Go regression test
deeprel replay \
  --cassette testdata/deeprel/rpc-partial-write-events.schema1.json \
  --target tools/deeprel-target \
  --mode fixed \
  --json
```
