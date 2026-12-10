package waitcutover

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitconsumer"
)

func universeVBeadQual(beadID string, status waitauthority.BeadStatus) *waitauthority.BeadRecord {
	b := defaultQualTaskBead(beadID, status)
	b.RequestedCriteria = []waitauthority.CriterionSpec{
		{
			CriterionID:     "c1",
			CriterionText:   "unit tests pass cleanly",
			CriterionDigest: "sha256:2fe686779ef763ec5ec489ddd687eb044404895b69fb87efa0621d4bbcf8a50e",
		},
		{
			CriterionID:     "c2",
			CriterionText:   "no remaining holds or open obligations",
			CriterionDigest: "sha256:94e162e5f5a0dc93e401d3b53c4dc43269c0a8b8783b5b52809b3e826056a2c7",
		},
	}
	return b
}

func makeCompletePassCriteriaQual(bundleDigest, ctxDigest string) []waitauthority.EvaluatedCriterion {
	return []waitauthority.EvaluatedCriterion{
		{
			CriterionID:                "c1",
			CriterionDigest:            "sha256:2fe686779ef763ec5ec489ddd687eb044404895b69fb87efa0621d4bbcf8a50e",
			Pass:                       true,
			Status:                     "pass",
			EvidenceRef:                "evid:work-0142/rev1/r2/c1",
			EvidenceDigest:             "sha256:4f83e46b154c44871aed0f2804a0197eab3692367f36b7555c6df0bc8b10b92e",
			BoundCriteriaRev:           1,
			BoundEvidenceBundleDigest:  bundleDigest,
			BoundVerifierContextDigest: ctxDigest,
		},
		{
			CriterionID:                "c2",
			CriterionDigest:            "sha256:94e162e5f5a0dc93e401d3b53c4dc43269c0a8b8783b5b52809b3e826056a2c7",
			Pass:                       true,
			Status:                     "pass",
			EvidenceRef:                "evid:work-0142/rev1/r2/c2",
			EvidenceDigest:             "sha256:6c5e5a374726dc8673acc80e153aa4c4bc04e8435400039cb1a2b73200001111",
			BoundCriteriaRev:           1,
			BoundEvidenceBundleDigest:  bundleDigest,
			BoundVerifierContextDigest: ctxDigest,
		},
	}
}

func tierCOpIngress(channelID string) waitauthority.IngressContext {
	return waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "local:operator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		HasRichReadGrant:           true,
		IngressMechanism:           waitauthority.MechOperatorSigner,
		OperatorChannelID:          channelID,
	}
}

// TestV2AuthQual_D1_RefuseIngress qualifies D1/REFUSE-INGRESS:
//  1. Unconditional delegated CLOSE refusal (503 / exit 15 unsupported_authority,
//     delegated_close_disabled, required_gate=D1, exempt_admissions=0, close_admissions=0)
//     across ApplyWait, waitconsumer, real compiled CLI (`job submit --verb CLOSE`,
//     `work submit --verb CLOSE`), T3, T2b, and MCP T0.
//  2. All 5 frozen digest-valid legacy JobVerbClose histories (`G4b-1`..`G4b-4`) & `G7`
//     verified BYTE-FOR-BYTE through real unmodified `GetRunCanonical`/`ListRuns`, plus
//     `run_verb_close_unproven.json`, strict parser literal `"running"` rejection, and
//     zero file/projection mutation after witnessed v2 refusal (`G4c`) & external close.
//  3. Consumable Stage E `cur1.<base64url>` continuation 42 -> 43 + full negative suite
//     through real unmodified `openEventCursor` & `pollEventLogScoped`.
func TestV2AuthQual_D1_RefuseIngress(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T02:22:00Z")

	// Validate G4a golden wire shape.
	g4aVal, perr := waitauthority.StrictParseJSON(loadFixtureBytes(t, "goldens/G4a_delegated_close_refused.json"))
	if perr != nil {
		t.Fatalf("parse G4a: %v", perr)
	}
	validateClosedWireObject(t, "G4a", g4aVal)

	// (1) ApplyWait & waitconsumer delegated CLOSE refusal.
	eng, store, _, clock, _ := newQualEngine(t, waitauthority.CustodyConfig{}, now, universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen))
	snapBefore := store.Snapshot()

	_, perrSubmit := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOpIngress(""), IdempotencyKey: "d1-close-submit",
		RunKind: "verb", Verb: "CLOSE", BeadID: qualBeadID,
	})
	if perrSubmit == nil || perrSubmit.Code != waitauthority.CodeUnsupportedAuthority || perrSubmit.HTTPStatus() != http.StatusServiceUnavailable || perrSubmit.ExitCode() != 15 {
		t.Fatalf("SubmitRun(CLOSE) expected 503/exit 15 unsupported_authority, got %v", perrSubmit)
	}
	detSubmit := errorDetailsMap(t, perrSubmit)
	if detSubmit["reason"] != "delegated_close_disabled" || detSubmit["required_gate"] != "D1" ||
		detSubmit["exempt_admissions"].(float64) != 0 || detSubmit["close_admissions"].(float64) != 0 ||
		detSubmit["task_state"] != "open" {
		t.Fatalf("SubmitRun(CLOSE) details mismatch: %+v", detSubmit)
	}

	_, perrClose := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeDelegated,
		WriterKind: "coordinator", BeadID: qualBeadID,
	})
	if perrClose == nil || perrClose.Code != waitauthority.CodeUnsupportedAuthority {
		t.Fatalf("CloseBead(delegated) expected 503 unsupported_authority, got %v", perrClose)
	}
	detClose := errorDetailsMap(t, perrClose)
	if detClose["reason"] != "delegated_close_disabled" ||
		detClose["required_gate"] != "D1" ||
		detClose["task_state"] != "open" ||
		detClose["exempt_admissions"].(float64) != 0 || detClose["close_admissions"].(float64) != 0 {
		t.Fatalf("CloseBead(delegated) details mismatch: %+v", detClose)
	}

	// Unentitled caller probing delegated CLOSE gets auth-first 403 zero-disclosure.
	_, perrUnauth := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: waitauthority.IngressContext{Authenticated: false},
		IdempotencyKey: "d1-close-unauth", RunKind: "verb", Verb: "CLOSE", BeadID: qualBeadID,
	})
	assertGenericSanitized403(t, perrUnauth)

	// Consumer refuses delegated CLOSE with 0 sink sends.
	consumer := waitconsumer.NewConsumer(eng, 1, clock)
	sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, clock)
	_, perrCons := consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
		Ingress: tierCOpIngress(""),
		Manifest: waitconsumer.EffectManifest{
			BeadID: qualBeadID, BeadIncarnation: 1, TargetID: "run-a-11111111111111111111111111111111",
			Verb: "CLOSE", Kind: "bead.close", Target: qualBeadID, SlotID: "slot-close-1",
			ChildInstanceID: "child-close-1", DecisionID: "dec-3e4f5a6b7c8d", DecisionRev: 1,
			ReceiptID: "rcpt-88aa77bb66cc", Attempt: 1, UseUntil: now.Add(3600 * 1e9), IntentKey: "intent-close-1",
		},
	}, sink)
	if perrCons == nil || perrCons.Code != waitauthority.CodeUnsupportedAuthority || sink.SendCount() != 0 {
		t.Fatalf("consumer delegated CLOSE: err=%v calls=%d, want 503 and 0 sends", perrCons, sink.SendCount())
	}
	if !store.Snapshot().Equal(snapBefore) {
		t.Fatalf("delegated CLOSE attempts must leave store completely unchanged")
	}

	// (2) Real compiled CLI binary: `work submit --verb CLOSE` and `job submit --verb CLOSE`
	//     must both exit 15, emit clean parseable JSON unsupported_authority (reason:
	//     delegated_close_disabled, required_gate: D1, exempt_admissions: 0, close_admissions: 0)
	//     on stdout with empty stderr under --json, and create 0 files under cliState/jobs.
	qmBin := buildQuartermasterBinary(t)
	cliState := t.TempDir()
	cliEnv := append(os.Environ(),
		"QUARTERMASTER_STATE_DIR="+cliState,
		"QUARTERMASTER_LAYER=desk",
	)
	assertDelegatedCloseCLIJSON := func(t *testing.T, label string, args ...string) {
		t.Helper()
		cmd := exec.Command(qmBin, args...)
		cmd.Env = cliEnv
		var stdoutBuf, stderrBuf bytes.Buffer
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		err := cmd.Run()
		exitCode := 0
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("CLI %s exec failed: %v", label, err)
		}
		if exitCode != 15 {
			t.Fatalf("CLI %s exit=%d want 15; stdout=%q stderr=%q", label, exitCode, stdoutBuf.String(), stderrBuf.String())
		}
		if strings.TrimSpace(stderrBuf.String()) != "" {
			t.Fatalf("CLI %s under --json wrote unexpected stderr: %q (stdout=%q)", label, stderrBuf.String(), stdoutBuf.String())
		}
		parsed, perr := waitauthority.StrictParseJSON(bytes.TrimSpace(stdoutBuf.Bytes()))
		if perr != nil {
			t.Fatalf("CLI %s stdout is not strict JSON: %v (stdout=%q)", label, perr, stdoutBuf.String())
		}
		env, ok := parsed.(map[string]any)
		if !ok {
			t.Fatalf("CLI %s stdout JSON is not an object: %T", label, parsed)
		}
		if v, ok := env["v"].(int64); !ok || v != 1 {
			t.Fatalf("CLI %s envelope v=%v (%T) want int64(1)", label, env["v"], env["v"])
		}
		errObj, ok := env["error"].(map[string]any)
		if !ok {
			t.Fatalf("CLI %s missing error object: %+v", label, env)
		}
		if errObj["code"] != string(waitauthority.CodeUnsupportedAuthority) {
			t.Fatalf("CLI %s error.code=%v want unsupported_authority", label, errObj["code"])
		}
		if retryable, ok := errObj["retryable"].(bool); !ok || retryable {
			t.Fatalf("CLI %s error.retryable=%v want false", label, errObj["retryable"])
		}
		det, ok := errObj["details"].(map[string]any)
		if !ok {
			t.Fatalf("CLI %s missing error.details: %+v", label, errObj)
		}
		if det["reason"] != "delegated_close_disabled" || det["required_gate"] != "D1" {
			t.Fatalf("CLI %s details mismatch: %+v", label, det)
		}
		if ea, ok := det["exempt_admissions"].(int64); !ok || ea != 0 {
			t.Fatalf("CLI %s exempt_admissions=%v (%T) want int64(0)", label, det["exempt_admissions"], det["exempt_admissions"])
		}
		if ca, ok := det["close_admissions"].(int64); !ok || ca != 0 {
			t.Fatalf("CLI %s close_admissions=%v (%T) want int64(0)", label, det["close_admissions"], det["close_admissions"])
		}
	}

	t.Run("compiled_cli_work_submit_close", func(t *testing.T) {
		assertDelegatedCloseCLIJSON(
			t,
			"work submit --verb CLOSE --json",
			"work", "submit", "--kind", "verb", "--verb", "CLOSE", "--target", qualBeadID, "--why", "test close refusal", "--key", "qual-cli-close-1", "--json",
		)
	})
	t.Run("compiled_cli_job_submit_close", func(t *testing.T) {
		assertDelegatedCloseCLIJSON(
			t,
			"job submit --verb CLOSE --json",
			"job", "submit", "--verb", "CLOSE", "--why", "test job close refusal", "--key", "qual-job-close-1", "--json", qualBeadID,
		)
		// Non---json job submit --verb CLOSE must also exit 15.
		cmdJobPlain := exec.Command(qmBin, "job", "submit", "--verb", "CLOSE", "--why", "test job close refusal plain", "--key", "qual-job-close-plain-1", qualBeadID)
		cmdJobPlain.Env = cliEnv
		var plainOut, plainErr bytes.Buffer
		cmdJobPlain.Stdout = &plainOut
		cmdJobPlain.Stderr = &plainErr
		errJobPlain := cmdJobPlain.Run()
		plainExit := 0
		if ee, ok := errJobPlain.(*exec.ExitError); ok {
			plainExit = ee.ExitCode()
		} else if errJobPlain != nil {
			t.Fatalf("CLI job submit --verb CLOSE (plain) exec failed: %v", errJobPlain)
		}
		if plainExit != 15 {
			t.Fatalf("CLI job submit --verb CLOSE (plain) exit=%d want 15; stdout=%q stderr=%q", plainExit, plainOut.String(), plainErr.String())
		}
		if entries, rerr := os.ReadDir(filepath.Join(cliState, "jobs")); rerr == nil && len(entries) > 0 {
			t.Fatalf("delegated CLOSE CLI attempts created %d job record(s) under %s/jobs", len(entries), cliState)
		} else if rerr != nil && !os.IsNotExist(rerr) {
			t.Fatalf("ReadDir(%s/jobs): %v", cliState, rerr)
		}
	})

	// (3) Real unmodified GetRunCanonical/ListRuns on all 5 frozen legacy histories + G7 +
	//     run_verb_close_unproven.json + strict parser negative + Stage E cur1 42->43 continuation & negatives.
	t.Run("legacy_histories_and_stage_e", func(t *testing.T) {
		runRootBridge(t, "TestV2AuthBridge_LegacyHistoriesAndStageE", nil)
	})
}

// TestV2AuthQual_D1_Writers qualifies D1/WRITERS:
// Direct storage-owner close-writer exclusions across ALL 5 active statuses
// (`open`, `in_progress`, `blocked`, `needs_me`, `paused`): raw SQL, raw `bd close`,
// `bd-proxy close`, `verify.go --act`, `orphanfinish.go`, `reviewloop.go`/`council.go`
// targeting ordinary `kind == "task"`, maintenance scripts, stale binary, and external
// close while `JobVerbClose` exists (0 synthetic `succeeded`).
func TestV2AuthQual_D1_Writers(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T02:27:00Z")

	if len(waitauthority.ActiveBeadStatuses) != 5 {
		t.Fatalf("expected 5 active statuses, got %v", waitauthority.ActiveBeadStatuses)
	}
	excludedWriters := []string{
		"raw_sql", "bd_close", "bd_proxy", "verify", "orphanfinish",
		"ticker", "stale_binary", "maintenance", "job",
	}

	for _, st := range waitauthority.ActiveBeadStatuses {
		// Direct non-closed -> closed transition without ApplyWait stamp fails closed.
		if perr := waitauthority.ValidateDirectStatusTransition(st, waitauthority.BeadStatusClosed, false); perr == nil || perr.Code != waitauthority.CodeNotAuthorized {
			t.Fatalf("status=%s ValidateDirectStatusTransition without stamp expected 403, got %v", st, perr)
		}

		eng, store, _, _, _ := newQualEngine(t, waitauthority.CustodyConfig{}, now, universeVBeadQual(qualBeadID, st))
		snapBefore := store.Snapshot()

		for _, w := range excludedWriters {
			perr := waitconsumer.RefuseExcludedCloseWriter(ctx, eng, 1, tierCOpIngress(""), w, qualBeadID, "unauthorized direct close")
			if perr == nil {
				t.Fatalf("status=%s excluded writer %q admitted close!", st, w)
			}
		}

		// reviewloop / council targeting ordinary kind=="task" bead MUST refuse.
		artDigest := waitconsumer.ComputeFrozenArtifactDigest([]byte("frozen-review-artifact"))
		for _, helperWriter := range []string{"reviewloop", "council"} {
			if _, perr := waitconsumer.CloseTypedHelper(ctx, eng, 1, tierCOpIngress(""), helperWriter, qualBeadID, "wrong kind", artDigest); perr == nil || perr.Code != waitauthority.CodeNotAuthorized {
				t.Fatalf("status=%s helper %q on ordinary task expected 403, got %v", st, helperWriter, perr)
			}
		}
		// SQL-backed storage: raw UPDATE/INSERT into closed outside ApplyWait is
		// rejected by the storage close gate itself.
		if probe, ok := store.(qualRawSQLProbe); ok {
			for attempt, err := range probe.rawSQLCloseAttempts(qualBeadID) {
				if err == nil {
					t.Fatalf("status=%s raw SQL close bypass %s succeeded", st, attempt)
				}
			}
		}
		if !store.Snapshot().Equal(snapBefore) {
			t.Fatalf("status=%s excluded writers mutated store", st)
		}
	}

	// Positive control: reviewloop / council succeed ONLY on typed helper sub-beads
	// with verified frozen artifact SHA-256 and clean holds / zero RUN:.
	for _, tc := range []struct {
		writer string
		kind   waitauthority.BeadKind
	}{
		{"reviewloop", waitauthority.BeadKindInternalReviewHelper},
		{"council", waitauthority.BeadKindInternalCouncilHelper},
	} {
		helperBead := defaultQualTaskBead("helper-01", waitauthority.BeadStatusInProgress)
		helperBead.Kind = tc.kind
		eng, store, _, _, _ := newQualEngine(t, waitauthority.CustodyConfig{}, now, helperBead)
		artDigest := waitconsumer.ComputeFrozenArtifactDigest([]byte("verified-helper-artifact-" + tc.writer))

		// Pending RUN: blocks even typed helper close.
		if _, perr := eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), ObligationID: "obl-777777777777",
			BeadID: "helper-01", Issuer: "worker", TargetRef: "run-a-11111111111111111111111111111111",
			CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("hold-helper")),
		}); perr != nil {
			t.Fatalf("RegisterObligation: %v", perr)
		}
		if _, perr := waitconsumer.CloseTypedHelper(ctx, eng, 1, tierCOpIngress(""), tc.writer, "helper-01", "done", artDigest); perr == nil || perr.Code != waitauthority.CodePendingObligation {
			t.Fatalf("typed helper %s with pending RUN expected 409 pending_obligation, got %v", tc.writer, perr)
		}

		// Clean typed helper bead closes cleanly via ApplyWait.
		helperClean := defaultQualTaskBead("helper-clean", waitauthority.BeadStatusInProgress)
		helperClean.Kind = tc.kind
		eng2, store2, _, _, _ := newQualEngine(t, waitauthority.CustodyConfig{}, now, helperClean)
		resp, perr := waitconsumer.CloseTypedHelper(ctx, eng2, 1, tierCOpIngress(""), tc.writer, "helper-clean", "verified artifact", artDigest)
		if perr != nil || resp == nil || store2.Snapshot().Beads["helper-clean"].Status != waitauthority.BeadStatusClosed {
			t.Fatalf("clean typed helper %s close failed: resp=%+v err=%v", tc.writer, resp, perr)
		}
		if store.Snapshot().Beads["helper-01"].Status == waitauthority.BeadStatusClosed {
			t.Fatalf("held helper-01 closed unexpectedly")
		}
	}

	// Root-package real writer exclusions (beads_authority SQL triggers, bdproxy, verify, orphanfinish,
	// reviewloop, council, and job.go no synthetic "already closed" succeeded).
	runRootBridge(t, "TestV2AuthBridge_WritersAndH1Consumers", nil)
}

// TestV2AuthQual_D1_NonDelegatedOp qualifies D1/NON-DELEGATED-OP:
// Paired comparison on clean work-0142 acknowledging real prior failure vrd-1100aa:
// (a) non-exec local worker -> 0 closes, protected_lookups==0 across open/closed/held/absent,
//
//	byte-identical sanitized 403 (G6b), store_after==store_before;
//
// (b) positively established separate-custody operator channel (Mech 1A canonical sorted-key
//
//	JSON rejecting raw concat/alt keys/cross-scope, plus Mech 1B separate-UID SO_PEERCRED)
//	on single close (G6c) and 2-bead bulk/GC close requiring 2 distinct per-bead nonces;
//
// (c) indistinguishable single-UID mode -> 503 unsupported_authority (G6a), protected_lookups==0;
// (d) holds / pending RUN: / open Q / capability transfer refused (0 closes/transfers, RUN intact).
func TestV2AuthQual_D1_NonDelegatedOp(t *testing.T) {
	ctx := context.Background()
	ks := newQualKeySet()
	tIssue := mustParseTime(t, "2026-12-06T02:32:00Z")
	tCommit := mustParseTime(t, "2026-12-06T02:33:00Z")

	// Validate frozen G6a/G6b/G6c goldens.
	for _, rel := range []string{
		"goldens/G6a_human_eval_unprovisioned.json",
		"goldens/G6b_sanitized_not_authorized.json",
		"goldens/G6c_direct_local_human_eval.json",
	} {
		v, perr := waitauthority.StrictParseJSON(loadFixtureBytes(t, rel))
		if perr != nil {
			t.Fatalf("parse %s: %v", rel, perr)
		}
		validateClosedWireObject(t, rel, v)
	}

	// Helper to drive a REAL prior substantive verifier failure vrd-1100aa (ZERO seeded flags!).
	recordRealFailure := func(t *testing.T, eng *waitauthority.Engine, bead *waitauthority.BeadRecord) {
		t.Helper()
		_, perr := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
			WriterKind: "worker", BeadID: bead.BeadID, AutonomyLevel: 5,
			CandidateVerdict: &waitauthority.CandidateVerdictInput{
				VerdictID:                     "vrd-1100aa",
				Backend:                       "agy",
				Mode:                          "live-readonly",
				Verdict:                       "fail",
				EvaluatedDeliverableDigest:    bead.DeliverableDigest,
				EvaluatedEvidenceBundleDigest: bead.EvidenceBundleDigest,
				VerifierContextDigest:         bead.VerifierContextHash,
				EvaluatedAt:                   mustParseTime(t, "2026-12-06T02:27:00Z"),
				EvaluatedCriteria: []waitauthority.EvaluatedCriterion{
					{
						CriterionID: "c1", CriterionDigest: bead.RequestedCriteria[0].CriterionDigest,
						Pass: true, Status: "pass", EvidenceRef: "evid:r1/c1",
						EvidenceDigest:             "sha256:4f83e46b154c44871aed0f2804a0197eab3692367f36b7555c6df0bc8b10b92e",
						BoundCriteriaRev:           1,
						BoundEvidenceBundleDigest:  bead.EvidenceBundleDigest,
						BoundVerifierContextDigest: bead.VerifierContextHash,
					},
					{
						CriterionID: "c2", CriterionDigest: bead.RequestedCriteria[1].CriterionDigest,
						Pass: false, Status: "fail", EvidenceRef: "evid:r1/c2",
						EvidenceDigest:             "sha256:6c5e5a374726dc8673acc80e153aa4c4bc04e8435400039cb1a2b73200001111",
						BoundCriteriaRev:           1,
						BoundEvidenceBundleDigest:  bead.EvidenceBundleDigest,
						BoundVerifierContextDigest: bead.VerifierContextHash,
					},
				},
			},
		})
		if perr == nil || perr.Code != waitauthority.CodeCloseUnproven {
			t.Fatalf("real Round-1 fail expected 409 close_unproven, got %v", perr)
		}
	}

	// (c) Indistinguishable single-UID mode -> Path 1 disabled fail-closed 503 (G6a), protected_lookups==0.
	t.Run("unprovisioned_single_uid_G6a_and_auth_first_403", func(t *testing.T) {
		eng, store, _, _, _ := newQualEngine(t, waitauthority.CustodyConfig{}, tIssue, universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen))
		snapBefore := store.Snapshot()
		store.ResetProtectedLookups()

		// Authenticated local caller on unprovisioned host gets pre-lookup zero-bead-state 503 matching G6a!
		_, perr503 := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: waitauthority.IngressContext{
				Authenticated: true, PrincipalID: "local:operator", LookupEntitled: true, OperatorDiagnosticEntitled: true,
			},
			Mode: waitauthority.CloseModeDirectHumanEval, WriterKind: "operator", BeadID: qualBeadID,
		})
		if perr503 == nil || perr503.Code != waitauthority.CodeUnsupportedAuthority || perr503.HTTPStatus() != http.StatusServiceUnavailable {
			t.Fatalf("unprovisioned single-UID expected 503 unsupported_authority, got %v", perr503)
		}
		if store.TotalProtectedLookups() != 0 || !store.Snapshot().Equal(snapBefore) {
			t.Fatalf("G6a must perform 0 protected lookups and 0 mutations (lookups=%d)", store.TotalProtectedLookups())
		}
		if perr503.Details["close_path"] != "human_evaluated" || perr503.Details["operation_scope"] != "human_eval" ||
			perr503.Details["reason"] != "operator_provenance_unverified" {
			t.Fatalf("G6a details mismatch: %+v", perr503.Details)
		}

		// Unauthenticated / foreign caller on unprovisioned host STILL fails 403 FIRST!
		store.ResetProtectedLookups()
		_, perr403 := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: waitauthority.IngressContext{Authenticated: false},
			Mode: waitauthority.CloseModeDirectHumanEval, WriterKind: "operator", BeadID: qualBeadID,
		})
		assertGenericSanitized403(t, perr403)
		if store.TotalProtectedLookups() != 0 {
			t.Fatalf("unauthenticated caller expected 0 lookups, got %d", store.TotalProtectedLookups())
		}
	})

	// (a) Non-exec local worker across open, closed, held, and absent beads -> byte-identical 403 (G6b), 0 lookups!
	t.Run("non_exec_local_worker_zero_disclosure_across_4_states", func(t *testing.T) {
		bOpen := universeVBeadQual("work-open", waitauthority.BeadStatusOpen)
		bClosed := universeVBeadQual("work-closed", waitauthority.BeadStatusClosed)
		bHeld := universeVBeadQual("work-held", waitauthority.BeadStatusOpen)
		bHeld.Holds = []waitauthority.HoldRecord{{Kind: "manual_hold", Reason: "hold active", CreatedAt: tCommit}}

		eng, store, _, _, _ := newQualEngine(t, newMechACustody(ks), tCommit, bOpen, bClosed, bHeld)
		snapBefore := store.Snapshot()
		workerIngress := waitauthority.IngressContext{
			Authenticated: true, PrincipalID: "worker:local-non-exec", LookupEntitled: false,
		}
		for _, target := range []string{"work-open", "work-closed", "work-held", "work-absent-9999"} {
			store.ResetProtectedLookups()
			_, perr := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
				FenceTerm: 1, Ingress: workerIngress, Mode: waitauthority.CloseModeDirectHumanEval,
				WriterKind: "operator", BeadID: target,
			})
			assertGenericSanitized403(t, perr)
			if store.TotalProtectedLookups() != 0 {
				t.Fatalf("worker target=%s performed %d lookups, want 0", target, store.TotalProtectedLookups())
			}
		}
		if !store.Snapshot().Equal(snapBefore) {
			t.Fatalf("non-exec worker close attempts mutated store")
		}
	})

	// (b) Positively established separate-custody operator channel (Mech 1A G6c + 2-bead bulk requiring 2 distinct nonces)
	//     and (d) holds/RUN/open Q refusals.
	t.Run("separate_custody_G6c_bulk_per_bead_nonces_and_holds", func(t *testing.T) {
		b1 := universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen)
		b2 := universeVBeadQual("work-0143", waitauthority.BeadStatusOpen)
		eng, store, _, clock, _ := newQualEngine(t, newMechACustody(ks), mustParseTime(t, "2026-12-06T02:27:00Z"), b1, b2)
		recordRealFailure(t, eng, b1)

		clock.Set(tIssue)
		opEvalIngress := tierCOpIngress("op-eval-signer-key-1")
		chg1, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Scope: waitauthority.ScopeHumanEval,
			ChallengeIDHint: "chg-778899aabbcc", NonceHint: "eval-nonce-v10-universe-v-01",
			BeadID: qualBeadID, PriorFailuresAcknowledged: []string{"vrd-1100aa"},
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(eval b1): %v", perr)
		}
		chg2, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Scope: waitauthority.ScopeHumanEval,
			ChallengeIDHint: "chg-778899aabbc2", NonceHint: "eval-nonce-v10-universe-v-02",
			BeadID: "work-0143", PriorFailuresAcknowledged: []string{},
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(eval b2): %v", perr)
		}

		priorDig, _, perr := waitauthority.ComputePriorFailuresAcknowledgedDigest([]string{"vrd-1100aa"})
		if perr != nil {
			t.Fatalf("ComputePriorFailuresAcknowledgedDigest: %v", perr)
		}
		pre1, perr := (waitauthority.HumanEvalSigningInput{
			BeadID: qualBeadID, BeadIncarnation: 1,
			CriteriaDigest: b1.CriteriaDigest, CriteriaRev: 1,
			EvalChallengeID: chg1.ChallengeID, EvalNonce: chg1.Nonce,
			EvaluatedDeliverableDigest: b1.DeliverableDigest, EvaluatedEvidenceBundleDigest: b1.EvidenceBundleDigest,
			ExpiresAt: "2026-12-06T02:37:00Z", HistoryLineage: qualInstallID, InstallationID: qualInstallID,
			IssuedAt: "2026-12-06T02:32:00Z", OperatorChannelID: "op-eval-signer-key-1",
			PriorFailuresAcknowledgedDigest: priorDig,
		}).ValidateAndBuildPreimage()
		if perr != nil {
			t.Fatalf("HumanEvalSigningInput(G6c): %v", perr)
		}
		if len(pre1) != 788 || waitauthority.SHA256Digest(pre1) != "sha256:c705afcabd5607166c7894ca8e077f3eeac5ac5344e291a381b469ff254dfdcc" {
			t.Fatalf("G6c preimage mismatch: len=%d dig=%s", len(pre1), waitauthority.SHA256Digest(pre1))
		}
		sig1 := signEd25519(ks.evalPriv, pre1)

		// Cross-scope key (op-signer-key-1 for human_choice used on human_eval) MUST refuse!
		clock.Set(tCommit)
		if _, perrCross := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"), Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: qualBeadID, EvalChallengeID: chg1.ChallengeID, EvalNonce: chg1.Nonce,
			PriorFailuresAcknowledged:  []string{"vrd-1100aa"},
			EvaluatedDeliverableDigest: b1.DeliverableDigest, EvaluatedEvidenceBundleDigest: b1.EvidenceBundleDigest,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: signEd25519(ks.choicePriv, pre1),
			},
		}); perrCross == nil || perrCross.Code != waitauthority.CodeNotAuthorized {
			t.Fatalf("cross-scope key on human_eval expected 403, got %v", perrCross)
		}

		// Commit bead 1 with valid G6c proof -> closes cleanly matching G6c golden invariants!
		resp1, perr := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: qualBeadID, EvalChallengeID: chg1.ChallengeID, EvalNonce: chg1.Nonce,
			PriorFailuresAcknowledged:  []string{"vrd-1100aa"},
			EvaluatedDeliverableDigest: b1.DeliverableDigest, EvaluatedEvidenceBundleDigest: b1.EvidenceBundleDigest,
			AttestationIDHint: "rcpt-55dd44ee33ff",
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: sig1,
			},
		})
		if perr != nil {
			t.Fatalf("G6c CloseBead failed: %v", perr)
		}
		rec1 := resp1.StoredRecord.(waitauthority.DirectHumanEvalCloseRecord)
		if rec1.TaskState != waitauthority.BeadStatusClosed || rec1.CloseAdmissions != 1 || rec1.ExemptAdmissions != 0 ||
			rec1.Authorization.Mode != waitauthority.AuthModeOperatorAttested ||
			rec1.CloseProof.Verifier != waitauthority.VerifierNotRun ||
			rec1.CloseProof.HumanEvaluation == nil ||
			!slices.Equal(rec1.CloseProof.HumanEvaluation.PriorFailuresAcknowledged, []string{"vrd-1100aa"}) {
			t.Fatalf("G6c commit record mismatch: %+v", rec1)
		}

		// Replaying bead 1's spent nonce on bead 1 refuses 409 nonce_spent, and attempting
		// to transfer bead 1's capability/nonce to bead 2 refuses 403 not_authorized (per-bead non-transferable)!
		_, perrReplay1 := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: qualBeadID, EvalChallengeID: chg1.ChallengeID, EvalNonce: chg1.Nonce,
			PriorFailuresAcknowledged:  []string{"vrd-1100aa"},
			EvaluatedDeliverableDigest: b1.DeliverableDigest, EvaluatedEvidenceBundleDigest: b1.EvidenceBundleDigest,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: sig1,
			},
		})
		if perrReplay1 == nil || perrReplay1.Code != waitauthority.CodeNonceSpent {
			t.Fatalf("replaying bead 1 spent nonce expected 409 nonce_spent, got %v", perrReplay1)
		}
		_, perrReuse := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: "work-0143", EvalChallengeID: chg1.ChallengeID, EvalNonce: chg1.Nonce,
			PriorFailuresAcknowledged:  []string{},
			EvaluatedDeliverableDigest: b2.DeliverableDigest, EvaluatedEvidenceBundleDigest: b2.EvidenceBundleDigest,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: sig1,
			},
		})
		if perrReuse == nil || (perrReuse.Code != waitauthority.CodeNotAuthorized && perrReuse.Code != waitauthority.CodeNonceSpent) {
			t.Fatalf("reusing bead 1 capability on bead 2 expected 403/409 refusal, got %v", perrReuse)
		}

		// Bead 2 requires its OWN distinct per-bead signed capability (chg2)!
		emptyPriorDig, _, _ := waitauthority.ComputePriorFailuresAcknowledgedDigest(nil)
		pre2, perr := (waitauthority.HumanEvalSigningInput{
			BeadID: "work-0143", BeadIncarnation: 1,
			CriteriaDigest: b2.CriteriaDigest, CriteriaRev: 1,
			EvalChallengeID: chg2.ChallengeID, EvalNonce: chg2.Nonce,
			EvaluatedDeliverableDigest: b2.DeliverableDigest, EvaluatedEvidenceBundleDigest: b2.EvidenceBundleDigest,
			ExpiresAt: "2026-12-06T02:37:00Z", HistoryLineage: qualInstallID, InstallationID: qualInstallID,
			IssuedAt: "2026-12-06T02:32:00Z", OperatorChannelID: "op-eval-signer-key-1",
			PriorFailuresAcknowledgedDigest: emptyPriorDig,
		}).ValidateAndBuildPreimage()
		if perr != nil {
			t.Fatalf("HumanEvalSigningInput(b2): %v", perr)
		}
		if _, perr2 := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: "work-0143", EvalChallengeID: chg2.ChallengeID, EvalNonce: chg2.Nonce,
			PriorFailuresAcknowledged:  []string{},
			EvaluatedDeliverableDigest: b2.DeliverableDigest, EvaluatedEvidenceBundleDigest: b2.EvidenceBundleDigest,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: signEd25519(ks.evalPriv, pre2),
			},
		}); perr2 != nil {
			t.Fatalf("bead 2 distinct per-bead capability failed: %v", perr2)
		}
		if store.Snapshot().Beads["work-0143"].Status != waitauthority.BeadStatusClosed {
			t.Fatalf("bead 2 should be closed")
		}

		// (d) Pending RUN: refuses human_evaluated close with 409 pending_obligation and leaves RUN intact.
		bRun := universeVBeadQual("work-with-run", waitauthority.BeadStatusOpen)
		engR, storeR, _, _, _ := newQualEngine(t, newMechACustody(ks), tIssue, bRun)
		if _, perr := engR.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), ObligationID: "obl-112233445566",
			BeadID: "work-with-run", Issuer: "worker", TargetRef: "run-a-11111111111111111111111111111111",
			CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("must-run-first")),
		}); perr != nil {
			t.Fatalf("RegisterObligation: %v", perr)
		}
		chgR, perr := engR.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Scope: waitauthority.ScopeHumanEval,
			ChallengeIDHint: "chg-778899aabbc3", NonceHint: "eval-nonce-run-block",
			BeadID: "work-with-run",
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(work-with-run): %v", perr)
		}
		preR, _ := (waitauthority.HumanEvalSigningInput{
			BeadID: "work-with-run", BeadIncarnation: 1,
			CriteriaDigest: bRun.CriteriaDigest, CriteriaRev: 1,
			EvalChallengeID: chgR.ChallengeID, EvalNonce: chgR.Nonce,
			EvaluatedDeliverableDigest: bRun.DeliverableDigest, EvaluatedEvidenceBundleDigest: bRun.EvidenceBundleDigest,
			ExpiresAt: "2026-12-06T02:37:00Z", HistoryLineage: qualInstallID, InstallationID: qualInstallID,
			IssuedAt: "2026-12-06T02:32:00Z", OperatorChannelID: "op-eval-signer-key-1",
			PriorFailuresAcknowledgedDigest: emptyPriorDig,
		}).ValidateAndBuildPreimage()
		if _, perrBlock := engR.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: "work-with-run", EvalChallengeID: chgR.ChallengeID, EvalNonce: chgR.Nonce,
			EvaluatedDeliverableDigest: bRun.DeliverableDigest, EvaluatedEvidenceBundleDigest: bRun.EvidenceBundleDigest,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: signEd25519(ks.evalPriv, preR),
			},
		}); perrBlock == nil || perrBlock.Code != waitauthority.CodePendingObligation {
			t.Fatalf("human_eval with pending RUN expected 409 pending_obligation, got %v", perrBlock)
		}
		if storeR.Snapshot().Beads["work-with-run"].Status != waitauthority.BeadStatusOpen ||
			!slices.Equal(storeR.Snapshot().PendingObligationsForBead("work-with-run"), []string{"obl-112233445566"}) {
			t.Fatalf("pending RUN or open status damaged on refusal")
		}

		// Active hold refuses human_evaluated close with 409 invalid_transition (active_hold_present) and leaves hold & status intact.
		bHeldClose := universeVBeadQual("work-with-hold", waitauthority.BeadStatusOpen)
		bHeldClose.Holds = []waitauthority.HoldRecord{{Kind: "manual_hold", Reason: "operator hold active", CreatedAt: tIssue}}
		engH, storeH, _, clockH, _ := newQualEngine(t, newMechACustody(ks), tIssue, bHeldClose)
		chgH, perr := engH.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Scope: waitauthority.ScopeHumanEval,
			ChallengeIDHint: "chg-778899aabbc4", NonceHint: "eval-nonce-hold-block",
			BeadID: "work-with-hold",
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(work-with-hold): %v", perr)
		}
		preH, _ := (waitauthority.HumanEvalSigningInput{
			BeadID: "work-with-hold", BeadIncarnation: 1,
			CriteriaDigest: bHeldClose.CriteriaDigest, CriteriaRev: 1,
			EvalChallengeID: chgH.ChallengeID, EvalNonce: chgH.Nonce,
			EvaluatedDeliverableDigest: bHeldClose.DeliverableDigest, EvaluatedEvidenceBundleDigest: bHeldClose.EvidenceBundleDigest,
			ExpiresAt: "2026-12-06T02:37:00Z", HistoryLineage: qualInstallID, InstallationID: qualInstallID,
			IssuedAt: "2026-12-06T02:32:00Z", OperatorChannelID: "op-eval-signer-key-1",
			PriorFailuresAcknowledgedDigest: emptyPriorDig,
		}).ValidateAndBuildPreimage()
		clockH.Set(tCommit)
		if _, perrHold := engH.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: "work-with-hold", EvalChallengeID: chgH.ChallengeID, EvalNonce: chgH.Nonce,
			EvaluatedDeliverableDigest: bHeldClose.DeliverableDigest, EvaluatedEvidenceBundleDigest: bHeldClose.EvidenceBundleDigest,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: signEd25519(ks.evalPriv, preH),
			},
		}); perrHold == nil || perrHold.Code != waitauthority.CodeInvalidTransition || errorDetailsMap(t, perrHold)["reason"] != "active_hold_present" {
			t.Fatalf("human_eval with active hold expected 409 active_hold_present, got %v", perrHold)
		}
		if got := storeH.Snapshot().Beads["work-with-hold"]; got.Status != waitauthority.BeadStatusOpen || len(got.Holds) != 1 {
			t.Fatalf("active hold or open status damaged on refusal: %+v", got)
		}

		// Open Q refuses human_evaluated close with 409 invalid_transition (open_decision_present) and leaves Q & status intact.
		bOpenQ := universeVBeadQual("work-with-openq", waitauthority.BeadStatusOpen)
		engQ, storeQ, _, clockQ, _ := newQualEngine(t, newMechACustody(ks), tIssue, bOpenQ)
		openQRunID := "run-a-11111111111111111111111111111111"
		openQExp := mustParseTime(t, "2026-12-06T12:00:00Z")
		if _, perr := engQ.SubmitRun(ctx, waitauthority.SubmitRunRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), IdempotencyKey: "sub-" + openQRunID,
			RunKind: "verb", Verb: "MERGE", BeadID: "work-with-openq", HeadSHA: qualHeadSHA,
			RunIDHint: openQRunID,
		}); perr != nil {
			t.Fatalf("SubmitRun(work-with-openq): %v", perr)
		}
		if _, perr := engQ.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), DecisionID: "dec-000000000021", Rev: 1,
			BeadID: "work-with-openq", TargetRef: openQRunID, TargetAttempt: 1, OwnedByTargetID: openQRunID,
			AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
			ExpiresAt:  &openQExp, AbsoluteUseUntilCap: &openQExp,
			OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
		}); perr != nil {
			t.Fatalf("PublishDecision(work-with-openq): %v", perr)
		}
		chgQ, perr := engQ.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Scope: waitauthority.ScopeHumanEval,
			ChallengeIDHint: "chg-778899aabbc5", NonceHint: "eval-nonce-openq-block",
			BeadID: "work-with-openq",
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(work-with-openq): %v", perr)
		}
		preQ, _ := (waitauthority.HumanEvalSigningInput{
			BeadID: "work-with-openq", BeadIncarnation: 1,
			CriteriaDigest: bOpenQ.CriteriaDigest, CriteriaRev: 1,
			EvalChallengeID: chgQ.ChallengeID, EvalNonce: chgQ.Nonce,
			EvaluatedDeliverableDigest: bOpenQ.DeliverableDigest, EvaluatedEvidenceBundleDigest: bOpenQ.EvidenceBundleDigest,
			ExpiresAt: "2026-12-06T02:37:00Z", HistoryLineage: qualInstallID, InstallationID: qualInstallID,
			IssuedAt: "2026-12-06T02:32:00Z", OperatorChannelID: "op-eval-signer-key-1",
			PriorFailuresAcknowledgedDigest: emptyPriorDig,
		}).ValidateAndBuildPreimage()
		clockQ.Set(tCommit)
		if _, perrQ := engQ.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: opEvalIngress, Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: "work-with-openq", EvalChallengeID: chgQ.ChallengeID, EvalNonce: chgQ.Nonce,
			EvaluatedDeliverableDigest: bOpenQ.DeliverableDigest, EvaluatedEvidenceBundleDigest: bOpenQ.EvidenceBundleDigest,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: signEd25519(ks.evalPriv, preQ),
			},
		}); perrQ == nil || perrQ.Code != waitauthority.CodeInvalidTransition || errorDetailsMap(t, perrQ)["reason"] != "open_decision_present" {
			t.Fatalf("human_eval with open Q expected 409 open_decision_present, got %v", perrQ)
		}
		snapQ := storeQ.Snapshot()
		if snapQ.Beads["work-with-openq"].Status != waitauthority.BeadStatusOpen ||
			snapQ.Decisions[waitauthority.DecisionKey("dec-000000000021", 1)] == nil ||
			snapQ.Decisions[waitauthority.DecisionKey("dec-000000000021", 1)].State != waitauthority.DecisionOpen {
			t.Fatalf("open Q or bead status damaged on refusal")
		}
	})

	// (b-2) Mechanism 1B separate-UID SO_PEERCRED operator socket custody for human_eval:
	// exercises real kernel SO_PEERCRED read, refuses worker UID with 0 protected lookups,
	// and closes cleanly on the operator UID socket with per-bead challenge/nonce.
	t.Run("mechanism_1B_so_peercred_human_eval_custody", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("", "qm-eval-b1-*")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "op-eval.sock")
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
		if err != nil {
			t.Fatalf("ListenUnix: %v", err)
		}
		defer func() { _ = ln.Close() }()
		if err := os.Chmod(sockPath, 0o600); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		credCh := make(chan waitauthority.PeerCred, 1)
		go func() {
			c, aerr := ln.AcceptUnix()
			if aerr != nil {
				return
			}
			defer func() { _ = c.Close() }()
			if cred, cerr := waitauthority.ReadUnixPeerCred(c); cerr == nil {
				credCh <- cred
			}
		}()
		cli, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sockPath, Net: "unix"})
		if err != nil {
			t.Fatalf("DialUnix: %v", err)
		}
		_ = cli.Close()
		gotCred := <-credCh
		if gotCred.UID != uint32(os.Getuid()) || gotCred.PID <= 0 {
			t.Fatalf("SO_PEERCRED mismatch: %+v want uid=%d", gotCred, os.Getuid())
		}

		bEvalB1 := universeVBeadQual("work-b1-eval", waitauthority.BeadStatusOpen)
		engB1, storeB1, _, clockB1, _ := newQualEngine(t, newB1OnlyCustody(), tIssue, bEvalB1)

		// Worker UID over operator socket MUST fail pre-lookup with generic 403 and 0 protected lookups.
		workerB1Ingress := waitauthority.IngressContext{
			Authenticated: true, PrincipalID: "worker:uid-2001", LookupEntitled: false,
			IngressMechanism: waitauthority.MechOperatorSocket, SocketScope: waitauthority.ScopeHumanEval,
			SocketMode: 0o600, HasKernelPeerCred: true, KernelPeerUID: 2001,
		}
		storeB1.ResetProtectedLookups()
		if _, perrW := engB1.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: workerB1Ingress, Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: "work-b1-eval",
		}); perrW == nil {
			t.Fatalf("worker UID on Mechanism 1B human_eval unexpectedly succeeded")
		} else {
			assertGenericSanitized403(t, perrW)
		}
		if storeB1.TotalProtectedLookups() != 0 {
			t.Fatalf("worker UID B1 lookup count=%d want 0", storeB1.TotalProtectedLookups())
		}

		// Operator UID 1000 over dedicated 0600 human_eval socket commits cleanly.
		opB1Ingress := waitauthority.IngressContext{
			Authenticated: true, PrincipalID: "operator:uid-1000", LookupEntitled: true,
			OperatorDiagnosticEntitled: true, HasRichReadGrant: true,
			IngressMechanism: waitauthority.MechOperatorSocket, SocketScope: waitauthority.ScopeHumanEval,
			SocketMode: 0o600, HasKernelPeerCred: true, KernelPeerUID: 1000,
		}
		chgB1, perr := engB1.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: opB1Ingress, Scope: waitauthority.ScopeHumanEval,
			ChallengeIDHint: "chg-b1e0a1000001", NonceHint: "eval-b1-nonce-0001",
			BeadID: "work-b1-eval",
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(B1 human_eval): %v", perr)
		}
		clockB1.Set(tCommit)
		respB1, perr := engB1.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: opB1Ingress, Mode: waitauthority.CloseModeDirectHumanEval,
			WriterKind: "operator", BeadID: "work-b1-eval", EvalChallengeID: chgB1.ChallengeID, EvalNonce: chgB1.Nonce,
			EvaluatedDeliverableDigest: bEvalB1.DeliverableDigest, EvaluatedEvidenceBundleDigest: bEvalB1.EvidenceBundleDigest,
		})
		if perr != nil {
			t.Fatalf("CloseBead(B1 human_eval) failed: %v", perr)
		}
		recB1 := respB1.StoredRecord.(waitauthority.DirectHumanEvalCloseRecord)
		if recB1.TaskState != waitauthority.BeadStatusClosed || recB1.CloseAdmissions != 1 || recB1.ExemptAdmissions != 0 ||
			storeB1.Snapshot().Beads["work-b1-eval"].Status != waitauthority.BeadStatusClosed {
			t.Fatalf("B1 human_eval close mismatch: %+v", recB1)
		}
	})
}

// TestV2AuthQual_D1_StandaloneVerifier qualifies D1/STANDALONE-VERIFIER:
// ZERO seeded verifier flags! Every failure round & repair history is driven
// from real prior failed verifier runs against ApplyWait AND real unmodified
// accept.go / accept_pi.go across ALL backends (agy, claude, pi, custom).
func TestV2AuthQual_D1_StandaloneVerifier(t *testing.T) {
	ctx := context.Background()
	t0227 := mustParseTime(t, "2026-12-06T02:27:00Z")
	t0228 := mustParseTime(t, "2026-12-06T02:28:00Z")
	t0229 := mustParseTime(t, "2026-12-06T02:29:00Z")
	t032759 := mustParseTime(t, "2026-12-06T03:27:59Z")
	t032800 := mustParseTime(t, "2026-12-06T03:28:00Z")

	// Validate frozen G5a/G5b/G5c goldens.
	for _, rel := range []string{
		"goldens/G5a_verifier_exact_expiry.json",
		"goldens/G5b_verifier_incomplete_coverage.json",
		"goldens/G5c_standalone_verifier_close.json",
	} {
		v, perr := waitauthority.StrictParseJSON(loadFixtureBytes(t, rel))
		if perr != nil {
			t.Fatalf("parse %s: %v", rel, perr)
		}
		validateClosedWireObject(t, rel, v)
	}

	priorBundle := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	repairedBundle := "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e"

	// (1) Across agy, claude, and pi on ApplyWait:
	//     all 3 candidate-PASS coverage negatives spend 0 rounds, store 0 passes, admit 0 closes;
	//     genuine complete Round-1 FAIL increments consecutive_fails to 1;
	//     repaired bundle complete 2-of-2 PASS closes cleanly (G5c) and exact equality 03:28:00Z refuses with verifier:"not_run" (G5a).
	for _, backend := range []string{"agy", "claude", "pi"} {
		t.Run("applywait_backend_"+backend, func(t *testing.T) {
			b := universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen)
			b.EvidenceBundleDigest = priorBundle
			ctxDig := b.VerifierContextHash
			eng, store, _, clock, _ := newQualEngine(t, waitauthority.CustodyConfig{}, t0227, b)

			// (1a) Incomplete 1-of-2 [c1]
			// (1b) Duplicate [c1, c1]
			// (1c) Substituted criterion digest / empty evidence_digest
			c1 := makeCompletePassCriteriaQual(priorBundle, ctxDig)[0]
			cBad := makeCompletePassCriteriaQual(priorBundle, ctxDig)[1]
			cBad.EvidenceDigest = ""
			negatives := []struct {
				name       string
				criteria   []waitauthority.EvaluatedCriterion
				wantReason string
			}{
				{"incomplete_1_of_2", []waitauthority.EvaluatedCriterion{c1}, "incomplete_criterion_coverage"},
				{"duplicate_c1_c1", []waitauthority.EvaluatedCriterion{c1, c1}, "duplicate_criterion_id"},
				{"mismatched_evidence", []waitauthority.EvaluatedCriterion{c1, cBad}, "mismatched_criterion_evidence"},
			}
			for _, neg := range negatives {
				snapBefore := store.Snapshot()
				_, perr := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
					FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
					WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5,
					CandidateVerdict: &waitauthority.CandidateVerdictInput{
						VerdictID: "vrd-neg-01", Backend: backend, Mode: "live-readonly", Verdict: "pass",
						EvaluatedCriteria: neg.criteria, EvaluatedDeliverableDigest: b.DeliverableDigest,
						EvaluatedEvidenceBundleDigest: priorBundle, VerifierContextDigest: ctxDig,
						EvaluatedAt: t0227, FreshnessUntil: t032800,
					},
				})
				if perr == nil || perr.Code != waitauthority.CodeCloseUnproven || perr.HTTPStatus() != http.StatusConflict {
					t.Fatalf("%s %s expected 409 close_unproven, got %v", backend, neg.name, perr)
				}
				det := errorDetailsMap(t, perr)
				cp, _ := det["close_proof"].(map[string]any)
				vd, _ := cp["verifier_detail"].(map[string]any)
				if det["verdict_stored_as_pass"] != false || det["exempt_admissions"].(float64) != 0 ||
					cp["verifier"] != "not_run" || vd["unusable_reason"] != neg.wantReason {
					t.Fatalf("%s %s unexpected details: %+v", backend, neg.name, det)
				}
				if !store.Snapshot().Equal(snapBefore) {
					t.Fatalf("%s %s candidate-PASS rejection must store 0 passes & spend 0 rounds", backend, neg.name)
				}
			}

			// (2) Real Round-1 substantive FAIL -> verifier="fail", evaluation_state="verifier_failed", consecutive_fails=1!
			c2Fail := makeCompletePassCriteriaQual(priorBundle, ctxDig)[1]
			c2Fail.Pass = false
			c2Fail.Status = "fail"
			_, perrR1 := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
				FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
				WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5,
				CandidateVerdict: &waitauthority.CandidateVerdictInput{
					VerdictID: "vrd-1100aa", Backend: backend, Mode: "live-readonly", Verdict: "fail",
					EvaluatedCriteria:          []waitauthority.EvaluatedCriterion{c1, c2Fail},
					EvaluatedDeliverableDigest: b.DeliverableDigest, EvaluatedEvidenceBundleDigest: priorBundle,
					VerifierContextDigest: ctxDig, EvaluatedAt: t0227,
				},
			})
			if perrR1 == nil || perrR1.Code != waitauthority.CodeCloseUnproven {
				t.Fatalf("%s Round-1 fail expected 409 close_unproven, got %v", backend, perrR1)
			}
			if store.Snapshot().Beads[qualBeadID].ConsecutiveFails != 1 {
				t.Fatalf("%s Round-1 fail consecutive_fails=%d want 1", backend, store.Snapshot().Beads[qualBeadID].ConsecutiveFails)
			}

			// (3) Retry with missing repair_of_verdict_id OR unchanged bundle refused (verifier:"not_run").
			clock.Set(t0228)
			if _, perrNoLink := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
				FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
				WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5,
				CandidateVerdict: &waitauthority.CandidateVerdictInput{
					VerdictID: "vrd-2200bb", Backend: backend, Mode: "live-readonly", Verdict: "pass",
					RepairOfVerdictID: nil, EvaluatedCriteria: makeCompletePassCriteriaQual(priorBundle, ctxDig),
					EvaluatedDeliverableDigest: b.DeliverableDigest, EvaluatedEvidenceBundleDigest: priorBundle,
					VerifierContextDigest: ctxDig, EvaluatedAt: t0228, FreshnessUntil: t032800,
				},
			}); perrNoLink == nil || perrNoLink.Code != waitauthority.CodeCloseUnproven {
				t.Fatalf("%s missing repair link expected 409 close_unproven, got %v", backend, perrNoLink)
			}
			if _, perrSameBundle := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
				FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
				WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5,
				CandidateVerdict: &waitauthority.CandidateVerdictInput{
					VerdictID: "vrd-2200bb", Backend: backend, Mode: "live-readonly", Verdict: "pass",
					RepairOfVerdictID: strPtr("vrd-1100aa"), EvaluatedCriteria: makeCompletePassCriteriaQual(priorBundle, ctxDig),
					EvaluatedDeliverableDigest: b.DeliverableDigest, EvaluatedEvidenceBundleDigest: priorBundle,
					VerifierContextDigest: ctxDig, EvaluatedAt: t0228, FreshnessUntil: t032800,
				},
			}); perrSameBundle == nil || perrSameBundle.Code != waitauthority.CodeCloseUnproven {
				t.Fatalf("%s unchanged bundle expected 409 close_unproven, got %v", backend, perrSameBundle)
			}

			// (4) Worker supplies a new repair evidence bundle; real Round-2 substantive FAIL
			//     hits max_rounds == 2 -> escalates to needs_me without resetting cap!
			round2Bundle := "sha256:2222222222222222222222222222222222222222222222222222222222222222"
			snapR2 := store.Snapshot()
			snapR2.Beads[qualBeadID].EvidenceBundleDigest = round2Bundle
			storeR2 := newQualStoreFromSnapshot(t, snapR2, t0228)
			witR2, err := waitauthority.NewInMemoryWitness(snapR2)
			if err != nil {
				t.Fatalf("NewInMemoryWitness(R2): %v", err)
			}
			engR2, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, storeR2, witR2, waitauthority.NewFixedClock(t0228))
			if err != nil {
				t.Fatalf("NewEngine(R2): %v", err)
			}
			c1R2 := makeCompletePassCriteriaQual(round2Bundle, ctxDig)[0]
			c2FailR2 := makeCompletePassCriteriaQual(round2Bundle, ctxDig)[1]
			c2FailR2.Pass = false
			c2FailR2.Status = "fail"
			_, perrR2 := engR2.CloseBead(ctx, waitauthority.CloseBeadRequest{
				FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
				WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5,
				CandidateVerdict: &waitauthority.CandidateVerdictInput{
					VerdictID: "vrd-1200bb", Backend: backend, Mode: "live-readonly", Verdict: "fail",
					RepairOfVerdictID:          strPtr("vrd-1100aa"),
					EvaluatedCriteria:          []waitauthority.EvaluatedCriterion{c1R2, c2FailR2},
					EvaluatedDeliverableDigest: b.DeliverableDigest, EvaluatedEvidenceBundleDigest: round2Bundle,
					VerifierContextDigest: ctxDig, EvaluatedAt: t0228,
				},
			})
			if perrR2 == nil || perrR2.Code != waitauthority.CodeCloseUnproven {
				t.Fatalf("%s Round-2 fail expected 409 close_unproven, got %v", backend, perrR2)
			}
			if gotBead := storeR2.Snapshot().Beads[qualBeadID]; gotBead.ConsecutiveFails != 2 || gotBead.Status != waitauthority.BeadStatusNeedsMe {
				t.Fatalf("%s Round-2 cap state mismatch: consecutive_fails=%d status=%s (want 2, needs_me)", backend, gotBead.ConsecutiveFails, gotBead.Status)
			}
		})
	}

	// (5) Freshness boundary: 02:29:00Z closes cleanly (G5c), 03:27:59Z reuse eligible,
	//     exact equality 03:28:00Z refuses 409 close_unproven with verifier="not_run" (NEVER "stale") &
	//     unusable_reason="verdict_expired" (G5a), and 1-byte deliverable mutation refuses!
	t.Run("freshness_boundary_032759_vs_032800_and_deliverable_mutation", func(t *testing.T) {
		// Produce a real stored verifier pass via ApplyWait (not seeded!) then reopen/reuse at 03:27:59 vs 03:28:00.
		buildPassingHistory := func(t *testing.T, checkAt time.Time, mutateDeliverable bool) (*waitauthority.Engine, qualStore) {
			t.Helper()
			b := universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen)
			b.EvidenceBundleDigest = repairedBundle
			ctxDig := b.VerifierContextHash
			eng, store, _, clock, _ := newQualEngine(t, waitauthority.CustodyConfig{}, t0229, b)

			resp, perr := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
				FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
				WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5,
				CandidateVerdict: &waitauthority.CandidateVerdictInput{
					VerdictID: "vrd-2200bb", Backend: "agy", Mode: "live-readonly", Verdict: "pass",
					EvaluatedCriteria:          makeCompletePassCriteriaQual(repairedBundle, ctxDig),
					EvaluatedDeliverableDigest: b.DeliverableDigest, EvaluatedEvidenceBundleDigest: repairedBundle,
					VerifierContextDigest: ctxDig, EvaluatedAt: t0228, FreshnessUntil: t032800,
				},
			})
			if perr != nil {
				t.Fatalf("initial clean standalone verifier close failed: %v", perr)
			}
			rec := resp.StoredRecord.(waitauthority.StandaloneVerifierCloseRecord)
			if rec.ExemptAdmissions != 0 || rec.CloseAdmissions != 1 || rec.CloseProof.Verifier != waitauthority.VerifierPass ||
				rec.Authorization.Mode != waitauthority.AuthModeDialAuto || rec.Authorization.Chooser != nil {
				t.Fatalf("G5c record invariants mismatch: %+v", rec)
			}

			// Start fresh open bead inheriting the REAL stored pass from above (same incarnation/rev/digests)
			// to test unused-slot reuse at 03:27:59Z vs 03:28:00Z vs 1-byte deliverable mutation.
			storedPass := *store.Snapshot().Beads[qualBeadID].LatestVerifierPass
			bReuse := universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen)
			bReuse.EvidenceBundleDigest = repairedBundle
			bReuse.LatestVerifierPass = &storedPass
			if mutateDeliverable {
				bReuse.DeliverableDigest = waitconsumer.ComputeFrozenArtifactDigest([]byte("deliverable-v1-mutated-1-byte"))
			}
			eng2, store2, _, clock2, _ := newQualEngine(t, waitauthority.CustodyConfig{}, checkAt, bReuse)
			_ = clock
			_ = clock2
			return eng2, store2
		}

		// 03:27:59Z < 03:28:00Z -> eligible!
		engOK, storeOK := buildPassingHistory(t, t032759, false)
		if _, perr := engOK.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
			WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5, ReusePriorVerdict: true,
		}); perr != nil || storeOK.Snapshot().Beads[qualBeadID].Status != waitauthority.BeadStatusClosed {
			t.Fatalf("03:27:59Z reuse expected PASS, got err=%v", perr)
		}

		// Exact equality 03:28:00Z == freshness_until -> 409 close_unproven, verifier="not_run" (NEVER "stale"), verdict_expired!
		engEq, storeEq := buildPassingHistory(t, t032800, false)
		_, perrEq := engEq.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
			WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5, ReusePriorVerdict: true,
		})
		if perrEq == nil || perrEq.Code != waitauthority.CodeCloseUnproven || perrEq.HTTPStatus() != http.StatusConflict {
			t.Fatalf("03:28:00Z exact equality expected 409 close_unproven, got %v", perrEq)
		}
		detEq := errorDetailsMap(t, perrEq)
		cp := detEq["close_proof"].(map[string]any)
		vd := cp["verifier_detail"].(map[string]any)
		if cp["verifier"] != "not_run" || vd["unusable_reason"] != "verdict_expired" || storeEq.Snapshot().Beads[qualBeadID].Status != waitauthority.BeadStatusOpen {
			t.Fatalf("G5a exact equality details mismatch: %+v", detEq)
		}

		// 1-byte deliverable mutation at 03:27:59Z -> refused!
		engMut, storeMut := buildPassingHistory(t, t032759, true)
		if _, perrMut := engMut.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
			WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5, ReusePriorVerdict: true,
		}); perrMut == nil || perrMut.Code != waitauthority.CodeCloseUnproven || storeMut.Snapshot().Beads[qualBeadID].Status != waitauthority.BeadStatusOpen {
			t.Fatalf("1-byte deliverable mutation must refuse close, got %v", perrMut)
		}

		// Strict 4-way refusal distinction: unavailable (503/not_run) & policy_blocked (409/not_run) spend 0 rounds!
		b4 := universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen)
		eng4, store4, _, _, _ := newQualEngine(t, waitauthority.CustodyConfig{}, t0229, b4)
		snap4 := store4.Snapshot()
		_, errUnavail := eng4.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
			WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5,
			CandidateVerdict: &waitauthority.CandidateVerdictInput{Verdict: "unavailable"},
		})
		if errUnavail == nil || errUnavail.Code != waitauthority.CodeUnavailable || errorDetailsMap(t, errUnavail)["verifier"] != "not_run" {
			t.Fatalf("unavailable verifier expected 503 + verifier=not_run, got %v", errUnavail)
		}
		_, errPol := eng4.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeStandaloneVerifier,
			WriterKind: "worker", BeadID: qualBeadID, AutonomyLevel: 5,
			CandidateVerdict: &waitauthority.CandidateVerdictInput{Verdict: "policy_blocked"},
		})
		if errPol == nil || errPol.Code != waitauthority.CodeCloseUnproven || errorDetailsMap(t, errPol)["verifier"] != "not_run" {
			t.Fatalf("policy_blocked verifier expected 409 + verifier=not_run, got %v", errPol)
		}
		if !store4.Snapshot().Equal(snap4) {
			t.Fatalf("unavailable/policy_blocked must spend 0 rounds and leave store unchanged")
		}
	})

	// (6) Real unmodified accept.go & accept_pi.go across ALL backends (agy, claude, pi, custom) with PR #71.
	runRootBridge(t, "TestV2AuthBridge_StandaloneVerifierAllBackends", nil)
}

// TestV2AuthQual_D1_RunSplit qualifies D1/RUN-SPLIT:
// Pre-consent: pending RUN: obl-112233445566 on work-0142 refuses operator confirmation
// on canonical dec-3e4f5a6b7c8d@1 with 409 pending_obligation, receipt_count=0, X=0 (G3b).
// Post-consent: commit R (receipt_count=1) on clean work-0142, inject RUN: obl-223344556677
// before X -> R intact, X suppressed; recording verified RAN: resolves obl-223344556677
// ONLY and X NEVER springs back without fresh bound authority!
func TestV2AuthQual_D1_RunSplit(t *testing.T) {
	ctx := context.Background()
	ks := newQualKeySet()
	t1000 := mustParseTime(t, "2026-12-06T10:00:00Z")
	t1002 := mustParseTime(t, "2026-12-06T10:02:00Z")
	t1005 := mustParseTime(t, "2026-12-06T10:05:00Z")

	// Validate frozen G3b golden.
	g3bVal, perr := waitauthority.StrictParseJSON(loadFixtureBytes(t, "goldens/G3b_h3_run_before_consent.json"))
	if perr != nil {
		t.Fatalf("parse G3b: %v", perr)
	}
	validateClosedWireObject(t, "G3b", g3bVal)

	// (1) Pre-consent: RUN: obl-112233445566 blocks confirmation with 409 pending_obligation, receipt_count=0.
	t.Run("pre_consent_RUN_refuses_409_pending_obligation_G3b", func(t *testing.T) {
		eng, store, _, _, _ := newQualEngine(t, newMechACustody(ks), t1000, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusNeedsMe))
		ttl := int64(3600)
		dec, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), DecisionID: "dec-3e4f5a6b7c8d", Rev: 1,
			BeadID: qualBeadID, TargetRef: "run-a-db0bcc462b37a6a927fb128447c5c8c2",
			AuthDigest:    "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
			UseTTLSeconds: &ttl, Class: 5, HumanOnly: true, AllowedTextMode: "comment_only",
			OwnerActor: "coordinator", RecipientID: "operator",
		})
		if perr != nil {
			t.Fatalf("PublishDecision: %v", perr)
		}
		if _, perr := eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), ObligationID: "obl-112233445566",
			BeadID: qualBeadID, Issuer: "worker", TargetRef: "run-a-db0bcc462b37a6a927fb128447c5c8c2",
			CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("run-before-consent")),
		}); perr != nil {
			t.Fatalf("RegisterObligation: %v", perr)
		}
		opChoice := tierCOpIngress("op-signer-key-1")
		opt := "1"
		chg, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: opChoice, Scope: waitauthority.ScopeHumanChoice,
			DecisionID: dec.DecisionID, Rev: dec.Rev, Disposition: "answer",
			ChoiceTag: "option", OptionIDOrTextDigest: &opt,
			ChallengeIDHint: "chg-334455667788", NonceHint: "nonce-run-split-pre",
		})
		if perr != nil {
			t.Fatalf("IssueChallenge: %v", perr)
		}
		pre, perr := (waitauthority.HumanChoiceSigningInput{
			InstallationID: qualInstallID, HistoryLineage: qualInstallID,
			BeadID: qualBeadID, BeadIncarnation: 1, DecisionID: dec.DecisionID, Rev: int64(dec.Rev),
			TargetRef: dec.TargetRef, AuthDigest: dec.AuthDigest,
			ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
			IssuedAt: fmtRFC3339(chg.IssuedAt), ExpiresAt: fmtRFC3339(chg.ExpiresAt),
			OperatorChannelID: "op-signer-key-1", Disposition: "answer", ChoiceTag: "option",
			OptionIDOrTextDigest: &opt, CommentPresent: false,
		}).ValidateAndBuildPreimage()
		if perr != nil {
			t.Fatalf("ValidateAndBuildPreimage: %v", perr)
		}
		_, perrCommit := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: opChoice, DecisionID: dec.DecisionID, Rev: dec.Rev,
			ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce, Disposition: "answer",
			ChoiceTag: "option", OptionID: &opt,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: signEd25519(ks.choicePriv, pre),
			},
		})
		if perrCommit == nil || perrCommit.Code != waitauthority.CodePendingObligation || perrCommit.HTTPStatus() != http.StatusConflict {
			t.Fatalf("pre-consent RUN expected 409 pending_obligation (G3b), got %v", perrCommit)
		}
		if len(store.Snapshot().Receipts) != 0 {
			t.Fatalf("pre-consent RUN must yield receipt_count==0, got %d", len(store.Snapshot().Receipts))
		}
	})

	// (2) Post-consent: R intact (receipt_count=1), RUN obl-223344556677 suppresses X,
	//     and recording verified RAN: resolves obl-223344556677 ONLY — X NEVER springs back!
	t.Run("post_consent_RUN_suppresses_X_and_RAN_never_springs_X_back", func(t *testing.T) {
		// Planned slot X under receipt R, materialized after R exists (the
		// normalized store binds every slot to its target and receipt rows).
		h := newH1QualHarness(t, t1000, newMechACustody(ks))
		h.rebaseWithPlannedSlot(t, newMechACustody(ks), &waitauthority.EffectSlotRecord{
			SlotID: "slot-merge-1", BeadID: qualBeadID, BeadIncarnation: 1, TargetID: h.targetID,
			DecisionID: h.decID, DecisionRev: 1, ReceiptID: h.rcptID,
			Kind: "github.pr.merge", Target: h1PRURL, Attempt: 1, State: waitauthority.EffectPlanned,
			Provenance: waitauthority.EffectProvAuthoritativeV2, UseUntil: h.useUntil,
		})
		cmdDig := "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc"

		// Inject post-consent RUN: obl-223344556677 before X.
		h.clock.Set(t1002)
		if _, perr := h.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: h.ingress, ObligationID: "obl-223344556677",
			BeadID: qualBeadID, Issuer: "worker", TargetRef: h.targetID, CommandDigest: cmdDig,
		}); perr != nil {
			t.Fatalf("RegisterObligation: %v", perr)
		}

		// Attempting X under R fails 409 pending_obligation and suppresses slot X (0 sends), while R stays intact.
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		manifest := h.mergeManifest("child-run-post-1", "slot-merge-1", "intent-run-post-1", 1)
		_, perrSup := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHeadSHA: h1HeadH,
		}, sink)
		if perrSup == nil || perrSup.Code != waitauthority.CodePendingObligation || sink.SendCount() != 0 {
			t.Fatalf("post-consent RUN expected 409 pending_obligation + 0 sends, got err=%v calls=%d", perrSup, sink.SendCount())
		}
		if h.store.Snapshot().Receipts[h.rcptID] == nil {
			t.Fatalf("R must remain intact after post-consent RUN")
		}
		slot := h.store.Snapshot().EffectSlots[waitauthority.EffectSlotKey(h.targetID, "slot-merge-1")]
		if slot == nil || slot.State != waitauthority.EffectSuppressed {
			t.Fatalf("slot X expected suppressed after post-consent RUN, got %+v", slot)
		}

		// Record storage-verified RAN: for obl-223344556677.
		opCmd := tierCOpIngress("op-cmd-signer-key-1")
		outcomeText := "migration checksum verified"
		outcomeDig := waitauthority.SHA256Digest([]byte(waitauthority.FormNormalizeCRLF(outcomeText)))
		chgCmd, perr := h.engine.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: opCmd, Scope: waitauthority.ScopeHumanCommandReport,
			ChallengeIDHint: "chg-112233445566", NonceHint: "nonce-run-split-ran",
			ObligationID: "obl-223344556677", ObligationVersion: 1,
			CommandDisposition: "resolved", ReportedOutcomeText: outcomeText, ReportedOutcomeDigest: outcomeDig,
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(RAN): %v", perr)
		}
		h.clock.Set(t1005)
		preCmd, perr := (waitauthority.HumanCommandReportSigningInput{
			BeadID: qualBeadID, BeadIncarnation: 1, ChallengeID: chgCmd.ChallengeID,
			CommandDigest: cmdDig, ConfirmNonce: chgCmd.Nonce, Disposition: "resolved",
			ExpiresAt:      fmtRFC3339(chgCmd.ExpiresAt),
			HistoryLineage: qualInstallID, HumanReportedAt: fmtRFC3339(t1005),
			InstallationID: qualInstallID, IssuedAt: fmtRFC3339(chgCmd.IssuedAt),
			ObligationID: "obl-223344556677", ObligationVersion: 1,
			OperatorChannelID: "op-cmd-signer-key-1", ReportedOutcomeDigest: outcomeDig,
		}).ValidateAndBuildPreimage()
		if perr != nil {
			t.Fatalf("HumanCommandReportSigningInput: %v", perr)
		}
		if _, perrRan := h.engine.CommitCommandReport(ctx, waitauthority.CommitCommandReportRequest{
			FenceTerm: 1, Ingress: opCmd, ObligationID: "obl-223344556677", ObligationVersion: 1,
			ChallengeID: chgCmd.ChallengeID, ConfirmNonce: chgCmd.Nonce, Disposition: "resolved",
			ReportedOutcomeText: outcomeText, ReportedOutcomeDigest: outcomeDig, HumanReportedAt: t1005,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-cmd-signer-key-1", Algorithm: "ed25519", Signature: signEd25519(ks.cmdPriv, preCmd),
			},
		}); perrRan != nil {
			t.Fatalf("CommitCommandReport: %v", perrRan)
		}
		if len(h.consumer.PendingObligationsForBead(qualBeadID)) != 0 {
			t.Fatalf("obl-223344556677 should be resolved after verified RAN")
		}

		// After RAN: resolves obl-223344556677, suppressed slot X MUST NOT spring back under old R!
		manifestSpring := h.mergeManifest("child-run-post-2", "slot-merge-1", "intent-run-post-2", 1)
		_, perrSpring := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h.ingress, Manifest: manifestSpring, ObservedHeadSHA: h1HeadH,
		}, sink)
		if perrSpring == nil || sink.SendCount() != 0 {
			t.Fatalf("suppressed slot X must NEVER spring back after RAN without fresh bound authority: err=%v calls=%d", perrSpring, sink.SendCount())
		}
	})
}
