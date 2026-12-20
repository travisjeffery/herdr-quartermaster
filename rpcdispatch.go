package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// rpcLaunchArgs reuses model preflight, guard extension and ask configuration.
// Native sessions get a private directory and their exact file on resume.
func rpcLaunchArgs(cfg Config, id string) ([]string, error) {
	role, err := cfg.resolveRole(roleImplementer)
	if err != nil {
		return nil, err
	}
	return rpcLaunchArgsForRole(cfg, id, role)
}

func rpcLaunchArgsForRole(cfg Config, id string, role EffectiveRole) ([]string, error) {
	if err := validateRPCAgentEnv(cfg.Agents["pi"].Env); err != nil {
		return nil, err
	}
	if err := cfg.validateAgentThinking("pi"); err != nil {
		return nil, err
	}
	if role.Thinking != "" && !isValidPiThinkingLevel(role.Thinking) {
		return nil, fmt.Errorf("role %q: invalid pi thinking level %q (want %s)", role.Name, role.Thinking, strings.Join(piThinkingLevels, ", "))
	}
	args := cfg.workerArgs("pi", role)
	for _, a := range args {
		key, _, _ := strings.Cut(a, "=")
		switch key {
		case "--mode", "--print", "-p", "--session", "--session-id", "--session-dir", "--continue", "-c", "--resume", "-r", "--fork", "--no-session", "--quartermaster-control":
			return nil, fmt.Errorf("pi-rpc owns mode/session/control; remove %s from [agents.pi] args", key)
		}
	}
	var extraExt, extraSkills []string
	if role.Name == roleAutoresearch {
		arExt, err := cfg.resolveAutoresearchExtensionInfo()
		if err != nil {
			return nil, err
		}
		extraExt = append(extraExt, arExt.Path)
		if arExt.SkillsDir != "" {
			extraSkills = append(extraSkills, arExt.SkillsDir)
		}
	}
	args, err := cfg.piLaunchForRoleWithSkills(localHost, args, "worker", id, extraExt, extraSkills)
	if err != nil {
		return nil, err
	}
	args = args[:len(args)-2] // piLaunch appends piSessionArgs(id)
	return append(args, "--mode", "rpc"), nil
}

func dispatchRPC(cfg Config, h Herdr, id string, o DispatchOpts) (string, error) {
	if !rpcIDRE.MatchString(id) {
		return "", errors.New("invalid task id")
	}
	if !filepath.IsAbs(stateDir()) {
		return "", errors.New("pi-rpc requires an absolute state directory")
	}
	if len(rpcSocket(id)) > 100 {
		return "", errors.New("RPC socket path too long; use a shorter QUARTERMASTER_STATE_DIR")
	}
	if o.Kind != "" && o.Kind != "pi" {
		return "", errors.New("pi-rpc requires --agent pi")
	}
	if o.Focus {
		return "", errors.New("pi-rpc has no pane; use quartermaster rpc status/output/events")
	}
	bd := Tasks{actor: "pi"}
	b, err := bd.Show(id)
	if err != nil {
		return "", err
	}
	role, err := cfg.resolveRoleForTask(b, o.Role)
	if err != nil {
		return "", err
	}
	if roleUsesNonPiAgent(role) {
		return "", fmt.Errorf("role %q sets agent %q, but pi-rpc requires pi", role.Name, role.Agent)
	}
	if role.Thinking != "" && !isValidPiThinkingLevel(role.Thinking) {
		return "", fmt.Errorf("role %q: invalid pi thinking level %q (want %s)", role.Name, role.Thinking, strings.Join(piThinkingLevels, ", "))
	}
	if b.Status == StatusClosed {
		return "", fmt.Errorf("%s is closed", id)
	}
	if role.Worktree {
		if _, ok := cfg.repoName(b); !ok {
			return "", errors.New("unknown repository label")
		}
	}
	var (
		arExt      AutoresearchExtensionInfo
		arMaxIter  int
		arSpendUSD string
	)
	if role.Name == roleAutoresearch {
		if !role.Worktree {
			return "", fmt.Errorf("role %q requires worktree = true", role.Name)
		}
		if arExt, err = cfg.resolveAutoresearchExtensionInfo(); err != nil {
			return "", err
		}
		if err = validateHarnessDirPreflight(o.HarnessDir); err != nil {
			return "", err
		}
		if arMaxIter, err = cfg.resolveAutoresearchMaxIterations(o.MaxIterations, o.HarnessDir, ""); err != nil {
			return "", err
		}
	}
	host, err := cfg.hostFor(b, o.Host, o.Force)
	if err != nil {
		return "", err
	}
	if host != localHost {
		return "", errors.New("pi-rpc is local only")
	}
	var auto string
	if role.Name == roleAutoresearch {
		auto, arSpendUSD, err = cfg.enforceAutoresearchDispatch(b, o.SpendUSD, o.By)
	} else {
		auto, err = cfg.enforceDispatch(b, role, o.By)
	}
	if err != nil {
		return "", err
	}
	if rpcExists(id) {
		return "", fmt.Errorf("%s already has a pi-rpc reservation; use rpc status or rpc resume (no implicit replay)", id)
	}
	// Tasks plus git's branch/worktree ownership protect existing TUI workers,
	// even when Herdr is absent. Do not adopt or migrate another checkout.
	listed, _ := agentsOnHosts(cfg, h)
	for _, agents := range listed {
		for _, a := range agents {
			if a.Name == agentName(id) {
				return "", fmt.Errorf("%s already has an agent", id)
			}
		}
	}
	roleInstr, err := loadRoleInstructions(role)
	if err != nil {
		return "", err
	}
	args, err := rpcLaunchArgsForRole(cfg, id, role)
	if err != nil {
		return "", err
	}
	lease, err := rpcLease(id)
	if err != nil {
		return "", err
	}
	// serialize both the reservation and creation; release only after durable
	// worker.json, before the detached supervisor takes over the same lease.
	defer lease.Close()
	if rpcExists(id) {
		return "", errors.New("RPC reservation already exists")
	}
	var (
		branch     string
		cwd        string
		repoRef    string
		baseBranch = cfg.BaseBranch
	)
	if role.Worktree {
		repo := cfg.repoFor(b)
		branch = branchFor(cfg.BranchPrefix, b)
		cwd, err = rpcWorktreePath(id)
		if err != nil {
			return "", err
		}
		var baseStartRef string
		baseStartRef, baseBranch = resolveRPCBaseRef(repo, cfg.BaseBranch)
		out, err := exec.Command("git", "-C", repo, "worktree", "add", "--no-track", "-b", branch, cwd, baseStartRef).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("new isolated RPC worktree (existing branches are never adopted): %w: %s", err, out)
		}
	} else {
		cwd, err = ensureRoleDir(id)
		if err != nil {
			return "", fmt.Errorf("role dir for %s: %w", id, err)
		}
		repoRef = cfg.roleRepoRef(b)
	}
	if role.Name == roleAutoresearch {
		if _, _, err = prepareAutoresearchCampaign(cfg, AutoresearchPrepareOpts{
			Task:                id,
			Workdir:             cwd,
			HarnessDir:          o.HarnessDir,
			BaseRef:             baseBranch,
			MaxIterations:       arMaxIter,
			SpendUSD:            arSpendUSD,
			ExtensionPath:       arExt.Path,
			ExtensionSHA256:     arExt.SHA256,
			ExtensionTreeSHA256: arExt.TreeSHA256,
			ExtensionFiles:      arExt.Files,
			FrozenPaths:         o.FrozenPaths,
		}); err != nil {
			return "", fmt.Errorf("prepare autoresearch manifest for %s: %w", id, err)
		}
	}
	w := rpcWorker{Task: id, Cwd: cwd, Branch: branch, Args: args, Role: role.Name}
	if err = rpcSave(filepath.Join(rpcDir(id), "worker.json"), w); err != nil {
		return "", err
	}
	if err = bd.Claim(id); err != nil && b.Status != StatusInProgress {
		return "", err
	}
	if err = setHostLabel(bd, b, localHost); err != nil {
		return "", err
	}
	if err = setRoleLabel(bd, b, role.Name); err != nil {
		return "", err
	}
	if role.Name == roleAutoresearch {
		if !b.HasLabel(autoresearchRunningLabel) {
			if err = bd.SetLabel(id, autoresearchRunningLabel, true); err != nil {
				return "", err
			}
		}
		if cfg.Autoresearch.requireBenchLock() && !b.HasLabel(defaultBenchLockLabel) {
			if err = bd.SetLabel(id, defaultBenchLockLabel, true); err != nil {
				return "", err
			}
		}
	}
	if auto != "" {
		_ = bd.Note(id, auto+" dispatched pi-rpc in "+cwd+" — native local supervisor; no Herdr pane")
	}
	lease.Close()
	if err = startRPCSupervisor(id); err != nil {
		return "", err
	}
	text := workerBrief(cfg, b, role, roleInstr, briefPlan{Branch: branch, Workdir: cwd, RepoRef: repoRef, RPC: true})
	reqID := "brief-" + rpcID()
	if _, err = rpcClient(id, rpcRequest{Op: "prompt", ID: reqID, Text: text}); err != nil {
		return "", fmt.Errorf("worker started; brief request %s may have been delivered: %w", reqID, err)
	}
	if !role.Worktree {
		return fmt.Sprintf("started pi-rpc on %s (role %s, dir %s); request %s", id, role.Name, cwd, reqID), nil
	}
	return fmt.Sprintf("started pi-rpc on %s (branch %s, worktree %s); request %s", id, branch, cwd, reqID), nil
}

// gitOriginDefaultBranch returns the branch name that refs/remotes/origin/HEAD
// points to (e.g. "main" or "master"), or "" when origin/HEAD is absent,
// dangling, or does not point under refs/remotes/origin/.
func gitOriginDefaultBranch(dir string) string {
	out, err := exec.Command("git", "-C", dir, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD").Output()
	if err != nil {
		return ""
	}
	sym := strings.TrimSpace(string(out))
	branch, ok := strings.CutPrefix(sym, "refs/remotes/origin/")
	if !ok || branch == "" || !gitRefExists(dir, "origin/"+branch) {
		return ""
	}
	return branch
}

// resolveBranchBaseRef picks the freshest existing commit ref for a single
// branch name: local branch when it exists and is at or ahead of origin/<branch>
// (or when origin/<branch> is absent), otherwise origin/<branch>.
func resolveBranchBaseRef(dir, branch string) string {
	remoteRef := "origin/" + branch
	hasRemote := gitRefExists(dir, remoteRef)
	hasLocal := gitRefExists(dir, branch)
	switch {
	case hasRemote && hasLocal:
		if exec.Command("git", "-C", dir, "merge-base", "--is-ancestor", remoteRef, branch).Run() == nil {
			return branch
		}
		return remoteRef
	case hasRemote:
		return remoteRef
	case hasLocal:
		return branch
	default:
		return ""
	}
}

func alternateDefaultBranch(branch string) string {
	switch branch {
	case "main":
		return "master"
	case "master":
		return "main"
	default:
		return ""
	}
}

func resolveExplicitRPCBaseRef(repo, base string) (string, string, bool) {
	if !strings.HasPrefix(base, "origin/") && !strings.HasPrefix(base, "refs/") {
		return "", "", false
	}
	if !gitRefExists(repo, base) {
		return "", "", false
	}
	logical := strings.TrimPrefix(base, "origin/")
	logical = strings.TrimPrefix(logical, "refs/remotes/origin/")
	logical = strings.TrimPrefix(logical, "refs/heads/")
	return base, logical, true
}

func resolveRemoteRPCBaseRef(repo, base string) (string, string, bool) {
	if originDefault := gitOriginDefaultBranch(repo); originDefault != "" {
		// Honor an explicit non-standard base_branch (not main/master) when
		// origin carries it; otherwise follow the repo's origin/HEAD.
		if originDefault != base && base != "main" && base != "master" && gitRefExists(repo, "origin/"+base) {
			if ref := resolveBranchBaseRef(repo, base); ref != "" {
				return ref, base, true
			}
		}
		if ref := resolveBranchBaseRef(repo, originDefault); ref != "" {
			return ref, originDefault, true
		}
	}
	if gitRefExists(repo, "origin/"+base) {
		if ref := resolveBranchBaseRef(repo, base); ref != "" {
			return ref, base, true
		}
	}
	if alt := alternateDefaultBranch(base); alt != "" && gitRefExists(repo, "origin/"+alt) {
		if ref := resolveBranchBaseRef(repo, alt); ref != "" {
			return ref, alt, true
		}
	}
	return "", "", false
}

func resolveLocalRPCBaseRef(repo, base string) (string, string, bool) {
	if gitRefExists(repo, base) {
		return base, base, true
	}
	if alt := alternateDefaultBranch(base); alt != "" && gitRefExists(repo, alt) {
		return alt, alt, true
	}
	if gitRefExists(repo, "origin/HEAD") {
		return "origin/HEAD", "origin/HEAD", true
	}
	if out, err := exec.Command("git", "-C", repo, "symbolic-ref", "--quiet", "--short", "HEAD").Output(); err == nil {
		if headBranch := strings.TrimSpace(string(out)); headBranch != "" && gitRefExists(repo, headBranch) {
			return headBranch, headBranch, true
		}
	}
	return "", "", false
}

// resolveRPCBaseRef resolves the start commit-ish and logical base branch name
// for creating a new isolated pi-rpc worktree in repo.
func resolveRPCBaseRef(repo, configuredBase string) (startRef, baseBranch string) {
	base := strings.TrimSpace(configuredBase)
	if base == "" {
		base = "main"
	}
	if ref, logical, ok := resolveExplicitRPCBaseRef(repo, base); ok {
		return ref, logical
	}
	if ref, logical, ok := resolveRemoteRPCBaseRef(repo, base); ok {
		return ref, logical
	}
	if ref, logical, ok := resolveLocalRPCBaseRef(repo, base); ok {
		return ref, logical
	}
	return base, base
}

var startRPCSupervisor = rpcStart

// rpcSupervisorEnv is the environment `quartermaster rpc serve` starts with:
// ours, pinned to our state and config, less the coordinator layer
// variables, since the supervisor serves the worker and not the layer that
// dispatched it.
func rpcSupervisorEnv() []string {
	return append(withoutLayerEnv(os.Environ()), "QUARTERMASTER_STATE_DIR="+stateDir(), "QUARTERMASTER_CONFIG_DIR="+configDir())
}

func rpcStart(id string) error {
	if err := rpcCleanupBarrier(id); err != nil {
		return err
	}
	// A live supervisor is a reconnection, not a launch or another prompt.
	if r, err := rpcClient(id, rpcRequest{Op: "status"}); err == nil && r.Status != nil {
		return nil
	}
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(rpcDir(id), "supervisor.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.Command(bin, "rpc", "serve", id)
	cmd.Env = rpcSupervisorEnv()
	cmd.Stdout, cmd.Stderr = f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.NewTimer(rpcStartupWait())
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return fmt.Errorf("RPC supervisor exited (%v); see %s", err, f.Name())
		case <-deadline.C:
			return fmt.Errorf("RPC startup timed out; inspect %s and rpc status before retrying; no prompt sent", f.Name())
		case <-tick.C:
			if _, err := rpcClient(id, rpcRequest{Op: "status"}); err == nil {
				return nil
			}
		}
	}
}

func canonicalGitPath(dir string, args ...string) (string, error) {
	out, err := adoptionGit(dir, args...)
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(string(out))
	if p == "" {
		return "", fmt.Errorf("empty git %v output", args)
	}
	return filepath.EvalSymlinks(p)
}

// verifyResumeRPCTarget verifies that an unreserved legacy task's existing
// role directory or linked git worktree is intact and unreserved without
// creating, checking out, or modifying any git state or files.
func verifyResumeRPCTarget(cfg Config, b Task, role EffectiveRole, r Resumable) (cwd, branch string, err error) {
	if r.RoleDir != "" {
		wantDir, err := roleDir(b.ID)
		if err != nil {
			return "", "", err
		}
		canonWant, err := filepath.EvalSymlinks(wantDir)
		if err != nil {
			return "", "", fmt.Errorf("role directory %s: %w", wantDir, err)
		}
		cwd, err = filepath.EvalSymlinks(r.RoleDir)
		if err != nil {
			return "", "", fmt.Errorf("role directory %s: %w", r.RoleDir, err)
		}
		if cwd != canonWant {
			return "", "", errors.New("role directory does not match task")
		}
		fi, err := os.Stat(cwd)
		if err != nil || !fi.IsDir() {
			return "", "", fmt.Errorf("role directory unavailable: %s", cwd)
		}
		if rpcReservedPath(cwd) {
			return "", "", errors.New("role directory already reserved by another pi-rpc worker")
		}
		return cwd, "", nil
	}
	if !role.Worktree {
		return "", "", errors.New("role directory missing for worktree=false task")
	}
	if !r.Worktree.Linked || r.Worktree.Prunable || r.Worktree.Path == "" {
		return "", "", errors.New("resume target is not an existing linked worktree")
	}
	if _, ok := cfg.repoName(b); !ok {
		return "", "", errors.New("unknown repository label")
	}
	repo := cfg.repoFor(b)
	canonRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return "", "", fmt.Errorf("repository %s: %w", repo, err)
	}
	cwd, err = filepath.EvalSymlinks(r.Worktree.Path)
	if err != nil {
		return "", "", fmt.Errorf("worktree %s: %w", r.Worktree.Path, err)
	}
	if cwd == canonRepo {
		return "", "", errors.New("refusing to resume in the main repository checkout")
	}
	fi, err := os.Stat(cwd)
	if err != nil || !fi.IsDir() {
		return "", "", fmt.Errorf("worktree unavailable: %s", cwd)
	}
	top, err := canonicalGitPath(cwd, "rev-parse", "--show-toplevel")
	if err != nil || top != cwd {
		return "", "", errors.New("worktree path is not a git worktree root")
	}
	gitDir, err := canonicalGitPath(cwd, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return "", "", err
	}
	commonDir, err := canonicalGitPath(cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", "", err
	}
	if gitDir == commonDir {
		return "", "", errors.New("resume target is not a linked git worktree")
	}
	repoCommon, err := canonicalGitPath(canonRepo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", "", err
	}
	if commonDir != repoCommon {
		return "", "", errors.New("worktree does not belong to the task repository")
	}
	branchOut, err := adoptionGit(cwd, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", "", err
	}
	branch = strings.TrimSpace(string(branchOut))
	if branch == "" {
		return "", "", errors.New("worktree is not on a branch")
	}
	if r.Worktree.Branch != "" {
		if branch != r.Worktree.Branch {
			return "", "", fmt.Errorf("worktree branch %q does not match expected %q", branch, r.Worktree.Branch)
		}
	} else if !onTaskBranch(cfg.BranchPrefix, branch, b) {
		return "", "", errors.New("worktree branch does not belong to task")
	}
	if rpcReservedPath(cwd) {
		return "", "", errors.New("worktree already reserved by another pi-rpc worker")
	}
	return cwd, branch, nil
}

func rpcSessionFileReserved(path string) bool {
	realTarget, err := filepath.EvalSymlinks(path)
	if err != nil {
		realTarget = filepath.Clean(path)
	}
	samePath := func(candidate string) bool {
		if candidate == "" {
			return false
		}
		if p, err := filepath.EvalSymlinks(candidate); err == nil && p == realTarget {
			return true
		}
		return filepath.Clean(candidate) == realTarget
	}
	entries, _ := os.ReadDir(rpcRoot())
	for _, e := range entries {
		if !e.IsDir() || !rpcIDRE.MatchString(e.Name()) {
			continue
		}
		dir := rpcDir(e.Name())
		var st rpcStatus
		if rpcLoad(filepath.Join(dir, "status.json"), &st) == nil && samePath(st.SessionFile) {
			return true
		}
		var w rpcWorker
		if rpcLoad(filepath.Join(dir, "worker.json"), &w) == nil && w.Adoption != nil && samePath(w.Adoption.SessionFile) {
			return true
		}
	}
	return false
}

// discoverResumePiSession finds an unambiguous v3 pi session file for task id
// in canonical directory cwd (honoring a recorded pi shift-handoff session id
// when present). Ambiguous, non-regular, symlinked, or already-reserved files
// return ok=false so resume falls back to a fresh guarded pi-rpc session.
func discoverResumePiSession(id, cwd string) (sessionID, sessionFile string, ok bool) {
	wantID := id
	h, hasShift, err := loadShiftHandoff(id)
	if err != nil {
		// Fail closed to a fresh session rather than resurrecting a pre-shift
		// session when a shift handoff record exists on disk but cannot be read.
		return "", "", false
	}
	if hasShift {
		if h.NextAgent != "" && h.NextAgent != "pi" {
			return "", "", false
		}
		if h.NextSessionID != "" {
			if !adoptionSessionIDMatches(h.NextSessionID, id) {
				return "", "", false
			}
			wantID = h.NextSessionID
		}
	}
	if wantID == "" || strings.ContainsAny(wantID, "/*?[") {
		return "", "", false
	}
	sessRoot, err := filepath.EvalSymlinks(piSessionDir())
	if err != nil {
		return "", "", false
	}
	paths, err := filepath.Glob(filepath.Join(sessRoot, "*", "*_"+wantID+".jsonl"))
	if err != nil || len(paths) == 0 {
		return "", "", false
	}
	var matches []string
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		realP, err := filepath.EvalSymlinks(p)
		if err != nil || realP != p || !inside(realP, sessRoot) {
			continue
		}
		sid, scwd, err := readPiSessionHeader(p)
		if err != nil || sid != wantID {
			continue
		}
		if scwd != cwd {
			canonSCwd, err := filepath.EvalSymlinks(scwd)
			if err != nil || canonSCwd != cwd {
				continue
			}
		}
		matches = append(matches, p)
	}
	if len(matches) != 1 || rpcSessionFileReserved(matches[0]) {
		return "", "", false
	}
	return wantID, matches[0], true
}

// resumeOneRPCLocked resumes an unreserved legacy pi-eligible task onto native
// pi-rpc inside its verified existing worktree or role directory. Caller holds
// lease and defers lease.Close().
func resumeOneRPCLocked(cfg Config, h Herdr, r Resumable, role EffectiveRole, lease *os.File) (string, error) {
	id := r.Task.ID
	if !rpcIDRE.MatchString(id) {
		return "", errors.New("invalid task id")
	}
	if !filepath.IsAbs(stateDir()) {
		return "", errors.New("pi-rpc requires an absolute state directory")
	}
	if len(rpcSocket(id)) > 100 {
		return "", errors.New("RPC socket path too long; use a shorter QUARTERMASTER_STATE_DIR")
	}
	if r.Task.Status == StatusClosed {
		return "", fmt.Errorf("%s is closed", id)
	}
	if roleUsesNonPiAgent(role) {
		return "", fmt.Errorf("role %q sets agent %q, but pi-rpc requires pi", role.Name, role.Agent)
	}
	if err := rpcCleanupBarrier(id); err != nil {
		return "", err
	}
	prev, err := rpcPreviousStatus(id)
	if err != nil {
		return "", err
	}
	if prev.SessionFile != "" || prev.SessionID != "" {
		return "", errors.New("orphaned saved status exists without worker.json; inspect before resuming")
	}
	cwd, branch, err := verifyResumeRPCTarget(cfg, r.Task, role, r)
	if err != nil {
		return "", err
	}
	if role.Name == roleAutoresearch {
		if !role.Worktree {
			return "", fmt.Errorf("role %q requires worktree = true", role.Name)
		}
		if _, _, err := loadAutoresearchManifest(id); err != nil {
			return "", fmt.Errorf("autoresearch manifest for %s: %w", id, err)
		}
	}
	if h.bin != "" {
		agents, complete, err := h.observedAgents()
		if err != nil {
			return "", err
		}
		if !complete {
			return "", errors.New("herdr agent listing unavailable; refusing to assume legacy workers exited")
		}
		for _, a := range agents {
			if a.Name == agentName(id) {
				return "", fmt.Errorf("%s already has an agent", id)
			}
			if a.Cwd != "" {
				if acwd, err := filepath.EvalSymlinks(a.Cwd); err == nil && acwd == cwd {
					return "", fmt.Errorf("another live agent (%s) occupies %s", a.Name, cwd)
				}
			}
		}
	}
	args, err := rpcLaunchArgsForRole(cfg, id, role)
	if err != nil {
		return "", err
	}
	sessionID, sessionFile, reusedSession := discoverResumePiSession(id, cwd)
	statusPath := filepath.Join(rpcDir(id), "status.json")
	if reusedSession {
		seed := rpcStatus{
			Task:        id,
			Phase:       "stopped",
			SessionID:   sessionID,
			SessionFile: sessionFile,
			Updated:     time.Now(),
		}
		if err := rpcSave(statusPath, seed); err != nil {
			return "", err
		}
	}
	w := rpcWorker{Task: id, Cwd: cwd, Branch: branch, Args: args, Role: role.Name}
	if err := rpcSave(filepath.Join(rpcDir(id), "worker.json"), w); err != nil {
		if reusedSession {
			_ = os.Remove(statusPath)
		}
		return "", err
	}
	lease.Close()
	if err := startRPCSupervisor(id); err != nil {
		return "", err
	}
	text := resumePrompt(id) + rpcTransportBrief
	reqID := "resume-" + rpcID()
	if _, err := rpcClient(id, rpcRequest{Op: "prompt", ID: reqID, Text: text}); err != nil {
		return "", fmt.Errorf("worker started; resume prompt request %s may have been delivered: %w", reqID, err)
	}
	sessionNote := "fresh session"
	if reusedSession {
		sessionNote = "saved session " + sessionID
	}
	if branch == "" {
		return fmt.Sprintf("resumed pi-rpc on %s (role %s, dir %s, %s); request %s", id, role.Name, cwd, sessionNote, reqID), nil
	}
	return fmt.Sprintf("resumed pi-rpc on %s (branch %s, worktree %s, %s); request %s", id, branch, cwd, sessionNote, reqID), nil
}

func rpcResume(cfg Config, id, by string) (string, error) {
	if !rpcExists(id) {
		return "", errors.New("no native RPC worker reservation")
	}
	if r, err := rpcClient(id, rpcRequest{Op: "status"}); err == nil && r.Status != nil {
		if r.Status.Phase == "stopping" {
			return "", errors.New("worker still owns its session while stopping; inspect, do not restart or replay")
		}
		// A recovered first start that's up but still unprompted — the
		// resume that started it died before briefing it, say — falls
		// through, so this resume finishes the job under the same locks.
		if !r.Status.Unprompted {
			return fmt.Sprintf("reconnected to %s (%s); no prompt sent", id, r.Status.Phase), nil
		}
	}
	b, err := (Tasks{}).Show(id)
	if err != nil {
		return "", err
	}
	if b.Status == StatusClosed {
		return "", errors.New("task is closed")
	}
	if err = rpcCleanupBarrier(id); err != nil {
		return "", err
	}
	suspendLock, err := rpcAcquireSuspendLock(id)
	if err != nil {
		return "", err
	}
	defer suspendLock.Close()
	if susp, ok, sErr := rpcLoadSuspend(id); sErr != nil {
		return "", sErr
	} else if ok {
		switch susp.State {
		case rpcSuspendStateSuspending:
			return "", errors.New("hibernation did not complete; inspect suspend.json and status.json before resuming")
		case rpcSuspendStateResuming:
			return "", errors.New("wake/resume already in progress or interrupted; reconcile with rpc wake or inspect suspend.json and requests/")
		case rpcSuspendStateSuspended:
			return "", fmt.Errorf("worker is suspended at a needs_me wait boundary [%s]; use quartermaster rpc wake %s once a matching answer receipt lands", susp.WaitQuestionHash, id)
		}
	}
	auto, err := cfg.enforce(b, "resume", by)
	if err != nil {
		return "", err
	}
	if err = startRPCSupervisor(id); err != nil {
		return "", err
	}
	// A worker whose first start died before any prompt comes up fresh with
	// no brief (rpcfirststart.go). Finishing the interrupted dispatch is
	// resume's job here; telling it to "continue" a conversation it never
	// had wouldn't recover anything.
	if r, err := rpcClient(id, rpcRequest{Op: "status"}); err == nil && r.Status != nil && r.Status.Unprompted {
		if r.Status.Phase != "idle" {
			return fmt.Sprintf("started %s fresh — its first start died before any prompt — but it's %s, so no brief was sent; inspect rpc status/events", id, r.Status.Phase), nil
		}
		msg, err := rpcBriefRecoveredWorker(cfg, b)
		if err != nil {
			return "", err
		}
		if auto != "" {
			_ = (Tasks{}).Note(id, auto+" "+msg)
		}
		return msg, nil
	}
	if auto != "" {
		_ = (Tasks{}).Note(id, auto+" resumed saved pi-rpc conversation; in-flight work and queued prompts not replayed")
	}
	return "resumed " + id + " from saved session; inspect receipts/events, then tell it explicitly what to continue", nil
}

func rpcAssistantText(raw []byte) string {
	var e struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	var text strings.Builder
	if json.Unmarshal(raw, &e) == nil && e.Type == "message_end" && e.Message.Role == "assistant" {
		for _, c := range e.Message.Content {
			if c.Type == "text" {
				text.WriteString(c.Text)
				text.WriteByte('\n')
			}
		}
	}
	return text.String()
}

// renderRPCStatus is `rpc status` for a person: whether the worker is
// working, since when, and what to run when it isn't healthy. Pids, session
// files, generations and exact stamps stay in --json, which is what the
// tooling that polls a supervisor reads.
func renderRPCStatus(id string, st rpcStatus, now time.Time) string {
	var b strings.Builder
	head := id + ": "
	switch st.Phase {
	case "working":
		head += "working"
		if !st.RunStarted.IsZero() {
			head += ", this run started " + ago(st.RunStarted, now)
		}
	case "idle":
		head += "idle"
		if !st.RunEnded.IsZero() {
			head += ", last run finished " + ago(st.RunEnded, now)
		}
	case "starting", "stopping":
		head += st.Phase
	case "parked":
		head += "parked, not yet activated"
	case "suspended":
		head += "suspended while it waits"
		if st.Suspended != nil && !st.Suspended.SuspendedAt.IsZero() {
			head += " (since " + ago(st.Suspended.SuspendedAt, now) + ")"
		}
	case "stopped":
		head += "stopped"
		if !st.Updated.IsZero() {
			head += " " + ago(st.Updated, now)
		}
	case "disconnected":
		head += "not answering"
	case "blocked":
		head += "blocked on the operator"
	case "failed":
		head += "failed"
	default:
		head += st.Phase
	}
	if st.Model != "" && (st.Phase == "working" || st.Phase == "idle") {
		head += " · " + st.Model
	}
	fmt.Fprintln(&b, head)
	if st.Phase == "working" && st.Current != "" && st.Current != "agent run" {
		fmt.Fprintln(&b, "  "+oneLine(st.Current))
	}
	if st.Error != "" {
		fmt.Fprintln(&b, "  "+plainStamps(oneLine(st.Error), now))
	}
	switch st.Phase {
	case "parked":
		fmt.Fprintf(&b, "  `quartermaster rpc activate %s` unparks it\n", id)
	case "stopped", "disconnected", "failed":
		fmt.Fprintf(&b, "  `quartermaster rpc resume %s` restarts it from its saved session; `quartermaster rpc status %s --json` has the full record\n", id, id)
	case "blocked":
		fmt.Fprintf(&b, "  `quartermaster rpc events %s` shows what it asked\n", id)
	case "suspended":
		fmt.Fprintln(&b, "  it wakes on its own when what it waits on is settled")
	}
	return b.String()
}

// rpcCmd is deliberately bounded: no raw command forwarding, session
// switching, arbitrary shell execution, or approval responses.
func rpcCmd(cfg Config, pos []string, by string, out io.Writer) error {
	return rpcCmdJSON(cfg, pos, by, false, out)
}

// rpcCmdJSON is rpcCmd with the caller's --json. Only `status` has a human
// rendering: receipt, fork-status, inspect, history and the rest are a
// bounded agent protocol whose readers need the exact record, so they stay
// JSON either way.
func rpcCmdJSON(cfg Config, pos []string, by string, asJSON bool, out io.Writer) error {
	if len(pos) < 2 {
		return errors.New("usage: quartermaster rpc view|inspect|history|feed|status|output|events|receipt|tell|steer|fork|fork-status|cancel|stop|stop-graceful|suspend|suspend-status|wake|resume|retain|cleanup <task> [arguments]")
	}
	op, id := pos[0], pos[1]
	if !rpcIDRE.MatchString(id) {
		return errors.New("invalid task id")
	}
	switch op {
	case "view":
		return runRPCView(id, "", nil)
	case "inspect":
		v, err := rpcViewStatus(id)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(v)
	case "history", "feed":
		if len(pos) > 3 {
			return errors.New("usage: rpc history|feed <task> [cursor]")
		}
		cursor := ""
		if len(pos) == 3 {
			cursor = pos[2]
		}
		source := "history"
		if op == "feed" {
			source = "events"
		}
		p, err := rpcViewRead(id, source, cursor)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(p)
	case "handoff-prepare", "handoff":
		msg, err := rpcHandoffCmd(cfg, cfg.herdrOn(newHerdr(), localHost), pos, by)
		if msg != "" {
			fmt.Fprintln(out, msg)
		}
		return err
	case "prepare", "adopt":
		msg, err := rpcAdoptionCmd(cfg, cfg.herdrOn(newHerdr(), localHost), pos, by)
		if msg != "" {
			fmt.Fprintln(out, msg)
		}
		return err
	case "fork", "fork-status":
		return rpcForkCmd(cfg, pos, by, out)
	case "serve":
		return rpcServe(cfg, id)
	case "resume":
		msg, err := rpcResume(cfg, id, by)
		if msg != "" {
			fmt.Fprintln(out, msg)
		}
		return err
	case "events", "output":
		f, err := os.Open(filepath.Join(rpcDir(id), "events.jsonl"))
		if err != nil {
			return err
		}
		defer f.Close()
		if op == "events" {
			_, err = io.Copy(out, f)
			return err
		}
		// Only authoritative completed assistant messages, not duplicate deltas.
		err = readRPCLog(f, func(raw []byte) error {
			var gap rpcLogGap
			if json.Unmarshal(raw, &gap) == nil && gap.Type == rpcRetentionGap {
				_, err := fmt.Fprintf(out, "[GAP: retention removed %d records (%d bytes); saved session and receipts retained]\n", gap.Records, gap.Bytes)
				return err
			}
			_, err := io.WriteString(out, rpcAssistantText(raw))
			return err
		})
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		return err
	case "status":
		r, err := rpcClient(id, rpcRequest{Op: op})
		if err != nil {
			var st rpcStatus
			if loadErr := rpcLoad(filepath.Join(rpcDir(id), "status.json"), &st); loadErr != nil {
				return err
			}
			if susp, ok, sErr := rpcLoadSuspend(id); sErr == nil && ok && susp.State == rpcSuspendStateSuspended &&
				st.Phase == "stopped" && st.GracefulStopRequested && st.ChildPID == 0 && st.SessionID == susp.SessionID && st.SessionFile == susp.SessionPath && rpcLeaseFree(id) {
				st.Phase = "suspended"
				st.Error = ""
				st.Suspended = susp.summary()
			} else {
				st.Phase = "disconnected"
				st.Error = "supervisor unreachable; saved status only; use rpc resume, never replay uncertain requests"
			}
			r = rpcReply{OK: true, Status: &st}
		}
		if asJSON || r.Status == nil {
			return json.NewEncoder(out).Encode(r)
		}
		_, err = io.WriteString(out, renderRPCStatus(id, *r.Status, time.Now()))
		return err
	case "suspend-status":
		if len(pos) != 2 {
			return errors.New("usage: rpc suspend-status <task>")
		}
		info, err := rpcSuspendStatus(id)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(info)
	case "suspend":
		if len(pos) != 2 {
			return errors.New("usage: rpc suspend <task>")
		}
		b, err := (Tasks{}).Show(id)
		if err != nil {
			return err
		}
		if _, err := cfg.enforce(b, "resume", by); err != nil {
			return err
		}
		rec, err := rpcSuspend(defaultRPCSuspendEnv(cfg), id)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(rec)
	case "wake":
		if len(pos) != 2 {
			return errors.New("usage: rpc wake <task>")
		}
		b, err := (Tasks{}).Show(id)
		if err != nil {
			return err
		}
		if _, err := cfg.enforce(b, "resume", by); err != nil {
			return err
		}
		rec, woke, err := rpcWakeFromInbox(defaultRPCSuspendEnv(cfg), id)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(struct {
			OK     bool              `json:"ok"`
			Woke   bool              `json:"woke"`
			Record *rpcSuspendRecord `json:"record"`
		}{OK: true, Woke: woke, Record: rec})
	case "receipt":
		if len(pos) != 3 || !rpcIDRE.MatchString(pos[2]) {
			return errors.New("receipt needs request-id")
		}
		var r rpcReceipt
		if err := rpcLoad(filepath.Join(rpcDir(id), "requests", pos[2]+".json"), &r); err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(r)
	case "tell", "steer":
		if len(pos) != 4 {
			return errors.New("usage: quartermaster rpc tell|steer <task> <request-id> <text>")
		}
		var r rpcReply
		var err error
		if op == "steer" {
			r, err = rpcSteerCmd(cfg, id, pos[2], pos[3], by)
		} else {
			r, err = rpcClient(id, rpcRequest{Op: "prompt", ID: pos[2], Text: pos[3]})
		}
		if err != nil {
			return err
		}
		if err := json.NewEncoder(out).Encode(r); err != nil {
			return err
		}
		if r.Receipt == nil || r.Receipt.State != "accepted" {
			return errors.New("request unresolved or rejected; inspect receipt/events, not replayed")
		}
		return nil
	case "activate", "cancel", "stop", "stop-graceful":
		if len(pos) != 2 {
			return errors.New("usage: rpc activate|cancel|stop|stop-graceful <task>")
		}
		b, err := (Tasks{}).Show(id)
		if err != nil {
			return err
		}
		auto, err := cfg.enforce(b, "resume", by)
		if err != nil {
			return err
		} // local process control is routine
		var r rpcReply
		if op == "stop-graceful" {
			if auto != "" {
				_ = (Tasks{}).Note(id, auto+" pi-rpc stop-graceful attempt; timeout/disconnection is not proof of refusal or exit, inspect status")
			}
			r, err = rpcGracefulStop(id, 5*time.Second)
		} else {
			r, err = rpcClient(id, rpcRequest{Op: op})
		}
		if err != nil {
			return err
		}
		if auto != "" {
			_ = (Tasks{}).Note(id, auto+" pi-rpc "+op)
		}
		return json.NewEncoder(out).Encode(r)
	}
	return errors.New("unknown rpc command")
}

// `quartermaster rpc`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "rpc", documented: true, Run: func(env commandEnv, args []string) error {
		cfg := env.Cfg
		args, all := rpcExtractAll(args)
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		if all && (len(pos) != 1 || pos[0] != "cleanup") {
			return errors.New("usage: rpc cleanup --all [--yes] [--json] (--all takes no task, and no other rpc command has it)")
		}
		if len(pos) > 0 && (pos[0] == "retain" || pos[0] == "cleanup") {
			if *g.force {
				return errors.New("RPC maintenance has no force override")
			}
			if all {
				if *g.maxBytes != 0 {
					return errors.New("--max-bytes is only for rpc retain")
				}
				return rpcCleanupAllCmd(cfg, *g.by, *g.yes, *g.jsonFlag, os.Stdout)
			}
			return rpcMaintenanceCmd(cfg, pos, *g.by, *g.yes, *g.maxBytes, os.Stdout)
		}
		return rpcCmdJSON(cfg, pos, *g.by, *g.jsonFlag, os.Stdout)
	}})
}
