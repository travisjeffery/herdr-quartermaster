# Postgres store: authority witness outside PGDATA

With `[store] backend = "postgres"`, every authority write is sealed against a
durable witness log that lives outside PGDATA, on a different device. After a
PGDATA restore, the witness shows whether PostgreSQL still holds every
acknowledged authority commit. If it does not, the runtime stops authority
writes and keeps them stopped until an operator releases them. This is RFC
decision D7 in `docs/design/postgres-store-rfc.md`.

The legacy backend is unchanged: nothing here runs unless the Postgres backend
is selected.

## What is sealed

The authority state is the `waitauthority` snapshot that
`postgres.AuthorityStore` loads from `qm_auth.*` and the authority columns of
`qm_core.tasks`. Its state root is `ComputeStateRoot`. Every committed change
advances `qm_auth.installations.commit_pos`, appends a `qm_auth.commits` row
(`prev_state_root` -> `new_state_root`), and appends one witness record that
carries the same position, roots, fence term, time, and full redo snapshot.

The CLI close (`quartermaster close` on the Postgres backend) is the production
authority write path. It still runs every autonomy, autoresearch, and verifier
gate first, then calls `Engine.CommitDirectClose`. That adds a
`DirectCloseRecord` (task, incarnation, mode, eval state, verifier status,
actor, reason, commit position, fence term, close time) to the snapshot. The
store writes it as a `qm_auth.close_proofs` row (with `proof_json.authority_path
= "direct_close_v1"` and the exact record), closes the task through
`guard_task_lifecycle()`, and verifies that the rows read back to exactly the
sealed snapshot. Close modes, actor attribution, the close guard, and role
grants are unchanged. A task that already has a `qm_auth.task_authority` row is
governed by the wait authority's own close path, so a direct close of that task
is refused (`authority_governed_task`). Proof rows written before sealing (commit position 0)
and legacy import proofs have no marker, so they are not part of the
authority snapshot. No migration is needed.

## Ordering and uncertain outcomes

Each sealed commit runs in one PostgreSQL transaction as `qm_authority`:

1. Take the installation advisory lock, then lock the installation row and
   the task row.
2. Stage the rows, advance `commit_pos`, write `qm_auth.commits`, and verify
   the round trip.
3. Under exclusive `flock`, atomically write and sync a **pending** cursor in
   `authority-witness.status`, anchored at the current position and root. Then
   append the redo frame and `fsync` the log.
4. `COMMIT` while still holding the witness lock. Only a successful database
   reply allows the store to replace the cursor with a synced **confirmed**
   cursor at the new frontier. Only then release the lock and acknowledge.

**Lock order and deadline:** Every sealing transaction acquires the PostgreSQL
installation advisory lock and row locks first, then takes the witness `flock`
and holds it across `COMMIT` until the database reply is confirmed. Callers
must never invert that order (never take the witness `flock` before locking the
PostgreSQL installation). Witness lock acquisition respects an explicit
deadline on the caller's context; only callers with no context deadline are
bounded by the 10-second default lock timeout.

A crash releases the lock, not the pending state. A fresh process that sees a
pending cursor must enter STOPPED **even if both state roots match**. Only a
verified, explicit higher-fence release can seal on that pending frontier.
Missing, corrupt, or mismatched status never initializes a new cursor.

| Failure | Result |
| --- | --- |
| Storage rejects the change before step 3 (row missing, stale incarnation, already closed, constraint) | Rollback. Nothing reaches the witness, and the installation stays ACTIVE. |
| The witness rejects the record (gap, root mismatch, stale fence, clock rollback, foreign installation) | Rollback, and the installation latches STOPPED. |
| The witness write or `fsync` fails | The outcome is uncertain. The witness handle is poisoned for the rest of the process, the storage transaction rolls back, and the installation latches STOPPED. The next process finds a pending cursor or a torn log and refuses authority writes. The commit is never admitted twice. |
| `COMMIT` fails after the witness append | The independent pending cursor holds STOPPED even if PG cannot persist a barrier or the caller lost a successful COMMIT reply. |

## Witness log format and fail-closed reads

`$DIR/authority-witness.log` is a list of frames. Each frame is `QMW1`, a
uint32 length, a CRC-32C, and a JSON payload. The payload carries a sequence
number and the SHA-256 of the previous payload. Frame 0 is the genesis
checkpoint: witness id, installation, lineage, epoch, fence term, checkpoint
position, root, and snapshot. Every later frame is one commit, and its redo
digest must equal its new state root.

Every open, append, and read barrier reads the whole log from disk and checks
it again. The log and lock files are opened without following symlinks, and
the opened file descriptor is checked: it must be a regular, owner-only file
owned by the effective uid. An append is refused unless it targets the same
inode and size that was just validated. Each of these fails closed:

- the directory or log is missing
- the log is empty
- a header or frame is torn, including a partial tail left by a crash during an
  append
- a CRC fails, or the frame chain is broken (a frame deleted, reordered, or
  spliced, even with a recomputed checksum)
- a commit does not chain: wrong installation, lineage, or epoch; a fence-term
  regression; a commit-position gap; a root mismatch; missing redo; or a clock
  rollback
- the log names a different witness id than the one this handle opened
- an unknown field appears

Nothing truncates, re-anchors, or re-enrolls a log.

Compaction keeps the log bounded. Past 64 MiB, it rewrites the log as a
next-generation genesis checkpoint that keeps the last 64 commits as
replayable redo. The new log is written to a temporary file, synced, renamed
into place, and the directory is synced. Compaction preserves the frontier,
fence term, time high-water mark, and witness id. Storage restored to before
the retained checkpoint fails closed.

## Independence of the witness location

`OpenFileWitness` and `InitFileWitness` reject a witness location that does not
meet all of these:

- the path is absolute and has no symlinks
- the directory is `0700`, and the log and lock files are owner-only, all owned
  by the effective uid
- every ancestor directory is owned by root or the effective uid, and none is
  writable by group or others unless it is sticky
- the directory is not inside PGDATA and does not contain it
- the directory is on a different device (`st_dev`) from PGDATA

Enrollment checks the parent directory and the planned path before it creates
anything, then fsyncs the parent after creating the directory.

`FileWitnessOptions.AllowSameDevice` is a test-only override for isolated
fixtures. It is a Go field with no environment or config switch. Production
never sets it, and when it applies the report shows
`independence.same_device_override = true`. In that case `Verified()` on the
continuity report is false.

A different `st_dev` is the strongest check available locally. It cannot prove
that two filesystems are on different physical media or hosts. The operator
must attest that the mount is durable, survives loss or rewind of PGDATA, and
is never restored alongside it. Use a trusted OS identity: mode bits cannot
isolate an untrusted worker running under the witness owner's uid. These
checks do not attest media placement, replication, or custody for an installer.

## Startup gate

The Postgres runtime runs `Engine.GateContinuity` at startup when a witness
is configured, and requires a successful gate before handing out authority. Storage, the witness
read barrier, and the clock are all read inside one storage transaction under
the installation lock. Every writer holds that lock from the witness append
through `COMMIT`, so a commit in flight never looks like a gap or a clock
rollback. Writers also sample the clock under the lock.

| Status | Gate action |
| --- | --- |
| `verified` | Proceed, but only if the witness id equals the id sealed at enrollment. Otherwise refuse as not enrolled. |
| `behind` / `ahead` / `diverged` (storage positively disagrees with the enrolled witness) | Latch STOPPED in the same transaction, then run `Engine.VerifyRestoreContinuity`. With gap-free witnessed redo, that replays the lost commits read/repair-only and records `continuity_proved`. Otherwise it records why continuity is unproven. Writes stay refused. |
| `unconfirmed` | The witness has not confirmed the database commit. Latch STOPPED even at equal roots; require verified explicit release. |
| `stopped` | A STOPPED barrier is already stored. Refuse. |
| `foreign` (another installation or lineage, or a witness id other than the enrolled one) | Refuse without latching. |
| `unavailable` (witness unreadable, clock unbounded or behind the witness, storage error) | Refuse without latching. |

A failed gate is never cached. A missing, torn, corrupt, insecure, foreign, or
unenrolled witness, or a missing directory setting, refuses the write in that
process without latching a barrier, because one misconfigured process must
not stop the installation. Every authority write still needs a witness that
opens and verifies. An engine with no witness also refuses to seal any commit
for an installation that has an enrollment record.

`VerifyRestoreContinuity` refuses a witness whose id differs from the enrolled
one. Its final transaction rechecks that storage is still at the position and
root it compared against, so a verifier racing another verifier or a release
does not record a false rejection.

Release is a separate, explicit step: `ReleaseFromStopped`, which
`releaseAuthorityBarrier` wraps. It requires proved continuity and the
operator's confirmations of isolation, clock and config, and ownership of
indeterminate dispositions. It reopens the same history under a strictly
higher fence term and seals the release against the witness. If continuity is
unproven (for example, the lost interval needs a task row that the restored
PGDATA never had), release is refused.

## Read-only frontier contract and fenced maintenance replay

For offline restore verification, call `postgres.VerifyAuthorityFrontier(ctx, tx,
witnessDir)` (for an ACTIVE installation) or
`postgres.VerifyProvedAuthorityFrontier(ctx, tx, witnessDir)` /
`postgres.VerifyAuthorityFrontierForReopen(ctx, tx, witnessDir, frontier)` (for
reopen gates that also accept a maintenance-replayed `STOPPED` installation with
`continuity_proved = true` and matching witness fence/clock floors) in the
maintenance transaction while writers are fenced. Each check reads PGDATA from
the connected server and validates the independent enrolled witness against the
normalized authority rows and saved root with zero same-device override. None of
these read-only checks can enroll, replay, release, or dial a writer. Recheck
inside the release transaction. Deployment still needs independent custody, a
durable mount, and proof that old writers have been fenced.

When a logical dump restore changes the cluster incarnation behind the witness,
every writer role (`qm_app`, `qm_worker`, `qm_authority`) is fenced by the
restore barrier, so the normal startup gate cannot run. Use
`quartermaster store reopen replay-witness` (`Reopener.ReplayAuthorityWitness`)
after `store reopen fence`: it runs inside the reopen maintenance transaction
(cluster admin on the local maintenance postmaster, TCP disabled, database
connection limit `0`, zero writer sessions), validates the independent enrolled
witness, and replays gap-free redo commits inside a savepoint under
`SET LOCAL ROLE qm_authority` so `guard_task_lifecycle()`, deferred foreign
keys, and exact round-trip verification run in full without opening a writer
connection. It never mutates the witness and never synthesizes missing
`qm_core.tasks` rows. On success it leaves `qm_auth.installations` in `STOPPED`
with `continuity_proved = true` and recorded witness fence/clock floors, so
`store reopen verify` and `store reopen release` can proceed only when the
witness and recorded frontier agree, and authority writes still stay `STOPPED`
until an explicit `quartermaster store witness release` advances the fence term.
On an unreplayable interval (missing task row, broken redo chain, storage ahead,
root mismatch), all partial replay writes roll back atomically and
`qm_auth.installations` latches `STOPPED` with `continuity_proved = false`.

`pgRuntime.authorityContinuityStatus(ctx)` returns `authorityContinuityReport`
without changing the authority or witness history:

- `continuity`: `waitauthority.ContinuityResult`, containing the status and
  reason; installation, lineage, and epoch; storage commit position, root,
  fence term, barrier, uncertainty, and whether continuity was proved; the
  witness frontier position, root, fence term, checkpoint position, and time
  high-water mark; whether the redo can be replayed; and the uncovered
  interval (`uncovered_from..uncovered_to`)
- `witness_id` and `enrolled_witness_id`, read under the same lock as the
  continuity result
- `independence`: the directory, the resolved protected paths,
  `separate_device`, `same_device_override`, and `owner_only`

`report.Verified()` is true only when continuity is `verified`, the witness is
the enrolled one, and its location qualifies with no override. Restore and
reopen gates must treat anything else as unproven.

## Configuration, custody, and operator CLI

- **Directory precedence:**
  1. `--witness-dir DIR` on `quartermaster store witness ...` (absolute path)
  2. `QUARTERMASTER_AUTHORITY_WITNESS_DIR` (or a legacy prefix from `envNames`)
  3. `[store] authority_witness_dir` in `config.toml` (absolute path or `~/...`)

  If none is configured, Postgres closes and witness operations fail closed.
  Invalid `[store] authority_witness_dir` values fail config loading and store
  commands closed. `store reopen` resolves the same configured witness
  directory when checking restore evidence.
- **Operator-only lifecycle CLI (`quartermaster store witness`):**
  - `quartermaster store witness init [--witness-dir DIR] --confirm-independent-volume --confirm-trusted-custody [--by OPERATOR] [--json]`
    Performs explicit one-shot enrollment. It checks that writers are not
    fenced by the restore barrier, reads `qm_core.store_identity`
    (`installation_id` and `history_lineage`) so imported stores with a
    custom/event-log lineage match `store reopen verify`, seeds
    `qm_auth.installations` only when absent, anchors the witness at the
    current committed snapshot, and seals a `witness.enroll` audit entry. It
    requires explicit independent-volume and trusted-custody attestations,
    reports local OS/device custody evidence (`effective_uid`, `witness_uid`,
    mode, and device IDs), and refuses re-enrollment, a STOPPED installation,
    an identity/lineage mismatch, or an existing witness log.
  - `quartermaster store witness status [--witness-dir DIR] [--user ROLE] [--json]`
    Strictly read-only over the maintenance connection (`REPEATABLE READ READ
    ONLY`, never opening `qm_app`, `qm_worker`, or `qm_authority`). Works while
    writers are fenced and reports the restore writer gate, enrollment state,
    local custody and independence evidence, and continuity against the
    enrolled witness.
  - `quartermaster store witness verify [--witness-dir DIR] [--by OPERATOR] [--user ROLE] [--json]`
    Operator-only. While writers are fenced by the restore/reopen barrier, runs
    only the read-only maintenance `postgres.VerifyProvedAuthorityFrontier`
    check without opening any writer role or mutating storage (accepting an
    ACTIVE matching frontier or a `STOPPED` frontier already proved by
    `quartermaster store reopen replay-witness`, while still keeping writers
    fenced and authority stopped until release). When unfenced and STOPPED (or
    on a positive mismatch from a cold-copy restore), runs read/repair-only
    `VerifyRestoreContinuity` through `qm_authority` and keeps the installation
    STOPPED until explicit release.
  - `quartermaster store witness release [--witness-dir DIR] --confirm-isolation --confirm-clock-config --confirm-indeterminate-owned [--fence-term N] [--by OPERATOR] [--user ROLE] [--json]`
    Operator-only explicit separate release from an authority STOPPED barrier
    once continuity is proved. Refuses while the restore/reopen writer fence is
    active without opening any writer, never weakens role grants, and seals the
    release under a strictly higher fence term.
- **Operator-only enforcement:** `init`, `verify`, and `release` refuse calls
  from delegated Layer 2 (`QUARTERMASTER_LAYER=exec`), worker or automation
  environments (`QUARTERMASTER_BEAD`, `QUARTERMASTER_ROLE`,
  `QUARTERMASTER_RPC`, `QUARTERMASTER_INBOX_RUNNER`, `QUARTERMASTER_VERIFIER`,
  `BD_READONLY`), or non-operator `--by` actors before connecting to PostgreSQL.
- **Pre-close read-only preflight:** Before `quartermaster close` records an
  autonomy journal check, writes `VERIFY:` notes, runs the verifier, or clears
  `rolling-out` / `autoresearch:running` labels on the Postgres backend,
  `accept.go` runs a read-only authority and witness preflight (`CheckContinuity`
  plus task and wait-authority governance checks). A refused close leaves zero
  autonomy journal entries, stray notes, or label mutations on the open task;
  the final close still runs the full continuity gate and sealed
  `CommitDirectClose`.

## Limitations

- **Fenced replay still requires explicit reopen and witness release.**
  `quartermaster store reopen replay-witness` recovers only sealed authority
  commits into a fenced restored store (leaving the restore barrier fenced and
  `qm_auth.installations` in `STOPPED` with `continuity_proved = true`). If the
  logical dump also lost non-authority writes (`qm_core.task_notes`, events, or
  task rows), `store reopen verify` or replay still refuses. After
  `store reopen verify` and `store reopen release` pass on matching witness and
  recorded frontiers, authority writes stay refused until the operator runs
  `quartermaster store witness release` under a strictly higher fence term.
- **One local witness.** There is no distributed quorum or cross-host fence.
  The filesystem must implement reliable local flock, fsync, and atomic rename. `QuorumVerified` means the log was
  read from fsync'd storage under the witness lock after full validation.
- **No torn-tail repair.** Recovering from a torn tail is an operator decision,
  and there is no tool for it. The installation stays refused until the log is
  repaired from a verified copy.
- **Redo only covers sealed authority state.** Writes made by the app and worker
  roles (task creation, notes, and other `qm_core` and operational rows) are
  not in the witness. If replay needs a row that the restore lost, replay is
  refused and continuity stays unproven. Reconciling those writes belongs to
  the restore and reopen work.
- **Cost grows with history.** Each authority transaction loads every sealed
  direct close (a JSON-filtered scan of `qm_auth.close_proofs`), and each
  witness record carries the full snapshot. Compaction bounds the log, but not
  the per-commit cost.
- **Failed enrollment needs manual cleanup.** If `RecordWitnessEnrollment`
  fails after `InitFileWitness` has written the genesis log, retrying
  enrollment in the same directory is refused (`ErrWitnessExists`). The
  operator must preserve both copies and investigate the last durable frame
  and storage transaction. Absence of a database record alone does not prove
  that an append failed. There is no automatic reset or re-enrollment.
- **Unix only.** Ownership, device ids, and `flock` are Unix features. On other
  platforms, opening the witness fails closed.
