package main

import (
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

// verifySegments reads the required archive, not just the directory listing.
// PostgreSQL's long page header binds each segment to the cluster, starting
// address and segment size. A child timeline's first segment can begin with
// pages from its parent. gzip verifies its trailer on the read through EOF.
// This is a physical preflight, not a substitute for PostgreSQL replay.
func (a storeWALArchive) verifySegments(path []walTimeline, first, last uint64, size int64, system string) error {
	id, err := strconv.ParseUint(system, 10, 64)
	if err != nil || id == 0 {
		return fmt.Errorf("invalid database system identifier %q", system)
	}
	for n := first; n <= last; n++ {
		name := walSegmentName(walTimelineForSegment(path, n, size), n, size)
		stored := a.files[name]
		if stored == "" {
			return fmt.Errorf("missing segment %s", name)
		}
		// At a timeline fork mid-segment, the page at offset zero came
		// from the timeline active at its starting address.
		start := walSegStart(n, size)
		var pageTLI uint32
		for _, t := range path {
			if t.Begin <= start {
				pageTLI = t.TLI
			}
		}
		if err := verifyStoreWALSegment(filepath.Join(a.Dir, stored), id, pageTLI, start, size); err != nil {
			return fmt.Errorf("segment %s: %w", name, err)
		}
	}
	return nil
}

func verifyStoreWALSegment(file string, id uint64, timeline uint32, addr pgLSN, size int64) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(file, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	}
	var h [40]byte // XLogLongPageHeaderData on supported 64-bit hosts
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return err
	}
	order := binary.NativeEndian
	if order.Uint16(h[2:4])&2 == 0 || order.Uint32(h[4:8]) != timeline || order.Uint64(h[8:16]) != uint64(addr) || order.Uint64(h[24:32]) != id || int64(order.Uint32(h[32:36])) != size {
		return fmt.Errorf("WAL long header does not match cluster %d, timeline %d, address %s and size %d", id, timeline, addr, size)
	}
	n, err := io.Copy(io.Discard, io.LimitReader(r, size-int64(len(h))+1))
	if err != nil {
		return err
	}
	if n+int64(len(h)) != size {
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
