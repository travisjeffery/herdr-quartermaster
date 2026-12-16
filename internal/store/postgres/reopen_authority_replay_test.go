package postgres

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func independentFixtureDir(t *testing.T, pgData, prefix string) string {
	t.Helper()
	var dataSt syscall.Stat_t
	if err := syscall.Stat(pgData, &dataSt); err != nil {
		t.Fatalf("stat pgdata %s: %v", pgData, err)
	}
	// Test clusters may already live on /dev/shm (pgTestBaseDir); /tmp is
	// often a separate tmpfs mount.
	for _, base := range []string{"/dev/shm", "/tmp", "/var/tmp"} {
		var st syscall.Stat_t
		if err := syscall.Stat(base, &st); err != nil || st.Dev == dataSt.Dev {
			continue
		}
		dir, err := os.MkdirTemp(base, prefix)
		if err != nil {
			continue
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			t.Fatalf("chmod %s: %v", dir, err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}
	t.Skip("second fixture filesystem unavailable for independent witness/journal qualification")
	return ""
}

func copyDirFiles(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dst, err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("readdir %s: %v", src, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		in, err := os.Open(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatalf("open %s: %v", e.Name(), err)
		}
		out, err := os.OpenFile(filepath.Join(dst, e.Name()), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			_ = in.Close()
			t.Fatalf("create %s: %v", e.Name(), err)
		}
		_, cpErr := io.Copy(out, in)
		_ = in.Close()
		_ = out.Close()
		if cpErr != nil {
			t.Fatalf("copy %s: %v", e.Name(), cpErr)
		}
	}
}

type witnessedReopenFixture struct {
	pg         *ephemeralPG
	admin      *DB
	authDB     *DB
	authStore  *AuthorityStore
	witness    *waitauthority.FileWitness
	witnessDir string
	engine     *waitauthority.Engine
	journal    *ReopenJournal
	taskClock  time.Time
}

func newWitnessedReopenFixture(t *testing.T) *witnessedReopenFixture {
	t.Helper()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.migrateAndSeedIdentity(t)
	authDB := pg.openRole(t, RoleAuthority)
	ctx := reopenCtx(t)
	st, err := NewAuthorityStore(ctx, authDB, pg.installationID)
	if err != nil {
		t.Fatalf("NewAuthorityStore: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	seed := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID:    pg.installationID,
		HistoryLineage:    pg.historyLineage,
		Epoch:             1,
		Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:        waitauthority.ProtocolVersion,
		FenceTerm:         1,
		Barrier:           waitauthority.BarrierActive,
		LastTimeHighWater: now,
	})
	indepRoot := independentFixtureDir(t, pg.pgData, "qm-reopen-wit-")
	witDir := filepath.Join(indepRoot, "witness")
	wit, err := waitauthority.InitFileWitness(waitauthority.FileWitnessOptions{
		Dir:            witDir,
		ProtectedPaths: []string{pg.pgData},
	}, seed, now)
	if err != nil {
		t.Fatalf("InitFileWitness: %v", err)
	}
	if err := st.SeedSnapshot(ctx, seed); err != nil {
		t.Fatalf("SeedSnapshot: %v", err)
	}
	enroller, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, st, wit, nil)
	if err != nil {
		t.Fatalf("NewEngine (enroller): %v", err)
	}
	if perr := enroller.RecordWitnessEnrollment(ctx, wit.ID(), "operator"); perr != nil {
		t.Fatalf("RecordWitnessEnrollment: %v", perr)
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{RequireWitnessEnrollment: true}, st, wit, nil)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	jPath := filepath.Join(indepRoot, "reopen", "journal.jsonl")
	j, err := OpenReopenJournal(jPath, pg.pgData)
	if err != nil {
		t.Fatalf("OpenReopenJournal: %v", err)
	}
	return &witnessedReopenFixture{
		pg:         pg,
		admin:      admin,
		authDB:     authDB,
		authStore:  st,
		witness:    wit,
		witnessDir: witDir,
		engine:     eng,
		journal:    j,
		taskClock:  now,
	}
}

func (f *witnessedReopenFixture) insertTask(t *testing.T, id, title string) time.Time {
	t.Helper()
	ctx := reopenCtx(t)
	created := f.taskClock
	if _, err := f.admin.Pool().Exec(ctx, `
		INSERT INTO qm_core.tasks (id, title, status, incarnation, created_at, updated_at)
		VALUES ($1, $2, 'open', 1, $3, $3)`, id, title, created); err != nil {
		t.Fatalf("insert task %s: %v", id, err)
	}
	return created
}

func (f *witnessedReopenFixture) directClose(t *testing.T, id string, created time.Time, reason string) {
	t.Helper()
	ctx := reopenCtx(t)
	if _, perr := f.engine.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{
		TaskID:        id,
		Incarnation:   1,
		TaskCreatedAt: created,
		Operator:      true,
		Actor:         "operator",
		Reason:        reason,
	}); perr != nil {
		t.Fatalf("CommitDirectClose %s: %v", id, perr)
	}
}

func (f *witnessedReopenFixture) newReopener(t *testing.T, admin *DB, j *ReopenJournal, witnessDir string) *Reopener {
	t.Helper()
	r, err := NewReopener(admin, ReopenOptions{
		Journal:            j,
		Hooks:              []RestoreHook{RestoreFloorsHook{}},
		TapTokenTTL:        reopenTestTapTTL,
		WriterDrainTimeout: 5 * time.Second,
		VerifyEvidence: func(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
			var pgdata string
			if err := tx.QueryRow(ctx, `SELECT current_setting('data_directory')`).Scan(&pgdata); err != nil {
				return err
			}
			if err := j.CheckIndependent(pgdata); err != nil {
				return err
			}
			_, err := VerifyAuthorityFrontierForReopen(ctx, tx, witnessDir, in.Frontier)
			return err
		},
	})
	if err != nil {
		t.Fatalf("NewReopener: %v", err)
	}
	return r
}

func assertZeroWriterSessions(t *testing.T, admin *DB) {
	t.Helper()
	n := countRows(t, admin, `
		SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database()
		  AND usename IN ('qm_app', 'qm_worker', 'qm_authority')`)
	if n != 0 {
		t.Fatalf("expected 0 writer sessions during fenced maintenance, found %d", n)
	}
}

// TestReopenMaintenanceAuthorityWitnessReplayEndToEnd proves the full fenced
// logical-restore recovery path:
//   - Logical dump taken behind two witnessed authority closes (commit 2 vs 4).
//   - Restore changes the cluster incarnation; writers (including qm_authority)
//     are fenced and Verify/Release refuse before replay.
//   - ReplayAuthorityWitness replays commits 3..4 inside the reopen maintenance
//     transaction without opening any writer role, leaving qm_auth.installations
//     STOPPED with continuity_proved=true and witness fence/time floors set.
//   - Verify and Release then pass only because storage, witness, and recorded
//     frontier agree; after reopen release, authority writes remain STOPPED
//     until explicit higher-fence ReleaseFromStopped.
func TestReopenMaintenanceAuthorityWitnessReplayEndToEnd(t *testing.T) {
	t.Parallel()
	f := newWitnessedReopenFixture(t)
	ctx := reopenCtx(t)

	c1 := f.insertTask(t, "mr-1", "closed before dump")
	c2 := f.insertTask(t, "mr-2", "closed after dump first")
	c3 := f.insertTask(t, "mr-3", "closed after dump second")
	c4 := f.insertTask(t, "mr-4", "closed after witness release")

	f.directClose(t, "mr-1", c1, "shipped before dump")
	dumpAt2 := pgDumpArchive(t, f.pg)

	// Let wall-clock advance past the dump so replayed now() timestamps differ
	// from the original commit timestamps.
	time.Sleep(25 * time.Millisecond)
	f.directClose(t, "mr-2", c2, "shipped after dump 1")
	f.directClose(t, "mr-3", c3, "shipped after dump 2")

	srcReopener := f.newReopener(t, f.admin, f.journal, f.witnessDir)
	if _, err := srcReopener.Fence(ctx, "source fence before loss"); err != nil {
		t.Fatalf("source Fence: %v", err)
	}
	frontier, frontierSHA, err := srcReopener.RecordFrontier(ctx)
	if err != nil {
		t.Fatalf("source RecordFrontier: %v", err)
	}
	if frontier.AuthorityCommitPos != 4 {
		t.Fatalf("recorded frontier authority_commit_pos = %d, want 4", frontier.AuthorityCommitPos)
	}

	// Restore the logical dump taken at commit 2 into a fresh database.
	dst, dstAdmin := restoreInPlace(t, f.pg, dumpAt2)
	for _, role := range []string{RoleApp, RoleWorker, RoleAuthority} {
		_, err := openRoleErr(ctx, dst, role)
		requireBarrierRefusal(t, err, GateIncarnationChanged)
	}
	if got := queryString(t, dstAdmin, `SELECT status FROM qm_core.tasks WHERE id = 'mr-2'`); got != "open" {
		t.Fatalf("mr-2 after logical restore = %q, want open", got)
	}

	dr := f.newReopener(t, dstAdmin, f.journal, f.witnessDir)
	// Replay must refuse until the target itself is fenced (`store reopen fence`).
	if _, err := dr.ReplayAuthorityWitness(ctx, f.witnessDir); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("ReplayAuthorityWitness before Fence err = %v, want ErrReopenRefused", err)
	}

	barrier, err := dr.Fence(ctx, "fenced restore target")
	if err != nil {
		t.Fatalf("target Fence: %v", err)
	}
	assertZeroWriterSessions(t, dstAdmin)

	// Before replay: Verify and Release must refuse.
	vrep, err := dr.Verify(ctx)
	if !errors.Is(err, ErrReopenRefused) || vrep.OK {
		t.Fatalf("Verify before replay = (%+v, %v), want ErrReopenRefused", vrep, err)
	}
	if _, err := dr.Release(ctx, barrier.ID); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("Release before replay err = %v, want ErrReopenRefused", err)
	}

	// Run maintenance-path witness replay inside the reopen admin transaction.
	rep, err := dr.ReplayAuthorityWitness(ctx, f.witnessDir)
	if err != nil {
		t.Fatalf("ReplayAuthorityWitness: %v (%+v)", err, rep)
	}
	if !rep.OK || rep.BarrierID != barrier.ID || rep.FromCommitPos != 2 || rep.ToCommitPos != 4 ||
		rep.ReplayedCommits != 2 || rep.WitnessFrontierPos != 4 ||
		rep.Barrier != waitauthority.BarrierStopped || !rep.ContinuityProved ||
		rep.FenceTermFloor != 1 || rep.Independence == nil || !rep.Independence.Qualified() ||
		rep.StorageStateRoot != frontier.AuthorityStateRoot || rep.WitnessStateRoot != frontier.AuthorityStateRoot {
		t.Fatalf("unexpected AuthorityReplayReport: %+v", rep)
	}
	assertZeroWriterSessions(t, dstAdmin)
	if lim := countRows(t, dstAdmin, `SELECT datconnlimit FROM pg_database WHERE datname = current_database()`); lim != 0 {
		t.Fatalf("database connection limit after replay = %d, want 0", lim)
	}
	for _, id := range []string{"mr-2", "mr-3"} {
		if got := queryString(t, dstAdmin, `SELECT status FROM qm_core.tasks WHERE id = $1`, id); got != "closed" {
			t.Fatalf("%s status after replay = %q, want closed", id, got)
		}
	}
	if got := queryString(t, dstAdmin, `SELECT barrier_state || '/' || continuity_proved || '/' || commit_pos || '/' || witness_fence_term_floor FROM qm_auth.installations`); got != "stopped/true/4/1" {
		t.Fatalf("qm_auth.installations after replay = %q, want stopped/true/4/1", got)
	}
	if commits := countRows(t, dstAdmin, `SELECT count(*) FROM qm_auth.commits WHERE installation_id = $1`, f.pg.installationID); commits != 4 {
		t.Fatalf("qm_auth.commits count after replay = %d, want 4", commits)
	}

	// Idempotent second replay is a clean no-op while staying STOPPED/proved.
	again, err := dr.ReplayAuthorityWitness(ctx, f.witnessDir)
	if err != nil || !again.OK || again.ReplayedCommits != 0 || !again.ContinuityProved || again.Barrier != waitauthority.BarrierStopped {
		t.Fatalf("second ReplayAuthorityWitness = (%+v, %v)", again, err)
	}
	assertZeroWriterSessions(t, dstAdmin)

	// Now Verify and Release must pass.
	vrep, err = dr.Verify(ctx)
	if err != nil || !vrep.OK || vrep.FrontierSHA256 != frontierSHA {
		t.Fatalf("Verify after replay = (%+v, %v)", vrep, err)
	}
	assertZeroWriterSessions(t, dstAdmin)

	rel, err := dr.Release(ctx, barrier.ID)
	if err != nil || rel.BarrierID != barrier.ID {
		t.Fatalf("Release after replay = (%+v, %v)", rel, err)
	}

	// Writers can reconnect, but authority writes MUST stay STOPPED until
	// explicit higher-fence ReleaseFromStopped.
	app := dst.openRole(t, RoleApp)
	defer app.Close()
	authAfter := dst.openRole(t, RoleAuthority)
	defer authAfter.Close()
	stAfter, err := NewAuthorityStore(ctx, authAfter, f.pg.installationID)
	if err != nil {
		t.Fatalf("NewAuthorityStore after release: %v", err)
	}
	witAfter, err := waitauthority.OpenFileWitnessContext(ctx, waitauthority.FileWitnessOptions{
		Dir:            f.witnessDir,
		ProtectedPaths: []string{f.pg.pgData},
	})
	if err != nil {
		t.Fatalf("OpenFileWitnessContext after release: %v", err)
	}
	engAfter, err := waitauthority.NewEngine(waitauthority.EngineConfig{RequireWitnessEnrollment: true}, stAfter, witAfter, nil)
	if err != nil {
		t.Fatalf("NewEngine after release: %v", err)
	}
	if cont := engAfter.CheckContinuity(ctx); cont.Status != waitauthority.ContinuityStopped || !cont.StorageContinuityProved || cont.StorageCommitPos != 4 {
		t.Fatalf("CheckContinuity after reopen release = %+v, want stopped/proved at 4", cont)
	}
	if _, perr := engAfter.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{
		TaskID: "mr-4", Incarnation: 1, TaskCreatedAt: c4, Operator: true, Actor: "operator", Reason: "must fail while stopped",
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("CommitDirectClose before witness release = %v, want 503 unavailable", perr)
	}
	if perr := engAfter.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
		NewFenceTerm:                   2,
		IsolationConfirmed:             true,
		ValidClockAndConfig:            true,
		IndeterminateDispositionsOwned: true,
		OperatorPrincipal:              "operator",
	}); perr != nil {
		t.Fatalf("ReleaseFromStopped: %v", perr)
	}
	if _, perr := engAfter.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{
		TaskID: "mr-4", Incarnation: 1, TaskCreatedAt: c4, Operator: true, Actor: "operator", Reason: "shipped after witness release",
	}); perr != nil {
		t.Fatalf("CommitDirectClose after witness release: %v", perr)
	}
	if got := queryString(t, dstAdmin, `SELECT commit_pos || '/' || fence_term FROM qm_auth.close_proofs WHERE task_id = 'mr-4'`); got != "6/2" {
		t.Fatalf("mr-4 proof = %q, want 6/2", got)
	}
}

// TestReopenMaintenanceAuthorityWitnessReplayRequiresFrontierAgreement proves
// that verify and release refuse whenever the witness frontier and the
// recorded reopen frontier disagree (in either direction) or when non-authority
// writes are missing despite a clean witness replay.
func TestReopenMaintenanceAuthorityWitnessReplayRequiresFrontierAgreement(t *testing.T) {
	t.Parallel()

	t.Run("witness ahead of recorded frontier", func(t *testing.T) {
		f := newWitnessedReopenFixture(t)
		ctx := reopenCtx(t)

		c1 := f.insertTask(t, "wa-1", "before dump")
		c2 := f.insertTask(t, "wa-2", "closed after recorded frontier")
		f.directClose(t, "wa-1", c1, "commit 2")
		dumpAt2 := pgDumpArchive(t, f.pg)

		// Record a frontier at commit 2 in the journal under a source fence,
		// then release on a separate journal so the source can advance the
		// witness to commit 3 while f.journal still holds a fresh commit-2 frontier.
		srcReopener := f.newReopener(t, f.admin, f.journal, f.witnessDir)
		bSrc, err := srcReopener.Fence(ctx, "fence at 2")
		if err != nil {
			t.Fatalf("Fence at 2: %v", err)
		}
		if _, _, err := srcReopener.RecordFrontier(ctx); err != nil {
			t.Fatalf("RecordFrontier at 2: %v", err)
		}
		altJournal, err := OpenReopenJournal(filepath.Join(filepath.Dir(f.witnessDir), "alt-journal.jsonl"), f.pg.pgData)
		if err != nil {
			t.Fatal(err)
		}
		// Copy journal entries into altJournal so source can release without
		// consuming f.journal's commit-2 frontier.
		rawJ, err := os.ReadFile(f.journal.Path())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(altJournal.Path(), rawJ, 0o600); err != nil {
			t.Fatal(err)
		}
		altReopener := f.newReopener(t, f.admin, altJournal, f.witnessDir)
		if _, err := altReopener.Verify(ctx); err != nil {
			t.Fatalf("alt Verify: %v", err)
		}
		if _, err := altReopener.Release(ctx, bSrc.ID); err != nil {
			t.Fatalf("alt Release: %v", err)
		}
		// Advance the witness to commit 3 after the recorded frontier at commit 2.
		f.authDB.Close()
		f.authDB = f.pg.openRole(t, RoleAuthority)
		st2, err := NewAuthorityStore(ctx, f.authDB, f.pg.installationID)
		if err != nil {
			t.Fatal(err)
		}
		eng2, err := waitauthority.NewEngine(waitauthority.EngineConfig{RequireWitnessEnrollment: true}, st2, f.witness, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, perr := eng2.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{
			TaskID: "wa-2", Incarnation: 1, TaskCreatedAt: c2, Operator: true, Actor: "operator", Reason: "commit 3",
		}); perr != nil {
			t.Fatalf("CommitDirectClose wa-2: %v", perr)
		}

		// Restore commit-2 dump, fence, and replay witness to commit 3.
		_, dstAdmin := restoreInPlace(t, f.pg, dumpAt2)
		dr := f.newReopener(t, dstAdmin, f.journal, f.witnessDir)
		bDst, err := dr.Fence(ctx, "fenced restore target")
		if err != nil {
			t.Fatalf("target Fence: %v", err)
		}
		rep, err := dr.ReplayAuthorityWitness(ctx, f.witnessDir)
		if err != nil || !rep.OK || rep.ToCommitPos != 3 {
			t.Fatalf("ReplayAuthorityWitness = (%+v, %v), want OK at 3", rep, err)
		}
		// Recorded frontier is at commit 2, witness & replayed storage are at 3:
		// Verify and Release MUST refuse!
		vrep, err := dr.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || vrep.OK {
			t.Fatalf("Verify with witness ahead of recorded frontier = (%+v, %v), want refused", vrep, err)
		}
		if _, err := dr.Release(ctx, bDst.ID); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("Release with witness ahead of recorded frontier err = %v, want refused", err)
		}
	})

	t.Run("recorded frontier ahead of witness", func(t *testing.T) {
		f := newWitnessedReopenFixture(t)
		ctx := reopenCtx(t)

		c1 := f.insertTask(t, "fa-1", "closed in stale witness")
		c2 := f.insertTask(t, "fa-2", "closed after stale witness copy")
		dumpAt1 := pgDumpArchive(t, f.pg)

		f.directClose(t, "fa-1", c1, "commit 2")
		// Freeze an older copy of the witness at commit 2 on the same independent device.
		staleWitnessDir := filepath.Join(filepath.Dir(f.witnessDir), "stale-witness")
		copyDirFiles(t, f.witnessDir, staleWitnessDir)

		f.directClose(t, "fa-2", c2, "commit 3")
		srcReopener := f.newReopener(t, f.admin, f.journal, f.witnessDir)
		if _, err := srcReopener.Fence(ctx, "fence at 3"); err != nil {
			t.Fatalf("source Fence: %v", err)
		}
		if _, _, err := srcReopener.RecordFrontier(ctx); err != nil {
			t.Fatalf("RecordFrontier at 3: %v", err)
		}

		_, dstAdmin := restoreInPlace(t, f.pg, dumpAt1)
		dr := f.newReopener(t, dstAdmin, f.journal, staleWitnessDir)
		bDst, err := dr.Fence(ctx, "fenced restore target")
		if err != nil {
			t.Fatalf("target Fence: %v", err)
		}
		// Replay against the commit-2 witness reaches commit 2, while recorded frontier expects 3.
		rep, err := dr.ReplayAuthorityWitness(ctx, staleWitnessDir)
		if err != nil || !rep.OK || rep.ToCommitPos != 2 {
			t.Fatalf("ReplayAuthorityWitness = (%+v, %v), want OK at 2", rep, err)
		}
		vrep, err := dr.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || vrep.OK {
			t.Fatalf("Verify with recorded frontier ahead of witness = (%+v, %v), want refused", vrep, err)
		}
		if _, err := dr.Release(ctx, bDst.ID); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("Release with recorded frontier ahead of witness err = %v, want refused", err)
		}
	})

	t.Run("missing non-authority write still refuses after replay", func(t *testing.T) {
		f := newWitnessedReopenFixture(t)
		ctx := reopenCtx(t)

		c1 := f.insertTask(t, "na-1", "before dump")
		c2 := f.insertTask(t, "na-2", "closed after dump with note")
		f.directClose(t, "na-1", c1, "commit 2")
		dumpAt2 := pgDumpArchive(t, f.pg)

		// After the dump: both an authority close AND non-authority mutations
		// (a task note and a title update on another task).
		if _, err := f.admin.Pool().Exec(ctx, `
			INSERT INTO qm_core.task_notes (task_id, seq, actor, body)
			VALUES ('na-2', 1, 'operator', 'non-authority note after dump')`); err != nil {
			t.Fatalf("insert note: %v", err)
		}
		if _, err := f.admin.Pool().Exec(ctx, `
			UPDATE qm_core.tasks SET title = 'edited title after dump' WHERE id = 'na-2'`); err != nil {
			t.Fatalf("update task title: %v", err)
		}
		f.directClose(t, "na-2", c2, "commit 3")

		srcReopener := f.newReopener(t, f.admin, f.journal, f.witnessDir)
		if _, err := srcReopener.Fence(ctx, "fence with note"); err != nil {
			t.Fatalf("source Fence: %v", err)
		}
		if _, _, err := srcReopener.RecordFrontier(ctx); err != nil {
			t.Fatalf("RecordFrontier: %v", err)
		}

		_, dstAdmin := restoreInPlace(t, f.pg, dumpAt2)
		dr := f.newReopener(t, dstAdmin, f.journal, f.witnessDir)
		bDst, err := dr.Fence(ctx, "fenced restore target")
		if err != nil {
			t.Fatalf("target Fence: %v", err)
		}
		// Authority replay succeeds to commit 3, but task_notes and the title
		// change on qm_core.tasks are still missing.
		rep, err := dr.ReplayAuthorityWitness(ctx, f.witnessDir)
		if err != nil || !rep.OK || rep.ToCommitPos != 3 {
			t.Fatalf("ReplayAuthorityWitness = (%+v, %v)", rep, err)
		}
		vrep, err := dr.Verify(ctx)
		if !errors.Is(err, ErrReopenRefused) || vrep.OK {
			t.Fatalf("Verify with missing non-authority writes = (%+v, %v), want refused", vrep, err)
		}
		differing := map[string]bool{}
		for _, tm := range vrep.Tables {
			differing[tm.Table] = true
		}
		for _, wantTbl := range []string{"qm_core.task_notes", "qm_core.tasks"} {
			if !differing[wantTbl] {
				t.Fatalf("Verify report must flag %s mismatch: %+v", wantTbl, vrep.Tables)
			}
		}
		if _, err := dr.Release(ctx, bDst.ID); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("Release with missing non-authority writes err = %v, want refused", err)
		}
	})
}

// TestReopenMaintenanceAuthorityReplayPendingConfirmation proves that when the
// witness holds an unconfirmed commit (e.g. a crash lost the SQL COMMIT reply),
// Verify refuses while the installation is ACTIVE, maintenance replay latches
// STOPPED with proved continuity and fence floors, Verify/Release then pass
// only on recorded-frontier match, and authority still stays STOPPED after
// reopen release until a higher-fence ReleaseFromStopped clears the pending
// cursor.
func TestReopenMaintenanceAuthorityReplayPendingConfirmation(t *testing.T) {
	t.Parallel()
	f := newWitnessedReopenFixture(t)
	ctx := reopenCtx(t)

	c1 := f.insertTask(t, "pc-1", "closed with lost SQL reply")
	c2 := f.insertTask(t, "pc-2", "closed after witness release")
	dumpAt1 := pgDumpArchive(t, f.pg)

	// Commit pc-1 through replyLostStore: PostgreSQL commits and the witness
	// appends commit 2, but authority-witness.status stays pending.
	lostEng, err := waitauthority.NewEngine(waitauthority.EngineConfig{RequireWitnessEnrollment: true}, &replyLostStore{AuthorityStore: f.authStore}, f.witness, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, perr := lostEng.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{
		TaskID: "pc-1", Incarnation: 1, TaskCreatedAt: c1, Operator: true, Actor: "operator", Reason: "lost reply",
	}); perr == nil {
		t.Fatal("replyLostStore commit must return an error to caller")
	}

	srcReopener := f.newReopener(t, f.admin, f.journal, f.witnessDir)
	if _, err := srcReopener.Fence(ctx, "fence after unconfirmed commit"); err != nil {
		t.Fatalf("source Fence: %v", err)
	}
	fr, _, err := srcReopener.RecordFrontier(ctx)
	if err != nil {
		t.Fatalf("RecordFrontier: %v", err)
	}
	if fr.AuthorityCommitPos != 2 {
		t.Fatalf("frontier commit_pos = %d, want 2", fr.AuthorityCommitPos)
	}

	// Verify on the ACTIVE source itself refuses while PendingConfirmation is set.
	if vrep, err := srcReopener.Verify(ctx); !errors.Is(err, ErrReopenRefused) || vrep.OK {
		t.Fatalf("Verify on ACTIVE unconfirmed source = (%+v, %v), want refused", vrep, err)
	}

	// Restore logical dump from commit 1, fence, replay commit 2 into STOPPED,
	// verify, and release writers while keeping authority STOPPED.
	dst, dstAdmin := restoreInPlace(t, f.pg, dumpAt1)
	dr := f.newReopener(t, dstAdmin, f.journal, f.witnessDir)
	bDst, err := dr.Fence(ctx, "fenced restore target")
	if err != nil {
		t.Fatalf("target Fence: %v", err)
	}
	rep, err := dr.ReplayAuthorityWitness(ctx, f.witnessDir)
	if err != nil || !rep.OK || rep.ReplayedCommits != 1 || rep.Barrier != waitauthority.BarrierStopped || !rep.ContinuityProved {
		t.Fatalf("ReplayAuthorityWitness on pending witness = (%+v, %v)", rep, err)
	}
	if vrep, err := dr.Verify(ctx); err != nil || !vrep.OK {
		t.Fatalf("Verify after pending replay = (%+v, %v)", vrep, err)
	}
	if _, err := dr.Release(ctx, bDst.ID); err != nil {
		t.Fatalf("Release after pending replay: %v", err)
	}

	// After reopen release, authority still stays STOPPED until explicit
	// ReleaseFromStopped at a strictly higher fence term clears pending status.
	authAfter := dst.openRole(t, RoleAuthority)
	defer authAfter.Close()
	stAfter, err := NewAuthorityStore(ctx, authAfter, f.pg.installationID)
	if err != nil {
		t.Fatal(err)
	}
	witAfter, err := waitauthority.OpenFileWitnessContext(ctx, waitauthority.FileWitnessOptions{
		Dir:            f.witnessDir,
		ProtectedPaths: []string{f.pg.pgData},
	})
	if err != nil {
		t.Fatal(err)
	}
	engAfter, err := waitauthority.NewEngine(waitauthority.EngineConfig{RequireWitnessEnrollment: true}, stAfter, witAfter, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, perr := engAfter.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{
		TaskID: "pc-2", Incarnation: 1, TaskCreatedAt: c2, Operator: true, Actor: "operator", Reason: "must stay stopped",
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("close before higher-fence witness release = %v, want 503", perr)
	}
	if perr := engAfter.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
		NewFenceTerm:                   2,
		IsolationConfirmed:             true,
		ValidClockAndConfig:            true,
		IndeterminateDispositionsOwned: true,
		OperatorPrincipal:              "operator",
	}); perr != nil {
		t.Fatalf("ReleaseFromStopped: %v", perr)
	}
	if _, perr := engAfter.CommitDirectClose(ctx, waitauthority.DirectCloseRequest{
		TaskID: "pc-2", Incarnation: 1, TaskCreatedAt: c2, Operator: true, Actor: "operator", Reason: "confirmed after release",
	}); perr != nil {
		t.Fatalf("close after witness release: %v", perr)
	}
}

// TestReopenMaintenanceAuthorityWitnessReplayUnreplayableRefuses proves that
// missing task rows (both direct-close and wait-authority-governed) refuse
// atomically, roll back all partial replay writes, latch STOPPED with
// continuity_proved=false, and keep Verify/Release refused.
func TestReopenMaintenanceAuthorityWitnessReplayUnreplayableRefuses(t *testing.T) {
	t.Parallel()

	t.Run("missing direct-close task row rolls back multi-commit interval", func(t *testing.T) {
		f := newWitnessedReopenFixture(t)
		ctx := reopenCtx(t)

		c1 := f.insertTask(t, "ur-1", "closed before dump")
		c2 := f.insertTask(t, "ur-2", "exists in dump")
		f.directClose(t, "ur-1", c1, "commit 2")
		dumpAt2 := pgDumpArchive(t, f.pg)

		// Commit 3 closes ur-2 (present in dump); commit 4 closes ur-missing (absent from dump).
		f.directClose(t, "ur-2", c2, "commit 3")
		cLost := f.insertTask(t, "ur-missing", "created and closed after dump")
		f.directClose(t, "ur-missing", cLost, "commit 4")

		srcReopener := f.newReopener(t, f.admin, f.journal, f.witnessDir)
		if _, err := srcReopener.Fence(ctx, "fence with missing task"); err != nil {
			t.Fatalf("source Fence: %v", err)
		}
		if _, _, err := srcReopener.RecordFrontier(ctx); err != nil {
			t.Fatalf("RecordFrontier: %v", err)
		}

		_, dstAdmin := restoreInPlace(t, f.pg, dumpAt2)
		dr := f.newReopener(t, dstAdmin, f.journal, f.witnessDir)
		bDst, err := dr.Fence(ctx, "fenced restore target")
		if err != nil {
			t.Fatalf("target Fence: %v", err)
		}

		rep, err := dr.ReplayAuthorityWitness(ctx, f.witnessDir)
		if !errors.Is(err, ErrReopenRefused) || rep.OK || rep.Reason != "redo_replay_rejected_by_storage" || rep.ContinuityProved {
			t.Fatalf("unreplayable ReplayAuthorityWitness = (%+v, %v), want ErrReopenRefused/redo_replay_rejected_by_storage", rep, err)
		}
		assertZeroWriterSessions(t, dstAdmin)

		// Atomic rollback: ur-2 MUST remain open and commit 3 MUST NOT have landed.
		if got := queryString(t, dstAdmin, `SELECT status FROM qm_core.tasks WHERE id = 'ur-2'`); got != "open" {
			t.Fatalf("ur-2 status after failed multi-commit replay = %q, want open (atomic rollback)", got)
		}
		if proofs := countRows(t, dstAdmin, `SELECT count(*) FROM qm_auth.close_proofs WHERE task_id IN ('ur-2', 'ur-missing')`); proofs != 0 {
			t.Fatalf("failed replay left %d close proofs behind, want 0", proofs)
		}
		if commits := countRows(t, dstAdmin, `SELECT count(*) FROM qm_auth.commits WHERE installation_id = $1`, f.pg.installationID); commits != 2 {
			t.Fatalf("qm_auth.commits count after failed replay = %d, want 2", commits)
		}
		if got := queryString(t, dstAdmin, `SELECT barrier_state || '/' || continuity_proved || '/' || commit_pos || '/' || uncertainty_reason FROM qm_auth.installations`); got != "stopped/false/2/redo_replay_rejected_by_storage" {
			t.Fatalf("qm_auth.installations after failed replay = %q", got)
		}

		// Verify and Release MUST continue to refuse.
		if vrep, err := dr.Verify(ctx); !errors.Is(err, ErrReopenRefused) || vrep.OK {
			t.Fatalf("Verify after unreplayable replay = (%+v, %v), want refused", vrep, err)
		}
		if _, err := dr.Release(ctx, bDst.ID); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("Release after unreplayable replay err = %v, want refused", err)
		}
	})

	t.Run("missing wait-authority-governed task row never synthesizes task", func(t *testing.T) {
		f := newWitnessedReopenFixture(t)
		ctx := reopenCtx(t)

		dumpAt1 := pgDumpArchive(t, f.pg)
		// Create a governed task strictly after the dump and submit a waitauthority run on it.
		f.insertTask(t, "gov-missing", "created and governed after dump")
		ing := authTestIngress()
		if _, perr := f.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
			FenceTerm: 1, Ingress: ing, IdempotencyKey: "k-gov-1", RunKind: "goal", BeadID: "gov-missing",
		}); perr != nil {
			t.Fatalf("SubmitRun: %v", perr)
		}

		_, dstAdmin := restoreInPlace(t, f.pg, dumpAt1)
		dr := f.newReopener(t, dstAdmin, f.journal, f.witnessDir)
		if _, err := dr.Fence(ctx, "fenced restore target"); err != nil {
			t.Fatalf("target Fence: %v", err)
		}
		rep, err := dr.ReplayAuthorityWitness(ctx, f.witnessDir)
		if !errors.Is(err, ErrReopenRefused) || rep.OK || rep.Reason != "redo_replay_rejected_by_storage" {
			t.Fatalf("ReplayAuthorityWitness with missing governed task = (%+v, %v), want redo_replay_rejected_by_storage", rep, err)
		}
		if n := countRows(t, dstAdmin, `SELECT count(*) FROM qm_core.tasks WHERE id = 'gov-missing'`); n != 0 {
			t.Fatalf("failed replay synthesized %d task row(s) for gov-missing, want 0", n)
		}
		if got := queryString(t, dstAdmin, `SELECT barrier_state || '/' || continuity_proved || '/' || commit_pos FROM qm_auth.installations`); got != "stopped/false/1" {
			t.Fatalf("installation after missing governed task = %q, want stopped/false/1", got)
		}
	})

	t.Run("guards refuse unfenced, non-admin, same-device, missing witness, and tampered stopped metadata", func(t *testing.T) {
		f := newWitnessedReopenFixture(t)
		ctx := reopenCtx(t)

		// Unfenced store -> ErrNoBarrier.
		srcReopener := f.newReopener(t, f.admin, f.journal, f.witnessDir)
		if _, err := srcReopener.ReplayAuthorityWitness(ctx, f.witnessDir); !errors.Is(err, ErrNoBarrier) {
			t.Fatalf("unfenced ReplayAuthorityWitness err = %v, want ErrNoBarrier", err)
		}
		// Non-admin role -> ErrUnauthorized.
		backup := f.pg.openRole(t, RoleBackup)
		defer backup.Close()
		backupReopener := f.newReopener(t, backup, f.journal, f.witnessDir)
		if _, err := backupReopener.ReplayAuthorityWitness(ctx, f.witnessDir); !errors.Is(err, store.ErrUnauthorized) {
			t.Fatalf("non-admin ReplayAuthorityWitness err = %v, want ErrUnauthorized", err)
		}

		// Fence source to exercise process-local witness fault guards without latching.
		if _, err := srcReopener.Fence(ctx, "guard checks"); err != nil {
			t.Fatalf("Fence: %v", err)
		}
		// Missing witness refuses without latching.
		if _, err := srcReopener.ReplayAuthorityWitness(ctx, filepath.Join(filepath.Dir(f.witnessDir), "absent")); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("missing witness err = %v, want ErrReopenRefused", err)
		}
		// Same-device witness refuses without latching.
		sameDevDir := filepath.Join(filepath.Dir(f.pg.pgData), "same-dev-witness")
		copyDirFiles(t, f.witnessDir, sameDevDir)
		if _, err := srcReopener.ReplayAuthorityWitness(ctx, sameDevDir); !errors.Is(err, ErrReopenRefused) {
			t.Fatalf("same-device witness err = %v, want ErrReopenRefused", err)
		}
		if got := queryString(t, f.admin, `SELECT barrier_state FROM qm_auth.installations`); got != "active" {
			t.Fatalf("process-local witness refusal latched barrier_state = %q, want active", got)
		}

		// VerifyAuthorityFrontierForReopen refuses a STOPPED store whose
		// continuity_proved is false or whose witness_fence_term_floor is below
		// the witness fence term.
		fr, _, err := srcReopener.RecordFrontier(ctx)
		if err != nil {
			t.Fatalf("RecordFrontier: %v", err)
		}
		if _, err := f.admin.Pool().Exec(ctx, `UPDATE qm_auth.installations SET barrier_state = 'stopped', continuity_proved = true, witness_fence_term_floor = 0`); err != nil {
			t.Fatal(err)
		}
		tx, err := f.admin.Pool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		_, ferr := VerifyAuthorityFrontierForReopen(ctx, tx, f.witnessDir, fr)
		_ = tx.Rollback(ctx)
		if ferr == nil || !strings.Contains(ferr.Error(), "fence floor") {
			t.Fatalf("low witness_fence_term_floor err = %v, want fence floor refusal", ferr)
		}
		if _, err := f.admin.Pool().Exec(ctx, `UPDATE qm_auth.installations SET continuity_proved = false, witness_fence_term_floor = 1`); err != nil {
			t.Fatal(err)
		}
		tx, err = f.admin.Pool().BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		_, ferr = VerifyAuthorityFrontierForReopen(ctx, tx, f.witnessDir, fr)
		_ = tx.Rollback(ctx)
		if ferr == nil {
			t.Fatal("STOPPED with continuity_proved=false must be refused")
		}
	})
}

func queryString(t *testing.T, db *DB, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := db.Pool().QueryRow(reopenCtx(t), sql, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return s
}
