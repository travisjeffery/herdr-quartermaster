package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Desk events are the delegated desk session's inbox (coordinator_mode =
// "delegated"). The background coordinator keeps working <state>/inbox as in
// direct mode; the desk session hears only what needs the operator — a
// human-gated decision — and how the work it delegated ended. One JSON file
// per event under <state>/desk/events/, archived to done/ like the inbox,
// and never written in direct mode.

type DeskEventKind string

const (
	// DeskDecisionNeeded escalates what waits on the operator: an approval
	// prompt the background coordinator has not resolved, a needs_me
	// question it may not answer (RUN:, CRITICAL:, a stop line, or
	// missing evidence) or has left unanswered past its deadline, a safety
	// alert, or a question the background coordinator's own pi raised.
	DeskDecisionNeeded DeskEventKind = "decision_needed"
	// DeskDelegationDone and DeskDelegationFailed report the terminal
	// state of a delegation the desk session handed the background
	// coordinator.
	DeskDelegationDone   DeskEventKind = "delegation_done"
	DeskDelegationFailed DeskEventKind = "delegation_failed"
)

// Why a decision_needed item reached the operator. A needs_me question the
// background coordinator may not answer carries the shared gate's reason
// (needsMeGate*); a safety alert its inbox kind.
const (
	deskReasonPrompt            = "approval_prompt"
	deskReasonClassifierDenial  = "classifier_denial"
	deskReasonAgentBlocked      = "agent_blocked"
	deskReasonDeadline          = "unanswered_deadline"
	deskEventsDirName           = "events"
	deskEscalationsFile         = "escalations.json"
	deskCursorFile              = "cursor.json"
	deskCursorLockFile          = "cursor.lock"
	deskEventFileSuffix         = ".json"
	deskEventSlugFallback       = "fleet"
	deskEventMaxDelegationIDLen = 64
)

// DeskTapLink is one signed one-time answer link (tap.go). Option is the
// option number, 0 for the free-text link.
type DeskTapLink struct {
	Option  int       `json:"option,omitempty"`
	Label   string    `json:"label"`
	URL     string    `json:"url"`
	Expires time.Time `json:"expires"`
}

// DeskEventSource is the inbox item a decision_needed escalates.
type DeskEventSource struct {
	File string    `json:"file"`
	Kind EventKind `json:"kind"`
	At   time.Time `json:"at"`
}

// DeskEvent is one desk inbox item.
type DeskEvent struct {
	Kind DeskEventKind `json:"kind"`
	Task string        `json:"bead,omitempty"` // compat: phase B (#434)
	// Target names what a decision with no task is answered on: the
	// background coordinator itself (layer2Target) for a question its own pi
	// raised (layer2decisions.go).
	Target string `json:"target,omitempty"`
	// Stop is the stop line this decision crosses, in words.
	Stop string `json:"stop,omitempty"`
	// Class is what an event written before the dial was removed carries.
	// Nothing writes it; a class of 8 or 9 still reads as a stop line.
	Class *int `json:"class,omitempty"`
	// Question is what the operator is asked: the needs_me question, the
	// approval prompt's own lines, the RUN: command, or the safety alert;
	// for a delegation, the goal it was given.
	Question       string                `json:"question,omitempty"`
	Options        []InboxQuestionOption `json:"options,omitempty"`
	Recommendation *int                  `json:"recommendation,omitempty"`
	// ExpectHash names the prompt or question instance an answer must
	// match: quartermaster answer <task> <choice> --expect <hash> (with
	// --question for a needs_me question).
	ExpectHash string        `json:"expect_hash,omitempty"`
	TapLinks   []DeskTapLink `json:"tap_links,omitempty"`
	// Reason is why a decision reached the operator (deskReason*, or the
	// needs_me gate's reason, or the alert's inbox kind).
	Reason string `json:"reason,omitempty"`
	// Key names the live decision a decision_needed escalates (kind, task,
	// and prompt hash or question fingerprint), so it escalates once.
	Key          string   `json:"key,omitempty"`
	DelegationID string   `json:"delegation_id,omitempty"`
	Tasks        []string `json:"beads,omitempty"` // compat: phase B (#434)
	Evidence     []string `json:"evidence,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	// Source is the inbox item an alert escalates; nil otherwise.
	Source *DeskEventSource `json:"source,omitempty"`
	// At is when the event reached the desk inbox: the desk session's
	// wakeup watermark, so it is never the (older) time of its source.
	// writeDeskEvent stamps it under the desk cursor lock, later than every
	// event stored before it, whatever time the caller gave.
	At time.Time `json:"at"`
	// Clears is the observation that keeps a decision_needed actionable,
	// the InboxCondition the inbox uses for the same cause; delegation
	// results stay until acknowledged (manual).
	Clears *InboxCondition `json:"clears,omitempty"`
}

// DeskEventItem is a pending desk event and its file name.
type DeskEventItem struct {
	DeskEvent
	File string `json:"-"`
}

func deskStateDir() string  { return filepath.Join(stateDir(), "desk") }
func deskEventsDir() string { return filepath.Join(deskStateDir(), deskEventsDirName) }
func deskEventsDoneDir() string {
	return filepath.Join(deskEventsDir(), "done")
}

func knownDeskEventKind(k DeskEventKind) bool {
	switch k {
	case DeskDecisionNeeded, DeskDelegationDone, DeskDelegationFailed:
		return true
	}
	return false
}

var deskSlugUnsafe = regexp.MustCompile(`[^a-z0-9_-]+`)

// deskEventSlug names an event's subject in its file name: a delegation
// result's delegation, else the task's agent name, else the target, else
// the fleet. Never a path separator. A delegation result is named for its
// delegation and outcome (<stamp>-<delegation id>-<kind>.json), so the
// one written for a delegation is found by name.
func deskEventSlug(e DeskEvent) string {
	raw := deskEventSlugFallback
	switch {
	case deskDelegationResult(e.Kind) && e.DelegationID != "":
		raw = e.DelegationID
	case e.Task != "":
		raw = agentName(e.Task)
	case e.Target != "":
		raw = e.Target
	case e.DelegationID != "":
		raw = e.DelegationID
	}
	s := strings.Trim(deskSlugUnsafe.ReplaceAllString(strings.ToLower(raw), "-"), "-")
	if s == "" {
		return deskEventSlugFallback
	}
	return s
}

func deskEventFileName(e DeskEvent) string {
	return fmt.Sprintf("%d-%s-%s%s", e.At.UnixNano(), deskEventSlug(e), e.Kind, deskEventFileSuffix)
}

// deskEventNamed reports whether name is a name e is stored under: its own,
// or for a delegation result about a task, the task's, which results were
// named for before they were named for their delegation.
func deskEventNamed(name string, e DeskEvent) bool {
	if name == deskEventFileName(e) {
		return true
	}
	legacy := e
	legacy.DelegationID = ""
	return deskDelegationResult(e.Kind) && e.Task != "" && name == deskEventFileName(legacy)
}

func validateDeskEvent(e DeskEvent) error {
	if !knownDeskEventKind(e.Kind) {
		return fmt.Errorf("unknown desk event kind %q", e.Kind)
	}
	if e.At.IsZero() || e.At.UnixNano() <= 0 {
		return errors.New("desk event needs a time")
	}
	switch e.Kind {
	case DeskDecisionNeeded:
		if e.Task == "" && e.Source == nil && e.Target == "" {
			return errors.New("decision_needed needs a task, a source inbox item or a target")
		}
		if e.Target != "" && (e.Task != "" || e.Target != layer2Target) {
			return fmt.Errorf("decision_needed's target must be %s, with no task", layer2Target)
		}
	case DeskDelegationDone, DeskDelegationFailed:
		if e.DelegationID == "" || len(e.DelegationID) > deskEventMaxDelegationIDLen || strings.ContainsAny(e.DelegationID, "/\\\x00 \t\r\n") {
			return fmt.Errorf("%s needs a delegation id without spaces or path separators (at most %d chars)", e.Kind, deskEventMaxDelegationIDLen)
		}
	}
	if e.Clears != nil && e.Clears.Task != e.Task {
		return errors.New("desk event clears a different task than it names")
	}
	return nil
}

func deskDelegationResult(k DeskEventKind) bool {
	return k == DeskDelegationDone || k == DeskDelegationFailed
}

// The desk cursor. The desk session is woken on a watermark, the newest
// desk event's At (pidesk.go), and its pi extension ignores a wakeup at or
// below the watermark it already delivered. So an event must never be
// stored at or below a watermark already taken: writeDeskEvent stamps each
// event later than every event stored before it, and stores it, holding the
// cursor lock; the ticker lists the desk inbox for its watermark holding the
// same lock (pendingDeskWake). Whatever time a writer in another process
// read before it got the lock, its event lands above every watermark taken
// from events already stored.

func deskCursorPath() string     { return filepath.Join(deskStateDir(), deskCursorFile) }
func deskCursorLockPath() string { return filepath.Join(deskStateDir(), deskCursorLockFile) }

// deskCursorMu serializes in-process holders alongside the cross-process
// flock on cursor.lock.
var deskCursorMu sync.Mutex

// withDeskCursorLock runs fn holding the desk cursor lock. Never run slow
// subprocesses or network calls inside fn.
func withDeskCursorLock(fn func() error) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.withAdvisoryLock(context.Background(), "desk-cursor", fn)
	}
	deskCursorMu.Lock()
	defer deskCursorMu.Unlock()
	if err := rpcPrivateDir(deskStateDir()); err != nil {
		return err
	}
	return withFlock(deskStateDir(), deskCursorLockPath(), fn)
}

// deskCursor is the newest stamp writeDeskEvent has issued.
type deskCursor struct {
	Version int   `json:"version"`
	Last    int64 `json:"last_unix_nano"`
}

// loadDeskCursor reads the newest stamp issued (caller holds the cursor
// lock). Without a readable cursor file it is the newest event's, pending
// or archived, read from their file names.
func loadDeskCursor() time.Time {
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		c, cerr := rt.ops.LoadDeskCursor(context.Background())
		if cerr == nil && c.Last > 0 {
			return time.Unix(0, c.Last)
		}
		return time.Time{}
	} else if err != nil {
		return time.Time{}
	}
	var c deskCursor
	if rpcLoad(deskCursorPath(), &c) == nil && c.Last > 0 {
		return time.Unix(0, c.Last)
	}
	var last int64
	for _, dir := range []string{deskEventsDir(), deskEventsDoneDir()} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			ns, _, ok := strings.Cut(entry.Name(), "-")
			if !ok || entry.IsDir() || !strings.HasSuffix(entry.Name(), deskEventFileSuffix) {
				continue
			}
			if n, err := strconv.ParseInt(ns, 10, 64); err == nil && n > last {
				last = n
			}
		}
	}
	if last == 0 {
		return time.Time{}
	}
	return time.Unix(0, last)
}

// prepareDeskEvent fills e's defaults, validates it and makes the desk
// directories.
func prepareDeskEvent(e *DeskEvent) error {
	if e.Clears == nil {
		e.Clears = &InboxCondition{Kind: "manual", Task: e.Task}
	}
	if err := validateDeskEvent(*e); err != nil {
		return err
	}
	if pg, err := runtimeStoreIsPostgres(); err != nil {
		return err
	} else if pg {
		return nil
	}
	if err := rpcPrivateDir(deskStateDir()); err != nil {
		return err
	}
	return rpcPrivateDir(deskEventsDir())
}

// writeDeskEvent stores e atomically and returns its file name. It stamps
// e later than every event stored before it (the desk cursor): e's own At
// when that is later, else one nanosecond past the newest stamp. A legacy
// file already holding the name moves it on another nanosecond rather than
// overwrite it, so each event keeps its own watermark.
func writeDeskEvent(e DeskEvent) (string, error) {
	_, name, err := storeDeskEvent(e)
	return name, err
}

// storeDeskEvent is writeDeskEvent, returning the event as stamped.
func storeDeskEvent(e DeskEvent) (DeskEvent, string, error) {
	if err := prepareDeskEvent(&e); err != nil {
		return DeskEvent{}, "", err
	}
	var name string
	err := withDeskCursorLock(func() error {
		var err error
		e, name, err = storeDeskEventLocked(e)
		return err
	})
	if err != nil {
		return DeskEvent{}, "", err
	}
	return e, name, nil
}

// storeDeskEventLocked stamps and stores a prepared event; the caller holds
// the cursor lock. The cursor moves first: a crash before the event is
// stored leaves a gap, never a later event stamped at or below it.
func storeDeskEventLocked(e DeskEvent) (DeskEvent, string, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return DeskEvent{}, "", err
	} else if ok {
		se, cerr := storeConvert[store.DeskEvent](e)
		if cerr != nil {
			return DeskEvent{}, "", cerr
		}
		stored, name, werr := rt.ops.WriteDeskEvent(context.Background(), se)
		if werr != nil {
			return DeskEvent{}, "", werr
		}
		out, cerr := storeConvert[DeskEvent](stored)
		if cerr != nil {
			return DeskEvent{}, "", cerr
		}
		return out, name, nil
	}
	if last := loadDeskCursor(); !e.At.After(last) {
		e.At = last.Add(time.Nanosecond)
	}
	for range 1000 {
		name := deskEventFileName(e)
		_, errPending := os.Lstat(filepath.Join(deskEventsDir(), name))
		_, errDone := os.Lstat(filepath.Join(deskEventsDoneDir(), name))
		if errors.Is(errPending, fs.ErrNotExist) && errors.Is(errDone, fs.ErrNotExist) {
			if err := rpcSave(deskCursorPath(), deskCursor{Version: 1, Last: e.At.UnixNano()}); err != nil {
				return DeskEvent{}, "", err
			}
			return e, name, rpcSave(filepath.Join(deskEventsDir(), name), e)
		}
		e.At = e.At.Add(time.Nanosecond)
	}
	return DeskEvent{}, "", errors.New("desk events: no free file name")
}

// pendingDeskWake lists the pending desk events stamped after `after` and
// not after now, oldest first, holding the cursor lock: an event stored
// once it returns is stamped later than every one it listed, so a watermark
// taken from them never passes over an event it did not see. With no desk
// inbox it lists nothing and creates nothing.
func pendingDeskWake(after, now time.Time) ([]DeskEventItem, error) {
	pg, pgErr := runtimeStoreIsPostgres()
	if pgErr != nil {
		return nil, pgErr
	}
	if !pg {
		if _, err := os.Lstat(deskEventsDir()); errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
	}
	var out []DeskEventItem
	err := withDeskCursorLock(func() error {
		items, err := readDeskEvents()
		for _, it := range items {
			if it.At.After(after) && !it.At.After(now) {
				out = append(out, it)
			}
		}
		return err
	})
	return out, err
}

// deskWatermark is the newest of items' stamps, or after when there are
// none.
func deskWatermark(after time.Time, items []DeskEventItem) time.Time {
	for _, it := range items {
		if it.At.After(after) {
			after = it.At
		}
	}
	return after
}

// readDeskEvents lists the pending desk events, oldest first. A missing
// directory is an empty inbox: reading never creates it.
func readDeskEvents() ([]DeskEventItem, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.ops.ListDeskEvents(context.Background())
		if lerr != nil {
			return nil, lerr
		}
		items := make([]DeskEventItem, 0, len(list))
		for _, raw := range list {
			ev, cerr := storeConvert[DeskEvent](raw.DeskEvent)
			if cerr != nil {
				return nil, cerr
			}
			if !knownDeskEventKind(ev.Kind) {
				continue
			}
			items = append(items, DeskEventItem{DeskEvent: ev, File: raw.ID})
		}
		sort.Slice(items, func(i, j int) bool { return items[i].File < items[j].File })
		return items, nil
	}
	entries, err := os.ReadDir(deskEventsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []DeskEventItem
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), deskEventFileSuffix) {
			continue
		}
		var it DeskEventItem
		if rpcLoad(filepath.Join(deskEventsDir(), entry.Name()), &it.DeskEvent) != nil || !knownDeskEventKind(it.Kind) {
			continue
		}
		it.File = entry.Name()
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].File < items[j].File })
	return items, nil
}

// deskEventsDoneFiles archives exactly the named pending files to done/.
func deskEventsDoneFiles(files []string) (int, error) {
	for _, file := range files {
		if file == "" || file == "." || filepath.Base(file) != file || !strings.HasSuffix(file, deskEventFileSuffix) {
			return 0, fmt.Errorf("invalid desk event filename %q", file)
		}
	}
	if len(files) == 0 {
		return 0, nil
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return 0, err
	} else if ok {
		return rt.ops.ArchiveDeskEvents(context.Background(), files)
	}
	if err := rpcPrivateDir(deskEventsDoneDir()); err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, file := range files {
		err := os.Rename(filepath.Join(deskEventsDir(), file), filepath.Join(deskEventsDoneDir(), file))
		switch {
		case err == nil:
			n++
		case !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}

// deskEventExists reports an exact durable desk event (pending or done)
// whose watermark is cursor: the desk session's acknowledgement must name a
// real event, never a bare cursor.
func deskEventExists(cursor string, at time.Time) bool {
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		found, ferr := rt.deskEventExists(context.Background(), cursor, at)
		return ferr == nil && found
	} else if err != nil {
		return false
	}
	for _, dir := range []string{deskEventsDir(), deskEventsDoneDir()} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasPrefix(entry.Name(), cursor+"-") || !strings.HasSuffix(entry.Name(), deskEventFileSuffix) {
				continue
			}
			var e DeskEvent
			if rpcLoad(filepath.Join(dir, entry.Name()), &e) == nil && e.At.Equal(at) && deskEventNamed(entry.Name(), e) {
				return true
			}
		}
	}
	return false
}

// The desk router. Decisions come from live state, not from the inbox: each
// tick it lists what is waiting on the operator in this tick's threads — a
// blocked worker's approval prompt (keyed by its hash), a blocked worker
// whose prompt can't be read, a needs_me question (keyed by its
// fingerprint) — and escalates each once its grace or deadline has passed.
// The background coordinator archiving an inbox item early cannot lose one.
// Only the one-shot safety alerts, which have no live state, come from the
// inbox, including items archived in the last deskArchivedAlertWindow.

// deskAlertKinds are the inbox kinds the desk takes as they are, at once.
var deskAlertKinds = []EventKind{EventBreaker, EventLeaseExpired, EventUnsafeAutoMerge}

// deskArchivedAlertWindow is how far back archived alerts are still
// escalated: an alert archived before the router saw it is not lost.
const deskArchivedAlertWindow = 24 * time.Hour

// deskEscalations is the router's durable memory, keyed by decision key:
// when each live decision was first seen (its grace and deadline clocks
// survive a restart), and which desk event it became. A key leaves once its
// decision is no longer live, so a later recurrence escalates afresh.
type deskEscalations struct {
	Version int                  `json:"version"`
	Seen    map[string]time.Time `json:"seen"`
	Routed  map[string]string    `json:"routed"`
}

func deskEscalationsPath() string { return filepath.Join(deskStateDir(), deskEscalationsFile) }

func loadDeskEscalations() (deskEscalations, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return deskEscalations{Version: 2, Seen: map[string]time.Time{}, Routed: map[string]string{}}, err
	} else if ok {
		se, lerr := rt.ops.LoadDeskEscalations(context.Background())
		if lerr != nil {
			return deskEscalations{Version: 2, Seen: map[string]time.Time{}, Routed: map[string]string{}}, lerr
		}
		r, cerr := storeConvert[deskEscalations](se)
		if cerr != nil {
			return deskEscalations{Version: 2, Seen: map[string]time.Time{}, Routed: map[string]string{}}, cerr
		}
		if r.Seen == nil {
			r.Seen = map[string]time.Time{}
		}
		if r.Routed == nil {
			r.Routed = map[string]string{}
		}
		return r, nil
	}
	r := deskEscalations{Version: 2, Seen: map[string]time.Time{}, Routed: map[string]string{}}
	err := rpcLoad(deskEscalationsPath(), &r)
	if errors.Is(err, fs.ErrNotExist) {
		return deskEscalations{Version: 2, Seen: map[string]time.Time{}, Routed: map[string]string{}}, nil
	}
	if err != nil {
		return r, err
	}
	if r.Seen == nil {
		r.Seen = map[string]time.Time{}
	}
	if r.Routed == nil {
		r.Routed = map[string]string{}
	}
	return r, nil
}

func (r deskEscalations) save() error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		se, cerr := storeConvert[store.DeskEscalations](r)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveDeskEscalations(context.Background(), se)
	}
	if err := rpcPrivateDir(deskStateDir()); err != nil {
		return err
	}
	return rpcSave(deskEscalationsPath(), r)
}

// deskCandidate is one decision live this tick: the event it would become
// (without At), the thread it is about (nil for an alert), and how long
// after it was first seen it escalates.
type deskCandidate struct {
	event  DeskEvent
	thread *Thread
	after  time.Duration
}

// deskRouteInput is what one routing pass reads.
type deskRouteInput struct {
	threads []Thread
	// alerts are the inbox's pending and recently archived alert items.
	alerts  []InboxItem
	snoozes SnoozeState
	show    func(string) (Task, error)
	tap     func(Thread, DeskEvent) []DeskTapLink
}

func deskDecisionKey(kind, task, key string) string { return kind + "|" + task + "|" + key }

// deskLiveDecisions lists th's decisions live now, and whether th could be
// observed at all: a worker that partial discovery missed proves nothing.
func deskLiveDecisions(cfg Config, th *Thread, snoozes SnoozeState, now time.Time) ([]deskCandidate, bool) {
	if th.AgentUnknown {
		return nil, false
	}
	id := th.Task.ID
	base := func(kind, key string, c InboxCondition) DeskEvent {
		return DeskEvent{Kind: DeskDecisionNeeded, Task: id, Key: deskDecisionKey(kind, id, key), Summary: th.Task.Title, Clears: &c}
	}
	if th.Agent != nil && th.Agent.Status == "blocked" {
		promptAfter := cfg.promptDebounce() + cfg.escalatePromptAfter()
		p := th.Prompt
		if p == nil {
			e := base("agent_blocked", "", InboxCondition{Kind: "agent_blocked", Task: id})
			e.Reason = deskReasonAgentBlocked
			e.Question = "The worker is blocked at a prompt quartermaster cannot read; look at its pane."
			return []deskCandidate{{event: e, thread: th, after: promptAfter}}, true
		}
		e := base("prompt", p.Hash, InboxCondition{Kind: "prompt", Task: id, Key: p.Hash})
		e.Question = promptQuestionText(*p)
		e.Options = questionOptions(p.Options)
		e.ExpectHash = p.Hash
		e.Reason = deskReasonPrompt
		if p.Countdown != "" {
			// Only the operator answers a classifier denial, and it denies
			// itself when the countdown ends.
			e.Stop, e.Reason = "a classifier denial", deskReasonClassifierDenial
			promptAfter = 0
		}
		return []deskCandidate{{event: e, thread: th, after: promptAfter}}, true
	}
	if th.Task.Status != StatusNeedsMe || answered(*th) {
		return nil, true
	}
	if parked, _, _ := classifyNeedsYou(cfg, *th, snoozes, now); parked {
		return nil, true // snoozed or dormant: the operator set it aside
	}
	fp := asked(th.Task)
	e := base("needs_me", fp, InboxCondition{Kind: "needs_me", Task: id, Key: fp})
	after := time.Duration(0)
	if g, reason, _ := evaluateNeedsMeGate(th.Task); g != nil {
		// The background coordinator may answer it; past the deadline the
		// operator hears anyway.
		e.Reason, after = deskReasonDeadline, cfg.escalateNeedsMeAfter()
	} else {
		e.Reason = reason
	}
	fillDeskQuestion(&e, *th)
	return []deskCandidate{{event: e, thread: th, after: after}}, true
}

// fillDeskQuestion copies a needs_me thread's question into e: its RUN:
// command, or its question, options, recommendation, stop line and hash.
func fillDeskQuestion(e *DeskEvent, th Thread) {
	if cmd := runCommand(th); cmd != "" {
		e.Question = "RUN: " + cmd
		return
	}
	q, ok := liveTapQuestion(th)
	if !ok {
		e.Question = activeQuestionText(th.Task.Notes)
		return
	}
	e.Question = strings.Join(q.Lines, "\n")
	e.Options = questionOptions(q.Options)
	e.Recommendation = q.recommendation()
	e.ExpectHash = q.Hash
	e.Stop = q.stopReason()
}

// deskAlertDecisions turns alert inbox items whose cause still stands into
// decisions due at once, keyed by their inbox file.
func deskAlertDecisions(items []InboxItem, threads []Thread, show func(string) (Task, error)) []deskCandidate {
	gone := map[string]bool{}
	for _, f := range obsoleteInboxFiles(items, threads, show) {
		gone[f] = true
	}
	var out []deskCandidate
	for _, it := range items {
		if gone[it.File] || !slices.Contains(deskAlertKinds, it.Kind) {
			continue
		}
		c := it.Clears
		if c == nil {
			c = defaultInboxCondition(it.Event)
		}
		clears := *c
		out = append(out, deskCandidate{event: DeskEvent{
			Kind:     DeskDecisionNeeded,
			Task:     it.Task,
			Key:      deskDecisionKey("alert", it.Task, it.File),
			Reason:   string(it.Kind),
			Question: it.Summary,
			Summary:  it.Summary,
			Source:   &DeskEventSource{File: it.File, Kind: it.Kind, At: it.At},
			Clears:   &clears,
		}})
	}
	return out
}

// deskAlertItems lists alert items still in the inbox plus those archived
// within the window, read by file name first so a large archive costs a
// directory listing, not a read per file.
func deskAlertItems(pending []InboxItem, now time.Time) []InboxItem {
	var out []InboxItem
	seen := map[string]bool{}
	for _, it := range pending {
		if slices.Contains(deskAlertKinds, it.Kind) {
			out = append(out, it)
			seen[it.File] = true
		}
	}
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		archived, aerr := rt.ops.ListArchivedInbox(context.Background(), now.Add(-deskArchivedAlertWindow))
		if aerr != nil {
			return out
		}
		for _, raw := range archived {
			if seen[raw.ID] {
				continue
			}
			ev, cerr := storeConvert[Event](raw.InboxEvent)
			if cerr == nil && slices.Contains(deskAlertKinds, ev.Kind) {
				out = append(out, InboxItem{Event: ev, File: raw.ID})
				seen[raw.ID] = true
			}
		}
		return out
	} else if err != nil {
		return out
	}
	done := filepath.Join(inboxDir(), "done")
	entries, err := os.ReadDir(done)
	if err != nil {
		return out
	}
	since := now.Add(-deskArchivedAlertWindow).UnixNano()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || seen[name] || !deskAlertFileName(name, since) {
			continue
		}
		var it InboxItem
		if rpcLoad(filepath.Join(done, name), &it.Event) == nil && slices.Contains(deskAlertKinds, it.Kind) {
			it.File = name
			out = append(out, it)
		}
	}
	return out
}

// deskAlertFileName matches <unix-ns>-<agent>-<alert kind>.json written at
// or after since.
func deskAlertFileName(name string, since int64) bool {
	stem, ok := strings.CutSuffix(name, ".json")
	if !ok {
		return false
	}
	ns, _, ok := strings.Cut(stem, "-")
	if !ok {
		return false
	}
	at, err := strconv.ParseInt(ns, 10, 64)
	if err != nil || at < since {
		return false
	}
	for _, k := range deskAlertKinds {
		if strings.HasSuffix(stem, "-"+string(k)) {
			return true
		}
	}
	return false
}

// routeDeskEvents escalates each live decision to the desk inbox once its
// grace or deadline has passed, stamped now, and returns the files written.
// Decisions are deduplicated by key against the router's memory and the
// pending desk events, so a lost save cannot escalate one twice.
func routeDeskEvents(cfg Config, in deskRouteInput, now time.Time) ([]string, error) {
	mem, err := loadDeskEscalations()
	if err != nil {
		return nil, err
	}
	var cands []deskCandidate
	unobserved := map[string]bool{}
	for i := range in.threads {
		c, observed := deskLiveDecisions(cfg, &in.threads[i], in.snoozes, now)
		if !observed {
			unobserved[in.threads[i].Task.ID] = true
		}
		cands = append(cands, c...)
	}
	cands = append(cands, deskAlertDecisions(in.alerts, in.threads, in.show)...)
	changed := mem.forget(cands, unobserved)
	open, err := openDeskDecisions()
	if err != nil {
		return nil, err
	}
	var wrote []string
	var errs []error
	for _, c := range cands {
		key := c.event.Key
		first, ok := mem.Seen[key]
		if !ok {
			first, mem.Seen[key], changed = now, now, true
		}
		if _, done := mem.Routed[key]; done {
			continue
		}
		if file, dup := open[key]; dup {
			mem.Routed[key], changed = file, true
			continue
		}
		if now.Sub(first) < c.after {
			continue
		}
		e := c.event
		if in.tap != nil && c.thread != nil && e.ExpectHash != "" {
			e.TapLinks = in.tap(*c.thread, e)
		}
		e.At = now
		file, err := writeDeskEvent(e)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		wrote = append(wrote, file)
		mem.Routed[key], open[key], changed = file, file, true
	}
	if changed {
		errs = append(errs, mem.save())
	}
	return wrote, errors.Join(errs...)
}

// forget drops keys no longer live, keeping those of threads this tick could
// not observe, and reports a change.
func (r *deskEscalations) forget(live []deskCandidate, unobserved map[string]bool) bool {
	keep := map[string]bool{}
	for _, c := range live {
		keep[c.event.Key] = true
	}
	changed := false
	for key := range r.Seen {
		if !keep[key] && !unobserved[deskKeyTask(key)] {
			delete(r.Seen, key)
			changed = true
		}
	}
	for key := range r.Routed {
		if !keep[key] && !unobserved[deskKeyTask(key)] {
			delete(r.Routed, key)
			changed = true
		}
	}
	return changed
}

func deskKeyTask(key string) string {
	parts := strings.SplitN(key, "|", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

// openDeskDecisions maps each pending decision's key to its file.
func openDeskDecisions() (map[string]string, error) {
	pending, err := readDeskEvents()
	if err != nil {
		return nil, err
	}
	open := map[string]string{}
	for _, p := range pending {
		if p.Kind == DeskDecisionNeeded && p.Key != "" {
			open[p.Key] = p.File
		}
	}
	return open, nil
}

// reconcileDeskEvents archives decision_needed items whose cause is gone,
// by the inbox's own rules (inboxObsolete): a tap, the board, quartermaster
// answer or a job resolving the question resolves its desk item too. A
// question Layer 2's own pi raised goes once it is answered
// (layer2decisions.go). Delegation results wait to be acknowledged.
func reconcileDeskEvents(threads []Thread, show func(string) (Task, error)) (int, error) {
	items, err := readDeskEvents()
	if err != nil || len(items) == 0 {
		return 0, err
	}
	stale := staleLayer2DeskFiles(items)
	var asInbox []InboxItem
	for _, it := range items {
		if it.Kind != DeskDecisionNeeded || it.Clears == nil {
			continue
		}
		ev := Event{Task: it.Task, Summary: it.Summary, At: it.At, Clears: it.Clears}
		if it.Source != nil {
			ev.Kind, ev.At = it.Source.Kind, it.Source.At
		}
		asInbox = append(asInbox, InboxItem{Event: ev, File: it.File})
	}
	return deskEventsDoneFiles(append(stale, obsoleteInboxFiles(asInbox, threads, show)...))
}

// reconcileDeskEventsFor is reconcileDeskEvents for cfg's mode. Delegated
// mode archives decisions whose cause is gone. Direct mode has no desk
// session, and the coordinator reads every one of those decisions in its own
// inbox, so it retires every pending decision and the router's memory
// (retireDeskDecisions); a later switch back escalates whatever is still live
// afresh. Neither wakes anyone.
func reconcileDeskEventsFor(cfg Config, threads []Thread, show func(string) (Task, error)) (int, error) {
	if !cfg.Delegated() {
		return retireDeskDecisions()
	}
	return reconcileDeskEvents(threads, show)
}

// retireDeskDecisions archives every pending decision_needed and forgets
// the router's memory, keeping delegation results for acknowledgement. It
// never creates the desk directory: with no desk state there is nothing to
// do.
func retireDeskDecisions() (int, error) {
	items, err := readDeskEvents()
	if err != nil {
		return 0, err
	}
	var files []string
	for _, it := range items {
		if it.Kind == DeskDecisionNeeded {
			files = append(files, it.File)
		}
	}
	n, err := deskEventsDoneFiles(files)
	if rt, ok, rerr := openRuntimePG(context.Background()); rerr != nil {
		err = errors.Join(err, rerr)
	} else if ok {
		if derr := rt.deleteDeskEscalations(context.Background()); derr != nil {
			err = errors.Join(err, derr)
		}
	} else if rerr := os.Remove(deskEscalationsPath()); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		err = errors.Join(err, rerr)
	}
	return n, err
}

// deskDelegationKind is the desk event a finished delegation becomes: done
// is delegation_done; blocked, needs_tj and canceled are delegation_failed.
func deskDelegationKind(d Delegation) DeskEventKind {
	if d.State == DelegationDone {
		return DeskDelegationDone
	}
	return DeskDelegationFailed
}

// deskDelegationOutcome names how a finished delegation ended, in the
// vocabulary `quartermaster coordinator reply` takes.
func deskDelegationOutcome(d Delegation) string {
	if d.Canceled {
		return "canceled"
	}
	return d.State
}

// emitDeskDelegationEvent records a finished delegation's result in the
// desk inbox, once: a result already written for it (pending or archived)
// is returned with written false. It is the terminal hook of
// ReplyDelegation, of quartermaster-exec and of the ticker's sweep
// (notifyDelegationResults), all at least once, so it is idempotent: it
// looks for the result and writes it holding the desk cursor lock, under
// a name keyed by the delegation and its outcome. It runs under the
// delegation's lock and only touches files; waking the desk session is the
// caller's, after the lock.
func emitDeskDelegationEvent(d Delegation, now time.Time) (DeskEvent, bool, error) {
	if !d.Terminal {
		return DeskEvent{}, false, fmt.Errorf("delegation %s is %s, not finished", d.ID, d.State)
	}
	kind := deskDelegationKind(d)
	if now.IsZero() {
		now = time.Now()
	}
	e := DeskEvent{
		Kind:         kind,
		Task:         d.Task,
		Question:     d.Goal,
		Reason:       deskDelegationOutcome(d),
		DelegationID: d.ID,
		Tasks:        slices.Clone(d.Tasks),
		Summary:      d.Summary,
		At:           now.UTC(),
	}
	if d.Error != "" {
		e.Evidence = []string{d.Error}
	}
	if err := prepareDeskEvent(&e); err != nil {
		return DeskEvent{}, false, err
	}
	wrote := false
	err := withDeskCursorLock(func() error {
		if prev, ok := findDeskDelegationEvent(d.ID, kind); ok {
			e = prev
			return nil
		}
		stored, _, err := storeDeskEventLocked(e)
		if err != nil {
			return err
		}
		e, wrote = stored, true
		return nil
	})
	if err != nil {
		return DeskEvent{}, false, err
	}
	return e, wrote, nil
}

// findDeskDelegationEvent finds the result of kind already written for a
// delegation, pending or archived. File names end in the kind, so only
// result files are read; a result named for its delegation
// (<stamp>-<id>-<kind>.json) is found by name first, and one named for its
// task, as results were before, by reading the rest.
func findDeskDelegationEvent(id string, kind DeskEventKind) (DeskEvent, bool) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return DeskEvent{}, false
	} else if ok {
		ev, found, ferr := rt.findDeskDelegationEvent(context.Background(), id, kind)
		if ferr != nil || !found {
			return DeskEvent{}, false
		}
		return ev, true
	}
	suffix := "-" + string(kind) + deskEventFileSuffix
	named := "-" + deskEventSlug(DeskEvent{Kind: kind, DelegationID: id}) + suffix
	var legacy []string
	for _, dir := range []string{deskEventsDir(), deskEventsDoneDir()} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), suffix) {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			if !strings.HasSuffix(entry.Name(), named) {
				legacy = append(legacy, path)
				continue
			}
			var e DeskEvent
			if rpcLoad(path, &e) == nil && e.Kind == kind && e.DelegationID == id {
				return e, true
			}
		}
	}
	for _, path := range legacy {
		var e DeskEvent
		if rpcLoad(path, &e) == nil && e.Kind == kind && e.DelegationID == id {
			return e, true
		}
	}
	return DeskEvent{}, false
}

// deskEventID names a desk event for `quartermaster desk ack`: its file
// name without .json.
func deskEventID(file string) string { return strings.TrimSuffix(file, deskEventFileSuffix) }

// deskAckRefusal says why the desk session may not acknowledge a pending
// desk event, or "" when it may: a delegation result, or a decision that
// nothing else clears and nothing answers (an alert or notice on a manual
// condition, or tied to no task). A decision waiting on an answer (an
// approval prompt, a needs_me question, Layer 2's own dialog) or on a live
// cause clears itself once that is resolved.
func deskAckRefusal(e DeskEvent) string {
	switch {
	case deskDelegationResult(e.Kind):
		return ""
	case e.ExpectHash != "" || e.Target != "":
		return "it waits on the operator's answer and clears once answered"
	case slices.Contains([]string{"prompt", "needs_me", "agent_blocked"}, deskDecisionKind(e)):
		return fmt.Sprintf("it is %s's live %s, and clears itself once it is answered or resolved", e.Task, deskDecisionKind(e))
	case e.Task != "" && e.Clears != nil && e.Clears.Kind != "manual":
		return fmt.Sprintf("it clears itself once its cause (%s on %s) is resolved", e.Clears.Kind, e.Task)
	}
	return ""
}

// deskAck is what `quartermaster desk ack` did for one id.
type deskAck struct {
	ID    string          `json:"id"`
	Kinds []DeskEventKind `json:"kinds,omitempty"`
	Files []string        `json:"files,omitempty"`
	// Already is set when nothing for the id is pending but it was
	// acknowledged (archived) before.
	Already bool `json:"already,omitempty"`
}

// ackDeskEvents archives the pending desk events ids name, for the desk
// session: a delegation id names its results, an event id (deskEventID,
// or its file name) one event. Every id is checked before anything moves:
// an unknown id, or one naming an event deskAckRefusal refuses, fails the
// whole call. Acknowledging again what is already archived is a no-op. It
// reads and writes only the desk inbox, never <state>/inbox.
func ackDeskEvents(ids []string) ([]deskAck, error) {
	return ackDeskEventsBy(ids, "desk", "desk ack")
}

// ackDeskEventsBy is ackDeskEvents, recording who acknowledged a delegation
// result (by) and how (via) in the decision ledger.
func ackDeskEventsBy(ids []string, by, via string) ([]deskAck, error) {
	items, err := readDeskEvents()
	if err != nil {
		return nil, err
	}
	var (
		acks  []deskAck
		files []string
		errs  []error
	)
	for _, raw := range ids {
		a, err := matchDeskAck(raw, items)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range a.Files {
			if !slices.Contains(files, f) {
				files = append(files, f)
			}
		}
		acks = append(acks, a)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if _, err := deskEventsDoneFiles(files); err != nil {
		return nil, err
	}
	// Best effort: a lost stamp costs `desk metrics` one ack time, never
	// the ack itself.
	_ = stampDeskAcks(items, files, time.Now())
	acked := map[string]bool{}
	for _, it := range items {
		if deskDelegationResult(it.Kind) && it.DelegationID != "" && slices.Contains(files, it.File) && !acked[it.DelegationID] {
			acked[it.DelegationID] = true
			noteDecisionAnswered(decisionOutcome{Kind: decisionKindResult, Subject: it.DelegationID, Answer: "acknowledged", By: by, Via: via})
		}
	}
	return acks, nil
}

// matchDeskAck finds the pending events one `desk ack` id names, refusing
// any deskAckRefusal refuses, or reports it archived already.
func matchDeskAck(raw string, items []DeskEventItem) (deskAck, error) {
	id := strings.TrimSuffix(strings.TrimSpace(raw), deskEventFileSuffix)
	if id == "" || id == "." || strings.ContainsAny(id, "/\\\x00") {
		return deskAck{}, fmt.Errorf("invalid desk event or delegation id %q", raw)
	}
	a := deskAck{ID: id}
	var errs []error
	for _, it := range items {
		if deskEventID(it.File) != id && (!deskDelegationResult(it.Kind) || it.DelegationID != id) {
			continue
		}
		if why := deskAckRefusal(it.DeskEvent); why != "" {
			errs = append(errs, fmt.Errorf("%s is a %s the desk session does not acknowledge: %s", id, deskDecisionKind(it.DeskEvent), why))
			continue
		}
		a.Files = append(a.Files, it.File)
		a.Kinds = append(a.Kinds, it.Kind)
	}
	switch {
	case len(errs) > 0:
		return deskAck{}, errors.Join(errs...)
	case len(a.Files) > 0:
	case deskEventArchived(id):
		a.Already = true
	default:
		return deskAck{}, fmt.Errorf("no pending desk event or delegation result %q (`quartermaster context --view desk` lists them)", id)
	}
	return a, nil
}

// deskEventArchived reports a desk event, or a delegation's result, that
// is archived already.
func deskEventArchived(id string) bool {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return false
	} else if ok {
		if archived, aerr := rt.deskEventArchivedByID(context.Background(), id); aerr == nil && archived {
			return true
		}
		for _, kind := range []DeskEventKind{DeskDelegationDone, DeskDelegationFailed} {
			if _, ok := findDeskDelegationEvent(id, kind); ok {
				return true
			}
		}
		return false
	}
	if _, err := os.Lstat(filepath.Join(deskEventsDoneDir(), id+deskEventFileSuffix)); err == nil {
		return true
	}
	for _, kind := range []DeskEventKind{DeskDelegationDone, DeskDelegationFailed} {
		if _, ok := findDeskDelegationEvent(id, kind); ok {
			return true
		}
	}
	return false
}

// deskTapLinks mints answer links for a routed decision when [tap] is on:
// one per option, plus free text for a needs_me question. Prompt links bind
// the prompt's hash, question links the question's (tap.go).
func deskTapLinks(cfg Config, th Thread, e DeskEvent, now time.Time, logf func(string, ...any)) []DeskTapLink {
	if !cfg.Tap.Enabled || e.ExpectHash == "" {
		return nil
	}
	secret, err := tapSecret()
	if err != nil {
		logf("desk tap: %v", err)
		return nil
	}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil {
		logf("desk tap: %v", err)
		return nil
	}
	var links []tapLink
	switch {
	case th.Prompt != nil && th.Prompt.Hash == e.ExpectHash:
		if e.Reason == deskReasonClassifierDenial {
			return nil // answered deliberately, never by a stray tap
		}
		links, err = mintTapLinks(secret, base, th.Task.ID, *th.Prompt, now)
	default:
		q, ok := liveTapQuestion(th)
		if !ok || q.Hash != e.ExpectHash {
			return nil
		}
		links, err = mintQuestionTapLinks(secret, base, th.Task.ID, q, now)
		if err == nil {
			var ft tapLink
			if ft, err = mintQuestionFreeTextTapLink(secret, base, th.Task.ID, q, now); err == nil {
				links = append(links, ft)
			}
		}
	}
	if err != nil {
		logf("desk tap: %v", err)
		return nil
	}
	out := make([]DeskTapLink, 0, len(links))
	for _, l := range links {
		out = append(out, DeskTapLink{Option: l.Option.Number, Label: l.Option.Label, URL: l.URL, Expires: l.Exp})
	}
	return out
}

// stopReason is the stop line an event carries, reading a pre-change class
// of 8 or 9 as one.
func (e DeskEvent) stopReason() string {
	if e.Stop != "" {
		return e.Stop
	}
	if e.Class != nil && *e.Class >= 8 {
		return "something only the operator decides"
	}
	return ""
}
