package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	worktreeCowAuto   = "auto"
	worktreeCowAlways = "always"
	worktreeCowOff    = "off"

	cowIncludeCloneTimeout = 60 * time.Second
	cowGitQueryTimeout     = 15 * time.Second
	// coworktreeCleanupTimeout bounds undoing what a failed add left behind,
	// which may remove a large partial checkout.
	coworktreeCleanupTimeout = 60 * time.Second
)

// Read through coworktreeTimeouts; tests shorten them under cowTestMu.
var (
	// coworktreeAddTimeout bounds one `git coworktree add`.
	coworktreeAddTimeout = 120 * time.Second
	// coworktreeKillGrace is how long the timed-out add's process group gets
	// after SIGTERM, which lets git-coworktree remove the worktree it was
	// populating, before SIGKILL.
	coworktreeKillGrace = 10 * time.Second
	// coworktreePipeGrace is how long Wait waits for the add's output pipes to
	// close after git exits (or, on timeout, after the SIGKILL). It matters only
	// when a process outside the group, or one git left behind on success,
	// holds them.
	coworktreePipeGrace = 5 * time.Second
)

func coworktreeTimeouts() (add, grace, pipe time.Duration) {
	cowTestMu.RLock()
	defer cowTestMu.RUnlock()
	return coworktreeAddTimeout, coworktreeKillGrace, coworktreePipeGrace
}

// WorktreesConfig is [worktrees] in config.toml: controls local copy-on-write
// (CoW) worktree creation via git-coworktree and safe CoW-reflink cloning of
// gitignored paths (such as node_modules/ or .venv/) into newly created local
// worktrees.
type WorktreesConfig struct {
	// Cow selects the local worktree creation mode:
	//   - "auto" (default when unset): use git-coworktree when present on PATH
	//     and fall back cleanly to `herdr worktree create` if absent or failing.
	//   - "always": require git-coworktree and fail closed if missing or failing.
	//   - "off": always use legacy `herdr worktree create`.
	Cow string `toml:"cow"`
	// Directory optionally overrides the local worktree root directory (supports
	// ~/ expansion). When unset, quartermaster reads [worktrees] directory from
	// Herdr's config.toml and falls back to ~/.herdr/worktrees.
	Directory string `toml:"directory"`
	// Include maps a repository basename (or configured [repos] key, or "*" for
	// all repositories) to gitignored relative paths or glob patterns to
	// CoW-reflink from the base repository into newly created local worktrees.
	Include map[string][]string `toml:"include"`
}

func (w WorktreesConfig) cowMode() string {
	if w.Cow == "" {
		return worktreeCowAuto
	}
	return w.Cow
}

// validateWorktrees fails closed on invalid [worktrees] settings at config load.
func (c Config) validateWorktrees() error {
	w := c.Worktrees
	switch w.Cow {
	case "", worktreeCowAuto, worktreeCowAlways, worktreeCowOff:
	default:
		return fmt.Errorf("[worktrees] unknown cow mode %q (want %q, %q, or %q)", w.Cow, worktreeCowAuto, worktreeCowAlways, worktreeCowOff)
	}
	if w.Directory != "" {
		if strings.TrimSpace(w.Directory) != w.Directory {
			return fmt.Errorf("[worktrees] directory %q must not have surrounding whitespace", w.Directory)
		}
		if strings.ContainsRune(w.Directory, 0) {
			return fmt.Errorf("[worktrees] directory contains NUL byte")
		}
		expanded := expandHome(w.Directory)
		if !filepath.IsAbs(expanded) {
			return fmt.Errorf("[worktrees] directory %q must be an absolute path or start with ~/", w.Directory)
		}
	}
	for _, repoKey := range slices.Sorted(maps.Keys(w.Include)) {
		if err := validateWorktreeIncludeRepoKey(repoKey); err != nil {
			return err
		}
		for _, raw := range w.Include[repoKey] {
			if err := validateWorktreeIncludePattern(raw); err != nil {
				return fmt.Errorf("[worktrees.include] %q: %w", repoKey, err)
			}
		}
	}
	return nil
}

func validateWorktreeIncludeRepoKey(key string) error {
	if key == "*" {
		return nil
	}
	if key == "" || strings.TrimSpace(key) != key {
		return fmt.Errorf("[worktrees.include] repo key %q must be non-empty without surrounding whitespace", key)
	}
	if key == "." || key == ".." || strings.ContainsAny(key, "/\\\x00") {
		return fmt.Errorf("[worktrees.include] invalid repo key %q (must be \"*\" or a single directory name)", key)
	}
	return nil
}

// validateWorktreeIncludePattern rejects empty, absolute, backslash, NUL,
// traversal (..), repo-root (.), .git, or malformed glob patterns.
func validateWorktreeIncludePattern(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("pattern must be non-empty")
	}
	if strings.TrimSpace(raw) != raw {
		return fmt.Errorf("pattern %q must not have surrounding whitespace", raw)
	}
	if strings.ContainsRune(raw, 0) {
		return fmt.Errorf("pattern %q contains NUL byte", raw)
	}
	if strings.ContainsRune(raw, '\\') {
		return fmt.Errorf("pattern %q must use forward slashes", raw)
	}
	if strings.HasPrefix(raw, "/") || filepath.IsAbs(raw) {
		return fmt.Errorf("pattern %q must be relative to the repository root", raw)
	}
	trimmed := strings.TrimSuffix(raw, "/")
	if trimmed == "" {
		return fmt.Errorf("pattern %q contains no path segments", raw)
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("pattern %q contains invalid path segment %q", raw, seg)
		}
		if seg == ".git" {
			return fmt.Errorf("pattern %q must not reference .git", raw)
		}
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("pattern %q: %w", raw, err)
		}
	}
	return nil
}

func normalizeIncludePattern(raw string) (clean string, wantDir bool, err error) {
	if err := validateWorktreeIncludePattern(raw); err != nil {
		return "", false, err
	}
	return strings.TrimSuffix(raw, "/"), strings.HasSuffix(raw, "/"), nil
}

var (
	cowTestMu     sync.RWMutex
	cowWarnWriter io.Writer = os.Stderr
	cowLookPath             = exec.LookPath
	cowTempSeq    atomic.Uint64
)

func cowWarnf(format string, args ...any) {
	cowTestMu.RLock()
	w := cowWarnWriter
	cowTestMu.RUnlock()
	if w != nil {
		_, _ = fmt.Fprintf(w, "quartermaster: worktrees: "+format+"\n", args...)
	}
}

func lookPathCoworktree() (string, error) {
	cowTestMu.RLock()
	fn := cowLookPath
	cowTestMu.RUnlock()
	return fn("git-coworktree")
}

// herdrConfigPath returns the Herdr config.toml path matching Herdr's own
// lookup order: $HERDR_CONFIG_PATH, else $XDG_CONFIG_HOME/herdr/config.toml,
// else ~/.config/herdr/config.toml.
func herdrConfigPath() string {
	if p := strings.TrimSpace(os.Getenv("HERDR_CONFIG_PATH")); p != "" {
		return expandHome(p)
	}
	return filepath.Join(configBase(), "herdr", "config.toml")
}

// readHerdrWorktreesDirectory reads [worktrees] directory from Herdr's
// config.toml if present and valid; returns "" when unset or unreadable.
func readHerdrWorktreesDirectory() string {
	var hc struct {
		Worktrees struct {
			Directory string `toml:"directory"`
		} `toml:"worktrees"`
	}
	if _, err := toml.DecodeFile(herdrConfigPath(), &hc); err != nil {
		return ""
	}
	dir := strings.TrimSpace(hc.Worktrees.Directory)
	if dir == "" {
		return ""
	}
	return expandHome(dir)
}

// resolveWorktreeRoot determines the local worktree root directory:
//  1. Quartermaster's [worktrees] directory if configured.
//  2. Herdr's [worktrees] directory from ~/.config/herdr/config.toml (or $HERDR_CONFIG_PATH).
//  3. Herdr's default worktree root (~/.herdr/worktrees).
func resolveWorktreeRoot(cfg Config) (string, error) {
	if d := strings.TrimSpace(cfg.Worktrees.Directory); d != "" {
		return filepath.Clean(expandHome(d)), nil
	}
	return herdrWorktreeRoot()
}

// herdrWorktreeRoot is where herdr's own `worktree create` puts worktrees:
// its [worktrees] directory, else ~/.herdr/worktrees. Quartermaster's
// [worktrees] directory never reaches herdr (WorktreeCreate doesn't pass it),
// so a worktree herdr creates lands here whatever quartermaster configures.
func herdrWorktreeRoot() (string, error) {
	if d := readHerdrWorktreesDirectory(); d != "" {
		return filepath.Clean(d), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("resolve home directory for default worktree root: %w", err)
	}
	return filepath.Join(home, ".herdr", "worktrees"), nil
}

// sanitizeWorktreeBranch maps a branch name onto Herdr's directory slug
// convention: lowercase ASCII alphanumerics separated by single dashes.
func sanitizeWorktreeBranch(branch string) string {
	slug := strings.Trim(slugNonAlnum.ReplaceAllString(strings.ToLower(branch), "-"), "-")
	if slug == "" {
		return "worktree"
	}
	return slug
}

// resolveWorktreeTargetPath computes the local worktree path matching Herdr's
// <worktree_root>/<repo_name>/<sanitized_branch> layout.
func resolveWorktreeTargetPath(cfg Config, repo, branch string) (string, error) {
	root, err := resolveWorktreeRoot(cfg)
	if err != nil {
		return "", err
	}
	return worktreeLayoutPath(root, repo, branch)
}

// worktreeLayoutPath is Herdr's <root>/<repo_name>/<sanitized_branch>.
func worktreeLayoutPath(root, repo, branch string) (string, error) {
	repoName := filepath.Base(filepath.Clean(repo))
	if repoName == "" || repoName == "." || repoName == ".." || repoName == string(filepath.Separator) {
		return "", fmt.Errorf("cannot derive repository directory name from %q", repo)
	}
	return filepath.Join(root, repoName, sanitizeWorktreeBranch(branch)), nil
}

// openOrCreateWorktree is dispatch's single seam for creating or opening a
// worktree-backed workspace. Remote hosts always use the existing Herdr
// worktree create/open path unchanged. On localHost, CoW creation via
// git-coworktree and post-creation [worktrees.include] reflinks apply per
// [worktrees] configuration.
func openOrCreateWorktree(cfg Config, hh Herdr, host, repo, branch, label string, focus bool) (Opened, error) {
	if host != localHost {
		opened, _, err := openOrCreateLegacyWorktree(hh, host, repo, cfg.BaseBranch, branch, label, focus)
		return opened, err
	}
	mode := cfg.Worktrees.cowMode()
	if mode == worktreeCowOff {
		opened, created, err := openOrCreateLegacyWorktree(hh, host, repo, cfg.BaseBranch, branch, label, focus)
		if err != nil {
			return Opened{}, err
		}
		if created && opened.Path != "" {
			applyWorktreeIncludesBestEffort(cfg, repo, opened.Path)
		}
		return opened, nil
	}
	return openOrCreateLocalCowWorktree(cfg, hh, mode, repo, branch, label, focus)
}

func openOrCreateLegacyWorktree(hh Herdr, host, repo, baseBranch, branch, label string, focus bool) (Opened, bool, error) {
	opened, err := hh.WorktreeCreate(repo, branch, baseBranch, label, focus)
	if err == nil {
		return opened, true, nil
	}
	// A resumed task already has its branch.
	opened, err2 := hh.WorktreeOpen(repo, branch, label, focus)
	if err2 != nil {
		return Opened{}, false, fmt.Errorf("worktree for %s%s: %v; open: %v", branch, onHost(host), err, err2)
	}
	return opened, false, nil
}

func openOrCreateLocalCowWorktree(cfg Config, hh Herdr, mode, repo, branch, label string, focus bool) (Opened, error) {
	fallback := func() (Opened, error) {
		opened, created, err := openOrCreateLegacyWorktree(hh, localHost, repo, cfg.BaseBranch, branch, label, focus)
		if err != nil {
			return Opened{}, err
		}
		if created && opened.Path != "" {
			applyWorktreeIncludesBestEffort(cfg, repo, opened.Path)
		}
		return opened, nil
	}

	// If a worktree for this branch already exists locally, open it directly
	// without re-running git-coworktree. The listing also records what was
	// registered before the add, so a failed add's leftovers can be told apart.
	repoDirExists := false
	var (
		preAdd  []gitWorktreeEntry
		listErr error
	)
	if fi, err := os.Stat(repo); err == nil && fi.IsDir() {
		repoDirExists = true
		ctx, cancel := context.WithTimeout(context.Background(), cowGitQueryTimeout)
		preAdd, listErr = listGitWorktrees(ctx, repo)
		cancel()
		if listErr == nil {
			if existing := openableWorktreesForBranch(preAdd, repo, branch); len(existing) > 0 {
				return openCowWorktreeInHerdr(hh, repo, existing[0], branch, label, focus)
			}
		}
	}

	if _, err := lookPathCoworktree(); err != nil {
		if mode == worktreeCowAlways {
			return Opened{}, fmt.Errorf("worktrees.cow = %q: git-coworktree not found on PATH: %w", worktreeCowAlways, err)
		}
		cowWarnf("git-coworktree not found on PATH; falling back to herdr worktree create")
		return fallback()
	}

	if !repoDirExists {
		if mode == worktreeCowAlways {
			return Opened{}, fmt.Errorf("worktrees.cow = %q: repository directory %q does not exist", worktreeCowAlways, repo)
		}
		cowWarnf("repository directory %q not found locally; falling back to herdr worktree create", repo)
		return fallback()
	}

	if listErr != nil {
		// Without the worktrees registered before the add, a failed add's
		// leftovers could not be told apart from existing worktrees.
		if mode == worktreeCowAlways {
			return Opened{}, fmt.Errorf("worktrees.cow = %q: list git worktrees in %q: %w", worktreeCowAlways, repo, listErr)
		}
		cowWarnf("could not list git worktrees in %q: %v; falling back to herdr worktree create", repo, listErr)
		return fallback()
	}

	targetPath, err := resolveWorktreeTargetPath(cfg, repo, branch)
	if err != nil {
		if mode == worktreeCowAlways {
			return Opened{}, fmt.Errorf("worktrees.cow = %q: resolve target worktree path: %w", worktreeCowAlways, err)
		}
		cowWarnf("could not resolve target worktree path for %s: %v; falling back to herdr worktree create", branch, err)
		return fallback()
	}

	parentDir := filepath.Dir(targetPath)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		if mode == worktreeCowAlways {
			return Opened{}, fmt.Errorf("worktrees.cow = %q: create worktree parent directory %q: %w", worktreeCowAlways, parentDir, err)
		}
		cowWarnf("could not create worktree parent directory %q: %v; falling back to herdr worktree create", parentDir, err)
		return fallback()
	}
	if realParent, err := filepath.EvalSymlinks(parentDir); err == nil {
		targetPath = filepath.Join(realParent, filepath.Base(targetPath))
	}

	if f := addLocalCoworktree(repo, targetPath, branch, cfg.BaseBranch, preAdd); f != nil {
		if mode == worktreeCowAlways {
			return Opened{}, fmt.Errorf("worktrees.cow = %q: git coworktree add for %s (%s): %w", worktreeCowAlways, branch, targetPath, f)
		}
		if f.cleanup != nil {
			// The fallback would open what the failed add left by branch.
			return Opened{}, fmt.Errorf("git coworktree add for %s (%s): %w; not falling back to herdr worktree create", branch, targetPath, f)
		}
		cowWarnf("git coworktree add failed for %s (%s): %v; falling back to herdr worktree create", branch, targetPath, f)
		return fallback()
	}

	opened, err := openCowWorktreeInHerdr(hh, repo, targetPath, branch, label, focus)
	if err != nil {
		return Opened{}, err
	}
	if opened.Path == "" {
		opened.Path = targetPath
	}
	applyWorktreeIncludesBestEffort(cfg, repo, opened.Path)
	return opened, nil
}

// coworktreeAddFailure is a failed `git coworktree add`, after the cleanup of
// what it left behind.
type coworktreeAddFailure struct {
	err    error
	stderr string
	// cleanup is non-nil when the cleanup could not confirm that no openable
	// worktree for the branch remains.
	cleanup error
}

func (f *coworktreeAddFailure) Error() string {
	s := f.err.Error()
	if f.stderr != "" {
		s += " (" + trimOneLine(f.stderr) + ")"
	}
	if f.cleanup != nil {
		s += "; cleanup: " + f.cleanup.Error()
	}
	return s
}

func (f *coworktreeAddFailure) Unwrap() error { return f.err }

// addLocalCoworktree runs `git coworktree add` for branch at targetPath, bounded
// by coworktreeAddTimeout, and on failure cleans up what it left behind.
// preAdd holds the worktrees registered before the add. It returns nil on
// success.
func addLocalCoworktree(repo, targetPath, branch, baseRef string, preAdd []gitWorktreeEntry) *coworktreeAddFailure {
	qctx, qcancel := context.WithTimeout(context.Background(), cowGitQueryTimeout)
	branchExists := gitLocalBranchExists(qctx, repo, branch)
	// The commit `add -b` will create the branch at, so a failed add's branch
	// can be deleted without losing anything.
	startOID := ""
	if !branchExists {
		startOID = gitResolveCommit(qctx, repo, baseRef)
	}
	qcancel()

	addTimeout, _, _ := coworktreeTimeouts()
	addCtx, addCancel := context.WithTimeout(context.Background(), addTimeout)
	stderr, err := runGitCoworktreeAdd(addCtx, repo, targetPath, branch, baseRef, branchExists)
	addCancel()
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("timed out after %s", addTimeout)
	}
	cctx, ccancel := context.WithTimeout(context.Background(), coworktreeCleanupTimeout)
	defer ccancel()
	return &coworktreeAddFailure{
		err:     err,
		stderr:  stderr,
		cleanup: cleanupFailedCoworktreeAdd(cctx, repo, targetPath, branch, startOID, preAdd),
	}
}

func openCowWorktreeInHerdr(hh Herdr, repo, targetPath, branch, label string, focus bool) (Opened, error) {
	opened, err := hh.WorktreeOpenPath(repo, targetPath, label, focus)
	if err == nil {
		return opened, nil
	}
	opened, err2 := hh.WorktreeOpen(repo, branch, label, focus)
	if err2 != nil {
		return Opened{}, fmt.Errorf("open worktree %s (%s) in herdr: %v; by branch: %v", branch, targetPath, err, err2)
	}
	return opened, nil
}

type gitWorktreeEntry struct {
	path     string
	branch   string
	bare     bool
	prunable bool
}

func listGitWorktrees(ctx context.Context, repo string) ([]gitWorktreeEntry, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "list", "--porcelain", "-z")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseGitWorktreeListPorcelainZ(out), nil
}

func parseGitWorktreeListPorcelainZ(out []byte) []gitWorktreeEntry {
	var entries []gitWorktreeEntry
	var cur gitWorktreeEntry
	flush := func() {
		if cur.path != "" {
			entries = append(entries, cur)
			cur = gitWorktreeEntry{}
		}
	}
	for _, rec := range bytes.Split(out, []byte{0}) {
		line := string(rec)
		if line == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur.path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimPrefix(line, "branch ")
			cur.branch = strings.TrimPrefix(ref, "refs/heads/")
		case line == "bare":
			cur.bare = true
		case line == "prunable" || strings.HasPrefix(line, "prunable "):
			cur.prunable = true
		}
	}
	flush()
	return entries
}

// openableWorktreesForBranch returns the paths of the linked worktrees in
// entries that have branch checked out and could be opened: not bare, not
// prunable, an existing directory, and not the main worktree at repo.
func openableWorktreesForBranch(entries []gitWorktreeEntry, repo, branch string) []string {
	canonRepo, repoErr := canonicalDir(repo)
	var paths []string
	for _, e := range entries {
		if e.bare || e.prunable || e.branch != branch || e.path == "" {
			continue
		}
		if fi, err := os.Stat(e.path); err != nil || !fi.IsDir() {
			continue
		}
		if repoErr == nil {
			if canonEntry, err := canonicalDir(e.path); err == nil && canonEntry == canonRepo {
				continue
			}
		}
		paths = append(paths, e.path)
	}
	return paths
}

func gitLocalBranchExists(ctx context.Context, repo, branch string) bool {
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "show-ref", "--verify", "--quiet", "--", "refs/heads/"+branch)
	return cmd.Run() == nil
}

// gitResolveCommit returns the commit ref names (HEAD when ref is empty), or ""
// when it does not resolve.
func gitResolveCommit(ctx context.Context, repo, ref string) string {
	if strings.TrimSpace(ref) == "" {
		ref = "HEAD"
	}
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// sameWorktreePath reports whether a and b name the same worktree directory.
func sameWorktreePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ai, errA := os.Stat(a)
	bi, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ai, bi)
}

// cleanupFailedCoworktreeAdd undoes what a failed `git coworktree add` left
// behind, so neither the fallback nor a later dispatch opens a partial checkout
// by branch. preAdd holds the worktrees registered before the add, none of
// which had branch checked out.
//
//   - A worktree for branch that the add registered at targetPath is removed
//     with `git worktree remove --force --force`: git-coworktree locks it as
//     "initializing" while it populates it, and a killed add leaves that lock.
//   - A branch the add created with -b is deleted, but only while it still
//     points at startOID, the commit it was created at, and no worktree has it
//     checked out, so no commit is lost.
//
// It returns an error when it cannot list the worktrees or an openable worktree
// for branch remains.
func cleanupFailedCoworktreeAdd(ctx context.Context, repo, targetPath, branch, startOID string, preAdd []gitWorktreeEntry) error {
	entries, err := listGitWorktrees(ctx, repo)
	if err != nil {
		return fmt.Errorf("list worktrees after the failed add: %w", err)
	}
	removed := false
	for _, e := range entries {
		if e.branch != branch || !sameWorktreePath(e.path, targetPath) ||
			slices.ContainsFunc(preAdd, func(p gitWorktreeEntry) bool { return sameWorktreePath(p.path, e.path) }) {
			continue
		}
		out, err := exec.CommandContext(ctx, "git", "-C", repo, "worktree", "remove", "--force", "--force", "--", e.path).CombinedOutput()
		if err != nil {
			cowWarnf("could not remove worktree %s left by the failed add: %v (%s)", e.path, err, trimOneLine(string(out)))
			continue
		}
		removed = true
	}
	if removed {
		if entries, err = listGitWorktrees(ctx, repo); err != nil {
			return fmt.Errorf("list worktrees after the failed add: %w", err)
		}
	}
	if left := openableWorktreesForBranch(entries, repo, branch); len(left) > 0 {
		return fmt.Errorf("the failed add left worktree %s for %s", strings.Join(left, ", "), branch)
	}
	if startOID != "" && !slices.ContainsFunc(entries, func(e gitWorktreeEntry) bool { return e.branch == branch }) {
		deleteBranchAt(ctx, repo, branch, startOID)
	}
	return nil
}

// deleteBranchAt deletes branch only while it points at oid. A branch that
// does not exist is left alone silently, one at another commit with a warning.
func deleteBranchAt(ctx context.Context, repo, branch, oid string) {
	ref := "refs/heads/" + branch
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "--verify", "--quiet", ref).Output()
	if err != nil {
		return
	}
	if got := strings.TrimSpace(string(out)); got != oid {
		cowWarnf("keeping branch %s after the failed add: it is at %s, not at its start commit %s", branch, got, oid)
		return
	}
	// update-ref deletes the ref only if it still holds oid.
	if out, err := exec.CommandContext(ctx, "git", "-C", repo, "update-ref", "-d", ref, oid).CombinedOutput(); err != nil {
		cowWarnf("could not delete branch %s created by the failed add: %v (%s)", branch, err, trimOneLine(string(out)))
	}
}

// runGitCoworktreeAdd runs `git coworktree add` under ctx and returns its
// error output with any error. An error from ctx ending wraps ctx.Err().
//
// git runs git-coworktree as a child, and that runs git and cp children of its
// own. CommandContext alone would kill only git, and a descendant that
// survived it holding the output pipes would keep Wait from returning, so the
// whole tree gets its own process group, which ctx ending signals as one:
// SIGTERM first, which git-coworktree catches to remove the worktree it was
// populating, then SIGKILL after coworktreeKillGrace.
func runGitCoworktreeAdd(ctx context.Context, repo, targetPath, branch, baseRef string, branchExists bool) (string, error) {
	args := []string{"-C", repo, "coworktree", "add"}
	if branchExists {
		args = append(args, targetPath, branch)
	} else {
		args = append(args, "-b", branch, targetPath)
		if strings.TrimSpace(baseRef) != "" {
			args = append(args, baseRef)
		}
	}
	_, grace, pipe := coworktreeTimeouts()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var escalate atomic.Pointer[time.Timer]
	cmd.Cancel = func() error {
		pgid := cmd.Process.Pid
		if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		escalate.Store(time.AfterFunc(grace, func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) }))
		return nil
	}
	cmd.WaitDelay = grace + pipe
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if t := escalate.Load(); t != nil {
		t.Stop()
	}
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// git exited 0, so the worktree is done; only a background process the
		// add started (a post-checkout hook's, say) still held the pipes.
		err = nil
	}
	if err == nil {
		return "", nil
	}
	if cmd.Process != nil {
		// Nothing the failed add started may keep running into the cleanup that
		// follows. Wait has only just reaped git, so the group ID cannot have
		// been reused yet.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = fmt.Errorf("%w: %v", ctxErr, err)
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		msg = strings.TrimSpace(stdout.String())
	}
	return msg, err
}

func trimOneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// worktreeIncludePatterns returns the deduplicated [worktrees.include] patterns
// matching repo, combining "*" with the repo's basename and any configured
// [repos] key pointing to repo.
func worktreeIncludePatterns(cfg Config, repo string) []string {
	if len(cfg.Worktrees.Include) == 0 {
		return nil
	}
	cleanRepo := filepath.Clean(repo)
	repoBase := filepath.Base(cleanRepo)
	keys := []string{"*"}
	if repoBase != "" && repoBase != "." && repoBase != ".." && repoBase != "*" {
		keys = append(keys, repoBase)
	}
	for _, k := range slices.Sorted(maps.Keys(cfg.Repos)) {
		if filepath.Clean(expandHome(cfg.Repos[k])) == cleanRepo && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	seen := make(map[string]bool)
	var out []string
	for _, k := range keys {
		for _, p := range cfg.Worktrees.Include[k] {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

type worktreeIncludeResult struct {
	Cloned   []string
	Skipped  []string
	Rejected []string
	Warnings []string
}

func applyWorktreeIncludesBestEffort(cfg Config, repo, workdir string) {
	res := applyWorktreeIncludes(cfg, repo, workdir)
	for _, w := range res.Warnings {
		cowWarnf("include: %s", w)
	}
}

type includeCandidate struct {
	rel     string
	wantDir bool
}

// applyWorktreeIncludes clones configured [worktrees.include] gitignored paths
// from repo into workdir using OS-native CoW reflinks. It strictly enforces:
//   - path validation (no traversal, absolute paths, . or .git)
//   - symlink confinement on both repo and workdir (no escaping symlinks or
//     traversing through symlinks)
//   - no overlap with other registered git worktrees
//   - gitignored (`git check-ignore`) AND containing zero tracked files in both
//     repo and workdir (`git ls-files`)
//   - never overwriting existing targets in workdir
func applyWorktreeIncludes(cfg Config, repo, workdir string) worktreeIncludeResult {
	var res worktreeIncludeResult
	patterns := worktreeIncludePatterns(cfg, repo)
	if len(patterns) == 0 {
		return res
	}
	canonRepo, err := canonicalDir(repo)
	if err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("source repo %q unavailable: %v", repo, err))
		return res
	}
	canonWorkdir, err := canonicalDir(workdir)
	if err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("target worktree %q unavailable: %v", workdir, err))
		return res
	}
	if canonRepo == canonWorkdir {
		res.Warnings = append(res.Warnings, fmt.Sprintf("source and target worktree are the same directory (%s)", canonRepo))
		return res
	}
	if same, known := sameFilesystem(canonRepo, canonWorkdir); known && !same {
		res.Warnings = append(res.Warnings, fmt.Sprintf("worktree %s is on a different filesystem from %s; CoW reflinks require the same btrfs/XFS/APFS filesystem, falling back to regular copy", canonWorkdir, canonRepo))
	}

	dstRoot, err := os.OpenRoot(canonWorkdir)
	if err != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("open target worktree %q: %v", canonWorkdir, err))
		return res
	}
	defer func() { _ = dstRoot.Close() }()

	qctx, qcancel := context.WithTimeout(context.Background(), cowGitQueryTimeout)
	otherWorktrees := otherWorktreePaths(qctx, canonRepo, canonWorkdir)
	qcancel()

	var (
		ignoredLoaded bool
		ignoredList   []string
		candidates    []includeCandidate
		seenCand      = map[string]int{}
	)
	addCandidate := func(rel string, wantDir bool) {
		if idx, ok := seenCand[rel]; ok {
			// If any matching pattern allows non-dir, relax wantDir.
			if !wantDir {
				candidates[idx].wantDir = false
			}
			return
		}
		seenCand[rel] = len(candidates)
		candidates = append(candidates, includeCandidate{rel: rel, wantDir: wantDir})
	}

	for _, raw := range patterns {
		cleanPat, wantDir, err := normalizeIncludePattern(raw)
		if err != nil {
			res.Rejected = append(res.Rejected, raw)
			res.Warnings = append(res.Warnings, fmt.Sprintf("rejected %q: %v", raw, err))
			continue
		}
		switch {
		case strings.Contains(cleanPat, "**"):
			if !ignoredLoaded {
				ignoredLoaded = true
				ctx, cancel := context.WithTimeout(context.Background(), cowGitQueryTimeout)
				ignoredList, err = listGitIgnoredEntries(ctx, canonRepo)
				cancel()
				if err != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("list ignored entries for %q: %v", raw, err))
					continue
				}
			}
			for _, entry := range ignoredList {
				entryIsDir := strings.HasSuffix(entry, "/")
				entryRel := strings.TrimSuffix(entry, "/")
				if wantDir && !entryIsDir {
					continue
				}
				if matchPathGlob(cleanPat, entryRel) {
					addCandidate(entryRel, wantDir)
				}
			}
		case strings.ContainsAny(cleanPat, "*?["):
			matches, err := fs.Glob(os.DirFS(canonRepo), cleanPat)
			if err != nil {
				res.Rejected = append(res.Rejected, raw)
				res.Warnings = append(res.Warnings, fmt.Sprintf("invalid glob %q: %v", raw, err))
				continue
			}
			for _, m := range matches {
				addCandidate(path.Clean(filepath.ToSlash(m)), wantDir)
			}
		default:
			addCandidate(cleanPat, wantDir)
		}
	}

	slices.SortFunc(candidates, func(a, b includeCandidate) int {
		return strings.Compare(a.rel, b.rel)
	})

	var clonedDirs []string
	for _, cand := range candidates {
		rel := cand.rel
		if isUnderAnyDir(rel, clonedDirs) {
			res.Skipped = append(res.Skipped, rel)
			continue
		}
		if err := validateWorktreeIncludePattern(rel); err != nil {
			res.Rejected = append(res.Rejected, rel)
			res.Warnings = append(res.Warnings, fmt.Sprintf("rejected %q: %v", rel, err))
			continue
		}

		srcPath, srcInfo, status, reason := validateSourceIncludePath(canonRepo, rel, cand.wantDir, otherWorktrees)
		switch status {
		case includeSkip:
			res.Skipped = append(res.Skipped, rel)
			continue
		case includeReject:
			res.Rejected = append(res.Rejected, rel)
			res.Warnings = append(res.Warnings, fmt.Sprintf("rejected %q: %s", rel, reason))
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), cowGitQueryTimeout)
		ok, reason := isGitIgnoredAndUntracked(ctx, canonRepo, canonWorkdir, rel)
		cancel()
		if !ok {
			res.Rejected = append(res.Rejected, rel)
			res.Warnings = append(res.Warnings, fmt.Sprintf("rejected %q: %s", rel, reason))
			continue
		}

		status, reason = checkDestinationIncludePath(dstRoot, rel)
		switch status {
		case includeSkip:
			res.Skipped = append(res.Skipped, rel)
			continue
		case includeReject:
			res.Rejected = append(res.Rejected, rel)
			res.Warnings = append(res.Warnings, fmt.Sprintf("rejected %q: %s", rel, reason))
			continue
		}

		parent := path.Dir(rel)
		if parent != "." {
			if err := dstRoot.MkdirAll(parent, 0o755); err != nil {
				res.Rejected = append(res.Rejected, rel)
				res.Warnings = append(res.Warnings, fmt.Sprintf("create parent dir for %q: %v", rel, err))
				continue
			}
		}

		dstParentAbs := canonWorkdir
		if parent != "." {
			dstParentAbs = filepath.Join(canonWorkdir, filepath.FromSlash(parent))
		}
		finalDst := filepath.Join(canonWorkdir, filepath.FromSlash(rel))
		tmpDst := filepath.Join(dstParentAbs, cowTempName(rel))
		removeAllForce(tmpDst)

		cloneCtx, cloneCancel := context.WithTimeout(context.Background(), cowIncludeCloneTimeout)
		cloneErr := cowClonePath(cloneCtx, runtime.GOOS, srcPath, tmpDst)
		cloneCancel()
		if cloneErr != nil {
			removeAllForce(tmpDst)
			res.Warnings = append(res.Warnings, fmt.Sprintf("clone %q: %v", rel, cloneErr))
			continue
		}

		// Re-verify non-overwrite right before atomic rename into place.
		if _, err := dstRoot.Lstat(rel); err == nil {
			removeAllForce(tmpDst)
			res.Skipped = append(res.Skipped, rel)
			continue
		}
		if err := os.Rename(tmpDst, finalDst); err != nil {
			removeAllForce(tmpDst)
			res.Warnings = append(res.Warnings, fmt.Sprintf("place %q: %v", rel, err))
			continue
		}

		res.Cloned = append(res.Cloned, rel)
		if srcInfo.IsDir() {
			clonedDirs = append(clonedDirs, rel+"/")
		}
	}
	return res
}

type includeCheckStatus int

const (
	includeOK includeCheckStatus = iota
	includeSkip
	includeReject
)

func validateSourceIncludePath(canonRepo, rel string, wantDir bool, otherWorktrees []string) (string, os.FileInfo, includeCheckStatus, string) {
	// Walk every ancestor inside canonRepo without following symlinks.
	segs := strings.Split(rel, "/")
	cur := canonRepo
	for i := 0; i < len(segs)-1; i++ {
		cur = filepath.Join(cur, segs[i])
		info, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, includeSkip, ""
		}
		if err != nil {
			return "", nil, includeReject, fmt.Sprintf("stat ancestor %q: %v", strings.Join(segs[:i+1], "/"), err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", nil, includeReject, fmt.Sprintf("ancestor %q is a symlink", strings.Join(segs[:i+1], "/"))
		}
		if !info.IsDir() {
			return "", nil, includeSkip, ""
		}
	}

	srcPath := filepath.Join(canonRepo, filepath.FromSlash(rel))
	if !pathStrictlyWithin(srcPath, canonRepo) {
		return "", nil, includeReject, "path escapes repository boundary"
	}
	info, err := os.Lstat(srcPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, includeSkip, ""
	}
	if err != nil {
		return "", nil, includeReject, fmt.Sprintf("stat source: %v", err)
	}
	mode := info.Mode()
	if wantDir && !info.IsDir() {
		return "", nil, includeSkip, ""
	}
	if !mode.IsRegular() && !info.IsDir() && mode&os.ModeSymlink == 0 {
		return "", nil, includeReject, "not a regular file, directory, or symlink"
	}
	if mode&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(srcPath)
		if err != nil {
			return "", nil, includeReject, fmt.Sprintf("resolve symlink: %v", err)
		}
		if !pathStrictlyWithin(resolved, canonRepo) {
			return "", nil, includeReject, "symlink escapes repository boundary"
		}
	}
	for _, wt := range otherWorktrees {
		if pathWithin(srcPath, wt) || pathWithin(wt, srcPath) {
			return "", nil, includeReject, "path overlaps with another git worktree"
		}
	}
	return srcPath, info, includeOK, ""
}

func checkDestinationIncludePath(dstRoot *os.Root, rel string) (includeCheckStatus, string) {
	segs := strings.Split(rel, "/")
	for i := 0; i < len(segs)-1; i++ {
		anc := strings.Join(segs[:i+1], "/")
		info, err := dstRoot.Lstat(anc)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return includeReject, fmt.Sprintf("destination ancestor %q: %v", anc, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return includeReject, fmt.Sprintf("destination ancestor %q is not a real directory", anc)
		}
	}
	_, err := dstRoot.Lstat(rel)
	if err == nil {
		return includeSkip, ""
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return includeReject, fmt.Sprintf("destination check: %v", err)
	}
	return includeOK, ""
}

func isGitIgnoredAndUntracked(ctx context.Context, repo, workdir, rel string) (bool, string) {
	check := exec.CommandContext(ctx, "git", "-C", repo, "check-ignore", "-q", "--", rel)
	if err := check.Run(); err != nil {
		return false, "path is not gitignored"
	}
	srcTracked, err := exec.CommandContext(ctx, "git", "-C", repo, "ls-files", "-z", "--", rel).Output()
	if err != nil {
		return false, fmt.Sprintf("check tracked files in source repo: %v", err)
	}
	if len(srcTracked) > 0 {
		return false, "path is or contains tracked files in source repo"
	}
	dstTracked, err := exec.CommandContext(ctx, "git", "-C", workdir, "ls-files", "-z", "--", rel).Output()
	if err != nil {
		return false, fmt.Sprintf("check tracked files in target worktree: %v", err)
	}
	if len(dstTracked) > 0 {
		return false, "path is or contains tracked files in target worktree"
	}
	return true, ""
}

func listGitIgnoredEntries(ctx context.Context, repo string) ([]string, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "ls-files", "-z", "--others", "--ignored", "--directory", "--exclude-standard").Output()
	if err != nil {
		return nil, err
	}
	var entries []string
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) > 0 {
			entries = append(entries, string(rec))
		}
	}
	return entries, nil
}

func otherWorktreePaths(ctx context.Context, canonRepo, canonWorkdir string) []string {
	others := []string{canonWorkdir}
	entries, err := listGitWorktrees(ctx, canonRepo)
	if err != nil {
		return others
	}
	for _, e := range entries {
		if e.path == "" {
			continue
		}
		p, err := canonicalDir(e.path)
		if err != nil {
			p = filepath.Clean(e.path)
		}
		if p == canonRepo || slices.Contains(others, p) {
			continue
		}
		others = append(others, p)
	}
	return others
}

func canonicalDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%q is not a directory", real)
	}
	return filepath.Clean(real), nil
}

func pathWithin(target, base string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func pathStrictlyWithin(target, base string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isUnderAnyDir(rel string, dirPrefixes []string) bool {
	for _, prefix := range dirPrefixes {
		if strings.HasPrefix(rel, prefix) {
			return true
		}
	}
	return false
}

func sameFilesystem(a, b string) (same bool, known bool) {
	fiA, err := os.Stat(a)
	if err != nil {
		return false, false
	}
	fiB, err := os.Stat(b)
	if err != nil {
		return false, false
	}
	sa, okA := fiA.Sys().(*syscall.Stat_t)
	sb, okB := fiB.Sys().(*syscall.Stat_t)
	if !okA || !okB {
		return false, false
	}
	return uint64(sa.Dev) == uint64(sb.Dev), true
}

func cowTempName(rel string) string {
	sum := sha256.Sum256([]byte(rel))
	seq := cowTempSeq.Add(1)
	return fmt.Sprintf(".qm-cow-%d-%d-%s", os.Getpid(), seq, hex.EncodeToString(sum[:6]))
}

// cowCloneArgs returns the primary OS-native CoW cp command arguments and an
// optional fallback argv (used on macOS where `cp -c` fails on non-APFS or
// cross-volume copies rather than falling back automatically). Linux has none:
// `cp --reflink=auto` already falls back to a regular copy itself, so a second
// `cp -a` after it fails would only repeat the same copy.
func cowCloneArgs(goos, src, dst string) (primary []string, fallback []string) {
	switch goos {
	case "linux":
		return []string{"--reflink=auto", "-a", "--", src, dst}, nil
	case "darwin":
		return []string{"-c", "-a", "--", src, dst}, []string{"-a", "--", src, dst}
	default:
		return []string{"-a", "--", src, dst}, nil
	}
}

func cowClonePath(ctx context.Context, goos, src, dst string) error {
	primary, fallback := cowCloneArgs(goos, src, dst)
	if err := runCP(ctx, primary); err == nil {
		return nil
	} else if len(fallback) == 0 || ctx.Err() != nil {
		return err
	}
	removeAllForce(dst)
	return runCP(ctx, fallback)
}

func removeAllForce(p string) {
	if err := os.RemoveAll(p); err == nil || !errors.Is(err, fs.ErrPermission) {
		return
	}
	// Make read-only directories removable without following symlinks.
	_ = filepath.WalkDir(p, func(cur string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if info, serr := d.Info(); serr == nil {
				_ = os.Chmod(cur, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
	_ = os.RemoveAll(p)
}

func runCP(ctx context.Context, args []string) error {
	cmd := exec.CommandContext(ctx, "cp", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("cp %s: %v: %s", strings.Join(args[:min(2, len(args))], " "), err, msg)
		}
		return fmt.Errorf("cp: %w", err)
	}
	return nil
}
