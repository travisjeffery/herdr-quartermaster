package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// VerifyAuthorityFrontier is the read-only maintenance contract. Call on the
// database host, in the caller's consistent transaction with writers fenced.
// No writer connection, enrollment, repair, or release is attempted. The
// directory must be on an independently provisioned, trusted durable volume;
// different device IDs are necessary but cannot prove hardware independence.
func VerifyAuthorityFrontier(ctx context.Context, tx pgx.Tx, witnessDir string) (waitauthority.ContinuityResult, error) {
	refuse := func(err error) (waitauthority.ContinuityResult, error) {
		return waitauthority.ContinuityResult{Status: waitauthority.ContinuityUnavailable}, err
	}
	var id, root, pgdata string
	rows, err := tx.Query(ctx, `SELECT installation_id, state_root, current_setting('data_directory') FROM qm_auth.installations LIMIT 2`)
	if err != nil {
		return refuse(err)
	}
	_, err = pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (struct{}, error) {
		return struct{}{}, row.Scan(&id, &root, &pgdata)
	})
	if err != nil {
		return refuse(fmt.Errorf("authority installation unavailable or ambiguous: %w", err))
	}
	snap, err := authLoadSnapshot(ctx, tx, id, false)
	if err != nil {
		return refuse(err)
	}
	if root != waitauthority.ComputeStateRoot(snap) {
		return refuse(errors.New("stored authority root differs from normalized state"))
	}
	w, err := waitauthority.OpenFileWitnessContext(ctx, waitauthority.FileWitnessOptions{Dir: witnessDir, ProtectedPaths: []string{pgdata}})
	if err != nil {
		return refuse(err)
	}
	return w.VerifyEnrolledSnapshot(ctx, snap)
}
