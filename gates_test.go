package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestGateStrictModeAndLabel(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		label bool
		want  bool
	}{
		{"", false, false},
		{"", true, true},
		{gateModeFast, false, false},
		{gateModeFast, true, true},
		{gateModeStrict, false, true},
		{gateModeStrict, true, true},
	} {
		cfg := Config{Gates: GatesConfig{Mode: tc.mode}}
		b := Bead{ID: "b-1"}
		if tc.label {
			b.Labels = []string{LabelGateStrict}
		}
		if got := cfg.gateStrict(b); got != tc.want {
			t.Errorf("mode %q label %v: gateStrict = %v, want %v", tc.mode, tc.label, got, tc.want)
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
	if !cfg.gateStrict(Bead{ID: "b-1"}) {
		t.Errorf("mode = strict did not load: %+v", cfg.Gates)
	}
	write("repo = \"" + dir + "\"\n[gates]\nmode = \"loose\"\n")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "[gates] mode") {
		t.Errorf("mode = loose: %v, want a validation error", err)
	}
}

func TestFastGateLevel(t *testing.T) {
	fast := Config{}
	strict := Config{Gates: GatesConfig{Mode: gateModeStrict}}
	b := Bead{ID: "b-1"}
	labelled := Bead{ID: "b-1", Labels: []string{LabelGateStrict}}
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
		want    int
	}{
		{"fast raises", fast, b, s, false, 2, fastGateMaxClass},
		{"fast keeps higher", fast, b, s, false, 8, 8},
		{"strict mode", strict, b, s, false, 2, 2},
		{"gate:strict label", fast, labelled, s, false, 2, 2},
		{"autonomy off", fast, b, s, true, 2, 2},
		{"autonomy disabled", disabled, b, s, false, 2, 2},
		{"breaker tripped", fast, b, broken, false, 2, 2},
	} {
		if got, _ := tc.cfg.fastGateLevel(tc.b, tc.lvl, "", tc.s, tc.stopped); got != tc.want {
			t.Errorf("%s: level %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Gate 1: the close verifier.
func TestFastGateCloseSkipsVerifier(t *testing.T) {
	f := &fakeClose{bead: noPRBead()}
	var skipped bool
	env := f.env()
	env.closeWithBy = func(_, reason, _ string, verifierSkipped bool) error {
		f.closed, skipped = reason, verifierSkipped
		return nil
	}
	if err := closeBead(defaultConfig(), env, "backend-ab12", "audited", "worker", io.Discard); err != nil {
		t.Fatal(err)
	}
	if f.closed != "audited" || !skipped || len(f.prompts) != 0 || len(f.journal) != 0 {
		t.Fatalf("fast close: closed=%q skipped=%v prompts=%d journal=%+v", f.closed, skipped, len(f.prompts), f.journal)
	}
	if !hasNote(f.notes, "VERIFY: skipped [worker] fast gate mode") || !hasNote(f.notes, "AUTO: [worker L4 C3] close") {
		t.Fatalf("notes: %q", f.notes)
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

// Gate 2: review:required auto review.
func TestFastGateReviewRequiredSkipsAutoReview(t *testing.T) {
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
	t.Run("fast", func(t *testing.T) {
		if calls, events := run(t, defaultConfig(), []string{reviewRequiredLabel}); calls != 0 || len(events) != 0 {
			t.Fatalf("fast mode held review:required: calls=%d events=%+v", calls, events)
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

// Gate 3: the autonomy dial for routine steps; destructive steps stay gated.
func TestFastGateDialPassesRoutineRefusesDestructive(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	low := Bead{ID: "b-low", Status: StatusInProgress, Labels: []string{"autonomy:0"}}
	for _, a := range []string{"close", "merge", "post", "dispatch"} {
		if auto, err := cfg.enforce(low, a, "coordinator"); err != nil || !strings.HasPrefix(auto, "AUTO: [coordinator L6 ") {
			t.Errorf("fast %s at level 0: %q, %v", a, auto, err)
		}
	}
	// Class 7+ is refused in fast mode at a low level.
	for _, a := range []string{"apply", "deploy", "delete", "secret", "loosen-settings"} {
		if _, err := cfg.enforce(low, a, "coordinator"); !errors.Is(err, errNotAutonomous) {
			t.Errorf("fast %s at level 0: %v, want not autonomous", a, err)
		}
	}
	// A repo merge_class above 6 stays gated too.
	gatedMerge := cfg
	gatedMerge.Repo = "/src/guarded"
	gatedMerge.Autonomy.MergeClass = map[string]int{"guarded": 8}
	if _, err := gatedMerge.enforce(low, "merge", "coordinator"); !errors.Is(err, errNotAutonomous) {
		t.Errorf("fast merge with merge_class 8: %v, want not autonomous", err)
	}

	// autonomy check: class 6 passes, class 7 fails.
	f := &fakeAutonomy{bead: low}
	check := func(c Config, o autonomyOpts) error {
		return autonomyCmd(c, f.env(), []string{"check", low.ID}, o, io.Discard)
	}
	if err := check(defaultConfig(), autonomyOpts{Class: 6}); err != nil {
		t.Errorf("fast check class 6 at level 0: %v", err)
	}
	if err := check(defaultConfig(), autonomyOpts{Class: 7}); !errors.Is(err, errNotAutonomous) {
		t.Errorf("fast check class 7 at level 0: %v, want not autonomous", err)
	}

	// Strict (mode or label) keeps today's level.
	strict := defaultConfig()
	strict.Gates.Mode = gateModeStrict
	if _, err := strict.enforce(low, "close", "coordinator"); !errors.Is(err, errNotAutonomous) {
		t.Errorf("strict close at level 0: %v, want not autonomous", err)
	}
	labelled := Bead{ID: "b-lab", Status: StatusInProgress, Labels: []string{"autonomy:0", LabelGateStrict}}
	if _, err := defaultConfig().enforce(labelled, "close", "coordinator"); !errors.Is(err, errNotAutonomous) {
		t.Errorf("gate:strict close at level 0: %v, want not autonomous", err)
	}
	f.bead = labelled
	if err := autonomyCmd(defaultConfig(), f.env(), []string{"check", labelled.ID}, autonomyOpts{Class: 3}, io.Discard); !errors.Is(err, errNotAutonomous) {
		t.Errorf("gate:strict check class 3 at level 0: %v, want not autonomous", err)
	}

	// The kill switch still stops fast mode.
	if err := os.WriteFile(autonomyStopPath(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.enforce(low, "close", "coordinator"); !errors.Is(err, errNotAutonomous) {
		t.Errorf("fast close while autonomy is off: %v, want not autonomous", err)
	}
}

// Gate 3, desk side: a needs_me question within class 6 is answerable for a
// fast task at a low level, and not for a strict one.
func TestFastGateNeedsMeGate(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	b := Bead{ID: "b-q", Status: StatusNeedsMe, Labels: []string{"autonomy:1"}, Notes: structuredQuestion(5, true, false)}
	if g, reason, detail := evaluateNeedsMeGate(defaultConfig(), b, 6); g == nil {
		t.Fatalf("fast: refused %s %s", reason, detail)
	}
	b.Labels = append(b.Labels, LabelGateStrict)
	if g, reason, _ := evaluateNeedsMeGate(defaultConfig(), b, 6); g != nil || reason != needsMeGateAboveLevel {
		t.Fatalf("gate:strict: gate=%v reason=%q, want %q", g, reason, needsMeGateAboveLevel)
	}
}

// strictGateConfig is defaultConfig with [gates] mode = "strict", for tests
// of the verification and approval gates that fast mode skips.
func strictGateConfig() Config {
	c := defaultConfig()
	c.Gates.Mode = gateModeStrict
	return c
}

// A fast-mode worker close through the real PostgreSQL authority seals a
// proof that records the verifier as not run, the authority reloads and
// verifies it after a restart, and a gate:strict task still runs the
// verifier.
func TestFastGateWorkerCloseSealsSkippedVerifier(t *testing.T) {
	env := newAuthorityWitnessTestEnv(t)
	ctx := context.Background()
	if _, err := env.runtime(t).enrollAuthorityWitness(ctx, env.witnessDir, "alice"); err != nil {
		t.Fatalf("enrollAuthorityWitness: %v", err)
	}
	verifyCalls := 0
	workerClose := func(id string) error {
		cenv := liveCloseEnv(env.cfg)
		cenv.verify = func(string, string) (string, error) { verifyCalls++; return failOut, nil }
		return closeBead(env.cfg, cenv, id, "worker close", "worker", io.Discard)
	}

	fastTask := env.create(t, "fast worker close")
	if err := workerClose(fastTask); err != nil {
		t.Fatalf("fast worker close: %v", err)
	}
	if verifyCalls != 0 {
		t.Fatalf("fast close ran the verifier %d times", verifyCalls)
	}
	row := env.sql(t, "SELECT close_mode || '/' || eval_state || '/' || verifier_status FROM qm_auth.close_proofs WHERE task_id = '"+fastTask+"';")
	if want := "standalone_verifier_cli/verifier_skipped/not_run"; row != want {
		t.Fatalf("fast close proof = %q, want %q", row, want)
	}

	// A new process reloads the sealed proof and its continuity verifies.
	env.restart()
	strictTask := env.create(t, "strict worker close")
	if err := env.runtime(t).preflightCloseTaskAsAuthority(ctx, strictTask); err != nil {
		t.Fatalf("preflight after reloading the skipped-verifier proof: %v", err)
	}
	if err := (Beads{}).SetLabel(strictTask, LabelGateStrict, true); err != nil {
		t.Fatal(err)
	}
	if err := workerClose(strictTask); !errors.Is(err, errVerifyFailed) || verifyCalls != 1 {
		t.Fatalf("gate:strict worker close err = %v, verifier calls %d; want errVerifyFailed after 1 call", err, verifyCalls)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+strictTask+"';"); got == "closed" {
		t.Fatal("gate:strict task closed without a verifier pass")
	}
}
