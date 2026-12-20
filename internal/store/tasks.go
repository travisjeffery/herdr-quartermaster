package store

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Task lifecycle statuses, labels, kinds, and dependency edge types.
const (
	StatusOpen       = "open"
	StatusInProgress = "in_progress"
	StatusBlocked    = "blocked"
	StatusNeedsMe    = "needs_me"
	StatusPaused     = "paused"
	StatusClosed     = "closed"

	LabelNext       = "next"
	LabelRollingOut = "rolling-out"

	TaskKindDefault        = "task"
	TaskKindReviewHelper   = "internal_review_helper"
	TaskKindCouncilHelper  = "internal_council_helper"
	DefaultTaskIssueType   = "task"
	DefaultTaskPriority    = 2
	DefaultReadyTasksLimit = 30

	DepBlocks         = "blocks"
	DepParentChild    = "parent-child"
	DepRelated        = "related"
	DepDiscoveredFrom = "discovered-from"
)

var (
	// ActiveTaskStatuses lists statuses where a task is actively worked or awaiting action.
	ActiveTaskStatuses = []string{StatusInProgress, StatusNeedsMe, StatusBlocked}
	// NonClosedTaskStatuses lists all statuses visible on the live board.
	NonClosedTaskStatuses = []string{StatusOpen, StatusInProgress, StatusNeedsMe, StatusBlocked, StatusPaused}

	taskIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// ValidTaskID reports whether id is a syntactically valid task identifier.
func ValidTaskID(id string) bool {
	return id != "" && len(id) <= 128 && taskIDRE.MatchString(id)
}

// IsActiveStatus reports whether status represents an active (in_progress, needs_me, blocked) task.
func IsActiveStatus(status string) bool {
	return status == StatusInProgress || status == StatusNeedsMe || status == StatusBlocked
}

// IsValidTaskStatus reports whether status is one of the known task lifecycle statuses.
func IsValidTaskStatus(status string) bool {
	switch status {
	case StatusOpen, StatusInProgress, StatusBlocked, StatusNeedsMe, StatusPaused, StatusClosed:
		return true
	default:
		return false
	}
}

// IsValidDepType reports whether depType is a supported dependency edge kind.
func IsValidDepType(depType string) bool {
	switch depType {
	case DepBlocks, DepParentChild, DepRelated, DepDiscoveredFrom:
		return true
	default:
		return false
	}
}

// Dependency is one outgoing dependency edge from a task. DependsOn blocks the
// task when Type is DepBlocks; parent-child and related edges never block.
type Dependency struct {
	DependsOn  string `json:"depends_on_id"`
	Type       string `json:"type"`
	IsExternal bool   `json:"is_external,omitempty"`
}

// UnmarshalJSON accepts both list-style {depends_on_id, type} and expanded
// show-style {id, dependency_type} dependency objects.
func (d *Dependency) UnmarshalJSON(data []byte) error {
	var raw struct {
		DependsOn      string `json:"depends_on_id"`
		Type           string `json:"type"`
		ID             string `json:"id"`
		DependencyType string `json:"dependency_type"`
		IsExternal     bool   `json:"is_external"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	d.DependsOn = raw.DependsOn
	if d.DependsOn == "" {
		d.DependsOn = raw.ID
	}
	d.Type = raw.Type
	if d.Type == "" {
		d.Type = raw.DependencyType
	}
	d.IsExternal = raw.IsExternal
	return nil
}

// Task is the canonical wire and storage representation of a tracked work item.
// Its core JSON tags match legacy bd/Task wire JSON exactly; extended fields
// from the unified relational schema omit cleanly when zero.
type Task struct {
	ID           string       `json:"id"`
	Title        string       `json:"title"`
	Notes        string       `json:"notes"`
	Description  string       `json:"description"`
	CreatedAt    time.Time    `json:"created_at"`
	Status       string       `json:"status"`
	Priority     int          `json:"priority"`
	Type         string       `json:"issue_type"`
	Assignee     string       `json:"assignee"`
	Labels       []string     `json:"labels"`
	Parent       string       `json:"parent"`
	UpdatedAt    time.Time    `json:"updated_at"`
	ClosedAt     time.Time    `json:"closed_at"`
	CloseReason  string       `json:"close_reason"`
	Dependencies []Dependency `json:"dependencies"`

	// Extended relational & authority metadata (omitted in legacy JSON when zero).
	Design                string     `json:"design,omitempty"`
	AcceptanceCriteria    string     `json:"acceptance_criteria,omitempty"`
	TaskKind              string     `json:"bead_kind,omitempty"` // compat: phase B (#434)
	Incarnation           int        `json:"incarnation,omitempty"`
	WaitGen               int64      `json:"wait_gen,omitempty"`
	CriteriaRev           int        `json:"criteria_rev,omitempty"`
	CriteriaDigest        string     `json:"criteria_digest,omitempty"`
	DeliverableDigest     string     `json:"deliverable_digest,omitempty"`
	EvidenceBundleDigest  string     `json:"evidence_bundle_digest,omitempty"`
	VerifierContextDigest string     `json:"verifier_context_digest,omitempty"`
	DeferUntil            *time.Time `json:"defer_until,omitempty"`
	Pinned                bool       `json:"pinned,omitempty"`
	Ephemeral             bool       `json:"ephemeral,omitempty"`
	IsTemplate            bool       `json:"is_template,omitempty"`
	CloseAdmissions       int        `json:"close_admissions,omitempty"`
	ExemptAdmissions      int        `json:"exempt_admissions,omitempty"`
	LastCloseEvalState    string     `json:"last_close_eval_state,omitempty"`
}

// HasLabel reports whether t carries label l.
func (t Task) HasLabel(l string) bool {
	return slices.Contains(t.Labels, l)
}

// ParentIDs returns unique parent task IDs referenced by t.Parent or any
// parent-child dependency edge.
func (t Task) ParentIDs() []string {
	var out []string
	if t.Parent != "" {
		out = append(out, t.Parent)
	}
	for _, d := range t.Dependencies {
		if d.Type == DepParentChild && d.DependsOn != "" && !slices.Contains(out, d.DependsOn) {
			out = append(out, d.DependsOn)
		}
	}
	return out
}

// TaskNote is one normalized append-only note entry belonging to a task.
type TaskNote struct {
	ID        int64     `json:"id,omitempty"`
	TaskID    string    `json:"task_id"`
	Seq       int       `json:"seq"`
	Actor     string    `json:"actor,omitempty"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at,omitzero"`
}

// FormatTaskNotes renders normalized notes in ascending sequence order into the
// newline-delimited compatibility representation expected by legacy parsers.
func FormatTaskNotes(notes []TaskNote) string {
	if len(notes) == 0 {
		return ""
	}
	ordered := slices.Clone(notes)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Seq != ordered[j].Seq {
			return ordered[i].Seq < ordered[j].Seq
		}
		return ordered[i].ID < ordered[j].ID
	})
	parts := make([]string, len(ordered))
	for i, n := range ordered {
		parts[i] = n.Body
	}
	return strings.Join(parts, "\n")
}

// SplitLegacyNotes deterministically splits a newline-delimited legacy notes
// blob into 1-based ordered TaskNote rows preserving byte-for-byte round-trip
// fidelity with FormatTaskNotes.
func SplitLegacyNotes(taskID, raw string) []TaskNote {
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	out := make([]TaskNote, len(lines))
	for i, line := range lines {
		out[i] = TaskNote{
			TaskID: taskID,
			Seq:    i + 1,
			Body:   line,
		}
	}
	return out
}

// Memory is one durable cross-session key/value lesson.
type Memory struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// Memory proposal states. A proposal is pending until the operator accepts
// it, which writes the memory, or drops it.
const (
	MemoryProposalPending  = "pending"
	MemoryProposalAccepted = "accepted"
	MemoryProposalDropped  = "dropped"
)

// MemoryProposal is a lesson proposed for the operator to keep, and not yet
// approved. It is not a memory: nothing reads it as one, and only accepting
// it writes qm_core.memories. Reason says what the operator overrode or
// turned down, so the lesson can be judged later without the conversation.
type MemoryProposal struct {
	ID         string    `json:"id"`
	Key        string    `json:"key"`
	Value      string    `json:"value"`
	Reason     string    `json:"reason,omitempty"`
	Status     string    `json:"status"`
	ProposedBy string    `json:"proposed_by,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitzero"`
	ResolvedAt time.Time `json:"resolved_at,omitzero"`
	ResolvedBy string    `json:"resolved_by,omitempty"`
}

// TaskFilter scopes TaskStore.List and TaskStore.Search queries.
type TaskFilter struct {
	Statuses      []string
	Labels        []string
	Assignee      string
	ParentID      string
	Query         string
	IncludeClosed bool
	ClosedAfter   time.Time
	Brief         bool
	Limit         int
}

// TaskCreateInput carries parameters for creating a new task.
type TaskCreateInput struct {
	Title              string
	Type               string
	Priority           int
	Description        string
	Design             string
	AcceptanceCriteria string
	Parent             string
	Assignee           string
	Labels             []string
	BlockedBy          []string
	DeferUntil         *time.Time
	TaskKind           string
	// IDPrefix optionally sets the human-context prefix of a generated
	// <prefix>-<short-id> task ID (normalized with NormalizeTaskIDPrefix).
	// Backends that generate IDs fall back to the task's repo:<key> label and
	// then FallbackTaskIDPrefix. The prefix is never parsed back out of an ID
	// for routing; routing reads explicit repo:<key> metadata.
	IDPrefix string
	// ID, when set, is the task's exact id instead of a generated one. It
	// exists for seeding a store with ids something else already names — the
	// demo recording, a fixture, an import — and it fails on a collision
	// rather than picking another. A child may not name one: its id says
	// which parent it belongs to.
	ID string
}

const (
	// FallbackTaskIDPrefix prefixes generated IDs of tasks with no repo.
	FallbackTaskIDPrefix = "t"
	// MaxTaskIDPrefixLen bounds a normalized ID prefix so a generated
	// <prefix>-<short-id> stays a valid 32-byte agent name.
	MaxTaskIDPrefixLen = 24
)

// NormalizeTaskIDPrefix lowercases raw and maps it onto [a-z0-9-]: every
// other byte becomes '-', runs of '-' collapse, leading bytes before the first
// ASCII letter and trailing '-' are dropped, and the result is truncated to
// MaxTaskIDPrefixLen. It returns "" when nothing usable remains, so callers
// can fall back (for example to FallbackTaskIDPrefix).
func NormalizeTaskIDPrefix(raw string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
			dash = false
		case r >= '0' && r <= '9':
			if b.Len() == 0 {
				continue // must start with a letter
			}
			b.WriteRune(r)
			dash = false
		default:
			if b.Len() == 0 || dash {
				continue
			}
			b.WriteByte('-')
			dash = true
		}
	}
	out := b.String()
	if len(out) > MaxTaskIDPrefixLen {
		out = out[:MaxTaskIDPrefixLen]
	}
	return strings.TrimRight(out, "-")
}

// TaskUpdateInput carries partial updates for an existing non-closed task.
// Transitioning Status to StatusClosed is rejected with ErrCloseRequiresAuthority;
// a task closes through TaskStore.Close.
type TaskUpdateInput struct {
	Title              *string
	Description        *string
	Design             *string
	AcceptanceCriteria *string
	Status             *string
	Priority           *int
	Type               *string
	Assignee           *string
	Parent             *string
	DeferUntil         *time.Time
	ClearDefer         bool
	Pinned             *bool
}

// TaskStore persists tasks, normalized notes, labels, dependencies, and
// durable memories. It never deletes tasks, and closes them only through
// Close, which callers reach through the close checks of `quartermaster close`.
type TaskStore interface {
	Get(ctx context.Context, id string) (Task, error)
	List(ctx context.Context, filter TaskFilter) ([]Task, error)
	Active(ctx context.Context) ([]Task, error)
	NonClosed(ctx context.Context) ([]Task, error)
	Next(ctx context.Context) ([]Task, error)
	Ready(ctx context.Context, limit int) ([]Task, error)
	Search(ctx context.Context, query string, filter TaskFilter) ([]Task, error)
	ListChildren(ctx context.Context, parentID string) ([]Task, error)
	ListNotes(ctx context.Context, taskID string) ([]TaskNote, error)

	Create(ctx context.Context, in TaskCreateInput) (Task, error)
	Update(ctx context.Context, id string, in TaskUpdateInput) (Task, error)
	Claim(ctx context.Context, id, actor string) error
	Unclaim(ctx context.Context, id string) error
	SetStatus(ctx context.Context, id, status string) error
	// Close closes a task, recording reason as a note when it is not blank.
	Close(ctx context.Context, id, actor, reason string) error
	Reopen(ctx context.Context, id, actor, reason string) error
	AddNote(ctx context.Context, taskID, actor, body string) (TaskNote, error)
	SetLabel(ctx context.Context, taskID, label string, on bool) error
	AddDep(ctx context.Context, taskID, dependsOn, depType string) error
	RemoveDep(ctx context.Context, taskID, dependsOn, depType string) error

	RecallMemory(ctx context.Context, key string) (string, error)
	RememberMemory(ctx context.Context, key, value, actor string) error
	ListMemories(ctx context.Context) ([]Memory, error)
	DeleteMemory(ctx context.Context, key string) error
	// ProposeMemory records a pending proposal and returns it with its ID.
	// It writes no memory.
	ProposeMemory(ctx context.Context, p MemoryProposal) (MemoryProposal, error)
	// ListMemoryProposals returns proposals newest first, at most limit of
	// them, narrowed to one status when status is set.
	ListMemoryProposals(ctx context.Context, status string, limit int) ([]MemoryProposal, error)
	// ResolveMemoryProposal accepts or drops a pending proposal. Accepting
	// writes the memory in the same transaction, so a proposal is never
	// marked accepted without the lesson landing. One that is not pending
	// is refused rather than resolved twice.
	ResolveMemoryProposal(ctx context.Context, id string, accept bool, by string) (MemoryProposal, error)
}
