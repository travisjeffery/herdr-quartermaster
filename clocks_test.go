package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

	if got := formatClockResetIn(0); got != "<1m" {
		t.Errorf("formatClockResetIn(0) = %q, want <1m", got)
	}
	if got := formatClockResetIn(18*time.Minute + 40*time.Second); got != "18m" {
		t.Errorf("formatClockResetIn(18m40s) = %q, want 18m", got)
	}
}

func TestBuildClockSnapshotLeaseTTLs(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	state := autonomyState{
		Leases: map[string]autonomyLease{
			"":       {Level: 8, Until: now.Add(1*time.Hour + 42*time.Minute + 20*time.Second)},
			"task-1": {Level: 9, Until: now.Add(12*time.Minute + 10*time.Second)},
			"task-2": {Level: 8, Until: now.Add(40 * time.Second)},
			"task-3": {Level: 8, Until: now.Add(-5 * time.Minute)},
		},
	}

	// Fleet snapshot orders active leases soonest-expiring first, then expired.
	fleet := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Autonomy: state}, now)
	if len(fleet.Leases) != 4 {
		t.Fatalf("fleet leases len = %d, want 4: %+v", len(fleet.Leases), fleet.Leases)
	}
	wantOrder := []struct {
		target  string
		level   int
		rem     string
		expired bool
	}{
		{"task-2", 8, "<1m", false},
		{"task-1", 9, "12m", false},
		{"global", 8, "1h42m", false},
		{"task-3", 8, "expired", true},
	}
	for i, want := range wantOrder {
		got := fleet.Leases[i]
		if got.Target != want.target || got.Level != want.level || got.Remaining != want.rem || got.Expired != want.expired {
			t.Errorf("lease[%d] = %+v, want %+v", i, got, want)
		}
	}

	// Bead with its own standing level must NOT inherit the global L8 lease.
	ownStanding := Bead{ID: "task-own", Labels: []string{"autonomy:4"}}
	ownSnap := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Autonomy: state, Bead: &ownStanding}, now)
	if len(ownSnap.Leases) != 0 {
		t.Errorf("bead with own standing level inherited global lease: %+v", ownSnap.Leases)
	}

	// Bead without an own-level label inherits the global lease.
	inherit := Bead{ID: "task-global"}
	inhSnap := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Autonomy: state, Bead: &inherit}, now)
	if len(inhSnap.Leases) != 1 || inhSnap.Leases[0].Target != "global" || inhSnap.Leases[0].Remaining != "1h42m" {
		t.Errorf("inheriting bead lease = %+v, want global 1h42m", inhSnap.Leases)
	}

	// Bead with its own lease gets its per-bead lease.
	ownLeased := Bead{ID: "task-1", Labels: []string{"autonomy:9"}}
	leasedSnap := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Autonomy: state, Bead: &ownLeased}, now)
	if len(leasedSnap.Leases) != 1 || leasedSnap.Leases[0].Target != "task-1" || leasedSnap.Leases[0].Remaining != "12m" {
		t.Errorf("leased bead = %+v, want task-1 12m", leasedSnap.Leases)
	}

	// Bead without an own-level label follows AutonomyConfig.level: ignores a
	// stray per-bead lease entry and uses the global lease (or none if no global lease).
	strayNoOwn := Bead{ID: "task-1"}
	straySnap := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Autonomy: state, Bead: &strayNoOwn}, now)
	if len(straySnap.Leases) != 1 || straySnap.Leases[0].Target != "global" || straySnap.Leases[0].Remaining != "1h42m" {
		t.Errorf("bead without ownLevel with stray per-bead lease = %+v, want global 1h42m", straySnap.Leases)
	}
	onlyPerBead := autonomyState{
		Leases: map[string]autonomyLease{
			"task-1": {Level: 9, Until: now.Add(12 * time.Minute)},
		},
	}
	noGlobalSnap := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Autonomy: onlyPerBead, Bead: &strayNoOwn}, now)
	if len(noGlobalSnap.Leases) != 0 {
		t.Errorf("bead without ownLevel matched per-bead lease without global lease: %+v", noGlobalSnap.Leases)
	}

	// Corrupt autonomy state fails safe with zero leases.
	errSnap := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Autonomy: state, AutonomyErr: errors.New("corrupt")}, now)
	if len(errSnap.Leases) != 0 {
		t.Errorf("autonomy error still emitted leases: %+v", errSnap.Leases)
	}
}

func TestBuildClockSnapshotDelegationWaits(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	dl45 := now.Add(45 * time.Minute)
	dl8 := now.Add(8*time.Minute + 50*time.Second)
	dlPast := now.Add(-2 * time.Minute)
	ds := []Delegation{
		{ID: "dlg-111111111111", Bead: "task-1", State: DelegationRunning, Deadline: &dl45},
		{ID: "dlg-222222222222", Bead: "task-2", State: DelegationQueued},
		{ID: "dlg-333333333333", Bead: "task-1", State: DelegationDone, Terminal: true, Deadline: &dl8},
		{ID: "dlg-444444444444", Bead: "task-3", State: DelegationRunning, Deadline: &dlPast},
		{ID: "dlg-555555555555", Bead: "task-4", State: DelegationQueued}, // no wait or deadline
		{ID: "dlg-666666666666", Bead: "task-5", State: DelegationRunning, Deadline: &dl45},
		{ID: "dlg-777777777777", Bead: "task-6", State: DelegationQueued},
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

	// Bead-scoped snapshot includes only delegations for that bead.
	b := Bead{ID: "task-1"}
	beadSnap := buildClockSnapshot(clockInputs{Cfg: defaultConfig(), Delegations: ds, WaitByID: waits, Bead: &b}, now)
	if len(beadSnap.Delegations) != 1 || beadSnap.Delegations[0].ID != "dlg-111111111111" {
		t.Errorf("bead-scoped delegations = %+v, want only dlg-111111111111", beadSnap.Delegations)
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

func TestBuildClockSnapshotRollingBudgetHeadroom(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	cfg := defaultConfig()
	cfg.Autonomy.Budget = BudgetConfig{Steps: 5, Applies: 2, Dispatches: 3}

	recs := []journalRecord{
		// Outside rolling 1h window -> ignored.
		{At: now.Add(-budgetWindow - time.Second), Kind: journalCheck, Action: "dispatch", Pass: true},
		{At: now.Add(-budgetWindow - time.Second), Kind: journalAuto, Bead: "task-1", Class: 7},
		// Future entry relative to both now and now+19m -> ignored.
		{At: now.Add(time.Hour), Kind: journalCheck, Action: "dispatch", Pass: true},
		// Failed dispatch check -> ignored (only passed checks spend dispatch budget).
		{At: now.Add(-10 * time.Minute), Kind: journalCheck, Action: "dispatch", Pass: false},
		// Valid rolling-hour dispatches (3/3 -> exhausted, oldest at -42m -> next in 18m).
		{At: now.Add(-42 * time.Minute), Kind: journalCheck, Action: "dispatch", Pass: true},
		{At: now.Add(-20 * time.Minute), Kind: journalCheck, Action: "dispatch", Pass: true},
		{At: now.Add(-5 * time.Minute), Kind: journalCheck, Action: "dispatch", Pass: true},
		// Valid per-bead steps & applies for task-1 (oldest exactly at boundary -60m -> next in <1m).
		{At: now.Add(-budgetWindow), Kind: journalAuto, Bead: "task-1", Class: 3},
		{At: now.Add(-15 * time.Minute), Kind: journalAuto, Bead: "task-1", Class: 6},
		// Different bead -> ignored for task-1.
		{At: now.Add(-5 * time.Minute), Kind: journalAuto, Bead: "task-other", Class: 7},
	}

	b := Bead{ID: "task-1"}
	snap := buildClockSnapshot(clockInputs{Cfg: cfg, Journal: recs, Bead: &b}, now)
	if snap.Budget.Dispatches.Used != 3 || snap.Budget.Dispatches.Remaining == nil || *snap.Budget.Dispatches.Remaining != 0 || snap.Budget.Dispatches.NextResetIn != "18m" {
		t.Fatalf("dispatches budget = %+v, want used=3 remaining=0 next=18m", snap.Budget.Dispatches)
	}
	if snap.Budget.Steps == nil || snap.Budget.Steps.Used != 2 || *snap.Budget.Steps.Remaining != 3 || snap.Budget.Steps.NextResetIn != "<1m" {
		t.Fatalf("steps budget = %+v, want used=2 remaining=3 next=<1m", snap.Budget.Steps)
	}
	if snap.Budget.Applies == nil || snap.Budget.Applies.Used != 1 || *snap.Budget.Applies.Remaining != 1 || snap.Budget.Applies.NextResetIn != "45m" {
		t.Fatalf("applies budget = %+v, want used=1 remaining=1 next=45m", snap.Budget.Applies)
	}

	// Advancing clock by 19 minutes rolls off the oldest dispatch and the boundary step.
	later := buildClockSnapshot(clockInputs{Cfg: cfg, Journal: recs, Bead: &b}, now.Add(19*time.Minute))
	if later.Budget.Dispatches.Used != 2 || *later.Budget.Dispatches.Remaining != 1 || later.Budget.Dispatches.NextResetIn != "21m" {
		t.Fatalf("later dispatches = %+v, want used=2 remaining=1 next=21m", later.Budget.Dispatches)
	}
	if later.Budget.Steps.Used != 1 || *later.Budget.Steps.Remaining != 4 {
		t.Fatalf("later steps = %+v, want used=1 remaining=4", later.Budget.Steps)
	}

	// Zero limits report unlimited cleanly.
	unlimCfg := defaultConfig()
	unlimCfg.Autonomy.Budget = BudgetConfig{}
	unlim := buildClockSnapshot(clockInputs{Cfg: unlimCfg, Journal: recs, Bead: &b}, now)
	if !unlim.Budget.Dispatches.Unlimited || !unlim.Budget.Steps.Unlimited || !unlim.Budget.Applies.Unlimited {
		t.Fatalf("zero budget limits should be unlimited: %+v", unlim.Budget)
	}
	rendered := renderContextClocksText(unlim, false)
	for _, want := range []string{"dispatches unlimited", "steps unlimited", "applies unlimited"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("unlimited clocks text missing %q:\n%s", want, rendered)
		}
	}
}

func TestAttachClocksHeaderPreservesProtocolPrefixes(t *testing.T) {
	clocks := "[quartermaster.clocks] lease L8 task-1 expires in 1h42m · dispatches 4/5 left/hr · verifier 15m/run"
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
			name:      "autonomy level notice",
			msg:       levelNotice("task-1", 8, "alice"),
			wantLine1: strings.SplitN(levelNotice("task-1", 8, "alice"), "\n", 2)[0],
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

	if err := saveAutonomy(autonomyState{
		Leases: map[string]autonomyLease{
			"task-1": {Level: 8, Until: now.Add(1*time.Hour + 42*time.Minute)},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := appendJournal(journalRecord{At: now.Add(-15 * time.Minute), Kind: journalCheck, Action: "dispatch", Pass: true}); err != nil {
		t.Fatal(err)
	}
	if err := appendJournal(journalRecord{At: now.Add(-10 * time.Minute), Kind: journalAuto, Bead: "task-1", Class: 4}); err != nil {
		t.Fatal(err)
	}
	dl := now.Add(12 * time.Minute)
	d, err := CreateDelegation(DelegationRequest{Goal: "verify rollout", Bead: "task-1", Deadline: &dl}, now.Add(-time.Minute))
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
	if len(roundTrip.Leases) != 1 || roundTrip.Leases[0].Target != "task-1" || roundTrip.Leases[0].Remaining != "1h42m" {
		t.Errorf("leases = %+v", roundTrip.Leases)
	}
	if len(roundTrip.Delegations) != 1 || roundTrip.Delegations[0].ID != d.ID || roundTrip.Delegations[0].Remaining != "12m" {
		t.Errorf("delegations = %+v", roundTrip.Delegations)
	}
	if roundTrip.Verifier.Timeout != "20m" || roundTrip.Budget.Dispatches.Used != 1 || *roundTrip.Budget.Dispatches.Remaining != 4 {
		t.Errorf("verifier/budget = %+v / %+v", roundTrip.Verifier, roundTrip.Budget)
	}
}

func TestBuildClockSnapshotBudgetFailsClosedOnJournalError(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	cfg := defaultConfig()
	cfg.Autonomy.Budget = BudgetConfig{Steps: 10, Applies: 2, Dispatches: 5}
	b := Bead{ID: "task-1"}

	snap := buildClockSnapshot(clockInputs{
		Cfg:        cfg,
		JournalErr: errors.New("read journal: permission denied"),
		Bead:       &b,
	}, now)
	if !snap.Budget.Unavailable {
		t.Fatalf("Budget.Unavailable = false, want true: %+v", snap.Budget)
	}
	if !snap.Budget.Dispatches.Unavailable || snap.Budget.Dispatches.Remaining != nil {
		t.Fatalf("Dispatches = %+v, want Unavailable=true Remaining=nil", snap.Budget.Dispatches)
	}
	if snap.Budget.Steps == nil || !snap.Budget.Steps.Unavailable || snap.Budget.Steps.Remaining != nil {
		t.Fatalf("Steps = %+v, want Unavailable=true Remaining=nil", snap.Budget.Steps)
	}
	if snap.Budget.Applies == nil || !snap.Budget.Applies.Unavailable || snap.Budget.Applies.Remaining != nil {
		t.Fatalf("Applies = %+v, want Unavailable=true Remaining=nil", snap.Budget.Applies)
	}

	// Rendered context text and wakeup headers must never falsely advertise full headroom.
	for name, out := range map[string]string{
		"context full":    renderContextClocksText(snap, false),
		"context compact": renderContextClocksText(snap, true),
		"worker header":   formatWorkerClocksHeader(snap, true),
		"coord header":    formatCoordinatorClocksHeader(snap),
	} {
		if !strings.Contains(out, "unavailable") {
			t.Errorf("%s missing unavailable marker: %q", name, out)
		}
		if strings.Contains(out, "left") {
			t.Errorf("%s falsely advertised budget headroom on journal error: %q", name, out)
		}
	}

	// End-to-end: an overlong (>1 MiB) journal line causes readJournal to return
	// bufio.ErrTooLong, and loadClockSnapshot must fail closed as unavailable.
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(journalPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	overlong := strings.Repeat("x", 1024*1024+32) + "\n"
	if err := os.WriteFile(journalPath(), []byte(overlong), 0o600); err != nil {
		t.Fatal(err)
	}
	live := loadClockSnapshot(cfg, &b, now)
	if !live.Budget.Unavailable || !live.Budget.Dispatches.Unavailable || live.Budget.Dispatches.Remaining != nil ||
		live.Budget.Steps == nil || !live.Budget.Steps.Unavailable || live.Budget.Steps.Remaining != nil {
		t.Fatalf("loadClockSnapshot on overlong journal did not fail closed: %+v", live.Budget)
	}
}

func TestCompactClockSnapshotAndWorkerHeaderUntil(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	dl1 := now.Add(5 * time.Minute)
	dl2 := now.Add(15 * time.Minute)
	dl3 := now.Add(25 * time.Minute)
	snap := buildClockSnapshot(clockInputs{
		Cfg: defaultConfig(),
		Autonomy: autonomyState{
			Leases: map[string]autonomyLease{
				"b-1": {Level: 8, Until: now.Add(10 * time.Minute)},
				"b-2": {Level: 8, Until: now.Add(20 * time.Minute)},
				"b-3": {Level: 8, Until: now.Add(30 * time.Minute)},
			},
		},
		Delegations: []Delegation{
			{ID: "dlg-111111111111", Bead: "b-1", State: DelegationRunning, Deadline: &dl1},
			{ID: "dlg-222222222222", Bead: "b-2", State: DelegationRunning, Deadline: &dl2},
			{ID: "dlg-333333333333", Bead: "b-3", State: DelegationRunning, Deadline: &dl3},
		},
	}, now)
	comp := compactClockSnapshot(snap)
	if len(comp.Leases) != 2 || comp.Leases[0].Target != "b-1" || comp.Leases[1].Target != "b-2" {
		t.Fatalf("compactClockSnapshot leases = %+v, want [b-1 b-2]", comp.Leases)
	}
	if len(comp.Delegations) != 2 || comp.Delegations[0].ID != "dlg-111111111111" || comp.Delegations[1].ID != "dlg-222222222222" {
		t.Fatalf("compactClockSnapshot delegations = %+v, want first 2", comp.Delegations)
	}

	// Worker headers include absolute UTC until timestamps so delayed outbox
	// delivery cannot overstate remaining TTL.
	b := Bead{ID: "b-1", Labels: []string{"autonomy:8"}}
	beadSnap := buildClockSnapshot(clockInputs{
		Cfg: defaultConfig(),
		Autonomy: autonomyState{
			Leases: map[string]autonomyLease{
				"b-1": {Level: 8, Until: now.Add(24 * time.Hour)},
			},
		},
		Delegations: []Delegation{
			{ID: "dlg-111111111111", Bead: "b-1", State: DelegationRunning, Deadline: &dl1},
		},
		Bead: &b,
	}, now)
	hdr := formatWorkerClocksHeader(beadSnap, false)
	for _, want := range []string{
		"lease L8 expires in 1d (until 2026-12-10 15:00Z)",
		"delegation dlg-111111111111 deadline 5m (until 15:05Z)",
	} {
		if !strings.Contains(hdr, want) {
			t.Errorf("worker header missing %q: %q", want, hdr)
		}
	}
}
