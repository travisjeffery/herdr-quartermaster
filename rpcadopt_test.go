package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func adoptionRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := cloneAdoptionRepo(dir); err != nil {
		t.Fatalf("cloneAdoptionRepo: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tracked")); err != nil {
		t.Fatal(err)
	}
	return dir
}
func TestRPCAdoptionCheckoutFingerprint(t *testing.T) {
	t.Parallel()
	dir := adoptionRepo(t)
	branch, original, err := adoptionDigest(dir)
	if err != nil || branch != "tj/b-1-work" {
		t.Fatalf("%s %v", branch, err)
	}
	p := filepath.Join(dir, "tracked")
	os.WriteFile(p, []byte("staged\n"), 0600)
	exec.Command("git", "-C", dir, "add", "tracked").Run()
	os.WriteFile(p, []byte("base\n"), 0600) // diff HEAD is empty, index is not
	_, staged, err := adoptionDigest(dir)
	if err != nil || staged == original {
		t.Fatalf("lost staged difference: %v", err)
	}
	p = filepath.Join(dir, "untracked file\nwith newline")
	os.WriteFile(p, []byte("one"), 0600)
	_, first, _ := adoptionDigest(dir)
	os.WriteFile(p, []byte("two"), 0600)
	_, second, _ := adoptionDigest(dir)
	if first == second {
		t.Fatal("untracked content not fingerprinted")
	}
	os.Chmod(p, 0700)
	_, mode, _ := adoptionDigest(dir)
	if mode == second {
		t.Fatal("untracked mode not fingerprinted")
	}
	if b, _ := os.ReadFile(p); string(b) != "two" {
		t.Fatal("snapshot modified files")
	}
}
func TestRPCAdoptionTrackedBytesIgnoreGitFlags(t *testing.T) {
	t.Parallel()
	dir := adoptionRepo(t)
	if out, err := exec.Command("git", "-C", dir, "update-index", "--assume-unchanged", "tracked").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	_, before, err := adoptionDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "tracked"), []byte("different raw bytes\n"), 0600)
	status, err := adoptionGit(dir, "status", "--porcelain")
	if err != nil || len(status) != 0 {
		t.Fatalf("fixture not hidden: %s %v", status, err)
	}
	_, after, err := adoptionDigest(dir)
	if err != nil || before == after {
		t.Fatalf("tracked bytes hidden by Git: %v", err)
	}
	os.Chmod(filepath.Join(dir, "tracked"), 0700)
	_, mode, err := adoptionDigest(dir)
	if err != nil || mode == after {
		t.Fatalf("tracked mode hidden by Git: %v", err)
	}
}

func TestRPCAdoptionSessionIdentityAndPrefix(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	file := filepath.Join(t.TempDir(), "session.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "b-1", "cwd": cwd})
	original := append(header, '\n')
	os.WriteFile(file, original, 0600)
	id, n, hash, err := adoptionSession(file, cwd)
	if err != nil || id != "b-1" {
		t.Fatal(err)
	}
	a := &rpcAdoption{SessionFile: file, SessionSize: n, SessionHash: hash}
	os.WriteFile(file, append(bytes.Clone(original), []byte("{\"type\":\"custom\"}\n")...), 0600)
	if err := adoptionPrefix(a); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := adoptionSession(file, "/other"); err == nil {
		t.Fatal("wrong cwd accepted")
	}
	os.WriteFile(file, []byte("truncated\n"), 0600)
	if adoptionPrefix(a) == nil {
		t.Fatal("history loss accepted")
	}
	os.WriteFile(file, bytes.Replace(original, []byte("b-1"), []byte("b-2"), 1), 0600)
	if adoptionPrefix(a) == nil {
		t.Fatal("changed identity accepted")
	}
}

func adoptionHerdr(t *testing.T, agents []Agent, info adoptionProcessInfo, wts []Worktree) Herdr {
	t.Helper()
	dir := t.TempDir()
	for name, v := range map[string]any{"agents": map[string]any{"result": map[string]any{"agents": agents}}, "process": map[string]any{"result": map[string]any{"process_info": info}}, "worktrees": map[string]any{"result": map[string]any{"worktrees": wts}}} {
		data, _ := json.Marshal(v)
		os.WriteFile(filepath.Join(dir, name), data, 0600)
	}
	file := filepath.Join(dir, "herdr")
	script := "#!/bin/sh\ncase \"$1 $2\" in\n'agent list') cat " + shellQuote(filepath.Join(dir, "agents")) + ";;\n'pane process-info') cat " + shellQuote(filepath.Join(dir, "process")) + ";;\n'worktree list') cat " + shellQuote(filepath.Join(dir, "worktrees")) + ";;\n*) exit 1;;\nesac\n"
	os.WriteFile(file, []byte(script), 0700)
	return Herdr{bin: file}
}
func TestRPCAdoptionOwnershipAndParking(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	lease, err := rpcLease("b-1")
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	shell, err := adoptionIdentity("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	w := rpcWorker{Task: "b-1", Cwd: "/fixture/worktree", Adoption: &rpcAdoption{Source: Agent{Name: "b-1", PaneID: "w1:p1"}, ShellPID: os.Getpid(), Shell: shell}}
	h := adoptionHerdr(t, nil, adoptionProcessInfo{ShellPID: os.Getpid(), Procs: []adoptionProcess{{PID: os.Getpid()}}}, nil)
	if err := adoptionStopped(h, w); err != nil {
		t.Fatal(err)
	}
	w.Adoption.Shell.Start = "reused-pid"
	if err := adoptionStopped(h, w); err == nil || !strings.Contains(err.Error(), "shell identity changed") {
		t.Fatalf("reused shell PID: %v", err)
	}
	w.Adoption.Shell = shell
	w.Adoption.PIDs = []int{os.Getpid()}
	if adoptionStopped(h, w) == nil {
		t.Fatal("live owner accepted")
	}
	w.Adoption.PIDs = nil
	bad := adoptionHerdr(t, []Agent{{Kind: "pi", Name: "someone", Cwd: w.Cwd}}, adoptionProcessInfo{}, nil)
	if adoptionStopped(bad, w) == nil {
		t.Fatal("another worktree owner accepted")
	}
	bad = adoptionHerdr(t, nil, adoptionProcessInfo{ShellPID: 124, Procs: []adoptionProcess{{PID: 124}}}, nil)
	if adoptionStopped(bad, w) == nil {
		t.Fatal("reused pane accepted")
	}
	if adoptionStopped(Herdr{bin: "/missing-herdr"}, w) == nil {
		t.Fatal("Herdr failure accepted as exit evidence")
	}
	_ = writeTestJSON(filepath.Join(rpcDir("b-1"), "worker.json"), w)
	if !rpcReservedPath(w.Cwd) {
		t.Fatal("adopted external worktree not protected from sweep")
	}
	if !adoptionHeldAgent(w.Adoption.Source) {
		t.Fatal("legacy prompt not held")
	}
	if err := h.Prompt("w1:p1", "continue"); err == nil || !strings.Contains(err.Error(), "migration") {
		t.Fatalf("legacy pane fallback: %v", err)
	}
	if _, err := resumeOne(Config{}, h, Resumable{Task: Task{ID: "b-1"}}, "pi"); err == nil {
		t.Fatal("TUI resume accepted reserved task")
	}
	if err := rpcServe(Config{}, "b-1"); err == nil || !strings.Contains(err.Error(), "prepared") {
		t.Fatalf("prepared reservation launched: %v", err)
	}
	_ = writeTestJSON(rpcParkPath("b-1"), true)
	s := rpcSupervisor{worker: w, status: rpcStatus{Phase: "idle"}}
	if r := s.handle(rpcRequest{Op: "status"}); r.Status.Phase != "parked" {
		t.Fatalf("status: %+v", r)
	}
	if r := s.handle(rpcRequest{Op: "prompt", ID: "cannot-run", Text: "continue"}); r.OK {
		t.Fatal("parked prompt accepted")
	}
	if _, err := os.Stat(filepath.Join(rpcDir("b-1"), "requests", "cannot-run.json")); !os.IsNotExist(err) {
		t.Fatal("parked prompt journaled as delivered")
	}
}
func TestRPCAdoptionPrepareGuards(t *testing.T) {
	for _, tc := range []struct{ name, kind, state, sessionKind string }{
		{"claude", "claude", "idle", "id"}, {"codex", "codex", "idle", "path"}, {"muse", "muse", "done", "path"},
		{"busy", "pi", "working", "path"}, {"approval", "pi", "blocked", "path"}, {"unknown", "pi", "unknown", "path"}, {"no-path", "pi", "idle", "id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
			t.Setenv("HERDR_PANE_ID", "coordinator:p1")
			a := Agent{Name: "b-1", Kind: tc.kind, Status: tc.state, PaneID: "w1:p1", Session: AgentSession{Agent: tc.kind, Kind: tc.sessionKind}}
			h := adoptionHerdr(t, []Agent{a}, adoptionProcessInfo{}, nil)
			err := rpcPrepare(Config{}, h, Task{ID: "b-1", Status: StatusInProgress}, a.PaneID)
			if err == nil || !strings.Contains(err.Error(), "only idle/done pi") {
				t.Fatalf("guard: %v", err)
			}
			if rpcExists("b-1") {
				t.Fatal("refusal reserved worker")
			}
		})
	}
	t.Run("caller", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
		t.Setenv("HERDR_PANE_ID", "w1:p1")
		h := adoptionHerdr(t, []Agent{{Name: "b-1", PaneID: "w1:p1"}}, adoptionProcessInfo{}, nil)
		if err := rpcPrepare(Config{}, h, Task{ID: "b-1", Status: StatusInProgress}, "w1:p1"); err == nil || !strings.Contains(err.Error(), "caller") {
			t.Fatal(err)
		}
	})
	for _, status := range []string{StatusOpen, StatusClosed, "unknown"} {
		t.Run(status, func(t *testing.T) {
			if err := rpcPrepare(Config{}, Herdr{}, Task{ID: "b-1", Status: status}, "w1:p1"); err == nil {
				t.Fatal("non-active task adopted")
			}
		})
	}
}
func TestRPCAdoptionPrepareCheckpoint(t *testing.T) {
	startHarness(t, "b-1")
	t.Setenv("HERDR_PANE_ID", "coordinator:p1")
	cwd := adoptionRepo(t)
	file := filepath.Join(t.TempDir(), "session.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "b-1", "cwd": cwd})
	os.WriteFile(file, append(header, '\n'), 0600)
	cfg := Config{Repo: cwd, BranchPrefix: "tj/", Agents: map[string]AgentConfig{"pi": {Args: []string{}}}}
	args, err := rpcLaunchArgs(cfg, "b-1")
	if err != nil {
		t.Fatal(err)
	}
	argv := append(append([]string{"pi"}, args[:len(args)-2]...), piSessionArgs("b-1")...)
	source := Agent{Name: "b-1", Kind: "pi", Status: "idle", Cwd: cwd, PaneID: "w1:p1", Session: AgentSession{Agent: "pi", Kind: "path", Value: file}}
	child := exec.Command("sleep", "60")
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { child.Process.Kill(); child.Wait() }()
	info := adoptionProcessInfo{ShellPID: os.Getpid(), Procs: []adoptionProcess{{PID: child.Process.Pid, Argv: argv, Cwd: cwd}}}
	h := adoptionHerdr(t, []Agent{source}, info, []Worktree{{Linked: true, Path: cwd, Branch: "tj/b-1-work"}})
	b := Task{ID: "b-1", Status: StatusNeedsMe, Assignee: "pi", Notes: "RUN: forbidden-command; awaiting TJ"}
	if err := retryTransientProcENOENT(func() error { return rpcPrepare(cfg, h, b, source.PaneID) }); err != nil {
		t.Fatal(err)
	}
	var w rpcWorker
	if err := rpcLoad(filepath.Join(rpcDir(b.ID), "worker.json"), &w); err != nil {
		t.Fatal(err)
	}
	if w.Adoption.Ready || w.Adoption.Task.Status != StatusNeedsMe || w.Adoption.Task.Notes != b.Notes || !rpcParked(b.ID) {
		t.Fatalf("checkpoint lost blocker: %+v", w)
	}
	if err := rpcPrepare(cfg, h, b, source.PaneID); err == nil {
		t.Fatal("duplicate preparation replaced checkpoint")
	}
	if err := rpcAdopt(cfg, h, b); err == nil || !strings.Contains(err.Error(), "still alive") {
		t.Fatalf("live worker adopted: %v", err)
	}
	b.Status = StatusInProgress
	if err := rpcAdopt(cfg, h, b); err == nil || !strings.Contains(err.Error(), "status/owner changed") {
		t.Fatalf("blocker change not checked: %v", err)
	}
}

func TestRPCAdoptionParkingGuard(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "parked")
	os.WriteFile(marker, []byte("parked"), 0600)
	t.Setenv("QUARTERMASTER_RPC_PARK_FILE", marker)
	h := startHarness(t, "b-1")
	c, _ := piControlFor("b-1")
	if _, err := c.Prompt("continue task"); err == nil {
		t.Fatal("control socket bypassed parking")
	}
	h.send("tool echo harmless")
	r, _ := h.next(func(m map[string]any) bool { return m["tool"] != nil })
	if r["block"] != true || !strings.Contains(r["reason"].(string), "parked") {
		t.Fatal(r)
	}
	os.Remove(marker)
	if _, err := c.Prompt("explicitly activated"); err != nil {
		t.Fatal(err)
	}
}
func TestRPCAdoptionSavedSessionStartsParkedAndResumes(t *testing.T) {
	launch := fixtureSupervisor(t)
	file := filepath.Join(stateDir(), "existing-session.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "actual-pi-id", "cwd": stateDir()})
	original := append(header, '\n')
	os.WriteFile(file, original, 0600)
	sid, size, hash, err := adoptionSession(file, stateDir())
	if err != nil {
		t.Fatal(err)
	}
	var w rpcWorker
	rpcLoad(filepath.Join(rpcDir("b-1"), "worker.json"), &w)
	w.Adoption = &rpcAdoption{Ready: true, Completed: true, PIDs: []int{os.Getpid()}, SessionID: sid, SessionFile: file, SessionSize: size, SessionHash: hash}
	_ = writeTestJSON(filepath.Join(rpcDir("b-1"), "worker.json"), w)
	_ = writeTestJSON(rpcParkPath("b-1"), true)
	for round := 0; round < 2; round++ {
		cmd := launch()
		r, err := rpcClient("b-1", rpcRequest{Op: "status"})
		if err != nil || r.Status.Phase != "parked" || r.Status.SessionFile != file || r.Status.SessionID != sid {
			t.Fatalf("identity/park: %+v %v", r, err)
		}
		if _, err := rpcClient("b-1", rpcRequest{Op: "prompt", ID: "automated", Text: "continue"}); err == nil {
			t.Fatal("migration implicitly continued work")
		}
		if _, err := rpcClient("b-1", rpcRequest{Op: "activate"}); err == nil {
			t.Fatal("unreadable task activated")
		}
		events, _ := os.ReadFile(filepath.Join(rpcDir("b-1"), "events.jsonl"))
		if bytes.Contains(events, []byte("agent_start")) {
			t.Fatal("startup triggered model")
		}
		if b, _ := os.ReadFile(file); !bytes.Equal(b, original) {
			t.Fatal("original history overwritten")
		}
		rpcClient("b-1", rpcRequest{Op: "stop"})
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRPCAdoptionAdmissionSerializesDelivery(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	shared, err := adoptionAdmission(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := rpcPrepare(Config{}, Herdr{}, Task{ID: "b-1", Status: StatusInProgress}, "w1:p1"); err == nil || !strings.Contains(err.Error(), "admission busy") {
		t.Fatalf("prepare crossed delivery: %v", err)
	}
	shared.Close()
	exclusive, err := adoptionAdmission(true)
	if err != nil {
		t.Fatal(err)
	}
	defer exclusive.Close()
	h := Herdr{bin: "/must-not-be-called"}
	if _, err := promptPiAgent(h, Agent{Name: "b-1", PaneID: "w1:p1"}, "continue"); err == nil || !strings.Contains(err.Error(), "admission busy") {
		t.Fatal(err)
	}
	if err := h.Prompt("w1:p1", "continue"); err == nil || !strings.Contains(err.Error(), "admission busy") {
		t.Fatal(err)
	}
	show := func(string) (Task, error) { return Task{ID: "b-1"}, nil }
	if _, err := tellCmd(Config{}, h, show, "b-1", "continue"); err == nil || !strings.Contains(err.Error(), "admission busy") {
		t.Fatal(err)
	}
}
func TestRPCAdoptionAllThreadDescendants(t *testing.T) {
	root := t.TempDir()
	for file, children := range map[string]string{"100/task/100/children": "101", "100/task/150/children": "102", "101/task/101/children": "", "102/task/102/children": "103", "103/task/103/children": ""} {
		p := filepath.Join(root, file)
		os.MkdirAll(filepath.Dir(p), 0700)
		os.WriteFile(p, []byte(children), 0600)
	}
	got, err := adoptionDescendantsIn(root, 100)
	if err != nil || len(got) != 4 || got[3] != 103 {
		t.Fatalf("missed worker-thread descendants: %v %v", got, err)
	}
}
func TestRPCAdoptionSubmoduleFingerprinting(t *testing.T) {
	t.Parallel()
	root := adoptionRepo(t)
	sub := adoptionRepo(t)
	if out, err := exec.Command("git", "-C", root, "-c", "protocol.file.allow=always", "submodule", "add", sub, "nested").CombinedOutput(); err != nil {
		t.Fatalf("submodule add: %v %s", err, out)
	}
	_, base, err := adoptionDigest(root)
	if err != nil {
		t.Fatalf("adoptionDigest(initialized submodule): %v", err)
	}
	// Nesting limit overflow fails closed.
	if _, err := checkoutDigest(root, 0); err == nil || !strings.Contains(err.Error(), "nesting limit") {
		t.Fatalf("checkoutDigest(depth=0) = %v, want nesting limit error", err)
	}
	// Dirty tracked file in submodule changes digest.
	subTracked := filepath.Join(root, "nested", "tracked")
	origSubTracked, err := os.ReadFile(subTracked)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subTracked, []byte("dirty submodule edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, dirty, err := adoptionDigest(root)
	if err != nil || dirty == base {
		t.Fatalf("dirty submodule not fingerprinted: err=%v same=%v", err, dirty == base)
	}
	if err := os.WriteFile(subTracked, origSubTracked, 0600); err != nil {
		t.Fatal(err)
	}
	// Untracked file in submodule changes digest.
	subUntracked := filepath.Join(root, "nested", "extra.txt")
	if err := os.WriteFile(subUntracked, []byte("untracked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, withUntracked, err := adoptionDigest(root)
	if err != nil || withUntracked == base {
		t.Fatalf("untracked file in submodule not fingerprinted: err=%v same=%v", err, withUntracked == base)
	}
	_ = os.Remove(subUntracked)
	// Submodule HEAD drift changes digest even when working tree is clean.
	if err := os.WriteFile(subTracked, []byte("committed in submodule\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "tracked"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "advance submodule HEAD"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", filepath.Join(root, "nested")}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git submodule %v: %v %s", args, err, out)
		}
	}
	_, headMoved, err := adoptionDigest(root)
	if err != nil || headMoved == base {
		t.Fatalf("submodule HEAD move not fingerprinted: err=%v same=%v", err, headMoved == base)
	}
	// Uninitialized non-empty submodule directory fails closed.
	uninitRoot := adoptionRepo(t)
	sha, err := adoptionGit(uninitRoot, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", uninitRoot, "update-index", "--add", "--cacheinfo", "160000,"+strings.TrimSpace(string(sha))+",uninit").CombinedOutput(); err != nil {
		t.Fatalf("update-index: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(uninitRoot, "uninit"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uninitRoot, "uninit", "stray"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := adoptionDigest(uninitRoot); err == nil || !strings.Contains(err.Error(), "uninitialized submodule") {
		t.Fatalf("non-empty uninitialized submodule accepted: %v", err)
	}
}
func TestRPCAdoptionOrphansAndPIDReuse(t *testing.T) {
	root := t.TempDir()
	boot := filepath.Join(root, "sys/kernel/random/boot_id")
	os.MkdirAll(filepath.Dir(boot), 0700)
	os.WriteFile(boot, []byte("boot-one"), 0600)
	proc := func(pid, sid int, start, cwd string) {
		t.Helper()
		dir := filepath.Join(root, strconv.Itoa(pid))
		os.MkdirAll(dir, 0700)
		fields := make([]string, 20)
		for i := range fields {
			fields[i] = "0"
		}
		fields[0] = "S"
		fields[3] = strconv.Itoa(sid)
		fields[19] = start
		os.WriteFile(filepath.Join(dir, "stat"), []byte(strconv.Itoa(pid)+" (fixture) "+strings.Join(fields, " ")), 0600)
		os.Symlink(cwd, filepath.Join(dir, "cwd"))
	}
	w := rpcWorker{Cwd: "/checkout", Adoption: &rpcAdoption{Owners: []adoptionOwner{{PID: 100, Start: "10", Boot: "boot-one", Session: 500, SessionStart: "5"}}}}
	// The recorded parent is gone, but a child forked after checkpoint remains
	// in its process session, even after leaving the worktree and reparenting.
	proc(110, 500, "11", "/elsewhere")
	if err := adoptionRemaining(root, w, nil); err == nil || !strings.Contains(err.Error(), "110") {
		t.Fatalf("orphan missed: %v", err)
	}
	os.Remove(filepath.Join(root, "110", "stat")) // the last member exited
	// Reuse of both a recorded PID and an old session leader is not the owner.
	proc(100, 600, "20", "/elsewhere")
	proc(500, 500, "50", "/elsewhere")
	if err := adoptionRemaining(root, w, nil); err != nil {
		t.Fatalf("reused PID/session mistaken for old owner: %v", err)
	}
	proc(111, 900, "21", "/checkout/subdir")
	if err := adoptionRemaining(root, w, nil); err == nil || !strings.Contains(err.Error(), "111") {
		t.Fatalf("new process in checkout missed: %v", err)
	}
}

func TestRPCAdoptionIntentIsNotCompletedHandoff(t *testing.T) {
	fixtureSupervisor(t)
	cwd := adoptionRepo(t)
	branch, digest, err := adoptionDigest(cwd)
	if err != nil {
		t.Fatal(err)
	}
	b := Task{ID: "b-1", Status: StatusInProgress, Assignee: "pi"}
	h := adoptionHerdr(t, nil, adoptionProcessInfo{ShellPID: os.Getpid(), Procs: []adoptionProcess{{PID: os.Getpid()}}}, nil)
	t.Setenv("HERDR_BIN_PATH", h.bin)
	bd := filepath.Join(stateDir(), "bin", "tasks-stub")
	data, _ := json.Marshal([]Task{b})
	os.WriteFile(bd, []byte("#!/bin/sh\nprintf '%s' "+shellQuote(string(data))+"\n"), 0700)
	shell, err := adoptionIdentity("/proc", os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	w := rpcWorker{Task: b.ID, Cwd: cwd, Branch: branch, Adoption: &rpcAdoption{Ready: true, Task: b, Digest: digest, ShellPID: os.Getpid(), Shell: shell, Source: Agent{PaneID: "w1:p1"}}}
	_ = writeTestJSON(filepath.Join(rpcDir(b.ID), "worker.json"), w)
	os.WriteFile(filepath.Join(cwd, "new"), []byte("changed since startup intent"), 0600)
	if err := rpcServe(Config{}, b.ID); err == nil || !strings.Contains(err.Error(), "checkout changed") {
		t.Fatalf("Ready bypassed validation: %v", err)
	}
	w.Adoption.Task.Status = StatusNeedsMe
	_ = writeTestJSON(filepath.Join(rpcDir(b.ID), "worker.json"), w)
	if err := rpcServe(Config{}, b.ID); err == nil || !strings.Contains(err.Error(), "status/owner changed") {
		t.Fatalf("Ready implicitly cleared blocker: %v", err)
	}
}

func TestRPCAdoptionSharedReservationLock(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	lease, err := rpcLease("b-1")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if _, err := dispatch(Config{}, Herdr{}, "b-1", DispatchOpts{Backend: "herdr"}); err == nil || !strings.Contains(err.Error(), "lease") {
		t.Fatalf("dispatch not serialized: %v", err)
	}
	if _, err := resumeOne(Config{}, Herdr{}, Resumable{Task: Task{ID: "b-1"}}, "pi"); err == nil || !strings.Contains(err.Error(), "lease") {
		t.Fatalf("resume not serialized: %v", err)
	}
}

func TestRPCAdoptionSessionIDMatches(t *testing.T) {
	t.Parallel()
	valid := [][2]string{
		{"b-1", "b-1"},
		{"foo-1.2", "foo-1.2"},
		{"foo-1.2-shift-1", "foo-1.2"},
		{"foo-1.2-shift-2", "foo-1.2"},
		{"foo-1.2-shift-42", "foo-1.2"},
	}
	for _, tc := range valid {
		if !adoptionSessionIDMatches(tc[0], tc[1]) {
			t.Errorf("adoptionSessionIDMatches(%q, %q) = false, want true", tc[0], tc[1])
		}
	}
	invalid := [][2]string{
		{"", "foo-1.2"},
		{"foo-1.2", ""},
		{"other-1", "foo-1.2"},
		{"foo-1.2.1", "foo-1.2"},
		{"foo-1.2-shift-", "foo-1.2"},
		{"foo-1.2-shift-0", "foo-1.2"},
		{"foo-1.2-shift-01", "foo-1.2"},
		{"foo-1.2-shift--1", "foo-1.2"},
		{"foo-1.2-shift-+1", "foo-1.2"},
		{"foo-1.2-shift-abc", "foo-1.2"},
		{"foo-1.2-shift-2-extra", "foo-1.2"},
		{"foo-1.2-shift-99999999999999999999999", "foo-1.2"},
	}
	for _, tc := range invalid {
		if adoptionSessionIDMatches(tc[0], tc[1]) {
			t.Errorf("adoptionSessionIDMatches(%q, %q) = true, want false", tc[0], tc[1])
		}
	}
}

func TestRPCAdoptionPiRuntimeExe(t *testing.T) {
	t.Parallel()
	for _, exe := range []string{
		"/home/u/.local/share/mise/installs/node/26.13.1/bin/node",
		"/usr/bin/nodejs",
		"/usr/bin/node22",
		"/usr/bin/node-22.4",
		"/usr/bin/node (deleted)",
		"/usr/local/bin/bun",
		"/usr/local/bin/deno",
		"/usr/local/bin/pi",
	} {
		if !isPiRuntimeExe(exe) {
			t.Errorf("isPiRuntimeExe(%q) = false, want true", exe)
		}
	}
	for _, exe := range []string{
		"",
		"/usr/bin/sleep",
		"/bin/bash",
		"/usr/bin/zsh",
		"/usr/bin/python3",
		"/usr/local/bin/claude",
		"/usr/local/bin/codex",
		"/usr/local/bin/node_exporter",
		"/usr/local/bin/node-",
	} {
		if isPiRuntimeExe(exe) {
			t.Errorf("isPiRuntimeExe(%q) = true, want false", exe)
		}
	}
}

// startNodeGuardSocket starts a real Node.js process in cwd that rewrites its
// Linux process title to "pi" and serves an authenticated pi control socket at
// piControlSocket(name). It simulates both legacy extensions (omitting pid and
// session metadata on ping) and current extensions.
func startNodeGuardSocket(t *testing.T, name, cwd string, extraEnv []string, pingExtra map[string]any) *exec.Cmd {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	sock := piControlSocket(name)
	extraJSON, err := json.Marshal(pingExtra)
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`
const net = require("node:net");
const fs = require("node:fs");
const path = require("node:path");
const crypto = require("node:crypto");
process.title = "pi";
const sock = %q;
const extra = %s;
fs.mkdirSync(path.dirname(sock), { recursive: true, mode: 0o700 });
try { fs.unlinkSync(sock); } catch {}
const token = crypto.randomBytes(16).toString("hex");
const srv = net.createServer((conn) => {
  let buf = "";
  conn.setEncoding("utf8");
  conn.on("data", (d) => {
    buf += d;
    const nl = buf.indexOf("\n");
    if (nl < 0) return;
    let req;
    try { req = JSON.parse(buf.slice(0, nl)); } catch { conn.end(JSON.stringify({ ok: false, error: "bad" }) + "\n"); return; }
    if (req.token !== token) { conn.end(JSON.stringify({ ok: false, error: "bad token" }) + "\n"); return; }
    if (req.op === "ping") {
      conn.end(JSON.stringify(Object.assign({ ok: true, idle: true }, extra)) + "\n");
      return;
    }
    if (req.op === "ask") {
      conn.end(JSON.stringify({ ok: true, ask: null }) + "\n");
      return;
    }
    conn.end(JSON.stringify({ ok: false, error: "unknown" }) + "\n");
  });
});
srv.listen(sock, () => {
  fs.chmodSync(sock, 0o600);
  fs.writeFileSync(sock + ".token", token, { mode: 0o600 });
  process.stdout.write("ready\n");
});
process.on("SIGTERM", () => {
  srv.close(() => {
    try { fs.unlinkSync(sock); } catch {}
    try { fs.unlinkSync(sock + ".token"); } catch {}
    process.exit(0);
  });
});
setInterval(() => {}, 10000);
`, sock, string(extraJSON))
	cmd := exec.Command("node", "-e", script)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), extraEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("node guard socket did not start: line=%q err=%v", line, err)
	}
	return cmd
}

func TestRPCAdoptionConfiguredEnvDotBranchNodeTitleAndShiftSession(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	t.Setenv("HERDR_PANE_ID", "coordinator:p1")

	// Linked worktree with a dash-normalized branch for dot task ID task-1.2,
	// plus an initialized git submodule.
	repo, _ := initRPCTestGitRepo(t, "main")
	sub := adoptionRepo(t)
	runRPCGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", sub, "nested")
	runRPCGit(t, repo, "commit", "-m", "add submodule")

	wt := filepath.Join(t.TempDir(), "wt-task-1-2")
	runRPCGit(t, repo, "worktree", "add", "-b", "tj/task-1-2-fix-guards", wt, "main")
	runRPCGit(t, wt, "-c", "protocol.file.allow=always", "submodule", "update", "--init")
	cwd, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}

	b := Task{ID: "task-1.2", Title: "Fix guards", Status: StatusInProgress, Assignee: "pi"}
	sessionID := "task-1.2-shift-2"
	sessionFile := filepath.Join(t.TempDir(), "20261214_task-1.2-shift-2.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": sessionID, "cwd": cwd})
	if err := os.WriteFile(sessionFile, append(header, '\n'), 0600); err != nil {
		t.Fatal(err)
	}

	customEnv := []string{
		"PI_LENS_MAX_PROJECT_FILES=50000",
		"ACP_AUTO_APPROVE=1",
		"PI_LENS_LSP_IDLE_EVICT_MS=300000",
	}
	cfg := Config{
		Repo:         repo,
		BranchPrefix: "tj/",
		Agents: map[string]AgentConfig{
			"pi": {
				Args: []string{},
				Env:  customEnv,
			},
		},
	}

	// Simulate an older already-running pi worker whose ping omits pid/session_id/session_file
	// and whose /proc/<pid>/cmdline was rewritten by Node to ["pi"].
	nodeProc := startNodeGuardSocket(t, agentName(b.ID), cwd, customEnv, map[string]any{})
	source := Agent{
		Name:    agentName(b.ID),
		Kind:    "pi",
		Status:  "idle",
		Cwd:     cwd,
		PaneID:  "w2:p1",
		Session: AgentSession{Agent: "pi", Kind: "path", Value: sessionFile},
	}
	wts := []Worktree{{Linked: true, Path: cwd, Branch: "tj/task-1-2-fix-guards"}}

	// 1. Guard-critical env mismatch in [agents.pi] env still fails closed.
	badGuardCfg := cfg
	badGuardCfg.Agents = map[string]AgentConfig{
		"pi": {Args: []string{}, Env: append(append([]string(nil), customEnv...), "QUARTERMASTER_PI_BASH_HOOKS=/different/hooks.sh")},
	}
	h := adoptionHerdr(t, []Agent{source}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: nodeProc.Process.Pid, Argv: []string{"pi"}, Cwd: cwd}},
	}, wts)
	if err := rpcPrepare(badGuardCfg, h, b, source.PaneID); err == nil || !strings.Contains(err.Error(), "guard environment differs") {
		t.Fatalf("guard-critical env drift accepted: %v", err)
	}

	// 2. Full explicit argv that differs from configured guarded launch still fails closed.
	for _, badArgv := range [][]string{
		{"pi", "--approve"},
		{"claude"},
		{"bash"},
		{},
	} {
		hBad := adoptionHerdr(t, []Agent{source}, adoptionProcessInfo{
			ShellPID: os.Getpid(),
			Procs:    []adoptionProcess{{PID: nodeProc.Process.Pid, Argv: badArgv, Cwd: cwd}},
		}, wts)
		if err := rpcPrepare(cfg, hBad, b, source.PaneID); err == nil || !strings.Contains(err.Error(), "argv differs") {
			t.Fatalf("mismatched explicit argv %v accepted: %v", badArgv, err)
		}
	}

	// 3. Bare ["pi"] on a process that does NOT own the guard socket fails closed (SO_PEERCRED + exe).
	stray := exec.Command("sleep", "60")
	stray.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := stray.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stray.Process.Kill(); _ = stray.Wait() }()
	hStray := adoptionHerdr(t, []Agent{source}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: stray.Process.Pid, Argv: []string{"pi"}, Cwd: cwd}},
	}, wts)
	if err := rpcPrepare(cfg, hStray, b, source.PaneID); err == nil {
		t.Fatal("non-pi process with bare [pi] argv accepted")
	}

	// Another Node process that does NOT own the guard socket must also fail SO_PEERCRED.
	otherNode := exec.Command("node", "-e", `process.title="pi"; setInterval(()=>{}, 10000);`)
	otherNode.Dir = cwd
	otherNode.Env = append(os.Environ(), customEnv...)
	otherNode.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := otherNode.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = otherNode.Process.Kill(); _ = otherNode.Wait() }()
	hWrongPeer := adoptionHerdr(t, []Agent{source}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: otherNode.Process.Pid, Argv: []string{"pi"}, Cwd: cwd}},
	}, wts)
	if err := rpcPrepare(cfg, hWrongPeer, b, source.PaneID); err == nil || !strings.Contains(err.Error(), "does not belong to the foreground pi process") {
		t.Fatalf("wrong Node process with bare [pi] argv accepted: %v", err)
	}
	// While otherNode still runs in cwd, adoptionRemaining also blocks prepare.
	if err := rpcPrepare(cfg, h, b, source.PaneID); err == nil || !strings.Contains(err.Error(), "remains in old process session/worktree") {
		t.Fatalf("extra process in worktree accepted: %v", err)
	}
	_ = otherNode.Process.Kill()
	_ = otherNode.Wait()
	_ = stray.Process.Kill()
	_ = stray.Wait()

	// 4. Child task branch and unrelated session ID fail closed.
	childTask := Task{ID: "task-1", Title: "Parent", Status: StatusInProgress, Assignee: "pi"}
	childSource := source
	childSource.Name = agentName(childTask.ID)
	hChild := adoptionHerdr(t, []Agent{childSource}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: nodeProc.Process.Pid, Argv: []string{"pi"}, Cwd: cwd}},
	}, wts)
	if err := rpcPrepare(cfg, hChild, childTask, childSource.PaneID); err == nil || !strings.Contains(err.Error(), "branch does not belong") {
		t.Fatalf("child branch accepted for parent task: %v", err)
	}

	badSessFile := filepath.Join(t.TempDir(), "20261214_unrelated.jsonl")
	badHeader, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "other-bead-shift-1", "cwd": cwd})
	if err := os.WriteFile(badSessFile, append(badHeader, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	badSessSource := source
	badSessSource.Session.Value = badSessFile
	hBadSess := adoptionHerdr(t, []Agent{badSessSource}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: nodeProc.Process.Pid, Argv: []string{"pi"}, Cwd: cwd}},
	}, wts)
	if err := rpcPrepare(cfg, hBadSess, b, source.PaneID); err == nil || !strings.Contains(err.Error(), "session id does not match task") {
		t.Fatalf("unrelated session id accepted: %v", err)
	}

	// 5. Real-world happy path: configured [agents.pi] env + dot-ID dash branch +
	// initialized submodule + Node-rewritten ["pi"] argv + -shift-2 session ID.
	if err := retryTransientProcENOENT(func() error { return rpcPrepare(cfg, h, b, source.PaneID) }); err != nil {
		t.Fatalf("rpcPrepare real-world worker: %v", err)
	}
	var w rpcWorker
	if err := rpcLoad(filepath.Join(rpcDir(b.ID), "worker.json"), &w); err != nil {
		t.Fatal(err)
	}
	if w.Branch != "tj/task-1-2-fix-guards" || w.Adoption == nil || w.Adoption.SessionID != sessionID || w.Adoption.SessionFile != sessionFile {
		t.Fatalf("unexpected worker.json: %+v", w)
	}

	// Gracefully stop the source Node process.
	if err := nodeProc.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = nodeProc.Wait()
	nodeProc.Process = nil

	hStopped := adoptionHerdr(t, nil, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: os.Getpid()}},
	}, wts)

	// 6. Submodule drift between prepare and adopt fails closed!
	subFile := filepath.Join(cwd, "nested", "tracked")
	origSub, err := os.ReadFile(subFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subFile, []byte("drifted after prepare\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := adoptionValidate(hStopped, b, w); err == nil || !strings.Contains(err.Error(), "checkout changed") {
		t.Fatalf("submodule drift between prepare and adopt accepted: %v", err)
	}
	if err := os.WriteFile(subFile, origSub, 0600); err != nil {
		t.Fatal(err)
	}

	// Clean after restoring submodule -> adoptionValidate passes!
	if err := retryTransientProcENOENT(func() error { return adoptionValidate(hStopped, b, w) }); err != nil {
		t.Fatalf("adoptionValidate after clean exit: %v", err)
	}
}

func TestRPCAdoptionGuardMetadataMismatchRefused(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	t.Setenv("HERDR_PANE_ID", "coordinator:p1")

	repo, _ := initRPCTestGitRepo(t, "main")
	wt := filepath.Join(t.TempDir(), "wt-meta")
	runRPCGit(t, repo, "worktree", "add", "-b", "tj/meta-1-check", wt, "main")
	cwd, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	b := Task{ID: "meta-1", Title: "Check", Status: StatusInProgress, Assignee: "pi"}
	sessionFile := filepath.Join(t.TempDir(), "20261214_meta-1.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "meta-1", "cwd": cwd})
	if err := os.WriteFile(sessionFile, append(header, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Repo: repo, BranchPrefix: "tj/", Agents: map[string]AgentConfig{"pi": {Args: []string{}}}}
	nodeProc := startNodeGuardSocket(t, agentName(b.ID), cwd, nil, map[string]any{
		"session_id": "wrong-session-id",
	})
	source := Agent{
		Name:    agentName(b.ID),
		Kind:    "pi",
		Status:  "idle",
		Cwd:     cwd,
		PaneID:  "w2:p1",
		Session: AgentSession{Agent: "pi", Kind: "path", Value: sessionFile},
	}
	h := adoptionHerdr(t, []Agent{source}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: nodeProc.Process.Pid, Argv: []string{"pi"}, Cwd: cwd}},
	}, []Worktree{{Linked: true, Path: cwd, Branch: "tj/meta-1-check"}})
	if err := rpcPrepare(cfg, h, b, source.PaneID); err == nil || !strings.Contains(err.Error(), "guard session id differs") {
		t.Fatalf("mismatched guard session_id accepted: %v", err)
	}
}

func TestRPCAdoptionShiftSessionEndToEndPreservesSessionID(t *testing.T) {
	launch := fixtureSupervisor(t)
	shiftID := "b-1-shift-2"
	file := filepath.Join(stateDir(), "20261214_"+shiftID+".jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": shiftID, "cwd": stateDir()})
	original := append(header, '\n')
	if err := os.WriteFile(file, original, 0600); err != nil {
		t.Fatal(err)
	}
	sid, size, hash, err := adoptionSession(file, stateDir())
	if err != nil || sid != shiftID {
		t.Fatalf("adoptionSession: sid=%q err=%v", sid, err)
	}
	var w rpcWorker
	if err := rpcLoad(filepath.Join(rpcDir("b-1"), "worker.json"), &w); err != nil {
		t.Fatal(err)
	}
	w.Adoption = &rpcAdoption{
		Ready:       true,
		Completed:   true,
		PIDs:        []int{os.Getpid()},
		GuardEnv:    adoptionGuardEnv(os.Environ()),
		SessionID:   sid,
		SessionFile: file,
		SessionSize: size,
		SessionHash: hash,
	}
	if err := writeTestJSON(filepath.Join(rpcDir("b-1"), "worker.json"), w); err != nil {
		t.Fatal(err)
	}
	if err := writeTestJSON(rpcParkPath("b-1"), true); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		cmd := launch()
		r, err := rpcClient("b-1", rpcRequest{Op: "status"})
		if err != nil || r.Status == nil || r.Status.Phase != "parked" || r.Status.SessionID != shiftID || r.Status.SessionFile != file {
			t.Fatalf("round %d: status=%+v err=%v", round, r, err)
		}
		_, _ = rpcClient("b-1", rpcRequest{Op: "stop"})
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRPCAdoptionGuardEnvUnsetEmptyLayerAndBinParity(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	t.Setenv("HERDR_PANE_ID", "coordinator:p1")

	// 1. adoptionGuardEnv must distinguish unset vs empty string and include QUARTERMASTER_BIN.
	base := []string{"HOME=/home/test", "XDG_CONFIG_HOME=/home/test/.config"}
	unsetHooks := adoptionGuardEnv(base)
	emptyHooks := adoptionGuardEnv(append(append([]string(nil), base...), "QUARTERMASTER_PI_BASH_HOOKS="))
	if unsetHooks == emptyHooks {
		t.Fatal("adoptionGuardEnv hashed unset QUARTERMASTER_PI_BASH_HOOKS identically to empty string")
	}
	if emptyHooks != adoptionGuardEnv(append(append([]string(nil), base...), "QUARTERMASTER_PI_BASH_HOOKS=")) {
		t.Fatal("adoptionGuardEnv not deterministic for explicit empty QUARTERMASTER_PI_BASH_HOOKS=")
	}
	unsetBin := adoptionGuardEnv(base)
	emptyBin := adoptionGuardEnv(append(append([]string(nil), base...), "QUARTERMASTER_BIN="))
	customBin := adoptionGuardEnv(append(append([]string(nil), base...), "QUARTERMASTER_BIN=/opt/qm1"))
	otherBin := adoptionGuardEnv(append(append([]string(nil), base...), "QUARTERMASTER_BIN=/opt/qm2"))
	if unsetBin == emptyBin || unsetBin == customBin || customBin == otherBin {
		t.Fatal("adoptionGuardEnv failed to distinguish QUARTERMASTER_BIN presence or value")
	}

	// 2. validateRPCAgentEnv rejects protected runtime/layer keys and malformed entries.
	for _, bad := range []string{
		"NOEQUALS",
		"QUARTERMASTER_LAYER=exec",
		"QUARTERMASTER_COORDINATOR_LAYER=exec",
		"QUARTERMASTER_RPC_PARK_FILE=/tmp/park",
		"QUARTERMASTER_RPC_HANDOFF_FILE=/tmp/handoff",
		"QUARTERMASTER_RPC=0",
		"QUARTERMASTER_BEAD=other",
		"QUARTERMASTER_STATE_DIR=/tmp/state",
		"BEADS_ACTOR=claude",
		"BEADS_DIR=/tmp/beads",
		"HERDR_ENV=1",
		"PI_SESSION_ID=x",
	} {
		if err := validateRPCAgentEnv([]string{bad}); err == nil {
			t.Errorf("validateRPCAgentEnv accepted protected/malformed entry %q", bad)
		}
	}
	if err := validateRPCAgentEnv([]string{"CUSTOM=value", "QUARTERMASTER_BIN=/opt/qm", "QUARTERMASTER_PI_BASH_HOOKS=/h.sh"}); err != nil {
		t.Fatalf("validateRPCAgentEnv rejected safe entries: %v", err)
	}

	// 3. Prepare-time rejections: empty QUARTERMASTER_PI_BASH_HOOKS=, protected layer
	// overrides in [agents.pi] env, and source process running under QUARTERMASTER_LAYER.
	repo, _ := initRPCTestGitRepo(t, "main")
	wt := filepath.Join(t.TempDir(), "wt-guard")
	runRPCGit(t, repo, "worktree", "add", "-b", "tj/grd-1-check", wt, "main")
	cwd, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	b := Task{ID: "grd-1", Title: "Check", Status: StatusInProgress, Assignee: "pi"}
	sessionFile := filepath.Join(t.TempDir(), "20261214_grd-1.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "grd-1", "cwd": cwd})
	if err := os.WriteFile(sessionFile, append(header, '\n'), 0600); err != nil {
		t.Fatal(err)
	}

	// Ensure QUARTERMASTER_PI_BASH_HOOKS and QUARTERMASTER_BIN are unset in both test & source.
	oldHooks, hadHooks := os.LookupEnv("QUARTERMASTER_PI_BASH_HOOKS")
	_ = os.Unsetenv("QUARTERMASTER_PI_BASH_HOOKS")
	t.Cleanup(func() {
		if hadHooks {
			_ = os.Setenv("QUARTERMASTER_PI_BASH_HOOKS", oldHooks)
		}
	})
	oldBin, hadBin := os.LookupEnv("QUARTERMASTER_BIN")
	_ = os.Unsetenv("QUARTERMASTER_BIN")
	t.Cleanup(func() {
		if hadBin {
			_ = os.Setenv("QUARTERMASTER_BIN", oldBin)
		}
	})

	nodeProc := startNodeGuardSocket(t, agentName(b.ID), cwd, nil, map[string]any{
		"session_id":   "grd-1",
		"session_file": sessionFile,
	})
	source := Agent{
		Name:    agentName(b.ID),
		Kind:    "pi",
		Status:  "idle",
		Cwd:     cwd,
		PaneID:  "w2:p1",
		Session: AgentSession{Agent: "pi", Kind: "path", Value: sessionFile},
	}
	wts := []Worktree{{Linked: true, Path: cwd, Branch: "tj/grd-1-check"}}
	h := adoptionHerdr(t, []Agent{source}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: nodeProc.Process.Pid, Argv: []string{"pi"}, Cwd: cwd}},
	}, wts)

	cfgEmptyHooks := Config{Repo: repo, BranchPrefix: "tj/", Agents: map[string]AgentConfig{"pi": {Args: []string{}, Env: []string{"QUARTERMASTER_PI_BASH_HOOKS="}}}}
	if err := rpcPrepare(cfgEmptyHooks, h, b, source.PaneID); err == nil || !strings.Contains(err.Error(), "guard environment differs") {
		t.Fatalf("QUARTERMASTER_PI_BASH_HOOKS= against unset source accepted at prepare: %v", err)
	}

	for _, layerOverride := range []string{"QUARTERMASTER_LAYER=exec", "QUARTERMASTER_COORDINATOR_LAYER=exec"} {
		cfgLayer := Config{Repo: repo, BranchPrefix: "tj/", Agents: map[string]AgentConfig{"pi": {Args: []string{}, Env: []string{layerOverride}}}}
		if err := rpcPrepare(cfgLayer, h, b, source.PaneID); err == nil || !strings.Contains(err.Error(), "protected variable") {
			t.Fatalf("%s accepted at prepare: %v", layerOverride, err)
		}
	}

	// Prepare cleanly with matching unset env, then verify rpcAdopt and rpcServe reject:
	// (a) QUARTERMASTER_PI_BASH_HOOKS= added to [agents.pi] env,
	// (b) QUARTERMASTER_BIN drift between prepare and adopt/serve,
	// (c) QUARTERMASTER_LAYER=exec added to [agents.pi] env.
	goodCfg := Config{Repo: repo, BranchPrefix: "tj/", Agents: map[string]AgentConfig{"pi": {Args: []string{}}}}
	if err := retryTransientProcENOENT(func() error { return rpcPrepare(goodCfg, h, b, source.PaneID) }); err != nil {
		t.Fatalf("rpcPrepare baseline: %v", err)
	}
	cfgBinDrift := Config{Repo: repo, BranchPrefix: "tj/", Agents: map[string]AgentConfig{"pi": {Args: []string{}, Env: []string{"QUARTERMASTER_BIN=/opt/drifted-qm"}}}}
	cfgLayerDrift := Config{Repo: repo, BranchPrefix: "tj/", Agents: map[string]AgentConfig{"pi": {Args: []string{}, Env: []string{"QUARTERMASTER_LAYER=exec"}}}}
	if err := rpcAdopt(cfgEmptyHooks, h, b); err == nil || !strings.Contains(err.Error(), "guard environment changed") {
		t.Fatalf("rpcAdopt accepted QUARTERMASTER_PI_BASH_HOOKS= after unset prepare: %v", err)
	}
	if err := rpcAdopt(cfgBinDrift, h, b); err == nil || !strings.Contains(err.Error(), "guard environment changed") {
		t.Fatalf("rpcAdopt accepted QUARTERMASTER_BIN drift: %v", err)
	}
	if err := rpcAdopt(cfgLayerDrift, h, b); err == nil || !strings.Contains(err.Error(), "protected variable") {
		t.Fatalf("rpcAdopt accepted QUARTERMASTER_LAYER=exec: %v", err)
	}
	var w rpcWorker
	if err := rpcLoad(filepath.Join(rpcDir(b.ID), "worker.json"), &w); err != nil {
		t.Fatal(err)
	}
	if w.Adoption.Ready {
		t.Fatal("failed rpcAdopt unexpectedly flipped Ready=true")
	}
	w.Adoption.Ready = true
	w.Adoption.Completed = true
	if err := writeTestJSON(filepath.Join(rpcDir(b.ID), "worker.json"), w); err != nil {
		t.Fatal(err)
	}
	if err := rpcServe(cfgEmptyHooks, b.ID); err == nil || !strings.Contains(err.Error(), "guard environment changed") {
		t.Fatalf("rpcServe accepted QUARTERMASTER_PI_BASH_HOOKS= after unset prepare: %v", err)
	}
	if err := rpcServe(cfgBinDrift, b.ID); err == nil || !strings.Contains(err.Error(), "guard environment changed") {
		t.Fatalf("rpcServe accepted QUARTERMASTER_BIN drift: %v", err)
	}
	if err := rpcServe(cfgLayerDrift, b.ID); err == nil || !strings.Contains(err.Error(), "protected variable") {
		t.Fatalf("rpcServe accepted QUARTERMASTER_LAYER=exec: %v", err)
	}

	// Source running under QUARTERMASTER_LAYER=exec must also be refused at prepare.
	_ = nodeProc.Process.Kill()
	_ = nodeProc.Wait()
	nodeProc.Process = nil
	b2 := Task{ID: "grd-2", Title: "Check layer", Status: StatusInProgress, Assignee: "pi"}
	wt2 := filepath.Join(t.TempDir(), "wt-guard2")
	runRPCGit(t, repo, "worktree", "add", "-b", "tj/grd-2-check-layer", wt2, "main")
	cwd2, _ := filepath.EvalSymlinks(wt2)
	sess2 := filepath.Join(t.TempDir(), "20261214_grd-2.jsonl")
	hdr2, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "grd-2", "cwd": cwd2})
	if err := os.WriteFile(sess2, append(hdr2, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	layerProc := startNodeGuardSocket(t, agentName(b2.ID), cwd2, []string{"QUARTERMASTER_LAYER=exec"}, map[string]any{
		"session_id":   "grd-2",
		"session_file": sess2,
	})
	src2 := Agent{Name: agentName(b2.ID), Kind: "pi", Status: "idle", Cwd: cwd2, PaneID: "w2:p2", Session: AgentSession{Agent: "pi", Kind: "path", Value: sess2}}
	h2 := adoptionHerdr(t, []Agent{src2}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: layerProc.Process.Pid, Argv: []string{"pi"}, Cwd: cwd2}},
	}, []Worktree{{Linked: true, Path: cwd2, Branch: "tj/grd-2-check-layer"}})
	if err := rpcPrepare(goodCfg, h2, b2, src2.PaneID); err == nil || !strings.Contains(err.Error(), "quartermaster layer") {
		t.Fatalf("source with QUARTERMASTER_LAYER=exec accepted at prepare: %v", err)
	}
}

func TestRPCAdoptionSymlinkedGuardSessionPath(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", rpcTestDir(t))
	t.Setenv("HERDR_PANE_ID", "coordinator:p1")

	repo, _ := initRPCTestGitRepo(t, "main")
	wt := filepath.Join(t.TempDir(), "wt-sym")
	runRPCGit(t, repo, "worktree", "add", "-b", "tj/sym-1-check", wt, "main")
	cwd, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(t.TempDir(), "real")
	if err := os.MkdirAll(realDir, 0700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	b := Task{ID: "sym-1", Title: "Check", Status: StatusInProgress, Assignee: "pi"}
	realSess := filepath.Join(realDir, "20261214_sym-1.jsonl")
	linkSess := filepath.Join(linkDir, "20261214_sym-1.jsonl")
	otherSess := filepath.Join(realDir, "20261214_other.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "sym-1", "cwd": cwd})
	if err := os.WriteFile(realSess, append(header, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherSess, append(header, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if !sameCanonicalPath(realSess, linkSess) {
		t.Fatal("sameCanonicalPath returned false for symlink alias")
	}
	if sameCanonicalPath(realSess, otherSess) {
		t.Fatal("sameCanonicalPath returned true for distinct files")
	}

	cfg := Config{Repo: repo, BranchPrefix: "tj/", Agents: map[string]AgentConfig{"pi": {Args: []string{}}}}
	// 1. Symlinked ping.SessionFile resolving to the same file passes prepare.
	nodeMatch := startNodeGuardSocket(t, agentName(b.ID), cwd, nil, map[string]any{
		"session_id":   "sym-1",
		"session_file": linkSess,
	})
	source := Agent{
		Name:    agentName(b.ID),
		Kind:    "pi",
		Status:  "idle",
		Cwd:     cwd,
		PaneID:  "w2:p1",
		Session: AgentSession{Agent: "pi", Kind: "path", Value: realSess},
	}
	h := adoptionHerdr(t, []Agent{source}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: nodeMatch.Process.Pid, Argv: []string{"pi"}, Cwd: cwd}},
	}, []Worktree{{Linked: true, Path: cwd, Branch: "tj/sym-1-check"}})
	if err := retryTransientProcENOENT(func() error { return rpcPrepare(cfg, h, b, source.PaneID) }); err != nil {
		t.Fatalf("symlinked matching guard session_file refused: %v", err)
	}
	_ = nodeMatch.Process.Kill()
	_ = nodeMatch.Wait()
	nodeMatch.Process = nil

	// 2. Different file fails closed.
	b2 := Task{ID: "sym-2", Title: "Check mismatch", Status: StatusInProgress, Assignee: "pi"}
	wt2 := filepath.Join(t.TempDir(), "wt-sym2")
	runRPCGit(t, repo, "worktree", "add", "-b", "tj/sym-2-check-mismatch", wt2, "main")
	cwd2, _ := filepath.EvalSymlinks(wt2)
	realSess2 := filepath.Join(realDir, "20261214_sym-2.jsonl")
	hdr2, _ := json.Marshal(map[string]any{"type": "session", "version": 3, "id": "sym-2", "cwd": cwd2})
	if err := os.WriteFile(realSess2, append(hdr2, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	nodeMismatch := startNodeGuardSocket(t, agentName(b2.ID), cwd2, nil, map[string]any{
		"session_id":   "sym-2",
		"session_file": otherSess,
	})
	src2 := Agent{Name: agentName(b2.ID), Kind: "pi", Status: "idle", Cwd: cwd2, PaneID: "w2:p2", Session: AgentSession{Agent: "pi", Kind: "path", Value: realSess2}}
	h2 := adoptionHerdr(t, []Agent{src2}, adoptionProcessInfo{
		ShellPID: os.Getpid(),
		Procs:    []adoptionProcess{{PID: nodeMismatch.Process.Pid, Argv: []string{"pi"}, Cwd: cwd2}},
	}, []Worktree{{Linked: true, Path: cwd2, Branch: "tj/sym-2-check-mismatch"}})
	if err := rpcPrepare(cfg, h2, b2, src2.PaneID); err == nil || !strings.Contains(err.Error(), "guard session file differs") {
		t.Fatalf("mismatched guard session_file accepted: %v", err)
	}
}
