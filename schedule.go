package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Standing recurring scheduled missions ([schedules.<name>] + `quartermaster schedule`).
//
// Schedules turn Quartermaster from a one-shot task runner into a system that
// can own recurring operational responsibilities safely:
//   - Zero-dependency 5-field cron evaluator (min hour dom mon dow) and Go
//     duration interval evaluator (`every`).
//   - Strict active-task deduplication: any non-closed task (open, in_progress,
//     needs_me, blocked) carrying `schedule:<name>` suppresses spawning.
//   - Safe autonomy gating: `auto_dispatch = false` (default) creates the open
//     task and emits `schedule_created`; `auto_dispatch = true` checks Class 3
//     against the effective task level (clamped by `schedule.autonomy`,
//     `[autonomy] max`, and `autonomy-off`, never permitting unattended L8/L9
//     and never silently raising above the global dial). When denied, the open
//     task is still created and a `schedule_due` inbox event is emitted.
//   - Durable state in `<state dir>/schedules.json` updated atomically under
//     `schedules.lock`, with zero subprocesses and zero disk writes on no-op
//     ticks when nothing is due.

const (
	scheduleLabel       = "schedule:"
	scheduleStateFile   = "schedules.json"
	scheduleLockFile    = "schedules.lock"
	scheduleMinInterval = time.Minute

	scheduleOutcomeCreated        = "created"
	scheduleOutcomeDispatched     = "dispatched"
	scheduleOutcomeSkippedActive  = "skipped_active"
	scheduleOutcomeAutonomyDenied = "autonomy_denied"
	scheduleOutcomeError          = "error"
	scheduleOutcomeNotDue         = "not_due"
	scheduleOutcomeDisabled       = "disabled"
)

// cronSpec is a parsed 5-field cron schedule (min hour dom mon dow).
type cronSpec struct {
	min     uint64 // bits 0..59
	hour    uint32 // bits 0..23
	dom     uint32 // bits 1..31
	mon     uint16 // bits 1..12
	dow     uint8  // bits 0..6 (0=Sunday; 7 maps to 0)
	domWild bool   // true when raw dom field is "*"
	dowWild bool   // true when raw dow field is "*"
}

var (
	cronMonthNames = map[string]int{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
		"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
	}
	cronDOWNames = map[string]int{
		"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
	}
	// maxDaysInMonth is the maximum valid day of month (including leap Feb 29).
	maxDaysInMonth = [13]int{0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
)

// parseCron parses a standard 5-field cron expression:
//
//	minute (0-59)  hour (0-23)  day-of-month (1-31)  month (1-12)  day-of-week (0-7)
//
// Each field supports `*`, `*/N`, `a`, `a-b`, `a-b/N`, `a/N`, comma-separated
// lists, and standard 3-letter month/weekday names (`JAN`-`DEC`, `SUN`-`SAT`).
// Both 0 and 7 represent Sunday in day-of-week.
func parseCron(expr string) (cronSpec, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cronSpec{}, fmt.Errorf("expected 5 fields (min hour dom mon dow), got %d in %q", len(fields), expr)
	}
	minMask, err := parseCronField("minute", fields[0], 0, 59, 59, nil, 0)
	if err != nil {
		return cronSpec{}, err
	}
	hourMask, err := parseCronField("hour", fields[1], 0, 23, 23, nil, 0)
	if err != nil {
		return cronSpec{}, err
	}
	domMask, err := parseCronField("day-of-month", fields[2], 1, 31, 31, nil, 0)
	if err != nil {
		return cronSpec{}, err
	}
	monMask, err := parseCronField("month", fields[3], 1, 12, 12, cronMonthNames, 0)
	if err != nil {
		return cronSpec{}, err
	}
	dowMask, err := parseCronField("day-of-week", fields[4], 0, 6, 7, cronDOWNames, 7)
	if err != nil {
		return cronSpec{}, err
	}
	spec := cronSpec{
		min:     minMask,
		hour:    uint32(hourMask),
		dom:     uint32(domMask),
		mon:     uint16(monMask),
		dow:     uint8(dowMask),
		domWild: fields[2] == "*",
		dowWild: fields[4] == "*",
	}
	if spec.dowWild && !spec.hasPossibleCalendarDay() {
		return cronSpec{}, fmt.Errorf("impossible calendar date in %q (no matching month/day exists)", expr)
	}
	return spec, nil
}

func parseCronField(name, raw string, minVal, maxWild, maxVal int, names map[string]int, wrapMod int) (uint64, error) {
	if raw == "" {
		return 0, fmt.Errorf("%s field is empty", name)
	}
	var mask uint64
	for _, part := range strings.Split(raw, ",") {
		if part == "" {
			return 0, fmt.Errorf("%s field %q contains an empty list entry", name, raw)
		}
		var base string
		step := 1
		hasStep := false
		if slash := strings.IndexByte(part, '/'); slash >= 0 {
			if strings.IndexByte(part[slash+1:], '/') >= 0 {
				return 0, fmt.Errorf("%s field %q: invalid step syntax", name, part)
			}
			base = part[:slash]
			stepStr := part[slash+1:]
			if stepStr == "" {
				return 0, fmt.Errorf("%s field %q: missing step value", name, part)
			}
			s, err := strconv.Atoi(stepStr)
			if err != nil || s <= 0 {
				return 0, fmt.Errorf("%s field %q: step must be a positive integer", name, part)
			}
			step = s
			hasStep = true
		} else {
			base = part
		}
		if base == "" {
			return 0, fmt.Errorf("%s field %q: missing range before step", name, part)
		}
		var start, end int
		switch {
		case base == "*":
			start, end = minVal, maxWild
		case strings.Contains(base, "-"):
			loStr, hiStr, ok := strings.Cut(base, "-")
			if !ok || strings.Contains(hiStr, "-") || loStr == "" || hiStr == "" {
				return 0, fmt.Errorf("%s field %q: invalid range", name, part)
			}
			lo, err := parseCronAtom(loStr, minVal, maxVal, names)
			if err != nil {
				return 0, fmt.Errorf("%s field %q: %w", name, part, err)
			}
			hi, err := parseCronAtom(hiStr, minVal, maxVal, names)
			if err != nil {
				return 0, fmt.Errorf("%s field %q: %w", name, part, err)
			}
			if lo > hi {
				return 0, fmt.Errorf("%s field %q: range start %d exceeds end %d", name, part, lo, hi)
			}
			start, end = lo, hi
		default:
			v, err := parseCronAtom(base, minVal, maxVal, names)
			if err != nil {
				return 0, fmt.Errorf("%s field %q: %w", name, part, err)
			}
			start = v
			if hasStep {
				end = max(v, maxWild)
			} else {
				end = v
			}
		}
		for v := start; v <= end; v += step {
			bit := v
			if wrapMod > 0 {
				bit = v % wrapMod
			}
			mask |= 1 << uint(bit)
		}
	}
	if mask == 0 {
		return 0, fmt.Errorf("%s field %q matches no values", name, raw)
	}
	return mask, nil
}

func parseCronAtom(tok string, minVal, maxVal int, names map[string]int) (int, error) {
	if names != nil {
		if v, ok := names[strings.ToLower(tok)]; ok {
			return v, nil
		}
	}
	// Reject signs and whitespace explicitly so "+5" or "-1" never slip through.
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return 0, fmt.Errorf("invalid token %q", tok)
		}
	}
	if tok == "" {
		return 0, errors.New("empty value")
	}
	v, err := strconv.Atoi(tok)
	if err != nil {
		return 0, fmt.Errorf("invalid integer %q", tok)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range %d-%d", v, minVal, maxVal)
	}
	return v, nil
}

func (c cronSpec) hasPossibleCalendarDay() bool {
	for m := 1; m <= 12; m++ {
		if c.mon&(1<<uint(m)) == 0 {
			continue
		}
		for d := 1; d <= maxDaysInMonth[m]; d++ {
			if c.dom&(1<<uint(d)) != 0 {
				return true
			}
		}
	}
	return false
}

// matchesDay implements standard POSIX/Vixie cron day matching: when both
// day-of-month and day-of-week are restricted (neither is `*`), either matching
// activates the day; when one is `*`, only the other must match.
func (c cronSpec) matchesDay(t time.Time) bool {
	domMatch := c.dom&(1<<uint(t.Day())) != 0
	dowMatch := c.dow&(1<<uint(t.Weekday())) != 0
	switch {
	case c.domWild && c.dowWild:
		return true
	case c.domWild:
		return dowMatch
	case c.dowWild:
		return domMatch
	default:
		return domMatch || dowMatch
	}
}

// nextAfter returns the earliest wall-clock time in loc strictly after `after`
// that matches c. Advances monotonically through DST spring-forward gaps and
// fall-back transitions without looping backwards.
func (c cronSpec) nextAfter(loc *time.Location, after time.Time) (time.Time, bool) {
	if loc == nil {
		loc = time.Local
	}
	in := after.In(loc)
	// Start at the strictly next whole minute boundary in monotonic time.
	t := in.Add(-time.Duration(in.Second())*time.Second - time.Duration(in.Nanosecond()) + time.Minute)
	if t.Second() != 0 {
		t = t.Add(time.Duration(60-t.Second()) * time.Second)
	}
	if !t.After(in) {
		t = t.Add(time.Minute)
	}
	// Span 8 years so leap-day schedules (0 0 29 2 *) survive non-leap century
	// boundaries such as 2096 -> 2104.
	maxYear := in.Year() + 8
	for steps := 0; steps < 200000; steps++ {
		if t.Year() > maxYear {
			return time.Time{}, false
		}
		if c.mon&(1<<uint(t.Month())) == 0 {
			next := time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			if !next.After(t) {
				// Midnight DST spring-forward can resolve 00:00 backward to
				// 23:00 of the prior day (<= t); advance to the top of the
				// next hour so 01:xx slots on the new day are never skipped.
				next = t.Add(time.Duration(60-t.Minute()) * time.Minute)
			}
			t = next
			continue
		}
		if !c.matchesDay(t) {
			next := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			if !next.After(t) {
				next = t.Add(time.Duration(60-t.Minute()) * time.Minute)
			}
			t = next
			continue
		}
		if c.hour&(1<<uint(t.Hour())) == 0 {
			t = t.Add(time.Duration(60-t.Minute()) * time.Minute)
			continue
		}
		m := t.Minute()
		if c.min&(1<<uint(m)) == 0 {
			delta := 60 - m
			for cand := m + 1; cand < 60; cand++ {
				if c.min&(1<<uint(cand)) != 0 {
					delta = cand - m
					break
				}
			}
			t = t.Add(time.Duration(delta) * time.Minute)
			continue
		}
		return t, true
	}
	return time.Time{}, false
}

// nextCronAfter parses expr and returns the earliest time in loc strictly
// after `after`. loc defaults to time.Local when nil.
func nextCronAfter(expr string, loc *time.Location, after time.Time) (time.Time, error) {
	spec, err := parseCron(expr)
	if err != nil {
		return time.Time{}, err
	}
	next, ok := spec.nextAfter(loc, after)
	if !ok {
		return time.Time{}, fmt.Errorf("cron %q has no matching time within 8 years", expr)
	}
	return next, nil
}

// parseScheduleEvery parses and validates an `every` interval string as a
// positive Go duration >= 1m.
func parseScheduleEvery(raw string) (time.Duration, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return 0, fmt.Errorf("duration %q must be non-empty without surrounding whitespace", raw)
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (want Go duration like 6h or 24h): %w", raw, err)
	}
	if d < scheduleMinInterval {
		return 0, fmt.Errorf("duration %q must be at least %s", raw, scheduleMinInterval)
	}
	return d, nil
}

func (s ScheduleConfig) cadenceString() string {
	if strings.TrimSpace(s.Cron) != "" {
		c := "cron " + strings.Join(strings.Fields(s.Cron), " ")
		if s.Timezone != "" {
			c += " (" + s.Timezone + ")"
		}
		return c
	}
	return "every " + s.Every
}

func (s ScheduleConfig) specKey() string {
	if strings.TrimSpace(s.Cron) != "" {
		return "cron|" + strings.Join(strings.Fields(s.Cron), " ") + "|" + s.Timezone
	}
	if d, err := parseScheduleEvery(s.Every); err == nil {
		return "every|" + d.String()
	}
	return "every|" + s.Every
}

// nextDueAfter computes the next scheduled run time strictly after `after`.
func (s ScheduleConfig) nextDueAfter(after time.Time) (time.Time, error) {
	loc, err := s.location()
	if err != nil {
		return time.Time{}, err
	}
	if strings.TrimSpace(s.Cron) != "" {
		return nextCronAfter(s.Cron, loc, after)
	}
	d, err := parseScheduleEvery(s.Every)
	if err != nil {
		return time.Time{}, err
	}
	return after.In(loc).Add(d), nil
}

// scheduleDueAt determines the schedule's current due time and whether it is
// due at `now`. `anchor` is an optional in-memory previous-check timestamp
// (used by the ticker so a newly configured cron schedule still catches a
// boundary crossed between ticks without writing schedules.json on no-op ticks).
func scheduleDueAt(sc ScheduleConfig, entry ScheduleStateEntry, hasEntry bool, anchor, now time.Time) (time.Time, bool, error) {
	loc, err := sc.location()
	if err != nil {
		return time.Time{}, false, err
	}
	specKey := sc.specKey()
	if strings.TrimSpace(sc.Every) != "" {
		d, err := parseScheduleEvery(sc.Every)
		if err != nil {
			return time.Time{}, false, err
		}
		var due time.Time
		switch {
		case hasEntry && entry.Spec == specKey && !entry.NextDueAt.IsZero():
			due = entry.NextDueAt.In(loc)
		case hasEntry && !entry.LastFiredAt.IsZero():
			due = entry.LastFiredAt.In(loc).Add(d)
		default:
			due = now.In(loc)
		}
		return due, !now.Before(due), nil
	}
	spec, err := parseCron(sc.Cron)
	if err != nil {
		return time.Time{}, false, err
	}
	var due time.Time
	switch {
	case hasEntry && entry.Spec == specKey && !entry.NextDueAt.IsZero():
		due = entry.NextDueAt.In(loc)
	case hasEntry && entry.Spec == "" && !entry.LastFiredAt.IsZero():
		next, ok := spec.nextAfter(loc, entry.LastFiredAt)
		if !ok {
			return time.Time{}, false, fmt.Errorf("cron %q has no next matching time", sc.Cron)
		}
		due = next
	default:
		// First sight or changed cron/timezone spec: evaluate from the current
		// minute (or in-memory ticker anchor when crossing a boundary between ticks)
		// so editing a cron time does not retroactively fire past slots.
		in := now.In(loc)
		minuteStart := in.Add(-time.Duration(in.Second())*time.Second - time.Duration(in.Nanosecond()))
		searchAfter := minuteStart.Add(-time.Nanosecond)
		if !anchor.IsZero() && anchor.Before(searchAfter) {
			searchAfter = anchor
		}
		next, ok := spec.nextAfter(loc, searchAfter)
		if !ok {
			return time.Time{}, false, fmt.Errorf("cron %q has no next matching time", sc.Cron)
		}
		due = next
	}
	return due, !due.IsZero() && !now.Before(due), nil
}

// ScheduleState is the durable schedule execution state persisted in
// `<state dir>/schedules.json`.
type ScheduleState struct {
	Version   int                           `json:"version"`
	Schedules map[string]ScheduleStateEntry `json:"schedules"`
}

// ScheduleStateEntry persists the last outcome and next due timestamp for one
// named `[schedules.<name>]` entry.
type ScheduleStateEntry struct {
	Spec        string    `json:"spec,omitempty"`
	LastFiredAt time.Time `json:"last_fired_at,omitempty"`
	LastTaskID  string    `json:"last_bead_id,omitempty"` // compat: phase B (#434)
	LastOutcome string    `json:"last_outcome,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	NextDueAt   time.Time `json:"next_due_at,omitempty"`
}

func scheduleStatePath() string { return filepath.Join(stateDir(), scheduleStateFile) }
func scheduleLockPath() string  { return filepath.Join(stateDir(), scheduleLockFile) }

func emptyScheduleState() ScheduleState {
	return ScheduleState{
		Version:   1,
		Schedules: map[string]ScheduleStateEntry{},
	}
}

// loadScheduleState reads `<state dir>/schedules.json`. A missing file returns
// an empty state with nil error; corrupt JSON or read errors fail closed.
func loadScheduleState() (ScheduleState, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return ScheduleState{}, err
	} else if ok {
		sst, lerr := rt.ops.LoadScheduleState(context.Background())
		if lerr != nil {
			return ScheduleState{}, lerr
		}
		st, cerr := storeConvert[ScheduleState](sst)
		if cerr != nil {
			return ScheduleState{}, cerr
		}
		if st.Version == 0 {
			st.Version = 1
		}
		if st.Schedules == nil {
			st.Schedules = map[string]ScheduleStateEntry{}
		}
		return st, nil
	}
	b, err := os.ReadFile(scheduleStatePath())
	if errors.Is(err, fs.ErrNotExist) {
		return emptyScheduleState(), nil
	}
	if err != nil {
		return ScheduleState{}, fmt.Errorf("read %s: %w", scheduleStatePath(), err)
	}
	var st ScheduleState
	if err := json.Unmarshal(b, &st); err != nil {
		return ScheduleState{}, fmt.Errorf("parse %s: %w", scheduleStatePath(), err)
	}
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Schedules == nil {
		st.Schedules = map[string]ScheduleStateEntry{}
	}
	return st, nil
}

// saveScheduleState persists st atomically via temp file + rename.
func saveScheduleState(st ScheduleState) error {
	if st.Version == 0 {
		st.Version = 1
	}
	if st.Schedules == nil {
		st.Schedules = map[string]ScheduleStateEntry{}
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sst, cerr := storeConvert[store.ScheduleState](st)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveScheduleState(context.Background(), sst)
	}
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(scheduleStatePath(), append(b, '\n'))
}

// withScheduleLock acquires an exclusive flock on schedules.lock, loads
// schedules.json, runs fn, and writes schedules.json atomically only when
// dirty is true.
func withScheduleLock(fn func(*ScheduleState) (dirty bool, err error)) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.ops.WithScheduleLock(context.Background(), func(sst *store.ScheduleState) (bool, error) {
			st, cerr := storeConvert[ScheduleState](*sst)
			if cerr != nil {
				return false, cerr
			}
			if st.Version == 0 {
				st.Version = 1
			}
			if st.Schedules == nil {
				st.Schedules = map[string]ScheduleStateEntry{}
			}
			dirty, ferr := fn(&st)
			if dirty {
				conv, cerr := storeConvert[store.ScheduleState](st)
				if cerr != nil {
					return false, errors.Join(ferr, cerr)
				}
				*sst = conv
			}
			return dirty, ferr
		})
	}
	if err := os.MkdirAll(stateDir(), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(scheduleLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()

	st, err := loadScheduleState()
	if err != nil {
		return err
	}
	dirty, err := fn(&st)
	if dirty {
		if serr := saveScheduleState(st); serr != nil {
			return errors.Join(err, serr)
		}
	}
	return err
}

// scheduleTickerGate holds the ticker's in-memory 1-minute throttle timestamps
// so no-op ticks perform zero disk writes and zero subprocesses, while a
// transient error preserves the last successful check anchor so a crossed
// first-run cron boundary is retried instead of dropped.
type scheduleTickerGate struct {
	lastAttempt time.Time
	lastSuccess time.Time
}

// ScheduleEnv supplies external dependencies for schedule evaluation and CLI
// commands so unit tests run with zero real subprocesses.
type ScheduleEnv struct {
	nonClosed func() ([]Task, error)
	create    func(TaskCreateOpts) (Task, error)
	dispatch  func(id string, opts DispatchOpts) (string, error)
	event     func(Event) error
	journal   func(journalRecord) error
	autonomy  func() (autonomyState, bool, error)
	readJrn   func(since time.Time) ([]journalRecord, error)
	now       func() time.Time
	logf      func(string, ...any)
}

func liveScheduleEnv(cfg Config, h Herdr) ScheduleEnv {
	hh := h.on(cfg.coordSocket())
	return ScheduleEnv{
		nonClosed: cfg.readTasks().NonClosed,
		create:    Tasks{dir: cfg.tasksDir()}.Create,
		dispatch: func(id string, opts DispatchOpts) (string, error) {
			return dispatch(cfg, hh, id, opts)
		},
		event:   writeEvent,
		journal: appendJournal,
		autonomy: func() (autonomyState, bool, error) {
			s, err := loadAutonomy()
			return s, autonomyStopped(), err
		},
		readJrn: readJournal,
		now:     time.Now,
	}
}

func (e ScheduleEnv) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

func (e ScheduleEnv) loadAutonomyState() (autonomyState, bool, error) {
	if e.autonomy != nil {
		return e.autonomy()
	}
	s, err := loadAutonomy()
	return s, autonomyStopped(), err
}

func (e ScheduleEnv) readJournalSince(since time.Time) ([]journalRecord, error) {
	if e.readJrn != nil {
		return e.readJrn(since)
	}
	return readJournal(since)
}

// ScheduleRunResult describes the outcome of evaluating one schedule.
type ScheduleRunResult struct {
	Name       string     `json:"name"`
	Outcome    string     `json:"outcome"`
	DryRun     bool       `json:"dry_run,omitempty"`
	TaskID     string     `json:"bead_id,omitempty"`     // compat: phase B (#434)
	ActiveTask string     `json:"active_bead,omitempty"` // compat: phase B (#434)
	NextDueAt  *time.Time `json:"next_due_at,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	Error      string     `json:"error,omitempty"`
}

// ScheduleSummary is one row emitted by `quartermaster schedule list`.
type ScheduleSummary struct {
	Name         string     `json:"name"`
	Enabled      bool       `json:"enabled"`
	Cadence      string     `json:"cadence"`
	Cron         string     `json:"cron,omitempty"`
	Every        string     `json:"every,omitempty"`
	Timezone     string     `json:"timezone,omitempty"`
	Title        string     `json:"title"`
	Repo         string     `json:"repo,omitempty"`
	Role         string     `json:"role,omitempty"`
	Agent        string     `json:"agent,omitempty"`
	Priority     int        `json:"priority"`
	Autonomy     *int       `json:"autonomy,omitempty"`
	AllowActions []string   `json:"allow_actions,omitempty"`
	Lock         string     `json:"lock,omitempty"`
	AutoDispatch bool       `json:"auto_dispatch"`
	Due          bool       `json:"due"`
	NextDueAt    *time.Time `json:"next_due_at,omitempty"`
	ActiveTask   string     `json:"active_bead,omitempty"` // compat: phase B (#434)
	ActiveStatus string     `json:"active_status,omitempty"`
	LastFiredAt  *time.Time `json:"last_fired_at,omitempty"`
	LastTaskID   string     `json:"last_bead_id,omitempty"` // compat: phase B (#434)
	LastOutcome  string     `json:"last_outcome,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
}

// scheduleStandingGlobalLevel resolves the standing (non-lease) global
// autonomy level, ignoring any global lease on s.Leases[""] (active or
// expired) and any out-of-range standing s.Level > maxStanding. When a global
// lease is present, it reverts to *s.Leases[""].Prev if set and within
// 0..maxStanding, else cfg.Autonomy.Level, clamped to min(Max, maxStanding).
func scheduleStandingGlobalLevel(cfg Config, s autonomyState) (lvl int, why string, leased bool) {
	maxAllowed := min(cfg.Autonomy.Max, maxStanding)
	lease, hasLease := s.Leases[""]
	raw := cfg.Autonomy.global(s)
	leased = hasLease || raw > maxStanding
	if leased {
		if hasLease && lease.Prev != nil && *lease.Prev >= 0 && *lease.Prev <= maxStanding {
			raw = *lease.Prev
		} else {
			raw = cfg.Autonomy.Level
		}
	}
	if raw < 0 {
		raw = 0
	}
	if raw > maxAllowed {
		return maxAllowed, fmt.Sprintf("[autonomy] max = %d", cfg.Autonomy.Max), leased
	}
	return raw, "", leased
}

// scheduleEffectiveLevel computes the effective autonomy level for a standing
// schedule without ever silently raising above the standing global dial,
// exceeding `[autonomy] max`, bypassing `autonomy-off`, or inheriting L8/L9
// leases.
func scheduleEffectiveLevel(cfg Config, name string, sc ScheduleConfig, s autonomyState, stopped bool) (int, string) {
	lvl, why, _ := scheduleStandingGlobalLevel(cfg, s)
	if stopped && lvl > stopCap {
		lvl = stopCap
		why = "autonomy is off (`quartermaster autonomy on`)"
	}
	if sc.Autonomy != nil && *sc.Autonomy < lvl {
		lvl = *sc.Autonomy
		why = fmt.Sprintf("[schedules.%s] autonomy = %d", name, *sc.Autonomy)
	}
	return lvl, why
}

// scheduleTaskAutonomyCap returns the `autonomy:N` label value to apply on a
// newly created scheduled task. When `sc.Autonomy` is configured, it clamps to
// the pre-lease standing global level and `[autonomy] max` so creating a
// scheduled task never silently raises autonomy above the global dial. When
// `sc.Autonomy` is unset while a global lease is active (or s.Level exceeds
// maxStanding), it pins the task to the pre-lease standing global level so
// unattended scheduled tasks never inherit or escalate from a global lease.
func scheduleTaskAutonomyCap(cfg Config, sc ScheduleConfig, s autonomyState, autoErr error) (int, bool) {
	if sc.Autonomy == nil {
		if autoErr == nil {
			standing, _, leased := scheduleStandingGlobalLevel(cfg, s)
			if leased {
				return standing, true
			}
		}
		return 0, false
	}
	if autoErr != nil {
		return 0, true
	}
	standing, _, _ := scheduleStandingGlobalLevel(cfg, s)
	return min(*sc.Autonomy, standing), true
}

func loadScheduleDescription(name string, sc ScheduleConfig) (string, error) {
	var parts []string
	if s := strings.TrimSpace(sc.Description); s != "" {
		parts = append(parts, s)
	}
	if sc.DescriptionFile != "" {
		p := expandHome(sc.DescriptionFile)
		b, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("schedule %s description_file %s: %w", name, p, err)
		}
		if s := strings.TrimSpace(string(b)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func scheduleTaskLabels(cfg Config, name string, sc ScheduleConfig, autoState autonomyState, autoErr error) []string {
	labels := make([]string, 0, len(sc.Labels)+5)
	labels = append(labels, scheduleLabel+name)
	if sc.Repo != "" {
		labels = append(labels, repoLabel+sc.Repo)
	}
	if sc.Role != "" {
		labels = append(labels, roleLabel+sc.Role)
	}
	if sc.Lock != "" {
		labels = append(labels, resourceLockLabel+sc.Lock)
	}
	if capLvl, ok := scheduleTaskAutonomyCap(cfg, sc, autoState, autoErr); ok {
		labels = append(labels, levelLabel+strconv.Itoa(capLvl))
	}
	labels = append(labels, sc.Labels...)
	return dedupeStrings(labels)
}

// taskSchedule returns the single schedule:<name> label on b, "" if none is
// present, or an error if b carries an empty/malformed or multiple distinct
// schedule:* labels.
func taskSchedule(b Task) (string, error) {
	var found []string
	for _, l := range b.Labels {
		name, ok := strings.CutPrefix(l, scheduleLabel)
		if !ok {
			continue
		}
		if name == "" || strings.TrimSpace(name) != name {
			return "", fmt.Errorf("%s has an invalid %s label %q", b.ID, scheduleLabel, l)
		}
		if !slices.Contains(found, name) {
			found = append(found, name)
		}
	}
	if len(found) > 1 {
		return "", fmt.Errorf("%s has multiple schedule labels (%s)", b.ID, strings.Join(found, ", "))
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return "", nil
}

// taskRepo returns the single repo:<name> label on b, "" if none is present,
// or an error if b carries an empty/malformed or multiple distinct repo:* labels.
func taskRepo(b Task) (string, error) {
	var found []string
	for _, l := range b.Labels {
		name, ok := strings.CutPrefix(l, repoLabel)
		if !ok {
			continue
		}
		if name == "" || strings.TrimSpace(name) != name {
			return "", fmt.Errorf("%s has an invalid %s label %q", b.ID, repoLabel, l)
		}
		if !slices.Contains(found, name) {
			found = append(found, name)
		}
	}
	if len(found) > 1 {
		return "", fmt.Errorf("%s has multiple repo labels (%s)", b.ID, strings.Join(found, ", "))
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return "", nil
}

// findActiveScheduleTask scans all non-closed tasks (open, in_progress,
// needs_me, blocked, etc.) for label `schedule:<name>`. When multiple exist,
// active worker statuses sort ahead of open and tie-break by ID.
func findActiveScheduleTask(name string, nonClosed []Task) (Task, bool) {
	want := scheduleLabel + name
	var matches []Task
	for _, b := range nonClosed {
		if b.Status == StatusClosed {
			continue
		}
		if b.HasLabel(want) {
			matches = append(matches, b)
		}
	}
	if len(matches) == 0 {
		return Task{}, false
	}
	sort.Slice(matches, func(i, j int) bool {
		ai := isActiveStatus(matches[i].Status)
		aj := isActiveStatus(matches[j].Status)
		if ai != aj {
			return ai
		}
		return matches[i].ID < matches[j].ID
	})
	return matches[0], true
}

// checkScheduleAutoDispatch evaluates whether `auto_dispatch = true` is allowed
// for task `b` under actor `by` at `now`. Returns (allowed, reqClass, reason).
func checkScheduleAutoDispatch(cfg Config, env ScheduleEnv, name string, sc ScheduleConfig, b Task, by string, autoState autonomyState, stopped bool, autoErr error, now time.Time) (bool, int, string) {
	reqClass := classHousekeeping
	role, rerr := cfg.resolveRoleForTask(b, sc.Role)
	if rerr != nil {
		return false, maxStanding, rerr.Error()
	}
	if cls, _, cerr := cfg.dispatchAutonomyClass(b, role); cerr != nil {
		return false, maxStanding, cerr.Error()
	} else if cls > reqClass {
		reqClass = cls
	}
	if role.Name == roleAutoresearch {
		spendUSD := strings.TrimSpace(cfg.Autoresearch.DefaultSpendUSD)
		if spendUSD == "" {
			return false, classSpendUnknown, fmt.Sprintf("%v: role:autoresearch requires [autoresearch] default_spend_usd for auto_dispatch (unbounded spend is class %d)", errNotAutonomous, classSpendUnknown)
		}
		if spendCls, serr := spendClass(spendUSD); serr != nil {
			return false, classSpendUnknown, fmt.Sprintf("autoresearch spend: %v", serr)
		} else if spendCls > reqClass {
			reqClass = spendCls
		}
	}
	if cfg.isOperator(by) {
		return true, reqClass, ""
	}
	if autoErr != nil {
		return false, reqClass, fmt.Sprintf("cannot read autonomy state: %v", autoErr)
	}
	lvl, why := scheduleEffectiveLevel(cfg, name, sc, autoState, stopped)
	if _, err := cfg.allow(b.ID, by, "schedule auto_dispatch", reqClass, lvl, why); err != nil {
		schedAllowName, schedAllowed := cfg.scheduleAllowsAction(b, "dispatch", reqClass, autoState, stopped, autoErr)
		if reqClass > actionClasses["dispatch"] || !schedAllowed || schedAllowName != name {
			if why == "" && reqClass <= actionClasses["dispatch"] {
				if extraWhy := cfg.scheduleAllowDenyReason(b, "dispatch", reqClass, autoState, stopped, autoErr); extraWhy != "" {
					_, err = cfg.allow(b.ID, by, "schedule auto_dispatch", reqClass, lvl, extraWhy)
				}
			}
			return false, reqClass, err.Error()
		}
	}
	recs, err := env.readJournalSince(now.Add(-budgetWindow))
	if err != nil {
		return false, reqClass, fmt.Sprintf("cannot read autonomy journal: %v", err)
	}
	if spent := budgetSpent(cfg.Autonomy.Budget, recs, b.ID, reqClass, "dispatch"); spent != "" {
		op := cfg.operatorName()
		return false, reqClass, fmt.Sprintf("%v: %s; ask %s, and on their go rerun with --by %s", errNotAutonomous, spent, op, op)
	}
	return true, reqClass, ""
}

// evaluateSchedulePass evaluates due schedules (or one named schedule when
// targetName != ""). When haveTasks is true (ticker pass), it reuses the
// already-fetched non-closed tasks instead of spawning a duplicate `bd list`.
// When no schedules are configured or none are due (and !force), it performs
// zero subprocesses and zero disk writes.
func evaluateSchedulePass(
	cfg Config,
	env ScheduleEnv,
	allTasks []Task,
	haveTasks bool,
	targetName string,
	dryRun bool,
	force bool,
	by string,
	anchor time.Time,
) ([]ScheduleRunResult, error) {
	if by == "" {
		by = "coordinator"
	}
	now := env.clock()
	if targetName != "" {
		if _, ok := cfg.Schedules[targetName]; !ok {
			return nil, fmt.Errorf("schedule %q is not configured", targetName)
		}
	} else if len(cfg.Schedules) == 0 {
		return nil, nil
	}

	// Fast read-only pre-check before touching schedules.lock or spawning bd:
	// guarantees zero disk writes and zero subprocesses when nothing is due.
	st, err := loadScheduleState()
	if err != nil {
		return nil, err
	}
	names := []string{targetName}
	if targetName == "" {
		names = slices.Sorted(maps.Keys(cfg.Schedules))
	}

	type candidate struct {
		name    string
		sc      ScheduleConfig
		dueAt   time.Time
		isDue   bool
		enabled bool
	}
	var dueList []candidate
	for _, name := range names {
		sc := cfg.Schedules[name]
		if !sc.enabled() {
			if targetName != "" && !force {
				return nil, fmt.Errorf("schedule %q is disabled (pass --force to run anyway)", name)
			}
			if targetName == "" {
				continue
			}
		}
		entry, hasEntry := st.Schedules[name]
		dueAt, isDue, derr := scheduleDueAt(sc, entry, hasEntry, anchor, now)
		if derr != nil {
			return nil, fmt.Errorf("schedule %s: %w", name, derr)
		}
		if !isDue && !force {
			if targetName != "" {
				dueCopy := dueAt
				return []ScheduleRunResult{{
					Name:      name,
					Outcome:   scheduleOutcomeNotDue,
					DryRun:    dryRun,
					NextDueAt: &dueCopy,
					Reason:    fmt.Sprintf("not due until %s", dueAt.Format(time.RFC3339)),
				}}, nil
			}
			continue
		}
		dueList = append(dueList, candidate{
			name:    name,
			sc:      sc,
			dueAt:   dueAt,
			isDue:   isDue,
			enabled: sc.enabled(),
		})
	}
	if len(dueList) == 0 {
		return nil, nil
	}

	loadTasks := func() ([]Task, error) {
		if haveTasks {
			return slices.Clone(allTasks), nil
		}
		if env.nonClosed == nil {
			return nil, errors.New("tasks reader unavailable")
		}
		return env.nonClosed()
	}

	if dryRun {
		nonClosed, err := loadTasks()
		if err != nil {
			return nil, err
		}
		autoState, stopped, autoErr := env.loadAutonomyState()
		results := make([]ScheduleRunResult, 0, len(dueList))
		for _, c := range dueList {
			res := dryRunOneSchedule(cfg, env, c.name, c.sc, nonClosed, by, autoState, stopped, autoErr, now)
			results = append(results, res)
		}
		return results, nil
	}

	var results []ScheduleRunResult
	err = withScheduleLock(func(locked *ScheduleState) (bool, error) {
		var (
			nonClosed   []Task
			tasksLoaded bool
			autoState   autonomyState
			stopped     bool
			autoErr     error
			autoLoaded  bool
			dirty       bool
		)
		for _, c := range dueList {
			entry, hasEntry := locked.Schedules[c.name]
			dueAt, isDue, derr := scheduleDueAt(c.sc, entry, hasEntry, anchor, now)
			if derr != nil {
				return dirty, fmt.Errorf("schedule %s: %w", c.name, derr)
			}
			// Re-verify due status under the lock so concurrent ticker/CLI runs
			// never double-fire the same schedule slot.
			if !isDue && !force {
				if targetName != "" {
					dueCopy := dueAt
					results = append(results, ScheduleRunResult{
						Name:      c.name,
						Outcome:   scheduleOutcomeNotDue,
						NextDueAt: &dueCopy,
						Reason:    fmt.Sprintf("not due until %s", dueAt.Format(time.RFC3339)),
					})
				}
				continue
			}
			if !tasksLoaded {
				var berr error
				nonClosed, berr = loadTasks()
				if berr != nil {
					return dirty, berr
				}
				tasksLoaded = true
			}
			if !autoLoaded {
				autoState, stopped, autoErr = env.loadAutonomyState()
				autoLoaded = true
			}
			res, nextEntry, createdTask := executeOneSchedule(cfg, env, c.name, c.sc, entry, isDue, nonClosed, by, autoState, stopped, autoErr, now)
			locked.Schedules[c.name] = nextEntry
			dirty = true
			if createdTask != nil {
				nonClosed = append(nonClosed, *createdTask)
			}
			results = append(results, res)
		}
		return dirty, nil
	})
	return results, err
}

func dryRunOneSchedule(
	cfg Config,
	env ScheduleEnv,
	name string,
	sc ScheduleConfig,
	nonClosed []Task,
	by string,
	autoState autonomyState,
	stopped bool,
	autoErr error,
	now time.Time,
) ScheduleRunResult {
	nextDue, _ := sc.nextDueAfter(now)
	var nextPtr *time.Time
	if !nextDue.IsZero() {
		nextPtr = &nextDue
	}
	if active, ok := findActiveScheduleTask(name, nonClosed); ok {
		return ScheduleRunResult{
			Name:       name,
			Outcome:    scheduleOutcomeSkippedActive,
			DryRun:     true,
			ActiveTask: active.ID,
			NextDueAt:  nextPtr,
			Reason:     fmt.Sprintf("active task %s (%s) already carries %s%s", active.ID, active.Status, scheduleLabel, name),
		}
	}
	if _, err := loadScheduleDescription(name, sc); err != nil {
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeError,
			DryRun:    true,
			NextDueAt: nextPtr,
			Error:     err.Error(),
		}
	}
	labels := scheduleTaskLabels(cfg, name, sc, autoState, autoErr)
	synthetic := Task{
		ID:       "<new>",
		Title:    strings.TrimSpace(sc.Title),
		Status:   StatusOpen,
		Priority: sc.effectivePriority(),
		Labels:   labels,
	}
	if !sc.AutoDispatch {
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeCreated,
			DryRun:    true,
			NextDueAt: nextPtr,
			Reason:    fmt.Sprintf("would create open task %q and emit %s", synthetic.Title, EventScheduleCreated),
		}
	}
	allowed, _, reason := checkScheduleAutoDispatch(cfg, env, name, sc, synthetic, by, autoState, stopped, autoErr, now)
	if !allowed {
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeAutonomyDenied,
			DryRun:    true,
			NextDueAt: nextPtr,
			Reason:    reason,
		}
	}
	return ScheduleRunResult{
		Name:      name,
		Outcome:   scheduleOutcomeDispatched,
		DryRun:    true,
		NextDueAt: nextPtr,
		Reason:    fmt.Sprintf("would create and dispatch task %q", synthetic.Title),
	}
}

func executeOneSchedule(
	cfg Config,
	env ScheduleEnv,
	name string,
	sc ScheduleConfig,
	prev ScheduleStateEntry,
	wasDue bool,
	nonClosed []Task,
	by string,
	autoState autonomyState,
	stopped bool,
	autoErr error,
	now time.Time,
) (ScheduleRunResult, ScheduleStateEntry, *Task) {
	nextDue, _ := sc.nextDueAfter(now)
	specKey := sc.specKey()
	entry := prev
	entry.Spec = specKey

	recordJournal := func(class int, action string, pass bool, taskID, text string) {
		if env.journal != nil {
			_ = env.journal(journalRecord{
				At:     now,
				Kind:   journalSchedule,
				Task:   taskID,
				Class:  class,
				Action: action,
				Pass:   pass,
				Text:   text,
			})
		}
	}

	// 1. Strict active-task deduplication across all non-closed tasks.
	if active, ok := findActiveScheduleTask(name, nonClosed); ok {
		entry.LastOutcome = scheduleOutcomeSkippedActive
		entry.LastTaskID = active.ID
		entry.LastError = ""
		if wasDue || entry.NextDueAt.IsZero() || !entry.NextDueAt.After(now) {
			entry.NextDueAt = nextDue
		}
		reason := fmt.Sprintf("active task %s (%s) already carries %s%s", active.ID, active.Status, scheduleLabel, name)
		recordJournal(classHousekeeping, scheduleOutcomeSkippedActive, true, active.ID, fmt.Sprintf("schedule %s: %s", name, reason))
		dueCopy := entry.NextDueAt
		return ScheduleRunResult{
			Name:       name,
			Outcome:    scheduleOutcomeSkippedActive,
			ActiveTask: active.ID,
			NextDueAt:  &dueCopy,
			Reason:     reason,
		}, entry, nil
	}

	// 2. Load description (failing closed if description_file cannot be read).
	desc, err := loadScheduleDescription(name, sc)
	if err != nil {
		entry.LastOutcome = scheduleOutcomeError
		entry.LastError = err.Error()
		entry.NextDueAt = nextDue
		recordJournal(classHousekeeping, scheduleOutcomeError, false, "", err.Error())
		dueCopy := entry.NextDueAt
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeError,
			NextDueAt: &dueCopy,
			Error:     err.Error(),
		}, entry, nil
	}

	// 3. Create the scheduled task with schedule:<name> and clamped autonomy cap.
	if env.create == nil {
		err := errors.New("task creator unavailable")
		entry.LastOutcome = scheduleOutcomeError
		entry.LastError = err.Error()
		entry.NextDueAt = nextDue
		recordJournal(classHousekeeping, scheduleOutcomeError, false, "", err.Error())
		dueCopy := entry.NextDueAt
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeError,
			NextDueAt: &dueCopy,
			Error:     err.Error(),
		}, entry, nil
	}
	labels := scheduleTaskLabels(cfg, name, sc, autoState, autoErr)
	createOpts := TaskCreateOpts{
		Title:       strings.TrimSpace(sc.Title),
		Type:        "task",
		Priority:    sc.effectivePriority(),
		Description: desc,
		Labels:      labels,
	}
	created, err := env.create(createOpts)
	if err != nil {
		entry.LastOutcome = scheduleOutcomeError
		entry.LastError = err.Error()
		entry.NextDueAt = nextDue
		recordJournal(classHousekeeping, scheduleOutcomeError, false, "", fmt.Sprintf("schedule %s create failed: %v", name, err))
		dueCopy := entry.NextDueAt
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeError,
			NextDueAt: &dueCopy,
			Error:     err.Error(),
		}, entry, nil
	}
	if len(created.Labels) == 0 {
		created.Labels = slices.Clone(labels)
	}
	if created.Status == "" {
		created.Status = StatusOpen
	}
	entry.LastFiredAt = now
	entry.LastTaskID = created.ID
	entry.NextDueAt = nextDue

	emitEvent := func(kind EventKind, summary string) {
		if env.event == nil {
			return
		}
		if err := env.event(Event{
			Task:    created.ID,
			Kind:    kind,
			Summary: summary,
			At:      now,
			Clears:  &InboxCondition{Kind: "schedule_open", Task: created.ID, Key: name},
		}); err != nil && env.logf != nil {
			env.logf("schedule %s: write %s event: %v", name, kind, err)
		}
	}

	// 4. Default path: auto_dispatch = false -> leave open + emit schedule_created.
	if !sc.AutoDispatch {
		entry.LastOutcome = scheduleOutcomeCreated
		entry.LastError = ""
		summary := fmt.Sprintf("schedule %s created %s (%s)", name, created.ID, shortTitle(created.Title, 80))
		emitEvent(EventScheduleCreated, summary)
		recordJournal(classHousekeeping, scheduleOutcomeCreated, true, created.ID, summary)
		dueCopy := entry.NextDueAt
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeCreated,
			TaskID:    created.ID,
			NextDueAt: &dueCopy,
			Reason:    summary,
		}, entry, &created
	}

	// 5. auto_dispatch = true -> gate Class 3 (or higher role class) safely.
	allowed, reqClass, denyReason := checkScheduleAutoDispatch(cfg, env, name, sc, created, by, autoState, stopped, autoErr, now)
	if !allowed {
		entry.LastOutcome = scheduleOutcomeAutonomyDenied
		entry.LastError = denyReason
		summary := fmt.Sprintf("schedule %s created %s (%s); auto_dispatch denied: %s", name, created.ID, shortTitle(created.Title, 60), denyReason)
		emitEvent(EventScheduleDue, summary)
		recordJournal(reqClass, scheduleOutcomeAutonomyDenied, false, created.ID, summary)
		dueCopy := entry.NextDueAt
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeAutonomyDenied,
			TaskID:    created.ID,
			NextDueAt: &dueCopy,
			Reason:    denyReason,
		}, entry, &created
	}

	// 6. Dispatch the created task.
	if env.dispatch == nil {
		err := errors.New("dispatcher unavailable")
		entry.LastOutcome = scheduleOutcomeError
		entry.LastError = err.Error()
		summary := fmt.Sprintf("schedule %s created %s (%s); auto_dispatch failed: %v", name, created.ID, shortTitle(created.Title, 60), err)
		emitEvent(EventScheduleDue, summary)
		recordJournal(reqClass, scheduleOutcomeError, false, created.ID, summary)
		dueCopy := entry.NextDueAt
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeError,
			TaskID:    created.ID,
			NextDueAt: &dueCopy,
			Error:     err.Error(),
		}, entry, &created
	}

	msg, derr := env.dispatch(created.ID, DispatchOpts{
		Kind: sc.Agent,
		Role: sc.Role,
		By:   by,
	})
	if derr != nil {
		if errors.Is(derr, errNotAutonomous) {
			entry.LastOutcome = scheduleOutcomeAutonomyDenied
			entry.LastError = derr.Error()
			summary := fmt.Sprintf("schedule %s created %s (%s); auto_dispatch denied: %v", name, created.ID, shortTitle(created.Title, 60), derr)
			emitEvent(EventScheduleDue, summary)
			recordJournal(reqClass, scheduleOutcomeAutonomyDenied, false, created.ID, summary)
			dueCopy := entry.NextDueAt
			return ScheduleRunResult{
				Name:      name,
				Outcome:   scheduleOutcomeAutonomyDenied,
				TaskID:    created.ID,
				NextDueAt: &dueCopy,
				Reason:    derr.Error(),
			}, entry, &created
		}
		entry.LastOutcome = scheduleOutcomeError
		entry.LastError = derr.Error()
		summary := fmt.Sprintf("schedule %s created %s (%s); auto_dispatch failed: %v", name, created.ID, shortTitle(created.Title, 60), derr)
		emitEvent(EventScheduleDue, summary)
		recordJournal(reqClass, scheduleOutcomeError, false, created.ID, summary)
		dueCopy := entry.NextDueAt
		return ScheduleRunResult{
			Name:      name,
			Outcome:   scheduleOutcomeError,
			TaskID:    created.ID,
			NextDueAt: &dueCopy,
			Error:     derr.Error(),
		}, entry, &created
	}

	created.Status = StatusInProgress
	entry.LastOutcome = scheduleOutcomeDispatched
	entry.LastError = ""
	summary := fmt.Sprintf("schedule %s created and dispatched %s (%s)", name, created.ID, shortTitle(created.Title, 60))
	if msg != "" {
		summary += " — " + shortTitle(msg, 100)
	}
	recordJournal(reqClass, scheduleOutcomeDispatched, true, created.ID, summary)
	dueCopy := entry.NextDueAt
	return ScheduleRunResult{
		Name:      name,
		Outcome:   scheduleOutcomeDispatched,
		TaskID:    created.ID,
		NextDueAt: &dueCopy,
		Reason:    summary,
	}, entry, &created
}

// buildScheduleSummaries produces deterministic status rows for
// `quartermaster schedule list`.
func buildScheduleSummaries(cfg Config, env ScheduleEnv) ([]ScheduleSummary, error) {
	if len(cfg.Schedules) == 0 {
		return []ScheduleSummary{}, nil
	}
	st, err := loadScheduleState()
	if err != nil {
		return nil, err
	}
	if env.nonClosed == nil {
		return nil, errors.New("tasks reader unavailable")
	}
	nonClosed, err := env.nonClosed()
	if err != nil {
		return nil, err
	}
	now := env.clock()
	names := slices.Sorted(maps.Keys(cfg.Schedules))
	out := make([]ScheduleSummary, 0, len(names))
	for _, name := range names {
		sc := cfg.Schedules[name]
		entry, hasEntry := st.Schedules[name]
		row := ScheduleSummary{
			Name:         name,
			Enabled:      sc.enabled(),
			Cadence:      sc.cadenceString(),
			Cron:         sc.Cron,
			Every:        sc.Every,
			Timezone:     sc.Timezone,
			Title:        strings.TrimSpace(sc.Title),
			Repo:         sc.Repo,
			Role:         sc.Role,
			Agent:        sc.Agent,
			Priority:     sc.effectivePriority(),
			Autonomy:     sc.Autonomy,
			AllowActions: slices.Clone(sc.AllowActions),
			Lock:         sc.Lock,
			AutoDispatch: sc.AutoDispatch,
			LastTaskID:   entry.LastTaskID,
			LastOutcome:  entry.LastOutcome,
			LastError:    entry.LastError,
		}
		if !entry.LastFiredAt.IsZero() {
			t := entry.LastFiredAt
			row.LastFiredAt = &t
		}
		if sc.enabled() {
			if dueAt, isDue, derr := scheduleDueAt(sc, entry, hasEntry, time.Time{}, now); derr == nil && !dueAt.IsZero() {
				t := dueAt
				row.NextDueAt = &t
				row.Due = isDue
			}
		}
		if active, ok := findActiveScheduleTask(name, nonClosed); ok {
			row.ActiveTask = active.ID
			row.ActiveStatus = active.Status
		}
		out = append(out, row)
	}
	return out, nil
}

const scheduleUsage = `Usage:
  quartermaster schedule list [--json]
  quartermaster schedule check [--dry-run] [--json] [--by WHO]
  quartermaster schedule run <name> [--dry-run] [--force] [--by WHO] [--json]
`

func scheduleCmd(cfg Config, env ScheduleEnv, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(out, scheduleUsage)
		return nil
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return scheduleListCmd(cfg, env, rest, out)
	case "check":
		return scheduleCheckCmd(cfg, env, rest, out)
	case "run":
		return scheduleRunCmd(cfg, env, rest, out)
	default:
		return fmt.Errorf("unknown schedule subcommand %q\n\n%s", sub, strings.TrimSpace(scheduleUsage))
	}
}

func scheduleListCmd(cfg Config, env ScheduleEnv, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("schedule list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return errors.New("usage: quartermaster schedule list [--json]")
	}
	rows, err := buildScheduleSummaries(cfg, env)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "no schedules configured")
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tCADENCE\tNEXT DUE\tACTIVE TASK\tLAST RUN\tOUTCOME")
	for _, r := range rows {
		state := "enabled"
		if !r.Enabled {
			state = "paused"
		} else if r.Due {
			state = "due"
		}
		nextDue := "-"
		if r.NextDueAt != nil {
			nextDue = r.NextDueAt.Format(time.RFC3339)
		}
		active := "-"
		if r.ActiveTask != "" {
			active = fmt.Sprintf("%s (%s)", r.ActiveTask, r.ActiveStatus)
		}
		lastRun := "-"
		if r.LastFiredAt != nil {
			lastRun = r.LastFiredAt.Format(time.RFC3339)
		}
		outcome := "-"
		if r.LastOutcome != "" {
			outcome = r.LastOutcome
			if r.LastTaskID != "" {
				outcome += " (" + r.LastTaskID + ")"
			}
			if r.LastOutcome == scheduleOutcomeError && r.LastError != "" {
				outcome += ": " + shortTitle(r.LastError, 60)
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Name, state, r.Cadence, nextDue, active, lastRun, outcome)
	}
	return tw.Flush()
}

func scheduleCheckCmd(cfg Config, env ScheduleEnv, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("schedule check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "evaluate without creating tasks, dispatching, or writing state")
	asJSON := fs.Bool("json", false, "output JSON")
	by := fs.String("by", "coordinator", "who triggered this check (coordinator or operator)")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return errors.New("usage: quartermaster schedule check [--dry-run] [--json] [--by WHO]")
	}
	results, err := evaluateSchedulePass(cfg, env, nil, false, "", *dryRun, false, *by, time.Time{})
	if err != nil {
		return err
	}
	if results == nil {
		results = []ScheduleRunResult{}
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(results); err != nil {
			return err
		}
		return scheduleResultsError(results)
	}
	if len(results) == 0 {
		fmt.Fprintln(out, "no schedules due")
		return nil
	}
	for _, r := range results {
		fmt.Fprintln(out, formatScheduleRunResult(r))
	}
	return scheduleResultsError(results)
}

func scheduleRunCmd(cfg Config, env ScheduleEnv, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("schedule run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "evaluate without creating tasks, dispatching, or writing state")
	force := fs.Bool("force", false, "fire even if not yet due or disabled (still respects active-task deduplication)")
	by := fs.String("by", "coordinator", "who triggered this run (coordinator or operator)")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return errors.New("usage: quartermaster schedule run <name> [--dry-run] [--force] [--by WHO] [--json]")
	}
	name := strings.TrimSpace(pos[0])
	results, err := evaluateSchedulePass(cfg, env, nil, false, name, *dryRun, *force, *by, time.Time{})
	if err != nil {
		return err
	}
	if len(results) == 0 {
		return fmt.Errorf("schedule %q produced no result", name)
	}
	res := results[0]
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			return err
		}
		return scheduleResultsError(results)
	}
	fmt.Fprintln(out, formatScheduleRunResult(res))
	return scheduleResultsError(results)
}

func scheduleResultsError(results []ScheduleRunResult) error {
	var errs []error
	for _, r := range results {
		if r.Outcome == scheduleOutcomeError {
			msg := r.Error
			if msg == "" {
				msg = "schedule evaluation failed"
			}
			errs = append(errs, fmt.Errorf("schedule %s: %s", r.Name, msg))
		}
	}
	return errors.Join(errs...)
}

func formatScheduleRunResult(r ScheduleRunResult) string {
	prefix := ""
	if r.DryRun {
		prefix = "[dry-run] "
	}
	switch r.Outcome {
	case scheduleOutcomeCreated:
		if r.DryRun {
			return fmt.Sprintf("%s%s  CREATED  %s", prefix, r.Name, r.Reason)
		}
		return fmt.Sprintf("%s  CREATED  task=%s  bead=%s  %s", r.Name, r.TaskID, r.TaskID, r.Reason)
	case scheduleOutcomeDispatched:
		if r.DryRun {
			return fmt.Sprintf("%s%s  DISPATCHED  %s", prefix, r.Name, r.Reason)
		}
		return fmt.Sprintf("%s  DISPATCHED  task=%s  bead=%s  %s", r.Name, r.TaskID, r.TaskID, r.Reason)
	case scheduleOutcomeSkippedActive:
		return fmt.Sprintf("%s%s  SKIPPED_ACTIVE  active=%s  %s", prefix, r.Name, r.ActiveTask, r.Reason)
	case scheduleOutcomeAutonomyDenied:
		if r.DryRun {
			return fmt.Sprintf("%s%s  AUTONOMY_DENIED  %s", prefix, r.Name, r.Reason)
		}
		return fmt.Sprintf("%s  AUTONOMY_DENIED  task=%s  bead=%s  %s", r.Name, r.TaskID, r.TaskID, r.Reason)
	case scheduleOutcomeNotDue:
		return fmt.Sprintf("%s%s  NOT_DUE  %s (pass --force to run now)", prefix, r.Name, r.Reason)
	case scheduleOutcomeError:
		if r.TaskID != "" {
			return fmt.Sprintf("%s%s  ERROR  task=%s  bead=%s  %s", prefix, r.Name, r.TaskID, r.TaskID, r.Error)
		}
		return fmt.Sprintf("%s%s  ERROR  %s", prefix, r.Name, r.Error)
	default:
		return fmt.Sprintf("%s%s  %s  %s", prefix, r.Name, strings.ToUpper(r.Outcome), r.Reason)
	}
}

// `quartermaster schedule`, documented in main.go's usage text.
func init() {
	registerCommand(registeredCommand{Name: "schedule", documented: true, Run: func(env commandEnv, args []string) error {
		return scheduleCmd(env.Cfg, liveScheduleEnv(env.Cfg, env.Herdr.on(env.Cfg.coordSocket())), args, env.Stdout)
	}})
}
