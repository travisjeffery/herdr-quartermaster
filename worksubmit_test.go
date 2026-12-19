package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
)

func setupWorkWriteTestState(t *testing.T) string {
	t.Helper()
	clearWorkTestEnv(t)
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	return dir
}

func deskWorkCaller() WorkCaller {
	return WorkCaller{
		PrincipalID: "local:desk",
		ActorKind:   qmpKindDesk,
		ActorName:   qmpKindDesk,
	}
}

func execWorkCaller() WorkCaller {
	return WorkCaller{
		PrincipalID: "local:coordinator:exec",
		ActorKind:   qmpKindCoordinator,
		ActorName:   coordinatorExecActor,
	}
}

func workerWorkCaller(task string) WorkCaller {
	return WorkCaller{
		PrincipalID: "worker:" + task,
		ActorKind:   qmpKindWorker,
		ActorName:   qmpKindWorker,
		TaskScope:   task,
	}
}

func assertQMPCode(t *testing.T, err error, wantCode qmpCode, wantHTTP, wantExit int) *qmpError {
	t.Helper()
	if err == nil {
		t.Fatalf("got nil error, want qmpError(%s)", wantCode)
	}
	qe, ok := asQMPError(err)
	if !ok {
		t.Fatalf("got non-qmp error %T (%v), want qmpError(%s)", err, err, wantCode)
	}
	if qe.Code != wantCode {
		t.Fatalf("qmp code = %q (msg=%q details=%#v), want %q", qe.Code, qe.Message, qe.Details, wantCode)
	}
	if wantHTTP > 0 && qe.HTTPStatus() != wantHTTP {
		t.Fatalf("HTTP status = %d, want %d", qe.HTTPStatus(), wantHTTP)
	}
	if wantExit > 0 && qe.ExitCode() != wantExit {
		t.Fatalf("exit code = %d, want %d", qe.ExitCode(), wantExit)
	}
	return qe
}

// ---------------------------------------------------------------------------
// Strict closed JSON request decoding & admission tests

func TestWorkSubmitDecodeStrictRejections(t *testing.T) {
	validGoal := `{"v":1,"op":"run.submit","idempotency_key":"k-goal-1","payload":{"kind":"goal","bead":"work-0142","goal":"Summarize open blockers."}}`
	req, err := DecodeWorkSubmitRequestJSON([]byte(validGoal))
	if err != nil {
		t.Fatalf("DecodeWorkSubmitRequestJSON(validGoal): %v", err)
	}
	if req.Kind != WorkRunKindGoal || req.Task != "work-0142" || req.IdempotencyKey != "k-goal-1" {
		t.Fatalf("decoded goal = %+v", req)
	}

	validStatus := `{"v":1,"op":"run.submit","idempotency_key":"k-status-1","correlation_tag":"req-0193d4f0a2b1","payload":{"kind":"verb","verb":"STATUS","target":"work-0142","why":"check state"}}`
	req, err = DecodeWorkSubmitRequestJSON([]byte(validStatus))
	if err != nil {
		t.Fatalf("DecodeWorkSubmitRequestJSON(validStatus): %v", err)
	}
	if req.Kind != WorkRunKindVerb || req.Verb != JobVerbStatus || req.Target != "work-0142" || req.CorrelationTag != "req-0193d4f0a2b1" {
		t.Fatalf("decoded status = %+v", req)
	}

	cases := []struct {
		name       string
		raw        string
		wantCode   qmpCode
		wantReason string
		wantRedir  string
	}{
		{
			name:     "missing version",
			raw:      `{"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode: qmpInvalidRequest,
		},
		{
			name:     "unsupported version",
			raw:      `{"v":2,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode: qmpUnsupportedVersion,
		},
		{
			name:     "float version",
			raw:      `{"v":1.5,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode: qmpInvalidRequest,
		},
		{
			name:     "string version",
			raw:      `{"v":"1","op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode: qmpInvalidRequest,
		},
		{
			name:     "wrong op",
			raw:      `{"v":1,"op":"run.cancel","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode: qmpInvalidRequest,
		},
		{
			name:       "extra top-level field",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","extra":true,"payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "unknown_field",
		},
		{
			name:       "extra payload field",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi","extra":1}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "unknown_field",
		},
		{
			name:       "case-variant field rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","Goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "unknown_field",
		},
		{
			name:       "duplicate top-level JSON key",
			raw:        `{"v":1,"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "duplicate_key",
		},
		{
			name:       "duplicate idempotency_key JSON key",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","idempotency_key":"k2","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "duplicate_key",
		},
		{
			name:       "duplicate payload JSON key",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"verb","verb":"STATUS","verb":"CLOSE","target":"work-0142"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "duplicate_key",
		},
		{
			name:       "top-level actor field rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","actor":{"kind":"operator"},"payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "actor_is_channel_derived",
		},
		{
			name:       "top-level by field rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","by":"human","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "actor_is_channel_derived",
		},
		{
			name:       "payload actor field rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi","actor":"operator"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "actor_is_channel_derived",
		},
		{
			name:       "payload by field rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"verb","verb":"STATUS","target":"work-0142","by":"operator"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "actor_is_channel_derived",
		},
		{
			name:       "privilege field on_behalf_of rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","on_behalf_of":"operator","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "actor_is_channel_derived",
		},
		{
			name:       "privilege field class_override rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","class_override":0,"payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "forbidden_privilege_field",
		},
		{
			name:       "privilege field scope rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","scope":"all","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "forbidden_privilege_field",
		},
		{
			name:       "privilege field nonce rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","nonce":"n1","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "forbidden_privilege_field",
		},
		{
			name:       "privilege field model rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","model":"fast","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "forbidden_privilege_field",
		},
		{
			name:       "privilege field profile rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","profile":"operator","payload":{"kind":"goal","goal":"hi"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "forbidden_privilege_field",
		},
		{
			name:       "verb ANSWER rejected with decision.answer redirect",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"verb","verb":"ANSWER","target":"work-0142","choice":1}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "answer_forbidden",
			wantRedir:  "decision.answer",
		},
		{
			name:       "verb lowercase answer rejected with decision.answer redirect",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"verb","verb":"answer","target":"work-0142"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "answer_forbidden",
			wantRedir:  "decision.answer",
		},
		{
			name:       "verb EXEC rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"verb","verb":"EXEC","target":"work-0142"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "arbitrary_argv_forbidden",
		},
		{
			name:       "argv field rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"verb","verb":"EXEC","argv":["gh","pr","merge","88"]}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "arbitrary_argv_forbidden",
		},
		{
			name:       "shell field rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi","shell":"bash"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "arbitrary_argv_forbidden",
		},
		{
			name:     "trailing JSON tokens rejected",
			raw:      validGoal + ` {"extra":1}`,
			wantCode: qmpInvalidRequest,
		},
		{
			name:     "invalid UTF-8 rejected",
			raw:      string([]byte{'{', '"', 'v', '"', ':', '1', ',', 0xff, '}'}),
			wantCode: qmpInvalidRequest,
		},
		{
			name:     "NUL byte rejected",
			raw:      "{\"v\":1,\"op\":\"run.submit\",\"idempotency_key\":\"k1\",\"payload\":{\"kind\":\"goal\",\"goal\":\"a\x00b\"}}",
			wantCode: qmpInvalidRequest,
		},
		{
			name:       "oversized payload rejected",
			raw:        `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"` + strings.Repeat("a", 70000) + `"}}`,
			wantCode:   qmpInvalidRequest,
			wantReason: "payload_too_large",
		},
		{
			name:       "deep nesting rejected",
			raw:        strings.Repeat(`{"a":`, 20) + `1` + strings.Repeat(`}`, 20),
			wantCode:   qmpInvalidRequest,
			wantReason: "nesting_too_deep",
		},
		{
			name:     "cross-kind verb field inside goal rejected",
			raw:      `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi","verb":"STATUS"}}`,
			wantCode: qmpInvalidRequest,
		},
		{
			name:     "cross-kind goal field inside verb rejected",
			raw:      `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"verb","verb":"STATUS","target":"work-0142","goal":"hi"}}`,
			wantCode: qmpInvalidRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeWorkSubmitRequestJSON([]byte(tc.raw))
			qe := assertQMPCode(t, err, tc.wantCode, http.StatusBadRequest, qmpExitInvalid)
			if tc.wantReason != "" && qe.Details["reason"] != tc.wantReason {
				t.Fatalf("details = %#v, want reason=%q", qe.Details, tc.wantReason)
			}
			if tc.wantRedir != "" && qe.Details["redirect_operation"] != tc.wantRedir {
				t.Fatalf("details = %#v, want redirect_operation=%q", qe.Details, tc.wantRedir)
			}
		})
	}
}

func TestWorkSubmitAdmissionVerbPolicyAndInertOnRefusal(t *testing.T) {
	dir := setupWorkWriteTestState(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	opts := WorkWriteOptions{
		Caller: deskWorkCaller(),
		Now:    func() time.Time { return now },
	}

	// Refuse CLOSE, MERGE, DISPATCH, HOLD, RESUME, STOP with 503 / exit 15 unsupported_authority.
	for _, tc := range []struct {
		verb          string
		wantAuthority string
		wantGate      string
		wantHTTP      int
		wantExit      int
		wantCode      qmpCode
		wantRedirect  string
	}{
		{JobVerbClose, "authoritative_v2", "D1", http.StatusServiceUnavailable, qmpExitUnavailable, qmpUnsupportedAuthority, ""},
		{JobVerbMerge, "authoritative_v2", "conditional_sink_admission", http.StatusServiceUnavailable, qmpExitUnavailable, qmpUnsupportedAuthority, ""},
		{JobVerbDispatch, "authoritative_v2", "conditional_sink_admission", http.StatusServiceUnavailable, qmpExitUnavailable, qmpUnsupportedAuthority, ""},
		{JobVerbHold, "", "management_verb_policy", http.StatusServiceUnavailable, qmpExitUnavailable, qmpUnsupportedAuthority, ""},
		{JobVerbResume, "", "management_verb_policy", http.StatusServiceUnavailable, qmpExitUnavailable, qmpUnsupportedAuthority, ""},
		{JobVerbStop, "", "management_verb_policy", http.StatusServiceUnavailable, qmpExitUnavailable, qmpUnsupportedAuthority, ""},
		{JobVerbAnswer, "", "", http.StatusBadRequest, qmpExitInvalid, qmpInvalidRequest, "decision.answer"},
		{"EXEC", "", "", http.StatusBadRequest, qmpExitInvalid, qmpInvalidRequest, ""},
		{"UNKNOWN", "", "", http.StatusBadRequest, qmpExitInvalid, qmpInvalidRequest, ""},
	} {
		t.Run("verb_"+tc.verb, func(t *testing.T) {
			_, err := SubmitWorkRun(WorkSubmitRequest{
				V:              qmpVersion,
				Op:             WorkOpRunSubmit,
				IdempotencyKey: "k-" + strings.ToLower(tc.verb),
				Kind:           WorkRunKindVerb,
				Verb:           tc.verb,
				Target:         "work-0142",
				Why:            "reason",
			}, opts)
			qe := assertQMPCode(t, err, tc.wantCode, tc.wantHTTP, tc.wantExit)
			if tc.wantAuthority != "" && qe.Details["required_authority"] != tc.wantAuthority {
				t.Fatalf("details = %#v, want required_authority=%q", qe.Details, tc.wantAuthority)
			}
			if tc.wantGate != "" && qe.Details["required_gate"] != tc.wantGate {
				t.Fatalf("details = %#v, want required_gate=%q", qe.Details, tc.wantGate)
			}
			if tc.wantRedirect != "" && qe.Details["redirect_operation"] != tc.wantRedirect {
				t.Fatalf("details = %#v, want redirect_operation=%q", qe.Details, tc.wantRedirect)
			}
		})
	}

	// Fleet STATUS (empty target) and invalid multi/bad targets are refused with exit 10.
	for _, badTarget := range []string{"", "   ", "work-1,work-2", "../escape", "http://example.com/pull/1", "work-1; id"} {
		_, err := SubmitWorkRun(WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "k-bad-target",
			Kind:           WorkRunKindVerb,
			Verb:           JobVerbStatus,
			Target:         badTarget,
		}, opts)
		assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
	}

	// Missing idempotency_key is refused on admitted kinds (goal and STATUS).
	_, err := SubmitWorkRun(WorkSubmitRequest{
		V:    qmpVersion,
		Op:   WorkOpRunSubmit,
		Kind: WorkRunKindGoal,
		Goal: "Check release blockers.",
	}, opts)
	assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)

	_, err = SubmitWorkRun(WorkSubmitRequest{
		V:      qmpVersion,
		Op:     WorkOpRunSubmit,
		Kind:   WorkRunKindVerb,
		Verb:   JobVerbStatus,
		Target: "work-0142",
	}, opts)
	assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)

	// Refused submissions must leave state dir completely empty (zero files/dirs created).
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		t.Fatalf("ReadDir(state): %v", rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("refused submissions mutated state dir: %v", entries)
	}
}

// ---------------------------------------------------------------------------
// Scoped idempotency: concurrency, cross-principal, case-variants, lost reply,
// and revocation on replay

func TestWorkSubmitConcurrentIdenticalAndConflicting(t *testing.T) {
	t.Run("goal_identical_race", func(t *testing.T) {
		setupWorkWriteTestState(t)
		base := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)

		const n = 16
		type outcome struct {
			idx int
			env WorkAdmissionEnvelope
			err error
		}
		var wg sync.WaitGroup
		ch := make(chan outcome, n)
		start := make(chan struct{})

		for i := range n {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				ts := base.Add(time.Duration(idx) * time.Second)
				env, err := SubmitWorkRun(WorkSubmitRequest{
					V:              qmpVersion,
					Op:             WorkOpRunSubmit,
					IdempotencyKey: "race-goal-1",
					CorrelationTag: "req-tag-" + string(rune('a'+idx)),
					Kind:           WorkRunKindGoal,
					Task:           "work-0142",
					Goal:           "Verify checks and summarize open blockers.",
				}, WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return ts },
				})
				ch <- outcome{idx: idx, env: env, err: err}
			}(i)
		}
		close(start)
		wg.Wait()
		close(ch)

		var freshCount, dedupCount int
		var wantRunID string
		var wantAccepted time.Time
		for o := range ch {
			if o.err != nil {
				t.Fatalf("goroutine %d failed: %v", o.idx, o.err)
			}
			env := o.env
			if env.V != qmpVersion || env.Kind != WorkEnvelopeKindAdmission || env.Op != WorkOpRunSubmit || env.AuthorityGrade != WorkAuthorityLocalStore {
				t.Fatalf("goroutine %d unexpected envelope: %+v", o.idx, env)
			}
			if env.Admission.Status != WorkAdmissionStatusAccepted || env.Admission.RunKind != WorkRunKindGoal || env.Admission.IdempotencyKey != "race-goal-1" {
				t.Fatalf("goroutine %d unexpected admission: %+v", o.idx, env.Admission)
			}
			if wantRunID == "" {
				wantRunID = env.Admission.RunID
				wantAccepted = env.Admission.AcceptedAt
			}
			if env.Admission.RunID != wantRunID {
				t.Fatalf("goroutine %d run_id = %q, want %q", o.idx, env.Admission.RunID, wantRunID)
			}
			if !env.Admission.AcceptedAt.Equal(wantAccepted) {
				t.Fatalf("goroutine %d accepted_at = %v, want immutable %v", o.idx, env.Admission.AcceptedAt, wantAccepted)
			}
			if env.Admission.Deduped {
				dedupCount++
			} else {
				freshCount++
			}
		}
		if freshCount != 1 || dedupCount != n-1 {
			t.Fatalf("fresh=%d deduped=%d, want 1 and %d", freshCount, dedupCount, n-1)
		}
		list, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{Now: base.Add(time.Minute)})
		if err != nil || len(list.Runs) != 1 || list.Runs[0].RunID != wantRunID {
			t.Fatalf("ListRuns = (%d, %v), want exactly 1 run %q", len(list.Runs), err, wantRunID)
		}
		// Exactly one run.created event in sequenced event log.
		page, err := pollEventLog(EventPollRequest{Filter: EventFilter{Kinds: []string{qmpEventRunCreated}}, Limit: 50})
		if err != nil {
			t.Fatalf("pollEventLog: %v", err)
		}
		if len(page.Events) != 1 {
			t.Fatalf("run.created events = %d, want 1", len(page.Events))
		}
	})

	t.Run("verb_status_identical_race", func(t *testing.T) {
		setupWorkWriteTestState(t)
		base := time.Date(2026, 12, 6, 11, 5, 0, 0, time.UTC)

		const n = 16
		type outcome struct {
			idx int
			env WorkAdmissionEnvelope
			err error
		}
		var wg sync.WaitGroup
		ch := make(chan outcome, n)
		start := make(chan struct{})

		for i := range n {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				ts := base.Add(time.Duration(idx) * time.Second)
				env, err := SubmitWorkRun(WorkSubmitRequest{
					V:              qmpVersion,
					Op:             WorkOpRunSubmit,
					IdempotencyKey: "race-status-1",
					Kind:           WorkRunKindVerb,
					Verb:           JobVerbStatus,
					Target:         "work-0142",
					Why:            "status snapshot",
				}, WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return ts },
				})
				ch <- outcome{idx: idx, env: env, err: err}
			}(i)
		}
		close(start)
		wg.Wait()
		close(ch)

		var freshCount, dedupCount int
		var wantRunID string
		var wantAccepted time.Time
		for o := range ch {
			if o.err != nil {
				t.Fatalf("goroutine %d failed: %v", o.idx, o.err)
			}
			env := o.env
			if env.Admission.RunKind != WorkRunKindVerb || env.Admission.Verb != JobVerbStatus || !strings.HasPrefix(env.Admission.RunID, "run-v-") {
				t.Fatalf("goroutine %d unexpected admission: %+v", o.idx, env.Admission)
			}
			if wantRunID == "" {
				wantRunID = env.Admission.RunID
				wantAccepted = env.Admission.AcceptedAt
			}
			if env.Admission.RunID != wantRunID || !env.Admission.AcceptedAt.Equal(wantAccepted) {
				t.Fatalf("goroutine %d mismatch: got (%q, %v), want (%q, %v)", o.idx, env.Admission.RunID, env.Admission.AcceptedAt, wantRunID, wantAccepted)
			}
			if env.Admission.Deduped {
				dedupCount++
			} else {
				freshCount++
			}
		}
		if freshCount != 1 || dedupCount != n-1 {
			t.Fatalf("fresh=%d deduped=%d, want 1 and %d", freshCount, dedupCount, n-1)
		}
		list, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{Now: base.Add(time.Minute)})
		if err != nil || len(list.Runs) != 1 || list.Runs[0].RunID != wantRunID {
			t.Fatalf("ListRuns = (%d, %v), want 1 run %q", len(list.Runs), err, wantRunID)
		}
		page, err := pollEventLog(EventPollRequest{Filter: EventFilter{Kinds: []string{qmpEventRunCreated}}, Limit: 50})
		if err != nil || len(page.Events) != 1 {
			t.Fatalf("run.created events = (%d, %v), want 1", len(page.Events), err)
		}
	})

	t.Run("conflicting_race_zero_id_leak", func(t *testing.T) {
		setupWorkWriteTestState(t)
		base := time.Date(2026, 12, 6, 11, 10, 0, 0, time.UTC)

		const n = 16
		type outcome struct {
			idx int
			env WorkAdmissionEnvelope
			err error
		}
		var wg sync.WaitGroup
		ch := make(chan outcome, n)
		start := make(chan struct{})

		for i := range n {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				task := "work-0142"
				if idx%2 == 1 {
					task = "work-0143"
				}
				env, err := SubmitWorkRun(WorkSubmitRequest{
					V:              qmpVersion,
					Op:             WorkOpRunSubmit,
					IdempotencyKey: "race-conflict-1",
					Kind:           WorkRunKindGoal,
					Task:           task,
					Goal:           "Check status for " + task,
				}, WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return base.Add(time.Duration(idx) * time.Second) },
				})
				ch <- outcome{idx: idx, env: env, err: err}
			}(i)
		}
		close(start)
		wg.Wait()
		close(ch)

		var okCount, conflictCount int
		var winnerID string
		for o := range ch {
			if o.err == nil {
				okCount++
				if winnerID == "" {
					winnerID = o.env.Admission.RunID
				} else if o.env.Admission.RunID != winnerID {
					t.Fatalf("conflicting race produced two run IDs: %q and %q", winnerID, o.env.Admission.RunID)
				}
			} else {
				conflictCount++
				qe := assertQMPCode(t, o.err, qmpKeyConflict, http.StatusConflict, qmpExitConflict)
				if qe.Details["op"] != WorkOpRunSubmit || qe.Details["key"] != "race-conflict-1" {
					t.Fatalf("unexpected conflict details: %#v", qe.Details)
				}
				// Must NEVER leak run_id / id in conflict details or message.
				if _, hasID := qe.Details["id"]; hasID {
					t.Fatalf("key_conflict leaked id in details: %#v", qe.Details)
				}
				if _, hasRunID := qe.Details["run_id"]; hasRunID {
					t.Fatalf("key_conflict leaked run_id in details: %#v", qe.Details)
				}
				if strings.Contains(qe.Message, "dlg-") || strings.Contains(qe.Message, "run-g-") {
					t.Fatalf("key_conflict leaked run id in message: %q", qe.Message)
				}
			}
		}
		if okCount != n/2 || conflictCount != n/2 {
			t.Fatalf("ok=%d conflict=%d, want %d and %d", okCount, conflictCount, n/2, n/2)
		}
	})
}

func TestWorkSubmitCrossPrincipalAndFamilyIsolation(t *testing.T) {
	setupWorkWriteTestState(t)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	literalKey := "shared-literal-key"

	// 1. Three distinct principals submit the SAME literal key for goal runs.
	gDesk, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: literalKey,
		Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Desk goal",
	}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("desk goal: %v", err)
	}
	gExec, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: literalKey,
		Kind: WorkRunKindGoal, Task: "work-0143", Goal: "Exec goal",
	}, WorkWriteOptions{Caller: execWorkCaller(), Now: func() time.Time { return now.Add(time.Second) }})
	if err != nil {
		t.Fatalf("exec goal: %v", err)
	}
	gWorker, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: literalKey,
		Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Worker own-task goal",
	}, WorkWriteOptions{Caller: workerWorkCaller("work-0142"), Now: func() time.Time { return now.Add(2 * time.Second) }})
	if err != nil {
		t.Fatalf("worker goal: %v", err)
	}

	if gDesk.Admission.RunID == gExec.Admission.RunID || gDesk.Admission.RunID == gWorker.Admission.RunID || gExec.Admission.RunID == gWorker.Admission.RunID {
		t.Fatalf("cross-principal goals collided: desk=%s exec=%s worker=%s",
			gDesk.Admission.RunID, gExec.Admission.RunID, gWorker.Admission.RunID)
	}
	if gDesk.Admission.Deduped || gExec.Admission.Deduped || gWorker.Admission.Deduped {
		t.Fatalf("cross-principal fresh admissions must not report deduped")
	}

	// 2. Same principal submitting the SAME literal key in a DIFFERENT family (submit.verb vs submit.goal) is independent.
	vDesk, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: literalKey,
		Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "work-0142",
	}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now.Add(3 * time.Second) }})
	if err != nil {
		t.Fatalf("desk verb same literal key as goal: %v", err)
	}

	// 3. Different principals submitting IDENTICAL STATUS verb + target + literal key STILL produce distinct run-v-* IDs!
	vExec, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: literalKey,
		Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "work-0142",
	}, WorkWriteOptions{Caller: execWorkCaller(), Now: func() time.Time { return now.Add(4 * time.Second) }})
	if err != nil {
		t.Fatalf("exec verb same literal key & target: %v", err)
	}
	if vDesk.Admission.RunID == vExec.Admission.RunID {
		t.Fatalf("cross-principal STATUS verbs collided on same run_id %q", vDesk.Admission.RunID)
	}

	// 4. Same principal reusing literalKey in submit.verb with a DIFFERENT target conflicts with zero foreign ID leak.
	_, err = SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: literalKey,
		Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "work-0143",
	}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now.Add(5 * time.Second) }})
	qe := assertQMPCode(t, err, qmpKeyConflict, http.StatusConflict, qmpExitConflict)
	rawErr, _ := qe.MarshalEnvelope()
	for _, forbidden := range []string{vDesk.Admission.RunID, vExec.Admission.RunID, gDesk.Admission.RunID, gExec.Admission.RunID, gWorker.Admission.RunID} {
		if strings.Contains(string(rawErr), forbidden) {
			t.Fatalf("conflict error leaked run id %q: %s", forbidden, string(rawErr))
		}
	}

	// 5. Same principal reusing literalKey in run.cancel is independent from submit.goal and submit.verb.
	cDesk, err := CancelWorkRun(WorkCancelRequest{
		V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: literalKey,
		TargetKind: WorkCancelTargetRun, TargetID: gDesk.Admission.RunID, Reason: "no longer needed",
	}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now.Add(6 * time.Second) }})
	if err != nil {
		t.Fatalf("desk cancel same literal key: %v", err)
	}
	if cDesk.Admission.Status != WorkAdmissionStatusCanceled || cDesk.Admission.Deduped {
		t.Fatalf("unexpected cancel admission: %+v", cDesk.Admission)
	}
}

func TestWorkSubmitCaseVariantKeysDistinctOnDisk(t *testing.T) {
	dir := setupWorkWriteTestState(t)
	now := time.Date(2026, 12, 6, 12, 15, 0, 0, time.UTC)
	opts := WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now }}

	keys := []string{"Deploy-1", "deploy-1", "DEPLOY-1"}
	seenGoalIDs := map[string]bool{}
	seenVerbIDs := map[string]bool{}

	for _, k := range keys {
		g, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: k,
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Same goal across case-variant keys",
		}, opts)
		if err != nil {
			t.Fatalf("goal(%q): %v", k, err)
		}
		if g.Admission.Deduped {
			t.Fatalf("goal(%q) unexpectedly deduped", k)
		}
		if seenGoalIDs[g.Admission.RunID] {
			t.Fatalf("case-variant goal key %q collided on run_id %q", k, g.Admission.RunID)
		}
		seenGoalIDs[g.Admission.RunID] = true

		v, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: k,
			Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "work-0142",
		}, opts)
		if err != nil {
			t.Fatalf("verb(%q): %v", k, err)
		}
		if v.Admission.Deduped {
			t.Fatalf("verb(%q) unexpectedly deduped", k)
		}
		if seenVerbIDs[v.Admission.RunID] {
			t.Fatalf("case-variant verb key %q collided on run_id %q", k, v.Admission.RunID)
		}
		seenVerbIDs[v.Admission.RunID] = true
	}

	// Verify 6 distinct hashed JSON key files exist under <state>/keys/work/.
	entries, err := os.ReadDir(filepath.Join(dir, "keys", "work"))
	if err != nil {
		t.Fatalf("ReadDir(keys/work): %v", err)
	}
	var jsonFiles []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			jsonFiles = append(jsonFiles, e.Name())
		}
	}
	if len(jsonFiles) != 6 {
		t.Fatalf("expected 6 distinct hashed key files on disk, got %d: %v", len(jsonFiles), jsonFiles)
	}
	for _, name := range jsonFiles {
		if strings.Contains(strings.ToLower(name), "deploy") {
			t.Fatalf("key filename %q is not hashed", name)
		}
	}
}

func TestWorkSubmitLostReplyAtEveryPersistenceBoundary(t *testing.T) {
	injectedCrash := errors.New("simulated crash")

	for _, kind := range []string{WorkRunKindGoal, WorkRunKindVerb} {
		for _, boundary := range []string{"after_key_pending", "after_native_events", "after_native_write", "after_done_and_state_change"} {
			t.Run(kind+"_"+boundary, func(t *testing.T) {
				setupWorkWriteTestState(t)
				t0 := time.Date(2026, 12, 6, 13, 0, 0, 0, time.UTC)
				tRetry := t0.Add(7 * time.Minute)
				tSecondRetry := t0.Add(15 * time.Minute)

				req := WorkSubmitRequest{
					V:              qmpVersion,
					Op:             WorkOpRunSubmit,
					IdempotencyKey: "lost-reply-" + kind + "-" + boundary,
					CorrelationTag: "req-attempt-1",
					Kind:           kind,
					Task:           "work-0142",
					Goal:           "Check status and draft summary.",
				}
				if kind == WorkRunKindVerb {
					req.Task = ""
					req.Goal = ""
					req.Verb = JobVerbStatus
					req.Target = "work-0142"
					req.Why = "boundary check"
				}

				opts1 := WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return t0 },
				}
				switch boundary {
				case "after_key_pending":
					opts1.OnAfterKeyPending = func() error { return injectedCrash }
				case "after_native_events":
					opts1.OnAfterNativeEvents = func() error { return injectedCrash }
				case "after_native_write":
					opts1.OnAfterNativeWrite = func() error { return injectedCrash }
				}

				firstEnv, firstErr := SubmitWorkRun(req, opts1)
				if boundary != "after_done_and_state_change" {
					if !errors.Is(firstErr, injectedCrash) {
						t.Fatalf("attempt 1 err = %v, want simulated crash", firstErr)
					}
				} else {
					if firstErr != nil {
						t.Fatalf("attempt 1 unexpected err: %v", firstErr)
					}
					// Advance live run state to terminal before replay!
					if kind == WorkRunKindGoal {
						if _, err := TransitionDelegation(firstEnv.Admission.LegacyRef.ID, DelegationRunning, "working", "coordinator", t0.Add(time.Minute)); err != nil {
							t.Fatalf("TransitionDelegation: %v", err)
						}
						if _, err := ReplyDelegation(firstEnv.Admission.LegacyRef.ID, DelegationReply{
							State: DelegationDone, Summary: "Completed", By: "coordinator",
						}, t0.Add(2*time.Minute), nil); err != nil {
							t.Fatalf("ReplyDelegation: %v", err)
						}
					} else {
						spec, _, err := loadJob(firstEnv.Admission.LegacyRef.ID)
						if err != nil {
							t.Fatalf("loadJob: %v", err)
						}
						if err := appendJobEvent(spec, jobEvent{At: t0.Add(time.Minute), Kind: jobEventClaimed, Task: "work-0142", Class: 0, Level: -1}); err != nil {
							t.Fatalf("appendJobEvent claimed: %v", err)
						}
						if err := appendJobEvent(spec, jobEvent{At: t0.Add(2 * time.Minute), Kind: jobEventDone, Task: "work-0142", Class: 0, Level: -1, Summary: "ok"}); err != nil {
							t.Fatalf("appendJobEvent done: %v", err)
						}
					}
				}

				// Retry with a later clock and a different correlation_tag.
				retryReq := req
				retryReq.CorrelationTag = "req-attempt-2"
				retryEnv, err := SubmitWorkRun(retryReq, WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return tRetry },
				})
				if err != nil {
					t.Fatalf("retry 1 failed: %v", err)
				}
				if !retryEnv.Admission.AcceptedAt.Equal(t0) {
					t.Fatalf("retry 1 accepted_at = %v, want immutable original %v", retryEnv.Admission.AcceptedAt, t0)
				}
				if retryEnv.Admission.Status != WorkAdmissionStatusAccepted {
					t.Fatalf("retry 1 status = %q, want accepted (never live state)", retryEnv.Admission.Status)
				}
				if boundary == "after_native_write" || boundary == "after_done_and_state_change" {
					if !retryEnv.Admission.Deduped {
						t.Fatalf("retry 1 after durable publish must report deduped=true")
					}
				}
				if boundary == "after_done_and_state_change" && retryEnv.Admission.RunID != firstEnv.Admission.RunID {
					t.Fatalf("retry run_id = %q, want %q", retryEnv.Admission.RunID, firstEnv.Admission.RunID)
				}

				// Second retry at an even later clock always returns immutable original accepted_at + deduped=true.
				secondEnv, err := SubmitWorkRun(retryReq, WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return tSecondRetry },
				})
				if err != nil {
					t.Fatalf("retry 2 failed: %v", err)
				}
				if !secondEnv.Admission.Deduped || secondEnv.Admission.RunID != retryEnv.Admission.RunID || !secondEnv.Admission.AcceptedAt.Equal(t0) {
					t.Fatalf("retry 2 = %+v, want deduped=true run_id=%q accepted_at=%v", secondEnv.Admission, retryEnv.Admission.RunID, t0)
				}

				// Exactly ONE run exists on disk and exactly ONE run.created event was emitted.
				list, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{Now: tSecondRetry})
				if err != nil || len(list.Runs) != 1 || list.Runs[0].RunID != retryEnv.Admission.RunID {
					t.Fatalf("ListRuns = (%d, %v), want 1 run %q", len(list.Runs), err, retryEnv.Admission.RunID)
				}
				page, err := pollEventLog(EventPollRequest{Filter: EventFilter{Kinds: []string{qmpEventRunCreated}}, Limit: 50})
				if err != nil || len(page.Events) != 1 {
					t.Fatalf("run.created events = (%d, %v), want exactly 1", len(page.Events), err)
				}
			})
		}
	}
}

func TestWorkRevokedCallerDeniedOnReplay(t *testing.T) {
	setupWorkWriteTestState(t)
	t0 := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)

	var revoked atomic.Bool
	authFn := func(caller WorkCaller, op, family string) error {
		if revoked.Load() {
			return qmpErr(qmpNotAuthorized, map[string]any{"reason": "caller_revoked"}, "caller credentials have been revoked")
		}
		return nil
	}

	req := WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "k-revoke-1",
		Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Initial work",
	}
	first, err := SubmitWorkRun(req, WorkWriteOptions{
		Caller:    deskWorkCaller(),
		Now:       func() time.Time { return t0 },
		Authorize: authFn,
	})
	if err != nil {
		t.Fatalf("initial submit: %v", err)
	}

	// Revoke caller via live Authorize callback.
	revoked.Store(true)

	// 1. Identical replay -> 403 / exit 14 not_authorized, zero run_id leak.
	_, err = SubmitWorkRun(req, WorkWriteOptions{
		Caller:    deskWorkCaller(),
		Now:       func() time.Time { return t0.Add(time.Minute) },
		Authorize: authFn,
	})
	qe := assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)
	rawErr, _ := qe.MarshalEnvelope()
	if strings.Contains(string(rawErr), first.Admission.RunID) || strings.Contains(string(rawErr), first.Admission.LegacyRef.ID) {
		t.Fatalf("revoked replay leaked prior run_id: %s", string(rawErr))
	}

	// 2. Conflicting-payload replay by revoked caller -> STILL 403 not_authorized (not 409 key_conflict!).
	conflictReq := req
	conflictReq.Goal = "Altered goal"
	_, err = SubmitWorkRun(conflictReq, WorkWriteOptions{
		Caller:    deskWorkCaller(),
		Now:       func() time.Time { return t0.Add(2 * time.Minute) },
		Authorize: authFn,
	})
	assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)

	// 3. Static Revoked flag on WorkCaller also denies replay.
	revokedCaller := deskWorkCaller()
	revokedCaller.Revoked = true
	_, err = SubmitWorkRun(req, WorkWriteOptions{
		Caller: revokedCaller,
		Now:    func() time.Time { return t0.Add(3 * time.Minute) },
	})
	assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)

	// 4. Expired GrantExpiresAt (equality expires) also denies replay.
	expiringCaller := deskWorkCaller()
	expiringCaller.GrantExpiresAt = t0.Add(5 * time.Minute)
	_, err = SubmitWorkRun(req, WorkWriteOptions{
		Caller: expiringCaller,
		Now:    func() time.Time { return t0.Add(5 * time.Minute) },
	})
	assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)

	// 5. Forbidden roles (verifier, inbox-runner) denied before touching store.
	for _, role := range []string{qmpKindVerifier, qmpKindInboxRunner} {
		rc := deskWorkCaller()
		rc.Role = role
		_, err = SubmitWorkRun(req, WorkWriteOptions{
			Caller: rc,
			Now:    func() time.Time { return t0.Add(6 * time.Minute) },
		})
		assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)
	}

	// 6. Cancel replay by revoked caller is also denied without leaking run_id.
	revoked.Store(false)
	cancelReq := WorkCancelRequest{
		V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "ck-revoke-1",
		TargetKind: WorkCancelTargetRun, TargetID: first.Admission.RunID, Reason: "stop",
	}
	if _, err := CancelWorkRun(cancelReq, WorkWriteOptions{
		Caller: deskWorkCaller(), Now: func() time.Time { return t0.Add(7 * time.Minute) }, Authorize: authFn,
	}); err != nil {
		t.Fatalf("initial cancel: %v", err)
	}
	revoked.Store(true)
	_, err = CancelWorkRun(cancelReq, WorkWriteOptions{
		Caller: deskWorkCaller(), Now: func() time.Time { return t0.Add(8 * time.Minute) }, Authorize: authFn,
	})
	qe = assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)
	rawErr, _ = qe.MarshalEnvelope()
	if strings.Contains(string(rawErr), first.Admission.RunID) {
		t.Fatalf("revoked cancel replay leaked run_id: %s", string(rawErr))
	}
}

func TestWorkWorkerTaskScopeEnforcement(t *testing.T) {
	setupWorkWriteTestState(t)
	now := time.Date(2026, 12, 6, 14, 30, 0, 0, time.UTC)

	wA := workerWorkCaller("work-0142")
	wB := workerWorkCaller("work-0143")

	// Worker A cannot submit goal for foreign task or fleet (empty task).
	for _, task := range []string{"", "work-0143"} {
		_, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "w-foreign-goal",
			Kind: WorkRunKindGoal, Task: task, Goal: "Do work",
		}, WorkWriteOptions{Caller: wA, Now: func() time.Time { return now }})
		assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)
	}

	// Worker A cannot submit STATUS for foreign task or arbitrary PR URL.
	for _, target := range []string{"work-0143", "https://github.com/example/repo/pull/99"} {
		_, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "w-foreign-status",
			Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: target,
		}, WorkWriteOptions{Caller: wA, Now: func() time.Time { return now }})
		assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)
	}

	// Worker A CAN submit and cancel within its own task.
	own, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "w-own-goal",
		Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Own work",
	}, WorkWriteOptions{Caller: wA, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("worker own submit: %v", err)
	}

	// Worker B trying to cancel Worker A's run gets uniform 404 not_found (zero existence oracle).
	_, err = CancelWorkRun(WorkCancelRequest{
		V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "wb-cancel-foreign",
		TargetKind: WorkCancelTargetRun, TargetID: own.Admission.RunID, Reason: "try",
	}, WorkWriteOptions{Caller: wB, Now: func() time.Time { return now.Add(time.Second) }})
	assertQMPCode(t, err, qmpNotFound, http.StatusNotFound, qmpExitNotFound)
}

// ---------------------------------------------------------------------------
// Pre-admission cancel semantics, crash recovery, and race safety

func TestWorkCancelPreAdmissionAndRefusals(t *testing.T) {
	t.Run("queued_goal_and_verb_cancel_with_legacy_alias_and_replay", func(t *testing.T) {
		setupWorkWriteTestState(t)
		t0 := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

		goalAdm, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-g-1",
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Queued goal",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		if err != nil {
			t.Fatalf("submit goal: %v", err)
		}
		verbAdm, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-v-1",
			Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "work-0142",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		if err != nil {
			t.Fatalf("submit verb: %v", err)
		}

		// Cancel goal using exact bare legacy id (dlg-*) -> returns canonical run_id + alias_used=true.
		tCancel := t0.Add(time.Minute)
		cGoal, err := CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-g-1",
			TargetKind: WorkCancelTargetRun, TargetID: goalAdm.Admission.LegacyRef.ID, Reason: "changed mind",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return tCancel }})
		if err != nil {
			t.Fatalf("cancel goal: %v", err)
		}
		if cGoal.Op != WorkOpRunCancel || cGoal.Admission.Status != WorkAdmissionStatusCanceled ||
			cGoal.Admission.RunID != goalAdm.Admission.RunID || !cGoal.Admission.LegacyRef.AliasUsed ||
			!cGoal.Admission.AcceptedAt.Equal(tCancel) || cGoal.Admission.Deduped {
			t.Fatalf("unexpected goal cancel admission: %+v", cGoal)
		}

		// Replay using canonical run_id and same key + reason -> exact original accepted_at + deduped=true!
		cGoalReplay, err := CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-g-1",
			TargetKind: WorkCancelTargetRun, TargetID: goalAdm.Admission.RunID, Reason: "changed mind",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return tCancel.Add(5 * time.Minute) }})
		if err != nil {
			t.Fatalf("cancel goal replay: %v", err)
		}
		if !cGoalReplay.Admission.Deduped || !cGoalReplay.Admission.AcceptedAt.Equal(tCancel) {
			t.Fatalf("goal cancel replay = %+v, want deduped=true accepted_at=%v", cGoalReplay.Admission, tCancel)
		}

		// Different cancel key against already-canceled goal -> 409 invalid_transition.
		_, err = CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-g-2",
			TargetKind: WorkCancelTargetRun, TargetID: goalAdm.Admission.RunID, Reason: "again",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return tCancel.Add(6 * time.Minute) }})
		assertQMPCode(t, err, qmpInvalidTransition, http.StatusConflict, qmpExitConflict)

		// Cancel queued verb using canonical run_id.
		cVerb, err := CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-v-1",
			TargetKind: WorkCancelTargetRun, TargetID: verbAdm.Admission.RunID, Reason: "superseded",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return tCancel.Add(time.Second) }})
		if err != nil {
			t.Fatalf("cancel verb: %v", err)
		}
		if cVerb.Admission.Status != WorkAdmissionStatusCanceled || cVerb.Admission.Verb != JobVerbStatus || cVerb.Admission.Deduped {
			t.Fatalf("unexpected verb cancel admission: %+v", cVerb.Admission)
		}

		// Verify live observations via workrun.go show blocked + canceled=true.
		for _, id := range []string{goalAdm.Admission.RunID, verbAdm.Admission.RunID} {
			obs, err := GetRunLocal(id, WorkRunOptions{Now: tCancel.Add(2 * time.Minute)})
			if err != nil {
				t.Fatalf("GetRunLocal(%s): %v", id, err)
			}
			if obs.State != DelegationBlocked || !obs.Canceled || !obs.Terminal {
				t.Fatalf("GetRunLocal(%s) = (state=%q canceled=%v terminal=%v), want blocked/true/true", id, obs.State, obs.Canceled, obs.Terminal)
			}
		}

		// Verify sequenced event log captured both run.finished events.
		page, err := pollEventLog(EventPollRequest{Filter: EventFilter{Kinds: []string{qmpEventRunFinished}}, Limit: 50})
		if err != nil || len(page.Events) != 2 {
			t.Fatalf("run.finished events = (%d, %v), want 2", len(page.Events), err)
		}
	})

	t.Run("running_parked_terminal_and_unseen_cancel_rules", func(t *testing.T) {
		dir := setupWorkWriteTestState(t)
		t0 := time.Date(2026, 12, 6, 15, 30, 0, 0, time.UTC)

		// Unseen cancel returns 404 not_found and creates NOTHING in state dir.
		_, err := CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-unseen",
			TargetKind: WorkCancelTargetRun, TargetID: "run-g-000000000000", Reason: "none",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		assertQMPCode(t, err, qmpNotFound, http.StatusNotFound, qmpExitNotFound)
		entries, _ := os.ReadDir(dir)
		if len(entries) != 0 {
			t.Fatalf("unseen cancel created state entries: %v", entries)
		}

		// Non-run target_kinds return 503 unsupported_authority; invalid target_kind returns 400 invalid_request.
		for _, tk := range []string{
			WorkCancelTargetPendingSubmission,
			WorkCancelTargetDecisionPresentation,
			WorkCancelTargetEffectSlot,
			WorkCancelTargetMessageDelivery,
		} {
			_, err := CancelWorkRun(WorkCancelRequest{
				V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-tk-" + tk,
				TargetKind: tk, TargetID: "run-g-000000000000",
			}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
			assertQMPCode(t, err, qmpUnsupportedAuthority, http.StatusServiceUnavailable, qmpExitUnavailable)
		}
		for _, badTK := range []string{"", "human_answer", "receipt", "decision_answer"} {
			_, err := CancelWorkRun(WorkCancelRequest{
				V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-bad-tk",
				TargetKind: badTK, TargetID: "run-g-000000000000",
			}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
			assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
		}

		// Running goal -> 409 already_admitted; retrying same cancel key even after goal finishes -> STILL 409 already_admitted!
		runningGoal, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-run-g",
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Running goal",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := TransitionDelegation(runningGoal.Admission.LegacyRef.ID, DelegationRunning, "started", "coordinator", t0.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		cancelRunningReq := WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-running-g",
			TargetKind: WorkCancelTargetRun, TargetID: runningGoal.Admission.RunID, Reason: "too late",
		}
		_, err = CancelWorkRun(cancelRunningReq, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0.Add(2 * time.Second) }})
		assertQMPCode(t, err, qmpAlreadyAdmitted, http.StatusConflict, qmpExitConflict)

		// Finish the running goal, then retry the exact same cancel key -> replays original winner already_admitted!
		if _, err := ReplyDelegation(runningGoal.Admission.LegacyRef.ID, DelegationReply{
			State: DelegationDone, Summary: "finished", By: "coordinator",
		}, t0.Add(3*time.Second), nil); err != nil {
			t.Fatal(err)
		}
		_, err = CancelWorkRun(cancelRunningReq, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0.Add(4 * time.Second) }})
		assertQMPCode(t, err, qmpAlreadyAdmitted, http.StatusConflict, qmpExitConflict)

		// Parked goal -> 503 unsupported_authority (pre-admission queued only).
		parkedGoal, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-park-g",
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Parked goal",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := TransitionDelegation(parkedGoal.Admission.LegacyRef.ID, DelegationRunning, "started", "coordinator", t0.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := TransitionDelegation(parkedGoal.Admission.LegacyRef.ID, DelegationParked, "waiting", "coordinator", t0.Add(2*time.Second)); err != nil {
			t.Fatal(err)
		}
		_, err = CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-parked-g",
			TargetKind: WorkCancelTargetRun, TargetID: parkedGoal.Admission.RunID, Reason: "cancel parked",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0.Add(3 * time.Second) }})
		assertQMPCode(t, err, qmpUnsupportedAuthority, http.StatusServiceUnavailable, qmpExitUnavailable)

		// Running verb (claimed) -> 409 already_admitted.
		runningVerb, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-run-v",
			Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "work-0142",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		if err != nil {
			t.Fatal(err)
		}
		vSpec, _, err := loadJob(runningVerb.Admission.LegacyRef.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := appendJobEvent(vSpec, jobEvent{At: t0.Add(time.Second), Kind: jobEventClaimed, Task: "work-0142", Class: 0, Level: -1}); err != nil {
			t.Fatal(err)
		}
		_, err = CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-run-v",
			TargetKind: WorkCancelTargetRun, TargetID: runningVerb.Admission.RunID, Reason: "too late",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0.Add(2 * time.Second) }})
		assertQMPCode(t, err, qmpAlreadyAdmitted, http.StatusConflict, qmpExitConflict)
	})

	t.Run("cancel_crash_after_native_write_recovers_original_winner", func(t *testing.T) {
		setupWorkWriteTestState(t)
		t0 := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
		tCancel := t0.Add(time.Minute)
		injected := errors.New("crash after native cancel")

		g, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-crash-can",
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Cancel crash test",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		if err != nil {
			t.Fatal(err)
		}
		canReq := WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-crash-1",
			TargetKind: WorkCancelTargetRun, TargetID: g.Admission.RunID, Reason: "abort",
		}
		_, err = CancelWorkRun(canReq, WorkWriteOptions{
			Caller:             deskWorkCaller(),
			Now:                func() time.Time { return tCancel },
			OnAfterNativeWrite: func() error { return injected },
		})
		if !errors.Is(err, injected) {
			t.Fatalf("attempt 1 err = %v, want injected crash", err)
		}

		// Replay recovers the original canceled winner with immutable accepted_at = tCancel!
		recovered, err := CancelWorkRun(canReq, WorkWriteOptions{
			Caller: deskWorkCaller(),
			Now:    func() time.Time { return tCancel.Add(10 * time.Minute) },
		})
		if err != nil {
			t.Fatalf("cancel recovery failed: %v", err)
		}
		if recovered.Admission.Status != WorkAdmissionStatusCanceled || !recovered.Admission.Deduped || !recovered.Admission.AcceptedAt.Equal(tCancel) {
			t.Fatalf("recovered cancel = %+v, want canceled/deduped=true/accepted_at=%v", recovered.Admission, tCancel)
		}
	})

	t.Run("cancel_vs_transition_running_race_mutually_exclusive", func(t *testing.T) {
		setupWorkWriteTestState(t)
		t0 := time.Date(2026, 12, 6, 16, 30, 0, 0, time.UTC)

		for iter := range 12 {
			g, err := SubmitWorkRun(WorkSubmitRequest{
				V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-race-tr-" + string(rune('a'+iter)),
				Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Race cancel vs running",
			}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			var cancelErr, transErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, cancelErr = CancelWorkRun(WorkCancelRequest{
					V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-race-tr-" + string(rune('a'+iter)),
					TargetKind: WorkCancelTargetRun, TargetID: g.Admission.RunID, Reason: "race",
				}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0.Add(time.Second) }})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, transErr = TransitionDelegation(g.Admission.LegacyRef.ID, DelegationRunning, "picked up", "coordinator", t0.Add(time.Second))
			}()
			close(start)
			wg.Wait()

			// Exactly one must win!
			if cancelErr == nil && transErr == nil {
				t.Fatalf("iter %d: BOTH cancel and running transition succeeded!", iter)
			}
			if cancelErr != nil && transErr != nil {
				t.Fatalf("iter %d: BOTH failed: cancel=%v trans=%v", iter, cancelErr, transErr)
			}
			if cancelErr != nil {
				assertQMPCode(t, cancelErr, qmpAlreadyAdmitted, http.StatusConflict, qmpExitConflict)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Mixed-version compatibility fixture: proves prior binary reads newly written
// store records with zero unknown fields, zero corruption diagnostics, and
// native executor compatibility.

func TestWorkSubmitMixedVersionPriorBinaryCompatibility(t *testing.T) {
	dir := setupWorkWriteTestState(t)
	now := time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC)
	opts := WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now }}

	// 1. Seed pre-existing prior-binary fixture records into the same state dir.
	copyFixtureTree(t, testUnifiedStateDir, dir)

	// 2. Write new goal (left queued), new goal (then canceled), new STATUS (task target), new STATUS (PR URL target, then canceled).
	gQueued, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "mv-goal-1",
		CorrelationTag: "req-mv-1",
		Kind:           WorkRunKindGoal, Task: "work-0200", Goal: "Verify mixed-version read compatibility.",
	}, opts)
	if err != nil {
		t.Fatalf("submit goal queued: %v", err)
	}
	gCanceled, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "mv-goal-2",
		Kind: WorkRunKindGoal, Task: "work-0201", Goal: "Cancelable goal.",
	}, opts)
	if err != nil {
		t.Fatalf("submit goal cancelable: %v", err)
	}
	if _, err := CancelWorkRun(WorkCancelRequest{
		V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "mv-can-g",
		TargetKind: WorkCancelTargetRun, TargetID: gCanceled.Admission.RunID, Reason: "withdrawn before pickup",
	}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now.Add(time.Second) }}); err != nil {
		t.Fatalf("cancel goal: %v", err)
	}

	vStatusTask, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "mv-status-1",
		Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "work-0200", Why: "check task",
	}, opts)
	if err != nil {
		t.Fatalf("submit status task: %v", err)
	}
	vStatusPR, err := SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "mv-status-2",
		Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "https://github.com/example/service/pull/88", Why: "check pr",
	}, opts)
	if err != nil {
		t.Fatalf("submit status pr: %v", err)
	}
	if _, err := CancelWorkRun(WorkCancelRequest{
		V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "mv-can-v",
		TargetKind: WorkCancelTargetRun, TargetID: vStatusPR.Admission.RunID, Reason: "no longer needed",
	}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now.Add(2 * time.Second) }}); err != nil {
		t.Fatalf("cancel status pr: %v", err)
	}

	// 3. Strict prior-binary schema structs (exact prior fields with DisallowUnknownFields).
	type priorDelegationSpec struct {
		Version   int       `json:"version"`
		ID        string    `json:"id"`
		Key       string    `json:"key,omitempty"`
		Goal      string    `json:"goal"`
		Task      string    `json:"bead,omitempty"` // compat: phase B (#434)
		CreatedBy string    `json:"created_by"`
		CreatedAt time.Time `json:"created_at"`
	}
	type priorDelegationEvent struct {
		At       time.Time  `json:"at"`
		State    string     `json:"state,omitempty"`
		Canceled bool       `json:"canceled,omitempty"`
		Notified bool       `json:"notified,omitempty"`
		Amended  bool       `json:"amended,omitempty"`
		Summary  string     `json:"summary,omitempty"`
		Tasks    []string   `json:"beads,omitempty"` // compat: phase B (#434)
		Error    string     `json:"error,omitempty"`
		By       string     `json:"by,omitempty"`
		Result   *RunResult `json:"result,omitempty"`
	}
	type priorJobRequest struct {
		Verb     string `json:"verb"`
		Target   string `json:"target,omitempty"`
		Choice   string `json:"choice,omitempty"`
		FreeText string `json:"free_text,omitempty"`
		Why      string `json:"why,omitempty"`
		Expect   string `json:"expect,omitempty"`
		Class    int    `json:"class"`
		By       string `json:"by"`
	}
	type priorJobSpec struct {
		Version   int             `json:"version"`
		ID        string          `json:"id"`
		Key       string          `json:"key"`
		Request   priorJobRequest `json:"request"`
		CreatedAt time.Time       `json:"created_at"`
	}
	type priorJobEvent struct {
		At           time.Time `json:"at"`
		Kind         string    `json:"kind"`
		Attempt      int       `json:"attempt,omitempty"`
		Task         string    `json:"bead,omitempty"`        // compat: phase B (#434)
		TaskStatus   string    `json:"bead_status,omitempty"` // compat: phase B (#434)
		PR           string    `json:"pr,omitempty"`
		PRState      string    `json:"pr_state,omitempty"`
		Checks       string    `json:"checks,omitempty"`
		Head         string    `json:"head,omitempty"`
		Class        int       `json:"class"`
		Level        int       `json:"level"`
		TargetKind   string    `json:"target_kind,omitempty"`
		TargetHash   string    `json:"target_hash,omitempty"`
		EffectiveBy  string    `json:"effective_by,omitempty"`
		Result       string    `json:"result,omitempty"`
		AuditNote    string    `json:"audit_note,omitempty"`
		Summary      string    `json:"summary,omitempty"`
		Why          string    `json:"why,omitempty"`
		By           string    `json:"by,omitempty"`
		AnswerChoice int       `json:"answer_choice,omitempty"`
	}

	decodeStrict := func(raw []byte, dst any) {
		t.Helper()
		// The prior binary is a B1 build: it reads a task under either
		// name, which is what normalizing onto these structs' old tags
		// stands in for here. Everything else must be exactly its schema,
		// so B2 may drop the old keys but may not add a field it refuses.
		dec := json.NewDecoder(bytes.NewReader(compatjson.OldViewOf(raw, dst)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			t.Fatalf("prior-binary strict decode failed for %s: %v", string(raw), err)
		}
	}

	for _, id := range []string{gQueued.Admission.LegacyRef.ID, gCanceled.Admission.LegacyRef.ID} {
		specBytes, err := os.ReadFile(delegationSpecPath(id))
		if err != nil {
			t.Fatalf("read delegation spec %s: %v", id, err)
		}
		var ps priorDelegationSpec
		decodeStrict(specBytes, &ps)
		if ps.Version != 1 || ps.ID != id {
			t.Fatalf("prior delegation spec mismatch: %+v", ps)
		}
		evBytes, err := os.ReadFile(delegationEventsPath(id))
		if err != nil {
			t.Fatalf("read delegation events %s: %v", id, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(evBytes)), "\n") {
			var pe priorDelegationEvent
			decodeStrict([]byte(line), &pe)
		}
		if _, err := GetDelegation(id); err != nil {
			t.Fatalf("prior GetDelegation(%s): %v", id, err)
		}
	}

	for _, id := range []string{vStatusTask.Admission.LegacyRef.ID, vStatusPR.Admission.LegacyRef.ID} {
		specBytes, err := os.ReadFile(filepath.Join(jobDir(id), "job.json"))
		if err != nil {
			t.Fatalf("read job spec %s: %v", id, err)
		}
		var ps priorJobSpec
		decodeStrict(specBytes, &ps)
		if ps.Version != 1 || ps.ID != id || !jobKeyRE.MatchString(ps.Key) {
			t.Fatalf("prior job spec mismatch: %+v", ps)
		}
		evBytes, err := os.ReadFile(filepath.Join(jobDir(id), "events.jsonl"))
		if err != nil {
			t.Fatalf("read job events %s: %v", id, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(evBytes)), "\n") {
			var pe priorJobEvent
			decodeStrict([]byte(line), &pe)
		}
		if _, _, err := loadJob(id); err != nil {
			t.Fatalf("prior loadJob(%s): %v", id, err)
		}
	}

	// 4. Prior native ticker executor runs the submitted STATUS job cleanly to done.
	jobEnv := JobEnv{
		Cfg: defaultConfig(),
		Show: func(id string) (Task, error) {
			return Task{ID: id, Status: StatusInProgress}, nil
		},
		Now: func() time.Time { return now.Add(5 * time.Second) },
	}
	stepped, err := stepJob(context.Background(), jobEnv, vStatusTask.Admission.LegacyRef.ID)
	if err != nil {
		t.Fatalf("prior stepJob(STATUS): %v", err)
	}
	if stepped.State != JobStateDone || stepped.Task != "work-0200" {
		t.Fatalf("stepped STATUS job = (state=%q task=%q), want done/work-0200", stepped.State, stepped.Task)
	}

	// 5. Prior strict unified projector reads all 7 pre-existing + 4 newly written runs with ZERO diagnostics!
	list, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{Now: now.Add(time.Minute)})
	if err != nil {
		t.Fatalf("ListRuns mixed-version: %v", err)
	}
	if len(list.Diagnostics) != 0 {
		t.Fatalf("mixed-version ListRuns diagnostics = %+v, want 0", list.Diagnostics)
	}
	if len(list.Runs) != 11 {
		t.Fatalf("mixed-version ListRuns count = %d, want 11 (7 fixture + 4 new)", len(list.Runs))
	}
	gotIDs := make([]string, 0, len(list.Runs))
	for _, r := range list.Runs {
		gotIDs = append(gotIDs, r.RunID)
	}
	for _, want := range []string{
		gQueued.Admission.RunID,
		gCanceled.Admission.RunID,
		vStatusTask.Admission.RunID,
		vStatusPR.Admission.RunID,
		testGoalParkedCanonical,
		testVerbParkedMergeCanonical,
	} {
		if !slices.Contains(gotIDs, want) {
			t.Fatalf("mixed-version ListRuns missing %q", want)
		}
	}
}

func TestWorkCancelDecodeStrictAndEdgeCases(t *testing.T) {
	valid := `{"v":1,"op":"run.cancel","idempotency_key":"ck-1","payload":{"target_kind":"run","target_id":"run-g-9a1b2c3d4e5f","reason":"abort"}}`
	got, err := DecodeWorkCancelRequestJSON([]byte(valid))
	if err != nil {
		t.Fatalf("DecodeWorkCancelRequestJSON(valid): %v", err)
	}
	if got.TargetKind != WorkCancelTargetRun || got.TargetID != "run-g-9a1b2c3d4e5f" || got.Reason != "abort" {
		t.Fatalf("decoded cancel = %+v", got)
	}

	for _, tc := range []struct {
		name       string
		raw        string
		wantCode   qmpCode
		wantReason string
	}{
		{"wrong op", `{"v":1,"op":"run.submit","idempotency_key":"ck-1","payload":{"target_kind":"run","target_id":"run-g-9a1b2c3d4e5f"}}`, qmpInvalidRequest, ""},
		{"unsupported version", `{"v":2,"op":"run.cancel","idempotency_key":"ck-1","payload":{"target_kind":"run","target_id":"run-g-9a1b2c3d4e5f"}}`, qmpUnsupportedVersion, ""},
		{"extra payload field", `{"v":1,"op":"run.cancel","idempotency_key":"ck-1","payload":{"target_kind":"run","target_id":"run-g-9a1b2c3d4e5f","extra":1}}`, qmpInvalidRequest, "unknown_field"},
		{"duplicate payload key", `{"v":1,"op":"run.cancel","idempotency_key":"ck-1","payload":{"target_kind":"run","target_id":"run-g-9a1b2c3d4e5f","reason":"a","reason":"b"}}`, qmpInvalidRequest, "duplicate_key"},
		{"payload actor rejected", `{"v":1,"op":"run.cancel","idempotency_key":"ck-1","payload":{"target_kind":"run","target_id":"run-g-9a1b2c3d4e5f","actor":"operator"}}`, qmpInvalidRequest, "actor_is_channel_derived"},
		{"top-level by rejected", `{"v":1,"op":"run.cancel","idempotency_key":"ck-1","by":"human","payload":{"target_kind":"run","target_id":"run-g-9a1b2c3d4e5f"}}`, qmpInvalidRequest, "actor_is_channel_derived"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeWorkCancelRequestJSON([]byte(tc.raw))
			qe := assertQMPCode(t, err, tc.wantCode, http.StatusBadRequest, qmpExitInvalid)
			if tc.wantReason != "" && qe.Details["reason"] != tc.wantReason {
				t.Fatalf("details = %#v, want reason=%q", qe.Details, tc.wantReason)
			}
		})
	}

	t.Run("corrupt_target_fails_closed_without_mutation", func(t *testing.T) {
		dir := setupWorkWriteTestState(t)
		now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
		copyFixtureTree(t, filepath.Join("testdata", "protocol", "unified", "corrupt", "delegation-torn-jsonl"), dir)

		_, err := CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "ck-corrupt-1",
			TargetKind: WorkCancelTargetRun, TargetID: "run-g-aaaaaaaaaaaa", Reason: "abort",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now }})
		assertQMPCode(t, err, qmpUnavailable, http.StatusServiceUnavailable, qmpExitUnavailable)
	})

	t.Run("parked_answered_job_returns_already_admitted_and_unanswered_returns_unsupported_authority", func(t *testing.T) {
		dir := setupWorkWriteTestState(t)
		now := time.Date(2026, 12, 6, 18, 10, 0, 0, time.UTC)
		copyFixtureTree(t, testUnifiedStateDir, dir)

		// Unanswered parked merge job in fixture -> 503 unsupported_authority.
		_, err := CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "ck-parked-unanswered",
			TargetKind: WorkCancelTargetRun, TargetID: testVerbParkedMergeCanonical, Reason: "try",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now }})
		assertQMPCode(t, err, qmpUnsupportedAuthority, http.StatusServiceUnavailable, qmpExitUnavailable)

		// Append committed answer_applied event to parked merge job -> 409 already_admitted!
		spec, _, err := loadJob(testVerbParkedMergeNativeID)
		if err != nil {
			t.Fatal(err)
		}
		if err := appendJobEvent(spec, jobEvent{
			At:           now,
			Kind:         jobEventAnswerApplied,
			Task:         "work-0142",
			Class:        7,
			Level:        5,
			AnswerChoice: 1,
			EffectiveBy:  "operator",
		}); err != nil {
			t.Fatal(err)
		}
		_, err = CancelWorkRun(WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "ck-parked-answered",
			TargetKind: WorkCancelTargetRun, TargetID: testVerbParkedMergeCanonical, Reason: "too late",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now.Add(time.Second) }})
		assertQMPCode(t, err, qmpAlreadyAdmitted, http.StatusConflict, qmpExitConflict)
	})

	t.Run("verb_cancel_crash_recovery_and_pending_conflict_safety", func(t *testing.T) {
		setupWorkWriteTestState(t)
		t0 := time.Date(2026, 12, 6, 18, 20, 0, 0, time.UTC)
		injected := errors.New("crash")

		// Conflicting retry against a pending submit record returns key_conflict without poisoning recovery.
		origReq := WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "k-pend-conflict",
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Original pending goal",
		}
		_, err := SubmitWorkRun(origReq, WorkWriteOptions{
			Caller:            deskWorkCaller(),
			Now:               func() time.Time { return t0 },
			OnAfterKeyPending: func() error { return injected },
		})
		if !errors.Is(err, injected) {
			t.Fatalf("expected crash, got %v", err)
		}
		conflictReq := origReq
		conflictReq.Goal = "Different goal while pending"
		_, err = SubmitWorkRun(conflictReq, WorkWriteOptions{
			Caller: deskWorkCaller(),
			Now:    func() time.Time { return t0.Add(time.Minute) },
		})
		assertQMPCode(t, err, qmpKeyConflict, http.StatusConflict, qmpExitConflict)
		// Original payload still recovers cleanly with original accepted_at=t0!
		recovered, err := SubmitWorkRun(origReq, WorkWriteOptions{
			Caller: deskWorkCaller(),
			Now:    func() time.Time { return t0.Add(2 * time.Minute) },
		})
		if err != nil || !recovered.Admission.AcceptedAt.Equal(t0) {
			t.Fatalf("recovery after pending conflict = (%+v, %v), want accepted_at=%v", recovered, err, t0)
		}

		// Verb cancel crash after native write recovers original canceled winner + accepted_at.
		vAdm, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-v-crash",
			Kind: WorkRunKindVerb, Verb: JobVerbStatus, Target: "work-0142",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		if err != nil {
			t.Fatal(err)
		}
		tCan := t0.Add(3 * time.Minute)
		canReq := WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "can-v-crash",
			TargetKind: WorkCancelTargetRun, TargetID: vAdm.Admission.RunID, Reason: "abort",
		}
		_, err = CancelWorkRun(canReq, WorkWriteOptions{
			Caller:             deskWorkCaller(),
			Now:                func() time.Time { return tCan },
			OnAfterNativeWrite: func() error { return injected },
		})
		if !errors.Is(err, injected) {
			t.Fatalf("expected verb cancel crash, got %v", err)
		}
		canRec, err := CancelWorkRun(canReq, WorkWriteOptions{
			Caller: deskWorkCaller(),
			Now:    func() time.Time { return tCan.Add(5 * time.Minute) },
		})
		if err != nil || canRec.Admission.Status != WorkAdmissionStatusCanceled || !canRec.Admission.Deduped || !canRec.Admission.AcceptedAt.Equal(tCan) {
			t.Fatalf("verb cancel recovery = (%+v, %v), want canceled/deduped=true/at=%v", canRec, err, tCan)
		}
	})

	t.Run("work_cmd_stdin_file_mode", func(t *testing.T) {
		dir := setupWorkWriteTestState(t)
		env, buf := workTestEnv(dir, map[string]string{layerEnv: layerDesk})
		env.Stdin = strings.NewReader(`{"v":1,"op":"run.submit","idempotency_key":"stdin-goal-1","payload":{"kind":"goal","bead":"work-0142","goal":"From stdin"}}`)
		if err := workCmd(env, []string{"submit", "--file", "-", "--json"}); err != nil {
			t.Fatalf("work submit --file -: %v (out=%s)", err, buf.String())
		}
		var adm WorkAdmissionEnvelope
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &adm); err != nil {
			t.Fatalf("decode stdin admission: %v", err)
		}
		if adm.Admission.Status != WorkAdmissionStatusAccepted || !strings.HasPrefix(adm.Admission.RunID, "run-g-") {
			t.Fatalf("unexpected stdin admission: %+v", adm)
		}

		buf.Reset()
		env.Stdin = strings.NewReader(`{"v":1,"op":"run.cancel","idempotency_key":"stdin-can-1","payload":{"target_kind":"run","target_id":"` + adm.Admission.RunID + `","reason":"from stdin"}}`)
		if err := workCmd(env, []string{"cancel", "--file", "-", "--json"}); err != nil {
			t.Fatalf("work cancel --file -: %v (out=%s)", err, buf.String())
		}
		var canAdm WorkAdmissionEnvelope
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &canAdm); err != nil {
			t.Fatalf("decode stdin cancel: %v", err)
		}
		if canAdm.Admission.Status != WorkAdmissionStatusCanceled || canAdm.Admission.RunID != adm.Admission.RunID {
			t.Fatalf("unexpected stdin cancel: %+v", canAdm)
		}
	})

	t.Run("cancel_concurrent_identical_race", func(t *testing.T) {
		setupWorkWriteTestState(t)
		base := time.Date(2026, 12, 6, 18, 40, 0, 0, time.UTC)
		g, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-can-race",
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Concurrent cancel race",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return base }})
		if err != nil {
			t.Fatal(err)
		}

		const n = 12
		type outcome struct {
			env WorkAdmissionEnvelope
			err error
		}
		ch := make(chan outcome, n)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				ts := base.Add(time.Duration(idx+1) * time.Second)
				env, cerr := CancelWorkRun(WorkCancelRequest{
					V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "ck-race-1",
					TargetKind: WorkCancelTargetRun, TargetID: g.Admission.RunID, Reason: "race cancel",
				}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return ts }})
				ch <- outcome{env: env, err: cerr}
			}(i)
		}
		close(start)
		wg.Wait()
		close(ch)

		var freshCount, dedupCount int
		var wantAt time.Time
		for o := range ch {
			if o.err != nil {
				t.Fatalf("concurrent cancel failed: %v", o.err)
			}
			if o.env.Admission.Status != WorkAdmissionStatusCanceled || o.env.Admission.RunID != g.Admission.RunID {
				t.Fatalf("unexpected cancel admission: %+v", o.env.Admission)
			}
			if wantAt.IsZero() {
				wantAt = o.env.Admission.AcceptedAt
			}
			if !o.env.Admission.AcceptedAt.Equal(wantAt) {
				t.Fatalf("accepted_at drifted: got %v want %v", o.env.Admission.AcceptedAt, wantAt)
			}
			if o.env.Admission.Deduped {
				dedupCount++
			} else {
				freshCount++
			}
		}
		if freshCount != 1 || dedupCount != n-1 {
			t.Fatalf("fresh=%d dedup=%d, want 1 and %d", freshCount, dedupCount, n-1)
		}
		page, err := pollEventLog(EventPollRequest{Filter: EventFilter{Kinds: []string{qmpEventRunFinished}}, Limit: 50})
		if err != nil || len(page.Events) != 1 {
			t.Fatalf("run.finished events = (%d, %v), want exactly 1", len(page.Events), err)
		}
	})
}

// ---------------------------------------------------------------------------
// Atomic directory publication, anchored PR URL & escaped NUL, and replay
// hardening regressions

func TestWorkSubmitAtomicPublicationConcurrentListRuns(t *testing.T) {
	setupWorkWriteTestState(t)
	base := time.Date(2026, 12, 6, 19, 0, 0, 0, time.UTC)

	done := make(chan struct{})
	errCh := make(chan error, 64)
	var readerWG sync.WaitGroup

	// Hammer lock-free strict ListRuns across multiple goroutines while
	// concurrent goal and STATUS submissions publish into delegations/ and jobs/.
	for range 4 {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-done:
					return
				default:
					list, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{Now: base.Add(time.Minute)})
					if err != nil {
						select {
						case errCh <- err:
						default:
						}
						return
					}
					if len(list.Diagnostics) != 0 {
						select {
						case errCh <- errors.New("unexpected corrupt diagnostics during concurrent ListRuns"):
						default:
						}
						return
					}
				}
			}
		}()
	}

	const count = 24
	var writerWG sync.WaitGroup
	for i := range count {
		writerWG.Add(1)
		go func(idx int) {
			defer writerWG.Done()
			var err error
			if idx%2 == 0 {
				_, err = SubmitWorkRun(WorkSubmitRequest{
					V:              qmpVersion,
					Op:             WorkOpRunSubmit,
					IdempotencyKey: "conc-goal-" + string(rune('a'+(idx%26))) + "-" + string(rune('0'+(idx/10))) + string(rune('0'+(idx%10))),
					Kind:           WorkRunKindGoal,
					Task:           "work-0142",
					Goal:           "Concurrent goal publication check",
				}, WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return base.Add(time.Duration(idx) * time.Second) },
				})
			} else {
				_, err = SubmitWorkRun(WorkSubmitRequest{
					V:              qmpVersion,
					Op:             WorkOpRunSubmit,
					IdempotencyKey: "conc-verb-" + string(rune('a'+(idx%26))) + "-" + string(rune('0'+(idx/10))) + string(rune('0'+(idx%10))),
					Kind:           WorkRunKindVerb,
					Verb:           JobVerbStatus,
					Target:         "work-0142",
					Why:            "concurrent status publication check",
				}, WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return base.Add(time.Duration(idx) * time.Second) },
				})
			}
			if err != nil {
				select {
				case errCh <- err:
				default:
				}
			}
		}(i)
	}
	writerWG.Wait()
	close(done)
	readerWG.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent SubmitWorkRun + ListRuns failed: %v", err)
	}

	list, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{Now: base.Add(2 * time.Minute)})
	if err != nil {
		t.Fatalf("final ListRuns: %v", err)
	}
	if len(list.Diagnostics) != 0 || len(list.Runs) != count {
		t.Fatalf("final ListRuns = (runs=%d diags=%d), want runs=%d diags=0", len(list.Runs), len(list.Diagnostics), count)
	}
}

func TestWorkSubmitCrashWindowsLeaveZeroCorruptListRuns(t *testing.T) {
	injected := errors.New("simulated crash")

	for _, kind := range []string{WorkRunKindGoal, WorkRunKindVerb} {
		for _, boundary := range []string{"after_key_pending", "after_native_events"} {
			t.Run(kind+"_"+boundary, func(t *testing.T) {
				dir := setupWorkWriteTestState(t)
				t0 := time.Date(2026, 12, 6, 19, 10, 0, 0, time.UTC)

				req := WorkSubmitRequest{
					V:              qmpVersion,
					Op:             WorkOpRunSubmit,
					IdempotencyKey: "crash-list-" + kind + "-" + boundary,
					Kind:           kind,
					Task:           "work-0142",
					Goal:           "Crash-safe publication check",
				}
				if kind == WorkRunKindVerb {
					req.Task = ""
					req.Goal = ""
					req.Verb = JobVerbStatus
					req.Target = "work-0142"
				}

				opts := WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return t0 },
				}
				if boundary == "after_key_pending" {
					opts.OnAfterKeyPending = func() error { return injected }
				} else {
					opts.OnAfterNativeEvents = func() error { return injected }
				}

				if _, err := SubmitWorkRun(req, opts); !errors.Is(err, injected) {
					t.Fatalf("attempt 1 err = %v, want injected crash", err)
				}

				// Unretried crash MUST NOT break lock-free strict ListRuns for any caller.
				list, err := ListRuns(WorkRunListFilter{}, WorkRunOptions{Now: t0.Add(time.Second)})
				if err != nil {
					t.Fatalf("ListRuns after unretried %s crash failed: %v", boundary, err)
				}
				if len(list.Diagnostics) != 0 || len(list.Runs) != 0 {
					t.Fatalf("ListRuns after unretried %s crash = (runs=%d diags=%+v), want 0/0", boundary, len(list.Runs), list.Diagnostics)
				}

				// Even if a hard crash left a hidden .tmp-* staging dir behind, ListRuns ignores it cleanly.
				for _, orphan := range []string{
					filepath.Join(dir, "delegations", ".tmp-dlg-aaaaaaaaaaaa-orphan"),
					filepath.Join(dir, "jobs", ".tmp-0123456789ab-orphan"),
				} {
					if err := os.MkdirAll(orphan, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(orphan, "events.jsonl"), []byte("partial"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				list, err = ListRuns(WorkRunListFilter{}, WorkRunOptions{Now: t0.Add(2 * time.Second)})
				if err != nil || len(list.Diagnostics) != 0 {
					t.Fatalf("ListRuns with orphaned .tmp-* dirs = (%+v, %v), want zero diagnostics", list.Diagnostics, err)
				}

				// Retrying publishes atomically under the original accepted_at.
				adm, err := SubmitWorkRun(req, WorkWriteOptions{
					Caller: deskWorkCaller(),
					Now:    func() time.Time { return t0.Add(time.Minute) },
				})
				if err != nil {
					t.Fatalf("retry after %s crash failed: %v", boundary, err)
				}
				if !adm.Admission.AcceptedAt.Equal(t0) {
					t.Fatalf("retry accepted_at = %v, want %v", adm.Admission.AcceptedAt, t0)
				}
				list, err = ListRuns(WorkRunListFilter{}, WorkRunOptions{Now: t0.Add(2 * time.Minute)})
				if err != nil || len(list.Diagnostics) != 0 || len(list.Runs) != 1 {
					t.Fatalf("ListRuns after recovery = (runs=%d diags=%d err=%v), want 1/0/nil", len(list.Runs), len(list.Diagnostics), err)
				}
			})
		}
	}
}

func TestWorkSubmitAnchoredPRURLAndEscapedNULRejections(t *testing.T) {
	dir := setupWorkWriteTestState(t)
	now := time.Date(2026, 12, 6, 19, 20, 0, 0, time.UTC)
	opts := WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now }}

	// 1. JSON-escaped \u0000 in any field or key must fail strict JSON decoding with exit 10.
	escapedNULCases := []struct {
		name string
		raw  string
	}{
		{"target escaped NUL", `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"verb","verb":"STATUS","target":"https://github.com/org/repo/pull/1\u0000evil"}}`},
		{"goal escaped NUL", `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hello\u0000world"}}`},
		{"task escaped NUL", `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","bead":"work-1\u0000","goal":"hi"}}`},
		{"why escaped NUL", `{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"verb","verb":"STATUS","target":"work-1","why":"bad\u0000why"}}`},
		{"key escaped NUL", `{"v":1,"op":"run.submit","idempotency_key":"k1\u0000","payload":{"kind":"goal","goal":"hi"}}`},
		{"object key escaped NUL", `{"v":1,"op":"run.submit","idempotency_key":"k1","x\u0000y":1,"payload":{"kind":"goal","goal":"hi"}}`},
	}
	for _, tc := range escapedNULCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeWorkSubmitRequestJSON([]byte(tc.raw))
			qe := assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
			if qe.Details["reason"] != "invalid_utf8" {
				t.Fatalf("details = %#v, want reason=invalid_utf8", qe.Details)
			}
		})
	}

	// Cancel JSON-escaped \u0000 is also rejected.
	_, err := DecodeWorkCancelRequestJSON([]byte(`{"v":1,"op":"run.cancel","idempotency_key":"ck1","payload":{"target_kind":"run","target_id":"run-g-9a1b2c3d4e5f","reason":"x\u0000y"}}`))
	assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)

	// 2. Unanchored PR URLs, trailing garbage, multi-PR strings, traversal segments, and control chars are rejected.
	badTargets := []string{
		"https://github.com/org/repo/pull/1\x00evil",
		"https://github.com/org/repo/pull/1 https://github.com/org/repo/pull/2",
		"https://github.com/org/repo/pull/1\nhttps://github.com/org/repo/pull/2",
		"https://github.com/org/repo/pull/1\n",
		"https://github.com/org/repo/pull/1/files",
		"https://github.com/org/repo/pull/1/commits",
		"https://github.com/org/repo/pull/1?w=1",
		"https://github.com/org/repo/pull/1#issuecomment-1",
		"https://github.com/org/repo/pull/0",
		"https://github.com/org/repo/pull/01",
		"https://github.com/../repo/pull/1",
		"https://github.com/org/../pull/1",
		"https://github.com/./repo/pull/1",
		"https://github.com/org/./pull/1",
		"https://github.com/a..b/repo/pull/1",
		"work..0142",
		"work-0142\n",
		"work-0142\t",
		"work-0142\x00",
		"work-0142 work-0143",
	}
	for _, target := range badTargets {
		_, err := SubmitWorkRun(WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "k-bad-pr-target",
			Kind:           WorkRunKindVerb,
			Verb:           JobVerbStatus,
			Target:         target,
		}, opts)
		assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
	}

	// Goal task traversal or control chars rejected too.
	for _, badTask := range []string{"work..1", "work-1\n", "work-1\x00"} {
		_, err := SubmitWorkRun(WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: "k-bad-bead",
			Kind:           WorkRunKindGoal,
			Task:           badTask,
			Goal:           "Check task validation",
		}, opts)
		assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
	}

	// State dir must remain empty after all rejected inputs.
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("rejected bad targets mutated state dir: entries=%v err=%v", entries, err)
	}

	// 3. Valid anchored single PR URL is admitted cleanly.
	adm, err := SubmitWorkRun(WorkSubmitRequest{
		V:              qmpVersion,
		Op:             WorkOpRunSubmit,
		IdempotencyKey: "k-valid-pr",
		Kind:           WorkRunKindVerb,
		Verb:           JobVerbStatus,
		Target:         "https://github.com/example-org/service.api/pull/42",
	}, opts)
	if err != nil {
		t.Fatalf("valid anchored PR URL failed: %v", err)
	}
	if adm.Admission.Status != WorkAdmissionStatusAccepted || !strings.HasPrefix(adm.Admission.RunID, "run-v-") {
		t.Fatalf("unexpected PR STATUS admission: %+v", adm.Admission)
	}
}

func TestWorkReplayHardeningAndNonBlockingRegressions(t *testing.T) {
	t.Run("case_variant_role_and_privilege_fields", func(t *testing.T) {
		setupWorkWriteTestState(t)
		now := time.Date(2026, 12, 6, 19, 30, 0, 0, time.UTC)

		// Mixed-case verifier / inbox-runner roles denied with 403 not_authorized.
		for _, role := range []string{"VERIFIER", "Verifier", "Inbox-Runner", "INBOX-RUNNER"} {
			c := deskWorkCaller()
			c.Role = role
			_, err := SubmitWorkRun(WorkSubmitRequest{
				V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "k-role",
				Kind: WorkRunKindGoal, Goal: "hi",
			}, WorkWriteOptions{Caller: c, Now: func() time.Time { return now }})
			qe := assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)
			if qe.Details["reason"] != "role_not_permitted" {
				t.Fatalf("role %q details = %#v, want role_not_permitted", role, qe.Details)
			}
		}

		// Case-variant privilege/argv JSON keys return canonical forbidden reasons.
		for _, tc := range []struct {
			raw        string
			wantReason string
		}{
			{`{"v":1,"op":"run.submit","idempotency_key":"k1","Actor":"operator","payload":{"kind":"goal","goal":"hi"}}`, "actor_is_channel_derived"},
			{`{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi","BY":"human"}}`, "actor_is_channel_derived"},
			{`{"v":1,"op":"run.submit","idempotency_key":"k1","Class_Override":0,"payload":{"kind":"goal","goal":"hi"}}`, "forbidden_privilege_field"},
			{`{"v":1,"op":"run.submit","idempotency_key":"k1","payload":{"kind":"goal","goal":"hi","ARGV":["id"]}}`, "arbitrary_argv_forbidden"},
		} {
			_, err := DecodeWorkSubmitRequestJSON([]byte(tc.raw))
			qe := assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
			if qe.Details["reason"] != tc.wantReason {
				t.Fatalf("raw=%s details=%#v, want reason=%q", tc.raw, qe.Details, tc.wantReason)
			}
		}
	})

	t.Run("mutable_bead_scope_rechecked_on_submit_and_cancel_replay", func(t *testing.T) {
		setupWorkWriteTestState(t)
		now := time.Date(2026, 12, 6, 19, 35, 0, 0, time.UTC)

		callerA := WorkCaller{PrincipalID: "agent:session-1", ActorKind: qmpKindWorker, ActorName: qmpKindWorker, TaskScope: "work-0142"}
		callerB := WorkCaller{PrincipalID: "agent:session-1", ActorKind: qmpKindWorker, ActorName: qmpKindWorker, TaskScope: "work-0143"}

		subReq := WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "k-scope-replay",
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Scoped work",
		}
		adm, err := SubmitWorkRun(subReq, WorkWriteOptions{Caller: callerA, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatalf("submit as scope A: %v", err)
		}
		// Same principal narrowed to different TaskScope cannot replay cached submit admission.
		_, err = SubmitWorkRun(subReq, WorkWriteOptions{Caller: callerB, Now: func() time.Time { return now.Add(time.Second) }})
		assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)

		// Cancel as scope A succeeds, then replay with same principal narrowed to scope B returns uniform 404 not_found.
		canReq := WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "ck-scope-replay",
			TargetKind: WorkCancelTargetRun, TargetID: adm.Admission.RunID, Reason: "done",
		}
		if _, err := CancelWorkRun(canReq, WorkWriteOptions{Caller: callerA, Now: func() time.Time { return now.Add(2 * time.Second) }}); err != nil {
			t.Fatalf("cancel as scope A: %v", err)
		}
		_, err = CancelWorkRun(canReq, WorkWriteOptions{Caller: callerB, Now: func() time.Time { return now.Add(3 * time.Second) }})
		assertQMPCode(t, err, qmpNotFound, http.StatusNotFound, qmpExitNotFound)
	})

	t.Run("cancel_pending_crash_cleanup_and_actor_reason_matching", func(t *testing.T) {
		dir := setupWorkWriteTestState(t)
		t0 := time.Date(2026, 12, 6, 19, 40, 0, 0, time.UTC)
		injected := errors.New("crash after pending")

		// 1. Crash after cancel pending, then run finishes done -> retry returns invalid_transition AND removes pending key.
		g1, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-can-pend-1",
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Goal finishes during cancel crash",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		if err != nil {
			t.Fatal(err)
		}
		canReq1 := WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "ck-pend-done",
			TargetKind: WorkCancelTargetRun, TargetID: g1.Admission.RunID, Reason: "abort",
		}
		if _, err := CancelWorkRun(canReq1, WorkWriteOptions{
			Caller:            deskWorkCaller(),
			Now:               func() time.Time { return t0.Add(time.Second) },
			OnAfterKeyPending: func() error { return injected },
		}); !errors.Is(err, injected) {
			t.Fatalf("expected crash, got %v", err)
		}
		if _, err := ReplyDelegation(g1.Admission.LegacyRef.ID, DelegationReply{
			State: DelegationDone, Summary: "finished", By: "coordinator",
		}, t0.Add(2*time.Second), nil); err != nil {
			t.Fatal(err)
		}
		_, err = CancelWorkRun(canReq1, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0.Add(3 * time.Second) }})
		assertQMPCode(t, err, qmpInvalidTransition, http.StatusConflict, qmpExitConflict)
		lin, _ := WorkInstallationLineage(dir)
		keyFile1 := workKeyPath(dir, WorkScopedKeyHash(lin, deskWorkCaller().PrincipalID, WorkFamilyRunCancel, "ck-pend-done"))
		if _, serr := os.Stat(keyFile1); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("stale pending cancel key file was not removed after done transition: err=%v", serr)
		}

		// 2. Crash after cancel pending, then ANOTHER actor cancels at the exact same timestamp -> retry must NOT falsely claim self-cancel!
		g2, err := SubmitWorkRun(WorkSubmitRequest{
			V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "sub-can-pend-2",
			Kind: WorkRunKindGoal, Task: "work-0142", Goal: "Canceled by different actor at same instant",
		}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return t0 }})
		if err != nil {
			t.Fatal(err)
		}
		sameInstant := t0.Add(10 * time.Second)
		canReq2 := WorkCancelRequest{
			V: qmpVersion, Op: WorkOpRunCancel, IdempotencyKey: "ck-pend-other-actor",
			TargetKind: WorkCancelTargetRun, TargetID: g2.Admission.RunID, Reason: "desk reason",
		}
		if _, err := CancelWorkRun(canReq2, WorkWriteOptions{
			Caller:            deskWorkCaller(),
			Now:               func() time.Time { return sameInstant },
			OnAfterKeyPending: func() error { return injected },
		}); !errors.Is(err, injected) {
			t.Fatalf("expected crash, got %v", err)
		}
		if _, err := CancelDelegation(g2.Admission.LegacyRef.ID, "other reason", "coordinator-exec", sameInstant); err != nil {
			t.Fatal(err)
		}
		_, err = CancelWorkRun(canReq2, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return sameInstant.Add(time.Second) }})
		assertQMPCode(t, err, qmpInvalidTransition, http.StatusConflict, qmpExitConflict)
		keyFile2 := workKeyPath(dir, WorkScopedKeyHash(lin, deskWorkCaller().PrincipalID, WorkFamilyRunCancel, "ck-pend-other-actor"))
		if _, serr := os.Stat(keyFile2); !errors.Is(serr, os.ErrNotExist) {
			t.Fatalf("stale pending cancel key file was not removed after foreign cancel: err=%v", serr)
		}
	})
}

func TestV2AuthB_NestedAdmissionRoundTripAndD1Close503Answer400(t *testing.T) {
	// 1. Frozen G0a (deduped:false) and G0b (deduped:true) nested Admission envelopes round-trip cleanly.
	g0a := `{
  "v": 1,
  "kind": "admission",
  "op": "run.submit",
  "authority_grade": "authoritative_v2",
  "admission": {
    "status": "accepted",
    "run_id": "run-a-1960e5d726649a4b24f6320e4451a295",
    "run_kind": "goal",
    "idempotency_key": "desk-0142-goal-1",
    "accepted_at": "2026-12-06T10:00:00Z",
    "deduped": false
  }
}`
	g0b := strings.Replace(g0a, `"deduped": false`, `"deduped": true`, 1)

	envA, err := DecodeWorkAdmissionEnvelopeJSON([]byte(g0a))
	if err != nil {
		t.Fatalf("DecodeWorkAdmissionEnvelopeJSON(G0a): %v", err)
	}
	envB, err := DecodeWorkAdmissionEnvelopeJSON([]byte(g0b))
	if err != nil {
		t.Fatalf("DecodeWorkAdmissionEnvelopeJSON(G0b): %v", err)
	}
	if envA.AuthorityGrade != WorkAuthorityV2 || envA.Admission.RunID != "run-a-1960e5d726649a4b24f6320e4451a295" || envA.Admission.LegacyRef != nil || envA.Admission.Deduped {
		t.Fatalf("unexpected G0a decoded: %+v", envA)
	}
	if !envB.Admission.Deduped || envB.Admission.RunID != envA.Admission.RunID || !envB.Admission.AcceptedAt.Equal(envA.Admission.AcceptedAt) {
		t.Fatalf("unexpected G0b decoded: %+v", envB)
	}
	// Re-marshaling run-a-* omits legacy_ref and re-decodes identically.
	reMarshaled, err := json.Marshal(envA)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(reMarshaled), `"legacy_ref"`) {
		t.Fatalf("run-a-* admission must omit legacy_ref: %s", reMarshaled)
	}
	if _, err := DecodeWorkAdmissionEnvelopeJSON(reMarshaled); err != nil {
		t.Fatalf("round-trip decode failed: %v", err)
	}

	// Flat admission envelopes MUST be rejected with 400 invalid_request.
	flat := `{"v":1,"kind":"admission","op":"run.submit","authority_grade":"authoritative_v2","status":"accepted","run_id":"run-a-1960e5d726649a4b24f6320e4451a295","run_kind":"goal","idempotency_key":"desk-0142-goal-1","accepted_at":"2026-12-06T10:00:00Z","deduped":false}`
	if _, err := DecodeWorkAdmissionEnvelopeJSON([]byte(flat)); err == nil {
		t.Fatalf("flat admission envelope was accepted")
	} else {
		qe := assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
		if qe.Details["reason"] != "flat_admission_envelope_rejected" {
			t.Fatalf("flat rejection reason = %+v", qe.Details)
		}
	}

	// 2. work submit --verb CLOSE returns 503 / exit 15 unsupported_authority (D1 Option 2, delegated_close_disabled).
	setupWorkWriteTestState(t)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	_, err = SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "k-close-d1",
		Kind: WorkRunKindVerb, Verb: JobVerbClose, Target: "work-0142", Why: "close task",
	}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now }})
	qeClose := assertQMPCode(t, err, qmpUnsupportedAuthority, http.StatusServiceUnavailable, qmpExitUnavailable)
	if qeClose.Details["reason"] != "delegated_close_disabled" ||
		qeClose.Details["required_gate"] != "D1" ||
		qeClose.Details["exempt_admissions"] != 0 ||
		qeClose.Details["close_admissions"] != 0 {
		t.Fatalf("CLOSE refusal details = %+v", qeClose.Details)
	}

	// Auth (403) precedes Syntax (400) precedes 503.
	revoked := deskWorkCaller()
	revoked.Revoked = true
	_, err = SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "k-close-revoked",
		Kind: WorkRunKindVerb, Verb: JobVerbClose, Target: "work-0142",
	}, WorkWriteOptions{Caller: revoked, Now: func() time.Time { return now }})
	assertQMPCode(t, err, qmpNotAuthorized, http.StatusForbidden, qmpExitNotPermitted)

	// 3. Permanent 400 on ANSWER verb (with redirect_operation=decision.answer) and arbitrary argv.
	_, err = SubmitWorkRun(WorkSubmitRequest{
		V: qmpVersion, Op: WorkOpRunSubmit, IdempotencyKey: "k-answer-perm",
		Kind: WorkRunKindVerb, Verb: JobVerbAnswer, Target: "work-0142",
	}, WorkWriteOptions{Caller: deskWorkCaller(), Now: func() time.Time { return now }})
	qeAns := assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
	if qeAns.Details["redirect_operation"] != "decision.answer" {
		t.Fatalf("ANSWER refusal details = %+v", qeAns.Details)
	}
	_, err = DecodeWorkSubmitRequestJSON([]byte(`{"v":1,"op":"run.submit","idempotency_key":"k-argv","payload":{"kind":"verb","verb":"STATUS","target":"work-0142","argv":["rm","-rf","/"]}}`))
	assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
}

func TestT3_AdmissionEnvelopeCancelDispositionRoundTripAndStrictRejections(t *testing.T) {
	cancelJSON := `{
  "v": 1,
  "kind": "admission",
  "op": "run.cancel",
  "authority_grade": "authoritative_v2",
  "admission": {
    "status": "canceled",
    "run_id": "run-a-1960e5d726649a4b24f6320e4451a295",
    "run_kind": "verb",
    "verb": "MERGE",
    "idempotency_key": "cancel-slot-1",
    "accepted_at": "2026-12-06T10:05:00Z",
    "deduped": false
  },
  "cancel": {
    "cancel_id": "cnl-112233445566",
    "target_kind": "effect_slot",
    "target_id": "run-a-1960e5d726649a4b24f6320e4451a295",
    "slot_id": "slot-1",
    "disposition": "suppressed"
  }
}`
	env, err := DecodeWorkAdmissionEnvelopeJSON([]byte(cancelJSON))
	if err != nil {
		t.Fatalf("DecodeWorkAdmissionEnvelopeJSON(cancel): %v", err)
	}
	if env.Op != WorkOpRunCancel || env.Admission.Status != WorkAdmissionStatusCanceled || env.Cancel == nil || env.Cancel.Disposition != "suppressed" || env.Cancel.SlotID != "slot-1" {
		t.Fatalf("unexpected decoded cancel admission: %+v", env)
	}
	reBytes, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeWorkAdmissionEnvelopeJSON(reBytes); err != nil {
		t.Fatalf("re-decode cancel admission failed: %v", err)
	}

	// delivery_unknown uses status="indeterminate" instead of falsely claiming "canceled".
	indetJSON := `{
  "v": 1,
  "kind": "admission",
  "op": "run.cancel",
  "authority_grade": "authoritative_v2",
  "admission": {
    "status": "indeterminate",
    "run_id": "run-a-1960e5d726649a4b24f6320e4451a295",
    "run_kind": "goal",
    "idempotency_key": "cancel-del-1",
    "accepted_at": "2026-12-06T10:05:00Z",
    "deduped": false
  },
  "cancel": {
    "cancel_id": "cnl-aabbccddeeff",
    "target_kind": "message_delivery",
    "target_id": "del-112233445566",
    "disposition": "delivery_unknown"
  }
}`
	indEnv, err := DecodeWorkAdmissionEnvelopeJSON([]byte(indetJSON))
	if err != nil {
		t.Fatalf("DecodeWorkAdmissionEnvelopeJSON(delivery_unknown): %v", err)
	}
	if indEnv.Admission.Status != WorkAdmissionStatusIndeterminate || indEnv.Cancel.Disposition != "delivery_unknown" {
		t.Fatalf("unexpected indeterminate cancel envelope: %+v", indEnv)
	}

	// Reject cancel block on op=run.submit and reject indeterminate on non-delivery_unknown.
	badSubmitCancel := strings.Replace(cancelJSON, `"op": "run.cancel"`, `"op": "run.submit"`, 1)
	if _, err := DecodeWorkAdmissionEnvelopeJSON([]byte(badSubmitCancel)); err == nil {
		t.Fatalf("expected error for cancel object on op=run.submit")
	} else {
		assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
	}
	badIndet := strings.Replace(cancelJSON, `"status": "canceled"`, `"status": "indeterminate"`, 1)
	if _, err := DecodeWorkAdmissionEnvelopeJSON([]byte(badIndet)); err == nil {
		t.Fatalf("expected error for indeterminate status with disposition=suppressed")
	} else {
		assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
	}

	// Reject empty, whitespace-only, or padded cancel_id, target_id, and slot_id.
	for _, tc := range []struct {
		name string
		old  string
		rep  string
	}{
		{"empty cancel_id", `"cancel_id": "cnl-112233445566"`, `"cancel_id": ""`},
		{"whitespace cancel_id", `"cancel_id": "cnl-112233445566"`, `"cancel_id": "   "`},
		{"padded cancel_id", `"cancel_id": "cnl-112233445566"`, `"cancel_id": " cnl-112233445566 "`},
		{"empty target_id", `"target_id": "run-a-1960e5d726649a4b24f6320e4451a295"`, `"target_id": ""`},
		{"whitespace target_id", `"target_id": "run-a-1960e5d726649a4b24f6320e4451a295"`, `"target_id": " \t "`},
		{"padded target_id", `"target_id": "run-a-1960e5d726649a4b24f6320e4451a295"`, `"target_id": " run-a-1960e5d726649a4b24f6320e4451a295 "`},
		{"empty slot_id", `"slot_id": "slot-1"`, `"slot_id": ""`},
		{"whitespace slot_id", `"slot_id": "slot-1"`, `"slot_id": "   "`},
		{"padded slot_id", `"slot_id": "slot-1"`, `"slot_id": " slot-1 "`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := strings.Replace(cancelJSON, tc.old, tc.rep, 1)
			if _, err := DecodeWorkAdmissionEnvelopeJSON([]byte(bad)); err == nil {
				t.Fatalf("%s: expected error", tc.name)
			} else {
				assertQMPCode(t, err, qmpInvalidRequest, http.StatusBadRequest, qmpExitInvalid)
			}
		})
	}
}
