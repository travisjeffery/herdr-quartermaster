package main

// Adoption is deliberately pi-to-pi and local. It never kills a process,
// closes a pane, claims a task, guesses a session, or sends a model prompt.
// Prepare reserves before an operator stops the old worker. Adopt proves the
// saved owner is gone and the checkout unchanged before starting parked RPC.
import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type rpcAdoption struct {
	Source      Agent           `json:"source"`
	Task        Task            `json:"bead_snapshot"` // compat: phase B (#434)
	PIDs        []int           `json:"old_pids"`
	Owners      []adoptionOwner `json:"old_process_identities"`
	ShellPID    int             `json:"shell_pid"`
	Shell       adoptionOwner   `json:"shell_identity"`
	Digest      string          `json:"checkout_digest"`
	GitStatus   string          `json:"git_status"`
	GuardEnv    string          `json:"guard_environment_hash"`
	SessionID   string          `json:"session_id"`
	SessionFile string          `json:"session_file"`
	SessionHash string          `json:"session_prefix_hash"`
	SessionSize int64           `json:"session_prefix_bytes"`
	Prepared    time.Time       `json:"prepared"`
	Ready       bool            `json:"ready"`     // intent to attempt the handoff
	Completed   bool            `json:"completed"` // exact session verified under the supervisor lease
}

// Shared by every managed legacy delivery; prepare takes it exclusively.
// Nonblocking acquisition refuses contention rather than enqueueing a prompt
// that might land after the old worker has been checkpointed.
func adoptionAdmission(exclusive bool) (*os.File, error) {
	if err := rpcPrivateDir(rpcRoot()); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(rpcRoot(), "admission"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("migration/delivery admission busy; retry after the current operation settles")
	}
	return f, nil
}

func rpcParkPath(id string) string { return filepath.Join(rpcDir(id), "parked") }
func rpcParked(id string) bool {
	_, err := os.Stat(rpcParkPath(id))
	return !errors.Is(err, os.ErrNotExist) // unreadable is not permission to run
}

// Raw Herdr listing is required here: native fallback on a failed Herdr call
// must not be interpreted as proof that the old TUI owner disappeared.
func adoptionAgents(h Herdr) ([]Agent, error) {
	res, err := h.call(callTimeout, "agent", "list")
	if err != nil {
		return nil, err
	}
	var out struct {
		Agents []Agent `json:"agents"`
	}
	err = json.Unmarshal(res, &out)
	return out.Agents, err
}

type adoptionProcess struct {
	PID  int      `json:"pid"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}
type adoptionProcessInfo struct {
	ShellPID int               `json:"shell_pid"`
	Procs    []adoptionProcess `json:"foreground_processes"`
}

func adoptionProcesses(h Herdr, pane string) (adoptionProcessInfo, error) {
	res, err := h.call(callTimeout, "pane", "process-info", "--pane", pane)
	var out struct {
		Info adoptionProcessInfo `json:"process_info"`
	}
	if err == nil {
		err = json.Unmarshal(res, &out)
	}
	return out.Info, err
}

func adoptionGit(cwd string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", cwd}, args...)...)
	// Status must not refresh the index while taking a checkpoint.
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %v: %w", args, err)
	}
	return out, nil
}

const maxCheckoutDigestDepth = 16

// Include both index and working changes (even when they cancel each other),
// plus untracked bytes, names, modes, and initialized submodules up to bounded
// depth. No checkout/reset/stash is performed.
func adoptionDigest(cwd string) (string, string, error) {
	branch, err := adoptionGit(cwd, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", "", err
	}
	digest, err := checkoutDigest(cwd, maxCheckoutDigestDepth)
	return strings.TrimSpace(string(branch)), digest, err
}

func handoffDigest(cwd string) (string, string, error) {
	branch, err := adoptionGit(cwd, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return "", "", err
	}
	digest, err := checkoutDigest(cwd, maxCheckoutDigestDepth)
	return strings.TrimSpace(string(branch)), digest, err
}

// Fingerprints tracked/untracked checkout state and initialized submodules
// (including detached HEADs) up to depth levels of nesting.
func checkoutDigest(cwd string, depth int) (string, error) {
	index, err := adoptionGit(cwd, "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	submodules := map[string]bool{}
	for _, entry := range strings.Split(string(index), "\x00") {
		if strings.HasPrefix(entry, "160000 ") {
			if depth <= 0 {
				return "", errors.New("submodule nesting limit exceeded; preserve worker")
			}
			_, name, ok := strings.Cut(entry, "\t")
			if !ok || name == "" || filepath.IsAbs(name) || filepath.Clean(name) == "." || !inside(filepath.Join(cwd, name), cwd) {
				return "", errors.New("invalid submodule index entry")
			}
			submodules[name] = true
		}
	}
	hash := sha256.New()
	fmt.Fprintf(hash, "%d:", len(index))
	hash.Write(index)
	for _, args := range [][]string{{"rev-parse", "HEAD"}, {"status", "--porcelain=v1", "-z", "--untracked-files=all"}, {"diff", "--no-ext-diff", "--no-textconv", "--binary", "HEAD"}, {"diff", "--no-ext-diff", "--no-textconv", "--binary", "--cached"}} {
		b, err := adoptionGit(cwd, args...)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(hash, "%d:", len(b))
		hash.Write(b)
	}
	names, err := adoptionGit(cwd, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	for _, name := range strings.Split(string(names), "\x00") {
		if name == "" {
			continue
		}
		p := filepath.Join(cwd, name)
		fi, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(hash, "%d:%s:missing:", len(name), name)
			continue
		}
		if err != nil {
			return "", err
		}
		fmt.Fprintf(hash, "%d:%s:%s:%d:", len(name), name, fi.Mode(), fi.Size())
		switch {
		case submodules[name] && fi.IsDir():
			if _, err := os.Lstat(filepath.Join(p, ".git")); errors.Is(err, os.ErrNotExist) {
				entries, err := os.ReadDir(p)
				if err != nil {
					return "", err
				}
				if len(entries) != 0 {
					return "", fmt.Errorf("uninitialized submodule %s is not empty", name)
				}
				hash.Write([]byte("uninitialized"))
			} else if err != nil {
				return "", err
			} else {
				sum, err := checkoutDigest(p, depth-1)
				if err != nil {
					return "", err
				}
				hash.Write([]byte(sum))
			}
		case fi.Mode().IsRegular():
			f, err := os.Open(p)
			if err != nil {
				return "", err
			}
			_, err = io.Copy(hash, f)
			f.Close()
			if err != nil {
				return "", err
			}
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return "", err
			}
			hash.Write([]byte(target))
		default:
			return "", fmt.Errorf("unsupported checkout file %s", name)
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func readPiSessionHeader(path string) (id, cwd string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	var header struct {
		Type    string
		Version int
		ID      string
		Cwd     string
	}
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err != nil {
		return "", "", err
	}
	if err = json.Unmarshal(line, &header); err != nil {
		return "", "", err
	}
	if header.Type != "session" || header.Version != 3 || header.ID == "" || header.Cwd == "" {
		return "", "", errors.New("requires a v3 pi session with the exact worktree cwd")
	}
	return header.ID, header.Cwd, nil
}

func adoptionSession(path, cwd string) (string, int64, string, error) {
	sid, scwd, err := readPiSessionHeader(path)
	if err != nil {
		return "", 0, "", err
	}
	if scwd != cwd {
		return "", 0, "", errors.New("requires a v3 pi session with the exact worktree cwd")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, "", err
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, f)
	return sid, n, fmt.Sprintf("%x", hash.Sum(nil)), err
}
func adoptionPrefix(a *rpcAdoption) error {
	f, err := os.Open(a.SessionFile)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	n, err := io.CopyN(hash, f, a.SessionSize)
	if err != nil || n != a.SessionSize || fmt.Sprintf("%x", hash.Sum(nil)) != a.SessionHash {
		return errors.New("saved session history changed or was truncated")
	}
	return nil
}

// Linux /proc is required for this first bounded adoption path. Capture all
// descendants, including in-flight shell/tool processes, before stopping.
// Do not silently drop an environment-selected agent directory, hook set, or
// quartermaster binary path. Hash only configuration selectors, never persist
// environment credentials. Track presence separately from empty values so an
// unset variable (such as QUARTERMASTER_PI_BASH_HOOKS, which enables the
// default bash safety hooks) never hashes equal to an explicit empty override
// (QUARTERMASTER_PI_BASH_HOOKS=, which disables all bash hooks).
func adoptionGuardEnv(env []string) string {
	keys := []string{
		"HOME",
		"XDG_CONFIG_HOME",
		"PI_CODING_AGENT_DIR",
		"PI_CODING_AGENT_SESSION_DIR",
		"QUARTERMASTER_PI_BASH_HOOKS",
		"QUARTERMASTER_BIN",
	}
	present := map[string]bool{}
	values := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		present[k] = true
		values[k] = v
	}
	hash := sha256.New()
	for _, k := range keys {
		if present[k] {
			fmt.Fprintf(hash, "%s=1:%s\x00", k, values[k])
		} else {
			fmt.Fprintf(hash, "%s=0:\x00", k)
		}
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func adoptionEnvValue(env []string, key string) string {
	var val string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && k == key {
			val = v
		}
	}
	return val
}

// adoptionSessionIDMatches accepts the task's own session id or a valid
// shift-handoff session id (<task>-shift-<positive-int>).
func adoptionSessionIDMatches(sid, taskID string) bool {
	if taskID == "" || sid == "" {
		return false
	}
	if sid == taskID {
		return true
	}
	rest, ok := strings.CutPrefix(sid, taskID+"-shift-")
	if !ok || len(rest) == 0 || rest[0] == '0' {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(rest)
	return err == nil && n > 0
}

// isNodeRewrittenPiArgv reports the bare Linux process title ["pi"] produced
// when Node.js assigns process.title = "pi" and overwrites /proc/<pid>/cmdline.
func isNodeRewrittenPiArgv(argv []string) bool {
	return len(argv) == 1 && argv[0] == "pi"
}

// isPiRuntimeExe reports whether a /proc/<pid>/exe target is a plausible pi
// runtime binary (node/nodejs/bun/deno/pi), rejecting shells and other tools.
func isPiRuntimeExe(exe string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSuffix(exe, " (deleted)")))
	switch base {
	case "pi", "node", "nodejs", "bun", "deno":
		return true
	}
	if rest, ok := strings.CutPrefix(base, "node"); ok && rest != "" {
		rest = strings.TrimPrefix(rest, "-")
		if rest == "" {
			return false
		}
		for i := 0; i < len(rest); i++ {
			c := rest[i]
			if (c < '0' || c > '9') && c != '.' {
				return false
			}
		}
		return true
	}
	return false
}

// sameCanonicalPath compares two paths, resolving symlinks on both sides when
// possible and falling back to raw string equality otherwise.
func sameCanonicalPath(a, b string) bool {
	if a == b {
		return true
	}
	ca, errA := filepath.EvalSymlinks(a)
	cb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ca == cb
}

func verifyAdoptionGuardProcess(source Agent, pid int, pids []int, sid string, rewrittenArgv bool) (piControl, error) {
	if rewrittenArgv {
		exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if err != nil || !isPiRuntimeExe(exe) {
			return piControl{}, errors.New("source process executable is not a pi runtime; preserve worker")
		}
	}
	c, ok := piControlFor(source.Name)
	if !ok {
		return piControl{}, errors.New("source guard socket unavailable")
	}
	ping, peerPID, peerUID, peerOK, err := c.callWithPeer(piRequest{Op: "ping"})
	if err != nil || !ping.Idle {
		return piControl{}, errors.New("source guard cannot confirm idle")
	}
	if rewrittenArgv {
		if !peerOK || peerPID <= 0 || peerUID != uint32(os.Getuid()) || !slices.Contains(pids, peerPID) {
			return piControl{}, errors.New("source guard socket does not belong to the foreground pi process; preserve worker")
		}
		if ping.PID != 0 && !slices.Contains(pids, ping.PID) {
			return piControl{}, errors.New("source guard reported unexpected pid; preserve worker")
		}
	}
	if ping.SessionID != "" && ping.SessionID != sid {
		return piControl{}, errors.New("source guard session id differs from session file; preserve worker")
	}
	if ping.SessionFile != "" && !sameCanonicalPath(ping.SessionFile, source.Session.Value) {
		return piControl{}, errors.New("source guard session file differs from Herdr session; preserve worker")
	}
	ask, err := c.Ask()
	if err != nil || ask != nil {
		return piControl{}, errors.New("source has an unresolved or unreadable approval")
	}
	return c, nil
}

func verifyAdoptionQuiescence(c piControl, pid int, pids []int, rewrittenArgv bool) error {
	again, err := adoptionDescendants(pid)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(pids, again) {
		return errors.New("source descendants changed during checkpoint; wait for quiescence")
	}
	ping, peerPID, peerUID, peerOK, err := c.callWithPeer(piRequest{Op: "ping"})
	if err != nil || !ping.Idle {
		return errors.New("source became busy during checkpoint")
	}
	if rewrittenArgv && (!peerOK || peerPID <= 0 || peerUID != uint32(os.Getuid()) || !slices.Contains(pids, peerPID)) {
		return errors.New("source guard socket owner changed during checkpoint")
	}
	return nil
}

type adoptionOwner struct {
	PID          int    `json:"pid"`
	Start        string `json:"start_ticks"`
	Boot         string `json:"boot_id"`
	Session      int    `json:"process_session"`
	SessionStart string `json:"session_leader_start_ticks,omitempty"`
}

func adoptionIdentity(root string, pid int) (adoptionOwner, error) {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return adoptionOwner{}, err
	}
	end := strings.LastIndex(string(b), ") ")
	if end < 0 {
		return adoptionOwner{}, errors.New("invalid process stat")
	}
	fields := strings.Fields(string(b)[end+2:])
	if len(fields) < 20 {
		return adoptionOwner{}, errors.New("short process stat")
	}
	if fields[0] == "Z" {
		return adoptionOwner{}, os.ErrNotExist
	}
	sid, err := strconv.Atoi(fields[3])
	if err != nil {
		return adoptionOwner{}, err
	}
	boot, err := os.ReadFile(filepath.Join(root, "sys/kernel/random/boot_id"))
	if err != nil {
		return adoptionOwner{}, err
	}
	return adoptionOwner{PID: pid, Start: fields[19], Boot: strings.TrimSpace(string(boot)), Session: sid}, nil
}

// A descendant may orphan after the checkpoint. Its Linux session and/or
// worktree cwd remain evidence even after its recorded parent has exited.
// This is not containment against processes deliberately detaching from both;
// such unmanaged background jobs are unsupported and must be left intact.
func adoptionRemaining(root string, w rpcWorker, ignore map[int]bool) error {
	sessions := map[int]bool{}
	oldest := uint64(^uint64(0))
	for _, old := range w.Adoption.Owners {
		start, err := strconv.ParseUint(old.Start, 10, 64)
		if err != nil {
			return err
		}
		if start < oldest {
			oldest = start
		}
		live, err := adoptionIdentity(root, old.PID)
		if err == nil && live.Start == old.Start && live.Boot == old.Boot && !ignore[old.PID] {
			return fmt.Errorf("old process %d still alive", old.PID)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		boot, err := os.ReadFile(filepath.Join(root, "sys/kernel/random/boot_id"))
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(boot)) == old.Boot {
			leader, e := adoptionIdentity(root, old.Session)
			if e != nil && !errors.Is(e, os.ErrNotExist) {
				return e
			}
			if errors.Is(e, os.ErrNotExist) || old.SessionStart == "" || leader.Start == old.SessionStart {
				sessions[old.Session] = true
			}
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || ignore[pid] {
			continue
		}
		fi, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue // exited since ReadDir: it no longer remains
		}
		if err != nil {
			return err
		}
		stat, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != os.Getuid() {
			continue
		}
		live, err := adoptionIdentity(root, pid)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		// A process predating this worker cannot be an escaped descendant.
		// Do not inspect unrelated long-lived/nondumpable user services.
		start, err := strconv.ParseUint(live.Start, 10, 64)
		if err != nil {
			return err
		}
		if len(w.Adoption.Owners) > 0 && live.Boot == w.Adoption.Owners[0].Boot && start < oldest && !sessions[live.Session] {
			continue
		}
		cwd, err := os.Readlink(filepath.Join(root, e.Name(), "cwd"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if sessions[live.Session] || cwd == w.Cwd || strings.HasPrefix(cwd, w.Cwd+string(os.PathSeparator)) {
			return fmt.Errorf("process %d remains in old process session/worktree; no adoption", pid)
		}
	}
	return nil
}
func adoptionCallerAncestors() map[int]bool {
	out := map[int]bool{}
	for pid := os.Getpid(); pid > 1 && !out[pid]; {
		out[pid] = true
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			break
		}
		end := strings.LastIndex(string(b), ") ")
		if end < 0 {
			break
		}
		fields := strings.Fields(string(b)[end+2:])
		if len(fields) < 2 {
			break
		}
		pid, _ = strconv.Atoi(fields[1])
	}
	return out
}

func adoptionDescendants(pid int) ([]int, error) {
	return adoptionDescendantsIn("/proc", pid)
}
func adoptionDescendantsIn(root string, pid int) ([]int, error) {
	seen := map[int]bool{}
	var visit func(int) error
	visit = func(pid int) error {
		if seen[pid] {
			return nil
		}
		seen[pid] = true
		if len(seen) > 4096 {
			return errors.New("process tree too large for bounded adoption")
		}
		tasks, err := os.ReadDir(filepath.Join(root, strconv.Itoa(pid), "task"))
		if err != nil {
			return err
		}
		for _, task := range tasks {
			b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "task", task.Name(), "children"))
			if err != nil {
				return err
			}
			for _, word := range strings.Fields(string(b)) {
				child, err := strconv.Atoi(word)
				if err != nil {
					return err
				}
				if err := visit(child); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := visit(pid); err != nil {
		return nil, err
	}
	out := make([]int, 0, len(seen))
	for pid := range seen {
		out = append(out, pid)
	}
	sort.Ints(out)
	return out, nil
}

func rpcPrepare(cfg Config, h Herdr, b Task, pane string) error {
	if taskHost(b) != "" && taskHost(b) != localHost {
		return errors.New("adoption is local only")
	}
	if b.Status != StatusInProgress && b.Status != StatusNeedsMe && b.Status != StatusBlocked {
		return errors.New("only existing active workers may be adopted; never backlog or closed tasks")
	}
	if _, ok := cfg.repoName(b); !ok {
		return errors.New("unknown repository label")
	}
	role, err := cfg.resolveRoleForTask(b, "")
	if err != nil {
		return err
	}
	if roleUsesNonPiAgent(role) {
		return fmt.Errorf("role %q sets agent %q, but pi-rpc requires pi", role.Name, role.Agent)
	}
	if err := validateRPCAgentEnv(cfg.Agents["pi"].Env); err != nil {
		return err
	}
	if !filepath.IsAbs(stateDir()) || len(rpcSocket(b.ID)) > 100 {
		return errors.New("requires a short absolute state directory")
	}
	lease, err := rpcLease(b.ID)
	if err != nil {
		return err
	}
	defer lease.Close()
	admission, err := adoptionAdmission(true)
	if err != nil {
		return err
	}
	defer admission.Close()
	if rpcExists(b.ID) {
		return errors.New("reservation already exists; inspect it, do not overwrite")
	}
	agents, err := adoptionAgents(h)
	if err != nil {
		return err
	}
	var source *Agent
	for i := range agents {
		a := &agents[i]
		if a.Name == agentName(b.ID) {
			if source != nil {
				return errors.New("multiple source agents")
			}
			source = a
		}
	}
	if source == nil || source.PaneID != pane || source.Name == cfg.CoordinatorName || source.PaneID == os.Getenv("HERDR_PANE_ID") {
		return errors.New("requires the exact existing worker pane, not the caller or coordinator")
	}
	if source.Kind != "pi" || source.Session.Agent != "pi" || source.Session.Kind != "path" || !agentReady(source) {
		return errors.New("only idle/done pi workers with an exact session path can be adopted; other harness/guard states must be preserved")
	}
	cwd, err := filepath.EvalSymlinks(source.Cwd)
	if err != nil {
		return err
	}
	wts, err := h.Worktrees(cfg.repoFor(b))
	if err != nil {
		return err
	}
	found := false
	for _, wt := range wts {
		if wt.Linked && wt.Path == cwd {
			found = true
		}
	}
	if !found {
		return errors.New("source is not a linked worktree of the task repository")
	}
	if rpcReservedPath(cwd) {
		return errors.New("worktree already reserved")
	}
	branch, digest, err := adoptionDigest(cwd)
	if err != nil {
		return err
	}
	if !onTaskBranch(cfg.BranchPrefix, branch, b) {
		return errors.New("branch does not belong to the task")
	}
	info, err := adoptionProcesses(h, pane)
	if err != nil {
		return err
	}
	if len(info.Procs) != 1 || info.Procs[0].PID <= 0 || info.Procs[0].Cwd != cwd {
		return errors.New("source foreground ownership is ambiguous")
	}
	sourceEnv, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", info.Procs[0].PID))
	if err != nil {
		return err
	}
	sourceEnvList := strings.Split(string(sourceEnv), "\x00")
	if strings.TrimSpace(adoptionEnvValue(sourceEnvList, layerEnv)) != "" || strings.TrimSpace(adoptionEnvValue(sourceEnvList, layerEnvLegacy)) != "" {
		return errors.New("source runs under a quartermaster layer; preserve worker")
	}
	targetEnvList := append(os.Environ(), cfg.Agents["pi"].Env...)
	guardEnv := adoptionGuardEnv(sourceEnvList)
	if guardEnv != adoptionGuardEnv(targetEnvList) {
		return errors.New("source guard environment differs; preserve worker")
	}
	sid, size, hash, err := adoptionSession(source.Session.Value, cwd)
	if err != nil {
		return err
	}
	if !adoptionSessionIDMatches(sid, b.ID) {
		return errors.New("session id does not match task")
	}
	args, err := rpcLaunchArgsForRole(cfg, b.ID, role)
	if err != nil {
		return err
	}
	// Exact argv equality apart from transport/session prevents dropping tools,
	// trust, or extension restrictions. On Linux, Node.js rewrites /proc/pid/cmdline
	// to ["pi"]; accept that only when corroborated by live kernel-bound guard
	// socket ownership, pi runtime exe, guard env parity, and exact session match.
	expected := append(append([]string{"pi"}, args[:len(args)-2]...), piSessionArgs(sid)...)
	rewrittenArgv := isNodeRewrittenPiArgv(info.Procs[0].Argv)
	if !reflect.DeepEqual(info.Procs[0].Argv, expected) && !rewrittenArgv {
		return errors.New("source pi argv differs from configured guarded launch; preserve this worker for explicit review")
	}
	pids, err := adoptionDescendants(info.Procs[0].PID)
	if err != nil {
		return err
	}
	c, err := verifyAdoptionGuardProcess(*source, info.Procs[0].PID, pids, sid, rewrittenArgv)
	if err != nil {
		return err
	}
	gitStatus, err := adoptionGit(cwd, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return err
	}
	if err := verifyAdoptionQuiescence(c, info.Procs[0].PID, pids, rewrittenArgv); err != nil {
		return err
	}
	owners := make([]adoptionOwner, 0, len(pids))
	for _, pid := range pids {
		identity, err := adoptionIdentity("/proc", pid)
		if err != nil {
			return err
		}
		leader, e := adoptionIdentity("/proc", identity.Session)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		identity.SessionStart = leader.Start
		owners = append(owners, identity)
	}
	shell, err := adoptionIdentity("/proc", info.ShellPID)
	if err != nil {
		return err
	}
	a := &rpcAdoption{Shell: shell, Owners: owners, GitStatus: string(gitStatus), GuardEnv: guardEnv, Source: *source, Task: b, PIDs: pids, ShellPID: info.ShellPID, Digest: digest, SessionID: sid, SessionFile: source.Session.Value, SessionHash: hash, SessionSize: size, Prepared: time.Now()}
	ignore := adoptionCallerAncestors()
	ignore[info.ShellPID] = true
	for _, pid := range pids {
		ignore[pid] = true
	}
	if err := adoptionRemaining("/proc", rpcWorker{Cwd: cwd, Adoption: a}, ignore); err != nil {
		return err
	}
	// The parked marker precedes the atomic reservation. A partial prepare is
	// conservative and retryable; nothing can launch without worker.json.
	if err := rpcSave(rpcParkPath(b.ID), map[string]string{"reason": "transport migration; no task continuation authorized"}); err != nil {
		return err
	}
	return rpcSave(filepath.Join(rpcDir(b.ID), "worker.json"), rpcWorker{Task: b.ID, Cwd: cwd, Branch: branch, Args: args, Role: role.Name, Adoption: a})
}

func rpcAdopt(cfg Config, h Herdr, b Task) error {
	lease, err := rpcLease(b.ID)
	if err != nil {
		return err
	}
	defer lease.Close()
	var w rpcWorker
	if err = rpcLoad(filepath.Join(rpcDir(b.ID), "worker.json"), &w); err != nil {
		return err
	}
	if w.Adoption == nil || w.Adoption.Ready {
		return errors.New("requires a prepared adoption; use rpc resume after adoption")
	}
	if err := validateRPCAgentEnv(cfg.Agents["pi"].Env); err != nil {
		return err
	}
	if w.Adoption.GuardEnv != "" && w.Adoption.GuardEnv != adoptionGuardEnv(append(os.Environ(), cfg.Agents["pi"].Env...)) {
		return errors.New("adoption guard environment changed; refusing launch")
	}
	if err = adoptionValidate(h, b, w); err != nil {
		return err
	}
	w.Adoption.Ready = true
	if err = rpcSave(filepath.Join(rpcDir(b.ID), "worker.json"), w); err != nil {
		return err
	}
	lease.Close()
	return rpcStart(b.ID)
}

func adoptionValidate(h Herdr, b Task, w rpcWorker) error {
	if b.Status == StatusClosed || b.Status != w.Adoption.Task.Status || b.Assignee != w.Adoption.Task.Assignee {
		return errors.New("task status/owner changed since prepare; leave parked and inspect")
	}
	if err := adoptionStopped(h, w); err != nil {
		return err
	}
	branch, digest, err := adoptionDigest(w.Cwd)
	if err != nil {
		return err
	}
	if branch != w.Branch || digest != w.Adoption.Digest {
		return errors.New("checkout changed since prepare; leave reservation and files intact")
	}
	if err = adoptionPrefix(w.Adoption); err != nil {
		return err
	}
	if !adoptionSessionIDMatches(w.Adoption.SessionID, b.ID) {
		return errors.New("adopted session id does not match task")
	}
	if !rpcParked(b.ID) {
		return errors.New("adoption parking barrier missing")
	}
	return nil
}

func adoptionStopped(h Herdr, w rpcWorker) error {
	if w.Adoption.Shell.PID != w.Adoption.ShellPID || w.Adoption.Shell.Start == "" {
		return errors.New("missing original shell identity")
	}
	shell, err := adoptionIdentity("/proc", w.Adoption.ShellPID)
	if err != nil {
		return err
	}
	if shell.Start != w.Adoption.Shell.Start || shell.Boot != w.Adoption.Shell.Boot {
		return errors.New("original shell identity changed; do not retire pane")
	}
	if len(w.Adoption.Owners) > 0 {
		ignore := adoptionCallerAncestors()
		ignore[w.Adoption.ShellPID] = true
		if err := adoptionRemaining("/proc", w, ignore); err != nil {
			return err
		}
	} else {
		for _, pid := range w.Adoption.PIDs {
			if processAlive(pid) {
				return fmt.Errorf("old owner/descendant PID %d still alive; no force stop", pid)
			}
		}
	}
	agents, err := adoptionAgents(h)
	if err != nil {
		return err
	}
	for _, a := range agents {
		// A restored name with no process is not a live worker, but an actual
		// agent sharing the checkout or task is always a conflicting owner.
		if a.Kind != "" && (a.Name == agentName(w.Task) || a.Cwd == w.Cwd || a.Session.Value == w.Adoption.SessionFile) {
			return fmt.Errorf("conflicting live agent in %s", a.PaneID)
		}
	}
	info, err := adoptionProcesses(h, w.Adoption.Source.PaneID)
	if err != nil {
		return err
	} // retain the old pane through verification
	if info.ShellPID != w.Adoption.ShellPID || len(info.Procs) != 1 || info.Procs[0].PID != info.ShellPID {
		return errors.New("old pane is not the original idle shell; do not close it")
	}
	return nil
}

// Legacy deliveries must not race a prepared migration. This is separate
// from parking the new supervisor: the old extension predates migration.
func adoptionHeldAgent(a Agent) bool {
	entries, _ := os.ReadDir(rpcRoot())
	for _, e := range entries {
		var w rpcWorker
		if rpcLoad(filepath.Join(rpcDir(e.Name()), "worker.json"), &w) != nil {
			continue
		}
		checkpoint := w.Adoption
		if w.Handoff != nil {
			checkpoint = &w.Handoff.Checkpoint
		}
		if checkpoint != nil && ((a.PaneID != "" && checkpoint.Source.PaneID == a.PaneID) || (a.Name != "" && checkpoint.Source.Name == a.Name)) {
			return true
		}
	}
	return false
}

func rpcAdoptionCmd(cfg Config, h Herdr, pos []string, by string) (string, error) {
	op, id := pos[0], pos[1]
	b, err := (Tasks{}).Show(id)
	if err != nil {
		return "", err
	}
	auto, err := cfg.enforce(b, "resume", by)
	if err != nil {
		return "", err
	}
	switch op {
	case "prepare":
		if len(pos) != 3 {
			return "", errors.New("usage: rpc prepare <task> <exact-pane>")
		}
		err = rpcPrepare(cfg, h, b, pos[2])
	case "adopt":
		if len(pos) != 2 {
			return "", errors.New("usage: rpc adopt <task>")
		}
		err = rpcAdopt(cfg, h, b)
	default:
		return "", errors.New("unknown adoption operation")
	}
	if err != nil {
		return "", err
	}
	msg := op + " " + id + "; migration parked, no prompt sent; inspect worker.json/status and preserve old pane until verification"
	if auto != "" {
		_ = (Tasks{}).Note(id, auto+" "+msg)
	}
	return msg, nil
}
