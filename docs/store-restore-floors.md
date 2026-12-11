# Restore safety for leases, keys and deliveries

A backup is not proof of the last write a client saw. Before reopening, the restore barrier needs evidence of the **acknowledged frontier**: the source state after its last acknowledged write, with writers fenced. If the source acknowledged a job key that is absent from the restore, refuse the whole restore rather than re-create the job.

| Recovered state | Required disposition |
| --- | --- |
| A lease counter, lease event, job, delegation or operational key differs from the trusted source frontier | Keep writers fenced. Recover to the frontier; do not guess a higher counter or create a key or job. Compare full rows, including the key's request, object and result, not counts or key presence alone. |
| The rows match, but a key is pending or a cached lease lacks a current or terminal record | Keep writers fenced. The outcome is unknown. |
| The lease counter is behind its current lease or history, or has no space for retirement and another acquisition | Keep writers fenced. |
| The destination's delivery outcome is unknown | Keep writers fenced. A sender ledger row (including an absent row), a WAL position, or an intent is not a destination receipt. Reconciliation must not call a sink or mark an item delivered. |

## Maintenance transaction

`internal/store/postgres/restore_floors.go` contains the lease and key portion of reconciliation. It is not a command, a writer admission check, or a source of independent evidence. It adds no schema, receipt writer or changes to normal acquisition and submission. There is no production caller on its standalone base.

Only after the barrier proves exact parity and independent delivery coverage may its release transaction retire the restored leases. The helper advances every resource counter and records an `expired` event for each held lease, keeping the old ID and token as history. This matters because a holder asking again would otherwise receive its existing token, and a keyed acquire can consult the last event for an old lease ID. Counter advancement and retirement roll back with the caller's transaction. Jobs, delegations, key results and delivery ledgers are not modified.

The isolated tests cover this transaction, rollback, the next token, preserved key identity, and refusal on inconsistent or pending state. They do **not** establish that a restore reached the acknowledged frontier or that a destination acknowledged a delivery. Without those proofs the store must not reopen.
