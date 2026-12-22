package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Durable per-source health tracking (<state>/source-health.json) so failed or
// stale external pollers/probes fail loud in `quartermaster context` instead of
// looking like "nothing new".

const (
	sourceHealthVersion = 1

	SourceGitHub = "github"
	SourceLinear = "linear"
	SourceWatch  = "watch"
	SourceQuota  = "quota"

	sourceErrorMaxRunes = 240
)

var canonicalSourceOrder = []string{
	SourceGitHub,
	SourceLinear,
	SourceWatch,
	SourceQuota,
}

type SourceHealthState string

const (
	SourceStateHealthy  SourceHealthState = "healthy"
	SourceStateDegraded SourceHealthState = "degraded"
	SourceStateStale    SourceHealthState = "stale"
)

// SourceHealth records durable health state for one external poller or probe.
type SourceHealth struct {
	Source              string            `json:"source"`
	State               SourceHealthState `json:"state"`
	LastOKAt            *time.Time        `json:"last_ok_at,omitempty"`
	LastErrorAt         *time.Time        `json:"last_error_at,omitempty"`
	LastError           string            `json:"last_error,omitempty"`
	ConsecutiveFailures int               `json:"consecutive_failures"`
	BookmarkFrozen      bool              `json:"bookmark_frozen"`
}

type sourceHealthStore struct {
	Version int                     `json:"version"`
	Sources map[string]SourceHealth `json:"sources"`
}

// contextDegradedSource is one entry in the structured `degraded_sources` array
// emitted by `quartermaster context --json` (and rendered in text output).
type contextDegradedSource struct {
	Source         string            `json:"source"`
	State          SourceHealthState `json:"state"`
	LastOKAt       *time.Time        `json:"last_ok_at"`
	LastError      string            `json:"last_error"`
	BookmarkFrozen bool              `json:"bookmark_frozen"`
}

func sourceHealthPath() string     { return filepath.Join(stateDir(), "source-health.json") }
func sourceHealthLockPath() string { return filepath.Join(stateDir(), "source-health.lock") }

var sourceHealthMu sync.Mutex

// withSourceHealthLock serializes updates across goroutines and processes while
// performing atomic write-and-rename updates to source-health.json.
func withSourceHealthLock(fn func(*sourceHealthStore) (bool, error)) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.ops.UpdateSourceHealth(context.Background(), func(sh *store.SourceHealthState) (bool, error) {
			s, cerr := storeConvert[sourceHealthStore](*sh)
			if cerr != nil {
				return false, cerr
			}
			if s.Version == 0 {
				s.Version = sourceHealthVersion
			}
			if s.Sources == nil {
				s.Sources = map[string]SourceHealth{}
			}
			dirty, ferr := fn(&s)
			if ferr != nil || !dirty {
				return false, ferr
			}
			conv, cerr := storeConvert[store.SourceHealthState](s)
			if cerr != nil {
				return false, cerr
			}
			*sh = conv
			return true, nil
		})
	}
	sourceHealthMu.Lock()
	defer sourceHealthMu.Unlock()

	dir := filepath.Dir(sourceHealthPath())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lf, err := os.OpenFile(sourceHealthLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := os.Chmod(sourceHealthLockPath(), 0o600); err != nil {
		return err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock source-health store: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()

	store, err := readSourceHealthFile()
	if err != nil {
		return err
	}
	dirty, err := fn(&store)
	if err != nil {
		return err
	}
	if !dirty {
		return nil
	}
	return writeSourceHealthLocked(store)
}

func readSourceHealthFile() (sourceHealthStore, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return sourceHealthStore{}, err
	} else if ok {
		sh, lerr := rt.ops.LoadSourceHealth(context.Background())
		if lerr != nil {
			return sourceHealthStore{}, lerr
		}
		s, cerr := storeConvert[sourceHealthStore](sh)
		if cerr != nil {
			return sourceHealthStore{}, cerr
		}
		if s.Version == 0 {
			s.Version = sourceHealthVersion
		}
		if s.Sources == nil {
			s.Sources = map[string]SourceHealth{}
		}
		return s, nil
	}
	b, err := os.ReadFile(sourceHealthPath())
	if errors.Is(err, fs.ErrNotExist) {
		return sourceHealthStore{
			Version: sourceHealthVersion,
			Sources: map[string]SourceHealth{},
		}, nil
	}
	if err != nil {
		return sourceHealthStore{}, err
	}
	var s sourceHealthStore
	if err := json.Unmarshal(b, &s); err != nil {
		return sourceHealthStore{}, fmt.Errorf("parse %s: %w", sourceHealthPath(), err)
	}
	if s.Version == 0 {
		s.Version = sourceHealthVersion
	}
	if s.Sources == nil {
		s.Sources = map[string]SourceHealth{}
	}
	return s, nil
}

func writeSourceHealthLocked(s sourceHealthStore) error {
	if s.Version == 0 {
		s.Version = sourceHealthVersion
	}
	if s.Sources == nil {
		s.Sources = map[string]SourceHealth{}
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(sourceHealthPath())
	f, err := os.CreateTemp(dir, ".source-health-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, sourceHealthPath()); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// loadSourceHealth reads <state>/source-health.json without creating any files.
// Missing state returns an empty healthy store and nil error; corrupt JSON
// returns an error so callers can fail loud.
func loadSourceHealth() (sourceHealthStore, error) {
	return readSourceHealthFile()
}

// recordSourceOK marks source healthy, clears any error/failure count, and
// unfreezes its bookmark.
func recordSourceOK(source string, okAt time.Time) error {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil
	}
	t := okAt.UTC()
	return withSourceHealthLock(func(s *sourceHealthStore) (bool, error) {
		prev, exists := s.Sources[source]
		if exists &&
			prev.Source == source &&
			prev.State == SourceStateHealthy &&
			!prev.BookmarkFrozen &&
			prev.ConsecutiveFailures == 0 &&
			prev.LastError == "" &&
			prev.LastErrorAt == nil &&
			prev.LastOKAt != nil &&
			prev.LastOKAt.Equal(t) {
			return false, nil
		}
		s.Sources[source] = SourceHealth{
			Source:              source,
			State:               SourceStateHealthy,
			LastOKAt:            &t,
			LastErrorAt:         nil,
			LastError:           "",
			ConsecutiveFailures: 0,
			BookmarkFrozen:      false,
		}
		return true, nil
	})
}

// recordSourceError marks source degraded, persists a redacted error string,
// preserves last_ok_at, increments consecutive_failures, and records whether
// its bookmark/cursor was frozen.
func recordSourceError(source string, err error, at time.Time, freezeBookmark bool) error {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil
	}
	msg := ""
	if err != nil {
		msg = sanitizeSourceError(err.Error())
	}
	if msg == "" {
		msg = "poll failed"
	}
	t := at.UTC()
	return withSourceHealthLock(func(s *sourceHealthStore) (bool, error) {
		prev := s.Sources[source]
		s.Sources[source] = SourceHealth{
			Source:              source,
			State:               SourceStateDegraded,
			LastOKAt:            cloneTimePtr(prev.LastOKAt),
			LastErrorAt:         &t,
			LastError:           msg,
			ConsecutiveFailures: prev.ConsecutiveFailures + 1,
			BookmarkFrozen:      freezeBookmark,
		}
		return true, nil
	})
}

// ensureSourceDegraded records a degraded state if source is not already
// marked degraded (for example, when another watch succeeded while an active
// watch remains in error backoff).
func ensureSourceDegraded(source string, reason string, at time.Time, freezeBookmark bool) error {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil
	}
	msg := sanitizeSourceError(reason)
	if msg == "" {
		msg = "source degraded"
	}
	t := at.UTC()
	return withSourceHealthLock(func(s *sourceHealthStore) (bool, error) {
		prev, ok := s.Sources[source]
		if ok && prev.State == SourceStateDegraded && prev.BookmarkFrozen == freezeBookmark {
			return false, nil
		}
		failures := prev.ConsecutiveFailures
		if failures == 0 {
			failures = 1
		}
		s.Sources[source] = SourceHealth{
			Source:              source,
			State:               SourceStateDegraded,
			LastOKAt:            cloneTimePtr(prev.LastOKAt),
			LastErrorAt:         &t,
			LastError:           msg,
			ConsecutiveFailures: failures,
			BookmarkFrozen:      freezeBookmark,
		}
		return true, nil
	})
}

// recordSourceStale marks source stale (exceeded freshness threshold),
// preserves or initializes last_ok_at, sanitizes reason, and records whether
// its bookmark/cursor was frozen.
func recordSourceStale(source string, reason string, lastOKAt time.Time, at time.Time, freezeBookmark bool) error {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil
	}
	msg := sanitizeSourceError(reason)
	if msg == "" {
		msg = "source reading is stale"
	}
	t := at.UTC()
	return withSourceHealthLock(func(s *sourceHealthStore) (bool, error) {
		prev := s.Sources[source]
		okPtr := cloneTimePtr(prev.LastOKAt)
		if !lastOKAt.IsZero() {
			u := lastOKAt.UTC()
			if okPtr == nil || u.After(*okPtr) {
				okPtr = &u
			}
		}
		s.Sources[source] = SourceHealth{
			Source:              source,
			State:               SourceStateStale,
			LastOKAt:            okPtr,
			LastErrorAt:         &t,
			LastError:           msg,
			ConsecutiveFailures: prev.ConsecutiveFailures + 1,
			BookmarkFrozen:      freezeBookmark,
		}
		return true, nil
	})
}

// clearSourceHealth removes source from source-health.json when that source is
// disabled. It is a no-op if source-health.json does not exist.
func clearSourceHealth(source string) error {
	pg, pgErr := runtimeStoreIsPostgres()
	if pgErr != nil {
		return pgErr
	}
	if !pg {
		if _, err := os.Stat(sourceHealthPath()); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	return withSourceHealthLock(func(s *sourceHealthStore) (bool, error) {
		if _, ok := s.Sources[source]; !ok {
			return false, nil
		}
		delete(s.Sources, source)
		return true, nil
	})
}

// clearSourceHealthIfDegraded clears degradation for source when no failing
// work remains (for example after the last failing watch is removed/retired or
// after a transient store error recovers with zero failing active watches).
// Uses a fast read-only check so healthy ticks do not acquire a lock or touch disk.
func clearSourceHealthIfDegraded(source string) error {
	store, err := loadSourceHealth()
	if err != nil {
		return nil
	}
	prev, ok := store.Sources[source]
	if !ok || prev.State == SourceStateHealthy {
		return nil
	}
	return withSourceHealthLock(func(s *sourceHealthStore) (bool, error) {
		prev, ok := s.Sources[source]
		if !ok || prev.State == SourceStateHealthy {
			return false, nil
		}
		if prev.LastOKAt != nil && !prev.LastOKAt.IsZero() {
			s.Sources[source] = SourceHealth{
				Source:              source,
				State:               SourceStateHealthy,
				LastOKAt:            cloneTimePtr(prev.LastOKAt),
				ConsecutiveFailures: 0,
				BookmarkFrozen:      false,
			}
		} else {
			delete(s.Sources, source)
		}
		return true, nil
	})
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

var (
	rePEMBlock       = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	reAuthHeader     = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization["']?\s*[:=]\s*(?:(?:bearer|basic|token|apikey|api-key|digest|oauth)\s+)?)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;'"\r\n]+)`)
	reCookieHeader   = regexp.MustCompile(`(?i)\b((?:set-)?cookie\s*:\s*)([^\r\n]+)`)
	reBearerToken    = regexp.MustCompile(`(?i)\b(bearer\s+)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;'"\r\n]+)`)
	reURLUserInfo    = regexp.MustCompile(`(?i)(https?://)([^/\s@]+)@`)
	reURLSecretQuery = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|token|api_key|apikey|key|secret|password|passwd|pwd|auth|sig|signature|client_secret|x-api-key)=)([^&\s#"'\r\n]+)`)
	reKnownTokens    = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9_]{4,}|github_pat_[A-Za-z0-9_]{4,}|lin_api_[A-Za-z0-9_]{4,}|lin_oauth_[A-Za-z0-9_]{4,}|xox[baprs]-[A-Za-z0-9-]{8,}|sk-[A-Za-z0-9._-]{10,}|(?:AKIA|ASIA)[0-9A-Z]{16})\b`)
	reJWTToken       = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+\b`)
	reKVSecret       = regexp.MustCompile(`(?i)\b([A-Za-z0-9_-]*(?:api[_-]?key|auth[_-]?token|access[_-]?token|refresh[_-]?token|client[_-]?secret|private[_-]?key|password|passwd|secret|token)["']?\s*[:=]\s*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,;&"'}\r\n]+)`)
	reCLISecretFlag  = regexp.MustCompile(`(?i)(--(?:token|api-key|password|secret|auth-token)(?:\s+|=))(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s\r\n]+)`)
)

// containsASCIIFold reports whether s contains lowerNeedle (which must be
// lowercase ASCII) using ASCII case-insensitive matching, with zero allocations.
func containsASCIIFold(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	c0 := lowerNeedle[0]
	c0Upper := c0
	if c0 >= 'a' && c0 <= 'z' {
		c0Upper = c0 - ('a' - 'A')
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		b := s[i]
		if b != c0 && b != c0Upper {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			sj := s[i+j]
			if sj >= 'A' && sj <= 'Z' {
				sj += 'a' - 'A'
			}
			if sj != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// redactSourceSecrets scrubs bearer tokens, API keys, URL credentials, JWTs,
// private keys, cookies, and secret key-value pairs while keeping the rest of
// the error text readable.
func redactSourceSecrets(raw string) string {
	if raw == "" {
		return ""
	}
	var hasColon, hasEq, hasAt, hasDash, hasUnderscore, hasDot, hasQueryOrAmp, hasSpace bool
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case ':':
			hasColon = true
		case '=':
			hasEq = true
		case '@':
			hasAt = true
		case '-':
			hasDash = true
		case '_':
			hasUnderscore = true
		case '.':
			hasDot = true
		case '?', '&':
			hasQueryOrAmp = true
		case ' ', '\t', '\n', '\r', '\f', '\v':
			hasSpace = true
		}
	}

	s := raw
	if hasDash && strings.Contains(s, "-----BEGIN ") {
		s = rePEMBlock.ReplaceAllString(s, "[REDACTED]")
	}
	if (hasColon || hasEq) && containsASCIIFold(s, "authorization") {
		s = reAuthHeader.ReplaceAllString(s, "${1}[REDACTED]")
	}
	if hasColon && containsASCIIFold(s, "cookie") {
		s = reCookieHeader.ReplaceAllString(s, "${1}[REDACTED]")
	}
	if hasSpace && containsASCIIFold(s, "bearer") {
		s = reBearerToken.ReplaceAllString(s, "${1}[REDACTED]")
	}
	if hasAt && hasColon && strings.Contains(s, "://") {
		s = reURLUserInfo.ReplaceAllString(s, "${1}[REDACTED]@")
	}
	if hasEq && hasQueryOrAmp {
		s = reURLSecretQuery.ReplaceAllString(s, "${1}[REDACTED]")
	}
	if len(s) >= 8 && (hasUnderscore || (hasDash && (strings.Contains(s, "sk-") || strings.Contains(s, "xox"))) || strings.Contains(s, "AKIA") || strings.Contains(s, "ASIA")) {
		s = reKnownTokens.ReplaceAllString(s, "[REDACTED]")
	}
	if hasDot && strings.Contains(s, "eyJ") {
		s = reJWTToken.ReplaceAllString(s, "[REDACTED]")
	}
	if (hasColon || hasEq) && (containsASCIIFold(s, "key") || containsASCIIFold(s, "token") || containsASCIIFold(s, "pass") || containsASCIIFold(s, "secret")) {
		s = reKVSecret.ReplaceAllString(s, "${1}[REDACTED]")
	}
	if hasDash && strings.Contains(s, "--") {
		s = reCLISecretFlag.ReplaceAllString(s, "${1}[REDACTED]")
	}
	return s
}

// sanitizeSourceError redacts credentials first, collapses control whitespace,
// and bounds length before persisting to disk or rendering in context.
func sanitizeSourceError(raw string) string {
	s := redactSourceSecrets(raw)
	s = strings.Join(strings.Fields(s), " ")
	return shortTitle(s, sourceErrorMaxRunes)
}

func sourceOrderRank(source string) int {
	if idx := slices.Index(canonicalSourceOrder, source); idx >= 0 {
		return idx
	}
	return len(canonicalSourceOrder)
}

// degradedSourcesForContext builds the sorted list of degraded or stale
// external sources for `quartermaster context`. It returns nil when every
// enabled source is healthy.
func degradedSourcesForContext(cfg Config, st TickerState, now time.Time) []contextDegradedSource {
	store, err := loadSourceHealth()
	if err != nil {
		return []contextDegradedSource{{
			Source:         "source-health",
			State:          SourceStateDegraded,
			LastOKAt:       nil,
			LastError:      sanitizeSourceError(err.Error()),
			BookmarkFrozen: true,
		}}
	}

	bySource := maps.Clone(store.Sources)
	if bySource == nil {
		bySource = map[string]SourceHealth{}
	}

	// Suppress disabled sources so unconfigured integrations never warn.
	if !cfg.ghPollingEnabled() {
		delete(bySource, SourceGitHub)
	} else {
		if failing, ok := cfg.ghFailingRepos(st); ok {
			cur, exists := bySource[SourceGitHub]
			if !exists || cur.State == SourceStateHealthy {
				okPtr := cloneTimePtr(cur.LastOKAt)
				if okPtr == nil && !st.LastGH.IsZero() {
					u := st.LastGH.UTC()
					okPtr = &u
				}
				errText := "gh PR listing failing"
				if len(failing) > 0 {
					errText = fmt.Sprintf("gh PR listing failing (%s)", strings.Join(failing, ", "))
				}
				bySource[SourceGitHub] = SourceHealth{
					Source:         SourceGitHub,
					State:          SourceStateDegraded,
					LastOKAt:       okPtr,
					LastError:      errText,
					BookmarkFrozen: true,
				}
			}
		}
		every := cfg.ghEvery()
		if st.Intervals != nil && st.Intervals.GH > 0 {
			every = st.Intervals.GH
		}
		if cur, ok := bySource[SourceGitHub]; ok && cur.State == SourceStateHealthy && cur.LastOKAt != nil && !cur.LastOKAt.IsZero() {
			if every > 0 && now.Sub(*cur.LastOKAt) > lateFactor*every {
				cur.State = SourceStateStale
				cur.BookmarkFrozen = true
				cur.LastError = fmt.Sprintf("github poll stale (last ok %s, threshold %s)", ago(*cur.LastOKAt, now), lateFactor*every)
				bySource[SourceGitHub] = cur
			}
		} else if !ok && every > 0 && !st.LastGH.IsZero() && now.Sub(st.LastGH) > lateFactor*every {
			u := st.LastGH.UTC()
			bySource[SourceGitHub] = SourceHealth{
				Source:         SourceGitHub,
				State:          SourceStateStale,
				LastOKAt:       &u,
				LastError:      fmt.Sprintf("github poll stale (last ok %s, threshold %s)", ago(st.LastGH, now), lateFactor*every),
				BookmarkFrozen: true,
			}
		}
	}

	if !cfg.linearEnabled() {
		delete(bySource, SourceLinear)
	}

	if cur, ok := bySource[SourceQuota]; ok && cur.State == SourceStateHealthy {
		if cur.LastOKAt != nil && !cur.LastOKAt.IsZero() && now.Sub(*cur.LastOKAt) > quotaMaxAge {
			cur.State = SourceStateStale
			cur.BookmarkFrozen = true
			cur.LastError = fmt.Sprintf("quota reading stale (last ok %s, max %s)", ago(*cur.LastOKAt, now), quotaMaxAge)
			bySource[SourceQuota] = cur
		} else if h, stale := staleQuotaSnapshotSource(cfg, now); stale {
			bySource[SourceQuota] = h
		}
	} else if !ok {
		if h, stale := staleQuotaSnapshotSource(cfg, now); stale {
			bySource[SourceQuota] = h
		}
	}

	var out []contextDegradedSource
	for name, h := range bySource {
		if h.State == "" || h.State == SourceStateHealthy {
			continue
		}
		src := h.Source
		if src == "" {
			src = name
		}
		out = append(out, contextDegradedSource{
			Source:         src,
			State:          h.State,
			LastOKAt:       cloneTimePtr(h.LastOKAt),
			LastError:      sanitizeSourceError(h.LastError),
			BookmarkFrozen: h.BookmarkFrozen,
		})
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := sourceOrderRank(out[i].Source), sourceOrderRank(out[j].Source)
		if ri != rj {
			return ri < rj
		}
		return out[i].Source < out[j].Source
	})
	return out
}

// staleQuotaSnapshotSource checks quota.json for prolonged staleness past
// quotaMaxAge (6h), both at the snapshot level and for any active chain
// provider whose reading has aged out while another provider kept GeneratedAt fresh.
func staleQuotaSnapshotSource(cfg Config, now time.Time) (SourceHealth, bool) {
	b, err := os.ReadFile(piQuotaSnapshotPath())
	if err != nil {
		return SourceHealth{}, false
	}
	var snap quotaSnapshot
	if json.Unmarshal(b, &snap) != nil || snap.GeneratedAt.IsZero() {
		return SourceHealth{}, false
	}
	if now.Sub(snap.GeneratedAt) > quotaMaxAge {
		u := snap.GeneratedAt.UTC()
		return SourceHealth{
			Source:         SourceQuota,
			State:          SourceStateStale,
			LastOKAt:       &u,
			LastError:      fmt.Sprintf("quota snapshot stale (last ok %s, max %s)", ago(snap.GeneratedAt, now), quotaMaxAge),
			BookmarkFrozen: true,
		}, true
	}
	rc := cfg.routerConfig()
	chain := map[string]bool{}
	for _, list := range [][]string{rc.CoordinatorModels, rc.WorkerModels, rc.RoutineModels} {
		for _, spec := range list {
			if qn := quotaNameForPool(modelPoolOf(spec)); qn != "" {
				chain[qn] = true
			}
		}
	}
	if rc.Pin != "" {
		if qn := quotaNameForPool(modelPoolOf(rc.Pin)); qn != "" {
			chain[qn] = true
		}
	}
	providers := []struct {
		name string
		p    *quotaSnapshotProvider
	}{
		{"antigravity", snap.Antigravity},
		{"claude", snap.Claude},
		{"openai", snap.OpenAI},
	}
	var staleNames []string
	var oldestStale time.Time
	for _, pr := range providers {
		if pr.p == nil || (len(chain) > 0 && !chain[pr.name]) {
			continue
		}
		if !pr.p.Fresh || pr.p.HeadroomPct == nil || pr.p.At.IsZero() || now.Sub(pr.p.At) > quotaMaxAge {
			staleNames = append(staleNames, pr.name)
			if !pr.p.At.IsZero() && (oldestStale.IsZero() || pr.p.At.Before(oldestStale)) {
				oldestStale = pr.p.At
			}
		}
	}
	if len(staleNames) == 0 {
		return SourceHealth{}, false
	}
	if oldestStale.IsZero() {
		oldestStale = snap.GeneratedAt
	}
	u := oldestStale.UTC()
	return SourceHealth{
		Source:         SourceQuota,
		State:          SourceStateStale,
		LastOKAt:       &u,
		LastError:      fmt.Sprintf("quota readings stale (%s; older than %s)", strings.Join(staleNames, ", "), quotaMaxAge),
		BookmarkFrozen: false,
	}, true
}
