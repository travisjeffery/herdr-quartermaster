package legacy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *RunStore implements store.RunStore.
var _ store.RunStore = (*RunStore)(nil)

const (
	delegationMaxGoalRunes = 8000
	delegationMaxTextRunes = 4000
	delegationMaxByRunes   = 64
)

// RunStore wraps the legacy delegations/, jobs/, and keys/ state-dir stores.
type RunStore struct {
	s *Store
}

// ---------------------------------------------------------------------------
// Delegations

func (r *RunStore) delegationsDir() string { return filepath.Join(r.s.cfg.StateDir, "delegations") }
func (r *RunStore) delegationsLockPath() string {
	return filepath.Join(r.delegationsDir(), "delegations.lock")
}
func (r *RunStore) delegationKeysDir() string      { return filepath.Join(r.delegationsDir(), "keys") }
func (r *RunStore) delegationDir(id string) string { return filepath.Join(r.delegationsDir(), id) }
func (r *RunStore) delegationSpecPath(id string) string {
	return filepath.Join(r.delegationDir(id), "spec.json")
}
func (r *RunStore) delegationEventsPath(id string) string {
	return filepath.Join(r.delegationDir(id), "events.jsonl")
}

type delegationKeyRecord struct {
	Key           string    `json:"key"`
	ID            string    `json:"id"`
	RequestDigest string    `json:"request_digest"`
	CreatedAt     time.Time `json:"created_at"`
}

func validDelegationID(id string) error {
	if !store.DelegationIDRE.MatchString(id) {
		return fmt.Errorf("%w: invalid delegation id %q (want dlg-<12 hex>)", store.ErrInvalidInput, id)
	}
	return nil
}

func (r *RunStore) delegationKeyPath(key string) (string, error) {
	if !store.DelegationKeyRE.MatchString(key) || strings.Contains(key, "..") {
		return "", fmt.Errorf("%w: invalid idempotency key %q", store.ErrInvalidInput, key)
	}
	return filepath.Join(r.delegationKeysDir(), store.SHA256Hex([]byte(key))+".json"), nil
}

func (r *RunStore) withDelegationStoreLock(fn func() error) error {
	return withFlock(r.delegationsDir(), r.delegationsLockPath(), fn)
}

func (r *RunStore) withDelegationLock(id string, fn func() error) error {
	if err := validDelegationID(id); err != nil {
		return err
	}
	if _, err := os.Stat(r.delegationSpecPath(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s", store.ErrDelegationNotFound, id)
		}
		return err
	}
	return withFlock(r.delegationDir(id), filepath.Join(r.delegationDir(id), "lock"), fn)
}

func normalizeDelegationRequest(req store.DelegationRequest) (store.DelegationRequest, error) {
	req.Key = strings.TrimSpace(req.Key)
	req.Bead = strings.TrimSpace(req.Bead)
	req.Goal = strings.TrimSpace(req.Goal)
	req.CreatedBy = store.OneLine(req.CreatedBy)
	if req.Goal == "" {
		return req, fmt.Errorf("%w: goal is required", store.ErrInvalidInput)
	}
	if !utf8.ValidString(req.Goal) || strings.ContainsRune(req.Goal, 0) {
		return req, fmt.Errorf("%w: goal must be valid UTF-8 text", store.ErrInvalidInput)
	}
	if n := utf8.RuneCountInString(req.Goal); n > delegationMaxGoalRunes {
		return req, fmt.Errorf("%w: goal exceeds %d characters", store.ErrInvalidInput, delegationMaxGoalRunes)
	}
	if req.Bead != "" && !store.ValidTaskID(req.Bead) {
		return req, fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, req.Bead)
	}
	if req.CreatedBy == "" {
		req.CreatedBy = "desk"
	}
	if utf8.RuneCountInString(req.CreatedBy) > delegationMaxByRunes {
		return req, fmt.Errorf("%w: created_by exceeds %d characters", store.ErrInvalidInput, delegationMaxByRunes)
	}
	return req, nil
}

func (r *RunStore) readDelegationSpec(id string) (store.DelegationSpec, error) {
	if err := validDelegationID(id); err != nil {
		return store.DelegationSpec{}, err
	}
	b, err := os.ReadFile(r.delegationSpecPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return store.DelegationSpec{}, fmt.Errorf("%w: %s", store.ErrDelegationNotFound, id)
	}
	if err != nil {
		return store.DelegationSpec{}, err
	}
	var spec store.DelegationSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return store.DelegationSpec{}, fmt.Errorf("%w: %s/spec.json: %v", store.ErrCorrupt, id, err)
	}
	if spec.Version != store.DelegationSchemaVersion {
		return store.DelegationSpec{}, fmt.Errorf("%w: %s/spec.json: unsupported version %d", store.ErrCorrupt, id, spec.Version)
	}
	if spec.ID != id {
		return store.DelegationSpec{}, fmt.Errorf("%w: %s/spec.json id mismatch (%s)", store.ErrCorrupt, id, spec.ID)
	}
	return spec, nil
}

func (r *RunStore) readDelegationEvents(id string) ([]store.DelegationEvent, error) {
	f, err := os.Open(r.delegationEventsPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []store.DelegationEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e store.DelegationEvent
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if (e.State != "" && store.IsValidRunState(e.State)) ||
			(e.State == "" && (e.Notified || (e.Amended && e.Result != nil))) {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

func (r *RunStore) CreateDelegation(ctx context.Context, req store.DelegationRequest, now time.Time) (store.Delegation, error) {
	if err := ctx.Err(); err != nil {
		return store.Delegation{}, err
	}
	if err := r.s.checkWritable(); err != nil {
		return store.Delegation{}, err
	}
	req, err := normalizeDelegationRequest(req)
	if err != nil {
		return store.Delegation{}, err
	}
	var keyPath string
	if req.Key != "" {
		if keyPath, err = r.delegationKeyPath(req.Key); err != nil {
			return store.Delegation{}, err
		}
	}
	if now.IsZero() {
		now = r.s.now()
	}
	now = now.UTC()
	digest, err := store.DelegationRequestDigest(req.Goal, req.Bead)
	if err != nil {
		return store.Delegation{}, err
	}

	var out store.Delegation
	err = r.withDelegationStoreLock(func() error {
		var reservedID string
		if req.Key != "" {
			if b, rerr := os.ReadFile(keyPath); rerr == nil {
				var krec delegationKeyRecord
				if json.Unmarshal(b, &krec) != nil || validDelegationID(krec.ID) != nil || krec.Key != req.Key {
					return fmt.Errorf("%w: corrupt key index for %s", store.ErrCorrupt, req.Key)
				}
				if krec.RequestDigest != digest {
					return fmt.Errorf("%w: key %q bound to %s with different goal or bead", store.ErrKeyConflict, req.Key, krec.ID)
				}
				if existing, gerr := r.GetDelegation(ctx, krec.ID); gerr == nil {
					existing.Deduped = true
					out = existing
					return nil
				} else if !errors.Is(gerr, store.ErrDelegationNotFound) {
					return gerr
				}
				reservedID = krec.ID
			} else if !errors.Is(rerr, fs.ErrNotExist) {
				return rerr
			}
		}

		if reservedID == "" {
			for range 16 {
				cand, merr := mintHexTag("dlg", 6)
				if merr != nil {
					return merr
				}
				if _, serr := os.Stat(r.delegationDir(cand)); errors.Is(serr, fs.ErrNotExist) {
					reservedID = cand
					break
				}
			}
			if reservedID == "" {
				return fmt.Errorf("%w: could not allocate unique delegation id", store.ErrUnavailable)
			}
			if req.Key != "" {
				kb, merr := json.MarshalIndent(delegationKeyRecord{
					Key:           req.Key,
					ID:            reservedID,
					RequestDigest: digest,
					CreatedAt:     now,
				}, "", "  ")
				if merr != nil {
					return merr
				}
				if werr := writeAtomicPrivate(keyPath, append(kb, '\n')); werr != nil {
					return werr
				}
			}
		}

		spec := store.DelegationSpec{
			Version:   store.DelegationSchemaVersion,
			ID:        reservedID,
			Key:       req.Key,
			Goal:      req.Goal,
			Bead:      req.Bead,
			CreatedBy: req.CreatedBy,
			CreatedAt: now,
		}
		if req.Deadline != nil && !req.Deadline.IsZero() {
			dl := req.Deadline.UTC()
			spec.Deadline = &dl
		}

		// Atomic directory staging: stage events.jsonl and spec.json in a hidden
		// .tmp-* dir and rename atomically into place so readers never see a
		// spec-less or event-less delegation dir.
		if err := ensurePrivateDir(r.delegationsDir()); err != nil {
			return err
		}
		stageDir, err := os.MkdirTemp(r.delegationsDir(), ".tmp-"+spec.ID+"-")
		if err != nil {
			return err
		}
		published := false
		defer func() {
			if !published {
				_ = os.RemoveAll(stageDir)
			}
		}()
		if err := os.Chmod(stageDir, 0o700); err != nil {
			return err
		}
		ev := store.DelegationEvent{At: spec.CreatedAt, State: store.RunStateQueued, By: spec.CreatedBy}
		evBytes, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if err := writeAtomicPrivate(filepath.Join(stageDir, "events.jsonl"), append(evBytes, '\n')); err != nil {
			return err
		}
		specBytes, err := json.MarshalIndent(spec, "", "  ")
		if err != nil {
			return err
		}
		if err := writeAtomicPrivate(filepath.Join(stageDir, "spec.json"), append(specBytes, '\n')); err != nil {
			return err
		}
		if err := os.Rename(stageDir, r.delegationDir(spec.ID)); err != nil {
			return err
		}
		published = true
		syncDir(r.delegationsDir())
		out = store.FoldDelegation(spec, []store.DelegationEvent{ev})
		return nil
	})
	return out, err
}

func (r *RunStore) GetDelegation(ctx context.Context, id string) (store.Delegation, error) {
	if err := ctx.Err(); err != nil {
		return store.Delegation{}, err
	}
	spec, err := r.readDelegationSpec(strings.TrimSpace(id))
	if err != nil {
		return store.Delegation{}, err
	}
	events, err := r.readDelegationEvents(spec.ID)
	if err != nil {
		return store.Delegation{}, err
	}
	return store.FoldDelegation(spec, events), nil
}

func (r *RunStore) ListDelegations(ctx context.Context, activeOnly bool) ([]store.Delegation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.delegationsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.Delegation
	for _, ent := range entries {
		if !ent.IsDir() || !store.DelegationIDRE.MatchString(ent.Name()) {
			continue
		}
		d, err := r.GetDelegation(ctx, ent.Name())
		if err != nil {
			continue
		}
		if activeOnly && d.Terminal {
			continue
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (r *RunStore) AppendDelegationEvent(ctx context.Context, id string, ev store.DelegationEvent) (store.Delegation, error) {
	if err := ctx.Err(); err != nil {
		return store.Delegation{}, err
	}
	if err := r.s.checkWritable(); err != nil {
		return store.Delegation{}, err
	}
	if ev.At.IsZero() {
		ev.At = r.s.now()
	}
	ev.At = ev.At.UTC()
	var out store.Delegation
	err := r.withDelegationLock(id, func() error {
		if err := appendPrivateJSONL(r.delegationEventsPath(id), ev); err != nil {
			return err
		}
		var gerr error
		out, gerr = r.GetDelegation(ctx, id)
		return gerr
	})
	return out, err
}

func checkDelegationText(field, s string) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("%w: %s must be valid UTF-8 text", store.ErrInvalidInput, field)
	}
	if utf8.RuneCountInString(s) > delegationMaxTextRunes {
		return "", fmt.Errorf("%w: %s exceeds %d characters", store.ErrInvalidInput, field, delegationMaxTextRunes)
	}
	return s, nil
}

func (r *RunStore) TransitionDelegation(ctx context.Context, id, fromState, toState, summary, by string, now time.Time) (store.Delegation, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.Delegation{}, false, err
	}
	if err := r.s.checkWritable(); err != nil {
		return store.Delegation{}, false, err
	}
	if fromState != "" && !store.IsValidRunState(fromState) {
		return store.Delegation{}, false, fmt.Errorf("%w: unknown fromState %q", store.ErrInvalidInput, fromState)
	}
	if toState != store.RunStateRunning && toState != store.RunStateParked {
		return store.Delegation{}, false, fmt.Errorf("%w: cannot transition to %q (want running or parked)", store.ErrInvalidTransition, toState)
	}
	summary, err := checkDelegationText("summary", summary)
	if err != nil {
		return store.Delegation{}, false, err
	}
	if now.IsZero() {
		now = r.s.now()
	}
	var out store.Delegation
	changed := false
	err = r.withDelegationLock(id, func() error {
		cur, err := r.GetDelegation(ctx, id)
		if err != nil {
			return err
		}
		out = cur
		if fromState != "" && cur.State != fromState {
			return nil
		}
		if cur.Terminal {
			return fmt.Errorf("%w: %s is %s", store.ErrTerminal, id, cur.State)
		}
		if cur.State == toState && (summary == "" || summary == cur.Summary) {
			return nil
		}
		ev := store.DelegationEvent{At: now.UTC(), State: toState, Summary: summary, By: store.OneLine(by)}
		if err := appendPrivateJSONL(r.delegationEventsPath(id), ev); err != nil {
			return err
		}
		out, err = r.GetDelegation(ctx, id)
		if err == nil {
			changed = true
		}
		return err
	})
	return out, changed, err
}

func (r *RunStore) ReplyDelegation(ctx context.Context, id string, reply store.DelegationReply, now time.Time) (store.Delegation, error) {
	if err := ctx.Err(); err != nil {
		return store.Delegation{}, err
	}
	if err := r.s.checkWritable(); err != nil {
		return store.Delegation{}, err
	}
	// Typed result: normalize it and take state, summary, beads and error from
	// it (matching root delegations.go replyResult).
	var result *store.RunResult
	if reply.Result != nil {
		res, err := store.NormalizeRunResult(*reply.Result)
		if err != nil {
			return store.Delegation{}, err
		}
		if s := strings.TrimSpace(reply.State); s != "" && s != res.Outcome {
			return store.Delegation{}, fmt.Errorf("%w: reply state %q differs from its result's outcome %q", store.ErrInvalidInput, s, res.Outcome)
		}
		reply.State, reply.Summary, reply.Beads, reply.Error = res.Outcome, res.Summary, slices.Clone(res.Beads), res.Error
		result = &res
	}
	state := strings.TrimSpace(reply.State)
	if !store.IsTerminalRunState(state) {
		return store.Delegation{}, fmt.Errorf("%w: reply state must be done, blocked or needs_tj, not %q", store.ErrInvalidInput, state)
	}
	summary, err := checkDelegationText("summary", reply.Summary)
	if err != nil {
		return store.Delegation{}, err
	}
	if summary == "" {
		return store.Delegation{}, fmt.Errorf("%w: a reply needs a summary", store.ErrInvalidInput)
	}
	errText, err := checkDelegationText("error", reply.Error)
	if err != nil {
		return store.Delegation{}, err
	}
	var beads []string
	for _, b := range reply.Beads {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if !store.ValidTaskID(b) {
			return store.Delegation{}, fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, b)
		}
		if !slices.Contains(beads, b) {
			beads = append(beads, b)
		}
	}
	if now.IsZero() {
		now = r.s.now()
	}
	var out store.Delegation
	err = r.withDelegationLock(id, func() error {
		cur, err := r.GetDelegation(ctx, id)
		if err != nil {
			return err
		}
		if cur.Terminal {
			out = cur
			// A repeated reply with the recorded outcome is an at-least-once
			// retry: report Deduped without appending. A different outcome, or a
			// canceled delegation, never changes.
			if cur.State != state || cur.Canceled {
				what := cur.State
				if cur.Canceled {
					what = "canceled"
				}
				return fmt.Errorf("%w: %s is already %s", store.ErrTerminal, id, what)
			}
			out.Deduped = true
			return nil
		}
		ev := store.DelegationEvent{
			At:      now.UTC(),
			State:   state,
			Summary: summary,
			Beads:   beads,
			Error:   errText,
			By:      store.OneLine(reply.By),
			Result:  result,
		}
		if err := appendPrivateJSONL(r.delegationEventsPath(id), ev); err != nil {
			return err
		}
		if out, err = r.GetDelegation(ctx, id); err != nil {
			return err
		}
		if !out.Terminal || out.State != state {
			return fmt.Errorf("%w: %s did not record its %s reply", store.ErrCorrupt, id, state)
		}
		return nil
	})
	return out, err
}

func (r *RunStore) CancelDelegation(ctx context.Context, id, reason, by string, now time.Time) (store.Delegation, error) {
	if err := ctx.Err(); err != nil {
		return store.Delegation{}, err
	}
	if err := r.s.checkWritable(); err != nil {
		return store.Delegation{}, err
	}
	reason, err := checkDelegationText("reason", reason)
	if err != nil {
		return store.Delegation{}, err
	}
	if reason == "" {
		reason = "canceled"
	}
	if now.IsZero() {
		now = r.s.now()
	}
	var out store.Delegation
	err = r.withDelegationLock(id, func() error {
		cur, err := r.GetDelegation(ctx, id)
		if err != nil {
			return err
		}
		if cur.Terminal {
			return fmt.Errorf("%w: %s is %s", store.ErrTerminal, id, cur.State)
		}
		ev := store.DelegationEvent{
			At:       now.UTC(),
			State:    store.RunStateBlocked,
			Canceled: true,
			Error:    reason,
			By:       store.OneLine(by),
		}
		if err := appendPrivateJSONL(r.delegationEventsPath(id), ev); err != nil {
			return err
		}
		out, err = r.GetDelegation(ctx, id)
		return err
	})
	return out, err
}

func (r *RunStore) MarkDelegationNotified(ctx context.Context, id string, now time.Time) (store.Delegation, error) {
	if err := ctx.Err(); err != nil {
		return store.Delegation{}, err
	}
	if err := r.s.checkWritable(); err != nil {
		return store.Delegation{}, err
	}
	if now.IsZero() {
		now = r.s.now()
	}
	var out store.Delegation
	err := r.withDelegationLock(id, func() error {
		cur, err := r.GetDelegation(ctx, id)
		if err != nil {
			return err
		}
		if !cur.Terminal {
			return fmt.Errorf("%w: cannot mark non-terminal delegation %s notified", store.ErrInvalidTransition, id)
		}
		if cur.Notified {
			out = cur
			return nil
		}
		if err := appendPrivateJSONL(r.delegationEventsPath(id), store.DelegationEvent{At: now.UTC(), Notified: true}); err != nil {
			return err
		}
		out, err = r.GetDelegation(ctx, id)
		return err
	})
	return out, err
}

func (r *RunStore) AmendDelegation(ctx context.Context, id string, amend store.DelegationAmend, now time.Time) (store.Delegation, []string, error) {
	if err := ctx.Err(); err != nil {
		return store.Delegation{}, nil, err
	}
	if err := r.s.checkWritable(); err != nil {
		return store.Delegation{}, nil, err
	}
	if now.IsZero() {
		now = r.s.now()
	}
	var (
		out     store.Delegation
		changed []string
	)
	err := r.withDelegationLock(id, func() error {
		cur, err := r.GetDelegation(ctx, id)
		if err != nil {
			return err
		}
		out = cur
		switch {
		case !cur.Terminal:
			return store.NewCodedError("invalid_request", store.ErrInvalidTransition, false,
				map[string]any{"run": id, "state": cur.State},
				"%s is %s: an amend corrects a finished delegation's result; finish it with a reply first", id, cur.State)
		case cur.Canceled:
			return store.NewCodedError("invalid_request", store.ErrInvalidTransition, false,
				map[string]any{"run": id, "state": "canceled"},
				"%s was canceled: a canceled delegation has no result to amend", id)
		}
		merged, fields, err := store.AmendRunResult(store.DelegationResult(cur), amend.Patch)
		if err != nil {
			return err
		}
		if merged.Outcome != cur.State {
			return store.NewCodedError("invalid_request", store.ErrInvalidInput, false,
				map[string]any{"field": "outcome", "run": id, "state": cur.State},
				"an amend never changes the outcome: %s stays %s", id, cur.State)
		}
		if merged.Summary == "" {
			return fmt.Errorf("%w: a result needs a summary", store.ErrInvalidInput)
		}
		if amend.Validate != nil {
			if err := amend.Validate(merged); err != nil {
				return err
			}
		}
		if len(fields) == 0 {
			out.Deduped = true
			return nil
		}
		ev := store.DelegationEvent{
			At:      now.UTC(),
			Amended: true,
			Summary: merged.Summary,
			Beads:   merged.Beads,
			Error:   merged.Error,
			By:      store.OneLine(amend.By),
			Result:  &merged,
		}
		if err := appendPrivateJSONL(r.delegationEventsPath(id), ev); err != nil {
			return err
		}
		if out, err = r.GetDelegation(ctx, id); err != nil {
			return err
		}
		if out.Result == nil || !store.RunResultEqual(*out.Result, merged) {
			return fmt.Errorf("%w: %s did not record its amend", store.ErrCorrupt, id)
		}
		changed = fields
		return nil
	})
	return out, changed, err
}

// ---------------------------------------------------------------------------
// Jobs, answer claims, task holds

func (r *RunStore) jobsDir() string         { return filepath.Join(r.s.cfg.StateDir, "jobs") }
func (r *RunStore) jobsLockPath() string    { return filepath.Join(r.jobsDir(), "jobs.lock") }
func (r *RunStore) jobClaimsDir() string    { return filepath.Join(r.jobsDir(), "claims") }
func (r *RunStore) jobHoldsDir() string     { return filepath.Join(r.jobsDir(), "holds") }
func (r *RunStore) jobDir(id string) string { return filepath.Join(r.jobsDir(), id) }

func (r *RunStore) withJobStoreLock(fn func() error) error {
	return withFlock(r.jobsDir(), r.jobsLockPath(), fn)
}

func (r *RunStore) readJobSpecByID(id string) (store.JobSpec, error) {
	if !store.JobIDRE.MatchString(id) {
		return store.JobSpec{}, fmt.Errorf("%w: invalid job id %q", store.ErrInvalidInput, id)
	}
	b, err := os.ReadFile(filepath.Join(r.jobDir(id), "job.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return store.JobSpec{}, fmt.Errorf("%w: %s", store.ErrJobNotFound, id)
	}
	if err != nil {
		return store.JobSpec{}, err
	}
	var spec store.JobSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return store.JobSpec{}, fmt.Errorf("%w: %s/job.json: %v", store.ErrCorrupt, id, err)
	}
	if spec.Version != store.JobSchemaVersion || spec.ID != id {
		return store.JobSpec{}, fmt.Errorf("%w: %s/job.json version or id mismatch", store.ErrCorrupt, id)
	}
	want, err := store.JobSpecDigest(spec)
	if err != nil || want != id {
		return store.JobSpec{}, fmt.Errorf("%w: %s/job.json digest mismatch", store.ErrCorrupt, id)
	}
	return spec, nil
}

func (r *RunStore) readJobEvents(id string) ([]store.JobEvent, error) {
	f, err := os.Open(filepath.Join(r.jobDir(id), "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []store.JobEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev store.JobEvent
		if json.Unmarshal(line, &ev) == nil && ev.Kind != "" {
			out = append(out, ev)
		}
	}
	return out, sc.Err()
}

type jobKeyRecord struct {
	Key           string    `json:"key"`
	JobID         string    `json:"job_id"`
	RequestDigest string    `json:"request_digest"`
	CreatedAt     time.Time `json:"created_at"`
}

func (r *RunStore) jobKeysDir() string { return filepath.Join(r.jobsDir(), "keys") }

func (r *RunStore) jobKeyPath(key string) (string, error) {
	if !store.JobKeyRE.MatchString(key) || strings.Contains(key, "..") {
		return "", fmt.Errorf("%w: invalid job idempotency key %q", store.ErrInvalidInput, key)
	}
	return filepath.Join(r.jobKeysDir(), key+".json"), nil
}

func (r *RunStore) CreateJob(ctx context.Context, spec store.JobSpec) (store.JobView, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.JobView{}, false, err
	}
	if err := r.s.checkWritable(); err != nil {
		return store.JobView{}, false, err
	}
	if spec.Version == 0 {
		spec.Version = store.JobSchemaVersion
	}
	if spec.Version != store.JobSchemaVersion || strings.TrimSpace(spec.Key) == "" || !store.IsValidJobVerb(spec.Request.Verb) {
		return store.JobView{}, false, fmt.Errorf("%w: invalid job spec", store.ErrInvalidInput)
	}
	keyPath, err := r.jobKeyPath(spec.Key)
	if err != nil {
		return store.JobView{}, false, err
	}
	reqDigest, err := store.JobRequestDigest(spec.Request)
	if err != nil {
		return store.JobView{}, false, err
	}
	if spec.CreatedAt.IsZero() {
		spec.CreatedAt = r.s.now()
	}
	spec.CreatedAt = spec.CreatedAt.UTC()
	wantID, err := store.JobSpecDigest(spec)
	if err != nil {
		return store.JobView{}, false, err
	}
	if spec.ID == "" {
		spec.ID = wantID
	} else if spec.ID != wantID {
		return store.JobView{}, false, fmt.Errorf("%w: job spec digest mismatch", store.ErrInvalidInput)
	}

	var view store.JobView
	existed := false
	err = r.withJobStoreLock(func() error {
		if b, rerr := os.ReadFile(keyPath); rerr == nil {
			var krec jobKeyRecord
			if jerr := json.Unmarshal(b, &krec); jerr != nil {
				return fmt.Errorf("%w: corrupt job key index %s: %v", store.ErrCorrupt, spec.Key, jerr)
			}
			if krec.RequestDigest != reqDigest {
				return fmt.Errorf("%w: job key %q already bound to %s with different request", store.ErrKeyConflict, spec.Key, krec.JobID)
			}
			existingSpec, lerr := r.readJobSpecByID(krec.JobID)
			if lerr != nil {
				return lerr
			}
			events, eerr := r.readJobEvents(existingSpec.ID)
			if eerr != nil {
				return eerr
			}
			view = store.ReconstructJob(existingSpec, events)
			view.Deduped = true
			existed = true
			return nil
		} else if !errors.Is(rerr, fs.ErrNotExist) {
			return rerr
		}

		writeKeyIndex := func(target store.JobSpec) error {
			kb, merr := json.MarshalIndent(jobKeyRecord{
				Key:           target.Key,
				JobID:         target.ID,
				RequestDigest: reqDigest,
				CreatedAt:     target.CreatedAt,
			}, "", "  ")
			if merr != nil {
				return merr
			}
			return writeAtomicPrivate(keyPath, append(kb, '\n'))
		}

		specPath := filepath.Join(r.jobDir(spec.ID), "job.json")
		if _, serr := os.Stat(specPath); serr == nil {
			existingSpec, rerr := r.readJobSpecByID(spec.ID)
			if rerr != nil {
				return rerr
			}
			events, eerr := r.readJobEvents(spec.ID)
			if eerr != nil {
				return eerr
			}
			if werr := writeKeyIndex(existingSpec); werr != nil {
				return werr
			}
			view = store.ReconstructJob(existingSpec, events)
			view.Deduped = true
			existed = true
			return nil
		} else if !errors.Is(serr, fs.ErrNotExist) {
			return serr
		}

		if err := ensurePrivateDir(r.jobsDir()); err != nil {
			return err
		}
		stageDir, err := os.MkdirTemp(r.jobsDir(), ".tmp-"+spec.ID[:12]+"-")
		if err != nil {
			return err
		}
		published := false
		defer func() {
			if !published {
				_ = os.RemoveAll(stageDir)
			}
		}()
		if err := os.Chmod(stageDir, 0o700); err != nil {
			return err
		}
		bead := ""
		if store.ValidTaskID(spec.Request.Target) {
			bead = spec.Request.Target
		}
		queuedEv := store.JobEvent{
			At:          spec.CreatedAt,
			Kind:        store.JobEventQueued,
			Bead:        bead,
			Class:       -1,
			Level:       -1,
			EffectiveBy: spec.Request.By,
		}
		evBytes, err := json.Marshal(queuedEv)
		if err != nil {
			return err
		}
		if err := writeAtomicPrivate(filepath.Join(stageDir, "events.jsonl"), append(evBytes, '\n')); err != nil {
			return err
		}
		specBytes, err := json.MarshalIndent(spec, "", "  ")
		if err != nil {
			return err
		}
		if err := writeAtomicPrivate(filepath.Join(stageDir, "job.json"), append(specBytes, '\n')); err != nil {
			return err
		}
		if err := os.Rename(stageDir, r.jobDir(spec.ID)); err != nil {
			return err
		}
		published = true
		syncDir(r.jobsDir())
		if err := writeKeyIndex(spec); err != nil {
			return err
		}
		view = store.ReconstructJob(spec, []store.JobEvent{queuedEv})
		return nil
	})
	return view, existed, err
}

func (r *RunStore) GetJob(ctx context.Context, idOrPrefix string) (store.JobSpec, []store.JobEvent, store.JobView, error) {
	if err := ctx.Err(); err != nil {
		return store.JobSpec{}, nil, store.JobView{}, err
	}
	ref := strings.ToLower(strings.TrimSpace(idOrPrefix))
	if !store.JobPrefixRE.MatchString(ref) {
		return store.JobSpec{}, nil, store.JobView{}, fmt.Errorf("%w: give at least 6 hex chars of job id, not %q", store.ErrInvalidInput, ref)
	}
	entries, err := os.ReadDir(r.jobsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return store.JobSpec{}, nil, store.JobView{}, fmt.Errorf("%w: %s", store.ErrJobNotFound, ref)
	}
	if err != nil {
		return store.JobSpec{}, nil, store.JobView{}, err
	}
	var found []string
	for _, ent := range entries {
		if !ent.IsDir() || !store.JobIDRE.MatchString(ent.Name()) {
			continue
		}
		if ent.Name() == ref {
			found = []string{ent.Name()}
			break
		}
		if strings.HasPrefix(ent.Name(), ref) {
			found = append(found, ent.Name())
		}
	}
	switch len(found) {
	case 0:
		return store.JobSpec{}, nil, store.JobView{}, fmt.Errorf("%w: %s", store.ErrJobNotFound, ref)
	case 1:
	default:
		return store.JobSpec{}, nil, store.JobView{}, fmt.Errorf("%w: prefix %q matches %d jobs", store.ErrConflict, ref, len(found))
	}
	spec, err := r.readJobSpecByID(found[0])
	if err != nil {
		return store.JobSpec{}, nil, store.JobView{}, err
	}
	events, err := r.readJobEvents(spec.ID)
	if err != nil {
		return store.JobSpec{}, nil, store.JobView{}, err
	}
	return spec, events, store.ReconstructJob(spec, events), nil
}

func (r *RunStore) ListJobs(ctx context.Context) ([]store.JobView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.jobsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.JobView
	for _, ent := range entries {
		if !ent.IsDir() || !store.JobIDRE.MatchString(ent.Name()) {
			continue
		}
		spec, err := r.readJobSpecByID(ent.Name())
		if err != nil {
			continue
		}
		events, err := r.readJobEvents(spec.ID)
		if err != nil {
			continue
		}
		out = append(out, store.ReconstructJob(spec, events))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].Job > out[j].Job
	})
	return out, nil
}

func (r *RunStore) AppendJobEvent(ctx context.Context, spec store.JobSpec, ev store.JobEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.s.checkWritable(); err != nil {
		return err
	}
	if !store.JobIDRE.MatchString(spec.ID) || strings.TrimSpace(ev.Kind) == "" {
		return fmt.Errorf("%w: invalid job id or empty event kind", store.ErrInvalidInput)
	}
	if _, err := r.readJobSpecByID(spec.ID); err != nil {
		return err
	}
	if ev.At.IsZero() {
		ev.At = r.s.now()
	}
	ev.At = ev.At.UTC()
	return appendPrivateJSONL(filepath.Join(r.jobDir(spec.ID), "events.jsonl"), ev)
}

func (r *RunStore) ClaimJobAnswer(ctx context.Context, kind, taskID, hash, jobID string, now time.Time) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if err := r.s.checkWritable(); err != nil {
		return "", false, err
	}
	if kind == "" || taskID == "" || hash == "" || jobID == "" {
		return "", false, fmt.Errorf("%w: incomplete answer claim key", store.ErrInvalidInput)
	}
	if now.IsZero() {
		now = r.s.now()
	}
	var (
		owner   string
		claimed bool
	)
	err := r.withJobStoreLock(func() error {
		p := filepath.Join(r.jobClaimsDir(), store.SHA256Hex([]byte(kind+"|"+taskID+"|"+hash))+".json")
		if b, rerr := os.ReadFile(p); rerr == nil {
			var rec store.JobClaim
			if json.Unmarshal(b, &rec) == nil && rec.JobID != "" {
				owner = rec.JobID
				claimed = rec.JobID == jobID
				return nil
			}
		} else if !errors.Is(rerr, fs.ErrNotExist) {
			return rerr
		}
		rec := store.JobClaim{Kind: kind, Bead: taskID, Hash: hash, JobID: jobID, At: now.UTC()}
		b, merr := json.MarshalIndent(rec, "", "  ")
		if merr != nil {
			return merr
		}
		if werr := writeAtomicPrivate(p, append(b, '\n')); werr != nil {
			return werr
		}
		owner = jobID
		claimed = true
		return nil
	})
	return owner, claimed, err
}

func (r *RunStore) holdPath(taskID string) (string, error) {
	if !store.ValidTaskID(taskID) {
		return "", fmt.Errorf("%w: invalid task id %q", store.ErrInvalidInput, taskID)
	}
	return filepath.Join(r.jobHoldsDir(), taskID+".json"), nil
}

func (r *RunStore) GetTaskHold(ctx context.Context, taskID string) (store.TaskHold, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.TaskHold{}, false, err
	}
	p, err := r.holdPath(taskID)
	if err != nil {
		return store.TaskHold{}, false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return store.TaskHold{}, false, nil
	}
	if err != nil {
		return store.TaskHold{}, false, err
	}
	var hold store.TaskHold
	if err := json.Unmarshal(b, &hold); err != nil {
		return store.TaskHold{}, false, fmt.Errorf("%w: %s: %v", store.ErrCorrupt, p, err)
	}
	return hold, true, nil
}

func (r *RunStore) SetTaskHold(ctx context.Context, hold store.TaskHold) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.s.checkWritable(); err != nil {
		return err
	}
	p, err := r.holdPath(hold.Bead)
	if err != nil {
		return err
	}
	if hold.At.IsZero() {
		hold.At = r.s.now()
	}
	return r.withJobStoreLock(func() error {
		b, err := json.MarshalIndent(hold, "", "  ")
		if err != nil {
			return err
		}
		return writeAtomicPrivate(p, append(b, '\n'))
	})
}

func (r *RunStore) ClearTaskHold(ctx context.Context, taskID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := r.s.checkWritable(); err != nil {
		return false, err
	}
	p, err := r.holdPath(taskID)
	if err != nil {
		return false, err
	}
	had := false
	err = r.withJobStoreLock(func() error {
		if _, serr := os.Stat(p); serr == nil {
			had = true
		} else if errors.Is(serr, fs.ErrNotExist) {
			return nil
		} else {
			return serr
		}
		if rerr := os.Remove(p); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return rerr
		}
		return nil
	})
	return had, err
}

func (r *RunStore) ListTaskHolds(ctx context.Context) ([]store.TaskHold, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(r.jobHoldsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []store.TaskHold
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(r.jobHoldsDir(), ent.Name()))
		if err != nil {
			continue
		}
		var hold store.TaskHold
		if json.Unmarshal(b, &hold) == nil && hold.Bead != "" {
			out = append(out, hold)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bead < out[j].Bead })
	return out, nil
}

// ---------------------------------------------------------------------------
// QMP Idempotency Keys (<stateDir>/keys/<family>/<sha256(key)>.json)

func (r *RunStore) idempotencyKeyPath(family, key string) (string, error) {
	if err := safePathSegment(family); err != nil {
		return "", err
	}
	if strings.TrimSpace(key) == "" {
		return "", fmt.Errorf("%w: idempotency key is required", store.ErrInvalidInput)
	}
	return filepath.Join(r.s.cfg.StateDir, "keys", family, store.SHA256Hex([]byte(key))+".json"), nil
}

func (r *RunStore) GetIdempotencyKey(ctx context.Context, family, key string) (*store.IdempotencyKeyRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := r.idempotencyKeyPath(family, key)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec store.IdempotencyKeyRecord
	if err := json.Unmarshal(b, &rec); err != nil || rec.Key != key || rec.Family != family ||
		(rec.State != store.IdempotencyKeyPending && rec.State != store.IdempotencyKeyDone) {
		return nil, fmt.Errorf("%w: idempotency record for key %q in %s", store.ErrCorrupt, key, family)
	}
	return &rec, nil
}

func (r *RunStore) PutIdempotencyKey(ctx context.Context, rec store.IdempotencyKeyRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.s.checkWritable(); err != nil {
		return err
	}
	p, err := r.idempotencyKeyPath(rec.Family, rec.Key)
	if err != nil {
		return err
	}
	if rec.V == 0 {
		rec.V = store.ProtocolVersion
	}
	lockPath := strings.TrimSuffix(p, ".json") + ".lock"
	return withFlock(filepath.Dir(p), lockPath, func() error {
		b, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			return err
		}
		return writeAtomicPrivate(p, append(b, '\n'))
	})
}

func (r *RunStore) DeleteIdempotencyKey(ctx context.Context, family, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.s.checkWritable(); err != nil {
		return err
	}
	p, err := r.idempotencyKeyPath(family, key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
