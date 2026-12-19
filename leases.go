package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Leases are step-scoped holds on a shared resource ("iac:example-stack"),
// taken by a worker for its task before a step that must not run twice at
// once, and given back after it. They are advisory, like the autonomy dial:
// nothing refuses a step for want of a lease, and the task-lifetime
// lock:<name> label (resourcelock.go) stays what dispatch checks.
//
// Each resource has one directory, leases/<sha256(resource)>/, holding:
//
//	lease.json   the current (or last) lease, replaced by atomic rename
//	events.jsonl every transition, fsynced
//	fence        the last fencing token issued for the resource
//	lock         the flock every transition holds
//
// The fencing token only rises, across release, expiry and re-acquire, so
// a step that records the token it acted under shows a stale holder after
// the fact. The ticker is the only driver of time: a tick hook expires a
// lease at its TTL, releases it early when its holder's task closes or its
// worker, once seen, has been gone past a grace period, and wakes the
// workers waiting on it (a watch of kind lease) in the same pass.

// Lease states.
const (
	leaseHeld     = "held"
	leaseReleased = "released"
	leaseExpired  = "expired"
)

// Why a lease ended.
const (
	leaseEndReleased      = "released"       // its holder gave it back
	leaseEndTTL           = "ttl"            // its TTL passed
	leaseEndHolderClosed  = "holder_closed"  // its holder's task closed
	leaseEndHolderMissing = "holder_missing" // its holder's task does not exist
	leaseEndHolderGone    = "holder_gone"    // its holder's worker, once seen, was gone past the grace period
)

const (
	leaseTTLDefault  = 30 * time.Minute
	leaseTTLMin      = time.Minute
	leaseTTLMax      = 24 * time.Hour
	leasePurposeMax  = 200 // runes
	leaseHolderGrace = 15 * time.Minute
)

// leaseResourceRE is what a resource name may be: by convention
// iac:<stack>, deploy:<service>, ci:<workflow>.
var leaseResourceRE = regexp.MustCompile(`^[a-z][a-z0-9_.:/-]{0,95}$`)

// leaseHolder is who holds a lease.
type leaseHolder struct {
	Task string `json:"bead"` // compat: phase B (#434)
}

// leaseRecord is a lease as stored in lease.json and returned.
type leaseRecord struct {
	V        int         `json:"v"`
	ID       string      `json:"id"`
	Resource string      `json:"resource"`
	Holder   leaseHolder `json:"holder"`
	// Purpose is English: stored verbatim, never matched by code, and never
	// put into a prompt to another worker.
	Purpose    string     `json:"purpose,omitempty"`
	Fencing    int64      `json:"fencing"`
	State      string     `json:"state"`
	TTLSeconds int64      `json:"ttl_seconds,omitempty"`
	AcquiredAt time.Time  `json:"acquired_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	RenewedAt  *time.Time `json:"renewed_at,omitempty"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	EndReason  string     `json:"end_reason,omitempty"`
	By         *qmpActor  `json:"by,omitempty"`
	// HolderSeenAt is when the holder's worker was first seen: at acquire
	// when it took the lease itself, or by the ticker. Only a worker once
	// seen can be judged gone.
	HolderSeenAt *time.Time `json:"holder_seen_at,omitempty"`
	// HolderMissingSince is when the ticker first saw the holder's worker
	// gone; it is cleared when the worker is seen again.
	HolderMissingSince *time.Time `json:"holder_missing_since,omitempty"`
}

// heldAt reports whether l holds its resource at now: held, and before its
// expiry. A held lease past its expiry is free to take before the ticker
// marks it expired.
func (l leaseRecord) heldAt(now time.Time) bool {
	return l.State == leaseHeld && now.Before(l.ExpiresAt)
}

// leaseEvent is one line of a resource's events.jsonl.
type leaseEvent struct {
	V         int        `json:"v"`
	At        time.Time  `json:"at"`
	Event     string     `json:"event"` // acquired, renewed, released, expired
	Lease     string     `json:"lease"`
	Resource  string     `json:"resource"`
	Holder    string     `json:"holder"`
	Fencing   int64      `json:"fencing"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	By        *qmpActor  `json:"by,omitempty"`
}

// leaseResult is what acquire, renew and release return: the lease, what
// the call did, and whether a keyed acquire was a repeat.
type leaseResult struct {
	leaseRecord
	// Outcome: acquired, already_held, renewed, released, already_ended.
	Outcome string `json:"outcome"`
	Deduped bool   `json:"deduped,omitempty"`
}

// leaseAcquireRequest is one acquire. Its digest (without key) binds an
// idempotency key in the lease family.
type leaseAcquireRequest struct {
	V          int    `json:"v"`
	Resource   string `json:"resource"`
	Task       string `json:"bead"` // compat: phase B (#434)
	TTLSeconds int64  `json:"ttl_seconds"`
	Purpose    string `json:"purpose,omitempty"`
	Key        string `json:"key,omitempty"`
}

func leasesDir() string { return filepath.Join(stateDir(), "leases") }

// leaseDirFor is resource's directory: named by hash, so a resource's
// slashes and colons never reach a path.
func leaseDirFor(resource string) string {
	return filepath.Join(leasesDir(), sha256Hex([]byte(resource)))
}

func checkLeaseResource(resource string) error {
	if !leaseResourceRE.MatchString(resource) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "resource", "pattern": leaseResourceRE.String()},
			"resource %q must match %s (iac:<stack>, deploy:<service>, ci:<workflow>)", resource, leaseResourceRE.String())
	}
	return nil
}

// checkLeaseTTL refuses a TTL outside leaseTTLMin..leaseTTLMax.
func checkLeaseTTL(ttl time.Duration) error {
	if ttl < leaseTTLMin || ttl > leaseTTLMax {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "ttl", "min": leaseTTLMin.String(), "max": leaseTTLMax.String()},
			"ttl %s is outside %s to %s", ttl, leaseTTLMin, leaseTTLMax)
	}
	return nil
}

func withLeaseLock(dir string, fn func() error) error {
	return withFlock(dir, filepath.Join(dir, "lock"), fn)
}

func withLeaseLockFor(resource, dir string, fn func() error) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.ops.WithLeaseLock(context.Background(), resource, fn)
	}
	return withLeaseLock(dir, fn)
}

func readLeaseFor(resource, dir string) (*leaseRecord, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		sl, gerr := rt.ops.GetLease(context.Background(), resource)
		if gerr != nil || sl == nil {
			return nil, gerr
		}
		l, cerr := storeConvert[leaseRecord](sl)
		if cerr != nil {
			return nil, cerr
		}
		return &l, nil
	}
	return readLease(dir)
}

func writeLeaseFor(resource, dir string, l leaseRecord) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sl, cerr := storeConvert[store.ResourceLease](l)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveLease(context.Background(), sl)
	}
	return writeLease(dir, l)
}

func readFenceFor(resource, dir string) (int64, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return 0, err
	} else if ok {
		return rt.ops.ReadLeaseFence(context.Background(), resource)
	}
	return readFence(dir)
}

func writeFenceFor(resource, dir string, n int64) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.setLeaseFence(context.Background(), resource, n)
	}
	return writeFence(dir, n)
}

func appendLeaseEventFor(resource, dir string, e leaseEvent) error {
	e.V = qmpVersion
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		se, cerr := storeConvert[store.ResourceLeaseEvent](e)
		if cerr != nil {
			return cerr
		}
		return rt.ops.AppendLeaseEvent(context.Background(), resource, se)
	}
	return appendLeaseEvent(dir, e)
}

// readLease is dir's lease.json, nil when none was ever written.
func readLease(dir string) (*leaseRecord, error) {
	b, err := os.ReadFile(filepath.Join(dir, "lease.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var l leaseRecord
	if err := json.Unmarshal(b, &l); err != nil || l.ID == "" {
		return nil, fmt.Errorf("lease record %s is corrupt", filepath.Join(dir, "lease.json"))
	}
	return &l, nil
}

func writeLease(dir string, l leaseRecord) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return writeAtomicPrivate(filepath.Join(dir, "lease.json"), append(b, '\n'))
}

// readFence is the last fencing token issued in dir, 0 before the first.
// A fence that does not parse is an error: guessing could issue a token
// that does not rise.
func readFence(dir string) (int64, error) {
	b, err := os.ReadFile(filepath.Join(dir, "fence"))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("lease fence %s is corrupt", filepath.Join(dir, "fence"))
	}
	return n, nil
}

func writeFence(dir string, n int64) error {
	return writeAtomicPrivate(filepath.Join(dir, "fence"), []byte(strconv.FormatInt(n, 10)+"\n"))
}

func appendLeaseEvent(dir string, e leaseEvent) error {
	e.V = qmpVersion
	return appendPrivateJSONL(filepath.Join(dir, "events.jsonl"), e)
}

// readLeaseEvents is dir's transitions, oldest first; a line that does not
// parse is skipped.
func readLeaseEvents(dir string) ([]leaseEvent, error) {
	b, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []leaseEvent
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		var e leaseEvent
		if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &e) != nil {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// leaseQMPKind is the protocol event kind of a lease transition.
func leaseQMPKind(event string) string {
	switch event {
	case "acquired":
		return qmpEventLeaseAcquired
	case leaseExpired:
		return qmpEventLeaseExpired
	case leaseReleased:
		return qmpEventLeaseReleased
	}
	return "lease." + event
}

// emitLeaseEvent announces a transition already recorded in events.jsonl.
func emitLeaseEvent(e leaseEvent, text string) {
	data, _ := json.Marshal(map[string]any{"resource": e.Resource, "fencing": e.Fencing, "reason": e.Reason, "expires_at": e.ExpiresAt})
	_, _ = qmpEmit(qmpEvent{
		Kind: leaseQMPKind(e.Event), At: e.At, Audience: []string{"coordinator"},
		Subject: qmpSubject{Task: e.Holder, Lease: e.Lease},
		Data:    data,
		Text:    text,
	})
}

// endLeaseLocked ends l (held) as state for reason, in dir whose lock the
// caller holds, and returns the event to announce once the lock is let go.
func endLeaseLocked(dir string, l *leaseRecord, state, reason string, by *qmpActor, now time.Time) (leaseEvent, error) {
	ended := now
	l.State, l.EndReason, l.EndedAt, l.HolderMissingSince = state, reason, &ended, nil
	if err := writeLeaseFor(l.Resource, dir, *l); err != nil {
		return leaseEvent{}, err
	}
	e := leaseEvent{At: now, Event: state, Lease: l.ID, Resource: l.Resource, Holder: l.Holder.Task, Fencing: l.Fencing, Reason: reason, By: by}
	return e, appendLeaseEventFor(l.Resource, dir, e)
}

// leaseHeldError is lease_held for l, which holds what the caller asked for.
func leaseHeldError(l leaseRecord) *qmpError {
	details := map[string]any{
		"resource": l.Resource, "lease": l.ID, "holder": l.Holder,
		"expires_at": l.ExpiresAt.UTC().Format(time.RFC3339),
	}
	if l.Purpose != "" {
		details["purpose"] = l.Purpose
	}
	return qmpErr(qmpLeaseHeld, details, "%s is held by %s until %s (%s); wait with --wait, or stop",
		l.Resource, l.Holder.Task, l.ExpiresAt.UTC().Format(time.RFC3339), l.ID)
}

// acquireLease takes req.Resource for req.Task, or returns lease_held
// naming the holder and its expiry. A holder asking again gets its lease
// back unchanged (already_held); renew extends it. A held lease past its
// expiry is marked expired and taken. With a key it runs once per key.
func acquireLease(req leaseAcquireRequest, by *qmpActor, now time.Time) (leaseResult, error) {
	if req.V == 0 {
		req.V = qmpVersion
	}
	if err := qmpCheckVersion(req.V); err != nil {
		return leaseResult{}, err
	}
	if err := checkLeaseResource(req.Resource); err != nil {
		return leaseResult{}, err
	}
	if err := checkCoordTask(compatTaskKey, req.Task); err != nil {
		return leaseResult{}, err
	}
	if req.TTLSeconds == 0 {
		req.TTLSeconds = int64(leaseTTLDefault / time.Second)
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if err := checkLeaseTTL(ttl); err != nil {
		return leaseResult{}, err
	}
	purpose, err := qmpText("purpose", req.Purpose, leasePurposeMax)
	if err != nil {
		return leaseResult{}, err
	}
	req.Purpose = purpose
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	dir := leaseDirFor(req.Resource)
	res, deduped, err := qmpIdempotent(qmpFamilyLease, req.Key, req, qmpIDLease, now, func(id string) (leaseResult, error) {
		var res leaseResult
		var announce []leaseEvent
		err := withLeaseLockFor(req.Resource, dir, func() error {
			cur, err := readLeaseFor(req.Resource, dir)
			if err != nil {
				return err
			}
			if cur != nil && cur.ID == id { // an interrupted keyed acquire already took it
				res = leaseResult{leaseRecord: *cur, Outcome: "acquired"}
				return nil
			}
			if cur != nil && cur.State == leaseHeld {
				if cur.heldAt(now) {
					if cur.Holder.Task == req.Task {
						res = leaseResult{leaseRecord: *cur, Outcome: "already_held"}
						return nil
					}
					return leaseHeldError(*cur)
				}
				sys := qmpSystemActor("lease.ttl")
				e, err := endLeaseLocked(dir, cur, leaseExpired, leaseEndTTL, &sys, now)
				if err != nil {
					return err
				}
				announce = append(announce, e)
			}
			fence, err := readFenceFor(req.Resource, dir)
			if err != nil {
				return err
			}
			if cur != nil {
				fence = max(fence, cur.Fencing)
			}
			l := leaseRecord{
				V: qmpVersion, ID: id, Resource: req.Resource, Holder: leaseHolder{Task: req.Task},
				Purpose: req.Purpose, Fencing: fence + 1, State: leaseHeld, TTLSeconds: req.TTLSeconds,
				AcquiredAt: now, ExpiresAt: now.Add(ttl), By: by,
			}
			if leaseByHolder(by, req.Task) {
				seen := now
				l.HolderSeenAt = &seen
			}
			// The fence goes down first: a crash after it skips a token, and
			// a skipped token still rises.
			if err := writeFenceFor(req.Resource, dir, l.Fencing); err != nil {
				return err
			}
			if err := writeLeaseFor(req.Resource, dir, l); err != nil {
				return err
			}
			exp := l.ExpiresAt
			e := leaseEvent{At: now, Event: "acquired", Lease: l.ID, Resource: l.Resource, Holder: l.Holder.Task, Fencing: l.Fencing, ExpiresAt: &exp, By: by}
			if err := appendLeaseEventFor(req.Resource, dir, e); err != nil {
				return err
			}
			announce = append(announce, e)
			res = leaseResult{leaseRecord: l, Outcome: "acquired"}
			return nil
		})
		for _, e := range announce {
			emitLeaseEvent(e, leaseEventText(e))
		}
		return res, err
	})
	res.Deduped = deduped
	if deduped && err == nil {
		res.leaseRecord, err = leaseNow(res.leaseRecord)
	}
	return res, err
}

// leaseByHolder reports an actor that is the holder's own worker.
func leaseByHolder(by *qmpActor, task string) bool {
	return by != nil && by.Kind == qmpKindWorker && by.Task == task
}

// leaseNow is l as it stands now: a keyed repeat returns the lease its key
// first took, which may since have been renewed, released or expired.
func leaseNow(l leaseRecord) (leaseRecord, error) {
	found, ok, err := findLease(l.ID)
	if err != nil || !ok {
		return l, err
	}
	if found.Current != nil && found.Current.ID == l.ID {
		return *found.Current, nil
	}
	if e := found.Last; e != nil && (e.Event == leaseReleased || e.Event == leaseExpired) {
		at := e.At
		l.State, l.EndReason, l.EndedAt = e.Event, e.Reason, &at
	}
	return l, nil
}

// leaseEventText is a transition in one English line, from typed fields.
func leaseEventText(e leaseEvent) string {
	switch e.Event {
	case "acquired":
		return fmt.Sprintf("%s acquired by %s (fencing %d)", e.Resource, e.Holder, e.Fencing)
	case "renewed":
		return fmt.Sprintf("%s renewed by %s (fencing %d)", e.Resource, e.Holder, e.Fencing)
	}
	return fmt.Sprintf("%s %s from %s (%s, fencing %d)", e.Resource, e.Event, e.Holder, e.Reason, e.Fencing)
}

// leaseFound is where findLease found a lease id.
type leaseFound struct {
	Dir      string
	Resource string
	Current  *leaseRecord // the resource's lease.json
	// Last is the id's last transition, when the id is no longer current.
	Last *leaseEvent
}

// findLease finds lease id: as a resource's current lease, or in a
// resource's history. ok is false when no resource ever had it.
func findLease(id string) (leaseFound, bool, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return leaseFound{}, false, err
	} else if ok {
		return rt.findLease(context.Background(), id)
	}
	entries, err := os.ReadDir(leasesDir())
	if errors.Is(err, fs.ErrNotExist) {
		return leaseFound{}, false, nil
	}
	if err != nil {
		return leaseFound{}, false, err
	}
	var hist []leaseFound
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(leasesDir(), ent.Name())
		cur, err := readLease(dir)
		if err != nil {
			return leaseFound{}, false, err
		}
		if cur != nil && cur.ID == id {
			return leaseFound{Dir: dir, Current: cur}, true, nil
		}
		events, err := readLeaseEvents(dir)
		if err != nil {
			return leaseFound{}, false, err
		}
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Lease == id {
				e := events[i]
				hist = append(hist, leaseFound{Dir: dir, Current: cur, Last: &e})
				break
			}
		}
	}
	if len(hist) > 0 {
		return hist[0], true, nil
	}
	return leaseFound{}, false, nil
}

// checkLeaseID refuses an id that is not a lease id.
func checkLeaseID(id string) error {
	if !qmpValidID(qmpIDLease, id) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "lease"}, "%q is not a lease id (lse-<12 hex>)", id)
	}
	return nil
}

func leaseNotFound(id string) *qmpError {
	return qmpErr(qmpNotFound, map[string]any{"lease": id}, "no lease %s; `quartermaster lease show <resource>` shows a resource's lease", id)
}

func leaseNotYours(l leaseRecord, task string) *qmpError {
	return qmpErr(qmpNotAuthorized, map[string]any{"lease": l.ID, "resource": l.Resource, "holder": l.Holder},
		"%s on %s is held by %s, not %s; only its holder renews or releases it", l.ID, l.Resource, l.Holder.Task, task)
}

// releaseLease gives back lease id held by task. Releasing a lease that
// already ended changes nothing and says so.
func releaseLease(id, task string, by *qmpActor, now time.Time) (leaseResult, error) {
	if err := checkLeaseID(id); err != nil {
		return leaseResult{}, err
	}
	if err := checkCoordTask(compatTaskKey, task); err != nil {
		return leaseResult{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	found, ok, err := findLease(id)
	if err != nil {
		return leaseResult{}, err
	}
	if !ok {
		return leaseResult{}, leaseNotFound(id)
	}
	var res leaseResult
	var announce *leaseEvent
	foundRes := found.Resource
	if foundRes == "" && found.Current != nil {
		foundRes = found.Current.Resource
	} else if foundRes == "" && found.Last != nil {
		foundRes = found.Last.Resource
	}
	err = withLeaseLockFor(foundRes, found.Dir, func() error {
		cur, err := readLeaseFor(foundRes, found.Dir)
		if err != nil {
			return err
		}
		if cur == nil || cur.ID != id {
			// It ended and the resource moved on.
			if found.Last != nil && found.Last.Holder != task {
				return qmpErr(qmpNotAuthorized, map[string]any{"lease": id, "holder": leaseHolder{Task: found.Last.Holder}},
					"%s was held by %s, not %s", id, found.Last.Holder, task)
			}
			res = leaseResult{Outcome: "already_ended"}
			res.V, res.ID, res.State = qmpVersion, id, leaseReleased
			if found.Last != nil {
				res.Resource, res.Holder, res.Fencing = found.Last.Resource, leaseHolder{Task: found.Last.Holder}, found.Last.Fencing
				if found.Last.Event == leaseExpired {
					res.State, res.EndReason = leaseExpired, found.Last.Reason
				} else if found.Last.Event == leaseReleased {
					res.EndReason = found.Last.Reason
				}
			}
			return nil
		}
		if cur.Holder.Task != task {
			return leaseNotYours(*cur, task)
		}
		if cur.State != leaseHeld {
			res = leaseResult{leaseRecord: *cur, Outcome: "already_ended"}
			return nil
		}
		e, err := endLeaseLocked(found.Dir, cur, leaseReleased, leaseEndReleased, by, now)
		if err != nil {
			return err
		}
		announce = &e
		res = leaseResult{leaseRecord: *cur, Outcome: "released"}
		return nil
	})
	if announce != nil {
		emitLeaseEvent(*announce, leaseEventText(*announce))
	}
	return res, err
}

// renewLease extends lease id, held by task, to now+ttl (its own TTL when
// ttl is 0). A lease past its expiry is not renewed: it is marked expired
// and the holder acquires the resource again, under a new fencing token.
func renewLease(id, task string, ttl time.Duration, by *qmpActor, now time.Time) (leaseResult, error) {
	if err := checkLeaseID(id); err != nil {
		return leaseResult{}, err
	}
	if err := checkCoordTask(compatTaskKey, task); err != nil {
		return leaseResult{}, err
	}
	if ttl != 0 {
		if err := checkLeaseTTL(ttl); err != nil {
			return leaseResult{}, err
		}
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	found, ok, err := findLease(id)
	if err != nil {
		return leaseResult{}, err
	}
	if !ok {
		return leaseResult{}, leaseNotFound(id)
	}
	var res leaseResult
	var announce *leaseEvent
	foundRes := found.Resource
	if foundRes == "" && found.Current != nil {
		foundRes = found.Current.Resource
	} else if foundRes == "" && found.Last != nil {
		foundRes = found.Last.Resource
	}
	err = withLeaseLockFor(foundRes, found.Dir, func() error {
		cur, err := readLeaseFor(foundRes, found.Dir)
		if err != nil {
			return err
		}
		if cur == nil || cur.ID != id {
			details := map[string]any{"lease": id, "state": "ended"}
			if found.Last != nil {
				details["resource"] = found.Last.Resource
			}
			return qmpErr(qmpNotFound, details, "%s has ended; acquire the resource again", id)
		}
		if cur.Holder.Task != task {
			return leaseNotYours(*cur, task)
		}
		if cur.State == leaseHeld && !cur.heldAt(now) {
			sys := qmpSystemActor("lease.ttl")
			e, err := endLeaseLocked(found.Dir, cur, leaseExpired, leaseEndTTL, &sys, now)
			if err != nil {
				return err
			}
			announce = &e
		}
		if cur.State != leaseHeld {
			return qmpErr(qmpNotFound, map[string]any{"lease": id, "resource": cur.Resource, "state": cur.State, "end_reason": cur.EndReason},
				"%s on %s is %s (%s); acquire %s again for a new fencing token", id, cur.Resource, cur.State, cur.EndReason, cur.Resource)
		}
		d := ttl
		if d == 0 {
			d = time.Duration(cur.TTLSeconds) * time.Second
		}
		if d < leaseTTLMin || d > leaseTTLMax {
			d = leaseTTLDefault
		}
		renewed := now
		cur.ExpiresAt, cur.RenewedAt, cur.TTLSeconds, cur.HolderMissingSince = now.Add(d), &renewed, int64(d/time.Second), nil
		if cur.HolderSeenAt == nil && leaseByHolder(by, task) {
			cur.HolderSeenAt = &renewed
		}
		if err := writeLeaseFor(cur.Resource, found.Dir, *cur); err != nil {
			return err
		}
		exp := cur.ExpiresAt
		e := leaseEvent{At: now, Event: "renewed", Lease: cur.ID, Resource: cur.Resource, Holder: cur.Holder.Task, Fencing: cur.Fencing, ExpiresAt: &exp, By: by}
		if err := appendLeaseEventFor(cur.Resource, found.Dir, e); err != nil {
			return err
		}
		announce = &e
		res = leaseResult{leaseRecord: *cur, Outcome: "renewed"}
		return nil
	})
	if announce != nil {
		emitLeaseEvent(*announce, leaseEventText(*announce))
	}
	return res, err
}

// showLease is resource's current (or last) lease, not_found when it was
// never held.
func showLease(resource string) (leaseRecord, error) {
	if err := checkLeaseResource(resource); err != nil {
		return leaseRecord{}, err
	}
	l, err := readLeaseFor(resource, leaseDirFor(resource))
	if err != nil {
		return leaseRecord{}, err
	}
	if l == nil || l.Resource != resource {
		return leaseRecord{}, qmpErr(qmpNotFound, map[string]any{"resource": resource}, "%s has never been leased", resource)
	}
	return *l, nil
}

// listLeases is every resource's current (or last) lease, by resource.
func listLeases() ([]leaseRecord, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.ops.ListLeases(context.Background())
		if lerr != nil {
			return nil, lerr
		}
		if len(list) == 0 {
			return nil, nil
		}
		out, cerr := storeConvert[[]leaseRecord](list)
		if cerr != nil {
			return nil, cerr
		}
		slices.SortFunc(out, func(a, b leaseRecord) int { return strings.Compare(a.Resource, b.Resource) })
		return out, nil
	}
	entries, err := os.ReadDir(leasesDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []leaseRecord
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		l, err := readLease(filepath.Join(leasesDir(), ent.Name()))
		if err != nil {
			return nil, err
		}
		if l != nil && ent.Name() == sha256Hex([]byte(l.Resource)) {
			out = append(out, *l)
		}
	}
	slices.SortFunc(out, func(a, b leaseRecord) int { return strings.Compare(a.Resource, b.Resource) })
	return out, nil
}

// ---------------------------------------------------------------------------
// The ticker: expiry and holder liveness

func init() {
	registerTickHook(tickHook{Name: "leases", Run: leaseTickHook})
}

// leaseTickHook ends the leases whose time or holder is gone and wakes the
// workers waiting on them in the same pass. A state directory without
// leases is not touched.
func leaseTickHook(t Ticker, p tickPass) error {
	pg, pgErr := runtimeStoreIsPostgres()
	if pgErr != nil {
		return pgErr
	}
	if !pg {
		if _, err := os.Stat(leasesDir()); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	env := t.leaseWatchEnv(p.Now)
	ended, err := reapLeases(p, env.Show)
	for _, l := range ended {
		t.log.Printf("lease %s on %s %s (%s)", l.ID, l.Resource, l.State, l.EndReason)
	}
	if len(ended) > 0 {
		outcomes, werr := runWatchesPassOf(t.cfg, env, p.Threads, p.Agents, watchFilter{Kinds: []WatchKind{WatchKindLease}}, false)
		for _, o := range outcomes {
			if o.Action == "triggered" {
				t.log.Printf("watch %s (%s) triggered: %s", o.Watch.ID, o.Watch.Task, o.Watch.Evidence)
			}
		}
		err = errors.Join(err, werr)
	}
	return err
}

// leaseWatchEnv is the watch environment the ticker's own watch pass uses.
func (t Ticker) leaseWatchEnv(now time.Time) WatchEnv {
	var env WatchEnv
	if t.watchEnv != nil {
		env = *t.watchEnv
	} else {
		env = liveWatchEnv(t.cfg, t.herdr)
	}
	if env.Now == nil {
		env.Now = func() time.Time { return now }
	}
	if env.Logf == nil && t.log != nil {
		env.Logf = t.log.Printf
	}
	return env
}

// Holder liveness, as one pass sees it.
const (
	holderPresent = "present" // its worker is running
	holderAbsent  = "absent"  // no worker, and every local agent was listed
	holderClosed  = "closed"  // its task is closed
	holderMissing = "missing" // its task does not exist
	holderUnknown = "unknown" // this pass cannot tell
)

// leaseHolderState is what pass p knows of task's liveness. A task on
// another host, or owned by the headless coordinator, has no worker this
// machine lists, so its worker is never judged gone; its task closing still
// counts.
func leaseHolderState(p tickPass, task string, nonClosed map[string]Task, threads map[string]Thread, show func(string) (Task, error)) string {
	b, ok := nonClosed[task]
	if !ok {
		if show == nil {
			return holderUnknown
		}
		got, err := show(task)
		switch {
		case errors.Is(err, errTaskNotFound):
			return holderMissing
		case err != nil:
			return holderUnknown
		case got.Status == StatusClosed:
			return holderClosed
		}
		b = got
	}
	if h := taskHost(b); (h != "" && h != localHost) || headlessOwned(task) {
		return holderUnknown
	}
	if th, ok := threads[task]; ok {
		if th.Agent != nil {
			return holderPresent
		}
		if th.AgentUnknown {
			return holderUnknown
		}
	}
	if _, ok := p.Agents[agentName(task)]; ok {
		return holderPresent
	}
	if !p.AgentsComplete {
		return holderUnknown
	}
	return holderAbsent
}

// reapLeases ends every held lease that pass p finds past its expiry
// (expired), whose holder's task closed or does not exist, or whose
// holder's worker, once seen, has been gone for leaseHolderGrace
// (released), and
// returns the leases it ended. Each decision is re-checked under the
// resource's lock against the lease it was made for.
func reapLeases(p tickPass, show func(string) (Task, error)) ([]leaseRecord, error) {
	var (
		candidates []leaseRecord
		errs       []error
	)
	if pg, pgErr := runtimeStoreIsPostgres(); pgErr != nil {
		return nil, pgErr
	} else if pg {
		list, lerr := listLeases()
		if lerr != nil {
			return nil, lerr
		}
		candidates = list
	} else {
		entries, err := os.ReadDir(leasesDir())
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			dir := filepath.Join(leasesDir(), ent.Name())
			l, rerr := readLease(dir)
			if rerr != nil {
				errs = append(errs, rerr)
				continue
			}
			if l != nil && ent.Name() == sha256Hex([]byte(l.Resource)) {
				candidates = append(candidates, *l)
			}
		}
	}
	now := p.Now.UTC()
	nonClosed := make(map[string]Task, len(p.AllTasks))
	for _, b := range p.AllTasks {
		nonClosed[b.ID] = b
	}
	threads := make(map[string]Thread, len(p.Threads))
	for _, th := range p.Threads {
		threads[th.Task.ID] = th
	}
	var ended []leaseRecord
	for i := range candidates {
		l := &candidates[i]
		if l.State != leaseHeld {
			continue
		}
		dir := leaseDirFor(l.Resource)
		state, reason, holder := leaseExpired, "", holderUnknown
		if !now.Before(l.ExpiresAt) {
			reason = leaseEndTTL
		} else {
			holder = leaseHolderState(p, l.Holder.Task, nonClosed, threads, show)
			switch holder {
			case holderClosed:
				state, reason = leaseReleased, leaseEndHolderClosed
			case holderMissing:
				state, reason = leaseReleased, leaseEndHolderMissing
			case holderAbsent:
				if l.HolderSeenAt != nil && l.HolderMissingSince != nil && now.Sub(*l.HolderMissingSince) >= leaseHolderGrace {
					state, reason = leaseReleased, leaseEndHolderGone
				}
			}
		}
		var announce *leaseEvent
		err := withLeaseLockFor(l.Resource, dir, func() error {
			cur, err := readLeaseFor(l.Resource, dir)
			if err != nil || cur == nil || cur.ID != l.ID || cur.State != leaseHeld || !cur.ExpiresAt.Equal(l.ExpiresAt) {
				return err // it moved on since it was read
			}
			if reason != "" {
				sys := qmpSystemActor("lease." + reason)
				e, err := endLeaseLocked(dir, cur, state, reason, &sys, now)
				if err != nil {
					return err
				}
				announce = &e
				ended = append(ended, *cur)
				return nil
			}
			// A worker never seen (the lease was taken for its task by
			// someone else, before it started) is not judged gone: its TTL
			// and its task closing bound the lease.
			switch {
			case holder == holderAbsent && cur.HolderSeenAt != nil && cur.HolderMissingSince == nil:
				since := now
				cur.HolderMissingSince = &since
			case holder == holderPresent && (cur.HolderSeenAt == nil || cur.HolderMissingSince != nil):
				if cur.HolderSeenAt == nil {
					seen := now
					cur.HolderSeenAt = &seen
				}
				cur.HolderMissingSince = nil
			default:
				return nil
			}
			return writeLeaseFor(cur.Resource, dir, *cur)
		})
		if err != nil {
			errs = append(errs, err)
		}
		if announce != nil {
			emitLeaseEvent(*announce, leaseEventText(*announce))
		}
	}
	return ended, errors.Join(errs...)
}

// ---------------------------------------------------------------------------
// Waiting

// LeaseWatchParams is a wait for a resource to be free.
type LeaseWatchParams struct {
	Resource string `json:"resource"`
}

func validateLeaseWatchParams(p *LeaseWatchParams) error {
	if p == nil {
		return errors.New("lease watches are registered with `quartermaster lease acquire <resource> --wait`")
	}
	return checkLeaseResource(p.Resource)
}

// evalLeaseWatch reports whether the watched resource is free for the
// waiter: never held, ended, past its expiry, or held by the waiter itself.
// Its evidence carries typed fields only, never the purpose.
func evalLeaseWatch(env WatchEnv, w Watch) (watchEvalResult, error) {
	p := w.Params.Lease
	if p == nil {
		return watchEvalResult{}, errors.New("missing lease params")
	}
	l, err := readLeaseFor(p.Resource, leaseDirFor(p.Resource))
	if err != nil {
		return watchEvalResult{}, err
	}
	now := env.now()
	var ev string
	switch {
	case l == nil:
		ev = p.Resource + " is free (never leased)"
	case l.State != leaseHeld:
		at := ""
		if l.EndedAt != nil {
			at = " at " + l.EndedAt.UTC().Format(time.RFC3339)
		}
		ev = fmt.Sprintf("%s is free: %s held by %s was %s%s (%s)", p.Resource, l.ID, l.Holder.Task, l.State, at, l.EndReason)
	case !l.heldAt(now):
		ev = fmt.Sprintf("%s is free: %s held by %s expired at %s", p.Resource, l.ID, l.Holder.Task, l.ExpiresAt.UTC().Format(time.RFC3339))
	case l.Holder.Task == w.Task:
		return watchEvalResult{Triggered: true, Evidence: fmt.Sprintf("%s is held by %s itself (%s, fencing %d)", p.Resource, w.Task, l.ID, l.Fencing)}, nil
	default:
		return watchEvalResult{}, nil
	}
	ev += fmt.Sprintf("; take it with `quartermaster lease acquire %s --task %s`", p.Resource, w.Task)
	return watchEvalResult{Triggered: true, Evidence: ev}, nil
}
