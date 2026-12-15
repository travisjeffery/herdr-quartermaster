package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// ErrUnwitnessedWaitPresentation means that the authority frontier was verified
// but the core projection has no witnessed change history. It is a refusal,
// including when two reads appear identical.
var ErrUnwitnessedWaitPresentation = errors.New("command wait presentation history is not witnessed")

// CommandWaitBoundary is an in-process maintenance sample, not a capability.
// A zero value is unusable. It retains neither command bytes nor note/card text.
type CommandWaitBoundary struct {
	db            *DB
	witnessDir    string
	ref           CommandWaitRef
	commandDigest string
	initial       commandWaitSample
}

type commandWaitSample struct {
	witnessID   string
	observation CommandWaitObservation
}

// CaptureCommandWaitBoundary samples the structural occurrence and *authority*
// frontier together. Like VerifyAuthorityFrontier it is for the trusted database
// host, fenced maintenance, and an independently provisioned witness directory
// selected by the storage owner, not by a Board or other submitting client.
// A successful capture does not establish the continuity of the presentation.
func CaptureCommandWaitBoundary(ctx context.Context, db *DB, witnessDir string, ref CommandWaitRef, command []byte) (*CommandWaitBoundary, error) {
	if !ref.valid() || !waitauthority.ValidateIdentifier(ref.InstallationID) || !waitauthority.ValidateIdentifier(ref.HistoryLineage) || ref.FenceTerm < 1 || len(command) == 0 {
		return nil, fmt.Errorf("%w: invalid command wait boundary", store.ErrInvalidInput)
	}
	b := &CommandWaitBoundary{db: db, witnessDir: witnessDir, ref: ref, commandDigest: waitauthority.SHA256Digest(command)}
	initial, err := b.sample(ctx)
	if err != nil {
		return nil, err
	}
	b.initial = initial
	return b, nil
}

func (b *CommandWaitBoundary) sample(ctx context.Context) (commandWaitSample, error) {
	var zero commandWaitSample
	if b == nil || b.db == nil || b.db.Pool() == nil || b.witnessDir == "" {
		return zero, fmt.Errorf("%w: missing command wait verification source", store.ErrUnavailable)
	}
	tx, err := b.db.Pool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return zero, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// Same lock order as the authority writer: installation, then witness. A
	// snapshot that predates an intervening sealed commit cannot verify.
	if err := authLock(ctx, tx, authorityInstallationLockKey(b.ref.InstallationID)); err != nil {
		return zero, err
	}
	obs, err := observeCommandWaitTx(ctx, tx, b.ref, b.commandDigest)
	if err != nil {
		return zero, err
	}
	frontier, err := VerifyAuthorityFrontier(ctx, tx, b.witnessDir)
	if err != nil {
		return zero, fmt.Errorf("%w: command wait authority frontier (%s): %w", store.ErrUnavailable, frontier.Status, err)
	}
	// VerifyAuthorityFrontier validates enrollment, normalized root, position,
	// epoch, clock and confirmed ACTIVE state. Require the witness fence to
	// match the *selected* storage term too; equal roots aren't a fence check.
	if !frontier.Verified() || frontier.WitnessFenceTerm != uint64(b.ref.FenceTerm) {
		return zero, fmt.Errorf("%w: command wait authority fence not verified", store.ErrConflict)
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, err
	}
	return commandWaitSample{witnessID: frontier.WitnessID, observation: obs}, nil
}

// RecheckPresentation verifies a fresh sample using the original selection and
// witness source. A change in the occurrence, core projection, witness or even
// an unrelated authority commit is conservatively stale. With today's schema
// a matching sample still returns ErrUnwitnessedWaitPresentation: the enrolled
// root does not cover core-only card/note edits (including edit-and-revert).
func (b *CommandWaitBoundary) RecheckPresentation(ctx context.Context) error {
	now, err := b.sample(ctx)
	if err != nil {
		return err
	}
	if now != b.initial {
		return fmt.Errorf("%w: command wait boundary changed", store.ErrConflict)
	}
	return ErrUnwitnessedWaitPresentation
}
