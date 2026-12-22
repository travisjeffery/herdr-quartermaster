# Reimplementing Quartermaster in Rust — inventory and plan

Written 2026-12-21, after TJ stopped QM as a driver (Herdr + harness
drives now; the Postgres store stays as the state layer) and directed a
Rust reimplementation. This is the scoping pass: inventory from the
live repo and store, a strangler plan, and the decisions that are TJ's
before code is written. No implementation has been dispatched.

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
  | mcp (MCP server) | ~4,900 | group (b) |
  | quota + router | ~3,700 | group (b) |
  | ticker | ~2,500 | TJ has already replaced its job with systemd timers in principle |
  | schedules | ~1,600 | core |
  | memory retrieval | ~1,400 | group (b) |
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
- **A Rust implementation can and must run against this store
  unchanged.** No migration, no export/import. The migrations stay the
  schema's source of truth; a Rust binary checks `schema_migrations`
  like the Go one does and refuses what it doesn't understand.
- The sharp edge is not SQL, it's canonicalisation:
  `internal/compatjson` (`OldViewOf`) rewrites current JSON into the
  old "bead"-era shape — key names `bead_id` etc. — because **content
  digests bound to live execution plans and approvals were computed
  over that shape** (the B1 rename deliberately left this). A Rust
  store layer must reproduce that mapping byte-for-byte, or existing
  plans/approvals stop verifying. This is the single highest-risk
  compatibility item in the whole rewrite, and it is small (~630
  lines) and testable.

### Surface

- **~79 registered CLI commands** plus the `task` subcommand family,
  MCP tools, and `store` subcommands. Help output is the de-facto
  spec; `cmdhelp_golden_test.go` already pins it, which helps.
- Config: one TOML file, ~720 lines live, hand-authored (profiles,
  roles, repos, schedules, coordinator rules). Rust must read the
  same file; it does not need to write it in phase 1.
- Hooks: `quartermaster task prime` is wired into
  `~/.claude/settings.json` and `~/.codex/hooks.json`. Worker briefs,
  the QM skills, and Muse's own SSH/CLI route in all shell out to
  the CLI by name. **The binary name and the core command shapes are
  load-bearing for things outside this repo.**
- systemd: 24 unit files tracked (ticker, executor, desk-daemon, tap,
  postgres, digest + backup timers), plus launchd equivalents.
- Herdr integration: pane dispatch over Herdr's socket
  (`herdr.go`, `internal/protocol`), worktrees under
  `/data/worktrees/<repo>/<name>`.

## The three groups

### (a) Core — reimplement

Store client (tasks/notes/labels/deps/events/journal/leases/
schedules/decisions against the existing schema), task lifecycle CLI
(create, show, list, note, status, claim, label, close), close
verification incl. attestation and weak-criteria handling, leases and
resource locks, dispatch into Herdr panes + worktree management,
`task prime`, review loop, schedules (the timer-driven runner is
already Rust — see "Left over from the timer pass"), catchup/digest/
report reads, config reading, roles/profiles, circuit breakers,
quota *readings* (read-only; routing is dropped — see (c)),
sibling messaging in its store-and-forward form (see "Sibling
messaging under Herdr" below).

### (b) Genuine questions — TJ decides per item

- **Executor / Layer 2.** Only exists to serve the coordinator.
  Recommend: drop with the coordinator.
- **Board TUI (~8,200).** Herdr itself is the pane UI now.
  Recommend: drop.
- **MCP server (~4,900).** Workers reach QM through MCP tools
  (claim, tell, question, handoff) as well as the CLI. If workers
  keep any QM-mediated coordination, MCP is the surface they use.
  Recommend: keep a thin MCP over the core CLI semantics, or drop
  and let workers shell out like everyone else — TJ's call.
- **Memory retrieval (~1,400 + proposals flow).** Cheap to port,
  value unproven (23% fetch rate). TJ's call.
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

One Cargo workspace, binary still named `quartermaster` (plus `qm`
alias), command-compatible for group (a):

- `qm-store` — Postgres access. **tokio-postgres + deadpool-postgres**
  rather than sqlx: sqlx's compile-time-checked queries need a live
  database (or a prepared offline cache) at build time, which fights
  this repo's build-from-anywhere release flow; runtime-checked
  queries with the existing golden tests carrying the safety is the
  honest trade. Owns the migration *check* (never writes migrations
  until cutover) and the compatjson port — as its own crate,
  `qm-compat`, so the digest behaviour is isolated and fuzzable
  against the Go implementation.
- `qm-core` — domain types and rules: task lifecycle, leases,
  breakers, review loop state machine, schedule evaluation (the
  existing cron/state code in `schedule.go` is self-contained and
  ports cleanly), verification chain.
- `qm-herdr` — Herdr socket protocol client (port of
  `internal/protocol` + `herdr.go`), worktree management.
- `qm-cli` — clap-based CLI. Command compatibility is enforced by
  golden tests (below), not by clap's shape: same subcommands, same
  flags, same plain-words output, same JSON field names — including
  the compat `bead_id` JSON fields where they still appear.
- `qm-schedule-runner` — already exists (see below); becomes the
  workspace's first crate and the schedules' only driver.
- Async runtime: **tokio**, because the store and the Herdr socket
  both want it. The CLI itself is mostly sequential; tokio costs
  little and avoids a second runtime later. (pi-rpc, formerly a
  reason, is dropped — see (c).)
- Config: `serde` + `toml`, reading the live file unchanged. Config
  *writing* (the `configure` flows) is deferred; hand-edits + the
  existing file are the interface during the strangler period.

## Strangler sequence

The Go binary stays the production `quartermaster` until a phase
ships. Each Rust piece lands as a separately-named binary first
(`quartermaster-rs`), proves itself against the real store, and only
then takes over a command group via a dispatch shim, so any single
step can be reversed by flipping the shim back to Go.

| phase | scope | est. agent-days |
|---|---|---|
| 0 | Golden-test harness: clone the live store (pg_dump/restore into a scratch DB), record Go-binary behaviour for the core command set (text + JSON + exit codes + store diffs), fixture corpus incl. compatjson digest cases from live execution plans | 3–5 |
| 1 | `qm-store` + `qm-compat` read path; read-only commands: show, list, catchup, schedule list, context reads, store doctor | 5–8 |
| 2 | Task lifecycle writes: create, note, status, claim, labels, deps, holds, leases — with digest-compat proven against live plans before this phase may write | 5–8 |
| 3 | Close + verification chain (the `accept*` semantics: verifier backends, weak criteria, attestation, RLS close guard). The hardest phase; nothing else should be scheduled against it | 8–12 |
| 4 | Dispatch into Herdr + worktrees + `task prime` + focus | 5–8 |
| 5 | Review loop; schedules fully on the Rust runner + Go `schedule` semantics ported or shimmed | 4–6 |
| 6 | Cutover: shim flips core commands to Rust by default; Go binary stays installed as fallback for one full schedule cycle + one review cycle | 2–3 |

Core total: **~32–50 agent-days**, plus ~2–3 for sibling messaging
lite in phase 5 — **~34–53 all-in for everything now in scope.**
The 2026-12-21 decisions removed ~75,000 lines of group (b)
(pi-rpc ~20,300, desk web UI + tap ~49,000, ticker ~2,500, quota
routing) from the question entirely: they are (c), not backlog.
What remains in (b) — board TUI, MCP, memory retrieval,
autoresearch/council/rollout — is ~15,000 lines and explicitly
not in the total. Full parity with the Go system would still be
100+ agent-days and is not recommended — parity is how the
rewrite inherits the overhead it exists to remove.

## Test strategy

Compatibility is the whole risk, so the tests are the product of
phase 0, not an afterthought:

- **Golden behaviour tests**: for each core command, a fixture store
  state + argv → recorded Go stdout/stderr/exit code/store diff.
  Rust must match byte-for-byte on plain output and field-for-field
  on JSON (field order pinned where digests depend on it).
- **Digest differential tests**: every live execution plan and
  approval in the real store gets its digest recomputed by
  `qm-compat`; a single mismatch blocks phase 2.
- **Dual-run period**: during phases 1–2 the Rust binary runs
  read-only against the live store alongside Go; discrepancies are
  filed as tasks, not fixed silently.
- The existing Go test suite (~189k lines) is not ported wholesale;
  it is mined for fixtures and for the semantics of phases 2–3,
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

**Decided 2026-12-21:** pi-rpc — drop. Ticker — drop (timers + a
possible reap pass instead). Desk web UI + tap — drop. Quota
routing — drop (readings stay). Sibling messaging — keep, in the
store-and-forward form above.

**Still open — TJ has not answered these yet:**

1. **Command compatibility: hard requirement or preference?**
   This plan assumes hard for group (a) — hooks, skills, briefs and
   Muse's route in all depend on it. If it's only a preference,
   phases get cheaper and the CLI gets cleaner; say which.
2. **Migrations**: confirm the Go migrations remain the schema's
   source of truth and Rust never migrates during the strangler
   period (recommended).
3. **Where the line is on (c)**: autoresearch/council/rollout are
   listed as questions, not drops, only because they had real uses;
   everything else in (c) is a drop by the logic of the switch
   itself.
4. **The remaining (b) items**: MCP (thin / drop), board TUI
   (recommend drop), memory retrieval.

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
  TJ's call, bundled with decision 2/3 above.
