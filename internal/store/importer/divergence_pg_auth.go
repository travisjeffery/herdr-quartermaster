package importer

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

func loadPGAuthSnapshotsTx(
	ctx context.Context,
	tx pgx.Tx,
	putKeyed func(domain, key string, row any) error,
	appendOrdered func(domain, group string, row any) error,
) error {
	// 1. qm_auth.installations
	if err := scanPGQuery(ctx, tx, `
		SELECT installation_id, history_lineage, epoch, mode, min_version, fence_term, commit_pos,
		       barrier_state, uncertainty_code, uncertainty_reason, continuity_proved,
		       witness_fence_term_floor, witness_time_high_water_floor, last_time_high_water, state_root
		FROM qm_auth.installations ORDER BY installation_id ASC`, func(rows pgx.Rows) error {
		var r divAuthInstallRow
		var floorAt *time.Time
		if err := rows.Scan(
			&r.InstallationID, &r.HistoryLineage, &r.Epoch, &r.Mode, &r.MinVersion, &r.FenceTerm, &r.CommitPos,
			&r.BarrierState, &r.UncertaintyCode, &r.UncertaintyReason, &r.ContinuityProved,
			&r.WitnessFenceTermFloor, &floorAt, &r.LastTimeHighWater, &r.StateRoot,
		); err != nil {
			return err
		}
		r.WitnessTimeHighWaterFloor = normTimePtr(floorAt)
		r.LastTimeHighWater = normTime(r.LastTimeHighWater)
		return putKeyed("auth_installations", r.InstallationID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.installations: %w", err)
	}

	// 2. qm_auth.commits
	if err := scanPGQuery(ctx, tx, `
		SELECT installation_id, commit_pos, fence_term, prev_state_root, new_state_root, operation, committed_at
		FROM qm_auth.commits ORDER BY installation_id ASC, commit_pos ASC`, func(rows pgx.Rows) error {
		var r divAuthCommitRow
		if err := rows.Scan(&r.InstallationID, &r.CommitPos, &r.FenceTerm, &r.PrevStateRoot, &r.NewStateRoot, &r.Operation, &r.CommittedAt); err != nil {
			return err
		}
		r.CommittedAt = normTime(r.CommittedAt)
		return putKeyed("auth_commits", fmt.Sprintf("%s#%d", r.InstallationID, r.CommitPos), r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.commits: %w", err)
	}

	// 3. qm_auth.task_authority
	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, write_stamp, recipient_incarnation, requested_criteria_json, noted_prs,
		       holds_json, active_decision_id, consecutive_fails, max_verifier_rounds,
		       verifier_failures_json, latest_verifier_pass_json
		FROM qm_auth.task_authority ORDER BY task_id ASC`, func(rows pgx.Rows) error {
		var r divAuthTaskRow
		var reqRaw, holdsRaw, failRaw, passRaw []byte
		var noted []string
		if err := rows.Scan(
			&r.TaskID, &r.WriteStamp, &r.RecipientIncarnation, &reqRaw, &noted,
			&holdsRaw, &r.ActiveDecisionID, &r.ConsecutiveFails, &r.MaxVerifierRounds,
			&failRaw, &passRaw,
		); err != nil {
			return err
		}
		var err error
		if r.RequestedCriteria, err = canonJSONRaw(reqRaw); err != nil {
			return err
		}
		if r.Holds, err = canonJSONRaw(holdsRaw); err != nil {
			return err
		}
		if r.VerifierFailures, err = canonJSONRaw(failRaw); err != nil {
			return err
		}
		if r.LatestVerifierPass, err = canonJSONRaw(passRaw); err != nil {
			return err
		}
		r.NotedPRs = nonNilStrs(noted)
		return putKeyed("auth_task_authority", r.TaskID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.task_authority: %w", err)
	}

	// 4. qm_auth.decisions
	if err := scanPGQuery(ctx, tx, `
		SELECT decision_id, rev, task_id, task_incarnation, target_ref, target_attempt, target_cancel_gen,
		       auth_digest, canonical_terms_bytes, terms_json, state, expires_at, use_ttl_seconds,
		       absolute_use_until_cap, owner_actor, recipient_id, allowed_text_mode, human_only, critical,
		       class, receipt_id, superseded_by_decision, superseded_by_rev, disposition_hold_reason,
		       owned_by_target_id, created_at
		FROM qm_auth.decisions ORDER BY decision_id ASC, rev ASC`, func(rows pgx.Rows) error {
		var r divAuthDecisionRow
		var canonBytes, termsRaw []byte
		var expAt, absCap *time.Time
		if err := rows.Scan(
			&r.DecisionID, &r.Rev, &r.TaskID, &r.TaskIncarnation, &r.TargetRef, &r.TargetAttempt, &r.TargetCancelGen,
			&r.AuthDigest, &canonBytes, &termsRaw, &r.State, &expAt, &r.UseTTLSeconds,
			&absCap, &r.OwnerActor, &r.RecipientID, &r.AllowedTextMode, &r.HumanOnly, &r.Critical,
			&r.Class, &r.ReceiptID, &r.SupersededByDecision, &r.SupersededByRev, &r.DispositionHoldReason,
			&r.OwnedByTargetID, &r.CreatedAt,
		); err != nil {
			return err
		}
		var err error
		if r.Terms, err = canonJSONRaw(termsRaw); err != nil {
			return err
		}
		r.CanonicalTermsHex = hex.EncodeToString(canonBytes)
		r.ExpiresAt = normTimePtr(expAt)
		r.AbsoluteUseUntilCap = normTimePtr(absCap)
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("auth_decisions", fmt.Sprintf("%s#%d", r.DecisionID, r.Rev), r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.decisions: %w", err)
	}

	// 5. qm_auth.receipts
	if err := scanPGQuery(ctx, tx, `
		SELECT receipt_id, installation_id, history_lineage, epoch, decision_id, rev, task_id,
		       task_incarnation, target_ref, auth_digest, disposition, choice_tag, option_id,
		       option_or_text_digest, comment_present, comment_text, comment_digest, successor_terms_digest,
		       reason_text, reason_digest, chooser_json, auth_mode, accepted_at, use_until, commit_pos
		FROM qm_auth.receipts ORDER BY receipt_id ASC`, func(rows pgx.Rows) error {
		var r divAuthReceiptRow
		var chooserRaw []byte
		var useUntil *time.Time
		if err := rows.Scan(
			&r.ReceiptID, &r.InstallationID, &r.HistoryLineage, &r.Epoch, &r.DecisionID, &r.Rev, &r.TaskID,
			&r.TaskIncarnation, &r.TargetRef, &r.AuthDigest, &r.Disposition, &r.ChoiceTag, &r.OptionID,
			&r.OptionOrTextDigest, &r.CommentPresent, &r.CommentText, &r.CommentDigest, &r.SuccessorTermsDigest,
			&r.ReasonText, &r.ReasonDigest, &chooserRaw, &r.AuthMode, &r.AcceptedAt, &useUntil, &r.CommitPos,
		); err != nil {
			return err
		}
		var err error
		if r.Chooser, err = canonJSONRaw(chooserRaw); err != nil {
			return err
		}
		r.AcceptedAt = normTime(r.AcceptedAt)
		r.UseUntil = normTimePtr(useUntil)
		return putKeyed("auth_receipts", r.ReceiptID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.receipts: %w", err)
	}

	// 6. qm_auth.targets
	if err := scanPGQuery(ctx, tx, `
		SELECT target_id, run_id, run_kind, verb, task_id, task_incarnation, attempt, cancel_gen,
		       state, terminal, canceled, parent_run_id, root_run_id, depth, slot,
		       trigger_decision_id, trigger_receipt_id, trigger_slot_id, head_sha, head_drifted,
		       effect_manifest_digest, checked_preview_digest, created_at, updated_at, finished_at
		FROM qm_auth.targets ORDER BY target_id ASC`, func(rows pgx.Rows) error {
		var r divAuthTargetRow
		var finished *time.Time
		if err := rows.Scan(
			&r.TargetID, &r.RunID, &r.RunKind, &r.Verb, &r.TaskID, &r.TaskIncarnation, &r.Attempt, &r.CancelGen,
			&r.State, &r.Terminal, &r.Canceled, &r.ParentRunID, &r.RootRunID, &r.Depth, &r.Slot,
			&r.TriggerDecisionID, &r.TriggerReceiptID, &r.TriggerSlotID, &r.HeadSHA, &r.HeadDrifted,
			&r.EffectManifestDigest, &r.CheckedPreviewDigest, &r.CreatedAt, &r.UpdatedAt, &finished,
		); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.UpdatedAt = normTime(r.UpdatedAt)
		r.FinishedAt = normTimePtr(finished)
		return putKeyed("auth_targets", r.TargetID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.targets: %w", err)
	}

	// 7. qm_auth.effect_slots
	if err := scanPGQuery(ctx, tx, `
		SELECT target_id, slot_id, child_instance_id, task_id, task_incarnation, attempt, decision_id,
		       decision_rev, receipt_id, kind, target, head_sha, use_until, use_gen, state,
		       provenance, intent_key, evidence, fence_term, sink_fenceable, invalidated, invalid_reason
		FROM qm_auth.effect_slots ORDER BY target_id ASC, slot_id ASC`, func(rows pgx.Rows) error {
		var r divAuthEffectSlotRow
		if err := rows.Scan(
			&r.TargetID, &r.SlotID, &r.ChildInstanceID, &r.TaskID, &r.TaskIncarnation, &r.Attempt, &r.DecisionID,
			&r.DecisionRev, &r.ReceiptID, &r.Kind, &r.Target, &r.HeadSHA, &r.UseUntil, &r.UseGen, &r.State,
			&r.Provenance, &r.IntentKey, &r.Evidence, &r.FenceTerm, &r.SinkFenceable, &r.Invalidated, &r.InvalidReason,
		); err != nil {
			return err
		}
		r.UseUntil = normTime(r.UseUntil)
		return putKeyed("auth_effect_slots", r.TargetID+"/"+r.SlotID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.effect_slots: %w", err)
	}

	// 8. qm_auth.used_child_instances
	if err := scanPGQuery(ctx, tx, `
		SELECT child_instance_id, slot_key
		FROM qm_auth.used_child_instances ORDER BY child_instance_id ASC`, func(rows pgx.Rows) error {
		var r divAuthUsedChildRow
		if err := rows.Scan(&r.ChildInstanceID, &r.SlotKey); err != nil {
			return err
		}
		return putKeyed("auth_used_child_instances", r.ChildInstanceID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.used_child_instances: %w", err)
	}

	// 9. qm_auth.obligations
	if err := scanPGQuery(ctx, tx, `
		SELECT obligation_id, version, task_id, task_incarnation, kind, state, issuer, target_ref,
		       command_digest, evidence_requirement, created_at, created_commit_pos, resolved_at,
		       human_reported_at, reported_outcome_digest, reporter_json
		FROM qm_auth.obligations ORDER BY obligation_id ASC`, func(rows pgx.Rows) error {
		var r divAuthObligationRow
		var resAt, repAt *time.Time
		var repRaw []byte
		if err := rows.Scan(
			&r.ObligationID, &r.Version, &r.TaskID, &r.TaskIncarnation, &r.Kind, &r.State, &r.Issuer, &r.TargetRef,
			&r.CommandDigest, &r.EvidenceRequirement, &r.CreatedAt, &r.CreatedCommitPos, &resAt,
			&repAt, &r.ReportedOutcomeDigest, &repRaw,
		); err != nil {
			return err
		}
		var err error
		if r.Reporter, err = canonJSONRaw(repRaw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.ResolvedAt = normTimePtr(resAt)
		r.HumanReportedAt = normTimePtr(repAt)
		return putKeyed("auth_obligations", r.ObligationID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.obligations: %w", err)
	}

	// 10. qm_auth.challenges
	if err := scanPGQuery(ctx, tx, `
		SELECT challenge_id, scope, nonce, channel_mechanism, operator_channel_id, issued_at, expires_at,
		       installation_id, history_lineage, task_id, task_incarnation, bindings_json,
		       expected_successor_terms_bytes, spent, spent_at, spent_by_receipt_id, spent_by_attestation_id
		FROM qm_auth.challenges ORDER BY challenge_id ASC`, func(rows pgx.Rows) error {
		var r divAuthChallengeRow
		var bindRaw, succBytes []byte
		var spentAt *time.Time
		if err := rows.Scan(
			&r.ChallengeID, &r.Scope, &r.Nonce, &r.ChannelMechanism, &r.OperatorChannelID, &r.IssuedAt, &r.ExpiresAt,
			&r.InstallationID, &r.HistoryLineage, &r.TaskID, &r.TaskIncarnation, &bindRaw,
			&succBytes, &r.Spent, &spentAt, &r.SpentByReceiptID, &r.SpentByAttestationID,
		); err != nil {
			return err
		}
		var err error
		if r.Bindings, err = canonJSONRaw(bindRaw); err != nil {
			return err
		}
		r.ExpectedSuccessorHex = hex.EncodeToString(succBytes)
		r.IssuedAt = normTime(r.IssuedAt)
		r.ExpiresAt = normTime(r.ExpiresAt)
		r.SpentAt = normTimePtr(spentAt)
		return putKeyed("auth_challenges", r.ChallengeID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.challenges: %w", err)
	}

	// 11. qm_auth.submissions
	if err := scanPGQuery(ctx, tx, `
		SELECT submission_id, task_id, decision_id, decision_rev, target_id, principal_id,
		       idempotency_hash, state, receipt_id, created_at, updated_at
		FROM qm_auth.submissions ORDER BY submission_id ASC`, func(rows pgx.Rows) error {
		var r divAuthSubmissionRow
		if err := rows.Scan(
			&r.SubmissionID, &r.TaskID, &r.DecisionID, &r.DecisionRev, &r.TargetID, &r.PrincipalID,
			&r.IdempotencyHash, &r.State, &r.ReceiptID, &r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.UpdatedAt = normTime(r.UpdatedAt)
		return putKeyed("auth_submissions", r.SubmissionID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.submissions: %w", err)
	}

	// 12. qm_auth.deliveries
	if err := scanPGQuery(ctx, tx, `
		SELECT delivery_id, task_id, decision_id, receipt_id, target_id, recipient_id, state,
		       not_after, acked_at, reconciliation_marker
		FROM qm_auth.deliveries ORDER BY delivery_id ASC`, func(rows pgx.Rows) error {
		var r divAuthDeliveryRow
		var notAfter, ackedAt *time.Time
		if err := rows.Scan(
			&r.DeliveryID, &r.TaskID, &r.DecisionID, &r.ReceiptID, &r.TargetID, &r.RecipientID, &r.State,
			&notAfter, &ackedAt, &r.ReconciliationMarker,
		); err != nil {
			return err
		}
		r.NotAfter = normTimePtr(notAfter)
		r.AckedAt = normTimePtr(ackedAt)
		return putKeyed("auth_deliveries", r.DeliveryID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.deliveries: %w", err)
	}

	// 13. qm_auth.cancellations
	if err := scanPGQuery(ctx, tx, `
		SELECT cancel_id, target_kind, target_id, task_id, incarnation, expected_stamp, principal_id,
		       reason, idempotency_hash, disposition, created_at
		FROM qm_auth.cancellations ORDER BY cancel_id ASC`, func(rows pgx.Rows) error {
		var r divAuthCancelRow
		if err := rows.Scan(
			&r.CancelID, &r.TargetKind, &r.TargetID, &r.TaskID, &r.Incarnation, &r.ExpectedStamp, &r.PrincipalID,
			&r.Reason, &r.IdempotencyHash, &r.Disposition, &r.CreatedAt,
		); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("auth_cancellations", r.CancelID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.cancellations: %w", err)
	}

	// 14. qm_auth.idempotency_keys
	if err := scanPGQuery(ctx, tx, `
		SELECT key_hash, lineage, principal_id, family, client_key, request_digest, state,
		       run_id, run_kind, response_json, tombstone_state, created_at, done_at
		FROM qm_auth.idempotency_keys ORDER BY key_hash ASC`, func(rows pgx.Rows) error {
		var r divAuthIdemRow
		var respRaw []byte
		var doneAt *time.Time
		if err := rows.Scan(
			&r.KeyHash, &r.Lineage, &r.PrincipalID, &r.Family, &r.ClientKey, &r.RequestDigest, &r.State,
			&r.RunID, &r.RunKind, &respRaw, &r.TombstoneState, &r.CreatedAt, &doneAt,
		); err != nil {
			return err
		}
		var err error
		if r.Response, err = canonJSONRaw(respRaw); err != nil {
			return err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.DoneAt = normTimePtr(doneAt)
		return putKeyed("auth_idempotency_keys", r.KeyHash, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.idempotency_keys: %w", err)
	}

	// 15. qm_auth.close_proofs
	if err := scanPGQuery(ctx, tx, `
		SELECT task_id, task_incarnation, close_mode, eval_state, commit_pos, fence_term,
		       criteria_rev, criteria_digest, verifier_status, helper_artifact_sha256, proof_json
		FROM qm_auth.close_proofs ORDER BY task_id ASC, task_incarnation ASC, id ASC`, func(rows pgx.Rows) error {
		var r divAuthCloseProofRow
		var proofRaw []byte
		if err := rows.Scan(
			&r.TaskID, &r.TaskIncarnation, &r.CloseMode, &r.EvalState, &r.CommitPos, &r.FenceTerm,
			&r.CriteriaRev, &r.CriteriaDigest, &r.VerifierStatus, &r.HelperArtifactSHA256, &proofRaw,
		); err != nil {
			return err
		}
		var err error
		if r.Proof, err = canonJSONRaw(proofRaw); err != nil {
			return err
		}
		return appendOrdered("auth_close_proofs", fmt.Sprintf("%s#%d", r.TaskID, r.TaskIncarnation), r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.close_proofs: %w", err)
	}

	// 16. qm_auth.verifier_verdicts
	if err := scanPGQuery(ctx, tx, `
		SELECT verdict_id, task_id, task_incarnation, round, outcome, backend,
		       evidence_bundle_digest, verifier_context_digest, verdict_json, evaluated_at, freshness_until
		FROM qm_auth.verifier_verdicts ORDER BY verdict_id ASC`, func(rows pgx.Rows) error {
		var r divAuthVerdictRow
		var vRaw []byte
		if err := rows.Scan(
			&r.VerdictID, &r.TaskID, &r.TaskIncarnation, &r.Round, &r.Outcome, &r.Backend,
			&r.EvidenceBundleDigest, &r.VerifierContextDigest, &vRaw, &r.EvaluatedAt, &r.FreshnessUntil,
		); err != nil {
			return err
		}
		var err error
		if r.Verdict, err = canonJSONRaw(vRaw); err != nil {
			return err
		}
		r.EvaluatedAt = normTime(r.EvaluatedAt)
		r.FreshnessUntil = normTime(r.FreshnessUntil)
		return putKeyed("auth_verifier_verdicts", r.VerdictID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.verifier_verdicts: %w", err)
	}

	// 17. qm_auth.audit_log
	if err := scanPGQuery(ctx, tx, `
		SELECT commit_pos, operation, actor, object_id, outcome, reason, recorded_at
		FROM qm_auth.audit_log ORDER BY id ASC`, func(rows pgx.Rows) error {
		var r divAuthAuditRow
		if err := rows.Scan(&r.CommitPos, &r.Operation, &r.Actor, &r.ObjectID, &r.Outcome, &r.Reason, &r.RecordedAt); err != nil {
			return err
		}
		r.RecordedAt = normTime(r.RecordedAt)
		return appendOrdered("auth_audit_log", "", r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.audit_log: %w", err)
	}

	// 18. qm_auth.outbox
	if err := scanPGQuery(ctx, tx, `
		SELECT outbox_id, sink, object_id, payload, acked, acked_at, created_at
		FROM qm_auth.outbox ORDER BY outbox_id ASC`, func(rows pgx.Rows) error {
		var r divAuthOutboxRow
		var ackedAt *time.Time
		if err := rows.Scan(&r.OutboxID, &r.Sink, &r.ObjectID, &r.Payload, &r.Acked, &ackedAt, &r.CreatedAt); err != nil {
			return err
		}
		r.AckedAt = normTimePtr(ackedAt)
		r.CreatedAt = normTime(r.CreatedAt)
		return putKeyed("auth_outbox", r.OutboxID, r)
	}); err != nil {
		return fmt.Errorf("load qm_auth.outbox: %w", err)
	}
	return nil
}
