// Package testleak cleans up after a test run that dies before its
// t.Cleanup and TestMain teardown run, for example on a `go test -timeout`
// panic or a SIGKILL.
//
// A test binary's TestMain calls Start first. In the run's root process,
// Start sweeps runs whose root died earlier, then starts a reaper: the same
// test binary, re-run in its own session, that waits for the root to exit
// and then stops every postgres cluster under the scratch dirs the run
// tracked and removes those dirs. In a process the run started (a re-run
// test binary acting as a supervisor or a fake pi), Start watches the root
// and sends the process SIGTERM once the root is gone, so its own signal
// handling stops it.
package testleak

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	rootPIDEnv = "QM_TEST_ROOT_PID"
	runDirEnv  = "QM_TEST_RUN_DIR"
	reaperEnv  = "QM_TEST_REAPER"
	ownerFile  = "owner"
)

// Poll intervals, variables so tests can shorten them.
var (
	watchEvery    = 500 * time.Millisecond
	postgresGrace = 10 * time.Second
)

var seq atomic.Int64

// Start sets up cleanup for this test process and returns the function
// TestMain calls after m.Run. In a reaper process it does the reaping and
// exits instead of returning.
func Start() (stop func()) {
	if dir := os.Getenv(reaperEnv); dir != "" {
		reap(dir, os.Stdin)
		os.Exit(0)
	}
	if root, err := strconv.Atoi(os.Getenv(rootPIDEnv)); err == nil && root > 0 && root != os.Getpid() {
		go watchRoot(root)
		return func() {}
	}
	return startRoot()
}

// Track records a scratch dir for the reaper: if the run dies, any postgres
// cluster under dir is stopped and dir is removed. It is a no-op outside a
// run that called Start.
func Track(dir string) {
	runDir := os.Getenv(runDirEnv)
	if runDir == "" || dir == "" {
		return
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return
	}
	name := fmt.Sprintf("dir-%d-%d", os.Getpid(), seq.Add(1))
	_ = os.WriteFile(filepath.Join(runDir, name), []byte(abs), 0o600)
}

func startRoot() func() {
	base := filepath.Join(os.TempDir(), "qm-test-runs")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return func() {}
	}
	sweepStale(base)
	runDir := filepath.Join(base, strconv.Itoa(os.Getpid()))
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return func() {}
	}
	_ = os.WriteFile(filepath.Join(runDir, ownerFile), []byte(strconv.Itoa(os.Getpid())), 0o600)
	os.Setenv(rootPIDEnv, strconv.Itoa(os.Getpid()))
	os.Setenv(runDirEnv, runDir)

	r, w, err := os.Pipe()
	if err != nil {
		return func() { reap(runDir, nil) }
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), reaperEnv+"="+runDir)
	cmd.Stdin = r
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		r.Close()
		w.Close()
		return func() { reap(runDir, nil) }
	}
	r.Close()
	// Once the reaper has started, our end of the pipe closing, by exit or
	// by stop, is what sets it going.
	return func() {
		w.Close()
		_ = cmd.Wait()
	}
}

// watchRoot sends this process SIGTERM once the root of its test run is
// gone, and exits outright if that does not stop it.
func watchRoot(root int) {
	for alive(root) {
		time.Sleep(watchEvery)
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	time.Sleep(postgresGrace)
	os.Exit(1)
}

// sweepStale reaps the runs under base whose root is no longer running and
// whose reaper never finished.
func sweepStale(base string) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !e.IsDir() || pid == os.Getpid() || alive(pid) {
			continue
		}
		reap(filepath.Join(base, e.Name()), nil)
	}
}

// reap waits for wait to reach EOF, if given, then stops the postgres
// clusters under every dir the run tracked, removes those dirs, and removes
// the run's record.
func reap(runDir string, wait io.Reader) {
	if wait != nil {
		_, _ = io.Copy(io.Discard, wait)
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return
	}
	var dirs []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "dir-") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(runDir, e.Name()))
		if err == nil && filepath.IsAbs(string(b)) {
			dirs = append(dirs, string(b))
		}
	}
	for _, d := range dirs {
		stopPostgresUnder(d)
	}
	for _, d := range dirs {
		removeAll(d)
	}
	_ = os.RemoveAll(runDir)
}

// removeAll removes dir even when it holds read-only dirs, as a Go module
// cache under a test's scratch HOME does.
func removeAll(dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

// stopPostgresUnder stops each running postmaster whose data dir lies
// within dir, a few levels down, with an immediate shutdown.
func stopPostgresUnder(dir string) {
	var pids []int
	base := strings.Count(filepath.Clean(dir), string(filepath.Separator))
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && strings.Count(path, string(filepath.Separator))-base > 3 {
			return filepath.SkipDir
		}
		if d.Name() == "postmaster.pid" && !d.IsDir() {
			if pid := postmasterPID(path); pid > 0 && isPostgres(pid, filepath.Dir(path)) {
				pids = append(pids, pid)
			}
		}
		return nil
	})
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGQUIT)
	}
	deadline := time.Now().Add(postgresGrace)
	for _, pid := range pids {
		for alive(pid) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if alive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// postmasterPID reads the pid on postmaster.pid's first line.
func postmasterPID(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	if !s.Scan() {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(s.Text()))
	return pid
}

// isPostgres reports whether pid is a postgres serving dataDir, so a stale
// postmaster.pid whose pid was reused never gets another process killed.
// Without /proc it trusts the pid file.
func isPostgres(pid int, dataDir string) bool {
	if !alive(pid) {
		return false
	}
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		_, statErr := os.Stat("/proc/self")
		return statErr != nil
	}
	args := strings.Split(string(cmdline), "\x00")
	if len(args) == 0 || !strings.Contains(filepath.Base(args[0]), "postgres") {
		return false
	}
	for _, a := range args {
		if a == dataDir || strings.TrimPrefix(a, "PGDATA=") == dataDir {
			return true
		}
	}
	// pg_ctl passes -D through; a postgres started with PGDATA in its
	// environment shows no data dir on its command line.
	env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	return err == nil && strings.Contains(string(env), "PGDATA="+dataDir+"\x00")
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
