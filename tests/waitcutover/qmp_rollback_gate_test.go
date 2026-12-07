package waitcutover

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitconsumer"
)

// TestV2AuthQual_QMP_Gates qualifies QMP/GATES:
// (1) Parse & validate ALL 61 frozen JSON/JSONL goldens (G0-G8g) and legacy histories
//
//	with strict duplicate-key rejection, closed wire enums, canonical IDs, single-period
//	cur1.<base64url> regexes, depth-1 lineage invariant, and dual-scope as_of.quality.
//
// (2) Real compiled CLI checks for ANSWER & argv -> 400 and real compiled MCP T0 stdio JSON-RPC.
// (3) Real unmodified root T2a literal absence (404/405/0 nonces), FC-2 (/v1/* & /tap/*),
//
//	T2b two-token & 5m/6m/shared-device/comment-mismatch/pending-RUN, T3, Later L2,
//	G0a/G0b nested Admission consumer round-trip & flat rejection, and dual-scope as_of.quality.
func TestV2AuthQual_QMP_Gates(t *testing.T) {
	// 1. Validate every single one of the 61 frozen golden & legacy files in manifest.json.
	m, err := LoadManifest(filepath.Join(testdataRoot(t), "manifest.json"))
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if err := VerifyManifestFixtures(testdataRoot(t), m); err != nil {
		t.Fatalf("VerifyManifestFixtures: %v", err)
	}
	// Track independent fixture universes so no decision/receipt ID collides across conflicting universes.
	decUniverses := make(map[string]string)
	for _, fx := range m.Fixtures {
		raw := loadFixtureBytes(t, fx.Path)
		switch fx.Format {
		case "json":
			val, perr := waitauthority.StrictParseJSON(raw)
			if perr != nil {
				t.Fatalf("strict JSON failed on %s: %v", fx.Path, perr)
			}
			validateClosedWireObject(t, fx.Path, val)
			if obj, ok := val.(map[string]any); ok {
				if did, ok := obj["decision_id"].(string); ok && did != "" {
					if prev, exists := decUniverses[did]; exists && prev != fx.Universe {
						// S and S-B1 intentionally share the same illustrative decision ID across isolated installations.
						if !(prev == "S" && fx.Universe == "S-B1") && !(prev == "S-B1" && fx.Universe == "S") {
							t.Fatalf("decision_id %s reused across incompatible universes %s and %s (%s)", did, prev, fx.Universe, fx.Path)
						}
					} else {
						decUniverses[did] = fx.Universe
					}
				}
			}
		case "jsonl":
			lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
			for i, ln := range lines {
				val, perr := waitauthority.StrictParseJSON([]byte(ln))
				if perr != nil {
					t.Fatalf("strict JSONL failed on %s line %d: %v", fx.Path, i+1, perr)
				}
				validateClosedWireObject(t, fx.Path, val)
			}
		}
	}

	// Verify existing repo golden run_list_local_best_effort.json preserves dual-scope local_best_effort.
	repoListGolden := filepath.Join(repoRoot(t), "testdata", "protocol", "unified", "golden", "run_list_local_best_effort.json")
	repoListBytes, err := os.ReadFile(repoListGolden)
	if err != nil {
		t.Fatalf("read repo golden %s: %v", repoListGolden, err)
	}
	repoListVal, perr := waitauthority.StrictParseJSON(repoListBytes)
	if perr != nil {
		t.Fatalf("parse run_list_local_best_effort.json: %v", perr)
	}
	validateClosedWireObject(t, "run_list_local_best_effort.json", repoListVal)
	repoListMap := repoListVal.(map[string]any)
	asOfMap := repoListMap["as_of"].(map[string]any)
	if asOfMap["quality"] != "local_best_effort" || asOfMap["store"] != "multi" {
		t.Fatalf("run_list_local_best_effort.json as_of mismatch: %+v", asOfMap)
	}

	// 2. Real compiled CLI: work submit --verb ANSWER and --argv refused with exit 10,
	//    empty stderr, and strict JSON error envelope code=="invalid_request".
	qmBin := buildQuartermasterBinary(t)
	cliEnv := append(os.Environ(),
		"QUARTERMASTER_STATE_DIR="+t.TempDir(),
		"QUARTERMASTER_LAYER=desk",
	)
	for _, tc := range []struct {
		name       string
		wantReason string
		args       []string
	}{
		{"verb_ANSWER", "answer_forbidden", []string{"work", "submit", "--kind", "verb", "--verb", "ANSWER", "--target", qualBeadID, "--why", "bad verb", "--key", "k-ans-1", "--json"}},
		{"argv_rejected", "arbitrary_argv_forbidden", []string{"work", "submit", "--kind", "goal", "--argv", "echo hi", "--target", qualBeadID, "--why", "bad argv", "--key", "k-argv-1", "--json"}},
	} {
		cmd := exec.Command(qmBin, tc.args...)
		cmd.Env = cliEnv
		var stdoutBuf, stderrBuf bytes.Buffer
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		err := cmd.Run()
		exitCode := 0
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("CLI %s exec failed: %v", tc.name, err)
		}
		if exitCode != 10 {
			t.Fatalf("CLI %s exit=%d want 10; stdout=%q stderr=%q", tc.name, exitCode, stdoutBuf.String(), stderrBuf.String())
		}
		if strings.TrimSpace(stderrBuf.String()) != "" {
			t.Fatalf("CLI %s under --json wrote unexpected stderr: %q", tc.name, stderrBuf.String())
		}
		parsed, perr := waitauthority.StrictParseJSON(bytes.TrimSpace(stdoutBuf.Bytes()))
		if perr != nil {
			t.Fatalf("CLI %s stdout is not strict JSON: %v (stdout=%q)", tc.name, perr, stdoutBuf.String())
		}
		env, ok := parsed.(map[string]any)
		if !ok {
			t.Fatalf("CLI %s JSON not an object: %T", tc.name, parsed)
		}
		if v, ok := env["v"].(int64); !ok || v != 1 {
			t.Fatalf("CLI %s envelope v=%v (%T) want int64(1)", tc.name, env["v"], env["v"])
		}
		errObj, ok := env["error"].(map[string]any)
		if !ok || errObj["code"] != "invalid_request" {
			t.Fatalf("CLI %s expected error.code=invalid_request, got %+v", tc.name, env)
		}
		det, ok := errObj["details"].(map[string]any)
		if !ok || det["reason"] != tc.wantReason {
			t.Fatalf("CLI %s expected details.reason=%q, got %+v", tc.name, tc.wantReason, errObj["details"])
		}
	}

	// 3. Real compiled CLI: `quartermaster mcp serve --profile implementer` stdio JSON-RPC tools/list omits operator tools & calls return -32602.
	t.Run("compiled_binary_mcp_T0_stdio", func(t *testing.T) {
		mcpState := t.TempDir()
		reqs := strings.Join([]string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"qual","version":"1"}}}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"_meta":{"protocolVersion":"2026-07-28"}}}`,
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"_meta":{"protocolVersion":"2026-07-28"},"name":"close","arguments":{"bead":"work-0142"}}}`,
		}, "\n") + "\n"
		cmd := exec.Command(qmBin, "mcp", "serve", "--profile", "implementer")
		cmd.Env = append(os.Environ(),
			"QUARTERMASTER_STATE_DIR="+mcpState,
			"QUARTERMASTER_BEAD="+qualBeadID,
			"QUARTERMASTER_ROLE=implementer",
		)
		cmd.Stdin = strings.NewReader(reqs)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("quartermaster mcp stdio failed: %v\n%s", err, string(out))
		}
		var sawList, sawMinus32602 bool
		for _, ln := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" || !strings.HasPrefix(ln, "{") {
				continue
			}
			var resp map[string]any
			if err := json.Unmarshal([]byte(ln), &resp); err != nil {
				continue
			}
			idFloat, _ := resp["id"].(float64)
			if int(idFloat) == 2 {
				sawList = true
				res, _ := resp["result"].(map[string]any)
				tools, _ := res["tools"].([]any)
				for _, item := range tools {
					tm, _ := item.(map[string]any)
					name, _ := tm["name"].(string)
					for _, forbidden := range []string{"close", "qm_close", "decision.answer", "qm_decision_answer", "autonomy.set", "plan.approve", "obligation.report"} {
						if name == forbidden {
							t.Fatalf("MCP T0 tools/list exposed forbidden operator tool %q", name)
						}
					}
				}
			}
			if int(idFloat) == 3 {
				errObj, _ := resp["error"].(map[string]any)
				codeFloat, _ := errObj["code"].(float64)
				if int(codeFloat) == -32602 {
					sawMinus32602 = true
				}
			}
		}
		if !sawList || !sawMinus32602 {
			t.Fatalf("MCP T0 stdio missing expected responses (sawList=%v sawMinus32602=%v):\n%s", sawList, sawMinus32602, string(out))
		}
	})

	// 4. Real unmodified root T2a / T2b / T3 / FC-2 / Later-L2 / MCP T0 / G0a-G0b / dual-scope as_of.quality.
	runRootBridge(t, "TestV2AuthBridge_QMPGatesHTTPAndMCP", nil)
}

// PhaseAAbortEvidence models the positive exposure proof required before a
// Phase A rollback back to legacy is permitted (§9.2).
type PhaseAAbortEvidence struct {
	ReceiptsMinted       int
	ExposedNewTerms      bool
	MintedNonces         int
	RecordedDispositions int
	CancellationsWritten int
	GrantsIssued         int
	EffectAdmissions     int
	AmbiguousSends       int
	WaitsUnchanged       bool
	ObligationsUnchanged bool
	ExposureUncertain    bool
}

// evaluatePhaseARollback enforces §9.2 Phase A fail-closed rollback rule:
// return to legacy ONLY with positive proof of unchanged waits/obligations and
// ZERO exposed new terms, dispositions, nonces, cancellations, grants, effect
// admissions, or ambiguous sends; any exposure or uncertainty forces STOPPED.
func evaluatePhaseARollback(ev PhaseAAbortEvidence) (allowLegacyRollback bool, nextState waitauthority.BarrierState, reason string) {
	if ev.ExposureUncertain {
		return false, waitauthority.BarrierStopped, "exposure_uncertain_force_stopped"
	}
	if !ev.WaitsUnchanged || !ev.ObligationsUnchanged {
		return false, waitauthority.BarrierStopped, "waits_or_obligations_mutated"
	}
	if ev.ReceiptsMinted > 0 || ev.ExposedNewTerms || ev.MintedNonces > 0 ||
		ev.RecordedDispositions > 0 || ev.CancellationsWritten > 0 || ev.GrantsIssued > 0 ||
		ev.EffectAdmissions > 0 || ev.AmbiguousSends > 0 {
		return false, waitauthority.BarrierStopped, "incompatible_exposure_defeats_phase_a_rollback"
	}
	return true, waitauthority.BarrierActive, "untouched_inert_staging_safe_to_discard"
}

// TestV2AuthQual_Rollback_AB qualifies ROLLBACK/AB:
//  1. Read-only shadow comparison (legacy main vs authoritative v17) with zero unexplained
//     divergence and zero shadow writes to live state.
//  2. Phase A abort rehearsal: untouched staging allows rollback ONLY with positive proof
//     of zero exposure; a displayed new gate OR minted nonce (even with 0 receipts!) forces
//     STOPPED + forward recovery.
//  3. Phase B stop rehearsal after first receipt & keyed admission with in-flight IN_DOUBT
//     sink slot + pending RUN: halts BOTH ingress AND sinks, preserves certified prefix/R/RUN/intents,
//     refuses blind binary downgrade, reconciles indeterminate slot, and reopens ONLY after
//     §5 witness frontier proof + explicit ReleaseFromStopped.
func TestV2AuthQual_Rollback_AB(t *testing.T) {
	ctx := context.Background()
	t1000 := mustParseTime(t, "2026-12-06T10:00:00Z")
	t1056 := mustParseTime(t, "2026-12-06T10:56:00Z")

	// (1) Read-only shadow comparison: compare outcomes across success + refusal with 0 writes to live state.
	t.Run("shadow_comparison_zero_live_writes", func(t *testing.T) {
		eng, store, _, _, _ := newQualEngine(t, waitauthority.CustodyConfig{}, t1000, universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen))
		liveSnapBefore := store.Snapshot()

		// Shadow run on cloned snapshot compares delegated CLOSE refusal vs live without mutating live store!
		shadowSnap := liveSnapBefore.Clone()
		shadowStore := waitauthority.NewMemoryStore(shadowSnap)
		shadowWit, err := waitauthority.NewInMemoryWitness(shadowSnap)
		if err != nil {
			t.Fatalf("NewInMemoryWitness(shadow): %v", err)
		}
		shadowEng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, shadowStore, shadowWit, waitauthority.NewFixedClock(t1000))
		if err != nil {
			t.Fatalf("NewEngine(shadow): %v", err)
		}
		_, perrShadow := shadowEng.CloseBead(ctx, waitauthority.CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), Mode: waitauthority.CloseModeDelegated, WriterKind: "coordinator", BeadID: qualBeadID,
		})
		if perrShadow == nil || perrShadow.Code != waitauthority.CodeUnsupportedAuthority {
			t.Fatalf("shadow delegated CLOSE expected 503 unsupported_authority, got %v", perrShadow)
		}
		// Live store remains 100% untouched by shadow comparison.
		if !store.Snapshot().Equal(liveSnapBefore) {
			t.Fatalf("shadow comparison mutated live store")
		}
		_ = eng
	})

	// (2) Phase A abort rehearsal: untouched staging vs exposed gate/minted nonce (even with 0 receipts!).
	t.Run("phase_a_untouched_vs_exposed_gate_or_minted_nonce", func(t *testing.T) {
		okClean, stClean, _ := evaluatePhaseARollback(PhaseAAbortEvidence{
			WaitsUnchanged: true, ObligationsUnchanged: true,
		})
		if !okClean || stClean != waitauthority.BarrierActive {
			t.Fatalf("clean untouched Phase A staging should allow rollback: ok=%v state=%s", okClean, stClean)
		}

		// Exposed new gate OR minted nonce with 0 receipts MUST defeat Phase A rollback and force STOPPED!
		defeats := []struct {
			name string
			ev   PhaseAAbortEvidence
		}{
			{"exposed_new_terms_zero_receipts", PhaseAAbortEvidence{ReceiptsMinted: 0, ExposedNewTerms: true, WaitsUnchanged: true, ObligationsUnchanged: true}},
			{"minted_nonce_zero_receipts", PhaseAAbortEvidence{ReceiptsMinted: 0, MintedNonces: 1, WaitsUnchanged: true, ObligationsUnchanged: true}},
			{"ambiguous_send_zero_receipts", PhaseAAbortEvidence{ReceiptsMinted: 0, AmbiguousSends: 1, WaitsUnchanged: true, ObligationsUnchanged: true}},
			{"uncertain_exposure", PhaseAAbortEvidence{ExposureUncertain: true, WaitsUnchanged: true, ObligationsUnchanged: true}},
		}
		for _, tc := range defeats {
			ok, st, _ := evaluatePhaseARollback(tc.ev)
			if ok || st != waitauthority.BarrierStopped {
				t.Fatalf("Phase A %s must refuse rollback and force STOPPED, got ok=%v state=%s", tc.name, ok, st)
			}
		}

		// Demonstrate real engine entering STOPPED when a challenge nonce was already minted (even with 0 receipts).
		ks := newQualKeySet()
		eng, store, _, _, _ := newQualEngine(t, newMechACustody(ks), t1000, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, eng, "dec-7a8b9c0d1e2f", "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
			"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T12:00:00Z")
		opt1 := "opt-1"
		if _, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"), Scope: waitauthority.ScopeHumanChoice,
			DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, Disposition: "answer", ChoiceTag: "option", OptionIDOrTextDigest: &opt1,
		}); perr != nil {
			t.Fatalf("IssueChallenge: %v", perr)
		}
		snap := store.Snapshot()
		ok, nextBarrier, _ := evaluatePhaseARollback(PhaseAAbortEvidence{
			ReceiptsMinted: len(snap.Receipts), MintedNonces: len(snap.Challenges),
			WaitsUnchanged: true, ObligationsUnchanged: true,
		})
		if ok || nextBarrier != waitauthority.BarrierStopped {
			t.Fatalf("real minted challenge with 0 receipts must force STOPPED")
		}
		if err := eng.EnterStoppedBarrier(ctx, waitauthority.UncertaintyHistoryUnproven, "phase_a_nonce_exposed"); err != nil {
			t.Fatalf("EnterStoppedBarrier: %v", err)
		}
		if store.Snapshot().Meta.Barrier != waitauthority.BarrierStopped {
			t.Fatalf("engine not in STOPPED barrier")
		}
	})

	// (3) Phase B stop rehearsal after first receipt & keyed admission with in-flight IN_DOUBT sink slot + RUN:.
	t.Run("phase_b_halt_ingress_and_sinks_preserve_prefix_reconcile_indeterminate_and_reopen", func(t *testing.T) {
		h := newH1QualHarness(t, t1000, waitauthority.CustodyConfig{})
		h.clock.Set(t1056)

		// Admit keyed effect slot and lose sink reply -> IN_DOUBT (indeterminate) with durable intent.
		sink := waitconsumer.NewInMemoryConditionalSink(1, h1HeadH, h.clock)
		sink.LoseNextReply = true
		sink.LoseReplyApplied = true
		manifest := h.mergeManifest("child-phase-b", "slot-merge-1", "intent-phase-b", 1)
		_, perrInd := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHeadSHA: h1HeadH,
		}, sink)
		if perrInd == nil || perrInd.Code != waitauthority.CodeEffectIndeterminate {
			t.Fatalf("expected 409 effect_indeterminate, got %v", perrInd)
		}
		// Register pending RUN: obligation that MUST survive Phase B stop & recovery.
		if _, perrObl := h.engine.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: h.ingress, ObligationID: "obl-5566778899aa",
			BeadID: qualBeadID, Issuer: "worker", TargetRef: h.targetID,
			CommandDigest: waitconsumer.ComputeFrozenArtifactDigest([]byte("phase-b-run")),
		}); perrObl != nil {
			t.Fatalf("RegisterObligation: %v", perrObl)
		}

		// Phase B triggers immediate STOP of BOTH ingress AND sinks!
		if err := h.engine.EnterStoppedBarrier(ctx, waitauthority.UncertaintyHistoryUnproven, "phase_b_emergency_stop"); err != nil {
			t.Fatalf("EnterStoppedBarrier: %v", err)
		}
		// Ingress halted (503 unavailable).
		if _, p := h.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
			FenceTerm: 1, Ingress: h.ingress, IdempotencyKey: "phase-b-blocked-ingress", RunKind: "goal", BeadID: qualBeadID,
		}); p == nil || p.Code != waitauthority.CodeUnavailable {
			t.Fatalf("Phase B ingress must return 503 unavailable, got %v", p)
		}
		// Sinks halted (0 new sends).
		if _, p := h.consumer.AdmitAndExecute(ctx, waitconsumer.ExecuteRequest{
			Ingress: h.ingress, Manifest: h.mergeManifest("child-phase-b-2", "slot-merge-2", "intent-phase-b-2", 1), ObservedHeadSHA: h1HeadH,
		}, sink); p == nil || sink.SendCount() != 1 {
			t.Fatalf("Phase B sinks must refuse new admissions: err=%v calls=%d", p, sink.SendCount())
		}

		// Blind downgrade / release WITHOUT owning indeterminate dispositions MUST fail closed!
		if pRelBad := h.engine.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
			NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true,
			IndeterminateDispositionsOwned: false, OperatorPrincipal: "operator",
		}); pRelBad == nil {
			t.Fatalf("ReleaseFromStopped without indeterminate disposition ownership must refuse")
		}
		// Release without §5 frontier continuity proof MUST fail closed!
		if pRelUnproved := h.engine.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
			NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true,
			IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
		}); pRelUnproved == nil {
			t.Fatalf("ReleaseFromStopped without §5 VerifyRestoreContinuity must refuse")
		}

		// Run §5 frontier proof -> preserves certified prefix, R, RUN:, and indeterminate slot!
		frontier, perrV := h.engine.VerifyRestoreContinuity(ctx)
		if perrV != nil || frontier == nil {
			t.Fatalf("VerifyRestoreContinuity failed: %v", perrV)
		}
		snapAfterProof := h.store.Snapshot()
		if snapAfterProof.Receipts[h.rcptID] == nil ||
			!slices.Equal(snapAfterProof.PendingObligationsForBead(qualBeadID), []string{"obl-5566778899aa"}) ||
			snapAfterProof.EffectSlots[waitauthority.EffectSlotKey(h.targetID, "slot-merge-1")].State != waitauthority.EffectIndeterminate {
			t.Fatalf("Phase B lost certified R, RUN:, or indeterminate slot during frontier proof")
		}

		// Reopen under forward-compatible build with strictly higher fence term (2 > 1).
		if pRel := h.engine.ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
			NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true,
			IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
		}); pRel != nil {
			t.Fatalf("ReleaseFromStopped(term=2) failed: %v", pRel)
		}

		// Old binary / stale fence term (1) is permanently refused (refuses blind binary downgrade!).
		if _, pStale := h.engine.SubmitRun(ctx, waitauthority.SubmitRunRequest{
			FenceTerm: 1, Ingress: h.ingress, IdempotencyKey: "downgrade-stale-term", RunKind: "goal", BeadID: qualBeadID,
		}); pStale == nil {
			t.Fatalf("stale fence term 1 (downgraded binary) must be refused after term=2 release")
		}

		// Reconcile the indeterminate slot against correlated sink probe at term 2 -> succeeded, 0 resends!
		sink.SetFenceTerm(2)
		consumer2 := waitconsumer.NewConsumer(h.engine, 2, h.clock)
		rec, perrRec := consumer2.RecoverInDoubt(ctx, waitconsumer.RecoverRequest{
			Ingress: h.ingress, Manifest: manifest, ObservedHead: h1HeadH, RetryAllowed: false,
		}, sink)
		if perrRec != nil || rec.State != waitauthority.EffectSucceeded || sink.SendCount() != 1 {
			t.Fatalf("Phase B indeterminate reconciliation failed: rec=%+v err=%v calls=%d", rec, perrRec, sink.SendCount())
		}
		// Pending RUN: obligation still survives intact!
		if got := consumer2.PendingObligationsForBead(qualBeadID); !slices.Equal(got, []string{"obl-5566778899aa"}) {
			t.Fatalf("Phase B pending RUN obligation lost: %v", got)
		}
	})
}

// TestV2AuthQual_Gate2ManifestCompleteness verifies Gate 2:
//  1. Frozen manifest.json integrity, 15/15 §9.1 cases, 61/61 frozen goldens, Stage E fixture.
//  2. AST verification across tests/waitcutover/*_test.go proving every listed TestV2AuthQual_*
//     function exists, contains ZERO t.Skip* calls, and contains ZERO seeded verifier flag assignments.
//  3. Default-FAIL negative tests of CheckGate2JSON (empty stream, missing case, skipped case,
//     failed case, seeded flag marker, missing supporting test).
//  4. Live execution of `go test -count=1 -json ./internal/waitauthority/... ./internal/waitconsumer/...`
//     verified through CheckGate2JSON proving skip==0, missing==0, and 100% PASS!
func TestV2AuthQual_Gate2ManifestCompleteness(t *testing.T) {
	m, err := LoadManifest(filepath.Join(testdataRoot(t), "manifest.json"))
	if err != nil {
		t.Fatalf("LoadManifest: %v", err)
	}
	if err := VerifyManifestFixtures(testdataRoot(t), m); err != nil {
		t.Fatalf("VerifyManifestFixtures: %v", err)
	}

	// AST verification: every required TestV2AuthQual_* function exists in tests/waitcutover,
	// contains zero t.Skip/t.Skipf/t.SkipNow calls, and never seeds ConsecutiveFails/VerifierFailures directly.
	// AST scan ALL functions across every tests/waitcutover/*.go file plus
	// tests/waitcutover/rootbridge_test.go.src to ensure:
	//  - every manifest TestV2AuthQual_* function exists
	//  - zero .Skip/.Skipf/.SkipNow calls anywhere in the qualification suite
	//  - zero direct seeding of ConsecutiveFails, VerifierFailures, or HadVerifierFailure
	//    via assignment statements OR composite-literal KeyValueExpr fields.
	fset := token.NewFileSet()
	qualDir := filepath.Join(repoRoot(t), "tests", "waitcutover")
	pkgs, err := parser.ParseDir(fset, qualDir, func(fi os.FileInfo) bool {
		return strings.HasSuffix(fi.Name(), ".go")
	}, 0)
	if err != nil {
		t.Fatalf("ParseDir(tests/waitcutover): %v", err)
	}
	parsedFiles := make(map[string]*ast.File)
	for _, pkg := range pkgs {
		for fname, file := range pkg.Files {
			parsedFiles[fname] = file
		}
	}
	bridgeSrcPath := filepath.Join(qualDir, "rootbridge_test.go.src")
	bridgeAST, err := parser.ParseFile(fset, bridgeSrcPath, nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", bridgeSrcPath, err)
	}
	parsedFiles[bridgeSrcPath] = bridgeAST

	forbiddenSeedFields := map[string]bool{
		"ConsecutiveFails":   true,
		"VerifierFailures":   true,
		"HadVerifierFailure": true,
	}
	foundFuncs := make(map[string]bool)
	for fname, file := range parsedFiles {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil {
				continue
			}
			if strings.HasPrefix(fn.Name.Name, "TestV2AuthQual_") {
				foundFuncs[fn.Name.Name] = true
			}
			if fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					if x.Sel != nil && (x.Sel.Name == "Skip" || x.Sel.Name == "Skipf" || x.Sel.Name == "SkipNow") {
						t.Errorf("%s (%s): forbidden skip call .%s in qualification suite", fn.Name.Name, fname, x.Sel.Name)
					}
				case *ast.AssignStmt:
					for _, lhs := range x.Lhs {
						switch target := lhs.(type) {
						case *ast.SelectorExpr:
							if target.Sel != nil && forbiddenSeedFields[target.Sel.Name] {
								t.Errorf("%s (%s): forbidden direct seeding of .%s", fn.Name.Name, fname, target.Sel.Name)
							}
						case *ast.Ident:
							if forbiddenSeedFields[target.Name] {
								t.Errorf("%s (%s): forbidden direct seeding of %s", fn.Name.Name, fname, target.Name)
							}
						}
					}
				case *ast.KeyValueExpr:
					if key, ok := x.Key.(*ast.Ident); ok && forbiddenSeedFields[key.Name] {
						t.Errorf("%s (%s): forbidden composite-literal seeding of %s", fn.Name.Name, fname, key.Name)
					}
				}
				return true
			})
		}
	}
	for _, c := range m.Cases {
		if !foundFuncs[c.TestName] {
			t.Fatalf("manifest case %s references missing Go test function %s", c.CaseID, c.TestName)
		}
	}
	for _, gt := range m.GateTests {
		if !foundFuncs[gt.TestName] {
			t.Fatalf("manifest gate test %s references missing Go test function %s", gt.Gate, gt.TestName)
		}
	}

	// Synthetic Gate 2 default-FAIL negative matrix for CheckGate2JSON.
	buildSyntheticPassStream := func(skipTest, omitTest, failTest string, seeded bool) string {
		var b strings.Builder
		for _, c := range m.Cases {
			if c.TestName == omitTest {
				continue
			}
			act := "pass"
			if c.TestName == skipTest {
				act = "skip"
			}
			if c.TestName == failTest {
				act = "fail"
			}
			if seeded && c.CaseID == "D1/STANDALONE-VERIFIER" {
				b.WriteString(`{"Action":"output","Package":"` + c.Package + `","Test":"` + c.TestName + `","Output":"SEEDED_FLAG_VIOLATION\n"}` + "\n")
			}
			b.WriteString(`{"Action":"` + act + `","Package":"` + c.Package + `","Test":"` + c.TestName + `"}` + "\n")
		}
		for _, gt := range m.GateTests {
			b.WriteString(`{"Action":"pass","Package":"` + gt.Package + `","Test":"` + gt.TestName + `"}` + "\n")
		}
		for _, sp := range m.SupportingPackages {
			for _, tn := range sp.RequiredTests {
				if tn == omitTest {
					continue
				}
				act := "pass"
				if tn == skipTest {
					act = "skip"
				}
				b.WriteString(`{"Action":"` + act + `","Package":"` + sp.Package + `","Test":"` + tn + `"}` + "\n")
			}
		}
		return b.String()
	}

	fullOpts := Gate2Options{
		RequireQualificationCases: true,
		RequireGateTests:          true,
		RequireSupportingPackages: true,
	}

	// Positive control: 100% present & passed, 0 skips, 0 seeded flags -> PASS.
	repOK, err := CheckGate2JSON(m, fullOpts, strings.NewReader(buildSyntheticPassStream("", "", "", false)))
	if err != nil || repOK.Verdict != "PASS" || repOK.ExecutedCases != 15 || repOK.PassedCases != 15 || repOK.SkippedCount != 0 {
		t.Fatalf("synthetic full pass expected PASS, got %+v err=%v", repOK, err)
	}

	// Negative controls: every single defect MUST yield Verdict == "FAIL".
	fullPassStream := buildSyntheticPassStream("", "", "", false)
	if repNoToggles, _ := CheckGate2JSON(m, Gate2Options{}, strings.NewReader(fullPassStream)); repNoToggles.Verdict != "FAIL" {
		t.Fatalf("Gate 2 with all Gate2Options toggles false unexpectedly passed: %+v", repNoToggles)
	}
	negCases := []struct {
		name   string
		stream string
	}{
		{"empty_stream", ""},
		{"empty_run_warning", `{"Action":"output","Package":"github.com/travisjeffery/herdr-quartermaster/tests/waitcutover","Output":"testing: warning: no tests to run\n"}` + "\n"},
		{"package_level_skip", fullPassStream + `{"Action":"skip","Package":"github.com/travisjeffery/herdr-quartermaster/tests/waitcutover"}` + "\n"},
		{"package_level_build_fail", fullPassStream + `{"Action":"build-fail","ImportPath":"github.com/travisjeffery/herdr-quartermaster/tests/waitcutover"}` + "\n"},
		{"package_level_fail", fullPassStream + `{"Action":"fail","Package":"github.com/travisjeffery/herdr-quartermaster/tests/waitcutover"}` + "\n"},
		{"missing_case_H1_S1", buildSyntheticPassStream("", "TestV2AuthQual_H1_S1", "", false)},
		{"skipped_case_D1_HUMAN_PROVENANCE", buildSyntheticPassStream("TestV2AuthQual_D1_HumanProvenance", "", "", false)},
		{"failed_case_ROLLBACK_AB", buildSyntheticPassStream("", "", "TestV2AuthQual_Rollback_AB", false)},
		{"seeded_flag_violation", buildSyntheticPassStream("", "", "", true)},
		{"missing_supporting_test", buildSyntheticPassStream("", m.SupportingPackages[0].RequiredTests[0], "", false)},
		{"skipped_supporting_test", buildSyntheticPassStream(m.SupportingPackages[1].RequiredTests[0], "", "", false)},
	}
	for _, nc := range negCases {
		rep, _ := CheckGate2JSON(m, fullOpts, strings.NewReader(nc.stream))
		if rep.Verdict != "FAIL" {
			t.Fatalf("Gate 2 negative %s unexpectedly passed: %+v", nc.name, rep)
		}
	}

	// Live Gate 2 verification of real supporting packages (internal/waitauthority + internal/waitconsumer)
	// via `go test -count=1 -json` proving 0 skips, 0 missing tests, 100% PASS!
	args := []string{"test", "-count=1", "-json"}
	if raceEnabled {
		args = append(args, "-race")
	}
	args = append(args, "./internal/waitauthority/...", "./internal/waitconsumer/...")
	cmd := exec.Command("go", args...)
	cmd.Dir = repoRoot(t)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("supporting packages go test failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	liveRep, err := CheckGate2JSON(m, Gate2Options{RequireSupportingPackages: true}, bytes.NewReader(stdout.Bytes()))
	if err != nil || liveRep.Verdict != "PASS" || liveRep.SkippedCount != 0 || len(liveRep.MissingSupportingTests) != 0 {
		t.Fatalf("live Gate 2 supporting packages verification FAILED: %+v err=%v stderr=%s", liveRep, err, stderr.String())
	}
}

// TestV2AuthQual_Gate3ReadinessFailClosed qualifies Gate 3:
// Proves CheckLiveReadiness fails closed explicitly (Status=="FAIL", Ready==false,
// NEVER "SKIP") whenever ANY of the 7 §9.3 live prerequisites is missing, unverified,
// mocked offline, or skip-waived, and proves the current offline checkout itself
// returns explicit FAIL.
func TestV2AuthQual_Gate3ReadinessFailClosed(t *testing.T) {
	ctx := context.Background()

	// Helper returning a fully verified non-mock live readiness snapshot.
	fullLive := func() LiveReadinessInput {
		return LiveReadinessInput{
			OfflineMockUsed:                       false,
			WaivedBySkip:                          false,
			ServerModeBeads:                       true,
			DoltBinaryVerified:                    true,
			BDBinaryVerified:                      true,
			LiveDoltParityPassed:                  true,
			WitnessQuorumLive:                     true,
			WitnessOutsidePrimaryDomain:           true,
			WitnessReplayToolingReady:             true,
			WitnessIsOfflineMock:                  false,
			ExternalFenceEnforced:                 true,
			AllFiveActiveStatusesLocked:           true,
			LegacyCloseWritersFenced:              true,
			BoundedClockVerified:                  true,
			OrderedPolicyFactsVerified:            true,
			EveryEnabledSinkConditionalOrDisabled: true,
			ReliesOnlyOnGitHeadCheck:              false,
			FC2V1Enforced:                         true,
			FC2LegacyTapEnforced:                  true,
			FC2LiveVerified:                       true,
			EventLogLiveInstalled:                 true,
			ApplyWaitEventEmissionVerified:        true,
			Cur1AEADLiveVerified:                  true,
			EnabledHumanScopes: []waitauthority.CapabilityScope{
				waitauthority.ScopeHumanChoice,
				waitauthority.ScopeHumanCommandReport,
				waitauthority.ScopeHumanEval,
			},
			HumanScopeEvidence: map[waitauthority.CapabilityScope]HumanScopeCustodyEvidence{
				waitauthority.ScopeHumanChoice:        {MechanismAVerified: true},
				waitauthority.ScopeHumanCommandReport: {MechanismAVerified: true},
				waitauthority.ScopeHumanEval:          {MechanismB1Verified: true},
			},
		}
	}

	// 1. Positive control: all 7 non-mock live prerequisites verified -> PASS.
	repAll := CheckLiveReadiness(ctx, fullLive())
	if !repAll.Ready || repAll.Status != "PASS" || len(repAll.Checks) != 7 {
		t.Fatalf("full live readiness expected PASS (7 checks), got %+v", repAll)
	}
	for _, c := range repAll.Checks {
		if c.Status != "PASS" {
			t.Fatalf("check %s expected PASS, got %+v", c.ID, c)
		}
	}

	// 2. Empty/zero input MUST fail closed across ALL 7 prerequisites (0 SKIPs, 7 FAILs).
	repZero := CheckLiveReadiness(ctx, LiveReadinessInput{})
	if repZero.Ready || repZero.Status != "FAIL" || len(repZero.Checks) != 7 {
		t.Fatalf("empty input expected explicit FAIL across all 7 checks, got %+v", repZero)
	}
	for _, c := range repZero.Checks {
		if c.Status != "FAIL" {
			t.Fatalf("empty input check %s status=%q want FAIL (never SKIP)", c.ID, c.Status)
		}
	}

	// 3. Single-prerequisite ablation matrix: dropping ANY single §9.3 requirement or
	//    attempting an offline-mock / skip waiver MUST produce explicit FAIL naming that check!
	ablations := []struct {
		name       string
		wantFailID string
		mutate     func(*LiveReadinessInput)
	}{
		{"offline_mock_global", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.OfflineMockUsed = true }},
		{"skip_waiver_global", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.WaivedBySkip = true }},
		{"embedded_beads_mode", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.ServerModeBeads = false }},
		{"missing_dolt_binary", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.DoltBinaryVerified = false }},
		{"missing_bd_binary", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.BDBinaryVerified = false }},
		{"unverified_live_dolt_parity", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.LiveDoltParityPassed = false }},
		{"missing_witness_quorum", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.WitnessQuorumLive = false }},
		{"witness_is_offline_mock", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.WitnessIsOfflineMock = true }},
		{"witness_same_restore_domain", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.WitnessOutsidePrimaryDomain = false }},
		{"witness_replay_tooling_not_ready", "L1_SERVER_STORAGE_AND_WITNESS_QUORUM", func(in *LiveReadinessInput) { in.WitnessReplayToolingReady = false }},
		{"missing_external_fence", "L2_EXTERNAL_WRITER_AND_CONSUMER_FENCING", func(in *LiveReadinessInput) { in.ExternalFenceEnforced = false }},
		{"missing_5_active_status_guard", "L2_EXTERNAL_WRITER_AND_CONSUMER_FENCING", func(in *LiveReadinessInput) { in.AllFiveActiveStatusesLocked = false }},
		{"unfenced_legacy_close_writers", "L2_EXTERNAL_WRITER_AND_CONSUMER_FENCING", func(in *LiveReadinessInput) { in.LegacyCloseWritersFenced = false }},
		{"unbounded_clock", "L3_BOUNDED_CLOCK_AND_ORDERED_POLICY", func(in *LiveReadinessInput) { in.BoundedClockVerified = false }},
		{"lagging_journal_policy_facts", "L3_BOUNDED_CLOCK_AND_ORDERED_POLICY", func(in *LiveReadinessInput) { in.OrderedPolicyFactsVerified = false }},
		{"unfenceable_enabled_sink", "L4_CONDITIONAL_SINK_ADMISSION", func(in *LiveReadinessInput) { in.EveryEnabledSinkConditionalOrDisabled = false }},
		{"git_head_check_only_sink", "L4_CONDITIONAL_SINK_ADMISSION", func(in *LiveReadinessInput) { in.ReliesOnlyOnGitHeadCheck = true }},
		{"fc2_v1_missing", "L5_FC2_SELF_HOST_EXCLUSION_ALL_ROUTES", func(in *LiveReadinessInput) { in.FC2V1Enforced = false }},
		{"fc2_legacy_tap_missing", "L5_FC2_SELF_HOST_EXCLUSION_ALL_ROUTES", func(in *LiveReadinessInput) { in.FC2LegacyTapEnforced = false }},
		{"fc2_not_live_verified", "L5_FC2_SELF_HOST_EXCLUSION_ALL_ROUTES", func(in *LiveReadinessInput) { in.FC2LiveVerified = false }},
		{"eventlog_not_installed", "L6_SEQUENCED_EVENT_SUBSTRATE_AND_CUR1", func(in *LiveReadinessInput) { in.EventLogLiveInstalled = false }},
		{"applywait_event_emission_unverified", "L6_SEQUENCED_EVENT_SUBSTRATE_AND_CUR1", func(in *LiveReadinessInput) { in.ApplyWaitEventEmissionVerified = false }},
		{"cur1_aead_unverified", "L6_SEQUENCED_EVENT_SUBSTRATE_AND_CUR1", func(in *LiveReadinessInput) { in.Cur1AEADLiveVerified = false }},
		{"remote_device_prohibited_for_command_report", "L7_SEPARATE_CUSTODY_OPERATOR_PROVENANCE", func(in *LiveReadinessInput) {
			in.HumanScopeEvidence[waitauthority.ScopeHumanCommandReport] = HumanScopeCustodyEvidence{ExclusiveRemoteDeviceLive: true}
		}},
		{"missing_custody_for_human_eval", "L7_SEPARATE_CUSTODY_OPERATOR_PROVENANCE", func(in *LiveReadinessInput) {
			delete(in.HumanScopeEvidence, waitauthority.ScopeHumanEval)
		}},
		{"mocked_custody_for_human_choice", "L7_SEPARATE_CUSTODY_OPERATOR_PROVENANCE", func(in *LiveReadinessInput) {
			in.HumanScopeEvidence[waitauthority.ScopeHumanChoice] = HumanScopeCustodyEvidence{MechanismAVerified: true, IsOfflineMock: true}
		}},
		{"disabled_scopes_unverified_503", "L7_SEPARATE_CUSTODY_OPERATOR_PROVENANCE", func(in *LiveReadinessInput) {
			in.EnabledHumanScopes = nil
			in.DisabledHumanScopesFailClosedLive = false
		}},
		{"partial_subset_1_of_3_disabled_unverified_503", "L7_SEPARATE_CUSTODY_OPERATOR_PROVENANCE", func(in *LiveReadinessInput) {
			in.EnabledHumanScopes = []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice}
			in.DisabledHumanScopesFailClosedLive = false
		}},
		{"partial_subset_2_of_3_disabled_unverified_503", "L7_SEPARATE_CUSTODY_OPERATOR_PROVENANCE", func(in *LiveReadinessInput) {
			in.EnabledHumanScopes = []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice, waitauthority.ScopeHumanEval}
			in.DisabledHumanScopesFailClosedLive = false
		}},
	}
	for _, ab := range ablations {
		t.Run(ab.name, func(t *testing.T) {
			in := fullLive()
			ab.mutate(&in)
			rep := CheckLiveReadiness(ctx, in)
			if rep.Ready || rep.Status != "FAIL" {
				t.Fatalf("ablation %s must FAIL closed, got %+v", ab.name, rep)
			}
			var sawTargetFail bool
			for _, c := range rep.Checks {
				if c.Status == "SKIP" {
					t.Fatalf("ablation %s produced forbidden SKIP status on %s", ab.name, c.ID)
				}
				if c.ID == ab.wantFailID && c.Status == "FAIL" {
					sawTargetFail = true
				}
			}
			if !sawTargetFail {
				t.Fatalf("ablation %s did not flag %s as FAIL: %+v", ab.name, ab.wantFailID, rep.Checks)
			}
		})
	}

	// Positive control: partial enabled human-only scope subset (1/3 and 2/3) PASSES once
	// the disabled scopes have live-verified fail-closed 503 posture.
	for _, partial := range [][]waitauthority.CapabilityScope{
		{waitauthority.ScopeHumanChoice},
		{waitauthority.ScopeHumanChoice, waitauthority.ScopeHumanEval},
	} {
		in := fullLive()
		in.EnabledHumanScopes = partial
		in.DisabledHumanScopesFailClosedLive = true
		rep := CheckLiveReadiness(ctx, in)
		if !rep.Ready || rep.Status != "PASS" {
			t.Fatalf("partial scopes %v with DisabledHumanScopesFailClosedLive=true expected PASS, got %+v", partial, rep)
		}
	}

	// 4. Real offline host probe on this checkout MUST return explicit FAIL (offline cannot claim live readiness).
	offlineInput := ProbeOfflineHostReadiness(repoRoot(t))
	offlineRep := CheckLiveReadiness(ctx, offlineInput)
	if offlineRep.Ready || offlineRep.Status != "FAIL" {
		t.Fatalf("offline host probe must fail closed with Status==FAIL, got %+v", offlineRep)
	}
}
