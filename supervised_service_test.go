package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func supervisedLinuxEnv(t *testing.T) (home, unitDir string, p platformEnv) {
	t.Helper()
	tmp := t.TempDir()
	home = filepath.Join(tmp, "home")
	unitDir = filepath.Join(tmp, "systemd-user")
	p = platformEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return home, nil },
		getuid:  func() int { return 1000 },
		getenv:  fakeEnv(map[string]string{"MISE_DATA_DIR": filepath.Join(home, "no-mise")}),
	}
	return home, unitDir, p
}

func recordingCtl(calls *[][]string, fail string) func(args ...string) error {
	return func(args ...string) error {
		*calls = append(*calls, slices.Clone(args))
		if fail != "" && len(args) > 0 && args[0] == fail {
			return errors.New(fail + " failed")
		}
		return nil
	}
}

func standaloneTapConfig() Config {
	cfg := defaultConfig()
	cfg.TasksDir = "/home/user/.beads"
	cfg.Tap.Enabled = true
	cfg.Tap.Standalone = true
	cfg.Tap.Devices = []string{"phone"}
	return cfg
}

// The units restart their process when it fails, and stop only that process:
// workers started from the ticker, or resumed from the web server, share the
// unit's control group and must outlive a stop or restart.
func TestSupervisedUnitFiles(t *testing.T) {
	for _, tc := range []struct {
		svc  supervisedService
		unit map[string]string
		svcs map[string]string
	}{
		{
			svc: tapService,
			unit: map[string]string{
				"Description":           "quartermaster: tap and desk web server",
				"Documentation":         "https://github.com/travisjeffery/herdr-quartermaster/blob/main/docs/approval-taps.md#running-the-web-server-as-its-own-service",
				"After":                 storePostgresService,
				"StartLimitIntervalSec": "0",
			},
			svcs: map[string]string{
				"Type":       "simple",
				"ExecStart":  "%h/.local/bin/quartermaster tap serve",
				"Restart":    "on-failure",
				"RestartSec": "5s",
				"KillMode":   "process",
				// `tap serve` exits 0 under it when [tap] is off.
				"Environment": tapSupervisedEnv + "=1",
			},
		},
		{
			svc: tickerService,
			unit: map[string]string{
				"Description":           "quartermaster: ticker (background automation loop)",
				"Documentation":         "https://github.com/travisjeffery/herdr-quartermaster/blob/main/docs/commands.md#running-the-ticker-as-a-service",
				"After":                 storePostgresService,
				"StartLimitIntervalSec": "300",
				"StartLimitBurst":       "5",
			},
			svcs: map[string]string{
				"Type":           "simple",
				"ExecStart":      "%h/.local/bin/quartermaster ticker run",
				"Restart":        "on-failure",
				"RestartSec":     "5s",
				"KillMode":       "process",
				"TimeoutStopSec": "45s",
			},
		},
	} {
		t.Run(tc.svc.unit, func(t *testing.T) {
			raw, err := supervisedUnits.ReadFile("systemd/" + tc.svc.unit)
			if err != nil {
				t.Fatal(err)
			}
			parsed := parseSystemdFile(t, string(raw))
			for sec, want := range map[string]map[string]string{"Unit": tc.unit, "Service": tc.svcs, "Install": {"WantedBy": "default.target"}} {
				if len(parsed[sec]) != len(want) {
					t.Errorf("[%s] = %v, want exactly %v", sec, parsed[sec], want)
				}
				for k, v := range want {
					if !slices.Equal(parsed[sec][k], []string{v}) {
						t.Errorf("[%s] %s = %q, want %q", sec, k, parsed[sec][k], v)
					}
				}
			}
			if got := parsed["Service"]["ExecStart"][0]; got != "%h/.local/bin/quartermaster "+tc.svc.run {
				t.Errorf("ExecStart %q does not run %q", got, tc.svc.run)
			}
		})
	}
}

func TestSupervisedServiceInstallUninstallLinux(t *testing.T) {
	for _, svc := range []supervisedService{tapService, tickerService} {
		t.Run(svc.cmd, func(t *testing.T) {
			home, unitDir, p := supervisedLinuxEnv(t)
			cfg := standaloneTapConfig()
			lookPath := fakeLookPath(map[string]string{"claude": "/opt/claude/bin/claude", "tailscale": "/opt/ts/bin/tailscale", "pi": "/opt/pi/bin/pi"})
			var calls [][]string

			// No installed binary: nothing is written and nothing is run.
			if _, err := svc.installOn(p, cfg, unitDir, lookPath, recordingCtl(&calls, ""), false, nil); err == nil || !strings.Contains(err.Error(), "quartermaster configure") {
				t.Fatalf("missing binary: %v", err)
			}
			if _, err := svc.installOn(platformEnv{goos: "windows"}, cfg, unitDir, lookPath, recordingCtl(&calls, ""), false, nil); err == nil || !strings.Contains(err.Error(), "unsupported OS") {
				t.Fatalf("unsupported OS: %v", err)
			}
			if _, err := os.Stat(unitDir); !os.IsNotExist(err) || len(calls) != 0 {
				t.Fatalf("a refused install wrote files or ran the service manager: %v, %v", err, calls)
			}
			bin := writeFakeInstalledBinary(t, home)

			started := 0
			res, err := svc.installOn(p, cfg, unitDir, lookPath, recordingCtl(&calls, ""), false, func() (string, error) {
				// What must stop first stops after the unit is enabled and
				// before it starts.
				if want := [][]string{{"daemon-reload"}, {"enable", svc.unit}}; !slices.EqualFunc(calls, want, slices.Equal) {
					t.Errorf("before start, calls = %v, want %v", calls, want)
				}
				started++
				return "stopped the old one", nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if want := [][]string{{"daemon-reload"}, {"enable", svc.unit}, {"reset-failed", svc.unit}, {"restart", svc.unit}}; !slices.EqualFunc(calls, want, slices.Equal) || started != 1 {
				t.Errorf("calls = %v (before-start ran %d times), want %v", calls, started, want)
			}
			unitPath := filepath.Join(unitDir, svc.unit)
			dropInPath := filepath.Join(unitDir, svc.unit+".d", toolName+".conf")
			wantActions := []string{"wrote " + unitPath, "wrote " + dropInPath, "systemctl --user daemon-reload", "systemctl --user enable " + svc.unit, "stopped the old one", "systemctl --user restart " + svc.unit}
			if !slices.Equal(res.Actions, wantActions) {
				t.Errorf("actions = %q, want %q", res.Actions, wantActions)
			}
			notes := strings.Join(res.Notes, "\n")
			for _, want := range []string{"not your shell's", "quartermaster " + svc.cmd + " service install` again", "loginctl enable-linger"} {
				if !strings.Contains(notes, want) {
					t.Errorf("notes lack %q: %q", want, res.Notes)
				}
			}
			unitRaw, err := os.ReadFile(unitPath)
			if err != nil {
				t.Fatal(err)
			}
			if embedded, _ := supervisedUnits.ReadFile("systemd/" + svc.unit); !bytes.Equal(unitRaw, embedded) {
				t.Errorf("installed unit differs from the embedded one")
			}
			dropRaw, err := os.ReadFile(dropInPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(dropRaw), "# Written by `quartermaster "+svc.cmd+" service install`; run it again to refresh.\n") {
				t.Errorf("drop-in header: %q", dropRaw)
			}
			drop := parseSystemdFile(t, string(dropRaw))["Service"]
			if want := []string{"", bin + " " + svc.run}; !slices.Equal(drop["ExecStart"], want) {
				t.Errorf("drop-in ExecStart = %q, want %q", drop["ExecStart"], want)
			}
			// The desk daemon's environment capture, plus the agent CLIs and
			// tailscale on PATH.
			wantEnv := []string{
				"QUARTERMASTER_TASKS_DIR=" + cfg.TasksDir,
				"BEADS_DIR=" + cfg.TasksDir,
				"PATH=" + strings.Join([]string{filepath.Dir(bin), "/opt/pi/bin", "/opt/claude/bin", "/opt/ts/bin", "/usr/local/bin", "/usr/bin", "/bin"}, ":"),
			}
			if !slices.Equal(drop["Environment"], wantEnv) {
				t.Errorf("drop-in Environment = %q, want %q", drop["Environment"], wantEnv)
			}

			// --no-start writes the files and reloads, nothing more.
			calls = nil
			if _, err := svc.installOn(p, cfg, unitDir, lookPath, recordingCtl(&calls, ""), true, func() (string, error) {
				t.Error("--no-start ran the before-start step")
				return "", nil
			}); err != nil {
				t.Fatal(err)
			}
			if want := [][]string{{"daemon-reload"}}; !slices.EqualFunc(calls, want, slices.Equal) {
				t.Errorf("--no-start calls = %v, want %v", calls, want)
			}

			// Uninstall keeps a drop-in it did not write.
			custom := filepath.Join(unitDir, svc.unit+".d", "50-env.conf")
			if err := os.WriteFile(custom, []byte("[Service]\nEnvironment=GH_TOKEN=x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			calls = nil
			lines, err := svc.uninstallOn(p, unitDir, recordingCtl(&calls, ""))
			if err != nil {
				t.Fatal(err)
			}
			if want := [][]string{{"disable", "--now", svc.unit}, {"daemon-reload"}}; !slices.EqualFunc(calls, want, slices.Equal) {
				t.Errorf("uninstall calls = %v, want %v", calls, want)
			}
			if want := []string{"systemctl --user disable --now " + svc.unit, "removed " + dropInPath, "removed " + unitPath, "systemctl --user daemon-reload"}; !slices.Equal(lines, want) {
				t.Errorf("uninstall lines = %q, want %q", lines, want)
			}
			if _, err := os.Stat(custom); err != nil {
				t.Errorf("uninstall removed a drop-in it did not write: %v", err)
			}
			// Again, with nothing left: only the reload.
			lines, err = svc.uninstallOn(p, unitDir, func(args ...string) error {
				if args[0] == "disable" {
					return errors.New("unit not loaded")
				}
				return nil
			})
			if err != nil || !slices.Equal(lines, []string{"systemctl --user daemon-reload"}) {
				t.Errorf("second uninstall = %q, %v", lines, err)
			}
		})
	}
}

// A step that fails leaves the unit directory as it was, and a fresh unit
// neither enabled nor running.
func TestSupervisedServiceInstallRollsBack(t *testing.T) {
	for _, fail := range []string{"daemon-reload", "enable", "restart", "before-start"} {
		t.Run(fail, func(t *testing.T) {
			home, unitDir, p := supervisedLinuxEnv(t)
			writeFakeInstalledBinary(t, home)
			var calls [][]string
			before := func() (string, error) { return "", nil }
			if fail == "before-start" {
				before = func() (string, error) { return "", errors.New("before-start failed") }
			}
			_, err := tickerService.installOn(p, standaloneTapConfig(), unitDir, fakeLookPath(nil), recordingCtl(&calls, fail), false, before)
			if err == nil || !strings.Contains(err.Error(), fail+" failed") {
				t.Fatalf("err = %v", err)
			}
			if entries, _ := os.ReadDir(unitDir); len(entries) != 0 {
				t.Errorf("a failed fresh install left %v", entries)
			}
			undone := fail != "daemon-reload"
			if got := slices.ContainsFunc(calls, func(c []string) bool { return slices.Equal(c, []string{"disable", "--now", tickerServiceUnit}) }); got != undone {
				t.Errorf("disable --now ran = %t, want %t: %v", got, undone, calls)
			}
		})
	}

	t.Run("a failed reinstall puts the previous files back", func(t *testing.T) {
		home, unitDir, p := supervisedLinuxEnv(t)
		writeFakeInstalledBinary(t, home)
		var calls [][]string
		if _, err := tickerService.installOn(p, standaloneTapConfig(), unitDir, fakeLookPath(map[string]string{"claude": "/old/bin/claude"}), recordingCtl(&calls, ""), false, nil); err != nil {
			t.Fatal(err)
		}
		dropInPath := filepath.Join(unitDir, tickerServiceUnit+".d", toolName+".conf")
		old, err := os.ReadFile(dropInPath)
		if err != nil {
			t.Fatal(err)
		}
		calls = nil
		if _, err := tickerService.installOn(p, standaloneTapConfig(), unitDir, fakeLookPath(map[string]string{"claude": "/new/bin/claude"}), recordingCtl(&calls, "restart"), false, nil); err == nil {
			t.Fatal("reinstall succeeded")
		}
		if now, _ := os.ReadFile(dropInPath); !bytes.Equal(now, old) {
			t.Errorf("drop-in after a failed reinstall:\n%s\nwant the previous one:\n%s", now, old)
		}
		if slices.ContainsFunc(calls, func(c []string) bool { return c[0] == "disable" }) {
			t.Errorf("a failed reinstall disabled the unit that was there: %v", calls)
		}
	})
}

func TestSupervisedServiceInstallUninstallDarwin(t *testing.T) {
	for _, tc := range []struct {
		svc     supervisedService
		args    []string
		timeout int
	}{
		{tapService, []string{"tap", "serve"}, 20},
		{tickerService, []string{"ticker", "run"}, 45},
	} {
		t.Run(tc.svc.cmd, func(t *testing.T) {
			tmp := t.TempDir()
			home := filepath.Join(tmp, "home")
			dir := filepath.Join(home, "Library", "LaunchAgents")
			p := platformEnv{
				goos:    "darwin",
				homeDir: func() (string, error) { return home, nil },
				getuid:  func() int { return 501 },
				getenv:  fakeEnv(map[string]string{"MISE_DATA_DIR": filepath.Join(home, "no-mise"), "QUARTERMASTER_STATE_DIR": "/tmp/qm state"}),
			}
			bin := writeFakeInstalledBinary(t, home)
			cfg := standaloneTapConfig()
			var calls [][]string
			beforeAt := -1
			res, err := tc.svc.installOn(p, cfg, dir, fakeLookPath(map[string]string{"claude": "/opt/claude/bin/claude"}), recordingCtl(&calls, ""), false, func() (string, error) {
				beforeAt = len(calls)
				return "", nil
			})
			if err != nil {
				t.Fatal(err)
			}
			target := "gui/501/" + tc.svc.label
			plistPath := filepath.Join(dir, tc.svc.label+".plist")
			if want := [][]string{{"bootout", target}, {"bootstrap", "gui/501", plistPath}}; !slices.EqualFunc(calls, want, slices.Equal) || beforeAt != 0 {
				t.Errorf("calls = %v (before-start at %d), want %v with before-start first", calls, beforeAt, want)
			}
			if strings.Contains(strings.Join(res.Notes, "\n"), "loginctl") {
				t.Errorf("macOS notes mention loginctl: %q", res.Notes)
			}
			raw, err := os.ReadFile(plistPath)
			if err != nil {
				t.Fatal(err)
			}
			plist := parsePlistDict(t, raw)
			if want := append([]string{bin}, tc.args...); !slices.Equal(plist["ProgramArguments"].([]string), want) {
				t.Errorf("ProgramArguments = %q, want %q", plist["ProgramArguments"], want)
			}
			// Restart on failure only, and leave the rest of the process
			// group, the workers, alone when the job stops.
			if keep, _ := plist["KeepAlive"].(map[string]any); keep["SuccessfulExit"] != false || len(keep) != 1 {
				t.Errorf("KeepAlive = %v", plist["KeepAlive"])
			}
			if plist["AbandonProcessGroup"] != true {
				t.Errorf("AbandonProcessGroup = %v, want true", plist["AbandonProcessGroup"])
			}
			if plist["Label"] != tc.svc.label || plist["RunAtLoad"] != true || plist["ExitTimeOut"] != tc.timeout {
				t.Errorf("Label, RunAtLoad, ExitTimeOut = %v, %v, %v", plist["Label"], plist["RunAtLoad"], plist["ExitTimeOut"])
			}
			env, _ := plist["EnvironmentVariables"].(map[string]any)
			if env["BEADS_DIR"] != cfg.TasksDir || env["QUARTERMASTER_STATE_DIR"] != "/tmp/qm state" || !strings.Contains(fmt.Sprint(env["PATH"]), "/opt/claude/bin") {
				t.Errorf("EnvironmentVariables = %v", env)
			}
			if _, marked := env[tapSupervisedEnv]; marked != (tc.svc.cmd == "tap") {
				t.Errorf("%s set = %v, want it on the tap service only", tapSupervisedEnv, marked)
			}
			if want := filepath.Join(home, "Library", "Logs", tc.svc.logName); plist["StandardOutPath"] != want || plist["StandardErrorPath"] != want {
				t.Errorf("log paths = %v, %v, want %s", plist["StandardOutPath"], plist["StandardErrorPath"], want)
			}

			m := serviceManager{svc: tc.svc, p: p.withDefaults(), ctl: recordingCtl(&calls, "")}
			m.p.homeDir = p.homeDir
			calls = nil
			if err := m.stop(); err != nil {
				t.Fatal(err)
			}
			if err := m.start(); err != nil {
				t.Fatal(err)
			}
			if want := [][]string{{"bootout", target}, {"bootout", target}, {"bootstrap", "gui/501", plistPath}}; !slices.EqualFunc(calls, want, slices.Equal) {
				t.Errorf("stop then start = %v, want %v", calls, want)
			}

			calls = nil
			lines, err := tc.svc.uninstallOn(p, dir, recordingCtl(&calls, ""))
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"launchctl bootout " + target, "removed " + plistPath}; !slices.Equal(lines, want) {
				t.Errorf("uninstall lines = %q, want %q", lines, want)
			}
		})
	}
}

func TestServiceManagerState(t *testing.T) {
	var got []string
	p := platformEnv{goos: "linux", getuid: func() int { return 501 }}
	answer := func(out string, err error) platformEnv {
		p.runCmd = func(_ context.Context, name string, args ...string) ([]byte, error) {
			got = append([]string{name}, args...)
			return []byte(out), err
		}
		return p.withDefaults()
	}
	m := serviceManager{svc: tickerService, p: answer("MainPID=4242\nActiveState=active\n", nil)}
	if st := m.state(); st != (serviceState{Known: true, Active: "active", PID: 4242}) {
		t.Errorf("systemd state = %+v", st)
	}
	if want := []string{"systemctl", "--user", "show", tickerServiceUnit, "--property=ActiveState,MainPID"}; !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
	m.p = answer("", errors.New("Failed to connect to bus"))
	if st := m.state(); st.Known {
		t.Errorf("an unreachable service manager is known: %+v", st)
	}

	p.goos = "darwin"
	m.p = answer("gui/501/"+launchdTickerLabel+" = {\n\tactive count = 1\n\tstate = running\n\tpid = 77\n}\n", nil)
	if st := m.state(); st != (serviceState{Known: true, Active: "running", PID: 77}) {
		t.Errorf("launchd state = %+v", st)
	}
	if want := []string{"launchctl", "print", "gui/501/" + launchdTickerLabel}; !slices.Equal(got, want) {
		t.Errorf("ran %q, want %q", got, want)
	}
	m.p = answer("Could not find service", errors.New("exit status 113"))
	if st := m.state(); st != (serviceState{Known: true, Active: "inactive"}) {
		t.Errorf("launchd state of a job not loaded = %+v", st)
	}
	// bootout fails for a job that is not loaded, which is already stopped;
	// a failed bootout of a loaded job is still a failure.
	m.ctl = func(...string) error { return errors.New("Boot-out failed: 3: No such process") }
	if err := m.stop(); err != nil {
		t.Errorf("stopping a job launchd has not loaded: %v", err)
	}
	m.p = answer("state = running\npid = 77\n", nil)
	if err := m.stop(); err == nil {
		t.Error("a failed bootout of a loaded job was reported as stopped")
	}
}

// install refuses unless the config hands the server to the service: with
// either key unset a second server would end up on the listener, or none.
func TestTapServiceInstallRefusals(t *testing.T) {
	home, _, p := supervisedLinuxEnv(t)
	writeFakeInstalledBinary(t, home)
	xdg := filepath.Join(home, ".config")
	p.getenv = fakeEnv(map[string]string{"XDG_CONFIG_HOME": xdg, "MISE_DATA_DIR": filepath.Join(home, "no-mise")})
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	for _, tc := range []struct {
		name                string
		enabled, standalone bool
		want                string
	}{
		{"both unset", false, false, "[tap] is off"},
		{"enabled only", true, false, "[tap] standalone is false"},
		{"standalone only", false, true, "[tap] enabled is false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := standaloneTapConfig()
			cfg.Tap.Enabled, cfg.Tap.Standalone = tc.enabled, tc.standalone
			for _, args := range [][]string{{"install"}, {"install", "--no-start"}, {"install", "--json"}} {
				var calls [][]string
				var out bytes.Buffer
				err := tapServiceCmdOn(p, commandEnv{Cfg: cfg, Stdout: &out}, args, fakeLookPath(nil), recordingCtl(&calls, ""))
				if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "config.toml") {
					t.Errorf("%v: err = %v, want one naming %q and config.toml", args, err, tc.want)
				}
				if len(calls) != 0 || out.Len() != 0 {
					t.Errorf("%v: a refused install ran %v and printed %q", args, calls, out.String())
				}
			}
			if _, err := os.Stat(filepath.Join(xdg, "systemd")); !os.IsNotExist(err) {
				t.Errorf("a refused install wrote under %s: %v", xdg, err)
			}
		})
	}

	t.Run("both set installs", func(t *testing.T) {
		var calls [][]string
		var out bytes.Buffer
		if err := tapServiceCmdOn(p, commandEnv{Cfg: standaloneTapConfig(), Stdout: &out}, []string{"install", "--json"}, fakeLookPath(nil), recordingCtl(&calls, "")); err != nil {
			t.Fatal(err)
		}
		if want := [][]string{{"daemon-reload"}, {"enable", tapServiceUnit}, {"reset-failed", tapServiceUnit}, {"restart", tapServiceUnit}}; !slices.EqualFunc(calls, want, slices.Equal) {
			t.Errorf("calls = %v, want %v", calls, want)
		}
		var got struct {
			OK      bool     `json:"ok"`
			Actions []string `json:"actions"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || !got.OK || len(got.Actions) != 5 {
			t.Errorf("--json output %q: %v", out.String(), err)
		}
		if !tapService.installedOn(p) {
			t.Error("the service is not installed after install")
		}
	})
}

// Under the tap service a failed `tap serve` is restarted every few seconds
// for good, so with [tap] off it exits cleanly and the service stays
// stopped. From a shell it still fails.
func TestTapServeWithTapsOffUnderService(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := Config{}
	t.Setenv(tapSupervisedEnv, "")
	if err := tapCmd(cfg, promptEnv{cfg: cfg}, []string{"serve"}); err == nil || !strings.Contains(err.Error(), "approval taps are off") {
		t.Fatalf("tap serve from a shell with [tap] off = %v, want a refusal", err)
	}
	t.Setenv(tapSupervisedEnv, "1")
	if err := tapCmd(cfg, promptEnv{cfg: cfg}, []string{"serve"}); err != nil {
		t.Fatalf("supervised tap serve with [tap] off = %v, want a clean exit", err)
	}
	// Without standalone the ticker serves the web server, so the service
	// stops instead of fighting it for the listener.
	cfg.Tap.Enabled = true
	if err := tapCmd(cfg, promptEnv{cfg: cfg}, []string{"serve"}); err != nil {
		t.Fatalf("supervised tap serve without standalone = %v, want a clean exit", err)
	}
	supervised := fakeEnv(map[string]string{tapSupervisedEnv: "1"})
	for _, tc := range []struct {
		enabled, standalone bool
		getenv              func(string) string
		want                string
	}{
		{false, false, supervised, "enabled is false"},
		{false, true, supervised, "enabled is false"},
		{true, false, supervised, "standalone is false"},
		{true, true, supervised, ""},
		{false, false, fakeEnv(nil), ""},
		{true, false, fakeEnv(nil), ""},
	} {
		c := Config{Tap: TapConfig{Enabled: tc.enabled, Standalone: tc.standalone}}
		if got := tapServiceIdleReason(c, tc.getenv); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("tapServiceIdleReason(enabled=%v, standalone=%v) = %q, want %q", tc.enabled, tc.standalone, got, tc.want)
		}
	}
}

func TestTapServiceStatus(t *testing.T) {
	home, _, p := supervisedLinuxEnv(t)
	xdg := filepath.Join(home, ".config")
	p.getenv = fakeEnv(map[string]string{"XDG_CONFIG_HOME": xdg})
	asked := 0
	p.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		asked++
		return []byte("ActiveState=active\nMainPID=321\n"), nil
	}
	status := func(enabled, standalone bool) (tapServiceStatus, string) {
		cfg := standaloneTapConfig()
		cfg.Tap.Enabled, cfg.Tap.Standalone = enabled, standalone
		var out bytes.Buffer
		if err := tapServiceCmdOn(p, commandEnv{Cfg: cfg, Stdout: &out}, []string{"status"}, nil, func(...string) error {
			t.Error("status changed the service")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return tapServiceStatusOn(p, cfg), out.String()
	}

	// Not installed: the service manager is not asked.
	st, out := status(true, false)
	if !st.Agrees || st.Installed || len(st.Warnings) != 0 || asked != 0 {
		t.Errorf("in-ticker default: %+v (asked %d)", st, asked)
	}
	if want := tapServiceUnit + ": not installed\n[tap] enabled = true, standalone = false: the ticker serves the web server\n"; out != want {
		t.Errorf("status = %q, want %q", out, want)
	}
	if st, _ = status(false, false); !st.Agrees || len(st.Warnings) != 0 {
		t.Errorf("taps off: %+v", st)
	}
	st, out = status(true, true)
	if st.Agrees || !strings.Contains(out, "warning: [tap] standalone is true but the service is not installed") {
		t.Errorf("standalone without the service: %+v\n%s", st, out)
	}

	unitPath := filepath.Join(xdg, "systemd", "user", tapServiceUnit)
	if err := writeAtomic(unitPath, []byte("[Unit]\n")); err != nil {
		t.Fatal(err)
	}
	st, out = status(true, true)
	if !st.Agrees || !st.Installed || st.Active != "active" || st.PID != 321 || len(st.Warnings) != 0 {
		t.Errorf("standalone with the service: %+v", st)
	}
	if want := tapServiceUnit + ": installed, active (pid 321)\n[tap] enabled = true, standalone = true: the web server runs as its own service\n"; out != want {
		t.Errorf("status = %q, want %q", out, want)
	}
	st, out = status(true, false)
	if st.Agrees || !strings.Contains(out, "warning: [tap] standalone is false") || !strings.Contains(out, "fight for the listener") {
		t.Errorf("service without standalone: %+v\n%s", st, out)
	}
	st, out = status(false, true)
	if st.Agrees || !strings.Contains(out, "warning: [tap] enabled is false") {
		t.Errorf("service with taps off: %+v\n%s", st, out)
	}

	var js bytes.Buffer
	if err := tapServiceCmdOn(p, commandEnv{Cfg: standaloneTapConfig(), Stdout: &js}, []string{"status", "--json"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	var got tapServiceStatus
	if err := json.Unmarshal(js.Bytes(), &got); err != nil || !got.Installed || !got.Agrees || got.Service != tapServiceUnit || got.PID != 321 {
		t.Errorf("--json status %q: %v", js.String(), err)
	}
}

// The ticker keeps the web server out of its process only when [tap]
// standalone is set, and says so once.
func TestTickerTapServerStandalone(t *testing.T) {
	for _, tc := range []struct {
		name                string
		enabled, standalone bool
		startErr            error
		wantStart           bool
		wantLog             string
	}{
		{name: "taps off", wantLog: ""},
		{name: "taps off, standalone set", standalone: true},
		{name: "in the ticker", enabled: true, wantStart: true},
		{name: "in the ticker, bind failed", enabled: true, startErr: errors.New("no tailnet"), wantStart: true, wantLog: "tap: no tailnet (approval taps unavailable)"},
		{name: "standalone", enabled: true, standalone: true, wantLog: "tap: [tap] standalone is set: the web server runs as its own service (" + tapServiceUnit + "), not in the ticker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.Tap.Enabled, cfg.Tap.Standalone = tc.enabled, tc.standalone
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			starts := 0
			var logs []string
			got := tickerTapServer(cfg, func() (net.Listener, error) {
				starts++
				if tc.startErr != nil {
					return nil, tc.startErr
				}
				return ln, nil
			}, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
			if (starts == 1) != tc.wantStart || starts > 1 {
				t.Errorf("started the server %d times, want start = %t", starts, tc.wantStart)
			}
			if wantLn := tc.wantStart && tc.startErr == nil; (got != nil) != wantLn {
				t.Errorf("listener = %v, want one = %t", got, wantLn)
			}
			var wantLogs []string
			if tc.wantLog != "" {
				wantLogs = []string{tc.wantLog}
			}
			if !slices.Equal(logs, wantLogs) {
				t.Errorf("logged %q, want %q", logs, wantLogs)
			}
		})
	}
}

// fakeTickerUnit puts the ticker under a service manager that records what
// it is asked. state is what the manager reports as the unit's main pid.
func fakeTickerUnit(t *testing.T, onCtl func(args []string), mainPID func() int) *[][]string {
	t.Helper()
	var calls [][]string
	p := platformEnv{goos: "linux", runCmd: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("ActiveState=active\nMainPID=" + strconv.Itoa(mainPID()) + "\n"), nil
	}}
	m := &serviceManager{svc: tickerService, p: p.withDefaults(), ctl: func(args ...string) error {
		calls = append(calls, slices.Clone(args))
		onCtl(args)
		return nil
	}}
	prevUnit, prevWait := tickerUnit, tickerUnitStartWait
	tickerUnit, tickerUnitStartWait = func() *serviceManager { return m }, 0
	t.Cleanup(func() { tickerUnit, tickerUnitStartWait = prevUnit, prevWait })
	return &calls
}

// writeTickerFiles makes pid the running ticker, as tickerRun records itself.
func writeTickerFiles(t *testing.T, cfg Config, pid int) {
	t.Helper()
	for path, body := range map[string]string{pidPath(): strconv.Itoa(pid), socketFile(): cfg.coordSocket(), nameFile(): tickerName} {
		if err := writeAtomic(path, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
}

// startFakeTicker runs a process the ticker's pid check takes for a detached
// `quartermaster ticker run`, and returns its pid and a channel closed when
// it has exited.
func startFakeTicker(t *testing.T) (int, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "read line; :", toolName, "ticker", "run")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = stdin.Close()
		<-done
	})
	if !isTicker(cmd.Process.Pid) {
		t.Fatalf("the fake ticker (pid %d) does not pass for one", cmd.Process.Pid)
	}
	return cmd.Process.Pid, done
}

func exited(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

// With the ticker unit installed, start and stop go through the service
// manager: no detached ticker is started and no pid is signalled.
func TestTickerStartStopThroughService(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	self := os.Getpid()
	calls := fakeTickerUnit(t, func(args []string) {
		switch args[0] {
		case "start":
			writeTickerFiles(t, cfg, self)
		case "stop":
			_ = os.Remove(pidPath())
		}
	}, func() int { return self })

	out := captureStdout(t, func() {
		if err := tickerStart(cfg); err != nil {
			t.Errorf("start: %v", err)
		}
	})
	if want := fmt.Sprintf("ticker started (pid %d) by %s, log %s\n", self, tickerServiceUnit, logPath()); out != want {
		t.Errorf("start printed %q, want %q", out, want)
	}
	// Already running under the service: nothing to do.
	out = captureStdout(t, func() {
		if err := tickerStart(cfg); err != nil {
			t.Errorf("second start: %v", err)
		}
	})
	if want := fmt.Sprintf("ticker already running (pid %d)\n", self); out != want {
		t.Errorf("second start printed %q, want %q", out, want)
	}
	status := captureStdout(t, func() { tickerStatus(cfg) })
	if !strings.Contains(status, fmt.Sprintf("ticker running (pid %d)", self)) || !strings.Contains(status, "supervised by "+tickerServiceUnit+"\n") {
		t.Errorf("status = %q", status)
	}
	out = captureStdout(t, func() {
		if err := tickerStop(); err != nil {
			t.Errorf("stop: %v", err)
		}
	})
	if want := fmt.Sprintf("ticker stopped (pid %d) by %s\n", self, tickerServiceUnit); out != want {
		t.Errorf("stop printed %q, want %q", out, want)
	}
	// Stopping again still tells the service manager, which may hold a
	// restart of a ticker that failed.
	out = captureStdout(t, func() {
		if err := tickerStop(); err != nil {
			t.Errorf("second stop: %v", err)
		}
	})
	if out != "ticker not running\n" {
		t.Errorf("second stop printed %q", out)
	}
	if want := [][]string{{"reset-failed", tickerServiceUnit}, {"start", tickerServiceUnit}, {"stop", tickerServiceUnit}, {"stop", tickerServiceUnit}}; !slices.EqualFunc(*calls, want, slices.Equal) {
		t.Errorf("service manager calls = %v, want %v", *calls, want)
	}
	status = captureStdout(t, func() { tickerStatus(cfg) })
	if want := "ticker not running\n" + tickerServiceUnit + " is installed; `quartermaster ticker start` starts it\n"; status != want {
		t.Errorf("status = %q, want %q", status, want)
	}

	// A service manager that starts nothing is an error, not a detached ticker.
	*calls = nil
	tickerUnit().ctl = func(args ...string) error {
		*calls = append(*calls, slices.Clone(args))
		return nil
	}
	if err := tickerStart(cfg); err == nil || !strings.Contains(err.Error(), "the ticker is not running") || !strings.Contains(err.Error(), "journalctl --user -u "+tickerServiceUnit) {
		t.Errorf("start with nothing started: %v", err)
	}
	if runningPID() != 0 || !slices.EqualFunc(*calls, [][]string{{"reset-failed", tickerServiceUnit}, {"start", tickerServiceUnit}}, slices.Equal) {
		t.Errorf("a ticker runs (pid %d) after the service manager started none; calls %v", runningPID(), *calls)
	}

	// With no ticker running and a service manager that cannot be reached,
	// the unit may still be waiting to restart one: the stop is not
	// reported as done.
	tickerUnit().ctl = func(...string) error { return errors.New("Failed to connect to bus") }
	if err := tickerStop(); err == nil || !strings.Contains(err.Error(), "could not be stopped") || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Errorf("stop with an unreachable service manager and no ticker: %v", err)
	}
}

// A ticker left running detached is stopped and started again under the
// service, so there is never one beside the service's.
func TestTickerStartMovesDetachedTickerUnderService(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	detached, done := startFakeTicker(t)
	writeTickerFiles(t, cfg, detached)
	self := os.Getpid()
	calls := fakeTickerUnit(t, func(args []string) {
		if args[0] == "start" {
			if !exited(done) {
				t.Error("the service was started while the detached ticker still ran")
			}
			writeTickerFiles(t, cfg, self)
		}
	}, func() int { return 0 })

	status := captureStdout(t, func() { tickerStatus(cfg) })
	if !strings.Contains(status, "warning: "+tickerServiceUnit+" is installed but this ticker runs outside it") {
		t.Errorf("status = %q", status)
	}
	out := captureStdout(t, func() {
		if err := tickerStart(cfg); err != nil {
			t.Errorf("start: %v", err)
		}
	})
	want := fmt.Sprintf("ticker (pid %d) runs outside %s; restarting it under the service\nticker stopped (pid %d)\nticker started (pid %d) by %s, log %s\n",
		detached, tickerServiceUnit, detached, self, tickerServiceUnit, logPath())
	if out != want {
		t.Errorf("start printed %q, want %q", out, want)
	}
	if want := [][]string{{"stop", tickerServiceUnit}, {"reset-failed", tickerServiceUnit}, {"start", tickerServiceUnit}}; !slices.EqualFunc(*calls, want, slices.Equal) {
		t.Errorf("service manager calls = %v, want %v", *calls, want)
	}
}

// install hands a detached ticker over the same way, and leaves the
// service's own to the restart.
func TestTickerServiceInstallHandsOver(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	home, _, p := supervisedLinuxEnv(t)
	writeFakeInstalledBinary(t, home)
	p.getenv = fakeEnv(map[string]string{"XDG_CONFIG_HOME": filepath.Join(home, ".config"), "MISE_DATA_DIR": filepath.Join(home, "no-mise")})
	mainPID := 0
	p.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("ActiveState=active\nMainPID=" + strconv.Itoa(mainPID) + "\n"), nil
	}
	cfg := defaultConfig()
	detached, done := startFakeTicker(t)
	writeTickerFiles(t, cfg, detached)

	var calls [][]string
	var out bytes.Buffer
	ctl := func(args ...string) error {
		calls = append(calls, slices.Clone(args))
		if args[0] == "restart" && !exited(done) {
			t.Error("the service was started while the detached ticker still ran")
		}
		return nil
	}
	// Everything install says goes to its own output, so --json stays JSON.
	stdout := captureStdout(t, func() {
		if err := tickerServiceCmdOn(p, commandEnv{Cfg: cfg, Stdout: &out}, []string{"install", "--json"}, fakeLookPath(nil), ctl); err != nil {
			t.Errorf("install: %v", err)
		}
	})
	if stdout != "" {
		t.Errorf("install wrote %q past its output", stdout)
	}
	if want := [][]string{{"daemon-reload"}, {"enable", tickerServiceUnit}, {"reset-failed", tickerServiceUnit}, {"restart", tickerServiceUnit}}; !slices.EqualFunc(calls, want, slices.Equal) {
		t.Errorf("calls = %v, want %v", calls, want)
	}
	var installed struct {
		Actions []string `json:"actions"`
	}
	if err := json.Unmarshal(out.Bytes(), &installed); err != nil {
		t.Fatalf("install --json output %q: %v", out.String(), err)
	}
	stop := slices.Index(installed.Actions, fmt.Sprintf("stopped the detached ticker (pid %d)", detached))
	if stop < 0 || stop+1 >= len(installed.Actions) || installed.Actions[stop+1] != "systemctl --user restart "+tickerServiceUnit {
		t.Errorf("install actions = %q, want the detached ticker stopped right before the restart", installed.Actions)
	}

	// The service's own ticker is not signalled: the restart replaces it.
	self := os.Getpid()
	writeTickerFiles(t, cfg, self)
	mainPID = self
	calls = nil
	if err := tickerServiceCmdOn(p, commandEnv{Cfg: cfg, Stdout: &out}, []string{"install"}, fakeLookPath(nil), ctl); err != nil {
		t.Fatalf("reinstall: %v", err)
	}
	if len(calls) != 4 {
		t.Errorf("reinstall calls = %v", calls)
	}

	var st bytes.Buffer
	if err := tickerServiceCmdOn(p, commandEnv{Cfg: cfg, Stdout: &st}, []string{"status"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%s: installed, active (pid %d)\nticker running (pid %d), supervised by the service\n", tickerServiceUnit, self, self); st.String() != want {
		t.Errorf("status = %q, want %q", st.String(), want)
	}
}

// Without the unit nothing reaches a service manager: stop signals the pid
// file's ticker as it always has.
func TestTickerStopWithoutServiceUnchanged(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if unit := tickerUnit(); unit != nil {
		t.Fatalf("a ticker unit is installed in a fresh config home: %+v", unit.svc)
	}
	cfg := defaultConfig()

	if out := captureStdout(t, func() {
		if err := tickerStop(); err != nil {
			t.Errorf("stop: %v", err)
		}
	}); out != "ticker not running\n" {
		t.Errorf("stop printed %q", out)
	}
	if out := captureStdout(t, func() { tickerStatus(cfg) }); out != "ticker not running\n" {
		t.Errorf("status printed %q", out)
	}

	detached, done := startFakeTicker(t)
	writeTickerFiles(t, cfg, detached)
	if out := captureStdout(t, func() {
		if err := tickerStart(cfg); err != nil {
			t.Errorf("start: %v", err)
		}
	}); out != fmt.Sprintf("ticker already running (pid %d)\n", detached) {
		t.Errorf("start printed %q", out)
	}
	if out := captureStdout(t, func() {
		if err := tickerStop(); err != nil {
			t.Errorf("stop: %v", err)
		}
	}); out != fmt.Sprintf("ticker stopped (pid %d)\n", detached) {
		t.Errorf("stop printed %q", out)
	}
	if !exited(done) {
		t.Error("the detached ticker still runs")
	}

	// The unit file is what turns the service manager on.
	if err := writeAtomic(filepath.Join(xdg, "systemd", "user", tickerServiceUnit), []byte("[Unit]\n")); err != nil {
		t.Fatal(err)
	}
	if defaultPlatform.withDefaults().goos == "linux" {
		if unit := tickerUnit(); unit == nil || unit.name() != tickerServiceUnit {
			t.Errorf("tickerUnit() = %+v with the unit file in place", unit)
		}
	}
}

// The service subcommands come from the registry, ahead of the built-in tap
// and ticker subcommands, which answer as before.
func TestSupervisedServiceCommandsRegistered(t *testing.T) {
	cmdRegistryConfig(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, parent := range []string{cmdParentTap, cmdParentTicker} {
		if _, ok := lookupSubcommand(parent, []string{"service"}); !ok {
			t.Errorf("%s service is not registered", parent)
		}
	}
	help := captureStdout(t, func() {
		for _, args := range [][]string{{"tap", "service"}, {"ticker", "service", "install", "--help"}} {
			if err := run(args); err != nil {
				t.Errorf("run(%q): %v", args, err)
			}
		}
	})
	if help != tapServiceUsage+tickerServiceUsage {
		t.Errorf("usage printed:\n%s", help)
	}
	for _, want := range []string{"KillMode=process", "service's\nenvironment", "Run install\nagain to refresh it"} {
		if !strings.Contains(tickerServiceUsage, want) {
			t.Errorf("ticker service usage lacks %q", want)
		}
	}
	status := captureStdout(t, func() {
		if err := run([]string{"ticker", "service", "status"}); err != nil {
			t.Errorf("ticker service status: %v", err)
		}
	})
	if want := tickerService.manager(defaultPlatform).name() + ": not installed\nticker not running\n"; status != want {
		t.Errorf("ticker service status = %q, want %q", status, want)
	}
	if err := run([]string{"tap", "service", "install"}); err == nil || !strings.Contains(err.Error(), "[tap] is off") {
		t.Errorf("tap service install with [tap] off: %v", err)
	}
	if err := run([]string{"tap", "service", "bogus"}); err == nil || !strings.Contains(err.Error(), "usage: quartermaster tap service") {
		t.Errorf("tap service bogus: %v", err)
	}
	if err := run([]string{"tap", "bogus"}); err == nil || err.Error() != `unknown tap command "bogus" (links, url, serve, passkey, or service)` {
		t.Errorf("tap bogus: %v", err)
	}
	if err := run([]string{"ticker", "bogus"}); err == nil || err.Error() != `unknown ticker command "bogus"` {
		t.Errorf("ticker bogus: %v", err)
	}
	if err := run([]string{"ticker"}); err == nil || err.Error() != "usage: quartermaster ticker run|start|stop|status|notifications|service" {
		t.Errorf("ticker: %v", err)
	}
}

func TestTapStandaloneConfigKey(t *testing.T) {
	if defaultConfig().Tap.Standalone {
		t.Fatal("[tap] standalone defaults to true")
	}
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	setTasksDirEnv(t, filepath.Join(dir, ".beads"))
	path := filepath.Join(dir, "config.toml")
	write := func(tap string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("repo = \"/tmp/repo\"\n\n[tap]\nenabled = true\ndevices = [\"phone\"]\n"+tap), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	if cfg, err := loadConfig(); err != nil || !cfg.Tap.Enabled || cfg.Tap.Standalone {
		t.Fatalf("without the key: [tap] = %+v, %v", cfg.Tap, err)
	}
	write("standalone = true\n")
	if cfg, err := loadConfig(); err != nil || !cfg.Tap.Standalone {
		t.Fatalf("with the key: [tap] = %+v, %v", cfg.Tap, err)
	}
	// The policy a running server re-reads on every request takes the key
	// too: a standalone server reads [tap] exactly as one in the ticker does.
	tap, err := liveTapConfigLoader(path)()
	if err != nil || !tap.Enabled || !tap.Standalone || !slices.Equal(tap.Devices, []string{"phone"}) {
		t.Fatalf("live [tap] = %+v, %v", tap, err)
	}
}

// A detached ticker stopped for a handover that then fails is not left
// stopped without a word.
func TestTickerServiceInstallFailedHandover(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	home, _, p := supervisedLinuxEnv(t)
	writeFakeInstalledBinary(t, home)
	xdg := filepath.Join(home, ".config")
	p.getenv = fakeEnv(map[string]string{"XDG_CONFIG_HOME": xdg, "MISE_DATA_DIR": filepath.Join(home, "no-mise")})
	p.runCmd = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("ActiveState=inactive\nMainPID=0\n"), nil
	}
	cfg := defaultConfig()
	detached, done := startFakeTicker(t)
	writeTickerFiles(t, cfg, detached)

	var calls [][]string
	var out bytes.Buffer
	err := tickerServiceCmdOn(p, commandEnv{Cfg: cfg, Stdout: &out}, []string{"install"}, fakeLookPath(nil), recordingCtl(&calls, "restart"))
	if err == nil || !strings.Contains(err.Error(), "restart failed") || !strings.Contains(err.Error(), fmt.Sprintf("the detached ticker (pid %d) was stopped", detached)) || !strings.Contains(err.Error(), "`quartermaster ticker start`") {
		t.Fatalf("err = %v", err)
	}
	if !exited(done) {
		t.Error("the detached ticker still runs")
	}
	// The unit is gone again, so that ticker start is a detached one.
	if tickerService.installedOn(p) || out.Len() != 0 {
		t.Errorf("a failed install left the unit installed, or printed %q", out.String())
	}
}
