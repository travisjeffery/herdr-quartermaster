package main

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeWALArchiveSegments lays down count gzipped segments the range check
// accepts, so a test can corrupt or stall chosen ones.
func writeWALArchiveSegments(t *testing.T, dir string, size int64, count uint64) []string {
	t.Helper()
	var names []string
	for n := uint64(1); n <= count; n++ {
		data := make([]byte, size)
		binary.NativeEndian.PutUint16(data[2:4], 2)
		binary.NativeEndian.PutUint32(data[4:8], 1)
		binary.NativeEndian.PutUint64(data[8:16], uint64(walSegStart(n, size)))
		binary.NativeEndian.PutUint64(data[24:32], 1234)
		binary.NativeEndian.PutUint32(data[32:36], uint32(size))
		name := walSegmentName(1, n, size)
		f, err := os.Create(filepath.Join(dir, name+".gz"))
		if err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(f)
		if _, err := gz.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return names
}

func TestStoreWALVerifySegmentsParallelKeepsTheProof(t *testing.T) {
	const size = 1 << 20
	const count = 64
	archiveDir, statusDir := t.TempDir(), t.TempDir()
	names := writeWALArchiveSegments(t, archiveDir, size, count)
	dev, err := storeDeviceID(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := readStoreWALArchive(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	path := []walTimeline{{TLI: 1}}

	var mu sync.Mutex
	var synced []string
	check := walRangeCheck{
		device:    dev,
		statusDir: statusDir,
		sync: func(f *os.File) error {
			mu.Lock()
			synced = append(synced, f.Name())
			mu.Unlock()
			return f.Sync()
		},
	}
	if err := a.verifySegments(context.Background(), path, 1, count, size, "1234", check); err != nil {
		t.Fatalf("healthy range: %v", err)
	}
	// Every segment fsynced, and the directory still last: the directory
	// fsync is what makes the entries the workers read durable, so it
	// cannot race ahead of them.
	if len(synced) != count+1 || synced[len(synced)-1] != archiveDir {
		t.Fatalf("synced %d files ending in %q; want %d segments then the directory", len(synced), synced[len(synced)-1], count)
	}
	seen := map[string]bool{}
	for _, name := range synced[:count] {
		seen[filepath.Base(name)] = true
	}
	for _, name := range names {
		if !seen[name+".gz"] {
			t.Fatalf("segment %s was never synced", name)
		}
	}

	// Two corrupt segments: whichever worker trips first, the operator
	// hears about the earliest bad object, the same answer the serial
	// check gave.
	for _, n := range []int{60, 3} {
		file := filepath.Join(archiveDir, names[n-1]+".gz")
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		raw[len(raw)-5] ^= 0xff // inside the gzip trailer's CRC
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	err = a.verifySegments(context.Background(), path, 1, count, size, "1234", walRangeCheck{})
	if err == nil || !strings.Contains(err.Error(), names[2]) {
		t.Fatalf("corrupt range reported %v; want the earliest bad segment %s", err, names[2])
	}
}

// A read that never comes back — a hung mount, a dying disk — must not hang
// the command with it. The check says how far it got and that the answer is
// unknown, rather than waiting or guessing.
func TestStoreWALVerifySegmentsStuckReadTimesOut(t *testing.T) {
	const size = 1 << 20
	archiveDir := t.TempDir()
	names := writeWALArchiveSegments(t, archiveDir, size, 32)
	dev, err := storeDeviceID(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := readStoreWALArchive(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	defer close(release)
	check := walRangeCheck{
		device: dev,
		sync: func(f *os.File) error {
			if filepath.Base(f.Name()) == names[0]+".gz" {
				<-release
			}
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = a.verifySegments(ctx, []walTimeline{{TLI: 1}}, 1, 32, size, "1234", check)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "integrity is unknown") {
		t.Fatalf("stuck read: %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("stuck read took %s to give up", took)
	}
}

func TestStoreWALStatusOnlyLagging(t *testing.T) {
	const size = 16 << 20
	lagging := func() storeWALStatusResult {
		return storeWALStatusResult{
			MediaLossProtected: true,
			WALSegmentSize:     size,
			FlushedLSN:         "0/9202E0B0",
			ArchivedLSN:        "0/92000000",
			ArchivedThrough:    "000000010000000000000091",
			FirstMissing:       "000000010000000000000092",
			ArchiveTimeoutSec:  60,
			Ack:                &storeWALAck{LSN: "0/9202E0B0", Uncovered: "(0/92000000, 0/9202E0B0]"},
			Checks: []storeCheckResult{
				{Name: "wal_archive_contiguous", OK: true},
				{Name: "wal_ack", OK: false},
			},
		}
	}
	if !storeWALStatusOnlyLagging(lagging()) {
		t.Fatal("archive stopping where the current segment begins should read as lag")
	}
	for name, breakIt := range map[string]func(*storeWALStatusResult){
		"backlog of completed segments": func(r *storeWALStatusResult) { r.ArchivedLSN = "0/90000000" },
		"gap in the archive": func(r *storeWALStatusResult) {
			r.Checks[0].OK = false
		},
		"corrupt segment": func(r *storeWALStatusResult) {
			r.Checks = append(r.Checks, storeCheckResult{Name: "wal_segment_integrity", OK: false})
			r.ArchivedThrough = ""
		},
		"stuck archiver": func(r *storeWALStatusResult) {
			r.Checks = append(r.Checks, storeCheckResult{Name: "wal_archiver", OK: false})
		},
		"timed out": func(r *storeWALStatusResult) {
			r.Checks = append(r.Checks, storeCheckResult{Name: "wal_timeout", OK: false})
		},
		"already covered": func(r *storeWALStatusResult) { r.Ack.Covered = true },
		"no ack":          func(r *storeWALStatusResult) { r.Ack = nil },
		"same device":     func(r *storeWALStatusResult) { r.MediaLossProtected = false },
		"corrupt base backup": func(r *storeWALStatusResult) {
			r.Checks = append(r.Checks, storeCheckResult{Name: "wal_base_integrity", OK: false})
		},
		"no ack check": func(r *storeWALStatusResult) { r.Checks = r.Checks[:1] },
	} {
		t.Run(name, func(t *testing.T) {
			res := lagging()
			breakIt(&res)
			if storeWALStatusOnlyLagging(res) {
				t.Fatal("got the gentle lag wording")
			}
		})
	}
}
