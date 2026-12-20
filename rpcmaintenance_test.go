package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
)

type rpcMaintenanceFixture struct {
	cfg     Config
	task    Task
	worker  rpcWorker
	env     rpcCleanupEnv
	session string
}

func maintenanceWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func maintenanceRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
func maintenanceGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitRun(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}
func maintenanceFixture(t *testing.T) rpcMaintenanceFixture {
	t.Helper()
	root := t.TempDir()
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	// Do not inherit real state, credentials, sockets, executors or Tasks DB.
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "QUARTERMASTER_STATE_DIR", "QUARTERMASTER_CONFIG_DIR", "BEADS_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(key, filepath.Join(root, key))
	}
	for _, key := range []string{"QUARTERMASTER_EXEC_SOCKET", "HERDR_SOCKET_PATH", "HERDR_BIN_PATH", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	bin := filepath.Join(root, "bin")
	maintenanceWrite(t, filepath.Join(bin, "tasks-stub"), "#!/bin/sh\ncase \"$1\" in\n show) printf '%s\\n' '[{\"id\":\"demo-1\",\"status\":\"closed\"}]';;\n note) exit 0;;\n *) exit 1;;\nesac\n")
	maintenanceWrite(t, filepath.Join(bin, "gh"), "#!/bin/sh\nprintf '[]\\n'\n")
	maintenanceWrite(t, filepath.Join(bin, "herdr"), "#!/bin/sh\nexit 91\n")
	for _, name := range []string{"tasks-stub", "gh", "herdr"} {
		if err := os.Chmod(filepath.Join(bin, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo := filepath.Join(root, "repo")
	lease, err := rpcLease("demo-1")
	if err != nil {
		t.Fatal(err)
	}
	lease.Close()
	w := rpcWorker{Task: "demo-1", Cwd: filepath.Join(rpcDir("demo-1"), "worktree"), Branch: "fixture-work"}
	if err := cloneMaintenanceRepoAndWorktree(repo, w.Cwd); err != nil {
		t.Fatal(err)
	}
	if err := writeTestJSON(filepath.Join(rpcDir(w.Task), "worker.json"), w); err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(rpcDir(w.Task), "sessions", "saved.jsonl")
	header, _ := json.Marshal(map[string]any{"type": "session", "id": "saved-session", "cwd": w.Cwd, "version": 3})
	maintenanceWrite(t, session, string(header)+"\n"+`{"type":"message","id":"m1","message":{"role":"assistant","content":[{"type":"text","text":"full saved transcript"}]}}`+"\n")
	st := rpcStatus{Task: w.Task, Phase: "stopped", SessionID: "saved-session", SessionFile: session}
	if err := writeTestJSON(filepath.Join(rpcDir(w.Task), "status.json"), st); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(rpcDir(w.Task), "requests"), 0700); err != nil {
		t.Fatal(err)
	}
	r := rpcReceipt{ID: "request-1", Hash: "durable-text-hash", State: "accepted", Response: rpcRecord{Type: "response", ID: "request-1", Command: "prompt", Success: true}}
	if err := writeTestJSON(filepath.Join(rpcDir(w.Task), "requests", "request-1.json"), r); err != nil {
		t.Fatal(err)
	}
	response, _ := json.Marshal(r.Response)
	log := string(response) + "\n" + strings.Repeat(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"streamed text"}}`+"\n", 100) + `{"type":"agent_settled"}` + "\n"
	maintenanceWrite(t, filepath.Join(rpcDir(w.Task), "events.jsonl"), log)
	maintenanceWrite(t, filepath.Join(rpcDir(w.Task), "stderr.log"), "diagnostics\n")
	maintenanceWrite(t, filepath.Join(rpcDir(w.Task), "supervisor.log"), "supervisor diagnostics\n")
	maintenanceWrite(t, rpcParkPath(w.Task), "parked evidence")
	maintenanceWrite(t, filepath.Join(stateDir(), "inbox", "archive", "receipt.md"), "archived inbox evidence")
	cfg := Config{Repo: repo, BaseBranch: "main", RPCRetention: RPCRetentionConfig{EventBytes: 2048}}
	return rpcMaintenanceFixture{cfg, Task{ID: w.Task, Status: StatusClosed}, w, rpcCleanupEnv{git: gitRun, merged: func(repo, head, base string) (string, error) { return rpcCleanupMerged(repo, head, base, true) }}, session}
}

func TestRPCRetentionPreservesEvidenceAndReportsGaps(t *testing.T) {
	f := maintenanceFixture(t)
	id := f.task.ID
	paths := []string{f.session, filepath.Join(rpcDir(id), "requests", "request-1.json"), filepath.Join(rpcDir(id), "worker.json"), filepath.Join(rpcDir(id), "status.json"), filepath.Join(rpcDir(id), "lease"), rpcParkPath(id), filepath.Join(rpcDir(id), "stderr.log"), filepath.Join(rpcDir(id), "supervisor.log"), filepath.Join(stateDir(), "inbox", "archive", "receipt.md")}
	before := map[string]string{}
	for _, path := range paths {
		before[path] = maintenanceRead(t, path)
	}
	log := filepath.Join(rpcDir(id), "events.jsonl")
	original := maintenanceRead(t, log)
	page, err := rpcViewRead(id, "events", "")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", id}, "TJ", false, 0, &out); err != nil {
		t.Fatal(err)
	}
	if maintenanceRead(t, log) != original {
		t.Fatal("preview modified log")
	}
	out.Reset()
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", id}, "TJ", true, 0, &out); err != nil {
		t.Fatal(err)
	}
	var report rpcMaintenanceReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	result := maintenanceRead(t, log)
	if !report.Applied || report.After != int64(len(result)) || len(result) > 2048 || !strings.Contains(result, `"id":"request-1"`) {
		t.Fatalf("bad retention: %+v", report)
	}
	for _, path := range paths {
		if maintenanceRead(t, path) != before[path] {
			t.Fatalf("changed protected %s", path)
		}
	}
	replay, err := rpcViewRead(id, "events", page.Cursor)
	if err != nil || !replay.Reset || replay.Gap == "" || len(replay.Events) == 0 || replay.Events[0].Kind != "gap" {
		t.Fatalf("stale replay: %+v %v", replay, err)
	}
	fresh, err := rpcViewRead(id, "events", "")
	if err != nil || len(fresh.Events) == 0 || fresh.Events[0].Kind != "gap" {
		t.Fatalf("fresh replay: %+v %v", fresh, err)
	}
	out.Reset()
	if err := rpcCmd(f.cfg, []string{"output", id}, "TJ", &out); err != nil || !strings.Contains(out.String(), "GAP:") || !strings.Contains(out.String(), "]\n") {
		t.Fatal("raw output hid retention", out.String(), err)
	}
	out.Reset()
	if err := rpcCmd(f.cfg, []string{"receipt", id, "request-1"}, "TJ", &out); err != nil || !strings.Contains(out.String(), "accepted") {
		t.Fatal("receipt no longer reconciles", err)
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", id}, "TJ", true, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	if maintenanceRead(t, log) != result {
		t.Fatal("repeat retention changed bounded log")
	}
	// A new generation can append normally; a second retention keeps cumulative gaps.
	appendLog, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.WriteString(appendLog, strings.Repeat(`{"type":"agent_start"}`+"\n", 200))
	appendLog.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", id}, "TJ", true, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	var gap rpcLogGap
	if err := json.Unmarshal([]byte(strings.SplitN(maintenanceRead(t, log), "\n", 2)[0]), &gap); err != nil {
		t.Fatal(err)
	}
	if gap.Records <= report.Removed {
		t.Fatal("forgot earlier gap", gap)
	}
}

func TestRPCMaintenanceRefusesUnsafeOwners(t *testing.T) {
	for _, tc := range []string{"lease", "live-pid", "working", "failed", "stopping", "graceful-stop-unconfirmed", "status-error", "adopted", "handoff", "incomplete-fork", "fork-session-mismatch", "worktree-free", "foreign-path", "missing-session", "wrong-session", "intent", "steer-intent", "malformed-receipt", "incomplete-receipt", "symlink", "hardlink"} {
		t.Run(tc, func(t *testing.T) {
			f := maintenanceFixture(t)
			id := f.task.ID
			wp := filepath.Join(rpcDir(id), "worker.json")
			sp := filepath.Join(rpcDir(id), "status.json")
			rp := filepath.Join(rpcDir(id), "requests", "request-1.json")
			var st rpcStatus
			if err := rpcLoad(sp, &st); err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "lease":
				l, err := rpcLease(id)
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
			case "live-pid":
				st.PID = os.Getpid()
				_ = writeTestJSON(sp, st)
			case "working":
				// Still working means a pi process exists. A saved phase of
				// working with nobody left alive is the disconnected case,
				// which cleanup accepts on purpose.
				st.Phase, st.ChildPID = tc, os.Getpid()
				_ = writeTestJSON(sp, st)
			case "failed", "stopping":
				st.Phase = tc
				_ = writeTestJSON(sp, st)
			case "graceful-stop-unconfirmed":
				st.Phase, st.GracefulStopRequested = "idle", true
				_ = writeTestJSON(sp, st)
			case "status-error":
				st.Error = rpcStrandedSteering
				_ = writeTestJSON(sp, st)
			case "adopted":
				f.worker.Adoption = &rpcAdoption{}
				_ = writeTestJSON(wp, f.worker)
			case "handoff":
				f.worker.Handoff = &rpcHandoff{}
				_ = writeTestJSON(wp, f.worker)
			case "incomplete-fork":
				f.worker.Fork = &rpcFork{Source: "src-1", SessionID: st.SessionID, SessionFile: st.SessionFile, Ready: false}
				_ = writeTestJSON(wp, f.worker)
			case "fork-session-mismatch":
				f.worker.Fork = &rpcFork{Source: "src-1", SessionID: "other-session", SessionFile: st.SessionFile, Ready: true}
				_ = writeTestJSON(wp, f.worker)
			case "worktree-free":
				f.worker.Cwd = filepath.Join(stateDir(), "roles", id)
				if err := os.MkdirAll(f.worker.Cwd, 0700); err != nil {
					t.Fatal(err)
				}
				f.worker.Branch = ""
				_ = writeTestJSON(wp, f.worker)
			case "foreign-path":
				f.worker.Cwd = f.cfg.Repo
				_ = writeTestJSON(wp, f.worker)
			case "missing-session":
				os.Remove(f.session)
			case "wrong-session":
				st.SessionID = "different-session"
				_ = writeTestJSON(sp, st)
			case "intent":
				_ = writeTestJSON(rp, rpcReceipt{ID: "request-1", State: "intent"})
			case "steer-intent":
				_ = writeTestJSON(filepath.Join(rpcDir(id), "requests", "steer-1.json"), rpcReceipt{ID: "steer-1", Operation: "steer", Hash: "h", State: "intent"})
			case "malformed-receipt":
				maintenanceWrite(t, rp, "{")
			case "incomplete-receipt":
				_ = writeTestJSON(rp, rpcReceipt{ID: "request-1", State: "accepted"})
			case "symlink":
				os.Rename(wp, wp+".saved")
				if err := os.Symlink(wp+".saved", wp); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(wp, wp+".saved"); err != nil {
					t.Fatal(err)
				}
			}
			log := filepath.Join(rpcDir(id), "events.jsonl")
			before := maintenanceRead(t, log)
			for _, op := range []string{"retain", "cleanup"} {
				if err := rpcMaintenanceCmd(f.cfg, []string{op, id}, "TJ", true, 0, io.Discard); err == nil {
					t.Fatal("unsafe maintenance allowed", tc, op)
				}
			}
			if maintenanceRead(t, log) != before {
				t.Fatal("refusal changed log")
			}
			if _, err := os.Stat(f.worker.Cwd); err != nil {
				t.Fatal("refusal removed checkout", err)
			}
		})
	}
}

func TestRPCRetentionRefusesInvalidLogsAndBudgets(t *testing.T) {
	for _, tc := range []string{"disabled", "negative", "partial", "malformed", "protected", "symlink"} {
		t.Run(tc, func(t *testing.T) {
			f := maintenanceFixture(t)
			log := filepath.Join(rpcDir(f.task.ID), "events.jsonl")
			limit := int64(1024)
			switch tc {
			case "disabled":
				limit = 0
				f.cfg.RPCRetention.EventBytes = 0
			case "negative":
				limit = -1
			case "partial":
				maintenanceWrite(t, log, `{"type":"message_update"}`)
			case "malformed":
				maintenanceWrite(t, log, "not json\n")
			case "protected":
				maintenanceWrite(t, log, strings.Repeat(`{"type":"response","command":"future","data":"protected"}`+"\n", 100))
			case "symlink":
				os.Rename(log, log+".saved")
				if err := os.Symlink(log+".saved", log); err != nil {
					t.Fatal(err)
				}
			}
			before := maintenanceRead(t, log)
			if err := rpcMaintenanceCmd(f.cfg, []string{"retain", f.task.ID}, "TJ", true, limit, io.Discard); err == nil {
				t.Fatal("unsafe retention allowed")
			}
			if maintenanceRead(t, log) != before {
				t.Fatal("refusal changed log")
			}
		})
	}
}

func TestRPCCleanupAndInterruptedCompletion(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "interrupted"}[interrupted], func(t *testing.T) {
			f := maintenanceFixture(t)
			original := maintenanceRead(t, f.session)
			if _, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, false, f.env); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(rpcCleanupPath(f.task.ID)); !os.IsNotExist(err) {
				t.Fatal("preview wrote checkpoint", err)
			}
			if interrupted {
				f.env.git = func(dir string, args ...string) (string, error) {
					out, err := gitRun(dir, args...)
					if err == nil && len(args) > 1 && args[0] == "worktree" && args[1] == "remove" {
						return out, errors.New("interrupted after git removed worktree")
					}
					return out, err
				}
			}
			_, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, true, f.env)
			if (err != nil) != interrupted {
				t.Fatalf("remove err=%v", err)
			}
			f.env.git = gitRun
			if _, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, true, f.env); err != nil {
				t.Fatal("cannot reconcile interrupted cleanup", err)
			}
			var checkpoint rpcCleanupRecord
			if err := rpcLoad(rpcCleanupPath(f.task.ID), &checkpoint); err != nil || checkpoint.Phase != "removed" {
				t.Fatal("bad completion", checkpoint, err)
			}
			if _, err := os.Stat(f.worker.Cwd); !os.IsNotExist(err) {
				t.Fatal("checkout retained", err)
			}
			if maintenanceRead(t, f.session) != original || !rpcExists(f.task.ID) {
				t.Fatal("lost saved session/reservation")
			}
			maintenanceGit(t, f.cfg.Repo, "rev-parse", f.worker.Branch) // rollback branch survives
			if err := rpcStart(f.task.ID); err == nil || !strings.Contains(err.Error(), "cleanup") {
				t.Fatal("resume not fenced", err)
			}
			if err := rpcServe(f.cfg, f.task.ID); err == nil || !strings.Contains(err.Error(), "cleanup") {
				t.Fatal("serve not fenced", err)
			}
		})
	}
}

func TestRPCCleanupRefusesUnsafeWorktrees(t *testing.T) {
	for _, tc := range []string{"active", "dirty", "untracked", "ignored", "hidden-index", "unmerged", "detached-head", "locked", "dangling-checkpoint", "interrupted-dirty"} {
		t.Run(tc, func(t *testing.T) {
			f := maintenanceFixture(t)
			switch tc {
			case "active":
				f.task.Status = StatusInProgress
			case "dirty":
				maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "modified")
			case "untracked":
				maintenanceWrite(t, filepath.Join(f.worker.Cwd, "untracked"), "precious")
			case "ignored":
				maintenanceWrite(t, filepath.Join(f.cfg.Repo, ".git", "info", "exclude"), "ignored\n")
				maintenanceWrite(t, filepath.Join(f.worker.Cwd, "ignored"), "precious")
			case "hidden-index":
				maintenanceGit(t, f.worker.Cwd, "update-index", "--skip-worktree", "file")
				maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "hidden local edit")
			case "unmerged":
				maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "new commit")
				maintenanceGit(t, f.worker.Cwd, "commit", "-am", "unmerged")
			case "detached-head":
				maintenanceGit(t, f.worker.Cwd, "checkout", "--detach")
			case "locked":
				maintenanceGit(t, f.cfg.Repo, "worktree", "lock", f.worker.Cwd)
			case "dangling-checkpoint":
				if err := os.Symlink(filepath.Join(rpcDir(f.task.ID), "missing-target"), rpcCleanupPath(f.task.ID)); err != nil {
					t.Fatal(err)
				}
			case "interrupted-dirty":
				f.env.git = func(dir string, args ...string) (string, error) {
					if len(args) > 1 && args[0] == "worktree" && args[1] == "remove" {
						maintenanceWrite(t, filepath.Join(f.worker.Cwd, "untracked"), "keep me")
						return "", errors.New("interrupted")
					}
					return gitRun(dir, args...)
				}
			}
			if _, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, true, f.env); err == nil {
				t.Fatal("unsafe cleanup allowed")
			}
			if _, err := os.Stat(f.worker.Cwd); err != nil {
				t.Fatal("checkout removed", err)
			}
			if tc == "interrupted-dirty" {
				f.env.git = gitRun
				if _, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, true, f.env); err == nil {
					t.Fatal("retry destroyed new dirty files")
				}
				if err := rpcCleanupBarrier(f.task.ID); err == nil {
					t.Fatal("interrupted cleanup did not fence resume")
				}
			}
		})
	}
}

func TestRPCRetentionInterruptedStageAndTUIIsolation(t *testing.T) {
	f := maintenanceFixture(t)
	// A crash before rename can leave a private stage. It is not the log and
	// cannot be interpreted as a gap, a source of receipts, or garbage to sweep.
	staged := filepath.Join(rpcDir(f.task.ID), ".retention-interrupted")
	maintenanceWrite(t, staged, "incomplete staged replacement")
	tui := filepath.Join(filepath.Dir(f.cfg.Repo), "tui-worktree")
	maintenanceGit(t, f.cfg.Repo, "worktree", "add", "-b", "tui-work", tui, "main")
	maintenanceWrite(t, filepath.Join(tui, "untracked"), "TUI draft")
	tuiSession := filepath.Join(os.Getenv("HOME"), ".pi", "agent", "sessions", "tui.jsonl")
	maintenanceWrite(t, tuiSession, "TUI saved session")
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", f.task.ID}, "TJ", true, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"cleanup", f.task.ID}, "TJ", true, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	if maintenanceRead(t, staged) != "incomplete staged replacement" || maintenanceRead(t, tuiSession) != "TUI saved session" || maintenanceRead(t, filepath.Join(tui, "untracked")) != "TUI draft" {
		t.Fatal("unrelated evidence changed")
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"cleanup", "tui-1"}, "TJ", true, 0, io.Discard); err == nil {
		t.Fatal("TUI-only task cleaned")
	}
}

func TestRPCMaintenanceAdmissionAndBreaker(t *testing.T) {
	f := maintenanceFixture(t)
	id := f.task.ID
	log := filepath.Join(rpcDir(id), "events.jsonl")
	before := maintenanceRead(t, log)
	lease, _, _, err := rpcMaintenanceLock(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := rpcServe(f.cfg, id); err == nil || !strings.Contains(err.Error(), "lease") {
		t.Fatal("supervisor entered during maintenance", err)
	}
	lease.Close()
	if err := tripBreaker(id, "repeated maintenance failures", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", id}, "worker", true, 0, io.Discard); !errors.Is(err, errBreaker) {
		t.Fatal("ungated retention", err)
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"cleanup", id}, "worker", true, 0, io.Discard); !errors.Is(err, errBreaker) {
		t.Fatal("ungated cleanup", err)
	}
	if maintenanceRead(t, log) != before {
		t.Fatal("denied gate changed log")
	}
	if _, err := os.Stat(rpcCleanupPath(id)); !os.IsNotExist(err) {
		t.Fatal("denied gate wrote cleanup intent", err)
	}
	// Dry runs remain available while the task is paused.
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", id}, "worker", false, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	maintenanceWrite(t, filepath.Join(bin, "tasks-stub"), "#!/bin/sh\nprintf '%s\\n' '[{\"id\":\"demo-1\",\"status\":\"in_progress\"}]'\n")
	for _, op := range []string{"retain", "cleanup"} {
		if err := rpcMaintenanceCmd(f.cfg, []string{op, id}, "TJ", true, 0, io.Discard); err == nil || !strings.Contains(err.Error(), "active task") {
			t.Fatal("active task permitted", err)
		}
	}
}

func TestRPCCleanupSquashRequiresExactHead(t *testing.T) {
	f := maintenanceFixture(t)
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "squashed change")
	maintenanceGit(t, f.worker.Cwd, "commit", "-am", "feature")
	head := maintenanceGit(t, f.worker.Cwd, "rev-parse", "HEAD")
	maintenanceGit(t, f.cfg.Repo, "merge", "--squash", f.worker.Branch)
	maintenanceGit(t, f.cfg.Repo, "commit", "-m", "squash")
	merged := maintenanceGit(t, f.cfg.Repo, "rev-parse", "HEAD")
	gh := filepath.Join(strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0], "gh")
	// The stub answers the commits/<sha>/pulls shape and logs its argv, so
	// the test can prove the branch name never reaches GitHub: the worker
	// pushed this head as "neutral-name", not as its local branch.
	setPR := func(prHead, merge string, merged bool) {
		at := "null"
		if merged {
			at = `"2026-12-19T22:19:42Z"`
		}
		body := `[{"number":7,"state":"closed","merged_at":` + at + `,"merge_commit_sha":"` + merge + `","head":{"sha":"` + prHead + `","ref":"neutral-name"},"base":{"ref":"main"}}]`
		maintenanceWrite(t, gh, "#!/bin/sh\necho \"$*\" >> \"$(dirname $0)/gh.log\"\nprintf '%s\\n' '"+body+"'\n")
	}
	setPR(strings.Repeat("f", 40), merged, true)
	if _, err := rpcCleanupMerged(f.cfg.Repo, head, "main", true); err == nil {
		t.Fatal("accepted a merged pull request at a different head")
	}
	setPR(head, merged, false)
	if _, err := rpcCleanupMerged(f.cfg.Repo, head, "main", true); err == nil || !strings.Contains(err.Error(), "hasn't merged") {
		t.Fatal("accepted an unmerged pull request", err)
	}
	setPR(head, head, true) // merge commit nowhere near the base
	if _, err := rpcCleanupMerged(f.cfg.Repo, head, "main", true); err == nil || !strings.Contains(err.Error(), "fetch the repository") {
		t.Fatal("accepted a merge commit outside the base", err)
	}
	setPR(head, merged, true)
	proof, err := rpcCleanupMerged(f.cfg.Repo, head, "main", true)
	if err != nil {
		t.Fatal("exact squash merge not recognized", err)
	}
	if !strings.Contains(proof, "PR #7 merged at this exact head (pushed as neutral-name)") || !strings.Contains(proof, "is in main") {
		t.Fatalf("proof doesn't explain itself: %q", proof)
	}
	log := maintenanceRead(t, filepath.Join(filepath.Dir(gh), "gh.log"))
	if !strings.Contains(log, "api repos/{owner}/{repo}/commits/"+head+"/pulls") || strings.Contains(log, f.worker.Branch) {
		t.Fatalf("lookup didn't go by exact head alone:\n%s", log)
	}
	// A head GitHub has never seen is unpushed work, said plainly rather
	// than surfaced as an HTTP error.
	maintenanceWrite(t, gh, "#!/bin/sh\necho \"gh: No commit found for SHA: x (HTTP 422)\" >&2\nexit 1\n")
	if _, err := rpcCleanupMerged(f.cfg.Repo, head, "main", true); err == nil || !strings.Contains(err.Error(), "unpushed") {
		t.Fatal("unpushed head not named as such", err)
	}
	// Other lookup failures fail closed.
	maintenanceWrite(t, gh, "#!/bin/sh\necho \"gh: API rate limit exceeded\" >&2\nexit 1\n")
	if _, err := rpcCleanupMerged(f.cfg.Repo, head, "main", true); err == nil || !strings.Contains(err.Error(), "couldn't ask GitHub") {
		t.Fatal("lookup failure didn't fail closed", err)
	}
	setPR(head, merged, true)
	// The whole command removes it: closed, stopped, clean, squash-merged
	// under another name. The branch and the session stay.
	report, err := rpcMaintenanceOne(f.cfg, "cleanup", f.task.ID, "TJ", true, 0)
	if err != nil || !report.Applied || report.Proof == "" {
		t.Fatalf("cleanup of a squash-merged worktree: %+v, %v", report, err)
	}
	if _, err := os.Stat(f.worker.Cwd); !os.IsNotExist(err) {
		t.Fatal("checkout retained", err)
	}
	maintenanceGit(t, f.cfg.Repo, "rev-parse", f.worker.Branch)
}

func TestRPCCleanupPostMergeWorkAndOriginBase(t *testing.T) {
	f := maintenanceFixture(t)
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "squashed change")
	maintenanceGit(t, f.worker.Cwd, "commit", "-am", "feature")
	head := maintenanceGit(t, f.worker.Cwd, "rev-parse", "HEAD")
	maintenanceGit(t, f.cfg.Repo, "merge", "--squash", f.worker.Branch)
	maintenanceGit(t, f.cfg.Repo, "commit", "-m", "squash")
	merged := maintenanceGit(t, f.cfg.Repo, "rev-parse", "HEAD")
	gh := filepath.Join(strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0], "gh")
	body := `[{"number":7,"state":"closed","merged_at":"2026-12-19T22:19:42Z","merge_commit_sha":"` + merged + `","head":{"sha":"` + head + `","ref":"neutral-name"}}]`
	maintenanceWrite(t, gh, "#!/bin/sh\nprintf '%s\\n' '"+body+"'\n")
	// New commits on a previously merged branch must still be preserved:
	// the pull request contains the old head, not this one.
	maintenanceWrite(t, filepath.Join(f.worker.Cwd, "file"), "later work")
	maintenanceGit(t, f.worker.Cwd, "commit", "-am", "later work")
	if _, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, true, f.env); err == nil {
		t.Fatal("deleted post-merge work")
	}
	if _, err := os.Stat(f.worker.Cwd); err != nil {
		t.Fatal("checkout removed", err)
	}
	// A fetch moves origin/main and not the local branch, so a head that
	// only origin has still counts -- and needs no GitHub call at all.
	later := maintenanceGit(t, f.worker.Cwd, "rev-parse", "HEAD")
	maintenanceGit(t, f.cfg.Repo, "update-ref", "refs/remotes/origin/main", later)
	maintenanceWrite(t, gh, "#!/bin/sh\nexit 91\n")
	proof, err := rpcCleanupMerged(f.cfg.Repo, later, "main", true)
	if err != nil || !strings.Contains(proof, "is in origin/main") {
		t.Fatalf("origin base not accepted: %q, %v", proof, err)
	}
}

func TestRPCCleanupInterruptedRegistrationIsNotPruned(t *testing.T) {
	f := maintenanceFixture(t)
	backup := filepath.Join(filepath.Dir(f.cfg.Repo), "interrupted-checkout")
	f.env.git = func(dir string, args ...string) (string, error) {
		if len(args) > 1 && args[0] == "worktree" && args[1] == "remove" {
			if err := os.Rename(f.worker.Cwd, backup); err != nil {
				t.Fatal(err)
			}
			return "", errors.New("interrupted before registration removed")
		}
		return gitRun(dir, args...)
	}
	if _, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, true, f.env); err == nil {
		t.Fatal("fixture interruption not reported")
	}
	f.env.git = gitRun
	if _, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, true, f.env); err == nil || !strings.Contains(err.Error(), "still registered") {
		t.Fatal("pruned ambiguous registration", err)
	}
	if maintenanceRead(t, filepath.Join(backup, "file")) != "tracked\n" {
		t.Fatal("lost interrupted checkout")
	}
}

func TestRPCMaintenanceRevalidationAndPublicationFailure(t *testing.T) {
	t.Run("ignored-during-merge-lookup", func(t *testing.T) {
		f := maintenanceFixture(t)
		maintenanceWrite(t, filepath.Join(f.cfg.Repo, ".git", "info", "exclude"), "ignored\n")
		f.env.merged = func(_, _, _ string) (string, error) {
			maintenanceWrite(t, filepath.Join(f.worker.Cwd, "ignored"), "precious new file")
			return "head is in main", nil
		}
		if _, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, true, f.env); err == nil || !strings.Contains(err.Error(), "changed during cleanup") {
			t.Fatal("late ignored file lost", err)
		}
		if maintenanceRead(t, filepath.Join(f.worker.Cwd, "ignored")) != "precious new file" {
			t.Fatal("late ignored file changed")
		}
	})
	t.Run("bead-reopened", func(t *testing.T) {
		f := maintenanceFixture(t)
		f.env.recheck = func() error { return errors.New("task reopened") }
		if _, err := rpcRemoveWorktree(f.cfg, f.task, f.worker, true, f.env); err == nil {
			t.Fatal("ignored closed-task recheck")
		}
		if _, err := os.Stat(f.worker.Cwd); err != nil {
			t.Fatal("removed reopened checkout", err)
		}
	})
	t.Run("retention-before-publish", func(t *testing.T) {
		f := maintenanceFixture(t)
		path := filepath.Join(rpcDir(f.task.ID), "events.jsonl")
		before := maintenanceRead(t, path)
		lease, _, _, err := rpcMaintenanceLock(f.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		_, err = rpcRetainEvents(f.task.ID, 2048, true, func() error { return errors.New("publication interrupted") })
		if err == nil || maintenanceRead(t, path) != before {
			t.Fatal("failed publication changed authoritative log", err)
		}
		if _, err := rpcRetainEvents(f.task.ID, 2048, true, nil); err != nil {
			t.Fatal("publication retry failed", err)
		}
	})
}

func TestRPCMaintenanceAuditOnlyAppliedChanges(t *testing.T) {
	f := maintenanceFixture(t)
	bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	maintenanceWrite(t, filepath.Join(bin, "tasks-stub"), "#!/bin/sh\ncase \"$1\" in\n show) printf '%s\\n' '[{\"id\":\"demo-1\",\"status\":\"closed\"}]';;\n note) printf '%s\\n' \"$*\" >> \"$QUARTERMASTER_STATE_DIR/fixture-notes\";;\n *) exit 1;;\nesac\n")
	notes := filepath.Join(stateDir(), "fixture-notes")
	if err := rpcMaintenanceCmd(f.cfg, []string{"cleanup", f.task.ID}, "worker", true, 4096, io.Discard); err == nil {
		t.Fatal("invalid cleanup arguments accepted")
	}
	if _, err := os.Stat(notes); !os.IsNotExist(err) {
		t.Fatal("noted refused action", err)
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", f.task.ID}, "worker", true, 1<<20, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(notes); !os.IsNotExist(err) {
		t.Fatal("noted no-op", err)
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", f.task.ID}, "worker", true, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	before := maintenanceRead(t, notes)
	if !strings.Contains(before, "completed offline RPC retain") {
		t.Fatal("missing applied outcome", before)
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", f.task.ID}, "worker", true, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	if maintenanceRead(t, notes) != before {
		t.Fatal("repeat no-op added audit claim")
	}
}

func TestRPCMaintenanceForkAndSteerCompatibility(t *testing.T) {
	f := maintenanceFixture(t)
	id := f.task.ID
	forkSession := filepath.Join(rpcDir(id), "sessions", "fork.jsonl")
	if err := os.Rename(f.session, forkSession); err != nil {
		t.Fatal(err)
	}
	f.worker.Fork = &rpcFork{Source: "src-1", SessionID: "saved-session", SessionFile: forkSession, Ready: true}
	if err := writeTestJSON(filepath.Join(rpcDir(id), "worker.json"), f.worker); err != nil {
		t.Fatal(err)
	}
	st := rpcStatus{Task: id, Phase: "stopped", SessionID: "saved-session", SessionFile: forkSession}
	if err := writeTestJSON(filepath.Join(rpcDir(id), "status.json"), st); err != nil {
		t.Fatal(err)
	}
	steer := rpcReceipt{ID: "steer-1", Operation: "steer", Hash: rpcMessageHash("steer", "adjust"), State: "accepted", Response: rpcRecord{Type: "response", ID: "steer-1", Command: "steer", Success: true}}
	steerPath := filepath.Join(rpcDir(id), "requests", "steer-1.json")
	if err := writeTestJSON(steerPath, steer); err != nil {
		t.Fatal(err)
	}
	steerResp, _ := json.Marshal(steer.Response)
	logPath := filepath.Join(rpcDir(id), "events.jsonl")
	maintenanceWrite(t, logPath, string(steerResp)+"\n"+maintenanceRead(t, logPath))
	beforeWorker := maintenanceRead(t, filepath.Join(rpcDir(id), "worker.json"))
	beforeSession := maintenanceRead(t, forkSession)
	beforeSteer := maintenanceRead(t, steerPath)
	if err := rpcMaintenanceCmd(f.cfg, []string{"retain", id}, "TJ", true, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(maintenanceRead(t, logPath), `"id":"steer-1"`) {
		t.Fatal("retention dropped protected steer response")
	}
	if err := rpcMaintenanceCmd(f.cfg, []string{"cleanup", id}, "TJ", true, 0, io.Discard); err != nil {
		t.Fatal(err)
	}
	if maintenanceRead(t, filepath.Join(rpcDir(id), "worker.json")) != beforeWorker || maintenanceRead(t, forkSession) != beforeSession || maintenanceRead(t, steerPath) != beforeSteer {
		t.Fatal("maintenance altered fork provenance, session, or steer receipt")
	}
	if err := rpcForkNoCleanup(id); err == nil {
		t.Fatal("cleanup.json did not fence future fork preparation")
	}
}

func TestRPCRetentionConfig(t *testing.T) {
	var cfg Config
	if _, err := toml.Decode("[rpc_retention]\nevent_bytes = 4096\n", &cfg); err != nil || cfg.RPCRetention.EventBytes != 4096 {
		t.Fatal(cfg.RPCRetention, err)
	}
	if defaultConfig().RPCRetention.EventBytes != 0 {
		t.Fatal("retention enabled by default")
	}
}
