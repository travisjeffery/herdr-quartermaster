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
	cfg := defaultConfig()
	cfg.Verifier.OnUnverifiable = onUnverifiableCoordinator
	return cfg
}

// attestTask has three criteria; blockedTwoOut passes the first and could
// check neither of the others.
func attestTask() Task {
	return Task{ID: "backend-ab12", Title: "Ship the panel", Status: StatusInProgress, Labels: []string{LabelRollingOut},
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
	f := &fakeClose{task: attestTask(), outs: []string{blockedTwoOut}}
	if err := closeTask(coordinatorModeConfig(), f.env(), f.task.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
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
	cfg := defaultConfig()
	cfg.Verifier.OnUnverifiable = onUnverifiableOperator
	f := &fakeClose{task: attestTask(), outs: []string{blockedTwoOut}}
	if err := closeTask(cfg, f.env(), f.task.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatal(err)
	}
	if f.status != StatusNeedsMe || len(f.events) != 0 || len(f.journal) != 1 || f.journal[0].Action != "close" || strings.Contains(f.journal[0].Text, blockedCriteriaTag) {
		t.Fatalf("status=%q events=%+v journal=%+v", f.status, f.events, f.journal)
	}
	if !hasNote(f.notes, "VERIFY: unverifiable [verifier], escalated to human") {
		t.Fatalf("notes: %q", f.notes)
	}
	// The coordinator cannot attest an operator escalation.
	if err := attestedClose(cfg, f.env(), noEnv, f.task.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard); !errors.Is(err, errAttestRefused) || f.closed != "" {
		t.Fatalf("attest in operator mode: %v closed=%q", err, f.closed)
	}
}

func TestUnverifiableHandedToCoordinator(t *testing.T) {
	var out strings.Builder
	f := &fakeClose{task: attestTask(), outs: []string{blockedTwoOut}}
	cfg := coordinatorModeConfig()
	err := closeTask(cfg, f.env(), f.task.ID, "shipped\nCLASS: 0 — x", "worker", &out)
	if !errors.Is(err, errVerifyUnverifiable) || errors.Is(err, errVerifyFailed) || f.closed != "" {
		t.Fatalf("err=%v closed=%q", err, f.closed)
	}
	// The status is left as it was.
	if f.status != "" || f.task.Status != StatusInProgress {
		t.Fatalf("status changed: %q / %q", f.status, f.task.Status)
	}
	// One record, still verify_unverifiable, with the blocked criteria.
	if len(f.journal) != 1 || f.journal[0].Kind != journalVerifyUnverifiable || f.journal[0].Action != unverifiableHandoffAction || f.journal[0].VerifierContext == "" || f.journal[0].Pass {
		t.Fatalf("journal: %+v", f.journal)
	}
	if got, ok := recordedBlockedCriteria(f.journal[0].Text); !ok || !slices.Equal(got, wantBlocked) {
		t.Fatalf("blocked criteria on record: %+v %v", got, ok)
	}
	if fails, fresh := verifyRounds(f.journal, f.task.ID, time.Time{}); fails != 0 || fresh {
		t.Fatalf("hand-off spent a round or counted as a pass: %d %v", fails, fresh)
	}
	// One inbox item for the coordinator.
	if len(f.events) != 1 || f.events[0].Kind != EventVerifyUnverifiable || string(f.events[0].Kind) != "verify_unverifiable" || f.events[0].Task != f.task.ID {
		t.Fatalf("events: %+v", f.events)
	}
	for _, want := range []string{"- endpoint up [blocked by: command(curl)]", "- dashboard shows the new panel [blocked by: mcp(grafana/search_dashboards)]", "--by coordinator --attest"} {
		if !strings.Contains(f.events[0].Summary, want) {
			t.Errorf("inbox summary lacks %q: %s", want, f.events[0].Summary)
		}
	}
	if c := defaultInboxCondition(f.events[0]); c.Kind != "task_closed" {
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
	if !strings.Contains(out.String(), "do not retry") || !strings.Contains(out.String(), "No round was spent") {
		t.Fatalf("worker output: %s", out.String())
	}

	// A repeated close is refused without running the chain, whatever the
	// status, and writes nothing.
	for _, status := range []string{StatusInProgress, StatusOpen} {
		f.task.Status = status
		out.Reset()
		if err := closeTask(cfg, f.env(), f.task.ID, "shipped", "worker", &out); !errors.Is(err, errVerifyUnverifiable) {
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
	f.task.Notes += "\nPR: https://github.com/o/r/pull/9"
	f.outs = []string{blockedTwoOut}
	if err := closeTask(cfg, f.env(), f.task.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) || len(f.prompts) != 2 || len(f.events) != 2 || len(f.journal) != 2 {
		t.Fatalf("new pointer: err=%v prompts=%d events=%d journal=%d", err, len(f.prompts), len(f.events), len(f.journal))
	}
}

// Every unverified close reaches the coordinator in this mode. What changes
// with the shape of the run is what the coordinator has to cover: a verdict
// that cleanly covers the task keeps its passes, and anything else credits
// nothing, so the whole task is asked for.
func TestUnverifiableAlwaysHandsTheCoordinatorWhatNobodyChecked(t *testing.T) {
	cases := map[string]struct {
		task Task
		out  string
		err  error
		want []blockedCriterion
	}{
		"derived criteria keep the passes": {
			task: Task{ID: "backend-ab12", Title: "t", Status: StatusInProgress, Description: "no criteria"},
			out:  `VERDICT {"verdict":"fail","derived":true,"criteria":[{"criterion":"a","pass":true,"evidence":"x"},{"criterion":"b","pass":false,"status":"policy_blocked","blocked_by":"command(curl)","evidence":"blocked"}]}`,
			want: []blockedCriterion{{Criterion: "b", BlockedBy: "command(curl)"}},
		},
		"a criterion left out credits nothing": {
			task: attestTask(),
			out:  `VERDICT {"verdict":"fail","criteria":[{"criterion":"endpoint up","pass":false,"status":"policy_blocked","blocked_by":"command(curl)","evidence":"blocked"}]}`,
			want: []blockedCriterion{
				{Criterion: "run green", BlockedBy: "no verifier produced a verdict covering this criterion"},
				{Criterion: "endpoint up", BlockedBy: "no verifier produced a verdict covering this criterion"},
				{Criterion: "dashboard shows the new panel", BlockedBy: "no verifier produced a verdict covering this criterion"},
			},
		},
		"no verdict, policy-denied": {
			task: noPRTask(),
			err:  errors.Join(errVerifierOutput, errors.New(`verifier gave no VERDICT line (stderr: tool required "command" permission)`)),
			want: []blockedCriterion{{Criterion: "run green", BlockedBy: "no verifier produced a verdict covering this criterion"}},
		},
		"no criteria and no verdict at all": {
			task: Task{ID: "backend-ab12", Title: "t", Status: StatusInProgress, Description: "Audit the panel."},
			err:  errors.New("verifier claude: exit status 1: spend limit reached"),
			want: []blockedCriterion{{Criterion: uncheckedGoalCriterion, BlockedBy: "no verifier could run"}},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeClose{task: c.task, outs: []string{c.out}, runErr: c.err}
			if err := closeTask(coordinatorModeConfig(), f.env(), f.task.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
				t.Fatal(err)
			}
			if f.status != "" || len(f.events) != 1 || f.events[0].Kind != EventVerifyUnverifiable {
				t.Fatalf("status=%q events=%+v journal=%+v", f.status, f.events, f.journal)
			}
			rec, ok := latestVerifierRecord(f.journal, f.task.ID)
			if !ok || rec.Action != unverifiableHandoffAction {
				t.Fatalf("record: %+v", rec)
			}
			if got, ok := recordedBlockedCriteria(rec.Text); !ok || !slices.Equal(got, c.want) {
				t.Fatalf("unchecked criteria: %+v, want %+v", got, c.want)
			}
		})
	}
}

// The reported case, end to end: the primary cannot see the live evidence and
// the live fallback is out of quota. The primary's passes stand, the
// coordinator attests only what nobody checked, and the record says who could
// not run and why.
func TestAttestedCloseAfterTheFallbackCouldNotRun(t *testing.T) {
	cfg := coordinatorModeConfig()
	cfg.Verifier.Backend = "pi"
	cfg.Verifier.Fallback = []string{"claude"}
	f := &fakeClose{task: attestTask(), outs: []string{blockedTwoOut}, fallback: map[string]fakeVerifierRun{
		"claude": {err: errors.New("verifier claude: exit status 1: You have hit your spend limit")},
	}}
	var out strings.Builder
	if err := closeTask(cfg, f.env(), f.task.ID, "shipped", "worker", &out); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatalf("worker close: %v", err)
	}
	if f.status != "" || f.task.Status != StatusInProgress || len(f.events) != 1 || f.events[0].Kind != EventVerifyUnverifiable {
		t.Fatalf("the task was parked instead of handed over: status=%q/%q events=%+v", f.status, f.task.Status, f.events)
	}
	for _, want := range []string{
		"The verifiers that ran could not check these criteria, and the rest could not run at all: claude could not run (verifier claude: exit status 1: You have hit your spend limit).",
		"handed to the coordinator",
	} {
		if !strings.Contains(out.String(), want) && !strings.Contains(f.events[0].Summary, want) {
			t.Errorf("neither the output nor the inbox item says %q:\n%s\n%s", want, out.String(), f.events[0].Summary)
		}
	}
	// One infra record for the backend's health, one hand-off for the close.
	if len(f.journal) != 2 || f.journal[0].Kind != journalVerifyInfra || f.journal[1].Action != unverifiableHandoffAction {
		t.Fatalf("journal: %+v", f.journal)
	}
	if got, ok := recordedBlockedCriteria(f.journal[1].Text); !ok || !slices.Equal(got, wantBlocked) {
		t.Fatalf("unchecked criteria should be the primary's blocked ones: %+v", got)
	}

	// The worker that did the work still cannot attest its own close, however
	// the verifier failed.
	workerEnv := func(k string) string {
		if k == envTask {
			return f.task.ID
		}
		return ""
	}
	if err := attestedClose(cfg, f.env(), workerEnv, f.task.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard); !errors.Is(err, errAttestRefused) || f.closed != "" {
		t.Fatalf("the task's own worker attested: %v closed=%q", err, f.closed)
	}

	if err := attestedClose(cfg, f.env(), noEnv, f.task.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard); err != nil {
		t.Fatalf("attested close: %v", err)
	}
	if f.closed == "" {
		t.Fatal("the coordinator's attestation did not close the task")
	}
	note := f.notes[1]
	for _, want := range []string{
		"✓ (attested) endpoint up — HTTP 200 with build abc123 [curl -sS https://example.com/healthz]",
		"Verifiers that could not run on that close: claude could not run (verifier claude: exit status 1: You have hit your spend limit)",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("attestation note lacks %q:\n%s", want, note)
		}
	}
	last := f.journal[len(f.journal)-1]
	if last.Kind != journalVerifyAttested || !strings.Contains(last.Text, "claude could not run") {
		t.Fatalf("attestation record: %+v", last)
	}
}

// No verifier ran at all, so nothing is credited: the coordinator covers every
// criterion, and the record says plainly that no verifier ran.
func TestAttestedCloseWhenNoVerifierCouldRun(t *testing.T) {
	cfg := coordinatorModeConfig()
	cfg.Verifier.Backend = "pi"
	cfg.Verifier.Fallback = []string{"claude", "agy"}
	f := &fakeClose{task: attestTask(), runErr: errors.New("verifier pi: exit status 1: 429 quota exhausted"), fallback: map[string]fakeVerifierRun{
		"claude": {err: errors.New("verifier claude: exit status 1: spend limit reached")},
		"agy":    {err: errors.New("verifier agy: signal: killed")},
	}}
	var out strings.Builder
	if err := closeTask(cfg, f.env(), f.task.ID, "shipped", "worker", &out); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatalf("worker close: %v", err)
	}
	if !strings.Contains(out.String(), "No verifier could run, so nothing was checked:") ||
		!strings.Contains(out.String(), "Nothing failed; the work has simply not been verified yet.") {
		t.Fatalf("output: %s", out.String())
	}
	rec, _ := latestVerifierRecord(f.journal, f.task.ID)
	blocked, ok := recordedBlockedCriteria(rec.Text)
	if !ok || len(blocked) != 3 {
		t.Fatalf("every criterion should be unchecked: %+v", blocked)
	}
	for i, want := range []string{"run green", "endpoint up", "dashboard shows the new panel"} {
		if blocked[i].Criterion != want || blocked[i].BlockedBy != "no verifier could run" {
			t.Fatalf("unchecked[%d] = %+v", i, blocked[i])
		}
	}
	if u := recordedUnavailableVerifiers(rec.Text); len(u) != 3 || u[0].Backend != "pi" || u[1].Backend != "claude" || u[2].Backend != "agy" {
		t.Fatalf("unavailable verifiers: %+v", u)
	}
	// A partial attestation is refused: there is no pass to lean on.
	if err := attestedClose(cfg, f.env(), noEnv, f.task.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard); !errors.Is(err, errAttestRefused) || !strings.Contains(err.Error(), `leaves out "run green"`) {
		t.Fatalf("partial attestation: %v", err)
	}
	full := append([]attestedCriterion{{Criterion: "run green", Evidence: "run 123 succeeded", Source: "gh run view 123"}}, goodAttestation...)
	if err := attestedClose(cfg, f.env(), noEnv, f.task.ID, "", "coordinator", attestJSON(t, full...), io.Discard); err != nil || f.closed == "" {
		t.Fatalf("full attestation: %v closed=%q", err, f.closed)
	}
	if !strings.Contains(f.notes[1], "no verifier could run") || !strings.Contains(f.notes[1], "agy could not run (verifier agy: signal: killed)") {
		t.Fatalf("attestation note does not say no verifier ran:\n%s", f.notes[1])
	}
}

// A hand-off that included a verifier that could not run does not hold the
// chain forever. Inside the retry window a repeat close runs nothing; after
// it, the chain runs again and a real verdict wins. The attestation stays
// available the whole time.
func TestHandoffGuardExpiresWhenAVerifierCouldNotRun(t *testing.T) {
	cfg := coordinatorModeConfig()
	cfg.Verifier.Backend = "pi"
	cfg.Verifier.Fallback = []string{"claude"}
	f := &fakeClose{task: noPRTask(), outs: []string{blockedOut}, fallback: map[string]fakeVerifierRun{
		"claude": {err: errors.New("verifier claude: exit status 1: spend limit reached")},
	}}
	env := f.env()
	clock := mutableClock(&env)
	if err := closeTask(cfg, env, f.task.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatal(err)
	}
	// Inside the window: nothing runs, nothing is written twice.
	*clock = clock.Add(verifyInfraRetryAfter - time.Minute)
	var out strings.Builder
	if err := closeTask(cfg, env, f.task.ID, "shipped", "worker", &out); !errors.Is(err, errVerifyUnverifiable) || len(f.prompts) != 1 || len(f.events) != 1 {
		t.Fatalf("repeat inside the window: err=%v prompts=%d events=%d", err, len(f.prompts), len(f.events))
	}
	if !strings.Contains(out.String(), "a close more than 1h0m0s after that run tries the chain again") {
		t.Fatalf("repeat output does not say what unblocks it: %s", out.String())
	}
	// The provider is back. A close after the window gets a real verdict, and
	// the pass closes the task without any attestation.
	*clock = clock.Add(2 * time.Minute)
	f.outs = []string{blockedOut}
	f.fallback["claude"] = fakeVerifierRun{out: passOut}
	if err := closeTask(cfg, env, f.task.ID, "shipped", "worker", io.Discard); err != nil || f.closed != "shipped" || len(f.prompts) != 2 {
		t.Fatalf("close after the provider returned: err=%v closed=%q prompts=%d", err, f.closed, len(f.prompts))
	}
	if last := f.journal[len(f.journal)-1]; last.Kind != journalVerify || !last.Pass {
		t.Fatalf("journal: %+v", f.journal)
	}

	// A run in which every installed verifier answered keeps its guard: there
	// is nothing an hour could change.
	g := &fakeClose{task: noPRTask(), outs: []string{blockedOut}, fallback: map[string]fakeVerifierRun{"claude": {out: blockedOut}}}
	genv := g.env()
	gclock := mutableClock(&genv)
	if err := closeTask(cfg, genv, g.task.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatal(err)
	}
	*gclock = gclock.Add(24 * time.Hour)
	if err := closeTask(cfg, genv, g.task.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) || len(g.prompts) != 1 {
		t.Fatalf("a clean unverifiable run was retried: err=%v prompts=%d", err, len(g.prompts))
	}
	// And its hand-off is still answerable a day later.
	data := attestJSON(t, attestedCriterion{Criterion: "run green", Evidence: "run 123 succeeded", Source: "gh run view 123"})
	if err := attestedClose(cfg, genv, noEnv, g.task.ID, "", "coordinator", data, io.Discard); err != nil || g.closed == "" {
		t.Fatalf("attestation a day later: %v closed=%q", err, g.closed)
	}
}

func TestAttestedCloseAccepted(t *testing.T) {
	f := handOff(t)
	cfg := coordinatorModeConfig()
	var out strings.Builder
	if err := attestedClose(cfg, f.env(), noEnv, f.task.ID, "", "coordinator", attestJSON(t, goodAttestation...), &out); err != nil {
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
	if autoNote != "AUTO: [coordinator] closed backend-ab12 on attestation — 2 criteria the verifier could not check" || !isAttestedCloseNote(autoNote) {
		t.Fatalf("AUTO note: %q", autoNote)
	}
	last := f.journal[len(f.journal)-1]
	if len(f.journal) != 2 || last.Kind != journalVerifyAttested || last.Class != 3 || last.Action != "close" || !last.Pass || last.Task != f.task.ID {
		t.Fatalf("journal: %+v", f.journal)
	}
	// It is never a verifier pass.
	if _, fresh := verifyRounds(f.journal, f.task.ID, time.Time{}); fresh || !passSuperseded(f.journal, f.task.ID) {
		t.Fatalf("attestation counted as a verifier pass")
	}

	// Reopened, the task's next close runs the verifier again: the hand-off
	// was answered.
	f.closed, f.task.Status = "", StatusInProgress
	f.outs = []string{blockedTwoOut}
	if err := closeTask(cfg, f.env(), f.task.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) || len(f.prompts) != 2 || len(f.events) != 2 {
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
						return f.task.ID
					}
					return ""
				}
			},
			want: "a worker cannot attest",
		},
		"missing criterion": {prepare: withAttestation(goodAttestation[0]), want: `leaves out "dashboard shows the new panel"`},
		"extra criterion": {
			prepare: withAttestation(append(slices.Clone(goodAttestation), attestedCriterion{Criterion: "run green", Evidence: "x", Source: "y"})...),
			want:    `names "run green", which the run did not leave unchecked`,
		},
		"unknown criterion": {
			prepare: withAttestation(goodAttestation[0], attestedCriterion{Criterion: "dashboard shows the new panel ", Evidence: "x", Source: "y"}),
			want:    "did not leave unchecked",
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
				f.task.Notes += "\nPR: https://github.com/o/r/pull/9"
			},
			want: "changed since the verifier's run",
		},
		"a criterion edited since the run": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.task.Description = strings.Replace(f.task.Description, "- endpoint up", "- endpoint up and fast", 1)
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
				f.journal = append(f.journal, journalRecord{At: time.Now(), Kind: journalVerify, Task: f.task.ID, Class: -1, Action: "close", Text: "✗ endpoint up — 500", VerifierContext: f.journal[0].VerifierContext})
			},
			want: "fail on live evidence",
		},
		"a later verify pass on record": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.journal = append(f.journal, journalRecord{At: time.Now(), Kind: journalVerify, Task: f.task.ID, Class: -1, Action: "close", Pass: true})
			},
			want: "is a pass",
		},
		"no run on record": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.journal = nil
			},
			want: "no verifier run on record",
		},
		"a tripped breaker": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.denied = true
			},
			is: errBreaker,
		},
		"the task needs_me": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.task.Status = StatusNeedsMe
			},
			want: "is needs_me",
		},
		"the task blocked": {
			prepare: func(_ *testing.T, f *fakeClose, _ *Config, _ *closeEnv, _ *string, _ *func(string) string, _ *[]byte) {
				f.task.Status = StatusBlocked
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
			err := attestedClose(cfg, env, getenv, f.task.ID, "", by, data, io.Discard)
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

// The breaker check is the real one, and dial-era labels mean nothing.
func TestAttestedCloseBreaker(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := coordinatorModeConfig()
	live := func(b Task, by string) (string, error) { return cfg.enforce(b, "close", by) }
	f := handOff(t)
	f.task.Labels = append(f.task.Labels, "autonomy:2", "supervised")
	env := f.env()
	env.enforce = live
	if err := tripBreaker(f.task.ID, "loop", time.Now()); err != nil {
		t.Fatal(err)
	}
	err := attestedClose(cfg, env, noEnv, f.task.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard)
	if !errors.Is(err, errAttestRefused) || !errors.Is(err, errBreaker) || f.closed != "" {
		t.Fatalf("tripped: %v closed=%q", err, f.closed)
	}
	if err := saveBreakers(map[string]autonomyBreaker{}); err != nil {
		t.Fatal(err)
	}
	if err := attestedClose(cfg, env, noEnv, f.task.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard); err != nil || f.closed == "" || !hasNote(f.notes, "AUTO: [coordinator] closed backend-ab12 on attestation") {
		t.Fatalf("reset: %v closed=%q notes=%q", err, f.closed, f.notes)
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
	f := &fakeClose{task: attestTask(), outs: []string{blockedTwoOut}}
	checked := f.task
	env := f.env()
	run := env.verify
	env.verify = func(dir, prompt string) (string, error) {
		out, err := run(dir, prompt)
		f.task.Description += "- alerts routed to the new channel\n"
		return out, err
	}
	if err := closeTask(cfg, env, f.task.ID, "shipped", "worker", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatalf("worker close: %v", err)
	}
	if len(f.journal) != 1 || f.journal[0].Action != unverifiableHandoffAction {
		t.Fatalf("journal: %+v", f.journal)
	}
	chain := verifierChain(cfg, f.env(), checked)
	if want := verifierGuardContext(chainVerifierContext(chain), absentFallbacks(f.env(), chain)); f.journal[0].VerifierContext != want {
		t.Fatalf("hand-off guard is not the checked description's: %q, want %q", f.journal[0].VerifierContext, want)
	}
	edited := verifierChain(cfg, f.env(), f.task)
	if f.journal[0].VerifierContext == verifierGuardContext(chainVerifierContext(edited), absentFallbacks(f.env(), edited)) {
		t.Fatal("hand-off guard matches the edited description")
	}

	// The attestation of the old blocked list is refused, and nothing changes.
	notes := len(f.notes)
	err := attestedClose(cfg, f.env(), noEnv, f.task.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard)
	if !errors.Is(err, errAttestRefused) || !strings.Contains(err.Error(), "changed since the verifier's run") {
		t.Fatalf("attest on the edited task: %v", err)
	}
	if f.closed != "" || f.status != "" || len(f.journal) != 1 || len(f.notes) != notes || len(f.events) != 1 || len(f.labels) != 0 {
		t.Fatalf("refused attestation wrote: closed=%q status=%q journal=%d notes=%d events=%d labels=%+v", f.closed, f.status, len(f.journal), len(f.notes), len(f.events), f.labels)
	}

	// The next close runs the chain again on the edited task.
	f.outs = []string{blockedTwoOut}
	var out strings.Builder
	_ = closeTask(cfg, f.env(), f.task.ID, "shipped", "worker", &out)
	if len(f.prompts) != 2 || strings.Contains(out.String(), "was not run again") {
		t.Fatalf("repeat close did not run the chain: prompts=%d out=%s", len(f.prompts), out.String())
	}
	if !strings.Contains(f.prompts[1], "alerts routed to the new channel") {
		t.Fatalf("second run did not check the edited criteria: %s", f.prompts[1])
	}
}

func TestAttestedCloseIsItsOwnKind(t *testing.T) {
	attested := autoStep{Task: "backend-ab12", Note: "AUTO: [coordinator] closed backend-ab12 on attestation — 2 criteria the verifier could not check"}
	other := autoStep{Task: "backend-ab12", Note: "AUTO: [coordinator] close — shipped"}
	want := "backend-ab12 closed on attestation by coordinator: 2 criteria the verifier could not check"

	lines := autoLines([]autoStep{other, attested})
	if !slices.Contains(lines, want) || !slices.Contains(lines, "backend-ab12: close — shipped") {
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

	report := renderReport(Report{Auto: []AutoSteps{{Task: Task{ID: "backend-ab12"}, Notes: []string{other.Note, attested.Note}}}}, time.Now())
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
	b, err := Tasks{}.Create(TaskCreateOpts{Title: "attested", Type: "task", Labels: []string{"repo:app"}, Description: "Ship it.\n\n## Acceptance\n- run green\n"})
	if err != nil {
		t.Fatal(err)
	}
	runs := 0
	workerClose := func() error {
		cenv := liveCloseEnv(cfg)
		cenv.verify = func(string, string) (string, error) { runs++; return blockedOut, nil }
		return closeTask(cfg, cenv, b.ID, "shipped", "worker", io.Discard)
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

// A verifier that could not run is an attempt's outcome in the machine
// readable reports too, never the chain's.
func TestCouldNotRunIsNotAChainOutcomeInReports(t *testing.T) {
	cfg := coordinatorModeConfig()
	cfg.Verifier.Backend = "pi"
	cfg.Verifier.Fallback = []string{"claude"}
	f := &fakeClose{task: noPRTask(), runErr: errors.New("verifier pi: exit status 1: 429 quota exhausted"), fallback: map[string]fakeVerifierRun{
		"claude": {err: errors.New("verifier claude: exit status 1: spend limit reached")},
	}}
	var out strings.Builder
	if err := verifierDryRun(cfg, f.env(), f.task, &out); !errors.Is(err, errVerifierDryRunNotPassed) || !strings.Contains(err.Error(), "(unverifiable)") {
		t.Fatalf("dry run: %v", err)
	}
	if !strings.Contains(out.String(), "outcome unverifiable") || !strings.Contains(out.String(), "No verifier could run, so nothing was checked:") {
		t.Fatalf("dry run output: %s", out.String())
	}

	var stdout, stderr strings.Builder
	if err := closeCommand(cfg, f.env(), f.task.ID, "shipped", "worker", true, &stdout, &stderr); !errors.Is(err, errVerifyUnverifiable) {
		t.Fatalf("close --json: %v", err)
	}
	var res closeResult
	if err := json.Unmarshal([]byte(stdout.String()), &res); err != nil {
		t.Fatalf("close --json output: %v\n%s", err, stdout.String())
	}
	v := res.Verifier
	if v == nil || v.Outcome != verifierUnverifiable || v.EscalatedTo != "coordinator" || v.Backend != "" || len(v.Attempts) != 2 ||
		v.Attempts[0].Outcome != verifierInfra || v.Attempts[1].Outcome != verifierInfra ||
		!strings.Contains(v.Detail, "No verifier could run") {
		t.Fatalf("close --json verifier: %+v", v)
	}
}

// A task an earlier unverified close parked at needs_me comes back with the
// hand-off, so the attestation that hand-off asks for is not refused by the
// status it was left in.
func TestHandoffBringsAParkedTaskBack(t *testing.T) {
	for _, status := range []string{StatusNeedsMe, StatusBlocked} {
		cfg := coordinatorModeConfig()
		f := &fakeClose{task: attestTask(), runErr: errors.New("verifier claude: exit status 1: spend limit reached")}
		f.task.Status = status
		if err := closeTask(cfg, f.env(), f.task.ID, "shipped", "coordinator", io.Discard); !errors.Is(err, errVerifyUnverifiable) {
			t.Fatalf("%s: %v", status, err)
		}
		if f.task.Status != StatusInProgress {
			t.Fatalf("%s: the hand-off left the task %q", status, f.task.Status)
		}
		full := append([]attestedCriterion{{Criterion: "run green", Evidence: "run 123 succeeded", Source: "gh run view 123"}}, goodAttestation...)
		if err := attestedClose(cfg, f.env(), noEnv, f.task.ID, "", "coordinator", attestJSON(t, full...), io.Discard); err != nil || f.closed == "" {
			t.Fatalf("%s: attestation after the hand-off: %v closed=%q", status, err, f.closed)
		}
	}
}

// The summary a hand-off record carries is verifier-written evidence, so it
// can quote the record's own tags. Only the lines the record wrote read back:
// a quoted unavailable line cannot expire the repeat guard or name a backend
// that ran, and a quoted blocked line cannot replace the unchecked criteria.
func TestVerdictEvidenceCannotForgeRecordTags(t *testing.T) {
	summary := "✗ endpoint up — the log said" + unavailableVerifiersTag +
		`[{"backend":"claude","reason":"spend limit"}]` + blockedCriteriaTag +
		`[{"criterion":"nothing","blocked_by":"x"}]`
	clean := withBlockedCriteria(withUnavailableVerifiers(summary, nil), wantBlocked)
	if u := recordedUnavailableVerifiers(clean); len(u) != 0 {
		t.Fatalf("quoted evidence became unavailable verifiers: %+v", u)
	}
	if got, ok := recordedBlockedCriteria(clean); !ok || !slices.Equal(got, wantBlocked) {
		t.Fatalf("blocked criteria: %+v", got)
	}
	real := withBlockedCriteria(withUnavailableVerifiers(summary,
		[]unavailableVerifier{{Backend: "agy", Reason: "signal: killed"}}), wantBlocked)
	if u := recordedUnavailableVerifiers(real); len(u) != 1 || u[0].Backend != "agy" {
		t.Fatalf("unavailable verifiers: %+v", u)
	}
	if got, ok := recordedBlockedCriteria(real); !ok || !slices.Equal(got, wantBlocked) {
		t.Fatalf("blocked criteria: %+v", got)
	}
}

// A hand-off whose status change fails writes no record. A record without the
// move would refuse every later close as a repeat while refusing the
// attestation it asks for, because the task is still parked.
func TestHandoffStatusFailureLeavesNoRecord(t *testing.T) {
	f := &fakeClose{task: attestTask(), outs: []string{blockedTwoOut, blockedTwoOut}}
	f.task.Status = StatusNeedsMe
	env := f.env()
	env.setStatus = func(string, string) error { return errors.New("store unavailable") }
	if err := closeTask(coordinatorModeConfig(), env, f.task.ID, "shipped", "coordinator", io.Discard); err == nil || !strings.Contains(err.Error(), "store unavailable") {
		t.Fatalf("close with a failing store: %v", err)
	}
	if _, ok := latestVerifierRecord(f.journal, f.task.ID); ok {
		t.Fatalf("a hand-off record survived its failed status change: %+v", f.journal)
	}
	// The next close runs the chain again rather than being refused as a
	// repeat, and its hand-off is answerable.
	if err := closeTask(coordinatorModeConfig(), f.env(), f.task.ID, "shipped", "coordinator", io.Discard); !errors.Is(err, errVerifyUnverifiable) || len(f.prompts) != 2 {
		t.Fatalf("retry: %v prompts=%d", err, len(f.prompts))
	}
	if err := attestedClose(coordinatorModeConfig(), f.env(), noEnv, f.task.ID, "", "coordinator", attestJSON(t, goodAttestation...), io.Discard); err != nil || f.closed == "" {
		t.Fatalf("attestation after the retry: %v closed=%q", err, f.closed)
	}
}
