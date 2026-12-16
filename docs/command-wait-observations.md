# Comparing a command wait with stored rows

`postgres.AuthorityStore.ObserveCommandWait` is a read-only building block. Given an explicit occurrence reference and the exact command bytes, it reads one repeatable-read snapshot. It requires a `needs_me` task of the named incarnation, one pending human-command obligation and one open active decision sharing the requested target. It checks both versions, the creation position, target attempt, installation, lineage, epoch and fence. It does not parse notes to discover a command. Missing, stale or ambiguous rows yield a conflict and no observation.

The result separates the authority position and root **read from PostgreSQL** from a fingerprint of the core presentation inputs (title, ordered note sequences/actors/bodies, and the optional card JSON). This distinction matters: a card edit can change the displayed content without advancing the authority position. Restoring the original card can reproduce the old fingerprint. Neither matching value proves freshness. The fingerprint is specific to this projection and PostgreSQL's JSONB rendering; it is not a signing format.

Native registrations and structurally identical rows carried across an import look alike to this reader. It does not certify an import, establish a relationship from creation terms, validate deadlines or prove what was attempted. A report would additionally need trusted origin and command bytes, independently witnessed history covering **every** presentation-changing write, a current task revision and operator authorization. Notes alone provide none of those proofs.

## Comparing across a storage boundary

For fenced maintenance on the database host, `CaptureCommandWaitBoundary` samples the occurrence and calls `VerifyAuthorityFrontier` in the **same read-only repeatable-read transaction**, holding the installation's authority lock. It checks the normalized state against the confirmed enrolled file witness and requires the selected fence term to agree. This uses the maintenance connection's existing ability to read the server data directory and the storage owner's trusted witness location. Do not supply a Board-selected path or grant a worker maintenance access. The installation lock serializes cooperating authority commits, not independent core writers.

The returned in-process sample is not an authorization token. Its `RecheckPresentation` compares a fresh verified read of the *same* selection and source. A missing witness or database behind the independent frontier is unavailable; a different occurrence, authority position or card fingerprint is stale. Even if both observations match, the result is **`ErrUnwitnessedWaitPresentation`**, never permission to report: no verified history currently covers a card-only edit followed by its inverse. The check does not repair a restore, authenticate an import or certify the storage owner's physical custody.

**Availability and rollback:** there is no operator opt-in, flag, command or Board integration. No schema, grant, data or configuration changes; reverting the source change needs no migration. The reader never issues a challenge, records a result, answers a choice or sends a worker message.

**Test:** `go test -count=1 ./internal/store/postgres -run '^TestObserveCommandWait$'` uses the package's disposable local PostgreSQL cluster (server binaries required). `TestCommandWaitBoundary` additionally uses an enrolled file witness on a separate test filesystem to distinguish a stale card, a same-value revert and an authority rollback. These are not checks against an installed store.

The witnessed Board wait head that these observations lack is described in [Board command reports](board-command-reports.md).
