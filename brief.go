package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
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
// and host, reading only: it creates no worktree, role directory or pane.
// A herdr worktree that doesn't exist yet gets the path herdr's layout gives
// it; on a remote host that is a prediction, and the bool says so.
func (c Config) previewBriefPlan(b Task, role EffectiveRole, backend, host string) (briefPlan, bool, error) {
	p := briefPlan{RPC: backend == rpcBackend}
	var err error
	if !role.Worktree {
		p.Workdir, err = roleDir(b.ID)
		p.RepoRef = c.roleRepoRef(b)
		return p, false, err
	}
	p.Branch = branchFor(c.BranchPrefix, b)
	if p.RPC {
		p.Workdir, err = rpcWorktreePath(b.ID)
		return p, false, err
	}
	repo, _ := c.repoOn(host, b)
	if host == localHost {
		ctx, cancel := context.WithTimeout(context.Background(), cowGitQueryTimeout)
		entries, lerr := listGitWorktrees(ctx, repo)
		cancel()
		if lerr == nil {
			if existing := openableWorktreesForBranch(entries, repo, p.Branch); len(existing) > 0 {
				p.Workdir = existing[0]
				return p, false, nil
			}
		}
	}
	if p.Workdir, err = resolveWorktreeTargetPath(c, repo, p.Branch); err != nil {
		return p, false, err
	}
	if host == localHost {
		if real, rerr := filepath.EvalSymlinks(filepath.Dir(p.Workdir)); rerr == nil {
			p.Workdir = filepath.Join(real, filepath.Base(p.Workdir))
		}
	}
	return p, host != localHost, nil
}

// briefPreview is what `quartermaster brief` resolved, and the brief.
type briefPreview struct {
	Task      string `json:"task"`
	Title     string `json:"title"`
	Repo      string `json:"repo"`
	Profile   string `json:"profile"`
	Role      string `json:"role"`
	Backend   string `json:"backend"`
	Host      string `json:"host"`
	Branch    string `json:"branch,omitempty"`
	Workdir   string `json:"workdir"`
	Predicted bool   `json:"workdir_predicted,omitempty"`
	Brief     string `json:"brief"`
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
	host := localHost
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
	default:
		return briefPreview{}, fmt.Errorf("unknown backend %q (want herdr or pi-rpc)", backend)
	}
	roleInstr, err := loadRoleInstructions(role)
	if err != nil {
		return briefPreview{}, err
	}
	plan, predicted, err := cfg.previewBriefPlan(b, role, backend, host)
	if err != nil {
		return briefPreview{}, err
	}
	profile, _ := cfg.taskProfile(b)
	return briefPreview{
		Task: b.ID, Title: b.Title, Repo: orDash(cfg.taskProfileKey(b)), Profile: profile,
		Role: role.Name, Backend: backend, Host: host,
		Branch: plan.Branch, Workdir: plan.Workdir, Predicted: predicted,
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
		fmt.Fprintf(errOut, "quartermaster: %s's worktree path on %s is herdr's layout; herdr picks the real one at dispatch\n", p.Task, p.Host)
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
