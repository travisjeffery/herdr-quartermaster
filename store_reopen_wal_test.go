package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func pickIndependentFixtureDir(t *testing.T, pgDataParent string) (string, bool) {
	t.Helper()
	rootDev, err := storeDeviceID(pgDataParent)
	if err != nil {
		t.Fatalf("stat fixture root %s: %v", pgDataParent, err)
	}
	for _, cand := range []string{"/dev/shm", "/var/tmp"} {
		d, err := storeDeviceID(cand)
		if err != nil || d == rootDev {
			continue
		}
		dir, err := os.MkdirTemp(cand, "qmrw")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir, true
	}
	return "", false
}

func startPGAtDir(t *testing.T, fx *ephemeralPGFixture, pgDataDir, logFile string) {
	t.Helper()
	if err := ensureStorePrivateDir(fx.paths.SocketDir, os.Getuid()); err != nil {
		t.Fatalf("prepare socket dir: %v", err)
	}
	opts := []string{
		"-c", "config_file=" + fx.paths.PostgreSQLConf(),
		"-c", "hba_file=" + fx.paths.PGHBAConf(),
		"-c", "ident_file=" + fx.paths.PGIdentConf(),
		"-c", "unix_socket_directories=" + fx.paths.SocketDir,
		"-c", "port=" + strconv.Itoa(fx.paths.Port),
		"-c", "shared_buffers=32MB",
	}
	var optStr strings.Builder
	for i, o := range opts {
		if i > 0 {
			optStr.WriteByte(' ')
		}
		if strings.ContainsAny(o, " '\"") {
			optStr.WriteString(pgConfQuote(o))
		} else {
			optStr.WriteString(o)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := runPGCmd(ctx, nil, fx.bins.PGCtl,
		"-D", pgDataDir, "-l", logFile, "-w", "-t", "30",
		"-o", optStr.String(), "start")
	if err != nil {
		logTail, _ := os.ReadFile(logFile)
		t.Fatalf("pg_ctl start (%s) failed: %v\nout: %s\nlog: %s", pgDataDir, err, strings.TrimSpace(string(out)), strings.TrimSpace(string(logTail)))
	}
	t.Cleanup(func() {
		stopPGAtDir(fx, pgDataDir)
	})
}

func stopPGAtDir(fx *ephemeralPGFixture, pgDataDir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = runPGCmd(ctx, nil, fx.bins.PGCtl, "-D", pgDataDir, "-m", "fast", "-w", "-t", "30", "stop")
}

func psqlValue(t *testing.T, fx *ephemeralPGFixture, sql string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, stderr, err := runPGCmdSplit(ctx, nil, "", fx.bins.PSQL,
		"-h", fx.paths.SocketDir, "-p", strconv.Itoa(fx.paths.Port), "-d", fx.paths.Database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", sql)
	if err != nil {
		t.Fatalf("psql %q: %v: %s", sql, err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out)
}

// TestStoreReopenWALIntegrationEndToEnd exercises the real combined `store wal`
// and `store reopen` pipeline end to end with zero synthetic evidence or
// same-device overrides:
//   - continuous WAL archiving + base backup + independent reopen journal and
//     authority witness on a separate filesystem from PGDATA;
//   - `store reopen record-frontier` invoking real `store wal status --ack-lsn`
//     (no `--switch`) with `--wait` scaled from `storeWALArchiveTimeout(paths)`
//     while waiting past the server's `idle_in_transaction_session_timeout`;
//   - exclusive `archived_lsn` upper bound verified on the live status report
//     and enforced independently by `Frontier.VerifyCoverage()`;
//   - refusal of a behind-frontier physical restore (`--into` with archiving
//     off) keeping writers fenced and the frontier unconsumed;
//   - full volume loss of PGDATA, physical PITR via `store recover --target-lsn`
//     through the recorded frontier LSN, promotion onto timeline 2, and
//     production CLI `store reopen verify` + `store reopen release` reopening
//     writers with rotated event epoch, expired pre-fence cursor, stopped
//     autonomy, and continued timeline-2 archiving.
func TestStoreReopenWALIntegrationEndToEnd(t *testing.T) {
	clearWitnessOperatorEnv(t)
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	fx := newEphemeralStoreFixture(t)
	offDir, ok := pickIndependentFixtureDir(t, fx.root)
	if !ok {
		if os.Getenv("QM_TEST_WAL_ISOLATED") == "1" {
			t.Fatal("second fixture filesystem unavailable under isolated WAL qualification")
		}
		t.Skip("second fixture filesystem unavailable for strict independent WAL + reopen qualification")
	}

	prevWALOverride := storeWALTestOnlySameDevice
	prevWitnessOverride := authorityWitnessAllowSameDevice
	storeWALTestOnlySameDevice = false
	authorityWitnessAllowSameDevice = false
	t.Cleanup(func() {
		storeWALTestOnlySameDevice = prevWALOverride
		authorityWitnessAllowSameDevice = prevWitnessOverride
	})

	// Place archive, base backups, managed PG config (including reopen-journal),
	// and the authority witness on the independent filesystem.
	fx.flags.archiveDir = filepath.Join(offDir, "wal")
	fx.flags.backupDir = filepath.Join(offDir, "bk")
	fx.flags.configDir = filepath.Join(offDir, "pg-cfg")
	witnessDir := filepath.Join(offDir, "wit")

	helper := writeStoreWALHelper(t, fx.root)
	opsEnv := storeOpsEnv{
		Stdout:       &bytes.Buffer{},
		Stderr:       &bytes.Buffer{},
		WALHelperBin: func() (string, error) { return helper, nil },
	}
	const archiveTimeout = 3 * time.Second
	initRes, err := storeInitWith(opsEnv, fx.flags, storeInitOptions{ArchiveTimeout: archiveTimeout})
	if err != nil {
		t.Fatalf("storeInitWith --archive-dir: %v", err)
	}
	if fx.paths, err = resolveStorePathsOn(defaultPlatform, fx.flags, fx.bins.Major); err != nil {
		t.Fatalf("resolveStorePathsOn: %v", err)
	}
	if fx.paths.ArchiveTimeoutSec != int(archiveTimeout/time.Second) {
		t.Fatalf("ArchiveTimeoutSec = %d, want %d", fx.paths.ArchiveTimeoutSec, int(archiveTimeout/time.Second))
	}
	if got := storeReopenArchiveWait(fx.paths); got != archiveTimeout+storeReopenArchiveWaitGrace {
		t.Fatalf("storeReopenArchiveWait = %s, want %s", got, archiveTimeout+storeReopenArchiveWaitGrace)
	}

	fx.startPG(t)
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cliFlags := []string{
		"--data-dir", fx.flags.dataDir,
		"--pgdata", fx.paths.PGData,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}
	c := &reopenCLIFixture{fx: fx, installs: initRes.InstallationID, osUser: u.Username, flags: cliFlags}

	ctx := context.Background()
	admin := c.admin(t)
	if _, err := admin.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	const lineage = "lin-reopen-wal-e2e"
	if _, err := admin.EnsureIdentity(ctx, initRes.InstallationID, lineage); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	admin.Close()

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	repoDir := filepath.Join(fx.root, "repo")
	for _, d := range []string{cfgDir, repoDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")
	t.Setenv(envNames(authorityWitnessDirSuffix)[0], "")
	cfgBody := fmt.Sprintf(`repo = %q
operator = "alice"

[repos]
app = %q

[repo_prefixes]
app = "rp"

[store]
backend = %q
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
authority_witness_dir = %q
`, repoDir, repoDir, storeBackendPG, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir,
		fx.flags.backupDir, fx.flags.socketDir, fx.flags.database, fx.flags.port, witnessDir)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	witnessEnv := &authorityWitnessTestEnv{fx: fx, cfg: cfg, witnessDir: witnessDir}
	var wInit storeWitnessInitResult
	if err := witnessEnv.runWitnessJSON(t, &wInit, "init", "--confirm-independent-volume", "--confirm-trusted-custody", "--by", "alice"); err != nil {
		t.Fatalf("store witness init: %v", err)
	}
	if wInit.HistoryLineage != lineage {
		t.Fatalf("witness history_lineage = %q, want %q", wInit.HistoryLineage, lineage)
	}

	// Verify WAL archiving health and take a physical base backup before
	// acknowledged post-backup writes.
	doc, err := storeDoctorWith(opsEnv, fx.flags, storeDoctorOptions{RequireWALArchive: true})
	if err != nil || !doc.OK || doc.WAL == nil || !doc.WAL.MediaLossProtected || doc.WAL.FailureDomain.Override != "" {
		t.Fatalf("doctor before basebackup: err=%v ok=%v wal=%+v failed=%v", err, doc.OK, doc.WAL, failedChecks(doc.Checks))
	}
	base, err := storeBaseBackup(opsEnv, fx.flags, storeBaseBackupOptions{})
	if err != nil {
		t.Fatalf("storeBaseBackup: %v", err)
	}
	if !base.MediaLossProtected || base.FailureDomainOverride != "" || base.Timeline != 1 {
		t.Fatalf("unexpected base backup manifest: %+v", base)
	}

	// Acknowledged writes after the base backup (events + sealed authority close)
	// plus a consumer cursor minted at the post-backup head.
	var last store.ProtocolEvent
	for i := range 3 {
		last = appendRuntimeEvent(t, fmt.Sprintf("post-base event %d", i))
	}
	t1 := witnessEnv.create(t, "closed after base backup")
	if err := witnessEnv.close(t1); err != nil {
		t.Fatalf("close %s: %v", t1, err)
	}
	b1, err := runtimeEvents(t).Bounds(ctx)
	if err != nil {
		t.Fatalf("runtime event bounds: %v", err)
	}
	key := make([]byte, cursorKeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	scope := CursorScope{PrincipalID: "device:synthetic-wal", Projection: "device", StreamKind: "events", Sort: "seq_asc"}
	cursorNow := time.Now()
	cursor, _, err := sealEventCursor(key, scope, cursorBounds(b1), last.Seq, "", cursorNow, cursorMaxTTL, time.Time{})
	if err != nil {
		t.Fatalf("sealEventCursor: %v", err)
	}
	if _, err := openEventCursor(key, cursor, scope, cursorBounds(b1), cursorNow); err != nil {
		t.Fatalf("pre-failure cursor must open cleanly: %v", err)
	}

	// Lower server idle_in_transaction_session_timeout below archive_timeout
	// (modeling `--archive-timeout > 60s` against the managed 60s server
	// default without waiting >60s in the test) and switch WAL right before
	// fencing so `record-frontier` must genuinely wait for archive_timeout
	// inside its transaction. Because this runs after storeBaseBackup, the
	// base backup retains the unmodified server configuration.
	psqlValue(t, fx, "ALTER SYSTEM SET idle_in_transaction_session_timeout = '1s'")
	psqlValue(t, fx, "SELECT pg_reload_conf()")
	if got := psqlValue(t, fx, "SHOW idle_in_transaction_session_timeout"); got != "1s" {
		t.Fatalf("idle_in_transaction_session_timeout = %q, want 1s", got)
	}
	psqlValue(t, fx, "SELECT pg_switch_wal()")

	// Fence writers and record the frontier via the real production CLI.
	var srcBarrier postgres.Barrier
	if err := c.runJSON(t, &srcBarrier, "fence", "--reason", "before volume loss"); err != nil {
		t.Fatalf("source fence: %v", err)
	}
	closeRuntimeStores()

	recordStart := time.Now()
	var fr storeReopenFrontierResult
	if err := c.runJSON(t, &fr, "record-frontier"); err != nil {
		t.Fatalf("record-frontier with real WAL capture: %v", err)
	}
	if _, _, err := openRuntimePG(ctx); !strings.Contains(fmt.Sprint(err), "53300") {
		t.Fatalf("fenced source must reject runtime writers with 53300, got %v", err)
	}
	recordElapsed := time.Since(recordStart)
	if fr.Frontier.Archive == nil {
		t.Fatal("record-frontier captured nil ArchiveCoverage")
	}
	if err := fr.Frontier.VerifyCoverage(); err != nil {
		t.Fatalf("recorded frontier failed VerifyCoverage: %v (archive=%+v)", err, fr.Frontier.Archive)
	}
	cov := fr.Frontier.Archive
	if waitDelta := cov.CheckedAt.Sub(fr.Frontier.RecordedAt); waitDelta < time.Second {
		t.Fatalf("record-frontier archive capture finished in %s (wall %s), expected wait > 1s idle_in_transaction_session_timeout", waitDelta, recordElapsed)
	}
	t.Logf("record-frontier captured WAL coverage in %s (checked_at - recorded_at = %s, stop=%s ack=%s flushed=%s archived=%s)",
		recordElapsed.Round(time.Millisecond), cov.CheckedAt.Sub(fr.Frontier.RecordedAt).Round(time.Millisecond),
		cov.Base.Stop, cov.Ack.LSN, cov.Flushed, cov.Archived)
	if !cov.OK || !cov.Protected || cov.Override != "" || cov.Base == nil || cov.Base.ID != base.ID ||
		cov.Ack == nil || !cov.Ack.Covered || cov.Ack.Source != "argument" || cov.Ack.LSN != fr.Frontier.WALLSN {
		t.Fatalf("unexpected captured ArchiveCoverage: %+v", cov)
	}
	baseStopLSN, err := parsePGLSN(cov.Base.Stop)
	if err != nil {
		t.Fatalf("parse base stop_lsn %q: %v", cov.Base.Stop, err)
	}
	ackLSN, err := parsePGLSN(cov.Ack.LSN)
	if err != nil {
		t.Fatalf("parse ack lsn %q: %v", cov.Ack.LSN, err)
	}
	flushedLSN, err := parsePGLSN(cov.Flushed)
	if err != nil {
		t.Fatalf("parse flushed_lsn %q: %v", cov.Flushed, err)
	}
	archivedLSN, err := parsePGLSN(cov.Archived)
	if err != nil {
		t.Fatalf("parse archived_lsn %q: %v", cov.Archived, err)
	}
	if baseStopLSN > ackLSN || ackLSN > flushedLSN || ackLSN >= archivedLSN {
		t.Fatalf("captured LSN interval violates base.stop <= ack <= flushed and ack < archived: stop=%s ack=%s flushed=%s archived=%s",
			cov.Base.Stop, cov.Ack.LSN, cov.Flushed, cov.Archived)
	}
	// Independently confirm VerifyCoverage refuses the exclusive boundary even
	// when the coverage struct still reports ok=true and ack.covered=true.
	tampered := fr.Frontier
	tamperedArchive := *cov
	tamperedArchive.Archived = cov.Ack.LSN
	tampered.Archive = &tamperedArchive
	if err := tampered.VerifyCoverage(); err == nil {
		t.Fatal("VerifyCoverage accepted ack_lsn == archived_lsn")
	}

	// Simulate total loss of PGDATA; archive, base backup, config dir (journal),
	// and witness survive on the independent filesystem.
	fx.stopPG()
	closeRuntimeStores()
	if err := os.Rename(fx.paths.PGData, filepath.Join(fx.root, "lost-pgdata")); err != nil {
		t.Fatalf("detach PGDATA: %v", err)
	}

	// Negative check: a physical restore that stops at base.StopLSN (behind
	// the recorded frontier) into a separate directory (archive_mode=off so
	// no stray timeline enters the shared archive) must be refused by
	// `store reopen verify` without consuming the frontier.
	behindPGData := filepath.Join(fx.root, "behind-pgdata")
	behindRec, err := storeRecover(opsEnv, fx.flags, storeRecoverOptions{TargetLSN: base.StopLSN, Into: behindPGData})
	if err != nil || !behindRec.OK || !behindRec.ArchiveModeOff {
		t.Fatalf("behind storeRecover: err=%v res=%+v", err, behindRec)
	}
	startPGAtDir(t, fx, behindPGData, filepath.Join(fx.root, "pg-behind.log"))
	waitForStore(t, "behind physical recovery to promote", time.Minute, func() bool {
		return psqlValue(t, fx, "SELECT pg_is_in_recovery()") == "f"
	})
	behindFlags := []string{
		"--data-dir", fx.flags.dataDir,
		"--pgdata", behindPGData,
		"--config-dir", fx.flags.configDir,
		"--backup-dir", fx.flags.backupDir,
		"--socket-dir", fx.flags.socketDir,
		"--database", fx.flags.database,
		"--port", strconv.Itoa(fx.flags.port),
	}
	behindCLI := &reopenCLIFixture{fx: fx, installs: initRes.InstallationID, osUser: u.Username, flags: behindFlags}
	var behindBarrier postgres.Barrier
	if err := behindCLI.runJSON(t, &behindBarrier, "fence", "--reason", "fenced behind physical target"); err != nil {
		t.Fatalf("fence behind physical target: %v", err)
	}
	var behindVerify postgres.VerifyReport
	if err := behindCLI.runJSON(t, &behindVerify, "verify"); err == nil || behindVerify.OK || behindVerify.State != postgres.BarrierRefused || len(behindVerify.Tables) == 0 {
		t.Fatalf("behind physical restore verify must refuse with table mismatches: err=%v rep=%+v", err, behindVerify)
	}
	stopPGAtDir(fx, behindPGData)

	// Positive path: physical PITR into PGDATA through the recorded frontier LSN.
	rec, err := storeRecover(opsEnv, fx.flags, storeRecoverOptions{TargetLSN: fr.Frontier.WALLSN})
	if err != nil || !rec.OK || rec.ArchiveModeOff || rec.Into != fx.paths.PGData || rec.Base.ID != base.ID {
		t.Fatalf("exact storeRecover: err=%v res=%+v", err, rec)
	}
	fx.startPG(t)
	waitForStore(t, "exact physical recovery to promote", time.Minute, func() bool {
		return psqlValue(t, fx, "SELECT pg_is_in_recovery()") == "f"
	})

	// Writers remain fenced after physical recovery and promotion onto timeline 2.
	if _, _, err := openRuntimePG(ctx); err == nil {
		t.Fatal("runtime writers must stay fenced on the promoted physical restore before release")
	}
	var st postgres.ReopenStatus
	if err := c.runJSON(t, &st, "status"); err != nil {
		t.Fatalf("status on promoted restore: %v", err)
	}
	if st.WritersAllowed || st.IncarnationMatches || st.Live.TimelineID != 2 || st.Bound == nil || st.Bound.TimelineID != 1 || st.Frontier == nil || !st.Frontier.Fresh {
		t.Fatalf("unexpected reopen status on promoted restore: %+v", st)
	}

	// Fence target (inheriting source pre-fence connection policy), then run
	// full production CLI verify and release with zero synthetic overrides.
	var targetBarrier postgres.Barrier
	if err := c.runJSON(t, &targetBarrier, "fence", "--reason", "fenced physical restore target"); err != nil {
		t.Fatalf("target fence: %v", err)
	}
	if targetBarrier.OriginalConnLimit != -1 {
		t.Fatalf("target barrier OriginalConnLimit = %d, want -1 inherited from source", targetBarrier.OriginalConnLimit)
	}
	var verifyRep postgres.VerifyReport
	if err := c.runJSON(t, &verifyRep, "verify"); err != nil || !verifyRep.OK || verifyRep.State != postgres.BarrierVerified || len(verifyRep.Failures) != 0 || len(verifyRep.Tables) != 0 {
		t.Fatalf("production CLI store reopen verify failed: err=%v rep=%+v", err, verifyRep)
	}
	var relRep postgres.ReleaseReport
	if err := c.runJSON(t, &relRep, "release", "--barrier", targetBarrier.ID); err != nil {
		t.Fatalf("production CLI store reopen release failed: err=%v rep=%+v", err, relRep)
	}
	if relRep.BarrierID != targetBarrier.ID || !relRep.AutonomyStopped ||
		!slices.Contains(relRep.Hooks, "event_cursor_refusal") || !slices.Contains(relRep.Hooks, "restore_floors") {
		t.Fatalf("unexpected release report: %+v", relRep)
	}

	if err := c.runJSON(t, &st, "status"); err != nil || !st.WritersAllowed || !st.IncarnationMatches || st.Bound == nil || st.Bound.TimelineID != 2 {
		t.Fatalf("status after release: err=%v st=%+v", err, st)
	}

	// Writers reconnect on timeline 2, event epoch rotated, pre-fence cursor is
	// refused as expired even past its sequence, and autonomy stays stopped.
	closeRuntimeStores()
	for i := range 3 {
		appendRuntimeEvent(t, fmt.Sprintf("after physical release %d", i))
	}
	b2, err := runtimeEvents(t).Bounds(ctx)
	if err != nil {
		t.Fatalf("bounds after release: %v", err)
	}
	if b2.HighWater <= last.Seq || b2.Epoch == b1.Epoch || b2.Lineage != b1.Lineage {
		t.Fatalf("bounds after release %+v, before %+v", b2, b1)
	}
	_, err = openEventCursor(key, cursor, scope, cursorBounds(b2), time.Now())
	var qe *qmpError
	if !errors.As(err, &qe) || qe.Code != qmpCursorExpired {
		t.Fatalf("pre-fence cursor must expire after physical restore release, got %v", err)
	}
	if !autonomyStopped() {
		t.Fatal("autonomy must remain stopped after physical restore release")
	}

	// Timeline-2 archiving continues to the shared independent archive and
	// passes doctor --require-wal-archive.
	waitForStore(t, "00000002.history in archive", 30*time.Second, func() bool {
		a, err := readStoreWALArchive(fx.paths.ArchiveDir)
		return err == nil && a.has("00000002.history")
	})
	docAfter, err := storeDoctorWith(opsEnv, fx.flags, storeDoctorOptions{RequireWALArchive: true})
	if err != nil || !docAfter.OK || docAfter.WAL == nil || !docAfter.WAL.MediaLossProtected {
		t.Fatalf("doctor after physical release: err=%v ok=%v wal=%+v failed=%v", err, docAfter.OK, docAfter.WAL, failedChecks(docAfter.Checks))
	}
}
