package postgres

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// A crash or failed append after the source's database fence committed must
// not strand the source: re-running fence journals the committed barrier.
func TestReopenFenceRetryJournalsCommittedSourceFence(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, pg)
	seed.task(t, "retry-1")
	ctx := reopenCtx(t)

	// The first fence commits in the database but never reaches the journal
	// (no journal configured stands in for a crash or a failed append).
	noJournal, err := NewReopener(admin, ReopenOptions{TapTokenTTL: reopenTestTapTTL})
	if err != nil {
		t.Fatal(err)
	}
	b, err := noJournal.Fence(ctx, "interrupted")
	if err != nil {
		t.Fatalf("first Fence: %v", err)
	}
	j := newReopenJournal(t, pg)
	r := newTestReopener(t, admin, j)
	if _, _, err := r.RecordFrontier(ctx); !errors.Is(err, ErrFrontierStale) {
		t.Fatalf("a frontier without a journaled fence must be refused, got %v", err)
	}
	again, err := r.Fence(ctx, "retry")
	if err != nil || again.ID != b.ID {
		t.Fatalf("retried Fence: %+v %v", again, err)
	}
	if _, err := r.Fence(ctx, "retry twice"); err != nil {
		t.Fatalf("idempotent Fence: %v", err)
	}
	entries, err := j.Entries()
	if err != nil || len(entries) != 1 || entries[0].Kind != JournalFence || entries[0].BarrierID != b.ID {
		t.Fatalf("journal after retries: %+v %v", entries, err)
	}
	if _, _, err := r.RecordFrontier(ctx); err != nil {
		t.Fatalf("RecordFrontier after the retried fence: %v", err)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if _, err := r.Release(ctx, b.ID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	pg.openRole(t, RoleApp)
}

func TestReopenSourceFenceJournalRefusesStaleCopies(t *testing.T) {
	t.Parallel()
	inc := Incarnation{SystemIdentifier: "1", TimelineID: 1, AnchorOID: 2}
	b1 := Barrier{ID: "rb-0000000000000001"}
	b2 := Barrier{ID: "rb-0000000000000002"}
	j, err := OpenReopenJournal(filepath.Join(t.TempDir(), "j", "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := j.ensureSourceFence("inst", "", b1, inc); err != nil {
		t.Fatalf("first fence: %v", err)
	}
	if err := j.ensureSourceFence("inst", "", b1, inc); err != nil {
		t.Fatalf("idempotent: %v", err)
	}
	for _, k := range []string{JournalReleaseIntent, JournalReleased} {
		if _, err := j.locked(func([]ReopenJournalEntry) (*ReopenJournalEntry, error) {
			return &ReopenJournalEntry{Kind: k, InstallationID: "inst", BarrierID: b1.ID, Incarnation: &inc}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A database still showing b1 open is a copy from before b1's release.
	if err := j.ensureSourceFence("inst", "", b1, inc); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("a released barrier must not be re-journaled: %v", err)
	}
	// A database whose last release is not the journal's latest is stale.
	if err := j.ensureSourceFence("inst", "", b2, inc); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("a copy from before the latest release must be refused: %v", err)
	}
	if err := j.ensureSourceFence("inst", b1.ID, b2, inc); err != nil {
		t.Fatalf("the current source after release b1: %v", err)
	}
	entries, _ := j.Entries()
	if n := len(entries); n != 4 || entries[3].Kind != JournalFence || entries[3].BarrierID != b2.ID {
		t.Fatalf("journal: %+v", entries)
	}
}

// Releasing must put back what every dropped lease raised, the way lease
// expiry does, and refuse an override its lease cannot have written.
func TestReopenReleaseRevertsLeases(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, pg)
	ctx := reopenCtx(t)
	for _, id := range []string{"lease-a", "lease-b"} {
		seed.task(t, id)
	}
	if _, err := seed.app.Pool().Exec(ctx, `INSERT INTO qm_core.task_labels (task_id, label) VALUES
		('lease-a', 'autonomy:9'), ('lease-b', 'autonomy:8'), ('lease-b', 'repo:x')`); err != nil {
		t.Fatal(err)
	}
	eight, five, three := 8, 5, 3
	now := time.Now().UTC()
	if err := seed.ops.SaveAutonomy(ctx, store.AutonomyState{
		Level: &eight,
		Leases: map[string]store.AutonomyLease{
			"":        {Level: 8, Until: now.Add(time.Hour), Prev: &five},
			"lease-a": {Level: 9, Until: now.Add(time.Hour), Prev: &three},
			"lease-b": {Level: 8, Until: now.Add(time.Hour)},
			// A lease on a task that no longer exists is dropped, as on expiry.
			"lease-gone": {Level: 8, Until: now.Add(time.Hour), Prev: &three},
		},
	}); err != nil {
		t.Fatal(err)
	}
	inTx := func(fn func(pgx.Tx) error) error {
		tx, err := admin.Pool().Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	// Ambiguous: a global override its lease cannot have written.
	if err := inTx(func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE qm_core.autonomy_config SET level = 6 WHERE id = 1`); err != nil {
			return err
		}
		_, err := revertRestoreLeases(ctx, tx)
		return err
	}); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("a global level that disagrees with its lease must refuse, got %v", err)
	}
	var n int64
	if err := inTx(func(tx pgx.Tx) error {
		var err error
		n, err = revertRestoreLeases(ctx, tx)
		return err
	}); err != nil || n != 4 {
		t.Fatalf("revert: %d %v", n, err)
	}
	ops := NewOpsStore(seed.app, OperationalOptions{})
	st, _, err := ops.LoadAutonomy(ctx)
	if err != nil || st.Level == nil || *st.Level != 5 || len(st.Leases) != 0 {
		t.Fatalf("global level after revert: %+v %v", st, err)
	}
	labels := func(id string) string {
		var out []string
		if err := admin.Pool().QueryRow(ctx, `SELECT ARRAY(SELECT label FROM qm_core.task_labels WHERE task_id = $1 ORDER BY label)`, id).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, ",")
	}
	if got := labels("lease-a"); got != "autonomy:3" {
		t.Errorf("lease-a labels %q, want autonomy:3", got)
	}
	if got := labels("lease-b"); got != "repo:x" {
		t.Errorf("lease-b labels %q, want only repo:x", got)
	}
}

// A slow release (hooks, parity scan, commit) must still cover every token
// minted before writers could see it: the nonce window ends only once a
// later transaction observes the committed release.
func TestReopenSlowReleaseCoversNonceWindow(t *testing.T) {
	t.Parallel()
	x := newFencedFrontierRestore(t)
	ctx := reopenCtx(t)
	hook := &slowHook{delay: 1500 * time.Millisecond}
	r, err := NewReopener(x.dstAdmin, ReopenOptions{
		Journal: x.journal, Hooks: []RestoreHook{hook}, TapTokenTTL: reopenTestTapTTL,
		TapClockSkew: time.Millisecond, WriterDrainTimeout: 5 * time.Second,
		VerifyEvidence: func(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error { return verifyDatabaseFence(ctx, tx) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	rel, err := r.Release(ctx, x.barrierID)
	if err != nil {
		t.Fatalf("Release: %v", err)
	}
	mintedDuring := hook.mintedAt()
	if !mintedDuring.After(rel.ReleasedAt.Add(time.Second)) {
		t.Fatalf("fixture did not delay the release: start %s, minted %s", rel.ReleasedAt, mintedDuring)
	}
	if rel.TapWindow.Pending || rel.TapWindow.End.Before(mintedDuring) {
		t.Fatalf("window %+v ends before a token minted during the release at %s", rel.TapWindow, mintedDuring)
	}
	app := x.dst.openRole(t, RoleApp)
	ops := NewOpsStore(app, OperationalOptions{})
	if spent, err := ops.ConsumeTapNonce(ctx, "minted-during-slow-release", mintedDuring.Add(reopenTestTapTTL), time.Now()); err != nil || !spent {
		t.Fatalf("a token minted during the slow release must be refused: spent=%v err=%v", spent, err)
	}

	// Liveness: a token minted after the window ends is accepted once.
	after := rel.TapWindow.End.Add(reopenTestTapTTL + time.Minute)
	if spent, err := ops.ConsumeTapNonce(ctx, "minted-after-slow-window", after, time.Now()); err != nil || spent {
		t.Fatalf("a token minted after the window must be accepted: spent=%v err=%v", spent, err)
	}
}

// A crash between the release commit and finishing the nonce window leaves
// the window open-ended: writers are back but every token that could
// overlap is refused. Re-running release finishes it.
func TestReopenInterruptedReleaseFinishesNonceWindow(t *testing.T) {
	t.Parallel()
	x := newFencedFrontierRestore(t)
	ctx := reopenCtx(t)
	r := newTestReopener(t, x.dstAdmin, x.journal)
	r.afterReleaseCommit = func() error { return errors.New("synthetic crash after commit") }
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if _, err := r.Release(ctx, x.barrierID); err == nil {
		t.Fatal("the interrupted release must report the crash")
	}
	var pending bool
	var end *time.Time
	if err := x.dstAdmin.Pool().QueryRow(ctx, `SELECT (b.release_report->'tap_window'->>'pending')::boolean, w.window_end
		FROM qm_core.restore_barriers b JOIN qm_core.tap_nonce_windows w ON w.barrier_id = b.id WHERE b.id = $1`, x.barrierID).Scan(&pending, &end); err != nil {
		t.Fatal(err)
	}
	if !pending || end != nil {
		t.Fatalf("interrupted window: pending=%v end=%v", pending, end)
	}
	app := x.dst.openRole(t, RoleApp) // the release itself committed
	ops := NewOpsStore(app, OperationalOptions{})
	far := time.Now().Add(24 * time.Hour)
	if spent, err := ops.ConsumeTapNonce(ctx, "while-pending", far, time.Now()); err != nil || !spent {
		t.Fatalf("an unfinished window must refuse every later token: spent=%v err=%v", spent, err)
	}
	before := time.Now().UTC()
	r.afterReleaseCommit = nil
	rel, err := r.Release(ctx, x.barrierID)
	if err != nil || rel.TapWindow.Pending || rel.TapWindow.End.Before(before) {
		t.Fatalf("finished window %+v (want end after %s): %v", rel.TapWindow, before, err)
	}
	again, err := r.Release(ctx, x.barrierID)
	if err != nil || !again.TapWindow.End.Equal(rel.TapWindow.End) {
		t.Fatalf("a finished window must not move: %+v vs %+v (%v)", again.TapWindow, rel.TapWindow, err)
	}
	after := rel.TapWindow.End.Add(reopenTestTapTTL + time.Minute)
	if spent, err := ops.ConsumeTapNonce(ctx, "minted-after-finished-window", after, time.Now()); err != nil || spent {
		t.Fatalf("a token minted after the finished window must be accepted: spent=%v err=%v", spent, err)
	}
	if spent, err := ops.ConsumeTapNonce(ctx, "minted-after-finished-window", after, time.Now()); err != nil || !spent {
		t.Fatalf("its replay must be refused: spent=%v err=%v", spent, err)
	}
}

type slowHook struct {
	delay time.Duration
	mu    sync.Mutex
	at    time.Time
}

func (h *slowHook) Name() string { return "slow" }
func (h *slowHook) VerifyRestore(context.Context, pgx.Tx, RestoreHookInput) error {
	return nil
}
func (h *slowHook) ApplyRestore(context.Context, pgx.Tx, RestoreHookInput) error {
	time.Sleep(h.delay)
	h.mu.Lock()
	h.at = time.Now().UTC()
	h.mu.Unlock()
	return nil
}
func (h *slowHook) mintedAt() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.at
}

// Physical recovery: a base backup taken after the source fenced and
// recorded its frontier replays datconnlimit = 0 and the barrier, and archive
// recovery promotes onto a new timeline. The target must inherit the
// source's pre-fence policy from the recorded source fence and release.
func TestReopenPhysicalRecoveryInheritsSourceFence(t *testing.T) {
	t.Parallel()
	src := startEphemeralPG(t, pgClusterOpts{})
	basebackup := filepath.Join(filepath.Dir(src.bins.PSQL), "pg_basebackup")
	if _, err := os.Stat(basebackup); err != nil {
		t.Skip("pg_basebackup not installed")
	}
	admin := src.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, src)
	seed.task(t, "pitr-1")
	seed.event(t, "pitr-1")
	ctx := reopenCtx(t)
	if _, err := admin.Pool().Exec(ctx, `ALTER DATABASE `+pgx.Identifier{src.database}.Sanitize()+` CONNECTION LIMIT 25`); err != nil {
		t.Fatal(err)
	}
	j := newReopenJournal(t, src)
	r := newTestReopener(t, admin, j)
	b, err := r.Fence(ctx, "before media loss")
	if err != nil {
		t.Fatal(err)
	}
	f, _, err := r.RecordFrontier(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if f.ConnectionLimit != 25 || f.CapStamp == "" {
		t.Fatalf("frontier connection policy %d stamp %q", f.ConnectionLimit, f.CapStamp)
	}

	// Allow the owner's local replication connection and take a base backup.
	hba := filepath.Join(src.pgData, "pg_hba.conf")
	raw, err := os.ReadFile(hba)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hba, append(raw, []byte("local replication "+pgAuthIdent(src.osUser)+" peer\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool().Exec(ctx, `SELECT pg_reload_conf()`); err != nil {
		t.Fatal(err)
	}
	copyDir := filepath.Join(src.rootDir, "copy")
	if _, stderr, err := runScrubbedCmd(t, basebackup, "-h", src.socketDir, "-p", strconv.Itoa(src.port), "-U", src.osUser,
		"-D", copyDir, "-X", "stream", "-c", "fast", "--no-sync"); err != nil {
		t.Fatalf("pg_basebackup: %v\n%s", err, stderr)
	}
	admin.Close()
	if _, stderr, err := runScrubbedCmd(t, src.bins.PGCtl, "-D", src.pgData, "-m", "fast", "-w", "-t", "30", "stop"); err != nil {
		t.Fatalf("stop source: %v\n%s", err, stderr)
	}

	// Archive recovery from the copy's own WAL, then promotion.
	if err := os.WriteFile(filepath.Join(copyDir, "recovery.signal"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(src.rootDir, "copysock")
	if err := os.MkdirAll(sock, 0o700); err != nil {
		t.Fatal(err)
	}
	opts := "-c unix_socket_directories=" + sock + " -c restore_command=false -c recovery_target_action=promote"
	copyLog := filepath.Join(src.rootDir, "copy.log")
	if _, stderr, err := runScrubbedCmd(t, src.bins.PGCtl, "-D", copyDir, "-l", copyLog, "-w", "-t", "60", "-o", opts, "start"); err != nil {
		logRaw, _ := os.ReadFile(copyLog)
		t.Fatalf("start recovered copy: %v\n%s\n%s", err, stderr, logRaw)
	}
	t.Cleanup(func() {
		_, _, _ = runScrubbedCmdNoFatal(src.bins.PGCtl, "-D", copyDir, "-m", "fast", "-w", "-t", "30", "stop")
	})
	dst := *src
	dst.pgData, dst.socketDir, dst.logFile = copyDir, sock, copyLog
	dstAdmin := dst.openAdmin(t)
	// pg_ctl -w returns once the copy accepts connections, which a hot
	// standby does while still in recovery: promotion at the end of WAL
	// comes after. Wait for it.
	var limit int32
	var inRecovery bool
	deadline := time.Now().Add(60 * time.Second)
	for {
		if err := dstAdmin.Pool().QueryRow(ctx, `SELECT datconnlimit, pg_is_in_recovery() FROM pg_database WHERE datname = current_database()`).Scan(&limit, &inRecovery); err != nil {
			t.Fatal(err)
		}
		if !inRecovery || time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if limit != 0 || inRecovery {
		t.Fatalf("recovered copy: datconnlimit=%d in_recovery=%v", limit, inRecovery)
	}
	_, err = openRoleErr(ctx, &dst, RoleApp)
	requireBarrierRefusal(t, err, GateBarrierOpen)

	dr := newTestReopener(t, dstAdmin, j)
	fenced, err := dr.Fence(ctx, "recovered target")
	if err != nil {
		t.Fatalf("Fence on the promoted copy: %v", err)
	}
	if fenced.ID != b.ID || fenced.OriginalConnLimit != 25 || fenced.CapStamp != f.CapStamp {
		t.Fatalf("target fence %+v did not inherit the source policy 25 / %s", fenced, f.CapStamp)
	}
	if fenced.ObservedIncarnation.TimelineID <= f.Incarnation.TimelineID {
		t.Fatalf("promotion did not change the timeline: %+v vs %+v", fenced.ObservedIncarnation, f.Incarnation)
	}
	entries, _ := j.Entries()
	for _, e := range entries {
		if e.Incarnation != nil && e.Incarnation.Equal(fenced.ObservedIncarnation) {
			t.Fatalf("the restored target authored a journal entry: %+v", e)
		}
	}
	if _, err := dr.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if _, err := dr.Release(ctx, b.ID); err != nil {
		t.Fatalf("Release with complete evidence: %v", err)
	}
	if err := dstAdmin.Pool().QueryRow(ctx, `SELECT datconnlimit FROM pg_database WHERE datname = current_database()`).Scan(&limit); err != nil || limit != 25 {
		t.Fatalf("restored policy %d (%v), want 25", limit, err)
	}
	dst.openRole(t, RoleApp)
}

// A narrower connection limit imposed on the target independently of the
// source fence survives release.
func TestReopenTargetRestrictionsSurviveRelease(t *testing.T) {
	t.Parallel()
	x := newFencedFrontierRestoreWith(t, func(admin *DB, db string) {
		if _, err := admin.Pool().Exec(context.Background(), `ALTER DATABASE `+pgx.Identifier{db}.Sanitize()+` CONNECTION LIMIT 3`); err != nil {
			t.Fatal(err)
		}
	})
	ctx := reopenCtx(t)
	r := newTestReopener(t, x.dstAdmin, x.journal)
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if _, err := r.Release(ctx, x.barrierID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	var limit int32
	if err := x.dstAdmin.Pool().QueryRow(ctx, `SELECT datconnlimit FROM pg_database WHERE datname = current_database()`).Scan(&limit); err != nil || limit != 3 {
		t.Fatalf("narrower target policy not kept: %d %v", limit, err)
	}
}

// A zero connection limit set on the target after the restore is a
// restriction of its own, not the source fence: release refuses and rolls
// back, writers stay out, and the frontier is not consumed.
func TestReopenTargetZeroCapRefusesRelease(t *testing.T) {
	t.Parallel()
	x := newFencedFrontierRestoreWith(t, func(admin *DB, db string) {
		if _, err := admin.Pool().Exec(context.Background(), `ALTER DATABASE `+pgx.Identifier{db}.Sanitize()+` CONNECTION LIMIT 0`); err != nil {
			t.Fatal(err)
		}
	})
	ctx := reopenCtx(t)
	r := newTestReopener(t, x.dstAdmin, x.journal)
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	epoch := eventEpoch(t, x.dstAdmin)
	if _, err := r.Release(ctx, x.barrierID); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("a target zero cap must refuse release, got %v", err)
	}
	if got := eventEpoch(t, x.dstAdmin); got != epoch {
		t.Fatalf("a refused release rotated the epoch: %s -> %s", epoch, got)
	}
	_, err := openRoleErr(ctx, x.dst, RoleApp)
	requireBarrierRefusal(t, err, GateBarrierOpen)
	entries, err := x.journal.Entries()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Kind == JournalReleaseIntent || e.Kind == JournalReleased {
			t.Fatalf("a refused release consumed the frontier: %+v", e)
		}
	}
}
