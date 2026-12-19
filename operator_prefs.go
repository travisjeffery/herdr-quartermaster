package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// Strict separation between read-only operator preferences/policy under
// configDir() (config.toml, instructions.md) and agent-writable runtime state
// under stateDir():
//   - Coordinator runs/turns reload operator preferences fresh from disk on
//     every turn — never relying on stale startup prompt copies.
//   - Unreadable, missing (when required / previously observed), or malformed
//     operator preference files fail closed and report via degraded_sources
//     (<state>/source-health.json) with bookmark_frozen = true.
//   - Agents/coordinators never mutate operator preference files directly;
//     they propose the exact edit to the operator, who makes it.

const (
	// SourceOperatorPrefs is the source-health key emitted in degraded_sources
	// whenever operator policy/preferences fail to reload from disk.
	SourceOperatorPrefs = "operator_preferences"

	// coordinatorExecOperatorPrefsTag labels the fresh per-turn read-only
	// operator preferences block appended to Layer 2 prompts.
	coordinatorExecOperatorPrefsTag = "[quartermaster.operator-prefs]"

	operatorPrefsMaxBytes            = 1 << 20 // 1 MiB per file
	operatorPrefsPromptMaxInstrRunes = 8000
	operatorPrefsErrorPrefix         = "operator preferences: "
)

var (
	errOperatorPrefsUnavailable = errors.New("operator preferences unavailable")
	errOperatorPrefsMalformed   = errors.New("operator preferences malformed")
)

// OperatorPrefs is a point-in-time read-only snapshot of operator policy and
// preferences loaded fresh from configDir(). It is never cached across turns.
type OperatorPrefs struct {
	ConfigDir        string
	ConfigPath       string
	InstructionsPath string
	HasConfig        bool
	HasInstructions  bool
	Config           Config
	CoordinatorRules []string
	Instructions     string
	Hash             string
	LoadedAt         time.Time
}

// HasAnyFile reports whether at least one operator preference/policy file
// (config.toml or instructions.md) existed on disk for this snapshot.
func (p OperatorPrefs) HasAnyFile() bool {
	return p.HasConfig || p.HasInstructions
}

// ShortHash returns the 16-hex prefix of p.Hash (or "" when empty).
func (p OperatorPrefs) ShortHash() string {
	if len(p.Hash) > 16 {
		return p.Hash[:16]
	}
	return p.Hash
}

type operatorPrefsLoadOpts struct {
	// RequireConfig fails closed if config.toml does not exist on disk.
	RequireConfig bool
	// RequireConfigIfPreviouslyLoaded fails closed if config.toml is missing
	// after an earlier run in this stateDir() already observed valid operator
	// preferences (prevents silent fallback to defaults if config.toml vanishes
	// mid-run while keeping unconfigured temp-dir fixtures compatible).
	RequireConfigIfPreviouslyLoaded bool
	// SyncCoordinatorDir refreshes AGENTS.md and CLAUDE.md in CoordinatorDir
	// (defaulting to coordinatorHome()) whenever config.toml is present.
	SyncCoordinatorDir bool
	CoordinatorDir     string
}

// readOperatorRegularFile reads one operator-owned file under cfgDir strictly:
// broken symlinks, symlinks escaping into agent-writable stateDir(),
// non-regular files, unreadable files, oversized files, NUL bytes, and invalid
// UTF-8 all fail closed. missing == true is returned only when os.Lstat
// confirms the path genuinely does not exist.
func readOperatorRegularFile(path, cfgReal, stateReal string) (raw []byte, missing bool, err error) {
	lfi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%w: stat %s: %v", errOperatorPrefsUnavailable, path, err)
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, false, fmt.Errorf("%w: broken symlink %s: %v", errOperatorPrefsUnavailable, path, err)
		}
		target = filepath.Clean(target)
		if stateReal != "" && cfgReal != "" && !pathWithinClean(cfgReal, stateReal) && pathWithinClean(target, stateReal) {
			return nil, false, fmt.Errorf("%w: %s must not symlink into agent-writable state dir %s", errOperatorPrefsMalformed, path, stateReal)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, fmt.Errorf("%w: read %s: %v", errOperatorPrefsUnavailable, path, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("%w: stat open %s: %v", errOperatorPrefsUnavailable, path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: %s is not a regular file", errOperatorPrefsMalformed, path)
	}
	if fi.Size() > operatorPrefsMaxBytes {
		return nil, false, fmt.Errorf("%w: %s exceeds %d byte limit", errOperatorPrefsMalformed, path, operatorPrefsMaxBytes)
	}
	raw, err = io.ReadAll(io.LimitReader(f, operatorPrefsMaxBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("%w: read %s: %v", errOperatorPrefsUnavailable, path, err)
	}
	if len(raw) > operatorPrefsMaxBytes {
		return nil, false, fmt.Errorf("%w: %s exceeds %d byte limit", errOperatorPrefsMalformed, path, operatorPrefsMaxBytes)
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return nil, false, fmt.Errorf("%w: %s contains invalid UTF-8 or NUL bytes", errOperatorPrefsMalformed, path)
	}
	return raw, false, nil
}

// decodeAndValidateOperatorConfig parses and validates config.toml bytes into
// a fresh Config without any process-global side effects (no os.Setenv or
// global operator mutation).
func decodeAndValidateOperatorConfig(raw []byte, cfgPath string) (Config, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return Config{}, fmt.Errorf("%w: %s is empty", errOperatorPrefsMalformed, cfgPath)
	}
	cfg := defaultConfig()
	md, err := toml.Decode(string(raw), &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("%w: parse %s: %v", errOperatorPrefsMalformed, cfgPath, err)
	}
	if len(md.Keys()) == 0 {
		return Config{}, fmt.Errorf("%w: %s defines no configuration keys", errOperatorPrefsMalformed, cfgPath)
	}
	if err := cfg.reconcileConfigNames(&md); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	cfg.ghSecondsSet = md.IsDefined("gh_seconds")
	if cfg.GHSeconds < 0 {
		return Config{}, fmt.Errorf("%w: gh_seconds %d is negative", errOperatorPrefsMalformed, cfg.GHSeconds)
	}
	cfg.Operator = strings.TrimSpace(cfg.Operator)
	if err := cfg.validateOperator(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateForge(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateCoordinatorMode(&md); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateTracker(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := retiredConfigError(&md); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.Targets.validate(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	cfg.Repo, cfg.TasksDir = expandHome(cfg.Repo), expandHome(cfg.TasksDir)
	cfg.HerdrSocket = expandHome(cfg.HerdrSocket)
	for name, path := range cfg.Repos {
		cfg.Repos[name] = expandHome(path)
	}
	for name, role := range cfg.Roles {
		if role.InstructionsFile != "" {
			role.InstructionsFile = expandHome(role.InstructionsFile)
			cfg.Roles[name] = role
		}
	}
	for name, sc := range cfg.Schedules {
		if sc.DescriptionFile != "" {
			sc.DescriptionFile = expandHome(sc.DescriptionFile)
			cfg.Schedules[name] = sc
		}
	}
	if err := cfg.validateHosts(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateAgents(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateRoles(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateSchedules(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateWorktrees(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if cfg.Worktrees.Directory != "" {
		cfg.Worktrees.Directory = expandHome(cfg.Worktrees.Directory)
	}
	if err := cfg.validateTap(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.Targets.validate(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateDesktop(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateNotify(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if cfg.Watches.MaxConcurrent < 0 {
		return Config{}, fmt.Errorf("%w: [watches] max_concurrent %d is negative", errOperatorPrefsMalformed, cfg.Watches.MaxConcurrent)
	}
	if cfg.PromptDebounceSeconds < 0 {
		return Config{}, fmt.Errorf("%w: prompt_debounce_seconds %d is negative", errOperatorPrefsMalformed, cfg.PromptDebounceSeconds)
	}
	if cfg.ReviewBumpHours < 0 {
		return Config{}, fmt.Errorf("%w: review_bump_hours %d is negative", errOperatorPrefsMalformed, cfg.ReviewBumpHours)
	}
	if err := cfg.validateIgnoreChecks(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if cfg.NeedsMeParkedDays != nil && *cfg.NeedsMeParkedDays < 0 {
		return Config{}, fmt.Errorf("%w: needs_me_parked_days %d is negative", errOperatorPrefsMalformed, *cfg.NeedsMeParkedDays)
	}
	if err := cfg.validateStallRetry(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateOrphanFinish(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateCIRerun(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if err := cfg.validateReview(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if cfg.Autoresearch.ExtensionPath != "" {
		cfg.Autoresearch.ExtensionPath = expandHome(cfg.Autoresearch.ExtensionPath)
	}
	if err := cfg.validateAutoresearch(&md); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if cfg.Verifier.MCPConfig != "" {
		cfg.Verifier.MCPConfig = expandHome(cfg.Verifier.MCPConfig)
	}
	for i, p := range cfg.Verifier.DenyPaths {
		cfg.Verifier.DenyPaths[i] = expandHome(p)
	}
	if err := cfg.Verifier.validate(); err != nil {
		return Config{}, fmt.Errorf("%w: %v", errOperatorPrefsMalformed, err)
	}
	if cfg.TasksDir == "" && cfg.Repo != "" {
		cfg.TasksDir = filepath.Join(cfg.Repo, compatTasksDirName)
	}
	return cfg, nil
}

func computeOperatorPrefsHash(hasCfg bool, rawCfg []byte, hasInstr bool, rawInstr []byte) string {
	if !hasCfg && !hasInstr {
		return ""
	}
	h := sha256.New()
	_, _ = io.WriteString(h, "operator-prefs-v1\x00")
	if hasCfg {
		_, _ = fmt.Fprintf(h, "config:%d:", len(rawCfg))
		_, _ = h.Write(rawCfg)
	} else {
		_, _ = io.WriteString(h, "config:absent")
	}
	_, _ = io.WriteString(h, "\x00")
	if hasInstr {
		_, _ = fmt.Fprintf(h, "instructions:%d:", len(rawInstr))
		_, _ = h.Write(rawInstr)
	} else {
		_, _ = io.WriteString(h, "instructions:absent")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// loadOperatorPrefsFromDir reads operator preferences/policy fresh from cfgDir
// on every call without caching. Fails closed on unreadable or malformed files.
func loadOperatorPrefsFromDir(cfgDir string, now time.Time, opts operatorPrefsLoadOpts) (OperatorPrefs, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	cfgPath := filepath.Join(cfgDir, "config.toml")
	instrPath := filepath.Join(cfgDir, "instructions.md")
	prefs := OperatorPrefs{
		ConfigDir:        cfgDir,
		ConfigPath:       cfgPath,
		InstructionsPath: instrPath,
		Config:           defaultConfig(),
		LoadedAt:         now,
	}

	fi, err := os.Stat(cfgDir)
	if errors.Is(err, fs.ErrNotExist) {
		if opts.RequireConfig {
			return OperatorPrefs{}, fmt.Errorf("%w: config directory %s does not exist", errOperatorPrefsUnavailable, cfgDir)
		}
		return prefs, nil
	}
	if err != nil {
		return OperatorPrefs{}, fmt.Errorf("%w: stat config dir %s: %v", errOperatorPrefsUnavailable, cfgDir, err)
	}
	if !fi.IsDir() {
		return OperatorPrefs{}, fmt.Errorf("%w: config path %s is not a directory", errOperatorPrefsMalformed, cfgDir)
	}

	cfgReal, _ := resolvePathThroughSymlinks(cfgDir)
	stateReal, _ := resolvePathThroughSymlinks(stateDir())

	rawCfg, cfgMissing, err := readOperatorRegularFile(cfgPath, cfgReal, stateReal)
	if err != nil {
		return OperatorPrefs{}, err
	}
	if cfgMissing {
		if opts.RequireConfig {
			return OperatorPrefs{}, fmt.Errorf("%w: operator config %s is missing", errOperatorPrefsUnavailable, cfgPath)
		}
	} else {
		cfg, err := decodeAndValidateOperatorConfig(rawCfg, cfgPath)
		if err != nil {
			return OperatorPrefs{}, err
		}
		if (opts.RequireConfig || opts.RequireConfigIfPreviouslyLoaded) && strings.TrimSpace(cfg.Repo) == "" {
			return OperatorPrefs{}, fmt.Errorf("%w: %s is missing required repo", errOperatorPrefsMalformed, cfgPath)
		}
		prefs.HasConfig = true
		prefs.Config = cfg
		for _, r := range cfg.CoordinatorRules {
			if trimmed := strings.TrimSpace(r); trimmed != "" {
				prefs.CoordinatorRules = append(prefs.CoordinatorRules, trimmed)
			}
		}
	}

	rawInstr, instrMissing, err := readOperatorRegularFile(instrPath, cfgReal, stateReal)
	if err != nil {
		return OperatorPrefs{}, err
	}
	if !instrMissing {
		prefs.HasInstructions = true
		prefs.Instructions = string(rawInstr)
	}

	prefs.Hash = computeOperatorPrefsHash(prefs.HasConfig, rawCfg, prefs.HasInstructions, rawInstr)

	if opts.SyncCoordinatorDir && prefs.HasConfig {
		dir := opts.CoordinatorDir
		if dir == "" {
			dir = coordinatorHome()
		}
		if err := ensureCoordinatorDir(prefs.Config, dir); err != nil {
			return OperatorPrefs{}, fmt.Errorf("%w: refresh coordinator guide in %s: %v", errOperatorPrefsUnavailable, dir, err)
		}
	}
	return prefs, nil
}

// reloadOperatorPrefsForRun reloads operator preferences fresh from configDir()
// for a coordinator run/turn and updates <state>/source-health.json:
//   - On failure: records SourceOperatorPrefs as degraded with bookmark_frozen=true
//     and returns the error (caller MUST fail closed).
//   - On success: clears any degradation and updates last_ok_at when operator
//     preference files exist (or when SourceOperatorPrefs was previously degraded).
func reloadOperatorPrefsForRun(now time.Time, opts operatorPrefsLoadOpts) (OperatorPrefs, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if !opts.RequireConfig && opts.RequireConfigIfPreviouslyLoaded {
		store, serr := loadSourceHealth()
		if serr != nil {
			opts.RequireConfig = true
		} else if cur, ok := store.Sources[SourceOperatorPrefs]; ok {
			if (cur.LastOKAt != nil && !cur.LastOKAt.IsZero()) ||
				(cur.State != "" && cur.State != SourceStateHealthy) {
				opts.RequireConfig = true
			}
		}
	}
	prefs, err := loadOperatorPrefsFromDir(configDir(), now, opts)
	if err != nil {
		_ = recordSourceError(SourceOperatorPrefs, err, now, true)
		return OperatorPrefs{}, err
	}
	if prefs.HasAnyFile() {
		_ = recordSourceOK(SourceOperatorPrefs, now)
	} else if !opts.RequireConfigIfPreviouslyLoaded {
		if store, serr := loadSourceHealth(); serr == nil {
			if cur, ok := store.Sources[SourceOperatorPrefs]; ok && cur.State != "" && cur.State != SourceStateHealthy {
				_ = recordSourceOK(SourceOperatorPrefs, now)
			}
		}
	}
	return prefs, nil
}

// formatOperatorPrefsForTurn renders the freshly reloaded read-only operator
// preferences block injected into each coordinator turn so a persistent
// session never relies on a stale startup prompt copy. Returns "" when no
// operator preference files exist on disk.
func formatOperatorPrefsForTurn(prefs OperatorPrefs) string {
	if !prefs.HasAnyFile() {
		return ""
	}
	head, _ := json.Marshal(struct {
		Hash            string `json:"hash"`
		ReadOnly        bool   `json:"read_only"`
		Rules           int    `json:"rules"`
		HasInstructions bool   `json:"has_instructions,omitempty"`
	}{
		Hash:            prefs.ShortHash(),
		ReadOnly:        true,
		Rules:           len(prefs.CoordinatorRules),
		HasInstructions: strings.TrimSpace(prefs.Instructions) != "",
	})
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", coordinatorExecOperatorPrefsTag, head)
	b.WriteString("Read-only operator preferences reloaded fresh from disk (supersedes any earlier turn copy; never edit operator config or instructions directly — propose the exact edit to the operator as a needs_me question instead):\n")
	if len(prefs.CoordinatorRules) == 0 {
		b.WriteString("Coordinator rules: (none)\n")
	} else {
		b.WriteString("Coordinator rules:\n")
		for _, r := range prefs.CoordinatorRules {
			b.WriteString("- ")
			b.WriteString(r)
			b.WriteByte('\n')
		}
	}
	if trimmedInstr := strings.TrimSpace(prefs.Instructions); trimmedInstr != "" {
		b.WriteString("Operator instructions:\n")
		runes := []rune(trimmedInstr)
		if len(runes) > operatorPrefsPromptMaxInstrRunes {
			b.WriteString(string(runes[:operatorPrefsPromptMaxInstrRunes]))
			fmt.Fprintf(&b, "\n[truncated; read %s directly (read-only)]\n", prefs.InstructionsPath)
		} else {
			b.WriteString(trimmedInstr)
			b.WriteByte('\n')
		}
	} else {
		b.WriteString("Operator instructions: (none)\n")
	}
	return b.String()
}

// formatOperatorPrefsUnchanged is the one-line stand-in for the preferences
// block when pi already holds this exact block in context: the full block is
// about 4k characters, and re-sending it on every wake kept one copy per wake
// in context until the next compaction. "" when no preference files exist.
func formatOperatorPrefsUnchanged(prefs OperatorPrefs) string {
	if !prefs.HasAnyFile() {
		return ""
	}
	head, _ := json.Marshal(struct {
		Hash      string `json:"hash"`
		ReadOnly  bool   `json:"read_only"`
		Unchanged bool   `json:"unchanged"`
	}{prefs.ShortHash(), true, true})
	return fmt.Sprintf("%s %s\nOperator preferences unchanged: the latest full copy with this hash still applies.\n", coordinatorExecOperatorPrefsTag, head)
}

// fullOperatorPrefsHash is the short hash of the full preferences block a
// prompt carries, or "" if it carries none or only the unchanged marker.
func fullOperatorPrefsHash(text string) string {
	for line := range strings.Lines(text) {
		raw, ok := strings.CutPrefix(line, coordinatorExecOperatorPrefsTag+" ")
		if !ok {
			continue
		}
		var head struct {
			Hash      string `json:"hash"`
			Unchanged bool   `json:"unchanged"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &head) != nil || head.Unchanged {
			return ""
		}
		return head.Hash
	}
	return ""
}

// appendOperatorPrefsPrompt appends the freshly reloaded read-only operator
// preferences block to a coordinator prompt while keeping the prompt's opening
// structured tag line intact.
func appendOperatorPrefsPrompt(base string, prefs OperatorPrefs) string {
	return appendOperatorPrefsBlock(base, formatOperatorPrefsForTurn(prefs))
}

func appendOperatorPrefsBlock(base, block string) string {
	if block == "" {
		return base
	}
	if !strings.HasSuffix(base, "\n") {
		base += "\n"
	}
	return base + "\n" + block
}

// sanitizeOperatorPrefError formats a redacted error message suitable for
// exec.json and logs.
func sanitizeOperatorPrefError(err error) string {
	if err == nil {
		return ""
	}
	return operatorPrefsErrorPrefix + sanitizeSourceError(err.Error())
}

// operatorPrefsDegradedStatus inspects source-health.json for SourceOperatorPrefs.
func operatorPrefsDegradedStatus() (SourceHealth, bool, error) {
	store, err := loadSourceHealth()
	if err != nil {
		return SourceHealth{}, false, err
	}
	h, ok := store.Sources[SourceOperatorPrefs]
	return h, ok, nil
}

// resolvePathThroughSymlinks resolves path cleanly even when its leaf does not
// exist yet by evaluating symlinks on the deepest existing ancestor.
func resolvePathThroughSymlinks(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	// Walk up to the deepest existing ancestor so symlinks on parent dirs are resolved.
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}

func pathWithinClean(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
