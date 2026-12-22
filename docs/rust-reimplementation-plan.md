# Reimplementing Quartermaster in Rust — inventory and plan

Written 2026-12-21, after TJ stopped QM as a driver (Herdr + harness
drives now; the Postgres store stays as the state layer) and directed a
Rust reimplementation. This is the scoping pass: inventory from the
live repo and store, a strangler plan, and the decisions that are TJ's
before code is written. (Implementation began 2026-12-21; phases 0–2
are merged, and the 2026-12-22 clean-slate revision is incorporated
throughout — see Data and the revised strangler sequence.)

## What QM actually is (measured 2026-12-21)

### Code

- **~234,800 lines of non-test Go** in 626 tracked `.go` files, plus
  **~189,000 lines of Go tests**. Almost all of it is one `package main`
  at the repo root: 279 non-test files, ~214,200 lines. The only real
  package boundaries are under `internal/` (~17,200 lines):
  `internal/store` (~15,500 incl. the Postgres driver),
  `internal/protocol` (~430), `internal/compatjson` (~630),
  `internal/ansisvg` (~330).
- There is no module layout to transliterate. The Go code is a
  monolith with file-prefix groupings; the Rust crate layout below is
  a design, not a port of existing boundaries.
- Functional groups by file prefix (buckets overlap — a file can sit
  in two; treat these as magnitudes, not a partition):

  | group | lines | note |
  |---|---|---|
  | coordinator + desk + layer2 + delegations | ~40,400 | the LLM driver layers TJ is dropping |
  | desk (incl. daemon, attach UI) | ~29,100 | overlaps the row above |
  | tap (web server, passkey auth, desk web API) | ~19,800 | serves the desk web UI |
  | store ops + backup/restore/WAL (root files) | ~14,300 | plus `internal/store` ~15,500 |
  | rpc* (pi-rpc transport, supervisors, steer/resume/fork) | ~10,700 | group (b) |
  | pi* (pi session management) | ~9,600 | group (b) |
  | digest / catchup / report / notify / inbox | ~9,900 | mixed: catchup/digest are keepers |
  | board (terminal UI) | ~8,200 | group (b)/(c) |
  | accept + verify (close verification chain) | ~7,400 | core — `accept.go` alone is 4,126 |
  | review loop | ~4,400 | core |
  | mcp (MCP server) | ~4,900 | group (c) — decided drop 2026-12-21 |
  | quota + router | ~3,700 | group (b) |
  | ticker | ~2,500 | TJ has already replaced its job with systemd timers in principle |
  | schedules | ~1,600 | core |
  | memory retrieval | ~1,400 | group (c) — decided drop 2026-12-22 |
  | dispatch | ~2,900 | core (incl. backend routing) |
  | herdr client | ~620 | core |

### Data — the store is the contract

- Postgres 18, database `quartermaster`, **107 MB**, roles
  `qm_app` / `qm_worker` / `qm_backup` / `qm_readonly` with row-level
  security (migration 0004 is a roles/RLS close guard — a Rust client
  connects as the same roles and inherits the same enforcement).
- **16 migrations, 3,017 lines of SQL**, ~85 tables across two schemas:
  `qm_core` (~66 tables: tasks, task_notes, task_labels,
  task_dependencies, events, journal_entries, delegations,
  execution_plans, review_loops, review_rounds, resource_leases,
  schedule_runs, verify_marks, decisions, memories, …) and `qm_auth`
  (~19 tables: submissions, receipts, close_proofs, verifier_verdicts,
  idempotency_keys, outbox, …).
- Live contents: **2,918 tasks, 60,376 notes, 26,068 journal entries,
  10,162 events, 486 delegations, 32 execution plans.**
- **Decided by TJ 2026-12-22 — clean-slate Rust v1 schema (`qm`) + one-time
  legacy importer:** supersedes the in-place `qm_core` constraint above.
  Instead of dual-running Go and Rust against the 85-table Go schema, the
  Rust implementation owns a clean-slate `qm` v1 schema (13 tables
  plus the `ready_tasks` view,
  `crates/qm-store/migrations/0001_initial.sql`) with a one-time read-only
  importer (`quartermaster-rs import`) from legacy `qm_core.*`:
  - Single canonical append-only `qm.events` stream — events are
    appended explicitly inside every write transaction, with one
    `NOTIFY qm_events` trigger (replaces `journal_entries`,
    `resource_lease_events`, and hidden `SECURITY DEFINER`
    triggers).
  - Pure relational `qm.leases` (no duplicated `lease_json` blob).
  - Unified task-level holds (`hold_reason`, `hold_by`, `hold_until`,
    `held_at`) replacing `paused`, `task_holds`, `defer_until`, and `pinned`;
    five clean statuses (`open`, `in_progress`, `blocked`, `needs_me`,
    `closed`).
  - First-class `tasks.repo` column, flat opaque task IDs (`t-<6 base36>`,
    preserving imported historical IDs verbatim), and hierarchy solely on
    `tasks.parent_id` (no duplicated `parent-child` rows in
    `task_dependencies`).
  - Fenced task claims (`claimed_by`, `claim_fencing`, `claimed_at`,
    `claim_expires_at`) decoupled from lifecycle status.
  - Structural close proof via `qm.close_verdicts(id)` referenced by
    `tasks.close_verdict_id` and enforced by a table `CHECK` constraint.
  - Versioned canonical JSON envelopes (`VersionedEnvelope<T>`, `v: 1`) with
    no `"bead"` key rewriting; `crates/qm-compat` stays archived read-only in
    the workspace with its 32 Go-era execution plan fixtures untouched, with
    zero dependency from `qm-core`, `qm-store`, or `qm-cli`.

  **Importer fidelity — verified 2026-12-22 against the phase-0 clone**
  (independent run into a fresh database, not the test's own assertions):
  tasks 2,918/2,918; notes 60,376/60,376 with the aggregate body hash
  byte-identical to legacy; titles hash identical; parent links
  1,324/1,324 (the dropped `parent-child` dependency rows are exactly
  those links, re-expressed on `tasks.parent_id`); labels 3,312 kept
  (4,748 legacy rows minus 1,436 primary `repo:` labels lifted into
  `tasks.repo`, which is populated for exactly those 1,436 tasks);
  dependencies 698/698 non-`parent-child`; closed tasks 2,884, each
  given a deterministic `legacy_import` close verdict; statuses map
  cleanly (3 `paused` → open + hold, 2 deferred → holds, 1 explicit
  hold); leases 1, decisions 234, review loops 220, rounds 419,
  schedule runs 5. Legacy columns carrying no live data
  (`criteria_digest`, `pinned`, `ephemeral`, `is_template` — all
  zero/empty across the store) are dropped without loss.

  **What the import does NOT carry — and where it lives instead.**
  The v1 schema has no table for: `memories` (1,664 lessons),
  `delegations` (486), `execution_plans` (32, incl. `plan_json` and
  their digests), `verify_marks` (772), `journal_entries` (26,068),
  legacy `events` (10,162), `inbox_items` (19,737), `worker_messages`
  (117), `task_milestones` (1,222), standalone `question_cards`
  (170; question text survives only where a decision row joins it),
  and `distill_proposals` (490). None of it is deleted: the importer
  is read-only and the legacy database remains intact. But two
  consequences must be stated plainly:

  - **Legacy close proof is grandfathered, not re-verified.** A
    closed legacy task's v1 verdict is a synthetic `legacy_import`
    row whose evidence is `{source, legacy_task_id}` — it records
    *that* the Go system closed it, not the per-criterion verdicts
    or attestation evidence, which stay in legacy `verify_marks` /
    `qm_auth`. The structural CHECK guarantees no *new* close
    lacks a verdict; it cannot retroactively prove old ones.
  - **Digest-compat becomes an import-time and archival concern,
    not a runtime one.** After cutover, nothing in v1 re-verifies a
    Go-era plan or approval: the plans themselves are not imported,
    and `qm-compat` is an archived crate holding the fixtures and
    the byte-mapping, runnable against the retained legacy database
    if a legacy approval is ever disputed. This is safe for one
    reason: execution plans belong to the Go-era lifecycle — v1
    work creates no Go-style plans, and no open task's future
    depends on re-verifying one. It is safe **only** while the
    legacy database is retained as the archive of record. Deleting
    the legacy store after cutover would destroy the plans, the
    verify evidence, the journal, and the lesson pool in one move;
    that deletion is a separate decision, not part of cutover.

  **Memories: decided 2026-12-22 — drop.** The clean slate's v1
  schema has no memories table and the importer skips the pool;
  TJ confirmed that as the decision the same day, overruling the
  2026-12-22 analysis's keep-with-auto-inject recommendation.
  His reasoning: retrieval a worker has to be told to use does
  not get used (measured: ~22% of offered keys ever fetched —
  see group (b) below), and auto-inject was a patch on that
  problem, not a fix. The harnesses already read their own
  standing files proactively (CLAUDE.md / AGENTS.md / harness
  memory files); durable lessons belong there, curated per repo,
  not in a QM-side pool behind a fetch verb. Phase 2.5's memory
  item is closed as *drop*. The pool is not deleted — it stays
  in the legacy store, the archive of record — and a one-time
  plain-text export of all 1,664 lessons lives at
  `docs/legacy-lessons-export.md`, so the content stays mineable
  when curating harness files. Sibling messaging (decided: keep,
  lite) has the same shape of gap — v1 has no messages table; its
  records land with the phase-5 migration that builds the verbs.

  **Roles/RLS do not carry over either.** The legacy store's
  `qm_app`/`qm_worker` roles and the migration-0004 RLS close guard
  are replaced by schema structure (the close-verdict CHECK) plus
  the app layer's writer/reader split (forced read-only read path;
  the strangler-period live-write guard was retired after cutover). In a single-operator Herdr world that is a
  deliberate trade, but it is a real reduction in defence-in-depth
  and is recorded here as one.
- **Decided by TJ 2026-12-21: the Go migrations do NOT stay the
  schema's source of truth.** The Go chain ends where it ends (16
  migrations); the Rust implementation owns the schema. Under the
  2026-12-22 clean-slate decision this now means the v1 `qm` schema
  and its own migration chain (`qm.schema_migrations`, checksummed,
  embedded in `qm-store`), not additive changes on top of the Go
  schema. History *is* migrated — once, by the importer, with the
  fidelity evidence above — and the legacy database is retained as
  the archive of record for everything the import does not carry.
- The sharp edge was canonicalisation: `internal/compatjson`
  (`OldViewOf`) rewrites current JSON into the old "bead"-era shape
  because **content digests bound to live execution plans and
  approvals were computed over that shape**. Phase 0/1a proved the
  Rust port reproduces that mapping byte-for-byte (32/32 live plan
  digests, 16/16 compat cases). Under the clean slate this stops
  being a runtime obligation: `qm-compat` is archived with its
  fixtures, and digest verification of Go-era plans is an archival
  act against the retained legacy store, not something the v1
  runtime does (see the importer section above for why that is
  safe, and its one condition).

### Surface

- **~79 registered CLI commands** plus the `task` subcommand family,
  MCP tools, and `store` subcommands. That inventory is evidence of
  scope, not a spec to preserve: the Go help output
  (`cmdhelp_golden_test.go` pins it) describes what the Go CLI does,
  and the Rust CLI is not designed against it.
- Config: one TOML file, ~720 lines live, hand-authored (profiles,
  roles, repos, schedules, coordinator rules). Rust must read the
  same file; it does not need to write it in phase 1.
- **Decided by TJ 2026-12-21, strengthened the same evening: command
  compatibility carries no weight at all.** His words: "i dont care
  about command compatibility - do as you would without burden."
  The Rust CLI is designed fresh for the Herdr/harness workflow, as
  if the Go CLI never existed. There is no keep-list.
- The old CLI does have live call sites - `quartermaster task prime`
  is wired into `~/.claude/settings.json` and `~/.codex/hooks.json`;
  worker briefs, the QM skills, Muse's own SSH/CLI route in, and
  the schedule scripts all shell out to the CLI by name. Those are
  **call sites to migrate**, not constraints on the design: they are
  TJ's own configs and tooling, and adapting them to the new surface
  is work inside the phases that touch them (hooks in phase 4,
  skills and Muse's route at cutover, schedule scripts in phase 5).
  If a call site turns out to be cheaper to retire than to migrate,
  retire it.
- This freedom covers **commands, not data**. History remains a
  hard requirement — restated by the 2026-12-22 clean-slate
  decision in its new form: history is preserved *through the
  one-time import* (verified by counts and content hashes, above),
  and the legacy database is retained as the archive of record for
  what the import does not carry. Digest/compat behaviour is
  preserved as an archival capability (`qm-compat` + fixtures +
  retained legacy store), not a v1 runtime obligation. "No burden"
  was about the command surface; the data obligation survived —
  it just changed shape from "run against the store unchanged" to
  "import it faithfully and keep the original".
- systemd: 24 unit files tracked (ticker, executor, desk-daemon, tap,
  postgres, digest + backup timers), plus launchd equivalents.
- Herdr integration: pane dispatch over Herdr's socket
  (`herdr.go`, `internal/protocol`), worktrees under
  `/data/worktrees/<repo>/<name>`.

## The three groups

### (a) Core — reimplement

Store client (tasks/notes/labels/deps/events/leases/
schedules/decisions against the v1 `qm` schema — built and merged
for reads and lifecycle writes, phases 1–2 below), task lifecycle CLI
(create, show, list, note, status, claim, label, close), close
verification incl. attestation and weak-criteria handling, leases and
resource locks, dispatch into Herdr panes + worktree management,
session priming (today's `task prime`), review loop, schedules (the timer-driven runner is
already Rust — see "Left over from the timer pass"), catchup/digest/
report reads, config reading, roles/profiles, circuit breakers,
quota *readings* (read-only; routing is dropped — see (c)),
sibling messaging in its store-and-forward form (see "Sibling
messaging under Herdr" below), and the board TUI (~8,200 lines;
**decided by TJ 2026-12-21: keep** - it is his glanceable view of
the store, and in a Herdr world it is a read-mostly terminal UI over
core reads, not a driver layer).

### (b) Genuine questions — TJ decides per item

- **Executor / Layer 2.** Only exists to serve the coordinator.
  Recommend: drop with the coordinator.
- **MCP server (~4,900).** A stdio-only, role-scoped MCP adapter
  (`quartermaster mcp serve --profile <role>`) exposing ~20 `qm_*`
  tools - the sibling verbs (tell, ask, question, handoff, claims,
  interface), leases, and read-only query/events - with identity
  pinned by the launcher environment instead of the caller's say-so.
  Checked 2026-12-21: it is registered in **no** live harness config
  (Claude, Codex and pi configs register other MCP servers, not this
  one), nothing in the Go code launches it, and its own doc calls it
  opt-in. Every tool duplicates a CLI verb. **Decided by TJ
  2026-12-21: drop** — moved to group (c). It was never in the core
  estimate (group (b) was excluded from the total), so the total
  does not change. Revive a thin version only if pane workers chafe
  at shelling out.
- **Memory retrieval (~1,400 + proposals flow).** QM's own lesson
  store: 1,664 key-to-lesson rows in `qm_core.memories`, written by
  workers (`memory set`), by operators, and proposed by the
  daily-distill post-mortem (proposals need operator acceptance).
  `task prime` ranks lessons against the task's title, repo and
  labels and offers up to 5 keys (top bodies inlined when the match
  is strong); workers fetch the rest with `memory get`. Measured
  2026-12-07 to 21: prime surfaced lessons on 29/29 tasks, and
  workers fetched 23 of 106 key-only offers (~22%). This is a
  different store from the harnesses' own memory (Claude Code
  memory, AGENTS.md, Muse's memory files): those are
  per-person/per-repo prose; this is a shared, task-indexed lesson
  pool across all workers and repos. The 2026-12-22 follow-up
  analysis (measured costs below) superseded the defer
  recommendation with keep-with-auto-inject — and **TJ then
  decided drop, 2026-12-22**: retrieval a worker has to be told
  to use does not get used (the ~22% fetch rate below is the
  evidence; auto-inject patched the symptom, not the cause),
  while the harnesses already read their own standing files
  (CLAUDE.md / AGENTS.md / harness memory) proactively. Durable
  lessons belong in those files, curated per repo. The
  clean-slate v1 schema has no memories table and the importer
  does not carry the pool; phase 2.5's memory item is closed as
  *drop*. The pool stays in the legacy archive, and a plain-text
  export of all 1,664 lessons is at
  `docs/legacy-lessons-export.md` for mining during curation.
  Token cost, measured 2026-12-21 against the live store: a lesson
  is a median 478 chars (~120 tokens, key + body; p90 746); the
  whole 1,664-lesson pool is ~850k chars (~212k tokens). A prime
  today offers at most 5, with at most 2 bodies under a 1,200-char
  cap — ~250 tokens typical, ~425 worst case, plus ~120 tokens per
  lesson a worker actually fetches (31 offered lessons fetched
  across 29 tasks in 14 days). Even auto-injecting the top 5 in
  full would run ~600 tokens a task — ~0.2% of the ~320k median
  orientation cost. Cost is not the argument either way; the
  December failure mode was the ~22% fetch rate, not the price.
  Ranking is deterministic term/IDF scoring in code — no embeddings,
  no model call.
- **Autoresearch / council / rollout chains.** Niche, tied to
  specific past workflows. Recommend: drop; revive individually if
  missed.

### (c) Do not carry over

Coordinator and desk LLM layers and everything that exists only to
serve them: Layer 2 delegation machinery, desk daemon/session
management, coordinator handoff/rotation/reexec, the headless native
coordinator, desk notifications/cards plumbing, context-digest
generation for coordinator turns. ~40,000+ lines. This is the
overhead TJ measured (~130M fresh tokens/14d against 109M of worker
tokens) and the reason for the switch; porting it in Rust would
rebuild the cost in a faster language.

**Decided by TJ 2026-12-21 — moved from (b) to (c):**

- **pi-rpc transport + pi session layer (~20,300 lines).** Removed.
  Headless steering at a tool-call boundary, rpc resume/fork, and
  checkpoint recovery die with it; Herdr panes are the only worker
  shape in the rewrite.
- **Ticker (~2,500).** Removed. Schedule firing is systemd timers;
  intake stays off; reaping, its one real remaining job, becomes a
  small timer-driven pass if the loss is ever felt.
- **Desk web UI + tap (~49,000 with desk).** Removed. `catchup` is
  the interface; there is no Rust web stack.
- **Quota routing (the routing half of ~3,700).** Removed, in TJ's
  reasoning: routing can't work in a Herdr/harness setup, because
  the human driving a pane picks the harness and model, not a
  router. Quota *readings* stay in core — a human can still look.

**Decided by TJ 2026-12-22 — moved from (b) to (c):**

- **Memory retrieval (~1,400).** Removed. No `qm.memories` table,
  no lesson import, no fetch verb: retrieval a worker has to be
  told to use does not get used (~22% of offered keys fetched),
  and the harnesses already read their standing files
  proactively, so durable lessons belong in those files, curated
  per repo. The pool stays in the legacy archive; a plain-text
  export of all 1,664 lessons is at
  `docs/legacy-lessons-export.md`.

## Sibling messaging under Herdr — decided, in store-and-forward form

TJ asked whether sibling messaging can live in the Herdr/harness
setup with messages sent through Herdr. Verified against the live
system 2026-12-21: **yes, in a reduced form.**

How the pieces actually work:

- Herdr addresses a live agent by name or pane id (`herdr agent
  list` / `herdr agent prompt <target> <text>`). A prompt is
  terminal input — text plus Enter, honouring the pane's
  bracketed-paste mode. It is **not** a mid-turn steer: pi-rpc
  could inject at the next tool-call boundary; a Herdr prompt
  lands in the pane's input and the harness takes it as a queued
  or next turn (Herdr's own `--wait` semantics concede this: if
  the agent is already working, that active turn's completion may
  satisfy the wait). A prompt to a `blocked` pane is rejected
  outright (`agent_blocked`). Practical meaning: a message to a
  busy sibling waits until its current turn ends — tens of
  minutes at the p90 — instead of interrupting within a turn.
- A worker *can* send one itself: the `herdr` binary is on PATH
  (`/usr/bin/herdr`), and a pane carries `HERDR_ENV=1` plus its
  workspace/tab/pane ids, which is the context the CLI needs.
- Herdr has no store. A message for a worker that hasn't started
  or has finished has nowhere to go in Herdr alone. QM's store
  already holds the durable half: typed message records, notes,
  and the dispatch brief / `task prime` path that injects pending
  context into a Claude/Codex pane at session start.

The design the rewrite keeps — **store-and-forward, Herdr as the
doorbell**:

1. Every sibling verb stays a store write (CLI, as today). The
   store record is the message; nothing exists only in a pane.
2. At dispatch, the recipient's brief and `task prime` include
   everything pending for it — the late-joiner path broadcasts
   already use today.
3. If the recipient's pane is live, the sender (or the verb
   itself) may ring the doorbell: `herdr agent prompt` with a
   one-line pointer ("new question from X: run
   `quartermaster task show …`"), never the payload. The payload
   is read from the store, so a lost or mistimed prompt loses
   nothing.
4. Nobody polls and no daemon delivers. A deadline that must fire
   while nobody is looking (a question defaulting) is settled
   lazily: the next verb, prime, or catchup that touches either
   task settles it — the Go code already settles a passed deadline
   on answer for exactly this reason.

What survives, degrades, dies — of the seven flows built
2026-12-21:

- **Survive intact:** broadcasts (durable anchor + brief delivery
  was already the real path; the live nudge is a bonus), file
  claims (they ride store leases, transport-independent),
  partial-work handoffs (a store record a later worker picks up —
  arguably better without live delivery, since the recipient is
  usually a future session), reviewer-asks-before-flagging (the
  review loop is a bounded CLI loop; the exchange is recorded
  beside the verdict either way).
- **Degrade:** questions with a mandatory default — the verb, the
  default, and the record survive, and the default still always
  wins on time; what is lost is the *interrupt*. The answer or
  the default reaches a busy asker at its next turn boundary or
  next prime, not mid-turn. Interface negotiation — same shape:
  two store-mediated rounds still work, but round latency becomes
  turn latency, so a negotiation is an exchange of turns, not a
  conversation.
- **Dies:** the sibling digest as a pushed interruption. It was
  ticker-computed and rpc-delivered. What replaces it is the
  same event selection folded into brief/prime and `catchup` —
  a digest the worker reads when it starts or re-primes, not one
  that taps it on the shoulder. The "interrupt urgency" delivery
  class dies with pi-rpc generally.

Net: sibling messaging is **core, lite** — the verbs, the store
records, prime/brief delivery, and the optional Herdr doorbell.
The delivery engine (message queue passes, urgency classes,
rpc steering) is (c).

## Target architecture (Rust)

One Cargo workspace producing a binary named `quartermaster`
(plus a `qm` alias) - the product's name, not a compatibility
concession. The command surface is designed fresh for group (a):

- `qm-core` — pure zero-I/O domain crate: task lifecycle types, fenced
  claims, unified holds, relational leases, close verdicts, versioned
  canonical envelopes, flat opaque IDs, time helpers, and config parsing.
- `qm-store` — Postgres access over `qm` v1 (`tokio-postgres` +
  `deadpool-postgres` rather than `sqlx`, avoiding live-DB build coupling),
  depends on `qm-core`. Owns embedded SQL migrations (`qm.schema_migrations`),
  read-only `Store`, write-capable `WriteStore`, and the one-time read-only
  legacy `qm_core` importer.
- `qm-compat` — archived standalone crate preserving byte-compatible legacy
  Go `"bead"` digest fixtures (32 live execution plans); not depended on by
  `qm-core`, `qm-store`, or `qm-cli`.
- `qm-herdr` — Herdr socket protocol client (port of
  `internal/protocol` + `herdr.go`), worktree management.
- `qm-cli` - clap-based CLI, designed fresh for the Herdr/harness
  workflow (TJ's decision: no command compatibility, no keep-list -
  see Surface). Command names, groupings, flags and output shapes
  are whatever the new workflow wants; the Go CLI's shapes are not
  consulted. Tests for the CLI are behaviour tests written against
  the new design, not golden matches against Go output. The one
  place old field names survive is *data*: the compat `bead_id`
  fields still appear where digests depend on them, because that is
  the store layer's compat obligation, not the CLI's.
- `qm-schedule-runner` — already exists (see below); becomes the
  workspace's first crate and the schedules' only driver.
- Async runtime: **tokio**, because the store and the Herdr socket
  both want it. The CLI itself is mostly sequential; tokio costs
  little and avoids a second runtime later. (pi-rpc, formerly a
  reason, is dropped — see (c).)
- Config: `serde` + `toml`, reading the live file unchanged. Config
  *writing* (the `configure` flows) is deferred; hand-edits + the
  existing file are the interface during the strangler period.

## Strangler sequence — revised 2026-12-22 for the clean slate

The clean-slate decision changes the shape of the sequence: there
is no dual-running against the legacy schema. The Rust binary is
built and proven against the v1 schema and the phase-0 clone; the
Go binary stays the production `quartermaster` (currently stopped,
at TJ's direction) until cutover, which is a single deliberate act:
run the importer against the live store, verify the report against
the known counts, swap the call sites. Reversal after cutover
means pointing call sites back at the Go binary and the legacy
store, which the import never modified.

| phase | scope | status / est. |
|---|---|---|
| 0 | Store/digest test harness: clone harness, digest fixtures, store-behaviour fixtures | **Done** (PRs #536/#537). The digest fixtures' role changes under the clean slate: from a runtime gate to the archival proof that legacy approvals *can* be re-verified against the retained legacy store |
| 1 | Read path | **Done, then superseded.** Phase 1a `qm-compat` merged (archived under the clean slate); phase 1b's legacy-schema read path merged (PR #538) and was then rewritten onto the v1 schema by the clean-slate work — the doctor/tasks/task/catchup/schedules surface now reads `qm.*`, verified over imported data |
| 2 | Task lifecycle writes | **Done on v1** (PR #539 + the clean-slate PR): create/note/status/claim/unclaim/labels/deps/unified holds/fenced leases, writer/reader split, live-write guard, close refused. The v1 schema, migration runner, and importer land in the same PR |
| 2.5 | Importer completeness | **Closed 2026-12-22.** The memory item closed as drop (TJ, 2026-12-22; PR #541) — no `qm.memories` table, no lesson import; the pool stays in the legacy archive with a plain-text export at `docs/legacy-lessons-export.md`. The archive-only sets (delegations, execution plans, verify_marks, journal, milestones, worker messages) are decided **legacy-archive-only**: no v1 archive tables; they live only in the retained legacy database, under the retention rule stated at cutover (phase 6) — the legacy database is the archive of record and deleting it is a separate decision, never part of cutover. No importer work remains in this phase |
| 3 | Close + verification, v1-native: the verifier chain writes real `qm.close_verdicts` rows (kinds verified/attested/operator), weak-criteria handling, attestation as a first-class verdict kind. No `accept*` port and no RLS guard to reproduce — the structural CHECK is already in the schema. Still the phase needing the strongest reviewer; nothing else scheduled against it. **Done 2026-12-22** (PR #543): Neon implemented, Muse reviewed and exercised every close path (verified/failed/unverifiable/attested/operator) on an imported store before merge | 5–8 |
| 4 | Dispatch into Herdr + worktrees + session priming (the task prime successor, designed fresh, reading v1) + focus; migrate the Claude/Codex hook call sites | **Done 2026-12-22** (PR #544): Neon implemented, Muse reviewed and exercised prime, the prime-to-close round-trip, dispatch refusals and a fake-Herdr dispatch before merge. This entry lands as phase 5's first commit, the same one-phase-lag pattern phases 3-4 used |
| 5 | Review loop logic (tables and importer already done); schedules fully on the Rust runner + systemd timers; sibling messaging lite (migration 0002: messages table + verbs + prime delivery + Herdr doorbell); migrate the schedule scripts' call sites | **Done 2026-12-22** (PR #545): Neon implemented, Muse reviewed and exercised the review loop end to end (fresh-reviewer close, self-review refused including the direct-close bypass, unverifiable criteria routed to the operator), migration 0002 and the five schedule unit pairs before merge. This entry lands as phase 6's first commit, the same one-phase-lag pattern phases 4-5 used |
| 6 | Cutover: run the importer against the live store, verify counts/hashes against the live baseline, migrate remaining call sites (QM skills, briefs, Muse's SSH/CLI route, and the live harness hook swaps for Claude Code, Codex, and Antigravity catalogued in docs/rust-phase4.md); legacy database retained as archive of record; Go binary stays installed as fallback for one full schedule cycle + one review cycle | 2–3 |

Remaining core: **~16-26 agent-days**, plus ~2-3 sibling lite,
plus **~5 for the board TUI** (kept by TJ's 2026-12-21 decision;
a read-mostly terminal UI over the v1 read path, landing after
cutover) — **~23-34 remaining, ~35-50 all-in** counting phases
0–2 as spent. The clean slate is why the all-in total fell from
~38-56 despite adding phase 2.5 — itself trimmed ~a day when TJ
closed its memory item as drop on 2026-12-22: porting the 85-table legacy
schema's read/write surface (the bulk of old phases 1–2) and the
RLS/`accept*` machinery (much of old phase 3) turned out to be
more work than designing the 13-table schema and the importer
that feeds it.
The 2026-12-21 decisions removed ~75,000 lines of group (b)
(pi-rpc ~20,300, desk web UI + tap ~49,000, ticker ~2,500, quota
routing) from the question entirely: they are (c), not backlog.
MCP (~4,900) left (b) on 2026-12-21 by TJ's decision, joining
the (c) list below; it was never in the total, so the total is
unchanged. Memory retrieval
left (b) on 2026-12-22 by TJ's decision (drop — see Data),
joining the (c) list below; it was never in the total, so the
total moves only through phase 2.5's trimmed estimate. What
remains in (b) — autoresearch/council/rollout — is ~700 lines
and explicitly not in the total. Full parity with the Go system would still be
100+ agent-days and is not recommended — parity is how the
rewrite inherits the overhead it exists to remove.

## Test strategy

Under the clean slate the whole risk moved to one place: the
import. Command compatibility is not tested for, because it is
not a goal; digest compatibility is tested as an archival
property, not a runtime gate:

- **Importer fidelity tests**: the full import runs against the
  phase-0 clone in CI and asserts the counts (tasks, notes,
  verdicts, holds by source, leases, decisions, review loops and
  rounds, schedule runs) plus zero `parent-child` dependency rows.
  The 2026-12-22 independent verification added the content level:
  aggregate hashes of note bodies and of id+title pairs match
  legacy exactly, and parent-link counts match. Any importer
  change (phase 2.5 included) re-runs both levels.
- **Store-behaviour tests**: for each lifecycle and close
  operation, a fixture store state + operation -> resulting store
  state, per the new design's own semantics. What must match is
  what the operation *does to the store*, never what the old CLI
  printed while doing it.
- **Digest differential tests**: every live execution plan's
  digest recomputed by the archived `qm-compat` against the
  retained legacy store; a mismatch is an archive-integrity
  finding, not a phase gate.
- **Cutover rehearsal**: the phase-6 import is rehearsed against
  a fresh clone of the live store first, report compared against
  the live baseline counts, before anyone runs it for real.
- The existing Go test suite (~189k lines) is not ported wholesale;
  it is mined for fixtures and for the semantics of phase 3,
  where the acceptance tests were written independently of the
  implementation and are worth translating case by case.

## Who implements

Driven from a harness session in Herdr (QM's coordinator is stopped
and stays stopped). **Neon is a good fit for**: phase 0 fixture
generation and harness plumbing, crate scaffolding, the config
reader, read-model ports in phase 1, the schedule-runner class of
bounded utilities — spec-first, test-covered, mechanically checkable
work. **Needs a stronger implementer or a strong reviewer regardless
of implementer**: `qm-compat` (digest byte-compatibility), the RLS /
role model, phase 3 close semantics, lease fencing. Those are the
places a plausible-but-wrong port corrupts state quietly. Every
phase lands through the repo's normal PR + CI + review, whoever
wrote it.

## Decisions TJ makes before phase 0 starts

**Decided 2026-12-21:** pi-rpc - drop. Ticker - drop (timers + a
possible reap pass instead). Desk web UI + tap - drop. Quota
routing - drop (readings stay). MCP server - drop (decided
2026-12-21; never registered in a live harness config, and it was
not in the estimate, so the total is unchanged). Sibling messaging - keep, in the
store-and-forward form above. **Command compatibility - no weight
at all** (TJ, 2026-12-21: "do as you would without burden" - the
CLI is designed fresh, there is no keep-list, and the old CLI's
call sites are migrations inside the phases, not constraints; the
freedom covers commands only, not data - see Surface).
**Migrations - the Go chain does NOT
stay the schema's source of truth** (Rust owns the schema from
cutover; the existing store is read as-is; see Data). **Board TUI -
keep** (in scope, sized ~5 agent-days; see the estimate).

**Decided 2026-12-22 (TJ, in the Phase 2 pane, confirmed in
chat): the clean-slate v1 schema + one-time importer** — directed
as a continuation of the Phase 2 work, reviewed and accommodated
into this plan the same day. It supersedes the earlier "run
against the existing store unchanged" constraint; the
hard-requirement it replaces it with is faithful import +
legacy retention (see Data). Phases 1–2 were re-based onto v1
by that work; the phase table above is the revised sequence.

**Decided 2026-12-22: phase 2.5 closed — archive-only sets are
legacy-archive-only.** Delegations, execution plans, verify_marks,
journal entries, milestones, and worker messages get no v1 tables;
they remain only in the legacy database, retained as the archive
of record under the phase-6 retention rule. This was the plan's
standing position after the clean slate; phase 2.5 records it as
the decision rather than building archive tables nothing reads.

**Decided 2026-12-22 (TJ): memory retrieval — drop.** No
`qm.memories` table and no lesson import; phase 2.5's memory
item is closed. Retrieval that has to be told to the harness
does not get used (~22% fetch rate), while harnesses already
read their standing files proactively — durable lessons belong
in CLAUDE.md / AGENTS.md / harness memory, curated per repo.
The pool remains in the legacy archive; a plain-text export of
all 1,664 lessons is at `docs/legacy-lessons-export.md`.

**Still open - TJ has not answered these yet:**

1. **Where the line is on (c)**: autoresearch/council/rollout are
   listed as questions, not drops, only because they had real uses;
   everything else in (c) is a drop by the logic of the switch
   itself.

## Left over from the abandoned timer pass (TJ's call)

The timer/systemd work was stopped mid-flight when the scope
changed to a full rewrite. Current state, nothing live:

- **Applied and kept**: the one-line config change —
  `worker_backend = "pi-rpc"` → `"herdr"` in
  `~/.config/quartermaster/config.toml` (backup at
  `config.toml.bak-20261221-herdr-backend`). Wanted either way.
- **On branch `tj/herdr-schedule-runner`, staged, NOT committed,
  NOT merged**: a `schedule run --backend` flag in Go (+ a passing
  test — schedule tests green; the full Go suite was not re-run to
  completion), the Rust `qm-schedule-runner` crate (4 unit tests
  passing, release build works — it is phase-agnostic and becomes
  the plan's first crate if kept), one template service + five
  timer units (never installed into `~/.config/systemd/user/`,
  never enabled, no schedule was fired — one `--dry-run` only),
  and the runbook updates in `docs/herdr-direct-switch.md`.
- The runner crate and the `--backend` flag are both reusable by
  this plan (schedules need a headless driver in any architecture).
  The timer units are the only piece that is purely the old scope;
  they can be committed as-is, held on the branch, or deleted —
  TJ's call, bundled with decision 2 above.
