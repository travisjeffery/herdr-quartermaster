package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Attested close (GitHub issue 424): a close the verifier could not check is
// handed to the coordinator, which closes it on its own evidence.

func coordinatorModeConfig() Config {
	cfg := strictGateConfig()
	cfg.Verifier.OnUnverifiable = onUnverifiableCoordinator
	return cfg
}

// attestBead has three criteria; blockedTwoOut passes the first and could
// check neither of the others.
func attestBead() Bead {
	return Bead{ID: "backend-ab12", Title: "Ship the panel", Status: StatusInProgress, Labels: []string{LabelRollingOut},
		Description: "Ship it.\n\n## Acceptance\n- run green\n- endpoint up\n- dashboard shows the new panel\n"}
}

const blockedTwoOut = `VERDICT {"verdict":"fail","criteria":[` +
	`{"criterion":"run green","pass":true,"status":"pass","evidence":"run 123 succeeded"},` +
	`{"criterion":"endpoint up","pass":false,"status":"policy_blocked","blocked_by":"command(curl)","evidence":"blocked by verifier policy"},` +
	`{"criterion":"dashboard shows the new panel","pass":false,"status":"policy_blocked","blocked_by":"mcp(grafana/search_dashboards)","evidence":"no grafana MCP tool is available in this read-only verifier"}]}`

var wantBlocked = []blockedCriterion{
	{Criterion: "endpoint up", BlockedBy: "command(curl)"},
	{Criterion: "dashboard shows the new panel", BlockedBy: "mcp(grafana/search_dashboards)"},
}

func attestJSON(t *testing.T, cs ...attestedCriterion) []byte {
	t.Helper()
	b, err := json.Marshal(attestation{Criteria: cs})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var goodAttestation = []attestedCriterion{
	{Criterion: "endpoint up", Evidence: "HTTP 200 with build abc123", Source: "curl -sS https://example.com/healthz"},
	{Criterion: "dashboard shows the new panel", Evidence: "panel \"Retries\" present on the service dashboard", Source: "grafana/search_dashboards"},
}

func noEnv(string) string { return "" }

// handOff runs a worker close in coordinator mode to its hand-off.
func handOff(t *testing.T) *fakeClose {
	t.Helper()
	f := &fakeClose{bead: attestBead(), outs: []string{blockedTwoOut}}
	if err := closeBead(coordinatorModeConfig(), f.env(), f.bead.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatalf("worker close: %v", err)
	}
	return f
}

func TestOnUnverifiableConfig(t *testing.T) {
	for _, ok := range []string{"", "operator", "coordinator"} {
		if err := (VerifierConfig{OnUnverifiable: ok}).validate(); err != nil {
			t.Errorf("on_unverifiable %q: %v", ok, err)
		}
	}
	for _, bad := range []string{"human", "Coordinator", "worker", " coordinator"} {
		if err := (VerifierConfig{OnUnverifiable: bad}).validate(); err == nil || !strings.Contains(err.Error(), "on_unverifiable") {
			t.Errorf("on_unverifiable %q accepted: %v", bad, err)
		}
	}
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("repo = \"/repo\"\n[verifier]\non_unverifiable = \"coordinator\"\n")
	if cfg, err := loadConfig(); err != nil || !cfg.Verifier.handsUnverifiableToCoordinator() {
		t.Fatalf("coordinator: %v / %+v", err, cfg.Verifier)
	}
	write("repo = \"/repo\"\n[verifier]\non_unverifiable = \"nobody\"\n")
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "on_unverifiable") {
		t.Fatalf("bad value loaded: %v", err)
	}
	write("repo = \"/repo\"\n")
	if cfg, err := loadConfig(); err != nil || cfg.Verifier.handsUnverifiableToCoordinator() {
		t.Fatalf("default: %v / %+v", err, cfg.Verifier)
	}
}

// An explicit "operator" is the default: the operator gets the close, as
// before, and nothing is handed to the coordinator.
func TestOnUnverifiableOperatorEscalatesAsBefore(t *testing.T) {
	cfg := strictGateConfig()
	cfg.Verifier.OnUnverifiable = onUnverifiableOperator
	f := &fakeClose{bead: attestBead(), outs: []string{blockedTwoOut}}
	if err := closeBead(cfg, f.env(), f.bead.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatal(err)
	}
	if f.status != StatusNeedsMe || len(f.events) != 0 || len(f.journal) != 1 || f.journal[0].Action != "close" || strings.Contains(f.journal[0].Text, blockedCriteriaTag) {
		t.Fatalf("status=%q events=%+v journal=%+v", f.status, f.events, f.journal)
	}
	if !hasNote(f.notes, "VERIFY: unverifiable [verifier], escalated to human") {
		t.Fatalf("notes: %q", f.notes)
	}
	// The coordinator cannot attest an operator escalation.
	if err := attestedClose(cfg, f.env(), noEnv, f.bead.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard); !errors.Is(err, errAttestRefused) || f.closed != "" {
		t.Fatalf("attest in operator mode: %v closed=%q", err, f.closed)
	}
}

func TestUnverifiableHandedToCoordinator(t *testing.T) {
	var out strings.Builder
	f := &fakeClose{bead: attestBead(), outs: []string{blockedTwoOut}}
	cfg := coordinatorModeConfig()
	err := closeBead(cfg, f.env(), f.bead.ID, "shipped\nCLASS: 0 — x", "worker", &out)
	if !errors.Is(err, errVerifyUnverifiable) || errors.Is(err, errVerifyFailed) || f.closed != "" {
		t.Fatalf("err=%v closed=%q", err, f.closed)
	}
	// The status is left as it was.
	if f.status != "" || f.bead.Status != StatusInProgress {
		t.Fatalf("status changed: %q / %q", f.status, f.bead.Status)
	}
	// One record, still verify_unverifiable, with the blocked criteria.
	if len(f.journal) != 1 || f.journal[0].Kind != journalVerifyUnverifiable || f.journal[0].Action != unverifiableHandoffAction || f.journal[0].VerifierContext == "" || f.journal[0].Pass {
		t.Fatalf("journal: %+v", f.journal)
	}
	if got, ok := recordedBlockedCriteria(f.journal[0].Text); !ok || !slices.Equal(got, wantBlocked) {
		t.Fatalf("blocked criteria on record: %+v %v", got, ok)
	}
	if fails, fresh := verifyRounds(f.journal, f.bead.ID, time.Time{}); fails != 0 || fresh {
		t.Fatalf("hand-off spent a round or counted as a pass: %d %v", fails, fresh)
	}
	// One inbox item for the coordinator.
	if len(f.events) != 1 || f.events[0].Kind != EventVerifyUnverifiable || string(f.events[0].Kind) != "verify_unverifiable" || f.events[0].Bead != f.bead.ID {
		t.Fatalf("events: %+v", f.events)
	}
	for _, want := range []string{"- endpoint up [blocked by: command(curl)]", "- dashboard shows the new panel [blocked by: mcp(grafana/search_dashboards)]", "--by coordinator --attest"} {
		if !strings.Contains(f.events[0].Summary, want) {
			t.Errorf("inbox summary lacks %q: %s", want, f.events[0].Summary)
		}
	}
	if c := defaultInboxCondition(f.events[0]); c.Kind != "bead_closed" {
		t.Errorf("inbox condition: %+v", c)
	}
	// The note says who has it and lists each blocked criterion.
	if len(f.notes) != 1 {
		t.Fatalf("notes: %q", f.notes)
	}
	for _, want := range []string{
		"VERIFY: unverifiable [verifier], handed to the coordinator.",
		"\n- endpoint up [blocked by: command(curl)]\n",
		"\n- dashboard shows the new panel [blocked by: mcp(grafana/search_dashboards)]\n",
		"Worker's close reason: shipped CLASS: 0 — x\n",
	} {
		if !strings.Contains(f.notes[0], want) {
			t.Errorf("note lacks %q: %s", want, f.notes[0])
		}
	}
	if strings.Contains(f.notes[0], "\nCLASS:") {
		t.Errorf("hand-off note carries a CLASS line: %s", f.notes[0])
	}
	// The worker is told what it is told today.
	if !strings.Contains(out.String(), "do not retry") || !strings.Contains(out.String(), "no round was spent") {
		t.Fatalf("worker output: %s", out.String())
	}

	// A repeated close is refused without running the chain, whatever the
	// status, and writes nothing.
	for _, status := range []string{StatusInProgress, StatusOpen} {
		f.bead.Status = status
		out.Reset()
		if err := closeBead(cfg, f.env(), f.bead.ID, "shipped", "worker", &out); !errors.Is(err, errVerifyUnverifiable) {
			t.Fatalf("repeat (%s): %v", status, err)
		}
		if len(f.prompts) != 1 || len(f.events) != 1 || len(f.journal) != 1 || len(f.notes) != 1 || f.status != "" {
			t.Fatalf("repeat (%s) ran or wrote: prompts=%d events=%d journal=%d notes=%d status=%q", status, len(f.prompts), len(f.events), len(f.journal), len(f.notes), f.status)
		}
		if !strings.Contains(out.String(), "was not run again") || !strings.Contains(out.String(), "coordinator") {
			t.Fatalf("repeat output: %s", out.String())
		}
	}

	// A change to the evidence pointers runs the chain again.
	f.bead.Notes += "\nPR: https://github.com/o/r/pull/9"
	f.outs = []string{blockedTwoOut}
	if err := closeBead(cfg, f.env(), f.bead.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) || len(f.prompts) != 2 || len(f.events) != 2 || len(f.journal) != 2 {
		t.Fatalf("new pointer: err=%v prompts=%d events=%d journal=%d", err, len(f.prompts), len(f.events), len(f.journal))
	}
}

// A run the coordinator could not stand for stays with the operator.
func TestUnverifiableNotAttestableGoesToOperator(t *testing.T) {
	cases := map[string]struct {
		bead Bead
		out  string
		err  error
	}{
		"derived criteria": {
			bead: Bead{ID: "backend-ab12", Title: "t", Status: StatusInProgress, Description: "no criteria"},
			out:  `VERDICT {"verdict":"fail","derived":true,"criteria":[{"criterion":"a","pass":true,"evidence":"x"},{"criterion":"b","pass":false,"status":"policy_blocked","blocked_by":"command(curl)","evidence":"blocked"}]}`,
		},
		"a criterion left out": {
			bead: attestBead(),
			out:  `VERDICT {"verdict":"fail","criteria":[{"criterion":"endpoint up","pass":false,"status":"policy_blocked","blocked_by":"command(curl)","evidence":"blocked"}]}`,
		},
		"no verdict, policy-denied": {
			bead: noPRBead(),
			err:  errors.Join(errVerifierOutput, errors.New(`verifier gave no VERDICT line (stderr: tool required "command" permission)`)),
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeClose{bead: c.bead, outs: []string{c.out}, runErr: c.err}
			if err := closeBead(coordinatorModeConfig(), f.env(), f.bead.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
				t.Fatal(err)
			}
			if f.status != StatusNeedsMe || len(f.events) != 0 || len(f.journal) != 1 || f.journal[0].Action != "close" {
				t.Fatalf("status=%q events=%d journal=%+v", f.status, len(f.events), f.journal)
			}
		})
	}
}

func TestAttestedCloseAccepted(t *testing.T) {
	f := handOff(t)
	cfg := coordinatorModeConfig()
	var out strings.Builder
	if err := attestedClose(cfg, f.env(), noEnv, f.bead.ID, "", "coordinator", attestJSON(t, goodAttestation...), &out); err != nil {
		t.Fatal(err)
	}
	if f.closed == "" || !strings.Contains(out.String(), "closed backend-ab12 on attestation") {
		t.Fatalf("closed=%q out=%s", f.closed, out.String())
	}
	if on, set := f.labels[LabelRollingOut]; !set || on {
		t.Fatalf("rolling-out not cleared: %+v", f.labels)
	}
	if len(f.notes) != 3 {
		t.Fatalf("notes: %q", f.notes)
	}
	verifyNote := f.notes[1]
	for _, want := range []string{
		"VERIFY: attested [coordinator]\n",
		"\n✓ (attested) endpoint up — HTTP 200 with build abc123 [curl -sS https://example.com/healthz]\n",
		"\n✓ (attested) dashboard shows the new panel — panel \"Retries\" present on the service dashboard [grafana/search_dashboards]\n",
		"\nThe verifier could not check: endpoint up [blocked by: command(curl)]; dashboard shows the new panel [blocked by: mcp(grafana/search_dashboards)]",
	} {
		if !strings.Contains(verifyNote, want) {
			t.Errorf("VERIFY note lacks %q:\n%s", want, verifyNote)
		}
	}
	autoNote := f.notes[2]
	if autoNote != "AUTO: [coordinator L4 C3] closed backend-ab12 on attestation — 2 criteria the verifier could not check" || !isAttestedCloseNote(autoNote) {
		t.Fatalf("AUTO note: %q", autoNote)
	}
	last := f.journal[len(f.journal)-1]
	if len(f.journal) != 2 || last.Kind != journalVerifyAttested || last.Class != 3 || last.Action != "close" || !last.Pass || last.Bead != f.bead.ID {
		t.Fatalf("journal: %+v", f.journal)
	}
	// It is never a verifier pass.
	if _, fresh := verifyRounds(f.journal, f.bead.ID, time.Time{}); fresh || !passSuperseded(f.journal, f.bead.ID) {
		t.Fatalf("attestation counted as a verifier pass")
	}

	// Reopened, the task's next close runs the verifier again: the hand-off
	// was answered.
	f.closed, f.bead.Status = "", StatusInProgress
	f.outs = []string{blockedTwoOut}
	if err := closeBead(cfg, f.env(), f.bead.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) || len(f.prompts) != 2 || len(f.events) != 2 {
		t.Fatalf("close after reopen: err=%v prompts=%d events=%d", err, len(f.prompts), len(f.events))
	}
}

func TestAttestedCloseRefusals(t *testing.T) {
	type tc struct {
		// prepare changes the handed-off task or the call before it.
		prepare func(t *testing.T, f *fakeClose, cfg *Config, env *closeEnv, by *string, getenv *func(string) string, data *[]byte)
		want    string
		is      error
	}
	withAttestation := func(cs ...attestedCriterion) func(*testing.T, *fakeClose, *Config, *closeEnv, *string, *func(string) string, *[]byte) {
		return func(t *testing.T, _ *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, data *[]byte) {
			*data = attestJSON(t, cs...)
		}
	}
	cases := map[string]tc{
		"mode is operator": {
			prepare: func(_ *testing.T, _ *fakeClose, cfg *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				cfg.Verifier.OnUnverifiable = onUnverifiableOperator
			},
			want: `on_unverifiable is "operator"`,
		},
		"mode unset": {
			prepare: func(_ *testing.T, _ *fakeClose, cfg *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				cfg.Verifier.OnUnverifiable = ""
			},
			want: `on_unverifiable is "operator"`,
		},
		"by worker": {
			prepare: func(_ *testing.T, _ *fakeClose, _ *Config, _ *closeEnv, by *string, _ *func(string) string, _ *[]byte) {
				*by = "worker"
			},
			want: "only the coordinator attests",
		},
		"by the operator": {
			prepare: func(_ *testing.T, _ *fakeClose, _ *Config, _ *closeEnv, by *string, _ *func(string) string, _ *[]byte) {
				*by = "human"
			},
			want: "closes without --attest",
		},
		"the task's own worker as coordinator": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, getenv *func(string) string, _ *[]byte) {
				*getenv = func(k string) string {
					if k == "QUARTERMASTER_BEAD" {
						return f.bead.ID
					}
					return ""
				}
			},
			want: "a worker cannot attest",
		},
		"missing criterion": {prepare: withAttestation(goodAttestation[0]), want: `leaves out "dashboard shows the new panel"`},
		"extra criterion": {
			prepare: withAttestation(append(slices.Clone(goodAttestation), attestedCriterion{Criterion: "run green", Evidence: "x", Source: "y"})...),
			want:    `names "run green", which the run did not report as policy-blocked`,
		},
		"unknown criterion": {
			prepare: withAttestation(goodAttestation[0], attestedCriterion{Criterion: "dashboard shows the new panel ", Evidence: "x", Source: "y"}),
			want:    "did not report as policy-blocked",
		},
		"criterion twice": {
			prepare: withAttestation(goodAttestation[0], goodAttestation[0], goodAttestation[1]),
			want:    "more than once",
		},
		"empty evidence": {
			prepare: withAttestation(goodAttestation[0], attestedCriterion{Criterion: goodAttestation[1].Criterion, Evidence: " \n\t", Source: "grafana"}),
			want:    "needs both evidence",
		},
		"empty source": {
			prepare: withAttestation(goodAttestation[0], attestedCriterion{Criterion: goodAttestation[1].Criterion, Evidence: "seen", Source: ""}),
			want:    "needs both evidence",
		},
		"no criteria": {prepare: withAttestation(), want: "names no criteria"},
		"not the attestation format": {
			prepare: func(_ *testing.T, _ *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, data *[]byte) {
				*data = []byte(`{"criteria":[{"criterion":"endpoint up","evidence":"x","source":"y","verified":true}]}`)
			},
			want: "is not",
		},
		"a PR noted since the run": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.bead.Notes += "\nPR: https://github.com/o/r/pull/9"
			},
			want: "changed since the verifier's run",
		},
		"a criterion edited since the run": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.bead.Description = strings.Replace(f.bead.Description, "- endpoint up", "- endpoint up and fast", 1)
			},
			want: "changed since the verifier's run",
		},
		"the chain changed since the run": {
			prepare: func(_ *testing.T, _ *fakeClose, cfg *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				cfg.Verifier.Fallback = []string{"agy"}
			},
			want: "changed since the verifier's run",
		},
		"a later verify fail on record": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.journal = append(f.journal, journalRecord{At: time.Now(), Kind: journalVerify, Bead: f.bead.ID, Class: -1, Action: "close", Text: "✗ endpoint up — 500", VerifierContext: f.journal[0].VerifierContext})
			},
			want: "fail on live evidence",
		},
		"a later verify pass on record": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.journal = append(f.journal, journalRecord{At: time.Now(), Kind: journalVerify, Bead: f.bead.ID, Class: -1, Action: "close", Pass: true})
			},
			want: "is a pass",
		},
		"no run on record": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.journal = nil
			},
			want: "no verifier run on record",
		},
		"the dial below 3": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.denied = true
			},
			is: errNotAutonomous,
		},
		"the task needs_me": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.bead.Status = StatusNeedsMe
			},
			want: "is needs_me",
		},
		"the task blocked": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.bead.Status = StatusBlocked
			},
			want: "only an open or in_progress task",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := handOff(t)
			cfg := coordinatorModeConfig()
			env := f.env()
			by, getenv, data := "coordinator", noEnv, attestJSON(t, goodAttestation...)
			c.prepare(t, f, &cfg, &env, &by, &getenv, &data)
			notes, journal, events := len(f.notes), len(f.journal), len(f.events)
			err := attestedClose(cfg, env, getenv, f.bead.ID, "", by, data, io.Discard)
			if !errors.Is(err, errAttestRefused) {
				t.Fatalf("want a refusal, got %v", err)
			}
			if c.is != nil && !errors.Is(err, c.is) {
				t.Fatalf("want %v, got %v", c.is, err)
			}
			if c.want != "" && !strings.Contains(err.Error(), c.want) {
				t.Fatalf("refusal %q lacks %q", err, c.want)
			}
			if f.closed != "" || len(f.notes) != notes || len(f.journal) != journal || len(f.events) != events || len(f.labels) != 0 || f.status != "" {
				t.Fatalf("a refusal changed something: closed=%q notes=%q journal=%d events=%d labels=%v status=%q", f.closed, f.notes, len(f.journal), len(f.events), f.labels, f.status)
			}
		})
	}
}

// The dial check is the real one: a level below 3, and autonomy off, refuse.
func TestAttestedCloseUsesTheDial(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := coordinatorModeConfig()
	live := func(b Bead, by string) (string, error) { return cfg.enforce(b, "close", by) }

	f := handOff(t)
	f.bead.Labels = append(f.bead.Labels, "autonomy:2")
	env := f.env()
	env.enforce = live
	err := attestedClose(cfg, env, noEnv, f.bead.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard)
	if !errors.Is(err, errAttestRefused) || !errors.Is(err, errNotAutonomous) || !strings.Contains(err.Error(), "class 3") || f.closed != "" {
		t.Fatalf("level 2: %v closed=%q", err, f.closed)
	}

	f = handOff(t)
	f.bead.Labels = append(f.bead.Labels, "autonomy:7")
	env = f.env()
	env.enforce = live
	if err := os.WriteFile(autonomyStopPath(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err = attestedClose(cfg, env, noEnv, f.bead.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard)
	if !errors.Is(err, errAttestRefused) || !strings.Contains(err.Error(), "autonomy is off") || f.closed != "" {
		t.Fatalf("autonomy off: %v closed=%q", err, f.closed)
	}
	if err := os.Remove(autonomyStopPath()); err != nil {
		t.Fatal(err)
	}
	if err := attestedClose(cfg, env, noEnv, f.bead.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard); err != nil || f.closed == "" || !hasNote(f.notes, "AUTO: [coordinator L7 C3] closed backend-ab12 on attestation") {
		t.Fatalf("autonomy back on at 7: %v closed=%q notes=%q", err, f.closed, f.notes)
	}
}

func TestReadAttestation(t *testing.T) {
	got, err := readAttestation("-", strings.NewReader(`{"criteria":[]}`), nil)
	if err != nil || string(got) != `{"criteria":[]}` {
		t.Fatalf("stdin: %q %v", got, err)
	}
	path := filepath.Join(t.TempDir(), "a.json")
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readAttestation(path, nil, os.ReadFile); err != nil || string(got) != "{}" {
		t.Fatalf("file: %q %v", got, err)
	}
	big := strings.Repeat("x", maxAttestationBytes+10)
	got, _ = readAttestation("-", strings.NewReader(big), nil)
	if _, err := parseAttestation(got); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized attestation: %v", err)
	}
	if _, err := parseAttestation([]byte(`{"criteria":[{"criterion":"a","evidence":"b","source":"c"}]} {}`)); err == nil {
		t.Fatal("two JSON values accepted")
	}
}

// Catch-up, the digest and the report list an attested close as its own
// kind, at any class, never folded into a count of low-class steps.
// A criterion added while the verifier runs is not bound to its verdict: the
// hand-off record's guard is the guard of the description it checked, the
// coordinator cannot attest the edited task with the old blocked list, and
// the next close runs the chain again instead of waiting on the hand-off.
func TestHandOffGuardBindsTheCheckedDescription(t *testing.T) {
	cfg := coordinatorModeConfig()
	f := &fakeClose{bead: attestBead(), outs: []string{blockedTwoOut}}
	checked := f.bead
	env := f.env()
	run := env.verify
	env.verify = func(dir, prompt string) (string, error) {
		out, err := run(dir, prompt)
		f.bead.Description += "- alerts routed to the new channel\n"
		return out, err
	}
	if err := closeBead(cfg, env, f.bead.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatalf("worker close: %v", err)
	}
	if len(f.journal) != 1 || f.journal[0].Action != unverifiableHandoffAction {
		t.Fatalf("journal: %+v", f.journal)
	}
	chain := verifierChain(cfg, f.env(), checked)
	if want := verifierGuardContext(chainVerifierContext(chain), absentFallbacks(f.env(), chain)); f.journal[0].VerifierContext != want {
		t.Fatalf("hand-off guard is not the checked description's: %q, want %q", f.journal[0].VerifierContext, want)
	}
	edited := verifierChain(cfg, f.env(), f.bead)
	if f.journal[0].VerifierContext == verifierGuardContext(chainVerifierContext(edited), absentFallbacks(f.env(), edited)) {
		t.Fatal("hand-off guard matches the edited description")
	}

	// The attestation of the old blocked list is refused, and nothing changes.
	notes := len(f.notes)
	err := attestedClose(cfg, f.env(), noEnv, f.bead.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard)
	if !errors.Is(err, errAttestRefused) || !strings.Contains(err.Error(), "changed since the verifier's run") {
		t.Fatalf("attest on the edited task: %v", err)
	}
	if f.closed != "" || f.status != "" || len(f.journal) != 1 || len(f.notes) != notes || len(f.events) != 1 || len(f.labels) != 0 {
		t.Fatalf("refused attestation wrote: closed=%q status=%q journal=%d notes=%d events=%d labels=%+v", f.closed, f.status, len(f.journal), len(f.notes), len(f.events), f.labels)
	}

	// The next close runs the chain again on the edited task.
	f.outs = []string{blockedTwoOut}
	var out strings.Builder
	_ = closeBead(cfg, f.env(), f.bead.ID, "shipped", "worker", &out)
	if len(f.prompts) != 2 || strings.Contains(out.String(), "was not run again") {
		t.Fatalf("repeat close did not run the chain: prompts=%d out=%s", len(f.prompts), out.String())
	}
	if !strings.Contains(f.prompts[1], "alerts routed to the new channel") {
		t.Fatalf("second run did not check the edited criteria: %s", f.prompts[1])
	}
}

func TestAttestedCloseIsItsOwnKind(t *testing.T) {
	attested := autoStep{Bead: "backend-ab12", Note: "AUTO: [coordinator L4 C3] closed backend-ab12 on attestation — 2 criteria the verifier could not check"}
	other := autoStep{Bead: "backend-ab12", Note: "AUTO: [coordinator L4 C3] close — shipped"}
	want := "backend-ab12 C3 closed on attestation by coordinator: 2 criteria the verifier could not check"

	lines := autoLines([]autoStep{other, attested})
	if !slices.Contains(lines, want) || !slices.Contains(lines, "backend-ab12: 1 step(s) at class 3 or below") {
		t.Fatalf("autoLines: %q", lines)
	}
	if isAttestedCloseNote(other.Note) || isAttestedCloseNote("closed backend-ab12 on attestation") {
		t.Fatal("matched a note that is not an attested close")
	}

	if decided := catchupDecidedLines([]autoStep{other, attested}); !slices.Contains(decided, want) {
		t.Fatalf("catch-up decided: %q", decided)
	}
	items := catchupDecidedItems([]autoStep{other, attested})
	kinds := []string{items[0].Kind, items[1].Kind}
	if !slices.Contains(kinds, catchupKindAttestedClose) || !slices.Contains(kinds, "auto") {
		t.Fatalf("catch-up items: %+v", items)
	}

	report := renderReport(Report{Auto: []AutoSteps{{Bead: Bead{ID: "backend-ab12"}, Notes: []string{other.Note, attested.Note}}}}, time.Now())
	if !strings.Contains(report, "- "+want+"\n") {
		t.Fatalf("report:\n%s", report)
	}
}

// The hand-off and the attested close on the real PostgreSQL store: the
// blocked criteria survive the journal, the inbox item is written once, and
// the task closes.
func TestAttestedCloseOnPostgresStore(t *testing.T) {
	env := newStorePGTestEnv(t)
	cfg := env.cfg
	cfg.Verifier.OnUnverifiable = onUnverifiableCoordinator
	b, err := Beads{}.Create(BeadCreateOpts{Title: "attested", Type: "task", Labels: []string{"repo:app"}, Description: "Ship it.\n\n## Acceptance\n- run green\n"})
	if err != nil {
		t.Fatal(err)
	}
	runs := 0
	workerClose := func() error {
		cenv := liveCloseEnv(cfg)
		cenv.verify = func(string, string) (string, error) { runs++; return blockedOut, nil }
		return closeBead(cfg, cenv, b.ID, "shipped", "worker", io.Discard)
	}
	count := func(table, kind string) string {
		return env.sql(t, "SELECT count(*) FROM qm_core."+table+" WHERE task_id = '"+b.ID+"' AND kind = '"+kind+"';")
	}
	if err := workerClose(); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatalf("worker close: %v", err)
	}
	env.restart()
	if err := workerClose(); !errors.Is(err, errVerifyUnverifiable) || runs != 1 {
		t.Fatalf("repeat close: %v runs=%d", err, runs)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+b.ID+"';"); got != StatusOpen {
		t.Fatalf("hand-off changed the status to %q", got)
	}
	if n, items := count("journal_entries", journalVerifyUnverifiable), count("inbox_items", string(EventVerifyUnverifiable)); n != "1" || items != "1" {
		t.Fatalf("%s verify_unverifiable records and %s inbox items, want 1 and 1", n, items)
	}
	recs, err := readJournal(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := latestVerifierRecord(recs, b.ID)
	if blocked, okb := recordedBlockedCriteria(rec.Text); !ok || !okb || len(blocked) != 1 || blocked[0] != (blockedCriterion{Criterion: "run green", BlockedBy: "command(curl)"}) {
		t.Fatalf("record on the store: %+v", rec)
	}
	env.restart()
	data := attestJSON(t, attestedCriterion{Criterion: "run green", Evidence: "run 123 succeeded", Source: "gh run view 123"})
	if err := attestedClose(cfg, liveCloseEnv(cfg), noEnv, b.ID, "", "coordinator", data, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+b.ID+"';"); got != StatusClosed {
		t.Fatalf("attested close left status %q", got)
	}
	if got := count("journal_entries", journalVerifyAttested); got != "1" {
		t.Fatalf("%s verify_attested records, want 1", got)
	}
}
