package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// store_authority_witness.go wires the rollback-independent authority witness
// (RFC decision D7) into the Postgres runtime:
//
//   - Every authority write (today: the CLI task close) runs through the
//     waitauthority Engine over postgres.AuthorityStore and is sealed against a
//     durable waitauthority.FileWitness outside PGDATA before PostgreSQL
//     commits.
//   - The first authority use in each process runs a startup continuity gate:
//     the read-only Engine.CheckContinuity, and on any mismatch a durable
//     EnterStoppedBarrier followed by Engine.VerifyRestoreContinuity. Writes
//     stay refused until an explicit ReleaseFromStopped.
//   - Enrollment is explicit and one-shot (enrollAuthorityWitness); nothing
//     here re-enrolls, re-anchors, or resets a witness.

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

func authorityWitnessDir(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	for _, k := range envNames(authorityWitnessDirSuffix) {
		if d := strings.TrimSpace(getenv(k)); d != "" {
			return d
		}
	}
	return ""
}

func (rt *pgRuntime) witnessOptions(dir string) waitauthority.FileWitnessOptions {
	protected := []string{rt.paths.PGData}
	if rt.meta.PGData != "" && rt.meta.PGData != rt.paths.PGData {
		protected = append(protected, rt.meta.PGData)
	}
	return waitauthority.FileWitnessOptions{
		Dir:             dir,
		ProtectedPaths:  protected,
		AllowSameDevice: authorityWitnessAllowSameDevice,
	}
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
	dir := authorityWitnessDir(os.Getenv)
	if dir == "" {
		return nil, fmt.Errorf("%w: set %s to an owner-only directory on a different device from PGDATA", errAuthorityWitnessNotConfigured, envNames(authorityWitnessDirSuffix)[0])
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
	a := rt.authEng
	if a == nil || a.witness.Dir() != authorityWitnessDir(os.Getenv) {
		var err error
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

// enrollAuthorityWitness explicitly enrolls a new witness in dir for this
// store: it seeds the qm_auth installation when none exists, anchors the
// witness at the current committed authority state, and seals an enrollment
// record naming the witness. It refuses an existing witness log, a stopped
// installation, and an installation that was already enrolled (a lost witness
// is never silently replaced).
func (rt *pgRuntime) enrollAuthorityWitness(ctx context.Context, dir, actor string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	authDB, err := rt.authorityDB(ctx)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	instID, ok, err := authorityInstallationID(ctx, authDB)
	if err != nil {
		return "", err
	}
	if !ok {
		instID = rt.meta.InstallationID
	}
	st, err := postgres.NewAuthorityStore(ctx, authDB, instID)
	if err != nil {
		return "", err
	}
	if !ok {
		seed := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
			InstallationID:    instID,
			HistoryLineage:    "lin-" + instID,
			Epoch:             1,
			Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
			MinVersion:        waitauthority.ProtocolVersion,
			FenceTerm:         1,
			Barrier:           waitauthority.BarrierActive,
			LastTimeHighWater: now,
		})
		if err := st.SeedSnapshot(ctx, seed); err != nil {
			return "", err
		}
	}
	snap, err := st.LoadSnapshot(ctx)
	if err != nil {
		return "", err
	}
	if prior := waitauthority.EnrolledWitnessID(snap); prior != "" {
		return "", fmt.Errorf("installation %s is already enrolled with witness %s; re-enrollment is refused", instID, prior)
	}
	if snap.Meta.Barrier != waitauthority.BarrierActive {
		return "", fmt.Errorf("%w: installation %s is %s", errAuthorityStopped, instID, snap.Meta.Barrier)
	}
	wit, err := waitauthority.InitFileWitness(rt.witnessOptions(dir), snap, now)
	if err != nil {
		return "", err
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, st, wit, nil)
	if err != nil {
		return "", err
	}
	if perr := eng.RecordWitnessEnrollment(ctx, wit.ID(), actor); perr != nil {
		return "", fmt.Errorf("seal witness enrollment: %v", perr)
	}
	rt.dropAuthority()
	return wit.ID(), nil
}

func (rt *pgRuntime) dropAuthority() {
	rt.authEngMu.Lock()
	rt.authEng = nil
	rt.authEngMu.Unlock()
}

// closeTaskAsAuthority closes taskID through the witness-sealed authority:
// the close proof and the qm_core.tasks transition are written by
// qm_authority at the next authority commit position, sealed against the
// witness before PostgreSQL commits. Callers must run all autonomy,
// autoresearch, and verifier gates first. A missing, unenrolled, mismatched,
// or STOPPED witness refuses the close.
func (rt *pgRuntime) closeTaskAsAuthority(ctx context.Context, taskID, reason, by string, isOperator bool) error {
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
