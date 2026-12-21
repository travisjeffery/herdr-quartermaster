package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// briefPlan is what a worker's first prompt depends on beyond its task and
// role: where it works and how quartermaster reaches it. Dispatch fills it
// as it makes the workspace; `quartermaster brief` fills it with the same
// paths without making anything. Both render it with workerBrief.
type briefPlan struct {
	Branch  string // the worktree's branch; "" for a role without a worktree
	Workdir string // the worktree, or the role's own directory
	RepoRef string // the repository a role without a worktree may read
	RPC     bool   // native pi RPC: no pane, and the brief says so
	// Preview is `quartermaster brief`, which writes nothing: the plan
	// broadcasts still print, so the preview is the brief, but no copy
	// is recorded as delivered (broadcast.go).
	Preview bool
}

// rpcTransportBrief closes the brief of a worker on native pi RPC, and the
// prompt that resumes one.
const rpcTransportBrief = "\nTransport: native pi RPC, no Herdr pane. Do not run herdr commands. Inspect with quartermaster rpc status/output/events; use quartermaster tell for follow-ups.\n"

// workerBrief is the first prompt a dispatched worker gets. Every dispatch
// path renders it here, and `quartermaster brief` prints it, so the preview
// is the brief: the same task, profile, stop lines, standing and role
// instructions, Linear key and forge.
func workerBrief(cfg Config, b Task, role EffectiveRole, roleInstructions string, p briefPlan) string {
	text := briefForRoleWithForge(cfg, b, role, p.Branch, p.Workdir, p.RepoRef, cfg.linearKey(b), readInstructions(), roleInstructions, cfg.repoUsesGitHub(cfg.repoFor(b)))
	// A worker dispatched after its plan was corrected is the one most
	// likely to build against the old premise, so the current broadcasts
	// ride in its first prompt rather than arriving as an interrupt a
	// minute into the turn (broadcast.go). Nothing is printed, and the
	// task store isn't even listed, when no broadcast is current.
	text += liveBroadcastBriefSection(cfg, b, p.Preview)
	// Partial work named to this task, or left unclaimed on its plan, for
	// the same reason: a worker dispatched after somebody put the work down
	// is the one most likely to do it again from scratch (workhandoff.go).
	text += liveWorkHandoffBriefSection(cfg, b, p.Preview)
	if p.RPC {
		text += rpcTransportBrief
	}
	return text
}

// dispatchBackend is the backend a dispatch with o runs on: --backend when
// given, else worker_backend, except that an implicit pi-rpc goes to herdr
// for an agent that isn't pi, named by --agent or by the task's role
// (haveRole says role was resolved).
func (c Config) dispatchBackend(o DispatchOpts, role EffectiveRole, haveRole bool) string {
	if o.Backend != "" {
		return o.Backend
	}
	if c.WorkerBackend == rpcBackend && ((o.Kind != "" && o.Kind != "pi") || (haveRole && roleUsesNonPiAgent(role))) {
		return "herdr"
	}
	return c.WorkerBackend
}

// dispatchKind is the agent a herdr dispatch starts for role: --agent, else
// the role's agent, else worker_agent, with "auto" read from quota at now.
func (c Config) dispatchKind(kind string, role EffectiveRole, now time.Time) string {
	if kind == "" {
		kind = role.Agent
	}
	if kind == "" {
		kind = c.WorkerAgent
	}
	if kind == "auto" {
		kind = autoAgent(now)
	}
	return kind
}

// dispatchHeadless says whether dispatch runs kind on host without a pane: a
// local Claude worker runs headless unless someone asked to watch it
// (workers.go); everything else gets a pane.
func (c Config) dispatchHeadless(kind, host string, focus bool) bool {
	return c.HerdrWorkers.headless() && kind == "claude" && host == localHost && !focus
}

// roleRepoRef is the repository a role without a worktree is pointed at, read
// only: the task's configured repo, "" when its repo: label names none.
func (c Config) roleRepoRef(b Task) string {
	rn, ok := c.repoName(b)
	if !ok {
		return ""
	}
	if rn != "" {
		return c.Repos[rn]
	}
	return c.Repo
}

// rpcWorktreePath is where dispatchRPC adds a task's worktree.
func rpcWorktreePath(id string) (string, error) {
	return filepath.Abs(filepath.Join(rpcDir(id), "worktree"))
}

// previewBriefPlan fills a briefPlan the way dispatch would for b on backend
// and host with agent kind, reading only: it creates no worktree, role
// directory or pane. Every path quartermaster chooses comes out exact. Where
// herdr's own `worktree create` will choose the path, the plan carries
// herdr's layout under herdr's root, and the string says why it is a
// prediction ("" when it is not).
func (c Config) previewBriefPlan(b Task, role EffectiveRole, backend, host, kind string) (briefPlan, string, error) {
	p := briefPlan{RPC: backend == rpcBackend}
	var err error
	if !role.Worktree {
		p.Workdir, err = roleDir(b.ID)
		p.RepoRef = c.roleRepoRef(b)
		return p, "", err
	}
	p.Branch = branchFor(c.BranchPrefix, b)
	if p.RPC {
		p.Workdir, err = rpcWorktreePath(b.ID)
		return p, "", err
	}
	repo, _ := c.repoOn(host, b)
	if host != localHost {
		p.Workdir, err = resolveWorktreeTargetPath(c, repo, p.Branch)
		return p, fmt.Sprintf("herdr on %s creates the worktree and picks its path", host), err
	}
	var predicted string
	p.Workdir, predicted, err = c.previewLocalWorktree(repo, p.Branch, c.dispatchHeadless(kind, host, false))
	return p, predicted, err
}

// previewLocalWorktree is the path dispatch's local worktree step gives
// branch in repo, decided as that step decides it, without creating
// anything: ensureLocalWorktree for a headless worker, else
// openOrCreateWorktree's [worktrees] cow modes. An existing worktree, a
// headless worker's and a git-coworktree add are quartermaster's choice, so
// those paths are exact. With cow = "off", or when cow = "auto" falls back
// to herdr, herdr picks: the path is its layout under its own root, and
// predicted says why. What dispatch would refuse here, this refuses.
func (c Config) previewLocalWorktree(repo, branch string, headless bool) (path, predicted string, err error) {
	mode := c.Worktrees.cowMode()
	repoDirExists := false
	if fi, serr := os.Stat(repo); serr == nil && fi.IsDir() {
		repoDirExists = true
	}
	var listErr error
	if repoDirExists || headless {
		ctx, cancel := context.WithTimeout(context.Background(), cowGitQueryTimeout)
		var entries []gitWorktreeEntry
		entries, listErr = listGitWorktrees(ctx, repo)
		cancel()
		if listErr == nil {
			if existing := openableWorktreesForBranch(entries, repo, branch); len(existing) > 0 {
				return existing[0], "", nil
			}
		}
	}
	_, cowErr := lookPathCoworktree()
	if headless {
		if listErr != nil {
			return "", "", fmt.Errorf("list git worktrees in %s: %w", repo, listErr)
		}
		if mode == worktreeCowAlways && cowErr != nil {
			return "", "", fmt.Errorf("worktrees.cow = %q: git-coworktree not found on PATH: %w", worktreeCowAlways, cowErr)
		}
		path, err = previewWorktreeTarget(c, repo, branch)
		return path, "", err
	}
	herdrPicks := func(why string) (string, string, error) {
		root, err := herdrWorktreeRoot()
		if err != nil {
			return "", "", err
		}
		path, err := worktreeLayoutPath(root, repo, branch)
		return path, "herdr creates the worktree and picks its path: " + why, err
	}
	if mode == worktreeCowOff {
		return herdrPicks("worktrees.cow = \"off\"")
	}
	var why string
	switch {
	case cowErr != nil:
		if mode == worktreeCowAlways {
			return "", "", fmt.Errorf("worktrees.cow = %q: git-coworktree not found on PATH: %w", worktreeCowAlways, cowErr)
		}
		why = "git-coworktree is not on PATH"
	case !repoDirExists:
		if mode == worktreeCowAlways {
			return "", "", fmt.Errorf("worktrees.cow = %q: repository directory %q does not exist", worktreeCowAlways, repo)
		}
		why = fmt.Sprintf("repository directory %s is not on this machine", repo)
	case listErr != nil:
		if mode == worktreeCowAlways {
			return "", "", fmt.Errorf("worktrees.cow = %q: list git worktrees in %q: %w", worktreeCowAlways, repo, listErr)
		}
		why = fmt.Sprintf("git worktree list failed in %s", repo)
	default:
		if path, err = previewWorktreeTarget(c, repo, branch); err == nil {
			return path, "", nil
		}
		if mode == worktreeCowAlways {
			return "", "", fmt.Errorf("worktrees.cow = %q: resolve target worktree path: %w", worktreeCowAlways, err)
		}
		why = "the target worktree path does not resolve"
	}
	return herdrPicks(why + ", so worktrees.cow = \"auto\" falls back to herdr")
}

// previewWorktreeTarget is the path dispatch creates a worktree at itself:
// resolveWorktreeTargetPath, after dispatch makes the parent directory and
// resolves its symlinks. Without making the parent, that is the nearest
// ancestor that exists, resolved, and the rest of the path as it stands.
func previewWorktreeTarget(c Config, repo, branch string) (string, error) {
	target, err := resolveWorktreeTargetPath(c, repo, branch)
	if err != nil {
		return "", err
	}
	dir, rest := filepath.Dir(target), []string{filepath.Base(target)}
	for {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(append([]string{real}, rest...)...), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return target, nil
		}
		dir, rest = parent, append([]string{filepath.Base(dir)}, rest...)
	}
}

// briefPreview is what `quartermaster brief` resolved, and the brief.
type briefPreview struct {
	Task      string `json:"task"`
	Title     string `json:"title"`
	Repo      string `json:"repo"`
	Profile   string `json:"profile"`
	Role      string `json:"role"`
	Agent     string `json:"agent"`
	Backend   string `json:"backend"`
	Host      string `json:"host"`
	Branch    string `json:"branch,omitempty"`
	Workdir   string `json:"workdir"`
	Predicted bool   `json:"workdir_predicted,omitempty"`
	// Why the workdir is herdr's to pick, when it is.
	PredictedWhy string `json:"workdir_predicted_why,omitempty"`
	Brief        string `json:"brief"`
}

// briefPreviewOpts are `quartermaster brief`'s flags: dispatch's, which pick
// the role and backend, and for a hypothetical task its repo, title and
// labels.
type briefPreviewOpts struct {
	Role, Kind, Backend, Host string
	Repo, Title               string
	Labels                    []string
}

// hypotheticalTask is a task that doesn't exist, in repo key: what intake or
// the coordinator would dispatch there. A key the config names gets a repo:
// label; the default repo's key gets none, as a task created there has none.
func (c Config) hypotheticalTask(o briefPreviewOpts) Task {
	b := Task{ID: o.Repo + "-preview", Title: o.Title, Status: StatusOpen, Labels: slices.Clone(o.Labels)}
	if b.Title == "" {
		b.Title = "Hypothetical task"
	}
	if _, known := c.Repos[o.Repo]; known || o.Repo != c.defaultRepoKey() {
		b.Labels = append([]string{repoLabel + o.Repo}, b.Labels...)
	}
	return b
}

// previewBrief resolves what dispatching b with o would send its worker,
// through the same role, backend and brief code dispatch runs, and refuses
// what dispatch would refuse before it briefs anyone. It writes nothing,
// claims nothing and starts nothing.
func previewBrief(cfg Config, b Task, o briefPreviewOpts) (briefPreview, error) {
	if b.Status == StatusClosed {
		return briefPreview{}, fmt.Errorf("%s is closed; dispatch refuses it, so no worker would read a brief", b.ID)
	}
	if o.Kind != "" && o.Kind != "auto" && !validKinds[o.Kind] {
		return briefPreview{}, fmt.Errorf("unknown agent kind %q (%s)", o.Kind, kindList("auto"))
	}
	role, err := cfg.resolveRoleForTask(b, o.Role)
	if err != nil {
		return briefPreview{}, err
	}
	if role.Worktree {
		if rn, ok := cfg.repoName(b); !ok {
			return briefPreview{}, fmt.Errorf("%s is labelled %s%s, which is not in repos; fix the label or add the repo", b.ID, repoLabel, rn)
		}
	}
	backend := cfg.dispatchBackend(DispatchOpts{Backend: o.Backend, Kind: o.Kind}, role, true)
	host, kind := localHost, "pi"
	switch backend {
	case rpcBackend:
		if roleUsesNonPiAgent(role) {
			return briefPreview{}, fmt.Errorf("role %q sets agent %q, but pi-rpc requires pi", role.Name, role.Agent)
		}
		if o.Kind != "" && o.Kind != "pi" {
			return briefPreview{}, errors.New("pi-rpc requires --agent pi")
		}
		if h, err := cfg.hostFor(b, o.Host, false); err != nil {
			return briefPreview{}, err
		} else if h != localHost {
			return briefPreview{}, errors.New("pi-rpc is local only")
		}
	case "", "herdr":
		backend = "herdr"
		if host, err = cfg.hostFor(b, o.Host, false); err != nil {
			return briefPreview{}, err
		}
		if !role.Worktree && host != localHost {
			return briefPreview{}, fmt.Errorf("role %q has worktree = false and runs on %s host only", role.Name, localHost)
		}
		if kind = cfg.dispatchKind(o.Kind, role, time.Now()); !validKinds[kind] {
			return briefPreview{}, fmt.Errorf("unknown agent kind %q (%s)", kind, kindList("auto"))
		}
	default:
		return briefPreview{}, fmt.Errorf("unknown backend %q (want herdr or pi-rpc)", backend)
	}
	roleInstr, err := loadRoleInstructions(role)
	if err != nil {
		return briefPreview{}, err
	}
	plan, predicted, err := cfg.previewBriefPlan(b, role, backend, host, kind)
	plan.Preview = true
	if err != nil {
		return briefPreview{}, err
	}
	profile, _ := cfg.taskProfile(b)
	return briefPreview{
		Task: b.ID, Title: b.Title, Repo: orDash(cfg.taskProfileKey(b)), Profile: profile,
		Role: role.Name, Agent: kind, Backend: backend, Host: host,
		Branch: plan.Branch, Workdir: plan.Workdir, Predicted: predicted != "", PredictedWhy: predicted,
		Brief: workerBrief(cfg, b, role, roleInstr, plan),
	}, nil
}

const briefUsage = "usage: quartermaster brief <task> | --repo KEY [--title T] [--label L]... [--role R] [--agent K] [--backend herdr|pi-rpc] [--host H] [--json]"

// briefCmd is `quartermaster brief`: the brief a worker dispatched on a task
// would read, or on a hypothetical task in repo KEY, printed exactly. show
// reads the task.
func briefCmd(cfg Config, show func(string) (Task, error), args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("brief", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o briefPreviewOpts
	var labels stringSliceFlag
	fs.StringVar(&o.Role, "role", "", "")
	fs.StringVar(&o.Kind, "agent", "", "")
	fs.StringVar(&o.Backend, "backend", "", "")
	fs.StringVar(&o.Host, "host", "", "")
	fs.StringVar(&o.Repo, "repo", "", "")
	fs.StringVar(&o.Title, "title", "", "")
	fs.Var(&labels, "label", "")
	asJSON := fs.Bool("json", false, "")
	pos, err := interspersed(fs, args)
	if err != nil {
		return errors.New(briefUsage)
	}
	o.Labels = labels
	var b Task
	switch {
	case len(pos) == 1 && o.Repo == "" && o.Title == "" && len(o.Labels) == 0:
		if b, err = show(pos[0]); err != nil {
			return err
		}
	case len(pos) == 0 && o.Repo != "":
		b = cfg.hypotheticalTask(o)
	default:
		return errors.New(briefUsage)
	}
	p, err := previewBrief(cfg, b, o)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(out).Encode(p)
	}
	if p.Predicted {
		fmt.Fprintf(errOut, "quartermaster: %s's worktree path is a prediction (%s); the dispatched brief carries the path herdr returns\n", p.Task, p.PredictedWhy)
	}
	_, err = io.WriteString(out, p.Brief)
	return err
}

// `quartermaster brief` shows the whole brief without dispatching anything,
// so the operator can read what a profile, a role's instructions or
// instructions.md come to in a worker's hands.
func init() {
	registerCommand(registeredCommand{Name: "brief", Usage: "<task> | --repo KEY [--title T] [--label L] [--role R] [--agent K] [--backend B] [--host H] [--json]   the exact brief a worker dispatched on it would read; writes and starts nothing", Run: func(env commandEnv, args []string) error {
		return briefCmd(env.Cfg, (Tasks{}).Show, args, env.Stdout, env.Stderr)
	}})
}
