package waitauthority

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net/http"
	"strings"
	"testing"
)

func publishOpenDecisionAndTarget(t *testing.T, eng *Engine, decisionID, targetRef, authDigest, answerBy string) {
	t.Helper()
	ctx := context.Background()
	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		RunKind: "verb", Verb: "MERGE", BeadID: testBeadID,
		IdempotencyKey: "key-" + targetRef, RunIDHint: targetRef,
		HeadSHA: testHeadSHA,
	}); perr != nil {
		t.Fatalf("SubmitRun(%s): %v", targetRef, perr)
	}
	exp := mustParseTime(t, answerBy)
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		DecisionID: decisionID, Rev: 1, BeadID: testBeadID, TargetRef: targetRef,
		TargetAttempt: 1, AuthDigest: authDigest, ExpiresAt: &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision(%s): %v", decisionID, perr)
	}
}

func TestUniverseS_G8g1_G8g2_G8g3_G8g5_EndToEnd(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	_, canon1, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	_, canonMut, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g2MutatedPretty))
	badStock1 := stockGoBadEncodeManifest(t, manifestG8g1Pretty)
	reason1 := "Rebased target PR onto updated main; re-present with new head SHA."

	// --- G8g-1 + G8g-2(a)/(b)/(c) ---
	eng, store, _, clock, verifyCalls := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, eng, "dec-8e9f0a1b2c3d", "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		"sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449", "2026-12-06T12:00:00Z")

	chg1, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		ChallengeIDHint: "chg-66778899aabb", NonceHint: "nonce-v11-universe-s-supersede-01",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge(G8g-1): %v", perr)
	}
	_, sig1, _, perr := PrepareAndSignSupersede(ks.choicePriv, canon1, reason1, HumanChoiceSigningInput{
		AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg1.ChallengeID,
		ConfirmNonce: chg1.Nonce, DecisionID: "dec-8e9f0a1b2c3d", ExpiresAt: "2026-12-06T10:15:00Z",
		HistoryLineage: testInstallID, InstallationID: testInstallID, IssuedAt: "2026-12-06T10:10:00Z",
		OperatorChannelID: "op-signer-key-1", Rev: 1, TargetRef: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
	})
	if perr != nil {
		t.Fatalf("PrepareAndSignSupersede(G8g-1): %v", perr)
	}

	clock.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
	snapBeforeG8g2 := store.Snapshot()

	// G8g-2(a): stock-Go 1,998 B manifest paired with valid sig AND dummy sig -> byte-identical wire, verify_calls == 0!
	dummySig := bytes.Repeat([]byte{0xAB}, ed25519.SignatureSize)
	verifyCalls.Store(0)
	_, err2aValid := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: badStock1, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig1},
	})
	_, err2aDummy := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: badStock1, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: dummySig},
	})
	if verifyCalls.Load() != 0 {
		t.Fatalf("G8g-2(a): expected verify_calls==0, got %d", verifyCalls.Load())
	}
	_, raw2aValid := wireSHA256Hex(t, err2aValid.Envelope())
	_, raw2aDummy := wireSHA256Hex(t, err2aDummy.Envelope())
	if !bytes.Equal(raw2aValid, raw2aDummy) {
		t.Fatalf("G8g-2(a) valid-sig and dummy-sig must produce byte-identical wire output")
	}
	det2a := errorDetailsMap(t, err2aValid)
	if det2a["mismatch_case"] != "non_canonical_manifest_bytes" ||
		det2a["submitted_manifest_byte_length"].(float64) != 1998 ||
		det2a["submitted_manifest_digest"] != "sha256:cabf3ea07a623159e25786c5e3ed544919ae4a52d2abd3d2f399fd160cdf977b" ||
		det2a["expected_manifest_byte_length"].(float64) != 1992 ||
		det2a["expected_manifest_digest"] != "sha256:8f503b55ca5e5a374726dc8673acc80e153aa4c4bc04e8435400039cb1a2b732" ||
		det2a["nonce_spent"] != false {
		t.Fatalf("G8g-2(a) details mismatch: %v", det2a)
	}

	// G8g-2(b): canonical 1,992 B manifest paired with wrong-stock-digest sig AND tampered sig -> byte-identical wire, verify_calls == 1 each!
	badStockDig := SHA256Digest(badStock1)
	altPre, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg1.ChallengeID, ChoiceTag: "none",
		ConfirmNonce: chg1.Nonce, DecisionID: "dec-8e9f0a1b2c3d", Disposition: "supersede",
		ExpiresAt: "2026-12-06T10:15:00Z", HistoryLineage: testInstallID, InstallationID: testInstallID,
		IssuedAt: "2026-12-06T10:10:00Z", OperatorChannelID: "op-signer-key-1",
		ReasonDigest: strPtr(SHA256Digest([]byte(reason1))), Rev: 1,
		SuccessorTermsDigest: &badStockDig, TargetRef: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
	}).ValidateAndBuildPreimage()
	sigAlt := ed25519.Sign(ks.choicePriv, altPre)

	verifyCalls.Store(0)
	_, err2bAlt := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigAlt},
	})
	if verifyCalls.Load() != 1 {
		t.Fatalf("G8g-2(b) alt-sig: expected verify_calls==1, got %d", verifyCalls.Load())
	}
	verifyCalls.Store(0)
	_, err2bTampered := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: dummySig},
	})
	if verifyCalls.Load() != 1 {
		t.Fatalf("G8g-2(b) tampered-sig: expected verify_calls==1, got %d", verifyCalls.Load())
	}
	_, raw2bAlt := wireSHA256Hex(t, err2bAlt.Envelope())
	_, raw2bTampered := wireSHA256Hex(t, err2bTampered.Envelope())
	if !bytes.Equal(raw2bAlt, raw2bTampered) {
		t.Fatalf("G8g-2(b) alt-sig and tampered-sig must produce byte-identical wire output")
	}
	det2b := errorDetailsMap(t, err2bAlt)
	if det2b["mismatch_case"] != "operator_signature_verification_failed" ||
		det2b["canonical_manifest_raw_check_passed"] != true ||
		det2b["expected_signed_payload_digest"] != "sha256:61df5ee359041df4616a109511d9e783750c7784dd9e2b5401503408b5b8c249" ||
		det2b["signature_verified"] != false ||
		det2b["nonce_spent"] != false {
		t.Fatalf("G8g-2(b) details mismatch: %v", det2b)
	}

	// G8g-2(c): mutated 2,007 B canonical manifest -> supersede_terms_mismatch BEFORE signature verify (verify_calls == 0).
	verifyCalls.Store(0)
	_, err2c := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canonMut, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig1},
	})
	if verifyCalls.Load() != 0 {
		t.Fatalf("G8g-2(c): expected verify_calls==0, got %d", verifyCalls.Load())
	}
	det2c := errorDetailsMap(t, err2c)
	if det2c["mismatch_case"] != "supersede_terms_mismatch" ||
		det2c["submitted_manifest_byte_length"].(float64) != 2007 ||
		det2c["submitted_manifest_digest"] != "sha256:34e4da16fd47d9a13f8ecf5c8d27379633886869e618a9d8813e0af9f6b537cc" ||
		det2c["nonce_spent"] != false {
		t.Fatalf("G8g-2(c) details mismatch: %v", det2c)
	}
	if !store.Snapshot().Equal(snapBeforeG8g2) {
		t.Fatalf("all three G8g-2 negatives must leave store unchanged")
	}

	// G8g-1 positive commit via pretty-printed outer JSON envelope & Tier (b) carrier!
	prettyOuter := "{\n  \"decision_id\": \"dec-8e9f0a1b2c3d\",\n  \"rev\": 1,\n  \"successor_terms_manifest\": " + string(canon1) + "\n}\n"
	resp1, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierBCarrierIngress("op-signer-key-1", false),
		RawOuterJSON: []byte(prettyOuter),
		DecisionID:   "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
		Disposition: "supersede", ReasonText: reason1, ReceiptIDHint: "rcpt-aabbccddeeff",
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig1},
	})
	if perr != nil {
		t.Fatalf("G8g-1 positive commit failed: %v", perr)
	}
	ack1, ok := resp1.WireResponse.(MinimalCarrierAckChoice)
	if !ok || ack1.DecisionID != "dec-8e9f0a1b2c3d" || ack1.ChallengeID != "chg-66778899aabb" ||
		ack1.SignedPayloadDigest != "sha256:61df5ee359041df4616a109511d9e783750c7784dd9e2b5401503408b5b8c249" {
		t.Fatalf("G8g-1 Tier (b) carrier ack mismatch: %#v", resp1.WireResponse)
	}
	if resp1.Successor == nil || resp1.Successor.Rev != 2 || resp1.Successor.State != DecisionOpen {
		t.Fatalf("G8g-1 successor dec@2 not created cleanly: %+v", resp1.Successor)
	}

	// G8g-1 timely acceptance at 11:30:00Z -> TTL wins (use_until = 12:30:00Z), admits at 12:29:59Z, denies equality 12:30:00Z!
	clock.Set(mustParseTime(t, "2026-12-06T11:29:00Z"))
	chg1Ans, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 2, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	if perr != nil {
		t.Fatalf("IssueChallenge dec@2 timely: %v", perr)
	}
	pre1Ans, _ := (HumanChoiceSigningInput{
		AuthDigest: resp1.Successor.AuthDigest, BeadID: testBeadID, BeadIncarnation: 1,
		ChallengeID: chg1Ans.ChallengeID, ChoiceTag: "option", ConfirmNonce: chg1Ans.Nonce,
		DecisionID: "dec-8e9f0a1b2c3d", Disposition: "answer",
		ExpiresAt:      chg1Ans.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		HistoryLineage: testInstallID, InstallationID: testInstallID,
		IssuedAt:          chg1Ans.IssuedAt.UTC().Format("2006-01-02T15:04:05Z"),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 2, TargetRef: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
	}).ValidateAndBuildPreimage()
	clock.Set(mustParseTime(t, "2026-12-06T11:30:00Z"))
	ans1, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 2, ChallengeID: chg1Ans.ChallengeID, ConfirmNonce: chg1Ans.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, pre1Ans)},
	})
	if perr != nil {
		t.Fatalf("G8g-1 timely dec@2 answer: %v", perr)
	}
	if ans1.Receipt.UseUntil == nil || !ans1.Receipt.UseUntil.Equal(mustParseTime(t, "2026-12-06T12:30:00Z")) {
		t.Fatalf("G8g-1 expected use_until 12:30:00Z, got %v", ans1.Receipt.UseUntil)
	}
	// Admit at 12:29:59Z (past answer_by 12:00:00Z!) succeeds; equality at 12:30:00Z refused (separate unused slot)!
	clock.Set(mustParseTime(t, "2026-12-06T12:29:59Z"))
	if _, perrAdmit := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		SlotID: "slot-merge-1", ReceiptID: ans1.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perrAdmit != nil {
		t.Fatalf("G8g-1 admit at 12:29:59Z failed: %v", perrAdmit)
	}
	clock.Set(mustParseTime(t, "2026-12-06T12:30:00Z"))
	if _, perrEq := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		SlotID: "slot-merge-2", ReceiptID: ans1.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perrEq == nil || perrEq.Code != CodeDecisionExpired {
		t.Fatalf("G8g-1 equality at 12:30:00Z must fail with 410 decision_expired, got %v", perrEq)
	}

	// G8g-1 successor late acceptance at exact answer_by equality (12:00:00Z) on fresh engine refuses 410 decision_expired!
	engLate, _, _, clockLate, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T11:58:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, engLate, "dec-8e9f0a1b2c3d", "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		resp1.Successor.AuthDigest, "2026-12-06T12:00:00Z")
	chg1Late, perr := engLate.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	if perr != nil {
		t.Fatalf("IssueChallenge late: %v", perr)
	}
	clockLate.Set(mustParseTime(t, "2026-12-06T12:00:00Z"))
	_, perrLate := engLate.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1Late.ChallengeID, ConfirmNonce: chg1Late.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: dummySig},
	})
	if perrLate == nil || perrLate.Code != CodeDecisionExpired || perrLate.HTTPStatus() != http.StatusGone {
		t.Fatalf("G8g-1 equality at 12:00:00Z: expected 410 decision_expired, got %v", perrLate)
	}

	// --- G8g-3: absolute-only deadline (use_ttl_seconds: null, cap: 13:00:00Z) ---
	_, canon3, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g3AbsoluteOnlyPretty))
	reason3 := "Rebased target PR onto updated main; re-present with absolute-only use cutoff."
	eng3, _, _, clock3, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, eng3, "dec-9f0a1b2c3d4e", "run-a-4c9d5e0f6a1b7c2d8e3f9a0b5c6d7e8f",
		"sha256:134d3da61fe59c658030972a9956b2835bc2a76f027b708a7f8a002bdf3e2d51", "2026-12-06T12:00:00Z")
	chg3, perr := eng3.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		ChallengeIDHint: "chg-8899aabbccdd", NonceHint: "nonce-v12-universe-s-abs-only-01",
		DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon3, ReasonText: reason3,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge(G8g-3): %v", perr)
	}
	_, sig3, _, _ := PrepareAndSignSupersede(ks.choicePriv, canon3, reason3, HumanChoiceSigningInput{
		AuthDigest: "sha256:134d3da61fe59c658030972a9956b2835bc2a76f027b708a7f8a002bdf3e2d51",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg3.ChallengeID,
		ConfirmNonce: chg3.Nonce, DecisionID: "dec-9f0a1b2c3d4e", ExpiresAt: "2026-12-06T10:15:00Z",
		HistoryLineage: testInstallID, InstallationID: testInstallID, IssuedAt: "2026-12-06T10:10:00Z",
		OperatorChannelID: "op-signer-key-1", Rev: 1, TargetRef: "run-a-4c9d5e0f6a1b7c2d8e3f9a0b5c6d7e8f",
	})
	clock3.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
	resp3, perr := eng3.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, ChallengeID: chg3.ChallengeID, ConfirmNonce: chg3.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon3, ReasonText: reason3,
		ReceiptIDHint: "rcpt-bbccddee0011",
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig3},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice(G8g-3): %v", perr)
	}
	if resp3.StoredRecord.SuccessorDecision.EffectUseDeadlineMode != "absolute_only" ||
		*resp3.StoredRecord.SuccessorDecision.DerivedEffectUseUntil != "2026-12-06T13:00:00Z" {
		t.Fatalf("G8g-3 successor view mismatch: %+v", resp3.StoredRecord.SuccessorDecision)
	}

	// --- G8g-5: timely cap-wins (answer_by 12:00Z, TTL 3600s, cap 12:10Z) ---
	_, canon5, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g5CapWinsPretty))
	reason5 := "Rebased target PR onto updated main; re-present with tighter absolute use cap."
	eng5, _, _, clock5, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, eng5, "dec-a01b2c3d4e5f", "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
		"sha256:24ab00feb7120edc3f32994fa47ec15677edc0e390263818e384af98303601b7", "2026-12-06T12:00:00Z")
	chg5, perr := eng5.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		ChallengeIDHint: "chg-99aabbccddee", NonceHint: "nonce-v13-universe-s-cap-wins-01",
		DecisionID: "dec-a01b2c3d4e5f", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon5, ReasonText: reason5,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge(G8g-5): %v", perr)
	}
	_, sig5, _, _ := PrepareAndSignSupersede(ks.choicePriv, canon5, reason5, HumanChoiceSigningInput{
		AuthDigest: "sha256:24ab00feb7120edc3f32994fa47ec15677edc0e390263818e384af98303601b7",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg5.ChallengeID,
		ConfirmNonce: chg5.Nonce, DecisionID: "dec-a01b2c3d4e5f", ExpiresAt: "2026-12-06T10:15:00Z",
		HistoryLineage: testInstallID, InstallationID: testInstallID, IssuedAt: "2026-12-06T10:10:00Z",
		OperatorChannelID: "op-signer-key-1", Rev: 1, TargetRef: "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
	})
	clock5.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
	resp5, perr := eng5.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-a01b2c3d4e5f", Rev: 1, ChallengeID: chg5.ChallengeID, ConfirmNonce: chg5.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon5, ReasonText: reason5,
		ReceiptIDHint: "rcpt-ccddeeff1122",
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig5},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice(G8g-5): %v", perr)
	}
	if resp5.StoredRecord.SuccessorDecision.EffectUseDeadlineMode != "both_min" {
		t.Fatalf("G8g-5 expected both_min successor view, got %+v", resp5.StoredRecord.SuccessorDecision)
	}
	// Timely acceptance at 11:30:00Z -> TTL gives 12:30Z, Cap 12:10Z WINS!
	clock5.Set(mustParseTime(t, "2026-12-06T11:29:00Z"))
	chg5Ans, perr := eng5.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-a01b2c3d4e5f", Rev: 2, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	if perr != nil {
		t.Fatalf("IssueChallenge(G8g-5 dec@2): %v", perr)
	}
	pre5Ans, _ := (HumanChoiceSigningInput{
		AuthDigest: resp5.Successor.AuthDigest, BeadID: testBeadID, BeadIncarnation: 1,
		ChallengeID: chg5Ans.ChallengeID, ChoiceTag: "option", ConfirmNonce: chg5Ans.Nonce,
		DecisionID: "dec-a01b2c3d4e5f", Disposition: "answer",
		ExpiresAt:      chg5Ans.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		HistoryLineage: testInstallID, InstallationID: testInstallID,
		IssuedAt:          chg5Ans.IssuedAt.UTC().Format("2006-01-02T15:04:05Z"),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 2, TargetRef: "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
	}).ValidateAndBuildPreimage()
	clock5.Set(mustParseTime(t, "2026-12-06T11:30:00Z"))
	ans5, perr := eng5.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-a01b2c3d4e5f", Rev: 2, ChallengeID: chg5Ans.ChallengeID, ConfirmNonce: chg5Ans.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, pre5Ans)},
	})
	if perr != nil {
		t.Fatalf("G8g-5 timely dec@2 answer: %v", perr)
	}
	if ans5.Receipt.UseUntil == nil || !ans5.Receipt.UseUntil.Equal(mustParseTime(t, "2026-12-06T12:10:00Z")) {
		t.Fatalf("G8g-5 expected cap-wins use_until 12:10:00Z, got %v", ans5.Receipt.UseUntil)
	}
	// Admit at 12:09:59Z (past answer_by 12:00Z!) succeeds; equality at 12:10:00Z refused!
	clock5.Set(mustParseTime(t, "2026-12-06T12:09:59Z"))
	if _, perrAdmit := eng5.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
		SlotID: "slot-merge-1", ReceiptID: ans5.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perrAdmit != nil {
		t.Fatalf("G8g-5 admit at 12:09:59Z failed: %v", perrAdmit)
	}
	clock5.Set(mustParseTime(t, "2026-12-06T12:10:00Z"))
	if _, perrEq := eng5.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
		SlotID: "slot-merge-2", ReceiptID: ans5.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perrEq == nil || perrEq.Code != CodeDecisionExpired {
		t.Fatalf("G8g-5 equality at 12:10:00Z must refuse 410 decision_expired, got %v", perrEq)
	}

	// Early TTL branch check via DeriveEffectUseUntil directly (10:30Z + 3600s = 11:30Z < 12:10Z).
	earlyUse, perr := DeriveEffectUseUntil(mustParseTime(t, "2026-12-06T10:30:00Z"), resp5.Successor.Terms.Deadlines)
	if perr != nil || !earlyUse.Equal(mustParseTime(t, "2026-12-06T11:30:00Z")) {
		t.Fatalf("G8g-5 early TTL branch: got %v err=%v, want 11:30:00Z", earlyUse, perr)
	}
}

func TestG8g4_RequestOnlyPreLookupAcrossAllThreePrestatesAndTiers(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	_, canon3, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g3AbsoluteOnlyPretty))
	reason3 := "Rebased target PR onto updated main; re-present with absolute-only use cutoff."

	type prestateCase struct {
		name  string
		setup func() (*Engine, *MemoryStore)
	}
	cases := []prestateCase{
		{
			name: "open",
			setup: func() (*Engine, *MemoryStore) {
				eng, store, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
				publishOpenDecisionAndTarget(t, eng, "dec-9f0a1b2c3d4e", "run-a-4c9d5e0f6a1b7c2d8e3f9a0b5c6d7e8f",
					"sha256:134d3da61fe59c658030972a9956b2835bc2a76f027b708a7f8a002bdf3e2d51", "2026-12-06T12:00:00Z")
				return eng, store
			},
		},
		{
			name: "absent",
			setup: func() (*Engine, *MemoryStore) {
				eng, store, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
				return eng, store
			},
		},
		{
			name: "spent_superseded",
			setup: func() (*Engine, *MemoryStore) {
				eng, store, _, clock, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
				publishOpenDecisionAndTarget(t, eng, "dec-9f0a1b2c3d4e", "run-a-4c9d5e0f6a1b7c2d8e3f9a0b5c6d7e8f",
					"sha256:134d3da61fe59c658030972a9956b2835bc2a76f027b708a7f8a002bdf3e2d51", "2026-12-06T12:00:00Z")
				chg, _ := eng.IssueChallenge(ctx, IssueChallengeRequest{
					FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
					ChallengeIDHint: "chg-8899aabbccdd", NonceHint: "nonce-v12-universe-s-abs-only-01",
					DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, Disposition: "supersede",
					ProposedSuccessorTermsManifest: canon3, ReasonText: reason3,
				})
				_, sig, _, _ := PrepareAndSignSupersede(ks.choicePriv, canon3, reason3, HumanChoiceSigningInput{
					AuthDigest: "sha256:134d3da61fe59c658030972a9956b2835bc2a76f027b708a7f8a002bdf3e2d51",
					BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
					DecisionID: "dec-9f0a1b2c3d4e", ExpiresAt: "2026-12-06T10:15:00Z",
					HistoryLineage: testInstallID, InstallationID: testInstallID, IssuedAt: "2026-12-06T10:10:00Z",
					OperatorChannelID: "op-signer-key-1", Rev: 1, TargetRef: "run-a-4c9d5e0f6a1b7c2d8e3f9a0b5c6d7e8f",
				})
				clock.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
				if _, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
					FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
					DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
					Disposition: "supersede", SuccessorTermsManifestRaw: canon3, ReasonText: reason3,
					OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig},
				}); perr != nil {
					t.Fatalf("seed spent/superseded failed: %v", perr)
				}
				return eng, store
			},
		},
	}

	var firstTierCWire []byte
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, store := tc.setup()
			snapBefore := store.Snapshot()

			// Tier (a) & Tier (b) MUST receive generic sanitized 403 (92a8e0f1...), protected_lookups == 0!
			for _, ing := range []IngressContext{tierAUnentitledIngress(true), tierBCarrierIngress("op-signer-key-1", false)} {
				store.ResetProtectedLookups()
				_, errIss := eng.IssueChallenge(ctx, IssueChallengeRequest{
					FenceTerm: 1, Ingress: ing, Scope: ScopeHumanChoice,
					DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, Disposition: "supersede",
					ProposedSuccessorTermsManifest: []byte(manifestG8g4MissingDeadlinePretty), ReasonText: reason3,
				})
				assertGenericSanitized403(t, errIss)
				_, errCom := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
					FenceTerm: 1, Ingress: ing,
					DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, ChallengeID: "chg-8899aabbccdd", ConfirmNonce: "nonce-g8g4-valid-0001",
					Disposition: "supersede", SuccessorTermsManifestRaw: []byte(manifestG8g4MissingDeadlinePretty), ReasonText: reason3,
					OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
				})
				assertGenericSanitized403(t, errCom)
				if store.TotalProtectedLookups() != 0 || !store.Snapshot().Equal(snapBefore) {
					t.Fatalf("%s Tier(a/b): expected protected_lookups==0 and store unchanged", tc.name)
				}
			}

			// Tier (c) MUST receive byte-identical strictly request-only 9-key 400 invalid_request at BOTH issuance AND commit!
			store.ResetProtectedLookups()
			_, errIssC := eng.IssueChallenge(ctx, IssueChallengeRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
				DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, Disposition: "supersede",
				ProposedSuccessorTermsManifest: []byte(manifestG8g4MissingDeadlinePretty), ReasonText: reason3,
			})
			_, errComC := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
				DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, ChallengeID: "chg-8899aabbccdd", ConfirmNonce: "nonce-g8g4-valid-0001",
				Disposition: "supersede", SuccessorTermsManifestRaw: []byte(manifestG8g4MissingDeadlinePretty), ReasonText: reason3,
				OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
			})
			if store.TotalProtectedLookups() != 0 || !store.Snapshot().Equal(snapBefore) {
				t.Fatalf("%s Tier(c): expected protected_lookups==0 and store unchanged, got lookups=%d", tc.name, store.TotalProtectedLookups())
			}
			_, rawIss := wireSHA256Hex(t, errIssC.Envelope())
			_, rawCom := wireSHA256Hex(t, errComC.Envelope())
			if !bytes.Equal(rawIss, rawCom) {
				t.Fatalf("%s: G8g-4 issuance vs commit wire bytes differ", tc.name)
			}
			if firstTierCWire == nil {
				firstTierCWire = rawIss
			} else if !bytes.Equal(firstTierCWire, rawIss) {
				t.Fatalf("%s: G8g-4 wire bytes differ across prestates!", tc.name)
			}
			det := errorDetailsMap(t, errComC)
			if len(det) != 9 || det["reason"] != "missing_effect_use_deadline" ||
				det["effect_slot_count"].(float64) != 1 ||
				det["answer_by"] != "2026-12-06T12:00:00Z" ||
				det["answer_by_is_effect_bound"] != false ||
				det["use_ttl_seconds"] != nil ||
				det["absolute_use_until_cap"] != nil ||
				det["challenge_minted"] != false ||
				det["successor_created"] != false {
				t.Fatalf("G8g-4 9-key request-only details mismatch: %v", det)
			}
			for _, forbidden := range []string{"decision_id", "rev", "challenge_count", "nonce_spent", "decision_state", "receipt_count", "close_admissions"} {
				if _, present := det[forbidden]; present {
					t.Fatalf("G8g-4 leaked unread stored field %q", forbidden)
				}
			}
		})
	}
}

func TestUniverseSB1_G8g6_DirectB1AndSevenRefusalsAndDualCrossedPairs(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	_, canon1, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	_, canonMut, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g2MutatedPretty))
	badStock1 := stockGoBadEncodeManifest(t, manifestG8g1Pretty)
	reason1 := "Rebased target PR onto updated main; re-present with new head SHA."

	b1Good := IngressContext{
		Authenticated: true, PrincipalID: "operator:uid-1000", LookupEntitled: true,
		OperatorDiagnosticEntitled: true, IngressMechanism: MechOperatorSocket,
		SocketScope: ScopeHumanChoice, SocketMode: 0o600,
		HasKernelPeerCred: true, KernelPeerUID: 1000,
	}

	// --- Part 1: Separate B1-only keyless installation (Envelopes 1..5 + same-UID 503 + tap 403) ---
	engB1, storeB1, _, clockB1, _ := newTestEngineWithBeads(t, newB1OnlyCustody(), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, engB1, "dec-8e9f0a1b2c3d", "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		"sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449", "2026-12-06T12:00:00Z")
	chgB1, perr := engB1.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: b1Good, Scope: ScopeHumanChoice,
		ChallengeIDHint: "chg-aabbccddeeff", NonceHint: "nonce-v13-universe-s-b1-socket-01",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge(G8g-6 B1): %v", perr)
	}
	clockB1.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
	snapB1 := storeB1.Snapshot()

	// Envelope 2: B1 non_canonical_manifest_bytes (1,998 B)
	_, errEnv2 := engB1.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: b1Good,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB1.ChallengeID, ConfirmNonce: chgB1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: badStock1, ReasonText: reason1,
	})
	if det := errorDetailsMap(t, errEnv2); det["channel_mechanism"] != "operator_socket" || det["mismatch_case"] != "non_canonical_manifest_bytes" || det["nonce_spent"] != false {
		t.Fatalf("G8g-6 Envelope 2 mismatch: %v", det)
	}

	// Envelope 3: B1 supersede_terms_mismatch (2,007 B)
	_, errEnv3 := engB1.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: b1Good,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB1.ChallengeID, ConfirmNonce: chgB1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canonMut, ReasonText: reason1,
	})
	if det := errorDetailsMap(t, errEnv3); det["channel_mechanism"] != "operator_socket" || det["mismatch_case"] != "supersede_terms_mismatch" || det["nonce_spent"] != false {
		t.Fatalf("G8g-6 Envelope 3 mismatch: %v", det)
	}

	// Envelope 4: B1 supersede_reason_mismatch
	_, errEnv4 := engB1.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: b1Good,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB1.ChallengeID, ConfirmNonce: chgB1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: "Altered supersede reason.",
	})
	if det := errorDetailsMap(t, errEnv4); det["channel_mechanism"] != "operator_socket" || det["mismatch_case"] != "supersede_reason_mismatch" || det["nonce_spent"] != false {
		t.Fatalf("G8g-6 Envelope 4 mismatch: %v", det)
	}

	// Envelope 5: wrong SO_PEERCRED UID (2001, even with caller-forged 1000), wrong socket scope, relayed B1, tap supersede -> exact 92a8e0f1..., protected_lookups == 0!
	forgedUID := uint32(1000)
	env5Ingresses := []IngressContext{
		{
			Authenticated: true, PrincipalID: "worker:2001", LookupEntitled: true, OperatorDiagnosticEntitled: true,
			IngressMechanism: MechOperatorSocket, SocketScope: ScopeHumanChoice, SocketMode: 0o600,
			HasKernelPeerCred: true, KernelPeerUID: 2001, CallerAssertedPeerUID: &forgedUID, CallerAssertedActor: "operator",
		},
		{
			Authenticated: true, PrincipalID: "operator:uid-1000", LookupEntitled: true, OperatorDiagnosticEntitled: true,
			IngressMechanism: MechOperatorSocket, SocketScope: ScopeHumanCommandReport, SocketMode: 0o600,
			HasKernelPeerCred: true, KernelPeerUID: 1000,
		},
		{
			Authenticated: true, PrincipalID: "relay", LookupEntitled: true, TransportRelayed: true,
			IngressMechanism: MechOperatorSocket, SocketScope: ScopeHumanChoice, SocketMode: 0o600,
			HasKernelPeerCred: true, KernelPeerUID: 1000,
		},
		{
			Authenticated: true, PrincipalID: "tap", LookupEntitled: true, OperatorDiagnosticEntitled: true,
			IngressMechanism: MechTap,
		},
	}
	for i, ing := range env5Ingresses {
		storeB1.ResetProtectedLookups()
		_, perr := engB1.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: ing,
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB1.ChallengeID, ConfirmNonce: chgB1.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
		})
		assertGenericSanitized403(t, perr)
		if storeB1.TotalProtectedLookups() != 0 {
			t.Fatalf("G8g-6 Envelope 5 case %d must have protected_lookups==0", i)
		}
	}
	if !storeB1.Snapshot().Equal(snapB1) {
		t.Fatalf("G8g-6 refusals 2..5 must leave store unchanged")
	}

	// Envelope 1: Positive direct B1-only keyless acceptance (with pretty-printed outer envelope), replay -> 409 nonce_spent!
	prettyOuter := "{\n  \"successor_terms_manifest\": " + string(canon1) + "\n}\n"
	respB1, perr := engB1.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: b1Good, RawOuterJSON: []byte(prettyOuter),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB1.ChallengeID, ConfirmNonce: chgB1.Nonce,
		Disposition: "supersede", ReasonText: reason1, ReceiptIDHint: "rcpt-ddeeff001122",
	})
	if perr != nil {
		t.Fatalf("G8g-6 Envelope 1 positive B1 commit failed: %v", perr)
	}
	if respB1.Receipt.ReceiptID != "rcpt-ddeeff001122" || respB1.Receipt.Chooser.Attestation.Via != ViaOperatorSocket {
		t.Fatalf("G8g-6 Envelope 1 receipt mismatch: %+v", respB1.Receipt)
	}
	_, perrReplay := engB1.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: b1Good,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB1.ChallengeID, ConfirmNonce: chgB1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
	})
	if perrReplay == nil || perrReplay.Code != CodeNonceSpent {
		t.Fatalf("G8g-6 Envelope 1 replay: expected 409 nonce_spent, got %v", perrReplay)
	}

	// Same-UID B1 (operator UID collides with worker UID) -> refuses fail-closed with 503 unsupported_authority (protected_lookups == 0)!
	badSameUID := newB1OnlyCustody()
	badSameUID.WorkerUIDs = []uint32{1000}
	engSameUID, storeSameUID, _, _, _ := newTestEngineWithBeads(t, badSameUID, mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	storeSameUID.ResetProtectedLookups()
	_, errSameUID := engSameUID.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: b1Good,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB1.ChallengeID, ConfirmNonce: chgB1.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
	})
	if errSameUID == nil || errSameUID.Code != CodeUnsupportedAuthority || errSameUID.HTTPStatus() != http.StatusServiceUnavailable || storeSameUID.TotalProtectedLookups() != 0 {
		t.Fatalf("same-UID B1 must fail closed with 503 unsupported_authority & protected_lookups==0, got %v (lookups=%d)", errSameUID, storeSameUID.TotalProtectedLookups())
	}

	// --- Part 2: Dual-configured A/B1 installation (Envelopes 6, 7, 8 + operator_channel_id_mismatch) ---
	dualCust := newDualAB1Custody(ks)
	// Add a second Mechanism A human_choice key for operator_channel_id_mismatch test.
	ks2 := newDeterministicKeySet()
	dualCust.MechanismAKeys["op-signer-key-2"] = PinnedOperatorKey{
		OperatorChannelID: "op-signer-key-2", Scope: ScopeHumanChoice, Algorithm: "ed25519",
		PublicKey: ks2.evalPub, OperatorName: "operator-2",
	}
	engDual, storeDual, _, clockDual, _ := newTestEngineWithBeads(t, dualCust, mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, engDual, "dec-8e9f0a1b2c3d", "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		"sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449", "2026-12-06T12:00:00Z")

	chgA, perr := engDual.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		ChallengeIDHint: "chg-66778899aabb", NonceHint: "nonce-v11-universe-s-supersede-01",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
	})
	if perr != nil {
		t.Fatalf("dual IssueChallenge(A): %v", perr)
	}
	chgB, perr := engDual.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: b1Good, Scope: ScopeHumanChoice,
		ChallengeIDHint: "chg-aabbccddeeff", NonceHint: "nonce-v13-universe-s-b1-socket-01",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
	})
	if perr != nil {
		t.Fatalf("dual IssueChallenge(B1): %v", perr)
	}
	_, sigValidOnB, _, _ := PrepareAndSignSupersede(ks.choicePriv, canon1, reason1, HumanChoiceSigningInput{
		AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chgB.ChallengeID, ConfirmNonce: chgB.Nonce,
		DecisionID: "dec-8e9f0a1b2c3d", ExpiresAt: "2026-12-06T10:15:00Z",
		HistoryLineage: testInstallID, InstallationID: testInstallID, IssuedAt: "2026-12-06T10:10:00Z",
		OperatorChannelID: "op-signer-key-1", Rev: 1, TargetRef: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
	})

	clockDual.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
	snapDual := storeDual.Snapshot()

	// Envelope 6: Rejected Mechanism A Ed25519 signature MUST NEVER fall back to B1 even with KernelPeerUID == 1000!
	ingMechAWithPeer := tierCOperatorIngress("op-signer-key-1")
	ingMechAWithPeer.HasKernelPeerCred = true
	ingMechAWithPeer.KernelPeerUID = 1000
	_, errEnv6 := engDual.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: ingMechAWithPeer,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgA.ChallengeID, ConfirmNonce: chgA.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if det := errorDetailsMap(t, errEnv6); det["mismatch_case"] != "rejected_mechanism_a_no_b1_fallback" ||
		det["signature_verified"] != false || det["b1_fallback_attempted"] != false || det["b1_fallback_prohibited"] != true || det["nonce_spent"] != false {
		t.Fatalf("G8g-6 Envelope 6 mismatch: %v", det)
	}

	// Envelope 7: Valid Mechanism A proof cannot consume B1-bound challenge -> mechanism_a_proof_on_b1_challenge!
	_, errEnv7 := engDual.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB.ChallengeID, ConfirmNonce: chgB.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigValidOnB},
	})
	if det := errorDetailsMap(t, errEnv7); det["reason"] != "channel_mechanism_mismatch" ||
		det["mismatch_case"] != "mechanism_a_proof_on_b1_challenge" ||
		det["ingress_channel_mechanism"] != "operator_signer" ||
		det["challenge_channel_mechanism"] != "operator_socket" ||
		det["nonce_spent"] != false {
		t.Fatalf("G8g-6 Envelope 7 mismatch: %v", det)
	}

	// Envelope 8: Valid direct B1 peer cannot consume Mechanism A-bound challenge -> b1_socket_peer_on_mechanism_a_challenge!
	_, errEnv8 := engDual.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: b1Good,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgA.ChallengeID, ConfirmNonce: chgA.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
	})
	if det := errorDetailsMap(t, errEnv8); det["reason"] != "channel_mechanism_mismatch" ||
		det["mismatch_case"] != "b1_socket_peer_on_mechanism_a_challenge" ||
		det["ingress_channel_mechanism"] != "operator_socket" ||
		det["challenge_channel_mechanism"] != "operator_signer" ||
		det["nonce_spent"] != false {
		t.Fatalf("G8g-6 Envelope 8 mismatch: %v", det)
	}

	// operator_channel_id_mismatch: same mechanism (operator_signer), wrong key ID op-signer-key-2!
	_, errChanMismatch := engDual.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-2"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgA.ChallengeID, ConfirmNonce: chgA.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-2", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if det := errorDetailsMap(t, errChanMismatch); det["mismatch_case"] != "operator_channel_id_mismatch" || det["nonce_spent"] != false {
		t.Fatalf("operator_channel_id_mismatch mismatch: %v", det)
	}
	if !storeDual.Snapshot().Equal(snapDual) {
		t.Fatalf("all dual-configured crossed-pair refusals must leave store unchanged")
	}
}

func TestCapNotAfterIssuedAt_SixStepPrecedenceMatrix(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	_, canon1, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	reason1 := "Rebased target PR onto updated main; re-present with new head SHA."

	// Build a schema-valid manifest with absolute_use_until_cap == 2026-12-06T10:10:00Z.
	manifestCapAt1010 := strings.Replace(manifestG8g1Pretty, `"absolute_use_until_cap": "2026-12-06T13:00:00Z"`, `"absolute_use_until_cap": "2026-12-06T10:10:00Z"`, 1)
	_, canonCap1010, perr := ParseAndValidateDecisionTermsV1([]byte(manifestCapAt1010))
	if perr != nil {
		t.Fatalf("ParseAndValidateDecisionTermsV1 must NOT check cap <= issued_at pre-lookup; got %v", perr)
	}

	eng, store, witness, clock, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, eng, "dec-8e9f0a1b2c3d", "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		"sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449", "2026-12-06T12:00:00Z")

	// Row 1: Issuance with cap == issuance_now (10:10:00Z) -> 400 invalid_request, protected_lookups == 0!
	store.ResetProtectedLookups()
	_, errIssEq := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canonCap1010, ReasonText: reason1,
	})
	if errIssEq == nil || errIssEq.Code != CodeInvalidRequest || errorDetailsMap(t, errIssEq)["reason"] != "absolute_use_until_cap_not_after_issued_at" {
		t.Fatalf("Row 1 issuance cap==now: expected 400 absolute_use_until_cap_not_after_issued_at, got %v", errIssEq)
	}
	if store.TotalProtectedLookups() != 0 {
		t.Fatalf("Row 1 issuance must have protected_lookups==0")
	}

	// Row 2: Commit against ABSENT challenge with cap == 10:10:00Z -> Step 3 returns 404 not_found (NEVER 400 and NEVER invents issued_at)!
	_, errAbsent := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: "chg-000000000000", ConfirmNonce: "nonce-absent-valid-0001",
		Disposition: "supersede", SuccessorTermsManifestRaw: canonCap1010, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if errAbsent == nil || errAbsent.Code != CodeNotFound || errAbsent.HTTPStatus() != http.StatusNotFound {
		t.Fatalf("Row 2 absent challenge: expected 404 not_found, got %v", errAbsent)
	}
	// Tier (b) on absent challenge receives generic sanitized 403.
	_, errAbsentB := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierBCarrierIngress("op-signer-key-1", false),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: "chg-000000000000", ConfirmNonce: "nonce-absent-valid-0001",
		Disposition: "supersede", SuccessorTermsManifestRaw: canonCap1010, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	assertGenericSanitized403(t, errAbsentB)

	// Row 3: Healthy frozen challenge (canon1, cap 13:00Z) submitted with modified canonCap1010 (cap == issued_at)
	// -> Step 5 frozen-terms precedence returns 403 supersede_terms_mismatch BEFORE Step 6!
	chgHealthy, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		ChallengeIDHint: "chg-66778899aabb", NonceHint: "nonce-healthy-valid-01",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
	})
	if perr != nil {
		t.Fatalf("issue healthy challenge: %v", perr)
	}
	_, errStep5 := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgHealthy.ChallengeID, ConfirmNonce: chgHealthy.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canonCap1010, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if errStep5 == nil || errStep5.Code != CodeNotAuthorized || errorDetailsMap(t, errStep5)["mismatch_case"] != "supersede_terms_mismatch" {
		t.Fatalf("Row 3 frozen-terms precedence: expected 403 supersede_terms_mismatch at Step 5, got %v", errStep5)
	}

	// Row 4: Synthetic corrupted stored challenge whose frozen manifest matches submitted canonCap1010
	// AND whose stored issued_at (10:10:00Z) >= cap (10:10:00Z) -> Step 6 defense-in-depth returns 409 invalid_transition, nonce_spent: false!
	// Even when wall-clock `now` is 10:09:00Z (< cap 10:10:00Z) on a fresh pre-commit engine, stored issued_at governs (NEVER wall-clock now)!
	snap := store.Snapshot()
	snap.Meta.LastTimeHighWater = mustParseTime(t, "2026-12-06T10:08:00Z")
	snap.Challenges["chg-111122223333"] = &ChallengeRecord{
		ChallengeID:                  "chg-111122223333",
		Scope:                        ScopeHumanChoice,
		Nonce:                        "nonce-synth-valid-0001",
		ChannelMechanism:             MechOperatorSigner,
		OperatorChannelID:            "op-signer-key-1",
		IssuedAt:                     mustParseTime(t, "2026-12-06T10:10:00Z"),
		ExpiresAt:                    mustParseTime(t, "2026-12-06T10:15:00Z"),
		InstallationID:               testInstallID,
		HistoryLineage:               testInstallID,
		BeadID:                       testBeadID,
		BeadIncarnation:              1,
		DecisionID:                   "dec-8e9f0a1b2c3d",
		Rev:                          1,
		AuthDigest:                   "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		TargetRef:                    "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		Disposition:                  "supersede",
		ChoiceTag:                    "none",
		ExpectedSuccessorTermsBytes:  canonCap1010,
		ExpectedSuccessorTermsDigest: SHA256Digest(canonCap1010),
		ExpectedReasonDigest:         SHA256Digest([]byte(reason1)),
	}
	store.ReplaceStateForFaultInjection(snap)
	_ = witness // read-only refusal doesn't seal a commit
	clock.Set(mustParseTime(t, "2026-12-06T10:09:00Z"))
	_, errStep6 := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: "chg-111122223333", ConfirmNonce: "nonce-synth-valid-0001",
		Disposition: "supersede", SuccessorTermsManifestRaw: canonCap1010, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if errStep6 == nil || errStep6.Code != CodeInvalidTransition || errStep6.HTTPStatus() != http.StatusConflict {
		t.Fatalf("Row 4 Step 6 defense-in-depth: expected 409 invalid_transition, got %v", errStep6)
	}
	det6 := errorDetailsMap(t, errStep6)
	if det6["reason"] != "absolute_use_until_cap_not_after_issued_at" || det6["nonce_spent"] != false {
		t.Fatalf("Row 4 Step 6 details mismatch: %v", det6)
	}
}

func TestSupersedeManifestLinkageAndCollisionRejected(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	reason1 := "Rebased target PR onto updated main; re-present with new head SHA."

	eng, store, _, clock, _ := newTestEngineWithBeads(
		t,
		newMechanismACustody(ks),
		mustParseTime(t, "2026-12-06T10:10:00Z"),
		defaultTaskBead(testBeadID, BeadStatusOpen),
		defaultTaskBead("work-other", BeadStatusOpen),
	)
	publishOpenDecisionAndTarget(t, eng, "dec-8e9f0a1b2c3d", "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		"sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449", "2026-12-06T12:00:00Z")

	// Every mismatched linkage manifest must be refused at IssueChallenge before minting a challenge!
	badCases := []struct {
		name       string
		mutate     func(string) string
		wantReason string
	}{
		{
			name: "wrong_installation_id",
			mutate: func(s string) string {
				return strings.Replace(s, `"installation_id": "inst-auth-0000000000000001"`, `"installation_id": "inst-other-9999999999999999"`, 1)
			},
			wantReason: "supersede_installation_lineage_mismatch",
		},
		{
			name: "wrong_bead_id",
			mutate: func(s string) string {
				return strings.Replace(s, `"bead_id": "work-0142"`, `"bead_id": "work-other"`, 1)
			},
			wantReason: "supersede_bead_mismatch",
		},
		{
			name: "wrong_supersedes_decision_id",
			mutate: func(s string) string {
				s = strings.Replace(s, `"supersedes_decision_id": "dec-8e9f0a1b2c3d"`, `"supersedes_decision_id": "dec-000000000001"`, 1)
				return strings.Replace(s, `"successor_decision_id": "dec-8e9f0a1b2c3d"`, `"successor_decision_id": "dec-000000000001"`, 1)
			},
			wantReason: "supersede_target_decision_mismatch",
		},
		{
			name: "wrong_supersedes_rev",
			mutate: func(s string) string {
				s = strings.Replace(s, `"supersedes_rev": 1`, `"supersedes_rev": 2`, 1)
				return strings.Replace(s, `"successor_rev": 2`, `"successor_rev": 3`, 1)
			},
			wantReason: "supersede_target_decision_mismatch",
		},
		{
			name: "wrong_target_ref",
			mutate: func(s string) string {
				return strings.Replace(s, `"target_ref": "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e"`, `"target_ref": "run-a-99999999999999999999999999999999"`, 1)
			},
			wantReason: "supersede_target_ref_mismatch",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, canonBad, perr := ParseAndValidateDecisionTermsV1([]byte(tc.mutate(manifestG8g1Pretty)))
			if perr != nil {
				t.Fatalf("manifest parse failed unexpectedly: %v", perr)
			}
			_, errIss := eng.IssueChallenge(ctx, IssueChallengeRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
				DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
				ProposedSuccessorTermsManifest: canonBad, ReasonText: reason1,
			})
			if errIss == nil || errIss.Code != CodeInvalidTransition || errorDetailsMap(t, errIss)["reason"] != tc.wantReason {
				t.Fatalf("%s: expected 409 %s, got %v", tc.name, tc.wantReason, errIss)
			}
		})
	}

	// Successor collision: if (dec-8e9f0a1b2c3d, rev=2) already exists in history, refuse BOTH issuance and commit!
	_, canon1, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	snapColl := store.Snapshot()
	snapColl.Decisions[DecisionKey("dec-8e9f0a1b2c3d", 2)] = &DecisionRecord{
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 2, BeadID: testBeadID, BeadIncarnation: 1,
		State: DecisionWithdrawn, AuthDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000001",
	}
	snapColl.Challenges["chg-998877665544"] = &ChallengeRecord{
		ChallengeID:                  "chg-998877665544",
		Scope:                        ScopeHumanChoice,
		Nonce:                        "nonce-collision-valid-0001",
		ChannelMechanism:             MechOperatorSigner,
		OperatorChannelID:            "op-signer-key-1",
		IssuedAt:                     mustParseTime(t, "2026-12-06T10:10:00Z"),
		ExpiresAt:                    mustParseTime(t, "2026-12-06T10:15:00Z"),
		InstallationID:               testInstallID,
		HistoryLineage:               testInstallID,
		BeadID:                       testBeadID,
		BeadIncarnation:              1,
		DecisionID:                   "dec-8e9f0a1b2c3d",
		Rev:                          1,
		AuthDigest:                   "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		TargetRef:                    "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		Disposition:                  "supersede",
		ChoiceTag:                    "none",
		ExpectedSuccessorTermsBytes:  canon1,
		ExpectedSuccessorTermsDigest: SHA256Digest(canon1),
		ExpectedReasonDigest:         SHA256Digest([]byte(reason1)),
	}
	store.ReplaceStateForFaultInjection(snapColl)

	_, errCollIss := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
	})
	if errCollIss == nil || errorDetailsMap(t, errCollIss)["reason"] != "successor_decision_already_exists" {
		t.Fatalf("issuance collision: expected successor_decision_already_exists, got %v", errCollIss)
	}
	clock.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
	_, errCollCom := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: "chg-998877665544", ConfirmNonce: "nonce-collision-valid-0001",
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if errCollCom == nil || errorDetailsMap(t, errCollCom)["reason"] != "successor_decision_already_exists" {
		t.Fatalf("commit collision: expected successor_decision_already_exists, got %v", errCollCom)
	}
}

func TestHumanChoiceRemoteScopeAndTextModeAndOptionValidation(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	cust := newMechanismACustody(ks)
	cust.RemoteDevices = map[string]RemoteDeviceConfig{
		"dev-eval-only": {
			DeviceID:                  "dev-eval-only",
			OperatorName:              "operator",
			TailnetWhoisMatched:       true,
			FC2SelfHostExcluded:       true,
			ExclusiveNonAgentEndpoint: true,
			AllowedScopes:             []CapabilityScope{ScopeHumanEval}, // NOT human_choice!
		},
	}

	m1, canon1, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	eng, _, _, _, _ := newTestEngineWithBeads(t, cust, mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	exp := mustParseTime(t, "2026-12-06T12:00:00Z")
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID,
		TargetRef:           "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		CanonicalTermsBytes: canon1, Terms: m1, ExpiresAt: &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision: %v", perr)
	}

	// Remote device NOT allowed for ScopeHumanChoice must fail pre-lookup with generic 403!
	_, errDevScope := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1,
		Ingress: IngressContext{
			Authenticated: true, PrincipalID: "tap:dev-eval-only", LookupEntitled: true, OperatorDiagnosticEntitled: true,
			IngressMechanism: MechTap, RemoteDeviceID: "dev-eval-only",
			RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
		},
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: "chg-111122223333",
		ConfirmNonce: "nonce-scope-valid-0001", Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
	})
	assertGenericSanitized403(t, errDevScope)

	// comment_only forbids free_text; dec.Terms.Options forbids unknown option_id!
	_, errFree := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer", ChoiceTag: "free_text",
	})
	if errFree == nil || errFree.Code != CodeInvalidOption {
		t.Fatalf("comment_only free_text: expected 400 invalid_option, got %v", errFree)
	}
	_, errUnknownOpt := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer", ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-fabricated"),
	})
	if errUnknownOpt == nil || errUnknownOpt.Code != CodeInvalidOption {
		t.Fatalf("unknown option_id: expected 400 invalid_option, got %v", errUnknownOpt)
	}
}

func TestCrossScopeChallengeReturnsScopeMismatchAndFreeTextOnlyEnforced(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, _, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), now, defaultTaskBead(testBeadID, BeadStatusOpen))

	exp := mustParseTime(t, "2026-12-06T12:00:00Z")
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID,
		TargetRef:  "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "free_text_only", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision free_text_only: %v", perr)
	}

	// 1. free_text_only rejects choice_tag=="option" with 400 invalid_option, while allowing "free_text"!
	_, errOpt := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	if errOpt == nil || errOpt.Code != CodeInvalidOption || errorDetailsMap(t, errOpt)["reason"] != "text_mode_requires_free_text" {
		t.Fatalf("free_text_only rejecting option: expected 400 text_mode_requires_free_text, got %v", errOpt)
	}
	txtDig := SHA256Digest([]byte("ship after canary"))
	chgChoice, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer",
		ChoiceTag: "free_text", OptionIDOrTextDigest: strPtr(txtDig),
	})
	if perr != nil {
		t.Fatalf("free_text_only allowing free_text: %v", perr)
	}

	// 2. Cross-scope challenge presented to CommitCommandReport (human_choice challenge) -> 403 operator_capability_scope_mismatch (NOT 404)!
	cmdDig := "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc"
	if _, perr := eng.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-112233445566",
		BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDig,
	}); perr != nil {
		t.Fatalf("RegisterObligation: %v", perr)
	}
	repAt := now
	outDig := "sha256:a33359a633cec87ca63ae8fd0c8e9e9a3485303ab1d11f76c46a1f2ff0388cc7"
	chgCmd, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"), Scope: ScopeHumanCommandReport,
		ObligationID: "obl-112233445566", ObligationVersion: 1, CommandDisposition: "resolved",
		ReportedOutcomeDigest: outDig, HumanReportedAt: &repAt,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge cmd: %v", perr)
	}
	_, errCrossCmd := eng.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"),
		ObligationID: "obl-112233445566", ObligationVersion: 1,
		ChallengeID: chgChoice.ChallengeID, ConfirmNonce: chgChoice.Nonce,
		Disposition: "resolved", ReportedOutcomeDigest: outDig, HumanReportedAt: repAt,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-cmd-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if errCrossCmd == nil || errCrossCmd.Code != CodeNotAuthorized || errorDetailsMap(t, errCrossCmd)["reason"] != "operator_capability_scope_mismatch" {
		t.Fatalf("cross-scope challenge on CommitCommandReport: expected 403 operator_capability_scope_mismatch, got %v", errCrossCmd)
	}

	// 3. Cross-scope challenge presented to CommitHumanChoice (human_command_report challenge) -> 403 operator_capability_scope_mismatch (NOT 404)!
	_, errCrossChoice := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
		ChallengeID: chgCmd.ChallengeID, ConfirmNonce: chgCmd.Nonce,
		Disposition: "answer", ChoiceTag: "free_text", FreeText: strPtr("ship after canary"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if errCrossChoice == nil || errCrossChoice.Code != CodeNotAuthorized || errorDetailsMap(t, errCrossChoice)["reason"] != "operator_capability_scope_mismatch" {
		t.Fatalf("cross-scope challenge on CommitHumanChoice: expected 403 operator_capability_scope_mismatch, got %v", errCrossChoice)
	}
}
