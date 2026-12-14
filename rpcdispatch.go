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
	if err := cfg.validateAgentThinking("pi"); err != nil {
		return nil, err
	}
	if role.Thinking != "" && !isValidPiThinkingLevel(role.Thinking) {
		return nil, fmt.Errorf("role %q: invalid pi thinking level %q (want %s)", role.Name, role.Thinking, strings.Join(piThinkingLevels, ", "))
	}
	args := cfg.workerArgs("pi", false, role)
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
		return "", errors.New("invalid bead id")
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
	bd := Beads{actor: "pi"}
	b, err := bd.Show(id)
	if err != nil {
		return "", err
	}
	role, err := cfg.resolveRoleForBead(b, o.Role)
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
	// Beads plus git's branch/worktree ownership protect existing TUI workers,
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
		cwd = filepath.Join(rpcDir(id), "worktree")
		cwd, err = filepath.Abs(cwd)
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
		if rn, ok := cfg.repoName(b); ok {
			if rn != "" {
				repoRef = cfg.Repos[rn]
			} else {
				repoRef = cfg.Repo
			}
		}
	}
	if role.Name == roleAutoresearch {
		if _, _, err = prepareAutoresearchCampaign(cfg, AutoresearchPrepareOpts{
			Bead:                id,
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
	w := rpcWorker{Bead: id, Cwd: cwd, Branch: branch, Args: args}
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
	text := briefForRoleWithForge(b, role, branch, cwd, repoRef, cfg.linearKey(b), readInstructions(), roleInstr, cfg.repoUsesGitHub(cfg.repoFor(b)))
	text += "\nTransport: native pi RPC, no Herdr pane. Do not run herdr commands. Inspect with quartermaster rpc status/output/events; use quartermaster tell for follow-ups.\n"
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
	cmd.Env = append(os.Environ(), "QUARTERMASTER_STATE_DIR="+stateDir(), "QUARTERMASTER_CONFIG_DIR="+configDir())
	cmd.Stdout, cmd.Stderr = f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.NewTimer(35 * time.Second)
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

func rpcResume(cfg Config, id, by string) (string, error) {
	if !rpcExists(id) {
		return "", errors.New("no native RPC worker reservation")
	}
	if r, err := rpcClient(id, rpcRequest{Op: "status"}); err == nil && r.Status != nil {
		if r.Status.Phase == "stopping" {
			return "", errors.New("worker still owns its session while stopping; inspect, do not restart or replay")
		}
		return fmt.Sprintf("reconnected to %s (%s); no prompt sent", id, r.Status.Phase), nil
	}
	b, err := (Beads{}).Show(id)
	if err != nil {
		return "", err
	}
	if b.Status == StatusClosed {
		return "", errors.New("bead is closed")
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
	if err = rpcStart(id); err != nil {
		return "", err
	}
	if auto != "" {
		_ = (Beads{}).Note(id, auto+" resumed saved pi-rpc conversation; in-flight work and queued prompts not replayed")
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

// rpcCmd is deliberately bounded: no raw command forwarding, session
// switching, arbitrary shell execution, or approval responses.
func rpcCmd(cfg Config, pos []string, by string, out io.Writer) error {
	if len(pos) < 2 {
		return errors.New("usage: quartermaster rpc view|inspect|history|feed|status|output|events|receipt|tell|steer|fork|fork-status|cancel|stop|stop-graceful|suspend|suspend-status|wake|resume|retain|cleanup <bead> [arguments]")
	}
	op, id := pos[0], pos[1]
	if !rpcIDRE.MatchString(id) {
		return errors.New("invalid bead id")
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
			return errors.New("usage: rpc history|feed <bead> [cursor]")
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
		return json.NewEncoder(out).Encode(r)
	case "suspend-status":
		if len(pos) != 2 {
			return errors.New("usage: rpc suspend-status <bead>")
		}
		info, err := rpcSuspendStatus(id)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(info)
	case "suspend":
		if len(pos) != 2 {
			return errors.New("usage: rpc suspend <bead>")
		}
		b, err := (Beads{}).Show(id)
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
			return errors.New("usage: rpc wake <bead>")
		}
		b, err := (Beads{}).Show(id)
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
			return errors.New("usage: quartermaster rpc tell|steer <bead> <request-id> <text>")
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
			return errors.New("usage: rpc activate|cancel|stop|stop-graceful <bead>")
		}
		b, err := (Beads{}).Show(id)
		if err != nil {
			return err
		}
		auto, err := cfg.enforce(b, "resume", by)
		if err != nil {
			return err
		} // local process control is class 3
		var r rpcReply
		if op == "stop-graceful" {
			if auto != "" {
				_ = (Beads{}).Note(id, auto+" pi-rpc stop-graceful attempt; timeout/disconnection is not proof of refusal or exit, inspect status")
			}
			r, err = rpcGracefulStop(id, 5*time.Second)
		} else {
			r, err = rpcClient(id, rpcRequest{Op: op})
		}
		if err != nil {
			return err
		}
		if auto != "" {
			_ = (Beads{}).Note(id, auto+" pi-rpc "+op)
		}
		return json.NewEncoder(out).Encode(r)
	}
	return errors.New("unknown rpc command")
}
