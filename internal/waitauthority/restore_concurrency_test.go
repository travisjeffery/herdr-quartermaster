package waitauthority

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestG0_NestedAdmission_Idempotency_Revocation_And_G4a_DelegatedClose(t *testing.T) {
	ctx := context.Background()
	eng, _, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))

	// G0a: First submission -> nested {"v":1,"kind":"admission","op":"run.submit","authority_grade":"authoritative_v2","admission":{...,"deduped":false}}
	req := SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		IdempotencyKey: "k-submit-01", RunKind: "verb", Verb: "MERGE",
		BeadID: testBeadID, HeadSHA: testHeadSHA,
		RunIDHint: "run-a-bff148359f1d7e06e14a1fbc8b216ac5",
	}
	adm1, perr := eng.SubmitRun(ctx, req)
	if perr != nil {
		t.Fatalf("SubmitRun(G0a): %v", perr)
	}
	raw1, err := MarshalWirePretty(adm1)
	if err != nil {
		t.Fatalf("MarshalWirePretty(G0a): %v", err)
	}
	var m1 map[string]any
	if err := json.Unmarshal(raw1, &m1); err != nil {
		t.Fatalf("unmarshal G0a: %v", err)
	}
	if m1["kind"] != "admission" || m1["op"] != "run.submit" || m1["authority_grade"] != "authoritative_v2" {
		t.Fatalf("G0a top-level fields mismatch: %v", m1)
	}
	if _, flat := m1["run_id"]; flat {
		t.Fatalf("G0a must nest run_id under admission, never flat at top level")
	}
	body1 := m1["admission"].(map[string]any)
	if body1["run_id"] != "run-a-bff148359f1d7e06e14a1fbc8b216ac5" || body1["deduped"] != false {
		t.Fatalf("G0a nested body mismatch: %v", body1)
	}

	// G0b: Exact-key replay -> same run_id & accepted_at, deduped: true!
	adm2, perr := eng.SubmitRun(ctx, req)
	if perr != nil {
		t.Fatalf("SubmitRun(G0b replay): %v", perr)
	}
	if adm2.Admission.RunID != adm1.Admission.RunID || adm2.Admission.AcceptedAt != adm1.Admission.AcceptedAt || !adm2.Admission.Deduped {
		t.Fatalf("G0b replay mismatch: %+v vs %+v", adm2.Admission, adm1.Admission)
	}

	// Same key with conflicting payload -> 409 key_conflict!
	reqConflict := req
	reqConflict.HeadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	_, perrConf := eng.SubmitRun(ctx, reqConflict)
	if perrConf == nil || perrConf.Code != CodeKeyConflict || perrConf.HTTPStatus() != http.StatusConflict {
		t.Fatalf("expected 409 key_conflict, got %v", perrConf)
	}

	// Replay after principal revocation -> 403 not_authorized!
	reqRevoked := req
	reqRevoked.PrincipalRevoked = true
	_, perrRev := eng.SubmitRun(ctx, reqRevoked)
	assertGenericSanitized403(t, perrRev)

	// Depth-1 child run enforces parent_run_id == root_run_id != run_id.
	childAdm, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		IdempotencyKey: "k-child-01", RunKind: "verb", Verb: "DISPATCH",
		BeadID: testBeadID, ParentRunID: adm1.Admission.RunID,
	})
	if perr != nil {
		t.Fatalf("SubmitRun child: %v", perr)
	}
	childTarget := eng.Store().Snapshot().Targets[childAdm.Admission.RunID]
	if childTarget.Depth != 1 || childTarget.ParentRunID != adm1.Admission.RunID || childTarget.RootRunID != adm1.Admission.RunID {
		t.Fatalf("depth-1 lineage mismatch: %+v", childTarget)
	}

	// G4a: Delegated CLOSE unconditionally refused fail-closed with 503 unsupported_authority!
	_, perrClose := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		IdempotencyKey: "k-close-01", RunKind: "verb", Verb: "CLOSE", BeadID: testBeadID,
	})
	if perrClose == nil || perrClose.Code != CodeUnsupportedAuthority || perrClose.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("G4a delegated CLOSE: expected 503 unsupported_authority, got %v", perrClose)
	}
	detClose := errorDetailsMap(t, perrClose)
	if detClose["verb"] != "CLOSE" || detClose["reason"] != "delegated_close_disabled" ||
		detClose["exempt_admissions"].(float64) != 0 || detClose["close_admissions"].(float64) != 0 {
		t.Fatalf("G4a details mismatch: %v", detClose)
	}

	// Permanent 400 on ANSWER verb and arbitrary argv.
	_, perrAns := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		IdempotencyKey: "k-ans-01", RunKind: "verb", Verb: "ANSWER", BeadID: testBeadID,
	})
	if perrAns == nil || perrAns.Code != CodeInvalidRequest {
		t.Fatalf("ANSWER verb: expected 400 invalid_request, got %v", perrAns)
	}
	_, perrArgv := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		IdempotencyKey: "k-argv-01", RunKind: "verb", Verb: "DISPATCH", BeadID: testBeadID,
		Argv: []string{"rm", "-rf", "/"},
	})
	if perrArgv == nil || perrArgv.Code != CodeInvalidRequest {
		t.Fatalf("arbitrary argv: expected 400 invalid_request, got %v", perrArgv)
	}
}

func TestConcurrentRaceOnOneOpenDecisionQ(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	eng, store, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))

	exp := mustParseTime(t, "2026-12-06T11:00:00Z")
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-1234567890ab", Rev: 1, BeadID: testBeadID,
		TargetRef:  "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 3,
	}); perr != nil {
		t.Fatalf("PublishDecision race: %v", perr)
	}

	// Launch 12 goroutines racing on the exact same OPEN decision Q:
	// 11 agents calling CommitAgentChoice + 1 operator calling CommitHumanChoice.
	chg, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-1234567890ab", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	if perr != nil {
		t.Fatalf("IssueChallenge race: %v", perr)
	}
	pre, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg.ChallengeID, ChoiceTag: "option",
		ConfirmNonce: chg.Nonce, DecisionID: "dec-1234567890ab", Disposition: "answer",
		ExpiresAt:      chg.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		HistoryLineage: testInstallID, InstallationID: testInstallID,
		IssuedAt:          chg.IssuedAt.UTC().Format("2006-01-02T15:04:05Z"),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
	}).ValidateAndBuildPreimage()
	sig := ed25519.Sign(ks.choicePriv, pre)

	var (
		wg      sync.WaitGroup
		winners atomic.Int32
		losers  atomic.Int32
	)
	start := make(chan struct{})
	for i := 0; i < 11; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := eng.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
				FenceTerm: 1, Ingress: tierCOperatorIngress(""),
				AgentName: "worker-racer", DecisionID: "dec-1234567890ab", Rev: 1,
				OptionID: "opt-1", StatedClass: 3, AutonomyLevel: 5,
			})
			if err == nil {
				winners.Add(1)
			} else {
				losers.Add(1)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		_, err := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
			DecisionID: "dec-1234567890ab", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
			Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
			OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: sig},
		})
		if err == nil {
			winners.Add(1)
		} else {
			losers.Add(1)
		}
	}()
	close(start)
	wg.Wait()

	if winners.Load() != 1 || losers.Load() != 11 {
		t.Fatalf("expected exactly 1 winner and 11 losers, got winners=%d losers=%d", winners.Load(), losers.Load())
	}
	snap := store.Snapshot()
	if len(snap.Receipts) != 1 || snap.Decisions[DecisionKey("dec-1234567890ab", 1)].State != DecisionAnswered {
		t.Fatalf("expected exactly 1 receipt and answered decision, got receipts=%d state=%s", len(snap.Receipts), snap.Decisions[DecisionKey("dec-1234567890ab", 1)].State)
	}
}

func TestH1_DerivedExecutionFencing_Drift_Reopen_RunAfterConsent_And_InDoubt(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	eng, store, _, clock, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))

	targetID := "run-a-bff148359f1d7e06e14a1fbc8b216ac5"
	publishOpenDecisionAndTarget(t, eng, "dec-3e4f5a6b7c8d", targetID,
		"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T11:00:00Z")

	// Commit answer -> receipt with use_until = 11:00:00Z.
	chg, _ := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	pre, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg.ChallengeID, ChoiceTag: "option",
		ConfirmNonce: chg.Nonce, DecisionID: "dec-3e4f5a6b7c8d", Disposition: "answer",
		ExpiresAt:      chg.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		HistoryLineage: testInstallID, InstallationID: testInstallID,
		IssuedAt:          chg.IssuedAt.UTC().Format("2006-01-02T15:04:05Z"),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ans, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"), ReceiptIDHint: "rcpt-88aa77bb66cc",
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, pre)},
	})
	if perr != nil {
		t.Fatalf("commit answer: %v", perr)
	}

	// Unfenceable external sink refused fail-closed (503 unsupported_authority).
	clock.Set(mustParseTime(t, "2026-12-06T10:55:00Z"))
	_, perrUnfence := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-unfence", ReceiptID: ans.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: false,
	})
	if perrUnfence == nil || perrUnfence.Code != CodeUnsupportedAuthority {
		t.Fatalf("unfenceable sink: expected 503 unsupported_authority, got %v", perrUnfence)
	}

	// History A: 10:56:00Z < 11:00:00Z admits slot-1 with non-reusable child_instance_id.
	clock.Set(mustParseTime(t, "2026-12-06T10:56:00Z"))
	slot1, perr := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-1", ChildInstanceID: "child-unique-01", ReceiptID: ans.Receipt.ReceiptID,
		Attempt: 1, Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	})
	if perr != nil || slot1.State != EffectAdmitted {
		t.Fatalf("History A admit at 10:56Z failed: %v", perr)
	}
	// Non-reusable child_instance_id reused on a second slot -> 409 already_admitted!
	_, perrReuse := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-reuse", ChildInstanceID: "child-unique-01", ReceiptID: ans.Receipt.ReceiptID,
		Attempt: 1, Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	})
	if perrReuse == nil || perrReuse.Code != CodeAlreadyAdmitted {
		t.Fatalf("reused child_instance_id: expected 409 already_admitted, got %v", perrReuse)
	}

	// IN_DOUBT (EffectIndeterminate) refuses blind retry (409 effect_indeterminate), reconciled via correlated probe!
	if _, perr := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-1", Outcome: EffectIndeterminate,
	}); perr != nil {
		t.Fatalf("mark slot-1 IN_DOUBT: %v", perr)
	}
	_, perrBlind := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-1", ReceiptID: ans.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	})
	if perrBlind == nil || perrBlind.Code != CodeEffectIndeterminate {
		t.Fatalf("blind retry on IN_DOUBT: expected 409 effect_indeterminate, got %v", perrBlind)
	}
	if _, perr := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-1",
		Outcome: EffectSucceeded, ProbeProvedApplied: true, Evidence: strPtr("merge-sha-ok"),
	}); perr != nil {
		t.Fatalf("correlated probe reconcile succeeded: %v", perr)
	}

	// History B: separate unused slot at exact 11:00:00Z equality refuses 410 decision_expired!
	clock.Set(mustParseTime(t, "2026-12-06T11:00:00Z"))
	_, perrEq := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-2", ReceiptID: ans.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	})
	if perrEq == nil || perrEq.Code != CodeDecisionExpired {
		t.Fatalf("History B exact 11:00:00Z equality: expected 410 decision_expired, got %v", perrEq)
	}

	// H -> H2 -> H head drift: permanent invalidation even if head returns to H!
	engDrift, _, _, clockDrift, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, engDrift, "dec-3e4f5a6b7c8d", targetID,
		"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T11:00:00Z")
	chgD, _ := engDrift.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	preD, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chgD.ChallengeID, ChoiceTag: "option",
		ConfirmNonce: chgD.Nonce, DecisionID: "dec-3e4f5a6b7c8d", Disposition: "answer",
		ExpiresAt:      chgD.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		HistoryLineage: testInstallID, InstallationID: testInstallID,
		IssuedAt:          chgD.IssuedAt.UTC().Format("2006-01-02T15:04:05Z"),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ansD, _ := engDrift.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, ChallengeID: chgD.ChallengeID, ConfirmNonce: chgD.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preD)},
	})
	// Drift H -> H2, then try admitting back at H -> MUST still refuse!
	clockDrift.Set(mustParseTime(t, "2026-12-06T10:05:00Z"))
	if _, perr := engDrift.ObserveTargetHead(ctx, 1, tierCOperatorIngress(""), targetID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"); perr != nil {
		t.Fatalf("ObserveTargetHead(H2): %v", perr)
	}
	if _, perrBack := engDrift.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-1", ReceiptID: ansD.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perrBack == nil || perrBack.Code != CodeInvalidTransition {
		t.Fatalf("H->H2->H drift must permanently block admission even back at H, got %v", perrBack)
	}

	// A -> B -> A reopen produces 3 monotone incarnations (1 -> 2 -> 3) and invalidates prior receipts!
	b2, perr := eng.ReopenBead(ctx, ReopenBeadRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), BeadID: testBeadID, NewStatus: BeadStatusOpen, Reason: "reopen 1"})
	if perr != nil || b2.Incarnation != 2 {
		t.Fatalf("first reopen: got %+v err=%v", b2, perr)
	}
	b3, perr := eng.ReopenBead(ctx, ReopenBeadRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), BeadID: testBeadID, NewStatus: BeadStatusOpen, Reason: "reopen 2"})
	if perr != nil || b3.Incarnation != 3 {
		t.Fatalf("second reopen: got %+v err=%v", b3, perr)
	}
	_ = store

	// RUN:-after-consent suppresses outstanding planned slot X without revoking R, and resolving RAN: NEVER springs X back!
	engRun, storeRun, witnessRun, clockRun, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, engRun, "dec-3e4f5a6b7c8d", targetID,
		"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T11:00:00Z")
	chgR, _ := engRun.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	preR, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chgR.ChallengeID, ChoiceTag: "option",
		ConfirmNonce: chgR.Nonce, DecisionID: "dec-3e4f5a6b7c8d", Disposition: "answer",
		ExpiresAt:      chgR.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		HistoryLineage: testInstallID, InstallationID: testInstallID,
		IssuedAt:          chgR.IssuedAt.UTC().Format("2006-01-02T15:04:05Z"),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ansR, _ := engRun.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, ChallengeID: chgR.ChallengeID, ConfirmNonce: chgR.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preR)},
	})
	// Seed a planned slot into store + fresh witness synced cleanly before RUN:-after-consent.
	snapPlanned := storeRun.Snapshot()
	snapPlanned.EffectSlots[EffectSlotKey(targetID, "slot-planned-1")] = &EffectSlotRecord{
		SlotID: "slot-planned-1", TargetID: targetID, BeadID: testBeadID, BeadIncarnation: 1,
		Attempt: 1, ReceiptID: ansR.Receipt.ReceiptID, State: EffectPlanned, UseUntil: *ansR.Receipt.UseUntil,
	}
	storeRun2 := NewMemoryStore(snapPlanned)
	witnessRun2, _ := NewInMemoryWitness(snapPlanned)
	engRun2, _ := NewEngine(EngineConfig{Custody: newMechanismACustody(ks)}, storeRun2, witnessRun2, clockRun)
	_ = witnessRun

	cmdDig := "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc"
	if _, perr := engRun2.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-223344556677",
		BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDig,
	}); perr != nil {
		t.Fatalf("RegisterObligation after consent: %v", perr)
	}
	// Receipt R stays intact, while slot-planned-1 is permanently suppressed!
	snapSup := storeRun2.Snapshot()
	if _, ok := snapSup.Receipts[ansR.Receipt.ReceiptID]; !ok {
		t.Fatalf("RUN:-after-consent must NOT revoke receipt R")
	}
	if !snapSup.EffectSlots[EffectSlotKey(targetID, "slot-planned-1")].Invalidated {
		t.Fatalf("RUN:-after-consent must suppress planned slot X")
	}
	// Resolving obl-223344556677 via signed RAN: NEVER springs slot-planned-1 back!
	repAt := mustParseTime(t, "2026-12-06T10:01:00Z")
	outDig := "sha256:a33359a633cec87ca63ae8fd0c8e9e9a3485303ab1d11f76c46a1f2ff0388cc7"
	chgCmd, _ := engRun2.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"), Scope: ScopeHumanCommandReport,
		ObligationID: "obl-223344556677", ObligationVersion: 1, CommandDisposition: "resolved",
		ReportedOutcomeDigest: outDig, HumanReportedAt: &repAt,
	})
	preCmd, _ := (HumanCommandReportSigningInput{
		BeadID: testBeadID, BeadIncarnation: 1, ChallengeID: chgCmd.ChallengeID, CommandDigest: cmdDig,
		ConfirmNonce: chgCmd.Nonce, Disposition: "resolved",
		ExpiresAt:      chgCmd.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		HistoryLineage: testInstallID, HumanReportedAt: "2026-12-06T10:01:00Z",
		InstallationID: testInstallID, IssuedAt: chgCmd.IssuedAt.UTC().Format("2006-01-02T15:04:05Z"),
		ObligationID: "obl-223344556677", ObligationVersion: 1, OperatorChannelID: "op-cmd-signer-key-1",
		ReportedOutcomeDigest: outDig,
	}).ValidateAndBuildPreimage()
	clockRun.Set(mustParseTime(t, "2026-12-06T10:02:00Z"))
	if _, perr := engRun2.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"),
		ObligationID: "obl-223344556677", ObligationVersion: 1, ChallengeID: chgCmd.ChallengeID,
		ConfirmNonce: chgCmd.Nonce, Disposition: "resolved", ReportedOutcomeDigest: outDig, HumanReportedAt: repAt,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-cmd-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.cmdPriv, preCmd)},
	}); perr != nil {
		t.Fatalf("resolve RAN: %v", perr)
	}
	if _, perrSpring := engRun2.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-planned-1", ReceiptID: ansR.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perrSpring == nil || perrSpring.Code != CodeInvalidTransition {
		t.Fatalf("invalidated slot X must NEVER spring back after RAN:, got %v", perrSpring)
	}
}

func TestH2_S1_CertifiedRestore_And_S2_UnprovenBarriers_G2(t *testing.T) {
	ctx := context.Background()
	eng, store, witness, clock, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))

	// Commit 1 (snapshot point).
	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-1",
		RunKind: "verb", Verb: "MERGE", BeadID: testBeadID,
		RunIDHint: "run-a-bff148359f1d7e06e14a1fbc8b216ac5",
	}); perr != nil {
		t.Fatalf("commit 1: %v", perr)
	}
	snap1 := store.Snapshot()

	// Commits 2 & 3 after snapshot point.
	clock.Set(mustParseTime(t, "2026-12-06T10:01:00Z"))
	_, _ = eng.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-2", RunKind: "goal", BeadID: testBeadID})
	clock.Set(mustParseTime(t, "2026-12-06T10:02:00Z"))
	_, _ = eng.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-3", RunKind: "goal", BeadID: testBeadID})
	snap3 := store.Snapshot()
	if snap3.Meta.CommitPos != 3 {
		t.Fatalf("expected commit_pos=3, got %d", snap3.Meta.CommitPos)
	}

	// --- H2/S1: Restore snapshot 1 -> STOPPED -> VerifyRestoreContinuity replays redo to F=3 -> Release with fenceTerm=2 ---
	store.ReplaceStateForFaultInjection(snap1)
	if err := eng.EnterStoppedBarrier(ctx, UncertaintyHistoryUnproven, "restore_detected"); err != nil {
		t.Fatalf("EnterStoppedBarrier: %v", err)
	}
	// While STOPPED, mutations refuse with G2 503 unavailable!
	_, perrStopped := eng.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-stopped", RunKind: "goal", BeadID: testBeadID})
	if perrStopped == nil || perrStopped.Code != CodeUnavailable || perrStopped.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("STOPPED barrier: expected G2 503 unavailable, got %v", perrStopped)
	}
	detG2 := errorDetailsMap(t, perrStopped)
	if detG2["barrier_state"] != "stopped" || detG2["authoritative_negative_allowed"] != false || detG2["new_receipts_allowed"] != false {
		t.Fatalf("G2 Block 1 details mismatch: %v", detG2)
	}
	// G2 Block 2: ObserveInStoppedBarrier returns non-authoritative history-only observation!
	obs, perrObs := eng.ObserveInStoppedBarrier(ctx, "run-a-bff148359f1d7e06e14a1fbc8b216ac5", "cur1.testcursor123")
	if perrObs != nil || obs.AsOf.Authoritative || obs.AsOf.Quality != QualityUnproven || obs.AsOf.Uncertainty == nil || obs.AsOf.Uncertainty.AuthoritativeNegativeAllowed {
		t.Fatalf("G2 Block 2 stopped observation mismatch: %+v err=%v", obs, perrObs)
	}

	// VerifyRestoreContinuity replays commits 2 & 3, proves F=3, and stays STOPPED until explicit ReleaseFromStopped!
	frontier, perrVerify := eng.VerifyRestoreContinuity(ctx)
	if perrVerify != nil || frontier.FrontierPos != 3 {
		t.Fatalf("H2/S1 VerifyRestoreContinuity failed: frontier=%+v err=%v", frontier, perrVerify)
	}
	if store.Snapshot().Meta.Barrier != BarrierStopped || store.Snapshot().Meta.CommitPos != 3 {
		t.Fatalf("H2/S1 must advance store to pos 3 while staying STOPPED until release")
	}
	// Release with same/lower fence term (1) refused; strictly higher fenceTerm=2 succeeds!
	if perrBadRel := eng.ReleaseFromStopped(ctx, ReleaseRequest{
		NewFenceTerm: 1, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
	}); perrBadRel == nil {
		t.Fatalf("ReleaseFromStopped must refuse non-increasing fence term")
	}
	if perrRel := eng.ReleaseFromStopped(ctx, ReleaseRequest{
		NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
	}); perrRel != nil {
		t.Fatalf("H2/S1 ReleaseFromStopped(term=2) failed: %v", perrRel)
	}
	// Stale old fenceTerm=1 writer fails closed; new fenceTerm=2 writer commits!
	if _, perrStale := eng.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-stale", RunKind: "goal", BeadID: testBeadID}); perrStale == nil {
		t.Fatalf("stale fenceTerm=1 writer must fail closed after release at term=2")
	}
	if _, perrFresh := eng.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 2, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-fresh", RunKind: "goal", BeadID: testBeadID}); perrFresh != nil {
		t.Fatalf("new fenceTerm=2 writer failed: %v", perrFresh)
	}

	// --- H2/S2: Unproven restore barriers (missing redo, stale witness, wrong epoch, concurrent old writer, witness quorum loss, unbounded clock) ---
	omitPos := uint64(1)
	stalePos := uint64(1)
	wrongEpoch := uint64(99)
	s2Faults := []struct {
		name  string
		fault WitnessFaults
	}{
		{"digest_only_missing_redo", WitnessFaults{OmitRedoAfterPos: &omitPos}},
		{"stale_witness_read", WitnessFaults{ReturnStaleFrontierPos: &stalePos}},
		{"wrong_epoch", WitnessFaults{OverrideEpoch: &wrongEpoch}},
		{"concurrent_old_writer", WitnessFaults{ConcurrentOldWriterPresent: true}},
		{"corrupt_root", WitnessFaults{CorruptFrontierRoot: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}},
	}
	for _, tc := range s2Faults {
		t.Run(tc.name, func(t *testing.T) {
			store.ReplaceStateForFaultInjection(snap1)
			_ = eng.EnterStoppedBarrier(ctx, UncertaintyHistoryUnproven, tc.name)
			witness.SetFaults(tc.fault)
			_, perr := eng.VerifyRestoreContinuity(ctx)
			witness.SetFaults(WitnessFaults{})
			if perr == nil || perr.Code != CodeUnavailable {
				t.Fatalf("H2/S2 %s: expected 503 unavailable, got %v", tc.name, perr)
			}
			// Release MUST remain refused when ContinuityProved == false!
			if perrRel := eng.ReleaseFromStopped(ctx, ReleaseRequest{
				NewFenceTerm: 9, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
			}); perrRel == nil {
				t.Fatalf("H2/S2 %s: ReleaseFromStopped must stay refused without proved continuity", tc.name)
			}
		})
	}

	// DB ahead of attested frontier F (never promote DB ahead of witness!).
	t.Run("db_ahead_of_attested_frontier", func(t *testing.T) {
		aheadSnap := store.Snapshot()
		aheadSnap.Meta.CommitPos = 99
		store.ReplaceStateForFaultInjection(aheadSnap)
		_ = eng.EnterStoppedBarrier(ctx, UncertaintyHistoryUnproven, "db_ahead")
		if _, perr := eng.VerifyRestoreContinuity(ctx); perr == nil || perr.Code != CodeUnavailable {
			t.Fatalf("H2/S2 db_ahead_of_attested_frontier: expected 503 unavailable, got %v", perr)
		}
	})

	// Witness quorum loss during live commit rolls back storage tx and immediately flips barrier to STOPPED!
	engQ, storeQ, witnessQ, clockQ, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	witnessQ.SetFaults(WitnessFaults{LoseQuorum: true})
	_, perrQ := engQ.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-quorum", RunKind: "goal", BeadID: testBeadID})
	if perrQ == nil || perrQ.Code != CodeUnavailable {
		t.Fatalf("witness quorum loss: expected 503 unavailable, got %v", perrQ)
	}
	if storeQ.Snapshot().Meta.Barrier != BarrierStopped || len(storeQ.Snapshot().Targets) != 0 {
		t.Fatalf("witness quorum loss must roll back write and flip barrier to STOPPED")
	}

	// Unbounded clock refuses fail-closed!
	clockQ.SetBounded(false)
	if _, perrClk := engQ.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-clk", RunKind: "goal", BeadID: testBeadID}); perrClk == nil || perrClk.Code != CodeUnavailable {
		t.Fatalf("unbounded clock: expected 503 unavailable, got %v", perrClk)
	}
}

func TestH3_ObjectSpecificCancellation_And_G3_AlreadyAdmittedAndPendingObligation(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	eng, store, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))

	targetID := "run-a-bff148359f1d7e06e14a1fbc8b216ac5"
	publishOpenDecisionAndTarget(t, eng, "dec-3e4f5a6b7c8d", targetID,
		"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T11:00:00Z")

	// Register pending RUN: obligation obl-112233445566 -> G3 Block 2: confirming dec@1 refuses 409 pending_obligation, receipt_count: 0!
	cmdDig := "sha256:9c2cc81191636f2afec2437dd42665ae60dd51ca1a167c88163cdf608ef9bd1c"
	if _, perr := eng.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-112233445566",
		BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDig,
	}); perr != nil {
		t.Fatalf("RegisterObligation G3: %v", perr)
	}
	chg, _ := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	_, perrPend := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	})
	if perrPend == nil || perrPend.Code != CodePendingObligation || perrPend.HTTPStatus() != http.StatusConflict {
		t.Fatalf("G3 Block 2: expected 409 pending_obligation, got %v", perrPend)
	}
	detPend := errorDetailsMap(t, perrPend)
	if detPend["decision_id"] != "dec-3e4f5a6b7c8d" || detPend["receipt_count"].(float64) != 0 || detPend["effect_admissions"].(float64) != 0 {
		t.Fatalf("G3 Block 2 details mismatch: %v", detPend)
	}

	// Cancel target T preserves pending RUN: obl-112233445566 intact!
	if _, perr := eng.CancelObject(ctx, CancelObjectRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetKind: ObjectRun,
		TargetID: targetID, BeadID: testBeadID, IdempotencyKey: "k-cancel-run-1", Reason: "cancel run",
	}); perr != nil {
		t.Fatalf("CancelObject(T): %v", perr)
	}
	if store.Snapshot().Obligations["obl-112233445566"].State != ObligationPending {
		t.Fatalf("H3: cancelling target T must preserve pending RUN: obligation intact")
	}

	// G3 Block 1: Post-admission cancel of admitted slot X refuses 409 already_admitted, keeping receipt & pending RUN: intact!
	eng2, store2, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, eng2, "dec-3e4f5a6b7c8d", targetID,
		"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T11:00:00Z")
	chg2, _ := eng2.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	pre2, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg2.ChallengeID, ChoiceTag: "option",
		ConfirmNonce: chg2.Nonce, DecisionID: "dec-3e4f5a6b7c8d", Disposition: "answer",
		ExpiresAt:      chg2.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		HistoryLineage: testInstallID, InstallationID: testInstallID,
		IssuedAt:          chg2.IssuedAt.UTC().Format("2006-01-02T15:04:05Z"),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ans2, _ := eng2.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, ChallengeID: chg2.ChallengeID, ConfirmNonce: chg2.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"), ReceiptIDHint: "rcpt-88aa77bb66cc",
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, pre2)},
	})
	if _, perr := eng2.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-1", ReceiptID: ans2.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perr != nil {
		t.Fatalf("admit slot-1 for G3: %v", perr)
	}
	_, _ = eng2.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-223344556677",
		BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDig,
	})
	_, perrCancelX := eng2.CancelObject(ctx, CancelObjectRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetKind: ObjectEffectSlot,
		TargetID: targetID, SlotID: "slot-1", BeadID: testBeadID, IdempotencyKey: "k-cancel-slot-1", Reason: "late cancel",
	})
	if perrCancelX == nil || perrCancelX.Code != CodeAlreadyAdmitted || perrCancelX.HTTPStatus() != http.StatusConflict {
		t.Fatalf("G3 Block 1: expected 409 already_admitted, got %v", perrCancelX)
	}
	detG3 := errorDetailsMap(t, perrCancelX)
	if detG3["slot_id"] != "slot-1" || detG3["state"] != "admitted" || detG3["receipt_id"] != "rcpt-88aa77bb66cc" {
		t.Fatalf("G3 Block 1 details mismatch: %v", detG3)
	}
	if store2.Snapshot().Obligations["obl-223344556677"].State != ObligationPending {
		t.Fatalf("G3 Block 1 must preserve pending RUN: obligation intact")
	}
}

func TestCommitAgentChoiceStaleIncarnationHoldOptionClassAndUseUntil(t *testing.T) {
	ctx := context.Background()

	// Build a dial_or_operator non-human-only decision_terms_v1 manifest with options opt-1 (class 5, 3600s TTL) & opt-2 (class 2).
	agentManifest := strings.Replace(manifestG8g1Pretty, `"channel_scope": "operator_only"`, `"channel_scope": "dial_or_operator"`, 1)
	agentManifest = strings.Replace(agentManifest, `"human_only": true`, `"human_only": false`, 1)
	agentManifest = strings.Replace(agentManifest, `"autonomy_level_ceiling": 5`, `"autonomy_level_ceiling": 4`, 1)
	m, canon, perr := ParseAndValidateDecisionTermsV1([]byte(agentManifest))
	if perr != nil {
		t.Fatalf("parse agent manifest: %v", perr)
	}

	eng, store, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T10:30:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	exp := mustParseTime(t, "2026-12-06T12:00:00Z")
	capT := mustParseTime(t, "2026-12-06T13:00:00Z")
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID,
		TargetRef:           "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		CanonicalTermsBytes: canon, Terms: m,
		ExpiresAt: &exp, UseTTLSeconds: i64Ptr(3600), AbsoluteUseUntilCap: &capT,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 2,
	}); perr != nil {
		t.Fatalf("PublishDecision agent: %v", perr)
	}

	// 1. Fabricated option_id not in dec.Terms.Options refused (400 invalid_option).
	if _, perr := eng.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, OptionID: "opt-fabricated", StatedClass: 2, AutonomyLevel: 5,
	}); perr == nil || perr.Code != CodeInvalidOption {
		t.Fatalf("fabricated option_id: expected 400 invalid_option, got %v", perr)
	}

	// 2. Option opt-1 has action_class=5 > policy.autonomy_level_ceiling=4 -> 403 above_level!
	if _, perr := eng.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, OptionID: "opt-1", StatedClass: 2, AutonomyLevel: 5,
	}); perr == nil || perr.Code != CodeAboveLevel {
		t.Fatalf("above policy ceiling option: expected 403 above_level, got %v", perr)
	}

	// 3. Active hold on bead refuses CommitAgentChoice (409 invalid_transition).
	snapHeld := store.Snapshot()
	snapHeld.Beads[testBeadID].Holds = []HoldRecord{{Kind: "manual", Reason: "hold active", CreatedAt: mustParseTime(t, "2026-12-06T10:30:00Z")}}
	storeHeld := NewMemoryStore(snapHeld)
	witHeld, _ := NewInMemoryWitness(snapHeld)
	engHeld, _ := NewEngine(EngineConfig{}, storeHeld, witHeld, NewFixedClock(mustParseTime(t, "2026-12-06T10:30:00Z")))
	if _, perr := engHeld.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, OptionID: "opt-2", StatedClass: 2, AutonomyLevel: 5,
	}); perr == nil || perr.Code != CodeInvalidTransition {
		t.Fatalf("held bead agent choice: expected 409 invalid_transition, got %v", perr)
	}

	// 4. ReopenBead terminalizes the prior OPEN decision (409 decision_not_open) and
	// stale bead incarnation on an OPEN decision refuses CommitAgentChoice (409 decision_revised).
	engStale, storeStale, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T10:30:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	_, _ = engStale.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID,
		TargetRef:           "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		CanonicalTermsBytes: canon, Terms: m, ExpiresAt: &exp, UseTTLSeconds: i64Ptr(3600), AbsoluteUseUntilCap: &capT,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 2,
	})
	if _, perr := engStale.ReopenBead(ctx, ReopenBeadRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), BeadID: testBeadID, NewStatus: BeadStatusOpen, Reason: "reopen"}); perr != nil {
		t.Fatalf("ReopenBead: %v", perr)
	}
	if _, perr := engStale.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, OptionID: "opt-2", StatedClass: 2, AutonomyLevel: 5,
	}); perr == nil || perr.Code != CodeDecisionNotOpen {
		t.Fatalf("reopened bead agent choice: expected 409 decision_not_open, got %v", perr)
	}
	// Defense-in-depth: even if an OPEN decision has stale BeadIncarnation, CommitAgentChoice refuses 409 decision_revised!
	snapStaleInc := storeStale.Snapshot()
	snapStaleInc.Decisions[DecisionKey("dec-8e9f0a1b2c3d", 1)].State = DecisionOpen
	storeStale.ReplaceStateForFaultInjection(snapStaleInc)
	if _, perr := engStale.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, OptionID: "opt-2", StatedClass: 2, AutonomyLevel: 5,
	}); perr == nil || perr.Code != CodeDecisionRevised {
		t.Fatalf("stale-incarnation open decision agent choice: expected 409 decision_revised, got %v", perr)
	}

	// 5. Valid option opt-2 with sufficient policy ceiling succeeds AND derives finite non-nil UseUntil!
	agentManifestOK := strings.Replace(agentManifest, `"autonomy_level_ceiling": 4`, `"autonomy_level_ceiling": 5`, 1)
	mOK, canonOK, _ := ParseAndValidateDecisionTermsV1([]byte(agentManifestOK))
	engOK, _, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T10:30:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))
	_, _ = engOK.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID,
		TargetRef:           "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e",
		CanonicalTermsBytes: canonOK, Terms: mOK, ExpiresAt: &exp, UseTTLSeconds: i64Ptr(3600), AbsoluteUseUntilCap: &capT,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 2,
	})
	rcpt, perr := engOK.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, OptionID: "opt-2", StatedClass: 2, AutonomyLevel: 5,
	})
	if perr != nil {
		t.Fatalf("valid agent choice failed: %v", perr)
	}
	if rcpt.UseUntil == nil || !rcpt.UseUntil.Equal(mustParseTime(t, "2026-12-06T11:30:00Z")) {
		t.Fatalf("agent choice must derive finite use_until=11:30:00Z, got %v", rcpt.UseUntil)
	}
}

func TestVerifyRestoreContinuityAfterWitnessFenceAdvanceAndRelease(t *testing.T) {
	ctx := context.Background()
	eng, _, witness, clock, _ := newTestEngineWithBeads(t, CustodyConfig{}, mustParseTime(t, "2026-12-06T10:00:00Z"), defaultTaskBead(testBeadID, BeadStatusOpen))

	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-pre-fence", RunKind: "goal", BeadID: testBeadID,
	}); perr != nil {
		t.Fatalf("initial commit: %v", perr)
	}

	// Simulate operator fencing the witness ahead to term 2 before restore verification.
	if err := witness.AdvanceFenceTerm(2); err != nil {
		t.Fatalf("AdvanceFenceTerm(2): %v", err)
	}
	if err := eng.EnterStoppedBarrier(ctx, UncertaintyHistoryUnproven, "failover_fence"); err != nil {
		t.Fatalf("EnterStoppedBarrier: %v", err)
	}
	if _, perr := eng.VerifyRestoreContinuity(ctx); perr != nil {
		t.Fatalf("VerifyRestoreContinuity after witness.AdvanceFenceTerm(2) failed: %v", perr)
	}
	// Release at term 2 must be refused because witness floor is 2; term 3 MUST succeed cleanly without prev_state_root mismatch!
	if perr := eng.ReleaseFromStopped(ctx, ReleaseRequest{
		NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
	}); perr == nil {
		t.Fatalf("ReleaseFromStopped(term=2) must be refused when witness fence floor is 2")
	}
	clock.Set(mustParseTime(t, "2026-12-06T10:01:00Z"))
	if perr := eng.ReleaseFromStopped(ctx, ReleaseRequest{
		NewFenceTerm: 3, IsolationConfirmed: true, ValidClockAndConfig: true, IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
	}); perr != nil {
		t.Fatalf("ReleaseFromStopped(term=3) after witness fence advance failed: %v", perr)
	}
	// Subsequent write at term 3 commits cleanly!
	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 3, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-post-release-term3", RunKind: "goal", BeadID: testBeadID,
	}); perr != nil {
		t.Fatalf("post-release term=3 commit failed: %v", perr)
	}
}

type failCommitAfterFnStore struct {
	inner     *MemoryStore
	failOnce  atomic.Bool
	commitErr error
}

func (s *failCommitAfterFnStore) Snapshot() *StateSnapshot { return s.inner.Snapshot() }
func (s *failCommitAfterFnStore) RunTx(ctx context.Context, fn func(tx StoreTx) error) error {
	if s.failOnce.Load() {
		before := s.inner.Snapshot()
		working := before.Clone()
		tx := NewMemTx(working)
		if err := fn(tx); err != nil {
			return err
		}
		// Only inject the storage COMMIT failure on a mutating commit where
		// sealTxWithWitness already advanced CommitPos (not on read-only barrier checks).
		if tx.Snapshot().Meta.CommitPos > before.Meta.CommitPos && s.failOnce.CompareAndSwap(true, false) {
			return s.commitErr
		}
		if tx.Snapshot().Equal(before) {
			return nil
		}
		return s.inner.RunTx(ctx, func(itx StoreTx) error {
			itx.ReplaceSnapshot(tx.Snapshot())
			return nil
		})
	}
	return s.inner.RunTx(ctx, fn)
}

func TestStorageCommitFailureAfterWitnessSealEntersStoppedBarrier(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T10:00:00Z")
	snap := NewStateSnapshot(InstallationMeta{
		InstallationID:    testInstallID,
		HistoryLineage:    testInstallID,
		Mode:              AuthorityGradeAuthoritativeV2,
		MinVersion:        ProtocolVersion,
		Epoch:             1,
		FenceTerm:         1,
		Barrier:           BarrierActive,
		LastTimeHighWater: now,
	})
	snap.Beads[testBeadID] = defaultTaskBead(testBeadID, BeadStatusOpen)
	mem := NewMemoryStore(snap)
	faultStore := &failCommitAfterFnStore{inner: mem, commitErr: errors.New("simulated SQL COMMIT I/O failure")}
	witness, err := NewInMemoryWitness(snap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	eng, err := NewEngine(EngineConfig{}, faultStore, witness, NewFixedClock(now))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Commit 1 succeeds (establishes an idempotency record).
	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-replay-probe", RunKind: "goal", BeadID: testBeadID,
	}); perr != nil {
		t.Fatalf("commit 1: %v", perr)
	}

	// Commit 2 seals witness (advancing witness to pos=2) and then fails storage COMMIT
	// using a caller ctx that expires cleanly -> finalizeTxErr MUST still persist BarrierStopped
	// via context.WithoutCancel!
	faultStore.failOnce.Store(true)
	_, perrFail := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-commit-fail", RunKind: "goal", BeadID: testBeadID,
	})
	if perrFail == nil || perrFail.Code != CodeUnavailable {
		t.Fatalf("expected 503 unavailable on storage commit failure, got %v", perrFail)
	}

	// Storage MUST now be in STOPPED barrier and subsequent idempotency replays MUST fail closed with 503 unavailable!
	if mem.Snapshot().Meta.Barrier != BarrierStopped {
		t.Fatalf("expected storage barrier=stopped after post-witness commit failure, got %s", mem.Snapshot().Meta.Barrier)
	}
	if _, perrReplay := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-replay-probe", RunKind: "goal", BeadID: testBeadID,
	}); perrReplay == nil || perrReplay.Code != CodeUnavailable {
		t.Fatalf("idempotency replay on diverged storage must fail closed 503 unavailable, got %v", perrReplay)
	}

	// Verify context-sensitive store: post-witness commit failure with an expired caller ctx
	// still persists BarrierStopped because finalizeTxErr uses context.WithoutCancel!
	mem2 := NewMemoryStore(snap)
	ctxSensitiveStore := &cancelSensitiveFailCommitStore{inner: mem2, commitErr: errors.New("simulated post-witness commit err")}
	witness2, _ := NewInMemoryWitness(snap)
	eng2, _ := NewEngine(EngineConfig{}, ctxSensitiveStore, witness2, NewFixedClock(now))
	callerCtx, callerCancel := context.WithCancel(ctx)
	ctxSensitiveStore.onCommit = callerCancel // caller ctx expires right as COMMIT fails
	ctxSensitiveStore.failOnce.Store(true)
	if _, perr := eng2.SubmitRun(callerCtx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-expired-post-witness", RunKind: "goal", BeadID: testBeadID,
	}); perr == nil || perr.Code != CodeUnavailable {
		t.Fatalf("expected 503 unavailable on post-witness commit failure with expired ctx, got %v", perr)
	}
	if mem2.Snapshot().Meta.Barrier != BarrierStopped {
		t.Fatalf("post-witness commit failure on expired ctx must still persist BarrierStopped via context.WithoutCancel, got %s", mem2.Snapshot().Meta.Barrier)
	}
	_ = time.Second
}

type cancelSensitiveFailCommitStore struct {
	inner     *MemoryStore
	failOnce  atomic.Bool
	onCommit  func()
	commitErr error
}

func (s *cancelSensitiveFailCommitStore) Snapshot() *StateSnapshot { return s.inner.Snapshot() }

func (s *cancelSensitiveFailCommitStore) RunTx(ctx context.Context, fn func(tx StoreTx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.failOnce.Load() {
		before := s.inner.Snapshot()
		tx := NewMemTx(before.Clone())
		if err := fn(tx); err != nil {
			return err
		}
		if tx.Snapshot().Meta.CommitPos > before.Meta.CommitPos && s.failOnce.CompareAndSwap(true, false) {
			if s.onCommit != nil {
				s.onCommit()
			}
			return s.commitErr
		}
		if tx.Snapshot().Equal(before) {
			return nil
		}
		return s.inner.RunTx(ctx, func(itx StoreTx) error {
			itx.ReplaceSnapshot(tx.Snapshot())
			return nil
		})
	}
	return s.inner.RunTx(ctx, fn)
}

func TestH1_AdmitEffectSlotBinding_UnmaterializedRunAfterConsent_And_ReconcileTransitions(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, store, _, clock, _ := newTestEngineWithBeads(
		t,
		newMechanismACustody(ks),
		now,
		defaultTaskBead(testBeadID, BeadStatusOpen),
		defaultTaskBead("work-other", BeadStatusOpen),
	)

	// Publish a structured decision_terms_v1 with opt-1 (proceed_effect: ["slot-merge-1"]) and opt-2 (hold: []).
	m1, canon1, perr := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	if perr != nil {
		t.Fatalf("parse manifestG8g1Pretty: %v", perr)
	}
	targetID := "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e"
	otherTargetID := "run-a-99999999999999999999999999999999"
	otherBeadTargetID := "run-a-88888888888888888888888888888888"
	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-bind-1",
		RunKind: "verb", Verb: "MERGE", BeadID: testBeadID, RunIDHint: targetID, HeadSHA: testHeadSHA,
	}); perr != nil {
		t.Fatalf("SubmitRun target1: %v", perr)
	}
	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-bind-2",
		RunKind: "verb", Verb: "MERGE", BeadID: testBeadID, RunIDHint: otherTargetID, HeadSHA: testHeadSHA,
	}); perr != nil {
		t.Fatalf("SubmitRun otherTarget: %v", perr)
	}
	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-bind-3",
		RunKind: "verb", Verb: "MERGE", BeadID: "work-other", RunIDHint: otherBeadTargetID, HeadSHA: testHeadSHA,
	}); perr != nil {
		t.Fatalf("SubmitRun otherBeadTarget: %v", perr)
	}

	exp := mustParseTime(t, "2026-12-06T12:00:00Z")
	useCap := mustParseTime(t, "2026-12-06T13:00:00Z")
	dec1, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID, TargetRef: targetID,
		CanonicalTermsBytes: canon1, Terms: m1, ExpiresAt: &exp, AbsoluteUseUntilCap: &useCap,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	})
	if perr != nil {
		t.Fatalf("PublishDecision dec1: %v", perr)
	}

	// 1. Hold option (opt-2, action_kind="hold", effect_slot_ids=[]) MUST NOT admit any effect slot!
	chgHold, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: dec1.DecisionID, Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-2"),
	})
	if perr != nil {
		t.Fatalf("IssueChallenge opt-2: %v", perr)
	}
	preHold, _ := (HumanChoiceSigningInput{
		AuthDigest: dec1.AuthDigest, BeadID: testBeadID, BeadIncarnation: 1,
		ChallengeID: chgHold.ChallengeID, ChoiceTag: "option", ConfirmNonce: chgHold.Nonce,
		DecisionID: dec1.DecisionID, Disposition: "answer",
		ExpiresAt: chgHold.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgHold.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-2"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ansHold, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: dec1.DecisionID, Rev: 1, ChallengeID: chgHold.ChallengeID, ConfirmNonce: chgHold.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-2"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preHold)},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice opt-2: %v", perr)
	}
	if _, errHold := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-merge-1", ReceiptID: ansHold.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errHold == nil || errHold.Code != CodeInvalidTransition || errorDetailsMap(t, errHold)["reason"] != "option_forbids_effect_admission" {
		t.Fatalf("hold option receipt must refuse effect admission, got %v", errHold)
	}

	// 2. Publish a second decision answered with opt-1 (proceed_effect: ["slot-merge-1"]).
	dec2, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, BeadID: testBeadID, TargetRef: targetID,
		CanonicalTermsBytes: canon1, Terms: m1, ExpiresAt: &exp, AbsoluteUseUntilCap: &useCap,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	})
	if perr != nil {
		t.Fatalf("PublishDecision dec2: %v", perr)
	}
	chgProceed, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: dec2.DecisionID, Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	if perr != nil {
		t.Fatalf("IssueChallenge opt-1: %v", perr)
	}
	preProceed, _ := (HumanChoiceSigningInput{
		AuthDigest: dec2.AuthDigest, BeadID: testBeadID, BeadIncarnation: 1,
		ChallengeID: chgProceed.ChallengeID, ChoiceTag: "option", ConfirmNonce: chgProceed.Nonce,
		DecisionID: dec2.DecisionID, Disposition: "answer",
		ExpiresAt: chgProceed.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgProceed.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ansProceed, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: dec2.DecisionID, Rev: 1, ChallengeID: chgProceed.ChallengeID, ConfirmNonce: chgProceed.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preProceed)},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice opt-1: %v", perr)
	}

	// Unlisted slot_id, wrong target_ref, and cross-bead target MUST all be refused!
	if _, errSlot := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-not-in-option", ReceiptID: ansProceed.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errSlot == nil || errorDetailsMap(t, errSlot)["reason"] != "slot_not_authorized_by_receipt" {
		t.Fatalf("unlisted slot_id must be refused, got %v", errSlot)
	}
	if _, errTgt := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: otherTargetID,
		SlotID: "slot-merge-1", ReceiptID: ansProceed.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errTgt == nil || errorDetailsMap(t, errTgt)["reason"] != "target_ref_mismatch" {
		t.Fatalf("mismatched target_ref must be refused, got %v", errTgt)
	}
	if _, errBead := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: otherBeadTargetID,
		SlotID: "slot-merge-1", ReceiptID: ansProceed.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errBead == nil || errorDetailsMap(t, errBead)["reason"] != "target_bead_mismatch" {
		t.Fatalf("cross-bead target must be refused, got %v", errBead)
	}

	// 3. Valid admission -> strict ReconcileEffectSlot state machine!
	if _, perr := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-merge-1", ChildInstanceID: "child-reconcile-01", ReceiptID: ansProceed.Receipt.ReceiptID,
		Attempt: 1, Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perr != nil {
		t.Fatalf("valid AdmitEffectSlot failed: %v", perr)
	}
	// Admitted -> Planned directly (without IN_DOUBT + proofs) MUST refuse!
	if _, errDirectPlan := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-merge-1",
		Outcome: EffectPlanned, ProbeProvedNotSent: true, DelayedSendsExcluded: true,
	}); errDirectPlan == nil || errDirectPlan.Code != CodeInvalidTransition {
		t.Fatalf("admitted -> planned must fail 409 invalid_transition, got %v", errDirectPlan)
	}
	// Admitted -> Indeterminate -> Planned (with all proofs) -> re-admit with fresh ChildInstanceID succeeds!
	if _, perr := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-merge-1", Outcome: EffectIndeterminate,
	}); perr != nil {
		t.Fatalf("admitted -> indeterminate: %v", perr)
	}
	if _, errNoProof := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-merge-1",
		Outcome: EffectPlanned, ProbeProvedNotSent: true, DelayedSendsExcluded: false,
	}); errNoProof == nil || errNoProof.Code != CodeEffectIndeterminate {
		t.Fatalf("indeterminate -> planned without delayed-send exclusion must fail 409 effect_indeterminate, got %v", errNoProof)
	}
	if _, perr := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-merge-1",
		Outcome: EffectPlanned, ProbeProvedNotSent: true, DelayedSendsExcluded: true,
	}); perr != nil {
		t.Fatalf("indeterminate -> planned with full proof failed: %v", perr)
	}
	if _, perr := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-merge-1", ChildInstanceID: "child-reconcile-02", ReceiptID: ansProceed.Receipt.ReceiptID,
		Attempt: 1, Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perr != nil {
		t.Fatalf("re-admit after proved-not-sent failed: %v", perr)
	}
	// Admitted -> Succeeded is terminal: CANNOT reset to planned, failed, indeterminate, or suppressed!
	if _, perr := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-merge-1",
		Outcome: EffectSucceeded, Evidence: strPtr("merged-ok"),
	}); perr != nil {
		t.Fatalf("admitted -> succeeded: %v", perr)
	}
	for _, illegal := range []EffectState{EffectPlanned, EffectFailed, EffectIndeterminate} {
		if _, errIll := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-merge-1",
			Outcome: illegal, ProbeProvedNotSent: true, DelayedSendsExcluded: true,
		}); errIll == nil || errIll.Code != CodeInvalidTransition {
			t.Fatalf("succeeded -> %s must fail 409 invalid_transition, got %v", illegal, errIll)
		}
	}
	if _, errSup := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-merge-1", Outcome: EffectSuppressed,
	}); errSup == nil || errSup.Code != CodeAlreadyAdmitted {
		t.Fatalf("succeeded -> suppressed must fail 409 already_admitted, got %v", errSup)
	}

	// 4. Unmaterialized-slot RUN:-after-consent -> RAN: MUST NOT spring back even with zero prior EffectSlotRecord!
	engUnmat, _, _, clockUnmat, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), now, defaultTaskBead(testBeadID, BeadStatusOpen))
	publishOpenDecisionAndTarget(t, engUnmat, "dec-3e4f5a6b7c8d", targetID,
		"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T12:00:00Z")
	chgU, _ := engUnmat.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	preU, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chgU.ChallengeID, ChoiceTag: "option",
		ConfirmNonce: chgU.Nonce, DecisionID: "dec-3e4f5a6b7c8d", Disposition: "answer",
		ExpiresAt: chgU.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgU.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ansU, perr := engUnmat.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-3e4f5a6b7c8d", Rev: 1, ChallengeID: chgU.ChallengeID, ConfirmNonce: chgU.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preU)},
	})
	if perr != nil {
		t.Fatalf("commit unmaterialized receipt: %v", perr)
	}
	// Register RUN: at the SAME frozen clock timestamp (with NO EffectSlotRecord materialized yet!), then resolve via RAN:!
	cmdDig := "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc"
	if _, perr := engUnmat.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-445566778899",
		BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDig,
	}); perr != nil {
		t.Fatalf("RegisterObligation unmaterialized: %v", perr)
	}
	repAt := now
	outDig := "sha256:a33359a633cec87ca63ae8fd0c8e9e9a3485303ab1d11f76c46a1f2ff0388cc7"
	chgCmd, _ := engUnmat.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"), Scope: ScopeHumanCommandReport,
		ObligationID: "obl-445566778899", ObligationVersion: 1, CommandDisposition: "resolved",
		ReportedOutcomeDigest: outDig, HumanReportedAt: &repAt,
	})
	preCmd, _ := (HumanCommandReportSigningInput{
		BeadID: testBeadID, BeadIncarnation: 1, ChallengeID: chgCmd.ChallengeID, CommandDigest: cmdDig,
		ConfirmNonce: chgCmd.Nonce, Disposition: "resolved",
		ExpiresAt: chgCmd.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		HumanReportedAt: repAt.UTC().Format(time.RFC3339), InstallationID: testInstallID,
		IssuedAt: chgCmd.IssuedAt.UTC().Format(time.RFC3339), ObligationID: "obl-445566778899",
		ObligationVersion: 1, OperatorChannelID: "op-cmd-signer-key-1", ReportedOutcomeDigest: outDig,
	}).ValidateAndBuildPreimage()
	clockUnmat.Set(now.Add(time.Minute))
	if _, perr := engUnmat.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"),
		ObligationID: "obl-445566778899", ObligationVersion: 1, ChallengeID: chgCmd.ChallengeID,
		ConfirmNonce: chgCmd.Nonce, Disposition: "resolved", ReportedOutcomeDigest: outDig, HumanReportedAt: repAt,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-cmd-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.cmdPriv, preCmd)},
	}); perr != nil {
		t.Fatalf("resolve RAN: %v", perr)
	}
	if _, errSpring := engUnmat.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-unmaterialized-1", ReceiptID: ansU.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errSpring == nil || errSpring.Code != CodeInvalidTransition || errorDetailsMap(t, errSpring)["reason"] != "intervening_obligation_invalidated_receipt" {
		t.Fatalf("unmaterialized slot after RUN:->RAN: must refuse 409 intervening_obligation_invalidated_receipt, got %v", errSpring)
	}
	_ = store
	_ = clock
}

func TestSupersedeTargetOwnershipAndCancelInheritance(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, store, _, clock, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), now, defaultTaskBead(testBeadID, BeadStatusOpen))

	targetID := "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e"
	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-own-1",
		RunKind: "verb", Verb: "MERGE", BeadID: testBeadID, RunIDHint: targetID, HeadSHA: testHeadSHA,
	}); perr != nil {
		t.Fatalf("SubmitRun: %v", perr)
	}
	exp := mustParseTime(t, "2026-12-06T12:00:00Z")
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID,
		TargetRef: targetID, OwnedByTargetID: targetID,
		AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision dec@1: %v", perr)
	}

	// Supersede dec@1 -> dec@2; verify dec@2 inherits OwnedByTargetID and TargetCancelGen!
	_, canon1, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	reason := "Rebased target PR onto updated main; re-present with new head SHA."
	chgSup, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "supersede",
		ProposedSuccessorTermsManifest: canon1, ReasonText: reason,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge supersede: %v", perr)
	}
	preSup, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chgSup.ChallengeID, ChoiceTag: "none",
		ConfirmNonce: chgSup.Nonce, DecisionID: "dec-8e9f0a1b2c3d", Disposition: "supersede",
		ExpiresAt: chgSup.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgSup.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", ReasonDigest: strPtr(SHA256Digest([]byte(reason))),
		Rev: 1, SuccessorTermsDigest: strPtr(SHA256Digest(canon1)), TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	clock.Set(now.Add(time.Minute))
	respSup, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chgSup.ChallengeID, ConfirmNonce: chgSup.Nonce,
		Disposition: "supersede", SuccessorTermsManifestRaw: canon1, ReasonText: reason,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preSup)},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice supersede: %v", perr)
	}
	if respSup.Successor == nil || respSup.Successor.OwnedByTargetID != targetID {
		t.Fatalf("superseded dec@2 must inherit OwnedByTargetID=%s, got %+v", targetID, respSup.Successor)
	}

	// Issue a challenge on dec@2 BEFORE canceling T, then cancel T!
	chgAns, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 2, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	if perr != nil {
		t.Fatalf("IssueChallenge dec@2: %v", perr)
	}
	if _, perr := eng.CancelObject(ctx, CancelObjectRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetKind: ObjectRun,
		TargetID: targetID, BeadID: testBeadID, IdempotencyKey: "k-cancel-t1", Reason: "cancel target",
	}); perr != nil {
		t.Fatalf("CancelObject(T): %v", perr)
	}
	snapAfterCancel := store.Snapshot()
	if snapAfterCancel.Decisions[DecisionKey("dec-8e9f0a1b2c3d", 2)].State != DecisionTargetCanceled {
		t.Fatalf("CancelObject(T) must mark superseded dec@2 target_canceled, got %s", snapAfterCancel.Decisions[DecisionKey("dec-8e9f0a1b2c3d", 2)].State)
	}
	if snapAfterCancel.Beads[testBeadID].ActiveDecisionID != "" {
		t.Fatalf("CancelObject(T) must clear ActiveDecisionID, got %q", snapAfterCancel.Beads[testBeadID].ActiveDecisionID)
	}
	// Answering dec@2 after target cancel MUST fail closed!
	preAns, _ := (HumanChoiceSigningInput{
		AuthDigest: respSup.Successor.AuthDigest, BeadID: testBeadID, BeadIncarnation: 1,
		ChallengeID: chgAns.ChallengeID, ChoiceTag: "option", ConfirmNonce: chgAns.Nonce,
		DecisionID: "dec-8e9f0a1b2c3d", Disposition: "answer",
		ExpiresAt: chgAns.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgAns.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 2, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	if _, errAns := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 2, ChallengeID: chgAns.ChallengeID, ConfirmNonce: chgAns.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preAns)},
	}); errAns == nil || errAns.Code != CodeDecisionNotOpen {
		t.Fatalf("CommitHumanChoice on target-canceled dec@2 must fail 409 decision_not_open, got %v", errAns)
	}
	// PublishDecision targeting canceled target T MUST refuse 409 owning_target_canceled!
	if _, errPub := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-111122223333", Rev: 1, BeadID: testBeadID,
		TargetRef: targetID, OwnedByTargetID: targetID,
		AuthDigest: "sha256:c3d383028227faf94e4579063ee417b4ede571a3c9aaf514f5787c3cd48a5449",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: true, Class: 5,
	}); errPub == nil || errPub.Code != CodeInvalidTransition || errorDetailsMap(t, errPub)["reason"] != "owning_target_canceled" {
		t.Fatalf("PublishDecision on canceled target must fail 409 owning_target_canceled, got %v", errPub)
	}
}

func TestAdmitEffectSlotRejectsEmptyHeadSHAAndManifestHeadDrift(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, _, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), now, defaultTaskBead(testBeadID, BeadStatusOpen))

	m1, canon1, _ := ParseAndValidateDecisionTermsV1([]byte(manifestG8g1Pretty))
	targetID := "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e"
	// Submit target with EMPTY target.HeadSHA so manifest target_head_sha alone still enforces head binding!
	if _, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-empty-head-1",
		RunKind: "verb", Verb: "MERGE", BeadID: testBeadID, RunIDHint: targetID, HeadSHA: "",
	}); perr != nil {
		t.Fatalf("SubmitRun: %v", perr)
	}
	exp := mustParseTime(t, "2026-12-06T12:00:00Z")
	useCap := mustParseTime(t, "2026-12-06T13:00:00Z")
	dec, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID, TargetRef: targetID,
		CanonicalTermsBytes: canon1, Terms: m1, ExpiresAt: &exp, AbsoluteUseUntilCap: &useCap,
		OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5,
	})
	if perr != nil {
		t.Fatalf("PublishDecision: %v", perr)
	}
	chg, _ := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: dec.DecisionID, Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	pre, _ := (HumanChoiceSigningInput{
		AuthDigest: dec.AuthDigest, BeadID: testBeadID, BeadIncarnation: 1,
		ChallengeID: chg.ChallengeID, ChoiceTag: "option", ConfirmNonce: chg.Nonce,
		DecisionID: dec.DecisionID, Disposition: "answer",
		ExpiresAt: chg.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chg.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ans, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: dec.DecisionID, Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, pre)},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice: %v", perr)
	}

	// Empty CurrentHeadSHA MUST be refused against frozen manifest target_head_sha!
	if _, errEmpty := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-merge-1", ReceiptID: ans.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: "", SinkFenceable: true,
	}); errEmpty == nil || errEmpty.Code != CodeInvalidTransition || errorDetailsMap(t, errEmpty)["reason"] != "head_sha_drifted" {
		t.Fatalf("empty CurrentHeadSHA must refuse 409 head_sha_drifted, got %v", errEmpty)
	}
	// Wrong CurrentHeadSHA MUST be refused!
	if _, errWrong := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-merge-1", ReceiptID: ans.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SinkFenceable: true,
	}); errWrong == nil || errWrong.Code != CodeInvalidTransition || errorDetailsMap(t, errWrong)["reason"] != "head_sha_drifted" {
		t.Fatalf("wrong CurrentHeadSHA must refuse 409 head_sha_drifted, got %v", errWrong)
	}
	// Exact matching CurrentHeadSHA succeeds!
	if _, perr := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-merge-1", ReceiptID: ans.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perr != nil {
		t.Fatalf("exact matching CurrentHeadSHA failed: %v", perr)
	}
}

func TestReopenBeadTerminalizesOpenDecisionWithoutDeadlock(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T10:00:00Z")
	b := universeVBead(testBeadID, BeadStatusOpen)
	eng, store, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, b)

	exp := now.Add(time.Hour)
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-1234567890ab", Rev: 1,
		BeadID: testBeadID, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 3,
	}); perr != nil {
		t.Fatalf("PublishDecision inc1: %v", perr)
	}

	// ReopenBead while dec-1234567890ab@1 is OPEN MUST terminalize it and clear ActiveDecisionID!
	reopened, perr := eng.ReopenBead(ctx, ReopenBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), BeadID: testBeadID,
		NewStatus: BeadStatusOpen, Reason: "reopened for rework",
	})
	if perr != nil || reopened.Incarnation != 2 || reopened.ActiveDecisionID != "" {
		t.Fatalf("ReopenBead failed: %+v err=%v", reopened, perr)
	}
	if store.Snapshot().Decisions[DecisionKey("dec-1234567890ab", 1)].State != DecisionTargetCanceled {
		t.Fatalf("reopen must terminalize prior OPEN decision, got %s", store.Snapshot().Decisions[DecisionKey("dec-1234567890ab", 1)].State)
	}

	// Publishing a fresh decision on incarnation 2 succeeds (NO decision_already_open deadlock)!
	dec2, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-2234567890ab", Rev: 1,
		BeadID: testBeadID, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 3,
	})
	if perr != nil || dec2.BeadIncarnation != 2 {
		t.Fatalf("PublishDecision on reopened bead failed: dec=%+v err=%v", dec2, perr)
	}

	// Reopen once more (incarnation 3) and close directly via standalone verifier (NO open_decision_present deadlock)!
	if _, perr := eng.ReopenBead(ctx, ReopenBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), BeadID: testBeadID,
		NewStatus: BeadStatusOpen, Reason: "ready to close cleanly",
	}); perr != nil {
		t.Fatalf("second ReopenBead: %v", perr)
	}
	bundle := b.EvidenceBundleDigest
	ctxDig := b.VerifierContextHash
	if _, perr := eng.CloseBead(ctx, CloseBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), Mode: CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: testBeadID, AutonomyLevel: 5,
		CandidateVerdict: &CandidateVerdictInput{
			VerdictID: "vrd-reopen-close-01", Backend: "agy", Mode: "live-readonly", Verdict: "pass",
			EvaluatedCriteria:             makeCompletePassCriteria(bundle, ctxDig),
			EvaluatedDeliverableDigest:    b.DeliverableDigest,
			EvaluatedEvidenceBundleDigest: bundle,
			VerifierContextDigest:         ctxDig,
			EvaluatedAt:                   now, FreshnessUntil: now.Add(time.Hour),
		},
	}); perr != nil {
		t.Fatalf("CloseBead after ReopenBead must not deadlock on prior open decision: %v", perr)
	}
}

func TestPublishDecisionManifestPropagationAndAgentPolicyEnforcement(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")

	// 1. PublishDecision with CanonicalTermsBytes MUST propagate human_only, critical,
	// operator_only, stated_class, allowed_text_mode, target_attempt, and deadlines
	// even when caller passes weaker struct fields!
	critManifest := strings.Replace(manifestG8g1Pretty, `"critical": false`, `"critical": true`, 1)
	critManifest = strings.Replace(critManifest, `"stated_class": 5`, `"stated_class": 8`, 1)
	critManifest = strings.Replace(critManifest, `"target_attempt": 1`, `"target_attempt": 3`, 1)
	_, canonCrit, perr := ParseAndValidateDecisionTermsV1([]byte(critManifest))
	if perr != nil {
		t.Fatalf("parse critManifest: %v", perr)
	}

	eng, store, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, defaultTaskBead(testBeadID, BeadStatusOpen))
	dec, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, BeadID: testBeadID,
		CanonicalTermsBytes: canonCrit,
		// Intentionally omit / weaken all top-level flags!
		HumanOnly: false, Critical: false, Class: 1, AllowedTextMode: "none", TargetAttempt: 1,
	})
	if perr != nil {
		t.Fatalf("PublishDecision canonical terms: %v", perr)
	}
	if !dec.HumanOnly || !dec.Critical || dec.Class != 8 || dec.AllowedTextMode != "comment_only" ||
		dec.TargetAttempt != 3 || dec.ExpiresAt == nil || dec.UseTTLSeconds == nil || dec.AbsoluteUseUntilCap == nil {
		t.Fatalf("PublishDecision failed to propagate manifest policy/binding/deadlines: %+v", dec)
	}
	if _, errAgent := eng.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, OptionID: "opt-2", StatedClass: 1, AutonomyLevel: 7,
	}); errAgent == nil || errAgent.Code != CodeNotAuthorized {
		t.Fatalf("agent choice on human_only/critical manifest must fail 403 not_authorized, got %v", errAgent)
	}

	// 2. channel_scope="operator_only" with human_only=false, critical=false MUST still block CommitAgentChoice!
	opOnlyManifest := strings.Replace(manifestG8g1Pretty, `"human_only": true`, `"human_only": false`, 1)
	_, canonOpOnly, perr := ParseAndValidateDecisionTermsV1([]byte(opOnlyManifest))
	if perr != nil {
		t.Fatalf("parse opOnlyManifest: %v", perr)
	}
	eng2, store2, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, defaultTaskBead(testBeadID, BeadStatusOpen))
	decOp, perr := eng2.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, BeadID: testBeadID, CanonicalTermsBytes: canonOpOnly,
	})
	if perr != nil || !decOp.HumanOnly {
		t.Fatalf("operator_only manifest must set HumanOnly=true, got dec=%+v err=%v", decOp, perr)
	}
	// Defense-in-depth: even if stored DecisionRecord had HumanOnly=false/Class=1 directly,
	// CommitAgentChoice MUST STILL enforce dec.Terms.ActorBinding.ChannelScope == "operator_only"!
	snapTamper := store2.Snapshot()
	snapTamper.Decisions[DecisionKey("dec-9f0a1b2c3d4e", 1)].HumanOnly = false
	snapTamper.Decisions[DecisionKey("dec-9f0a1b2c3d4e", 1)].Class = 1
	store2.ReplaceStateForFaultInjection(snapTamper)
	if _, errOpOnly := eng2.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-9f0a1b2c3d4e", Rev: 1, OptionID: "opt-2", StatedClass: 1, AutonomyLevel: 7,
	}); errOpOnly == nil || errOpOnly.Code != CodeNotAuthorized {
		t.Fatalf("CommitAgentChoice must enforce dec.Terms operator_only directly, got %v", errOpOnly)
	}

	// 3. StatedClass=8 in dec.Terms MUST block CommitAgentChoice even on dial_or_operator!
	class8Manifest := strings.Replace(manifestG8g1Pretty, `"channel_scope": "operator_only"`, `"channel_scope": "dial_or_operator"`, 1)
	class8Manifest = strings.Replace(class8Manifest, `"human_only": true`, `"human_only": false`, 1)
	class8Manifest = strings.Replace(class8Manifest, `"stated_class": 5`, `"stated_class": 8`, 1)
	class8Manifest = strings.Replace(class8Manifest, `"autonomy_level_ceiling": 4`, `"autonomy_level_ceiling": 8`, 1)
	_, canonC8, _ := ParseAndValidateDecisionTermsV1([]byte(class8Manifest))
	eng3, store3, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, defaultTaskBead(testBeadID, BeadStatusOpen))
	_, _ = eng3.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		DecisionID: "dec-a01b2c3d4e5f", Rev: 1, BeadID: testBeadID, CanonicalTermsBytes: canonC8,
	})
	snapC8 := store3.Snapshot()
	snapC8.Decisions[DecisionKey("dec-a01b2c3d4e5f", 1)].Class = 1
	store3.ReplaceStateForFaultInjection(snapC8)
	if _, errC8 := eng3.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-a01b2c3d4e5f", Rev: 1, OptionID: "opt-2", StatedClass: 1, AutonomyLevel: 7,
	}); errC8 == nil || errC8.Code != CodeAboveLevel {
		t.Fatalf("CommitAgentChoice must enforce dec.Terms.ClassAndCounts.StatedClass=8 (>7), got %v", errC8)
	}

	// 4. Non-blocking: CommitAgentChoice clears bead.ActiveDecisionID when answering!
	dialManifest := strings.Replace(manifestG8g1Pretty, `"channel_scope": "operator_only"`, `"channel_scope": "dial_or_operator"`, 1)
	dialManifest = strings.Replace(dialManifest, `"human_only": true`, `"human_only": false`, 1)
	dialManifest = strings.Replace(dialManifest, `"autonomy_level_ceiling": 4`, `"autonomy_level_ceiling": 5`, 1)
	_, canonDial, _ := ParseAndValidateDecisionTermsV1([]byte(dialManifest))
	eng4, store4, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, defaultTaskBead(testBeadID, BeadStatusOpen))
	_, _ = eng4.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""),
		DecisionID: "dec-b01b2c3d4e5f", Rev: 1, BeadID: testBeadID, CanonicalTermsBytes: canonDial,
	})
	if store4.Snapshot().Beads[testBeadID].ActiveDecisionID != "dec-b01b2c3d4e5f" {
		t.Fatalf("expected ActiveDecisionID set after PublishDecision")
	}
	if _, perr := eng4.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), AgentName: "coord",
		DecisionID: "dec-b01b2c3d4e5f", Rev: 1, OptionID: "opt-2", StatedClass: 5, AutonomyLevel: 5,
	}); perr != nil {
		t.Fatalf("dial_or_operator CommitAgentChoice failed: %v", perr)
	}
	if got := store4.Snapshot().Beads[testBeadID].ActiveDecisionID; got != "" {
		t.Fatalf("CommitAgentChoice must clear bead.ActiveDecisionID, got %q", got)
	}
	_ = store
}

func TestAdmitEffectSlotEnforcesTargetAttemptActiveBeadAndNoOpenDecision(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, store, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), now, defaultTaskBead(testBeadID, BeadStatusOpen))

	targetID := "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e"
	publishOpenDecisionAndTarget(t, eng, "dec-8e9f0a1b2c3d", targetID,
		"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T12:00:00Z")
	chg, _ := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	pre, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg.ChallengeID, ChoiceTag: "option",
		ConfirmNonce: chg.Nonce, DecisionID: "dec-8e9f0a1b2c3d", Disposition: "answer",
		ExpiresAt: chg.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chg.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ans, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, pre)},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice: %v", perr)
	}
	if got := store.Snapshot().Beads[testBeadID].ActiveDecisionID; got != "" {
		t.Fatalf("CommitHumanChoice answer must clear ActiveDecisionID, got %q", got)
	}

	// 1. TargetAttempt drift: receipt bound to TargetAttempt=1 MUST NOT admit on target.Attempt=2!
	snapAtt := store.Snapshot()
	snapAtt.Targets[targetID].Attempt = 2
	store.ReplaceStateForFaultInjection(snapAtt)
	if _, errAtt := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-1", ReceiptID: ans.Receipt.ReceiptID, Attempt: 2,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errAtt == nil || errAtt.Code != CodeInvalidTransition || errorDetailsMap(t, errAtt)["reason"] != "target_attempt_mismatch" {
		t.Fatalf("target.Attempt=2 vs dec.TargetAttempt=1 must fail 409 target_attempt_mismatch, got %v", errAtt)
	}
	// Restore attempt=1.
	snapAtt.Targets[targetID].Attempt = 1
	store.ReplaceStateForFaultInjection(snapAtt)

	// 2. Intervening OPEN decision wait on the bead MUST block effect admission!
	exp := now.Add(time.Hour)
	if _, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-999900001111", Rev: 1, BeadID: testBeadID, TargetRef: targetID,
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision intervening open: %v", perr)
	}
	if _, errOpen := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-1", ReceiptID: ans.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errOpen == nil || errOpen.Code != CodeInvalidTransition || errorDetailsMap(t, errOpen)["reason"] != "open_decision_present" {
		t.Fatalf("intervening OPEN decision must block AdmitEffectSlot, got %v", errOpen)
	}

	// 3. Closed bead (!IsActiveStatus) MUST block effect admission!
	snapClosed := store.Snapshot()
	snapClosed.Decisions[DecisionKey("dec-999900001111", 1)].State = DecisionWithdrawn
	snapClosed.Beads[testBeadID].Status = BeadStatusClosed
	store.ReplaceStateForFaultInjection(snapClosed)
	if _, errClosed := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-1", ReceiptID: ans.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errClosed == nil || errClosed.Code != CodeInvalidTransition || errorDetailsMap(t, errClosed)["reason"] != "bead_not_active" {
		t.Fatalf("closed bead must block AdmitEffectSlot, got %v", errClosed)
	}
}

func TestReconcileIndeterminateToFailedRequiresProbeProofAndCancelChecksRevocation(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, _, _, _, _ := newTestEngineWithBeads(t, newMechanismACustody(ks), now, defaultTaskBead(testBeadID, BeadStatusOpen))

	targetID := "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e"
	publishOpenDecisionAndTarget(t, eng, "dec-8e9f0a1b2c3d", targetID,
		"sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037", "2026-12-06T12:00:00Z")
	chg, _ := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	pre, _ := (HumanChoiceSigningInput{
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		BeadID:     testBeadID, BeadIncarnation: 1, ChallengeID: chg.ChallengeID, ChoiceTag: "option",
		ConfirmNonce: chg.Nonce, DecisionID: "dec-8e9f0a1b2c3d", Disposition: "answer",
		ExpiresAt: chg.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chg.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"),
		Rev: 1, TargetRef: targetID,
	}).ValidateAndBuildPreimage()
	ans, _ := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: "dec-8e9f0a1b2c3d", Rev: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, pre)},
	})
	if _, perr := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID,
		SlotID: "slot-1", ReceiptID: ans.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); perr != nil {
		t.Fatalf("AdmitEffectSlot: %v", perr)
	}
	if _, perr := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-1", Outcome: EffectIndeterminate,
	}); perr != nil {
		t.Fatalf("mark indeterminate: %v", perr)
	}

	// Unilateral dismissal IN_DOUBT -> EffectFailed without correlated probe MUST refuse 409 effect_indeterminate!
	for _, tc := range []struct {
		name    string
		notSent bool
		noDelay bool
	}{
		{"neither_proved", false, false},
		{"only_not_sent", true, false},
		{"only_delayed_excluded", false, true},
	} {
		if _, errDismiss := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-1",
			Outcome: EffectFailed, ProbeProvedNotSent: tc.notSent, DelayedSendsExcluded: tc.noDelay,
		}); errDismiss == nil || errDismiss.Code != CodeEffectIndeterminate {
			t.Fatalf("%s: IN_DOUBT->failed without full proof must fail 409 effect_indeterminate, got %v", tc.name, errDismiss)
		}
	}
	// CancelObject(ObjectRun) MUST still refuse 409 effect_indeterminate!
	if _, errCnl := eng.CancelObject(ctx, CancelObjectRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetKind: ObjectRun,
		TargetID: targetID, BeadID: testBeadID, IdempotencyKey: "k-cnl-indet-1", Reason: "blocked",
	}); errCnl == nil || errCnl.Code != CodeEffectIndeterminate {
		t.Fatalf("CancelObject while slot IN_DOUBT must fail 409 effect_indeterminate, got %v", errCnl)
	}

	// With correlated probe proof (ProbeProvedNotSent && DelayedSendsExcluded), IN_DOUBT -> EffectFailed succeeds,
	// and then CancelObject succeeds!
	if _, perr := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: targetID, SlotID: "slot-1",
		Outcome: EffectFailed, ProbeProvedNotSent: true, DelayedSendsExcluded: true, Evidence: strPtr("probe-proved-not-applied"),
	}); perr != nil {
		t.Fatalf("IN_DOUBT->failed with correlated probe proof failed: %v", perr)
	}
	if _, perr := eng.CancelObject(ctx, CancelObjectRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetKind: ObjectRun,
		TargetID: targetID, BeadID: testBeadID, IdempotencyKey: "k-cnl-after-failed", Reason: "clean cancel",
	}); perr != nil {
		t.Fatalf("CancelObject after proved EffectFailed failed: %v", perr)
	}
	// Non-blocking: live PrincipalRevoked MUST block even an exact CancelObject idempotency replay!
	_, errRevoked := eng.CancelObject(ctx, CancelObjectRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), PrincipalRevoked: true, TargetKind: ObjectRun,
		TargetID: targetID, BeadID: testBeadID, IdempotencyKey: "k-cnl-after-failed", Reason: "clean cancel",
	})
	assertGenericSanitized403(t, errRevoked)
}

func TestSubmitRunRejectsPaddedCloseAnswerEmptyAndUnknownVerbs(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, _, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, defaultTaskBead(testBeadID, BeadStatusOpen))

	// Whitespace-padded CLOSE MUST refuse 503 unsupported_authority (delegated_close_disabled)!
	if _, errClose := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-pad-close",
		RunKind: "verb", Verb: " CLOSE ", BeadID: testBeadID,
	}); errClose == nil || errClose.Code != CodeUnsupportedAuthority || errorDetailsMap(t, errClose)["reason"] != "delegated_close_disabled" {
		t.Fatalf("padded CLOSE must refuse 503 delegated_close_disabled, got %v", errClose)
	}
	// Whitespace-padded ANSWER MUST refuse 400 invalid_request with redirect_operation=decision.answer!
	if _, errAns := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-pad-ans",
		RunKind: "verb", Verb: " ANSWER ", BeadID: testBeadID,
	}); errAns == nil || errAns.Code != CodeInvalidRequest || errorDetailsMap(t, errAns)["redirect_operation"] != "decision.answer" {
		t.Fatalf("padded ANSWER must refuse 400 decision.answer redirect, got %v", errAns)
	}
	// Padded, empty, and unknown verbs for run_kind=verb MUST refuse 400 invalid_request!
	for _, v := range []string{" MERGE ", "", "   ", "DELETE_ALL"} {
		if _, errBad := eng.SubmitRun(ctx, SubmitRunRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-bad-verb-" + v,
			RunKind: "verb", Verb: v, BeadID: testBeadID,
		}); errBad == nil || errBad.Code != CodeInvalidRequest {
			t.Fatalf("verb=%q on run_kind=verb must refuse 400 invalid_request, got %v", v, errBad)
		}
	}
	// Verb on run_kind=goal MUST refuse 400 invalid_request!
	if _, errGoalVerb := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-goal-verb",
		RunKind: "goal", Verb: "MERGE", BeadID: testBeadID,
	}); errGoalVerb == nil || errGoalVerb.Code != CodeInvalidRequest {
		t.Fatalf("verb on run_kind=goal must refuse 400 invalid_request, got %v", errGoalVerb)
	}

	// Non-blocking: SubmitRun rejects MechTap AND rejects canceled/terminal ParentRunID!
	tapIng := IngressContext{Authenticated: true, PrincipalID: "tap:dev", IngressMechanism: MechTap}
	_, errTapRun := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tapIng, IdempotencyKey: "k-tap-run", RunKind: "goal", BeadID: testBeadID,
	})
	assertGenericSanitized403(t, errTapRun)

	parentAdm, perr := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-parent-cancel",
		RunKind: "verb", Verb: "MERGE", BeadID: testBeadID,
	})
	if perr != nil {
		t.Fatalf("SubmitRun parent: %v", perr)
	}
	if _, perr := eng.CancelObject(ctx, CancelObjectRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetKind: ObjectRun,
		TargetID: parentAdm.Admission.RunID, BeadID: testBeadID, IdempotencyKey: "k-cnl-parent", Reason: "stop",
	}); perr != nil {
		t.Fatalf("CancelObject parent: %v", perr)
	}
	if _, errChild := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-child-of-canceled",
		RunKind: "verb", Verb: "DISPATCH", BeadID: testBeadID, ParentRunID: parentAdm.Admission.RunID,
	}); errChild == nil || errChild.Code != CodeInvalidTransition || errorDetailsMap(t, errChild)["reason"] != "parent_target_canceled_or_terminal" {
		t.Fatalf("SubmitRun with canceled parent must refuse 409 parent_target_canceled_or_terminal, got %v", errChild)
	}
}

func TestReopenBeadRejectsClosedAndNonActiveStatuses(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, store, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, now, defaultTaskBead(testBeadID, BeadStatusOpen))

	for _, bad := range []BeadStatus{BeadStatusClosed, "CLOSED", "Closed", " closed ", "deferred", "custom"} {
		if _, errBad := eng.ReopenBead(ctx, ReopenBeadRequest{
			FenceTerm: 1, Ingress: tierCOperatorIngress(""), BeadID: testBeadID,
			NewStatus: bad, Reason: "bypass",
		}); errBad == nil || errBad.Code != CodeInvalidRequest || errorDetailsMap(t, errBad)["reason"] != "invalid_reopen_status" {
			t.Fatalf("ReopenBead(NewStatus=%q): expected 400 invalid_reopen_status, got %v", bad, errBad)
		}
	}
	if store.Snapshot().Beads[testBeadID].Status != BeadStatusOpen || store.Snapshot().Beads[testBeadID].Incarnation != 1 {
		t.Fatalf("rejected ReopenBead must leave bead open at incarnation 1")
	}
	// Empty NewStatus defaults cleanly to BeadStatusOpen.
	reopened, perr := eng.ReopenBead(ctx, ReopenBeadRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), BeadID: testBeadID, NewStatus: "", Reason: "default open",
	})
	if perr != nil || reopened.Status != BeadStatusOpen || reopened.Incarnation != 2 {
		t.Fatalf("empty NewStatus reopen failed: %+v err=%v", reopened, perr)
	}
}

func TestRegisterObligationRejectsOverwriteAndClosedBead_AndCommandReportBeadBinding(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, store, _, _, _ := newTestEngineWithBeads(
		t, newMechanismACustody(ks), now,
		defaultTaskBead(testBeadID, BeadStatusOpen),
		defaultTaskBead("work-other", BeadStatusOpen),
		defaultTaskBead("work-closed", BeadStatusClosed),
	)

	cmdDig := "sha256:21be59917325447596eeedaa57bca3544cfe2598eff80ba9f0595656718da7fc"
	// 1. RegisterObligation on closed bead MUST refuse 409 bead_not_active!
	if _, errClosed := eng.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-000000000001",
		BeadID: "work-closed", Issuer: "coordinator", CommandDigest: cmdDig,
	}); errClosed == nil || errClosed.Code != CodeInvalidTransition || errorDetailsMap(t, errClosed)["reason"] != "bead_not_active" {
		t.Fatalf("RegisterObligation on closed bead must fail 409 bead_not_active, got %v", errClosed)
	}

	// 2. Register obl-112233445566 on work-0142, then attempt theft onto work-other!
	if _, perr := eng.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-112233445566",
		BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDig,
	}); perr != nil {
		t.Fatalf("RegisterObligation initial: %v", perr)
	}
	if _, errSteal := eng.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-112233445566",
		BeadID: "work-other", Issuer: "attacker", CommandDigest: cmdDig,
	}); errSteal == nil || errSteal.Code != CodeInvalidTransition || errorDetailsMap(t, errSteal)["reason"] != "obligation_already_exists" {
		t.Fatalf("stealing existing obligation ID must fail 409 obligation_already_exists, got %v", errSteal)
	}
	if got := store.Snapshot().Obligations["obl-112233445566"]; got.BeadID != testBeadID || got.State != ObligationPending {
		t.Fatalf("existing obligation must stay pending on original bead, got %+v", got)
	}

	// 3. Defense-in-depth: CommitCommandReport verifies chg.BeadID == obl.BeadID && chg.BeadIncarnation == obl.BeadIncarnation!
	repAt := now
	outDig := "sha256:a33359a633cec87ca63ae8fd0c8e9e9a3485303ab1d11f76c46a1f2ff0388cc7"
	chg, perr := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"), Scope: ScopeHumanCommandReport,
		ObligationID: "obl-112233445566", ObligationVersion: 1, CommandDisposition: "resolved",
		ReportedOutcomeDigest: outDig, HumanReportedAt: &repAt,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge cmd: %v", perr)
	}
	// Mutate challenge BeadID in snapshot to simulate cross-bead mismatch -> MUST refuse 403!
	snapCross := store.Snapshot()
	snapCross.Challenges[chg.ChallengeID].BeadID = "work-other"
	store.ReplaceStateForFaultInjection(snapCross)
	if _, errCross := eng.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"),
		ObligationID: "obl-112233445566", ObligationVersion: 1, ChallengeID: chg.ChallengeID,
		ConfirmNonce: chg.Nonce, Disposition: "resolved", ReportedOutcomeDigest: outDig, HumanReportedAt: repAt,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-cmd-signer-key-1", Algorithm: "ed25519", Signature: make([]byte, 64)},
	}); errCross == nil || errCross.Code != CodeNotAuthorized || errorDetailsMap(t, errCross)["reason"] != "operator_proof_payload_mismatch" {
		t.Fatalf("mismatched challenge BeadID in CommitCommandReport must fail 403 operator_proof_payload_mismatch, got %v", errCross)
	}

	// Restore matching BeadID, resolve cleanly, then attempt overwrite back to pending -> MUST refuse 409 obligation_already_exists!
	snapCross.Challenges[chg.ChallengeID].BeadID = testBeadID
	store.ReplaceStateForFaultInjection(snapCross)
	preCmd, _ := (HumanCommandReportSigningInput{
		BeadID: testBeadID, BeadIncarnation: 1, ChallengeID: chg.ChallengeID, CommandDigest: cmdDig,
		ConfirmNonce: chg.Nonce, Disposition: "resolved",
		ExpiresAt: chg.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		HumanReportedAt: repAt.UTC().Format(time.RFC3339), InstallationID: testInstallID,
		IssuedAt: chg.IssuedAt.UTC().Format(time.RFC3339), ObligationID: "obl-112233445566",
		ObligationVersion: 1, OperatorChannelID: "op-cmd-signer-key-1", ReportedOutcomeDigest: outDig,
	}).ValidateAndBuildPreimage()
	if _, perr := eng.CommitCommandReport(ctx, CommitCommandReportRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-cmd-signer-key-1"),
		ObligationID: "obl-112233445566", ObligationVersion: 1, ChallengeID: chg.ChallengeID,
		ConfirmNonce: chg.Nonce, Disposition: "resolved", ReportedOutcomeDigest: outDig, HumanReportedAt: repAt,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-cmd-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.cmdPriv, preCmd)},
	}); perr != nil {
		t.Fatalf("resolve obl: %v", perr)
	}
	if _, errReset := eng.RegisterObligation(ctx, RegisterObligationRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), ObligationID: "obl-112233445566",
		BeadID: testBeadID, Issuer: "coordinator", CommandDigest: cmdDig,
	}); errReset == nil || errReset.Code != CodeInvalidTransition || errorDetailsMap(t, errReset)["reason"] != "obligation_already_exists" {
		t.Fatalf("overwriting resolved obligation back to pending must fail 409 obligation_already_exists, got %v", errReset)
	}
}

func TestPublishDecisionLinkageAndAdmitEffectSlotStrictBindings(t *testing.T) {
	ctx := context.Background()
	ks := newDeterministicKeySet()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, store, _, _, _ := newTestEngineWithBeads(
		t, newMechanismACustody(ks), now,
		defaultTaskBead(testBeadID, BeadStatusOpen),
		defaultTaskBead("work-other", BeadStatusOpen),
		defaultTaskBead("work-closed", BeadStatusClosed),
	)

	target1 := "run-a-3b8c4d9e5f0a6b1c7d2e8f3a9b4c5d6e"
	target2 := "run-a-99999999999999999999999999999999"
	otherBeadTarget := "run-a-88888888888888888888888888888888"
	_, _ = eng.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-p1", RunKind: "verb", Verb: "MERGE", BeadID: testBeadID, RunIDHint: target1, HeadSHA: testHeadSHA})
	_, _ = eng.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-p2", RunKind: "verb", Verb: "MERGE", BeadID: testBeadID, RunIDHint: target2, HeadSHA: testHeadSHA})
	_, _ = eng.SubmitRun(ctx, SubmitRunRequest{FenceTerm: 1, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-p3", RunKind: "verb", Verb: "MERGE", BeadID: "work-other", RunIDHint: otherBeadTarget, HeadSHA: testHeadSHA})

	// 1. PublishDecision on closed bead MUST refuse 409 bead_not_active!
	exp := now.Add(time.Hour)
	if _, errClosed := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-000000000001", Rev: 1,
		BeadID: "work-closed", TargetRef: target1,
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp, OwnerActor: "coordinator", AllowedTextMode: "none",
	}); errClosed == nil || errClosed.Code != CodeInvalidTransition || errorDetailsMap(t, errClosed)["reason"] != "bead_not_active" {
		t.Fatalf("PublishDecision on closed bead must fail 409 bead_not_active, got %v", errClosed)
	}

	// 2. PublishDecision rejects mismatched installation_id, bead_id, conflicting TargetRef, and cross-bead OwnedByTargetID!
	badInst := strings.Replace(manifestG8g1Pretty, testInstallID, "inst-wrong-9999999999999999", 1)
	if _, errInst := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-000000000002", Rev: 1,
		BeadID: testBeadID, CanonicalTermsBytes: []byte(badInst),
	}); errInst == nil || errorDetailsMap(t, errInst)["reason"] != "terms_installation_lineage_mismatch" {
		t.Fatalf("mismatched installation_id must fail terms_installation_lineage_mismatch, got %v", errInst)
	}
	if _, errBead := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-000000000003", Rev: 1,
		BeadID: "work-other", CanonicalTermsBytes: []byte(manifestG8g1Pretty),
	}); errBead == nil || errorDetailsMap(t, errBead)["reason"] != "terms_bead_mismatch" {
		t.Fatalf("mismatched bead_id must fail terms_bead_mismatch, got %v", errBead)
	}
	if _, errRef := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-000000000004", Rev: 1,
		BeadID: testBeadID, TargetRef: target2, CanonicalTermsBytes: []byte(manifestG8g1Pretty),
	}); errRef == nil || errorDetailsMap(t, errRef)["reason"] != "conflicting_target_ref" {
		t.Fatalf("conflicting req.TargetRef must fail conflicting_target_ref, got %v", errRef)
	}
	if _, errOwnBead := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-000000000005", Rev: 1,
		BeadID: testBeadID, OwnedByTargetID: otherBeadTarget, TargetRef: otherBeadTarget,
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp, OwnerActor: "coordinator", AllowedTextMode: "none",
	}); errOwnBead == nil || errorDetailsMap(t, errOwnBead)["reason"] != "target_bead_mismatch" {
		t.Fatalf("cross-bead OwnedByTargetID must fail target_bead_mismatch, got %v", errOwnBead)
	}

	// 3. Pretty-printed CanonicalTermsBytes stores exact canonical bytes; negative abort & custom_inert options
	// CANNOT admit effects even when carrying effect_slot_ids!
	abortManifest := strings.Replace(manifestG8g1Pretty, `"action_kind": "merge"`, `"action_kind": "abort"`, 1)
	_, canonAbort, perr := ParseAndValidateDecisionTermsV1([]byte(abortManifest))
	if perr != nil {
		t.Fatalf("parse abortManifest: %v", perr)
	}
	decAbort, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), DecisionID: "dec-8e9f0a1b2c3d", Rev: 1,
		BeadID: testBeadID, CanonicalTermsBytes: []byte(abortManifest),
	})
	if perr != nil {
		t.Fatalf("PublishDecision abortManifest: %v", perr)
	}
	if !bytes.Equal(decAbort.CanonicalTermsBytes, canonAbort) {
		t.Fatalf("PublishDecision must persist canonicalized bytes, not raw pretty-printed input")
	}
	chgAb, _ := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: decAbort.DecisionID, Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	preAb, _ := (HumanChoiceSigningInput{
		AuthDigest: decAbort.AuthDigest, BeadID: testBeadID, BeadIncarnation: 1,
		ChallengeID: chgAb.ChallengeID, ChoiceTag: "option", ConfirmNonce: chgAb.Nonce,
		DecisionID: decAbort.DecisionID, Disposition: "answer",
		ExpiresAt: chgAb.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgAb.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"), Rev: 1, TargetRef: target1,
	}).ValidateAndBuildPreimage()
	ansAb, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: decAbort.DecisionID, Rev: 1, ChallengeID: chgAb.ChallengeID, ConfirmNonce: chgAb.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preAb)},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice abort: %v", perr)
	}
	if _, errAbortAdmit := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: target1,
		SlotID: "slot-merge-1", ReceiptID: ansAb.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errAbortAdmit == nil || errorDetailsMap(t, errAbortAdmit)["reason"] != "option_forbids_effect_admission" {
		t.Fatalf("abort action_kind option must refuse effect admission, got %v", errAbortAdmit)
	}
	// Verify custom_inert also refused via a clean published decision!
	inertManifest := strings.Replace(manifestG8g1Pretty, `"action_kind": "merge"`, `"action_kind": "custom_inert"`, 1)
	decInert, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), DecisionID: "dec-8e9f0a1b2c3e", Rev: 1,
		BeadID: testBeadID, CanonicalTermsBytes: []byte(inertManifest),
	})
	if perr != nil {
		t.Fatalf("PublishDecision inertManifest: %v", perr)
	}
	chgInert, _ := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: decInert.DecisionID, Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: strPtr("opt-1"),
	})
	preInert, _ := (HumanChoiceSigningInput{
		AuthDigest: decInert.AuthDigest, BeadID: testBeadID, BeadIncarnation: 1,
		ChallengeID: chgInert.ChallengeID, ChoiceTag: "option", ConfirmNonce: chgInert.Nonce,
		DecisionID: decInert.DecisionID, Disposition: "answer",
		ExpiresAt: chgInert.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgInert.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: strPtr("opt-1"), Rev: 1, TargetRef: target1,
	}).ValidateAndBuildPreimage()
	ansInert, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: decInert.DecisionID, Rev: 1, ChallengeID: chgInert.ChallengeID, ConfirmNonce: chgInert.Nonce,
		Disposition: "answer", ChoiceTag: "option", OptionID: strPtr("opt-1"),
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preInert)},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice custom_inert: %v", perr)
	}
	if _, errInert := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: target1,
		SlotID: "slot-merge-1", ReceiptID: ansInert.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errInert == nil || errorDetailsMap(t, errInert)["reason"] != "option_forbids_effect_admission" {
		t.Fatalf("custom_inert action_kind option must refuse effect admission, got %v", errInert)
	}

	// 4. Free-text receipt (dec.Terms == nil) MUST refuse AdmitEffectSlot!
	decFT, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), DecisionID: "dec-9f0a1b2c3d4e", Rev: 1,
		BeadID: testBeadID, TargetRef: target1, OwnedByTargetID: target1,
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp, OwnerActor: "coordinator", AllowedTextMode: "free_text_only", HumanOnly: true, Class: 5,
	})
	if perr != nil {
		t.Fatalf("PublishDecision free_text_only: %v", perr)
	}
	txt := "do not merge yet"
	txtDig := SHA256Digest([]byte(txt))
	chgFT, _ := eng.IssueChallenge(ctx, IssueChallengeRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"), Scope: ScopeHumanChoice,
		DecisionID: decFT.DecisionID, Rev: 1, Disposition: "answer",
		ChoiceTag: "free_text", OptionIDOrTextDigest: &txtDig,
	})
	preFT, _ := (HumanChoiceSigningInput{
		AuthDigest: decFT.AuthDigest, BeadID: testBeadID, BeadIncarnation: 1,
		ChallengeID: chgFT.ChallengeID, ChoiceTag: "free_text", ConfirmNonce: chgFT.Nonce,
		DecisionID: decFT.DecisionID, Disposition: "answer",
		ExpiresAt: chgFT.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: testInstallID,
		InstallationID: testInstallID, IssuedAt: chgFT.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-signer-key-1", OptionIDOrTextDigest: &txtDig, Rev: 1, TargetRef: target1,
	}).ValidateAndBuildPreimage()
	ansFT, perr := eng.CommitHumanChoice(ctx, CommitHumanChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress("op-signer-key-1"),
		DecisionID: decFT.DecisionID, Rev: 1, ChallengeID: chgFT.ChallengeID, ConfirmNonce: chgFT.Nonce,
		Disposition: "answer", ChoiceTag: "free_text", FreeText: &txt,
		OperatorProof: &OperatorProof{OperatorChannelID: "op-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(ks.choicePriv, preFT)},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice free_text: %v", perr)
	}
	if _, errFT := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: target1,
		SlotID: "slot-1", ReceiptID: ansFT.Receipt.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errFT == nil || errorDetailsMap(t, errFT)["reason"] != "free_text_forbids_effect_admission" {
		t.Fatalf("free_text receipt must refuse AdmitEffectSlot, got %v", errFT)
	}

	// 5. Empty rcpt.TargetRef with dec.OwnedByTargetID == target1 MUST refuse admission on target2;
	// and missing decision record (!decOK) MUST refuse 404 decision_not_found!
	decOwn, perr := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-a01b2c3d4e5f", Rev: 1,
		BeadID: testBeadID, OwnedByTargetID: target1,
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp, OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 3,
	})
	if perr != nil {
		t.Fatalf("PublishDecision owned only: %v", perr)
	}
	rcptOwn, perr := eng.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: decOwn.DecisionID, Rev: 1,
		OptionID: "opt-1", AutonomyLevel: 5, AgentName: "coord",
	})
	if perr != nil {
		t.Fatalf("CommitAgentChoice owned only: %v", perr)
	}
	if _, errWrongTgt := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: target2,
		SlotID: "slot-1", ReceiptID: rcptOwn.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errWrongTgt == nil || errorDetailsMap(t, errWrongTgt)["reason"] != "target_ref_mismatch" {
		t.Fatalf("dec.OwnedByTargetID=target1 must block AdmitEffectSlot on target2 even with empty TargetRef, got %v", errWrongTgt)
	}
	snapNoDec := store.Snapshot()
	delete(snapNoDec.Decisions, DecisionKey(decOwn.DecisionID, 1))
	store.ReplaceStateForFaultInjection(snapNoDec)
	if _, errNoDec := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), TargetID: target1,
		SlotID: "slot-1", ReceiptID: rcptOwn.ReceiptID, Attempt: 1,
		Kind: "github.pr.merge", CurrentHeadSHA: testHeadSHA, SinkFenceable: true,
	}); errNoDec == nil || errNoDec.Code != CodeNotFound {
		t.Fatalf("missing decision for receipt must refuse 404 not_found, got %v", errNoDec)
	}
}

func TestZeroFenceTermRefusedAndNonBlockingGuards(t *testing.T) {
	ctx := context.Background()
	now := mustParseTime(t, "2026-12-06T10:10:00Z")
	eng, store, _, _, _ := newTestEngineWithBeads(
		t, CustodyConfig{}, now,
		defaultTaskBead(testBeadID, BeadStatusOpen),
		defaultTaskBead("work-other", BeadStatusOpen),
	)

	// 1. FenceTerm == 0 MUST fail closed with 409 stale_fence_term when active m.FenceTerm >= 1!
	if _, errZero := eng.SubmitRun(ctx, SubmitRunRequest{
		FenceTerm: 0, Ingress: tierCOperatorIngress(""), IdempotencyKey: "k-zero-fence",
		RunKind: "goal", BeadID: testBeadID,
	}); errZero == nil || errZero.Code != CodeInvalidTransition || errorDetailsMap(t, errZero)["reason"] != "stale_fence_term" {
		t.Fatalf("SubmitRun(FenceTerm=0) must fail 409 stale_fence_term, got %v", errZero)
	}
	exp := now.Add(time.Hour)
	if _, errZeroPub := eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 0, Ingress: tierCOperatorIngress(""), DecisionID: "dec-1234567890ab", Rev: 1,
		BeadID: testBeadID, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp, OwnerActor: "coordinator", AllowedTextMode: "none",
	}); errZeroPub == nil || errorDetailsMap(t, errZeroPub)["reason"] != "stale_fence_term" {
		t.Fatalf("PublishDecision(FenceTerm=0) must fail 409 stale_fence_term, got %v", errZeroPub)
	}
	if _, errZeroReopen := eng.ReopenBead(ctx, ReopenBeadRequest{
		FenceTerm: 0, Ingress: tierCOperatorIngress(""), BeadID: testBeadID, NewStatus: BeadStatusOpen,
	}); errZeroReopen == nil || errorDetailsMap(t, errZeroReopen)["reason"] != "stale_fence_term" {
		t.Fatalf("ReopenBead(FenceTerm=0) must fail 409 stale_fence_term, got %v", errZeroReopen)
	}

	// 2. Non-blocking: DeriveEffectUseUntil & ParseAndValidateDecisionTermsV1 guard int64 duration overflow!
	hugeTTL := int64(math.MaxInt64/int64(time.Second)) + 10
	if _, errOvf := DeriveEffectUseUntil(now, DeadlinesV1{UseTTLSeconds: &hugeTTL}); errOvf == nil || errOvf.Code != CodeInvalidRequest {
		t.Fatalf("huge use_ttl_seconds must fail 400 invalid_request without overflow, got %v", errOvf)
	}
	ovfManifest := strings.Replace(manifestG8g1Pretty, `"use_ttl_seconds": 3600`, `"use_ttl_seconds": 92233720368`, 1)
	if _, _, errParseOvf := ParseAndValidateDecisionTermsV1([]byte(ovfManifest)); errParseOvf == nil || errParseOvf.Code != CodeInvalidRequest {
		t.Fatalf("manifest with overflowing use_ttl_seconds must fail 400 invalid_request, got %v", errParseOvf)
	}

	// 3. Non-blocking: CommitAgentChoice rejects free_text_only, mismatched SubmissionID, and closed bead!
	_, _ = eng.PublishDecision(ctx, PublishDecisionRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-222233334444", Rev: 1,
		BeadID: testBeadID, TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp, OwnerActor: "coordinator", AllowedTextMode: "free_text_only", HumanOnly: false, Class: 3,
	})
	if _, errFTAgent := eng.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-222233334444", Rev: 1,
		OptionID: "opt-1", AutonomyLevel: 5, AgentName: "coord",
	}); errFTAgent == nil || errFTAgent.Code != CodeInvalidOption {
		t.Fatalf("CommitAgentChoice on free_text_only must fail 400 invalid_option, got %v", errFTAgent)
	}
	snapSub := store.Snapshot()
	snapSub.Decisions[DecisionKey("dec-222233334444", 1)].AllowedTextMode = "none"
	snapSub.Submissions["sub-wrong-bead"] = &SubmissionRecord{
		SubmissionID: "sub-wrong-bead", BeadID: "work-other", State: SubmissionPending,
	}
	store.ReplaceStateForFaultInjection(snapSub)
	if _, errSubMismatch := eng.CommitAgentChoice(ctx, CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: tierCOperatorIngress(""), DecisionID: "dec-222233334444", Rev: 1,
		SubmissionID: "sub-wrong-bead", OptionID: "opt-1", AutonomyLevel: 5, AgentName: "coord",
	}); errSubMismatch == nil || errorDetailsMap(t, errSubMismatch)["reason"] != "submission_decision_mismatch" {
		t.Fatalf("CommitAgentChoice with mismatched sub.BeadID must fail 409 submission_decision_mismatch, got %v", errSubMismatch)
	}

	// 4. Non-blocking: ObserveInStoppedBarrier returns NewStoppedBarrierError when RunTx fails!
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	obsStore := &cancelSensitiveFailCommitStore{inner: store}
	engObs, _ := NewEngine(EngineConfig{}, obsStore, nil, NewFixedClock(now))
	if obs, errObs := engObs.ObserveInStoppedBarrier(canceledCtx, "run-a-11111111111111111111111111111111", "0"); obs != nil || errObs == nil || errObs.Code != CodeUnavailable {
		t.Fatalf("ObserveInStoppedBarrier on RunTx error must return (nil, 503 unavailable), got obs=%v err=%v", obs, errObs)
	}

	// 5. Remote human-only carriers (MechTap, MechOperatorDevice) MUST be refused 403 on all internal operations!
	for _, ing := range []IngressContext{
		{Authenticated: true, PrincipalID: "tap:dev-1", IngressMechanism: MechTap},
		{Authenticated: true, PrincipalID: "dev:eval-1", IngressMechanism: MechOperatorDevice, RemoteDeviceID: "dev-eval-1"},
	} {
		if _, err := eng.PublishDecision(ctx, PublishDecisionRequest{FenceTerm: 1, Ingress: ing, DecisionID: "dec-999988887777", Rev: 1, BeadID: testBeadID}); err == nil || err.Code != CodeNotAuthorized {
			t.Fatalf("PublishDecision(%s): expected 403 not_authorized, got %v", ing.IngressMechanism, err)
		}
		if _, err := eng.ReopenBead(ctx, ReopenBeadRequest{FenceTerm: 1, Ingress: ing, BeadID: testBeadID, NewStatus: BeadStatusOpen}); err == nil || err.Code != CodeNotAuthorized {
			t.Fatalf("ReopenBead(%s): expected 403 not_authorized, got %v", ing.IngressMechanism, err)
		}
		if _, err := eng.CommitAgentChoice(ctx, CommitAgentChoiceRequest{FenceTerm: 1, Ingress: ing, DecisionID: "dec-222233334444", Rev: 1, OptionID: "opt-1", AutonomyLevel: 5}); err == nil || err.Code != CodeNotAuthorized {
			t.Fatalf("CommitAgentChoice(%s): expected 403 not_authorized, got %v", ing.IngressMechanism, err)
		}
		if _, err := eng.RegisterObligation(ctx, RegisterObligationRequest{FenceTerm: 1, Ingress: ing, ObligationID: "obl-999988887777", BeadID: testBeadID, CommandDigest: SHA256Digest([]byte("cmd"))}); err == nil || err.Code != CodeNotAuthorized {
			t.Fatalf("RegisterObligation(%s): expected 403 not_authorized, got %v", ing.IngressMechanism, err)
		}
		if _, err := eng.AdmitEffectSlot(ctx, AdmitEffectSlotRequest{FenceTerm: 1, Ingress: ing, TargetID: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d", SlotID: "slot-1", ReceiptID: "rcpt-000000000001", Attempt: 1}); err == nil || err.Code != CodeNotAuthorized {
			t.Fatalf("AdmitEffectSlot(%s): expected 403 not_authorized, got %v", ing.IngressMechanism, err)
		}
		if _, err := eng.ObserveTargetHead(ctx, 1, ing, "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d", testHeadSHA); err == nil || err.Code != CodeNotAuthorized {
			t.Fatalf("ObserveTargetHead(%s): expected 403 not_authorized, got %v", ing.IngressMechanism, err)
		}
		if _, err := eng.ReconcileEffectSlot(ctx, ReconcileEffectSlotRequest{FenceTerm: 1, Ingress: ing, TargetID: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d", SlotID: "slot-1", Outcome: EffectSucceeded}); err == nil || err.Code != CodeNotAuthorized {
			t.Fatalf("ReconcileEffectSlot(%s): expected 403 not_authorized, got %v", ing.IngressMechanism, err)
		}
		if _, err := eng.CancelObject(ctx, CancelObjectRequest{FenceTerm: 1, Ingress: ing, IdempotencyKey: "k-cancel", TargetID: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d"}); err == nil || err.Code != CodeNotAuthorized {
			t.Fatalf("CancelObject(%s): expected 403 not_authorized, got %v", ing.IngressMechanism, err)
		}
		if _, err := eng.CloseBead(ctx, CloseBeadRequest{FenceTerm: 1, Ingress: ing, Mode: CloseModeStandaloneVerifier, WriterKind: "worker", BeadID: testBeadID}); err == nil || err.Code != CodeNotAuthorized {
			t.Fatalf("CloseBead standalone(%s): expected 403 not_authorized, got %v", ing.IngressMechanism, err)
		}
	}
}
