package store

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Review loop schema and verdict/state constants.
const (
	ReviewLoopSchemaVersion = 1
	DefaultReviewMaxRounds  = 0

	ReviewVerdictCanMerge    = "can_merge"
	ReviewVerdictCannotMerge = "cannot_merge"

	ReviewStatePending          = "pending"
	ReviewStateCanMerge         = "can_merge"
	ReviewStateChangesRequested = "changes_requested"
	ReviewStateEscalated        = "escalated"
)

var fullSHARE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// NormalizeReviewVerdict normalizes accepted verdict aliases into canonical
// can_merge or cannot_merge strings.
func NormalizeReviewVerdict(raw string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	v = strings.ReplaceAll(v, "-", "_")
	v = strings.Join(strings.Fields(v), "_")
	switch v {
	case ReviewVerdictCanMerge, "pass", "passed", "ok":
		return ReviewVerdictCanMerge, nil
	case ReviewVerdictCannotMerge, "fail", "failed", "block", "blocked":
		return ReviewVerdictCannotMerge, nil
	default:
		return "", fmt.Errorf("%w: unknown review verdict %q (want can_merge or cannot_merge)", ErrInvalidInput, raw)
	}
}

// NormalizeHeadSHA validates and lowercases a 40-character hexadecimal Git commit SHA.
func NormalizeHeadSHA(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !fullSHARE.MatchString(s) {
		return "", fmt.Errorf("%w: head commit must be a 40-character hex SHA, got %q", ErrInvalidInput, raw)
	}
	return s, nil
}

// ReviewRoundCapReached reports whether an explicit positive round cap is active
// and reached. MaxRounds <= 0 means uncapped.
func ReviewRoundCapReached(currentRound, maxRounds int) bool {
	return maxRounds > 0 && currentRound >= maxRounds
}

// ReviewFinding is one blocking defect reported by a reviewer.
type ReviewFinding struct {
	File        string `json:"file,omitempty"`
	Line        int    `json:"line,omitempty"`
	Summary     string `json:"summary"`
	Consequence string `json:"consequence,omitempty"`
}

// ReviewRound records one reviewed commit head and its recorded verdict.
type ReviewRound struct {
	Round                int             `json:"round"`
	HeadSHA              string          `json:"head_sha"`
	PRURL                string          `json:"pr_url,omitempty"`
	Reviewer             string          `json:"reviewer_bead,omitempty"` // compat: phase B (#434)
	ReviewerRole         string          `json:"reviewer_role,omitempty"`
	MatchedSecurityPaths []string        `json:"matched_security_paths,omitempty"`
	RequestedAt          time.Time       `json:"requested_at"`
	RequestedBy          string          `json:"requested_by,omitempty"`
	Verdict              string          `json:"verdict,omitempty"`
	Summary              string          `json:"summary,omitempty"`
	Findings             []ReviewFinding `json:"findings,omitempty"`
	Later                []string        `json:"later,omitempty"`
	VerdictAt            time.Time       `json:"verdict_at,omitzero"`
	VerdictBy            string          `json:"verdict_by,omitempty"`
	RoutedAt             time.Time       `json:"routed_at,omitzero"`
	RouteResult          string          `json:"route_result,omitempty"`
}

// ReviewLoopState is the durable ping-pong review loop record for one task.
type ReviewLoopState struct {
	Version             int           `json:"version"`
	Task                string        `json:"bead"`                    // compat: phase B (#434)
	ReviewerTask        string        `json:"reviewer_bead,omitempty"` // compat: phase B (#434)
	ReviewerRole        string        `json:"reviewer_role,omitempty"`
	ReviewerSpawned     bool          `json:"reviewer_spawned,omitempty"`
	SpawnedReviewers    []string      `json:"spawned_reviewers,omitempty"`
	PendingResolveTasks []string      `json:"pending_resolve_beads,omitempty"` // compat: phase B (#434)
	MaxRounds           int           `json:"max_rounds"`
	State               string        `json:"state"`
	CurrentRound        int           `json:"current_round"`
	LastHeadSHA         string        `json:"last_head_sha,omitempty"`
	PassedHeadSHA       string        `json:"passed_head_sha,omitempty"`
	NotifiedHeadSHA     string        `json:"notified_head_sha,omitempty"`
	SkippedHeadSHA      string        `json:"skipped_head_sha,omitempty"`
	SkippedGate         string        `json:"skipped_gate,omitempty"`
	EscalatedAt         time.Time     `json:"escalated_at,omitzero"`
	EscalatedWhy        string        `json:"escalated_why,omitempty"`
	UpdatedAt           time.Time     `json:"updated_at"`
	Rounds              []ReviewRound `json:"rounds,omitempty"`
}

// ReviewStore persists review loops and rounds keyed by task ID.
type ReviewStore interface {
	Get(ctx context.Context, taskID string) (ReviewLoopState, bool, error)
	Save(ctx context.Context, st ReviewLoopState) error
	List(ctx context.Context) ([]ReviewLoopState, error)
	Delete(ctx context.Context, taskID string) error
	WithLock(ctx context.Context, taskID string, fn func() error) error
}
