package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// rotationFixture is a pi-rpc worker supervisor over the fixture pi, whose
// session reports tokens of context, with the [workers] budget and a task
// whose records fill every handoff section.
type rotationFixture struct {
	s        *rpcSupervisor
	prompts  string
	switches string
	compact  string
	wt       string
	mu       sync.Mutex
	notes    []string
	journal  []journalRecord
	armed    []string
}

func newRotationFixture(t *testing.T, tokens, budget int, status string) *rotationFixture {
	t.Helper()
	f := &rotationFixture{
		prompts:  filepath.Join(t.TempDir(), "prompts.log"),
		switches: filepath.Join(t.TempDir(), "switches.log"),
		compact:  filepath.Join(t.TempDir(), "compact.log"),
		wt:       t.TempDir(),
	}
	t.Setenv("QM_RPC_CONTEXT_TOKENS", fmt.Sprint(tokens))
	t.Setenv("QM_RPC_PROMPT_LOG", f.prompts)
	t.Setenv("QM_RPC_NEW_SESSION_LOG", f.switches)
	t.Setenv("QM_RPC_COMPACT_LOG", f.compact)
	if err := os.WriteFile(filepath.Join(f.wt, "wip.go"), []byte("package wip // uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := rpcTestSupervisorState(t)
	f.s = s
	s.cfg = defaultConfig()
	s.contextBudget = budget
	s.worker.Cwd, s.worker.Branch = f.wt, "tj/long-task"
	s.lastReport = "PROGRESS-MARKER: pushed the fix; next: watch CI."
	s.rotationTask = func(id string) (Task, EffectiveRole, error) {
		return Task{
			ID: id, Title: "Long task", Status: status,
			Description: "Do it.\n\n## Acceptance\n- tests pass\n- docs updated",
			Notes:       "NOTE-MARKER: CI was red on vet\nPR: https://github.com/o/r/pull/7",
		}, builtinRolePreset(roleImplementer), nil
	}
	s.rotationEnv = func() shiftEnv {
		return shiftEnv{
			note: func(_, text string) error {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.notes = append(f.notes, text)
				return nil
			},
			inspectGit: func(_, _ string) (shiftGitInfo, error) {
				return shiftGitInfo{
					Branch: "tj/long-task", HeadSHA: strings.Repeat("a", 40),
					Dirty: true, DirtyCount: 1, DirtyFiles: []string{"wip.go"},
					RecentCommits: []string{"abc1234 the fix"},
				}, nil
			},
			loadPR: func(string) (PR, bool) {
				return PR{Number: 7, URL: "https://github.com/o/r/pull/7", State: "OPEN", HeadSHA: strings.Repeat("a", 40)}, true
			},
			loadReview: func(string) (ReviewLoopState, bool, error) {
				return ReviewLoopState{State: "changes_requested", CurrentRound: 2, MaxRounds: 4,
					Rounds: []ReviewRound{{Round: 2, Verdict: "changes_requested", Summary: "REVIEW-MARKER",
						Findings: []ReviewFinding{{Summary: "FINDING-MARKER"}}}}}, true, nil
			},
			loadMilestones: func(string) ([]MilestoneRecord, error) {
				return []MilestoneRecord{{At: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC),
					Phase: "implemented", Status: "ok", Summary: "MILESTONE-MARKER"}}, nil
			},
			journal: func(r journalRecord) error {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.journal = append(f.journal, r)
				return nil
			},
			now: time.Now,
		}
	}
	s.armRotation = func(oldID string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.armed = append(f.armed, oldID)
		return nil
	}
	s.noteTask = func(_, text string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.notes = append(f.notes, text)
		return nil
	}
	p := fixtureProcess(t, s.event)
	s.mu.Lock()
	s.proc = p
	s.mu.Unlock()
	if _, err := p.call("state-"+rpcID(), "get_state", nil, time.Second); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *rotationFixture) sent(t *testing.T) []struct{ Session, Message string } {
	t.Helper()
	b, err := os.ReadFile(f.prompts)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []struct{ Session, Message string }
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var r struct{ Session, Message string }
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (f *rotationFixture) lines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) || strings.TrimSpace(string(b)) == "" {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (f *rotationFixture) status() rpcStatus {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	return f.s.status
}

func (f *rotationFixture) noted() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.notes, "\n")
}

// The acceptance in one pass: past the budget, the next prompt starts a
// fresh session carrying every handoff section the Claude rotation
// carries, in the same worktree, and nothing asks pi to compact.
func TestRPCWorkerRotatesPastBudgetWithShiftHandoff(t *testing.T) {
	f := newRotationFixture(t, 250000, 200000, StatusInProgress)
	old := f.status()
	if old.SessionID != "actual-pi-id" {
		t.Fatalf("fixture session = %+v", old)
	}
	if r := f.s.handle(rpcRequest{Op: "prompt", ID: "p-1", Text: "CI failed: go vet"}); !r.OK {
		t.Fatal(r.Error)
	}
	sent := f.sent(t)
	if len(sent) != 1 || sent[0].Session != "actual-pi-id-fresh-1" {
		t.Fatalf("prompts = %+v", sent)
	}
	for _, want := range []string{
		"Shift Handoff (Shift #1", "tj/long-task", "wip.go", "abc1234 the fix",
		"### Pull request", "https://github.com/o/r/pull/7",
		"### Review loop state", "REVIEW-MARKER", "FINDING-MARKER",
		"### Recent milestones", "MILESTONE-MARKER",
		"### Acceptance checklist", "tests pass", "docs updated",
		"### Recent task notes", "NOTE-MARKER",
		"### Progress note from the previous session", "PROGRESS-MARKER: pushed the fix",
		"context budget: the previous session reached 250000 tokens (budget 200000)",
		"## The message this session starts with", "CI failed: go vet",
	} {
		if !strings.Contains(sent[0].Message, want) {
			t.Errorf("fresh brief lacks %q", want)
		}
	}
	if len(f.lines(t, f.compact)) != 0 {
		t.Fatal("the supervisor still asks pi to compact a worker")
	}
	if len(f.armed) != 1 || f.armed[0] != "actual-pi-id" {
		t.Fatalf("armed switches = %q", f.armed)
	}
	st := f.status()
	if st.SessionID != "actual-pi-id-fresh-1" || st.SessionFile == old.SessionFile {
		t.Fatalf("status after rotation = %+v", st)
	}
	// Git and workspace state are exactly where the old session left them.
	if b, err := os.ReadFile(filepath.Join(f.wt, "wip.go")); err != nil || !strings.Contains(string(b), "uncommitted") {
		t.Fatalf("worktree touched: %q, %v", b, err)
	}
	h, ok, err := loadShiftHandoff("b-1")
	if err != nil || !ok || h.ShiftNumber != 1 || h.PreviousSession != "actual-pi-id" ||
		h.PreviousAgent != "pi" || h.NextAgent != "pi" || h.Workdir != f.wt || !h.Dirty ||
		!strings.Contains(h.Progress, "PROGRESS-MARKER") {
		t.Fatalf("handoff = %+v, %v, %v", h, ok, err)
	}
	if n := f.noted(); !strings.Contains(n, "HANDOFF: shift #1 (pi)") || strings.Contains(n, "PROGRESS-MARKER") {
		t.Fatalf("notes = %q", n)
	}
	if _, err := os.Stat(rpcRotationPendingPath("b-1")); !os.IsNotExist(err) {
		t.Fatal("an accepted prompt left the pending brief behind")
	}
	// The fresh session is small again, so the next prompt is just a prompt.
	if r := f.s.handle(rpcRequest{Op: "prompt", ID: "p-2", Text: "CI passed"}); !r.OK {
		t.Fatal(r.Error)
	}
	if sent := f.sent(t); len(sent) != 2 || sent[1].Message != "CI passed" || sent[1].Session != "actual-pi-id-fresh-1" {
		t.Fatalf("prompts after rotation = %+v", sent)
	}
	if len(f.lines(t, f.switches)) != 1 {
		t.Fatal("rotated a session under the budget")
	}
}

// A worker mid-turn, one with a question open, and the rest of the unsafe
// points: the prompt reaches the old session and no switch is attempted.
func TestRPCWorkerRotatesOnlyAtSafePoint(t *testing.T) {
	event := func(t *testing.T, s *rpcSupervisor, raw string) {
		t.Helper()
		var rec rpcRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			t.Fatal(err)
		}
		if err := s.event([]byte(raw), rec); err != nil {
			t.Fatal(err)
		}
	}
	locked := func(s *rpcSupervisor, fn func()) { s.mu.Lock(); defer s.mu.Unlock(); fn() }
	for name, c := range map[string]struct {
		tokens, budget int
		status         string
		setup          func(t *testing.T, f *rotationFixture)
	}{
		"flag off":      {tokens: 250000, budget: 0, status: StatusInProgress},
		"under budget":  {tokens: 150000, budget: 200000, status: StatusInProgress},
		"needs_me task": {tokens: 250000, budget: 200000, status: StatusNeedsMe},
		"closed task":   {tokens: 250000, budget: 200000, status: StatusClosed},
		"turn running, mid tool call": {tokens: 250000, budget: 200000, status: StatusInProgress, setup: func(t *testing.T, f *rotationFixture) {
			event(t, f.s, `{"type":"agent_start"}`)
			event(t, f.s, `{"type":"tool_execution_start","toolCallId":"t1","toolName":"bash"}`)
		}},
		"question open": {tokens: 250000, budget: 200000, status: StatusInProgress, setup: func(t *testing.T, f *rotationFixture) {
			// Blocked refuses prompts outright, so this pins the rotation
			// guard itself rather than the admission one.
			event(t, f.s, `{"type":"extension_ui_request","method":"setStatus","statusKey":"quartermaster.ask","statusText":"waiting on the operator"}`)
			locked(f.s, func() {
				if f.s.rotationReadyLocked() {
					t.Fatal("a worker with a question open reads as a safe point")
				}
				f.s.status.Phase = "idle" // let the prompt through to prove nothing switched earlier
				f.s.steeringQueued = true
			})
		}},
		"steer queued": {tokens: 250000, budget: 200000, status: StatusInProgress, setup: func(t *testing.T, f *rotationFixture) {
			locked(f.s, func() { f.s.steeringQueued = true })
		}},
		"parked": {tokens: 250000, budget: 200000, status: StatusInProgress, setup: func(t *testing.T, f *rotationFixture) {
			// Parked refuses prompts too; the guard is what matters.
			if err := os.WriteFile(rpcParkPath("b-1"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if p := f.s.rotatePastBudget(); p != nil {
				t.Fatal("a parked worker rotated")
			}
			_ = os.Remove(rpcParkPath("b-1"))
			locked(f.s, func() { f.s.steeringQueued = true })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRotationFixture(t, c.tokens, c.budget, c.status)
			if c.setup != nil {
				c.setup(t, f)
			}
			// A queued steer at rest is stranded steering to the event
			// reader; clear the latch the setup may have used as a fence
			// only where the prompt itself must still go through.
			r := f.s.handle(rpcRequest{Op: "prompt", ID: "p-1", Text: "keep going"})
			if len(f.lines(t, f.switches)) != 0 || len(f.lines(t, f.compact)) != 0 {
				t.Fatalf("switched or compacted at an unsafe point (reply %+v)", r)
			}
			if _, ok, _ := loadShiftHandoff("b-1"); ok {
				t.Fatal("wrote a handoff without rotating")
			}
			if st := f.status(); st.SessionID != "actual-pi-id" {
				t.Fatalf("session changed: %+v", st)
			}
		})
	}
}

// A steer goes into a running turn, so it never rotates, however large the
// session has grown.
func TestRPCSteerNeverRotates(t *testing.T) {
	f := newRotationFixture(t, 900000, 200000, StatusInProgress)
	f.s.mu.Lock()
	f.s.status.Phase, f.s.status.Steering = "working", true
	f.s.mu.Unlock()
	// The fixture reports itself not streaming, so the steer is refused;
	// what matters is that no rotation was attempted on the way.
	_ = f.s.handle(rpcRequest{Op: "steer", ID: "s-1", Text: "stop"})
	if len(f.lines(t, f.switches)) != 0 {
		t.Fatal("a steer rotated the worker")
	}
}

// If pi will not switch, the worker keeps working on the old session, the
// failure is noted and journaled in plain words, and the cooldown keeps
// the next prompt from paying for another handoff.
func TestRPCWorkerRotationFailureKeepsOldSession(t *testing.T) {
	for _, mode := range []string{"cancel", "fail"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("QM_RPC_NEW_SESSION", mode)
			f := newRotationFixture(t, 250000, 200000, StatusInProgress)
			// A real previous shift stands in the one artifact file. The
			// prepared handoff replaced it before pi was asked, so a
			// switch confirmed not to have happened must put it back —
			// otherwise the unmade shift joins the history the next
			// attempt builds on.
			if _, err := saveShiftHandoff(ShiftHandoff{Task: "b-1", ShiftNumber: 3, CreatedAt: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), Reason: "the real shift"}); err != nil {
				t.Fatal(err)
			}
			if r := f.s.handle(rpcRequest{Op: "prompt", ID: "p-1", Text: "keep going"}); !r.OK {
				t.Fatal(r.Error)
			}
			if h, ok, err := loadShiftHandoff("b-1"); err != nil || !ok || h.ShiftNumber != 3 || h.Reason != "the real shift" {
				t.Fatalf("failed rotation left its artifact standing: %+v ok=%v err=%v", h, ok, err)
			}
			if sent := f.sent(t); len(sent) != 1 || sent[0].Session != "actual-pi-id" || sent[0].Message != "keep going" {
				t.Fatalf("prompts = %+v", sent)
			}
			n := f.noted()
			if !strings.Contains(n, "rotating the pi-rpc worker to a fresh session at 250000 tokens (budget 200000) failed") ||
				!strings.Contains(n, "keeps working on the old session") || strings.Contains(n, "HANDOFF:") {
				t.Fatalf("notes = %q", n)
			}
			f.mu.Lock()
			journal := f.journal
			f.mu.Unlock()
			if len(journal) != 1 || journal[0].Kind != journalShift || journal[0].Pass ||
				!strings.Contains(journal[0].Text, "failed") {
				t.Fatalf("journal = %+v", journal)
			}
			if r := f.s.handle(rpcRequest{Op: "prompt", ID: "p-2", Text: "and again"}); !r.OK {
				t.Fatal(r.Error)
			}
			if len(f.lines(t, f.switches)) != 1 {
				t.Fatal("retried the rotation inside its cooldown")
			}
		})
	}
}

// A switch pi will not confirm either way blocks the worker: the prompt is
// not sent to a session nobody can name.
func TestRPCWorkerRotationUnknownBlocks(t *testing.T) {
	t.Setenv("QM_RPC_NEW_SESSION", "partial")
	f := newRotationFixture(t, 250000, 200000, StatusInProgress)
	if r := f.s.handle(rpcRequest{Op: "prompt", ID: "p-1", Text: "keep going"}); r.OK {
		t.Fatalf("prompted an unconfirmable session: %+v", r)
	}
	if len(f.sent(t)) != 0 {
		t.Fatal("a prompt reached pi anyway")
	}
	if st := f.status(); st.Phase != "blocked" || !strings.Contains(st.Error, "outcome is unknown") {
		t.Fatalf("status = %+v", st)
	}
	if n := f.noted(); !strings.Contains(n, "blocked rather than prompted blind") {
		t.Fatalf("notes = %q", n)
	}
}

// The pending brief survives a lost delivery: the next prompt carries the
// handoff again, and an accepted one clears it.
func TestRPCRotationPendingBriefRidesNextPrompt(t *testing.T) {
	f := newRotationFixture(t, 250000, 200000, StatusInProgress)
	pending := f.s.rotatePastBudget()
	if pending == nil {
		t.Fatal("no rotation")
	}
	if _, err := os.Stat(rpcRotationPendingPath("b-1")); err != nil {
		t.Fatal(err)
	}
	if r := f.s.handle(rpcRequest{Op: "prompt", ID: "p-1", Text: "where were we?"}); !r.OK {
		t.Fatal(r.Error)
	}
	sent := f.sent(t)
	if len(sent) != 1 || !strings.Contains(sent[0].Message, "Shift Handoff (Shift #1") ||
		!strings.Contains(sent[0].Message, "where were we?") {
		t.Fatalf("prompts = %+v", sent)
	}
	if len(f.lines(t, f.switches)) != 1 {
		t.Fatal("the pending brief triggered another rotation")
	}
	if _, err := os.Stat(rpcRotationPendingPath("b-1")); !os.IsNotExist(err) {
		t.Fatal("pending brief not cleared")
	}
}

// The progress note comes from the session file when this supervisor did
// not see the turn, and mid-turn tool narration is not a report.
func TestReadPiLastReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	lines := []string{
		`{"type":"session","id":"s-1"}`,
		`{"type":"message","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"calling tools"}]}}`,
		`{"type":"message","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"first report"}]}}`,
		`{"type":"message","message":{"role":"user","content":"more"}}`,
		`{"type":"message","message":{"role":"assistant","stopReason":"stop","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"last report"}]}}`,
		`{"type":"message","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"later narration"}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readPiLastReport(path); got != "last report" {
		t.Fatalf("report = %q", got)
	}
	if got := readPiLastReport(filepath.Join(t.TempDir(), "gone.jsonl")); got != "" {
		t.Fatalf("missing session = %q", got)
	}
}

// The guard extension cancels every native session switch except the one
// the supervisor armed: one switch, the named session, at rest.
func TestPiControlRotateArmsOneSwitch(t *testing.T) {
	t.Setenv("QUARTERMASTER_RPC", "1")
	t.Setenv("QM_TEST_PI_MODE", "rpc")
	t.Setenv("QM_TEST_PI_SESSION", "session-1")
	h := startHarness(t, "b-1")
	c, _ := piControlFor("b-1")
	switchTo := func(reason string) bool {
		h.send("switch " + reason)
		m, _ := h.next(func(m map[string]any) bool { return m["op"] == "switch" })
		cancel, _ := m["cancel"].(bool)
		return cancel
	}
	if !switchTo("new") {
		t.Fatal("an unarmed new-session switch went through")
	}
	if _, err := c.call(piRequest{Op: "rotate", Session: "someone-else"}); err == nil {
		t.Fatal("armed a switch for another session")
	}
	h.send("idle false")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && !v })
	if _, err := c.call(piRequest{Op: "rotate", Session: "session-1"}); err == nil {
		t.Fatal("armed a switch mid-turn")
	}
	h.send("idle true")
	h.next(func(m map[string]any) bool { v, ok := m["idle"].(bool); return ok && v })
	if _, err := c.call(piRequest{Op: "rotate", Session: "session-1"}); err != nil {
		t.Fatal(err)
	}
	// The arm covers a new session only, and the attempt spends it.
	if !switchTo("resume") {
		t.Fatal("the arm let a resume through")
	}
	if !switchTo("new") {
		t.Fatal("a spent arm still worked")
	}
	if _, err := c.call(piRequest{Op: "rotate", Session: "session-1"}); err != nil {
		t.Fatal(err)
	}
	if switchTo("new") {
		t.Fatal("the armed new-session switch was cancelled")
	}
	if !switchTo("new") {
		t.Fatal("the arm was not spent by the switch it let through")
	}
	h.send("fork")
	if m, _ := h.next(func(m map[string]any) bool { return m["op"] == "fork" }); m["cancel"] != true {
		t.Fatal("a fork went through")
	}
}

// pi writes a session file at its first entry, so a rotation no prompt ever
// reached resumes fresh — but only when the pending brief proves nothing is
// being lost.
func TestRPCUnusedRotation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if err := os.MkdirAll(rpcDir("task-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	prev := rpcStatus{SessionID: "fresh-1", SessionFile: "/sessions/fresh.jsonl", Rotations: 1, RotatedFrom: "task-1"}
	if rpcUnusedRotation("task-1", prev) {
		t.Fatal("no pending brief, so nothing proves the session is unused")
	}
	if err := rpcSave(rpcRotationPendingPath("task-1"), rpcRotationPending{
		SessionID: "fresh-1", SessionFile: "/sessions/fresh.jsonl", Brief: "brief",
	}); err != nil {
		t.Fatal(err)
	}
	if !rpcUnusedRotation("task-1", prev) {
		t.Fatal("the pending brief names exactly this session")
	}
	for name, mutate := range map[string]func(*rpcStatus){
		"never rotated":     func(p *rpcStatus) { p.Rotations = 0 },
		"another session":   func(p *rpcStatus) { p.SessionID = "other" },
		"another file":      func(p *rpcStatus) { p.SessionFile = "/sessions/other.jsonl" },
		"no session at all": func(p *rpcStatus) { p.SessionID = "" },
	} {
		p := prev
		mutate(&p)
		if rpcUnusedRotation("task-1", p) {
			t.Fatalf("%s: a missing file must still refuse the resume", name)
		}
	}
	rpcRepointRotationPending("task-1", "fresh-1", "/sessions/renamed.jsonl")
	var pending rpcRotationPending
	if err := rpcLoad(rpcRotationPendingPath("task-1"), &pending); err != nil || pending.SessionFile != "/sessions/renamed.jsonl" {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
}
