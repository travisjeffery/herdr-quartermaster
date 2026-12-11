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

## Read-only frontier contract for restore and reopen gates

For offline restore verification, call `postgres.VerifyAuthorityFrontier(ctx, tx,
 witnessDir)` in the maintenance transaction while writers are fenced. It reads
PGDATA from the connected server and checks the enrolled witness against the
normalized authority rows and saved root. Require **both** a nil error and
`result.Verified()`; a missing installation is not a verified empty frontier.
This function cannot enroll, replay, release, or dial a writer. Recheck inside
the release transaction. Deployment still needs independent custody, a durable
mount, and proof that old writers have been fenced.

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

## Configuration and enrollment

- Directory: set `QUARTERMASTER_AUTHORITY_WITNESS_DIR` (or a legacy prefix from
  `envNames`) to an absolute, owner-only directory on a different device from
  PGDATA. If it is unset, Postgres closes are refused.
- Enrollment: `pgRuntime.enrollAuthorityWitness(ctx, dir, actor)` is explicit
  and one-shot. If no `qm_auth.installations` row exists, it seeds one using
  the cluster installation id. It refuses a STOPPED installation and any
  directory that already holds a log. It anchors the witness at the current
  committed snapshot, then seals a `witness.enroll` audit entry that names the
  witness id. An installation that already has an enrollment entry refuses any
  further enrollment, so a lost witness cannot be quietly replaced. Before
  enrollment, Postgres closes are refused.

## Limitations

- **No CLI or config key yet.** Enrollment, status, explicit re-verification,
  and release are Go entry points (`enrollAuthorityWitness`,
  `authorityContinuityStatus`, `verifyAuthorityContinuity`,
  `releaseAuthorityBarrier`). They still need a `quartermaster store witness
  {init,status,verify,release}` command branch and a `[store]
  authority_witness_dir` key, and those files belong to other work. Until both
  exist, a live Postgres install cannot enroll from the CLI, so Postgres
  closes are refused.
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
- **Close side effects before sealing.** `closeBead` writes its verifier or
  operator note and clears rollout and autoresearch labels before it calls the
  sealed close. If the authority refuses the close, those notes and label
  changes stay on a task that is still open. Fixing this needs a preflight in
  `accept.go`, which belongs to other work.
- **Failed enrollment needs manual cleanup.** If `RecordWitnessEnrollment`
  fails after `InitFileWitness` has written the genesis log, retrying
  enrollment in the same directory is refused (`ErrWitnessExists`). The
  operator must preserve both copies and investigate the last durable frame
  and storage transaction. Absence of a database record alone does not prove
  that an append failed. There is no automatic reset or re-enrollment.
- **Unix only.** Ownership, device ids, and `flock` are Unix features. On other
  platforms, opening the witness fails closed.
