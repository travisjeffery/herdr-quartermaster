package main

import (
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
	"strings"
	"sync"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// One-shot agent follow-up timers (`quartermaster timer`): durable, single-fire
// reminders attached to a task and driven solely by the ticker's pass through
// tickhooks.go. Strictly separate from recurring [schedules.*] (which create
// new tasks on a cadence) and declarative watch rules (which poll external
// conditions).
//
// Each timer lives at <state>/timers/<id>.json (0600 in a 0700 directory),
// mutated atomically under an exclusive flock (<state>/timers/lock). When
// due_at <= p.Now on a tick pass, a pending timer emits one idempotent
// timer_due inbox event and marks itself fired with fired_at. A timer never
// auto-answers, auto-approves, or mutates task autonomy or guards.

const (
	// EventTimerDue is the inbox event emitted when a one-shot follow-up timer
	// reaches its due_at deadline.
	EventTimerDue EventKind = "timer_due"

	journalTimer = "timer"

	timerIDPrefix       = "tmr"
	timerMaxHorizon     = 365 * 24 * time.Hour
	timerReasonMaxRunes = 500
	timerCreatedByMax   = 128
	timerIDMintAttempts = 8
)

// TimerStatus is the lifecycle state of a one-shot follow-up timer.
type TimerStatus string

const (
	TimerStatusPending  TimerStatus = "pending"
	TimerStatusFired    TimerStatus = "fired"
	TimerStatusCanceled TimerStatus = "canceled"
)

// Timer is one durable one-shot follow-up timer record.
type Timer struct {
	V          int         `json:"v"`
	ID         string      `json:"id"`
	Task       string      `json:"bead"` // compat: phase B (#434)
	DueAt      time.Time   `json:"due_at"`
	CreatedAt  time.Time   `json:"created_at"`
	CreatedBy  string      `json:"created_by"`
	Reason     string      `json:"reason"`
	Status     TimerStatus `json:"status"`
	FiredAt    *time.Time  `json:"fired_at,omitempty"`
	CanceledAt *time.Time  `json:"canceled_at,omitempty"`
}

type timerAddRequest struct {
	Task      string
	DueAt     time.Time
	Reason    string
	CreatedBy string
	Now       time.Time
}

type timerListFilter struct {
	All  bool
	Task string
}

type timerTickEnv struct {
	now        time.Time
	writeEvent func(Event) error
	journal    func(journalRecord) error
	logf       func(string, ...any)
}

var (
	timerIDRE     = regexp.MustCompile(`^tmr-[0-9a-f]{12}$`)
	timerRandRead = rand.Read
	timersLocks   sync.Map
)

func timersDir() string      { return filepath.Join(stateDir(), "timers") }
func timersLockPath() string { return filepath.Join(timersDir(), "lock") }

func validTimerID(id string) bool { return timerIDRE.MatchString(id) }

func checkTimerID(id string) error {
	if !validTimerID(id) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "id", "pattern": timerIDRE.String()},
			"timer id %q is not valid (want %s-<12 hex>)", id, timerIDPrefix)
	}
	return nil
}

func timerPath(id string) (string, error) {
	if err := checkTimerID(id); err != nil {
		return "", err
	}
	return filepath.Join(timersDir(), id+".json"), nil
}

func newTimerID() (string, error) {
	var b [6]byte
	if _, err := timerRandRead(b[:]); err != nil {
		return "", err
	}
	return timerIDPrefix + "-" + hex.EncodeToString(b[:]), nil
}

func validTimerStatus(s TimerStatus) bool {
	return s == TimerStatusPending || s == TimerStatusFired || s == TimerStatusCanceled
}

// withTimersLock serializes in-process goroutines on the store's lock path
// before taking the cross-process flock.
func withTimersLock(fn func() error) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.ops.WithTimersLock(context.Background(), fn)
	}
	lockPath := timersLockPath()
	m, _ := timersLocks.LoadOrStore(lockPath, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	return withFlock(timersDir(), lockPath, fn)
}

func validateTimerReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	if reason == "" {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": "reason"},
			"--reason is required and must be non-empty")
	}
	return qmpText("reason", reason, timerReasonMaxRunes)
}

func validateTimerDeadline(dueAt, now time.Time) error {
	if dueAt.IsZero() {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "due_at"},
			"a future deadline is required")
	}
	dueAt, now = dueAt.UTC(), now.UTC()
	if !dueAt.After(now) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "due_at", "now": now.Format(time.RFC3339)},
			"deadline %s must be in the future (now is %s)", dueAt.Format(time.RFC3339), now.Format(time.RFC3339))
	}
	if dueAt.Sub(now) > timerMaxHorizon {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "due_at", "max": "365d"},
			"deadline %s is more than 365d in the future", dueAt.Format(time.RFC3339))
	}
	return nil
}

func readTimerFile(path, expectedID string) (Timer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Timer{}, err
	}
	var rec Timer
	if err := json.Unmarshal(b, &rec); err != nil ||
		rec.ID != expectedID ||
		!validTimerID(rec.ID) ||
		!validTimerStatus(rec.Status) ||
		checkCoordTask(compatTaskKey, rec.Task) != nil ||
		rec.DueAt.IsZero() ||
		strings.TrimSpace(rec.Reason) == "" {
		return Timer{}, fmt.Errorf("timer record %s is corrupt", path)
	}
	return rec, nil
}

func writeTimer(rec Timer) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		st, cerr := storeConvert[store.Timer](rec)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveTimer(context.Background(), st)
	}
	p, err := timerPath(rec.ID)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicPrivate(p, append(b, '\n'))
}

func hasTimerFiles(entries []fs.DirEntry) bool {
	for _, ent := range entries {
		if !ent.IsDir() && strings.HasSuffix(ent.Name(), ".json") {
			stem := strings.TrimSuffix(ent.Name(), ".json")
			if validTimerID(stem) {
				return true
			}
		}
	}
	return false
}

func sortTimers(ts []Timer) {
	slices.SortFunc(ts, func(a, b Timer) int {
		if c := a.DueAt.Compare(b.DueAt); c != 0 {
			return c
		}
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

func addTimer(req timerAddRequest) (Timer, error) {
	task := strings.TrimSpace(req.Task)
	if err := checkCoordTask(compatTaskKey, task); err != nil {
		return Timer{}, err
	}
	reason, err := validateTimerReason(req.Reason)
	if err != nil {
		return Timer{}, err
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if err := validateTimerDeadline(req.DueAt, now); err != nil {
		return Timer{}, err
	}
	createdBy := strings.TrimSpace(req.CreatedBy)
	if createdBy == "" {
		createdBy = qmpKindCoordinator
	}
	createdBy, err = qmpText("created_by", createdBy, timerCreatedByMax)
	if err != nil {
		return Timer{}, err
	}

	var rec Timer
	err = withTimersLock(func() error {
		rt, pg, rerr := openRuntimePG(context.Background())
		if rerr != nil {
			return rerr
		}
		var id string
		for range timerIDMintAttempts {
			cand, merr := newTimerID()
			if merr != nil {
				return merr
			}
			if pg {
				_, exists, gerr := rt.ops.GetTimer(context.Background(), cand)
				if gerr != nil {
					return gerr
				}
				if !exists {
					id = cand
					break
				}
				continue
			}
			p, perr := timerPath(cand)
			if perr != nil {
				return perr
			}
			_, serr := os.Stat(p)
			if errors.Is(serr, fs.ErrNotExist) {
				id = cand
				break
			}
			if serr != nil {
				return serr
			}
		}
		if id == "" {
			return errors.New("could not mint a unique timer id")
		}
		rec = Timer{
			V:         qmpVersion,
			ID:        id,
			Task:      task,
			DueAt:     req.DueAt.UTC(),
			CreatedAt: now,
			CreatedBy: createdBy,
			Reason:    reason,
			Status:    TimerStatusPending,
		}
		return writeTimer(rec)
	})
	if err != nil {
		return Timer{}, err
	}
	return rec, nil
}

func listTimers(filter timerListFilter) ([]Timer, error) {
	filterTask := strings.TrimSpace(filter.Task)
	if filterTask != "" {
		if err := checkCoordTask(compatTaskKey, filterTask); err != nil {
			return nil, err
		}
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.ops.ListTimers(context.Background())
		if lerr != nil {
			return nil, lerr
		}
		var out []Timer
		for _, st := range list {
			rec, cerr := storeConvert[Timer](st)
			if cerr != nil {
				return nil, cerr
			}
			if !filter.All && rec.Status != TimerStatusPending {
				continue
			}
			if filterTask != "" && rec.Task != filterTask {
				continue
			}
			out = append(out, rec)
		}
		sortTimers(out)
		return out, nil
	}
	entries, err := os.ReadDir(timersDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !hasTimerFiles(entries) {
		return nil, nil
	}

	var out []Timer
	err = withTimersLock(func() error {
		curEntries, rerr := os.ReadDir(timersDir())
		if errors.Is(rerr, fs.ErrNotExist) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
		for _, ent := range curEntries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			id := strings.TrimSuffix(ent.Name(), ".json")
			if !validTimerID(id) {
				continue
			}
			rec, lerr := readTimerFile(filepath.Join(timersDir(), ent.Name()), id)
			if lerr != nil {
				return lerr
			}
			if !filter.All && rec.Status != TimerStatusPending {
				continue
			}
			if filterTask != "" && rec.Task != filterTask {
				continue
			}
			out = append(out, rec)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortTimers(out)
	return out, nil
}

func cancelTimer(id, ownTask string, now time.Time) (Timer, bool, error) {
	p, err := timerPath(id)
	if err != nil {
		return Timer{}, false, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()

	rt, pg, rerr := openRuntimePG(context.Background())
	if rerr != nil {
		return Timer{}, false, rerr
	}
	if !pg {
		if _, err := os.Stat(timersDir()); errors.Is(err, fs.ErrNotExist) {
			return Timer{}, false, qmpErr(qmpNotFound, map[string]any{"timer": id}, "timer %s not found", id)
		}
	}

	var (
		out     Timer
		already bool
	)
	err = withTimersLock(func() error {
		var (
			rec  Timer
			rerr error
		)
		if pg {
			st, exists, gerr := rt.ops.GetTimer(context.Background(), id)
			if gerr != nil {
				return gerr
			}
			if !exists {
				return qmpErr(qmpNotFound, map[string]any{"timer": id}, "timer %s not found", id)
			}
			rec, rerr = storeConvert[Timer](st)
		} else {
			rec, rerr = readTimerFile(p, id)
		}
		if errors.Is(rerr, fs.ErrNotExist) {
			return qmpErr(qmpNotFound, map[string]any{"timer": id}, "timer %s not found", id)
		}
		if rerr != nil {
			return rerr
		}
		if ownTask != "" && rec.Task != ownTask {
			return qmpErr(qmpNotAuthorized, map[string]any{"timer": id, compatTaskKey: rec.Task, compatScopeOwnTask: ownTask},
				"a worker may cancel a timer only for its own task (%s), not for %s", ownTask, rec.Task)
		}
		switch rec.Status {
		case TimerStatusCanceled:
			out = rec
			already = true
			return nil
		case TimerStatusFired:
			details := map[string]any{"timer": id, "status": string(rec.Status)}
			if rec.FiredAt != nil {
				details["fired_at"] = rec.FiredAt.UTC().Format(time.RFC3339)
			}
			return qmpErr(qmpInvalidRequest, details, "timer %s already fired; it cannot be canceled", id)
		case TimerStatusPending:
			canceledAt := now
			rec.Status = TimerStatusCanceled
			rec.CanceledAt = &canceledAt
			if werr := writeTimer(rec); werr != nil {
				return werr
			}
			out = rec
			return nil
		default:
			return fmt.Errorf("timer %s has unknown status %q", id, rec.Status)
		}
	})
	if err != nil {
		return Timer{}, false, err
	}
	return out, already, nil
}

func formatTimerDueSummary(t Timer) string {
	return fmt.Sprintf("timer %s due for %s (due %s): %s",
		t.ID, t.Task, t.DueAt.UTC().Format(time.RFC3339), plainText(t.Reason, 240))
}

// scanTimerInbox scans unread and archived inbox files to support both
// crash-recovery deduplication (by timer ID in Clears.Key) and filename
// collision avoidance when multiple timers for one task fire on the same tick.
func scanTimerInbox() (emitted map[string]time.Time, usedNames map[string]bool) {
	emitted = map[string]time.Time{}
	usedNames = map[string]bool{}
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		collect := func(list []store.InboxItem) {
			for _, raw := range list {
				usedNames[raw.ID] = true
				ev, cerr := storeConvert[Event](raw.InboxEvent)
				if cerr != nil {
					continue
				}
				if ev.Kind == EventTimerDue && ev.Clears != nil && validTimerID(ev.Clears.Key) {
					if _, seen := emitted[ev.Clears.Key]; !seen {
						emitted[ev.Clears.Key] = ev.At.UTC()
					}
				}
			}
		}
		if pending, lerr := rt.ops.ListInbox(context.Background()); lerr == nil {
			collect(pending)
		}
		if archived, lerr := rt.ops.ListArchivedInbox(context.Background(), time.Time{}); lerr == nil {
			collect(archived)
		}
		return emitted, usedNames
	} else if err != nil {
		return emitted, usedNames
	}
	for _, dir := range []string{inboxDir(), filepath.Join(inboxDir(), "done")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			usedNames[ent.Name()] = true
			b, err := os.ReadFile(filepath.Join(dir, ent.Name()))
			if err != nil {
				continue
			}
			var ev Event
			if json.Unmarshal(b, &ev) != nil {
				continue
			}
			if ev.Kind == EventTimerDue && ev.Clears != nil && validTimerID(ev.Clears.Key) {
				if _, seen := emitted[ev.Clears.Key]; !seen {
					emitted[ev.Clears.Key] = ev.At.UTC()
				}
			}
		}
	}
	return emitted, usedNames
}

// fireDueTimers fires every pending timer with due_at <= env.now. Each due
// timer emits one idempotent timer_due inbox event and marks itself fired
// atomically under the timers lock.
func fireDueTimers(env timerTickEnv) ([]Timer, error) {
	rt, pg, rerr := openRuntimePG(context.Background())
	if rerr != nil {
		return nil, rerr
	}
	if !pg {
		entries, err := os.ReadDir(timersDir())
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !hasTimerFiles(entries) {
			return nil, nil
		}
	}
	now := env.now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	emit := env.writeEvent
	if emit == nil {
		emit = writeEvent
	}
	journal := env.journal
	if journal == nil {
		journal = appendJournal
	}

	var (
		fired []Timer
		errs  []error
	)
	lockErr := withTimersLock(func() error {
		var due []Timer
		if pg {
			list, lerr := rt.ops.ListTimers(context.Background())
			if lerr != nil {
				return lerr
			}
			for _, st := range list {
				rec, cerr := storeConvert[Timer](st)
				if cerr != nil {
					errs = append(errs, cerr)
					continue
				}
				if rec.Status == TimerStatusPending && !rec.DueAt.After(now) {
					due = append(due, rec)
				}
			}
		} else {
			curEntries, rerr := os.ReadDir(timersDir())
			if errors.Is(rerr, fs.ErrNotExist) {
				return nil
			}
			if rerr != nil {
				return rerr
			}
			for _, ent := range curEntries {
				if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
					continue
				}
				id := strings.TrimSuffix(ent.Name(), ".json")
				if !validTimerID(id) {
					continue
				}
				rec, lerr := readTimerFile(filepath.Join(timersDir(), ent.Name()), id)
				if lerr != nil {
					errs = append(errs, lerr)
					continue
				}
				if rec.Status == TimerStatusPending && !rec.DueAt.After(now) {
					due = append(due, rec)
				}
			}
		}
		if len(due) == 0 {
			return nil
		}
		sortTimers(due)
		emitted, usedNames := scanTimerInbox()

		for _, rec := range due {
			if prevAt, alreadyEmitted := emitted[rec.ID]; alreadyEmitted {
				firedAt := now
				if !prevAt.IsZero() {
					firedAt = prevAt.UTC()
				}
				rec.Status = TimerStatusFired
				rec.FiredAt = &firedAt
				if werr := writeTimer(rec); werr != nil {
					errs = append(errs, fmt.Errorf("timer %s mark fired: %w", rec.ID, werr))
					continue
				}
				fired = append(fired, rec)
				continue
			}

			eventAt := now
			for usedNames[inboxEventFileName(Event{Task: rec.Task, Kind: EventTimerDue, At: eventAt})] {
				eventAt = eventAt.Add(-time.Nanosecond)
			}
			ev := Event{
				Task:    rec.Task,
				Kind:    EventTimerDue,
				Summary: formatTimerDueSummary(rec),
				At:      eventAt,
				Clears:  &InboxCondition{Kind: "manual", Task: rec.Task, Key: rec.ID},
			}
			if werr := emit(ev); werr != nil {
				errs = append(errs, fmt.Errorf("timer %s inbox: %w", rec.ID, werr))
				continue
			}
			usedNames[inboxEventFileName(ev)] = true
			emitted[rec.ID] = eventAt

			firedAt := now
			rec.Status = TimerStatusFired
			rec.FiredAt = &firedAt
			if werr := writeTimer(rec); werr != nil {
				errs = append(errs, fmt.Errorf("timer %s mark fired: %w", rec.ID, werr))
				continue
			}
			fired = append(fired, rec)

			if jerr := journal(journalRecord{
				At:     now,
				Kind:   journalTimer,
				Task:   rec.Task,
				Class:  -1,
				Action: "fired",
				Pass:   true,
				Text:   ev.Summary,
			}); jerr != nil && env.logf != nil {
				env.logf("timer %s journal: %v", rec.ID, jerr)
			}
		}
		return nil
	})
	if lockErr != nil {
		errs = append(errs, lockErr)
	}
	return fired, errors.Join(errs...)
}

// timersTickHook drives due one-shot follow-up timers once per successful
// ticker pass. A state directory without timers is untouched.
var timersTickHook = tickHook{Name: "timers", Run: timerTickHook}

func init() { registerTickHook(timersTickHook) }

func timerTickHook(t Ticker, p tickPass) error {
	now := p.Now
	if now.IsZero() {
		now = t.clock()
	}
	var logf func(string, ...any)
	if t.log != nil {
		logf = t.log.Printf
	}
	fired, err := fireDueTimers(timerTickEnv{
		now:        now.UTC(),
		writeEvent: writeEvent,
		journal:    appendJournal,
		logf:       logf,
	})
	if logf != nil {
		for _, tm := range fired {
			logf("timer %s fired for %s (due %s): %s", tm.ID, tm.Task, tm.DueAt.UTC().Format(time.RFC3339), plainText(tm.Reason, 120))
		}
	}
	return err
}
