package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

type walFileIdentity struct {
	dev     uint64
	ino     uint64
	size    int64
	modTime int64
	mode    os.FileMode
}

func walObjectIdentity(fi os.FileInfo) (walFileIdentity, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return walFileIdentity{}, false
	}
	return walFileIdentity{
		dev:     uint64(st.Dev), //nolint:unconvert // Dev is int32 on darwin
		ino:     uint64(st.Ino),
		size:    fi.Size(),
		modTime: fi.ModTime().UnixNano(),
		mode:    fi.Mode(),
	}, true
}

type walVerifiedObjectKey struct {
	dirDev uint64
	dirIno uint64
	name   string
	stored string
	spec   string
	synced bool
}

type walTargetCacheKey struct {
	dirDev  uint64
	dirIno  uint64
	target  pgLSN
	dumpTLI uint32
	segSize int64
}

type walTargetSegRef struct {
	segno  uint64
	tli    uint32
	stored string
	id     walFileIdentity
}

type walTargetCacheEntry struct {
	endSeg    uint64
	last      uint64
	straddled bool
	segs      []walTargetSegRef
}

// walVerifyCache avoids re-reading, decompressing and fsyncing unchanged
// archive objects across --wait polls. Entries are committed only after full
// verification, file+directory fsync (when requested), and entry-identity
// confirmation; every hit still re-stats the path and re-checks source .ready
// markers fresh. The mutex covers objects and syncedDirs: range-check
// workers read them in parallel, and workers a timeout abandoned may
// still be reading when a later check commits.
type walVerifyCache struct {
	mu         sync.RWMutex
	objects    map[walVerifiedObjectKey]walFileIdentity
	syncedDirs map[walFileIdentity]bool
	targets    map[walTargetCacheKey]walTargetCacheEntry
}

func newWALVerifyCache() *walVerifyCache {
	return &walVerifyCache{
		objects:    make(map[walVerifiedObjectKey]walFileIdentity),
		syncedDirs: make(map[walFileIdentity]bool),
		targets:    make(map[walTargetCacheKey]walTargetCacheEntry),
	}
}

func (c *walVerifyCache) lookupObject(key walVerifiedObjectKey) (walFileIdentity, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if id, ok := c.objects[key]; ok {
		return id, true
	}
	if !key.synced {
		key.synced = true
		if id, ok := c.objects[key]; ok {
			return id, true
		}
	}
	return walFileIdentity{}, false
}

func walHistoryPathSpec(path []walTimeline) string {
	var b strings.Builder
	for i, t := range path {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d:%x:%x", t.TLI, uint64(t.Begin), uint64(t.End))
	}
	return b.String()
}

type walRangeCheck struct {
	statusDir   string
	sync        func(*os.File) error
	device      uint64
	streamedDir string
	stop        pgLSN
	cache       *walVerifyCache
}

// verifySegments reads every archive object in the range through its CRC
// and header checks, then fsyncs what it read. The range grows by a segment
// per archive_timeout since the newest base backup, so on a store that has
// been archiving for a week it holds thousands of segments and gigabytes of
// gzip; decompressing them one at a time made a status command take minutes
// of single-core CPU. Objects are independent, so a bounded pool reads them
// in parallel and the proof stays exactly what it was: every byte, every
// fsync, the directory fsync last, and the entry-identity recheck after it.
//
// Jobs are claimed in archive order and dispatch stops at the first failure,
// so the error reported is still the earliest bad object: anything never
// claimed sits after everything that was. A context that ends first returns
// how far the check got instead of waiting on a read that may never come
// back — the workers it leaves behind write only to a buffered channel
// nobody reads again.
func (a storeWALArchive) verifySegments(ctx context.Context, path []walTimeline, first, last uint64, size int64, system string, check walRangeCheck) error {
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
	dirID, haveDirID := walObjectIdentity(anchor)
	device := uint64(anchor.Sys().(*syscall.Stat_t).Dev) //nolint:unconvert // Dev is int32 on darwin
	if check.sync != nil && device != check.device {
		return errors.New("WAL archive moved off the checked device")
	}
	useCache := check.cache != nil && check.streamedDir == "" && haveDirID

	type job struct {
		name string
		spec string
		read func(io.Reader) error
	}
	var jobs []job
	for i, t := range path {
		if t.TLI == 1 {
			continue
		}
		jobs = append(jobs, job{walHistoryFileName(t.TLI), "hist:" + walHistoryPathSpec(path[:i+1]), func(r io.Reader) error {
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
		}})
	}
	if first <= last {
		for n := first; ; n++ {
			name := walSegmentName(walTimelineForSegment(path, n, size), n, size)
			// A child timeline's first segment can begin with parent pages.
			start := walSegStart(n, size)
			var pageTLI uint32
			for _, t := range path {
				if t.Begin <= start {
					pageTLI = t.TLI
				}
			}
			jobs = append(jobs, job{name, fmt.Sprintf("seg:%d:%d:%x:%d", id, pageTLI, uint64(start), size), func(r io.Reader) error {
				return verifyStoreWALSegment(r, name, id, pageTLI, start, size, check)
			}})
			if n == last {
				break
			}
		}
	}

	// The cache is only read here, and only the collector below writes the
	// maps the results land in, so workers share nothing they mutate.
	// check.sync runs concurrently; (*os.File).Sync is fine with that.
	type result struct {
		index int
		info  os.FileInfo
		key   walVerifiedObjectKey
		fresh *walFileIdentity
		err   error
	}
	verify := func(index int, j job) result {
		res := result{index: index}
		stored := a.files[j.name]
		if stored == "" {
			res.err = fmt.Errorf("missing archive file %s", j.name)
			return res
		}
		if useCache {
			res.key = walVerifiedObjectKey{
				dirDev: dirID.dev,
				dirIno: dirID.ino,
				name:   j.name,
				stored: stored,
				spec:   j.spec,
				synced: check.sync != nil,
			}
			if cachedID, ok := check.cache.lookupObject(res.key); ok {
				if now, err := os.Lstat(filepath.Join(a.Dir, stored)); err == nil {
					if nowID, ok := walObjectIdentity(now); ok && nowID == cachedID && now.Mode().IsRegular() && nowID.dev == device {
						res.info = now
						return res
					}
				}
			}
		}
		info, err := a.verifyObject(j.name, device, check.sync, j.read)
		if err != nil {
			res.err = err
			return res
		}
		res.info = info
		if useCache {
			if fileID, ok := walObjectIdentity(info); ok {
				res.fresh = &fileID
			}
		}
		return res
	}

	checked := make(map[string]os.FileInfo, len(jobs))
	fresh := make(map[walVerifiedObjectKey]walFileIdentity)
	if len(jobs) > 0 {
		workers := min(16, runtime.GOMAXPROCS(0), len(jobs))
		results := make(chan result, len(jobs))
		var next atomic.Int64
		var stopped atomic.Bool
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for !stopped.Load() && ctx.Err() == nil {
					index := int(next.Add(1) - 1)
					if index >= len(jobs) {
						return
					}
					res := verify(index, jobs[index])
					if res.err != nil {
						stopped.Store(true)
					}
					results <- res
				}
			})
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()

		var firstErr error
		firstErrIndex := len(jobs)
		finished := 0
		collect := func(res result) {
			finished++
			if res.err != nil {
				if res.index < firstErrIndex {
					firstErr, firstErrIndex = res.err, res.index
				}
				return
			}
			checked[jobs[res.index].name] = res.info
			if res.fresh != nil {
				fresh[res.key] = *res.fresh
			}
		}
	loop:
		for {
			select {
			case res := <-results:
				collect(res)
			case <-done:
				for {
					select {
					case res := <-results:
						collect(res)
					default:
						break loop
					}
				}
			case <-ctx.Done():
				if firstErr != nil {
					return firstErr // a proven bad object beats "unknown"
				}
				return fmt.Errorf("WAL archive verification did not finish: %d of %d archive files checked, so the archive's integrity is unknown: %w", finished, len(jobs), ctx.Err())
			}
		}
		if err := ctx.Err(); err != nil && firstErr == nil && finished < len(jobs) {
			return fmt.Errorf("WAL archive verification did not finish: %d of %d archive files checked, so the archive's integrity is unknown: %w", finished, len(jobs), err)
		}
		if firstErr != nil {
			return firstErr
		}
	}
	if check.sync != nil {
		syncedDir := false
		if useCache {
			check.cache.mu.RLock()
			syncedDir = check.cache.syncedDirs[dirID]
			check.cache.mu.RUnlock()
		}
		if len(fresh) > 0 || !useCache || !syncedDir {
			if err := check.sync(dir); err != nil {
				return fmt.Errorf("fsync verified archive directory: %w", err)
			}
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
	if useCache {
		check.cache.mu.Lock()
		for k, v := range fresh {
			check.cache.objects[k] = v
		}
		if check.sync != nil {
			check.cache.syncedDirs[dirID] = true
		}
		check.cache.mu.Unlock()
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

// resolveExactWALTarget checks via pg_waldump that a complete WAL record with
// ReadRecPtr >= target ends within the contiguous archived segments through
// last. PostgreSQL's inclusive recovery_target_lsn stops only after replaying
// such a record; if it straddles past segment last into an unarchived segment
// (or target sits past an XLOG_SWITCH), straddled is true and the returned
// segment number is last+1. If the record straddles into an already-archived
// continuation segment, the returned segment number advances to that segment so
// recover verification and qm-required-wal include it too.
func (a storeWALArchive) resolveExactWALTarget(ctx context.Context, walDumpBin string, path []walTimeline, target pgLSN, last uint64, segSize int64, cache *walVerifyCache) (uint64, bool, error) {
	minSeg := walSegNo(target, segSize)
	if last < minSeg {
		return minSeg, false, nil
	}
	if walDumpBin == "" {
		return 0, false, errors.New("pg_waldump is required to verify exact target WAL coverage")
	}
	dir, err := os.OpenFile(a.Dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, false, err
	}
	anchor, err := dir.Stat()
	_ = dir.Close()
	if err != nil {
		return 0, false, err
	}
	dirID, haveDirID := walObjectIdentity(anchor)
	dumpTLI := walTimelineForSegment(path, minSeg, segSize)

	var cacheKey walTargetCacheKey
	if cache != nil && haveDirID {
		cacheKey = walTargetCacheKey{
			dirDev:  dirID.dev,
			dirIno:  dirID.ino,
			target:  target,
			dumpTLI: dumpTLI,
			segSize: segSize,
		}
		if entry, ok := cache.targets[cacheKey]; ok && a.targetCacheEntryValid(path, segSize, last, entry) {
			return entry.endSeg, entry.straddled, nil
		}
	}

	tmpDir, err := os.MkdirTemp("", "qm-waldump-*")
	if err != nil {
		return 0, false, fmt.Errorf("prepare WAL target inspection dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var refs []walTargetSegRef
	staged := make(map[uint64]string)
	stage := func(n uint64) (bool, error) {
		segTLI := walTimelineForSegment(path, n, segSize)
		archName := walSegmentName(segTLI, n, segSize)
		stored := a.files[archName]
		if stored == "" {
			return false, fmt.Errorf("missing archive file %s", archName)
		}
		dst := filepath.Join(tmpDir, walSegmentName(dumpTLI, n, segSize))
		fileID, contFirst, err := stageWALSegmentForDump(filepath.Join(a.Dir, stored), dst, dirID.dev, segSize)
		if err != nil {
			return false, fmt.Errorf("%s: %w", archName, err)
		}
		refs = append(refs, walTargetSegRef{segno: n, tli: segTLI, stored: stored, id: fileID})
		staged[n] = dst
		return contFirst, nil
	}

	if _, err := stage(minSeg); err != nil {
		return 0, false, err
	}
	stagedEnd := minSeg
	lastContFirst := false
	for {
		endLSN := walSegStart(stagedEnd+1, segSize)
		stdout, stderr, runErr := runPGCmdSplit(ctx, []string{"LC_ALL=C"}, "", walDumpBin,
			"--path", tmpDir,
			"--timeline", strconv.FormatUint(uint64(dumpTLI), 10),
			"--start", target.String(),
			"--end", endLSN.String(),
			"--limit", "1",
			"--stats",
		)
		if runErr == nil {
			recStart, recEnd, found, perr := parsePGWALDumpStatsRange(stdout)
			if perr != nil {
				return 0, false, perr
			}
			if found {
				if recStart < target || recEnd <= recStart || recEnd > endLSN {
					return 0, false, fmt.Errorf("pg_waldump returned out-of-range record %s..%s for target %s (limit %s)", recStart, recEnd, target, endLSN)
				}
				endSeg := max(minSeg, walSegNo(recEnd-1, segSize))
				if endSeg > stagedEnd {
					return 0, false, fmt.Errorf("pg_waldump record end %s exceeds staged segment %d", recEnd, stagedEnd)
				}
				if cache != nil && haveDirID {
					used := int(endSeg-minSeg) + 1
					cache.targets[cacheKey] = walTargetCacheEntry{
						endSeg:    endSeg,
						last:      last,
						straddled: false,
						segs:      slices.Clone(refs[:used]),
					}
				}
				return endSeg, false, nil
			}
		} else {
			if strings.Contains(stderr, "error in WAL record") {
				return 0, false, fmt.Errorf("WAL record verification at %s failed: %s", target, strings.TrimSpace(stderr))
			}
			if !strings.Contains(stderr, "could not find a valid record after") {
				return 0, false, fmt.Errorf("pg_waldump at %s failed: %v: %s", target, runErr, strings.TrimSpace(stderr))
			}
		}

		if stagedEnd < last {
			contFirst, serr := stage(stagedEnd + 1)
			if serr != nil {
				return 0, false, serr
			}
			if stagedEnd > minSeg && !contFirst {
				return 0, false, fmt.Errorf("no valid WAL record at or after %s within %s..%s: %s",
					target,
					walSegmentName(walTimelineForSegment(path, minSeg, segSize), minSeg, segSize),
					walSegmentName(walTimelineForSegment(path, stagedEnd, segSize), stagedEnd, segSize),
					strings.TrimSpace(stderr))
			}
			lastContFirst = contFirst
			stagedEnd++
			continue
		}

		if err := checkWALStraddlePlausible(staged[minSeg], staged[stagedEnd], target, minSeg, stagedEnd, lastContFirst, segSize); err != nil {
			return 0, false, fmt.Errorf("WAL record verification at %s failed: %w", target, err)
		}
		if cache != nil && haveDirID {
			cache.targets[cacheKey] = walTargetCacheEntry{
				endSeg:    last + 1,
				last:      last,
				straddled: true,
				segs:      slices.Clone(refs),
			}
		}
		return last + 1, true, nil
	}
}

func (a storeWALArchive) targetCacheEntryValid(path []walTimeline, segSize int64, last uint64, entry walTargetCacheEntry) bool {
	if entry.straddled {
		if entry.last != last {
			return false
		}
	} else if entry.endSeg > last {
		return false
	}
	for _, ref := range entry.segs {
		if walTimelineForSegment(path, ref.segno, segSize) != ref.tli {
			return false
		}
		name := walSegmentName(ref.tli, ref.segno, segSize)
		if a.files[name] != ref.stored {
			return false
		}
		fi, err := os.Lstat(filepath.Join(a.Dir, ref.stored))
		if err != nil {
			return false
		}
		id, ok := walObjectIdentity(fi)
		if !ok || id != ref.id || !fi.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func stageWALSegmentForDump(srcPath, dstPath string, device uint64, segSize int64) (walFileIdentity, bool, error) {
	f, err := os.OpenFile(srcPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return walFileIdentity{}, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return walFileIdentity{}, false, err
	}
	fileID, ok := walObjectIdentity(fi)
	if !ok || !fi.Mode().IsRegular() || fileID.dev != device {
		return walFileIdentity{}, false, errors.New("archive entry is not a regular file on the archive device")
	}
	var r io.Reader = f
	if strings.HasSuffix(srcPath, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return walFileIdentity{}, false, err
		}
		defer gz.Close()
		r = gz
	}
	var hdr [40]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return walFileIdentity{}, false, err
	}
	contFirst := binary.NativeEndian.Uint16(hdr[2:4])&1 != 0 // XLP_FIRST_IS_CONTRECORD
	out, err := os.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return walFileIdentity{}, false, err
	}
	if _, err := out.Write(hdr[:]); err != nil {
		_ = out.Close()
		return walFileIdentity{}, false, err
	}
	n, err := io.Copy(out, io.LimitReader(r, segSize-int64(len(hdr))+1))
	closeErr := out.Close()
	if err != nil {
		return walFileIdentity{}, false, err
	}
	if closeErr != nil {
		return walFileIdentity{}, false, closeErr
	}
	if n+int64(len(hdr)) != segSize {
		return walFileIdentity{}, false, fmt.Errorf("incorrect WAL length (expected %d bytes)", segSize)
	}
	if err := sameArchiveEntry(srcPath, fi); err != nil {
		return walFileIdentity{}, false, err
	}
	return fileID, contFirst, nil
}

// checkWALStraddlePlausible distinguishes a genuine segment-end straddle or
// post-XLOG_SWITCH tail from a corrupted WAL record or page header.
func checkWALStraddlePlausible(minSegPath, lastSegPath string, target pgLSN, minSeg, lastSeg uint64, lastContFirst bool, segSize int64) error {
	readPageHeader := func(segPath string, off uint64) (magic, info uint16, addr uint64, blckSz uint64, err error) {
		f, err := os.Open(segPath)
		if err != nil {
			return 0, 0, 0, 0, err
		}
		defer f.Close()
		var longHdr [40]byte
		if _, err := io.ReadFull(f, longHdr[:]); err != nil {
			return 0, 0, 0, 0, err
		}
		blckSz = uint64(binary.NativeEndian.Uint32(longHdr[36:40]))
		if blckSz < 4096 || blckSz > 65536 || blckSz&(blckSz-1) != 0 || blckSz > uint64(segSize) {
			return 0, 0, 0, 0, fmt.Errorf("invalid WAL block size %d in segment header", blckSz)
		}
		if _, err := f.Seek(int64(off), io.SeekStart); err != nil {
			return 0, 0, 0, 0, err
		}
		var ph [24]byte
		if _, err := io.ReadFull(f, ph[:]); err != nil {
			return 0, 0, 0, 0, err
		}
		return binary.NativeEndian.Uint16(ph[0:2]),
			binary.NativeEndian.Uint16(ph[2:4]),
			binary.NativeEndian.Uint64(ph[8:16]),
			blckSz, nil
	}

	_, _, _, blckSz, err := readPageHeader(minSegPath, 0)
	if err != nil {
		return err
	}
	pageOff := (uint64(target) % uint64(segSize)) &^ (blckSz - 1)
	magic, _, pageAddr, _, err := readPageHeader(minSegPath, pageOff)
	if err != nil {
		return err
	}
	wantAddr := uint64(target) &^ (blckSz - 1)
	if pageAddr != wantAddr && !(magic == 0 && pageAddr == 0) {
		return fmt.Errorf("corrupt WAL page header at %s (pageaddr %s, want %s)", pgLSN(wantAddr), pgLSN(pageAddr), pgLSN(wantAddr))
	}

	lastPageOff := uint64(segSize) - blckSz
	lastPageAddr := uint64(walSegStart(lastSeg+1, segSize)) - blckSz
	_, tailInfo, tailAddr, _, err := readPageHeader(lastSegPath, lastPageOff)
	if err != nil {
		return err
	}
	// If we already staged continuation segment(s) past minSeg and still could
	// not decode a record, a straddle past lastSeg is only possible when a
	// multi-segment record fills lastSeg through its final continuation page.
	if lastSeg > minSeg {
		if tailAddr == lastPageAddr && tailInfo&1 != 0 && (lastContFirst || (magic == 0 && pageAddr == 0)) {
			return nil
		}
		return fmt.Errorf("no valid WAL record at or after %s before end of archive", target)
	}
	// Single segment (lastSeg == minSeg): plausible when target sits in a
	// zeroed post-XLOG_SWITCH tail, on the final page, when a multi-page record
	// reaches the final page as a continuation, or when XLOG_SWITCH ended on
	// target's page leaving the following page zeroed.
	if (magic == 0 && pageAddr == 0) || pageOff == lastPageOff {
		return nil
	}
	if tailAddr == lastPageAddr && tailInfo&1 != 0 {
		return nil
	}
	nextMagic, _, nextAddr, _, err := readPageHeader(minSegPath, pageOff+blckSz)
	if err != nil {
		return err
	}
	if nextMagic == 0 && nextAddr == 0 {
		return nil
	}
	return fmt.Errorf("no valid WAL record at or after %s in %s", target, filepath.Base(minSegPath))
}

// parsePGWALDumpStatsRange parses the summary line from `pg_waldump --stats`.
// An empty stdout means pg_waldump reached --end before completing a record.
func parsePGWALDumpStatsRange(stdout string) (start, end pgLSN, found bool, err error) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return 0, 0, false, nil
	}
	for _, line := range strings.Split(trimmed, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "WAL statistics between ")
		if !ok {
			continue
		}
		rest = strings.TrimSuffix(rest, ":")
		left, right, ok := strings.Cut(rest, " and ")
		if !ok {
			return 0, 0, false, fmt.Errorf("malformed pg_waldump stats header %q", line)
		}
		start, err = parsePGLSN(left)
		if err != nil {
			return 0, 0, false, fmt.Errorf("parse pg_waldump start LSN: %w", err)
		}
		end, err = parsePGLSN(right)
		if err != nil {
			return 0, 0, false, fmt.Errorf("parse pg_waldump end LSN: %w", err)
		}
		if start == 0 || end <= start {
			return 0, 0, false, fmt.Errorf("invalid pg_waldump record span %s..%s", start, end)
		}
		return start, end, true, nil
	}
	return 0, 0, false, fmt.Errorf("unexpected pg_waldump --stats output: %q", trimmed)
}
