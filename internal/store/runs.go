package store

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Shared run lifecycle states (delegations and coordinator jobs).
const (
	RunStateQueued  = "queued"
	RunStateRunning = "running"
	RunStateParked  = "parked"
	RunStateDone    = "done"
	RunStateBlocked = "blocked"
	RunStateNeedsTJ = "needs_tj"
)

// Coordinator job verbs.
const (
	JobVerbMerge    = "MERGE"
	JobVerbDispatch = "DISPATCH"
	JobVerbClose    = "CLOSE"
	JobVerbHold     = "HOLD"
	JobVerbResume   = "RESUME"
	JobVerbStatus   = "STATUS"
	JobVerbStop     = "STOP"
	JobVerbAnswer   = "ANSWER"
)

// Job event kinds persisted in jobs/<id>/events.jsonl and qm_core.job_events.
const (
	JobEventQueued        = "queued"
	JobEventClaimed       = "claimed"
	JobEventIntent        = "intent"
	JobEventOutcome       = "outcome"
	JobEventParked        = "parked"
	JobEventAnswerApplied = "answer_applied"
	JobEventDone          = "done"
	JobEventBlocked       = "blocked"
	JobEventNeedsTJ       = "needs_tj"
	JobEventCanceled      = "canceled"

	DelegationSchemaVersion = 1
	JobSchemaVersion        = 1

	IdempotencyKeyPending = "pending"
	IdempotencyKeyDone    = "done"
)

var (
	DelegationIDRE  = regexp.MustCompile(`^dlg-[0-9a-f]{12}$`)
	DelegationKeyRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	JobIDRE         = regexp.MustCompile(`^[0-9a-f]{64}$`)
	JobPrefixRE     = regexp.MustCompile(`^[0-9a-f]{6,64}$`)
	JobKeyRE        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// IsValidRunState reports whether s is one of the six canonical run states.
func IsValidRunState(s string) bool {
	switch s {
	case RunStateQueued, RunStateRunning, RunStateParked, RunStateDone, RunStateBlocked, RunStateNeedsTJ:
		return true
	default:
		return false
	}
}

// IsTerminalRunState reports whether s is a terminal run state.
func IsTerminalRunState(s string) bool {
	return s == RunStateDone || s == RunStateBlocked || s == RunStateNeedsTJ
}

// IsValidJobVerb reports whether verb is a recognized coordinator job verb.
func IsValidJobVerb(verb string) bool {
	switch verb {
	case JobVerbMerge, JobVerbDispatch, JobVerbClose, JobVerbHold,
		JobVerbResume, JobVerbStatus, JobVerbStop, JobVerbAnswer:
		return true
	default:
		return false
	}
}

// RunResult is the typed terminal outcome attached to a finished delegation.
type RunResult struct {
	Outcome        string            `json:"outcome"`
	Summary        string            `json:"summary"`
	Beads          []string          `json:"beads,omitempty"`
	Changes        []RunChange       `json:"changes,omitempty"`
	Artifacts      []RunArtifact     `json:"artifacts,omitempty"`
	OpenDecisions  []string          `json:"open_decisions,omitempty"`
	NothingChanged bool              `json:"nothing_changed,omitempty"`
	Next           []string          `json:"next,omitempty"`
	Error          string            `json:"error,omitempty"`
	Verified       []RunVerification `json:"verified,omitempty"`
}

// RunChange describes one external change asserted by a run replier.
type RunChange struct {
	Kind   string `json:"kind"`
	URL    string `json:"url,omitempty"`
	State  string `json:"state,omitempty"`
	Head   string `json:"head,omitempty"`
	Source string `json:"source"`
}

// RunArtifact describes a file artifact produced by a run.
type RunArtifact struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256,omitempty"`
}

// RunVerification records checker confirmation of a RunResult field.
type RunVerification struct {
	Field string    `json:"field"`
	By    string    `json:"by"`
	At    time.Time `json:"at"`
}

// CloneRunResult returns a deep copy of r (or nil if r is nil).
func CloneRunResult(r *RunResult) *RunResult {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Beads = slices.Clone(r.Beads)
	cp.Changes = slices.Clone(r.Changes)
	cp.Artifacts = slices.Clone(r.Artifacts)
	cp.OpenDecisions = slices.Clone(r.OpenDecisions)
	cp.Next = slices.Clone(r.Next)
	cp.Verified = slices.Clone(r.Verified)
	return &cp
}

// DelegationSpec is the immutable specification persisted in delegations/<id>/spec.json.
type DelegationSpec struct {
	Version   int        `json:"version"`
	ID        string     `json:"id"`
	Key       string     `json:"key,omitempty"`
	Goal      string     `json:"goal"`
	Bead      string     `json:"bead,omitempty"`
	CreatedBy string     `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	Deadline  *time.Time `json:"deadline,omitempty"`
}

// DelegationEvent is one append-only transition, notified marker, or amend
// record in delegations/<id>/events.jsonl.
type DelegationEvent struct {
	At       time.Time  `json:"at"`
	State    string     `json:"state,omitempty"`
	Canceled bool       `json:"canceled,omitempty"`
	Notified bool       `json:"notified,omitempty"`
	Amended  bool       `json:"amended,omitempty"`
	Summary  string     `json:"summary,omitempty"`
	Beads    []string   `json:"beads,omitempty"`
	Error    string     `json:"error,omitempty"`
	By       string     `json:"by,omitempty"`
	Result   *RunResult `json:"result,omitempty"`
}

// DelegationRequest carries inputs to create a new delegation.
type DelegationRequest struct {
	Key       string
	Goal      string
	Bead      string
	CreatedBy string
	Deadline  *time.Time
}

// DelegationReply finishes a delegation with a terminal state and optional typed result.
type DelegationReply struct {
	State   string
	Summary string
	Beads   []string
	Error   string
	By      string
	Result  *RunResult
}

// DelegationAmend patches fields on a finished delegation's RunResult.
type DelegationAmend struct {
	Patch    map[string]json.RawMessage
	By       string
	Validate func(RunResult) error
}

// Delegation is the materialized view folded from DelegationSpec and events.
type Delegation struct {
	ID         string            `json:"id"`
	Key        string            `json:"key,omitempty"`
	Goal       string            `json:"goal"`
	Bead       string            `json:"bead,omitempty"`
	CreatedBy  string            `json:"created_by"`
	CreatedAt  time.Time         `json:"created_at"`
	Deadline   *time.Time        `json:"deadline,omitempty"`
	State      string            `json:"state"`
	Terminal   bool              `json:"terminal"`
	Canceled   bool              `json:"canceled,omitempty"`
	Summary    string            `json:"summary,omitempty"`
	Beads      []string          `json:"beads,omitempty"`
	Error      string            `json:"error,omitempty"`
	Result     *RunResult        `json:"result,omitempty"`
	UpdatedAt  time.Time         `json:"updated_at"`
	FinishedAt *time.Time        `json:"finished_at,omitempty"`
	Notified   bool              `json:"notified,omitempty"`
	Deduped    bool              `json:"deduped,omitempty"`
	Events     []DelegationEvent `json:"events,omitempty"`
}

// DelegationRequestDigest hashes (goal, bead) canonically to bind an idempotency key.
func DelegationRequestDigest(goal, bead string) (string, error) {
	return CanonicalSHA256(struct {
		Goal string `json:"goal"`
		Bead string `json:"bead"`
	}{Goal: goal, Bead: bead})
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// FoldDelegation derives the materialized Delegation state from its immutable
// spec and append-only events. Transitions after a terminal state are ignored.
func FoldDelegation(spec DelegationSpec, events []DelegationEvent) Delegation {
	d := Delegation{
		ID:        spec.ID,
		Key:       spec.Key,
		Goal:      spec.Goal,
		Bead:      spec.Bead,
		CreatedBy: spec.CreatedBy,
		CreatedAt: spec.CreatedAt,
		Deadline:  utcTimePtr(spec.Deadline),
		State:     RunStateQueued,
		UpdatedAt: spec.CreatedAt,
		Events:    events,
	}
	for _, e := range events {
		if e.State == "" {
			switch {
			case e.Amended:
				if !d.Terminal || d.Canceled || e.Result == nil || e.Result.Outcome != d.State {
					continue
				}
				r := CloneRunResult(e.Result)
				d.Result, d.Summary, d.Beads, d.Error = r, r.Summary, slices.Clone(r.Beads), r.Error
				if !e.At.IsZero() {
					d.UpdatedAt = e.At
				}
			case e.Notified && d.Terminal:
				d.Notified = true
			}
			continue
		}
		if d.Terminal {
			continue
		}
		d.State = e.State
		if !e.At.IsZero() {
			d.UpdatedAt = e.At
		}
		if e.Summary != "" {
			d.Summary = e.Summary
		}
		if len(e.Beads) > 0 {
			d.Beads = slices.Clone(e.Beads)
		}
		d.Error = e.Error
		if IsTerminalRunState(e.State) {
			d.Terminal = true
			d.Canceled = e.Canceled && e.State == RunStateBlocked
			at := e.At
			d.FinishedAt = &at
			if e.Result != nil && e.Result.Outcome == e.State && !d.Canceled {
				d.Result = CloneRunResult(e.Result)
			}
		}
	}
	return d
}

// JobRequest is the normalized immutable coordinator request carried by a job.
type JobRequest struct {
	Verb     string `json:"verb"`
	Target   string `json:"target,omitempty"`
	Choice   string `json:"choice,omitempty"`
	FreeText string `json:"free_text,omitempty"`
	Why      string `json:"why,omitempty"`
	Expect   string `json:"expect,omitempty"`
	Class    int    `json:"class"`
	By       string `json:"by"`
}

// JobSpec is stored immutably at jobs/<id>/job.json.
type JobSpec struct {
	Version   int        `json:"version"`
	ID        string     `json:"id"`
	Key       string     `json:"key"`
	Request   JobRequest `json:"request"`
	CreatedAt time.Time  `json:"created_at"`
}

// JobRequestDigest computes the canonical SHA-256 hex digest of a JobRequest.
func JobRequestDigest(r JobRequest) (string, error) {
	return CanonicalSHA256(r)
}

// JobSpecDigest hashes (version, key, request) canonically, excluding CreatedAt
// and ID, matching job.go's content-addressed job ID derivation.
func JobSpecDigest(s JobSpec) (string, error) {
	return CanonicalSHA256(struct {
		Version int        `json:"version"`
		Key     string     `json:"key"`
		Request JobRequest `json:"request"`
	}{
		Version: s.Version,
		Key:     s.Key,
		Request: s.Request,
	})
}

// JobEvent is one append-only line in jobs/<id>/events.jsonl.
type JobEvent struct {
	At           time.Time `json:"at"`
	Kind         string    `json:"kind"`
	Attempt      int       `json:"attempt,omitempty"`
	Bead         string    `json:"bead,omitempty"`
	BeadStatus   string    `json:"bead_status,omitempty"`
	PR           string    `json:"pr,omitempty"`
	PRState      string    `json:"pr_state,omitempty"`
	Checks       string    `json:"checks,omitempty"`
	Head         string    `json:"head,omitempty"`
	Class        int       `json:"class"`
	Level        int       `json:"level"`
	TargetKind   string    `json:"target_kind,omitempty"`
	TargetHash   string    `json:"target_hash,omitempty"`
	EffectiveBy  string    `json:"effective_by,omitempty"`
	Result       string    `json:"result,omitempty"`
	AuditNote    string    `json:"audit_note,omitempty"`
	Summary      string    `json:"summary,omitempty"`
	Why          string    `json:"why,omitempty"`
	By           string    `json:"by,omitempty"`
	AnswerChoice int       `json:"answer_choice,omitempty"`
}

// QMStatus is the structured terminal status block attached to finished jobs.
type QMStatus struct {
	Req        string `json:"req"`
	State      string `json:"state"`
	Bead       string `json:"bead"`
	BeadStatus string `json:"bead_status,omitempty"`
	PR         string `json:"pr,omitempty"`
	PRState    string `json:"pr_state,omitempty"`
	Checks     string `json:"checks,omitempty"`
	Head       string `json:"head,omitempty"`
	Class      *int   `json:"class,omitempty"`
	Job        string `json:"job"`
}

// JobView is the materialized job state folded from JobSpec and JobEvents.
type JobView struct {
	Job         string     `json:"job"`
	Key         string     `json:"key"`
	State       string     `json:"state"`
	Canceled    bool       `json:"canceled,omitempty"`
	Terminal    bool       `json:"terminal"`
	Deduped     bool       `json:"deduped,omitempty"`
	Verb        string     `json:"verb"`
	Target      string     `json:"target,omitempty"`
	Choice      string     `json:"choice,omitempty"`
	FreeText    string     `json:"free_text,omitempty"`
	Why         string     `json:"why,omitempty"`
	RequestWhy  string     `json:"request_why,omitempty"`
	By          string     `json:"by"`
	EffectiveBy string     `json:"effective_by,omitempty"`
	Bead        string     `json:"bead,omitempty"`
	BeadStatus  string     `json:"bead_status,omitempty"`
	PR          string     `json:"pr,omitempty"`
	PRState     string     `json:"pr_state,omitempty"`
	Checks      string     `json:"checks,omitempty"`
	Head        string     `json:"head,omitempty"`
	Class       int        `json:"class"`
	Level       int        `json:"level"`
	Attempts    int        `json:"attempts,omitempty"`
	TargetKind  string     `json:"target_kind,omitempty"`
	TargetHash  string     `json:"target_hash,omitempty"`
	ParkHash    string     `json:"park_hash,omitempty"`
	ParkReason  string     `json:"park_reason,omitempty"`
	ParkedAt    *time.Time `json:"parked_at,omitempty"`
	AuditNote   string     `json:"audit_note,omitempty"`
	Summary     string     `json:"summary,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	Age         string     `json:"age,omitempty"`
	ParkedAge   string     `json:"parked_age,omitempty"`
	QMStatus    *QMStatus  `json:"qm_status,omitempty"`
}

// JobClaim records an atomic answer claim binding (kind, bead, hash) to one job.
type JobClaim struct {
	Kind  string    `json:"kind"`
	Bead  string    `json:"bead"`
	Hash  string    `json:"hash"`
	JobID string    `json:"job_id"`
	At    time.Time `json:"at"`
}

// TaskHold records an active coordinator hold on a task.
type TaskHold struct {
	Bead  string    `json:"bead"`
	JobID string    `json:"job_id"`
	By    string    `json:"by"`
	Why   string    `json:"why,omitempty"`
	At    time.Time `json:"at"`
}

// IdempotencyKeyRecord binds a client idempotency key in a family to its
// request digest and cached response payload.
type IdempotencyKeyRecord struct {
	V             int             `json:"v"`
	Family        string          `json:"family"`
	Key           string          `json:"key"`
	RequestDigest string          `json:"request_digest"`
	ID            string          `json:"id,omitempty"`
	State         string          `json:"state"`
	Result        json.RawMessage `json:"result,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	DoneAt        *time.Time      `json:"done_at,omitempty"`
}

func qmStatusToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "-"
	}
	s = strings.Join(strings.Fields(s), "_")
	if s == "" {
		return "-"
	}
	return s
}

// BuildQMStatus builds the terminal status block for a completed JobView.
func BuildQMStatus(v JobView) QMStatus {
	st := QMStatus{
		Req:   qmStatusToken(v.Key),
		State: qmStatusToken(v.State),
		Bead:  qmStatusToken(v.Bead),
		Job:   qmStatusToken(v.Job),
	}
	if v.BeadStatus != "" {
		st.BeadStatus = qmStatusToken(v.BeadStatus)
	}
	if v.PR != "" {
		st.PR = qmStatusToken(v.PR)
	}
	if v.PRState != "" {
		st.PRState = qmStatusToken(v.PRState)
	}
	if v.Checks != "" {
		st.Checks = qmStatusToken(v.Checks)
	}
	if v.Head != "" {
		st.Head = qmStatusToken(v.Head)
	}
	if v.Class >= 0 {
		c := v.Class
		st.Class = &c
	}
	return st
}

// ReconstructJob folds JobSpec and JobEvents into a materialized JobView.
func ReconstructJob(spec JobSpec, events []JobEvent) JobView {
	v := JobView{
		Job:         spec.ID,
		Key:         spec.Key,
		State:       RunStateQueued,
		Verb:        spec.Request.Verb,
		Target:      spec.Request.Target,
		Choice:      spec.Request.Choice,
		FreeText:    spec.Request.FreeText,
		RequestWhy:  spec.Request.Why,
		By:          spec.Request.By,
		EffectiveBy: spec.Request.By,
		Class:       -1,
		Level:       -1,
		CreatedAt:   spec.CreatedAt,
		UpdatedAt:   spec.CreatedAt,
	}
	if ValidTaskID(spec.Request.Target) {
		v.Bead = spec.Request.Target
	}
	for _, e := range events {
		if !e.At.IsZero() {
			v.UpdatedAt = e.At
		}
		if e.Bead != "" {
			v.Bead = e.Bead
		}
		if e.BeadStatus != "" {
			v.BeadStatus = e.BeadStatus
		}
		if e.PR != "" {
			v.PR = e.PR
		}
		if e.PRState != "" {
			v.PRState = e.PRState
		}
		if e.Checks != "" {
			v.Checks = e.Checks
		}
		if e.Head != "" {
			v.Head = e.Head
		}
		if e.Class >= 0 {
			v.Class = e.Class
		}
		if e.Level >= 0 {
			v.Level = e.Level
		}
		if e.TargetKind != "" {
			v.TargetKind = e.TargetKind
		}
		if e.TargetHash != "" {
			v.TargetHash = e.TargetHash
		}
		if e.EffectiveBy != "" {
			v.EffectiveBy = e.EffectiveBy
		}
		if e.AuditNote != "" {
			v.AuditNote = e.AuditNote
		}
		if e.Summary != "" {
			v.Summary = e.Summary
		}
		switch e.Kind {
		case JobEventQueued:
			v.State = RunStateQueued
		case JobEventClaimed:
			v.State = RunStateRunning
		case JobEventIntent:
			v.State = RunStateRunning
			if e.Attempt > v.Attempts {
				v.Attempts = e.Attempt
			}
		case JobEventOutcome:
			if e.Why != "" {
				v.Why = e.Why
			}
		case JobEventParked:
			v.State = RunStateParked
			at := e.At
			v.ParkedAt = &at
			v.ParkHash = e.TargetHash
			v.ParkReason = e.Why
			v.Why = e.Why
		case JobEventAnswerApplied:
			v.State = RunStateRunning
			if e.EffectiveBy != "" {
				v.EffectiveBy = e.EffectiveBy
			}
			v.Why = ""
		case JobEventDone:
			v.State = RunStateDone
			v.Terminal = true
			at := e.At
			v.FinishedAt = &at
			v.Why = ""
		case JobEventBlocked:
			v.State = RunStateBlocked
			v.Terminal = true
			at := e.At
			v.FinishedAt = &at
			v.Why = e.Why
		case JobEventNeedsTJ:
			v.State = RunStateNeedsTJ
			v.Terminal = true
			at := e.At
			v.FinishedAt = &at
			v.Why = e.Why
		case JobEventCanceled:
			v.State = RunStateBlocked
			v.Terminal = true
			v.Canceled = true
			at := e.At
			v.FinishedAt = &at
			v.Why = e.Why
		}
	}
	if v.Terminal {
		st := BuildQMStatus(v)
		v.QMStatus = &st
	}
	return v
}

// RunStore persists delegations, async coordinator jobs, answer claims, task
// holds, and protocol idempotency keys.
type RunStore interface {
	CreateDelegation(ctx context.Context, req DelegationRequest, now time.Time) (Delegation, error)
	GetDelegation(ctx context.Context, id string) (Delegation, error)
	ListDelegations(ctx context.Context, activeOnly bool) ([]Delegation, error)
	AppendDelegationEvent(ctx context.Context, id string, ev DelegationEvent) (Delegation, error)
	TransitionDelegation(ctx context.Context, id, fromState, toState, summary, by string, now time.Time) (Delegation, bool, error)
	ReplyDelegation(ctx context.Context, id string, reply DelegationReply, now time.Time) (Delegation, error)
	CancelDelegation(ctx context.Context, id, reason, by string, now time.Time) (Delegation, error)
	MarkDelegationNotified(ctx context.Context, id string, now time.Time) (Delegation, error)
	AmendDelegation(ctx context.Context, id string, amend DelegationAmend, now time.Time) (Delegation, error)

	CreateJob(ctx context.Context, spec JobSpec) (JobView, bool, error)
	GetJob(ctx context.Context, idOrPrefix string) (JobSpec, []JobEvent, JobView, error)
	ListJobs(ctx context.Context) ([]JobView, error)
	AppendJobEvent(ctx context.Context, spec JobSpec, ev JobEvent) error

	ClaimJobAnswer(ctx context.Context, kind, taskID, hash, jobID string, now time.Time) (owner string, claimed bool, err error)
	GetTaskHold(ctx context.Context, taskID string) (TaskHold, bool, error)
	SetTaskHold(ctx context.Context, hold TaskHold) error
	ClearTaskHold(ctx context.Context, taskID string) (bool, error)
	ListTaskHolds(ctx context.Context) ([]TaskHold, error)

	GetIdempotencyKey(ctx context.Context, family, key string) (*IdempotencyKeyRecord, error)
	PutIdempotencyKey(ctx context.Context, rec IdempotencyKeyRecord) error
	DeleteIdempotencyKey(ctx context.Context, family, key string) error
}
