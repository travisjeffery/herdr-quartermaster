-- Index operational idempotency key lookups by (family, object_id) (used by
-- delegation-wait queries) and add a partial index for bounded TTL sweeps of
-- stale pending delegation-wait rows ordered by creation time.

CREATE INDEX IF NOT EXISTS idx_idempotency_keys_family_object
    ON qm_core.idempotency_keys (family, object_id);

CREATE INDEX IF NOT EXISTS idx_idempotency_keys_delegation_wait_pending_created
    ON qm_core.idempotency_keys (created_at, client_key)
    WHERE family = 'delegation-wait' AND state = 'pending';
