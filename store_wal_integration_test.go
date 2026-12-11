package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestStoreWALHelperProcess is the archive_command of the WAL integration
// fixtures: PostgreSQL runs a wrapper script that execs this test binary
// with only this test selected and the store arguments after "--".
func TestStoreWALHelperProcess(t *testing.T) {
	if os.Getenv("QM_TEST_STORE_WAL_HELPER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) > 0 && args[0] == "store" {
		args = args[1:]
	}
	if err := storeCmd(storeOpsEnv{Platform: defaultPlatform, Stdout: os.Stdout, Stderr: os.Stderr}, args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

type walFixture struct {
	*ephemeralPGFixture
	env        storeOpsEnv
	offDevice  bool
	initResult storeInitResult
}

// writeStoreWALHelper writes the wrapper script archive_command runs.
func writeStoreWALHelper(t *testing.T, root string) string {
	t.Helper()
	helperTmp := filepath.Join(root, "ht")
	if err := os.MkdirAll(helperTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(root, "qm-wal-helper")
	// Absolute: PostgreSQL runs archive_command from PGDATA.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec env QM_TEST_STORE_WAL_HELPER=1 TMPDIR=%s %s -test.run='^TestStoreWALHelperProcess$' -test.count=1 -- \"$@\"\n",
		shellQuoteTest(helperTmp), shellQuoteTest(self))
	if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return helper
}

func shellQuoteTest(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// newWALFixture initializes an isolated store with continuous archiving.
// The archive and backup dirs go on another device than PGDATA when the
// host has one (e.g. /dev/shm next to a /tmp scratch root); otherwise the
// test-only same-device override is on and results report
// media_loss_protected=false.
func newWALFixture(t *testing.T, archiveTimeout time.Duration) *walFixture {
	t.Helper()
	requireWALIsolation(t)
	fx := newEphemeralStoreFixture(t)
	off := ""
	if rootDev, err := storeDeviceID(fx.root); err == nil && os.Getenv("QM_TEST_WAL_SAME_DEVICE") != "1" {
		for _, cand := range []string{"/dev/shm", "/var/tmp"} {
			if d, err := storeDeviceID(cand); err != nil || d == rootDev {
				continue
			}
			dir, err := os.MkdirTemp(cand, "qmw")
			if err != nil {
				continue
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			off = dir
			break
		}
	}
	wf := &walFixture{ephemeralPGFixture: fx, offDevice: off != ""}
	if off == "" {
		storeWALTestOnlySameDevice = true
		t.Cleanup(func() { storeWALTestOnlySameDevice = false })
		off = filepath.Join(fx.root, "x")
	}
	fx.flags.archiveDir = filepath.Join(off, "wal")
	fx.flags.backupDir = filepath.Join(off, "bk")
	helper := writeStoreWALHelper(t, fx.root)
	wf.env = storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WALHelperBin: func() (string, error) { return helper, nil }}
	res, err := storeInitWith(wf.env, fx.flags, storeInitOptions{ArchiveTimeout: archiveTimeout})
	if err != nil {
		t.Fatalf("store init --archive-dir: %v", err)
	}
	wf.initResult = res
	if fx.paths, err = resolveStorePathsOn(defaultPlatform, fx.flags, fx.bins.Major); err != nil {
		t.Fatal(err)
	}
	if fx.paths.ArchiveDir != fx.flags.archiveDir || fx.paths.WALHelper != helper {
		t.Fatalf("resolved archive %q helper %q", fx.paths.ArchiveDir, fx.paths.WALHelper)
	}
	fx.startPG(t)
	t.Logf("archive and backups on another device than PGDATA: %v", wf.offDevice)
	return wf
}

func (wf *walFixture) value(t *testing.T, sql string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, stderr, err := runPGCmdSplit(ctx, nil, "", wf.bins.PSQL, "-h", wf.paths.SocketDir, "-p", strconv.Itoa(wf.paths.Port), "-d", wf.paths.Database, "-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", sql)
	if err != nil {
		t.Fatalf("psql %q: %v: %s", sql, err, stderr)
	}
	return strings.TrimSpace(out)
}

func waitForStore(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// pgLogTail is the end of the fixture's server log, for failure messages.
func (wf *walFixture) pgLogTail() string {
	raw, _ := os.ReadFile(wf.logFile)
	lines := nonEmptyLines(string(raw))
	if len(lines) > 25 {
		lines = lines[len(lines)-25:]
	}
	return strings.Join(lines, "\n")
}

func failedChecks(checks []storeCheckResult) []string {
	var out []string
	for _, c := range checks {
		if !c.OK {
			out = append(out, c.Name+": "+c.Detail)
		}
	}
	return out
}

func (wf *walFixture) doctorOK(t *testing.T, opts storeDoctorOptions) storeDoctorReport {
	t.Helper()
	opts.RequireWALArchive = true
	rep, err := storeDoctorWith(wf.env, wf.flags, opts)
	if err != nil || !rep.OK {
		t.Fatalf("doctor --require-wal-archive: %v %v", err, failedChecks(rep.Checks))
	}
	return rep
}

// TestStoreWALIntegrationMediaLossRecoveryToLSN is the acceptance fixture:
// a base backup, acknowledged writes after it, the loss of the whole PGDATA
// volume, and recovery to a named LSN that brings back every one of those
// writes and nothing after the target. It measures the RPO window
// (commit -> archived, archive_timeout=1s) and the RTO (recover -> promoted).
func TestStoreWALIntegrationMediaLossRecoveryToLSN(t *testing.T) {
	wf := newWALFixture(t, time.Second)

	rep := wf.doctorOK(t, storeDoctorOptions{})
	if rep.WAL == nil || rep.WAL.Server == nil || rep.WAL.MediaLossProtected != wf.offDevice {
		t.Fatalf("doctor WAL report %+v (off device %v)", rep.WAL, wf.offDevice)
	}
	if wf.offDevice && rep.WAL.FailureDomain.Override != "" {
		t.Fatalf("override %q on separate devices", rep.WAL.FailureDomain.Override)
	}

	wf.value(t, "CREATE TABLE wal_fx (id int PRIMARY KEY, phase text NOT NULL)")
	wf.value(t, "INSERT INTO wal_fx SELECT g, 'pre' FROM generate_series(1, 50) g")

	// No base backup yet: the release gate refuses even though WAL is archived.
	st, err := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckCurrent: true, Switch: true, Wait: 20 * time.Second})
	if err != nil || st.OK || !hasFailedCheck(st.Checks, "wal_base_backup") {
		t.Fatalf("status without a base backup: ok=%v err=%v %v", st.OK, err, failedChecks(st.Checks))
	}

	base, err := storeBaseBackup(wf.env, wf.flags, storeBaseBackupOptions{})
	if err != nil {
		t.Fatalf("store basebackup: %v", err)
	}
	if base.InstallationID != wf.initResult.InstallationID || base.Timeline != 1 || base.MediaLossProtected != wf.offDevice || base.SystemIdentifier != rep.WAL.Server.SystemIdentifier {
		t.Fatalf("base manifest %+v", base)
	}
	if listed, bad := listStoreBaseBackups(wf.paths.BackupDir); len(listed) != 1 || len(bad) != 0 || listed[0].ID != base.ID {
		t.Fatalf("listed base backups %+v %v", listed, bad)
	}
	if _, err := os.Stat(filepath.Join(base.Path, "data", "backup_label")); err != nil {
		t.Fatal(err)
	}

	// Acknowledged writes after the base backup, one transaction each.
	for i := 51; i <= 120; i++ {
		wf.value(t, fmt.Sprintf("INSERT INTO wal_fx VALUES (%d, 'post')", i))
	}
	wf.value(t, "DELETE FROM wal_fx WHERE id = 7")
	wf.value(t, "UPDATE wal_fx SET phase = 'post-update' WHERE id = 8")
	target := wf.value(t, "SELECT pg_current_wal_flush_lsn()")

	// RPO window: with a healthy archiver and no forced switch, archive_timeout
	// alone gets the acknowledged frontier archived.
	rpoStart := time.Now()
	st, err = storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: target, Wait: 30 * time.Second})
	rpo := time.Since(rpoStart)
	if err != nil || !st.OK || st.Ack == nil || !st.Ack.Covered {
		t.Fatalf("status --ack-lsn %s: ok=%v err=%v ack=%+v %v", target, st.OK, err, st.Ack, failedChecks(st.Checks))
	}
	if st.Switched || rpo > 15*time.Second {
		t.Fatalf("ack archived in %s (switched=%v); archive_timeout=1s should bound it", rpo, st.Switched)
	}
	if st.BaseBackup == nil || st.BaseBackup.ID != base.ID || st.MediaLossProtected != wf.offDevice || st.InstallationID != wf.initResult.InstallationID {
		t.Fatalf("status contract %+v", st)
	}

	// A write after the target: archived too, but the LSN target must exclude it.
	wf.value(t, "INSERT INTO wal_fx VALUES (9999, 'after-target')")
	st, err = storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckCurrent: true, Switch: true, Wait: 30 * time.Second})
	if err != nil || !st.OK || !st.Ack.Covered {
		t.Fatalf("status --ack-current --switch: %v %v", err, failedChecks(st.Checks))
	}

	// A drill first: restore to the target on a private socket and discard.
	drill, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{TargetLSN: target, Drill: true, Timeout: time.Minute})
	if err != nil || !drill.OK || drill.Drill == nil || !drill.ArchiveModeOff {
		t.Fatalf("recover --drill: %v %+v", err, drill)
	}
	if got, _ := parsePGLSN(drill.Drill.RecoveredLSN); got < mustLSN(t, target) || drill.Drill.NewTimeline != 2 || drill.Drill.InstallationID != wf.initResult.InstallationID {
		t.Fatalf("drill result %+v (target %s)", drill.Drill, target)
	}
	archiveBefore, _ := readStoreWALArchive(wf.paths.ArchiveDir)
	if archiveBefore.has("00000002.history") {
		t.Fatal("the drill pushed its timeline into the store's archive")
	}

	// Media loss: the PGDATA volume is gone; archive and backups survive.
	wf.stopPG()
	if err := os.Rename(wf.paths.PGData, filepath.Join(wf.root, "detached-original")); err != nil {
		t.Fatal(err)
	}

	// Never restore over data.
	if err := os.MkdirAll(filepath.Join(wf.root, "busy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wf.root, "busy", "PG_VERSION"), []byte("18\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{TargetLSN: target, Into: filepath.Join(wf.root, "busy")}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("recover into a non-empty dir: %v", err)
	}

	rtoStart := time.Now()
	rec, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{TargetLSN: target})
	if err != nil || !rec.OK || rec.Into != wf.paths.PGData || rec.ArchiveModeOff || rec.Base.ID != base.ID {
		t.Fatalf("recover --target-lsn: %v %+v", err, rec)
	}
	wf.startPG(t)
	waitForStore(t, "recovery to promote", time.Minute, func() bool { return wf.value(t, "SELECT pg_is_in_recovery()") == "f" })
	rto := time.Since(rtoStart)

	var want []string
	for i := 1; i <= 120; i++ {
		phase := "pre"
		switch {
		case i == 7:
			continue
		case i == 8:
			phase = "post-update"
		case i > 50:
			phase = "post"
		}
		want = append(want, fmt.Sprintf("%d:%s", i, phase))
	}
	if got := wf.value(t, "SELECT id || ':' || phase FROM wal_fx ORDER BY id"); got != strings.Join(want, "\n") {
		t.Fatalf("restored rows differ from independently expected target state: %q", got)
	}
	if tli := wf.value(t, "SELECT substr(pg_walfile_name(pg_current_wal_lsn()), 1, 8)"); tli != "00000002" {
		t.Fatalf("recovered timeline %s", tli)
	}

	// The recovered store archives its new timeline to the same archive and
	// passes doctor and the release gate, from the old base backup along the
	// timeline history.
	waitForStore(t, "00000002.history in the archive", 30*time.Second, func() bool {
		a, err := readStoreWALArchive(wf.paths.ArchiveDir)
		return err == nil && a.has("00000002.history")
	})
	wf.doctorOK(t, storeDoctorOptions{})
	st, err = storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckCurrent: true, Switch: true, Wait: 30 * time.Second})
	if err != nil || !st.OK || st.Timeline != 2 || st.BaseBackup.ID != base.ID {
		t.Fatalf("status after recovery: %v %+v %v", err, st, failedChecks(st.Checks))
	}
	var baseBytes int64
	_ = filepath.WalkDir(base.dataPath(), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, ierr := d.Info(); ierr == nil {
				baseBytes += fi.Size()
			}
		}
		return nil
	})
	t.Logf("MEASURED base_backup_bytes=%d required_wal=%s..%s", baseBytes, rec.RequiredFrom, rec.RequiredThrough)
	t.Logf("MEASURED rpo_window=%s (archive_timeout=1s, commit -> archived, healthy archiver) rto=%s (store recover -> promoted, base %s) drill_total=%.3fs drill_replay=%.3fs",
		rpo.Round(time.Millisecond), rto.Round(time.Millisecond), base.ID, drill.Drill.TotalSeconds, drill.Drill.ReplaySeconds)
}

func requireWALIsolation(t *testing.T) {
	t.Helper()
	if os.Getenv("QM_TEST_WAL_ISOLATED") != "1" {
		t.Skip("run bash tests/store-wal/run.sh for the isolated physical-recovery fixture")
	}
	if _, err := resolveStoreBinaries(context.Background(), defaultPlatform, ""); err != nil {
		t.Fatal(err) // the qualification runner must not turn a missing server into a pass
	}
}

func mustLSN(t *testing.T, s string) pgLSN {
	t.Helper()
	l, err := parsePGLSN(s)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestStoreWALIntegrationFailClosed covers the refusals: unarchived
// acknowledged WAL, a failing archiver, a conflicting segment in the
// archive, and a gap in the WAL a recovery target needs.
func TestStoreWALIntegrationFailClosed(t *testing.T) {
	wf := newWALFixture(t, time.Hour)
	wf.doctorOK(t, storeDoctorOptions{})
	wf.value(t, "CREATE TABLE wal_fx (id int PRIMARY KEY)")
	if _, err := storeBaseBackup(wf.env, wf.flags, storeBaseBackupOptions{}); err != nil {
		t.Fatalf("basebackup: %v", err)
	}

	// 1. An acknowledged write is not archived until its segment completes:
	// with archive_timeout=1h the gate refuses and names the interval.
	wf.value(t, "INSERT INTO wal_fx VALUES (1)")
	ack := wf.value(t, "SELECT pg_current_wal_flush_lsn()")
	st, err := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: ack})
	if err != nil || st.OK || st.Ack == nil || st.Ack.Covered || !strings.Contains(st.Ack.Uncovered, ack) || !hasFailedCheck(st.Checks, "wal_ack") {
		t.Fatalf("unarchived ack: ok=%v err=%v ack=%+v", st.OK, err, st.Ack)
	}
	if st, _ := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: "FF/0"}); st.OK || !hasFailedCheck(st.Checks, "wal_ack") {
		t.Fatalf("an ack beyond the flushed WAL passed: %+v", st)
	}
	if st, err := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: ack, Switch: true, Wait: 30 * time.Second}); err != nil || !st.OK || !st.Switched {
		t.Fatalf("--switch should get the ack archived: %v %v", err, failedChecks(st.Checks))
	}

	// 2. A failing archiver: doctor and the gate fail closed, and recover once
	// the archive is writable again.
	if err := os.Chmod(wf.paths.ArchiveDir, 0o500); err != nil {
		t.Fatal(err)
	}
	wf.value(t, "INSERT INTO wal_fx VALUES (2)")
	wf.value(t, "SELECT pg_switch_wal()")
	waitForStore(t, "the archiver to fail", 30*time.Second, func() bool {
		return wf.value(t, "SELECT failed_count > 0 FROM pg_stat_archiver") == "t"
	})
	rep, _ := storeDoctorWith(wf.env, wf.flags, storeDoctorOptions{RequireWALArchive: true})
	if rep.OK || !hasFailedCheck(rep.Checks, "wal_archiver") || rep.WAL.MediaLossProtected {
		t.Fatalf("doctor with a failing archiver: %v", failedChecks(rep.Checks))
	}
	if st, _ := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckCurrent: true}); st.OK {
		t.Fatal("status passed with a failing archiver")
	}
	if err := os.Chmod(wf.paths.ArchiveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wf.value(t, "SELECT pg_switch_wal()")
	waitForStore(t, "the archiver to recover", 90*time.Second, func() bool {
		rep, _ := storeDoctorWith(wf.env, wf.flags, storeDoctorOptions{RequireWALArchive: true})
		return rep.OK
	})

	// 3. A different file already archived under the next segment's name
	// (another cluster sharing the archive) is never overwritten.
	wf.value(t, "INSERT INTO wal_fx VALUES (3)")
	next := wf.value(t, "SELECT pg_walfile_name(pg_current_wal_insert_lsn())")
	squatter := filepath.Join(wf.paths.ArchiveDir, next+".gz")
	if err := os.WriteFile(squatter, []byte("someone else's segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	wf.value(t, "SELECT pg_switch_wal()")
	waitForStore(t, "the archiver to refuse the conflicting segment", 30*time.Second, func() bool {
		return wf.value(t, "SELECT coalesce(last_failed_wal, '') FROM pg_stat_archiver") == next
	})
	if got, _ := os.ReadFile(squatter); string(got) != "someone else's segment" {
		t.Fatal("the conflicting archived file was overwritten")
	}
	if rep, _ := storeDoctorWith(wf.env, wf.flags, storeDoctorOptions{RequireWALArchive: true}); rep.OK {
		t.Fatal("doctor passed while the archiver refuses a conflicting segment")
	}
	if err := os.Remove(squatter); err != nil {
		t.Fatal(err)
	}
	wf.value(t, "SELECT pg_switch_wal()")
	// Wait for PostgreSQL to record the success, not just for the file: the
	// helper publishes the file before the archiver hears it succeeded.
	waitForStore(t, "the archiver to archive the real segment", 90*time.Second, func() bool {
		a, err := readStoreWALArchive(wf.paths.ArchiveDir)
		if err != nil || !a.has(next) {
			return false
		}
		rep, _ := storeDoctorWith(wf.env, wf.flags, storeDoctorOptions{RequireWALArchive: true})
		return rep.OK
	})

	// 4. A gap in the archive: the gate refuses, and so does a recovery to a
	// target past the gap, before touching any directory.
	wf.value(t, "INSERT INTO wal_fx VALUES (4)")
	target := wf.value(t, "SELECT pg_current_wal_flush_lsn()") // mid-segment
	st, err = storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: target, Switch: true, Wait: 30 * time.Second})
	if err != nil || !st.OK {
		t.Fatalf("status before the gap: %v %v\nserver log:\n%s", err, failedChecks(st.Checks), wf.pgLogTail())
	}
	// The archived frontier itself (a segment boundary) is covered for
	// --target-latest, but an LSN target there needs the next segment.
	boundary, err := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: st.ArchivedLSN})
	if err != nil || boundary.OK || boundary.Ack == nil || boundary.Ack.Covered || !strings.Contains(boundary.Ack.Uncovered, "boundary") {
		t.Fatalf("status claimed exact recoverability at the exclusive archive end: %v %+v", err, boundary)
	}
	if _, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{TargetLSN: st.ArchivedLSN, Into: filepath.Join(wf.root, "edge")}); err == nil || !strings.Contains(err.Error(), "--target-latest") {
		t.Fatalf("recover to the archived frontier %s: %v", st.ArchivedLSN, err)
	}
	hole := filepath.Join(wf.paths.ArchiveDir, next+".gz")
	moved := filepath.Join(wf.paths.ArchiveDir, ".moved") // dot files are not archive entries
	if err := os.Rename(hole, moved); err != nil {
		t.Fatal(err)
	}
	if st, _ := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckCurrent: true}); st.OK || !hasFailedCheck(st.Checks, "wal_archive_contiguous") {
		t.Fatalf("status with a gap: %v", failedChecks(st.Checks))
	}
	into := filepath.Join(wf.root, "restore")
	if _, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{TargetLSN: target, Into: into}); err == nil || !strings.Contains(err.Error(), next) {
		t.Fatalf("recover across a gap: %v", err)
	}
	if _, err := os.Lstat(into); !os.IsNotExist(err) {
		t.Fatal("recover touched --into before refusing")
	}
	if err := os.Rename(moved, hole); err != nil {
		t.Fatal(err)
	}
	// A file name alone is not physical proof. Keep the correct archived
	// copy aside and simulate an unreadable object at the same path.
	if err := os.Rename(hole, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hole, []byte("incomplete archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	corrupt, err := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: target})
	if err != nil || corrupt.OK || !hasFailedCheck(corrupt.Checks, "wal_segment_integrity") {
		t.Fatalf("corrupt WAL status: %v %v", err, failedChecks(corrupt.Checks))
	}
	if _, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{TargetLSN: target, Into: into}); err == nil {
		t.Fatal("recover accepted corrupt required WAL")
	}
	if err := os.Rename(moved, hole); err != nil {
		t.Fatal(err)
	}
	// With the segment back, a restore to another directory turns archiving
	// off there so it cannot push a timeline into the store's archive.
	rec, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{TargetLSN: target, Into: into})
	if err != nil || !rec.ArchiveModeOff {
		t.Fatalf("recover --into: %v %+v", err, rec)
	}
	auto, _ := os.ReadFile(filepath.Join(into, "postgresql.auto.conf"))
	if !strings.Contains(string(auto), "archive_mode = off") || !strings.Contains(string(auto), "recovery_target_lsn = '"+target+"'") {
		t.Fatalf("postgresql.auto.conf:\n%s", auto)
	}
	if _, err := os.Stat(filepath.Join(into, "recovery.signal")); err != nil {
		t.Fatal(err)
	}

	// The CLI emits the same contract as JSON and exits non-zero on refusal.
	cli := wf.cliFlags()
	var out bytes.Buffer
	cliEnv := wf.env
	cliEnv.Stdout = &out
	if err := storeCmd(cliEnv, append([]string{"wal", "status", "--ack-lsn", target, "--json"}, cli...)); err != nil {
		t.Fatalf("store wal status --json: %v\n%s", err, out.String())
	}
	var js storeWALStatusResult
	if err := json.Unmarshal(out.Bytes(), &js); err != nil {
		t.Fatal(err)
	}
	if js.Format != storeWALStatusFormat || !js.OK || js.Ack == nil || !js.Ack.Covered || js.MediaLossProtected != wf.offDevice || js.ArchivedLSN == "" || js.BaseBackup == nil {
		t.Fatalf("CLI status contract: %s", out.String())
	}
	out.Reset()
	err = storeCmd(cliEnv, append([]string{"wal", "status", "--ack-lsn", "FF/0", "--json"}, cli...))
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 1 || !strings.Contains(out.String(), `"ok": false`) {
		t.Fatalf("CLI refusal: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := storeCmd(cliEnv, append([]string{"doctor", "--require-wal-archive", "--json"}, cli...)); err != nil {
		t.Fatalf("store doctor --json: %v\n%s", err, out.String())
	}
	var doc storeDoctorReport
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.WAL == nil || !doc.WAL.Required || doc.WAL.MediaLossProtected != wf.offDevice {
		t.Fatalf("CLI doctor WAL section: %v %s", err, out.String())
	}
}

func (wf *walFixture) cliFlags() []string {
	return []string{
		"--data-dir", wf.flags.dataDir, "--config-dir", wf.flags.configDir, "--backup-dir", wf.flags.backupDir,
		"--socket-dir", wf.flags.socketDir, "--database", wf.flags.database, "--port", strconv.Itoa(wf.flags.port),
	}
}

// TestStoreWALIntegrationLegacyAndUpgrade keeps the default store (no
// --archive-dir) exactly as before, then turns archiving on for it.
func TestStoreWALIntegrationLegacyAndUpgrade(t *testing.T) {
	requireWALIsolation(t)
	fx := newEphemeralStoreFixture(t)
	helper := writeStoreWALHelper(t, fx.root)
	env := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, WALHelperBin: func() (string, error) { return helper, nil }}
	if _, err := storeInit(env, fx.flags, false); err != nil {
		t.Fatal(err)
	}
	conf, _ := os.ReadFile(fx.paths.PostgreSQLConf())
	if strings.Contains(string(conf), "archive_") {
		t.Fatalf("default store renders archiving:\n%s", conf)
	}
	if meta, _, _ := loadStoreClusterMeta(fx.paths.ClusterMetaPath()); meta.WALArchive != nil {
		t.Fatalf("default store recorded %+v", meta.WALArchive)
	}
	fx.startPG(t)
	rep, err := storeDoctor(env, fx.flags, "", false)
	if err != nil || !rep.OK || rep.WAL == nil || rep.WAL.Required || rep.WAL.MediaLossProtected {
		t.Fatalf("legacy doctor: %v %v %+v", err, failedChecks(rep.Checks), rep.WAL)
	}
	if rep, _ := storeDoctorWith(env, fx.flags, storeDoctorOptions{RequireWALArchive: true}); rep.OK || !hasFailedCheck(rep.Checks, "wal_archive") {
		t.Fatalf("--require-wal-archive on a legacy store: %v", failedChecks(rep.Checks))
	}
	// A postgres-backend config makes the archive mandatory.
	pgEnv := env
	pgEnv.Cfg.Store.Backend = storeBackendPG
	if rep, _ := storeDoctor(pgEnv, fx.flags, "", false); rep.OK || !hasFailedCheck(rep.Checks, "wal_archive") {
		t.Fatalf("backend=postgres without archiving: %v", failedChecks(rep.Checks))
	}
	if st, _ := storeWALStatus(env, fx.flags, storeWALStatusOptions{}); st.OK {
		t.Fatal("status passed without archiving")
	}

	// Turning archiving on needs --force-config (and a restart).
	up := fx.flags
	up.archiveDir = filepath.Join(fx.root, "wal")
	if _, err := storeInit(env, up, false); err == nil || !strings.Contains(err.Error(), "--force-config") {
		t.Fatalf("init --archive-dir over a rendered config: %v", err)
	}
	if _, err := os.Lstat(up.archiveDir); !os.IsNotExist(err) {
		t.Fatal("a refused init created the archive dir")
	}
	res, err := storeInit(env, up, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) == 0 {
		t.Fatal("expected restart and same-device warnings")
	}
	meta, _, _ := loadStoreClusterMeta(fx.paths.ClusterMetaPath())
	if meta.WALArchive == nil || meta.WALArchive.ArchiveDir != up.archiveDir || meta.WALArchive.Helper != helper || meta.WALArchive.ArchiveTimeoutSec != 60 {
		t.Fatalf("recorded %+v", meta.WALArchive)
	}
	// Later commands find the archive without the flag; init stays idempotent.
	if _, err := storeInit(env, fx.flags, false); err != nil {
		t.Fatalf("re-init without --archive-dir: %v", err)
	}
	fx.stopPG()
	fx.startPG(t)

	// Everything on one device: doctor fails closed unless overridden, and an
	// override never reports protection.
	rep, _ = storeDoctorWith(env, fx.flags, storeDoctorOptions{})
	if rep.OK || !hasFailedCheck(rep.Checks, "archive_failure_domain") || !hasFailedCheck(rep.Checks, "backup_failure_domain") {
		t.Fatalf("same-device doctor: %v", failedChecks(rep.Checks))
	}
	if _, err := storeBaseBackup(env, fx.flags, storeBaseBackupOptions{}); err == nil || !strings.Contains(err.Error(), "failure_domain") {
		t.Fatalf("basebackup on one device: %v", err)
	}
	rep, err = storeDoctorWith(env, fx.flags, storeDoctorOptions{AllowSameDevice: true})
	if err != nil || !rep.OK || rep.WAL.MediaLossProtected || rep.WAL.FailureDomain.Override != "operator" {
		t.Fatalf("--allow-same-device: %v %v %+v", err, failedChecks(rep.Checks), rep.WAL)
	}
	base, err := storeBaseBackup(env, fx.flags, storeBaseBackupOptions{AllowSameDevice: true})
	if err != nil || base.MediaLossProtected || base.FailureDomainOverride != "operator" {
		t.Fatalf("basebackup --allow-same-device: %v %+v", err, base)
	}
	// The release gate has no operator override.
	st, _ := storeWALStatus(env, fx.flags, storeWALStatusOptions{AckCurrent: true, Switch: true, Wait: 20 * time.Second})
	if st.OK || st.MediaLossProtected || !hasFailedCheck(st.Checks, "archive_failure_domain") {
		t.Fatalf("status on one device: ok=%v %v", st.OK, failedChecks(st.Checks))
	}
}
