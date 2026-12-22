# quartermaster

Quartermaster is a task store and CLI for running coding agents in
[Herdr](https://herdr.dev) panes. It is a single Rust workspace: there is no
resident coordinator, ticker, or desk daemon. The harnesses (Claude Code,
Codex, Antigravity) drive; Quartermaster provides the store, the verbs, and
the verification rules they work against.

**Required:** PostgreSQL, `git`, Herdr. Runs on **Linux** (the store and the
systemd schedule units are Linux-shaped).

## What it does

- **Tasks with structure.** Tasks live in a Postgres schema (`qm`) with
  dependencies, unified holds, labels, notes, and an append-only event log.
  New tasks get flat `t-<6>` ids; the history of the Go-era store was carried
  in by a one-time import and is preserved verbatim.
- **Prime.** `quartermaster prime` renders everything a fresh session needs
  for one task — the task, its acceptance criteria, its notes, its claim and
  dependency state — and is wired as a session hook in Claude Code, Codex,
  and Antigravity, so a worker starting in a task's pane is briefed without
  being told to ask.
- **Dispatch.** `quartermaster dispatch` claims a task atomically (fenced),
  prepares its git worktree, opens its Herdr pane, and delivers the prime.
  `quartermaster focus` jumps to a task's pane.
- **Verified close.** A task cannot be closed without a verdict, and the
  schema enforces that. A fresh reviewing session — never the worker that did
  the task; self-review is refused — evaluates the acceptance criteria
  against evidence, and `quartermaster close` records the verdict.
  Criteria nobody could verify route to the operator for attestation; they
  are never auto-attested.
- **Schedules without a daemon.** Standing schedules run as systemd timers
  invoking `qm-schedule-runner` (units under `systemd/`).
- **Sibling messaging.** Store-and-forward messages between tasks, delivered
  by prime; a Herdr prompt is only a doorbell, never the payload.

Durable lessons live in the harnesses' own standing files (CLAUDE.md,
AGENTS.md), which they read on their own — not in a Quartermaster-side pool.
The legacy lesson pool is kept as a historical export at
`docs/legacy-lessons-export.md`.

## Layout

- `crates/qm-core` — shared types and pure logic (criteria enumeration,
  close evaluation, ids, messages). No I/O.
- `crates/qm-store` — the Postgres store: migrations, the one-time legacy
  importer, reads and writes.
- `crates/qm-compat` — the archived compatibility surface for Go-era plan
  digests. Nothing depends on it at runtime; it is the evidence that legacy
  approvals verify, kept with its fixtures.
- `crates/qm-herdr` — the Herdr socket client and git worktree handling.
- `crates/qm-cli` — the `quartermaster` binary.
- `crates/qm-schedule-runner` — the `qm-schedule-runner` binary the systemd
  timers invoke.
- `docs/rust-reimplementation-plan.md` — the design and the record of the
  Go-to-Rust reimplementation, phase by phase.
- `systemd/` — the schedule timers, the Postgres service, and the store
  backup units.
- `scripts/clone-store.sh` — clones the live store into an isolated scratch
  Postgres for tests and rehearsals.

## Build and test

```sh
cargo build --release
cargo test --workspace
```

The toolchain is pinned by `mise.toml` (Rust 1.98.0). Store-backed tests run
against the scratch clone (`scripts/clone-store.sh`) and skip when it is not
available.
