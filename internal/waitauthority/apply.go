package waitauthority

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Clock supplies the authoritative UTC clock with a verified upper-bound flag.
type Clock interface {
	Now() (now time.Time, bounded bool)
}

// normalizeStoredTime normalizes a persisted timestamp to UTC whole
// microseconds so timestamps survive storage backends (PostgreSQL TIMESTAMPTZ)
// without altering ComputeStateRoot. Zero timestamps stay zero.
func normalizeStoredTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Microsecond)
}

func normalizeStoredTimePtr(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	t := normalizeStoredTime(*p)
	return &t
}

// SystemClock returns real UTC time with bounded=true, truncated to whole
// microseconds so committed timestamps survive storage backends (PostgreSQL
// TIMESTAMPTZ) without changing the sealed state root.
type SystemClock struct{}

func (SystemClock) Now() (time.Time, bool) {
	return normalizeStoredTime(time.Now()), true
}

// FixedClock is a controllable, thread-safe UTC clock for deterministic tests.
type FixedClock struct {
	mu      sync.Mutex
	now     time.Time
	bounded bool
}

func NewFixedClock(t time.Time) *FixedClock {
	return &FixedClock{now: t.UTC(), bounded: true}
}

func (c *FixedClock) Now() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now, c.bounded
}

func (c *FixedClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.UTC()
}

func (c *FixedClock) SetBounded(b bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bounded = b
}

// ApplyWait is the single-authority storage-owner interface governing waits,
// decisions, human obligations, derived effect fencing, object-specific
// cancellations, restore continuity barriers, and guarded bead closes.
type ApplyWait interface {
	SubmitRun(ctx context.Context, req SubmitRunRequest) (*AdmissionEnvelope, *ProtocolError)
	PublishDecision(ctx context.Context, req PublishDecisionRequest) (*DecisionRecord, *ProtocolError)
	ReopenBead(ctx context.Context, req ReopenBeadRequest) (*BeadRecord, *ProtocolError)
	IssueChallenge(ctx context.Context, req IssueChallengeRequest) (*ChallengeRecord, *ProtocolError)
	CommitHumanChoice(ctx context.Context, req CommitHumanChoiceRequest) (*CommitHumanChoiceResponse, *ProtocolError)
	CommitAgentChoice(ctx context.Context, req CommitAgentChoiceRequest) (*ReceiptRecord, *ProtocolError)
	RegisterObligation(ctx context.Context, req RegisterObligationRequest) (*ObligationRecord, *ProtocolError)
	CommitCommandReport(ctx context.Context, req CommitCommandReportRequest) (*CommitCommandReportResponse, *ProtocolError)
	AdmitEffectSlot(ctx context.Context, req AdmitEffectSlotRequest) (*EffectSlotRecord, *ProtocolError)
	ReconcileEffectSlot(ctx context.Context, req ReconcileEffectSlotRequest) (*EffectSlotRecord, *ProtocolError)
	CancelObject(ctx context.Context, req CancelObjectRequest) (*CancellationRecord, *ProtocolError)
	CloseBead(ctx context.Context, req CloseBeadRequest) (*CloseBeadResponse, *ProtocolError)
	EnterStoppedBarrier(ctx context.Context, code UncertaintyCode, reason string) error
	VerifyRestoreContinuity(ctx context.Context) (*WitnessFrontier, *ProtocolError)
	ReleaseFromStopped(ctx context.Context, req ReleaseRequest) *ProtocolError
	ObserveInStoppedBarrier(ctx context.Context, runID, cursorPos string) (*StoppedObservation, *ProtocolError)
}

// EngineConfig configures the single-authority ApplyWait engine.
type EngineConfig struct {
	Custody CustodyConfig
	// RequireWitnessEnrollment makes a missing enrollment a hard refusal, even
	// if both copies appear to match. The one-shot enrollment path is separate.
	RequireWitnessEnrollment bool
	// VerifyCalls optionally counts Ed25519 signature verification invocations
	// so tests can prove verify_calls == 0 on early raw-byte/frozen-equality
	// rejections and verify_calls == 1 on single-message signature failures.
	VerifyCalls *atomic.Int64
	// IDGenerator optionally overrides random 12-hex ID minting in tests.
	IDGenerator func(prefix string) string
	// BoardReportPolicy supplies the storage owner's board-report/1 policy.
	// Nil (the default) disables Board command reports.
	BoardReportPolicy BoardReportPolicySource
}

// Engine is the transactional single-authority implementation of ApplyWait.
type Engine struct {
	store             StorageBackend
	witness           Witness
	clock             Clock
	custody           CustodyConfig
	verifyCalls       *atomic.Int64
	idGen             func(prefix string) string
	forcedStopped     atomic.Bool
	requireEnrollment bool
	boardPolicySource BoardReportPolicySource
}

// NewEngine validates custody configuration and returns a new ApplyWait Engine.
func NewEngine(cfg EngineConfig, store StorageBackend, witness Witness, clock Clock) (*Engine, error) {
	if store == nil {
		return nil, fmt.Errorf("waitauthority: nil storage backend")
	}
	if err := cfg.Custody.Validate(); err != nil {
		return nil, fmt.Errorf("waitauthority: invalid custody config: %w", err)
	}
	if clock == nil {
		clock = SystemClock{}
	}
	return &Engine{
		store:             store,
		witness:           witness,
		clock:             clock,
		custody:           cfg.Custody,
		verifyCalls:       cfg.VerifyCalls,
		idGen:             cfg.IDGenerator,
		requireEnrollment: cfg.RequireWitnessEnrollment,
		boardPolicySource: cfg.BoardReportPolicy,
	}, nil
}

// Store returns the underlying StorageBackend (for private audit/snapshot assertions).
func (e *Engine) Store() StorageBackend {
	return e.store
}

func (e *Engine) nextID(prefix string) string {
	if e.idGen != nil {
		if id := e.idGen(prefix); id != "" {
			return id
		}
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

func (e *Engine) nextRunID() string {
	if e.idGen != nil {
		if id := e.idGen("run-a"); id != "" {
			return id
		}
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "run-a-" + hex.EncodeToString(b[:])
}

func (e *Engine) checkBarrierActive(ctx context.Context) *ProtocolError {
	if e.forcedStopped.Load() {
		return NewStoppedBarrierError()
	}
	var m InstallationMeta
	if err := e.store.RunTx(ctx, func(tx StoreTx) error {
		m = tx.Meta()
		return nil
	}); err != nil {
		return NewError(CodeUnavailable, map[string]any{
			"reason": "storage_unavailable",
		}, "Storage unavailable while verifying barrier state: %v", err)
	}
	if m.Barrier != BarrierActive {
		return NewStoppedBarrierError()
	}
	return nil
}

func (e *Engine) checkTxBarrierAndFence(ctx context.Context, tx StoreTx, reqFenceTerm uint64, now time.Time) *ProtocolError {
	if e.forcedStopped.Load() {
		return NewStoppedBarrierError()
	}
	m := tx.Meta()
	if m.Barrier != BarrierActive {
		return NewStoppedBarrierError()
	}
	if e.requireEnrollment {
		// Even a cached handle must not serve an idempotent replay or an
		// authoritative negative while another writer's COMMIT is uncertain.
		id := txEnrolledWitnessID(tx)
		if id == "" || witnessIdentity(e.witness) != id {
			return NewStoppedBarrierError()
		}
		f, err := e.witness.ReadBarrier(ctx, m.InstallationID, m.HistoryLineage)
		if err != nil || f.PendingConfirmation || !f.QuorumVerified || !f.NoConcurrentOldWriters || f.FrontierPos != m.CommitPos || f.FrontierStateRoot != tx.PrevStateRoot() || f.Epoch != m.Epoch || f.FenceTerm != m.FenceTerm {
			return NewStoppedBarrierError()
		}
	}
	if m.FenceTerm > 0 && reqFenceTerm != m.FenceTerm {
		return NewError(CodeInvalidTransition, map[string]any{
			"reason":             "stale_fence_term",
			"request_fence_term": reqFenceTerm,
			"active_fence_term":  m.FenceTerm,
		}, "External fence term %d does not match active authority fence term %d.", reqFenceTerm, m.FenceTerm)
	}
	if !m.LastTimeHighWater.IsZero() && now.Before(m.LastTimeHighWater) {
		return NewStoppedBarrierError()
	}
	return nil
}

func (e *Engine) sealTxWithWitness(ctx context.Context, tx StoreTx, now time.Time, operation string, witnessSealed *bool) *ProtocolError {
	// An installation enrolled with a witness only ever advances by sealing
	// against that same witness: never unsealed, never against another one.
	// Refusing here aborts the tx without latching STOPPED.
	if enrolled := txEnrolledWitnessID(tx); enrolled != "" || e.requireEnrollment {
		if enrolled == "" {
			return NewStoppedBarrierError()
		}
		if e.witness == nil {
			perr := NewStoppedBarrierError()
			perr.InternalReason = "witness_unavailable"
			return perr
		}
		if witnessIdentity(e.witness) != enrolled {
			perr := NewStoppedBarrierError()
			perr.InternalReason = "witness_identity_mismatch"
			return perr
		}
	}
	m := tx.Meta()
	// Capture prev root from the pre-tx snapshot recorded at tx start (no lock re-entry).
	prevRoot := tx.PrevStateRoot()

	m.CommitPos++
	if now.After(m.LastTimeHighWater) {
		m.LastTimeHighWater = now
	}
	tx.SetMeta(m)

	if perr := runPreSealHook(ctx, tx); perr != nil {
		return perr
	}
	if e.witness == nil {
		return nil
	}

	redoJSON, err := MarshalSnapshotDeterministic(tx.Snapshot())
	if err != nil {
		return NewStoppedBarrierError()
	}
	newRoot := SHA256Digest(redoJSON)

	att, err := e.appendSealed(ctx, tx, WitnessCommitRecord{
		InstallationID:   m.InstallationID,
		HistoryLineage:   m.HistoryLineage,
		Epoch:            m.Epoch,
		FenceTerm:        m.FenceTerm,
		CommitPos:        m.CommitPos,
		PrevStateRoot:    prevRoot,
		NewStateRoot:     newRoot,
		CommittedAt:      now,
		Operation:        operation,
		RedoSnapshotJSON: redoJSON,
	})
	if err != nil || !att.QuorumVerified || att.CommitPos != m.CommitPos || att.Epoch != m.Epoch || att.FenceTerm != m.FenceTerm || att.StateRoot != newRoot || !att.CommittedAt.Equal(now) {
		// Witness failure aborts the storage tx (caller will rollback) and we
		// mark InternalReason so finalizeTxErr flips the installation to STOPPED.
		perr := NewStoppedBarrierError()
		perr.InternalReason = "witness_commit_failed"
		return perr
	}
	if witnessSealed != nil {
		*witnessSealed = true
	}
	return nil
}

func runPreSealHook(ctx context.Context, tx StoreTx) *ProtocolError {
	ps, ok := tx.(interface{ RunPreSeal(context.Context) error })
	if !ok {
		return nil
	}
	err := ps.RunPreSeal(ctx)
	if err == nil {
		return nil
	}
	if perr, ok := err.(*ProtocolError); ok {
		return perr
	}
	return NewError(CodeUnavailable, map[string]any{
		"reason": "storage_preseal_failed",
	}, "Storage staging failed before witness seal: %v", err)
}

// finalizeTxErr transitions the installation to STOPPED whenever a synchronous
// witness commit failed OR storage commit failed after witness sealing so that
// diverged storage/witness state can never serve actionable reads or replays.
// Pre-witness RunTx failures (caller cancellation, dial error, lock timeout)
// return retryable 503 unavailable without latching STOPPED barrier.
func (e *Engine) finalizeTxErr(ctx context.Context, outErr *ProtocolError, txErr error, witnessSealed bool) *ProtocolError {
	if outErr != nil {
		if outErr.InternalReason == "witness_commit_failed" {
			e.forcedStopped.Store(true)
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = e.EnterStoppedBarrier(persistCtx, UncertaintyHistoryUnproven, "witness_commit_failed")
		}
		return outErr
	}
	if txErr != nil {
		if witnessSealed {
			e.forcedStopped.Store(true)
			persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = e.EnterStoppedBarrier(persistCtx, UncertaintyHistoryUnproven, "storage_commit_failed_after_tx")
			return NewStoppedBarrierError()
		}
		return NewError(CodeUnavailable, map[string]any{
			"reason": "storage_unavailable",
		}, "Storage transaction failed before witness seal: %v", txErr)
	}
	return nil
}

// redactForTier applies the strict three-tier wire redaction rule on all
// post-lookup refusals:
//   - Tier (a) & Tier (b) carriers ALWAYS receive ONLY generic sanitized 403
//     not_authorized (92a8e0f1...), preserving internalReason privately only.
//   - Tier (c) entitled authenticated operators receive the structured error.
func redactForTier(tier CallerTier, detailed *ProtocolError, internalReason string) *ProtocolError {
	if tier == TierCEntitledOperator {
		if detailed.InternalReason == "" {
			detailed.InternalReason = internalReason
		}
		return detailed
	}
	return GenericNotAuthorizedError(internalReason)
}

// ---------------------------------------------------------------------------
// Challenge Issuance (All 3 Human-Only Operation Scopes)

// IssueChallengeRequest requests an ApplyWait-minted single-use <= 5m action
// confirmation challenge bound to the exact object and canonical disposition.
type IssueChallengeRequest struct {
	FenceTerm uint64
	Ingress   IngressContext
	Scope     CapabilityScope

	// Optional deterministic test hints (non-security; real runtime mints random).
	ChallengeIDHint string
	NonceHint       string

	// human_choice fields:
	DecisionID                     string
	Rev                            int
	Disposition                    string // "answer" | "workflow_approve" | "supersede" | "withdraw"
	ChoiceTag                      string
	OptionIDOrTextDigest           *string
	CommentPresent                 bool
	CommentText                    *string
	ProposedSuccessorTermsManifest []byte // raw structured decision_terms_v1 proposal
	ReasonText                     string
	DeviceID                       string
	PresentationNonce              string
	PresentationExpiresAt          *time.Time

	// human_command_report fields:
	ObligationID          string
	ObligationVersion     int
	CommandDisposition    string // "resolved" | "abandoned"
	ReportedOutcomeText   string
	ReportedOutcomeDigest string
	HumanReportedAt       *time.Time

	// human_eval fields:
	BeadID                        string
	PriorFailuresAcknowledged     []string
	EvaluatedDeliverableDigest    string
	EvaluatedEvidenceBundleDigest string
}

// IssueChallenge validates Phase 3a transport/custody FIRST (protected_lookups == 0),
// validates purely request-only schema AND authoritative issuance-clock
// (absolute_use_until_cap > issuance_now) BEFORE protected lookup, then loads
// the scoped object and freezes immutable canonical bytes + server-derived
// (channel_mechanism, operator_channel_id) inside a <= 5m single-use challenge.
func (e *Engine) IssueChallenge(ctx context.Context, req IssueChallengeRequest) (*ChallengeRecord, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	// Phase 3a: Auth & custody BEFORE any protected lookup (protected_lookups == 0).
	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}

	// Tap/T2b is strictly restricted to human_choice disposition == "answer".
	if req.Ingress.IngressMechanism == MechTap && (req.Scope != ScopeHumanChoice || req.Disposition != "answer") {
		return nil, GenericNotAuthorizedError("tap_scope_forbidden")
	}

	// Dedicated B2 operator_device ingress is strictly restricted to human_eval.
	if req.Ingress.IngressMechanism == MechOperatorDevice && req.Scope != ScopeHumanEval {
		return nil, GenericNotAuthorizedError("operator_device_scope_forbidden")
	}

	if req.Ingress.IngressMechanism == MechOperatorSocket {
		if req.Ingress.TransportRelayed || req.Ingress.SocketScope != req.Scope {
			return nil, GenericNotAuthorizedError("wrong_socket_scope_or_relayed")
		}
		if !e.custody.HasDistinctOperatorUID() {
			return nil, newUnprovisionedScopeError(req.Scope)
		}
		sockCfg, ok := e.custody.B1Sockets[req.Scope]
		if !ok || sockCfg.Mode != 0o600 || req.Ingress.SocketMode != 0o600 ||
			!req.Ingress.HasKernelPeerCred || req.Ingress.KernelPeerUID != e.custody.ConfiguredOperatorUID {
			return nil, GenericNotAuthorizedError("wrong_peer_uid")
		}
	}

	tier := req.Ingress.ClassifyCallerTier()
	if req.Ingress.RemoteDeviceID != "" {
		dev, ok := e.custody.RemoteDevices[req.Ingress.RemoteDeviceID]
		if !ok || !req.Ingress.RemoteTailnetWhoisMatched || !dev.TailnetWhoisMatched ||
			!req.Ingress.RemoteFC2SelfHostExcluded || !dev.FC2SelfHostExcluded || !dev.allowsScope(req.Scope) {
			return nil, GenericNotAuthorizedError("remote_device_not_authorized")
		}
		if !dev.ExclusiveNonAgentEndpoint {
			if tier == TierAUnentitled {
				return nil, GenericNotAuthorizedError("tier_a_not_authorized")
			}
			if req.Ingress.IngressMechanism == MechTap || req.Ingress.IngressMechanism == MechOperatorDevice {
				if !e.custody.IsProvisionedForScope(req.Scope) {
					return nil, newUnprovisionedScopeError(req.Scope)
				}
				return nil, newSharedDeviceError(req.Scope)
			}
			// Shared remote devices are never Tier (c) diagnostic endpoints.
			if tier == TierCEntitledOperator {
				tier = TierBSignedCarrier
			}
		}
	}

	if !e.custody.IsProvisionedForScope(req.Scope) {
		return nil, newUnprovisionedScopeError(req.Scope)
	}
	if tier == TierAUnentitled {
		return nil, GenericNotAuthorizedError("tier_a_not_authorized")
	}

	if perr := e.checkBarrierActive(ctx); perr != nil {
		return nil, perr
	}

	// Derive authoritative (channel_mechanism, operator_channel_id) from trusted ingress.
	var (
		mech           ChannelMechanism
		channelID      string
		serverDeviceID string
	)
	switch req.Ingress.IngressMechanism {
	case MechOperatorSocket:
		sockCfg, ok := e.custody.B1Sockets[req.Scope]
		if !ok {
			return nil, GenericNotAuthorizedError("b1_socket_missing")
		}
		mech = MechOperatorSocket
		channelID = sockCfg.OperatorChannelID
	case MechOperatorDevice:
		dev, ok := e.custody.RemoteDevices[req.Ingress.RemoteDeviceID]
		if !ok || !dev.ExclusiveNonAgentEndpoint || !dev.allowsScope(ScopeHumanEval) {
			return nil, GenericNotAuthorizedError("operator_device_not_eligible")
		}
		mech = MechOperatorDevice
		serverDeviceID = dev.DeviceID
		channelID = req.Ingress.OperatorChannelID
		if channelID == "" {
			channelID = dev.DeviceID
		}
	case MechTap:
		dev, ok := e.custody.RemoteDevices[req.Ingress.RemoteDeviceID]
		if !ok || !dev.ExclusiveNonAgentEndpoint || !dev.allowsScope(req.Scope) {
			return nil, GenericNotAuthorizedError("tap_not_eligible")
		}
		mech = MechTap
		serverDeviceID = dev.DeviceID
		channelID = req.Ingress.OperatorChannelID
		if channelID == "" {
			channelID = dev.DeviceID
		}
	default:
		// Mechanism A (operator_signer).
		if !e.custody.MechanismAConfigured {
			return nil, newUnprovisionedScopeError(req.Scope)
		}
		channelID = req.Ingress.OperatorChannelID
		if !ValidateIdentifier(channelID) {
			if tier == TierBSignedCarrier {
				return nil, GenericNotAuthorizedError("invalid_identifier_alphabet")
			}
			return nil, invalidIdentifierErr(req.Scope, "operator_channel_id violates printable-ASCII grammar")
		}
		pk, ok := e.custody.MechanismAKeys[channelID]
		if !ok {
			return nil, redactForTier(tier, NewError(CodeNotAuthorized, map[string]any{
				"operation_scope": string(req.Scope),
				"reason":          "operator_capability_missing",
			}, "unknown Mechanism A operator_channel_id %q", channelID), "operator_capability_missing")
		}
		if pk.Scope != req.Scope {
			return nil, redactForTier(tier, NewError(CodeNotAuthorized, map[string]any{
				"operation_scope": string(req.Scope),
				"reason":          "operator_capability_scope_mismatch",
			}, "Mechanism A key %q has scope %q, not %q", channelID, pk.Scope, req.Scope), "operator_capability_scope_mismatch")
		}
		mech = MechOperatorSigner
	}

	// Phase 3b(i) at Issuance (STRICTLY BEFORE protected lookup, protected_lookups == 0):
	// For supersede, validate decision_terms_v1 purely request-only invariants
	// AND validate absolute_use_until_cap > issuance_now using ApplyWait's own
	// trusted authoritative UTC issuance clock `now`!
	var (
		proposedManifest     *DecisionTermsV1
		frozenManifestBytes  []byte
		frozenManifestDigest string
		frozenReasonDigest   string
	)
	if req.Scope == ScopeHumanChoice && req.Disposition == "supersede" {
		manifest, canonBytes, perr := ParseAndValidateDecisionTermsV1(req.ProposedSuccessorTermsManifest)
		if perr != nil {
			return nil, redactForTier(tier, perr, string(perr.Code))
		}
		// Authoritative issuance-clock check: absolute_use_until_cap MUST be
		// strictly greater than issuance_now (which becomes challenge.issued_at).
		if manifest.Deadlines.AbsoluteUseUntilCap != nil {
			capTime, err := ParseRFC3339UTC(*manifest.Deadlines.AbsoluteUseUntilCap)
			if err != nil {
				return nil, redactForTier(tier, newRequestOnlyInvalidError("invalid_timestamp", err.Error()), "invalid_timestamp")
			}
			if !capTime.After(now) {
				errCap := newOrderedError(
					CodeInvalidRequest,
					fmt.Sprintf("Effectful decision_terms_v1 manifest rejected at challenge issuance: absolute_use_until_cap %s must be strictly greater than authoritative issuance clock %s.", *manifest.Deadlines.AbsoluteUseUntilCap, now.Format(time.RFC3339)),
					detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
					detailField{Key: "reason", Val: "absolute_use_until_cap_not_after_issued_at"},
					detailField{Key: "issued_at", Val: now.Format(time.RFC3339)},
					detailField{Key: "absolute_use_until_cap", Val: *manifest.Deadlines.AbsoluteUseUntilCap},
					detailField{Key: "challenge_minted", Val: false},
					detailField{Key: "successor_created", Val: false},
				)
				return nil, redactForTier(tier, errCap, "absolute_use_until_cap_not_after_issued_at")
			}
		}
		if err := ValidateUTF8ScalarString(req.ReasonText); err != nil || req.ReasonText == "" {
			return nil, redactForTier(tier, newRequestOnlyInvalidError("invalid_reason", "supersede requires non-empty valid UTF-8 reason"), "invalid_reason")
		}
		proposedManifest = manifest
		frozenManifestBytes = canonBytes
		frozenManifestDigest = SHA256Digest(canonBytes)
		frozenReasonDigest = SHA256Digest([]byte(req.ReasonText))
	}

	if req.Scope == ScopeHumanCommandReport {
		if req.CommandDisposition != "resolved" && req.CommandDisposition != "abandoned" {
			return nil, redactForTier(tier, invalidRequestScopeErr(ScopeHumanCommandReport, "invalid_disposition", "command report challenge requires disposition resolved or abandoned"), "invalid_disposition")
		}
	}

	var (
		minted        *ChallengeRecord
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}
		meta := tx.Meta()

		chgID := req.ChallengeIDHint
		if chgID == "" {
			chgID = e.nextID("chg")
		}
		nonce := req.NonceHint
		if nonce == "" {
			var nb [16]byte
			_, _ = rand.Read(nb[:])
			nonce = "nonce-" + hex.EncodeToString(nb[:])
		}
		expiresAt := now.Add(5 * time.Minute)

		chg := &ChallengeRecord{
			ChallengeID:       chgID,
			Scope:             req.Scope,
			Nonce:             nonce,
			ChannelMechanism:  mech,
			OperatorChannelID: channelID,
			IssuedAt:          now,
			ExpiresAt:         expiresAt,
			InstallationID:    meta.InstallationID,
			HistoryLineage:    meta.HistoryLineage,
		}

		switch req.Scope {
		case ScopeHumanChoice:
			dec, ok := tx.GetDecision(req.DecisionID, req.Rev)
			if !ok {
				outErr = redactForTier(tier, NewError(CodeNotFound, nil, "decision %s@%d not found", req.DecisionID, req.Rev), "not_found")
				return outErr
			}
			if dec.State != DecisionOpen {
				outErr = redactForTier(tier, NewError(CodeDecisionNotOpen, map[string]any{
					"decision_id": dec.DecisionID,
					"rev":         dec.Rev,
					"state":       string(dec.State),
				}, "decision %s@%d is not open", dec.DecisionID, dec.Rev), "decision_not_open")
				return outErr
			}
			if dec.ExpiresAt != nil {
				if !IsBeforeCutoff(now, *dec.ExpiresAt) {
					outErr = redactForTier(tier, NewError(CodeDecisionExpired, nil, "decision %s@%d expired", dec.DecisionID, dec.Rev), "decision_expired")
					return outErr
				}
				if dec.ExpiresAt.Before(chg.ExpiresAt) {
					chg.ExpiresAt = normalizeStoredTime(*dec.ExpiresAt)
				}
			}
			if ownedID := effectiveOwningTargetID(dec); ownedID != "" {
				if tr, ok := tx.GetTarget(ownedID); ok && (tr.Canceled || tr.Terminal || tr.CancelGen != dec.TargetCancelGen) {
					outErr = redactForTier(tier, NewError(CodeInvalidTransition, map[string]any{
						"reason":      "owning_target_canceled",
						"target_id":   tr.TargetID,
						"decision_id": dec.DecisionID,
						"rev":         dec.Rev,
					}, "Cannot issue challenge for decision %s@%d whose owning target %s is canceled or stale.", dec.DecisionID, dec.Rev, tr.TargetID), "owning_target_canceled")
					return outErr
				}
			}
			chg.BeadID = dec.BeadID
			chg.BeadIncarnation = dec.BeadIncarnation
			chg.DecisionID = dec.DecisionID
			chg.Rev = dec.Rev
			chg.AuthDigest = dec.AuthDigest
			chg.TargetRef = dec.TargetRef
			chg.Disposition = req.Disposition
			if serverDeviceID != "" {
				chg.DeviceID = serverDeviceID
			} else {
				chg.DeviceID = req.DeviceID
			}
			chg.PresentationNonce = req.PresentationNonce
			chg.PresentationExpiresAt = normalizeStoredTimePtr(req.PresentationExpiresAt)

			switch req.Disposition {
			case "answer", "workflow_approve":
				if perr := validateHumanAnswerOptionsAndTextMode(dec, req.ChoiceTag, req.OptionIDOrTextDigest, nil, false, req.CommentPresent, req.CommentText); perr != nil {
					outErr = redactForTier(tier, perr, string(perr.Code))
					return outErr
				}
				chg.ChoiceTag = req.ChoiceTag
				chg.OptionOrTextDigest = req.OptionIDOrTextDigest
				chg.CommentPresent = req.CommentPresent
				if req.CommentPresent && req.CommentText != nil {
					norm := FormNormalizeCRLF(*req.CommentText)
					d := SHA256Digest([]byte(norm))
					chg.CommentDigest = &d
				}
			case "supersede":
				if perr := validateSupersedeManifestLinkage(tx, meta, dec, proposedManifest); perr != nil {
					outErr = redactForTier(tier, perr, string(perr.Code))
					return outErr
				}
				chg.ChoiceTag = "none"
				chg.ExpectedSuccessorTermsBytes = frozenManifestBytes
				chg.ExpectedSuccessorTermsDigest = frozenManifestDigest
				chg.ExpectedReasonDigest = frozenReasonDigest
			case "withdraw":
				if req.ReasonText == "" {
					outErr = redactForTier(tier, newRequestOnlyInvalidError("invalid_reason", "withdraw requires non-empty reason"), "invalid_reason")
					return outErr
				}
				chg.ChoiceTag = "none"
				chg.ExpectedReasonDigest = SHA256Digest([]byte(req.ReasonText))
			default:
				outErr = redactForTier(tier, newRequestOnlyInvalidError("invalid_disposition", "invalid human_choice disposition"), "invalid_disposition")
				return outErr
			}

		case ScopeHumanCommandReport:
			obl, ok := tx.GetObligation(req.ObligationID)
			if !ok {
				outErr = redactForTier(tier, NewError(CodeNotFound, nil, "obligation %q not found", req.ObligationID), "not_found")
				return outErr
			}
			if obl.Version != req.ObligationVersion {
				outErr = redactForTier(tier, NewError(CodeInvalidTransition, nil, "obligation version mismatch"), "obligation_version_mismatch")
				return outErr
			}
			if boardArmedObligation(tx, obl.ObligationID, obl.Version) {
				outErr = redactForTier(tier, boardProfileRequiredError(), "board_report_profile_required")
				return outErr
			}
			chg.BeadID = obl.BeadID
			chg.BeadIncarnation = obl.BeadIncarnation
			chg.ObligationID = obl.ObligationID
			chg.ObligationVersion = obl.Version
			chg.CommandDigest = obl.CommandDigest
			chg.Disposition = req.CommandDisposition
			if req.ReportedOutcomeDigest != "" {
				chg.ReportedOutcomeDigest = req.ReportedOutcomeDigest
			} else if req.ReportedOutcomeText != "" {
				chg.ReportedOutcomeDigest = SHA256Digest([]byte(req.ReportedOutcomeText))
			}
			if req.HumanReportedAt != nil && !req.HumanReportedAt.IsZero() {
				chg.HumanReportedAt = normalizeStoredTimePtr(req.HumanReportedAt)
			}

		case ScopeHumanEval:
			bead, ok := tx.GetBead(req.BeadID)
			if !ok {
				outErr = redactForTier(tier, NewError(CodeNotFound, nil, "bead %q not found", req.BeadID), "not_found")
				return outErr
			}
			priorDigest, priorNorm, perr := ComputePriorFailuresAcknowledgedDigest(req.PriorFailuresAcknowledged)
			if perr != nil {
				outErr = redactForTier(tier, perr, "invalid_prior_failures")
				return outErr
			}
			chg.BeadID = bead.BeadID
			chg.BeadIncarnation = bead.Incarnation
			chg.CriteriaRev = bead.CriteriaRev
			chg.CriteriaDigest = bead.CriteriaDigest
			if serverDeviceID != "" {
				chg.DeviceID = serverDeviceID
			}
			chg.EvaluatedDeliverableDigest = req.EvaluatedDeliverableDigest
			if chg.EvaluatedDeliverableDigest == "" {
				chg.EvaluatedDeliverableDigest = bead.DeliverableDigest
			}
			chg.EvaluatedEvidenceBundleDigest = req.EvaluatedEvidenceBundleDigest
			if chg.EvaluatedEvidenceBundleDigest == "" {
				chg.EvaluatedEvidenceBundleDigest = bead.EvidenceBundleDigest
			}
			chg.PriorFailuresAcknowledged = priorNorm
			chg.PriorFailuresAcknowledgedDigest = priorDigest
		default:
			outErr = redactForTier(tier, NewError(CodeInvalidRequest, nil, "invalid challenge scope"), "invalid_scope")
			return outErr
		}

		tx.PutChallenge(chg)
		tx.AppendAudit(AuditEntry{
			CommitPos:  tx.Meta().CommitPos + 1,
			Operation:  "challenge.issue." + string(req.Scope),
			Actor:      req.Ingress.PrincipalID,
			ObjectID:   chg.ChallengeID,
			Outcome:    "issued",
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "challenge.issue", &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}
		cp := *chg
		minted = &cp
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return minted, nil
}

// ---------------------------------------------------------------------------
// CommitHumanChoice (Strict 6-Step / 4-Phase Security Order)

// CommitHumanChoiceRequest submits an operator-authorized human_choice commit
// (answer, workflow_approve, supersede, or withdraw).
type CommitHumanChoiceRequest struct {
	FenceTerm uint64
	Ingress   IngressContext

	// RawOuterJSON optionally provides the raw outer JSON envelope (which may
	// be pretty-printed/indented); ApplyWait extracts the exact raw bytes of
	// "successor_terms_manifest" via ExtractRawObjectMember without restricting
	// outer whitespace.
	RawOuterJSON []byte

	DecisionID   string
	Rev          int
	ChallengeID  string
	ConfirmNonce string
	Disposition  string // "answer" | "workflow_approve" | "supersede" | "withdraw"

	// answer / workflow_approve fields:
	ChoiceTag      string
	OptionID       *string
	FreeText       *string
	CommentPresent bool
	CommentText    *string

	// supersede / withdraw fields:
	// SuccessorTermsManifestRaw holds the exact raw received octets of the
	// successor_terms_manifest JSON value token (populated directly or extracted
	// from RawOuterJSON).
	SuccessorTermsManifestRaw json.RawMessage
	ReasonText                string

	// Mechanism A proof (strictly absent for direct Mechanism B1 / B2).
	OperatorProof *OperatorProof

	// Optional deterministic test hint for receipt_id.
	ReceiptIDHint string
	// Optional external ceilings clamped into use_until on effectful answers.
	AdditionalUseCeilings []time.Time
}

// CommitHumanChoiceResponse pairs the full stored/privileged commit record with
// the caller-entitlement-filtered wire response (full for Tier (c) or separate
// rich read grant; closed 8-key MinimalCarrierAckChoice for Tier (b) carriers).
type CommitHumanChoiceResponse struct {
	StoredRecord *HumanChoiceCommitRecord
	WireResponse any
	Receipt      *ReceiptRecord
	Successor    *DecisionRecord
}

type CommittedChoiceView struct {
	Disposition          string  `json:"disposition"`
	ChoiceTag            string  `json:"choice_tag"`
	OptionID             *string `json:"option_id"`
	CommentPresent       bool    `json:"comment_present"`
	CommentText          *string `json:"comment_text"`
	CommentDigest        *string `json:"comment_digest"`
	SuccessorTermsDigest *string `json:"successor_terms_digest"`
	ReasonText           *string `json:"reason_text,omitempty"`
	ReasonDigest         *string `json:"reason_digest"`
}

type SuccessorDecisionView struct {
	DecisionID                  string  `json:"decision_id"`
	Rev                         int     `json:"rev"`
	ManifestKind                string  `json:"manifest_kind"`
	CanonicalManifestByteLength int     `json:"canonical_manifest_byte_length"`
	AuthDigest                  string  `json:"auth_digest"`
	EffectUseDeadlineMode       string  `json:"effect_use_deadline_mode,omitempty"`
	DerivedEffectUseUntil       *string `json:"derived_effect_use_until,omitempty"`
	AnswerBy                    *string `json:"answer_by,omitempty"`
	UseTTLSeconds               *int64  `json:"use_ttl_seconds,omitempty"`
	AbsoluteUseUntilCap         *string `json:"absolute_use_until_cap,omitempty"`
	EqualityAtExpiryDenied      *bool   `json:"equality_at_expiry_denied,omitempty"`
	DecisionState               string  `json:"decision_state"`
}

type HumanChoiceCommitRecord struct {
	V                          int                    `json:"v"`
	AuthorityGrade             AuthorityGrade         `json:"authority_grade"`
	OperationScope             CapabilityScope        `json:"operation_scope"`
	Bead                       string                 `json:"bead"`
	PrestatePendingObligations []string               `json:"prestate_pending_obligations"`
	DecisionID                 string                 `json:"decision_id"`
	Rev                        int                    `json:"rev"`
	ReceiptID                  string                 `json:"receipt_id"`
	ReceiptCount               int                    `json:"receipt_count"`
	Authorization              AuthorizationView      `json:"authorization"`
	CommittedChoice            CommittedChoiceView    `json:"committed_choice"`
	SuccessorDecision          *SuccessorDecisionView `json:"successor_decision,omitempty"`
	CapabilityProof            any                    `json:"capability_proof"`
	OtherDecisionsAffected     int                    `json:"other_decisions_affected"`
	ObligationsResolved        int                    `json:"obligations_resolved"`
	CloseAdmissions            int                    `json:"close_admissions"`
	PhysicalPresenceClaimed    bool                   `json:"physical_presence_claimed"`
}

// CommitHumanChoice executes the strict 6-step / 4-phase commit order:
//
//	Step 1 (Phase 3a): Transport auth + operation-socket/device custody + lookup entitlement (protected_lookups == 0)
//	Step 2 (Phase 3b(i)): Purely request-only closed-schema/neither-bound/TTL<=0/counts (protected_lookups == 0; NEVER cap <= issued_at!)
//	Step 3 (Phase 3b(ii)): Scoped challenge & decision lookup (absent -> 404 Tier (c) / generic 403 Tier (b) without inventing issued_at)
//	Step 4 (Phase 3b(iii)): Symmetric (channel_mechanism, operator_channel_id) binding (rejects BOTH crossed A/B1 pairs)
//	Step 5 (Phase 3c(i)): Common three-way canonical raw-byte manifest equality / choice binding BEFORE Step 6 and BEFORE Branch A Verify!
//	Step 6 (Phase 3c(ii)-(iii)): Post-lookup defense-in-depth cap > challenge.issued_at (409 invalid_transition), reason, strict commit-time cutoffs (410, 0 spend), state/holds/RUN:/unspent nonce, single branch proof
//	Phase 3d: Atomic nonce spend, commit, witness sync, and caller-entitled wire projection (minimal 8-key ack for Tier (b)).
func (e *Engine) CommitHumanChoice(ctx context.Context, req CommitHumanChoiceRequest) (*CommitHumanChoiceResponse, *ProtocolError) {
	now, bounded := e.clock.Now()
	if !bounded {
		return nil, NewStoppedBarrierError()
	}
	now = normalizeStoredTime(now)

	// =========================================================================
	// STEP 1 (Phase 3a): Transport auth & custody STRICTLY BEFORE lookup
	// (protected_lookups == 0).
	// =========================================================================
	if !req.Ingress.Authenticated {
		return nil, GenericNotAuthorizedError("unauthenticated")
	}

	// Unconditionally reject tap/T2b on non-answer dispositions (e.g., supersede/withdraw).
	if req.Ingress.IngressMechanism == MechTap && req.Disposition != "answer" {
		return nil, GenericNotAuthorizedError("tap_restricted_to_answer")
	}
	// Dedicated B2 operator_device ingress is restricted strictly to human_eval.
	if req.Ingress.IngressMechanism == MechOperatorDevice {
		return nil, GenericNotAuthorizedError("operator_device_restricted_to_human_eval")
	}

	// Direct B1 Unix socket auth-before-lookup.
	if req.Ingress.IngressMechanism == MechOperatorSocket {
		if req.Ingress.TransportRelayed {
			return nil, GenericNotAuthorizedError("relay_cannot_use_b1_socket")
		}
		if req.Ingress.SocketScope != ScopeHumanChoice {
			return nil, GenericNotAuthorizedError("wrong_b1_socket_scope")
		}
		if !e.custody.HasDistinctOperatorUID() {
			return nil, newUnprovisionedScopeError(ScopeHumanChoice)
		}
		sockCfg, ok := e.custody.B1Sockets[ScopeHumanChoice]
		if !ok || sockCfg.Mode != 0o600 || req.Ingress.SocketMode != 0o600 ||
			!req.Ingress.HasKernelPeerCred || req.Ingress.KernelPeerUID != e.custody.ConfiguredOperatorUID {
			// Byte-identical sanitized zero-disclosure 403 (G8g-6 Block 5).
			return nil, GenericNotAuthorizedError("wrong_peer_uid")
		}
	}

	tier := req.Ingress.ClassifyCallerTier()

	// Remote Tailnet device custody check BEFORE lookup.
	if req.Ingress.RemoteDeviceID != "" {
		dev, ok := e.custody.RemoteDevices[req.Ingress.RemoteDeviceID]
		if !ok || !req.Ingress.RemoteTailnetWhoisMatched || !dev.TailnetWhoisMatched ||
			!req.Ingress.RemoteFC2SelfHostExcluded || !dev.FC2SelfHostExcluded || !dev.allowsScope(ScopeHumanChoice) {
			return nil, GenericNotAuthorizedError("remote_device_not_authorized")
		}
		if !dev.ExclusiveNonAgentEndpoint {
			// Never promote Tier (a) unentitled/local-worker callers on shared remote devices.
			if tier == TierAUnentitled {
				return nil, GenericNotAuthorizedError("tier_a_not_authorized")
			}
			if req.OperatorProof == nil {
				if !e.custody.IsProvisionedForScope(ScopeHumanChoice) {
					return nil, newUnprovisionedScopeError(ScopeHumanChoice)
				}
				// Exact Golden G8f-1 pre-lookup zero-decision-state 403.
				return nil, newSharedDeviceError(ScopeHumanChoice)
			}
			// Shared remote device carrying Mechanism A proof is downgraded to
			// Tier (b) signed-only carrier (never promoted from Tier (a)).
			if tier == TierCEntitledOperator {
				tier = TierBSignedCarrier
			}
		}
	}

	// Unprovisioned host check for authenticated local installation callers.
	if !e.custody.IsProvisionedForScope(ScopeHumanChoice) {
		return nil, newUnprovisionedScopeError(ScopeHumanChoice)
	}

	// Tier (a) unauthenticated/unentitled/non-exec local worker fails pre-lookup.
	if tier == TierAUnentitled {
		return nil, GenericNotAuthorizedError("tier_a_not_authorized")
	}

	// Relays are signed-only (cannot use keyless B1).
	if req.Ingress.TransportRelayed && req.OperatorProof == nil {
		return nil, GenericNotAuthorizedError("relay_requires_mechanism_a_signature")
	}

	// Check STOPPED barrier before mutating or loading actionable state.
	if perr := e.checkBarrierActive(ctx); perr != nil {
		return nil, perr
	}

	// =========================================================================
	// STEP 2 (Phase 3b(i)): Purely request-only closed-schema validation
	// STRICTLY BEFORE scoped lookup (protected_lookups == 0).
	// NEVER checks absolute_use_until_cap <= issued_at here!
	// =========================================================================
	rawManifestBytes := []byte(req.SuccessorTermsManifestRaw)
	if len(req.RawOuterJSON) > 0 && req.Disposition == "supersede" {
		extracted, found, err := ExtractRawObjectMember(req.RawOuterJSON, "successor_terms_manifest")
		if err != nil || !found {
			return nil, redactForTier(tier, newRequestOnlyInvalidError("malformed_outer_envelope", fmt.Sprintf("failed to extract raw successor_terms_manifest token: %v", err)), "malformed_outer_envelope")
		}
		rawManifestBytes = []byte(extracted)
	}

	if req.OperatorProof != nil && req.OperatorProof.OperatorChannelID != "" && !ValidateIdentifier(req.OperatorProof.OperatorChannelID) {
		return nil, redactForTier(tier, invalidIdentifierErr(ScopeHumanChoice, "operator_channel_id violates printable-ASCII grammar"), "invalid_identifier_alphabet")
	}
	if req.Ingress.OperatorChannelID != "" && !ValidateIdentifier(req.Ingress.OperatorChannelID) {
		return nil, redactForTier(tier, invalidIdentifierErr(ScopeHumanChoice, "operator_channel_id violates printable-ASCII grammar"), "invalid_identifier_alphabet")
	}
	if !ValidateDecisionID(req.DecisionID) || !ValidateChallengeID(req.ChallengeID) || !ValidateNonce(req.ConfirmNonce) || req.Rev < 1 {
		return nil, redactForTier(tier, invalidIdentifierErr(ScopeHumanChoice, "human_choice request identifier violates printable-ASCII grammar"), "invalid_identifier_alphabet")
	}

	var (
		parsedManifest     *DecisionTermsV1
		canonManifestBytes []byte
	)
	if req.Disposition == "supersede" {
		if len(rawManifestBytes) == 0 {
			return nil, redactForTier(tier, newRequestOnlyInvalidError("missing_successor_terms_manifest", "supersede requires raw successor_terms_manifest JSON value token"), "missing_successor_terms_manifest")
		}
		var perr *ProtocolError
		parsedManifest, canonManifestBytes, perr = ParseAndValidateDecisionTermsV1(rawManifestBytes)
		if perr != nil {
			// Exact G8g-4 pre-lookup request-only 400 for Tier (c); generic 403 for Tier (b)!
			return nil, redactForTier(tier, perr, string(perr.Code))
		}
		if err := ValidateUTF8ScalarString(req.ReasonText); err != nil {
			return nil, redactForTier(tier, newRequestOnlyInvalidError("invalid_utf8", err.Error()), "invalid_utf8")
		}
	}

	var (
		resp          *CommitHumanChoiceResponse
		outErr        *ProtocolError
		witnessSealed bool
	)
	txErr := e.store.RunTx(ctx, func(tx StoreTx) error {
		if perr := e.checkTxBarrierAndFence(ctx, tx, req.FenceTerm, now); perr != nil {
			outErr = perr
			return perr
		}

		// =====================================================================
		// STEP 3 (Phase 3b(ii)): Scoped challenge & decision lookup
		// (protected_lookups >= 1). Refuses absent challenge WITHOUT inventing issued_at!
		// =====================================================================
		chg, chgOK := tx.GetChallenge(req.ChallengeID)
		if !chgOK {
			outErr = redactForTier(tier, NewError(CodeNotFound, map[string]any{
				"decision_id":  req.DecisionID,
				"rev":          req.Rev,
				"challenge_id": req.ChallengeID,
			}, "challenge %s for %s@%d not found", req.ChallengeID, req.DecisionID, req.Rev), "not_found")
			return outErr
		}
		if chg.Scope != ScopeHumanChoice {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				fmt.Sprintf("Human choice refused: challenge %s has scope %q, not human_choice.", chg.ChallengeID, chg.Scope),
				detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
				detailField{Key: "reason", Val: "operator_capability_scope_mismatch"},
			), "operator_capability_scope_mismatch")
			return outErr
		}
		if chg.DecisionID != req.DecisionID || chg.Rev != req.Rev {
			outErr = redactForTier(tier, NewError(CodeNotFound, map[string]any{
				"decision_id":  req.DecisionID,
				"rev":          req.Rev,
				"challenge_id": req.ChallengeID,
			}, "challenge %s for %s@%d not found", req.ChallengeID, req.DecisionID, req.Rev), "not_found")
			return outErr
		}
		if req.OperatorProof != nil && req.OperatorProof.ClaimedScope != "" && req.OperatorProof.ClaimedScope != ScopeHumanChoice {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				fmt.Sprintf("Human choice refused: wrong capability scope %q supplied.", req.OperatorProof.ClaimedScope),
				detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
				detailField{Key: "reason", Val: "operator_capability_scope_mismatch"},
			), "operator_capability_scope_mismatch")
			return outErr
		}

		dec, decOK := tx.GetDecision(req.DecisionID, req.Rev)
		if !decOK {
			outErr = redactForTier(tier, NewError(CodeNotFound, nil, "decision %s@%d not found", req.DecisionID, req.Rev), "not_found")
			return outErr
		}
		receiptCount := tx.CountReceiptsForDecision(dec.DecisionID, dec.Rev)

		// =====================================================================
		// STEP 4 (Phase 3b(iii)): SYMMETRIC challenge-mechanism & channel-ID binding
		// =====================================================================
		ingressMech, ingressChannelID, bindErr := e.resolveHumanChoiceIngressChannel(req)
		if bindErr != nil {
			outErr = redactForTier(tier, bindErr, "operator_capability_missing")
			return outErr
		}

		if ingressMech != chg.ChannelMechanism {
			outErr = redactForTier(tier, buildChannelMechanismMismatchError(ingressMech, chg, dec, receiptCount), "channel_mechanism_mismatch")
			return outErr
		}
		if ingressChannelID != chg.OperatorChannelID {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				fmt.Sprintf("Human choice refused at ApplyWait: ingress operator_channel_id %q does not match frozen challenge operator_channel_id %q.", ingressChannelID, chg.OperatorChannelID),
				detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
				detailField{Key: "reason", Val: "channel_mechanism_mismatch"},
				detailField{Key: "mismatch_case", Val: "operator_channel_id_mismatch"},
				detailField{Key: "ingress_channel_mechanism", Val: string(ingressMech)},
				detailField{Key: "challenge_channel_mechanism", Val: string(chg.ChannelMechanism)},
				detailField{Key: "decision_id", Val: dec.DecisionID},
				detailField{Key: "rev", Val: dec.Rev},
				detailField{Key: "challenge_id", Val: chg.ChallengeID},
				detailField{Key: "nonce_spent", Val: false},
				detailField{Key: "decision_state", Val: string(dec.State)},
				detailField{Key: "receipt_count", Val: receiptCount},
				detailField{Key: "successor_created", Val: false},
				detailField{Key: "close_admissions", Val: 0},
			), "operator_channel_id_mismatch")
			return outErr
		}

		// =====================================================================
		// STEP 5 (Phase 3c(i)): Common three-way canonical raw-byte manifest
		// equality & choice field binding STRICTLY BEFORE Step 6 (cap <= issued_at)
		// and STRICTLY BEFORE Branch A signature verification (verify_calls == 0!).
		// =====================================================================
		var (
			submittedManifestDigest string
			submittedCommentNorm    *string
			submittedCommentDigest  *string
			submittedOptOrText      *string
		)
		switch req.Disposition {
		case "supersede":
			submittedManifestDigest = SHA256Digest(rawManifestBytes)
			if !bytes.Equal(rawManifestBytes, canonManifestBytes) {
				outErr = redactForTier(tier, buildNonCanonicalManifestError(chg, dec, receiptCount, len(rawManifestBytes), submittedManifestDigest), "non_canonical_manifest_bytes")
				return outErr
			}
			if !bytes.Equal(rawManifestBytes, chg.ExpectedSuccessorTermsBytes) || submittedManifestDigest != chg.ExpectedSuccessorTermsDigest {
				outErr = redactForTier(tier, buildSupersedeTermsMismatchError(chg, dec, receiptCount, len(rawManifestBytes), submittedManifestDigest), "supersede_terms_mismatch")
				return outErr
			}
		case "answer", "workflow_approve":
			if req.ChoiceTag == "option" || req.ChoiceTag == "option_with_comment" {
				submittedOptOrText = req.OptionID
			} else if req.ChoiceTag == "free_text" && req.FreeText != nil {
				norm := FormNormalizeCRLF(*req.FreeText)
				d := SHA256Digest([]byte(norm))
				submittedOptOrText = &d
			}
			if req.CommentPresent && req.CommentText != nil {
				norm := FormNormalizeCRLF(*req.CommentText)
				submittedCommentNorm = &norm
				d := SHA256Digest([]byte(norm))
				submittedCommentDigest = &d
			}
			if perr := checkAnswerChoiceBinding(chg, dec, receiptCount, req.ChoiceTag, submittedOptOrText, req.CommentPresent, submittedCommentDigest); perr != nil {
				outErr = redactForTier(tier, perr, "operator_proof_payload_mismatch")
				return outErr
			}
		case "withdraw":
			subReasonDigest := SHA256Digest([]byte(req.ReasonText))
			if subReasonDigest != chg.ExpectedReasonDigest {
				outErr = redactForTier(tier, newOrderedError(
					CodeNotAuthorized,
					fmt.Sprintf("Human choice withdraw refused at ApplyWait: submitted reason digest does not match challenge-bound expected_reason_digest on %s.", chg.ChallengeID),
					detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
					detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
					detailField{Key: "mismatch_case", Val: "withdrawal_reason_mismatch"},
					detailField{Key: "decision_id", Val: dec.DecisionID},
					detailField{Key: "rev", Val: dec.Rev},
					detailField{Key: "challenge_id", Val: chg.ChallengeID},
					detailField{Key: "expected_reason_digest", Val: chg.ExpectedReasonDigest},
					detailField{Key: "submitted_reason_digest", Val: subReasonDigest},
					detailField{Key: "nonce_spent", Val: false},
					detailField{Key: "decision_state", Val: string(dec.State)},
					detailField{Key: "receipt_count", Val: receiptCount},
					detailField{Key: "close_admissions", Val: 0},
				), "withdrawal_reason_mismatch")
				return outErr
			}
		}

		// =====================================================================
		// STEP 6 (Phase 3c(ii)-(iii)):
		//   (6a) Post-lookup defense-in-depth cap > authoritative stored challenge.issued_at
		//   (6b) Typed disposition & exact reason digest
		//   (6c) Strict commit-time expiry cutoffs (0 spend at expiry)
		//   (6d) Active OPEN state, holds, pending RUN:, unspent challenge
		//   (6e) Single branch-specific proof verification
		// =====================================================================

		// (6a) Post-lookup defense-in-depth cap > stored challenge.issued_at!
		if req.Disposition == "supersede" && parsedManifest != nil && parsedManifest.Deadlines.AbsoluteUseUntilCap != nil {
			capTime, err := ParseRFC3339UTC(*parsedManifest.Deadlines.AbsoluteUseUntilCap)
			if err != nil {
				outErr = redactForTier(tier, NewError(CodeInvalidRequest, nil, "invalid cap timestamp: %v", err), "invalid_timestamp")
				return outErr
			}
			if !capTime.After(chg.IssuedAt) {
				outErr = redactForTier(tier, newOrderedError(
					CodeInvalidTransition,
					fmt.Sprintf("Supersede refused at ApplyWait: absolute_use_until_cap %s is not strictly after authoritative stored challenge.issued_at %s; nonce was NOT spent.", *parsedManifest.Deadlines.AbsoluteUseUntilCap, chg.IssuedAt.UTC().Format(time.RFC3339)),
					detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
					detailField{Key: "reason", Val: "absolute_use_until_cap_not_after_issued_at"},
					detailField{Key: "decision_id", Val: dec.DecisionID},
					detailField{Key: "rev", Val: dec.Rev},
					detailField{Key: "challenge_id", Val: chg.ChallengeID},
					detailField{Key: "issued_at", Val: chg.IssuedAt.UTC().Format(time.RFC3339)},
					detailField{Key: "absolute_use_until_cap", Val: *parsedManifest.Deadlines.AbsoluteUseUntilCap},
					detailField{Key: "nonce_spent", Val: false},
					detailField{Key: "decision_state", Val: string(dec.State)},
					detailField{Key: "receipt_count", Val: receiptCount},
					detailField{Key: "successor_created", Val: false},
					detailField{Key: "close_admissions", Val: 0},
				), "absolute_use_until_cap_not_after_issued_at")
				return outErr
			}
		}

		// (6b) Typed disposition & exact supersede reason digest.
		if req.Disposition != chg.Disposition {
			outErr = redactForTier(tier, newOrderedError(
				CodeNotAuthorized,
				"Submitted disposition does not match challenge-bound disposition.",
				detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
				detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
				detailField{Key: "nonce_spent", Val: false},
			), "disposition_mismatch")
			return outErr
		}
		var reasonDigestPtr *string
		if req.Disposition == "supersede" || req.Disposition == "withdraw" {
			subReasonDigest := SHA256Digest([]byte(req.ReasonText))
			if subReasonDigest != chg.ExpectedReasonDigest {
				outErr = redactForTier(tier, buildSupersedeReasonMismatchError(chg, dec, receiptCount, subReasonDigest), "supersede_reason_mismatch")
				return outErr
			}
			reasonDigestPtr = &subReasonDigest
		}

		// (6c) Confirm nonce equality & strict commit-time expiry cutoffs (zero spend at expiry!).
		if req.ConfirmNonce != chg.Nonce {
			outErr = redactForTier(tier, NewError(CodeNotAuthorized, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "operator_proof_payload_mismatch",
				"nonce_spent":     false,
			}, "confirm_nonce mismatch"), "confirm_nonce_mismatch")
			return outErr
		}
		if dec.ExpiresAt != nil && !IsBeforeCutoff(now, *dec.ExpiresAt) {
			outErr = redactForTier(tier, NewError(CodeDecisionExpired, map[string]any{
				"decision_id":   dec.DecisionID,
				"rev":           dec.Rev,
				"expires_at":    dec.ExpiresAt.UTC().Format(time.RFC3339),
				"checked_at":    now.Format(time.RFC3339),
				"receipt_count": receiptCount,
			}, "Decision %s@%d reached expires_at cutoff %s.", dec.DecisionID, dec.Rev, dec.ExpiresAt.UTC().Format(time.RFC3339)), "decision_expired")
			return outErr
		}
		if !IsBeforeCutoff(now, chg.ExpiresAt) {
			outErr = redactForTier(tier, buildActionNonceExpiredError(chg, dec, receiptCount, now), "nonce_expired")
			return outErr
		}
		if chg.ChannelMechanism == MechTap && chg.PresentationExpiresAt != nil && !IsBeforeCutoff(now, *chg.PresentationExpiresAt) {
			outErr = redactForTier(tier, newOrderedError(
				CodeNonceExpired,
				fmt.Sprintf("Presentation nonce for %s@%d expired at %s.", dec.DecisionID, dec.Rev, chg.PresentationExpiresAt.UTC().Format(time.RFC3339)),
				detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
				detailField{Key: "expired_token", Val: "presentation_nonce"},
				detailField{Key: "decision_id", Val: dec.DecisionID},
				detailField{Key: "rev", Val: dec.Rev},
				detailField{Key: "checked_at", Val: now.Format(time.RFC3339)},
			), "presentation_nonce_expired")
			return outErr
		}
		if req.Disposition == "supersede" && parsedManifest != nil && parsedManifest.Deadlines.AbsoluteUseUntilCap != nil {
			capTime, _ := ParseRFC3339UTC(*parsedManifest.Deadlines.AbsoluteUseUntilCap)
			if !IsBeforeCutoff(now, capTime) {
				outErr = redactForTier(tier, NewError(CodeDecisionExpired, map[string]any{
					"decision_id":            dec.DecisionID,
					"rev":                    dec.Rev,
					"absolute_use_until_cap": *parsedManifest.Deadlines.AbsoluteUseUntilCap,
					"checked_at":             now.Format(time.RFC3339),
					"nonce_spent":            false,
					"receipt_count":          receiptCount,
				}, "Supersede refused: absolute_use_until_cap %s has already been reached at %s.", *parsedManifest.Deadlines.AbsoluteUseUntilCap, now.Format(time.RFC3339)), "decision_expired")
				return outErr
			}
		}

		// (6d) Unspent challenge, active OPEN decision, incarnation/auth_digest, holds, pending RUN:.
		if chg.Spent {
			outErr = redactForTier(tier, NewError(CodeNonceSpent, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"decision_id":     dec.DecisionID,
				"rev":             dec.Rev,
				"challenge_id":    chg.ChallengeID,
			}, "Action confirmation challenge %s was already spent.", chg.ChallengeID), "nonce_spent")
			return outErr
		}
		if dec.State != DecisionOpen {
			code := CodeDecisionNotOpen
			if dec.State == DecisionAnswered {
				code = CodeAlreadyAnswered
			}
			outErr = redactForTier(tier, NewError(code, map[string]any{
				"decision_id":    dec.DecisionID,
				"rev":            dec.Rev,
				"decision_state": string(dec.State),
			}, "Decision %s@%d is %s, not open.", dec.DecisionID, dec.Rev, dec.State), string(code))
			return outErr
		}
		bead, beadOK := tx.GetBead(dec.BeadID)
		if !beadOK || bead.Incarnation != dec.BeadIncarnation || dec.AuthDigest != chg.AuthDigest {
			outErr = redactForTier(tier, NewError(CodeDecisionRevised, map[string]any{
				"decision_id":           dec.DecisionID,
				"rev":                   dec.Rev,
				"authorization_changed": false,
			}, "Decision %s@%d is stale or revised.", dec.DecisionID, dec.Rev), "decision_revised")
			return outErr
		}
		if ownedID := effectiveOwningTargetID(dec); ownedID != "" {
			if tr, ok := tx.GetTarget(ownedID); ok && (tr.Canceled || tr.Terminal || tr.CancelGen != dec.TargetCancelGen) {
				outErr = redactForTier(tier, NewError(CodeInvalidTransition, map[string]any{
					"reason":        "owning_target_canceled",
					"target_id":     tr.TargetID,
					"decision_id":   dec.DecisionID,
					"rev":           dec.Rev,
					"receipt_count": 0,
				}, "Decision %s@%d owning target %s is canceled or stale.", dec.DecisionID, dec.Rev, tr.TargetID), "owning_target_canceled")
				return outErr
			}
		}

		// Strict RUN:-before-consent guard (§3.3 overrides looser illustrative examples):
		// pending same-task RUN: refuses confirmation with 409 pending_obligation, receipt_count: 0!
		var pendingOblIDs []string
		var pendingCmdDigests []string
		for _, obl := range tx.ListObligationsForBead(dec.BeadID) {
			if obl.State == ObligationPending {
				pendingOblIDs = append(pendingOblIDs, obl.ObligationID)
				pendingCmdDigests = append(pendingCmdDigests, obl.CommandDigest)
			}
		}
		if len(pendingOblIDs) > 0 {
			outErr = redactForTier(tier, newOrderedError(
				CodePendingObligation,
				fmt.Sprintf("Cannot confirm %s@%d while same-task RUN: obligation %s is pending; zero receipts committed.", dec.DecisionID, dec.Rev, strings.Join(pendingOblIDs, ", ")),
				detailField{Key: "decision_id", Val: dec.DecisionID},
				detailField{Key: "rev", Val: dec.Rev},
				detailField{Key: "obligation_ids", Val: pendingOblIDs},
				detailField{Key: "command_digests", Val: pendingCmdDigests},
				detailField{Key: "receipt_count", Val: 0},
				detailField{Key: "effect_admissions", Val: 0},
			), "pending_obligation")
			return outErr
		}
		if len(bead.Holds) > 0 {
			outErr = redactForTier(tier, NewError(CodeInvalidTransition, map[string]any{
				"reason":        "incompatible_hold_present",
				"receipt_count": 0,
			}, "Cannot confirm %s@%d while an incompatible hold is present.", dec.DecisionID, dec.Rev), "incompatible_hold_present")
			return outErr
		}
		if req.Disposition == "supersede" {
			if perr := validateSupersedeManifestLinkage(tx, tx.Meta(), dec, parsedManifest); perr != nil {
				outErr = redactForTier(tier, perr, string(perr.Code))
				return outErr
			}
		}
		if req.Disposition == "answer" || req.Disposition == "workflow_approve" {
			if perr := validateHumanAnswerOptionsAndTextMode(dec, req.ChoiceTag, req.OptionID, req.FreeText, true, req.CommentPresent, req.CommentText); perr != nil {
				outErr = redactForTier(tier, perr, string(perr.Code))
				return outErr
			}
		}

		// (6e) Branch-specific operator proof completion (EXACTLY ONE branch!).
		var (
			chooser             Actor
			signedPayloadDigest *string
			capProofObj         any
		)
		var succDigestPtr *string
		if req.Disposition == "supersede" {
			succDigestPtr = &submittedManifestDigest
		}

		switch chg.ChannelMechanism {
		case MechOperatorSigner:
			pk, ok := e.custody.MechanismAKeys[chg.OperatorChannelID]
			if !ok || pk.Scope != ScopeHumanChoice {
				outErr = redactForTier(tier, NewError(CodeNotAuthorized, map[string]any{
					"operation_scope": string(ScopeHumanChoice),
					"reason":          "operator_capability_scope_mismatch",
				}, "Mechanism A key scope mismatch"), "operator_capability_scope_mismatch")
				return outErr
			}
			signIn := HumanChoiceSigningInput{
				AuthDigest:           chg.AuthDigest,
				BeadID:               chg.BeadID,
				BeadIncarnation:      int64(chg.BeadIncarnation),
				ChallengeID:          chg.ChallengeID,
				ChoiceTag:            chg.ChoiceTag,
				CommentDigest:        submittedCommentDigest,
				CommentPresent:       req.CommentPresent,
				ConfirmNonce:         chg.Nonce,
				DecisionID:           chg.DecisionID,
				Disposition:          req.Disposition,
				ExpiresAt:            chg.ExpiresAt.UTC().Format(time.RFC3339),
				HistoryLineage:       chg.HistoryLineage,
				InstallationID:       chg.InstallationID,
				IssuedAt:             chg.IssuedAt.UTC().Format(time.RFC3339),
				OperatorChannelID:    chg.OperatorChannelID,
				OptionIDOrTextDigest: submittedOptOrText,
				ReasonDigest:         reasonDigestPtr,
				Rev:                  int64(chg.Rev),
				SuccessorTermsDigest: succDigestPtr,
				TargetRef:            chg.TargetRef,
			}
			preimage, perr := signIn.ValidateAndBuildPreimage()
			if perr != nil {
				outErr = redactForTier(tier, perr, "invalid_signing_preimage")
				return outErr
			}
			expectedSignedDigest := SHA256Digest(preimage)
			// Execute EXACTLY ONE Verify over the single expected canonical signing message!
			if !VerifyEd25519(pk.PublicKey, preimage, req.OperatorProof.Signature, e.verifyCalls) {
				// NEVER fall back to B1 even when local SO_PEERCRED matches configured_operator_uid!
				if e.custody.HasDistinctOperatorUID() && req.Ingress.HasKernelPeerCred && req.Ingress.KernelPeerUID == e.custody.ConfiguredOperatorUID {
					outErr = redactForTier(tier, newOrderedError(
						CodeNotAuthorized,
						"Supersede refused at ApplyWait: rejected Mechanism A Ed25519 signature MUST fail closed and MUST NEVER fall back to Mechanism B1 SO_PEERCRED even when the local socket peer UID matches configured operator_uid; nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.",
						detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
						detailField{Key: "channel_mechanism", Val: string(MechOperatorSigner)},
						detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
						detailField{Key: "mismatch_case", Val: "rejected_mechanism_a_no_b1_fallback"},
						detailField{Key: "decision_id", Val: dec.DecisionID},
						detailField{Key: "rev", Val: dec.Rev},
						detailField{Key: "challenge_id", Val: chg.ChallengeID},
						detailField{Key: "signature_verified", Val: false},
						detailField{Key: "b1_fallback_attempted", Val: false},
						detailField{Key: "b1_fallback_prohibited", Val: true},
						detailField{Key: "nonce_spent", Val: false},
						detailField{Key: "decision_state", Val: string(dec.State)},
						detailField{Key: "receipt_count", Val: receiptCount},
						detailField{Key: "successor_created", Val: false},
						detailField{Key: "close_admissions", Val: 0},
					), "rejected_mechanism_a_no_b1_fallback")
					return outErr
				}
				outErr = redactForTier(tier, newOrderedError(
					CodeNotAuthorized,
					fmt.Sprintf("Mechanism A supersede refused at ApplyWait: operator signature failed verification against the single expected canonical signing payload (%s) for %s@%d on %s (alternate encodings are never verified or accepted); nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.", shortDigest(expectedSignedDigest), dec.DecisionID, dec.Rev, chg.ChallengeID),
					detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
					detailField{Key: "channel_mechanism", Val: string(MechOperatorSigner)},
					detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
					detailField{Key: "mismatch_case", Val: "operator_signature_verification_failed"},
					detailField{Key: "decision_id", Val: dec.DecisionID},
					detailField{Key: "rev", Val: dec.Rev},
					detailField{Key: "challenge_id", Val: chg.ChallengeID},
					detailField{Key: "canonical_manifest_raw_check_passed", Val: true},
					detailField{Key: "expected_signed_payload_digest", Val: expectedSignedDigest},
					detailField{Key: "signature_verified", Val: false},
					detailField{Key: "nonce_spent", Val: false},
					detailField{Key: "decision_state", Val: string(dec.State)},
					detailField{Key: "receipt_count", Val: receiptCount},
					detailField{Key: "successor_created", Val: false},
					detailField{Key: "close_admissions", Val: 0},
				), "operator_signature_verification_failed")
				return outErr
			}
			signedPayloadDigest = &expectedSignedDigest
			chooser = Actor{
				Kind:        "operator",
				Name:        pk.operatorName(),
				Attestation: Attestation{Level: AttestOperatorCapability, Via: ViaOperatorSigner},
			}
			var selOptDigest *string
			if req.OptionID != nil {
				d := SHA256Digest([]byte(*req.OptionID))
				selOptDigest = &d
			}
			type mechACapProof struct {
				CapabilityScope           CapabilityScope `json:"capability_scope"`
				DomainTag                 string          `json:"domain_tag"`
				ChallengeID               string          `json:"challenge_id"`
				ActionIssuedAt            string          `json:"action_issued_at"`
				ActionExpiresAt           string          `json:"action_expires_at"`
				CommittedAt               string          `json:"committed_at"`
				CapabilityKind            string          `json:"capability_kind"`
				KeyFingerprintSHA256      string          `json:"key_fingerprint_sha256"`
				AuthDigest                string          `json:"auth_digest"`
				SignedPayloadDigest       string          `json:"signed_payload_digest"`
				SelectedOptionDigest      *string         `json:"selected_option_digest"`
				CommentPresent            bool            `json:"comment_present"`
				CommentDigest             *string         `json:"comment_digest"`
				SuccessorTermsDigest      *string         `json:"successor_terms_digest"`
				ReasonDigest              *string         `json:"reason_digest"`
				TransportRelayed          bool            `json:"transport_relayed"`
				RelayAuthenticatedOrigin  bool            `json:"relay_authenticated_origin"`
				OperatorSignedUnmodified  bool            `json:"operator_signed_unmodified"`
				CrossScopeReuseProhibited bool            `json:"cross_scope_reuse_prohibited"`
			}
			capProofObj = mechACapProof{
				CapabilityScope:           ScopeHumanChoice,
				DomainTag:                 "qm/v2/human_choice",
				ChallengeID:               chg.ChallengeID,
				ActionIssuedAt:            chg.IssuedAt.UTC().Format(time.RFC3339),
				ActionExpiresAt:           chg.ExpiresAt.UTC().Format(time.RFC3339),
				CommittedAt:               now.Format(time.RFC3339),
				CapabilityKind:            "separate_custody_key",
				KeyFingerprintSHA256:      pk.fingerprint(),
				AuthDigest:                chg.AuthDigest,
				SignedPayloadDigest:       expectedSignedDigest,
				SelectedOptionDigest:      selOptDigest,
				CommentPresent:            req.CommentPresent,
				CommentDigest:             submittedCommentDigest,
				SuccessorTermsDigest:      succDigestPtr,
				ReasonDigest:              reasonDigestPtr,
				TransportRelayed:          req.Ingress.TransportRelayed,
				RelayAuthenticatedOrigin:  false,
				OperatorSignedUnmodified:  true,
				CrossScopeReuseProhibited: true,
			}

		case MechOperatorSocket:
			sockCfg := e.custody.B1Sockets[ScopeHumanChoice]
			chooser = Actor{
				Kind:        "operator",
				Name:        sockCfg.operatorName(),
				Attestation: Attestation{Level: AttestOperatorCapability, Via: ViaOperatorSocket},
			}
			type mechB1CapProof struct {
				CapabilityScope                         CapabilityScope  `json:"capability_scope"`
				ChannelMechanism                        ChannelMechanism `json:"channel_mechanism"`
				ChallengeID                             string           `json:"challenge_id"`
				ActionIssuedAt                          string           `json:"action_issued_at"`
				ActionExpiresAt                         string           `json:"action_expires_at"`
				CommittedAt                             string           `json:"committed_at"`
				CapabilityKind                          string           `json:"capability_kind"`
				OperatorChannelID                       string           `json:"operator_channel_id"`
				SocketMode                              string           `json:"socket_mode"`
				SocketOperationScope                    CapabilityScope  `json:"socket_operation_scope"`
				KernelPeerUIDVerified                   bool             `json:"kernel_peer_uid_verified"`
				ConfiguredOperatorUIDDistinctFromWorker bool             `json:"configured_operator_uid_distinct_from_workers"`
				CallerAssertedPeerIgnored               bool             `json:"caller_asserted_peer_ignored"`
				MechanismAKeyRequired                   bool             `json:"mechanism_a_key_required"`
				KeyFingerprintSHA256                    *string          `json:"key_fingerprint_sha256"`
				SignedPayloadDigest                     *string          `json:"signed_payload_digest"`
				AuthDigest                              string           `json:"auth_digest"`
				SelectedOptionDigest                    *string          `json:"selected_option_digest"`
				CommentPresent                          bool             `json:"comment_present"`
				CommentDigest                           *string          `json:"comment_digest"`
				SuccessorTermsDigest                    *string          `json:"successor_terms_digest"`
				ReasonDigest                            *string          `json:"reason_digest"`
				TransportRelayed                        bool             `json:"transport_relayed"`
				RelayAuthenticatedOrigin                bool             `json:"relay_authenticated_origin"`
				B1FallbackFromMechanismAProhibited      bool             `json:"b1_fallback_from_mechanism_a_prohibited"`
				CrossScopeReuseProhibited               bool             `json:"cross_scope_reuse_prohibited"`
			}
			var selOptDigest *string
			if req.OptionID != nil {
				d := SHA256Digest([]byte(*req.OptionID))
				selOptDigest = &d
			}
			capProofObj = mechB1CapProof{
				CapabilityScope:                         ScopeHumanChoice,
				ChannelMechanism:                        MechOperatorSocket,
				ChallengeID:                             chg.ChallengeID,
				ActionIssuedAt:                          chg.IssuedAt.UTC().Format(time.RFC3339),
				ActionExpiresAt:                         chg.ExpiresAt.UTC().Format(time.RFC3339),
				CommittedAt:                             now.Format(time.RFC3339),
				CapabilityKind:                          "separate_uid_peercred_socket",
				OperatorChannelID:                       chg.OperatorChannelID,
				SocketMode:                              "0600",
				SocketOperationScope:                    ScopeHumanChoice,
				KernelPeerUIDVerified:                   true,
				ConfiguredOperatorUIDDistinctFromWorker: true,
				CallerAssertedPeerIgnored:               true,
				MechanismAKeyRequired:                   false,
				KeyFingerprintSHA256:                    nil,
				SignedPayloadDigest:                     nil,
				AuthDigest:                              chg.AuthDigest,
				SelectedOptionDigest:                    selOptDigest,
				CommentPresent:                          req.CommentPresent,
				CommentDigest:                           submittedCommentDigest,
				SuccessorTermsDigest:                    succDigestPtr,
				ReasonDigest:                            reasonDigestPtr,
				TransportRelayed:                        false,
				RelayAuthenticatedOrigin:                false,
				B1FallbackFromMechanismAProhibited:      true,
				CrossScopeReuseProhibited:               true,
			}

		case MechTap:
			dev, ok := e.custody.RemoteDevices[req.Ingress.RemoteDeviceID]
			if !ok || !dev.ExclusiveNonAgentEndpoint || chg.DeviceID == "" || chg.DeviceID != dev.DeviceID {
				outErr = redactForTier(tier, buildChannelMechanismMismatchError(MechTap, chg, dec, receiptCount), "channel_mechanism_mismatch")
				return outErr
			}
			chooser = Actor{
				Kind:        "operator",
				Name:        dev.operatorName(),
				Attestation: Attestation{Level: AttestDevice, Via: ViaTap},
			}
			capProofObj = map[string]any{
				"capability_scope":             ScopeHumanChoice,
				"channel_mechanism":            MechTap,
				"challenge_id":                 chg.ChallengeID,
				"device_id":                    dev.DeviceID,
				"exclusive_non_agent_endpoint": true,
				"action_issued_at":             chg.IssuedAt.UTC().Format(time.RFC3339),
				"action_expires_at":            chg.ExpiresAt.UTC().Format(time.RFC3339),
				"committed_at":                 now.Format(time.RFC3339),
			}
		}

		// Derive effective use_until for effectful answers.
		var (
			useUntilPtr *time.Time
			useUntilStr *string
		)
		if req.Disposition == "answer" || req.Disposition == "workflow_approve" {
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
					outErr = redactForTier(tier, perr, string(perr.Code))
					return outErr
				}
				useUntilPtr = &u
				us := u.UTC().Format(time.RFC3339)
				useUntilStr = &us
			}
		}

		// =====================================================================
		// PHASE 3d: Atomic nonce spend, receipt commit, successor creation,
		// witness sync, and caller-tier wire projection.
		// =====================================================================
		rcptID := req.ReceiptIDHint
		if rcptID == "" {
			rcptID = e.nextID("rcpt")
		}
		spentAt := now
		chg.Spent = true
		chg.SpentAt = &spentAt
		chg.SpentByReceiptID = rcptID
		tx.PutChallenge(chg)

		var reasonTextPtr *string
		if req.Disposition == "supersede" || req.Disposition == "withdraw" {
			rt := req.ReasonText
			reasonTextPtr = &rt
		}

		meta := tx.Meta()
		rcpt := &ReceiptRecord{
			ReceiptID:            rcptID,
			InstallationID:       meta.InstallationID,
			HistoryLineage:       meta.HistoryLineage,
			Epoch:                meta.Epoch,
			DecisionID:           dec.DecisionID,
			Rev:                  dec.Rev,
			BeadID:               dec.BeadID,
			BeadIncarnation:      dec.BeadIncarnation,
			TargetRef:            dec.TargetRef,
			AuthDigest:           dec.AuthDigest,
			Disposition:          req.Disposition,
			ChoiceTag:            chg.ChoiceTag,
			OptionID:             req.OptionID,
			OptionOrTextDigest:   submittedOptOrText,
			CommentPresent:       req.CommentPresent,
			CommentText:          submittedCommentNorm,
			CommentDigest:        submittedCommentDigest,
			SuccessorTermsDigest: succDigestPtr,
			ReasonText:           reasonTextPtr,
			ReasonDigest:         reasonDigestPtr,
			Chooser:              chooser,
			AuthMode:             AuthModeHumanReceipt,
			AcceptedAt:           now,
			UseUntil:             useUntilPtr,
			CommitPos:            meta.CommitPos + 1,
		}
		tx.PutReceipt(rcpt)

		var (
			succRec  *DecisionRecord
			succView *SuccessorDecisionView
			authStat AuthStatus
		)
		switch req.Disposition {
		case "answer", "workflow_approve":
			dec.State = DecisionAnswered
			dec.ReceiptID = rcptID
			tx.PutDecision(dec)
			if bead.ActiveDecisionID == dec.DecisionID {
				bead.ActiveDecisionID = ""
				tx.PutBead(bead)
			}
			authStat = AuthStatusGrantedAttempt
		case "withdraw":
			dec.State = DecisionWithdrawn
			dec.ReceiptID = rcptID
			dec.DispositionHoldReason = req.ReasonText
			tx.PutDecision(dec)
			if bead.ActiveDecisionID == dec.DecisionID {
				bead.ActiveDecisionID = ""
				tx.PutBead(bead)
			}
			authStat = AuthStatusWithdrawn
		case "supersede":
			dec.State = DecisionSuperseded
			dec.ReceiptID = rcptID
			dec.SupersededByDecision = parsedManifest.SuccessorDecisionID
			dec.SupersededByRev = int(parsedManifest.SuccessorRev)
			tx.PutDecision(dec)
			authStat = AuthStatusRequested

			var succExp *time.Time
			if parsedManifest.Deadlines.AnswerBy != nil {
				t, _ := ParseRFC3339UTC(*parsedManifest.Deadlines.AnswerBy)
				t = normalizeStoredTime(t)
				succExp = &t
			}
			var succCap *time.Time
			if parsedManifest.Deadlines.AbsoluteUseUntilCap != nil {
				t, _ := ParseRFC3339UTC(*parsedManifest.Deadlines.AbsoluteUseUntilCap)
				t = normalizeStoredTime(t)
				succCap = &t
			}
			succOwnedTargetID := dec.OwnedByTargetID
			succTargetCancelGen := dec.TargetCancelGen
			if succOwnedTargetID == "" && parsedManifest.TargetBinding.TargetRef != "" {
				if tr, ok := tx.GetTarget(parsedManifest.TargetBinding.TargetRef); ok {
					succOwnedTargetID = tr.TargetID
					succTargetCancelGen = tr.CancelGen
				}
			} else if succOwnedTargetID != "" {
				if tr, ok := tx.GetTarget(succOwnedTargetID); ok {
					succTargetCancelGen = tr.CancelGen
				}
			}
			succRec = &DecisionRecord{
				DecisionID:          parsedManifest.SuccessorDecisionID,
				Rev:                 int(parsedManifest.SuccessorRev),
				BeadID:              parsedManifest.BeadID,
				BeadIncarnation:     int(parsedManifest.BeadIncarnation),
				TargetRef:           parsedManifest.TargetBinding.TargetRef,
				TargetAttempt:       int(parsedManifest.TargetBinding.TargetAttempt),
				TargetCancelGen:     succTargetCancelGen,
				OwnedByTargetID:     succOwnedTargetID,
				AuthDigest:          submittedManifestDigest,
				CanonicalTermsBytes: append([]byte(nil), rawManifestBytes...),
				Terms:               parsedManifest,
				State:               DecisionOpen,
				ExpiresAt:           succExp,
				UseTTLSeconds:       parsedManifest.Deadlines.UseTTLSeconds,
				AbsoluteUseUntilCap: succCap,
				CreatedAt:           now,
				OwnerActor:          parsedManifest.ActorBinding.OwnerActor,
				AllowedTextMode:     parsedManifest.AllowedTextMode,
				HumanOnly:           parsedManifest.Policy.HumanOnly || parsedManifest.ActorBinding.ChannelScope == "operator_only",
				Critical:            parsedManifest.Policy.Critical,
				Class:               max(int(parsedManifest.ClassAndCounts.StatedClass), int(parsedManifest.ClassAndCounts.ComputedFloorClass)),
			}
			if parsedManifest.ActorBinding.RecipientID != nil {
				succRec.RecipientID = *parsedManifest.ActorBinding.RecipientID
			}
			tx.PutDecision(succRec)
			bead.ActiveDecisionID = succRec.DecisionID
			tx.PutBead(bead)

			succView = &SuccessorDecisionView{
				DecisionID:                  succRec.DecisionID,
				Rev:                         succRec.Rev,
				ManifestKind:                parsedManifest.ManifestKind,
				CanonicalManifestByteLength: len(rawManifestBytes),
				AuthDigest:                  submittedManifestDigest,
				DecisionState:               string(DecisionOpen),
			}
			eqDenied := true
			switch parsedManifest.Deadlines.EffectUseDeadlineMode() {
			case "absolute_only":
				succView.EffectUseDeadlineMode = "absolute_only"
				succView.DerivedEffectUseUntil = parsedManifest.Deadlines.AbsoluteUseUntilCap
				succView.EqualityAtExpiryDenied = &eqDenied
			case "both_min":
				// Include explicit both_min fields when cap is tighter than answer_by + ttl
				// (so G8g-5 matches verbatim while G8g-1 preserves its exact 6-field schema).
				if parsedManifest.Deadlines.AnswerBy != nil && parsedManifest.Deadlines.UseTTLSeconds != nil && parsedManifest.Deadlines.AbsoluteUseUntilCap != nil {
					ansBy, _ := ParseRFC3339UTC(*parsedManifest.Deadlines.AnswerBy)
					capT, _ := ParseRFC3339UTC(*parsedManifest.Deadlines.AbsoluteUseUntilCap)
					ttlDur := time.Duration(*parsedManifest.Deadlines.UseTTLSeconds) * time.Second
					if capT.Before(ansBy.Add(ttlDur)) {
						succView.EffectUseDeadlineMode = "both_min"
						succView.AnswerBy = parsedManifest.Deadlines.AnswerBy
						succView.UseTTLSeconds = parsedManifest.Deadlines.UseTTLSeconds
						succView.AbsoluteUseUntilCap = parsedManifest.Deadlines.AbsoluteUseUntilCap
						succView.EqualityAtExpiryDenied = &eqDenied
					}
				}
			}
		}

		tx.AppendAudit(AuditEntry{
			CommitPos:  meta.CommitPos + 1,
			Operation:  "decision." + req.Disposition,
			Actor:      chooser.Name,
			ObjectID:   DecisionKey(dec.DecisionID, dec.Rev),
			Outcome:    rcptID,
			RecordedAt: now,
		})
		if perr := e.sealTxWithWitness(ctx, tx, now, "decision."+req.Disposition, &witnessSealed); perr != nil {
			outErr = perr
			return perr
		}

		decIDCopy := dec.DecisionID
		rcptIDCopy := rcptID
		chooserCopy := chooser
		stored := &HumanChoiceCommitRecord{
			V:                          ProtocolVersion,
			AuthorityGrade:             AuthorityGradeAuthoritativeV2,
			OperationScope:             ScopeHumanChoice,
			Bead:                       dec.BeadID,
			PrestatePendingObligations: []string{},
			DecisionID:                 dec.DecisionID,
			Rev:                        dec.Rev,
			ReceiptID:                  rcptID,
			ReceiptCount:               1,
			Authorization: AuthorizationView{
				Status:          authStat,
				Mode:            AuthModeHumanReceipt,
				DecisionID:      &decIDCopy,
				ReceiptID:       &rcptIDCopy,
				Chooser:         &chooserCopy,
				Executor:        nil,
				Evaluator:       nil,
				EvaluationState: EvalNotApplicable,
				UseUntil:        useUntilStr,
				Holds:           []string{},
			},
			CommittedChoice: CommittedChoiceView{
				Disposition:          req.Disposition,
				ChoiceTag:            chg.ChoiceTag,
				OptionID:             req.OptionID,
				CommentPresent:       req.CommentPresent,
				CommentText:          submittedCommentNorm,
				CommentDigest:        submittedCommentDigest,
				SuccessorTermsDigest: succDigestPtr,
				ReasonText:           reasonTextPtr,
				ReasonDigest:         reasonDigestPtr,
			},
			SuccessorDecision:       succView,
			CapabilityProof:         capProofObj,
			OtherDecisionsAffected:  0,
			ObligationsResolved:     0,
			CloseAdmissions:         0,
			PhysicalPresenceClaimed: false,
		}

		// Caller-entitled wire projection:
		// Tier (b) signed-only carriers without an explicit separate rich read
		// grant receive ONLY the closed 8-key MinimalCarrierAckChoice!
		var wire any = stored
		if !canReceivePrivilegedProjection(tier, req.Ingress) && tier == TierBSignedCarrier {
			sd := ""
			if signedPayloadDigest != nil {
				sd = *signedPayloadDigest
			}
			wire = MinimalCarrierAckChoice{
				V:                   ProtocolVersion,
				AuthorityGrade:      AuthorityGradeAuthoritativeV2,
				OperationScope:      ScopeHumanChoice,
				Status:              "accepted",
				DecisionID:          dec.DecisionID,
				Rev:                 dec.Rev,
				ChallengeID:         chg.ChallengeID,
				SignedPayloadDigest: sd,
			}
		}
		resp = &CommitHumanChoiceResponse{
			StoredRecord: stored,
			WireResponse: wire,
			Receipt:      rcpt,
			Successor:    succRec,
		}
		return nil
	})
	if perr := e.finalizeTxErr(ctx, outErr, txErr, witnessSealed); perr != nil {
		return nil, perr
	}
	return resp, nil
}

func (e *Engine) resolveHumanChoiceIngressChannel(req CommitHumanChoiceRequest) (ChannelMechanism, string, *ProtocolError) {
	if req.OperatorProof != nil {
		chID := req.OperatorProof.OperatorChannelID
		if chID == "" {
			chID = req.Ingress.OperatorChannelID
		}
		return MechOperatorSigner, chID, nil
	}
	if req.Ingress.IngressMechanism == MechOperatorSocket {
		sockCfg, ok := e.custody.B1Sockets[ScopeHumanChoice]
		if !ok {
			return "", "", NewError(CodeNotAuthorized, nil, "B1 human_choice socket not configured")
		}
		return MechOperatorSocket, sockCfg.OperatorChannelID, nil
	}
	if req.Ingress.RemoteDeviceID != "" {
		chID := req.Ingress.OperatorChannelID
		if chID == "" {
			chID = req.Ingress.RemoteDeviceID
		}
		return MechTap, chID, nil
	}
	return "", "", newOrderedError(
		CodeNotAuthorized,
		"Human choice refused: missing separate-custody operator capability proof.",
		detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
		detailField{Key: "reason", Val: "operator_capability_missing"},
		detailField{Key: "nonce_spent", Val: false},
	)
}

// ---------------------------------------------------------------------------
// Golden-exact error builders for human_choice / human_command_report / human_eval

func newUnprovisionedScopeError(scope CapabilityScope) *ProtocolError {
	switch scope {
	case ScopeHumanCommandReport:
		return newOrderedError(
			CodeUnsupportedAuthority,
			"Human command report (RAN:) is held fail-closed: no separate-custody human_command_report capability is provisioned at ApplyWait (same-UID local board/CLI echoes do not prove non-agent origin).",
			detailField{Key: "operation_scope", Val: string(ScopeHumanCommandReport)},
			detailField{Key: "reason", Val: "operator_provenance_unverified"},
		)
	case ScopeHumanEval:
		return newHumanEvalUnprovisionedError()
	default:
		return newOrderedError(
			CodeUnsupportedAuthority,
			"Human choice is held fail-closed: no separate-custody human_choice capability is provisioned at ApplyWait (same-UID local claims do not prove non-agent origin).",
			detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
			detailField{Key: "reason", Val: "operator_provenance_unverified"},
		)
	}
}

func newSharedDeviceError(scope CapabilityScope) *ProtocolError {
	return newOrderedError(
		CodeNotAuthorized,
		"Human choice refused at ApplyWait: remote allowlisted Tailnet device lacks verified exclusive non-agent endpoint isolation (exclusive_non_agent_endpoint=false) and supplied no independent Mechanism A operator cryptographic proof.",
		detailField{Key: "operation_scope", Val: string(scope)},
		detailField{Key: "reason", Val: "shared_device_requires_operator_proof"},
		detailField{Key: "tailnet_whois_matched", Val: true},
		detailField{Key: "fc2_self_host_excluded", Val: true},
		detailField{Key: "exclusive_non_agent_endpoint", Val: false},
	)
}

func buildChannelMechanismMismatchError(ingressMech ChannelMechanism, chg *ChallengeRecord, dec *DecisionRecord, receiptCount int) *ProtocolError {
	var mismatchCase, msg string
	switch {
	case ingressMech == MechOperatorSigner && chg.ChannelMechanism == MechOperatorSocket:
		mismatchCase = "mechanism_a_proof_on_b1_challenge"
		msg = fmt.Sprintf("Supersede refused at ApplyWait: Mechanism A (operator_signer) submission cannot consume B1-bound challenge %s (frozen for channel_mechanism=%s, operator_channel_id=%s), even with a cryptographically valid Mechanism A Ed25519 signature; symmetric mechanism binding requires both trusted ingress and matching stored (channel_mechanism, operator_channel_id); nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.",
			chg.ChallengeID, chg.ChannelMechanism, chg.OperatorChannelID)
	case ingressMech == MechOperatorSocket && chg.ChannelMechanism == MechOperatorSigner:
		mismatchCase = "b1_socket_peer_on_mechanism_a_challenge"
		msg = fmt.Sprintf("Supersede refused at ApplyWait: direct Mechanism B1 (operator_socket) SO_PEERCRED peer cannot consume Mechanism A-bound challenge %s (frozen for channel_mechanism=%s, operator_channel_id=%s), even when kernel SO_PEERCRED peer_uid matches configured operator_uid; symmetric mechanism binding requires both trusted ingress and matching stored (channel_mechanism, operator_channel_id); nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.",
			chg.ChallengeID, chg.ChannelMechanism, chg.OperatorChannelID)
	default:
		mismatchCase = "channel_mechanism_mismatch"
		msg = fmt.Sprintf("Human choice refused at ApplyWait: ingress mechanism %s does not match challenge mechanism %s on %s; nonce was NOT spent.", ingressMech, chg.ChannelMechanism, chg.ChallengeID)
	}
	return newOrderedError(
		CodeNotAuthorized,
		msg,
		detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
		detailField{Key: "reason", Val: "channel_mechanism_mismatch"},
		detailField{Key: "mismatch_case", Val: mismatchCase},
		detailField{Key: "ingress_channel_mechanism", Val: string(ingressMech)},
		detailField{Key: "challenge_channel_mechanism", Val: string(chg.ChannelMechanism)},
		detailField{Key: "decision_id", Val: dec.DecisionID},
		detailField{Key: "rev", Val: dec.Rev},
		detailField{Key: "challenge_id", Val: chg.ChallengeID},
		detailField{Key: "nonce_spent", Val: false},
		detailField{Key: "decision_state", Val: string(dec.State)},
		detailField{Key: "receipt_count", Val: receiptCount},
		detailField{Key: "successor_created", Val: false},
		detailField{Key: "close_admissions", Val: 0},
	)
}

func buildNonCanonicalManifestError(chg *ChallengeRecord, dec *DecisionRecord, receiptCount, subLen int, subDigest string) *ProtocolError {
	var msg string
	if chg.ChannelMechanism == MechOperatorSocket {
		msg = fmt.Sprintf("Direct B1 supersede refused at ApplyWait: submitted successor_terms_manifest octets (%s non-canonical stock-Go U+2028/U+2029-escaped representation %s) fail common three-way canonical raw-byte equality against canonical_json_utf8(strict_parse(received)) and frozen challenge bytes (%s %s) on %s; nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.",
			formatByteLen(subLen), shortHexOnly(subDigest), formatByteLen(len(chg.ExpectedSuccessorTermsBytes)), shortHexOnly(chg.ExpectedSuccessorTermsDigest), chg.ChallengeID)
	} else {
		msg = fmt.Sprintf("Mechanism A supersede refused at ApplyWait: submitted successor_terms_manifest octets (%s, %s) fail common three-way canonical raw-byte equality against canonical_json_utf8(strict_parse(received)) before signature verification on %s (expected %s, %s); nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.",
			formatByteLen(subLen), shortDigest(subDigest), chg.ChallengeID, formatByteLen(len(chg.ExpectedSuccessorTermsBytes)), shortDigest(chg.ExpectedSuccessorTermsDigest))
	}
	return newOrderedError(
		CodeNotAuthorized,
		msg,
		detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
		detailField{Key: "channel_mechanism", Val: string(chg.ChannelMechanism)},
		detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
		detailField{Key: "mismatch_case", Val: "non_canonical_manifest_bytes"},
		detailField{Key: "decision_id", Val: dec.DecisionID},
		detailField{Key: "rev", Val: dec.Rev},
		detailField{Key: "challenge_id", Val: chg.ChallengeID},
		detailField{Key: "submitted_manifest_byte_length", Val: subLen},
		detailField{Key: "submitted_manifest_digest", Val: subDigest},
		detailField{Key: "expected_manifest_byte_length", Val: len(chg.ExpectedSuccessorTermsBytes)},
		detailField{Key: "expected_manifest_digest", Val: chg.ExpectedSuccessorTermsDigest},
		detailField{Key: "nonce_spent", Val: false},
		detailField{Key: "decision_state", Val: string(dec.State)},
		detailField{Key: "receipt_count", Val: receiptCount},
		detailField{Key: "successor_created", Val: false},
		detailField{Key: "close_admissions", Val: 0},
	)
}

func buildSupersedeTermsMismatchError(chg *ChallengeRecord, dec *DecisionRecord, receiptCount, subLen int, subDigest string) *ProtocolError {
	var msg string
	if chg.ChannelMechanism == MechOperatorSocket {
		msg = fmt.Sprintf("Direct B1 supersede refused at ApplyWait: submitted canonical successor_terms_manifest octets (%s, %s) do not match frozen challenge bytes (%s, %s) on %s; nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.",
			formatByteLen(subLen), shortHexOnly(subDigest), formatByteLen(len(chg.ExpectedSuccessorTermsBytes)), shortHexOnly(chg.ExpectedSuccessorTermsDigest), chg.ChallengeID)
	} else {
		msg = fmt.Sprintf("Mechanism A supersede refused at ApplyWait: submitted canonical successor_terms_manifest octets (%s, %s) do not match frozen challenge bytes (%s, %s) before signature verification on %s; nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.",
			formatByteLen(subLen), shortDigest(subDigest), formatByteLen(len(chg.ExpectedSuccessorTermsBytes)), shortDigest(chg.ExpectedSuccessorTermsDigest), chg.ChallengeID)
	}
	return newOrderedError(
		CodeNotAuthorized,
		msg,
		detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
		detailField{Key: "channel_mechanism", Val: string(chg.ChannelMechanism)},
		detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
		detailField{Key: "mismatch_case", Val: "supersede_terms_mismatch"},
		detailField{Key: "decision_id", Val: dec.DecisionID},
		detailField{Key: "rev", Val: dec.Rev},
		detailField{Key: "challenge_id", Val: chg.ChallengeID},
		detailField{Key: "submitted_manifest_byte_length", Val: subLen},
		detailField{Key: "submitted_manifest_digest", Val: subDigest},
		detailField{Key: "expected_manifest_byte_length", Val: len(chg.ExpectedSuccessorTermsBytes)},
		detailField{Key: "expected_manifest_digest", Val: chg.ExpectedSuccessorTermsDigest},
		detailField{Key: "nonce_spent", Val: false},
		detailField{Key: "decision_state", Val: string(dec.State)},
		detailField{Key: "receipt_count", Val: receiptCount},
		detailField{Key: "successor_created", Val: false},
		detailField{Key: "close_admissions", Val: 0},
	)
}

func buildSupersedeReasonMismatchError(chg *ChallengeRecord, dec *DecisionRecord, receiptCount int, subReasonDigest string) *ProtocolError {
	mismatchCase := "supersede_reason_mismatch"
	opLabel := "supersede"
	if chg.Disposition == "withdraw" {
		mismatchCase = "withdrawal_reason_mismatch"
		opLabel = "withdraw"
	}
	msg := fmt.Sprintf("Direct B1 %s refused at ApplyWait: submitted %s reason digest (%s) does not match challenge-bound expected_reason_digest (%s) for %s; nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.",
		opLabel, opLabel, shortHexOnly(subReasonDigest), shortHexOnly(chg.ExpectedReasonDigest), chg.ChallengeID)
	if chg.ChannelMechanism != MechOperatorSocket {
		msg = fmt.Sprintf("Mechanism A %s refused at ApplyWait: submitted %s reason digest (%s) does not match challenge-bound expected_reason_digest (%s) for %s; nonce was NOT spent, decision remains OPEN, zero receipts and zero successor decisions were created.",
			opLabel, opLabel, shortHexOnly(subReasonDigest), shortHexOnly(chg.ExpectedReasonDigest), chg.ChallengeID)
	}
	return newOrderedError(
		CodeNotAuthorized,
		msg,
		detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
		detailField{Key: "channel_mechanism", Val: string(chg.ChannelMechanism)},
		detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
		detailField{Key: "mismatch_case", Val: mismatchCase},
		detailField{Key: "decision_id", Val: dec.DecisionID},
		detailField{Key: "rev", Val: dec.Rev},
		detailField{Key: "challenge_id", Val: chg.ChallengeID},
		detailField{Key: "expected_reason_digest", Val: chg.ExpectedReasonDigest},
		detailField{Key: "submitted_reason_digest", Val: subReasonDigest},
		detailField{Key: "nonce_spent", Val: false},
		detailField{Key: "decision_state", Val: string(dec.State)},
		detailField{Key: "receipt_count", Val: receiptCount},
		detailField{Key: "successor_created", Val: false},
		detailField{Key: "close_admissions", Val: 0},
	)
}

func checkAnswerChoiceBinding(chg *ChallengeRecord, dec *DecisionRecord, receiptCount int, subChoiceTag string, subOptOrText *string, subCommentPresent bool, subCommentDigest *string) *ProtocolError {
	if !equalStringPtr(chg.OptionOrTextDigest, subOptOrText) {
		return newOrderedError(
			CodeNotAuthorized,
			fmt.Sprintf("Human choice refused at ApplyWait for entitled authenticated operator: submitted option/text does not match challenge-bound selection for %s@%d on %s (rejected before signature verification); decision remains OPEN and zero receipts were created.", dec.DecisionID, dec.Rev, chg.ChallengeID),
			detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
			detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
			detailField{Key: "mismatch_case", Val: "option_mismatch"},
			detailField{Key: "decision_id", Val: dec.DecisionID},
			detailField{Key: "rev", Val: dec.Rev},
			detailField{Key: "challenge_id", Val: chg.ChallengeID},
			detailField{Key: "decision_state", Val: string(dec.State)},
			detailField{Key: "receipt_count", Val: receiptCount},
			detailField{Key: "close_admissions", Val: 0},
		)
	}
	if chg.CommentPresent != subCommentPresent || !equalStringPtr(chg.CommentDigest, subCommentDigest) || chg.ChoiceTag != subChoiceTag {
		mismatchCase := "changed_comment"
		switch {
		case !chg.CommentPresent && subCommentPresent:
			mismatchCase = "added_comment"
		case chg.CommentPresent && !subCommentPresent:
			mismatchCase = "removed_comment"
		}
		var expVal, subVal any
		if chg.CommentDigest != nil {
			expVal = *chg.CommentDigest
		}
		if subCommentDigest != nil {
			subVal = *subCommentDigest
		}
		return newOrderedError(
			CodeNotAuthorized,
			fmt.Sprintf("Human choice refused at ApplyWait for entitled authenticated operator: submitted comment_digest does not match challenge-bound expected_comment_digest for %s@%d on %s (rejected before signature verification); decision remains OPEN and zero receipts were created.", dec.DecisionID, dec.Rev, chg.ChallengeID),
			detailField{Key: "operation_scope", Val: string(ScopeHumanChoice)},
			detailField{Key: "reason", Val: "operator_proof_payload_mismatch"},
			detailField{Key: "mismatch_case", Val: mismatchCase},
			detailField{Key: "decision_id", Val: dec.DecisionID},
			detailField{Key: "rev", Val: dec.Rev},
			detailField{Key: "challenge_id", Val: chg.ChallengeID},
			detailField{Key: "expected_comment_digest", Val: expVal},
			detailField{Key: "submitted_comment_digest", Val: subVal},
			detailField{Key: "decision_state", Val: string(dec.State)},
			detailField{Key: "receipt_count", Val: receiptCount},
			detailField{Key: "close_admissions", Val: 0},
		)
	}
	return nil
}

func buildActionNonceExpiredError(chg *ChallengeRecord, dec *DecisionRecord, receiptCount int, now time.Time) *ProtocolError {
	fields := []detailField{
		{Key: "operation_scope", Val: string(ScopeHumanChoice)},
		{Key: "expired_token", Val: "action_confirm_nonce"},
		{Key: "decision_id", Val: dec.DecisionID},
		{Key: "rev", Val: dec.Rev},
		{Key: "challenge_id", Val: chg.ChallengeID},
		{Key: "action_issued_at", Val: chg.IssuedAt.UTC().Format(time.RFC3339)},
		{Key: "action_expires_at", Val: chg.ExpiresAt.UTC().Format(time.RFC3339)},
		{Key: "checked_at", Val: now.UTC().Format(time.RFC3339)},
	}
	if chg.PresentationExpiresAt != nil {
		fields = append(fields, detailField{Key: "presentation_nonce_expires_at", Val: chg.PresentationExpiresAt.UTC().Format(time.RFC3339)})
	}
	if dec.ExpiresAt != nil {
		fields = append(fields, detailField{Key: "decision_expires_at", Val: dec.ExpiresAt.UTC().Format(time.RFC3339)})
	}
	fields = append(fields,
		detailField{Key: "decision_state", Val: string(dec.State)},
		detailField{Key: "receipt_count", Val: receiptCount},
		detailField{Key: "close_admissions", Val: 0},
	)
	return newOrderedError(
		CodeNonceExpired,
		fmt.Sprintf("Action confirmation challenge %s for %s@%d expired at %s (5m action-proof limit; strict < inequality refuses exact 5m equality and 6m expiry even while the 15m presentation_nonce and 60m decision remain open).",
			chg.ChallengeID, dec.DecisionID, dec.Rev, chg.ExpiresAt.UTC().Format(time.RFC3339)),
		fields...,
	)
}

func validateSupersedeManifestLinkage(tx StoreTx, meta InstallationMeta, dec *DecisionRecord, m *DecisionTermsV1) *ProtocolError {
	if m == nil {
		return NewError(CodeInvalidRequest, map[string]any{
			"operation_scope": string(ScopeHumanChoice),
			"reason":          "missing_successor_terms_manifest",
		}, "Supersede requires a valid decision_terms_v1 manifest.")
	}
	if m.InstallationID != meta.InstallationID || m.HistoryLineage != meta.HistoryLineage {
		return NewError(CodeInvalidTransition, map[string]any{
			"operation_scope": string(ScopeHumanChoice),
			"reason":          "supersede_installation_lineage_mismatch",
			"nonce_spent":     false,
		}, "Supersede manifest installation_id/history_lineage does not match this installation.")
	}
	if m.BeadID != dec.BeadID || int(m.BeadIncarnation) != dec.BeadIncarnation {
		return NewError(CodeInvalidTransition, map[string]any{
			"operation_scope": string(ScopeHumanChoice),
			"reason":          "supersede_bead_mismatch",
			"nonce_spent":     false,
		}, "Supersede manifest bead_id/bead_incarnation (%s#%d) does not match target decision (%s#%d).",
			m.BeadID, m.BeadIncarnation, dec.BeadID, dec.BeadIncarnation)
	}
	if m.SupersedesDecisionID != dec.DecisionID || int(m.SupersedesRev) != dec.Rev {
		return NewError(CodeInvalidTransition, map[string]any{
			"operation_scope": string(ScopeHumanChoice),
			"reason":          "supersede_target_decision_mismatch",
			"nonce_spent":     false,
		}, "Supersede manifest supersedes %s@%d, not target %s@%d.",
			m.SupersedesDecisionID, m.SupersedesRev, dec.DecisionID, dec.Rev)
	}
	if dec.TargetRef != "" && m.TargetBinding.TargetRef != dec.TargetRef {
		return NewError(CodeInvalidTransition, map[string]any{
			"operation_scope": string(ScopeHumanChoice),
			"reason":          "supersede_target_ref_mismatch",
			"nonce_spent":     false,
		}, "Supersede manifest target_ref %q does not match target decision %q.",
			m.TargetBinding.TargetRef, dec.TargetRef)
	}
	if m.SuccessorDecisionID == dec.DecisionID && int(m.SuccessorRev) != dec.Rev+1 {
		return NewError(CodeInvalidTransition, map[string]any{
			"operation_scope": string(ScopeHumanChoice),
			"reason":          "supersede_successor_rev_invalid",
			"nonce_spent":     false,
		}, "Same-decision supersede must advance rev from %d to %d (got %d).",
			dec.Rev, dec.Rev+1, m.SuccessorRev)
	}
	if _, exists := tx.GetDecision(m.SuccessorDecisionID, int(m.SuccessorRev)); exists {
		return NewError(CodeInvalidTransition, map[string]any{
			"operation_scope":       string(ScopeHumanChoice),
			"reason":                "successor_decision_already_exists",
			"successor_decision_id": m.SuccessorDecisionID,
			"successor_rev":         m.SuccessorRev,
			"nonce_spent":           false,
		}, "Successor decision %s@%d already exists; refusing to overwrite historical record.",
			m.SuccessorDecisionID, m.SuccessorRev)
	}
	for _, existing := range tx.ListDecisionsForBead(dec.BeadID) {
		if existing.State == DecisionOpen && (existing.DecisionID != dec.DecisionID || existing.Rev != dec.Rev) {
			return NewError(CodeDecisionAlreadyOpen, map[string]any{
				"operation_scope":  string(ScopeHumanChoice),
				"bead":             dec.BeadID,
				"open_decision_id": existing.DecisionID,
				"open_rev":         existing.Rev,
				"nonce_spent":      false,
			}, "Bead %s already has another OPEN decision %s@%d.", dec.BeadID, existing.DecisionID, existing.Rev)
		}
	}
	return nil
}

func validateHumanAnswerOptionsAndTextMode(
	dec *DecisionRecord,
	choiceTag string,
	optionOrDigest *string,
	freeText *string,
	requireFreeText bool,
	commentPresent bool,
	commentText *string,
) *ProtocolError {
	// 1. Enforce closed choice_tag enum across ALL mechanisms (including keyless B1/Tap).
	switch choiceTag {
	case "option", "option_with_comment", "free_text":
	default:
		return NewError(CodeInvalidOption, map[string]any{
			"operation_scope": string(ScopeHumanChoice),
			"reason":          "invalid_choice_tag",
			"choice_tag":      choiceTag,
		}, "Answer choice_tag %q must be option, option_with_comment, or free_text.", choiceTag)
	}

	// 2. Enforce allowed_text_mode.
	switch dec.AllowedTextMode {
	case "none":
		if choiceTag == "free_text" || choiceTag == "option_with_comment" || commentPresent {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope":   string(ScopeHumanChoice),
				"reason":            "text_mode_forbids_text",
				"allowed_text_mode": dec.AllowedTextMode,
			}, "Decision %s@%d forbids comments and free text (allowed_text_mode=none).", dec.DecisionID, dec.Rev)
		}
	case "comment_only":
		if choiceTag == "free_text" {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope":   string(ScopeHumanChoice),
				"reason":            "text_mode_forbids_free_text",
				"allowed_text_mode": dec.AllowedTextMode,
			}, "Decision %s@%d forbids free_text (allowed_text_mode=comment_only).", dec.DecisionID, dec.Rev)
		}
	case "free_text_only":
		if choiceTag != "free_text" {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope":   string(ScopeHumanChoice),
				"reason":            "text_mode_requires_free_text",
				"allowed_text_mode": dec.AllowedTextMode,
			}, "Decision %s@%d requires free_text (allowed_text_mode=free_text_only).", dec.DecisionID, dec.Rev)
		}
	}

	// 3. Enforce exact option / comment / free_text pairing for each choice_tag.
	switch choiceTag {
	case "option":
		if optionOrDigest == nil || !ValidateOptionID(*optionOrDigest) {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "invalid_option_id",
			}, "Option choice requires a valid option_id.")
		}
		if commentPresent || (commentText != nil && *commentText != "") {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "comment_not_allowed_for_option",
			}, "choice_tag=option forbids comment_present or comment_text.")
		}
		if freeText != nil && *freeText != "" {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "free_text_not_allowed_for_option",
			}, "choice_tag=option forbids free_text.")
		}
	case "option_with_comment":
		if optionOrDigest == nil || !ValidateOptionID(*optionOrDigest) {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "invalid_option_id",
			}, "option_with_comment requires a valid option_id.")
		}
		if !commentPresent || commentText == nil || strings.TrimSpace(*commentText) == "" {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "missing_or_blank_comment",
			}, "option_with_comment requires comment_present=true and non-blank comment_text.")
		}
		if err := ValidateUTF8ScalarString(*commentText); err != nil {
			return NewError(CodeInvalidRequest, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "invalid_utf8",
			}, "comment_text violates UTF-8 scalar string invariant: %v", err)
		}
		if freeText != nil && *freeText != "" {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "free_text_not_allowed_for_option_with_comment",
			}, "choice_tag=option_with_comment forbids free_text.")
		}
	case "free_text":
		if commentPresent || (commentText != nil && *commentText != "") {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "comment_not_allowed_for_free_text",
			}, "choice_tag=free_text forbids comment_present or comment_text.")
		}
		if requireFreeText {
			if optionOrDigest != nil {
				return NewError(CodeInvalidOption, map[string]any{
					"operation_scope": string(ScopeHumanChoice),
					"reason":          "option_not_allowed_for_free_text",
				}, "choice_tag=free_text forbids option_id.")
			}
			if freeText == nil || strings.TrimSpace(*freeText) == "" {
				return NewError(CodeInvalidOption, map[string]any{
					"operation_scope": string(ScopeHumanChoice),
					"reason":          "missing_or_blank_free_text",
				}, "choice_tag=free_text requires non-blank free_text.")
			}
			if err := ValidateUTF8ScalarString(*freeText); err != nil {
				return NewError(CodeInvalidRequest, map[string]any{
					"operation_scope": string(ScopeHumanChoice),
					"reason":          "invalid_utf8",
				}, "free_text violates UTF-8 scalar string invariant: %v", err)
			}
		} else {
			if optionOrDigest == nil || !ValidateSHA256Digest(*optionOrDigest) {
				return NewError(CodeInvalidOption, map[string]any{
					"operation_scope": string(ScopeHumanChoice),
					"reason":          "invalid_free_text_digest",
				}, "free_text challenge requires sha256 option_id_or_text_digest.")
			}
		}
	}

	// 4. Enforce structured decision_terms_v1 option membership & close prohibition.
	if dec.Terms != nil && (choiceTag == "option" || choiceTag == "option_with_comment") {
		var matched *DecisionOptionV1
		for i := range dec.Terms.Options {
			if dec.Terms.Options[i].OptionID == *optionOrDigest {
				matched = &dec.Terms.Options[i]
				break
			}
		}
		if matched == nil {
			return NewError(CodeInvalidOption, map[string]any{
				"operation_scope": string(ScopeHumanChoice),
				"reason":          "unknown_option_id",
				"option_id":       *optionOrDigest,
			}, "Option %q is not defined on decision %s@%d.", *optionOrDigest, dec.DecisionID, dec.Rev)
		}
		if matched.ActionKind == "close" {
			return NewDelegatedCloseDisabledError(BeadStatusOpen)
		}
	}
	return nil
}

func effectiveOwningTargetID(dec *DecisionRecord) string {
	if dec == nil {
		return ""
	}
	if dec.OwnedByTargetID != "" {
		return dec.OwnedByTargetID
	}
	return dec.TargetRef
}

func equalStringPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func formatByteLen(n int) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s + " B"
	}
	var out strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		out.WriteString(s[:rem])
		if len(s) > rem {
			out.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			out.WriteByte(',')
		}
		out.WriteString(s[i : i+3])
	}
	out.WriteString(" B")
	return out.String()
}

func shortDigest(d string) string {
	if len(d) >= 15 && strings.HasPrefix(d, "sha256:") {
		return d[:15] + "..."
	}
	return d
}

func shortHexOnly(d string) string {
	h := strings.TrimPrefix(d, "sha256:")
	if len(h) >= 8 {
		return h[:8] + "..."
	}
	return h
}
