# Restore safety for leases, keys and deliveries

A backup is not proof of the last write a client saw. Before reopening, the restore barrier needs evidence of the **acknowledged frontier**: the source state after its last acknowledged write, with writers fenced. If the source acknowledged a job key, lease transition, or outbox delivery that is absent from the restore, refuse the whole restore rather than re-creating the job or guessing a floor.

| Recovered state | Required disposition |
| --- | --- |
| A lease counter, lease event, job, delegation, operational key, or outbox table differs from the trusted source frontier | Keep writers fenced. Recover to the frontier; do not guess a higher counter or create a key or job. Compare full rows, including the key's request, object and result, not counts or key presence alone. |
| The rows match, but a key is pending or a cached lease lacks a current or terminal record | Keep writers fenced. The outcome is unknown. |
| The lease counter is behind its current lease or history, or has no space for retirement and another acquisition | Keep writers fenced. |
| An outbox delivery is held (`intent:<surface>`) without receiver proof, or an outside-PGDATA delivery floor shows an uncovered delivery | Keep writers fenced and list each affected delivery (`surface/item effect=<id> (state)`) in the restore report for operator action. Never resend or fabricate an acknowledgement. |

## The `restore_floors` hook

`store reopen verify` and `store reopen release` run the registered `restore_floors` hook on the barrier's maintenance transaction. It adds no schema, journal, or normal writer path.

**Verify.** The hook validates the bound source frontier and store identity, then checks two independent layers in read-only savepoints:

1. **Operational parity and row consistency.** Compares the exact digests (under the barrier's pinned session settings) of `resource_leases`, `resource_lease_events`, `jobs`, `job_events`, `delegations`, `delegation_events`, `idempotency_keys`, `outbox_messages`, `outbox_ledger_entries`, and `outbox_channel_cursors` against the bound source frontier, then verifies no pending `idempotency_keys`, no exhausted or inconsistent lease counters/events, and no orphaned cached lease keys.
2. **Outbox delivery evidence (`OutboxFloorEvidence` / `DeliveryEvidence`).** Decodes `qm_core.outbox_ledger_entries` in the two-phase outbox delivery record format (`outbox-effect/v1` SHA-256 effect IDs, `desk` and `digest/<dest>` delivery channels, companion `intent:<surface>` held rows, excluding the render-only `digest` channel):
   - Any held (`intent:<surface>`) delivery that no qualified receiver (`OutboxReceiptSource`) vouches for is refused and enumerated in the restore report (`surface/item effect=<id> (held)`).
   - When an outside-PGDATA delivery floor (`OutboxFloorEvidence.FloorPath` or `Records`) is supplied, any floor delivery missing from (and not superseded in) the restored database is refused and enumerated (`uncovered_delivered`, `uncovered_held`, or `uncovered_received`).
   - Floor files must live outside PGDATA on an exclusively owned `0600` regular file (`O_NOFOLLOW`), with strict JSON decoding and verified `outbox-effect/v1` effect IDs; missing, unreadable, or corrupt floors and failing receipt sources fail closed.
   - Up to 20 unproved or uncovered deliveries are listed in deterministic order with a count of any remainder. The operator settles each with its destination; nothing is resent.

When the restored store matches the exact fenced frontier, passes all operational row checks, has zero unproved held (`intent:*`) rows, and has no uncovered deliveries against any configured outside-PGDATA floor or receipt source, `VerifyRestore` succeeds. Settled `delivered` rows at the exact frontier are already present in the restored ledger, so reopening writers will not repeat them.

**Release.** When verification passes, the release transaction runs `ApplyRestore` after the barrier's own effects (none of which modify these operational tables). `ApplyRestore` re-runs `VerifyRestore` and then calls `advanceVerifiedLeaseFloors` on the release transaction:

- Every `held` lease is marked `expired` (`end_reason = "restore"`, `ended_at = now`, `holder_missing_since` cleared) and its terminal `expired` event is appended to `qm_core.resource_lease_events` with the original lease ID and fencing token preserved so keyed retries resolve cleanly.
- Every row in `qm_core.resource_leases` has its `fencing` counter incremented by 1, so the next post-restore acquisition issues a token strictly higher than every token issued before the restore.
- All updates roll back atomically if the release transaction aborts. Jobs, delegations, idempotency key results, and outbox delivery ledgers are never modified.

## Tests

- **Transaction tests (`restore_floors_test.go`):** rollback, counter advancement, preserved job/delegation/lease key identity, and non-mutating refusal on 8 inconsistent, exhausted, orphaned, or pending states.
- **End-to-end barrier dump/restore tests (`restore_floors_hook_test.go`):**
  - Lease fencing: dump at fencing 1, release and re-acquire at fencing 2; behind-frontier dump at 1 stays fenced; exact-frontier restore verifies and releases via `RestoreFloorsHook`, retires lease-b, raises the floor to 3, and post-restore acquire issues token 4 (>= 3).
  - Idempotency keys: post-dump keyed job and delegation refuse on behind-frontier restore without fabricating rows; exact-frontier restore preserves key identity on retry; pending keys refuse even at exact parity.
- **Outbox delivery record and floor tests (`restore_floors_outbox_test.go`, `store_recovery_receipts_test.go`):**
  - Exact `outbox-effect/v1` SHA-256 vector, `intent:<surface>` key parsing, and render-only `digest` exclusion.
  - Behind-frontier uncovered delivered and held outbox records refused and enumerated via outside-PGDATA floor JSON in `VerifyReport`.
  - Held `intent:digest/slack` row at exact frontier refused and listed by default (including through `registeredStoreReopenHooks()`), refused on omitted/failing receiver evidence, and released when a qualified `OutboxReceiptSource` vouches for the effect.
  - Settled `delivered` rows at exact frontier release cleanly and stay intact (including append-only floor entries superseded by a newer delivery).
  - Fail-closed floor file security checks (inside PGDATA, `0644`, symlink, missing, `null`, mismatched `effect_id`, relative path).
- **CLI reopen end-to-end (`store_reopen_test.go`):** runs `TestStoreReopenCLIRestoreEndToEnd` with `registeredStoreReopenHooks()`, verifying CLI refusal without `"evidence validator unavailable"` and release running both `event_cursor_refusal` and `restore_floors`.
- **Limits:** no live destination implements `OutboxReceiptSource` yet; tests use deterministic stub receipt sources and private synthetic floor files outside PGDATA.
