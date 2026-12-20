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
reports `ok`. Daily base backups keep that range short, and `store install`
schedules them; see [Retention](#retention-what-stays-what-goes-and-why-pruning-cant-take-too-much).
An old base makes every status check re-read the whole archive since it was
taken and every recovery replay that much WAL.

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

## Retention: what stays, what goes, and why pruning can't take too much

`store install` schedules two physical-backup timers beside the logical
dump and its restore check, which both keep running: a dump is a
different kind of copy, and it doesn't become redundant because the
archive got a retention policy. There's nothing to configure. The
numbers below are constants, the same way the dump's retention already
was, because protection that waits on configuration isn't protection.

`quartermaster-pg-backup-maintain` wakes `store backup-maintain` four
times a day with `Persistent=true`, and the calendar is only a wakeup.
The command decides whether a base backup is due from the age of the
newest one on disk, so it takes one base backup a day on a machine
that sleeps, exactly one — not seven — when a machine that was off for
a week comes back, and a manual base backup pushes the next scheduled
one out by a day.

### The window

- **A base backup daily, kept for 30 days of point-in-time recovery.**
  Bases of this store are a few hundred megabytes, so daily is nearly
  free, and it bounds replay: wherever a target sits in the window, a
  base consistent within about a day before it exists, so recovery
  never replays much more than a day of WAL — around 1,400 mostly
  near-empty segments at the 60s `archive_timeout`.
- **The anchor stays.** Retention also keeps the newest base at or
  before the 30-day cutoff. Without it the oldest day of the window
  would have no base consistent at or before its target, and "30 days"
  would quietly mean 29.
- **A floor under the age rule.** The newest seven bases stay whatever
  their age, the newest is never expired at all, and age-based expiry
  doesn't apply while the newest base is more than 72 hours old, or
  dated in the future, or any base records no completion time. A
  machine that's been off or failing for weeks must not wake up and
  delete its last good recovery points to satisfy an age rule.
- **Bases are ordered by when they completed, not by LSN.** After a
  point-in-time recovery the newest base sits on a new timeline at an
  earlier LSN than the bases it supersedes, and LSN order would expire
  it first.

Expected steady state on the store this was measured against: roughly
31 bases at 142 MB is about 4–5 GB, and 31 days of WAL at about
1.3 GB a day is about 40 GB. The WAL dominates, and almost all of it is
`archive_timeout` closing near-empty segments. Lengthening that timeout
trades recovery-point freshness for disk; retention doesn't need the
operator to make that trade.

### Why pruning can't take too much

WAL pruning has no age rule of its own. It's derived from the bases
that survive, and the argument is short enough to check:

1. Recovery from a base reads segments from the base's start segment
   onward, along a timeline path that holds the base, naming each
   segment with `walTimelineForSegment`. That's the existing recovery
   code's own rule, not a second copy of it.
2. Maintenance walks every retained base against every timeline path
   the archive's history files can prove, and records the lowest
   segment of each timeline any of those recoveries could read. A
   segment strictly below its timeline's floor is read by none of
   them. The boundary segment itself stays.
3. A timeline whose complete path holds no retained base — an
   abandoned branch that forked before the window, or a parent every
   retained base has moved past — is read by none of them either,
   because extending a path never adds a base it didn't already hold.
   Its segments go; its history file doesn't. History files stay
   forever, since they're tiny and the timeline math needs them.
4. Anything the code can't prove unneeded stays and gets named: a
   timeline whose history is missing or unreadable, a segment name
   that doesn't parse at this cluster's segment size, a file
   PostgreSQL wouldn't archive. `.partial` and `.backup` files are
   tied out by the segment they name, on a timeline whose path is
   known, and follow that segment's fate.

So pruning too little is possible and noisy — held files appear in
`store wal status` and at the top of every digest until the operator
settles them, because the archive will keep growing past the window
while they sit there. Pruning too much would need the recovery code
and the pruning code to disagree about which segments recovery reads,
and they call the same functions.

Two checks stop the plan outright rather than pruning around a
problem: a retained base whose timeline history the archive can't
prove, and a retained base whose WAL through consistency isn't in the
archive. A base manifest that won't parse, or a base belonging to
another cluster, stops it too. The archive is dedicated to one
cluster, and an unreadable base might need any WAL at all.

### The order a run works in

One run takes a base backup if one is due, verifies the newest base
with `pg_verifybackup`, proves the retained window and its WAL, and
only then deletes — bases first, then WAL. Any failure before the
deletions deletes nothing, including a base backup that couldn't be
taken. A crash between the two deletions leaves orphaned WAL the next
run prunes; the reverse order could leave a base whose WAL is gone.
Expired bases are renamed into staging before the recursive delete, so
a delete that dies halfway can't leave a listed base with a manifest
and no data, which would block every later run.

`store backup-maintain --dry-run` prints exactly what a run would take,
expire and prune, segment by segment, and changes nothing. When a base
backup is due the plan includes the base the real run would take, since
that base counts toward the floor and the freshness check; WAL floors
come from the real retained bases, because a base taken now starts at
the archive's tail and can only raise a floor, never lower one.

A missing backup device fails loud. Maintenance checks that the
archive and backup directories already exist as private directories
before it does anything, and it never creates them: starting a second,
empty archive on whatever filesystem happens to be mounted at that
path, and then pruning against it, is the worst thing this command
could do. Staging from a base backup or archive push that died
mid-write is ignored by listing — the manifest is published last, so
it was never a recovery point — and reported once it's a day old,
rather than deleted on a guess about whether the run is dead or hung.
A store without archiving configured gets a quiet no-op from both
timers, so installing the store doesn't collect failing units.

One thing maintenance doesn't do is coordinate with a recovery the
operator started by hand. The weekly drill is safe beside it, because
the drill recovers the newest base and pruning only removes WAL below
the oldest retained floor, but a manual `store recover` from a base
at the very edge of the window could meet a run expiring that base.
Stop the maintain timer before a real recovery; the writers are
fenced by then anyway.

### The drill, and what the operator hears

`quartermaster-pg-backup-drill` runs `store backup-drill` weekly, after
the logical dump's restore check so the two rehearsals don't compete
for the disk. It names the newest base explicitly and replays it to the
end of the archive through `store recover --drill`, timed, in that
command's isolated copy with archiving off. Competing branches from
the newest base fail the drill rather than picking one, because a
recovery that ambiguous is exactly what the operator needs to hear
about before it's a real one.

Both commands record their result in the state directory, and record
source health the same way the dump and its restore check already do.
The digest applies its usual noise rule. Routine success is one quiet
line in the digest that follows it — a base landed, so much WAL past
the window went, the window covers since when — and then nothing. An
exception is a warning at the top: maintenance failing, the newest
base more than two days old, held WAL, staging from a died run, a
failed drill, or a drill that hasn't passed in ten days. It interrupts
once, when it appears or changes, and then stays in every digest until
a run fixes it. Staleness is judged by the digest against the clock,
not recorded by the runs, because a timer that stopped running can't
be the thing that reports its own absence.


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
volume and post-restore checks. The installed timers take the daily base
backup, hold the 30-day window and run the weekly drill, and the drill's
recorded time is this store's measured recovery time rather than a fixture's.
External tablespaces,
cross-version restores and backups spanning a timeline change are unsupported.
