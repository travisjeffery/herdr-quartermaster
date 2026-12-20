package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// configureAgentOrder is the priority order used when auto-detecting installed
// coding agent CLIs on PATH during `quartermaster configure`.
var configureAgentOrder = []string{"claude", "codex", "pi", "muse", "agy"}

type configureOpts struct {
	Repo         string
	Forge        string
	Tracker      string
	Agent        string
	BranchPrefix string
	Operator     string
}

func (o configureOpts) hasOverrides() bool {
	return o.Repo != "" || o.Forge != "" || o.Tracker != "" || o.Agent != "" || o.BranchPrefix != "" || o.Operator != ""
}

type configurePlan struct {
	Repo               string
	RepoSource         string
	BranchPrefix       string
	BranchPrefixSource string
	Operator           string
	WorkerAgent        string
	CoordinatorAgent   string
	AgentSource        string
	Forge              string
	ForgeSource        string
	ForgeReason        string
	Tracker            string
	TrackerSource      string
}

type configureOutcome struct {
	Message        string
	Created        bool
	Plan           configurePlan
	DetectedAgents []string
	HasGH          bool
}

type configureEnv struct {
	configPath   string
	workspaceCwd string
	cwd          func() string
	gitTopLevel  func(dir string) string
	gitRemoteURL func(dir string) string
	gitUserName  func(dir string) string
	osUsername   func() (string, error)
	lookPath     func(file string) (string, error)
	selfPath     func() (string, error)
	binDir       string
	setView      func() error
}

func liveConfigureEnv() configureEnv {
	home, _ := os.UserHomeDir()
	return configureEnv{
		configPath:   filepath.Join(configDir(), "config.toml"),
		workspaceCwd: pluginWorkspaceCwd(),
		cwd:          cwd,
		gitTopLevel:  gitTopLevel,
		gitRemoteURL: gitRemoteOriginURL,
		gitUserName:  gitUserName,
		osUsername:   currentUsername,
		lookPath:     exec.LookPath,
		selfPath: func() (string, error) {
			self, err := os.Executable()
			if err != nil {
				return "", err
			}
			return filepath.EvalSymlinks(self)
		},
		binDir: filepath.Join(home, ".local", "bin"),
		setView: func() error {
			return setView(socketRPC{herdrSocket()})
		},
	}
}

// configure is first-time setup, safe to repeat: auto-detects a config when
// none exists (never overwriting an existing config.toml), links the CLI on
// PATH, sets the Herdr agent view, and prints a concise summary.
func configure(cfg Config, opts configureOpts) ([]string, error) {
	return configureWithEnv(cfg, opts, liveConfigureEnv())
}

func configureWithEnv(cfg Config, opts configureOpts, env configureEnv) ([]string, error) {
	var out []string
	outcome, err := ensureConfigWithEnv(env.configPath, opts, env)
	if err != nil {
		return out, err
	}
	out = append(out, outcome.Message)

	self, err := env.selfPath()
	if err != nil {
		return out, err
	}
	for _, n := range []string{toolName, shortName} {
		msg, err := linkCLI(self, filepath.Join(env.binDir, n))
		if err != nil {
			return out, err
		}
		out = append(out, msg)
	}
	// Existing flatcircle, kelpie and shepherd links keep working as deprecated
	// aliases; no new ones are made.
	for _, n := range legacyNames {
		if fi, err := os.Lstat(filepath.Join(env.binDir, n)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			msg, err := linkCLI(self, filepath.Join(env.binDir, n))
			if err != nil {
				return out, err
			}
			out = append(out, msg+" (deprecated alias)")
		}
	}

	if env.setView != nil {
		if err := env.setView(); err != nil {
			out = append(out, "agent view not set (is herdr running?): "+err.Error())
		} else {
			out = append(out, `agent view set: label "quartermaster", sorted by thread state`)
		}
	}

	out = append(out, configureSummary(env.configPath, cfg, outcome, env)...)
	return out, nil
}

func validateConfigureOpts(opts configureOpts) (configureOpts, error) {
	out := configureOpts{
		Repo:         strings.TrimSpace(opts.Repo),
		Forge:        strings.TrimSpace(opts.Forge),
		Tracker:      strings.TrimSpace(opts.Tracker),
		Agent:        strings.TrimSpace(opts.Agent),
		BranchPrefix: strings.TrimSpace(opts.BranchPrefix),
		Operator:     strings.TrimSpace(opts.Operator),
	}
	if opts.Repo != "" {
		if out.Repo == "" {
			return out, errors.New("--repo must not be blank")
		}
		for _, r := range out.Repo {
			if r < 0x20 || r == 0x7f {
				return out, fmt.Errorf("--repo %q contains control characters", opts.Repo)
			}
		}
	}
	if opts.Forge != "" {
		if out.Forge == "" {
			return out, fmt.Errorf("unknown forge %q (github, none, or auto)", opts.Forge)
		}
		if err := (Config{Forge: out.Forge}).validateForge(); err != nil {
			return out, err
		}
	}
	if opts.Tracker != "" {
		if out.Tracker == "" {
			return out, fmt.Errorf("unknown tracker %q (none or linear)", opts.Tracker)
		}
		if err := (Config{Tracker: out.Tracker}).validateTracker(); err != nil {
			return out, err
		}
	}
	if opts.Agent != "" {
		if out.Agent != "auto" && !validKinds[out.Agent] {
			return out, fmt.Errorf("unknown agent kind %q (%s)", out.Agent, kindList("auto"))
		}
	}
	if opts.BranchPrefix != "" {
		if err := validateBranchPrefix(out.BranchPrefix); err != nil {
			return out, err
		}
	}
	if opts.Operator != "" {
		if out.Operator == "" {
			return out, errors.New("--operator must not be blank")
		}
		if err := (Config{Operator: out.Operator}).validateOperator(); err != nil {
			return out, err
		}
	}
	return out, nil
}

func validateBranchPrefix(prefix string) error {
	if prefix == "" {
		return errors.New("--branch-prefix must not be blank")
	}
	for _, r := range prefix {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("branch_prefix %q must not contain whitespace or control characters", prefix)
		}
	}
	if strings.ContainsAny(prefix, `~^:?*[\`) || strings.Contains(prefix, "..") || strings.Contains(prefix, "@{") || strings.Contains(prefix, "//") {
		return fmt.Errorf("branch_prefix %q contains characters disallowed in git branch names", prefix)
	}
	if strings.HasPrefix(prefix, "/") || strings.HasPrefix(prefix, "-") {
		return fmt.Errorf("branch_prefix %q must not start with '/' or '-'", prefix)
	}
	for _, seg := range strings.Split(strings.TrimSuffix(prefix, "/"), "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return fmt.Errorf("branch_prefix %q has invalid git ref segment %q", prefix, seg)
		}
	}
	return nil
}

// ensureConfig writes a config when there is none. The repo comes from --repo,
// else the git repository of the herdr workspace the action ran in, else of the
// current directory. An existing config is never rewritten.
func ensureConfig(path, repoFlag, workspaceCwd string, toplevel func(dir string) string) (string, error) {
	env := liveConfigureEnv()
	env.configPath = path
	env.workspaceCwd = workspaceCwd
	env.gitTopLevel = toplevel
	outcome, err := ensureConfigWithEnv(path, configureOpts{Repo: repoFlag}, env)
	return outcome.Message, err
}

func ensureConfigWithEnv(path string, rawOpts configureOpts, env configureEnv) (configureOutcome, error) {
	opts, err := validateConfigureOpts(rawOpts)
	if err != nil {
		return configureOutcome{}, err
	}
	detectedAgents := detectAgents(env.lookPath)
	hasGH := hasCLI(env.lookPath, "gh")

	if _, err := os.Stat(path); err == nil {
		if opts.hasOverrides() {
			return configureOutcome{
				Message:        fmt.Sprintf("%s exists; left it alone (edit it to change settings)", path),
				Created:        false,
				DetectedAgents: detectedAgents,
				HasGH:          hasGH,
			}, nil
		}
		return configureOutcome{
			Message:        path + " exists",
			Created:        false,
			DetectedAgents: detectedAgents,
			HasGH:          hasGH,
		}, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return configureOutcome{}, err
	}

	repo, repoSource := detectRepo(opts.Repo, env)
	if repo == "" {
		return configureOutcome{}, errors.New("no repo: run `quartermaster configure --repo <path to your repository>`")
	}
	if abs, err := filepath.Abs(repo); err == nil {
		repo = abs
	}

	branchPrefix, branchSource := opts.BranchPrefix, "flag"
	if branchPrefix == "" {
		branchPrefix, branchSource = detectBranchPrefix(repo, env)
	}

	workerAgent, coordAgent, agentSource := selectConfigureAgents(opts.Agent, detectedAgents)
	forge, forgeSource, forgeReason := selectConfigureForge(opts.Forge, repo, hasGH, env)

	tracker, trackerSource := opts.Tracker, "flag"
	if tracker == "" {
		tracker = trackerNone
		trackerSource = "default"
	}

	plan := configurePlan{
		Repo:               repo,
		RepoSource:         repoSource,
		BranchPrefix:       branchPrefix,
		BranchPrefixSource: branchSource,
		Operator:           opts.Operator,
		WorkerAgent:        workerAgent,
		CoordinatorAgent:   coordAgent,
		AgentSource:        agentSource,
		Forge:              forge,
		ForgeSource:        forgeSource,
		ForgeReason:        forgeReason,
		Tracker:            tracker,
		TrackerSource:      trackerSource,
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return configureOutcome{}, err
	}
	if err := os.WriteFile(path, []byte(renderConfigTemplate(plan)), 0o644); err != nil {
		return configureOutcome{}, err
	}
	return configureOutcome{
		Message:        fmt.Sprintf("wrote %s (repo = %s)", path, repo),
		Created:        true,
		Plan:           plan,
		DetectedAgents: detectedAgents,
		HasGH:          hasGH,
	}, nil
}

func detectRepo(repoFlag string, env configureEnv) (string, string) {
	if repoFlag != "" {
		return expandHome(repoFlag), "flag"
	}
	if env.workspaceCwd != "" && env.gitTopLevel != nil {
		if top := strings.TrimSpace(env.gitTopLevel(env.workspaceCwd)); top != "" {
			return top, "herdr workspace"
		}
	}
	if env.cwd != nil && env.gitTopLevel != nil {
		if dir := strings.TrimSpace(env.cwd()); dir != "" {
			if top := strings.TrimSpace(env.gitTopLevel(dir)); top != "" {
				return top, "current directory"
			}
		}
	}
	return "", ""
}

func derivePrefixFromName(name string) (string, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", false
	}
	p := sanitizeBranchPrefix(trimmed)
	if p == defaultFallbackPrefix && !strings.EqualFold(trimmed, strings.TrimSuffix(defaultFallbackPrefix, "/")) {
		return "", false
	}
	return p, true
}

func detectBranchPrefix(repo string, env configureEnv) (string, string) {
	if env.osUsername != nil {
		if u, err := env.osUsername(); err == nil {
			if p, ok := derivePrefixFromName(u); ok {
				return p, "os user"
			}
		}
	}
	if env.gitUserName != nil && repo != "" {
		if p, ok := derivePrefixFromName(env.gitUserName(repo)); ok {
			return p, "git user"
		}
	}
	return defaultFallbackPrefix, "default"
}

func detectAgents(lookPath func(string) (string, error)) []string {
	if lookPath == nil {
		return nil
	}
	var found []string
	for _, name := range configureAgentOrder {
		if _, err := lookPath(name); err == nil {
			found = append(found, name)
		}
	}
	return found
}

func hasCLI(lookPath func(string) (string, error), name string) bool {
	if lookPath == nil {
		return false
	}
	_, err := lookPath(name)
	return err == nil
}

func selectConfigureAgents(agentFlag string, detected []string) (worker, coordinator, source string) {
	if agentFlag != "" {
		if agentFlag == "auto" {
			coord := "claude"
			switch {
			case slices.Contains(detected, "claude"):
				coord = "claude"
			case slices.Contains(detected, "codex"):
				coord = "codex"
			case len(detected) > 0:
				coord = detected[0]
			}
			return "auto", coord, "flag"
		}
		return agentFlag, agentFlag, "flag"
	}
	if len(detected) > 0 {
		return detected[0], detected[0], "detected"
	}
	return "claude", "claude", "default"
}

func selectConfigureForge(forgeFlag, repo string, hasGH bool, env configureEnv) (forge, source, reason string) {
	if forgeFlag != "" {
		r := "flag"
		if forgeFlag != forgeNone && !hasGH {
			r = "flag; gh not found on PATH"
		}
		return forgeFlag, "flag", r
	}
	origin := ""
	if env.gitRemoteURL != nil && repo != "" {
		origin = strings.TrimSpace(env.gitRemoteURL(repo))
	}
	isGH := isGitHubRemoteURL(origin)
	switch {
	case isGH && hasGH:
		return forgeGitHub, "detected", "GitHub origin and gh on PATH"
	case isGH && !hasGH:
		return forgeNone, "detected", "GitHub origin, but gh not on PATH"
	case origin != "":
		return forgeNone, "detected", "non-GitHub origin"
	default:
		return forgeNone, "detected", "no origin remote"
	}
}

func configTemplate(repo string) string {
	return renderConfigTemplate(configurePlan{
		Repo:             repo,
		BranchPrefix:     defaultBranchPrefix(),
		WorkerAgent:      "claude",
		CoordinatorAgent: "claude",
		Forge:            forgeNone,
		Tracker:          trackerNone,
	})
}

func renderConfigTemplate(p configurePlan) string {
	if p.BranchPrefix == "" {
		p.BranchPrefix = defaultBranchPrefix()
	}
	if p.WorkerAgent == "" {
		p.WorkerAgent = "claude"
	}
	if p.CoordinatorAgent == "" {
		p.CoordinatorAgent = "claude"
	}
	if p.Forge == "" {
		p.Forge = forgeNone
	}
	if p.Tracker == "" {
		p.Tracker = trackerNone
	}

	var b strings.Builder
	fmt.Fprintf(&b, "repo = %q\n", p.Repo)
	fmt.Fprintf(&b, "branch_prefix = %q\n", p.BranchPrefix)
	if p.Operator != "" {
		fmt.Fprintf(&b, "operator = %q\n", p.Operator)
	}
	fmt.Fprintf(&b, "worker_agent = %q\n", p.WorkerAgent)
	fmt.Fprintf(&b, "coordinator_agent = %q\n", p.CoordinatorAgent)
	fmt.Fprintf(&b, "forge = %q\n", p.Forge)
	fmt.Fprintf(&b, "tracker = %q\n", p.Tracker)

	b.WriteString("\n[store]\n")
	b.WriteString("backend = \"postgres\"\n")

	if p.Operator == "" {
		b.WriteString("\n# Optional: human operator identity for audit notes and --by checks (defaults to \"human\").\n")
		b.WriteString("# operator = \"human\"\n")
	}

	if p.Forge == forgeNone {
		b.WriteString("\n# Optional: enable GitHub PR/CI tracking (\"github\" or \"auto\"; gh_seconds = 0 disables polling).\n")
		b.WriteString("# forge = \"auto\"\n")
		b.WriteString("# gh_seconds = 60\n")
	} else {
		b.WriteString("\n# Optional: GitHub forge mode (\"github\", \"auto\", or \"none\") and polling interval (0 disables).\n")
		b.WriteString("# gh_seconds = 60\n")
	}

	if p.Tracker == trackerNone {
		b.WriteString("\n# Optional: enable Linear issue tracking (strictly opt-in; off by default).\n")
		b.WriteString("# tracker = \"linear\"\n")
		b.WriteString("# linear_prefixes = [\"ENG\"]\n")
		b.WriteString("# linear_workspace = \"your-workspace\"\n")
	} else {
		b.WriteString("\n# Optional: filter Linear team keys and set workspace slug (linear.app/<workspace>/issue/KEY).\n")
		b.WriteString("# linear_prefixes = [\"ENG\"]\n")
		b.WriteString("# linear_workspace = \"your-workspace\"\n")
	}

	b.WriteString("\n# Optional: remote/mobile approval links over Tailscale (requires Tailscale; off by default).\n")
	b.WriteString("# [tap]\n")
	b.WriteString("# enabled = true\n")
	b.WriteString("# devices = [\"your-phone\"]\n")

	b.WriteString("\n# See docs/quickstart.md and README.md for everything else: repos, base_branch,\n")
	b.WriteString("# tick_seconds, idle_seconds, prompt_debounce_seconds, review_bump_hours, nudge,\n")
	b.WriteString("# [agents.<kind>], [roles.<name>], [profiles], [targets], [verifier], [desktop], [notify],\n")
	b.WriteString("# [watches], [stall_retry], [quota_resume], [orphan_finish], [ci_rerun].\n")
	return b.String()
}

func configureSummary(path string, cfg Config, outcome configureOutcome, env configureEnv) []string {
	var lines []string
	lines = append(lines, "Summary:")

	var repoForNext string
	if outcome.Created {
		p := outcome.Plan
		repoForNext = p.Repo
		lines = append(lines, fmt.Sprintf("  repo: %s (%s)", p.Repo, p.RepoSource))
		lines = append(lines, fmt.Sprintf("  branch_prefix: %s (%s)", p.BranchPrefix, p.BranchPrefixSource))
		if p.Operator != "" {
			lines = append(lines, fmt.Sprintf("  operator: %s (flag)", p.Operator))
		} else {
			lines = append(lines, fmt.Sprintf("  operator: %s (default)", defaultOperatorName))
		}
		agentDetail := p.AgentSource
		if len(outcome.DetectedAgents) > 0 {
			agentDetail += "; found on PATH: " + strings.Join(outcome.DetectedAgents, ", ")
		} else if p.AgentSource == "default" {
			agentDetail += "; no agent CLI found on PATH"
		}
		lines = append(lines, fmt.Sprintf("  agents: worker=%s, coordinator=%s (%s)", p.WorkerAgent, p.CoordinatorAgent, agentDetail))
		lines = append(lines, "  integrations:")
		switch p.Forge {
		case forgeNone:
			lines = append(lines, fmt.Sprintf("    GitHub (forge): off (none — %s)", p.ForgeReason))
		case forgeAuto:
			origin := ""
			if env.gitRemoteURL != nil && p.Repo != "" {
				origin = strings.TrimSpace(env.gitRemoteURL(p.Repo))
			}
			if isGitHubRemoteURL(origin) {
				lines = append(lines, fmt.Sprintf("    GitHub (forge): on (auto — GitHub origin; %s)", p.ForgeReason))
			} else {
				lines = append(lines, fmt.Sprintf("    GitHub (forge): auto (off for this non-GitHub or local repo; %s)", p.ForgeReason))
			}
		default:
			lines = append(lines, fmt.Sprintf("    GitHub (forge): on (%s — %s)", p.Forge, p.ForgeReason))
		}
		if p.Tracker == trackerLinear {
			lines = append(lines, fmt.Sprintf("    Linear (tracker): on (linear — %s)", p.TrackerSource))
		} else {
			lines = append(lines, `    Linear (tracker): off (none — opt-in; set tracker = "linear" to enable)`)
		}
		lines = append(lines, "    Tailscale ([tap]): off (optional — enable [tap] for mobile/remote approvals)")
	} else {
		// Read from existing config.toml if caller passed an empty Config.
		eff := cfg
		if eff.Repo == "" {
			loaded := defaultConfig()
			if md, err := toml.DecodeFile(path, &loaded); err == nil {
				// A summary has nowhere to report a disagreement between the
				// two spellings, and it doesn't print the tasks directory
				// anyway; the new spelling stays in the field either way.
				_ = loaded.reconcileConfigNames(&md)
				loaded.ghSecondsSet = md.IsDefined("gh_seconds")
				loaded.Repo = expandHome(loaded.Repo)
				eff = loaded
			}
		}
		repoForNext = eff.Repo
		repoDisplay := eff.Repo
		if repoDisplay == "" {
			repoDisplay = "(not set)"
		}
		lines = append(lines, fmt.Sprintf("  repo: %s (configured)", repoDisplay))
		lines = append(lines, fmt.Sprintf("  branch_prefix: %s (configured)", eff.BranchPrefix))
		if strings.TrimSpace(eff.Operator) != "" {
			lines = append(lines, fmt.Sprintf("  operator: %s (configured)", eff.operatorName()))
		} else {
			lines = append(lines, fmt.Sprintf("  operator: %s (default)", eff.operatorName()))
		}
		lines = append(lines, fmt.Sprintf("  agents: worker=%s, coordinator=%s (configured)", eff.WorkerAgent, eff.CoordinatorAgent))
		lines = append(lines, "  integrations:")
		lines = append(lines, "    GitHub (forge): "+summarizeExistingForge(eff, env))
		if eff.linearEnabled() {
			detail := "linear"
			if len(eff.LinearPrefixes) > 0 {
				detail += ", prefixes=" + strings.Join(eff.LinearPrefixes, ",")
			}
			if ws := strings.TrimSpace(eff.LinearWorkspace); ws != "" {
				detail += ", workspace=" + ws
			}
			lines = append(lines, fmt.Sprintf("    Linear (tracker): on (%s)", detail))
		} else {
			lines = append(lines, `    Linear (tracker): off (none — opt-in; set tracker = "linear" to enable)`)
		}
		if eff.Tap.Enabled {
			lines = append(lines, fmt.Sprintf("    Tailscale ([tap]): on (devices: %s)", strings.Join(eff.Tap.Devices, ", ")))
		} else {
			lines = append(lines, "    Tailscale ([tap]): off (optional — enable [tap] for mobile/remote approvals)")
		}
	}

	var missingReq []string
	for _, req := range []string{"git", "herdr"} {
		if !hasCLI(env.lookPath, req) {
			missingReq = append(missingReq, req)
		}
	}
	if len(missingReq) > 0 {
		lines = append(lines, "  note: required CLI(s) not found on PATH: "+strings.Join(missingReq, ", "))
	}
	if outcome.Created && outcome.Plan.AgentSource == "default" && len(outcome.DetectedAgents) == 0 {
		lines = append(lines, "  note: no supported agent CLI ("+strings.Join(configureAgentOrder, ", ")+") found on PATH; defaulted to claude")
	}

	lines = append(lines, "Next steps:")
	if repoForNext != "" {
		lines = append(lines, "  1. Initialize the local PostgreSQL store if needed: quartermaster store init && quartermaster store doctor")
	} else {
		lines = append(lines, "  1. Set repo in "+path+" and initialize the local PostgreSQL store: quartermaster store init && quartermaster store doctor")
	}
	lines = append(lines, "  2. Open the coordinator: quartermaster coordinator (or prefix+shift+j in Herdr)")
	lines = append(lines, "  3. Dispatch or inspect work: quartermaster dispatch <task> / quartermaster board")
	lines = append(lines, fmt.Sprintf("  4. Customize %s anytime (see docs/quickstart.md)", path))
	return lines
}

func summarizeExistingForge(cfg Config, env configureEnv) string {
	ghPollNote := ""
	if cfg.ghSecondsSet && cfg.GHSeconds == 0 {
		ghPollNote = "; periodic gh polling disabled (gh_seconds = 0)"
	}
	switch cfg.forgeMode() {
	case forgeNone:
		return "off (none)"
	case forgeGitHub:
		return "on (github" + ghPollNote + ")"
	case forgeAuto:
		origin := ""
		if env.gitRemoteURL != nil && cfg.Repo != "" {
			origin = strings.TrimSpace(env.gitRemoteURL(cfg.Repo))
		}
		if isGitHubRemoteURL(origin) {
			return "on (auto — GitHub origin" + ghPollNote + ")"
		}
		return "off for default repo (auto — non-GitHub or missing origin" + ghPollNote + ")"
	default:
		return "off (none)"
	}
}

// linkCLI points target at self. It replaces a symlink (an older install) but
// never a real file someone put there.
func linkCLI(self, target string) (string, error) {
	fi, err := os.Lstat(target)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return "", err
	case fi.Mode()&os.ModeSymlink == 0:
		return fmt.Sprintf("%s is a real file, not a link; left it alone (quartermaster is at %s)", target, self), nil
	default:
		// Resolve self too: a path through a symlink (macOS's /var, a linked
		// ~/src) never equals the fully resolved target.
		realSelf, err := filepath.EvalSymlinks(self)
		if err != nil {
			realSelf = self
		}
		if dest, err := filepath.EvalSymlinks(target); err == nil && dest == realSelf {
			return target + " already links to " + self, nil
		}
		if err := os.Remove(target); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	if err := os.Symlink(self, target); err != nil {
		return "", err
	}
	msg := "linked " + target + " -> " + self
	if !onPath(filepath.Dir(target)) {
		msg += " (add " + filepath.Dir(target) + " to PATH)"
	}
	return msg, nil
}

func onPath(dir string) bool {
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.Clean(d) == filepath.Clean(dir) {
			return true
		}
	}
	return false
}

// pluginWorkspaceCwd is the workspace a plugin action was invoked from.
func pluginWorkspaceCwd() string {
	var ctx struct {
		WorkspaceCwd string `json:"workspace_cwd"`
	}
	if json.Unmarshal([]byte(os.Getenv("HERDR_PLUGIN_CONTEXT_JSON")), &ctx) != nil {
		return ""
	}
	return ctx.WorkspaceCwd
}

func gitTopLevel(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitRemoteOriginURL(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	out, err := gitRun(dir, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func gitUserName(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	out, err := gitRun(dir, "config", "--get", "user.name")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func cwd() string {
	d, _ := os.Getwd()
	return d
}
