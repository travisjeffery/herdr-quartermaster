package waitauthority

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// CloseMode selects which close path is requested at ApplyWait.
type CloseMode string

const (
	CloseModeDelegated          CloseMode = "delegated_close"
	CloseModeDirectHumanEval    CloseMode = "direct_local_operator"
	CloseModeStandaloneVerifier CloseMode = "standalone_verifier_cli"
	CloseModeHelperCleanup      CloseMode = "helper_cleanup"
	CloseModeRawWriter          CloseMode = "raw_writer"
	CloseModeExemptProven       CloseMode = "exempt_proven"
)

// CloseBeadRequest is the unified storage-owner close request guarding EVERY
// non-closed (open | in_progress | blocked | needs_me | paused) -> closed transition.
type CloseBeadRequest struct {
	FenceTerm uint64
	Ingress   IngressContext
	Mode      CloseMode
	// WriterKind identifies direct/helper callers: "raw_sql", "bd_close",
	// "bd_proxy", "verify", "orphanfinish", "ticker", "stale_binary",
	// "maintenance", "job", "reviewloop", "council", "worker", "coordinator", "operator".
	WriterKind string
	Executor   *Actor
	BeadID     string
	Reason     string

	// Path 1 (human_evaluated) fields:
	EvalChallengeID               string
	EvalNonce                     string
	PriorFailuresAcknowledged     []string
	EvaluatedDeliverableDigest    string
	EvaluatedEvidenceBundleDigest string
	OperatorProof                 *OperatorProof
	AttestationIDHint             string // optional deterministic test ID

	// Path 2 (standalone verifier) fields:
	AutonomyLevel     int
	CandidateVerdict  *CandidateVerdictInput
	ReusePriorVerdict bool

	// Typed helper cleanup fields (reviewloop / council ONLY on typed helper sub-beads):
	HelperArtifactSHA256 string
}

// CloseBeadResponse wraps the full stored/privileged commit record and the
// caller-appropriate wire projection (Tier (b) minimal 9-key ack vs Tier (c) full).
type CloseBeadResponse struct {
	StoredRecord any
	WireResponse any
}

// StandaloneVerifierCloseRecord is the exact G5(c) non-delegated local close
// commit record.
type StandaloneVerifierCloseRecord struct {
	V                 int               `json:"v"`
	AuthorityGrade    AuthorityGrade    `json:"authority_grade"`
	CloseMode         string            `json:"close_mode"`
	Bead              string            `json:"bead"`
	TaskState         BeadStatus        `json:"task_state"`
	ExemptAdmissions  int               `json:"exempt_admissions"`
	CloseAdmissions   int               `json:"close_admissions"`
	UserFacingMessage string            `json:"user_facing_message"`
	Authorization     AuthorizationView `json:"authorization"`
	CloseProof        CloseProofRecord  `json:"close_proof"`
}

// DirectHumanEvalCloseRecord is the exact G6(c) stored / privileged-operator
// Path 1 close commit record.
type DirectHumanEvalCloseRecord struct {
	V                 int               `json:"v"`
	AuthorityGrade    AuthorityGrade    `json:"authority_grade"`
	CloseMode         string            `json:"close_mode"`
	Bead              string            `json:"bead"`
	TaskState         BeadStatus        `json:"task_state"`
	ExemptAdmissions  int               `json:"exempt_admissions"`
	CloseAdmissions   int               `json:"close_admissions"`
	UserFacingMessage string            `json:"user_facing_message"`
	Authorization     AuthorizationView `json:"authorization"`
	CloseProof        CloseProofRecord  `json:"close_proof"`
}

// HelperCleanupCloseRecord records a valid typed helper sub-bead closure.
type HelperCleanupCloseRecord struct {
	V                    int            `json:"v"`
	AuthorityGrade       AuthorityGrade `json:"authority_grade"`
	CloseMode            string         `json:"close_mode"`
	Bead                 string         `json:"bead"`
	BeadKind             BeadKind       `json:"bead_kind"`
	TaskState            BeadStatus     `json:"task_state"`
	ExemptAdmissions     int            `json:"exempt_admissions"`
	CloseAdmissions      int            `json:"close_admissions"`
	HelperArtifactSHA256 string         `json:"helper_artifact_sha256"`
}

// NewDelegatedCloseDisabledError builds the exact Golden G4a 503 error.
func NewDelegatedCloseDisabledError(taskState BeadStatus) *ProtocolError {
	if taskState == "" {
		taskState = BeadStatusOpen
	}
	return newOrderedError(
		CodeUnsupportedAuthority,
		"Delegated CLOSE is unconditionally disabled under V2-Auth (D1 Option 2). Close via standalone verifier close (`quartermaster close --by worker|coordinator`) or, where separate-custody operator capability is provisioned, direct Path 1 operator evaluation.",
		detailField{Key: "verb", Val: "CLOSE"},
		detailField{Key: "reason", Val: "delegated_close_disabled"},
		detailField{Key: "required_stage", Val: "V2-Auth"},
		detailField{Key: "required_gate", Val: "D1"},
		detailField{Key: "exempt_admissions", Val: 0},
		detailField{Key: "close_admissions", Val: 0},
		detailField{Key: "task_state", Val: string(taskState)},
	)
}

// ValidateDirectStatusTransition enforces the storage-owner close gate against
// any direct non-closed -> closed transition outside ApplyWait across any
// non-closed status (case-insensitive, trimmed).
func ValidateDirectStatusTransition(from, to BeadStatus, hasApplyWaitStamp bool) *ProtocolError {
	if !strings.EqualFold(strings.TrimSpace(string(to)), string(BeadStatusClosed)) {
		return nil
	}
	if hasApplyWaitStamp {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(string(from)), string(BeadStatusClosed)) {
		return NewError(CodeNotAuthorized, map[string]any{
			"reason":            "direct_close_forbidden",
			"from_status":       string(from),
			"to_status":         string(to),
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Direct non-closed (%s) -> closed transition is forbidden outside ApplyWait.", from)
	}
	return nil
}

// CloseBead enforces the storage-owner close gate across all five active bead
// statuses (open, in_progress, blocked, needs_me, paused).
func (e *Engine) CloseBead(ctx context.Context, req CloseBeadRequest) (*CloseBeadResponse, *ProtocolError) {
	// 1. Check barrier / STOPPED state before any close admission (except Tier (a)
	// unauthenticated pre-lookup auth checks for Path 1).
	if req.Mode == CloseModeDirectHumanEval {
		return e.closeBeadHumanEval(ctx, req)
	}

	// Unauthenticated / unentitled callers fail auth FIRST (zero-disclosure 403).
	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}
	// Tap/T2b and remote human-eval devices may only use CloseModeDirectHumanEval
	// (and tap never closes at all); never helper cleanup, verifier, or delegated close.
	if perr := rejectRemoteHumanOnlyIngress(req.Ingress, "remote_carrier_cannot_close_non_human_eval"); perr != nil {
		return nil, perr
	}

	// Unconditionally reject delegated CLOSE (D1 Option 2) and exempt_proven.
	if req.Mode == CloseModeDelegated || req.WriterKind == "job" {
		if perr := e.checkBarrierActive(ctx); perr != nil {
			return nil, perr
		}
		taskState := BeadStatusOpen
		_ = e.store.RunTx(ctx, func(tx StoreTx) error {
			if b, ok := tx.GetBead(req.BeadID); ok {
				taskState = b.Status
			}
			return nil
		})
		return nil, NewDelegatedCloseDisabledError(taskState)
	}

	if req.Mode == CloseModeExemptProven {
		return nil, NewError(CodeUnsupportedAuthority, map[string]any{
			"reason":            "exempt_proven_unreachable",
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "exempt_proven close path is disabled and unreachable under D1 Option 2.")
	}

	// Positively exclude forbidden direct close writers across ALL 5 active statuses.
	switch req.WriterKind {
	case "raw_sql", "bd_close", "bd_proxy", "orphanfinish", "ticker", "stale_binary", "maintenance":
		return nil, NewError(CodeNotAuthorized, map[string]any{
			"reason":            "excluded_close_writer",
			"writer":            req.WriterKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Close writer %q is positively excluded from closing beads at storage.", req.WriterKind)
	case "verify":
		return nil, NewError(CodeUnsupportedAuthority, map[string]any{
			"reason":            "verify_close_excluded",
			"writer":            req.WriterKind,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "verify.go is advisory flag-only and excluded from closing beads at storage.")
	}
	if req.Mode == CloseModeRawWriter {
		return nil, NewError(CodeNotAuthorized, map[string]any{
			"reason":            "direct_close_forbidden",
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Direct raw close is forbidden at storage.")
	}

	if req.Mode == CloseModeHelperCleanup || req.WriterKind == "reviewloop" || req.WriterKind == "council" {
		return e.closeBeadHelperCleanup(ctx, req)
	}

	if req.Mode == CloseModeStandaloneVerifier {
		return e.closeBeadStandaloneVerifier(ctx, req)
	}

	return nil, NewError(CodeInvalidRequest, map[string]any{
		"reason":            "unknown_close_mode",
		"exempt_admissions": 0,
		"close_admissions":  0,
	}, "Unsupported close mode %q.", req.Mode)
}

func (e *Engine) closeBeadHelperCleanup(ctx context.Context, req CloseBeadRequest) (*CloseBeadResponse, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	var (
		resp          *CloseBeadResponse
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
				"task_state":        string(bead.Status),
				"exempt_admissions": 0,
				"close_admissions":  0,
			}, "bead %q is not in an active non-closed status", req.BeadID)
			return outErr
		}
		// Strictly confine reviewloop/council to their own typed helper sub-beads;
		// NEVER close kind == "task" beads!
		requiredKind := BeadKind("")
		switch req.WriterKind {
		case "reviewloop":
			requiredKind = BeadKindInternalReviewHelper
		case "council":
			requiredKind = BeadKindInternalCouncilHelper
		default:
			outErr = NewError(CodeNotAuthorized, map[string]any{
				"reason":            "excluded_close_writer",
				"exempt_admissions": 0,
				"close_admissions":  0,
			}, "helper cleanup requires reviewloop or council writer")
			return outErr
		}
		if bead.Kind != requiredKind {
			outErr = NewError(CodeNotAuthorized, map[string]any{
				"reason":            "helper_writer_task_close_forbidden",
				"writer":            req.WriterKind,
				"bead_kind":         string(bead.Kind),
				"required_kind":     string(requiredKind),
				"task_state":        string(bead.Status),
				"exempt_admissions": 0,
				"close_admissions":  0,
			}, "Helper writer %q may close only %s sub-beads, never kind=%q.", req.WriterKind, requiredKind, bead.Kind)
			return outErr
		}
		if !ValidateSHA256Digest(req.HelperArtifactSHA256) {
			outErr = NewError(CodeCloseUnproven, map[string]any{
				"reason":            "missing_frozen_helper_artifact_digest",
				"exempt_admissions": 0,
				"close_admissions":  0,
			}, "Helper cleanup requires a valid frozen artifact sha256 digest.")
			return outErr
		}
		if perr := checkNoPendingObligationsOrHoldsForClose(tx, bead); perr != nil {
			outErr = perr
			return perr
		}

		bead.Status = BeadStatusClosed
		bead.CloseAdmissions++
		closedAt := now
		bead.ClosedAt = &closedAt
		bead.CloseReason = req.Reason
		tx.PutBead(bead)

		tx.AppendAudit(AuditEntry{
			CommitPos:  tx.Meta().CommitPos + 1,
			Operation:  "bead.close.helper_cleanup",
			Actor:      req.WriterKind,
			ObjectID:   bead.BeadID,
			Outcome:    "closed",
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "bead.close.helper_cleanup", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		rec := HelperCleanupCloseRecord{
			V:                    ProtocolVersion,
			AuthorityGrade:       AuthorityGradeAuthoritativeV2,
			CloseMode:            string(CloseModeHelperCleanup),
			Bead:                 bead.BeadID,
			BeadKind:             bead.Kind,
			TaskState:            BeadStatusClosed,
			ExemptAdmissions:     0,
			CloseAdmissions:      1,
			HelperArtifactSHA256: req.HelperArtifactSHA256,
		}
		resp = &CloseBeadResponse{StoredRecord: rec, WireResponse: rec}
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return resp, nil
}

// closeBeadHumanEval implements Path 1 (human_evaluated) with full Phase 3a
// auth-before-lookup zero disclosure, three-tier caller separation, per-bead
// challenge binding, and closed minimal 9-key Tier (b) carrier ack.
func (e *Engine) closeBeadHumanEval(ctx context.Context, req CloseBeadRequest) (*CloseBeadResponse, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	// Phase 3a: Transport auth, operation-socket/remote-device custody, and
	// provisioning check STRICTLY BEFORE any protected bead/challenge lookup
	// (protected_lookups == 0).
	tier := req.Ingress.ClassifyCallerTier()

	// Unauthenticated or local worker / wrong socket peer ALWAYS fails pre-lookup
	// with byte-identical sanitized public 403 not_authorized (G6(b)).
	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}

	// Tap/T2b is strictly barred from Path 1 human_eval (B2 operator_eval devices
	// must use MechOperatorDevice, never tap/T2b).
	if req.Ingress.IngressMechanism == MechTap {
		return nil, GenericNotAuthorizedError("tap_cannot_perform_human_eval")
	}

	// Check B1 socket peer FIRST before any provisioning or lookup if arriving on socket.
	if req.Ingress.IngressMechanism == MechOperatorSocket {
		if req.Ingress.TransportRelayed || req.Ingress.SocketScope != ScopeHumanEval {
			return nil, GenericNotAuthorizedError("wrong_socket_scope_or_relayed")
		}
		if !e.custody.HasDistinctOperatorUID() {
			return nil, newHumanEvalUnprovisionedError()
		}
		sockCfg, ok := e.custody.B1Sockets[ScopeHumanEval]
		if !ok || sockCfg.Mode != 0o600 || req.Ingress.SocketMode != 0o600 ||
			!req.Ingress.HasKernelPeerCred || req.Ingress.KernelPeerUID != e.custody.ConfiguredOperatorUID {
			return nil, GenericNotAuthorizedError("wrong_peer_uid")
		}
	}

	// Check remote device custody BEFORE lookup.
	if req.Ingress.RemoteDeviceID != "" {
		dev, ok := e.custody.RemoteDevices[req.Ingress.RemoteDeviceID]
		if !ok || !req.Ingress.RemoteTailnetWhoisMatched || !dev.TailnetWhoisMatched ||
			!req.Ingress.RemoteFC2SelfHostExcluded || !dev.FC2SelfHostExcluded || !dev.allowsScope(ScopeHumanEval) {
			return nil, GenericNotAuthorizedError("remote_device_not_authorized")
		}
		if !dev.ExclusiveNonAgentEndpoint {
			// Never promote Tier (a) unentitled/local-worker callers on shared remote devices.
			if tier == TierAUnentitled {
				return nil, GenericNotAuthorizedError("tier_a_not_authorized")
			}
			if req.OperatorProof == nil {
				if !e.custody.IsProvisionedForScope(ScopeHumanEval) {
					return nil, newHumanEvalUnprovisionedError()
				}
				return nil, newOrderedError(
					CodeNotAuthorized,
					"Path 1 human_evaluated close refused at ApplyWait: remote allowlisted device lacks verified exclusive non-agent endpoint isolation (exclusive_non_agent_endpoint=false) and supplied no independent Mechanism A operator cryptographic proof.",
					detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
					detailField{Key: "reason", Val: "shared_device_requires_operator_proof"},
					detailField{Key: "tailnet_whois_matched", Val: true},
					detailField{Key: "fc2_self_host_excluded", Val: true},
					detailField{Key: "exclusive_non_agent_endpoint", Val: false},
				)
			}
			// Shared remote device carrying Mechanism A proof is downgraded to
			// Tier (b) signed-only carrier (never promoted from Tier (a)).
			if tier == TierCEntitledOperator {
				tier = TierBSignedCarrier
			}
		}
	}

	// Unprovisioned single-UID check: authenticated local installation callers
	// receive G6(a) 503 unsupported_authority with ZERO protected bead state!
	// Unauthenticated/foreign callers already failed generic 403 above.
	if !e.custody.IsProvisionedForScope(ScopeHumanEval) {
		return nil, newHumanEvalUnprovisionedError()
	}

	// Configured installation: Tier (a) callers (including non-exec local workers
	// claiming --by human, unentitled relays, wrong peers) fail closed BEFORE
	// protected lookup (protected_lookups == 0) with exact G6(b) sanitized 403!
	if tier == TierAUnentitled {
		return nil, GenericNotAuthorizedError("tier_a_not_authorized")
	}

	// Relays are signed-only (cannot use keyless B1 or omit Mechanism A proof).
	if req.Ingress.TransportRelayed && req.OperatorProof == nil {
		return nil, GenericNotAuthorizedError("relay_requires_mechanism_a_signature")
	}

	// Check barrier state (STOPPED refuses all closes with 503 unavailable).
	if perr := e.checkBarrierActive(ctx); perr != nil {
		return nil, perr
	}

	// Phase 3b(i): Purely request-only syntax validation BEFORE lookup (protected_lookups == 0).
	if !ValidateIdentifier(req.BeadID) || !ValidateChallengeID(req.EvalChallengeID) || !ValidateNonce(req.EvalNonce) {
		if tier == TierBSignedCarrier {
			return nil, GenericNotAuthorizedError("invalid_request")
		}
		return nil, invalidIdentifierErr(ScopeHumanEval, "human_eval request identifier violates printable-ASCII grammar")
	}
	if req.OperatorProof != nil && req.OperatorProof.OperatorChannelID != "" && !ValidateIdentifier(req.OperatorProof.OperatorChannelID) {
		if tier == TierBSignedCarrier {
			return nil, GenericNotAuthorizedError("invalid_identifier_alphabet")
		}
		return nil, invalidIdentifierErr(ScopeHumanEval, "operator_channel_id violates printable-ASCII grammar")
	}
	priorDigest, priorNorm, perr := ComputePriorFailuresAcknowledgedDigest(req.PriorFailuresAcknowledged)
	if perr != nil {
		if tier == TierBSignedCarrier {
			return nil, GenericNotAuthorizedError("invalid_identifier_alphabet")
		}
		return nil, perr
	}
	if !ValidateSHA256Digest(req.EvaluatedDeliverableDigest) || !ValidateSHA256Digest(req.EvaluatedEvidenceBundleDigest) {
		if tier == TierBSignedCarrier {
			return nil, GenericNotAuthorizedError("invalid_digest")
		}
		return nil, invalidIdentifierErr(ScopeHumanEval, "evaluated deliverable/evidence digest must match ^sha256:[0-9a-f]{64}$")
	}

	var (
		resp          *CloseBeadResponse
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}

		// Phase 3b(ii): Scoped lookup (protected_lookups >= 1).
		chg, chgOK := tx.GetChallenge(req.EvalChallengeID)
		if !chgOK {
			outErr = redactForTier(tier, NewError(CodeNotFound, nil, "eval challenge %q not found", req.EvalChallengeID), "not_found")
			return outErr
		}
		if chg.Scope != ScopeHumanEval {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				fmt.Sprintf("Path 1 human_eval close refused: wrong capability scope %q on challenge %s.", chg.Scope, req.EvalChallengeID),
				detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
				detailField{Key: "reason", Val: "operator_capability_scope_mismatch"},
			), "operator_capability_scope_mismatch")
			return outErr
		}
		if req.OperatorProof != nil && req.OperatorProof.ClaimedScope != "" && req.OperatorProof.ClaimedScope != ScopeHumanEval {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				fmt.Sprintf("Path 1 human_eval close refused: wrong capability scope %q supplied.", req.OperatorProof.ClaimedScope),
				detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
				detailField{Key: "reason", Val: "operator_capability_scope_mismatch"},
			), "operator_capability_scope_mismatch")
			return outErr
		}

		bead, beadOK := tx.GetBead(req.BeadID)
		if !beadOK {
			outErr = redactForTier(tier, NewError(CodeNotFound, nil, "bead %q not found", req.BeadID), "not_found")
			return outErr
		}

		// Per-bead non-transferability check: reusing bead 1's challenge on bead 2 fails closed!
		if chg.BeadID != bead.BeadID || chg.BeadIncarnation != bead.Incarnation ||
			chg.CriteriaRev != bead.CriteriaRev || chg.CriteriaDigest != bead.CriteriaDigest {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				"Path 1 human_eval challenge binding mismatch (per-bead non-transferable capability).",
				detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
				detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
				detailField{Key: "mismatch_case", Val: "per_bead_binding_mismatch"},
			), "per_bead_binding_mismatch")
			return outErr
		}

		// Symmetric channel-mechanism & operator_channel_id binding.
		ingressMech, ingressChannelID, bindErr := e.resolveHumanEvalIngressChannel(req)
		if bindErr != nil {
			outErr = redactForTier(tier, bindErr, "channel_binding_failed")
			return outErr
		}
		if ingressMech != chg.ChannelMechanism || ingressChannelID != chg.OperatorChannelID {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				"Path 1 human_eval refused: channel mechanism or operator_channel_id does not match frozen challenge.",
				detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
				detailField{Key: "reason", Val: "channel_mechanism_mismatch"},
				detailField{Key: "ingress_channel_mechanism", Val: string(ingressMech)},
				detailField{Key: "challenge_channel_mechanism", Val: string(chg.ChannelMechanism)},
			), "channel_mechanism_mismatch")
			return outErr
		}

		// Verify nonce, payload bindings, expiry, unspent state BEFORE spending.
		if chg.Nonce != req.EvalNonce {
			outErr = redactForTier(tier, NewError(CodeNotAuthorized, map[string]any{
				"operation_scope": string(ScopeHumanEval),
				"reason":          "operator_proof_payload_mismatch",
			}, "eval_nonce mismatch"), "nonce_mismatch")
			return outErr
		}
		if chg.EvaluatedDeliverableDigest != req.EvaluatedDeliverableDigest ||
			chg.EvaluatedEvidenceBundleDigest != req.EvaluatedEvidenceBundleDigest ||
			chg.PriorFailuresAcknowledgedDigest != priorDigest ||
			(bead.DeliverableDigest != "" && bead.DeliverableDigest != req.EvaluatedDeliverableDigest) ||
			(bead.EvidenceBundleDigest != "" && bead.EvidenceBundleDigest != req.EvaluatedEvidenceBundleDigest) {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				"Path 1 human_eval refused: deliverable, evidence, or acknowledged prior-failure digest mismatch.",
				detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
				detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
			), "operator_proof_payload_mismatch")
			return outErr
		}
		// Enforce that PriorFailuresAcknowledged covers EVERY recorded verifier
		// failure on the bead so no prior failure is silently dropped on Path 1 close.
		if len(bead.VerifierFailures) > 0 {
			ackSet := make(map[string]struct{}, len(priorNorm))
			for _, id := range priorNorm {
				ackSet[id] = struct{}{}
			}
			var unacked []string
			for _, f := range bead.VerifierFailures {
				if _, ok := ackSet[f.VerdictID]; !ok {
					unacked = append(unacked, f.VerdictID)
				}
			}
			if len(unacked) > 0 {
				outErr = redactForTier(tier, newOrderedError(
					CodeCloseUnproven,
					fmt.Sprintf("Path 1 human_eval refused: unacknowledged prior verifier failure(s) %v on bead %s.", unacked, bead.BeadID),
					detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
					detailField{Key: "reason", Val: "unacknowledged_prior_verifier_failures"},
					detailField{Key: "unacknowledged_verdict_ids", Val: unacked},
					detailField{Key: "close_admissions", Val: 0},
				), "unacknowledged_prior_verifier_failures")
				return outErr
			}
		}

		// Strict < expiry check (equality refuses, zero spend).
		if !IsBeforeCutoff(now, chg.ExpiresAt) {
			outErr = redactForTier(tier, newOrderedError(
				CodeNonceExpired,
				fmt.Sprintf("Evaluation challenge %s expired at %s.", chg.ChallengeID, chg.ExpiresAt.UTC().Format(time.RFC3339)),
				detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
				detailField{Key: "expired_token", Val: "eval_nonce"},
				detailField{Key: "eval_challenge_id", Val: chg.ChallengeID},
			), "nonce_expired")
			return outErr
		}

		// Unspent challenge check (internal nonce_spent -> 409 for Tier (c), generic 403 for Tier (b)!).
		if chg.Spent {
			outErr = redactForTier(tier, NewError(CodeNonceSpent, map[string]any{
				"operation_scope":   string(ScopeHumanEval),
				"eval_challenge_id": chg.ChallengeID,
			}, "Evaluation challenge %s was already spent.", chg.ChallengeID), "nonce_spent")
			return outErr
		}

		if !IsActiveStatus(bead.Status) {
			outErr = redactForTier(tier, NewError(CodeInvalidTransition, map[string]any{
				"task_state": string(bead.Status),
			}, "bead %q is already closed", bead.BeadID), "invalid_transition")
			return outErr
		}
		if perr := checkNoPendingObligationsOrHoldsForClose(tx, bead); perr != nil {
			outErr = redactForTier(tier, perr, string(perr.Code))
			return outErr
		}

		// Branch-specific proof verification.
		var (
			attLevel       AttestationLevel
			attVia         AttestationVia
			capKind        string
			operatorName   string
			keyFingerprint *string
			peerUID        *uint32
			deviceID       *string
			signedDigest   *string
		)
		switch chg.ChannelMechanism {
		case MechOperatorSigner:
			if req.OperatorProof == nil {
				outErr = redactForTier(tier, NewError(CodeNotAuthorized, map[string]any{
					"operation_scope": string(ScopeHumanEval),
					"reason":          "operator_capability_missing",
				}, "Mechanism A operator_proof required"), "operator_capability_missing")
				return outErr
			}
			pk, ok := e.custody.MechanismAKeys[chg.OperatorChannelID]
			if !ok || pk.Scope != ScopeHumanEval {
				outErr = redactForTier(tier, NewError(CodeNotAuthorized, map[string]any{
					"operation_scope": string(ScopeHumanEval),
					"reason":          "operator_capability_scope_mismatch",
				}, "pinned key scope mismatch for human_eval"), "operator_capability_scope_mismatch")
				return outErr
			}
			signingIn := HumanEvalSigningInput{
				BeadID:                          bead.BeadID,
				BeadIncarnation:                 int64(bead.Incarnation),
				CriteriaDigest:                  bead.CriteriaDigest,
				CriteriaRev:                     int64(bead.CriteriaRev),
				EvalChallengeID:                 chg.ChallengeID,
				EvalNonce:                       chg.Nonce,
				EvaluatedDeliverableDigest:      req.EvaluatedDeliverableDigest,
				EvaluatedEvidenceBundleDigest:   req.EvaluatedEvidenceBundleDigest,
				ExpiresAt:                       chg.ExpiresAt.UTC().Format(time.RFC3339),
				HistoryLineage:                  chg.HistoryLineage,
				InstallationID:                  chg.InstallationID,
				IssuedAt:                        chg.IssuedAt.UTC().Format(time.RFC3339),
				OperatorChannelID:               chg.OperatorChannelID,
				PriorFailuresAcknowledgedDigest: priorDigest,
			}
			preimage, perr := signingIn.ValidateAndBuildPreimage()
			if perr != nil {
				outErr = redactForTier(tier, perr, "invalid_signing_preimage")
				return outErr
			}
			if !VerifyEd25519(pk.PublicKey, preimage, req.OperatorProof.Signature, e.verifyCalls) {
				outErr = redactForTier(tier, newOrderedError(
					CodeNotAuthorized,
					"Path 1 human_eval signature failed verification against single expected canonical signing payload.",
					detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
					detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
					detailField{Key: "mismatch_case", Val: "operator_signature_verification_failed"},
					detailField{Key: "expected_signed_payload_digest", Val: SHA256Digest(preimage)},
					detailField{Key: "signature_verified", Val: false},
				), "operator_signature_verification_failed")
				return outErr
			}
			attLevel = AttestOperatorCapability
			attVia = ViaOperatorSigner
			capKind = "separate_custody_key"
			operatorName = pk.operatorName()
			fp := pk.fingerprint()
			keyFingerprint = &fp
			sd := SHA256Digest(preimage)
			signedDigest = &sd

		case MechOperatorSocket:
			sockCfg := e.custody.B1Sockets[ScopeHumanEval]
			attLevel = AttestOperatorCapability
			attVia = ViaOperatorSocket
			capKind = "separate_uid_peercred_socket"
			operatorName = sockCfg.operatorName()
			uid := req.Ingress.KernelPeerUID
			peerUID = &uid

		case MechOperatorDevice:
			dev, ok := e.custody.RemoteDevices[req.Ingress.RemoteDeviceID]
			if !ok || !dev.ExclusiveNonAgentEndpoint || !dev.allowsScope(ScopeHumanEval) ||
				chg.DeviceID == "" || chg.DeviceID != dev.DeviceID {
				outErr = redactForTier(tier, newOrderedError(
					CodeNotAuthorized,
					"Path 1 human_eval refused: remote operator device mismatch.",
					detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
					detailField{Key: "reason", Val: "channel_mechanism_mismatch"},
				), "channel_mechanism_mismatch")
				return outErr
			}
			attLevel = AttestOperatorCapability
			attVia = ViaOperatorDevice
			capKind = "exclusive_remote_operator_device"
			operatorName = dev.operatorName()
			did := dev.DeviceID
			deviceID = &did

		default:
			outErr = redactForTier(tier, NewError(CodeNotAuthorized, nil, "unsupported eval channel mechanism"), "unsupported_mechanism")
			return outErr
		}

		// Atomic spend & commit.
		attID := req.AttestationIDHint
		if attID == "" {
			attID = e.nextID("att")
		}
		spentAt := now
		chg.Spent = true
		chg.SpentAt = &spentAt
		chg.SpentByAttestationID = attID
		tx.PutChallenge(chg)

		humanEval := &HumanEvaluationRecord{
			AttestationID:                   attID,
			EvalChallengeID:                 chg.ChallengeID,
			EvalIssuedAt:                    chg.IssuedAt.UTC().Format(time.RFC3339),
			EvalExpiresAt:                   chg.ExpiresAt.UTC().Format(time.RFC3339),
			Channel:                         string(attVia),
			CapabilityKind:                  capKind,
			KeyFingerprintSHA256:            keyFingerprint,
			PeerUID:                         peerUID,
			DeviceID:                        deviceID,
			SignedPayloadDigest:             signedDigest,
			PriorFailuresAcknowledged:       priorNorm,
			PriorFailuresAcknowledgedDigest: priorDigest,
			EvaluatedDeliverableDigest:      req.EvaluatedDeliverableDigest,
			EvaluatedEvidenceBundleDigest:   req.EvaluatedEvidenceBundleDigest,
		}
		closeProof := CloseProofRecord{
			OwnCompletedPR:           ProofUnproven,
			MergedAtBoundHead:        ProofUnproven,
			RemainingWork:            RemainingNone,
			CleanHoldsAndObligations: ProofProven,
			Verifier:                 VerifierNotRun,
			MissingProof:             []string{},
			BeadIncarnation:          bead.Incarnation,
			CriteriaRev:              bead.CriteriaRev,
			CriteriaDigest:           bead.CriteriaDigest,
			VerifierDetail:           nil,
			HumanEvaluation:          humanEval,
			CheckedAt:                now.Format(time.RFC3339),
		}

		bead.Status = BeadStatusClosed
		bead.CloseAdmissions++
		bead.LastCloseEvalState = EvalHumanEvaluated
		bead.CloseProof = &closeProof
		closedAt := now
		bead.ClosedAt = &closedAt
		bead.CloseReason = req.Reason
		tx.PutBead(bead)

		tx.AppendAudit(AuditEntry{
			CommitPos:  tx.Meta().CommitPos + 1,
			Operation:  "bead.close.human_eval",
			Actor:      operatorName,
			ObjectID:   bead.BeadID,
			Outcome:    "closed",
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "bead.close.human_eval", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}

		opActor := &Actor{
			Kind:        "operator",
			Name:        operatorName,
			Attestation: Attestation{Level: attLevel, Via: attVia},
		}
		msg := fmt.Sprintf("Direct Path 1 operator close admitted via storage-verified separate-custody operator capability (%s, challenge %s)", attID, chg.ChallengeID)
		if len(priorNorm) > 0 {
			msg += fmt.Sprintf("; prior verifier failure %s acknowledged.", strings.Join(priorNorm, ", "))
		} else {
			msg += "."
		}
		stored := DirectHumanEvalCloseRecord{
			V:                 ProtocolVersion,
			AuthorityGrade:    AuthorityGradeAuthoritativeV2,
			CloseMode:         string(CloseModeDirectHumanEval),
			Bead:              bead.BeadID,
			TaskState:         BeadStatusClosed,
			ExemptAdmissions:  0,
			CloseAdmissions:   1,
			UserFacingMessage: msg,
			Authorization: AuthorizationView{
				Status:          AuthStatusGrantedAttempt,
				Mode:            AuthModeOperatorAttested,
				DecisionID:      nil,
				ReceiptID:       nil,
				Chooser:         nil,
				Executor:        opActor,
				Evaluator:       opActor,
				EvaluationState: EvalHumanEvaluated,
				UseUntil:        nil,
				Holds:           []string{},
			},
			CloseProof: closeProof,
		}

		var wire any = stored
		if !canReceivePrivilegedProjection(tier, req.Ingress) && tier == TierBSignedCarrier {
			sd := ""
			if signedDigest != nil {
				sd = *signedDigest
			}
			wire = MinimalCarrierAckEval{
				V:                   ProtocolVersion,
				AuthorityGrade:      AuthorityGradeAuthoritativeV2,
				OperationScope:      ScopeHumanEval,
				Status:              "accepted",
				BeadID:              bead.BeadID,
				BeadIncarnation:     bead.Incarnation,
				CriteriaRev:         bead.CriteriaRev,
				EvalChallengeID:     chg.ChallengeID,
				SignedPayloadDigest: sd,
			}
		}
		resp = &CloseBeadResponse{StoredRecord: stored, WireResponse: wire}
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return resp, nil
}

func (e *Engine) resolveHumanEvalIngressChannel(req CloseBeadRequest) (ChannelMechanism, string, *ProtocolError) {
	if req.OperatorProof != nil {
		chID := req.OperatorProof.OperatorChannelID
		if chID == "" {
			chID = req.Ingress.OperatorChannelID
		}
		return MechOperatorSigner, chID, nil
	}
	if req.Ingress.IngressMechanism == MechOperatorSocket {
		sockCfg, ok := e.custody.B1Sockets[ScopeHumanEval]
		if !ok {
			return "", "", NewError(CodeNotAuthorized, nil, "B1 human_eval socket not configured")
		}
		return MechOperatorSocket, sockCfg.OperatorChannelID, nil
	}
	if req.Ingress.IngressMechanism == MechOperatorDevice && req.Ingress.RemoteDeviceID != "" {
		chID := req.Ingress.OperatorChannelID
		if chID == "" {
			chID = req.Ingress.RemoteDeviceID
		}
		return MechOperatorDevice, chID, nil
	}
	return "", "", newOrderedError(
		CodeNotAuthorized,
		"Path 1 human_eval refused: missing operator capability proof.",
		detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
		detailField{Key: "reason", Val: "operator_capability_missing"},
	)
}

func newHumanEvalUnprovisionedError() *ProtocolError {
	return newOrderedError(
		CodeUnsupportedAuthority,
		"Path 1 human_evaluated close is disabled fail-closed: no separate-custody operator evaluation capability is configured/verified at storage (same-UID local --by human claims and layer2fence.go do not establish operator provenance).",
		detailField{Key: "close_path", Val: "human_evaluated"},
		detailField{Key: "operation_scope", Val: string(ScopeHumanEval)},
		detailField{Key: "reason", Val: "operator_provenance_unverified"},
	)
}

// closeBeadStandaloneVerifier implements Path 2 (standalone local verifier close)
// across all backends (agy, claude, pi, custom — zero PR-note exemption, strict
// < freshness_until, candidate-PASS rejection before storing with 0 rounds spent,
// genuine complete FAIL incrementing consecutive_fails with round-cap persistence).
func (e *Engine) closeBeadStandaloneVerifier(ctx context.Context, req CloseBeadRequest) (*CloseBeadResponse, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	// Pre-close guard (a): live caller identity & autonomy dial (class 3).
	if req.WriterKind != "worker" && req.WriterKind != "coordinator" {
		return nil, NewError(CodeNotAuthorized, map[string]any{
			"reason":            "invalid_standalone_verifier_caller",
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Standalone verifier close requires worker or coordinator caller.")
	}
	if req.AutonomyLevel < 3 {
		return nil, NewError(CodeAboveLevel, map[string]any{
			"required_class":    3,
			"autonomy_level":    req.AutonomyLevel,
			"exempt_admissions": 0,
			"close_admissions":  0,
		}, "Standalone close (class 3) exceeds effective autonomy level %d.", req.AutonomyLevel)
	}

	var (
		resp          *CloseBeadResponse
		outErr        *ProtocolError
		witnessSealed bool
		// substantiveFailPersisted signals that a genuine FAIL verdict updated
		// consecutive_fails/verifier_failures and MUST commit cleanly even though
		// CloseBead returns 409 close_unproven to the caller!
		substantiveFailErr *ProtocolError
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
				"task_state":        string(bead.Status),
				"exempt_admissions": 0,
				"close_admissions":  0,
			}, "bead %q is not in an active non-closed status", req.BeadID)
			return outErr
		}
		// Pre-close guard (b): zero pending same-task RUN:, holds, or open Q.
		if perr := checkNoPendingObligationsOrHoldsForClose(tx, bead); perr != nil {
			outErr = perr
			return perr
		}

		maxRounds := bead.MaxVerifierRounds
		if maxRounds <= 0 {
			maxRounds = 2
		}

		// Case 1: Reuse prior stored bound PASS without running a fresh verifier.
		if req.ReusePriorVerdict {
			if perr := ValidateReusableVerifierPass(bead, now); perr != nil {
				outErr = perr
				return perr
			}
			return e.commitStandaloneVerifierPass(ctx, tx, bead, bead.LatestVerifierPass, req, now, &resp, &outErr, &witnessSealed)
		}

		// Pre-close guard (c): verifier round cap and repair linkage.
		if bead.ConsecutiveFails >= maxRounds {
			outErr = NewError(CodeCloseUnproven, map[string]any{
				"task_state":        string(bead.Status),
				"exempt_admissions": 0,
				"close_admissions":  0,
				"consecutive_fails": bead.ConsecutiveFails,
				"max_rounds":        maxRounds,
				"verifier":          string(VerifierNotRun),
				"missing_proof":     []string{"fresh_bound_verifier_pass"},
			}, "Standalone verifier close refused: round cap (%d/%d) exhausted; escalated to needs_me without resetting cap.", bead.ConsecutiveFails, maxRounds)
			return outErr
		}

		if req.CandidateVerdict == nil {
			outErr = NewError(CodeCloseUnproven, map[string]any{
				"task_state":        string(bead.Status),
				"exempt_admissions": 0,
				"close_admissions":  0,
				"verifier":          string(VerifierNotRun),
				"missing_proof":     []string{"fresh_bound_verifier_pass"},
			}, "Standalone verifier close refused: verifier was not run (PR-note exemptions are disabled under D1 Option 2).")
			return outErr
		}
		in := *req.CandidateVerdict
		in.EvaluatedAt = normalizeStoredTime(in.EvaluatedAt)
		in.FreshnessUntil = normalizeStoredTime(in.FreshnessUntil)

		// Repair linkage when prior failure exists.
		var priorFailedBundle *string
		if bead.ConsecutiveFails > 0 {
			if len(bead.VerifierFailures) == 0 {
				outErr = NewError(CodeCloseUnproven, map[string]any{
					"task_state":        string(bead.Status),
					"exempt_admissions": 0,
					"close_admissions":  0,
					"verifier":          string(VerifierNotRun),
				}, "Prior failure history inconsistent; verifier not run.")
				return outErr
			}
			latestFail := bead.VerifierFailures[len(bead.VerifierFailures)-1]
			if in.RepairOfVerdictID == nil || *in.RepairOfVerdictID != latestFail.VerdictID {
				outErr = NewError(CodeCloseUnproven, map[string]any{
					"task_state":        string(bead.Status),
					"exempt_admissions": 0,
					"close_admissions":  0,
					"verifier":          string(VerifierNotRun),
					"reason":            "missing_repair_of_verdict_id",
					"expected_prior_id": latestFail.VerdictID,
				}, "Standalone verifier close refused: retry after failure %s requires explicit repair_of_verdict_id linkage (verifier not run).", latestFail.VerdictID)
				return outErr
			}
			if in.EvaluatedEvidenceBundleDigest == latestFail.EvaluatedEvidenceBundleDigest {
				outErr = NewError(CodeCloseUnproven, map[string]any{
					"task_state":        string(bead.Status),
					"exempt_admissions": 0,
					"close_admissions":  0,
					"verifier":          string(VerifierNotRun),
					"reason":            "unchanged_evidence_bundle",
				}, "Standalone verifier close refused: retry after failure %s requires strictly changed evaluated_evidence_bundle_digest (verifier not run).", latestFail.VerdictID)
				return outErr
			}
			b := latestFail.EvaluatedEvidenceBundleDigest
			priorFailedBundle = &b
		}

		// Handle 4-way verdict disposition strictly!
		switch in.Verdict {
		case "unavailable":
			outErr = NewError(CodeUnavailable, map[string]any{
				"task_state":        string(bead.Status),
				"exempt_admissions": 0,
				"close_admissions":  0,
				"verifier":          string(VerifierNotRun),
				"unusable_reason":   "verifier_unavailable",
			}, "Standalone verifier unavailable; verifier could not run (0 rounds spent).")
			return outErr

		case "policy_blocked":
			outErr = NewError(CodeCloseUnproven, map[string]any{
				"task_state":        string(bead.Status),
				"exempt_admissions": 0,
				"close_admissions":  0,
				"verifier":          string(VerifierNotRun),
				"unusable_reason":   "policy_blocked",
			}, "Standalone verifier blocked by policy; verifier could not complete (0 rounds spent).")
			return outErr

		case "fail":
			failingIDs, ok := ValidateSubstantiveFailReport(bead, in)
			if !ok {
				// Malformed/incomplete fail report does not fabricate substantive failure.
				outErr = NewError(CodeCloseUnproven, map[string]any{
					"task_state":        string(bead.Status),
					"exempt_admissions": 0,
					"close_admissions":  0,
					"verifier":          string(VerifierNotRun),
					"unusable_reason":   "incomplete_criterion_coverage",
				}, "Standalone verifier failure report was malformed or incomplete (verifier not run; 0 rounds spent).")
				return outErr
			}
			// Genuine complete negative report: ALWAYS record as substantive verifier failure,
			// increment consecutive_fails, persist round cap without reset, and escalate to
			// needs_me when consecutive_fails reaches max_rounds!
			evalAt := in.EvaluatedAt.UTC()
			if evalAt.IsZero() {
				evalAt = now
			}
			bead.ConsecutiveFails++
			round := bead.ConsecutiveFails
			bead.LastCloseEvalState = EvalVerifierFailed
			// Any persisted substantive verifier failure clears prior LatestVerifierPass
			// so ReusePriorVerdict can never reuse an earlier PASS after a failure.
			bead.LatestVerifierPass = nil
			bead.VerifierFailures = append(bead.VerifierFailures, VerifierFailureRecord{
				VerdictID:                     in.VerdictID,
				Backend:                       in.Backend,
				Round:                         round,
				EvaluatedEvidenceBundleDigest: in.EvaluatedEvidenceBundleDigest,
				VerifierContextDigest:         in.VerifierContextDigest,
				FailingCriterionIDs:           failingIDs,
				EvaluatedAt:                   evalAt,
			})
			if bead.ConsecutiveFails >= maxRounds {
				bead.Status = BeadStatusNeedsMe
			}
			tx.PutBead(bead)
			tx.AppendAudit(AuditEntry{
				CommitPos:  tx.Meta().CommitPos + 1,
				Operation:  "bead.verifier.fail",
				Actor:      in.Backend,
				ObjectID:   bead.BeadID,
				Outcome:    "verifier_failed",
				Reason:     in.VerdictID,
				RecordedAt: now,
			})
			if perr := e.sealTxWithWitness(ctx, tx, now, "bead.verifier.fail", &witnessSealed); perr != nil {
				outErr = perr
				return perr
			}
			substantiveFailErr = newOrderedError(
				CodeCloseUnproven,
				fmt.Sprintf("Standalone verifier (%s) found acceptance criteria unmet against bound evidence (verdict %s; failing criteria: %s).", in.Backend, in.VerdictID, strings.Join(failingIDs, ", ")),
				detailField{Key: "task_state", Val: string(bead.Status)},
				detailField{Key: "exempt_admissions", Val: 0},
				detailField{Key: "close_admissions", Val: 0},
				detailField{Key: "evaluation_state", Val: string(EvalVerifierFailed)},
				detailField{Key: "consecutive_fails", Val: bead.ConsecutiveFails},
				detailField{Key: "max_rounds", Val: maxRounds},
				detailField{Key: "close_proof", Val: map[string]any{
					"own_completed_pr":            ProofUnproven,
					"merged_at_bound_head":        ProofUnproven,
					"remaining_work":              RemainingPresent,
					"clean_holds_and_obligations": ProofProven,
					"verifier":                    VerifierFail,
					"missing_proof":               []string{"fresh_bound_verifier_pass"},
					"bead_incarnation":            bead.Incarnation,
					"criteria_rev":                bead.CriteriaRev,
					"criteria_digest":             bead.CriteriaDigest,
					"verifier_detail": map[string]any{
						"verdict_id":                       in.VerdictID,
						"backend":                          in.Backend,
						"round":                            round,
						"max_rounds":                       maxRounds,
						"failing_criterion_ids":            failingIDs,
						"evaluated_evidence_bundle_digest": in.EvaluatedEvidenceBundleDigest,
						"verifier_context_digest":          in.VerifierContextDigest,
						"checked_at":                       now.Format(time.RFC3339),
					},
				}},
			)
			// Return nil to RunTx so consecutive_fails & verifier_failures persist!
			return nil

		case "pass":
			// Validate ALL 5 candidate-PASS conditions BEFORE storing or reusing
			// across EVERY backend (agy, claude, pi, custom — zero backend conditional!).
			if perr := ValidateCandidatePassReport(bead, in, now); perr != nil {
				// Reject immediately BEFORE storing: 0 stored passes, 0 closes, 0 rounds spent!
				outErr = perr
				return perr
			}
			round := bead.ConsecutiveFails + 1
			mode := in.Mode
			if mode == "" {
				mode = "live-readonly"
			}
			verdict := &VerifierVerdict{
				VerdictID:                       in.VerdictID,
				Backend:                         in.Backend,
				Mode:                            mode,
				Derived:                         false,
				Round:                           round,
				MaxRounds:                       maxRounds,
				RepairOfVerdictID:               in.RepairOfVerdictID,
				PriorFailedEvidenceBundleDigest: priorFailedBundle,
				Outcome:                         VerifierPass,
				BeadIncarnation:                 bead.Incarnation,
				CriteriaRev:                     bead.CriteriaRev,
				CriteriaDigest:                  bead.CriteriaDigest,
				RequestedCriterionIDs:           requestedIDs(bead.RequestedCriteria),
				EvaluatedCriteria:               slices.Clone(in.EvaluatedCriteria),
				EvaluatedDeliverableDigest:      in.EvaluatedDeliverableDigest,
				EvaluatedEvidenceBundleDigest:   in.EvaluatedEvidenceBundleDigest,
				VerifierContextDigest:           in.VerifierContextDigest,
				EvaluatedAt:                     in.EvaluatedAt.UTC(),
				FreshnessUntil:                  in.FreshnessUntil.UTC(),
				UnusableReason:                  nil,
			}
			bead.LatestVerifierPass = verdict
			return e.commitStandaloneVerifierPass(ctx, tx, bead, verdict, req, now, &resp, &outErr, &witnessSealed)

		default:
			outErr = NewError(CodeCloseUnproven, map[string]any{
				"task_state":        string(bead.Status),
				"exempt_admissions": 0,
				"close_admissions":  0,
				"verifier":          string(VerifierNotRun),
			}, "Unsupported verifier outcome %q.", in.Verdict)
			return outErr
		}
	})

	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	if substantiveFailErr != nil {
		return nil, substantiveFailErr
	}
	return resp, nil
}

func (e *Engine) commitStandaloneVerifierPass(
	ctx context.Context,
	tx StoreTx,
	bead *BeadRecord,
	verdict *VerifierVerdict,
	req CloseBeadRequest,
	now time.Time,
	resp **CloseBeadResponse,
	outErr **ProtocolError,
	witnessSealed *bool,
) error {
	type evaluatedWireCriterion struct {
		CriterionID                string `json:"criterion_id"`
		CriterionDigest            string `json:"criterion_digest"`
		Pass                       bool   `json:"pass"`
		Status                     string `json:"status"`
		EvidenceRef                string `json:"evidence_ref,omitempty"`
		Evidence                   string `json:"evidence,omitempty"`
		EvidenceDigest             string `json:"evidence_digest"`
		BoundCriteriaRev           int    `json:"bound_criteria_rev"`
		BoundEvidenceBundleDigest  string `json:"bound_evidence_bundle_digest"`
		BoundVerifierContextDigest string `json:"bound_verifier_context_digest"`
	}
	evalWire := make([]evaluatedWireCriterion, 0, len(verdict.EvaluatedCriteria))
	for _, ec := range verdict.EvaluatedCriteria {
		evalWire = append(evalWire, evaluatedWireCriterion{
			CriterionID:                ec.CriterionID,
			CriterionDigest:            ec.CriterionDigest,
			Pass:                       ec.Pass,
			Status:                     ec.Status,
			EvidenceRef:                ec.EvidenceRef,
			Evidence:                   ec.Evidence,
			EvidenceDigest:             ec.EvidenceDigest,
			BoundCriteriaRev:           ec.BoundCriteriaRev,
			BoundEvidenceBundleDigest:  ec.BoundEvidenceBundleDigest,
			BoundVerifierContextDigest: ec.BoundVerifierContextDigest,
		})
	}
	type passVerifierDetail struct {
		VerdictID                       string                   `json:"verdict_id"`
		Backend                         string                   `json:"backend"`
		Mode                            string                   `json:"mode"`
		Derived                         bool                     `json:"derived"`
		Round                           int                      `json:"round"`
		MaxRounds                       int                      `json:"max_rounds"`
		RepairOfVerdictID               *string                  `json:"repair_of_verdict_id,omitempty"`
		PriorFailedEvidenceBundleDigest *string                  `json:"prior_failed_evidence_bundle_digest,omitempty"`
		RequestedCriterionIDs           []string                 `json:"requested_criterion_ids"`
		EvaluatedCriteria               []evaluatedWireCriterion `json:"evaluated_criteria"`
		EvaluatedDeliverableDigest      string                   `json:"evaluated_deliverable_digest"`
		EvaluatedEvidenceBundleDigest   string                   `json:"evaluated_evidence_bundle_digest"`
		VerifierContextDigest           string                   `json:"verifier_context_digest"`
		EvaluatedAt                     string                   `json:"evaluated_at"`
		FreshnessUntil                  string                   `json:"freshness_until"`
		UnusableReason                  *string                  `json:"unusable_reason"`
	}
	detail := passVerifierDetail{
		VerdictID:                       verdict.VerdictID,
		Backend:                         verdict.Backend,
		Mode:                            verdict.Mode,
		Derived:                         verdict.Derived,
		Round:                           verdict.Round,
		MaxRounds:                       verdict.MaxRounds,
		RepairOfVerdictID:               verdict.RepairOfVerdictID,
		PriorFailedEvidenceBundleDigest: verdict.PriorFailedEvidenceBundleDigest,
		RequestedCriterionIDs:           verdict.RequestedCriterionIDs,
		EvaluatedCriteria:               evalWire,
		EvaluatedDeliverableDigest:      verdict.EvaluatedDeliverableDigest,
		EvaluatedEvidenceBundleDigest:   verdict.EvaluatedEvidenceBundleDigest,
		VerifierContextDigest:           verdict.VerifierContextDigest,
		EvaluatedAt:                     verdict.EvaluatedAt.UTC().Format(time.RFC3339),
		FreshnessUntil:                  verdict.FreshnessUntil.UTC().Format(time.RFC3339),
		UnusableReason:                  nil,
	}

	closeProof := CloseProofRecord{
		OwnCompletedPR:           ProofUnproven,
		MergedAtBoundHead:        ProofUnproven,
		RemainingWork:            RemainingNone,
		CleanHoldsAndObligations: ProofProven,
		Verifier:                 VerifierPass,
		MissingProof:             []string{},
		BeadIncarnation:          bead.Incarnation,
		CriteriaRev:              bead.CriteriaRev,
		CriteriaDigest:           bead.CriteriaDigest,
		VerifierDetail:           detail,
		HumanEvaluation:          nil,
		CheckedAt:                now.Format(time.RFC3339),
	}

	bead.Status = BeadStatusClosed
	bead.CloseAdmissions++
	bead.LastCloseEvalState = EvalVerifierPassed
	bead.CloseProof = &closeProof
	closedAt := now
	bead.ClosedAt = &closedAt
	bead.CloseReason = req.Reason
	tx.PutBead(bead)

	execActor := req.Executor
	if execActor == nil {
		execActor = &Actor{
			Kind:        req.WriterKind,
			Name:        fmt.Sprintf("%s:%s", req.WriterKind, bead.BeadID),
			Attestation: Attestation{Level: AttestAgent, Via: ViaCLI},
		}
	}
	evalActor := &Actor{
		Kind:        "verifier",
		Name:        verdict.Backend,
		Attestation: Attestation{Level: AttestLiveReadonly, Via: ViaApplyWait},
	}

	tx.AppendAudit(AuditEntry{
		CommitPos:  tx.Meta().CommitPos + 1,
		Operation:  "bead.close.standalone_verifier",
		Actor:      execActor.Name,
		ObjectID:   bead.BeadID,
		Outcome:    "closed",
		Reason:     verdict.VerdictID,
		RecordedAt: now,
	})
	if perr := e.sealTxWithWitness(ctx, tx, now, "bead.close.standalone_verifier", witnessSealed); perr != nil {
		*outErr = perr
		return perr
	}

	rec := StandaloneVerifierCloseRecord{
		V:                 ProtocolVersion,
		AuthorityGrade:    AuthorityGradeAuthoritativeV2,
		CloseMode:         string(CloseModeStandaloneVerifier),
		Bead:              bead.BeadID,
		TaskState:         BeadStatusClosed,
		ExemptAdmissions:  0,
		CloseAdmissions:   1,
		UserFacingMessage: fmt.Sprintf("Standalone close admitted via fresh bound independent verifier PASS (%s, %d/%d unique criteria verified on %s); PR-note exemptions are disabled under D1 Option 2.", verdict.VerdictID, len(verdict.EvaluatedCriteria), len(verdict.RequestedCriterionIDs), verdict.Backend),
		Authorization: AuthorizationView{
			Status:          AuthStatusGrantedAttempt,
			Mode:            AuthModeDialAuto,
			DecisionID:      nil,
			ReceiptID:       nil,
			Chooser:         nil,
			Executor:        execActor,
			Evaluator:       evalActor,
			EvaluationState: EvalVerifierPassed,
			UseUntil:        nil,
			Holds:           []string{},
		},
		CloseProof: closeProof,
	}
	*resp = &CloseBeadResponse{StoredRecord: rec, WireResponse: rec}
	return nil
}

func checkNoPendingObligationsOrHoldsForClose(tx StoreTx, bead *BeadRecord) *ProtocolError {
	var pendingIDs []string
	var cmdDigests []string
	for _, obl := range tx.ListObligationsForBead(bead.BeadID) {
		if obl.State == ObligationPending {
			pendingIDs = append(pendingIDs, obl.ObligationID)
			cmdDigests = append(cmdDigests, obl.CommandDigest)
		}
	}
	if len(pendingIDs) > 0 {
		return newOrderedError(
			CodePendingObligation,
			fmt.Sprintf("Cannot close %s while same-task RUN: obligation %s is pending.", bead.BeadID, strings.Join(pendingIDs, ", ")),
			detailField{Key: "bead", Val: bead.BeadID},
			detailField{Key: "obligation_ids", Val: pendingIDs},
			detailField{Key: "command_digests", Val: cmdDigests},
			detailField{Key: "close_admissions", Val: 0},
		)
	}
	if len(bead.Holds) > 0 {
		return NewError(CodeInvalidTransition, map[string]any{
			"reason":           "active_hold_present",
			"close_admissions": 0,
		}, "Cannot close %s while an active hold is present.", bead.BeadID)
	}
	for _, d := range tx.ListDecisionsForBead(bead.BeadID) {
		if d.State == DecisionOpen {
			return NewError(CodeInvalidTransition, map[string]any{
				"reason":           "open_decision_present",
				"decision_id":      d.DecisionID,
				"rev":              d.Rev,
				"close_admissions": 0,
			}, "Cannot close %s while decision %s@%d is still OPEN.", bead.BeadID, d.DecisionID, d.Rev)
		}
	}
	return nil
}
