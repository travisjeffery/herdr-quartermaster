package waitcutover

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func tierBCarrierIngress() waitauthority.IngressContext {
	return waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "carrier:relay-1",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: false,
		HasRichReadGrant:           false,
		TransportRelayed:           true,
		IngressMechanism:           waitauthority.MechOperatorSigner,
	}
}

func stockGoBadEncodeJSON(t *testing.T, prettyJSON []byte) []byte {
	t.Helper()
	val, perr := waitauthority.StrictParseJSON(prettyJSON)
	if perr != nil {
		t.Fatalf("StrictParseJSON: %v", perr)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(val); err != nil {
		t.Fatalf("stock json encode: %v", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

func publishQualDecision(t *testing.T, eng *waitauthority.Engine, decisionID, targetRef, authDigest, expRFC3339 string) {
	t.Helper()
	ctx := context.Background()
	exp := mustParseTime(t, expRFC3339)
	if _, perr := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOpIngress(""), IdempotencyKey: "sub-" + targetRef,
		RunKind: "verb", Verb: "MERGE", BeadID: qualBeadID, HeadSHA: qualHeadSHA,
		RunIDHint: targetRef,
	}); perr != nil {
		t.Fatalf("SubmitRun(%s): %v", targetRef, perr)
	}
	if _, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOpIngress(""), DecisionID: decisionID, Rev: 1,
		BeadID: qualBeadID, TargetRef: targetRef, TargetAttempt: 1, OwnedByTargetID: targetRef,
		AuthDigest: authDigest, ExpiresAt: &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision(%s): %v", decisionID, perr)
	}
}

// TestV2AuthQual_D1_HumanProvenance qualifies D1/HUMAN-PROVENANCE across
// separated fixture universes (A, B, C, D, S, S-B1, V):
//   - All 6 Ed25519 vectors exact preimage bytes & digests + U+2028/U+2029 pre-sign rejection
//   - Tier (a) pre-lookup zero-disclosure across all 3 scopes x 4 prestates (protected_lookups==0)
//   - Tier (b) minimal carrier success projection across 0/1/2 siblings (G8c Block 2 329B, G8d Block 2 304B)
//     and post-lookup wire redaction (replay -> generic 403, never 409 nonce_spent)
//   - Tier (c) operator replay -> 409 nonce_spent
//   - Universe C (G8a/G8b/G8c), Universe B (G8d + all 5 G8e negatives), Universe D (G8f-1/G8f-2)
//   - Universe S (G8g-1..G8g-5, G8g-2a/b/c whole-object equality & verify_calls, G8g-4 pre-lookup)
//   - Universe S-B1 (G8g-6 direct keyless B1 over real Linux SO_PEERCRED Unix socket + 7 refusals & crossed pairs)
//   - cap <= issued_at 6-step precedence matrix (issuance, absent Step 3, frozen mismatch Step 5, valid, corrupt Step 6, expiry)
func TestV2AuthQual_D1_HumanProvenance(t *testing.T) {
	ctx := context.Background()
	ks := newQualKeySet()

	manifestG8g1Raw := loadFixtureBytes(t, "goldens/G8g1_manifest_supersede_timely.json")
	manifestG8g2Raw := loadFixtureBytes(t, "goldens/G8g2_manifest_supersede_mutated.json")
	manifestG8g3Raw := loadFixtureBytes(t, "goldens/G8g3_manifest_supersede_absolute_only.json")
	manifestG8g4Raw := loadFixtureBytes(t, "goldens/G8g4_manifest_missing_deadline.json")
	manifestG8g5Raw := loadFixtureBytes(t, "goldens/G8g5_manifest_supersede_cap_wins.json")

	_, canon1, perr := waitauthority.ParseAndValidateDecisionTermsV1(manifestG8g1Raw)
	if perr != nil {
		t.Fatalf("ParseAndValidateDecisionTermsV1(G8g-1): %v", perr)
	}
	_, canonMut, perr := waitauthority.ParseAndValidateDecisionTermsV1(manifestG8g2Raw)
	if perr != nil {
		t.Fatalf("ParseAndValidateDecisionTermsV1(G8g-2): %v", perr)
	}
	_, canon3, perr := waitauthority.ParseAndValidateDecisionTermsV1(manifestG8g3Raw)
	if perr != nil {
		t.Fatalf("ParseAndValidateDecisionTermsV1(G8g-3): %v", perr)
	}
	_, canon5, perr := waitauthority.ParseAndValidateDecisionTermsV1(manifestG8g5Raw)
	if perr != nil {
		t.Fatalf("ParseAndValidateDecisionTermsV1(G8g-5): %v", perr)
	}
	badStock1 := stockGoBadEncodeJSON(t, manifestG8g1Raw)

	// 1. All 6 Ed25519 vectors exact preimage lengths, SHA-256 digests, signatures,
	//    pre-sign U+2028/U+2029 operator_channel_id rejection, and zero dual-accept.
	t.Run("all_6_ed25519_vectors_and_presign_rejections", func(t *testing.T) {
		// Vector 1: G8d (791 B, sha256:580af53e...)
		comment := "proceed only while head stays clean"
		commentDigest := waitauthority.SHA256Digest([]byte(waitauthority.FormNormalizeCRLF(comment)))
		g8dIn := waitauthority.HumanChoiceSigningInput{
			AuthDigest:           "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
			BeadID:               qualBeadID,
			BeadIncarnation:      1,
			ChallengeID:          "chg-445566778899",
			ChoiceTag:            "option_with_comment",
			CommentDigest:        strPtr(commentDigest),
			CommentPresent:       true,
			ConfirmNonce:         "nonce-v9-universe-b-choice-01",
			DecisionID:           "dec-7a8b9c0d1e2f",
			Disposition:          "answer",
			ExpiresAt:            "2026-12-06T10:05:00Z",
			HistoryLineage:       qualInstallID,
			InstallationID:       qualInstallID,
			IssuedAt:             "2026-12-06T10:00:00Z",
			OperatorChannelID:    "op-signer-key-1",
			OptionIDOrTextDigest: strPtr("opt-1"),
			Rev:                  1,
			TargetRef:            "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		}
		preG8d, perr := g8dIn.ValidateAndBuildPreimage()
		if perr != nil || len(preG8d) != 791 || waitauthority.SHA256Digest(preG8d) != "sha256:580af53e5330d2754ebec63cfbffb7392bb3906e2902775642a82a22f1ba4f5b" {
			t.Fatalf("Vector 1 G8d mismatch: len=%d dig=%s err=%v", len(preG8d), waitauthority.SHA256Digest(preG8d), perr)
		}
		if !waitauthority.VerifyEd25519(ks.choicePub, preG8d, signEd25519(ks.choicePriv, preG8d), nil) {
			t.Fatalf("G8d verify failed")
		}

		// Pre-sign U+2028 / U+2029 in operator_channel_id MUST fail 400 invalid_request!
		for _, badChan := range []string{"op\u2028west", "op\u2029west"} {
			badIn := g8dIn
			badIn.OperatorChannelID = badChan
			if _, pBad := badIn.ValidateAndBuildPreimage(); pBad == nil || pBad.Code != waitauthority.CodeInvalidRequest {
				t.Fatalf("operator_channel_id %q expected 400 invalid_request, got %v", badChan, pBad)
			}
		}

		// Vector 2: G6c (788 B, sha256:c705afca...)
		priorDig, _, _ := waitauthority.ComputePriorFailuresAcknowledgedDigest([]string{"vrd-1100aa"})
		preG6c, perr := (waitauthority.HumanEvalSigningInput{
			BeadID: qualBeadID, BeadIncarnation: 1,
			CriteriaDigest:                  "sha256:bca679b4e902049d4d5fdcf6b722e7326a9241cae365dbf7ba2c5be404595b2a",
			CriteriaRev:                     1,
			EvalChallengeID:                 "chg-778899aabbcc",
			EvalNonce:                       "eval-nonce-v10-universe-v-01",
			EvaluatedDeliverableDigest:      "sha256:e021f3a85dc4d703a35b2fcbc08ab30023ebe10ca11262bccd663f31d0e3e63d",
			EvaluatedEvidenceBundleDigest:   "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e",
			ExpiresAt:                       "2026-12-06T02:37:00Z",
			HistoryLineage:                  qualInstallID,
			InstallationID:                  qualInstallID,
			IssuedAt:                        "2026-12-06T02:32:00Z",
			OperatorChannelID:               "op-eval-signer-key-1",
			PriorFailuresAcknowledgedDigest: priorDig,
		}).ValidateAndBuildPreimage()
		if perr != nil || len(preG6c) != 788 || waitauthority.SHA256Digest(preG6c) != "sha256:c705afcabd5607166c7894ca8e077f3eeac5ac5344e291a381b469ff254dfdcc" {
			t.Fatalf("Vector 2 G6c mismatch: len=%d dig=%s err=%v", len(preG6c), waitauthority.SHA256Digest(preG6c), perr)
		}

		// Vector 3: G8c (677 B, sha256:a46ca514...)
		preG8c, perr := (waitauthority.HumanCommandReportSigningInput{
			BeadID: qualBeadID, BeadIncarnation: 1, ChallengeID: "chg-112233445566",
			CommandDigest:         "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc",
			ConfirmNonce:          "nonce-v10-universe-c-cmd-01",
			Disposition:           "resolved",
			ExpiresAt:             "2026-12-06T02:28:00Z",
			HistoryLineage:        qualInstallID,
			HumanReportedAt:       "2026-12-06T02:24:55Z",
			InstallationID:        qualInstallID,
			IssuedAt:              "2026-12-06T02:23:00Z",
			ObligationID:          "obl-223344556677",
			ObligationVersion:     1,
			OperatorChannelID:     "op-cmd-signer-key-1",
			ReportedOutcomeDigest: "sha256:a33359a633cec87ca63ae8fd0c8e9e9a3485303ab1d11f76c46a1f2ff0388cc7",
		}).ValidateAndBuildPreimage()
		if perr != nil || len(preG8c) != 677 || waitauthority.SHA256Digest(preG8c) != "sha256:a46ca514c0f82130e06bbf610c04339850d9cae01618b6f63ea09e14dfac0561" {
			t.Fatalf("Vector 3 G8c mismatch: len=%d dig=%s err=%v", len(preG8c), waitauthority.SHA256Digest(preG8c), perr)
		}

		// Vector 4: G8g-1 (1992 B manifest sha256:8f503b55..., 850 B preimage sha256:61df5ee3...)
		if len(canon1) != 1992 || waitauthority.SHA256Digest(canon1) != "sha256:8f503b55ca5e5a374726dc8673acc80e153aa4c4bc04e8435400039cb1a2b732" {
			t.Fatalf("G8g-1 manifest canonical mismatch: len=%d dig=%s", len(canon1), waitauthority.SHA256Digest(canon1))
		}
		pre1, _, _, perr := waitauthority.PrepareAndSignSupersede(ks.choicePriv, canon1, "Rebased target PR onto updated main; re-present with new head SHA.", waitauthority.HumanChoiceSigningInput{
			AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
			BeadID:     qualBeadID, BeadIncarnation: 1, ChallengeID: "chg-66778899aabb",
			ConfirmNonce: "nonce-v11-universe-s-supersede-01", DecisionID: "dec-8e9f0a1b2c3d",
			ExpiresAt: "2026-12-06T10:15:00Z", HistoryLineage: qualInstallID, InstallationID: qualInstallID,
			IssuedAt: "2026-12-06T10:10:00Z", OperatorChannelID: "op-signer-key-1", Rev: 1,
			TargetRef: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		})
		if perr != nil || len(pre1) != 850 || waitauthority.SHA256Digest(pre1) != "sha256:61df5ee359041df4616a109511d9e783750c7784dd9e2b5401503408b5b8c249" {
			t.Fatalf("Vector 4 G8g-1 mismatch: len=%d dig=%s err=%v", len(pre1), waitauthority.SHA256Digest(pre1), perr)
		}

		// Vector 5: G8g-3 absolute-only (1992 B manifest sha256:8d9abea9..., 849 B preimage sha256:b6782565...)
		if len(canon3) != 1992 || waitauthority.SHA256Digest(canon3) != "sha256:8d9abea961f600e29092e6c847baa5a906f703629869224b094550aab38b5ade" {
			t.Fatalf("G8g-3 manifest canonical mismatch: len=%d dig=%s", len(canon3), waitauthority.SHA256Digest(canon3))
		}
		pre3, _, _, perr := waitauthority.PrepareAndSignSupersede(ks.choicePriv, canon3, "Rebased target PR onto updated main; re-present with absolute-only use cutoff.", waitauthority.HumanChoiceSigningInput{
			AuthDigest: "sha256:134d3da61fe59c658030972a9956b2835bc2a76f027b708a7f8a002bdf3e2d51",
			BeadID:     qualBeadID, BeadIncarnation: 1, ChallengeID: "chg-8899aabbccdd",
			ConfirmNonce: "nonce-v12-universe-s-abs-only-01", DecisionID: "dec-9f0a1b2c3d4e",
			ExpiresAt: "2026-12-06T10:15:00Z", HistoryLineage: qualInstallID, InstallationID: qualInstallID,
			IssuedAt: "2026-12-06T10:10:00Z", OperatorChannelID: "op-signer-key-1", Rev: 1,
			TargetRef: "run-a-4c9d5e0f6a1b7c2d8e3f9a0b5c6d7e8f",
		})
		if perr != nil || len(pre3) != 849 || waitauthority.SHA256Digest(pre3) != "sha256:b67825654b28f8f5b9289ca8e8f3535bbb208c5e3458cd93f11549ec566174d2" {
			t.Fatalf("Vector 5 G8g-3 mismatch: len=%d dig=%s err=%v", len(pre3), waitauthority.SHA256Digest(pre3), perr)
		}

		// Vector 6: G8g-5 timely cap-wins (1992 B manifest sha256:9f39981e..., 849 B preimage sha256:0e33f2e8...)
		if len(canon5) != 1992 || waitauthority.SHA256Digest(canon5) != "sha256:9f39981e656810d75b6fc73b2f4a85b6581ff6b8dee4a290cc7c661173e7c3a9" {
			t.Fatalf("G8g-5 manifest canonical mismatch: len=%d dig=%s", len(canon5), waitauthority.SHA256Digest(canon5))
		}
		pre5, _, _, perr := waitauthority.PrepareAndSignSupersede(ks.choicePriv, canon5, "Rebased target PR onto updated main; re-present with tighter absolute use cap.", waitauthority.HumanChoiceSigningInput{
			AuthDigest: "sha256:24ab00feb7120edc3f32994fa47ec15677edc0e390263818e384af98303601b7",
			BeadID:     qualBeadID, BeadIncarnation: 1, ChallengeID: "chg-99aabbccddee",
			ConfirmNonce: "nonce-v13-universe-s-cap-wins-01", DecisionID: "dec-a01b2c3d4e5f",
			ExpiresAt: "2026-12-06T10:15:00Z", HistoryLineage: qualInstallID, InstallationID: qualInstallID,
			IssuedAt: "2026-12-06T10:10:00Z", OperatorChannelID: "op-signer-key-1", Rev: 1,
			TargetRef: "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
		})
		if perr != nil || len(pre5) != 849 || waitauthority.SHA256Digest(pre5) != "sha256:0e33f2e8c7ec528c986bfd822dc6102cba4d00e2ae44bcbbcd93aca19cb842aa" {
			t.Fatalf("Vector 6 G8g-5 mismatch: len=%d dig=%s err=%v", len(pre5), waitauthority.SHA256Digest(pre5), perr)
		}
	})

	// 2. Tier (a) pre-lookup zero-disclosure across ALL 3 scopes x 4 object prestates (protected_lookups == 0).
	t.Run("tier_a_pre_lookup_zero_disclosure_all_3_scopes", func(t *testing.T) {
		eng, store, _, _, _ := newQualEngine(t, newDualAB1Custody(ks), mustParseTime(t, "2026-12-06T10:01:00Z"), universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, eng, "dec-7a8b9c0d1e2f", "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
			"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T12:00:00Z")
		_, _ = eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
			FenceTerm: 1, Ingress: tierCOpIngress(""), ObligationID: "obl-223344556677",
			BeadID: qualBeadID, Issuer: "worker", TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
			CommandDigest: "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc",
		})
		snapBefore := store.Snapshot()

		forgedUID := uint32(1000)
		tierAIngresses := []waitauthority.IngressContext{
			{Authenticated: false},
			{Authenticated: true, PrincipalID: "worker:local", LocalWorkerClaim: true, LookupEntitled: false},
			{Authenticated: true, PrincipalID: "relay:unentitled", TransportRelayed: true, LookupEntitled: false},
			{
				Authenticated: true, PrincipalID: "worker:uid-2001", LookupEntitled: true,
				IngressMechanism: waitauthority.MechOperatorSocket, SocketScope: waitauthority.ScopeHumanChoice,
				SocketMode: 0o600, HasKernelPeerCred: true, KernelPeerUID: 2001, CallerAssertedPeerUID: &forgedUID,
			},
		}
		for _, ing := range tierAIngresses {
			for _, objID := range []string{"dec-7a8b9c0d1e2f", "dec-000000000000"} {
				store.ResetProtectedLookups()
				opt := "opt-1"
				_, perr := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
					FenceTerm: 1, Ingress: ing, DecisionID: objID, Rev: 1,
					ChallengeID: "chg-445566778899", ConfirmNonce: "nonce-tier-a-choice-01", Disposition: "answer", ChoiceTag: "option", OptionID: &opt,
				})
				assertGenericSanitized403(t, perr)
				if store.TotalProtectedLookups() != 0 {
					t.Fatalf("Tier (a) human_choice obj=%s lookups=%d want 0", objID, store.TotalProtectedLookups())
				}
			}
			for _, oblID := range []string{"obl-223344556677", "obl-000000000000"} {
				store.ResetProtectedLookups()
				_, perr := eng.CommitCommandReport(ctx, waitauthority.CommitCommandReportRequest{
					FenceTerm: 1, Ingress: ing, ObligationID: oblID, ObligationVersion: 1,
					ChallengeID: "chg-112233445566", ConfirmNonce: "nonce-tier-a-cmd-01", Disposition: "resolved",
					ReportedOutcomeText: "ok", ReportedOutcomeDigest: waitauthority.SHA256Digest([]byte("ok")),
					HumanReportedAt: mustParseTime(t, "2026-12-06T10:01:00Z"),
				})
				assertGenericSanitized403(t, perr)
				if store.TotalProtectedLookups() != 0 {
					t.Fatalf("Tier (a) human_command_report obl=%s lookups=%d want 0", oblID, store.TotalProtectedLookups())
				}
			}
			for _, beadID := range []string{qualBeadID, "work-absent-9999"} {
				store.ResetProtectedLookups()
				_, perr := eng.CloseBead(ctx, waitauthority.CloseBeadRequest{
					FenceTerm: 1, Ingress: ing, Mode: waitauthority.CloseModeDirectHumanEval,
					WriterKind: "operator", BeadID: beadID,
				})
				assertGenericSanitized403(t, perr)
				if store.TotalProtectedLookups() != 0 {
					t.Fatalf("Tier (a) human_eval bead=%s lookups=%d want 0", beadID, store.TotalProtectedLookups())
				}
			}
		}
		if !store.Snapshot().Equal(snapBefore) {
			t.Fatalf("Tier (a) refusals mutated store")
		}
	})

	// 3. Tier (b) minimal carrier success projection across 0/1/2 private siblings (G8c Block 2 329B & G8d Block 2 304B)
	//    + Tier (b) replay redacted to generic 403 + Tier (c) replay returns 409 nonce_spent + G8a/G8b/G8e.
	t.Run("tier_b_minimal_carrier_projections_0_1_2_siblings_and_tier_c_replay", func(t *testing.T) {
		// G8c across 0, 1, and 2 private sibling obligations!
		siblingSets := [][]string{
			{},
			{"obl-334455667788"},
			{"obl-334455667788", "obl-445566778899"},
		}
		outcomeText := "migration checksum verified on staging db"
		outcomeDig := "sha256:a33359a633cec87ca63ae8fd0c8e9e9a3485303ab1d11f76c46a1f2ff0388cc7"
		cmdDig := "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc"

		for sibIdx, siblings := range siblingSets {
			eng, store, _, clock, _ := newQualEngine(t, newMechACustody(ks), mustParseTime(t, "2026-12-06T02:23:00Z"), universeVBeadQual(qualBeadID, waitauthority.BeadStatusOpen))
			_, _ = eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
				FenceTerm: 1, Ingress: tierCOpIngress(""), ObligationID: "obl-223344556677",
				BeadID: qualBeadID, Issuer: "worker", TargetRef: "run-a-11111111111111111111111111111111", CommandDigest: cmdDig,
			})
			for _, sib := range siblings {
				_, _ = eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
					FenceTerm: 1, Ingress: tierCOpIngress(""), ObligationID: sib,
					BeadID: qualBeadID, Issuer: "worker", TargetRef: "run-a-11111111111111111111111111111111", CommandDigest: cmdDig,
				})
			}
			chg, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
				FenceTerm: 1, Ingress: tierCOpIngress("op-cmd-signer-key-1"), Scope: waitauthority.ScopeHumanCommandReport,
				ChallengeIDHint: "chg-112233445566", NonceHint: "nonce-v10-universe-c-cmd-01",
				ObligationID: "obl-223344556677", ObligationVersion: 1,
				CommandDisposition: "resolved", ReportedOutcomeText: outcomeText, ReportedOutcomeDigest: outcomeDig,
			})
			if perr != nil {
				t.Fatalf("IssueChallenge(G8c sibs=%d): %v", sibIdx, perr)
			}
			preG8c, _ := (waitauthority.HumanCommandReportSigningInput{
				BeadID: qualBeadID, BeadIncarnation: 1, ChallengeID: chg.ChallengeID,
				CommandDigest: cmdDig, ConfirmNonce: chg.Nonce, Disposition: "resolved",
				ExpiresAt: "2026-12-06T02:28:00Z", HistoryLineage: qualInstallID,
				HumanReportedAt: "2026-12-06T02:24:55Z", InstallationID: qualInstallID,
				IssuedAt: "2026-12-06T02:23:00Z", ObligationID: "obl-223344556677", ObligationVersion: 1,
				OperatorChannelID: "op-cmd-signer-key-1", ReportedOutcomeDigest: outcomeDig,
			}).ValidateAndBuildPreimage()
			sigG8c := signEd25519(ks.cmdPriv, preG8c)

			clock.Set(mustParseTime(t, "2026-12-06T02:25:00Z"))
			commitReq := waitauthority.CommitCommandReportRequest{
				FenceTerm: 1, Ingress: tierBCarrierIngress(), ObligationID: "obl-223344556677", ObligationVersion: 1,
				ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce, Disposition: "resolved",
				ReportedOutcomeText: outcomeText, ReportedOutcomeDigest: outcomeDig,
				HumanReportedAt: mustParseTime(t, "2026-12-06T02:24:55Z"),
				OperatorProof: &waitauthority.OperatorProof{
					OperatorChannelID: "op-cmd-signer-key-1", Algorithm: "ed25519", Signature: sigG8c,
				},
			}
			resp, perr := eng.CommitCommandReport(ctx, commitReq)
			if perr != nil {
				t.Fatalf("G8c Tier (b) commit sibs=%d failed: %v", sibIdx, perr)
			}
			// Exact 329 B byte-for-byte match against G8c Block 2 (7c566900...) across 0, 1, AND 2 siblings!
			assertWireMatchesGoldenBytes(t, "G8c_Block2_carrier_ack", resp.WireResponse, "goldens/G8c2_command_report_carrier_ack.json")
			dig, raw := wireSHA256Hex(t, resp.WireResponse)
			if len(raw) != 329 || dig != g8cBlock2WireSHA256 {
				t.Fatalf("G8c Block 2 mismatch: len=%d dig=%s", len(raw), dig)
			}
			// All private siblings remain 100% untouched!
			for _, sib := range siblings {
				if store.Snapshot().Obligations[sib].State != waitauthority.ObligationPending {
					t.Fatalf("sibling %s was mutated!", sib)
				}
			}
			// Replay of exact same signed G8c on Tier (b) carrier -> generic 403 (NEVER 409 nonce_spent!), lookups >= 1, store unchanged!
			snapSpent := store.Snapshot()
			store.ResetProtectedLookups()
			_, perrRepB := eng.CommitCommandReport(ctx, commitReq)
			assertGenericSanitized403(t, perrRepB)
			if store.TotalProtectedLookups() < 1 || !store.Snapshot().Equal(snapSpent) {
				t.Fatalf("Tier (b) G8c replay: lookups=%d store_unchanged=%v", store.TotalProtectedLookups(), store.Snapshot().Equal(snapSpent))
			}
			// Replay of exact same signed G8c as Tier (c) entitled operator -> 409 nonce_spent!
			commitReqC := commitReq
			commitReqC.Ingress = tierCOpIngress("op-cmd-signer-key-1")
			_, perrRepC := eng.CommitCommandReport(ctx, commitReqC)
			if perrRepC == nil || perrRepC.Code != waitauthority.CodeNonceSpent || !store.Snapshot().Equal(snapSpent) {
				t.Fatalf("Tier (c) G8c replay expected 409 nonce_spent, got %v", perrRepC)
			}
		}

		// G8d across 0, 1, and 2 unrelated private sibling decisions + obligations!
		comment := "proceed only while head stays clean"
		commentDigest := waitauthority.SHA256Digest([]byte(waitauthority.FormNormalizeCRLF(comment)))
		opt1 := "opt-1"
		for sibCount := 0; sibCount <= 2; sibCount++ {
			beads := []*waitauthority.BeadRecord{defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen)}
			sibBeadIDs := make([]string, 0, sibCount)
			for s := 0; s < sibCount; s++ {
				sibBead := "work-sib-" + string(rune('1'+s))
				sibBeadIDs = append(sibBeadIDs, sibBead)
				beads = append(beads, defaultQualTaskBead(sibBead, waitauthority.BeadStatusOpen))
			}
			eng, store, _, clock, _ := newQualEngine(t, newMechACustody(ks), mustParseTime(t, "2026-12-06T10:00:00Z"), beads...)
			publishQualDecision(t, eng, "dec-7a8b9c0d1e2f", "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
				"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T12:00:00Z")
			// Publish real unrelated private sibling decisions and pending obligations on sibling beads.
			sibDecIDs := make([]string, 0, sibCount)
			sibOblIDs := make([]string, 0, sibCount)
			sibExp := mustParseTime(t, "2026-12-06T12:00:00Z")
			for s, sibBead := range sibBeadIDs {
				sibRunID := "run-a-0000000000000000000000000000000" + string(rune('1'+s))
				sibDecID := "dec-00000000001" + string(rune('1'+s))
				sibOblID := "obl-00000000001" + string(rune('1'+s))
				if _, perr := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
					FenceTerm: 1, Ingress: tierCOpIngress(""), IdempotencyKey: "sub-" + sibRunID,
					RunKind: "verb", Verb: "MERGE", BeadID: sibBead, HeadSHA: qualHeadSHA,
					RunIDHint: sibRunID,
				}); perr != nil {
					t.Fatalf("SubmitRun(%s): %v", sibRunID, perr)
				}
				if _, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
					FenceTerm: 1, Ingress: tierCOpIngress(""), DecisionID: sibDecID, Rev: 1,
					BeadID: sibBead, TargetRef: sibRunID, TargetAttempt: 1, OwnedByTargetID: sibRunID,
					AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
					ExpiresAt:  &sibExp, AbsoluteUseUntilCap: &sibExp,
					OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
				}); perr != nil {
					t.Fatalf("PublishDecision(%s): %v", sibDecID, perr)
				}
				if _, perr := eng.RegisterObligation(ctx, waitauthority.RegisterObligationRequest{
					FenceTerm: 1, Ingress: tierCOpIngress(""), ObligationID: sibOblID,
					BeadID: sibBead, Issuer: "worker", TargetRef: sibRunID,
					CommandDigest: waitauthority.SHA256Digest([]byte("private-sib-cmd-" + sibBead)),
				}); perr != nil {
					t.Fatalf("RegisterObligation(%s): %v", sibOblID, perr)
				}
				sibDecIDs = append(sibDecIDs, sibDecID)
				sibOblIDs = append(sibOblIDs, sibOblID)
			}
			chg, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
				FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"), Scope: waitauthority.ScopeHumanChoice,
				ChallengeIDHint: "chg-445566778899", NonceHint: "nonce-v9-universe-b-choice-01",
				DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, Disposition: "answer",
				ChoiceTag: "option_with_comment", OptionIDOrTextDigest: &opt1,
				CommentPresent: true, CommentText: strPtr(comment),
			})
			if perr != nil {
				t.Fatalf("IssueChallenge(G8d sibs=%d): %v", sibCount, perr)
			}
			preG8d, _ := (waitauthority.HumanChoiceSigningInput{
				AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
				BeadID:     qualBeadID, BeadIncarnation: 1, ChallengeID: chg.ChallengeID,
				ChoiceTag: "option_with_comment", CommentDigest: strPtr(commentDigest), CommentPresent: true,
				ConfirmNonce: chg.Nonce, DecisionID: "dec-7a8b9c0d1e2f", Disposition: "answer",
				ExpiresAt: "2026-12-06T10:05:00Z", HistoryLineage: qualInstallID, InstallationID: qualInstallID,
				IssuedAt: "2026-12-06T10:00:00Z", OperatorChannelID: "op-signer-key-1",
				OptionIDOrTextDigest: &opt1, Rev: 1, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
			}).ValidateAndBuildPreimage()
			sigG8d := signEd25519(ks.choicePriv, preG8d)

			clock.Set(mustParseTime(t, "2026-12-06T10:02:00Z"))
			// Negative G8e (changed comment) as Tier (c) operator BEFORE valid commit -> refuses with expected_comment_digest, zero signed_*, nonce unspent!
			if sibCount == 0 {
				tamperedComment := "proceed even if head changed"
				_, perrG8e := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
					FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
					DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
					Disposition: "answer", ChoiceTag: "option_with_comment", OptionID: &opt1,
					CommentPresent: true, CommentText: &tamperedComment,
					OperatorProof: &waitauthority.OperatorProof{
						OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigG8d,
					},
				})
				if perrG8e == nil || perrG8e.Code != waitauthority.CodeNotAuthorized {
					t.Fatalf("G8e changed-comment expected 403, got %v", perrG8e)
				}
				assertWireMatchesGoldenBytes(t, "G8e_changed_comment", perrG8e.Envelope(), "goldens/G8e_choice_changed_comment_refusal.json")

				// Removed-comment negative -> 403, nonce unspent.
				if _, perrRem := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
					FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
					DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
					Disposition: "answer", ChoiceTag: "option", OptionID: &opt1, CommentPresent: false,
					OperatorProof: &waitauthority.OperatorProof{
						OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigG8d,
					},
				}); perrRem == nil || perrRem.Code != waitauthority.CodeNotAuthorized {
					t.Fatalf("G8e removed-comment expected 403, got %v", perrRem)
				}

				// Added-comment negative (challenge issued for option without comment, commit adds comment) -> 403, nonce unspent!
				chgNoCmt, perrNC := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
					FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"), Scope: waitauthority.ScopeHumanChoice,
					ChallengeIDHint: "chg-4455667788a0", NonceHint: "nonce-v9-added-comment-neg-01",
					DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, Disposition: "answer",
					ChoiceTag: "option", OptionIDOrTextDigest: &opt1, CommentPresent: false,
				})
				if perrNC != nil {
					t.Fatalf("IssueChallenge(no-comment): %v", perrNC)
				}
				preNoCmt, _ := (waitauthority.HumanChoiceSigningInput{
					AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
					BeadID:     qualBeadID, BeadIncarnation: 1, ChallengeID: chgNoCmt.ChallengeID,
					ChoiceTag: "option", CommentPresent: false, ConfirmNonce: chgNoCmt.Nonce,
					DecisionID: "dec-7a8b9c0d1e2f", Disposition: "answer",
					ExpiresAt: fmtRFC3339(chgNoCmt.ExpiresAt), HistoryLineage: qualInstallID, InstallationID: qualInstallID,
					IssuedAt: fmtRFC3339(chgNoCmt.IssuedAt), OperatorChannelID: "op-signer-key-1",
					OptionIDOrTextDigest: &opt1, Rev: 1, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
				}).ValidateAndBuildPreimage()
				addedCmt := "unexpected injected comment"
				if _, perrAdd := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
					FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
					DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chgNoCmt.ChallengeID, ConfirmNonce: chgNoCmt.Nonce,
					Disposition: "answer", ChoiceTag: "option_with_comment", OptionID: &opt1,
					CommentPresent: true, CommentText: &addedCmt,
					OperatorProof: &waitauthority.OperatorProof{
						OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: signEd25519(ks.choicePriv, preNoCmt),
					},
				}); perrAdd == nil || perrAdd.Code != waitauthority.CodeNotAuthorized {
					t.Fatalf("G8e added-comment expected 403, got %v", perrAdd)
				}

				// Withdrawal-reason-mismatch negative -> 403, nonce unspent!
				origWReason := "withdrawing stale decision"
				chgW, perrW := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
					FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"), Scope: waitauthority.ScopeHumanChoice,
					ChallengeIDHint: "chg-4455667788a1", NonceHint: "nonce-v9-withdraw-reason-01",
					DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, Disposition: "withdraw", ReasonText: origWReason,
				})
				if perrW != nil {
					t.Fatalf("IssueChallenge(withdraw): %v", perrW)
				}
				wDig := waitauthority.SHA256Digest([]byte(waitauthority.FormNormalizeCRLF(origWReason)))
				preW, _ := (waitauthority.HumanChoiceSigningInput{
					AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
					BeadID:     qualBeadID, BeadIncarnation: 1, ChallengeID: chgW.ChallengeID,
					ChoiceTag: "none", CommentPresent: false, ConfirmNonce: chgW.Nonce,
					DecisionID: "dec-7a8b9c0d1e2f", Disposition: "withdraw", ReasonDigest: &wDig,
					ExpiresAt: fmtRFC3339(chgW.ExpiresAt), HistoryLineage: qualInstallID, InstallationID: qualInstallID,
					IssuedAt: fmtRFC3339(chgW.IssuedAt), OperatorChannelID: "op-signer-key-1",
					Rev: 1, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
				}).ValidateAndBuildPreimage()
				if _, perrWMis := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
					FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
					DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chgW.ChallengeID, ConfirmNonce: chgW.Nonce,
					Disposition: "withdraw", ReasonText: "tampered withdrawal reason",
					OperatorProof: &waitauthority.OperatorProof{
						OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: signEd25519(ks.choicePriv, preW),
					},
				}); perrWMis == nil || perrWMis.Code != waitauthority.CodeNotAuthorized {
					t.Fatalf("G8e withdrawal-reason-mismatch expected 403, got %v", perrWMis)
				}
			}

			// Valid Tier (b) carrier commit -> exact 304 B G8d Block 2 (43ea6328...) across 0, 1, 2 siblings!
			reqB := waitauthority.CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: tierBCarrierIngress(),
				DecisionID: "dec-7a8b9c0d1e2f", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
				Disposition: "answer", ChoiceTag: "option_with_comment", OptionID: &opt1,
				CommentPresent: true, CommentText: strPtr(comment), ReceiptIDHint: "rcpt-99bb88cc77dd",
				OperatorProof: &waitauthority.OperatorProof{
					OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigG8d,
				},
			}
			resD, perr := eng.CommitHumanChoice(ctx, reqB)
			if perr != nil {
				t.Fatalf("G8d Tier (b) commit sibs=%d failed: %v", sibCount, perr)
			}
			assertWireMatchesGoldenBytes(t, "G8d_Block2_carrier_ack", resD.WireResponse, "goldens/G8d2_choice_option_comment_carrier_ack.json")
			digD, rawD := wireSHA256Hex(t, resD.WireResponse)
			if len(rawD) != 304 || digD != g8dBlock2WireSHA256 {
				t.Fatalf("G8d Block 2 mismatch: len=%d dig=%s", len(rawD), digD)
			}
			// Every unrelated private sibling decision & obligation MUST remain completely untouched!
			snapAfterG8d := store.Snapshot()
			for _, sibDecID := range sibDecIDs {
				dRec := snapAfterG8d.Decisions[waitauthority.DecisionKey(sibDecID, 1)]
				if dRec == nil || dRec.State != waitauthority.DecisionOpen {
					t.Fatalf("sibling decision %s was mutated: %+v", sibDecID, dRec)
				}
			}
			for _, sibOblID := range sibOblIDs {
				oRec := snapAfterG8d.Obligations[sibOblID]
				if oRec == nil || oRec.State != waitauthority.ObligationPending {
					t.Fatalf("sibling obligation %s was mutated: %+v", sibOblID, oRec)
				}
			}

			// Replay on Tier (b) carrier -> generic 403 (92a8e0f1...); replay on Tier (c) -> 409 nonce_spent!
			snapSpent := store.Snapshot()
			_, perrRepB := eng.CommitHumanChoice(ctx, reqB)
			assertGenericSanitized403(t, perrRepB)
			reqC := reqB
			reqC.Ingress = tierCOpIngress("op-signer-key-1")
			_, perrRepC := eng.CommitHumanChoice(ctx, reqC)
			if perrRepC == nil || perrRepC.Code != waitauthority.CodeNonceSpent || !store.Snapshot().Equal(snapSpent) {
				t.Fatalf("Tier (c) G8d replay expected 409 nonce_spent, got %v", perrRepC)
			}
		}
	})

	// 4. Universe S: whole-object wire equality on G8g-2(a)/(b)/(c) (verify_calls 0 / 1 / 0),
	//    G8g-4 pre-lookup across open/absent/spent prestates, and G8g-1/G8g-3/G8g-5 positive commits.
	t.Run("universe_S_G8g2_whole_object_G8g4_prelookup_and_positive_supersedes", func(t *testing.T) {
		reason1 := "Rebased target PR onto updated main; re-present with new head SHA."
		eng, store, _, clock, verifyCalls := newQualEngine(t, newMechACustody(ks), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, eng, "dec-8e9f0a1b2c3d", "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
			"sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449", "2026-12-06T12:00:00Z")

		chg1, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"), Scope: waitauthority.ScopeHumanChoice,
			ChallengeIDHint: "chg-66778899aabb", NonceHint: "nonce-v11-universe-s-supersede-01",
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
			ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(G8g-1): %v", perr)
		}
		_, sig1, _, _ := waitauthority.PrepareAndSignSupersede(ks.choicePriv, canon1, reason1, waitauthority.HumanChoiceSigningInput{
			AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
			BeadID:     qualBeadID, BeadIncarnation: 1, ChallengeID: chg1.ChallengeID,
			ConfirmNonce: chg1.Nonce, DecisionID: "dec-8e9f0a1b2c3d", ExpiresAt: "2026-12-06T10:15:00Z",
			HistoryLineage: qualInstallID, InstallationID: qualInstallID, IssuedAt: "2026-12-06T10:10:00Z",
			OperatorChannelID: "op-signer-key-1", Rev: 1, TargetRef: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		})

		clock.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
		snapClean := store.Snapshot()

		// G8g-2(a): non-canonical 1,998 B stock-Go manifest -> exact G8g-2a golden, verify_calls == 0!
		verifyCalls.Store(0)
		_, err2a := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: badStock1, ReasonText: reason1,
			OperatorProof: &waitauthority.OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig1},
		})
		if verifyCalls.Load() != 0 {
			t.Fatalf("G8g-2(a) verify_calls=%d want 0", verifyCalls.Load())
		}
		assertWireMatchesGoldenBytes(t, "G8g-2a", err2a.Envelope(), "goldens/G8g2a_refusal_non_canonical_manifest.json")

		// G8g-2(b): canonical 1,992 B manifest with tampered signature -> exact G8g-2b golden, verify_calls == 1!
		verifyCalls.Store(0)
		badSig := append([]byte(nil), sig1...)
		badSig[0] ^= 0xff
		_, err2b := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
			OperatorProof: &waitauthority.OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: badSig},
		})
		if verifyCalls.Load() != 1 {
			t.Fatalf("G8g-2(b) verify_calls=%d want 1", verifyCalls.Load())
		}
		assertWireMatchesGoldenBytes(t, "G8g-2b", err2b.Envelope(), "goldens/G8g2b_refusal_signature_failed.json")

		// G8g-2(c): canonical 2,007 B mutated manifest -> exact G8g-2c golden, verify_calls == 0!
		verifyCalls.Store(0)
		_, err2c := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: canonMut, ReasonText: reason1,
			OperatorProof: &waitauthority.OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig1},
		})
		if verifyCalls.Load() != 0 {
			t.Fatalf("G8g-2(c) verify_calls=%d want 0", verifyCalls.Load())
		}
		assertWireMatchesGoldenBytes(t, "G8g-2c", err2c.Envelope(), "goldens/G8g2c_refusal_supersede_terms_mismatch.json")
		if !store.Snapshot().Equal(snapClean) {
			t.Fatalf("G8g-2 refusals must leave store unchanged")
		}

		// G8g-4: neither-bound effectful manifest rejected PRE-LOOKUP (protected_lookups==0) across open, absent, and spent prestates!
		g8g4Val, _ := waitauthority.StrictParseJSON(manifestG8g4Raw)
		g8g4Canon, _ := waitauthority.CanonicalJSONUTF8(g8g4Val)
		for _, targetDec := range []string{"dec-8e9f0a1b2c3d", "dec-000000000000"} {
			store.ResetProtectedLookups()
			_, err4C := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
				DecisionID: targetDec, Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
				Disposition: "supersede", SuccessorTermsManifestRaw: g8g4Canon, ReasonText: reason1,
				OperatorProof: &waitauthority.OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig1},
			})
			if store.TotalProtectedLookups() != 0 {
				t.Fatalf("G8g-4 Tier (c) target=%s lookups=%d want 0", targetDec, store.TotalProtectedLookups())
			}
			assertWireMatchesGoldenBytes(t, "G8g-4", err4C.Envelope(), "goldens/G8g4_refusal_missing_deadline.json")

			// Tier (b) carrier gets auth-first generic sanitized 403 with 0 lookups!
			store.ResetProtectedLookups()
			_, err4B := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: tierBCarrierIngress(),
				DecisionID: targetDec, Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
				Disposition: "supersede", SuccessorTermsManifestRaw: g8g4Canon, ReasonText: reason1,
				OperatorProof: &waitauthority.OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig1},
			})
			assertGenericSanitized403(t, err4B)
			if store.TotalProtectedLookups() != 0 {
				t.Fatalf("G8g-4 Tier (b) lookups=%d want 0", store.TotalProtectedLookups())
			}
		}

		// Pretty-printed outer JSON envelope wrapping canonical 1,992 B successor_terms_manifest commits cleanly!
		outerPretty := append(append([]byte("{\n  \"successor_terms_manifest\": "), canon1...), []byte("\n}\n")...)
		res1, perr1 := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
			RawOuterJSON: outerPretty, DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
			ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
			Disposition: "supersede", ReasonText: reason1, ReceiptIDHint: "rcpt-aabbccddeeff",
			OperatorProof: &waitauthority.OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig1},
		})
		if perr1 != nil || res1.Successor == nil || res1.Successor.Rev != 2 {
			t.Fatalf("G8g-1 commit with pretty outer envelope failed: res=%+v err=%v", res1, perr1)
		}
		// G8g-4 on NOW-SPENT decision still returns exact byte-identical G8g-4 400 with 0 lookups!
		store.ResetProtectedLookups()
		_, err4Spent := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg1.ChallengeID, ConfirmNonce: chg1.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: g8g4Canon, ReasonText: reason1,
			OperatorProof: &waitauthority.OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig1},
		})
		if store.TotalProtectedLookups() != 0 {
			t.Fatalf("G8g-4 spent prestate lookups=%d want 0", store.TotalProtectedLookups())
		}
		assertWireMatchesGoldenBytes(t, "G8g-4_spent", err4Spent.Envelope(), "goldens/G8g4_refusal_missing_deadline.json")
	})

	// 5. Universe S-B1: real Linux SO_PEERCRED Unix socket + direct keyless B1 + all 7 B1 & dual crossed-pair refusals (G8g-6a..g).
	t.Run("universe_SB1_real_so_peercred_and_G8g6_dual_crossed_pairs", func(t *testing.T) {
		// Exercise real kernel SO_PEERCRED over a short-path private AF_UNIX socket (under Linux 108-byte sun_path cap).
		sockDir, err := os.MkdirTemp("", "qm-b1-*")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "op.sock")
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
			cred, cerr := waitauthority.ReadUnixPeerCred(c)
			if cerr == nil {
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

		// Separate B1-only installation exercising G8g-6a, G8g-6b, G8g-6c, G8g-6d (wrong UID/scope/relayed/tap, 0 lookups) + same-UID 503!
		reason1 := "Rebased target PR onto updated main; re-present with new head SHA."
		b1Good := waitauthority.IngressContext{
			Authenticated: true, PrincipalID: "operator:uid-1000", LookupEntitled: true,
			OperatorDiagnosticEntitled: true, HasRichReadGrant: true,
			IngressMechanism: waitauthority.MechOperatorSocket, SocketScope: waitauthority.ScopeHumanChoice,
			SocketMode: 0o600, HasKernelPeerCred: true, KernelPeerUID: 1000,
		}
		engB1, storeB1, _, clockB1, _ := newQualEngine(t, newB1OnlyCustody(), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, engB1, "dec-8e9f0a1b2c3d", "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
			"sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449", "2026-12-06T12:00:00Z")
		chgB1Only, perr := engB1.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: b1Good, Scope: waitauthority.ScopeHumanChoice,
			ChallengeIDHint: "chg-aabbccddeeff", NonceHint: "nonce-v13-universe-s-b1-socket-01",
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
			ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(B1-only): %v", perr)
		}
		clockB1.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
		snapB1Only := storeB1.Snapshot()

		// G8g-6a: B1 non-canonical 1,998 B manifest
		_, err6a := engB1.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Good, DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
			ChallengeID: chgB1Only.ChallengeID, ConfirmNonce: chgB1Only.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: badStock1, ReasonText: reason1,
		})
		if det := errorDetailsMap(t, err6a); det["channel_mechanism"] != "operator_socket" || det["mismatch_case"] != "non_canonical_manifest_bytes" || det["nonce_spent"] != false {
			t.Fatalf("G8g-6a mismatch: %+v", det)
		}
		// G8g-6b: B1 mutated 2,007 B canonical manifest
		_, err6b := engB1.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Good, DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
			ChallengeID: chgB1Only.ChallengeID, ConfirmNonce: chgB1Only.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: canonMut, ReasonText: reason1,
		})
		if det := errorDetailsMap(t, err6b); det["channel_mechanism"] != "operator_socket" || det["mismatch_case"] != "supersede_terms_mismatch" || det["nonce_spent"] != false {
			t.Fatalf("G8g-6b mismatch: %+v", det)
		}
		// G8g-6c: B1 reason mismatch
		_, err6c := engB1.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Good, DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
			ChallengeID: chgB1Only.ChallengeID, ConfirmNonce: chgB1Only.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: "Altered supersede reason.",
		})
		if det := errorDetailsMap(t, err6c); det["channel_mechanism"] != "operator_socket" || det["mismatch_case"] != "supersede_reason_mismatch" || det["nonce_spent"] != false {
			t.Fatalf("G8g-6c mismatch: %+v", det)
		}
		// G8g-6d: wrong SO_PEERCRED UID / wrong socket scope / relayed B1 / tap -> exact 92a8e0f1..., protected_lookups == 0!
		forgedUID := uint32(1000)
		for _, badIng := range []waitauthority.IngressContext{
			{Authenticated: true, PrincipalID: "worker:2001", LookupEntitled: true, IngressMechanism: waitauthority.MechOperatorSocket, SocketScope: waitauthority.ScopeHumanChoice, SocketMode: 0o600, HasKernelPeerCred: true, KernelPeerUID: 2001, CallerAssertedPeerUID: &forgedUID},
			{Authenticated: true, PrincipalID: "op", LookupEntitled: true, IngressMechanism: waitauthority.MechOperatorSocket, SocketScope: waitauthority.ScopeHumanCommandReport, SocketMode: 0o600, HasKernelPeerCred: true, KernelPeerUID: 1000},
			{Authenticated: true, PrincipalID: "relay", LookupEntitled: true, TransportRelayed: true, IngressMechanism: waitauthority.MechOperatorSocket, SocketScope: waitauthority.ScopeHumanChoice, SocketMode: 0o600, HasKernelPeerCred: true, KernelPeerUID: 1000},
			{Authenticated: true, PrincipalID: "tap", LookupEntitled: true, IngressMechanism: waitauthority.MechTap},
		} {
			storeB1.ResetProtectedLookups()
			_, err6d := engB1.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: badIng, DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
				ChallengeID: chgB1Only.ChallengeID, ConfirmNonce: chgB1Only.Nonce,
				Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
			})
			assertGenericSanitized403(t, err6d)
			if storeB1.TotalProtectedLookups() != 0 {
				t.Fatalf("G8g-6d expected 0 lookups, got %d", storeB1.TotalProtectedLookups())
			}
		}
		if !storeB1.Snapshot().Equal(snapB1Only) {
			t.Fatalf("G8g-6a..d refusals mutated B1 store")
		}

		// Dual-configured A+B1 crossed pairs & rejected-A-no-B1-fallback (G8g-6e, G8g-6f, G8g-6g).
		engDual, storeDual, _, clockDual, _ := newQualEngine(t, newDualAB1Custody(ks), mustParseTime(t, "2026-12-06T10:10:00Z"), defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, engDual, "dec-8e9f0a1b2c3d", "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
			"sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449", "2026-12-06T12:00:00Z")
		chgA, perr := engDual.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"), Scope: waitauthority.ScopeHumanChoice,
			ChallengeIDHint: "chg-66778899aabb", NonceHint: "nonce-dual-mech-a-0001",
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
			ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(dual A): %v", perr)
		}
		chgB1, perr := engDual.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: b1Good, Scope: waitauthority.ScopeHumanChoice,
			ChallengeIDHint: "chg-66778899aabc", NonceHint: "nonce-dual-mech-b1-0001",
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
			ProposedSuccessorTermsManifest: canon1, ReasonText: reason1,
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(dual B1): %v", perr)
		}

		clockDual.Set(mustParseTime(t, "2026-12-06T10:12:00Z"))
		snapDual := storeDual.Snapshot()

		// G8g-6e: Rejected Mechanism A proof MUST NEVER fall back to B1 even with KernelPeerUID==1000!
		ingMechAWithPeer := tierCOpIngress("op-signer-key-1")
		ingMechAWithPeer.HasKernelPeerCred = true
		ingMechAWithPeer.KernelPeerUID = 1000
		_, err6e := engDual.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: ingMechAWithPeer,
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgA.ChallengeID, ConfirmNonce: chgA.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
			OperatorProof: &waitauthority.OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, ed25519.SignatureSize)},
		})
		if err6e == nil || err6e.Details["mismatch_case"] != "rejected_mechanism_a_no_b1_fallback" {
			t.Fatalf("G8g-6e mismatch: %v", err6e)
		}

		// G8g-6f: Mechanism A proof attempting to consume B1 challenge -> channel_mechanism_mismatch!
		_, sigForB1, _, _ := waitauthority.PrepareAndSignSupersede(ks.choicePriv, canon1, reason1, waitauthority.HumanChoiceSigningInput{
			AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
			BeadID:     qualBeadID, BeadIncarnation: 1, ChallengeID: chgB1.ChallengeID,
			ConfirmNonce: chgB1.Nonce, DecisionID: "dec-8e9f0a1b2c3d", ExpiresAt: "2026-12-06T10:15:00Z",
			HistoryLineage: qualInstallID, InstallationID: qualInstallID, IssuedAt: "2026-12-06T10:10:00Z",
			OperatorChannelID: "op-signer-key-1", Rev: 1, TargetRef: "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		})
		_, err6f := engDual.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tierCOpIngress("op-signer-key-1"),
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB1.ChallengeID, ConfirmNonce: chgB1.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
			OperatorProof: &waitauthority.OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sigForB1},
		})
		if err6f == nil || err6f.Details["reason"] != "channel_mechanism_mismatch" || err6f.Details["mismatch_case"] != "mechanism_a_proof_on_b1_challenge" {
			t.Fatalf("G8g-6f mismatch: %v", err6f)
		}

		// G8g-6g: Direct keyless B1 peer attempting to consume Mechanism A challenge -> channel_mechanism_mismatch!
		_, err6g := engDual.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Good,
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgA.ChallengeID, ConfirmNonce: chgA.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
		})
		if err6g == nil || err6g.Details["reason"] != "channel_mechanism_mismatch" || err6g.Details["mismatch_case"] != "b1_socket_peer_on_mechanism_a_challenge" {
			t.Fatalf("G8g-6g mismatch: %v", err6g)
		}
		if !storeDual.Snapshot().Equal(snapDual) {
			t.Fatalf("crossed-pair refusals mutated dual store")
		}

		// Direct keyless B1/B1 commits cleanly on its own B1 challenge!
		resB1, perrB1 := engDual.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Good,
			DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgB1.ChallengeID, ConfirmNonce: chgB1.Nonce,
			Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason1,
		})
		if perrB1 != nil || resB1.Successor == nil || resB1.Successor.Rev != 2 {
			t.Fatalf("direct B1/B1 supersede failed: res=%+v err=%v", resB1, perrB1)
		}
	})

	// 6. cap <= issued_at 6-step precedence matrix (issuance, absent Step 3, frozen mismatch Step 5, valid, corrupt Step 6, expiry).
	t.Run("cap_not_after_issued_at_6_step_precedence", func(t *testing.T) {
		reason5 := "Rebased target PR onto updated main; re-present with tighter absolute use cap."
		tIssue := mustParseTime(t, "2026-12-06T10:11:00Z")
		tCap := mustParseTime(t, "2026-12-06T10:12:00Z")

		// Build a manifest whose absolute_use_until_cap == 10:12:00Z.
		mutCapManifest := bytes.Replace(manifestG8g5Raw, []byte("2026-12-06T12:10:00Z"), []byte("2026-12-06T10:12:00Z"), 1)
		_, canonTight, perr := waitauthority.ParseAndValidateDecisionTermsV1(mutCapManifest)
		if perr != nil {
			t.Fatalf("ParseAndValidateDecisionTermsV1(tight): %v", perr)
		}

		// (i) Issuance at 10:12:00Z (cap <= issuance_now) -> 400 invalid_request, protected_lookups==0, 0 challenges minted!
		engI, storeI, _, _, _ := newQualEngine(t, newB1OnlyCustody(), tCap, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, engI, "dec-a01b2c3d4e5f", "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
			"sha256:24ab00feb7120edc3f32994fa47ec15677edc0e390263818e384af98303601b7", "2026-12-06T12:00:00Z")
		b1Ing := waitauthority.IngressContext{
			Authenticated: true, PrincipalID: "operator:uid-1000", LookupEntitled: true,
			OperatorDiagnosticEntitled: true, HasRichReadGrant: true,
			IngressMechanism: waitauthority.MechOperatorSocket, SocketScope: waitauthority.ScopeHumanChoice,
			SocketMode: 0o600, HasKernelPeerCred: true, KernelPeerUID: 1000,
		}
		snapI := storeI.Snapshot()
		storeI.ResetProtectedLookups()
		_, errIss := engI.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: b1Ing, Scope: waitauthority.ScopeHumanChoice,
			DecisionID: "dec-a01b2c3d4e5f", Rev: 1, Disposition: "supersede",
			ProposedSuccessorTermsManifest: canonTight, ReasonText: reason5,
		})
		if errIss == nil || errIss.Code != waitauthority.CodeInvalidRequest ||
			errIss.Details["reason"] != "absolute_use_until_cap_not_after_issued_at" ||
			storeI.TotalProtectedLookups() != 0 || !storeI.Snapshot().Equal(snapI) {
			t.Fatalf("(i) issuance cap<=issuance_now mismatch: err=%v lookups=%d", errIss, storeI.TotalProtectedLookups())
		}

		// (ii) Storage commit with ABSENT challenge carrying finite cap -> Step 3 404 not_found (Tier c) / 403 (Tier b).
		_, errAbsC := engI.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Ing, DecisionID: "dec-a01b2c3d4e5f", Rev: 1,
			ChallengeID: "chg-000000000001", ConfirmNonce: "nonce-absent-challenge-01", Disposition: "supersede",
			SuccessorTermsManifestRaw: canonTight, ReasonText: reason5,
		})
		if errAbsC == nil || errAbsC.Code != waitauthority.CodeNotFound {
			t.Fatalf("(ii) absent challenge Tier (c) expected 404 not_found, got %v", errAbsC)
		}

		// (iii) Validly issued at 10:11:00Z with cap 12:10:00Z; submitting mismatched manifest carrying cap 10:12:00Z
		//       fails Step 5 frozen-terms 403 not_authorized BEFORE Step 6!
		engP, storeP, _, clockP, _ := newQualEngine(t, newB1OnlyCustody(), tIssue, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, engP, "dec-a01b2c3d4e5f", "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
			"sha256:24ab00feb7120edc3f32994fa47ec15677edc0e390263818e384af98303601b7", "2026-12-06T12:00:00Z")
		chgTight, perr := engP.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: b1Ing, Scope: waitauthority.ScopeHumanChoice,
			ChallengeIDHint: "chg-99aabbccddee", NonceHint: "nonce-tight-step5-0001",
			DecisionID: "dec-a01b2c3d4e5f", Rev: 1, Disposition: "supersede",
			ProposedSuccessorTermsManifest: canon5, ReasonText: reason5,
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(valid 10:11): %v", perr)
		}
		clockP.Set(mustParseTime(t, "2026-12-06T10:11:30Z"))
		snapP := storeP.Snapshot()
		_, errStep5 := engP.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Ing, DecisionID: "dec-a01b2c3d4e5f", Rev: 1,
			ChallengeID: chgTight.ChallengeID, ConfirmNonce: chgTight.Nonce, Disposition: "supersede",
			SuccessorTermsManifestRaw: canonTight, ReasonText: reason5,
		})
		if errStep5 == nil || errStep5.Code != waitauthority.CodeNotAuthorized || !storeP.Snapshot().Equal(snapP) {
			t.Fatalf("(iii) Step 5 frozen-terms mismatch expected 403 not_authorized and unchanged store, got %v", errStep5)
		}

		// (v) Corrupt stored challenge with issued_at >= cap refuses post-lookup at Step 6 (409 invalid_transition, nonce_spent=false)!
		engCor, storeCor, _, clockCor, _ := newQualEngine(t, newB1OnlyCustody(), tIssue, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, engCor, "dec-a01b2c3d4e5f", "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
			"sha256:24ab00feb7120edc3f32994fa47ec15677edc0e390263818e384af98303601b7", "2026-12-06T12:00:00Z")
		chgCor, perr := engCor.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: b1Ing, Scope: waitauthority.ScopeHumanChoice,
			ChallengeIDHint: "chg-99aabbccddf0", NonceHint: "nonce-corrupt-step6-01",
			DecisionID: "dec-a01b2c3d4e5f", Rev: 1, Disposition: "supersede",
			ProposedSuccessorTermsManifest: canonTight, ReasonText: reason5,
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(for corrupt Step 6): %v", perr)
		}
		// Fault-inject stored challenge.IssuedAt == cap (10:12:00Z) to test Step 6 defense-in-depth!
		corSnap := storeCor.Snapshot()
		corSnap.Challenges[chgCor.ChallengeID].IssuedAt = tCap
		storeCor.ReplaceStateForFaultInjection(corSnap)
		clockCor.Set(mustParseTime(t, "2026-12-06T10:11:30Z"))
		_, errStep6 := engCor.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Ing, DecisionID: "dec-a01b2c3d4e5f", Rev: 1,
			ChallengeID: chgCor.ChallengeID, ConfirmNonce: chgCor.Nonce, Disposition: "supersede",
			SuccessorTermsManifestRaw: canonTight, ReasonText: reason5,
		})
		if errStep6 == nil || errStep6.Code != waitauthority.CodeInvalidTransition || errStep6.Details["nonce_spent"] != false {
			t.Fatalf("(v) Step 6 corrupt stored issued_at>=cap expected 409 invalid_transition nonce_spent=false, got %v", errStep6)
		}

		// (iv) Valid issued_at (10:11) < cap (10:12), timely commit at 10:11:30 succeeds cleanly!
		engOK, _, _, clockOK, _ := newQualEngine(t, newB1OnlyCustody(), tIssue, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, engOK, "dec-a01b2c3d4e5f", "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
			"sha256:24ab00feb7120edc3f32994fa47ec15677edc0e390263818e384af98303601b7", "2026-12-06T12:00:00Z")
		chgOK, _ := engOK.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: b1Ing, Scope: waitauthority.ScopeHumanChoice,
			ChallengeIDHint: "chg-99aabbccddf1", NonceHint: "nonce-valid-timely-001",
			DecisionID: "dec-a01b2c3d4e5f", Rev: 1, Disposition: "supersede",
			ProposedSuccessorTermsManifest: canonTight, ReasonText: reason5,
		})
		clockOK.Set(mustParseTime(t, "2026-12-06T10:11:30Z"))
		if _, perrOK := engOK.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Ing, DecisionID: "dec-a01b2c3d4e5f", Rev: 1,
			ChallengeID: chgOK.ChallengeID, ConfirmNonce: chgOK.Nonce, Disposition: "supersede",
			SuccessorTermsManifestRaw: canonTight, ReasonText: reason5,
		}); perrOK != nil {
			t.Fatalf("(iv) valid 10:11:30 commit failed: %v", perrOK)
		}

		// (vi) Expiry after valid issuance:
		//   - commit at exact action_expires_at (10:16:00Z) -> 410 nonce_expired (0 spend)
		//   - commit at exact absolute_use_until_cap (10:12:00Z) -> 410 decision_expired (0 spend)
		//   - timely cap-wins derivation (G8g-5: accepted_at 11:30Z, TTL 3600s -> 12:30Z, cap 12:10Z -> use_until 12:10Z)
		engExp, storeExp, _, clockExp, _ := newQualEngine(t, newB1OnlyCustody(), tIssue, defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, engExp, "dec-a01b2c3d4e5f", "run-a-5d0e6f1a2b3c8d4e9f0a1b2c6d7e8f9a",
			"sha256:24ab00feb7120edc3f32994fa47ec15677edc0e390263818e384af98303601b7", "2026-12-06T12:00:00Z")
		chgExp, _ := engExp.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: b1Ing, Scope: waitauthority.ScopeHumanChoice,
			ChallengeIDHint: "chg-99aabbccddf2", NonceHint: "nonce-vi-expiry-test-01",
			DecisionID: "dec-a01b2c3d4e5f", Rev: 1, Disposition: "supersede",
			ProposedSuccessorTermsManifest: canonTight, ReasonText: reason5,
		})
		// At exact action_expires_at (10:16:00Z): 410 nonce_expired, zero spend.
		clockExp.Set(chgExp.ExpiresAt)
		snapBeforeExp := storeExp.Snapshot()
		if _, errActExp := engExp.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Ing, DecisionID: "dec-a01b2c3d4e5f", Rev: 1,
			ChallengeID: chgExp.ChallengeID, ConfirmNonce: chgExp.Nonce, Disposition: "supersede",
			SuccessorTermsManifestRaw: canonTight, ReasonText: reason5,
		}); errActExp == nil || errActExp.Code != waitauthority.CodeNonceExpired || !storeExp.Snapshot().Equal(snapBeforeExp) {
			t.Fatalf("(vi) action_expires_at expected 410 nonce_expired with 0 spend, got %v", errActExp)
		}
		// At exact absolute_use_until_cap (10:12:00Z < action_expires_at 10:16:00Z): 410 decision_expired, zero spend.
		clockExp.Set(tCap)
		if _, errCapExp := engExp.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: b1Ing, DecisionID: "dec-a01b2c3d4e5f", Rev: 1,
			ChallengeID: chgExp.ChallengeID, ConfirmNonce: chgExp.Nonce, Disposition: "supersede",
			SuccessorTermsManifestRaw: canonTight, ReasonText: reason5,
		}); errCapExp == nil || errCapExp.Code != waitauthority.CodeDecisionExpired || !storeExp.Snapshot().Equal(snapBeforeExp) {
			t.Fatalf("(vi) cap equality 10:12:00Z expected 410 decision_expired with 0 spend, got %v", errCapExp)
		}
		// Timely cap-wins receipt derivation: accepted 11:30Z + 3600s = 12:30Z clamped by cap 12:10Z -> 12:10Z!
		ttl3600 := int64(3600)
		cap1210 := "2026-12-06T12:10:00Z"
		gotUseUntil, perrDer := waitauthority.DeriveEffectUseUntil(mustParseTime(t, "2026-12-06T11:30:00Z"), waitauthority.DeadlinesV1{
			AnswerBy:            strPtr("2026-12-06T12:00:00Z"),
			UseTTLSeconds:       &ttl3600,
			AbsoluteUseUntilCap: &cap1210,
		})
		if perrDer != nil || !gotUseUntil.Equal(mustParseTime(t, cap1210)) {
			t.Fatalf("(vi) timely cap-wins DeriveEffectUseUntil = (%s, %v), want %s", gotUseUntil, perrDer, cap1210)
		}
	})

	// 7. Universe D: shared remote device pre-lookup 403 (G8f-1), 5m equality & 6m expiry (G8f-2),
	//    and exclusive-custody remote device (Universe A) + ordinary agent choice separation.
	t.Run("universe_D_G8f1_shared_device_and_G8f2_5m_6m_expiry", func(t *testing.T) {
		cust := newMechACustody(ks)
		cust.RemoteDevices = map[string]waitauthority.RemoteDeviceConfig{
			"dev-shared-laptop": {
				DeviceID: "dev-shared-laptop", OperatorName: "operator",
				TailnetWhoisMatched: true, FC2SelfHostExcluded: true,
				ExclusiveNonAgentEndpoint: false, AllowedScopes: []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice},
			},
			"dev-exclusive-phone": {
				DeviceID: "dev-exclusive-phone", OperatorName: "operator",
				TailnetWhoisMatched: true, FC2SelfHostExcluded: true,
				ExclusiveNonAgentEndpoint: true, AllowedScopes: []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice},
			},
		}
		eng, store, _, clock, _ := newQualEngine(t, cust, mustParseTime(t, "2026-12-06T10:00:00Z"), defaultQualTaskBead(qualBeadID, waitauthority.BeadStatusOpen))
		publishQualDecision(t, eng, "dec-5c6d7e8f9a0b", "run-a-99999999999999999999999999999999",
			"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T12:00:00Z")

		// G8f-1: shared remote device omitting Mechanism A proof -> pre-lookup 403 shared_device_requires_operator_proof, protected_lookups==0!
		sharedIng := waitauthority.IngressContext{
			Authenticated: true, PrincipalID: "tap:dev-shared-laptop", LookupEntitled: true, OperatorDiagnosticEntitled: true,
			IngressMechanism: waitauthority.MechTap, RemoteDeviceID: "dev-shared-laptop",
			RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
		}
		opt1 := "opt-1"
		snapBefore := store.Snapshot()
		store.ResetProtectedLookups()
		_, errShared := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: sharedIng, DecisionID: "dec-5c6d7e8f9a0b", Rev: 1,
			ChallengeID: "chg-5566778899aa", ConfirmNonce: "nonce-shared-device-01", Disposition: "answer", ChoiceTag: "option", OptionID: &opt1,
		})
		if errShared == nil || errShared.Code != waitauthority.CodeNotAuthorized ||
			errShared.Details["reason"] != "shared_device_requires_operator_proof" ||
			store.TotalProtectedLookups() != 0 || !store.Snapshot().Equal(snapBefore) {
			t.Fatalf("G8f-1 shared device mismatch: err=%v lookups=%d", errShared, store.TotalProtectedLookups())
		}

		// G8f-2: Exclusive device issues challenge at 10:00 (expires 10:05); BOTH 10:05:00Z (equality) AND 10:06:00Z refuse 410 nonce_expired!
		exclIng := waitauthority.IngressContext{
			Authenticated: true, PrincipalID: "tap:dev-exclusive-phone", LookupEntitled: true, OperatorDiagnosticEntitled: true, HasRichReadGrant: true,
			IngressMechanism: waitauthority.MechTap, RemoteDeviceID: "dev-exclusive-phone",
			RemoteTailnetWhoisMatched: true, RemoteFC2SelfHostExcluded: true,
		}
		chgTap, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
			FenceTerm: 1, Ingress: exclIng, Scope: waitauthority.ScopeHumanChoice,
			ChallengeIDHint: "chg-5566778899aa", NonceHint: "nonce-tap-5m-expiry-01",
			DecisionID: "dec-5c6d7e8f9a0b", Rev: 1, Disposition: "answer",
			ChoiceTag: "option", OptionIDOrTextDigest: &opt1, DeviceID: "dev-exclusive-phone",
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(tap exclusive): %v", perr)
		}
		for _, expAt := range []string{"2026-12-06T10:05:00Z", "2026-12-06T10:06:00Z"} {
			clock.Set(mustParseTime(t, expAt))
			_, errExp := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: exclIng, DecisionID: "dec-5c6d7e8f9a0b", Rev: 1,
				ChallengeID: chgTap.ChallengeID, ConfirmNonce: chgTap.Nonce,
				Disposition: "answer", ChoiceTag: "option", OptionID: &opt1,
			})
			if errExp == nil || errExp.Code != waitauthority.CodeNonceExpired || errExp.HTTPStatus() != http.StatusGone ||
				errExp.Details["expired_token"] != "action_confirm_nonce" {
				t.Fatalf("G8f-2 at %s expected 410 nonce_expired action_confirm_nonce, got %v", expAt, errExp)
			}
		}

		// Exclusive device commits cleanly at 10:04:59Z with level:"device", via:"tap"!
		clock.Set(mustParseTime(t, "2026-12-06T10:04:59Z"))
		resTap, perrTap := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: exclIng, DecisionID: "dec-5c6d7e8f9a0b", Rev: 1,
			ChallengeID: chgTap.ChallengeID, ConfirmNonce: chgTap.Nonce,
			Disposition: "answer", ChoiceTag: "option", OptionID: &opt1,
		})
		if perrTap != nil || resTap.Receipt == nil ||
			resTap.Receipt.Chooser.Attestation.Level != waitauthority.AttestDevice ||
			resTap.Receipt.Chooser.Attestation.Via != waitauthority.ViaTap {
			t.Fatalf("exclusive tap commit mismatch: res=%+v err=%v", resTap, perrTap)
		}
		_ = time.UTC
	})
}
