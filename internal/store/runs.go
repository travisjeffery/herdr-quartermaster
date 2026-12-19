package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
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
	Tasks          []string          `json:"beads,omitempty"` // compat: phase B (#434)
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
	cp.Tasks = slices.Clone(r.Tasks)
	cp.Changes = slices.Clone(r.Changes)
	cp.Artifacts = slices.Clone(r.Artifacts)
	cp.OpenDecisions = slices.Clone(r.OpenDecisions)
	cp.Next = slices.Clone(r.Next)
	cp.Verified = slices.Clone(r.Verified)
	return &cp
}

const (
	runResultMaxItems       = 100
	runResultMaxBytes       = 64 << 10
	runResultMaxTextRunes   = 4000
	runResultSourceAsserted = "asserted"
	runFloorVerified        = "verified"
)

var (
	runResultSHA256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	runResultFields   = []string{
		"outcome", "summary", tasksKey, "changes", "artifacts",
		"open_decisions", "nothing_changed", "next", "error", "verified",
	}
)

// DelegationResult returns a finished delegation's typed RunResult, or
// synthesizes one from its legacy prose summary, tasks, and error fields.
func DelegationResult(d Delegation) RunResult {
	if d.Result != nil {
		return *CloneRunResult(d.Result)
	}
	return RunResult{
		Outcome: d.State,
		Summary: d.Summary,
		Tasks:   slices.Clone(d.Tasks),
		Error:   d.Error,
	}
}

func runQuote(s string) string {
	if r := []rune(s); len(r) > 64 {
		return strconv.Quote(string(r[:64])) + "..."
	}
	return strconv.Quote(s)
}

func runResultText(field, s string, maxRunes int) (string, error) {
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", NewCodedError("invalid_request", ErrInvalidInput, false,
			map[string]any{"field": field}, "%s must be valid UTF-8 text without NUL bytes", field)
	}
	if maxRunes > 0 && utf8.RuneCountInString(s) > maxRunes {
		return "", NewCodedError("invalid_request", ErrInvalidInput, false,
			map[string]any{"field": field, "max": maxRunes}, "%s exceeds %d characters", field, maxRunes)
	}
	return s, nil
}

func runResultLine(field, s string, maxRunes int) (string, error) {
	if _, err := runResultText(field, s, 0); err != nil {
		return "", err
	}
	return runResultText(field, OneLine(s), maxRunes)
}

// NormalizeRunResult validates and normalizes r into its canonical stored form
// matching root runresult.go:normalizeRunResult.
func NormalizeRunResult(r RunResult) (RunResult, error) {
	out := RunResult{NothingChanged: r.NothingChanged}
	out.Outcome = strings.ToLower(strings.TrimSpace(r.Outcome))
	if !IsTerminalRunState(out.Outcome) {
		return RunResult{}, NewCodedError("invalid_request", ErrInvalidInput, false,
			map[string]any{"field": "outcome", "allowed": []string{RunStateDone, RunStateBlocked, RunStateNeedsTJ}},
			"outcome %s is not done, blocked or needs_tj", runQuote(r.Outcome))
	}
	var err error
	if out.Summary, err = runResultText("summary", strings.TrimSpace(r.Summary), runResultMaxTextRunes); err != nil {
		return RunResult{}, err
	}
	if out.Error, err = runResultText("error", strings.TrimSpace(r.Error), runResultMaxTextRunes); err != nil {
		return RunResult{}, err
	}
	for _, list := range []struct {
		field string
		n     int
	}{
		{tasksKey, len(r.Tasks)},
		{"changes", len(r.Changes)},
		{"artifacts", len(r.Artifacts)},
		{"open_decisions", len(r.OpenDecisions)},
		{"next", len(r.Next)},
		{"verified", len(r.Verified)},
	} {
		if list.n > runResultMaxItems {
			return RunResult{}, NewCodedError("invalid_request", ErrInvalidInput, false,
				map[string]any{"field": list.field, "max": runResultMaxItems},
				"%s lists %d items; the maximum is %d", list.field, list.n, runResultMaxItems)
		}
	}
	for _, b := range r.Tasks {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if !ValidTaskID(b) {
			return RunResult{}, NewCodedError("invalid_request", ErrInvalidInput, false,
				map[string]any{"field": tasksKey}, "invalid task id %s", runQuote(b))
		}
		if !slices.Contains(out.Tasks, b) {
			out.Tasks = append(out.Tasks, b)
		}
	}
	for i, c := range r.Changes {
		at := func(f string) string { return fmt.Sprintf("changes[%d].%s", i, f) }
		var n RunChange
		if n.Kind, err = runResultLine(at("kind"), c.Kind, 64); err != nil {
			return RunResult{}, err
		}
		if n.Kind == "" {
			return RunResult{}, NewCodedError("invalid_request", ErrInvalidInput, false,
				map[string]any{"field": at("kind")}, "%s is required", at("kind"))
		}
		if n.URL, err = runResultLine(at("url"), c.URL, 2048); err != nil {
			return RunResult{}, err
		}
		if n.State, err = runResultLine(at("state"), c.State, 64); err != nil {
			return RunResult{}, err
		}
		if n.Head, err = runResultLine(at("head"), c.Head, 128); err != nil {
			return RunResult{}, err
		}
		switch src := strings.ToLower(strings.TrimSpace(c.Source)); src {
		case "", runResultSourceAsserted:
			n.Source = runResultSourceAsserted
		default:
			return RunResult{}, NewCodedError("invalid_request", ErrInvalidInput, false,
				map[string]any{"field": at("source"), "allowed": []string{runResultSourceAsserted}},
				"%s is %s: source must be %q", at("source"), runQuote(c.Source), runResultSourceAsserted)
		}
		out.Changes = append(out.Changes, n)
	}
	for i, a := range r.Artifacts {
		at := func(f string) string { return fmt.Sprintf("artifacts[%d].%s", i, f) }
		var n RunArtifact
		if n.Path, err = runResultLine(at("path"), a.Path, 1024); err != nil {
			return RunResult{}, err
		}
		if n.Path == "" {
			return RunResult{}, NewCodedError("invalid_request", ErrInvalidInput, false,
				map[string]any{"field": at("path")}, "%s is required", at("path"))
		}
		n.SHA256 = strings.ToLower(strings.TrimSpace(a.SHA256))
		if n.SHA256 != "" && !runResultSHA256RE.MatchString(n.SHA256) {
			return RunResult{}, NewCodedError("invalid_request", ErrInvalidInput, false,
				map[string]any{"field": at("sha256")}, "%s is not 64 hex characters", at("sha256"))
		}
		out.Artifacts = append(out.Artifacts, n)
	}
	for i, s := range r.OpenDecisions {
		field := fmt.Sprintf("open_decisions[%d]", i)
		if s, err = runResultLine(field, s, 200); err != nil {
			return RunResult{}, err
		}
		if s != "" && !slices.Contains(out.OpenDecisions, s) {
			out.OpenDecisions = append(out.OpenDecisions, s)
		}
	}
	for i, s := range r.Next {
		if s, err = runResultText(fmt.Sprintf("next[%d]", i), strings.TrimSpace(s), 1000); err != nil {
			return RunResult{}, err
		}
		if s != "" {
			out.Next = append(out.Next, s)
		}
	}
	for i, v := range r.Verified {
		field := fmt.Sprintf("verified[%d]", i)
		var n RunVerification
		if n.Field, err = runResultLine(field+".field", v.Field, 200); err != nil {
			return RunResult{}, err
		}
		if n.By, err = runResultLine(field+".by", v.By, 64); err != nil {
			return RunResult{}, err
		}
		if n.Field == "" || n.By == "" || v.At.IsZero() {
			return RunResult{}, NewCodedError("invalid_request", ErrInvalidInput, false,
				map[string]any{"field": field}, "%s needs field, by and at", field)
		}
		n.At = v.At.UTC()
		out.Verified = append(out.Verified, n)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return RunResult{}, err
	}
	if len(b) > runResultMaxBytes {
		return RunResult{}, NewCodedError("invalid_request", ErrInvalidInput, false,
			map[string]any{"field": "result", "max_bytes": runResultMaxBytes},
			"result is %d bytes of JSON; the maximum is %d", len(b), runResultMaxBytes)
	}
	return out, nil
}

func runResultFieldMap(r RunResult) (map[string]json.RawMessage, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		var x any
		if err := json.Unmarshal(v, &x); err != nil {
			return nil, err
		}
		c, err := CanonicalJSON(x)
		if err != nil {
			return nil, err
		}
		out[k] = c
	}
	return out, nil
}

// RunResultEqual reports whether a and b are field-for-field canonically equal.
func RunResultEqual(a, b RunResult) bool {
	ma, err1 := runResultFieldMap(a)
	mb, err2 := runResultFieldMap(b)
	if err1 != nil || err2 != nil || len(ma) != len(mb) {
		return false
	}
	for k, v := range ma {
		if !bytes.Equal(v, mb[k]) {
			return false
		}
	}
	return true
}

// AmendRunResult applies patch onto base, refusing any patch naming "verified",
// normalizing the result, computing the changed top-level fields, and stripping
// any Verified entries whose top-level field changed (matching runresult.go:amendRunResult).
func AmendRunResult(base RunResult, patch map[string]json.RawMessage) (RunResult, []string, error) {
	compatjson.ToNewInMap(patch, compatjson.PairsOf[RunResult]()...) // a patch may name either; the changed list names the new field
	if _, ok := patch["verified"]; ok {
		return RunResult{}, nil, NewCodedError("invalid_result", ErrInvalidInput, false,
			map[string]any{"floor": runFloorVerified, "floors": []string{runFloorVerified}, "field": "verified"},
			"verified is written only by the ticker and the verifier, never by the replier: leave it out")
	}
	if nb, err := NormalizeRunResult(base); err == nil {
		base = nb
	}
	before, err := runResultFieldMap(base)
	if err != nil {
		return RunResult{}, nil, err
	}
	m := make(map[string]json.RawMessage, len(before))
	for k, v := range before {
		m[k] = v
	}
	for k, v := range patch {
		if !slices.Contains(runResultFields, k) {
			continue
		}
		if string(bytes.TrimSpace(v)) == "null" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	mb, err := json.Marshal(m)
	if err != nil {
		return RunResult{}, nil, err
	}
	var merged RunResult
	if err := json.Unmarshal(mb, &merged); err != nil {
		return RunResult{}, nil, NewCodedError("invalid_request", ErrInvalidInput, false, nil,
			"amend does not match the result schema: %v", err)
	}
	if merged, err = NormalizeRunResult(merged); err != nil {
		return RunResult{}, nil, err
	}
	after, err := runResultFieldMap(merged)
	if err != nil {
		return RunResult{}, nil, err
	}
	var changed []string
	for _, f := range runResultFields {
		if !bytes.Equal(before[f], after[f]) {
			changed = append(changed, f)
		}
	}
	if n := len(merged.Verified); n > 0 && len(changed) > 0 {
		merged.Verified = slices.DeleteFunc(merged.Verified, func(v RunVerification) bool {
			top, _, _ := strings.Cut(v.Field, ".")
			top, _, _ = strings.Cut(top, "[")
			if n := compatjson.NewKey(top); n != "" {
				top = n // a confirmation stored before B2 names the old field
			}
			return slices.Contains(changed, top)
		})
		if len(merged.Verified) == 0 {
			merged.Verified = nil
		}
		if len(merged.Verified) != n {
			changed = append(changed, "verified")
		}
	}
	return merged, changed, nil
}

// DelegationSpec is the immutable specification persisted in delegations/<id>/spec.json.
type DelegationSpec struct {
	Version   int        `json:"version"`
	ID        string     `json:"id"`
	Key       string     `json:"key,omitempty"`
	Goal      string     `json:"goal"`
	Task      string     `json:"bead,omitempty"` // compat: phase B (#434)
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
	Tasks    []string   `json:"beads,omitempty"` // compat: phase B (#434)
	Error    string     `json:"error,omitempty"`
	By       string     `json:"by,omitempty"`
	Result   *RunResult `json:"result,omitempty"`
}

// DelegationRequest carries inputs to create a new delegation.
type DelegationRequest struct {
	Key       string
	Goal      string
	Task      string
	CreatedBy string
	Deadline  *time.Time
}

// DelegationReply finishes a delegation with a terminal state and optional typed result.
type DelegationReply struct {
	State   string
	Summary string
	Tasks   []string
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
	Task       string            `json:"bead,omitempty"` // compat: phase B (#434)
	CreatedBy  string            `json:"created_by"`
	CreatedAt  time.Time         `json:"created_at"`
	Deadline   *time.Time        `json:"deadline,omitempty"`
	State      string            `json:"state"`
	Terminal   bool              `json:"terminal"`
	Canceled   bool              `json:"canceled,omitempty"`
	Summary    string            `json:"summary,omitempty"`
	Tasks      []string          `json:"beads,omitempty"` // compat: phase B (#434)
	Error      string            `json:"error,omitempty"`
	Result     *RunResult        `json:"result,omitempty"`
	UpdatedAt  time.Time         `json:"updated_at"`
	FinishedAt *time.Time        `json:"finished_at,omitempty"`
	Notified   bool              `json:"notified,omitempty"`
	Deduped    bool              `json:"deduped,omitempty"`
	Events     []DelegationEvent `json:"events,omitempty"`
}

// DelegationRequestDigest hashes (goal, task) canonically to bind an idempotency key.
func DelegationRequestDigest(goal, task string) (string, error) {
	return CanonicalSHA256(struct {
		Goal string `json:"goal"`
		Task string `json:"bead"` // compat: phase B (#434)
	}{Goal: goal, Task: task})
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
		Task:      spec.Task,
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
				d.Result, d.Summary, d.Tasks, d.Error = r, r.Summary, slices.Clone(r.Tasks), r.Error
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
		if len(e.Tasks) > 0 {
			d.Tasks = slices.Clone(e.Tasks)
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
	Task         string    `json:"bead,omitempty"`        // compat: phase B (#434)
	TaskStatus   string    `json:"bead_status,omitempty"` // compat: phase B (#434)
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
	Task       string `json:"bead"`                  // compat: phase B (#434)
	TaskStatus string `json:"bead_status,omitempty"` // compat: phase B (#434)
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
	Task        string     `json:"bead,omitempty"`        // compat: phase B (#434)
	TaskStatus  string     `json:"bead_status,omitempty"` // compat: phase B (#434)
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

// JobClaim records an atomic answer claim binding (kind, task, hash) to one job.
type JobClaim struct {
	Kind  string    `json:"kind"`
	Task  string    `json:"bead"` // compat: phase B (#434)
	Hash  string    `json:"hash"`
	JobID string    `json:"job_id"`
	At    time.Time `json:"at"`
}

// TaskHold records an active coordinator hold on a task.
type TaskHold struct {
	Task  string    `json:"bead"` // compat: phase B (#434)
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
		Task:  qmStatusToken(v.Task),
		Job:   qmStatusToken(v.Job),
	}
	if v.TaskStatus != "" {
		st.TaskStatus = qmStatusToken(v.TaskStatus)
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
		v.Task = spec.Request.Target
	}
	for _, e := range events {
		if !e.At.IsZero() {
			v.UpdatedAt = e.At
		}
		if e.Task != "" {
			v.Task = e.Task
		}
		if e.TaskStatus != "" {
			v.TaskStatus = e.TaskStatus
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
	AmendDelegation(ctx context.Context, id string, amend DelegationAmend, now time.Time) (Delegation, []string, error)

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
