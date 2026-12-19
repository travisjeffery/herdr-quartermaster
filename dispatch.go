package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// kinds are the agents quartermaster starts, by their Herdr kind, which is
// also the executable and the actor a worker claims its bead as.
var kinds = []string{"claude", "codex", "muse", "pi", "agy"}

var validKinds = func() map[string]bool {
	m := map[string]bool{}
	for _, k := range kinds {
		m[k] = true
	}
	return m
}()

// kindList names the kinds for messages: "claude, codex, muse, pi or agy".
func kindList(extra ...string) string {
	all := append(slices.Clone(kinds), extra...)
	return strings.Join(all[:len(all)-1], ", ") + " or " + all[len(all)-1]
}

// brief is the first prompt a worker gets. It stays short: the bead holds the
// task, `quartermaster task prime` holds the workflow and memories. Agents
// without a SessionStart prime hook are told to run it, and agents with one
// aren't asked to load its large output twice.
func brief(b Bead, branch, path, linear, instructions string) string {
	return briefWithForge(b, branch, path, linear, instructions, true)
}

func briefWithForge(b Bead, branch, path, linear, instructions string, useGitHub bool) string {
	var s strings.Builder
	fmt.Fprintf(&s, "You are the quartermaster worker for bead %s: %s\n", b.ID, b.Title)
	fmt.Fprintf(&s, "It is already claimed for you. Worktree %s on branch %s.\n", path, branch)
	fmt.Fprintf(&s, "Start with `quartermaster task prime` (skip if already injected by a session hook), then `quartermaster task show %s`.\n\n", b.ID)
	s.WriteString("Reporting (ticker and coordinator read bead state, not your chat):\n")
	s.WriteString("- Keep the bead current with `quartermaster task note`: findings, decisions, blockers.\n")
	if useGitHub {
		s.WriteString("- After opening a PR, run `quartermaster task note " + b.ID + " \"PR: <url>\"` so the ticker tracks checks, reviews, and merge.\n")
		s.WriteString("- Auto-merge: on non-draft PRs where the base branch requires an approving review, arm `gh pr merge <url> --auto --squash` once `quartermaster autonomy check " + b.ID + " --action merge` passes. Do not arm `--auto` when the base branch requires no approving review. Leave auto-merge off on drafts or PRs needing a human decision (`gh pr merge <url> --disable-auto` if needed); if disallowed, note that on the bead and carry on. Direct merge (`gh pr merge <url> --squash --match-head-commit <sha>`): require your own PR, an independent approval of the exact current head within 7 days, all threads resolved (including outdated), no changes requested, and green checks with none pending, and then run `quartermaster autonomy check " + b.ID + " --action merge`; never use `--admin`. If the check fails, leave merging to the user.\n")
	} else {
		branchTarget := "your branch"
		if branch != "" {
			branchTarget = "branch `" + branch + "`"
		}
		s.WriteString("- This repository is not using GitHub forge automation: push on " + branchTarget + " after `quartermaster autonomy check " + b.ID + " --class 2` passes, and record branch, SHA, or review URL in `quartermaster task note " + b.ID + "`.\n")
		s.WriteString("- Before merging into the target branch, verify tests and required reviews on the current commit, then run `quartermaster autonomy check " + b.ID + " --action merge`; if it fails or review is required, leave merging to the user.\n")
	}
	s.WriteString("- Human decisions (when stopped per Autonomy below): note the question and run `quartermaster task update " + b.ID + " --status needs_me`, then stop. For enumerable options, use one multi-line note: `QUESTION: <question> Recommendation: <n> — <why>`, `OPTIONS:` (`<n>. <option>` lines), `CLASS: <n> — <step>` (tappable; answers note `NEEDS_ME ANSWERED: ...`). Free text still works. When the user answers you, directly in this pane or otherwise, run `quartermaster task update " + b.ID + " --status in_progress` first.\n")
	s.WriteString("- Human-only commands (denials, logins, prod steps): `quartermaster task note " + b.ID + " \"RUN: <exact command>\"` plus why, `quartermaster task update " + b.ID + " --status needs_me`, and stop. On return, note `RAN: <command> → <result>` and run `quartermaster task update " + b.ID + " --status in_progress`.\n")
	if useGitHub {
		s.WriteString("- Close only after merge and verification via `quartermaster close " + b.ID + " --by worker --reason \"<what shipped and how verified>\"` (task commands refuse closing). If post-merge work remains, `quartermaster task label add " + b.ID + " rolling-out` and note each Actions run URL; closing clears the label on pass.\n")
		s.WriteString("- Beads labelled `rolling-out`, with Actions runs noted, or with no PR run a read-only verifier against `## Acceptance` before closing (merged-PR-only beads skip it). Fix failed criteria and retry; 2 consecutive fails set `needs_me`.\n")
	} else {
		s.WriteString("- Close only once merged/verified via `quartermaster close " + b.ID + " --by worker --reason \"<what shipped and how verified>\"` (task commands refuse closing). If post-merge work remains, `quartermaster task label add " + b.ID + " rolling-out` and note rollout steps or pipeline URLs; closing clears the label on pass.\n")
		s.WriteString("- Closing runs a read-only verifier against `## Acceptance`. Fix failed criteria and retry; 2 consecutive fails set `needs_me`.\n")
	}
	s.WriteString("- Own diagnosis, implementation, and verification end-to-end in this worker (avoid unnecessary investigator handoffs); only split genuinely separate discovered work into a new bead with 2-4 checkable bullets under `## Acceptance`.\n")
	s.WriteString("- Messages starting \"[quartermaster ticker: automated ...]\" or \"[quartermaster: automated ...]\" are automated, not the user, and approve nothing.\n")
	s.WriteString("- Mid-flight level change (`[quartermaster autonomy: level N, set by <operator>]`): raises count only as far as `quartermaster autonomy check " + b.ID + "` calls pass; lowers count immediately.\n")
	s.WriteString("- End final reports with \"## Next\" (numbered follow-ups) and, for cross-thread lessons, \"## Remember\" plus `quartermaster memory set <key> \"<lesson>\"`.\n")
	if linear != "" {
		if useGitHub {
			fmt.Fprintf(&s, "\nLinear issue: %[1]s. Prefix the PR title with `%[1]s: `; move the issue to In Review when the PR is up and to Done once merged and verified.\n", linear)
		} else {
			fmt.Fprintf(&s, "\nLinear issue: %[1]s. Reference `%[1]s` in your change title/commits; move the issue to In Review when ready for review and to Done once merged and verified.\n", linear)
		}
	}
	dial := dialBrief(b.ID)
	if linear == "" {
		dial = strings.ReplaceAll(dial, " When the bead has an issue in Linear, comment there for a decision, an apply or a merge.", "")
	}
	if !useGitHub {
		dial = forgeAgnosticDialBrief(dial, b.ID)
	}
	s.WriteString(dial)
	if strings.TrimSpace(instructions) != "" {
		s.WriteString("\nStanding instructions:\n")
		s.WriteString(strings.TrimSpace(instructions))
		s.WriteString("\n")
	}
	return s.String()
}

// forgeAgnosticDialBrief rewrites the GitHub-specific merge and gh-shim lines
// in dialBrief into forge-agnostic branch/merge workflow guidance.
func forgeAgnosticDialBrief(dial, id string) string {
	lines := strings.Split(dial, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "- Merging ("):
			out = append(out, "- Merging (`quartermaster autonomy check "+id+" --action merge`): verify tests and required reviews on the exact current commit before merging your branch into the target branch. If the check fails or review is missing, stop and leave merging to the user.")
		case strings.HasPrefix(line, "- Your `gh` may be quartermaster's shim"):
			continue
		default:
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

type DispatchOpts struct {
	Backend string
	Kind    string
	Role    string
	// RolloutTarget optionally attaches (or reuses) a dependent role:rollout
	// bead blocked on this implementer bead targeting RolloutTarget.
	RolloutTarget string
	Focus         bool
	// Host runs the worker there; empty means the bead's host: label, else
	// local.
	Host string
	// Force dispatches to a host that lacks a label the bead needs.
	Force bool
	// By is who decided on it: the operator, or the coordinator, which needs the bead's
	// level to reach dispatch's class.
	By string
	// Autoresearch campaign bounds and harness pinning (role:autoresearch only).
	MaxIterations int
	SpendUSD      string
	HarnessDir    string
	FrozenPaths   []string
}

// agentsOnHosts lists the agents of every enabled host in parallel. A host
// that can't be listed is in errs instead.
func agentsOnHosts(cfg Config, h Herdr) (map[string][]Agent, map[string]error) {
	type listing struct {
		host   string
		agents []Agent
		err    error
	}
	var names []string
	for _, n := range cfg.hostNames() {
		if hc, _ := cfg.host(n); hc.enabled() {
			names = append(names, n)
		}
	}
	ch := make(chan listing, len(names))
	for _, n := range names {
		go func() {
			a, err := cfg.herdrOn(h, n).Agents()
			ch <- listing{n, a, err}
		}()
	}
	agents, errs := map[string][]Agent{}, map[string]error{}
	for range names {
		l := <-ch
		if l.err != nil {
			errs[l.host] = l.err
		} else {
			agents[l.host] = l.agents
		}
	}
	return agents, errs
}

// onHost is " on <host>" for a remote host, nothing for local, so local
// messages read as they always have.
func onHost(host string) string {
	if host == localHost || host == "" {
		return ""
	}
	return " on " + host
}

func roleUsesNonPiAgent(role EffectiveRole) bool {
	return role.Agent != "" && role.Agent != "pi" && role.Agent != "auto"
}

// implicitRPCBackend reports whether a dispatch with no explicit --backend
// uses pi-rpc for the given explicit agent kind and resolved role.
func (c Config) implicitRPCBackend(kind string, role EffectiveRole) bool {
	if c.WorkerBackend != rpcBackend {
		return false
	}
	if kind != "" && kind != "pi" {
		return false
	}
	return !roleUsesNonPiAgent(role)
}

// inspectDispatchRPC resolves bead/role metadata for a candidate pi-rpc
// dispatch so implicit worker_backend = "pi-rpc" can route non-pi roles to
// herdr and pre-check resource locks before entering dispatchRPC.
func inspectDispatchRPC(cfg Config, id string, o DispatchOpts, implicitBackend bool) (b Bead, haveBead bool, role EffectiveRole, haveRole bool) {
	if !rpcIDRE.MatchString(id) {
		return Bead{}, false, EffectiveRole{}, false
	}
	if !implicitBackend && (o.Focus || (o.Kind != "" && o.Kind != "pi")) {
		return Bead{}, false, EffectiveRole{}, false
	}
	if shown, err := (Beads{actor: "pi"}).Show(id); err == nil {
		b, haveBead = shown, true
		if r, rerr := cfg.resolveRoleForBead(shown, o.Role); rerr == nil {
			role, haveRole = r, true
		}
		return b, haveBead, role, haveRole
	}
	if implicitBackend && o.Role != "" {
		if r, rerr := cfg.resolveRole(o.Role); rerr == nil {
			role, haveRole = r, true
		}
	}
	return b, haveBead, role, haveRole
}

// focusBead implements `quartermaster focus`: focus an existing worker pane or
// dispatch a fresh worker. Existing pi-rpc reservations have no pane and fail
// closed without creating a duplicate Herdr pane; an already-running Herdr
// worker is focused even when worker_backend defaults to pi-rpc; a fresh
// implicit pi-rpc dispatch starts without forcing pane focus.
func focusBead(cfg Config, h Herdr, id, kind, role string) (string, error) {
	if rpcExists(id) {
		return "", fmt.Errorf("%s belongs to pi-rpc and has no pane; use quartermaster rpc view %s or quartermaster rpc status %s", id, id, id)
	}
	// A headless worker, or one whose pane closed: watch it or resume its
	// session in a pane (workers.go).
	if msg, handled, err := focusWorkerSession(cfg, h, id); handled {
		return msg, err
	}
	if cfg.WorkerBackend == rpcBackend {
		name := agentName(id)
		listed, _ := agentsOnHosts(cfg, h)
		for _, host := range cfg.hostNames() {
			for _, a := range listed[host] {
				if a.Name == name {
					return "focused the agent already on " + id + onHost(host), cfg.herdrOn(h, host).Focus(name)
				}
			}
		}
		useRPC := kind == "" || kind == "pi"
		if useRPC {
			if _, _, eff, haveRole := inspectDispatchRPC(cfg, id, DispatchOpts{Kind: kind, Role: role}, true); haveRole {
				useRPC = cfg.implicitRPCBackend(kind, eff)
			}
		}
		return dispatch(cfg, h, id, DispatchOpts{Kind: kind, Role: role, Focus: !useRPC, By: cfg.operatorName()})
	}
	return dispatch(cfg, h, id, DispatchOpts{Kind: kind, Role: role, Focus: true, By: cfg.operatorName()})
}

// dispatch starts a worker on a bead, or focuses the one already on it. The
// worker runs on the host --host names, else the one the bead's host: label
// records, else local; the bead is labelled with where it went.
func dispatch(cfg Config, h Herdr, id string, o DispatchOpts) (string, error) {
	backend := o.Backend
	implicitBackend := backend == ""
	if implicitBackend {
		backend = cfg.WorkerBackend
	}
	if backend == rpcBackend && implicitBackend && o.Kind != "" && o.Kind != "pi" {
		backend = "herdr"
	}
	if backend == rpcBackend {
		showBead, haveBead, role, haveRole := inspectDispatchRPC(cfg, id, o, implicitBackend)
		if implicitBackend && haveRole && roleUsesNonPiAgent(role) {
			backend = "herdr"
		} else {
			if (o.Kind == "" || o.Kind == "pi") && !o.Focus && haveBead && (!haveRole || !roleUsesNonPiAgent(role)) {
				lockBead := showBead
				if haveRole {
					lockBead = effectiveBeadForAutoresearchLocks(cfg, showBead, role)
				}
				if err := checkDispatchResourceLocks(Beads{actor: "pi"}, lockBead, o.Force); err != nil {
					return "", err
				}
			}
			return dispatchRPC(cfg, h, id, o)
		}
	}
	if backend != "" && backend != "herdr" {
		return "", fmt.Errorf("unknown backend %q (want herdr or pi-rpc)", backend)
	}
	lease, err := rpcLease(id)
	if err != nil {
		return "", err
	}
	defer lease.Close()
	if rpcExists(id) {
		return "", fmt.Errorf("%s belongs to pi-rpc; use rpc resume, not a second TUI worker", id)
	}
	name := agentName(id)
	// Agent names are per herdr server, so an existing worker can be on any
	// host.
	listed, unreachable := agentsOnHosts(cfg, h)
	for _, host := range cfg.hostNames() {
		for _, a := range listed[host] {
			if a.Name == name {
				if a.Backend == headlessBackend {
					return id + " already has a headless worker; log " + workerLogPath(name), nil
				}
				if o.Focus {
					return "focused the agent already on " + id + onHost(host), cfg.herdrOn(h, host).Focus(name)
				}
				return id + " already has an agent (" + a.PaneID + ")" + onHost(host), nil
			}
		}
	}
	if o.Kind != "" && o.Kind != "auto" && !validKinds[o.Kind] {
		return "", fmt.Errorf("unknown agent kind %q (%s)", o.Kind, kindList("auto"))
	}
	b, err := (Beads{}).Show(id)
	if err != nil {
		return "", err
	}
	role, err := cfg.resolveRoleForBead(b, o.Role)
	if err != nil {
		return "", err
	}
	kind := o.Kind
	if kind == "" {
		kind = role.Agent
	}
	if kind == "" {
		kind = cfg.WorkerAgent
	}
	if kind == "auto" {
		kind = autoAgent(time.Now())
	}
	if !validKinds[kind] {
		return "", fmt.Errorf("unknown agent kind %q (%s)", kind, kindList("auto"))
	}
	if err := cfg.validateAgentThinking(kind); err != nil {
		return "", err
	}
	if kind == "pi" && role.Thinking != "" && !isValidPiThinkingLevel(role.Thinking) {
		return "", fmt.Errorf("role %q: invalid pi thinking level %q (want %s)", role.Name, role.Thinking, strings.Join(piThinkingLevels, ", "))
	}
	bd := Beads{actor: kind}
	if role.Worktree {
		if rn, ok := cfg.repoName(b); !ok {
			return "", fmt.Errorf("%s is labelled %s%s, which is not in repos; fix the label or add the repo", id, repoLabel, rn)
		}
	}
	if b.Status == StatusClosed {
		return "", fmt.Errorf("%s is closed", id)
	}
	if o.RolloutTarget != "" {
		if err := validateRolloutTarget(o.RolloutTarget); err != nil {
			return "", fmt.Errorf("--rollout-target: %w", err)
		}
		if role.Name != roleImplementer {
			return "", fmt.Errorf("--rollout-target applies only to implementer dispatches, not role %q (omit --role or use --role implementer)", role.Name)
		}
	}
	if err := checkDispatchResourceLocks(bd, effectiveBeadForAutoresearchLocks(cfg, b, role), o.Force); err != nil {
		return "", err
	}
	var (
		arExt          AutoresearchExtensionInfo
		arMaxIter      int
		arSpendUSD     string
		arManifestPath string
	)
	if role.Name == roleAutoresearch {
		if kind != "pi" {
			return "", fmt.Errorf("role %q requires --agent pi, got %q (pass --agent pi)", role.Name, kind)
		}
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
	if !role.Worktree && host != localHost {
		return "", fmt.Errorf("role %q has worktree = false and runs on %s host only", role.Name, localHost)
	}
	if role.Name == roleAutoresearch && host != localHost {
		return "", fmt.Errorf("role %q runs on %s host only", role.Name, localHost)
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
	// Local keeps its old behavior of carrying on when the list fails; a
	// remote host that can't be listed can't be dispatched to either.
	if err, ok := unreachable[host]; ok && host != localHost {
		return "", fmt.Errorf("%s: unreachable: %w", host, err)
	}
	roleInstr, err := loadRoleInstructions(role)
	if err != nil {
		return "", err
	}
	args := cfg.workerArgs(kind, cfg.launchBypass(b, host), role)
	if kind == "pi" {
		// Before the worktree/role dir and the claim, so a model pi can't run
		// leaves nothing behind.
		if args, err = cfg.piLaunchForRoleWithSkills(host, args, "worker", id, []string{arExt.Path}, []string{arExt.SkillsDir}); err != nil {
			return "", err
		}
	}
	hh := cfg.herdrOn(h, host)
	// A local Claude worker runs headless unless someone asked to watch it
	// (workers.go); everything else gets a pane.
	headless := cfg.HerdrWorkers.headless() && kind == "claude" && host == localHost && !o.Focus
	var (
		opened  Opened
		branch  string
		workdir string
		repoRef string
	)
	if role.Worktree {
		repo, _ := cfg.repoOn(host, b)
		if host != localHost {
			// An idle host's clone falls behind; cut the worktree from a fresh base.
			if out, err := cfg.hostExec(host, "git", "-C", repo, "fetch", "origin", cfg.BaseBranch).CombinedOutput(); err != nil {
				return "", fmt.Errorf("%s: git fetch origin %s in %s: %v: %s", host, cfg.BaseBranch, repo, err, strings.TrimSpace(string(out)))
			}
		}
		branch = branchFor(cfg.BranchPrefix, b)
		if headless {
			workdir, err = ensureLocalWorktree(cfg, repo, branch)
			if err != nil {
				return "", err
			}
		} else {
			opened, err = openOrCreateWorktree(cfg, hh, host, repo, branch, name, o.Focus)
			if err != nil {
				return "", err
			}
			workdir = opened.Path
		}
	} else {
		workdir, err = ensureRoleDir(id)
		if err != nil {
			return "", fmt.Errorf("role dir for %s: %w", id, err)
		}
		if !headless {
			opened, err = hh.WorkspaceCreate(workdir, name, o.Focus)
			if err != nil {
				return "", fmt.Errorf("workspace for %s (%s): %w", id, workdir, err)
			}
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
		_, arManifestPath, err = prepareAutoresearchCampaign(cfg, AutoresearchPrepareOpts{
			Bead:                id,
			Workdir:             workdir,
			HarnessDir:          o.HarnessDir,
			BaseRef:             cfg.BaseBranch,
			MaxIterations:       arMaxIter,
			SpendUSD:            arSpendUSD,
			ExtensionPath:       arExt.Path,
			ExtensionSHA256:     arExt.SHA256,
			ExtensionTreeSHA256: arExt.TreeSHA256,
			ExtensionFiles:      arExt.Files,
			FrozenPaths:         o.FrozenPaths,
		})
		if err != nil {
			return "", fmt.Errorf("prepare autoresearch manifest for %s: %w", id, err)
		}
	}
	if err := bd.Claim(id); err != nil && b.Status != StatusInProgress {
		return "", fmt.Errorf("claim %s: %w", id, err)
	}
	if err := setHostLabel(bd, b, host); err != nil {
		return "", fmt.Errorf("label %s %s%s (its dir is %s%s): %w", id, hostLabel, host, workdir, onHost(host), err)
	}
	if err := setRoleLabel(bd, b, role.Name); err != nil {
		return "", fmt.Errorf("label %s %s%s: %w", id, roleLabel, role.Name, err)
	}
	if role.Name == roleAutoresearch {
		if !b.HasLabel(autoresearchRunningLabel) {
			if err := bd.SetLabel(id, autoresearchRunningLabel, true); err != nil {
				return "", fmt.Errorf("label %s %s: %w", id, autoresearchRunningLabel, err)
			}
		}
		if cfg.Autoresearch.requireBenchLock() && !b.HasLabel(defaultBenchLockLabel) {
			if err := bd.SetLabel(id, defaultBenchLockLabel, true); err != nil {
				return "", fmt.Errorf("label %s %s: %w", id, defaultBenchLockLabel, err)
			}
		}
	}
	if !headless {
		tab := opened.PaneID[:strings.LastIndex(opened.PaneID, ":")] + ":t1"
		_ = hh.TabRename(tab, shortTitle(b.Title, 34))
	}
	// The brief says how to check the level, so an older notice is moot.
	clearAutonomyNotice(host, name)
	text := briefForRoleWithForge(b, role, branch, workdir, repoRef, cfg.linearKey(b), readInstructions(), roleInstr, cfg.repoUsesGitHub(cfg.repoFor(b)))
	if auto != "" {
		// The step is done once the worktree/role workspace is up; a failed
		// brief still leaves the dispatch on record.
		roleSuffix := ""
		if role.Name != roleImplementer {
			if target, terr := rolloutTarget(b); terr == nil && target != "" && role.Name == roleRollout {
				roleSuffix = " (" + role.Name + ", target " + target + ")"
			} else {
				roleSuffix = " (" + role.Name + ")"
			}
		}
		_ = bd.Note(id, fmt.Sprintf("%s dispatched %s%s%s — quartermaster dispatch", auto, kind, roleSuffix, onHost(host)))
	}
	env := workerEnvLine(cfg, host, kind, id, role.Name)
	if arManifestPath != "" {
		env += " QUARTERMASTER_AUTORESEARCH_MANIFEST=" + shellQuote(arManifestPath)
	}
	chain := func(summary string) (string, error) {
		if o.RolloutTarget == "" {
			return summary, nil
		}
		ch, cerr := chainRolloutBead(cfg, liveRolloutChainEnv(cfg), id, RolloutChainOpts{
			Target:      o.RolloutTarget,
			By:          o.By,
			SkipEnforce: true,
		})
		if cerr != nil {
			return summary, fmt.Errorf("started worker, but chaining rollout bead failed: %w", cerr)
		}
		return summary + "; " + ch.Message, nil
	}
	if kind == "claude" && host == localHost {
		// Its hooks report what it is doing (activity_hooks.go); a remote
		// host's worktree isn't reachable from here.
		installWorkerActivityHooks(workdir)
	}
	rec := workerSession{Task: id, Name: name, Harness: "claude", Kind: kind, Role: role.Name, Cwd: workdir, Branch: branch, Args: args}
	if headless {
		// A worker that stopped in this worktree picks its session back up
		// instead of starting over.
		prompt, resume, fresh := text, "", false
		env += claudeCompactWindowEnv(cfg)
		if prev, ok := loadWorkerSession(name); ok && prev.SessionID != "" && !prev.running() && prev.Cwd == workdir {
			// Past the context budget it starts fresh from a handoff
			// instead ([workers] fresh_context, workers.go).
			prompt, fresh = freshHeadlessBrief(cfg, prev, "quartermaster dispatched "+id+" to you again; continue where you left off.", func() (Bead, EffectiveRole, error) { return b, role, nil })
			if !fresh {
				resume = prev.SessionID
				prompt = "quartermaster dispatched " + id + " to you again; continue where you left off. The current brief follows.\n\n" + text
			}
		}
		launch := launchHeadlessWorker
		if fresh {
			launch = func(r workerSession, e, brief, _ string) (workerSession, error) {
				return rotateHeadlessWorker(r, e, brief)
			}
		}
		if _, err := launch(rec, env, prompt, resume); err != nil {
			return "", err
		}
		where := "headless, log " + workerLogPath(name)
		if !role.Worktree || role.Name != roleImplementer {
			return chain(fmt.Sprintf("started %s on %s (%s, role %s, dir %s)", kind, id, where, role.Name, workdir))
		}
		return chain(fmt.Sprintf("started %s on %s (%s, branch %s)", kind, id, where, branch))
	}
	_ = hh.Run(opened.PaneID, env)
	where := opened.PaneID + onHost(host)
	startedSummary := func() string {
		if !role.Worktree {
			return fmt.Sprintf("started %s on %s (%s, role %s, dir %s)", kind, id, where, role.Name, workdir)
		}
		if role.Name != roleImplementer {
			return fmt.Sprintf("started %s on %s (%s, role %s, branch %s)", kind, id, where, role.Name, branch)
		}
		return fmt.Sprintf("started %s on %s (%s, branch %s)", kind, id, where, branch)
	}
	if err := hh.AgentStart(name, kind, opened.PaneID, args...); err != nil {
		// A new worktree often opens on the agent's folder-trust prompt. The
		// ticker delivers the brief once someone answers it.
		if !strings.Contains(err.Error(), "agent_not_ready") {
			return "", fmt.Errorf("start %s in %s: %w", kind, where, err)
		}
		if err := queueBriefOn(host, name, text); err != nil {
			return "", err
		}
		h.Notify("quartermaster: "+id+" is waiting for you", "Answer its startup prompt (folder trust?) in "+where+"; the brief follows.")
		recordPaneWorker(rec, kind, host, opened)
		return chain(startedSummary() + "; it is at a startup prompt, the brief is queued")
	}
	recordPaneWorker(rec, kind, host, opened)
	if err := hh.Prompt(name, text); err != nil {
		return "", fmt.Errorf("brief %s: %w", name, err)
	}
	return chain(startedSummary())
}

// recordPaneWorker keeps a session record for a local Claude worker in a
// pane, so its pane can close when idle and reopen on its session later.
func recordPaneWorker(rec workerSession, kind, host string, opened Opened) {
	if kind != "claude" || host != localHost {
		return
	}
	now := time.Now().UTC()
	_, _ = updateWorkerSession(rec.Name, true, func(w *workerSession) {
		// What hooks recorded (session, last events) stays.
		w.Task, w.Harness, w.Kind, w.Role, w.Cwd, w.Branch, w.Args = rec.Task, rec.Harness, rec.Kind, rec.Role, rec.Cwd, rec.Branch, rec.Args
		w.Mode, w.Pane, w.Workspace, w.PID, w.PIDStart = herdrWorkersPane, opened.PaneID, opened.WorkspaceID, 0, ""
		w.PaneOpenedAt, w.ShownAt = now, now
	})
}

// resolve removes a finished bead's linked worktree and, once its PR merged,
// its local branch. It only ever touches a linked worktree herdr lists for the
// bead's branch, never the main checkout or a workspace other agents share.
// force resolves an open bead or a working agent's, and removes a worktree
// with modified or untracked files; without it, a dirty worktree is kept.
func resolve(cfg Config, h Herdr, id string, force bool) (_ string, err error) {
	if rpcExists(id) {
		return "", fmt.Errorf("native RPC worktree retained for session recovery; stop with quartermaster rpc stop %s before explicit cleanup (docs/pi-rpc.md)", id)
	}
	b, err := Beads{}.Show(id)
	if err != nil {
		return "", err
	}
	if b.Status != StatusClosed && !force {
		return "", fmt.Errorf("%s is %s; close it first or pass --force", id, b.Status)
	}
	if agents, err := h.Agents(); err == nil {
		for _, a := range agents {
			if a.Name == agentName(id) && a.Status == "working" && !force {
				return "", fmt.Errorf("%s's agent is still working", id)
			}
		}
	}
	if rec, ok := loadWorkerSession(agentName(id)); ok && rec.running() {
		if !force {
			return "", fmt.Errorf("%s's headless worker (pid %d) is still running", id, rec.PID)
		}
		// Its process group (claude and whatever it started) has to be gone
		// before its worktree goes.
		if err := stopWorkerProcess(rec.PID, rec.PIDStart); err != nil {
			return "", err
		}
	}
	defer func() {
		if err == nil {
			removeWorkerSession(agentName(id))
		}
	}()
	role, roleErr := cfg.resolveRoleForBead(b, "")
	_, hasDir := hasRoleDir(id)
	if hasDir || (roleErr == nil && !role.Worktree) {
		closeRoleWorkspace(h, agentName(id))
		rdir, existed, err := removeRoleDir(id)
		if err != nil {
			return "", err
		}
		execClose(id)
		if !existed {
			return "nothing to remove: no role directory for " + id, nil
		}
		return "removed role directory " + rdir, nil
	}
	repo := cfg.repoFor(b)
	target, branches, err := linkedWorktree(cfg, h, b)
	if err != nil {
		return "", err
	}
	if target == nil {
		return "nothing to remove: no linked worktree on " + strings.Join(branches, " or "), nil
	}
	if filepath.Clean(target.Path) == filepath.Clean(repo) {
		return "", fmt.Errorf("refusing to remove the main checkout %s", target.Path)
	}
	if target.WorkspaceID != "" {
		if err := h.WorktreeRemove(target.WorkspaceID, force); err != nil {
			return "", err
		}
	} else if out, err := exec.Command("git", gitWorktreeRemove(repo, target.Path, force)...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("git worktree remove: %v: %s", err, strings.TrimSpace(string(out)))
	}
	done := []string{"removed worktree " + target.Path}
	execClose(id)
	if cfg.repoUsesGitHub(repo) {
		if merged(repo, target.Branch) {
			if exec.Command("git", "-C", repo, "branch", "-D", target.Branch).Run() == nil {
				done = append(done, "deleted merged branch "+target.Branch)
			}
		} else {
			done = append(done, "kept branch "+target.Branch+" (no merged PR)")
		}
	} else if gitMergedBranch(repo, target.Branch, cfg.BaseBranch) {
		if exec.Command("git", "-C", repo, "branch", "-D", target.Branch).Run() == nil {
			done = append(done, "deleted merged branch "+target.Branch)
		}
	} else {
		done = append(done, "kept branch "+target.Branch+" (not merged into "+cfg.BaseBranch+")")
	}
	return strings.Join(done, "; "), nil
}

// closeRoleWorkspace closes any non-worktree Herdr workspace created for a
// worktree = false role worker. Never touches a git worktree workspace.
func closeRoleWorkspace(h Herdr, name string) {
	wss, err := h.Workspaces()
	if err != nil {
		return
	}
	for _, ws := range wss {
		if !ws.HasWorktree && ws.Label == name && ws.ID != "" {
			_ = h.WorkspaceClose(ws.ID)
		}
	}
}

// linkedWorktree is the linked worktree herdr lists for b's branch, or for its
// PR's head when the work moved to another branch; nil when there is none.
// branches is what it looked for.
func linkedWorktree(cfg Config, h Herdr, b Bead) (*Worktree, []string, error) {
	branches := []string{branchFor(cfg.BranchPrefix, b)}
	if pr, ok := loadState().PRs[b.ID]; ok && pr.Head != "" && pr.Head != branches[0] {
		branches = append(branches, pr.Head)
	}
	wts, err := h.Worktrees(cfg.repoFor(b))
	if err != nil {
		return nil, branches, err
	}
	for i, w := range wts {
		if w.Linked && slices.Contains(branches, w.Branch) {
			return &wts[i], branches, nil
		}
	}
	return nil, branches, nil
}

// gitWorktreeRemove is the git argv that removes path; force also removes a
// checkout with modified or untracked files.
func gitWorktreeRemove(repo, path string, force bool) []string {
	args := []string{"-C", repo, "worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	return append(args, path)
}

func merged(repo, branch string) bool {
	out, err := GH{repo: repo}.run("pr", "list", "--head", branch, "--state", "merged", "--json", "number", "--jq", "length")
	return err == nil && strings.TrimSpace(string(out)) != "0"
}

func gitMergedBranch(repo, branch, base string) bool {
	if strings.TrimSpace(branch) == "" {
		return false
	}
	if strings.TrimSpace(base) == "" {
		base = "main"
	}
	for _, ref := range []string{"origin/" + base, base} {
		if exec.Command("git", "-C", repo, "merge-base", "--is-ancestor", branch, ref).Run() == nil {
			return true
		}
	}
	return false
}

// clipboardBead reads a bead id from the Wayland clipboard (y in the board).
func clipboardBead() (string, error) {
	out, err := exec.Command("wl-paste", "-n").Output()
	if err != nil {
		return "", errors.New("clipboard is empty")
	}
	id := strings.TrimSpace(string(out))
	if id == "" || strings.ContainsAny(id, " \t\n/") {
		return "", fmt.Errorf("clipboard does not hold a bead id: %q", shortTitle(id, 40))
	}
	return id, nil
}

// coordinatorHome is where the coordinator agent runs: a folder of its own so
// it never edits the repository, primed by AGENTS.md and CLAUDE.md.
func coordinatorHome() string { return filepath.Join(stateDir(), "coordinator") }

// openCoordinator opens (or focuses) the coordinator itself, what
// `quartermaster coordinator` opens: in direct mode the one coordinator,
// exactly as before delegated mode existed (less any desk decisions a
// delegated run left, which it retires without waking anyone); in delegated
// mode Layer 2 (coordinatorLayer2Cmd). It never opens or focuses the desk
// session: `quartermaster desk` does (openDeskSession).
func openCoordinator(cfg Config, h Herdr, kind string) (string, error) {
	if cfg.Delegated() {
		var b strings.Builder
		err := coordinatorLayer2Cmd(cfg, liveCoordinatorCLIEnv(cfg, h), kind, &b)
		return strings.TrimSuffix(b.String(), "\n"), err
	}
	if _, err := reconcileDeskEventsFor(cfg, nil, nil); err != nil {
		fmt.Fprintln(os.Stderr, "quartermaster: desk inbox (direct mode):", err)
	}
	return openDirectCoordinator(cfg, h, kind)
}

// openDirectCoordinator opens or focuses the coordinator in its home, the
// direct-mode coordinator and `quartermaster coordinator --direct`. In
// delegated mode that is Layer 2 when it runs in herdr, so it starts with
// QUARTERMASTER_LAYER=exec; direct mode's start is unchanged. An agent of
// that name running in the desk session's directory is a desk session, not
// the coordinator, and is refused rather than focused.
func openDirectCoordinator(cfg Config, h Herdr, kind string) (string, error) {
	if agents, err := h.Agents(); err == nil {
		for _, a := range agents {
			if a.Name == cfg.CoordinatorName {
				if a.Cwd != "" && !sameDir(a.Cwd, coordinatorHome()) && sameDir(a.Cwd, cfg.deskDir()) {
					return "", fmt.Errorf("agent %s runs in %s, the desk session's directory, not the coordinator home %s: it is a desk session, so it was not focused as the coordinator; close it or rename it (herdr agent rename)", a.Name, a.Cwd, coordinatorHome())
				}
				relabelCoordinatorWorkspace(h, a.WorkspaceID)
				return "focused the coordinator", h.Focus(a.Name)
			}
		}
		// A coordinator still named flatcircle, kelpie or shepherd is this one; renaming it
		// here keeps a second coordinator from starting before the ticker does.
		if a, ok := legacyCoordinator(cfg, agents); ok {
			if err := h.Rename(a.PaneID, cfg.CoordinatorName); err != nil {
				return "", err
			}
			moveQueuedBrief(a.Name, cfg.CoordinatorName)
			relabelCoordinatorWorkspace(h, a.WorkspaceID)
			return "renamed the " + a.Name + " coordinator to " + cfg.CoordinatorName + " and focused it", h.Focus(cfg.CoordinatorName)
		}
	}
	if kind == "" {
		kind = cfg.CoordinatorAgent
	}
	if !validKinds[kind] {
		return "", fmt.Errorf("unknown agent kind %q (%s)", kind, kindList())
	}
	if err := cfg.validateAgentThinking(kind); err != nil {
		return "", err
	}
	home := coordinatorHome()
	if err := os.MkdirAll(home, 0o755); err != nil {
		return "", err
	}
	for _, f := range []string{"AGENTS.md", "CLAUDE.md"} {
		if err := os.WriteFile(filepath.Join(home, f), []byte(coordinatorGuide(cfg)), 0o644); err != nil {
			return "", err
		}
	}
	if err := writeBakedSkills(); err != nil {
		return "", err
	}
	opened, err := h.WorkspaceCreate(home, toolName, true)
	if err != nil {
		return "", err
	}
	_ = tickerStart(cfg)
	first := "Run `quartermaster context` and give me a short status: what needs me, what's in review, what's ready to start."
	first = withCoordinatorHandoff(cfg, first)
	args := cfg.coordinatorArgs(kind)
	if kind == "pi" {
		if args, err = cfg.piLaunch(localHost, args, "coordinator", ""); err != nil {
			return "", err
		}
	}
	env := cfg.agentEnv(kind)
	if cfg.Delegated() {
		env = layerEnvCommand(cfg, kind, layerExec)
	}
	_ = h.Run(opened.PaneID, env)
	if err := h.AgentStart(cfg.CoordinatorName, kind, opened.PaneID, args...); err != nil {
		if !strings.Contains(err.Error(), "agent_not_ready") {
			return "", err
		}
		if err := queueBrief(cfg.CoordinatorName, first); err != nil {
			return "", err
		}
		h.Notify("quartermaster: coordinator is waiting for you", "Answer its startup prompt (folder trust?); its first prompt follows.")
		return "started the coordinator in " + opened.PaneID + "; it is at a startup prompt", nil
	}
	if err := h.Prompt(cfg.CoordinatorName, first); err != nil {
		return "", err
	}
	return "started the coordinator in " + opened.PaneID, nil
}

// relabelCoordinatorWorkspace renames the coordinator's workspace, created
// with the tool's name as its label, from an old name to the current one. A
// label set by hand is left alone. It reports whether it renamed it.
func relabelCoordinatorWorkspace(h Herdr, workspace string) bool {
	if workspace == "" {
		return false
	}
	label, err := h.WorkspaceLabel(workspace)
	if err != nil || !isLegacyName(label) {
		return false
	}
	return h.WorkspaceRename(workspace, toolName) == nil
}

// Coordinator layers in delegated mode, as QUARTERMASTER_LAYER names them in
// each layer's environment. quartermaster-exec's environment also carries
// them as QUARTERMASTER_COORDINATOR_LAYER (coordinatorExecEnv).
const (
	layerEnv       = "QUARTERMASTER_LAYER"
	layerEnvLegacy = "QUARTERMASTER_COORDINATOR_LAYER"
	layerDesk      = "desk"
	layerExec      = "exec"
)

// coordinatorExecStartWait bounds how long starting quartermaster-exec waits
// for its socket to answer: pi's first get_state alone may take 30s.
const coordinatorExecStartWait = 45 * time.Second

// deskFirstPrompt is the desk session's first prompt.
const deskFirstPrompt = "Run `quartermaster context --view desk` and give me a short status: what needs me, what I've delegated, how the fleet is doing."

// layer2FirstPrompt is a herdr-backed Layer 2's first prompt.
const layer2FirstPrompt = "You are Layer 2 (delegated mode). Run `quartermaster context` and `quartermaster coordinator status`, then work the inbox and queued delegations."

// layer2Notice tells a herdr-backed Layer 2 that delegations are waiting.
// It names no delegation, so queueing it again for the next one is harmless.
const layer2Notice = "[quartermaster: automated, not the user, approves nothing] Delegations queued. Run `quartermaster coordinator status` and finish each with `" + coordinatorReplyHint + "`."

// coordinatorReplyHint is how Layer 2 reports on a delegation.
const coordinatorReplyHint = `quartermaster coordinator reply <id> --status parked|done|blocked|needs_tj|canceled --summary "..."`

// layerEnvCommand is agentEnv plus the layer the agent serves.
func layerEnvCommand(cfg Config, kind, layer string) string {
	return cfg.agentEnv(kind) + " " + layerEnv + "=" + shellQuote(layer)
}

// withEnvVar is env with key set to val, replacing any value it had.
func withEnvVar(env []string, key, val string) []string {
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return k == key
	})
	return append(out, key+"="+val)
}

// sameDir reports whether a and b name the same directory, through symlinks.
func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// withinDir reports whether path is dir or below it, through symlinks.
func withinDir(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	in := func(p, d string) bool {
		rel, err := filepath.Rel(d, p)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if in(filepath.Clean(path), filepath.Clean(dir)) {
		return true
	}
	rp, errP := filepath.EvalSymlinks(path)
	rd, errD := filepath.EvalSymlinks(dir)
	return errP == nil && errD == nil && in(rp, rd)
}

// layer2Name is Layer 2's name: quartermaster-exec over pi-rpc, else the
// herdr agent that keeps coordinator_name.
func layer2Name(cfg Config) string {
	if cfg.execBackend() == rpcBackend {
		return coordinatorExecActor
	}
	return cfg.CoordinatorName
}

// coordinatorExecServeArgv is the hidden subcommand that runs the
// quartermaster-exec supervisor, as startCoordinatorExec runs it.
func coordinatorExecServeArgv() []string { return []string{"coordinator", "serve-exec"} }

// ensureCoordinatorExec starts quartermaster-exec, or returns the one that
// runs; startCoordinatorExec never starts a second. Tests replace it.
var ensureCoordinatorExec = func(Config) (coordinatorExecStatus, error) {
	return startCoordinatorExec(coordinatorExecServeArgv(), coordinatorExecStartWait)
}

// serveCoordinatorExecCmd is `quartermaster coordinator serve-exec`: the
// quartermaster-exec supervisor in the foreground, until SIGTERM, SIGINT, a
// stop request or pi's exit. Its terminal hook records the delegations it
// finishes itself in the desk inbox, as `coordinator reply` does.
func serveCoordinatorExecCmd(cfg Config, restart []string) error {
	opts, err := coordinatorExecServeOptions(cfg)
	if err != nil {
		return err
	}
	if len(restart) == 2 {
		opts.ExpectedGeneration = restart[1]
		opts.FreshSession = restart[0] == "fresh"
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	return serveCoordinatorExec(ctx, opts)
}

// coordinatorExecServeOptions is how serve-exec starts pi: Layer 2's
// options with QUARTERMASTER_LAYER=exec, whatever layer the starting
// process served, and the desk inbox as its terminal hook and where the
// dialogs its pi raises go to the operator.
func coordinatorExecServeOptions(cfg Config) (coordinatorExecOptions, error) {
	if !cfg.Delegated() || cfg.execBackend() != rpcBackend {
		return coordinatorExecOptions{}, fmt.Errorf("quartermaster-exec runs only with coordinator_mode = %q and [delegated] exec_backend %q (coordinator_mode is %q, exec_backend %q)", coordinatorModeDelegated, rpcBackend, cfg.coordinatorMode(), cfg.execBackend())
	}
	// pi reads the coordinator home's guide when its session starts: every
	// supervisor start, the ticker's restarts included, gets the current
	// one, with its Layer 2 section.
	if err := ensureCoordinatorDir(cfg, coordinatorHome()); err != nil {
		return coordinatorExecOptions{}, err
	}
	opts, err := coordinatorExecOptionsFor(cfg)
	if err != nil {
		return coordinatorExecOptions{}, err
	}
	opts.Env = withEnvVar(opts.Env, layerEnv, layerExec)
	opts.OnTerminal = func(d Delegation) error {
		_, _, err := emitDeskDelegationEvent(d, time.Time{})
		return err
	}
	// The guard reads [agents.pi] ask from here to know which commands to
	// ask the operator about rather than block (pi/quartermaster.ts).
	if err := cfg.writePiControlConfig(); err != nil {
		return coordinatorExecOptions{}, err
	}
	opts.OnDecision = func(d layer2Decision) error {
		now := time.Now().UTC()
		logf := func(format string, args ...any) { fmt.Fprintf(os.Stderr, "quartermaster-exec: "+format+"\n", args...) }
		_, err := raiseLayer2Decision(d, func(p ApprovalPrompt) []DeskTapLink { return layer2TapLinks(cfg, p, now, logf) }, now)
		return err
	}
	return opts, nil
}

// firstByName indexes agents by name, keeping the first of a name.
func firstByName(agents []Agent) map[string]Agent {
	m := make(map[string]Agent, len(agents))
	for _, a := range agents {
		if _, seen := m[a.Name]; !seen {
			m[a.Name] = a
		}
	}
	return m
}

// checkLayerIdentities refuses, before anything starts or is focused, an
// agent that holds a layer's name but is not that layer: one named for the
// desk session running anywhere but the desk directory, a coordinator
// still running in herdr when Layer 2 is quartermaster-exec (a direct-mode
// coordinator left from before the switch: two coordinators would work one
// inbox), or a herdr Layer 2 outside the coordinator home. An agent whose
// directory herdr doesn't report is taken at its name.
func checkLayerIdentities(cfg Config, byName map[string]Agent) error {
	if a, ok := byName[cfg.deskName()]; ok && a.Cwd != "" && !sameDir(a.Cwd, cfg.deskDir()) {
		return fmt.Errorf("agent %s runs in %s, not the desk session's directory %s: it is not the desk session, so nothing was focused; close it, or set [delegated] desk_name", a.Name, a.Cwd, cfg.deskDir())
	}
	return checkLayer2Identity(cfg, byName)
}

// checkLayer2Identity is checkLayerIdentities for Layer 2 alone.
func checkLayer2Identity(cfg Config, byName map[string]Agent) error {
	coord, ok := byName[cfg.CoordinatorName]
	if !ok {
		if legacy, found := legacyCoordinator(cfg, slices.Collect(maps.Values(byName))); found {
			return fmt.Errorf("a coordinator still named %s is running; adopt it under %s with `quartermaster coordinator --direct` before delegated mode starts", legacy.Name, cfg.CoordinatorName)
		}
		return nil
	}
	if cfg.execBackend() == rpcBackend {
		return fmt.Errorf("coordinator %s (pane %s, in %s) is still running in herdr, but in delegated mode Layer 2 runs headless as %s in %s, and two coordinators would work one inbox: record a handoff (`quartermaster coordinator --handoff`) and exit it, or keep using it with `quartermaster coordinator --direct`", coord.Name, coord.PaneID, coord.Cwd, coordinatorExecActor, coordinatorHome())
	}
	if coord.Cwd != "" && !sameDir(coord.Cwd, coordinatorHome()) {
		return fmt.Errorf("agent %s runs in %s, not the coordinator home %s: it can't be Layer 2, so nothing was started or focused; close it or rename it", coord.Name, coord.Cwd, coordinatorHome())
	}
	return nil
}

// layer2State is how Layer 2 stood after ensureLayer2.
type layer2State struct {
	Name    string `json:"name"`
	Backend string `json:"backend"`
	Alive   bool   `json:"alive"`
	Started bool   `json:"started,omitempty"`
	Phase   string `json:"phase,omitempty"`
	PID     int    `json:"pid,omitempty"`
	Pane    string `json:"pane,omitempty"`
}

func (s layer2State) String() string {
	switch {
	case s.Backend == rpcBackend && s.Alive:
		return fmt.Sprintf("%s %s (pi-rpc, pid %d)", s.Name, s.Phase, s.PID)
	case s.Alive && s.Started:
		return fmt.Sprintf("%s started in %s", s.Name, s.Pane)
	case s.Alive:
		return fmt.Sprintf("%s running in %s", s.Name, s.Pane)
	}
	return s.Name + " down"
}

// ensureLayer2 makes Layer 2 alive in the coordinator home, after
// checkLayerIdentities passed: quartermaster-exec over pi-rpc, else the
// herdr agent named coordinator_name, started unfocused when missing.
func ensureLayer2(cfg Config, h Herdr, byName map[string]Agent) (layer2State, error) {
	s := layer2State{Name: layer2Name(cfg), Backend: cfg.execBackend()}
	if s.Backend == rpcBackend {
		// quartermaster-exec's pi starts in the coordinator home, where a
		// fresh state dir has no guide and a direct-mode run left one
		// without the Layer 2 section.
		if err := ensureCoordinatorDir(cfg, coordinatorHome()); err != nil {
			return s, err
		}
		st, err := ensureCoordinatorExec(cfg)
		s.Alive, s.Phase, s.PID = err == nil && st.Alive, st.Phase, st.PID
		if err == nil && !st.Alive {
			err = errCoordinatorExecDown
		}
		return s, err
	}
	if a, ok := byName[cfg.CoordinatorName]; ok {
		s.Alive, s.Pane = true, a.PaneID
		if cfg.claudeLayer2() {
			// Never a pi-rpc supervisor beside a Claude Layer 2.
			if err := retirePiSupervisor(false); err != nil {
				return s, err
			}
		}
		return s, nil
	}
	pane, err := startHerdrLayer2(cfg, h, "", false)
	if err != nil {
		return s, err
	}
	s.Alive, s.Started, s.Pane = true, true, pane
	return s, nil
}

// startHerdrLayer2 starts Layer 2 as a herdr agent named coordinator_name in
// the coordinator home, as kind (coordinator_agent when empty). It starts
// unfocused when the desk session or a delegation starts it, since the
// operator works in the desk session, and focused only for `quartermaster
// coordinator`, which opens the coordinator itself. It reads a coordinator
// handoff first, since it is the layer that takes over the coordinator's
// work.
func startHerdrLayer2(cfg Config, h Herdr, kind string, focus bool) (string, error) {
	if kind == "" {
		kind = cfg.layer2Kind()
	}
	if !validKinds[kind] {
		return "", fmt.Errorf("unknown coordinator_agent %q (%s)", kind, kindList())
	}
	if err := cfg.validateAgentThinking(kind); err != nil {
		return "", err
	}
	home := coordinatorHome()
	if err := os.MkdirAll(home, 0o755); err != nil {
		return "", err
	}
	for _, f := range []string{"AGENTS.md", "CLAUDE.md"} {
		if err := os.WriteFile(filepath.Join(home, f), []byte(coordinatorGuide(cfg)), 0o644); err != nil {
			return "", err
		}
	}
	if err := writeBakedSkills(); err != nil {
		return "", err
	}
	if kind == "claude" && cfg.claudeLayer2() {
		// A Claude Code session in the workers workspace that resumes its
		// recorded session (coordinator_claude.go).
		return startClaudeLayer2(cfg, h, focus)
	}
	args := cfg.coordinatorArgs(kind)
	if kind == "pi" {
		var err error
		if args, err = cfg.piLaunch(localHost, args, "coordinator", ""); err != nil {
			return "", err
		}
	}
	opened, err := h.WorkspaceCreate(home, toolName, focus)
	if err != nil {
		return "", err
	}
	_ = h.Run(opened.PaneID, layerEnvCommand(cfg, kind, layerExec))
	first := withCoordinatorHandoff(cfg, layer2FirstPrompt)
	if err := h.AgentStart(cfg.CoordinatorName, kind, opened.PaneID, args...); err != nil {
		if !strings.Contains(err.Error(), "agent_not_ready") {
			return "", err
		}
		if err := queueBrief(cfg.CoordinatorName, first); err != nil {
			return "", err
		}
		h.Notify("quartermaster: Layer 2 is waiting for you", "Answer the background coordinator's startup prompt (folder trust?); its first prompt follows.")
		return opened.PaneID, nil
	}
	return opened.PaneID, h.Prompt(cfg.CoordinatorName, first)
}

// errDeskDirectMode is `quartermaster desk` refusing direct mode, where no
// Layer 2 would work what a desk session delegates.
func errDeskDirectMode(cfg Config) error {
	return fmt.Errorf("quartermaster desk needs coordinator_mode = %q in config.toml (it is %q): the desk session talks with the operator while a background coordinator (Layer 2) does the work, and in direct mode nothing would work what it delegates, so nothing was started; set coordinator_mode = %q, or open the one coordinator with `quartermaster coordinator`", coordinatorModeDelegated, cfg.coordinatorMode(), coordinatorModeDelegated)
}

// openDeskSession is `quartermaster desk`: in delegated mode, refuse agents
// that hold a layer's name but are not that layer, start the ticker, make
// Layer 2 alive, then open or focus the desk session. A Layer 2 that would
// not start still leaves the desk session open, and is reported as an error.
// In direct mode it fails closed before it lists, starts or focuses
// anything: a desk session with no Layer 2 or ticker behind it would
// delegate into the void.
func openDeskSession(cfg Config, h Herdr, kind string) (string, error) {
	if !cfg.Delegated() {
		return "", errDeskDirectMode(cfg)
	}
	agents, err := h.Agents()
	if err != nil {
		return "", fmt.Errorf("delegated mode checks which layer each agent is before it starts or focuses one: list herdr agents: %w", err)
	}
	byName := firstByName(agents)
	if err := checkLayerIdentities(cfg, byName); err != nil {
		return "", err
	}
	if kind != "" && !validKinds[kind] {
		return "", fmt.Errorf("unknown agent kind %q (%s)", kind, kindList())
	}
	if _, exists := byName[cfg.deskName()]; !exists {
		deskKind := kind
		if deskKind == "" {
			deskKind = cfg.deskAgent()
		}
		if !validKinds[deskKind] {
			return "", fmt.Errorf("unknown agent kind %q (%s)", deskKind, kindList())
		}
		if err := cfg.validateDeskThinking(deskKind); err != nil {
			return "", err
		}
	}
	_ = tickerStart(cfg)
	l2, l2err := ensureLayer2(cfg, h, byName)
	msg, err := openDesk(cfg, h, kind, byName)
	if err != nil {
		return "", errors.Join(err, l2err)
	}
	if l2err != nil {
		return "", fmt.Errorf("%s, but Layer 2 (%s) is not running: %w; `quartermaster desk status` shows both layers", msg, l2.Name, l2err)
	}
	return msg + "; Layer 2: " + l2.String(), nil
}

// openDesk focuses the desk session, or starts it in the desk directory with
// deskGuide, QUARTERMASTER_LAYER=desk and, for pi, --quartermaster-desk.
func openDesk(cfg Config, h Herdr, kind string, byName map[string]Agent) (string, error) {
	if a, ok := byName[cfg.deskName()]; ok {
		return "focused the desk session" + agentKindNote(kind, a), h.Focus(a.Name)
	}
	if kind == "" {
		kind = cfg.deskAgent()
	}
	if !validKinds[kind] {
		return "", fmt.Errorf("unknown agent kind %q (%s)", kind, kindList())
	}
	if err := cfg.validateDeskThinking(kind); err != nil {
		return "", err
	}
	dir := cfg.deskDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	for _, f := range []string{"AGENTS.md", "CLAUDE.md"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(deskGuide(cfg)), 0o644); err != nil {
			return "", err
		}
	}
	if err := writeBakedSkills(); err != nil {
		return "", err
	}
	args := cfg.deskArgs(kind)
	if kind == "pi" {
		var err error
		if args, err = cfg.piLaunch(localHost, args, piDeskRole, ""); err != nil {
			return "", err
		}
	}
	opened, err := h.WorkspaceCreate(dir, cfg.deskName(), true)
	if err != nil {
		return "", err
	}
	_ = h.Run(opened.PaneID, layerEnvCommand(cfg, kind, layerDesk))
	if err := h.AgentStart(cfg.deskName(), kind, opened.PaneID, args...); err != nil {
		if !strings.Contains(err.Error(), "agent_not_ready") {
			return "", err
		}
		if err := queueBrief(cfg.deskName(), deskFirstPrompt); err != nil {
			return "", err
		}
		h.Notify("quartermaster: the desk session is waiting for you", "Answer its startup prompt (folder trust?); its first prompt follows.")
		return "started the desk session in " + opened.PaneID + "; it is at a startup prompt", nil
	}
	if err := h.Prompt(cfg.deskName(), deskFirstPrompt); err != nil {
		return "", err
	}
	return "started the desk session in " + opened.PaneID, nil
}

// Exit codes of `quartermaster coordinator ask --wait`, `desk ask --wait`
// and `desk wait`, by how the delegation stood when the wait ended. done
// exits 0, and an error that kept it from being delegated or watched
// exits 1.
const (
	delegationExitBlocked  = 3
	delegationExitNeedsTJ  = 4
	delegationExitCanceled = 5
	delegationExitTimeout  = 6
	delegationExitParked   = 7 // waiting on the operator
)

// delegationExitCode is the exit code for a settled delegation: finished,
// or parked.
func delegationExitCode(d Delegation) int {
	switch {
	case d.Canceled:
		return delegationExitCanceled
	case d.State == DelegationDone:
		return 0
	case d.State == DelegationNeedsTJ:
		return delegationExitNeedsTJ
	case d.State == DelegationParked:
		return delegationExitParked
	}
	return delegationExitBlocked
}

// The two delegated-mode commands, as status and ask (which both run) name
// them in their usage and hints: the desk session's and Layer 2's.
const (
	deskCLI        = "desk"
	coordinatorCLI = "coordinator"
)

// coordinatorSubcommands are what `quartermaster coordinator <sub>` takes.
// serve-exec is hidden: it is how startCoordinatorExec runs the supervisor.
var coordinatorSubcommands = map[string]bool{"status": true, "ask": true, "reply": true, "restart": true, "metrics": true, "serve-exec": true}

// deskSubcommands are the desk side of the delegated CLI. reply stays Layer 2's.
var deskSubcommands = map[string]bool{"status": true, "ask": true, "action": true, "ack": true}

// coordinatorCLIEnv is what the coordinator subcommands reach beyond the
// state directory; tests replace it.
type coordinatorCLIEnv struct {
	agents     func() ([]Agent, error)
	ensureExec func(Config) (coordinatorExecStatus, error)
	execStatus func() (coordinatorExecStatus, error)
	enqueue    func(Delegation) (coordinatorExecReply, error)
	// startLayer2 starts a herdr Layer 2 as kind (coordinator_agent when
	// empty), focused or not, and returns its pane.
	startLayer2 func(kind string, focus bool) (string, error)
	startTicker func() error
	focus       func(string) error
	// closePane closes a herdr pane (a Claude Layer 2 restart).
	closePane func(string) error
	// handoff records a coordinator handoff for reason; used before a
	// transport switch closes the Herdr Layer 2.
	handoff func(string) (CoordinatorHandoffResult, error)
	// delegations lists non-terminal delegations; a transport switch
	// distinguishes queued/running work from reported parked results.
	delegations func() ([]Delegation, error)
	tail        func(int) ([]string, error)
	wakeDesk    func([]Agent, time.Time) bool
	getenv      func(string) string
	getwd       func() (string, error)
	poll        time.Duration
	now         func() time.Time
	// check reads a finished delegation's beads and PRs when the desk
	// session's wait ends (delegation_check.go); nil checks nothing.
	check func(Delegation) *delegationCheck
	// stdin is what `coordinator reply --result -` reads; os.Stdin when nil.
	stdin io.Reader
}

func liveCoordinatorCLIEnv(cfg Config, h Herdr) coordinatorCLIEnv {
	return coordinatorCLIEnv{
		agents:      h.Agents,
		ensureExec:  func(c Config) (coordinatorExecStatus, error) { return ensureCoordinatorExec(c) },
		execStatus:  coordinatorExecStatusNow,
		enqueue:     enqueueCoordinatorExecDelegation,
		startLayer2: func(kind string, focus bool) (string, error) { return startHerdrLayer2(cfg, h, kind, focus) },
		startTicker: func() error { return tickerStart(cfg) },
		focus:       h.Focus,
		closePane:   h.PaneClose,
		handoff: func(reason string) (CoordinatorHandoffResult, error) {
			return recordCoordinatorSwitchHandoff(cfg, h, reason)
		},
		delegations: ActiveDelegations,
		tail:        tailCoordinatorExec,
		wakeDesk:    func(agents []Agent, at time.Time) bool { return wakeDeskSession(cfg, agents, at) },
		getenv:      os.Getenv,
		getwd:       os.Getwd,
		poll:        delegationDefaultPoll,
		now:         time.Now,
		check:       liveDelegationCheck(cfg),
		stdin:       os.Stdin,
	}
}

// coordinatorSubCmd runs `quartermaster coordinator status|ask|reply|serve-exec`.
func coordinatorSubCmd(cfg Config, env coordinatorCLIEnv, args []string, out io.Writer) error {
	switch args[0] {
	case "status":
		return coordinatorStatusCmd(cfg, env, coordinatorCLI, args[1:], out)
	case "ask":
		return coordinatorAskCmd(cfg, env, coordinatorCLI, args[1:], out)
	case "reply":
		return coordinatorReplyCmd(cfg, env, args[1:], out)
	case "restart":
		if cfg.claudeLayer2() {
			return restartClaudeLayer2Cmd(cfg, env, args[1:], out)
		}
		if switched, err := switchCoordinatorToPiRPCCmd(cfg, env, args[1:], out); switched || err != nil {
			return err
		}
		return restartCoordinatorCmd(cfg, args[1:], out)
	case "metrics":
		return coordinatorMetricsCmd(args[1:], env.now(), out)
	case "serve-exec":
		if len(args) != 1 && !(len(args) == 3 && (args[1] == "resume" || args[1] == "fresh") && args[2] != "") {
			return errors.New("usage: quartermaster coordinator serve-exec")
		}
		return serveCoordinatorExecCmd(cfg, args[1:])
	}
	return fmt.Errorf("unknown coordinator command %q (want status, ask, reply, restart or metrics)", args[0])
}

// deskSubCmd runs `quartermaster desk status|ask|action|ack`.
func deskSubCmd(cfg Config, env coordinatorCLIEnv, args []string, out io.Writer) error {
	switch args[0] {
	case "status":
		return coordinatorStatusCmd(cfg, env, deskCLI, args[1:], out)
	case "ask":
		return coordinatorAskCmd(cfg, env, deskCLI, args[1:], out)
	case "action":
		return deskActionCmd(cfg, env, args[1:], out)
	case "ack":
		return deskAckCmd(env, args[1:], out)
	}
	return errUnknownDeskCommand(args[0])
}

const deskAckUsage = "usage: quartermaster desk ack <delegation-id|event-id>... [--json]"

// deskAckCmd is `quartermaster desk ack`: the desk session acknowledges
// what it has relayed, archiving it from the desk inbox (ackDeskEvents): a
// delegation's results once it told the operator, or a decision nothing
// else clears (an alert or notice on a manual condition) once the operator
// saw it. It refuses a decision that waits on an answer or a live cause,
// and a Layer 2 caller: the desk inbox is the desk session's. It works in
// either mode, since direct mode keeps delegation results for it. It never
// reads or writes <state>/inbox.
func deskAckCmd(env coordinatorCLIEnv, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("desk ack", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return errors.New(deskAckUsage)
	}
	if layer2Caller(env.getenv) {
		return fmt.Errorf("desk ack is the desk session's: the background coordinator (%s=%s) reports with `%s`, and the desk session acknowledges what it relayed", layerEnv, layerExec, coordinatorReplyHint)
	}
	acks, err := ackDeskEvents(pos)
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSONLine(out, map[string]any{"acknowledged": acks})
	}
	for _, a := range acks {
		line := "acknowledged " + a.ID
		if a.Already {
			line = a.ID + ": already acknowledged"
		} else {
			kinds := make([]string, len(a.Kinds))
			for i, k := range a.Kinds {
				kinds[i] = string(k)
			}
			line += " (" + strings.Join(kinds, ", ") + ")"
		}
		if _, err := fmt.Fprintln(out, line); err != nil {
			return err
		}
	}
	return nil
}

// deskOpenAttach runs the thin terminal client when bare `quartermaster desk`
// attaches under `[desk] daemon = true`; tests may override it.
var deskOpenAttach = runDeskAttach

// deskOpenCmd is bare `quartermaster desk [--agent K] [--direct] [--no-start]`.
// With default `[desk] daemon = false`, it opens or focuses the in-process desk
// session (openDeskSession) unchanged. With opt-in `[desk] daemon = true` and
// without `--direct`, it attaches to the supervised background desk daemon
// (auto-starting it cleanly if stopped unless `--no-start`).
func deskOpenCmd(cfg Config, h Herdr, kind string, direct, noStart bool, pos []string, flags *flag.FlagSet) error {
	if cfg.Desk.Daemon {
		if err := deskDaemonOpenArgsCheck(pos, flags, direct, noStart); err != nil {
			return err
		}
		if !direct {
			if layer2Caller(os.Getenv) {
				op := cfg.operatorName()
				return fmt.Errorf("%w: `quartermaster desk` acts as %s (%s=%s); run each step as yourself (--by coordinator, the default) so the bead's autonomy level decides, and leave a step above it on its bead as needs_me for %s",
					errLayer2Operator, op, layerEnv, layerExec, op)
			}
			if !cfg.Delegated() {
				return errDeskDirectMode(cfg)
			}
			return deskOpenAttach(cfg, deskAttachOpts{
				Start:  !noStart,
				Wait:   deskDaemonStartWait,
				Limit:  deskDaemonEventDefaultLimit,
				Stdin:  os.Stdin,
				Stdout: os.Stdout,
				Getenv: os.Getenv,
			})
		}
	} else {
		if err := deskOpenArgsCheck(pos, flags); err != nil {
			return err
		}
	}
	msg, err := openDeskSession(cfg, h, kind)
	if err != nil {
		h.Notify("quartermaster: desk failed", err.Error())
		return err
	}
	fmt.Println(msg)
	return nil
}

// deskOpenArgsCheck refuses what bare `quartermaster desk` (with default
// `[desk] daemon = false`) doesn't take: a subcommand after flags, any other
// positional argument, or any flag set on the shared flag set but --agent.
func deskOpenArgsCheck(pos []string, flags *flag.FlagSet) error {
	if len(pos) > 0 {
		if _, reg := lookupSubcommand(cmdParentDesk, pos); deskSubcommands[pos[0]] || reg {
			return fmt.Errorf("put flags after the subcommand: quartermaster desk %s [flags]", pos[0])
		}
		return errUnknownDeskCommand(pos[0])
	}
	var set []string
	flags.Visit(func(f *flag.Flag) {
		if f.Name != "agent" {
			set = append(set, "--"+f.Name)
		}
	})
	if len(set) > 0 {
		return fmt.Errorf("desk takes only --agent, not %s (`quartermaster coordinator` takes --direct, --exec and --handoff; `desk status` and `desk ask` take their flags after the subcommand)", strings.Join(set, ", "))
	}
	return nil
}

// deskDaemonOpenArgsCheck validates flags for bare `quartermaster desk` when
// opt-in `[desk] daemon = true` is enabled.
func deskDaemonOpenArgsCheck(pos []string, flags *flag.FlagSet, direct, noStart bool) error {
	if len(pos) > 0 {
		if _, reg := lookupSubcommand(cmdParentDesk, pos); deskSubcommands[pos[0]] || reg {
			return fmt.Errorf("put flags after the subcommand: quartermaster desk %s [flags]", pos[0])
		}
		return errUnknownDeskCommand(pos[0])
	}
	if direct && noStart {
		return errors.New("desk: --direct and --no-start are exclusive")
	}
	var set []string
	agentSet := false
	flags.Visit(func(f *flag.Flag) {
		if direct {
			if f.Name != "direct" && f.Name != "agent" {
				set = append(set, "--"+f.Name)
			}
			return
		}
		if f.Name == "agent" {
			agentSet = true
			return
		}
		if f.Name != "no-start" {
			set = append(set, "--"+f.Name)
		}
	})
	if agentSet {
		return errors.New("desk ([desk] daemon = true): --agent requires --direct (the supervised background desk daemon runs pi only)")
	}
	if len(set) > 0 {
		if direct {
			return fmt.Errorf("desk --direct takes only --agent, not %s", strings.Join(set, ", "))
		}
		return fmt.Errorf("desk ([desk] daemon = true) takes only --direct or --no-start, not %s", strings.Join(set, ", "))
	}
	return nil
}

// errUnknownDeskCommand directs coordinator-only subcommands to Layer 2.
func errUnknownDeskCommand(sub string) error {
	if coordinatorSubcommands[sub] {
		return fmt.Errorf("unknown desk command %q (status, ask, action or ack): %s is Layer 2's, `quartermaster coordinator %s`", sub, sub, sub)
	}
	return fmt.Errorf("unknown desk command %q (status, ask, action or ack)", sub)
}

// coordinatorLayerStatus is one layer in `coordinator status`.
type coordinatorLayerStatus struct {
	Rotation     *execRotation `json:"rotation,omitempty"`
	SessionID    string        `json:"session_id,omitempty"`
	RotationHold string        `json:"rotation_hold,omitempty"`
	Layer        string        `json:"layer"`
	Name         string        `json:"name"`
	Kind         string        `json:"kind,omitempty"`
	Backend      string        `json:"backend"`
	Alive        bool          `json:"alive"`
	Status       string        `json:"status,omitempty"`
	Pane         string        `json:"pane,omitempty"`
	PID          int           `json:"pid,omitempty"`
	Pending      int           `json:"pending,omitempty"`
	Stale        bool          `json:"stale,omitempty"`
	Dir          string        `json:"dir"`
	Cwd          string        `json:"cwd,omitempty"`
	// CwdOK is whether the layer runs in its own directory; null when herdr
	// doesn't report a directory or the layer isn't running.
	CwdOK *bool  `json:"cwd_ok"`
	Error string `json:"error,omitempty"`
	// Harness is "claude" for a Claude Code Layer 2, whose status line is
	// claudeLayer2StatusLine's.
	Harness string `json:"harness,omitempty"`
	// TaskCoordinators are the pi-rpc supervisor's running task
	// coordinators, one per task (coordinator_lanes.go).
	TaskCoordinators []execLaneStatus `json:"task_coordinators,omitempty"`
}

// coordinatorSelfStatus is the calling session's QUARTERMASTER_LAYER against
// the layer its directory belongs to.
type coordinatorSelfStatus struct {
	Layer    string `json:"layer,omitempty"`
	Cwd      string `json:"cwd,omitempty"`
	CwdLayer string `json:"cwd_layer,omitempty"`
	Aligned  bool   `json:"aligned"`
}

// coordinatorStatusDoc is `quartermaster coordinator status --json`.
type coordinatorStatusDoc struct {
	Mode              string                  `json:"mode"`
	Coordinator       *coordinatorLayerStatus `json:"coordinator,omitempty"`
	Desk              *coordinatorLayerStatus `json:"desk,omitempty"`
	Exec              *coordinatorLayerStatus `json:"exec,omitempty"`
	Delegations       []Delegation            `json:"delegations"`
	DecisionsNeeded   int                     `json:"decisions_needed"`
	DelegationResults int                     `json:"delegation_results"`
	Self              coordinatorSelfStatus   `json:"self"`
	Errors            []string                `json:"errors,omitempty"`
}

// herdrLayerStatus describes the herdr agent named name for layer, or that
// it isn't running.
func herdrLayerStatus(layer, name, kind, dir string, byName map[string]Agent) *coordinatorLayerStatus {
	s := &coordinatorLayerStatus{Layer: layer, Name: name, Kind: kind, Backend: execBackendHerdr, Dir: dir}
	if a, ok := byName[name]; ok {
		s.Alive, s.Status, s.Pane, s.Cwd = true, a.Status, a.PaneID, a.Cwd
		if a.Kind != "" {
			s.Kind = a.Kind
		}
		if a.Cwd != "" {
			ok := sameDir(a.Cwd, dir)
			s.CwdOK = &ok
		}
	}
	return s
}

// coordinatorSelf reads the calling session's layer and directory.
func coordinatorSelf(cfg Config, env coordinatorCLIEnv) coordinatorSelfStatus {
	s := coordinatorSelfStatus{Layer: env.getenv(layerEnv)}
	if s.Layer == "" {
		s.Layer = env.getenv(layerEnvLegacy)
	}
	if wd, err := env.getwd(); err == nil {
		s.Cwd = wd
		switch {
		case withinDir(wd, cfg.deskDir()):
			s.CwdLayer = layerDesk
		case withinDir(wd, coordinatorHome()):
			s.CwdLayer = layerExec
		}
	}
	if cfg.Delegated() {
		s.Aligned = s.Layer == s.CwdLayer
	} else {
		s.Aligned = s.Layer == "" // direct mode has no layers
	}
	return s
}

// buildCoordinatorStatus gathers both layers, the delegations and the desk
// inbox's counts. What it can't read is listed in Errors, not fatal.
func buildCoordinatorStatus(cfg Config, env coordinatorCLIEnv) coordinatorStatusDoc {
	doc := coordinatorStatusDoc{Mode: cfg.coordinatorMode(), Delegations: []Delegation{}}
	agents, err := env.agents()
	if err != nil {
		doc.Errors = append(doc.Errors, "herdr agents: "+err.Error())
	}
	byName := firstByName(agents)
	if !cfg.Delegated() {
		doc.Coordinator = herdrLayerStatus(coordinatorModeDirect, cfg.CoordinatorName, cfg.CoordinatorAgent, coordinatorHome(), byName)
	} else {
		doc.Desk = herdrLayerStatus(layerDesk, cfg.deskName(), cfg.deskAgent(), cfg.deskDir(), byName)
		doc.Exec = layer2LayerStatus(cfg, byName, env.execStatus)
	}
	if active, err := ActiveDelegations(); err != nil {
		doc.Errors = append(doc.Errors, "delegations: "+err.Error())
	} else {
		for _, d := range active {
			d.Events = nil
			doc.Delegations = append(doc.Delegations, d)
		}
	}
	if items, err := readDeskEvents(); err != nil {
		doc.Errors = append(doc.Errors, "desk inbox: "+err.Error())
	} else {
		for _, it := range items {
			if it.Kind == DeskDecisionNeeded {
				doc.DecisionsNeeded++
			} else {
				doc.DelegationResults++
			}
		}
	}
	doc.Self = coordinatorSelf(cfg, env)
	return doc
}

// coordinatorStatusCmd is `quartermaster coordinator status`, and `desk
// status` when cli is deskCLI: the same report either way. Given a
// delegation id it reports that one delegation instead, open or finished,
// with its result (delegationStatusCmd).
func coordinatorStatusCmd(cfg Config, env coordinatorCLIEnv, cli string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet(cli+" status", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 1 && strings.HasPrefix(pos[0], "dlg-") {
		return delegationStatusCmd(env, pos[0], *jsonOut, out)
	}
	if len(pos) > 0 {
		return fmt.Errorf("usage: quartermaster %s status [--json]", cli)
	}
	doc := buildCoordinatorStatus(cfg, env)
	if *jsonOut {
		b, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "%s\n", b)
		return err
	}
	_, err = io.WriteString(out, renderCoordinatorStatus(doc, env.now()))
	return err
}

// delegationStatusCmd is `coordinator status <id>` and `desk status <id>`:
// one delegation, open or finished, without its event log. --json prints
// it as one JSON object, its typed result included once it has one.
func delegationStatusCmd(env coordinatorCLIEnv, id string, jsonOut bool, out io.Writer) error {
	d, err := GetDelegation(id)
	if err != nil {
		return err
	}
	d = delegationView(d)
	if jsonOut {
		b, err := json.Marshal(d)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "%s\n", b)
		return err
	}
	_, err = io.WriteString(out, renderDelegationStatus(d, env.now()))
	return err
}

// renderDelegationStatus is `status <id>`'s text: how the delegation
// stands, then its result's typed fields.
func renderDelegationStatus(d Delegation, now time.Time) string {
	var b strings.Builder
	bead := ""
	if d.Bead != "" {
		bead = " bead " + d.Bead
	}
	fmt.Fprintf(&b, "%s %s %s%s — %s\n", d.ID, d.State, ago(d.CreatedAt, now), bead, shortTitle(d.Goal, 100))
	if d.Terminal {
		fmt.Fprintf(&b, "  %s\n", strings.TrimPrefix(delegationOutcomeLine(d), d.ID+" "))
	} else if d.Summary != "" {
		fmt.Fprintf(&b, "  %s\n", oneLine(d.Summary))
	}
	r := d.Result
	if r == nil {
		return b.String()
	}
	for _, c := range r.Changes {
		line := "  change: " + c.Kind
		for _, f := range []string{c.URL, c.State, c.Head} {
			if f != "" {
				line += " " + f
			}
		}
		fmt.Fprintf(&b, "%s (%s)\n", line, c.Source)
	}
	for _, a := range r.Artifacts {
		fmt.Fprintf(&b, "  artifact: %s\n", a.Path)
	}
	if len(r.OpenDecisions) > 0 {
		fmt.Fprintf(&b, "  open decisions: %s\n", strings.Join(r.OpenDecisions, ", "))
	}
	if r.NothingChanged {
		fmt.Fprintln(&b, "  nothing changed")
	}
	for _, n := range r.Next {
		fmt.Fprintf(&b, "  next: %s\n", oneLine(n))
	}
	return b.String()
}

// renderCoordinatorStatus is `coordinator status`'s text.
func renderCoordinatorStatus(doc coordinatorStatusDoc, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "mode: %s\n", doc.Mode)
	for _, l := range []struct {
		label string
		s     *coordinatorLayerStatus
	}{{"coordinator", doc.Coordinator}, {"desk", doc.Desk}, {"Layer 2", doc.Exec}} {
		if l.s != nil {
			fmt.Fprintf(&b, "%s: %s\n", l.label, l.s.line())
			if r := l.s.Rotation; r != nil {
				fmt.Fprintf(&b, "  rotation: %s (%s) %s -> %s\n", r.Result, r.Reason, r.OldID, r.NewID)
			}
			if l.s.RotationHold != "" {
				fmt.Fprintf(&b, "  delivery paused: %s\n", l.s.RotationHold)
			}
		}
	}
	if doc.Mode == coordinatorModeDelegated || len(doc.Delegations) > 0 || doc.DelegationResults > 0 {
		fmt.Fprintf(&b, "delegations: %d active, %d results waiting for the desk session\n", len(doc.Delegations), doc.DelegationResults)
		for _, d := range doc.Delegations {
			bead := ""
			if d.Bead != "" {
				bead = " bead " + d.Bead
			}
			fmt.Fprintf(&b, "  %s %s %s%s — %s\n", d.ID, d.State, ago(d.CreatedAt, now), bead, shortTitle(d.Goal, 100))
		}
		if len(doc.Delegations) > 0 {
			fmt.Fprintf(&b, "  report on one with: %s\n", coordinatorReplyHint)
		}
	}
	if doc.Mode == coordinatorModeDelegated || doc.DecisionsNeeded > 0 {
		fmt.Fprintf(&b, "decisions waiting on the operator: %d\n", doc.DecisionsNeeded)
	}
	self := doc.Self
	layer := self.Layer
	if layer == "" {
		layer = "unset"
	}
	where := self.CwdLayer
	if where == "" {
		where = "no layer's directory"
	}
	verdict := "aligned"
	if !self.Aligned {
		verdict = "NOT aligned"
	}
	fmt.Fprintf(&b, "you: %s=%s in %s (%s): %s\n", layerEnv, layer, self.Cwd, where, verdict)
	for _, e := range doc.Errors {
		fmt.Fprintf(&b, "error: %s\n", e)
	}
	return b.String()
}

func (s coordinatorLayerStatus) line() string {
	if s.Harness == coordinatorHarnessClaude {
		return claudeLayer2StatusLine(s)
	}
	kind := ""
	if s.Kind != "" {
		kind = " (" + s.Kind + ", " + s.Backend + ")"
	}
	if !s.Alive {
		line := s.Name + kind + " not running"
		if s.Stale {
			line += " (stale: its supervisor died)"
		}
		if s.Error != "" {
			line += ": " + s.Error
		}
		return line
	}
	parts := []string{s.Name + kind}
	if s.Status != "" {
		parts = append(parts, s.Status)
	}
	if s.Pane != "" {
		parts = append(parts, "pane "+s.Pane)
	}
	if s.PID > 0 {
		parts = append(parts, fmt.Sprintf("pid %d", s.PID))
	}
	if s.Backend == rpcBackend {
		parts = append(parts, fmt.Sprintf("%d pending", s.Pending))
	}
	if n := len(s.TaskCoordinators); n > 0 {
		tasks := make([]string, n)
		for i, l := range s.TaskCoordinators {
			tasks[i] = l.Task
		}
		parts = append(parts, fmt.Sprintf("%d task coordinators (%s)", n, strings.Join(tasks, ", ")))
	}
	switch {
	case s.CwdOK == nil:
		parts = append(parts, "in "+s.Dir+" (directory unreported)")
	case *s.CwdOK:
		parts = append(parts, "in "+s.Dir)
	default:
		parts = append(parts, fmt.Sprintf("in %s, NOT its directory %s", s.Cwd, s.Dir))
	}
	return strings.Join(parts, ", ")
}

// ensureLayer2Live makes Layer 2 alive before anything is delegated to it:
// quartermaster-exec started or revived, or the herdr agent started
// unfocused.
func ensureLayer2Live(cfg Config, env coordinatorCLIEnv) (layer2State, error) {
	byName, err := layer2Agents(cfg, env)
	if err != nil {
		return layer2State{Name: layer2Name(cfg), Backend: cfg.execBackend()}, err
	}
	return startLayer2Live(cfg, env, byName, "", false)
}

// layer2Agents lists herdr's agents by name and refuses one that holds
// Layer 2's name but is not Layer 2 (checkLayer2Identity). Over pi-rpc a
// listing that fails refuses nothing: quartermaster-exec runs outside herdr.
func layer2Agents(cfg Config, env coordinatorCLIEnv) (map[string]Agent, error) {
	agents, err := env.agents()
	if err != nil {
		if cfg.execBackend() == rpcBackend {
			return map[string]Agent{}, nil
		}
		return nil, fmt.Errorf("list herdr agents to find Layer 2 (%s): %w", layer2Name(cfg), err)
	}
	byName := firstByName(agents)
	return byName, checkLayer2Identity(cfg, byName)
}

// startLayer2Live makes Layer 2 alive once layer2Agents passed:
// quartermaster-exec started or revived, or, when byName lacks it, the
// herdr agent started as kind (coordinator_agent when empty), focused when
// focus is set.
func startLayer2Live(cfg Config, env coordinatorCLIEnv, byName map[string]Agent, kind string, focus bool) (layer2State, error) {
	s := layer2State{Name: layer2Name(cfg), Backend: cfg.execBackend()}
	if s.Backend == rpcBackend {
		if err := ensureCoordinatorDir(cfg, coordinatorHome()); err != nil {
			return s, err
		}
		st, err := env.ensureExec(cfg)
		if err == nil && !st.Alive {
			err = errCoordinatorExecDown
		}
		s.Alive, s.Phase, s.PID = err == nil, st.Phase, st.PID
		return s, err
	}
	if a, ok := byName[cfg.CoordinatorName]; ok {
		s.Alive, s.Pane = true, a.PaneID
		if cfg.claudeLayer2() {
			// Never a pi-rpc supervisor beside a Claude Layer 2.
			if err := retirePiSupervisor(false); err != nil {
				return s, err
			}
		}
		return s, nil
	}
	pane, err := env.startLayer2(kind, focus)
	if err != nil {
		return s, err
	}
	s.Alive, s.Started, s.Pane = true, true, pane
	return s, nil
}

// notifyHerdrLayer2 queues layer2Notice for a herdr-backed Layer 2, which
// the ticker delivers once the agent is idle. A brief already queued for it
// (its first prompt, at a startup prompt) is left alone: that prompt sends
// it to `coordinator status` anyway. It reports whether it queued.
func notifyHerdrLayer2(cfg Config) (bool, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return false, err
	} else if ok {
		msgs, lerr := rt.ops.ListOutbox(context.Background(), localHost)
		if lerr != nil {
			return false, lerr
		}
		for _, m := range msgs {
			if m.Agent == cfg.CoordinatorName && m.Kind == "brief" && len(m.Body) > 0 {
				return false, nil
			}
		}
		return true, queueBrief(cfg.CoordinatorName, layer2Notice)
	}
	path := filepath.Join(outboxDir(), cfg.CoordinatorName+".md")
	if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
		return false, nil
	}
	return true, queueBrief(cfg.CoordinatorName, layer2Notice)
}

// delegationView is a delegation as the coordinator subcommands print it:
// without its event log.
func delegationView(d Delegation) Delegation {
	d.Events = nil
	return d
}

// delegationOutcomeLine is one line on how a delegation stands.
func delegationOutcomeLine(d Delegation) string {
	line := d.ID + " " + deskDelegationOutcome(d)
	if d.Summary != "" {
		line += ": " + oneLine(d.Summary)
	}
	if len(d.Beads) > 0 {
		line += " [beads " + strings.Join(d.Beads, ",") + "]"
	}
	if d.Error != "" {
		line += " (error: " + oneLine(d.Error) + ")"
	}
	return line
}

// coordinatorAskUsage is ask's usage under cli, coordinatorCLI or deskCLI.
func coordinatorAskUsage(cli string) string {
	return fmt.Sprintf(`usage: quartermaster %s ask "<goal>" [--bead <id>] [--key <k>] [--wait[=D]] [--json]`, cli)
}

// coordinatorAskCmd is `quartermaster coordinator ask`, and `desk ask` when
// cli is deskCLI: make Layer 2 alive, durably record the delegation, hand it
// to Layer 2, and with --wait block until it parks or finishes, or the wait
// runs out, exiting by how it stood (finishDelegationWait). cli only names
// the command in usage and hints.
func coordinatorAskCmd(cfg Config, env coordinatorCLIEnv, cli string, args []string, out io.Writer) error {
	start := time.Now()
	fs := flag.NewFlagSet(cli+" ask", flag.ContinueOnError)
	bead := fs.String("bead", "", "the bead the delegation is about")
	key := fs.String("key", "", "idempotency key: asking again with it returns the same delegation")
	var wait waitFlag
	fs.Var(&wait, "wait", fmt.Sprintf("block until the delegation parks or finishes, for D (default %s); exit 0 done, 3 blocked, 4 needs_tj, 5 canceled, 6 timeout, 7 parked", delegationWaitDefault))
	timeout := fs.Duration("timeout", delegationWaitDefault, "with --wait: how long to wait (as --wait=D)")
	by := fs.String("by", "desk", "who delegated it")
	jsonOut := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, joinWaitDuration(args))
	if err != nil {
		return err
	}
	goal := strings.TrimSpace(strings.Join(pos, " "))
	if goal == "" {
		return errors.New(coordinatorAskUsage(cli))
	}
	waitFor := *timeout
	if wait.d > 0 {
		set := false
		fs.Visit(func(f *flag.Flag) { set = set || f.Name == "timeout" })
		if set {
			return errors.New("give the wait's length once: --wait=D or --wait --timeout D")
		}
		waitFor = wait.d
	}
	if wait.set && waitFor <= 0 {
		return errors.New("--timeout must be positive")
	}
	if !cfg.Delegated() {
		return fmt.Errorf("%s ask needs coordinator_mode = %q; in direct mode ask the coordinator itself", cli, coordinatorModeDelegated)
	}
	l2, err := ensureLayer2Live(cfg, env)
	if err != nil {
		return fmt.Errorf("Layer 2 (%s) is not running and did not start, so nothing was delegated: %w", l2.Name, err)
	}
	d, err := CreateDelegation(DelegationRequest{Key: *key, Goal: goal, Bead: *bead, CreatedBy: *by}, env.now())
	if err != nil {
		return err
	}
	handed := ""
	if l2.Backend == rpcBackend {
		r, err := env.enqueue(d)
		if err != nil {
			return fmt.Errorf("delegation %s is recorded (%s), but %s did not take it: %w; it adopts queued delegations whenever it starts (`quartermaster coordinator` restarts it)", d.ID, d.State, l2.Name, err)
		}
		switch {
		case r.Deduped:
			handed = "; it already had it"
		case r.Queued:
			handed = "; queued behind its current turn"
		}
	} else {
		queued, err := notifyHerdrLayer2(cfg)
		if err != nil {
			return fmt.Errorf("delegation %s is recorded (%s), but telling %s failed: %w", d.ID, d.State, l2.Name, err)
		}
		if queued {
			handed = "; it hears once idle"
		}
	}
	dedup := ""
	if d.Deduped {
		dedup = " (already delegated under this --key)"
	}
	if !wait.set {
		if *jsonOut {
			return writeJSONLine(out, map[string]any{"delegation": delegationView(d), "layer2": l2})
		}
		_, err := fmt.Fprintf(out, "delegated %s to %s%s%s; follow it with `quartermaster %s status`\n", d.ID, l2.Name, dedup, handed, cli)
		return err
	}
	if !*jsonOut {
		fmt.Fprintf(out, "delegated %s to %s%s%s; waiting up to %s\n", d.ID, l2.Name, dedup, handed, waitFor)
	}
	// The wait's length counts from the command's start, so starting
	// Layer 2 doesn't carry the command past it.
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(waitFor))
	defer cancel()
	final, err := awaitDelegation(ctx, d.ID, env.poll)
	return finishDelegationWait(out, cli, final, err, waitFor, *jsonOut, map[string]any{"layer2": l2}, env.check, env.now())
}

func writeJSONLine(out io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n", b)
	return err
}

const coordinatorReplyUsage = `usage: quartermaster coordinator reply <delegation-id> --status parked|done|blocked|needs_tj|canceled --summary "..." [--beads b1,b2] [--error E] [--by WHO] [--json]
       quartermaster coordinator reply <delegation-id> --result -|<file> [--status done|blocked|needs_tj] [--by WHO] [--json]
       quartermaster coordinator reply <delegation-id> --amend --result -|<file> [--by WHO] [--json]`

// coordinatorReplyCmd is `quartermaster coordinator reply`: Layer 2's report
// on a delegation. parked keeps it open, waiting on the operator; done,
// blocked, needs_tj and canceled finish it, and record delegation_done or
// delegation_failed in the desk inbox (once, however often the reply is
// repeated) before waking the desk session.
//
// A done, blocked or needs_tj reply must clear the result floors
// (runresult.go), in today's --summary form as with a typed --result: one
// that fails is refused with invalid_result (exit 10, the error object on
// stdout with --json) naming the floor, records nothing, leaves the
// delegation open, and is journaled. --amend --result corrects a finished
// delegation's result (coordinatorReplyResultCmd).
func coordinatorReplyCmd(cfg Config, env coordinatorCLIEnv, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("coordinator reply", flag.ContinueOnError)
	status := fs.String("status", "", "parked, done, blocked, needs_tj or canceled")
	summary := fs.String("summary", "", "what happened, why it is blocked, or the one question for the operator")
	beadsFlag := fs.String("beads", "", "comma-separated beads the work touched")
	errText := fs.String("error", "", "what failed, for blocked")
	by := fs.String("by", "coordinator", "who replies")
	jsonOut := fs.Bool("json", false, "emit JSON")
	resultArg := fs.String("result", "", `the typed result as JSON with "v": 1: - reads it from stdin, anything else names a file`)
	amend := fs.Bool("amend", false, "with --result: replace fields of a finished delegation's result; its state does not change")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if len(pos) != 1 || (*status == "" && !set["result"] && !*amend) {
		return errors.New(coordinatorReplyUsage)
	}
	id := strings.TrimSpace(pos[0])
	getenv := env.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if err := delegationOwnershipFence(getenv, "coordinator reply", id); err != nil {
		return err
	}
	now := env.now()
	if set["result"] || *amend {
		a := replyResultArgs{status: *status, result: *resultArg, by: *by, amend: *amend, set: set, now: now}
		return qmpExit(coordinatorReplyResultCmd(cfg, env, id, a, *jsonOut, out), *jsonOut, out)
	}
	var (
		d  Delegation
		ev *DeskEvent
	)
	switch st := strings.ToLower(strings.TrimSpace(*status)); st {
	case DelegationParked:
		if strings.TrimSpace(*summary) == "" {
			return errors.New("a parked reply needs --summary: what it waits on")
		}
		d, err = TransitionDelegation(id, DelegationParked, *summary, *by, now)
	case DelegationDone, DelegationBlocked, DelegationNeedsTJ:
		var beads []string
		for _, b := range strings.Split(*beadsFlag, ",") {
			if b = strings.TrimSpace(b); b != "" {
				beads = append(beads, b)
			}
		}
		// Today's form is held to the same floors as a typed result, and
		// records no result: its events.jsonl line stays as it was.
		cur, gerr := GetDelegation(id)
		if gerr != nil {
			return gerr
		}
		floors := checkRunResultFloors(RunResult{Outcome: st, Summary: *summary, Beads: beads, Error: *errText})
		if floors != nil {
			return qmpExit(rejectReply(cur, floors, st, *by, false), *jsonOut, out)
		}
		d, err = ReplyDelegation(id, DelegationReply{State: st, Summary: *summary, Beads: beads, Error: *errText, By: *by}, now, deskReplyHook(now, &ev))
	case "canceled", "cancelled":
		if d, err = CancelDelegation(id, *summary, *by, now); err == nil {
			// CancelDelegation runs no terminal hook: run it as a reply's
			// runs, under the delegation's lock and once, so concurrent
			// cancels record one result and the ticker's sweep none more.
			d, _, err = NotifyDelegation(id, func(fd Delegation) error {
				e, wrote, err := emitDeskDelegationEvent(fd, now)
				if wrote {
					ev = &e
				}
				return err
			})
		}
	case "failed":
		return errors.New("reply --status failed: say blocked (it could not be done) or needs_tj (only the operator can decide)")
	default:
		return fmt.Errorf("unknown reply status %q (parked, done, blocked, needs_tj or canceled)", *status)
	}
	if err != nil {
		return err
	}
	return replyOutcome(cfg, env, d, ev, *jsonOut, out)
}

// deskReplyHook is a terminal reply's hook: record the delegation's result
// in the desk inbox, once, and keep the event in *ev for the wake.
func deskReplyHook(now time.Time, ev **DeskEvent) func(Delegation) error {
	return func(fd Delegation) error {
		e, _, err := emitDeskDelegationEvent(fd, now)
		if err == nil {
			*ev = &e
		}
		return err
	}
}

// replyOutcome wakes the desk session for a result just recorded and
// prints how the delegation stands.
func replyOutcome(cfg Config, env coordinatorCLIEnv, d Delegation, ev *DeskEvent, jsonOut bool, out io.Writer) error {
	woke := false
	if ev != nil && cfg.Delegated() {
		agents, _ := env.agents()
		woke = env.wakeDesk(agents, ev.At)
	}
	if jsonOut {
		doc := map[string]any{"delegation": delegationView(d), "woke_desk": woke}
		if ev != nil {
			doc["desk_event"] = ev.Kind
		}
		return writeJSONLine(out, doc)
	}
	line := delegationOutcomeLine(d)
	if d.State == DelegationParked {
		line = d.ID + " parked: " + oneLine(d.Summary)
	}
	if ev != nil {
		line += "; the desk session hears it as " + string(ev.Kind)
	}
	if d.Deduped && d.Terminal {
		line += fmt.Sprintf(" (already %s: this reply recorded nothing new; correct its result with `quartermaster coordinator reply %s --amend --result -`)", d.State, d.ID)
	}
	_, err := fmt.Fprintln(out, line)
	return err
}

// replyResultArgs are coordinator reply's flags for a typed result.
type replyResultArgs struct {
	status, result, by string
	amend              bool
	set                map[string]bool // the flags given
	now                time.Time
}

// coordinatorReplyResultCmd is `coordinator reply <id> --result -|<file>`
// and `--amend --result`. A reply's result is checked against its schema
// and the floors, then recorded on the terminal event, which writes its
// summary, beads and error from it; the desk session hears it as it hears
// any reply. An amend replaces the result fields it names on a finished
// delegation (AmendDelegation) and must clear the floors as amended. Every
// refusal records nothing and is journaled; every amend that changes the
// result is journaled.
func coordinatorReplyResultCmd(cfg Config, env coordinatorCLIEnv, id string, a replyResultArgs, jsonOut bool, out io.Writer) error {
	cur, err := GetDelegation(id)
	if err != nil {
		return err
	}
	st := strings.ToLower(strings.TrimSpace(a.status))
	if err := replyResultFlags(a, st); err != nil {
		return rejectReply(cur, err, st, a.by, a.amend)
	}
	raw, err := readRunResultInput(a.result, env.stdin)
	if err != nil {
		return rejectReply(cur, err, st, a.by, a.amend)
	}
	if a.amend {
		return amendReplyResult(cur, raw, st, a, jsonOut, out)
	}
	res, err := parseRunResult(raw)
	if err == nil && st != "" && strings.ToLower(strings.TrimSpace(res.Outcome)) != st {
		err = qmpErr(qmpInvalidRequest, map[string]any{"field": "outcome", "status": st},
			"--status %s differs from the result's outcome %s: give one, or make them agree", st, runQuote(res.Outcome))
	}
	if err == nil {
		res, err = normalizeRunResult(res)
	}
	if err == nil {
		err = checkRunResultFloors(res)
	}
	if err != nil {
		return rejectReply(cur, err, st, a.by, false)
	}
	var ev *DeskEvent
	d, err := ReplyDelegation(id, DelegationReply{State: res.Outcome, Result: &res, By: a.by}, a.now, deskReplyHook(a.now, &ev))
	if err != nil {
		return err
	}
	return replyOutcome(cfg, env, d, ev, jsonOut, out)
}

// replyResultFlags refuses flags that don't go with --result: the prose
// fields, which belong inside it, --amend without it, and a --status that
// carries no result.
func replyResultFlags(a replyResultArgs, st string) error {
	for _, f := range []string{"summary", "beads", "error"} {
		if a.set[f] {
			return runResultInvalid(f, "--%s goes inside --result as %q, not beside it", f, f)
		}
	}
	if !a.set["result"] {
		return runResultInvalid("result", "--amend needs --result - (or a file): the result fields to replace, as JSON with \"v\": %d", qmpVersion)
	}
	if st != "" && !delegationTerminal(st) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "status", "allowed": []string{DelegationDone, DelegationBlocked, DelegationNeedsTJ}},
			"--result is for done, blocked or needs_tj, not %s: parked and canceled carry no result", runQuote(a.status))
	}
	return nil
}

// amendReplyResult is `coordinator reply <id> --amend --result`: raw is
// the patch, st the --status given, if any, which must be the outcome.
func amendReplyResult(cur Delegation, raw []byte, st string, a replyResultArgs, jsonOut bool, out io.Writer) error {
	patch, err := parseRunResultPatch(raw)
	if err == nil {
		err = amendPatchStatus(patch, st)
	}
	if err != nil {
		return rejectReply(cur, err, st, a.by, true)
	}
	d, changed, err := AmendDelegation(cur.ID, DelegationAmend{Patch: patch, By: a.by, Validate: checkRunResultFloors}, a.now)
	if err != nil {
		if _, ok := asQMPError(err); ok {
			return rejectReply(d, err, st, a.by, true)
		}
		return err
	}
	journalErr := ""
	if len(changed) > 0 {
		if jerr := emitRunEvent(qmpEventRunAmended, d, map[string]any{"fields": changed, "by": a.by},
			fmt.Sprintf("%s's %s result was amended: %s", d.ID, d.State, strings.Join(changed, ", "))); jerr != nil {
			journalErr = jerr.Error()
		}
	}
	view := delegationView(d)
	if jsonOut {
		doc := map[string]any{"delegation": view, "amended": len(changed) > 0, "fields": changed}
		if changed == nil {
			doc["fields"] = []string{}
		}
		if journalErr != "" {
			doc["journal_error"] = journalErr
		}
		return writeJSONLine(out, doc)
	}
	line := fmt.Sprintf("%s unchanged: the amend matches its recorded result", d.ID)
	if len(changed) > 0 {
		line = fmt.Sprintf("%s amended (%s); still %s, finished %s: %s", d.ID, strings.Join(changed, ", "), deskDelegationOutcome(d),
			d.FinishedAt.UTC().Format(time.RFC3339), delegationOutcomeLine(d))
		line += fmt.Sprintf("; the desk session reads it with `quartermaster desk status %s`", d.ID)
	}
	if journalErr != "" {
		line += " (journaling the amend failed: " + journalErr + ")"
	}
	_, err = fmt.Fprintln(out, line)
	return err
}

// amendPatchStatus folds an amend's --status into its patch as the outcome
// (which the amend may not change), refusing one that names another.
func amendPatchStatus(patch map[string]json.RawMessage, st string) error {
	if st == "" {
		return nil
	}
	o, ok := patch["outcome"]
	if !ok {
		patch["outcome"], _ = json.Marshal(st)
		return nil
	}
	var outcome string
	if json.Unmarshal(o, &outcome) != nil || strings.ToLower(strings.TrimSpace(outcome)) != st {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "outcome", "status": st},
			"--status %s differs from the amend's outcome %s", st, runQuote(string(o)))
	}
	return nil
}

// rejectReply journals a refused reply or amend on d as run.reply_rejected
// and returns err, a protocol error, saying that nothing was recorded. Any
// other error passes through unjournaled.
func rejectReply(d Delegation, err error, status, by string, amend bool) error {
	qe, ok := asQMPError(err)
	if !ok {
		return err
	}
	if qe.Details == nil {
		qe.Details = map[string]any{}
	}
	qe.Details["run"], qe.Details["state"] = d.ID, deskDelegationOutcome(d)
	what := "the reply was not recorded"
	if amend {
		what = "nothing was amended"
	}
	qe.Message = fmt.Sprintf("%s and %s stays %s: %s", what, d.ID, deskDelegationOutcome(d), qe.Message)
	if d.Terminal && !amend {
		qe.Message += fmt.Sprintf(" (it is already finished: correct its result with `quartermaster coordinator reply %s --amend --result -`)", d.ID)
	}
	data := map[string]any{"code": qe.Code, "amend": amend, "by": by}
	if status != "" {
		data["status"] = status
	}
	for _, k := range []string{"floor", "floors", "field"} {
		if v, ok := qe.Details[k]; ok {
			data[k] = v
		}
	}
	if jerr := emitRunEvent(qmpEventRunReplyRejected, d, data, qe.Message); jerr != nil {
		qe.Message += " (journaling the refusal failed: " + jerr.Error() + ")"
	}
	return qe
}

// emitRunEvent sends a run event about d to the protocol event sink (the
// journal, until the event log exists), addressed to the desk.
func emitRunEvent(kind string, d Delegation, data map[string]any, text string) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = qmpEmit(qmpEvent{Kind: kind, Audience: []string{qmpKindDesk}, Subject: qmpSubject{Bead: d.Bead, Run: d.ID}, Data: b, Text: text})
	return err
}

// coordinatorExecCmd is `quartermaster coordinator --exec`: focus a herdr
// Layer 2, or show quartermaster-exec's status and the end of its
// transcript.
func coordinatorExecCmd(cfg Config, env coordinatorCLIEnv, out io.Writer) error {
	if !cfg.Delegated() {
		return fmt.Errorf("coordinator --exec needs coordinator_mode = %q; in direct mode `quartermaster coordinator` opens the coordinator", coordinatorModeDelegated)
	}
	if cfg.execBackend() == rpcBackend {
		return showCoordinatorExec(cfg, env, out)
	}
	agents, err := env.agents()
	if err != nil {
		return err
	}
	byName := firstByName(agents)
	if err := checkLayer2Identity(cfg, byName); err != nil {
		return err
	}
	if _, ok := byName[cfg.CoordinatorName]; !ok {
		return fmt.Errorf("Layer 2 (%s) is not running; `quartermaster coordinator` starts it", cfg.CoordinatorName)
	}
	if err := env.focus(cfg.CoordinatorName); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "focused Layer 2 (%s)\n", cfg.CoordinatorName)
	return err
}

// showCoordinatorExec prints quartermaster-exec's status line and the end of
// its transcript: what there is to see of a Layer 2 that has no pane.
func showCoordinatorExec(cfg Config, env coordinatorCLIEnv, out io.Writer) error {
	x := layer2LayerStatus(cfg, nil, env.execStatus)
	fmt.Fprintf(out, "Layer 2: %s\n", x.line())
	lines, err := env.tail(coordinatorExecTailDefault)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, l := range lines {
		fmt.Fprintln(out, l)
	}
	return nil
}

// coordinatorLayer2Cmd is `quartermaster coordinator` in delegated mode:
// the coordinator itself, which there is Layer 2, and never the desk
// session (`quartermaster desk` opens that). It refuses an agent that holds
// Layer 2's name but is not Layer 2 before anything starts or is focused,
// starts the ticker, and makes Layer 2 alive; then it focuses a herdr Layer
// 2 (one it had to start opens focused, as kind when given), or shows
// quartermaster-exec's status and transcript tail, as --exec does, since
// that one has no pane. Unlike --exec, it starts a Layer 2 that is down.
func coordinatorLayer2Cmd(cfg Config, env coordinatorCLIEnv, kind string, out io.Writer) error {
	if !cfg.Delegated() {
		return fmt.Errorf("Layer 2 exists only with coordinator_mode = %q; in direct mode `quartermaster coordinator` opens the one coordinator", coordinatorModeDelegated)
	}
	rpc := cfg.execBackend() == rpcBackend
	if kind != "" {
		if !validKinds[kind] {
			return fmt.Errorf("unknown agent kind %q (%s)", kind, kindList())
		}
		if rpc && kind != "pi" {
			return fmt.Errorf("--agent %s: in delegated mode the coordinator is Layer 2, which runs as %s over pi-rpc, always pi; `quartermaster desk --agent %s` picks the desk session's agent, and `quartermaster coordinator --direct --agent %s` opens a herdr coordinator", kind, coordinatorExecActor, kind, kind)
		}
	}
	byName, err := layer2Agents(cfg, env)
	if err != nil {
		return err
	}
	_ = env.startTicker()
	l2, err := startLayer2Live(cfg, env, byName, kind, true)
	if err != nil {
		return fmt.Errorf("Layer 2 (%s) is not running and did not start: %w; `quartermaster coordinator status` shows both layers", l2.Name, err)
	}
	if rpc {
		return showCoordinatorExec(cfg, env, out)
	}
	if l2.Started {
		_, err := fmt.Fprintf(out, "started Layer 2 (%s) in %s\n", l2.Name, l2.Pane)
		return err
	}
	if err := env.focus(l2.Name); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "focused Layer 2 (%s)%s\n", l2.Name, agentKindNote(kind, byName[l2.Name]))
	return err
}

// agentKindNote says, for an --agent kind that a focus left unused, that the
// running agent a keeps its own kind; "" when no kind was asked for or a
// already is it.
func agentKindNote(kind string, a Agent) string {
	if kind == "" || a.Kind == kind {
		return ""
	}
	running := ""
	if a.Kind != "" {
		running = " as " + a.Kind
	}
	return fmt.Sprintf("; it was already running%s, so --agent %s did not apply (exit it first to start it as %s)", running, kind, kind)
}

// coordinatorDirectCmd is `quartermaster coordinator --direct`: the
// coordinator in its home, whatever the mode. In delegated mode with
// quartermaster-exec alive that is a second coordinator on one inbox, which
// the message says.
func coordinatorDirectCmd(cfg Config, h Herdr, env coordinatorCLIEnv, kind string) (string, error) {
	msg, err := openDirectCoordinator(cfg, h, kind)
	if err != nil || !cfg.Delegated() || cfg.execBackend() != rpcBackend {
		return msg, err
	}
	if st, serr := env.execStatus(); serr == nil && st.Alive {
		msg += fmt.Sprintf("; note: %s is also running in %s, and both work the inbox until one stops", coordinatorExecActor, coordinatorHome())
	}
	return msg, nil
}

// The outbox holds briefs for agents that were not ready when dispatched, one
// file per agent name: outbox/<agent>.md for local, outbox/<host>/<agent>.md
// for a remote host, since agent names are per herdr server.
func outboxDir() string { return filepath.Join(stateDir(), "outbox") }

func outboxDirOn(host string) string {
	if host == localHost || host == "" {
		return outboxDir()
	}
	return filepath.Join(outboxDir(), host)
}

func queueBrief(agent, text string) error { return queueBriefOn(localHost, agent, text) }

func queueBriefOn(host, agent, text string) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		h := host
		if h == "" {
			h = localHost
		}
		return rt.ops.QueueOutbox(context.Background(), store.OutboxMessage{
			Host:  h,
			Agent: agent,
			Kind:  "brief",
			Body:  text,
		})
	}
	return writeAtomic(filepath.Join(outboxDirOn(host), agent+".md"), []byte(text))
}

// clearQueuedOutbox removes only this agent's queued notices, locally and on
// every host (including hosts removed from config). It never removes a host
// directory or another agent's files.
func clearQueuedOutbox(agent string) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.ops.ClearOutbox(context.Background(), agent)
	}
	dirs := []string{outboxDir()}
	entries, err := os.ReadDir(outboxDir())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(outboxDir(), entry.Name()))
		}
	}
	for _, dir := range dirs {
		for _, suffix := range []string{".md", ".autonomy"} {
			if err := os.Remove(filepath.Join(dir, agent+suffix)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// moveQueuedBrief follows a renamed agent with its queued brief, which is
// delivered by agent name. A brief already queued under the new name wins.
func moveQueuedBrief(from, to string) {
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		_ = rt.ops.MoveOutbox(context.Background(), from, to)
		return
	} else if err != nil {
		return
	}
	for _, ext := range []string{".md", ".autonomy"} {
		src, dst := filepath.Join(outboxDir(), from+ext), filepath.Join(outboxDir(), to+ext)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		_ = os.Rename(src, dst)
	}
}

// deliverOutbox sends queued briefs, then queued autonomy notices, to agents
// that have become ready: local ones from agents, a remote host's from its own
// listing, made only while it has something queued. needsMe names the agents
// whose bead is at needs_me, for heldNotice. It returns who got something,
// host-qualified when remote.
func deliverOutbox(cfg Config, h Herdr, agents map[string]Agent, needsMe, relaunch map[string]bool) []string {
	sent := deliverQueued(h, localHost, agents, needsMe, relaunch)
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		hosts, herr := rt.listOutboxRemoteHosts(context.Background())
		if herr != nil {
			return sent
		}
		for _, host := range hosts {
			hc, ok := cfg.host(host)
			if host == localHost || !ok || !hc.enabled() {
				continue
			}
			hh := cfg.herdrOn(h, host)
			list, err := hh.Agents()
			if err != nil {
				continue
			}
			byName := map[string]Agent{}
			for _, a := range list {
				byName[a.Name] = a
			}
			for _, name := range deliverQueued(hh, host, byName, needsMe, nil) {
				sent = append(sent, name+onHost(host))
			}
		}
		return sent
	} else if err != nil {
		return sent
	}
	entries, _ := os.ReadDir(outboxDir())
	for _, e := range entries {
		host := e.Name()
		hc, ok := cfg.host(host)
		if !e.IsDir() || host == localHost || !ok || !hc.enabled() {
			continue
		}
		if queued, _ := os.ReadDir(outboxDirOn(host)); len(queued) == 0 {
			continue
		}
		hh := cfg.herdrOn(h, host)
		list, err := hh.Agents()
		if err != nil {
			continue
		}
		byName := map[string]Agent{}
		for _, a := range list {
			byName[a.Name] = a
		}
		for _, name := range deliverQueued(hh, host, byName, needsMe, nil) {
			sent = append(sent, name+onHost(host))
		}
	}
	return sent
}

// deliverQueued sends what is queued on host to its ready agents. A brief
// goes first; an autonomy notice waits for the next pass after one, since
// the agent is busy with the brief. A worker due a relaunch gets nothing
// until it has restarted.
func deliverQueued(h Herdr, host string, agents map[string]Agent, needsMe, relaunch map[string]bool) []string {
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		outboxHost := host
		if outboxHost == "" {
			outboxHost = localHost
		}
		msgs, lerr := rt.ops.ListOutbox(context.Background(), outboxHost)
		if lerr != nil {
			return nil
		}
		var sent []string
		for _, kind := range []string{"brief", "autonomy"} {
			for _, m := range msgs {
				if m.Kind != kind || slices.Contains(sent, m.Agent) {
					continue
				}
				a, ok := agents[m.Agent]
				if !ok || !agentReady(&a) || relaunch[m.Agent] {
					continue
				}
				if kind == "autonomy" && heldNotice(m.Body, needsMe[m.Agent]) {
					continue
				}
				if _, err := promptPiAgent(h, a, m.Body); err == nil {
					_, _, _ = rt.ops.ConsumeOutbox(context.Background(), outboxHost, m.Agent, kind)
					sent = append(sent, m.Agent)
				}
			}
		}
		return sent
	} else if err != nil {
		return nil
	}
	dir := outboxDirOn(host)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var sent []string
	for _, suffix := range []string{".md", ".autonomy"} {
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), suffix)
			if e.IsDir() || !ok || slices.Contains(sent, name) {
				continue
			}
			a, ok := agents[name]
			if !ok || !agentReady(&a) || relaunch[name] {
				continue
			}
			path := filepath.Join(dir, e.Name())
			text, err := os.ReadFile(path)
			if err != nil || (suffix == ".autonomy" && heldNotice(string(text), needsMe[name])) {
				continue
			}
			if _, err := promptPiAgent(h, a, string(text)); err == nil {
				os.Remove(path)
				sent = append(sent, name)
			}
		}
	}
	return sent
}

// `quartermaster dispatch`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "dispatch", documented: true, Run: func(env commandEnv, args []string) error {
		cfg, h := env.Cfg, env.Herdr
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster dispatch <bead> [--agent claude|codex|muse|pi|agy] [--role R] [--rollout-target T] [--max-iterations N] [--spend USD] [--harness-dir DIR] [--freeze PATH] [--focus] [--host H] [--force]")
		}
		if err := taskOwnershipFence(os.Getenv, "dispatch", pos[0]); err != nil {
			return err
		}
		msg, err := dispatch(cfg, h, pos[0], DispatchOpts{
			Kind:          *g.kind,
			Role:          *g.roleFlag,
			RolloutTarget: *g.rolloutTargetFlag,
			Backend:       *g.backend,
			Focus:         *g.focus,
			Host:          *g.hostFlag,
			Force:         *g.force,
			By:            *g.by,
			MaxIterations: *g.maxIterFlag,
			SpendUSD:      *g.spendFlag,
			HarnessDir:    *g.harnessDirFlag,
			FrozenPaths:   g.freezeFlags,
		})
		if err != nil {
			return err
		}
		fmt.Println(msg)
		return nil
	}})
}

// `quartermaster focus`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "focus", documented: true, Run: func(env commandEnv, args []string) error {
		cfg, h := env.Cfg, env.Herdr
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		id := ""
		if len(pos) > 0 {
			id = pos[0]
		} else if id, err = clipboardBead(); err != nil {
			h.Notify("quartermaster: no bead", err.Error())
			return err
		}
		msg, err := focusBead(cfg, h, id, *g.kind, *g.roleFlag) // focus is the operator's key, never the coordinator's
		if err != nil {
			h.Notify("quartermaster: "+id, err.Error())
			return err
		}
		h.Notify("quartermaster: "+id, msg)
		fmt.Println(msg)
		return nil
	}})
}

// `quartermaster resolve`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "resolve", documented: true, Run: func(env commandEnv, args []string) error {
		cfg, h := env.Cfg, env.Herdr
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return fmt.Errorf("usage: quartermaster resolve <bead> [--force]")
		}
		msg, err := resolve(cfg, h, pos[0], *g.force)
		if err != nil {
			return err
		}
		fmt.Println(msg)
		if cfg.Reaper.reapOnClose() {
			reapClosedBeadPanes(cfg, h.on(cfg.coordSocket()), pos[0], os.Stderr)
		}
		return nil
	}})
}
