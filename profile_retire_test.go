package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
)

// retireFixture is a config with several profiles. The work profile holds
// the default repo, a schedule that runs there because it names no repo, a
// schedule that names one of its repos, an intake rule that selects only its
// repos, one that shares a repo with own, and keys in every other table that
// names repos. Comments sit in all the places an operator leaves them.
const retireFixture = `# The operator's config.
repo = "~/src/work-main"
tasks_dir = "/tmp/qm-retire-test-tasks"
verify_max = 50

[repos]
own-a = "~/src/own-a"
work-b = "~/src/work-b" # trailing comment
side-a = "~/src/side-a"
own-b = "~/src/own-b"
work-c = "~/src/work-c"

# Short task prefixes.
[repo_prefixes]
own-a = "oa"
work-b = "wb"

[repo_needs]
work-c = ["gpu"]
side-a = ["mac"]

[hosts.mini]
machine = "mini"
ssh = "mini.local"

[hosts.mini.repos]
work-b = "~/src/work-b"
side-a = "~/src/side-a"

[profiles]
default = """
Careful.
"""

# Mine.
[profiles.own]
repos = ["own-a", "own-b"]
text = "Finish it."

# ---- work ----
[profiles.work]
repos = [
  "work-main", # the default
  "work-b",
  "work-c",
]
text = """
Do it like work.
[not.a.header]
key = "not a key"
"""
# ---- end work ----

[profiles.side]
repos = ["side-a"]
text = 'Side.'

# Missions.
[schedules.work-report]
cron = "0 9 * * *"
title = "Work report"

[schedules.work-b-sweep]
every = "24h"
title = "Sweep"
repo = "work-b"

[schedules.own-distill]
cron = "30 6 * * *"
title = "Distill"
repo = "own-a"

[intake]
enabled = true

[[intake.rules]]
name = "work-only"
repos = ["work-b", "work-c"]

[[intake.rules]]
name = "mixed"
repos = ["own-a", "work-b"] # shared
labels = ["next"]

[[intake.rules]]
name = "personal"
labels = ["personal"]
`

// retireFixtureAfter is retireFixture with work retired and own-a the new
// default: what --apply must write, byte for byte.
const retireFixtureAfter = `# The operator's config.
repo = "~/src/own-a"
tasks_dir = "/tmp/qm-retire-test-tasks"
verify_max = 50

[repos]
own-a = "~/src/own-a"
side-a = "~/src/side-a"
own-b = "~/src/own-b"

# Short task prefixes.
[repo_prefixes]
own-a = "oa"

[repo_needs]
side-a = ["mac"]

[hosts.mini]
machine = "mini"
ssh = "mini.local"

[hosts.mini.repos]
side-a = "~/src/side-a"

[profiles]
default = """
Careful.
"""

# Mine.
[profiles.own]
repos = ["own-a", "own-b"]
text = "Finish it."

[profiles.side]
repos = ["side-a"]
text = 'Side.'

[schedules.own-distill]
cron = "30 6 * * *"
title = "Distill"
repo = "own-a"

[intake]
enabled = true

[[intake.rules]]
name = "mixed"
repos = ["own-a"] # shared
labels = ["next"]

[[intake.rules]]
name = "personal"
labels = ["personal"]
`

func writeRetireFixture(t *testing.T, body string) (string, Config) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfigFile(path)
	if err != nil {
		t.Fatalf("fixture doesn't load: %v", err)
	}
	return path, cfg
}

type fakeRetireStore struct {
	tasks  []Task
	held   []string
	closed []string
	notes  map[string]string
	fail   string
}

func (f *fakeRetireStore) env() retireEnv {
	f.notes = map[string]string{}
	return retireEnv{
		listTasks: func() ([]Task, error) { return f.tasks, nil },
		hold: func(t Task, note string) error {
			if t.ID == f.fail {
				return errors.New("store said no")
			}
			f.held = append(f.held, t.ID)
			f.notes[t.ID] = note
			return nil
		},
		close: func(t Task, reason string) error {
			f.closed = append(f.closed, t.ID)
			f.notes[t.ID] = reason
			return nil
		},
		getenv: func(string) string { return "" },
		now:    func() time.Time { return time.Date(2027, 1, 8, 17, 0, 0, 0, time.UTC) },
	}
}

func retireFixtureTasks() []Task {
	return []Task{
		{ID: "t-work1", Title: "Work in work-b", Status: StatusInProgress, Labels: []string{"repo:work-b"}},
		{ID: "t-work2", Title: "No label, so the default repo", Status: StatusOpen},
		{ID: "t-work3", Title: "Asking", Status: StatusNeedsMe, Labels: []string{"repo:work-c"}},
		{ID: "t-done", Title: "Closed in work-b", Status: StatusClosed, Labels: []string{"repo:work-b"}},
		{ID: "t-own", Title: "Mine", Status: StatusOpen, Labels: []string{"repo:own-a"}},
		{ID: "t-side", Title: "Side", Status: StatusBlocked, Labels: []string{"repo:side-a"}},
		{ID: "t-gone", Title: "Unknown repo", Status: StatusOpen, Labels: []string{"repo:elsewhere"}},
	}
}

func retireTaskIDs(p retirePlan) []string {
	var ids []string
	for _, t := range p.Tasks {
		ids = append(ids, t.ID)
	}
	return ids
}

func TestProfileRetireDryRunListsEverythingAndChangesNothing(t *testing.T) {
	path, cfg := writeRetireFixture(t, retireFixture)
	store := &fakeRetireStore{tasks: retireFixtureTasks()}
	plan, err := retireProfile(cfg, path, retireOptions{name: "work", defaultRepo: "own-a"}, store.env(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	var repos []string
	for _, r := range plan.Repos {
		repos = append(repos, r.Key)
	}
	if !slices.Equal(repos, []string{"work-main", "work-b", "work-c"}) || !plan.Repos[0].Default {
		t.Fatalf("repos = %+v", plan.Repos)
	}
	if d := plan.DefaultRepo; d == nil || d.Key != "work-main" || d.NewKey != "own-a" || !slices.Equal(d.Choices, []string{"own-a", "own-b", "side-a"}) {
		t.Fatalf("default repo = %+v", plan.DefaultRepo)
	}
	want := []retireSchedule{{Name: "work-b-sweep", Repo: "work-b"}, {Name: "work-report", Repo: "work-main", ViaDefault: true}}
	if !reflect.DeepEqual(plan.Schedules, want) {
		t.Fatalf("schedules = %+v", plan.Schedules)
	}
	wantRules := []retireIntakeRule{{Name: "work-only", Removed: true}, {Name: "mixed", Keeps: []string{"own-a"}}}
	if !reflect.DeepEqual(plan.IntakeRules, wantRules) {
		t.Fatalf("intake rules = %+v", plan.IntakeRules)
	}
	if !slices.Equal(plan.OtherKeys, []string{"repo_prefixes.work-b", "repo_needs.work-c", "hosts.mini.repos.work-b"}) {
		t.Fatalf("other keys = %v", plan.OtherKeys)
	}
	if got := retireTaskIDs(plan); !slices.Equal(got, []string{"t-work1", "t-work3", "t-work2"}) {
		t.Fatalf("tasks = %v (sorted by repo: work-b, work-c, work-main)", got)
	}
	if !plan.Tasks[2].ViaDefault || plan.TasksAction != retireTasksLeave {
		t.Fatalf("tasks = %+v, action %q", plan.Tasks, plan.TasksAction)
	}
	if !plan.Loads || plan.Applied || plan.Backup != "" || plan.Blocked != "" {
		t.Fatalf("plan = %+v", plan)
	}
	if !strings.Contains(plan.Diff, "-[profiles.work]") || !strings.Contains(plan.Diff, `+repo = "~/src/own-a"`) {
		t.Fatalf("diff:\n%s", plan.Diff)
	}
	if got, _ := os.ReadFile(path); string(got) != retireFixture {
		t.Fatal("a dry run changed config.toml")
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("a dry run left files: %v", entries)
	}
	if len(store.held)+len(store.closed) > 0 {
		t.Fatalf("a dry run touched tasks: held %v closed %v", store.held, store.closed)
	}

	var out bytes.Buffer
	renderRetirePlan(&out, plan, false)
	for _, s := range []string{"dry run, nothing changed", "work-main (the default repo)", "repo = own-a, in place of work-main", "work-report (no repo, so the default)", "work-only (removed", "mixed (keeps repos own-a)", "hosts.mini.repos.work-b", "Open tasks in these repos: 3, would be left as they are", "t-work2", "belong to own-a afterwards", "--apply"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("dry run output lacks %q:\n%s", s, out.String())
		}
	}
}

func TestProfileRetireApplyChangesOnlyTheNamedProfile(t *testing.T) {
	path, cfg := writeRetireFixture(t, retireFixture)
	store := &fakeRetireStore{tasks: retireFixtureTasks()}
	plan, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a"}, store.env(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Applied {
		t.Fatalf("not applied: %+v", plan)
	}
	got, _ := os.ReadFile(path)
	if string(got) != retireFixtureAfter {
		t.Fatalf("config.toml after retiring work:\n%s\nwant:\n%s", got, retireFixtureAfter)
	}
	backup, err := os.ReadFile(plan.Backup)
	if err != nil || string(backup) != retireFixture {
		t.Fatalf("backup %s: %v, same as before: %v", plan.Backup, err, string(backup) == retireFixture)
	}
	if want := path + ".bak-20270108T170000Z-retire-work"; plan.Backup != want {
		t.Fatalf("backup = %s, want %s", plan.Backup, want)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("config.toml mode %v, want 0600 kept", info.Mode().Perm())
	}

	after, err := readConfigFile(path)
	if err != nil {
		t.Fatalf("the retired config doesn't load: %v", err)
	}
	if _, ok := after.Profiles.Groups["work"]; ok {
		t.Fatal("profile work is still there")
	}
	for _, name := range []string{"own", "side"} {
		if !reflect.DeepEqual(after.Profiles.Groups[name], cfg.Profiles.Groups[name]) {
			t.Errorf("profile %s changed: %+v -> %+v", name, cfg.Profiles.Groups[name], after.Profiles.Groups[name])
		}
	}
	if after.Profiles.Default != cfg.Profiles.Default {
		t.Error("the default profile changed")
	}
	for _, k := range []string{"own-a", "own-b", "side-a"} {
		if after.Repos[k] != cfg.Repos[k] {
			t.Errorf("repo %s changed", k)
		}
	}
	if len(after.Repos) != 3 || after.defaultRepoKey() != "own-a" {
		t.Errorf("repos %v, default %s", after.Repos, after.defaultRepoKey())
	}
	if !reflect.DeepEqual(after.Schedules["own-distill"], cfg.Schedules["own-distill"]) || len(after.Schedules) != 1 {
		t.Errorf("schedules = %v", after.Schedules)
	}
	if len(after.Intake.Rules) != 2 || after.Intake.Rules[0].Name != "mixed" || !reflect.DeepEqual(after.Intake.Rules[1], cfg.Intake.Rules[2]) {
		t.Errorf("intake rules = %+v", after.Intake.Rules)
	}
	if !reflect.DeepEqual(after.RepoNeeds, map[string][]string{"side-a": {"mac"}}) || after.Hosts["mini"].Repos["side-a"] == "" || len(after.Hosts["mini"].Repos) != 1 {
		t.Errorf("repo_needs %v, hosts %+v", after.RepoNeeds, after.Hosts)
	}

	// Everything that isn't the work profile's decodes as it did.
	var before, now map[string]any
	if _, err := toml.Decode(retireFixture, &before); err != nil {
		t.Fatal(err)
	}
	if _, err := toml.Decode(string(got), &now); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"tasks_dir", "verify_max"} {
		if !reflect.DeepEqual(before[k], now[k]) {
			t.Errorf("%s changed", k)
		}
	}

	if len(store.held)+len(store.closed) > 0 {
		t.Fatalf("tasks were changed without being asked: held %v closed %v", store.held, store.closed)
	}
}

func TestProfileRetireTasksAreTheOperatorsCall(t *testing.T) {
	t.Run("hold", func(t *testing.T) {
		path, cfg := writeRetireFixture(t, retireFixture)
		store := &fakeRetireStore{tasks: retireFixtureTasks()}
		plan, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a", tasks: retireTasksHold}, store.env(), &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(store.held, []string{"t-work1", "t-work3", "t-work2"}) || len(store.closed) != 0 {
			t.Fatalf("held %v closed %v", store.held, store.closed)
		}
		if n := store.notes["t-work1"]; !strings.HasPrefix(n, "BLOCKED: repo work-b was retired with profile work") {
			t.Fatalf("hold note = %q", n)
		}
		if plan.Tasks[0].Done != "held" {
			t.Fatalf("task result = %+v", plan.Tasks[0])
		}
	})
	t.Run("close", func(t *testing.T) {
		path, cfg := writeRetireFixture(t, retireFixture)
		store := &fakeRetireStore{tasks: retireFixtureTasks()}
		if _, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a", tasks: retireTasksClose}, store.env(), &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(store.closed, []string{"t-work1", "t-work3", "t-work2"}) || len(store.held) != 0 {
			t.Fatalf("held %v closed %v", store.held, store.closed)
		}
		if r := store.notes["t-work2"]; !strings.HasPrefix(r, "not done: repo work-main was retired") {
			t.Fatalf("close reason = %q", r)
		}
	})
	t.Run("asked at a terminal", func(t *testing.T) {
		path, cfg := writeRetireFixture(t, retireFixture)
		store := &fakeRetireStore{tasks: retireFixtureTasks()}
		env := store.env()
		var asked []string
		answers := []string{"maybe", "h"}
		env.ask = func(prompt string) (string, error) {
			asked = append(asked, prompt)
			a := answers[0]
			answers = answers[1:]
			return a, nil
		}
		plan, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a"}, env, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if len(asked) != 2 || !strings.Contains(asked[0], "3 open task(s)") || plan.TasksAction != retireTasksHold || len(store.held) != 3 {
			t.Fatalf("asked %q, action %s, held %v", asked, plan.TasksAction, store.held)
		}
	})
	t.Run("a terminal answer of leave, or none, changes nothing", func(t *testing.T) {
		path, cfg := writeRetireFixture(t, retireFixture)
		store := &fakeRetireStore{tasks: retireFixtureTasks()}
		env := store.env()
		env.ask = func(string) (string, error) { return "", nil }
		if _, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a"}, env, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if len(store.held)+len(store.closed) > 0 {
			t.Fatalf("held %v closed %v", store.held, store.closed)
		}
	})
	t.Run("--tasks is the answer, so nothing is asked", func(t *testing.T) {
		path, cfg := writeRetireFixture(t, retireFixture)
		store := &fakeRetireStore{tasks: retireFixtureTasks()}
		env := store.env()
		env.ask = func(string) (string, error) { t.Fatal("asked despite --tasks"); return "", nil }
		if _, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a", tasks: retireTasksLeave}, env, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("an unanswered prompt changes nothing", func(t *testing.T) {
		path, cfg := writeRetireFixture(t, retireFixture)
		store := &fakeRetireStore{tasks: retireFixtureTasks()}
		env := store.env()
		env.ask = func(string) (string, error) { return "", errors.New("EOF") }
		if _, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a"}, env, &bytes.Buffer{}); err == nil {
			t.Fatal("no error")
		}
		if got, _ := os.ReadFile(path); string(got) != retireFixture {
			t.Fatal("config.toml changed though the operator never answered")
		}
	})
	t.Run("a task that can't be held is reported, and the rest go ahead", func(t *testing.T) {
		path, cfg := writeRetireFixture(t, retireFixture)
		store := &fakeRetireStore{tasks: retireFixtureTasks(), fail: "t-work3"}
		var warn bytes.Buffer
		plan, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a", tasks: retireTasksHold}, store.env(), &warn)
		if err == nil || !strings.Contains(err.Error(), "t-work3") {
			t.Fatalf("err = %v", err)
		}
		if !plan.Applied || !slices.Equal(store.held, []string{"t-work1", "t-work2"}) || !strings.HasPrefix(plan.Tasks[1].Done, "failed:") {
			t.Fatalf("applied %v, held %v, tasks %+v", plan.Applied, store.held, plan.Tasks)
		}
	})
}

func TestProfileRetireRefusals(t *testing.T) {
	cases := []struct {
		name    string
		opts    retireOptions
		wantErr string
		blocked string
	}{
		{"unknown profile", retireOptions{name: "nope", apply: true}, `no profile "nope" (configured: own, side, work)`, ""},
		{"default profile", retireOptions{name: "default", apply: true}, "the default profile can't be retired", ""},
		{"no successor for the default repo", retireOptions{name: "work", apply: true}, "pass --default-repo KEY", "pass --default-repo KEY"},
		{"a retired successor", retireOptions{name: "work", apply: true, defaultRepo: "work-b"}, `--default-repo "work-b": want a [repos] key this retirement keeps`, ""},
		{"a successor nobody needs", retireOptions{name: "side", apply: true, defaultRepo: "own-a"}, "the default repo work-main isn't in profile side", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, cfg := writeRetireFixture(t, retireFixture)
			store := &fakeRetireStore{tasks: retireFixtureTasks()}
			plan, err := retireProfile(cfg, path, tc.opts, store.env(), &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if !strings.Contains(plan.Blocked, tc.blocked) {
				t.Fatalf("blocked = %q, want %q", plan.Blocked, tc.blocked)
			}
			if got, _ := os.ReadFile(path); string(got) != retireFixture {
				t.Fatal("config.toml changed")
			}
			if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
				t.Fatalf("left files behind: %v", entries)
			}
		})
	}
}

func TestProfileRetireKeepsTasksWhereTheyLive(t *testing.T) {
	// Without Postgres the tasks live under the default repo when tasks_dir
	// is unset, so moving the default would lose them.
	body := strings.Replace(retireFixture, "tasks_dir = \"/tmp/qm-retire-test-tasks\"\n", "", 1)
	path, cfg := writeRetireFixture(t, body)
	store := &fakeRetireStore{}
	plan, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a"}, store.env(), &bytes.Buffer{})
	if err == nil || !strings.Contains(plan.Blocked, "set tasks_dir") {
		t.Fatalf("err %v, blocked %q", err, plan.Blocked)
	}
	if got, _ := os.ReadFile(path); string(got) != body {
		t.Fatal("config.toml changed")
	}
	// A profile without the default repo needs no tasks_dir.
	if _, err := retireProfile(cfg, path, retireOptions{name: "side", apply: true}, store.env(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}

func TestProfileRetireRefusesAConfigThatChangedUnderIt(t *testing.T) {
	path, cfg := writeRetireFixture(t, retireFixture)
	env := (&fakeRetireStore{}).env()
	env.listTasks = func() ([]Task, error) {
		// Another editor saves between the read and the write.
		return nil, os.WriteFile(path, []byte(retireFixture+"\n# edited\n"), 0o600)
	}
	_, err := retireProfile(cfg, path, retireOptions{name: "side", apply: true}, env, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "changed while this ran") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := os.ReadFile(path); !strings.HasSuffix(string(got), "# edited\n") {
		t.Fatal("the other edit was overwritten")
	}
}

func TestProfileRetireWritesThroughALinkedConfig(t *testing.T) {
	_, cfg := writeRetireFixture(t, retireFixture)
	dir := t.TempDir()
	real := filepath.Join(dir, "dotfiles-config.toml")
	if err := os.WriteFile(real, []byte(retireFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "config.toml")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := retireProfile(cfg, link, retireOptions{name: "side", apply: true}, (&fakeRetireStore{}).env(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("config.toml is no longer a link")
	}
	got, _ := os.ReadFile(real)
	if strings.Contains(string(got), "[profiles.side]") || !strings.Contains(string(got), "[profiles.work]") {
		t.Fatalf("linked file:\n%s", got)
	}
}

func TestProfileRetireCommandParsesFlagsAfterTheName(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(retireFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfigFile(filepath.Join(dir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	env := commandEnv{Cfg: cfg, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &bytes.Buffer{}, Getenv: func(string) string { return "" }}
	for _, args := range [][]string{{"--tasks", "sometimes", "work"}, {}, {"a", "b"}} {
		if err := profileRetireCommand(env, args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	layer2 := env
	layer2.Getenv = func(k string) string {
		if k == layerEnv {
			return layerExec
		}
		return ""
	}
	if err := profileRetireCommand(layer2, []string{"side", "--apply"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("a Layer 2 caller applied a retirement: %v", err)
	}
}

func TestTOMLTextEdits(t *testing.T) {
	src := `top = 1 # one
"quoted.key" = "x"
dotted.inner = 'y'
multi = """
[looks.like.a.header]
also = "a key"
"""
literal = '''
# not a comment
'''
arr = [
  1, # a comment ] with a bracket
  "two]", 'three[',
]
inline = { a = 1, b = [2, 3] }

[a]
keep = true
drop = "me"

[a."b.c"]
x = 1

[[arr2]]
name = "first"

[arr2.sub]
deep = 1

[[arr2]]
name = "second"
`
	text, err := scanTOMLText(src)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, st := range text.stmts {
		if st.kind == tomlKeyValue || st.kind == tomlTable || st.kind == tomlArrayTable {
			paths = append(paths, strings.Join(st.path, "/"))
		}
	}
	want := []string{"top", "quoted.key", "dotted/inner", "multi", "literal", "arr", "inline", "a", "a/keep", "a/drop", "a/b.c", "a/b.c/x", "arr2/#0", "arr2/#0/name", "arr2/#0/sub", "arr2/#0/sub/deep", "arr2/#1", "arr2/#1/name"}
	if !slices.Equal(paths, want) {
		t.Fatalf("paths:\n%v\nwant:\n%v", paths, want)
	}
	edit := tomlEdit{
		remove:  [][]string{{"multi"}, {"arr"}, {"a", "drop"}, {"a", "b.c"}, {"arr2", "#0"}, {"dotted"}},
		replace: map[string]tomlValue{tomlPathKey([]string{"top"}): {text: "2", value: int64(2)}, tomlPathKey([]string{"arr2", "#1", "name"}): {text: `"only"`, value: "only"}},
	}
	change, err := text.apply(edit)
	if err != nil {
		t.Fatal(err)
	}
	wantText := `top = 2 # one
"quoted.key" = "x"
literal = '''
# not a comment
'''
inline = { a = 1, b = [2, 3] }

[a]
keep = true

[[arr2]]
name = "only"
`
	if change.text != wantText {
		t.Fatalf("edited:\n%s\nwant:\n%s", change.text, wantText)
	}
	if err := checkTOMLEdit(src, change.text, edit); err != nil {
		t.Fatal(err)
	}
	// The check catches an edit that did more than it said.
	if err := checkTOMLEdit(src, strings.Replace(change.text, "keep = true\n", "", 1), edit); err == nil || !strings.Contains(err.Error(), "differs from the plan at a") {
		t.Fatalf("an extra removal passed the check: %v", err)
	}
	// And one that did less.
	if err := checkTOMLEdit(src, src, edit); err == nil {
		t.Fatal("an edit that did nothing passed the check")
	}
	// A replacement with nothing to replace is an error.
	if _, err := text.apply(tomlEdit{replace: map[string]tomlValue{tomlPathKey([]string{"missing"}): {text: "1", value: int64(1)}}}); err == nil {
		t.Fatal("replaced a key that isn't there")
	}
}

func TestTOMLTextRefusesWhatItCannotRead(t *testing.T) {
	for _, src := range []string{"a = \"unterminated\n", "a = [1, 2\n", "[a\n", "a = '''\nno end\n", "= 1\n"} {
		if _, err := scanTOMLText(src); err == nil {
			t.Errorf("%q: no error", src)
		}
	}
}

// A schedule or intake rule can name a repo with a repo: label instead of
// the repo field or repos list. Retirement reads those too, and it still
// works when every intake rule goes, which leaves no rules key in the text.
func TestProfileRetireReadsRepoLabelsAndRemovesTheLastRule(t *testing.T) {
	body := `repo = "~/src/work-main"
tasks_dir = "/tmp/qm-retire-test-tasks"

[repos]
own-a = "~/src/own-a"
work-b = "~/src/work-b"

[profiles.own]
repos = ["own-a"]
text = "Finish it."

[profiles.work]
repos = ["work-main", "work-b"]
text = "Work."

[schedules.labeled-kept]
cron = "0 9 * * *"
title = "Kept, by label"
labels = ["repo:own-a"]

[schedules.labeled-retired]
cron = "0 10 * * *"
title = "Retired, by label"
labels = ["repo:work-b"]

[intake]
enabled = true

[[intake.rules]]
name = "by-label"
labels = ["repo:work-b"]

[[intake.rules]]
name = "adds-the-label"
labels = ["next"]
add_labels = ["repo:work-b"]
`
	path, cfg := writeRetireFixture(t, body)
	store := &fakeRetireStore{}
	plan, err := retireProfile(cfg, path, retireOptions{name: "work", apply: true, defaultRepo: "own-a"}, store.env(), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("retire: %v (plan %+v)", err, plan)
	}
	if len(plan.Schedules) != 1 || plan.Schedules[0].Name != "labeled-retired" || plan.Schedules[0].ViaDefault {
		t.Fatalf("schedules = %+v, want only the one whose label names a retired repo", plan.Schedules)
	}
	if len(plan.IntakeRules) != 2 {
		t.Fatalf("intake rules = %+v, want both removed", plan.IntakeRules)
	}
	after, err := readConfigFile(path)
	if err != nil {
		t.Fatalf("the retired config doesn't load: %v", err)
	}
	if _, ok := after.Schedules["labeled-kept"]; !ok || len(after.Schedules) != 1 {
		t.Errorf("schedules after = %v, want the kept repo's schedule alone", after.Schedules)
	}
	if len(after.Intake.Rules) != 0 {
		t.Errorf("intake rules after = %+v", after.Intake.Rules)
	}
}
