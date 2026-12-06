package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// A reading older than this may miss usage from other machines or the web
// apps, which draw on the same subscription.
const quotaMaxAge = 6 * time.Hour

type quotaWindow struct {
	Used     float64 // percent
	ResetsAt time.Time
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
	if len(res.fresh) > 0 {
		okAt := res.newestFreshAt
		if okAt.IsZero() || okAt.After(now) {
			okAt = now
		}
		_ = recordSourceOK(SourceQuota, okAt)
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
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("antigravity quota: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("antigravity quota: %w", err)
	}
	r := parseAgyStatusline(data, fi.ModTime())
	if r == nil {
		return nil, errors.New("antigravity quota: malformed observation JSON")
	}
	return r, nil
}

func parseAgyStatusline(data []byte, at time.Time) *quotaReading {
	var obs struct {
		Snapshot struct {
			FetchedAtUnix int64 `json:"fetched_at_unix"`
			Windows       []struct {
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
		if used < 0 {
			used = 0
		} else if used > 100 {
			used = 100
		}
		r.Windows = append(r.Windows, quotaWindow{Used: used, ResetsAt: time.Unix(w.ResetsAt, 0)})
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
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("claude quota: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("claude quota: %w", err)
	}
	r := parseClaudeStatusline(data, fi.ModTime())
	if r == nil {
		return nil, errors.New("claude quota: malformed observation JSON")
	}
	return r, nil
}

func parseClaudeStatusline(data []byte, at time.Time) *quotaReading {
	var obs struct {
		Payload struct {
			RateLimits map[string]*struct {
				UsedPercentage float64 `json:"used_percentage"`
				ResetsAt       int64   `json:"resets_at"`
			} `json:"rate_limits"`
		} `json:"payload"`
	}
	if json.Unmarshal(data, &obs) != nil {
		return nil
	}
	r := &quotaReading{At: at}
	for _, w := range obs.Payload.RateLimits {
		if w != nil {
			r.Windows = append(r.Windows, quotaWindow{Used: w.UsedPercentage, ResetsAt: time.Unix(w.ResetsAt, 0)})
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
	if latest == "" {
		return nil, nil
	}
	data, err := os.ReadFile(latest)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("openai quota: %w", err)
	}
	r := parseCodexRollout(data)
	if r == nil {
		return nil, nil
	}
	if r.At.IsZero() && !mod.IsZero() {
		r.At = mod
	}
	return r, nil
}

// codexQuota reads the rate limits Codex records with each turn in its latest
// session rollout.
func codexQuota(now time.Time) *quotaReading {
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
	if latest == "" || now.Sub(mod) > quotaMaxAge {
		return nil
	}
	data, err := os.ReadFile(latest)
	if err != nil {
		return nil
	}
	return parseCodexRollout(data)
}

func parseCodexRollout(data []byte) *quotaReading {
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], []byte(`"rate_limits"`)) {
			continue
		}
		type window struct {
			UsedPercent float64 `json:"used_percent"`
			ResetsAt    int64   `json:"resets_at"`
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
		for _, w := range []*window{ev.Payload.RateLimits.Primary, ev.Payload.RateLimits.Secondary} {
			if w != nil {
				r.Windows = append(r.Windows, quotaWindow{Used: w.UsedPercent, ResetsAt: time.Unix(w.ResetsAt, 0)})
			}
		}
		return r
	}
	return nil
}
