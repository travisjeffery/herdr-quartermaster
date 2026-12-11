package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// These are maintenance-transaction operations, not a reopen decision. The
// caller must have fenced all writers and verified the restored tables against
// the exact, independently held acknowledged frontier. In particular, rows in
// resource_leases alone cannot prove that a resource is not missing entirely.
func checkOperationalRestoreRows(ctx context.Context, tx pgx.Tx) error {
	// A pending record can cause a retry to run the operation, even though
	// the key exists. Never promote one to done from its reserved object ID.
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM qm_core.idempotency_keys WHERE state = 'pending')`).Scan(&pending); err != nil {
		return fmt.Errorf("inspect recovered idempotency keys: %w", err)
	}
	if pending {
		return errors.New("pending operational idempotency key: outcome not proved; keep writers fenced")
	}

	// The allocator reads the counter AND the serialized lease. Its event
	// history can also contain a previously issued token. Reject disagreement
	// instead of guessing which representation to repair. Leave room for the
	// retirement increment and for at least the next acquisition.
	var inconsistent bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT FROM qm_core.resource_leases l
		WHERE l.fencing >= 9223372036854775806
		OR (l.lease_json IS NULL AND (l.lease_id <> '' OR l.state <> ''))
		OR (l.lease_json IS NOT NULL AND (
			l.lease_id = '' OR l.state NOT IN ('held','released','expired')
			OR l.lease_json->>'id' IS DISTINCT FROM l.lease_id
			OR l.lease_json->>'resource' IS DISTINCT FROM l.resource
			OR l.lease_json->>'state' IS DISTINCT FROM l.state
			OR jsonb_typeof(l.lease_json->'fencing') IS DISTINCT FROM 'number'
			OR CASE WHEN (l.lease_json->>'fencing') ~ '^[1-9][0-9]{0,18}$'
				THEN (l.lease_json->>'fencing')::numeric > l.fencing ELSE true END))
		OR EXISTS (SELECT FROM qm_core.resource_lease_events e WHERE e.resource = l.resource AND (
			e.fencing > l.fencing OR e.payload_json->'fencing' IS DISTINCT FROM to_jsonb(e.fencing)
			OR e.payload_json->>'event' IS DISTINCT FROM e.event OR e.payload_json->>'resource' IS DISTINCT FROM e.resource
			OR e.payload_json->>'lease' IS DISTINCT FROM e.lease_id)))`).Scan(&inconsistent)
	if err != nil {
		return fmt.Errorf("inspect recovered lease counters: %w", err)
	}
	if inconsistent {
		return errors.New("inconsistent or exhausted recovered lease counter: keep writers fenced")
	}

	// A done keyed acquire can cache an old held token. leaseNow resolves
	// that ID against the current lease or the *last* event; without either
	// it returns the cached result. Do not rewrite the cache or guess that
	// an absent holder released it.
	var orphaned bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT FROM qm_core.idempotency_keys k
		WHERE k.family = 'lease' AND NOT EXISTS (
			SELECT FROM qm_core.resource_leases l
			WHERE l.state = 'held' AND l.resource = k.result_json->>'resource' AND l.lease_id = k.result_json->>'id'
			AND l.lease_json->'fencing' = k.result_json->'fencing')
		AND NOT COALESCE((SELECT e.payload_json->>'event' IN ('released','expired')
			AND e.resource = k.result_json->>'resource' AND e.payload_json->'fencing' = k.result_json->'fencing'
			FROM qm_core.resource_lease_events e WHERE e.lease_id = k.result_json->>'id'
			ORDER BY e.id DESC LIMIT 1), false))`).Scan(&orphaned)
	if err != nil {
		return fmt.Errorf("inspect recovered keyed leases: %w", err)
	}
	if orphaned {
		return errors.New("cached lease has no matching current or terminal record: keep writers fenced")
	}
	return nil
}

// advanceVerifiedLeaseFloors retires all old tokens, including a still-held
// lease whose holder might otherwise receive it back unchanged. Preserve the
// ended lease and its terminal event: keyed retries look them up by lease ID.
// No new lease, holder, acknowledgement or delivery is created. Do not call
// this on a behind-frontier restore. The release owner commits or rolls back.
func advanceVerifiedLeaseFloors(ctx context.Context, tx pgx.Tx, at time.Time) error {
	if at.IsZero() {
		return errors.New("missing restore time")
	}
	if err := checkOperationalRestoreRows(ctx, tx); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `WITH ended AS (
		UPDATE qm_core.resource_leases SET state = 'expired',
			lease_json = (lease_json - 'holder_missing_since') || jsonb_build_object(
				'state','expired','end_reason','restore','ended_at',$1::timestamptz),
			updated_at = $1
		WHERE state = 'held'
		RETURNING resource, lease_id, lease_json
	)
	INSERT INTO qm_core.resource_lease_events (resource, at, event, lease_id, holder_task_id, fencing, payload_json)
	SELECT resource, $1, 'expired', lease_id, COALESCE(lease_json #>> '{holder,bead}',''),
		(lease_json->>'fencing')::bigint, jsonb_build_object('v',1,'at',$1::timestamptz,
			'event','expired','resource',resource,'lease',lease_id,'holder',lease_json #>> '{holder,bead}',
			'fencing',lease_json->'fencing','reason','restore') FROM ended`, at.UTC())
	if err != nil {
		return fmt.Errorf("retire recovered lease holders: %w", err)
	}
	_, err = tx.Exec(ctx, `UPDATE qm_core.resource_leases SET fencing = fencing + 1, updated_at = $1`, at.UTC())
	return err
}
