package main

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestExplicitHumanBound(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   string
		labels []string
		want   bool
	}{
		{"default", "", nil, false},
		{"legacy fast", gateModeFast, nil, false},
		{"legacy strict mode", gateModeStrict, nil, true},
		{"legacy strict label", "", []string{LabelGateStrict}, true},
		{"explicit task level", "", []string{"autonomy:2"}, true},
		{"supervised", "", []string{LabelSupervised}, true},
		{"autonomous", "", []string{LabelAutonomous}, true},
	} {
		cfg := Config{Gates: GatesConfig{Mode: tc.mode}}
		b := Bead{ID: "b-1", Labels: tc.labels}
		if got := cfg.explicitHumanBound(b); got != tc.want {
			t.Errorf("%s: explicitHumanBound = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestGatesConfigValidate(t *testing.T) {
	for _, m := range []string{"", gateModeFast, gateModeStrict} {
		if err := (GatesConfig{Mode: m}).validate(); err != nil {
			t.Errorf("mode %q: %v", m, err)
		}
	}
	if err := (GatesConfig{Mode: "Fast"}).validate(); err == nil || !strings.Contains(err.Error(), "[gates] mode") {
		t.Errorf("mode Fast: %v, want an error", err)
	}
}

func TestGatesConfigLoad(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(dir+"/config.toml", []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("repo = \"" + dir + "\"\n[gates]\nmode = \"strict\"\n")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.explicitHumanBound(Bead{ID: "b-1"}) {
		t.Errorf("legacy mode = strict did not load as an explicit bound: %+v", cfg.Gates)
	}
	write("repo = \"" + dir + "\"\n[gates]\nmode = \"loose\"\n")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "[gates] mode") {
		t.Errorf("mode = loose: %v, want a validation error", err)
	}
}

func TestAutomatedLevel(t *testing.T) {
	plain := Config{}
	strict := Config{Gates: GatesConfig{Mode: gateModeStrict}}
	b := Bead{ID: "b-1"}
	labelled := Bead{ID: "b-1", Labels: []string{LabelGateStrict}}
	explicit := Bead{ID: "b-1", Labels: []string{"autonomy:2"}}
	s := autonomyState{}
	broken := autonomyState{Breakers: map[string]autonomyBreaker{"b-1": {Reason: "3 failed checks"}}}
	off := false
	disabled := Config{Autonomy: AutonomyConfig{Enabled: &off}}
	for _, tc := range []struct {
		name    string
		cfg     Config
		b       Bead
		s       autonomyState
		stopped bool
		lvl     int
		why     string
		want    int
	}{
		{"default raises", plain, b, s, false, 2, "", humanApprovalFloorClass},
		{"default keeps higher", plain, b, s, false, 8, "", 8},
		{"legacy strict mode", strict, b, s, false, 2, "", 2},
		{"legacy strict label", plain, labelled, s, false, 2, "", 2},
		{"explicit task level", plain, explicit, s, false, 2, "", 2},
		{"capped level", plain, b, s, false, 2, "[autonomy] max = 2", 2},
		{"autonomy off", plain, b, s, true, 2, "", 2},
		{"autonomy disabled", disabled, b, s, false, 2, "", 2},
		{"breaker tripped", plain, b, broken, false, 2, "", 2},
	} {
		if got, _ := tc.cfg.automatedLevel(tc.b, tc.lvl, tc.why, tc.s, tc.stopped); got != tc.want {
			t.Errorf("%s: level %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Gate 1: the close verifier always runs for a non-operator close.
func TestAutomatedGateCloseRunsVerifier(t *testing.T) {
	f := &fakeClose{bead: noPRBead(), outs: []string{failOut}}
	err := closeBead(defaultConfig(), f.env(), "backend-ab12", "audited", "worker", io.Discard)
	if !errors.Is(err, errVerifyFailed) || f.closed != "" || len(f.prompts) != 1 {
		t.Fatalf("automated close: err=%v closed=%q prompts=%d, want verifier failure before close", err, f.closed, len(f.prompts))
	}
	if hasNote(f.notes, "VERIFY: skipped") {
		t.Fatalf("automated close recorded a verifier skip: %q", f.notes)
	}
}

func TestStrictGateCloseRunsVerifier(t *testing.T) {
	strictMode := defaultConfig()
	strictMode.Gates.Mode = gateModeStrict
	labelled := noPRBead()
	labelled.Labels = []string{LabelGateStrict}
	for _, tc := range []struct {
		name string
		cfg  Config
		b    Bead
	}{
		{"mode strict", strictMode, noPRBead()},
		{"gate:strict label", defaultConfig(), labelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeClose{bead: tc.b, outs: []string{failOut}}
			err := closeBead(tc.cfg, f.env(), "backend-ab12", "audited", "worker", io.Discard)
			if !errors.Is(err, errVerifyFailed) || f.closed != "" || len(f.prompts) != 1 {
				t.Fatalf("err=%v closed=%q prompts=%d", err, f.closed, len(f.prompts))
			}
		})
	}
}

// Gate 2: review:required always starts its automated review.
func TestAutomatedGateReviewRequiredStartsAutoReview(t *testing.T) {
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	run := func(t *testing.T, cfg Config, labels []string) (calls int, events []Event) {
		t.Helper()
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		impl := Bead{ID: "task-auto", Title: "Add parser", Status: StatusInProgress, Labels: labels}
		env := reviewLoopTriggerEnv{
			resolveHead: func(Thread) (string, bool) { return testHeadSHA1, true },
			autoRequest: func(Bead, string, string) (ReviewRequestResult, error) {
				calls++
				return ReviewRequestResult{Message: "requested"}, nil
			},
			event: func(e Event) error { events = append(events, e); return nil },
		}
		checkReviewLoopsPass(cfg, env, []Thread{{Bead: impl, Agent: &Agent{Name: "task-auto", Status: "idle"}}}, now)
		return calls, events
	}
	t.Run("default", func(t *testing.T) {
		if calls, _ := run(t, defaultConfig(), []string{reviewRequiredLabel}); calls != 1 {
			t.Fatalf("default review:required: auto review calls=%d, want 1", calls)
		}
	})
	t.Run("gate:strict label", func(t *testing.T) {
		if calls, _ := run(t, defaultConfig(), []string{reviewRequiredLabel, LabelGateStrict}); calls != 1 {
			t.Fatalf("gate:strict review:required: auto review calls=%d, want 1", calls)
		}
	})
	t.Run("mode strict", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Gates.Mode = gateModeStrict
		if calls, _ := run(t, cfg, []string{reviewRequiredLabel}); calls != 1 {
			t.Fatalf("strict review:required: auto review calls=%d, want 1", calls)
		}
	})
}

// Gate 3: no human approval through class 7 unless a task carries an
// explicit lower bound; class 8-9 stay human-gated.
func TestAutomatedGateDialPassesRoutineRefusesDestructive(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	plain := Bead{ID: "b-plain", Status: StatusInProgress}
	for _, a := range []string{"close", "merge", "post", "dispatch", "apply", "deploy"} {
		if auto, err := cfg.enforce(plain, a, "coordinator"); err != nil || !strings.HasPrefix(auto, "AUTO: [coordinator L7 ") {
			t.Errorf("automated %s with no explicit level: %q, %v", a, auto, err)
		}
	}
	// Class 8+ is refused without the level or a lease.
	for _, a := range []string{"delete", "secret", "loosen-settings"} {
		if _, err := cfg.enforce(plain, a, "coordinator"); !errors.Is(err, errNotAutonomous) {
			t.Errorf("automated %s: %v, want not autonomous", a, err)
		}
	}
	// A repo merge_class above 7 stays gated too.
	gatedMerge := cfg
	gatedMerge.Repo = "/src/guarded"
	gatedMerge.Autonomy.MergeClass = map[string]int{"guarded": 8}
	if _, err := gatedMerge.enforce(plain, "merge", "coordinator"); !errors.Is(err, errNotAutonomous) {
		t.Errorf("merge with merge_class 8: %v, want not autonomous", err)
	}

	// autonomy check: classes 6 and 7 pass, class 8 fails.
	f := &fakeAutonomy{bead: plain}
	check := func(c Config, o autonomyOpts) error {
		return autonomyCmd(c, f.env(), []string{"check", plain.ID}, o, io.Discard)
	}
	if err := check(defaultConfig(), autonomyOpts{Class: 6}); err != nil {
		t.Errorf("automated check class 6: %v", err)
	}
	if err := check(defaultConfig(), autonomyOpts{Class: 7}); err != nil {
		t.Errorf("automated check class 7: %v", err)
	}
	if err := check(defaultConfig(), autonomyOpts{Class: 8}); !errors.Is(err, errNotAutonomous) {
		t.Errorf("automated check class 8: %v, want not autonomous", err)
	}

	// An explicit task level and the legacy strict inputs keep their level.
	explicit := Bead{ID: "b-low", Status: StatusInProgress, Labels: []string{"autonomy:0"}}
	if _, err := cfg.enforce(explicit, "close", "coordinator"); !errors.Is(err, errNotAutonomous) {
		t.Errorf("explicit level 0 close: %v, want not autonomous", err)
	}
	strict := defaultConfig()
	strict.Gates.Mode = gateModeStrict
	if _, err := strict.enforce(explicit, "close", "coordinator"); !errors.Is(err, errNotAutonomous) {
		t.Errorf("legacy strict close at level 0: %v, want not autonomous", err)
	}
	labelled := Bead{ID: "b-lab", Status: StatusInProgress, Labels: []string{"autonomy:0", LabelGateStrict}}
	if _, err := defaultConfig().enforce(labelled, "close", "coordinator"); !errors.Is(err, errNotAutonomous) {
		t.Errorf("legacy strict label close at level 0: %v, want not autonomous", err)
	}
	f.bead = labelled
	if err := autonomyCmd(defaultConfig(), f.env(), []string{"check", labelled.ID}, autonomyOpts{Class: 3}, io.Discard); !errors.Is(err, errNotAutonomous) {
		t.Errorf("legacy strict label check class 3 at level 0: %v, want not autonomous", err)
	}

	// The kill switch still stops automated steps.
	if err := os.WriteFile(autonomyStopPath(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.enforce(plain, "close", "coordinator"); !errors.Is(err, errNotAutonomous) {
		t.Errorf("automated close while autonomy is off: %v, want not autonomous", err)
	}
}

// Gate 3, desk side: a needs_me question within class 6 is answerable for a
// task with no explicit bound, and not above an explicit task level.
func TestAutomatedGateNeedsMeGate(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	b := Bead{ID: "b-q", Status: StatusNeedsMe, Notes: structuredQuestion(5, true, false)}
	if g, reason, detail := evaluateNeedsMeGate(defaultConfig(), b, 6); g == nil {
		t.Fatalf("automated: refused %s %s", reason, detail)
	}
	b.Labels = []string{"autonomy:1"}
	if g, reason, _ := evaluateNeedsMeGate(defaultConfig(), b, 6); g != nil || reason != needsMeGateAboveLevel {
		t.Fatalf("explicit level 1: gate=%v reason=%q, want %q", g, reason, needsMeGateAboveLevel)
	}
	b.Labels = append(b.Labels, LabelGateStrict)
	if g, reason, _ := evaluateNeedsMeGate(defaultConfig(), b, 6); g != nil || reason != needsMeGateAboveLevel {
		t.Fatalf("legacy strict label: gate=%v reason=%q, want %q", g, reason, needsMeGateAboveLevel)
	}
}

// strictGateConfig is defaultConfig with the legacy strict gate input, for
// tests that need the autonomy dial exactly as written with no automated
// approval floor. Verification runs in every mode now.
func strictGateConfig() Config {
	c := defaultConfig()
	c.Gates.Mode = gateModeStrict
	return c
}

// A worker close on the real PostgreSQL store runs the verifier in the one
// automated model, for a plain task and a legacy strict-labelled one alike.
func TestAutomatedGateWorkerCloseRunsVerifier(t *testing.T) {
	env := newStorePGTestEnv(t)
	verifyCalls := 0
	workerClose := func(id string) error {
		cenv := liveCloseEnv(env.cfg)
		cenv.verify = func(string, string) (string, error) { verifyCalls++; return failOut, nil }
		return closeBead(env.cfg, cenv, id, "worker close", "worker", io.Discard)
	}

	plainTask := env.create(t, "plain worker close")
	if err := workerClose(plainTask); !errors.Is(err, errVerifyFailed) || verifyCalls != 1 {
		t.Fatalf("plain worker close err = %v, verifier calls %d; want errVerifyFailed after 1 call", err, verifyCalls)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+plainTask+"';"); got == "closed" {
		t.Fatal("plain task closed without a verifier pass")
	}

	env.restart()
	strictTask := env.create(t, "strict worker close")
	if err := (Beads{}).SetLabel(strictTask, LabelGateStrict, true); err != nil {
		t.Fatal(err)
	}
	if err := workerClose(strictTask); !errors.Is(err, errVerifyFailed) || verifyCalls != 2 {
		t.Fatalf("legacy strict worker close err = %v, verifier calls %d; want errVerifyFailed after 2 calls", err, verifyCalls)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+strictTask+"';"); got == "closed" {
		t.Fatal("legacy strict task closed without a verifier pass")
	}
}
