package waitauthority

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net/http"
	"testing"
	"time"
)

func universeVBead(beadID string, status BeadStatus) *BeadRecord {
	b := defaultTaskBead(beadID, status)
	b.RequestedCriteria = []CriterionSpec{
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

func makeCompletePassCriteria(bundleDigest, ctxDigest string) []EvaluatedCriterion {
	return []EvaluatedCriterion{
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

func TestDirectStorageCloseExclusionsAllFiveActiveStatuses(t *testing.T) {
	ctx := context.Background()
	excludedWriters := []string{
		"raw_sql", "bd_close", "bd_proxy", "verify", "orphanfinish",
		"ticker", "stale_binary", "maintenance", "job",
	}

	// All 5 active statuses: open, in_progress, blocked, needs_me, paused.
	if len(ActiveBeadStatuses) != 5 {
		t.Fatalf("expected 5 active bead statuses, got %v", ActiveBeadStatuses)
	}
	for _, st := range ActiveBeadStatuses {
		// ValidateDirectStatusTransition refuses direct non-closed -> closed without ApplyWait stamp.
		if perr := ValidateDirectStatusTransition(st, BeadStatusClosed, false); perr == nil || perr.Code != CodeNotAuthorized {
			t.Fatalf("ValidateDirectStatusTransition(%s -> closed, no stamp) must fail 403, got %v", st, perr)
		}
		if perr := ValidateDirectStatusTransition(st, BeadStatusClosed, true); perr != nil {
			t.Fatalf("ValidateDirectStatusTransition(%s -> closed, with ApplyWait stamp) failed: %v", st, perr)
		}

		eng, store, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T02:27:00Z"), universeVBead(testBeadID, st))
		snapBefore := store.Snapshot()

		// Delegated close & exempt_proven unconditionally refused (503 unsupported_authority).
		for _, mode := range []CloseMode{CloseModeDelegated, CloseModeExemptProven} {
			_, perr := eng.CloseBead(ctx, CloseBeadRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: mode, BeadID: testBeadID,
			})
			if perr == nil || perr.Code != CodeUnsupportedAuthority {
				t.Fatalf("status=%s mode=%s: expected 503 unsupported_authority, got %v", st, mode, perr)
			}
		}

		// Every excluded writer refused across all 5 active statuses.
		for _, w := range excludedWriters {
			_, perr := eng.CloseBead(ctx, CloseBeadRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeRawWriter, WriterKind: w, BeadID: testBeadID,
			})
			wantCode := CodeNotAuthorized
			if w == "verify" || w == "job" {
				wantCode = CodeUnsupportedAuthority
			}
			if perr == nil || perr.Code != wantCode {
				t.Fatalf("status=%s excluded writer %q: expected %s, got %v", st, w, wantCode, perr)
			}
		}

		// reviewloop / council helper cleanup refused on ordinary kind=="task" beads!
		for _, helperWriter := range []string{"reviewloop", "council"} {
			_, perr := eng.CloseBead(ctx, CloseBeadRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeHelperCleanup,
				WriterKind: helperWriter, BeadID: testBeadID,
				HelperArtifactSHA256: "sha256:4f83e46b154c44871aed0f2804a0197eab3692367f36b7555c6df0bc8b10b92e",
			})
			if perr == nil || perr.Code != CodeNotAuthorized {
				t.Fatalf("status=%s helper writer %q on task bead: expected 403 not_authorized, got %v", st, helperWriter, perr)
			}
		}

		if !store.Snapshot().Equal(snapBefore) {
			t.Fatalf("status=%s: all excluded close attempts must leave store completely unchanged", st)
		}
	}

	// Typed helper cleanup SUCCEEDS on internal_review_helper and internal_council_helper ONLY!
	revBead := defaultTaskBead("rev-helper-1", BeadStatusInProgress)
	revBead.Kind = BeadKindInternalReviewHelper
	counBead := defaultTaskBead("coun-helper-1", BeadStatusOpen)
	counBead.Kind = BeadKindInternalCouncilHelper
	engH, storeH, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T02:27:00Z"), revBead, counBead)

	if _, perr := engH.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeHelperCleanup,
		WriterKind: "reviewloop", BeadID: "rev-helper-1",
		HelperArtifactSHA256: "sha256:4f83e46b154c44871aed0f2804a0197eab3692367f36b7555c6df0bc8b10b92e",
	}); perr != nil {
		t.Fatalf("reviewloop close on internal_review_helper failed: %v", perr)
	}
	if _, perr := engH.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeHelperCleanup,
		WriterKind: "council", BeadID: "coun-helper-1",
		HelperArtifactSHA256: "sha256:4f83e46b154c44871aed0f2804a0197eab3692367f36b7555c6df0bc8b10b92e",
	}); perr != nil {
		t.Fatalf("council close on internal_council_helper failed: %v", perr)
	}
	if storeH.Snapshot().Beads["rev-helper-1"].Status != BeadStatusClosed || storeH.Snapshot().Beads["coun-helper-1"].Status != BeadStatusClosed {
		t.Fatalf("typed helper beads were not closed cleanly")
	}
}

func TestUniverseV_Path2_G5a_G5b_G5c_VerifierCoverageAndFreshness(t *testing.T) {
	ctx := context.Background()
	priorFailBundle := "sha256:dda38f8de923563f552f84b473ecfe07f01433d1397efd30ccdadd0f430a1f05"
	repairedBundle := "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e"
	ctxDigest := "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1"

	b := universeVBead(testBeadID, BeadStatusOpen)
	b.EvidenceBundleDigest = priorFailBundle
	eng, store, _, clock, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T02:27:00Z"), b)

	// --- G5(b): Universal candidate-PASS defects rejected across agy, claude, pi, and custom backends with 0 rounds spent! ---
	for _, backend := range []string{"agy", "claude", "pi", "custom-verifier"} {
		snapBefore := store.Snapshot()
		// Defect 1: Incomplete criterion coverage (evaluated 1 of 2; missing c2).
		_, perrInc := eng.CloseBead(ctx, CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
			WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
			CandidateVerdict: &CandidateVerdictInput{
				VerdictID:                     "vrd-bad-inc",
				Backend:                       backend,
				Mode:                          "live-readonly",
				Derived:                       false,
				Verdict:                       "pass",
				EvaluatedCriteria:             makeCompletePassCriteria(priorFailBundle, ctxDigest)[:1],
				EvaluatedDeliverableDigest:    b.DeliverableDigest,
				EvaluatedEvidenceBundleDigest: priorFailBundle,
				VerifierContextDigest:         ctxDigest,
				EvaluatedAt:                   mustParseTime(t, "2026-12-06T02:26:50Z"),
				FreshnessUntil:                mustParseTime(t, "2026-12-06T03:26:50Z"),
			},
		})
		if perrInc == nil || perrInc.Code != CodeCloseUnproven || perrInc.HTTPStatus() != http.StatusConflict {
			t.Fatalf("G5(b) backend=%s incomplete: expected 409 close_unproven, got %v", backend, perrInc)
		}
		det := errorDetailsMap(t, perrInc)
		cp := det["close_proof"].(map[string]any)
		vd := cp["verifier_detail"].(map[string]any)
		if det["verdict_stored_as_pass"] != false || cp["verifier"] != "not_run" ||
			vd["backend"] != backend || vd["unusable_reason"] != "incomplete_criterion_coverage" {
			t.Fatalf("G5(b) backend=%s details mismatch: %v", backend, det)
		}

		// Defect 2: derived == true rejected!
		_, perrDer := eng.CloseBead(ctx, CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
			WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
			CandidateVerdict: &CandidateVerdictInput{
				VerdictID:                     "vrd-bad-der",
				Backend:                       backend,
				Mode:                          "live-readonly",
				Derived:                       true,
				Verdict:                       "pass",
				EvaluatedCriteria:             makeCompletePassCriteria(priorFailBundle, ctxDigest),
				EvaluatedDeliverableDigest:    b.DeliverableDigest,
				EvaluatedEvidenceBundleDigest: priorFailBundle,
				VerifierContextDigest:         ctxDigest,
				EvaluatedAt:                   mustParseTime(t, "2026-12-06T02:26:50Z"),
				FreshnessUntil:                mustParseTime(t, "2026-12-06T03:26:50Z"),
			},
		})
		if perrDer == nil || perrDer.Code != CodeCloseUnproven {
			t.Fatalf("G5(b) backend=%s derived=true: expected 409 close_unproven, got %v", backend, perrDer)
		}

		// Zero rounds spent & store untouched!
		if !store.Snapshot().Equal(snapBefore) || store.Snapshot().Beads[testBeadID].ConsecutiveFails != 0 {
			t.Fatalf("G5(b) backend=%s: defective candidate PASS must spend 0 rounds and leave store unchanged", backend)
		}
	}

	// --- Round 1 substantive FAIL (vrd-1100aa) increments consecutive_fails=1 and records failure ---
	failCriteria := makeCompletePassCriteria(priorFailBundle, ctxDigest)
	failCriteria[1].Pass = false
	failCriteria[1].Status = "fail"
	clock.Set(mustParseTime(t, "2026-12-06T02:27:30Z"))
	_, perrFail := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
		CandidateVerdict: &CandidateVerdictInput{
			VerdictID:                     "vrd-1100aa",
			Backend:                       "agy",
			Mode:                          "live-readonly",
			Verdict:                       "fail",
			EvaluatedCriteria:             failCriteria,
			EvaluatedDeliverableDigest:    b.DeliverableDigest,
			EvaluatedEvidenceBundleDigest: priorFailBundle,
			VerifierContextDigest:         ctxDigest,
			EvaluatedAt:                   mustParseTime(t, "2026-12-06T02:27:30Z"),
			FreshnessUntil:                mustParseTime(t, "2026-12-06T03:27:30Z"),
		},
	})
	if perrFail == nil || perrFail.Code != CodeCloseUnproven {
		t.Fatalf("Round 1 substantive FAIL: expected 409 close_unproven, got %v", perrFail)
	}
	if store.Snapshot().Beads[testBeadID].ConsecutiveFails != 1 || len(store.Snapshot().Beads[testBeadID].VerifierFailures) != 1 {
		t.Fatalf("Round 1 FAIL must persist consecutive_fails=1 and VerifierFailures")
	}

	// Repair attempt with UNCHANGED evidence bundle refused!
	_, perrUnchanged := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
		CandidateVerdict: &CandidateVerdictInput{
			VerdictID:                     "vrd-same-bundle",
			Backend:                       "agy",
			Mode:                          "live-readonly",
			Verdict:                       "pass",
			RepairOfVerdictID:             strPtr("vrd-1100aa"),
			EvaluatedCriteria:             makeCompletePassCriteria(priorFailBundle, ctxDigest),
			EvaluatedDeliverableDigest:    b.DeliverableDigest,
			EvaluatedEvidenceBundleDigest: priorFailBundle,
			VerifierContextDigest:         ctxDigest,
			EvaluatedAt:                   mustParseTime(t, "2026-12-06T02:28:00Z"),
			FreshnessUntil:                mustParseTime(t, "2026-12-06T03:28:00Z"),
		},
	})
	if perrUnchanged == nil || perrUnchanged.Code != CodeCloseUnproven {
		t.Fatalf("repair PASS with unchanged evidence bundle must be refused, got %v", perrUnchanged)
	}

	// Update bead's current evidence bundle digest to repairedBundle (simulated via fresh witness-synced snapshot for G5(c)).
	snapRepaired := store.Snapshot()
	snapRepaired.Beads[testBeadID].EvidenceBundleDigest = repairedBundle
	store2 := NewMemoryStore(snapRepaired)
	witness2, _ := NewInMemoryWitness(snapRepaired)
	clock2 := NewFixedClock(mustParseTime(t, "2026-12-06T02:29:00Z"))
	eng2, _ := NewEngine(EngineConfig{}, store2, witness2, clock2)

	// --- G5(c): Fresh complete-coverage bound repair PASS (vrd-2200bb) closes work-0142 cleanly! ---
	respG5c, perrG5c := eng2.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
		CandidateVerdict: &CandidateVerdictInput{
			VerdictID:                     "vrd-2200bb",
			Backend:                       "agy",
			Mode:                          "live-readonly",
			Verdict:                       "pass",
			RepairOfVerdictID:             strPtr("vrd-1100aa"),
			EvaluatedCriteria:             makeCompletePassCriteria(repairedBundle, ctxDigest),
			EvaluatedDeliverableDigest:    b.DeliverableDigest,
			EvaluatedEvidenceBundleDigest: repairedBundle,
			VerifierContextDigest:         ctxDigest,
			EvaluatedAt:                   mustParseTime(t, "2026-12-06T02:28:00Z"),
			FreshnessUntil:                mustParseTime(t, "2026-12-06T03:28:00Z"),
		},
	})
	if perrG5c != nil {
		t.Fatalf("G5(c) standalone verifier close failed: %v", perrG5c)
	}
	recG5c := respG5c.StoredRecord.(StandaloneVerifierCloseRecord)
	if recG5c.TaskState != BeadStatusClosed || recG5c.CloseAdmissions != 1 || recG5c.ExemptAdmissions != 0 ||
		recG5c.Authorization.EvaluationState != EvalVerifierPassed || recG5c.CloseProof.Verifier != VerifierPass {
		t.Fatalf("G5(c) commit record mismatch: %+v", recG5c)
	}

	// --- G5(a): Reusing prior PASS at EXACT freshness_until equality (03:28:00Z) refuses 409 close_unproven with verifier: "not_run" (NEVER "stale"!) ---
	bExp := universeVBead(testBeadID, BeadStatusOpen)
	bExp.EvidenceBundleDigest = repairedBundle
	bExp.LatestVerifierPass = &VerifierVerdict{
		VerdictID:                     "vrd-2200bb",
		Backend:                       "agy",
		Mode:                          "live-readonly",
		Outcome:                       VerifierPass,
		BeadIncarnation:               1,
		CriteriaRev:                   1,
		CriteriaDigest:                bExp.CriteriaDigest,
		RequestedCriterionIDs:         []string{"c1", "c2"},
		EvaluatedCriteria:             makeCompletePassCriteria(repairedBundle, ctxDigest),
		EvaluatedDeliverableDigest:    bExp.DeliverableDigest,
		EvaluatedEvidenceBundleDigest: repairedBundle,
		VerifierContextDigest:         ctxDigest,
		EvaluatedAt:                   mustParseTime(t, "2026-12-06T02:28:00Z"),
		FreshnessUntil:                mustParseTime(t, "2026-12-06T03:28:00Z"),
	}
	engExp, storeExp, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T03:28:00Z"), bExp)
	_, perrG5a := engExp.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5, ReusePriorVerdict: true,
	})
	if perrG5a == nil || perrG5a.Code != CodeCloseUnproven {
		t.Fatalf("G5(a) exact freshness equality 03:28:00Z: expected 409 close_unproven, got %v", perrG5a)
	}
	detG5a := errorDetailsMap(t, perrG5a)
	cpG5a := detG5a["close_proof"].(map[string]any)
	vdG5a := cpG5a["verifier_detail"].(map[string]any)
	if cpG5a["verifier"] != "not_run" || vdG5a["unusable_reason"] != "verdict_expired" || vdG5a["freshness_until"] != "2026-12-06T03:28:00Z" {
		t.Fatalf("G5(a) must emit verifier=='not_run' (never 'stale') and unusable_reason=='verdict_expired', got %v", detG5a)
	}
	if storeExp.Snapshot().Beads[testBeadID].Status != BeadStatusOpen {
		t.Fatalf("G5(a) must leave bead open")
	}
}

func TestUniverseV_Path1_G6a_G6b_G6c_AndMinimalCarrierEvalAck(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()

	// --- G6(a): Unprovisioned single-UID host holds Path 1 disabled fail-closed (503, protected_lookups == 0) across open/closed/absent ---
	engUnprov, storeUnprov, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T02:35:00Z"),
		universeVBead(testBeadID, BeadStatusOpen), universeVBead("work-closed", BeadStatusClosed))
	var firstG6aWire []byte
	for _, bid := range []string{testBeadID, "work-closed", "work-absent"} {
		storeUnprov.ResetProtectedLookups()
		// Unauthenticated -> generic sanitized 403 FIRST!
		_, errUnauth := engUnprov.CloseBead(ctx, CloseBeadRequest{
			FenceTerm: 1, Ingress: tierAUnentitledIngress(false), Mode: CloseModeDirectHumanEval, BeadID: bid,
		})
		assertGenericSanitized403(t, errUnauth)
		// Authenticated local caller -> 503 unsupported_authority with ONLY 3 non-object-disclosing keys!
		_, errG6a := engUnprov.CloseBead(ctx, CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeDirectHumanEval, BeadID: bid,
		})
		if errG6a == nil || errG6a.Code != CodeUnsupportedAuthority || storeUnprov.TotalProtectedLookups() != 0 {
			t.Fatalf("G6(a) bid=%s: expected 503 with protected_lookups==0, got %v (lookups=%d)", bid, errG6a, storeUnprov.TotalProtectedLookups())
		}
		det := errorDetailsMap(t, errG6a)
		if len(det) != 3 || det["close_path"] != "human_evaluated" || det["operation_scope"] != "human_eval" || det["reason"] != "operator_provenance_unverified" {
			t.Fatalf("G6(a) details must have ONLY 3 static keys, got %v", det)
		}
		_, raw := wireSHA256Hex(t, errG6a.Envelope())
		if firstG6aWire == nil {
			firstG6aWire = raw
		} else if !bytes.Equal(firstG6aWire, raw) {
			t.Fatalf("G6(a) wire bytes must be byte-identical across open/closed/absent")
		}
	}

	// --- G6(b) & G6(c): Configured Path 1 across 0, 1, 2 unrelated sibling beads ---
	var prevCarrierEvalWire []byte
	for sibCount := 0; sibCount <= 2; sibCount++ {
		beads := []*BeadRecord{universeVBead(testBeadID, BeadStatusOpen), universeVBead("work-closed", BeadStatusClosed)}
		beads[0].VerifierFailures = []VerifierFailureRecord{{VerdictID: "vrd-1100aa", Backend: "agy", Round: 1}}
		for i := 0; i < sibCount; i++ {
			id := "work-sib-1"
			if i == 1 {
				id = "work-sib-2"
			}
			beads = append(beads, universeVBead(id, BeadStatusOpen))
		}
		eng, store, _, clock, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T02:32:00Z"), beads...)

		// G6(b): Tier (a) local worker claiming --by human fails BEFORE lookup with generic 403 (92a8e0f1...) across open/closed/absent!
		if sibCount == 0 {
			snapBefore := store.Snapshot()
			for _, bid := range []string{testBeadID, "work-closed", "work-absent"} {
				store.ResetProtectedLookups()
				_, errG6b := eng.CloseBead(ctx, CloseBeadRequest{
					FenceTerm: 1, Ingress: tierAUnentitledIngress(true), Mode: CloseModeDirectHumanEval, BeadID: bid,
				})
				assertGenericSanitized403(t, errG6b)
				if store.TotalProtectedLookups() != 0 {
					t.Fatalf("G6(b) bid=%s must have protected_lookups==0", bid)
				}
			}
			if !store.Snapshot().Equal(snapBefore) {
				t.Fatalf("G6(b) must leave store unchanged")
			}
		}

		// Issue G6(c) human_eval challenge at 02:32:00Z (expires 02:37:00Z).
		chg, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress("op-eval-signer-key-1"), Scope: ScopeHumanEval,
			ChallengeIDHint: "chg-778899aabbcc", NonceHint: "eval-nonce-v10-universe-v-01",
			BeadID: testBeadID, PriorFailuresAcknowledged: []string{"vrd-1100aa"},
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(G6c): %v", perr)
		}
		priorDig, _, _ := ComputePriorFailuresAcknowledgedDigest([]string{"vrd-1100aa"})
		preG6c, perr := (HumanEvalSigningInput{
			BeadID:                          testBeadID,
			BeadIncarnation:                 1,
			CriteriaDigest:                  "sha256:bca679b4e902049d4d5fdcf6b722e7326a9241cae365dbf7ba2c5be404595b2a",
			CriteriaRev:                     1,
			EvalChallengeID:                 chg.ChallengeID,
			EvalNonce:                       chg.Nonce,
			EvaluatedDeliverableDigest:      "sha256:e021f3a85dc4d703a35b2fcbc08ab30023ebe10ca11262bccd663f31d0e3e63d",
			EvaluatedEvidenceBundleDigest:   "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e",
			ExpiresAt:                       "2026-12-06T02:37:00Z",
			HistoryLineage:                  testInstallID,
			InstallationID:                  testInstallID,
			IssuedAt:                        "2026-12-06T02:32:00Z",
			OperatorChannelID:               "op-eval-signer-key-1",
			PriorFailuresAcknowledgedDigest: priorDig,
		}).ValidateAndBuildPreimage()
		if perr != nil {
			t.Fatalf("preimage G6c: %v", perr)
		}
		sigG6c := ed25519.Sign(ks.evalPriv, preG6c)

		// Commit G6(c) via Tier (b) signed-only carrier -> closed 9-key MinimalCarrierAckEval, byte-identical across 0/1/2 siblings!
		clock.Set(mustParseTime(t, "2026-12-06T02:35:00Z"))
		reqG6c := CloseBeadRequest{
			FenceTerm: 1, Ingress: tierBCarrierIngress("op-eval-signer-key-1", false),
			Mode: CloseModeDirectHumanEval, BeadID: testBeadID,
			EvalChallengeID: chg.ChallengeID, EvalNonce: chg.Nonce,
			PriorFailuresAcknowledged:     []string{"vrd-1100aa"},
			EvaluatedDeliverableDigest:    "sha256:e021f3a85dc4d703a35b2fcbc08ab30023ebe10ca11262bccd663f31d0e3e63d",
			EvaluatedEvidenceBundleDigest: "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e",
			AttestationIDHint:             "att-3300cc",
			OperatorProof:                 &OperatorProof{OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: sigG6c},
		}
		resp, perr := eng.CloseBead(ctx, reqG6c)
		if perr != nil {
			t.Fatalf("G6(c) CloseBead(sib=%d): %v", sibCount, perr)
		}
		ack, ok := resp.WireResponse.(MinimalCarrierAckEval)
		if !ok || ack.BeadID != testBeadID || ack.BeadIncarnation != 1 || ack.EvalChallengeID != "chg-778899aabbcc" ||
			ack.SignedPayloadDigest != "sha256:c705afcabd5607166c7894ca8e077f3eeac5ac5344e291a381b469ff254dfdcc" {
			t.Fatalf("G6(c) minimal 9-key Tier (b) ack mismatch: %#v", resp.WireResponse)
		}
		_, rawAck := wireSHA256Hex(t, ack)
		if prevCarrierEvalWire != nil && !bytes.Equal(prevCarrierEvalWire, rawAck) {
			t.Fatalf("G6(c) Tier (b) carrier ack must be byte-identical across 0/1/2 siblings")
		}
		prevCarrierEvalWire = rawAck

		// Stored record preserves full G6(c) fields!
		stored := resp.StoredRecord.(DirectHumanEvalCloseRecord)
		if stored.TaskState != BeadStatusClosed || stored.CloseAdmissions != 1 || stored.ExemptAdmissions != 0 ||
			stored.Authorization.EvaluationState != EvalHumanEvaluated ||
			stored.CloseProof.Verifier != VerifierNotRun ||
			stored.CloseProof.HumanEvaluation.AttestationID != "att-3300cc" {
			t.Fatalf("G6(c) stored record mismatch: %+v", stored)
		}

		// Replay separation: Tier (b) -> generic 403 (92a8e0f1...), Tier (c) -> 409 nonce_spent!
		_, errReplayB := eng.CloseBead(ctx, reqG6c)
		assertGenericSanitized403(t, errReplayB)
		reqReplayC := reqG6c
		reqReplayC.Ingress = tierCOperatorIngress("op-eval-signer-key-1")
		_, errReplayC := eng.CloseBead(ctx, reqReplayC)
		if errReplayC == nil || errReplayC.Code != CodeNonceSpent {
			t.Fatalf("G6(c) Tier (c) replay: expected 409 nonce_spent, got %v", errReplayC)
		}
	}
}

func TestPath1HumanEvalUnacknowledgedFailuresAndUnsignedRelay(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	b := universeVBead(testBeadID, BeadStatusOpen)
	b.VerifierFailures = []VerifierFailureRecord{
		{VerdictID: "vrd-1100aa", Backend: "agy", Round: 1, EvaluatedAt: mustParseTime(t, "2026-12-06T02:25:00Z")},
		{VerdictID: "vrd-2200bb", Backend: "agy", Round: 2, EvaluatedAt: mustParseTime(t, "2026-12-06T02:30:00Z")},
	}
	eng, store, _, clock, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T02:32:00Z"), b)

	// Unsigned relayed human_eval must fail closed BEFORE lookup (protected_lookups == 0) with generic 403!
	store.ResetProtectedLookups()
	_, errRelay := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierBCarrierIngress("op-eval-signer-key-1", false),
		Mode: CloseModeDirectHumanEval, BeadID: testBeadID,
		EvalChallengeID: "chg-778899aabbcc", EvalNonce: "eval-nonce-v10-universe-v-01",
		EvaluatedDeliverableDigest: b.DeliverableDigest, EvaluatedEvidenceBundleDigest: b.EvidenceBundleDigest,
	})
	assertGenericSanitized403(t, errRelay)
	if store.TotalProtectedLookups() != 0 {
		t.Fatalf("unsigned relayed human_eval must fail pre-lookup (protected_lookups==0)")
	}

	// Challenge acknowledging only vrd-1100aa (omitting vrd-2200bb) must be refused on Path 1 close!
	chg, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-eval-signer-key-1"), Scope: ScopeHumanEval,
		BeadID: testBeadID, PriorFailuresAcknowledged: []string{"vrd-1100aa"},
	})
	if perr != nil {
		t.Fatalf("IssueChallenge partial ack: %v", perr)
	}
	clock.Set(mustParseTime(t, "2026-12-06T02:34:00Z"))
	_, errPartial := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-eval-signer-key-1"),
		Mode: CloseModeDirectHumanEval, BeadID: testBeadID,
		EvalChallengeID: chg.ChallengeID, EvalNonce: chg.Nonce,
		PriorFailuresAcknowledged:     []string{"vrd-1100aa"},
		EvaluatedDeliverableDigest:    b.DeliverableDigest,
		EvaluatedEvidenceBundleDigest: b.EvidenceBundleDigest,
		OperatorProof:                 &OperatorProof{OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if errPartial == nil || errPartial.Code != CodeCloseUnproven || errorDetailsMap(t, errPartial)["reason"] != "unacknowledged_prior_verifier_failures" {
		t.Fatalf("partial failure ack must refuse 409 unacknowledged_prior_verifier_failures, got %v", errPartial)
	}
}

func TestReusableVerifierPassSupersededByLaterFailure(t *testing.T) {
	ctx := context.Background()
	bundle := "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e"
	ctxDig := "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1"
	b := universeVBead(testBeadID, BeadStatusOpen)
	b.EvidenceBundleDigest = bundle
	b.LatestVerifierPass = &VerifierVerdict{
		VerdictID:                     "vrd-pass-old",
		Backend:                       "agy",
		Mode:                          "live-readonly",
		Outcome:                       VerifierPass,
		BeadIncarnation:               1,
		CriteriaRev:                   1,
		CriteriaDigest:                b.CriteriaDigest,
		RequestedCriterionIDs:         []string{"c1", "c2"},
		EvaluatedCriteria:             makeCompletePassCriteria(bundle, ctxDig),
		EvaluatedDeliverableDigest:    b.DeliverableDigest,
		EvaluatedEvidenceBundleDigest: bundle,
		VerifierContextDigest:         ctxDig,
		EvaluatedAt:                   mustParseTime(t, "2026-12-06T02:28:00Z"),
		FreshnessUntil:                mustParseTime(t, "2026-12-06T03:28:00Z"),
	}
	b.VerifierFailures = []VerifierFailureRecord{
		{VerdictID: "vrd-fail-newer", Backend: "agy", Round: 1, EvaluatedAt: mustParseTime(t, "2026-12-06T02:29:00Z")},
	}
	eng, _, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T02:30:00Z"), b)
	_, perr := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5, ReusePriorVerdict: true,
	})
	if perr == nil || perr.Code != CodeCloseUnproven {
		t.Fatalf("PASS superseded by later failure must refuse 409 close_unproven, got %v", perr)
	}
}

func TestDirectStatusTransitionCaseInsensitiveAnyNonClosed(t *testing.T) {
	for _, tc := range []struct {
		from  BeadStatus
		to    BeadStatus
		stamp bool
		block bool
	}{
		{BeadStatus("deferred"), BeadStatusClosed, false, true},
		{BeadStatus("custom_state"), BeadStatusClosed, false, true},
		{BeadStatusOpen, BeadStatus("CLOSED"), false, true},
		{BeadStatus("deferred"), BeadStatus("Closed"), false, true},
		{BeadStatus("open"), BeadStatus(" closed "), false, true},
		{BeadStatus("deferred"), BeadStatus(" CLOSED "), false, true},
		{BeadStatus(""), BeadStatus("CLOSED"), false, true},
		{BeadStatusClosed, BeadStatusClosed, false, false},
		{BeadStatus("CLOSED"), BeadStatus("closed"), false, false},
		{BeadStatus("deferred"), BeadStatus("CLOSED"), true, false},
	} {
		err := ValidateDirectStatusTransition(tc.from, tc.to, tc.stamp)
		if tc.block && (err == nil || err.Code != CodeNotAuthorized) {
			t.Fatalf("from=%q to=%q stamp=%v: expected 403 not_authorized, got %v", tc.from, tc.to, tc.stamp, err)
		}
		if !tc.block && err != nil {
			t.Fatalf("from=%q to=%q stamp=%v: expected nil, got %v", tc.from, tc.to, tc.stamp, err)
		}
	}
}

func TestSubstantiveVerifierFailClearsPriorPassAndDefaultsZeroEvaluatedAt(t *testing.T) {
	ctx := context.Background()
	bundle := "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e"
	ctxDig := "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1"
	now := mustParseTime(t, "2026-12-06T02:30:00Z")

	b := universeVBead(testBeadID, BeadStatusOpen)
	b.EvidenceBundleDigest = bundle
	b.LatestVerifierPass = &VerifierVerdict{
		VerdictID:                     "vrd-pass-prior",
		Backend:                       "agy",
		Mode:                          "live-readonly",
		Outcome:                       VerifierPass,
		BeadIncarnation:               1,
		CriteriaRev:                   1,
		CriteriaDigest:                b.CriteriaDigest,
		RequestedCriterionIDs:         []string{"c1", "c2"},
		EvaluatedCriteria:             makeCompletePassCriteria(bundle, ctxDig),
		EvaluatedDeliverableDigest:    b.DeliverableDigest,
		EvaluatedEvidenceBundleDigest: bundle,
		VerifierContextDigest:         ctxDig,
		EvaluatedAt:                   mustParseTime(t, "2026-12-06T02:28:00Z"),
		FreshnessUntil:                mustParseTime(t, "2026-12-06T03:28:00Z"),
	}
	eng, store, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, b)

	// Record a substantive verifier FAIL with zero EvaluatedAt (time.Time{}).
	failCriteria := makeCompletePassCriteria(bundle, ctxDig)
	failCriteria[1].Pass = false
	failCriteria[1].Status = "fail"
	_, errFail := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
		CandidateVerdict: &CandidateVerdictInput{
			VerdictID: "vrd-fail-zero-ts", Backend: "claude", Verdict: "fail",
			EvaluatedCriteria:             failCriteria,
			EvaluatedDeliverableDigest:    b.DeliverableDigest,
			EvaluatedEvidenceBundleDigest: bundle,
			VerifierContextDigest:         ctxDig,
			// Intentionally omit EvaluatedAt (zero time.Time{}).
		},
	})
	if errFail == nil || errFail.Code != CodeCloseUnproven {
		t.Fatalf("substantive fail: expected 409 close_unproven, got %v", errFail)
	}

	storedBead := store.Snapshot().Beads[testBeadID]
	if storedBead.LatestVerifierPass != nil {
		t.Fatalf("substantive verifier fail must clear LatestVerifierPass, got %+v", storedBead.LatestVerifierPass)
	}
	if len(storedBead.VerifierFailures) != 1 || !storedBead.VerifierFailures[0].EvaluatedAt.Equal(now) {
		t.Fatalf("substantive verifier fail must default zero EvaluatedAt to now (%s), got %+v", now, storedBead.VerifierFailures)
	}

	// Subsequent ReusePriorVerdict=true MUST refuse (cannot close with cleared PASS)!
	if _, errReuse := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5, ReusePriorVerdict: true,
	}); errReuse == nil || errReuse.Code != CodeCloseUnproven {
		t.Fatalf("ReusePriorVerdict after substantive fail must fail 409 close_unproven, got %v", errReuse)
	}

	// Defense-in-depth: ValidateReusableVerifierPass also rejects if a stored VerifierFailureRecord has zero EvaluatedAt.
	bDirect := universeVBead(testBeadID, BeadStatusOpen)
	bDirect.EvidenceBundleDigest = bundle
	bDirect.LatestVerifierPass = b.LatestVerifierPass
	bDirect.VerifierFailures = []VerifierFailureRecord{{VerdictID: "vrd-fail-zero-direct", Backend: "agy", Round: 1}}
	if errDirect := ValidateReusableVerifierPass(bDirect, now); errDirect == nil || errDirect.Code != CodeCloseUnproven {
		t.Fatalf("ValidateReusableVerifierPass must reject zero-timestamp failure record, got %v", errDirect)
	}
}

func TestVerifierRejectsInvalidVerdictIDAndZeroPassEvaluatedAt(t *testing.T) {
	ctx := context.Background()
	bundle := "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e"
	ctxDig := "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1"
	now := mustParseTime(t, "2026-12-06T02:30:00Z")

	b := universeVBead(testBeadID, BeadStatusOpen)
	b.EvidenceBundleDigest = bundle
	eng, store, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, b)

	// 1. Candidate PASS with invalid VerdictID MUST fail before storing!
	if _, errID := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
		CandidateVerdict: &CandidateVerdictInput{
			VerdictID: "bad verdict id!", Backend: "agy", Mode: "live-readonly", Verdict: "pass",
			EvaluatedCriteria:             makeCompletePassCriteria(bundle, ctxDig),
			EvaluatedDeliverableDigest:    b.DeliverableDigest,
			EvaluatedEvidenceBundleDigest: bundle,
			VerifierContextDigest:         ctxDig,
			EvaluatedAt:                   now, FreshnessUntil: now.Add(time.Hour),
		},
	}); errID == nil || errID.Code != CodeCloseUnproven {
		t.Fatalf("invalid PASS VerdictID must fail 409 close_unproven, got %v", errID)
	}

	// 2. Candidate PASS with zero EvaluatedAt MUST fail before storing!
	if _, errZero := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
		CandidateVerdict: &CandidateVerdictInput{
			VerdictID: "vrd-zero-pass", Backend: "agy", Mode: "live-readonly", Verdict: "pass",
			EvaluatedCriteria:             makeCompletePassCriteria(bundle, ctxDig),
			EvaluatedDeliverableDigest:    b.DeliverableDigest,
			EvaluatedEvidenceBundleDigest: bundle,
			VerifierContextDigest:         ctxDig,
			FreshnessUntil:                now.Add(time.Hour),
		},
	}); errZero == nil || errZero.Code != CodeCloseUnproven {
		t.Fatalf("zero EvaluatedAt on PASS must fail 409 close_unproven, got %v", errZero)
	}

	// 3. Candidate FAIL with invalid VerdictID MUST be rejected as malformed (0 rounds spent, 0 recorded failures)!
	failCriteria := makeCompletePassCriteria(bundle, ctxDig)
	failCriteria[0].Pass = false
	failCriteria[0].Status = "fail"
	if _, errBadFail := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
		CandidateVerdict: &CandidateVerdictInput{
			VerdictID: "bad fail id!", Backend: "agy", Mode: "live-readonly", Verdict: "fail",
			EvaluatedCriteria:             failCriteria,
			EvaluatedDeliverableDigest:    b.DeliverableDigest,
			EvaluatedEvidenceBundleDigest: bundle,
			VerifierContextDigest:         ctxDig,
			EvaluatedAt:                   now,
		},
	}); errBadFail == nil || errBadFail.Code != CodeCloseUnproven {
		t.Fatalf("invalid FAIL VerdictID must fail 409 close_unproven, got %v", errBadFail)
	}
	sb := store.Snapshot().Beads[testBeadID]
	if sb.ConsecutiveFails != 0 || len(sb.VerifierFailures) != 0 || sb.LatestVerifierPass != nil {
		t.Fatalf("malformed verifier verdicts must leave 0 fails / 0 stored passes, got fails=%d history=%d pass=%v",
			sb.ConsecutiveFails, len(sb.VerifierFailures), sb.LatestVerifierPass)
	}
}

func TestSubstantiveFailRejectsUnboundDigestsPreventingRepairBypass(t *testing.T) {
	ctx := context.Background()
	bundle := "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e"
	ctxDig := "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1"
	wrongDig := "sha256:0000000000000000000000000000000000000000000000000000000000000001"
	now := mustParseTime(t, "2026-12-06T02:30:00Z")

	b := universeVBead(testBeadID, BeadStatusOpen)
	b.EvidenceBundleDigest = bundle
	eng, store, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, b)

	failCriteria := makeCompletePassCriteria(bundle, ctxDig)
	failCriteria[1].Pass = false
	failCriteria[1].Status = "fail"

	cases := []struct {
		name  string
		deliv string
		bund  string
		vctx  string
	}{
		{"empty_evidence_bundle", b.DeliverableDigest, "", ctxDig},
		{"mismatched_evidence_bundle", b.DeliverableDigest, wrongDig, ctxDig},
		{"empty_deliverable", "", bundle, ctxDig},
		{"mismatched_deliverable", wrongDig, bundle, ctxDig},
		{"empty_verifier_context", b.DeliverableDigest, bundle, ""},
		{"mismatched_verifier_context", b.DeliverableDigest, bundle, wrongDig},
	}
	for _, tc := range cases {
		_, errFail := eng.CloseBead(ctx, CloseBeadRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
			WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
			CandidateVerdict: &CandidateVerdictInput{
				VerdictID: "vrd-unbound-fail", Backend: "agy", Mode: "live-readonly", Verdict: "fail",
				EvaluatedCriteria:             failCriteria,
				EvaluatedDeliverableDigest:    tc.deliv,
				EvaluatedEvidenceBundleDigest: tc.bund,
				VerifierContextDigest:         tc.vctx,
				EvaluatedAt:                   now,
			},
		})
		if errFail == nil || errFail.Code != CodeCloseUnproven {
			t.Fatalf("%s: expected 409 close_unproven, got %v", tc.name, errFail)
		}
		sb := store.Snapshot().Beads[testBeadID]
		if sb.ConsecutiveFails != 0 || len(sb.VerifierFailures) != 0 {
			t.Fatalf("%s: unbound FAIL must not persist substantive failure (got fails=%d history=%d)", tc.name, sb.ConsecutiveFails, len(sb.VerifierFailures))
		}
	}
}
