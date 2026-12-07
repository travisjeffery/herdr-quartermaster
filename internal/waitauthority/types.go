package waitauthority

import "time"

// Closed wire enums aligned with the unified interface contract.

type AuthorityGrade string

const (
	AuthorityGradeLocalStore      AuthorityGrade = "local_store"
	AuthorityGradeLegacyTapV1     AuthorityGrade = "legacy_tap_v1"
	AuthorityGradeAuthoritativeV2 AuthorityGrade = "authoritative_v2"
)

type RunState string

const (
	RunStateQueued  RunState = "queued"
	RunStateRunning RunState = "running"
	RunStateParked  RunState = "parked"
	RunStateDone    RunState = "done"
	RunStateBlocked RunState = "blocked"
	RunStateNeedsTJ RunState = "needs_tj"
	RunStateUnknown RunState = "unknown"
)

type WaitKind string

const (
	WaitKindInputRequired        WaitKind = "input_required"
	WaitKindApprovalRequired     WaitKind = "approval_required"
	WaitKindHumanCommandRequired WaitKind = "human_command_required"
	WaitKindHeld                 WaitKind = "held"
	WaitKindDependencyWait       WaitKind = "dependency_wait"
	WaitKindUnknown              WaitKind = "unknown"
)

type ObligationState string

const (
	ObligationPending   ObligationState = "pending"
	ObligationResolved  ObligationState = "resolved"
	ObligationAbandoned ObligationState = "abandoned"
)

type AuthStatus string

const (
	AuthStatusNotRequired    AuthStatus = "not_required"
	AuthStatusRequested      AuthStatus = "requested"
	AuthStatusGrantedAttempt AuthStatus = "granted_attempt"
	AuthStatusDenied         AuthStatus = "denied"
	AuthStatusExpired        AuthStatus = "expired"
	AuthStatusWithdrawn      AuthStatus = "withdrawn"
	AuthStatusUnknown        AuthStatus = "unknown"
)

type AuthMode string

const (
	AuthModeNone               AuthMode = "none"
	AuthModeDialAuto           AuthMode = "dial_auto"
	AuthModeLocalClaimed       AuthMode = "local_claimed"
	AuthModeLegacyParkedAnswer AuthMode = "legacy_parked_answer"
	AuthModeHumanReceipt       AuthMode = "human_receipt"
	AuthModeOperatorAttested   AuthMode = "operator_attested"
	AuthModeUnknown            AuthMode = "unknown"
)

type EvaluationState string

const (
	EvalNotApplicable  EvaluationState = "not_applicable"
	EvalPending        EvaluationState = "pending"
	EvalVerifierPassed EvaluationState = "verifier_passed"
	EvalVerifierFailed EvaluationState = "verifier_failed"
	EvalHumanEvaluated EvaluationState = "human_evaluated"
	// EvalExemptProven is schema-retained for compatibility and unreachable in V2-Auth.
	EvalExemptProven EvaluationState = "exempt_proven"
	EvalHeldUnproven EvaluationState = "held_unproven"
)

type AttestationLevel string

const (
	AttestDevice             AttestationLevel = "device"
	AttestClaimed            AttestationLevel = "claimed"
	AttestAgent              AttestationLevel = "agent"
	AttestSystem             AttestationLevel = "system"
	AttestUnknown            AttestationLevel = "unknown"
	AttestOperatorCapability AttestationLevel = "operator_capability"
	AttestLiveReadonly       AttestationLevel = "live_readonly"
)

type AttestationVia string

const (
	ViaTap            AttestationVia = "tap"
	ViaBoard          AttestationVia = "board"
	ViaCLI            AttestationVia = "cli"
	ViaMCP            AttestationVia = "mcp"
	ViaSocket         AttestationVia = "socket"
	ViaPane           AttestationVia = "pane"
	ViaLocalStore     AttestationVia = "local_store"
	ViaApplyWait      AttestationVia = "apply_wait"
	ViaOperatorSigner AttestationVia = "operator_signer"
	ViaOperatorSocket AttestationVia = "operator_socket"
	ViaOperatorDevice AttestationVia = "operator_device"
)

type EffectState string

const (
	EffectNotApplicable EffectState = "not_applicable"
	EffectPlanned       EffectState = "planned"
	EffectQueued        EffectState = "queued"
	EffectAdmitted      EffectState = "admitted"
	EffectSucceeded     EffectState = "succeeded"
	EffectFailed        EffectState = "failed"
	EffectSuppressed    EffectState = "suppressed"
	EffectIndeterminate EffectState = "indeterminate"
	EffectDisabled      EffectState = "disabled"
	EffectUnknown       EffectState = "unknown"
)

type EffectProvenance string

const (
	EffectProvLocalStore      EffectProvenance = "local_store"
	EffectProvAuthoritativeV2 EffectProvenance = "authoritative_v2"
)

type ProofStatus string

const (
	ProofProven   ProofStatus = "proven"
	ProofUnproven ProofStatus = "unproven"
	ProofUnknown  ProofStatus = "unknown"
)

type RemainingWork string

const (
	RemainingNone    RemainingWork = "none"
	RemainingPresent RemainingWork = "present"
	RemainingUnknown RemainingWork = "unknown"
)

// VerifierStatus is strictly closed to "pass" | "fail" | "not_run" (never "stale").
type VerifierStatus string

const (
	VerifierPass   VerifierStatus = "pass"
	VerifierFail   VerifierStatus = "fail"
	VerifierNotRun VerifierStatus = "not_run"
)

type AsOfStore string

const (
	AsOfDelegations   AsOfStore = "delegations"
	AsOfJobs          AsOfStore = "jobs"
	AsOfAuthoritative AsOfStore = "authoritative"
	AsOfMulti         AsOfStore = "multi"
)

type AsOfQuality string

const (
	QualityComplete        AsOfQuality = "complete"
	QualityLocalBestEffort AsOfQuality = "local_best_effort"
	QualityUnproven        AsOfQuality = "unproven"
	QualityCorrupt         AsOfQuality = "corrupt"
	QualityQuarantined     AsOfQuality = "quarantined"
)

type UncertaintyCode string

const (
	UncertaintyHistoryUnproven UncertaintyCode = "history_unproven"
	UncertaintyCorruptRecord   UncertaintyCode = "corrupt_record"
	UncertaintyQuarantined     UncertaintyCode = "quarantined"
)

type BeadKind string

const (
	BeadKindTask                  BeadKind = "task"
	BeadKindInternalReviewHelper  BeadKind = "internal_review_helper"
	BeadKindInternalCouncilHelper BeadKind = "internal_council_helper"
)

type BeadStatus string

const (
	BeadStatusOpen       BeadStatus = "open"
	BeadStatusInProgress BeadStatus = "in_progress"
	BeadStatusBlocked    BeadStatus = "blocked"
	BeadStatusNeedsMe    BeadStatus = "needs_me"
	BeadStatusPaused     BeadStatus = "paused"
	BeadStatusClosed     BeadStatus = "closed"
)

// ActiveBeadStatuses lists all five non-closed bead statuses guarded by ApplyWait.
var ActiveBeadStatuses = []BeadStatus{
	BeadStatusOpen,
	BeadStatusInProgress,
	BeadStatusBlocked,
	BeadStatusNeedsMe,
	BeadStatusPaused,
}

// IsActiveStatus reports whether s is one of the five non-closed active statuses.
func IsActiveStatus(s BeadStatus) bool {
	switch s {
	case BeadStatusOpen, BeadStatusInProgress, BeadStatusBlocked, BeadStatusNeedsMe, BeadStatusPaused:
		return true
	default:
		return false
	}
}

type CapabilityScope string

const (
	ScopeHumanChoice        CapabilityScope = "human_choice"
	ScopeHumanCommandReport CapabilityScope = "human_command_report"
	ScopeHumanEval          CapabilityScope = "human_eval"
)

type ChannelMechanism string

const (
	MechOperatorSigner ChannelMechanism = "operator_signer"
	MechOperatorSocket ChannelMechanism = "operator_socket"
	MechOperatorDevice ChannelMechanism = "operator_device"
	MechTap            ChannelMechanism = "tap"
)

type CallerTier int

const (
	// TierAUnentitled: unauthenticated, wrong SO_PEERCRED peer, wrong socket
	// scope, non-exec worker, unallowlisted/FC-2-failed remote device, or
	// unauthenticated/unentitled relay. Always fails pre-lookup (protected_lookups == 0)
	// with generic sanitized 403 not_authorized.
	TierAUnentitled CallerTier = iota
	// TierBSignedCarrier: authenticated, lookup-entitled signed-only carrier
	// (relay or shared remote device carrying Mechanism A proof) with zero
	// diagnostic rights. Receives minimal closed ack on success (unless holding
	// a separate rich read grant) and generic sanitized 403 on every refusal
	// including replay.
	TierBSignedCarrier
	// TierCEntitledOperator: entitled authenticated operator with diagnostic
	// rights (direct separate-UID B1 socket, entitled local Mechanism A channel,
	// or verified exclusive-custody remote device within scope).
	TierCEntitledOperator
)

type BarrierState string

const (
	BarrierActive      BarrierState = "active"
	BarrierStopped     BarrierState = "stopped"
	BarrierQuarantined BarrierState = "quarantined"
)

type DecisionState string

const (
	DecisionOpen           DecisionState = "open"
	DecisionAnswered       DecisionState = "answered"
	DecisionSuperseded     DecisionState = "superseded"
	DecisionWithdrawn      DecisionState = "withdrawn"
	DecisionExpired        DecisionState = "expired"
	DecisionTargetCanceled DecisionState = "target_canceled"
)

type SubmissionState string

const (
	SubmissionPending  SubmissionState = "pending"
	SubmissionAccepted SubmissionState = "accepted"
	SubmissionCanceled SubmissionState = "canceled"
)

type DeliveryState string

const (
	DeliveryPending    DeliveryState = "pending"
	DeliveryClaimed    DeliveryState = "claimed"
	DeliveryDelivered  DeliveryState = "delivered"
	DeliverySuppressed DeliveryState = "suppressed"
	DeliveryUnknown    DeliveryState = "unknown"
)

type ObjectKind string

const (
	ObjectSubmission           ObjectKind = "submission"
	ObjectDecisionPresentation ObjectKind = "decision_presentation"
	ObjectRun                  ObjectKind = "run"
	ObjectMessageDelivery      ObjectKind = "message_delivery"
	ObjectEffectSlot           ObjectKind = "effect_slot"
)

// Wire actor & attestation types.

type Attestation struct {
	Level AttestationLevel `json:"level"`
	Via   AttestationVia   `json:"via"`
}

type Actor struct {
	Kind        string      `json:"kind"`
	Name        string      `json:"name"`
	Attestation Attestation `json:"attestation"`
}

type AuthorizationView struct {
	Status          AuthStatus      `json:"status"`
	Mode            AuthMode        `json:"mode"`
	DecisionID      *string         `json:"decision_id"`
	ReceiptID       *string         `json:"receipt_id"`
	Chooser         *Actor          `json:"chooser"`
	Executor        *Actor          `json:"executor"`
	Evaluator       *Actor          `json:"evaluator"`
	EvaluationState EvaluationState `json:"evaluation_state"`
	UseUntil        *string         `json:"use_until"`
	Holds           []string        `json:"holds"`
}

type Uncertainty struct {
	Code                         UncertaintyCode `json:"code"`
	AuthoritativeNegativeAllowed bool            `json:"authoritative_negative_allowed"`
	Reason                       string          `json:"reason,omitempty"`
}

type AsOf struct {
	Store         AsOfStore    `json:"store"`
	Position      string       `json:"position"`
	Quality       AsOfQuality  `json:"quality"`
	ObservedAt    string       `json:"observed_at"`
	Authoritative bool         `json:"authoritative"`
	Uncertainty   *Uncertainty `json:"uncertainty"`
}

// Immutable nested Admission envelope (G0a / G0b).

type AdmissionBody struct {
	Status         string  `json:"status"`
	RunID          string  `json:"run_id"`
	RunKind        string  `json:"run_kind"`
	LegacyRef      *string `json:"legacy_ref,omitempty"`
	IdempotencyKey string  `json:"idempotency_key"`
	AcceptedAt     string  `json:"accepted_at"`
	Deduped        bool    `json:"deduped"`
}

type AdmissionEnvelope struct {
	V                   int            `json:"v"`
	Kind                string         `json:"kind"`
	Op                  string         `json:"op"`
	InstallationLineage string         `json:"installation_lineage,omitempty"`
	AuthorityGrade      AuthorityGrade `json:"authority_grade"`
	Admission           AdmissionBody  `json:"admission"`
}

// Minimal Tier (b) signed-only carrier success acknowledgment projections.

// MinimalCarrierAckCommandReport is the closed 8-key Tier (b) success ack for
// relayed human_command_report commits when the carrier lacks a separate rich
// read grant.
type MinimalCarrierAckCommandReport struct {
	V                   int             `json:"v"`
	AuthorityGrade      AuthorityGrade  `json:"authority_grade"`
	OperationScope      CapabilityScope `json:"operation_scope"`
	Status              string          `json:"status"`
	ObligationID        string          `json:"obligation_id"`
	ObligationVersion   int             `json:"obligation_version"`
	ChallengeID         string          `json:"challenge_id"`
	SignedPayloadDigest string          `json:"signed_payload_digest"`
}

// MinimalCarrierAckChoice is the closed 8-key Tier (b) success ack for relayed
// human_choice commits (answer, supersede, withdraw) when the carrier lacks a
// separate rich read grant.
type MinimalCarrierAckChoice struct {
	V                   int             `json:"v"`
	AuthorityGrade      AuthorityGrade  `json:"authority_grade"`
	OperationScope      CapabilityScope `json:"operation_scope"`
	Status              string          `json:"status"`
	DecisionID          string          `json:"decision_id"`
	Rev                 int             `json:"rev"`
	ChallengeID         string          `json:"challenge_id"`
	SignedPayloadDigest string          `json:"signed_payload_digest"`
}

// MinimalCarrierAckEval is the closed 9-key Tier (b) success ack for relayed
// human_eval commits when the carrier lacks a separate rich read grant.
type MinimalCarrierAckEval struct {
	V                   int             `json:"v"`
	AuthorityGrade      AuthorityGrade  `json:"authority_grade"`
	OperationScope      CapabilityScope `json:"operation_scope"`
	Status              string          `json:"status"`
	BeadID              string          `json:"bead_id"`
	BeadIncarnation     int             `json:"bead_incarnation"`
	CriteriaRev         int             `json:"criteria_rev"`
	EvalChallengeID     string          `json:"eval_challenge_id"`
	SignedPayloadDigest string          `json:"signed_payload_digest"`
}

// Aggregate state records persisted atomically inside the storage owner.

type InstallationMeta struct {
	InstallationID            string          `json:"installation_id"`
	HistoryLineage            string          `json:"history_lineage"`
	Epoch                     uint64          `json:"epoch"`
	Mode                      AuthorityGrade  `json:"mode"`
	MinVersion                int             `json:"min_version"`
	FenceTerm                 uint64          `json:"fence_term"`
	CommitPos                 uint64          `json:"commit_pos"`
	Barrier                   BarrierState    `json:"barrier"`
	UncertaintyCode           UncertaintyCode `json:"uncertainty_code,omitempty"`
	UncertaintyReason         string          `json:"uncertainty_reason,omitempty"`
	ContinuityProved          bool            `json:"continuity_proved"`
	WitnessFenceTermFloor     uint64          `json:"witness_fence_term_floor,omitempty"`
	WitnessTimeHighWaterFloor time.Time       `json:"witness_time_high_water_floor,omitempty"`
	LastTimeHighWater         time.Time       `json:"last_time_high_water"`
}

type CriterionSpec struct {
	CriterionID     string `json:"criterion_id"`
	CriterionText   string `json:"criterion_text"`
	CriterionDigest string `json:"criterion_digest"`
}

type EvaluatedCriterion struct {
	CriterionID                string `json:"criterion_id"`
	CriterionText              string `json:"criterion_text,omitempty"`
	CriterionDigest            string `json:"criterion_digest"`
	Pass                       bool   `json:"pass"`
	Status                     string `json:"status"`
	BlockedBy                  string `json:"blocked_by,omitempty"`
	Evidence                   string `json:"evidence,omitempty"`
	EvidenceRef                string `json:"evidence_ref,omitempty"`
	EvidenceDigest             string `json:"evidence_digest"`
	BoundCriteriaRev           int    `json:"bound_criteria_rev"`
	BoundEvidenceBundleDigest  string `json:"bound_evidence_bundle_digest"`
	BoundVerifierContextDigest string `json:"bound_verifier_context_digest"`
}

type VerifierFailureRecord struct {
	VerdictID                     string    `json:"verdict_id"`
	Backend                       string    `json:"backend"`
	Round                         int       `json:"round"`
	EvaluatedEvidenceBundleDigest string    `json:"evaluated_evidence_bundle_digest"`
	VerifierContextDigest         string    `json:"verifier_context_digest"`
	FailingCriterionIDs           []string  `json:"failing_criterion_ids"`
	EvaluatedAt                   time.Time `json:"evaluated_at"`
}

type VerifierVerdict struct {
	VerdictID                       string               `json:"verdict_id"`
	Backend                         string               `json:"backend"`
	Mode                            string               `json:"mode"`
	Derived                         bool                 `json:"derived"`
	Round                           int                  `json:"round"`
	MaxRounds                       int                  `json:"max_rounds"`
	RepairOfVerdictID               *string              `json:"repair_of_verdict_id,omitempty"`
	PriorFailedEvidenceBundleDigest *string              `json:"prior_failed_evidence_bundle_digest,omitempty"`
	Outcome                         VerifierStatus       `json:"outcome"`
	BeadIncarnation                 int                  `json:"bead_incarnation"`
	CriteriaRev                     int                  `json:"criteria_rev"`
	CriteriaDigest                  string               `json:"criteria_digest"`
	RequestedCriterionIDs           []string             `json:"requested_criterion_ids"`
	EvaluatedCriteria               []EvaluatedCriterion `json:"evaluated_criteria"`
	EvaluatedDeliverableDigest      string               `json:"evaluated_deliverable_digest"`
	EvaluatedEvidenceBundleDigest   string               `json:"evaluated_evidence_bundle_digest"`
	VerifierContextDigest           string               `json:"verifier_context_digest"`
	EvaluatedAt                     time.Time            `json:"evaluated_at"`
	FreshnessUntil                  time.Time            `json:"freshness_until"`
	UnusableReason                  *string              `json:"unusable_reason"`
}

type HumanEvaluationRecord struct {
	AttestationID                   string   `json:"attestation_id"`
	EvalChallengeID                 string   `json:"eval_challenge_id"`
	EvalIssuedAt                    string   `json:"eval_issued_at"`
	EvalExpiresAt                   string   `json:"eval_expires_at"`
	Channel                         string   `json:"channel"`
	CapabilityKind                  string   `json:"capability_kind"`
	KeyFingerprintSHA256            *string  `json:"key_fingerprint_sha256,omitempty"`
	PeerUID                         *uint32  `json:"peer_uid,omitempty"`
	DeviceID                        *string  `json:"device_id,omitempty"`
	SignedPayloadDigest             *string  `json:"signed_payload_digest,omitempty"`
	PriorFailuresAcknowledged       []string `json:"prior_failures_acknowledged"`
	PriorFailuresAcknowledgedDigest string   `json:"prior_failures_acknowledged_digest"`
	EvaluatedDeliverableDigest      string   `json:"evaluated_deliverable_digest"`
	EvaluatedEvidenceBundleDigest   string   `json:"evaluated_evidence_bundle_digest"`
}

type CloseProofRecord struct {
	OwnCompletedPR           ProofStatus            `json:"own_completed_pr"`
	MergedAtBoundHead        ProofStatus            `json:"merged_at_bound_head"`
	RemainingWork            RemainingWork          `json:"remaining_work"`
	CleanHoldsAndObligations ProofStatus            `json:"clean_holds_and_obligations"`
	Verifier                 VerifierStatus         `json:"verifier"`
	MissingProof             []string               `json:"missing_proof"`
	BeadIncarnation          int                    `json:"bead_incarnation"`
	CriteriaRev              int                    `json:"criteria_rev"`
	CriteriaDigest           string                 `json:"criteria_digest"`
	VerifierDetail           any                    `json:"verifier_detail"`
	HumanEvaluation          *HumanEvaluationRecord `json:"human_evaluation"`
	CheckedAt                string                 `json:"checked_at"`
}

type HoldRecord struct {
	Kind      string    `json:"kind"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
}

type BeadRecord struct {
	BeadID               string                  `json:"bead_id"`
	Kind                 BeadKind                `json:"kind"`
	Incarnation          int                     `json:"incarnation"`
	Status               BeadStatus              `json:"status"`
	WaitGen              uint64                  `json:"wait_gen"`
	WriteStamp           string                  `json:"write_stamp"`
	Assignee             string                  `json:"assignee"`
	RecipientIncarnation int                     `json:"recipient_incarnation"`
	CriteriaRev          int                     `json:"criteria_rev"`
	CriteriaDigest       string                  `json:"criteria_digest"`
	RequestedCriteria    []CriterionSpec         `json:"requested_criteria"`
	DeliverableDigest    string                  `json:"deliverable_digest"`
	EvidenceBundleDigest string                  `json:"evidence_bundle_digest"`
	VerifierContextHash  string                  `json:"verifier_context_digest"`
	NotedPRs             []string                `json:"noted_prs,omitempty"`
	Holds                []HoldRecord            `json:"holds"`
	ActiveDecisionID     string                  `json:"active_decision_id,omitempty"`
	ConsecutiveFails     int                     `json:"consecutive_fails"`
	MaxVerifierRounds    int                     `json:"max_verifier_rounds"`
	VerifierFailures     []VerifierFailureRecord `json:"verifier_failures"`
	LatestVerifierPass   *VerifierVerdict        `json:"latest_verifier_pass,omitempty"`
	LastCloseEvalState   EvaluationState         `json:"last_close_eval_state,omitempty"`
	CloseProof           *CloseProofRecord       `json:"close_proof,omitempty"`
	CloseAdmissions      int                     `json:"close_admissions"`
	ExemptAdmissions     int                     `json:"exempt_admissions"`
	ClosedAt             *time.Time              `json:"closed_at,omitempty"`
	CloseReason          string                  `json:"close_reason,omitempty"`
}

type SubmissionRecord struct {
	SubmissionID    string          `json:"submission_id"`
	BeadID          string          `json:"bead_id"`
	DecisionID      string          `json:"decision_id,omitempty"`
	DecisionRev     int             `json:"decision_rev,omitempty"`
	TargetID        string          `json:"target_id,omitempty"`
	PrincipalID     string          `json:"principal_id"`
	IdempotencyHash string          `json:"idempotency_hash"`
	State           SubmissionState `json:"state"`
	ReceiptID       string          `json:"receipt_id,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

type DecisionRecord struct {
	DecisionID            string           `json:"decision_id"`
	Rev                   int              `json:"rev"`
	BeadID                string           `json:"bead_id"`
	BeadIncarnation       int              `json:"bead_incarnation"`
	TargetRef             string           `json:"target_ref"`
	TargetAttempt         int              `json:"target_attempt"`
	TargetCancelGen       uint64           `json:"target_cancel_gen"`
	AuthDigest            string           `json:"auth_digest"`
	CanonicalTermsBytes   []byte           `json:"canonical_terms_bytes,omitempty"`
	Terms                 *DecisionTermsV1 `json:"terms,omitempty"`
	State                 DecisionState    `json:"state"`
	ExpiresAt             *time.Time       `json:"expires_at,omitempty"`
	UseTTLSeconds         *int64           `json:"use_ttl_seconds,omitempty"`
	AbsoluteUseUntilCap   *time.Time       `json:"absolute_use_until_cap,omitempty"`
	CreatedAt             time.Time        `json:"created_at"`
	OwnerActor            string           `json:"owner_actor"`
	RecipientID           string           `json:"recipient_id,omitempty"`
	AllowedTextMode       string           `json:"allowed_text_mode"`
	HumanOnly             bool             `json:"human_only"`
	Critical              bool             `json:"critical"`
	Class                 int              `json:"class"`
	ReceiptID             string           `json:"receipt_id,omitempty"`
	SupersededByDecision  string           `json:"superseded_by_decision,omitempty"`
	SupersededByRev       int              `json:"superseded_by_rev,omitempty"`
	DispositionHoldReason string           `json:"disposition_hold_reason,omitempty"`
	OwnedByTargetID       string           `json:"owned_by_target_id,omitempty"`
}

type TargetRecord struct {
	TargetID             string     `json:"target_id"`
	RunID                string     `json:"run_id"`
	RunKind              string     `json:"run_kind"`
	Verb                 string     `json:"verb,omitempty"`
	BeadID               string     `json:"bead_id"`
	BeadIncarnation      int        `json:"bead_incarnation"`
	Attempt              int        `json:"attempt"`
	CancelGen            uint64     `json:"cancel_gen"`
	State                RunState   `json:"state"`
	Terminal             bool       `json:"terminal"`
	Canceled             bool       `json:"canceled"`
	ParentRunID          string     `json:"parent_run_id,omitempty"`
	RootRunID            string     `json:"root_run_id,omitempty"`
	Depth                int        `json:"depth"`
	Slot                 string     `json:"slot,omitempty"`
	TriggerDecisionID    string     `json:"trigger_decision_id,omitempty"`
	TriggerReceiptID     string     `json:"trigger_receipt_id,omitempty"`
	TriggerSlotID        string     `json:"trigger_slot_id,omitempty"`
	HeadSHA              string     `json:"head_sha,omitempty"`
	HeadDrifted          bool       `json:"head_drifted,omitempty"`
	EffectManifestDigest string     `json:"effect_manifest_digest,omitempty"`
	CheckedPreviewDigest string     `json:"checked_preview_digest,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
	FinishedAt           *time.Time `json:"finished_at,omitempty"`
}

type ReceiptRecord struct {
	ReceiptID            string     `json:"receipt_id"`
	InstallationID       string     `json:"installation_id"`
	HistoryLineage       string     `json:"history_lineage"`
	Epoch                uint64     `json:"epoch"`
	DecisionID           string     `json:"decision_id"`
	Rev                  int        `json:"rev"`
	BeadID               string     `json:"bead_id"`
	BeadIncarnation      int        `json:"bead_incarnation"`
	TargetRef            string     `json:"target_ref"`
	AuthDigest           string     `json:"auth_digest"`
	Disposition          string     `json:"disposition"`
	ChoiceTag            string     `json:"choice_tag"`
	OptionID             *string    `json:"option_id"`
	OptionOrTextDigest   *string    `json:"option_id_or_text_digest"`
	CommentPresent       bool       `json:"comment_present"`
	CommentText          *string    `json:"comment_text"`
	CommentDigest        *string    `json:"comment_digest"`
	SuccessorTermsDigest *string    `json:"successor_terms_digest"`
	ReasonText           *string    `json:"reason_text,omitempty"`
	ReasonDigest         *string    `json:"reason_digest"`
	Chooser              Actor      `json:"chooser"`
	AuthMode             AuthMode   `json:"auth_mode"`
	AcceptedAt           time.Time  `json:"accepted_at"`
	UseUntil             *time.Time `json:"use_until,omitempty"`
	CommitPos            uint64     `json:"commit_pos"`
}

type DeliveryRecord struct {
	DeliveryID           string        `json:"delivery_id"`
	BeadID               string        `json:"bead_id"`
	DecisionID           string        `json:"decision_id,omitempty"`
	ReceiptID            string        `json:"receipt_id,omitempty"`
	TargetID             string        `json:"target_id,omitempty"`
	RecipientID          string        `json:"recipient_id"`
	State                DeliveryState `json:"state"`
	NotAfter             *time.Time    `json:"not_after,omitempty"`
	AckedAt              *time.Time    `json:"acked_at,omitempty"`
	ReconciliationMarker string        `json:"reconciliation_marker,omitempty"`
}

type EffectSlotRecord struct {
	SlotID          string           `json:"slot_id"`
	ChildInstanceID string           `json:"child_instance_id"`
	TargetID        string           `json:"target_id"`
	BeadID          string           `json:"bead_id"`
	BeadIncarnation int              `json:"bead_incarnation"`
	Attempt         int              `json:"attempt"`
	DecisionID      string           `json:"decision_id"`
	DecisionRev     int              `json:"decision_rev"`
	ReceiptID       string           `json:"receipt_id"`
	Kind            string           `json:"kind"`
	Target          string           `json:"target"`
	HeadSHA         string           `json:"head_sha"`
	UseUntil        time.Time        `json:"use_until"`
	UseGen          uint64           `json:"use_gen"`
	State           EffectState      `json:"state"`
	Provenance      EffectProvenance `json:"provenance"`
	IntentKey       string           `json:"intent_key,omitempty"`
	Evidence        *string          `json:"evidence"`
	FenceTerm       uint64           `json:"fence_term"`
	SinkFenceable   bool             `json:"sink_fenceable"`
	Invalidated     bool             `json:"invalidated"`
	InvalidReason   string           `json:"invalid_reason,omitempty"`
}

type ObligationRecord struct {
	ObligationID          string          `json:"obligation_id"`
	Version               int             `json:"version"`
	BeadID                string          `json:"bead_id"`
	BeadIncarnation       int             `json:"bead_incarnation"`
	Kind                  string          `json:"kind"`
	State                 ObligationState `json:"state"`
	Issuer                string          `json:"issuer"`
	TargetRef             string          `json:"target_ref"`
	CommandDigest         string          `json:"command_digest"`
	EvidenceRequirement   string          `json:"evidence_requirement,omitempty"`
	CreatedAt             time.Time       `json:"created_at"`
	CreatedCommitPos      uint64          `json:"created_commit_pos,omitempty"`
	ResolvedAt            *time.Time      `json:"resolved_at,omitempty"`
	HumanReportedAt       *time.Time      `json:"human_reported_at,omitempty"`
	ReportedOutcomeDigest string          `json:"reported_outcome_digest,omitempty"`
	Reporter              *Actor          `json:"reporter,omitempty"`
}

type ChallengeRecord struct {
	ChallengeID                     string           `json:"challenge_id"`
	Scope                           CapabilityScope  `json:"scope"`
	Nonce                           string           `json:"nonce"`
	ChannelMechanism                ChannelMechanism `json:"channel_mechanism"`
	OperatorChannelID               string           `json:"operator_channel_id"`
	IssuedAt                        time.Time        `json:"issued_at"`
	ExpiresAt                       time.Time        `json:"expires_at"`
	InstallationID                  string           `json:"installation_id"`
	HistoryLineage                  string           `json:"history_lineage"`
	BeadID                          string           `json:"bead_id"`
	BeadIncarnation                 int              `json:"bead_incarnation"`
	DecisionID                      string           `json:"decision_id,omitempty"`
	Rev                             int              `json:"rev,omitempty"`
	AuthDigest                      string           `json:"auth_digest,omitempty"`
	TargetRef                       string           `json:"target_ref,omitempty"`
	Disposition                     string           `json:"disposition,omitempty"`
	ChoiceTag                       string           `json:"choice_tag,omitempty"`
	OptionOrTextDigest              *string          `json:"option_id_or_text_digest,omitempty"`
	CommentPresent                  bool             `json:"comment_present,omitempty"`
	CommentDigest                   *string          `json:"comment_digest,omitempty"`
	ExpectedSuccessorTermsBytes     []byte           `json:"expected_successor_terms_bytes,omitempty"`
	ExpectedSuccessorTermsDigest    string           `json:"expected_successor_terms_digest,omitempty"`
	ExpectedReasonDigest            string           `json:"expected_reason_digest,omitempty"`
	ObligationID                    string           `json:"obligation_id,omitempty"`
	ObligationVersion               int              `json:"obligation_version,omitempty"`
	CommandDigest                   string           `json:"command_digest,omitempty"`
	ReportedOutcomeDigest           string           `json:"reported_outcome_digest,omitempty"`
	HumanReportedAt                 *time.Time       `json:"human_reported_at,omitempty"`
	CriteriaRev                     int              `json:"criteria_rev,omitempty"`
	CriteriaDigest                  string           `json:"criteria_digest,omitempty"`
	EvaluatedDeliverableDigest      string           `json:"evaluated_deliverable_digest,omitempty"`
	EvaluatedEvidenceBundleDigest   string           `json:"evaluated_evidence_bundle_digest,omitempty"`
	PriorFailuresAcknowledged       []string         `json:"prior_failures_acknowledged,omitempty"`
	PriorFailuresAcknowledgedDigest string           `json:"prior_failures_acknowledged_digest,omitempty"`
	DeviceID                        string           `json:"device_id,omitempty"`
	PresentationNonce               string           `json:"presentation_nonce,omitempty"`
	PresentationExpiresAt           *time.Time       `json:"presentation_expires_at,omitempty"`
	Spent                           bool             `json:"spent"`
	SpentAt                         *time.Time       `json:"spent_at,omitempty"`
	SpentByReceiptID                string           `json:"spent_by_receipt_id,omitempty"`
	SpentByAttestationID            string           `json:"spent_by_attestation_id,omitempty"`
}

type IdempotencyRecord struct {
	KeyHash        string    `json:"key_hash"`
	Lineage        string    `json:"lineage"`
	PrincipalID    string    `json:"principal_id"`
	Operation      string    `json:"operation"`
	ClientKey      string    `json:"client_key"`
	RequestDigest  string    `json:"request_digest"`
	Status         string    `json:"status"`
	RunID          string    `json:"run_id,omitempty"`
	RunKind        string    `json:"run_kind,omitempty"`
	AcceptedAt     time.Time `json:"accepted_at"`
	ResponseJSON   []byte    `json:"response_json,omitempty"`
	Tombstone      bool      `json:"tombstone,omitempty"`
	TombstoneState string    `json:"tombstone_state,omitempty"`
}

type CancellationRecord struct {
	CancelID        string     `json:"cancel_id"`
	TargetKind      ObjectKind `json:"target_kind"`
	TargetID        string     `json:"target_id"`
	BeadID          string     `json:"bead_id"`
	Incarnation     int        `json:"incarnation"`
	ExpectedStamp   string     `json:"expected_stamp,omitempty"`
	PrincipalID     string     `json:"principal_id"`
	Reason          string     `json:"reason"`
	IdempotencyHash string     `json:"idempotency_hash"`
	Disposition     string     `json:"disposition"`
	CreatedAt       time.Time  `json:"created_at"`
}

type AuditEntry struct {
	CommitPos  uint64    `json:"commit_pos"`
	Operation  string    `json:"operation"`
	Actor      string    `json:"actor"`
	ObjectID   string    `json:"object_id"`
	Outcome    string    `json:"outcome"`
	Reason     string    `json:"reason,omitempty"`
	RecordedAt time.Time `json:"recorded_at"`
}

type OutboxRecord struct {
	OutboxID  string     `json:"outbox_id"`
	Sink      string     `json:"sink"`
	ObjectID  string     `json:"object_id"`
	Payload   string     `json:"payload"`
	Acked     bool       `json:"acked"`
	AckedAt   *time.Time `json:"acked_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}
