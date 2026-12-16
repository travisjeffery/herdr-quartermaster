package testleak

import (
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as the processes these tests need:
//
//   - QM_TESTLEAK_FAKE_PG=1: a stand-in postmaster that handles SIGQUIT
//     like postgres and waits to be stopped, run through a symlink named
//     postgres so its command line looks like one.
//   - QM_TESTLEAK_ROOT=<dir>: the root of a test run. It calls Start, tracks
//     <dir>, starts a child, writes the child's pid to <dir>/child and waits
//     to be killed.
//   - QM_TESTLEAK_CHILD=1: a process the run started. It calls Start and
//     waits; only the root watch should stop it.
func TestMain(m *testing.M) {
	switch {
	case os.Getenv("QM_TESTLEAK_FAKE_PG") == "1":
		fakePostgres()
	case os.Getenv("QM_TESTLEAK_CHILD") == "1":
		Start()
		time.Sleep(time.Hour)
		os.Exit(0)
	case os.Getenv("QM_TESTLEAK_ROOT") != "":
		fakeRoot(os.Getenv("QM_TESTLEAK_ROOT"))
	}
	os.Exit(m.Run())
}

func fakePostgres() {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGQUIT)
	_, _ = os.Stdout.Write([]byte{'\n'})
	_ = os.Stdout.Close()
	select {
	case <-sigs:
		os.Exit(0)
	case <-time.After(time.Hour):
		os.Exit(0)
	}
}

func fakeRoot(dir string) {
	Start()
	Track(dir)
	child := exec.Command(os.Args[0], "-test.run=^$")
	child.Env = append(os.Environ(), "QM_TESTLEAK_CHILD=1", "QM_TESTLEAK_ROOT=")
	if err := child.Start(); err != nil {
		os.Exit(3)
	}
	_ = os.WriteFile(filepath.Join(dir, "child.tmp"), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
	_ = os.Rename(filepath.Join(dir, "child.tmp"), filepath.Join(dir, "child"))
	time.Sleep(time.Hour)
	os.Exit(0)
}

// cleanEnv is the environment without any run this test process belongs to.
func cleanEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, rootPIDEnv+"=") || strings.HasPrefix(kv, runDirEnv+"=") || strings.HasPrefix(kv, reaperEnv+"=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

// startFakePostgres starts a stand-in postmaster serving dataDir and writes
// its postmaster.pid.
func startFakePostgres(t *testing.T, dataDir string) *exec.Cmd {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "postgres")
	if err := os.Symlink(os.Args[0], bin); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-D", dataDir)
	cmd.Env = cleanEnv("QM_TESTLEAK_FAKE_PG=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	// Wait until the fake postmaster has installed its SIGQUIT handler so
	// reap's SIGQUIT never hits the kernel default (which dumps core).
	var ready [1]byte
	if _, err := io.ReadFull(stdout, ready[:]); err != nil {
		t.Fatalf("fake postgres did not become ready: %v", err)
	}
	pidFile := strconv.Itoa(cmd.Process.Pid) + "\n" + dataDir + "\n"
	if err := os.WriteFile(filepath.Join(dataDir, "postmaster.pid"), []byte(pidFile), 0o600); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestReapStopsPostgresAndRemovesTrackedDirs(t *testing.T) {
	scratch := t.TempDir()
	pg := startFakePostgres(t, filepath.Join(scratch, "d", "pg"))
	exited := make(chan struct{})
	go func() { _ = pg.Wait(); close(exited) }()

	// A postmaster.pid naming a process that is not postgres for this data
	// dir, as after a pid is reused, must not get that process killed.
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	stale := filepath.Join(scratch, "stale")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "postmaster.pid"), []byte(strconv.Itoa(other.Process.Pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A Go module cache under a scratch HOME is read-only.
	modDir := filepath.Join(scratch, "home", "go", "pkg", "mod", "m@v1")
	if err := os.MkdirAll(modDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module m\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(modDir, 0o500); err != nil {
		t.Fatal(err)
	}

	runDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runDir, "dir-1-1"), []byte(scratch), 0o600); err != nil {
		t.Fatal(err)
	}
	reap(runDir, nil)

	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the postmaster under a tracked dir is still running")
	}
	if exists(scratch) || exists(runDir) {
		t.Fatalf("after reap: scratch exists %v, run record exists %v; want both removed", exists(scratch), exists(runDir))
	}
	if !alive(other.Process.Pid) {
		t.Fatal("reap killed a process that only a stale postmaster.pid named")
	}
}

func TestKilledRunIsCleanedUp(t *testing.T) {
	tmp := t.TempDir()
	scratch := filepath.Join(tmp, "scratch")
	pg := startFakePostgres(t, filepath.Join(scratch, "pg"))
	// It is this process's child, so wait on it: a real postmaster is
	// daemonized, and a zombie here would still look alive.
	pgExited := make(chan struct{})
	go func() { _ = pg.Wait(); close(pgExited) }()

	root := exec.Command(os.Args[0], "-test.run=^$")
	root.Env = cleanEnv("QM_TESTLEAK_ROOT="+scratch, "TMPDIR="+tmp)
	if err := root.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Process.Kill(); _ = root.Wait() })
	childFile := filepath.Join(scratch, "child")
	eventually(t, "the fake root starts its child", func() bool { return exists(childFile) })
	b, _ := os.ReadFile(childFile)
	child, _ := strconv.Atoi(string(b))
	if child <= 0 || !alive(child) {
		t.Fatalf("child pid %q is not running", b)
	}
	runDir := filepath.Join(tmp, "qm-test-runs", strconv.Itoa(root.Process.Pid))
	if !exists(runDir) {
		t.Fatalf("run record %s missing", runDir)
	}

	if err := root.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = root.Wait()

	eventually(t, "the child exits", func() bool { return !alive(child) })
	eventually(t, "the postmaster is stopped", func() bool {
		select {
		case <-pgExited:
			return true
		default:
			return false
		}
	})
	eventually(t, "the tracked dir and the run record are removed", func() bool { return !exists(scratch) && !exists(runDir) })
}

func TestSweepStaleReapsRunsWhoseRootDied(t *testing.T) {
	base := t.TempDir()
	scratch := t.TempDir()
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	deadRun := filepath.Join(base, strconv.Itoa(dead.Process.Pid))
	liveRun := filepath.Join(base, strconv.Itoa(os.Getppid()))
	for _, d := range []string{deadRun, liveRun} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "dir-1-1"), []byte(scratch), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The dead run's record goes, with what it tracked; a running one's
	// stays even though it tracked the same dir.
	sweepStale(base)
	if exists(deadRun) || exists(scratch) {
		t.Fatalf("dead run record exists %v, its dir exists %v; want both removed", exists(deadRun), exists(scratch))
	}
	if !exists(liveRun) {
		t.Fatal("sweep removed a run whose root is still running")
	}
}
