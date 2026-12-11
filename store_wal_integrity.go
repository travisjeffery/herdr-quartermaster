package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// The base subdirectory must actually be on the device doctor checked;
// a mount nested below the configured backup directory is not evidence.
func storeBaseDevice(p storePaths, dir string) error {
	root, err := storeDeviceID(p.BackupDir)
	if err != nil {
		return err
	}
	actual, err := storeDeviceID(dir)
	if err != nil {
		return err
	}
	if root != actual || storePathWithin(dir, p.PGData) {
		return fmt.Errorf("physical base %s must be outside PGDATA on the configured backup device", dir)
	}
	return nil
}

// A restore preflight only reads. A source-side evidence check independently
// fsyncs the descriptors it verified, then fsyncs the archive directory. It
// does not infer durability from another process's link or an old stats sample.
// For base publication, compare the bytes required through the consistency
// point with pg_basebackup's independently verified streamed WAL, too.
var errWALPending = errors.New("archiver has not confirmed this WAL file")

type walRangeCheck struct {
	statusDir   string
	sync        func(*os.File) error
	device      uint64
	streamedDir string
	stop        pgLSN
}

func (a storeWALArchive) verifySegments(path []walTimeline, first, last uint64, size int64, system string, check walRangeCheck) error {
	id, err := strconv.ParseUint(system, 10, 64)
	if err != nil || id == 0 {
		return fmt.Errorf("invalid database system identifier %q", system)
	}
	dir, err := os.OpenFile(a.Dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	anchor, err := dir.Stat()
	if err != nil {
		return err
	}
	device := uint64(anchor.Sys().(*syscall.Stat_t).Dev)
	if check.sync != nil && device != check.device {
		return errors.New("WAL archive moved off the checked device")
	}
	checked := make(map[string]os.FileInfo)
	verify := func(name string, read func(io.Reader) error) error {
		info, err := a.verifyObject(name, device, check.sync, read)
		if err == nil {
			checked[name] = info
		}
		return err
	}
	for i, t := range path {
		if t.TLI == 1 {
			continue
		}
		if err := verify(walHistoryFileName(t.TLI), func(r io.Reader) error {
			raw, err := readWALHistoryText(r)
			if err != nil {
				return err
			}
			hist, err := parseWALHistory(t.TLI, string(raw))
			if err != nil {
				return err
			}
			if len(hist) != i+1 || !slices.Equal(hist[:i], path[:i]) || hist[i].Begin != t.Begin {
				return errors.New("inconsistent timeline history")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for n := first; n <= last; n++ {
		name := walSegmentName(walTimelineForSegment(path, n, size), n, size)
		// A child timeline's first segment can begin with parent pages.
		start := walSegStart(n, size)
		var pageTLI uint32
		for _, t := range path {
			if t.Begin <= start {
				pageTLI = t.TLI
			}
		}
		if err := verify(name, func(r io.Reader) error {
			return verifyStoreWALSegment(r, name, id, pageTLI, start, size, check)
		}); err != nil {
			return err
		}
	}
	if check.sync != nil {
		if err := check.sync(dir); err != nil {
			return fmt.Errorf("fsync verified archive directory: %w", err)
		}
	}
	if err := sameArchiveEntry(a.Dir, anchor); err != nil {
		return err
	}
	// Match the synced directory entries to the file descriptors we read.
	for name, info := range checked {
		if err := sameArchiveEntry(filepath.Join(a.Dir, a.files[name]), info); err != nil {
			return err
		}
	}
	if check.statusDir != "" {
		return confirmNoPendingWAL(check.statusDir, checked)
	}
	return nil
}

func (a storeWALArchive) verifyObject(name string, device uint64, syncFile func(*os.File) error, read func(io.Reader) error) (os.FileInfo, error) {
	stored := a.files[name]
	if stored == "" {
		return nil, fmt.Errorf("missing archive file %s", name)
	}
	file := filepath.Join(a.Dir, stored)
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || uint64(fi.Sys().(*syscall.Stat_t).Dev) != device {
		return nil, fmt.Errorf("%s is not a regular file on the archive device", name)
	}
	var r io.Reader = f
	if strings.HasSuffix(stored, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		defer gz.Close()
		r = gz
	}
	if err := read(r); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if syncFile != nil {
		if err := syncFile(f); err != nil {
			return nil, fmt.Errorf("fsync verified %s: %w", name, err)
		}
	}
	return fi, nil
}

func confirmNoPendingWAL(statusDir string, checked map[string]os.FileInfo) error {
	// Sample source status *after* syncing, and for these specific
	// objects. Recycled WAL no longer has .done; our own fsync is the
	// durability proof even after PostgreSQL retires those markers.
	entries, err := os.ReadDir(statusDir)
	if err != nil {
		return err
	}
	ready := make(map[string]bool)
	for _, ent := range entries {
		if name, ok := strings.CutSuffix(ent.Name(), ".ready"); ok {
			ready[name] = true
		}
	}
	for name := range checked {
		if ready[name] {
			return fmt.Errorf("%w: %s", errWALPending, name)
		}
	}
	return nil
}

func sameArchiveEntry(path string, original os.FileInfo) error {
	now, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(original, now) || (original.Mode().IsRegular() && (original.Size() != now.Size() || original.ModTime() != now.ModTime())) {
		return fmt.Errorf("%s changed during WAL verification", path)
	}
	return nil
}

func verifyStoreWALSegment(r io.Reader, name string, id uint64, timeline uint32, addr pgLSN, size int64, check walRangeCheck) error {
	var h [40]byte // XLogLongPageHeaderData on supported 64-bit hosts
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return err
	}
	order := binary.NativeEndian
	if order.Uint16(h[2:4])&2 == 0 || order.Uint32(h[4:8]) != timeline || order.Uint64(h[8:16]) != uint64(addr) || order.Uint64(h[24:32]) != id || int64(order.Uint32(h[32:36])) != size {
		return fmt.Errorf("WAL long header does not match cluster %d, timeline %d, address %s and size %d", id, timeline, addr, size)
	}
	r = io.MultiReader(bytes.NewReader(h[:]), r)
	var prefix int64
	if check.streamedDir != "" {
		if check.stop <= addr {
			return errors.New("WAL range ends before archived segment")
		}
		prefix = int64(min(uint64(size), uint64(check.stop-addr)))
		f, err := os.Open(filepath.Join(check.streamedDir, name))
		if err != nil {
			return err
		}
		defer f.Close()
		source, archived := sha256.New(), sha256.New()
		if _, err := io.CopyN(source, f, prefix); err != nil {
			return err
		}
		if _, err := io.CopyN(archived, r, prefix); err != nil {
			return err
		}
		if !bytes.Equal(source.Sum(nil), archived.Sum(nil)) {
			return errors.New("archived contents differ from verified streamed WAL")
		}
	}
	n, err := io.Copy(io.Discard, io.LimitReader(r, size-prefix+1)) // includes gzip trailer check
	if err != nil {
		return err
	}
	if n+prefix != size {
		return fmt.Errorf("incorrect WAL length (expected %d bytes)", size)
	}
	return nil
}

// A hole followed by more WAL on this branch is not the end of its archive.
func (a storeWALArchive) hasLaterSegment(path []walTimeline, last uint64, size int64) bool {
	for name := range a.files {
		tli, n, ok := parseWALSegmentName(name, size)
		if ok && n > last && tli == walTimelineForSegment(path, n, size) {
			return true
		}
	}
	return false
}
