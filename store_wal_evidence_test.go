package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Exercise the very same proof used before base manifest publication. A
// listed, readable segment is not necessarily the right durable segment.
func TestStoreWALBaseArchiveEvidence(t *testing.T) {
	const size = 1 << 20
	start := pgLSN(size)
	seg := walSegmentName(1, 1, size)
	data := make([]byte, size)
	binary.NativeEndian.PutUint16(data[2:4], 2)
	binary.NativeEndian.PutUint32(data[4:8], 1)
	binary.NativeEndian.PutUint64(data[8:16], uint64(start))
	binary.NativeEndian.PutUint64(data[24:32], 1234)
	binary.NativeEndian.PutUint32(data[32:36], size)
	archive, streamed, status := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(path string, content []byte) {
		t.Helper()
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(archive, seg)
	write(file, data)
	write(filepath.Join(streamed, seg), data)
	dev, err := storeDeviceID(archive)
	if err != nil {
		t.Fatal(err)
	}
	proof := walRangeCheck{device: dev, statusDir: status, streamedDir: streamed, stop: start + 8192}
	prove := func() error {
		_, err := waitStoreWALArchived(context.Background(), archive, 1, 1, 1, size, "1234", proof, 0)
		return err
	}
	var synced []string
	proof.sync = func(f *os.File) error {
		synced = append(synced, f.Name())
		return f.Sync()
	}
	if err := prove(); err != nil || len(synced) != 2 || synced[0] != file || synced[1] != archive {
		t.Fatalf("valid archive: %v; sync order %v", err, synced)
	}
	for _, tc := range []struct {
		name string
		make func([]byte) []byte
	}{
		{"short", func(b []byte) []byte { return b[:size-1] }},
		{"foreign cluster", func(b []byte) []byte { b[24] ^= 1; return b }},
		{"different record bytes before stop", func(b []byte) []byte { b[8000] ^= 1; return b }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(file, tc.make(bytes.Clone(data)))
			if err := prove(); err == nil {
				t.Fatal("invalid archived contents accepted as base coverage")
			}
		})
	}
	write(file, data)
	fault := errors.New("synthetic sync failure")
	for _, bad := range []string{file, archive} {
		proof.sync = func(f *os.File) error {
			if f.Name() == bad {
				return fault
			}
			return nil
		}
		if err := prove(); !errors.Is(err, fault) {
			t.Fatalf("sync failure for %s: %v", bad, err)
		}
	}
	// A replacement between file verification and directory fsync is not
	// the descriptor we verified, even if its name and bytes are identical.
	proof.sync = func(f *os.File) error {
		if f.Name() == archive {
			write(file+".new", data)
			return os.Rename(file+".new", file)
		}
		return nil
	}
	if err := prove(); err == nil || !strings.Contains(err.Error(), "changed during") {
		t.Fatalf("replacement falsely confirmed: %v", err)
	}
	// Simulate a helper blocked between linking the completed copy and
	// reporting success. The .ready marker arrives *after* an earlier empty
	// source scan and an archive listing; evidence must still be refused.
	proof.sync = func(f *os.File) error {
		if f.Name() == archive {
			write(filepath.Join(status, seg+".ready"), nil)
		}
		return nil
	}
	if err := prove(); !errors.Is(err, errWALPending) {
		t.Fatalf("still-pending segment certified: %v", err)
	}
}

// A broken archive command can report success while the streamed backup is
// valid. Even then the public operation must leave no published manifest.
func TestStoreWALIntegrationBaseRejectsIncompleteArchive(t *testing.T) {
	wf := newWALFixture(t, time.Hour)
	helper := wf.paths.WALHelper
	original := helper + ".original"
	if err := os.Rename(helper, original); err != nil {
		t.Fatal(err)
	}
	const stub = `#!/bin/sh
case "$7" in
  *.*) exec "$0.original" "$@" ;;
  *) umask 077; printf 'incomplete' > "$5/$7.gz" ;;
esac
`
	if err := os.WriteFile(helper, []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	m, err := storeBaseBackup(wf.env, wf.flags, storeBaseBackupOptions{Wait: 10 * time.Second})
	if err == nil || m.ID != "" || !strings.Contains(err.Error(), "gzip") {
		t.Fatalf("expected archive verification refusal before publication: %v %+v", err, m)
	}
	entries, err := os.ReadDir(filepath.Join(wf.paths.BackupDir, storeBaseBackupSubdir))
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed verification left a backup or staging directory: %v %v", entries, err)
	}
}

func TestStoreWALVerifySegmentsCache(t *testing.T) {
	const size = 1 << 20
	makeSeg := func(segno uint64) (string, []byte) {
		data := make([]byte, size)
		binary.NativeEndian.PutUint16(data[2:4], 2)
		binary.NativeEndian.PutUint32(data[4:8], 1)
		binary.NativeEndian.PutUint64(data[8:16], uint64(walSegStart(segno, size)))
		binary.NativeEndian.PutUint64(data[24:32], 1234)
		binary.NativeEndian.PutUint32(data[32:36], size)
		return walSegmentName(1, segno, size), data
	}
	seg1, data1 := makeSeg(1)
	seg2, data2 := makeSeg(2)
	archiveDir, statusDir := t.TempDir(), t.TempDir()
	write := func(path string, content []byte) {
		t.Helper()
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file1 := filepath.Join(archiveDir, seg1)
	file2 := filepath.Join(archiveDir, seg2)
	write(file1, data1)
	dev, err := storeDeviceID(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	path := []walTimeline{{TLI: 1}}

	// A sync failure must not commit entries to the cache.
	failCache := newWALVerifyCache()
	syncFault := errors.New("synthetic dir sync failure")
	a, err := readStoreWALArchive(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	var synced []string
	check := walRangeCheck{
		device:    dev,
		statusDir: statusDir,
		cache:     failCache,
		sync: func(f *os.File) error {
			synced = append(synced, f.Name())
			if f.Name() == archiveDir {
				return syncFault
			}
			return f.Sync()
		},
	}
	if err := a.verifySegments(context.Background(), path, 1, 1, size, "1234", check); !errors.Is(err, syncFault) {
		t.Fatalf("dir sync failure: %v", err)
	}
	synced = nil
	check.sync = func(f *os.File) error {
		synced = append(synced, f.Name())
		return f.Sync()
	}
	if err := a.verifySegments(context.Background(), path, 1, 1, size, "1234", check); err != nil {
		t.Fatalf("retry after failed dir sync: %v", err)
	}
	if !slices.Equal(synced, []string{file1, archiveDir}) {
		t.Fatalf("after failed dir sync expected full resync [%s %s], got %v", file1, archiveDir, synced)
	}

	// Second poll with unchanged files must perform zero file or dir fsyncs.
	synced = nil
	if err := a.verifySegments(context.Background(), path, 1, 1, size, "1234", check); err != nil {
		t.Fatalf("cached poll: %v", err)
	}
	if len(synced) != 0 {
		t.Fatalf("unchanged poll re-synced %v; want 0 syncs", synced)
	}

	// Pending .ready markers are still sampled fresh on cache hits.
	ready1 := filepath.Join(statusDir, seg1+".ready")
	write(ready1, nil)
	synced = nil
	if err := a.verifySegments(context.Background(), path, 1, 1, size, "1234", check); !errors.Is(err, errWALPending) {
		t.Fatalf("pending .ready ignored on cache hit: %v", err)
	}
	if len(synced) != 0 {
		t.Fatalf("pending poll re-synced %v; want 0 syncs", synced)
	}
	if err := os.Remove(ready1); err != nil {
		t.Fatal(err)
	}

	// When segment 2 arrives, only segment 2 and the archive dir are synced.
	write(file2, data2)
	a, err = readStoreWALArchive(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	synced = nil
	if err := a.verifySegments(context.Background(), path, 1, 2, size, "1234", check); err != nil {
		t.Fatalf("poll with new seg2: %v", err)
	}
	if !slices.Equal(synced, []string{file2, archiveDir}) {
		t.Fatalf("poll with seg2 synced %v; want only [%s %s]", synced, file2, archiveDir)
	}

	// Replacing segment 1 (new inode) invalidates its cache entry and catches corruption.
	bad := bytes.Clone(data1)
	bad[24] ^= 1 // wrong cluster system identifier
	tmp := filepath.Join(archiveDir, ".replace")
	write(tmp, bad)
	if err := os.Rename(tmp, file1); err != nil {
		t.Fatal(err)
	}
	if err := a.verifySegments(context.Background(), path, 1, 2, size, "1234", check); err == nil {
		t.Fatal("replaced corrupt segment passed through cache")
	}
}

func TestStoreWALDrillShutdownConfirmation(t *testing.T) {
	t.Run("clean SIGINT", func(t *testing.T) {
		exited := make(chan struct{})
		var sigs []os.Signal
		err := stopStoreDrill(exited, func(s os.Signal) error {
			sigs = append(sigs, s)
			close(exited)
			return nil
		}, func() error { return nil }, time.Second, time.Second)
		if err != nil || !slices.Equal(sigs, []os.Signal{os.Interrupt}) {
			t.Fatalf("clean SIGINT: err=%v sigs=%v", err, sigs)
		}
	})

	t.Run("escalates SIGINT to SIGQUIT and reports uncertainty", func(t *testing.T) {
		exited := make(chan struct{})
		var sigs []os.Signal
		err := stopStoreDrill(exited, func(s os.Signal) error {
			sigs = append(sigs, s)
			if s == syscall.SIGQUIT {
				close(exited)
			}
			return nil
		}, func() error { return nil }, 5*time.Millisecond, time.Second)
		if err == nil || !strings.Contains(err.Error(), "SIGQUIT") || !slices.Equal(sigs, []os.Signal{os.Interrupt, syscall.SIGQUIT}) {
			t.Fatalf("SIGQUIT escalation: err=%v sigs=%v", err, sigs)
		}
	})

	t.Run("unconfirmed after SIGINT and SIGQUIT", func(t *testing.T) {
		exited := make(chan struct{})
		var sigs []os.Signal
		err := stopStoreDrill(exited, func(s os.Signal) error {
			sigs = append(sigs, s)
			return nil
		}, func() error {
			t.Fatal("stop claimed a process that had not exited")
			return nil
		}, 5*time.Millisecond, 5*time.Millisecond)
		if err == nil || !slices.Equal(sigs, []os.Signal{os.Interrupt, syscall.SIGQUIT}) {
			t.Fatalf("unconfirmed shutdown: sigs=%v, err=%v", sigs, err)
		}
	})

	t.Run("already exited preserves wait error", func(t *testing.T) {
		exited := make(chan struct{})
		close(exited)
		fault := errors.New("abnormal postmaster exit")
		if err := stopStoreDrill(exited, func(os.Signal) error {
			t.Fatal("signalled an exited postmaster")
			return nil
		}, func() error { return fault }, time.Second, time.Second); !errors.Is(err, fault) {
			t.Fatalf("lost wait error: %v", err)
		}
	})
}

// TestStoreWALStubPostgres is the disposable postgres stub used by
// TestStoreWALIntegrationRecoveryEvidence. Unlike a POSIX shell trap, Go's
// signal.Notify overrides inherited SIG_IGN so tests remain reliable when the
// runner is launched as a background job of a non-interactive shell.
func TestStoreWALStubPostgres(t *testing.T) {
	if os.Getenv("QM_TEST_STORE_WAL_STUB_PG") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if slices.Contains(args, "--version") {
		cmd := exec.Command(os.Getenv("QM_TEST_STUB_PG_REAL"), "--version")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				os.Exit(ee.ExitCode())
			}
			os.Exit(1)
		}
		os.Exit(0)
	}
	code, _ := strconv.Atoi(os.Getenv("QM_TEST_STUB_PG_EXIT"))
	ignoreInt := os.Getenv("QM_TEST_STUB_PG_IGNORE_INT") == "1"
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, os.Interrupt, syscall.SIGQUIT)
	deadline := time.After(30 * time.Second)
	for {
		select {
		case sig := <-ch:
			if sig == os.Interrupt && ignoreInt {
				continue
			}
			os.Exit(code)
		case <-deadline:
			os.Exit(99)
		}
	}
}

func writeStoreWALStubPostgres(t *testing.T, dir, name, realPG string, exitCode int, ignoreInt bool) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(dir, name)
	ignoreVal := "0"
	if ignoreInt {
		ignoreVal = "1"
	}
	script := fmt.Sprintf("#!/bin/sh\nexec env QM_TEST_STORE_WAL_STUB_PG=1 QM_TEST_STUB_PG_REAL=%s QM_TEST_STUB_PG_EXIT=%d QM_TEST_STUB_PG_IGNORE_INT=%s %s -test.run='^TestStoreWALStubPostgres$' -test.count=1 -- \"$@\"\n",
		shellQuoteTest(realPG), exitCode, ignoreVal, shellQuoteTest(self))
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return stub
}

func TestStoreWALIntegrationRecoveryEvidence(t *testing.T) {
	wf := newWALFixture(t, time.Hour)
	wf.value(t, "CREATE TABLE wal_evidence(i int)")
	older, err := storeBaseBackup(wf.env, wf.flags, storeBaseBackupOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wf.value(t, "INSERT INTO wal_evidence VALUES (42)")
	target := wf.value(t, "SELECT pg_current_wal_flush_lsn()")
	newer, err := storeBaseBackup(wf.env, wf.flags, storeBaseBackupOptions{})
	if err != nil || mustLSN(t, newer.StopLSN) <= mustLSN(t, target) {
		t.Fatalf("second base did not span the target: %v %v", newer, err)
	}
	for _, tc := range []struct{ ack, wantBase string }{{older.StartLSN, ""}, {target, older.ID}} {
		st, err := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: tc.ack, Wait: 10 * time.Second})
		if err != nil || st.Ack == nil || st.OK != (tc.wantBase != "") || st.Ack.Covered != st.OK {
			t.Fatalf("status for %s: %v %+v", tc.ack, err, st)
		}
		if tc.wantBase != "" && (st.BaseBackup == nil || st.BaseBackup.ID != tc.wantBase) {
			t.Fatalf("selected %+v for ack %s; want %s", st.BaseBackup, tc.ack, tc.wantBase)
		}
	}

	// Lost child history with surviving child WAL must not be read as the
	// end of parent history. Naming the parent deliberately still works.
	child := filepath.Join(wf.paths.ArchiveDir, walSegmentName(2, 17, testSegSize)+".partial")
	if err := os.WriteFile(child, []byte("child evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{Base: older.ID, TargetLatest: true, Drill: true}); err == nil || !hasFailedCheck(r.Checks, "required_wal") || !strings.Contains(err.Error(), "00000002.history") {
		t.Fatalf("ambiguous latest: %v %+v", err, r)
	}
	if r, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{Base: older.ID, TargetTimeline: "1", TargetLSN: target, Drill: true}); err != nil || !r.OK {
		t.Fatalf("explicit parent: %v %+v", err, r)
	}

	// The fixture runner mounts an empty replacement volume. No staging
	// should be attempted on its parent, and the mount stays untouched.
	if _, err := os.Stat("/replacement"); err == nil {
		opts := storeRecoverOptions{Base: older.ID, TargetTimeline: "1", TargetLSN: target, Into: "/replacement"}
		if r, err := storeRecover(wf.env, wf.flags, opts); err == nil || !hasFailedCheck(r.Checks, "into") {
			t.Fatalf("restore to mount root: %v %+v", err, r)
		}
		if entries, err := os.ReadDir(opts.Into); err != nil || len(entries) != 0 {
			t.Fatalf("refusal changed the mount root: %v %v", entries, err)
		}
		opts.Into = "/replacement/pgdata"
		if r, err := storeRecover(wf.env, wf.flags, opts); err != nil || !r.OK {
			t.Fatalf("restore below mount root: %v %+v", err, r)
		}
	}

	// Record an actual startup timeout. A foreground process receives the
	// stop signal even if it has not started accepting connections. If it
	// exits abnormally or requires SIGQUIT escalation, retain PGDATA and
	// report both errors. Uses the Go signal.Notify stub so inherited SIG_IGN
	// on SIGINT (e.g. background test runs) cannot break shutdown handling.
	env := wf.env.withDefaults()
	original := env.Platform.lookPath
	origFast, origQuit := storeDrillFastShutdownTimeout, storeDrillQuitShutdownTimeout
	t.Cleanup(func() {
		storeDrillFastShutdownTimeout = origFast
		storeDrillQuitShutdownTimeout = origQuit
	})
	for _, tc := range []struct {
		name          string
		code          int
		ignoreInt     bool
		wantUncertain bool
	}{
		{name: "timed out startup, stop exit 0", code: 0, ignoreInt: false, wantUncertain: false},
		{name: "timed out startup, stop exit 43", code: 43, ignoreInt: false, wantUncertain: true},
		{name: "timed out startup, SIGINT ignored escalates to SIGQUIT", code: 0, ignoreInt: true, wantUncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ignoreInt {
				storeDrillFastShutdownTimeout = 200 * time.Millisecond
				storeDrillQuitShutdownTimeout = 5 * time.Second
			} else {
				storeDrillFastShutdownTimeout = origFast
				storeDrillQuitShutdownTimeout = origQuit
			}
			stub := writeStoreWALStubPostgres(t, wf.root, fmt.Sprintf("postgres-%d-%t", tc.code, tc.ignoreInt), wf.bins.Postgres, tc.code, tc.ignoreInt)
			env.Platform.lookPath = func(name string) (string, error) {
				if name == "postgres" {
					return stub, nil
				}
				return original(name)
			}
			r, err := storeRecover(env, wf.flags, storeRecoverOptions{Base: older.ID, TargetTimeline: "1", TargetLSN: target, Drill: true, Timeout: time.Second})
			if err == nil || r.OK || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errDrillShutdownUncertain) != tc.wantUncertain {
				t.Fatalf("timeout/stop error: %v %+v", err, r)
			}
			if tc.ignoreInt && !strings.Contains(err.Error(), "SIGQUIT") {
				t.Fatalf("expected SIGQUIT escalation error, got: %v", err)
			}
			_, statErr := os.Stat(r.Into)
			if (!tc.wantUncertain && !os.IsNotExist(statErr)) || (tc.wantUncertain && statErr != nil) {
				t.Fatalf("unexpected retained drill data (wantUncertain=%t): %v", tc.wantUncertain, statErr)
			}
		})
	}
}

// TestStoreWALIntegrationExactTargetStraddle verifies that store wal status
// and store recover --target-lsn agree with PostgreSQL when the WAL record
// starting at the target LSN straddles into an unarchived next segment.
func TestStoreWALIntegrationExactTargetStraddle(t *testing.T) {
	wf := newWALFixture(t, time.Hour)
	wf.value(t, "CREATE TABLE wal_straddle_fill (id serial PRIMARY KEY, payload text NOT NULL)")
	wf.value(t, "ALTER TABLE wal_straddle_fill ALTER COLUMN payload SET STORAGE EXTERNAL")
	// No index on wal_straddle_fpi and EXTERNAL storage with incompressible
	// inline values so UPDATE emits a single Heap/HOT_UPDATE WAL record
	// carrying a ~5.8 KiB full-page image of page 0.
	wf.value(t, "CREATE TABLE wal_straddle_fpi (id int NOT NULL, pad text NOT NULL)")
	wf.value(t, "ALTER TABLE wal_straddle_fpi ALTER COLUMN pad SET STORAGE EXTERNAL")
	wf.value(t, "INSERT INTO wal_straddle_fpi SELECT g, (SELECT string_agg(md5((g*1000 + k)::text), '') FROM generate_series(1, 45) k) FROM generate_series(1, 3) g")
	wf.value(t, "CREATE TABLE wal_straddle_marker (tag text NOT NULL)")

	base, err := storeBaseBackup(wf.env, wf.flags, storeBaseBackupOptions{})
	if err != nil {
		t.Fatalf("basebackup: %v", err)
	}
	segSize := base.WALSegmentSize
	curFlush := func() pgLSN {
		return mustLSN(t, wf.value(t, "SELECT pg_current_wal_flush_lsn()"))
	}
	remInSeg := func(l pgLSN) int64 {
		return segSize - int64(uint64(l)%uint64(segSize))
	}

	// Position the WAL flush pointer within the final ~2.5 KiB of a segment,
	// commit our marker row, then emit a single post-checkpoint full-page
	// UPDATE (>4.5 KiB) starting at target so it straddles into the next segment.
	var target pgLSN
	var targetSeg uint64
	for attempt := 0; attempt < 5; attempt++ {
		for rem := remInSeg(curFlush()); rem > 131072; rem = remInSeg(curFlush()) {
			chunk := min(int(rem-98304), 524288)
			if chunk < 8192 {
				chunk = 8192
			}
			wf.value(t, fmt.Sprintf("INSERT INTO wal_straddle_fill (payload) VALUES (repeat('a', %d))", chunk))
		}
		// Checkpoint well before the segment boundary, then touch the fill and
		// marker tables once so their own FPIs are already emitted before we
		// approach the segment end; leave wal_straddle_fpi untouched until target.
		wf.value(t, "CHECKPOINT")
		wf.value(t, "INSERT INTO wal_straddle_fill (payload) VALUES (repeat('p', 400))")
		wf.value(t, "INSERT INTO wal_straddle_marker VALUES ('warmup')")
		for rem := remInSeg(curFlush()); rem > 16384 && rem < 262144; rem = remInSeg(curFlush()) {
			wf.value(t, "INSERT INTO wal_straddle_fill (payload) VALUES (repeat('b', 3000))")
		}
		for rem := remInSeg(curFlush()); rem > 2500 && rem < 262144; rem = remInSeg(curFlush()) {
			wf.value(t, "INSERT INTO wal_straddle_fill (payload) VALUES (repeat('c', 400))")
		}
		wf.value(t, "INSERT INTO wal_straddle_marker VALUES ('before-straddle')")
		target = curFlush()
		rem := remInSeg(target)
		t.Logf("attempt %d: target=%s rem=%d", attempt, target, rem)
		if rem < 64 || rem > 2500 {
			target = 0
			continue
		}
		targetSeg = walSegNo(target, segSize)
		// First update to wal_straddle_fpi after CHECKPOINT logs a full-page
		// image (~4.5+ KiB of incompressible tuple data on page 0 plus the
		// ~1.4 KiB new tuple), starting at target and straddling into targetSeg+1.
		wf.value(t, "UPDATE wal_straddle_fpi SET pad = (SELECT string_agg(md5((999000 + k)::text), '') FROM generate_series(1, 45) k) WHERE id = 1")
		after := curFlush()
		if walSegNo(after, segSize) == targetSeg+1 {
			break
		}
		target = 0
	}
	if target == 0 {
		t.Fatal("failed to construct a straddling WAL record across a segment boundary")
	}

	segName := walSegmentName(1, targetSeg, segSize)
	nextSegName := walSegmentName(1, targetSeg+1, segSize)
	waitForStore(t, "straddled segment "+segName+" to be archived", 30*time.Second, func() bool {
		a, err := readStoreWALArchive(wf.paths.ArchiveDir)
		return err == nil && a.has(segName)
	})
	arch, err := readStoreWALArchive(wf.paths.ArchiveDir)
	if err != nil {
		t.Fatal(err)
	}
	if arch.has(nextSegName) {
		t.Fatalf("unexpectedly archived continuation segment %s before switch", nextSegName)
	}

	// Both status and recover --target-lsn must refuse while nextSegName is unarchived.
	st, err := storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: target.String()})
	if err != nil {
		t.Fatalf("storeWALStatus error: %v", err)
	}
	if st.OK || st.Ack == nil || st.Ack.Covered || !strings.Contains(st.Ack.Uncovered, "straddles") || !strings.Contains(st.Ack.Uncovered, nextSegName) {
		t.Fatalf("status falsely certified straddling target %s (archived=%s): ok=%v ack=%+v checks=%v", target, st.ArchivedLSN, st.OK, st.Ack, failedChecks(st.Checks))
	}

	into := filepath.Join(wf.root, "straddle-restore")
	if r, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{Base: base.ID, TargetLSN: target.String(), Into: into}); err == nil || !hasFailedCheck(r.Checks, "required_wal") || !strings.Contains(err.Error(), nextSegName) || !strings.Contains(err.Error(), "straddles") {
		t.Fatalf("recover --target-lsn accepted straddling target without %s: err=%v res=%+v", nextSegName, err, r)
	}
	if _, err := os.Lstat(into); !os.IsNotExist(err) {
		t.Fatalf("recover touched --into %s on straddle refusal: %v", into, err)
	}
	if r, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{Base: base.ID, TargetLSN: target.String(), Drill: true}); err == nil || !hasFailedCheck(r.Checks, "required_wal") {
		t.Fatalf("recover --drill accepted straddling target without %s: err=%v res=%+v", nextSegName, err, r)
	}

	// Data archived so far remains recoverable with --target-latest.
	if r, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{Base: base.ID, TargetLatest: true, Drill: true}); err != nil || !r.OK {
		t.Fatalf("recover --target-latest drill failed before continuation segment: %v %+v", err, r)
	}

	// Archiving the continuation segment via --switch makes both status and
	// exact-target recovery pass, with RequiredThrough and qm-required-wal
	// covering nextSegName.
	st, err = storeWALStatus(wf.env, wf.flags, storeWALStatusOptions{AckLSN: target.String(), Switch: true, Wait: 30 * time.Second})
	if err != nil || !st.OK || st.Ack == nil || !st.Ack.Covered || !st.Switched {
		t.Fatalf("status --switch after straddle: err=%v ok=%v switched=%v ack=%+v checks=%v", err, st.OK, st.Switched, st.Ack, failedChecks(st.Checks))
	}
	rec, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{Base: base.ID, TargetLSN: target.String(), Into: into})
	if err != nil || !rec.OK {
		t.Fatalf("recover --into after continuation archived: %v %+v", err, rec)
	}
	if rec.RequiredThrough != nextSegName {
		t.Fatalf("RequiredThrough = %s, want %s (continuation segment)", rec.RequiredThrough, nextSegName)
	}
	reqRaw, err := os.ReadFile(filepath.Join(into, "qm-required-wal"))
	if err != nil || !strings.Contains(string(reqRaw), nextSegName) {
		t.Fatalf("qm-required-wal missing continuation %s: err=%v content=%q", nextSegName, err, string(reqRaw))
	}
	drill, err := storeRecover(wf.env, wf.flags, storeRecoverOptions{Base: base.ID, TargetLSN: target.String(), Drill: true})
	if err != nil || !drill.OK || drill.Drill == nil {
		t.Fatalf("recover --drill after continuation archived: %v %+v", err, drill)
	}
	if mustLSN(t, drill.Drill.RecoveredLSN) < target {
		t.Fatalf("drill recovered %s, before target %s", drill.Drill.RecoveredLSN, target)
	}
}
