package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

func TestSplitCommand(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"show backend-1", []string{"show", "backend-1"}},
		{"  note  x 'two words' ", []string{"note", "x", "two words"}},
		{`'it'\''s' ''`, []string{"it's", ""}},
		{`"a \"b\" \\ \$c" d\ e`, []string{`a "b" \ $c`, "d e"}},
		{"'line one\nline two'", []string{"line one\nline two"}},
		{`'$(rm -rf ~); ` + "`x`" + ` | & > <'`, []string{"$(rm -rf ~); `x` | & > <"}},
		{"", nil},
	} {
		got, err := splitCommand(tc.in)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("splitCommand(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{
		"show x; dolt push", "show $(id)", "show `id`", "show x | sh", "show x > f",
		`"$HOME"`, "'open", `"open`, `trailing\`, "show *", "show ~/x",
	} {
		if got, err := splitCommand(in); err == nil {
			t.Errorf("splitCommand(%q) = %q, want an error", in, got)
		}
	}
}

func TestPlanBDAllowsWorkerCommands(t *testing.T) {
	for _, tc := range []struct {
		words     []string
		wantArgv  []string
		wantActor string
	}{
		{[]string{"show", "b-1"}, []string{"--actor", "server", "show", "b-1"}, "server"},
		{[]string{"bd", "--actor", "claude", "--json", "note", "b-1", "done"}, []string{"--actor", "claude", "--json", "note", "b-1", "done"}, "claude"},
		{[]string{"--actor=codex", "-q", "update", "b-1", "--claim"}, []string{"--actor", "codex", "-q", "update", "b-1", "--claim"}, "codex"},
		{[]string{"--actor", "a", "--actor", "b", "prime"}, []string{"--actor", "b", "prime"}, "b"},
		// After "--" a word is an argument, not a flag.
		{[]string{"note", "b-1", "--", "--db", "-C"}, []string{"--actor", "server", "note", "b-1", "--", "--db", "-C"}, "server"},
		{[]string{"create", "t", "--body-file", "-"}, []string{"--actor", "server", "create", "t", "--body-file", "-"}, "server"},
	} {
		req, err := planBD("server", tc.words)
		if err != nil {
			t.Errorf("planBD(%q) = %v", tc.words, err)
			continue
		}
		if !slices.Equal(req.Argv, tc.wantArgv) || req.Actor != tc.wantActor {
			t.Errorf("planBD(%q) = %q as %q; want %q as %q", tc.words, req.Argv, req.Actor, tc.wantArgv, tc.wantActor)
		}
	}
}

func TestPlanBDRefuses(t *testing.T) {
	for _, words := range [][]string{
		nil,
		{"--json"},
		{"--actor"},
		{"close", "b-1", "--reason", "done"},
		{"--json", "close", "b-1", "--reason", "done"},
		{"--actor", "worker", "close", "b-1", "--reason", "done"},
		{"dolt", "push"},
		{"sync"},
		{"init"},
		{"sql", "drop table issues"},
		{"config", "set", "x", "y"},
		{"delete", "b-1"},
		{"flatten"},
		{"gc"},
		{"edit", "b-1"},
		{"--db", "/tmp/x", "show", "b-1"},
		{"-C", "/tmp", "show", "b-1"},
		{"show", "b-1", "--db", "/tmp/x"},
		{"show", "b-1", "--db=/tmp/x"},
		{"show", "b-1", "--database", "other"},
		{"show", "b-1", "--directory=/tmp"},
		{"show", "b-1", "-qC/tmp"},
		{"list", "--global"},
		{"update", "b-1", "--dolt-auto-commit", "off"},
		{"list", "--mem-profile", "/home/me/.bashrc"},
		{"note", "b-1", "x", "--actor", "someone"},
	} {
		if req, err := planBD("server", words); err == nil {
			t.Errorf("planBD(%q) = %q, want a refusal", words, req.Argv)
		}
	}
}

func TestBDProxyEnvPinsBeads(t *testing.T) {
	env := bdProxyEnv([]string{"PATH=/bin", "BEADS_DIR=/elsewhere", "BEADS_DB=/x.db", "HOME=/h"}, "/repo/.beads", "claude")
	want := []string{"PATH=/bin", "HOME=/h", "BEADS_DIR=/repo/.beads", "BEADS_ACTOR=claude"}
	if !slices.Equal(env, want) {
		t.Errorf("bdProxyEnv = %q, want %q", env, want)
	}
}

// TestBDProxyHelper is the forced command in bd-proxy round-trip tests:
// the test binary re-run as quartermaster.
func TestBDProxyHelper(t *testing.T) {
	if os.Getenv("QM_BDPROXY_HELPER") != "1" {
		t.Skip("helper process")
	}
	// TestMain scrubbed the real names; the round trip passes its own.
	t.Setenv("QUARTERMASTER_CONFIG_DIR", os.Getenv("QM_TEST_CONFIG_DIR"))
	t.Setenv("QUARTERMASTER_STATE_DIR", os.Getenv("QM_TEST_STATE_DIR"))
	if v := os.Getenv("QM_TEST_BEADS_DIR"); v != "" {
		t.Setenv("BEADS_DIR", v)
	}
	if v := os.Getenv("QM_TEST_STORE"); v != "" {
		t.Setenv(storeBackendEnv, v)
	}
	err := run(strings.Fields(os.Getenv("QM_BDPROXY_ARGS")))
	if err == nil {
		os.Exit(0)
	}
	os.Stderr.WriteString("proxy: " + err.Error() + "\n")
	os.Exit(3)
}

// TestBDShimThroughProxy runs scripts/bd-shim with a fake ssh that hands the
// joined command to bd-proxy as sshd would, and a fake bd that prints what it
// got: arguments, environment and stdin survive the trip unchanged.
func TestBDShimThroughProxy(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	shim, err := filepath.Abs("scripts/bd-shim")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	stateDir := filepath.Join(dir, "state")
	for _, d := range []string{cfgDir, stateDir, filepath.Join(dir, "bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(cfgDir, "config.toml"), "repo = \"/repo\"\nbeads_dir = \"/repo/.beads\"\n", 0o644)
	key := filepath.Join(dir, "beads-key")
	writeFile(t, key, "not a key\n", 0o600)
	fakeBD := filepath.Join(dir, "fake-bd")
	writeFile(t, fakeBD, `#!/bin/sh
for a in "$@"; do printf '[%s]' "$a"; done
printf '\nBEADS_DIR=%s BEADS_ACTOR=%s\n' "$BEADS_DIR" "$BEADS_ACTOR"
cat
exit 7
`, 0o755)
	// The fake ssh skips its options up to "--", checks the destination, and
	// joins the rest with spaces into SSH_ORIGINAL_COMMAND, as ssh and sshd do.
	writeFile(t, filepath.Join(dir, "bin", "ssh"), `#!/bin/sh
while [ "$1" != "--" ]; do shift; done
shift
[ "$1" = "desktop.example" ] || { echo "ssh: wrong target $1" >&2; exit 255; }
shift
SSH_ORIGINAL_COMMAND="$*" exec "$QM_TEST_BIN" -test.run='^TestBDProxyHelper$'
`, 0o755)

	shimRun := func(actor string, stdin string, args ...string) (string, string, int) {
		cmd := exec.Command("bash", append([]string{shim}, args...)...)
		cmd.Env = append(os.Environ(),
			"PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"),
			"QM_TEST_BIN="+os.Args[0],
			"QM_BDPROXY_HELPER=1",
			"QM_BDPROXY_ARGS=bd-proxy --host server --bd "+fakeBD,
			"QM_TEST_CONFIG_DIR="+cfgDir,
			"QM_TEST_STATE_DIR="+stateDir,
			"QM_BEADS_TARGET=desktop.example",
			"QM_BEADS_KEY="+key,
			"BEADS_ACTOR="+actor,
			"BEADS_DIR=/wrong",
		)
		cmd.Stdin = strings.NewReader(stdin)
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return out.String(), errb.String(), code
	}

	note := "it's done:\n$(rm -rf ~); `id` | tee > x & \"quoted\" \\ *"
	out, errOut, code := shimRun("claude", "body from stdin\n", "note", "b-1", note, "")
	want := "[--actor][claude][note][b-1][" + note + "][]\nBEADS_DIR=/repo/.beads BEADS_ACTOR=claude\nbody from stdin\n"
	if out != want || code != 7 {
		t.Errorf("shim note = %q (exit %d, stderr %q)\nwant %q (exit 7)", out, code, errOut, want)
	}

	// Without BEADS_ACTOR the host name is the actor.
	out, _, _ = shimRun("", "", "show", "b-1")
	if !strings.HasPrefix(out, "[--actor][server][show][b-1]\n") || !strings.Contains(out, "BEADS_ACTOR=server") {
		t.Errorf("shim without actor = %q, want the host as actor", out)
	}

	out, errOut, code = shimRun("claude", "", "dolt", "push")
	if out != "" || code != 3 || !strings.Contains(errOut, "bd dolt is not allowed") {
		t.Errorf("shim dolt push = %q (exit %d, stderr %q), want a refusal", out, code, errOut)
	}

	log, err := os.ReadFile(filepath.Join(stateDir, "bd-proxy.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{`host=server actor="claude" cmd="note" allowed`, `host=server actor="server" cmd="show" allowed`, `host=server actor="claude" cmd="dolt" denied: bd dolt is not allowed`} {
		if !strings.Contains(string(log), line) {
			t.Errorf("bd-proxy.log lacks %q:\n%s", line, log)
		}
	}
	if strings.Contains(string(log), "rm -rf") {
		t.Errorf("bd-proxy.log records arguments:\n%s", log)
	}
}

func TestBDProxyRejectsBadHost(t *testing.T) {
	for _, host := range []string{"", "Server", "a b", "../x", "-x"} {
		if err := bdProxy(Config{BeadsDir: "/b"}, []string{"--host", host}); err == nil || !strings.Contains(err.Error(), "not a host name") {
			t.Errorf("bdProxy(--host %q) = %v, want a host-name error", host, err)
		}
	}
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestV2AuthC_BdProxyDropsCloseUnconditionally(t *testing.T) {
	if slices.Contains(bdProxyCommands, "close") {
		t.Fatalf("bdProxyCommands must unconditionally exclude \"close\"")
	}
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"plain_close", []string{"close", "work-0142"}},
		{"close_with_reason", []string{"close", "work-0142", "--reason", "done"}},
		{"close_with_actor", []string{"--actor", "human", "close", "work-0142", "--reason", "done"}},
		{"close_force", []string{"close", "--force", "work-0142"}},
		{"bd_prefixed_close", []string{"bd", "close", "work-0142", "--reason", "done"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := planBD("worker-host", tc.argv); err == nil {
				t.Fatalf("planBD(%q) succeeded, want unconditional refusal for close", tc.argv)
			}
		})
	}
	// Non-close allowed commands remain functional.
	req, err := planBD("worker-host", []string{"show", "work-0142"})
	if err != nil || req.Command != "show" || !slices.Equal(req.Argv, []string{"--actor", "worker-host", "show", "work-0142"}) {
		t.Fatalf("show unexpectedly blocked: req=%+v err=%v", req, err)
	}
}

func TestBDProxyPostgresRoutesToCompatNeverLegacy(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

	fs := newFakeTaskStore()
	cfg := Config{
		BeadsDir: "/frozen/legacy/.beads",
		Store:    StoreConfig{Backend: storeBackendPG},
	}

	var openCalls []string
	runProxy := func(t *testing.T, runCfg Config, extraEnv map[string]string, proxyArgs []string, sshCmd string) (string, error) {
		t.Helper()
		var out, errBuf bytes.Buffer
		envMap := map[string]string{
			"SSH_ORIGINAL_COMMAND": sshCmd,
			"BEADS_DIR":            "/frozen/legacy/.beads",
			"BEADS_DB":             "/frozen/legacy/beads.db",
			"BEADS_ACTOR":          "ambient-wrong-actor",
			"HOME":                 "/home/test-user",
		}
		for k, v := range extraEnv {
			envMap[k] = v
		}
		rt := bdProxyRuntime{
			getenv: func(k string) string { return envMap[k] },
			stdout: &out,
			stderr: &errBuf,
			execBD: func(host, bdPath, beadsDir string, req bdRequest) error {
				t.Fatalf("legacy execBD called under postgres: host=%q bdPath=%q beadsDir=%q argv=%q", host, bdPath, beadsDir, req.Argv)
				return nil
			},
			openTask: func(_ context.Context, openCfg Config, getenv func(string) string, backend, actor string) (store.TaskStore, func(), error) {
				if backend != storeBackendPG {
					t.Errorf("openTask backend = %q, want %q", backend, storeBackendPG)
				}
				if openCfg.BeadsDir != "" {
					t.Errorf("openTask saw non-empty BeadsDir = %q", openCfg.BeadsDir)
				}
				if got := getenv("BEADS_DIR"); got != "" {
					t.Errorf("openTask getenv(BEADS_DIR) = %q, want empty", got)
				}
				if got := getenv("BEADS_DB"); got != "" {
					t.Errorf("openTask getenv(BEADS_DB) = %q, want empty", got)
				}
				if got := getenv("HOME"); got != "/home/test-user" {
					t.Errorf("openTask getenv(HOME) = %q, want /home/test-user", got)
				}
				openCalls = append(openCalls, backend+":"+actor)
				return fs, func() {}, nil
			},
		}
		err := bdProxyWith(runCfg, proxyArgs, rt)
		return out.String(), err
	}

	// Even with an explicit legacy --bd path, postgres mode routes to bd-compat.
	out, err := runProxy(t, cfg, nil, []string{"--host", "server", "--bd", "/trap/legacy/bd"},
		`'--actor' 'worker-a' 'create' 'PG proxied task' '--json'`)
	if err != nil {
		t.Fatalf("bd-proxy create under postgres: %v", err)
	}
	var created Bead
	if err := json.Unmarshal([]byte(out), &created); err != nil || created.ID == "" || created.Title != "PG proxied task" {
		t.Fatalf("bd-proxy create --json = %q, err=%v", out, err)
	}

	// Omitting --actor attributes to the host name, not ambient BEADS_ACTOR or OS user.
	out, err = runProxy(t, cfg, nil, []string{"--host", "server"},
		fmt.Sprintf(`'note' '%s' 'hello from host'`, created.ID))
	if err != nil {
		t.Fatalf("bd-proxy note under postgres: %v", err)
	}
	if !strings.Contains(out, created.ID) {
		t.Fatalf("bd-proxy note output = %q, want task ID %s", out, created.ID)
	}

	// Whitespace-only --actor also falls back to the host name.
	if _, err := runProxy(t, cfg, nil, []string{"--host", "server"},
		fmt.Sprintf(`'--actor' '   ' 'show' '%s' '--json'`, created.ID)); err != nil {
		t.Fatalf("bd-proxy show with blank actor: %v", err)
	}

	// Works when BeadsDir is empty (no legacy .beads configured).
	noBeadsCfg := Config{Store: StoreConfig{Backend: storeBackendPG}}
	out, err = runProxy(t, noBeadsCfg, nil, []string{"--host", "server"},
		fmt.Sprintf(`'--json' 'show' '%s'`, created.ID))
	if err != nil {
		t.Fatalf("bd-proxy show without BeadsDir: %v", err)
	}
	var shown []Bead
	if err := json.Unmarshal([]byte(out), &shown); err != nil || len(shown) != 1 || shown[0].ID != created.ID {
		t.Fatalf("bd-proxy show --json = %q, err=%v", out, err)
	}
	if !strings.Contains(shown[0].Notes, "hello from host") {
		t.Fatalf("note missing from task: %+v", shown[0])
	}

	// QUARTERMASTER_STORE=postgres overrides [store] backend = "legacy".
	legacyCfg := Config{BeadsDir: "/frozen/legacy/.beads", Store: StoreConfig{Backend: storeBackendLegacy}}
	if _, err := runProxy(t, legacyCfg, map[string]string{storeBackendEnv: storeBackendPG},
		[]string{"--host", "server", "--bd", "/trap/legacy/bd"},
		fmt.Sprintf(`'show' '%s'`, created.ID)); err != nil {
		t.Fatalf("bd-proxy with QUARTERMASTER_STORE=postgres: %v", err)
	}

	// Verify actors recorded across openTask calls.
	wantOpens := []string{"postgres:worker-a", "postgres:server", "postgres:server", "postgres:server", "postgres:server"}
	if !slices.Equal(openCalls, wantOpens) {
		t.Fatalf("openTask calls = %q, want %q", openCalls, wantOpens)
	}

	// Refusals: close and denied commands never open the store or exec legacy bd.
	opensBefore := len(openCalls)
	for _, cmd := range []string{
		fmt.Sprintf(`'close' '%s' '--reason' 'done'`, created.ID),
		`'dolt' 'push'`,
		fmt.Sprintf(`'show' '%s' '--db' '/tmp/other'`, created.ID),
	} {
		if _, err := runProxy(t, cfg, nil, []string{"--host", "server"}, cmd); err == nil {
			t.Errorf("bd-proxy(%s) succeeded, want refusal", cmd)
		}
	}
	if len(openCalls) != opensBefore {
		t.Fatalf("refused commands opened store: %q", openCalls[opensBefore:])
	}

	// update --status closed is refused with ErrCloseRequiresAuthority and leaves task open.
	if _, err := runProxy(t, cfg, nil, []string{"--host", "server"},
		fmt.Sprintf(`'update' '%s' '--status' 'closed'`, created.ID)); !errors.Is(err, store.ErrCloseRequiresAuthority) {
		t.Fatalf("update --status closed err = %v, want ErrCloseRequiresAuthority", err)
	}
	if fs.tasks[created.ID].Status != store.StatusOpen {
		t.Fatalf("task status changed to %q after refused close", fs.tasks[created.ID].Status)
	}

	// Subcommands allowed in legacy bd-proxy but unsupported in bd-compat fail cleanly without legacy exec.
	if _, err := runProxy(t, cfg, nil, []string{"--host", "server"}, `'ping'`); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("bd-proxy ping under postgres = %v, want unsupported error", err)
	}

	// Invalid QUARTERMASTER_STORE fails closed before opening store or exec'ing legacy bd.
	opensBefore = len(openCalls)
	if _, err := runProxy(t, cfg, map[string]string{storeBackendEnv: "bogus"},
		[]string{"--host", "server"}, fmt.Sprintf(`'show' '%s'`, created.ID)); err == nil || !strings.Contains(err.Error(), storeBackendEnv) {
		t.Fatalf("invalid %s err = %v, want backend error", storeBackendEnv, err)
	}
	if len(openCalls) != opensBefore {
		t.Fatalf("invalid backend opened store: %q", openCalls[opensBefore:])
	}

	// Defense-in-depth: bdProxyCompatEnv's RealBD and Replace always fail closed.
	compatEnv := bdProxyCompatEnv("server", cfg, bdProxyRuntime{}, "worker-a")
	if _, err := compatEnv.RealBD(); err == nil {
		t.Fatalf("bdProxyCompatEnv.RealBD succeeded, want error")
	}
	if err := compatEnv.Replace("/bin/true", []string{"bd"}); err == nil {
		t.Fatalf("bdProxyCompatEnv.Replace succeeded, want error")
	}

	// bd-proxy.log records allowed and denied entries without logging note arguments.
	logBytes, err := os.ReadFile(filepath.Join(stateDir, "bd-proxy.log"))
	if err != nil {
		t.Fatalf("read bd-proxy.log: %v", err)
	}
	logStr := string(logBytes)
	for _, want := range []string{
		`host=server actor="worker-a" cmd="create" allowed`,
		`host=server actor="server" cmd="note" allowed`,
		`host=server actor="" cmd="close" denied: bd close is not allowed`,
	} {
		if !strings.Contains(logStr, want) {
			t.Errorf("bd-proxy.log missing %q:\n%s", want, logStr)
		}
	}
	if strings.Contains(logStr, "hello from host") {
		t.Errorf("bd-proxy.log leaked note argument:\n%s", logStr)
	}
}

func TestBDProxyLegacyUnchanged(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	// Missing beads_dir is still refused under legacy.
	if err := bdProxyWith(Config{}, []string{"--host", "server"}, bdProxyRuntime{
		getenv: func(k string) string { return "" },
		execBD: func(string, string, string, bdRequest) error {
			t.Fatal("execBD must not run without beads_dir")
			return nil
		},
	}); err == nil || !strings.Contains(err.Error(), "no beads_dir configured") {
		t.Fatalf("legacy without beads_dir = %v, want no beads_dir configured", err)
	}

	// Default, explicit legacy, and QUARTERMASTER_STORE=legacy rollback all invoke execBD.
	for _, tc := range []struct {
		name  string
		cfg   Config
		store string
	}{
		{"default", Config{BeadsDir: "/repo/.beads"}, ""},
		{"explicit_legacy", Config{BeadsDir: "/repo/.beads", Store: StoreConfig{Backend: storeBackendLegacy}}, ""},
		{"env_rollback", Config{BeadsDir: "/repo/.beads", Store: StoreConfig{Backend: storeBackendPG}}, storeBackendLegacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var called bool
			err := bdProxyWith(tc.cfg, []string{"--host", "server", "--bd", "/custom/bd"}, bdProxyRuntime{
				getenv: func(k string) string {
					switch k {
					case "SSH_ORIGINAL_COMMAND":
						return `'--actor' 'worker-a' 'show' 't-1'`
					case storeBackendEnv:
						return tc.store
					default:
						return ""
					}
				},
				execBD: func(host, bdPath, beadsDir string, req bdRequest) error {
					called = true
					if host != "server" || bdPath != "/custom/bd" || beadsDir != "/repo/.beads" {
						t.Errorf("execBD(%q, %q, %q)", host, bdPath, beadsDir)
					}
					wantArgv := []string{"--actor", "worker-a", "show", "t-1"}
					if !slices.Equal(req.Argv, wantArgv) {
						t.Errorf("req.Argv = %q, want %q", req.Argv, wantArgv)
					}
					return nil
				},
				openTask: func(context.Context, Config, func(string) string, string, string) (store.TaskStore, func(), error) {
					t.Fatal("openTask must not be called under legacy")
					return nil, nil, nil
				},
			})
			if err != nil {
				t.Fatalf("bdProxyWith(%s): %v", tc.name, err)
			}
			if !called {
				t.Fatalf("bdProxyWith(%s) did not call execBD", tc.name)
			}
		})
	}
}

// TestBDProxyPostgresSubprocessNeverExecsLegacyBD runs the full scripts/bd-shim
// -> ssh -> quartermaster bd-proxy subprocess path with [store] backend =
// "postgres" and a trap legacy bd binary on both PATH and --bd, proving legacy
// bd and BEADS_DIR are never reached even when Postgres is unavailable.
func TestBDProxyPostgresSubprocessNeverExecsLegacyBD(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	shim, err := filepath.Abs("scripts/bd-shim")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	stateDir := filepath.Join(dir, "state")
	binDir := filepath.Join(dir, "bin")
	frozenBeads := filepath.Join(dir, "frozen-beads")
	uninitStoreCfg := filepath.Join(dir, "pg-cfg-empty")
	for _, d := range []string{cfgDir, stateDir, binDir, frozenBeads, uninitStoreCfg} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	trapSentinel := filepath.Join(dir, "legacy-bd-was-executed")
	trapBD := filepath.Join(binDir, "bd")
	writeFile(t, trapBD, fmt.Sprintf("#!/bin/sh\necho TRAP > %s\nexit 99\n", shellQuote(trapSentinel)), 0o755)
	cfgBody := fmt.Sprintf("repo = %q\nbeads_dir = %q\n\n[store]\nbackend = \"postgres\"\nconfig_dir = %q\n",
		dir, frozenBeads, uninitStoreCfg)
	writeFile(t, filepath.Join(cfgDir, "config.toml"), cfgBody, 0o600)
	key := filepath.Join(dir, "beads-key")
	writeFile(t, key, "not a key\n", 0o600)
	writeFile(t, filepath.Join(binDir, "ssh"), `#!/bin/sh
while [ "$1" != "--" ]; do shift; done
shift
shift
SSH_ORIGINAL_COMMAND="$*" exec "$QM_TEST_BIN" -test.run='^TestBDProxyHelper$'
`, 0o755)

	for _, proxyArgs := range []string{
		"bd-proxy --host server",
		"bd-proxy --host server --bd " + trapBD,
	} {
		cmd := exec.Command("bash", shim, "show", "t-1")
		cmd.Env = append(os.Environ(),
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"QM_TEST_BIN="+os.Args[0],
			"QM_BDPROXY_HELPER=1",
			"QM_BDPROXY_ARGS="+proxyArgs,
			"QM_TEST_CONFIG_DIR="+cfgDir,
			"QM_TEST_STATE_DIR="+stateDir,
			"QM_TEST_BEADS_DIR="+frozenBeads,
			"QM_BEADS_TARGET=desktop.example",
			"QM_BEADS_KEY="+key,
			"BEADS_ACTOR=worker-a",
			"BEADS_DIR="+frozenBeads,
		)
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		runErr := cmd.Run()
		ee, ok := runErr.(*exec.ExitError)
		if !ok || ee.ExitCode() != 3 {
			t.Fatalf("proxyArgs=%q: exit err=%v stdout=%q stderr=%q, want exit 3", proxyArgs, runErr, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "no Postgres store") {
			t.Fatalf("proxyArgs=%q: stderr = %q, want Postgres store error", proxyArgs, errb.String())
		}
	}
	if _, err := os.Stat(trapSentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy trap bd was executed under postgres!")
	}
	entries, err := os.ReadDir(frozenBeads)
	if err != nil || len(entries) != 0 {
		t.Fatalf("frozen beads dir modified: entries=%v err=%v", entries, err)
	}
}

// TestBDProxyPostgresEndToEndNeverReachesLegacyBD runs the full scripts/bd-shim
// -> fake ssh -> quartermaster bd-proxy -> bd-compat path against an ephemeral
// local PostgreSQL cluster, proving tasks round-trip through Postgres as
// qm_worker while a trap legacy bd (on PATH and --bd) and frozen BEADS_DIR are
// never touched.
func TestBDProxyPostgresEndToEndNeverReachesLegacyBD(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	shim, err := filepath.Abs("scripts/bd-shim")
	if err != nil {
		t.Fatal(err)
	}

	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	adminDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir:              fx.paths.SocketDir,
		Port:                   fx.paths.Port,
		Database:               fx.paths.Database,
		ExpectedInstallationID: initRes.InstallationID,
		ExpectedPGData:         fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	if _, err := adminDB.Migrate(ctx); err != nil {
		adminDB.Close()
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-bdproxy-e2e"); err != nil {
		adminDB.Close()
		t.Fatalf("EnsureIdentity: %v", err)
	}
	adminDB.Close()

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	binDir := filepath.Join(fx.root, "bin")
	frozenBeads := filepath.Join(fx.root, "frozen-beads")
	for _, d := range []string{cfgDir, binDir, frozenBeads} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	trapSentinel := filepath.Join(fx.root, "legacy-bd-was-executed")
	trapBD := filepath.Join(binDir, "bd")
	writeFile(t, trapBD, fmt.Sprintf("#!/bin/sh\necho TRAP > %s\nexit 99\n", shellQuote(trapSentinel)), 0o755)
	key := filepath.Join(fx.root, "beads-key")
	writeFile(t, key, "not a key\n", 0o600)
	writeFile(t, filepath.Join(binDir, "ssh"), `#!/bin/sh
while [ "$1" != "--" ]; do shift; done
shift
[ "$1" = "desktop.example" ] || { echo "ssh: wrong target $1" >&2; exit 255; }
shift
SSH_ORIGINAL_COMMAND="$*" exec "$QM_TEST_BIN" -test.run='^TestBDProxyHelper$'
`, 0o755)

	cfgBody := fmt.Sprintf(`repo = %q
beads_dir = %q

[store]
backend = "postgres"
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
`, fx.root, frozenBeads, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir, fx.flags.socketDir, fx.flags.database, fx.flags.port)
	writeFile(t, filepath.Join(cfgDir, "config.toml"), cfgBody, 0o600)

	shimRun := func(proxyArgs, actor string, args ...string) (string, string, int) {
		t.Helper()
		cmd := exec.Command("bash", append([]string{shim}, args...)...)
		cmd.Env = append(os.Environ(),
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"QM_TEST_BIN="+os.Args[0],
			"QM_BDPROXY_HELPER=1",
			"QM_BDPROXY_ARGS="+proxyArgs,
			"QM_TEST_CONFIG_DIR="+cfgDir,
			"QM_TEST_STATE_DIR="+fx.stateDir,
			"QM_TEST_BEADS_DIR="+frozenBeads,
			"QM_BEADS_TARGET=desktop.example",
			"QM_BEADS_KEY="+key,
			"BEADS_ACTOR="+actor,
			"BEADS_DIR="+frozenBeads,
		)
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		runErr := cmd.Run()
		code := 0
		if ee, ok := runErr.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if runErr != nil {
			t.Fatal(runErr)
		}
		return out.String(), errb.String(), code
	}

	// Without --bd: creates a task directly in Postgres via bd-compat.
	out, errOut, code := shimRun("bd-proxy --host server", "worker-a", "create", "Proxied PG task", "--json")
	if code != 0 {
		t.Fatalf("create failed (exit %d): stdout=%q stderr=%q", code, out, errOut)
	}
	var created Bead
	if err := json.Unmarshal([]byte(out), &created); err != nil || created.ID == "" || created.Title != "Proxied PG task" {
		t.Fatalf("create --json = %q, err=%v", out, err)
	}

	// With explicit legacy --bd: still routes to Postgres bd-compat, never execs trapBD.
	out, errOut, code = shimRun("bd-proxy --host server --bd "+trapBD, "worker-a", "note", created.ID, "remote note body")
	if code != 0 {
		t.Fatalf("note failed (exit %d): stdout=%q stderr=%q", code, out, errOut)
	}

	// Empty BEADS_ACTOR falls back to host name and reads the persisted note back from Postgres.
	out, errOut, code = shimRun("bd-proxy --host server", "", "show", created.ID, "--json")
	if code != 0 {
		t.Fatalf("show failed (exit %d): stdout=%q stderr=%q", code, out, errOut)
	}
	var shown []Bead
	if err := json.Unmarshal([]byte(out), &shown); err != nil || len(shown) != 1 || shown[0].ID != created.ID {
		t.Fatalf("show --json = %q, err=%v", out, err)
	}
	if !strings.Contains(shown[0].Notes, "remote note body") {
		t.Fatalf("persisted note missing from show: %+v", shown[0])
	}

	// Close attempts are refused via both bd close and bd update --status closed.
	_, errOut, code = shimRun("bd-proxy --host server", "worker-a", "close", created.ID, "--reason", "done")
	if code == 0 || !strings.Contains(errOut, "bd close is not allowed") {
		t.Fatalf("close = exit %d stderr=%q, want refusal", code, errOut)
	}
	_, errOut, code = shimRun("bd-proxy --host server", "worker-a", "update", created.ID, "--status", "closed")
	if code == 0 || !strings.Contains(errOut, "quartermaster close") {
		t.Fatalf("update --status closed = exit %d stderr=%q, want authority refusal", code, errOut)
	}
	out, errOut, code = shimRun("bd-proxy --host server", "worker-a", "show", created.ID, "--json")
	if code != 0 {
		t.Fatalf("post-refusal show failed (exit %d): stdout=%q stderr=%q", code, out, errOut)
	}
	var after []Bead
	if err := json.Unmarshal([]byte(out), &after); err != nil || len(after) != 1 || after[0].Status != store.StatusOpen {
		t.Fatalf("task status after refused closes = %+v, err=%v; want open", after, err)
	}

	// Verify trap legacy bd was never executed and frozen BEADS_DIR was never touched.
	if _, err := os.Stat(trapSentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy trap bd was executed under postgres!")
	}
	entries, err := os.ReadDir(frozenBeads)
	if err != nil || len(entries) != 0 {
		t.Fatalf("frozen beads dir modified: entries=%v err=%v", entries, err)
	}

	// Verify bd-proxy.log recorded the requests without leaking arguments.
	logBytes, err := os.ReadFile(filepath.Join(fx.stateDir, "bd-proxy.log"))
	if err != nil {
		t.Fatalf("read bd-proxy.log: %v", err)
	}
	logStr := string(logBytes)
	for _, want := range []string{
		`host=server actor="worker-a" cmd="create" allowed`,
		`host=server actor="worker-a" cmd="note" allowed`,
		`host=server actor="server" cmd="show" allowed`,
		`host=server actor="worker-a" cmd="close" denied: bd close is not allowed`,
	} {
		if !strings.Contains(logStr, want) {
			t.Errorf("bd-proxy.log missing %q:\n%s", want, logStr)
		}
	}
	if strings.Contains(logStr, "remote note body") {
		t.Errorf("bd-proxy.log leaked note argument:\n%s", logStr)
	}
}
