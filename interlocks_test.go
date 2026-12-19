package main

import (
	"errors"
	"io"
	"testing"
	"time"
)

// Gate 1: the close verifier always runs for a non-operator close.
func TestAutomatedGateCloseRunsVerifier(t *testing.T) {
	f := &fakeClose{task: noPRTask(), outs: []string{failOut}}
	err := closeTask(defaultConfig(), f.env(), "backend-ab12", "audited", "worker", io.Discard)
	if !errors.Is(err, errVerifyFailed) || f.closed != "" || len(f.prompts) != 1 {
		t.Fatalf("automated close: err=%v closed=%q prompts=%d, want verifier failure before close", err, f.closed, len(f.prompts))
	}
	if hasNote(f.notes, "VERIFY: skipped") {
		t.Fatalf("automated close recorded a verifier skip: %q", f.notes)
	}
}

// Gate 2: review:required always starts its automated review.
func TestAutomatedGateReviewRequiredStartsAutoReview(t *testing.T) {
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	run := func(t *testing.T, cfg Config, labels []string) (calls int, events []Event) {
		t.Helper()
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		impl := Task{ID: "task-auto", Title: "Add parser", Status: StatusInProgress, Labels: labels}
		env := reviewLoopTriggerEnv{
			resolveHead: func(Thread) (string, bool) { return testHeadSHA1, true },
			autoRequest: func(Task, string, string) (ReviewRequestResult, error) {
				calls++
				return ReviewRequestResult{Message: "requested"}, nil
			},
			event: func(e Event) error { events = append(events, e); return nil },
		}
		checkReviewLoopsPass(cfg, env, []Thread{{Task: impl, Agent: &Agent{Name: "task-auto", Status: "idle"}}}, now)
		return calls, events
	}
	t.Run("default", func(t *testing.T) {
		if calls, _ := run(t, defaultConfig(), []string{reviewRequiredLabel}); calls != 1 {
			t.Fatalf("default review:required: auto review calls=%d, want 1", calls)
		}
	})
	t.Run("gate:strict label", func(t *testing.T) {
		if calls, _ := run(t, defaultConfig(), []string{reviewRequiredLabel, "gate:strict"}); calls != 1 {
			t.Fatalf("gate:strict review:required: auto review calls=%d, want 1", calls)
		}
	})
}

// A routine needs_me question is answerable by the coordinator whatever
// dial-era labels the task still carries.
func TestAutomatedGateNeedsMeGate(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	b := Task{ID: "b-q", Status: StatusNeedsMe, Notes: structuredQuestion(5, true, false), Labels: []string{"autonomy:1", "gate:strict", "supervised"}}
	if g, reason, detail := evaluateNeedsMeGate(b); g == nil {
		t.Fatalf("routine question with dial-era labels: refused %s %s", reason, detail)
	}
}

// A worker close on the real PostgreSQL store runs the verifier in the one
// automated model, for a plain task and a legacy strict-labelled one alike.
func TestAutomatedGateWorkerCloseRunsVerifier(t *testing.T) {
	env := newStorePGTestEnv(t)
	verifyCalls := 0
	workerClose := func(id string) error {
		cenv := liveCloseEnv(env.cfg)
		cenv.verify = func(string, string) (string, error) { verifyCalls++; return failOut, nil }
		return closeTask(env.cfg, cenv, id, "worker close", "worker", io.Discard)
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
	if err := (Tasks{}).SetLabel(strictTask, "gate:strict", true); err != nil {
		t.Fatal(err)
	}
	if err := workerClose(strictTask); !errors.Is(err, errVerifyFailed) || verifyCalls != 2 {
		t.Fatalf("legacy strict worker close err = %v, verifier calls %d; want errVerifyFailed after 2 calls", err, verifyCalls)
	}
	if got := env.sql(t, "SELECT status FROM qm_core.tasks WHERE id = '"+strictTask+"';"); got == "closed" {
		t.Fatal("legacy strict task closed without a verifier pass")
	}
}
