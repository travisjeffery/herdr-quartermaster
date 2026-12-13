# Live PostgreSQL store restore procedure

This runbook documents the end-to-end procedure to restore Quartermaster's
dedicated PostgreSQL store into `PGDATA` while preserving all outside-`PGDATA`
keys, configuration, and custody state, verifying row-level parity, clearing
the restore/reopen barrier and authority witness, and restarting services.

Prefer fixing forward or restoring PostgreSQL over rolling back to `legacy`
whenever PostgreSQL can be restored cleanly. Rolling back to `legacy` after
PostgreSQL-era writes is lossy by design (see
[docs/configuration.md](configuration.md#rollback-runbook-postgres--legacy)).

## Restore modes and explicit RPO statement

Quartermaster supports two PostgreSQL restore paths. Choose the path that
matches the failure mode and available artifacts:

| Mode | Artifacts used | RPO | When to use |
|---|---|---|---|
| **Physical WAL/PITR (`store recover`)** | Base backup (`store basebackup`) + contiguous archived WAL (`store wal`) | Bounded by the last verified archived WAL frontier (`store wal status --ack-lsn ...`, typically seconds under active `archive_timeout`, default 60s). **No finite media-loss RPO bound if archiving is failing or lagging.** | Preferred for volume loss or point-in-time recovery whenever a verified base backup and contiguous WAL cover the target. See [docs/store-physical-recovery.md](store-physical-recovery.md). |
| **Logical dump restore (`store restore`, on-demand quiesced backup)** | Verified `.dump` + `.sha256` + `.parity.json` taken while quiesced (e.g., pre-cutover restore point) | **RPO = 0** relative to the quiesced backup snapshot. Every table in `qm_core` and `qm_auth` is row-parity-proved at backup time. No post-dump WAL replay. | Returning to a known quiesced checkpoint (such as the mandatory pre-flip cutover backup) or restoring a cluster when physical WAL is unavailable. |
| **Logical dump restore (`store restore`, daily timer backup)** | Verified `.dump` + `.sha256` + `.parity.json` from `quartermaster-pg-backup.timer` (daily `03:30:00`) | **RPO up to ~24 hours** (age of the chosen dump's MVCC snapshot `captured_at`). Writes committed after that snapshot are lost unless covered by physical WAL recovery (or witnessed redo replay for sealed authority commits alone). | Last-resort logical recovery when physical WAL recovery is unavailable and the operator explicitly accepts the snapshot boundary. |

**Important logical-dump boundary:** A logical `store backup` captures one
consistent `REPEATABLE READ READ ONLY` MVCC snapshot (`pg_export_snapshot()` +
`pg_dump --snapshot=...`) together with a companion row-parity manifest
(`<archive>.parity.json`) covering every base table in `qm_core` and `qm_auth`.
It cannot replay later WAL segments. After restoring any logical dump that is
behind the last acknowledged writes, the same post-snapshot hazards apply for
the uncovered gap (dropped events, jobs/delegations, outbox ledger entries,
leases, and tap nonces), which is why the restore/reopen barrier refuses to
reopen writers without frontier and delivery verification.

## Files preserved outside `PGDATA`

The following state lives strictly outside `PGDATA` and is **never** included
in `pg_dump` archives and **never** modified or overwritten by `store restore`
or `store recover`:

- **Cryptographic keys (`0600`):**
  - `<state>/tap/secret` — approval tap signing key
  - `<state>/events/cursor.key` — confidential `cur1.*` event cursor key
- **Managed PostgreSQL configuration and custody metadata (`0700` / `0600`):**
  - `<config-dir>/pg/postgresql.conf`, `pg_hba.conf`, `pg_ident.conf`, `pg_service.conf`
  - `<config-dir>/pg/cluster.json` (installation identity, WAL archive/backup paths)
  - `<config-dir>/pg/certs/` (Tailnet TLS 1.3 CA, server certificate, CRL, `tls.json`)
  - `<config-dir>/pg/reopen-journal.jsonl` (restore/reopen frontier and release journal)
- **Rollback-independent authority witness (`0700` / `0600`, on a separate device):**
  - `[store] authority_witness_dir` (`authority-witness.log`, `authority-witness.status`)
- **Backup and WAL repositories:**
  - `--backup-dir` (`.dump`, `.dump.sha256`, `.dump.parity.json`, and `base/` physical backups)
  - `--archive-dir` (continuous archived WAL segments and timeline history)

**Never** copy keys, `reopen-journal.jsonl`, or the authority witness into
`PGDATA`, and **never** roll them back to an older copy alongside a database
restore.

## Backup-time row-parity manifest and `store restore-verify`

Every `quartermaster store backup` writes three `0600` artifacts atomically
(manifest files are synced before the `.dump` is renamed into place):

1. `<archive>.dump` — custom-format compressed `pg_dump` archive.
2. `<archive>.dump.sha256` — SHA-256 digest of the `.dump` archive.
3. `<archive>.dump.parity.json` — `quartermaster-store-backup-parity/v1`
   manifest captured from the **exact same MVCC snapshot** as `pg_dump` via
   `pg_export_snapshot()` + `pg_dump --snapshot=<id>` while holding `ACCESS
   SHARE` locks across `qm_core` and `qm_auth`. It records:
   - Archive binding (`archive_name`, `archive_sha256`, `archive_size_bytes`, `database`).
   - Store identity and schema head (`installation_id`, `history_lineage`, `schema_head`, `schema_epoch`).
   - Exact per-table row counts and order-independent length-prefixed SHA-256
     content digests (`t::text` ordered under `COLLATE "C"` with pinned UTC /
     ISO / hex session settings) for **every** base table in `qm_core` and
     `qm_auth`, plus the aggregate `tables_sha256`.

`quartermaster store restore-verify` fails closed unless all checks pass in a
fresh throwaway PostgreSQL cluster:

- `.sha256` digest matches the `.dump` bytes.
- `.parity.json` exists (regular file, symlinks refused), parses strictly with
  no unknown fields, matches archive name/SHA-256/size/database, and passes its
  `tables_sha256` self-check.
- `pg_restore --exit-on-error --single-transaction` succeeds.
- `qm_core.schema_migrations` head matches live PostgreSQL (unless `--offline`).
- All FK and CHECK constraints validate with zero violations.
- `qm_auth.commits` hash chain is gap-free and matches `qm_auth.installations`.
- Every `qm_views.*` view executes cleanly under `qm_readonly` with base schemas denied.
- **Row-level parity (`row_parity`)**: every `qm_core` and `qm_auth` table in
  the restored throwaway database matches the backup-time manifest's exact table
  set, row counts, content digests, and identity/schema metadata.

## Step-by-step live restore procedure

### 1. Quiesce writers and stop services

Stop every Quartermaster writer and client service before touching `PGDATA`:

```bash
quartermaster ticker stop
quartermaster desk daemon stop          # if the background desk daemon is running
systemctl --user stop quartermaster-executor.service 2>/dev/null || true
# Stop the approval tap server and any active headless services or workers.
```

If the existing primary PostgreSQL instance is still reachable and healthy
enough to capture a final frontier before replacing `PGDATA`, fence it and
record its write frontier while outside-`PGDATA` custody holds
`reopen-journal.jsonl`:

```bash
quartermaster store reopen fence --reason "pre-restore source fence"
quartermaster store reopen record-frontier
```

Then stop PostgreSQL cleanly (fast shutdown via `SIGINT`):

```bash
# Linux (systemd --user):
systemctl --user stop quartermaster-postgres.service
# macOS (launchd):
# launchctl bootout gui/$(id -u)/com.travisjeffery.quartermaster.postgres
```

Confirm no PostgreSQL postmaster is still running or listening on the store
socket.

### 2. Verify outside-`PGDATA` state and the chosen archive

Confirm outside-`PGDATA` keys, managed config, reopen journal, and authority
witness are present and untouched (do not print or copy secret contents):

```bash
ls -ld ~/.config/quartermaster/pg ~/.local/state/quartermaster/tap/secret ~/.local/state/quartermaster/events/cursor.key
```

Verify the chosen archive standalone before touching `PGDATA`:

- **For a logical `.dump` archive:**
  ```bash
  quartermaster store restore-verify --file /path/to/quartermaster-<timestamp>.dump --offline
  ```
  Do not proceed unless `store restore-verify` exits `0` with `[PASS] row_parity`.

- **For physical WAL/PITR recovery:**
  Run the isolated recovery drill first as documented in
  [docs/store-physical-recovery.md](store-physical-recovery.md):
  ```bash
  quartermaster store recover --base <BASE_ID> --target-timeline <N> --target-lsn <X/Y> --drill
  ```

### 3. Retire the old `PGDATA` and restore into a fresh `PGDATA`

Preserve the old `PGDATA` for inspection rather than deleting it in place:

```bash
mv ~/.local/share/quartermaster/pg/pg18 ~/.local/share/quartermaster/pg/pg18.retired-$(date -u +%Y%m%dT%H%M%SZ)
```

Now populate the fresh, absent `PGDATA` directory:

- **Path A — Logical `.dump` archive (`quartermaster store restore`):**
  ```bash
  quartermaster store restore --file /path/to/quartermaster-<timestamp>.dump
  # Or target a fresh subdirectory on a replacement mount:
  # quartermaster store restore --file /path/to/quartermaster-<timestamp>.dump --into /mnt/replacement/pgdata
  ```
  `store restore` refuses an existing destination, a still-running postmaster on
  the target socket, a cross-installation archive, or any destination
  overlapping config, state keys, backups, WAL archive, or authority witness. It
  stages `initdb --data-checksums`, bootstraps the six managed Quartermaster
  roles, runs `pg_restore --exit-on-error --single-transaction` on a private
  local postmaster with `archive_mode=off`, stamps the `quartermaster-store:v1`
  database ownership comment, verifies constraints, `qm_auth.commits`,
  `qm_views`, and full `qm_core`/`qm_auth` row-level parity against
  `.parity.json`, performs a clean fast shutdown, and atomically renames the
  verified directory into `PGDATA` (`0700`). It **does not start PostgreSQL**.

- **Path B — Physical base backup + archived WAL (`quartermaster store recover`):**
  ```bash
  quartermaster store recover --base <BASE_ID> --target-timeline <N> --target-lsn <X/Y>
  ```
  See [docs/store-physical-recovery.md](store-physical-recovery.md) for
  `--target-latest`, `--into`, promotion verification, and post-promotion
  `ALTER SYSTEM RESET` cleanup.

### 4. Start in maintenance-only isolation and clear the restore/reopen barrier

Never expose a freshly restored `PGDATA` directly to normal clients or TCP/TLS
listeners. Start PostgreSQL on a private local Unix socket with
`listen_addresses=''` and the freshly initialized local-only peer `pg_hba.conf`
(which accepts only the local OS cluster owner via peer auth, with TCP/TLS and
`archive_mode` disabled):

```bash
SOCKET_DIR="${XDG_RUNTIME_DIR:+$XDG_RUNTIME_DIR/qm-pg}"
SOCKET_DIR="${SOCKET_DIR:-/tmp/qm-pg-$(id -u)}"
install -d -m 0700 "$SOCKET_DIR"
pg_ctl -D ~/.local/share/quartermaster/pg/pg18 \
  -l /tmp/qm-restore-maint.log -w -t 30 \
  -o "-c listen_addresses='' -c unix_socket_directories='${SOCKET_DIR}' -c unix_socket_permissions=0700 -c port=5432 -c fsync=on -c synchronous_commit=on -c full_page_writes=on -c archive_mode=off" \
  start
```

Because `store restore` initializes a fresh `PGDATA` (changing cluster
`system_identifier` and `qm_core.store_incarnation` OID) and physical PITR
promotes onto a new WAL timeline, Quartermaster's writer gate automatically
refuses `qm_app`, `qm_worker`, and `qm_authority`.

**For Path B (physical PITR) only:** starting PostgreSQL above replays archived
WAL and promotes onto a new timeline. Wait until `SELECT pg_is_in_recovery()`
returns `false` and remove obsolete recovery settings with individual
`ALTER SYSTEM RESET` statements for `restore_command` and each
`recovery_target*` setting (see
[docs/store-physical-recovery.md](store-physical-recovery.md)) **before**
running `store reopen fence`, because `live_store_incarnation()` and
`ALTER DATABASE` require a promoted primary.

Complete the fenced maintenance barrier and witness checks in order:

1. **Apply the server-side target fence** (sets `CONNECTION LIMIT 0` and drains
   non-superuser sessions):
   ```bash
   quartermaster store reopen fence --reason "live restore target"
   ```
2. **Inspect barrier and witness state:**
   ```bash
   quartermaster store reopen status
   quartermaster store witness status      # when authority_witness_dir is configured
   ```
3. **Replay witnessed authority commits (logical dump behind witness only):**
   If a logical dump restore is behind the independent authority witness and
   only sealed authority commits are missing (see
   [docs/store-authority-witness.md](store-authority-witness.md)):
   ```bash
   quartermaster store reopen replay-witness
   ```
   This runs inside the fenced maintenance transaction without opening any
   writer role and leaves `qm_auth.installations` in `STOPPED` with
   `continuity_proved = true`.
4. **Verify authority continuity while still fenced (when authority witness is configured):**
   Run `store witness verify` **before** `store reopen release`, while writers
   are still fenced, so it runs strictly read-only over the admin maintenance
   connection without dialing `qm_authority`:
   ```bash
   quartermaster store witness verify --by <OPERATOR>
   ```
5. **Verify and release the restore/reopen barrier** (see
   [docs/store-restore-reopen.md](store-restore-reopen.md) and
   [docs/store-restore-floors.md](store-restore-floors.md)):
   ```bash
   quartermaster store reopen verify
   quartermaster store reopen release --barrier <BARRIER_ID>
   ```
   `store reopen verify` checks exact frontier parity, physical WAL coverage,
   authority witness agreement, and `restore_floors` (lease fencing, operational
   idempotency keys, and outbox delivery floors). **If `verify` refuses, stay
   stopped and investigate** — never edit `reopen-journal.jsonl`, raise
   `CONNECTION LIMIT` manually, or forge a frontier.

### 5. Restart PostgreSQL, release authority witness, and restart services

1. Stop the maintenance postmaster cleanly:
   ```bash
   pg_ctl -D ~/.local/share/quartermaster/pg/pg18 -m fast -w -t 30 stop
   ```
2. **Prepare managed configuration and WAL archive directory:**
   - **Path A (logical `store restore`) with WAL archiving configured:**
     Because `store restore` ran a fresh `initdb`, the restored cluster starts a
     brand-new `system_identifier` at Timeline 1 (`000000010000000000000001`).
     Quartermaster's non-clobbering archiver (`store wal push`) refuses to
     overwrite an existing `000000010000000000000001.gz` from the prior cluster,
     which would permanently wedge WAL archiving. **Preserve** the pre-restore
     WAL archive directory intact, create a fresh dedicated archive directory on
     a separate device from `PGDATA`, and update managed config + `cluster.json`
     before starting PostgreSQL (`store init --force-config` preserves the
     restored `PGDATA`):
     ```bash
     quartermaster store init \
       --archive-dir /mnt/backup/qm/wal-restored-$(date -u +%Y%m%dT%H%M%SZ) \
       --backup-dir <BACKUP_DIR> \
       --force-config
     ```
   - **Path B (physical PITR) or lost managed config:** if managed config files
     under `<config-dir>/pg/` were lost, regenerate them with
     `quartermaster store init` using the same layout and archive flags
     (`store init` preserves the restored `PGDATA` and verifies
     `data_checksums`).
3. Start PostgreSQL through its service manager (using the managed
   `postgresql.conf`, `pg_hba.conf`, and `pg_ident.conf` with `map=qm_local`),
   keeping all Quartermaster services stopped:
   ```bash
   # Linux (systemd --user):
   systemctl --user start quartermaster-postgres.service
   # macOS (launchd):
   # launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.travisjeffery.quartermaster.postgres.plist
   ```
4. **Release the authority witness barrier (when configured and `STOPPED`):**
   `store witness release` connects as `qm_authority` via the managed
   `pg_hba.conf` / `pg_ident.conf` (`map=qm_local`), so run it here — after
   `quartermaster-postgres.service` is serving with managed auth files and
   **before** starting any Quartermaster writer services — to seal a strictly
   higher fence term:
   ```bash
   quartermaster store witness release \
     --confirm-isolation \
     --confirm-clock-config \
     --confirm-indeterminate-owned \
     --by <OPERATOR>
   ```
5. Verify durability, ownership, and WAL archiving posture (`store doctor`
   always enforces continuous WAL archiving):
   ```bash
   quartermaster store doctor --require-identity
   ```
6. Review safety state before resuming automation:
   `store reopen release` intentionally leaves autonomy **stopped**, expires
   prior autonomy leases, rotates the event cursor epoch, advances lease
   fencing floors, and installs a tap-nonce exclusion window. Inspect
   `quartermaster autonomy level` and breakers, and only re-enable autonomy when
   you are ready.
7. Restart Quartermaster services and smoke-check:
   ```bash
   quartermaster ticker start
   systemctl --user start quartermaster-executor.service 2>/dev/null || true
   quartermaster task list
   quartermaster query "SELECT status, count(*) FROM qm_views.tasks_v GROUP BY status"
   ```
8. Immediately capture a fresh post-restore recovery baseline:
   ```bash
   quartermaster store backup --tag post-restore
   quartermaster store restore-verify
   # When WAL archiving is configured, also take a fresh base backup on the new archive/timeline:
   quartermaster store basebackup
   ```
