# Reporting command outcomes on PostgreSQL-backed Board waits

On the PostgreSQL store, an operator can record the outcome of a command a
waiting task asked them to run (`board-report/1`). The paired question stays
unanswered. The report means only "this operator reported this outcome for this
exact request". It is not evidence that the command ran, succeeded or had any
effect.

**Disabled by default.** Every entry point refuses with
`unsupported_authority` / `operator_provenance_unverified` until the storage
owner supplies a report policy. Nothing in this release supplies one, enables
a Board control for it, or provisions a key. The release adds the authority
operations, their storage and the write guard. Enabling them is a separate
operator decision, described below.

## What a report does and does not do

A committed report, in one witness-sealed authority transaction:

- spends the challenge's one-use nonce;
- marks exactly that obligation version `resolved` with the digest of the
  confirmed report body as `reported_outcome_digest`;
- advances the Board wait revision and marks the wait head `reported`;
- stores an immutable report record (body, challenge, signer fingerprint,
  policy generation, signed-payload digest, reported and commit times); and
- appends one `obligation.report` audit entry with reason `board-report/1`.

It does **not** answer or select an option on the paired choice, change the
task status, write a note, execute the command, create a receipt, close the
task, revive suppressed effects, enqueue a delivery or wake a worker. The
worker resume path still refuses because the paired choice is open. Reopen the
choice separately to answer it. Readers must treat `obligation.report` as a
report, not an answer.

## Which waits are reportable

A wait is reportable only when all of the following hold:

- The task is governed by the wait authority, is `needs_me`, and its current
  incarnation has **exactly one** pending `human_command` obligation and
  **exactly one** open, unanswered, active choice that shares the obligation's
  target. If either count is different, the wait is ambiguous and no challenge
  is issued.
- The storage owner **armed** the wait. Arming seals a wait head containing:
  - the exact command bytes, which must hash to the registered command digest
    and display losslessly (valid UTF-8 with no control or format
    characters);
  - the selection tuple; and
  - a digest of every presentation input: title, ordered notes, question
    card, choice terms, and the identities and states of sibling obligations
    and choices.

  The obligation's origin must be provable:
  - **Native:** the obligation's own `obligation.register` commit is in this
    store's sealed commit log and its audit.
  - **Structured import:** a cutover certificate (`board-import/1`), signed
    by a certifier key in the policy, maps one source occurrence
    (installation, lineage, root, task, incarnation, obligation version,
    creation position, command digest, choice and revision) to the same
    target occurrence. The certificate must name this store's seeded cutover
    position and root. Each source occurrence may be mapped only once.

  A wait version is armed at most once.
- **Text-only waits are refused.** A `RUN:` note or question-card text
  carried across an import, with no structured obligation or certificate,
  shows *"This wait has no verifiable command occurrence; reporting is
  unavailable."* No challenge, head, backfill or inferred result is created.
  Today's importer does not produce cutover certificates, so imported waits
  are unsupported unless the storage owner issues one separately.

While a head is active and its obligation pending and choice open, a database
trigger refuses every non-authority write to the task's title, status,
incarnation, notes and question card (SQLSTATE `42501`, message prefix
`board_wait:`). To change such a wait, **retire** the head first. That
obligation version can then no longer be reported through the Board. Every
presentation, challenge and commit recomputes the head from the actual rows
under the installation lock, checks it against the witness-sealed head and
requires the confirmed witness frontier. An edit, a partial restore of core
rows or a full database rollback is therefore refused. No step ever re-baselines
a head from the current rows.

## Report protocol

1. **Present** (`PresentBoardWait`): an entitled operator session reads the
   selection and exact command bytes. The choice is shown read-only. A
   carrier without a rich-read grant cannot read the selection.
2. **Attempt the command yourself**, outside Quartermaster. The report form
   never runs it.
3. **Challenge** (`IssueBoardReportChallenge`): submit the displayed
   selection, the exact attempted bytes, an explicit outcome (`success` or
   `failure`; there is no default) and a nonblank single-line summary of at
   most 512 bytes. Do not include output or secrets. If the attempted bytes
   differ from the displayed command, the request is refused: report the
   occurrence you actually attempted. The authority freezes the body, the
   current policy generation and the signing fields into a server-generated
   challenge that expires after five minutes.
4. **Sign** on the separate signer. The signer must independently show the
   task, occurrence, command, revision, outcome and summary. It must compute
   the command and body digests itself and sign
   `"qm/v2/human_command_report" || 0x00 || CanonicalJSONUTF8(fields)` with
   the channel's Ed25519 key. `fields` are the 15 members returned by
   `BoardReportChallenge.SigningInput()`, with disposition `resolved` and
   `reported_outcome_digest = SHA256(CanonicalJSONUTF8(body))`. The body is
   `{profile:"board-report/1", selection, attempted_command_digest,
   policy_generation, outcome, summary}`.
5. **Commit** (`CommitBoardReport`): submit the challenge ID, the exact body,
   the reported time and the signature. The first valid commit wins. Replays
   return `nonce_spent`. A competing challenge for the same version fails
   without spending its nonce. A new challenge cannot replace a recorded
   report. A lost reply means the outcome is unknown. Read the obligation
   with an entitled session before any retry.

Generic `human_command_report` challenges and commits (`IssueChallenge`,
`CommitCommandReport`) refuse any obligation version that has a Board head,
with reason `board_report_profile_required`.

## Enabling (storage owner)

These steps require explicit authorization for a specific installation. They
are not performed by this change.

1. Confirm the separation of custody the design requires:
   - workers cannot connect as `qm_authority` or the owner role;
   - workers cannot write the witness directory or the policy file; and
   - the signer key never exists on the worker host.

   On a host where one OS user maps to every database role, this separation
   does not exist; leave reporting disabled.
2. Write the policy file outside any worker-writable location, mode `0600` or
   `0644` and not a symlink:

   ```json
   {
     "profile": "board-report/1",
     "scope": "human_command_report",
     "installation_id": "<installation id>",
     "history_lineage": "<history lineage>",
     "generation": 1,
     "channels": [{
       "channel_id": "board-op-1",
       "principal": "operator",
       "ed25519_public_key": "<base64 of the 32-byte public key>",
       "fingerprint": "sha256:<hex SHA-256 of the raw public key>",
       "not_before": "2026-01-01T00:00:00Z",
       "not_after": "2026-07-01T00:00:00Z",
       "enabled": true
     }],
     "import_certifiers": []
   }
   ```

   The parser refuses:
   - unknown or duplicate members;
   - a fingerprint that does not match its key;
   - a key used twice, including between a channel and a certifier; and
   - a policy for another installation.
3. Construct the authority engine with
   `EngineConfig{RequireWitnessEnrollment: true, BoardReportPolicy:
   waitauthority.BoardReportPolicyFile("<path>")}` over the PostgreSQL
   `AuthorityStore`. That store implements the Board presentation backend. The
   file is re-read on every operation.
4. Arm each eligible wait right after its obligation is registered and its
   choice published (`ArmBoardWait`, maintenance session).

**Revocation and rotation:** publish a higher `generation` with the channel
disabled or replaced. Outstanding challenges at the old generation then fail,
even with valid signatures. Reports already committed stay recorded.
Restoring an older policy file is refused once a higher generation has been
recorded in sealed state.

**Disable or roll back:** remove the policy file, or stop passing
`BoardReportPolicy`. Every operation then refuses before any protected lookup.
Migration `0010_board_command_reports` only adds tables, a definer-rights
lookup and the write guard. With no heads, the guard never refuses a write.

## Remaining steps outside this change

- A Board control or CLI that carries the four calls above, and the separate
  signer, are not shipped. The terminal Board's PostgreSQL path still offers no
  report action.
- Arming is a separate maintenance call. Edits between registration and
  arming are not guarded. Arm before presenting the wait.
- The storage owner issues cutover certificates out of band. The importer does
  not produce them.

## Tests

`go test ./internal/waitauthority -run TestBoardReport` covers the protocol
against an in-memory store:

- the design's body digest vector;
- strict policy parsing;
- the disabled default with zero protected lookups;
- accepted failure and success reports that leave the choice, status,
  receipts, deliveries and outbox untouched;
- replay, already-reported, ambiguous, text-only, imported-without-certificate,
  certified-import and stale (edited, status, incarnation, sibling, retired)
  selections;
- attempted-command substitution, altered body, wrong key, unsigned and
  generic-route submissions;
- expiry at equality, revocation and policy rollback;
- concurrent conflicting commits; and
- unauthorized and carrier callers.

`go test ./internal/store/postgres -run TestBoardCommandReportPostgres` repeats
the end-to-end path on a disposable cluster with an enrolled file witness. It
checks the write guard for every presentation input and role, exactly one
winner under concurrent commits, and refusal after a database rollback behind
the witness and after a guard-bypassing core edit. These are not checks
against an installed store.
