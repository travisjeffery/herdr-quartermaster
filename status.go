package main

import (
	"fmt"
	"strings"
	"time"
)

// ago is a short age: 4s, 41s, 21m, 3h, 2d; "never" for a zero time.
func ago(t, now time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := max(now.Sub(t), 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	default:
		return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	}
}

// statusAges is `ticker status`'s second line: when each of the ticker's
// passes last ran.
func statusAges(st TickerState, now time.Time) string {
	return fmt.Sprintf("tick %s · gh %s · nudge %s · verify %s",
		ago(st.LastTick, now), ago(st.LastGH, now), ago(st.LastNudge, now), ago(st.LastVerify, now))
}

// lateFactor is how many intervals a pass may miss before status warns: one
// slow gh or herdr call can stretch a single interval.
const lateFactor = 3

// ghFailingRepos returns the failing repositories to surface in status/context
// warnings, or (nil, false) when gh polling is disabled or no polled GitHub
// repositories are failing.
func (c Config) ghFailingRepos(st TickerState) ([]string, bool) {
	if st.GHFailingFor.IsZero() || !c.ghPollingEnabled() {
		return nil, false
	}
	if st.Intervals != nil && st.Intervals.GH <= 0 {
		return nil, false
	}
	if len(st.GHFailingIn) == 0 {
		if c.forgeMode() == forgeGitHub {
			return nil, true
		}
		return nil, false
	}
	var failing []string
	for _, r := range st.GHFailingIn {
		if c.repoUsesGitHub(r) {
			failing = append(failing, r)
		}
	}
	if len(failing) == 0 {
		return nil, false
	}
	return failing, true
}

// statusWarnings is what `ticker status` flags: a pass that has stopped
// running, gh failing, or verify paused for GitHub budget. Lateness is
// measured against the running ticker's intervals, or cfg's before it has
// recorded them. Nudges run only when there is news, so their age is never a
// warning.
func statusWarnings(cfg Config, st TickerState, now time.Time) []string {
	var out []string
	late := func(name string, last time.Time, every time.Duration) {
		if every <= 0 || last.IsZero() {
			return
		}
		if age := now.Sub(last); age > lateFactor*every {
			out = append(out, fmt.Sprintf("last %s was %s, more than %d× its %s interval", name, ago(last, now), lateFactor, every))
		}
	}
	if st.LastTick.IsZero() {
		out = append(out, "no tick recorded yet: the ticker predates last_tick or no pass has succeeded")
	}
	iv := intervalsOf(cfg)
	if st.Intervals != nil {
		iv = *st.Intervals
	}
	late("tick", st.LastTick, iv.Tick)
	if cfg.ghPollingEnabled() {
		late("gh pass", st.LastGH, iv.GH)
	}
	late("verify pass", st.LastVerify, iv.Verify)
	if failing, ok := cfg.ghFailingRepos(st); ok {
		out = append(out, fmt.Sprintf("gh PR listing failing since %s (%s)", ago(st.GHFailingFor, now), strings.Join(failing, ", ")))
	}
	// GitHub's GraphQL budget resets hourly; an older reading says nothing.
	if cfg.anyRepoUsesGitHub() && iv.Verify > 0 && !st.GHLeftAt.IsZero() && now.Sub(st.GHLeftAt) < time.Hour && st.GHLeft < cfg.GHMinRemaining {
		out = append(out, fmt.Sprintf("verify paused: %d GitHub GraphQL points left (%s), below gh_min_remaining %d", st.GHLeft, ago(st.GHLeftAt, now), cfg.GHMinRemaining))
	}
	return out
}
