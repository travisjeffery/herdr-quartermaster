package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var loginT0 = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

const loginRun = "aws sso login --profile viewer"

// fakeLogins is the store, the dial's state, a verify command and a
// dispatcher, all in memory. Nothing here runs a real login or browser.
type fakeLogins struct {
	t     *testing.T
	now   time.Time
	tasks []Task

	autoState autonomyState
	stopped   bool
	signedIn  bool
	verifies  int
	verified  [][]string
	created   []TaskCreateOpts
	dispatch  []string
	dispErr   error
	woken     []string
	events    []Event
	jrn       []journalRecord
	nextID    int
}

func newFakeLogins(t *testing.T) *fakeLogins {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	return &fakeLogins{t: t, now: loginT0}
}

func (f *fakeLogins) find(id string) *Task {
	for i := range f.tasks {
		if f.tasks[i].ID == id {
			return &f.tasks[i]
		}
	}
	return nil
}

func (f *fakeLogins) env() LoginEnv {
	return LoginEnv{
		show: func(id string) (Task, error) {
			if b := f.find(id); b != nil {
				return *b, nil
			}
			return Task{}, fmt.Errorf("no task %s", id)
		},
		commit: func(expected Task, note string) error {
			b := f.find(expected.ID)
			if b == nil || b.Status != StatusNeedsMe || b.Notes != expected.Notes {
				return errQuestionChanged
			}
			b.Notes = strings.TrimSpace(b.Notes) + "\n" + note
			b.Status = StatusInProgress
			return nil
		},
		wake: func(b Task, prompt string) string {
			if !strings.HasPrefix(prompt, "[quartermaster ticker: automated]") {
				f.t.Errorf("wake prompt %q is not marked automated", prompt)
			}
			f.woken = append(f.woken, b.ID)
			return "prompted its worker"
		},
		create: func(o TaskCreateOpts) (Task, error) {
			f.nextID++
			b := Task{ID: fmt.Sprintf("h-%d", f.nextID), Title: o.Title, Status: StatusOpen, Labels: slices.Clone(o.Labels), Description: o.Description}
			f.tasks = append(f.tasks, b)
			f.created = append(f.created, o)
			return b, nil
		},
		dispatch: func(id string, o DispatchOpts) (string, error) {
			if o.By != loginActor {
				f.t.Errorf("dispatch %s by %q, want %q", id, o.By, loginActor)
			}
			if f.dispErr != nil {
				return "", f.dispErr
			}
			f.find(id).Status = StatusInProgress
			f.dispatch = append(f.dispatch, id+":"+o.Role)
			return "started worker", nil
		},
		verify: func(argv []string) error {
			f.verifies++
			f.verified = append(f.verified, slices.Clone(argv))
			if f.signedIn {
				return nil
			}
			return errors.New("verify failed: exit status 255")
		},
		event:    func(e Event) error { f.events = append(f.events, e); return nil },
		journal:  func(r journalRecord) error { f.jrn = append(f.jrn, r); return nil },
		autonomy: func() (autonomyState, bool, error) { return f.autoState, f.stopped, nil },
		now:      func() time.Time { return f.now },
	}
}

func (f *fakeLogins) pass(cfg Config) []LoginPassResult {
	f.t.Helper()
	res, err := runLoginPass(cfg, f.env(), slices.Clone(f.tasks))
	if err != nil {
		f.t.Fatalf("pass: %v", err)
	}
	return res
}

func (f *fakeLogins) records(action string) []journalRecord {
	var out []journalRecord
	for _, r := range f.jrn {
		if r.Kind == journalLogin && (action == "" || r.Action == action) {
			out = append(out, r)
		}
	}
	return out
}

// waitingTask is a task stopped at needs_me on RUN: cmd.
func waitingTask(id, cmd string) Task {
	return Task{ID: id, Title: "task " + id, Status: StatusNeedsMe, Priority: 2,
		Notes: "started on the report\nRUN: " + cmd + "\nneeds read access to the bucket"}
}

func strP(s string) *string { return &s }

func loginConfig(t *testing.T, level int, logins ...LoginConfig) Config {
	t.Helper()
	cfg := defaultConfig()
	cfg.Repo = filepath.Join(t.TempDir(), "main")
	cfg.Autonomy.Level = level
	cfg.Autonomy.Max = 7
	cfg.Login.Enabled = true
	cfg.Logins = logins
	return cfg
}

func assertWaiting(t *testing.T, f *fakeLogins, ids ...string) {
	t.Helper()
	for _, id := range ids {
		b := f.find(id)
		if b.Status != StatusNeedsMe || !hasPendingRun(b.Notes) || strings.Contains(b.Notes, "RAN:") {
			t.Fatalf("%s should still wait on its RUN: for the operator: %s\n%s", id, b.Status, b.Notes)
		}
	}
}

func assertReleased(t *testing.T, f *fakeLogins, cmd, result string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		b := f.find(id)
		if b.Status != StatusInProgress || hasPendingRun(b.Notes) {
			t.Fatalf("%s not released: %s\n%s", id, b.Status, b.Notes)
		}
		if !strings.Contains(b.Notes, "RAN: "+cmd+" → "+result) || !strings.Contains(b.Notes, "AUTO: [ticker L") {
			t.Fatalf("%s notes lack the RAN: %q and AUTO: lines:\n%s", id, result, b.Notes)
		}
	}
}

func TestLoginRecognizers(t *testing.T) {
	accept := []struct {
		cmd, recognizer string
		verify          []string
	}{
		{"aws sso login", "aws-sso", []string{"aws", "sts", "get-caller-identity"}},
		{"aws sso login --profile viewer", "aws-sso", []string{"aws", "sts", "get-caller-identity", "--profile", "viewer"}},
		{"aws sso login --profile=viewer --no-browser --use-device-code", "aws-sso", []string{"aws", "sts", "get-caller-identity", "--profile", "viewer"}},
		{"aws sso login --sso-session corp", "aws-sso", nil},
		{"aws sso login --sso-session corp --profile viewer", "aws-sso", []string{"aws", "sts", "get-caller-identity", "--profile", "viewer"}},
		{"gcloud auth login", "gcloud", nil},
		{"gcloud auth login someone@example.com --no-browser", "gcloud", nil},
		{"gcloud auth login --no-launch-browser", "gcloud", nil},
		{"gcloud auth application-default login", "gcloud-adc", nil},
		{"gcloud auth application-default login --no-browser", "gcloud-adc", nil},
		{"gh auth login", "gh", []string{"gh", "auth", "status"}},
		{"gh auth login --hostname github.example.com --web --git-protocol ssh", "gh", []string{"gh", "auth", "status", "--hostname", "github.example.com"}},
		{"az login", "az", []string{"az", "account", "show"}},
		{"az login --tenant example.onmicrosoft.com --use-device-code", "az", []string{"az", "account", "show"}},
		{"  aws   sso login  --profile viewer ", "aws-sso", []string{"aws", "sts", "get-caller-identity", "--profile", "viewer"}},
	}
	for _, tc := range accept {
		m, why := recognizeLogin(tc.cmd)
		if why != "" || m.Recognizer != tc.recognizer || !slices.Equal(m.Verify, tc.verify) {
			t.Errorf("recognizeLogin(%q) = %+v, %q; want %s with verify %v", tc.cmd, m, why, tc.recognizer, tc.verify)
		}
	}
	reject := []struct{ cmd, want string }{
		{"aws sso login --profile viewer --region us-east-1", "not on its list"},
		{"aws sso login --profile viewer; rm -rf ~", "shell character"},
		{"aws sso login --profile viewer && make deploy", "shell character"},
		{"aws sso login --profile viewer || true", "shell character"},
		{"aws sso login | tee out", "shell character"},
		{"aws sso login > out", "shell character"},
		{"aws sso login --profile $(whoami)", "shell character"},
		{"aws sso login --profile `whoami`", "shell character"},
		{"AWS_PROFILE=viewer aws sso login", "environment assignment"},
		{"aws sso login --profile 'viewer'", "shell character"},
		{"aws sso login --profile", "needs a value"},
		{"aws sso login --profile viewer --profile other", "given twice"},
		{"aws sso login extra", "unexpected argument"},
		{"aws sso logout", "no built-in recogniser"},
		{"aws configure sso", "no built-in recogniser"},
		{"gh auth login --with-token", "carries a secret"},
		{"gh auth login --git-protocol ftp", "must be one of"},
		{"gh auth login --hostname github.com --scopes repo", "not on its list"},
		{"gh auth refresh", "no built-in recogniser"},
		{"az login --password hunter2", "carries a secret"},
		{"az login -p hunter2", "carries a secret"},
		{"az login --service-principal", "not on its list"},
		{"gcloud auth login a@example.com b@example.com", "unexpected argument"},
		{"gcloud auth login --cred-file key.json", "carries a secret"},
		{"gcloud auth application-default login someone@example.com", "unexpected argument"},
		{"gcloud auth print-access-token", "no built-in recogniser"},
		{"make deploy", "no built-in recogniser"},
	}
	for _, tc := range reject {
		if m, why := recognizeLogin(tc.cmd); why == "" || !strings.Contains(why, tc.want) {
			t.Errorf("recognizeLogin(%q) = %+v, %q; want refused with %q", tc.cmd, m, why, tc.want)
		}
	}
	// No derived verify prints a credential.
	for _, r := range loginRecognizers {
		if r.verify == nil {
			continue
		}
		v := strings.Join(r.verify(map[string]string{"--profile": "p", "--hostname": "h"}, nil), " ")
		for _, bad := range []string{"token", "--show-token", "credentials", "export"} {
			if strings.Contains(v, bad) {
				t.Errorf("%s verify %q could print a credential", r.Name, v)
			}
		}
	}
}

func TestLoginConfigValidation(t *testing.T) {
	repoDir := t.TempDir()
	load := func(t *testing.T, body string) (Config, error) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
		head := fmt.Sprintf("repo = %q\n\n", repoDir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(head+body), 0o600); err != nil {
			t.Fatal(err)
		}
		return loadConfig()
	}
	const entry = "[[logins]]\nname = \"deploy-portal\"\nrun = \"portal-cli login --env dev\"\n"

	t.Run("absent is off", func(t *testing.T) {
		cfg, err := load(t, "")
		if err != nil || cfg.Login.Enabled || len(cfg.Logins) != 0 {
			t.Fatalf("default = %+v %+v (err %v)", cfg.Login, cfg.Logins, err)
		}
		r, ok, _ := cfg.resolveLogin("aws sso login")
		if !ok || r.Class != 5 || r.Retry != 6*time.Hour || r.Mode != "auto" || r.Role != roleImplementer || r.Hosts != nil {
			t.Fatalf("defaults = %+v", r)
		}
	})
	t.Run("a full config loads", func(t *testing.T) {
		cfg, err := load(t, `[login]
enabled = true
browser = ["omarchy", "agent", "browser"]
passkey = "passkey"
vault = "agents"
class = 4
retry_hours = 3
hosts = ["*.awsapps.com", "github.com"]

`+entry+`verify = ["portal-cli", "whoami"]
hosts = ["portal.example.com"]
class = 6
role = "implementer"
retry_hours = 2
passkey = "never"
vault = "other"

[[logins]]
name = "keep-gh"
run = "gh auth login"
enabled = false
`)
		if err != nil {
			t.Fatal(err)
		}
		r, ok, _ := cfg.resolveLogin("aws sso login")
		if !cfg.Login.Enabled || !ok || r.Class != 4 || r.Retry != 3*time.Hour || r.Mode != "passkey" || r.Vault != "agents" || !slices.Equal(r.Hosts, []string{"*.awsapps.com", "github.com"}) {
			t.Fatalf("global defaults = %+v", r)
		}
		e, ok, _ := cfg.resolveLogin("portal-cli   login --env dev")
		if !ok || e.Key != "deploy-portal" || e.Class != 6 || e.Retry != 2*time.Hour || e.Mode != "never" || e.Vault != "other" || !slices.Equal(e.Verify, []string{"portal-cli", "whoami"}) || !slices.Equal(e.Hosts, []string{"portal.example.com"}) {
			t.Fatalf("entry = %+v", e)
		}
		if _, ok, why := cfg.resolveLogin("gh auth login"); ok || !strings.Contains(why, "enabled = false") {
			t.Fatalf("disabled entry resolved: %q", why)
		}
	})
	refusals := []struct{ name, body, want string }{
		{"missing name", "[[logins]]\nrun = \"x login\"\n", "name is required"},
		{"bad name", strings.Replace(entry, "deploy-portal", "Deploy Portal", 1), "name must match"},
		{"builtin-looking name", strings.Replace(entry, "deploy-portal", "aws-sso-0a1b2c3d", 1), "name must match"},
		{"duplicate name", entry + "\n" + strings.Replace(entry, "--env dev", "--env prod", 1), "duplicate login name"},
		{"duplicate run", entry + "\n" + strings.Replace(strings.Replace(entry, "deploy-portal", "other", 1), "login --env", "login   --env", 1), "duplicate run"},
		{"missing run", "[[logins]]\nname = \"a\"\n", "run is required"},
		{"empty verify", entry + "verify = []\n", "verify is empty"},
		{"empty verify argument", entry + "verify = [\"portal-cli\", \"\"]\n", "verify has an empty argument"},
		{"empty entry hosts", entry + "hosts = []\n", "hosts is empty"},
		{"empty global hosts", "[login]\nhosts = []\n", "[login]: hosts is empty"},
		{"bare star host", entry + "hosts = [\"*\"]\n", `host "*"`},
		{"star tld host", entry + "hosts = [\"*.com\"]\n", `host "*.com"`},
		{"double star host", entry + "hosts = [\"*.*.example.com\"]\n", `host "*.*.example.com"`},
		{"inner star host", entry + "hosts = [\"a.*.example.com\"]\n", `host "a.*.example.com"`},
		{"glued star host", "[login]\nhosts = [\"*example.com\"]\n", `host "*example.com"`},
		{"url host", entry + "hosts = [\"https://x.example.com\"]\n", `host "https://x.example.com"`},
		{"class high", entry + "class = 10\n", "class 10 must be between 0 and 9"},
		{"global class low", "[login]\nclass = -1\n", "[login]: class -1 must be between 0 and 9"},
		{"unknown role", entry + "role = \"no-such-role\"\n", "role:"},
		{"retry zero", entry + "retry_hours = 0\n", "retry_hours 0 must be at least 1"},
		{"global retry zero", "[login]\nretry_hours = 0\n", "[login]: retry_hours 0"},
		{"unknown key", entry + "passkeys = \"auto\"\n", `[[logins]] unknown key "passkeys"`},
		{"unknown login key", "[login]\nenable = true\n", `[login] unknown key "enable"`},
		{"empty browser", "[login]\nbrowser = []\n", "[login] browser is empty"},
		{"empty browser argument", "[login]\nbrowser = [\"omarchy\", \"\"]\n", "[login] browser has an empty argument"},
		{"bad mode", entry + "passkey = \"always\"\n", `passkey "always" must be one of auto, passkey, never`},
		{"bool mode", entry + "passkey = true\n", "passkey"},
		{"bad global mode", "[login]\npasskey = \"sometimes\"\n", `[login]: passkey "sometimes"`},
		{"empty mode", entry + "passkey = \"\"\n", `passkey "" must be one of`},
		{"empty vault", entry + "vault = \"\"\n", "vault is empty"},
		{"blank global vault", "[login]\nvault = \" \"\n", "[login]: vault is empty"},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(t, tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadConfig error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestLoginOffDoesNothing(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 7, LoginConfig{Name: "portal", Run: "portal-cli login", Verify: []string{"portal-cli", "whoami"}})
	cfg.Login.Enabled = false
	f.signedIn = true
	f.tasks = []Task{waitingTask("t-1", loginRun), waitingTask("t-2", "portal-cli login")}
	loginTickerEnv = func(Ticker) LoginEnv { return f.env() }
	loginLast.Store(0)
	t.Cleanup(func() {
		loginTickerEnv = func(t Ticker) LoginEnv { return liveLoginEnv(t.cfg, t.herdr) }
		loginLast.Store(0)
	})
	if err := loginTickHook(Ticker{cfg: cfg}, tickPass{Now: f.now, AllTasks: f.tasks}); err != nil {
		t.Fatal(err)
	}
	if res := f.pass(cfg); res != nil {
		t.Fatalf("pass with the switch off = %+v", res)
	}
	for _, p := range []string{loginStatePath(), loginLockPath()} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s exists with the switch off (err %v)", p, err)
		}
	}
	if f.verifies != 0 || len(f.created) != 0 || len(f.jrn) != 0 || len(f.events) != 0 || loginLast.Load() != 0 {
		t.Fatalf("switch off did work: verifies %d created %v journal %v events %v", f.verifies, f.created, f.jrn, f.events)
	}
	assertWaiting(t, f, "t-1", "t-2")
	if loginsGuide(cfg) != "" || strings.Contains(coordinatorGuide(cfg), "[login]") || strings.Contains(deskGuide(cfg), "[login]") {
		t.Fatal("the guides change with the switch off")
	}
}

func TestLoginAlreadySignedInReleases(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 5)
	f.signedIn = true
	f.tasks = []Task{waitingTask("t-1", loginRun)}
	f.pass(cfg)
	assertReleased(t, f, loginRun, "already signed in (verified)", "t-1")
	if !slices.Equal(f.woken, []string{"t-1"}) || len(f.created) != 0 {
		t.Fatalf("woken %v created %v", f.woken, f.created)
	}
	if len(f.verified) != 1 || !slices.Equal(f.verified[0], []string{"aws", "sts", "get-caller-identity", "--profile", "viewer"}) {
		t.Fatalf("verify ran %v", f.verified)
	}
	if r := f.records(loginVerified); len(r) != 1 || r[0].Task != "t-1" || r[0].Class != 5 || !r[0].Pass {
		t.Fatalf("verified records = %+v", r)
	}
	f.pass(cfg)
	if f.verifies != 1 {
		t.Fatalf("verify ran %d times, want once", f.verifies)
	}
}

func TestLoginNearMissesStayWithOperator(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 7)
	f.signedIn = true
	paired := waitingTask("t-question", loginRun)
	paired.Notes += "\nQUESTION: which profile? Recommendation: 1 — viewer\nOPTIONS:\n1. viewer\n2. admin\nCLASS: 5 — sign in"
	helperOwn := waitingTask("t-helper", loginRun)
	helperOwn.Labels = []string{loginLabel + "aws-sso-00000000"}
	f.tasks = []Task{
		waitingTask("t-flag", loginRun+" --region us-east-1"),
		waitingTask("t-semi", loginRun+"; make deploy"),
		waitingTask("t-pipe", loginRun+" | tee log"),
		waitingTask("t-env", "AWS_PROFILE=viewer aws sso login"),
		waitingTask("t-token", "gh auth login --with-token"),
		waitingTask("t-other", "make deploy"),
		paired,
		helperOwn,
		waitingTask("t-spaces", "aws  sso   login  --profile   viewer"),
	}
	f.pass(cfg)
	assertWaiting(t, f, "t-flag", "t-semi", "t-pipe", "t-env", "t-token", "t-other", "t-question", "t-helper")
	assertReleased(t, f, "aws  sso   login  --profile   viewer", "already signed in (verified)", "t-spaces")
	if len(f.created) != 0 {
		t.Fatalf("created %v", f.created)
	}

	// Nothing recognised at all: verify never runs and no state is written.
	g := newFakeLogins(t)
	g.tasks = []Task{waitingTask("t-flag", loginRun+" --region us-east-1")}
	g.pass(cfg)
	if g.verifies != 0 {
		t.Fatalf("verify ran %d times for a near miss", g.verifies)
	}
	if _, err := os.Stat(loginStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state written with nothing waiting (err %v)", err)
	}
}

func TestLoginEntryOverridesRecognizer(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 6, LoginConfig{Name: "aws-viewer", Run: loginRun, Verify: []string{"aws", "sts", "get-caller-identity", "--profile", "viewer", "--region", "us-east-1"}, Class: intP(6)})
	f.tasks = []Task{waitingTask("t-1", loginRun)}
	f.pass(cfg)
	if len(f.verified) != 1 || !slices.Contains(f.verified[0], "--region") {
		t.Fatalf("entry verify not used: %v", f.verified)
	}
	if len(f.created) != 1 || !slices.Contains(f.created[0].Labels, "login:aws-viewer") || !strings.Contains(f.created[0].Description, "[[logins]] aws-viewer") || !strings.Contains(f.created[0].Description, "--class 6") {
		t.Fatalf("helper = %+v", f.created)
	}

	// enabled = false keeps a recognised command with the operator.
	g := newFakeLogins(t)
	off := false
	cfg = loginConfig(t, 7, LoginConfig{Name: "keep", Run: loginRun, Enabled: &off})
	g.signedIn = true
	g.tasks = []Task{waitingTask("t-1", loginRun)}
	g.pass(cfg)
	assertWaiting(t, g, "t-1")
	if g.verifies != 0 || len(g.created) != 0 {
		t.Fatalf("disabled entry did work: verifies %d created %v", g.verifies, g.created)
	}

	// A custom entry for a command no recogniser knows.
	h := newFakeLogins(t)
	cfg = loginConfig(t, 7, LoginConfig{Name: "portal", Run: "portal-cli login --env dev", Verify: []string{"portal-cli", "whoami"}})
	h.signedIn = true
	h.tasks = []Task{waitingTask("t-1", "portal-cli login --env dev")}
	h.pass(cfg)
	assertReleased(t, h, "portal-cli login --env dev", "already signed in (verified)", "t-1")
}

func TestLoginWithoutVerifyIsNeverAssumedSignedIn(t *testing.T) {
	const cmd = "gcloud auth login --no-browser"
	f := newFakeLogins(t)
	cfg := loginConfig(t, 5)
	f.signedIn = true // a verify would pass, but this login has none
	f.tasks = []Task{waitingTask("t-1", cmd), waitingTask("t-2", cmd)}
	f.pass(cfg)
	assertWaiting(t, f, "t-1", "t-2")
	if f.verifies != 0 || len(f.created) != 1 {
		t.Fatalf("verifies %d, created %d helpers", f.verifies, len(f.created))
	}
	d := f.created[0].Description
	if !strings.Contains(d, loginExitMarker) || !strings.Contains(d, "no read-only check") {
		t.Fatalf("description:\n%s", d)
	}
	if r := f.records(loginStarted); len(r) != 1 || !strings.Contains(r[0].Text, "no verify command") {
		t.Fatalf("started = %+v", r)
	}
	// Closed without the exit note: blocked, nothing released.
	h := f.find("h-1")
	h.Status = StatusClosed
	f.now = f.now.Add(time.Minute)
	f.pass(cfg)
	assertWaiting(t, f, "t-1", "t-2")
	if len(f.events) != 1 || !strings.Contains(f.events[0].Summary, loginExitMarker) {
		t.Fatalf("events = %+v", f.events)
	}
	// After the backoff, a new helper that notes the exit releases both.
	f.now = f.now.Add(7 * time.Hour)
	f.pass(cfg)
	if len(f.created) != 2 {
		t.Fatalf("created %d helpers", len(f.created))
	}
	h = f.find("h-2")
	h.Status, h.Notes = StatusClosed, "ran it\n"+loginExitMarker
	f.now = f.now.Add(time.Minute)
	f.pass(cfg)
	assertReleased(t, f, cmd, "signed in by login helper h-2 (the command exited 0)", "t-1", "t-2")
	if f.verifies != 0 {
		t.Fatalf("verify ran %d times", f.verifies)
	}
}

func TestLoginOneHelperPerCommandAndReleasesAll(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 5)
	other := "aws sso login --profile other"
	f.tasks = []Task{waitingTask("t-1", loginRun), waitingTask("t-2", loginRun), waitingTask("t-3", " aws sso  login --profile viewer"), waitingTask("t-9", other)}
	f.tasks[1].Priority = 1
	f.pass(cfg)
	if len(f.created) != 2 || len(f.dispatch) != 2 {
		t.Fatalf("created %d helpers, dispatched %v", len(f.created), f.dispatch)
	}
	var c TaskCreateOpts
	for _, o := range f.created {
		if strings.Contains(o.Description, "t-1, t-2, t-3 are waiting") {
			c = o
		}
	}
	key := loginKey("aws-sso", loginRun)
	for _, l := range []string{"login:" + key, intakeAutoLabel, LabelNext, "role:implementer"} {
		if !slices.Contains(c.Labels, l) {
			t.Fatalf("helper labels %v lack %s", c.Labels, l)
		}
	}
	if c.Priority != 1 || len(acceptanceCriteria(c.Description)) != 1 {
		t.Fatalf("helper = %+v", c)
	}
	if r := f.records(loginStarted); len(r) != 2 || !strings.Contains(r[0].Text+r[1].Text, "password manager auto, any vault") {
		t.Fatalf("started records = %+v", r)
	}
	assertWaiting(t, f, "t-1", "t-2", "t-3", "t-9")

	f.tasks = append(f.tasks, waitingTask("t-4", loginRun))
	for range 2 {
		f.now = f.now.Add(time.Minute)
		f.pass(cfg)
	}
	if len(f.created) != 2 {
		t.Fatalf("created %d helpers", len(f.created))
	}

	// The viewer helper signs in and closes: its four tasks are released.
	helper := ""
	for _, b := range f.tasks {
		if slices.Contains(b.Labels, "login:"+key) {
			helper = b.ID
		}
	}
	f.signedIn = true
	f.find(helper).Status = StatusClosed
	f.now = f.now.Add(time.Minute)
	f.pass(cfg)
	assertReleased(t, f, loginRun, "signed in by login helper "+helper+" (verified)", "t-1", "t-2", "t-4")
	if b := f.find("t-3"); b.Status != StatusInProgress {
		t.Fatalf("t-3 not released: %s", b.Status)
	}
	if r := f.records(loginCompleted); len(r) != 1 || r[0].Task != helper {
		t.Fatalf("completed records = %+v", r)
	}
	if len(f.events) != 0 {
		t.Fatalf("events %v", f.events)
	}
}

func TestLoginBlockedHelperAndRetry(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 5)
	f.tasks = []Task{waitingTask("t-1", loginRun), waitingTask("t-2", loginRun)}
	f.pass(cfg)
	h := f.find("h-1")
	h.Status = StatusNeedsMe
	h.Notes = "the extension asked to unlock the vault; stopped"
	for range 2 {
		f.now = f.now.Add(time.Minute)
		f.pass(cfg)
	}
	assertWaiting(t, f, "t-1", "t-2")
	if len(f.events) != 1 || f.events[0].Kind != EventLoginBlocked || f.events[0].Task != "h-1" || !strings.Contains(f.events[0].Summary, "t-1, t-2") {
		t.Fatalf("events = %+v", f.events)
	}
	if r := f.records(loginBlocked); len(r) != 1 {
		t.Fatalf("blocked records = %+v", r)
	}
	f.find("h-1").Status = StatusClosed
	for range 5 {
		f.now = f.now.Add(time.Hour)
		f.pass(cfg)
	}
	if len(f.created) != 1 || len(f.events) != 1 {
		t.Fatalf("inside retry_hours: created %d helpers, %d events", len(f.created), len(f.events))
	}
	assertWaiting(t, f, "t-1", "t-2")
	f.now = f.now.Add(2 * time.Hour)
	f.pass(cfg)
	if len(f.created) != 2 {
		t.Fatalf("after retry_hours: created %d helpers", len(f.created))
	}
}

func TestLoginClosedHelperWithFailingVerifyBlocks(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 5)
	cfg.Login.RetryHours = intP(2)
	f.tasks = []Task{waitingTask("t-1", loginRun)}
	f.pass(cfg)
	f.find("h-1").Status = StatusClosed
	f.now = f.now.Add(time.Minute)
	f.pass(cfg)
	assertWaiting(t, f, "t-1")
	if len(f.events) != 1 || !strings.Contains(f.events[0].Summary, "closed but verify still fails") {
		t.Fatalf("events = %+v", f.events)
	}
	f.now = f.now.Add(time.Hour)
	f.pass(cfg)
	if len(f.created) != 1 {
		t.Fatalf("created %d helpers inside retry_hours", len(f.created))
	}
	f.now = f.now.Add(time.Hour)
	f.pass(cfg)
	if len(f.created) != 2 {
		t.Fatalf("global retry_hours not honoured: created %d helpers", len(f.created))
	}
}

func TestLoginDispatchRefusedBlocks(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 5)
	f.dispErr = fmt.Errorf("%w: dispatch above level", errNotAutonomous)
	f.tasks = []Task{waitingTask("t-1", loginRun)}
	f.pass(cfg)
	f.pass(cfg)
	assertWaiting(t, f, "t-1")
	if len(f.created) != 1 || len(f.events) != 1 || !strings.Contains(f.events[0].Summary, "dial refused") {
		t.Fatalf("created %d, events %+v", len(f.created), f.events)
	}
}

func TestLoginDialRefusals(t *testing.T) {
	cases := []struct {
		name string
		set  func(*fakeLogins, *Config)
		want string
	}{
		{"default class 5 above level", func(f *fakeLogins, c *Config) { c.Autonomy.Level = 4 }, "above t-1's level 4"},
		{"global class above level", func(f *fakeLogins, c *Config) { c.Login.Class = intP(7); c.Autonomy.Level = 6 }, "(class 7)"},
		{"autonomy off", func(f *fakeLogins, c *Config) { f.stopped = true }, "autonomy is off"},
		{"autonomy disabled", func(f *fakeLogins, c *Config) { off := false; c.Autonomy.Enabled = &off }, "autonomy is off"},
		{"breaker", func(f *fakeLogins, c *Config) {
			f.autoState.Breakers = map[string]autonomyBreaker{"t-1": {At: loginT0, Reason: "three failed checks"}}
		}, "circuit breaker"},
		{"low class still refused when off", func(f *fakeLogins, c *Config) { c.Login.Class = intP(1); f.stopped = true }, "autonomy is off"},
		{"low class still refused by breaker", func(f *fakeLogins, c *Config) {
			c.Login.Class = intP(1)
			f.autoState.Breakers = map[string]autonomyBreaker{"t-1": {At: loginT0, Reason: "tripped"}}
		}, "circuit breaker"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, signed := range []bool{true, false} {
				f := newFakeLogins(t)
				cfg := loginConfig(t, 7)
				tc.set(f, &cfg)
				f.signedIn = signed
				f.tasks = []Task{waitingTask("t-1", loginRun)}
				f.pass(cfg)
				f.pass(cfg)
				assertWaiting(t, f, "t-1")
				if len(f.created) != 0 || f.verifies != 0 || len(f.events) != 0 {
					t.Fatalf("refused step did work: created %v verifies %d events %v", f.created, f.verifies, f.events)
				}
				if r := f.records(loginDenied); len(r) != 1 || !strings.Contains(r[0].Text, tc.want) {
					t.Fatalf("denied records = %+v, want one containing %q", r, tc.want)
				}
			}
		})
	}
}

func TestLoginHelperDescriptionRules(t *testing.T) {
	type setting struct{ global, entry *string }
	modes := []struct {
		name string
		mode setting
		want string
	}{
		{"default auto", setting{}, "auto"},
		{"global passkey", setting{global: strP("passkey")}, "passkey"},
		{"global never", setting{global: strP("never")}, "never"},
		{"entry passkey", setting{entry: strP("passkey")}, "passkey"},
		{"entry never overrides global auto", setting{global: strP("auto"), entry: strP("never")}, "never"},
		{"entry auto overrides global never", setting{global: strP("never"), entry: strP("auto")}, "auto"},
	}
	vaults := []struct {
		name string
		v    setting
		want string
	}{
		{"no vault", setting{}, ""},
		{"global vault", setting{global: strP("agents")}, "agents"},
		{"entry vault overrides global", setting{global: strP("personal"), entry: strP("agents")}, "agents"},
	}
	hostsCases := []struct {
		name          string
		global, entry []string
		want          []string
	}{
		{"no hosts", nil, nil, nil},
		{"global hosts", []string{"*.awsapps.com"}, nil, []string{"*.awsapps.com"}},
		{"entry hosts override", []string{"*.awsapps.com"}, []string{"device.sso.us-east-1.amazonaws.com"}, []string{"device.sso.us-east-1.amazonaws.com"}},
	}
	for _, withBrowser := range []bool{false, true} {
		for _, m := range modes {
			for _, v := range vaults {
				for _, hc := range hostsCases {
					t.Run(fmt.Sprintf("browser=%v/%s/%s/%s", withBrowser, m.name, v.name, hc.name), func(t *testing.T) {
						cfg := loginConfig(t, 5, LoginConfig{Name: "aws-viewer", Run: loginRun, Passkey: m.mode.entry, Vault: v.v.entry, Hosts: hc.entry})
						cfg.Login.Passkey, cfg.Login.Vault, cfg.Login.Hosts = m.mode.global, v.v.global, hc.global
						if withBrowser {
							cfg.Login.Browser = []string{"omarchy", "agent", "browser"}
						}
						r, ok, why := cfg.resolveLogin(loginRun)
						if !ok || r.Mode != m.want || r.Vault != v.want {
							t.Fatalf("resolve = %+v %v %q", r, ok, why)
						}
						d := loginHelperDescription(cfg, r, []string{"t-1"})
						must := append([]string{
							"Run exactly:\n\n    " + loginRun,
							"- Open only the URL the login command prints, and follow only the sign-in flow it leads to. Never type a URL or follow a link out of that flow.\n",
							"- Approve only the device or consent request for this command.\n",
							loginModeRules[m.want],
							"Mode: " + loginModeText(m.want, v.want) + ".",
							"--class 5",
							"`aws sts get-caller-identity --profile viewer` exits 0",
						}, loginEveryModeRules...)
						var mustNot []string
						for mode, rule := range loginModeRules {
							if mode != m.want {
								mustNot = append(mustNot, rule)
							}
						}
						if hc.want != nil {
							must = append(must, "If the flow leaves these hosts, stop at `needs_me`: "+strings.Join(hc.want, ", ")+".")
							if hc.entry != nil {
								mustNot = append(mustNot, hc.global...)
							}
						} else {
							mustNot = append(mustNot, "leaves these hosts")
						}
						if v.want != "" {
							must = append(must, fmt.Sprintf("only when the extension shows it comes from the vault %q; if it offers one from anywhere else, stop at `needs_me`", v.want))
							if v.v.entry != nil && v.v.global != nil {
								mustNot = append(mustNot, *v.v.global)
							}
						} else {
							mustNot = append(mustNot, "comes from the vault")
						}
						if withBrowser {
							must = append(must, "Drive the browser only through `omarchy agent browser` (read `omarchy agent browser --help`")
							mustNot = append(mustNot, "role's own browser tools")
						} else {
							must = append(must, "Use your role's own browser tools")
							mustNot = append(mustNot, "omarchy")
						}
						for _, s := range must {
							if !strings.Contains(d, s) {
								t.Errorf("description lacks %q:\n%s", s, d)
							}
						}
						for _, s := range mustNot {
							if strings.Contains(d, s) {
								t.Errorf("description has %q:\n%s", s, d)
							}
						}
						for _, s := range []string{"Never read, copy or type a password, a one-time code or a recovery code yourself", "Never solve a CAPTCHA", "never change an account setting", "re-enter a master password or PIN", "Never enrol, create, export or delete a credential"} {
							if strings.Count(d, s) != 1 {
								t.Errorf("rule %q appears %d times:\n%s", s, strings.Count(d, s), d)
							}
						}
					})
				}
			}
		}
	}
}

func TestLoginModeRecordedOnStart(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 5)
	cfg.Login.Passkey, cfg.Login.Vault = strP("passkey"), strP("agents")
	cfg.Login.Browser = []string{"omarchy", "agent", "browser"}
	f.tasks = []Task{waitingTask("t-1", loginRun)}
	f.pass(cfg)
	if r := f.records(loginStarted); len(r) != 1 || !strings.Contains(r[0].Text, `password manager passkey, vault "agents"`) {
		t.Fatalf("started records = %+v", r)
	}
	d := f.created[0].Description
	if !strings.Contains(d, "omarchy agent browser") || !strings.Contains(d, loginModeRules[loginModePasskey]) || !strings.Contains(d, `Mode: password manager passkey, vault "agents".`) {
		t.Fatalf("description:\n%s", d)
	}
}

func TestLoginTickHookRunsEveryMinute(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 5)
	loginTickerEnv = func(Ticker) LoginEnv { return f.env() }
	loginLast.Store(0)
	t.Cleanup(func() {
		loginTickerEnv = func(t Ticker) LoginEnv { return liveLoginEnv(t.cfg, t.herdr) }
		loginLast.Store(0)
	})
	f.signedIn = true
	tick := func(at time.Time) {
		t.Helper()
		f.now = at
		if err := loginTickHook(Ticker{cfg: cfg}, tickPass{Now: at, AllTasks: slices.Clone(f.tasks)}); err != nil {
			t.Fatal(err)
		}
	}
	f.tasks = []Task{waitingTask("t-1", loginRun)}
	tick(loginT0)
	f.tasks = append(f.tasks, waitingTask("t-2", loginRun))
	tick(loginT0.Add(10 * time.Second))
	if b := f.find("t-2"); b.Status != StatusNeedsMe {
		t.Fatal("a tick inside the interval ran a pass")
	}
	tick(loginT0.Add(time.Minute))
	assertReleased(t, f, loginRun, "already signed in (verified)", "t-1", "t-2")
}

func TestLoginCommands(t *testing.T) {
	f := newFakeLogins(t)
	off := false
	cfg := loginConfig(t, 5, LoginConfig{Name: "aws-viewer", Run: loginRun, Vault: strP("agents")}, LoginConfig{Name: "keep-gh", Run: "gh auth login", Enabled: &off})
	cfg.Login.Passkey = strP("never")
	var out bytes.Buffer
	if err := loginCmd(cfg, f.env(), []string{"list", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var l LoginList
	if err := json.Unmarshal(out.Bytes(), &l); err != nil || !l.Enabled || l.Defaults.Class != 5 || l.Defaults.Mode != "never" || len(l.Recognizers) != len(loginRecognizers) || len(l.Entries) != 2 || l.Entries[0].Overrides != "aws-sso" || l.Entries[1].Enabled {
		t.Fatalf("list = %s (err %v)", out.String(), err)
	}
	out.Reset()
	if err := loginCmd(cfg, f.env(), nil, &out); err != nil || !strings.Contains(out.String(), "logins: on") || !strings.Contains(out.String(), "gcloud-adc") || !strings.Contains(out.String(), "stays with the operator") {
		t.Fatalf("list text = %q (err %v)", out.String(), err)
	}
	out.Reset()
	if err := loginCmd(cfg, f.env(), []string{"check", "aws-viewer"}, &out); err == nil || !strings.Contains(out.String(), "not signed in") || !strings.Contains(out.String(), "role's own browser tools") || !strings.Contains(out.String(), `password manager never, vault "agents"`) {
		t.Fatalf("check while signed out = %q (err %v)", out.String(), err)
	}
	cfg.Login.Browser = []string{"omarchy", "agent", "browser"}
	f.signedIn = true
	out.Reset()
	if err := loginCmd(cfg, f.env(), []string{"check", "az", "login", "--use-device-code"}, &out); err != nil || !strings.Contains(out.String(), "a login (built-in az)") ||
		!strings.Contains(out.String(), "browser: omarchy agent browser") || !strings.Contains(out.String(), "az account show: signed in") {
		t.Fatalf("check = %q (err %v)", out.String(), err)
	}
	out.Reset()
	if err := loginCmd(cfg, f.env(), []string{"check", "gh auth login"}, &out); err != nil || !strings.Contains(out.String(), "enabled = false") {
		t.Fatalf("check disabled = %q (err %v)", out.String(), err)
	}
	out.Reset()
	if err := loginCmd(cfg, f.env(), []string{"check", "gcloud auth login"}, &out); err != nil || !strings.Contains(out.String(), "never assumed signed in") {
		t.Fatalf("check no verify = %q (err %v)", out.String(), err)
	}
	out.Reset()
	if err := loginCmd(cfg, f.env(), []string{"check", "aws sso login --region x", "--json"}, &out); err != nil {
		t.Fatal(err)
	}
	var c LoginCheck
	if err := json.Unmarshal(out.Bytes(), &c); err != nil || c.Login || !strings.Contains(c.Why, "not on its list") {
		t.Fatalf("check near miss = %s (err %v)", out.String(), err)
	}
	cfg.Login.Enabled = false
	out.Reset()
	if err := loginCmd(cfg, f.env(), []string{"check", "az login"}, &out); err != nil || !strings.Contains(out.String(), "but [login] enabled = false") {
		t.Fatalf("check off = %q (err %v)", out.String(), err)
	}
	if _, err := os.Stat(loginStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("commands wrote state (err %v)", err)
	}
}

func TestLoginGuidesMentionHelperOnlyWhenOn(t *testing.T) {
	cfg := loginConfig(t, 5)
	for name, g := range map[string]string{"coordinator": coordinatorGuide(cfg), "desk": deskGuide(cfg)} {
		if !strings.Contains(g, "a `RUN:` that is a recognised login") || !strings.Contains(g, "Every other `RUN:` stays the operator's.") {
			t.Errorf("%s guide lacks the login sentence", name)
		}
	}
	if strings.Contains(deskGuide(defaultConfig()), "recognised login") {
		t.Error("desk guide mentions logins with the switch off")
	}
}

func TestLoginRunVerifyNoShell(t *testing.T) {
	if err := runLoginVerify([]string{"true"}); err != nil {
		t.Fatalf("true: %v", err)
	}
	if err := runLoginVerify([]string{"false"}); err == nil {
		t.Fatal("false passed")
	}
	if err := runLoginVerify([]string{"true && false"}); err == nil {
		t.Fatal("argv was run through a shell")
	}
}

func TestLoginCorruptStateFailsClosed(t *testing.T) {
	f := newFakeLogins(t)
	cfg := loginConfig(t, 5)
	f.signedIn = true
	f.tasks = []Task{waitingTask("t-1", loginRun)}
	if err := os.WriteFile(loginStatePath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runLoginPass(cfg, f.env(), f.tasks); err == nil {
		t.Fatal("pass ran over a corrupt logins.json")
	}
	assertWaiting(t, f, "t-1")
}
