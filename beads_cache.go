package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	beadsCacheVersion = 1
	// readyCacheMaxAge bounds how long a cached `bd ready` snapshot is served
	// without re-checking UTC_TIMESTAMP()-dependent defer_until transitions.
	readyCacheMaxAge = 60 * time.Second
	maxStampFileSize = 4096
)

type beadsCacheStamp struct {
	BeadsDir           string `json:"beads_dir"`
	LastTouchedMtimeNS int64  `json:"last_touched_mtime_ns"`
	LastTouchedSize    int64  `json:"last_touched_size"`
	LastTouchedContent string `json:"last_touched_content"`
	MetadataMtimeNS    int64  `json:"metadata_mtime_ns"`
	MetadataSize       int64  `json:"metadata_size"`
	ManifestContent    string `json:"manifest_content,omitempty"`
}

func (s beadsCacheStamp) valid() bool {
	return s.BeadsDir != "" && s.LastTouchedMtimeNS != 0
}

type beadsCacheEntry struct {
	Version int             `json:"version"`
	Query   string          `json:"query"`
	SavedAt time.Time       `json:"saved_at"`
	Stamp   beadsCacheStamp `json:"stamp"`
	Beads   []Bead          `json:"beads"`
}

// resolvedDir returns the effective .beads directory for b: b.dir when pinned,
// else BEADS_DIR from the environment, else the nearest ancestor .beads
// directory from cwd.
func (b Beads) resolvedDir() string {
	if b.dir != "" {
		return filepath.Clean(b.dir)
	}
	if d := strings.TrimSpace(os.Getenv("BEADS_DIR")); d != "" {
		return filepath.Clean(d)
	}
	return discoverBeadsDirFromCwd()
}

func discoverBeadsDirFromCwd() string {
	dir, err := os.Getwd()
	if err != nil || dir == "" {
		return ""
	}
	dir = filepath.Clean(dir)
	for {
		cand := filepath.Join(dir, ".beads")
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			for _, marker := range []string{"metadata.json", "last-touched", "embeddeddolt", "dolt"} {
				if _, err := os.Stat(filepath.Join(cand, marker)); err == nil {
					return cand
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// readBeadsCacheStamp builds the invalidation stamp for beadsDir. Returns
// ok=false whenever .beads/last-touched is absent or unreadable so callers
// fall back transparently to bd.
func readBeadsCacheStamp(beadsDir string) (beadsCacheStamp, bool) {
	if beadsDir == "" {
		return beadsCacheStamp{}, false
	}
	beadsDir = filepath.Clean(beadsDir)
	ltPath := filepath.Join(beadsDir, "last-touched")
	ltInfo, err := os.Stat(ltPath)
	if err != nil || ltInfo.IsDir() || ltInfo.Size() > maxStampFileSize {
		return beadsCacheStamp{}, false
	}
	ltBytes, err := os.ReadFile(ltPath)
	if err != nil {
		return beadsCacheStamp{}, false
	}
	stamp := beadsCacheStamp{
		BeadsDir:           beadsDir,
		LastTouchedMtimeNS: ltInfo.ModTime().UnixNano(),
		LastTouchedSize:    ltInfo.Size(),
		LastTouchedContent: strings.TrimSpace(string(ltBytes)),
	}
	metaPath := filepath.Join(beadsDir, "metadata.json")
	if metaInfo, err := os.Stat(metaPath); err == nil && !metaInfo.IsDir() {
		stamp.MetadataMtimeNS = metaInfo.ModTime().UnixNano()
		stamp.MetadataSize = metaInfo.Size()
	}
	// In embedded Dolt mode, some writes (for example `bd label add` or
	// `bd remember`) update the Dolt store without touching .beads/last-touched.
	// Reading the small (~150B) noms manifest root-hash content catches every
	// Dolt write while staying stable across read-only `bd list`/`bd show` calls
	// (which may bump manifest mtime without changing its content).
	if manifest := readEmbeddedDoltManifest(beadsDir); manifest != "" {
		stamp.ManifestContent = manifest
	}
	return stamp, true
}

func readEmbeddedDoltManifest(beadsDir string) string {
	meta, ok := readBeadsMetadata(beadsDir)
	if !ok || strings.EqualFold(meta.DoltMode, "server") {
		return ""
	}
	db := strings.TrimSpace(meta.DoltDatabase)
	if db == "" {
		db = "beads"
	}
	candidates := []string{
		filepath.Join(beadsDir, "embeddeddolt", db, ".dolt", "noms", "manifest"),
		filepath.Join(beadsDir, "dolt", db, ".dolt", "noms", "manifest"),
	}
	if meta.DoltDataDir != "" {
		candidates = append([]string{filepath.Join(meta.DoltDataDir, db, ".dolt", "noms", "manifest")}, candidates...)
	}
	for _, p := range candidates {
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() || fi.Size() == 0 || fi.Size() > maxStampFileSize {
			continue
		}
		if raw, err := os.ReadFile(p); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return ""
}

func beadsCacheDir() string {
	sd := stateDir()
	if sd == "" {
		return ""
	}
	return filepath.Join(sd, "beads-cache")
}

func shortHashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func beadsCachePath(beadsDir, queryKey string) string {
	dir := beadsCacheDir()
	if dir == "" || beadsDir == "" || queryKey == "" {
		return ""
	}
	name := shortHashHex(filepath.Clean(beadsDir)) + "-" + shortHashHex(queryKey) + ".json"
	return filepath.Join(dir, name)
}

func loadBeadsCache(beadsDir, queryKey string, stamp beadsCacheStamp, maxAge time.Duration) ([]Bead, bool) {
	if !stamp.valid() {
		return nil, false
	}
	p := beadsCachePath(beadsDir, queryKey)
	if p == "" {
		return nil, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	var entry beadsCacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, false
	}
	if entry.Version != beadsCacheVersion || entry.Query != queryKey || entry.Stamp != stamp {
		return nil, false
	}
	if maxAge > 0 && (entry.SavedAt.IsZero() || time.Since(entry.SavedAt) > maxAge) {
		return nil, false
	}
	return entry.Beads, true
}

func saveBeadsCache(beadsDir, queryKey string, stamp beadsCacheStamp, beads []Bead) {
	if !stamp.valid() {
		return
	}
	p := beadsCachePath(beadsDir, queryKey)
	if p == "" {
		return
	}
	entry := beadsCacheEntry{
		Version: beadsCacheVersion,
		Query:   queryKey,
		SavedAt: time.Now().UTC(),
		Stamp:   stamp,
		Beads:   beads,
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	_ = writeCacheAtomic(p, data)
}

func writeCacheAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".beads-cache-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func invalidateBeadsCache(beadsDir string) {
	dir := beadsCacheDir()
	if dir == "" || beadsDir == "" {
		return
	}
	prefix := shortHashHex(filepath.Clean(beadsDir)) + "-*.json"
	matches, err := filepath.Glob(filepath.Join(dir, prefix))
	if err != nil {
		return
	}
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// listCacheKey returns a canonical cache key for read-only `bd list` args,
// returning ok=false for time-windowed queries (like --closed-after) so the
// cache directory stays bounded.
func listCacheKey(args []string) (string, bool) {
	norm := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasSuffix(arg, "-after") || strings.HasSuffix(arg, "-before") {
			return "", false
		}
		if arg == "--status" && i+1 < len(args) {
			parts := strings.Split(args[i+1], ",")
			cleaned := make([]string, 0, len(parts))
			for _, p := range parts {
				if p = strings.TrimSpace(p); p != "" {
					cleaned = append(cleaned, p)
				}
			}
			slices.Sort(cleaned)
			norm = append(norm, "--status", strings.Join(cleaned, ","))
			i++
			continue
		}
		norm = append(norm, arg)
	}
	return "list:" + strings.Join(norm, "\x00"), true
}

func nonClosedCacheKey() string {
	k, _ := listCacheKey([]string{"--status", strings.Join(boardStatuses, ",")})
	return k
}

// deriveFromNonClosedCache serves Active() or Next() from an already-warm
// NonClosed() snapshot for the exact same stamp without spawning bd.
func deriveFromNonClosedCache(beadsDir string, stamp beadsCacheStamp, pred func(Bead) bool) ([]Bead, bool) {
	all, ok := loadBeadsCache(beadsDir, nonClosedCacheKey(), stamp, 0)
	if !ok {
		return nil, false
	}
	var out []Bead
	for _, b := range all {
		if pred(b) {
			out = append(out, b)
		}
	}
	return out, true
}
