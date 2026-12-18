# MCP stdio server (`quartermaster mcp serve`)

`quartermaster mcp serve --profile <role>` exposes Quartermaster's unified
observation surface plus strictly role-scoped agent proposal and coordination
tools over a **stdio-only** subprocess conforming to the official **MCP
`2026-07-28`** specification.

- **Zero network listeners:** communicates strictly over newline-delimited
  UTF-8 JSON-RPC 2.0 frames on `stdin`/`stdout`. Network flags (`--listen`,
  `--port`, `--addr`, `--http`) are rejected.
- **Not auto-enabled in agent launch configs:** invoking `quartermaster mcp
  serve` is opt-in; existing agent launch configurations are unchanged.
- **Zero operator verbs ever:** operator authority verbs (`decision.answer`,
  `autonomy.*`, `close --by operator`, `plan.approve`, `obligation.report`,
  `tap.links`) and `qm_run_wait` are permanently absent from every profile.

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
    unknown or case-variant argument fields, duplicate JSON keys, decoded or
    raw NUL bytes, `null` arguments, caller-supplied privilege fields such as
    `actor`, `by`, `as`, `on_behalf_of`, `scope`, `class_override`, `nonce`,
    `model`, `profile`, or arbitrary execution fields `argv`, `args`, `cmd`,
    `command`, `shell`, matched case-insensitively) return JSON-RPC `-32602`
    (`Invalid params`).
  - Domain errors (`invalid_request`, `invalid_result`, `unsupported_version`,
    `not_found`, `key_conflict`, `invalid_transition`, `already_admitted`,
    `worker_working`, `lease_held`, `message_expired`, `not_authorized`,
    `above_level`, `cursor_invalid`, `cursor_expired`, `unavailable`,
    `unsupported_authority`) return `resultType: "complete"`, `isError: true`,
    `structuredContent` holding the `qmp/1` error envelope, and an identical
    compact JSON string in `content[0].text`.
- **Structured content parity:** every `tools/call` response (success or domain
  error) returns `resultType: "complete"`, `structuredContent`, and the exact
  same minimized JSON serialization in `content: [{"type": "text", ...}]`.
- **Static tool list:** `tools/list` returns a deterministic sorted canonical
  tool list fixed for the lifetime of the subprocess and never widens at
  runtime. Deprecated narrow read-only lookup aliases (`qm_run_get`,
  `qm_run_list`, `qm_decision_get`, `qm_obligation_list`, `qm_signal_get`,
  `qm_signal_list`, `qm_lease_show`) are omitted from `tools/list` to keep the
  advertised surface compact while remaining accepted on `tools/call` whenever
  the active profile allows `qm_query`.

## Functional role profiles

Capabilities and data scope depend solely on the functional role profile (never
on model family, provider, or harness) and are cross-checked against the
launcher environment at startup and on every `tools/call`:

| `--profile` | Required launcher environment | Scope | Tools exposed (`tools/list`) |
| --- | --- | --- | --- |
| `investigator`, `reviewer`, or custom `[roles.<name>]` with `brief = "investigator" \| "reviewer"` | `QUARTERMASTER_BEAD=<id>` and `QUARTERMASTER_ROLE=<profile>` (no layer env) | Assigned bead only (read-only) | `qm_query`, `qm_events_poll`, `qm_ask`, `qm_milestone`, `qm_report_friction` |
| `implementer` | `QUARTERMASTER_BEAD=<id>` and `QUARTERMASTER_ROLE` unset or `"implementer"` (no layer env) | Assigned bead only | Read-only worker set above + own-bead `qm_signal_emit`, `qm_lease_acquire`, `qm_lease_renew`, `qm_lease_release` |
| `rollout`, `autoresearch`, or custom mutating `[roles.<name>]` | `QUARTERMASTER_BEAD=<id>` and `QUARTERMASTER_ROLE=<profile>` (no layer env) | Assigned bead only | Same mutating worker tool set above (own bead only) |
| `coordinator` | `QUARTERMASTER_LAYER=exec` (or `QUARTERMASTER_COORDINATOR_LAYER=exec`), no `QUARTERMASTER_BEAD` | Fleet coordination | Fleet-scoped `qm_query`, `qm_events_poll` + `qm_ask`, `qm_report_friction`, `qm_run_cancel` (non-operator queued runs), `qm_run_reply`, `qm_tell`, `qm_signal_emit`, `qm_lease_acquire`, `qm_lease_renew`, `qm_lease_release` (no `qm_run_submit`, no `qm_milestone`) |
| `desk` | `QUARTERMASTER_LAYER=desk`, no `QUARTERMASTER_BEAD` | Fleet read + own run submit/cancel | Fleet-scoped `qm_query`, `qm_events_poll` + `qm_report_friction`, `qm_run_submit` (bounded `goal` + single-target `STATUS`) + `qm_run_cancel` (own queued runs only) |
| `verifier`, `inbox-runner` | **Forbidden** | None | **Fails startup closed** (even if listed in `[roles.<name>]` or when `QUARTERMASTER_INBOX_RUNNER` / `QUARTERMASTER_VERIFIER` is set) |

Built-in `investigator` and `reviewer` remain strictly read-only even if a
`[roles.<name>]` table overrides `brief`. Any direct `tools/call` for a tool
outside the active profile's static allowlist (and its static deprecated
read-only lookup aliases when `qm_query` is allowed) fails with JSON-RPC
`-32602` (`Unknown tool`). Write/authority tools never have aliases.

## Tool contract

### Consolidated read-only observation surface

Read-only observation is split cleanly into two tools advertised on every
permitted profile: **`qm_query`** for snapshot/entity state lookups and
**`qm_events_poll`** for cursor-paginated incremental event streams.

- **`qm_query`**: consolidated read-only state lookup within caller scope.
  Requires `kind` (`"run"`, `"decision"`, `"obligation"`, `"signal"`, or
  `"lease"`), enforces closed per-kind parameter sets (cross-kind fields fail
  closed with `invalid_request`), applies agent redaction (`host_paths`,
  `operator_free_text`, `tap_tokens`), and returns the exact `qmp/1` envelope
  for the requested view:
  - **`kind: "run"` (single run when `run_id` is set; run list otherwise):**
    - Single run (`run_id`): accepts **canonical `run_id` only**
      (`run-g-<12hex>`, `run-v-<64hex>`, or reserved `run-a-<32hex>`). Bare
      legacy IDs (`dlg-*`, 64-hex) and short prefixes fail with
      `invalid_request` before consulting any store; list filters (`bead`,
      `state`, `run_kind`, `active`, `limit`) are rejected when `run_id` is
      present. Cross-bead lookups by a worker return uniform `not_found`
      indistinguishable from non-existent runs and journal `SCOPE_DENIED`
      internally.
    - Run list (`bead`, `state`, `run_kind`, `active`, `limit`): lists runs
      across goal and verb stores under agent redaction. Workers are scoped to
      their own bead (foreign `bead` filters fail with `not_authorized`).
  - **`kind: "decision"` (`bead` required on fleet profiles; defaults to own
    bead on workers):** read-only view of an open `needs_me` question card (or
    `legacy_note_unverified` note fallback). Fails closed with `unavailable` if
    bead liveness cannot be verified, marks orphaned or answered/closed cards as
    `stale` (omitting `wait_kind` and `review_url`), returns only a validated
    non-secret `/inbox` `review_url` when open and `[tap]` is enabled (never a
    `/tap/<token>` URL), and never mints confirmation nonces. Cross-bead worker
    lookups return uniform `not_found`.
  - **`kind: "obligation"` (optional `bead`):** read-only projection of pending
    `RUN:` human command obligations returning SHA-256 `command_digest` hashes
    only (never raw command strings). Worker cross-bead filters fail with
    `not_authorized`.
  - **`kind: "signal"` (single signal when `signal`, `name`, or `history` is
    set; signal list otherwise):**
    - Single signal (`signal` as `<bead>/<name>`, or `name` with optional/fleet-required
      `bead`, plus optional `history: true`; `signal` cannot combine with
      `bead` or `name`): returns the latest value (and optional history) with
      agent redaction and uniform `not_found` for cross-bead worker lookups.
    - Signal list (optional `bead`): lists latest signals within caller scope
      (foreign `bead` filters on workers fail with `not_authorized`).
  - **`kind: "lease"` (optional `resource`):** inspects a single step-scoped
    resource lease when `resource` is supplied (empty `resource` fails with
    `invalid_request` rather than falling back to a list), or lists active
    leases when omitted, with agent redaction and uniform `not_found` for
    cross-bead worker single-resource lookups.
- **`qm_events_poll`** (intentionally separate from `qm_query`): polls the
  sequenced event log using confidential, scope-bound `cur1.*` AEAD cursors
  (TTL `<= 10m`). Kept separate because incremental cursor pagination (`cursor`,
  `kinds`, `audiences`, `has_more`, `next_cursor`, `cursor_invalid`,
  `cursor_expired`) has distinct stream semantics from point/snapshot lookups.
  Never exposes raw global sequence numbers or foreign-scope counts. Worker
  profiles exclude `device`-audience and `notify.*` fleet notification events
  from paged streams (and reject explicit `device` or `notify.*` filters with
  `not_authorized`). They also never carry events for the `operator` audience
  (the `task.*` change events the PostgreSQL store writes, and decisions): a
  worker's stream is what it was before those existed, and a filter that
  names them returns nothing. Wrong-scope cursors fail with `not_authorized`;
  expired or evicted cursors fail with `cursor_expired`
  (`resnapshot_required: true`).

#### Backward-compatible read-only lookup aliases

To preserve compatibility with existing `qmp/1` MCP clients without bloating
`tools/list`, the seven consolidated read-only lookup names remain accepted on
`tools/call` whenever the active profile allows `qm_query`. Each alias enforces
its original closed exact-case parameter schema, applies identical scope and
revocation checks, and returns byte-for-byte identical `qmp/1` payloads:

| Legacy alias (unadvertised) | Canonical `qm_query` call |
| --- | --- |
| `qm_run_get` (`run_id`) | `qm_query` with `kind: "run", run_id` |
| `qm_run_list` (`bead`, `state`, `kind`, `active`, `limit`) | `qm_query` with `kind: "run", bead, state, run_kind, active, limit` |
| `qm_decision_get` (`bead`) | `qm_query` with `kind: "decision", bead` |
| `qm_obligation_list` (`bead`) | `qm_query` with `kind: "obligation", bead` |
| `qm_signal_get` (`signal` / `bead`+`name`, `history`) | `qm_query` with `kind: "signal", signal` or `bead`+`name`, `history` |
| `qm_signal_list` (`bead`) | `qm_query` with `kind: "signal", bead` |
| `qm_lease_show` (`resource`) | `qm_query` with `kind: "lease", resource` |

### Narrow authority and provenance tools (intentionally separate)

All eleven write, proposal, coordination, and provenance-recording tools remain
narrow, separate, and individually role-gated rather than merged into a generic
mutating tool:

- **Distinct static role allowlists:** each write capability belongs to a
  specific subset of functional profiles (`qm_run_submit` is `desk`-only;
  `qm_run_reply` and `qm_tell` are `coordinator`-only; `qm_milestone` is
  worker-only; `qm_signal_emit` and `qm_lease_*` are excluded from read-only
  worker roles and `desk`; `qm_ask` is excluded from `desk`). Keeping them
  separate ensures `tools/list` and static profile allowlists enforce least
  privilege directly at the tool boundary.
- **Distinct provenance, idempotency, and fencing contracts:** separate schemas
  prevent parameter multiplexing across different mutation classes (for
  example, keeping `qm_lease_acquire` resource-scoped while `qm_lease_renew`
  and `qm_lease_release` operate on `lease_id` with cross-bead uniform
  `not_found` checks, and keeping `qm_run_submit`, `qm_run_cancel`, and
  `qm_run_reply` bound to separate ownership rules and idempotency key
  families).
- **Direct auditability:** every state-changing call maps one-to-one to a
  single auditable tool name without hidden sub-action dispatch.

- **`qm_ask`**: writes the exact same `question.json`, mirrored
  `QUESTION:/OPTIONS:/CLASS:` bead note, `needs_me` status, and journal record
  as `quartermaster card ask`. Returns `state: "open"`,
  `wait_kind: "approval_required"`, `authorization: {"status": "requested",
  "receipt_id": null}`, and only a non-secret `/inbox` `review_url` (never
  `/tap/`). Rejects `/tap/` and non-`http`/`https` evidence URLs.
- **`qm_milestone`**: appends a structured milestone record and mirrored
  `MILESTONE [...]` note identical to `quartermaster card milestone` (worker
  profiles, own bead only), scrubbing summary and evidence link labels.
- **`qm_report_friction`** (worker, `coordinator`, and `desk` profiles):
  appends a non-blocking, secret-scrubbed friction record (`category` in
  `env`/`tooling`/`harness`/`docs`/`ci`/`other`, required `summary`, optional
  `detail`, `tool`, and `bead`) with `0600` permissions and bounded lengths to
  `<state dir>/friction.jsonl` for downstream `quartermaster distill scan`
  aggregation. Worker profiles default `bead` to their assigned bead and reject
  cross-bead reports with `not_authorized` (journaling `SCOPE_DENIED`); `role`
  is always derived from the profile, never caller-supplied. Pure-secret
  summaries fail with `invalid_request` without writing to disk.
- **`qm_run_submit`** (`desk` profile only): submits a bounded `goal` run
  (`run-g-<12hex>`) or single-target `STATUS` verb run (`run-v-<64hex>`, single
  bead ID or strictly anchored GitHub PR URL; fleet `STATUS` is refused) under
  a mandatory scoped idempotency key (`sha256(lineage\0principal\0family\0key)`).
  Returns an immutable `WorkAdmissionEnvelope` (`accepted_at` unchanged and
  `deduped: true` on exact replay; `key_conflict` without foreign/existing run
  IDs on payload mismatch; `not_authorized` if revoked on replay). Refuses
  `CLOSE`, `MERGE`, `DISPATCH`, `HOLD`, `RESUME`, and `STOP` with
  `unsupported_authority`, refuses `ANSWER` with `invalid_request`
  (`redirect_operation: "decision.answer"`), and refuses `EXEC`/arbitrary argv
  fields without writing store or key files.
- **`qm_run_cancel`** (`desk` and `coordinator` profiles only): cancels a
  strictly queued (pre-admission) goal or verb run by **canonical `run_id`
  only** (`run_id` or `target_id` alias, mutually exclusive; bare legacy IDs
  and short hex prefixes fail with `invalid_request`; reserved `run-a-*` and
  non-`run` `target_kind` values fail with `unsupported_authority`) under a
  mandatory scoped idempotency key. `desk` may cancel only runs created by
  `desk`; `coordinator` cannot cancel operator-created runs. Running runs fail
  with `already_admitted`, parked runs fail with `unsupported_authority`,
  terminal runs fail with `invalid_transition`, and absent runs fail with
  `not_found` without creating key files.
- **`qm_run_reply`** (`coordinator` profile only): records a `parked`, `done`,
  `blocked`, or `needs_tj` reply on a goal run by **canonical `run-g-*` ID
  only** (`run-v-*` fails with `invalid_request`, `run-a-*` fails with
  `unsupported_authority`, corrupt delegations fail closed with `unavailable`).
  Enforces `RunResult` floors (`invalid_result` on failure, including rejecting
  caller-supplied `verified`), Safe URL Handling on `result.changes[].url`,
  desk inbox event delivery, and agent-redacted `WorkRunEnvelope` projection.
- **`qm_tell`** (`coordinator` profile only): sends a typed, deadline-aware
  relay message (`next_turn` or dial-gated `interrupt`) to a worker bead with
  optional principal-scoped `idempotency_key`. Stamped strictly as the
  background coordinator agent (never operator); past `not_after` fails with
  `message_expired`, busy pane workers without `not_after` fail with
  `worker_working`, and responses scrub `/tap/` and credentialed URLs without
  exposing internal key hashes or foreign IDs.
- **`qm_signal_emit`** (mutating workers own bead only; `coordinator` with
  explicit `bead`): records an `asserted` coordination signal with optional
  safe evidence URLs / `commit:<sha>` and optional principal-scoped
  `idempotency_key`. Cross-bead worker emits fail with `not_authorized` and
  journal `SCOPE_DENIED`.
- **`qm_lease_acquire` / `qm_lease_renew` / `qm_lease_release`** (mutating
  workers own bead only; `coordinator` with explicit `bead`): manages advisory
  step-scoped resource leases with monotonically rising fencing tokens and
  optional principal-scoped `idempotency_key` on acquire. Contended
  `lease_held` errors strip foreign bead free-text `purpose` for worker
  profiles; worker cross-bead `renew`/`release` by `lease_id` (active or ended)
  returns uniform `not_found` and journals `SCOPE_DENIED`.

## Permanently absent verbs and security boundaries

- **Operator verbs are permanently absent from every profile:**
  `decision.answer`, `autonomy.*`, `close --by operator`, `plan.approve`,
  `obligation.report`, `tap.links`, and arbitrary shell/argv execution are
  never advertised in `tools/list` and return JSON-RPC `-32602` on direct
  `tools/call`.
- **No blocking wait RPC or key lookup oracle:** `qm_run_wait`,
  `qm_run_lookup_by_key`, `qm_run_amend`, and `qm_decision_withdraw` are absent
  from every profile and fail with `-32602` if called directly. Callers poll
  via `qm_query` (`kind: "run"`) or `qm_events_poll`.
- **Read-only worker roles stay strictly read-only:** `investigator`,
  `reviewer`, and read-only custom roles never receive `qm_signal_emit`,
  `qm_lease_*`, `qm_run_submit`, `qm_run_cancel`, `qm_run_reply`, or `qm_tell`.
- **Same-UID caveat:** launcher environment variables (`QUARTERMASTER_BEAD`,
  `QUARTERMASTER_ROLE`, `QUARTERMASTER_LAYER`) provide bounded attribution and
  guardrails on a single Unix user account, not cryptographic isolation between
  same-UID processes.

See [docs/roles.md](roles.md) for worker role configuration and
[docs/approval-taps.md](approval-taps.md) for the Tailnet Web Inbox (`/inbox`).
