package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// Durable delegations: open-ended requests the Desk Session hands to the
// background coordinator (Layer 2) when coordinator_mode is "delegated".
//
// Each delegation persists under <state dir>/delegations/<id>/ (private 0700
// dirs, 0600 files), following the job store's conventions (job.go):
//   - spec.json: the immutable DelegationSpec (id, optional idempotency key,
//     goal, optional focus task, created_by, created_at)
//   - events.jsonl: an append-only, fsynced log of state transitions, plus a
//     notified marker once the terminal hook has run, and an amended record
//     for each correction of a finished delegation's result (runresult.go)
//   - lock: a per-delegation flock serializing transitions and the hook
//
// States share the job store's vocabulary (docs/design/coordinator-api.md):
// queued, running and parked (waiting on a human) are open; done, blocked
// (could not complete for a reason that isn't the operator's to decide) and
// needs_tj (stopped at a decision only the operator can make) are final, and
// match a qm-status block's state= values. A canceled delegation is blocked
// with Canceled set, as a canceled job is.
//
// Supporting files under <state dir>/delegations/:
//   - keys/<sha256 of key>.json: idempotency key -> delegation id, written
//     under the lock
//   - delegations.lock: cross-process flock guarding creation
//
// Reads never take a lock: spec.json, written atomically after the queued
// event, is what makes a delegation visible, and events.jsonl only grows by
// fsynced lines.

const (
	delegationSchemaVersion = 1
	delegationMaxGoalRunes  = 8000
	delegationMaxTextRunes  = 4000
	delegationMaxByRunes    = 64
	delegationDefaultPoll   = 500 * time.Millisecond
)

// Delegation states, in the job store's vocabulary. done, blocked and
// needs_tj are terminal.
const (
	DelegationQueued  = JobStateQueued
	DelegationRunning = JobStateRunning
	DelegationParked  = JobStateParked
	DelegationDone    = JobStateDone
	DelegationBlocked = JobStateBlocked
	DelegationNeedsTJ = JobStateNeedsTJ
)

var (
	errDelegation            = errors.New("delegation")
	errDelegationNotFound    = errors.New("no such delegation")
	errDelegationKeyConflict = errors.New("delegation idempotency key conflict")
	errDelegationTerminal    = errors.New("delegation already finished")
	errDelegationNotQueued   = errors.New("delegation already admitted")
)

var (
	delegationIDRE  = regexp.MustCompile(`^dlg-[0-9a-f]{12}$`)
	delegationKeyRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

func delegationTerminal(state string) bool {
	return state == DelegationDone || state == DelegationBlocked || state == DelegationNeedsTJ
}

func validDelegationState(state string) bool {
	switch state {
	case DelegationQueued, DelegationRunning, DelegationParked, DelegationDone, DelegationBlocked, DelegationNeedsTJ:
		return true
	}
	return false
}

// DelegationSpec is stored immutably at <state dir>/delegations/<id>/spec.json.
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

// DelegationEvent is one fsynced record in events.jsonl. A record with State
// set is a transition; one with only Notified set marks that the terminal
// hook for the current terminal state completed; one with Amended set
// replaces a finished delegation's result (AmendDelegation) without
// changing its state. A terminal transition or an amend may carry a typed
// Result; its Summary, Tasks and Error are then written from it, so a
// reader that knows nothing of results sees the same prose. Without a
// Result a record is byte-identical to one written before results existed.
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

// DelegationRequest is what CreateDelegation is asked to store.
type DelegationRequest struct {
	Key       string
	Goal      string
	Task      string
	CreatedBy string
	Deadline  *time.Time
}

// DelegationReply is the terminal report ReplyDelegation records. Its states
// are the job store's final ones, not the desk events' delegation_done and
// delegation_failed; ReplyDelegation's doc gives the mapping.
type DelegationReply struct {
	State   string // DelegationDone, DelegationBlocked or DelegationNeedsTJ
	Summary string
	Tasks   []string
	Error   string
	By      string
	// Result, when set, is the typed result: its outcome must be State (or
	// State empty), and its summary, tasks and error replace the fields
	// above. ReplyDelegation checks its schema, never the floors.
	Result *RunResult
	// Only the supervisor may report scoped actions. Never derive from By.
	actionResult bool
}

// Delegation is the state of a delegation folded from spec.json and
// events.jsonl.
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

type delegationKeyRecord struct {
	Key           string    `json:"key"`
	ID            string    `json:"id"`
	RequestDigest string    `json:"request_digest"`
	CreatedAt     time.Time `json:"created_at"`
}

func delegationsDir() string         { return filepath.Join(stateDir(), "delegations") }
func delegationsLockPath() string    { return filepath.Join(delegationsDir(), "delegations.lock") }
func delegationKeysDir() string      { return filepath.Join(delegationsDir(), "keys") }
func delegationDir(id string) string { return filepath.Join(delegationsDir(), id) }
func delegationSpecPath(id string) string {
	return filepath.Join(delegationDir(id), "spec.json")
}
func delegationEventsPath(id string) string {
	return filepath.Join(delegationDir(id), "events.jsonl")
}
func delegationWaitsDir(id string) string {
	return filepath.Join(delegationDir(id), "waits")
}

// delegationWaitState records an active --wait caller's deadline for an open
// delegation so context and wakeup headers can surface its live countdown.
type delegationWaitState struct {
	Deadline time.Time `json:"deadline"`
	Nonce    string    `json:"nonce,omitempty"`
}

func validDelegationID(id string) error {
	if !delegationIDRE.MatchString(id) {
		return fmt.Errorf("%w: invalid delegation id %q (want dlg-<12 hex>)", errDelegation, id)
	}
	return nil
}

// delegationKeyPath names a key's index file by its hash, so keys differing
// only in case stay distinct on a case-insensitive filesystem.
func delegationKeyPath(key string) (string, error) {
	if !delegationKeyRE.MatchString(key) || strings.Contains(key, "..") {
		return "", fmt.Errorf("%w: invalid idempotency key %q (want [A-Za-z0-9][A-Za-z0-9._-]{0,63})", errDelegation, key)
	}
	return filepath.Join(delegationKeysDir(), sha256Hex([]byte(key))+".json"), nil
}

func utcTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func newDelegationID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "dlg-" + hex.EncodeToString(b[:]), nil
}

// delegationStoreMu serializes in-process creators alongside the
// cross-process flock on delegations.lock.
var delegationStoreMu sync.Mutex

// withDelegationStoreLock runs fn holding an exclusive flock on
// delegations.lock. Never run slow subprocesses or network calls inside fn.
func withDelegationStoreLock(fn func() error) error {
	delegationStoreMu.Lock()
	defer delegationStoreMu.Unlock()
	return withFlock(delegationsDir(), delegationsLockPath(), fn)
}

// delegationLocks holds one mutex per delegation id so goroutines in this
// process queue on it before taking the per-delegation flock.
var delegationLocks sync.Map

// withDelegationLock runs fn holding the per-delegation lock, which
// serializes transitions, replies and the terminal hook for id across
// goroutines and processes.
func withDelegationLock(id string, fn func() error) error {
	if err := validDelegationID(id); err != nil {
		return err
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		if _, gerr := GetDelegation(id); gerr != nil {
			return gerr
		}
		return rt.withAdvisoryLock(context.Background(), "delegation:"+id, fn)
	}
	m, _ := delegationLocks.LoadOrStore(id, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if _, err := os.Stat(delegationSpecPath(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s", errDelegationNotFound, id)
		}
		return err
	}
	return withFlock(delegationDir(id), filepath.Join(delegationDir(id), "lock"), fn)
}

func withFlock(dir, path string, fn func() error) error {
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	lf, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := lf.Chmod(0o600); err != nil {
		return err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock %s: %w", filepath.Base(path), err)
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// delegationRequestDigest binds an idempotency key to what was asked, so a
// key reused for a different goal or task is refused rather than deduped.
func delegationRequestDigest(goal, task string) (string, error) {
	b, err := canonicalJSON(struct {
		Goal string `json:"goal"`
		Task string `json:"bead"` // compat: phase B (#434)
	}{goal, task})
	if err != nil {
		return "", err
	}
	return sha256Hex(b), nil
}

func normalizeDelegationRequest(req DelegationRequest) (DelegationRequest, error) {
	req.Key = strings.TrimSpace(req.Key)
	req.Task = strings.TrimSpace(req.Task)
	req.Goal = strings.TrimSpace(req.Goal)
	req.CreatedBy = oneLine(req.CreatedBy)
	if req.Goal == "" {
		return req, fmt.Errorf("%w: goal is required", errDelegation)
	}
	if !utf8.ValidString(req.Goal) || strings.ContainsRune(req.Goal, 0) {
		return req, fmt.Errorf("%w: goal must be valid UTF-8 text", errDelegation)
	}
	if n := utf8.RuneCountInString(req.Goal); n > delegationMaxGoalRunes {
		return req, fmt.Errorf("%w: goal is %d characters; the maximum is %d", errDelegation, n, delegationMaxGoalRunes)
	}
	if req.Task != "" && !taskName.MatchString(req.Task) {
		return req, fmt.Errorf("%w: invalid task id %q", errDelegation, req.Task)
	}
	if req.Key != "" {
		if _, err := delegationKeyPath(req.Key); err != nil {
			return req, err
		}
	}
	if req.CreatedBy == "" {
		req.CreatedBy = "desk"
	}
	if utf8.RuneCountInString(req.CreatedBy) > delegationMaxByRunes {
		return req, fmt.Errorf("%w: created_by is longer than %d characters", errDelegation, delegationMaxByRunes)
	}
	return req, nil
}

// CreateDelegation durably records a new queued delegation. With a non-empty
// idempotency key, a repeat call asking for the same goal and task returns
// the existing delegation with Deduped set, however many callers race; the
// same key with a different goal or task fails with errDelegationKeyConflict.
func CreateDelegation(req DelegationRequest, now time.Time) (Delegation, error) {
	req, err := normalizeDelegationRequest(req)
	if err != nil {
		return Delegation{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if rt, ok, rerr := openRuntimePG(context.Background()); rerr != nil {
		return Delegation{}, rerr
	} else if ok {
		sreq := store.DelegationRequest{
			Key:       req.Key,
			Goal:      req.Goal,
			Task:      req.Task,
			CreatedBy: req.CreatedBy,
			Deadline:  utcTimePtr(req.Deadline),
		}
		sd, cerr := rt.runs.CreateDelegation(context.Background(), sreq, now)
		if cerr != nil {
			if errors.Is(cerr, store.ErrKeyConflict) {
				return Delegation{}, fmt.Errorf("%w: %v", errDelegationKeyConflict, cerr)
			}
			if errors.Is(cerr, store.ErrInvalidInput) {
				return Delegation{}, fmt.Errorf("%w: %v", errDelegation, cerr)
			}
			return Delegation{}, cerr
		}
		out, convErr := storeConvert[Delegation](sd)
		if convErr != nil {
			return Delegation{}, convErr
		}
		if !out.Deduped {
			emitDelegationLifecycleEvent(qmpEventRunCreated, out, out.CreatedAt, out.CreatedBy, out.Goal)
		}
		return out, nil
	}
	digest, err := delegationRequestDigest(req.Goal, req.Task)
	if err != nil {
		return Delegation{}, err
	}
	var out Delegation
	err = withDelegationStoreLock(func() error {
		id, existing, err := boundDelegation(req.Key, digest)
		if err != nil || existing != nil {
			if existing != nil {
				out = *existing
			}
			return err
		}
		fresh := id == ""
		if fresh {
			// The key record goes down before the spec, so a crash in between
			// leaves a binding the next call with that key completes under the
			// same id instead of creating a second delegation.
			if id, err = allocateDelegationID(); err != nil {
				return err
			}
			if err := bindDelegationKey(req.Key, id, digest, now); err != nil {
				_ = os.RemoveAll(delegationDir(id))
				return err
			}
		}
		out, err = writeDelegation(DelegationSpec{
			Version:   delegationSchemaVersion,
			ID:        id,
			Key:       req.Key,
			Goal:      req.Goal,
			Task:      req.Task,
			CreatedBy: req.CreatedBy,
			CreatedAt: now,
			Deadline:  utcTimePtr(req.Deadline),
		})
		if err != nil && fresh && req.Key == "" {
			// Nothing names an unkeyed id yet: don't leave its directory.
			_ = os.RemoveAll(delegationDir(id))
		}
		return err
	})
	return out, err
}

// boundDelegation looks key up in the key index (caller holds the store
// lock). It returns the delegation already created for it, or, when a crash
// left the binding without a spec, the id to finish creating; neither for an
// unbound or empty key.
func boundDelegation(key, digest string) (string, *Delegation, error) {
	if key == "" {
		return "", nil, nil
	}
	keyPath, err := delegationKeyPath(key)
	if err != nil {
		return "", nil, err
	}
	b, err := os.ReadFile(keyPath)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	var krec delegationKeyRecord
	if json.Unmarshal(b, &krec) != nil || validDelegationID(krec.ID) != nil || krec.Key != key {
		return "", nil, fmt.Errorf("%w: corrupt key index for %s", errDelegation, key)
	}
	if krec.RequestDigest != digest {
		return "", nil, fmt.Errorf("%w: key %q is already bound to %s with a different goal or task", errDelegationKeyConflict, key, krec.ID)
	}
	d, err := GetDelegation(krec.ID)
	switch {
	case err == nil:
		d.Deduped = true
		return krec.ID, &d, nil
	case errors.Is(err, errDelegationNotFound):
		return krec.ID, nil, ensurePrivateDir(delegationDir(krec.ID))
	}
	return "", nil, err
}

// allocateDelegationID reserves a fresh id by creating its directory; Mkdir
// is atomic, so a colliding id fails and another is drawn.
func allocateDelegationID() (string, error) {
	if err := ensurePrivateDir(delegationsDir()); err != nil {
		return "", err
	}
	for range 8 {
		id, err := newDelegationID()
		if err != nil {
			return "", err
		}
		err = os.Mkdir(delegationDir(id), 0o700)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("%w: could not allocate a delegation id", errDelegation)
}

func bindDelegationKey(key, id, digest string, now time.Time) error {
	if key == "" {
		return nil
	}
	keyPath, err := delegationKeyPath(key)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(delegationKeyRecord{Key: key, ID: id, RequestDigest: digest, CreatedAt: now}, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(keyPath, append(b, '\n'))
}

func emitDelegationLifecycleEvent(kind string, d Delegation, at time.Time, by, summary string) {
	data, _ := json.Marshal(map[string]any{
		"kind":     "goal",
		"run_id":   "run-g-" + strings.TrimPrefix(d.ID, "dlg-"),
		"state":    d.State,
		"canceled": d.Canceled,
		"by":       oneLine(by),
	})
	text := fmt.Sprintf("%s %s", d.ID, d.State)
	if d.Canceled {
		text = fmt.Sprintf("%s canceled", d.ID)
	}
	if s := oneLine(summary); s != "" {
		text += ": " + shortTitle(s, 140)
	}
	_, _ = qmpEmit(qmpEvent{
		Kind:     kind,
		At:       at,
		Audience: []string{qmpKindDesk, qmpKindCoordinator},
		Subject:  qmpSubject{Task: d.Task, Run: d.ID},
		Data:     data,
		Text:     text,
	})
}

func syncDirBestEffort(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// mintUnusedDelegationID picks a fresh dlg-<12hex> identifier under the
// delegation store lock without creating a live run directory on disk.
// Keeping the live directory absent until atomic rename guarantees lock-free
// strict readers (ListRuns) never observe a spec-less delegation directory.
func mintUnusedDelegationID() (string, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return "", err
	} else if ok {
		for range 8 {
			cand, merr := newDelegationID()
			if merr != nil {
				return "", merr
			}
			_, gerr := rt.runs.GetDelegation(context.Background(), cand)
			if errors.Is(gerr, store.ErrDelegationNotFound) {
				return cand, nil
			}
			if gerr != nil {
				return "", gerr
			}
		}
		return "", fmt.Errorf("%w: could not allocate an unused delegation id", errDelegation)
	}
	var id string
	err := withDelegationStoreLock(func() error {
		for range 8 {
			cand, merr := newDelegationID()
			if merr != nil {
				return merr
			}
			if _, serr := os.Stat(delegationDir(cand)); errors.Is(serr, fs.ErrNotExist) {
				id = cand
				return nil
			} else if serr != nil {
				return serr
			}
		}
		return fmt.Errorf("%w: could not allocate an unused delegation id", errDelegation)
	})
	return id, err
}

// writeDelegationAtReservedID atomically publishes a queued delegation by
// staging events.jsonl and spec.json in a hidden .tmp-* directory (ignored by
// delegationIDRE) and renaming it into delegations/<id> under the store lock.
// If spec.json already exists for this spec (crash recovery after native
// publish), it returns the existing delegation with existed=true without
// overwriting or re-emitting run.created.
func writeDelegationAtReservedID(spec DelegationSpec, onAfterEvents func() error) (Delegation, bool, error) {
	if err := validDelegationID(spec.ID); err != nil {
		return Delegation{}, false, err
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return Delegation{}, false, err
	} else if ok {
		return rt.writeDelegationAtReservedID(context.Background(), spec, onAfterEvents)
	}
	var out Delegation
	existed := false
	err := withDelegationStoreLock(func() error {
		if _, serr := os.Stat(delegationSpecPath(spec.ID)); serr == nil {
			existing, gerr := GetDelegation(spec.ID)
			if gerr != nil {
				return gerr
			}
			if existing.Goal == spec.Goal && existing.Task == spec.Task &&
				existing.CreatedBy == spec.CreatedBy && existing.CreatedAt.UTC().Equal(spec.CreatedAt.UTC()) {
				out = existing
				existed = true
				return nil
			}
			return fmt.Errorf("%w: delegation id %s already exists with different spec", errDelegation, spec.ID)
		} else if !errors.Is(serr, fs.ErrNotExist) {
			return serr
		}
		if err := ensurePrivateDir(delegationsDir()); err != nil {
			return err
		}
		stageDir, err := os.MkdirTemp(delegationsDir(), ".tmp-"+spec.ID+"-")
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

		ev := DelegationEvent{At: spec.CreatedAt, State: DelegationQueued, By: spec.CreatedBy}
		evBytes, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if err := writeAtomicPrivate(filepath.Join(stageDir, "events.jsonl"), append(evBytes, '\n')); err != nil {
			return err
		}
		if onAfterEvents != nil {
			if err := onAfterEvents(); err != nil {
				return err
			}
		}
		specBytes, err := json.MarshalIndent(spec, "", "  ")
		if err != nil {
			return err
		}
		if err := writeAtomicPrivate(filepath.Join(stageDir, "spec.json"), append(specBytes, '\n')); err != nil {
			return err
		}
		if err := os.Rename(stageDir, delegationDir(spec.ID)); err != nil {
			return err
		}
		published = true
		syncDirBestEffort(delegationsDir())

		out = foldDelegation(spec, []DelegationEvent{ev})
		emitDelegationLifecycleEvent(qmpEventRunCreated, out, spec.CreatedAt, spec.CreatedBy, spec.Goal)
		return nil
	})
	return out, existed, err
}

// writeDelegation writes the queued event, then spec.json, for a reserved
// id. spec.json is what publishes a delegation to readers and to
// transitions, so none can see it, or write to it, before it is queued.
func writeDelegation(spec DelegationSpec) (Delegation, error) {
	events, err := readDelegationEvents(spec.ID)
	if err != nil {
		return Delegation{}, err
	}
	fresh := len(events) == 0
	if fresh {
		ev := DelegationEvent{At: spec.CreatedAt, State: DelegationQueued, By: spec.CreatedBy}
		if err := appendDelegationEvent(spec.ID, ev); err != nil {
			return Delegation{}, err
		}
		events = append(events, ev)
	}
	b, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return Delegation{}, err
	}
	if err := writeAtomicPrivate(delegationSpecPath(spec.ID), append(b, '\n')); err != nil {
		return Delegation{}, err
	}
	out := foldDelegation(spec, events)
	if fresh {
		emitDelegationLifecycleEvent(qmpEventRunCreated, out, spec.CreatedAt, spec.CreatedBy, spec.Goal)
	}
	return out, nil
}

// appendDelegationEvent appends one fsynced line to events.jsonl. A torn
// last line, left by a crash or a full disk, is closed off first so the new
// record never fuses with it; readers skip the torn line.
func appendDelegationEvent(id string, ev DelegationEvent) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sev, cerr := storeConvert[store.DelegationEvent](ev)
		if cerr != nil {
			return cerr
		}
		_, aerr := rt.runs.AppendDelegationEvent(context.Background(), id, sev)
		if errors.Is(aerr, store.ErrDelegationNotFound) {
			return fmt.Errorf("%w: %s", errDelegationNotFound, id)
		}
		return aerr
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if err := ensurePrivateDir(delegationDir(id)); err != nil {
		return err
	}
	f, err := os.OpenFile(delegationEventsPath(id), os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	line := append(b, '\n')
	if fi, serr := f.Stat(); serr == nil && fi.Size() > 0 {
		var last [1]byte
		if _, rerr := f.ReadAt(last[:], fi.Size()-1); rerr == nil && last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	_, err = f.Write(line)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func readDelegationSpec(id string) (DelegationSpec, error) {
	if err := validDelegationID(id); err != nil {
		return DelegationSpec{}, err
	}
	b, err := os.ReadFile(delegationSpecPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return DelegationSpec{}, fmt.Errorf("%w: %s", errDelegationNotFound, id)
	}
	if err != nil {
		return DelegationSpec{}, err
	}
	var spec DelegationSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return DelegationSpec{}, fmt.Errorf("%w: %s/spec.json: %v", errDelegation, id, err)
	}
	if spec.Version != delegationSchemaVersion {
		return DelegationSpec{}, fmt.Errorf("%w: %s/spec.json: unsupported version %d", errDelegation, id, spec.Version)
	}
	if spec.ID != id {
		return DelegationSpec{}, fmt.Errorf("%w: %s/spec.json id mismatch (%s)", errDelegation, id, spec.ID)
	}
	return spec, nil
}

func readDelegationEvents(id string) ([]DelegationEvent, error) {
	f, err := os.Open(delegationEventsPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []DelegationEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e DelegationEvent
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if (e.State != "" && validDelegationState(e.State)) || (e.State == "" && (e.Notified || (e.Amended && e.Result != nil))) {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

// foldDelegation derives a delegation's state from its spec and events. A
// transition out of a terminal state is ignored, so a stray line appended by
// a broken writer can never reopen a finished delegation. An amend counts
// only after the terminal state it corrects, and only with that state's
// outcome: it replaces the result and the summary, tasks and error written
// from it, and moves UpdatedAt, never the state or FinishedAt.
func foldDelegation(spec DelegationSpec, events []DelegationEvent) Delegation {
	d := Delegation{
		ID:        spec.ID,
		Key:       spec.Key,
		Goal:      spec.Goal,
		Task:      spec.Task,
		CreatedBy: spec.CreatedBy,
		CreatedAt: spec.CreatedAt,
		Deadline:  utcTimePtr(spec.Deadline),
		State:     DelegationQueued,
		UpdatedAt: spec.CreatedAt,
		Events:    events,
	}
	for _, e := range events {
		if e.State == "" {
			foldDelegationMarker(&d, e)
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
		if delegationTerminal(e.State) {
			d.Terminal = true
			d.Canceled = e.Canceled && e.State == DelegationBlocked
			at := e.At
			d.FinishedAt = &at
			if e.Result != nil && e.Result.Outcome == e.State && !d.Canceled {
				d.Result = cloneRunResult(e.Result)
			}
		}
	}
	return d
}

// foldDelegationMarker applies a record without a state: a notified marker
// or an amend, each counting only once the delegation is finished.
func foldDelegationMarker(d *Delegation, e DelegationEvent) {
	switch {
	case e.Amended:
		if !d.Terminal || d.Canceled || e.Result == nil || e.Result.Outcome != d.State {
			return
		}
		r := cloneRunResult(e.Result)
		d.Result, d.Summary, d.Tasks, d.Error = r, r.Summary, slices.Clone(r.Tasks), r.Error
		if !e.At.IsZero() {
			d.UpdatedAt = e.At
		}
	case e.Notified && d.Terminal:
		d.Notified = true
	}
}

// GetDelegation reads one delegation by its full id.
func GetDelegation(id string) (Delegation, error) {
	id = strings.TrimSpace(id)
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return Delegation{}, err
	} else if ok {
		if verr := validDelegationID(id); verr != nil {
			return Delegation{}, verr
		}
		sd, gerr := rt.runs.GetDelegation(context.Background(), id)
		if gerr != nil {
			if errors.Is(gerr, store.ErrDelegationNotFound) {
				return Delegation{}, fmt.Errorf("%w: %s", errDelegationNotFound, id)
			}
			return Delegation{}, gerr
		}
		return storeConvert[Delegation](sd)
	}
	spec, err := readDelegationSpec(id)
	if err != nil {
		return Delegation{}, err
	}
	events, err := readDelegationEvents(spec.ID)
	if err != nil {
		return Delegation{}, err
	}
	return foldDelegation(spec, events), nil
}

// ListDelegations reads every stored delegation, newest first. A delegation
// whose spec can't be read is skipped rather than failing the listing.
func ListDelegations() ([]Delegation, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.runs.ListDelegations(context.Background(), false)
		if lerr != nil {
			return nil, lerr
		}
		if len(list) == 0 {
			return nil, nil
		}
		return storeConvert[[]Delegation](list)
	}
	entries, err := os.ReadDir(delegationsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Delegation
	for _, e := range entries {
		if !e.IsDir() || !delegationIDRE.MatchString(e.Name()) {
			continue
		}
		d, err := GetDelegation(e.Name())
		if err != nil {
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

// ActiveDelegations is ListDelegations without the finished ones.
func ActiveDelegations() ([]Delegation, error) {
	all, err := ListDelegations()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(d Delegation) bool { return d.Terminal }), nil
}

func delegationText(field, s string) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("%w: %s must be valid UTF-8 text", errDelegation, field)
	}
	if n := utf8.RuneCountInString(s); n > delegationMaxTextRunes {
		return "", fmt.Errorf("%w: %s is %d characters; the maximum is %d", errDelegation, field, n, delegationMaxTextRunes)
	}
	return s, nil
}

// TransitionDelegation moves an open delegation to running or parked.
// Moving to the state it is already in with no new summary is a no-op; any
// change to a finished delegation fails with errDelegationTerminal. Finish
// one with ReplyDelegation or CancelDelegation.
func TransitionDelegation(id, state, summary, by string, now time.Time) (Delegation, error) {
	d, _, err := transitionDelegation(id, "", state, summary, by, now)
	return d, err
}

// TransitionDelegationIf is TransitionDelegation only while the delegation
// is in state from, checked under its lock: changed is false, with no error,
// when it is in any other state. A delivery claiming queued -> running uses
// it, so it can never undo a parked set in the meantime.
func TransitionDelegationIf(id, from, state, summary, by string, now time.Time) (d Delegation, changed bool, err error) {
	if !validDelegationState(from) {
		return Delegation{}, false, fmt.Errorf("%w: unknown state %q", errDelegation, from)
	}
	return transitionDelegation(id, from, state, summary, by, now)
}

func transitionDelegation(id, from, state, summary, by string, now time.Time) (Delegation, bool, error) {
	if state != DelegationRunning && state != DelegationParked {
		return Delegation{}, false, fmt.Errorf("%w: can't transition to %q (want running or parked; finish with a reply or a cancel)", errDelegation, state)
	}
	summary, err := delegationText("summary", summary)
	if err != nil {
		return Delegation{}, false, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	var out Delegation
	changed := false
	err = withDelegationLock(id, func() error {
		cur, err := GetDelegation(id)
		if err != nil {
			return err
		}
		out = cur
		if from != "" && cur.State != from {
			return nil
		}
		if cur.Terminal {
			return fmt.Errorf("%w: %s is %s", errDelegationTerminal, id, cur.State)
		}
		if cur.CreatedBy == actionCreator && (from != DelegationQueued || state != DelegationRunning) {
			return fmt.Errorf("%w: supervisor-only action", errDelegation)
		}
		if cur.State == state && (summary == "" || summary == cur.Summary) {
			return nil
		}
		ev := DelegationEvent{At: now.UTC(), State: state, Summary: summary, By: oneLine(by)}
		if err := appendDelegationEvent(id, ev); err != nil {
			return err
		}
		if out, err = GetDelegation(id); err == nil && out.State != state {
			err = fmt.Errorf("%w: %s did not record the move to %s", errDelegation, id, state)
		}
		changed = err == nil
		return err
	})
	if err == nil && changed {
		emitDelegationLifecycleEvent(qmpEventRunUpdated, out, now.UTC(), by, summary)
	}
	return out, changed, err
}

// CancelDelegation finishes an open delegation as blocked with Canceled set,
// the way a canceled job ends. Canceling one already canceled is a no-op;
// canceling one that finished otherwise fails with errDelegationTerminal.
// It runs no terminal hook itself: `coordinator reply --status canceled`
// runs it at once through NotifyDelegation, and the ticker's sweep
// (notifyDelegationResults) runs it for any other cancel.
func CancelDelegation(id, reason, by string, now time.Time) (Delegation, error) {
	reason, err := delegationText("reason", reason)
	if err != nil {
		return Delegation{}, err
	}
	if reason == "" {
		reason = "canceled"
	}
	if now.IsZero() {
		now = time.Now()
	}
	var out Delegation
	canceledNow := false
	err = withDelegationLock(id, func() error {
		cur, err := GetDelegation(id)
		if err != nil {
			return err
		}
		out = cur
		if cur.Terminal {
			if cur.Canceled {
				return nil
			}
			return fmt.Errorf("%w: %s is %s", errDelegationTerminal, id, cur.State)
		}
		if cur.CreatedBy == actionCreator && cur.State != DelegationQueued {
			return fmt.Errorf("%w: %s is %s", errDelegationNotQueued, id, cur.State)
		}
		ev := DelegationEvent{At: now.UTC(), State: DelegationBlocked, Canceled: true, Summary: reason, By: oneLine(by)}
		if err := appendDelegationEvent(id, ev); err != nil {
			return err
		}
		if out, err = GetDelegation(id); err == nil && !out.Canceled {
			err = fmt.Errorf("%w: %s did not record its cancellation", errDelegation, id)
		}
		canceledNow = err == nil
		return err
	})
	if err == nil && canceledNow {
		emitDelegationLifecycleEvent(qmpEventRunFinished, out, now.UTC(), by, reason)
		maybeSweepStaleDelegationWaits(now)
	}
	return out, err
}

// cancelDelegationIfQueued atomically cancels a delegation only while it is
// still queued (pre-admission). Running, parked, or terminal delegations are
// never mutated; prevState reports the state observed under the lock.
func cancelDelegationIfQueued(id, reason, by string, now time.Time) (Delegation, string, error) {
	if err := validDelegationID(id); err != nil {
		return Delegation{}, "", err
	}
	reason, err := delegationText("reason", reason)
	if err != nil {
		return Delegation{}, "", err
	}
	if reason == "" {
		reason = "canceled"
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	var out Delegation
	var prevState string
	canceledNow := false
	err = withDelegationLock(id, func() error {
		cur, gerr := GetDelegation(id)
		if gerr != nil {
			return gerr
		}
		out = cur
		prevState = cur.State
		if cur.Terminal {
			return fmt.Errorf("%w: %s is %s", errDelegationTerminal, id, cur.State)
		}
		if cur.State != DelegationQueued {
			return fmt.Errorf("%w: %s is %s", errDelegationNotQueued, id, cur.State)
		}
		// A model prompt can be in flight even though its acknowledgement
		// has not yet moved the delegation to running. Fail closed on an
		// unreadable or ambiguous receipt (see publishDelegationIntent).
		if r, err := loadCoordinatorExecReceipt(id); err == nil {
			if r.DelegationID != id || (r.State != execReceiptPending && r.State != execReceiptRejected) {
				return fmt.Errorf("%w: %s delivery may have started", errDelegationNotQueued, id)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		ev := DelegationEvent{At: now, State: DelegationBlocked, Canceled: true, Summary: reason, By: oneLine(by)}
		if aerr := appendDelegationEvent(id, ev); aerr != nil {
			return aerr
		}
		if out, gerr = GetDelegation(id); gerr == nil && !out.Canceled {
			gerr = fmt.Errorf("%w: %s did not record its cancellation", errDelegation, id)
		}
		canceledNow = gerr == nil
		return gerr
	})
	if err == nil && canceledNow {
		emitDelegationLifecycleEvent(qmpEventRunFinished, out, now, by, reason)
		maybeSweepStaleDelegationWaits(now)
	}
	return out, prevState, err
}

// ReplyDelegation finishes a delegation as done, blocked or needs_tj, then
// runs onTerminal (when non-nil) with the finished delegation and records
// that it ran. A reply with a Result records it on the terminal event,
// with the summary, tasks and error written from it; one without writes
// the same record as before results existed. It applies no result floor:
// those belong to the command an agent replies through (coordinator
// reply), so the supervisor's own endings and other in-process callers
// record as they always did. The terminal state is durable before the hook runs; if the
// hook fails the error is returned with the finished delegation, and
// repeating the same reply, or NotifyDelegation, runs the hook again until
// it succeeds. The replying process may also die between the terminal
// append and the notified marker: the ticker runs the desk inbox's hook
// through NotifyDelegation each pass for every finished delegation not yet
// notified, so a desk result is never lost. Delivery is at least once:
// should recording the notified marker fail after the hook succeeded, a
// retry runs it again, so the hook must be idempotent.
// A repeated reply never changes a recorded outcome and reports Deduped; a
// reply naming a different outcome than the recorded one fails with
// errDelegationTerminal. onTerminal runs under the delegation's lock, so it
// must be quick and must not transition or reply to the same delegation.
//
// The hook is where the Desk Session hears the outcome. Its desk events
// (deskevents.go) keep their own two delegation kinds, so the hook maps done
// to DeskDelegationDone ("delegation_done") and both other endings, blocked
// and needs_tj (whose summary carries the question), to DeskDelegationFailed
// ("delegation_failed"); the event's summary and error say which.
func ReplyDelegation(id string, r DelegationReply, now time.Time, onTerminal func(Delegation) error) (Delegation, error) {
	r, result, err := replyResult(r)
	if err != nil {
		return Delegation{}, err
	}
	if !delegationTerminal(r.State) {
		return Delegation{}, fmt.Errorf("%w: reply status must be done, blocked or needs_tj, not %q", errDelegation, r.State)
	}
	summary, err := delegationText("summary", r.Summary)
	if err != nil {
		return Delegation{}, err
	}
	if summary == "" {
		return Delegation{}, fmt.Errorf("%w: a reply needs a summary", errDelegation)
	}
	errText, err := delegationText("error", r.Error)
	if err != nil {
		return Delegation{}, err
	}
	var tasks []string
	for _, b := range r.Tasks {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if !taskName.MatchString(b) {
			return Delegation{}, fmt.Errorf("%w: invalid task id %q", errDelegation, b)
		}
		if !slices.Contains(tasks, b) {
			tasks = append(tasks, b)
		}
	}
	if now.IsZero() {
		now = time.Now()
	}
	var out Delegation
	finishedNow := false
	err = withDelegationLock(id, func() error {
		cur, err := GetDelegation(id)
		if err != nil {
			return err
		}
		if (cur.CreatedBy == actionCreator) != r.actionResult {
			return fmt.Errorf("%w: supervisor-only action result", errDelegation)
		}
		if cur.Terminal {
			if cur.State != r.State || cur.Canceled {
				out = cur
				what := cur.State
				if cur.Canceled {
					what = "canceled"
				}
				return fmt.Errorf("%w: %s is already %s", errDelegationTerminal, id, what)
			}
			cur.Deduped = true
		} else {
			ev := DelegationEvent{At: now.UTC(), State: r.State, Summary: summary, Tasks: tasks, Error: errText, By: oneLine(r.By), Result: result}
			if err := appendDelegationEvent(id, ev); err != nil {
				return err
			}
			if cur, err = GetDelegation(id); err != nil {
				return err
			}
			if !cur.Terminal || cur.State != r.State {
				// Never run the hook for an outcome the log does not hold.
				return fmt.Errorf("%w: %s did not record its %s reply", errDelegation, id, r.State)
			}
			finishedNow = true
		}
		out = cur
		if onTerminal == nil || cur.Notified {
			return nil
		}
		deduped := out.Deduped
		out, err = notifyDelegationLocked(cur, onTerminal)
		out.Deduped = deduped
		return err
	})
	if finishedNow {
		emitDelegationLifecycleEvent(qmpEventRunFinished, out, now.UTC(), r.By, summary)
		maybeSweepStaleDelegationWaits(now)
	}
	return out, err
}

// replyResult checks a reply's typed result, when it has one, and takes
// the reply's state, summary, tasks and error from it.
func replyResult(r DelegationReply) (DelegationReply, *RunResult, error) {
	if r.Result == nil {
		return r, nil, nil
	}
	res, err := normalizeRunResult(*r.Result)
	if err != nil {
		return r, nil, err
	}
	if r.State != "" && r.State != res.Outcome {
		return r, nil, fmt.Errorf("%w: reply status %s differs from its result's outcome %s", errDelegation, r.State, res.Outcome)
	}
	r.State, r.Summary, r.Tasks, r.Error = res.Outcome, res.Summary, slices.Clone(res.Tasks), res.Error
	return r, &res, nil
}

// DelegationAmend corrects a finished delegation's result.
type DelegationAmend struct {
	// Patch holds the result's top-level fields to replace; a null value
	// clears one. Fields a result does not have are ignored.
	Patch map[string]json.RawMessage
	By    string
	// Validate, when set, checks the amended result before it is recorded:
	// the reply command's floors. The store applies none of its own.
	Validate func(RunResult) error
}

// AmendDelegation replaces fields of a finished delegation's result by
// appending an amended record: the state, FinishedAt and the earlier
// records stay as they were, and the summary, tasks and error readers see
// follow the amended result. A delegation finished by a prose reply is
// amended from the result its summary, tasks and error make. An amend
// that changes nothing appends nothing and reports Deduped; changed lists
// the fields that did change. An open or canceled delegation, an amend
// naming another outcome, and one Validate refuses record nothing. It
// runs no terminal hook: the desk session was told the outcome once, and
// reads the amended result with `desk status <id>`.
func AmendDelegation(id string, a DelegationAmend, now time.Time) (d Delegation, changed []string, err error) {
	if now.IsZero() {
		now = time.Now()
	}
	err = withDelegationLock(id, func() error {
		cur, err := GetDelegation(id)
		if err != nil {
			return err
		}
		d = cur
		switch {
		case cur.CreatedBy == actionCreator:
			return fmt.Errorf("%w: supervisor-only action result", errDelegation)
		case !cur.Terminal:
			return qmpErr(qmpInvalidRequest, map[string]any{"run": id, "state": cur.State},
				"%s is %s: an amend corrects a finished delegation's result; finish it with a reply first", id, cur.State)
		case cur.Canceled:
			return qmpErr(qmpInvalidRequest, map[string]any{"run": id, "state": "canceled"},
				"%s was canceled: a canceled delegation has no result to amend", id)
		}
		merged, fields, err := amendRunResult(delegationResult(cur), a.Patch)
		if err != nil {
			return err
		}
		if merged.Outcome != cur.State {
			return qmpErr(qmpInvalidRequest, map[string]any{"field": "outcome", "run": id, "state": cur.State},
				"an amend never changes the outcome: %s stays %s", id, cur.State)
		}
		if merged.Summary == "" {
			return fmt.Errorf("%w: a result needs a summary", errDelegation)
		}
		if a.Validate != nil {
			if err := a.Validate(merged); err != nil {
				return err
			}
		}
		if len(fields) == 0 {
			d.Deduped = true
			return nil
		}
		ev := DelegationEvent{At: now.UTC(), Amended: true, Summary: merged.Summary, Tasks: merged.Tasks, Error: merged.Error, By: oneLine(a.By), Result: &merged}
		if err := appendDelegationEvent(id, ev); err != nil {
			return err
		}
		if d, err = GetDelegation(id); err != nil {
			return err
		}
		if d.Result == nil || !runResultEqual(*d.Result, merged) {
			return fmt.Errorf("%w: %s did not record its amend", errDelegation, id)
		}
		changed = fields
		return nil
	})
	return d, changed, err
}

// NotifyDelegation runs onTerminal for a finished delegation whose terminal
// hook has not completed, and records that it did: what ReplyDelegation
// does after a reply, for a reply whose process died after finishing the
// delegation, or whose hook failed, and for a cancel. ran reports that the
// hook ran and was recorded. An open delegation, or one already notified,
// is left alone. It holds the delegation's lock, so it never runs the hook
// alongside a reply's.
func NotifyDelegation(id string, onTerminal func(Delegation) error) (d Delegation, ran bool, err error) {
	if onTerminal == nil {
		return Delegation{}, false, fmt.Errorf("%w: no terminal hook to run", errDelegation)
	}
	err = withDelegationLock(id, func() error {
		cur, err := GetDelegation(id)
		if err != nil {
			return err
		}
		d = cur
		if !cur.Terminal || cur.Notified {
			return nil
		}
		if d, err = notifyDelegationLocked(cur, onTerminal); err != nil {
			return err
		}
		ran = true
		return nil
	})
	return d, ran, err
}

// notifyDelegationLocked runs onTerminal for the finished delegation cur,
// then appends the notified marker; the caller holds cur's lock. On a hook
// failure it returns cur unchanged with the error.
func notifyDelegationLocked(cur Delegation, onTerminal func(Delegation) error) (Delegation, error) {
	if err := onTerminal(cur); err != nil {
		return cur, fmt.Errorf("%w: %s finished %s but its terminal hook failed (the ticker retries it on its next pass): %v", errDelegation, cur.ID, cur.State, err)
	}
	if err := appendDelegationEvent(cur.ID, DelegationEvent{At: time.Now().UTC(), Notified: true}); err != nil {
		return cur, err
	}
	return GetDelegation(cur.ID)
}

func newDelegationWaitNonce() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

const (
	delegationWaitSweepTTL      = postgres.DefaultDelegationWaitSweepTTL
	delegationWaitSweepLimit    = postgres.DefaultDelegationWaitSweepLimit
	delegationWaitSweepInterval = time.Minute
)

var delegationWaitSweepGuard = struct {
	mu       sync.Mutex
	inFlight map[string]bool
	lastAt   map[string]time.Time
}{
	inFlight: map[string]bool{},
	lastAt:   map[string]time.Time{},
}

func delegationWaitSweepScope() string {
	return stateDir() + "\x00" + configDir() + "\x00" + strings.TrimSpace(os.Getenv(storeBackendEnv))
}

// maybeSweepStaleDelegationWaits runs a best-effort, single-flight, throttled
// bounded sweep of stale delegation-wait records for the active store scope.
// When a pass fills the batch limit it leaves the throttle open so subsequent
// calls can drain remaining stale rows without waiting a full interval.
func maybeSweepStaleDelegationWaits(now time.Time) {
	if now.IsZero() {
		return
	}
	now = now.UTC()
	scope := delegationWaitSweepScope()

	delegationWaitSweepGuard.mu.Lock()
	if delegationWaitSweepGuard.inFlight[scope] {
		delegationWaitSweepGuard.mu.Unlock()
		return
	}
	if last, ok := delegationWaitSweepGuard.lastAt[scope]; ok {
		if delta := now.Sub(last); delta >= 0 && delta < delegationWaitSweepInterval {
			delegationWaitSweepGuard.mu.Unlock()
			return
		}
	}
	if len(delegationWaitSweepGuard.lastAt) > 64 {
		clear(delegationWaitSweepGuard.lastAt)
	}
	delegationWaitSweepGuard.inFlight[scope] = true
	delegationWaitSweepGuard.mu.Unlock()

	var (
		swept int
		err   error
	)
	defer func() {
		delegationWaitSweepGuard.mu.Lock()
		delete(delegationWaitSweepGuard.inFlight, scope)
		if err == nil && swept < delegationWaitSweepLimit {
			delegationWaitSweepGuard.lastAt[scope] = now
		}
		delegationWaitSweepGuard.mu.Unlock()
	}()

	swept, err = sweepStaleDelegationWaits(now, delegationWaitSweepTTL, delegationWaitSweepLimit)
}

// sweepStaleDelegationWaits removes up to limit stale pending delegation-wait
// records older than ttl relative to now. Under Postgres it deletes from
// qm_core.idempotency_keys via OpsStore.SweepStaleDelegationWaits without
// touching local files; under legacy mode it removes stale sidecar files under
// <state>/delegations/<id>/waits/*.json while leaving waits/ directories intact.
func sweepStaleDelegationWaits(now time.Time, ttl time.Duration, limit int) (int, error) {
	if ttl < 0 {
		return 0, fmt.Errorf("%w: delegation wait sweep ttl must be non-negative", store.ErrInvalidInput)
	}
	if ttl == 0 {
		ttl = delegationWaitSweepTTL
	}
	if limit < 0 || limit > postgres.MaxDelegationWaitSweepLimit {
		return 0, fmt.Errorf("%w: delegation wait sweep limit %d out of range (0..%d)", store.ErrInvalidInput, limit, postgres.MaxDelegationWaitSweepLimit)
	}
	if limit == 0 {
		limit = delegationWaitSweepLimit
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return 0, err
	} else if ok {
		return rt.ops.SweepStaleDelegationWaits(context.Background(), now, ttl, limit)
	}
	return sweepLegacyDelegationWaits(now, ttl, limit)
}

func readLegacyDelegationTerminalAt(id string) (time.Time, bool) {
	spec, err := readDelegationSpec(id)
	if err != nil {
		return time.Time{}, false
	}
	events, err := readDelegationEvents(spec.ID)
	if err != nil {
		return time.Time{}, false
	}
	d := foldDelegation(spec, events)
	if !d.Terminal {
		return time.Time{}, false
	}
	if d.FinishedAt != nil && !d.FinishedAt.IsZero() {
		return d.FinishedAt.UTC(), true
	}
	if !d.UpdatedAt.IsZero() {
		return d.UpdatedAt.UTC(), true
	}
	return time.Time{}, false
}

func sweepLegacyDelegationWaits(now time.Time, ttl time.Duration, limit int) (int, error) {
	cutoff := now.UTC().Add(-ttl)
	dlgEntries, err := os.ReadDir(delegationsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	swept := 0
	for _, de := range dlgEntries {
		if swept >= limit {
			break
		}
		if !de.IsDir() || !delegationIDRE.MatchString(de.Name()) {
			continue
		}
		n, serr := sweepLegacyDelegationWaitsForID(de.Name(), cutoff, limit-swept)
		swept += n
		if serr != nil {
			return swept, serr
		}
	}
	return swept, nil
}

func sweepLegacyDelegationWaitsForID(id string, cutoff time.Time, limit int) (int, error) {
	waitsDir := delegationWaitsDir(id)
	waitEntries, err := os.ReadDir(waitsDir)
	if err != nil {
		return 0, nil
	}
	terminalLoaded := false
	terminalStale := false
	isTerminalStale := func() bool {
		if !terminalLoaded {
			terminalLoaded = true
			if finishedAt, ok := readLegacyDelegationTerminalAt(id); ok && !finishedAt.After(cutoff) {
				terminalStale = true
			}
		}
		return terminalStale
	}
	swept := 0
	for _, we := range waitEntries {
		if swept >= limit {
			break
		}
		if we.IsDir() || !we.Type().IsRegular() || !strings.HasSuffix(we.Name(), ".json") {
			continue
		}
		path := filepath.Join(waitsDir, we.Name())
		stale, serr := legacyWaitSidecarStale(path, cutoff, isTerminalStale)
		if serr != nil {
			return swept, serr
		}
		if !stale {
			continue
		}
		if rerr := os.Remove(path); rerr != nil {
			if errors.Is(rerr, fs.ErrNotExist) {
				continue
			}
			return swept, rerr
		}
		swept++
	}
	return swept, nil
}

func legacyWaitSidecarStale(path string, cutoff time.Time, isTerminalStale func() bool) (bool, error) {
	if st, ok := readDelegationWaitFile(path); ok {
		return !st.Deadline.After(cutoff) || isTerminalStale(), nil
	}
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !fi.ModTime().UTC().After(cutoff) || isTerminalStale(), nil
}

// registerDelegationWait publishes an active --wait caller's deadline in a
// per-waiter sidecar file under delegations/<id>/waits/ (or in
// qm_core.idempotency_keys under Postgres) and returns a cleanup function that
// removes only that waiter's record (leaving waits/ in place so concurrent
// waiters never race on directory removal). Writing the record is best-effort
// and never blocks or fails WaitDelegation.
func registerDelegationWait(id string, deadline time.Time) func() {
	if validDelegationID(id) != nil || deadline.IsZero() {
		return func() {}
	}
	nonce, err := newDelegationWaitNonce()
	if err != nil {
		return func() {}
	}
	b, err := json.Marshal(delegationWaitState{
		Deadline: deadline.UTC(),
		Nonce:    nonce,
	})
	if err != nil {
		return func() {}
	}
	now := time.Now().UTC()
	if rt, ok, rerr := openRuntimePG(context.Background()); rerr != nil {
		return func() {}
	} else if ok {
		key := id + ":" + nonce
		if perr := rt.runs.PutIdempotencyKey(context.Background(), store.IdempotencyKeyRecord{
			V:             store.ProtocolVersion,
			Family:        postgres.DelegationWaitIdempotencyFamily,
			Key:           key,
			RequestDigest: sha256Hex(b),
			ID:            id,
			State:         store.IdempotencyKeyPending,
			Result:        json.RawMessage(b),
			CreatedAt:     now,
		}); perr != nil {
			return func() {}
		}
		if deadline.After(now) {
			maybeSweepStaleDelegationWaits(now)
		}
		return func() {
			_ = rt.runs.DeleteIdempotencyKey(context.Background(), postgres.DelegationWaitIdempotencyFamily, key)
		}
	}
	dir := delegationWaitsDir(id)
	path := filepath.Join(dir, nonce+".json")
	if err := writeAtomicPrivate(path, append(b, '\n')); err != nil {
		return func() {}
	}
	if deadline.After(now) {
		maybeSweepStaleDelegationWaits(now)
	}
	return func() {
		_ = os.Remove(path)
	}
}

func readDelegationWaitFile(path string) (delegationWaitState, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return delegationWaitState{}, false
	}
	var st delegationWaitState
	if json.Unmarshal(b, &st) != nil || st.Deadline.IsZero() {
		return delegationWaitState{}, false
	}
	st.Deadline = st.Deadline.UTC()
	return st, true
}

func selectActiveDelegationWait(waits []delegationWaitState, now, cutoff time.Time) (best delegationWaitState, found, sawStale bool) {
	for _, st := range waits {
		if st.Deadline.IsZero() || !now.Before(st.Deadline) {
			if !cutoff.IsZero() && (st.Deadline.IsZero() || !st.Deadline.After(cutoff)) {
				sawStale = true
			}
			continue
		}
		if !found || st.Deadline.Before(best.Deadline) {
			best = st
			found = true
		}
	}
	return best, found, sawStale
}

// readDelegationWait returns the earliest active (unexpired at now) wait
// deadline recorded for delegation id under waits/*.json (or Postgres
// qm_core.idempotency_keys), if any. Expired or orphaned sidecars from crashed
// waiters are ignored so they never shadow live waiters or persisted deadlines,
// and expired records past the sweep TTL trigger a best-effort bounded sweep.
func readDelegationWait(id string, now time.Time) (delegationWaitState, bool) {
	if validDelegationID(id) != nil {
		return delegationWaitState{}, false
	}
	var cutoff time.Time
	if !now.IsZero() {
		cutoff = now.UTC().Add(-delegationWaitSweepTTL)
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return delegationWaitState{}, false
	} else if ok {
		waits, lerr := rt.listDelegationWaits(context.Background(), id)
		if lerr != nil {
			return delegationWaitState{}, false
		}
		best, found, sawStale := selectActiveDelegationWait(waits, now, cutoff)
		if sawStale {
			maybeSweepStaleDelegationWaits(now)
		}
		return best, found
	}
	best, found, sawStale := readLegacyDelegationWait(id, now, cutoff)
	if sawStale {
		maybeSweepStaleDelegationWaits(now)
	}
	return best, found
}

func readLegacyDelegationWait(id string, now, cutoff time.Time) (best delegationWaitState, found, sawStale bool) {
	entries, err := os.ReadDir(delegationWaitsDir(id))
	if err != nil {
		return delegationWaitState{}, false, false
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(delegationWaitsDir(id), e.Name())
		st, ok := readDelegationWaitFile(path)
		if !ok {
			if !cutoff.IsZero() {
				if fi, serr := os.Stat(path); serr == nil && !fi.ModTime().UTC().After(cutoff) {
					sawStale = true
				}
			}
			continue
		}
		if !now.Before(st.Deadline) {
			if !cutoff.IsZero() && !st.Deadline.After(cutoff) {
				sawStale = true
			}
			continue
		}
		if !found || st.Deadline.Before(best.Deadline) {
			best = st
			found = true
		}
	}
	return best, found, sawStale
}

// loadDelegationWaits reads active (unexpired at now) wait sidecars for every
// open delegation in ds, running a throttled bounded sweep of stale wait
// records when now is set.
func loadDelegationWaits(ds []Delegation, now time.Time) map[string]delegationWaitState {
	maybeSweepStaleDelegationWaits(now)
	var out map[string]delegationWaitState
	for _, d := range ds {
		if d.Terminal {
			continue
		}
		if st, ok := readDelegationWait(d.ID, now); ok {
			if out == nil {
				out = map[string]delegationWaitState{}
			}
			out[d.ID] = st
		}
	}
	return out
}

// delegationEffectiveDeadline returns the earliest active deadline for an open
// delegation, combining its persisted spec Deadline (which continues reporting
// expired once passed) and any live, unexpired --wait sidecar at now. Terminal
// delegations return false.
func delegationEffectiveDeadline(d Delegation, wait *delegationWaitState, now time.Time) (deadline time.Time, source string, ok bool) {
	if d.Terminal {
		return time.Time{}, "", false
	}
	if d.Deadline != nil && !d.Deadline.IsZero() {
		deadline = d.Deadline.UTC()
		source = "deadline"
		ok = true
	}
	if wait != nil && !wait.Deadline.IsZero() {
		w := wait.Deadline.UTC()
		if now.Before(w) && (!ok || !w.After(deadline)) {
			deadline = w
			source = "wait"
			ok = true
		}
	}
	return deadline, source, ok
}

// WaitDelegation polls a delegation every pollInterval (500ms when zero or
// less) until it finishes or ctx ends, returning the last state read and,
// on cancellation, ctx's error. When ctx carries a deadline and the delegation
// is still open, WaitDelegation publishes a temporary wait sidecar so context
// and wakeup headers can surface the live countdown while it waits.
func WaitDelegation(ctx context.Context, id string, pollInterval time.Duration) (Delegation, error) {
	if pollInterval <= 0 {
		pollInterval = delegationDefaultPoll
	}
	d, err := GetDelegation(id)
	if err != nil {
		return d, err
	}
	if d.Terminal {
		return d, nil
	}
	if err := ctx.Err(); err != nil {
		return d, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		unregister := registerDelegationWait(id, deadline)
		defer unregister()
	}
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return d, ctx.Err()
		case <-t.C:
		}
		d, err = GetDelegation(id)
		if err != nil {
			return d, err
		}
		if d.Terminal {
			return d, nil
		}
	}
}

// Delegation lifecycle stamps. A delegation's record already holds most of
// its hops: created_at, a pi-rpc Layer 2's delivery (the queued -> running
// event quartermaster-exec writes as it hands the delegation over), and
// Layer 2's replies (its parked and final events). Two hops have no stamp in
// it: a herdr-backed Layer 2's delivery, which happens when the ticker hands
// it a queued brief, and the desk session's acknowledgment of the result
// (`desk ack`). Those two go to an append-only sidecar,
// <state>/desk/delegation-stamps.jsonl, one {"id","mark","at"} line each,
// beside the store rather than in it: a stamp then needs no store schema
// change, and no build reading the store, older or newer, ever meets a
// record it does not know. Only `quartermaster desk metrics` reads them, and
// a stamp that fails to write costs a metric, never the delivery or the ack.

const (
	delegationStampDelivered = "delivered"
	delegationStampAcked     = "acked"
)

// delegationStamp is one line of the stamps sidecar.
type delegationStamp struct {
	ID   string    `json:"id"`
	Mark string    `json:"mark"`
	At   time.Time `json:"at"`
}

// delegationStamps are one delegation's sidecar stamps, each the earliest
// recorded.
type delegationStamps struct {
	Delivered time.Time
	Acked     time.Time
}

func delegationStampsPath() string {
	return filepath.Join(deskStateDir(), "delegation-stamps.jsonl")
}

// stampDelegations appends a mark stamp at at for each valid id, in one
// write to the O_APPEND sidecar, so concurrent stampers never interleave
// lines. Like appendDelegationEvent, it starts on a fresh line after a torn
// one, so a crashed writer's partial line never fuses with the next stamp.
func stampDelegations(ids []string, mark string, at time.Time) error {
	var buf bytes.Buffer
	for _, id := range ids {
		if validDelegationID(id) != nil {
			continue
		}
		b, err := json.Marshal(delegationStamp{ID: id, Mark: mark, At: at.UTC()})
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if buf.Len() == 0 {
		return nil
	}
	if err := ensurePrivateDir(deskStateDir()); err != nil {
		return err
	}
	f, err := os.OpenFile(delegationStampsPath(), os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	out := buf.Bytes()
	if fi, serr := f.Stat(); serr == nil && fi.Size() > 0 {
		var last [1]byte
		if _, rerr := f.ReadAt(last[:], fi.Size()-1); rerr == nil && last[0] != '\n' {
			out = append([]byte{'\n'}, out...)
		}
	}
	_, err = f.Write(out)
	return errors.Join(err, f.Close())
}

// readDelegationStamps reads the sidecar into each delegation's earliest
// stamps. A missing sidecar is no stamps; a line it can't read is skipped.
func readDelegationStamps() (map[string]delegationStamps, error) {
	out := map[string]delegationStamps{}
	f, err := os.Open(delegationStampsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	earliest := func(cur, at time.Time) time.Time {
		if cur.IsZero() || at.Before(cur) {
			return at
		}
		return cur
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var s delegationStamp
		if json.Unmarshal(bytes.TrimSpace(sc.Bytes()), &s) != nil || s.At.IsZero() || validDelegationID(s.ID) != nil {
			continue
		}
		cur := out[s.ID]
		switch s.Mark {
		case delegationStampDelivered:
			cur.Delivered = earliest(cur.Delivered, s.At)
		case delegationStampAcked:
			cur.Acked = earliest(cur.Acked, s.At)
		default:
			continue
		}
		out[s.ID] = cur
	}
	return out, sc.Err()
}

// stampDelegationsDelivered stamps delivered on each queued delegation not
// stamped yet, now that a brief reached a herdr-backed Layer 2: its brief
// sends it to `coordinator status`, which lists every queued delegation. A
// herdr-backed Layer 2 moves a delegation out of queued only by replying, so
// queued is exactly the ones it had not taken up. Action delegations are the
// supervisor's, not Layer 2's.
func stampDelegationsDelivered(now time.Time) error {
	active, err := ActiveDelegations()
	if err != nil {
		return err
	}
	var queued []string
	for _, d := range active {
		if d.State == DelegationQueued && d.CreatedBy != actionCreator {
			queued = append(queued, d.ID)
		}
	}
	if len(queued) == 0 {
		return nil
	}
	stamps, err := readDelegationStamps()
	if err != nil {
		return err
	}
	queued = slices.DeleteFunc(queued, func(id string) bool { return !stamps[id].Delivered.IsZero() })
	return stampDelegations(queued, delegationStampDelivered, now)
}

// stampDeskAcks stamps acked on each delegation whose result is among the
// pending desk items the desk session just archived (files).
func stampDeskAcks(items []DeskEventItem, files []string, now time.Time) error {
	var ids []string
	for _, it := range items {
		if deskDelegationResult(it.Kind) && it.DelegationID != "" && slices.Contains(files, it.File) && !slices.Contains(ids, it.DelegationID) {
			ids = append(ids, it.DelegationID)
		}
	}
	return stampDelegations(ids, delegationStampAcked, now)
}

// delegationLifecycle is when a delegation passed each hop between the
// desk session and Layer 2; a zero time is a hop not (yet) recorded.
type delegationLifecycle struct {
	Created time.Time
	// Delivered is when Layer 2 got it: the sidecar's stamp, or a pi-rpc
	// Layer 2's queued -> running event, whichever is earlier.
	Delivered time.Time
	// Replied is Layer 2's first reply: its first parked or final event,
	// leaving out the ticker parking a stalled delegation and a cancel.
	Replied time.Time
	// Acked is when the desk session acknowledged its result.
	Acked time.Time
}

func delegationLifecycleOf(d Delegation, s delegationStamps) delegationLifecycle {
	lc := delegationLifecycle{Created: d.CreatedAt, Delivered: s.Delivered, Acked: s.Acked}
	for _, e := range d.Events {
		switch {
		case e.At.IsZero():
		case e.State == DelegationRunning && e.By == coordinatorExecActor:
			if lc.Delivered.IsZero() || e.At.Before(lc.Delivered) {
				lc.Delivered = e.At
			}
		case lc.Replied.IsZero() && !e.Canceled && e.By != stallFlipBy &&
			(e.State == DelegationParked || delegationTerminal(e.State)):
			lc.Replied = e.At
		}
	}
	return lc
}
