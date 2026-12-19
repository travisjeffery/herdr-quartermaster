package main

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// clocksHeaderTag prefixes the compact, non-intrusive resource-clock metadata
// line attached after line 1 of worker notices and coordinator wakeup headers.
const clocksHeaderTag = "[quartermaster.clocks]"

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

// ClockSnapshot is a deterministic point-in-time snapshot of live resource and
// time clocks: active delegation wait/deadlines and verifier run limits.
type ClockSnapshot struct {
	Now         time.Time             `json:"now"`
	Delegations []DelegationWaitClock `json:"delegations,omitempty"`
	Verifier    VerifierClock         `json:"verifier"`
}

type clockInputs struct {
	Cfg         Config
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

// buildClockSnapshot builds a deterministic ClockSnapshot from explicit inputs
// and an injected timestamp now.
func buildClockSnapshot(in clockInputs, now time.Time) ClockSnapshot {
	vLimit := verifierTimeLimit(in.Cfg)
	return ClockSnapshot{
		Now:         now,
		Delegations: buildDelegationWaitClocks(in.Delegations, in.WaitByID, in.Task, now),
		Verifier: VerifierClock{
			Timeout:        formatClockDuration(vLimit),
			TimeoutSeconds: int64(vLimit / time.Second),
			MaxRounds:      verifierMaxRounds(in.Cfg),
		},
	}
}

// loadClockSnapshot loads active delegation waits from disk and returns a ClockSnapshot at now.
func loadClockSnapshot(cfg Config, task *Task, now time.Time) ClockSnapshot {
	ds, _ := ActiveDelegations()
	waits := loadDelegationWaits(ds, now)
	return buildClockSnapshot(clockInputs{
		Cfg:         cfg,
		Delegations: ds,
		WaitByID:    waits,
		Task:        task,
	}, now)
}

// compactClockSnapshot trims delegations to a bounded preview for
// compact context JSON so compact payloads stay small before truncation kicks in.
func compactClockSnapshot(snap ClockSnapshot) ClockSnapshot {
	const maxCompactItems = 2
	out := snap
	if len(out.Delegations) > maxCompactItems {
		out.Delegations = slices.Clone(out.Delegations[:maxCompactItems])
	}
	return out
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

// renderContextClocksText renders the resource clocks lines
// section of `quartermaster context` (full or compact).
func renderContextClocksText(snap ClockSnapshot, compact bool) string {
	if compact {
		parts := make([]string, 0, 4)
		if len(snap.Delegations) > 0 {
			d := snap.Delegations[0]
			part := "delegation " + formatDelegationWaitText(d, false, false)
			if len(snap.Delegations) > 1 {
				part += fmt.Sprintf(" (+%d)", len(snap.Delegations)-1)
			}
			parts = append(parts, part)
		}
		parts = append(parts, fmt.Sprintf("verifier %s/run", snap.Verifier.Timeout))
		return "clocks: " + strings.Join(parts, " · ") + "\n"
	}
	var s strings.Builder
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

// formatThreadClocksLine renders a per-thread delegation clock summary;
// returns "" otherwise so quiet threads stay uncluttered.
func formatThreadClocksLine(cfg Config, ds []Delegation, waits map[string]delegationWaitState, b Task, now time.Time) string {
	bCopy := b
	snap := buildClockSnapshot(clockInputs{
		Cfg:         cfg,
		Delegations: ds,
		WaitByID:    waits,
		Task:        &bCopy,
	}, now)
	var parts []string
	for _, d := range snap.Delegations {
		parts = append(parts, "delegation "+formatDelegationWaitText(d, false, false))
	}
	return strings.Join(parts, " · ")
}

func formatDelegationWaitWithUntil(d DelegationWaitClock, includeTask, includeState bool, now time.Time) string {
	base := formatDelegationWaitText(d, includeTask, includeState)
	if d.Expired || d.Deadline.IsZero() {
		return base
	}
	return fmt.Sprintf("%s (until %s)", base, messageClock(d.Deadline, now))
}

// formatWorkerClocksHeader builds a compact single-line metadata header for a
// worker notice. Active delegation countdowns include their absolute
// UTC deadline so delayed outbox delivery never overstates remaining time. When
// includeConfigured is false, only an active delegation deadline is emitted; returns "" when none are active.
func formatWorkerClocksHeader(snap ClockSnapshot, includeConfigured bool) string {
	var parts []string
	for _, d := range snap.Delegations {
		parts = append(parts, "delegation "+formatDelegationWaitWithUntil(d, false, false, snap.Now))
	}
	if includeConfigured {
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
// for coordinator wakeups covering active delegation waits and verifier limits.
func formatCoordinatorClocksHeader(snap ClockSnapshot) string {
	const maxItems = 3
	var parts []string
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
// [quartermaster.delegation], etc.) stays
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
