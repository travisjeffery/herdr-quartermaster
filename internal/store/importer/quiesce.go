package importer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// CheckQuiescence verifies that no live legacy Quartermaster writer (ticker,
// executor, headless consumer/watch/admission leases, or inbox runner) is
// currently active against stateDir. It never creates or modifies files in
// stateDir.
func CheckQuiescence(stateDir string) error {
	stateDir = strings.TrimSpace(stateDir)
	if stateDir == "" {
		return nil
	}
	if _, err := os.Stat(stateDir); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat state dir %s: %w", stateDir, err)
	}

	var active []string

	// 1. Live ticker PID file.
	pidPath := filepath.Join(stateDir, "ticker.pid")
	if b, err := os.ReadFile(pidPath); err == nil {
		raw := strings.TrimSpace(string(b))
		if pid, perr := strconv.Atoi(raw); perr == nil && pid > 0 {
			if processAlive(pid) {
				active = append(active, fmt.Sprintf("ticker.pid=%d is running", pid))
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read %s: %w", pidPath, err)
	}

	// 2. Live executor Unix socket.
	sockPath := filepath.Join(stateDir, "run", "executor.sock")
	if fi, err := os.Stat(sockPath); err == nil && fi.Mode()&os.ModeSocket != 0 {
		conn, derr := net.DialTimeout("unix", sockPath, 250*time.Millisecond)
		if derr == nil {
			_ = conn.Close()
			active = append(active, fmt.Sprintf("executor socket %s is accepting connections", sockPath))
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", sockPath, err)
	}

	// 3. Live headless and inbox-runner flock files (read-only non-blocking probe).
	leasePaths := []string{
		filepath.Join(stateDir, "headless", "consumer.lease"),
		filepath.Join(stateDir, "headless", "watch.lease"),
		filepath.Join(stateDir, "headless", "admission"),
		filepath.Join(stateDir, "inbox-runner.lock"),
	}
	for _, lp := range leasePaths {
		locked, err := isFlockHeldReadOnly(lp)
		if err != nil {
			return err
		}
		if locked {
			rel, _ := filepath.Rel(stateDir, lp)
			if rel == "" {
				rel = lp
			}
			active = append(active, fmt.Sprintf("lease %s is currently held", rel))
		}
	}

	if len(active) > 0 {
		return fmt.Errorf("%w: %s", ErrActiveWriter, strings.Join(active, "; "))
	}
	return nil
}

func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// isFlockHeldReadOnly probes an existing flock file without creating or
// truncating it. On Linux/BSD, Flock operates on the open file description even
// when opened O_RDONLY.
func isFlockHeldReadOnly(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("probe lock %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true, nil
		}
		return false, fmt.Errorf("flock probe %s: %w", path, err)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false, nil
}

type beadsCandidateFile struct {
	abs string
	rel string
}

func collectBeadsCandidates(beadsDir string) []beadsCandidateFile {
	candidates := []beadsCandidateFile{
		{abs: filepath.Join(beadsDir, "last-touched"), rel: "last-touched"},
		{abs: filepath.Join(beadsDir, "metadata.json"), rel: "metadata.json"},
		{abs: filepath.Join(beadsDir, "config.yaml"), rel: "config.yaml"},
		{abs: filepath.Join(beadsDir, "dolt", ".dolt", "noms", "manifest"), rel: "dolt/.dolt/noms/manifest"},
	}
	metaBytes, err := os.ReadFile(filepath.Join(beadsDir, "metadata.json"))
	if err != nil {
		return candidates
	}
	var meta struct {
		DoltDatabase string `json:"dolt_database"`
		DoltDataDir  string `json:"dolt_data_dir"`
	}
	if json.Unmarshal(metaBytes, &meta) != nil {
		return candidates
	}
	dbName := strings.TrimSpace(meta.DoltDatabase)
	dataDir := strings.TrimSpace(meta.DoltDataDir)
	if dbName != "" {
		candidates = append(candidates, beadsCandidateFile{
			abs: filepath.Join(beadsDir, "dolt", dbName, ".dolt", "noms", "manifest"),
			rel: filepath.ToSlash(filepath.Join("dolt", dbName, ".dolt", "noms", "manifest")),
		})
	}
	if dataDir == "" {
		return candidates
	}
	baseAbs := filepath.Join(beadsDir, dataDir)
	relPrefix := dataDir
	if filepath.IsAbs(dataDir) {
		baseAbs = filepath.Clean(dataDir)
		relPrefix = "dolt_data_dir"
	}
	candidates = append(candidates, beadsCandidateFile{
		abs: filepath.Join(baseAbs, ".dolt", "noms", "manifest"),
		rel: filepath.ToSlash(filepath.Clean(filepath.Join(relPrefix, ".dolt", "noms", "manifest"))),
	})
	if dbName != "" {
		candidates = append(candidates, beadsCandidateFile{
			abs: filepath.Join(baseAbs, dbName, ".dolt", "noms", "manifest"),
			rel: filepath.ToSlash(filepath.Clean(filepath.Join(relPrefix, dbName, ".dolt", "noms", "manifest"))),
		})
	}
	return candidates
}

// CaptureBeadsDirFingerprint hashes the observable mutation indicators of a
// legacy .beads directory together with optional Dolt HEAD commit and working-set hashes.
func CaptureBeadsDirFingerprint(beadsDir, doltHead, doltWorking string) (BeadsFingerprint, error) {
	fp := BeadsFingerprint{
		BeadsDir:    strings.TrimSpace(beadsDir),
		DoltHead:    strings.TrimSpace(doltHead),
		DoltWorking: strings.TrimSpace(doltWorking),
	}
	if fp.BeadsDir != "" {
		seenAbs := map[string]bool{}
		for _, cand := range collectBeadsCandidates(fp.BeadsDir) {
			abs := filepath.Clean(cand.abs)
			if seenAbs[abs] {
				continue
			}
			seenAbs[abs] = true
			fd, ok, err := digestRegularFile(abs, cand.rel)
			if err != nil {
				return BeadsFingerprint{}, err
			}
			if ok {
				fp.Files = append(fp.Files, fd)
			}
		}
		sort.Slice(fp.Files, func(i, j int) bool { return fp.Files[i].RelPath < fp.Files[j].RelPath })
	}
	digest, err := store.CanonicalSHA256(struct {
		DoltHead    string       `json:"dolt_head"`
		DoltWorking string       `json:"dolt_working"`
		Files       []FileDigest `json:"files"`
	}{
		DoltHead:    fp.DoltHead,
		DoltWorking: fp.DoltWorking,
		Files:       fp.Files,
	})
	if err != nil {
		return BeadsFingerprint{}, fmt.Errorf("hash beads fingerprint: %w", err)
	}
	fp.Digest = digest
	return fp, nil
}

// importedStateFiles and importedStateDirs enumerate the exact legacy state-dir
// paths read by ReadStateDir. Non-imported local-disk runtime/workspace paths
// (roles/, rpc/, shims/, pi/, bin/, handoffs/, autoresearch/, iac/, beads-cache/,
// run/, headless/, board.json, digest.md, coordinator/ outside
// coordinator/exec/decisions/) are never walked or hashed.
var importedStateFiles = []string{
	"state.json",
	"ticker-heartbeat.json",
	"verify-state.json",
	"distill/proposals.json",
	"friction.jsonl",
	"desk/escalations.json",
	"desk/cursor.json",
	"outbox-ledger.json",
	"autonomy.json",
	"autonomy-off",
	"journal.jsonl",
	"watches/watches.json",
	"schedules.json",
	"snooze.json",
	"source-health.json",
	"tap/used.json",
	"notify/status.json",
	"desktop/notifications.json",
	"inbox-runner.json",
	"digest-state.json",
}

var importedStateDirs = []string{
	"events",
	"delegations",
	"jobs",
	"keys",
	"review-loops",
	"inbox",
	"desk/events",
	"outbox",
	"cards",
	"messages",
	"signals",
	"leases",
	"timers",
	"plans",
	"workflows",
	"councils",
	"coordinator/exec/decisions",
}

// CaptureStateFingerprint hashes every importable legacy file under stateDir
// matching ReadStateDir's scope (explicitly skipping secret key files tap/secret
// and events/cursor.key, keys/t3, lock/tmp/log files, and all non-imported
// local-disk runtime/workspace paths) so mid-import writes are detected
// deterministically without false positives from unrelated local state.
func CaptureStateFingerprint(stateDir string) (StateFingerprint, error) {
	stateDir = strings.TrimSpace(stateDir)
	fp := StateFingerprint{StateDir: stateDir}
	if stateDir == "" {
		digest, _ := store.CanonicalSHA256(fp.Files)
		fp.Digest = digest
		return fp, nil
	}
	if _, err := os.Stat(stateDir); errors.Is(err, fs.ErrNotExist) {
		digest, _ := store.CanonicalSHA256(fp.Files)
		fp.Digest = digest
		return fp, nil
	} else if err != nil {
		return StateFingerprint{}, fmt.Errorf("stat state dir %s: %w", stateDir, err)
	}

	seen := map[string]bool{}
	addFile := func(absPath, relSlash string) error {
		if seen[relSlash] || shouldSkipStateFile(relSlash, filepath.Base(absPath)) {
			return nil
		}
		fd, ok, err := digestRegularFile(absPath, relSlash)
		if err != nil {
			return err
		}
		if ok {
			seen[relSlash] = true
			fp.Files = append(fp.Files, fd)
		}
		return nil
	}

	for _, relSlash := range importedStateFiles {
		if err := addFile(filepath.Join(stateDir, filepath.FromSlash(relSlash)), relSlash); err != nil {
			return StateFingerprint{}, err
		}
	}

	for _, relDir := range importedStateDirs {
		absDir := filepath.Join(stateDir, filepath.FromSlash(relDir))
		fi, err := os.Lstat(absDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return StateFingerprint{}, fmt.Errorf("stat state dir %s: %w", absDir, err)
		}
		if !fi.IsDir() {
			continue
		}
		err = filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(stateDir, path)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if d.IsDir() {
				if shouldSkipStateDir(relSlash, d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			return addFile(path, relSlash)
		})
		if err != nil {
			return StateFingerprint{}, fmt.Errorf("walk state dir %s: %w", absDir, err)
		}
	}

	sort.Slice(fp.Files, func(i, j int) bool { return fp.Files[i].RelPath < fp.Files[j].RelPath })
	fp.FileCount = len(fp.Files)
	digest, err := store.CanonicalSHA256(fp.Files)
	if err != nil {
		return StateFingerprint{}, fmt.Errorf("hash state fingerprint: %w", err)
	}
	fp.Digest = digest
	return fp, nil
}

func shouldSkipStateDir(relSlash, name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	return relSlash == "keys/t3"
}

func shouldSkipStateFile(relSlash, name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	// D9: never hash or read secret key material during state-dir fingerprinting.
	if relSlash == "tap/secret" || relSlash == "events/cursor.key" {
		return true
	}
	// Transient lock, PID, and log files are not part of durable state.
	if strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".log") {
		return true
	}
	switch name {
	case "lock", "lease", "ticker.pid", "ticker.log":
		return true
	}
	return false
}

func digestRegularFile(absPath, relSlash string) (FileDigest, bool, error) {
	f, err := os.OpenFile(absPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return FileDigest{}, false, nil
	}
	if err != nil {
		return FileDigest{}, false, fmt.Errorf("open %s: %w", absPath, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return FileDigest{}, false, fmt.Errorf("stat %s: %w", absPath, err)
	}
	if !fi.Mode().IsRegular() {
		return FileDigest{}, false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return FileDigest{}, false, fmt.Errorf("hash %s: %w", absPath, err)
	}
	return FileDigest{
		RelPath:   relSlash,
		Size:      fi.Size(),
		MtimeNano: fi.ModTime().UTC().UnixNano(),
		SHA256:    hex.EncodeToString(h.Sum(nil)),
	}, true, nil
}

// VerifyKeyHygiene enforces D9 key isolation: tap/secret and events/cursor.key
// must reside strictly outside PGDATA and are excluded from PostgreSQL import.
func VerifyKeyHygiene(opts Options, livePGData string) (KeyHygieneReport, error) {
	tapPath := strings.TrimSpace(opts.TapSecretPath)
	if tapPath == "" && strings.TrimSpace(opts.FromState) != "" {
		tapPath = filepath.Join(opts.FromState, "tap", "secret")
	}
	cursorPath := strings.TrimSpace(opts.CursorKeyPath)
	if cursorPath == "" && strings.TrimSpace(opts.FromState) != "" {
		cursorPath = filepath.Join(opts.FromState, "events", "cursor.key")
	}

	pgDirs := uniqueNonEmpty([]string{opts.ExpectedPGData, livePGData})
	rep := KeyHygieneReport{
		OK:                     true,
		PGData:                 livePGData,
		TapSecretPath:          tapPath,
		TapSecretOutsidePGData: true,
		CursorKeyPath:          cursorPath,
		CursorKeyOutsidePGData: true,
	}
	if rep.PGData == "" {
		rep.PGData = opts.ExpectedPGData
	}

	var violations []string
	checkKeyFile := func(label, path string, exists *bool, outside *bool) {
		if path == "" {
			return
		}
		fi, err := os.Lstat(path)
		if err == nil {
			*exists = true
			rep.ExcludedKeyFiles = append(rep.ExcludedKeyFiles, label)
			if !fi.Mode().IsRegular() {
				rep.OK = false
				violations = append(violations, fmt.Sprintf("%s %s must be a regular file (mode %s)", label, path, fi.Mode()))
			} else if perm := fi.Mode().Perm(); perm&0o077 != 0 {
				rep.OK = false
				violations = append(violations, fmt.Sprintf("%s %s has permissions %04o (require 0600 or stricter, no group/other access)", label, path, perm))
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			rep.OK = false
			violations = append(violations, fmt.Sprintf("stat %s %s: %v", label, path, err))
		}
		for _, dir := range pgDirs {
			if pathWithinDir(path, dir) {
				*outside = false
				rep.OK = false
				violations = append(violations, fmt.Sprintf("%s %s must live outside PGDATA %s", label, path, dir))
			}
		}
	}
	checkKeyFile("tap/secret", tapPath, &rep.TapSecretExists, &rep.TapSecretOutsidePGData)
	checkKeyFile("events/cursor.key", cursorPath, &rep.CursorKeyExists, &rep.CursorKeyOutsidePGData)
	sort.Strings(rep.ExcludedKeyFiles)
	if len(violations) > 0 {
		return rep, fmt.Errorf("%w: %s", ErrKeyHygiene, strings.Join(violations, "; "))
	}
	return rep, nil
}

func uniqueNonEmpty(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		c := filepath.Clean(s)
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func pathWithinDir(path, dir string) bool {
	path = strings.TrimSpace(path)
	dir = strings.TrimSpace(dir)
	if path == "" || dir == "" {
		return false
	}
	p := resolveAncestors(path)
	d := resolveAncestors(dir)
	rel, err := filepath.Rel(d, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolveAncestors(path string) string {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	path = filepath.Clean(path)
	var tail []string
	cur := path
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{r}, tail...)
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}
