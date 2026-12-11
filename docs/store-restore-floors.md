# Restore safety for leases, keys and deliveries

A backup is not proof of the last write a client saw. Before reopening, the restore barrier needs evidence of the **acknowledged frontier**: the source state after its last acknowledged write, with writers fenced. If the source acknowledged a job key that is absent from the restore, refuse the whole restore rather than re-create the job.

| Recovered state | Required disposition |
| --- | --- |
| A lease counter, lease event, job, delegation or operational key differs from the trusted source frontier | Keep writers fenced. Recover to the frontier; do not guess a higher counter or create a key or job. Compare full rows, including the key's request, object and result, not counts or key presence alone. |
| The rows match, but a key is pending or a cached lease lacks a current or terminal record | Keep writers fenced. The outcome is unknown. |
| The lease counter is behind its current lease or history, or has no space for retirement and another acquisition | Keep writers fenced. |
| The destination's delivery outcome is unknown | Keep writers fenced. A sender ledger row (including an absent row), a WAL position, or an intent is not a destination receipt. Reconciliation must not call a sink or mark an item delivered. |

## Maintenance transaction

`store reopen verify` runs the registered `restore_floors` hook on the barrier's maintenance transaction. It compares operational table digests with the bound source frontier and checks lease and key consistency. The hook adds no schema, journal or normal writer path. **Release is disabled:** until the delivery side supplies independent per-destination outcomes, verification reports them as unproved, and the apply hook returns an error without writing.

Only after the barrier proves exact parity and independent delivery coverage may its release transaction retire the restored leases. The helper advances every resource counter and records an `expired` event for each held lease, keeping the old ID and token as history. This matters because a holder asking again would otherwise receive its existing token, and a keyed acquire can consult the last event for an old lease ID. Counter advancement and retirement roll back with the caller's transaction. Jobs, delegations, key results and delivery ledgers are not modified.

The transaction tests cover rollback, the next token, preserved key identity, and refusal on inconsistent or pending state. Dump/restore tests run the real barrier against a copy missing an acknowledged job and a copy at exact table parity. In both cases writers remain fenced and no key is fabricated. These tests do not establish a delivery outcome.
