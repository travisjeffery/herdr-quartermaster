package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func disposableMainHarness(t *testing.T, env ...string) *execHarness {
	t.Helper()
	h := laneHarness(t, 1, env...)
	h.opts.DisposableMain = true
	return h
}

func settledMainDelegation(t *testing.T, h *execHarness, d Delegation, token string) {
	t.Helper()
	mustEnqueue(t, d)
	execEventually(t, "main delegation is in its held turn", func() bool {
		return h.deliveries(d.ID) == 1 && delegationState(t, d.ID) == DelegationRunning && execStatus(t).Busy
	})
	parkDelegation(t, d.ID)
	h.releaseHold(token)
	execEventually(t, "main delegation settles", func() bool { return !execStatus(t).Busy })
}

func TestExecDisposableMainRotatesAfterEachSettledTurn(t *testing.T) {
	h := disposableMainHarness(t)
	h.start()
	before := execStatus(t)

	first := mustCreateDelegation(t, DelegationRequest{Goal: "first main turn HOLD-first"})
	settledMainDelegation(t, h, first, "first")
	execEventually(t, "first disposable rotation", func() bool {
		st := execStatus(t)
		return st.Alive && !st.Busy && st.SessionID != before.SessionID && st.SessionFile != before.SessionFile &&
			st.ChildPID == before.ChildPID && st.PID == before.PID && st.Generation == before.Generation &&
			st.Rotation != nil && st.Rotation.Reason == "disposable" && st.Rotation.Result == "ready"
	})
	mid := execStatus(t)

	second := mustCreateDelegation(t, DelegationRequest{Goal: "second main turn HOLD-second"})
	settledMainDelegation(t, h, second, "second")
	if r, err := loadCoordinatorExecReceipt(second.ID); err != nil || r.SessionFile != mid.SessionFile {
		t.Fatalf("second delivery session = %q, want rotated session %q (%v)", r.SessionFile, mid.SessionFile, err)
	}
	execEventually(t, "second disposable rotation", func() bool {
		st := execStatus(t)
		return st.SessionID != mid.SessionID && st.ChildPID == before.ChildPID && st.Rotation != nil && st.Rotation.OldID == mid.SessionID
	})
	if got := len(h.launches()); got != 1 {
		t.Fatalf("pi launches = %d, want the main child reused across disposable sessions", got)
	}
	for _, d := range []Delegation{first, second} {
		if n := h.deliveries(d.ID); n != 1 {
			t.Fatalf("%s delivered %d times", d.ID, n)
		}
	}
}

// Real pi does not create the new session's file until its first entry.
// The rotation must still ready on get_state's word alone, not hold.
func TestExecDisposableMainRotatesWhenNewSessionFileNotYetWritten(t *testing.T) {
	h := disposableMainHarness(t, "QM_FAKE_PI_LAZY_SESSION_FILE=1")
	h.start()
	before := execStatus(t)

	first := mustCreateDelegation(t, DelegationRequest{Goal: "lazy file turn HOLD-lazy"})
	settledMainDelegation(t, h, first, "lazy")
	execEventually(t, "disposable rotation readies without a session file", func() bool {
		st := execStatus(t)
		return st.Alive && !st.Busy && st.SessionID != before.SessionID &&
			st.Rotation != nil && st.Rotation.Reason == "disposable" && st.Rotation.Result == "ready" &&
			st.RotationHold == ""
	})
	if _, err := os.Stat(execStatus(t).SessionFile); !os.IsNotExist(err) {
		t.Fatalf("rotated session file stat err = %v, want not-exist (lazy fixture)", err)
	}
}

func TestExecDisposableMainDoesNotDisturbRunningLane(t *testing.T) {
	inbox := &laneInboxFixture{}
	h := disposableMainHarness(t)
	h.opts.UntaskedLanes = true
	h.opts.ReadInbox = inbox.read
	h.start()
	before := execStatus(t)

	laneWork := mustCreateDelegation(t, DelegationRequest{Goal: "lane work HOLD-lane", Bead: "t-lane"})
	mustEnqueue(t, laneWork)
	execEventually(t, "lane is busy", func() bool {
		l, ok := laneFor(t, "t-lane")
		return ok && l.Busy
	})
	lane, _ := laneFor(t, "t-lane")
	lanePID := h.deliveredBy(laneWork.ID)[0]

	at, cur := inboxAt(20)
	inbox.add(InboxItem{Event: Event{Bead: "t-other", Kind: EventNeedsYou, Summary: "unrelated routing update", At: at}, File: "other.json"})
	if _, _, err := notifyCoordinatorExecInbox(cur); err != nil {
		t.Fatal(err)
	}
	execEventually(t, "main rotates while the lane keeps running", func() bool {
		st := execStatus(t)
		l, ok := laneFor(t, "t-lane")
		return st.SessionID != before.SessionID && st.ChildPID == before.ChildPID && ok && l.Busy && l.PID == lane.PID
	})
	if got := h.deliveredBy(laneWork.ID); len(got) != 1 || got[0] != lanePID {
		t.Fatalf("lane deliveries = %v, want only lane pid %d", got, lanePID)
	}

	parkDelegation(t, laneWork.ID)
	h.releaseHold("lane")
	execEventually(t, "lane ends", func() bool { return len(lanesNow(t)) == 0 })
}

func TestExecDisposableMainCancelledRotationKeepsOldSessionUsable(t *testing.T) {
	h := disposableMainHarness(t, "QM_FAKE_PI_NEW_SESSION_CANCEL=1")
	h.start()
	before := execStatus(t)

	first := mustCreateDelegation(t, DelegationRequest{Goal: "cancelled rotation HOLD-first"})
	settledMainDelegation(t, h, first, "first")
	execEventually(t, "cancelled new_session was attempted", func() bool {
		for _, r := range h.records() {
			if r["type"] == "new_session" {
				return true
			}
		}
		return false
	})
	if st := execStatus(t); st.SessionID != before.SessionID || st.ChildPID != before.ChildPID {
		t.Fatalf("cancelled rotation changed the main session: %+v", st)
	}

	second := mustCreateDelegation(t, DelegationRequest{Goal: "next prompt still works HOLD-second"})
	settledMainDelegation(t, h, second, "second")
	if n := h.deliveries(second.ID); n != 1 {
		t.Fatalf("second delegation delivered %d times after a cancelled rotation", n)
	}
}

func TestExecDisposableMainHandsOpenDelegationByReferenceOnce(t *testing.T) {
	h := disposableMainHarness(t)
	h.start()
	before := execStatus(t)
	open := mustCreateDelegation(t, DelegationRequest{Goal: "open main work"})
	mustEnqueue(t, open)
	recoveryCount := func() int {
		n := 0
		for _, p := range h.prompts() {
			if strings.HasPrefix(p, coordinatorExecRecoveryTag) && strings.Contains(p, open.ID) {
				n++
			}
		}
		return n
	}
	execEventually(t, "fresh main receives one recovery handoff and settles", func() bool {
		st := execStatus(t)
		return h.deliveries(open.ID) == 1 && recoveryCount() == 1 && !st.Busy && st.SessionID != before.SessionID
	})
	time.Sleep(100 * time.Millisecond)
	if n := recoveryCount(); n != 1 {
		t.Fatalf("recovery handoffs = %d, want 1", n)
	}
	if n := h.deliveries(open.ID); n != 1 {
		t.Fatalf("open delegation redelivered %d times", n)
	}
}

func TestCoordinatorExecDisposableMainConfig(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	cfg := hostsConfig()
	cfg.DelegatedConfig.TaskCoordinators = 1
	cfg.DelegatedConfig.DisposableMainSessions = true
	cfg.DelegatedConfig.CompactAtTokens = 123456
	opts, err := coordinatorExecOptionsFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.DisposableMain {
		t.Fatal("disposable main option was not enabled with task coordinators")
	}
	if opts.CompactAt != 0 {
		t.Fatalf("disposable main CompactAt = %d, want supervisor compaction off", opts.CompactAt)
	}

	cfg.DelegatedConfig.TaskCoordinators = 0
	opts, err = coordinatorExecOptionsFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if opts.DisposableMain {
		t.Fatal("disposable main option enabled without task coordinators")
	}
	cfgDir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("repo = \"/tmp/repo\"\ncoordinator_mode = \"delegated\"\ncoordinator_agent = \"pi\"\n[delegated]\ntask_coordinators = 1\ndisposable_main_sessions = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.DelegatedConfig.DisposableMainSessions {
		t.Fatalf("parsed delegated config = %+v", parsed.DelegatedConfig)
	}
}
