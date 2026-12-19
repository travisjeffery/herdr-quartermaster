package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestFormatClockCountdownAndDuration(t *testing.T) {
	countdownCases := []struct {
		d    time.Duration
		want string
	}{
		{-5 * time.Second, "expired"},
		{0, "expired"},
		{time.Nanosecond, "<1m"},
		{45 * time.Second, "<1m"},
		{59*time.Second + 999*time.Millisecond, "<1m"},
		{time.Minute, "1m"},
		{1*time.Minute + 59*time.Second, "1m"},
		{12*time.Minute + 30*time.Second, "12m"},
		{59*time.Minute + 59*time.Second, "59m"},
		{time.Hour, "1h"},
		{1*time.Hour + 42*time.Minute + 59*time.Second, "1h42m"},
		{23*time.Hour + 59*time.Minute, "23h59m"},
		{24 * time.Hour, "1d"},
		{26*time.Hour + 30*time.Minute, "1d2h"},
	}
	for _, tc := range countdownCases {
		if got := formatClockCountdown(tc.d); got != tc.want {
			t.Errorf("formatClockCountdown(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}

	durationCases := []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"},
		{45 * time.Second, "45s"},
		{15 * time.Minute, "15m"},
		{15*time.Minute + 30*time.Second, "15m30s"},
		{time.Hour, "1h"},
		{90 * time.Minute, "1h30m"},
	}
	for _, tc := range durationCases {
		if got := formatClockDuration(tc.d); got != tc.want {
			t.Errorf("formatClockDuration(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}

}

func TestBuildClockSnapshotDelegationWaits(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	dl45 := now.Add(45 * time.Minute)
	dl8 := now.Add(8*time.Minute + 50*time.Second)
	dlPast := now.Add(-2 * time.Minute)
	ds := []Delegation{
		{ID: "dlg-111111111111", Task: "task-1", State: DelegationRunning, Deadline: &dl45},
		{ID: "dlg-222222222222", Task: "task-2", State: DelegationQueued},
		{ID: "dlg-333333333333", Task: "task-1", State: DelegationDone, Terminal: true, Deadline: &dl8},
		{ID: "dlg-444444444444", Task: "task-3", State: DelegationRunning, Deadline: &dlPast},
		{ID: "dlg-555555555555", Task: "task-4", State: DelegationQueued}, // no wait or deadline
		{ID: "dlg-666666666666", Task: "task-5", State: DelegationRunning, Deadline: &dl45},
		{ID: "dlg-777777777777", Task: "task-6", State: DelegationQueued},
	}
	waits := map[string]delegationWaitState{
		"dlg-111111111111": {Deadline: dl8},                        // earlier than persisted 45m deadline
		"dlg-222222222222": {Deadline: now.Add(25 * time.Minute)},  // live --wait only
		"dlg-333333333333": {Deadline: now.Add(2 * time.Minute)},   // terminal: ignored
		"dlg-666666666666": {Deadline: now.Add(-10 * time.Minute)}, // expired wait sidecar: falls back to persisted 45m deadline
		"dlg-777777777777": {Deadline: now.Add(-10 * time.Minute)}, // expired wait sidecar with no persisted deadline: omitted
	}

	snap := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Delegations: ds, WaitByID: waits}, now)
	if len(snap.Delegations) != 4 {
		t.Fatalf("delegation clocks len = %d, want 4: %+v", len(snap.Delegations), snap.Delegations)
	}
	if snap.Delegations[0].ID != "dlg-111111111111" || snap.Delegations[0].Source != "wait" || snap.Delegations[0].Remaining != "8m" || snap.Delegations[0].Expired {
		t.Errorf("delegation[0] = %+v, want dlg-111111111111 wait 8m", snap.Delegations[0])
	}
	if snap.Delegations[1].ID != "dlg-222222222222" || snap.Delegations[1].Source != "wait" || snap.Delegations[1].Remaining != "25m" {
		t.Errorf("delegation[1] = %+v, want dlg-222222222222 wait 25m", snap.Delegations[1])
	}
	if snap.Delegations[2].ID != "dlg-666666666666" || snap.Delegations[2].Source != "deadline" || snap.Delegations[2].Remaining != "45m" || snap.Delegations[2].Expired {
		t.Errorf("delegation[2] = %+v, want dlg-666666666666 persisted deadline 45m", snap.Delegations[2])
	}
	if snap.Delegations[3].ID != "dlg-444444444444" || snap.Delegations[3].Source != "deadline" || !snap.Delegations[3].Expired || snap.Delegations[3].Remaining != "expired" {
		t.Errorf("delegation[3] = %+v, want dlg-444444444444 expired", snap.Delegations[3])
	}

	// Task-scoped snapshot includes only delegations for that task.
	b := Task{ID: "task-1"}
	taskSnap := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Delegations: ds, WaitByID: waits, Task: &b}, now)
	if len(taskSnap.Delegations) != 1 || taskSnap.Delegations[0].ID != "dlg-111111111111" {
		t.Errorf("task-scoped delegations = %+v, want only dlg-111111111111", taskSnap.Delegations)
	}
}

func TestBuildClockSnapshotVerifierFromConfig(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)

	defCfg := defaultConfig()
	defSnap := buildClockSnapshot(clockInputs{Cfg: defCfg}, now)
	if defSnap.Verifier.TimeoutSeconds != int64(verifierTimeLimit(defCfg)/time.Second) ||
		defSnap.Verifier.Timeout != formatClockDuration(verifierTimeLimit(defCfg)) ||
		defSnap.Verifier.MaxRounds != verifierMaxRounds(defCfg) {
		t.Fatalf("default verifier clock = %+v, want timeout=%v rounds=%d",
			defSnap.Verifier, verifierTimeLimit(defCfg), verifierMaxRounds(defCfg))
	}

	customCfg := defaultConfig()
	customCfg.Verifier.Minutes = 25
	customCfg.Verifier.MaxRounds = 4
	customSnap := buildClockSnapshot(clockInputs{Cfg: customCfg}, now)
	if customSnap.Verifier.Timeout != "25m" || customSnap.Verifier.TimeoutSeconds != 1500 || customSnap.Verifier.MaxRounds != 4 {
		t.Fatalf("custom verifier clock = %+v, want 25m/1500s/4", customSnap.Verifier)
	}
}

func TestAttachClocksHeaderPreservesProtocolPrefixes(t *testing.T) {
	clocks := "[quartermaster.clocks] delegation dlg-1 due in 12m · verifier 15m/run"
	cases := []struct {
		name      string
		msg       string
		wantLine1 string
	}{
		{
			name:      "inbox tag",
			msg:       "[quartermaster.inbox] {\"through\":\"0000000000000000001\"}\n[quartermaster ticker: automated, not the user, approves nothing] The inbox has changed.\n",
			wantLine1: "[quartermaster.inbox] {\"through\":\"0000000000000000001\"}",
		},
		{
			name:      "delegation tag",
			msg:       "[quartermaster.delegation] {\"delegation_id\":\"dlg-111111111111\"}\nGoal:\nShip it.\n",
			wantLine1: "[quartermaster.delegation] {\"delegation_id\":\"dlg-111111111111\"}",
		},
		{
			name:      "recovery tag",
			msg:       "[quartermaster.delegation-recovery] {\"delegation_ids\":[\"dlg-111111111111\"]}\nInterrupted.\n",
			wantLine1: "[quartermaster.delegation-recovery] {\"delegation_ids\":[\"dlg-111111111111\"]}",
		},
		{
			name:      "dialog-answer tag",
			msg:       "[quartermaster.dialog-answer] {\"id\":\"d-1\"}\nAnswered.\n",
			wantLine1: "[quartermaster.dialog-answer] {\"id\":\"d-1\"}",
		},
		{
			name:      "single line ticker notice",
			msg:       "[quartermaster ticker: automated, not the user, approves nothing] 2 new inbox item(s).",
			wantLine1: "[quartermaster ticker: automated, not the user, approves nothing] 2 new inbox item(s).",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := attachClocksHeader(tc.msg, clocks)
			lines := strings.Split(got, "\n")
			if len(lines) < 2 {
				t.Fatalf("expected >= 2 lines, got %q", got)
			}
			if lines[0] != tc.wantLine1 {
				t.Errorf("line 1 changed: got %q, want %q", lines[0], tc.wantLine1)
			}
			if lines[1] != clocks {
				t.Errorf("line 2 = %q, want %q", lines[1], clocks)
			}
			// Idempotent: attaching again must not duplicate the clocks line.
			if again := attachClocksHeader(got, clocks); again != got {
				t.Errorf("attachClocksHeader was not idempotent:\nfirst:\n%s\nsecond:\n%s", got, again)
			}
			// Empty clocks line is a no-op.
			if noop := attachClocksHeader(tc.msg, ""); noop != tc.msg {
				t.Errorf("empty clocks mutated message")
			}
		})
	}
}

func TestLoadClockSnapshotEndToEnd(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	cfg := defaultConfig()
	cfg.Verifier.Minutes = 20

	if err := appendJournal(journalRecord{At: now.Add(-15 * time.Minute), Kind: journalCheck, Action: "dispatch", Pass: true}); err != nil {
		t.Fatal(err)
	}
	if err := appendJournal(journalRecord{At: now.Add(-10 * time.Minute), Kind: journalAuto, Task: "task-1", Class: 4}); err != nil {
		t.Fatal(err)
	}
	dl := now.Add(12 * time.Minute)
	d, err := CreateDelegation(DelegationRequest{Goal: "verify rollout", Task: "task-1", Deadline: &dl}, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	snap := loadClockSnapshot(cfg, nil, now)
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal ClockSnapshot: %v", err)
	}
	var roundTrip ClockSnapshot
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("unmarshal ClockSnapshot: %v", err)
	}
	if len(roundTrip.Delegations) != 1 || roundTrip.Delegations[0].ID != d.ID || roundTrip.Delegations[0].Remaining != "12m" {
		t.Errorf("delegations = %+v", roundTrip.Delegations)
	}
	if roundTrip.Verifier.Timeout != "20m" {
		t.Errorf("verifier = %+v", roundTrip.Verifier)
	}
}

func TestCompactClockSnapshotAndWorkerHeaderUntil(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	dl1 := now.Add(5 * time.Minute)
	dl2 := now.Add(15 * time.Minute)
	dl3 := now.Add(25 * time.Minute)
	snap := buildClockSnapshot(clockInputs{
		Cfg: defaultConfig(),
		Delegations: []Delegation{
			{ID: "dlg-111111111111", Task: "b-1", State: DelegationRunning, Deadline: &dl1},
			{ID: "dlg-222222222222", Task: "b-2", State: DelegationRunning, Deadline: &dl2},
			{ID: "dlg-333333333333", Task: "b-3", State: DelegationRunning, Deadline: &dl3},
		},
	}, now)
	comp := compactClockSnapshot(snap)
	if len(comp.Delegations) != 2 || comp.Delegations[0].ID != "dlg-111111111111" || comp.Delegations[1].ID != "dlg-222222222222" {
		t.Fatalf("compactClockSnapshot delegations = %+v, want first 2", comp.Delegations)
	}

	// Worker headers include absolute UTC until timestamps so delayed outbox
	// delivery cannot overstate remaining TTL.
	b := Task{ID: "b-1", Labels: []string{"autonomy:8"}}
	taskSnap := buildClockSnapshot(clockInputs{
		Cfg: defaultConfig(),
		Delegations: []Delegation{
			{ID: "dlg-111111111111", Task: "b-1", State: DelegationRunning, Deadline: &dl1},
		},
		Task: &b,
	}, now)
	hdr := formatWorkerClocksHeader(taskSnap, false)
	for _, want := range []string{
		"delegation dlg-111111111111 deadline 5m (until 15:05Z)",
	} {
		if !strings.Contains(hdr, want) {
			t.Errorf("worker header missing %q: %q", want, hdr)
		}
	}
}
