# Store physical recovery: WAL archiving, base backups and point-in-time recovery

The dedicated PostgreSQL store (`quartermaster store ...`) survives a process or
OS crash on its own: with `fsync=on` and `synchronous_commit=on`, every
acknowledged commit is in `PGDATA/pg_wal` before the client hears about it.
That does not survive losing the PGDATA volume. A daily `pg_dump`
(`store backup`) brings back the state at dump time and loses every write after
it, and by default it is written to `<data-dir>/backups`, on the same volume.

Continuous WAL archiving closes that gap. Every completed WAL segment is copied
to an archive directory on another device, a periodic base backup gives
recovery a starting point, and `store recover` replays archived WAL on top of
a base backup up to a chosen LSN, or to the end of the archive.

## Three frontiers

| Frontier | Where it comes from | Survives |
|---|---|---|
| acknowledged | the commits clients were told succeeded | nothing extra: it is at or below the flushed frontier |
| flushed | `pg_current_wal_flush_lsn()` | a process or OS crash (WAL in PGDATA) |
| archived | the end of the last segment in the archive, gap-free from a base backup's start | the loss of the PGDATA volume |

Only WAL below the archived frontier survives media loss. `archive_timeout`
bounds how long a healthy archiver leaves a commit unarchived, but it is **not
a guarantee**: an archiver that fails, hangs or lags leaves acknowledged writes
unarchived for as long as it stays broken. Release decisions therefore compare
the archived frontier with the acknowledged LSN (`store wal status`) and refuse
when it is not covered. They never rely on the timeout.

## Setting it up

Put the archive and the backups on a device other than PGDATA's (and other
than `pg_wal`'s, if that is a symlink):

```sh
quartermaster store init --archive-dir /mnt/backup/qm/wal --backup-dir /mnt/backup/qm/backups --force-config
systemctl --user restart quartermaster-postgres.service   # archive_mode needs a restart
quartermaster store doctor --require-wal-archive
quartermaster store basebackup
quartermaster store wal status --ack-current --switch --wait 60s
```

`store init --archive-dir` records the archive in `cluster.json`
(`wal_archive`: directory, helper binary, `archive_timeout`). Later store
commands, and `store tls`'s config re-render, use it without the flag. It
renders:

```text
archive_mode = on
archive_command = '"<quartermaster>" store wal push --archive-dir "<dir>" %p %f'
archive_timeout = 60s
```

`--archive-timeout DUR` changes the timeout (whole seconds, 1s to 1h) and
`--wal-helper PATH` names the quartermaster binary the archive command runs.
The default is `~/.local/bin/quartermaster`, else the running executable.
Changing any of these on a store whose config is already rendered needs
`--force-config`, then a restart. Without `--archive-dir`, `store init` renders
exactly what it always has and archiving stays off.

`store init` also renders `local replication <os-user> peer` in `pg_hba.conf`.
That is the owner's own local replication connection, which `store basebackup`
uses through `pg_basebackup`.

The archive and helper paths are embedded in shell commands, so they may only
contain letters, digits, space and `._/@+,:=-`.

## What `store push` guarantees

PostgreSQL runs `store wal push` once per completed file (segments, `.partial`
segments, `.history` and `.backup` files). Each run:

- **is durable.** It writes the file to a temp file in the archive, fsyncs it,
  reads it back and compares it with the source, then fsyncs the directory
  once the file is published.
- **is atomic.** The file is published with a hard link from the temp file, so a
  crash leaves either nothing or the whole file. The archive filesystem must
  support hard links (ext4, xfs, btrfs, APFS and NFS do; FAT and exFAT do not).
- **never overwrites.** If the name is already archived with identical content,
  the push succeeds; a crash between publishing and reporting success makes
  PostgreSQL retry. If the content differs, the push is refused and the
  archived file is kept. Two clusters pointed at one archive therefore can never
  destroy each other's WAL, and PostgreSQL keeps the segment in `pg_wal` and
  retries.

Segments are stored gzip-compressed as `<name>.gz`. A forced switch at
`archive_timeout` leaves a mostly empty 16 MB segment that compresses to almost
nothing. History and backup files are stored as plain text.

## What `store doctor` checks

The archive checks run when an archive dir is configured, when
`--require-wal-archive` is passed, or when the resolved store backend is
`postgres`. Doctor fails closed when:

- `archive_mode` is off, or the server's `archive_command` is not the managed
  one for this archive (or an `archive_library` overrides it);
- `archive_timeout` is 0;
- the archiver is failing, that is `pg_stat_archiver.last_failed_time` is at or
  after `last_archived_time`, or nothing has ever been archived despite a
  failure;
- a completed segment has waited more than 5 minutes for the archiver (the
  oldest `.ready` marker), which means a stuck archiver;
- `last_archived_wal` is missing from the archive directory, which means the
  wrong or a replaced directory;
- the archive dir is not a private 0700 directory, or it is inside PGDATA;
- the archive dir or the backup dir has the same `st_dev` as PGDATA or `pg_wal`.

`--allow-same-device` lets the failure-domain checks pass, with an
`OVERRIDE (operator)` detail, and `wal.media_loss_protected` stays `false`.
Nothing that consumes `media_loss_protected` accepts the override.

A store without archiving still passes doctor as before. Doctor adds a
`wal_archive` line saying the store is not protected, and `store wal status`
refuses.

## Base backups

`store basebackup` requires doctor to pass. It runs `pg_basebackup -Fp -X
stream --checkpoint=fast`, which verifies every data page checksum as it reads.
It then runs `pg_verifybackup` and waits (`--wait`, default 2m) until the
archive holds every segment from the backup's start through its consistency
point. Only then does it rename `<backup-dir>/base/.<id>.tmp` to
`<backup-dir>/base/<id>/`, with the PostgreSQL data in `data/` and
`manifest.json` written last.

`manifest.json` (`format: quartermaster-store-basebackup/v1`) is the
base-backup half of the identity and frontier contract:

| Field | Meaning |
|---|---|
| `id` | directory name, `qm-base-<UTC timestamp>` |
| `installation_id`, `system_identifier` | store identity (`cluster.json` / `pg_control`) |
| `timeline`, `wal_segment_size` | timeline the backup was taken on, segment size |
| `start_lsn`, `start_wal` | where replay starts (backup_label) |
| `checkpoint_lsn` | the backup's checkpoint |
| `stop_lsn`, `stop_wal` | consistency point: the earliest LSN recovery may stop at |
| `archived_through` | last segment verified in the archive when the backup completed |
| `archive_dir`, `media_loss_protected`, `failure_domain_override` | where the WAL is, and whether that was off-device |
| `cluster` | the `cluster.json` at backup time, put back by `store recover` when lost |

## The release gate: `store wal status`

`store wal status` runs doctor with the archive required and no same-device
override. It then picks the newest base backup of this cluster that recovery
along the server's current timeline can start from, and walks the archive from
that backup's start segment along the timeline history. JSON
(`format: quartermaster-store-wal-status/v1`):

| Field | Meaning |
|---|---|
| `ok` | every check passed (doctor, base backup, a gap-free archive, ack covered) |
| `media_loss_protected` | archive and backups are off-device with no override |
| `installation_id`, `system_identifier`, `timeline`, `wal_segment_size` | identity |
| `flushed_lsn`, `insert_lsn` | the server's local frontiers |
| `archived_lsn`, `archived_through` | the archived frontier and its last segment |
| `first_missing` | the first segment the archive lacks, where the walk stopped |
| `base_backup` | id, path, timeline, start and stop LSN of the backup it walked from |
| `ack.lsn`, `ack.source` | the acknowledged LSN checked (`argument` or `flushed`) |
| `ack.covered`, `ack.uncovered` | whether `ack.lsn <= archived_lsn`; otherwise the interval at risk |

A release needs `ok && media_loss_protected`. `--ack-lsn LSN` checks a specific
acknowledged LSN, and `--ack-current` checks everything flushed so far. If the
ack is not covered yet, `--switch` forces a segment switch and `--wait DUR`
waits for the archiver. The command exits 1 whenever `ok` is false. An ack
beyond the server's flushed WAL is refused as foreign or bogus.

When `ack.covered` is true, every commit at or below `ack.lsn` comes back from
`store recover --target-latest`. Recovering to an LSN (`--target-lsn`) also
needs the segment that holds the record *after* the target, because PostgreSQL
stops only after reading it. So `store recover` refuses an LSN target that sits
exactly on the archived frontier, a segment boundary, and suggests
`--target-latest`.

## Recovery procedure

Recovery never writes into a non-empty directory. Before copying anything, it
checks that the archive holds every segment from the base backup's start
through the target, along the target timeline (`latest` by default, following
history files the way PostgreSQL does).

### Rehearse: `--drill`

```sh
quartermaster store recover --target-latest --drill
quartermaster store recover --target-lsn 0/3020CD8 --drill
```

A drill restores into a private temp directory and runs recovery on a private
socket with `archive_mode=off`, so its new timeline never reaches the store's
archive. It checks that the recovered point (the new timeline's switch point)
reaches the target, or, for `--target-latest`, the last archived segment. It
also checks the store identity marker, then discards the copy and reports the
timings.

### After losing the PGDATA volume

1. Stop every writer. Do not start the old server against a replacement volume.
2. Reinstall PostgreSQL and quartermaster if they were lost. If `cluster.json`
   was lost too, pass `--archive-dir` and `--backup-dir` explicitly.
3. Restore into the configured PGDATA, which must be absent or empty:

   ```sh
   quartermaster store recover --archive-dir /mnt/backup/qm/wal --backup-dir /mnt/backup/qm/backups --target-latest
   # or, to stop at a known point:  --target-lsn X/Y
   ```

   This picks the newest base backup that fits the target (or the one passed with
   `--base ID`) and verifies it with `pg_verifybackup`. It copies it, fsyncing
   every file, into a staging sibling and renames that into place with
   `recovery.signal`. It appends the recovery settings to `postgresql.auto.conf`:
   `restore_command`, every `recovery_target*` setting explicitly, `promote`.
   When `cluster.json` is missing, it restores that file from the base backup.
4. `quartermaster store init` with the same path flags writes any missing
   managed configs. It keeps the restored PGDATA.
5. Start PostgreSQL. It replays the archive and promotes to a new timeline. When
   restoring into the store's own PGDATA, archiving stays on, so the new timeline
   and its history file go to the same archive. A restore anywhere else gets
   `archive_mode = off`.
6. Wait for `SELECT pg_is_in_recovery()` to return `f`. Then confirm with
   `store doctor --require-wal-archive` and `store wal status --ack-current
   --switch --wait 60s`. The old base backup still works across the timeline
   switch through the history file.
7. Keep writers fenced until the restored state is verified, then take a new
   `store basebackup`. Remove the recovery settings with `ALTER SYSTEM RESET` for
   `restore_command` and each `recovery_target*` setting.

The `restore_command` needs only `sh`, `gzip` and `cp`:

```text
f="<archive>/%f"; if [ -f "$f.gz" ]; then gzip -dc "$f.gz" > "%p" || exit 200; elif [ -f "$f" ]; then cp "$f" "%p" || exit 200; else exit 1; fi
```

A missing file exits 1, which PostgreSQL reads as the end of the archive. A
file that exists but cannot be copied (for example a corrupt `.gz`) exits 200.
PostgreSQL treats any exit status above 125 as fatal and stops, instead of
ending recovery early and promoting without the acknowledged writes after that
point. The same line works by hand if quartermaster is not reinstalled yet.

## Measured RPO and RTO

The figures come from `TestStoreWALIntegrationMediaLossRecoveryToLSN`, an
isolated fixture: a throwaway cluster on a private socket with PostgreSQL 18.7
on Linux. PGDATA was on a tmpfs scratch directory, and the archive and backups
were on a different tmpfs device. The fixture ran 70 single-row transactions,
plus a delete and an update, after the base backup.

| Measure | Result | What it covers |
|---|---|---|
| RPO window, `archive_timeout=1s` | 0.43–0.63 s over repeated runs | from the last acknowledged commit to `store wal status --ack-lsn` reporting it covered, with no forced switch and a healthy archiver |
| RTO, `store recover --target-lsn` to promoted | 0.28–0.30 s | verifying and restoring the base backup (48.7 MB including its streamed WAL, every file fsynced), replaying the 2 archived segments the target needs, promotion |
| Drill total / replay | 0.39–0.41 s / 0.22 s | the same on a private socket, including verification |
| Recovered state | all 70 post-backup writes, the delete and the update; the write after the target absent | checked against the expected rows |

What these mean:

- **RPO.** With the default `archive_timeout = 60s`, a healthy archiver leaves at
  most about 60 s of acknowledged writes, plus archiver latency (well under a
  second here), outside the archive. That bound holds only while the archiver is
  healthy. A failing or stuck archiver makes the window unbounded. That is why
  doctor fails closed on archiver failures and backlog, and why `store wal
  status` refuses an uncovered ack instead of trusting the timeout. Before a
  planned release, `--switch` closes the window to 0 for everything flushed at
  that moment.
- **RTO.** The fixture is small. A real restore scales with the base backup size
  (copy plus fsync) and the WAL to replay since that backup (decompression plus
  redo). Taking base backups more often shortens it. Use `store recover --drill`
  to measure it for a real store.

## Limitations

- `st_dev` is necessary, not sufficient. Two btrfs subvolumes or two LVM volumes
  on one disk have different `st_dev` values but share a failure domain, and a
  tmpfs is not durable at all. Doctor cannot see this, so put the archive on a
  separate physical device.
- There is no automatic retention yet. WAL segments and base backups accumulate
  until they are pruned by hand. Every segment older than the oldest base backup
  you keep can go.
- No timer runs `store basebackup` or `store recover --drill` yet. Schedule them
  yourself.
- `store wal push` runs through the normal CLI entry point. If `config.toml`
  does not parse, archiving fails (WAL stays in `pg_wal` and doctor reports the
  failing archiver) until it is fixed. If the helper binary moves, re-run
  `store init --wal-helper PATH --force-config` and reload.
- Tablespaces are not supported (the store keeps everything in PGDATA), and
  neither is a base backup that spans a timeline switch.
- A recovery restores the `store tls` state only if the config directory
  survived. The CA key is deliberately not part of base backups.
