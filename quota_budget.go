package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The quota budget: how fast each provider's subscription is being spent
// against the window it resets on, so work can be paced across the window
// instead of running every provider dry on the same morning.
//
// The pace is the average burn since the window opened, read off a single
// reading: a window of length L that resets at R opened at R-L, and a reading
// at A that has used U percent burned U/(A-(R-L)) percent an hour. At that
// rate the window runs dry at (R-L) + (A-(R-L))*100/U, which is before R
// exactly when U is ahead of the elapsed fraction of the window. A reading
// says nothing until quotaPaceMinElapsed of its window has gone by, so a busy
// first hour of a week doesn't read as a week that runs out on Monday.
//
// Only a fresh reading has a pace. A missing or stale one is unread: it has
// no headroom, no pace and no projection, and nothing counts it as budget.

// quotaPaceMinElapsed is how far into its window a reading must be before
// its average burn projects anything.
const quotaPaceMinElapsed = 0.10

// quotaAlertMinWindow is the shortest window a desktop alert fires for:
// a five-hour window that runs dry comes back the same afternoon, and the
// board and context already say so.
const quotaAlertMinWindow = 24 * time.Hour

// quotaSnapshotWindow is one live window of a fresh reading, with its pace.
type quotaSnapshotWindow struct {
	Kind          string    `json:"kind,omitempty"`
	UsedPct       float64   `json:"used_pct"`
	ResetsAt      time.Time `json:"resets_at"`
	WindowSeconds int64     `json:"window_seconds,omitempty"`
	// ElapsedPct is how much of the window had gone by at the reading;
	// BurnPctPerHour the average burn since it opened. Both are absent when
	// the window's length is unknown or it is too early to say.
	ElapsedPct     *float64 `json:"elapsed_pct,omitempty"`
	BurnPctPerHour *float64 `json:"burn_pct_per_hour,omitempty"`
	// ExhaustsAt is when the window runs dry at that burn, set only when
	// that is before it resets.
	ExhaustsAt *time.Time `json:"exhausts_at,omitempty"`
}

// quotaPace is a window's pace as of a reading.
type quotaPace struct {
	Known       bool // length known and far enough in to project
	ElapsedFrac float64
	BurnPerHour float64
	ExhaustsAt  time.Time // zero unless it runs dry before the reset
}

func windowPace(w quotaWindow, at time.Time) quotaPace {
	var p quotaPace
	if w.Used >= 100 {
		// Already spent, whatever the pace.
		p.ExhaustsAt = at
	}
	if w.Length <= 0 {
		return p
	}
	start := w.ResetsAt.Add(-w.Length)
	elapsed := at.Sub(start)
	if elapsed <= 0 || elapsed > w.Length {
		return p
	}
	p.ElapsedFrac = float64(elapsed) / float64(w.Length)
	if p.ElapsedFrac < quotaPaceMinElapsed {
		return p
	}
	p.Known = true
	p.BurnPerHour = w.Used / elapsed.Hours()
	if w.Used <= 0 || w.Used >= 100 {
		return p
	}
	dry := start.Add(time.Duration(float64(elapsed) * 100 / w.Used))
	if dry.Before(w.ResetsAt) {
		p.ExhaustsAt = dry
	}
	return p
}

func roundTo(v float64, places int) float64 {
	f := math.Pow(10, float64(places))
	return math.Round(v*f) / f
}

// setBudget fills a fresh provider's windows and its projected exhaustion:
// the earliest of its live windows that runs dry before it resets.
func (p *quotaSnapshotProvider) setBudget(r *quotaReading, now time.Time) {
	for _, w := range r.Windows {
		if !w.ResetsAt.After(now) {
			continue
		}
		sw := quotaSnapshotWindow{Kind: w.Kind, UsedPct: roundTo(w.Used, 2), ResetsAt: w.ResetsAt.UTC(), WindowSeconds: int64(w.Length / time.Second)}
		pace := windowPace(w, r.At)
		if pace.Known {
			e, b := roundTo(pace.ElapsedFrac*100, 1), roundTo(pace.BurnPerHour, 3)
			sw.ElapsedPct, sw.BurnPctPerHour = &e, &b
		}
		if !pace.ExhaustsAt.IsZero() {
			x := pace.ExhaustsAt.UTC().Truncate(time.Second)
			sw.ExhaustsAt = &x
			if p.ExhaustsAt == nil || x.Before(*p.ExhaustsAt) {
				until := w.ResetsAt.UTC()
				p.ExhaustsAt, p.ExhaustsWindow, p.ExhaustedUntil = &x, quotaWindowLabel(w.Kind), &until
			}
		}
		p.Windows = append(p.Windows, sw)
	}
}

// quotaWindowLabel is a window kind in plain words.
func quotaWindowLabel(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch {
	case k == "five_hour" || k == "5h" || k == "5_hour":
		return "five-hour"
	case k == "daily" || k == "one_day" || k == "24h":
		return "daily"
	case k == "weekly" || k == "7d" || k == "seven_day":
		return "weekly"
	case strings.HasPrefix(k, "seven_day_"):
		return "weekly " + strings.TrimPrefix(k, "seven_day_")
	case k == "":
		return "quota"
	}
	return strings.ReplaceAll(k, "_", " ")
}

// quotaBudgetStatus is a provider's place in its budget.
const (
	quotaBudgetUnread    = "unread"     // missing, stale or invalid: no headroom
	quotaBudgetOnPace    = "on_pace"    // no window runs dry before it resets
	quotaBudgetEarly     = "too_early"  // no window far enough in to say
	quotaBudgetRunsDry   = "runs_dry"   // a window runs dry before it resets
	quotaBudgetExhausted = "exhausted"  // a window is spent until it resets
	quotaBudgetUnknown   = "no_pace"    // fresh, but no window has a known length
	quotaUnreadNoReading = "no_reading" // why a provider is unread
	quotaUnreadStale     = "stale"
	quotaUnreadInvalid   = "invalid"
)

// quotaBudget is one provider's budget, as human surfaces and --json report
// it: the numbers, and the same thing in plain words.
type quotaBudget struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// UnreadReason is why an unread provider is unread: no_reading, stale
	// or invalid. Unread counts as no headroom.
	UnreadReason   string     `json:"unread_reason,omitempty"`
	ReadingAt      *time.Time `json:"reading_at,omitempty"`
	HeadroomPct    *float64   `json:"headroom_pct,omitempty"`
	Window         string     `json:"window,omitempty"`
	UsedPct        *float64   `json:"used_pct,omitempty"`
	ElapsedPct     *float64   `json:"elapsed_pct,omitempty"`
	BurnPctPerHour *float64   `json:"burn_pct_per_hour,omitempty"`
	ResetsAt       *time.Time `json:"resets_at,omitempty"`
	ExhaustsAt     *time.Time `json:"exhausts_at,omitempty"`
	// DrySeconds is how long it stays dry: from ExhaustsAt to ResetsAt.
	DrySeconds int64  `json:"dry_seconds,omitempty"`
	Summary    string `json:"summary"`
	// detail is Summary without the leading name, for aligned columns.
	detail string
}

// counted reports whether the budget has headroom anything may count on.
func (b quotaBudget) counted() bool { return b.Status != quotaBudgetUnread && b.HeadroomPct != nil }

// warns reports whether the budget is something to act on: a window that
// runs dry before it resets, or one already spent.
func (b quotaBudget) warns() bool {
	return b.Status == quotaBudgetRunsDry || b.Status == quotaBudgetExhausted
}

// buildQuotaBudget reads one provider's snapshot entry (nil when it has no
// reading) into its budget, as of now. A reading counts only while it is
// fresh as of now as well as when quartermaster wrote it.
func buildQuotaBudget(name string, p *quotaSnapshotProvider, maxAge time.Duration, now time.Time, loc *time.Location) quotaBudget {
	b := buildQuotaBudgetDetail(name, p, maxAge, now, loc)
	b.Summary = name + ": " + b.detail
	return b
}

func buildQuotaBudgetDetail(name string, p *quotaSnapshotProvider, maxAge time.Duration, now time.Time, loc *time.Location) quotaBudget {
	b := quotaBudget{Name: name}
	unread := func(reason string) quotaBudget {
		b.Status, b.UnreadReason, b.HeadroomPct = quotaBudgetUnread, reason, nil
		switch reason {
		case quotaUnreadNoReading:
			b.detail = "unread (no reading); not counted as headroom"
		case quotaUnreadInvalid:
			b.detail = "unread (invalid reading); not counted as headroom"
		default:
			b.detail = fmt.Sprintf("unread (stale: last reading %s); not counted as headroom", formatRouterAge(now.Sub(*b.ReadingAt)))
		}
		return b
	}
	if p == nil {
		return unread(quotaUnreadNoReading)
	}
	if p.At.IsZero() {
		return unread(quotaUnreadInvalid)
	}
	at := p.At
	b.ReadingAt = &at
	age := now.Sub(p.At)
	if !p.Fresh || p.HeadroomPct == nil || age > maxAge || age < -5*time.Minute {
		return unread(quotaUnreadStale)
	}
	left := *p.HeadroomPct
	b.HeadroomPct = &left
	have := fmt.Sprintf("%s left, read %s", fmtPct(left), formatRouterAge(age))

	// The window that binds: the one that runs dry first, else the tightest.
	var bind *quotaSnapshotWindow
	for i := range p.Windows {
		w := &p.Windows[i]
		if !w.ResetsAt.After(now) {
			continue
		}
		switch {
		case bind == nil:
			bind = w
		case w.ExhaustsAt != nil && (bind.ExhaustsAt == nil || w.ExhaustsAt.Before(*bind.ExhaustsAt)):
			bind = w
		case w.ExhaustsAt == nil && bind.ExhaustsAt == nil && w.UsedPct > bind.UsedPct:
			bind = w
		}
	}
	if bind == nil {
		// Every window has reset since the reading, or the reading predates
		// windows (an older quota.json): headroom without a pace.
		b.Status = quotaBudgetUnknown
		b.detail = have + "; no live window to pace"
		return b
	}
	used := bind.UsedPct
	resets := bind.ResetsAt
	b.Window, b.UsedPct, b.ResetsAt = quotaWindowLabel(bind.Kind), &used, &resets
	b.ElapsedPct, b.BurnPctPerHour = bind.ElapsedPct, bind.BurnPctPerHour
	label := b.Window + " window"
	switch {
	case bind.ExhaustsAt != nil && used >= 100:
		x := *bind.ExhaustsAt
		b.Status, b.ExhaustsAt = quotaBudgetExhausted, &x
		b.DrySeconds = int64(resets.Sub(now) / time.Second)
		b.detail = fmt.Sprintf("out until %s, when its %s resets (read %s)", formatQuotaWhen(resets, now, loc), label, formatRouterAge(age))
	case bind.ExhaustsAt != nil:
		x := *bind.ExhaustsAt
		b.Status, b.ExhaustsAt = quotaBudgetRunsDry, &x
		b.DrySeconds = int64(resets.Sub(x) / time.Second)
		verb := "runs out"
		if !x.After(now) {
			verb = "ran out"
		}
		b.detail = fmt.Sprintf("%s; at this pace it %s %s, %s before its %s resets %s",
			have, verb, formatQuotaWhen(x, now, loc), formatClockCountdown(resets.Sub(x)), label, formatQuotaWhen(resets, now, loc))
	case bind.BurnPctPerHour != nil:
		b.Status = quotaBudgetOnPace
		b.detail = fmt.Sprintf("%s; on pace for its %s (resets %s)", have, label, formatQuotaWhen(resets, now, loc))
	case bind.WindowSeconds > 0:
		b.Status = quotaBudgetEarly
		b.detail = fmt.Sprintf("%s; too early in its %s to pace (resets %s)", have, label, formatQuotaWhen(resets, now, loc))
	default:
		b.Status = quotaBudgetUnknown
		b.detail = fmt.Sprintf("%s; its %s has no known length to pace (resets %s)", have, label, formatQuotaWhen(resets, now, loc))
	}
	return b
}

// warning is the budget as a one-line warning for the board and context,
// or "" when there is nothing to act on.
func (b quotaBudget) warning(now time.Time, loc *time.Location) string {
	switch {
	case b.Status == quotaBudgetRunsDry && b.ExhaustsAt != nil && b.ResetsAt != nil:
		verb := "runs out"
		if !b.ExhaustsAt.After(now) {
			verb = "ran out"
		}
		return fmt.Sprintf("%s quota %s %s at this pace (%s window resets %s)", b.Name, verb, formatQuotaWhen(*b.ExhaustsAt, now, loc), b.Window, formatQuotaWhen(*b.ResetsAt, now, loc))
	case b.Status == quotaBudgetExhausted && b.ResetsAt != nil:
		return fmt.Sprintf("%s quota is out until %s (%s window)", b.Name, formatQuotaWhen(*b.ResetsAt, now, loc), b.Window)
	}
	return ""
}

func fmtPct(v float64) string {
	if v == math.Trunc(v) {
		return fmt.Sprintf("%.0f%%", v)
	}
	return fmt.Sprintf("%.1f%%", v)
}

// formatQuotaWhen says when, in plain words: "today 15:04", "tomorrow
// 09:00", "Thursday 13:00" within the week, else "Jan 2 15:04".
func formatQuotaWhen(t, now time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	lt, ln := t.In(loc), now.In(loc)
	day := func(x time.Time) time.Time { return time.Date(x.Year(), x.Month(), x.Day(), 0, 0, 0, 0, loc) }
	days := int(math.Round(day(lt).Sub(day(ln)).Hours() / 24))
	switch {
	case days == 0:
		return "today " + lt.Format("15:04")
	case days == 1:
		return "tomorrow " + lt.Format("15:04")
	case days > 1 && days < 7:
		return lt.Format("Monday 15:04")
	}
	return lt.Format("Jan 2 15:04")
}

// quotaBudgets is every snapshot provider's budget, the standard three
// first.
func quotaBudgets(snap *quotaSnapshot, maxAge time.Duration, now time.Time, loc *time.Location) []quotaBudget {
	if snap == nil {
		snap = &quotaSnapshot{}
	}
	return []quotaBudget{
		buildQuotaBudget("antigravity", snap.Antigravity, maxAge, now, loc),
		buildQuotaBudget("claude", snap.Claude, maxAge, now, loc),
		buildQuotaBudget("openai", snap.OpenAI, maxAge, now, loc),
	}
}

// quotaBudgetWarnings are the warnings a set of budgets raises.
func quotaBudgetWarnings(bs []quotaBudget, now time.Time, loc *time.Location) []string {
	var out []string
	for _, b := range bs {
		if w := b.warning(now, loc); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// journalQuotaBudget records a budget alert: a provider projected to run out
// before its window resets.
const journalQuotaBudget = "quota_budget"

func quotaAlertsPath() string { return filepath.Join(stateDir(), "pi", "quota-alerts.json") }

// quotaAlertState is the alerts already raised, by provider, window and
// reset, so each fires once; an entry goes once its window has reset.
type quotaAlertState struct {
	Fired map[string]time.Time `json:"fired"`
}

// alertQuotaBudget raises the early warning the board and context also
// carry, once per provider window: a desktop notification (when [desktop]
// quota allows) and a journal record, the first time the snapshot projects
// a window of at least quotaAlertMinWindow to run dry before it resets and
// the moment is still ahead. Shorter windows come back within the day, and
// a projection already past is no longer a warning.
func alertQuotaBudget(cfg DesktopConfig, snap *quotaSnapshot, now time.Time, send func(title, body string) desktopResult) ([]string, error) {
	if snap == nil {
		return nil, nil
	}
	var st quotaAlertState
	if b, err := os.ReadFile(quotaAlertsPath()); err == nil {
		_ = json.Unmarshal(b, &st)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if st.Fired == nil {
		st.Fired = map[string]time.Time{}
	}
	changed := false
	for k, resets := range st.Fired {
		if !resets.After(now) {
			delete(st.Fired, k)
			changed = true
		}
	}
	var fired []string
	for _, pe := range []struct {
		name string
		p    *quotaSnapshotProvider
	}{{"antigravity", snap.Antigravity}, {"claude", snap.Claude}, {"openai", snap.OpenAI}} {
		b := buildQuotaBudget(pe.name, pe.p, quotaMaxAge, now, time.Local)
		if b.Status != quotaBudgetRunsDry || b.ExhaustsAt == nil || b.ResetsAt == nil || !b.ExhaustsAt.After(now) {
			continue
		}
		if w := quotaBindingWindow(pe.p, *b.ResetsAt); w == nil || time.Duration(w.WindowSeconds)*time.Second < quotaAlertMinWindow {
			continue
		}
		key := fmt.Sprintf("%s|%s|%d", pe.name, b.Window, b.ResetsAt.Unix())
		if _, ok := st.Fired[key]; ok {
			continue
		}
		st.Fired[key], changed = *b.ResetsAt, true
		msg := b.warning(now, time.Local)
		fired = append(fired, msg)
		_ = appendJournal(journalRecord{At: now, Kind: journalQuotaBudget, Class: -1, Text: b.Summary})
		if cfg.notifyQuota() && send != nil {
			send("Quartermaster: "+pe.name+" quota runs out early", msg)
		}
	}
	if changed {
		b, err := json.MarshalIndent(st, "", "  ")
		if err != nil {
			return fired, err
		}
		if err := writeAtomic(quotaAlertsPath(), b); err != nil {
			return fired, err
		}
	}
	return fired, nil
}

// quotaBindingWindow is the live window of p that resets at resets.
func quotaBindingWindow(p *quotaSnapshotProvider, resets time.Time) *quotaSnapshotWindow {
	if p == nil {
		return nil
	}
	for i := range p.Windows {
		if p.Windows[i].ResetsAt.Equal(resets) {
			return &p.Windows[i]
		}
	}
	return nil
}
