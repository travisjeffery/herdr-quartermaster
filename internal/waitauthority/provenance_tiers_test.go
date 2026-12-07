package waitauthority

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tierCOperatorIngress(channelID string) IngressContext {
	return IngressContext{
		Authenticated:              true,
		PrincipalID:                "operator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		IngressMechanism:           MechOperatorSigner,
		OperatorChannelID:          channelID,
	}
}

func tierBCarrierIngress(channelID string, richRead bool) IngressContext {
	return IngressContext{
		Authenticated:              true,
		PrincipalID:                "relay:local-board",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: false,
		HasRichReadGrant:           richRead,
		TransportRelayed:           true,
		IngressMechanism:           MechOperatorSigner,
		OperatorChannelID:          channelID,
	}
}

func tierAUnentitledIngress(localWorker bool) IngressContext {
	return IngressContext{
		Authenticated:    localWorker,
		PrincipalID:      "worker:work-0142",
		LookupEntitled:   false,
		LocalWorkerClaim: localWorker,
	}
}

func TestUniverseC_G8a_G8b_G8c_AndCarrierProjectionAcrossSiblings(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	cmdDigest1 := "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc"
	cmdDigest2 := "sha256:9c2cc81191636f2afec2437dd42665ae60dd51ca1a167c88163cdf608ef9bd1c"
	cmdDigest3 := "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	outcomeDigest := "sha256:a33359a633cec87ca63ae8fd0c8e9e9a3485303ab1d11f76c46a1f2ff0388cc7"

	// --- G8a: Unprovisioned single-UID host holds RAN: fail-closed (503, protected_lookups == 0) ---
	unprovEng, unprovStore, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T02:25:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	if _, perr := unprovEng.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm:     1,
		Ingress:       tierCOperatorIngress(""),
		ObligationID:  "obl-223344556677",
		BeadID:        testBeadID,
		Issuer:        "coordinator",
		CommandDigest: cmdDigest1,
	}); perr != nil {
		t.Fatalf("RegisterObligation: %v", perr)
	}
	beforeUnprov := unprovStore.Snapshot()
	unprovStore.ResetProtectedLookups()

	// Unauthenticated caller hits 403 FIRST (protected_lookups == 0).
	_, perr := unprovEng.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: tierAUnentitledIngress(false),
		ObligationID: "obl-223344556677", ObligationVersion: 1, ChallengeID: "chg-112233445566",
		ConfirmNonce: "nonce-v10-universe-c-cmd-01", Disposition: "resolved",
		ReportedOutcomeDigest: outcomeDigest, HumanReportedAt: mustParseTime(t, "2026-12-06T02:24:55Z"),
	})
	assertGenericSanitized403(t, perr)
	if unprovStore.TotalProtectedLookups() != 0 || !unprovStore.Snapshot().Equal(beforeUnprov) {
		t.Fatalf("unauthenticated G8a must not read or mutate store")
	}

	// Authenticated local caller hits 503 unsupported_authority with zero protected state (G8a).
	_, perr = unprovEng.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		ObligationID: "obl-223344556677", ObligationVersion: 1, ChallengeID: "chg-112233445566",
		ConfirmNonce: "nonce-v10-universe-c-cmd-01", Disposition: "resolved",
		ReportedOutcomeDigest: outcomeDigest, HumanReportedAt: mustParseTime(t, "2026-12-06T02:24:55Z"),
	})
	if perr == nil || perr.Code != CodeUnsupportedAuthority || perr.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("G8a: expected 503 unsupported_authority, got %v", perr)
	}
	det := errorDetailsMap(t, perr)
	if len(det) != 2 || det["operation_scope"] != "human_command_report" || det["reason"] != "operator_provenance_unverified" {
		t.Fatalf("G8a details must contain ONLY operation_scope & reason, got %v", det)
	}
	if unprovStore.TotalProtectedLookups() != 0 || !unprovStore.Snapshot().Equal(beforeUnprov) {
		t.Fatalf("G8a must have protected_lookups==0 and unchanged store")
	}

	// --- G8b & G8c across 0, 1, and 2 private sibling obligations ---
	// Verify Tier (b) carrier gets byte-identical 329-byte minimal ack (sha256:7c566900...)
	// regardless of sibling count, while siblings stay untouched and stored record holds full G8c Block 1.
	siblingSets := [][]string{
		{},
		{"obl-334455667788"},
		{"obl-334455667788", "obl-445566778899"},
	}
	siblingDigests := map[string]string{
		"obl-334455667788": cmdDigest2,
		"obl-445566778899": cmdDigest3,
	}

	var prevCarrierWire []byte
	for idx, siblings := range siblingSets {
		eng, store, _, clock, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T02:21:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
		if _, perr := eng.RegisterObligation(ctx, RegisterObligationRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"),
			ObligationID: "obl-223344556677", BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDigest1,
		}); perr != nil {
			t.Fatalf("register primary obl: %v", perr)
		}
		for _, sibID := range siblings {
			if _, perr := eng.RegisterObligation(ctx, RegisterObligationRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"),
				ObligationID: sibID, BeadID: testBeadID, Issuer: "coordinator", CommandDigest: siblingDigests[sibID],
			}); perr != nil {
				t.Fatalf("register sibling %s: %v", sibID, perr)
			}
		}

		// Issue challenge at 02:23:00Z (expires 02:28:00Z).
		clock.Set(mustParseTime(t, "2026-12-06T02:23:00Z"))
		reportedAt := mustParseTime(t, "2026-12-06T02:24:55Z")
		chg, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
			FenceTerm:             1,
			Ingress:               tierCOperatorIngress("op-cmd-signer-key-1"),
			Scope:                 ScopeHumanCommandReport,
			ChallengeIDHint:       "chg-112233445566",
			NonceHint:             "nonce-v10-universe-c-cmd-01",
			ObligationID:          "obl-223344556677",
			ObligationVersion:     1,
			CommandDisposition:    "resolved",
			ReportedOutcomeDigest: outcomeDigest,
			HumanReportedAt:       &reportedAt,
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(G8c): %v", perr)
		}

		// Sign canonical G8c preimage with op-cmd-signer-key-1.
		preimage, perr := (HumanCommandReportSigningInput{
			BeadID:                testBeadID,
			BeadIncarnation:       1,
			ChallengeID:           chg.ChallengeID,
			CommandDigest:         cmdDigest1,
			ConfirmNonce:          chg.Nonce,
			Disposition:           "resolved",
			ExpiresAt:             "2026-12-06T02:28:00Z",
			HistoryLineage:        testInstallID,
			HumanReportedAt:       "2026-12-06T02:24:55Z",
			InstallationID:        testInstallID,
			IssuedAt:              "2026-12-06T02:23:00Z",
			ObligationID:          "obl-223344556677",
			ObligationVersion:     1,
			OperatorChannelID:     "op-cmd-signer-key-1",
			ReportedOutcomeDigest: outcomeDigest,
		}).ValidateAndBuildPreimage()
		if perr != nil {
			t.Fatalf("preimage G8c: %v", perr)
		}
		sig := ed25519.Sign(ks.cmdPriv, preimage)

		clock.Set(mustParseTime(t, "2026-12-06T02:25:00Z"))
		// On the 1-sibling Universe C fixture, also verify G8b Blocks 1 & 2, blank-to-ok refusal, and tap refusal.
		if idx == 1 {
			snapBefore := store.Snapshot()

			// Tier (a) local worker claiming --by human fails pre-lookup with generic 403 (92a8e0f1...).
			store.ResetProtectedLookups()
			_, perr := eng.CommitCommandReport(ctx, CommitCommandReportRequest{
				FenceTerm: 1, Ingress: tierAUnentitledIngress(true),
				ObligationID: "obl-223344556677", ObligationVersion: 1, ChallengeID: chg.ChallengeID,
				ConfirmNonce: chg.Nonce, Disposition: "resolved",
				ReportedOutcomeDigest: outcomeDigest, HumanReportedAt: reportedAt,
			})
			assertGenericSanitized403(t, perr)
			if store.TotalProtectedLookups() != 0 || !store.Snapshot().Equal(snapBefore) {
				t.Fatalf("G8b Tier (a): expected protected_lookups==0 and store unchanged")
			}

			// Blank-to-"ok" without outcome text/digest refused.
			_, perr = eng.CommitCommandReport(ctx, CommitCommandReportRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"),
				ObligationID: "obl-223344556677", ObligationVersion: 1, ChallengeID: chg.ChallengeID,
				ConfirmNonce: chg.Nonce, Disposition: "resolved", HumanReportedAt: reportedAt,
				OperatorProof: &OperatorProof{OperatorChannelID: "op-cmd-signer-key-1", Algorithm: "ed25519", Signature: sig},
			})
			if perr == nil || perr.Code != CodeInvalidRequest {
				t.Fatalf("expected 400 invalid_request for blank outcome, got %v", perr)
			}

			// Tap mechanism unconditionally refused for human_command_report.
			_, perr = eng.CommitCommandReport(ctx, CommitCommandReportRequest{
				FenceTerm: 1, Ingress: IngressContext{
					Authenticated: true, PrincipalID: "tap", LookupEntitled: true,
					OperatorDiagnosticEntitled: true, IngressMechanism: MechTap,
				},
				ObligationID: "obl-223344556677", ObligationVersion: 1, ChallengeID: chg.ChallengeID,
				ConfirmNonce: chg.Nonce, Disposition: "resolved",
				ReportedOutcomeDigest: outcomeDigest, HumanReportedAt: reportedAt,
			})
			assertGenericSanitized403(t, perr)

			// G8b Block 2: Tier (c) entitled authenticated operator submitting wrong-scope key (human_choice key).
			_, perr = eng.CommitCommandReport(ctx, CommitCommandReportRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
				ObligationID: "obl-223344556677", ObligationVersion: 1, ChallengeID: chg.ChallengeID,
				ConfirmNonce: chg.Nonce, Disposition: "resolved",
				ReportedOutcomeDigest: outcomeDigest, HumanReportedAt: reportedAt,
				OperatorProof: &OperatorProof{
					OperatorChannelID: "op-signer-key-1",
					Algorithm:         "ed25519",
					Signature:         sig,
					ClaimedScope:      ScopeHumanChoice,
				},
			})
			if perr == nil || perr.Code != CodeNotAuthorized {
				t.Fatalf("G8b Block 2: expected 403 not_authorized, got %v", perr)
			}
			det2 := errorDetailsMap(t, perr)
			if det2["operation_scope"] != "human_command_report" ||
				det2["reason"] != "operator_capability_scope_mismatch" ||
				det2["obligation_id"] != "obl-223344556677" ||
				det2["obligation_state"] != "pending" ||
				det2["receipt_count"].(float64) != 0 ||
				det2["close_admissions"].(float64) != 0 {
				t.Fatalf("G8b Block 2 details mismatch: %v", det2)
			}
			if !store.Snapshot().Equal(snapBefore) {
				t.Fatalf("G8b Block 2 must not mutate store")
			}
		}

		// Fresh commit via Tier (b) signed-only carrier WITHOUT rich read grant -> G8c Block 2 (329 B, 7c566900...)!
		validReq := CommitCommandReportRequest{
			FenceTerm:             1,
			Ingress:               tierBCarrierIngress("op-cmd-signer-key-1", false),
			ObligationID:          "obl-223344556677",
			ObligationVersion:     1,
			ChallengeID:           chg.ChallengeID,
			ConfirmNonce:          chg.Nonce,
			Disposition:           "resolved",
			ReportedOutcomeDigest: outcomeDigest,
			HumanReportedAt:       reportedAt,
			OperatorProof: &OperatorProof{
				OperatorChannelID: "op-cmd-signer-key-1",
				Algorithm:         "ed25519",
				Signature:         sig,
			},
		}
		store.ResetProtectedLookups()
		resp, perr := eng.CommitCommandReport(ctx, validReq)
		if perr != nil {
			t.Fatalf("CommitCommandReport(G8c siblings=%d): %v", len(siblings), perr)
		}
		if store.TotalProtectedLookups() < 1 {
			t.Fatalf("Tier (b) valid commit must perform minimal scoped lookup")
		}
		ackDigest, ackRaw := wireSHA256Hex(t, resp.WireResponse)
		if len(ackRaw) != 329 || ackDigest != g8cBlock2WireSHA256 {
			t.Fatalf("G8c Block 2 mismatch (siblings=%d): len=%d sha256=%s\n%s", len(siblings), len(ackRaw), ackDigest, string(ackRaw))
		}
		if prevCarrierWire != nil && !bytes.Equal(prevCarrierWire, ackRaw) {
			t.Fatalf("Tier (b) carrier ack must be byte-identical across 0/1/2 siblings")
		}
		prevCarrierWire = ackRaw

		// Stored record preserves exact full G8c Block 1 fields and leaves all private siblings untouched.
		if len(resp.StoredRecord.SiblingObligationsUnchanged) != len(siblings) {
			t.Fatalf("stored sibling_obligations_unchanged count mismatch: got %v want %v", resp.StoredRecord.SiblingObligationsUnchanged, siblings)
		}
		afterSnap := store.Snapshot()
		for _, sibID := range siblings {
			if afterSnap.Obligations[sibID].State != ObligationPending {
				t.Fatalf("sibling obligation %s must stay pending", sibID)
			}
		}

		// Replay of exact same valid signed G8c request across all three tiers:
		// Tier (b) carrier -> generic sanitized 403 (92a8e0f1...) with protected_lookups >= 1 (NEVER 409 nonce_spent!).
		store.ResetProtectedLookups()
		_, perr = eng.CommitCommandReport(ctx, validReq)
		assertGenericSanitized403(t, perr)
		if store.TotalProtectedLookups() < 1 || !store.Snapshot().Equal(afterSnap) {
			t.Fatalf("Tier (b) replay must check challenge and return generic 403 with store unchanged")
		}

		// Tier (a) unentitled -> generic sanitized 403 with protected_lookups == 0.
		store.ResetProtectedLookups()
		reqA := validReq
		reqA.Ingress = tierAUnentitledIngress(true)
		_, perr = eng.CommitCommandReport(ctx, reqA)
		assertGenericSanitized403(t, perr)
		if store.TotalProtectedLookups() != 0 {
			t.Fatalf("Tier (a) replay must fail pre-lookup (protected_lookups==0)")
		}

		// Tier (c) entitled operator -> 409 nonce_spent!
		reqC := validReq
		reqC.Ingress = tierCOperatorIngress("op-cmd-signer-key-1")
		_, perr = eng.CommitCommandReport(ctx, reqC)
		if perr == nil || perr.Code != CodeNonceSpent || perr.HTTPStatus() != http.StatusConflict {
			t.Fatalf("Tier (c) replay: expected 409 nonce_spent, got %v", perr)
		}
	}

	// Explicit separate rich read grant returns full G8c Block 1 projection.
	engRich, _, _, clockRich, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T02:21:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	_, _ = engRich.RegisterObligation(ctx, RegisterObligationRequest{FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"), ObligationID: "obl-223344556677", BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDigest1})
	_, _ = engRich.RegisterObligation(ctx, RegisterObligationRequest{FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"), ObligationID: "obl-334455667788", BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDigest2})
	clockRich.Set(mustParseTime(t, "2026-12-06T02:23:00Z"))
	repAt := mustParseTime(t, "2026-12-06T02:24:55Z")
	chgRich, perr := engRich.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"), Scope: ScopeHumanCommandReport,
		ChallengeIDHint: "chg-112233445566", NonceHint: "nonce-v10-universe-c-cmd-01",
		ObligationID: "obl-223344556677", ObligationVersion: 1, CommandDisposition: "resolved",
		ReportedOutcomeDigest: outcomeDigest, HumanReportedAt: &repAt,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge rich: %v", perr)
	}
	preRich, _ := (HumanCommandReportSigningInput{
		BeadID: testBeadID, BeadIncarnation: 1, ChallengeID: chgRich.ChallengeID,
		CommandDigest: cmdDigest1, ConfirmNonce: chgRich.Nonce, Disposition: "resolved",
		ExpiresAt: "2026-12-06T02:28:00Z", HistoryLineage: testInstallID, HumanReportedAt: "2026-12-06T02:24:55Z",
		InstallationID: testInstallID, IssuedAt: "2026-12-06T02:23:00Z", ObligationID: "obl-223344556677",
		ObligationVersion: 1, OperatorChannelID: "op-cmd-signer-key-1", ReportedOutcomeDigest: outcomeDigest,
	}).ValidateAndBuildPreimage()
	clockRich.Set(mustParseTime(t, "2026-12-06T02:25:00Z"))
	respRich, perr := engRich.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: tierBCarrierIngress("op-cmd-signer-key-1", true),
		ObligationID: "obl-223344556677", ObligationVersion: 1, ChallengeID: chgRich.ChallengeID,
		ConfirmNonce: chgRich.Nonce, Disposition: "resolved", ReportedOutcomeDigest: outcomeDigest, HumanReportedAt: repAt,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-cmd-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.cmdPriv, preRich)},
	})
	if perr != nil {
		t.Fatalf("CommitCommandReport with HasRichReadGrant: %v", perr)
	}
	if _, ok := respRich.WireResponse.(*HumanCommandReportCommitRecord); !ok {
		t.Fatalf("expected full HumanCommandReportCommitRecord with HasRichReadGrant, got %T", respRich.WireResponse)
	}
}

func TestUniverseB_G8d_CarrierProjection_And_G8e_AllFiveNegatives(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	authDigest := "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037"
	targetRef := "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d"
	comment := "proceed only while head stays clean"
	commentDigest := SHA256Digest([]byte(comment))
	expAt := mustParseTime(t, "2026-12-06T11:00:00Z")

	// Vary 0, 1, 2 unrelated sibling decisions on another bead to prove Tier (b) G8d Block 2 is byte-identical (304 B, 43ea6328...).
	var prevG8dCarrier []byte
	for sibCount := 0; sibCount <= 2; sibCount++ {
		eng, store, _, clock, verifyCalls := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen), defaultTaskBead("work-0999", BeadStatusOpen))
		if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
			DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, BeadID: testBeadID, TargetRef: targetRef,
			AuthDigest: authDigest, ExpiresAt: &expAt, AbsoluteUseUntilCap: &expAt,
			OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
		}); perr != nil {
			t.Fatalf("PublishDecision(G8d): %v", perr)
		}
		for i := 0; i < sibCount; i++ {
			sid := "dec-000000000001"
			if i == 1 {
				sid = "dec-000000000002"
			}
			_, _ = eng.PublishDecision(ctx, PublishDecisionRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
				DecisionID: sid, Rev: 1, BeadID: "work-0999", TargetRef: targetRef,
				AuthDigest: authDigest, ExpiresAt: &expAt, AbsoluteUseUntilCap: &expAt,
				OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: true, Class: 5,
			})
		}

		chg, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
			ChallengeIDHint: "chg-445566778899", NonceHint: "nonce-v9-universe-b-choice-01",
			DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, Disposition: "answer",
			ChoiceTag: "option_with_comment", OptionIDOrTextDigest: strPtr("opt-1"),
			CommentPresent: true, CommentText: strPtr(comment),
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(G8d): %v", perr)
		}
		preG8d, _ := (HumanChoiceSigningInput{
			AuthDigest: authDigest, BeadID: testBeadID, BeadIncarnation: 1,
			ChallengeID: chg.ChallengeID, ChoiceTag: "option_with_comment",
			CommentDigest: strPtr(commentDigest), CommentPresent: true,
			ConfirmNonce: chg.Nonce, DecisionID: "dec-7a8b9c0d1e2f", Disposition: "answer",
			ExpiresAt: "2026-12-06T10:05:00Z", HistoryLineage: testInstallID, InstallationID: testInstallID,
			IssuedAt: "2026-12-06T10:00:00Z", OperatorChannelID: "op-signer-key-1",
			OptionIDOrTextDigest: strPtr("opt-1"), Rev: 1, TargetRef: targetRef,
		}).ValidateAndBuildPreimage()
		sigG8d := ed25519.Sign(ks.choicePriv, preG8d)

		clock.Set(mustParseTime(t, "2026-12-06T10:03:00Z"))
		if sibCount == 0 {
			snapBefore := store.Snapshot()

			// G8e Negative 1: changed_comment (rejected before signature verify -> verify_calls == 0).
			verifyCalls.Store(0)
			_, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
				DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
				Disposition: "answer", ChoiceTag: "option_with_comment", OptionID: strPtr("opt-1"),
				CommentPresent: true, CommentText: strPtr("proceed even if head changed"),
				OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigG8d},
			})
			if perr == nil || perr.Code != CodeNotAuthorized || verifyCalls.Load() != 0 {
				t.Fatalf("G8e changed_comment: got err=%v verifyCalls=%d", perr, verifyCalls.Load())
			}
			det := errorDetailsMap(t, perr)
			if det["reason"] != "operator_proof_payload_mismatch" ||
				det["mismatch_case"] != "changed_comment" ||
				det["expected_comment_digest"] != "sha256:5e09834e057aef8475da9db30fb160da0694dacae3c02b28e0569138200c1e6d" ||
				det["submitted_comment_digest"] != "sha256:a1bfd26666f88bcad77b258322fcc0bf6411589e3f9ed8b45a11f5dd22cb1ab3" ||
				det["decision_state"] != "open" || det["receipt_count"].(float64) != 0 {
				t.Fatalf("G8e changed_comment details mismatch: %v", det)
			}
			// Same tampered comment via Tier (b) carrier returns generic sanitized 403 (92a8e0f1...).
			_, perrB := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: tierBCarrierIngress("op-signer-key-1", false),
				DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
				Disposition: "answer", ChoiceTag: "option_with_comment", OptionID: strPtr("opt-1"),
				CommentPresent: true, CommentText: strPtr("proceed even if head changed"),
				OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigG8d},
			})
			assertGenericSanitized403(t, perrB)

			// G8e Negative 2: removed_comment (stripping comment from option_with_comment challenge).
			_, perrRem := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
				DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
				Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"), CommentPresent: false,
				OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigG8d},
			})
			if det := errorDetailsMap(t, perrRem); det["mismatch_case"] != "removed_comment" {
				t.Fatalf("G8e removed_comment mismatch: %v", det)
			}
			if !store.Snapshot().Equal(snapBefore) {
				t.Fatalf("G8e negatives must leave store unchanged")
			}
		}

		// Commit fresh G8d via Tier (b) signed-only carrier -> exact 304-byte G8d Block 2 (43ea6328...).
		reqG8d := CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tierBCarrierIngress("op-signer-key-1", false),
			DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
			Disposition: "answer", ChoiceTag: "option_with_comment", OptionID: strPtr("opt-1"),
			CommentPresent: true, CommentText: strPtr(comment), ReceiptIDHint: "rcpt-99bb88cc77dd",
			OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigG8d},
		}
		resp, perr := eng.CommitHumanChoice(ctx, reqG8d)
		if perr != nil {
			t.Fatalf("CommitHumanChoice(G8d sib=%d): %v", sibCount, perr)
		}
		dig, raw := wireSHA256Hex(t, resp.WireResponse)
		if len(raw) != 304 || dig != g8dBlock2WireSHA256 {
			t.Fatalf("G8d Block 2 mismatch (sib=%d): len=%d sha256=%s\n%s", sibCount, len(raw), dig, string(raw))
		}
		if prevG8dCarrier != nil && !bytes.Equal(prevG8dCarrier, raw) {
			t.Fatalf("G8d Block 2 must be byte-identical across sibling counts")
		}
		prevG8dCarrier = raw
		if resp.StoredRecord.ReceiptID != "rcpt-99bb88cc77dd" || resp.StoredRecord.Authorization.Mode != AuthModeHumanReceipt {
			t.Fatalf("G8d stored record mismatch: %+v", resp.StoredRecord)
		}

		// Replay separation: Tier (b) -> generic 403, Tier (c) -> 409 nonce_spent.
		_, perrReplayB := eng.CommitHumanChoice(ctx, reqG8d)
		assertGenericSanitized403(t, perrReplayB)
		reqReplayC := reqG8d
		reqReplayC.Ingress = tierCOperatorIngress("op-signer-key-1")
		_, perrReplayC := eng.CommitHumanChoice(ctx, reqReplayC)
		if perrReplayC == nil || perrReplayC.Code != CodeNonceSpent {
			t.Fatalf("G8d Tier (c) replay: expected 409 nonce_spent, got %v", perrReplayC)
		}
	}

	// G8e Negatives 3 & 4: added_comment (against option-only challenge) & withdrawal_reason_mismatch.
	eng2, _, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	_, _ = eng2.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, BeadID: testBeadID, TargetRef: targetRef,
		AuthDigest: authDigest, ExpiresAt: &expAt, AbsoluteUseUntilCap: &expAt,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	})
	chgOptOnly, perr := eng2.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"), CommentPresent: false,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge opt-only: %v", perr)
	}
	_, perrAdd := eng2.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chgOptOnly.ChallengeID, ConfirmNonce: chgOptOnly.Nonce,
		Disposition: "answer", ChoiceTag: "option_with_comment", OptionID: strPtr("opt-1"),
		CommentPresent: true, CommentText: strPtr("injected comment"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if det := errorDetailsMap(t, perrAdd); det["mismatch_case"] != "added_comment" {
		t.Fatalf("G8e added_comment mismatch: %v", det)
	}

	chgWithdraw, perr := eng2.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, Disposition: "withdraw", ReasonText: "operator withdrew merge",
	})
	if perr != nil {
		t.Fatalf("IssueChallenge withdraw: %v", perr)
	}
	_, perrW := eng2.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chgWithdraw.ChallengeID, ConfirmNonce: chgWithdraw.Nonce,
		Disposition: "withdraw", ReasonText: "tampered withdraw reason",
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if det := errorDetailsMap(t, perrW); det["mismatch_case"] != "withdrawal_reason_mismatch" {
		t.Fatalf("G8e withdrawal_reason_mismatch mismatch: %v", det)
	}
}

func TestUniverseD_G8f1_SharedDevice_And_G8f2_ActionNonceExpiry(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	custody := newMechanismACustody(ks)
	custody.RemoteDevices = map[string]RemoteDeviceConfig{
		"dev-shared-laptop": {
			DeviceID:                  "dev-shared-laptop",
			OperatorName:              "operator",
			TailnetWhoisMatched:       true,
			FC2SelfHostExcluded:       true,
			ExclusiveNonAgentEndpoint: false,
			AllowedScopes:             []CapabilityScope{ScopeHumanChoice},
		},
		"dev-exclusive-phone": {
			DeviceID:                  "dev-exclusive-phone",
			OperatorName:              "operator",
			TailnetWhoisMatched:       true,
			FC2SelfHostExcluded:       true,
			ExclusiveNonAgentEndpoint: true,
			AllowedScopes:             []CapabilityScope{ScopeHumanChoice},
		},
	}

	eng, store, _, clock, _ := newTestEngineWithBeads(t, custody, mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	decExp := mustParseTime(t, "2026-12-06T11:00:00Z")
	presExp := mustParseTime(t, "2026-12-06T10:15:00Z")
	_, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-5c6d7e8f9a0b", Rev: 1, BeadID: testBeadID, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &decExp, AbsoluteUseUntilCap: &decExp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: true, Class: 5,
	})
	if perr != nil {
		t.Fatalf("PublishDecision(G8f): %v", perr)
	}

	// G8f-1: Shared allowlisted remote device WITHOUT Mechanism A proof refused BEFORE lookup (protected_lookups == 0).
	snapBefore := store.Snapshot()
	store.ResetProtectedLookups()
	_, perr = eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1,
		Ingress: IngressContext{
			Authenticated: true, PrincipalID: "remote:shared", LookupEntitled: true,
			IngressMechanism: MechTap, RemoteDeviceID: "dev-shared-laptop",
			RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
		},
		DecisionID: "dec-5c6d7e8f9a0b", Rev: 1, ChallengeID: "chg-5566778899aa",
		ConfirmNonce: "nonce-v9-universe-d-01", Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
	})
	if perr == nil || perr.Code != CodeNotAuthorized {
		t.Fatalf("G8f-1: expected 403 not_authorized, got %v", perr)
	}
	det := errorDetailsMap(t, perr)
	if len(det) != 5 || det["reason"] != "shared_device_requires_operator_proof" ||
		det["tailnet_whois_matched"] != true || det["fc2_self_host_excluded"] != true ||
		det["exclusive_non_agent_endpoint"] != false {
		t.Fatalf("G8f-1 details mismatch (must have zero decision state): %v", det)
	}
	if store.TotalProtectedLookups() != 0 || !store.Snapshot().Equal(snapBefore) {
		t.Fatalf("G8f-1 must have protected_lookups==0 and store unchanged")
	}

	// G8f-2: Exclusive non-agent tap device issues 5m action challenge (10:00Z -> 10:05Z) while
	// 15m presentation nonce (10:15Z) and 60m decision (11:00Z) stay open.
	tapIngress := IngressContext{
		Authenticated: true, PrincipalID: "tap:dev-exclusive-phone", LookupEntitled: true,
		OperatorDiagnosticEntitled: true, IngressMechanism: MechTap,
		OperatorChannelID: "dev-exclusive-phone", RemoteDeviceID: "dev-exclusive-phone",
		RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
	}
	chg, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tapIngress, Scope: ScopeHumanChoice,
		ChallengeIDHint: "chg-5566778899aa", NonceHint: "nonce-v9-universe-d-01",
		DecisionID: "dec-5c6d7e8f9a0b", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
		DeviceID: "dev-exclusive-phone", PresentationNonce: "pres-01", PresentationExpiresAt: &presExp,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge(G8f-2): %v", perr)
	}
	snapAfterChg := store.Snapshot()

	// Exact 5m equality (10:05:00Z) AND 6m cutoff (10:06:00Z) refuse 410 nonce_expired with 0 spend!
	for _, ts := range []string{"2026-12-06T10:05:00Z", "2026-12-06T10:06:00Z"} {
		clock.Set(mustParseTime(t, ts))
		_, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tapIngress,
			DecisionID: "dec-5c6d7e8f9a0b", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
			Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		})
		if perr == nil || perr.Code != CodeNonceExpired || perr.HTTPStatus() != http.StatusGone {
			t.Fatalf("G8f-2 at %s: expected 410 nonce_expired, got %v", ts, perr)
		}
		det2 := errorDetailsMap(t, perr)
		if det2["expired_token"] != "action_confirm_nonce" ||
			det2["action_expires_at"] != "2026-12-06T10:05:00Z" ||
			det2["checked_at"] != ts ||
			det2["presentation_nonce_expires_at"] != "2026-12-06T10:15:00Z" ||
			det2["decision_expires_at"] != "2026-12-06T11:00:00Z" ||
			det2["decision_state"] != "open" ||
			det2["receipt_count"].(float64) != 0 {
			t.Fatalf("G8f-2 details mismatch at %s: %v", ts, det2)
		}
		if !store.Snapshot().Equal(snapAfterChg) {
			t.Fatalf("G8f-2 at %s must leave store & nonce unspent", ts)
		}
	}
}

func TestLinuxKernelSOPeerCredOverRealUnixSocket(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	sockPath := filepath.Join(tmpDir, "op-choice.sock")

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	if err := os.Chmod(sockPath, 0o600); err != nil {
		t.Fatalf("Chmod 0600: %v", err)
	}
	if err := VerifySocketMode(sockPath, 0o600); err != nil {
		t.Fatalf("VerifySocketMode(0600): %v", err)
	}
	// Permissive mode 0660 must fail VerifySocketMode(0600).
	if err := os.Chmod(sockPath, 0o660); err != nil {
		t.Fatalf("Chmod 0660: %v", err)
	}
	if err := VerifySocketMode(sockPath, 0o600); err == nil {
		t.Fatalf("VerifySocketMode must reject 0660 socket")
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		t.Fatalf("Chmod restore 0600: %v", err)
	}

	acceptedCh := make(chan PeerCred, 1)
	errCh := make(chan error, 1)
	go func() {
		srvConn, err := ln.AcceptUnix()
		if err != nil {
			errCh <- err
			return
		}
		defer func() { _ = srvConn.Close() }()
		cred, err := ReadUnixPeerCred(srvConn)
		if err != nil {
			errCh <- err
			return
		}
		acceptedCh <- cred
	}()

	cliConn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer func() { _ = cliConn.Close() }()

	var cred PeerCred
	select {
	case err := <-errCh:
		t.Fatalf("server SO_PEERCRED error: %v", err)
	case cred = <-acceptedCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout waiting for Unix socket accept")
	}
	wantUID := uint32(os.Getuid())
	if cred.UID != wantUID || cred.PID <= 0 {
		t.Fatalf("kernel SO_PEERCRED mismatch: got uid=%d pid=%d, want uid=%d pid>0", cred.UID, cred.PID, wantUID)
	}

	// End-to-end keyless B1 commit authenticated strictly by kernel SO_PEERCRED UID.
	workerUID := wantUID + 1001
	custody := CustodyConfig{
		MechanismAConfigured:  false,
		MechanismB1Configured: true,
		ConfiguredOperatorUID: cred.UID,
		WorkerUIDs:            []uint32{workerUID},
		B1Sockets: map[CapabilityScope]B1SocketConfig{
			ScopeHumanChoice: {
				Scope:             ScopeHumanChoice,
				OperatorChannelID: "op-socket-choice-live",
				SocketPath:        sockPath,
				Mode:              0o600,
				OperatorName:      "operator",
			},
		},
	}
	eng, _, _, clock, _ := newTestEngineWithBeads(t, custody, mustParseTime(t, "2026-12-06T10:10:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	decExp := mustParseTime(t, "2026-12-06T12:00:00Z")
	_, _ = eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID, TargetRef: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		ExpiresAt:  &decExp, AbsoluteUseUntilCap: &decExp,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	})
	b1Ingress := IngressContext{
		Authenticated: true, PrincipalID: "operator:peercred", LookupEntitled: true,
		OperatorDiagnosticEntitled: true, IngressMechanism: MechOperatorSocket,
		SocketScope: ScopeHumanChoice, SocketMode: 0o600,
		HasKernelPeerCred: true, KernelPeerUID: cred.UID,
	}
	_, canon1, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	reason := "Rebased target PR onto updated main; re-present with new head SHA."
	chg, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: b1Ingress, Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon1, ReasonText: reason,
	})
	if perr != nil {
		t.Fatalf("B1 IssueChallenge: %v", perr)
	}
	clock.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
	resp, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: b1Ingress,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason,
	})
	if perr != nil {
		t.Fatalf("B1 CommitHumanChoice over live SO_PEERCRED failed: %v", perr)
	}
	if resp.Receipt.Chooser.Attestation.Via != ViaOperatorSocket || resp.Successor == nil || resp.Successor.Rev != 2 {
		t.Fatalf("unexpected B1 commit result: rcpt=%+v succ=%+v", resp.Receipt, resp.Successor)
	}
}

func TestSharedRemoteDeviceNeverPromotesTierAAndEnforcesEffectiveTierProjection(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	cust := newMechanismACustody(ks)
	cust.RemoteDevices = map[string]RemoteDeviceConfig{
		"dev-shared-laptop": {
			DeviceID:                  "dev-shared-laptop",
			OperatorName:              "operator",
			TailnetWhoisMatched:       true,
			FC2SelfHostExcluded:       true,
			ExclusiveNonAgentEndpoint: false,
			AllowedScopes:             []CapabilityScope{ScopeHumanChoice, ScopeHumanEval},
		},
	}

	now := mustParseTime(t, "2026-12-06T10:00:00Z")
	b1 := universeVBead("work-0142", BeadStatusOpen)
	b2 := universeVBead("work-0143", BeadStatusOpen)
	eng, store, _, clock, _ := newTestEngineWithBeads(t, cust, now, b1, b2)

	authDigest := "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037"
	targetRef := "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d"
	decExp := mustParseTime(t, "2026-12-06T11:00:00Z")
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-5c6d7e8f9a0b", Rev: 1, BeadID: "work-0142", TargetRef: targetRef,
		AuthDigest: authDigest, ExpiresAt: &decExp, AbsoluteUseUntilCap: &decExp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision: %v", perr)
	}

	chgChoice, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-5c6d7e8f9a0b", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	if perr != nil {
		t.Fatalf("IssueChallenge choice: %v", perr)
	}
	preChoice, _ := (HumanChoiceSigningInput{
		AuthDigest: authDigest, BeadID: "work-0142", BeadIncarnation: 1,
		ChallengeID: chgChoice.ChallengeID, ChoiceTag: "option",
		ConfirmNonce: chgChoice.Nonce, DecisionID: "dec-5c6d7e8f9a0b", Disposition: "answer",
		ExpiresAt: chgChoice.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgChoice.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetRef,
	}).ValidateAndBuildPreimage()
	validChoiceProof := &OperatorProof{
		OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preChoice),
	}

	chgEval, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-eval-signer-key-1"), Scope: ScopeHumanEval,
		BeadID: "work-0143", PriorFailuresAcknowledged: []string{},
	})
	if perr != nil {
		t.Fatalf("IssueChallenge eval: %v", perr)
	}
	priorEmptyDig, _, _ := ComputePriorFailuresAcknowledgedDigest(nil)
	preEval, _ := (HumanEvalSigningInput{
		BeadID: "work-0143", BeadIncarnation: 1, CriteriaDigest: b2.CriteriaDigest, CriteriaRev: 1,
		EvalChallengeID: chgEval.ChallengeID, EvalNonce: chgEval.Nonce,
		EvaluatedDeliverableDigest: b2.DeliverableDigest, EvaluatedEvidenceBundleDigest: b2.EvidenceBundleDigest,
		ExpiresAt: chgEval.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgEval.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-eval-signer-key-1", PriorFailuresAcknowledgedDigest: priorEmptyDig,
	}).ValidateAndBuildPreimage()
	validEvalProof := &OperatorProof{
		OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.evalPriv, preEval),
	}

	clock.Set(mustParseTime(t, "2026-12-06T10:02:00Z"))
	snapBefore := store.Snapshot()

	// 1. Tier (a) unentitled or local-worker callers on a shared remote device carrying
	// a VALID Mechanism A proof MUST NEVER be promoted to Tier (b); they fail pre-lookup
	// (protected_lookups == 0) with exact generic sanitized 403!
	tierASharedCases := []struct {
		name    string
		ingress IngressContext
	}{
		{
			name: "lookup_entitled_false",
			ingress: IngressContext{
				Authenticated: true, PrincipalID: "remote:unentitled", LookupEntitled: false,
				IngressMechanism: MechOperatorSigner, OperatorChannelID: "op-signer-key-1",
				RemoteDeviceID: "dev-shared-laptop", RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
			},
		},
		{
			name: "local_worker_claim_true",
			ingress: IngressContext{
				Authenticated: true, PrincipalID: "worker:local", LookupEntitled: true, LocalWorkerClaim: true,
				IngressMechanism: MechOperatorSigner, OperatorChannelID: "op-signer-key-1",
				RemoteDeviceID: "dev-shared-laptop", RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
			},
		},
	}
	for _, tc := range tierASharedCases {
		store.ResetProtectedLookups()
		_, errCh := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tc.ingress,
			DecisionID: "dec-5c6d7e8f9a0b", Rev: 1, ChallengeID: chgChoice.ChallengeID, ConfirmNonce: chgChoice.Nonce,
			Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
			OperatorProof: validChoiceProof,
		})
		assertGenericSanitized403(t, errCh)
		if store.TotalProtectedLookups() != 0 {
			t.Fatalf("%s human_choice: Tier (a) on shared device must have protected_lookups==0, got %d", tc.name, store.TotalProtectedLookups())
		}

		evalIng := tc.ingress
		evalIng.OperatorChannelID = "op-eval-signer-key-1"
		store.ResetProtectedLookups()
		_, errEv := eng.CloseBead(ctx, CloseBeadRequest{
			FenceTerm: 1, Ingress: evalIng, Mode: CloseModeDirectHumanEval, BeadID: "work-0143",
			EvalChallengeID: chgEval.ChallengeID, EvalNonce: chgEval.Nonce,
			EvaluatedDeliverableDigest: b2.DeliverableDigest, EvaluatedEvidenceBundleDigest: b2.EvidenceBundleDigest,
			OperatorProof: validEvalProof,
		})
		assertGenericSanitized403(t, errEv)
		if store.TotalProtectedLookups() != 0 {
			t.Fatalf("%s human_eval: Tier (a) on shared device must have protected_lookups==0, got %d", tc.name, store.TotalProtectedLookups())
		}
	}
	if !store.Snapshot().Equal(snapBefore) {
		t.Fatalf("Tier (a) shared-device attempts must leave store completely unchanged")
	}

	// 2. Shared remote device caller with OperatorDiagnosticEntitled=true and HasRichReadGrant=false
	// is downgraded to effective Tier (b) and MUST receive ONLY MinimalCarrierAckChoice / MinimalCarrierAckEval!
	downgradedChoiceIngress := IngressContext{
		Authenticated: true, PrincipalID: "remote:shared-op", LookupEntitled: true,
		OperatorDiagnosticEntitled: true, HasRichReadGrant: false,
		IngressMechanism: MechOperatorSigner, OperatorChannelID: "op-signer-key-1",
		RemoteDeviceID: "dev-shared-laptop", RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
	}
	respChoice, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: downgradedChoiceIngress,
		DecisionID: "dec-5c6d7e8f9a0b", Rev: 1, ChallengeID: chgChoice.ChallengeID, ConfirmNonce: chgChoice.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: validChoiceProof,
	})
	if perr != nil {
		t.Fatalf("downgraded shared-device CommitHumanChoice failed: %v", perr)
	}
	if _, ok := respChoice.WireResponse.(MinimalCarrierAckChoice); !ok {
		t.Fatalf("downgraded shared-device human_choice must return MinimalCarrierAckChoice without HasRichReadGrant, got %T", respChoice.WireResponse)
	}

	downgradedEvalIngress := IngressContext{
		Authenticated: true, PrincipalID: "remote:shared-op", LookupEntitled: true,
		OperatorDiagnosticEntitled: true, HasRichReadGrant: false,
		IngressMechanism: MechOperatorSigner, OperatorChannelID: "op-eval-signer-key-1",
		RemoteDeviceID: "dev-shared-laptop", RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
	}
	respEval, perr := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: downgradedEvalIngress, Mode: CloseModeDirectHumanEval, BeadID: "work-0143",
		EvalChallengeID: chgEval.ChallengeID, EvalNonce: chgEval.Nonce,
		EvaluatedDeliverableDigest: b2.DeliverableDigest, EvaluatedEvidenceBundleDigest: b2.EvidenceBundleDigest,
		OperatorProof: validEvalProof,
	})
	if perr != nil {
		t.Fatalf("downgraded shared-device human_eval failed: %v", perr)
	}
	if _, ok := respEval.WireResponse.(MinimalCarrierAckEval); !ok {
		t.Fatalf("downgraded shared-device human_eval must return MinimalCarrierAckEval without HasRichReadGrant, got %T", respEval.WireResponse)
	}
}

func TestB1CommandReportDispositionAndTimestampBinding(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T10:00:00Z")
	cust := CustodyConfig{
		MechanismB1Configured: true,
		ConfiguredOperatorUID: 1000,
		WorkerUIDs:            []uint32{2000},
		B1Sockets: map[CapabilityScope]B1SocketConfig{
			ScopeHumanCommandReport: {
				Scope:             ScopeHumanCommandReport,
				OperatorChannelID: "op-socket-cmd-uid-1000",
				SocketPath:        "/run/waitauthority/op-cmd.sock",
				Mode:              0o600,
				OperatorName:      "operator",
			},
		},
	}
	eng, store, _, _, _ := newTestEngineWithBeads(t, cust, now, defaultTaskBead(testBeadID, BeadStatusOpen))
	cmdDig := "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc"
	if _, perr := eng.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-223344556677",
		BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDig,
	}); perr != nil {
		t.Fatalf("RegisterObligation: %v", perr)
	}

	b1CmdIngress := IngressContext{
		Authenticated: true, PrincipalID: "operator:peercred", LookupEntitled: true,
		OperatorDiagnosticEntitled: true, IngressMechanism: MechOperatorSocket,
		SocketScope: ScopeHumanCommandReport, SocketMode: 0o600,
		HasKernelPeerCred: true, KernelPeerUID: 1000,
	}
	outDig := "sha256:a33359a633cec87ca63ae8fd0c8e9e9a3485303ab1d11f76c46a1f2ff0388cc7"
	t1 := mustParseTime(t, "2026-12-06T10:00:00Z")
	t2 := mustParseTime(t, "2026-12-06T10:01:00Z")

	// Empty CommandDisposition MUST be refused at IssueChallenge!
	if _, errEmpty := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: b1CmdIngress, Scope: ScopeHumanCommandReport,
		ObligationID: "obl-223344556677", ObligationVersion: 1,
		ReportedOutcomeDigest: outDig, HumanReportedAt: &t1,
	}); errEmpty == nil || errEmpty.Code != CodeInvalidRequest || errorDetailsMap(t, errEmpty)["reason"] != "invalid_disposition" {
		t.Fatalf("empty CommandDisposition must refuse 400 invalid_disposition, got %v", errEmpty)
	}

	// Issue B1 challenge frozen with disposition="abandoned" and human_reported_at=t1.
	chg, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: b1CmdIngress, Scope: ScopeHumanCommandReport,
		ObligationID: "obl-223344556677", ObligationVersion: 1,
		CommandDisposition: "abandoned", ReportedOutcomeDigest: outDig, HumanReportedAt: &t1,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge B1 abandoned: %v", perr)
	}
	snapBefore := store.Snapshot()

	// Swapping disposition to "resolved" MUST refuse 403 operator_proof_payload_mismatch!
	if _, errDisp := eng.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: b1CmdIngress,
		ObligationID: "obl-223344556677", ObligationVersion: 1,
		ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "resolved", ReportedOutcomeDigest: outDig, HumanReportedAt: t1,
	}); errDisp == nil || errDisp.Code != CodeNotAuthorized || errorDetailsMap(t, errDisp)["reason"] != "operator_proof_payload_mismatch" {
		t.Fatalf("B1 swapped disposition must refuse 403 operator_proof_payload_mismatch, got %v", errDisp)
	}

	// Swapping HumanReportedAt to t2 MUST refuse 403 operator_proof_payload_mismatch!
	if _, errTS := eng.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: b1CmdIngress,
		ObligationID: "obl-223344556677", ObligationVersion: 1,
		ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "abandoned", ReportedOutcomeDigest: outDig, HumanReportedAt: t2,
	}); errTS == nil || errTS.Code != CodeNotAuthorized || errorDetailsMap(t, errTS)["reason"] != "operator_proof_payload_mismatch" {
		t.Fatalf("B1 swapped HumanReportedAt must refuse 403 operator_proof_payload_mismatch, got %v", errTS)
	}
	if !store.Snapshot().Equal(snapBefore) {
		t.Fatalf("rejected B1 command report mismatches must leave challenge unspent and obligation pending")
	}

	// Exact frozen disposition + HumanReportedAt succeeds cleanly as ObligationAbandoned!
	resp, perr := eng.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: b1CmdIngress,
		ObligationID: "obl-223344556677", ObligationVersion: 1,
		ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "abandoned", ReportedOutcomeDigest: outDig, HumanReportedAt: t1,
	})
	if perr != nil || resp.Obligation.State != ObligationAbandoned {
		t.Fatalf("exact B1 abandoned commit failed: resp=%+v err=%v", resp, perr)
	}
}

func TestB2OperatorDeviceEvalSeparationAndMechTapDeviceBinding(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T10:00:00Z")
	cust := CustodyConfig{
		RemoteDevices: map[string]RemoteDeviceConfig{
			"dev-eval-1": {
				DeviceID:                  "dev-eval-1",
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: true,
				AllowedScopes:             []CapabilityScope{ScopeHumanEval},
			},
			"dev-eval-2": {
				DeviceID:                  "dev-eval-2",
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: true,
				AllowedScopes:             []CapabilityScope{ScopeHumanEval},
			},
			"dev-tap-1": {
				DeviceID:                  "dev-tap-1",
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: true,
				AllowedScopes:             []CapabilityScope{ScopeHumanChoice},
			},
			"dev-tap-2": {
				DeviceID:                  "dev-tap-2",
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: true,
				AllowedScopes:             []CapabilityScope{ScopeHumanChoice},
			},
		},
	}

	bEval := universeVBead("work-eval", BeadStatusOpen)
	bChoice := defaultTaskBead("work-choice", BeadStatusOpen)
	eng, store, _, _, _ := newTestEngineWithBeads(t, cust, now, bEval, bChoice)

	// 1. MechTap MUST be rejected on ScopeHumanEval (both IssueChallenge and CloseBead)!
	tapEvalIngress := IngressContext{
		Authenticated: true, PrincipalID: "tap:dev-eval-1", LookupEntitled: true, OperatorDiagnosticEntitled: true,
		IngressMechanism: MechTap, RemoteDeviceID: "dev-eval-1",
		RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
	}
	store.ResetProtectedLookups()
	_, errTapEvalIss := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tapEvalIngress, Scope: ScopeHumanEval, BeadID: "work-eval",
	})
	assertGenericSanitized403(t, errTapEvalIss)
	_, errTapEvalClose := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tapEvalIngress, Mode: CloseModeDirectHumanEval, BeadID: "work-eval",
	})
	assertGenericSanitized403(t, errTapEvalClose)
	if store.TotalProtectedLookups() != 0 {
		t.Fatalf("MechTap on human_eval must fail pre-lookup (protected_lookups==0)")
	}

	// 2. Dedicated B2 MechOperatorDevice works end-to-end on ScopeHumanEval (including empty OperatorChannelID fallback),
	// and a second device sharing an OperatorChannelID CANNOT cross-consume its challenge!
	b2Dev1 := IngressContext{
		Authenticated: true, PrincipalID: "opdev:dev-eval-1", LookupEntitled: true, OperatorDiagnosticEntitled: true,
		IngressMechanism: MechOperatorDevice, OperatorChannelID: "shared-eval-chan", RemoteDeviceID: "dev-eval-1",
		RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
	}
	b2Dev2 := b2Dev1
	b2Dev2.PrincipalID = "opdev:dev-eval-2"
	b2Dev2.RemoteDeviceID = "dev-eval-2"

	chgEval, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: b2Dev1, Scope: ScopeHumanEval, BeadID: "work-eval",
	})
	if perr != nil || chgEval.DeviceID != "dev-eval-1" || chgEval.ChannelMechanism != MechOperatorDevice {
		t.Fatalf("IssueChallenge B2 operator_device: chg=%+v err=%v", chgEval, perr)
	}
	// Cross-device consumption by dev-eval-2 sharing "shared-eval-chan" MUST refuse!
	if _, errCrossEval := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: b2Dev2, Mode: CloseModeDirectHumanEval, BeadID: "work-eval",
		EvalChallengeID: chgEval.ChallengeID, EvalNonce: chgEval.Nonce,
		EvaluatedDeliverableDigest: bEval.DeliverableDigest, EvaluatedEvidenceBundleDigest: bEval.EvidenceBundleDigest,
	}); errCrossEval == nil || errCrossEval.Code != CodeNotAuthorized {
		t.Fatalf("cross-device B2 human_eval must fail 403, got %v", errCrossEval)
	}
	// Same device dev-eval-1 commits cleanly with ViaOperatorDevice!
	respEval, perr := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: b2Dev1, Mode: CloseModeDirectHumanEval, BeadID: "work-eval",
		EvalChallengeID: chgEval.ChallengeID, EvalNonce: chgEval.Nonce,
		EvaluatedDeliverableDigest: bEval.DeliverableDigest, EvaluatedEvidenceBundleDigest: bEval.EvidenceBundleDigest,
	})
	if perr != nil {
		t.Fatalf("B2 operator_device close failed: err=%v", perr)
	}
	evalRec, ok := respEval.StoredRecord.(DirectHumanEvalCloseRecord)
	if !ok || evalRec.Authorization.Evaluator == nil || evalRec.Authorization.Evaluator.Attestation.Via != ViaOperatorDevice {
		t.Fatalf("B2 operator_device close must record ViaOperatorDevice, got %+v", respEval.StoredRecord)
	}

	// Verify empty OperatorChannelID fallback to RemoteDeviceID works cleanly for B2 operator_device!
	bEval2 := universeVBead("work-eval-fallback", BeadStatusOpen)
	engFB, _, _, _, _ := newTestEngineWithBeads(t, cust, now, bEval2)
	b2Fallback := IngressContext{
		Authenticated: true, PrincipalID: "opdev:dev-eval-1", LookupEntitled: true, OperatorDiagnosticEntitled: true,
		IngressMechanism: MechOperatorDevice, RemoteDeviceID: "dev-eval-1",
		RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
	}
	chgFB, perr := engFB.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: b2Fallback, Scope: ScopeHumanEval, BeadID: "work-eval-fallback",
	})
	if perr != nil || chgFB.OperatorChannelID != "dev-eval-1" {
		t.Fatalf("B2 fallback IssueChallenge: chg=%+v err=%v", chgFB, perr)
	}
	if _, perr := engFB.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: b2Fallback, Mode: CloseModeDirectHumanEval, BeadID: "work-eval-fallback",
		EvalChallengeID: chgFB.ChallengeID, EvalNonce: chgFB.Nonce,
		EvaluatedDeliverableDigest: bEval2.DeliverableDigest, EvaluatedEvidenceBundleDigest: bEval2.EvidenceBundleDigest,
	}); perr != nil {
		t.Fatalf("B2 fallback CloseBead failed: %v", perr)
	}

	// 3. Two exclusive MechTap devices sharing OperatorChannelID CANNOT cross-consume human_choice challenges!
	exp := now.Add(time.Hour)
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-1234567890ab", Rev: 1,
		BeadID: "work-choice", TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision choice: %v", perr)
	}
	tap1 := IngressContext{
		Authenticated: true, PrincipalID: "tap:dev-tap-1", LookupEntitled: true, OperatorDiagnosticEntitled: true,
		IngressMechanism: MechTap, OperatorChannelID: "shared-tap-chan", RemoteDeviceID: "dev-tap-1",
		RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
	}
	tap2 := tap1
	tap2.PrincipalID = "tap:dev-tap-2"
	tap2.RemoteDeviceID = "dev-tap-2"

	// Caller-spoofed req.DeviceID ("dev-tap-2") MUST be ignored; server binds chg.DeviceID = "dev-tap-1"!
	chgTap, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tap1, Scope: ScopeHumanChoice,
		DecisionID: "dec-1234567890ab", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"), DeviceID: "dev-tap-2",
	})
	if perr != nil || chgTap.DeviceID != "dev-tap-1" {
		t.Fatalf("IssueChallenge tap1 must bind server-derived DeviceID=dev-tap-1, got chg=%+v err=%v", chgTap, perr)
	}
	if _, errCrossTap := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tap2,
		DecisionID: "dec-1234567890ab", Rev: 1, ChallengeID: chgTap.ChallengeID, ConfirmNonce: chgTap.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
	}); errCrossTap == nil || errCrossTap.Code != CodeNotAuthorized {
		t.Fatalf("cross-device MechTap must refuse 403, got %v", errCrossTap)
	}
	if _, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tap1,
		DecisionID: "dec-1234567890ab", Rev: 1, ChallengeID: chgTap.ChallengeID, ConfirmNonce: chgTap.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
	}); perr != nil {
		t.Fatalf("matching MechTap device commit failed: %v", perr)
	}
}

func TestKeylessB1AndTapEnforceClosedChoiceTagAndOptionCommentFreeTextPairing(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	cust := CustodyConfig{
		MechanismB1Configured: true,
		ConfiguredOperatorUID: 1000,
		WorkerUIDs:            []uint32{2000},
		B1Sockets: map[CapabilityScope]B1SocketConfig{
			ScopeHumanChoice: {
				Scope:             ScopeHumanChoice,
				OperatorChannelID: "op-socket-choice-uid-1000",
				SocketPath:        "/run/waitauthority/op-choice.sock",
				Mode:              0o600,
				OperatorName:      "operator",
			},
		},
		RemoteDevices: map[string]RemoteDeviceConfig{
			"dev-tap-strict": {
				DeviceID:                  "dev-tap-strict",
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: true,
				AllowedScopes:             []CapabilityScope{ScopeHumanChoice},
			},
			"dev-shared-eval-only": {
				DeviceID:                  "dev-shared-eval-only",
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: false,
				AllowedScopes:             []CapabilityScope{ScopeHumanEval}, // NOT human_choice!
			},
		},
	}

	b1Ingress := IngressContext{
		Authenticated: true, PrincipalID: "operator:peercred", LookupEntitled: true,
		OperatorDiagnosticEntitled: true, IngressMechanism: MechOperatorSocket,
		SocketScope: ScopeHumanChoice, SocketMode: 0o600,
		HasKernelPeerCred: true, KernelPeerUID: 1000,
	}
	tapIngress := IngressContext{
		Authenticated: true, PrincipalID: "tap:dev-tap-strict", LookupEntitled: true,
		OperatorDiagnosticEntitled: true, IngressMechanism: MechTap,
		RemoteDeviceID: "dev-tap-strict", RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
	}

	// Publish structured Terms with AllowedTextMode="none" (mutating manifestG8g1Pretty to none).
	noneManifest := strings.Replace(manifestG8g1Pretty, `"allowed_text_mode": "comment_only"`, `"allowed_text_mode": "none"`, 1)
	_, canonNone, perr := ParseAndValidateDecisionTermsV1([]byte(noneManifest))
	if perr != nil {
		t.Fatalf("parse noneManifest: %v", perr)
	}
	eng, store, _, _, _ := newTestEngineWithBeads(t, cust, now, defaultTaskBead(testBeadID, BeadStatusOpen), defaultTaskBead("work-ft", BeadStatusOpen))
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
		BeadID: testBeadID, CanonicalTermsBytes: canonNone,
	}); perr != nil {
		t.Fatalf("PublishDecision none: %v", perr)
	}

	// Non-blocking check: scope-ineligible shared remote device at IssueChallenge MUST fail
	// with generic sanitized 403 (remote_device_not_authorized), NOT shared_device_requires_operator_proof!
	_, errSharedWrongScope := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1,
		Ingress: IngressContext{
			Authenticated: true, PrincipalID: "remote:shared", LookupEntitled: true,
			IngressMechanism: MechTap, RemoteDeviceID: "dev-shared-eval-only",
			RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
		},
		Scope: ScopeHumanChoice, DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
		Disposition: "answer", ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	assertGenericSanitized403(t, errSharedWrongScope)

	// 1. Both B1 and Tap MUST reject empty/invalid ChoiceTag, nil OptionID, and comment/free_text mismatches at IssueChallenge!
	for _, ing := range []IngressContext{b1Ingress, tapIngress} {
		for _, bad := range []struct {
			name string
			req  IssueChallengeRequest
		}{
			{
				name: "empty_choice_tag",
				req: IssueChallengeRequest{
					FenceTerm: 1, Ingress: ing, Scope: ScopeHumanChoice,
					DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer", ChoiceTag: "",
				},
			},
			{
				name: "unknown_choice_tag",
				req: IssueChallengeRequest{
					FenceTerm: 1, Ingress: ing, Scope: ScopeHumanChoice,
					DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer", ChoiceTag: "custom",
				},
			},
			{
				name: "option_nil_option_id",
				req: IssueChallengeRequest{
					FenceTerm: 1, Ingress: ing, Scope: ScopeHumanChoice,
					DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer", ChoiceTag: "option",
				},
			},
			{
				name: "option_with_comment_on_none_mode",
				req: IssueChallengeRequest{
					FenceTerm: 1, Ingress: ing, Scope: ScopeHumanChoice,
					DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer",
					ChoiceTag: "option_with_comment", OptionIDOrTextDigest: strPtr("opt-1"),
					CommentPresent: true, CommentText: strPtr("hello"),
				},
			},
		} {
			if _, errBad := eng.IssueChallenge(ctx, bad.req); errBad == nil || errBad.Code != CodeInvalidOption {
				t.Fatalf("%s (%s): expected 400 invalid_option, got %v", ing.IngressMechanism, bad.name, errBad)
			}
		}
	}

	// 2. Also verify comment_only rejects blank comment and option+commentPresent mismatch;
	// and free_text_only rejects blank/nil FreeText and OptionID+free_text!
	exp := now.Add(time.Hour)
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-111122223333", Rev: 1,
		BeadID: "work-ft", TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision comment_only: %v", perr)
	}
	if _, errBlankCmt := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: b1Ingress, Scope: ScopeHumanChoice,
		DecisionID: "dec-111122223333", Rev: 1, Disposition: "answer",
		ChoiceTag: "option_with_comment", OptionIDOrTextDigest: strPtr("opt-1"),
		CommentPresent: true, CommentText: strPtr("   \t  "),
	}); errBlankCmt == nil || errBlankCmt.Code != CodeInvalidOption {
		t.Fatalf("blank comment on option_with_comment must fail 400 invalid_option, got %v", errBlankCmt)
	}

	// 3. Defense-in-depth at CommitHumanChoice: even if a legacy/corrupted challenge existed
	// with ChoiceTag="", keyless B1/Tap CommitHumanChoice MUST refuse 400 invalid_option!
	snapLegacy := store.Snapshot()
	snapLegacy.Challenges["chg-abcdef123456"] = &ChallengeRecord{
		ChallengeID: "chg-abcdef123456", Scope: ScopeHumanChoice, Nonce: "nonce-legacy-empty-tag-01",
		ChannelMechanism: MechOperatorSocket, OperatorChannelID: "op-socket-choice-uid-1000",
		IssuedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		InstallationID: testInstallID, HistoryLineage: testInstallID,
		BeadID: testBeadID, BeadIncarnation: 1, DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
		AuthDigest:  snapLegacy.Decisions[DecisionKey("dec-8e9f0a1b2c3d", 1)].AuthDigest,
		TargetRef:   snapLegacy.Decisions[DecisionKey("dec-8e9f0a1b2c3d", 1)].TargetRef,
		Disposition: "answer", ChoiceTag: "",
	}
	store.ReplaceStateForFaultInjection(snapLegacy)
	if _, errCommitBad := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: b1Ingress,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: "chg-abcdef123456", ConfirmNonce: "nonce-legacy-empty-tag-01",
		Disposition: "answer", ChoiceTag: "", OptionID: nil,
	}); errCommitBad == nil || errCommitBad.Code != CodeInvalidOption {
		t.Fatalf("keyless B1 CommitHumanChoice with empty ChoiceTag must fail 400 invalid_option, got %v", errCommitBad)
	}
	if store.Snapshot().Decisions[DecisionKey("dec-8e9f0a1b2c3d", 1)].State != DecisionOpen {
		t.Fatalf("rejected empty-choice_tag commit must leave decision OPEN")
	}
}
