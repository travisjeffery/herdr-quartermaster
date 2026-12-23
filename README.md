# quartermaster

Quartermaster is a task store and CLI for running coding agents in
[Herdr](https://herdr.dev) panes. It is a single Rust workspace (the Go tree
was removed after cutover): there is no resident coordinator, desk, ticker,
executor, tap, pi-rpc, MCP server, quota router, or memory retrieval. The
harnesses (Claude Code, Codex, Antigravity) drive; Quartermaster provides
the store, the verbs, and the verification rules they work against.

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
- **Post-close cleanup.** After any close (`verified`, `attested`, or
  `operator`) commits, the CLI runs best-effort cleanup against the task's
  recorded dispatch without altering the close transaction or adding a Herdr
  dependency to `qm-store`. Exclusive Herdr workspaces close only when no
  live worker is attached (shared workspaces close only the task's pane),
  clean merged linked worktrees and their merged task branches are removed,
  and dirty or unmerged worktrees are preserved in place and recorded on the
  task. `quartermaster cleanup <id>` retries or cleans an already-closed
  task, and `quartermaster cleanup --sweep [--dry-run]` lists or cleans
  closed tasks whose dispatch records still have live machinery. An hourly
  systemd timer (`systemd/quartermaster-cleanup-sweep.{timer,service}`)
  re-runs `quartermaster cleanup --sweep` so cleanups deferred while an
  interactive worker session lingers finish automatically once that session
  exits, suppressing duplicate `task.cleanup` events and `CLEANUP:` notes
  when an outcome is unchanged, while `quartermaster catchup` surfaces
  closed tasks with pending cleanups.
- **Schedules without a daemon.** Five standing schedules run as systemd
  timers invoking `qm-schedule-runner` (units under `systemd/`); the
  legacy `quartermaster-digest` units remain disabled and untouched.
- **Sibling messaging.** Store-and-forward messages between tasks, delivered
  by prime; a Herdr prompt is only a doorbell, never the payload.
- **Store backups and WAL archiving.** Logical backups (`quartermaster store
  backup`), throwaway restore verification (`quartermaster store
  restore-verify`), and continuous WAL archiving (`quartermaster store wal
  push`) are ported to Rust. Physical base-backup maintenance
  (`backup-maintain`) and the Sunday physical restore drill (`backup-drill`)
  still run from the prebuilt Go binary kept on disk; porting those two is
  the remaining follow-up.

Durable lessons live in the harnesses' own standing files (CLAUDE.md,
AGENTS.md), which they read on their own — not in a Quartermaster-side pool.
The legacy lesson pool is kept as a historical export at
`docs/legacy-lessons-export.md`.

## Post-cutover status

- **Legacy archive and fallback.** The legacy Go-era database is retained
  untouched as the archive of record (holding the pre-cutover tables the
  one-time import does not carry); deleting it is a separate decision, never
  part of the cutover. The prebuilt Go binary remains on disk as a fallback
  for one schedule cycle plus one review cycle, and continues to run
  `backup-maintain` and the Sunday restore drill until those two verbs are
  ported.
- **Not yet built.** The board TUI is in scope as post-cutover work and is
  not built yet. Autoresearch, council, and rollout workflows are undecided
  and not built.

## Layout

- `crates/qm-core` — shared types and pure logic (criteria enumeration,
  close evaluation, ids, messages). No I/O.
- `crates/qm-store` — the Postgres store: migrations, the one-time legacy
  importer, reads and writes.
- `crates/qm-compat` — the archived compatibility surface for Go-era plan
  digests. Nothing depends on it at runtime; it is the evidence that legacy
  approvals verify, kept with its fixtures.
- `crates/qm-herdr` — the Herdr socket client and git worktree handling.
- `crates/qm-cli` — the `quartermaster-rs` binary (installed as `quartermaster`).
- `crates/qm-schedule-runner` — the `qm-schedule-runner` binary the systemd
  timers invoke.
- `docs/rust-reimplementation-plan.md` — the design and the record of the
  Go-to-Rust reimplementation, phase by phase.
- `systemd/` — the five schedule timers and template service, the hourly
  post-close cleanup sweep timer and service, the Postgres service, the
  store backup units, and the disabled digest units.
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
