package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// deadPID is a process id that really existed and really exited, which is
// what a disconnected worker's saved status holds.
func cleanupDeadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if processAlive(cmd.Process.Pid) {
		t.Skip("the exited process still looks alive here")
	}
	return cmd.Process.Pid
}

func maintenanceStatus(t *testing.T, id string, edit func(*rpcStatus)) {
	t.Helper()
	path := filepath.Join(rpcDir(id), "status.json")
	var st rpcStatus
	if err := rpcLoad(path, &st); err != nil {
		t.Fatal(err)
	}
	edit(&st)
	if err := writeTestJSON(path, st); err != nil {
		t.Fatal(err)
	}
}

// A supervisor that died without stopping leaves a saved phase of idle (or
// working, or starting) and a socket nobody answers. `rpc stop` can't reach
// it, so cleanup used to be impossible; the free lease plus two dead
// recorded processes are the proof that nobody owns it.
func TestRPCCleanupDisconnectedSupervisor(t *testing.T) {
	for _, phase := range []string{"idle", "working", "starting", "blocked", "parked"} {
		t.Run(phase, func(t *testing.T) {
			f := maintenanceFixture(t)
			sup, pi := cleanupDeadPID(t), cleanupDeadPID(t)
			maintenanceStatus(t, f.task.ID, func(st *rpcStatus) {
				st.Phase, st.PID, st.ChildPID = phase, sup, pi
			})
			advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, f.task.ID))
			if !removable || !strings.Contains(advice, "supervisor is already gone, so no stop is needed") || strings.Contains(advice, "rpc stop") {
				t.Fatalf("advice sends the operator at a dead socket: %q", advice)
			}
			report, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0)
			if err != nil || !report.Applied {
				t.Fatalf("disconnected cleanup: %+v, %v", report, err)
			}
			if _, err := os.Stat(f.worker.Cwd); !os.IsNotExist(err) {
				t.Fatal("checkout retained", err)
			}
			if _, err := os.Stat(f.session); err != nil {
				t.Fatal("saved session lost", err)
			}
		})
	}
	t.Run("ambiguous receipt still refuses", func(t *testing.T) {
		f := maintenanceFixture(t)
		maintenanceStatus(t, f.task.ID, func(st *rpcStatus) {
			st.Phase, st.PID, st.ChildPID = "working", cleanupDeadPID(t), cleanupDeadPID(t)
		})
		if err := writeTestJSON(filepath.Join(rpcDir(f.task.ID), "requests", "request-1.json"), rpcReceipt{ID: "request-1", State: "intent"}); err != nil {
			t.Fatal(err)
		}
		if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err == nil {
			t.Fatal("cleaned up over an ambiguous request")
		}
		if _, err := os.Stat(f.worker.Cwd); err != nil {
			t.Fatal("checkout removed", err)
		}
	})
	t.Run("live lease still refuses", func(t *testing.T) {
		f := maintenanceFixture(t)
		maintenanceStatus(t, f.task.ID, func(st *rpcStatus) {
			st.Phase, st.PID, st.ChildPID = "idle", cleanupDeadPID(t), cleanupDeadPID(t)
		})
		lease, err := rpcLease(f.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err == nil || !strings.Contains(err.Error(), "still running") {
			t.Fatal("cleaned up under a live lease", err)
		}
	})
}

func mustReservation(t *testing.T, id string) rpcReservation {
	t.Helper()
	r, ok := rpcReservationFor(id)
	if !ok {
		t.Fatalf("no reservation for %s", id)
	}
	return r
}

// The refusal has to say what would be lost, by name, and build output has
// to be named before it goes rather than discovered afterwards.
func TestRPCCleanupDirtyWorktreeRefusalExplainsItself(t *testing.T) {
	f := maintenanceFixture(t)
	maintenanceWrite(t, filepath.Join(f.cfg.Repo, ".git", "info", "exclude"), "target/\nnode_modules/\n.wrangler/\nnotes.md\n.terraform/\n")
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "uncommitted edit")
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "draft.go"), "precious")
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "target", "debug", "app"), "binary")
	_, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0)
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes in 1 tracked file(s) (file)") || !strings.Contains(err.Error(), "1 untracked file(s) (draft.go)") {
		t.Fatalf("dirty refusal doesn't name the work: %v", err)
	}
	if _, err := os.Stat(f.worker.Cwd); err != nil {
		t.Fatal("checkout removed", err)
	}
	// Clean the real work away and the same tree is eligible, with the build
	// output named in the preview.
	maintenanceGit(t, f.worker.Cwd, "checkout", "--", "file")
	os.Remove(filepath.Join(f.worker.Cwd, "draft.go"))
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "apps", "x", "node_modules", "dep", "index.js"), "dep")
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, ".wrangler", "tmp", "scratch"), "scratch")
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "infra", ".terraform", "providers", "registry", "provider"), "provider")
	preview, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", false, 0)
	if err != nil {
		t.Fatal("build output kept a finished worktree", err)
	}
	want := []string{".wrangler/tmp/", "apps/x/node_modules/", "infra/.terraform/providers/", "target/"}
	if strings.Join(preview.Build, " ") != strings.Join(want, " ") {
		t.Fatalf("preview build output %v, want %v", preview.Build, want)
	}
	// Ignored files that aren't build output still keep it, including local
	// state under a directory whose scratch space qualified.
	for _, path := range []string{"notes.md", filepath.Join(".wrangler", "state", "local.db")} {
		maintenanceWrite(t, filepath.Join(f.worker.Cwd, path), "somebody would miss this")
		_, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0)
		if err == nil || !strings.Contains(err.Error(), "aren't known build output") {
			t.Fatalf("%s didn't keep the checkout: %v", path, err)
		}
		os.Remove(filepath.Join(f.worker.Cwd, path))
	}
	if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err != nil {
		t.Fatal("clean worktree with build output not removed", err)
	}
	if _, err := os.Stat(f.worker.Cwd); !os.IsNotExist(err) {
		t.Fatal("checkout retained", err)
	}
}

func TestRPCBuildOutputDir(t *testing.T) {
	for path, want := range map[string]string{
		"target/debug/app":             "target/",
		"a/b/node_modules/x/y.js":      "a/b/node_modules/",
		"dist":                         "",
		"notes/dist":                   "",
		".env":                         "",
		"docs/report.md":               "",
		".terraform/terraform.tfstate": "",
		".terraform/providers/r/p":     ".terraform/providers/",
		".wrangler/state/db":           "",
		".wrangler/tmp/x":              ".wrangler/tmp/",
		"apps/x/.wrangler/tmp":         "",
		".playwright-cli/page.yml":     "",
		"__pycache__/m.pyc":            "__pycache__/",
		"a/build/b/node_modules/c":     "a/build/",
	} {
		if got := rpcBuildOutputDir(path); got != want {
			t.Errorf("rpcBuildOutputDir(%q) = %q, want %q", path, got, want)
		}
	}
}

// A reviewer never had a worktree. Both the notice and resolve should say
// the state is retained on purpose and offer no command at all.
func TestRPCReviewerWithNoWorktreeGetsNoCommand(t *testing.T) {
	f := maintenanceFixture(t)
	id := f.task.ID
	f.worker.Cwd = filepath.Join(stateDir(), "roles", id)
	f.worker.Branch = ""
	f.worker.Role = "reviewer"
	if err := os.MkdirAll(f.worker.Cwd, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(rpcDir(id), "worktree")); err != nil {
		t.Fatal(err)
	}
	if err := writeTestJSON(filepath.Join(rpcDir(id), "worker.json"), f.worker); err != nil {
		t.Fatal(err)
	}
	suffix, native := rpcClosedSuffix(f.cfg, f.task)
	if !native || !strings.Contains(suffix, "retained on purpose") || !strings.Contains(suffix, "no automatic expiry") || !strings.Contains(suffix, "no command that deletes it") || strings.Contains(suffix, "quartermaster ") {
		t.Fatalf("closed notice for a reviewer: %q", suffix)
	}
	msg, err := resolve(f.cfg, newHerdr(), id, false)
	if err != nil || !strings.HasPrefix(msg, "nothing to remove:") || !strings.Contains(msg, "retained on purpose") || !strings.Contains(msg, "no automatic expiry") || !strings.Contains(msg, "no command that deletes it") {
		t.Fatalf("resolve on a reviewer: %q, %v", msg, err)
	}
	if _, err := os.Stat(f.session); err != nil {
		t.Fatal("saved session lost", err)
	}
}

// The dead end itself: resolve after `rpc stop` used to repeat the stop
// advice forever. It still won't run maintenance, but now it names the
// command that works, and that command then works.
func TestRPCResolveOnStoppedClosedTask(t *testing.T) {
	f := maintenanceFixture(t)
	id := f.task.ID
	_, err := resolve(f.cfg, newHerdr(), id, false)
	if err == nil || !strings.Contains(err.Error(), "quartermaster rpc cleanup "+id+" --yes") || strings.Contains(err.Error(), "rpc stop") || !strings.Contains(err.Error(), "retained on purpose, with no automatic expiry and no command that deletes it") {
		t.Fatalf("resolve still dead-ends: %v", err)
	}
	if _, err := os.Stat(f.worker.Cwd); err != nil {
		t.Fatal("resolve removed the checkout itself", err)
	}
	// --force is not a way around the guards.
	if _, err := resolve(f.cfg, newHerdr(), id, true); err == nil || !strings.Contains(err.Error(), "rpc cleanup") {
		t.Fatalf("--force resolve: %v", err)
	}
	if _, err := rpcMaintenanceOne(f.cfg, "cleanup", id, "TJ", true, 0); err != nil {
		t.Fatal("the command resolve named didn't work", err)
	}
	msg, err := resolve(f.cfg, newHerdr(), id, false)
	if err != nil || !strings.Contains(msg, "already removed") || !strings.Contains(msg, "no automatic expiry") || !strings.Contains(msg, "no command that deletes it") {
		t.Fatalf("resolve after cleanup: %q, %v", msg, err)
	}
}

// answerControlSocket puts a real listener where the supervisor's would be,
// because a live PID alone isn't a supervisor `rpc stop` can reach. The
// listener lives at a short path and the dial is pointed at it, since the
// fixture's temporary directory outruns a unix socket address.
func answerControlSocket(t *testing.T, id string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "qm-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "control.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	old := rpcDialControl
	rpcDialControl = func(string) (net.Conn, error) { return net.DialTimeout("unix", path, time.Second) }
	t.Cleanup(func() { rpcDialControl = old })
}

func TestRPCResolveAndNoticeForLiveAndOpenWorkers(t *testing.T) {
	f := maintenanceFixture(t)
	id := f.task.ID
	answerControlSocket(t, id)
	maintenanceStatus(t, id, func(st *rpcStatus) {
		st.Phase, st.PID, st.ChildPID = "idle", os.Getpid(), os.Getpid()
	})
	suffix, _ := rpcClosedSuffix(f.cfg, f.task)
	if !strings.Contains(suffix, "rpc stop "+id) || !strings.Contains(suffix, "rpc cleanup "+id+" --yes") || strings.Contains(suffix, "resolve") {
		t.Fatalf("closed notice for a live native worker: %q", suffix)
	}
	if _, err := resolve(f.cfg, newHerdr(), id, false); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("resolve on a live worker: %v", err)
	}
	// An open task stays, whatever the flags say.
	bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	maintenanceWrite(t, filepath.Join(bin, "tasks-stub"), "#!/bin/sh\nprintf '%s\\n' '[{\"id\":\"demo-1\",\"status\":\"in_progress\"}]'\n")
	if _, err := resolve(f.cfg, newHerdr(), id, true); err == nil || !strings.Contains(err.Error(), "requires a closed task") {
		t.Fatalf("resolve --force on an open native task: %v", err)
	}
}

// Through the ticker, not just the helper: a merged native worker must not
// reach auto-resolve, and its notice must carry the cleanup.
func TestClosedNoticeForNativeWorker(t *testing.T) {
	fakeTools(t)
	t.Setenv("FAKE_TASK", `[{"id":"b-1","title":"Do it","status":"closed"}]`)
	// A real linked worktree in a real repository: the advice now runs the
	// command's own checkout proof, and a plain directory isn't one.
	state, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	repo := filepath.Join(state, "repo")
	wt := filepath.Join(rpcDir("b-1"), "worktree")
	if err := os.MkdirAll(rpcDir("b-1"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cloneMaintenanceRepoAndWorktree(repo, wt); err != nil {
		t.Fatal(err)
	}
	if err := writeTestJSON(filepath.Join(rpcDir("b-1"), "worker.json"), rpcWorker{Task: "b-1", Cwd: wt, Branch: "fixture-work"}); err != nil {
		t.Fatal(err)
	}
	// The whole identity cleanup proves, not just the two files the advice
	// used to read: this fixture once had no session at all and still
	// expected the notice to recommend a command that would have refused it.
	lease, err := rpcLease("b-1")
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	session := filepath.Join(rpcDir("b-1"), "sessions", "saved.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "id": "s-b-1", "cwd": wt, "version": 3})
	maintenanceWrite(t, session, string(header)+"\n")
	if err := os.MkdirAll(filepath.Join(rpcDir("b-1"), "requests"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeTestJSON(filepath.Join(rpcDir("b-1"), "status.json"), rpcStatus{Task: "b-1", Phase: "idle", PID: cleanupDeadPID(t), ChildPID: cleanupDeadPID(t), SessionID: "s-b-1", SessionFile: session}); err != nil {
		t.Fatal(err)
	}
	cfg := hostsConfig()
	cfg.Repo = repo
	tk := Ticker{cfg: cfg, herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	st := TickerState{Threads: map[string]Snapshot{"b-1": {PRNumber: 7, PRState: "MERGED"}}}
	tk.leftActive(&st, "b-1", st.Threads["b-1"], nil, t0)
	items, err := readInbox()
	if err != nil || len(items) != 1 {
		t.Fatalf("inbox %+v, %v", items, err)
	}
	got := items[0].Summary
	if strings.Contains(got, "resolve") || !strings.Contains(got, "`quartermaster rpc cleanup b-1 --yes`") || !strings.Contains(got, "no stop is needed") || !strings.Contains(got, "no automatic expiry") {
		t.Fatalf("summary %q", got)
	}
}

// addNativeWorker puts another native reservation next to the fixture's, in
// the same repository and state directory.
func addNativeWorker(t *testing.T, f rpcMaintenanceFixture, id string) string {
	t.Helper()
	lease, err := rpcLease(id)
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	wt := filepath.Join(rpcDir(id), "worktree")
	maintenanceGit(t, f.cfg.Repo, "worktree", "add", "-b", "work-"+id, wt, "main")
	w := rpcWorker{Task: id, Cwd: wt, Branch: "work-" + id}
	if err := writeTestJSON(filepath.Join(rpcDir(id), "worker.json"), w); err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(rpcDir(id), "sessions", "saved.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "id": "s-" + id, "cwd": wt, "version": 3})
	maintenanceWrite(t, session, string(header)+"\n")
	if err := writeTestJSON(filepath.Join(rpcDir(id), "status.json"), rpcStatus{Task: id, Phase: "stopped", SessionID: "s-" + id, SessionFile: session}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rpcDir(id), "requests"), 0700); err != nil {
		t.Fatal(err)
	}
	return wt
}

func TestRPCCleanupAllPreviewsAndRemovesOnlyTheSafeOnes(t *testing.T) {
	f := maintenanceFixture(t)
	bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	maintenanceWrite(t, filepath.Join(bin, "tasks-stub"), `#!/bin/sh
case "$1" in
 show) case "$2" in
   active-1) printf '%s\n' '[{"id":"active-1","status":"in_progress"}]';;
   paused-1) printf '%s\n' '[{"id":"paused-1","status":"paused"}]';;
   *) printf '%s\n' "[{\"id\":\"$2\",\"status\":\"closed\"}]";;
  esac;;
 note) exit 0;;
 *) exit 1;;
esac
`)
	maintenanceWrite(t, filepath.Join(f.cfg.Repo, ".git", "info", "exclude"), "target/\n")
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "target", "debug", "app"), strings.Repeat("x", 1<<20))
	active := addNativeWorker(t, f, "active-1")
	paused := addNativeWorker(t, f, "paused-1")
	dirty := addNativeWorker(t, f, "dirty-1")
	maintenanceWrite(t, filepath.Join(dirty, "file"), "uncommitted")
	gone := addNativeWorker(t, f, "gone-1")
	maintenanceStatus(t, "gone-1", func(st *rpcStatus) {
		st.Phase, st.PID, st.ChildPID = "idle", cleanupDeadPID(t), cleanupDeadPID(t)
	})
	unmerged := addNativeWorker(t, f, "unmerged-1")
	maintenanceWrite(t, filepath.Join(unmerged, "file"), "never landed")
	maintenanceGit(t, unmerged, "commit", "-am", "never landed")
	live := addNativeWorker(t, f, "live-1")
	lease, err := rpcLease("live-1")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	// A reviewer has no worktree to scan, and a sibling agent's ordinary
	// worktree isn't under rpc/ at all.
	if err := writeTestJSON(filepath.Join(rpcDir("reviewer-1"), "worker.json"), rpcWorker{Task: "reviewer-1", Cwd: filepath.Join(stateDir(), "roles", "reviewer-1"), Role: "reviewer"}); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(filepath.Dir(f.cfg.Repo), "sibling")
	maintenanceGit(t, f.cfg.Repo, "worktree", "add", "-b", "sibling-work", sibling, "main")

	preview, err := rpcCleanupAll(f.cfg, "TJ", false)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Scanned != 7 || preview.Eligible != 2 || preview.Kept != 5 || preview.Bytes <= 1<<20 {
		t.Fatalf("preview counts: %+v", preview)
	}
	byID := map[string]rpcCleanupItem{}
	for _, item := range preview.Items {
		byID[item.Task] = item
		if item.Status == "kept" && item.Reason == "" {
			t.Fatalf("%s kept without a reason", item.Task)
		}
		if item.Status == "eligible" && item.Proof == "" {
			t.Fatalf("%s eligible without a proof", item.Task)
		}
	}
	for id, want := range map[string]string{
		"active-1":   "task is in_progress; active worktrees are never cleaned up",
		"paused-1":   "task is paused",
		"dirty-1":    "uncommitted changes",
		"unmerged-1": "no merged pull request has it as its head",
		"live-1":     "still running",
	} {
		if byID[id].Status != "kept" || !strings.Contains(byID[id].Reason, want) {
			t.Errorf("%s: %+v, want a reason holding %q", id, byID[id], want)
		}
	}
	if byID["demo-1"].Status != "eligible" || len(byID["demo-1"].Build) != 1 || byID["gone-1"].Status != "eligible" {
		t.Fatalf("eligible items: %+v %+v", byID["demo-1"], byID["gone-1"])
	}
	for _, path := range []string{f.worker.Cwd, active, dirty, gone, unmerged, live, sibling} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("dry run removed %s", path)
		}
	}
	var text bytes.Buffer
	rpcCleanupAllText(preview, &text)
	for _, want := range []string{"7 retained native worktree(s): 2 eligible", "Kept, and why:", "build output that goes with it: target/", "dry run: nothing was removed", "rpc cleanup --all --yes"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("preview text missing %q:\n%s", want, text.String())
		}
	}

	applied, err := rpcCleanupAll(f.cfg, "TJ", true)
	if err != nil || applied.Removed != 2 || applied.Failed != 0 {
		t.Fatalf("apply: %+v, %v", applied, err)
	}
	for _, path := range []string{f.worker.Cwd, gone} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s should be gone", path)
		}
	}
	for _, path := range []string{active, paused, dirty, unmerged, live, sibling, f.session} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s should have stayed: %v", path, err)
		}
	}
	maintenanceGit(t, f.cfg.Repo, "rev-parse", f.worker.Branch)
	// A second pass finds the same five, still with their reasons.
	again, err := rpcCleanupAll(f.cfg, "TJ", false)
	if err != nil || again.Scanned != 5 || again.Eligible != 0 {
		t.Fatalf("second pass: %+v, %v", again, err)
	}
}

func TestRPCExtractAll(t *testing.T) {
	rest, all := rpcExtractAll([]string{"cleanup", "--all", "--yes"})
	if !all || strings.Join(rest, " ") != "cleanup --yes" {
		t.Fatalf("%v %v", rest, all)
	}
	if rest, all := rpcExtractAll([]string{"cleanup", "b-1"}); all || len(rest) != 2 {
		t.Fatalf("%v %v", rest, all)
	}
}

// Workers rename the local branch to the neutral name they push, some
// repositories call the base master, and the configured repository path is
// often a symlink to another disk. None of those says anything about
// whether the work landed, and each one used to keep a finished worktree.
func TestRPCCleanupRenamedBranchSymlinkedRepoAndMasterBase(t *testing.T) {
	f := maintenanceFixture(t)
	maintenanceGit(t, f.worker.Cwd, "branch", "-m", "neutral-name")
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "landed on master")
	maintenanceGit(t, f.worker.Cwd, "commit", "-am", "feature")
	head := maintenanceGit(t, f.worker.Cwd, "rev-parse", "HEAD")
	maintenanceGit(t, f.cfg.Repo, "update-ref", "refs/remotes/origin/master", head)
	maintenanceGit(t, f.cfg.Repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/master")
	link := filepath.Join(filepath.Dir(f.cfg.Repo), "repo-link")
	if err := os.Symlink(f.cfg.Repo, link); err != nil {
		t.Fatal(err)
	}
	f.cfg.Repo = link
	preview, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Branch != "neutral-name" || !strings.Contains(preview.Proof, "is in origin/master") {
		t.Fatalf("preview: %+v", preview)
	}
	if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err != nil {
		t.Fatal(err)
	}
	// The renamed branch survives, which is the rollback.
	maintenanceGit(t, f.cfg.Repo, "rev-parse", "neutral-name")
	var checkpoint rpcCleanupRecord
	if err := rpcLoad(rpcCleanupPath(f.task.ID), &checkpoint); err != nil || checkpoint.Branch != "neutral-name" {
		t.Fatalf("checkpoint: %+v, %v", checkpoint, err)
	}
}

func TestRPCCleanupDetachedHeadStays(t *testing.T) {
	f := maintenanceFixture(t)
	maintenanceGit(t, f.worker.Cwd, "checkout", "--detach")
	if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err == nil || !strings.Contains(err.Error(), "detached head") {
		t.Fatalf("detached head: %v", err)
	}
	if _, err := os.Stat(f.worker.Cwd); err != nil {
		t.Fatal("checkout removed", err)
	}
}

// makeUnprompted turns the fixture into a worker whose first start died
// before any prompt: no receipts, a complete event log with only startup in
// it, and no session with anything in it. shape picks which of the forms
// that death leaves -- status naming a file pi never wrote, that file
// written empty, or no identity at all.
func makeUnprompted(t *testing.T, f rpcMaintenanceFixture, shape string) {
	t.Helper()
	id := f.task.ID
	if err := os.Remove(filepath.Join(rpcDir(id), "requests", "request-1.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.session); err != nil {
		t.Fatal(err)
	}
	maintenanceWrite(t, filepath.Join(rpcDir(id), "events.jsonl"),
		`{"type":"extension_ui_request","id":"d1","method":"setStatus","statusKey":"lsp"}`+"\n"+`{"type":"response","id":"r1","command":"get_state","success":true,"data":{"isStreaming":false,"isCompacting":false,"pendingMessageCount":0,"messageCount":0}}`+"\n")
	maintenanceStatus(t, id, func(st *rpcStatus) {
		st.Phase, st.PID, st.ChildPID = "starting", cleanupDeadPID(t), cleanupDeadPID(t)
		st.Seq, st.Generation = 1, "generation-1"
		switch shape {
		case "phantom file", "empty file":
			st.SessionID = id
			st.SessionFile = filepath.Join(rpcDir(id), "sessions", "phantom.jsonl")
		case "no identity":
			st.SessionID, st.SessionFile = "", ""
		default:
			t.Fatalf("unknown shape %q", shape)
		}
	})
	if shape == "empty file" {
		maintenanceWrite(t, filepath.Join(rpcDir(id), "sessions", "phantom.jsonl"), "")
	}
}

// A first start that died before any prompt used to strand its checkout
// forever: the closed notice recommended rpc cleanup, and cleanup refused
// it for the missing session, in defence of a conversation there was
// nothing to resume. The proof that no conversation existed is the same one
// resume trusts, so the command now does what the notice promises -- and
// the notice, resolve and the preview all say there was no session.
func TestRPCCleanupWorkerWithNoConversation(t *testing.T) {
	for _, shape := range []string{"phantom file", "empty file", "no identity"} {
		t.Run(shape, func(t *testing.T) {
			f := maintenanceFixture(t)
			id := f.task.ID
			makeUnprompted(t, f, shape)
			suffix, native := rpcClosedSuffix(f.cfg, f.task)
			if !native || !strings.Contains(suffix, "`quartermaster rpc cleanup "+id+" --yes`") ||
				!strings.Contains(suffix, "no saved session ever existed") || !strings.Contains(suffix, "no automatic expiry") {
				t.Fatalf("closed notice: %q", suffix)
			}
			if _, err := resolve(f.cfg, newHerdr(), id, false); err == nil ||
				!strings.Contains(err.Error(), "quartermaster rpc cleanup "+id+" --yes") ||
				!strings.Contains(err.Error(), "no command that deletes it") {
				t.Fatalf("resolve: %v", err)
			}
			preview, err := rpcMaintenanceOne(f.cfg, "cleanup", id, "TJ", false, 0)
			if err != nil {
				t.Fatal("the command the notice named refused it:", err)
			}
			if !preview.NoSession || preview.Proof == "" || !strings.Contains(preview.Message, "no saved session ever existed") {
				t.Fatalf("preview doesn't say there was no session: %+v", preview)
			}
			// Retention must not prune the log that proves all of this.
			log := filepath.Join(rpcDir(id), "events.jsonl")
			before := maintenanceRead(t, log)
			if _, err := rpcMaintenanceOne(f.cfg, "retain", id, "TJ", true, 1024); err == nil ||
				!strings.Contains(err.Error(), "prune that proof away") {
				t.Fatalf("retention over the proof: %v", err)
			}
			if maintenanceRead(t, log) != before {
				t.Fatal("refused retention changed the log")
			}
			report, err := rpcMaintenanceOne(f.cfg, "cleanup", id, "TJ", true, 0)
			if err != nil || !report.Applied {
				t.Fatalf("cleanup: %+v, %v", report, err)
			}
			if _, err := os.Stat(f.worker.Cwd); !os.IsNotExist(err) {
				t.Fatal("checkout retained", err)
			}
			maintenanceGit(t, f.cfg.Repo, "rev-parse", f.worker.Branch)
			for _, name := range []string{"worker.json", "status.json", "lease", "events.jsonl", "stderr.log"} {
				if _, err := os.Stat(filepath.Join(rpcDir(id), name)); err != nil {
					t.Errorf("%s should have stayed: %v", name, err)
				}
			}
			msg, err := resolve(f.cfg, newHerdr(), id, false)
			if err != nil || !strings.Contains(msg, "already removed") || !strings.Contains(msg, "no automatic expiry") {
				t.Fatalf("resolve after cleanup: %q, %v", msg, err)
			}
		})
	}
}

// Proving no conversation existed buys the identity check and nothing else.
// The tree still has to be clean and its head still has to have landed, and
// a missing session that isn't proven absent -- a receipt, a turn in the
// log -- keeps the checkout, with guidance that offers no command at all.
func TestRPCCleanupNoConversationKeepsEveryOtherProof(t *testing.T) {
	t.Run("dirty stays", func(t *testing.T) {
		f := maintenanceFixture(t)
		makeUnprompted(t, f, "phantom file")
		maintenanceWrite(t, filepath.Join(f.worker.Cwd, "draft.go"), "precious")
		if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err == nil ||
			!strings.Contains(err.Error(), "untracked file(s) (draft.go)") {
			t.Fatalf("dirty unprompted checkout: %v", err)
		}
		if _, err := os.Stat(f.worker.Cwd); err != nil {
			t.Fatal("checkout removed", err)
		}
	})
	t.Run("unmerged stays", func(t *testing.T) {
		f := maintenanceFixture(t)
		makeUnprompted(t, f, "phantom file")
		maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "never landed")
		maintenanceGit(t, f.worker.Cwd, "commit", "-am", "never landed")
		if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err == nil ||
			!strings.Contains(err.Error(), "no merged pull request has it as its head") {
			t.Fatalf("unmerged unprompted checkout: %v", err)
		}
		if _, err := os.Stat(f.worker.Cwd); err != nil {
			t.Fatal("checkout removed", err)
		}
	})
	for _, tc := range []string{"receipt", "turn", "pruned log", "unaccounted session"} {
		t.Run("missing session with "+tc+" stays", func(t *testing.T) {
			f := maintenanceFixture(t)
			id := f.task.ID
			makeUnprompted(t, f, "phantom file")
			switch tc {
			case "receipt":
				r := rpcReceipt{ID: "request-1", Hash: "h", State: "accepted", Response: rpcRecord{Type: "response", ID: "request-1", Command: "prompt", Success: true}}
				if err := writeTestJSON(filepath.Join(rpcDir(id), "requests", "request-1.json"), r); err != nil {
					t.Fatal(err)
				}
			case "turn":
				maintenanceWrite(t, filepath.Join(rpcDir(id), "events.jsonl"), `{"type":"agent_start"}`+"\n")
			case "pruned log":
				maintenanceWrite(t, filepath.Join(rpcDir(id), "events.jsonl"), `{"type":"quartermaster_retention_gap","removed_bytes":10,"removed_records":1}`+"\n")
			case "unaccounted session":
				maintenanceWrite(t, filepath.Join(rpcDir(id), "sessions", "other.jsonl"), "{}\n")
			}
			advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, id))
			if removable || strings.Contains(advice, "rpc cleanup "+id) ||
				!strings.Contains(advice, "retained for inspection") ||
				!strings.Contains(advice, "don't prove no conversation ever existed") {
				t.Fatalf("advice promises a cleanup that would refuse: %q", advice)
			}
			if _, err := rpcMaintenanceOne(f.cfg, "cleanup", id, "TJ", true, 0); err == nil {
				t.Fatal("cleanup removed a checkout whose session may exist")
			}
			if _, err := os.Stat(f.worker.Cwd); err != nil {
				t.Fatal("checkout removed", err)
			}
		})
	}
}

// The agreement itself, case by case: whenever the guidance withholds the
// cleanup command, the command really does refuse, and the guidance carries
// the command's own reason. The first case is the shape the ticker test once
// encoded -- no session identity and nothing proving a conversation never
// happened.
func TestRPCAdviceNeverPromisesARefusedCleanup(t *testing.T) {
	for _, tc := range []string{"no identity, idle", "wrong session", "intent receipt", "missing lease", "lease held, processes gone", "status error"} {
		t.Run(tc, func(t *testing.T) {
			f := maintenanceFixture(t)
			id := f.task.ID
			switch tc {
			case "no identity, idle":
				maintenanceStatus(t, id, func(st *rpcStatus) {
					st.Phase, st.PID, st.ChildPID = "idle", cleanupDeadPID(t), cleanupDeadPID(t)
					st.SessionID, st.SessionFile = "", ""
				})
			case "wrong session":
				maintenanceStatus(t, id, func(st *rpcStatus) { st.SessionID = "different-session" })
			case "intent receipt":
				if err := writeTestJSON(filepath.Join(rpcDir(id), "requests", "request-1.json"), rpcReceipt{ID: "request-1", State: "intent"}); err != nil {
					t.Fatal(err)
				}
			case "missing lease":
				if err := os.Remove(filepath.Join(rpcDir(id), "lease")); err != nil {
					t.Fatal(err)
				}
			case "lease held, processes gone":
				lease, err := rpcLease(id)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Close()
			case "status error":
				maintenanceStatus(t, id, func(st *rpcStatus) { st.Error = rpcStrandedSteering })
			}
			advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, id))
			if removable || strings.Contains(advice, "rpc cleanup "+id+" --yes") ||
				!strings.Contains(advice, "retained for inspection") || !strings.Contains(advice, "no automatic expiry") {
				t.Fatalf("advice: %q", advice)
			}
			if _, err := resolve(f.cfg, newHerdr(), id, false); err == nil || strings.Contains(err.Error(), "rpc cleanup "+id+" --yes") {
				t.Fatalf("resolve offers the refused command: %v", err)
			}
			if _, err := rpcMaintenanceOne(f.cfg, "cleanup", id, "TJ", true, 0); err == nil {
				t.Fatal("cleanup worked after all, so the guidance was the wrong side")
			}
			if _, err := os.Stat(f.worker.Cwd); err != nil {
				t.Fatal("checkout removed", err)
			}
		})
	}
}

// Through the ticker: a native worker with no session identity and no proof
// a conversation never happened gets no command in its closed notice.
func TestClosedNoticeWithUnprovableSessionGetsNoCommand(t *testing.T) {
	fakeTools(t)
	t.Setenv("FAKE_TASK", `[{"id":"b-1","title":"Do it","status":"closed"}]`)
	wt := filepath.Join(rpcDir("b-1"), "worktree")
	if err := os.MkdirAll(wt, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeTestJSON(filepath.Join(rpcDir("b-1"), "worker.json"), rpcWorker{Task: "b-1", Cwd: wt, Branch: "tj/b-1-do-it"}); err != nil {
		t.Fatal(err)
	}
	if err := writeTestJSON(filepath.Join(rpcDir("b-1"), "status.json"), rpcStatus{Task: "b-1", Phase: "idle", PID: cleanupDeadPID(t), ChildPID: cleanupDeadPID(t)}); err != nil {
		t.Fatal(err)
	}
	// The lease is there, so the session is what can't be proved.
	lease, err := rpcLease("b-1")
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	tk := Ticker{cfg: hostsConfig(), herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	st := TickerState{Threads: map[string]Snapshot{"b-1": {PRNumber: 7, PRState: "MERGED"}}}
	tk.leftActive(&st, "b-1", st.Threads["b-1"], nil, t0)
	items, err := readInbox()
	if err != nil || len(items) != 1 {
		t.Fatalf("inbox %+v, %v", items, err)
	}
	got := items[0].Summary
	if strings.Contains(got, "rpc cleanup b-1") || strings.Contains(got, "resolve") ||
		!strings.Contains(got, "retained for inspection") || !strings.Contains(got, "no automatic expiry") {
		t.Fatalf("summary %q", got)
	}
}

// The --all preview is where the operator makes the call, so it says which
// eligible worktrees never had a conversation rather than leaving that to
// the single-task report.
func TestRPCCleanupAllNamesTheWorkerWithNoConversation(t *testing.T) {
	f := maintenanceFixture(t)
	makeUnprompted(t, f, "phantom file")
	preview, err := rpcCleanupAll(f.cfg, "TJ", false)
	if err != nil || preview.Eligible != 1 || len(preview.Items) != 1 || !preview.Items[0].NoSession {
		t.Fatalf("preview: %+v, %v", preview, err)
	}
	var text bytes.Buffer
	rpcCleanupAllText(preview, &text)
	if !strings.Contains(text.String(), "no saved session ever existed") {
		t.Fatalf("preview text hides it:\n%s", text.String())
	}
}

// The no-conversation proof authorizes a deletion, so the evidence has to be
// the worker's own and the log has to hold startup and nothing else. A
// symlinked log pointing at /dev/null would otherwise prove "no turn"
// perfectly, and a damaged log can carry the end of a message whose start
// records are gone.
func TestRPCNoConversationProofRejectsBorrowedOrDamagedEvidence(t *testing.T) {
	for _, tc := range []string{"symlinked log", "symlinked sessions", "fifo log", "message_end", "tool_execution_end", "unknown record", "queued steering"} {
		t.Run(tc, func(t *testing.T) {
			f := maintenanceFixture(t)
			id := f.task.ID
			makeUnprompted(t, f, "phantom file")
			events := filepath.Join(rpcDir(id), "events.jsonl")
			switch tc {
			case "symlinked log":
				os.Remove(events)
				if err := os.Symlink(os.DevNull, events); err != nil {
					t.Fatal(err)
				}
			case "symlinked sessions":
				dir := filepath.Join(rpcDir(id), "sessions")
				os.RemoveAll(dir)
				elsewhere := filepath.Join(filepath.Dir(f.cfg.Repo), "elsewhere")
				if err := os.MkdirAll(elsewhere, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(elsewhere, dir); err != nil {
					t.Fatal(err)
				}
			case "fifo log":
				os.Remove(events)
				if err := syscall.Mkfifo(events, 0600); err != nil {
					t.Skip("no fifos here:", err)
				}
			case "message_end":
				maintenanceWrite(t, events, `{"type":"message_end","message":{"role":"assistant"}}`+"\n")
			case "tool_execution_end":
				maintenanceWrite(t, events, `{"type":"tool_execution_end","toolName":"bash"}`+"\n")
			case "unknown record":
				maintenanceWrite(t, events, `{"type":"something_new"}`+"\n")
			case "queued steering":
				maintenanceWrite(t, events, `{"type":"queue_update","steering":["do the thing"]}`+"\n")
			}
			advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, id))
			if removable || strings.Contains(advice, "rpc cleanup "+id+" --yes") {
				t.Fatalf("advice: %q", advice)
			}
			if _, err := rpcMaintenanceOne(f.cfg, "cleanup", id, "TJ", true, 0); err == nil {
				t.Fatal("cleanup removed it on borrowed or damaged evidence")
			}
			if _, err := os.Stat(f.worker.Cwd); err != nil {
				t.Fatal("checkout removed", err)
			}
		})
	}
}

// The rest of what the command refuses locally, with the guidance withholding
// the command for each one: a live worker whose saved error survives a stop, a
// tripped breaker, a repository label nobody configured, and the checkout
// states a checkpoint can be in.
func TestRPCAdviceWithholdsCleanupTheCommandRefusesLocally(t *testing.T) {
	withheld := func(t *testing.T, f rpcMaintenanceFixture, b Task, want string) {
		t.Helper()
		advice, removable := rpcCleanupAdvice(f.cfg, b, mustReservation(t, b.ID))
		if removable || strings.Contains(advice, "rpc cleanup "+b.ID+" --yes") || !strings.Contains(advice, want) {
			t.Fatalf("advice %q, want it to hold %q and no cleanup command", advice, want)
		}
	}
	t.Run("live worker with a saved error", func(t *testing.T) {
		f := maintenanceFixture(t)
		answerControlSocket(t, f.task.ID)
		maintenanceStatus(t, f.task.ID, func(st *rpcStatus) {
			st.Phase, st.PID, st.ChildPID, st.Error = "blocked", os.Getpid(), os.Getpid(), rpcStrandedSteering
		})
		withheld(t, f, f.task, "saved status carries an error")
	})
	t.Run("breaker", func(t *testing.T) {
		f := maintenanceFixture(t)
		if err := tripBreaker(f.task.ID, "repeated failures", time.Now()); err != nil {
			t.Fatal(err)
		}
		withheld(t, f, f.task, "circuit breaker is tripped")
		if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "coordinator", true, 0); err == nil {
			t.Fatal("the printed command would have worked after all")
		}
	})
	t.Run("unknown repository label", func(t *testing.T) {
		f := maintenanceFixture(t)
		b := f.task
		b.Labels = []string{"repo:never-configured"}
		withheld(t, f, b, "repository label isn't in the configuration")
		if _, err := rpcRemoveWorktree(f.cfg, b, f.worker, true, f.env); err == nil {
			t.Fatal("cleanup worked without a repository")
		}
	})
	t.Run("detached head", func(t *testing.T) {
		f := maintenanceFixture(t)
		maintenanceGit(t, f.worker.Cwd, "checkout", "--detach")
		withheld(t, f, f.task, "detached head")
	})
	t.Run("locked checkout", func(t *testing.T) {
		f := maintenanceFixture(t)
		maintenanceGit(t, f.cfg.Repo, "worktree", "lock", f.worker.Cwd)
		withheld(t, f, f.task, "locked or prunable")
	})
	t.Run("restored after a completed cleanup", func(t *testing.T) {
		f := maintenanceFixture(t)
		if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err != nil {
			t.Fatal(err)
		}
		maintenanceGit(t, f.cfg.Repo, "worktree", "add", f.worker.Cwd, f.worker.Branch)
		withheld(t, f, f.task, "exists after completed cleanup")
		if _, err := resolve(f.cfg, newHerdr(), f.task.ID, false); err == nil || strings.Contains(err.Error(), "rpc cleanup "+f.task.ID+" --yes") {
			t.Fatalf("resolve: %v", err)
		}
	})
	t.Run("head moved since an interrupted intent", func(t *testing.T) {
		f := maintenanceFixture(t)
		head := maintenanceGit(t, f.worker.Cwd, "rev-parse", "HEAD")
		maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "later work")
		maintenanceGit(t, f.worker.Cwd, "commit", "-am", "later")
		rec := rpcCleanupRecord{Task: f.task.ID, Cwd: f.worker.Cwd, Repo: f.cfg.Repo, Head: head, Branch: f.worker.Branch, Phase: "intent", At: time.Now().UTC()}
		if err := writeTestJSON(rpcCleanupPath(f.task.ID), rec); err != nil {
			t.Fatal(err)
		}
		withheld(t, f, f.task, "head changed since interrupted cleanup")
	})
	t.Run("absent but still registered", func(t *testing.T) {
		f := maintenanceFixture(t)
		head := maintenanceGit(t, f.worker.Cwd, "rev-parse", "HEAD")
		rec := rpcCleanupRecord{Task: f.task.ID, Cwd: f.worker.Cwd, Repo: f.cfg.Repo, Head: head, Branch: f.worker.Branch, Phase: "intent", At: time.Now().UTC()}
		if err := writeTestJSON(rpcCleanupPath(f.task.ID), rec); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(f.worker.Cwd); err != nil {
			t.Fatal(err)
		}
		withheld(t, f, f.task, "absent but still registered")
		// Gone isn't done, so resolve must not call this nothing to remove.
		if msg, err := resolve(f.cfg, newHerdr(), f.task.ID, false); err == nil {
			t.Fatalf("resolve called an interrupted removal finished: %q", msg)
		}
	})
}

// Contradictory evidence, in the log and in the status. A get_state answer
// that says the worker is streaming, an oversized stub whose payload was
// dropped, a finished run's timestamp: each one is a conversation the rest
// of the state claims never happened.
func TestRPCNoConversationProofRejectsContradictions(t *testing.T) {
	for _, tc := range []string{"streaming", "pending messages", "messages held", "compacting", "incomplete get_state", "oversized queue", "run ended", "rotated from", "current work", "activity"} {
		t.Run(tc, func(t *testing.T) {
			f := maintenanceFixture(t)
			id := f.task.ID
			makeUnprompted(t, f, "phantom file")
			events := filepath.Join(rpcDir(id), "events.jsonl")
			state := func(data string) {
				maintenanceWrite(t, events, `{"type":"response","id":"r1","command":"get_state","success":true,"data":`+data+"}\n")
			}
			switch tc {
			case "streaming":
				state(`{"isStreaming":true,"isCompacting":false,"pendingMessageCount":0,"messageCount":0}`)
			case "pending messages":
				state(`{"isStreaming":false,"isCompacting":false,"pendingMessageCount":1,"messageCount":0}`)
			case "messages held":
				state(`{"isStreaming":false,"isCompacting":false,"pendingMessageCount":0,"messageCount":3}`)
			case "compacting":
				state(`{"isStreaming":false,"isCompacting":true,"pendingMessageCount":0,"messageCount":0}`)
			case "incomplete get_state":
				state(`{"isStreaming":false}`)
			case "oversized queue":
				maintenanceWrite(t, events, `{"type":"queue_update","quartermaster_oversized":999999}`+"\n")
			case "run ended":
				maintenanceStatus(t, id, func(st *rpcStatus) { st.RunEnded = time.Now() })
			case "rotated from":
				maintenanceStatus(t, id, func(st *rpcStatus) { st.RotatedFrom = "earlier-session" })
			case "current work":
				maintenanceStatus(t, id, func(st *rpcStatus) { st.Current = "agent run" })
			case "activity":
				maintenanceStatus(t, id, func(st *rpcStatus) { st.Activity = "tools: bash" })
			}
			if _, err := rpcMaintenanceOne(f.cfg, "cleanup", id, "TJ", true, 0); err == nil {
				t.Fatal("cleanup removed it over contradictory evidence")
			}
			if _, err := os.Stat(f.worker.Cwd); err != nil {
				t.Fatal("checkout removed", err)
			}
		})
	}
}

// `rpc stop` is a command too, and it can be just as impossible as cleanup:
// the breaker gates it, and a pi child under a dead supervisor has no socket
// to reach. Hidden index flags and an unconfigured base refuse cleanup on a
// tree that looks clean, and a directory that vanished without a checkpoint
// can still be registered.
func TestRPCAdviceWithholdsImpossibleStopAndHiddenRefusals(t *testing.T) {
	t.Run("breaker refuses stop as well", func(t *testing.T) {
		f := maintenanceFixture(t)
		id := f.task.ID
		answerControlSocket(t, id)
		maintenanceStatus(t, id, func(st *rpcStatus) { st.Phase, st.PID = "idle", os.Getpid() })
		if err := tripBreaker(id, "repeated failures", time.Now()); err != nil {
			t.Fatal(err)
		}
		advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, id))
		if removable || strings.Contains(advice, "rpc stop "+id) || strings.Contains(advice, "rpc cleanup "+id) {
			t.Fatalf("advice offers a gated command: %q", advice)
		}
	})
	t.Run("pi child under a dead supervisor", func(t *testing.T) {
		f := maintenanceFixture(t)
		id := f.task.ID
		maintenanceStatus(t, id, func(st *rpcStatus) {
			st.Phase, st.PID, st.ChildPID = "working", cleanupDeadPID(t), os.Getpid()
		})
		advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, id))
		if removable || !strings.Contains(advice, "no control socket answers") || strings.Contains(advice, "rpc cleanup "+id+" --yes") {
			t.Fatalf("advice: %q", advice)
		}
	})
	t.Run("hidden index flags", func(t *testing.T) {
		f := maintenanceFixture(t)
		maintenanceGit(t, f.worker.Cwd, "update-index", "--skip-worktree", "file")
		advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, f.task.ID))
		if removable || !strings.Contains(advice, "hidden git index flags") {
			t.Fatalf("advice: %q", advice)
		}
		if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err == nil {
			t.Fatal("cleanup worked over hidden flags")
		}
	})
	t.Run("unconfigured base branch", func(t *testing.T) {
		f := maintenanceFixture(t)
		f.cfg.BaseBranch = ""
		advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, f.task.ID))
		if removable || !strings.Contains(advice, "base branch isn't valid") {
			t.Fatalf("advice: %q", advice)
		}
	})
	t.Run("absent and registered, no checkpoint", func(t *testing.T) {
		f := maintenanceFixture(t)
		if err := os.RemoveAll(f.worker.Cwd); err != nil {
			t.Fatal(err)
		}
		advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, f.task.ID))
		if removable || !strings.Contains(advice, "absent but still registered") {
			t.Fatalf("advice calls it removed: %q", advice)
		}
		if msg, err := resolve(f.cfg, newHerdr(), f.task.ID, false); err == nil {
			t.Fatalf("resolve called it finished: %q", msg)
		}
	})
}

// A guarded tool call's ask status and a working phase are both work that
// happened, whatever the receipts say.
func TestRPCNoConversationProofRejectsWorkInTheLogAndPhase(t *testing.T) {
	for _, tc := range []string{"ask status", "dialog", "working phase", "blocked phase"} {
		t.Run(tc, func(t *testing.T) {
			f := maintenanceFixture(t)
			id := f.task.ID
			makeUnprompted(t, f, "phantom file")
			events := filepath.Join(rpcDir(id), "events.jsonl")
			switch tc {
			case "ask status":
				maintenanceWrite(t, events, `{"type":"extension_ui_request","method":"setStatus","statusKey":"quartermaster.ask","statusText":"rm -rf x"}`+"\n")
			case "dialog":
				maintenanceWrite(t, events, `{"type":"extension_ui_request","method":"confirm","title":"Allow it?"}`+"\n")
			case "working phase":
				maintenanceStatus(t, id, func(st *rpcStatus) { st.Phase = "working" })
			case "blocked phase":
				maintenanceStatus(t, id, func(st *rpcStatus) { st.Phase = "blocked" })
			}
			if _, err := rpcMaintenanceOne(f.cfg, "cleanup", id, "TJ", true, 0); err == nil {
				t.Fatal("cleanup removed it over evidence of work")
			}
			if _, err := os.Stat(f.worker.Cwd); err != nil {
				t.Fatal("checkout removed", err)
			}
		})
	}
}

// Ordinary cleanup has to survive a branch that shares its name with a tag,
// and it has to refuse an initialized submodule in the preview rather than
// after writing the intent that fences resume.
func TestRPCCleanupAmbiguousBranchNameAndSubmodule(t *testing.T) {
	t.Run("branch and tag share a name", func(t *testing.T) {
		f := maintenanceFixture(t)
		maintenanceGit(t, f.cfg.Repo, "tag", f.worker.Branch)
		if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err != nil {
			t.Fatal("ambiguous branch name broke cleanup:", err)
		}
		if _, err := os.Stat(f.worker.Cwd); !os.IsNotExist(err) {
			t.Fatal("checkout retained", err)
		}
	})
	t.Run("initialized submodule stays, without an intent", func(t *testing.T) {
		f := maintenanceFixture(t)
		sub := filepath.Join(filepath.Dir(f.cfg.Repo), "sub")
		if err := os.MkdirAll(sub, 0700); err != nil {
			t.Fatal(err)
		}
		maintenanceGit(t, sub, "init", "-b", "main")
		maintenanceGit(t, sub, "config", "user.email", "fixture@example.invalid")
		maintenanceGit(t, sub, "config", "user.name", "Fixture")
		maintenanceGit(t, sub, "config", "commit.gpgsign", "false")
		maintenanceWrite(t, filepath.Join(sub, "f"), "x\n")
		maintenanceGit(t, sub, "add", "f")
		maintenanceGit(t, sub, "commit", "-m", "sub")
		maintenanceGit(t, f.worker.Cwd, "-c", "protocol.file.allow=always", "submodule", "add", sub, "s")
		maintenanceGit(t, f.worker.Cwd, "commit", "-m", "add submodule")
		head := maintenanceGit(t, f.worker.Cwd, "rev-parse", "HEAD")
		maintenanceGit(t, f.cfg.Repo, "update-ref", "refs/remotes/origin/main", head)
		advice, removable := rpcCleanupAdvice(f.cfg, f.task, mustReservation(t, f.task.ID))
		if removable || !strings.Contains(advice, "initialized submodule") {
			t.Fatalf("advice: %q", advice)
		}
		if _, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0); err == nil ||
			!strings.Contains(err.Error(), "initialized submodule") {
			t.Fatalf("cleanup: %v", err)
		}
		if _, err := os.Stat(rpcCleanupPath(f.task.ID)); !os.IsNotExist(err) {
			t.Fatal("an intent checkpoint fences resume for a checkout that was never removable")
		}
	})
}
