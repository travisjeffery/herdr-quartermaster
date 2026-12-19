package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

//go:embed pi/autoresearch-after.sh
var piAutoresearchAfterHook []byte

const (
	roleAutoresearch         = "autoresearch"
	autoresearchRunningLabel = "autoresearch:running"
	defaultBenchLockLabel    = "lock:bench-cpu"

	autoresearchManifestVersion      = 1
	defaultAutoresearchMaxIterations = 30
	defaultAutoresearchMaxCap        = 100
	autoresearchSpendCheckMaxAge     = 24 * time.Hour
)

var (
	errAutoresearch           = errors.New("autoresearch")
	autoresearchSHA256RE      = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	floatingExtensionPrefixes = []string{
		"npm:", "npx:", "git:", "github:", "http://", "https://",
	}
)

// AutoresearchConfig is [autoresearch] in config.toml: pins the local reviewed
// pi-autoresearch extension path, bounds maxIterations, and configures spend
// and resource-lock defaults for role:autoresearch campaigns.
type AutoresearchConfig struct {
	// ExtensionPath pins the reviewed local entrypoint for pi-autoresearch
	// (e.g. ~/.local/share/pi-autoresearch/extensions/pi-autoresearch/index.ts).
	// Floating package specifiers (npm:, git:, http:, https:) are rejected.
	ExtensionPath string `toml:"extension_path"`
	// ExtensionSHA256 optionally pins the lowercase/uppercase hex SHA-256
	// digest of ExtensionPath. When set, dispatch and run_experiment verify
	// exact digest equality before running.
	ExtensionSHA256 string `toml:"extension_sha256"`
	// ExtensionTreeSHA256 optionally pins the deterministic SHA-256 tree digest
	// over all regular non-hidden .ts/.js/.mjs/.json files under
	// filepath.Dir(ExtensionPath), protecting multi-file extensions (such as
	// pi-autoresearch v2.0.0) against sibling-module tampering. Compute with
	// `quartermaster autoresearch hash`.
	ExtensionTreeSHA256 string `toml:"extension_tree_sha256"`
	// DefaultMaxIterations is the default per-campaign experiment cap (default 30).
	DefaultMaxIterations int `toml:"default_max_iterations"`
	// MaxIterationsCap is the hard ceiling on maxIterations (default 100).
	MaxIterationsCap int `toml:"max_iterations_cap"`
	// DefaultMaxMinutes optionally bounds campaign wall time in minutes.
	DefaultMaxMinutes int `toml:"default_max_minutes"`
	// DefaultSpendUSD optionally supplies a default estimated spend in USD for
	// autonomy spend-dial gating when --spend is not passed on dispatch.
	DefaultSpendUSD string `toml:"default_spend_usd"`
	// RequireBenchLock enforces lock:bench-cpu serialization for
	// role:autoresearch dispatches (default true when unset).
	RequireBenchLock *bool `toml:"require_bench_lock"`
}

func (a AutoresearchConfig) effectiveMaxIterationsCap() int {
	if a.MaxIterationsCap > 0 {
		return a.MaxIterationsCap
	}
	return defaultAutoresearchMaxCap
}

func (a AutoresearchConfig) requireBenchLock() bool {
	return desktopBool(a.RequireBenchLock, true)
}

func isFloatingExtensionSpec(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range floatingExtensionPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// validateAutoresearch fails closed on unsafe or inconsistent [autoresearch]
// configuration at config load time.
func (c Config) validateAutoresearch(md *toml.MetaData) error {
	a := c.Autoresearch
	if a.ExtensionPath != "" {
		trimmed := strings.TrimSpace(a.ExtensionPath)
		if trimmed == "" || trimmed != a.ExtensionPath {
			return errors.New("[autoresearch] extension_path must not be whitespace-only or have surrounding whitespace")
		}
		if isFloatingExtensionSpec(trimmed) {
			return fmt.Errorf("[autoresearch] extension_path %q must be a pinned local file path, not a floating package or URL", a.ExtensionPath)
		}
		expanded := expandHome(trimmed)
		if !filepath.IsAbs(expanded) {
			return fmt.Errorf("[autoresearch] extension_path %q must be an absolute (or ~/...) local file path", a.ExtensionPath)
		}
	}
	if a.ExtensionSHA256 != "" {
		if strings.TrimSpace(a.ExtensionPath) == "" {
			return errors.New("[autoresearch] extension_sha256 requires extension_path to be set")
		}
		if !autoresearchSHA256RE.MatchString(strings.TrimSpace(a.ExtensionSHA256)) {
			return fmt.Errorf("[autoresearch] extension_sha256 %q must be a 64-character hex SHA-256 digest", a.ExtensionSHA256)
		}
	}
	if a.ExtensionTreeSHA256 != "" {
		if strings.TrimSpace(a.ExtensionPath) == "" {
			return errors.New("[autoresearch] extension_tree_sha256 requires extension_path to be set")
		}
		if !autoresearchSHA256RE.MatchString(strings.TrimSpace(a.ExtensionTreeSHA256)) {
			return fmt.Errorf("[autoresearch] extension_tree_sha256 %q must be a 64-character hex SHA-256 digest", a.ExtensionTreeSHA256)
		}
	}
	defaultDefined := md != nil && md.IsDefined("autoresearch", "default_max_iterations")
	if a.DefaultMaxIterations < 0 || (a.DefaultMaxIterations == 0 && defaultDefined) {
		return fmt.Errorf("[autoresearch] default_max_iterations %d must be > 0", a.DefaultMaxIterations)
	}
	capDefined := md != nil && md.IsDefined("autoresearch", "max_iterations_cap")
	if a.MaxIterationsCap < 0 || (a.MaxIterationsCap == 0 && capDefined) {
		return fmt.Errorf("[autoresearch] max_iterations_cap %d must be > 0", a.MaxIterationsCap)
	}
	capVal := a.effectiveMaxIterationsCap()
	if a.DefaultMaxIterations > capVal {
		return fmt.Errorf("[autoresearch] default_max_iterations %d exceeds max_iterations_cap %d", a.DefaultMaxIterations, capVal)
	}
	if a.DefaultMaxMinutes < 0 {
		return fmt.Errorf("[autoresearch] default_max_minutes %d must be >= 0", a.DefaultMaxMinutes)
	}
	if strings.TrimSpace(a.DefaultSpendUSD) != "" {
		if _, err := parseAmount(a.DefaultSpendUSD); err != nil {
			return fmt.Errorf("[autoresearch] default_spend_usd: %w", err)
		}
	}
	return nil
}

// AutoresearchExtensionInfo describes a verified local pi-autoresearch
// extension entrypoint, its directory-tree integrity digests, and any bundled
// sibling skills/ directory discovered alongside the package checkout.
type AutoresearchExtensionInfo struct {
	Path       string            `json:"extension_path"`
	Dir        string            `json:"extension_dir"`
	SHA256     string            `json:"extension_sha256"`
	TreeSHA256 string            `json:"extension_tree_sha256"`
	Files      map[string]string `json:"extension_files"`
	SkillsDir  string            `json:"skills_dir,omitempty"`
}

func isAutoresearchExtensionModuleFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".ts", ".js", ".mjs", ".json":
		return true
	default:
		return false
	}
}

// computeAutoresearchTreeSHA256 computes a canonical SHA-256 tree digest from a
// map of POSIX-relative module paths to their lowercase SHA-256 file digests.
// Both Go and pi/autoresearch.ts use this exact format: for each sorted relPath,
// hash "<fileSHA>\x00<relPath>\x00".
func computeAutoresearchTreeSHA256(files map[string]string) string {
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, rel := range keys {
		h.Write([]byte(strings.ToLower(strings.TrimSpace(files[rel]))))
		h.Write([]byte{0})
		h.Write([]byte(rel))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// hashAutoresearchExtensionTree hashes all regular non-hidden .ts/.js/.mjs/.json
// files under filepath.Dir(extPath) (following symlinked parent roots cleanly
// while rejecting symlinked module files inside the extension directory) and
// returns both the deterministic tree digest and the per-file SHA-256 map.
func hashAutoresearchExtensionTree(extPath string) (treeSHA string, files map[string]string, err error) {
	fi, err := os.Stat(extPath)
	if err != nil {
		return "", nil, err
	}
	if fi.IsDir() {
		return "", nil, fmt.Errorf("%w: pinned extension_path %s is a directory, want extension entrypoint file", errAutoresearch, extPath)
	}
	walkRoot, err := filepath.EvalSymlinks(filepath.Dir(extPath))
	if err != nil {
		return "", nil, err
	}
	entryBase := filepath.Base(extPath)
	entryPath := filepath.Join(walkRoot, entryBase)
	efi, err := os.Lstat(entryPath)
	if err != nil {
		return "", nil, err
	}
	if efi.Mode()&os.ModeSymlink != 0 || !efi.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%w: extension module %s must be a regular file, not a symlink", errAutoresearch, entryBase)
	}
	files = map[string]string{}
	err = filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if p == walkRoot {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			rel, _ := filepath.Rel(walkRoot, p)
			if isAutoresearchExtensionModuleFile(name) {
				return fmt.Errorf("%w: extension module %s must be a regular file, not a symlink", errAutoresearch, filepath.ToSlash(rel))
			}
			if sfi, serr := os.Stat(p); serr == nil && sfi.IsDir() {
				return fmt.Errorf("%w: extension subdirectory %s must not be a symlink", errAutoresearch, filepath.ToSlash(rel))
			}
			return nil
		}
		if !d.Type().IsRegular() || !isAutoresearchExtensionModuleFile(name) {
			return nil
		}
		rel, rerr := filepath.Rel(walkRoot, p)
		if rerr != nil {
			return rerr
		}
		relPosix := filepath.ToSlash(rel)
		sum, serr := sha256FileHex(p)
		if serr != nil {
			return serr
		}
		files[relPosix] = sum
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	entryRel := filepath.ToSlash(entryBase)
	if _, ok := files[entryRel]; !ok {
		sum, serr := sha256FileHex(entryPath)
		if serr != nil {
			return "", nil, serr
		}
		files[entryRel] = sum
	}
	if len(files) == 0 {
		return "", nil, fmt.Errorf("%w: no extension module files found under %s", errAutoresearch, walkRoot)
	}
	return computeAutoresearchTreeSHA256(files), files, nil
}

// resolveAutoresearchSkillsDir locates a bundled pi-autoresearch skills/
// directory alongside extPath (supporting <pkg>/extensions/pi-autoresearch/index.ts,
// <pkg>/extensions/index.ts, and <pkg>/index.ts layouts). Returns "" when no
// matching bundled skills directory exists.
func resolveAutoresearchSkillsDir(extPath string) string {
	trimmed := strings.TrimSpace(extPath)
	if trimmed == "" {
		return ""
	}
	var startDirs []string
	extDir := filepath.Clean(filepath.Dir(expandHome(trimmed)))
	startDirs = append(startDirs, extDir)
	if realDir, err := filepath.EvalSymlinks(extDir); err == nil {
		realDir = filepath.Clean(realDir)
		if realDir != extDir {
			startDirs = append(startDirs, realDir)
		}
	}
	seenRoots := map[string]bool{}
	for _, start := range startDirs {
		cur := start
		for depth := 0; depth <= 2; depth++ {
			if seenRoots[cur] {
				break
			}
			seenRoots[cur] = true
			skillsDir := filepath.Join(cur, "skills")
			if fi, err := os.Stat(skillsDir); err == nil && fi.IsDir() {
				if hasAutoresearchBundledSkill(skillsDir) || isAutoresearchPackageSkills(cur, skillsDir) {
					return filepath.Clean(skillsDir)
				}
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return ""
}

func hasAutoresearchBundledSkill(skillsDir string) bool {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "autoresearch-") {
			continue
		}
		if fi, err := os.Stat(filepath.Join(skillsDir, entry.Name(), "SKILL.md")); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func isAutoresearchPackageSkills(pkgRoot, skillsDir string) bool {
	raw, err := os.ReadFile(filepath.Join(pkgRoot, "package.json"))
	if err != nil {
		return false
	}
	var pkg struct {
		Name string `json:"name"`
		Pi   struct {
			Skills []string `json:"skills"`
		} `json:"pi"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return false
	}
	declaresSkills := false
	for _, s := range pkg.Pi.Skills {
		cleaned := filepath.Clean(strings.TrimSpace(s))
		if cleaned == "skills" {
			declaresSkills = true
			break
		}
	}
	if !declaresSkills && !strings.Contains(strings.ToLower(pkg.Name), "autoresearch") {
		return false
	}
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if fi, err := os.Stat(filepath.Join(skillsDir, entry.Name(), "SKILL.md")); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

// inspectAutoresearchExtension validates a local extension_path and computes
// its single-file SHA-256, directory-tree SHA-256, per-file hashes, and any
// bundled skills/ directory without checking config pins.
func inspectAutoresearchExtension(raw string) (AutoresearchExtensionInfo, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return AutoresearchExtensionInfo{}, fmt.Errorf("%w: [autoresearch] extension_path is not configured; pin a reviewed local pi-autoresearch index.ts path in config.toml", errAutoresearch)
	}
	if isFloatingExtensionSpec(trimmed) {
		return AutoresearchExtensionInfo{}, fmt.Errorf("%w: [autoresearch] extension_path %q must be a pinned local file path, not a floating specifier", errAutoresearch, trimmed)
	}
	extPath := expandHome(trimmed)
	if !filepath.IsAbs(extPath) {
		return AutoresearchExtensionInfo{}, fmt.Errorf("%w: [autoresearch] extension_path %q must be an absolute local path", errAutoresearch, trimmed)
	}
	fi, err := os.Stat(extPath)
	if err != nil {
		return AutoresearchExtensionInfo{}, fmt.Errorf("%w: pinned extension_path %s: %v", errAutoresearch, extPath, err)
	}
	if fi.IsDir() {
		return AutoresearchExtensionInfo{}, fmt.Errorf("%w: pinned extension_path %s is a directory, want extension entrypoint file", errAutoresearch, extPath)
	}
	actualSHA, err := sha256FileHex(extPath)
	if err != nil {
		return AutoresearchExtensionInfo{}, fmt.Errorf("%w: hash extension_path %s: %v", errAutoresearch, extPath, err)
	}
	treeSHA, files, err := hashAutoresearchExtensionTree(extPath)
	if err != nil {
		return AutoresearchExtensionInfo{}, fmt.Errorf("%w: hash extension tree %s: %v", errAutoresearch, filepath.Dir(extPath), err)
	}
	return AutoresearchExtensionInfo{
		Path:       extPath,
		Dir:        filepath.Dir(extPath),
		SHA256:     actualSHA,
		TreeSHA256: treeSHA,
		Files:      files,
		SkillsDir:  resolveAutoresearchSkillsDir(extPath),
	}, nil
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// resolveAutoresearchExtensionInfo verifies that [autoresearch] extension_path
// is configured, points to a real regular local file, and matches
// extension_sha256 and/or extension_tree_sha256 when pinned.
func (c Config) resolveAutoresearchExtensionInfo() (AutoresearchExtensionInfo, error) {
	info, err := inspectAutoresearchExtension(c.Autoresearch.ExtensionPath)
	if err != nil {
		return AutoresearchExtensionInfo{}, err
	}
	wantSHA := strings.ToLower(strings.TrimSpace(c.Autoresearch.ExtensionSHA256))
	if wantSHA != "" && info.SHA256 != wantSHA {
		return AutoresearchExtensionInfo{}, fmt.Errorf("%w: pinned extension_path %s SHA-256 mismatch (expected %s, got %s; run `quartermaster autoresearch hash %s` to inspect current digests)",
			errAutoresearch, info.Path, shortHash(wantSHA), shortHash(info.SHA256), info.Path)
	}
	wantTreeSHA := strings.ToLower(strings.TrimSpace(c.Autoresearch.ExtensionTreeSHA256))
	if wantTreeSHA != "" && info.TreeSHA256 != wantTreeSHA {
		return AutoresearchExtensionInfo{}, fmt.Errorf("%w: pinned extension tree %s SHA-256 mismatch (expected %s, got %s; run `quartermaster autoresearch hash %s` to inspect current digests)",
			errAutoresearch, info.Dir, shortHash(wantTreeSHA), shortHash(info.TreeSHA256), info.Path)
	}
	return info, nil
}

// resolveAutoresearchExtension verifies that [autoresearch] extension_path is
// configured, points to a real regular local file, and matches extension_sha256
// and extension_tree_sha256 when pinned.
func (c Config) resolveAutoresearchExtension() (extPath string, extSHA string, err error) {
	info, err := c.resolveAutoresearchExtensionInfo()
	if err != nil {
		return "", "", err
	}
	return info.Path, info.SHA256, nil
}

func sha256FileHex(p string) (string, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// AutoresearchManifest is written to <state>/autoresearch/<task>/manifest.json
// (mode 0600 inside a 0700 directory) and passed to Pi via
// QUARTERMASTER_AUTORESEARCH_MANIFEST.
type AutoresearchManifest struct {
	Version             int               `json:"version"`
	Task                string            `json:"bead"` // compat: phase B (#434)
	CreatedAt           time.Time         `json:"created_at"`
	Workdir             string            `json:"workdir"`
	BaseRef             string            `json:"base_ref,omitempty"`
	MaxIterations       int               `json:"max_iterations"`
	SpendUSD            string            `json:"spend_usd,omitempty"`
	ExtensionPath       string            `json:"extension_path,omitempty"`
	ExtensionSHA256     string            `json:"extension_sha256,omitempty"`
	ExtensionTreeSHA256 string            `json:"extension_tree_sha256,omitempty"`
	ExtensionFiles      map[string]string `json:"extension_files,omitempty"`
	HarnessFiles        map[string]string `json:"harness_files"`
	FrozenPaths         []string          `json:"frozen_paths,omitempty"`
	FrozenFileHashes    map[string]string `json:"frozen_file_hashes,omitempty"`
}

func autoresearchStateDir() string { return filepath.Join(stateDir(), "autoresearch") }

func autoresearchManifestPath(id string) (string, error) {
	if !taskName.MatchString(id) {
		return "", fmt.Errorf("%w: invalid task id %q", errAutoresearch, id)
	}
	return filepath.Join(autoresearchStateDir(), id, "manifest.json"), nil
}

func hasAutoresearchManifest(id string) (string, bool) {
	p, err := autoresearchManifestPath(id)
	if err != nil {
		return "", false
	}
	fi, err := os.Lstat(p)
	if err != nil || fi.IsDir() {
		return "", false
	}
	return p, true
}

func loadAutoresearchManifest(id string) (AutoresearchManifest, string, error) {
	p, err := autoresearchManifestPath(id)
	if err != nil {
		return AutoresearchManifest{}, "", err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return AutoresearchManifest{}, p, err
	}
	var m AutoresearchManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return AutoresearchManifest{}, p, fmt.Errorf("%w: parse manifest %s: %v", errAutoresearch, p, err)
	}
	if err := validateAutoresearchManifestStruct(m); err != nil {
		return AutoresearchManifest{}, p, err
	}
	return m, p, nil
}

func saveAutoresearchManifest(m AutoresearchManifest) (string, error) {
	if err := validateAutoresearchManifestStruct(m); err != nil {
		return "", err
	}
	p, err := autoresearchManifestPath(m.Task)
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	if err := writeAtomicPrivate(p, append(b, '\n')); err != nil {
		return "", err
	}
	return p, nil
}

func normalizeSafeRelPath(raw string) (string, error) {
	s := filepath.ToSlash(strings.TrimSpace(raw))
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	if s == "" || strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("empty or NUL path %q", raw)
	}
	if strings.HasPrefix(s, "/") || filepath.IsAbs(raw) || s == "." || s == ".." {
		return "", fmt.Errorf("path %q must be repository-relative", raw)
	}
	trimmed := strings.TrimRight(s, "/")
	if trimmed == "" {
		return "", fmt.Errorf("path %q has no segments", raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("unsafe path segment in %q", raw)
		}
	}
	if strings.HasSuffix(s, "/") {
		return trimmed + "/", nil
	}
	return trimmed, nil
}

func validateAutoresearchManifestStruct(m AutoresearchManifest) error {
	if m.Version != autoresearchManifestVersion {
		return fmt.Errorf("%w: unsupported manifest version %d", errAutoresearch, m.Version)
	}
	if !taskName.MatchString(m.Task) {
		return fmt.Errorf("%w: invalid manifest task id %q", errAutoresearch, m.Task)
	}
	if strings.TrimSpace(m.Workdir) == "" {
		return fmt.Errorf("%w: manifest workdir is required", errAutoresearch)
	}
	if m.MaxIterations <= 0 {
		return fmt.Errorf("%w: manifest max_iterations must be positive", errAutoresearch)
	}
	if len(m.HarnessFiles) == 0 {
		return fmt.Errorf("%w: manifest harness_files is empty", errAutoresearch)
	}
	for _, req := range []string{".auto/measure.sh", ".auto/config.json"} {
		if _, ok := m.HarnessFiles[req]; !ok {
			return fmt.Errorf("%w: manifest missing required harness digest %s", errAutoresearch, req)
		}
	}
	for rel, digest := range m.HarnessFiles {
		if _, err := normalizeSafeRelPath(rel); err != nil {
			return fmt.Errorf("%w: manifest harness path %q: %v", errAutoresearch, rel, err)
		}
		if !autoresearchSHA256RE.MatchString(digest) {
			return fmt.Errorf("%w: manifest invalid SHA-256 for %s", errAutoresearch, rel)
		}
	}
	for rel, digest := range m.FrozenFileHashes {
		if _, err := normalizeSafeRelPath(rel); err != nil {
			return fmt.Errorf("%w: manifest frozen hash path %q: %v", errAutoresearch, rel, err)
		}
		if !autoresearchSHA256RE.MatchString(digest) {
			return fmt.Errorf("%w: manifest invalid SHA-256 for frozen file %s", errAutoresearch, rel)
		}
	}
	if m.ExtensionSHA256 != "" && !autoresearchSHA256RE.MatchString(m.ExtensionSHA256) {
		return fmt.Errorf("%w: manifest invalid extension_sha256", errAutoresearch)
	}
	if m.ExtensionTreeSHA256 != "" && !autoresearchSHA256RE.MatchString(m.ExtensionTreeSHA256) {
		return fmt.Errorf("%w: manifest invalid extension_tree_sha256", errAutoresearch)
	}
	for rel, digest := range m.ExtensionFiles {
		norm, err := normalizeSafeRelPath(rel)
		if err != nil || strings.HasSuffix(norm, "/") {
			return fmt.Errorf("%w: manifest extension_files path %q: invalid relative file path", errAutoresearch, rel)
		}
		if !autoresearchSHA256RE.MatchString(digest) {
			return fmt.Errorf("%w: manifest invalid SHA-256 for extension file %s", errAutoresearch, rel)
		}
	}
	return nil
}

func readAutoConfigMaxIterations(configPath string) (int, bool, error) {
	b, err := os.ReadFile(configPath)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return 0, false, fmt.Errorf("parse %s: %w", configPath, err)
	}
	v, ok := raw["maxIterations"]
	if !ok || v == nil {
		return 0, false, nil
	}
	f, ok := v.(float64)
	if !ok || f != float64(int(f)) {
		return 0, true, fmt.Errorf("%s: maxIterations must be an integer", configPath)
	}
	return int(f), true, nil
}

func findHarnessConfigPath(harnessDir, workdir string) string {
	if strings.TrimSpace(harnessDir) != "" {
		hd := expandHome(strings.TrimSpace(harnessDir))
		for _, candidate := range []string{filepath.Join(hd, ".auto", "config.json"), filepath.Join(hd, "config.json")} {
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}
	if strings.TrimSpace(workdir) != "" {
		candidate := filepath.Join(workdir, ".auto", "config.json")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

// resolveAutoresearchMaxIterations resolves and bounds maxIterations for a
// campaign, failing closed when missing/non-positive or exceeding cap.
func (c Config) resolveAutoresearchMaxIterations(explicit int, harnessDir, workdir string) (int, error) {
	if c.Autoresearch.MaxIterationsCap < 0 {
		return 0, fmt.Errorf("%w: invalid max_iterations_cap %d", errAutoresearch, c.Autoresearch.MaxIterationsCap)
	}
	capVal := c.Autoresearch.effectiveMaxIterationsCap()
	if explicit < 0 {
		return 0, fmt.Errorf("%w: --max-iterations %d must be positive", errAutoresearch, explicit)
	}
	if explicit > capVal {
		return 0, fmt.Errorf("%w: --max-iterations %d exceeds [autoresearch] max_iterations_cap %d", errAutoresearch, explicit, capVal)
	}
	if explicit > 0 {
		return explicit, nil
	}
	if cfgPath := findHarnessConfigPath(harnessDir, workdir); cfgPath != "" {
		n, present, err := readAutoConfigMaxIterations(cfgPath)
		if err != nil {
			return 0, fmt.Errorf("%w: %v", errAutoresearch, err)
		}
		if present {
			if n <= 0 {
				return 0, fmt.Errorf("%w: %s maxIterations (%d) must be positive (class %d unbounded spend)", errAutoresearch, cfgPath, n, classSpendUnknown)
			}
			if n > capVal {
				return 0, fmt.Errorf("%w: %s maxIterations (%d) exceeds max_iterations_cap (%d)", errAutoresearch, cfgPath, n, capVal)
			}
			return n, nil
		}
	}
	if c.Autoresearch.DefaultMaxIterations > 0 {
		if c.Autoresearch.DefaultMaxIterations > capVal {
			return 0, fmt.Errorf("%w: [autoresearch] default_max_iterations (%d) exceeds max_iterations_cap (%d)", errAutoresearch, c.Autoresearch.DefaultMaxIterations, capVal)
		}
		return c.Autoresearch.DefaultMaxIterations, nil
	}
	return 0, fmt.Errorf("%w: role:autoresearch requires a positive maxIterations bound (--max-iterations N, .auto/config.json maxIterations, or [autoresearch] default_max_iterations); unbounded campaigns fail closed (class %d)", errAutoresearch, classSpendUnknown)
}

func freshAutoresearchSpendCheck(recs []journalRecord, taskID string, since time.Time) (string, bool) {
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		if r.Kind != journalCheck || r.Task != taskID || r.Action != "spend" || !r.Pass {
			continue
		}
		if strings.TrimSpace(r.Amount) == "" || r.At.Before(since) {
			continue
		}
		return strings.TrimSpace(r.Amount), true
	}
	return "", false
}

// enforceAutoresearchDispatch enforces both mandatory spend-dial gating
// (--action spend --amount <USD>) and dispatch autonomy class + hourly budget
// for role:autoresearch tasks. Missing spend bounds fail closed as class 7.
func (c Config) enforceAutoresearchDispatch(b Task, spendFlag, by string) (prefix string, spendUSD string, err error) {
	now := time.Now()
	spendUSD = strings.TrimSpace(spendFlag)
	fromJournal := false
	if spendUSD == "" {
		spendUSD = strings.TrimSpace(c.Autoresearch.DefaultSpendUSD)
	}
	if spendUSD == "" {
		recs, rerr := readJournal(now.Add(-autoresearchSpendCheckMaxAge))
		if rerr != nil {
			return "", "", fmt.Errorf("%w: cannot read autonomy journal for spend check: %v", errAutoresearch, rerr)
		}
		if amt, ok := freshAutoresearchSpendCheck(recs, b.ID, now.Add(-autoresearchSpendCheckMaxAge)); ok {
			spendUSD = amt
			fromJournal = true
		}
	}
	if spendUSD == "" {
		return "", "", fmt.Errorf("%w: role:autoresearch requires a spend-dial bound (--spend <USD>, [autoresearch] default_spend_usd, or a passing `quartermaster autonomy check %s --action spend --amount <USD>`); unbounded spend is class %d", errNotAutonomous, b.ID, classSpendUnknown)
	}
	spendCls, err := spendClass(spendUSD)
	if err != nil {
		return "", "", fmt.Errorf("autoresearch spend: %w", err)
	}
	cls := max(dispatchClass(b), spendCls)
	if c.isOperator(by) {
		return "", spendUSD, nil
	}
	what := fmt.Sprintf("autoresearch dispatch (spend %s)", spendUSD)
	prefix, _, err = c.enforceAtClass(b, "dispatch", what, cls, by)
	if err != nil {
		return "", spendUSD, err
	}
	if !fromJournal {
		_ = appendJournal(journalRecord{
			At:     now,
			Kind:   journalCheck,
			Task:   b.ID,
			Class:  spendCls,
			Action: "spend",
			Amount: spendUSD,
			Pass:   true,
			Text:   "by " + by,
		})
	}
	return prefix, spendUSD, nil
}

// effectiveTaskForAutoresearchLocks returns b augmented with lock:bench-cpu
// when role is autoresearch and [autoresearch] require_bench_lock is enabled.
func effectiveTaskForAutoresearchLocks(cfg Config, b Task, role EffectiveRole) Task {
	if role.Name != roleAutoresearch || !cfg.Autoresearch.requireBenchLock() {
		return b
	}
	if b.HasLabel(defaultBenchLockLabel) {
		return b
	}
	copyB := b
	copyB.Labels = append(slices.Clone(b.Labels), defaultBenchLockLabel)
	return copyB
}

// validateHarnessDirPreflight verifies that an explicit --harness-dir exists
// and contains a readable measure.sh before creating worktrees or claiming.
func validateHarnessDirPreflight(harnessDir string) error {
	if strings.TrimSpace(harnessDir) == "" {
		return nil
	}
	hd := expandHome(strings.TrimSpace(harnessDir))
	fi, err := os.Stat(hd)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("%w: --harness-dir %s is not a readable directory", errAutoresearch, hd)
	}
	if _, err := findHarnessSourceFile(hd, "measure.sh"); err != nil {
		return fmt.Errorf("%w: --harness-dir %s missing measure.sh (expected .auto/measure.sh or measure.sh)", errAutoresearch, hd)
	}
	return nil
}

func findHarnessSourceFile(harnessDir, relUnderAuto string) (string, error) {
	for _, candidate := range []string{
		filepath.Join(harnessDir, ".auto", filepath.FromSlash(relUnderAuto)),
		filepath.Join(harnessDir, filepath.FromSlash(relUnderAuto)),
	} {
		fi, err := os.Stat(candidate)
		if err == nil && !fi.IsDir() {
			return candidate, nil
		}
	}
	return "", fs.ErrNotExist
}

func copyRegularFile(src, dst string, mode os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := writeAtomicMode(dst, data, mode); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

// AutoresearchPrepareOpts configures manifest preparation for one campaign.
type AutoresearchPrepareOpts struct {
	Task                 string
	Workdir              string
	HarnessDir           string
	BaseRef              string
	MaxIterations        int
	SpendUSD             string
	ExtensionPath        string
	ExtensionSHA256      string
	ExtensionTreeSHA256  string
	ExtensionFiles       map[string]string
	FrozenPaths          []string
	SkipDefaultAfterHook bool
}

// prepareAutoresearchCampaign stages pinned .auto/ harness files into workdir
// (when HarnessDir is set), installs the default .auto/hooks/after.sh if absent,
// writes bounded maxIterations into .auto/config.json, hashes harness and frozen
// files, and atomically persists <state>/autoresearch/<task>/manifest.json (0600).
func prepareAutoresearchCampaign(cfg Config, opts AutoresearchPrepareOpts) (AutoresearchManifest, string, error) {
	if !taskName.MatchString(opts.Task) {
		return AutoresearchManifest{}, "", fmt.Errorf("%w: invalid task id %q", errAutoresearch, opts.Task)
	}
	workdir := strings.TrimSpace(opts.Workdir)
	if workdir == "" {
		return AutoresearchManifest{}, "", fmt.Errorf("%w: workdir is required", errAutoresearch)
	}
	absWorkdir, err := filepath.Abs(expandHome(workdir))
	if err != nil {
		return AutoresearchManifest{}, "", err
	}
	fi, err := os.Stat(absWorkdir)
	if err != nil || !fi.IsDir() {
		return AutoresearchManifest{}, "", fmt.Errorf("%w: workdir %s does not exist as a directory", errAutoresearch, absWorkdir)
	}

	harnessDir := strings.TrimSpace(opts.HarnessDir)
	if harnessDir != "" {
		harnessDir = expandHome(harnessDir)
		if err := validateHarnessDirPreflight(harnessDir); err != nil {
			return AutoresearchManifest{}, "", err
		}
	}

	maxIter, err := cfg.resolveAutoresearchMaxIterations(opts.MaxIterations, harnessDir, absWorkdir)
	if err != nil {
		return AutoresearchManifest{}, "", err
	}

	autoDir := filepath.Join(absWorkdir, ".auto")
	if harnessDir != "" {
		if err := os.MkdirAll(autoDir, 0o755); err != nil {
			return AutoresearchManifest{}, "", err
		}
		for _, spec := range []struct {
			rel      string
			mode     os.FileMode
			required bool
		}{
			{"measure.sh", 0o755, true},
			{"checks.sh", 0o755, false},
			{"config.json", 0o644, false},
			{"prompt.md", 0o644, false},
			{"ideas.md", 0o644, false},
			{"hooks/after.sh", 0o755, false},
			{"hooks/before.sh", 0o755, false},
		} {
			src, serr := findHarnessSourceFile(harnessDir, spec.rel)
			if serr != nil {
				if spec.required {
					return AutoresearchManifest{}, "", fmt.Errorf("%w: harness missing %s", errAutoresearch, spec.rel)
				}
				continue
			}
			dst := filepath.Join(autoDir, filepath.FromSlash(spec.rel))
			if err := copyRegularFile(src, dst, spec.mode); err != nil {
				return AutoresearchManifest{}, "", fmt.Errorf("%w: copy %s: %v", errAutoresearch, spec.rel, err)
			}
		}
	}

	measurePath := filepath.Join(autoDir, "measure.sh")
	if mfi, merr := os.Lstat(measurePath); merr != nil || mfi.IsDir() || mfi.Mode()&os.ModeSymlink != 0 {
		return AutoresearchManifest{}, "", fmt.Errorf("%w: missing regular harness script .auto/measure.sh in %s (pass --harness-dir or pre-stage .auto/measure.sh)", errAutoresearch, absWorkdir)
	}

	// Install reusable default .auto/hooks/after.sh unless already provided or skipped.
	afterHookPath := filepath.Join(autoDir, "hooks", "after.sh")
	if !opts.SkipDefaultAfterHook {
		if _, statErr := os.Stat(afterHookPath); errors.Is(statErr, fs.ErrNotExist) {
			if err := os.MkdirAll(filepath.Dir(afterHookPath), 0o755); err != nil {
				return AutoresearchManifest{}, "", err
			}
			if err := writeAtomicMode(afterHookPath, piAutoresearchAfterHook, 0o755); err != nil {
				return AutoresearchManifest{}, "", fmt.Errorf("%w: install default .auto/hooks/after.sh: %v", errAutoresearch, err)
			}
			if err := os.Chmod(afterHookPath, 0o755); err != nil {
				return AutoresearchManifest{}, "", err
			}
		}
	}

	// Read/normalize .auto/config.json and enforce maxIterations + workingDir safety.
	configPath := filepath.Join(autoDir, "config.json")
	cfgObj := map[string]any{}
	if rawCfg, rerr := os.ReadFile(configPath); rerr == nil {
		if err := json.Unmarshal(rawCfg, &cfgObj); err != nil {
			return AutoresearchManifest{}, "", fmt.Errorf("%w: parse .auto/config.json: %v", errAutoresearch, err)
		}
	} else if !errors.Is(rerr, fs.ErrNotExist) {
		return AutoresearchManifest{}, "", rerr
	}
	if wdVal, ok := cfgObj["workingDir"].(string); ok && strings.TrimSpace(wdVal) != "" {
		resolvedWD := filepath.Clean(filepath.Join(absWorkdir, wdVal))
		if filepath.IsAbs(wdVal) {
			resolvedWD = filepath.Clean(wdVal)
		}
		if rel, rerr := filepath.Rel(absWorkdir, resolvedWD); rerr != nil || strings.HasPrefix(rel, "..") {
			return AutoresearchManifest{}, "", fmt.Errorf("%w: .auto/config.json workingDir %q escapes workdir", errAutoresearch, wdVal)
		}
	}
	cfgObj["maxIterations"] = maxIter
	if _, hasCompact := cfgObj["compactAtPercent"]; !hasCompact {
		if _, hasTokens := cfgObj["compactAtTokens"]; !hasTokens {
			cfgObj["compactAtPercent"] = 70
		}
	}

	// Collect frozen_paths from explicit flags + .auto/config.json.
	var rawFrozen []string
	rawFrozen = append(rawFrozen, opts.FrozenPaths...)
	for _, key := range []string{"frozen_paths", "frozenPaths"} {
		if arr, ok := cfgObj[key].([]any); ok {
			for _, item := range arr {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					rawFrozen = append(rawFrozen, s)
				}
			}
		}
	}
	var frozenPaths []string
	seenFrozen := map[string]bool{}
	for _, raw := range rawFrozen {
		norm, nerr := normalizeSafeRelPath(raw)
		if nerr != nil {
			return AutoresearchManifest{}, "", fmt.Errorf("%w: frozen path %q: %v", errAutoresearch, raw, nerr)
		}
		if !seenFrozen[norm] {
			seenFrozen[norm] = true
			frozenPaths = append(frozenPaths, norm)
		}
	}
	sort.Strings(frozenPaths)

	cfgBytes, err := json.MarshalIndent(cfgObj, "", "  ")
	if err != nil {
		return AutoresearchManifest{}, "", err
	}
	if err := writeAtomicMode(configPath, append(cfgBytes, '\n'), 0o644); err != nil {
		return AutoresearchManifest{}, "", fmt.Errorf("%w: write .auto/config.json: %v", errAutoresearch, err)
	}

	// Hash all present harness files (required: measure.sh + config.json).
	harnessFiles := map[string]string{}
	for _, rel := range []string{
		".auto/measure.sh",
		".auto/checks.sh",
		".auto/config.json",
		".auto/hooks/after.sh",
		".auto/hooks/before.sh",
	} {
		full := filepath.Join(absWorkdir, filepath.FromSlash(rel))
		lfi, lerr := os.Lstat(full)
		if errors.Is(lerr, fs.ErrNotExist) {
			continue
		}
		if lerr != nil {
			return AutoresearchManifest{}, "", fmt.Errorf("%w: stat %s: %v", errAutoresearch, rel, lerr)
		}
		if lfi.IsDir() || lfi.Mode()&os.ModeSymlink != 0 {
			return AutoresearchManifest{}, "", fmt.Errorf("%w: harness entry %s must be a regular file, not a symlink or directory", errAutoresearch, rel)
		}
		sum, serr := sha256FileHex(full)
		if serr != nil {
			return AutoresearchManifest{}, "", fmt.Errorf("%w: hash %s: %v", errAutoresearch, rel, serr)
		}
		harnessFiles[rel] = sum
	}

	// Hash concrete existing frozen files (and regular files under frozen directories)
	// so out-of-band modifications via bash are also caught before run_experiment.
	frozenHashes := map[string]string{}
	for _, pat := range frozenPaths {
		if strings.ContainsAny(pat, "*?") {
			continue
		}
		trimmed := strings.TrimRight(pat, "/")
		full := filepath.Join(absWorkdir, filepath.FromSlash(trimmed))
		lfi, lerr := os.Lstat(full)
		if lerr != nil {
			continue
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return AutoresearchManifest{}, "", fmt.Errorf("%w: frozen path %s must not be a symlink", errAutoresearch, pat)
		}
		if !lfi.IsDir() {
			sum, serr := sha256FileHex(full)
			if serr != nil {
				return AutoresearchManifest{}, "", fmt.Errorf("%w: hash frozen file %s: %v", errAutoresearch, trimmed, serr)
			}
			frozenHashes[trimmed] = sum
			continue
		}
		err := filepath.WalkDir(full, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			rel, rerr := filepath.Rel(absWorkdir, p)
			if rerr != nil {
				return rerr
			}
			relPosix := filepath.ToSlash(rel)
			sum, serr := sha256FileHex(p)
			if serr != nil {
				return serr
			}
			frozenHashes[relPosix] = sum
			return nil
		})
		if err != nil {
			return AutoresearchManifest{}, "", fmt.Errorf("%w: hash frozen dir %s: %v", errAutoresearch, pat, err)
		}
	}

	baseRef := strings.TrimSpace(opts.BaseRef)
	if baseRef == "" {
		baseRef = strings.TrimSpace(cfg.BaseBranch)
	}
	if baseRef == "" {
		baseRef = "main"
	}

	extPath := strings.TrimSpace(opts.ExtensionPath)
	extSHA := strings.ToLower(strings.TrimSpace(opts.ExtensionSHA256))
	extTreeSHA := strings.ToLower(strings.TrimSpace(opts.ExtensionTreeSHA256))
	var extFiles map[string]string
	if len(opts.ExtensionFiles) > 0 {
		extFiles = make(map[string]string, len(opts.ExtensionFiles))
		for k, v := range opts.ExtensionFiles {
			extFiles[k] = strings.ToLower(strings.TrimSpace(v))
		}
	}
	if extPath != "" {
		extPath = expandHome(extPath)
		if extSHA == "" {
			computedSHA, serr := sha256FileHex(extPath)
			if serr != nil {
				return AutoresearchManifest{}, "", fmt.Errorf("%w: hash extension_path %s: %v", errAutoresearch, extPath, serr)
			}
			extSHA = computedSHA
		}
		if extTreeSHA == "" || len(extFiles) == 0 {
			computedTreeSHA, computedFiles, terr := hashAutoresearchExtensionTree(extPath)
			if terr != nil {
				return AutoresearchManifest{}, "", fmt.Errorf("%w: hash extension tree %s: %v", errAutoresearch, filepath.Dir(extPath), terr)
			}
			if extTreeSHA != "" && computedTreeSHA != extTreeSHA {
				return AutoresearchManifest{}, "", fmt.Errorf("%w: pinned extension tree %s SHA-256 mismatch (expected %s, got %s)", errAutoresearch, filepath.Dir(extPath), shortHash(extTreeSHA), shortHash(computedTreeSHA))
			}
			extTreeSHA = computedTreeSHA
			extFiles = computedFiles
		}
	}

	m := AutoresearchManifest{
		Version:             autoresearchManifestVersion,
		Task:                opts.Task,
		CreatedAt:           time.Now().UTC(),
		Workdir:             absWorkdir,
		BaseRef:             baseRef,
		MaxIterations:       maxIter,
		SpendUSD:            strings.TrimSpace(opts.SpendUSD),
		ExtensionPath:       extPath,
		ExtensionSHA256:     extSHA,
		ExtensionTreeSHA256: extTreeSHA,
		ExtensionFiles:      extFiles,
		HarnessFiles:        harnessFiles,
		FrozenPaths:         frozenPaths,
	}
	if len(frozenHashes) > 0 {
		m.FrozenFileHashes = frozenHashes
	}
	manifestPath, err := saveAutoresearchManifest(m)
	if err != nil {
		return AutoresearchManifest{}, "", err
	}
	return m, manifestPath, nil
}

// verifyAutoresearchManifest re-verifies every harness file, frozen file, and
// pinned extension SHA-256 against disk.
func verifyAutoresearchManifest(m AutoresearchManifest) error {
	if err := validateAutoresearchManifestStruct(m); err != nil {
		return err
	}
	verifyMap := func(label string, files map[string]string) error {
		for _, rel := range slices.Sorted(mapsKeys(files)) {
			want := strings.ToLower(files[rel])
			full := filepath.Join(m.Workdir, filepath.FromSlash(rel))
			lfi, err := os.Lstat(full)
			if err != nil {
				return fmt.Errorf("%w: %s %s missing or unreadable: %v", errAutoresearch, label, rel, err)
			}
			if lfi.IsDir() || lfi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: %s %s must be a regular file, not a symlink or directory", errAutoresearch, label, rel)
			}
			got, err := sha256FileHex(full)
			if err != nil {
				return fmt.Errorf("%w: hash %s %s: %v", errAutoresearch, label, rel, err)
			}
			if got != want {
				return fmt.Errorf("%w: %s %s SHA-256 mismatch (expected %s, got %s)", errAutoresearch, label, rel, shortHash(want), shortHash(got))
			}
		}
		return nil
	}
	if err := verifyMap("harness file", m.HarnessFiles); err != nil {
		return err
	}
	if err := verifyMap("frozen file", m.FrozenFileHashes); err != nil {
		return err
	}
	if m.ExtensionPath != "" {
		if m.ExtensionSHA256 != "" {
			got, err := sha256FileHex(m.ExtensionPath)
			if err != nil {
				return fmt.Errorf("%w: pinned extension %s: %v", errAutoresearch, m.ExtensionPath, err)
			}
			if got != strings.ToLower(m.ExtensionSHA256) {
				return fmt.Errorf("%w: pinned extension %s SHA-256 mismatch (expected %s, got %s)", errAutoresearch, m.ExtensionPath, shortHash(m.ExtensionSHA256), shortHash(got))
			}
		}
		if len(m.ExtensionFiles) > 0 {
			extRoot, err := filepath.EvalSymlinks(filepath.Dir(m.ExtensionPath))
			if err != nil {
				return fmt.Errorf("%w: pinned extension dir %s: %v", errAutoresearch, filepath.Dir(m.ExtensionPath), err)
			}
			for _, rel := range slices.Sorted(mapsKeys(m.ExtensionFiles)) {
				want := strings.ToLower(m.ExtensionFiles[rel])
				full := filepath.Join(extRoot, filepath.FromSlash(rel))
				lfi, err := os.Lstat(full)
				if err != nil {
					return fmt.Errorf("%w: extension file %s missing or unreadable: %v", errAutoresearch, rel, err)
				}
				if lfi.IsDir() || lfi.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("%w: extension file %s must be a regular file, not a symlink or directory", errAutoresearch, rel)
				}
				got, err := sha256FileHex(full)
				if err != nil {
					return fmt.Errorf("%w: hash extension file %s: %v", errAutoresearch, rel, err)
				}
				if got != want {
					return fmt.Errorf("%w: extension file %s SHA-256 mismatch (expected %s, got %s)", errAutoresearch, rel, shortHash(want), shortHash(got))
				}
			}
		}
		if m.ExtensionTreeSHA256 != "" {
			gotTree, _, err := hashAutoresearchExtensionTree(m.ExtensionPath)
			if err != nil {
				return fmt.Errorf("%w: pinned extension tree %s: %v", errAutoresearch, filepath.Dir(m.ExtensionPath), err)
			}
			wantTree := strings.ToLower(m.ExtensionTreeSHA256)
			if gotTree != wantTree {
				return fmt.Errorf("%w: pinned extension tree %s SHA-256 mismatch (expected %s, got %s; run `quartermaster autoresearch hash %s` to inspect current digests)",
					errAutoresearch, filepath.Dir(m.ExtensionPath), shortHash(wantTree), shortHash(gotTree), m.ExtensionPath)
			}
		}
	}
	return nil
}

func mapsKeys[M ~map[string]V, V any](m M) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

var legacyAutoresearchArtifactSegments = map[string]bool{
	"autoresearch.jsonl":       true,
	"autoresearch.md":          true,
	"autoresearch.sh":          true,
	"autoresearch.checks.sh":   true,
	"autoresearch.ideas.md":    true,
	"autoresearch.config.json": true,
	"autoresearch.prompt.md":   true,
	"autoresearch.log":         true,
	"autoresearch.lock":        true,
	"autoresearch.hooks":       true,
}

// isAutoresearchArtifactPath reports whether rel refers to any .auto/ session
// file or legacy flat pi-autoresearch campaign artifact.
func isAutoresearchArtifactPath(rel string) bool {
	s := strings.ReplaceAll(filepath.ToSlash(strings.TrimSpace(rel)), "\\", "/")
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.TrimLeft(s, "/")
	if s == "" {
		return false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".auto" || legacyAutoresearchArtifactSegments[seg] {
			return true
		}
	}
	return false
}

// findAutoresearchArtifacts filters paths to a sorted, deduplicated list of
// .auto/ and autoresearch.* session artifacts.
func findAutoresearchArtifacts(files []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range files {
		norm := filepath.ToSlash(strings.TrimSpace(f))
		for strings.HasPrefix(norm, "./") {
			norm = strings.TrimPrefix(norm, "./")
		}
		if norm == "" || seen[norm] || !isAutoresearchArtifactPath(norm) {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	sort.Strings(out)
	return out
}

// checkAutoresearchCleanDir inspects dir's branch diff against baseBranch, its
// HEAD tree, and its staged index, failing closed if git cannot be inspected or
// if any .auto/ or autoresearch.* artifact remains.
func checkAutoresearchCleanDir(dir, baseBranch string) ([]string, error) {
	return checkAutoresearchCleanRef(dir, baseBranch, "HEAD", true)
}

func gitNullPathList(dir string, args ...string) ([]string, bool) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return nil, false
	}
	return parseGitNullPaths(out), true
}

func gitTrackedPathSet(dir, ref string) map[string]bool {
	paths, ok := gitNullPathList(dir, "ls-tree", "-r", "--full-tree", "--name-only", "-z", ref)
	if !ok {
		return nil
	}
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		set[p] = true
	}
	return set
}

func checkAutoresearchCleanRef(dir, baseBranch, headRef string, includeStaged bool) ([]string, error) {
	return checkAutoresearchCleanRefWithBase(dir, baseBranch, headRef, includeStaged, true)
}

// checkAutoresearchCleanSince checks headRef for artifacts added or modified
// after since. It diffs against the last first-parent commit of headRef made at
// or before since, so files the repository tracked before the campaign began
// (such as this repository's own prompts/briefs/autoresearch.md) are not
// flagged. With a zero since, or no commit that old, it scans headRef's whole
// tree and fails closed on any artifact-named path.
func checkAutoresearchCleanSince(dir, headRef string, since time.Time) ([]string, error) {
	if !since.IsZero() {
		if base := gitFirstParentAtOrBefore(dir, headRef, since); base != "" {
			return checkAutoresearchCleanRefWithBase(dir, base, headRef, false, true)
		}
	}
	return checkAutoresearchCleanRefWithBase(dir, "", headRef, false, false)
}

// gitFirstParentAtOrBefore returns the newest commit on ref's first-parent
// history whose committer date is at or before t, or "" if there is none.
func gitFirstParentAtOrBefore(dir, ref string, t time.Time) string {
	if strings.TrimSpace(ref) == "" {
		ref = "HEAD"
	}
	out, err := exec.Command("git", "-C", dir, "rev-list", "-1", "--first-parent",
		"--before="+t.UTC().Format(time.RFC3339), ref, "--").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func checkAutoresearchCleanRefWithBase(dir, baseBranch, headRef string, includeStaged, useBaseRef bool) ([]string, error) {
	dir = strings.TrimSpace(expandHome(dir))
	if dir == "" {
		return nil, fmt.Errorf("%w: empty git directory for clean-diff check", errAutoresearch)
	}
	if strings.TrimSpace(headRef) == "" {
		headRef = "HEAD"
	}
	var all []string
	checkedAny := false

	var baseTracked map[string]bool
	if useBaseRef {
		if baseRef := resolveGitBaseRef(dir, baseBranch); baseRef != "" {
			if paths, ok := gitNullPathList(dir, "diff", "--no-renames", "--name-only", "-z", baseRef+"..."+headRef); ok {
				checkedAny = true
				all = append(all, paths...)
				baseTracked = gitTrackedPathSet(dir, baseRef)
			}
		}
	}
	if paths, ok := gitNullPathList(dir, "ls-tree", "-r", "--full-tree", "--name-only", "-z", headRef); ok {
		checkedAny = true
		for _, p := range paths {
			if !baseTracked[p] {
				all = append(all, p)
			}
		}
	}
	if includeStaged {
		if paths, ok := gitNullPathList(dir, "diff", "--cached", "--no-renames", "--name-only", "-z"); ok {
			checkedAny = true
			all = append(all, paths...)
		}
	}
	if !checkedAny {
		return nil, fmt.Errorf("%w: could not inspect git diff/tree in %s (ref %s)", errAutoresearch, dir, headRef)
	}
	leaks := findAutoresearchArtifacts(all)
	if len(leaks) > 0 {
		return leaks, fmt.Errorf("%w: unfinalized autoresearch artifacts remain in branch diff/tree (%s); strip .auto/ and autoresearch.* before PR handoff or close",
			errAutoresearch, strings.Join(leaks, ", "))
	}
	return nil, nil
}

// isAutoresearchTask reports whether task b belongs to an autoresearch campaign
// (by role:autoresearch label, autoresearch:running label, or manifest presence).
func isAutoresearchTask(cfg Config, b Task) bool {
	if b.HasLabel(autoresearchRunningLabel) || b.HasLabel(roleLabel+roleAutoresearch) {
		return true
	}
	if _, ok := hasAutoresearchManifest(b.ID); ok {
		return true
	}
	if role, err := cfg.resolveRoleForTask(b, ""); err == nil && role.Name == roleAutoresearch {
		return true
	}
	return false
}

// checkTaskAutoresearchClean verifies that an autoresearch task has zero .auto/
// or autoresearch.* artifacts remaining in its branch diff or HEAD tree before
// closing. Non-autoresearch tasks pass immediately.
func checkTaskAutoresearchClean(cfg Config, b Task) error {
	if !isAutoresearchTask(cfg, b) {
		return nil
	}
	baseBranch := cfg.BaseBranch
	// The campaign starts at prepare (the manifest's creation), or failing that
	// at the task's creation; its work reaches the base branch only after.
	campaignStart := b.CreatedAt
	if m, _, err := loadAutoresearchManifest(b.ID); err == nil {
		if !m.CreatedAt.IsZero() {
			campaignStart = m.CreatedAt
		}
		if m.BaseRef != "" {
			baseBranch = m.BaseRef
		}
		if fi, serr := os.Stat(m.Workdir); serr == nil && fi.IsDir() {
			_, cerr := checkAutoresearchCleanDir(m.Workdir, baseBranch)
			return cerr
		}
	}
	repo := strings.TrimSpace(expandHome(cfg.repoFor(b)))
	if repo == "" {
		return fmt.Errorf("%w: cannot verify clean finalized diff for %s (no workdir or repository configured)", errAutoresearch, b.ID)
	}
	// Check candidate branch refs in repo (task branch or PR head branch).
	candidates := []string{branchFor(cfg.BranchPrefix, b)}
	if pr, ok := loadState().PRs[b.ID]; ok && pr.Head != "" && !slices.Contains(candidates, pr.Head) {
		candidates = append(candidates, pr.Head)
	}
	for _, ref := range candidates {
		if gitRefExists(repo, ref) {
			_, cerr := checkAutoresearchCleanRef(repo, baseBranch, ref, false)
			return cerr
		}
	}
	// If the worktree/branch was already merged and deleted, check what the
	// repo's HEAD gained since the campaign began, so an accidental merge of
	// .auto/ still fails closed but files tracked before it do not.
	if gitRefExists(repo, "HEAD") {
		_, cerr := checkAutoresearchCleanSince(repo, "HEAD", campaignStart)
		return cerr
	}
	return fmt.Errorf("%w: cannot verify clean finalized diff for %s in %s", errAutoresearch, b.ID, repo)
}

// isAutoresearchShimContext reports whether the current `quartermaster run`
// invocation is running inside an autoresearch worker context.
func isAutoresearchShimContext(getenv func(string) string) bool {
	if strings.TrimSpace(getenv("QUARTERMASTER_ROLE")) == roleAutoresearch {
		return true
	}
	if strings.TrimSpace(getenv("QUARTERMASTER_AUTORESEARCH_MANIFEST")) != "" {
		return true
	}
	if id := strings.TrimSpace(getenv(compatEnvTask)); id != "" {
		if _, ok := hasAutoresearchManifest(id); ok {
			return true
		}
	}
	return false
}

// checkAutoresearchPRCreateShim enforces clean .auto/-free branch diffs before
// `gh pr create` passes through the gh shim.
func checkAutoresearchPRCreateShim(dir string, getenv func(string) string) error {
	if !isAutoresearchShimContext(getenv) {
		return nil
	}
	baseBranch := "main"
	if mp := strings.TrimSpace(getenv("QUARTERMASTER_AUTORESEARCH_MANIFEST")); mp != "" {
		if b, err := os.ReadFile(mp); err == nil {
			var m AutoresearchManifest
			if json.Unmarshal(b, &m) == nil && strings.TrimSpace(m.BaseRef) != "" {
				baseBranch = m.BaseRef
			}
		}
	}
	_, err := checkAutoresearchCleanDir(dir, baseBranch)
	return err
}

const autoresearchUsage = `usage:
  quartermaster autoresearch prepare <task> --workdir <dir> [--harness-dir <dir>] [--max-iterations N] [--spend USD] [--freeze PATH]... [--base REF] [--json]
  quartermaster autoresearch verify <task> [--json]
  quartermaster autoresearch check-clean <dir> [--base REF] [--json]
  quartermaster autoresearch status <task> [--json]
  quartermaster autoresearch hash [<extension-path>] [--json]`

func autoresearchCmd(cfg Config, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(autoresearchUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "prepare":
		fs := flag.NewFlagSet("autoresearch prepare", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		workdir := fs.String("workdir", "", "target git worktree directory")
		harnessDir := fs.String("harness-dir", "", "optional source directory containing pinned .auto/ harness files")
		maxIter := fs.Int("max-iterations", 0, "maximum experiment iterations (bounded by [autoresearch] max_iterations_cap)")
		spend := fs.String("spend", "", "estimated spend in USD recorded in manifest")
		baseRef := fs.String("base", "", "base branch ref (defaults to config base_branch)")
		var frozen stringListFlag
		fs.Var(&frozen, "freeze", "repo-relative file, dir, or glob frozen from edit/write (repeatable)")
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, autoresearchUsage)
		}
		if len(pos) != 1 {
			return errors.New(autoresearchUsage)
		}
		var extInfo AutoresearchExtensionInfo
		if strings.TrimSpace(cfg.Autoresearch.ExtensionPath) != "" {
			extInfo, err = cfg.resolveAutoresearchExtensionInfo()
			if err != nil {
				return err
			}
		}
		m, path, err := prepareAutoresearchCampaign(cfg, AutoresearchPrepareOpts{
			Task:                pos[0],
			Workdir:             *workdir,
			HarnessDir:          *harnessDir,
			BaseRef:             *baseRef,
			MaxIterations:       *maxIter,
			SpendUSD:            *spend,
			ExtensionPath:       extInfo.Path,
			ExtensionSHA256:     extInfo.SHA256,
			ExtensionTreeSHA256: extInfo.TreeSHA256,
			ExtensionFiles:      extInfo.Files,
			FrozenPaths:         frozen,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return writePrettyJSON(out, struct {
				ManifestPath string               `json:"manifest_path"`
				Manifest     AutoresearchManifest `json:"manifest"`
			}{ManifestPath: path, Manifest: m})
		}
		fmt.Fprintf(out, "prepared autoresearch manifest %s (%d harness files, %d frozen hashes, max_iterations=%d)\n",
			path, len(m.HarnessFiles), len(m.FrozenFileHashes), m.MaxIterations)
		return nil

	case "verify":
		fs := flag.NewFlagSet("autoresearch verify", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, autoresearchUsage)
		}
		if len(pos) != 1 {
			return errors.New(autoresearchUsage)
		}
		m, path, err := loadAutoresearchManifest(pos[0])
		if err != nil {
			return err
		}
		if err := verifyAutoresearchManifest(m); err != nil {
			return err
		}
		if *asJSON {
			return writePrettyJSON(out, struct {
				OK           bool                 `json:"ok"`
				ManifestPath string               `json:"manifest_path"`
				Manifest     AutoresearchManifest `json:"manifest"`
			}{OK: true, ManifestPath: path, Manifest: m})
		}
		if len(m.ExtensionFiles) > 0 {
			fmt.Fprintf(out, "verified %s (%d harness files, %d frozen files, %d extension files intact)\n",
				path, len(m.HarnessFiles), len(m.FrozenFileHashes), len(m.ExtensionFiles))
		} else {
			fmt.Fprintf(out, "verified %s (%d harness files, %d frozen files intact)\n", path, len(m.HarnessFiles), len(m.FrozenFileHashes))
		}
		return nil

	case "check-clean":
		fs := flag.NewFlagSet("autoresearch check-clean", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		baseRef := fs.String("base", "", "base branch ref (defaults to config base_branch)")
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, autoresearchUsage)
		}
		if len(pos) != 1 {
			return errors.New(autoresearchUsage)
		}
		base := strings.TrimSpace(*baseRef)
		if base == "" {
			base = cfg.BaseBranch
		}
		leaks, err := checkAutoresearchCleanDir(pos[0], base)
		if *asJSON {
			if leaks == nil {
				leaks = []string{}
			}
			_ = writePrettyJSON(out, struct {
				Clean     bool     `json:"clean"`
				Artifacts []string `json:"artifacts"`
				Error     string   `json:"error,omitempty"`
			}{
				Clean:     err == nil,
				Artifacts: leaks,
				Error:     errString(err),
			})
			return err
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "clean: no .auto/ or autoresearch.* artifacts in %s\n", pos[0])
		return nil

	case "status":
		fs := flag.NewFlagSet("autoresearch status", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, autoresearchUsage)
		}
		if len(pos) != 1 {
			return errors.New(autoresearchUsage)
		}
		m, path, err := loadAutoresearchManifest(pos[0])
		if err != nil {
			return err
		}
		if *asJSON {
			return writePrettyJSON(out, struct {
				ManifestPath string               `json:"manifest_path"`
				Manifest     AutoresearchManifest `json:"manifest"`
			}{ManifestPath: path, Manifest: m})
		}
		fmt.Fprintf(out, "task:           %s\n", m.Task)
		fmt.Fprintf(out, "manifest:       %s\n", path)
		fmt.Fprintf(out, "workdir:        %s\n", m.Workdir)
		fmt.Fprintf(out, "max_iterations: %d\n", m.MaxIterations)
		if m.SpendUSD != "" {
			fmt.Fprintf(out, "spend_usd:      %s\n", m.SpendUSD)
		}
		if m.ExtensionTreeSHA256 != "" {
			fmt.Fprintf(out, "ext_tree_sha:   %s\n", m.ExtensionTreeSHA256)
		}
		if len(m.ExtensionFiles) > 0 {
			fmt.Fprintf(out, "ext_files:      %d\n", len(m.ExtensionFiles))
		}
		fmt.Fprintf(out, "harness_files:  %d\n", len(m.HarnessFiles))
		fmt.Fprintf(out, "frozen_paths:   %d\n", len(m.FrozenPaths))
		return nil

	case "hash":
		fs := flag.NewFlagSet("autoresearch hash", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, autoresearchUsage)
		}
		if len(pos) > 1 {
			return errors.New(autoresearchUsage)
		}
		target := cfg.Autoresearch.ExtensionPath
		if len(pos) == 1 {
			target = pos[0]
		}
		info, err := inspectAutoresearchExtension(target)
		if err != nil {
			return err
		}
		if *asJSON {
			return writePrettyJSON(out, info)
		}
		fmt.Fprintf(out, "extension_path:        %s\n", info.Path)
		fmt.Fprintf(out, "extension_dir:         %s\n", info.Dir)
		fmt.Fprintf(out, "extension_sha256:      %s\n", info.SHA256)
		fmt.Fprintf(out, "extension_tree_sha256: %s\n", info.TreeSHA256)
		fmt.Fprintf(out, "extension_files:       %d\n", len(info.Files))
		if info.SkillsDir != "" {
			fmt.Fprintf(out, "skills_dir:            %s\n", info.SkillsDir)
		}
		fmt.Fprintln(out)
		fmt.Fprintln(out, "[autoresearch]")
		fmt.Fprintf(out, "extension_path = %q\n", info.Path)
		fmt.Fprintf(out, "extension_tree_sha256 = %q\n", info.TreeSHA256)
		return nil

	default:
		return fmt.Errorf("unknown autoresearch command %q\n%s", sub, autoresearchUsage)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
