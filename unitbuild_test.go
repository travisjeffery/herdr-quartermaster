package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSameBuild(t *testing.T) {
	clean := &binaryBuild{Revision: "aaaaaaaaaaaa"}
	for _, c := range []struct {
		name        string
		a, b        *binaryBuild
		same, known bool
	}{
		{"same clean revision", clean, &binaryBuild{Revision: "aaaaaaaaaaaa"}, true, true},
		{"other revision", clean, &binaryBuild{Revision: "bbbbbbbbbbbb"}, false, true},
		{"other revision, dirty", clean, &binaryBuild{Revision: "bbbbbbbbbbbb", Modified: true}, false, true},
		{"same revision, dirty", clean, &binaryBuild{Revision: "aaaaaaaaaaaa", Modified: true}, false, false},
		{"unstamped", clean, &binaryBuild{}, false, false},
		{"none recorded", nil, clean, false, false},
	} {
		if same, known := sameBuild(c.a, c.b); same != c.same || known != c.known {
			t.Errorf("%s: sameBuild = %v, %v; want %v, %v", c.name, same, known, c.same, c.known)
		}
	}
	if s := (&binaryBuild{Revision: "0123456789abcdef", Modified: true}).short(); s != "0123456+dirty" {
		t.Errorf("short = %q", s)
	}
	if s := (*binaryBuild)(nil).short(); s != "unknown build" {
		t.Errorf("nil short = %q", s)
	}
}

func installedAt(t *testing.T, path string) installedBuild {
	t.Helper()
	old := installedQuartermasterPath
	installedQuartermasterPath = func() (string, error) { return path, nil }
	t.Cleanup(func() { installedQuartermasterPath = old })
	return loadInstalledBinary()
}

func TestCheckProcessBuildCurrent(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/exe is Linux's")
	}
	in := installedAt(t, selfBinary(t))
	u := checkProcessBuild(os.Getpid(), in, nil)
	if u.State != unitBuildCurrent || u.Replaced || u.Running == nil || u.Running.GoVersion == "" || u.Exe != in.Path {
		t.Fatalf("this process against its own binary = %+v", u)
	}
}

// TestUnitBuildSleeper is not a test: re-run with QM_UNITBUILD_SLEEPER=1 it
// stands for a long-running unit, until SIGTERM or a minute passes.
func TestUnitBuildSleeper(t *testing.T) {
	if os.Getenv("QM_UNITBUILD_SLEEPER") != "1" {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	select {
	case <-ctx.Done():
	case <-time.After(time.Minute):
	}
	stop()
	removeChildTestHome()
	os.Exit(0)
}

// startCopy runs a copy of this test binary from dir, as a unit runs the
// installed binary, until the test ends. (Not a copy of sleep: a multi-call
// coreutils binary named quartermaster exits at once.)
func startCopy(t *testing.T, dir string) (string, *exec.Cmd) {
	t.Helper()
	bin := filepath.Join(dir, "quartermaster")
	copyFile(t, selfBinary(t), bin)
	cmd := exec.Command(bin, "-test.run=^TestUnitBuildSleeper$")
	cmd.Env = append(os.Environ(), "QM_UNITBUILD_SLEEPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Signal(syscall.SIGTERM); _ = cmd.Wait() })
	// Wait for the exec, so /proc/<pid>/exe is the copy and not the test.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if exe, _, _, err := processExe(cmd.Process.Pid); err == nil && exe == bin {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the copy did not start")
		}
	}
	return bin, cmd
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatal(err)
	}
}

// An install replaces the binary a running unit started from: the unit then
// runs an old build, and says so.
func TestCheckProcessBuildReplacedByInstall(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/exe is Linux's")
	}
	bin, cmd := startCopy(t, t.TempDir())
	in := installedAt(t, bin)
	if u := checkProcessBuild(cmd.Process.Pid, in, nil); u.State != unitBuildCurrent {
		t.Fatalf("before the install = %+v, want current", u)
	}
	copyFile(t, selfBinary(t), bin) // the install: a new file renamed over the old
	in = installedAt(t, bin)
	u := checkProcessBuild(cmd.Process.Pid, in, nil)
	if !u.stale() || !u.Replaced || u.Exe != bin || !strings.Contains(u.Detail, "which an install has replaced with") || u.Installed == nil || u.Installed.GoVersion == "" {
		t.Fatalf("after the install = %+v", u)
	}
}

func TestCheckProcessBuildOtherBinary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/exe is Linux's")
	}
	_, cmd := startCopy(t, t.TempDir())
	in := installedAt(t, selfBinary(t))
	u := checkProcessBuild(cmd.Process.Pid, in, nil)
	if !u.stale() || u.Replaced || !strings.Contains(u.Detail, "not the installed "+in.Path) {
		t.Fatalf("a unit running another binary = %+v", u)
	}
}

// Where /proc can't say (a process gone, or another OS), a recorded build is
// compared by revision.
func TestCheckProcessBuildRecordedFallback(t *testing.T) {
	in := installedBuild{Path: "/opt/qm", Build: &binaryBuild{Revision: "bbbbbbbbbbbb"}}
	in.info, _ = os.Stat(selfBinary(t))
	pid := deadPID(t)
	if u := checkProcessBuild(pid, in, &binaryBuild{Revision: "aaaaaaaaaaaa"}); !u.stale() || !strings.Contains(u.Detail, "aaaaaaa") {
		t.Fatalf("an older recorded build = %+v", u)
	}
	if u := checkProcessBuild(pid, in, &binaryBuild{Revision: "bbbbbbbbbbbb"}); u.State != unitBuildCurrent {
		t.Fatalf("the installed revision recorded = %+v", u)
	}
	if u := checkProcessBuild(pid, in, nil); u.State != unitBuildUnknown || u.Detail == "" {
		t.Fatalf("nothing recorded = %+v", u)
	}
	in.err = errors.New("gone")
	if u := checkProcessBuild(os.Getpid(), in, nil); u.State != unitBuildUnknown || !strings.Contains(u.Detail, "can't be read") {
		t.Fatalf("an unreadable install = %+v", u)
	}
}

// fakeUnits replaces the unit listing with units, each run by this process
// against an installed binary that is this test binary.
func fakeUnits(t *testing.T, units func() []quartermasterUnit) {
	t.Helper()
	installedAt(t, selfBinary(t))
	old := listQuartermasterUnits
	listQuartermasterUnits = func(Config) []quartermasterUnit { return units() }
	t.Cleanup(func() { listQuartermasterUnits = old })
}

func TestUnitsCmd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/exe is Linux's")
	}
	_, other := startCopy(t, t.TempDir())
	fakeUnits(t, func() []quartermasterUnit {
		return []quartermasterUnit{
			{Name: "ticker", Service: "quartermaster-ticker.service", PID: os.Getpid(), Restart: "quartermaster ticker stop && quartermaster ticker start", Auto: true},
			{Name: "desk daemon", PID: other.Process.Pid, Restart: "systemctl --user restart quartermaster-desk-daemon.service (between turns)"},
		}
	})
	var out strings.Builder
	env := commandEnv{Stdout: &out, Getenv: func(string) string { return "" }}
	if err := unitsCmd(env, nil); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	// The stale unit keeps its detail and restart command; the healthy one
	// collapses into a line, and pids stay in --json.
	for _, want := range []string{
		"1 of 2 running units run an old build: desk daemon",
		"desk daemon: runs an OLD BUILD: it runs ",
		"restart it with `systemctl --user restart quartermaster-desk-daemon.service (between turns)`",
		"on the installed build: ticker",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("units output lacks %q:\n%s", want, text)
		}
	}

	out.Reset()
	if err := unitsCmd(env, []string{"--stale"}); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(out.String()), "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], "desk daemon") {
		t.Fatalf("units --stale = %q", out.String())
	}

	out.Reset()
	if err := unitsCmd(env, []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Installed struct {
			Path  string       `json:"path"`
			Build *binaryBuild `json:"build"`
		} `json:"installed"`
		Units []struct {
			Name  string    `json:"name"`
			PID   int       `json:"pid"`
			Build unitBuild `json:"build"`
		} `json:"units"`
		Stale []string `json:"stale"`
	}
	if err := json.Unmarshal([]byte(out.String()), &doc); err != nil {
		t.Fatalf("units --json: %v\n%s", err, out.String())
	}
	if doc.Installed.Path != selfBinary(t) || len(doc.Units) != 2 || doc.Units[0].Build.State != unitBuildCurrent ||
		doc.Units[1].Build.State != unitBuildOld || doc.Units[1].Build.Exe == "" || doc.Units[0].Build.Running == nil ||
		len(doc.Stale) != 1 || doc.Stale[0] != "desk daemon" {
		t.Fatalf("units --json = %+v", doc)
	}
}

// units restart restarts what it safely can, then names what still runs an
// old build and exits nonzero.
func TestUnitsRestart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/exe is Linux's")
	}
	_, old := startCopy(t, t.TempDir())
	restartedPID := old.Process.Pid
	var restarted []string
	fakeUnits(t, func() []quartermasterUnit {
		return []quartermasterUnit{
			{Name: "ticker", PID: restartedPID, Auto: true, Restart: "quartermaster ticker stop && quartermaster ticker start", restart: func(unitRestartEnv) string {
				restarted = append(restarted, "ticker")
				restartedPID = os.Getpid() // it comes back on the installed binary
				return "restarted"
			}},
			{Name: "executor", Service: "quartermaster-executor.service", PID: old.Process.Pid, Restart: "systemctl --user restart quartermaster-executor.service (when no plan is applying)"},
			{Name: "web server", PID: os.Getpid(), Auto: true, restart: func(unitRestartEnv) string {
				restarted = append(restarted, "web server")
				return "restarted"
			}},
		}
	})
	var out strings.Builder
	env := commandEnv{Stdout: &out, Getenv: func(string) string { return "" }}
	err := unitsCmd(env, []string{"restart"})
	if err == nil || !strings.Contains(err.Error(), "1 unit(s) still run an old build: executor") {
		t.Fatalf("units restart = %v\n%s", err, out.String())
	}
	if len(restarted) != 1 || restarted[0] != "ticker" {
		t.Fatalf("restarted %q, want only the stale ticker", restarted)
	}
	if !strings.Contains(out.String(), "executor: runs an OLD BUILD") || !strings.Contains(out.String(), "when no plan is applying") {
		t.Fatalf("units restart does not name the executor plainly:\n%s", out.String())
	}

	layer2 := commandEnv{Stdout: &out, Getenv: func(k string) string {
		if k == layerEnv {
			return layerExec
		}
		return ""
	}}
	if err := unitsCmd(layer2, []string{"restart"}); err == nil || !strings.Contains(err.Error(), "operator control") {
		t.Fatalf("units restart from Layer 2 = %v", err)
	}
}

func TestCoordinatorStatusShowsAnOldLayer2Build(t *testing.T) {
	doc := coordinatorStatusDoc{Mode: coordinatorModeDelegated, Exec: &coordinatorLayerStatus{
		Layer: layerExec, Name: coordinatorExecActor, Kind: "pi", Backend: rpcBackend, Alive: true, PID: 42,
		Build:       &unitBuild{PID: 42, State: unitBuildOld, Detail: "it runs build 1111111 of /x/quartermaster, which an install has replaced with 2222222"},
		ReexecError: "reexec onto /x/quartermaster failed",
	}}
	text := renderCoordinatorStatus(doc, time.Now())
	for _, want := range []string{
		"  OLD BUILD: it runs build 1111111 of /x/quartermaster, which an install has replaced with 2222222; `quartermaster coordinator restart --supervisor` moves it onto the installed build",
		"  last restart onto a new build: reexec onto /x/quartermaster failed",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status lacks %q:\n%s", want, text)
		}
	}
	doc.Exec.Build.State, doc.Exec.ReexecError = unitBuildCurrent, ""
	if text := renderCoordinatorStatus(doc, time.Now()); strings.Contains(text, "BUILD") || strings.Contains(text, "new build") {
		t.Errorf("a current build is reported:\n%s", text)
	}
}

// A unit units restart restarted that is gone afterwards did not come back:
// the command says so and fails, rather than reporting every running unit
// current because the failed one is no longer running.
func TestUnitsRestartReportsAUnitThatDidNotComeBack(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/exe is Linux's")
	}
	_, old := startCopy(t, t.TempDir())
	running := true
	fakeUnits(t, func() []quartermasterUnit {
		if !running {
			return nil
		}
		return []quartermasterUnit{{Name: "ticker", PID: old.Process.Pid, Auto: true, Restart: "quartermaster ticker stop && quartermaster ticker start", restart: func(unitRestartEnv) string {
			running = false // it stopped, and starting it failed
			return "stopped, but could not start it again: boom; run `quartermaster ticker start`"
		}}}
	})
	var out strings.Builder
	env := commandEnv{Stdout: &out, Getenv: func(string) string { return "" }}
	err := unitsCmd(env, []string{"restart"})
	if err == nil || !strings.Contains(err.Error(), "did not come back after their restart: ticker") {
		t.Fatalf("units restart = %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "every running unit runs the installed build") || !strings.Contains(out.String(), "ticker: did not come back") {
		t.Fatalf("units restart output:\n%s", out.String())
	}
}
