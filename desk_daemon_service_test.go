package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// parseSystemdFile structurally parses a systemd unit or drop-in file into
// section -> key -> ordered list of values, preserving repeated directives
// such as multiple Environment= lines and ExecStart= resets.
func parseSystemdFile(t *testing.T, content string) map[string]map[string][]string {
	t.Helper()
	out := map[string]map[string][]string{}
	section := ""
	lines := strings.Split(content, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		for strings.HasSuffix(line, `\`) && i+1 < len(lines) {
			i++
			line = strings.TrimSuffix(line, `\`) + " " + strings.TrimSpace(lines[i])
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			if out[section] == nil {
				out[section] = map[string][]string{}
			}
			continue
		}
		if section == "" {
			t.Fatalf("directive outside section: %q", line)
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("malformed systemd line in [%s]: %q", section, line)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		out[section][k] = append(out[section][k], v)
	}
	return out
}

func deskDaemonTestConfig() Config {
	cfg := defaultConfig()
	cfg.CoordinatorMode = coordinatorModeDelegated
	cfg.CoordinatorAgent = "pi"
	cfg.TasksDir = "/home/user/.beads"
	return cfg
}

func writeFakeInstalledBinary(t *testing.T, home string) string {
	t.Helper()
	bin := filepath.Join(home, ".local", "bin", toolName)
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestDeskDaemonSystemdUnitStructure(t *testing.T) {
	raw, err := deskDaemonUnits.ReadFile("systemd/" + deskDaemonService)
	if err != nil {
		t.Fatalf("read embedded %s: %v", deskDaemonService, err)
	}
	parsed := parseSystemdFile(t, string(raw))

	wantSections := []string{"Install", "Service", "Unit"}
	gotSections := make([]string, 0, len(parsed))
	for sec := range parsed {
		gotSections = append(gotSections, sec)
	}
	slices.Sort(gotSections)
	if !slices.Equal(gotSections, wantSections) {
		t.Fatalf("sections = %v, want %v", gotSections, wantSections)
	}

	wantSingle := map[string]map[string]string{
		"Unit": {
			"Description":           "quartermaster: supervised background desk daemon",
			"Documentation":         "https://github.com/travisjeffery/herdr-quartermaster/blob/main/docs/desk-daemon.md",
			"After":                 storePostgresService,
			"StartLimitIntervalSec": "300",
			"StartLimitBurst":       "5",
		},
		"Service": {
			"Type":           "simple",
			"ExecStart":      "%h/.local/bin/quartermaster desk daemon serve-desk",
			"Restart":        "on-failure",
			"RestartSec":     "3s",
			"KillMode":       "mixed",
			"TimeoutStopSec": "45s",
		},
		"Install": {
			"WantedBy": "default.target",
		},
	}

	for sec, wantKeys := range wantSingle {
		gotKeys := parsed[sec]
		if len(gotKeys) != len(wantKeys) {
			t.Errorf("[%s] keys = %v, want exact keys %v", sec, gotKeys, wantKeys)
		}
		for k, want := range wantKeys {
			vals := gotKeys[k]
			if !slices.Equal(vals, []string{want}) {
				t.Errorf("[%s] %s = %q, want [%q]", sec, k, vals, want)
			}
		}
	}

	// Ordering-only After= must not have a hard Requires=/BindsTo=/Wants= so
	// non-Postgres setups still start cleanly.
	for _, forbidden := range []string{"Requires", "BindsTo", "Wants"} {
		if vals := parsed["Unit"][forbidden]; len(vals) > 0 {
			t.Errorf("[Unit] unexpectedly sets %s=%v", forbidden, vals)
		}
	}
}

func TestDeskDaemonDropInRenderingAndEscaping(t *testing.T) {
	t.Run("escapes spaces quotes backslashes apostrophes percent and dollar", func(t *testing.T) {
		cfg := deskDaemonTestConfig()
		cfg.TasksDir = `/home/o'brien/100% "work" \.beads`
		p := platformEnv{
			goos: "linux",
			getenv: fakeEnv(map[string]string{
				"QUARTERMASTER_CONFIG_DIR": "/tmp/cfg 50%/dir",
				"QUARTERMASTER_STATE_DIR":  "/tmp/state$1/dir",
			}),
		}
		qmBin := `/home/user 100%/$dir/.local/bin/quartermaster`
		searchPath := []string{`/home/user 100%/$dir/.local/bin`, `/opt/pi 2%/bin`, "/usr/local/bin", "/usr/bin", "/bin"}

		dropIn, err := deskDaemonDropIn(p, cfg, qmBin, searchPath)
		if err != nil {
			t.Fatalf("deskDaemonDropIn: %v", err)
		}
		parsed := parseSystemdFile(t, dropIn)
		if len(parsed) != 1 || parsed["Service"] == nil {
			t.Fatalf("unexpected sections in drop-in: %v", parsed)
		}
		svc := parsed["Service"]
		if len(svc) != 2 {
			t.Fatalf("unexpected directive keys in drop-in: %v", svc)
		}

		wantEnv := []string{
			`"QUARTERMASTER_TASKS_DIR=/home/o'brien/100%% \"work\" \\.beads"`,
			`"QUARTERMASTER_CONFIG_DIR=/tmp/cfg 50%%/dir"`,
			`QUARTERMASTER_STATE_DIR=/tmp/state$1/dir`,
			`"PATH=/home/user 100%%/$dir/.local/bin:/opt/pi 2%%/bin:/usr/local/bin:/usr/bin:/bin"`,
		}
		if !slices.Equal(svc["Environment"], wantEnv) {
			t.Errorf("Environment =\n  %q\nwant:\n  %q", svc["Environment"], wantEnv)
		}

		wantExec := []string{
			"",
			`:"/home/user 100%%/$dir/.local/bin/quartermaster" desk daemon serve-desk`,
		}
		if !slices.Equal(svc["ExecStart"], wantExec) {
			t.Errorf("ExecStart =\n  %q\nwant:\n  %q", svc["ExecStart"], wantExec)
		}
	})

	t.Run("postgres store omits BEADS_DIR", func(t *testing.T) {
		cfg := deskDaemonTestConfig()
		cfg.Store.Backend = storeBackendPG
		cfg.TasksDir = "/should/not/be/emitted/.beads"
		p := platformEnv{goos: "linux", getenv: fakeEnv(nil)}

		dropIn, err := deskDaemonDropIn(p, cfg, "/home/me/.local/bin/quartermaster", []string{"/home/me/.local/bin", "/usr/bin"})
		if err != nil {
			t.Fatalf("deskDaemonDropIn(postgres): %v", err)
		}
		parsed := parseSystemdFile(t, dropIn)
		for _, env := range parsed["Service"]["Environment"] {
			if strings.Contains(env, "BEADS_DIR=") || strings.Contains(env, "QUARTERMASTER_TASKS_DIR=") {
				t.Errorf("postgres drop-in must omit BEADS_DIR, got %q", env)
			}
		}
		if !slices.Equal(parsed["Service"]["Environment"], []string{"PATH=/home/me/.local/bin:/usr/bin"}) {
			t.Errorf("Environment = %q", parsed["Service"]["Environment"])
		}
		if !slices.Equal(parsed["Service"]["ExecStart"], []string{"", "/home/me/.local/bin/quartermaster desk daemon serve-desk"}) {
			t.Errorf("ExecStart = %q", parsed["Service"]["ExecStart"])
		}
	})

	t.Run("rejects control characters in env or binary path", func(t *testing.T) {
		base := deskDaemonTestConfig()
		cases := []struct {
			name string
			cfg  Config
			env  map[string]string
			bin  string
			path []string
		}{
			{
				name: "newline in BEADS_DIR",
				cfg: func() Config {
					c := base
					c.TasksDir = "/tmp/ok\nExecStart=/bin/evil"
					return c
				}(),
				bin:  "/home/me/.local/bin/quartermaster",
				path: []string{"/usr/bin"},
			},
			{
				name: "carriage return in QUARTERMASTER_CONFIG_DIR",
				cfg:  base,
				env:  map[string]string{"QUARTERMASTER_CONFIG_DIR": "/tmp/bad\rdir"},
				bin:  "/home/me/.local/bin/quartermaster",
				path: []string{"/usr/bin"},
			},
			{
				name: "nul in QUARTERMASTER_STATE_DIR",
				cfg:  base,
				env:  map[string]string{"QUARTERMASTER_STATE_DIR": "/tmp/bad\x00dir"},
				bin:  "/home/me/.local/bin/quartermaster",
				path: []string{"/usr/bin"},
			},
			{
				name: "newline in PATH",
				cfg:  base,
				bin:  "/home/me/.local/bin/quartermaster",
				path: []string{"/usr/bin\nExecStart=/bin/evil"},
			},
			{
				name: "newline in binary",
				cfg:  base,
				bin:  "/home/me/.local/bin/quartermaster\nUser=root",
				path: []string{"/usr/bin"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				p := platformEnv{goos: "linux", getenv: fakeEnv(tc.env)}
				if _, err := deskDaemonDropIn(p, tc.cfg, tc.bin, tc.path); err == nil {
					t.Errorf("expected control-char error for %s", tc.name)
				}
			})
		}
	})

	t.Run("search path includes qmBin mise shims and pi while excluding quartermaster shims", func(t *testing.T) {
		tmp := t.TempDir()
		state := filepath.Join(tmp, "state")
		qmShims := filepath.Join(state, "shims")
		qmBDShims := filepath.Join(state, "bd-shims")
		miseDir := filepath.Join(tmp, "mise", "shims")
		for _, d := range []string{qmShims, qmBDShims, miseDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		// A file with shimMarker outside state/shims must also be excluded.
		otherShimDir := filepath.Join(tmp, "other-shim")
		if err := os.MkdirAll(otherShimDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeGHShim := filepath.Join(otherShimDir, "gh")
		if err := os.WriteFile(fakeGHShim, []byte("#!/bin/sh\n# "+shimMarker+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		// Inject a separate process-level QUARTERMASTER_STATE_DIR whose shims dir
		// holds a non-shim tool binary; deskDaemonSearchPathOn must resolve state
		// strictly from platformEnv p and remain hermetic.
		otherState := filepath.Join(tmp, "other-proc-state")
		otherBinDir := filepath.Join(otherState, "shims")
		if err := os.MkdirAll(otherBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("QUARTERMASTER_STATE_DIR", otherState)

		p := platformEnv{
			goos:    "linux",
			homeDir: func() (string, error) { return tmp, nil },
			getenv:  fakeEnv(map[string]string{"QUARTERMASTER_STATE_DIR": state}),
		}
		lookPath := fakeLookPath(map[string]string{
			"pi":          "/opt/pi/bin/pi",
			"node":        filepath.Join(otherBinDir, "node"),
			"notify-send": filepath.Join(qmBDShims, "notify-send"),
			"gh":          fakeGHShim,
			"herdr":       filepath.Join(qmShims, "herdr"),
			"git":         "/usr/bin/git",
		})
		got := deskDaemonSearchPathOn(p, filepath.Join(tmp, ".local", "bin", toolName), lookPath, miseDir)
		want := []string{
			filepath.Join(tmp, ".local", "bin"),
			miseDir,
			"/opt/pi/bin",
			otherBinDir,
			"/usr/local/bin",
			"/usr/bin",
			"/bin",
		}
		if !slices.Equal(got, want) {
			t.Errorf("searchPath =\n  %v\nwant:\n  %v", got, want)
		}
	})
}

func TestDeskDaemonInstallUninstallLinux(t *testing.T) {
	newLinuxEnv := func(t *testing.T, extraEnv map[string]string) (string, string, platformEnv) {
		t.Helper()
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		unitDir := filepath.Join(tmp, "systemd-user")
		envMap := map[string]string{
			"MISE_DATA_DIR": filepath.Join(home, "no-mise"),
		}
		for k, v := range extraEnv {
			envMap[k] = v
		}
		p := platformEnv{
			goos:    "linux",
			homeDir: func() (string, error) { return home, nil },
			getuid:  func() int { return 1000 },
			getenv:  fakeEnv(envMap),
		}
		return home, unitDir, p
	}

	t.Run("preflight errors do not write files or invoke serviceCtl", func(t *testing.T) {
		home, unitDir, p := newLinuxEnv(t, nil)
		var calls [][]string
		ctl := func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			return nil
		}
		lookPath := fakeLookPath(map[string]string{"pi": "/opt/bin/pi"})

		// 1. Missing installed binary.
		if _, err := deskDaemonInstallOn(p, deskDaemonTestConfig(), unitDir, lookPath, ctl, false); err == nil || !strings.Contains(err.Error(), "quartermaster configure") {
			t.Fatalf("missing binary err = %v", err)
		}
		writeFakeInstalledBinary(t, home)

		// 2. Direct mode (not delegated).
		directCfg := deskDaemonTestConfig()
		directCfg.CoordinatorMode = coordinatorModeDirect
		if _, err := deskDaemonInstallOn(p, directCfg, unitDir, lookPath, ctl, false); err == nil || !strings.Contains(err.Error(), "delegated") {
			t.Fatalf("direct mode err = %v", err)
		}

		// 3. Non-pi desk agent.
		claudeCfg := deskDaemonTestConfig()
		claudeCfg.DelegatedConfig.DeskAgent = "claude"
		if _, err := deskDaemonInstallOn(p, claudeCfg, unitDir, lookPath, ctl, false); err == nil || !strings.Contains(err.Error(), "pi only") {
			t.Fatalf("non-pi desk_agent err = %v", err)
		}

		// 4. Conflicting [agents.pi] coordinator_args.
		conflictCfg := deskDaemonTestConfig()
		conflictCfg.Agents = map[string]AgentConfig{"pi": {CoordinatorArgs: []string{"--mode=rpc"}}}
		if _, err := deskDaemonInstallOn(p, conflictCfg, unitDir, lookPath, ctl, false); err == nil || !strings.Contains(err.Error(), "--mode") {
			t.Fatalf("conflicting arg err = %v", err)
		}

		// 5. Invalid store backend env.
		badStorePlatform := p
		badStorePlatform.getenv = fakeEnv(map[string]string{storeBackendEnv: "sqlite"})
		if _, err := deskDaemonInstallOn(badStorePlatform, deskDaemonTestConfig(), unitDir, lookPath, ctl, false); err == nil || !strings.Contains(err.Error(), storeBackendEnv) {
			t.Fatalf("bad store env err = %v", err)
		}

		// 6. Empty dir.
		if _, err := deskDaemonInstallOn(p, deskDaemonTestConfig(), "", lookPath, ctl, false); err == nil {
			t.Fatal("expected error for empty service dir")
		}

		// 7. Unsupported OS.
		win := platformEnv{goos: "windows"}
		if _, err := deskDaemonInstallOn(win, deskDaemonTestConfig(), unitDir, lookPath, ctl, false); err == nil || !strings.Contains(err.Error(), "unsupported OS") {
			t.Fatalf("unsupported OS install err = %v", err)
		}
		if _, err := deskDaemonUninstallOn(win, unitDir, ctl); err == nil || !strings.Contains(err.Error(), "unsupported OS") {
			t.Fatalf("unsupported OS uninstall err = %v", err)
		}

		if len(calls) != 0 {
			t.Errorf("serviceCtl invoked on preflight errors: %v", calls)
		}
		if _, err := os.Stat(unitDir); !os.IsNotExist(err) {
			t.Errorf("unitDir created on preflight error: %v", err)
		}
	})

	t.Run("fresh install permissions guidance no-start and uninstall idempotency", func(t *testing.T) {
		home, unitDir, p := newLinuxEnv(t, nil)
		bin := writeFakeInstalledBinary(t, home)
		var calls [][]string
		ctl := func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			return nil
		}
		lookPath := fakeLookPath(map[string]string{"pi": "/opt/pi/bin/pi", "tasks-stub": "/opt/tasks/bin/tasks-stub"})
		cfg := deskDaemonTestConfig()

		res, err := deskDaemonInstallOn(p, cfg, unitDir, lookPath, ctl, false)
		if err != nil {
			t.Fatalf("deskDaemonInstallOn: %v", err)
		}
		wantCalls := [][]string{
			{"daemon-reload"},
			{"enable", "--now", deskDaemonService},
		}
		if !slices.EqualFunc(calls, wantCalls, slices.Equal) {
			t.Errorf("systemctl calls = %v, want %v", calls, wantCalls)
		}

		unitPath := filepath.Join(unitDir, deskDaemonService)
		dropInDir := filepath.Join(unitDir, deskDaemonService+".d")
		dropInPath := filepath.Join(dropInDir, toolName+".conf")

		for _, tc := range []struct {
			path  string
			isDir bool
		}{
			{unitPath, false},
			{dropInPath, false},
			{dropInDir, true},
		} {
			fi, err := os.Stat(tc.path)
			if err != nil {
				t.Fatalf("stat %s: %v", tc.path, err)
			}
			perm := fi.Mode().Perm()
			if tc.isDir {
				if perm&0o700 != 0o700 || perm&0o022 != 0 {
					t.Errorf("%s dir perm = %04o, want owner rwx and not group/world writable", tc.path, perm)
				}
			} else {
				if perm&0o600 != 0o600 || perm&0o111 != 0 || perm&0o022 != 0 {
					t.Errorf("%s file perm = %04o, want owner rw, non-executable, and not group/world writable", tc.path, perm)
				}
			}
		}

		dropRaw, err := os.ReadFile(dropInPath)
		if err != nil {
			t.Fatal(err)
		}
		dropParsed := parseSystemdFile(t, string(dropRaw))
		if !slices.Equal(dropParsed["Service"]["ExecStart"], []string{"", bin + " desk daemon serve-desk"}) {
			t.Errorf("drop-in ExecStart = %q", dropParsed["Service"]["ExecStart"])
		}
		if !slices.Contains(dropParsed["Service"]["Environment"], "QUARTERMASTER_TASKS_DIR="+cfg.TasksDir) {
			t.Errorf("drop-in Environment missing BEADS_DIR: %q", dropParsed["Service"]["Environment"])
		}
		pathJoined := strings.Join(dropParsed["Service"]["Environment"], "\n")
		if !strings.Contains(pathJoined, "/opt/pi/bin") || !strings.Contains(pathJoined, filepath.Dir(bin)) {
			t.Errorf("drop-in PATH missing pi or quartermaster bin dir: %q", dropParsed["Service"]["Environment"])
		}

		notesText := strings.Join(res.Notes, "\n")
		if !strings.Contains(notesText, "daemon = true") || !strings.Contains(notesText, "inbox_socket = true") {
			t.Errorf("expected [desk] config guidance note when both false, got %v", res.Notes)
		}
		if !strings.Contains(notesText, "loginctl enable-linger") {
			t.Errorf("expected linger note on Linux, got %v", res.Notes)
		}
		if strings.Contains(notesText, "not found on PATH") {
			t.Errorf("unexpected missing-pi note when pi is on PATH: %v", res.Notes)
		}

		// With daemon=true, inbox_socket=true, and pi missing from PATH (and no mise shim):
		cfgEnabled := cfg
		cfgEnabled.Desk.Daemon = true
		cfgEnabled.Desk.InboxSocket = true
		calls = nil
		resNoStart, err := deskDaemonInstallOn(p, cfgEnabled, unitDir, fakeLookPath(nil), ctl, true)
		if err != nil {
			t.Fatalf("deskDaemonInstallOn(--no-start): %v", err)
		}
		if !slices.EqualFunc(calls, [][]string{{"daemon-reload"}}, slices.Equal) {
			t.Errorf("--no-start systemctl calls = %v, want only daemon-reload", calls)
		}
		notesNoStart := strings.Join(resNoStart.Notes, "\n")
		if strings.Contains(notesNoStart, "[desk]") {
			t.Errorf("unexpected [desk] note when daemon and inbox_socket are both true: %v", resNoStart.Notes)
		}
		if !strings.Contains(notesNoStart, "`pi` was not found") {
			t.Errorf("expected missing-pi note when pi unavailable, got %v", resNoStart.Notes)
		}

		// Executable pi in mise shims satisfies pi check even when lookPath misses it.
		shimsDir := filepath.Join(home, "custom-mise", "shims")
		if err := os.MkdirAll(shimsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shimsDir, "pi"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		pMise := p
		pMise.getenv = fakeEnv(map[string]string{"MISE_DATA_DIR": filepath.Join(home, "custom-mise")})
		resMise, err := deskDaemonInstallOn(pMise, cfgEnabled, unitDir, fakeLookPath(nil), ctl, true)
		if err != nil {
			t.Fatalf("deskDaemonInstallOn(mise shims): %v", err)
		}
		if strings.Contains(strings.Join(resMise.Notes, "\n"), "`pi` was not found") {
			t.Errorf("unexpected missing-pi note when mise shim exists: %v", resMise.Notes)
		}

		// Uninstall removes managed files and preserves unrelated custom drop-in files.
		customDropIn := filepath.Join(dropInDir, "99-custom.conf")
		if err := os.WriteFile(customDropIn, []byte("[Service]\nNice=5\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		calls = nil
		lines, err := deskDaemonUninstallOn(p, unitDir, ctl)
		if err != nil {
			t.Fatalf("deskDaemonUninstallOn: %v", err)
		}
		wantUninstallCalls := [][]string{
			{"disable", "--now", deskDaemonService},
			{"daemon-reload"},
		}
		if !slices.EqualFunc(calls, wantUninstallCalls, slices.Equal) {
			t.Errorf("uninstall calls = %v, want %v", calls, wantUninstallCalls)
		}
		if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
			t.Errorf("unit file remained after uninstall: %v", err)
		}
		if _, err := os.Stat(dropInPath); !os.IsNotExist(err) {
			t.Errorf("drop-in file remained after uninstall: %v", err)
		}
		if _, err := os.Stat(customDropIn); err != nil {
			t.Errorf("unrelated custom drop-in was deleted: %v", err)
		}
		if !slices.Contains(lines, "systemctl --user disable --now "+deskDaemonService) ||
			!slices.Contains(lines, "systemctl --user daemon-reload") {
			t.Errorf("uninstall lines = %v", lines)
		}

		// Remove the custom file, install, uninstall, and verify .d dir is removed too.
		if err := os.Remove(customDropIn); err != nil {
			t.Fatal(err)
		}
		if _, err := deskDaemonInstallOn(p, cfg, unitDir, lookPath, ctl, false); err != nil {
			t.Fatal(err)
		}
		if _, err := deskDaemonUninstallOn(p, unitDir, ctl); err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(unitDir); err != nil || len(entries) != 0 {
			t.Errorf("unitDir not clean after uninstall: entries=%v err=%v", entries, err)
		}

		// Idempotent second uninstall when disable --now fails because unit is absent.
		calls = nil
		lines, err = deskDaemonUninstallOn(p, unitDir, func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			if len(args) > 0 && args[0] == "disable" {
				return errors.New("Unit quartermaster-desk-daemon.service does not exist")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("idempotent second uninstall failed: %v", err)
		}
		if !slices.EqualFunc(calls, wantUninstallCalls, slices.Equal) {
			t.Errorf("second uninstall calls = %v, want %v", calls, wantUninstallCalls)
		}
		if !slices.Equal(lines, []string{"systemctl --user daemon-reload"}) {
			t.Errorf("second uninstall lines = %v", lines)
		}

		// Uninstall propagates daemon-reload failure.
		if _, err := deskDaemonUninstallOn(p, unitDir, func(args ...string) error {
			if len(args) > 0 && args[0] == "daemon-reload" {
				return errors.New("dbus unavailable")
			}
			return errors.New("unit not loaded")
		}); err == nil || !strings.Contains(err.Error(), "dbus unavailable") {
			t.Fatalf("expected daemon-reload error on uninstall, got %v", err)
		}
	})

	t.Run("rollback on fresh install failure removes newly created files", func(t *testing.T) {
		home, unitDir, p := newLinuxEnv(t, nil)
		writeFakeInstalledBinary(t, home)
		lookPath := fakeLookPath(map[string]string{"pi": "/opt/bin/pi"})

		// Fail on daemon-reload: files removed, no redundant second daemon-reload.
		var calls [][]string
		_, err := deskDaemonInstallOn(p, deskDaemonTestConfig(), unitDir, lookPath, func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			return errors.New("reload failed")
		}, false)
		if err == nil || !strings.Contains(err.Error(), "reload failed") {
			t.Fatalf("expected reload failed error, got %v", err)
		}
		if !slices.EqualFunc(calls, [][]string{{"daemon-reload"}}, slices.Equal) {
			t.Errorf("calls = %v", calls)
		}
		if entries, err := os.ReadDir(unitDir); err != nil || len(entries) != 0 {
			t.Errorf("fresh install rollback left files after daemon-reload error: %v (%v)", entries, err)
		}

		// Fail on enable --now: disables any newly created enablement symlink,
		// removes newly written files, and runs best-effort daemon-reload cleanup.
		calls = nil
		_, err = deskDaemonInstallOn(p, deskDaemonTestConfig(), unitDir, lookPath, func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			if len(args) > 0 && args[0] == "enable" {
				return errors.New("enable failed")
			}
			return nil
		}, false)
		if err == nil || !strings.Contains(err.Error(), "enable failed") {
			t.Fatalf("expected enable failed error, got %v", err)
		}
		wantCalls := [][]string{
			{"daemon-reload"},
			{"enable", "--now", deskDaemonService},
			{"disable", deskDaemonService},
			{"daemon-reload"},
		}
		if !slices.EqualFunc(calls, wantCalls, slices.Equal) {
			t.Errorf("rollback calls = %v, want %v", calls, wantCalls)
		}
		if entries, err := os.ReadDir(unitDir); err != nil || len(entries) != 0 {
			t.Errorf("fresh install rollback left files after enable error: %v (%v)", entries, err)
		}
	})

	t.Run("rollback on refresh install failure restores prior unit and drop-in", func(t *testing.T) {
		home, unitDir, p := newLinuxEnv(t, nil)
		writeFakeInstalledBinary(t, home)
		lookPath := fakeLookPath(map[string]string{"pi": "/opt/bin/pi"})

		unitPath := filepath.Join(unitDir, deskDaemonService)
		dropInPath := filepath.Join(unitDir, deskDaemonService+".d", toolName+".conf")
		priorUnit := []byte("[Unit]\nDescription=prior unit\n")
		priorDropIn := []byte("[Service]\nEnvironment=BEADS_DIR=/prior\n")
		if err := writeAtomic(unitPath, priorUnit); err != nil {
			t.Fatal(err)
		}
		if err := writeAtomic(dropInPath, priorDropIn); err != nil {
			t.Fatal(err)
		}

		var calls [][]string
		_, err := deskDaemonInstallOn(p, deskDaemonTestConfig(), unitDir, lookPath, func(args ...string) error {
			calls = append(calls, slices.Clone(args))
			if len(args) > 0 && args[0] == "enable" {
				return errors.New("enable failed on refresh")
			}
			return nil
		}, false)
		if err == nil || !strings.Contains(err.Error(), "enable failed on refresh") {
			t.Fatalf("expected refresh error, got %v", err)
		}
		// Refresh rollback must NOT disable the pre-existing unit.
		wantCalls := [][]string{
			{"daemon-reload"},
			{"enable", "--now", deskDaemonService},
			{"daemon-reload"},
		}
		if !slices.EqualFunc(calls, wantCalls, slices.Equal) {
			t.Errorf("refresh rollback calls = %v, want %v", calls, wantCalls)
		}
		gotUnit, err := os.ReadFile(unitPath)
		if err != nil || !bytes.Equal(gotUnit, priorUnit) {
			t.Errorf("unit not restored after failed refresh: got %q (%v)", gotUnit, err)
		}
		gotDropIn, err := os.ReadFile(dropInPath)
		if err != nil || !bytes.Equal(gotDropIn, priorDropIn) {
			t.Errorf("drop-in not restored after failed refresh: got %q (%v)", gotDropIn, err)
		}
	})
}

func TestDeskDaemonInstallUninstallDarwin(t *testing.T) {
	home := filepath.Join(t.TempDir(), "Users & Co")
	bin := writeFakeInstalledBinary(t, home)
	dir := filepath.Join(home, "Library", "LaunchAgents")
	darwin := platformEnv{
		goos: "darwin",
		getenv: fakeEnv(map[string]string{
			"MISE_DATA_DIR":            filepath.Join(home, "no-mise"),
			"QUARTERMASTER_CONFIG_DIR": filepath.Join(home, "cfg & 1"),
			"QUARTERMASTER_STATE_DIR":  filepath.Join(home, "state <2>"),
		}),
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 501 },
	}
	lookPath := fakeLookPath(map[string]string{
		"pi":         "/opt/homebrew/bin/pi",
		"tasks-stub": "/opt/homebrew/bin/tasks-stub",
		"osascript":  "/usr/bin/osascript",
	})
	cfg := deskDaemonTestConfig()
	cfg.TasksDir = filepath.Join(home, "repo <1>", ".beads")

	var calls [][]string
	ctl := func(args ...string) error {
		calls = append(calls, slices.Clone(args))
		if len(args) > 0 && args[0] == "bootout" && len(calls) == 1 {
			return errors.New("not loaded yet")
		}
		return nil
	}

	res, err := deskDaemonInstallOn(darwin, cfg, dir, lookPath, ctl, false)
	if err != nil {
		t.Fatalf("deskDaemonInstallOn(darwin): %v", err)
	}
	plistPath := filepath.Join(dir, launchdDeskDaemonLabel+".plist")
	raw, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	// Walk every XML token to EOF to verify strict well-formedness.
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		if _, err := dec.Token(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("invalid XML in desk-daemon plist: %v\n%s", err, raw)
		}
	}

	dict := parsePlistDict(t, raw)
	if dict["Label"] != launchdDeskDaemonLabel {
		t.Errorf("Label = %v", dict["Label"])
	}
	if prog, _ := dict["ProgramArguments"].([]string); !slices.Equal(prog, []string{bin, "desk", "daemon", "serve-desk"}) {
		t.Errorf("ProgramArguments = %v", dict["ProgramArguments"])
	}
	if dict["RunAtLoad"] != true {
		t.Errorf("RunAtLoad = %v", dict["RunAtLoad"])
	}
	keepAlive, _ := dict["KeepAlive"].(map[string]any)
	if keepAlive["SuccessfulExit"] != false {
		t.Errorf("KeepAlive = %v", dict["KeepAlive"])
	}
	if dict["ThrottleInterval"] != 3 || dict["ExitTimeOut"] != 45 {
		t.Errorf("ThrottleInterval=%v ExitTimeOut=%v", dict["ThrottleInterval"], dict["ExitTimeOut"])
	}
	envVars, _ := dict["EnvironmentVariables"].(map[string]any)
	if envVars["QUARTERMASTER_TASKS_DIR"] != cfg.TasksDir {
		t.Errorf("QUARTERMASTER_TASKS_DIR = %q, want %q", envVars["QUARTERMASTER_TASKS_DIR"], cfg.TasksDir)
	}
	if envVars["QUARTERMASTER_CONFIG_DIR"] != filepath.Join(home, "cfg & 1") {
		t.Errorf("QUARTERMASTER_CONFIG_DIR = %q", envVars["QUARTERMASTER_CONFIG_DIR"])
	}
	if envVars["QUARTERMASTER_STATE_DIR"] != filepath.Join(home, "state <2>") {
		t.Errorf("QUARTERMASTER_STATE_DIR = %q", envVars["QUARTERMASTER_STATE_DIR"])
	}
	if pathVal, _ := envVars["PATH"].(string); !strings.Contains(pathVal, "/opt/homebrew/bin") || !strings.Contains(pathVal, filepath.Dir(bin)) {
		t.Errorf("PATH = %q", pathVal)
	}
	wantLog := filepath.Join(home, "Library", "Logs", deskDaemonLaunchdLogName)
	if dict["StandardOutPath"] != wantLog || dict["StandardErrorPath"] != wantLog {
		t.Errorf("logs = %v / %v, want %q", dict["StandardOutPath"], dict["StandardErrorPath"], wantLog)
	}
	wantCalls := [][]string{
		{"bootout", "gui/501/" + launchdDeskDaemonLabel},
		{"bootstrap", "gui/501", plistPath},
	}
	if !slices.EqualFunc(calls, wantCalls, slices.Equal) {
		t.Errorf("launchctl calls = %v, want %v", calls, wantCalls)
	}
	if !slices.Contains(res.Actions, "launchctl bootstrap gui/501 "+plistPath) {
		t.Errorf("actions = %v", res.Actions)
	}
	if strings.Contains(strings.Join(res.Notes, "\n"), "loginctl") {
		t.Errorf("darwin should not emit Linux loginctl note: %v", res.Notes)
	}

	// Postgres mode omits BEADS_DIR in launchd plist as well.
	pgCfg := cfg
	pgCfg.Store.Backend = storeBackendPG
	calls = nil
	if _, err := deskDaemonInstallOn(darwin, pgCfg, dir, lookPath, ctl, true); err != nil {
		t.Fatalf("deskDaemonInstallOn(darwin, --no-start): %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("darwin --no-start called launchctl: %v", calls)
	}
	pgRaw, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatal(err)
	}
	pgDict := parsePlistDict(t, pgRaw)
	pgEnv, _ := pgDict["EnvironmentVariables"].(map[string]any)
	if _, hasTasks := pgEnv["BEADS_DIR"]; hasTasks {
		t.Errorf("darwin postgres plist must omit BEADS_DIR, got %v", pgEnv)
	}

	// Uninstall removes plist cleanly and is idempotent.
	calls = nil
	lines, err := deskDaemonUninstallOn(darwin, dir, func(args ...string) error {
		calls = append(calls, slices.Clone(args))
		return nil
	})
	if err != nil {
		t.Fatalf("deskDaemonUninstallOn(darwin): %v", err)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Errorf("plist still exists after uninstall: %v", err)
	}
	if !slices.EqualFunc(calls, [][]string{{"bootout", "gui/501/" + launchdDeskDaemonLabel}}, slices.Equal) {
		t.Errorf("uninstall calls = %v", calls)
	}
	if !slices.Contains(lines, "removed "+plistPath) {
		t.Errorf("uninstall lines = %v", lines)
	}

	// Rollback on fresh darwin bootstrap failure removes newly written plist.
	_, err = deskDaemonInstallOn(darwin, cfg, dir, lookPath, func(args ...string) error {
		if len(args) > 0 && args[0] == "bootstrap" {
			return errors.New("bootstrap rejected")
		}
		return errors.New("not loaded")
	}, false)
	if err == nil || !strings.Contains(err.Error(), "bootstrap rejected") {
		t.Fatalf("expected bootstrap error, got %v", err)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Errorf("fresh darwin rollback left plist behind: %v", err)
	}
}

func TestDeskDaemonServiceCLIFlagsJSONAndLayer2Fence(t *testing.T) {
	cmdRegistryConfig(t)

	// Registered desk daemon help mentions install and uninstall.
	if !slices.ContainsFunc(registeredCommands(), func(s string) bool {
		return strings.HasPrefix(s, "quartermaster desk daemon ") &&
			strings.Contains(s, "install|uninstall")
	}) {
		t.Fatalf("desk daemon usage missing install|uninstall: %v", registeredCommands())
	}

	// Layer 2 caller is strictly refused install and uninstall by the operator fence.
	t.Setenv(layerEnv, layerExec)
	if err := run([]string{"desk", "daemon", "install"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("Layer 2 install err = %v, want errLayer2Operator", err)
	}
	if err := run([]string{"desk", "daemon", "uninstall"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("Layer 2 uninstall err = %v, want errLayer2Operator", err)
	}
	t.Setenv(layerEnv, "")

	// Help and bad-argument checks do not invoke serviceCtl.
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	writeFakeInstalledBinary(t, home)
	xdgConfig := filepath.Join(tmp, "xdg-config")
	p := platformEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		getenv: fakeEnv(map[string]string{
			"XDG_CONFIG_HOME": xdgConfig,
			"MISE_DATA_DIR":   filepath.Join(home, "no-mise"),
		}),
	}
	var calls [][]string
	ctl := func(args ...string) error {
		calls = append(calls, slices.Clone(args))
		return nil
	}
	lookPath := fakeLookPath(map[string]string{"pi": "/opt/bin/pi"})

	var helpOut bytes.Buffer
	if err := deskDaemonInstallCmdOn(p, commandEnv{Cfg: deskDaemonTestConfig(), Stdout: &helpOut}, []string{"--help"}, lookPath, ctl); err != nil {
		t.Fatalf("install --help: %v", err)
	}
	if !strings.Contains(helpOut.String(), "quartermaster desk daemon install [--no-start] [--json]") {
		t.Errorf("install help = %q", helpOut.String())
	}
	if err := deskDaemonInstallCmdOn(p, commandEnv{Cfg: deskDaemonTestConfig(), Stdout: &helpOut}, []string{"extra"}, lookPath, ctl); err == nil {
		t.Fatal("expected error for positional arg on install")
	}

	helpOut.Reset()
	if err := deskDaemonUninstallCmdOn(p, commandEnv{Cfg: deskDaemonTestConfig(), Stdout: &helpOut}, []string{"--help"}, ctl); err != nil {
		t.Fatalf("uninstall --help: %v", err)
	}
	if !strings.Contains(helpOut.String(), "quartermaster desk daemon uninstall [--json]") {
		t.Errorf("uninstall help = %q", helpOut.String())
	}
	if err := deskDaemonUninstallCmdOn(p, commandEnv{Cfg: deskDaemonTestConfig(), Stdout: &helpOut}, []string{"extra"}, ctl); err == nil {
		t.Fatal("expected error for positional arg on uninstall")
	}
	if len(calls) != 0 {
		t.Fatalf("help/bad-arg paths called serviceCtl: %v", calls)
	}

	// Install --json and uninstall --json emit well-formed JSON with expected fields.
	var installJSON bytes.Buffer
	if err := deskDaemonInstallCmdOn(p, commandEnv{Cfg: deskDaemonTestConfig(), Stdout: &installJSON}, []string{"--json"}, lookPath, ctl); err != nil {
		t.Fatalf("install --json: %v", err)
	}
	var instPayload struct {
		OK      bool     `json:"ok"`
		Actions []string `json:"actions"`
		Notes   []string `json:"notes"`
	}
	if err := json.Unmarshal(installJSON.Bytes(), &instPayload); err != nil {
		t.Fatalf("decode install JSON: %v\n%s", err, installJSON.String())
	}
	if !instPayload.OK || len(instPayload.Actions) != 4 || len(instPayload.Notes) == 0 {
		t.Fatalf("unexpected install JSON payload: %+v", instPayload)
	}

	var uninstallJSON bytes.Buffer
	if err := deskDaemonUninstallCmdOn(p, commandEnv{Cfg: deskDaemonTestConfig(), Stdout: &uninstallJSON}, []string{"--json"}, ctl); err != nil {
		t.Fatalf("uninstall --json: %v", err)
	}
	var uninstPayload struct {
		OK      bool     `json:"ok"`
		Actions []string `json:"actions"`
	}
	if err := json.Unmarshal(uninstallJSON.Bytes(), &uninstPayload); err != nil {
		t.Fatalf("decode uninstall JSON: %v\n%s", err, uninstallJSON.String())
	}
	if !uninstPayload.OK || !slices.Contains(uninstPayload.Actions, "systemctl --user daemon-reload") {
		t.Fatalf("unexpected uninstall JSON payload: %+v", uninstPayload)
	}

	// Plain-text install + uninstall paths work cleanly.
	var textOut bytes.Buffer
	if err := deskDaemonInstallCmdOn(p, commandEnv{Cfg: deskDaemonTestConfig(), Stdout: &textOut}, []string{"--no-start"}, lookPath, ctl); err != nil {
		t.Fatalf("install plain text: %v", err)
	}
	if !strings.Contains(textOut.String(), "wrote "+filepath.Join(xdgConfig, "systemd", "user", deskDaemonService)) {
		t.Errorf("plain install output = %q", textOut.String())
	}
	textOut.Reset()
	if err := deskDaemonUninstallCmdOn(p, commandEnv{Cfg: deskDaemonTestConfig(), Stdout: &textOut}, nil, ctl); err != nil {
		t.Fatalf("uninstall plain text: %v", err)
	}
	if !strings.Contains(textOut.String(), "systemctl --user daemon-reload") {
		t.Errorf("plain uninstall output = %q", textOut.String())
	}
}
