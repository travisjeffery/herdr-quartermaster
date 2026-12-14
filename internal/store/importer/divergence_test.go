package importer_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/importer"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func resetClusterForDivergence(t *testing.T) {
	t.Helper()
	testCluster.reset(t)
	ctx := context.Background()
	if _, err := testCluster.adminDB.Pool().Exec(ctx, `TRUNCATE qm_core.tap_nonce_windows, qm_core.restore_barriers CASCADE`); err != nil {
		t.Fatalf("truncate barrier tables: %v", err)
	}
}

func importFixtureForDivergence(t *testing.T) fullFixture {
	t.Helper()
	resetClusterForDivergence(t)
	fx := buildFullLegacyFixture(t)
	ctx := context.Background()
	rep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromBeads:      fx.beadsDir,
		FromState:      fx.stateDir,
		FromSnapshot:   true,
		InstallationID: fx.installationID,
		HistoryLineage: fx.historyLineage,
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    fx.reader,
		Now:            func() time.Time { return fx.now },
	})
	if err != nil || !rep.OK || !rep.Committed || !rep.Verified {
		t.Fatalf("baseline import failed: err=%v rep=%+v", err, rep)
	}
	return fx
}

func TestDivergenceSchemaCoverage(t *testing.T) {
	ctx := context.Background()
	rows, err := testCluster.adminDB.Pool().Query(ctx, `
		SELECT table_schema || '.' || table_name
		FROM information_schema.tables
		WHERE table_type = 'BASE TABLE'
		  AND table_schema IN ('qm_core', 'qm_auth')
		ORDER BY 1 ASC`)
	if err != nil {
		t.Fatalf("query information_schema.tables: %v", err)
	}
	defer rows.Close()

	liveTables := map[string]bool{}
	for rows.Next() {
		var fq string
		if err := rows.Scan(&fq); err != nil {
			t.Fatal(err)
		}
		liveTables[fq] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	covered := importer.DivergenceCoveredTables()
	infra := map[string]bool{}
	for _, tbl := range importer.DivergenceInfraTables() {
		infra[tbl] = true
		if !liveTables[tbl] {
			t.Errorf("infra metadata table %s does not exist in migrated schema", tbl)
		}
	}
	for tbl := range covered {
		if !liveTables[tbl] {
			t.Errorf("divergence-covered table %s does not exist in migrated schema", tbl)
		}
		if infra[tbl] {
			t.Errorf("table %s listed in both covered domains and infra metadata", tbl)
		}
	}
	for tbl := range liveTables {
		if !infra[tbl] && len(covered[tbl]) == 0 {
			t.Errorf("live table %s is not covered by any divergence domain or infra metadata allowlist", tbl)
		}
	}
}

func TestDetectDivergenceCleanBaselineRolesAndFailClosed(t *testing.T) {
	fx := importFixtureForDivergence(t)
	ctx := context.Background()

	// 1. Clean baseline as default cluster admin role.
	rep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:   fx.beadsDir,
		FromState:   fx.stateDir,
		BeadsReader: fx.reader,
	})
	if err != nil {
		t.Fatalf("DetectDivergence clean baseline: %v", err)
	}
	if !rep.OK || rep.HasSubstantiveDrift || rep.HasAllowlistedNoise {
		t.Fatalf("expected zero divergence on clean baseline, got OK=%v sub=%+v noise=%+v",
			rep.OK, rep.SubstantiveDomains, rep.AllowlistedDomains)
	}
	if !rep.Baseline.BaselineParityVerified || !rep.Baseline.BeadsFingerprintMatch || !rep.Baseline.StateFingerprintMatch {
		t.Fatalf("expected verified baseline fingerprints & parity: %+v", rep.Baseline)
	}
	if got, want := len(rep.Domains), len(importer.AllDivergenceDomains()); got != want {
		t.Fatalf("inspected domains = %d, want %d", got, want)
	}
	if !slices.Equal(rep.Allowlist, importer.DefaultNoiseAllowlistDomains()) {
		t.Fatalf("default allowlist = %v, want %v", rep.Allowlist, importer.DefaultNoiseAllowlistDomains())
	}

	// 2. Strictly read-only qm_backup role succeeds with identical clean verdict.
	backupDB := testCluster.openRole(t, postgres.RoleBackup)
	backupRep, err := importer.DetectDivergence(ctx, backupDB, importer.DivergenceOptions{
		FromBeads:   fx.beadsDir,
		FromState:   fx.stateDir,
		BeadsReader: fx.reader,
	})
	if err != nil {
		t.Fatalf("DetectDivergence as qm_backup: %v", err)
	}
	if !backupRep.OK || backupRep.Role != postgres.RoleBackup || backupRep.HasSubstantiveDrift || backupRep.HasAllowlistedNoise {
		t.Fatalf("unexpected qm_backup report: %+v", backupRep)
	}

	// 3. Roles lacking qm_auth read access fail closed (never silently skip qm_auth).
	for _, role := range []string{postgres.RoleApp, postgres.RoleReadOnly} {
		roleDB := testCluster.openRole(t, role)
		if _, err := importer.DetectDivergence(ctx, roleDB, importer.DivergenceOptions{
			FromBeads:   fx.beadsDir,
			FromState:   fx.stateDir,
			BeadsReader: fx.reader,
		}); !errors.Is(err, store.ErrUnauthorized) {
			t.Fatalf("DetectDivergence as %s err = %v, want store.ErrUnauthorized", role, err)
		}
	}

	// 4. Unknown allowlist domain fails closed.
	if _, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:    fx.beadsDir,
		FromState:    fx.stateDir,
		BeadsReader:  fx.reader,
		AllowDomains: []string{"nonexistent_domain"},
	}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("unknown allowlist domain err = %v, want ErrInvalidInput", err)
	}

	// 5. Copied offline snapshot with altered file mtimes fails without --from-snapshot,
	// succeeds with FromSnapshot=true, and still fails on semantic content change.
	snapState := filepath.Join(t.TempDir(), "state-copy")
	copyDirTree(t, fx.stateDir, snapState)
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(filepath.Join(snapState, "state.json"), future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:   fx.beadsDir,
		FromState:   snapState,
		BeadsReader: fx.reader,
	}); !errors.Is(err, importer.ErrBaselineMismatch) {
		t.Fatalf("altered mtime without FromSnapshot err = %v, want ErrBaselineMismatch", err)
	}
	snapRep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:    fx.beadsDir,
		FromState:    snapState,
		FromSnapshot: true,
		BeadsReader:  fx.reader,
	})
	if err != nil || !snapRep.OK || !snapRep.Baseline.BaselineParityVerified || snapRep.Baseline.StateFingerprintMatch {
		t.Fatalf("FromSnapshot clean copy unexpected result: err=%v rep=%+v", err, snapRep.Baseline)
	}
	// Mutate semantic content in copied snapshot (remove autonomy-off latch) -> must still fail closed with ErrBaselineMismatch.
	if err := os.Remove(filepath.Join(snapState, "autonomy-off")); err != nil {
		t.Fatal(err)
	}
	if _, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:    fx.beadsDir,
		FromState:    snapState,
		FromSnapshot: true,
		BeadsReader:  fx.reader,
	}); !errors.Is(err, importer.ErrBaselineMismatch) {
		t.Fatalf("semantically mutated snapshot with FromSnapshot err = %v, want ErrBaselineMismatch", err)
	}

	// 6. store_identity.schema_epoch drift fails closed with ErrBaselineMismatch.
	if _, err := testCluster.adminDB.Pool().Exec(ctx, `UPDATE qm_core.store_identity SET schema_epoch = schema_epoch + 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:   fx.beadsDir,
		FromState:   fx.stateDir,
		BeadsReader: fx.reader,
	}); !errors.Is(err, importer.ErrBaselineMismatch) {
		t.Fatalf("bumped schema_epoch err = %v, want ErrBaselineMismatch", err)
	}

	// 7. Unverified import run and empty store fail closed with ErrNoVerifiedImportBaseline.
	if _, err := testCluster.adminDB.Pool().Exec(ctx, `UPDATE qm_core.store_import_runs SET verified = FALSE`); err != nil {
		t.Fatal(err)
	}
	if _, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:   fx.beadsDir,
		FromState:   fx.stateDir,
		BeadsReader: fx.reader,
	}); !errors.Is(err, importer.ErrNoVerifiedImportBaseline) {
		t.Fatalf("unverified store_import_runs err = %v, want ErrNoVerifiedImportBaseline", err)
	}

	resetClusterForDivergence(t)
	if _, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:   fx.beadsDir,
		FromState:   fx.stateDir,
		BeadsReader: fx.reader,
	}); !errors.Is(err, importer.ErrNoVerifiedImportBaseline) {
		t.Fatalf("empty DB err = %v, want ErrNoVerifiedImportBaseline", err)
	}
}

func TestDetectDivergenceNoiseAllowlistAndVerifyOnlyNegative(t *testing.T) {
	ctx := context.Background()

	// Part A: Baseline WITH existing ticker_meta + source_health.
	fx := importFixtureForDivergence(t)
	appDB := testCluster.openRole(t, postgres.RoleApp)
	ops := postgres.NewOpsStore(appDB, postgres.OperationalOptions{})

	hbTime := fx.now.Add(5 * time.Minute)
	if err := ops.SaveTickerHeartbeat(ctx, store.TickerHeartbeat{
		LastTick:  hbTime,
		Intervals: &store.TickerIntervals{Tick: 15 * time.Second, GH: 60 * time.Second, Verify: 5 * time.Minute},
	}); err != nil {
		t.Fatalf("SaveTickerHeartbeat: %v", err)
	}
	shState, err := ops.LoadSourceHealth(ctx)
	if err != nil {
		t.Fatalf("LoadSourceHealth: %v", err)
	}
	shState.Sources["pg_backup"] = store.SourceHealth{
		Source:   "pg_backup",
		State:    store.SourceStateHealthy,
		LastOKAt: &hbTime,
	}
	if err := ops.SaveSourceHealth(ctx, shState); err != nil {
		t.Fatalf("SaveSourceHealth: %v", err)
	}

	// Verify that naive `store import --verify-only` fails on these post-start writes,
	// whereas `DetectDivergence` allows them explicitly and reports them separately.
	verRep, verErr := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromBeads:      fx.beadsDir,
		FromState:      fx.stateDir,
		VerifyOnly:     true,
		InstallationID: fx.installationID,
		HistoryLineage: fx.historyLineage,
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    fx.reader,
	})
	if !errors.Is(verErr, importer.ErrParityMismatch) || verRep.OK || verRep.Verified {
		t.Fatalf("expected verify-only to fail with ErrParityMismatch after noise writes, got err=%v rep=%+v", verErr, verRep)
	}

	rep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:   fx.beadsDir,
		FromState:   fx.stateDir,
		BeadsReader: fx.reader,
	})
	if err != nil {
		t.Fatalf("DetectDivergence with noise: %v", err)
	}
	if !rep.OK || rep.HasSubstantiveDrift || !rep.HasAllowlistedNoise {
		t.Fatalf("expected OK=true with allowlisted noise only, got OK=%v sub=%+v noise=%+v",
			rep.OK, rep.SubstantiveDomains, rep.AllowlistedDomains)
	}
	if !slices.Equal(rep.Summary.AllowlistedDivergedNames, []string{"ticker_heartbeat", "source_health"}) {
		t.Fatalf("allowlisted diverged = %v, want [ticker_heartbeat source_health]", rep.Summary.AllowlistedDivergedNames)
	}
	if rep.AllowlistedDomains[0].UpdatedCount != 1 || !slices.Equal(rep.AllowlistedDomains[0].Updated, []string{"1"}) {
		t.Fatalf("ticker_heartbeat divergence = %+v", rep.AllowlistedDomains[0])
	}
	if rep.AllowlistedDomains[1].CreatedCount != 1 || !slices.Equal(rep.AllowlistedDomains[1].Created, []string{"pg_backup"}) {
		t.Fatalf("source_health divergence = %+v", rep.AllowlistedDomains[1])
	}

	// Disabling default allowlist elevates noise domains into substantive divergence.
	strictRep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:          fx.beadsDir,
		FromState:          fx.stateDir,
		BeadsReader:        fx.reader,
		NoDefaultAllowlist: true,
	})
	if err != nil {
		t.Fatalf("DetectDivergence NoDefaultAllowlist: %v", err)
	}
	if strictRep.OK || !strictRep.HasSubstantiveDrift || strictRep.HasAllowlistedNoise {
		t.Fatalf("expected substantive drift when NoDefaultAllowlist=true, got %+v", strictRep.Summary)
	}
	if !slices.Equal(strictRep.Summary.SubstantiveDivergedNames, []string{"ticker_heartbeat", "source_health"}) {
		t.Fatalf("strict substantive names = %v, want [ticker_heartbeat source_health]", strictRep.Summary.SubstantiveDivergedNames)
	}

	// Add one substantive write (memories) alongside noise -> clearly separated.
	ts, err := postgres.NewTaskStore(appDB, postgres.TaskStoreOptions{Actor: "tester"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.RememberMemory(ctx, "post.cutover.key", "new-value", "tester"); err != nil {
		t.Fatalf("RememberMemory: %v", err)
	}
	mixedRep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:   fx.beadsDir,
		FromState:   fx.stateDir,
		BeadsReader: fx.reader,
	})
	if err != nil {
		t.Fatalf("DetectDivergence mixed: %v", err)
	}
	if mixedRep.OK || !mixedRep.HasSubstantiveDrift || !mixedRep.HasAllowlistedNoise {
		t.Fatalf("expected both substantive drift and allowlisted noise: %+v", mixedRep.Summary)
	}
	if !slices.Equal(mixedRep.Summary.SubstantiveDivergedNames, []string{"memories"}) {
		t.Fatalf("substantive names = %v, want [memories]", mixedRep.Summary.SubstantiveDivergedNames)
	}
	if !slices.Equal(mixedRep.Summary.AllowlistedDivergedNames, []string{"ticker_heartbeat", "source_health"}) {
		t.Fatalf("allowlisted names = %v, want [ticker_heartbeat source_health]", mixedRep.Summary.AllowlistedDivergedNames)
	}
	if !slices.Equal(mixedRep.SubstantiveDomains[0].Created, []string{"post.cutover.key"}) {
		t.Fatalf("memories created = %v, want [post.cutover.key]", mixedRep.SubstantiveDomains[0].Created)
	}

	// Part B: Baseline WITHOUT ticker_meta -> SaveTickerHeartbeat inserts row id=1
	// with default state_json='{}'; must ONLY report ticker_heartbeat, NEVER ticker_state.
	resetClusterForDivergence(t)
	emptyState := t.TempDir()
	emptyBeads := t.TempDir()
	emptyReader := &fixtureBeadsReader{beadsDir: emptyBeads, data: importer.BeadsData{BackendMode: "fixture"}}
	now := time.Now().UTC().Truncate(time.Second)
	impRep, err := importer.Import(ctx, testCluster.adminDB, importer.Options{
		FromBeads:      emptyBeads,
		FromState:      emptyState,
		FromSnapshot:   true,
		InstallationID: testCluster.installationID,
		HistoryLineage: "lin-empty-ticker",
		ExpectedPGData: testCluster.pgData,
		BeadsReader:    emptyReader,
		Now:            func() time.Time { return now },
	})
	if err != nil || !impRep.OK {
		t.Fatalf("empty import: err=%v rep=%+v", err, impRep)
	}
	if err := ops.SaveTickerHeartbeat(ctx, store.TickerHeartbeat{LastTick: now.Add(time.Minute)}); err != nil {
		t.Fatalf("SaveTickerHeartbeat on empty baseline: %v", err)
	}
	hbOnlyRep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
		FromBeads:   emptyBeads,
		FromState:   emptyState,
		BeadsReader: emptyReader,
	})
	if err != nil {
		t.Fatalf("DetectDivergence heartbeat-only on empty baseline: %v", err)
	}
	if !hbOnlyRep.OK || hbOnlyRep.HasSubstantiveDrift || !slices.Equal(hbOnlyRep.Summary.AllowlistedDivergedNames, []string{"ticker_heartbeat"}) {
		t.Fatalf("expected ONLY ticker_heartbeat noise, got OK=%v sub=%v noise=%v",
			hbOnlyRep.OK, hbOnlyRep.Summary.SubstantiveDivergedNames, hbOnlyRep.Summary.AllowlistedDivergedNames)
	}
}

func TestDetectDivergenceCreateUpdateDeleteAccuracy(t *testing.T) {
	ctx := context.Background()

	t.Run("keyed domain create update delete", func(t *testing.T) {
		fx := importFixtureForDivergence(t)
		pool := testCluster.adminDB.Pool()
		if _, err := pool.Exec(ctx, `INSERT INTO qm_core.memories (key, value, updated_by) VALUES ('mem-created', 'v', 'op')`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE qm_core.memories SET value = 'mutated' WHERE key = 'build.go'`); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM qm_core.memories WHERE key = 'pg.durability'`); err != nil {
			t.Fatal(err)
		}
		rep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
			FromBeads:   fx.beadsDir,
			FromState:   fx.stateDir,
			BeadsReader: fx.reader,
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || !slices.Equal(rep.Summary.SubstantiveDivergedNames, []string{"memories"}) {
			t.Fatalf("unexpected substantive domains: %v", rep.Summary.SubstantiveDivergedNames)
		}
		d := rep.SubstantiveDomains[0]
		if !slices.Equal(d.Created, []string{"mem-created"}) ||
			!slices.Equal(d.Updated, []string{"build.go"}) ||
			!slices.Equal(d.Deleted, []string{"pg.durability"}) {
			t.Fatalf("unexpected memories diff: created=%v updated=%v deleted=%v", d.Created, d.Updated, d.Deleted)
		}
	})

	t.Run("outbox_messages detects delivery update and new delivered message", func(t *testing.T) {
		fx := importFixtureForDivergence(t)
		pool := testCluster.adminDB.Pool()
		// Mark an existing pending message delivered AND insert a brand-new already-delivered message.
		if _, err := pool.Exec(ctx, `UPDATE qm_core.outbox_messages SET delivered_at = $1 WHERE id = (SELECT min(id) FROM qm_core.outbox_messages)`, fx.now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO qm_core.outbox_messages (host, agent_name, kind, body, delivered_at) VALUES ('local', 'new-agent', 'brief', 'done', $1)`, fx.now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		rep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
			FromBeads:   fx.beadsDir,
			FromState:   fx.stateDir,
			BeadsReader: fx.reader,
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || !slices.Equal(rep.Summary.SubstantiveDivergedNames, []string{"outbox_messages"}) {
			t.Fatalf("unexpected substantive domains: %v", rep.Summary.SubstantiveDivergedNames)
		}
		d := rep.SubstantiveDomains[0]
		if d.CreatedCount != 1 || d.UpdatedCount != 1 || d.DeletedCount != 0 {
			t.Fatalf("outbox_messages counts = +%d ~%d -%d, want +1 ~1 -0 (detail: %+v)",
				d.CreatedCount, d.UpdatedCount, d.DeletedCount, d)
		}
	})

	t.Run("ordered domain create update delete", func(t *testing.T) {
		fx := importFixtureForDivergence(t)
		pool := testCluster.adminDB.Pool()
		// Insert a new journal entry -> created=1.
		if _, err := pool.Exec(ctx, `INSERT INTO qm_core.journal_entries (at, kind, class, action, pass, text) VALUES ($1, 'auto', 2, 'push', true, 'post-cutover')`, fx.now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		rep, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
			FromBeads:   fx.beadsDir,
			FromState:   fx.stateDir,
			BeadsReader: fx.reader,
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || !slices.Equal(rep.Summary.SubstantiveDivergedNames, []string{"journal_entries"}) {
			t.Fatalf("create journal: got %v", rep.Summary.SubstantiveDivergedNames)
		}
		if d := rep.SubstantiveDomains[0]; d.CreatedCount != 1 || d.UpdatedCount != 0 || d.DeletedCount != 0 {
			t.Fatalf("create journal counts = %+v", d)
		}

		// Delete the inserted entry and update an existing one -> updated=1.
		fx = importFixtureForDivergence(t)
		if _, err := pool.Exec(ctx, `UPDATE qm_core.journal_entries SET text = 'mutated' WHERE id = (SELECT min(id) FROM qm_core.journal_entries)`); err != nil {
			t.Fatal(err)
		}
		rep, err = importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
			FromBeads:   fx.beadsDir,
			FromState:   fx.stateDir,
			BeadsReader: fx.reader,
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || !slices.Equal(rep.Summary.SubstantiveDivergedNames, []string{"journal_entries"}) {
			t.Fatalf("update journal: got %v", rep.Summary.SubstantiveDivergedNames)
		}
		if d := rep.SubstantiveDomains[0]; d.CreatedCount != 0 || d.UpdatedCount != 1 || d.DeletedCount != 0 {
			t.Fatalf("update journal counts = %+v", d)
		}

		// Delete one existing journal entry -> deleted=1.
		fx = importFixtureForDivergence(t)
		if _, err := pool.Exec(ctx, `DELETE FROM qm_core.journal_entries WHERE id = (SELECT min(id) FROM qm_core.journal_entries)`); err != nil {
			t.Fatal(err)
		}
		rep, err = importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
			FromBeads:   fx.beadsDir,
			FromState:   fx.stateDir,
			BeadsReader: fx.reader,
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || !slices.Equal(rep.Summary.SubstantiveDivergedNames, []string{"journal_entries"}) {
			t.Fatalf("delete journal: got %v", rep.Summary.SubstantiveDivergedNames)
		}
		if d := rep.SubstantiveDomains[0]; d.CreatedCount != 0 || d.UpdatedCount != 0 || d.DeletedCount != 1 {
			t.Fatalf("delete journal counts = %+v", d)
		}
	})
}

func copyDirTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
	if err != nil {
		t.Fatalf("copyDirTree %s -> %s: %v", src, dst, err)
	}
}

type mutatingBeadsReader struct {
	inner     importer.BeadsReader
	onRead    func() error
	calledCnt int
}

func (m *mutatingBeadsReader) Fingerprint(ctx context.Context) (importer.BeadsFingerprint, error) {
	return m.inner.Fingerprint(ctx)
}

func (m *mutatingBeadsReader) Read(ctx context.Context) (importer.BeadsData, error) {
	m.calledCnt++
	if m.onRead != nil {
		if err := m.onRead(); err != nil {
			return importer.BeadsData{}, err
		}
	}
	return m.inner.Read(ctx)
}

func TestDetectDivergenceMidReadMutationAndLegacyReaderScrub(t *testing.T) {
	ctx := context.Background()

	t.Run("mid-read legacy mutation fails closed with ErrSourceMutated", func(t *testing.T) {
		fx := importFixtureForDivergence(t)
		mr := &mutatingBeadsReader{
			inner: fx.reader,
			onRead: func() error {
				fx.reader.doltWorking = "working-mutated-mid-read"
				return nil
			},
		}
		if _, err := importer.DetectDivergence(ctx, testCluster.adminDB, importer.DivergenceOptions{
			FromBeads:   fx.beadsDir,
			FromState:   fx.stateDir,
			BeadsReader: mr,
		}); !errors.Is(err, importer.ErrSourceMutated) {
			t.Fatalf("mid-read mutation err = %v, want ErrSourceMutated", err)
		}
	})

	t.Run("LegacyBDBeadsReader skips shim and scrubs ambient BEADS/BD env vars", func(t *testing.T) {
		root := t.TempDir()
		shimDir := filepath.Join(root, "shim-bin")
		realDir := filepath.Join(root, "real-bin")
		beadsDir := filepath.Join(root, "beads")
		for _, d := range []string{shimDir, realDir, beadsDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		// Earlier PATH entry looks like the Quartermaster compatibility shim -> must be skipped.
		shimScript := "#!/usr/bin/env bash\n# quartermaster shim\necho 'shim should not be called' >&2\nexit 99\n"
		if err := os.WriteFile(filepath.Join(shimDir, "bd"), []byte(shimScript), 0o700); err != nil {
			t.Fatal(err)
		}
		// Later PATH entry asserts scrubbed env and --readonly.
		realScript := "#!/usr/bin/env bash\nset -euo pipefail\n" +
			"if [[ \"${1:-}\" != \"--readonly\" ]]; then echo 'missing --readonly' >&2; exit 2; fi\n" +
			"if [[ -n \"${BEADS_DOLT_SERVER_MODE:-}\" || -n \"${BD_EXTRA_POISON:-}\" ]]; then echo 'ambient env leaked' >&2; exit 3; fi\n" +
			"if [[ \"${QUARTERMASTER_STORE:-}\" != \"legacy\" ]]; then echo 'store not legacy' >&2; exit 4; fi\n" +
			"if [[ \"${BEADS_DIR:-}\" != " + "'" + beadsDir + "'" + " ]]; then echo 'wrong BEADS_DIR' >&2; exit 5; fi\n" +
			"shift\ncase \"${1:-}\" in\n  list|ready) echo '[]' ;;\n  memories) echo '{}' ;;\n  *) exit 6 ;;\nesac\n"
		if err := os.WriteFile(filepath.Join(realDir, "bd"), []byte(realScript), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+realDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("BEADS_DOLT_SERVER_MODE", "1")
		t.Setenv("BD_EXTRA_POISON", "poison")
		t.Setenv("QUARTERMASTER_STORE", "postgres")

		r := importer.NewLegacyBDBeadsReader(beadsDir, "", true)
		data, err := r.Read(ctx)
		if err != nil {
			t.Fatalf("LegacyBDBeadsReader.Read: %v", err)
		}
		if data.BackendMode != "bd-cli" || len(data.Tasks) != 0 || len(data.Memories) != 0 {
			t.Fatalf("unexpected read result: %+v", data)
		}
	})

	t.Run("LegacyBDBeadsReader fails closed when only shim is on PATH", func(t *testing.T) {
		root := t.TempDir()
		shimDir := filepath.Join(root, "shim-bin")
		beadsDir := filepath.Join(root, "beads")
		for _, d := range []string{shimDir, beadsDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		shimScript := "#!/usr/bin/env bash\n# quartermaster shim\necho 'shim must not run' >&2\nexit 99\n"
		if err := os.WriteFile(filepath.Join(shimDir, "bd"), []byte(shimScript), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir)
		r := importer.NewLegacyBDBeadsReader(beadsDir, "", true)
		if _, err := r.Read(ctx); err == nil || !strings.Contains(err.Error(), "only quartermaster bd shim present") {
			t.Fatalf("LegacyBDBeadsReader with shim-only PATH err = %v, want missing legacy bd error", err)
		}
	})
}
