package main

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"
)

// clocksHeaderTag prefixes the compact, non-intrusive resource-clock metadata
// line attached after line 1 of worker notices and coordinator wakeup headers.
const clocksHeaderTag = "[quartermaster.clocks]"

// LeaseClock describes one autonomy lease's remaining TTL at a point in time.
type LeaseClock struct {
	Target           string    `json:"target"`
	Level            int       `json:"level"`
	Until            time.Time `json:"until"`
	Remaining        string    `json:"remaining"`
	RemainingSeconds int64     `json:"remaining_seconds"`
	Expired          bool      `json:"expired,omitempty"`
}

// DelegationWaitClock describes an active (non-terminal) delegation's wait or
// deadline countdown at a point in time.
type DelegationWaitClock struct {
	ID               string    `json:"id"`
	Task             string    `json:"bead,omitempty"` // compat: phase B (#434)
	State            string    `json:"state"`
	Deadline         time.Time `json:"deadline"`
	Source           string    `json:"source,omitempty"`
	Remaining        string    `json:"remaining"`
	RemainingSeconds int64     `json:"remaining_seconds"`
	Expired          bool      `json:"expired,omitempty"`
}

// VerifierClock describes the real per-run verifier timeout and round limit
// sourced from Config.Verifier.
type VerifierClock struct {
	Timeout        string `json:"timeout"`
	TimeoutSeconds int64  `json:"timeout_seconds"`
	MaxRounds      int    `json:"max_rounds"`
}

// BudgetBucketClock describes one rolling-hour autonomy budget counter.
type BudgetBucketClock struct {
	Used        int        `json:"used"`
	Limit       int        `json:"limit"`
	Remaining   *int       `json:"remaining,omitempty"`
	Unlimited   bool       `json:"unlimited,omitempty"`
	Unavailable bool       `json:"unavailable,omitempty"`
	NextResetAt *time.Time `json:"next_reset_at,omitempty"`
	NextResetIn string     `json:"next_reset_in,omitempty"`
}

// BudgetClock describes rolling-hour autonomy budget headroom derived from the
// journal ledger over budgetWindow.
type BudgetClock struct {
	WindowSeconds int64              `json:"window_seconds"`
	Unavailable   bool               `json:"unavailable,omitempty"`
	Dispatches    BudgetBucketClock  `json:"dispatches"`
	StepsLimit    int                `json:"steps_limit"`
	AppliesLimit  int                `json:"applies_limit"`
	Task          string             `json:"bead,omitempty"` // compat: phase B (#434)
	Steps         *BudgetBucketClock `json:"steps,omitempty"`
	Applies       *BudgetBucketClock `json:"applies,omitempty"`
}

// ClockSnapshot is a deterministic point-in-time snapshot of live resource and
// time clocks: autonomy lease TTLs, active delegation wait/deadlines, verifier
// run limits, and rolling-hour autonomy budget headroom.
type ClockSnapshot struct {
	Now         time.Time             `json:"now"`
	Leases      []LeaseClock          `json:"leases,omitempty"`
	Delegations []DelegationWaitClock `json:"delegations,omitempty"`
	Verifier    VerifierClock         `json:"verifier"`
	Budget      BudgetClock           `json:"budget"`
}

type clockInputs struct {
	Cfg         Config
	Autonomy    autonomyState
	AutonomyErr error
	Journal     []journalRecord
	JournalErr  error
	Delegations []Delegation
	WaitByID    map[string]delegationWaitState
	Task        *Task
}

// formatClockCountdown formats a remaining TTL or deadline duration, rounding
// down so a countdown never overstates remaining time.
func formatClockCountdown(d time.Duration) string {
	if d <= 0 {
		return "expired"
	}
	if d < time.Minute {
		return "<1m"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	if d < 24*time.Hour {
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	}
	days := int(d / (24 * time.Hour))
	h := int((d % (24 * time.Hour)) / time.Hour)
	if h == 0 {
		return fmt.Sprintf("%dd", days)
	}
	return fmt.Sprintf("%dd%dh", days, h)
}

// formatClockDuration formats a configured duration limit such as a verifier
// timeout (e.g. "15m", "1h", "1h30m", "45s").
func formatClockDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	if d < time.Hour {
		m := int(d / time.Minute)
		s := int((d % time.Minute) / time.Second)
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm%ds", m, s)
	}
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

func makeLeaseClock(key string, l autonomyLease, now time.Time) LeaseClock {
	target := key
	if target == "" {
		target = "global"
	}
	rem := l.Until.Sub(now)
	expired := !now.Before(l.Until)
	remSec := int64(0)
	if !expired {
		remSec = max(int64(0), int64(rem/time.Second))
	}
	return LeaseClock{
		Target:           target,
		Level:            l.Level,
		Until:            l.Until,
		Remaining:        formatClockCountdown(rem),
		RemainingSeconds: remSec,
		Expired:          expired,
	}
}

func buildLeaseClocks(s autonomyState, task *Task, now time.Time) []LeaseClock {
	if len(s.Leases) == 0 {
		return nil
	}
	if task != nil {
		// Match AutonomyConfig.level / levelMark: per-task leases only apply
		// when the task carries an own-level label; otherwise the global lease
		// applies.
		key := ""
		if _, own := ownLevel(*task); own {
			key = task.ID
		}
		l, ok := s.Leases[key]
		if !ok {
			return nil
		}
		return []LeaseClock{makeLeaseClock(key, l, now)}
	}
	out := make([]LeaseClock, 0, len(s.Leases))
	for _, key := range slices.Sorted(maps.Keys(s.Leases)) {
		out = append(out, makeLeaseClock(key, s.Leases[key], now))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Expired != out[j].Expired {
			return !out[i].Expired
		}
		if !out[i].Until.Equal(out[j].Until) {
			return out[i].Until.Before(out[j].Until)
		}
		return out[i].Target < out[j].Target
	})
	return out
}

func buildDelegationWaitClocks(ds []Delegation, waits map[string]delegationWaitState, task *Task, now time.Time) []DelegationWaitClock {
	var out []DelegationWaitClock
	for _, d := range ds {
		if d.Terminal {
			continue
		}
		if task != nil && task.ID != "" && d.Task != task.ID {
			continue
		}
		var w *delegationWaitState
		if st, ok := waits[d.ID]; ok {
			stCopy := st
			w = &stCopy
		}
		dl, src, ok := delegationEffectiveDeadline(d, w, now)
		if !ok {
			continue
		}
		rem := dl.Sub(now)
		expired := !now.Before(dl)
		remSec := int64(0)
		if !expired {
			remSec = max(int64(0), int64(rem/time.Second))
		}
		out = append(out, DelegationWaitClock{
			ID:               d.ID,
			Task:             d.Task,
			State:            d.State,
			Deadline:         dl,
			Source:           src,
			Remaining:        formatClockCountdown(rem),
			RemainingSeconds: remSec,
			Expired:          expired,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Expired != out[j].Expired {
			return !out[i].Expired
		}
		if !out[i].Deadline.Equal(out[j].Deadline) {
			return out[i].Deadline.Before(out[j].Deadline)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// formatClockResetIn formats time until a rolling-window budget slot frees up,
// always returning at least "<1m" so a boundary slot never reads "next in expired".
func formatClockResetIn(d time.Duration) string {
	if d <= 0 {
		return "<1m"
	}
	return formatClockCountdown(d)
}

func buildBudgetBucket(used, limit int, oldest time.Time, now time.Time) BudgetBucketClock {
	if limit <= 0 {
		return BudgetBucketClock{
			Used:      used,
			Limit:     0,
			Unlimited: true,
		}
	}
	rem := max(0, limit-used)
	out := BudgetBucketClock{
		Used:      used,
		Limit:     limit,
		Remaining: &rem,
	}
	if used > 0 && !oldest.IsZero() {
		resetAt := oldest.Add(budgetWindow)
		out.NextResetAt = &resetAt
		out.NextResetIn = formatClockResetIn(resetAt.Sub(now))
	}
	return out
}

func buildUnavailableBudgetBucket(limit int) BudgetBucketClock {
	return BudgetBucketClock{
		Limit:       limit,
		Unavailable: true,
	}
}

type budgetCounts struct {
	dispatches, steps, applies int
	oldestDispatch             time.Time
	oldestStep                 time.Time
	oldestApply                time.Time
}

func trackOldestTime(cur *time.Time, at time.Time) {
	if cur.IsZero() || at.Before(*cur) {
		*cur = at
	}
}

func countBudgetJournal(recs []journalRecord, taskID string, now time.Time) budgetCounts {
	var c budgetCounts
	windowStart := now.Add(-budgetWindow)
	for _, r := range recs {
		if r.At.Before(windowStart) || r.At.After(now) {
			continue
		}
		if r.Kind == journalCheck && r.Pass && r.Action == "dispatch" {
			c.dispatches++
			trackOldestTime(&c.oldestDispatch, r.At)
			continue
		}
		if taskID != "" && r.Kind == journalAuto && r.Task == taskID {
			c.steps++
			trackOldestTime(&c.oldestStep, r.At)
			if r.Class >= 6 {
				c.applies++
				trackOldestTime(&c.oldestApply, r.At)
			}
		}
	}
	return c
}

func buildBudgetClock(cfg BudgetConfig, recs []journalRecord, journalErr error, taskID string, now time.Time) BudgetClock {
	if journalErr != nil {
		// Fail closed: autonomy check/enforce refuse steps when journal.jsonl
		// cannot be read, so never advertise synthetic full headroom.
		bc := BudgetClock{
			WindowSeconds: int64(budgetWindow / time.Second),
			Unavailable:   true,
			Dispatches:    buildUnavailableBudgetBucket(cfg.Dispatches),
			StepsLimit:    cfg.Steps,
			AppliesLimit:  cfg.Applies,
		}
		if taskID != "" {
			bc.Task = taskID
			sBucket := buildUnavailableBudgetBucket(cfg.Steps)
			aBucket := buildUnavailableBudgetBucket(cfg.Applies)
			bc.Steps = &sBucket
			bc.Applies = &aBucket
		}
		return bc
	}
	c := countBudgetJournal(recs, taskID, now)
	bc := BudgetClock{
		WindowSeconds: int64(budgetWindow / time.Second),
		Dispatches:    buildBudgetBucket(c.dispatches, cfg.Dispatches, c.oldestDispatch, now),
		StepsLimit:    cfg.Steps,
		AppliesLimit:  cfg.Applies,
	}
	if taskID != "" {
		bc.Task = taskID
		sBucket := buildBudgetBucket(c.steps, cfg.Steps, c.oldestStep, now)
		aBucket := buildBudgetBucket(c.applies, cfg.Applies, c.oldestApply, now)
		bc.Steps = &sBucket
		bc.Applies = &aBucket
	}
	return bc
}

// buildClockSnapshot builds a deterministic ClockSnapshot from explicit inputs
// and an injected timestamp now.
func buildClockSnapshot(in clockInputs, now time.Time) ClockSnapshot {
	taskID := ""
	if in.Task != nil {
		taskID = in.Task.ID
	}
	var leases []LeaseClock
	if in.AutonomyErr == nil {
		leases = buildLeaseClocks(in.Autonomy, in.Task, now)
	}
	vLimit := verifierTimeLimit(in.Cfg)
	return ClockSnapshot{
		Now:         now,
		Leases:      leases,
		Delegations: buildDelegationWaitClocks(in.Delegations, in.WaitByID, in.Task, now),
		Verifier: VerifierClock{
			Timeout:        formatClockDuration(vLimit),
			TimeoutSeconds: int64(vLimit / time.Second),
			MaxRounds:      verifierMaxRounds(in.Cfg),
		},
		Budget: buildBudgetClock(in.Cfg.Autonomy.Budget, in.Journal, in.JournalErr, taskID, now),
	}
}

// loadClockSnapshot loads live autonomy state, rolling-hour journal records,
// and active delegation waits from disk and returns a ClockSnapshot at now.
func loadClockSnapshot(cfg Config, task *Task, now time.Time) ClockSnapshot {
	s, sErr := loadAutonomy()
	recs, jErr := readJournal(now.Add(-budgetWindow))
	ds, _ := ActiveDelegations()
	waits := loadDelegationWaits(ds, now)
	return buildClockSnapshot(clockInputs{
		Cfg:         cfg,
		Autonomy:    s,
		AutonomyErr: sErr,
		Journal:     recs,
		JournalErr:  jErr,
		Delegations: ds,
		WaitByID:    waits,
		Task:        task,
	}, now)
}

// compactClockSnapshot trims leases and delegations to a bounded preview for
// compact context JSON so compact payloads stay small before truncation kicks in.
func compactClockSnapshot(snap ClockSnapshot) ClockSnapshot {
	const maxCompactItems = 2
	out := snap
	if len(out.Leases) > maxCompactItems {
		out.Leases = slices.Clone(out.Leases[:maxCompactItems])
	}
	if len(out.Delegations) > maxCompactItems {
		out.Delegations = slices.Clone(out.Delegations[:maxCompactItems])
	}
	return out
}

func formatBudgetBucketText(name string, b BudgetBucketClock, suffix string) string {
	if b.Unavailable {
		return name + " unavailable"
	}
	if b.Unlimited {
		return name + " unlimited"
	}
	rem := 0
	if b.Remaining != nil {
		rem = *b.Remaining
	}
	out := fmt.Sprintf("%s %d/%d left%s", name, rem, b.Limit, suffix)
	if b.NextResetIn != "" {
		out += fmt.Sprintf(" (next in %s)", b.NextResetIn)
	}
	return out
}

func formatPerTaskLimitText(name string, limit int) string {
	if limit <= 0 {
		return name + " unlimited"
	}
	return fmt.Sprintf("%s %d/hr per task", name, limit)
}

func formatLeaseClockShort(l LeaseClock, includeTarget bool) string {
	prefix := fmt.Sprintf("L%d", l.Level)
	if includeTarget && l.Target != "" {
		prefix += " " + l.Target
	}
	if l.Expired {
		return prefix + " expired"
	}
	return fmt.Sprintf("%s expires in %s", prefix, l.Remaining)
}

func formatDelegationWaitText(d DelegationWaitClock, includeTask, includeState bool) string {
	var meta []string
	if includeTask && d.Task != "" {
		meta = append(meta, d.Task)
	}
	if includeState && d.State != "" {
		meta = append(meta, d.State)
	}
	label := d.ID
	if len(meta) > 0 {
		label += " (" + strings.Join(meta, ", ") + ")"
	}
	kind := "deadline"
	if d.Source == "wait" {
		kind = "wait"
	}
	if d.Expired {
		return fmt.Sprintf("%s %s expired", label, kind)
	}
	return fmt.Sprintf("%s %s %s", label, kind, d.Remaining)
}

// renderContextClocksText renders the resource clocks lines for the Autonomy
// section of `quartermaster context` (full or compact).
func renderContextClocksText(snap ClockSnapshot, compact bool) string {
	if compact {
		parts := make([]string, 0, 4)
		if len(snap.Leases) > 0 {
			l := snap.Leases[0]
			part := "lease " + formatLeaseClockShort(l, true)
			if len(snap.Leases) > 1 {
				part += fmt.Sprintf(" (+%d)", len(snap.Leases)-1)
			}
			parts = append(parts, part)
		}
		if len(snap.Delegations) > 0 {
			d := snap.Delegations[0]
			part := "delegation " + formatDelegationWaitText(d, false, false)
			if len(snap.Delegations) > 1 {
				part += fmt.Sprintf(" (+%d)", len(snap.Delegations)-1)
			}
			parts = append(parts, part)
		}
		parts = append(parts, formatBudgetBucketText("dispatches", snap.Budget.Dispatches, "/hr"))
		parts = append(parts, fmt.Sprintf("verifier %s/run", snap.Verifier.Timeout))
		return "clocks: " + strings.Join(parts, " · ") + "\n"
	}
	var s strings.Builder
	fmt.Fprintf(&s, "budget (rolling 1h): %s · %s · %s\n",
		formatBudgetBucketText("dispatches", snap.Budget.Dispatches, ""),
		formatPerTaskLimitText("steps", snap.Budget.StepsLimit),
		formatPerTaskLimitText("applies", snap.Budget.AppliesLimit),
	)
	fmt.Fprintf(&s, "verifier: %s/run (max %d rounds)\n", snap.Verifier.Timeout, snap.Verifier.MaxRounds)
	if len(snap.Delegations) > 0 {
		parts := make([]string, 0, len(snap.Delegations))
		for _, d := range snap.Delegations {
			parts = append(parts, formatDelegationWaitText(d, true, true))
		}
		fmt.Fprintf(&s, "delegation waits: %s\n", strings.Join(parts, " · "))
	}
	return s.String()
}

// formatThreadClocksLine renders a concise per-thread clock summary when the
// task has an active lease TTL, active delegation wait/deadline, or rolling-hour
// budget usage; returns "" otherwise so quiet threads stay uncluttered.
func formatThreadClocksLine(cfg Config, s autonomyState, sErr error, recs []journalRecord, jErr error, ds []Delegation, waits map[string]delegationWaitState, b Task, now time.Time) string {
	bCopy := b
	snap := buildClockSnapshot(clockInputs{
		Cfg:         cfg,
		Autonomy:    s,
		AutonomyErr: sErr,
		Journal:     recs,
		JournalErr:  jErr,
		Delegations: ds,
		WaitByID:    waits,
		Task:        &bCopy,
	}, now)
	var parts []string
	for _, l := range snap.Leases {
		parts = append(parts, "lease "+formatLeaseClockShort(l, l.Target == "global"))
	}
	for _, d := range snap.Delegations {
		parts = append(parts, "delegation "+formatDelegationWaitText(d, false, false))
	}
	var budgetParts []string
	if snap.Budget.Steps != nil && snap.Budget.Steps.Used > 0 {
		budgetParts = append(budgetParts, formatBudgetBucketText("steps", *snap.Budget.Steps, "/hr"))
	}
	if snap.Budget.Applies != nil && snap.Budget.Applies.Used > 0 {
		budgetParts = append(budgetParts, formatBudgetBucketText("applies", *snap.Budget.Applies, "/hr"))
	}
	if len(budgetParts) > 0 {
		parts = append(parts, "budget "+strings.Join(budgetParts, ", "))
	}
	return strings.Join(parts, " · ")
}

func formatLeaseClockWithUntil(l LeaseClock, includeTarget bool, now time.Time) string {
	base := formatLeaseClockShort(l, includeTarget)
	if l.Expired || l.Until.IsZero() {
		return base
	}
	return fmt.Sprintf("%s (until %s)", base, messageClock(l.Until, now))
}

func formatDelegationWaitWithUntil(d DelegationWaitClock, includeTask, includeState bool, now time.Time) string {
	base := formatDelegationWaitText(d, includeTask, includeState)
	if d.Expired || d.Deadline.IsZero() {
		return base
	}
	return fmt.Sprintf("%s (until %s)", base, messageClock(d.Deadline, now))
}

// formatWorkerClocksHeader builds a compact single-line metadata header for a
// worker notice. Active lease and delegation countdowns include their absolute
// UTC deadline so delayed outbox delivery never overstates remaining time. When
// includeConfigured is false, only active task-specific clocks (lease TTL or
// delegation deadline) are emitted; returns "" when none are active.
func formatWorkerClocksHeader(snap ClockSnapshot, includeConfigured bool) string {
	var parts []string
	for _, l := range snap.Leases {
		parts = append(parts, "lease "+formatLeaseClockWithUntil(l, l.Target == "global", snap.Now))
	}
	for _, d := range snap.Delegations {
		parts = append(parts, "delegation "+formatDelegationWaitWithUntil(d, false, false, snap.Now))
	}
	if includeConfigured {
		var budgetParts []string
		if snap.Budget.Steps != nil {
			budgetParts = append(budgetParts, formatBudgetBucketText("steps", *snap.Budget.Steps, "/hr"))
		}
		if snap.Budget.Applies != nil {
			budgetParts = append(budgetParts, formatBudgetBucketText("applies", *snap.Budget.Applies, "/hr"))
		}
		if len(budgetParts) > 0 {
			parts = append(parts, "budget "+strings.Join(budgetParts, ", "))
		}
		if snap.Verifier.TimeoutSeconds > 0 {
			parts = append(parts, fmt.Sprintf("verifier %s/run", snap.Verifier.Timeout))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return clocksHeaderTag + " " + strings.Join(parts, " · ")
}

// formatCoordinatorClocksHeader builds a compact single-line metadata header
// for coordinator wakeups covering active leases, active delegation waits,
// rolling-hour dispatch budget headroom, and verifier run limits.
func formatCoordinatorClocksHeader(snap ClockSnapshot) string {
	const maxItems = 3
	var parts []string
	if len(snap.Leases) > 0 {
		shown := min(len(snap.Leases), maxItems)
		leaseParts := make([]string, 0, shown)
		for _, l := range snap.Leases[:shown] {
			leaseParts = append(leaseParts, formatLeaseClockShort(l, true))
		}
		text := "lease " + strings.Join(leaseParts, ", ")
		if len(snap.Leases) > shown {
			text += fmt.Sprintf(" (+%d more)", len(snap.Leases)-shown)
		}
		parts = append(parts, text)
	}
	if len(snap.Delegations) > 0 {
		shown := min(len(snap.Delegations), maxItems)
		dlgParts := make([]string, 0, shown)
		for _, d := range snap.Delegations[:shown] {
			dlgParts = append(dlgParts, formatDelegationWaitText(d, true, false))
		}
		text := "delegation " + strings.Join(dlgParts, ", ")
		if len(snap.Delegations) > shown {
			text += fmt.Sprintf(" (+%d more)", len(snap.Delegations)-shown)
		}
		parts = append(parts, text)
	}
	parts = append(parts, formatBudgetBucketText("dispatches", snap.Budget.Dispatches, "/hr"))
	if snap.Verifier.TimeoutSeconds > 0 {
		parts = append(parts, fmt.Sprintf("verifier %s/run", snap.Verifier.Timeout))
	}
	if len(parts) == 0 {
		return ""
	}
	return clocksHeaderTag + " " + strings.Join(parts, " · ")
}

// attachClocksHeader inserts clocksLine immediately after line 1 of msg so
// every existing machine-parsed line-1 prefix ([quartermaster.inbox],
// [quartermaster.delegation], [quartermaster autonomy: ...], etc.) stays
// verbatim. Returns msg unchanged when clocksLine is empty or already present.
func attachClocksHeader(msg, clocksLine string) string {
	if clocksLine == "" || strings.Contains(msg, clocksHeaderTag) {
		return msg
	}
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		return msg[:i+1] + clocksLine + "\n" + msg[i+1:]
	}
	return msg + "\n" + clocksLine
}
