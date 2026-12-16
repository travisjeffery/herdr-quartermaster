package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Harness activity feed: one short, secret-free record per harness hook
// event (`quartermaster activity emit`). Records are telemetry, never
// authority; they are pruned after a retention window.

// Activity harnesses.
const (
	ActivityHarnessClaude = "claude"
	ActivityHarnessCodex  = "codex"
	ActivityHarnessPi     = "pi"
	ActivityHarnessOther  = "other"
)

// Activity kinds.
const (
	ActivitySessionStart  = "session_start"
	ActivityPrompt        = "prompt"
	ActivityToolStart     = "tool_start"
	ActivityToolEnd       = "tool_end"
	ActivityWaitingOnUser = "waiting_on_user"
	ActivityStop          = "stop"
	ActivityNotification  = "notification"
	ActivitySessionEnd    = "session_end"
)

// Bounds shared by every backend (the migration's CHECKs match them).
const (
	ActivityMaxSummaryRunes = 300
	ActivityMaxIDRunes      = 128
	ActivityMaxToolRunes    = 128
	ActivityMaxCwdRunes     = 1024
)

var (
	ActivityHarnesses = []string{ActivityHarnessClaude, ActivityHarnessCodex, ActivityHarnessPi, ActivityHarnessOther}
	ActivityKinds     = []string{
		ActivitySessionStart, ActivityPrompt, ActivityToolStart, ActivityToolEnd,
		ActivityWaitingOnUser, ActivityStop, ActivityNotification, ActivitySessionEnd,
	}
)

// ActivityEvent is one recorded hook event.
type ActivityEvent struct {
	ID        int64     `json:"id,omitempty"`
	At        time.Time `json:"at"`
	Task      string    `json:"task,omitempty"`
	Pane      string    `json:"pane,omitempty"`
	SessionID string    `json:"session_id"`
	Harness   string    `json:"harness"`
	Kind      string    `json:"kind"`
	Tool      string    `json:"tool,omitempty"`
	Summary   string    `json:"summary,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
}

// ActivityFilter selects events for List. A positive Limit keeps the newest
// Limit matches (returned oldest first).
type ActivityFilter struct {
	Since time.Time
	Task  string
	Limit int
}

// ActivityStore persists the activity feed.
type ActivityStore interface {
	Append(ctx context.Context, ev ActivityEvent) (ActivityEvent, error)
	List(ctx context.Context, filter ActivityFilter) ([]ActivityEvent, error)
	// Tail returns, for every session with an event at or after since, its
	// newest perSession events, all oldest first.
	Tail(ctx context.Context, since time.Time, perSession int) ([]ActivityEvent, error)
	// Prune deletes events strictly older than before and reports how many.
	Prune(ctx context.Context, before time.Time) (int64, error)
}

// NormalizeActivityEvent validates ev and bounds its text fields. It never
// scrubs secrets: callers build summaries from safe fields only.
func NormalizeActivityEvent(ev ActivityEvent) (ActivityEvent, error) {
	ev.Harness = strings.ToLower(strings.TrimSpace(ev.Harness))
	if ev.Harness == "" {
		ev.Harness = ActivityHarnessOther
	}
	if !slices.Contains(ActivityHarnesses, ev.Harness) {
		return ActivityEvent{}, fmt.Errorf("%w: invalid activity harness %q", ErrInvalidInput, ev.Harness)
	}
	if !slices.Contains(ActivityKinds, ev.Kind) {
		return ActivityEvent{}, fmt.Errorf("%w: invalid activity kind %q", ErrInvalidInput, ev.Kind)
	}
	ev.SessionID = ActivityClip(ev.SessionID, ActivityMaxIDRunes)
	if ev.SessionID == "" {
		return ActivityEvent{}, fmt.Errorf("%w: activity session_id is required", ErrInvalidInput)
	}
	ev.Task = ActivityClip(ev.Task, ActivityMaxIDRunes)
	ev.Pane = ActivityClip(ev.Pane, ActivityMaxIDRunes)
	ev.Tool = ActivityClip(ev.Tool, ActivityMaxToolRunes)
	ev.Summary = ActivityClip(ev.Summary, ActivityMaxSummaryRunes)
	ev.Cwd = ActivityClip(ev.Cwd, ActivityMaxCwdRunes)
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	ev.At = ev.At.UTC()
	return ev, nil
}

// ActivityClip flattens s to one trimmed line of at most max runes, ending
// in "…" when it was cut.
func ActivityClip(s string, max int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)), " ")
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}
