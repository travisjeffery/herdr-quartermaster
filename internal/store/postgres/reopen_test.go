package postgres

import (
	"context"
	"errors"
	"fmt"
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

// Every test here runs on a private ephemeral cluster (Unix socket in a fresh
// temp dir, no TCP listener) with synthetic data only. Restores replace the
// store database inside the same cluster, which changes the anchor OID; the
// new-cluster path (new system identifier) is covered by
// TestBackupRolePGDumpAndRestoreWithRLSEnabled and the CLI end-to-end test.

const reopenTestTapTTL = 15 * time.Minute

func reopenCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func newReopenJournal(t *testing.T, pg *ephemeralPG) *ReopenJournal {
	t.Helper()
	j, err := OpenReopenJournal(filepath.Join(t.TempDir(), "reopen", "journal.jsonl"), pg.pgData)
	if err != nil {
		t.Fatalf("OpenReopenJournal: %v", err)
	}
	return j
}

func newTestReopener(t *testing.T, admin *DB, j *ReopenJournal, hooks ...RestoreHook) *Reopener {
	t.Helper()
	// This fixture exercises the barrier transaction, not a physical-recovery
	// or authority qualification. Production must supply those checks.
	evidence := func(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
		return verifyDatabaseFence(ctx, tx)
	}
	r, err := NewReopener(admin, ReopenOptions{Journal: j, VerifyEvidence: evidence, Hooks: hooks, TapTokenTTL: reopenTestTapTTL, WriterDrainTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewReopener: %v", err)
	}
	return r
}

func openRoleErr(ctx context.Context, pg *ephemeralPG, role string) (*DB, error) {
	return Open(ctx, pg.baseConfig(role))
}

func requireBarrierRefusal(t *testing.T, err error, reason string) *RestoreBarrierError {
	t.Helper()
	if reason == GateBarrierOpen && strings.Contains(fmt.Sprint(err), "53300") {
		return nil // the server rejected the login before the driver preflight
	}
	if !errors.Is(err, ErrRestoreBarrier) || !errors.Is(err, store.ErrUnavailable) {
		t.Fatalf("want a restore barrier refusal, got %v", err)
	}
	var rb *RestoreBarrierError
	if !errors.As(err, &rb) {
		t.Fatalf("want *RestoreBarrierError, got %T: %v", err, err)
	}
	if reason != "" && rb.Reason != reason {
		t.Fatalf("refusal reason = %q, want %q (%v)", rb.Reason, reason, err)
	}
	return rb
}

// reopenSeed is the synthetic data a test writes through the writer roles.
type reopenSeed struct {
	app    *DB
	events *EventStore
	ops    *OpsStore
}

func newReopenSeed(t *testing.T, pg *ephemeralPG) *reopenSeed {
	t.Helper()
	app := pg.openRole(t, RoleApp)
	ev, err := NewEventStore(app, EventStoreConfig{CursorKeyPath: filepath.Join(t.TempDir(), "events", "cursor.key")})
	if err != nil {
		t.Fatalf("NewEventStore: %v", err)
	}
	t.Cleanup(ev.Close)
	return &reopenSeed{app: app, events: ev, ops: NewOpsStore(app, OperationalOptions{})}
}

func (s *reopenSeed) task(t *testing.T, id string) {
	t.Helper()
	if _, err := s.app.Pool().Exec(reopenCtx(t), `INSERT INTO qm_core.tasks (id, title, status) VALUES ($1, $2, 'open')`, id, "synthetic "+id); err != nil {
		t.Fatalf("insert task %s: %v", id, err)
	}
}

func (s *reopenSeed) event(t *testing.T, bead string) store.ProtocolEvent {
	t.Helper()
	ev, err := s.events.Append(reopenCtx(t), store.ProtocolEvent{Kind: store.EventKindRunCreated, Subject: store.EventSubject{Bead: bead}, Text: "synthetic"})
	if err != nil {
		t.Fatalf("append event: %v", err)
	}
	return ev
}

func (s *reopenSeed) bounds(t *testing.T) store.EventBounds {
	t.Helper()
	b, err := s.events.Bounds(reopenCtx(t))
	if err != nil {
		t.Fatalf("event bounds: %v", err)
	}
	return b
}

func pgDumpArchive(t *testing.T, pg *ephemeralPG) string {
	t.Helper()
	if pg.bins.PGDump == "" || pg.bins.PGRestore == "" {
		t.Skip("pg_dump / pg_restore not installed")
	}
	role := RoleBackup
	if countRows(t, pg.openAdmin(t), "SELECT datconnlimit FROM pg_database WHERE datname = current_database()") == 0 {
		role = pg.osUser // maintenance copy from the fenced store
	}
	path := filepath.Join(t.TempDir(), "store.dump")
	if _, stderr, err := runScrubbedCmd(t, pg.bins.PGDump,
		"-h", pg.socketDir, "-p", strconv.Itoa(pg.port), "-U", role,
		"--format=custom", "--lock-wait-timeout=15000", "--file="+path, pg.database); err != nil {
		t.Fatalf("pg_dump: %v\n%s", err, stderr)
	}
	return path
}

// restoreInPlace drops the store database and restores archive into a new
// database of the same name, the way a lost database is recovered from a
// dump. Every pool on the old database is terminated.
func restoreInPlace(t *testing.T, pg *ephemeralPG, archive string) (*ephemeralPG, *DB) {
	t.Helper()
	ctx := reopenCtx(t)
	maint, err := Open(ctx, Config{SocketDir: pg.socketDir, Port: pg.port, Database: "postgres", Role: pg.osUser, AllowEmptyIdentity: true, MaxConns: 1})
	if err != nil {
		t.Fatalf("open maintenance db: %v", err)
	}
	defer maint.Close()
	db := pgx.Identifier{pg.database}.Sanitize()
	for _, stmt := range []string{
		`DROP DATABASE ` + db + ` WITH (FORCE)`,
		`CREATE DATABASE ` + db + ` ENCODING 'UTF8'`,
		`COMMENT ON DATABASE ` + db + ` IS ` + pgQuoteLiteral(IdentityCommentPrefix+pg.installationID),
	} {
		if _, err := maint.Pool().Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	admin := pg.openAdmin(t)
	if err := admin.BootstrapRoles(ctx); err != nil {
		t.Fatalf("bootstrap roles on restore target: %v", err)
	}
	if _, err := admin.Pool().Exec(ctx, `DROP SCHEMA IF EXISTS qm_views, qm_auth, qm_core CASCADE`); err != nil {
		t.Fatalf("drop empty schemas: %v", err)
	}
	if _, stderr, err := runScrubbedCmd(t, pg.bins.PGRestore,
		"-h", pg.socketDir, "-p", strconv.Itoa(pg.port), "-U", pg.osUser, "-d", pg.database,
		"--exit-on-error", "--single-transaction", archive); err != nil {
		t.Fatalf("pg_restore: %v\n%s", err, stderr)
	}
	return pg, admin
}

func countRows(t *testing.T, db *DB, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.Pool().QueryRow(reopenCtx(t), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func eventEpoch(t *testing.T, db *DB) string {
	t.Helper()
	var ep string
	if err := db.Pool().QueryRow(reopenCtx(t), `SELECT epoch FROM qm_core.event_log_meta WHERE id = 1`).Scan(&ep); err != nil {
		t.Fatalf("read epoch: %v", err)
	}
	return ep
}

func schemaEpoch(t *testing.T, db *DB) int64 {
	t.Helper()
	return countRows(t, db, `SELECT schema_epoch FROM qm_core.store_identity WHERE id = 1`)
}

// ---------------------------------------------------------------------------

func TestReopenGateEvaluate(t *testing.T) {
	t.Parallel()
	inc := Incarnation{SystemIdentifier: "7717923324023038366", TimelineID: 1, AnchorOID: 16500}
	other := inc
	other.TimelineID = 2
	cases := []struct {
		name   string
		snap   gateSnapshot
		reason string
	}{
		{"open", gateSnapshot{Live: &inc, Bound: &inc}, ""},
		{"no live", gateSnapshot{Bound: &inc}, GateUnreadable},
		{"unbound", gateSnapshot{Live: &inc}, GateUnbound},
		{"timeline changed", gateSnapshot{Live: &other, Bound: &inc}, GateIncarnationChanged},
		{"anchor changed", gateSnapshot{Live: &Incarnation{SystemIdentifier: inc.SystemIdentifier, TimelineID: 1, AnchorOID: 1}, Bound: &inc}, GateIncarnationChanged},
		{"barrier open", gateSnapshot{Live: &inc, Bound: &inc, OpenBarrier: &gateBarrier{ID: "rb-0000000000000001", State: BarrierVerified}}, GateBarrierOpen},
	}
	for _, tc := range cases {
		err := evaluateGate(tc.snap)
		if tc.reason == "" {
			if err != nil {
				t.Errorf("%s: unexpected refusal %v", tc.name, err)
			}
			continue
		}
		var rb *RestoreBarrierError
		if !errors.As(err, &rb) || rb.Reason != tc.reason || !errors.Is(err, ErrRestoreBarrier) {
			t.Errorf("%s: got %v, want reason %s", tc.name, err, tc.reason)
		}
	}
	for _, role := range []string{RoleApp, RoleWorker, RoleAuthority} {
		if !IsReopenGatedRole(role) {
			t.Errorf("%s must be gated", role)
		}
	}
	for _, role := range []string{RoleOwner, RoleBackup, RoleReadOnly, "admin"} {
		if IsReopenGatedRole(role) {
			t.Errorf("%s must not be gated", role)
		}
	}
}

// A healthy restart and a crash restart keep the incarnation, so writers
// reconnect with no barrier and no epoch rotation.
func TestReopenHealthyAndCrashRestartNeverFence(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, pg)
	seed.task(t, "rs-1")
	seed.event(t, "rs-1")
	epoch := eventEpoch(t, admin)
	sEpoch := schemaEpoch(t, admin)

	for _, mode := range []string{"fast", "immediate"} {
		if _, stderr, err := runScrubbedCmd(t, pg.bins.PGCtl, "-D", pg.pgData, "-m", mode, "-w", "-t", "30", "stop"); err != nil {
			t.Fatalf("pg_ctl stop -m %s: %v\n%s", mode, err, stderr)
		}
		if _, stderr, err := runScrubbedCmd(t, pg.bins.PGCtl, "-D", pg.pgData, "-l", pg.logFile, "-w", "-t", "30", "start"); err != nil {
			t.Fatalf("pg_ctl start after %s stop: %v\n%s", mode, err, stderr)
		}
		ctx := reopenCtx(t)
		for _, role := range []string{RoleApp, RoleWorker, RoleAuthority} {
			db, err := openRoleErr(ctx, pg, role)
			if err != nil {
				t.Fatalf("after %s restart, %s refused: %v", mode, role, err)
			}
			db.Close()
		}
		// The long-lived pool reconnects through the gate too.
		var ok bool
		var err error
		for range 5 {
			if _, err = seed.events.Append(ctx, store.ProtocolEvent{Kind: store.EventKindRunCreated, Text: "after " + mode}); err == nil {
				ok = true
				break
			}
		}
		if !ok {
			t.Fatalf("writer pool did not reconnect after %s restart: %v", mode, err)
		}
	}
	admin2 := pg.openAdmin(t)
	if got := eventEpoch(t, admin2); got != epoch {
		t.Fatalf("event epoch rotated on a healthy restart: %s -> %s", epoch, got)
	}
	if got := schemaEpoch(t, admin2); got != sEpoch {
		t.Fatalf("schema_epoch changed on a healthy restart: %d -> %d", sEpoch, got)
	}
	if n := countRows(t, admin2, `SELECT count(*) FROM qm_core.restore_barriers`); n != 0 {
		t.Fatalf("a healthy restart opened %d barrier(s)", n)
	}
}

// Writer roles fail closed when the barrier schema is not there.
func TestReopenGateRefusesWithoutBarrierSchema(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.openAdmin(t)
	if err := admin.BootstrapRoles(reopenCtx(t)); err != nil {
		t.Fatalf("BootstrapRoles: %v", err)
	}
	_, err := openRoleErr(reopenCtx(t), pg, RoleApp)
	requireBarrierRefusal(t, err, "")
	// Read-only roles are not gated.
	db, err := openRoleErr(reopenCtx(t), pg, RoleBackup)
	if err != nil {
		t.Fatalf("qm_backup must not be gated: %v", err)
	}
	db.Close()
}

// Fence terminates live writer sessions; their pools then reconnect through
// the gate and are refused until release.
func TestReopenFenceTerminatesAndRefusesWriters(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, pg)
	seed.task(t, "fence-1")
	worker := pg.openRole(t, RoleWorker)
	ctx := reopenCtx(t)
	if _, err := worker.Pool().Exec(ctx, `SELECT 1`); err != nil {
		t.Fatalf("worker ping: %v", err)
	}

	r := newTestReopener(t, admin, newReopenJournal(t, pg))
	b, err := r.Fence(ctx, "planned maintenance")
	if err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if b.Reason != BarrierReasonOperator || b.State != BarrierFenced || !reopenBarrierIDRE.MatchString(b.ID) {
		t.Fatalf("unexpected barrier %+v", b)
	}
	again, err := r.Fence(ctx, "again")
	if err != nil || again.ID != b.ID {
		t.Fatalf("second Fence must return the open barrier %s, got %+v, %v", b.ID, again, err)
	}

	for name, db := range map[string]*DB{"app": seed.app, "worker": worker} {
		if _, err := db.Pool().Exec(ctx, "SELECT 1"); err == nil {
			t.Fatalf("%s pooled writer was not disconnected", name)
		}
		if _, err := db.DialDedicated(ctx); !strings.Contains(fmt.Sprint(err), "53300") {
			t.Fatalf("%s dedicated dial did not hit the database connection limit: %v", name, err)
		}
	}
	// This bypasses the driver entirely. Only connection refusal is tested.
	if _, stderr, err := runScrubbedCmd(t, pg.bins.PSQL, "-X", "-h", pg.socketDir, "-p", strconv.Itoa(pg.port), "-U", RoleWorker, "-d", pg.database, "-c", "SELECT 1"); err == nil || !strings.Contains(stderr, "too many connections for database") {
		t.Fatalf("server did not fence the native client: %v %s", err, stderr)
	}

	st, err := r.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.WritersAllowed || st.OpenBarrier == nil || st.OpenBarrier.ID != b.ID || st.WriterSessions != 0 || !st.IncarnationMatches {
		t.Fatalf("unexpected status %+v", st)
	}
}

// AC2: a dump restore that is behind the recorded frontier stays fenced and
// reports exactly what is missing.
func TestReopenRefusesRestoreBehindFrontier(t *testing.T) {
	t.Parallel()
	src := startEphemeralPG(t, pgClusterOpts{})
	admin := src.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, src)
	ctx := reopenCtx(t)
	seed.task(t, "behind-1")
	seed.event(t, "behind-1")
	seed.event(t, "behind-1")
	dumpT := pgDumpArchive(t, src)

	// Acknowledged writes after the dump.
	seed.task(t, "behind-2")
	var last store.ProtocolEvent
	for range 3 {
		last = seed.event(t, "behind-2")
	}
	if _, err := seed.ops.ConsumeTapNonce(ctx, "nonce-after-dump", time.Now().Add(10*time.Minute), time.Now()); err != nil {
		t.Fatalf("consume nonce: %v", err)
	}
	if err := seed.ops.SetAutonomyStopped(ctx, true, time.Now()); err != nil {
		t.Fatalf("stop autonomy: %v", err)
	}

	j := newReopenJournal(t, src)
	r := newTestReopener(t, admin, j)
	if _, err := r.Fence(ctx, "before failure"); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	f, sum, err := r.RecordFrontier(ctx)
	if err != nil {
		t.Fatalf("RecordFrontier: %v", err)
	}
	if f.EventsMaxSeq != last.Seq || len(sum) != 64 || !f.AutonomyStopped {
		t.Fatalf("frontier = max seq %d stopped %v, want %d true", f.EventsMaxSeq, f.AutonomyStopped, last.Seq)
	}

	dst, dstAdmin := restoreInPlace(t, src, dumpT)
	for _, role := range []string{RoleApp, RoleWorker, RoleAuthority} {
		_, err := openRoleErr(ctx, dst, role)
		rb := requireBarrierRefusal(t, err, GateIncarnationChanged)
		if rb.Live == nil || rb.Bound == nil || rb.Live.Equal(*rb.Bound) {
			t.Fatalf("refusal must name both incarnations: %+v", rb)
		}
	}
	// A frontier cannot be re-recorded on the restored copy: that would
	// enroll the loss as the new baseline.
	dr := newTestReopener(t, dstAdmin, j)
	if _, _, err := dr.RecordFrontier(ctx); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("RecordFrontier on a restored incarnation must be refused, got %v", err)
	}

	if _, err := dr.Fence(ctx, "private restore target"); err != nil {
		t.Fatal(err)
	}
	rep, err := dr.Verify(ctx)
	if !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("Verify must refuse a restore behind the frontier, got %v", err)
	}
	if rep.OK || rep.State != BarrierRefused || rep.Uncovered == nil || rep.Events == nil {
		t.Fatalf("unexpected report %+v", rep)
	}
	if rep.Events.MissingFrom != last.Seq-2 || rep.Events.MissingTo != last.Seq {
		t.Fatalf("missing events %d..%d, want %d..%d", rep.Events.MissingFrom, rep.Events.MissingTo, last.Seq-2, last.Seq)
	}
	if rep.Uncovered.EventSeqFrom != last.Seq-2 || rep.Uncovered.EventSeqTo != last.Seq || !rep.Uncovered.To.Equal(f.RecordedAt) {
		t.Fatalf("uncovered interval %+v does not match the frontier", rep.Uncovered)
	}
	differs := map[string]bool{}
	for _, m := range rep.Tables {
		differs[m.Table] = true
	}
	for _, table := range []string{"qm_core.tasks", "qm_core.events", "qm_core.tap_used_nonces", "qm_core.autonomy_config"} {
		if !differs[table] {
			t.Errorf("report does not list %s as differing: %+v", table, rep.Tables)
		}
	}
	st, err := dr.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.OpenBarrier == nil || st.OpenBarrier.State != BarrierRefused || st.OpenBarrier.Reason != BarrierReasonIncarnationChanged || st.WritersAllowed {
		t.Fatalf("restored store must stay fenced with a refused barrier: %+v %+v", st, st.OpenBarrier)
	}
	if _, err := dr.Release(ctx, st.OpenBarrier.ID); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("Release of a refused barrier must fail, got %v", err)
	}
	_, err = openRoleErr(ctx, dst, RoleApp)
	requireBarrierRefusal(t, err, GateBarrierOpen)
}

// fencedFrontierRestore builds the releasable case: writes after a backup at
// T, a fence and frontier at F, and a restore of a copy taken at F (standing
// in for archive recovery to F).
type fencedFrontierRestore struct {
	src, dst           *ephemeralPG
	srcAdmin, dstAdmin *DB
	seed               *reopenSeed
	journal            *ReopenJournal
	frontier           Frontier
	frontierSHA        string
	barrierID          string
	afterBackupEvent   store.ProtocolEvent
	preFenceTapExp     time.Time
}

func newFencedFrontierRestore(t *testing.T) *fencedFrontierRestore {
	t.Helper()
	return newFencedFrontierRestoreWith(t, nil)
}

// newFencedFrontierRestoreWith runs target before the restored target is
// fenced, for restrictions an operator imposes on the target independently.
func newFencedFrontierRestoreWith(t *testing.T, target func(admin *DB, db string)) *fencedFrontierRestore {
	t.Helper()
	x := &fencedFrontierRestore{}
	x.src = startEphemeralPG(t, pgClusterOpts{})
	x.srcAdmin = x.src.migrateAndSeedIdentity(t)
	x.seed = newReopenSeed(t, x.src)
	ctx := reopenCtx(t)
	x.seed.task(t, "fx-1")
	x.seed.event(t, "fx-1")
	_ = pgDumpArchive(t, x.src) // the backup at T

	x.seed.task(t, "fx-2")
	for range 3 {
		x.afterBackupEvent = x.seed.event(t, "fx-2")
	}
	lvl := 5
	now := time.Now().UTC()
	if err := x.seed.ops.SaveAutonomy(ctx, store.AutonomyState{
		Level:    &lvl,
		Leases:   map[string]store.AutonomyLease{"fx-2": {Level: 8, Until: now.Add(4 * time.Hour)}},
		Breakers: map[string]store.AutonomyBreaker{"fx-1": {At: now, Reason: "synthetic failed run"}},
	}); err != nil {
		t.Fatalf("SaveAutonomy: %v", err)
	}
	if _, err := x.seed.ops.ConsumeTapNonce(ctx, "nonce-before-fence", now.Add(reopenTestTapTTL), now); err != nil {
		t.Fatalf("consume nonce: %v", err)
	}
	x.preFenceTapExp = now.Add(reopenTestTapTTL)
	if err := x.seed.ops.SetAutonomyStopped(ctx, true, now); err != nil {
		t.Fatal(err)
	}

	x.journal = newReopenJournal(t, x.src)
	r := newTestReopener(t, x.srcAdmin, x.journal)
	b, err := r.Fence(ctx, "before failure")
	if err != nil {
		t.Fatalf("Fence: %v", err)
	}
	x.barrierID = b.ID
	x.frontier, x.frontierSHA, err = r.RecordFrontier(ctx)
	if err != nil {
		t.Fatalf("RecordFrontier: %v", err)
	}
	copyF := pgDumpArchive(t, x.src)
	x.dst, x.dstAdmin = restoreInPlace(t, x.src, copyF)
	if target != nil {
		target(x.dstAdmin, x.dst.database)
	}
	if _, err := newTestReopener(t, x.dstAdmin, x.journal).Fence(ctx, "private restore target"); err != nil {
		t.Fatal(err)
	}
	return x
}

// AC1 + AC3: a verified release rotates the epoch, bumps schema_epoch, keeps
// event seqs unique, stops autonomy, drops leases, keeps breakers and rejects
// tap nonces from the uncovered window, then lets writers back in.
func TestReopenReleaseAfterFrontierRestore(t *testing.T) {
	t.Parallel()
	x := newFencedFrontierRestore(t)
	ctx := reopenCtx(t)
	_, err := openRoleErr(ctx, x.dst, RoleApp)
	requireBarrierRefusal(t, err, GateBarrierOpen) // the target is fenced at PostgreSQL itself
	// Model a copy missing only safety latches, with every other row at F.
	// Exercise their restoration without consulting a live decision or token.
	if _, err := x.dstAdmin.Pool().Exec(ctx, `UPDATE qm_core.autonomy_config SET stopped=false, stopped_at=NULL WHERE id=1;
		DELETE FROM qm_core.autonomy_breakers WHERE scope='fx-1'`); err != nil {
		t.Fatal(err)
	}

	r := newTestReopener(t, x.dstAdmin, x.journal)
	if _, err := r.Release(ctx, x.barrierID); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("Release before Verify must be refused, got %v", err)
	}
	rep, err := r.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify: %v (%+v)", err, rep)
	}
	if !rep.OK || rep.BarrierID != x.barrierID || rep.FrontierSHA256 != x.frontierSHA {
		t.Fatalf("unexpected verify report %+v", rep)
	}
	if _, err := r.Release(ctx, "rb-0000000000000000"); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("Release naming another barrier must be refused, got %v", err)
	}
	prevSchema := schemaEpoch(t, x.dstAdmin)
	rel, err := r.Release(ctx, x.barrierID)
	if err != nil {
		t.Fatalf("Release: %v", err)
	}

	if rel.EventEpoch == x.frontier.EventEpoch || rel.PreviousEventEpoch != x.frontier.EventEpoch || rel.EventLineage != x.frontier.EventLineage {
		t.Fatalf("epoch not rotated: %+v (frontier epoch %s)", rel, x.frontier.EventEpoch)
	}
	if got := eventEpoch(t, x.dstAdmin); got != rel.EventEpoch {
		t.Fatalf("stored epoch %s != reported %s", got, rel.EventEpoch)
	}
	if got := schemaEpoch(t, x.dstAdmin); got != prevSchema+1 || rel.SchemaEpoch != got {
		t.Fatalf("schema_epoch %d, want %d", got, prevSchema+1)
	}
	for _, c := range []string{"event_epoch_rotated", "schema_epoch_bumped", "event_seq_past_frontier", "autonomy_stopped",
		"autonomy_leases_dropped", "autonomy_breakers_present", "tap_nonce_window_enforced", "incarnation_rebound"} {
		if !strings.Contains(strings.Join(rel.Checks, ","), c) {
			t.Errorf("release did not check %s: %v", c, rel.Checks)
		}
	}
	if !rel.AutonomyStopped || rel.LeasesDropped != 1 || len(rel.BreakersReapplied) != 1 || rel.BreakersReapplied[0] != "fx-1" {
		t.Fatalf("autonomy not failed closed: %+v", rel)
	}
	if rel.TapWindow.End.Before(rel.ReleasedAt) || rel.TapWindow.Start.After(x.frontier.RecordedAt) {
		t.Fatalf("tap window %+v does not cover the frontier through the release", rel.TapWindow)
	}

	// Writers are back, through every path.
	app := x.dst.openRole(t, RoleApp)
	x.dst.openRole(t, RoleWorker)
	x.dst.openRole(t, RoleAuthority)
	ops := NewOpsStore(app, OperationalOptions{})
	ev, err := NewEventStore(app, EventStoreConfig{CursorKeyPath: filepath.Join(t.TempDir(), "cursor.key")})
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()

	// Stop, breakers and leases as the runtime reads them.
	if stopped, err := ops.IsAutonomyStopped(ctx); err != nil || !stopped {
		t.Fatalf("autonomy must be stopped after release: %v %v", stopped, err)
	}
	st, found, err := ops.LoadAutonomy(ctx)
	if err != nil || !found {
		t.Fatalf("LoadAutonomy: %v found=%v", err, found)
	}
	if len(st.Leases) != 0 || st.Breakers["fx-1"].Reason != "synthetic failed run" {
		t.Fatalf("autonomy after release: %+v", st)
	}

	// Tap nonces: a replay of a nonce spent before the fence stays spent; any
	// token minted before the release is refused; one minted after the
	// window is accepted once.
	now := time.Now().UTC()
	for name, exp := range map[string]time.Time{
		"nonce-before-fence":  x.preFenceTapExp,
		"minted-at-release":   rel.ReleasedAt.Add(reopenTestTapTTL),
		"minted-before-fence": x.frontier.RecordedAt.Add(reopenTestTapTTL - time.Second),
	} {
		spent, err := ops.ConsumeTapNonce(ctx, name, exp, now)
		if err != nil || !spent {
			t.Fatalf("tap nonce %s (exp %s) must be refused after release: spent=%v err=%v", name, exp, spent, err)
		}
	}
	fresh := rel.TapWindow.End.Add(reopenTestTapTTL + time.Minute)
	if spent, err := ops.ConsumeTapNonce(ctx, "minted-after-window", fresh, now); err != nil || spent {
		t.Fatalf("a token minted after the window must be accepted: spent=%v err=%v", spent, err)
	}
	if spent, err := ops.ConsumeTapNonce(ctx, "minted-after-window", fresh, now); err != nil || !spent {
		t.Fatalf("its replay must be refused: spent=%v err=%v", spent, err)
	}

	// New events never reuse a frontier seq and carry the new epoch.
	appended, err := ev.Append(ctx, store.ProtocolEvent{Kind: store.EventKindRunCreated, Text: "after release"})
	if err != nil {
		t.Fatalf("append after release: %v", err)
	}
	if appended.Seq <= x.frontier.EventsMaxSeq {
		t.Fatalf("new event seq %d reissues frontier seq %d", appended.Seq, x.frontier.EventsMaxSeq)
	}
	b, err := ev.Bounds(ctx)
	if err != nil || b.Epoch != rel.EventEpoch || b.HighWater < x.afterBackupEvent.Seq {
		t.Fatalf("bounds after release %+v (err %v)", b, err)
	}

	// Idempotent: a second Release reports the same release and journals
	// nothing new.
	before, _ := x.journal.Entries()
	again, err := r.Release(ctx, x.barrierID)
	if err != nil || again.EventEpoch != rel.EventEpoch {
		t.Fatalf("second Release: %+v, %v", again, err)
	}
	after, _ := x.journal.Entries()
	if len(after) != len(before) {
		t.Fatalf("idempotent Release journaled %d new entries", len(after)-len(before))
	}
	if _, err := r.Verify(ctx); !errors.Is(err, ErrNoBarrier) {
		t.Fatalf("Verify with no barrier: %v", err)
	}
	var kinds []string
	for _, e := range after {
		kinds = append(kinds, e.Kind)
	}
	if got := strings.Join(kinds, ","); got != "fence,frontier,release_intent,released" {
		t.Fatalf("journal kinds = %s", got)
	}
}

// A frontier stops counting once writers were released after it: restoring a
// copy taken at the frontier is then behind writes nobody recorded.
func TestReopenRefusesFrontierReleasedBeforeRestore(t *testing.T) {
	t.Parallel()
	src := startEphemeralPG(t, pgClusterOpts{})
	admin := src.migrateAndSeedIdentity(t)
	seed := newReopenSeed(t, src)
	ctx := reopenCtx(t)
	seed.task(t, "stale-1")
	seed.event(t, "stale-1")

	j := newReopenJournal(t, src)
	r := newTestReopener(t, admin, j)
	b, err := r.Fence(ctx, "planned")
	if err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if _, _, err := r.RecordFrontier(ctx); err != nil {
		t.Fatalf("RecordFrontier: %v", err)
	}
	copyF := pgDumpArchive(t, src)
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("Verify on the live incarnation: %v", err)
	}
	if _, err := r.Release(ctx, b.ID); err != nil {
		t.Fatalf("Release on the live incarnation: %v", err)
	}
	// Writers resume and acknowledge more work.
	app := src.openRole(t, RoleApp)
	if _, err := app.Pool().Exec(ctx, `INSERT INTO qm_core.tasks (id, title) VALUES ('stale-2', 'after release')`); err != nil {
		t.Fatalf("write after release: %v", err)
	}

	_, dstAdmin := restoreInPlace(t, src, copyF)
	rep, err := newTestReopener(t, dstAdmin, j).Verify(ctx)
	if !errors.Is(err, ErrReopenRefused) || !strings.Contains(strings.Join(rep.Failures, ";"), ErrFrontierStale.Error()) {
		t.Fatalf("Verify must refuse a frontier released before the restore, got %v (%+v)", err, rep)
	}
}

func TestReopenRefusesMissingOrForeignFrontier(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	admin := pg.migrateAndSeedIdentity(t)
	ctx := reopenCtx(t)
	j := newReopenJournal(t, pg)
	r := newTestReopener(t, admin, j)
	if _, err := r.Fence(ctx, ""); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	rep, err := r.Verify(ctx)
	if !errors.Is(err, ErrReopenRefused) || !strings.Contains(strings.Join(rep.Failures, ";"), ErrFrontierMissing.Error()) {
		t.Fatalf("Verify without a frontier must refuse, got %v %+v", err, rep)
	}
	// A frontier for another installation does not count.
	foreign := Frontier{V: FrontierVersion, Kind: FrontierKindFencedSnapshot, InstallationID: "inst-other", HistoryLineage: "lin-other",
		BarrierID: "rb-00000000000000aa", RecordedAt: time.Now().UTC(), Incarnation: Incarnation{SystemIdentifier: "1", TimelineID: 1, AnchorOID: 1},
		SchemaHead: 7, Tables: map[string]TableDigest{"qm_core.tasks": {SHA256: strings.Repeat("0", 64)}}}
	sum, _ := foreign.SHA256()
	if _, err := j.Append(ReopenJournalEntry{Kind: JournalFence, InstallationID: foreign.InstallationID, BarrierID: foreign.BarrierID, Incarnation: &foreign.Incarnation}); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Append(ReopenJournalEntry{Kind: JournalFrontier, InstallationID: "inst-other", BarrierID: foreign.BarrierID, Incarnation: &foreign.Incarnation, FrontierSHA256: sum, Frontier: &foreign}); err != nil {
		t.Fatalf("append foreign frontier: %v", err)
	}
	if _, err := r.Verify(ctx); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("Verify with only a foreign frontier must refuse, got %v", err)
	}
	if _, err := NewReopener(admin, ReopenOptions{}); err != nil {
		t.Fatal(err)
	}
	noJournal, _ := NewReopener(admin, ReopenOptions{TapTokenTTL: time.Minute})
	if _, err := noJournal.Verify(ctx); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Verify without a journal: %v", err)
	}
	noTTL, _ := NewReopener(admin, ReopenOptions{Journal: j})
	if _, err := noTTL.Release(ctx, "rb-0000000000000000"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Release without a tap TTL: %v", err)
	}
	// Writers stay out the whole time.
	_, err = openRoleErr(ctx, pg, RoleApp)
	requireBarrierRefusal(t, err, GateBarrierOpen)
}

// The maintenance path refuses non-admin roles.
func TestReopenMaintenanceRequiresAdmin(t *testing.T) {
	t.Parallel()
	pg := startEphemeralPG(t, pgClusterOpts{})
	pg.migrateAndSeedIdentity(t)
	backup := pg.openRole(t, RoleBackup)
	r := newTestReopener(t, backup, newReopenJournal(t, pg))
	if _, err := r.Fence(reopenCtx(t), ""); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("Fence as qm_backup must be refused, got %v", err)
	}
	st, err := r.Status(reopenCtx(t))
	if err != nil || !st.WritersAllowed {
		t.Fatalf("read-only Status as qm_backup: %+v %v", st, err)
	}
}

type failingHook struct {
	name       string
	failApply  bool
	failVerify bool
	applied    int
}

func (h *failingHook) Name() string { return h.name }
func (h *failingHook) VerifyRestore(_ context.Context, _ pgx.Tx, _ RestoreHookInput) error {
	if h.failVerify {
		return errors.New("synthetic verify refusal")
	}
	return nil
}
func (h *failingHook) ApplyRestore(ctx context.Context, tx pgx.Tx, in RestoreHookInput) error {
	if in.EventEpoch == "" || in.EventEpoch == in.PreviousEventEpoch {
		return fmt.Errorf("hook saw an unrotated epoch %+v", in)
	}
	h.applied++
	if h.failApply {
		// A failure rolls back staged writes, including hooks' writes.
		if _, err := tx.Exec(ctx, `INSERT INTO qm_core.autonomy_breakers (scope, at, reason) VALUES ('hook-scope', now(), 'hook')`); err != nil {
			return err
		}
		return errors.New("synthetic crash mid-release")
	}
	return nil
}

// A failure anywhere inside the release (here: a hook after the epoch was
// rotated) rolls every effect back, keeps writers fenced, and the release can
// be retried on the same incarnation.
func TestReopenReleaseRollsBackAndRetries(t *testing.T) {
	t.Parallel()
	x := newFencedFrontierRestore(t)
	ctx := reopenCtx(t)
	hook := &failingHook{name: "synthetic", failApply: true}
	r := newTestReopener(t, x.dstAdmin, x.journal, hook)
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	epoch, sEpoch := eventEpoch(t, x.dstAdmin), schemaEpoch(t, x.dstAdmin)
	if _, err := r.Release(ctx, x.barrierID); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("Release with a failing hook must be refused, got %v", err)
	}
	if hook.applied != 1 {
		t.Fatalf("hook ran %d times", hook.applied)
	}
	if eventEpoch(t, x.dstAdmin) != epoch || schemaEpoch(t, x.dstAdmin) != sEpoch {
		t.Fatal("a failed release left the epoch or schema_epoch changed")
	}
	if n := countRows(t, x.dstAdmin, `SELECT count(*) FROM qm_core.autonomy_breakers WHERE scope = 'hook-scope'`); n != 0 {
		t.Fatal("a failed release kept a hook write")
	}
	if n := countRows(t, x.dstAdmin, `SELECT count(*) FROM qm_core.tap_nonce_windows`); n != 0 {
		t.Fatal("a failed release kept the tap window")
	}
	if n := countRows(t, x.dstAdmin, `SELECT count(*) FROM qm_core.restore_barriers WHERE state = 'verified'`); n != 1 {
		t.Fatal("a failed release changed the barrier state")
	}
	_, err := openRoleErr(ctx, x.dst, RoleApp)
	requireBarrierRefusal(t, err, GateBarrierOpen)

	hook.failApply = false
	rel, err := r.Release(ctx, x.barrierID)
	if err != nil {
		t.Fatalf("retried Release: %v", err)
	}
	if len(rel.Hooks) != 1 || rel.Hooks[0] != "synthetic" {
		t.Fatalf("hooks in report: %v", rel.Hooks)
	}
	x.dst.openRole(t, RoleApp)
}

// A refusing VerifyRestore hook keeps the barrier refused.
func TestReopenHookCanRefuseVerification(t *testing.T) {
	t.Parallel()
	x := newFencedFrontierRestore(t)
	r := newTestReopener(t, x.dstAdmin, x.journal, &failingHook{name: "refuses", failVerify: true})
	rep, err := r.Verify(reopenCtx(t))
	if !errors.Is(err, ErrReopenRefused) || len(rep.Hooks) != 1 || rep.Hooks[0].OK || rep.State != BarrierRefused {
		t.Fatalf("a refusing hook must refuse verification: %v %+v", err, rep)
	}
	if _, err := r.Release(reopenCtx(t), x.barrierID); !errors.Is(err, ErrReopenRefused) {
		t.Fatalf("Release after a refused verification must fail, got %v", err)
	}
}

// Concurrent releases serialize on the reopen lock: exactly one performs the
// release and the other reports it.
func TestReopenConcurrentRelease(t *testing.T) {
	t.Parallel()
	x := newFencedFrontierRestore(t)
	ctx := reopenCtx(t)
	r := newTestReopener(t, x.dstAdmin, x.journal)
	if _, err := r.Verify(ctx); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	type result struct {
		rep ReleaseReport
		err error
	}
	const n = 4
	results := make(chan result, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep, err := r.Release(ctx, x.barrierID)
			results <- result{rep: rep, err: err}
		}()
	}
	wg.Wait()
	close(results)
	var epoch string
	for res := range results {
		if res.err != nil {
			t.Fatalf("release: %v", res.err)
		}
		if epoch == "" {
			epoch = res.rep.EventEpoch
		}
		if res.rep.EventEpoch != epoch {
			t.Fatalf("releases disagree on the epoch: %s vs %s", res.rep.EventEpoch, epoch)
		}
	}
	if n := countRows(t, x.dstAdmin, `SELECT count(*) FROM qm_core.tap_nonce_windows`); n != 1 {
		t.Fatalf("%d tap windows recorded", n)
	}
	entries, err := x.journal.Entries()
	if err != nil {
		t.Fatal(err)
	}
	var intents, released int
	for _, e := range entries {
		switch e.Kind {
		case JournalReleaseIntent:
			intents++
		case JournalReleased:
			released++
		}
	}
	if intents != 1 || released != 1 {
		t.Fatalf("journal has %d intents and %d releases", intents, released)
	}
}

func TestReopenJournalDurabilityAndValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pgdata := filepath.Join(dir, "pgdata")
	if _, err := OpenReopenJournal(filepath.Join(pgdata, "journal.jsonl"), pgdata); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("journal inside PGDATA must be refused, got %v", err)
	}
	if _, err := OpenReopenJournal("relative/journal.jsonl"); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("relative journal path must be refused, got %v", err)
	}
	path := filepath.Join(dir, "j", "journal.jsonl")
	j, err := OpenReopenJournal(path, pgdata)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := j.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("missing journal: %v %v", entries, err)
	}
	inc := Incarnation{SystemIdentifier: "1", TimelineID: 1, AnchorOID: 2}
	for range 2 {
		if _, err := j.Append(ReopenJournalEntry{Kind: JournalFence, InstallationID: "inst", BarrierID: "rb-0000000000000001", Incarnation: &inc}); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("journal mode %v", fi.Mode())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A torn tail can be a release decision; never infer or repair it.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"seq":3,"kind":"rel`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := j.Entries(); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("torn tail: %v", err)
	}
	if _, err := j.Append(ReopenJournalEntry{Kind: JournalFence, InstallationID: "inst"}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("append after torn tail: %v", err)
	}
	// Corruption in the middle fails closed, too.
	corrupt := strings.Replace(string(raw), `"seq":2`, `"seq":9`, 1)
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Entries(); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("out-of-order seq must fail closed, got %v", err)
	}
	if _, err := j.Append(ReopenJournalEntry{Kind: JournalFence, InstallationID: "inst"}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("append to a corrupt journal must fail, got %v", err)
	}
	// A tampered frontier does not match its digest.
	fr := Frontier{V: 1, Kind: FrontierKindFencedSnapshot, InstallationID: "inst", HistoryLineage: "lin", BarrierID: "rb-0000000000000001",
		RecordedAt: time.Now().UTC(), Incarnation: inc, SchemaHead: 7, Tables: map[string]TableDigest{"qm_core.tasks": {Rows: 1, SHA256: strings.Repeat("a", 64)}}}
	sum, _ := fr.SHA256()
	path2 := filepath.Join(dir, "j2.jsonl")
	j2, _ := OpenReopenJournal(path2)
	if _, err := j2.Append(ReopenJournalEntry{Kind: JournalFence, InstallationID: "inst", BarrierID: fr.BarrierID, Incarnation: &inc}); err != nil {
		t.Fatal(err)
	}
	if _, err := j2.Append(ReopenJournalEntry{Kind: JournalFrontier, InstallationID: "inst", BarrierID: fr.BarrierID, Incarnation: &inc, FrontierSHA256: sum, Frontier: &fr}); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path2)
	if err := os.WriteFile(path2, []byte(strings.Replace(string(raw), `"rows":1`, `"rows":2`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := j2.Entries(); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("tampered frontier must fail closed, got %v", err)
	}
	// A world-readable journal is refused.
	if err := os.Chmod(path2, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenReopenJournal(path2); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("0644 journal must be refused, got %v", err)
	}
}

func TestReopenFrontierFreshness(t *testing.T) {
	t.Parallel()
	a := Incarnation{SystemIdentifier: "1", TimelineID: 1, AnchorOID: 10}
	b := Incarnation{SystemIdentifier: "2", TimelineID: 1, AnchorOID: 11}
	fr := &Frontier{RecordedAt: time.Now()}
	base := []ReopenJournalEntry{
		{Kind: JournalFence, InstallationID: "i", BarrierID: "rb-1"},
		{Kind: JournalFrontier, InstallationID: "i", BarrierID: "rb-1", Frontier: fr},
	}
	with := func(extra ...ReopenJournalEntry) []ReopenJournalEntry {
		return append(append([]ReopenJournalEntry{}, base...), extra...)
	}
	cases := []struct {
		name    string
		entries []ReopenJournalEntry
		live    Incarnation
		open    string
		stale   bool
	}{
		{"fresh", with(), b, "rb-1", false},
		{"other installation released", with(ReopenJournalEntry{Kind: JournalReleased, InstallationID: "j", BarrierID: "rb-9", Incarnation: &a}), b, "rb-1", false},
		{"uncertain release here", with(ReopenJournalEntry{Kind: JournalReleaseIntent, InstallationID: "i", BarrierID: "rb-1", Incarnation: &b}), b, "rb-1", true},
		{"released on the old incarnation", with(ReopenJournalEntry{Kind: JournalReleaseIntent, InstallationID: "i", BarrierID: "rb-1", Incarnation: &a}), b, "rb-1", true},
		{"completed release", with(ReopenJournalEntry{Kind: JournalReleased, InstallationID: "i", BarrierID: "rb-1", Incarnation: &b}), b, "rb-1", true},
		{"intent for another barrier", with(ReopenJournalEntry{Kind: JournalReleaseIntent, InstallationID: "i", BarrierID: "rb-2", Incarnation: &b}), b, "rb-1", true},
		{"intent without incarnation", with(ReopenJournalEntry{Kind: JournalReleaseIntent, InstallationID: "i", BarrierID: "rb-1"}), b, "rb-1", true},
	}
	for _, tc := range cases {
		err := checkFrontierFresh(tc.entries, 1, tc.live, tc.open)
		if tc.stale != errors.Is(err, ErrFrontierStale) {
			t.Errorf("%s: got %v, stale=%v", tc.name, err, tc.stale)
		}
	}
	if _, _, err := latestFrontier(base, "other"); !errors.Is(err, ErrFrontierMissing) {
		t.Errorf("latestFrontier for another installation: %v", err)
	}
}
