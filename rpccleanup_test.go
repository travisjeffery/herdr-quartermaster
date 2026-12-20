package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
			advice, removable := rpcCleanupAdvice(f.task.ID, mustReservation(t, f.task.ID))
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
	suffix, native := rpcClosedSuffix(id)
	if !native || !strings.Contains(suffix, "retained on purpose") || strings.Contains(suffix, "quartermaster ") {
		t.Fatalf("closed notice for a reviewer: %q", suffix)
	}
	msg, err := resolve(f.cfg, newHerdr(), id, false)
	if err != nil || !strings.HasPrefix(msg, "nothing to remove:") || !strings.Contains(msg, "retained on purpose") {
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
	if err == nil || !strings.Contains(err.Error(), "quartermaster rpc cleanup "+id+" --yes") || strings.Contains(err.Error(), "rpc stop") {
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
	if err != nil || !strings.Contains(msg, "already removed") {
		t.Fatalf("resolve after cleanup: %q, %v", msg, err)
	}
}

func TestRPCResolveAndNoticeForLiveAndOpenWorkers(t *testing.T) {
	f := maintenanceFixture(t)
	id := f.task.ID
	maintenanceStatus(t, id, func(st *rpcStatus) {
		st.Phase, st.PID, st.ChildPID = "idle", os.Getpid(), os.Getpid()
	})
	suffix, _ := rpcClosedSuffix(id)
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
	tk := Ticker{cfg: hostsConfig(), herdr: newHerdr(), log: log.New(io.Discard, "", 0)}
	st := TickerState{Threads: map[string]Snapshot{"b-1": {PRNumber: 7, PRState: "MERGED"}}}
	tk.leftActive(&st, "b-1", st.Threads["b-1"], nil, t0)
	items, err := readInbox()
	if err != nil || len(items) != 1 {
		t.Fatalf("inbox %+v, %v", items, err)
	}
	got := items[0].Summary
	if strings.Contains(got, "resolve") || !strings.Contains(got, "`quartermaster rpc cleanup b-1 --yes`") || !strings.Contains(got, "no stop is needed") {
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
