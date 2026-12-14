package main

import (
	"context"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// BeadsAuthority binds a Beads handle to a single-authority
// waitauthority.Engine backed by PostgreSQL (PostgresAuthorityStore).
type BeadsAuthority struct {
	beads   Beads
	backend waitauthority.StorageBackend
	engine  *waitauthority.Engine
}

// NewBeadsAuthority opens a single-authority handle backed by
// PostgresAuthorityStore (as qm_authority) when [store] backend = "postgres"
// is active. Non-PostgreSQL modes (including retired Dolt/MySQL Beads storage)
// fail closed with 503 unsupported_authority.
func NewBeadsAuthority(
	b Beads,
	installationID string,
	cfg waitauthority.EngineConfig,
	witness waitauthority.Witness,
	clock waitauthority.Clock,
) (*BeadsAuthority, *waitauthority.ProtocolError) {
	rt, ok, err := openRuntimePG(context.Background())
	if err != nil {
		return nil, waitauthority.NewError(waitauthority.CodeUnavailable, nil, "%v", err)
	}
	if !ok {
		return nil, waitauthority.NewError(
			waitauthority.CodeUnsupportedAuthority,
			map[string]any{
				"reason":           "postgres_store_required",
				"required_backend": storeBackendPG,
			},
			"Single-authority ApplyWait requires the PostgreSQL store backend ([store] backend = \"postgres\"); legacy Dolt/MySQL Beads authority has been retired.",
		)
	}
	a, aerr := rt.authority(context.Background())
	if aerr != nil {
		return nil, waitauthority.NewError(waitauthority.CodeUnavailable, nil, "%v", aerr)
	}
	if installationID != a.store.InstallationID() || witness != nil || clock != nil {
		return nil, waitauthority.NewError(waitauthority.CodeInvalidRequest, nil, "Postgres authority requires the enrolled installation, configured witness and system clock.")
	}
	cfg.RequireWitnessEnrollment = true
	eng, eerr := waitauthority.NewEngine(cfg, a.store, a.witness, nil)
	if eerr != nil {
		return nil, waitauthority.NewError(waitauthority.CodeInvalidRequest, nil, "%v", eerr)
	}
	return &BeadsAuthority{
		beads:   b,
		backend: a.store,
		engine:  eng,
	}, nil
}

func (a *BeadsAuthority) Engine() *waitauthority.Engine         { return a.engine }
func (a *BeadsAuthority) Backend() waitauthority.StorageBackend { return a.backend }
