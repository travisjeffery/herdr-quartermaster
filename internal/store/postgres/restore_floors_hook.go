package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RestoreFloorsHook contributes findings to the existing restore barrier. A
// matching PG ledger is not proof of what a destination actually received.
// Until the delivery side supplies independent, per-destination evidence,
// both verification and application must return an error, even for exact
// database parity. There is deliberately no acceptance flag or test override.
type RestoreFloorsHook struct{}

var _ RestoreHook = RestoreFloorsHook{}

var errDeliveryUnproved = errors.New("desk/digest delivery outcomes unproved: independent per-destination receipts unavailable; keep writers fenced, do not resend")

func (RestoreFloorsHook) Name() string { return "restore_floors" }

func (RestoreFloorsHook) VerifyRestore(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
	return errors.Join(verifyOperationalFrontier(ctx, tx, in), errDeliveryUnproved)
}

func (RestoreFloorsHook) ApplyRestore(context.Context, pgx.Tx, RestoreHookInput) error {
	return errDeliveryUnproved
}

// Check the required table names explicitly: absence on both sides is not
// zero rows at the frontier. Use exactly the barrier's digest implementation
// and its pinned session settings, not a second snapshot or a second witness.
func verifyOperationalFrontier(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
	f := in.Frontier
	if err := f.validate(); err != nil {
		return err
	}
	sum, err := f.SHA256()
	if err != nil || sum != in.FrontierSHA256 || in.Bound == nil || !in.Bound.Equal(f.Incarnation) {
		return errors.New("operational restore evidence does not match the bound source frontier")
	}
	var installation, lineage string
	if err := tx.QueryRow(ctx, `SELECT installation_id, history_lineage FROM qm_core.store_identity WHERE id=1`).Scan(&installation, &lineage); err != nil {
		return err
	}
	if installation != f.InstallationID || lineage != f.HistoryLineage {
		return errors.New("operational restore evidence has a foreign store identity")
	}
	for _, table := range []string{"resource_leases", "resource_lease_events", "jobs", "job_events", "delegations", "delegation_events", "idempotency_keys", "outbox_ledger_entries", "outbox_channel_cursors"} {
		want, ok := f.Tables["qm_core."+table]
		if !ok {
			return fmt.Errorf("missing source frontier for qm_core.%s", table)
		}
		actual, err := digestOneTable(ctx, tx, (pgx.Identifier{"qm_core", table}).Sanitize())
		if err != nil {
			return fmt.Errorf("inspect recovered qm_core.%s: %w", table, err)
		}
		if actual != want {
			return fmt.Errorf("recovered qm_core.%s does not match the source frontier; keep writers fenced", table)
		}
	}
	return checkOperationalRestoreRows(ctx, tx)
}
