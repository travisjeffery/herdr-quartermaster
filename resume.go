package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// resumeArgs continue an agent's most recent conversation in its working
// directory, which is the task's own worktree. pi has none here: piLaunch
// reopens the task's own session by id.
var resumeArgs = map[string][]string{
	"claude": {"--continue"},
	"codex":  {"resume", "--last"},
	"muse":   {"resume", "--last"},
	"pi":     nil,
	"agy":    {"--continue"},
}

type worktreeLister func(repo string) ([]Worktree, error)

// cachedWorktrees lists each repository once however many tasks live in it.
func cachedWorktrees(list worktreeLister) worktreeLister {
	seen := map[string][]Worktree{}
	return func(repo string) ([]Worktree, error) {
		if wts, ok := seen[repo]; ok {
			return wts, nil
		}
		wts, err := list(repo)
		if err == nil {
			seen[repo] = wts
		}
		return wts, err
	}
}

// taskWorktree finds the linked worktree a task was worked in: on its own
// branch, or on its PR's head when the work moved to another branch.
func taskWorktree(cfg Config, b Task, prs map[string]PR, wts []Worktree) (Worktree, bool) {
	branches := []string{branchFor(cfg.BranchPrefix, b)}
	if pr, ok := prs[b.ID]; ok && pr.Head != "" {
		branches = append(branches, pr.Head)
	}
	for _, w := range wts {
		if w.Linked && slices.Contains(branches, w.Branch) {
			return w, true
		}
	}
	return Worktree{}, false
}

type Resumable struct {
	Task     Task
	Worktree Worktree
	// RoleDir is non-empty when the task ran in a worktree = false isolated
	// role directory (<state>/roles/<task>).
	RoleDir string
}

// orphans splits the tasks with no live agent into those with a worktree or
// role directory to resume in and those without one.
func orphans(cfg Config, tasks []Task, live map[string]bool, prs map[string]PR, list worktreeLister) ([]Resumable, []Task, error) {
	var resumable []Resumable
	var bare []Task
	for _, b := range tasks {
		if live[agentName(b.ID)] {
			continue
		}
		role, roleErr := cfg.resolveRoleForTask(b, "")
		if roleErr == nil && !role.Worktree {
			if dir, ok := hasRoleDir(b.ID); ok {
				resumable = append(resumable, Resumable{Task: b, RoleDir: dir})
			} else {
				bare = append(bare, b)
			}
			continue
		}
		wts, err := list(cfg.repoFor(b))
		if err != nil {
			return nil, nil, err
		}
		if w, ok := taskWorktree(cfg, b, prs, wts); ok {
			resumable = append(resumable, Resumable{Task: b, Worktree: w})
		} else if dir, ok := hasRoleDir(b.ID); ok {
			resumable = append(resumable, Resumable{Task: b, RoleDir: dir})
		} else {
			bare = append(bare, b)
		}
	}
	return resumable, bare, nil
}

// staleClaims are the in-progress tasks among bare untouched for at least age.
// Blocked and needs_me tasks keep their status, and a task with a PR is
// delivered work to close, not a claim to release.
func staleClaims(bare []Task, prs map[string]PR, now time.Time, age time.Duration) []Task {
	var out []Task
	for _, b := range bare {
		if _, hasPR := prs[b.ID]; !hasPR && b.Status == StatusInProgress && now.Sub(b.UpdatedAt) >= age {
			out = append(out, b)
		}
	}
	return out
}

// staleAge is when a bare claim counts as stale, in context and by default for
// quartermaster stale.
const staleAge = 7 * 24 * time.Hour

func daysSince(t, now time.Time) int { return int(now.Sub(t).Hours() / 24) }

// worktreed is the set of no-agent threads that have a worktree, or nil when
// the worktrees could not be listed.
func worktreed(cfg Config, h Herdr, threads []Thread, prs map[string]PR) map[string]bool {
	var noAgent []Task
	for _, t := range threads {
		if classify(t) == GroupNoAgent {
			noAgent = append(noAgent, t.Task)
		}
	}
	res, _, err := orphans(cfg, noAgent, nil, prs, cachedWorktrees(h.Worktrees))
	if err != nil {
		return nil
	}
	set := map[string]bool{}
	for _, r := range res {
		set[r.Task.ID] = true
	}
	return set
}

// pickResumable keeps the named tasks, or all of them when none are named, and
// reports the named tasks that cannot be resumed.
func pickResumable(res []Resumable, ids []string) ([]Resumable, []string) {
	if len(ids) == 0 {
		return res, nil
	}
	var picked []Resumable
	var missing []string
	for _, id := range ids {
		i := slices.IndexFunc(res, func(r Resumable) bool { return r.Task.ID == id })
		if i < 0 {
			missing = append(missing, id)
			continue
		}
		picked = append(picked, res[i])
	}
	return picked, missing
}

// resumeKind prefers an explicit kind, then the kind that claimed the task
// (dispatch claims as the agent kind), then the task's role agent override,
// then the configured worker.
func resumeKind(cfg Config, b Task, kind string) string {
	switch {
	case kind == "" && validKinds[b.Assignee]:
		return b.Assignee
	case kind == "":
		if role, err := cfg.resolveRoleForTask(b, ""); err == nil && role.Agent != "" {
			kind = role.Agent
		} else {
			kind = cfg.WorkerAgent
		}
	}
	if kind == "auto" {
		return autoAgent(time.Now())
	}
	return kind
}

func freePane(panes []Pane) (string, bool) {
	for _, p := range panes {
		if p.Agent == "" {
			return p.ID, true
		}
	}
	return "", false
}

// unattended is orphans over the live tasks, agents and worktrees.
func unattended(cfg Config, h Herdr, prs map[string]PR) ([]Resumable, []Task, error) {
	active, err := Tasks{}.Active()
	if err != nil {
		return nil, nil, err
	}
	agents, complete, err := h.observedAgents()
	if err != nil {
		return nil, nil, err
	}
	if !complete {
		return nil, nil, errors.New("herdr agent listing unavailable; refusing to assume legacy workers exited")
	}
	live := map[string]bool{}
	for _, a := range agents {
		live[a.Name] = true
	}
	return orphans(cfg, active, live, prs, cachedWorktrees(h.Worktrees))
}

// resolveResumeTarget decides whether an unreserved legacy task resumes on
// pi-rpc or Herdr and resolves its effective agent kind. Explicit --backend
// pi-rpc fails closed on non-pi agents, non-pi roles, or remote hosts; implicit
// worker_backend = "pi-rpc" falls back to Herdr for those cases.
func resolveResumeTarget(cfg Config, b Task, role EffectiveRole, kindFlag, backendFlag string) (useRPC bool, resolvedKind string, err error) {
	if backendFlag != "" && backendFlag != "herdr" && backendFlag != rpcBackend {
		return false, "", fmt.Errorf("unknown backend %q (want herdr or pi-rpc)", backendFlag)
	}
	if kindFlag != "" && !validKinds[kindFlag] {
		return false, "", fmt.Errorf("unknown agent kind %q (%s)", kindFlag, kindList())
	}
	explicitRPC := backendFlag == rpcBackend
	wantRPC := explicitRPC || (backendFlag == "" && cfg.WorkerBackend == rpcBackend)
	if !wantRPC {
		return false, resumeKind(cfg, b, kindFlag), nil
	}
	host := taskHost(b)
	isRemote := host != "" && host != localHost
	roleNonPi := roleUsesNonPiAgent(role)

	candidateKind := kindFlag
	if candidateKind == "" {
		switch {
		case validKinds[b.Assignee]:
			candidateKind = b.Assignee
		case role.Agent != "" && role.Agent != "auto":
			candidateKind = role.Agent
		default:
			candidateKind = "pi"
		}
	}
	if explicitRPC {
		if candidateKind != "pi" {
			return false, "", fmt.Errorf("pi-rpc requires --agent pi (resolved agent %q)", candidateKind)
		}
		if roleNonPi {
			return false, "", fmt.Errorf("role %q sets agent %q, but pi-rpc requires pi", role.Name, role.Agent)
		}
		if isRemote {
			return false, "", errors.New("pi-rpc is local only")
		}
		return true, "pi", nil
	}
	if candidateKind == "pi" && !roleNonPi && !isRemote {
		return true, "pi", nil
	}
	return false, resumeKind(cfg, b, kindFlag), nil
}

// resume restarts the picked tasks' agents; by is who decided, as for
// dispatch.
func resume(cfg Config, h Herdr, ids []string, kind, by string) ([]string, error) {
	return resumeWithBackend(cfg, h, ids, kind, "", by)
}

func resumeWithBackend(cfg Config, h Herdr, ids []string, kind, backend, by string) ([]string, error) {
	if backend != "" && backend != "herdr" && backend != rpcBackend {
		return nil, fmt.Errorf("unknown backend %q (want herdr or pi-rpc)", backend)
	}
	if kind != "" && !validKinds[kind] {
		return nil, fmt.Errorf("unknown agent kind %q (%s)", kind, kindList())
	}
	// Explicit native resumes restore only the saved session, with no replay.
	if len(ids) == 1 && rpcExists(ids[0]) {
		if backend == "herdr" {
			return nil, fmt.Errorf("%s belongs to pi-rpc; use rpc resume, not a TUI worker", ids[0])
		}
		if kind != "" && kind != "pi" {
			if backend == rpcBackend {
				return nil, errors.New("pi-rpc requires --agent pi")
			}
			return nil, errors.New("cannot change a native worker to a TUI agent implicitly")
		}
		msg, err := rpcResume(cfg, ids[0], by)
		return []string{msg}, err
	}
	if backend == rpcBackend && kind != "" && kind != "pi" {
		return nil, errors.New("pi-rpc requires --agent pi")
	}
	res, _, err := unattended(cfg, h, loadState().PRs)
	if err != nil {
		return nil, err
	}
	picked, missing := pickResumable(res, ids)
	var out []string
	var errs []error
	for _, id := range missing {
		errs = append(errs, fmt.Errorf("%s: nothing to resume (not active, already has an agent, or no worktree)", id))
	}
	for _, r := range picked {
		role, err := cfg.resolveRoleForTask(r.Task, "")
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Task.ID, err))
			continue
		}
		if _, _, err := resolveResumeTarget(cfg, r.Task, role, kind, backend); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Task.ID, err))
			continue
		}
		auto, err := cfg.enforce(r.Task, "resume", by)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Task.ID, err))
			continue
		}
		msg, err := resumeOneWithBackend(cfg, h, r, kind, backend)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Task.ID, err))
			continue
		}
		if auto != "" {
			_ = (Tasks{}).Note(r.Task.ID, auto+" "+msg+" — quartermaster resume")
		}
		out = append(out, msg)
	}
	if len(picked) == 0 && len(ids) == 0 {
		out = append(out, "nothing to resume")
	}
	return out, errors.Join(errs...)
}

func findRoleWorkspace(h Herdr, name string) (string, bool) {
	wss, err := h.Workspaces()
	if err != nil {
		return "", false
	}
	for _, ws := range wss {
		if !ws.HasWorktree && ws.Label == name && ws.ID != "" {
			return ws.ID, true
		}
	}
	return "", false
}

func resumePrompt(id string) string {
	return fmt.Sprintf("[quartermaster] You were resumed after your agent exited. Run `quartermaster task show %s` and continue.", id)
}

func resumeOne(cfg Config, h Herdr, r Resumable, kind string) (string, error) {
	return resumeOneWithBackend(cfg, h, r, kind, "")
}

func resumeOneWithBackend(cfg Config, h Herdr, r Resumable, kindFlag, backend string) (string, error) {
	lease, err := rpcLease(r.Task.ID)
	if err != nil {
		return "", err
	}
	defer lease.Close()
	if rpcExists(r.Task.ID) {
		return "", errors.New("native worker: use quartermaster rpc resume explicitly; no automatic replay")
	}
	role, err := cfg.resolveRoleForTask(r.Task, "")
	if err != nil {
		return "", err
	}
	useRPC, kind, err := resolveResumeTarget(cfg, r.Task, role, kindFlag, backend)
	if err != nil {
		return "", err
	}
	if useRPC {
		return resumeOneRPCLocked(cfg, h, r, role, lease)
	}
	if !validKinds[kind] {
		return "", fmt.Errorf("unknown agent kind %q (%s)", kind, kindList())
	}
	if kind == "pi" && role.Thinking != "" && !isValidPiThinkingLevel(role.Thinking) {
		return "", fmt.Errorf("role %q: invalid pi thinking level %q (want %s)", role.Name, role.Thinking, strings.Join(piThinkingLevels, ", "))
	}
	id, name := r.Task.ID, agentName(r.Task.ID)
	var arExt AutoresearchExtensionInfo
	var arManifestPath string
	if role.Name == roleAutoresearch {
		if kind != "pi" {
			return "", fmt.Errorf("role %q requires --agent pi, got %q", role.Name, kind)
		}
		if arExt, err = cfg.resolveAutoresearchExtensionInfo(); err != nil {
			return "", err
		}
		if _, arManifestPath, err = loadAutoresearchManifest(id); err != nil {
			return "", fmt.Errorf("autoresearch manifest for %s: %w", id, err)
		}
	}
	args := cfg.workerArgs(kind, cfg.launchBypass(r.Task, localHost), role, resumeArgs[kind]...)
	if kind == "pi" {
		var err error
		if args, err = cfg.piLaunchForRoleWithSkills(localHost, args, "worker", id, []string{arExt.Path}, []string{arExt.SkillsDir}); err != nil {
			return "", err
		}
	}
	var pane string
	if r.RoleDir != "" {
		if wsID, ok := findRoleWorkspace(h, name); ok {
			if panes, err := h.Panes(wsID); err == nil {
				pane, _ = freePane(panes)
			}
		}
		if pane == "" {
			opened, err := h.WorkspaceCreate(r.RoleDir, name, false)
			if err != nil {
				return "", fmt.Errorf("open role workspace %s: %w", r.RoleDir, err)
			}
			pane = opened.PaneID
			_ = h.TabRename(pane[:strings.LastIndex(pane, ":")]+":t1", shortTitle(r.Task.Title, 34))
		}
	} else if r.Worktree.WorkspaceID == "" {
		opened, err := h.WorktreeOpen(cfg.repoFor(r.Task), r.Worktree.Branch, name, false)
		if err != nil {
			return "", fmt.Errorf("open worktree %s: %w", r.Worktree.Branch, err)
		}
		pane = opened.PaneID
		_ = h.TabRename(pane[:strings.LastIndex(pane, ":")]+":t1", shortTitle(r.Task.Title, 34))
	} else {
		panes, err := h.Panes(r.Worktree.WorkspaceID)
		if err != nil {
			return "", err
		}
		var ok bool
		if pane, ok = freePane(panes); !ok {
			return "", fmt.Errorf("workspace %s has no pane without an agent", r.Worktree.WorkspaceID)
		}
	}
	text := resumePrompt(id)
	env := cfg.agentEnv(kind) + " QUARTERMASTER_BEAD=" + shellQuote(id)
	if role.Name != roleImplementer {
		env += " QUARTERMASTER_ROLE=" + shellQuote(role.Name)
	}
	if arManifestPath != "" {
		env += " QUARTERMASTER_AUTORESEARCH_MANIFEST=" + shellQuote(arManifestPath)
	}
	if ex := execEnv(id); ex != "" && !strings.Contains(env, ex) {
		env += ex
	}
	_ = h.Run(pane, env)
	if err := h.AgentStart(name, kind, pane, args...); err != nil {
		if !strings.Contains(err.Error(), "agent_not_ready") {
			return "", fmt.Errorf("start %s in %s: %w", kind, pane, err)
		}
		if err := queueBrief(name, text); err != nil {
			return "", err
		}
		h.Notify("quartermaster: "+id+" is waiting for you", "Answer its startup prompt in "+pane+"; the resume prompt follows.")
		return fmt.Sprintf("resumed %s on %s (%s); it is at a startup prompt, the prompt is queued", kind, id, pane), nil
	}
	if err := h.Prompt(name, text); err != nil {
		return "", fmt.Errorf("prompt %s: %w", name, err)
	}
	return fmt.Sprintf("resumed %s on %s (%s)", kind, id, pane), nil
}

func stale(cfg Config, h Herdr, days int, release bool, by string) ([]string, error) {
	if days < 0 {
		return nil, fmt.Errorf("--days must not be negative")
	}
	prs := loadState().PRs
	_, bare, err := unattended(cfg, h, prs)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	claims := staleClaims(bare, prs, now, time.Duration(days)*24*time.Hour)
	if len(claims) == 0 {
		return []string{fmt.Sprintf("no stale claims untouched %dd+", days)}, nil
	}
	var out []string
	var errs []error
	for _, b := range claims {
		line := fmt.Sprintf("- %s untouched %dd: %s", b.ID, daysSince(b.UpdatedAt, now), shortTitle(b.Title, 70))
		if release {
			auto, err := cfg.enforce(b, "release", by)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			note := fmt.Sprintf("released by quartermaster stale: no agent or worktree for %dd", days)
			if auto != "" {
				note = auto + " " + note
			}
			if err := (Tasks{}).Note(b.ID, note); err != nil {
				errs = append(errs, err)
				continue
			}
			if err := (Tasks{}).SetStatus(b.ID, StatusOpen); err != nil {
				errs = append(errs, err)
				continue
			}
			line += " (released)"
		}
		out = append(out, line)
	}
	return out, errors.Join(errs...)
}

// `quartermaster resume`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "resume", documented: true, Run: func(env commandEnv, args []string) error {
		cfg, h := env.Cfg, env.Herdr
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		lines, err := resumeWithBackend(cfg, h, pos, *g.kind, *g.backend, *g.by)
		fmt.Print(strings.Join(append(lines, ""), "\n"))
		return err
	}})
}

// `quartermaster stale`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "stale", documented: true, Run: func(env commandEnv, args []string) error {
		cfg, h := env.Cfg, env.Herdr
		g, _, _, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		lines, err := stale(cfg, h, *g.days, *g.release, *g.by)
		fmt.Print(strings.Join(append(lines, ""), "\n"))
		return err
	}})
}
