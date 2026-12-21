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
  `breaker reset`, `close --by operator`, `plan.approve`, `obligation.report`,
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
| `investigator`, `reviewer`, or custom `[roles.<name>]` with `brief = "investigator" \| "reviewer"` | `QUARTERMASTER_TASK=<id>` and `QUARTERMASTER_ROLE=<profile>` (no layer env) | Assigned task only (read-only) | `qm_query`, `qm_events_poll`, `qm_ask`, `qm_milestone`, `qm_report_friction`, `qm_tell`, `qm_question_ask`, `qm_question_answer`, `qm_interface_propose`, `qm_interface_respond`, `qm_claim_file`, `qm_claim_respond`, `qm_handoff`, `qm_handoff_pickup` (related tasks only) |
| `implementer` | `QUARTERMASTER_TASK=<id>` and `QUARTERMASTER_ROLE` unset or `"implementer"` (no layer env) | Assigned task only | Read-only worker set above + own-task `qm_signal_emit`, `qm_lease_acquire`, `qm_lease_renew`, `qm_lease_release` |
| `rollout`, `autoresearch`, or custom mutating `[roles.<name>]` | `QUARTERMASTER_TASK=<id>` and `QUARTERMASTER_ROLE=<profile>` (no layer env) | Assigned task only | Same mutating worker tool set above (own task only) |
| `coordinator` | `QUARTERMASTER_LAYER=exec` (or `QUARTERMASTER_COORDINATOR_LAYER=exec`), no `QUARTERMASTER_TASK` | Fleet coordination | Fleet-scoped `qm_query`, `qm_events_poll` + `qm_ask`, `qm_report_friction`, `qm_run_cancel` (non-operator queued runs), `qm_run_reply`, `qm_tell`, `qm_question_answer`, `qm_signal_emit`, `qm_lease_acquire`, `qm_lease_renew`, `qm_lease_release` (no `qm_run_submit`, no `qm_milestone`) |
| `desk` | `QUARTERMASTER_LAYER=desk`, no `QUARTERMASTER_TASK` | Fleet read + own run submit/cancel | Fleet-scoped `qm_query`, `qm_events_poll` + `qm_report_friction`, `qm_run_submit` (bounded `goal` + single-target `STATUS`) + `qm_run_cancel` (own queued runs only) |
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
      `invalid_request` before consulting any store; list filters (`task`,
      `state`, `run_kind`, `active`, `limit`) are rejected when `run_id` is
      present. Cross-task lookups by a worker return uniform `not_found`
      indistinguishable from non-existent runs and journal `SCOPE_DENIED`
      internally.
    - Run list (`task`, `state`, `run_kind`, `active`, `limit`): lists runs
      across goal and verb stores under agent redaction. Workers are scoped to
      their own task (foreign `task` filters fail with `not_authorized`).
  - **`kind: "decision"` (`task` required on fleet profiles; defaults to own
    task on workers):** read-only view of an open `needs_me` question card (or
    `legacy_note_unverified` note fallback). Fails closed with `unavailable` if
    task liveness cannot be verified, marks orphaned or answered/closed cards as
    `stale` (omitting `wait_kind` and `review_url`), returns only a validated
    non-secret `/inbox` `review_url` when open and `[tap]` is enabled (never a
    `/tap/<token>` URL), and never mints confirmation nonces. Cross-task worker
    lookups return uniform `not_found`.
  - **`kind: "obligation"` (optional `task`):** read-only projection of pending
    `RUN:` human command obligations returning SHA-256 `command_digest` hashes
    only (never raw command strings). Worker cross-task filters fail with
    `not_authorized`.
  - **`kind: "signal"` (single signal when `signal`, `name`, or `history` is
    set; signal list otherwise):**
    - Single signal (`signal` as `<task>/<name>`, or `name` with optional/fleet-required
      `task`, plus optional `history: true`; `signal` cannot combine with
      `task` or `name`): returns the latest value (and optional history) with
      agent redaction and uniform `not_found` for cross-task worker lookups.
    - Signal list (optional `task`): lists latest signals within caller scope
      (foreign `task` filters on workers fail with `not_authorized`).
  - **`kind: "lease"` (optional `resource`):** inspects a single step-scoped
    resource lease when `resource` is supplied (empty `resource` fails with
    `invalid_request` rather than falling back to a list), or lists active
    leases when omitted, with agent redaction and uniform `not_found` for
    cross-task worker single-resource lookups.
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
| `qm_run_list` (`task`, `state`, `kind`, `active`, `limit`) | `qm_query` with `kind: "run", task, state, run_kind, active, limit` |
| `qm_decision_get` (`task`) | `qm_query` with `kind: "decision", task` |
| `qm_obligation_list` (`task`) | `qm_query` with `kind: "obligation", task` |
| `qm_signal_get` (`signal` / `task`+`name`, `history`) | `qm_query` with `kind: "signal", signal` or `task`+`name`, `history` |
| `qm_signal_list` (`task`) | `qm_query` with `kind: "signal", task` |
| `qm_lease_show` (`resource`) | `qm_query` with `kind: "lease", resource` |

### Narrow authority and provenance tools (intentionally separate)

All eleven write, proposal, coordination, and provenance-recording tools remain
narrow, separate, and individually role-gated rather than merged into a generic
mutating tool:

- **Distinct static role allowlists:** each write capability belongs to a
  specific subset of functional profiles (`qm_run_submit` is `desk`-only;
  `qm_run_reply` is `coordinator`-only, and `qm_tell` reaches the fleet
  for the coordinator but only related tasks for a worker; `qm_milestone` is
  worker-only; `qm_signal_emit` and `qm_lease_*` are excluded from read-only
  worker roles and `desk`; `qm_ask` is excluded from `desk`). Keeping them
  separate ensures `tools/list` and static profile allowlists enforce least
  privilege directly at the tool boundary.
- **Distinct provenance, idempotency, and fencing contracts:** separate schemas
  prevent parameter multiplexing across different mutation classes (for
  example, keeping `qm_lease_acquire` resource-scoped while `qm_lease_renew`
  and `qm_lease_release` operate on `lease_id` with cross-task uniform
  `not_found` checks, and keeping `qm_run_submit`, `qm_run_cancel`, and
  `qm_run_reply` bound to separate ownership rules and idempotency key
  families).
- **Direct auditability:** every state-changing call maps one-to-one to a
  single auditable tool name without hidden sub-action dispatch.

- **`qm_ask`**: writes the exact same `question.json`, mirrored
  `QUESTION:/OPTIONS:/STOP:` task note, `needs_me` status, and journal record
  as `quartermaster card ask`. Returns `state: "open"`,
  `wait_kind: "approval_required"`, `authorization: {"status": "requested",
  "receipt_id": null}`, and only a non-secret `/inbox` `review_url` (never
  `/tap/`). Rejects `/tap/` and non-`http`/`https` evidence URLs.
- **`qm_milestone`**: appends a structured milestone record and mirrored
  `MILESTONE [...]` note identical to `quartermaster card milestone` (worker
  profiles, own task only), scrubbing summary and evidence link labels.
- **`qm_report_friction`** (worker, `coordinator`, and `desk` profiles):
  appends a non-blocking, secret-scrubbed friction record (`category` in
  `env`/`tooling`/`harness`/`docs`/`ci`/`other`, required `summary`, optional
  `detail`, `tool`, and `task`) with `0600` permissions and bounded lengths to
  `<state dir>/friction.jsonl` for the distill skill to review. Worker profiles default `task` to their assigned task and reject
  cross-task reports with `not_authorized` (journaling `SCOPE_DENIED`); `role`
  is always derived from the profile, never caller-supplied. Pure-secret
  summaries fail with `invalid_request` without writing to disk.
- **`qm_run_submit`** (`desk` profile only): submits a bounded `goal` run
  (`run-g-<12hex>`) or single-target `STATUS` verb run (`run-v-<64hex>`, single
  task ID or strictly anchored GitHub PR URL; fleet `STATUS` is refused) under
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
- **`qm_tell`** (`coordinator` and worker profiles): sends a typed,
  deadline-aware relay message (`next_turn` or `interrupt`) to a worker task
  with optional principal-scoped `idempotency_key`. The coordinator may tell
  anyone and is stamped strictly as the background coordinator agent (never
  operator). A worker may tell only its parent, a sibling, or a task it
  depends on or that depends on it — the relation comes from the two tasks
  alone, so nothing in the text can widen it — and its message is stamped as
  that worker, carries kind `worker_tell`, and is framed in the header as
  another worker's information rather than an instruction, since task text
  stays the authority. A worker's message gets a four-hour deadline when
  `not_after` is omitted (truncated, so a retry under the same key resolves
  to the same request), because a deadline is what makes a busy recipient
  hold it instead of refusing it. Past `not_after` fails with
  `message_expired`, busy pane workers without `not_after` fail with
  `worker_working`, and responses scrub `/tap/` and credentialed URLs without
  exposing internal key hashes or foreign IDs.
- **`qm_question_ask` / `qm_question_answer`** (worker profiles, plus
  `coordinator` for answering): a question to a related task's worker, with
  the default the asker will take unanswered. `default` is required by the
  schema and refused blank by the tool, because a question without one
  leaves a worker blocked on a worker who may be dead, paused or never
  dispatched. The scope is the `qm_tell` scope, `within` defaults to thirty
  minutes and caps at a day, and the ticker interrupts the recipient and
  settles the question at its deadline whether or not anyone answered. An
  answer names the question's `msg-` id; only the recipient's worker may
  give one, plus the coordinator stepping in for a worker who isn't there,
  and the coordinator has no asking tool because an answer goes to a task's
  worker. A late answer is delivered labelled late rather than dropped, a
  second answer is refused, and both tools take an optional principal-scoped
  `idempotency_key` and scrub their responses like `qm_tell`. See
  [docs/configuration.md](configuration.md#a-question-that-always-ends).
- **`qm_signal_emit`** (mutating workers own task only; `coordinator` with
  explicit `task`): records an `asserted` coordination signal with optional
  safe evidence URLs / `commit:<sha>` and optional principal-scoped
  `idempotency_key`. Cross-task worker emits fail with `not_authorized` and
  journal `SCOPE_DENIED`.
- **`qm_lease_acquire` / `qm_lease_renew` / `qm_lease_release`** (mutating
  workers own task only; `coordinator` with explicit `task`): manages advisory
  step-scoped resource leases with monotonically rising fencing tokens and
  optional principal-scoped `idempotency_key` on acquire. Contended
  `lease_held` errors strip foreign task free-text `purpose` for worker
  profiles; worker cross-task `renew`/`release` by `lease_id` (active or ended)
  returns uniform `not_found` and journals `SCOPE_DENIED`.

## Permanently absent verbs and security boundaries

- **Operator verbs are permanently absent from every profile:**
  `decision.answer`, `breaker reset`, `close --by operator`, `plan.approve`,
  `obligation.report`, `tap.links`, and arbitrary shell/argv execution are
  never advertised in `tools/list` and return JSON-RPC `-32602` on direct
  `tools/call`.
- **No blocking wait RPC or key lookup oracle:** `qm_run_wait`,
  `qm_run_lookup_by_key`, `qm_run_amend`, and `qm_decision_withdraw` are absent
  from every profile and fail with `-32602` if called directly. Callers poll
  via `qm_query` (`kind: "run"`) or `qm_events_poll`.
- **Read-only worker roles stay read-only about the repo:** `investigator`,
  `reviewer`, and read-only custom roles never receive `qm_signal_emit`,
  `qm_lease_*`, `qm_run_submit`, `qm_run_cancel`, or `qm_run_reply`. They do
  receive `qm_tell` and the question tools, scoped to related tasks, because
  telling a sibling that a finding invalidates its premise mutates nothing
  and an investigator is often the one who knows. Asking can't block them
  either: the verb requires the default they'll take unanswered.
- **Same-UID caveat:** launcher environment variables (`QUARTERMASTER_TASK`,
  `QUARTERMASTER_ROLE`, `QUARTERMASTER_LAYER`) provide bounded attribution and
  guardrails on a single Unix user account, not cryptographic isolation between
  same-UID processes.

See [docs/roles.md](roles.md) for worker role configuration and
[docs/approval-taps.md](approval-taps.md) for the Tailnet Web Inbox (`/inbox`).
