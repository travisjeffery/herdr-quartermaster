# Restore the store from a physical base backup and archived WAL

After a process crash, PostgreSQL can replay flushed WAL from `pg_wal` on the
surviving PGDATA volume. After **volume loss**, it needs a surviving base
backup and an unbroken run of WAL. A logical `store backup` dump restores the
state at dump time; it cannot replay later WAL.

## Configure and check the source

Use directories dedicated to **one** cluster on durable storage independent of
PGDATA. Back up the managed configuration separately. The commands below are
for the store owner; on an existing installation, schedule the restart first.

```sh
quartermaster store init --archive-dir /mnt/backup/qm/wal --backup-dir /mnt/backup/qm/backups --force-config
# Restart PostgreSQL through its service manager (archive_mode needs a restart).
quartermaster store doctor
quartermaster store basebackup
quartermaster store wal status --ack-current --switch --wait 60s --json
```

Init records both directories, the archiver executable and the timeout in
`cluster.json`. Repeat other layout flags (such as `--config-dir` or a custom
socket) as usual. `--wal-helper PATH` should name the installed executable.
`--archive-timeout` defaults to 60s. Without an archive directory, init leaves
archiving off; doctor then exits nonzero. Nothing changes backend selection.

The managed `archive_command` invokes `store wal push` with PostgreSQL's `%p`
and `%f`. It fsyncs a private staging file, verifies the copy against the source,
publishes with a non-replacing hard link and fsyncs the archive directory.
Retries accept identical contents and refuse conflicting or unreadable files
without overwriting them. Segments are gzip-compressed; history files are plain
text. Use a filesystem with durable file and directory fsync and hard links.

Doctor checks the running settings, not just the config file. It refuses a
wrong archive command/library or timeout, a latest archiver failure not yet
followed by success, a missing last-archived file, or a `.ready` backlog older
than five minutes. A new cluster with no completed segment is not by itself a
recovery point. Both the backup and archive directories must have a different
`st_dev` from PGDATA and `pg_wal`. `--allow-same-device` is diagnostic only;
`media_loss_protected` stays false. Different devices do **not** prove
independent physical storage, and tmpfs does not survive a reboot.

## Record the physical frontier

`store basebackup` uses an owner-only local replication connection, runs
`pg_basebackup -Fp -X stream` and `pg_verifybackup`, waits for the backup's WAL
range to reach the archive, and compares the required archive bytes through
`stop_lsn` with the verified streamed WAL. Only after syncing those archive
files and the directory does it publish `<backup-dir>/base/<id>/`. The
`quartermaster-store-basebackup/v1` manifest (`manifest.json`) identifies the
installation, PostgreSQL system identifier, timeline, WAL segment size, start
and stop LSNs and failure domain. `stop_lsn` is the earliest consistent target.
Use a trusted private backup repository; these manifests are not signed.

An **acknowledged** transaction is one a client saw succeed. **Flushed** WAL
survives a process crash. **Archived** WAL is the contiguous physical history
available off-volume, not a ledger of acknowledgements. Capture the intended
frontier independently while writers are fenced. Bind it to the installation,
system identifier and timeline: an LSN alone is not globally unique.

```sh
quartermaster store wal status --ack-lsn X/Y --switch --wait 60s --json
```

In `quartermaster-store-wal-status/v1`, compare `installation_id`,
`system_identifier`, `timeline` and `base_backup` with the intended source.
Require `ok`, `media_loss_protected`, an empty `failure_domain_override`, and
`ack.covered` for **that exact `ack.lsn`**. The command checks the physical
backup, verifies the contiguous WAL files' lengths and cluster/position headers,
reads compressed segments through their CRCs, and checks with `pg_waldump` that
a complete WAL record at or after `ack.lsn` finishes inside the archived
segments (a record straddling into an unarchived next segment is refused). It
fsyncs the verified files and their directory, then checks the source for
still-pending `.ready` markers for those files. Under `--wait`, already-verified
and synced objects are reused across polls only while their directory and file
identities (device, inode, size, mtime and mode) remain unchanged, and `.ready`
markers are always re-checked fresh. It selects a base consistent at or before
the ACK. The archived end is **exclusive**: exact coverage requires
`base_backup.stop_lsn <= ack.lsn < archived_lsn` on the target history, plus any
continuation segment spanned by the target record. `flushed_lsn` is sampled on
the primary. `ack.uncovered` reports the missing interval. `--ack-current`
samples the current flush LSN, not an independent acknowledgement. `--switch`
asks PG to complete the current segment; it does not itself guarantee archival.

That verification covers every segment since the base backup it selected, and
the archive grows by a segment per `archive_timeout` whether or not the store
was busy — about 1,400 segments a day at the 60s default. The segments are
read in parallel, and `--timeout` (5m by default) bounds one evaluation, so a
stuck segment read or a server that stopped answering fails its check by name
instead of hanging the command. Directory metadata on a hung mount can still
block before the reads start — nothing in-process can interrupt that — but a
timed-out evaluation says how far it got and never
reports `ok`. Take base backups on a cadence anyway. Nothing schedules them
yet, and an old base makes every status check re-read the whole archive since
it was taken and every recovery replay that much WAL.

Without `--switch`, a healthy store normally refuses: everything completed is
archived, and the segment PostgreSQL is still writing isn't, because it isn't
finished. The plain output says exactly that when the archive stops where the
current segment begins and nothing else failed, while `ok` stays false and the
exit stays nonzero — the gate still hasn't proved the frontier you asked for.

## Rehearse or restore

Keep all application writers, remote clients and delivery processes fenced.
First drill on a private socket, then prepare recovery into a **new PGDATA
subdirectory below the replacement mount**. For example, mount the new volume at
`/mnt/replacement` and pass `--pgdata /mnt/replacement/pgdata` before that child
exists. Do not name the mount point itself. An existing directory, even if
empty, is refused before copying: staging and atomic rename happen on the
parent filesystem. Use the source PG major version and trusted configuration.

```sh
quartermaster store recover --base ID --target-timeline N --target-lsn X/Y --drill
quartermaster store recover --base ID --target-timeline N --target-lsn X/Y
```

Both commands verify the PostgreSQL base backup and required archive range
before copying. `--drill` starts an isolated copy with archiving off, checks the
promoted timeline's switch point and database identity, then stops and waits for
the foreground postmaster with `SIGINT` (fast shutdown), escalating to `SIGQUIT`
(immediate shutdown) if the fast-shutdown window expires. An escalated,
unconfirmed or abnormal shutdown fails the drill and leaves the private drill
directory in place for inspection. The
second command stages a fresh PGDATA with `recovery.signal` and configures
`restore_command`, `recovery_target_lsn`, inclusive recovery, the verified
numeric timeline and promotion. It **does not start the server**. If configuration
was lost, provide `--archive-dir`, `--backup-dir` and an independently identified
`--base`; restore the trusted configuration and any separate TLS state before
starting the recovered server. Do not initialize a fresh writable database.

The generated `restore_command` decompresses `<archive>/%f.gz` or copies the
plain `<archive>/%f` to `%p`. It distinguishes an ordinary end of archive (exit
1) from a missing required file or a copy/decompression failure (exit 127,
fatal to recovery). It consults `qm-required-wal` in the prepared PGDATA.
`--target-latest` means the end of available WAL on the chosen branch. A known
gap is an error. Latest-timeline selection refuses when surviving higher-timeline
WAL cannot be linked by complete history files, or when competing branches both
descend from the selected base backup. Abandoned branches from a prior PITR
whose complete history files prove they forked before the selected base backup
(or off a different lineage) do not block `latest`. When competing descendants
exist from an older base backup, pass `--target-timeline N` explicitly to choose
the intended branch:

```sh
quartermaster store recover --base ID --target-timeline N --target-latest
```

Taking a fresh `store basebackup` on the promoted timeline after recovery also
avoids competing-branch ambiguity on later `--target-latest` runs. A missing
**tail** with no remaining evidence cannot be inferred from a directory
listing. Latest is not a substitute for comparing against an independent end
state. An exact LSN target on a segment boundary, or whose target WAL record
straddles into the next segment, requires that continuation segment for
PostgreSQL to reach the inclusive target (both `store wal status` and
`store recover --target-lsn` check this with `pg_waldump` and include any
continuation segment in `qm-required-wal`); do not round the target down to make
it pass—archive the next segment or use `--target-latest` to recover everything
currently archived.

After startup, verify recovery completed, the switch point reached the intended
target, and the database matches the independent acknowledged state. Keep
writers stopped on missing evidence, parity mismatch or an uncovered interval.
Neither a successful prepare, a green status, nor PostgreSQL promotion authorizes
reopening writers. After separate release checks, take a fresh base backup on
the new timeline. Remove obsolete `restore_command` and `recovery_target*`
settings with an individual `ALTER SYSTEM RESET` per setting.

## Measured recovery window and time

Run `bash tests/store-wal/run.sh` (Linux, bubblewrap, PostgreSQL 16+ and its
backup utilities) for the race-instrumented fixtures with new PID, mount and
network namespaces. Set `QM_TEST_WAL_SAME_DEVICE=1` to exercise the explicitly
unprotected test path instead.

In the namespace-isolated `TestStoreWALIntegrationMediaLossRecoveryToLSN` run
(PostgreSQL 18.7, Linux, separate tmpfs devices), a roughly 49 MB base was
followed by 70 acknowledged inserts, a delete and an update. With a **1s timeout
and no forced switch**, observed time from sampling the last flushed write to
verifying archive coverage was **about 1.6s**. Preparing fresh PGDATA from the
base and starting it through promotion took **about 0.5s**. SQL checks found all
70 inserts, the deletion and update, and excluded a later archived write.
These are small synthetic-fixture measurements, not a disk benchmark or SLA.

`archive_timeout` bounds normal segment-switch delay during activity. Queueing,
compression, I/O, retries and store verification add time. There is **no finite
media-loss RPO bound if the archive is failing or lagging**. The proven point is
the last verified archived frontier. RTO depends on base size, storage, WAL
volume and post-restore checks. Schedule and monitor base backups and drills;
there is no automatic physical backup timer or retention policy here. Keep all
WAL and timeline history needed by every retained base. External tablespaces,
cross-version restores and backups spanning a timeline change are unsupported.
