# Dedicated Postgres Store: Unifying Tasks and Quartermaster State

> **Superseded in part (2026-12-16):** migration 11 removed the wait-authority
> layer this RFC describes: the `qm_authority` role, the `qm_auth` schema,
> row-level security, the task close guard, the restore/reopen barrier and the
> authority witness. The store is now plain `qm_core` tables; see
> [docs/configuration.md](../configuration.md) and
> [docs/store-live-restore.md](../store-live-restore.md).
>
> **Retired (2026-12-18):** the `authoritative_v2` authority mode itself is
> gone. `[authority] mode = "authoritative_v2"` fails config loading, and
> `internal/waitauthority` and `internal/waitconsumer` were deleted; the
> protocol error catalog and the fixed close refusals that outlived them live
> in `internal/protocol`. Sections 3.3, 3.5's close guard, D3's separate-UID
> custody, D7 and PR 5 describe that retired layer and are kept as history.

Status: **accepted** (2026-12-09), not yet implemented. All decisions
([D1–D9](#61-decisions-accepted-2026-12-09)) are **Accepted (2026-12-09)** with
Option 1 recommended defaults. This document changes no code, dependencies,
live databases, or host services.

## Summary

Quartermaster's durable state is currently split across three incompatible
persistence layers:

1. An external **Dolt** task database owned by `bd` (accessed through CLI
   subprocesses in `tasks.go`, a 715-line hand-rolled MySQL protocol 41 read
   client in `beads_mysql.go` + `beads_dolt.go`, and a stamp-invalidated JSON
   file cache in `beads_cache.go`).
2. A **single-authority JSON aggregate** (`internal/waitauthority/`) bolted
   onto external `bd` tables via `beads_authority.go` (`wait_authority_state`,
   `wait_authority_commits`, `wait_authority_close_guard`, and two MySQL
   `BEFORE INSERT`/`BEFORE UPDATE` triggers on `issues`).
3. Roughly **30 independent state-dir JSON and JSONL stores** under
   `~/.local/state/quartermaster/` (`state.json`, `verify-state.json`,
   `autonomy.json`, `inbox/`, `outbox/`, `outbox-ledger.json`,
   `events/log.jsonl`, `journal.jsonl`, `delegations/`, `jobs/`, `plans/`,
   `workflows/`, `review-loops/`, `councils/`, `distill/proposals.json`,
   `friction.jsonl`, `cards/`, `messages/`, `signals/`, `leases/`,
   `watches/watches.json`, `timers/`, `schedules.json`, `snooze.json`,
   `source-health.json`, `tap/used.json`, `keys/`, `desk/`, `notify/`,
   `desktop/`, `board.json`, `coordinator/exec/decisions/`), serialized by
   over 20 separate `syscall.Flock` lock files.

An earlier design (`docs/design/coordinator-api.md`) noted that Postgres was
the runner-up on transactional semantics and would flip to the preferred store
once Quartermaster operated its **own** dedicated `fsync=on` instance with
automated backups rather than sharing any foreign `fsync=off` server. Since
then, Quartermaster has grown authoritative wait governance
(`internal/waitauthority/`), sequenced event cursors (`eventlog.go`),
delegations (`delegations.go`), review loops (`reviewloop.go`), distillation
(`distill.go`), friction telemetry (`friction.go`), and remote worker-host
support (`docs/design/worker-hosts.md`, `bdproxy.go`), making the split-brain
tax structural.

This RFC specifies:

1. The exact current persistence split and the failure modes unification
   eliminates (Section 1).
2. Operating a dedicated `systemd --user` `fsync=on` PostgreSQL instance with
   Unix domain sockets, optional Tailnet mTLS, automated `pg_dump` backups,
   and periodic restore verification (Section 2).
3. A unified relational schema (`qm_core`, `qm_auth`, `qm_views`), native
   PostgreSQL roles/constraints/RLS replacing fragile triggers on external `bd`
   tables, and transactional outbox + `LISTEN/NOTIFY` wakeups paired with
   durable sequence cursors (Section 3).
4. A staged CLI, `Store` interface, `bd` compatibility shim, verified
   one-shot importer, explicit rollback, and legacy retirement plan
   (Section 4).
5. A least-privilege `qm_readonly` role and secret-safe curated views for
   agent telemetry and history queries (Section 5).
6. Accepted design decisions (`D1`–`D9`, all accepted with Option 1 defaults)
   and a dependency-ordered sequence of small, file-disjoint implementation PR
   slices (Section 6).

---

## 1. Current split-brain persistence & problem statement

### 1.1 Grounded inventory: what actually exists in the codebase

First, one concrete codebase clarification: **Quartermaster does not use
SQLite today.** `go.mod` carries only four modules (`github.com/BurntSushi/toml`,
`github.com/rivo/uniseg`, `golang.org/x/term`, `golang.org/x/sys`) and zero SQL
drivers. Earlier designs (`docs/design/coordinator-api.md`,
`docs/design/execution-plan.md`) mentioned SQLite only as a hypothetical future
index. Today's persistence is actually split across three layers:

```text
┌────────────────────────────────────────────────────────────────────────────┐
│ Layer A: External Dolt DB (owned by `bd`, under BEADS_DIR / .beads/)      │
│   Writes: exec.Command("bd", ...) in tasks.go + invalidateTasksCache()    │
│   Reads:  beads_dolt.go -> beads_mysql.go (715 LOC custom MySQL 4.1 wire) │
│           fallback -> beads_cache.go (last-touched + noms manifest stamp) │
│           remote   -> scripts/bd-shim -> SSH -> bdproxy.go (40-cmd list)  │
├────────────────────────────────────────────────────────────────────────────┤
│ Layer B: Wait Authority (internal/waitauthority/ + beads_authority.go)    │
│   MemoryStore (tests) | DoltAuthorityStore (server-mode Dolt ONLY)        │
│   Persists entire installation StateSnapshot as one LONGTEXT state_json   │
│   Bolts BEFORE UPDATE / BEFORE INSERT close-guard triggers onto bd's      │
│   `issues` table, gated by mutable `wait_authority_close_guard` rows      │
├────────────────────────────────────────────────────────────────────────────┤
│ Layer C: ~30 state-dir JSON/JSONL stores (~/.local/state/quartermaster/)  │
│   Serialized by 20+ independent syscall.Flock lock files, O_APPEND logs,  │
│   directory-per-item scans, and unlocked atomic-rename JSON blobs         │
└────────────────────────────────────────────────────────────────────────────┘
```

| Domain | Current storage location | Owning code & key symbols | Concurrency / invalidation | Primary pain points |
|---|---|---|---|---|
| Tasks, labels, deps, memories | `.beads/` Dolt DB (`issues`, `labels`, `dependencies`, `ready_issues`, `config`) | `tasks.go` (`Tasks`), `beads_dolt.go` (`doltQueryList/Ready/Show/Recall`), `beads_mysql.go` (`dialMySQL`, `sqlQuote`), `beads_cache.go` (`tasksCacheStamp`, `readEmbeddedDoltManifest`), `boarddata.go` (`board.json`) | Embedded file lock or server TCP; `last-touched` + `noms/manifest` cache stamp; 60s `readyCacheMaxAge` | Writes fork `bd`; reads open new MySQL conn per call with string-quoted SQL; notes are one un-timestamped `TEXT` column; silent CLI fallback masks SQL drift |
| Remote task access | SSH forced command + `bd-proxy.log` | `bdproxy.go` (`bdProxy`, `planBD`, `splitCommand`, `bdProxyCommands`, `bdProxyDenied`), `scripts/bd-shim` | SSH ControlMaster per remote host | Custom shell parser and 40-subcommand allowlist required because Dolt has no per-worker least-privilege role over the network |
| Wait authority (V2-Auth) | Dolt tables `wait_authority_state`, `wait_authority_commits`, `wait_authority_close_guard` + 2 triggers on `issues` | `internal/waitauthority/store.go` (`StateSnapshot`, `StorageBackend`, `StoreTx`), `beads_authority.go` (`DoltAuthorityStore`, `DoltAuthoritySchemaStatements`) | `txMu` + MySQL `GET_LOCK("wa:<sha256>")` + `SELECT ... FOR UPDATE` + `commit_pos` CAS | Monolithic `LONGTEXT state_json` rewrite per tx; triggers bolted onto `bd`-owned `issues` under shared `root` creds; embedded Dolt fails closed (`503 unsupported_authority`) |
| Sequenced protocol events & cursors | `<state>/events/{log.jsonl,seg-*.jsonl,meta.json,lock,cursor.key}` | `eventlog.go` (`eventLogMeta`, `withEventLogWriteLock`, `waitEventLog`, `waitEventLogScoped`, `cur1.*`) | In-process `RWMutex` + cross-process `flock`; `eventLogWaitPollInterval = 15ms` busy poll | Cross-process waiters poll every 15ms because `eventLogWakeChans` is in-process only; 4 MiB file rotation + manual archive pruning |
| Delegations & async jobs | `<state>/delegations/<id>/{spec.json,events.jsonl,lock}`, `delegations/keys/`; `<state>/jobs/<id>/{job.json,events.jsonl}`, `jobs/{keys,claims,holds}/` | `delegations.go` (`DelegationSpec`, `DelegationEvent`), `job.go` (`JobSpec`, `JobRequest`), `workrun.go`, `worksubmit.go`, `qmp.go` (`keys/<family>/`), `tapapi.go` (`keys/t3/`) | Store-level + per-run `flock`s + atomic directory staging | Four separate idempotency-key directory layouts (`keys/`, `keys/t3/`, `delegations/keys/`, `jobs/keys/`); list queries scan directories and replay every `events.jsonl` |
| Ticker snapshots, verify & autonomy | `<state>/{state.json,ticker-heartbeat.json,verify-state.json,autonomy.json,autonomy-off,source-health.json,snooze.json,schedules.json}` | `ticker.go` (`TickerState`), `state.go` (`Snapshot`), `verify.go` (`VerifyMark`, `VerifyRepo`), `autonomy.go` (`autonomyState`), `degraded_sources.go`, `snooze.go`, `schedule.go` | Mixed: `source-health.lock`, `snooze.lock`, `schedules.lock`; **`saveAutonomy` has no lock** | Whole-blob JSON rewrites; `autonomy.go` explicitly documents a lost-write race between ticker lease expiry and operator level changes |
| Inbox, desk & outbox delivery | `<state>/inbox/*.json`, `<state>/desk/{events/*.json,escalations.json,cursor.json}`, `<state>/outbox/<host>/<agent>.md`, `<state>/outbox-ledger.json` | `ticker.go` (`writeEvent`, `readInbox`), `deskevents.go` (`DeskEvent`), `dispatch.go` (`outboxDir`, `deliverOutbox`), `outbox_ledger.go` (`OutboxLedger`) | Directory-per-file + `desk/cursor.lock` + `outbox-ledger.lock` | No transactional coupling between emitting a task state change, enqueueing an inbox/desk event, and updating delivery cursors |
| Review loops, councils & workflows | `<state>/review-loops/<task>.json`, `<state>/councils/`, `<state>/plans/<digest>/`, `<state>/workflows/<id>/`, `<state>/cards/<task>/` | `reviewloop.go` (`ReviewLoopState`), `council.go`, `plan.go`, `executor.go`, `workflow.go`, `cards.go` (`QuestionCard`) | Per-task non-blocking `flock`s (`run/locks/review-<id>.lock`, etc.) | State duplicated across JSON files, task notes (`REVIEW REQUEST`/`REVIEW VERDICT`), and `journal.jsonl` with no atomic commit across them |
| Signals, leases, messages, watches, timers | `<state>/signals/<task>/<name>.jsonl`, `<state>/leases/<hash>/{lease.json,events.jsonl,fence,lock}`, `<state>/messages/<id>/`, `<state>/watches/watches.json`, `<state>/timers/<id>.json` | `signals.go`, `leases.go`, `messages.go`, `watch.go`, `timer.go` | Independent `flock` per subsystem; `leases/<hash>/fence` text file counter | Fencing tokens, TTL expiries, and wake watches rely on ticker polling + separate file locks instead of relational indexes and atomic transitions |
| Audit journal, distill & friction | `<state>/journal.jsonl`, `<state>/distill/proposals.json`, `<state>/friction.jsonl` | `journal.go` (`appendJournal`, `readJournal`), `distill.go` (`DistillStore`), `friction.go` (`FrictionRecord`, `sanitizeFrictionText`) | `O_APPEND` (journal/friction); `distill` flock | `readJournal` scans the entire unindexed `journal.jsonl` on every check/distill pass; `distill/proposals.json` rewrites all proposals atomically |
| Notification & tap replay state | `<state>/tap/used.json`, `<state>/notify/`, `<state>/desktop/notifications.json`, `<state>/inbox-runner.json`, `<state>/digest-state.json`, `<state>/coordinator/exec/decisions/` | `tap.go` (`consumeTapNonce`), `notify.go`, `desktop.go`, `inboxrunner.go`, `digest.go`, `layer2decisions.go` | Separate `lease`/lock files per directory | Replay protection (`tap/used.json`) sits next to HMAC secret (`tap/secret`) and cannot participate in the same transaction as the decision answer |

### 1.2 Why unifying in one ACID Postgres database solves these failure modes

1. **Eliminates cross-store split-brain.** Today, transitioning a task to
   `needs_me` (`tasks.go`), writing its `QuestionCard` (`cards.go`), recording
   an inbox/desk event (`ticker.go`, `deskevents.go`), advancing a delegation
   or review loop (`delegations.go`, `reviewloop.go`), emitting a `qmp/1`
   event (`eventlog.go`), and appending an audit entry (`journal.go`) touch up
   to six separate files and two storage engines with zero atomicity. A crash,
   timeout, or concurrent writer between any two steps leaves divergent state.
   In Postgres, the task transition, structured note, authority proof, event
   log row, inbox/desk entry, and audit entry commit or roll back in **one
   ACID transaction**.
2. **Replaces fragile triggers on external `bd` tables with native schema ownership and roles.**
   `beads_authority.go` currently installs `trg_wait_authority_guard_close` and
   `trg_wait_authority_guard_insert_closed` onto `bd`'s external `issues` table
   and toggles a temporary row in `wait_authority_close_guard` inside each
   close transaction. Because `bd` and Quartermaster both connect as Dolt's
   `root` user (`beads_dolt.go`), any external `bd` schema migration or direct
   SQL caller can drop or bypass those triggers or write
   `wait_authority_close_guard` directly. Owning the Postgres schema lets
   Quartermaster enforce the close invariant with **PostgreSQL role
   separation, `FORCE ROW LEVEL SECURITY`, `CHECK` constraints, and
   `qm_owner`-owned guards** that `qm_worker` cannot drop or spoof.
3. **Retires 2,482 lines of Dolt-bridge, wire-protocol, cache, and proxy glue.**
   `beads_mysql.go` (715 LOC), `beads_dolt.go` (609 LOC), `beads_cache.go`
   (309 LOC), `beads_authority.go` (567 LOC), and `bdproxy.go` (282 LOC) exist
   solely to work around embedded Dolt lock contention, missing `last-touched`
   bumps on `bd label`/`bd remember`, per-query unpooled MySQL connections,
   and lack of least-privilege network roles. A pooled Postgres client (`pgxpool`)
   gives sub-millisecond indexed reads and writes with zero filesystem cache
   invalidation (`beads-cache/`, `board.json`, `readyCacheMaxAge`).
4. **Replaces 20+ ad-hoc `flock`s and 15ms polling loops with row-level locks and `LISTEN/NOTIFY`.**
   Atomic `SELECT ... FOR UPDATE`, `UNIQUE` constraints (e.g., review-loop
   `(task_id, head_sha)`, `child_instance_id`, idempotency keys, one-time
   nonces), and `BIGINT GENERATED ALWAYS AS IDENTITY` sequence assignment
   eliminate file-lock ordering hazards, `saveAutonomy` lost writes, and
   `eventlog.go`'s `15ms` cross-process sleep loop (`eventLogWaitPollInterval`).
5. **Unlocks safe, indexed telemetry and history queries.** Instead of scanning
   whole `journal.jsonl` / `friction.jsonl` files or adding one-off Go CLI
   flags for every historical question, operators and agents can query curated,
   secret-safe read-only SQL views via a bounded `qm_readonly` role.

### 1.3 What intentionally stays on local disk

Postgres unifies **durable logical state**, not host-local OS runtime
artifacts. The following stay on local disk:

- **Unix domain sockets & IPC endpoints:** `run/executor.sock`,
  `run/tasks/<id>.sock`, `rpc/`, worker control sockets, and the Postgres
  socket itself.
- **Process-liveness artifacts & local daemon logs:** `ticker.pid`,
  `ticker.log`, `ticker.socket`, single-instance supervisor locks tied to a
  host PID/FD.
- **Git worktrees, role workspaces, and CLI shims:** worker worktrees,
  `roles/<id>/`, `shims/`.
- **Local cryptographic key material (Decision D9):** `tap/secret` (HMAC key)
  and `events/cursor.key` (AES-256-GCM cursor key) remain `0600` local files
  outside PGDATA so that `pg_dump` backups never contain live signing or
  cursor-decryption keys.

---

## 2. Dedicated `systemd --user` Postgres operations

### 2.1 Hard durability rule: never share a foreign `fsync=off` instance

Quartermaster must **only** connect to a dedicated PostgreSQL cluster
initialized and operated for Quartermaster itself. It must **never** share a
foreign test, container, or application database instance (for example, local
dev instances commonly started with `fsync=off` under another UID, as noted in
`docs/design/coordinator-api.md`).

On startup and in `quartermaster store doctor`, Quartermaster enforces a
**fail-closed durability preflight**:

```sql
SELECT current_setting('fsync')              AS fsync,
       current_setting('synchronous_commit') AS synchronous_commit,
       current_setting('full_page_writes')   AS full_page_writes,
       current_setting('data_checksums')     AS data_checksums,
       current_setting('server_version_num') AS server_version_num;
```

- `fsync` MUST be `on`, `synchronous_commit` MUST be `on` (or `remote_apply` /
  `remote_write`), `full_page_writes` MUST be `on`, and `server_version_num`
  MUST be `>= 160000` (PostgreSQL 16+; recommended 17 or 18).
- If any durability check fails — or if the database lacks Quartermaster's
  `qm_core.store_identity` marker row matching the configured installation —
  Quartermaster refuses to start (`fail closed`) rather than writing to a
  foreign or semi-durable database.

### 2.2 Directory layout & `0700`/`0600` permissions

Durable primary data lives under `XDG_DATA_HOME` (`~/.local/share/quartermaster/pg/`),
configuration and TLS material under `XDG_CONFIG_HOME` (`~/.config/quartermaster/pg/`),
and ephemeral Unix sockets under `XDG_RUNTIME_DIR` (`%t/qm-pg`, keeping socket
paths well below the 103-byte `maxSocketPath` limit documented in `executor.go`):

| Path | Mode | Purpose |
|---|---|---|
| `~/.local/share/quartermaster/pg/pg17/` | `0700` | Versioned `PGDATA` initialized via `initdb --data-checksums --encoding=UTF8 --locale=C.UTF-8` |
| `~/.local/share/quartermaster/pg/backups/` | `0700` (`0600` files) | Custom-format compressed `pg_dump` archives + `.sha256` manifests |
| `~/.config/quartermaster/pg/postgresql.conf` | `0600` | Explicit Quartermaster-managed server config (included via `-c config_file=...`) |
| `~/.config/quartermaster/pg/pg_hba.conf` | `0600` | Host-based authentication rules |
| `~/.config/quartermaster/pg/pg_ident.conf` | `0600` | OS-user / TLS-CN to PostgreSQL role mappings |
| `~/.config/quartermaster/pg/certs/` | `0700` (`0600` keys) | Optional Tailnet TLS server cert/key + client CA + CRL (only when remote worker hosts enabled) |
| `$XDG_RUNTIME_DIR/qm-pg/` (`%t/qm-pg`) | `0700` | Local Unix socket directory (`.s.PGSQL.5432`) |

*macOS parity:* Following `launchd/com.travisjeffery.quartermaster.*.plist.tmpl`
and `config.go` conventions, macOS installations use
`~/Library/Application Support/quartermaster/pg/` for data/backups,
`~/.config/quartermaster/pg/` for config, `/tmp/qm-pg-<uid>/` (`0700`) for
short Unix socket paths, and a companion `launchd` plist.

### 2.3 `systemd --user` service unit & graceful shutdown

PostgreSQL interprets POSIX signals specifically:
- `SIGTERM` triggers **Smart Shutdown** (refuses new connections, waits
  indefinitely for all open connections to disconnect — which **hangs** while
  `LISTEN/NOTIFY` clients are connected until `TimeoutStopSec` sends
  `SIGKILL`, forcing crash recovery on next start).
- `SIGINT` triggers **Fast Shutdown** (refuses new connections, cleanly rolls
  back in-flight transactions, disconnects idle and `LISTEN` sessions, writes a
  clean shutdown checkpoint, and exits `0`).

Therefore `systemd/quartermaster-postgres.service` MUST set
`KillSignal=SIGINT`:

```ini
# systemd/quartermaster-postgres.service
[Unit]
Description=quartermaster: dedicated PostgreSQL store (fsync=on)
Documentation=https://github.com/travisjeffery/herdr-quartermaster/blob/main/docs/design/postgres-store-rfc.md
StartLimitIntervalSec=300
StartLimitBurst=5

[Service]
Type=simple
RuntimeDirectory=qm-pg
RuntimeDirectoryMode=0700
Environment=PGDATA=%h/.local/share/quartermaster/pg/pg17
ExecStart=/usr/bin/postgres \
  -D %h/.local/share/quartermaster/pg/pg17 \
  -c config_file=%h/.config/quartermaster/pg/postgresql.conf \
  -c hba_file=%h/.config/quartermaster/pg/pg_hba.conf \
  -c ident_file=%h/.config/quartermaster/pg/pg_ident.conf \
  -c unix_socket_directories=%t/qm-pg
ExecReload=/bin/kill -HUP $MAINPID
# SIGINT = PostgreSQL Fast Shutdown (disconnects LISTEN clients cleanly and checkpoints).
# Never use SIGTERM (Smart Shutdown), which waits forever for active LISTEN sessions.
KillSignal=SIGINT
KillMode=mixed
TimeoutStartSec=30s
TimeoutStopSec=30s
Restart=on-failure
RestartSec=3s

[Install]
WantedBy=default.target
```

Notes:
- On distributions that place `postgres` under `/usr/lib/postgresql/<ver>/bin/postgres`
  (Debian/Ubuntu) rather than `/usr/bin/postgres` (Arch/Fedora), `quartermaster store install`
  resolves the exact `postgres` binary path in a systemd drop-in, mirroring how
  `quartermaster executor install` writes drop-ins for `systemd/quartermaster-executor.service`.
- If the host Postgres binary is compiled with `--with-systemd`, `Type=notify`
  may be used; `Type=simple` with `pg_isready -h %t/qm-pg` readiness probing
  works portably across all builds.
- Dependent user units (`quartermaster-executor.service`,
  `quartermaster-headless.service`, `quartermaster-digest.service`) gain
  `After=quartermaster-postgres.service` and `Wants=quartermaster-postgres.service`
  in their drop-ins when Postgres is enabled, and long-lived clients (`ticker`,
  `executor`, `board`, `tap` listener) handle transient restarts via `pgxpool`
  reconnection + re-`LISTEN` + cursor catch-up.

### 2.4 Transport & authentication: local Unix socket + optional Tailnet mTLS

**Default (local-only):**
- `listen_addresses = ''` — zero TCP ports opened.
- `unix_socket_directories = '%t/qm-pg'`, `unix_socket_permissions = 0700`.
- `pg_hba.conf`:
  ```text
  # Local Unix socket via kernel SO_PEERCRED mapped through pg_ident.conf
  local   quartermaster   all   peer map=qm_local
  ```
- **Single-UID vs separate-UID security boundary (honest posture):**
  - Under a standard single-user desktop `systemd --user` unit, all local
    processes share the operator's Linux UID. `pg_ident.conf` maps that OS UID
    to `qm_authority`, `qm_app`, `qm_worker`, and `qm_readonly`. That gives
    **strong accidental-write isolation and least-privilege defaults** (a
    worker connecting as `qm_worker` or a query tool connecting as
    `qm_readonly` is blocked by PostgreSQL roles/RLS), *not* adversarial
    containment against a same-UID process that chooses to specify
    `user=qm_authority`.
  - When strict adversarial custody separation is enabled
    (`[authority] mode = "authoritative_v2"` with `configured_operator_uid` /
    `worker_uids` as defined in `config.go` `WaitAuthorityConfig`), Postgres
    runs under a dedicated local OS service UID (or enforces per-role
    `scram-sha-256` / mTLS client certificates whose credentials live in
    operator/executor-only `0600` paths unreadable by worker UIDs), binding
    `qm_authority` strictly to the authority service UID and `qm_worker` to
    worker UIDs. This aligns cleanly with `internal/waitauthority/`'s existing
    single-UID vs separate-UID custody model.

**Optional remote worker hosts (off by default):**
- Mirrors `[tap]` (`tap.go`) and `docs/design/worker-hosts.md`:
  - `listen_addresses = '<tailscale-ipv4>,<tailscale-ipv6>'` — **never**
    `0.0.0.0` or `*`.
  - `ssl = on`, `ssl_min_protocol_version = 'TLSv1.3'`,
    `ssl_ca_file = 'certs/worker-ca.crt'`, `ssl_crl_file = 'certs/worker-ca.crl'`.
  - `pg_hba.conf` allows **only** `hostssl` from Tailnet CGNAT ranges
    (`100.64.0.0/10` and `fd7a:115c:a1e0::/48`) with mutual TLS:
    ```text
    # Remote worker hosts: Tailnet + TLS 1.3 + client cert CN mapped to qm_worker
    hostssl quartermaster qm_worker 100.64.0.0/10        cert clientcert=verify-full map=qm_hosts
    hostssl quartermaster qm_worker fd7a:115c:a1e0::/48  cert clientcert=verify-full map=qm_hosts
    # Explicitly reject all other TCP connections
    host    all           all       0.0.0.0/0            reject
    host    all           all       ::/0                 reject
    ```
  - Each remote worker host receives a unique client certificate
    (`CN=qm-host-<name>`) mounted read-only under `/run/qm-secrets/` (same
    pattern as `docs/design/worker-hosts.md` §9). Revoking one compromised host
    requires only removing its `pg_ident.conf` line / adding its cert to the
    CRL and sending `SIGHUP` (`ExecReload`), without touching other hosts.
  - Remote hosts can **only** connect as `qm_worker` (or `qm_readonly`), never
    `qm_authority` or `qm_owner`.

### 2.5 WAL, checkpoint, memory & autovacuum hygiene

Target footprint on a developer workstation is **~40–100 MiB RSS** at rest with
low disk write amplification and full crash safety:

```ini
# ~/.config/quartermaster/pg/postgresql.conf (key settings)
listen_addresses = ''
port = 5432
max_connections = 64

# Durability (non-negotiable; verified fail-closed at startup)
fsync = on
synchronous_commit = on
full_page_writes = on
wal_level = replica
wal_compression = zstd

# Checkpoints & WAL sizing (smooth desktop I/O)
checkpoint_timeout = 10min
checkpoint_completion_target = 0.9
max_wal_size = 1GB
min_wal_size = 256MB

# Memory (modest workstation budget)
shared_buffers = 256MB
work_mem = 8MB
maintenance_work_mem = 64MB
effective_cache_size = 1GB

# Autovacuum (keep hot snapshot/outbox/event tables bloat-free)
autovacuum = on
autovacuum_naptime = 30s
autovacuum_vacuum_scale_factor = 0.1
autovacuum_analyze_scale_factor = 0.05

# Observability & safety
log_min_duration_statement = 250ms
log_checkpoints = on
log_lock_waits = on
deadlock_timeout = 1s
idle_in_transaction_session_timeout = 60s
```

High-update tables (`qm_core.ticker_snapshots`, `qm_core.outbox_ledger_entries`,
`qm_core.source_health`) are created with `WITH (fillfactor = 80)` to maximize
HOT (Heap-Only Tuple) updates and reduce index churn.

### 2.6 Automated `pg_dump` backups & periodic restore verification

A backup that is never restored is an untested assumption. Quartermaster ships
two companion `systemd --user` timers:

1. **Automated backups (`quartermaster-pg-backup.timer` + `.service`):**
   - Runs daily (`OnCalendar=*-*-* 03:30:00`, `Persistent=true`) and on demand
     before any schema migration or major upgrade (`quartermaster store backup`).
   - Executes:
     ```sh
     pg_dump -h "$XDG_RUNTIME_DIR/qm-pg" -U qm_backup \
       --format=custom --compress=zstd --lock-wait-timeout=15000 \
       --file="$BACKUP_DIR/.quartermaster-${TS}.dump.tmp" quartermaster
     ```
   - `fsync`s the `.tmp` archive, sets `0600`, atomically renames to
     `quartermaster-<RFC3339>.dump`, writes a companion `.sha256` manifest,
     and prunes to **7 daily + 4 weekly + last 3 pre-migration** archives.
   - Records backup timestamp, size, and SHA-256 in `qm_core.source_health`
     (`source = 'pg_backup'`) so missed or failed backups fail loud in
     `quartermaster context` (reusing `degraded_sources.go`).

2. **Periodic restore verification (`quartermaster-pg-restore-verify.timer` + `.service`):**
   - Runs weekly (`OnCalendar=Sun 04:15:00`, `Persistent=true`) and on demand
     (`quartermaster store restore-verify`).
   - Verifies the latest backup archive's `.sha256` digest, initializes a
     throwaway Postgres instance in `mktemp -d` listening only on a private
     temporary Unix socket (never touching live PGDATA), runs
     `pg_restore --exit-on-error --single-transaction`, and asserts:
     - `qm_core.schema_migrations` version matches live head.
     - All foreign keys and `CHECK` constraints validate (`0` violations).
     - `qm_auth.commits` hash chain (`prev_state_root` → `new_state_root`) is
       gap-free and matches `qm_auth.installations.commit_pos`.
     - `qm_views.*` views execute cleanly under `qm_readonly`.
   - Stops and removes the temporary directory cleanly, updating
     `source_health` (`source = 'pg_restore_verify'`). Any failure emits a high-
     visibility degraded-source warning and inbox/desktop alert.

### 2.7 Major-version upgrades

Because PGDATA is version-prefixed (`pg17/`, `pg18/`), upgrading from PG 17 to
PG 18 is non-destructive and reversible:

1. `quartermaster store backup --tag pre-pg18` (and confirm `restore-verify`).
2. Stop Quartermaster daemons and `quartermaster-postgres.service`.
3. Initialize `~/.local/share/quartermaster/pg/pg18/` with `--data-checksums`.
4. Run either `pg_upgrade --check` + `pg_upgrade` or a clean `pg_dump` →
   `pg_restore` into `pg18` (for a desktop Quartermaster database under ~1 GiB,
   dump/restore completes in seconds while validating every row and rebuilding
   all indexes cleanly).
5. Point the unit drop-in at `pg18/`, start `quartermaster-postgres.service`,
   run `quartermaster store doctor`, and retain `pg17/` read-only until one
   full backup + restore-verify cycle succeeds on `pg18/`.

---

## 3. Unified schema & single-authority invariants

### 3.1 Schema namespaces

Splitting objects into three schemas makes privilege boundaries auditable at a
glance:

| Schema | Owner | Purpose | Accessible by `qm_readonly`? |
|---|---|---|---|
| `qm_core` | `qm_owner` | Tasks, notes, deps, labels, memories, and all operational Quartermaster state | **No** (direct table access revoked) |
| `qm_auth` | `qm_owner` | Normalized `internal/waitauthority` state, challenges, receipts, close proofs, commit log | **No** (revoked from `qm_worker`, `qm_app`, `qm_readonly`) |
| `qm_views` | `qm_owner` | Curated, secret-safe, `security_barrier = true` read-only views | **Yes** (`USAGE` + `SELECT`) |

`REVOKE CREATE ON SCHEMA public FROM PUBLIC;` is applied at bootstrap.

### 3.2 Core task graph (`qm_core`)

Replaces Dolt `issues`, `labels`, `dependencies`, `ready_issues`, and `config`
(`kv.memory.*`):

```sql
CREATE SCHEMA qm_core;

CREATE TABLE qm_core.store_identity (
    id                 SMALLINT PRIMARY KEY CHECK (id = 1),
    installation_id    TEXT NOT NULL,
    history_lineage    TEXT NOT NULL,
    schema_epoch       BIGINT NOT NULL DEFAULT 1,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE qm_core.schema_migrations (
    version            INTEGER PRIMARY KEY,
    name               TEXT NOT NULL,
    checksum_sha256    TEXT NOT NULL,
    applied_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE qm_core.tasks (
    id                      TEXT PRIMARY KEY,
    title                   TEXT NOT NULL,
    description             TEXT NOT NULL DEFAULT '',
    design                  TEXT NOT NULL DEFAULT '',
    acceptance_criteria     TEXT NOT NULL DEFAULT '',
    status                  TEXT NOT NULL DEFAULT 'open'
                            CHECK (status IN ('open','in_progress','blocked','needs_me','paused','closed')),
    priority                INTEGER NOT NULL DEFAULT 2 CHECK (priority BETWEEN 0 AND 4),
    issue_type              TEXT NOT NULL DEFAULT 'task',
    bead_kind               TEXT NOT NULL DEFAULT 'task'
                            CHECK (bead_kind IN ('task','internal_review_helper','internal_council_helper')),
    assignee                TEXT NOT NULL DEFAULT '',
    parent_id               TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    incarnation             INTEGER NOT NULL DEFAULT 1 CHECK (incarnation >= 1),
    wait_gen                BIGINT NOT NULL DEFAULT 0,
    criteria_rev            INTEGER NOT NULL DEFAULT 0,
    criteria_digest         TEXT NOT NULL DEFAULT '',
    deliverable_digest      TEXT NOT NULL DEFAULT '',
    evidence_bundle_digest  TEXT NOT NULL DEFAULT '',
    verifier_context_digest TEXT NOT NULL DEFAULT '',
    defer_until             TIMESTAMPTZ,
    pinned                  BOOLEAN NOT NULL DEFAULT FALSE,
    ephemeral               BOOLEAN NOT NULL DEFAULT FALSE,
    is_template             BOOLEAN NOT NULL DEFAULT FALSE,
    close_admissions        INTEGER NOT NULL DEFAULT 0 CHECK (close_admissions >= 0),
    exempt_admissions       INTEGER NOT NULL DEFAULT 0 CHECK (exempt_admissions = 0),
    last_close_eval_state   TEXT NOT NULL DEFAULT '',
    close_reason            TEXT NOT NULL DEFAULT '',
    closed_at               TIMESTAMPTZ,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- Storage-level close invariant: closed rows must carry close admission + timestamp
    CHECK (status <> 'closed' OR (close_admissions > 0 AND closed_at IS NOT NULL))
);

CREATE INDEX idx_tasks_status_prio ON qm_core.tasks (status, priority, created_at DESC, id);
CREATE INDEX idx_tasks_parent ON qm_core.tasks (parent_id) WHERE parent_id IS NOT NULL;
CREATE INDEX idx_tasks_closed_at ON qm_core.tasks (closed_at DESC) WHERE status = 'closed';

-- Normalized append-only notes: replaces Dolt's monolithic un-timestamped issues.notes TEXT.
-- Appenders lock the parent task row (SELECT ... FOR UPDATE), assign COALESCE(MAX(seq),0)+1,
-- and bump tasks.updated_at = now() atomically in the same transaction.
CREATE TABLE qm_core.task_notes (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id     TEXT NOT NULL REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    seq         INTEGER NOT NULL,
    actor       TEXT NOT NULL DEFAULT '',
    body        TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (task_id, seq)
);

CREATE INDEX idx_task_notes_task_seq ON qm_core.task_notes (task_id, seq);

CREATE TABLE qm_core.task_labels (
    task_id     TEXT NOT NULL REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    label       TEXT NOT NULL CHECK (label <> ''),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, label)
);

CREATE INDEX idx_task_labels_label ON qm_core.task_labels (label, task_id);

-- Preserves Dolt's local-task and external dependency targets (beads_dolt.go)
CREATE TABLE qm_core.task_dependencies (
    id                  BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id             TEXT NOT NULL REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    depends_on_task_id  TEXT REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    depends_on_external TEXT,
    dep_type            TEXT NOT NULL DEFAULT 'blocks'
                        CHECK (dep_type IN ('blocks','parent-child','related','discovered-from')),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((depends_on_task_id IS NOT NULL) <> (depends_on_external IS NOT NULL)),
    CHECK (depends_on_task_id IS NULL OR task_id <> depends_on_task_id)
);

CREATE UNIQUE INDEX idx_task_deps_local_uniq
    ON qm_core.task_dependencies (task_id, depends_on_task_id, dep_type)
    WHERE depends_on_task_id IS NOT NULL;
CREATE UNIQUE INDEX idx_task_deps_external_uniq
    ON qm_core.task_dependencies (task_id, depends_on_external, dep_type)
    WHERE depends_on_external IS NOT NULL;
CREATE INDEX idx_task_deps_depends_on
    ON qm_core.task_dependencies (depends_on_task_id, dep_type)
    WHERE depends_on_task_id IS NOT NULL;

CREATE TABLE qm_core.memories (
    key         TEXT PRIMARY KEY CHECK (key <> ''),
    value       TEXT NOT NULL,
    updated_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Replaces Dolt ready_issues view and eliminates beads_cache.go's 60s readyCacheMaxAge TTL
CREATE VIEW qm_core.ready_tasks AS
SELECT t.*
FROM qm_core.tasks t
WHERE t.status = 'open'
  AND NOT t.ephemeral
  AND NOT t.is_template
  AND NOT t.pinned
  AND (t.defer_until IS NULL OR t.defer_until <= now())
  AND NOT EXISTS (
      SELECT 1
      FROM qm_core.task_dependencies d
      JOIN qm_core.tasks blocker ON blocker.id = d.depends_on_task_id
      WHERE d.task_id = t.id
        AND d.dep_type = 'blocks'
        AND blocker.status <> 'closed'
  );
```

Normalizing `task_notes` directly solves two long-standing problems documented
in the codebase: `journal.go` notes that `bd` notes carry no timestamp and can
be overwritten, and `state.go` (`activeQuestionText`, `pendingCommand`,
`isHousekeepingNote`) must heuristically split a single newline-delimited
string blob. A deterministic compatibility projection
(`string_agg(body, E'\n' ORDER BY seq)`) preserves exact `Task.Notes` shape for
existing parsers and the `bd` compatibility shim.

**Addendum (Option 1): repo-prefixed immutable task IDs.** Tasks created in
the Postgres store (`quartermaster task create`, `bd-compat create`) get an
immutable generated ID:

- Top-level tasks are `<prefix>-<short-id>` (five base-36 characters). The
  prefix is the caller's `TaskCreateInput.IDPrefix` (`--prefix`), else the
  task's unique `[repos]` key (`--repo <key>` or a `repo:<key>` label), else
  the `[repos]` key naming the primary repo, else `t`. It is never a raw
  repository basename, so two owners with same-named repositories stay
  distinct through their `[repos]` keys.
- Prefixes normalize to lowercase `[a-z0-9-]`, start with an ASCII letter, and
  are capped at 24 bytes, so every generated ID is a valid agent name.
- A child in its parent's repo (no repo, which inherits the parent's
  `repo:<key>` label, or the same one) is `<parent>.<N>`. A child naming a
  different repo gets its own `<child-prefix>-<short-id>`; `parent_id` and the
  `parent-child` edge still point at the parent.
- The prefix is human context only and is never parsed back out of an ID:
  routing reads the explicit `repo:<key>` label. The `PRIMARY KEY` guarantees
  global uniqueness; a collision retries with a fresh ID.
- Imported legacy tasks keep their IDs verbatim. Display keys, ID aliases,
  and renames are out of scope.

### 3.3 Normalized `wait_authority` schema (`qm_auth`)

> **Retired:** this schema and the `authoritative_v2` mode it served were
> removed (migration 11 and #392). Kept as a design record.

Replaces `beads_authority.go`'s monolithic `wait_authority_state.state_json`
blob and `wait_authority_close_guard` side table while preserving every entity
in `internal/waitauthority/store.go` (`StateSnapshot`) and
`internal/waitauthority/types.go`:

```sql
CREATE SCHEMA qm_auth;

CREATE TABLE qm_auth.installations (
    installation_id               TEXT PRIMARY KEY,
    history_lineage               TEXT NOT NULL,
    epoch                         BIGINT NOT NULL CHECK (epoch >= 0),
    mode                          TEXT NOT NULL CHECK (mode IN ('local_store','legacy_tap_v1','authoritative_v2')),
    min_version                   INTEGER NOT NULL DEFAULT 1,
    fence_term                    BIGINT NOT NULL DEFAULT 0 CHECK (fence_term >= 0),
    commit_pos                    BIGINT NOT NULL DEFAULT 0 CHECK (commit_pos >= 0),
    barrier_state                 TEXT NOT NULL DEFAULT 'active'
                                  CHECK (barrier_state IN ('active','stopped','quarantined')),
    uncertainty_code              TEXT NOT NULL DEFAULT '',
    uncertainty_reason            TEXT NOT NULL DEFAULT '',
    continuity_proved             BOOLEAN NOT NULL DEFAULT FALSE,
    witness_fence_term_floor      BIGINT NOT NULL DEFAULT 0,
    witness_time_high_water_floor TIMESTAMPTZ,
    last_time_high_water          TIMESTAMPTZ NOT NULL DEFAULT now(),
    state_root                    TEXT NOT NULL DEFAULT '',
    updated_at                    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE qm_auth.commits (
    installation_id TEXT NOT NULL REFERENCES qm_auth.installations(installation_id),
    commit_pos      BIGINT NOT NULL CHECK (commit_pos >= 0),
    fence_term      BIGINT NOT NULL,
    prev_state_root TEXT NOT NULL,
    new_state_root  TEXT NOT NULL,
    operation       TEXT NOT NULL,
    committed_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (installation_id, commit_pos)
);

CREATE TABLE qm_auth.decisions (
    decision_id              TEXT NOT NULL,
    rev                      INTEGER NOT NULL CHECK (rev >= 1),
    task_id                  TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation         INTEGER NOT NULL,
    target_ref               TEXT NOT NULL,
    target_attempt           INTEGER NOT NULL,
    target_cancel_gen        BIGINT NOT NULL,
    auth_digest              TEXT NOT NULL,
    canonical_terms_bytes    BYTEA,
    terms_json               JSONB,
    state                    TEXT NOT NULL
                             CHECK (state IN ('open','answered','superseded','withdrawn','expired','target_canceled')),
    expires_at               TIMESTAMPTZ,
    use_ttl_seconds          BIGINT,
    absolute_use_until_cap   TIMESTAMPTZ,
    owner_actor              TEXT NOT NULL,
    recipient_id             TEXT NOT NULL DEFAULT '',
    allowed_text_mode        TEXT NOT NULL,
    human_only               BOOLEAN NOT NULL DEFAULT FALSE,
    critical                 BOOLEAN NOT NULL DEFAULT FALSE,
    class                    INTEGER NOT NULL CHECK (class BETWEEN 0 AND 9),
    receipt_id               TEXT NOT NULL DEFAULT '',
    superseded_by_decision   TEXT NOT NULL DEFAULT '',
    superseded_by_rev        INTEGER NOT NULL DEFAULT 0,
    disposition_hold_reason  TEXT NOT NULL DEFAULT '',
    owned_by_target_id       TEXT NOT NULL DEFAULT '',
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (decision_id, rev)
);

CREATE INDEX idx_auth_decisions_task ON qm_auth.decisions (task_id, state);

CREATE TABLE qm_auth.receipts (
    receipt_id             TEXT PRIMARY KEY,
    installation_id        TEXT NOT NULL REFERENCES qm_auth.installations(installation_id),
    history_lineage        TEXT NOT NULL,
    epoch                  BIGINT NOT NULL,
    decision_id            TEXT NOT NULL,
    rev                    INTEGER NOT NULL,
    task_id                TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation       INTEGER NOT NULL,
    target_ref             TEXT NOT NULL,
    auth_digest            TEXT NOT NULL,
    disposition            TEXT NOT NULL,
    choice_tag             TEXT NOT NULL,
    option_id              TEXT,
    option_or_text_digest  TEXT,
    comment_present        BOOLEAN NOT NULL DEFAULT FALSE,
    comment_text           TEXT,
    comment_digest         TEXT,
    successor_terms_digest TEXT,
    reason_text            TEXT,
    reason_digest          TEXT,
    chooser_json           JSONB NOT NULL,
    auth_mode              TEXT NOT NULL,
    accepted_at            TIMESTAMPTZ NOT NULL,
    use_until              TIMESTAMPTZ,
    commit_pos             BIGINT NOT NULL,
    FOREIGN KEY (decision_id, rev) REFERENCES qm_auth.decisions(decision_id, rev)
);

CREATE TABLE qm_auth.targets (
    target_id              TEXT PRIMARY KEY,
    run_id                 TEXT NOT NULL UNIQUE,
    run_kind               TEXT NOT NULL,
    verb                   TEXT NOT NULL DEFAULT '',
    task_id                TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation       INTEGER NOT NULL,
    attempt                INTEGER NOT NULL DEFAULT 1,
    cancel_gen             BIGINT NOT NULL DEFAULT 0,
    state                  TEXT NOT NULL,
    terminal               BOOLEAN NOT NULL DEFAULT FALSE,
    canceled               BOOLEAN NOT NULL DEFAULT FALSE,
    parent_run_id          TEXT NOT NULL DEFAULT '',
    root_run_id            TEXT NOT NULL DEFAULT '',
    depth                  INTEGER NOT NULL DEFAULT 0,
    slot                   TEXT NOT NULL DEFAULT '',
    trigger_decision_id    TEXT NOT NULL DEFAULT '',
    trigger_receipt_id     TEXT NOT NULL DEFAULT '',
    trigger_slot_id        TEXT NOT NULL DEFAULT '',
    head_sha               TEXT NOT NULL DEFAULT '',
    head_drifted           BOOLEAN NOT NULL DEFAULT FALSE,
    effect_manifest_digest TEXT NOT NULL DEFAULT '',
    checked_preview_digest TEXT NOT NULL DEFAULT '',
    created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at            TIMESTAMPTZ
);

CREATE TABLE qm_auth.effect_slots (
    target_id         TEXT NOT NULL REFERENCES qm_auth.targets(target_id),
    slot_id           TEXT NOT NULL,
    -- Enforces global non-reusable child_instance_id natively (replaces UsedChildInstances map)
    child_instance_id TEXT NOT NULL UNIQUE,
    task_id           TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation  INTEGER NOT NULL,
    attempt           INTEGER NOT NULL,
    decision_id       TEXT NOT NULL,
    decision_rev      INTEGER NOT NULL,
    receipt_id        TEXT NOT NULL REFERENCES qm_auth.receipts(receipt_id),
    kind              TEXT NOT NULL,
    target            TEXT NOT NULL,
    head_sha          TEXT NOT NULL DEFAULT '',
    use_until         TIMESTAMPTZ NOT NULL,
    use_gen           BIGINT NOT NULL DEFAULT 0,
    state             TEXT NOT NULL,
    provenance        TEXT NOT NULL,
    intent_key        TEXT NOT NULL DEFAULT '',
    evidence          TEXT,
    fence_term        BIGINT NOT NULL,
    sink_fenceable    BOOLEAN NOT NULL DEFAULT FALSE,
    invalidated       BOOLEAN NOT NULL DEFAULT FALSE,
    invalid_reason    TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (target_id, slot_id)
);

CREATE TABLE qm_auth.obligations (
    obligation_id           TEXT PRIMARY KEY,
    version                 INTEGER NOT NULL DEFAULT 1,
    task_id                 TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation        INTEGER NOT NULL,
    kind                    TEXT NOT NULL,
    state                   TEXT NOT NULL CHECK (state IN ('pending','resolved','abandoned')),
    issuer                  TEXT NOT NULL,
    target_ref              TEXT NOT NULL,
    command_digest          TEXT NOT NULL,
    evidence_requirement    TEXT NOT NULL DEFAULT '',
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_commit_pos      BIGINT NOT NULL DEFAULT 0,
    resolved_at             TIMESTAMPTZ,
    human_reported_at       TIMESTAMPTZ,
    reported_outcome_digest TEXT NOT NULL DEFAULT '',
    reporter_json           JSONB
);

CREATE INDEX idx_auth_obligations_pending ON qm_auth.obligations (task_id) WHERE state = 'pending';

CREATE TABLE qm_auth.challenges (
    challenge_id                     TEXT PRIMARY KEY,
    scope                            TEXT NOT NULL
                                     CHECK (scope IN ('human_choice','human_command_report','human_eval')),
    nonce                            TEXT NOT NULL,
    channel_mechanism                TEXT NOT NULL,
    operator_channel_id              TEXT NOT NULL,
    issued_at                        TIMESTAMPTZ NOT NULL,
    expires_at                       TIMESTAMPTZ NOT NULL,
    installation_id                  TEXT NOT NULL,
    history_lineage                  TEXT NOT NULL,
    task_id                          TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation                 INTEGER NOT NULL,
    bindings_json                    JSONB NOT NULL DEFAULT '{}'::jsonb,
    expected_successor_terms_bytes   BYTEA,
    spent                            BOOLEAN NOT NULL DEFAULT FALSE,
    spent_at                         TIMESTAMPTZ,
    spent_by_receipt_id              TEXT NOT NULL DEFAULT '',
    spent_by_attestation_id          TEXT NOT NULL DEFAULT '',
    CHECK (NOT spent OR spent_at IS NOT NULL)
);

CREATE TABLE qm_auth.submissions (
    submission_id    TEXT PRIMARY KEY,
    task_id          TEXT NOT NULL REFERENCES qm_core.tasks(id),
    decision_id      TEXT NOT NULL DEFAULT '',
    decision_rev     INTEGER NOT NULL DEFAULT 0,
    target_id        TEXT NOT NULL DEFAULT '',
    principal_id     TEXT NOT NULL,
    idempotency_hash TEXT NOT NULL,
    state            TEXT NOT NULL CHECK (state IN ('pending','accepted','canceled')),
    receipt_id       TEXT NOT NULL DEFAULT '',
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE qm_auth.deliveries (
    delivery_id           TEXT PRIMARY KEY,
    task_id               TEXT NOT NULL REFERENCES qm_core.tasks(id),
    decision_id           TEXT NOT NULL DEFAULT '',
    receipt_id            TEXT NOT NULL DEFAULT '',
    target_id             TEXT NOT NULL DEFAULT '',
    recipient_id          TEXT NOT NULL,
    state                 TEXT NOT NULL CHECK (state IN ('pending','claimed','delivered','suppressed','unknown')),
    not_after             TIMESTAMPTZ,
    acked_at              TIMESTAMPTZ,
    reconciliation_marker TEXT NOT NULL DEFAULT ''
);

CREATE TABLE qm_auth.cancellations (
    cancel_id        TEXT PRIMARY KEY,
    target_kind      TEXT NOT NULL,
    target_id        TEXT NOT NULL,
    task_id          TEXT NOT NULL REFERENCES qm_core.tasks(id),
    incarnation      INTEGER NOT NULL,
    expected_stamp   TEXT NOT NULL DEFAULT '',
    principal_id     TEXT NOT NULL,
    reason           TEXT NOT NULL,
    idempotency_hash TEXT NOT NULL,
    disposition      TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Unifies qmp keys/<family>/, keys/t3/, delegations/keys/, jobs/keys/, and authority idempotency
CREATE TABLE qm_auth.idempotency_keys (
    key_hash         TEXT PRIMARY KEY,
    lineage          TEXT NOT NULL,
    principal_id     TEXT NOT NULL,
    family           TEXT NOT NULL,
    client_key       TEXT NOT NULL,
    request_digest   TEXT NOT NULL,
    state            TEXT NOT NULL CHECK (state IN ('pending','done','tombstone')),
    run_id           TEXT NOT NULL DEFAULT '',
    run_kind         TEXT NOT NULL DEFAULT '',
    response_json    JSONB,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    done_at          TIMESTAMPTZ,
    UNIQUE (lineage, principal_id, family, client_key)
);

CREATE TABLE qm_auth.close_proofs (
    id                    BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id               TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation      INTEGER NOT NULL,
    close_mode            TEXT NOT NULL
                          CHECK (close_mode IN (
                              'direct_local_operator',
                              'standalone_verifier_cli',
                              'helper_cleanup',
                              'import_legacy_closed'
                          )),
    eval_state            TEXT NOT NULL,
    commit_pos            BIGINT NOT NULL,
    fence_term            BIGINT NOT NULL,
    criteria_rev          INTEGER NOT NULL DEFAULT 0,
    criteria_digest       TEXT NOT NULL DEFAULT '',
    verifier_status       TEXT NOT NULL DEFAULT 'not_run' CHECK (verifier_status IN ('pass','fail','not_run')),
    helper_artifact_sha256 TEXT NOT NULL DEFAULT '',
    proof_json            JSONB NOT NULL,
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_auth_close_proofs_task ON qm_auth.close_proofs (task_id, created_at DESC);

CREATE TABLE qm_auth.verifier_verdicts (
    verdict_id                    TEXT PRIMARY KEY,
    task_id                       TEXT NOT NULL REFERENCES qm_core.tasks(id),
    task_incarnation              INTEGER NOT NULL,
    round                         INTEGER NOT NULL,
    outcome                       TEXT NOT NULL CHECK (outcome IN ('pass','fail','not_run')),
    backend                       TEXT NOT NULL,
    evidence_bundle_digest        TEXT NOT NULL,
    verifier_context_digest       TEXT NOT NULL,
    verdict_json                  JSONB NOT NULL,
    evaluated_at                  TIMESTAMPTZ NOT NULL,
    freshness_until               TIMESTAMPTZ NOT NULL
);

CREATE TABLE qm_auth.audit_log (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    commit_pos  BIGINT NOT NULL,
    operation   TEXT NOT NULL,
    actor       TEXT NOT NULL,
    object_id   TEXT NOT NULL,
    outcome     TEXT NOT NULL,
    reason      TEXT NOT NULL DEFAULT '',
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

**Important nuance on rollback-independent Witness (`internal/waitauthority/witness.go`):**
Moving `StorageBackend` from `DoltAuthorityStore` to `PostgresAuthorityStore`
eliminates the monolithic `state_json` rewrite, row-serialization bottlenecks,
and trigger fragility on `bd`'s tables. However, a table stored inside the same
`PGDATA` directory **cannot** prove that `PGDATA` itself was not rolled back to
an older filesystem snapshot (H2 restore continuity in
`internal/waitauthority/restore.go`). Accordingly, in `authoritative_v2` mode,
`waitauthority.Witness` remains an independent failure-domain interface outside
`PGDATA` (Decision D7), while `PostgresAuthorityStore` computes deterministic
`ComputeStateRoot` over the committed normalized state and seals each
`ApplyWait` transaction against the witness.

### 3.4 Operational Quartermaster tables (`qm_core`)

Key operational tables replacing the state-dir JSON/JSONL files:

```sql
-- Sequenced protocol event log (replaces events/log.jsonl + seg-*.jsonl + meta.json + 15ms poll)
CREATE TABLE qm_core.events (
    seq         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    lineage     TEXT NOT NULL,
    epoch       TEXT NOT NULL,
    kind        TEXT NOT NULL,
    audience    TEXT NOT NULL DEFAULT '',
    task_id     TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    run_id      TEXT NOT NULL DEFAULT '',
    actor       TEXT NOT NULL DEFAULT '',
    payload     JSONB NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_events_task_seq ON qm_core.events (task_id, seq) WHERE task_id IS NOT NULL;
CREATE INDEX idx_events_kind_seq ON qm_core.events (kind, seq);

-- Delegations (replaces delegations/<id>/{spec.json,events.jsonl,lock})
CREATE TABLE qm_core.delegations (
    id          TEXT PRIMARY KEY,
    client_key  TEXT,
    goal        TEXT NOT NULL,
    task_id     TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    created_by  TEXT NOT NULL,
    state       TEXT NOT NULL
                -- Wire states from job.go / internal/waitauthority/types.go (JobState*)
                CHECK (state IN ('queued','running','parked','done','blocked','needs_tj')),
    terminal    BOOLEAN NOT NULL DEFAULT FALSE,
    canceled    BOOLEAN NOT NULL DEFAULT FALSE,
    notified    BOOLEAN NOT NULL DEFAULT FALSE,
    summary     TEXT NOT NULL DEFAULT '',
    tasks       TEXT[] NOT NULL DEFAULT '{}',
    error_text  TEXT NOT NULL DEFAULT '',
    result_json JSONB,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at TIMESTAMPTZ
);

CREATE TABLE qm_core.delegation_events (
    id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    delegation_id TEXT NOT NULL REFERENCES qm_core.delegations(id) ON DELETE CASCADE,
    at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    state         TEXT NOT NULL DEFAULT '',
    canceled      BOOLEAN NOT NULL DEFAULT FALSE,
    notified      BOOLEAN NOT NULL DEFAULT FALSE,
    amended       BOOLEAN NOT NULL DEFAULT FALSE,
    summary       TEXT NOT NULL DEFAULT '',
    tasks         TEXT[] NOT NULL DEFAULT '{}',
    error_text    TEXT NOT NULL DEFAULT '',
    by_actor      TEXT NOT NULL DEFAULT '',
    result_json   JSONB
);

CREATE INDEX idx_delegation_events_dlg ON qm_core.delegation_events (delegation_id, id);

-- Async coordinator jobs, answer claims & holds (replaces jobs/<id>/, jobs/{claims,holds}/)
CREATE TABLE qm_core.jobs (
    id           TEXT PRIMARY KEY,
    client_key   TEXT NOT NULL UNIQUE,
    verb         TEXT NOT NULL CHECK (verb IN ('MERGE','DISPATCH','CLOSE','HOLD','RESUME','STATUS','STOP','ANSWER')),
    target       TEXT NOT NULL DEFAULT '',
    task_id      TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    request_json JSONB NOT NULL,
    -- Wire states from job.go / internal/waitauthority/types.go (JobState*)
    state        TEXT NOT NULL CHECK (state IN ('queued','running','parked','done','blocked','needs_tj')),
    terminal     BOOLEAN NOT NULL DEFAULT FALSE,
    canceled     BOOLEAN NOT NULL DEFAULT FALSE,
    attempts     INTEGER NOT NULL DEFAULT 0,
    result_json  JSONB,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at  TIMESTAMPTZ
);

CREATE TABLE qm_core.job_events (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    job_id     TEXT NOT NULL REFERENCES qm_core.jobs(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL,
    payload    JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE qm_core.job_answer_claims (
    claim_digest TEXT PRIMARY KEY,
    job_id       TEXT NOT NULL REFERENCES qm_core.jobs(id),
    task_id      TEXT NOT NULL REFERENCES qm_core.tasks(id),
    claimed_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE qm_core.task_holds (
    task_id    TEXT PRIMARY KEY REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    job_id     TEXT REFERENCES qm_core.jobs(id),
    reason     TEXT NOT NULL DEFAULT '',
    by_actor   TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Transactional worker outbox & delivery ledger (replaces outbox/<host>/<agent>.md & outbox-ledger.json)
CREATE TABLE qm_core.outbox_messages (
    id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    host         TEXT NOT NULL DEFAULT 'local',
    agent_name   TEXT NOT NULL,
    kind         TEXT NOT NULL CHECK (kind IN ('brief','autonomy')),
    body         TEXT NOT NULL,
    delivered_at TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One pending brief/autonomy notice per (host, agent, kind), while retaining delivered history
CREATE UNIQUE INDEX idx_outbox_messages_pending
    ON qm_core.outbox_messages (host, agent_name, kind)
    WHERE delivered_at IS NULL;

CREATE TABLE qm_core.outbox_channel_cursors (
    channel    TEXT PRIMARY KEY,
    cursor     TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE qm_core.outbox_ledger_entries (
    channel              TEXT NOT NULL,
    item_id              TEXT NOT NULL,
    last_reported_status TEXT NOT NULL,
    first_reported_at    TIMESTAMPTZ NOT NULL,
    last_reported_at     TIMESTAMPTZ NOT NULL,
    day_count            INTEGER NOT NULL CHECK (day_count >= 1),
    content_hash         TEXT NOT NULL,
    PRIMARY KEY (channel, item_id)
) WITH (fillfactor = 80);

-- Review loops (replaces review-loops/<task>.json; enforces head-SHA dedup natively)
CREATE TABLE qm_core.review_loops (
    task_id               TEXT PRIMARY KEY REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    reviewer_task_id      TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    reviewer_role         TEXT NOT NULL DEFAULT '',
    reviewer_spawned      BOOLEAN NOT NULL DEFAULT FALSE,
    spawned_reviewers     TEXT[] NOT NULL DEFAULT '{}',
    pending_resolve_tasks TEXT[] NOT NULL DEFAULT '{}',
    max_rounds            INTEGER NOT NULL DEFAULT 0 CHECK (max_rounds >= 0),
    state                 TEXT NOT NULL CHECK (state IN ('pending','can_merge','changes_requested','escalated')),
    current_round         INTEGER NOT NULL DEFAULT 0,
    last_head_sha         TEXT NOT NULL DEFAULT '',
    passed_head_sha       TEXT NOT NULL DEFAULT '',
    notified_head_sha     TEXT NOT NULL DEFAULT '',
    escalated_at          TIMESTAMPTZ,
    escalated_why         TEXT NOT NULL DEFAULT '',
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE qm_core.review_rounds (
    id                     BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    task_id                TEXT NOT NULL REFERENCES qm_core.review_loops(task_id) ON DELETE CASCADE,
    round                  INTEGER NOT NULL,
    head_sha               TEXT NOT NULL CHECK (head_sha ~ '^[0-9a-f]{40}$'),
    pr_url                 TEXT NOT NULL DEFAULT '',
    reviewer_task_id       TEXT NOT NULL DEFAULT '',
    reviewer_role          TEXT NOT NULL DEFAULT '',
    matched_security_paths TEXT[] NOT NULL DEFAULT '{}',
    requested_at           TIMESTAMPTZ NOT NULL,
    requested_by           TEXT NOT NULL DEFAULT '',
    verdict                TEXT NOT NULL DEFAULT '' CHECK (verdict IN ('','can_merge','cannot_merge')),
    summary                TEXT NOT NULL DEFAULT '',
    findings_json          JSONB NOT NULL DEFAULT '[]'::jsonb,
    later_items            TEXT[] NOT NULL DEFAULT '{}',
    verdict_at             TIMESTAMPTZ,
    verdict_by             TEXT NOT NULL DEFAULT '',
    routed_at              TIMESTAMPTZ,
    route_result           TEXT NOT NULL DEFAULT '',
    UNIQUE (task_id, round),
    UNIQUE (task_id, head_sha)
);

-- Staleness verify state (replaces verify-state.json)
CREATE TABLE qm_core.verify_marks (
    task_id           TEXT PRIMARY KEY REFERENCES qm_core.tasks(id) ON DELETE CASCADE,
    task_updated_at   TIMESTAMPTZ NOT NULL,
    linear_updated    TEXT NOT NULL DEFAULT '',
    prs_fingerprint   TEXT NOT NULL DEFAULT '',
    main_head_sha     TEXT NOT NULL DEFAULT '',
    description_snap  TEXT NOT NULL DEFAULT '',
    inputs_json       JSONB NOT NULL DEFAULT '{}'::jsonb, -- refs, present, gone, failed_run
    evidence_json     JSONB NOT NULL DEFAULT '{}'::jsonb,
    line              TEXT NOT NULL DEFAULT '',
    acted             TEXT NOT NULL DEFAULT '',
    rejected          TEXT[] NOT NULL DEFAULT '{}',
    rejected_count    INTEGER NOT NULL DEFAULT 0,
    full_at           TIMESTAMPTZ NOT NULL,
    checked_at        TIMESTAMPTZ NOT NULL
);

CREATE TABLE qm_core.verify_repos (
    repo_slug         TEXT PRIMARY KEY,
    head_sha          TEXT NOT NULL,
    searched_at       TIMESTAMPTZ NOT NULL
);

-- Closed-loop distillation queue (replaces distill/proposals.json)
CREATE TABLE qm_core.distill_proposals (
    id                TEXT PRIMARY KEY,
    kind              TEXT NOT NULL CHECK (kind IN ('memory','harness_bead','verifier_allow','operator_pref')),
    status            TEXT NOT NULL CHECK (status IN ('pending','approved','applied','dismissed')),
    class             INTEGER NOT NULL CHECK (class BETWEEN 0 AND 9),
    signal            TEXT NOT NULL,
    normalized_key    TEXT NOT NULL,
    summary           TEXT NOT NULL,
    occurrences       INTEGER NOT NULL DEFAULT 1,
    first_seen        TIMESTAMPTZ NOT NULL,
    last_seen         TIMESTAMPTZ NOT NULL,
    source_tasks      TEXT[] NOT NULL DEFAULT '{}',
    evidence          TEXT[] NOT NULL DEFAULT '{}',
    seen_fingerprints TEXT[] NOT NULL DEFAULT '{}',
    action_json       JSONB NOT NULL,
    approved_at       TIMESTAMPTZ,
    approved_by       TEXT NOT NULL DEFAULT '',
    approved_via      TEXT NOT NULL DEFAULT '',
    applied_at        TIMESTAMPTZ,
    applied_result    TEXT NOT NULL DEFAULT '',
    dismissed_at      TIMESTAMPTZ,
    dismissed_by      TEXT NOT NULL DEFAULT '',
    dismissed_via     TEXT NOT NULL DEFAULT '',
    dismiss_reason    TEXT NOT NULL DEFAULT '',
    UNIQUE (kind, normalized_key)
);

CREATE TABLE qm_core.distill_scan_state (
    id           SMALLINT PRIMARY KEY CHECK (id = 1),
    last_scan_at TIMESTAMPTZ
);

-- Non-blocking harness/env friction telemetry (replaces friction.jsonl; pre-scrubbed at ingest)
CREATE TABLE qm_core.friction_reports (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    category    TEXT NOT NULL CHECK (category IN ('env','tooling','harness','docs','ci','other')),
    summary     TEXT NOT NULL,
    detail      TEXT NOT NULL DEFAULT '',
    tool        TEXT NOT NULL DEFAULT '',
    task_id     TEXT REFERENCES qm_core.tasks(id) ON DELETE SET NULL,
    role        TEXT NOT NULL DEFAULT '',
    source      TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL
);

CREATE INDEX idx_friction_at ON qm_core.friction_reports (at DESC);
CREATE INDEX idx_friction_fingerprint ON qm_core.friction_reports (fingerprint, at DESC);
```

**Completeness mapping for the remaining state-dir stores** (all housed in
`qm_core` under the same migration set so no JSON/JSONL persistence lingers
after retirement):

| Legacy state-dir artifact | Owning code | Unified Postgres table(s) in `qm_core` |
|---|---|---|
| `inbox/*.json`, `inbox/done/` | `ticker.go`, `inbox.go` | `inbox_items (id, task_id, kind, summary, clears_json, created_at, archived_at)` |
| `desk/events/*.json`, `desk/escalations.json`, `desk/cursor.json` | `deskevents.go` | `desk_events`, `desk_escalations`, `desk_cursors` |
| `state.json`, `ticker-heartbeat.json` | `ticker.go`, `state.go` | `ticker_meta (singleton)` + `ticker_snapshots (task_id PK, snapshot_json, updated_at) WITH (fillfactor=80)` |
| `autonomy.json`, `autonomy-off` | `autonomy.go` | `autonomy_config (singleton: level, stopped)`, `autonomy_leases`, `autonomy_breakers` (fixes `saveAutonomy` lost-write race!) |
| `journal.jsonl` | `journal.go` | `journal_entries (id BIGSERIAL, at, kind, task_id, class, action, amount, pass, text, verifier_context)` |
| `cards/<task>/{question.json,milestones.jsonl}` | `cards.go` | `question_cards (task_id PK, ...)`, `task_milestones (id BIGSERIAL, task_id, ...)` |
| `messages/<id>/{message.json,events.jsonl}` | `messages.go` | `worker_messages`, `worker_message_events` |
| `signals/<task>/<name>.jsonl` | `signals.go` | `signals (id BIGSERIAL, task_id, name, seq, value, source, evidence_json, note, created_at)` |
| `leases/<hash>/{lease.json,events.jsonl,fence}` | `leases.go` | `resource_leases (resource PK, fencing BIGINT, ...)` + `resource_lease_events` (atomic monotonic fencing via `UPDATE ... SET fencing = fencing + 1`) |
| `watches/watches.json` | `watch.go` | `watches (id PK, task_id, kind, status, config_json, next_check_at, ...)` |
| `timers/<id>.json` | `timer.go` | `timers (id PK, task_id, due_at, status, reason, created_by, fired_at, canceled_at)` |
| `schedules.json` | `schedule.go` | `schedule_runs (name PK, last_eval_at, last_outcome, last_task_id, state_json)` |
| `snooze.json` | `snooze.go` | `task_snoozes (task_id PK, until_at, created_at, task_updated_at, asked_hash, reason)` |
| `source-health.json` | `degraded_sources.go` | `source_health (source PK, state, last_ok_at, last_error_at, last_error, consecutive_failures, bookmark_frozen) WITH (fillfactor=80)` |
| `plans/<digest>/{plan.json,events.jsonl}` | `plan.go`, `executor.go` | `execution_plans`, `execution_plan_events` |
| `workflows/<id>/{spec.json,events.jsonl}` | `workflow.go` | `workflows`, `workflow_events` |
| `councils/<id>/` | `council.go` | `councils`, `council_members` |
| `tap/used.json` | `tap.go` | `tap_used_nonces (nonce PK, expires_at)` (atomic `INSERT ... ON CONFLICT DO NOTHING`, indexed purge) |
| `notify/`, `desktop/notifications.json`, `inbox-runner.json`, `digest-state.json` | `notify.go`, `desktop.go`, `inboxrunner.go`, `digest.go` | `notify_deliveries`, `desktop_notifications`, `inbox_runner_state`, `digest_state` |
| `coordinator/exec/decisions/<hash>.json` | `layer2decisions.go` | `layer2_decisions (hash PK, dialog_json, answer_json, raised_count, ...)` |

### 3.5 Native roles, constraints & RLS replacing fragile Dolt triggers and simplifying `bd-proxy`

Six least-privilege PostgreSQL roles replace Dolt's shared `root` connection:

| Role | Flags | Write access | Read access | Used by |
|---|---|---|---|---|
| `qm_owner` | `NOLOGIN` | Owns all schemas, tables, triggers, views, functions | All | Schema migrations only (`SET ROLE qm_owner`) |
| `qm_authority` | `NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION` | `qm_auth.*` + exclusive `closed` transitions on `qm_core.tasks` | `qm_core.*`, `qm_auth.*` | `ApplyWait` / authority close & decision engine |
| `qm_app` | `NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION` | `qm_core.*` (non-close task updates + operational tables) | `qm_core.*`, `qm_views.*` | Ticker, executor, coordinator, board, digest |
| `qm_worker` | `NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION` | Narrow: create/update non-closed `tasks` (non-close columns), insert `task_notes`, `task_labels`, `task_dependencies`, `memories`, `friction_reports`, `signals`, `resource_leases`, `task_milestones`, `question_cards` | `qm_core` task graph + `qm_views.*` | Local & remote workers, `quartermaster task`, `bd` compat shim |
| `qm_backup` | `NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION` | None | `SELECT` on `qm_core.*`, `qm_auth.*`, `qm_views.*` | `quartermaster-pg-backup.service` (`pg_dump`) |
| `qm_readonly` | `NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT` | **None** (`default_transaction_read_only = on`) | **`qm_views.*` ONLY** | `quartermaster query`, agent telemetry/history SQL |

**Storage-enforced close gate (replaces `beads_authority.go`'s external triggers):**

```sql
-- 1. Revoke all direct authority schema access from non-authority roles
REVOKE ALL ON SCHEMA qm_auth FROM PUBLIC, qm_app, qm_worker, qm_readonly;
GRANT USAGE ON SCHEMA qm_auth TO qm_authority;
GRANT SELECT, INSERT, UPDATE ON ALL TABLES IN SCHEMA qm_auth TO qm_authority;

-- 2. Column-level privileges for qm_worker and qm_app on qm_core.tasks
--    (no DELETE, and no direct writes to close_admissions/closed_at/close_reason/incarnation)
REVOKE ALL ON qm_core.tasks FROM PUBLIC, qm_worker, qm_app;
GRANT SELECT ON qm_core.tasks TO qm_worker, qm_app;
GRANT INSERT (id, title, description, design, acceptance_criteria, status, priority, issue_type, assignee, parent_id, defer_until)
  ON qm_core.tasks TO qm_worker;
GRANT UPDATE (title, description, design, acceptance_criteria, status, priority, assignee, parent_id, defer_until, updated_at)
  ON qm_core.tasks TO qm_worker;
GRANT INSERT (id, title, description, design, acceptance_criteria, status, priority, issue_type, bead_kind, assignee, parent_id, wait_gen, criteria_rev, criteria_digest, deliverable_digest, evidence_bundle_digest, verifier_context_digest, defer_until, pinned, ephemeral, is_template)
  ON qm_core.tasks TO qm_app;
GRANT UPDATE (title, description, design, acceptance_criteria, status, priority, issue_type, assignee, parent_id, wait_gen, criteria_rev, criteria_digest, deliverable_digest, evidence_bundle_digest, verifier_context_digest, defer_until, pinned, updated_at)
  ON qm_core.tasks TO qm_app;

-- 3. Row-Level Security on qm_core.tasks (split by command; DELETE remains denied)
ALTER TABLE qm_core.tasks ENABLE ROW LEVEL SECURITY;
ALTER TABLE qm_core.tasks FORCE ROW LEVEL SECURITY;

CREATE POLICY tasks_worker_select ON qm_core.tasks
    FOR SELECT TO qm_worker USING (TRUE);
CREATE POLICY tasks_worker_insert ON qm_core.tasks
    FOR INSERT TO qm_worker
    WITH CHECK (status <> 'closed' AND close_admissions = 0 AND bead_kind = 'task');
CREATE POLICY tasks_worker_update ON qm_core.tasks
    FOR UPDATE TO qm_worker
    USING (status <> 'closed')
    WITH CHECK (status <> 'closed' AND close_admissions = 0);

CREATE POLICY tasks_app_select ON qm_core.tasks
    FOR SELECT TO qm_app USING (TRUE);
CREATE POLICY tasks_app_insert ON qm_core.tasks
    FOR INSERT TO qm_app WITH CHECK (status <> 'closed' AND close_admissions = 0);
CREATE POLICY tasks_app_update ON qm_core.tasks
    FOR UPDATE TO qm_app
    USING (status <> 'closed')
    WITH CHECK (status <> 'closed');

CREATE POLICY tasks_authority_all ON qm_core.tasks
    FOR ALL TO qm_authority
    USING (TRUE)
    WITH CHECK (TRUE);

-- 4. Defense-in-depth qm_owner trigger:
--    - Only qm_authority inside an ApplyWait (or guarded local-close) tx with a matching
--      qm_auth.close_proofs row may transition any task into status='closed'.
--    - Reopening a closed task (closed -> non-closed, routed via qm_authority) automatically
--      increments incarnation and clears closed_at/close_reason/last_close_eval_state so prior
--      close proofs can never be reused on a reopened task.
CREATE OR REPLACE FUNCTION qm_core.guard_task_lifecycle() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    IF NEW.status = 'closed' AND (TG_OP = 'INSERT' OR OLD.status IS DISTINCT FROM 'closed') THEN
        IF current_user <> 'qm_authority' THEN
            RAISE EXCEPTION 'wait_authority: direct non-closed -> closed transition forbidden for role %', current_user
                USING ERRCODE = '42501';
        END IF;
        IF NEW.close_admissions <= COALESCE(OLD.close_admissions, 0) THEN
            RAISE EXCEPTION 'wait_authority: close transition requires incremented close_admissions'
                USING ERRCODE = '42501';
        END IF;
        IF NOT EXISTS (
            SELECT 1 FROM qm_auth.close_proofs p
            WHERE p.task_id = NEW.id AND p.task_incarnation = NEW.incarnation
        ) THEN
            RAISE EXCEPTION 'wait_authority: missing close_proof for task % incarnation %', NEW.id, NEW.incarnation
                USING ERRCODE = '42501';
        END IF;
    ELSIF TG_OP = 'UPDATE' AND OLD.status = 'closed' AND NEW.status <> 'closed' THEN
        IF current_user <> 'qm_authority' THEN
            RAISE EXCEPTION 'wait_authority: reopen of closed task % requires qm_authority', NEW.id
                USING ERRCODE = '42501';
        END IF;
        NEW.incarnation := OLD.incarnation + 1;
        NEW.closed_at := NULL;
        NEW.close_reason := '';
        NEW.last_close_eval_state := '';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_tasks_guard_lifecycle
    BEFORE INSERT OR UPDATE ON qm_core.tasks
    FOR EACH ROW EXECUTE FUNCTION qm_core.guard_task_lifecycle();
```

Why this is strictly stronger than `beads_authority.go`:
- `qm_worker` and `qm_app` do not own `qm_core.tasks` and cannot `DROP TRIGGER`,
  `ALTER TABLE`, or `INSERT` into `qm_auth.close_proofs`.
- There is no transient `wait_authority_close_guard` insert/delete dance to
  leak or race on reopen.
- Reopening a closed task (`closed` → `open`) routes through `qm_authority`
  and automatically increments `incarnation` in `guard_task_lifecycle()`, so a
  prior `close_proofs` row from `incarnation = 1` can never authorize closing
  `incarnation = 2`.
- Both `authoritative_v2` and `local_store` modes close exclusively through
  `qm_authority` + `qm_auth.close_proofs`, keeping one uniform storage-layer
  close gate with no bypassable side door.

**How this simplifies `bd-proxy` (`bdproxy.go` + `scripts/bd-shim`):**
Today, remote worker hosts (`docs/design/worker-hosts.md` §5) execute every
`bd` command over SSH into `quartermaster bd-proxy --host <name>`, which
parses `SSH_ORIGINAL_COMMAND` via a custom POSIX word splitter (`splitCommand`),
checks a 40-subcommand allowlist (`bdProxyCommands`, excluding `close`, `dolt`,
`sql`, `delete`), rejects persistent path flags (`bdProxyDenied`), scrubs
`BEADS_*`, and `exec`s local `bd`. With dedicated Postgres + Tailnet mTLS +
`qm_worker` role/RLS:
- Remote workers run `quartermaster task ...` (or the thin `bd` compat shim)
  directly against Postgres over Tailnet TLS 1.3 with their per-host client
  certificate mapped to `qm_worker`.
- PostgreSQL itself enforces every read/write and close-gate boundary,
  eliminating SSH forced-command quoting, `bdProxyCommands` drift, and
  per-command process-fork latency (~50–150 ms SSH + `bd` startup drops to
  ~2–5 ms SQL over a pooled TLS connection).
- If a remote host cannot reach Postgres directly over Tailnet, a minimal
  re-targeted proxy remains optional (Decision D4).

### 3.6 Transactional outbox + `LISTEN/NOTIFY` reactive wakeups with durable cursors

PostgreSQL's `LISTEN/NOTIFY` integrates natively with ACID commits: a
`pg_notify(...)` called inside a transaction is delivered **only after
`COMMIT`** (never on `ROLLBACK`) and deduplicates identical `(channel, payload)`
notifications within the same transaction.

```sql
CREATE OR REPLACE FUNCTION qm_core.notify_event_insert() RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog AS $$
BEGIN
    -- Keep payload tiny (<128B, well below PG's 8000B limit) and strictly secret-free.
    PERFORM pg_notify(
        'qm_events',
        NEW.seq::text || ':' || NEW.kind || ':' || COALESCE(NEW.task_id, '')
    );
    RETURN NEW;
END;
$$;

CREATE TRIGGER trg_events_notify
    AFTER INSERT ON qm_core.events
    FOR EACH ROW EXECUTE FUNCTION qm_core.notify_event_insert();
```

Separate lightweight wake channels avoid waking unrelated listeners:
- `qm_events`: emitted on `qm_core.events` insert (`eventlog.go` long-poll
  waiters, `/v1/events` SSE/pollers, desk session wakeup).
- `qm_ticker`: emitted on new queued `jobs`, `delegations`, `outbox_messages`,
  `signals`, `resource_leases` release, or `tasks` status transitions so the
  ticker reacts in <10 ms instead of waiting up to `tick_seconds` (15 s).

**Mandatory durable-cursor rule (never rely on `NOTIFY` alone):**
`LISTEN/NOTIFY` is fire-and-forget: a restarting process, dropped connection,
or overflowed async notify queue misses notifications. Every consumer MUST
follow the **subscribe-then-catch-up** loop:

```text
1. Acquire dedicated pgx connection (not shared with query pool) -> `LISTEN qm_events`.
2. Immediately query `SELECT * FROM qm_core.events WHERE seq > $last_seq ORDER BY seq LIMIT $n`.
   (Subscribing BEFORE querying guarantees no event committed between catch-up and wait is lost.)
3. Process rows and advance durable cursor (or mint confidential `cur1.*` AEAD cursor encoding
   `(lineage, epoch, last_seq, scope_hash)` using the existing AES-256-GCM codec in `eventlog.go`).
4. Block on `conn.WaitForNotification(ctx)` with a bounded safety-net timer (e.g., 5 s) and
   automatic reconnect -> return to step 1 on any connection error.
```

This completely replaces `eventlog.go`'s `eventLogWaitPollInterval = 15ms`
cross-process polling loop while preserving exact `cur1.*` confidential scoped
cursor semantics (scoped callers still never see raw global `seq` or foreign
event counts).

---

## 4. CLI & ecosystem migration strategy

### 4.1 `quartermaster task` CLI surface vs thin `bd` compatibility shim

Quartermaster already owns workspace-resolving read commands (`quartermaster show`,
`quartermaster memory get` in `read.go`) and the guarded close path
(`quartermaster close` in `accept.go`). Moving tasks into Postgres completes
this into a first-class, workspace-independent CLI surface:

| Operation | New `quartermaster` surface | Transitional `bd` compat shim (`shims/bd`) |
|---|---|---|
| Show / list / ready / search | `quartermaster show <id> [--json]` (existing)<br>`quartermaster task list\|ready\|search ... [--json]` | `bd show`, `bd list`, `bd ready`, `bd search`, `bd blocked`, `bd children`, `bd stale`, `bd count`, `bd status` |
| Create / update / claim | `quartermaster task create\|update\|claim\|unclaim\|reopen` | `bd create`, `bd update [--claim\|--status\|...]`, `bd assign`, `bd unclaim`, `bd reopen`, `bd defer`, `bd undefer`, `bd priority` |
| Notes / labels / deps | `quartermaster task note\|label\|dep` | `bd note`, `bd comment`, `bd comments`, `bd label add\|remove`, `bd dep add\|remove`, `bd graph`, `bd link` |
| Memories | `quartermaster memory get\|set\|list\|delete` | `bd remember`, `bd recall`, `bd memories`, `bd forget` |
| Session bootstrap | `quartermaster task prime` | `bd prime` (renders task workflow context + memories directly from Postgres) |
| Close | `quartermaster close <id> --by ... --reason ...` (existing guarded gate) | `bd close` **refused fail-closed** with message pointing to `quartermaster close` (matching `bdproxy.go` today) |
| Admin / Dolt cmds | `quartermaster store init\|doctor\|backup\|restore-verify\|import\|query` | `bd dolt`, `bd sql`, `bd sync`, `bd init`, `bd gc`, `bd delete` **refused fail-closed** |

**Thin `bd` compatibility shim during cutover:**
Existing worker briefs, session hooks (`bd prime`), scripts, and operator
muscle memory invoke `bd`. Rather than forcing a flag-day rewrite of every
external hook before cutover, Quartermaster ships `quartermaster bd-compat` and
places a tiny `bd` wrapper in `$STATE_DIR/shims/bd` (reusing the exact PATH
shim mechanism already implemented in `shim.go` for `gh`, `pulumi`, and `tofu`):
- When `[store] backend = "postgres"` is active, `shims/bd` invokes
  `quartermaster bd-compat "$@"` which executes directly against Postgres as
  `qm_worker` and emits `bd`-compatible JSON/text output (`Task` field names
  `id`, `title`, `notes`, `description`, `status`, `priority`, `issue_type`,
  `assignee`, `labels`, `parent`, `dependencies`, `created_at`, `updated_at`,
  `closed_at`, `close_reason`).
- When `[store] backend = "legacy"` (or `QUARTERMASTER_STORE=legacy`),
  `shims/bd` transparently execs the real `bd` binary on `PATH` (skipping
  `shimDir()`), making rollback instant.
- Once hooks and prompts migrate to `quartermaster task` / `quartermaster memory`,
  the `bd` compat shim can be retired cleanly on a separate decision (D5).

### 4.2 `Store` interface design & trade-offs: `pgx/v5` vs optional SQLite fallback

A focused, domain-partitioned `Store` interface under `internal/store/`
decouples all Quartermaster callers from physical storage:

```go
package store

import (
    "context"
    "github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

type Store interface {
    Tasks() TaskStore
    Events() EventStore
    Runs() RunStore           // delegations, jobs, holds, answer claims
    Reviews() ReviewStore     // review loops & rounds
    Verify() VerifyStore      // verify marks & repo heads
    Distill() DistillStore    // distillation proposals & scan state
    Friction() FrictionStore  // secret-scrubbed friction reports
    Ops() OpsStore            // ticker snapshots, inbox, desk, outbox, autonomy,
                              // journal, leases, signals, messages, watches,
                              // timers, schedules, snoozes, source health,
                              // cards, plans, workflows, councils, tap nonces
    Authority() waitauthority.StorageBackend
    HealthCheck(ctx context.Context) error
    Close() error
}
```

**Dependency cost and backend trade-offs:**

| Option | `go.mod` & binary impact | Operational & architectural trade-offs |
|---|---|---|
| **A. `github.com/jackc/pgx/v5` (Postgres-only for new SQL store)** *(Accepted — D1/D2)* | Adds ~6 small pure-Go modules (`pgx/v5`, `pgpassfile`, `pgservicefile`, `puddle/v2`, `x/crypto`, `x/sync`, `x/text`), **zero CGo**, ~2–3 MiB binary delta; **deletes** ~2,482 LOC across `beads_mysql.go`, `beads_dolt.go`, `beads_cache.go`, `beads_authority.go`, `bdproxy.go` | Full binary protocol, parameterized queries, `pgxpool`, native `WaitForNotification`, Unix socket (`host=/run/...`), TLS 1.3 + mTLS, SCRAM-SHA-256, native roles/RLS. One SQL dialect to test and maintain. |
| **B. Postgres + optional SQLite fallback (`modernc.org/sqlite`) for zero-daemon OSS installs** | Adds `pgx/v5` **plus** `modernc.org/sqlite` (heavy transpiled C-to-Go runtime, ~10+ MiB binary bloat, slower builds) or CGo `mattn/go-sqlite3` (breaks static cross-compilation) | Doubles SQL migration & test surface (two DDL dialects, no `JSONB`/`TEXT[]`/native RLS/roles/cross-process `LISTEN/NOTIFY`, no remote worker TCP/mTLS). Recreates today's embedded-vs-server split where SQLite would have to fail closed (`503 unsupported_authority`) for `authoritative_v2` and fall back to polling for events. |
| **C. Hand-rolled pure-Go Postgres wire v3 client (zero new deps)** | Zero `go.mod` additions | Rebuilds `beads_mysql.go`'s maintenance burden: SCRAM-SHA-256 + channel binding, TLS 1.3 + client certs, connection pooling, prepared statements, `CopyFrom`, async `NotificationResponse` framing, and protocol edge cases — high bug surface for minimal savings. |

**Decision (D1, D2 — Accepted, 2026-12-09):** Adopt `github.com/jackc/pgx/v5`
and target **Postgres-only** for the new SQL `Store`, keeping the existing
legacy Dolt+state-dir backend behind `internal/store/legacy` strictly for
staged cutover and rollback. If casual zero-daemon OSS users later request a
no-Postgres mode, evaluate either an explicitly `local_store`-only SQLite
adapter (behind a build tag so default builds stay slim) or a one-command
`quartermaster store init` bootstrapper that provisions the user Postgres unit
automatically.

### 4.3 One-shot verified Dolt + state-dir importer (`quartermaster store import`)

Migration from Dolt + `~/.local/state/quartermaster/` to Postgres is a
deterministic, repeatable, fail-closed one-shot command:

```sh
quartermaster store import \
  --from-tasks /path/to/.beads \
  --from-state ~/.local/state/quartermaster \
  [--dry-run] [--verify-only]
```

**Execution & safety protocol:**

1. **Quiescence & snapshot integrity check:**
   - Refuses to run while live writers hold `ticker.pid`, executor socket, or
     headless lease (unless `--from-snapshot` points at a frozen copy).
   - Captures pre-import fingerprint: `.beads/last-touched`, Dolt `HEAD` commit
     hash (via read-only query or `.dolt/noms/manifest`), and state-dir file
     manifest (paths, sizes, mtimes). Re-checks after read; any mid-import
     mutation aborts the transaction cleanly with zero partial writes.
2. **Atomic import inside Postgres:**
   - Reads tasks, labels, dependencies, and `kv.memory.*` memories from Dolt
     (splitting `issues.notes` lines deterministically into ordered
     `task_notes` rows with `seq = 1..N` while preserving exact round-trip
     newline fidelity).
   - Reads `wait_authority_state` + `wait_authority_commits` (if present in
     server-mode Dolt) and normalizes into `qm_auth.*`.
   - Reads every state-dir store (`delegations/`, `jobs/`, `events/seg-*.jsonl`
     + `events/log.jsonl` + `events/meta.json`, `journal.jsonl`, `inbox/`,
     `desk/`, `outbox/`, `outbox-ledger.json`, `review-loops/`,
     `verify-state.json`, `distill/proposals.json`, `friction.jsonl`,
     `state.json`, `autonomy.json`, `autonomy-off`, `cards/`, `messages/`,
     `signals/`, `leases/`, `watches/`, `timers/`, `schedules.json`,
     `snooze.json`, `source-health.json`, `plans/`, `workflows/`, `councils/`,
     `tap/used.json`, `notify/`, `desktop/`, `coordinator/exec/decisions/`).
   - Preserves `events.seq` (`OVERRIDING SYSTEM VALUE` + `setval` to
     `latest_seq`) and bumps `schema_epoch` so pre-cutover `cur1.*` cursors
     expire cleanly with `cursor_expired` rather than silently misaligning.
   - Records an immutable row in `qm_core.store_import_runs` with source
     fingerprints, per-table counts, and parity hashes.
3. **Mandatory 3-tier parity certification (fails import on any mismatch):**
   - **Row-count parity:** exact count match for every entity class (open,
     active, closed tasks; labels; dependencies; memories; delegations &
     events; jobs, events, claims & holds; review loops & rounds; verify marks
     & repos; distill proposals; friction records; event log rows; journal
     entries; inbox/desk items; outbox entries; watches; timers; leases;
     signals; messages; plans; workflows; councils; authority records).
   - **Canonical content checksums:** reconstructs Go domain structs (`Task`,
     `Delegation`, `Job`, `ReviewLoopState`, `DistillProposal`,
     `FrictionRecord`, `TickerState`, `OutboxLedger`, `waitauthority.StateSnapshot`)
     from both the source and Postgres, computes canonical sorted-JSON SHA-256
     digests (and `waitauthority.ComputeStateRoot`), and asserts byte-for-byte
     equality.
   - **Behavioral & relational invariants:**
     - `SELECT id FROM qm_core.ready_tasks ORDER BY ...` matches `bd ready --json`
       exactly on the imported dataset.
     - Zero tasks with `status = 'closed'` missing `closed_at` or
       `close_admissions` (imported historical legacy closed tasks receive a
       tagged `import_legacy_closed` migration provenance record in
       `qm_auth.close_proofs` or `close_admissions = 1` recorded in the import
       audit so the table `CHECK` constraint holds uniformly without
       fabricating V2-Auth verifier proofs).
     - Zero duplicate `(task_id, head_sha)` review rounds or dangling active
       FKs (historical references to purged/deleted tasks are reported
       explicitly in the import report rather than silently dropped).
     - `qm_auth.commits` hash chain continuity verified end-to-end.

### 4.4 Explicit rollback plan

Cutover is **strictly non-destructive**:

- `.beads/` (Dolt) and `~/.local/state/quartermaster/` JSON/JSONL files are
  **never deleted or overwritten** by `store import` or during burn-in. Before
  enabling Postgres, `quartermaster store cutover` records a read-only archive
  marker (`pre-postgres-cutover-<timestamp>.manifest`) capturing checksums of
  the frozen legacy files.
- Backend selection lives in one explicit config key (`~/.config/quartermaster/config.toml`):
  ```toml
  [store]
  backend = "postgres" # "legacy" (default during rollout) | "postgres"
  ```
- **Rollback steps:**
  1. Stop `quartermaster ticker`, `quartermaster-executor.service`, and
     `quartermaster-headless.service`.
  2. Set `[store] backend = "legacy"` in `config.toml` (leaving `shims/bd` to
     delegate directly to the real `bd` binary, or remove `shims/bd`).
  3. Restart `dolt sql-server` (if stopped) and Quartermaster services.
  4. Leave `quartermaster-postgres.service` stopped (PGDATA preserved for
     forensic inspection).
- **Honest RPO / post-cutover delta policy:**
  - *Before any new live writes in Postgres (rehearsal / dry-run / immediate
    smoke failure):* **Zero data loss (RPO = 0)** — legacy files are identical
    to pre-cutover state.
  - *After live writes have occurred in Postgres during burn-in:* Rolling back
    directly to the frozen legacy snapshot would lose post-cutover deltas. To
    cover that window cleanly without introducing dual-write split-brain bugs,
    a companion `quartermaster store export-legacy --out <dir>` exports
    post-cutover task/note/memory deltas (as JSONL/commands) so an operator can
    either replay them into legacy Dolt or consciously discard a short test
    window. We explicitly avoid live dual-write shadow mode (Decision D8)
    because dual-writing reintroduces split-brain on partial failure.

### 4.5 Staged retirement of legacy code and Dolt

1. **Phase 0 (This RFC — Accepted, 2026-12-09):** All decisions `D1`–`D9`
   accepted with Option 1 defaults.
2. **Phase 1 (Postgres ops):** Land `systemd/quartermaster-postgres.service`,
   backup/restore-verify timers, and `quartermaster store init|doctor|backup|restore-verify`
   (`backend` remains `"legacy"` everywhere; zero behavior change).
3. **Phase 2 (`Store` abstraction + Postgres backend):** Introduce
   `internal/store/`, `internal/store/postgres/` with embedded SQL migrations,
   `qm_core`/`qm_auth`/`qm_views` roles & RLS, `PostgresAuthorityStore`, and
   `LISTEN/NOTIFY` event log; verify against ephemeral local `postgres` in CI.
4. **Phase 3 (Importer & CLI surface):** Ship `quartermaster task`,
   `quartermaster memory set|list|delete`, `quartermaster bd-compat` (`shims/bd`),
   `quartermaster query`, and `quartermaster store import --dry-run|--verify-only`.
   Rehearse import + parity certification against a snapshot copy of real data.
5. **Phase 4 (Opt-in cutover & burn-in):** Operator runs quiesced import,
   verifies 100% parity, flips `[store] backend = "postgres"`, and runs a
   **7–14 day burn-in** requiring:
   - Daily `pg_dump` backups green and at least two weekly `restore-verify`
     passes green.
   - Zero authority close-gate violations, zero cursor regressions, zero
     unexplained ticker/board latency regressions.
6. **Phase 5 (Default flip & legacy retirement):** Flip default store for new
   installations to `"postgres"`. In dedicated cleanup PRs, remove
   `beads_mysql.go`, `beads_dolt.go`, `beads_cache.go`, `DoltAuthorityStore`
   (`beads_authority.go`), legacy state-dir JSON/JSONL persistence paths, and
   (if retired under D4) `bdproxy.go` + `scripts/bd-shim`. Archive `.beads/`
   and decommission `dolt sql-server`.

---

## 5. Safe read-only SQL role & views for agent telemetry/history queries

### 5.1 Least-privilege `qm_readonly` role hardening

Agents and operators frequently need historical answers ("which tasks hit ≥3
review rounds last week?", "what are the top recurring friction fingerprints?",
"median time in `needs_me` by label?") without risking writes, runaway queries,
or exposure of auth nonces/secrets.

```sql
CREATE ROLE qm_readonly LOGIN
    NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT;

-- Strict resource and read-only session guardrails enforced by PostgreSQL itself
ALTER ROLE qm_readonly SET default_transaction_read_only = on;
ALTER ROLE qm_readonly SET statement_timeout = '5s';
ALTER ROLE qm_readonly SET idle_in_transaction_session_timeout = '10s';
ALTER ROLE qm_readonly SET lock_timeout = '1s';
ALTER ROLE qm_readonly SET work_mem = '8MB';
ALTER ROLE qm_readonly SET temp_file_limit = '64MB';
ALTER ROLE qm_readonly SET search_path = qm_views, pg_catalog;

-- Zero privileges on base schemas, authority tables, or system activity views
REVOKE ALL ON SCHEMA public, qm_core, qm_auth FROM qm_readonly;
REVOKE ALL ON ALL TABLES IN SCHEMA qm_core, qm_auth FROM qm_readonly;
GRANT USAGE ON SCHEMA qm_views TO qm_readonly;
```

### 5.2 Secret-safe curated views (`qm_views`)

All views in `qm_views` are owned by `qm_owner` (`security_invoker = false`,
so `qm_readonly` can query curated projections without holding `SELECT` on any
raw `qm_core` or `qm_auth` table) and declare **`WITH (security_barrier = true)`**
so untrusted predicates cannot leak filtered rows via side-effect errors.

**Strict exclusion list — NEVER exposed in `qm_views`:**
- Local key material (`tap/secret`, `events/cursor.key` — not even stored in Postgres).
- Replay nonces and challenge secrets (`qm_core.tap_used_nonces`,
  `qm_auth.challenges.nonce`, `qm_auth.challenges.bindings_json`,
  `qm_auth.challenges.expected_successor_terms_bytes`).
- Raw idempotency response caches (`qm_auth.idempotency_keys.response_json`)
  and raw `qm_auth.receipts` / `qm_auth.decisions` payloads (which can contain
  scoped operator text or internal digests).
- Raw `qm_core.events.payload` blobs (omitted from `qm_views.events_v` so
  scoped or confidential event payloads never leak to `qm_readonly`).
- Unscrubbed credentials/query strings: note and journal views pass free-text
  fields through a deterministic `qm_core.redact_text(TEXT)` helper (matching
  `sanitizeFrictionText` in `friction.go`: stripping URL query strings, tap
  URLs, bearer/API tokens, and PEM blocks) or project pre-scrubbed columns.

**Curated view catalog:**

```sql
CREATE SCHEMA qm_views;

CREATE OR REPLACE VIEW qm_views.tasks_v WITH (security_barrier = true) AS
SELECT t.id, t.title, t.status, t.priority, t.issue_type, t.bead_kind,
       t.assignee, t.parent_id, t.incarnation, t.defer_until, t.pinned,
       t.close_reason, t.closed_at, t.created_at, t.updated_at,
       COALESCE(
           (SELECT array_agg(l.label ORDER BY l.label)
            FROM qm_core.task_labels l WHERE l.task_id = t.id),
           '{}'::text[]
       ) AS labels
FROM qm_core.tasks t
WHERE NOT t.ephemeral AND NOT t.is_template;

CREATE OR REPLACE VIEW qm_views.task_notes_v WITH (security_barrier = true) AS
SELECT n.id, n.task_id, n.seq, n.actor,
       qm_core.redact_text(n.body) AS body_redacted,
       n.created_at
FROM qm_core.task_notes n;

CREATE OR REPLACE VIEW qm_views.task_dependencies_v WITH (security_barrier = true) AS
SELECT task_id,
       COALESCE(depends_on_task_id, depends_on_external) AS depends_on_id,
       (depends_on_external IS NOT NULL) AS is_external,
       dep_type,
       created_at
FROM qm_core.task_dependencies;

CREATE OR REPLACE VIEW qm_views.memories_v WITH (security_barrier = true) AS
SELECT key, qm_core.redact_text(value) AS value_redacted, updated_by, updated_at
FROM qm_core.memories;

CREATE OR REPLACE VIEW qm_views.runs_v WITH (security_barrier = true) AS
SELECT id, 'delegation'::text AS run_kind, ''::text AS verb, task_id, ''::text AS target,
       state, terminal, canceled, created_by AS actor,
       qm_core.redact_text(summary) AS summary_redacted,
       created_at, updated_at, finished_at,
       EXTRACT(EPOCH FROM (COALESCE(finished_at, now()) - created_at))::bigint AS duration_seconds
FROM qm_core.delegations
UNION ALL
SELECT id, 'job'::text AS run_kind, verb, task_id, target,
       state, terminal, canceled, COALESCE(request_json->>'by', '') AS actor,
       ''::text AS summary_redacted,
       created_at, updated_at, finished_at,
       EXTRACT(EPOCH FROM (COALESCE(finished_at, now()) - created_at))::bigint AS duration_seconds
FROM qm_core.jobs;

CREATE OR REPLACE VIEW qm_views.review_loops_v WITH (security_barrier = true) AS
SELECT task_id, reviewer_task_id, reviewer_role, state, current_round,
       max_rounds, last_head_sha, passed_head_sha, escalated_at, updated_at
FROM qm_core.review_loops;

CREATE OR REPLACE VIEW qm_views.review_rounds_v WITH (security_barrier = true) AS
SELECT task_id, round, head_sha, pr_url, reviewer_role, verdict,
       jsonb_array_length(findings_json) AS finding_count,
       requested_at, verdict_at,
       EXTRACT(EPOCH FROM (verdict_at - requested_at))::bigint AS turnaround_seconds
FROM qm_core.review_rounds;

CREATE OR REPLACE VIEW qm_views.friction_v WITH (security_barrier = true) AS
SELECT id, at, category, summary, detail, tool, task_id, role, source, fingerprint
FROM qm_core.friction_reports;

CREATE OR REPLACE VIEW qm_views.distill_proposals_v WITH (security_barrier = true) AS
SELECT id, kind, status, class, signal, normalized_key, summary, occurrences,
       first_seen, last_seen, source_tasks, approved_at, applied_at, dismissed_at
FROM qm_core.distill_proposals;

CREATE OR REPLACE VIEW qm_views.journal_v WITH (security_barrier = true) AS
SELECT id, at, kind, task_id, class, action, amount, pass,
       qm_core.redact_text(text) AS text_redacted
FROM qm_core.journal_entries;

CREATE OR REPLACE VIEW qm_views.events_v WITH (security_barrier = true) AS
SELECT seq, kind, task_id, run_id, actor, created_at
FROM qm_core.events;

CREATE OR REPLACE VIEW qm_views.verify_marks_v WITH (security_barrier = true) AS
SELECT task_id, task_updated_at, main_head_sha, line, acted, rejected_count, full_at, checked_at
FROM qm_core.verify_marks;

CREATE OR REPLACE VIEW qm_views.source_health_v WITH (security_barrier = true) AS
SELECT source, state, last_ok_at, last_error_at, last_error, consecutive_failures, bookmark_frozen
FROM qm_core.source_health;

-- Coarse, non-sensitive authority posture only (zero nonces, zero challenges, zero raw receipts)
CREATE OR REPLACE VIEW qm_views.authority_summary_v WITH (security_barrier = true) AS
SELECT i.installation_id, i.mode, i.barrier_state, i.commit_pos, i.fence_term,
       i.continuity_proved, i.updated_at,
       (SELECT count(*) FROM qm_auth.decisions d WHERE d.state = 'open') AS open_decisions,
       (SELECT count(*) FROM qm_auth.obligations o WHERE o.state = 'pending') AS pending_obligations
FROM qm_auth.installations i;

GRANT SELECT ON ALL TABLES IN SCHEMA qm_views TO qm_readonly;
```

### 5.3 Safe CLI & agent query ergonomics

Agents and operators query history through a dedicated CLI subcommand (and
optional MCP read tool `qm_query` in a later slice):

```sh
quartermaster query "SELECT category, fingerprint, count(*) AS n, min(summary)
                     FROM friction_v WHERE at >= now() - interval '14 days'
                     GROUP BY 1, 2 ORDER BY n DESC LIMIT 10" --format json
```

`quartermaster query` enforces four layers of defense:
1. Connects strictly as `qm_readonly` over the local Unix socket (never passes
   connection strings or privileged roles to callers).
2. Wraps execution in `BEGIN READ ONLY` with client-side context deadline
   matching `statement_timeout = 5s`.
3. Caps returned rows (`--limit`, default `200`, max `1000`) and serialized
   output bytes (`256 KiB` cap) so accidental broad scans cannot flood an
   agent's context window.
4. Direct `psql "service=qm-readonly"` (via `~/.config/quartermaster/pg/pg_service.conf`)
   remains available for operators doing interactive SQL exploration under the
   exact same `qm_readonly` constraints.

---

## 6. Decisions & PR-sized implementation slices

### 6.1 Decisions (accepted, 2026-12-09)

**Decision Status: Accepted (2026-12-09).** All nine decisions (`D1`–`D9`) are
accepted with Option 1 (recommended defaults):

| # | Decision | Options | Accepted (2026-12-09) | Why |
|---|---|---|---|---|
| **D1** | **New SQL store backend scope** | **1.** Postgres-only for the new SQL store (legacy Dolt+state-dir kept during cutover)<br>**2.** Postgres + optional SQLite (`modernc.org/sqlite`) fallback for casual zero-daemon OSS installs | **Accepted — Option 1: Postgres-only new SQL store** (legacy Dolt+state-dir kept during cutover) | Avoids maintaining two SQL dialects, heavy `modernc.org/sqlite` bloat (~10+ MiB), and recreating today's embedded-vs-server authority split. A build-tagged `local_store`-only SQLite adapter can be evaluated later if OSS demand justifies it. |
| **D2** | **Go Postgres driver** | **1.** `github.com/jackc/pgx/v5` (`pgxpool` + `WaitForNotification`)<br>**2.** Hand-rolled pure-Go PG wire v3 client (zero new deps) | **Accepted — Option 1: `github.com/jackc/pgx/v5`** | ~6 small pure-Go modules, zero CGo, battle-tested SCRAM/TLS/pooling/`LISTEN`, and lets us delete ~2,482 LOC of custom MySQL/cache/proxy code. |
| **D3** | **Local Postgres OS user & auth model** | **1.** Single-UID `systemd --user` with Unix socket + `peer`/`pg_ident` by default; optional dedicated service UID / SCRAM for separate-UID `authoritative_v2` custody<br>**2.** Require dedicated OS service UID + SCRAM passwords on every install | **Accepted — Option 1: Single-UID `systemd --user` `peer`/`pg_ident` default + optional dedicated UID/SCRAM for `authoritative_v2`** | Keeps local workstation setup zero-password and frictionless while preserving strict OS-level privilege separation when `[authority] configured_operator_uid` is provisioned. |
| **D4** | **Remote worker host DB access** | **1.** Direct Tailnet TLS 1.3 + mTLS (`clientcert=verify-full`, per-host cert → `qm_worker`), keeping re-targeted `bd-proxy` as opt-in fallback<br>**2.** Keep SSH `bd-proxy` (re-targeted to Postgres) as the only remote path | **Accepted — Option 1: Tailnet TLS 1.3 mTLS with `bd-proxy` opt-in fallback** | Eliminates custom shell splitting (`splitCommand`) and 40-subcommand allowlist drift; Postgres roles + RLS enforce boundaries natively with per-host cert revocation and ~2–5 ms latency. |
| **D5** | **Task CLI surface & `bd` compatibility lifecycle** | **1.** Add first-class `quartermaster task` / `quartermaster memory` AND ship a thin `shims/bd` (`quartermaster bd-compat`) during cutover, deprecating the shim after burn-in<br>**2.** Flag-day switch to `quartermaster task` only (no `bd` shim) | **Accepted — Option 1: `quartermaster task`/`memory` CLI + thin `shims/bd` compat shim during cutover** | Prevents breaking existing hooks (`bd prime`), scripts, and worker prompts on cutover day while keeping `bd close` fail-closed. |
| **D6** | **Task notes schema** | **1.** Normalized `qm_core.task_notes (task_id, seq, actor, body, created_at)` rows with compatibility newline serializer<br>**2.** Single `notes TEXT` column mirroring Dolt `issues.notes` | **Accepted — Option 1: Normalized `qm_core.task_notes` rows** | Gives every note an immutable timestamp, actor, and sequence number; eliminates concurrent string-concatenation races while preserving full `Task.Notes` read compatibility. |
| **D7** | **H2 rollback-independent Witness placement (`authoritative_v2`)** | **1.** Keep `waitauthority.Witness` outside PGDATA (separate append-only witness log/failure domain)<br>**2.** Store witness commits inside Postgres only | **Accepted — Option 1: External `waitauthority.Witness` outside PGDATA** | A table inside PGDATA cannot detect a filesystem snapshot rollback of PGDATA itself; keeping `Witness` external preserves H2 restore-continuity proofs (`internal/waitauthority/restore.go`). |
| **D8** | **Cutover & rollback strategy** | **1.** Quiesced one-shot verified import (`store import --verify`) + dry-run rehearsal + config flip + 7–14 day burn-in keeping frozen legacy archives intact (+ `store export-legacy` escape hatch)<br>**2.** Live dual-write shadow mode writing both Dolt/state-dir and Postgres | **Accepted — Option 1: Quiesced verified one-shot import + 7–14d burn-in with frozen legacy archives** | Live dual-write reintroduces split-brain on partial failures; quiesced verified import with frozen legacy archives gives deterministic parity proof and clean rollback. |
| **D9** | **Cryptographic key storage (`tap/secret`, `events/cursor.key`)** | **1.** Keep local `0600` files outside PGDATA (never in `pg_dump` backups)<br>**2.** Store keys inside a Postgres table | **Accepted — Option 1: Local `0600` tap/cursor keys outside PGDATA** | Ensures `pg_dump` archives never contain live HMAC tap-signing or AEAD cursor-decryption keys. |

### 6.2 Dependency-ordered, file-disjoint implementation PR slices

Each slice is scoped to one reviewable PR with disjoint file ownership where
parallel execution is useful, explicit dependencies, and a mechanical
verification gate:

```text
PR 1 (ops/units) ──────┐
                       ├──► PR 3 (PG schema + 6 roles + migrations)
PR 2 (Store interface) ┘         │
                                 ├──► PR 4 (PG TaskStore + task CLI + bd-compat shim)
                                 ├──► PR 5 (PG waitauthority.StorageBackend + RLS close gate)
                                 ├──► PR 6 (PG EventStore + LISTEN/NOTIFY + cur1.* cursors)
                                 └──► PR 7 (PG Runs/Reviews/Verify/Distill/Friction/Ops stores)
                                           │
                                 ┌─────────┴─────────┐
                                 ▼                   ▼
                            PR 8 (qm_views +    PR 9 (Verified Dolt + state-dir
                                  qm query)           importer + export-legacy)
                                 └─────────┬─────────┘
                                           ▼
                                      PR 10 (Config wiring `[store] backend = "postgres"`
                                             + E2E cutover & rollback suite)
                                           │
                                           ▼  [7–14 day burn-in + backup/restore-verify passes]
                                      PR 11 (Remote worker Tailnet mTLS + optional bd-proxy retirement)
                                           │
                                           ▼
                                      PR 12 (Retire beads_mysql/dolt/cache/authority & legacy JSON/JSONL)
```

| PR | Scope | Owned files / packages | Depends on | Verification gate |
|---|---|---|---|---|
| **PR 1** | Dedicated `systemd --user` Postgres unit, backup & restore-verify timers, `quartermaster store init\|doctor\|backup\|restore-verify` | `systemd/quartermaster-postgres.service`, `systemd/quartermaster-pg-backup.{service,timer}`, `systemd/quartermaster-pg-restore-verify.{service,timer}`, `launchd/*postgres*`, `store_ops.go`, `store_ops_test.go` | Accepted (D1–D9) | Integration test spinning up ephemeral `initdb --data-checksums` + `postgres`, verifying `fsync=on` fail-closed preflight, `pg_dump` + `restore-verify`, and `SIGINT` fast shutdown |
| **PR 2** | `internal/store/` interfaces + thin `internal/store/legacy/` wrapper over current Dolt/state-dir code (zero behavior change) | `internal/store/*.go`, `internal/store/legacy/*.go` | Accepted (D1) | `go test ./...` green with zero behavioral diff |
| **PR 3** | Add `pgx/v5` to `go.mod`, embedded SQL migration runner (`qm_core`, `qm_auth`, `qm_views`), 6-role bootstrap, RLS & close-guard DDL, durability preflight on open | `go.mod`, `go.sum`, `internal/store/postgres/db.go`, `internal/store/postgres/migrations/*.sql`, `internal/store/postgres/migrate_test.go` | PR 1, PR 2 (D2, D3) | Ephemeral Postgres test: migrations apply cleanly, idempotent re-run, `fsync=off` rejected fail-closed, role privilege & RLS negative tests pass |
| **PR 4** | Postgres `TaskStore` (`tasks`, `task_notes`, `task_labels`, `task_dependencies`, `memories`, `ready_tasks`), `quartermaster task` + `quartermaster memory` write commands, and `shims/bd` (`quartermaster bd-compat`) | `internal/store/postgres/tasks.go`, `task_cmd.go`, `bdcompat.go`, `shim.go` (bd shim entry), tests | PR 3 (D5, D6) | Round-trip JSON parity tests against `Task` wire shape; `bd close` / `bd sql` refused; `qm_worker` cannot close or drop triggers |
| **PR 5** | Postgres `waitauthority.StorageBackend` replacing monolithic `state_json` with normalized `qm_auth.*` tables + storage-level close gate | `internal/store/postgres/authority.go`, `internal/store/postgres/authority_test.go`, `tests/waitcutover/` adapter | PR 3 (D7) | Full `internal/waitauthority` + `tests/waitcutover` qualification suite passes against ephemeral Postgres (all 5 active statuses, G0–G8 goldens, raw SQL close/insert bypass rejected) |
| **PR 6** | Postgres `EventStore` (`qm_core.events`) + `LISTEN/NOTIFY` reactive wakeups + subscribe-then-catch-up + `cur1.*` AEAD cursor continuity | `internal/store/postgres/events.go`, `internal/store/postgres/listen.go`, `eventlog.go` adapter, tests | PR 3 | Cross-process wakeup latency <50 ms without 15 ms polling; missed-notification recovery after forced disconnect; scoped `cur1.*` confidentiality tests pass |
| **PR 7** | Postgres `RunStore`, `ReviewStore`, `VerifyStore`, `DistillStore`, `FrictionStore`, and `OpsStore` (all remaining operational tables) | `internal/store/postgres/{runs,reviews,verify,distill,friction,ops}.go`, tests | PR 3 | Per-store behavioral parity suite against existing unit tests (`delegations_test.go`, `job_test.go`, `reviewloop_test.go`, `verify_test.go`, `distill_test.go`, `friction_test.go`, `outbox_ledger_test.go`, `leases_test.go`, `autonomy_test.go`) |
| **PR 8** | Curated `qm_views.*` (`security_barrier = true`), `qm_core.redact_text`, `qm_readonly` role enforcement, and `quartermaster query` CLI | `internal/store/postgres/migrations/*_views.sql`, `query_cmd.go`, `query_cmd_test.go` | PR 4–PR 7 | Negative privilege tests: `qm_readonly` cannot write, cannot `SELECT` from `qm_core`/`qm_auth`, hits `statement_timeout`, and sees redacted notes/zero nonces |
| **PR 9** | Verified one-shot importer (`quartermaster store import [--dry-run|--verify-only]`) + `quartermaster store export-legacy` rollback helper | `internal/store/importer/*.go`, `store_import_cmd.go`, `store_import_test.go` | PR 4–PR 7 (D8) | Fixture + real-snapshot dry-run import passes 100% row-count, canonical SHA-256 checksum, `ready_tasks`, and `ComputeStateRoot` parity; mid-import mutation aborts cleanly |
| **PR 10** | `[store]` config wiring (`backend = "legacy" \| "postgres"`), end-to-end ticker/board/executor/tap wiring, and cutover runbook docs | `config.go`, `main.go`, `ticker.go`, `tapapi.go`, `docs/configuration.md`, cutover E2E tests | PR 8, PR 9 | Full `go test ./...` passes under both `legacy` and `postgres` store modes; rollback toggle verified cleanly |
| **PR 11** | Optional Tailnet TLS 1.3 + mTLS remote worker Postgres config, host cert bootstrap/revocation helpers, and optional `bd-proxy` deprecation | `hosts.go`, `store_tls.go`, `docs/design/worker-hosts.md` update, tests | PR 10 (D4) | mTLS integration test: valid host cert maps to `qm_worker` (cannot close); revoked cert in CRL rejected; non-Tailnet IP rejected |
| **PR 12** | Post-burn-in legacy retirement: delete `beads_mysql.go`, `beads_dolt.go`, `beads_cache.go`, `beads_authority.go`, legacy state-dir JSON/JSONL persistence, and (if approved) `bdproxy.go` / `scripts/bd-shim` | Legacy file deletions + `internal/store/legacy/` removal + doc updates | PR 10 + 7–14d burn-in | Full test suite + live `store doctor` + `restore-verify` green with zero `bd`/Dolt runtime dependency |
