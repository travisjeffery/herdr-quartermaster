package waitauthority

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// SubmitRun (Immutable Nested Admission Pair G0a / G0b + D1 Option 2 Refusal)

type SubmitRunRequest struct {
	FenceTerm        uint64
	Ingress          IngressContext
	PrincipalRevoked bool
	IdempotencyKey   string
	RunKind          string // "goal" | "verb"
	Verb             string // "MERGE" | "DISPATCH" | "CLOSE" | "ANSWER" | ""
	Argv             []string
	BeadID           string
	ParentRunID      string
	Slot             string
	HeadSHA          string
	RequestDigest    string
	RunIDHint        string // optional deterministic test hint
}

// rejectRemoteHumanOnlyIngress blocks restricted remote/tap human-only carriers
// (MechTap, MechOperatorDevice, or any RemoteDeviceID) from invoking internal
// coordinator or non-human-only operations.
func rejectRemoteHumanOnlyIngress(ingress IngressContext, reason string) *ProtocolError {
	if ingress.IngressMechanism == MechTap || ingress.IngressMechanism == MechOperatorDevice || ingress.RemoteDeviceID != "" {
		return GenericNotAuthorizedError(reason)
	}
	return nil
}

func (e *Engine) SubmitRun(ctx context.Context, req SubmitRunRequest) (*AdmissionEnvelope, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	// Auth first (including live revocation check on replay!).
	if !req.Ingress.Authenticated || req.PrincipalRevoked {
		return nil, GenericNotAuthorizedError("unauthenticated_or_revoked")
	}
	// Tap/T2b and B2 operator_device cannot submit runs.
	if perr := rejectRemoteHumanOnlyIngress(req.Ingress, "tap_cannot_submit_run"); perr != nil {
		return nil, perr
	}

	// Permanent 400 on ANSWER verb (including whitespace-padded) or arbitrary argv.
	trimmedVerb := strings.TrimSpace(req.Verb)
	if strings.EqualFold(trimmedVerb, "ANSWER") {
		return nil, newOrderedError(
			CodeInvalidRequest,
			"Verb ANSWER is permanently forbidden on run submission; use decision.answer.",
			detailField{Key: "redirect_operation", Val: "decision.answer"},
		)
	}
	if len(req.Argv) > 0 {
		return nil, NewError(CodeInvalidRequest, map[string]any{
			"reason": "arbitrary_argv_forbidden",
		}, "Arbitrary argv/shell commands are permanently forbidden.")
	}
	if req.IdempotencyKey == "" {
		return nil, NewError(CodeInvalidRequest, map[string]any{
			"reason": "missing_idempotency_key",
		}, "idempotency_key is required.")
	}
	if req.RunKind != "goal" && req.RunKind != "verb" {
		return nil, NewError(CodeInvalidRequest, map[string]any{
			"reason": "invalid_run_kind",
		}, "run_kind must be goal or verb.")
	}

	// Check STOPPED barrier before any authoritative admission or refusal.
	if perr := e.checkBarrierActive(ctx); perr != nil {
		return nil, perr
	}

	// Unconditional fail-closed delegated CLOSE refusal under D1 Option 2 (G4a),
	// including whitespace-padded variants.
	if strings.EqualFold(trimmedVerb, "CLOSE") {
		taskState := BeadStatusOpen
		if req.BeadID != "" {
			_ = e.store.RunTx(ctx, func(tx StoreTx) error {
				if b, ok := tx.GetBead(req.BeadID); ok {
					taskState = b.Status
				}
				return nil
			})
		}
		return nil, NewDelegatedCloseDisabledError(taskState)
	}

	// Enforce closed verb allowlist (reject empty, padded, or unknown verbs).
	canonicalVerb := ""
	switch req.RunKind {
	case "verb":
		if req.Verb != trimmedVerb || trimmedVerb == "" {
			return nil, NewError(CodeInvalidRequest, map[string]any{
				"reason": "invalid_verb",
				"verb":   req.Verb,
			}, "run_kind=verb requires a non-empty, unpadded allowed verb.")
		}
		switch strings.ToUpper(trimmedVerb) {
		case "MERGE", "DISPATCH", "RESUME", "WORKFLOW":
			canonicalVerb = strings.ToUpper(trimmedVerb)
		default:
			return nil, NewError(CodeInvalidRequest, map[string]any{
				"reason": "invalid_verb",
				"verb":   req.Verb,
			}, "Unsupported run verb %q.", req.Verb)
		}
	case "goal":
		if trimmedVerb != "" {
			return nil, NewError(CodeInvalidRequest, map[string]any{
				"reason": "verb_forbidden_for_goal",
				"verb":   req.Verb,
			}, "run_kind=goal forbids verb %q.", req.Verb)
		}
	}

	reqDigest := req.RequestDigest
	if reqDigest == "" {
		canon, _ := CanonicalJSONUTF8(map[string]any{
			"bead_id":       req.BeadID,
			"head_sha":      req.HeadSHA,
			"parent_run_id": req.ParentRunID,
			"run_kind":      req.RunKind,
			"slot":          req.Slot,
			"verb":          canonicalVerb,
		})
		reqDigest = SHA256Digest(canon)
	}

	var (
		env           *AdmissionEnvelope
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		meta := tx.Meta()
		keyHash := HashIdempotencyKey(meta.HistoryLineage, req.Ingress.PrincipalID, "run.submit", req.IdempotencyKey)

		if existing, ok := tx.GetIdempotency(keyHash); ok {
			if existing.RequestDigest != reqDigest {
				outErr = NewError(CodeKeyConflict, map[string]any{
					"idempotency_key": req.IdempotencyKey,
					"operation":       "run.submit",
				}, "Idempotency key %q was already used with a different canonical payload.", req.IdempotencyKey)
				return outErr
			}
			// Exact-key replay: return immutable original Admission with deduped=true!
			var orig AdmissionEnvelope
			if err := json.Unmarshal(existing.ResponseJSON, &orig); err != nil {
				outErr = NewStoppedBarrierError()
				return outErr
			}
			orig.Admission.Deduped = true
			env = &orig
			return nil
		}

		runID := req.RunIDHint
		if runID == "" {
			runID = e.nextRunID()
		}
		if !ValidateRunID(runID) {
			outErr = NewError(CodeInvalidRequest, nil, "invalid run_id %q", runID)
			return outErr
		}

		// Validate lineage tree consistency if parent_run_id is provided.
		var rootRunID string
		depth := 0
		if req.ParentRunID != "" {
			parent, ok := tx.GetTarget(req.ParentRunID)
			if !ok {
				outErr = NewError(CodeNotFound, nil, "parent run %q not found", req.ParentRunID)
				return outErr
			}
			if parent.Canceled || parent.Terminal {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":        "parent_target_canceled_or_terminal",
					"parent_run_id": parent.RunID,
					"state":         string(parent.State),
				}, "Parent run %s is canceled or terminal (%s).", parent.RunID, parent.State)
				return outErr
			}
			if parent.RunID == runID {
				outErr = NewError(CodeInvalidRequest, nil, "lineage cycle detected")
				return outErr
			}
			depth = parent.Depth + 1
			if depth > 4 {
				outErr = NewError(CodeInvalidRequest, nil, "lineage depth exceeds maximum 4")
				return outErr
			}
			if depth == 1 {
				rootRunID = parent.RunID
			} else {
				rootRunID = parent.RootRunID
			}
		}

		beadInc := 1
		if req.BeadID != "" {
			if b, ok := tx.GetBead(req.BeadID); ok {
				beadInc = b.Incarnation
			}
		}

		target := &TargetRecord{
			TargetID:        runID,
			RunID:           runID,
			RunKind:         req.RunKind,
			Verb:            canonicalVerb,
			BeadID:          req.BeadID,
			BeadIncarnation: beadInc,
			Attempt:         1,
			CancelGen:       1,
			State:           RunStateQueued,
			ParentRunID:     req.ParentRunID,
			RootRunID:       rootRunID,
			Depth:           depth,
			Slot:            req.Slot,
			HeadSHA:         req.HeadSHA,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		tx.PutTarget(target)

		sub := &SubmissionRecord{
			SubmissionID:    "sub-" + keyHash[:12],
			BeadID:          req.BeadID,
			TargetID:        target.TargetID,
			PrincipalID:     req.Ingress.PrincipalID,
			IdempotencyHash: keyHash,
			State:           SubmissionAccepted,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		tx.PutSubmission(sub)

		admitted := AdmissionEnvelope{
			V:              ProtocolVersion,
			Kind:           "admission",
			Op:             "run.submit",
			AuthorityGrade: AuthorityGradeAuthoritativeV2,
			Admission: AdmissionBody{
				Status:         "accepted",
				RunID:          runID,
				RunKind:        req.RunKind,
				IdempotencyKey: req.IdempotencyKey,
				AcceptedAt:     now.Format(time.RFC3339),
				Deduped:        false,
			},
		}
		rawResp, err := marshalNoEscape(admitted)
		if err != nil {
			outErr = NewStoppedBarrierError()
			return outErr
		}
		tx.PutIdempotency(&IdempotencyRecord{
			KeyHash:       keyHash,
			Lineage:       meta.HistoryLineage,
			PrincipalID:   req.Ingress.PrincipalID,
			Operation:     "run.submit",
			ClientKey:     req.IdempotencyKey,
			RequestDigest: reqDigest,
			Status:        "accepted",
			RunID:         runID,
			RunKind:       req.RunKind,
			AcceptedAt:    now,
			ResponseJSON:  rawResp,
		})
		tx.AppendAudit(AuditEntry{
			CommitPos:  meta.CommitPos + 1,
			Operation:  "run.submit",
			Actor:      req.Ingress.PrincipalID,
			ObjectID:   runID,
			Outcome:    "accepted",
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "run.submit", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		env = &admitted
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return env, nil
}

// ---------------------------------------------------------------------------
// PublishDecision & ReopenBead

type PublishDecisionRequest struct {
	FenceTerm           uint64
	Ingress             IngressContext
	DecisionID          string
	Rev                 int
	BeadID              string
	TargetRef           string
	TargetAttempt       int
	OwnedByTargetID     string
	AuthDigest          string
	CanonicalTermsBytes []byte
	Terms               *DecisionTermsV1
	ExpiresAt           *time.Time
	UseTTLSeconds       *int64
	AbsoluteUseUntilCap *time.Time
	OwnerActor          string
	RecipientID         string
	AllowedTextMode     string
	HumanOnly           bool
	Critical            bool
	Class               int
}

func (e *Engine) PublishDecision(ctx context.Context, req PublishDecisionRequest) (*DecisionRecord, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}
	if perr := rejectRemoteHumanOnlyIngress(req.Ingress, "remote_carrier_cannot_publish_decision"); perr != nil {
		return nil, perr
	}
	if !ValidateDecisionID(req.DecisionID) {
		return nil, NewError(CodeInvalidRequest, nil, "decision_id %q must match ^dec-[0-9a-f]{12}$", req.DecisionID)
	}
	if req.Rev < 1 {
		req.Rev = 1
	}

	var (
		created       *DecisionRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		bead, ok := tx.GetBead(req.BeadID)
		if !ok {
			outErr = NewError(CodeNotFound, nil, "bead %q not found", req.BeadID)
			return outErr
		}
		if !IsActiveStatus(bead.Status) {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":     "bead_not_active",
				"task_state": string(bead.Status),
				"bead":       bead.BeadID,
			}, "Cannot publish OPEN decision on non-active bead %s (status=%s).", bead.BeadID, bead.Status)
			return outErr
		}
		if _, exists := tx.GetDecision(req.DecisionID, req.Rev); exists {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":      "decision_already_exists",
				"decision_id": req.DecisionID,
				"rev":         req.Rev,
			}, "Decision %s@%d already exists; refusing to overwrite historical record.", req.DecisionID, req.Rev)
			return outErr
		}
		// Enforce at most one OPEN decision per bead!
		for _, existing := range tx.ListDecisionsForBead(req.BeadID) {
			if existing.State == DecisionOpen {
				outErr = NewError(CodeDecisionAlreadyOpen, map[string]any{
					"bead":             req.BeadID,
					"open_decision_id": existing.DecisionID,
					"open_rev":         existing.Rev,
				}, "Bead %s already has OPEN decision %s@%d.", req.BeadID, existing.DecisionID, existing.Rev)
				return outErr
			}
		}

		// Parse/validate terms if raw bytes supplied; always persist canonical bytes.
		authDigest := req.AuthDigest
		terms := req.Terms
		var canonTermsBytes []byte
		if len(req.CanonicalTermsBytes) > 0 {
			m, canon, perr := ParseAndValidateDecisionTermsV1(req.CanonicalTermsBytes)
			if perr != nil {
				outErr = perr
				return perr
			}
			terms = m
			canonTermsBytes = append([]byte(nil), canon...)
			computed := SHA256Digest(canon)
			if authDigest != "" && authDigest != computed {
				outErr = NewError(CodeInvalidRequest, map[string]any{
					"reason": "conflicting_prefilled_digest",
				}, "Prefilled auth_digest does not match canonical terms digest.")
				return outErr
			}
			authDigest = computed
		}

		// Validate decision_terms_v1 linkage against installation, bead, and target bindings.
		meta := tx.Meta()
		if terms != nil {
			if terms.InstallationID != meta.InstallationID || terms.HistoryLineage != meta.HistoryLineage {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason": "terms_installation_lineage_mismatch",
				}, "Decision terms installation_id/history_lineage does not match this installation.")
				return outErr
			}
			if terms.BeadID != bead.BeadID || int(terms.BeadIncarnation) != bead.Incarnation {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason": "terms_bead_mismatch",
				}, "Decision terms bead (%s#%d) does not match target bead (%s#%d).", terms.BeadID, terms.BeadIncarnation, bead.BeadID, bead.Incarnation)
				return outErr
			}
			if req.TargetRef != "" && terms.TargetBinding.TargetRef != "" && req.TargetRef != terms.TargetBinding.TargetRef {
				outErr = NewError(CodeInvalidRequest, map[string]any{
					"reason":          "conflicting_target_ref",
					"request_target":  req.TargetRef,
					"manifest_target": terms.TargetBinding.TargetRef,
				}, "Request target_ref %q conflicts with manifest target_ref %q.", req.TargetRef, terms.TargetBinding.TargetRef)
				return outErr
			}
		}

		// Derive and enforce authoritative policy/binding/deadline fields from terms
		// so weak caller flags can never downgrade human_only, critical, operator_only,
		// class floors, allowed_text_mode, target_attempt, or deadlines.
		targetRef := req.TargetRef
		targetAttempt := max(1, req.TargetAttempt)
		expiresAt := normalizeStoredTimePtr(req.ExpiresAt)
		useTTL := req.UseTTLSeconds
		absCap := normalizeStoredTimePtr(req.AbsoluteUseUntilCap)
		ownerActor := req.OwnerActor
		recipientID := req.RecipientID
		allowedTextMode := req.AllowedTextMode
		humanOnly := req.HumanOnly
		critical := req.Critical
		class := req.Class
		if terms != nil {
			if terms.Policy.HumanOnly || terms.ActorBinding.ChannelScope == "operator_only" {
				humanOnly = true
			}
			if terms.Policy.Critical {
				critical = true
			}
			class = max(class, max(int(terms.ClassAndCounts.StatedClass), int(terms.ClassAndCounts.ComputedFloorClass)))
			if terms.AllowedTextMode != "" {
				allowedTextMode = terms.AllowedTextMode
			}
			if terms.TargetBinding.TargetAttempt > 0 {
				targetAttempt = int(terms.TargetBinding.TargetAttempt)
			}
			if terms.TargetBinding.TargetRef != "" {
				targetRef = terms.TargetBinding.TargetRef
			}
			if ownerActor == "" {
				ownerActor = terms.ActorBinding.OwnerActor
			}
			if recipientID == "" && terms.ActorBinding.RecipientID != nil {
				recipientID = *terms.ActorBinding.RecipientID
			}
			if terms.Deadlines.AnswerBy != nil {
				if parsed, err := ParseRFC3339UTC(*terms.Deadlines.AnswerBy); err == nil {
					parsed = normalizeStoredTime(parsed)
					expiresAt = &parsed
				}
			}
			if terms.Deadlines.UseTTLSeconds != nil {
				v := *terms.Deadlines.UseTTLSeconds
				useTTL = &v
			}
			if terms.Deadlines.AbsoluteUseUntilCap != nil {
				if parsed, err := ParseRFC3339UTC(*terms.Deadlines.AbsoluteUseUntilCap); err == nil {
					parsed = normalizeStoredTime(parsed)
					absCap = &parsed
				}
			}
		}

		ownedTargetID := req.OwnedByTargetID
		var targetCancelGen uint64
		if ownedTargetID != "" {
			tr, ok := tx.GetTarget(ownedTargetID)
			if !ok {
				outErr = NewError(CodeNotFound, nil, "owning target %q not found", ownedTargetID)
				return outErr
			}
			if tr.BeadID != "" && tr.BeadID != bead.BeadID {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":      "target_bead_mismatch",
					"target_id":   tr.TargetID,
					"target_bead": tr.BeadID,
					"bead":        bead.BeadID,
				}, "Owning target %s belongs to bead %s, not %s.", tr.TargetID, tr.BeadID, bead.BeadID)
				return outErr
			}
			if terms != nil && terms.TargetBinding.TargetRef != "" &&
				terms.TargetBinding.TargetRef != tr.TargetID && terms.TargetBinding.TargetRef != tr.RunID {
				outErr = NewError(CodeInvalidRequest, map[string]any{
					"reason":          "conflicting_owning_target",
					"owning_target":   ownedTargetID,
					"manifest_target": terms.TargetBinding.TargetRef,
				}, "Owning target %q conflicts with manifest target_ref %q.", ownedTargetID, terms.TargetBinding.TargetRef)
				return outErr
			}
			if targetRef != "" && targetRef != tr.TargetID && targetRef != tr.RunID {
				outErr = NewError(CodeInvalidRequest, map[string]any{
					"reason":        "conflicting_owning_target",
					"owning_target": ownedTargetID,
					"target_ref":    targetRef,
				}, "Owning target %q conflicts with target_ref %q.", ownedTargetID, targetRef)
				return outErr
			}
			if tr.Canceled || tr.Terminal {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":    "owning_target_canceled",
					"target_id": tr.TargetID,
					"state":     string(tr.State),
				}, "Cannot publish decision for canceled or terminal owning target %s.", tr.TargetID)
				return outErr
			}
			targetCancelGen = tr.CancelGen
		} else if targetRef != "" {
			if tr, ok := tx.GetTarget(targetRef); ok {
				if tr.BeadID != "" && tr.BeadID != bead.BeadID {
					outErr = NewError(CodeInvalidTransition, map[string]any{
						"reason":      "target_bead_mismatch",
						"target_id":   tr.TargetID,
						"target_bead": tr.BeadID,
						"bead":        bead.BeadID,
					}, "Target %s belongs to bead %s, not %s.", tr.TargetID, tr.BeadID, bead.BeadID)
					return outErr
				}
				if tr.Canceled || tr.Terminal {
					outErr = NewError(CodeInvalidTransition, map[string]any{
						"reason":    "owning_target_canceled",
						"target_id": tr.TargetID,
						"state":     string(tr.State),
					}, "Cannot publish decision for canceled or terminal target %s.", tr.TargetID)
					return outErr
				}
				targetCancelGen = tr.CancelGen
			}
		}

		dec := &DecisionRecord{
			DecisionID:          req.DecisionID,
			Rev:                 req.Rev,
			BeadID:              bead.BeadID,
			BeadIncarnation:     bead.Incarnation,
			TargetRef:           targetRef,
			TargetAttempt:       targetAttempt,
			TargetCancelGen:     targetCancelGen,
			AuthDigest:          authDigest,
			CanonicalTermsBytes: canonTermsBytes,
			Terms:               terms,
			State:               DecisionOpen,
			ExpiresAt:           expiresAt,
			UseTTLSeconds:       useTTL,
			AbsoluteUseUntilCap: absCap,
			CreatedAt:           now,
			OwnerActor:          ownerActor,
			RecipientID:         recipientID,
			AllowedTextMode:     allowedTextMode,
			HumanOnly:           humanOnly,
			Critical:            critical,
			Class:               class,
			OwnedByTargetID:     req.OwnedByTargetID,
		}
		tx.PutDecision(dec)
		bead.WaitGen++
		bead.ActiveDecisionID = dec.DecisionID
		tx.PutBead(bead)

		tx.AppendAudit(AuditEntry{
			CommitPos:  tx.Meta().CommitPos + 1,
			Operation:  "decision.publish",
			Actor:      req.Ingress.PrincipalID,
			ObjectID:   DecisionKey(dec.DecisionID, dec.Rev),
			Outcome:    "open",
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "decision.publish", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *dec
		created = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return created, nil
}

type ReopenBeadRequest struct {
	FenceTerm uint64
	Ingress   IngressContext
	BeadID    string
	NewStatus BeadStatus
	Reason    string
}

// ReopenBead increments bead.Incarnation monotonically (A -> B -> A yields 3
// incarnations), invalidates outstanding effect slots so prior approvals never
// spring back, and preserves verifier failure history and round caps.
func (e *Engine) ReopenBead(ctx context.Context, req ReopenBeadRequest) (*BeadRecord, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}
	if perr := rejectRemoteHumanOnlyIngress(req.Ingress, "remote_carrier_cannot_reopen_bead"); perr != nil {
		return nil, perr
	}
	if req.NewStatus == "" {
		req.NewStatus = BeadStatusOpen
	}
	if !IsActiveStatus(req.NewStatus) {
		return nil, NewError(CodeInvalidRequest, map[string]any{
			"reason":     "invalid_reopen_status",
			"new_status": string(req.NewStatus),
		}, "ReopenBead new_status %q must be an active non-closed status (open, in_progress, blocked, needs_me, paused).", req.NewStatus)
	}

	var (
		updated       *BeadRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		bead, ok := tx.GetBead(req.BeadID)
		if !ok {
			outErr = NewError(CodeNotFound, nil, "bead %q not found", req.BeadID)
			return outErr
		}
		bead.Incarnation++
		bead.Status = req.NewStatus
		bead.ClosedAt = nil
		bead.ActiveDecisionID = ""
		bead.LatestVerifierPass = nil
		// Terminalize any OPEN decisions from the prior incarnation so the
		// reopened bead cannot deadlock on DecisionOpen / incarnation drift.
		for _, dec := range tx.ListDecisionsForBead(bead.BeadID) {
			if dec.State == DecisionOpen {
				dec.State = DecisionTargetCanceled
				dec.DispositionHoldReason = "bead_reopened:" + req.Reason
				tx.PutDecision(dec)
			}
		}
		// Invalidate all non-terminal effect slots on reopen; old approvals never spring back.
		for _, slot := range tx.ListEffectSlotsForBead(bead.BeadID) {
			if slot.State == EffectPlanned || slot.State == EffectQueued {
				slot.State = EffectSuppressed
				slot.Invalidated = true
				slot.InvalidReason = "bead_reopened"
				tx.PutEffectSlot(slot)
			}
		}
		tx.PutBead(bead)
		tx.AppendAudit(AuditEntry{
			CommitPos:  tx.Meta().CommitPos + 1,
			Operation:  "bead.reopen",
			Actor:      req.Ingress.PrincipalID,
			ObjectID:   bead.BeadID,
			Outcome:    fmt.Sprintf("incarnation=%d", bead.Incarnation),
			Reason:     req.Reason,
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "bead.reopen", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *bead
		updated = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return updated, nil
}

// ---------------------------------------------------------------------------
// CommitAgentChoice (Dial-Governed Ordinary Agent Choice, Cleanly Separate From Human-Only)

type CommitAgentChoiceRequest struct {
	FenceTerm             uint64
	Ingress               IngressContext
	AgentName             string
	DecisionID            string
	Rev                   int
	OptionID              string
	StatedClass           int
	AutonomyLevel         int
	SubmissionID          string // optional pending S to race against cancel(S)
	ReceiptIDHint         string
	AdditionalUseCeilings []time.Time
}

// CommitAgentChoice handles ordinary structured agent choices under the autonomy
// dial (class <= 7, class <= level, non-critical, non-human-only, enumerated
// option only, zero pending RUN:, attestation.level == "agent").
func (e *Engine) CommitAgentChoice(ctx context.Context, req CommitAgentChoiceRequest) (*ReceiptRecord, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}
	if perr := rejectRemoteHumanOnlyIngress(req.Ingress, "remote_carrier_cannot_commit_agent_choice"); perr != nil {
		return nil, perr
	}
	if !ValidateOptionID(req.OptionID) {
		return nil, NewError(CodeInvalidOption, nil, "agent choice requires a valid enumerated option_id")
	}

	var (
		rcpt          *ReceiptRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}

		// If tied to pending submission S, S MUST still be PENDING in the winning tx.
		var sub *SubmissionRecord
		if req.SubmissionID != "" {
			var ok bool
			sub, ok = tx.GetSubmission(req.SubmissionID)
			if !ok {
				outErr = NewError(CodeNotFound, nil, "submission %q not found", req.SubmissionID)
				return outErr
			}
			if sub.State == SubmissionCanceled {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":        "submission_canceled",
					"submission_id": sub.SubmissionID,
					"receipt_count": 0,
				}, "Submission %s was already canceled; zero receipts committed.", sub.SubmissionID)
				return outErr
			}
			if sub.State != SubmissionPending {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason": "submission_not_pending",
				}, "Submission %s is %s.", sub.SubmissionID, sub.State)
				return outErr
			}
		}

		dec, ok := tx.GetDecision(req.DecisionID, req.Rev)
		if !ok {
			outErr = NewError(CodeNotFound, nil, "decision %s@%d not found", req.DecisionID, req.Rev)
			return outErr
		}
		if dec.State != DecisionOpen {
			code := CodeDecisionNotOpen
			if dec.State == DecisionAnswered {
				code = CodeAlreadyAnswered
			}
			outErr = NewError(code, map[string]any{
				"decision_id":    dec.DecisionID,
				"rev":            dec.Rev,
				"decision_state": string(dec.State),
			}, "Decision %s@%d is %s.", dec.DecisionID, dec.Rev, dec.State)
			return outErr
		}
		isHumanOnly := dec.HumanOnly
		isCritical := dec.Critical
		if dec.Terms != nil {
			if dec.Terms.Policy.HumanOnly || dec.Terms.ActorBinding.ChannelScope == "operator_only" {
				isHumanOnly = true
			}
			if dec.Terms.Policy.Critical {
				isCritical = true
			}
		}
		if isHumanOnly || isCritical {
			outErr = NewError(CodeNotAuthorized, map[string]any{
				"reason": "human_only_decision_requires_operator_capability",
			}, "Agent dial cannot answer human-only, operator-only, or critical decisions.")
			return outErr
		}
		bead, beadOK := tx.GetBead(dec.BeadID)
		if !beadOK || bead.Incarnation != dec.BeadIncarnation {
			outErr = NewError(CodeDecisionRevised, map[string]any{
				"decision_id":           dec.DecisionID,
				"rev":                   dec.Rev,
				"authorization_changed": false,
			}, "Decision %s@%d is stale for current bead incarnation.", dec.DecisionID, dec.Rev)
			return outErr
		}
		if !IsActiveStatus(bead.Status) {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":     "bead_not_active",
				"task_state": string(bead.Status),
				"bead":       bead.BeadID,
			}, "Cannot answer %s@%d on non-active bead %s (status=%s).", dec.DecisionID, dec.Rev, bead.BeadID, bead.Status)
			return outErr
		}
		if sub != nil && (sub.BeadID != dec.BeadID || (sub.DecisionID != "" && sub.DecisionID != dec.DecisionID)) {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":        "submission_decision_mismatch",
				"submission_id": sub.SubmissionID,
				"decision_id":   dec.DecisionID,
			}, "Submission %s does not match decision %s@%d.", sub.SubmissionID, dec.DecisionID, dec.Rev)
			return outErr
		}
		if dec.AllowedTextMode == "free_text_only" {
			outErr = NewError(CodeInvalidOption, map[string]any{
				"reason":            "text_mode_requires_free_text",
				"allowed_text_mode": dec.AllowedTextMode,
			}, "Decision %s@%d requires free_text (agent dial may select enumerated options only).", dec.DecisionID, dec.Rev)
			return outErr
		}
		if len(bead.Holds) > 0 {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":        "incompatible_hold_present",
				"receipt_count": 0,
			}, "Cannot confirm %s@%d while an incompatible hold is present.", dec.DecisionID, dec.Rev)
			return outErr
		}

		effClass := max(req.StatedClass, dec.Class)
		if dec.Terms != nil {
			var matched *DecisionOptionV1
			for i := range dec.Terms.Options {
				if dec.Terms.Options[i].OptionID == req.OptionID {
					matched = &dec.Terms.Options[i]
					break
				}
			}
			if matched == nil {
				outErr = NewError(CodeInvalidOption, map[string]any{
					"reason":      "unknown_option_id",
					"option_id":   req.OptionID,
					"decision_id": dec.DecisionID,
					"rev":         dec.Rev,
				}, "Option %q is not an enumerated option on %s@%d.", req.OptionID, dec.DecisionID, dec.Rev)
				return outErr
			}
			if matched.ActionKind == "close" {
				outErr = NewDelegatedCloseDisabledError(bead.Status)
				return outErr
			}
			effClass = max(effClass, max(int(matched.ActionClass), max(int(dec.Terms.ClassAndCounts.StatedClass), int(dec.Terms.ClassAndCounts.ComputedFloorClass))))
			if effClass > int(dec.Terms.Policy.AutonomyLevelCeiling) {
				outErr = NewError(CodeAboveLevel, map[string]any{
					"effective_class":        effClass,
					"autonomy_level_ceiling": dec.Terms.Policy.AutonomyLevelCeiling,
				}, "Option class %d exceeds policy autonomy ceiling %d.", effClass, dec.Terms.Policy.AutonomyLevelCeiling)
				return outErr
			}
		}
		if effClass > 7 || effClass > req.AutonomyLevel {
			outErr = NewError(CodeAboveLevel, map[string]any{
				"effective_class": effClass,
				"autonomy_level":  req.AutonomyLevel,
			}, "Step class %d exceeds agent ceiling/autonomy level %d.", effClass, req.AutonomyLevel)
			return outErr
		}
		if dec.ExpiresAt != nil && !IsBeforeCutoff(now, *dec.ExpiresAt) {
			outErr = NewError(CodeDecisionExpired, nil, "Decision %s@%d expired.", dec.DecisionID, dec.Rev)
			return outErr
		}

		// Derive immutable finite effect use_until when deadlines are configured.
		var useUntilPtr *time.Time
		{
			var dl DeadlinesV1
			if dec.Terms != nil {
				dl = dec.Terms.Deadlines
			} else {
				if dec.ExpiresAt != nil {
					s := dec.ExpiresAt.UTC().Format(time.RFC3339)
					dl.AnswerBy = &s
				}
				dl.UseTTLSeconds = dec.UseTTLSeconds
				if dec.AbsoluteUseUntilCap != nil {
					s := dec.AbsoluteUseUntilCap.UTC().Format(time.RFC3339)
					dl.AbsoluteUseUntilCap = &s
				}
			}
			if dl.UseTTLSeconds != nil || dl.AbsoluteUseUntilCap != nil {
				u, perr := DeriveEffectUseUntil(now, dl, req.AdditionalUseCeilings...)
				if perr != nil {
					outErr = perr
					return outErr
				}
				useUntilPtr = &u
			}
		}

		// Check target cancel_gen if bound to a target.
		if ownedID := effectiveOwningTargetID(dec); ownedID != "" {
			if tr, ok := tx.GetTarget(ownedID); ok && (tr.Canceled || tr.Terminal || tr.CancelGen != dec.TargetCancelGen) {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":        "target_canceled",
					"receipt_count": 0,
				}, "Target %s was canceled before acceptance.", tr.TargetID)
				return outErr
			}
		}

		// Check pending same-task RUN: obligations.
		var pendingIDs, cmdDigests []string
		for _, obl := range tx.ListObligationsForBead(dec.BeadID) {
			if obl.State == ObligationPending {
				pendingIDs = append(pendingIDs, obl.ObligationID)
				cmdDigests = append(cmdDigests, obl.CommandDigest)
			}
		}
		if len(pendingIDs) > 0 {
			outErr = newOrderedError(
				CodePendingObligation,
				fmt.Sprintf("Cannot confirm %s@%d while same-task RUN: obligation %s is pending; zero receipts committed.", dec.DecisionID, dec.Rev, strings.Join(pendingIDs, ", ")),
				detailField{Key: "decision_id", Val: dec.DecisionID},
				detailField{Key: "rev", Val: dec.Rev},
				detailField{Key: "obligation_ids", Val: pendingIDs},
				detailField{Key: "command_digests", Val: cmdDigests},
				detailField{Key: "receipt_count", Val: 0},
				detailField{Key: "effect_admissions", Val: 0},
			)
			return outErr
		}

		rcptID := req.ReceiptIDHint
		if rcptID == "" {
			rcptID = e.nextID("rcpt")
		}
		optID := req.OptionID
		agentName := req.AgentName
		if agentName == "" {
			agentName = req.Ingress.PrincipalID
		}
		meta := tx.Meta()
		r := &ReceiptRecord{
			ReceiptID:          rcptID,
			InstallationID:     meta.InstallationID,
			HistoryLineage:     meta.HistoryLineage,
			Epoch:              meta.Epoch,
			DecisionID:         dec.DecisionID,
			Rev:                dec.Rev,
			BeadID:             dec.BeadID,
			BeadIncarnation:    dec.BeadIncarnation,
			TargetRef:          dec.TargetRef,
			AuthDigest:         dec.AuthDigest,
			Disposition:        "answer",
			ChoiceTag:          "option",
			OptionID:           &optID,
			OptionOrTextDigest: &optID,
			CommentPresent:     false,
			Chooser: Actor{
				Kind:        "coordinator",
				Name:        agentName,
				Attestation: Attestation{Level: AttestAgent, Via: ViaApplyWait},
			},
			AuthMode:   AuthModeDialAuto,
			AcceptedAt: now,
			UseUntil:   useUntilPtr,
			CommitPos:  meta.CommitPos + 1,
		}
		tx.PutReceipt(r)
		dec.State = DecisionAnswered
		dec.ReceiptID = rcptID
		tx.PutDecision(dec)
		if bead.ActiveDecisionID == dec.DecisionID {
			bead.ActiveDecisionID = ""
			tx.PutBead(bead)
		}
		if sub != nil {
			sub.State = SubmissionAccepted
			sub.ReceiptID = rcptID
			sub.UpdatedAt = now
			tx.PutSubmission(sub)
		}
		tx.AppendAudit(AuditEntry{
			CommitPos:  meta.CommitPos + 1,
			Operation:  "decision.answer.agent",
			Actor:      agentName,
			ObjectID:   DecisionKey(dec.DecisionID, dec.Rev),
			Outcome:    rcptID,
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "decision.answer.agent", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *r
		rcpt = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return rcpt, nil
}

// ---------------------------------------------------------------------------
// Independent Human RUN: Obligations & Storage-Verified RAN: Command Reports

type RegisterObligationRequest struct {
	FenceTerm           uint64
	Ingress             IngressContext
	ObligationID        string
	BeadID              string
	Issuer              string
	TargetRef           string
	CommandDigest       string
	EvidenceRequirement string
}

// RegisterObligation persists an independent versioned RUN: obligation (obl-*).
// Ordering invariant (RUN:-after-consent): if an accepted receipt R already
// exists on the bead with outstanding effect slots X, R remains intact while
// outstanding X slots are invalidated ("suppressed") and will NEVER spring back
// when this obligation is later resolved via RAN:.
func (e *Engine) RegisterObligation(ctx context.Context, req RegisterObligationRequest) (*ObligationRecord, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}
	if perr := rejectRemoteHumanOnlyIngress(req.Ingress, "remote_carrier_cannot_register_obligation"); perr != nil {
		return nil, perr
	}
	oblID := req.ObligationID
	if oblID == "" {
		oblID = e.nextID("obl")
	}
	if !ValidateObligationID(oblID) || !ValidateSHA256Digest(req.CommandDigest) {
		return nil, NewError(CodeInvalidRequest, nil, "invalid obligation_id or command_digest")
	}

	var (
		created       *ObligationRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		bead, ok := tx.GetBead(req.BeadID)
		if !ok {
			outErr = NewError(CodeNotFound, nil, "bead %q not found", req.BeadID)
			return outErr
		}
		if !IsActiveStatus(bead.Status) {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":     "bead_not_active",
				"task_state": string(bead.Status),
				"bead":       bead.BeadID,
			}, "Cannot register RUN: obligation on non-active bead %s (status=%s).", bead.BeadID, bead.Status)
			return outErr
		}
		if existing, exists := tx.GetObligation(oblID); exists {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":           "obligation_already_exists",
				"obligation_id":    existing.ObligationID,
				"existing_bead":    existing.BeadID,
				"obligation_state": string(existing.State),
			}, "Obligation %s already exists (bead=%s state=%s); refusing overwrite.", existing.ObligationID, existing.BeadID, existing.State)
			return outErr
		}
		obl := &ObligationRecord{
			ObligationID:        oblID,
			Version:             1,
			BeadID:              bead.BeadID,
			BeadIncarnation:     bead.Incarnation,
			Kind:                "human_command",
			State:               ObligationPending,
			Issuer:              req.Issuer,
			TargetRef:           req.TargetRef,
			CommandDigest:       req.CommandDigest,
			EvidenceRequirement: req.EvidenceRequirement,
			CreatedAt:           now,
			CreatedCommitPos:    tx.Meta().CommitPos + 1,
		}
		tx.PutObligation(obl)

		// RUN:-after-consent: suppress outstanding non-admitted effect slots on
		// this bead while leaving existing receipts R intact!
		for _, slot := range tx.ListEffectSlotsForBead(bead.BeadID) {
			if slot.State == EffectPlanned || slot.State == EffectQueued {
				slot.State = EffectSuppressed
				slot.Invalidated = true
				slot.InvalidReason = "pending_obligation:" + oblID
				tx.PutEffectSlot(slot)
			}
		}

		tx.AppendAudit(AuditEntry{
			CommitPos:  tx.Meta().CommitPos + 1,
			Operation:  "obligation.register",
			Actor:      req.Issuer,
			ObjectID:   oblID,
			Outcome:    "pending",
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "obligation.register", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *obl
		created = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return created, nil
}

type CommitCommandReportRequest struct {
	FenceTerm             uint64
	Ingress               IngressContext
	ObligationID          string
	ObligationVersion     int
	ChallengeID           string
	ConfirmNonce          string
	Disposition           string // "resolved" | "abandoned"
	ReportedOutcomeText   string
	ReportedOutcomeDigest string
	HumanReportedAt       time.Time
	OperatorProof         *OperatorProof
}

type CommitCommandReportResponse struct {
	StoredRecord *HumanCommandReportCommitRecord
	WireResponse any
	Obligation   *ObligationRecord
}

type ObligationWireView struct {
	ObligationID  string          `json:"obligation_id"`
	Version       int             `json:"version"`
	Kind          string          `json:"kind"`
	State         ObligationState `json:"state"`
	CommandDigest string          `json:"command_digest"`
	CreatedAt     string          `json:"created_at"`
	ResolvedAt    string          `json:"resolved_at"`
}

type CommandReportCapabilityProofView struct {
	CapabilityScope           CapabilityScope `json:"capability_scope"`
	DomainTag                 string          `json:"domain_tag"`
	ChallengeID               string          `json:"challenge_id"`
	ActionIssuedAt            string          `json:"action_issued_at"`
	ActionExpiresAt           string          `json:"action_expires_at"`
	CapabilityKind            string          `json:"capability_kind"`
	KeyFingerprintSHA256      *string         `json:"key_fingerprint_sha256,omitempty"`
	SignedPayloadDigest       *string         `json:"signed_payload_digest,omitempty"`
	ReportedOutcomeDigest     string          `json:"reported_outcome_digest"`
	HumanReportedAt           string          `json:"human_reported_at"`
	TransportRelayed          bool            `json:"transport_relayed"`
	RelayAuthenticatedOrigin  bool            `json:"relay_authenticated_origin"`
	OperatorSignedUnmodified  bool            `json:"operator_signed_unmodified"`
	CrossScopeReuseProhibited bool            `json:"cross_scope_reuse_prohibited"`
}

type HumanCommandReportCommitRecord struct {
	V                           int                              `json:"v"`
	AuthorityGrade              AuthorityGrade                   `json:"authority_grade"`
	OperationScope              CapabilityScope                  `json:"operation_scope"`
	Bead                        string                           `json:"bead"`
	PrestatePendingObligations  []string                         `json:"prestate_pending_obligations"`
	Obligation                  ObligationWireView               `json:"obligation"`
	Reporter                    Actor                            `json:"reporter"`
	CapabilityProof             CommandReportCapabilityProofView `json:"capability_proof"`
	SiblingObligationsUnchanged []string                         `json:"sibling_obligations_unchanged"`
	SuppressedSlotsRevived      int                              `json:"suppressed_slots_revived"`
	ReceiptCount                int                              `json:"receipt_count"`
	CloseAdmissions             int                              `json:"close_admissions"`
	ExecutionVerified           bool                             `json:"execution_verified"`
	PhysicalPresenceClaimed     bool                             `json:"physical_presence_claimed"`
}

// CommitCommandReport resolves or abandons exactly one (obligation_id, version)
// via storage-verified human_command_report provenance:
//   - G8a: unprovisioned single-UID host -> pre-lookup zero-state 503 (protected_lookups == 0).
//   - G8b Block 1: Tier (a) pre-lookup (protected_lookups == 0) AND Tier (b)
//     post-lookup (including replay!) -> generic sanitized 403 not_authorized.
//   - G8b Block 2: Tier (c) entitled operator wrong-scope capability -> structured 403.
//   - G8c Block 1: stored/privileged-operator full projection.
//   - G8c Block 2: closed 8-key minimal Tier (b) carrier ack (zero sibling IDs!).
//   - Forbids blank-to-"ok", tap/T2b, sibling resolution, and slot revival.
func (e *Engine) CommitCommandReport(ctx context.Context, req CommitCommandReportRequest) (*CommitCommandReportResponse, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	// Phase 3a: Transport auth & custody STRICTLY BEFORE lookup (protected_lookups == 0).
	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}

	// Tap/T2b and remote devices NEVER resolve RUN: obligations.
	if req.Ingress.IngressMechanism == MechTap || req.Ingress.IngressMechanism == MechOperatorDevice || req.Ingress.RemoteDeviceID != "" {
		return nil, GenericNotAuthorizedError("tap_cannot_resolve_command_report")
	}

	// Direct B1 socket auth-before-lookup.
	if req.Ingress.IngressMechanism == MechOperatorSocket {
		if req.Ingress.TransportRelayed || req.Ingress.SocketScope != ScopeHumanCommandReport {
			return nil, GenericNotAuthorizedError("wrong_socket_scope_or_relayed")
		}
		if !e.custody.HasDistinctOperatorUID() {
			return nil, newUnprovisionedScopeError(ScopeHumanCommandReport)
		}
		sockCfg, ok := e.custody.B1Sockets[ScopeHumanCommandReport]
		if !ok || sockCfg.Mode != 0o600 || req.Ingress.SocketMode != 0o600 ||
			!req.Ingress.HasKernelPeerCred || req.Ingress.KernelPeerUID != e.custody.ConfiguredOperatorUID {
			return nil, GenericNotAuthorizedError("wrong_peer_uid")
		}
	}

	tier := req.Ingress.ClassifyCallerTier()

	// Unprovisioned single-UID host check for authenticated local callers (G8a).
	if !e.custody.IsProvisionedForScope(ScopeHumanCommandReport) {
		return nil, newUnprovisionedScopeError(ScopeHumanCommandReport)
	}

	// Tier (a) unauthenticated/unentitled/non-exec worker/unauthenticated relay fails pre-lookup!
	if tier == TierAUnentitled {
		return nil, GenericNotAuthorizedError("tier_a_not_authorized")
	}
	if req.Ingress.TransportRelayed && req.OperatorProof == nil {
		return nil, GenericNotAuthorizedError("relay_requires_mechanism_a_signature")
	}

	if perr := e.checkBarrierActive(ctx); perr != nil {
		return nil, perr
	}

	// Phase 3b(i): Purely request-only syntax validation BEFORE lookup.
	// Explicitly forbid blank-to-"ok" default!
	outcomeDigest := req.ReportedOutcomeDigest
	if outcomeDigest == "" {
		if strings.TrimSpace(req.ReportedOutcomeText) == "" {
			return nil, redactForTier(tier, invalidRequestScopeErr(ScopeHumanCommandReport, "blank_outcome_forbidden", "blank command report outcome is forbidden (no blank-to-ok default)"), "blank_outcome_forbidden")
		}
		outcomeDigest = SHA256Digest([]byte(req.ReportedOutcomeText))
	}
	if !ValidateObligationID(req.ObligationID) || !ValidateChallengeID(req.ChallengeID) ||
		!ValidateNonce(req.ConfirmNonce) || !ValidateSHA256Digest(outcomeDigest) || req.ObligationVersion < 1 {
		return nil, redactForTier(tier, invalidIdentifierErr(ScopeHumanCommandReport, "human_command_report identifier/digest invalid"), "invalid_request")
	}
	if req.Disposition != "resolved" && req.Disposition != "abandoned" {
		return nil, redactForTier(tier, invalidRequestScopeErr(ScopeHumanCommandReport, "invalid_disposition", "disposition must be resolved or abandoned"), "invalid_disposition")
	}
	if req.HumanReportedAt.IsZero() {
		return nil, redactForTier(tier, invalidRequestScopeErr(ScopeHumanCommandReport, "missing_human_reported_at", "human_reported_at is required"), "missing_human_reported_at")
	}
	if req.OperatorProof != nil && req.OperatorProof.OperatorChannelID != "" && !ValidateIdentifier(req.OperatorProof.OperatorChannelID) {
		return nil, redactForTier(tier, invalidIdentifierErr(ScopeHumanCommandReport, "operator_channel_id violates printable-ASCII grammar"), "invalid_identifier_alphabet")
	}

	var (
		resp          *CommitCommandReportResponse
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}

		// Phase 3b(ii): Scoped lookup (protected_lookups >= 1).
		obl, oblOK := tx.GetObligation(req.ObligationID)
		if !oblOK || obl.Version != req.ObligationVersion {
			outErr = redactForTier(tier, NewError(CodeNotFound, nil, "obligation %s@%d not found", req.ObligationID, req.ObligationVersion), "not_found")
			return outErr
		}
		// A Board-armed obligation version is reportable only through the
		// board-report/1 profile, never through a generic digest-only challenge.
		if boardArmedObligation(tx, obl.ObligationID, obl.Version) {
			outErr = redactForTier(tier, boardProfileRequiredError(), "board_report_profile_required")
			return outErr
		}

		// Wrong capability scope diagnostic for Tier (c) entitled authenticated operator (G8b Block 2)!
		if req.OperatorProof != nil && req.OperatorProof.ClaimedScope != "" && req.OperatorProof.ClaimedScope != ScopeHumanCommandReport {
			outErr = redactForTier(tier, buildCommandReportScopeMismatchError(obl), "operator_capability_scope_mismatch")
			return outErr
		}
		if req.OperatorProof != nil {
			chID := req.OperatorProof.OperatorChannelID
			if chID == "" {
				chID = req.Ingress.OperatorChannelID
			}
			if pk, ok := e.custody.MechanismAKeys[chID]; ok && pk.Scope != ScopeHumanCommandReport {
				outErr = redactForTier(tier, buildCommandReportScopeMismatchError(obl), "operator_capability_scope_mismatch")
				return outErr
			}
		}

		chg, chgOK := tx.GetChallenge(req.ChallengeID)
		if !chgOK {
			outErr = redactForTier(tier, NewError(CodeNotFound, nil, "challenge %s for %s@%d not found", req.ChallengeID, obl.ObligationID, obl.Version), "not_found")
			return outErr
		}
		if chg.Scope != ScopeHumanCommandReport {
			outErr = redactForTier(tier, buildCommandReportScopeMismatchError(obl), "operator_capability_scope_mismatch")
			return outErr
		}
		if chg.ObligationID != obl.ObligationID || chg.ObligationVersion != obl.Version {
			outErr = redactForTier(tier, NewError(CodeNotFound, nil, "challenge %s for %s@%d not found", req.ChallengeID, obl.ObligationID, obl.Version), "not_found")
			return outErr
		}
		if chg.BeadID != obl.BeadID || chg.BeadIncarnation != obl.BeadIncarnation {
			outErr = redactForTier(tier, NewError(CodeNotAuthorized, map[string]any{
				"operation_scope": string(ScopeHumanCommandReport),
				"reason":          "operator_proof_payload_mismatch",
			}, "command report challenge bead/incarnation does not match obligation"), "operator_proof_payload_mismatch")
			return outErr
		}

		// Symmetric (channel_mechanism, operator_channel_id) binding.
		var ingressMech ChannelMechanism
		var ingressChID string
		if req.OperatorProof != nil {
			ingressMech = MechOperatorSigner
			ingressChID = req.OperatorProof.OperatorChannelID
			if ingressChID == "" {
				ingressChID = req.Ingress.OperatorChannelID
			}
		} else if req.Ingress.IngressMechanism == MechOperatorSocket {
			ingressMech = MechOperatorSocket
			ingressChID = e.custody.B1Sockets[ScopeHumanCommandReport].OperatorChannelID
		} else {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				"Human command report refused: missing separate-custody human_command_report capability.",
				detailField{Key: "operation_scope", Val: string(ScopeHumanCommandReport)},
				detailField{Key: "reason", Val: "operator_capability_missing"},
			), "operator_capability_missing")
			return outErr
		}
		if ingressMech != chg.ChannelMechanism || ingressChID != chg.OperatorChannelID {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				"Human command report refused: channel mechanism or operator_channel_id mismatch.",
				detailField{Key: "operation_scope", Val: string(ScopeHumanCommandReport)},
				detailField{Key: "reason", Val: "channel_mechanism_mismatch"},
			), "channel_mechanism_mismatch")
			return outErr
		}

		reportedAt := normalizeStoredTime(req.HumanReportedAt)
		// Nonce, disposition, timestamp, outcome, expiry, spent check, and pending state BEFORE spend.
		if chg.Nonce != req.ConfirmNonce ||
			chg.CommandDigest != obl.CommandDigest ||
			chg.Disposition != req.Disposition ||
			(chg.ReportedOutcomeDigest != "" && chg.ReportedOutcomeDigest != outcomeDigest) ||
			(chg.HumanReportedAt != nil && !chg.HumanReportedAt.UTC().Equal(reportedAt)) {
			outErr = redactForTier(tier, NewError(CodeNotAuthorized, map[string]any{
				"operation_scope": string(ScopeHumanCommandReport),
				"reason":          "operator_proof_payload_mismatch",
			}, "command report payload does not match challenge"), "operator_proof_payload_mismatch")
			return outErr
		}
		if !IsBeforeCutoff(now, chg.ExpiresAt) {
			outErr = redactForTier(tier, NewError(CodeNonceExpired, map[string]any{
				"operation_scope": string(ScopeHumanCommandReport),
				"expired_token":   "action_confirm_nonce",
				"challenge_id":    chg.ChallengeID,
			}, "Command report challenge %s expired at %s.", chg.ChallengeID, chg.ExpiresAt.UTC().Format(time.RFC3339)), "nonce_expired")
			return outErr
		}
		if chg.Spent {
			// Internal nonce_spent: 409 nonce_spent for Tier (c), generic 403 for Tier (b)!
			outErr = redactForTier(tier, NewError(CodeNonceSpent, map[string]any{
				"operation_scope": string(ScopeHumanCommandReport),
				"obligation_id":   obl.ObligationID,
				"challenge_id":    chg.ChallengeID,
			}, "Command report challenge %s was already spent.", chg.ChallengeID), "nonce_spent")
			return outErr
		}
		if obl.State != ObligationPending {
			outErr = redactForTier(tier, NewError(CodeInvalidTransition, map[string]any{
				"obligation_id":    obl.ObligationID,
				"obligation_state": string(obl.State),
			}, "Obligation %s is already %s.", obl.ObligationID, obl.State), "invalid_transition")
			return outErr
		}

		// Branch-specific proof verification.
		var (
			reporter            Actor
			capKind             string
			keyFP               *string
			signedPayloadDigest *string
		)
		switch chg.ChannelMechanism {
		case MechOperatorSigner:
			pk, ok := e.custody.MechanismAKeys[chg.OperatorChannelID]
			if !ok || pk.Scope != ScopeHumanCommandReport {
				outErr = redactForTier(tier, buildCommandReportScopeMismatchError(obl), "operator_capability_scope_mismatch")
				return outErr
			}
			signIn := HumanCommandReportSigningInput{
				BeadID:                obl.BeadID,
				BeadIncarnation:       int64(obl.BeadIncarnation),
				ChallengeID:           chg.ChallengeID,
				CommandDigest:         obl.CommandDigest,
				ConfirmNonce:          chg.Nonce,
				Disposition:           req.Disposition,
				ExpiresAt:             chg.ExpiresAt.UTC().Format(time.RFC3339),
				HistoryLineage:        chg.HistoryLineage,
				HumanReportedAt:       req.HumanReportedAt.UTC().Format(time.RFC3339),
				InstallationID:        chg.InstallationID,
				IssuedAt:              chg.IssuedAt.UTC().Format(time.RFC3339),
				ObligationID:          obl.ObligationID,
				ObligationVersion:     int64(obl.Version),
				OperatorChannelID:     chg.OperatorChannelID,
				ReportedOutcomeDigest: outcomeDigest,
			}
			preimage, perr := signIn.ValidateAndBuildPreimage()
			if perr != nil {
				outErr = redactForTier(tier, perr, "invalid_signing_preimage")
				return outErr
			}
			if !VerifyEd25519(pk.PublicKey, preimage, req.OperatorProof.Signature, e.verifyCalls) {
				outErr = redactForTier(tier, newOrderedError(
					CodeNotAuthorized,
					"Human command report signature failed verification against single expected canonical signing payload.",
					detailField{Key: "operation_scope", Val: string(ScopeHumanCommandReport)},
					detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
					detailField{Key: "mismatch_case", Val: "operator_signature_verification_failed"},
					detailField{Key: "expected_signed_payload_digest", Val: SHA256Digest(preimage)},
					detailField{Key: "signature_verified", Val: false},
				), "operator_signature_verification_failed")
				return outErr
			}
			fp := pk.fingerprint()
			keyFP = &fp
			sd := SHA256Digest(preimage)
			signedPayloadDigest = &sd
			capKind = "separate_custody_key"
			reporter = Actor{
				Kind:        "operator",
				Name:        pk.operatorName(),
				Attestation: Attestation{Level: AttestOperatorCapability, Via: ViaOperatorSigner},
			}
		case MechOperatorSocket:
			sockCfg := e.custody.B1Sockets[ScopeHumanCommandReport]
			capKind = "separate_uid_peercred_socket"
			reporter = Actor{
				Kind:        "operator",
				Name:        sockCfg.operatorName(),
				Attestation: Attestation{Level: AttestOperatorCapability, Via: ViaOperatorSocket},
			}
		}

		// Record prestate pending obligations and untouched sibling obligations BEFORE resolving!
		prestatePending := make([]string, 0)
		siblingsUnchanged := make([]string, 0)
		for _, o := range tx.ListObligationsForBead(obl.BeadID) {
			if o.State == ObligationPending {
				prestatePending = append(prestatePending, o.ObligationID)
				if o.ObligationID != obl.ObligationID {
					siblingsUnchanged = append(siblingsUnchanged, o.ObligationID)
				}
			}
		}

		// Atomic spend & resolution of ONLY this obligation_id/version;
		// NEVER touches siblings and NEVER revives suppressed effect slots!
		spentAt := now
		chg.Spent = true
		chg.SpentAt = &spentAt
		tx.PutChallenge(chg)

		resolvedAt := now
		if req.Disposition == "abandoned" {
			obl.State = ObligationAbandoned
		} else {
			obl.State = ObligationResolved
		}
		obl.ResolvedAt = &resolvedAt
		obl.HumanReportedAt = &reportedAt
		obl.ReportedOutcomeDigest = outcomeDigest
		repCopy := reporter
		obl.Reporter = &repCopy
		tx.PutObligation(obl)

		tx.AppendAudit(AuditEntry{
			CommitPos:  tx.Meta().CommitPos + 1,
			Operation:  "obligation.report",
			Actor:      reporter.Name,
			ObjectID:   obl.ObligationID,
			Outcome:    string(obl.State),
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "obligation.report", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}

		stored := &HumanCommandReportCommitRecord{
			V:                          ProtocolVersion,
			AuthorityGrade:             AuthorityGradeAuthoritativeV2,
			OperationScope:             ScopeHumanCommandReport,
			Bead:                       obl.BeadID,
			PrestatePendingObligations: prestatePending,
			Obligation: ObligationWireView{
				ObligationID:  obl.ObligationID,
				Version:       obl.Version,
				Kind:          obl.Kind,
				State:         obl.State,
				CommandDigest: obl.CommandDigest,
				CreatedAt:     obl.CreatedAt.UTC().Format(time.RFC3339),
				ResolvedAt:    resolvedAt.UTC().Format(time.RFC3339),
			},
			Reporter: reporter,
			CapabilityProof: CommandReportCapabilityProofView{
				CapabilityScope:           ScopeHumanCommandReport,
				DomainTag:                 "qm/v2/human_command_report",
				ChallengeID:               chg.ChallengeID,
				ActionIssuedAt:            chg.IssuedAt.UTC().Format(time.RFC3339),
				ActionExpiresAt:           chg.ExpiresAt.UTC().Format(time.RFC3339),
				CapabilityKind:            capKind,
				KeyFingerprintSHA256:      keyFP,
				SignedPayloadDigest:       signedPayloadDigest,
				ReportedOutcomeDigest:     outcomeDigest,
				HumanReportedAt:           reportedAt.Format(time.RFC3339),
				TransportRelayed:          req.Ingress.TransportRelayed,
				RelayAuthenticatedOrigin:  false,
				OperatorSignedUnmodified:  chg.ChannelMechanism == MechOperatorSigner,
				CrossScopeReuseProhibited: true,
			},
			SiblingObligationsUnchanged: siblingsUnchanged,
			SuppressedSlotsRevived:      0,
			ReceiptCount:                0,
			CloseAdmissions:             0,
			ExecutionVerified:           false,
			PhysicalPresenceClaimed:     false,
		}

		// Caller-entitled wire projection:
		// Tier (b) signed-only carriers without a separate rich read grant receive
		// ONLY the closed 8-key MinimalCarrierAckCommandReport (G8c Block 2),
		// strictly excluding sibling obligations and all non-target state!
		var wire any = stored
		if !canReceivePrivilegedProjection(tier, req.Ingress) && tier == TierBSignedCarrier {
			sd := ""
			if signedPayloadDigest != nil {
				sd = *signedPayloadDigest
			}
			wire = MinimalCarrierAckCommandReport{
				V:                   ProtocolVersion,
				AuthorityGrade:      AuthorityGradeAuthoritativeV2,
				OperationScope:      ScopeHumanCommandReport,
				Status:              "accepted",
				ObligationID:        obl.ObligationID,
				ObligationVersion:   obl.Version,
				ChallengeID:         chg.ChallengeID,
				SignedPayloadDigest: sd,
			}
		}
		cp := *obl
		resp = &CommitCommandReportResponse{
			StoredRecord: stored,
			WireResponse: wire,
			Obligation:   &cp,
		}
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return resp, nil
}

func buildCommandReportScopeMismatchError(obl *ObligationRecord) *ProtocolError {
	return newOrderedError(
		CodeNotAuthorized,
		fmt.Sprintf("Human command report (RAN:) refused for entitled authenticated operator: wrong capability scope supplied for %s@%d (human_choice, tap, and human_eval capabilities are rejected for human_command_report); obligation and prior store state are unchanged.", obl.ObligationID, obl.Version),
		detailField{Key: "operation_scope", Val: string(ScopeHumanCommandReport)},
		detailField{Key: "reason", Val: "operator_capability_scope_mismatch"},
		detailField{Key: "obligation_id", Val: obl.ObligationID},
		detailField{Key: "obligation_state", Val: string(obl.State)},
		detailField{Key: "receipt_count", Val: 0},
		detailField{Key: "close_admissions", Val: 0},
	)
}

// ---------------------------------------------------------------------------
// H1 Derived-Execution Fencing (AdmitEffectSlot & ReconcileEffectSlot)

type AdmitEffectSlotRequest struct {
	FenceTerm       uint64
	Ingress         IngressContext
	TargetID        string
	SlotID          string
	ChildInstanceID string
	ReceiptID       string
	Attempt         int
	Kind            string
	Target          string
	CurrentHeadSHA  string
	SinkFenceable   bool
	IntentKey       string
}

// AdmitEffectSlot enforces H1 derived-execution fencing at last irrevocable
// admission:
//   - Active fence term, positive receipt R, exact slot_id & non-reusable child_instance_id
//   - Strict now < use_until inequality (exact equality refuses with 0 admissions!)
//   - Zero intervening holds, pending RUN:, target cancel, bead reopen, or head drift (even H->H2->H)
//   - Unfenceable sink leaves slot disabled (503 unsupported_authority)
//   - Prior indeterminate slot refuses blind retry (409 effect_indeterminate)
func (e *Engine) AdmitEffectSlot(ctx context.Context, req AdmitEffectSlotRequest) (*EffectSlotRecord, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}
	if perr := rejectRemoteHumanOnlyIngress(req.Ingress, "remote_carrier_cannot_admit_effect_slot"); perr != nil {
		return nil, perr
	}

	var (
		admitted      *EffectSlotRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		if req.ReceiptID == "" {
			outErr = NewError(CodeNotAuthorized, map[string]any{
				"reason": "missing_parent_receipt_lineage",
			}, "Derived effect admission requires an authoritative parent receipt_id (standalone spoofing forbidden).")
			return outErr
		}
		rcpt, ok := tx.GetReceipt(req.ReceiptID)
		if !ok {
			outErr = NewError(CodeNotFound, nil, "receipt %q not found", req.ReceiptID)
			return outErr
		}
		if rcpt.Disposition != "answer" && rcpt.Disposition != "workflow_approve" {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason": "non_positive_receipt",
			}, "Receipt %s disposition %q cannot authorize effect admission.", rcpt.ReceiptID, rcpt.Disposition)
			return outErr
		}
		if rcpt.UseUntil == nil {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason": "missing_finite_use_until",
			}, "Derived effect admission requires a finite receipt use_until cutoff.")
			return outErr
		}
		// Strict inequality now < use_until (exact equality refuses!).
		if !IsBeforeCutoff(now, *rcpt.UseUntil) {
			outErr = NewError(CodeDecisionExpired, map[string]any{
				"reason":     "use_until_cutoff_reached",
				"receipt_id": rcpt.ReceiptID,
				"use_until":  rcpt.UseUntil.UTC().Format(time.RFC3339),
				"checked_at": now.Format(time.RFC3339),
				"admissions": 0,
			}, "Derived effect admission refused: use_until %s reached at %s (strict < inequality).", rcpt.UseUntil.UTC().Format(time.RFC3339), now.Format(time.RFC3339))
			return outErr
		}

		bead, ok := tx.GetBead(rcpt.BeadID)
		if !ok || bead.Incarnation != rcpt.BeadIncarnation {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason": "bead_incarnation_drifted",
			}, "Bead incarnation drifted since receipt %s.", rcpt.ReceiptID)
			return outErr
		}
		if !IsActiveStatus(bead.Status) {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":     "bead_not_active",
				"task_state": string(bead.Status),
				"receipt_id": rcpt.ReceiptID,
			}, "Bead %s is in non-active status %q; derived effect admission refused.", bead.BeadID, bead.Status)
			return outErr
		}
		// Check pending and intervening RUN: obligations, holds, and open decisions on bead.
		for _, obl := range tx.ListObligationsForBead(bead.BeadID) {
			if obl.State == ObligationPending {
				outErr = NewError(CodePendingObligation, map[string]any{
					"obligation_id": obl.ObligationID,
				}, "Pending RUN: obligation %s bars derived effect admission.", obl.ObligationID)
				return outErr
			}
			// RUN:-after-consent permanently invalidates prior receipts' derived
			// effect admission even for slots not yet materialized before RAN:.
			if (obl.CreatedCommitPos > 0 && rcpt.CommitPos > 0 && obl.CreatedCommitPos > rcpt.CommitPos) ||
				obl.CreatedAt.After(rcpt.AcceptedAt) {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":        "intervening_obligation_invalidated_receipt",
					"obligation_id": obl.ObligationID,
					"receipt_id":    rcpt.ReceiptID,
				}, "Intervening RUN: obligation %s registered after receipt %s permanently invalidated derived effect admission.", obl.ObligationID, rcpt.ReceiptID)
				return outErr
			}
		}
		if len(bead.Holds) > 0 {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason": "hold_present",
			}, "Active hold bars derived effect admission.")
			return outErr
		}
		for _, openDec := range tx.ListDecisionsForBead(bead.BeadID) {
			if openDec.State == DecisionOpen {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":           "open_decision_present",
					"open_decision_id": openDec.DecisionID,
					"open_rev":         openDec.Rev,
					"receipt_id":       rcpt.ReceiptID,
				}, "Intervening OPEN decision %s@%d on bead %s bars derived effect admission.", openDec.DecisionID, openDec.Rev, bead.BeadID)
				return outErr
			}
		}

		// Free-text or nil-option receipts NEVER authorize irrevocable derived effect slots.
		if rcpt.ChoiceTag == "free_text" {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":     "free_text_forbids_effect_admission",
				"receipt_id": rcpt.ReceiptID,
			}, "Free-text receipt %s cannot authorize derived effect admission.", rcpt.ReceiptID)
			return outErr
		}
		if rcpt.OptionID == nil {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":     "receipt_missing_option_id",
				"receipt_id": rcpt.ReceiptID,
			}, "Receipt %s lacks an option_id binding for effect slot %s.", rcpt.ReceiptID, req.SlotID)
			return outErr
		}

		// Load receipt's decision (REQUIRED) to bind TargetAttempt, target refs, and
		// when structured decision_terms_v1 exists, chosen option, positive effectful
		// action_kind, slot allowlist, and frozen target_head_sha.
		dec, decOK := tx.GetDecision(rcpt.DecisionID, rcpt.Rev)
		if !decOK {
			outErr = NewError(CodeNotFound, map[string]any{
				"reason":      "decision_not_found",
				"decision_id": rcpt.DecisionID,
				"rev":         rcpt.Rev,
				"receipt_id":  rcpt.ReceiptID,
			}, "Decision %s@%d for receipt %s not found.", rcpt.DecisionID, rcpt.Rev, rcpt.ReceiptID)
			return outErr
		}
		if dec.State != DecisionAnswered {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":         "decision_not_answered",
				"decision_id":    dec.DecisionID,
				"rev":            dec.Rev,
				"decision_state": string(dec.State),
				"receipt_id":     rcpt.ReceiptID,
			}, "Decision %s@%d is in state %q (expected answered) for receipt %s.", dec.DecisionID, dec.Rev, dec.State, rcpt.ReceiptID)
			return outErr
		}
		var (
			frozenManifestHeadSHA string
			boundAttempt          int
		)
		if dec.TargetAttempt > 0 {
			boundAttempt = dec.TargetAttempt
		}
		if dec.Terms != nil {
			var matched *DecisionOptionV1
			for i := range dec.Terms.Options {
				if dec.Terms.Options[i].OptionID == *rcpt.OptionID {
					matched = &dec.Terms.Options[i]
					break
				}
			}
			if matched == nil {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":     "receipt_option_not_in_terms",
					"receipt_id": rcpt.ReceiptID,
					"option_id":  *rcpt.OptionID,
				}, "Receipt %s option %q is not defined in decision terms.", rcpt.ReceiptID, *rcpt.OptionID)
				return outErr
			}
			switch matched.ActionKind {
			case "proceed", "merge", "dispatch":
			default:
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":      "option_forbids_effect_admission",
					"receipt_id":  rcpt.ReceiptID,
					"option_id":   matched.OptionID,
					"action_kind": matched.ActionKind,
				}, "Receipt %s option %q (%s) does not authorize derived effect admission.", rcpt.ReceiptID, matched.OptionID, matched.ActionKind)
				return outErr
			}
			if !slices.Contains(matched.EffectSlotIDs, req.SlotID) {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":     "slot_not_authorized_by_receipt",
					"receipt_id": rcpt.ReceiptID,
					"option_id":  matched.OptionID,
					"slot_id":    req.SlotID,
				}, "Effect slot %q is not authorized by receipt %s option %q.", req.SlotID, rcpt.ReceiptID, matched.OptionID)
				return outErr
			}
			if dec.Terms.TargetBinding.TargetHeadSHA != nil {
				frozenManifestHeadSHA = *dec.Terms.TargetBinding.TargetHeadSHA
			}
			if dec.Terms.TargetBinding.TargetAttempt > 0 {
				if boundAttempt > 0 && boundAttempt != int(dec.Terms.TargetBinding.TargetAttempt) {
					outErr = NewError(CodeInvalidTransition, map[string]any{
						"reason":           "target_attempt_mismatch",
						"decision_attempt": boundAttempt,
						"manifest_attempt": dec.Terms.TargetBinding.TargetAttempt,
					}, "Decision target_attempt %d conflicts with manifest target_attempt %d.", boundAttempt, dec.Terms.TargetBinding.TargetAttempt)
					return outErr
				}
				boundAttempt = int(dec.Terms.TargetBinding.TargetAttempt)
			}
		}

		target, ok := tx.GetTarget(req.TargetID)
		if !ok {
			outErr = NewError(CodeNotFound, nil, "target %q not found", req.TargetID)
			return outErr
		}
		if target.BeadID != rcpt.BeadID {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":       "target_bead_mismatch",
				"receipt_bead": rcpt.BeadID,
				"target_bead":  target.BeadID,
				"target_id":    target.TargetID,
				"receipt_id":   rcpt.ReceiptID,
			}, "Target %s belongs to bead %s, not receipt %s bead %s.", target.TargetID, target.BeadID, rcpt.ReceiptID, rcpt.BeadID)
			return outErr
		}
		boundRefs := []string{rcpt.TargetRef, dec.TargetRef, dec.OwnedByTargetID}
		if dec.Terms != nil {
			boundRefs = append(boundRefs, dec.Terms.TargetBinding.TargetRef)
		}
		for _, ref := range boundRefs {
			if ref != "" && ref != target.TargetID && ref != target.RunID {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":      "target_ref_mismatch",
					"receipt_ref": ref,
					"target_id":   target.TargetID,
					"run_id":      target.RunID,
					"receipt_id":  rcpt.ReceiptID,
				}, "Target %s (run %s) does not match bound target_ref %s for receipt %s.", target.TargetID, target.RunID, ref, rcpt.ReceiptID)
				return outErr
			}
		}
		if target.Canceled || target.Terminal || target.BeadIncarnation != rcpt.BeadIncarnation {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason": "target_canceled_or_terminal",
			}, "Target %s is canceled, terminal, or stale.", target.TargetID)
			return outErr
		}
		if req.Attempt != target.Attempt {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason": "target_attempt_mismatch",
			}, "Attempt %d does not match bound target attempt %d.", req.Attempt, target.Attempt)
			return outErr
		}
		if boundAttempt > 0 && target.Attempt != boundAttempt {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":         "target_attempt_mismatch",
				"bound_attempt":  boundAttempt,
				"target_attempt": target.Attempt,
				"receipt_id":     rcpt.ReceiptID,
			}, "Target attempt %d does not match receipt-bound decision attempt %d.", target.Attempt, boundAttempt)
			return outErr
		}
		expectedHeadSHA := target.HeadSHA
		if frozenManifestHeadSHA != "" {
			if expectedHeadSHA != "" && expectedHeadSHA != frozenManifestHeadSHA {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":      "head_sha_drifted",
					"expected":    frozenManifestHeadSHA,
					"target_head": expectedHeadSHA,
					"current":     req.CurrentHeadSHA,
				}, "Target head SHA %s does not match frozen manifest head %s.", expectedHeadSHA, frozenManifestHeadSHA)
				return outErr
			}
			expectedHeadSHA = frozenManifestHeadSHA
		}
		if target.HeadDrifted || (expectedHeadSHA != "" && req.CurrentHeadSHA != expectedHeadSHA) {
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":   "head_sha_drifted",
				"expected": expectedHeadSHA,
				"current":  req.CurrentHeadSHA,
			}, "Target head SHA %q drifted or missing against frozen head %s (even returning to H never revives invalidated authority).", req.CurrentHeadSHA, expectedHeadSHA)
			return outErr
		}

		// Check existing slot state (single logical outcome per slot, invalidated never springs back!).
		if existing, exists := tx.GetEffectSlot(req.TargetID, req.SlotID); exists {
			if existing.State == EffectIndeterminate {
				outErr = NewError(CodeEffectIndeterminate, map[string]any{
					"slot_id":    existing.SlotID,
					"state":      string(EffectIndeterminate),
					"receipt_id": existing.ReceiptID,
				}, "Effect slot %s is IN_DOUBT (indeterminate); correlated read-only probe required before any retry.", existing.SlotID)
				return outErr
			}
			if existing.Invalidated || existing.State == EffectSuppressed {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason": "slot_invalidated_no_spring_back",
					"state":  string(existing.State),
				}, "Invalidated effect slot %s never springs back; fresh bound authority required.", existing.SlotID)
				return outErr
			}
			if existing.State == EffectAdmitted || existing.State == EffectSucceeded || existing.State == EffectFailed {
				outErr = NewError(CodeAlreadyAdmitted, map[string]any{
					"slot_id":    existing.SlotID,
					"state":      string(existing.State),
					"receipt_id": existing.ReceiptID,
				}, "Effect slot %s already consumed (state=%s).", existing.SlotID, existing.State)
				return outErr
			}
			if existing.State == EffectDisabled {
				outErr = NewError(CodeUnsupportedAuthority, map[string]any{
					"slot_id": existing.SlotID,
					"state":   string(EffectDisabled),
				}, "Effect slot %s is disabled (unfenceable sink).", existing.SlotID)
				return outErr
			}
		}

		// Enforce non-reusable child_instance_id uniqueness across all transports.
		if req.ChildInstanceID != "" && tx.HasChildInstance(req.ChildInstanceID) {
			outErr = NewError(CodeAlreadyAdmitted, map[string]any{
				"reason":            "child_instance_already_used",
				"child_instance_id": req.ChildInstanceID,
			}, "Child instance %s is non-reusable and already consumed.", req.ChildInstanceID)
			return outErr
		}

		// Unfenceable external sink MUST be left disabled (503 unsupported_authority).
		if !req.SinkFenceable {
			outErr = NewError(CodeUnsupportedAuthority, map[string]any{
				"reason":  "unfenceable_sink_disabled",
				"slot_id": req.SlotID,
				"state":   string(EffectDisabled),
			}, "Sink lacks a qualifying conditional interlock; effect slot %s stays disabled.", req.SlotID)
			return outErr
		}

		slot := &EffectSlotRecord{
			SlotID:          req.SlotID,
			ChildInstanceID: req.ChildInstanceID,
			TargetID:        target.TargetID,
			BeadID:          bead.BeadID,
			BeadIncarnation: bead.Incarnation,
			Attempt:         req.Attempt,
			DecisionID:      rcpt.DecisionID,
			DecisionRev:     rcpt.Rev,
			ReceiptID:       rcpt.ReceiptID,
			Kind:            req.Kind,
			Target:          req.Target,
			HeadSHA:         req.CurrentHeadSHA,
			UseUntil:        normalizeStoredTime(*rcpt.UseUntil),
			UseGen:          1,
			State:           EffectAdmitted,
			Provenance:      EffectProvAuthoritativeV2,
			IntentKey:       req.IntentKey,
			FenceTerm:       tx.Meta().FenceTerm,
			SinkFenceable:   true,
		}
		tx.PutEffectSlot(slot)
		if req.ChildInstanceID != "" {
			tx.ClaimChildInstance(req.ChildInstanceID, EffectSlotKey(target.TargetID, req.SlotID))
		}
		target.State = RunStateRunning
		target.TriggerDecisionID = rcpt.DecisionID
		target.TriggerReceiptID = rcpt.ReceiptID
		target.TriggerSlotID = req.SlotID
		target.UpdatedAt = now
		tx.PutTarget(target)

		tx.AppendAudit(AuditEntry{
			CommitPos:  tx.Meta().CommitPos + 1,
			Operation:  "effect.admit",
			Actor:      req.Ingress.PrincipalID,
			ObjectID:   EffectSlotKey(target.TargetID, req.SlotID),
			Outcome:    "admitted",
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "effect.admit", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *slot
		admitted = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return admitted, nil
}

// ObserveTargetHead records an observed external head SHA for a target. If the
// head has ever drifted from the bound target.HeadSHA, the target is permanently
// marked HeadDrifted and non-terminal effect slots are suppressed so even a
// subsequent H -> H2 -> H revert never revives prior approval.
func (e *Engine) ObserveTargetHead(ctx context.Context, fenceTerm uint64, ingress IngressContext, targetID, observedHeadSHA string) (*TargetRecord, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)
	if !ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}
	if perr := rejectRemoteHumanOnlyIngress(ingress, "remote_carrier_cannot_observe_target_head"); perr != nil {
		return nil, perr
	}
	var (
		updated       *TargetRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, fenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		target, ok := tx.GetTarget(targetID)
		if !ok {
			outErr = NewError(CodeNotFound, nil, "target %q not found", targetID)
			return outErr
		}
		if target.HeadSHA != "" && observedHeadSHA != "" && observedHeadSHA != target.HeadSHA && !target.HeadDrifted {
			target.HeadDrifted = true
			target.UpdatedAt = now
			tx.PutTarget(target)
			for _, slot := range tx.ListEffectSlotsForBead(target.BeadID) {
				if slot.TargetID == target.TargetID && (slot.State == EffectPlanned || slot.State == EffectQueued) {
					slot.State = EffectSuppressed
					slot.Invalidated = true
					slot.InvalidReason = "head_sha_drifted"
					tx.PutEffectSlot(slot)
				}
			}
			tx.AppendAudit(AuditEntry{
				CommitPos:  tx.Meta().CommitPos + 1,
				Operation:  "target.head_drifted",
				Actor:      ingress.PrincipalID,
				ObjectID:   target.TargetID,
				Outcome:    observedHeadSHA,
				RecordedAt: now,
			})
			if perr := e.sealTxWithWitness(ctx, tx, now, "target.head_drifted", &witnessSealed); perr != nil {
				outErr = perr
				return perr
			}
		}
		cp := *target
		updated = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return updated, nil
}

type ReconcileEffectSlotRequest struct {
	FenceTerm            uint64
	Ingress              IngressContext
	TargetID             string
	SlotID               string
	Outcome              EffectState // EffectIndeterminate | EffectSucceeded | EffectFailed | EffectPlanned (only if proved not applied & delayed sends excluded)
	ProbeProvedApplied   bool
	ProbeProvedNotSent   bool
	DelayedSendsExcluded bool
	Evidence             *string
}

func (e *Engine) ReconcileEffectSlot(ctx context.Context, req ReconcileEffectSlotRequest) (*EffectSlotRecord, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}
	if perr := rejectRemoteHumanOnlyIngress(req.Ingress, "remote_carrier_cannot_reconcile_effect_slot"); perr != nil {
		return nil, perr
	}

	var (
		updated       *EffectSlotRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		slot, ok := tx.GetEffectSlot(req.TargetID, req.SlotID)
		if !ok {
			outErr = NewError(CodeNotFound, nil, "effect slot %s/%s not found", req.TargetID, req.SlotID)
			return outErr
		}
		// Once admitted, NEVER transition to suppressed/canceled!
		if req.Outcome == EffectSuppressed {
			if slot.State == EffectAdmitted || slot.State == EffectSucceeded || slot.State == EffectIndeterminate {
				outErr = NewError(CodeAlreadyAdmitted, map[string]any{
					"slot_id":    slot.SlotID,
					"state":      string(slot.State),
					"receipt_id": slot.ReceiptID,
				}, "Admitted or indeterminate slot %s cannot transition to suppressed.", slot.SlotID)
				return outErr
			}
			outErr = NewError(CodeInvalidTransition, map[string]any{
				"reason":  "invalid_effect_reconcile_transition",
				"slot_id": slot.SlotID,
				"from":    string(slot.State),
				"to":      string(req.Outcome),
			}, "Effect slot %s cannot reconcile from %s to %s.", slot.SlotID, slot.State, req.Outcome)
			return outErr
		}
		switch req.Outcome {
		case EffectIndeterminate:
			if slot.State != EffectAdmitted && slot.State != EffectIndeterminate {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":  "invalid_effect_reconcile_transition",
					"slot_id": slot.SlotID,
					"from":    string(slot.State),
					"to":      string(req.Outcome),
				}, "Effect slot %s cannot transition from %s to indeterminate.", slot.SlotID, slot.State)
				return outErr
			}
			slot.State = EffectIndeterminate
		case EffectSucceeded:
			if slot.State != EffectAdmitted && slot.State != EffectIndeterminate {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":  "invalid_effect_reconcile_transition",
					"slot_id": slot.SlotID,
					"from":    string(slot.State),
					"to":      string(req.Outcome),
				}, "Effect slot %s cannot transition from %s to succeeded.", slot.SlotID, slot.State)
				return outErr
			}
			if slot.State == EffectIndeterminate && !req.ProbeProvedApplied {
				outErr = NewError(CodeEffectIndeterminate, map[string]any{
					"slot_id": slot.SlotID,
					"state":   string(EffectIndeterminate),
				}, "Indeterminate slot %s requires correlated probe proving applied before recording succeeded.", slot.SlotID)
				return outErr
			}
			slot.State = EffectSucceeded
			slot.Evidence = req.Evidence
		case EffectFailed:
			if slot.State != EffectAdmitted && slot.State != EffectIndeterminate {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":  "invalid_effect_reconcile_transition",
					"slot_id": slot.SlotID,
					"from":    string(slot.State),
					"to":      string(req.Outcome),
				}, "Effect slot %s cannot transition from %s to failed.", slot.SlotID, slot.State)
				return outErr
			}
			if slot.State == EffectIndeterminate && (!req.ProbeProvedNotSent || !req.DelayedSendsExcluded) {
				outErr = NewError(CodeEffectIndeterminate, map[string]any{
					"slot_id": slot.SlotID,
					"state":   string(EffectIndeterminate),
				}, "Indeterminate slot %s requires correlated probe proving non-application and delayed-send exclusion before recording failed.", slot.SlotID)
				return outErr
			}
			slot.State = EffectFailed
			slot.Evidence = req.Evidence
		case EffectPlanned:
			if slot.State != EffectIndeterminate || slot.Invalidated {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":  "cannot_reset_slot_to_planned",
					"slot_id": slot.SlotID,
					"from":    string(slot.State),
					"to":      string(EffectPlanned),
				}, "Effect slot %s in state %s cannot be reset to planned.", slot.SlotID, slot.State)
				return outErr
			}
			if !req.ProbeProvedNotSent || !req.DelayedSendsExcluded || !IsBeforeCutoff(now, slot.UseUntil) {
				outErr = NewError(CodeEffectIndeterminate, map[string]any{
					"slot_id": slot.SlotID,
					"state":   string(EffectIndeterminate),
				}, "Indeterminate slot %s cannot be retried without proof of non-application, delayed-send exclusion, and live use_until.", slot.SlotID)
				return outErr
			}
			slot.State = EffectPlanned
		default:
			outErr = NewError(CodeInvalidRequest, nil, "unsupported reconcile outcome %q", req.Outcome)
			return outErr
		}
		tx.PutEffectSlot(slot)
		tx.AppendAudit(AuditEntry{
			CommitPos:  tx.Meta().CommitPos + 1,
			Operation:  "effect.reconcile",
			Actor:      req.Ingress.PrincipalID,
			ObjectID:   EffectSlotKey(slot.TargetID, slot.SlotID),
			Outcome:    string(slot.State),
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "effect.reconcile", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *slot
		updated = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return updated, nil
}

// ---------------------------------------------------------------------------
// H3 Object-Specific Cancellation (S / Q / T / D / X Preserving RUN:)

type CancelObjectRequest struct {
	FenceTerm        uint64
	Ingress          IngressContext
	PrincipalRevoked bool
	TargetKind       ObjectKind
	TargetID         string
	SlotID           string // when TargetKind == ObjectEffectSlot
	BeadID           string
	IdempotencyKey   string
	Reason           string
}

// CancelObject enforces H3 object-specific cancellation across S, Q, T, D, and X,
// preserving RUN: obligations intact on both sides of cancellation.
func (e *Engine) CancelObject(ctx context.Context, req CancelObjectRequest) (*CancellationRecord, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	if !req.Ingress.Authenticated || req.PrincipalRevoked {
		return nil, GenericNotAuthorizedError("unauthenticated_or_revoked")
	}
	// Tap/T2b and remote devices have no general cancel/delivery/effect verb.
	if perr := rejectRemoteHumanOnlyIngress(req.Ingress, "tap_cannot_cancel"); perr != nil {
		return nil, perr
	}
	if req.IdempotencyKey == "" {
		return nil, NewError(CodeInvalidRequest, nil, "idempotency_key is required for cancellation")
	}

	var (
		rec           *CancellationRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		meta := tx.Meta()
		keyHash := HashIdempotencyKey(meta.HistoryLineage, req.Ingress.PrincipalID, "object.cancel."+string(req.TargetKind), req.IdempotencyKey)
		reqDigest := SHA256Digest([]byte(string(req.TargetKind) + ":" + req.TargetID + ":" + req.SlotID))
		if existing, ok := tx.GetIdempotency(keyHash); ok {
			if existing.RequestDigest != reqDigest {
				outErr = NewError(CodeKeyConflict, nil, "idempotency key reused with different cancel target")
				return outErr
			}
			var saved CancellationRecord
			if err := json.Unmarshal(existing.ResponseJSON, &saved); err == nil {
				rec = &saved
				return nil
			}
		}

		var (
			disposition string
			beadID      = req.BeadID
			incarnation = 1
		)
		switch req.TargetKind {
		case ObjectSubmission:
			sub, ok := tx.GetSubmission(req.TargetID)
			if !ok {
				outErr = NewError(CodeNotFound, nil, "submission %q not found", req.TargetID)
				return outErr
			}
			beadID = sub.BeadID
			if sub.State == SubmissionAccepted {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":        "too_late_decision_committed",
					"submission_id": sub.SubmissionID,
					"receipt_id":    sub.ReceiptID,
				}, "Submission %s already committed receipt %s; answer cannot be canceled.", sub.SubmissionID, sub.ReceiptID)
				return outErr
			}
			sub.State = SubmissionCanceled
			sub.UpdatedAt = now
			tx.PutSubmission(sub)
			disposition = "canceled"

		case ObjectRun:
			tr, ok := tx.GetTarget(req.TargetID)
			if !ok {
				outErr = NewError(CodeNotFound, nil, "target %q not found", req.TargetID)
				return outErr
			}
			beadID = tr.BeadID
			incarnation = tr.BeadIncarnation
			if tr.Terminal {
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason": "target_already_terminal",
					"state":  string(tr.State),
				}, "Target %s is already terminal (%s).", tr.TargetID, tr.State)
				return outErr
			}
			// Check slots belonging to this target: if any slot is indeterminate or admitted, fail accordingly!
			slots := tx.ListEffectSlotsForTarget(tr.TargetID)
			for _, slot := range slots {
				if slot.State == EffectIndeterminate {
					outErr = NewError(CodeEffectIndeterminate, map[string]any{
						"target_kind": string(ObjectEffectSlot),
						"target_id":   slot.SlotID,
						"slot_id":     slot.SlotID,
						"state":       string(EffectIndeterminate),
						"receipt_id":  slot.ReceiptID,
					}, "Target effect slot %s is IN_DOUBT (indeterminate); cannot cancel until reconciled.", slot.SlotID)
					return outErr
				}
				if slot.State == EffectAdmitted || slot.State == EffectSucceeded {
					pendingObls := pendingOblIDsForBead(tx, beadID)
					outErr = buildAlreadyAdmittedError(slot, pendingObls)
					return outErr
				}
			}
			// Advance cancel_gen, mark target stopped, suppress future slots, and
			// terminalize owned OPEN Q as target_canceled WITHOUT touching RUN: obligations or R!
			tr.CancelGen++
			tr.Canceled = true
			tr.Terminal = true
			tr.State = RunStateBlocked
			finished := now
			tr.FinishedAt = &finished
			tr.UpdatedAt = now
			tx.PutTarget(tr)

			for _, slot := range slots {
				if slot.State == EffectPlanned || slot.State == EffectQueued {
					slot.State = EffectSuppressed
					slot.Invalidated = true
					slot.InvalidReason = "target_canceled"
					tx.PutEffectSlot(slot)
				}
			}
			beadRec, hasBead := tx.GetBead(beadID)
			for _, dec := range tx.ListDecisionsForBead(beadID) {
				if dec.State == DecisionOpen && (dec.OwnedByTargetID == tr.TargetID || (dec.OwnedByTargetID == "" && dec.TargetRef == tr.TargetID)) {
					dec.State = DecisionTargetCanceled
					dec.DispositionHoldReason = "target_canceled:" + req.Reason
					tx.PutDecision(dec)
					if hasBead && beadRec.ActiveDecisionID == dec.DecisionID {
						beadRec.ActiveDecisionID = ""
						tx.PutBead(beadRec)
					}
				}
			}
			disposition = "target_canceled"

		case ObjectMessageDelivery:
			del, ok := tx.GetDelivery(req.TargetID)
			if !ok {
				outErr = NewError(CodeNotFound, nil, "delivery %q not found", req.TargetID)
				return outErr
			}
			beadID = del.BeadID
			switch del.State {
			case DeliveryPending:
				del.State = DeliverySuppressed
				del.ReconciliationMarker = "delivery_suppressed:" + req.Reason
				tx.PutDelivery(del)
				disposition = "delivery_suppressed"
			case DeliveryDelivered:
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"reason":      "too_late_already_delivered",
					"delivery_id": del.DeliveryID,
				}, "Delivery %s was already handed off/delivered.", del.DeliveryID)
				return outErr
			case DeliveryClaimed, DeliveryUnknown:
				del.State = DeliveryUnknown
				tx.PutDelivery(del)
				disposition = "delivery_unknown"
			case DeliverySuppressed:
				disposition = "delivery_suppressed"
			}

		case ObjectEffectSlot:
			slot, ok := tx.GetEffectSlot(req.TargetID, req.SlotID)
			if !ok {
				outErr = NewError(CodeNotFound, nil, "effect slot %s/%s not found", req.TargetID, req.SlotID)
				return outErr
			}
			beadID = slot.BeadID
			incarnation = slot.BeadIncarnation
			switch slot.State {
			case EffectIndeterminate:
				outErr = NewError(CodeEffectIndeterminate, map[string]any{
					"target_kind": string(ObjectEffectSlot),
					"target_id":   slot.SlotID,
					"slot_id":     slot.SlotID,
					"state":       string(EffectIndeterminate),
					"receipt_id":  slot.ReceiptID,
				}, "Target effect slot %s is IN_DOUBT (indeterminate).", slot.SlotID)
				return outErr
			case EffectAdmitted, EffectSucceeded:
				// Exact Golden G3 Block 1 409 already_admitted!
				pendingObls := pendingOblIDsForBead(tx, beadID)
				outErr = buildAlreadyAdmittedError(slot, pendingObls)
				return outErr
			case EffectPlanned, EffectQueued:
				slot.State = EffectSuppressed
				slot.Invalidated = true
				slot.InvalidReason = "slot_canceled:" + req.Reason
				tx.PutEffectSlot(slot)
				disposition = "suppressed"
			case EffectSuppressed:
				disposition = "suppressed"
			default:
				outErr = NewError(CodeInvalidTransition, map[string]any{
					"slot_id": slot.SlotID,
					"state":   string(slot.State),
				}, "Effect slot %s cannot be canceled in state %s.", slot.SlotID, slot.State)
				return outErr
			}

		default:
			outErr = NewError(CodeInvalidRequest, nil, "unsupported cancel target_kind %q", req.TargetKind)
			return outErr
		}

		c := &CancellationRecord{
			CancelID:        e.nextID("cnl"),
			TargetKind:      req.TargetKind,
			TargetID:        req.TargetID,
			BeadID:          beadID,
			Incarnation:     incarnation,
			PrincipalID:     req.Ingress.PrincipalID,
			Reason:          req.Reason,
			IdempotencyHash: keyHash,
			Disposition:     disposition,
			CreatedAt:       now,
		}
		tx.PutCancellation(c)
		rawC, _ := marshalNoEscape(c)
		tx.PutIdempotency(&IdempotencyRecord{
			KeyHash:        keyHash,
			Lineage:        meta.HistoryLineage,
			PrincipalID:    req.Ingress.PrincipalID,
			Operation:      "object.cancel." + string(req.TargetKind),
			ClientKey:      req.IdempotencyKey,
			RequestDigest:  reqDigest,
			Status:         disposition,
			AcceptedAt:     now,
			ResponseJSON:   rawC,
			Tombstone:      true,
			TombstoneState: disposition,
		})
		tx.AppendAudit(AuditEntry{
			CommitPos:  meta.CommitPos + 1,
			Operation:  "object.cancel." + string(req.TargetKind),
			Actor:      req.Ingress.PrincipalID,
			ObjectID:   req.TargetID,
			Outcome:    disposition,
			Reason:     req.Reason,
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "object.cancel", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		rec = c
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return rec, nil
}

func pendingOblIDsForBead(tx StoreTx, beadID string) []string {
	out := make([]string, 0)
	for _, obl := range tx.ListObligationsForBead(beadID) {
		if obl.State == ObligationPending {
			out = append(out, obl.ObligationID)
		}
	}
	slices.Sort(out)
	return out
}

func buildAlreadyAdmittedError(slot *EffectSlotRecord, pendingObls []string) *ProtocolError {
	return newOrderedError(
		CodeAlreadyAdmitted,
		fmt.Sprintf("Target effect slot %s was already admitted; committed receipt %s and pending RUN: obligations remain intact.", slot.SlotID, slot.ReceiptID),
		detailField{Key: "target_kind", Val: string(ObjectEffectSlot)},
		detailField{Key: "target_id", Val: slot.SlotID},
		detailField{Key: "slot_id", Val: slot.SlotID},
		detailField{Key: "state", Val: string(slot.State)},
		detailField{Key: "receipt_id", Val: slot.ReceiptID},
		detailField{Key: "pending_obligations_unchanged", Val: pendingObls},
	)
}
