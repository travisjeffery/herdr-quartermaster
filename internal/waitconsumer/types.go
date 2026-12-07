package waitconsumer

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

var (
	fullHex40RE = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// SinkCapabilities declares the fencing, probing, and retry guarantees offered
// by an external effect sink. Unfenceable sinks (Fenceable == false) or sinks
// that only queue revocable downstream work (RevocableQueueOnly == true without
// a final-consumer fence) are never allowed to execute derived effects and
// leave the slot disabled (503 unsupported_authority, 0 sends).
type SinkCapabilities struct {
	Fenceable          bool
	RevocableQueueOnly bool
	RetrySafe          bool
	ProbeCapable       bool
}

// QualifiedFenceable reports whether the sink provides a qualifying
// last-consumer conditional acceptance interlock.
func (c SinkCapabilities) QualifiedFenceable() bool {
	return c.Fenceable && !c.RevocableQueueOnly
}

// SinkRequest carries the immutable binding checked at last-consumer sink
// admission and correlated read-only probes.
type SinkRequest struct {
	InstallationID  string
	FenceTerm       uint64
	BeadID          string
	BeadIncarnation int
	TargetID        string
	SlotID          string
	ChildInstanceID string
	DecisionID      string
	DecisionRev     int
	ReceiptID       string
	Attempt         int
	Kind            string
	Target          string
	HeadSHA         string
	PreviewDigest   string
	IntentKey       string
	UseUntil        time.Time
	CheckedAt       time.Time
	Params          map[string]string
}

// SinkAdmissionResult is the outcome of a conditional sink admission call.
type SinkAdmissionResult struct {
	Accepted   bool
	Suppressed bool
	InDoubt    bool
	Evidence   string
	Reason     string
}

// ProbeResult is the outcome of an entitled read-only correlated probe against
// an external sink for an IN_DOUBT effect slot.
type ProbeResult struct {
	Known                bool
	Applied              bool
	NotAccepted          bool
	DelayedSendsExcluded bool
	Conflicting          bool
	RetentionExpired     bool
	Evidence             string
	Reason               string
}

// ConditionalSink represents a last-consumer effect sink with conditional
// admission and optional correlated read-only probing.
type ConditionalSink interface {
	Capabilities() SinkCapabilities
	Admit(ctx context.Context, req SinkRequest) (SinkAdmissionResult, error)
	Probe(ctx context.Context, req SinkRequest) (ProbeResult, error)
}

// EffectManifest freezes the material target and arguments of a derived effect
// before presentation or admission. Late-bound material fields fail closed.
type EffectManifest struct {
	BeadID          string
	BeadIncarnation int
	TargetID        string
	Verb            string
	Kind            string
	Target          string
	Repo            string
	PRNumber        int
	HeadSHA         string
	BaseRef         string
	MergeMethod     string
	TargetRole      string
	WorkspaceMode   string
	PreviewDigest   string
	SlotID          string
	ChildInstanceID string
	DecisionID      string
	DecisionRev     int
	ReceiptID       string
	Attempt         int
	UseUntil        time.Time
	IntentKey       string
	Params          map[string]string
}

// Validate checks that the effect manifest has no late-bound material fields
// and does not request delegated CLOSE (unconditionally refused under D1).
func (m EffectManifest) Validate() *waitauthority.ProtocolError {
	if strings.EqualFold(strings.TrimSpace(m.Verb), "CLOSE") || strings.TrimSpace(m.Kind) == "bead.close" {
		return waitauthority.NewDelegatedCloseDisabledError(waitauthority.BeadStatusOpen)
	}
	if strings.TrimSpace(m.BeadID) == "" || m.BeadIncarnation <= 0 {
		return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
			"reason": "late_bound_bead_identity",
		}, "Derived effect manifest requires explicit bead_id and positive bead_incarnation.")
	}
	if strings.TrimSpace(m.TargetID) == "" || strings.TrimSpace(m.SlotID) == "" || strings.TrimSpace(m.Kind) == "" {
		return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
			"reason": "missing_effect_slot_coordinates",
		}, "Derived effect manifest requires target_id, slot_id, and kind.")
	}
	if m.Attempt <= 0 {
		return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
			"reason": "invalid_target_attempt",
		}, "Derived effect manifest requires positive target attempt.")
	}
	if strings.TrimSpace(m.IntentKey) == "" {
		return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
			"reason": "missing_intent_key",
		}, "Derived effect manifest requires a durable effect intent_key.")
	}

	switch {
	case strings.EqualFold(m.Verb, "MERGE") || m.Kind == "github.pr.merge" || m.Kind == "github.pr.automerge":
		if strings.TrimSpace(m.Target) == "" || !fullHex40RE.MatchString(m.HeadSHA) {
			return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
				"reason": "late_bound_merge_target",
			}, "MERGE manifest requires pre-bound PR target and full 40-char head_sha.")
		}
		if m.Repo == "" || m.PRNumber <= 0 || m.BaseRef == "" {
			return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
				"reason": "late_bound_merge_preconditions",
			}, "MERGE manifest requires explicit repo, pr_number, and base_ref before presentation/admission.")
		}
		if m.MergeMethod != "" && m.MergeMethod != "squash" && m.MergeMethod != "merge" && m.MergeMethod != "rebase" {
			return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
				"reason": "unsupported_merge_method",
			}, "Unsupported merge method %q.", m.MergeMethod)
		}
	case strings.EqualFold(m.Verb, "DISPATCH") || m.Kind == "worker.dispatch":
		if strings.TrimSpace(m.TargetRole) == "" || strings.TrimSpace(m.WorkspaceMode) == "" {
			return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
				"reason": "late_bound_dispatch_binding",
			}, "DISPATCH manifest requires explicit target_role and workspace_mode.")
		}
	case m.Kind == "iac.apply":
		if strings.TrimSpace(m.Target) == "" || !waitauthority.ValidateSHA256Digest(m.PreviewDigest) {
			return waitauthority.NewError(waitauthority.CodeInvalidRequest, map[string]any{
				"reason": "late_bound_preview_digest",
			}, "IaC apply manifest requires pre-bound target and full sha256 preview_digest.")
		}
	}
	return nil
}

// ExecutionOutcome records the authoritative result of admitting and executing
// (or recovering) a single derived effect slot.
type ExecutionOutcome struct {
	Slot     *waitauthority.EffectSlotRecord
	State    waitauthority.EffectState
	Evidence string
	Sent     bool
	Retries  int
}

// WitnessedRefusalEvent represents a separate authoritative refusal record
// emitted when a delegated CLOSE ingress or pre-existing legacy CLOSE job is
// refused without mutating historical local_store artifacts.
type WitnessedRefusalEvent struct {
	V                              int                      `json:"v"`
	Kind                           string                   `json:"kind"`
	AuthorityGrade                 string                   `json:"authority_grade"`
	RecordedAt                     time.Time                `json:"recorded_at"`
	Bead                           string                   `json:"bead"`
	RunID                          string                   `json:"run_id,omitempty"`
	TargetPriorAuthorityGrade      string                   `json:"target_prior_authority_grade,omitempty"`
	TargetPriorState               string                   `json:"target_prior_state,omitempty"`
	TargetPriorAuthorizationStatus string                   `json:"target_prior_authorization_status,omitempty"`
	TargetPriorAuthorizationMode   string                   `json:"target_prior_authorization_mode,omitempty"`
	TargetPriorChooser             any                      `json:"target_prior_chooser"`
	TargetPriorReceiptID           *string                  `json:"target_prior_receipt_id"`
	TargetPriorResult              any                      `json:"target_prior_result"`
	LegacyHistoryImmutable         bool                     `json:"legacy_history_immutable"`
	RetroactivePromotionProhibited bool                     `json:"retroactive_promotion_prohibited"`
	RefusalCode                    waitauthority.Code       `json:"refusal_code"`
	Reason                         string                   `json:"reason"`
	RequiredGate                   string                   `json:"required_gate"`
	NewReceiptsMinted              int                      `json:"new_receipts_minted"`
	ExemptAdmissions               int                      `json:"exempt_admissions"`
	CloseAdmissions                int                      `json:"close_admissions"`
	Evaluator                      any                      `json:"evaluator"`
	EffectsDisposition             string                   `json:"effects_disposition"`
	TaskState                      waitauthority.BeadStatus `json:"task_state"`
}

// UnfenceableSink is a ConditionalSink whose capabilities report Fenceable=false.
// It counts any accidental Admit calls so callers and tests can assert 0 sends.
type UnfenceableSink struct {
	RevocableQueueOnly bool
	sends              atomic.Int64
}

func (s *UnfenceableSink) Capabilities() SinkCapabilities {
	return SinkCapabilities{
		Fenceable:          false,
		RevocableQueueOnly: s.RevocableQueueOnly,
		RetrySafe:          false,
		ProbeCapable:       false,
	}
}

func (s *UnfenceableSink) Admit(_ context.Context, _ SinkRequest) (SinkAdmissionResult, error) {
	s.sends.Add(1)
	return SinkAdmissionResult{Suppressed: true, Reason: "unfenceable_sink_disabled"}, fmt.Errorf("unfenceable sink must never be invoked")
}

func (s *UnfenceableSink) Probe(_ context.Context, _ SinkRequest) (ProbeResult, error) {
	return ProbeResult{Known: false, Reason: "no_probe_on_unfenceable_sink"}, nil
}

func (s *UnfenceableSink) SendCount() int64 {
	return s.sends.Load()
}

// InMemoryConditionalSink is an offline conditional-acceptance sink model for
// deterministic H1/S1–S3 and H3 testing with programmable fence terms, head
// CAS, lost replies, delayed-send exclusion, and correlated probes.
type InMemoryConditionalSink struct {
	mu sync.Mutex

	Caps                  SinkCapabilities
	CurrentFenceTerm      uint64
	CurrentHeadSHA        string
	Clock                 waitauthority.Clock
	HoldActive            bool
	Canceled              bool
	LoseNextReply         bool
	LoseReplyApplied      bool // when LoseNextReply=true, whether the remote effect actually landed
	DelayedSendsExcluded  bool
	ConflictingProbeState bool
	RetentionExpired      bool
	BeforeAdmit           func(req SinkRequest) // optional hook to inject races before sink commit

	admittedByKey map[string]SinkRequest
	sendCount     int
	probeCount    int
}

func NewInMemoryConditionalSink(fenceTerm uint64, headSHA string, clock waitauthority.Clock) *InMemoryConditionalSink {
	return &InMemoryConditionalSink{
		Caps: SinkCapabilities{
			Fenceable:    true,
			RetrySafe:    true,
			ProbeCapable: true,
		},
		CurrentFenceTerm:     fenceTerm,
		CurrentHeadSHA:       headSHA,
		Clock:                clock,
		DelayedSendsExcluded: true,
		admittedByKey:        map[string]SinkRequest{},
	}
}

func (s *InMemoryConditionalSink) Capabilities() SinkCapabilities {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Caps
}

func (s *InMemoryConditionalSink) SendCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sendCount
}

func (s *InMemoryConditionalSink) ProbeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.probeCount
}

func (s *InMemoryConditionalSink) AppliedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.admittedByKey)
}

func (s *InMemoryConditionalSink) SetHeadSHA(sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.CurrentHeadSHA = sha
}

func (s *InMemoryConditionalSink) SetFenceTerm(term uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.CurrentFenceTerm = term
}

func (s *InMemoryConditionalSink) SetHold(active bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.HoldActive = active
}

func (s *InMemoryConditionalSink) SetCanceled(canceled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Canceled = canceled
}

func (s *InMemoryConditionalSink) Admit(_ context.Context, req SinkRequest) (SinkAdmissionResult, error) {
	s.mu.Lock()
	hook := s.BeforeAdmit
	s.mu.Unlock()
	if hook != nil {
		hook(req)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.Caps.QualifiedFenceable() {
		return SinkAdmissionResult{Suppressed: true, Reason: "unfenceable_sink_disabled"}, nil
	}
	s.sendCount++

	if s.HoldActive {
		return SinkAdmissionResult{Suppressed: true, Reason: "sink_hold_active"}, nil
	}
	if s.Canceled {
		return SinkAdmissionResult{Suppressed: true, Reason: "sink_canceled"}, nil
	}
	if s.CurrentFenceTerm != 0 && req.FenceTerm != s.CurrentFenceTerm {
		return SinkAdmissionResult{Suppressed: true, Reason: "sink_fence_mismatch"}, nil
	}
	if s.Clock != nil && !req.UseUntil.IsZero() {
		now, bounded := s.Clock.Now()
		if !bounded || !waitauthority.IsBeforeCutoff(now.UTC(), req.UseUntil.UTC()) {
			return SinkAdmissionResult{Suppressed: true, Reason: "sink_deadline_reached"}, nil
		}
	}
	if s.CurrentHeadSHA != "" && req.HeadSHA != "" && req.HeadSHA != s.CurrentHeadSHA {
		return SinkAdmissionResult{Suppressed: true, Reason: "sink_head_sha_mismatch"}, nil
	}

	if existing, ok := s.admittedByKey[req.IntentKey]; ok {
		if existing.Target != req.Target || existing.HeadSHA != req.HeadSHA || existing.SlotID != req.SlotID {
			return SinkAdmissionResult{Suppressed: true, Reason: "sink_idempotency_conflict"}, nil
		}
		return SinkAdmissionResult{
			Accepted: true,
			Evidence: fmt.Sprintf("sink idempotent replay %s at %s (key %s)", req.Target, req.HeadSHA, req.IntentKey),
		}, nil
	}

	if s.LoseNextReply {
		s.LoseNextReply = false
		if s.LoseReplyApplied {
			s.admittedByKey[req.IntentKey] = req
		}
		return SinkAdmissionResult{
			InDoubt: true,
			Reason:  "lost_sink_reply",
		}, fmt.Errorf("transport reply lost for intent %s", req.IntentKey)
	}

	s.admittedByKey[req.IntentKey] = req
	return SinkAdmissionResult{
		Accepted: true,
		Evidence: fmt.Sprintf("sink admitted %s at %s (key %s)", req.Target, req.HeadSHA, req.IntentKey),
	}, nil
}

func (s *InMemoryConditionalSink) Probe(_ context.Context, req SinkRequest) (ProbeResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probeCount++

	if !s.Caps.ProbeCapable {
		return ProbeResult{Known: false, Reason: "probe_not_supported"}, nil
	}
	if s.RetentionExpired {
		return ProbeResult{Known: false, RetentionExpired: true, Reason: "sink_retention_expired"}, nil
	}
	if s.ConflictingProbeState {
		return ProbeResult{Known: false, Conflicting: true, Reason: "ambiguous_external_state"}, nil
	}
	if rec, ok := s.admittedByKey[req.IntentKey]; ok {
		if rec.Target != req.Target || rec.HeadSHA != req.HeadSHA {
			return ProbeResult{Known: false, Conflicting: true, Reason: "correlated_key_payload_mismatch"}, nil
		}
		return ProbeResult{
			Known:    true,
			Applied:  true,
			Evidence: fmt.Sprintf("probe confirmed %s at %s (key %s)", rec.Target, rec.HeadSHA, req.IntentKey),
		}, nil
	}
	return ProbeResult{
		Known:                true,
		NotAccepted:          true,
		DelayedSendsExcluded: s.DelayedSendsExcluded,
		Reason:               "not_accepted_at_sink",
	}, nil
}
