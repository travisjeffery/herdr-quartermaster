package main

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Continuous WAL archiving for the dedicated PostgreSQL store
// (`quartermaster store wal ...`; base backups and recovery live in
// store_wal_backup.go). docs/store-physical-recovery.md is the operator
// procedure.
//
// Three frontiers, from weakest to strongest guarantee:
//   - acknowledged: a commit the server reported to its client. Under the
//     enforced synchronous_commit=on it is at or below the flushed frontier.
//   - flushed: pg_current_wal_flush_lsn(), durable in PGDATA/pg_wal. It
//     survives a process or OS crash, not the loss of the PGDATA volume.
//   - archived: the end of the last WAL segment present, without a gap from
//     the newest base backup's start, in the archive directory on another
//     device. Only WAL below it survives the loss of the PGDATA volume.
//
// archive_timeout bounds how long a healthy archiver leaves a commit
// unarchived. It is not a guarantee: the archiver can fail or lag. Release
// checks therefore compare the archived frontier with the acknowledged LSN
// and refuse when it is not covered, rather than trusting the timeout.

const (
	storeWALDefaultArchiveTimeout = 60 * time.Second
	storeWALMaxArchiveTimeout     = time.Hour
	// storeWALReadyMaxAge is how long a completed segment may wait for the
	// archiver (its .ready marker's age) before doctor calls the archiver
	// stuck. A healthy archiver takes milliseconds.
	storeWALReadyMaxAge = 5 * time.Minute
	// storeWALRestoreFatalExit is what the restore_command exits with when a
	// required file cannot be restored. PostgreSQL treats the shell's
	// command-not-found status as a fatal restore_command failure rather
	// than as an ordinary end-of-archive indication.
	storeWALRestoreFatalExit = 127

	// storeWALStatusDefaultTimeout bounds one status evaluation. The
	// evaluation reads the whole archive range since the base backup, so
	// it earns minutes on a large archive; what it must never do is sit
	// forever on a stuck read or a server that stopped answering.
	storeWALStatusDefaultTimeout = 5 * time.Minute

	storeWALStatusFormat = "quartermaster-store-wal-status/v1"
)

var (
	storeWALSegmentRE = regexp.MustCompile(`^[0-9A-F]{24}$`)
	// storeWALFileRE is every name PostgreSQL archives: segments, the
	// .partial last segment of a timeline, backup history files and
	// timeline history files.
	storeWALFileRE = regexp.MustCompile(`^(?:[0-9A-F]{24}(?:\.partial|\.[0-9A-F]{8}\.backup)?|[0-9A-F]{8}\.history)$`)
	// storeWALShellSafeRE is the character set allowed in the archive
	// directory and helper paths, which the managed archive_command and
	// restore_command embed in double-quoted shell words. It excludes
	// quotes, $, `, \, % (PostgreSQL's placeholder escape) and newlines.
	storeWALShellSafeRE = regexp.MustCompile(`^/[A-Za-z0-9._/@+,:= -]*$`)
)

// storeWALTestOnlySameDevice lets this package's tests run the recovery
// fixture on a single scratch filesystem. Only _test.go files set it; a
// result it affects reports failure_domain_override "test-only" and
// media_loss_protected=false, so it never qualifies a real store.
var storeWALTestOnlySameDevice bool

// storeWALArchiveConfig is the archiving setup `store init --archive-dir`
// records in cluster.json, so every later store command (and store tls's
// config re-render) uses the same archive without repeating the flags.
type storeWALArchiveConfig struct {
	BackupDir         string `json:"backup_dir"`
	ArchiveDir        string `json:"archive_dir"`
	Helper            string `json:"helper"`
	ArchiveTimeoutSec int    `json:"archive_timeout_s"`
}

func (c *storeWALArchiveConfig) equal(o *storeWALArchiveConfig) bool {
	if c == nil || o == nil {
		return c == nil && o == nil
	}
	return *c == *o
}

func validateStoreWALShellPath(what, p string) error {
	if !storeWALShellSafeRE.MatchString(p) {
		return fmt.Errorf("%s %q must be an absolute path using only letters, digits, space and ._/@+,:=- (it is embedded in archive_command/restore_command)", what, p)
	}
	return nil
}

// storeWALArchiveCommand is the managed archive_command for paths, or ""
// when archiving is not configured.
func storeWALArchiveCommand(paths storePaths) string {
	if paths.ArchiveDir == "" || paths.WALHelper == "" {
		return ""
	}
	return fmt.Sprintf(`"%s" store wal push --archive-dir "%s" %%p %%f`, paths.WALHelper, paths.ArchiveDir)
}

// storeWALArchiveTimeout is the archive_timeout rendered for paths.
func storeWALArchiveTimeout(paths storePaths) time.Duration {
	if paths.ArchiveTimeoutSec > 0 {
		return time.Duration(paths.ArchiveTimeoutSec) * time.Second
	}
	return storeWALDefaultArchiveTimeout
}

// storeWALRestoreCommand is the restore_command `store recover` writes. It
// needs only sh, gzip and cp, so a restore works before Quartermaster (or
// its config) is reinstalled: a missing file exits 1, which PostgreSQL reads
// as the end of the archive, and any failure to copy a file that exists
// exits storeWALRestoreFatalExit, which stops recovery instead of ending it
// early with acknowledged writes missing.
func storeWALRestoreCommand(archiveDir, gzipBin, cpBin string) string {
	return fmt.Sprintf(`f="%s/%%f"; if [ -f "$f.gz" ]; then "%s" -dc "$f.gz" > "%%p" || exit %[3]d; elif [ -f "$f" ]; then "%[4]s" "$f" "%%p" || exit %[3]d; else while IFS= read -r required; do [ "$required" != "%%f" ] || exit %[3]d; done < qm-required-wal || exit %[3]d; exit 1; fi`,
		archiveDir, gzipBin, storeWALRestoreFatalExit, cpBin)
}

// defaultStoreWALHelper is the quartermaster binary archive_command runs:
// the installed one when present, else the running executable. It refuses a
// Go test binary, which would run the whole test suite once per segment.
func defaultStoreWALHelper(p platformEnv) (string, error) {
	if bin, err := installedBinaryOn(p); err == nil {
		return bin, nil
	}
	if flag.Lookup("test.v") != nil {
		return "", errors.New("no WAL helper binary in a test binary; set storeOpsEnv.WALHelperBin")
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve quartermaster binary for archive_command: %w", err)
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}

// ============================================================================
// LSNs, segments and timelines
// ============================================================================

// pgLSN is a PostgreSQL WAL location (pg_lsn).
type pgLSN uint64

func parsePGLSN(s string) (pgLSN, error) {
	s = strings.TrimSpace(s)
	hi, lo, ok := strings.Cut(s, "/")
	if !ok || hi == "" || lo == "" || len(hi) > 8 || len(lo) > 8 {
		return 0, fmt.Errorf("invalid LSN %q (want X/Y in hex)", s)
	}
	h, err := strconv.ParseUint(hi, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid LSN %q: %w", s, err)
	}
	l, err := strconv.ParseUint(lo, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid LSN %q: %w", s, err)
	}
	return pgLSN(h<<32 | l), nil
}

func (l pgLSN) String() string {
	return fmt.Sprintf("%X/%X", uint64(l)>>32, uint64(l)&0xFFFFFFFF)
}

func validWALSegmentSize(n int64) bool {
	return n >= 1<<20 && n <= 1<<30 && n&(n-1) == 0
}

func walSegNo(l pgLSN, segSize int64) uint64 { return uint64(l) / uint64(segSize) }

// Both source evidence and restore planning use the same inclusive target:
// PostgreSQL cannot stop before consistency, or at an exclusive archive end.
func exactWALTargetSegment(baseStop, target pgLSN, segSize int64) (uint64, error) {
	if target < baseStop {
		return 0, fmt.Errorf("target %s precedes base consistency at %s", target, baseStop)
	}
	return walSegNo(target, segSize), nil
}

func walSegStart(segno uint64, segSize int64) pgLSN { return pgLSN(segno * uint64(segSize)) }

func walSegmentName(tli uint32, segno uint64, segSize int64) string {
	perID := uint64(0x100000000) / uint64(segSize)
	return fmt.Sprintf("%08X%08X%08X", tli, segno/perID, segno%perID)
}

func parseWALSegmentName(name string, segSize int64) (uint32, uint64, bool) {
	if !storeWALSegmentRE.MatchString(name) || !validWALSegmentSize(segSize) {
		return 0, 0, false
	}
	tli, err1 := strconv.ParseUint(name[0:8], 16, 32)
	hi, err2 := strconv.ParseUint(name[8:16], 16, 32)
	lo, err3 := strconv.ParseUint(name[16:24], 16, 32)
	perID := uint64(0x100000000) / uint64(segSize)
	if err1 != nil || err2 != nil || err3 != nil || tli == 0 || lo >= perID {
		return 0, 0, false
	}
	return uint32(tli), hi*perID + lo, true
}

func walHistoryFileName(tli uint32) string { return fmt.Sprintf("%08X.history", tli) }

// walTimeline is one timeline on the path to a target timeline: it holds
// WAL from Begin up to End, where End == 0 marks the open, newest timeline.
type walTimeline struct {
	TLI   uint32 `json:"timeline"`
	Begin pgLSN  `json:"-"`
	End   pgLSN  `json:"-"`
}

// parseWALHistory turns a timeline history file (the parent timelines of
// tli, oldest first, with the LSN each one switched away at) into the path
// from timeline 1 to tli.
func parseWALHistory(tli uint32, raw string) ([]walTimeline, error) {
	var path []walTimeline
	var begin pgLSN
	var prevTLI uint32
	for n, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return nil, fmt.Errorf("timeline %d history line %d: %q", tli, n+1, line)
		}
		parent, err := strconv.ParseUint(fields[0], 10, 32)
		if err != nil || parent == 0 || uint32(parent) <= prevTLI || uint32(parent) >= tli {
			return nil, fmt.Errorf("timeline %d history line %d: bad parent timeline %q", tli, n+1, fields[0])
		}
		sw, err := parsePGLSN(fields[1])
		if err != nil || sw < begin {
			return nil, fmt.Errorf("timeline %d history line %d: bad switch point %q", tli, n+1, fields[1])
		}
		path = append(path, walTimeline{TLI: uint32(parent), Begin: begin, End: sw})
		begin, prevTLI = sw, uint32(parent)
	}
	if tli > 1 && (len(path) == 0 || path[0].TLI != 1) {
		return nil, fmt.Errorf("incomplete history for timeline %d", tli)
	}
	return append(path, walTimeline{TLI: tli, Begin: begin}), nil
}

// walTimelineForSegment is the timeline whose copy of segno recovery along
// path reads: the newest one that began at or before that segment. For the
// segment holding a switch point that is the newer timeline, whose file
// carries the old history up to the switch and the new one after it.
func walTimelineForSegment(path []walTimeline, segno uint64, segSize int64) uint32 {
	for i := len(path) - 1; i >= 0; i-- {
		if walSegNo(path[i].Begin, segSize) <= segno {
			return path[i].TLI
		}
	}
	return path[0].TLI
}

// walTimelineHolds reports whether tli is on path and its stretch of
// history holds from..to: a base backup that starts at from and is
// consistent at to can recover along path only then.
func walTimelineHolds(path []walTimeline, tli uint32, from, to pgLSN) bool {
	for _, t := range path {
		if t.TLI == tli {
			return from >= t.Begin && (t.End == 0 || to <= t.End)
		}
	}
	return false
}

// ============================================================================
// The archive directory
// ============================================================================

// storeWALArchive is a listing of the archive directory, keyed by the name
// PostgreSQL archived (segments are stored gzip-compressed as <name>.gz).
type storeWALArchive struct {
	Dir   string
	files map[string]string
}

func storeWALStoredName(name string) string {
	if storeWALSegmentRE.MatchString(name) || strings.HasSuffix(name, ".partial") {
		return name + ".gz"
	}
	return name
}

func readStoreWALArchive(dir string) (storeWALArchive, error) {
	a := storeWALArchive{Dir: dir, files: map[string]string{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return a, fmt.Errorf("read WAL archive %s: %w", dir, err)
	}
	for _, ent := range entries {
		stored := ent.Name()
		if strings.HasPrefix(stored, ".") {
			continue // in-progress temp files
		}
		name := strings.TrimSuffix(stored, ".gz")
		if !storeWALFileRE.MatchString(name) {
			continue
		}
		if !ent.Type().IsRegular() {
			return a, fmt.Errorf("WAL archive entry %s is not a regular file", filepath.Join(dir, stored))
		}
		if prev, dup := a.files[name]; dup {
			return a, fmt.Errorf("WAL archive holds both %s and %s", prev, stored)
		}
		a.files[name] = stored
	}
	return a, nil
}

func (a storeWALArchive) has(name string) bool {
	_, ok := a.files[name]
	return ok
}

func (a storeWALArchive) readHistory(tli uint32) (string, error) {
	name := walHistoryFileName(tli)
	stored, ok := a.files[name]
	if !ok {
		return "", fmt.Errorf("timeline history file %s is not in the WAL archive %s", name, a.Dir)
	}
	raw, err := readStoreWALContent(filepath.Join(a.Dir, stored))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// timelinePath is the timeline path to tli from the archive's history files.
func (a storeWALArchive) timelinePath(tli uint32) ([]walTimeline, error) {
	if tli <= 1 {
		return []walTimeline{{TLI: 1}}, nil
	}
	raw, err := a.readHistory(tli)
	if err != nil {
		return nil, err
	}
	return parseWALHistory(tli, raw)
}

// Accounting for history *and* WAL names prevents a lost history file
// from turning surviving child WAL into an apparently complete parent.
// Abandoned branches whose complete history proves they forked before the
// chosen base backup (or off a different lineage) do not block latest;
// competing branches that both descend from the base still fail closed.
func (a storeWALArchive) latestTimeline(base uint32, baseStart, baseStop pgLSN) (uint32, error) {
	if base == 0 {
		return 0, errors.New("base timeline must be positive")
	}
	basePath, err := a.completeTimelinePath(base)
	if err != nil {
		return 0, err
	}
	if !walTimelineHolds(basePath, base, baseStart, baseStop) {
		return 0, fmt.Errorf("base backup (%s..%s) is outside timeline %d history", baseStart, baseStop, base)
	}
	seen := map[uint32]bool{base: true}
	for name := range a.files { // already validated by readStoreWALArchive
		id, err := strconv.ParseUint(name[:8], 16, 32)
		if err != nil || id == 0 {
			return 0, fmt.Errorf("invalid timeline in archived name %s", name)
		}
		if t := uint32(id); t >= base {
			seen[t] = true
		}
	}
	timelines := make([]uint32, 0, len(seen))
	for t := range seen {
		timelines = append(timelines, t)
	}
	slices.Sort(timelines)

	descendants := map[uint32][]walTimeline{base: basePath}
	latest := base
	for _, t := range timelines {
		if t == base {
			continue
		}
		p, err := a.completeTimelinePath(t)
		if err != nil {
			return 0, err
		}
		if walTimelineHolds(p, base, baseStart, baseStop) {
			descendants[t] = p
			latest = max(latest, t)
		}
	}
	for _, t := range descendants[latest] {
		delete(descendants, t.TLI)
	}
	if len(descendants) != 0 {
		ids := make([]uint32, 0, len(descendants))
		for t := range descendants {
			ids = append(ids, t)
		}
		slices.Sort(ids)
		competing := make([]string, len(ids))
		for i, t := range ids {
			competing[i] = strconv.FormatUint(uint64(t), 10)
		}
		return 0, fmt.Errorf("archive contains competing branches (%s vs %d); specify --target-timeline instead of latest", strings.Join(competing, ","), latest)
	}
	return latest, nil
}

func (a storeWALArchive) completeTimelinePath(tli uint32) ([]walTimeline, error) {
	path, err := a.timelinePath(tli)
	if err != nil {
		return nil, err
	}
	for _, t := range path {
		if t.TLI != 1 && !a.has(walHistoryFileName(t.TLI)) {
			return nil, fmt.Errorf("incomplete timeline chain: missing %s", walHistoryFileName(t.TLI))
		}
	}
	return path, nil
}

// archivedThrough walks the archive from startSeg along path and returns the
// last segment present without a gap. ok is false when startSeg itself is
// missing; missing names the first absent segment.
func (a storeWALArchive) archivedThrough(path []walTimeline, startSeg uint64, segSize int64) (last uint64, ok bool, missing string) {
	segno := startSeg
	for {
		name := walSegmentName(walTimelineForSegment(path, segno, segSize), segno, segSize)
		if !a.has(name) {
			return segno - 1, segno > startSeg, name
		}
		segno++
	}
}

func readStoreWALContent(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("decompress %s: %w", path, err)
		}
		defer gz.Close()
		r = gz
	}
	return readWALHistoryText(r)
}

func readWALHistoryText(r io.Reader) ([]byte, error) {
	const maxHistory = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(r, maxHistory+1))
	if len(raw) > maxHistory {
		return nil, errors.New("timeline history exceeds size limit")
	}
	return raw, err
}

// storeWALContentDigest hashes the archived content of path, decompressing
// a .gz file (which also checks its CRC).
func storeWALContentDigest(path string) (string, int64, error) {
	return storeWALDigest(path, strings.HasSuffix(path, ".gz"))
}

func storeWALDigest(path string, compressed bool) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	var r io.Reader = f
	if compressed {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return "", 0, fmt.Errorf("decompress %s: %w", path, err)
		}
		defer gz.Close()
		r = gz
	}
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return "", 0, fmt.Errorf("read %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func fsyncStorePath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// ============================================================================
// quartermaster store wal push (archive_command)
// ============================================================================

// storeWALPush archives the WAL file src under name into archiveDir:
// durable (the copy is fsynced, verified and the directory fsynced),
// atomic (published by hard link from a temp file, so a crash leaves either
// nothing or the whole file) and non-clobbering (an existing file with the
// same content counts as archived; one with different content is refused,
// so two clusters pointed at one archive can never overwrite each other).
func storeWALPush(archiveDir, src, name string, uid int) (string, error) {
	if !storeWALFileRE.MatchString(name) {
		return "", fmt.Errorf("refusing to archive %q: not a WAL segment, timeline history or backup history name", name)
	}
	if !filepath.IsAbs(archiveDir) {
		return "", fmt.Errorf("archive directory %q must be absolute", archiveDir)
	}
	if err := checkStorePrivateDir(archiveDir, uid); err != nil {
		return "", fmt.Errorf("archive directory: %w", err)
	}
	srcFile, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("open WAL file: %w", err)
	}
	defer srcFile.Close()
	if fi, err := srcFile.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("WAL file %s is not a regular file", src)
	}

	if outcome, done, err := storeWALCompareExisting(archiveDir, name, src); done || err != nil {
		return outcome, err
	}

	stored := storeWALStoredName(name)
	dst := filepath.Join(archiveDir, stored)
	tmp, err := os.CreateTemp(archiveDir, ".qm-wal-"+name+"-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp file in archive: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	h := sha256.New()
	in := io.TeeReader(srcFile, h)
	var srcSize int64
	if strings.HasSuffix(stored, ".gz") {
		gz, err := gzip.NewWriterLevel(tmp, gzip.BestSpeed)
		if err != nil {
			_ = tmp.Close()
			return "", err
		}
		if srcSize, err = io.Copy(gz, in); err != nil {
			_ = tmp.Close()
			return "", fmt.Errorf("compress %s: %w", name, err)
		}
		if err := gz.Close(); err != nil {
			_ = tmp.Close()
			return "", fmt.Errorf("compress %s: %w", name, err)
		}
	} else if srcSize, err = io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("copy %s: %w", name, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("fsync archived %s: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	srcDigest := hex.EncodeToString(h.Sum(nil))
	// Read the copy back before publishing it.
	gotDigest, gotSize, err := storeWALDigest(tmpPath, strings.HasSuffix(stored, ".gz"))
	if err != nil {
		return "", fmt.Errorf("verify archived %s: %w", name, err)
	}
	if gotDigest != srcDigest || gotSize != srcSize {
		return "", fmt.Errorf("verify archived %s: copy does not match the source (%s/%d != %s/%d)", name, gotDigest, gotSize, srcDigest, srcSize)
	}

	if err := os.Link(tmpPath, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			// Archived concurrently: the same rules as an existing file.
			if outcome, done, cerr := storeWALCompareExisting(archiveDir, name, src); done || cerr != nil {
				return outcome, cerr
			}
		}
		return "", fmt.Errorf("publish %s: %w (the archive filesystem must support hard links for non-clobbering writes)", dst, err)
	}
	_ = os.Remove(tmpPath)
	if err := fsyncStorePath(archiveDir); err != nil {
		return "", fmt.Errorf("fsync archive directory: %w", err)
	}
	return "archived", nil
}

// storeWALCompareExisting checks whether name is already in the archive
// (raw or compressed). done reports an identical copy, which it makes sure
// is durable; a different copy is an error.
func storeWALCompareExisting(archiveDir, name, src string) (string, bool, error) {
	matched := false
	for _, cand := range []string{name, name + ".gz"} {
		p := filepath.Join(archiveDir, cand)
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		if matched {
			return "", false, fmt.Errorf("ambiguous archive: both raw and compressed copies of %s exist", name)
		}
		if !fi.Mode().IsRegular() {
			return "", false, fmt.Errorf("refusing to archive %s: %s exists and is not a regular file", name, p)
		}
		srcDigest, srcSize, err := storeWALContentDigest(src)
		if err != nil {
			return "", false, fmt.Errorf("hash WAL file: %w", err)
		}
		gotDigest, gotSize, err := storeWALContentDigest(p)
		if err != nil {
			return "", false, fmt.Errorf("refusing to overwrite %s, which is already archived and unreadable: %w", p, err)
		}
		if gotDigest != srcDigest || gotSize != srcSize {
			return "", false, fmt.Errorf("refusing to overwrite %s: it is already archived with different content (archive shared with another cluster, or a timeline conflict)", p)
		}
		if err := fsyncStorePath(p); err != nil {
			return "", false, err
		}
		if err := fsyncStorePath(archiveDir); err != nil {
			return "", false, err
		}
		matched = true
	}
	if matched {
		return "already archived (identical)", true, nil
	}
	return "", false, nil
}

// ============================================================================
// Server WAL state, failure domains and doctor checks
// ============================================================================

// storeWALSnapshot is the server side of archiving, from one query.
type storeWALSnapshot struct {
	InRecovery       bool       `json:"in_recovery"`
	ArchiveMode      string     `json:"archive_mode"`
	ArchiveCommand   string     `json:"archive_command"`
	ArchiveLibrary   string     `json:"archive_library"`
	ArchiveTimeoutS  int        `json:"archive_timeout_s"`
	WALSegmentSize   int64      `json:"wal_segment_size"`
	InsertLSN        string     `json:"insert_lsn,omitempty"`
	FlushLSN         string     `json:"flush_lsn,omitempty"`
	CurrentWALFile   string     `json:"current_wal_file,omitempty"`
	SystemIdentifier string     `json:"system_identifier"`
	ArchivedCount    int64      `json:"archived_count"`
	LastArchivedWAL  string     `json:"last_archived_wal,omitempty"`
	LastArchivedTime *time.Time `json:"last_archived_time,omitempty"`
	FailedCount      int64      `json:"failed_count"`
	LastFailedWAL    string     `json:"last_failed_wal,omitempty"`
	LastFailedTime   *time.Time `json:"last_failed_time,omitempty"`
	ServerNow        time.Time  `json:"server_now"`
}

// Timeline is the server's current timeline, from its current WAL file name.
func (s storeWALSnapshot) Timeline() uint32 {
	if len(s.CurrentWALFile) < 8 {
		return 0
	}
	tli, err := strconv.ParseUint(s.CurrentWALFile[:8], 16, 32)
	if err != nil {
		return 0
	}
	return uint32(tli)
}

const storeWALQuery = `
SELECT json_build_object(
    'in_recovery', pg_is_in_recovery(),
    'archive_mode', current_setting('archive_mode'),
    'archive_command', current_setting('archive_command'),
    'archive_library', current_setting('archive_library'),
    'archive_timeout_s', (SELECT setting::int FROM pg_settings WHERE name = 'archive_timeout'),
    'wal_segment_size', (SELECT setting::bigint FROM pg_settings WHERE name = 'wal_segment_size'),
    'insert_lsn', CASE WHEN pg_is_in_recovery() THEN NULL ELSE pg_current_wal_insert_lsn()::text END,
    'flush_lsn', CASE WHEN pg_is_in_recovery() THEN NULL ELSE pg_current_wal_flush_lsn()::text END,
    'current_wal_file', CASE WHEN pg_is_in_recovery() THEN NULL ELSE pg_walfile_name(pg_current_wal_insert_lsn()) END,
    'system_identifier', (SELECT system_identifier::text FROM pg_control_system()),
    'archived_count', a.archived_count,
    'last_archived_wal', a.last_archived_wal,
    'last_archived_time', a.last_archived_time,
    'failed_count', a.failed_count,
    'last_failed_wal', a.last_failed_wal,
    'last_failed_time', a.last_failed_time,
    'server_now', clock_timestamp()
)::text
FROM pg_stat_archiver a;`

func queryStoreWAL(ctx context.Context, psqlBin string, paths storePaths, role string) (storeWALSnapshot, error) {
	args := []string{
		"-h", paths.SocketDir,
		"-p", strconv.Itoa(paths.Port),
		"-d", paths.Database,
		"-X", "-A", "-t",
		"-v", "ON_ERROR_STOP=1",
	}
	if role != "" {
		args = append(args, "-U", role)
	}
	args = append(args, "-c", storeWALQuery)
	stdout, stderr, err := runPGCmdSplit(ctx, nil, "", psqlBin, args...)
	if err != nil {
		return storeWALSnapshot{}, fmt.Errorf("WAL archiving query failed: %v: %s", err, strings.TrimSpace(stderr))
	}
	var snap storeWALSnapshot
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &snap); err != nil {
		return storeWALSnapshot{}, fmt.Errorf("parse WAL archiving snapshot: %w (raw=%q)", err, strings.TrimSpace(stdout))
	}
	return snap, nil
}

// storeWALFailureDomain is the st_dev comparison behind media-loss
// protection: the archive and the backups must sit on a device other than
// PGDATA and pg_wal (which may be a symlink to a third device).
type storeWALFailureDomain struct {
	PGDataDev       uint64 `json:"pgdata_dev"`
	PGWALDev        uint64 `json:"pg_wal_dev"`
	ArchiveDev      uint64 `json:"archive_dev"`
	BackupDev       uint64 `json:"backup_dev"`
	ArchiveSeparate bool   `json:"archive_separate"`
	BackupSeparate  bool   `json:"backup_separate"`
	// Override is "operator" for doctor --allow-same-device and "test-only"
	// for this package's tests; either leaves media_loss_protected false.
	Override string `json:"override,omitempty"`
}

// storeWALReport is the archiving section of `store doctor --json`.
type storeWALReport struct {
	Required           bool                  `json:"required"`
	Configured         bool                  `json:"configured"`
	ArchiveDir         string                `json:"archive_dir,omitempty"`
	ArchiveTimeoutSec  int                   `json:"archive_timeout_s,omitempty"`
	Server             *storeWALSnapshot     `json:"server,omitempty"`
	FailureDomain      storeWALFailureDomain `json:"failure_domain"`
	ReadySegments      int                   `json:"ready_segments"`
	OldestReadyAgeSec  float64               `json:"oldest_ready_age_s,omitempty"`
	MediaLossProtected bool                  `json:"media_loss_protected"`

	layoutOK bool
	serverOK bool
}

func storeDeviceID(path string) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Dev), nil //nolint:unconvert // Dev is int32 on darwin
}

// storePathWithin reports whether child is parent or below it.
func storePathWithin(child, parent string) bool {
	// The destination need not exist yet. Resolve its existing ancestors so
	// a symlinked parent cannot put restore staging inside the source tree.
	canonical := func(path string) string {
		p := filepath.Clean(path)
		for {
			if real, err := filepath.EvalSymlinks(p); err == nil {
				tail, _ := filepath.Rel(p, path)
				return filepath.Join(real, tail)
			}
			next := filepath.Dir(p)
			if next == p {
				return filepath.Clean(path)
			}
			p = next
		}
	}
	rel, err := filepath.Rel(canonical(parent), canonical(child))
	return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

// checkStoreWALLayout runs the filesystem half of the archiving checks:
// the archive directory, the failure domains of the archive and backup
// directories, and the archiver backlog in PGDATA.
func checkStoreWALLayout(rep *storeWALReport, paths storePaths, uid int, allowSameDevice bool, now time.Time) []storeCheckResult {
	var checks []storeCheckResult
	add := func(name string, ok bool, detail string) {
		checks = append(checks, storeCheckResult{Name: name, OK: ok, Detail: detail})
	}
	if !rep.Configured {
		add("wal_archive", false, "WAL archiving is not configured, so the store is not protected against losing the PGDATA volume; run `quartermaster store init --archive-dir DIR --force-config` with DIR on another device, then restart PostgreSQL")
		return checks
	}
	layoutOK := true
	if err := validateStoreWALShellPath("archive dir", paths.ArchiveDir); err != nil {
		add("wal_archive_dir", false, err.Error())
		layoutOK = false
	} else if storePathWithin(paths.ArchiveDir, paths.PGData) {
		add("wal_archive_dir", false, fmt.Sprintf("archive dir %s is inside PGDATA %s", paths.ArchiveDir, paths.PGData))
		layoutOK = false
	} else if err := checkStorePrivateDir(paths.ArchiveDir, uid); err != nil {
		add("wal_archive_dir", false, err.Error())
		layoutOK = false
	} else {
		add("wal_archive_dir", true, fmt.Sprintf("%s (0700)", paths.ArchiveDir))
	}

	fd := &rep.FailureDomain
	var devErrs []string
	dev := func(p string) uint64 {
		d, err := storeDeviceID(p)
		if err != nil {
			devErrs = append(devErrs, err.Error())
		}
		return d
	}
	fd.PGDataDev = dev(paths.PGData)
	fd.PGWALDev = dev(filepath.Join(paths.PGData, "pg_wal"))
	fd.ArchiveDev = dev(paths.ArchiveDir)
	fd.BackupDev = dev(paths.BackupDir)
	if len(devErrs) > 0 {
		add("archive_failure_domain", false, "stat: "+strings.Join(devErrs, "; "))
		add("backup_failure_domain", false, "stat: "+strings.Join(devErrs, "; "))
		layoutOK = false
	} else {
		override := ""
		switch {
		case storeWALTestOnlySameDevice:
			override = "test-only"
		case allowSameDevice:
			override = "operator"
		}
		fd.ArchiveSeparate = fd.ArchiveDev != fd.PGDataDev && fd.ArchiveDev != fd.PGWALDev
		fd.BackupSeparate = fd.BackupDev != fd.PGDataDev && fd.BackupDev != fd.PGWALDev
		domain := func(name, what, dir string, devID uint64, separate bool) {
			switch {
			case separate:
				add(name, true, fmt.Sprintf("%s %s is on device %d, PGDATA on %d, pg_wal on %d", what, dir, devID, fd.PGDataDev, fd.PGWALDev))
			case override != "":
				fd.Override = override
				add(name, true, fmt.Sprintf("OVERRIDE (%s): %s %s shares device %d with PGDATA/pg_wal; NOT protected against media loss", override, what, dir, devID))
			default:
				add(name, false, fmt.Sprintf("%s %s shares device %d with PGDATA/pg_wal, so losing that volume loses both; move it to another device (or pass --allow-same-device, which still reports media_loss_protected=false)", what, dir, devID))
				layoutOK = false
			}
		}
		domain("archive_failure_domain", "archive dir", paths.ArchiveDir, fd.ArchiveDev, fd.ArchiveSeparate)
		domain("backup_failure_domain", "backup dir", paths.BackupDir, fd.BackupDev, fd.BackupSeparate)
	}

	statusDir := filepath.Join(paths.PGData, "pg_wal", "archive_status")
	entries, err := os.ReadDir(statusDir)
	if err != nil {
		add("wal_archive_backlog", false, fmt.Sprintf("read %s: %v", statusDir, err))
		layoutOK = false
	} else {
		var oldest time.Time
		rep.ReadySegments = 0
		for _, ent := range entries {
			if !strings.HasSuffix(ent.Name(), ".ready") {
				continue
			}
			rep.ReadySegments++
			if info, ierr := ent.Info(); ierr == nil && (oldest.IsZero() || info.ModTime().Before(oldest)) {
				oldest = info.ModTime()
			}
		}
		if rep.ReadySegments == 0 {
			add("wal_archive_backlog", true, "no completed segment is waiting for the archiver")
		} else {
			age := now.Sub(oldest)
			rep.OldestReadyAgeSec = age.Seconds()
			if age > storeWALReadyMaxAge {
				add("wal_archive_backlog", false, fmt.Sprintf("%d segment(s) waiting for the archiver, the oldest for %s (limit %s): the archiver is stuck or failing", rep.ReadySegments, age.Round(time.Second), storeWALReadyMaxAge))
				layoutOK = false
			} else {
				add("wal_archive_backlog", true, fmt.Sprintf("%d segment(s) waiting for the archiver, the oldest for %s", rep.ReadySegments, age.Round(time.Second)))
			}
		}
	}
	rep.layoutOK = layoutOK
	return checks
}

// evaluateStoreWALServer checks the running server's archiving against the
// managed configuration and its archiver statistics.
func evaluateStoreWALServer(snap storeWALSnapshot, paths storePaths, archive storeWALArchive, archiveErr error) []storeCheckResult {
	var checks []storeCheckResult
	add := func(name string, ok bool, detail string) {
		checks = append(checks, storeCheckResult{Name: name, OK: ok, Detail: detail})
	}
	switch snap.ArchiveMode {
	case "on", "always":
		add("wal_archive_mode", true, fmt.Sprintf("archive_mode=%s", snap.ArchiveMode))
	default:
		add("wal_archive_mode", false, fmt.Sprintf("archive_mode=%q: WAL is not being archived; render it with `store init --force-config` and restart PostgreSQL (archive_mode needs a restart)", snap.ArchiveMode))
	}
	want := storeWALArchiveCommand(paths)
	switch {
	case want == "":
		add("wal_archive_command", false, fmt.Sprintf("no archiving recorded for %s in cluster.json; run `store init --archive-dir %s --force-config`", paths.ArchiveDir, paths.ArchiveDir))
	case snap.ArchiveLibrary != "":
		add("wal_archive_command", false, fmt.Sprintf("archive_library=%q overrides the managed archive_command", snap.ArchiveLibrary))
	case snap.ArchiveCommand != want:
		add("wal_archive_command", false, fmt.Sprintf("server archive_command=%q, want %q (re-render with `store init --force-config` and reload)", snap.ArchiveCommand, want))
	default:
		add("wal_archive_command", true, fmt.Sprintf("archiving to %s", paths.ArchiveDir))
	}
	if snap.ArchiveTimeoutS <= 0 || snap.ArchiveTimeoutS != int(storeWALArchiveTimeout(paths)/time.Second) {
		add("wal_archive_timeout", false, fmt.Sprintf("server archive_timeout=%ds, configured %s", snap.ArchiveTimeoutS, storeWALArchiveTimeout(paths)))
	} else {
		add("wal_archive_timeout", true, fmt.Sprintf("archive_timeout=%ds (bounds unarchived WAL only while the archiver is healthy)", snap.ArchiveTimeoutS))
	}

	failing := snap.FailedCount > 0 && snap.LastFailedTime != nil &&
		(snap.LastArchivedTime == nil || !snap.LastFailedTime.Before(*snap.LastArchivedTime))
	switch {
	case failing:
		last := "never"
		if snap.LastArchivedTime != nil {
			last = fmt.Sprintf("%s at %s", snap.LastArchivedWAL, snap.LastArchivedTime.UTC().Format(time.RFC3339))
		}
		add("wal_archiver", false, fmt.Sprintf("archiver failing: %s failed at %s (%d failure(s)), last success %s", snap.LastFailedWAL, snap.LastFailedTime.UTC().Format(time.RFC3339), snap.FailedCount, last))
	case snap.LastArchivedTime == nil:
		add("wal_archiver", true, "no failures; nothing archived since the statistics were reset")
	default:
		add("wal_archiver", true, fmt.Sprintf("%d archived, last %s at %s", snap.ArchivedCount, snap.LastArchivedWAL, snap.LastArchivedTime.UTC().Format(time.RFC3339)))
	}

	switch {
	case archiveErr != nil:
		add("wal_archive_latest", false, archiveErr.Error())
	case snap.LastArchivedWAL == "":
		add("wal_archive_latest", true, "no archived file to look for yet")
	case !archive.has(snap.LastArchivedWAL):
		add("wal_archive_latest", false, fmt.Sprintf("server archived %s but it is not in %s (wrong or replaced archive dir)", snap.LastArchivedWAL, paths.ArchiveDir))
	default:
		add("wal_archive_latest", true, fmt.Sprintf("%s present in the archive", snap.LastArchivedWAL))
	}
	return checks
}

func storeChecksOK(checks []storeCheckResult) bool {
	for _, c := range checks {
		if !c.OK {
			return false
		}
	}
	return true
}

// ============================================================================
// quartermaster store wal status (the release gate)
// ============================================================================

type storeWALStatusOptions struct {
	AckLSN     string
	AckCurrent bool
	Switch     bool
	Wait       time.Duration
	Timeout    time.Duration
}

type storeBaseBackupRef struct {
	ID       string `json:"id"`
	Path     string `json:"path"`
	Timeline uint32 `json:"timeline"`
	StartLSN string `json:"start_lsn"`
	StopLSN  string `json:"stop_lsn"`
}

type storeWALAck struct {
	LSN       string `json:"lsn"`
	Source    string `json:"source"` // "argument" or "flushed"
	Covered   bool   `json:"covered"`
	Uncovered string `json:"uncovered,omitempty"`
	WaitedMS  int64  `json:"waited_ms"`
}

// storeWALStatusResult is the archive/frontier contract other tools read
// (docs/store-physical-recovery.md). A release needs ok && media_loss_protected.
type storeWALStatusResult struct {
	Format                string              `json:"format"`
	OK                    bool                `json:"ok"`
	MediaLossProtected    bool                `json:"media_loss_protected"`
	FailureDomainOverride string              `json:"failure_domain_override,omitempty"`
	InstallationID        string              `json:"installation_id,omitempty"`
	SystemIdentifier      string              `json:"system_identifier,omitempty"`
	Timeline              uint32              `json:"timeline,omitempty"`
	WALSegmentSize        int64               `json:"wal_segment_size,omitempty"`
	ArchiveDir            string              `json:"archive_dir,omitempty"`
	ArchiveTimeoutSec     int                 `json:"archive_timeout_s,omitempty"`
	FlushedLSN            string              `json:"flushed_lsn,omitempty"`
	InsertLSN             string              `json:"insert_lsn,omitempty"`
	ArchivedLSN           string              `json:"archived_lsn,omitempty"`
	ArchivedThrough       string              `json:"archived_through,omitempty"`
	FirstMissing          string              `json:"first_missing,omitempty"`
	BaseBackup            *storeBaseBackupRef `json:"base_backup,omitempty"`
	Ack                   *storeWALAck        `json:"ack,omitempty"`
	Switched              bool                `json:"switched,omitempty"`
	Checks                []storeCheckResult  `json:"checks"`
	// BackupMaintenance is the recorded retention and drill picture.
	// It never gates ok: held WAL or a stale drill doesn't make the
	// proven frontier less proven, it just needs naming.
	BackupMaintenance *storeBackupHealthSummary `json:"backup_maintenance,omitempty"`
	CheckedAt         time.Time                 `json:"checked_at"`
}

func storeWALCmd(e storeOpsEnv, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	switch args[0] {
	case "push":
		return storeWALPushCmd(e, args[1:])
	case "status":
		return storeWALStatusCmd(e, args[1:])
	default:
		return fmt.Errorf("unknown store wal subcommand %q (push, status, help)", args[0])
	}
}

func storeWALPushCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store wal push", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	archiveDir := fs.String("archive-dir", "", "WAL archive directory")
	pos, err := interspersed(fs, args)
	if err != nil {
		return fmt.Errorf("store wal push: %w", err)
	}
	if len(pos) != 2 || strings.TrimSpace(*archiveDir) == "" {
		return errors.New("usage: quartermaster store wal push --archive-dir DIR PATH NAME (PostgreSQL archive_command %p %f)")
	}
	if !storeWALFileRE.MatchString(pos[1]) || pos[0] != filepath.Join("pg_wal", pos[1]) {
		return errors.New("store wal push requires PostgreSQL's matching pg_wal/NAME and NAME arguments")
	}
	outcome, err := storeWALPush(*archiveDir, pos[0], pos[1], e.Platform.getuid())
	if err != nil {
		return fmt.Errorf("store wal push %s: %w", pos[1], err)
	}
	if strings.HasPrefix(outcome, "already") {
		fmt.Fprintf(e.Stderr, "quartermaster: %s %s\n", pos[1], outcome)
	}
	return nil
}

func storeWALStatusCmd(e storeOpsEnv, args []string) error {
	fs := flag.NewFlagSet("store wal status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var pf storePathFlags
	bindStorePathFlags(fs, &pf, e.Cfg.Store)
	var o storeWALStatusOptions
	fs.StringVar(&o.AckLSN, "ack-lsn", "", "acknowledged LSN the archive must cover")
	fs.BoolVar(&o.AckCurrent, "ack-current", false, "require the archive to cover everything flushed so far")
	fs.BoolVar(&o.Switch, "switch", false, "force a WAL segment switch when the ack is not yet archived")
	fs.DurationVar(&o.Wait, "wait", 0, "wait up to this long for the archive to cover the ack")
	fs.DurationVar(&o.Timeout, "timeout", storeWALStatusDefaultTimeout, "bound one evaluation (doctor and archive verification) to this long")
	asJSON := fs.Bool("json", false, "emit JSON output")
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeUsage)
		return err
	}
	if err != nil {
		return fmt.Errorf("store wal status: %w", err)
	}
	if len(pos) > 0 {
		return fmt.Errorf("store wal status takes no positional arguments, got %q", pos)
	}
	res, err := storeWALStatus(e, pf, o)
	res.BackupMaintenance = loadStoreBackupHealthSummary(e.backupHealthDir(), e.Now().UTC())
	if *asJSON {
		_ = emitStoreJSON(e.Stdout, res)
		if err != nil || !res.OK {
			return &exitError{code: 1}
		}
		return nil
	}
	// The LSNs are the contract other tools read, and they read it from
	// --json. A person needs to know whether the archive would survive
	// losing this disk, and what's missing when it wouldn't.
	failed := storeCheckFailures(res.Checks)
	switch {
	case res.OK && res.MediaLossProtected:
		fmt.Fprintf(e.Stdout, "the WAL archive is current and on another device: %s, and everything flushed so far is archived\n", storeChecksSummary(res.Checks, failed))
	case res.OK:
		fmt.Fprintf(e.Stdout, "the WAL archive is current, but it would not survive losing the store's disk: %s\n", storeChecksSummary(res.Checks, failed))
		if res.FailureDomainOverride != "" {
			fmt.Fprintln(e.Stdout, "  "+res.FailureDomainOverride)
		}
	case err == nil && storeWALStatusOnlyLagging(res):
		// The ordinary state of a healthy store: everything completed is
		// archived and verified, and the segment PostgreSQL is still
		// writing isn't in the archive because it isn't finished. Calling
		// that unprotected would train the operator to ignore the word.
		fmt.Fprintf(e.Stdout, "the WAL archive is gap-free through %s and every segment since the base backup verified, but the newest WAL isn't in it yet\n", res.ArchivedThrough)
		if res.Switched {
			fmt.Fprintf(e.Stdout, "  PostgreSQL has closed %s and the archiver hasn't taken it yet; losing the store's disk now would lose the WAL in it", res.FirstMissing)
		} else {
			fmt.Fprintf(e.Stdout, "  PostgreSQL is still writing %s; losing the store's disk now would lose the WAL in it", res.FirstMissing)
		}
		if res.ArchiveTimeoutSec > 0 {
			fmt.Fprintf(e.Stdout, ", and archive_timeout closes a segment within %ds", res.ArchiveTimeoutSec)
		}
		fmt.Fprintln(e.Stdout)
		fmt.Fprintln(e.Stdout, "  `quartermaster store wal status --switch --wait 60s` closes it now and proves the current frontier")
	default:
		fmt.Fprintf(e.Stdout, "the WAL archive does not protect the store: %s\n", storeChecksSummary(res.Checks, failed))
		writeStoreChecks(e.Stdout, res.Checks)
		if res.FirstMissing != "" {
			fmt.Fprintf(e.Stdout, "  first missing segment: %s\n", res.FirstMissing)
		}
		if res.Ack != nil && !res.Ack.Covered && res.Ack.Uncovered != "" {
			fmt.Fprintf(e.Stdout, "  the archive does not cover %s: %s\n", res.Ack.LSN, res.Ack.Uncovered)
		}
		fmt.Fprintln(e.Stdout, "`quartermaster store wal status --json` has the LSNs and every check")
	}
	writeStoreBackupHealthSummary(e.Stdout, res.BackupMaintenance)
	if err != nil {
		return err
	}
	if !res.OK {
		if storeWALStatusOnlyLagging(res) {
			return errors.New("store wal status refused: the archive does not cover the acknowledged frontier yet")
		}
		return errors.New("store wal status refused: the archive does not protect the store; see failed checks above")
	}
	return nil
}

// storeWALStatusOnlyLagging says whether the single thing wrong is that
// the archive stops exactly where the segment PostgreSQL is still writing
// begins. Doctor already refuses a failing or stuck archiver and the range
// check already read every segment in the range, so a gap, corruption, a
// missing base backup or a backlog of completed segments each fail some
// other check — or leave the archive more than one segment behind the
// flushed frontier — and none of them gets the gentle wording.
func storeWALStatusOnlyLagging(res storeWALStatusResult) bool {
	if res.OK || !res.MediaLossProtected || res.Ack == nil || res.Ack.Covered || res.ArchivedThrough == "" || res.FirstMissing == "" || res.WALSegmentSize <= 0 {
		return false
	}
	ackFailed := false
	for _, c := range res.Checks {
		if c.Name == "wal_ack" && !c.OK {
			ackFailed = true
		} else if !c.OK {
			return false
		}
	}
	if !ackFailed {
		return false
	}
	archived, err := parsePGLSN(res.ArchivedLSN)
	if err != nil {
		return false
	}
	flushed, err := parsePGLSN(res.FlushedLSN)
	if err != nil {
		return false
	}
	// The archived frontier is exclusive, so it should be the first byte
	// of the segment holding everything flushed.
	return archived == walSegStart(walSegNo(flushed, res.WALSegmentSize), res.WALSegmentSize)
}

// storeWALStatus is the release gate. With --wait it re-evaluates the whole
// gate (doctor, base backup, archive, ack) until it passes or the wait runs
// out, so an archiver that recovers within the window passes and one that
// stays broken refuses. --switch forces at most one segment switch.
func storeWALStatus(e storeOpsEnv, pf storePathFlags, o storeWALStatusOptions) (storeWALStatusResult, error) {
	e = e.withDefaults()
	if o.AckLSN != "" && o.AckCurrent {
		return storeWALStatusResult{Format: storeWALStatusFormat}, errors.New("store wal status: pass --ack-lsn or --ack-current, not both")
	}
	if o.Timeout < 0 {
		return storeWALStatusResult{Format: storeWALStatusFormat}, errors.New("store wal status: --timeout cannot be negative")
	}
	if o.Timeout == 0 {
		o.Timeout = storeWALStatusDefaultTimeout
	}
	if o.AckLSN == "" {
		o.AckCurrent = true // never report success without checking a frontier
	}
	var ackArg *pgLSN
	if o.AckLSN != "" {
		l, err := parsePGLSN(o.AckLSN)
		if err != nil {
			return storeWALStatusResult{Format: storeWALStatusFormat}, err
		}
		if l == 0 {
			return storeWALStatusResult{Format: storeWALStatusFormat}, errors.New("ack LSN cannot be zero")
		}
		ackArg = &l
	}
	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return storeWALStatusResult{Format: storeWALStatusFormat}, err
	}
	walDumpBin, err := findPGBin(e.Platform, "pg_waldump", filepath.Dir(bins.Postgres))
	if err != nil {
		return storeWALStatusResult{Format: storeWALStatusFormat}, err
	}
	start := time.Now()
	deadline := start.Add(o.Wait)
	switched := false
	cache := newWALVerifyCache()
	var firstID string
	for {
		// Each evaluation gets its own bound, so --wait can outlast one
		// slow read without any single read hanging the command. The
		// context reaches doctor's psql, the archive verification, and
		// pg_waldump/pg_verifybackup alike; a piece that runs out of time
		// fails its check by name rather than leaving the operator
		// watching a silent process.
		eval := e
		ctx, cancel := context.WithTimeout(e.Ctx, o.Timeout)
		eval.Ctx = ctx
		res, err := storeWALStatusOnce(eval, pf, o, ackArg, bins, walDumpBin, cache, &switched)
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded) && e.Ctx.Err() == nil
		cancel()
		if timedOut && !res.OK {
			res.Checks = append(res.Checks, storeCheckResult{Name: "wal_timeout", OK: false, Detail: fmt.Sprintf("one evaluation did not finish within %s, so this is not a complete answer; the failed checks above name the piece that ran out of time, and --timeout raises the bound", o.Timeout)})
		}
		// A poll that died in doctor has no identity to compare; calling
		// that an identity change would bury the timeout it actually hit.
		id := ""
		if res.SystemIdentifier != "" && res.Timeline != 0 {
			id = fmt.Sprintf("%s/%s/%d", res.InstallationID, res.SystemIdentifier, res.Timeline)
		}
		if firstID == "" {
			firstID = id
		} else if id != "" && firstID != id {
			res.OK, res.MediaLossProtected = false, false
			return res, errors.New("source identity or timeline changed while waiting for WAL coverage")
		}
		if o.AckCurrent && res.Ack != nil {
			if ackArg == nil {
				fixed, parseErr := parsePGLSN(res.Ack.LSN)
				if parseErr != nil {
					return res, parseErr
				}
				ackArg = &fixed // do not chase subsequent writes during --wait
			}
			res.Ack.Source = "flushed"
		}
		res.Switched = switched
		if res.Ack != nil {
			res.Ack.WaitedMS = time.Since(start).Milliseconds()
		}
		// A timed-out evaluation ends the wait. Retrying one could run
		// pg_switch_wal again after the server already took the first
		// switch, and the operator asked for a bound, not a loop of them.
		if timedOut || err != nil || res.OK || res.BaseBackup == nil || res.Ack == nil || res.Ack.Uncovered == "" || !time.Now().Before(deadline) {
			return res, err
		}
		select {
		case <-e.Ctx.Done():
			return res, e.Ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func storeWALStatusOnce(e storeOpsEnv, pf storePathFlags, o storeWALStatusOptions, ackArg *pgLSN, bins storeBinaries, walDumpBin string, cache *walVerifyCache, switched *bool) (storeWALStatusResult, error) {
	res := storeWALStatusResult{Format: storeWALStatusFormat, CheckedAt: e.Now().UTC()}
	add := func(name string, ok bool, detail string) {
		res.Checks = append(res.Checks, storeCheckResult{Name: name, OK: ok, Detail: detail})
	}
	doc, err := storeDoctorWith(e, pf, storeDoctorOptions{RequireWALArchive: true})
	if err != nil {
		return res, err
	}
	res.Checks = append(res.Checks, doc.Checks...)
	paths := doc.Paths
	res.ArchiveDir = paths.ArchiveDir
	if doc.WAL != nil {
		res.MediaLossProtected = doc.WAL.MediaLossProtected
		res.FailureDomainOverride = doc.WAL.FailureDomain.Override
		res.ArchiveTimeoutSec = doc.WAL.ArchiveTimeoutSec
	}
	if !doc.OK {
		// In particular, never issue pg_switch_wal on an unidentified server.
		return res, nil
	}
	if doc.WAL == nil || doc.WAL.Server == nil {
		add("wal_frontier", false, "no server WAL state (see the failed checks above)")
		return res, nil
	}
	snap := *doc.WAL.Server
	res.SystemIdentifier = snap.SystemIdentifier
	res.Timeline = snap.Timeline()
	res.WALSegmentSize = snap.WALSegmentSize
	res.FlushedLSN = snap.FlushLSN
	res.InsertLSN = snap.InsertLSN
	if doc.Durability != nil {
		res.InstallationID = strings.TrimSpace(doc.Durability.IdentityID)
		if res.InstallationID == "" {
			res.InstallationID = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(doc.Durability.DatabaseComment), storeIdentityCommentPrefix))
		}
	}
	if snap.InRecovery || res.Timeline == 0 || !validWALSegmentSize(snap.WALSegmentSize) {
		add("wal_frontier", false, fmt.Sprintf("server is in recovery or reports no current WAL file (in_recovery=%t, wal_file=%q)", snap.InRecovery, snap.CurrentWALFile))
		return res, nil
	}
	flushed, err := parsePGLSN(snap.FlushLSN)
	if err != nil {
		add("wal_frontier", false, err.Error())
		return res, nil
	}
	segSize := snap.WALSegmentSize

	var ack *pgLSN
	switch {
	case ackArg != nil:
		ack = ackArg
		res.Ack = &storeWALAck{LSN: ackArg.String(), Source: "argument"}
	case o.AckCurrent:
		ack = &flushed
		res.Ack = &storeWALAck{LSN: flushed.String(), Source: "flushed"}
	}
	if ack != nil && *ack > flushed {
		add("wal_ack", false, fmt.Sprintf("ack LSN %s is beyond the server's flushed WAL %s: not this cluster's LSN, or not yet durable", ack.String(), flushed.String()))
		return res, nil
	}

	meta, present, metaErr := loadStoreClusterMeta(paths.ClusterMetaPath())
	if metaErr != nil || !present || meta.InstallationID != res.InstallationID || res.InstallationID == "" {
		add("cluster_meta", false, "missing or mismatched installation identity")
		return res, nil
	}
	if ack == nil {
		return res, errors.New("no acknowledged frontier selected")
	}
	archive, err := readStoreWALArchive(paths.ArchiveDir)
	if err != nil {
		add("wal_archive_contiguous", false, err.Error())
		return res, nil
	}
	path, err := archive.timelinePath(res.Timeline)
	if err != nil {
		add("wal_archive_contiguous", false, err.Error())
		return res, nil
	}
	base, baseErr := selectStoreBaseBackupForStatus(paths, meta, snap, path, *ack)
	if baseErr != nil {
		add("wal_base_backup", false, baseErr.Error())
		return res, nil
	}
	res.BaseBackup = &storeBaseBackupRef{ID: base.ID, Path: base.Path, Timeline: base.Timeline, StartLSN: base.StartLSN, StopLSN: base.StopLSN}
	add("wal_base_backup", true, fmt.Sprintf("%s (timeline %d, %s..%s)", base.ID, base.Timeline, base.StartLSN, base.StopLSN))
	baseStart, _ := parsePGLSN(base.StartLSN)
	baseStop, _ := parsePGLSN(base.StopLSN)

	var archived pgLSN
	last, ok, missing := archive.archivedThrough(path, walSegNo(baseStart, segSize), segSize)
	res.FirstMissing = missing
	if ok {
		archived = walSegStart(last+1, segSize)
		res.ArchivedLSN = archived.String()
		res.ArchivedThrough = walSegmentName(walTimelineForSegment(path, last, segSize), last, segSize)
	}
	switch {
	case res.ArchivedLSN == "":
		add("wal_archive_contiguous", false, fmt.Sprintf("base backup %s needs %s, which is not in the archive", base.ID, res.FirstMissing))
	case archive.hasLaterSegment(path, last, segSize):
		add("wal_archive_contiguous", false, fmt.Sprintf("later segments exist after missing %s", missing))
	case archived < baseStop:
		add("wal_archive_contiguous", false, fmt.Sprintf("archive stops at %s (missing %s), before base backup %s is consistent at %s", res.ArchivedLSN, res.FirstMissing, base.ID, base.StopLSN))
	default:
		if tli, segno, ok := parseWALSegmentName(snap.LastArchivedWAL, segSize); ok && tli == res.Timeline && walSegStart(segno+1, segSize) > archived {
			add("wal_archive_contiguous", false, fmt.Sprintf("server archived through %s but the archive has a gap at %s", snap.LastArchivedWAL, res.FirstMissing))
		} else {
			add("wal_archive_contiguous", true, fmt.Sprintf("gap-free from %s through %s (archived frontier %s; flushed %s)", walSegmentName(base.Timeline, walSegNo(baseStart, segSize), segSize), res.ArchivedThrough, res.ArchivedLSN, flushed.String()))
		}
	}
	if ok {
		proof := walRangeCheck{sync: (*os.File).Sync, device: doc.WAL.FailureDomain.ArchiveDev, statusDir: filepath.Join(paths.PGData, "pg_wal", "archive_status"), cache: cache}
		if err := archive.verifySegments(e.Ctx, path, walSegNo(baseStart, segSize), last, segSize, snap.SystemIdentifier, proof); err != nil {
			if errors.Is(err, errWALPending) {
				res.Ack.Uncovered = err.Error() // eligible to retry under --wait
			}
			add("wal_segment_integrity", false, err.Error())
			res.ArchivedLSN, res.ArchivedThrough = "", ""
			return res, nil
		}
	}
	need, targetErr := exactWALTargetSegment(baseStop, *ack, segSize)
	var straddled bool
	if ok && targetErr == nil && last >= need && storeChecksOK(res.Checks) {
		var rerr error
		need, straddled, rerr = archive.resolveExactWALTarget(e.Ctx, walDumpBin, path, *ack, last, segSize, cache)
		if rerr != nil {
			add("wal_segment_integrity", false, rerr.Error())
			res.ArchivedLSN, res.ArchivedThrough = "", ""
			return res, nil
		}
	}
	// The base gets verified whenever the range around it is sound, not
	// only when the ack happens to be covered. Selecting a base reads its
	// manifest and stats a directory; a status that skipped pg_verifybackup
	// on the ordinary lagging path could call a corrupt or same-device base
	// healthy lag.
	if ok && targetErr == nil && storeChecksOK(res.Checks) {
		if err := storeBaseDevice(paths, base.dataPath()); err != nil {
			add("wal_base_device", false, err.Error())
			return res, nil
		}
		if err := verifyStorePhysicalBase(e, bins, base); err != nil {
			add("wal_base_integrity", false, err.Error())
			return res, nil
		}
		res.Ack.Covered = last >= need
	}
	if res.Ack.Covered {
		add("wal_ack", true, fmt.Sprintf("base %s is consistent by %s and the durable archive covers the exact target segment", base.ID, res.Ack.LSN))
	} else {
		from := res.ArchivedLSN
		if from == "" {
			from = base.StartLSN
		}
		if straddled && res.ArchivedLSN != "" {
			res.Ack.Uncovered = fmt.Sprintf("exact target record at %s straddles into unarchived %s", res.Ack.LSN, res.FirstMissing)
		} else if archived == *ack && res.ArchivedLSN != "" {
			res.Ack.Uncovered = fmt.Sprintf("exact target at segment boundary needs %s", res.FirstMissing)
		} else if archived > *ack && res.ArchivedLSN != "" {
			res.Ack.Uncovered = "physical archive checks failed"
		} else {
			res.Ack.Uncovered = fmt.Sprintf("(%s, %s]", from, res.Ack.LSN)
		}
		add("wal_ack", false, fmt.Sprintf("acknowledged WAL %s is not archived; losing PGDATA now would lose it (archiver lagging or failing, or archive_timeout not yet elapsed)", res.Ack.Uncovered))
		if o.Switch && !*switched && (!ok || last < need) {
			// Complete the segment holding the ack so the archiver can take it.
			if _, stderr, serr := runPGCmdSplit(e.Ctx, nil, "", bins.PSQL, "-h", paths.SocketDir, "-p", strconv.Itoa(paths.Port), "-d", paths.Database, "-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", "SELECT pg_switch_wal();"); serr != nil {
				add("wal_switch", false, fmt.Sprintf("pg_switch_wal: %v: %s", serr, strings.TrimSpace(stderr)))
			} else {
				*switched = true
			}
		}
	}
	res.OK = storeChecksOK(res.Checks)
	return res, nil
}

// selectStoreBaseBackupForStatus picks the newest base backup of this
// cluster that recovery along the server's current timeline can start from.
func selectStoreBaseBackupForStatus(paths storePaths, meta storeClusterMeta, snap storeWALSnapshot, path []walTimeline, ack pgLSN) (storeBaseBackupManifest, error) {
	bases, invalid := listStoreBaseBackups(paths.BackupDir)
	segSize := snap.WALSegmentSize
	for i := len(bases) - 1; i >= 0; i-- {
		b := bases[i]
		if meta.InstallationID != "" && b.InstallationID != meta.InstallationID {
			continue
		}
		if (!b.MediaLossProtected || b.FailureDomainOverride != "") && !storeWALTestOnlySameDevice {
			continue
		}
		if b.SystemIdentifier != snap.SystemIdentifier || b.WALSegmentSize != segSize {
			continue
		}
		start, err1 := parsePGLSN(b.StartLSN)
		stop, err2 := parsePGLSN(b.StopLSN)
		if err1 != nil || err2 != nil || !walTimelineHolds(path, b.Timeline, start, stop) {
			continue
		}
		if _, err := exactWALTargetSegment(stop, ack, segSize); err != nil {
			continue
		}
		return b, nil
	}
	msg := fmt.Sprintf("no usable base backup for this cluster at target %s on timeline %d in %s", ack, snap.Timeline(), filepath.Join(paths.BackupDir, storeBaseBackupSubdir))
	if len(invalid) > 0 {
		msg += fmt.Sprintf(" (%d unusable: %v)", len(invalid), invalid[0])
	}
	return storeBaseBackupManifest{}, errors.New(msg)
}

// sortedStoreBaseBackups orders base backups oldest first by start LSN.
func sortedStoreBaseBackups(bases []storeBaseBackupManifest) {
	sort.SliceStable(bases, func(i, j int) bool {
		li, _ := parsePGLSN(bases[i].StartLSN)
		lj, _ := parsePGLSN(bases[j].StartLSN)
		if li != lj {
			return li < lj
		}
		return bases[i].ID < bases[j].ID
	})
}
