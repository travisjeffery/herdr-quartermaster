# Comparing a command wait with stored rows

`postgres.AuthorityStore.ObserveCommandWait` is a read-only building block. Given an explicit occurrence reference and the exact command bytes, it reads one repeatable-read snapshot. It requires a `needs_me` task of the named incarnation, one pending human-command obligation and one open active decision sharing the requested target. It checks both versions, the creation position, target attempt, installation, lineage, epoch and fence. It does not parse notes to discover a command. Missing, stale or ambiguous rows yield a conflict and no observation.

The result separates the authority position and root **read from PostgreSQL** from a fingerprint of the core presentation inputs (title, ordered note sequences/actors/bodies, and the optional card JSON). This distinction matters: a card edit can change the displayed content without advancing the authority position. Restoring the original card can reproduce the old fingerprint. Neither matching value proves freshness. The fingerprint is specific to this projection and PostgreSQL's JSONB rendering; it is not a signing format.

Native registrations and structurally identical rows carried across an import look alike to this reader. It does not certify an import, establish a relationship from creation terms, validate deadlines or prove what was attempted. A report would additionally need trusted origin and command bytes, independently witnessed history covering **every** presentation-changing write, a current task revision and operator authorization. Notes alone provide none of those proofs.

**Availability and rollback:** there is no operator opt-in, flag, command or Board integration. No schema, grant, data or configuration changes; reverting the source change needs no migration. The reader never issues a challenge, records a result, answers a choice or sends a worker message.

**Test:** `go test -count=1 ./internal/store/postgres -run '^TestObserveCommandWait$'` uses the package's disposable local PostgreSQL cluster (server binaries required). It is not a check against an installed store.
