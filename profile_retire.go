package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"golang.org/x/term"
)

// `quartermaster profile retire <name>` retires a profile and everything that
// exists only for it, in one move: the [profiles.<name>] block, its repos'
// [repos] entries and every other key naming them (repo_prefixes, repo_needs,
// hosts.*.repos), the schedules that run in those repos, intake rules that
// select only them, and the default repo when it is one of them. Without
// --apply it is a dry run that lists all of that plus the open tasks in those
// repos, and changes nothing.
//
// config.toml is edited as text, so the operator's comments and order stay;
// the edit is proven before it is written (the old and new files decode to
// the same tree less exactly the planned removals, and the new file loads),
// and the old file is backed up beside it. Tasks are never deleted. Open ones
// are reported and left alone unless the operator says to hold or close them.

const (
	retireTasksLeave = "leave"
	retireTasksHold  = "hold"
	retireTasksClose = "close"

	// retireHoldLabel is the label a held task gets, beside status blocked.
	retireHoldLabel = "hold"
)

type retirePlan struct {
	Profile     string             `json:"profile"`
	Config      string             `json:"config"`
	Repos       []retireRepo       `json:"repos"`
	DefaultRepo *retireDefault     `json:"default_repo,omitempty"`
	Schedules   []retireSchedule   `json:"schedules"`
	IntakeRules []retireIntakeRule `json:"intake_rules"`
	OtherKeys   []string           `json:"other_keys"`
	Tasks       []retireTask       `json:"tasks"`
	TasksAction string             `json:"tasks_action"`
	// Blocked is why the plan can't be applied as asked; empty when it can.
	Blocked string `json:"blocked,omitempty"`
	// Loads reports whether the edited config loads; LoadError says why not.
	Loads     bool   `json:"loads"`
	LoadError string `json:"load_error,omitempty"`
	Applied   bool   `json:"applied"`
	Backup    string `json:"backup,omitempty"`
	// Diff is the lines of config.toml the edit removes or rewrites.
	Diff string `json:"diff,omitempty"`
}

type retireRepo struct {
	Key     string `json:"key"`
	Path    string `json:"path,omitempty"`
	Default bool   `json:"default,omitempty"`
}

type retireDefault struct {
	Key     string `json:"key"`
	NewKey  string `json:"new_key,omitempty"`
	NewPath string `json:"new_path,omitempty"`
	// Choices are the [repos] keys that could take its place.
	Choices []string `json:"choices,omitempty"`
}

type retireSchedule struct {
	Name string `json:"name"`
	Repo string `json:"repo"`
	// ViaDefault: the schedule names no repo, so it runs in the default.
	ViaDefault bool `json:"via_default,omitempty"`
}

type retireIntakeRule struct {
	Name string `json:"name"`
	// Removed: every repo it selects is retired, so the rule goes; otherwise
	// Keeps is the repos list it is left with.
	Removed bool     `json:"removed,omitempty"`
	Keeps   []string `json:"keeps,omitempty"`
}

type retireTask struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Status   string `json:"status"`
	Assignee string `json:"assignee,omitempty"`
	Repo     string `json:"repo"`
	// ViaDefault: the task has no repo: label and belongs to the default.
	ViaDefault bool `json:"via_default,omitempty"`
	// Done is what --apply did to it, or why it couldn't.
	Done string `json:"done,omitempty"`
}

// retireEnv is what retirement reaches outside the config file, so tests
// can run it against a fake store.
type retireEnv struct {
	listTasks func() ([]Task, error)
	hold      func(t Task, note string) error
	close     func(t Task, reason string) error
	// ask is a question for the operator at a terminal; nil when nobody is
	// there to answer.
	ask    func(prompt string) (string, error)
	getenv func(string) string
	now    func() time.Time
}

func liveRetireEnv(cfg Config, env commandEnv) retireEnv {
	r := retireEnv{
		listTasks: Tasks{}.NonClosed,
		hold: func(t Task, note string) error {
			if err := (Tasks{}).SetStatus(t.ID, StatusBlocked); err != nil {
				return err
			}
			if err := (Tasks{}).SetLabel(t.ID, retireHoldLabel, true); err != nil {
				return err
			}
			return Tasks{}.Note(t.ID, note)
		},
		close: func(t Task, reason string) error {
			return closeTask(cfg, liveCloseEnv(cfg), t.ID, reason, cfg.operatorName(), io.Discard)
		},
		getenv: env.Getenv,
		now:    time.Now,
	}
	in, inOK := env.Stdin.(*os.File)
	out, outOK := env.Stdout.(*os.File)
	if inOK && outOK && term.IsTerminal(int(in.Fd())) && term.IsTerminal(int(out.Fd())) {
		reader := bufio.NewReader(in)
		r.ask = func(prompt string) (string, error) {
			fmt.Fprint(out, prompt)
			line, err := reader.ReadString('\n')
			if err != nil && line == "" {
				return "", err
			}
			return strings.TrimSpace(line), nil
		}
	}
	return r
}

const profileRetireUsage = "usage: quartermaster profile retire <name> [--apply] [--default-repo KEY] [--tasks leave|hold|close] [--diff] [--json]"

func profileRetireCommand(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("profile retire", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	apply := fs.Bool("apply", false, "")
	defaultRepo := fs.String("default-repo", "", "")
	tasks := fs.String("tasks", "", "")
	asJSON := fs.Bool("json", false, "")
	showDiff := fs.Bool("diff", false, "")
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return errors.New(profileRetireUsage)
		}
		if fs.NArg() == 0 {
			break
		}
		pos, rest = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	if len(pos) != 1 {
		return errors.New(profileRetireUsage)
	}
	switch *tasks {
	case "", retireTasksLeave, retireTasksHold, retireTasksClose:
	default:
		return fmt.Errorf("--tasks %q: want leave, hold or close", *tasks)
	}
	if *apply && layer2Caller(env.Getenv) {
		return fmt.Errorf("%w: `quartermaster profile retire --apply` rewrites config.toml as %s; the dry run is yours to show them", errLayer2Operator, env.Cfg.operatorName())
	}
	opts := retireOptions{name: pos[0], apply: *apply, defaultRepo: *defaultRepo, tasks: *tasks}
	plan, err := retireProfile(env.Cfg, filepath.Join(configDir(), "config.toml"), opts, liveRetireEnv(env.Cfg, env), env.Stderr)
	if *asJSON {
		if jerr := json.NewEncoder(env.Stdout).Encode(plan); jerr != nil {
			return jerr
		}
		return err
	}
	if plan.Profile != "" {
		renderRetirePlan(env.Stdout, plan, opts.apply)
		if *showDiff && plan.Diff != "" {
			fmt.Fprintf(env.Stdout, "\nconfig.toml:\n%s", plan.Diff)
		}
	}
	return err
}

type retireOptions struct {
	name        string
	apply       bool
	defaultRepo string
	tasks       string
}

// retireProfile plans retiring opts.name from the config at path, proves the
// edit, and with opts.apply backs the file up, writes it and does what the
// operator chose for the open tasks. The plan comes back whatever happened,
// so a refusal still says what it would have touched.
func retireProfile(cfg Config, path string, opts retireOptions, env retireEnv, warn io.Writer) (retirePlan, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return retirePlan{}, err
	}
	src := string(raw)
	tasks, err := env.listTasks()
	if err != nil {
		return retirePlan{}, fmt.Errorf("list open tasks: %w", err)
	}
	plan, edit, err := planProfileRetire(cfg, src, opts, tasks, env.getenv)
	if err != nil {
		return plan, err
	}
	plan.Config = path
	change, err := proveRetireEdit(src, edit)
	if err != nil {
		plan.LoadError = err.Error()
		return plan, fmt.Errorf("can't edit %s safely, so it was left as it is: %w", path, err)
	}
	plan.Loads, plan.Diff = true, change.diff
	if !opts.apply {
		return plan, nil
	}
	if plan.Blocked != "" {
		return plan, errors.New(plan.Blocked)
	}
	if len(plan.Tasks) > 0 && opts.tasks == "" && env.ask != nil {
		choice, err := askRetireTasks(env.ask, len(plan.Tasks))
		if err != nil {
			return plan, err
		}
		plan.TasksAction = choice
	}
	backup, err := replaceRetiredConfig(path, raw, change.text, opts.name, env.now())
	plan.Backup = backup
	if err != nil {
		return plan, err
	}
	plan.Applied = true
	return plan, actOnRetiredTasks(&plan, env, warn)
}

// replaceRetiredConfig writes newText over the config at path, which must
// still hold raw, after copying raw to a backup beside it. It returns the
// backup's path once the backup exists.
func replaceRetiredConfig(path string, raw []byte, newText, name string, now time.Time) (string, error) {
	// Someone else may have written the file since it was read.
	if again, err := os.ReadFile(path); err != nil {
		return "", err
	} else if string(again) != string(raw) {
		return "", fmt.Errorf("%s changed while this ran; nothing was written, run it again", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	// A quoted profile name can hold any character; the backup's name keeps
	// to ones that stay in this directory.
	safe := strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, name)
	backup := fmt.Sprintf("%s.bak-%s-retire-%s", path, now.UTC().Format("20060102T150405Z"), safe)
	f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return "", fmt.Errorf("back up %s: %w", path, err)
	}
	_, werr := f.Write(raw)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return "", fmt.Errorf("back up %s: %w", path, werr)
	}
	target := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		target = resolved // keep a linked config.toml a link
	}
	if err := writeAtomicMode(target, []byte(newText), info.Mode().Perm()); err != nil {
		return backup, fmt.Errorf("write %s (the backup is %s): %w", path, backup, err)
	}
	return backup, nil
}

func askRetireTasks(ask func(string) (string, error), n int) (string, error) {
	for range 3 {
		answer, err := ask(fmt.Sprintf("%d open task(s) are in these repos. Leave them as they are, hold them (status blocked, label %s), or close them? [leave/hold/close] (leave): ", n, retireHoldLabel))
		if err != nil {
			return "", fmt.Errorf("no answer about the open tasks, so nothing was changed: %w", err)
		}
		switch strings.ToLower(answer) {
		case "", "l", retireTasksLeave:
			return retireTasksLeave, nil
		case "h", retireTasksHold:
			return retireTasksHold, nil
		case "c", retireTasksClose:
			return retireTasksClose, nil
		}
	}
	return "", errors.New("no clear answer about the open tasks, so nothing was changed; pass --tasks leave|hold|close")
}

func actOnRetiredTasks(plan *retirePlan, env retireEnv, warn io.Writer) error {
	if plan.TasksAction == retireTasksLeave || len(plan.Tasks) == 0 {
		return nil
	}
	// The prompt may have stood a while, and a task closed since the plan was
	// made must not be held back open.
	now, err := env.listTasks()
	if err != nil {
		return fmt.Errorf("the config is retired, but the open tasks could not be read again, so none was changed: %w", err)
	}
	still := map[string]bool{}
	for _, t := range now {
		still[t.ID] = t.Status != StatusClosed
	}
	var failed []string
	for i := range plan.Tasks {
		t := &plan.Tasks[i]
		if !still[t.ID] {
			t.Done = "already closed"
			continue
		}
		task := Task{ID: t.ID, Title: t.Title, Status: t.Status}
		why := fmt.Sprintf("repo %s was retired with profile %s", t.Repo, plan.Profile)
		var err error
		switch plan.TasksAction {
		case retireTasksHold:
			err = env.hold(task, fmt.Sprintf("BLOCKED: %s (`quartermaster profile retire`). Remove the %s label and reopen it to work it somewhere else, or close it.", why, retireHoldLabel))
			t.Done = "held"
		case retireTasksClose:
			err = env.close(task, "not done: "+why+" (`quartermaster profile retire`)")
			t.Done = "closed"
		default:
			continue
		}
		if err != nil {
			t.Done = "failed: " + err.Error()
			failed = append(failed, t.ID)
			fmt.Fprintf(warn, "%s: %v\n", t.ID, err)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("the config is retired, but %d task(s) could not be changed: %s", len(failed), strings.Join(failed, ", "))
	}
	return nil
}

// planProfileRetire works out what retiring opts.name touches and the edit
// that does it. It reads cfg for meaning and src only for the raw text the
// edit copies (the new default's path as the operator wrote it).
func planProfileRetire(cfg Config, src string, opts retireOptions, tasks []Task, getenv func(string) string) (retirePlan, tomlEdit, error) {
	plan := retirePlan{Profile: opts.name, Repos: []retireRepo{}, Schedules: []retireSchedule{}, IntakeRules: []retireIntakeRule{}, OtherKeys: []string{}, Tasks: []retireTask{}, TasksAction: opts.tasks}
	if plan.TasksAction == "" {
		plan.TasksAction = retireTasksLeave
	}
	edit := tomlEdit{replace: map[string]tomlValue{}}
	group, ok := cfg.Profiles.Groups[opts.name]
	if !ok {
		if opts.name == "default" {
			return retirePlan{}, edit, errors.New("the default profile can't be retired: it is what every unlisted repo gets (edit [profiles] default instead)")
		}
		names := slices.Sorted(maps.Keys(cfg.Profiles.Groups))
		return retirePlan{}, edit, fmt.Errorf("no profile %q (configured: %s)", opts.name, orDash(strings.Join(names, ", ")))
	}
	edit.remove = append(edit.remove, []string{"profiles", opts.name})
	retired := map[string]bool{}
	for _, k := range group.Repos {
		retired[k] = true
		r := retireRepo{Key: k, Path: cfg.Repos[k], Default: k == cfg.defaultRepoKey()}
		if r.Path == "" && r.Default {
			r.Path = cfg.Repo
		}
		plan.Repos = append(plan.Repos, r)
		edit.remove = append(edit.remove, []string{"repos", k})
	}
	if err := planRetireDefault(cfg, src, opts, retired, getenv, &plan, &edit); err != nil {
		return plan, edit, err
	}
	planRetireSchedules(cfg, retired, &plan, &edit)
	planRetireIntake(cfg, retired, &plan, &edit)
	planRetireOtherKeys(cfg, retired, &plan, &edit)
	plan.Tasks = retiredRepoTasks(cfg, retired, tasks)
	return plan, edit, nil
}

// planRetireDefault names the default repo's successor when the default is
// retired, and refuses a successor nobody needs.
func planRetireDefault(cfg Config, src string, opts retireOptions, retired map[string]bool, getenv func(string) string, plan *retirePlan, edit *tomlEdit) error {
	defaultKey := cfg.defaultRepoKey()
	if !retired[defaultKey] {
		if opts.defaultRepo != "" {
			return fmt.Errorf("--default-repo: the default repo %s isn't in profile %s, so it stays", orDash(defaultKey), opts.name)
		}
		return nil
	}
	d := &retireDefault{Key: defaultKey}
	for _, k := range slices.Sorted(maps.Keys(cfg.Repos)) {
		if !retired[k] {
			d.Choices = append(d.Choices, k)
		}
	}
	plan.DefaultRepo = d
	choices := orDash(strings.Join(d.Choices, ", "))
	if opts.defaultRepo == "" {
		plan.Blocked = fmt.Sprintf("the default repo %s is in profile %s: pass --default-repo KEY to name the repo that takes its place (one of: %s)", defaultKey, opts.name, choices)
		return nil
	}
	if !slices.Contains(d.Choices, opts.defaultRepo) {
		return fmt.Errorf("--default-repo %q: want a [repos] key this retirement keeps (one of: %s)", opts.defaultRepo, choices)
	}
	var rawTree map[string]any
	md, err := toml.Decode(src, &rawTree)
	if err != nil {
		return fmt.Errorf("config.toml doesn't parse: %w", err)
	}
	rawRepos, _ := rawTree["repos"].(map[string]any)
	rawPath, _ := rawRepos[opts.defaultRepo].(string)
	if rawPath == "" {
		return fmt.Errorf("--default-repo %q: [repos] gives it no path", opts.defaultRepo)
	}
	d.NewKey, d.NewPath = opts.defaultRepo, cfg.Repos[opts.defaultRepo]
	edit.replace[tomlPathKey([]string{"repo"})] = tomlValue{text: tomlQuote(rawPath), value: rawPath}
	// Without Postgres the tasks live under the default repo unless
	// tasks_dir says where; moving the default would move them.
	if !cfg.isPostgresStore(getenv) && !md.IsDefined(tasksDirKey) && !md.IsDefined(compatTasksDirKey) {
		plan.Blocked = fmt.Sprintf("the tasks live in the default repo (%s) and would move with it: set tasks_dir = %s in config.toml first", cfg.TasksDir, tomlQuote(cfg.TasksDir))
	}
	return nil
}

// planRetireSchedules takes the schedules that run in a retired repo,
// counting one that names no repo as the default repo's. A schedule names
// its repo with repo = or with a repo: label, and requiredRepo reads both:
// taking only the field would remove a schedule whose label names a kept
// repo whenever the default is retired, and keep one whose label names a
// retired repo, which the edited config would then refuse to load.
func planRetireSchedules(cfg Config, retired map[string]bool, plan *retirePlan, edit *tomlEdit) {
	for _, name := range slices.Sorted(maps.Keys(cfg.Schedules)) {
		repo, _ := cfg.Schedules[name].requiredRepo()
		s := retireSchedule{Name: name, Repo: repo}
		if s.Repo == "" {
			s.Repo, s.ViaDefault = cfg.defaultRepoKey(), true
		}
		if retired[s.Repo] {
			plan.Schedules = append(plan.Schedules, s)
			edit.remove = append(edit.remove, []string{"schedules", name})
		}
	}
}

// planRetireIntake removes intake rules that select only retired repos and
// trims retired repos from the rest. A rule can also name a repo with a
// repo: label it requires or adds, and such a rule goes whole: left behind,
// it would still match a task carrying the retired label (or put that label
// on one) and dispatch it into the default repo, since a repo: label naming
// nothing configured falls back there.
func planRetireIntake(cfg Config, retired map[string]bool, plan *retirePlan, edit *tomlEdit) {
	for i, r := range cfg.Intake.Rules {
		elem := []string{"intake", "rules", fmt.Sprintf("#%d", i)}
		if slices.ContainsFunc(append(slices.Clone(r.Labels), r.AddLabels...), func(l string) bool {
			k, ok := strings.CutPrefix(l, repoLabel)
			return ok && retired[k]
		}) {
			plan.IntakeRules = append(plan.IntakeRules, retireIntakeRule{Name: r.Name, Removed: true})
			edit.remove = append(edit.remove, elem)
			continue
		}
		keeps := slices.DeleteFunc(slices.Clone(r.Repos), func(k string) bool { return retired[k] })
		if len(keeps) == len(r.Repos) {
			continue
		}
		if len(keeps) == 0 {
			// Dropping only its repos would widen the rule to every repo.
			plan.IntakeRules = append(plan.IntakeRules, retireIntakeRule{Name: r.Name, Removed: true})
			edit.remove = append(edit.remove, elem)
			continue
		}
		plan.IntakeRules = append(plan.IntakeRules, retireIntakeRule{Name: r.Name, Keeps: keeps})
		edit.replace[tomlPathKey(append(elem, "repos"))] = tomlStringArray(keeps)
	}
}

// planRetireOtherKeys takes every other key named by a retired repo.
func planRetireOtherKeys(cfg Config, retired map[string]bool, plan *retirePlan, edit *tomlEdit) {
	other := func(path ...string) {
		plan.OtherKeys = append(plan.OtherKeys, strings.Join(path, "."))
		edit.remove = append(edit.remove, path)
	}
	for _, k := range slices.Sorted(maps.Keys(cfg.RepoPrefixes)) {
		if retired[k] {
			other("repo_prefixes", k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(cfg.RepoNeeds)) {
		if retired[k] {
			other("repo_needs", k)
		}
	}
	for _, h := range slices.Sorted(maps.Keys(cfg.Hosts)) {
		for _, k := range slices.Sorted(maps.Keys(cfg.Hosts[h].Repos)) {
			if retired[k] {
				other("hosts", h, "repos", k)
			}
		}
	}
}

// retiredRepoTasks are the open tasks in retired repos, by repo then id. A
// task with no repo: label is the default repo's.
func retiredRepoTasks(cfg Config, retired map[string]bool, tasks []Task) []retireTask {
	out := []retireTask{}
	for _, t := range tasks {
		if t.Status == StatusClosed {
			continue
		}
		name, _ := cfg.repoName(t)
		rt := retireTask{ID: t.ID, Title: t.Title, Status: t.Status, Assignee: t.Assignee, Repo: name}
		if name == "" {
			rt.Repo, rt.ViaDefault = cfg.defaultRepoKey(), true
		}
		if retired[rt.Repo] {
			out = append(out, rt)
		}
	}
	slices.SortFunc(out, func(a, b retireTask) int {
		if c := strings.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// proveRetireEdit makes the edit and proves it: the new text decodes to the
// old less exactly the edit, and it loads as a config.
func proveRetireEdit(src string, edit tomlEdit) (tomlChange, error) {
	text, err := scanTOMLText(src)
	if err != nil {
		return tomlChange{}, err
	}
	change, err := text.apply(edit)
	if err != nil {
		return tomlChange{}, err
	}
	if err := checkTOMLEdit(src, change.text, edit); err != nil {
		return tomlChange{}, err
	}
	dir, err := os.MkdirTemp("", "qm-retire-")
	if err != nil {
		return tomlChange{}, err
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(p, []byte(change.text), 0o600); err != nil {
		return tomlChange{}, err
	}
	if _, err := readConfigFile(p); err != nil {
		return tomlChange{}, fmt.Errorf("the edited config doesn't load: %w", err)
	}
	return change, nil
}

func renderRetirePlan(w io.Writer, p retirePlan, apply bool) {
	switch {
	case p.Applied:
		fmt.Fprintf(w, "Retired profile %s.\n", p.Profile)
	case apply:
		fmt.Fprintf(w, "Profile %s was not retired; nothing changed.\n", p.Profile)
	default:
		fmt.Fprintf(w, "Retiring profile %s would touch the following (dry run, nothing changed).\n", p.Profile)
	}
	fmt.Fprintf(w, "\n%s\n", p.Config)
	fmt.Fprintf(w, "  profile     [profiles.%s]\n", p.Profile)
	var repos []string
	for _, r := range p.Repos {
		s := r.Key
		if r.Default {
			s += " (the default repo)"
		}
		repos = append(repos, s)
	}
	fmt.Fprintf(w, "  repos       %s\n", strings.Join(repos, ", "))
	if d := p.DefaultRepo; d != nil {
		if d.NewKey != "" {
			fmt.Fprintf(w, "  default     repo = %s, in place of %s\n", d.NewKey, d.Key)
		} else {
			fmt.Fprintf(w, "  default     %s needs a successor: --default-repo KEY, one of %s\n", d.Key, orDash(strings.Join(d.Choices, ", ")))
		}
	}
	var scheds []string
	for _, s := range p.Schedules {
		if s.ViaDefault {
			scheds = append(scheds, s.Name+" (no repo, so the default)")
		} else {
			scheds = append(scheds, s.Name+" ("+s.Repo+")")
		}
	}
	fmt.Fprintf(w, "  schedules   %s\n", orDash(strings.Join(scheds, ", ")))
	var rules []string
	for _, r := range p.IntakeRules {
		if r.Removed {
			rules = append(rules, r.Name+" (removed: it selects only these repos)")
		} else {
			rules = append(rules, r.Name+" (keeps repos "+strings.Join(r.Keeps, ", ")+")")
		}
	}
	if len(rules) > 0 {
		fmt.Fprintf(w, "  intake      %s\n", strings.Join(rules, ", "))
	}
	if len(p.OtherKeys) > 0 {
		fmt.Fprintf(w, "  also        %s\n", strings.Join(p.OtherKeys, ", "))
	}
	switch {
	case p.Loads:
		fmt.Fprintf(w, "  check       the edited config loads, and differs from this one by exactly the above\n")
	case p.LoadError != "":
		fmt.Fprintf(w, "  check       FAILED: %s\n", p.LoadError)
	}
	if p.Backup != "" {
		fmt.Fprintf(w, "  backup      %s\n", p.Backup)
	}

	action := map[string]string{retireTasksLeave: "left as they are", retireTasksHold: "held (status blocked, label " + retireHoldLabel + ")", retireTasksClose: "closed as not done"}[p.TasksAction]
	if !p.Applied {
		action = map[string]string{retireTasksLeave: "would be left as they are", retireTasksHold: "would be held (status blocked, label " + retireHoldLabel + ")", retireTasksClose: "would be closed as not done"}[p.TasksAction]
	}
	fmt.Fprintf(w, "\nOpen tasks in these repos: %d, %s.\n", len(p.Tasks), action)
	viaDefault := 0
	for _, t := range p.Tasks {
		repo := t.Repo
		if t.ViaDefault {
			repo += "*"
			viaDefault++
		}
		line := fmt.Sprintf("  %-28s %-11s %-22s %s", t.ID, t.Status, repo, oneLine(t.Title))
		if t.Done != "" {
			line += "  [" + t.Done + "]"
		}
		fmt.Fprintln(w, strings.TrimRight(line, " "))
	}
	if viaDefault > 0 {
		next := "the new default repo"
		if p.DefaultRepo != nil && p.DefaultRepo.NewKey != "" {
			next = p.DefaultRepo.NewKey
		}
		fmt.Fprintf(w, "  * no repo: label, so in the default repo; left alone, they belong to %s afterwards.\n", next)
	}
	if len(p.Tasks) > 0 && !p.Applied && p.TasksAction == retireTasksLeave {
		fmt.Fprintf(w, "  --apply asks what to do with them at a terminal; --tasks hold or --tasks close says it up front.\n")
	}

	switch {
	case p.Blocked != "":
		fmt.Fprintf(w, "\nCan't apply yet: %s.\n", p.Blocked)
	case p.Applied:
		fmt.Fprintf(w, "\nThe ticker reads repos, schedules and intake when it starts: restart it (quartermaster ticker stop, then quartermaster ticker start).\n")
	case !apply && p.Loads:
		fmt.Fprintf(w, "\nRun it again with --apply to retire it (config.toml is backed up first).\n")
	}
}
