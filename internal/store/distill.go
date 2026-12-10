package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"
)

// Distillation proposal kinds, statuses, and schema version.
const (
	DistillSchemaVersion = 1

	DistillKindMemory        = "memory"
	DistillKindHarnessBead   = "harness_bead"
	DistillKindVerifierAllow = "verifier_allow"
	DistillKindOperatorPref  = "operator_pref"

	DistillStatusPending   = "pending"
	DistillStatusApproved  = "approved"
	DistillStatusApplied   = "applied"
	DistillStatusDismissed = "dismissed"
)

// DistillAction describes the exact mutation approving a proposal will apply.
type DistillAction struct {
	MemoryKey       string   `json:"memory_key,omitempty"`
	MemoryValue     string   `json:"memory_value,omitempty"`
	BeadTitle       string   `json:"bead_title,omitempty"`
	BeadType        string   `json:"bead_type,omitempty"`
	BeadPriority    int      `json:"bead_priority,omitempty"`
	BeadLabels      []string `json:"bead_labels,omitempty"`
	BeadDescription string   `json:"bead_description,omitempty"`
	AllowCommand    string   `json:"allow_command,omitempty"`
	PrefTarget      string   `json:"pref_target,omitempty"`
	PrefOp          string   `json:"pref_op,omitempty"`
	PrefRule        string   `json:"pref_rule,omitempty"`
	PrefRationale   string   `json:"pref_rationale,omitempty"`
}

// DistillProposal is one closed-loop improvement proposal awaiting or recording
// operator review.
type DistillProposal struct {
	ID               string        `json:"id"`
	Kind             string        `json:"kind"`
	Status           string        `json:"status"`
	Class            int           `json:"class"`
	Signal           string        `json:"signal"`
	NormalizedKey    string        `json:"normalized_key"`
	Summary          string        `json:"summary"`
	Occurrences      int           `json:"occurrences"`
	FirstSeen        time.Time     `json:"first_seen"`
	LastSeen         time.Time     `json:"last_seen"`
	SourceBeads      []string      `json:"source_beads,omitempty"`
	Evidence         []string      `json:"evidence,omitempty"`
	SeenFingerprints []string      `json:"seen_fingerprints,omitempty"`
	Action           DistillAction `json:"action"`

	ApprovedAt    time.Time `json:"approved_at,omitzero"`
	ApprovedBy    string    `json:"approved_by,omitempty"`
	ApprovedVia   string    `json:"approved_via,omitempty"`
	AppliedAt     time.Time `json:"applied_at,omitzero"`
	AppliedResult string    `json:"applied_result,omitempty"`
	DismissedAt   time.Time `json:"dismissed_at,omitzero"`
	DismissedBy   string    `json:"dismissed_by,omitempty"`
	DismissedVia  string    `json:"dismissed_via,omitempty"`
	DismissReason string    `json:"dismiss_reason,omitempty"`
}

// DistillState is the wire aggregate persisted in distill/proposals.json.
type DistillState struct {
	Version    int               `json:"version"`
	LastScanAt time.Time         `json:"last_scan_at,omitzero"`
	Proposals  []DistillProposal `json:"proposals"`
}

// DistillProposalID derives the deterministic proposal ID for (kind, normalizedKey).
func DistillProposalID(kind, normalizedKey string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + normalizedKey))
	return "dp-" + hex.EncodeToString(sum[:6])
}

func distillStatusOrder(status string) int {
	switch status {
	case DistillStatusPending:
		return 0
	case DistillStatusApproved:
		return 1
	case DistillStatusApplied:
		return 2
	case DistillStatusDismissed:
		return 3
	default:
		return 4
	}
}

// SortDistillProposals sorts proposals in canonical review order: status,
// descending occurrences, descending last_seen, ascending ID.
func SortDistillProposals(ps []DistillProposal) {
	sort.SliceStable(ps, func(i, j int) bool {
		a, b := ps[i], ps[j]
		if oa, ob := distillStatusOrder(a.Status), distillStatusOrder(b.Status); oa != ob {
			return oa < ob
		}
		if a.Occurrences != b.Occurrences {
			return a.Occurrences > b.Occurrences
		}
		if !a.LastSeen.Equal(b.LastSeen) {
			return a.LastSeen.After(b.LastSeen)
		}
		return a.ID < b.ID
	})
}

// DistillStore persists closed-loop distillation proposals and scan watermarks.
//
// Concurrency contract: UpsertProposal and SetLastScanAt acquire WithLock
// internally (which is non-reentrant). Callers already executing inside a
// WithLock callback must use Load/Save instead of calling UpsertProposal or
// SetLastScanAt.
type DistillStore interface {
	Load(ctx context.Context) (DistillState, bool, error)
	Save(ctx context.Context, st DistillState) error
	GetProposal(ctx context.Context, id string) (DistillProposal, bool, error)
	UpsertProposal(ctx context.Context, p DistillProposal) error
	ListProposals(ctx context.Context, status string) ([]DistillProposal, error)
	SetLastScanAt(ctx context.Context, at time.Time) error
	WithLock(ctx context.Context, fn func() error) error
}
