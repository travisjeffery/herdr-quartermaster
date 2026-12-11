package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// RestoreFloorsHook contributes operational restore checks and lease floor
// advancement to the existing restore barrier.
//
// VerifyRestore requires exact operational table parity with the bound source
// frontier, consistent recovered lease and idempotency rows, and settled
// outbox deliveries. By default (when Deliveries is nil) it inspects
// qm_core.outbox_ledger_entries in the outbox delivery record format and
// refuses if any delivery is held ("intent:*") without receiver proof; when an
// outside-PGDATA DeliveryEvidence source (such as OutboxFloorEvidence) is
// supplied, it also detects and lists deliveries uncovered by the restore or
// unproved by receiver receipts.
//
// ApplyRestore re-checks VerifyRestore inside the release transaction and then
// retires every recovered lease token and advances every resource_leases
// fencing floor.
type RestoreFloorsHook struct {
	Deliveries DeliveryEvidence
}

// DeliveryEvidence checks restored outbox deliveries against evidence outside
// PGDATA (an external delivery ledger floor and/or receiver-side receipts). It
// returns every delivery that is uncovered or unproved; an error means the
// evidence itself is unavailable or unreadable.
type DeliveryEvidence interface {
	UnprovedDeliveries(ctx context.Context, tx pgx.Tx, in RestoreHookInput) ([]UnprovedDelivery, error)
}

// UnprovedDelivery is one delivery whose destination outcome is unknown or
// missing from the restored database.
type UnprovedDelivery struct {
	Surface  string `json:"surface"`
	ItemID   string `json:"item_id"`
	EffectID string `json:"effect_id"`
	State    string `json:"state"`
}

// UnprovedDeliveriesError lists deliveries an operator must settle with their
// destinations before writers are released. Nothing is resent.
type UnprovedDeliveriesError struct {
	Deliveries []UnprovedDelivery
}

const unprovedListMax = 20

func (e *UnprovedDeliveriesError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d delivery outcome(s) unproved; settle each with its destination before releasing writers, do not resend:", len(e.Deliveries))
	for i, d := range e.Deliveries {
		if i == unprovedListMax {
			fmt.Fprintf(&b, " and %d more", len(e.Deliveries)-i)
			break
		}
		fmt.Fprintf(&b, " %s/%s effect=%s (%s);", d.Surface, d.ItemID, d.EffectID, d.State)
	}
	return strings.TrimSuffix(b.String(), ";")
}

var _ RestoreHook = RestoreFloorsHook{}

func (RestoreFloorsHook) Name() string { return "restore_floors" }

func (h RestoreFloorsHook) VerifyRestore(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
	if err := verifyOperationalIdentity(ctx, tx, in); err != nil {
		return err
	}
	tableErr := runReadOnlySavepoint(ctx, tx, func(sp pgx.Tx) error {
		return verifyOperationalTables(ctx, sp, in)
	})
	deliveryErr := runReadOnlySavepoint(ctx, tx, func(sp pgx.Tx) error {
		return h.verifyDeliveries(ctx, sp, in)
	})
	return errors.Join(tableErr, deliveryErr)
}

// ApplyRestore runs inside the barrier's release transaction after the
// barrier's own effects, none of which touch the operational tables, so the
// parity check still applies.
func (h RestoreFloorsHook) ApplyRestore(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
	if err := h.VerifyRestore(ctx, tx, in); err != nil {
		return err
	}
	return advanceVerifiedLeaseFloors(ctx, tx, in.Now)
}

func (h RestoreFloorsHook) verifyDeliveries(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
	ev := h.Deliveries
	if ev == nil {
		ev = OutboxFloorEvidence{}
	}
	unproved, err := ev.UnprovedDeliveries(ctx, tx, in)
	if err != nil {
		return fmt.Errorf("delivery evidence unavailable: %w; keep writers fenced", err)
	}
	if len(unproved) == 0 {
		return nil
	}
	return &UnprovedDeliveriesError{Deliveries: dedupeAndSortUnproved(unproved)}
}

// runReadOnlySavepoint runs fn under a savepoint and always rolls it back so a
// SQL error in one check never aborts tx for sibling checks.
func runReadOnlySavepoint(ctx context.Context, tx pgx.Tx, fn func(pgx.Tx) error) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	checkErr := fn(sp)
	if rerr := sp.Rollback(ctx); rerr != nil && checkErr == nil {
		return rerr
	}
	return checkErr
}

func verifyOperationalIdentity(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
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
		return fmt.Errorf("read store identity: %w", err)
	}
	if installation != f.InstallationID || lineage != f.HistoryLineage {
		return errors.New("operational restore evidence has a foreign store identity")
	}
	return nil
}

// Check the required table names explicitly: absence on both sides is not
// zero rows at the frontier. Use exactly the barrier's digest implementation
// and its pinned session settings, not a second snapshot or a second witness.
func verifyOperationalTables(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
	for _, s := range digestSessionSQL {
		if _, err := tx.Exec(ctx, s); err != nil {
			return fmt.Errorf("prepare operational digest session: %w", err)
		}
	}
	f := in.Frontier
	var errs []error
	for _, table := range []string{
		"resource_leases",
		"resource_lease_events",
		"jobs",
		"job_events",
		"delegations",
		"delegation_events",
		"idempotency_keys",
		"outbox_messages",
		"outbox_ledger_entries",
		"outbox_channel_cursors",
	} {
		want, ok := f.Tables["qm_core."+table]
		if !ok {
			errs = append(errs, fmt.Errorf("missing source frontier for qm_core.%s", table))
			continue
		}
		actual, err := digestOneTable(ctx, tx, (pgx.Identifier{"qm_core", table}).Sanitize())
		if err != nil {
			errs = append(errs, fmt.Errorf("inspect recovered qm_core.%s: %w", table, err))
			return errors.Join(errs...)
		}
		if actual != want {
			errs = append(errs, fmt.Errorf("recovered qm_core.%s does not match the source frontier; keep writers fenced", table))
		}
	}
	if err := checkOperationalRestoreRows(ctx, tx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
