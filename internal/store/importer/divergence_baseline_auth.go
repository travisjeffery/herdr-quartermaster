package importer

import (
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

func populateBaselineAuthSnapshots(
	p *importPlan,
	putKeyed func(domain, key string, row any) error,
	appendOrdered func(domain, group string, row any) error,
) error {
	// Close proofs exist even when WaitAuthority snapshot is nil (import_legacy_closed).
	for _, cp := range p.AuthProofs {
		pos, err := checkedU64(cp.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		term, err := checkedU64(cp.FenceTerm, "fence_term")
		if err != nil {
			return err
		}
		proofDoc, err := canonJSONRaw(cp.ProofJSON)
		if err != nil {
			return err
		}
		grp := fmt.Sprintf("%s#%d", cp.TaskID, cp.Incarnation)
		if err := appendOrdered("auth_close_proofs", grp, divAuthCloseProofRow{
			TaskID: cp.TaskID, TaskIncarnation: cp.Incarnation, CloseMode: cp.CloseMode,
			EvalState: cp.EvalState, CommitPos: pos, FenceTerm: term,
			CriteriaRev: cp.CriteriaRev, CriteriaDigest: cp.CriteriaDigest,
			VerifierStatus: cp.VerifierStatus, HelperArtifactSHA256: "", Proof: proofDoc,
		}); err != nil {
			return err
		}
	}

	if p.AuthSnapshot == nil {
		return nil
	}
	snap := p.AuthSnapshot
	m := snap.Meta
	epoch, err := checkedU64(m.Epoch, "epoch")
	if err != nil {
		return err
	}
	term, err := checkedU64(m.FenceTerm, "fence_term")
	if err != nil {
		return err
	}
	pos, err := checkedU64(m.CommitPos, "commit_pos")
	if err != nil {
		return err
	}
	floor, err := checkedU64(m.WitnessFenceTermFloor, "witness_fence_term_floor")
	if err != nil {
		return err
	}
	if err := putKeyed("auth_installations", m.InstallationID, divAuthInstallRow{
		InstallationID: m.InstallationID, HistoryLineage: m.HistoryLineage, Epoch: epoch,
		Mode: string(m.Mode), MinVersion: m.MinVersion, FenceTerm: term, CommitPos: pos,
		BarrierState: string(m.Barrier), UncertaintyCode: string(m.UncertaintyCode),
		UncertaintyReason: m.UncertaintyReason, ContinuityProved: m.ContinuityProved,
		WitnessFenceTermFloor:     floor,
		WitnessTimeHighWaterFloor: normTimePtr(timePtrIfNonZero(m.WitnessTimeHighWaterFloor)),
		LastTimeHighWater:         normTime(m.LastTimeHighWater),
		StateRoot:                 p.StateRoot,
	}); err != nil {
		return err
	}

	for _, c := range p.AuthCommits {
		cPos, err := checkedU64(c.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		cTerm, err := checkedU64(c.FenceTerm, "fence_term")
		if err != nil {
			return err
		}
		key := fmt.Sprintf("%s#%d", c.InstallationID, cPos)
		if err := putKeyed("auth_commits", key, divAuthCommitRow{
			InstallationID: c.InstallationID, CommitPos: cPos, FenceTerm: cTerm,
			PrevStateRoot: c.PrevStateRoot, NewStateRoot: c.NewStateRoot,
			Operation: c.Operation, CommittedAt: normTime(c.CommittedAt),
		}); err != nil {
			return err
		}
	}

	seenVerdicts := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(snap.Beads)) {
		b := snap.Beads[id]
		if b == nil {
			continue
		}
		reqDoc, err := canonJSONStruct(b.RequestedCriteria)
		if err != nil {
			return err
		}
		holdsDoc, err := canonJSONStruct(b.Holds)
		if err != nil {
			return err
		}
		failDoc, err := canonJSONStruct(b.VerifierFailures)
		if err != nil {
			return err
		}
		passDoc, err := canonJSONStructOrNull(b.LatestVerifierPass)
		if err != nil {
			return err
		}
		if err := putKeyed("auth_task_authority", b.BeadID, divAuthTaskRow{
			TaskID: b.BeadID, WriteStamp: b.WriteStamp, RecipientIncarnation: b.RecipientIncarnation,
			RequestedCriteria: reqDoc, NotedPRs: nonNilStrs(b.NotedPRs), Holds: holdsDoc,
			ActiveDecisionID: b.ActiveDecisionID, ConsecutiveFails: b.ConsecutiveFails,
			MaxVerifierRounds: b.MaxVerifierRounds, VerifierFailures: failDoc, LatestVerifierPass: passDoc,
		}); err != nil {
			return err
		}

		// Verifier verdicts match writeAuthSnapshotTx ON CONFLICT (verdict_id) DO NOTHING order.
		if v := b.LatestVerifierPass; v != nil && v.VerdictID != "" && !seenVerdicts[v.VerdictID] {
			seenVerdicts[v.VerdictID] = true
			vDoc, err := canonJSONStruct(v)
			if err != nil {
				return err
			}
			inc := v.BeadIncarnation
			if inc < 1 {
				inc = max(1, b.Incarnation)
			}
			outcome := string(waitauthority.VerifierNotRun)
			if v.Outcome == waitauthority.VerifierPass || v.Outcome == waitauthority.VerifierFail {
				outcome = string(v.Outcome)
			}
			if err := putKeyed("auth_verifier_verdicts", v.VerdictID, divAuthVerdictRow{
				VerdictID: v.VerdictID, TaskID: b.BeadID, TaskIncarnation: inc, Round: v.Round,
				Outcome: outcome, Backend: v.Backend, EvidenceBundleDigest: v.EvaluatedEvidenceBundleDigest,
				VerifierContextDigest: v.VerifierContextDigest, Verdict: vDoc,
				EvaluatedAt: normTime(v.EvaluatedAt), FreshnessUntil: normTime(v.FreshnessUntil),
			}); err != nil {
				return err
			}
		}
		for _, f := range b.VerifierFailures {
			if f.VerdictID == "" || seenVerdicts[f.VerdictID] {
				continue
			}
			seenVerdicts[f.VerdictID] = true
			fDoc, err := canonJSONStruct(f)
			if err != nil {
				return err
			}
			if err := putKeyed("auth_verifier_verdicts", f.VerdictID, divAuthVerdictRow{
				VerdictID: f.VerdictID, TaskID: b.BeadID, TaskIncarnation: max(1, b.Incarnation), Round: f.Round,
				Outcome: string(waitauthority.VerifierFail), Backend: f.Backend,
				EvidenceBundleDigest:  f.EvaluatedEvidenceBundleDigest,
				VerifierContextDigest: f.VerifierContextDigest, Verdict: fDoc,
				EvaluatedAt: normTime(f.EvaluatedAt), FreshnessUntil: normTime(f.EvaluatedAt),
			}); err != nil {
				return err
			}
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Targets)) {
		t := snap.Targets[k]
		gen, err := checkedU64(t.CancelGen, "cancel_gen")
		if err != nil {
			return err
		}
		if err := putKeyed("auth_targets", t.TargetID, divAuthTargetRow{
			TargetID: t.TargetID, RunID: t.RunID, RunKind: t.RunKind, Verb: t.Verb,
			TaskID: t.BeadID, TaskIncarnation: t.BeadIncarnation, Attempt: t.Attempt, CancelGen: gen,
			State: string(t.State), Terminal: t.Terminal, Canceled: t.Canceled,
			ParentRunID: t.ParentRunID, RootRunID: t.RootRunID, Depth: t.Depth, Slot: t.Slot,
			TriggerDecisionID: t.TriggerDecisionID, TriggerReceiptID: t.TriggerReceiptID,
			TriggerSlotID: t.TriggerSlotID, HeadSHA: t.HeadSHA, HeadDrifted: t.HeadDrifted,
			EffectManifestDigest: t.EffectManifestDigest, CheckedPreviewDigest: t.CheckedPreviewDigest,
			CreatedAt: normTime(t.CreatedAt), UpdatedAt: normTime(t.UpdatedAt),
			FinishedAt: normTimePtr(t.FinishedAt),
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Decisions)) {
		d := snap.Decisions[k]
		gen, err := checkedU64(d.TargetCancelGen, "target_cancel_gen")
		if err != nil {
			return err
		}
		termsDoc, err := canonJSONStructOrNull(d.Terms)
		if err != nil {
			return err
		}
		key := fmt.Sprintf("%s#%d", d.DecisionID, d.Rev)
		if err := putKeyed("auth_decisions", key, divAuthDecisionRow{
			DecisionID: d.DecisionID, Rev: d.Rev, TaskID: d.BeadID, TaskIncarnation: d.BeadIncarnation,
			TargetRef: d.TargetRef, TargetAttempt: d.TargetAttempt, TargetCancelGen: gen,
			AuthDigest: d.AuthDigest, CanonicalTermsHex: hex.EncodeToString(d.CanonicalTermsBytes),
			Terms: termsDoc, State: string(d.State), ExpiresAt: normTimePtr(d.ExpiresAt),
			UseTTLSeconds: d.UseTTLSeconds, AbsoluteUseUntilCap: normTimePtr(d.AbsoluteUseUntilCap),
			OwnerActor: d.OwnerActor, RecipientID: d.RecipientID, AllowedTextMode: d.AllowedTextMode,
			HumanOnly: d.HumanOnly, Critical: d.Critical, Class: d.Class, ReceiptID: d.ReceiptID,
			SupersededByDecision: d.SupersededByDecision, SupersededByRev: d.SupersededByRev,
			DispositionHoldReason: d.DispositionHoldReason, OwnedByTargetID: d.OwnedByTargetID,
			CreatedAt: normTime(d.CreatedAt),
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Receipts)) {
		r := snap.Receipts[k]
		ep, err := checkedU64(r.Epoch, "epoch")
		if err != nil {
			return err
		}
		cpos, err := checkedU64(r.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		chooserDoc, err := canonJSONStruct(r.Chooser)
		if err != nil {
			return err
		}
		if err := putKeyed("auth_receipts", r.ReceiptID, divAuthReceiptRow{
			ReceiptID: r.ReceiptID, InstallationID: r.InstallationID, HistoryLineage: r.HistoryLineage,
			Epoch: ep, DecisionID: r.DecisionID, Rev: r.Rev, TaskID: r.BeadID,
			TaskIncarnation: r.BeadIncarnation, TargetRef: r.TargetRef, AuthDigest: r.AuthDigest,
			Disposition: r.Disposition, ChoiceTag: r.ChoiceTag, OptionID: r.OptionID,
			OptionOrTextDigest: r.OptionOrTextDigest, CommentPresent: r.CommentPresent,
			CommentText: r.CommentText, CommentDigest: r.CommentDigest,
			SuccessorTermsDigest: r.SuccessorTermsDigest, ReasonText: r.ReasonText,
			ReasonDigest: r.ReasonDigest, Chooser: chooserDoc, AuthMode: string(r.AuthMode),
			AcceptedAt: normTime(r.AcceptedAt), UseUntil: normTimePtr(r.UseUntil), CommitPos: cpos,
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.EffectSlots)) {
		x := snap.EffectSlots[k]
		child := x.ChildInstanceID
		if child == "" {
			child = authUnclaimedChildPrefix + k
		}
		useGen, err := checkedU64(x.UseGen, "use_gen")
		if err != nil {
			return err
		}
		ft, err := checkedU64(x.FenceTerm, "fence_term")
		if err != nil {
			return err
		}
		if err := putKeyed("auth_effect_slots", x.TargetID+"/"+x.SlotID, divAuthEffectSlotRow{
			TargetID: x.TargetID, SlotID: x.SlotID, ChildInstanceID: child,
			TaskID: x.BeadID, TaskIncarnation: x.BeadIncarnation, Attempt: x.Attempt,
			DecisionID: x.DecisionID, DecisionRev: x.DecisionRev, ReceiptID: x.ReceiptID,
			Kind: x.Kind, Target: x.Target, HeadSHA: x.HeadSHA, UseUntil: normTime(x.UseUntil),
			UseGen: useGen, State: string(x.State), Provenance: string(x.Provenance),
			IntentKey: x.IntentKey, Evidence: x.Evidence, FenceTerm: ft,
			SinkFenceable: x.SinkFenceable, Invalidated: x.Invalidated, InvalidReason: x.InvalidReason,
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.UsedChildInstances)) {
		if err := putKeyed("auth_used_child_instances", k, divAuthUsedChildRow{
			ChildInstanceID: k, SlotKey: snap.UsedChildInstances[k],
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Obligations)) {
		o := snap.Obligations[k]
		cpos, err := checkedU64(o.CreatedCommitPos, "created_commit_pos")
		if err != nil {
			return err
		}
		repDoc, err := canonJSONStructOrNull(o.Reporter)
		if err != nil {
			return err
		}
		if err := putKeyed("auth_obligations", o.ObligationID, divAuthObligationRow{
			ObligationID: o.ObligationID, Version: o.Version, TaskID: o.BeadID,
			TaskIncarnation: o.BeadIncarnation, Kind: o.Kind, State: string(o.State),
			Issuer: o.Issuer, TargetRef: o.TargetRef, CommandDigest: o.CommandDigest,
			EvidenceRequirement: o.EvidenceRequirement, CreatedAt: normTime(o.CreatedAt),
			CreatedCommitPos: cpos, ResolvedAt: normTimePtr(o.ResolvedAt),
			HumanReportedAt:       normTimePtr(o.HumanReportedAt),
			ReportedOutcomeDigest: o.ReportedOutcomeDigest, Reporter: repDoc,
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Challenges)) {
		c := snap.Challenges[k]
		bindingsDoc, err := canonJSONStruct(authChallengeBindings{
			DecisionID: c.DecisionID, Rev: c.Rev, AuthDigest: c.AuthDigest, TargetRef: c.TargetRef,
			Disposition: c.Disposition, ChoiceTag: c.ChoiceTag, OptionOrTextDigest: c.OptionOrTextDigest,
			CommentPresent: c.CommentPresent, CommentDigest: c.CommentDigest,
			ExpectedSuccessorTermsDigest: c.ExpectedSuccessorTermsDigest, ExpectedReasonDigest: c.ExpectedReasonDigest,
			ObligationID: c.ObligationID, ObligationVersion: c.ObligationVersion, CommandDigest: c.CommandDigest,
			ReportedOutcomeDigest: c.ReportedOutcomeDigest, HumanReportedAt: c.HumanReportedAt,
			CriteriaRev: c.CriteriaRev, CriteriaDigest: c.CriteriaDigest,
			EvaluatedDeliverableDigest: c.EvaluatedDeliverableDigest, EvaluatedEvidenceBundleDigest: c.EvaluatedEvidenceBundleDigest,
			PriorFailuresAcknowledged: c.PriorFailuresAcknowledged, PriorFailuresAcknowledgedDigest: c.PriorFailuresAcknowledgedDigest,
			DeviceID: c.DeviceID, PresentationNonce: c.PresentationNonce, PresentationExpiresAt: c.PresentationExpiresAt,
		})
		if err != nil {
			return err
		}
		if err := putKeyed("auth_challenges", c.ChallengeID, divAuthChallengeRow{
			ChallengeID: c.ChallengeID, Scope: string(c.Scope), Nonce: c.Nonce,
			ChannelMechanism: string(c.ChannelMechanism), OperatorChannelID: c.OperatorChannelID,
			IssuedAt: normTime(c.IssuedAt), ExpiresAt: normTime(c.ExpiresAt),
			InstallationID: c.InstallationID, HistoryLineage: c.HistoryLineage,
			TaskID: c.BeadID, TaskIncarnation: c.BeadIncarnation, Bindings: bindingsDoc,
			ExpectedSuccessorHex: hex.EncodeToString(c.ExpectedSuccessorTermsBytes),
			Spent:                c.Spent, SpentAt: normTimePtr(c.SpentAt),
			SpentByReceiptID: c.SpentByReceiptID, SpentByAttestationID: c.SpentByAttestationID,
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Submissions)) {
		x := snap.Submissions[k]
		if err := putKeyed("auth_submissions", x.SubmissionID, divAuthSubmissionRow{
			SubmissionID: x.SubmissionID, TaskID: x.BeadID, DecisionID: x.DecisionID,
			DecisionRev: x.DecisionRev, TargetID: x.TargetID, PrincipalID: x.PrincipalID,
			IdempotencyHash: x.IdempotencyHash, State: string(x.State), ReceiptID: x.ReceiptID,
			CreatedAt: normTime(x.CreatedAt), UpdatedAt: normTime(x.UpdatedAt),
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Deliveries)) {
		x := snap.Deliveries[k]
		if err := putKeyed("auth_deliveries", x.DeliveryID, divAuthDeliveryRow{
			DeliveryID: x.DeliveryID, TaskID: x.BeadID, DecisionID: x.DecisionID,
			ReceiptID: x.ReceiptID, TargetID: x.TargetID, RecipientID: x.RecipientID,
			State: string(x.State), NotAfter: normTimePtr(x.NotAfter), AckedAt: normTimePtr(x.AckedAt),
			ReconciliationMarker: x.ReconciliationMarker,
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Cancellations)) {
		x := snap.Cancellations[k]
		if err := putKeyed("auth_cancellations", x.CancelID, divAuthCancelRow{
			CancelID: x.CancelID, TargetKind: string(x.TargetKind), TargetID: x.TargetID,
			TaskID: x.BeadID, Incarnation: x.Incarnation, ExpectedStamp: x.ExpectedStamp,
			PrincipalID: x.PrincipalID, Reason: x.Reason, IdempotencyHash: x.IdempotencyHash,
			Disposition: x.Disposition, CreatedAt: normTime(x.CreatedAt),
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Idempotency)) {
		r := snap.Idempotency[k]
		env := authIdempotencyEnvelope{V: 1, Status: r.Status}
		if len(r.ResponseJSON) > 0 {
			s := string(r.ResponseJSON)
			env.ResponseText = &s
		}
		envDoc, err := canonJSONStruct(env)
		if err != nil {
			return err
		}
		state := "done"
		switch {
		case r.Tombstone:
			state = "tombstone"
		case r.Status == "pending":
			state = "pending"
		}
		var doneAt *time.Time
		if state == "done" {
			u := normTime(r.AcceptedAt)
			doneAt = &u
		}
		if err := putKeyed("auth_idempotency_keys", r.KeyHash, divAuthIdemRow{
			KeyHash: r.KeyHash, Lineage: r.Lineage, PrincipalID: r.PrincipalID,
			Family: r.Operation, ClientKey: r.ClientKey, RequestDigest: r.RequestDigest,
			State: state, RunID: r.RunID, RunKind: r.RunKind, Response: envDoc,
			TombstoneState: r.TombstoneState, CreatedAt: normTime(r.AcceptedAt), DoneAt: doneAt,
		}); err != nil {
			return err
		}
	}

	for _, k := range slices.Sorted(maps.Keys(snap.Outbox)) {
		x := snap.Outbox[k]
		if err := putKeyed("auth_outbox", x.OutboxID, divAuthOutboxRow{
			OutboxID: x.OutboxID, Sink: x.Sink, ObjectID: x.ObjectID, Payload: x.Payload,
			Acked: x.Acked, AckedAt: normTimePtr(x.AckedAt), CreatedAt: normTime(x.CreatedAt),
		}); err != nil {
			return err
		}
	}

	for _, e := range snap.Audit {
		cpos, err := checkedU64(e.CommitPos, "commit_pos")
		if err != nil {
			return err
		}
		if err := appendOrdered("auth_audit_log", "", divAuthAuditRow{
			CommitPos: cpos, Operation: e.Operation, Actor: e.Actor, ObjectID: e.ObjectID,
			Outcome: e.Outcome, Reason: e.Reason, RecordedAt: normTime(e.RecordedAt),
		}); err != nil {
			return err
		}
	}
	return nil
}
