# Live PostgreSQL store restore procedure

This runbook restores Quartermaster's dedicated PostgreSQL store into `PGDATA`
while preserving the keys and configuration kept outside `PGDATA`, verifying
row-level parity, and restarting services.

## Restore modes and RPO

| Mode | Artifacts used | RPO | When to use |
|---|---|---|---|
| **Physical WAL/PITR (`store recover`)** | Base backup (`store basebackup`) + contiguous archived WAL (`store wal`) | Bounded by the last verified archived WAL frontier (`store wal status --ack-lsn ...`, typically seconds under `archive_timeout`, default 60s). **No finite RPO if archiving is failing or lagging.** | Preferred for volume loss or point-in-time recovery when a verified base backup and contiguous WAL cover the target. See [docs/store-physical-recovery.md](store-physical-recovery.md). |
| **Logical dump restore (`store restore`, quiesced backup)** | Verified `.dump` + `.sha256` + `.parity.json` taken while quiesced | **RPO = 0** relative to the quiesced snapshot. Every `qm_core` table is row-parity-proved at backup time. | Returning to a known quiesced checkpoint, or restoring when physical WAL is unavailable. |
| **Logical dump restore (`store restore`, daily timer backup)** | Verified `.dump` + `.sha256` + `.parity.json` from `quartermaster-pg-backup.timer` (daily `03:30:00`) | **Up to ~24 hours** (the dump snapshot's `captured_at`). Later writes are lost unless physical WAL recovery covers them. | Last-resort logical recovery when the operator accepts the snapshot boundary. |

A logical `store backup` captures one consistent `REPEATABLE READ READ ONLY`
snapshot (`pg_export_snapshot()` + `pg_dump --snapshot=...`) together with a
row-parity manifest (`<archive>.parity.json`) covering every base table in
`qm_core`. It cannot replay later WAL. After restoring a dump that is behind the
last writes, events, jobs, delegations, outbox entries, leases and tap nonces
written after the snapshot are gone; review them before restarting automation.

## Files preserved outside `PGDATA`

This state is never in `pg_dump` archives and never modified by `store restore`
or `store recover`:

- **Keys (`0600`):**
  - `<state>/tap/secret`: approval tap signing key
  - `<state>/events/cursor.key`: event cursor key
- **Managed PostgreSQL configuration (`0700` / `0600`):**
  - `<config-dir>/pg/postgresql.conf`, `pg_hba.conf`, `pg_ident.conf`, `pg_service.conf`
  - `<config-dir>/pg/cluster.json` (installation identity, WAL archive and backup paths)
  - `<config-dir>/pg/certs/` (Tailnet TLS 1.3 CA, server certificate, CRL, `tls.json`)
- **Backup and WAL repositories:**
  - `--backup-dir` (`.dump`, `.dump.sha256`, `.dump.parity.json`, and `base/` physical backups)
  - `--archive-dir` (archived WAL segments and timeline history)

Never copy keys into `PGDATA`, and never roll them back alongside a database
restore.

## Backup-time row-parity manifest and `store restore-verify`

Every `quartermaster store backup` writes three `0600` files (the manifests are
synced before the `.dump` is renamed into place):

1. `<archive>.dump`: custom-format compressed `pg_dump` archive.
2. `<archive>.dump.sha256`: SHA-256 of the `.dump`.
3. `<archive>.dump.parity.json`: a `quartermaster-store-backup-parity/v1`
   manifest from the **same snapshot** as `pg_dump`. It records the archive
   binding, the store identity and schema head, and exact per-table row counts
   and order-independent content digests for every base table in `qm_core`,
   plus the aggregate `tables_sha256`.

`quartermaster store restore-verify` fails unless every check passes in a fresh
throwaway PostgreSQL cluster:

- The `.sha256` digest matches the `.dump`.
- `.parity.json` exists (symlinks refused), parses strictly, matches the archive
  and passes its `tables_sha256` self-check.
- `pg_restore --exit-on-error --single-transaction` succeeds.
- The `qm_core.schema_migrations` head matches live PostgreSQL (unless `--offline`).
- Every FK and CHECK constraint validates.
- Every `qm_views.*` view runs under `qm_readonly` with the base schemas denied.
- **Row parity (`row_parity`):** every `qm_core` table matches the manifest's
  table set, row counts, digests and identity metadata.

Archives taken before migration 11 also contain the retired `qm_auth` schema;
`restore-verify` still checks its hash chain and row parity.

## Step-by-step live restore

### 1. Quiesce writers and stop services

```bash
quartermaster ticker stop
quartermaster desk daemon stop          # if the background desk daemon is running
systemctl --user stop quartermaster-executor.service 2>/dev/null || true
# The web server, when [tap] standalone = true runs it as its own service
# (otherwise it stopped with the ticker):
systemctl --user stop quartermaster-tap.service 2>/dev/null || true
# Stop the approval tap server and any headless services or workers.
```

Then stop PostgreSQL cleanly:

```bash
# Linux (systemd --user):
systemctl --user stop quartermaster-postgres.service
# macOS (launchd):
# launchctl bootout gui/$(id -u)/com.travisjeffery.quartermaster.postgres
```

Confirm no postmaster is still running or listening on the store socket.

### 2. Verify outside-`PGDATA` state and the chosen archive

Confirm the keys and managed config are present (do not print secrets):

```bash
ls -ld ~/.config/quartermaster/pg ~/.local/state/quartermaster/tap/secret ~/.local/state/quartermaster/events/cursor.key
```

Verify the archive before touching `PGDATA`:

- **Logical `.dump`:**
  ```bash
  quartermaster store restore-verify --file /path/to/quartermaster-<timestamp>.dump --offline
  ```
  Continue only if it exits `0`. The default output counts the checks and spells out any failure; add `--json` when you want each check by name (`row_parity` included).
- **Physical WAL/PITR:** run the isolated drill first
  ([docs/store-physical-recovery.md](store-physical-recovery.md)):
  ```bash
  quartermaster store recover --base <BASE_ID> --target-timeline <N> --target-lsn <X/Y> --drill
  ```

### 3. Retire the old `PGDATA` and restore into a fresh one

Keep the old `PGDATA` for inspection:

```bash
mv ~/.local/share/quartermaster/pg/pg18 ~/.local/share/quartermaster/pg/pg18.retired-$(date -u +%Y%m%dT%H%M%SZ)
```

- **Path A, logical `.dump` (`quartermaster store restore`):**
  ```bash
  quartermaster store restore --file /path/to/quartermaster-<timestamp>.dump
  # or into a fresh directory on a replacement mount:
  # quartermaster store restore --file /path/to/quartermaster-<timestamp>.dump --into /mnt/replacement/pgdata
  ```
  `store restore` refuses an existing destination, a running postmaster on the
  target socket, a cross-installation archive, and any destination overlapping
  config, state keys, backups or the WAL archive. It stages `initdb
  --data-checksums`, bootstraps the store roles, runs `pg_restore
  --exit-on-error --single-transaction` on a private postmaster with
  `archive_mode=off`, stamps the database ownership comment, verifies
  constraints, `qm_views` and full row parity against `.parity.json`, shuts
  down cleanly and renames the verified directory into `PGDATA` (`0700`). It
  **does not start PostgreSQL**.
- **Path B, physical base backup + WAL (`quartermaster store recover`):**
  ```bash
  quartermaster store recover --base <BASE_ID> --target-timeline <N> --target-lsn <X/Y>
  ```
  See [docs/store-physical-recovery.md](store-physical-recovery.md) for
  `--target-latest`, `--into`, promotion checks and the `ALTER SYSTEM RESET`
  cleanup.

### 4. Check the restored cluster in maintenance-only isolation

Start PostgreSQL on a private Unix socket with `listen_addresses=''` and the
local-only peer `pg_hba.conf`, with TCP/TLS and `archive_mode` off:

```bash
SOCKET_DIR="${XDG_RUNTIME_DIR:+$XDG_RUNTIME_DIR/qm-pg}"
SOCKET_DIR="${SOCKET_DIR:-/tmp/qm-pg-$(id -u)}"
install -d -m 0700 "$SOCKET_DIR"
pg_ctl -D ~/.local/share/quartermaster/pg/pg18 \
  -l /tmp/qm-restore-maint.log -w -t 30 \
  -o "-c listen_addresses='' -c unix_socket_directories='${SOCKET_DIR}' -c unix_socket_permissions=0700 -c port=5432 -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c archive_mode=off" \
  start
```

For Path B, wait until `SELECT pg_is_in_recovery()` returns `false`, then
remove `restore_command` and each `recovery_target*` setting with individual
`ALTER SYSTEM RESET` statements.

Spot-check the data (for example `SELECT status, count(*) FROM qm_core.tasks
GROUP BY status`), then apply any pending migrations to a restore from an older
build:

```bash
quartermaster store migrate --socket-dir "$SOCKET_DIR"
```

### 5. Restart PostgreSQL and services

1. Stop the maintenance postmaster:
   ```bash
   pg_ctl -D ~/.local/share/quartermaster/pg/pg18 -m fast -w -t 30 stop
   ```
2. **Prepare managed configuration and the WAL archive directory:**
   - **Path A with WAL archiving:** `store restore` ran a fresh `initdb`, so the
     cluster starts a new `system_identifier` at Timeline 1. The archiver
     refuses to overwrite the old cluster's `000000010000000000000001.gz`, which
     would wedge archiving. Keep the old archive, create a fresh one on a
     separate device and update managed config (`store init --force-config`
     keeps the restored `PGDATA`):
     ```bash
     quartermaster store init \
       --archive-dir /mnt/backup/qm/wal-restored-$(date -u +%Y%m%dT%H%M%SZ) \
       --backup-dir <BACKUP_DIR> \
       --force-config
     ```
   - **Path B, or lost managed config:** regenerate it with `quartermaster store
     init` using the same layout and archive flags.
3. Start PostgreSQL through its service manager, with Quartermaster services
   still stopped:
   ```bash
   # Linux (systemd --user):
   systemctl --user start quartermaster-postgres.service
   # macOS (launchd):
   # launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.travisjeffery.quartermaster.postgres.plist
   ```
4. Verify durability, ownership and WAL archiving:
   ```bash
   quartermaster store doctor --require-identity
   ```
5. Review tripped breakers (`quartermaster profile`) before resuming automation.
6. Restart services and smoke-check:
   ```bash
   quartermaster ticker start
   systemctl --user start quartermaster-executor.service 2>/dev/null || true
   quartermaster task list
   quartermaster query "SELECT status, count(*) FROM qm_views.tasks_v GROUP BY status"
   ```
7. Take a fresh baseline:
   ```bash
   quartermaster store backup --tag post-restore
   quartermaster store restore-verify
   # with WAL archiving, also a base backup on the new archive/timeline:
   quartermaster store basebackup
   ```
