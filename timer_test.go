package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func timerTestEnv(t *testing.T, now time.Time, envVars map[string]string) (timerCmdEnv, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	return timerCmdEnv{
		Cfg: defaultConfig(),
		Getenv: func(k string) string {
			if envVars == nil {
				return ""
			}
			return envVars[k]
		},
		Stdout: &out,
		Now:    func() time.Time { return now },
	}, &out
}

func TestTimerCommandRegisteredAndHelp(t *testing.T) {
	cmdRegistryConfig(t)
	t.Setenv("QUARTERMASTER_BEAD", "")

	if !slices.ContainsFunc(registeredCommands(), func(s string) bool {
		return strings.HasPrefix(s, "quartermaster timer ")
	}) {
		t.Fatalf("timer command not registered: %q", registeredCommands())
	}

	helpOut := captureStdout(t, func() {
		if err := run([]string{"timer", "help"}); err != nil {
			t.Fatalf("timer help: %v", err)
		}
	})
	for _, want := range []string{"quartermaster timer add", "quartermaster timer list", "quartermaster timer cancel"} {
		if !strings.Contains(helpOut, want) {
			t.Errorf("timer help missing %q:\n%s", want, helpOut)
		}
	}

	noArgsOut := captureStdout(t, func() {
		if err := run([]string{"timer"}); err != nil {
			t.Fatalf("timer with no args: %v", err)
		}
	})
	if noArgsOut != helpOut {
		t.Errorf("timer with no args differed from timer help")
	}

	// Unknown subcommand exits with invalid_request (10) and emits JSON envelope with --json.
	env, out := timerTestEnv(t, time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC), nil)
	err := timerCmd(env, []string{"bogus", "--json"})
	if exitCodeOf(err) != qmpExitInvalid {
		t.Fatalf("unknown subcommand exit = %d (%v), want %d", exitCodeOf(err), err, qmpExitInvalid)
	}
	var envErr qmpErrorEnvelope
	if jerr := json.Unmarshal(out.Bytes(), &envErr); jerr != nil || envErr.V != qmpVersion || envErr.Error == nil || envErr.Error.Code != qmpInvalidRequest {
		t.Fatalf("unknown subcommand json = %q, err=%v", out.String(), jerr)
	}
}

func TestTimerAddInAndAt(t *testing.T) {
	state := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// 1. --in duration (JSON)
	env, out := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(env, []string{"add", "--task", "task-1", "--in", "30m", "--reason", "check canary rollout", "--json"}); err != nil {
		t.Fatalf("timer add --in: %v", err)
	}
	var t1 Timer
	if err := json.Unmarshal(out.Bytes(), &t1); err != nil {
		t.Fatalf("decode t1: %v (raw: %q)", err, out.String())
	}
	if t1.V != qmpVersion || !validTimerID(t1.ID) || t1.Task != "task-1" ||
		!t1.DueAt.Equal(baseNow.Add(30*time.Minute)) || !t1.CreatedAt.Equal(baseNow) ||
		t1.CreatedBy != defaultConfig().CoordinatorName || t1.Reason != "check canary rollout" ||
		t1.Status != TimerStatusPending || t1.FiredAt != nil || t1.CanceledAt != nil {
		t.Fatalf("unexpected t1: %+v", t1)
	}

	// Verify durable storage permissions and exact JSON on disk.
	dirInfo, err := os.Stat(timersDir())
	if err != nil {
		t.Fatalf("stat timers dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("timers dir mode = %04o, want 0700", perm)
	}
	filePath, err := timerPath(t1.ID)
	if err != nil {
		t.Fatal(err)
	}
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("stat timer file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Errorf("timer file mode = %04o, want 0600", perm)
	}

	// 2. --in with day suffix (plain text)
	env2, out2 := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(env2, []string{"add", "--task", "task-2", "--in", "1d12h", "--reason", "recheck migration"}); err != nil {
		t.Fatalf("timer add --in 1d12h: %v", err)
	}
	if !strings.Contains(out2.String(), "task-2") || !strings.Contains(out2.String(), "2026-12-08T00:00:00Z") || !strings.Contains(out2.String(), "recheck migration") {
		t.Fatalf("unexpected text output: %q", out2.String())
	}

	// 3. --at RFC3339 with non-UTC offset normalized to UTC (JSON)
	env3, out3 := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(env3, []string{"add", "--task", "task-3", "--at", "2026-12-06T10:30:00-05:00", "--reason", "follow up after window", "--json"}); err != nil {
		t.Fatalf("timer add --at: %v", err)
	}
	var t3 Timer
	if err := json.Unmarshal(out3.Bytes(), &t3); err != nil {
		t.Fatalf("decode t3: %v", err)
	}
	wantAt := time.Date(2026, 12, 6, 15, 30, 0, 0, time.UTC)
	if !t3.DueAt.Equal(wantAt) || t3.DueAt.Location() != time.UTC || t3.Status != TimerStatusPending {
		t.Fatalf("unexpected t3: %+v", t3)
	}
}

func TestTimerAddValidation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		args []string
	}{
		{"missing task", []string{"add", "--in", "10m", "--reason", "check"}},
		{"invalid task traversal", []string{"add", "--task", "../escape", "--in", "10m", "--reason", "check"}},
		{"invalid task spaces", []string{"add", "--task", "task 1", "--in", "10m", "--reason", "check"}},
		{"missing reason", []string{"add", "--task", "task-1", "--in", "10m"}},
		{"whitespace reason", []string{"add", "--task", "task-1", "--in", "10m", "--reason", "   \t\n  "}},
		{"nul in reason", []string{"add", "--task", "task-1", "--in", "10m", "--reason", "bad\x00reason"}},
		{"too long reason", []string{"add", "--task", "task-1", "--in", "10m", "--reason", strings.Repeat("a", timerReasonMaxRunes+1)}},
		{"missing deadline", []string{"add", "--task", "task-1", "--reason", "check"}},
		{"both in and at", []string{"add", "--task", "task-1", "--in", "10m", "--at", "2026-12-06T13:00:00Z", "--reason", "check"}},
		{"zero duration", []string{"add", "--task", "task-1", "--in", "0s", "--reason", "check"}},
		{"negative duration", []string{"add", "--task", "task-1", "--in", "-5m", "--reason", "check"}},
		{"bad duration", []string{"add", "--task", "task-1", "--in", "soon", "--reason", "check"}},
		{"in exceeds horizon", []string{"add", "--task", "task-1", "--in", "366d", "--reason", "check"}},
		{"at invalid format", []string{"add", "--task", "task-1", "--at", "2026-12-06 13:00:00", "--reason", "check"}},
		{"at in past", []string{"add", "--task", "task-1", "--at", "2026-12-06T11:59:59Z", "--reason", "check"}},
		{"at equal now", []string{"add", "--task", "task-1", "--at", "2026-12-06T12:00:00Z", "--reason", "check"}},
		{"at exceeds horizon", []string{"add", "--task", "task-1", "--at", "2027-12-07T12:00:01Z", "--reason", "check"}},
		{"extra positional arg", []string{"add", "extra", "--task", "task-1", "--in", "10m", "--reason", "check"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, out := timerTestEnv(t, baseNow, nil)
			args := append(slices.Clone(tc.args), "--json")
			err := timerCmd(env, args)
			if exitCodeOf(err) != qmpExitInvalid {
				t.Fatalf("exit = %d (%v), want %d", exitCodeOf(err), err, qmpExitInvalid)
			}
			var envErr qmpErrorEnvelope
			if jerr := json.Unmarshal(out.Bytes(), &envErr); jerr != nil || envErr.Error == nil || envErr.Error.Code != qmpInvalidRequest {
				t.Fatalf("json error = %q (err=%v)", out.String(), jerr)
			}
		})
	}

	// No timers directory should have been created by rejected adds.
	if _, err := os.Stat(timersDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("rejected adds created timers dir: %v", err)
	}
}

func TestTimerLayer2AndWorkerAccess(t *testing.T) {
	cmdRegistryConfig(t)
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Layer 2 (QUARTERMASTER_LAYER=exec) can add, list, cancel for any task.
	l2Env, l2Out := timerTestEnv(t, baseNow, map[string]string{layerEnv: layerExec})
	if err := timerCmd(l2Env, []string{"add", "--task", "task-a", "--in", "15m", "--reason", "layer2 follow-up", "--json"}); err != nil {
		t.Fatalf("layer2 add: %v", err)
	}
	var l2Timer Timer
	if err := json.Unmarshal(l2Out.Bytes(), &l2Timer); err != nil {
		t.Fatalf("decode l2Timer: %v", err)
	}
	if l2Timer.CreatedBy != coordinatorExecActor {
		t.Fatalf("layer2 created_by = %q, want %q", l2Timer.CreatedBy, coordinatorExecActor)
	}

	// Layer 2 with --by operator is blocked by the Layer-2 operator fence in run().
	t.Setenv(layerEnv, layerExec)
	t.Setenv("QUARTERMASTER_BEAD", "")
	if err := run([]string{"timer", "add", "--task", "task-a", "--in", "15m", "--reason", "nope", "--by", "operator"}); !errors.Is(err, errLayer2Operator) {
		t.Fatalf("layer2 --by operator = %v, want errLayer2Operator", err)
	}
	t.Setenv(layerEnv, "")

	// Worker can add for its own task (explicit --task or omitted default).
	wEnv, wOut := timerTestEnv(t, baseNow, map[string]string{"QUARTERMASTER_BEAD": "task-w1"})
	if err := timerCmd(wEnv, []string{"add", "--in", "20m", "--reason", "worker self follow-up", "--json"}); err != nil {
		t.Fatalf("worker default-task add: %v", err)
	}
	var wTimer Timer
	if err := json.Unmarshal(wOut.Bytes(), &wTimer); err != nil {
		t.Fatalf("decode wTimer: %v", err)
	}
	if wTimer.Task != "task-w1" || wTimer.CreatedBy != "worker:task-w1" {
		t.Fatalf("worker timer = %+v", wTimer)
	}

	// Worker passing --by operator for its own task cannot spoof created_by.
	wSpoofEnv, wSpoofOut := timerTestEnv(t, baseNow, map[string]string{"QUARTERMASTER_BEAD": "task-w1"})
	if err := timerCmd(wSpoofEnv, []string{"add", "--task", "task-w1", "--by", "operator", "--in", "25m", "--reason", "own task check", "--json"}); err != nil {
		t.Fatalf("worker own-task --by operator: %v", err)
	}
	var wSpoof Timer
	if err := json.Unmarshal(wSpoofOut.Bytes(), &wSpoof); err != nil {
		t.Fatalf("decode wSpoof: %v", err)
	}
	if wSpoof.CreatedBy != "worker:task-w1" {
		t.Fatalf("worker spoofed created_by = %q, want worker:task-w1", wSpoof.CreatedBy)
	}

	// End-to-end through run() (main.go -> cmdregistry.go).
	t.Setenv("QUARTERMASTER_BEAD", "")
	addOut := captureStdout(t, func() {
		if err := run([]string{"timer", "add", "--task", "task-e2e", "--in", "10m", "--reason", "end to end check", "--json"}); err != nil {
			t.Fatalf("run timer add: %v", err)
		}
	})
	var e2eTimer Timer
	if err := json.Unmarshal([]byte(addOut), &e2eTimer); err != nil || !validTimerID(e2eTimer.ID) || e2eTimer.Task != "task-e2e" {
		t.Fatalf("run timer add output = %q (%v)", addOut, err)
	}
	listOut := captureStdout(t, func() {
		if err := run([]string{"timer", "list", "--task", "task-e2e", "--json"}); err != nil {
			t.Fatalf("run timer list: %v", err)
		}
	})
	var e2eList struct {
		V      int     `json:"v"`
		Timers []Timer `json:"timers"`
	}
	if err := json.Unmarshal([]byte(listOut), &e2eList); err != nil || len(e2eList.Timers) != 1 || e2eList.Timers[0].ID != e2eTimer.ID {
		t.Fatalf("run timer list output = %q (%v)", listOut, err)
	}
	cancelOut := captureStdout(t, func() {
		if err := run([]string{"timer", "cancel", e2eTimer.ID, "--json"}); err != nil {
			t.Fatalf("run timer cancel: %v", err)
		}
	})
	var e2eCanceled Timer
	if err := json.Unmarshal([]byte(cancelOut), &e2eCanceled); err != nil || e2eCanceled.Status != TimerStatusCanceled {
		t.Fatalf("run timer cancel output = %q (%v)", cancelOut, err)
	}

	// Worker cannot add for another task, even if claiming --by operator.
	for _, extra := range [][]string{nil, {"--by", "operator"}} {
		env, _ := timerTestEnv(t, baseNow, map[string]string{"QUARTERMASTER_BEAD": "task-w1"})
		args := append([]string{"add", "--task", "task-a", "--in", "10m", "--reason", "cross-bead"}, extra...)
		err := timerCmd(env, args)
		if exitCodeOf(err) != qmpExitNotPermitted {
			t.Fatalf("worker cross-task add (%v): exit=%d (%v), want %d", extra, exitCodeOf(err), err, qmpExitNotPermitted)
		}
	}

	// Worker cannot cancel another task's timer, even with --by operator.
	wCancelOther, _ := timerTestEnv(t, baseNow, map[string]string{"QUARTERMASTER_BEAD": "task-w1"})
	if err := timerCmd(wCancelOther, []string{"cancel", l2Timer.ID}); exitCodeOf(err) != qmpExitNotPermitted {
		t.Fatalf("worker cross-task cancel: exit=%d (%v), want %d", exitCodeOf(err), err, qmpExitNotPermitted)
	}

	// Worker can cancel its own timer; Layer 2 can cancel task-a's timer.
	wCancelOwn, _ := timerTestEnv(t, baseNow.Add(time.Minute), map[string]string{"QUARTERMASTER_BEAD": "task-w1"})
	if err := timerCmd(wCancelOwn, []string{"cancel", wTimer.ID, "--json"}); err != nil {
		t.Fatalf("worker own cancel: %v", err)
	}
	l2Cancel, _ := timerTestEnv(t, baseNow.Add(time.Minute), map[string]string{layerEnv: layerExec})
	if err := timerCmd(l2Cancel, []string{"cancel", l2Timer.ID}); err != nil {
		t.Fatalf("layer2 cancel: %v", err)
	}
}

func TestTimerListAndCancel(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	// Empty list on clean state creates no files/dirs and emits [] in JSON.
	envEmpty, outEmpty := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(envEmpty, []string{"list", "--json"}); err != nil {
		t.Fatalf("empty list --json: %v", err)
	}
	var emptyPayload struct {
		V      int     `json:"v"`
		Timers []Timer `json:"timers"`
	}
	if err := json.Unmarshal(outEmpty.Bytes(), &emptyPayload); err != nil || emptyPayload.V != qmpVersion || emptyPayload.Timers == nil || len(emptyPayload.Timers) != 0 {
		t.Fatalf("empty list json = %q (err=%v)", outEmpty.String(), err)
	}
	if _, err := os.Stat(timersDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("list created timers dir on clean state: %v", err)
	}

	// Invalid --task filter on list returns invalid_request.
	envBadFilter, _ := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(envBadFilter, []string{"list", "--task", "../bad"}); exitCodeOf(err) != qmpExitInvalid {
		t.Fatalf("list bad task: exit=%d (%v), want %d", exitCodeOf(err), err, qmpExitInvalid)
	}

	// Empty plain-text list output for pending and --all.
	envEmptyText, outEmptyText := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(envEmptyText, []string{"list"}); err != nil || strings.TrimSpace(outEmptyText.String()) != "no pending timers" {
		t.Fatalf("empty text list = %q, err=%v", outEmptyText.String(), err)
	}
	envEmptyAllText, outEmptyAllText := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(envEmptyAllText, []string{"list", "--all"}); err != nil || strings.TrimSpace(outEmptyAllText.String()) != "no timers" {
		t.Fatalf("empty --all text list = %q, err=%v", outEmptyAllText.String(), err)
	}

	// Cancel missing timer on clean state returns not_found without creating dirs.
	envMissing, _ := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(envMissing, []string{"cancel", "tmr-0123456789ab"}); exitCodeOf(err) != qmpExitNotFound {
		t.Fatalf("cancel missing: exit=%d (%v), want %d", exitCodeOf(err), err, qmpExitNotFound)
	}
	if _, err := os.Stat(timersDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("cancel missing created timers dir: %v", err)
	}

	// Invalid timer ID on cancel returns invalid_request.
	envBadID, _ := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(envBadID, []string{"cancel", "../bad"}); exitCodeOf(err) != qmpExitInvalid {
		t.Fatalf("cancel bad id: exit=%d (%v), want %d", exitCodeOf(err), err, qmpExitInvalid)
	}

	// Add three timers out of due_at order across two tasks.
	tLate, err := addTimer(timerAddRequest{Task: "task-b", DueAt: baseNow.Add(3 * time.Hour), Reason: "late check", CreatedBy: "coordinator", Now: baseNow})
	if err != nil {
		t.Fatal(err)
	}
	tEarly, err := addTimer(timerAddRequest{Task: "task-a", DueAt: baseNow.Add(15 * time.Minute), Reason: "early check", CreatedBy: "coordinator", Now: baseNow})
	if err != nil {
		t.Fatal(err)
	}
	tMid, err := addTimer(timerAddRequest{Task: "task-a", DueAt: baseNow.Add(1 * time.Hour), Reason: "mid check", CreatedBy: "coordinator", Now: baseNow})
	if err != nil {
		t.Fatal(err)
	}

	// Default list returns pending sorted by due_at ascending.
	envList, outList := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(envList, []string{"list", "--json"}); err != nil {
		t.Fatalf("list: %v", err)
	}
	var listRes struct {
		V      int     `json:"v"`
		Timers []Timer `json:"timers"`
	}
	if err := json.Unmarshal(outList.Bytes(), &listRes); err != nil {
		t.Fatal(err)
	}
	if len(listRes.Timers) != 3 || listRes.Timers[0].ID != tEarly.ID || listRes.Timers[1].ID != tMid.ID || listRes.Timers[2].ID != tLate.ID {
		t.Fatalf("list order = %+v", listRes.Timers)
	}

	// Filter by --task.
	envTask, outTask := timerTestEnv(t, baseNow, nil)
	if err := timerCmd(envTask, []string{"list", "--task", "task-b", "--json"}); err != nil {
		t.Fatal(err)
	}
	var taskRes struct {
		Timers []Timer `json:"timers"`
	}
	if err := json.Unmarshal(outTask.Bytes(), &taskRes); err != nil || len(taskRes.Timers) != 1 || taskRes.Timers[0].ID != tLate.ID {
		t.Fatalf("task filter = %q (%v)", outTask.String(), err)
	}

	// Cancel tMid; verify canceled_at set and idempotent repeat cancel.
	cancelAt := baseNow.Add(5 * time.Minute)
	envCancel, outCancel := timerTestEnv(t, cancelAt, nil)
	if err := timerCmd(envCancel, []string{"cancel", tMid.ID, "--json"}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	var canceled Timer
	if err := json.Unmarshal(outCancel.Bytes(), &canceled); err != nil {
		t.Fatal(err)
	}
	if canceled.Status != TimerStatusCanceled || canceled.CanceledAt == nil || !canceled.CanceledAt.Equal(cancelAt) {
		t.Fatalf("canceled = %+v", canceled)
	}

	// Repeat cancel is idempotent and preserves original canceled_at.
	envRepeat, outRepeat := timerTestEnv(t, cancelAt.Add(time.Minute), nil)
	if err := timerCmd(envRepeat, []string{"cancel", tMid.ID}); err != nil {
		t.Fatalf("repeat cancel: %v", err)
	}
	if !strings.Contains(outRepeat.String(), "already canceled") {
		t.Fatalf("repeat cancel output = %q", outRepeat.String())
	}

	// Fire tEarly at due time; then canceling tEarly is refused.
	if _, err := fireDueTimers(timerTickEnv{now: baseNow.Add(15 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	envCancelFired, _ := timerTestEnv(t, baseNow.Add(20*time.Minute), nil)
	if err := timerCmd(envCancelFired, []string{"cancel", tEarly.ID}); exitCodeOf(err) != qmpExitInvalid {
		t.Fatalf("cancel fired: exit=%d (%v), want %d", exitCodeOf(err), err, qmpExitInvalid)
	}

	// Default list now shows only pending (tLate); --all shows all 3 statuses.
	envPending, outPending := timerTestEnv(t, baseNow.Add(20*time.Minute), nil)
	if err := timerCmd(envPending, []string{"list", "--json"}); err != nil {
		t.Fatal(err)
	}
	var pendingRes struct {
		Timers []Timer `json:"timers"`
	}
	if err := json.Unmarshal(outPending.Bytes(), &pendingRes); err != nil || len(pendingRes.Timers) != 1 || pendingRes.Timers[0].ID != tLate.ID {
		t.Fatalf("pending list = %q (%v)", outPending.String(), err)
	}

	envAll, outAll := timerTestEnv(t, baseNow.Add(20*time.Minute), nil)
	if err := timerCmd(envAll, []string{"list", "--all", "--json"}); err != nil {
		t.Fatal(err)
	}
	var allRes struct {
		Timers []Timer `json:"timers"`
	}
	if err := json.Unmarshal(outAll.Bytes(), &allRes); err != nil || len(allRes.Timers) != 3 {
		t.Fatalf("all list = %q (%v)", outAll.String(), err)
	}
	if allRes.Timers[0].Status != TimerStatusFired || allRes.Timers[0].FiredAt == nil ||
		allRes.Timers[1].Status != TimerStatusCanceled || allRes.Timers[1].CanceledAt == nil ||
		allRes.Timers[2].Status != TimerStatusPending {
		t.Fatalf("all statuses = %+v", allRes.Timers)
	}

	// Plain-text --all output includes status, fired/canceled timestamps, and reasons.
	envAllText, outAllText := timerTestEnv(t, baseNow.Add(20*time.Minute), nil)
	if err := timerCmd(envAllText, []string{"list", "--all"}); err != nil {
		t.Fatal(err)
	}
	txt := outAllText.String()
	for _, want := range []string{tEarly.ID, "fired ", tMid.ID, "canceled ", tLate.ID, "pending", "early check", "mid check", "late check"} {
		if !strings.Contains(txt, want) {
			t.Errorf("plain-text --all list missing %q:\n%s", want, txt)
		}
	}
}

func TestTimerTickHookRegisteredAndNoopWithoutTimers(t *testing.T) {
	if !slices.ContainsFunc(registeredTickHooks(), func(h tickHook) bool { return h.Name == "timers" }) {
		t.Fatalf("timers tick hook not registered: %+v", registeredTickHooks())
	}

	withNoTickHooks(t)
	registerTickHook(timersTickHook)
	tk, st, _ := inboxTickerFixture(t)
	state := t.TempDir()
	copyStateTree(t, tickNoopFixture, state)
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-one","title":"Bump the example chart","status":"in_progress"},{"id":"task-two","title":"Apply the example stack","status":"needs_me","notes":"QUESTION: Apply the plan, or hold?\nOPTIONS:\n1. Apply\n2. Hold\nCLASS: 6 — apply to a dev stack"}]`)
	tk.now = func() time.Time { return tickNoopNow }
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	got := readStateTree(t, state)
	for name := range got {
		if strings.HasPrefix(name, "events/") {
			delete(got, name)
		}
	}
	want := readStateTree(t, tickNoopGolden)
	if len(got) != len(want) {
		t.Fatalf("noop file count = %d, want %d", len(got), len(want))
	}
	for name, w := range want {
		if g, ok := got[name]; !ok || !compatOldEqual(g, w) {
			t.Errorf("%s changed on noop timers tick", name)
		}
	}
	if _, err := os.Stat(timersDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("noop tick created timers dir: %v", err)
	}
}

func TestTimerTickHookLifecycleAndIdempotency(t *testing.T) {
	withNoTickHooks(t)
	registerTickHook(timersTickHook)

	tk, st, _ := inboxTickerFixture(t)
	t.Setenv("FIXTURE_ACTIVE", `[{"id":"task-1","title":"Check deployment","status":"in_progress"}]`)
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	dueAt := baseNow.Add(10 * time.Minute)
	tmDue, err := addTimer(timerAddRequest{
		Task:      "task-1",
		DueAt:     dueAt,
		Reason:    "verify post-deploy metrics",
		CreatedBy: "coordinator",
		Now:       baseNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	tmCanceled, err := addTimer(timerAddRequest{
		Task:      "task-1",
		DueAt:     dueAt,
		Reason:    "canceled check",
		CreatedBy: "coordinator",
		Now:       baseNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cancelTimer(tmCanceled.ID, "", baseNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	tmFuture, err := addTimer(timerAddRequest{
		Task:      "task-1",
		DueAt:     baseNow.Add(30 * time.Minute),
		Reason:    "later check",
		CreatedBy: "coordinator",
		Now:       baseNow,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Tick before due_at: nothing fires.
	tk.now = func() time.Time { return dueAt.Add(-time.Second) }
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	if items, err := readInbox(); err != nil || len(items) != 0 {
		t.Fatalf("before due_at inbox = %+v, err=%v", items, err)
	}

	// Tick at exact due_at: tmDue fires once; tmCanceled and tmFuture do not.
	tk.now = func() time.Time { return dueAt }
	if err := tk.once(st); err != nil {
		t.Fatal(err)
	}
	items, err := readInbox()
	if err != nil || len(items) != 1 {
		t.Fatalf("at due_at inbox = %+v, err=%v", items, err)
	}
	ev := items[0]
	if ev.Kind != EventTimerDue || ev.Task != "task-1" || !ev.At.Equal(dueAt) {
		t.Fatalf("unexpected inbox event: %+v", ev)
	}
	if ev.Clears == nil || ev.Clears.Kind != "manual" || ev.Clears.Task != "task-1" || ev.Clears.Key != tmDue.ID {
		t.Fatalf("unexpected Clears: %+v", ev.Clears)
	}
	for _, want := range []string{tmDue.ID, "task-1", dueAt.Format(time.RFC3339), "verify post-deploy metrics"} {
		if !strings.Contains(ev.Summary, want) {
			t.Errorf("summary %q missing %q", ev.Summary, want)
		}
	}

	// Verify timer record updated on disk with fired_at.
	p, _ := timerPath(tmDue.ID)
	reloaded, err := readTimerFile(p, tmDue.ID)
	if err != nil || reloaded.Status != TimerStatusFired || reloaded.FiredAt == nil || !reloaded.FiredAt.Equal(dueAt) {
		t.Fatalf("reloaded fired timer = %+v, err=%v", reloaded, err)
	}
	// Verify autonomy state was not created or mutated.
	if _, err := os.Stat(autonomyStatePath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("timer tick touched autonomy state: %v", err)
	}

	// Repeated ticks with advancing clock must NOT double-fire and must NOT lose the inbox item.
	for _, step := range []time.Duration{time.Minute, 5 * time.Minute, 10 * time.Minute} {
		tk.now = func() time.Time { return dueAt.Add(step) }
		if err := tk.once(st); err != nil {
			t.Fatal(err)
		}
	}
	if items, err := readInbox(); err != nil || len(items) != 1 {
		t.Fatalf("after repeated ticks inbox len = %d (%+v), err=%v", len(items), items, err)
	}

	// Simulated restart (fresh TickerState and Ticker instance) must NOT double-fire tmDue.
	// Even if task-1 is no longer in FIXTURE_ACTIVE (e.g. open or closed), reconcileInbox
	// must not drop the manual timer_due wakeup before it is acknowledged.
	t.Setenv("FIXTURE_ACTIVE", `[]`)
	stRestart := &TickerState{Threads: map[string]Snapshot{}}
	tk.now = func() time.Time { return dueAt.Add(15 * time.Minute) }
	if err := tk.once(stRestart); err != nil {
		t.Fatal(err)
	}
	if items, err := readInbox(); err != nil || len(items) != 1 {
		t.Fatalf("after simulated restart inbox len = %d (%+v), err=%v", len(items), items, err)
	}

	// Explicit inboxDone archives the timer_due item cleanly.
	if n, err := inboxDone([]string{"task-1"}); err != nil || n != 1 {
		t.Fatalf("inboxDone = %d, err=%v", n, err)
	}
	if items, err := readInbox(); err != nil || len(items) != 0 {
		t.Fatalf("after inboxDone inbox = %+v, err=%v", items, err)
	}

	// Canceled timer still canceled; future timer still pending until its due_at.
	pCanceled, _ := timerPath(tmCanceled.ID)
	if got, err := readTimerFile(pCanceled, tmCanceled.ID); err != nil || got.Status != TimerStatusCanceled {
		t.Fatalf("canceled timer = %+v, err=%v", got, err)
	}
	pFuture, _ := timerPath(tmFuture.ID)
	if got, err := readTimerFile(pFuture, tmFuture.ID); err != nil || got.Status != TimerStatusPending {
		t.Fatalf("future timer = %+v, err=%v", got, err)
	}
}

func TestTimerSameTaskSameTickNoCollision(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	dueAt := baseNow.Add(5 * time.Minute)

	tm1, err := addTimer(timerAddRequest{Task: "task-same", DueAt: dueAt, Reason: "first check", CreatedBy: "coordinator", Now: baseNow})
	if err != nil {
		t.Fatal(err)
	}
	tm2, err := addTimer(timerAddRequest{Task: "task-same", DueAt: dueAt, Reason: "second check", CreatedBy: "coordinator", Now: baseNow})
	if err != nil {
		t.Fatal(err)
	}

	tickNow := dueAt.Add(time.Second)
	fired, err := fireDueTimers(timerTickEnv{now: tickNow})
	if err != nil || len(fired) != 2 {
		t.Fatalf("fired = %d, err=%v", len(fired), err)
	}

	items, err := readInbox()
	if err != nil || len(items) != 2 {
		t.Fatalf("want 2 distinct inbox items, got %d (%+v), err=%v", len(items), items, err)
	}
	seenIDs := map[string]bool{}
	for _, it := range items {
		if it.Kind != EventTimerDue || it.Task != "task-same" {
			t.Fatalf("unexpected item: %+v", it)
		}
		if it.At.After(tickNow) {
			t.Errorf("inbox item timestamp %s is after tickNow %s", it.At, tickNow)
		}
		if !coordinatorEventExists(fmt.Sprintf("%019d", it.At.UnixNano()), it.At) {
			t.Errorf("inbox item %s failed coordinatorEventExists verification", it.File)
		}
		if it.Clears != nil {
			seenIDs[it.Clears.Key] = true
		}
	}
	if !seenIDs[tm1.ID] || !seenIDs[tm2.ID] {
		t.Fatalf("expected both %s and %s in inbox, got %+v", tm1.ID, tm2.ID, seenIDs)
	}
}

func TestTimerCrashRecoveryDoesNotDoubleFire(t *testing.T) {
	for _, archived := range []bool{false, true} {
		name := "unread_inbox"
		if archived {
			name = "done_archive"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
			dueAt := baseNow.Add(5 * time.Minute)

			tm, err := addTimer(timerAddRequest{
				Task:      "task-crash",
				DueAt:     dueAt,
				Reason:    "crash recovery test",
				CreatedBy: "coordinator",
				Now:       baseNow,
			})
			if err != nil {
				t.Fatal(err)
			}

			// Simulate crash right after writeEvent succeeded, before timer file was marked fired.
			priorEvent := Event{
				Task:    tm.Task,
				Kind:    EventTimerDue,
				Summary: formatTimerDueSummary(tm),
				At:      dueAt,
				Clears:  &InboxCondition{Kind: "manual", Task: tm.Task, Key: tm.ID},
			}
			if err := writeEvent(priorEvent); err != nil {
				t.Fatal(err)
			}
			if archived {
				if n, err := inboxDone([]string{tm.Task}); err != nil || n != 1 {
					t.Fatalf("archive prior event: n=%d, err=%v", n, err)
				}
			}

			// Next tick must mark timer fired WITHOUT emitting a second inbox event.
			var writes int
			fired, err := fireDueTimers(timerTickEnv{
				now: dueAt.Add(time.Minute),
				writeEvent: func(e Event) error {
					writes++
					return writeEvent(e)
				},
			})
			if err != nil || len(fired) != 1 {
				t.Fatalf("crash recovery fire = %d, err=%v", len(fired), err)
			}
			if writes != 0 {
				t.Fatalf("crash recovery double-fired: writes=%d", writes)
			}
			p, _ := timerPath(tm.ID)
			got, err := readTimerFile(p, tm.ID)
			if err != nil || got.Status != TimerStatusFired || got.FiredAt == nil || !got.FiredAt.Equal(dueAt) {
				t.Fatalf("recovered timer = %+v, err=%v", got, err)
			}
		})
	}
}

func TestTimerWriteEventFailureRetriesNextTick(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	dueAt := baseNow.Add(5 * time.Minute)

	tm, err := addTimer(timerAddRequest{
		Task:      "task-retry",
		DueAt:     dueAt,
		Reason:    "retry after write failure",
		CreatedBy: "coordinator",
		Now:       baseNow,
	})
	if err != nil {
		t.Fatal(err)
	}

	// First tick fails writing inbox event -> timer stays pending.
	fired, err := fireDueTimers(timerTickEnv{
		now:        dueAt,
		writeEvent: func(Event) error { return errors.New("disk full") },
	})
	if err == nil || len(fired) != 0 {
		t.Fatalf("expected writeEvent failure, got fired=%d err=%v", len(fired), err)
	}
	p, _ := timerPath(tm.ID)
	if got, err := readTimerFile(p, tm.ID); err != nil || got.Status != TimerStatusPending {
		t.Fatalf("after failed inbox write timer = %+v, err=%v", got, err)
	}

	// Next tick succeeds and drops exactly one inbox event.
	fired, err = fireDueTimers(timerTickEnv{now: dueAt.Add(time.Minute)})
	if err != nil || len(fired) != 1 {
		t.Fatalf("retry tick fired=%d err=%v", len(fired), err)
	}
	if items, err := readInbox(); err != nil || len(items) != 1 || items[0].Kind != EventTimerDue {
		t.Fatalf("inbox after retry = %+v, err=%v", items, err)
	}
}

func TestTimerCorruptFileDoesNotBlockValidTimers(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	dueAt := baseNow.Add(5 * time.Minute)

	tm, err := addTimer(timerAddRequest{
		Task:      "task-good",
		DueAt:     dueAt,
		Reason:    "valid timer",
		CreatedBy: "coordinator",
		Now:       baseNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	corruptPath := filepath.Join(timersDir(), "tmr-deadbeef0000.json")
	if err := os.WriteFile(corruptPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}

	fired, err := fireDueTimers(timerTickEnv{now: dueAt})
	if err == nil {
		t.Fatal("expected error reporting corrupt timer file")
	}
	if len(fired) != 1 || fired[0].ID != tm.ID {
		t.Fatalf("valid timer did not fire alongside corrupt file: %+v", fired)
	}
	if items, err := readInbox(); err != nil || len(items) != 1 || items[0].Task != "task-good" {
		t.Fatalf("inbox = %+v, err=%v", items, err)
	}
}

func TestTimerConcurrentAddCancelAndTickRace(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	baseNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	const (
		addWorkers  = 6
		perWorker   = 8
		tickWorkers = 4
	)

	var (
		mu       sync.Mutex
		addedIDs []string
		canceled = map[string]bool{}
		errCount atomic.Int64
	)

	var wg sync.WaitGroup
	// Concurrent adders (some immediately canceled, some left to fire).
	for w := range addWorkers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range perWorker {
				due := baseNow.Add(time.Duration(i+1) * time.Minute)
				tm, err := addTimer(timerAddRequest{
					Task:      fmt.Sprintf("task-%d", worker%3),
					DueAt:     due,
					Reason:    fmt.Sprintf("worker %d check %d", worker, i),
					CreatedBy: fmt.Sprintf("worker:task-%d", worker%3),
					Now:       baseNow,
				})
				if err != nil {
					errCount.Add(1)
					continue
				}
				mu.Lock()
				addedIDs = append(addedIDs, tm.ID)
				mu.Unlock()
				if i%4 == 0 {
					// Cancel before tick clock reaches this timer (or race with ticker).
					res, _, cerr := cancelTimer(tm.ID, "", baseNow.Add(30*time.Second))
					if cerr == nil && res.Status == TimerStatusCanceled {
						mu.Lock()
						canceled[tm.ID] = true
						mu.Unlock()
					}
				}
				if _, lerr := listTimers(timerListFilter{All: true}); lerr != nil {
					errCount.Add(1)
				}
			}
		}(w)
	}

	// Concurrent tickers firing timers as clocks advance.
	for tk := range tickWorkers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := 1; step <= perWorker+2; step++ {
				now := baseNow.Add(time.Duration(step) * time.Minute)
				if _, err := fireDueTimers(timerTickEnv{now: now}); err != nil {
					errCount.Add(1)
				}
			}
		}(tk)
	}

	wg.Wait()

	// Final sweep past all deadlines so every non-canceled timer has fired.
	finalNow := baseNow.Add(time.Duration(perWorker+5) * time.Minute)
	if _, err := fireDueTimers(timerTickEnv{now: finalNow}); err != nil {
		t.Fatalf("final sweep: %v", err)
	}
	if errCount.Load() != 0 {
		t.Fatalf("unexpected concurrent errors: %d", errCount.Load())
	}

	all, err := listTimers(timerListFilter{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != addWorkers*perWorker {
		t.Fatalf("total timers = %d, want %d", len(all), addWorkers*perWorker)
	}

	// Inspect inbox: every fired timer appears EXACTLY ONCE, and ZERO canceled timers appear.
	items, err := readInbox()
	if err != nil {
		t.Fatal(err)
	}
	inboxCount := map[string]int{}
	for _, it := range items {
		if it.Kind != EventTimerDue || it.Clears == nil {
			t.Fatalf("unexpected inbox item: %+v", it)
		}
		inboxCount[it.Clears.Key]++
	}

	firedCount := 0
	for _, tm := range all {
		switch tm.Status {
		case TimerStatusFired:
			firedCount++
			if tm.FiredAt == nil {
				t.Errorf("timer %s marked fired without fired_at", tm.ID)
			}
			if inboxCount[tm.ID] != 1 {
				t.Errorf("fired timer %s inbox count = %d, want 1", tm.ID, inboxCount[tm.ID])
			}
			if canceled[tm.ID] {
				t.Errorf("timer %s was recorded both canceled and fired", tm.ID)
			}
		case TimerStatusCanceled:
			if tm.CanceledAt == nil {
				t.Errorf("timer %s marked canceled without canceled_at", tm.ID)
			}
			if inboxCount[tm.ID] != 0 {
				t.Errorf("canceled timer %s emitted %d inbox events, want 0", tm.ID, inboxCount[tm.ID])
			}
		default:
			t.Errorf("timer %s left in status %q after final sweep", tm.ID, tm.Status)
		}
	}
	if len(items) != firedCount {
		t.Fatalf("inbox items = %d, want %d fired timers", len(items), firedCount)
	}
}
