package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// store_authority_witness.go wires the rollback-independent authority witness
// (RFC decision D7) into the Postgres runtime and exposes the operator-only
// `quartermaster store witness` lifecycle CLI:
//
//   - Every authority write (today: the CLI task close) runs through the
//     waitauthority Engine over postgres.AuthorityStore and is sealed against a
//     durable waitauthority.FileWitness outside PGDATA before PostgreSQL
//     commits.
//   - Lock order: every authority transaction takes the PostgreSQL installation
//     advisory lock and row locks first, then takes the witness flock and holds
//     it across COMMIT until the database reply is confirmed. Callers must
//     never invert this order.
//   - The first authority use in each process runs a startup continuity gate:
//     the read-only Engine.CheckContinuity, and on any mismatch a durable
//     EnterStoppedBarrier followed by Engine.VerifyRestoreContinuity. Writes
//     stay refused until an explicit ReleaseFromStopped.
//   - Enrollment is explicit and one-shot (enrollAuthorityWitness / `store
//     witness init`); nothing here auto-enrolls, re-enrolls, re-anchors, or
//     resets a witness, and fenced maintenance never opens a normal writer.

func init() {
	storeSubcommands["witness"] = storeWitnessCmd
}

// authorityWitnessDirSuffix names the environment variable (with the tool and
// legacy prefixes from envNames) holding the absolute witness directory.
const authorityWitnessDirSuffix = "AUTHORITY_WITNESS_DIR"

var (
	// errAuthorityWitnessNotConfigured: no witness directory is configured, so
	// authority writes are refused.
	errAuthorityWitnessNotConfigured = errors.New("postgres authority witness directory is not configured")
	// errAuthorityNotEnrolled: the store has no enrolled authority installation.
	errAuthorityNotEnrolled = errors.New("postgres authority witness is not enrolled")
	// errAuthorityStopped: the authority is held in the fail-closed STOPPED
	// barrier (or failed its startup continuity gate) until explicit release.
	errAuthorityStopped = errors.New("postgres authority is STOPPED: witness continuity not verified")
)

// authorityWitnessAllowSameDevice lets isolated fixtures whose ephemeral PGDATA
// and witness share a filesystem open the witness. Production never sets it,
// and the continuity report shows same_device_override whenever it applied.
var authorityWitnessAllowSameDevice bool

type pgAuthority struct {
	store   *postgres.AuthorityStore
	witness *waitauthority.FileWitness
	engine  *waitauthority.Engine
	gate    waitauthority.ContinuityResult
}

// authorityContinuityReport is the read-only verified frontier/continuity
// result for restore and reopen gates.
type authorityContinuityReport struct {
	Continuity   waitauthority.ContinuityResult     `json:"continuity"`
	WitnessID    string                             `json:"witness_id,omitempty"`
	EnrolledID   string                             `json:"enrolled_witness_id,omitempty"`
	Independence *waitauthority.WitnessIndependence `json:"independence,omitempty"`
}

// Verified reports a continuity-verified ACTIVE authority whose witness is the
// one recorded at enrollment on an independently qualified location.
func (r authorityContinuityReport) Verified() bool {
	return r.Continuity.Verified() && r.WitnessID != "" && r.WitnessID == r.EnrolledID &&
		r.Independence != nil && r.Independence.Qualified()
}

func validateWitnessDirValue(source, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("%s %q must not have surrounding whitespace", source, raw)
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%s contains NUL byte", source)
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("%s %q must be an absolute path", source, raw)
	}
	return filepath.Clean(raw), nil
}

func validateWitnessDirFlag(raw string) (string, error) {
	return validateWitnessDirValue("--witness-dir", raw)
}

// resolveAuthorityWitnessDir resolves the authority witness directory with
// explicit fail-closed precedence:
//  1. explicitFlag (--witness-dir on `store witness`)
//  2. QUARTERMASTER_AUTHORITY_WITNESS_DIR (or legacy prefix from envNames)
//  3. cfg.AuthorityWitnessDir (when already loaded in Config.Store)
//  4. [store] authority_witness_dir in config.toml (resolved via getenv)
func resolveAuthorityWitnessDir(explicitFlag string, cfg StoreConfig, getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if explicitFlag != "" {
		return validateWitnessDirFlag(explicitFlag)
	}
	for _, k := range envNames(authorityWitnessDirSuffix) {
		if raw := getenv(k); raw != "" {
			return validateWitnessDirValue(k, raw)
		}
	}
	if cfg.AuthorityWitnessDir != "" {
		return validateStoreConfigPath("authority_witness_dir", cfg.AuthorityWitnessDir)
	}
	if cfgDir := configDirWith(getenv); cfgDir != "" {
		slice, ok, err := readRuntimeConfigSlice(filepath.Join(cfgDir, "config.toml"))
		if err != nil {
			return "", err
		}
		if ok && strings.TrimSpace(slice.Store.AuthorityWitnessDir) != "" {
			return slice.Store.AuthorityWitnessDir, nil
		}
	}
	return "", nil
}

func authorityWitnessDir(getenv func(string) string) string {
	dir, err := resolveAuthorityWitnessDir("", StoreConfig{}, getenv)
	if err != nil {
		return ""
	}
	return dir
}

func witnessOptionsForPaths(pgData, serverPGData, dir string) waitauthority.FileWitnessOptions {
	var protected []string
	if strings.TrimSpace(pgData) != "" {
		protected = append(protected, pgData)
	}
	if strings.TrimSpace(serverPGData) != "" && serverPGData != pgData {
		protected = append(protected, serverPGData)
	}
	return waitauthority.FileWitnessOptions{
		Dir:             dir,
		ProtectedPaths:  protected,
		AllowSameDevice: authorityWitnessAllowSameDevice,
	}
}

func (rt *pgRuntime) witnessOptions(dir string) waitauthority.FileWitnessOptions {
	return witnessOptionsForPaths(rt.paths.PGData, rt.meta.PGData, dir)
}

// authorityInstallationID returns the single enrolled qm_auth installation.
func authorityInstallationID(ctx context.Context, db *postgres.DB) (string, bool, error) {
	rows, err := db.Pool().Query(ctx, `SELECT installation_id FROM qm_auth.installations ORDER BY installation_id LIMIT 2`)
	if err != nil {
		return "", false, fmt.Errorf("%w: read qm_auth.installations: %v", store.ErrUnavailable, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", false, fmt.Errorf("%w: read qm_auth.installations: %v", store.ErrUnavailable, err)
	}
	switch len(ids) {
	case 0:
		return "", false, nil
	case 1:
		return ids[0], true, nil
	default:
		return "", false, fmt.Errorf("%w: qm_auth.installations holds more than one installation", store.ErrCorrupt)
	}
}

// openAuthority builds the engine without running the continuity gate.
func (rt *pgRuntime) openAuthority(ctx context.Context) (*pgAuthority, error) {
	dir, err := resolveAuthorityWitnessDir("", rt.getRepoCfg().Store, os.Getenv)
	if err != nil {
		return nil, err
	}
	if dir == "" {
		return nil, fmt.Errorf("%w: set [store] authority_witness_dir or %s to an owner-only directory on a different device from PGDATA", errAuthorityWitnessNotConfigured, envNames(authorityWitnessDirSuffix)[0])
	}
	authDB, err := rt.authorityDB(ctx)
	if err != nil {
		return nil, err
	}
	instID, ok, err := authorityInstallationID(ctx, authDB)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errAuthorityNotEnrolled
	}
	wit, err := waitauthority.OpenFileWitnessContext(ctx, rt.witnessOptions(dir))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errAuthorityStopped, err)
	}
	st, err := postgres.NewAuthorityStore(ctx, authDB, instID)
	if err != nil {
		return nil, err
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{RequireWitnessEnrollment: true}, st, wit, nil)
	if err != nil {
		return nil, err
	}
	return &pgAuthority{store: st, witness: wit, engine: eng}, nil
}

// authority returns the process's continuity-verified authority, running the
// startup gate on first use. A gate failure is never cached: every later call
// re-checks and keeps refusing until continuity is verified and released.
func (rt *pgRuntime) authority(ctx context.Context) (*pgAuthority, error) {
	if rt == nil {
		return nil, fmt.Errorf("%w: postgres runtime is nil", store.ErrUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rt.authEngMu.Lock()
	defer rt.authEngMu.Unlock()
	dir, err := resolveAuthorityWitnessDir("", rt.getRepoCfg().Store, os.Getenv)
	if err != nil {
		rt.authEng = nil
		return nil, err
	}
	a := rt.authEng
	if a == nil || dir == "" || a.witness.Dir() != filepath.Clean(dir) {
		a, err = rt.openAuthority(ctx)
		if err != nil {
			return nil, err
		}
	}
	// Cache the handle, never its authorization to answer from current state.
	rt.authEng = nil
	// GateContinuity reads storage, witness, and clock under the storage
	// owner's lock and, in the same transaction, latches STOPPED only for a
	// positive storage mismatch (behind/ahead/diverged) with the enrolled
	// witness. Process-local faults refuse without latching.
	res, latched := a.engine.GateContinuity(ctx)
	a.gate = res
	if res.Verified() {
		if res.EnrolledWitnessID == "" || res.EnrolledWitnessID != a.witness.ID() {
			return nil, fmt.Errorf("%w: storage records enrolled witness %q, opened %s", errAuthorityNotEnrolled, res.EnrolledWitnessID, a.witness.ID())
		}
		rt.authEng = a
		return a, nil
	}
	if res.Status == waitauthority.ContinuityUnavailable && strings.HasPrefix(res.Reason, "storage_unavailable") {
		return nil, fmt.Errorf("%w: %s", store.ErrUnavailable, res.Reason)
	}
	if latched {
		// Let the H2 verifier prove (and, with full redo, replay) the
		// frontier. Either way writes stay refused until explicit release.
		_, _ = a.engine.VerifyRestoreContinuity(ctx)
	}
	return nil, fmt.Errorf("%w: %s (%s)", errAuthorityStopped, res.Status, res.Reason)
}

// authorityContinuityStatus returns the read-only verified frontier and
// continuity result without entering a barrier, replaying, or appending.
func (rt *pgRuntime) authorityContinuityStatus(ctx context.Context) (authorityContinuityReport, error) {
	a, err := rt.openAuthority(ctx)
	if err != nil {
		return authorityContinuityReport{Continuity: waitauthority.ContinuityResult{
			Status: waitauthority.ContinuityUnavailable,
			Reason: err.Error(),
		}}, err
	}
	indep := a.witness.Independence()
	res := a.engine.CheckContinuity(ctx)
	return authorityContinuityReport{
		Continuity:   res,
		WitnessID:    a.witness.ID(),
		EnrolledID:   res.EnrolledWitnessID,
		Independence: &indep,
	}, nil
}

// verifyAuthorityContinuity is the explicit operator re-verification after a
// STOPPED barrier: it always leaves the authority STOPPED, proving continuity
// (ContinuityProved) only when storage matches or can be replayed to the
// witness frontier.
func (rt *pgRuntime) verifyAuthorityContinuity(ctx context.Context) (*waitauthority.WitnessFrontier, error) {
	a, err := rt.openAuthority(ctx)
	if err != nil {
		return nil, err
	}
	rt.dropAuthority()
	f, perr := a.engine.VerifyRestoreContinuity(ctx)
	if perr != nil {
		return nil, fmt.Errorf("%w: %v", errAuthorityStopped, perr)
	}
	return f, nil
}

// releaseAuthorityBarrier is the explicit separate release from STOPPED. It
// requires proved continuity and the caller's isolation, clock/config, and
// indeterminate-disposition confirmations, and opens the same history under a
// strictly higher fence term sealed against the witness.
func (rt *pgRuntime) releaseAuthorityBarrier(ctx context.Context, req waitauthority.ReleaseRequest) error {
	a, err := rt.openAuthority(ctx)
	if err != nil {
		return err
	}
	rt.dropAuthority()
	if req.NewFenceTerm == 0 {
		snap, err := a.store.LoadSnapshot(ctx)
		if err != nil {
			return err
		}
		req.NewFenceTerm = max(snap.Meta.FenceTerm, snap.Meta.WitnessFenceTermFloor) + 1
	}
	if perr := a.engine.ReleaseFromStopped(ctx, req); perr != nil {
		return fmt.Errorf("%w: %v", errAuthorityStopped, perr)
	}
	return nil
}

type storeWitnessEnrollInfo struct {
	WitnessID      string
	InstallationID string
	HistoryLineage string
	CommitPos      uint64
	FenceTerm      uint64
	Independence   waitauthority.WitnessIndependence
}

// enrollAuthorityWitnessOnDB performs explicit one-shot witness enrollment on a
// qm_authority connection. It reads qm_core.store_identity (installation_id and
// history_lineage) so imported stores with a custom/event-log lineage never
// diverge from `store reopen verify`, seeds qm_auth.installations only when
// absent, anchors the witness at the current committed state, and seals a
// `witness.enroll` audit entry. It refuses re-enrollment, a stopped
// installation, a lineage/identity conflict, or an existing witness log.
func enrollAuthorityWitnessOnDB(ctx context.Context, authDB *postgres.DB, expectedInstID, pgData, serverPGData, dir, actor string) (storeWitnessEnrollInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return storeWitnessEnrollInfo{}, fmt.Errorf("%w: set --witness-dir, [store] authority_witness_dir, or %s", errAuthorityWitnessNotConfigured, envNames(authorityWitnessDirSuffix)[0])
	}
	identity, err := authDB.Identity(ctx)
	if err != nil {
		return storeWitnessEnrollInfo{}, fmt.Errorf("%w: read qm_core.store_identity (initialize or import the store before witness enrollment): %v", store.ErrUnavailable, err)
	}
	storeInstID := strings.TrimSpace(identity.InstallationID)
	storeLineage := strings.TrimSpace(identity.HistoryLineage)
	if !waitauthority.ValidateIdentifier(storeInstID) || !waitauthority.ValidateIdentifier(storeLineage) {
		return storeWitnessEnrollInfo{}, fmt.Errorf("%w: invalid qm_core.store_identity (%q / %q)", store.ErrCorrupt, storeInstID, storeLineage)
	}
	if strings.TrimSpace(expectedInstID) != "" && storeInstID != strings.TrimSpace(expectedInstID) {
		return storeWitnessEnrollInfo{}, fmt.Errorf("%w: qm_core.store_identity installation %q disagrees with cluster installation %q", store.ErrConflict, storeInstID, expectedInstID)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	instID, ok, err := authorityInstallationID(ctx, authDB)
	if err != nil {
		return storeWitnessEnrollInfo{}, err
	}
	if !ok {
		instID = storeInstID
	} else if instID != storeInstID {
		return storeWitnessEnrollInfo{}, fmt.Errorf("%w: qm_auth.installations installation %q disagrees with qm_core.store_identity %q", store.ErrConflict, instID, storeInstID)
	}
	st, err := postgres.NewAuthorityStore(ctx, authDB, instID)
	if err != nil {
		return storeWitnessEnrollInfo{}, err
	}
	var snap *waitauthority.StateSnapshot
	if !ok {
		// Construct the initial seed snapshot in memory first and qualify/write
		// the witness before committing qm_auth.installations, so a refused
		// enrollment (same-device, inside PGDATA, bad perms, existing log)
		// leaves qm_auth.installations completely untouched.
		snap = waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
			InstallationID:    instID,
			HistoryLineage:    storeLineage,
			Epoch:             1,
			Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
			MinVersion:        waitauthority.ProtocolVersion,
			FenceTerm:         1,
			Barrier:           waitauthority.BarrierActive,
			LastTimeHighWater: now,
		})
	} else {
		snap, err = st.LoadSnapshot(ctx)
		if err != nil {
			return storeWitnessEnrollInfo{}, err
		}
		if snap.Meta.InstallationID != storeInstID || snap.Meta.HistoryLineage != storeLineage {
			return storeWitnessEnrollInfo{}, fmt.Errorf("%w: qm_auth.installations (%s / %s) disagrees with qm_core.store_identity (%s / %s)",
				store.ErrConflict, snap.Meta.InstallationID, snap.Meta.HistoryLineage, storeInstID, storeLineage)
		}
		if prior := waitauthority.EnrolledWitnessID(snap); prior != "" {
			return storeWitnessEnrollInfo{}, fmt.Errorf("installation %s is already enrolled with witness %s; re-enrollment is refused", instID, prior)
		}
		if snap.Meta.Barrier != waitauthority.BarrierActive {
			return storeWitnessEnrollInfo{}, fmt.Errorf("%w: installation %s is %s", errAuthorityStopped, instID, snap.Meta.Barrier)
		}
	}
	wit, err := waitauthority.InitFileWitness(witnessOptionsForPaths(pgData, serverPGData, dir), snap, now)
	if err != nil {
		return storeWitnessEnrollInfo{}, err
	}
	if !ok {
		if err := st.SeedSnapshot(ctx, snap); err != nil {
			return storeWitnessEnrollInfo{}, err
		}
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, st, wit, nil)
	if err != nil {
		return storeWitnessEnrollInfo{}, err
	}
	if perr := eng.RecordWitnessEnrollment(ctx, wit.ID(), actor); perr != nil {
		return storeWitnessEnrollInfo{}, fmt.Errorf("seal witness enrollment: %v", perr)
	}
	after, err := st.LoadSnapshot(ctx)
	if err != nil {
		return storeWitnessEnrollInfo{}, err
	}
	return storeWitnessEnrollInfo{
		WitnessID:      wit.ID(),
		InstallationID: after.Meta.InstallationID,
		HistoryLineage: after.Meta.HistoryLineage,
		CommitPos:      after.Meta.CommitPos,
		FenceTerm:      after.Meta.FenceTerm,
		Independence:   wit.Independence(),
	}, nil
}

// enrollAuthorityWitness explicitly enrolls a new witness in dir for this
// store: it reads qm_core.store_identity, seeds the qm_auth installation when
// none exists, anchors the witness at the current committed authority state,
// and seals an enrollment record naming the witness. It refuses an existing
// witness log, a stopped installation, and an installation that was already
// enrolled (a lost witness is never silently replaced).
func (rt *pgRuntime) enrollAuthorityWitness(ctx context.Context, dir, actor string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	authDB, err := rt.authorityDB(ctx)
	if err != nil {
		return "", err
	}
	info, err := enrollAuthorityWitnessOnDB(ctx, authDB, rt.meta.InstallationID, rt.paths.PGData, rt.meta.PGData, dir, actor)
	if err != nil {
		return "", err
	}
	rt.dropAuthority()
	return info.WitnessID, nil
}

func (rt *pgRuntime) dropAuthority() {
	rt.authEngMu.Lock()
	rt.authEng = nil
	rt.authEngMu.Unlock()
}

// preflightCloseTaskAsAuthority performs a strictly read-only authority and
// witness preflight before `closeBead` writes VERIFY notes, invokes the
// verifier, or clears rolling-out/autoresearch labels. It never latches a
// barrier, replays, appends, or mutates any task row; the final close still
// runs the full continuity gate and sealed CommitDirectClose.
func (rt *pgRuntime) preflightCloseTaskAsAuthority(ctx context.Context, taskID string) error {
	if rt == nil {
		return fmt.Errorf("%w: postgres runtime is nil", store.ErrUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	taskID = strings.TrimSpace(taskID)
	if !store.ValidTaskID(taskID) {
		return fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, taskID)
	}
	a, err := rt.openAuthority(ctx)
	if err != nil {
		return err
	}
	res := a.engine.CheckContinuity(ctx)
	if !res.Verified() {
		if res.Status == waitauthority.ContinuityUnavailable && strings.HasPrefix(res.Reason, "storage_unavailable") {
			return fmt.Errorf("%w: %s", store.ErrUnavailable, res.Reason)
		}
		return fmt.Errorf("%w: %s (%s)", errAuthorityStopped, res.Status, res.Reason)
	}
	if res.EnrolledWitnessID == "" || res.EnrolledWitnessID != a.witness.ID() {
		return fmt.Errorf("%w: storage records enrolled witness %q, opened %s", errAuthorityNotEnrolled, res.EnrolledWitnessID, a.witness.ID())
	}
	authDB, err := rt.authorityDB(ctx)
	if err != nil {
		return err
	}
	var (
		status      string
		incarnation int
	)
	err = authDB.Pool().QueryRow(ctx, `SELECT status, incarnation FROM qm_core.tasks WHERE id = $1`, taskID).Scan(&status, &incarnation)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s", errBeadNotFound, taskID)
	}
	if err != nil {
		return fmt.Errorf("read task %s for close preflight: %w", taskID, err)
	}
	if status == store.StatusClosed {
		return fmt.Errorf("%s is already closed", taskID)
	}
	var governed bool
	if err := authDB.Pool().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM qm_auth.task_authority WHERE task_id = $1)`, taskID).Scan(&governed); err != nil {
		return fmt.Errorf("check task authority for %s: %w", taskID, err)
	}
	if governed {
		return fmt.Errorf("close %s: task %s is governed by the wait authority; close it through the authority close path", taskID, taskID)
	}
	var hasProof bool
	if err := authDB.Pool().QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM qm_auth.close_proofs
			WHERE task_id = $1 AND task_incarnation = $2
			  AND proof_json->>'authority_path' = 'direct_close_v1'
		)`, taskID, incarnation).Scan(&hasProof); err != nil {
		return fmt.Errorf("check close proof for %s: %w", taskID, err)
	}
	if hasProof {
		return fmt.Errorf("close %s: task %s incarnation %d already has a sealed close", taskID, taskID, incarnation)
	}
	return nil
}

// closeTaskAsAuthority closes taskID through the witness-sealed authority:
// the close proof and the qm_core.tasks transition are written by
// qm_authority at the next authority commit position, sealed against the
// witness before PostgreSQL commits. Callers must run all autonomy,
// autoresearch, and verifier gates first. A missing, unenrolled, mismatched,
// or STOPPED witness refuses the close.
func (rt *pgRuntime) closeTaskAsAuthority(ctx context.Context, taskID, reason, by string, isOperator bool) error {
	return rt.closeTaskAsAuthorityMode(ctx, taskID, reason, by, isOperator, false)
}

// closeTaskAsAuthorityMode is closeTaskAsAuthority for a close that fast gate
// mode let through without the verifier when verifierSkipped is set: its
// close proof records the verifier as not run.
func (rt *pgRuntime) closeTaskAsAuthorityMode(ctx context.Context, taskID, reason, by string, isOperator, verifierSkipped bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	taskID = strings.TrimSpace(taskID)
	if !store.ValidTaskID(taskID) {
		return fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, taskID)
	}
	// Gate first: never answer from storage that has not been verified
	// against the witness (it may be a restored older copy).
	a, err := rt.authority(ctx)
	if err != nil {
		return err
	}
	authDB, err := rt.authorityDB(ctx)
	if err != nil {
		return err
	}
	var (
		status                  string
		incarnation, admissions int
		created                 time.Time
	)
	err = authDB.Pool().QueryRow(ctx, `SELECT status, incarnation, created_at, close_admissions FROM qm_core.tasks WHERE id = $1`, taskID).Scan(&status, &incarnation, &created, &admissions)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s", errBeadNotFound, taskID)
	}
	if err != nil {
		return fmt.Errorf("read task %s for close: %w", taskID, err)
	}
	if status == store.StatusClosed {
		return fmt.Errorf("%s is already closed", taskID)
	}
	if _, perr := a.engine.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{
		TaskID:          taskID,
		Incarnation:     incarnation,
		TaskCreatedAt:   created,
		PriorAdmissions: admissions,
		Operator:        isOperator,
		VerifierSkipped: verifierSkipped && !isOperator,
		Actor:           by,
		Reason:          reason,
	}); perr != nil {
		if perr.Code == waitauthority.CodeUnavailable {
			rt.dropAuthority()
			return fmt.Errorf("%w: close %s: %v", errAuthorityStopped, taskID, perr)
		}
		return fmt.Errorf("close %s: %v", taskID, perr)
	}
	return nil
}

// ============================================================================
// quartermaster store witness (operator-only witness lifecycle CLI)
// ============================================================================

const storeWitnessUsage = `usage:
  quartermaster store witness init [options] [--witness-dir DIR]
                                   --confirm-independent-volume --confirm-trusted-custody
                                   [--by OPERATOR] [--user ROLE] [--json]
  quartermaster store witness status [options] [--witness-dir DIR] [--user ROLE] [--json]
  quartermaster store witness verify [options] [--witness-dir DIR] [--by OPERATOR] [--user ROLE] [--json]
  quartermaster store witness release [options] [--witness-dir DIR]
                                      --confirm-isolation --confirm-clock-config
                                      --confirm-indeterminate-owned
                                      [--fence-term N] [--by OPERATOR] [--user ROLE] [--json]

Manage the rollback-independent PostgreSQL authority witness outside PGDATA.
init, verify, and release are operator-only and never auto-enroll, reset,
weaken authority grants, or open a normal writer (qm_app / qm_worker).

  init      explicit one-shot enrollment: anchor a new witness directory at
            the store's current authority snapshot using qm_core.store_identity
            (installation_id and history_lineage) and seal witness.enroll
  status    read-only inspection over the maintenance connection (works while
            writers are fenced): report restore gate, enrollment, witness
            independence, custody evidence, and continuity
  verify    while writers are fenced, run the read-only maintenance frontier
            check without opening any writer (use store reopen replay-witness
            to replay witnessed commits into a fenced logical restore); when
            unfenced and STOPPED, run read/repair-only VerifyRestoreContinuity
            (stays STOPPED)
  release   explicit separate release from an authority STOPPED barrier once
            continuity is proved and all three operator confirmations are given;
            refuses while the restore/reopen writer fence is active

Witness directory precedence:
  1. --witness-dir DIR
  2. QUARTERMASTER_AUTHORITY_WITNESS_DIR (or legacy prefix)
  3. [store] authority_witness_dir in config.toml

Options are the store options of quartermaster store help, plus:
  --witness-dir DIR                absolute witness directory outside PGDATA
  --user ROLE                      maintenance/admin role (default: the OS user)
  --by OPERATOR                    operator identity (init/verify/release; default: configured operator)
  --confirm-independent-volume     attest durable independent storage for the witness mount (init)
  --confirm-trusted-custody        attest trusted OS custodian separate from workers (init)
  --confirm-isolation              confirm old writers are isolated/fenced (release)
  --confirm-clock-config           confirm system clock and store/witness config are valid (release)
  --confirm-indeterminate-owned    confirm operator owns indeterminate dispositions (release)
  --fence-term N                   optional strictly-higher fence term (release)
  --json                           emit JSON output
`

// storeWitnessCustody captures local OS and filesystem custody evidence for
// the witness location alongside operator provisioning attestations. Local
// st_dev and UID/mode checks are necessary but cannot prove physical media
// separation or process isolation against same-UID workers.
type storeWitnessCustody struct {
	EffectiveUID              int    `json:"effective_uid"`
	EffectiveUser             string `json:"effective_user,omitempty"`
	WitnessUID                *int   `json:"witness_uid,omitempty"`
	WitnessMode               string `json:"witness_mode,omitempty"`
	WitnessDeviceID           uint64 `json:"witness_device_id,omitempty"`
	PGDataDeviceID            uint64 `json:"pgdata_device_id,omitempty"`
	SeparateDevice            bool   `json:"separate_device"`
	OwnerOnly                 bool   `json:"owner_only"`
	TrustedAncestors          bool   `json:"trusted_ancestors"`
	IndependentVolumeAttested bool   `json:"independent_volume_attested,omitempty"`
	TrustedCustodyAttested    bool   `json:"trusted_custody_attested,omitempty"`
}

type storeWitnessInitResult struct {
	WitnessID      string                             `json:"witness_id"`
	WitnessDir     string                             `json:"witness_dir"`
	InstallationID string                             `json:"installation_id"`
	HistoryLineage string                             `json:"history_lineage"`
	CommitPos      uint64                             `json:"commit_pos"`
	FenceTerm      uint64                             `json:"fence_term"`
	Operator       string                             `json:"operator"`
	Independence   *waitauthority.WitnessIndependence `json:"independence,omitempty"`
	Custody        storeWitnessCustody                `json:"custody"`
}

type storeWitnessStatusResult struct {
	Configured        bool                               `json:"configured"`
	WitnessDir        string                             `json:"witness_dir,omitempty"`
	Enrolled          bool                               `json:"enrolled"`
	WritersAllowed    bool                               `json:"writers_allowed"`
	ReopenGate        string                             `json:"reopen_gate"`
	InstallationID    string                             `json:"installation_id,omitempty"`
	HistoryLineage    string                             `json:"history_lineage,omitempty"`
	WitnessID         string                             `json:"witness_id,omitempty"`
	EnrolledWitnessID string                             `json:"enrolled_witness_id,omitempty"`
	AuthorityVerified bool                               `json:"authority_verified"`
	Verified          bool                               `json:"verified"`
	Continuity        waitauthority.ContinuityResult     `json:"continuity"`
	Independence      *waitauthority.WitnessIndependence `json:"independence,omitempty"`
	Custody           storeWitnessCustody                `json:"custody"`
	Problem           string                             `json:"problem,omitempty"`
}

type storeWitnessVerifyResult struct {
	OK                bool                               `json:"ok"`
	Mode              string                             `json:"mode"`
	WitnessDir        string                             `json:"witness_dir"`
	WritersAllowed    bool                               `json:"writers_allowed"`
	ReopenGate        string                             `json:"reopen_gate"`
	InstallationID    string                             `json:"installation_id,omitempty"`
	HistoryLineage    string                             `json:"history_lineage,omitempty"`
	WitnessID         string                             `json:"witness_id,omitempty"`
	EnrolledWitnessID string                             `json:"enrolled_witness_id,omitempty"`
	AuthorityVerified bool                               `json:"authority_verified"`
	ContinuityProved  bool                               `json:"continuity_proved"`
	Barrier           waitauthority.BarrierState         `json:"barrier,omitempty"`
	Continuity        waitauthority.ContinuityResult     `json:"continuity"`
	Independence      *waitauthority.WitnessIndependence `json:"independence,omitempty"`
	Custody           storeWitnessCustody                `json:"custody"`
	Operator          string                             `json:"operator,omitempty"`
}

type storeWitnessReleaseResult struct {
	WitnessID      string                             `json:"witness_id"`
	WitnessDir     string                             `json:"witness_dir"`
	InstallationID string                             `json:"installation_id"`
	HistoryLineage string                             `json:"history_lineage"`
	CommitPos      uint64                             `json:"commit_pos"`
	FenceTerm      uint64                             `json:"fence_term"`
	Barrier        waitauthority.BarrierState         `json:"barrier"`
	Operator       string                             `json:"operator"`
	Independence   *waitauthority.WitnessIndependence `json:"independence,omitempty"`
	Custody        storeWitnessCustody                `json:"custody"`
}

type storeWitnessMaintSnap struct {
	StoreInstallationID   string
	StoreHistoryLineage   string
	ServerPGData          string
	HasAuthInstall        bool
	AuthInstallationID    string
	AuthHistoryLineage    string
	AuthEpoch             uint64
	AuthFenceTerm         uint64
	AuthCommitPos         uint64
	AuthBarrier           string
	AuthContinuityProved  bool
	AuthUncertaintyCode   string
	AuthUncertaintyReason string
	EnrolledWitnessID     string
}

func storeWitnessCmd(e storeOpsEnv, args []string) error {
	e = e.withDefaults()
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, storeWitnessUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "init", "status", "verify", "release":
	default:
		return fmt.Errorf("unknown store witness subcommand %q (init, status, verify, release, help)", sub)
	}
	fs := flag.NewFlagSet("store witness "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf)
	witnessDirFlag := fs.String("witness-dir", "", "absolute authority witness directory outside PGDATA")
	userFlag := fs.String("user", "", "maintenance/admin PostgreSQL role (default: OS user)")
	asJSON := fs.Bool("json", false, "emit JSON output")

	var (
		byFlag                    *string
		confirmIndependentVolume  *bool
		confirmTrustedCustody     *bool
		confirmIsolation          *bool
		confirmClockConfig        *bool
		confirmIndeterminateOwned *bool
		fenceTermFlag             *uint64
	)
	if sub == "init" || sub == "verify" || sub == "release" {
		byFlag = fs.String("by", "", "operator identity (default: configured operator)")
	}
	if sub == "init" {
		confirmIndependentVolume = fs.Bool("confirm-independent-volume", false, "attest durable independent witness storage")
		confirmTrustedCustody = fs.Bool("confirm-trusted-custody", false, "attest trusted OS custodian separate from workers")
	}
	if sub == "release" {
		confirmIsolation = fs.Bool("confirm-isolation", false, "confirm old writers are isolated/fenced")
		confirmClockConfig = fs.Bool("confirm-clock-config", false, "confirm clock and store/witness config are valid")
		confirmIndeterminateOwned = fs.Bool("confirm-indeterminate-owned", false, "confirm operator owns indeterminate dispositions")
		fenceTermFlag = fs.Uint64("fence-term", 0, "optional strictly-higher fence term")
	}

	pos, err := interspersed(fs, rest)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeWitnessUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store witness %s: %w", sub, err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store witness %s takes no positional arguments, got %q", sub, pos)
	}
	if _, err := validateWitnessDirFlag(*witnessDirFlag); err != nil {
		return emitStoreWitnessError(e.Stdout, *asJSON, err)
	}

	var (
		out    any
		runErr error
	)
	switch sub {
	case "init":
		out, runErr = runStoreWitnessInit(e, pf, *witnessDirFlag, strings.TrimSpace(*userFlag), *byFlag, *confirmIndependentVolume, *confirmTrustedCustody)
	case "status":
		out, runErr = runStoreWitnessStatus(e, pf, *witnessDirFlag, strings.TrimSpace(*userFlag))
	case "verify":
		out, runErr = runStoreWitnessVerify(e, pf, *witnessDirFlag, strings.TrimSpace(*userFlag), *byFlag)
	case "release":
		out, runErr = runStoreWitnessRelease(e, pf, *witnessDirFlag, strings.TrimSpace(*userFlag), *byFlag, *confirmIsolation, *confirmClockConfig, *confirmIndeterminateOwned, *fenceTermFlag)
	}
	return emitStoreWitnessResult(e.Stdout, sub, out, runErr, *asJSON)
}

func checkStoreWitnessOperator(e storeOpsEnv, sub, byFlag string) (string, error) {
	getenv := e.Platform.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if layer2Caller(getenv) {
		return "", fmt.Errorf("%w: `quartermaster store witness %s` is operator-only", errLayer2Operator, sub)
	}
	for _, k := range []string{"QUARTERMASTER_BEAD", "QUARTERMASTER_ROLE", "QUARTERMASTER_RPC", "QUARTERMASTER_INBOX_RUNNER", "QUARTERMASTER_VERIFIER", "BD_READONLY"} {
		if strings.TrimSpace(getenv(k)) != "" {
			return "", fmt.Errorf("%w: `quartermaster store witness %s` is operator-only (refused while %s is set)", errNotAutonomous, sub, k)
		}
	}
	switch actorEnv := strings.TrimSpace(getenv("BEADS_ACTOR")); actorEnv {
	case "worker", "verifier", "inbox-runner":
		return "", fmt.Errorf("%w: `quartermaster store witness %s` is operator-only (refused for BEADS_ACTOR=%s)", errNotAutonomous, sub, actorEnv)
	}
	actor := strings.TrimSpace(byFlag)
	if actor == "" {
		actor = e.Cfg.operatorName()
	}
	if !e.Cfg.isOperator(actor) {
		return "", fmt.Errorf("%w: `quartermaster store witness %s` is operator-only (--by %s is not the operator %s)", errNotAutonomous, sub, actor, e.Cfg.operatorName())
	}
	return actor, nil
}

func openStoreWitnessMaintDB(ctx context.Context, paths storePaths, expectedID, role string) (*postgres.DB, error) {
	if postgres.IsReopenGatedRole(role) {
		return nil, fmt.Errorf("%w: maintenance witness connection refuses writer role %q", store.ErrInvalidInput, role)
	}
	openCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return postgres.Open(openCtx, postgres.Config{
		SocketDir:              paths.SocketDir,
		Port:                   paths.Port,
		Database:               paths.Database,
		Role:                   role,
		ExpectedInstallationID: expectedID,
		ExpectedPGData:         paths.PGData,
		RequireIdentityTable:   true,
		ApplicationName:        "quartermaster-store-witness",
		MaxConns:               2,
	})
}

func openStoreWitnessAuthDB(ctx context.Context, paths storePaths, expectedID, serverPGData string) (*postgres.DB, error) {
	expectedPGData := paths.PGData
	if strings.TrimSpace(serverPGData) != "" {
		expectedPGData = serverPGData
	}
	openCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return postgres.Open(openCtx, postgres.Config{
		SocketDir:              paths.SocketDir,
		Port:                   paths.Port,
		Database:               paths.Database,
		Role:                   postgres.RoleAuthority,
		ExpectedInstallationID: expectedID,
		ExpectedPGData:         expectedPGData,
		RequireIdentityTable:   true,
		ApplicationName:        "quartermaster-store-witness-authority",
		MaxConns:               2,
	})
}

func readStoreWitnessMaintSnapshot(ctx context.Context, tx pgx.Tx) (storeWitnessMaintSnap, error) {
	var snap storeWitnessMaintSnap
	if err := tx.QueryRow(ctx, `
		SELECT installation_id, history_lineage, current_setting('data_directory')
		FROM qm_core.store_identity WHERE id = 1
	`).Scan(&snap.StoreInstallationID, &snap.StoreHistoryLineage, &snap.ServerPGData); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return storeWitnessMaintSnap{}, fmt.Errorf("%w: qm_core.store_identity is empty", store.ErrCorrupt)
		}
		return storeWitnessMaintSnap{}, fmt.Errorf("read qm_core.store_identity: %w", err)
	}
	rows, err := tx.Query(ctx, `
		SELECT installation_id, history_lineage, epoch, fence_term, commit_pos,
		       barrier_state, continuity_proved, uncertainty_code, uncertainty_reason
		FROM qm_auth.installations
		ORDER BY installation_id LIMIT 2
	`)
	if err != nil {
		return storeWitnessMaintSnap{}, fmt.Errorf("read qm_auth.installations: %w", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > 1 {
			return storeWitnessMaintSnap{}, fmt.Errorf("%w: qm_auth.installations holds more than one installation", store.ErrCorrupt)
		}
		var epoch, fence, pos int64
		if err := rows.Scan(
			&snap.AuthInstallationID, &snap.AuthHistoryLineage, &epoch, &fence, &pos,
			&snap.AuthBarrier, &snap.AuthContinuityProved, &snap.AuthUncertaintyCode, &snap.AuthUncertaintyReason,
		); err != nil {
			return storeWitnessMaintSnap{}, fmt.Errorf("scan qm_auth.installations: %w", err)
		}
		snap.HasAuthInstall = true
		snap.AuthEpoch = uint64(max(epoch, 0))
		snap.AuthFenceTerm = uint64(max(fence, 0))
		snap.AuthCommitPos = uint64(max(pos, 0))
	}
	if err := rows.Err(); err != nil {
		return storeWitnessMaintSnap{}, fmt.Errorf("iterate qm_auth.installations: %w", err)
	}
	if snap.HasAuthInstall {
		var witID string
		err := tx.QueryRow(ctx, `
			SELECT object_id FROM qm_auth.audit_log
			WHERE operation = $1
			ORDER BY commit_pos DESC, id DESC LIMIT 1
		`, waitauthority.OperationWitnessEnroll).Scan(&witID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return storeWitnessMaintSnap{}, fmt.Errorf("read witness enrollment audit: %w", err)
		}
		snap.EnrolledWitnessID = strings.TrimSpace(witID)
	}
	return snap, nil
}

func inspectStoreWitnessCustody(e storeOpsEnv, witnessDir, pgData string, indep *waitauthority.WitnessIndependence, volAttested, custodyAttested bool) storeWitnessCustody {
	c := storeWitnessCustody{
		EffectiveUID:              os.Geteuid(),
		IndependentVolumeAttested: volAttested,
		TrustedCustodyAttested:    custodyAttested,
	}
	if u, err := e.CurrentUser(); err == nil {
		c.EffectiveUser = u
	}
	if pgData != "" {
		if dev, err := storeDeviceID(pgData); err == nil {
			c.PGDataDeviceID = dev
		}
	}
	if witnessDir != "" {
		if fi, err := os.Lstat(witnessDir); err == nil {
			c.WitnessMode = fmt.Sprintf("%04o", fi.Mode().Perm())
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				uid := int(st.Uid)
				c.WitnessUID = &uid
				c.WitnessDeviceID = uint64(st.Dev) //nolint:unconvert // Dev is int32 on darwin
			}
		}
	}
	if indep != nil {
		c.SeparateDevice = indep.SeparateDevice
		c.OwnerOnly = indep.OwnerOnly
		c.TrustedAncestors = indep.OwnerOnly
	}
	return c
}

func reopenGateSummary(gateErr error) (bool, string) {
	if gateErr == nil {
		return true, "open"
	}
	return false, gateErr.Error()
}

func resolveStoreWitnessSetup(e storeOpsEnv, pf storePathFlags, witnessDirFlag string, requireDir bool) (storePaths, string, string, error) {
	paths, expectedID, err := resolveImportStorePaths(e, pf)
	if err != nil {
		return storePaths{}, "", "", err
	}
	if expectedID == "" {
		return storePaths{}, "", "", fmt.Errorf("%w: no Postgres store at %s (run `quartermaster store init`)", store.ErrUnavailable, filepath.Dir(paths.ClusterMetaPath()))
	}
	witnessDir, err := resolveAuthorityWitnessDir(witnessDirFlag, e.Cfg.Store, e.Platform.getenv)
	if err != nil {
		return storePaths{}, "", "", err
	}
	if requireDir && witnessDir == "" {
		return storePaths{}, "", "", fmt.Errorf("%w: set --witness-dir, [store] authority_witness_dir, or %s", errAuthorityWitnessNotConfigured, envNames(authorityWitnessDirSuffix)[0])
	}
	return paths, expectedID, witnessDir, nil
}

func runStoreWitnessInit(e storeOpsEnv, pf storePathFlags, witnessDirFlag, userRole, byFlag string, confirmVol, confirmCustody bool) (any, error) {
	actor, err := checkStoreWitnessOperator(e, "init", byFlag)
	if err != nil {
		return nil, err
	}
	if !confirmVol || !confirmCustody {
		return nil, errors.New("store witness init requires both --confirm-independent-volume and --confirm-trusted-custody")
	}
	paths, expectedID, witnessDir, err := resolveStoreWitnessSetup(e, pf, witnessDirFlag, true)
	if err != nil {
		return nil, err
	}
	maintDB, err := openStoreWitnessMaintDB(e.Ctx, paths, expectedID, userRole)
	if err != nil {
		return nil, err
	}
	defer maintDB.Close()

	if gateErr := maintDB.CheckReopenGate(e.Ctx); gateErr != nil {
		return nil, fmt.Errorf("%w: cannot enroll authority witness while restore barrier fences writers", gateErr)
	}
	tx, err := maintDB.Pool().BeginTx(e.Ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	maintSnap, snapErr := readStoreWitnessMaintSnapshot(e.Ctx, tx)
	_ = tx.Rollback(context.Background())
	if snapErr != nil {
		return nil, snapErr
	}
	if maintSnap.HasAuthInstall {
		if maintSnap.EnrolledWitnessID != "" {
			return nil, fmt.Errorf("installation %s is already enrolled with witness %s; re-enrollment is refused", maintSnap.AuthInstallationID, maintSnap.EnrolledWitnessID)
		}
		if maintSnap.AuthBarrier != string(waitauthority.BarrierActive) {
			return nil, fmt.Errorf("%w: installation %s is %s", errAuthorityStopped, maintSnap.AuthInstallationID, maintSnap.AuthBarrier)
		}
		if maintSnap.AuthInstallationID != maintSnap.StoreInstallationID || maintSnap.AuthHistoryLineage != maintSnap.StoreHistoryLineage {
			return nil, fmt.Errorf("%w: qm_auth.installations (%s / %s) disagrees with qm_core.store_identity (%s / %s)",
				store.ErrConflict, maintSnap.AuthInstallationID, maintSnap.AuthHistoryLineage, maintSnap.StoreInstallationID, maintSnap.StoreHistoryLineage)
		}
	}

	// Open qm_authority ONLY (never qm_app / qm_worker) for one-shot enrollment.
	authDB, err := openStoreWitnessAuthDB(e.Ctx, paths, expectedID, maintSnap.ServerPGData)
	if err != nil {
		return nil, err
	}
	defer authDB.Close()

	info, err := enrollAuthorityWitnessOnDB(e.Ctx, authDB, expectedID, paths.PGData, maintSnap.ServerPGData, witnessDir, actor)
	if err != nil {
		return nil, err
	}
	indep := info.Independence
	pgData := maintSnap.ServerPGData
	if pgData == "" {
		pgData = paths.PGData
	}
	return storeWitnessInitResult{
		WitnessID:      info.WitnessID,
		WitnessDir:     indep.Dir,
		InstallationID: info.InstallationID,
		HistoryLineage: info.HistoryLineage,
		CommitPos:      info.CommitPos,
		FenceTerm:      info.FenceTerm,
		Operator:       actor,
		Independence:   &indep,
		Custody:        inspectStoreWitnessCustody(e, indep.Dir, pgData, &indep, true, true),
	}, nil
}

func runStoreWitnessStatus(e storeOpsEnv, pf storePathFlags, witnessDirFlag, userRole string) (any, error) {
	paths, expectedID, witnessDir, err := resolveStoreWitnessSetup(e, pf, witnessDirFlag, false)
	if err != nil {
		return nil, err
	}
	maintDB, err := openStoreWitnessMaintDB(e.Ctx, paths, expectedID, userRole)
	if err != nil {
		return nil, err
	}
	defer maintDB.Close()

	writersAllowed, reopenGate := reopenGateSummary(maintDB.CheckReopenGate(e.Ctx))
	tx, err := maintDB.Pool().BeginTx(e.Ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	maintSnap, err := readStoreWitnessMaintSnapshot(e.Ctx, tx)
	if err != nil {
		return nil, err
	}
	pgData := maintSnap.ServerPGData
	if pgData == "" {
		pgData = paths.PGData
	}
	res := storeWitnessStatusResult{
		Configured:        witnessDir != "",
		WitnessDir:        witnessDir,
		Enrolled:          maintSnap.HasAuthInstall && maintSnap.EnrolledWitnessID != "",
		WritersAllowed:    writersAllowed,
		ReopenGate:        reopenGate,
		InstallationID:    maintSnap.StoreInstallationID,
		HistoryLineage:    maintSnap.StoreHistoryLineage,
		EnrolledWitnessID: maintSnap.EnrolledWitnessID,
		Continuity: waitauthority.ContinuityResult{
			Status:                  waitauthority.ContinuityUnavailable,
			InstallationID:          maintSnap.StoreInstallationID,
			HistoryLineage:          maintSnap.StoreHistoryLineage,
			Epoch:                   maintSnap.AuthEpoch,
			StorageCommitPos:        maintSnap.AuthCommitPos,
			StorageFenceTerm:        maintSnap.AuthFenceTerm,
			StorageBarrier:          waitauthority.BarrierState(maintSnap.AuthBarrier),
			StorageContinuityProved: maintSnap.AuthContinuityProved,
			StorageUncertainty:      waitauthority.UncertaintyCode(maintSnap.AuthUncertaintyCode),
			EnrolledWitnessID:       maintSnap.EnrolledWitnessID,
		},
	}

	var wit *waitauthority.FileWitness
	if witnessDir != "" {
		w, werr := waitauthority.OpenFileWitnessContext(e.Ctx, witnessOptionsForPaths(paths.PGData, maintSnap.ServerPGData, witnessDir))
		if werr == nil {
			wit = w
			indep := w.Independence()
			res.WitnessID = w.ID()
			res.Independence = &indep
			res.Continuity.WitnessID = w.ID()
		} else {
			res.Problem = werr.Error()
		}
	}
	res.Custody = inspectStoreWitnessCustody(e, witnessDir, pgData, res.Independence, false, false)

	switch {
	case witnessDir == "":
		res.Continuity.Reason = "witness_not_configured"
		res.Problem = errAuthorityWitnessNotConfigured.Error()
		return res, nil
	case !maintSnap.HasAuthInstall || maintSnap.EnrolledWitnessID == "":
		res.Continuity.Reason = "not_enrolled"
		if res.Problem == "" {
			res.Problem = errAuthorityNotEnrolled.Error()
		}
		return res, nil
	}

	cont, verr := postgres.VerifyAuthorityFrontier(e.Ctx, tx, witnessDir)
	if verr == nil {
		res.Continuity = cont
		lineageMatch := cont.InstallationID == maintSnap.StoreInstallationID && cont.HistoryLineage == maintSnap.StoreHistoryLineage
		if !lineageMatch {
			res.Problem = fmt.Sprintf("authority identity (%s / %s) disagrees with store_identity (%s / %s)",
				cont.InstallationID, cont.HistoryLineage, maintSnap.StoreInstallationID, maintSnap.StoreHistoryLineage)
			return res, nil
		}
		res.AuthorityVerified = cont.Verified() && res.Independence != nil && res.Independence.Qualified() &&
			res.WitnessID != "" && res.WitnessID == res.EnrolledWitnessID
		res.Verified = res.AuthorityVerified && res.WritersAllowed
		return res, nil
	}

	res.Problem = verr.Error()
	if cont.Status != "" && cont.Status != waitauthority.ContinuityUnavailable {
		res.Continuity = cont
		return res, nil
	}
	// If VerifyAuthorityFrontier refused only because a test fixture used the
	// same-device override, still populate read-only frontier diagnostics while
	// keeping AuthorityVerified and Verified strictly false.
	if wit != nil {
		if f, ferr := wit.ReadBarrier(e.Ctx, maintSnap.AuthInstallationID, maintSnap.AuthHistoryLineage); ferr == nil {
			res.Continuity.WitnessFrontierPos = f.FrontierPos
			res.Continuity.WitnessFrontierRoot = f.FrontierStateRoot
			res.Continuity.WitnessFenceTerm = f.FenceTerm
			res.Continuity.WitnessCheckpointPos = f.CheckpointPos
			res.Continuity.WitnessTimeHighWater = f.TimeHighWater
		}
	}
	res.Continuity.Reason = verr.Error()
	return res, nil
}

func runStoreWitnessVerify(e storeOpsEnv, pf storePathFlags, witnessDirFlag, userRole, byFlag string) (any, error) {
	actor, err := checkStoreWitnessOperator(e, "verify", byFlag)
	if err != nil {
		return nil, err
	}
	paths, expectedID, witnessDir, err := resolveStoreWitnessSetup(e, pf, witnessDirFlag, true)
	if err != nil {
		return nil, err
	}
	maintDB, err := openStoreWitnessMaintDB(e.Ctx, paths, expectedID, userRole)
	if err != nil {
		return nil, err
	}
	defer maintDB.Close()

	gateErr := maintDB.CheckReopenGate(e.Ctx)
	writersAllowed, reopenGate := reopenGateSummary(gateErr)

	tx, err := maintDB.Pool().BeginTx(e.Ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	maintSnap, snapErr := readStoreWitnessMaintSnapshot(e.Ctx, tx)
	if snapErr != nil {
		_ = tx.Rollback(context.Background())
		return nil, snapErr
	}
	pgData := maintSnap.ServerPGData
	if pgData == "" {
		pgData = paths.PGData
	}

	baseRes := storeWitnessVerifyResult{
		WitnessDir:        witnessDir,
		WritersAllowed:    writersAllowed,
		ReopenGate:        reopenGate,
		InstallationID:    maintSnap.StoreInstallationID,
		HistoryLineage:    maintSnap.StoreHistoryLineage,
		EnrolledWitnessID: maintSnap.EnrolledWitnessID,
		Barrier:           waitauthority.BarrierState(maintSnap.AuthBarrier),
		Operator:          actor,
	}

	// Fenced maintenance path: NEVER open qm_app, qm_worker, or qm_authority.
	if gateErr != nil {
		baseRes.Mode = "fenced_maintenance_readonly"
		cont, verr := postgres.VerifyProvedAuthorityFrontier(e.Ctx, tx, witnessDir)
		_ = tx.Rollback(context.Background())
		baseRes.Continuity = cont
		baseRes.WitnessID = cont.WitnessID
		if cont.StorageBarrier != "" {
			baseRes.Barrier = cont.StorageBarrier
		}
		baseRes.ContinuityProved = cont.StorageContinuityProved
		strictOpts := witnessOptionsForPaths(paths.PGData, maintSnap.ServerPGData, witnessDir)
		strictOpts.AllowSameDevice = false
		if w, werr := waitauthority.OpenFileWitnessContext(e.Ctx, strictOpts); werr == nil {
			indep := w.Independence()
			baseRes.Independence = &indep
			baseRes.WitnessID = w.ID()
		}
		baseRes.Custody = inspectStoreWitnessCustody(e, witnessDir, pgData, baseRes.Independence, false, false)
		if verr != nil {
			return baseRes, fmt.Errorf("%w: %v", errAuthorityStopped, verr)
		}
		if cont.InstallationID != maintSnap.StoreInstallationID || cont.HistoryLineage != maintSnap.StoreHistoryLineage {
			return baseRes, fmt.Errorf("%w: authority identity (%s / %s) disagrees with store_identity (%s / %s)",
				errAuthorityStopped, cont.InstallationID, cont.HistoryLineage, maintSnap.StoreInstallationID, maintSnap.StoreHistoryLineage)
		}
		if baseRes.Independence == nil || !baseRes.Independence.Qualified() {
			return baseRes, fmt.Errorf("%w: authority witness independence not qualified", errAuthorityStopped)
		}
		switch {
		case cont.Verified():
			baseRes.OK = true
			baseRes.AuthorityVerified = true
			return baseRes, nil
		case cont.Status == waitauthority.ContinuityStopped && cont.StorageBarrier == waitauthority.BarrierStopped && cont.StorageContinuityProved:
			baseRes.OK = true
			baseRes.AuthorityVerified = false
			return baseRes, nil
		default:
			return baseRes, fmt.Errorf("%w: authority continuity not verified (%s)", errAuthorityStopped, cont.Reason)
		}
	}

	if !maintSnap.HasAuthInstall || maintSnap.EnrolledWitnessID == "" {
		_ = tx.Rollback(context.Background())
		return nil, errAuthorityNotEnrolled
	}
	if maintSnap.AuthInstallationID != maintSnap.StoreInstallationID || maintSnap.AuthHistoryLineage != maintSnap.StoreHistoryLineage {
		_ = tx.Rollback(context.Background())
		return nil, fmt.Errorf("%w: qm_auth.installations (%s / %s) disagrees with qm_core.store_identity (%s / %s)",
			store.ErrConflict, maintSnap.AuthInstallationID, maintSnap.AuthHistoryLineage, maintSnap.StoreInstallationID, maintSnap.StoreHistoryLineage)
	}

	// Unfenced ACTIVE store: try strict read-only maintenance verification first
	// without opening qm_authority.
	if maintSnap.AuthBarrier == string(waitauthority.BarrierActive) {
		cont, verr := postgres.VerifyAuthorityFrontier(e.Ctx, tx, witnessDir)
		_ = tx.Rollback(context.Background())
		if verr == nil && cont.Verified() {
			baseRes.Mode = "read_only"
			baseRes.Continuity = cont
			baseRes.WitnessID = cont.WitnessID
			if w, werr := waitauthority.OpenFileWitnessContext(e.Ctx, witnessOptionsForPaths(paths.PGData, maintSnap.ServerPGData, witnessDir)); werr == nil {
				indep := w.Independence()
				baseRes.Independence = &indep
				baseRes.WitnessID = w.ID()
			}
			baseRes.Custody = inspectStoreWitnessCustody(e, witnessDir, pgData, baseRes.Independence, false, false)
			baseRes.OK = true
			baseRes.AuthorityVerified = baseRes.Independence != nil && baseRes.Independence.Qualified()
			return baseRes, nil
		}
		needsGate := cont.Status == waitauthority.ContinuityBehind ||
			cont.Status == waitauthority.ContinuityAhead ||
			cont.Status == waitauthority.ContinuityDiverged ||
			cont.Status == waitauthority.ContinuityUnconfirmed
		sameDevFallback := authorityWitnessAllowSameDevice && errors.Is(verr, waitauthority.ErrWitnessNotIndependent)
		if !needsGate && !sameDevFallback {
			baseRes.Mode = "read_only"
			baseRes.Continuity = cont
			baseRes.Custody = inspectStoreWitnessCustody(e, witnessDir, pgData, nil, false, false)
			return baseRes, fmt.Errorf("%w: %v", errAuthorityStopped, verr)
		}
	} else {
		_ = tx.Rollback(context.Background())
	}

	// Unfenced STOPPED (or positive mismatch requiring read/repair-only redo
	// verification): open qm_authority ONLY (never qm_app / qm_worker).
	authDB, err := openStoreWitnessAuthDB(e.Ctx, paths, expectedID, maintSnap.ServerPGData)
	if err != nil {
		return nil, err
	}
	defer authDB.Close()

	wit, err := waitauthority.OpenFileWitnessContext(e.Ctx, witnessOptionsForPaths(paths.PGData, maintSnap.ServerPGData, witnessDir))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errAuthorityStopped, err)
	}
	indep := wit.Independence()
	baseRes.WitnessID = wit.ID()
	baseRes.Independence = &indep
	baseRes.Custody = inspectStoreWitnessCustody(e, witnessDir, pgData, &indep, false, false)

	st, err := postgres.NewAuthorityStore(e.Ctx, authDB, maintSnap.AuthInstallationID)
	if err != nil {
		return nil, err
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{RequireWitnessEnrollment: true}, st, wit, nil)
	if err != nil {
		return nil, err
	}
	if maintSnap.AuthBarrier == string(waitauthority.BarrierActive) {
		gateRes, latched := eng.GateContinuity(e.Ctx)
		baseRes.Continuity = gateRes
		if gateRes.Verified() {
			baseRes.Mode = "read_only"
			baseRes.OK = true
			baseRes.AuthorityVerified = indep.Qualified()
			baseRes.Barrier = gateRes.StorageBarrier
			return baseRes, nil
		}
		if !latched {
			baseRes.Mode = "read_only"
			return baseRes, fmt.Errorf("%w: %s (%s)", errAuthorityStopped, gateRes.Status, gateRes.Reason)
		}
	}

	baseRes.Mode = "verify_restore"
	_, perr := eng.VerifyRestoreContinuity(e.Ctx)
	after := eng.CheckContinuity(e.Ctx)
	baseRes.Continuity = after
	baseRes.Barrier = after.StorageBarrier
	baseRes.ContinuityProved = after.StorageContinuityProved
	if perr != nil {
		return baseRes, fmt.Errorf("%w: %v", errAuthorityStopped, perr)
	}
	baseRes.OK = true
	return baseRes, nil
}

func runStoreWitnessRelease(e storeOpsEnv, pf storePathFlags, witnessDirFlag, userRole, byFlag string, confirmIsolation, confirmClockConfig, confirmIndeterminate bool, fenceTerm uint64) (any, error) {
	actor, err := checkStoreWitnessOperator(e, "release", byFlag)
	if err != nil {
		return nil, err
	}
	if !confirmIsolation || !confirmClockConfig || !confirmIndeterminate {
		return nil, errors.New("store witness release requires --confirm-isolation, --confirm-clock-config, and --confirm-indeterminate-owned")
	}
	paths, expectedID, witnessDir, err := resolveStoreWitnessSetup(e, pf, witnessDirFlag, true)
	if err != nil {
		return nil, err
	}
	maintDB, err := openStoreWitnessMaintDB(e.Ctx, paths, expectedID, userRole)
	if err != nil {
		return nil, err
	}
	defer maintDB.Close()

	if gateErr := maintDB.CheckReopenGate(e.Ctx); gateErr != nil {
		return nil, fmt.Errorf("%w: cannot release authority barrier while restore barrier fences writers", gateErr)
	}
	tx, err := maintDB.Pool().BeginTx(e.Ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	maintSnap, snapErr := readStoreWitnessMaintSnapshot(e.Ctx, tx)
	_ = tx.Rollback(context.Background())
	if snapErr != nil {
		return nil, snapErr
	}
	if !maintSnap.HasAuthInstall || maintSnap.EnrolledWitnessID == "" {
		return nil, errAuthorityNotEnrolled
	}
	if maintSnap.AuthInstallationID != maintSnap.StoreInstallationID || maintSnap.AuthHistoryLineage != maintSnap.StoreHistoryLineage {
		return nil, fmt.Errorf("%w: qm_auth.installations (%s / %s) disagrees with qm_core.store_identity (%s / %s)",
			store.ErrConflict, maintSnap.AuthInstallationID, maintSnap.AuthHistoryLineage, maintSnap.StoreInstallationID, maintSnap.StoreHistoryLineage)
	}
	if maintSnap.AuthBarrier != string(waitauthority.BarrierStopped) {
		return nil, fmt.Errorf("%w: authority barrier is %s, not stopped", errAuthorityStopped, maintSnap.AuthBarrier)
	}
	if !maintSnap.AuthContinuityProved {
		return nil, fmt.Errorf("%w: authority continuity is not proved; run `quartermaster store witness verify` first", errAuthorityStopped)
	}

	// Open qm_authority ONLY (never qm_app / qm_worker) for explicit release.
	authDB, err := openStoreWitnessAuthDB(e.Ctx, paths, expectedID, maintSnap.ServerPGData)
	if err != nil {
		return nil, err
	}
	defer authDB.Close()

	wit, err := waitauthority.OpenFileWitnessContext(e.Ctx, witnessOptionsForPaths(paths.PGData, maintSnap.ServerPGData, witnessDir))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errAuthorityStopped, err)
	}
	st, err := postgres.NewAuthorityStore(e.Ctx, authDB, maintSnap.AuthInstallationID)
	if err != nil {
		return nil, err
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{RequireWitnessEnrollment: true}, st, wit, nil)
	if err != nil {
		return nil, err
	}
	req := waitauthority.ReleaseRequest{
		NewFenceTerm:                   fenceTerm,
		IsolationConfirmed:             true,
		ValidClockAndConfig:            true,
		IndeterminateDispositionsOwned: true,
		OperatorPrincipal:              actor,
	}
	if req.NewFenceTerm == 0 {
		snap, err := st.LoadSnapshot(e.Ctx)
		if err != nil {
			return nil, err
		}
		req.NewFenceTerm = max(snap.Meta.FenceTerm, snap.Meta.WitnessFenceTermFloor) + 1
	}
	if perr := eng.ReleaseFromStopped(e.Ctx, req); perr != nil {
		return nil, fmt.Errorf("%w: %v", errAuthorityStopped, perr)
	}
	after, err := st.LoadSnapshot(e.Ctx)
	if err != nil {
		return nil, err
	}
	indep := wit.Independence()
	pgData := maintSnap.ServerPGData
	if pgData == "" {
		pgData = paths.PGData
	}
	return storeWitnessReleaseResult{
		WitnessID:      wit.ID(),
		WitnessDir:     indep.Dir,
		InstallationID: after.Meta.InstallationID,
		HistoryLineage: after.Meta.HistoryLineage,
		CommitPos:      after.Meta.CommitPos,
		FenceTerm:      after.Meta.FenceTerm,
		Barrier:        after.Meta.Barrier,
		Operator:       actor,
		Independence:   &indep,
		Custody:        inspectStoreWitnessCustody(e, indep.Dir, pgData, &indep, false, false),
	}, nil
}

func emitStoreWitnessError(w io.Writer, asJSON bool, err error) error {
	if asJSON {
		_ = emitStoreJSON(w, map[string]any{"ok": false, "error": err.Error()})
		return &exitError{code: 1, err: err}
	}
	return err
}

func emitStoreWitnessResult(w io.Writer, sub string, out any, runErr error, asJSON bool) error {
	if asJSON {
		if runErr != nil && out == nil {
			return emitStoreWitnessError(w, true, runErr)
		}
		_ = emitStoreJSON(w, map[string]any{"ok": runErr == nil, "result": out, "error": errString(runErr)})
		if runErr != nil {
			return &exitError{code: 1, err: runErr}
		}
		return nil
	}
	switch v := out.(type) {
	case storeWitnessInitResult:
		writeStoreWitnessInit(w, v)
	case storeWitnessStatusResult:
		writeStoreWitnessStatus(w, v)
	case storeWitnessVerifyResult:
		writeStoreWitnessVerify(w, v)
	case storeWitnessReleaseResult:
		writeStoreWitnessRelease(w, v)
	}
	return runErr
}

func writeStoreWitnessInit(w io.Writer, r storeWitnessInitResult) {
	fmt.Fprintf(w, "enrolled authority witness %s for %s\n", r.WitnessID, r.InstallationID)
	fmt.Fprintf(w, "  lineage:         %s\n", r.HistoryLineage)
	fmt.Fprintf(w, "  witness dir:     %s\n", r.WitnessDir)
	fmt.Fprintf(w, "  frontier:        commit %d (fence %d)\n", r.CommitPos, r.FenceTerm)
	fmt.Fprintf(w, "  operator:        %s\n", r.Operator)
	writeStoreWitnessCustodyLines(w, r.Independence, r.Custody)
}

func writeStoreWitnessStatus(w io.Writer, r storeWitnessStatusResult) {
	gate := "OPEN (writers allowed)"
	if !r.WritersAllowed {
		gate = "FENCED: " + r.ReopenGate
	}
	fmt.Fprintf(w, "writer gate:     %s\n", gate)
	fmt.Fprintf(w, "installation:    %s (lineage %s)\n", r.InstallationID, r.HistoryLineage)
	if r.WitnessDir != "" {
		fmt.Fprintf(w, "witness dir:     %s\n", r.WitnessDir)
	} else {
		fmt.Fprintf(w, "witness dir:     (not configured)\n")
	}
	fmt.Fprintf(w, "enrolled:        %v", r.Enrolled)
	if r.EnrolledWitnessID != "" {
		fmt.Fprintf(w, " (%s)", r.EnrolledWitnessID)
	}
	fmt.Fprintln(w)
	if r.WitnessID != "" {
		fmt.Fprintf(w, "opened witness:  %s\n", r.WitnessID)
	}
	fmt.Fprintf(w, "continuity:      %s (storage commit %d barrier %s proved=%v, witness commit %d)\n",
		r.Continuity.Status, r.Continuity.StorageCommitPos, r.Continuity.StorageBarrier,
		r.Continuity.StorageContinuityProved, r.Continuity.WitnessFrontierPos)
	if r.Continuity.UncoveredTo > 0 {
		fmt.Fprintf(w, "uncovered:       commits %d..%d (redo_replayable=%v)\n",
			r.Continuity.UncoveredFrom, r.Continuity.UncoveredTo, r.Continuity.WitnessRedoReplayable)
	}
	fmt.Fprintf(w, "verified:        %v (authority=%v, writers=%v)\n", r.Verified, r.AuthorityVerified, r.WritersAllowed)
	writeStoreWitnessCustodyLines(w, r.Independence, r.Custody)
	if r.Problem != "" {
		fmt.Fprintf(w, "problem:         %s\n", r.Problem)
	}
}

func writeStoreWitnessVerify(w io.Writer, r storeWitnessVerifyResult) {
	state := "VERIFIED"
	if !r.OK {
		state = "REFUSED"
	}
	fmt.Fprintf(w, "store witness verify (%s): %s\n", r.Mode, state)
	fmt.Fprintf(w, "  installation:    %s (lineage %s)\n", r.InstallationID, r.HistoryLineage)
	fmt.Fprintf(w, "  writer gate:     %s\n", r.ReopenGate)
	fmt.Fprintf(w, "  continuity:      %s (storage commit %d, witness commit %d, proved=%v)\n",
		r.Continuity.Status, r.Continuity.StorageCommitPos, r.Continuity.WitnessFrontierPos, r.ContinuityProved)
	writeStoreWitnessCustodyLines(w, r.Independence, r.Custody)
	if r.OK && r.Barrier == waitauthority.BarrierStopped && r.ContinuityProved {
		if r.WritersAllowed {
			fmt.Fprintln(w, "next: quartermaster store witness release --confirm-isolation --confirm-clock-config --confirm-indeterminate-owned")
		} else {
			fmt.Fprintln(w, "next: complete `quartermaster store reopen verify` and `release`, then run `quartermaster store witness release --confirm-isolation --confirm-clock-config --confirm-indeterminate-owned`")
		}
	}
}

func writeStoreWitnessRelease(w io.Writer, r storeWitnessReleaseResult) {
	fmt.Fprintf(w, "released authority barrier for %s (witness %s)\n", r.InstallationID, r.WitnessID)
	fmt.Fprintf(w, "  lineage:         %s\n", r.HistoryLineage)
	fmt.Fprintf(w, "  frontier:        commit %d (fence %d, barrier %s)\n", r.CommitPos, r.FenceTerm, r.Barrier)
	fmt.Fprintf(w, "  operator:        %s\n", r.Operator)
	writeStoreWitnessCustodyLines(w, r.Independence, r.Custody)
}

func writeStoreWitnessCustodyLines(w io.Writer, indep *waitauthority.WitnessIndependence, c storeWitnessCustody) {
	if indep != nil {
		fmt.Fprintf(w, "  independence:    separate_device=%v owner_only=%v same_device_override=%v qualified=%v\n",
			indep.SeparateDevice, indep.OwnerOnly, indep.SameDeviceOverride, indep.Qualified())
	}
	fmt.Fprintf(w, "  custody:         euid=%d", c.EffectiveUID)
	if c.EffectiveUser != "" {
		fmt.Fprintf(w, " (%s)", c.EffectiveUser)
	}
	if c.WitnessUID != nil {
		fmt.Fprintf(w, " witness_uid=%d mode=%s", *c.WitnessUID, c.WitnessMode)
	}
	if c.WitnessDeviceID != 0 || c.PGDataDeviceID != 0 {
		fmt.Fprintf(w, " dev=%d pgdata_dev=%d", c.WitnessDeviceID, c.PGDataDeviceID)
	}
	fmt.Fprintln(w)
}
