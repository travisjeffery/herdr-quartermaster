package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A reading older than this may miss usage from other machines or the web
// apps, which draw on the same subscription.
const quotaMaxAge = 6 * time.Hour

type quotaWindow struct {
	// Kind is the provider's name for the window (five_hour, seven_day,
	// weekly, ...), "" when it gives none.
	Kind string
	// Length is how long the window runs, from its kind or the provider's
	// window_minutes; 0 when unknown, which leaves it without a pace.
	Length   time.Duration
	Used     float64 // percent
	ResetsAt time.Time
}

// quotaWindowLength is the length a window kind names; 0 for one it doesn't.
func quotaWindowLength(kind string) time.Duration {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch {
	case k == "five_hour" || k == "5h" || k == "5_hour":
		return 5 * time.Hour
	case k == "daily" || k == "one_day" || k == "24h":
		return 24 * time.Hour
	case k == "weekly" || k == "7d" || strings.HasPrefix(k, "seven_day"):
		return 7 * 24 * time.Hour
	}
	return 0
}

// quotaWindowKind names a window by its length when the provider gives only
// minutes (Codex): five_hour and weekly as the other providers call them.
func quotaWindowKind(length time.Duration, fallback string) string {
	switch length {
	case 5 * time.Hour:
		return "five_hour"
	case 7 * 24 * time.Hour:
		return "weekly"
	}
	return fallback
}

// quotaWindowFrom builds a window from a provider's fields, or false when it
// carries no reset time or no usage: either is an empty reading. Counting a
// window without a reset would read as one that has already reset, and one
// without usage as nothing used; both are full headroom nobody measured.
func quotaWindowFrom(kind string, length time.Duration, usedPct *float64, resetsAtUnix int64) (quotaWindow, bool) {
	if resetsAtUnix <= 0 || usedPct == nil {
		return quotaWindow{}, false
	}
	used := *usedPct
	if used < 0 {
		used = 0
	} else if used > 100 {
		used = 100
	}
	if length <= 0 {
		length = quotaWindowLength(kind)
	}
	return quotaWindow{Kind: kind, Length: length, Used: used, ResetsAt: time.Unix(resetsAtUnix, 0)}, true
}

type quotaReading struct {
	At      time.Time
	Windows []quotaWindow
}

// headroom is the percent left in the tightest window, or false when there is
// no reading recent enough to trust.
func headroom(r *quotaReading, now time.Time) (float64, bool) {
	left, _, ok := headroomDetail(r, now)
	return left, ok
}

// headroomDetail also reports when the tightest live window resets (zero
// when every window has reset), which the pi quota router needs for its
// switch-back rule.
func headroomDetail(r *quotaReading, now time.Time) (float64, time.Time, bool) {
	if r == nil || len(r.Windows) == 0 || now.Sub(r.At) > quotaMaxAge {
		return 0, time.Time{}, false
	}
	left := 100.0
	var resets time.Time
	for _, w := range r.Windows {
		if w.ResetsAt.After(now) && 100-w.Used < left {
			left, resets = 100-w.Used, w.ResetsAt
		}
	}
	return left, resets, true
}

// pickAgent is worker_agent = "auto": codex only when both readings are
// usable and codex has strictly more left. It never picks muse, pi or agy,
// which leave no usage reading to compare.
func pickAgent(claude, codex *quotaReading, now time.Time) string {
	cl, ok1 := headroom(claude, now)
	cx, ok2 := headroom(codex, now)
	if ok1 && ok2 && cx > cl {
		return "codex"
	}
	return "claude"
}

func autoAgent(now time.Time) string {
	return pickAgent(claudeQuota(), codexQuota(now), now)
}

// quotaSnapshot is the normalized headroom quartermaster writes for its pi
// extension's virtual-model router (pi/router.ts), so the Antigravity, Claude
// and Codex readings are parsed once, here, with the same freshness semantics
// as worker_agent=auto. A provider is null when it has no reading at all; a
// reading too old to trust is present with fresh false.
type quotaSnapshot struct {
	GeneratedAt time.Time              `json:"generated_at"`
	Antigravity *quotaSnapshotProvider `json:"antigravity"`
	Claude      *quotaSnapshotProvider `json:"claude"`
	OpenAI      *quotaSnapshotProvider `json:"openai"`
}

type quotaSnapshotProvider struct {
	HeadroomPct   *float64   `json:"headroom_pct"`
	Fresh         bool       `json:"fresh"`
	At            time.Time  `json:"at"`
	TightResetsAt *time.Time `json:"tight_resets_at"`
	// The budget (quota_budget.go), on a fresh reading only: its live
	// windows with their pace, and when the provider runs dry at that pace
	// before the window that binds resets (null when it doesn't, or when
	// no window can say yet).
	Windows        []quotaSnapshotWindow `json:"windows,omitempty"`
	ExhaustsAt     *time.Time            `json:"exhausts_at"`
	ExhaustsWindow string                `json:"exhausts_window,omitempty"`
	ExhaustedUntil *time.Time            `json:"exhausted_until,omitempty"`
}

func snapshotProvider(r *quotaReading, now time.Time) *quotaSnapshotProvider {
	if r == nil || len(r.Windows) == 0 {
		return nil
	}
	p := &quotaSnapshotProvider{At: r.At.UTC()}
	if left, resets, ok := headroomDetail(r, now); ok {
		p.HeadroomPct, p.Fresh = &left, true
		if !resets.IsZero() {
			u := resets.UTC()
			p.TightResetsAt = &u
		}
		p.setBudget(r, now)
	}
	return p
}

func buildQuotaSnapshot(now time.Time) quotaSnapshot {
	return quotaSnapshot{
		GeneratedAt: now.UTC(),
		Antigravity: snapshotProvider(antigravityQuota(), now),
		Claude:      snapshotProvider(claudeQuota(), now),
		OpenAI:      snapshotProvider(codexQuota(now), now),
	}
}

type quotaProbeResult struct {
	snap          quotaSnapshot
	fresh         []string
	stale         []string
	errs          []string
	newestFreshAt time.Time
	newestStaleAt time.Time
}

func probeQuotaSnapshot(now time.Time) quotaProbeResult {
	res := quotaProbeResult{
		snap: quotaSnapshot{GeneratedAt: now.UTC()},
	}
	inspect := func(name string, r *quotaReading, err error) *quotaSnapshotProvider {
		if err != nil {
			res.errs = append(res.errs, err.Error())
			return nil
		}
		p := snapshotProvider(r, now)
		if p == nil {
			return nil
		}
		if p.Fresh {
			res.fresh = append(res.fresh, name)
			if p.At.After(res.newestFreshAt) {
				res.newestFreshAt = p.At
			}
		} else {
			res.stale = append(res.stale, name)
			if p.At.After(res.newestStaleAt) {
				res.newestStaleAt = p.At
			}
		}
		return p
	}
	agy, agyErr := antigravityQuotaChecked()
	res.snap.Antigravity = inspect("antigravity", agy, agyErr)
	cl, clErr := claudeQuotaChecked()
	res.snap.Claude = inspect("claude", cl, clErr)
	cx, cxErr := codexQuotaChecked(now)
	res.snap.OpenAI = inspect("openai", cx, cxErr)
	return res
}

// piQuotaSnapshotPath is quota.json beside the pi extension files, which the
// router reads through the --quartermaster-router flag's directory.
func piQuotaSnapshotPath() string { return filepath.Join(stateDir(), "pi", "quota.json") }

// writeQuotaSnapshot atomically writes the current snapshot, skipping the
// write when only generated_at would change. On probe error or when all
// observed readings are stale, it freezes any existing quota.json snapshot
// watermark and records source health as degraded/stale instead of advancing
// past an unverified window. Probe errors on external observation files are
// recorded durably without returning fatal errors, so local Pi launches and
// router commands continue cleanly; only quota.json marshal/write failures
// return an error.
func writeQuotaSnapshot(now time.Time) error {
	_, writeErr := writeQuotaSnapshotCore(now)
	return writeErr
}

// writeQuotaSnapshotChecked behaves like writeQuotaSnapshot but also returns
// external probe errors so background ticker passes can log them.
func writeQuotaSnapshotChecked(now time.Time) error {
	probeErr, writeErr := writeQuotaSnapshotCore(now)
	if writeErr != nil {
		return writeErr
	}
	return probeErr
}

func seedFrozenQuotaSnapshotIfMissing(path string, snap quotaSnapshot, pinnedAt time.Time) error {
	if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
		return nil
	}
	if !pinnedAt.IsZero() {
		snap.GeneratedAt = pinnedAt.UTC()
	} else {
		snap.GeneratedAt = time.Time{}
	}
	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, b)
}

func writeQuotaSnapshotCore(now time.Time) (probeErr error, writeErr error) {
	res := probeQuotaSnapshot(now)
	path := piQuotaSnapshotPath()
	if len(res.errs) > 0 {
		probeErr = errors.New(strings.Join(res.errs, "; "))
		_ = recordSourceError(SourceQuota, probeErr, now, true)
		pinnedAt := res.newestFreshAt
		if pinnedAt.IsZero() {
			pinnedAt = res.newestStaleAt
		}
		if werr := seedFrozenQuotaSnapshotIfMissing(path, res.snap, pinnedAt); werr != nil {
			return probeErr, werr
		}
		return probeErr, nil
	}
	if len(res.fresh) == 0 && len(res.stale) > 0 {
		reason := fmt.Sprintf("quota readings stale (%s; older than %s)", strings.Join(res.stale, ", "), quotaMaxAge)
		_ = recordSourceStale(SourceQuota, reason, res.newestStaleAt, now, true)
		if werr := seedFrozenQuotaSnapshotIfMissing(path, res.snap, res.newestStaleAt); werr != nil {
			return nil, werr
		}
		return nil, nil
	}
	if len(res.fresh) == 0 && len(res.stale) == 0 {
		if store, serr := loadSourceHealth(); serr == nil {
			if prev, ok := store.Sources[SourceQuota]; ok && prev.LastOKAt != nil && now.Sub(*prev.LastOKAt) > quotaMaxAge {
				_ = recordSourceStale(SourceQuota, fmt.Sprintf("no fresh quota readings available (older than %s)", quotaMaxAge), *prev.LastOKAt, now, true)
				if werr := seedFrozenQuotaSnapshotIfMissing(path, res.snap, *prev.LastOKAt); werr != nil {
					return nil, werr
				}
				return nil, nil
			}
		}
	}
	snap := res.snap
	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return nil, err
	}
	unchanged := false
	if cur, err := os.ReadFile(path); err == nil {
		var old quotaSnapshot
		if json.Unmarshal(cur, &old) == nil {
			old.GeneratedAt, snap.GeneratedAt = time.Time{}, time.Time{}
			if ob, err := json.Marshal(old); err == nil {
				if nb, err := json.Marshal(snap); err == nil && bytes.Equal(ob, nb) {
					unchanged = true
				}
			}
		}
	}
	if !unchanged {
		if err := writeAtomic(path, b); err != nil {
			_ = recordSourceError(SourceQuota, err, now, true)
			return nil, err
		}
	}
	if len(res.fresh) > 0 && len(res.stale) == 0 {
		okAt := res.newestFreshAt
		if okAt.IsZero() || okAt.After(now) {
			okAt = now
		}
		_ = recordSourceOK(SourceQuota, okAt)
	} else if len(res.fresh) > 0 && len(res.stale) > 0 {
		reason := fmt.Sprintf("quota readings stale (%s; older than %s)", strings.Join(res.stale, ", "), quotaMaxAge)
		_ = recordSourceStale(SourceQuota, reason, res.newestStaleAt, now, false)
	}
	return nil, nil
}

// antigravityQuota reads the rate limits Antigravity records in the
// herdr-agent-quota statusline observation file.
func antigravityQuota() *quotaReading {
	r, _ := antigravityQuotaChecked()
	return r
}

func antigravityQuotaChecked() (*quotaReading, error) {
	home, _ := os.UserHomeDir()
	path := filepath.Join(home, ".local", "state", "herdr", "plugins", "herdr-agent-quota", "agy-statusline.observation.json")
	var fileReading *quotaReading
	var fileErr error
	if fi, err := os.Stat(path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fileErr = fmt.Errorf("antigravity quota: %w", err)
		}
	} else if data, err := os.ReadFile(path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fileErr = fmt.Errorf("antigravity quota: %w", err)
		}
	} else if r := parseAgyStatusline(data, fi.ModTime()); r == nil {
		fileErr = errors.New("antigravity quota: malformed observation JSON")
	} else {
		fileReading = r
	}
	omarchyReading, omarchyErr := omarchyUsageReading("agy")
	best := newerQuotaReading(fileReading, omarchyReading)
	if best == nil || time.Since(best.At) > quotaMaxAge {
		if cli := probeAgyCLIQuota(time.Now()); cli != nil {
			best = newerQuotaReading(best, cli)
		}
	}
	if best != nil {
		return best, nil
	}
	if fileErr != nil {
		return nil, fileErr
	}
	return nil, omarchyErr
}

func parseAgyStatusline(data []byte, at time.Time) *quotaReading {
	var obs struct {
		Snapshot struct {
			FetchedAtUnix int64 `json:"fetched_at_unix"`
			Windows       []struct {
				Kind             string   `json:"kind"`
				UsedPercent      *float64 `json:"used_percent"`
				RemainingPercent *float64 `json:"remaining_percent"`
				ResetsAt         int64    `json:"resets_at"`
			} `json:"windows"`
		} `json:"snapshot"`
	}
	if json.Unmarshal(data, &obs) != nil {
		return nil
	}
	readingAt := at
	if obs.Snapshot.FetchedAtUnix > 0 {
		readingAt = time.Unix(obs.Snapshot.FetchedAtUnix, 0)
	}
	r := &quotaReading{At: readingAt}
	for _, w := range obs.Snapshot.Windows {
		var used float64
		switch {
		case w.UsedPercent != nil:
			used = *w.UsedPercent
		case w.RemainingPercent != nil:
			used = 100 - *w.RemainingPercent
		default:
			continue
		}
		if qw, ok := quotaWindowFrom(w.Kind, 0, &used, w.ResetsAt); ok {
			r.Windows = append(r.Windows, qw)
		}
	}
	return r
}

// claudeQuota reads the rate limits Claude Code hands its status line, which
// the herdr-agent-quota status line command saves after every refresh.
func claudeQuota() *quotaReading {
	r, _ := claudeQuotaChecked()
	return r
}

func claudeQuotaChecked() (*quotaReading, error) {
	home, _ := os.UserHomeDir()
	path := filepath.Join(home, ".local", "state", "herdr", "plugins", "herdr-agent-quota", "claude-statusline.observation.json")
	var fileReading *quotaReading
	var fileErr error
	if fi, err := os.Stat(path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fileErr = fmt.Errorf("claude quota: %w", err)
		}
	} else if data, err := os.ReadFile(path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			fileErr = fmt.Errorf("claude quota: %w", err)
		}
	} else if r := parseClaudeStatusline(data, fi.ModTime()); r == nil {
		fileErr = errors.New("claude quota: malformed observation JSON")
	} else {
		fileReading = r
	}
	omarchyReading, omarchyErr := omarchyUsageReading("claude")
	if best := newerQuotaReading(fileReading, omarchyReading); best != nil {
		return best, nil
	}
	if fileErr != nil {
		return nil, fileErr
	}
	return nil, omarchyErr
}

func parseClaudeStatusline(data []byte, at time.Time) *quotaReading {
	var obs struct {
		Payload struct {
			RateLimits map[string]*struct {
				UsedPercentage *float64 `json:"used_percentage"`
				ResetsAt       int64    `json:"resets_at"`
			} `json:"rate_limits"`
		} `json:"payload"`
	}
	if json.Unmarshal(data, &obs) != nil {
		return nil
	}
	r := &quotaReading{At: at}
	for _, kind := range slices.Sorted(maps.Keys(obs.Payload.RateLimits)) {
		if w := obs.Payload.RateLimits[kind]; w != nil {
			if qw, ok := quotaWindowFrom(kind, 0, w.UsedPercentage, w.ResetsAt); ok {
				r.Windows = append(r.Windows, qw)
			}
		}
	}
	return r
}

func codexQuotaChecked(now time.Time) (*quotaReading, error) {
	dir := os.Getenv("CODEX_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".codex")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "sessions", "*", "*", "*", "rollout-*.jsonl"))
	var latest string
	var mod time.Time
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(mod) {
			latest, mod = f, fi.ModTime()
		}
	}
	var rolloutReading *quotaReading
	var rolloutErr error
	if latest != "" {
		data, err := os.ReadFile(latest)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				rolloutErr = fmt.Errorf("openai quota: %w", err)
			}
		} else if r := parseCodexRollout(data); r != nil {
			if r.At.IsZero() && !mod.IsZero() {
				r.At = mod
			}
			rolloutReading = r
		}
	}
	omarchyReading, omarchyErr := omarchyUsageReading("codex")
	best := newerQuotaReading(rolloutReading, omarchyReading)
	if best == nil || now.Sub(best.At) > quotaMaxAge {
		if cli := probeCodexCLIQuota(now); cli != nil {
			best = newerQuotaReading(best, cli)
		}
	}
	if best != nil {
		return best, nil
	}
	if rolloutErr != nil {
		return nil, rolloutErr
	}
	return nil, omarchyErr
}

// codexQuota reads the rate limits Codex records in Omarchy usage, session
// rollout files, or the Codex CLI fallback.
func codexQuota(now time.Time) *quotaReading {
	r, _ := codexQuotaChecked(now)
	return r
}

func parseCodexRollout(data []byte) *quotaReading {
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], []byte(`"rate_limits"`)) {
			continue
		}
		type window struct {
			UsedPercent   *float64 `json:"used_percent"`
			WindowMinutes int64    `json:"window_minutes"`
			ResetsAt      int64    `json:"resets_at"`
		}
		var ev struct {
			Timestamp time.Time `json:"timestamp"`
			Payload   struct {
				Type       string `json:"type"`
				RateLimits *struct {
					Primary   *window `json:"primary"`
					Secondary *window `json:"secondary"`
				} `json:"rate_limits"`
			} `json:"payload"`
		}
		if json.Unmarshal(lines[i], &ev) != nil || ev.Payload.Type != "token_count" || ev.Payload.RateLimits == nil {
			continue
		}
		r := &quotaReading{At: ev.Timestamp}
		for i, w := range []*window{ev.Payload.RateLimits.Primary, ev.Payload.RateLimits.Secondary} {
			if w == nil {
				continue
			}
			length := time.Duration(w.WindowMinutes) * time.Minute
			kind := quotaWindowKind(length, []string{"primary", "secondary"}[i])
			if qw, ok := quotaWindowFrom(kind, length, w.UsedPercent, w.ResetsAt); ok {
				r.Windows = append(r.Windows, qw)
			}
		}
		return r
	}
	return nil
}

func newerQuotaReading(a, b *quotaReading) *quotaReading {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case b.At.After(a.At):
		return b
	default:
		return a
	}
}

func omarchyUsageReading(provider string) (*quotaReading, error) {
	home, _ := os.UserHomeDir()
	path := filepath.Join(home, ".local", "state", "omarchy", "agents", "usage", provider+".json")
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("%s usage: %w", provider, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("%s usage: %w", provider, err)
	}
	return parseOmarchyUsage(data, fi.ModTime()), nil
}

func parseOmarchyUsage(data []byte, fallbackAt time.Time) *quotaReading {
	var doc struct {
		LimitsFetchedAt int64 `json:"limitsFetchedAt"`
		LimitsStale     bool  `json:"limitsStale"`
		Limits          []struct {
			Label    string   `json:"label"`
			Title    string   `json:"title"`
			Percent  *float64 `json:"percent"`
			ResetsAt string   `json:"resetsAt"`
		} `json:"limits"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.LimitsStale || len(doc.Limits) == 0 {
		return nil
	}
	at := fallbackAt
	if doc.LimitsFetchedAt > 0 {
		at = time.UnixMilli(doc.LimitsFetchedAt)
	}
	r := &quotaReading{At: at}
	for _, lim := range doc.Limits {
		if lim.Percent == nil || strings.TrimSpace(lim.ResetsAt) == "" {
			continue
		}
		resetAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(lim.ResetsAt))
		if err != nil {
			continue
		}
		used := *lim.Percent * 100
		kind, length := omarchyLimitKindAndLength(lim.Label, lim.Title)
		if qw, ok := quotaWindowFrom(kind, length, &used, resetAt.Unix()); ok {
			r.Windows = append(r.Windows, qw)
		}
	}
	if len(r.Windows) == 0 {
		return nil
	}
	return r
}

func omarchyLimitKindAndLength(label, title string) (string, time.Duration) {
	s := strings.ToLower(strings.TrimSpace(label + " " + title))
	switch {
	case strings.Contains(s, "5-hour") || strings.Contains(s, "5h") || strings.Contains(s, "five_hour") || strings.Contains(s, "session"):
		return "five_hour", 5 * time.Hour
	case strings.Contains(s, "daily") || strings.Contains(s, "24h"):
		return "daily", 24 * time.Hour
	case strings.Contains(s, "weekly") || strings.Contains(s, "7-day") || strings.Contains(s, "7d"):
		t := strings.ToLower(strings.TrimSpace(title))
		if t != "" && t != "weekly" {
			return "seven_day_" + strings.ReplaceAll(strings.TrimSuffix(t, " weekly"), " ", "_"), 7 * 24 * time.Hour
		}
		return "weekly", 7 * 24 * time.Hour
	default:
		return strings.TrimSpace(title), 0
	}
}

const quotaCLIProbeTTL = 5 * time.Minute

var (
	quotaCLIProbeMu sync.Mutex
	agyCLIProbeAt   time.Time
	agyCLIProbeRes  *quotaReading
	codexCLIProbeAt time.Time
	codexCLIProbe   *quotaReading
)

func probeAgyCLIQuota(now time.Time) *quotaReading {
	if testing.Testing() {
		return nil
	}
	quotaCLIProbeMu.Lock()
	if !agyCLIProbeAt.IsZero() && now.Sub(agyCLIProbeAt) < quotaCLIProbeTTL {
		res := agyCLIProbeRes
		quotaCLIProbeMu.Unlock()
		return res
	}
	quotaCLIProbeMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "agy", "usage", "--json").Output()
	var parsed *quotaReading
	if err == nil {
		parsed = parseAgyUsageJSON(out, now)
	}
	quotaCLIProbeMu.Lock()
	agyCLIProbeAt = now
	agyCLIProbeRes = parsed
	quotaCLIProbeMu.Unlock()
	return parsed
}

func parseAgyUsageJSON(data []byte, now time.Time) *quotaReading {
	var doc struct {
		Command struct {
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						ID                string   `json:"id"`
						Window            string   `json:"window"`
						RemainingFraction *float64 `json:"remaining_fraction"`
						ResetTime         string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	r := &quotaReading{At: now}
	for _, g := range doc.Command.Data.Groups {
		if len(doc.Command.Data.Groups) > 1 && !strings.Contains(strings.ToLower(g.Name), "gemini") {
			continue
		}
		for _, b := range g.Buckets {
			if b.RemainingFraction == nil || strings.TrimSpace(b.ResetTime) == "" {
				continue
			}
			resetAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(b.ResetTime))
			if err != nil {
				continue
			}
			used := (1 - *b.RemainingFraction) * 100
			kind := b.Window
			if kind == "5h" {
				kind = "five_hour"
			}
			if qw, ok := quotaWindowFrom(kind, quotaWindowLength(kind), &used, resetAt.Unix()); ok {
				r.Windows = append(r.Windows, qw)
			}
		}
	}
	if len(r.Windows) == 0 {
		return nil
	}
	return r
}

func probeCodexCLIQuota(now time.Time) *quotaReading {
	if testing.Testing() {
		return nil
	}
	quotaCLIProbeMu.Lock()
	if !codexCLIProbeAt.IsZero() && now.Sub(codexCLIProbeAt) < quotaCLIProbeTTL {
		res := codexCLIProbe
		quotaCLIProbeMu.Unlock()
		return res
	}
	quotaCLIProbeMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "app-server", "--stdio")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		quotaCLIProbeMu.Lock()
		codexCLIProbeAt = now
		codexCLIProbe = nil
		quotaCLIProbeMu.Unlock()
		return nil
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		quotaCLIProbeMu.Lock()
		codexCLIProbeAt = now
		codexCLIProbe = nil
		quotaCLIProbeMu.Unlock()
		return nil
	}
	if err := cmd.Start(); err != nil {
		quotaCLIProbeMu.Lock()
		codexCLIProbeAt = now
		codexCLIProbe = nil
		quotaCLIProbeMu.Unlock()
		return nil
	}
	_, _ = stdin.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"quartermaster","version":"1.0"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"account/rateLimits/read","params":{}}` + "\n"))
	var line []byte
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		b := sc.Bytes()
		if bytes.Contains(b, []byte(`"id":2`)) {
			line = append([]byte(nil), b...)
			break
		}
	}
	_ = stdin.Close()
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	_ = cmd.Wait()

	var parsed *quotaReading
	if len(line) > 0 {
		parsed = parseCodexRateLimitsRPC(line, now)
	}
	quotaCLIProbeMu.Lock()
	codexCLIProbeAt = now
	codexCLIProbe = parsed
	quotaCLIProbeMu.Unlock()
	return parsed
}

func parseCodexRateLimitsRPC(data []byte, now time.Time) *quotaReading {
	type rpcWin struct {
		UsedPercent        *float64 `json:"usedPercent"`
		WindowDurationMins int64    `json:"windowDurationMins"`
		ResetsAt           int64    `json:"resetsAt"`
	}
	var resp struct {
		Result *struct {
			RateLimits *struct {
				Primary   *rpcWin `json:"primary"`
				Secondary *rpcWin `json:"secondary"`
			} `json:"rateLimits"`
		} `json:"result"`
	}
	if json.Unmarshal(data, &resp) != nil || resp.Result == nil || resp.Result.RateLimits == nil {
		return nil
	}
	r := &quotaReading{At: now}
	for i, w := range []*rpcWin{resp.Result.RateLimits.Primary, resp.Result.RateLimits.Secondary} {
		if w == nil {
			continue
		}
		length := time.Duration(w.WindowDurationMins) * time.Minute
		kind := quotaWindowKind(length, []string{"primary", "secondary"}[i])
		if qw, ok := quotaWindowFrom(kind, length, w.UsedPercent, w.ResetsAt); ok {
			r.Windows = append(r.Windows, qw)
		}
	}
	if len(r.Windows) == 0 {
		return nil
	}
	return r
}
