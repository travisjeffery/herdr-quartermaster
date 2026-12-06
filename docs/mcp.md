# MCP stdio server (`quartermaster mcp serve`)

`quartermaster mcp serve --profile <role>` exposes Quartermaster's read-only
unified observation surface plus structured `qm_ask` and `qm_milestone` tools
over a strictly **stdio-only** subprocess conforming to the official **MCP
`2026-07-28`** specification.

- **Zero network listeners:** communicates strictly over newline-delimited
  UTF-8 JSON-RPC 2.0 frames on `stdin`/`stdout`. Network flags (`--listen`,
  `--port`, `--addr`, `--http`) are rejected.
- **Not auto-enabled in agent launch configs:** invoking `quartermaster mcp
  serve` is opt-in; existing agent launch configurations are unchanged.

## Wire protocol (`2026-07-28`)

The server implements the stateless MCP `2026-07-28` core:

- **No `initialize` handshake or session state:** every request carries
  per-request metadata in `params._meta`:
  - `io.modelcontextprotocol/protocolVersion` (required; must be `"2026-07-28"`)
  - `io.modelcontextprotocol/clientCapabilities` (required JSON object)
  - `io.modelcontextprotocol/clientInfo` (optional JSON object)
- **Discovery (`server/discover`):** returns `DiscoverResult` with
  `resultType: "complete"`, `supportedVersions: ["2026-07-28"]`,
  `capabilities: {"tools": {}}`,
  `_meta["io.modelcontextprotocol/serverInfo"]`, `ttlMs: 300000`, and
  `cacheScope: "private"`.
- **Version negotiation (`-32022`):** any unsupported `protocolVersion` returns
  JSON-RPC `-32022` (`UnsupportedProtocolVersionError`) with
  `data: {"supported": ["2026-07-28"], "requested": "<requested>"}`. Legacy
  `initialize` calls fail with `-32601` naming `"2026-07-28"`.
- **Error separation:**
  - Protocol errors (unknown or profile-disallowed tool, malformed `params`,
    unknown argument fields, duplicate JSON keys, `null` arguments, or
    caller-supplied privilege fields such as `actor`, `by`, `as`,
    `on_behalf_of`, `scope`, `class_override`, `nonce`, `model`, `profile`)
    return JSON-RPC `-32602` (`Invalid params`).
  - Domain errors (`invalid_request`, `unsupported_version`, `not_found`,
    `not_authorized`, `cursor_invalid`, `cursor_expired`, `unavailable`) return
    `resultType: "complete"`, `isError: true`, `structuredContent` holding the
    `qmp/1` error envelope, and an identical compact JSON string in
    `content[0].text`.
- **Structured content parity:** every `tools/call` response (success or domain
  error) returns `resultType: "complete"`, `structuredContent`, and the exact
  same minimized JSON serialization in `content: [{"type": "text", ...}]`.
- **Static tool list:** `tools/list` returns a deterministic sorted tool list
  fixed for the lifetime of the subprocess and never widens at runtime.

## Functional role profiles

Capabilities and data scope depend solely on the functional role profile (never
on model family, provider, or harness) and are cross-checked against the
launcher environment at startup and on every `tools/call`:

| `--profile` | Required launcher environment | Scope | Tools exposed |
| --- | --- | --- | --- |
| `investigator`, `reviewer`, `rollout`, `autoresearch`, or custom `[roles.<name>]` | `QUARTERMASTER_BEAD=<id>` and `QUARTERMASTER_ROLE=<profile>` (no layer env) | Assigned bead only | `qm_run_get`, `qm_run_list`, `qm_events_poll`, `qm_decision_get`, `qm_obligation_list`, `qm_signal_get`, `qm_signal_list`, `qm_lease_show`, `qm_ask`, `qm_milestone` |
| `implementer` | `QUARTERMASTER_BEAD=<id>` and `QUARTERMASTER_ROLE` unset or `"implementer"` (no layer env) | Assigned bead only | Same worker tool set above |
| `coordinator` | `QUARTERMASTER_LAYER=exec` (or `QUARTERMASTER_COORDINATOR_LAYER=exec`), no `QUARTERMASTER_BEAD` | Fleet | Read set above + `qm_ask` (no `qm_milestone`) |
| `desk` | `QUARTERMASTER_LAYER=desk`, no `QUARTERMASTER_BEAD` | Fleet | Read set above only (no `qm_ask`, no `qm_milestone`) |
| `verifier`, `inbox-runner` | **Forbidden** | None | **Fails startup closed** (even if listed in `[roles.<name>]` or when `QUARTERMASTER_INBOX_RUNNER` / `QUARTERMASTER_VERIFIER` is set) |

## Tool contract

- **`qm_run_get`**: accepts **canonical `run_id` only** (`run-g-<12hex>`,
  `run-v-<64hex>`, or reserved `run-a-<32hex>`). Bare legacy IDs (`dlg-*`,
  64-hex) and short prefixes fail with `invalid_request` before consulting any
  store. Uses agent redaction (`host_paths`, `operator_free_text`,
  `tap_tokens`). Cross-bead lookups by a worker return uniform `not_found`
  indistinguishable from non-existent runs and journal `SCOPE_DENIED`
  internally.
- **`qm_run_list`**: lists runs across goal and verb stores under agent
  redaction. Workers are scoped to their own bead (foreign `bead` filters fail
  with `not_authorized`).
- **`qm_events_poll`**: polls the sequenced event log using confidential,
  scope-bound `cur1.*` AEAD cursors (TTL `<= 10m`). Never exposes raw global
  sequence numbers or foreign-scope counts. Worker profiles exclude `device`-
  audience and `notify.*` fleet notification events from paged streams (and
  reject explicit `device` or `notify.*` filters with `not_authorized`).
  Wrong-scope cursors fail with `not_authorized`; expired or evicted cursors
  fail with `cursor_expired` (`resnapshot_required: true`).
- **`qm_decision_get`**: read-only view of an open `needs_me` question card (or
  `legacy_note_unverified` note fallback). Fails closed with `unavailable` if
  bead liveness cannot be verified, marks orphaned or answered/closed cards as
  `stale` (omitting `wait_kind` and `review_url`), returns only a validated
  non-secret `/inbox` `review_url` when open and `[tap]` is enabled (never a
  `/tap/<token>` URL), and never mints confirmation nonces. Cross-bead worker
  lookups return uniform `not_found`.
- **`qm_obligation_list`**: read-only projection of pending `RUN:` human
  command obligations returning SHA-256 `command_digest` hashes only (never raw
  command strings).
- **`qm_signal_get` / `qm_signal_list` / `qm_lease_show`**: read-only
  inspection of coordination signals and resource leases with agent redaction
  and uniform `not_found` for cross-bead worker lookups.
- **`qm_ask`**: writes the exact same `question.json`, mirrored
  `QUESTION:/OPTIONS:/CLASS:` bead note, `needs_me` status, and journal record
  as `quartermaster card ask`. Returns `state: "open"`,
  `wait_kind: "approval_required"`, `authorization: {"status": "requested",
  "receipt_id": null}`, and only a non-secret `/inbox` `review_url` (never
  `/tap/`). Rejects `/tap/` and non-`http`/`https` evidence URLs.
- **`qm_milestone`**: appends a structured milestone record and mirrored
  `MILESTONE [...]` note identical to `quartermaster card milestone` (worker
  profiles, own bead only).

## Permanently absent verbs and security boundaries

- **Operator verbs are permanently absent from every profile:**
  `decision.answer`, `autonomy.*`, `close --by operator`, `plan.approve`,
  `obligation.report`, `tap.links`, and arbitrary shell/argv execution are
  never advertised in `tools/list` and return JSON-RPC `-32602` on direct
  `tools/call`.
- **No blocking wait RPC:** `qm_run_wait` is omitted from MCP; callers poll via
  `qm_run_get` or `qm_events_poll`.
- **Other write/coordination tools are absent in this stage:** run submission,
  cancellation, replies, `tell`, `signal_emit`, and `lease_*` mutations are not
  exposed and fail with `-32602` if called directly.
- **Same-UID caveat:** launcher environment variables (`QUARTERMASTER_BEAD`,
  `QUARTERMASTER_ROLE`, `QUARTERMASTER_LAYER`) provide bounded attribution and
  guardrails on a single Unix user account, not cryptographic isolation between
  same-UID processes.

See [docs/roles.md](roles.md) for worker role configuration and
[docs/approval-taps.md](approval-taps.md) for the Tailnet Web Inbox (`/inbox`).
