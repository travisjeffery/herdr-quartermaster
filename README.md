# quartermaster

Quartermaster is a Rust task store and CLI for coding agents working in
[Herdr](https://herdr.dev) panes. It gives agent sessions three things:

- **Continuity** — a persistent task store any fresh session can pick up.
- **Coordination** — tasks, dependencies, fenced claims, and dispatch into
  isolated git worktrees and Herdr panes.
- **Independent verification** — a task closes only through an evaluation a
  different actor performs; a worker can never attest its own task.

The task text is the authority for the work. Quartermaster runs without a
resident daemon: coding-agent harnesses drive the CLI directly, and user
systemd timers trigger recurring schedules, post-close cleanup sweeps, and
store backups.

**Requirements:** Linux, PostgreSQL (16+), `git`, and Herdr.

## Day-to-day workflow

1. **Create tasks with acceptance criteria.** An operator talks to an agent,
   which files tasks with `quartermaster create` and enumerated
   `--acceptance` criteria (along with `--repo`, `--parent`, `--dep`, or
   `-l` labels).
2. **Dispatch workers.** `quartermaster dispatch <id>` claims the task with
   a monotonic fencing token, prepares or reuses its git worktree, opens a
   Herdr pane with `QUARTERMASTER_TASK=<id>` set, and delivers the task
   brief.
3. **Work and record evidence.** Session hooks inject `quartermaster prime`
   automatically. Workers record progress and evidence pointers (`PR:`,
   `RUN:`, `RAN:` lines) with `quartermaster note`.
4. **Review and close.** A different session reviews the work
   (`quartermaster review start <id>` or `quartermaster prime <id> --verify`),
   evaluates every criterion against observed evidence, and closes the task
   with `quartermaster close <id> --eval <file|->`. Criteria that cannot be
   verified route to a non-worker operator for `close --attest`.
5. **Catch up.** `quartermaster catchup` shows the residue: open task counts
   by status and holds, the needs-you queue and pending attestations, active
   review loops and dispatches, pending cleanups, recent activity, and
   recently closed tasks.

## How it is built

### Binaries

The workspace builds two Rust binaries:

- `quartermaster` (built as `quartermaster-rs` in `crates/qm-cli`,
  installed as `quartermaster`) — the CLI for task management, priming,
  dispatch, review, verification, sibling messaging, cleanup, and store
  operations.
- `qm-schedule-runner` (`crates/qm-schedule-runner`) — oneshot runner
  invoked by systemd timers to evaluate and dispatch configured schedules.

### PostgreSQL v1 store

Task and coordination state lives in the `qm` v1 schema inside a dedicated local
PostgreSQL service (`quartermaster-postgres.service`, `fsync=on`, Unix domain
socket):

- **Tasks, notes, labels, and dependencies** — flat opaque `t-<6>` task IDs,
  first-class `repo` column, `parent_id` hierarchy, append-only `task_notes`,
  `task_labels`, and `task_dependencies` (`blocks`, `related`,
  `discovered-from`).
- **Claims, holds, and leases** — atomic fenced task claims with optional
  TTL, unified scheduling holds (`hold_reason`, `hold_by`, `hold_until`),
  and step-scoped relational resource leases (`qm.leases`).
- **Event stream** — canonical append-only `qm.events` log with
  `NOTIFY qm_events`.
- **Verification and review** — `qm.close_verdicts` (referenced by closed
  tasks via schema constraint), `qm.decisions`, `qm.review_loops`, and
  `qm.review_rounds`.
- **Schedules and messaging** — `qm.schedule_runs` watermarks and
  `qm.messages` for sibling messaging.

### Prime hooks

`quartermaster prime [id]` renders a bounded, read-only brief for the active
task (defaulting to `$QUARTERMASTER_TASK`): goal, acceptance criteria,
recent notes, claim/dependency/hold state, evidence pointers, pending
sibling messages, and worker attestation-fence rules. Without a task ID and
with `QUARTERMASTER_TASK` unset, it prints a short workflow primer.

Prime runs automatically via session hooks in all three harnesses:

- **Claude Code** (`~/.claude/settings.json`): `SessionStart` and
  `PreCompact` invoke `quartermaster prime`.
- **Codex** (`~/.codex/hooks.json`): `SessionStart` (`startup|resume|clear`)
  and `PostCompact` (`manual|auto`) invoke `quartermaster prime`.
- **Antigravity (`agy`)** (`~/.gemini/config/hooks.json` via `qm-prime.sh`):
  `SessionStart` invokes `quartermaster prime` and wraps the output in an
  `injectSteps` system message.

### Dispatch and focus

`quartermaster dispatch <id>` atomically claims the task with a monotonic
fencing token, prepares or reuses a git worktree for the task's repository,
seeds `agy` folder trust when launching an `agy` worker, opens a Herdr pane
with `QUARTERMASTER_TASK=<id>` set, waits for pane readiness, delivers the
prime brief, reports display-only task metadata (`pane.report_metadata`) to
Herdr, and records the dispatch. `dispatch --attach <pane-id>` binds
an existing Herdr pane and worktree to a task claim, `dispatch --verify`
launches a pane in verification mode, `quartermaster focus <id>` jumps
to a task's recorded Herdr pane, and `quartermaster herdr sync [--dry-run]`
pushes current task status/title/repo metadata (`$qm_state`, `$qm_repo`,
`$qm_title`, `$qm_task`, `$qm_status`, `$qm_mode`) to all matching live
Herdr panes. Lifecycle updates (`status`, `hold`, `close`, `review verdict`)
and in-pane `prime` calls refresh pane metadata best-effort without failing
the primary command.

### Verification and close

Closing a task requires a recorded row in `qm.close_verdicts`:

- `quartermaster prime <id> --verify` (with optional `--skeleton`) emits the
  enumerated acceptance criteria (or a derived goal criterion when none are
  set), extracted evidence pointers (`PR:`, `RUN:`, `RAN:` from non-`VERIFY:`
  notes), criteria and context digests, and a 1:1 JSON evaluation skeleton.
- A different actor — never the worker that claimed or ran the task
  (self-review is refused) — evaluates each criterion as `passed`, `failed`,
  or `blocked` and submits `quartermaster close <id> --eval <file|->` (or
  uses `quartermaster review start|ask|verdict|status` for a multi-round
  review loop).
- All criteria `passed` closes the task with a `verified` verdict. Any
  `failed` criterion keeps the task open (`VERIFY: fail`). Flagging
  `--weak <why>` (with optional `--suggest`) keeps the task open without
  recording a failure so criteria can be tightened.
- If no criteria fail and one or more are `blocked`, passed criteria are
  credited and unverified criteria route to a non-worker coordinator or
  operator for `quartermaster close <id> --attest <file|->`. Any session
  with `QUARTERMASTER_TASK` set is fenced out of `close --attest`.
- Operators can close directly with `quartermaster close <id> --by-operator
  --reason <reason>`.

### Sibling messaging

`quartermaster msg` provides store-and-forward messaging persisted in
`qm.messages` and delivered both at startup via `quartermaster prime` and
mid-turn via harness hooks (`quartermaster msg hook`):

- **Mid-turn hook steering (`msg hook` / `msg drain`):** every outbound message
  write arms a per-task dirty flag under `$QM_STATE_DIR/inbox-dirty/<task>`.
  Harness hooks run `quartermaster msg hook --client <claude|codex|agy> --event
  <pre-tool-use|post-tool-use|pre-invocation>` and short-circuit in sub-millisecond
  time with zero Postgres traffic when no dirty flag is present (and fail open on
  any transient store error). `PostToolUse` (Claude Code, Codex) and
  `PreInvocation` (`agy`) drain pending messages into model context at the next
  tool/model boundary; messages marked `--urgent` are also intercepted by
  `PreToolUse` to deny the next tool call with the redirect text once (never
  deadlocking subsequent tool calls).
- **Idle-pane doorbell:** when a target pane is `idle`, `quartermaster msg`
  sends a one-line `herdr agent prompt` pointer without putting the payload in
  terminal paste. When a hook-steerable pane (`claude`, `codex`, `agy`) is
  `working`, terminal paste is skipped so hook steering delivers cleanly without
  colliding with half-typed input.
- Supports direct tells (`send`/`ack`), questions and interface proposals with
  mandatory defaults and lazy deadlines (`ask`/`propose`/`answer`/`settle`),
  plan-tree broadcasts (`broadcast`/`withdraw`), fenced file claims backed by
  `qm.leases` (`claim`/`release-claim`), and partial-work handoffs with
  mandatory `--proven`/`--unproven`/`--stopped` caveats (`handoff`/`pickup`).

### Post-close cleanup

After any close (`verified`, `attested`, or `operator`) commits,
`quartermaster` runs best-effort cleanup against the task's recorded
dispatch without altering the close transaction:

- Exclusive Herdr workspaces close once the worker has exited, or once an
  `idle`/`done` interactive session has been closed for longer than the
  configured grace window (`[cleanup].idle_grace`, default `1h`, overridable
  via `--idle-grace`). Actively `working`, `blocked`, and `unknown` sessions
  remain protected; shared workspaces close only the task's pane.
- Clean, merged linked git worktrees and their merged task branches are
  removed; dirty or unmerged worktrees stay in place and are recorded on the
  task.
- `quartermaster cleanup <id> [--idle-grace <dur>]` cleans or retries a closed
  task; `quartermaster cleanup --sweep [--dry-run] [--idle-grace <dur>]` scans
  closed tasks whose dispatch records still have live machinery.
- Repeated sweeps suppress duplicate `task.cleanup` events and `CLEANUP:`
  notes when the per-dispatch outcome is unchanged, and
  `quartermaster catchup` surfaces closed tasks with pending cleanups.

### Schedules and timers

Recurring work runs via user systemd timers (units in `systemd/`):

- **Five schedule timers** (`quartermaster-schedule-<name>.timer` activating
  `quartermaster-schedule@<name>.service`, which runs
  `qm-schedule-runner run <name>`):
  - `daily-distill` — daily 06:30 America/New_York
  - `daily-infra-report` — daily 23:30 America/New_York
  - `infra-pr-review` — Mon–Fri hourly (`*:00:00`) America/New_York
  - `infra-team-update` — Mondays 07:00 America/New_York
  - `resolve-linear` — Mon–Fri 09:00 America/New_York

  Each run enforces active-task deduplication, records its watermark in
  `qm.schedule_runs` and `qm.events`, optionally dispatches a Herdr worker,
  and exits.
- **Hourly cleanup sweep** (`quartermaster-cleanup-sweep.timer` activating
  `quartermaster-cleanup-sweep.service`, `OnCalendar=hourly`,
  `Persistent=true`) — runs `quartermaster cleanup --sweep` so cleanups
  deferred while an interactive session lingers finish once that session
  exits.

### Store backups and WAL archiving

`quartermaster-postgres.service` runs with `wal_level = replica`,
`wal_compression = zstd`, `archive_mode = on`, `archive_timeout = 60s`, and
`archive_command` invoking `quartermaster store wal push` for continuous WAL
archiving. Four enabled user systemd timers handle backups and verification:

- `quartermaster-pg-backup.timer` (daily 03:30) — runs
  `quartermaster store backup` for a compressed `pg_dump` logical backup
  with a row-parity manifest.
- `quartermaster-pg-restore-verify.timer` (Sun 04:15) — runs
  `quartermaster store restore-verify` to restore the latest backup into a
  throwaway cluster and verify schema and row-count parity.
- `quartermaster-pg-backup-maintain.timer` (every 6 hours at `:10`) and
  `quartermaster-pg-backup-drill.timer` (Sun 05:00) — maintain physical base
  backups, retention, and WAL pruning, and run weekly physical recovery
  drills from base backup and archived WAL.

## CLI reference

All `quartermaster` and `qm-schedule-runner` commands accept `--json` for
machine-readable output.

### Reading and inspection

| Command | Purpose |
| --- | --- |
| `quartermaster tasks [--status ...] [--repo ...] [--limit ...]` | List tasks (non-closed by default) |
| `quartermaster task <id> [--notes-limit N]` | Show detailed task state and recent notes |
| `quartermaster catchup` | Operator summary: status counts, holds, needs-you queue, pending cleanups, recent activity |
| `quartermaster schedules` | List configured schedules with `qm.schedule_runs` state |
| `quartermaster events [--after-seq N] [--entity-type ...] [--entity-id ...] [--limit N]` | Inspect the append-only `qm.events` log |
| `quartermaster verdicts <id>` | Show close verdicts, evaluation history, and pending attestation state |
| `quartermaster doctor` | Check Postgres connectivity, `qm` schema version, table counts, and config parsing |

### Task lifecycle and state

| Command | Purpose |
| --- | --- |
| `quartermaster create <title...> [options]` | Create an open `t-<6>` task (`-t`, `-p`, `-d`, `--design`, `--acceptance`, `--repo`, `--parent`, `--claimed-by`, `-l`, `--dep`, `--id`) |
| `quartermaster note <id> <text...>` | Append a note (evidence pointers `PR:`, `RUN:`, `RAN:` feed the context digest) |
| `quartermaster status <id> <status>` | Set status (`open`, `in_progress`, `blocked`, `needs_me`) |
| `quartermaster claim <id> [--ttl ...]` | Atomically claim a task with a monotonic fencing token |
| `quartermaster unclaim <id> [--fencing N]` | Release a claim (optionally guarded by fencing token) |
| `quartermaster label <add\|remove\|list>` | Manage task labels |
| `quartermaster dep <add\|remove>` | Manage dependency edges (`blocks`, `related`, `discovered-from`) |
| `quartermaster hold <set\|clear\|show\|list>` | Place, clear, or inspect scheduling holds |
| `quartermaster lease <acquire\|renew\|release\|show>` | Manage step-scoped resource leases with monotonic fencing |

### Priming, dispatch, and cleanup

| Command | Purpose |
| --- | --- |
| `quartermaster prime [id] [--verify] [--skeleton] [--notes-limit N]` | Render a task brief (or verification evaluation skeleton) |
| `quartermaster dispatch <id> [--attach <pane>] [--agent ...] [--model ...] [--verify] [--focus] [--ttl ...]` | Claim task, prepare worktree, start or attach Herdr pane, and deliver prime |
| `quartermaster focus <id>` | Focus a task's recorded Herdr pane |
| `quartermaster herdr sync [--dry-run]` | Push current task metadata (`pane.report_metadata`) to all matching live Herdr panes |
| `quartermaster herdr sort <recent\|clear>` | Sort Herdr's agent sidebar by `state_change_seq desc` (`recent`) or restore config default (`clear`) |
| `quartermaster cleanup [id] [--sweep] [--dry-run] [--repo ...] [--limit N] [--idle-grace <dur>]` | Tear down Herdr panes/workspaces (after 1h grace for idle/done panes) and merged worktrees/branches for closed tasks |

### Verification, review, and sibling messaging

| Command | Purpose |
| --- | --- |
| `quartermaster close <id> [--eval <file\|->] [--attest <file\|->] [--by-operator -r ...] [--weak ...]` | Close via evaluation, attestation, or operator override, or flag weak criteria |
| `quartermaster review <start\|ask\|verdict\|status>` | Run an independent review loop and route reviewer verdicts |
| `quartermaster msg <send\|ask\|propose\|answer\|ack\|broadcast\|withdraw\|claim\|release-claim\|handoff\|pickup\|show\|list\|settle\|drain\|hook>` | Store-and-forward sibling messaging, broadcasts, file claims, partial handoffs, and mid-turn hook steering |

### Store and schedule runner

| Command | Purpose |
| --- | --- |
| `quartermaster init` | Initialize or migrate the target database to the `qm` v1 schema |
| `quartermaster store <backup\|restore-verify\|wal push>` | Logical backups, throwaway restore verification, and continuous WAL archiving |
| `quartermaster import --from-db <db>` | Read-only import from an external Postgres database into an empty `qm` v1 store |
| `qm-schedule-runner <run <name>\|list>` | Evaluate and run one named schedule once, or list schedule run state |

## Configuration

Quartermaster reads `~/.config/quartermaster/config.toml` (override with
`QM_CONFIG`) for repository paths (`[repos]`), profile rules
(`[profiles]`), Postgres store paths (`[store]`), worktree root
(`[worktrees]`), agent CLI options (`[agents.*]`), role definitions
(`[roles.*]`), and schedule definitions (`[schedules.*]`). Run
`quartermaster doctor` to verify connectivity, schema version, and config
parsing.

## Layout

- `crates/qm-core` — domain types, config parsing, criteria enumeration,
  close evaluation, cleanup planning, and message logic (no I/O).
- `crates/qm-store` — PostgreSQL `qm` v1 schema migrations, reads,
  transactional writes, and store importer.
- `crates/qm-herdr` — Herdr socket client, git worktree management, and
  `agy` workspace trust seeding.
- `crates/qm-cli` — the `quartermaster-rs` binary (installed as
  `quartermaster`).
- `crates/qm-schedule-runner` — the `qm-schedule-runner` oneshot binary.
- `crates/qm-compat` — canonical JSON digest normalization and fixtures.
- `systemd/` — user systemd units for PostgreSQL, backups, the five
  schedules, and the hourly cleanup sweep.
- `scripts/` — `clone-store.sh` (creates an isolated scratch Postgres clone
  for store-backed tests) and `gen-store-snapshot.sh`.

## Build and test

```sh
cargo build --release
cargo fmt --all -- --check
cargo clippy --workspace --all-targets -- -D warnings
cargo test --workspace
```

The toolchain is pinned by `mise.toml` (Rust 1.98.0). Store-backed tests run
against the scratch clone (`scripts/clone-store.sh`) and skip when it is not
available.
