package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestStoreWALDrillShutdownConfirmation(t *testing.T) {
	exited := make(chan struct{})
	sent := false
	err := stopStoreDrill(exited, func() error { sent = true; return nil }, func() error {
		t.Fatal("stop claimed a process that had not exited")
		return nil
	}, time.Millisecond)
	if err == nil || !sent {
		t.Fatalf("unconfirmed shutdown: signal=%t, err=%v", sent, err)
	}
	close(exited)
	fault := errors.New("abnormal postmaster exit")
	if err := stopStoreDrill(exited, func() error { t.Fatal("signalled an exited postmaster"); return nil }, func() error { return fault }, time.Second); !errors.Is(err, fault) {
		t.Fatalf("lost wait error: %v", err)
	}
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
	// exits abnormally, retain PGDATA and report both errors. Only the
	// disposable server executable is substituted; preparation is real.
	env := wf.env.withDefaults()
	original := env.Platform.lookPath
	for _, code := range []int{0, 43} {
		t.Run(fmt.Sprintf("timed out startup, stop exit %d", code), func(t *testing.T) {
			stub := filepath.Join(wf.root, fmt.Sprintf("postgres-%d", code))
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then exec %s --version; fi\ntrap 'exit %d' INT\nwhile :; do sleep 0.02; done\n", shellQuoteTest(wf.bins.Postgres), code)
			if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			env.Platform.lookPath = func(name string) (string, error) {
				if name == "postgres" {
					return stub, nil
				}
				return original(name)
			}
			r, err := storeRecover(env, wf.flags, storeRecoverOptions{Base: older.ID, TargetTimeline: "1", TargetLSN: target, Drill: true, Timeout: time.Second})
			if err == nil || r.OK || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errDrillShutdownUncertain) != (code != 0) {
				t.Fatalf("timeout/stop error: %v %+v", err, r)
			}
			_, statErr := os.Stat(r.Into)
			if (code == 0 && !os.IsNotExist(statErr)) || (code != 0 && statErr != nil) {
				t.Fatalf("unexpected retained drill data for exit %d: %v", code, statErr)
			}
		})
	}
}
