package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Read-only Tailnet JSON API (/v1/*) and SSE wakeup hints mounted on the
// existing Tailscale-IPv4 tap listener.
//
// Invariants enforced here:
//   - Strictly read-only: GET only, zero state writes, zero lock creation, and
//     zero confirmation nonce minting. Write routes (POST /v1/decisions/{id}/answer,
//     POST /v1/runs, POST /v1/runs/{id}/cancel) remain unregistered / refused.
//   - Mandatory code-level self-host exclusion: every /v1/* request runs
//     requireV1Auth BEFORE route/syntax/storage work, rejecting non-tailnet IPs,
//     loopback, spoofed forwarded headers, failed whois, unlisted/revoked
//     devices, self-host IPs/nodes, missing/changed tap/secret, and unresolved
//     host self-identity with 403 not_authorized + TAP REFUSED: in journal.
//   - Canonical run_id ONLY on /v1/runs/{run_id} and dec-<12hex> ONLY on
//     /v1/decisions/{id}, with strict Auth (403) -> Method/Route (405/404) ->
//     Syntax (400) -> Lookup (404) ordering.
//   - Minimal default projection everywhere: zero /tap/ URLs, raw host paths,
//     credential URLs, operator free text, or foreign counts.
//   - Confidential AEAD cur1.* cursors (TTL <= 10m, key separate from
//     tap/secret), returning 400 cursor_invalid, 403 not_authorized, or
//     410 cursor_expired (resnapshot_required: true).
//   - Auth and revocation are re-checked on every long-poll wake and SSE tick
//     (<= 5s); revoked streams terminate immediately with zero further bytes.

const (
	tapV1MaxWait         = eventLogMaxHTTPWait // 25s
	tapV1DefaultWaitPoll = 100 * time.Millisecond
	tapV1DefaultSSETick  = 2 * time.Second
	tapV1MaxSSETick      = 5 * time.Second
	tapV1DefaultLimit    = eventLogScopedDefaultLimit // 50
	tapV1MaxLimit        = eventLogScopedMaxLimit     // 100

	cursorStreamSignals     = "signals"
	cursorStreamLeases      = "leases"
	cursorStreamObligations = "obligations"

	tapV1ProvenanceLegacyNotes = "legacy_note_unverified"
	tapV1EnvelopeKindEventPage = "event_page"
	tapV1EnvelopeKindDecision  = "decision"
	tapV1EnvelopeKindDecList   = "decision_list"
	tapV1EnvelopeKindSigList   = "signal_list"
	tapV1EnvelopeKindLeaseList = "lease_list"
	tapV1EnvelopeKindOblList   = "obligation_list"
	tapV1EnvelopeKindSSEHint   = "wakeup_hint"
)

var (
	// Matches raw local host filesystem paths, home-relative paths, file://
	// URIs, and Unix domain socket paths so minimal remote payloads never leak
	// host filesystem topology.
	tapV1HostPathRE = regexp.MustCompile(`(?i)(?:file://[^\s"'<>]+|(?:\A|[\s("'\[=:,;])(?:~/(?:[^\s"'<>]*)|/(?:home|Users|data|tmp|var|etc|opt|root|run|srv|private|Volumes|usr|proc|dev|mnt|media)/[^\s"'<>]*|/(?:[^\s"'<>]+/)*[^\s"'<>]+\.sock))`)
	// Forbidden JSON keys that must never appear in minimal /v1/events data.
	tapV1ForbiddenDataKeys = map[string]bool{
		"pending_total": true,
		"latest_seq":    true,
		"seq":           true,
		"total_count":   true,
		"corrupt_count": true,
		"tap_url":       true,
		"tap_links":     true,
		"tap_secret":    true,
		"secret":        true,
		"socket":        true,
		"host_path":     true,
		"host_paths":    true,
		"worktree":      true,
		"cwd":           true,
		"confirm_nonce": true,
		"free_text":     true,
	}
)

// ---------------------------------------------------------------------------
// Live policy, secret verification, and fail-closed /v1 auth

func (s *tapServer) initLiveTapPolicy() {
	path := filepath.Join(configDir(), "config.toml")
	if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
		s.tapPolicy = liveTapConfigLoader(path)
	}
}

// liveTapConfigLoader reloads only the [tap] section from config.toml on each
// auth check so removing a device or disabling [tap] revokes active waits and
// SSE streams without restarting the server. Fails closed on read/parse error.
func liveTapConfigLoader(path string) func() (TapConfig, error) {
	return func() (TapConfig, error) {
		var raw struct {
			Tap TapConfig `toml:"tap"`
		}
		if _, err := toml.DecodeFile(path, &raw); err != nil {
			return TapConfig{}, err
		}
		if err := raw.Tap.reconcileConfigNames(); err != nil {
			return TapConfig{}, err
		}
		if err := validateTapTLSAndWebAuthn(raw.Tap); err != nil {
			return TapConfig{}, err
		}
		if err := validateRetiredTapV1Keys(raw.Tap); err != nil {
			return TapConfig{}, err
		}
		return raw.Tap, nil
	}
}

func (s *tapServer) setTapConfig(cfg TapConfig) {
	s.policyMu.Lock()
	s.cfg = cfg
	s.policyMu.Unlock()
}

func (s *tapServer) currentTapConfig() (TapConfig, error) {
	if s.tapPolicy != nil {
		return s.tapPolicy()
	}
	s.policyMu.RLock()
	cfg := s.cfg
	cfg.Devices = slices.Clone(cfg.Devices)
	cfg.ExclusiveNonAgentDevices = slices.Clone(cfg.ExclusiveNonAgentDevices)
	s.policyMu.RUnlock()
	return cfg, nil
}

// currentTapSecret is the shared selector for the signing secret a request
// may verify or mint with: the secret this server loaded, but only while the
// on-disk <state>/tap/secret still exists and matches it. Deleting or
// rotating that file therefore revokes every route immediately — the legacy
// token handlers and /v1 alike — instead of at the next restart.
// A missing, unreadable, too-short or mismatched secret fails closed. The
// loaded bytes are returned; the disk copy is never handed out beyond the
// equality check.
func (s *tapServer) currentTapSecret() ([]byte, error) {
	if s.secretPath == "" {
		if len(s.secret) < 16 {
			return nil, errors.New("tap secret is unavailable")
		}
		return s.secret, nil
	}
	disk, err := os.ReadFile(s.secretPath)
	if err != nil {
		return nil, err
	}
	if len(disk) < 16 || len(disk) != len(s.secret) || subtle.ConstantTimeCompare(disk, s.secret) != 1 {
		return nil, errors.New("tap secret changed")
	}
	return s.secret, nil
}

// checkTapSecret verifies read-only that <state>/tap/secret still exists and
// matches the server's secret. Deleting or rotating tap/secret revokes active
// device sessions immediately without writing any files.
func (s *tapServer) checkTapSecret() error {
	_, err := s.currentTapSecret()
	return err
}

// liveTapGate re-reads the current [tap] policy and verifies the current
// signing secret, failing closed when the policy cannot be loaded, taps are
// disabled or deviceless, or the secret is unavailable or revoked. Legacy
// routes and /v1 share it so removing a device, disabling [tap] or rotating
// the secret revokes both at once. The returned reason names no decision, so
// it is safe to show (and journal) before any token is inspected.
func (s *tapServer) liveTapGate() (TapConfig, string, bool) {
	tapCfg, err := s.currentTapConfig()
	if err != nil {
		s.logf("tap: load [tap] policy: %v", err)
		return TapConfig{}, "approval taps policy unavailable", false
	}
	if !tapCfg.Enabled || (len(tapCfg.Devices) == 0 && !tapCfg.SelfHostWebAuthn) {
		return TapConfig{}, "approval taps are disabled", false
	}
	if err := s.checkTapSecret(); err != nil {
		s.logf("tap: secret check failed: %v", err)
		return TapConfig{}, "tap secret is unavailable or revoked", false
	}
	return tapCfg, "", true
}

// recheckLiveTapDevice re-applies liveTapGate and the device allowlist for an
// already-identified device, without a second whois. State-changing legacy
// POSTs run it immediately before spending a nonce so a revocation that lands
// mid-request still fails closed with nothing spent.
func (s *tapServer) recheckLiveTapDevice(device string) (string, bool) {
	tapCfg, reason, ok := s.liveTapGate()
	if !ok {
		return reason, false
	}
	if !tapDeviceAllowed(tapCfg.Devices, device) {
		return fmt.Sprintf("device %s is not allowed to tap", sanitizeDesktopLine(device, 64)), false
	}
	return "", true
}

func (s *tapServer) authenticateV1(r *http.Request) (tapIdentity, TapConfig, string, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !isTailnetIP(net.ParseIP(host)) {
		return tapIdentity{}, TapConfig{}, "the tap did not come over the tailnet", false
	}
	tapCfg, reason, ok := s.liveTapGate()
	if !ok {
		return tapIdentity{}, TapConfig{}, reason, false
	}
	if len(tapCfg.Devices) == 0 {
		return tapIdentity{}, TapConfig{}, "approval taps are disabled", false
	}
	ident, reason, ok := s.authenticatePeer(r, tapCfg.Devices, true, true)
	if !ok {
		return tapIdentity{}, TapConfig{}, reason, false
	}
	return ident, tapCfg, "", true
}

// requireV1Auth enforces the fail-closed Tailnet identity boundary for /v1/*
// routes, reusing authenticatePeer and journalRefusal from tap.go and writing
// a qmp/1 403 not_authorized response before any storage read.
func (s *tapServer) requireV1Auth(w http.ResponseWriter, r *http.Request) (tapIdentity, TapConfig, bool) {
	ident, tapCfg, reason, ok := s.authenticateV1(r)
	if !ok {
		s.journalRefusal("", reason)
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, nil, "%s", reason))
		return tapIdentity{}, TapConfig{}, false
	}
	return ident, tapCfg, true
}

func (s *tapServer) authenticateV1For(r *http.Request, expectedDevice, expectedRevGen string) (string, bool) {
	ident, tapCfg, reason, ok := s.authenticateV1(r)
	if !ok {
		return reason, false
	}
	if expectedDevice != "" && !strings.EqualFold(nodeShortName(ident.Device), nodeShortName(expectedDevice)) {
		return "tapping device identity changed mid-request", false
	}
	if expectedRevGen != "" && s.v1RevocationGeneration(ident.Device, tapCfg) != expectedRevGen {
		return "device authorization generation was revoked", false
	}
	return "", true
}

// v1ThrottledRecheckAuthFor re-checks live auth, device stability, and
// revocation generation at most once per v1SSEInterval (<= 5s, default 2s)
// during idle long-poll loops so 15ms/100ms wait polling never hammers
// tailscale status/whois. Callers also perform an unthrottled authenticateV1For
// check at request open (requireV1Auth) and immediately before writing any
// response.
func (s *tapServer) v1ThrottledRecheckAuthFor(r *http.Request, expectedDevice, expectedRevGen string) func() error {
	interval := s.v1SSEInterval()
	lastOK := time.Now()
	return func() error {
		if time.Since(lastOK) < interval {
			return nil
		}
		if reason, ok := s.authenticateV1For(r, expectedDevice, expectedRevGen); !ok {
			s.journalRefusal("", reason)
			return qmpErr(qmpNotAuthorized, nil, "%s", reason)
		}
		lastOK = time.Now()
		return nil
	}
}

// decodeV1CursorPayload decrypts a server-minted cur1.* token with the exact
// key that sealed it so handleV1EventsWait can recover the atomic snapshot
// bounds and LastPos without re-reading newer event-log bounds.
func decodeV1CursorPayload(key []byte, token string) (CursorPayload, error) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(token), cursorPrefix)
	if !ok || raw == "" || len(key) != cursorKeyBytes {
		return CursorPayload{}, qmpErr(qmpUnavailable, nil, "could not decode snapshot cursor")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return CursorPayload{}, qmpErr(qmpUnavailable, nil, "could not decode snapshot cursor")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return CursorPayload{}, qmpErr(qmpUnavailable, nil, "cursor decryption unavailable")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return CursorPayload{}, qmpErr(qmpUnavailable, nil, "cursor decryption unavailable")
	}
	if len(sealed) < gcm.NonceSize()+gcm.Overhead() {
		return CursorPayload{}, qmpErr(qmpUnavailable, nil, "could not decode snapshot cursor")
	}
	plain, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], []byte(cursorAAD))
	if err != nil {
		return CursorPayload{}, qmpErr(qmpUnavailable, nil, "could not decode snapshot cursor")
	}
	var p CursorPayload
	if err := json.Unmarshal(plain, &p); err != nil {
		return CursorPayload{}, qmpErr(qmpUnavailable, nil, "could not decode snapshot cursor")
	}
	return p, nil
}

func (s *tapServer) v1RevocationGeneration(device string, tapCfg TapConfig) string {
	if s.v1RevocationGen != nil {
		return s.v1RevocationGen(device)
	}
	// Default generation binds device enablement; custom hooks or allowlist
	// removal invalidate cursors with 403 not_authorized.
	if !tapCfg.Enabled || !tapDeviceAllowed(tapCfg.Devices, device) {
		return "revoked"
	}
	return "v1"
}

func (s *tapServer) v1ResolveStateDir() string {
	if s.v1StateDir != "" {
		return s.v1StateDir
	}
	return stateDir()
}

func (s *tapServer) v1ResolveLineage() (string, error) {
	if s.v1Lineage != "" {
		return s.v1Lineage, nil
	}
	return WorkInstallationLineage(s.v1ResolveStateDir())
}

func (s *tapServer) v1ResolveInboxURL() string {
	cand := strings.TrimSpace(s.v1Inbox)
	if cand == "" && strings.TrimSpace(s.base) != "" {
		cand = strings.TrimRight(strings.TrimSpace(s.base), "/") + "/inbox"
	}
	if cand == "" || validateWorkInboxURL(cand) != nil {
		return ""
	}
	return cand
}

func (s *tapServer) v1WorkRunOptions(now time.Time) WorkRunOptions {
	return WorkRunOptions{
		StateDir:            s.v1ResolveStateDir(),
		Now:                 now.UTC(),
		InstallationLineage: s.v1Lineage,
		Projection:          WorkProjectionMinimal,
		InboxURL:            s.v1ResolveInboxURL(),
		Diagnostic:          false,
	}
}

func (s *tapServer) v1PollInterval() time.Duration {
	if s.v1WaitPoll > 0 && s.v1WaitPoll <= tapV1MaxSSETick {
		return s.v1WaitPoll
	}
	return tapV1DefaultWaitPoll
}

func (s *tapServer) v1SSEInterval() time.Duration {
	if s.v1SSETick > 0 {
		if s.v1SSETick > tapV1MaxSSETick {
			return tapV1MaxSSETick
		}
		return s.v1SSETick
	}
	return tapV1DefaultSSETick
}

// ---------------------------------------------------------------------------
// Wire encoding & error sanitization

func writeTapV1Headers(w http.ResponseWriter, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func writeTapV1JSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "could not encode response"))
		return
	}
	writeTapV1Headers(w, "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func sanitizeTapV1Error(qe *qmpError) *qmpError {
	if qe == nil {
		return qmpErr(qmpUnavailable, nil, "service unavailable")
	}
	msg, _ := scrubV1String(qe.Message)
	clean := &qmpError{
		Code:      qe.Code,
		Message:   msg,
		Retryable: qe.Retryable,
	}
	if len(qe.Details) > 0 {
		details := make(map[string]any, len(qe.Details))
		for k, v := range qe.Details {
			if tapV1ForbiddenDataKeys[strings.ToLower(k)] || k == "file" || k == "line" {
				continue
			}
			sv, _ := scrubV1JSONValue(k, v)
			details[k] = sv
		}
		if len(details) > 0 {
			clean.Details = details
		}
	}
	return clean
}

func writeTapV1QMPError(w http.ResponseWriter, qe *qmpError) {
	clean := sanitizeTapV1Error(qe)
	writeTapV1JSON(w, clean.HTTPStatus(), qmpErrorEnvelope{V: qmpVersion, Error: clean})
}

func writeTapV1Error(w http.ResponseWriter, err error) {
	if _, ok := IsWorkCorruptRecord(err); ok {
		// Never expose corrupt_count, file paths, or foreign run IDs on /v1/*.
		writeTapV1QMPError(w, qmpErr(qmpUnavailable, map[string]any{
			"code": WorkUncertaintyCorruptRecord,
		}, "backing store contains corrupt records"))
		return
	}
	if qe, ok := asQMPError(err); ok {
		writeTapV1QMPError(w, qe)
		return
	}
	writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "backing store unavailable"))
}

func writeTapV1MethodNotAllowed(w http.ResponseWriter) {
	w.Header().Set("Allow", http.MethodGet)
	qe := &qmpError{
		Code:      qmpInvalidRequest,
		Message:   "this /v1 endpoint is read-only (GET only)",
		Retryable: false,
	}
	writeTapV1JSON(w, http.StatusMethodNotAllowed, qmpErrorEnvelope{V: qmpVersion, Error: qe})
}

// ---------------------------------------------------------------------------
// Top-level /v1/* dispatcher

func (s *tapServer) handleV1(w http.ResponseWriter, r *http.Request) {
	// Mandatory auth check FIRST on every /v1/* path and method, before any
	// syntax check, route lookup, or storage read.
	ident, tapCfg, ok := s.requireV1Auth(w, r)
	if !ok {
		return
	}

	path := r.URL.Path
	hasEncodedSlash := strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f")

	switch {
	case path == "/v1/runs":
		if r.Method != http.MethodGet {
			writeTapV1MethodNotAllowed(w)
			return
		}
		s.handleV1RunList(w, r, ident, tapCfg)

	case strings.HasPrefix(path, "/v1/runs/"):
		rest := strings.TrimPrefix(path, "/v1/runs/")
		if rest == "" || hasEncodedSlash {
			writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
			return
		}
		if strings.Contains(rest, "/") {
			// The run write routes (POST /v1/runs/{id}/cancel) are retired.
			writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
			return
		}
		if r.Method != http.MethodGet {
			writeTapV1MethodNotAllowed(w)
			return
		}
		s.handleV1RunGet(w, r, rest, ident, tapCfg)

	case path == "/v1/events":
		if r.Method != http.MethodGet {
			writeTapV1MethodNotAllowed(w)
			return
		}
		s.handleV1Events(w, r, ident, tapCfg)

	case path == "/v1/decisions":
		if r.Method != http.MethodGet {
			writeTapV1MethodNotAllowed(w)
			return
		}
		s.handleV1DecisionList(w, r, ident, tapCfg)

	case strings.HasPrefix(path, "/v1/decisions/"):
		rest := strings.TrimPrefix(path, "/v1/decisions/")
		if rest == "" || hasEncodedSlash {
			writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
			return
		}
		if strings.Contains(rest, "/") {
			// The decision write routes (POST /v1/decisions/{id}/confirm and
			// /answer) are retired.
			writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
			return
		}
		if r.Method != http.MethodGet {
			writeTapV1MethodNotAllowed(w)
			return
		}
		s.handleV1DecisionGet(w, r, rest, ident, tapCfg)

	case path == "/v1/signals":
		if r.Method != http.MethodGet {
			writeTapV1MethodNotAllowed(w)
			return
		}
		s.handleV1SignalList(w, r, ident, tapCfg)

	case path == "/v1/leases":
		if r.Method != http.MethodGet {
			writeTapV1MethodNotAllowed(w)
			return
		}
		s.handleV1LeaseList(w, r, ident, tapCfg)

	case path == "/v1/obligations":
		if r.Method != http.MethodGet {
			writeTapV1MethodNotAllowed(w)
			return
		}
		s.handleV1ObligationList(w, r, ident, tapCfg)

	default:
		writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
	}
}

// ---------------------------------------------------------------------------
// Strict query parsing

func parseTapV1Query(rawQuery string, allowed ...string) (map[string]string, error) {
	out := make(map[string]string, len(allowed))
	if rawQuery == "" {
		return out, nil
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "query"}, "malformed query string")
	}
	allowSet := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		allowSet[k] = true
	}
	if allowSet[compatTaskKey] {
		allowSet[taskKey] = true // the new name for the task filter (issue 434, B1)
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !allowSet[k] {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": k, "reason": "unknown_parameter"},
				"unsupported query parameter %q", k)
		}
		if len(vals[k]) > 1 {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": k, "reason": "duplicate_parameter"},
				"duplicate query parameter %q", k)
		}
		out[k] = vals[k][0]
	}
	if v, ok := out[taskKey]; ok && allowSet[compatTaskKey] {
		out[compatTaskKey] = v // the new name wins
		delete(out, taskKey)
	}
	return out, nil
}

func parseTapV1Limit(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return tapV1DefaultLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > tapV1MaxLimit {
		return 0, qmpErr(qmpInvalidRequest, map[string]any{"field": "limit", "max": tapV1MaxLimit},
			"limit must be an integer between 1 and %d", tapV1MaxLimit)
	}
	return n, nil
}

func parseTapV1Wait(raw string) (time.Duration, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false, nil
	}
	d, err := parseWatchDuration(raw)
	if err != nil || d <= 0 || d > tapV1MaxWait {
		return 0, false, qmpErr(qmpInvalidRequest, map[string]any{"field": "wait", "max": tapV1MaxWait.String()},
			"wait must be a positive duration <= %s", tapV1MaxWait)
	}
	return d, true, nil
}

func parseTapV1Bool(field, raw string) (bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false, nil
	}
	switch strings.ToLower(raw) {
	case "true", "1":
		return true, nil
	case "false", "0":
		return false, nil
	default:
		return false, qmpErr(qmpInvalidRequest, map[string]any{"field": field},
			"%s must be true or false", field)
	}
}

func parseTapV1TaskFilter(raw string) (string, error) {
	b := strings.TrimSpace(raw)
	if b == "" {
		return "", nil
	}
	if !taskName.MatchString(b) {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": compatTaskKey}, "invalid task id")
	}
	return b, nil
}

// ---------------------------------------------------------------------------
// Confidential cur1.* cursor helpers (strictly inert, separate from tap/secret)

func (s *tapServer) v1CursorKeys() (primary, fallback []byte, err error) {
	diskKey, kerr := loadEventCursorKey()
	if kerr == nil {
		return diskKey, s.v1CursorKey, nil
	}
	if errors.Is(kerr, fs.ErrNotExist) {
		if len(s.v1CursorKey) != cursorKeyBytes {
			return nil, nil, qmpErr(qmpUnavailable, nil, "cursor encryption key unavailable")
		}
		return s.v1CursorKey, nil, nil
	}
	return nil, nil, qmpErr(qmpUnavailable, nil, "cursor key unreadable")
}

func (s *tapServer) v1CursorScope(ident tapIdentity, tapCfg TapConfig, streamKind, sortKey, filterHash string) CursorScope {
	return CursorScope{
		PrincipalID:   "device:" + strings.ToLower(nodeShortName(ident.Device)),
		RevocationGen: s.v1RevocationGeneration(ident.Device, tapCfg),
		Projection:    string(WorkProjectionMinimal),
		StreamKind:    streamKind,
		Sort:          sortKey,
		FilterHash:    filterHash,
	}
}

func tapV1QMPCode(err error) qmpCode {
	if qe, ok := asQMPError(err); ok {
		return qe.Code
	}
	return ""
}

func (s *tapServer) openTapV1Cursor(token string, scope CursorScope, bounds EventCursorBounds, now time.Time) (CursorPayload, error) {
	primary, fallback, err := s.v1CursorKeys()
	if err != nil {
		return CursorPayload{}, err
	}
	p, oerr := openEventCursor(primary, token, scope, bounds, now)
	if oerr != nil && tapV1QMPCode(oerr) == qmpCursorInvalid && len(fallback) == cursorKeyBytes {
		if fp, ferr := openEventCursor(fallback, token, scope, bounds, now); ferr == nil {
			return fp, nil
		} else if tapV1QMPCode(ferr) != qmpCursorInvalid {
			return CursorPayload{}, ferr
		}
	}
	return p, oerr
}

func (s *tapServer) sealTapV1Cursor(scope CursorScope, bounds EventCursorBounds, lastPos int64, lastKey string, now time.Time) (string, time.Time, error) {
	primary, _, err := s.v1CursorKeys()
	if err != nil {
		return "", time.Time{}, err
	}
	return sealEventCursor(primary, scope, bounds, lastPos, lastKey, now, cursorDefaultTTL, time.Time{})
}

func (s *tapServer) v1ListCursorBounds(lineage string) (EventCursorBounds, error) {
	snap, err := readEventLogBounds()
	if err != nil {
		return EventCursorBounds{}, qmpErr(qmpUnavailable, nil, "could not read cursor bounds")
	}
	return EventCursorBounds{
		Lineage:   lineage,
		Epoch:     snap.Meta.Epoch,
		FloorSeq:  0,
		HighWater: 0,
	}, nil
}

func v1FilterHash(pairs ...string) string {
	h := sha256.New()
	for _, p := range pairs {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ---------------------------------------------------------------------------
// Minimal-projection scrubbing (zero /tap/ URLs, host paths, credentials, counts)

func scrubV1String(s string) (string, bool) {
	if s == "" {
		return "", false
	}
	redacted := false
	out := workTapURLRE.ReplaceAllStringFunc(s, func(match string) string {
		redacted = true
		lower := strings.ToLower(match)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "/tap/") {
			return "[redacted-tap-url]"
		}
		return match[:1] + "[redacted-tap-url]"
	})
	out = workCredURLRE.ReplaceAllStringFunc(out, func(string) string {
		redacted = true
		return "[redacted-url]"
	})
	out = tapV1HostPathRE.ReplaceAllStringFunc(out, func(match string) string {
		redacted = true
		if strings.HasPrefix(strings.ToLower(match), "file://") || strings.HasPrefix(match, "/") || strings.HasPrefix(match, "~/") {
			return "[redacted-path]"
		}
		return match[:1] + "[redacted-path]"
	})
	return out, redacted
}

func scrubV1JSONValue(key string, v any) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		redacted := false
		for k, val := range x {
			if tapV1ForbiddenDataKeys[strings.ToLower(k)] {
				redacted = true
				continue
			}
			if (k == "inbox_url" || k == "review_url") && val != nil {
				if rawURL, ok := val.(string); ok {
					safe := validateSafeInboxURL(rawURL)
					if safe != rawURL {
						redacted = true
					}
					if safe == "" {
						continue
					}
					out[k] = safe
					continue
				}
			}
			sv, r := scrubV1JSONValue(k, val)
			if r {
				redacted = true
			}
			out[k] = sv
		}
		return out, redacted
	case []any:
		out := make([]any, len(x))
		redacted := false
		for i, val := range x {
			sv, r := scrubV1JSONValue(key, val)
			if r {
				redacted = true
			}
			out[i] = sv
		}
		return out, redacted
	case string:
		if key == "inbox_url" || key == "review_url" {
			safe := validateSafeInboxURL(x)
			if safe != x {
				return safe, true
			}
			return safe, false
		}
		if _, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return x, false
		}
		return scrubV1String(x)
	default:
		return v, false
	}
}

func scrubV1FieldPtr(p *string, redacted *bool) {
	if p == nil || *p == "" {
		return
	}
	if cleaned, changed := scrubV1String(*p); changed {
		*p = cleaned
		*redacted = true
	}
}

func scrubV1StringSlice(ss []string, redacted *bool) {
	for i := range ss {
		scrubV1FieldPtr(&ss[i], redacted)
	}
}

func sanitizeV1RunEnvelope(env *WorkRunEnvelope) {
	if env == nil {
		return
	}
	redacted := false
	for i := range env.Effects {
		scrubV1FieldPtr(&env.Effects[i].Target, &redacted)
		scrubV1FieldPtr(&env.Effects[i].Head, &redacted)
		if ev := env.Effects[i].Evidence; ev != nil {
			scrubV1FieldPtr(&ev.TaskStatus, &redacted)
			scrubV1FieldPtr(&ev.PRState, &redacted)
			scrubV1FieldPtr(&ev.Checks, &redacted)
			scrubV1FieldPtr(&ev.Head, &redacted)
		}
	}
	if env.Wait != nil {
		scrubV1FieldPtr(&env.Wait.Holder, &redacted)
		scrubV1FieldPtr(&env.Wait.TargetHash, &redacted)
	}
	if env.Authorization.Chooser != nil {
		scrubV1FieldPtr(&env.Authorization.Chooser.Name, &redacted)
	}
	scrubV1StringSlice(env.Authorization.Holds, &redacted)
	if env.CloseProof != nil {
		scrubV1StringSlice(env.CloseProof.MissingProof, &redacted)
	}
	if env.Result != nil {
		scrubV1FieldPtr(&env.Result.Summary, &redacted)
		scrubV1FieldPtr(&env.Result.Error, &redacted)
		scrubV1StringSlice(env.Result.Next, &redacted)
		scrubV1StringSlice(env.Result.OpenDecisions, &redacted)
		for i := range env.Result.Verified {
			scrubV1FieldPtr(&env.Result.Verified[i].Field, &redacted)
			scrubV1FieldPtr(&env.Result.Verified[i].By, &redacted)
		}
	}
	if redacted && !slices.Contains(env.Redactions, "host_paths") {
		env.Redactions = append(env.Redactions, "host_paths")
		sort.Strings(env.Redactions)
	}
}

// ---------------------------------------------------------------------------
// GET /v1/runs/{run_id} (canonical run_id ONLY; optional ?wait=<=25s)

func (s *tapServer) handleV1RunGet(w http.ResponseWriter, r *http.Request, rawID string, ident tapIdentity, tapCfg TapConfig) {
	params, err := parseTapV1Query(r.URL.RawQuery, "wait")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	waitDur, hasWait, err := parseTapV1Wait(params["wait"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	ref, err := ParseCanonicalRunID(rawID)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	if !hasWait {
		env, err := getRunByRef(ref, s.v1WorkRunOptions(s.now()))
		if err != nil {
			writeTapV1Error(w, err)
			return
		}
		sanitizeV1RunEnvelope(&env)
		writeTapV1JSON(w, http.StatusOK, env)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), waitDur)
	defer cancel()
	opts := s.v1WorkRunOptions(s.now())
	revGen := s.v1RevocationGeneration(ident.Device, tapCfg)
	env, timedOut, err := waitRunByRef(ctx, ref, opts, s.v1PollInterval(), s.v1ThrottledRecheckAuthFor(r, ident.Device, revGen))
	if err != nil {
		if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
			return
		}
		if r.Context().Err() == nil && tapV1QMPCode(err) != qmpNotAuthorized {
			if reason, ok := s.authenticateV1For(r, ident.Device, revGen); !ok {
				s.journalRefusal("", reason)
				writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, nil, "%s", reason))
				return
			}
		}
		writeTapV1Error(w, err)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	// Mandatory unthrottled auth/revocation check immediately before emitting response.
	if reason, ok := s.authenticateV1For(r, ident.Device, revGen); !ok {
		s.journalRefusal("", reason)
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, nil, "%s", reason))
		return
	}
	env.AsOf.ObservedAt = s.now().UTC()
	sanitizeV1RunEnvelope(&env)
	writeTapV1JSON(w, http.StatusOK, WorkRunWaitEnvelope{
		WorkRunEnvelope: env,
		TimedOut:        timedOut,
	})
}

// ---------------------------------------------------------------------------
// GET /v1/runs (filtered, keyset-paginated with confidential cur1.* cursor)

type TapV1RunListEnvelope struct {
	WorkRunListEnvelope
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}

func encodeV1RunKey(r WorkRunEnvelope) string {
	return strconv.FormatInt(timeValue(r.CreatedAt).UTC().UnixNano(), 10) + "|" + r.RunID
}

func decodeV1RunKey(raw string) (int64, string, bool) {
	tsStr, runID, ok := strings.Cut(raw, "|")
	if !ok || !workRunCanonicalIDRE.MatchString(runID) {
		return 0, "", false
	}
	n, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return n, runID, true
}

func runIsAfterKeyset(r WorkRunEnvelope, curNano int64, curRunID string) bool {
	rn := timeValue(r.CreatedAt).UTC().UnixNano()
	if rn != curNano {
		return rn < curNano
	}
	return r.RunID < curRunID
}

func (s *tapServer) handleV1RunList(w http.ResponseWriter, r *http.Request, ident tapIdentity, tapCfg TapConfig) {
	params, err := parseTapV1Query(r.URL.RawQuery, compatTaskKey, "state", "kind", "active", "limit", "cursor")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	task, err := parseTapV1TaskFilter(params[compatTaskKey])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	activeOnly, err := parseTapV1Bool("active", params["active"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	limit, err := parseTapV1Limit(params["limit"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	filter := WorkRunListFilter{
		Kind:       strings.TrimSpace(params["kind"]),
		State:      strings.TrimSpace(params["state"]),
		ActiveOnly: activeOnly,
		Task:       task,
		Limit:      0, // paginate after keyset cursor filtering
	}
	if err := validateWorkRunListFilter(filter); err != nil {
		writeTapV1Error(w, err)
		return
	}

	now := s.now().UTC()
	lineage, err := s.v1ResolveLineage()
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bounds, err := s.v1ListCursorBounds(lineage)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	filterHash := v1FilterHash(
		"kind="+filter.Kind,
		"state="+filter.State,
		compatTaskKV+filter.Task,
		"active="+strconv.FormatBool(filter.ActiveOnly),
	)
	scope := s.v1CursorScope(ident, tapCfg, cursorStreamRuns, "created_at_desc", filterHash)

	var (
		hasCursor bool
		curNano   int64
		curRunID  string
	)
	if curTok := strings.TrimSpace(params["cursor"]); curTok != "" {
		payload, oerr := s.openTapV1Cursor(curTok, scope, bounds, now)
		if oerr != nil {
			writeTapV1Error(w, oerr)
			return
		}
		var ok bool
		curNano, curRunID, ok = decodeV1RunKey(payload.LastKey)
		if !ok {
			writeTapV1QMPError(w, qmpErr(qmpCursorInvalid, map[string]any{"field": "cursor"},
				"cursor is malformed or invalid for runs"))
			return
		}
		hasCursor = true
	}

	listEnv, err := ListRuns(filter, s.v1WorkRunOptions(now))
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	runs := listEnv.Runs
	if hasCursor {
		filtered := make([]WorkRunEnvelope, 0, len(runs))
		for _, run := range runs {
			if runIsAfterKeyset(run, curNano, curRunID) {
				filtered = append(filtered, run)
			}
		}
		runs = filtered
	}
	hasMore := len(runs) > limit
	if hasMore {
		runs = runs[:limit]
	}
	for i := range runs {
		sanitizeV1RunEnvelope(&runs[i])
	}
	listEnv.Runs = runs
	listEnv.Redactions = collectListRedactions(runs, WorkProjectionMinimal)

	var nextCursor string
	if hasMore && len(runs) > 0 {
		tok, _, serr := s.sealTapV1Cursor(scope, bounds, 0, encodeV1RunKey(runs[len(runs)-1]), now)
		if serr != nil {
			writeTapV1Error(w, serr)
			return
		}
		nextCursor = tok
	}

	writeTapV1JSON(w, http.StatusOK, TapV1RunListEnvelope{
		WorkRunListEnvelope: listEnv,
		NextCursor:          nextCursor,
		HasMore:             hasMore,
	})
}

// ---------------------------------------------------------------------------
// GET /v1/events (confidential cur1.* poll, long-poll ?wait=, SSE wakeup hint)

type TapV1EventSubject struct {
	Task       string `json:"bead,omitempty"` // compat: phase B (#434)
	RunID      string `json:"run_id,omitempty"`
	DecisionID string `json:"decision_id,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	SignalID   string `json:"signal_id,omitempty"`
	LeaseID    string `json:"lease_id,omitempty"`
}

type TapV1Event struct {
	V        int               `json:"v"`
	EventID  string            `json:"event_id"`
	Kind     string            `json:"kind"`
	At       time.Time         `json:"at"`
	Position string            `json:"position"`
	Source   string            `json:"source"`
	Subject  TapV1EventSubject `json:"subject"`
	Data     json.RawMessage   `json:"data,omitempty"`
	Redacted bool              `json:"redacted"`
}

type TapV1EventPage struct {
	V              int          `json:"v"`
	Kind           string       `json:"kind"`
	AuthorityGrade string       `json:"authority_grade"`
	SinceCursor    string       `json:"since_cursor,omitempty"`
	NextCursor     string       `json:"next_cursor,omitempty"`
	HasMore        bool         `json:"has_more"`
	TimedOut       *bool        `json:"timed_out,omitempty"`
	AsOf           time.Time    `json:"as_of"`
	Events         []TapV1Event `json:"events"`
}

type TapV1SSEHint struct {
	V         int               `json:"v"`
	Kind      string            `json:"kind"`
	EventID   string            `json:"event_id"`
	EventKind string            `json:"event_kind"`
	At        time.Time         `json:"at"`
	Position  string            `json:"position"`
	Source    string            `json:"source"`
	Subject   TapV1EventSubject `json:"subject"`
	Redacted  bool              `json:"redacted"`
}

func acceptsSSE(accept string) bool {
	if strings.TrimSpace(accept) == "" {
		return false
	}
	for _, part := range strings.Split(accept, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		mt, params, err := mime.ParseMediaType(part)
		if err != nil {
			continue
		}
		if !strings.EqualFold(mt, "text/event-stream") {
			continue
		}
		if qStr, ok := params["q"]; ok {
			q, err := strconv.ParseFloat(qStr, 64)
			if err != nil || q <= 0 {
				continue
			}
		}
		return true
	}
	return false
}

func v1EventSource(kind string) string {
	prefix, _, _ := strings.Cut(kind, ".")
	switch prefix {
	case "decision":
		return "decision_owner"
	case "run", "job":
		return "run_owner"
	case "signal":
		return "signal_owner"
	case "lease":
		return "lease_owner"
	case "message":
		return "message_owner"
	case "notify":
		return "notify_feed"
	default:
		return "event_log"
	}
}

func v1CanonicalSubjectRun(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if workRunCanonicalIDRE.MatchString(raw) {
		return raw, false
	}
	if canon, err := CanonicalDelegationRunID(raw); err == nil {
		return canon, false
	}
	if canon, err := CanonicalJobRunID(raw); err == nil {
		return canon, false
	}
	return "", true
}

func scrubV1EventData(raw json.RawMessage) (json.RawMessage, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, true
	}
	cleaned, redacted := scrubV1JSONValue("", v)
	b, err := marshalNoEscape(cleaned)
	if err != nil {
		return nil, true
	}
	return b, redacted
}

func (s *tapServer) projectV1Event(ev ScopedEvent, scope CursorScope, bounds EventCursorBounds, now time.Time) (TapV1Event, error) {
	posBounds := bounds
	if ev.eventSeq() > posBounds.HighWater {
		posBounds.HighWater = ev.eventSeq()
	}
	pos, _, err := s.sealTapV1Cursor(scope, posBounds, ev.eventSeq(), ev.ID, now)
	if err != nil {
		return TapV1Event{}, err
	}
	redacted := strings.TrimSpace(ev.Text) != ""
	runID, runRedacted := v1CanonicalSubjectRun(ev.Subject.Run)
	if runRedacted {
		redacted = true
	}
	data, dataRedacted := scrubV1EventData(ev.Data)
	if dataRedacted {
		redacted = true
	}
	return TapV1Event{
		V:        qmpVersion,
		EventID:  ev.ID,
		Kind:     ev.Kind,
		At:       ev.At.UTC(),
		Position: pos,
		Source:   v1EventSource(ev.Kind),
		Subject: TapV1EventSubject{
			Task:       ev.Subject.Task,
			RunID:      runID,
			DecisionID: ev.Subject.Decision,
			MessageID:  ev.Subject.Message,
			SignalID:   ev.Subject.Signal,
			LeaseID:    ev.Subject.Lease,
		},
		Data:     data,
		Redacted: redacted,
	}, nil
}

func (s *tapServer) pollV1EventsOnce(req ScopedEventPollRequest) (ScopedEventPage, EventCursorBounds, error) {
	primary, fallback, err := s.v1CursorKeys()
	if err != nil {
		return ScopedEventPage{}, EventCursorBounds{}, err
	}
	req.Key = primary
	req.ReadOnly = true
	page, bounds, perr := pollEventLogScopedWithBounds(req)
	if perr != nil && strings.TrimSpace(req.Cursor) != "" && tapV1QMPCode(perr) == qmpCursorInvalid && len(fallback) == cursorKeyBytes {
		if snap, serr := readEventLogBounds(); serr == nil {
			b := EventCursorBounds{
				Lineage:   snap.Meta.Lineage,
				Epoch:     snap.Meta.Epoch,
				FloorSeq:  snap.FloorSeq,
				HighWater: snap.LatestSeq,
			}
			now := req.Now
			if now.IsZero() {
				now = s.now().UTC()
			}
			if _, ferr := openEventCursor(fallback, req.Cursor, req.Scope, b, now); ferr != nil && tapV1QMPCode(ferr) != qmpCursorInvalid {
				return ScopedEventPage{}, EventCursorBounds{}, ferr
			}
		}
	}
	return page, bounds, perr
}

func (s *tapServer) projectV1EventBatch(events []ScopedEvent, scope CursorScope, bounds EventCursorBounds, at time.Time) ([]TapV1Event, error) {
	out := make([]TapV1Event, 0, len(events))
	for _, ev := range events {
		proj, err := s.projectV1Event(ev, scope, bounds, at)
		if err != nil {
			return nil, err
		}
		out = append(out, proj)
	}
	return out, nil
}

func (s *tapServer) handleV1Events(w http.ResponseWriter, r *http.Request, ident tapIdentity, tapCfg TapConfig) {
	params, err := parseTapV1Query(r.URL.RawQuery, "cursor", "kinds", "audience", compatTaskKey, "limit", "wait")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	limit, err := parseTapV1Limit(params["limit"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	waitDur, hasWait, err := parseTapV1Wait(params["wait"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	filter, err := validateEventFilter(EventFilter{
		Kinds:     eventsSplitCSV(params["kinds"]),
		Audiences: eventsSplitCSV(params["audience"]),
		Task:      strings.TrimSpace(params[compatTaskKey]),
	})
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	scope := s.v1CursorScope(ident, tapCfg, cursorStreamEvents, "seq_asc", filter.filterHash())
	cursorStr := strings.TrimSpace(params["cursor"])

	if acceptsSSE(r.Header.Get("Accept")) {
		if lastID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); lastID != "" {
			cursorStr = lastID
		}
		s.handleV1EventsSSE(w, r, ident.Device, scope, filter, cursorStr, limit, waitDur, hasWait)
		return
	}
	if hasWait {
		s.handleV1EventsWait(w, r, ident.Device, scope, filter, cursorStr, limit, waitDur)
		return
	}
	s.handleV1EventsPoll(w, scope, filter, cursorStr, limit)
}

func (s *tapServer) handleV1EventsPoll(w http.ResponseWriter, scope CursorScope, filter EventFilter, cursorStr string, limit int) {
	req := ScopedEventPollRequest{
		Scope:    scope,
		Filter:   filter,
		Cursor:   cursorStr,
		Limit:    limit,
		TTL:      cursorDefaultTTL,
		Now:      s.now().UTC(),
		ReadOnly: true,
	}
	page, bounds, err := s.pollV1EventsOnce(req)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	outEvents, err := s.projectV1EventBatch(page.Events, scope, bounds, page.AsOf)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	writeTapV1JSON(w, http.StatusOK, TapV1EventPage{
		V:              qmpVersion,
		Kind:           tapV1EnvelopeKindEventPage,
		AuthorityGrade: WorkAuthorityLocalStore,
		SinceCursor:    cursorStr,
		NextCursor:     page.NextCursor,
		HasMore:        page.HasMore,
		AsOf:           page.AsOf,
		Events:         outEvents,
	})
}

func (s *tapServer) handleV1EventsWait(w http.ResponseWriter, r *http.Request, expectedDevice string, scope CursorScope, filter EventFilter, cursorStr string, limit int, waitDur time.Duration) {
	primary, _, err := s.v1CursorKeys()
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	// Pre-validate fallback cursor transitions (e.g. empty-dir cursor after log bootstrap)
	// before entering waitEventLogScoped.
	if cursorStr != "" {
		if snap, serr := readEventLogBounds(); serr == nil {
			b := EventCursorBounds{
				Lineage:   snap.Meta.Lineage,
				Epoch:     snap.Meta.Epoch,
				FloorSeq:  snap.FloorSeq,
				HighWater: snap.LatestSeq,
			}
			if _, oerr := s.openTapV1Cursor(cursorStr, scope, b, s.now().UTC()); oerr != nil {
				writeTapV1Error(w, oerr)
				return
			}
		}
	}

	req := ScopedEventPollRequest{
		Scope:      scope,
		Filter:     filter,
		Cursor:     cursorStr,
		Limit:      limit,
		FromLatest: cursorStr == "",
		TTL:        cursorDefaultTTL,
		Key:        primary,
		ReadOnly:   true,
		NowFn:      func() time.Time { return s.now().UTC() },
	}
	page, timedOut, err := waitEventLogScoped(r.Context(), req, waitDur, s.v1ThrottledRecheckAuthFor(r, expectedDevice, scope.RevocationGen))
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if tapV1QMPCode(err) != qmpNotAuthorized {
			if reason, ok := s.authenticateV1For(r, expectedDevice, scope.RevocationGen); !ok {
				s.journalRefusal("", reason)
				writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, nil, "%s", reason))
				return
			}
		}
		writeTapV1Error(w, err)
		return
	}
	if r.Context().Err() != nil {
		return
	}
	if s.v1AfterEventsWait != nil {
		s.v1AfterEventsWait()
	}
	// Mandatory unthrottled auth/revocation check immediately before emitting response.
	if reason, ok := s.authenticateV1For(r, expectedDevice, scope.RevocationGen); !ok {
		s.journalRefusal("", reason)
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, nil, "%s", reason))
		return
	}

	// Recover the exact atomic snapshot bounds and LastPos from page.NextCursor
	// (sealed by waitEventLogScoped under primary) so events appended after
	// waitEventLogScoped returns are never silently skipped.
	snapPayload, err := decodeV1CursorPayload(primary, page.NextCursor)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bounds := EventCursorBounds{
		Lineage:   snapPayload.Lineage,
		Epoch:     snapPayload.Epoch,
		HighWater: snapPayload.SnapshotHighWater,
	}
	curKey, _, err := s.v1CursorKeys()
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	nextCursor := page.NextCursor
	if !bytes.Equal(curKey, primary) {
		// Disk events/cursor.key was bootstrapped mid-wait (empty dir -> first event).
		// Re-seal at the exact snapshot position (or LastPos=0 if the wait
		// snapshot predated bootstrap), never advancing to a newer HighWater.
		if bounds.Lineage != "" {
			nextCursor, _, err = sealEventCursor(curKey, scope, bounds, snapPayload.LastPos, snapPayload.LastKey, page.AsOf, cursorDefaultTTL, time.Time{})
			if err != nil {
				writeTapV1Error(w, err)
				return
			}
		} else if snap, serr := readEventLogBounds(); serr == nil && snap.HasMeta {
			bootBounds := EventCursorBounds{
				Lineage:   snap.Meta.Lineage,
				Epoch:     snap.Meta.Epoch,
				FloorSeq:  snap.FloorSeq,
				HighWater: snap.LatestSeq,
			}
			nextCursor, _, err = sealEventCursor(curKey, scope, bootBounds, 0, "", page.AsOf, cursorDefaultTTL, time.Time{})
			if err != nil {
				writeTapV1Error(w, err)
				return
			}
		}
	}
	outEvents, err := s.projectV1EventBatch(page.Events, scope, bounds, page.AsOf)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	to := timedOut
	writeTapV1JSON(w, http.StatusOK, TapV1EventPage{
		V:              qmpVersion,
		Kind:           tapV1EnvelopeKindEventPage,
		AuthorityGrade: WorkAuthorityLocalStore,
		SinceCursor:    cursorStr,
		NextCursor:     nextCursor,
		HasMore:        page.HasMore,
		TimedOut:       &to,
		AsOf:           page.AsOf,
		Events:         outEvents,
	})
}

func (s *tapServer) emitV1SSEBatch(
	w http.ResponseWriter,
	flusher http.Flusher,
	r *http.Request,
	expectedDevice string,
	scope CursorScope,
	events []ScopedEvent,
	bounds EventCursorBounds,
	at time.Time,
	curSeq *int64,
) bool {
	for _, ev := range events {
		if reason, ok := s.authenticateV1For(r, expectedDevice, scope.RevocationGen); !ok {
			s.journalRefusal("", reason)
			return false
		}
		proj, err := s.projectV1Event(ev, scope, bounds, at)
		if err != nil {
			return false
		}
		hint := TapV1SSEHint{
			V:         qmpVersion,
			Kind:      tapV1EnvelopeKindSSEHint,
			EventID:   proj.EventID,
			EventKind: proj.Kind,
			At:        proj.At,
			Position:  proj.Position,
			Source:    proj.Source,
			Subject:   proj.Subject,
			Redacted:  proj.Redacted,
		}
		data, err := marshalNoEscape(hint)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "id: %s\nevent: wakeup\ndata: %s\n\n", proj.Position, data); err != nil {
			return false
		}
		flusher.Flush()
		*curSeq = ev.eventSeq()
	}
	return true
}

func (s *tapServer) handleV1EventsSSE(
	w http.ResponseWriter,
	r *http.Request,
	expectedDevice string,
	scope CursorScope,
	filter EventFilter,
	cursorStr string,
	limit int,
	waitDur time.Duration,
	hasWait bool,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "streaming is not supported"))
		return
	}

	now := s.now().UTC()
	initReq := ScopedEventPollRequest{
		Scope:      scope,
		Filter:     filter,
		Cursor:     cursorStr,
		Limit:      limit,
		FromLatest: cursorStr == "",
		TTL:        cursorDefaultTTL,
		Now:        now,
		ReadOnly:   true,
	}
	page, bounds, err := s.pollV1EventsOnce(initReq)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	// Track incoming cursor expiry so an expired stream cursor also terminates cleanly.
	var cursorExp time.Time
	if cursorStr != "" {
		if p, oerr := s.openTapV1Cursor(cursorStr, scope, bounds, now); oerr == nil {
			cursorExp = p.ExpiresAt
		}
	}

	// Final auth check before sending 200 SSE headers.
	if reason, ok := s.authenticateV1For(r, expectedDevice, scope.RevocationGen); !ok {
		s.journalRefusal("", reason)
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, nil, "%s", reason))
		return
	}

	writeTapV1Headers(w, "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	ctx := r.Context()
	var cancel context.CancelFunc
	if hasWait {
		ctx, cancel = context.WithTimeout(ctx, waitDur)
		defer cancel()
	}

	curSeq := bounds.HighWater
	if cursorStr != "" && len(page.Events) > 0 {
		curSeq = page.Events[len(page.Events)-1].eventSeq()
	}
	curLineage := bounds.Lineage
	curEpoch := bounds.Epoch

	drainPending := false
	if len(page.Events) > 0 {
		if !s.emitV1SSEBatch(w, flusher, r, expectedDevice, scope, page.Events, bounds, page.AsOf, &curSeq) {
			return
		}
		if page.HasMore {
			drainPending = true
		} else if bounds.HighWater > curSeq {
			curSeq = bounds.HighWater
		}
	}

	ticker := time.NewTicker(s.v1SSEInterval())
	defer ticker.Stop()
	dir := eventsDir()

	for {
		fromTick := false
		if drainPending {
			if ctx.Err() != nil {
				return
			}
		} else {
			wakeCh := eventLogWakeChanFor(ctx, dir)
			select {
			case <-ctx.Done():
				return
			case <-wakeCh:
			case <-ticker.C:
				fromTick = true
			}
		}
		drainPending = false

		// Mandatory revocation check on EVERY wake and tick (<= 5s). On failure,
		// journal TAP REFUSED:, emit zero further bytes, and close immediately.
		if reason, ok := s.authenticateV1For(r, expectedDevice, scope.RevocationGen); !ok {
			s.journalRefusal("", reason)
			return
		}
		tickNow := s.now().UTC()
		if !cursorExp.IsZero() && !tickNow.Before(cursorExp) {
			return
		}

		nextReq := ScopedEventPollRequest{
			Scope:         scope,
			Filter:        filter,
			Limit:         limit,
			TTL:           cursorDefaultTTL,
			Now:           tickNow,
			ReadOnly:      true,
			cutPinned:     true,
			cutLineage:    curLineage,
			cutEpoch:      curEpoch,
			startAfterSeq: curSeq,
		}
		nextPage, nextBounds, perr := s.pollV1EventsOnce(nextReq)
		if perr != nil {
			// Retention eviction, epoch change, or unreadable log closes stream;
			// client reconnects with Last-Event-ID and receives 410 cursor_expired.
			return
		}
		curLineage = nextBounds.Lineage
		curEpoch = nextBounds.Epoch
		if len(nextPage.Events) > 0 {
			if !s.emitV1SSEBatch(w, flusher, r, expectedDevice, scope, nextPage.Events, nextBounds, nextPage.AsOf, &curSeq) {
				return
			}
			if nextPage.HasMore {
				drainPending = true
			} else if nextBounds.HighWater > curSeq {
				curSeq = nextBounds.HighWater
			}
			continue
		}
		if nextBounds.HighWater > curSeq {
			curSeq = nextBounds.HighWater
		}
		// Emit keepalive comments ONLY on periodic wall-clock ticks (never on
		// filtered-out wakeups, so hidden-scope activity produces zero output).
		if fromTick {
			if _, werr := fmt.Fprint(w, ": keepalive\n\n"); werr != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// ---------------------------------------------------------------------------
// Read-only GET /v1/decisions and GET /v1/decisions/{id} (ZERO nonce minting)

type TapV1DecisionOption struct {
	OptionID    string `json:"option_id"`
	Number      int    `json:"number"`
	Class       *int   `json:"class,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

type TapV1DecisionEnvelope struct {
	V                          int                   `json:"v"`
	Kind                       string                `json:"kind"`
	DecisionID                 string                `json:"decision_id"`
	InstallationLineage        string                `json:"installation_lineage"`
	AuthorityGrade             string                `json:"authority_grade"`
	Provenance                 string                `json:"provenance"`
	DecisionKind               string                `json:"decision_kind"`
	State                      string                `json:"state"`
	Rev                        int                   `json:"rev"`
	Task                       string                `json:"bead"` // compat: phase B (#434)
	WaitKind                   string                `json:"wait_kind"`
	Class                      *int                  `json:"class,omitempty"`
	Critical                   bool                  `json:"critical"`
	TargetHash                 string                `json:"target_hash,omitempty"`
	AuthDigest                 string                `json:"auth_digest,omitempty"`
	ExpiresAt                  *time.Time            `json:"expires_at,omitempty"`
	PresentationNonce          string                `json:"presentation_nonce,omitempty"`
	PresentationNonceExpiresAt *time.Time            `json:"presentation_nonce_expires_at,omitempty"`
	ReviewURL                  string                `json:"review_url,omitempty"`
	AnswerableViaV1            bool                  `json:"answerable_via_v1"`
	Options                    []TapV1DecisionOption `json:"options"`
	AsOf                       WorkAsOf              `json:"as_of"`
	Redactions                 []string              `json:"redactions"`
}

type TapV1DecisionListEnvelope struct {
	V                   int                     `json:"v"`
	Kind                string                  `json:"kind"`
	InstallationLineage string                  `json:"installation_lineage"`
	AuthorityGrade      string                  `json:"authority_grade"`
	Provenance          string                  `json:"provenance"`
	Decisions           []TapV1DecisionEnvelope `json:"decisions"`
	NextCursor          string                  `json:"next_cursor,omitempty"`
	HasMore             bool                    `json:"has_more"`
	AsOf                WorkAsOf                `json:"as_of"`
	Redactions          []string                `json:"redactions"`
}

func legacyDecisionID(lineage, decisionKind, task, targetHash string) string {
	sum := sha256Hex([]byte("qm-legacy-decision-v1\x00" + lineage + "\x00" + decisionKind + "\x00" + task + "\x00" + targetHash))
	return qmpIDDecision + "-" + sum[:12]
}

func legacyObligationID(lineage, task, cmdDigest string) string {
	sum := sha256Hex([]byte("qm-legacy-obligation-v1\x00" + lineage + "\x00" + task + "\x00" + cmdDigest))
	return "obl-" + sum[:12]
}

func validTapV1DecisionState(state string) bool {
	switch state {
	case "", "open", "answered", "superseded", "expired", "withdrawn":
		return true
	default:
		return false
	}
}

// collectV1DecisionsReadOnly projects open live questions and worker approval
// prompts into minimal read-only decision envelopes without minting any tap
// links, nonces, or state writes.
func (s *tapServer) collectV1DecisionsReadOnly(lineage string, now time.Time) ([]TapV1DecisionEnvelope, error) {
	if s.inbox == nil || s.inbox.active == nil {
		return []TapV1DecisionEnvelope{}, nil
	}
	active, err := s.inbox.active()
	if err != nil {
		return nil, qmpErr(qmpUnavailable, nil, "active task state unavailable")
	}
	var st TickerState
	if s.inbox.loadState != nil {
		st = s.inbox.loadState()
	}
	byName := map[string]Agent{}
	if s.inbox.agents != nil {
		if agents, aerr := s.inbox.agents(); aerr == nil {
			for _, a := range agents {
				if a.Name != "" {
					byName[a.Name] = a
				}
			}
		}
	}

	reviewURL := s.v1ResolveInboxURL()
	redactions := []string{"host_paths", "operator_free_text", "tap_tokens"}
	asOf := WorkAsOf{
		Store:         "legacy_notes",
		Position:      nil,
		Quality:       WorkSnapshotBestEffort,
		ObservedAt:    now,
		Authoritative: false,
		Uncertainty:   nil,
	}

	out := make([]TapV1DecisionEnvelope, 0)
	for _, b := range active {
		th := threadFor(s.fullCfg, st, b, byName)
		if th.Agent != nil && th.Agent.Status == "blocked" {
			if p := s.readLivePrompt(b, th.Agent); p != nil && len(p.Options) > 0 {
				opts := make([]TapV1DecisionOption, 0, len(p.Options))
				for _, o := range p.Options {
					opts = append(opts, TapV1DecisionOption{
						OptionID: fmt.Sprintf("o%d", o.Number),
						Number:   o.Number,
					})
				}
				out = append(out, TapV1DecisionEnvelope{
					V:                   qmpVersion,
					Kind:                tapV1EnvelopeKindDecision,
					DecisionID:          legacyDecisionID(lineage, "approval_prompt", b.ID, p.Hash),
					InstallationLineage: lineage,
					AuthorityGrade:      WorkAuthorityLocalStore,
					Provenance:          tapV1ProvenanceLegacyNotes,
					DecisionKind:        "approval_prompt",
					State:               "open",
					Rev:                 1,
					Task:                b.ID,
					WaitKind:            WorkWaitApprovalRequired,
					Critical:            false,
					TargetHash:          p.Hash,
					ReviewURL:           reviewURL,
					AnswerableViaV1:     false,
					Options:             opts,
					AsOf:                asOf,
					Redactions:          slices.Clone(redactions),
				})
			}
		}

		// RUN: commands are independent human obligations (/v1/obligations), not decisions.
		if b.Status != StatusNeedsMe || answered(th) || pendingCommand(b.Notes) != "" {
			continue
		}
		dec, ok := s.projectV1QuestionDecision(b, lineage, reviewURL, asOf, redactions)
		if ok {
			out = append(out, dec)
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].DecisionID < out[j].DecisionID
	})
	return out, nil
}

func (s *tapServer) projectV1QuestionDecision(
	b Task,
	lineage, reviewURL string,
	asOf WorkAsOf,
	redactions []string,
) (TapV1DecisionEnvelope, bool) {
	q, hasLiveOpts := parseNeedsMeQuestion(b.Notes)
	card, hasCard := loadQuestionCard(b.ID)

	var (
		targetHash string
		classPtr   *int
		critical   bool
		opts       = []TapV1DecisionOption{}
	)

	switch {
	case hasLiveOpts:
		targetHash = q.Hash
		cardMatches := hasCard && (card.Hash == "" || card.Hash == q.Hash)
		var recOpt int
		if cardMatches {
			critical = card.Critical || q.isCritical()
			if card.Class != nil {
				classPtr = cloneIntPtr(card.Class)
			} else if q.ClassN >= 0 {
				classPtr = inboxIntPtr(q.ClassN)
			} else if n := extractActiveNoteClass(b.Notes); n >= 0 {
				classPtr = inboxIntPtr(n)
			}
			if card.Recommendation != nil {
				recOpt = card.Recommendation.Option
			} else if rec := q.recommendation(); rec != nil {
				recOpt = *rec
			}
		} else {
			critical = q.isCritical()
			if q.ClassN >= 0 {
				classPtr = inboxIntPtr(q.ClassN)
			} else if n := extractActiveNoteClass(b.Notes); n >= 0 {
				classPtr = inboxIntPtr(n)
			}
			if rec := q.recommendation(); rec != nil {
				recOpt = *rec
			}
		}
		cardOptClass := map[int]*int{}
		if cardMatches {
			for _, co := range card.Options {
				if co.Class != nil {
					cardOptClass[co.Number] = cloneIntPtr(co.Class)
				}
			}
		}
		for _, o := range q.Options {
			opts = append(opts, TapV1DecisionOption{
				OptionID:    fmt.Sprintf("o%d", o.Number),
				Number:      o.Number,
				Class:       cardOptClass[o.Number],
				Recommended: recOpt != 0 && recOpt == o.Number,
			})
		}

	case hasCard && (card.Hash == "" || !questionCardAnswered(b.Notes, card.Hash)):
		targetHash = card.Hash
		if targetHash == "" {
			targetHash = sha256Hex([]byte(b.ID + "\x00" + card.Question))[:8]
		}
		critical = card.Critical || extractNoteCritical(b.Notes)
		if card.Class != nil {
			classPtr = cloneIntPtr(card.Class)
		} else if _, cn := extractNoteClass(b.Notes); cn >= 0 {
			classPtr = inboxIntPtr(cn)
		}
		recOpt := 0
		if card.Recommendation != nil {
			recOpt = card.Recommendation.Option
		}
		for _, co := range card.Options {
			opts = append(opts, TapV1DecisionOption{
				OptionID:    fmt.Sprintf("o%d", co.Number),
				Number:      co.Number,
				Class:       cloneIntPtr(co.Class),
				Recommended: recOpt != 0 && recOpt == co.Number,
			})
		}

	default:
		fq, ok := parseFreeTextNeedsMeQuestion(b.Notes)
		if !ok {
			return TapV1DecisionEnvelope{}, false
		}
		targetHash = fq.Hash
		critical = fq.isCritical()
		if fq.ClassN >= 0 {
			classPtr = inboxIntPtr(fq.ClassN)
		} else if n := extractActiveNoteClass(b.Notes); n >= 0 {
			classPtr = inboxIntPtr(n)
		}
	}

	return TapV1DecisionEnvelope{
		V:                   qmpVersion,
		Kind:                tapV1EnvelopeKindDecision,
		DecisionID:          legacyDecisionID(lineage, "question", b.ID, targetHash),
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		Provenance:          tapV1ProvenanceLegacyNotes,
		DecisionKind:        "question",
		State:               "open",
		Rev:                 1,
		Task:                b.ID,
		WaitKind:            WorkWaitApprovalRequired,
		Class:               classPtr,
		Critical:            critical,
		TargetHash:          targetHash,
		ReviewURL:           reviewURL,
		AnswerableViaV1:     false,
		Options:             opts,
		AsOf:                asOf,
		Redactions:          slices.Clone(redactions),
	}, true
}

func (s *tapServer) handleV1DecisionList(w http.ResponseWriter, r *http.Request, ident tapIdentity, tapCfg TapConfig) {
	params, err := parseTapV1Query(r.URL.RawQuery, compatTaskKey, "state", "limit", "cursor")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	task, err := parseTapV1TaskFilter(params[compatTaskKey])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	state := strings.TrimSpace(params["state"])
	if !validTapV1DecisionState(state) {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "state"},
			"invalid decision state %q", state))
		return
	}
	limit, err := parseTapV1Limit(params["limit"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	now := s.now().UTC()
	lineage, err := s.v1ResolveLineage()
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bounds, err := s.v1ListCursorBounds(lineage)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	scope := s.v1CursorScope(ident, tapCfg, cursorStreamDecisions, "decision_id_asc",
		v1FilterHash(compatTaskKV+task, "state="+state))

	var afterID string
	if curTok := strings.TrimSpace(params["cursor"]); curTok != "" {
		payload, oerr := s.openTapV1Cursor(curTok, scope, bounds, now)
		if oerr != nil {
			writeTapV1Error(w, oerr)
			return
		}
		if !qmpValidID(qmpIDDecision, payload.LastKey) {
			writeTapV1QMPError(w, qmpErr(qmpCursorInvalid, map[string]any{"field": "cursor"},
				"cursor is malformed or invalid for decisions"))
			return
		}
		afterID = payload.LastKey
	}

	all, err := s.collectV1DecisionsReadOnly(lineage, now)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	filtered := make([]TapV1DecisionEnvelope, 0, len(all))
	for _, d := range all {
		if task != "" && d.Task != task {
			continue
		}
		if state != "" && d.State != state {
			continue
		}
		if afterID != "" && d.DecisionID <= afterID {
			continue
		}
		filtered = append(filtered, d)
	}

	hasMore := len(filtered) > limit
	if hasMore {
		filtered = filtered[:limit]
	}
	var nextCursor string
	if hasMore && len(filtered) > 0 {
		tok, _, serr := s.sealTapV1Cursor(scope, bounds, 0, filtered[len(filtered)-1].DecisionID, now)
		if serr != nil {
			writeTapV1Error(w, serr)
			return
		}
		nextCursor = tok
	}

	writeTapV1JSON(w, http.StatusOK, TapV1DecisionListEnvelope{
		V:                   qmpVersion,
		Kind:                tapV1EnvelopeKindDecList,
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		Provenance:          tapV1ProvenanceLegacyNotes,
		Decisions:           filtered,
		NextCursor:          nextCursor,
		HasMore:             hasMore,
		AsOf: WorkAsOf{
			Store:         "legacy_notes",
			Position:      nil,
			Quality:       WorkSnapshotBestEffort,
			ObservedAt:    now,
			Authoritative: false,
			Uncertainty:   nil,
		},
		Redactions: []string{"host_paths", "operator_free_text", "tap_tokens"},
	})
}

func (s *tapServer) handleV1DecisionGet(w http.ResponseWriter, r *http.Request, id string, ident tapIdentity, tapCfg TapConfig) {
	if _, err := parseTapV1Query(r.URL.RawQuery); err != nil {
		writeTapV1Error(w, err)
		return
	}
	if !qmpValidID(qmpIDDecision, id) {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "decision_id", "reason": "invalid_format"},
			"invalid decision_id syntax (want dec-<12 lowercase hex>)"))
		return
	}
	now := s.now().UTC()
	lineage, err := s.v1ResolveLineage()
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	all, err := s.collectV1DecisionsReadOnly(lineage, now)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	for _, d := range all {
		if d.DecisionID == id {
			writeTapV1JSON(w, http.StatusOK, d)
			return
		}
	}
	writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "decision %s not found", id))
}

// ---------------------------------------------------------------------------
// Read-only GET /v1/signals, GET /v1/leases, and GET /v1/obligations

type TapV1Signal struct {
	V         int              `json:"v"`
	ID        string           `json:"id"`
	Task      string           `json:"bead"` // compat: phase B (#434)
	Name      string           `json:"name"`
	Value     string           `json:"value"`
	Source    string           `json:"source"`
	Evidence  []signalEvidence `json:"evidence,omitempty"`
	ExpiresAt *time.Time       `json:"expires_at,omitempty"`
	At        time.Time        `json:"at"`
}

type TapV1SignalListEnvelope struct {
	V                   int           `json:"v"`
	Kind                string        `json:"kind"`
	InstallationLineage string        `json:"installation_lineage"`
	AuthorityGrade      string        `json:"authority_grade"`
	Signals             []TapV1Signal `json:"signals"`
	NextCursor          string        `json:"next_cursor,omitempty"`
	HasMore             bool          `json:"has_more"`
	AsOf                WorkAsOf      `json:"as_of"`
	Redactions          []string      `json:"redactions"`
}

func sanitizeV1SignalEvidence(in []signalEvidence) []signalEvidence {
	if len(in) == 0 {
		return nil
	}
	out := make([]signalEvidence, 0, len(in))
	for _, ev := range in {
		clean := signalEvidence{Kind: ev.Kind, SHA: ev.SHA}
		if ev.URL != "" {
			u, err := url.Parse(ev.URL)
			if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" &&
				u.User == nil && !urlHasTapToken(ev.URL, u) && !workCredURLRE.MatchString(ev.URL) {
				clean.URL = ev.URL
			}
		}
		if clean.URL != "" || clean.SHA != "" {
			out = append(out, clean)
		}
	}
	return out
}

func (s *tapServer) handleV1SignalList(w http.ResponseWriter, r *http.Request, ident tapIdentity, tapCfg TapConfig) {
	params, err := parseTapV1Query(r.URL.RawQuery, compatTaskKey, "limit", "cursor")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	task, err := parseTapV1TaskFilter(params[compatTaskKey])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	limit, err := parseTapV1Limit(params["limit"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	now := s.now().UTC()
	lineage, err := s.v1ResolveLineage()
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bounds, err := s.v1ListCursorBounds(lineage)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	scope := s.v1CursorScope(ident, tapCfg, cursorStreamSignals, "addr_asc", v1FilterHash(compatTaskKV+task))

	var (
		hasAfter  bool
		afterTask string
		afterName string
	)
	if curTok := strings.TrimSpace(params["cursor"]); curTok != "" {
		payload, oerr := s.openTapV1Cursor(curTok, scope, bounds, now)
		if oerr != nil {
			writeTapV1Error(w, oerr)
			return
		}
		b, n, perr := parseSignalAddr(payload.LastKey)
		if perr != nil {
			writeTapV1QMPError(w, qmpErr(qmpCursorInvalid, map[string]any{"field": "cursor"},
				"cursor is malformed or invalid for signals"))
			return
		}
		hasAfter = true
		afterTask = b
		afterName = n
	}

	records, err := listSignals(task)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	items := make([]TapV1Signal, 0, len(records))
	for _, rec := range records {
		if hasAfter && cmp.Or(strings.Compare(rec.Task, afterTask), strings.Compare(rec.Name, afterName)) <= 0 {
			continue
		}
		items = append(items, TapV1Signal{
			V:         rec.V,
			ID:        rec.ID,
			Task:      rec.Task,
			Name:      rec.Name,
			Value:     rec.Value,
			Source:    rec.Source,
			Evidence:  sanitizeV1SignalEvidence(rec.Evidence),
			ExpiresAt: rec.ExpiresAt,
			At:        rec.At.UTC(),
		})
	}

	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	var nextCursor string
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		tok, _, serr := s.sealTapV1Cursor(scope, bounds, 0, last.Task+"/"+last.Name, now)
		if serr != nil {
			writeTapV1Error(w, serr)
			return
		}
		nextCursor = tok
	}

	writeTapV1JSON(w, http.StatusOK, TapV1SignalListEnvelope{
		V:                   qmpVersion,
		Kind:                tapV1EnvelopeKindSigList,
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		Signals:             items,
		NextCursor:          nextCursor,
		HasMore:             hasMore,
		AsOf: WorkAsOf{
			Store:         "signals",
			Position:      nil,
			Quality:       WorkSnapshotBestEffort,
			ObservedAt:    now,
			Authoritative: false,
			Uncertainty:   nil,
		},
		Redactions: []string{"host_paths", "operator_free_text", "tap_tokens"},
	})
}

type TapV1Lease struct {
	V          int         `json:"v"`
	ID         string      `json:"id"`
	Resource   string      `json:"resource"`
	Holder     leaseHolder `json:"holder"`
	Fencing    int64       `json:"fencing"`
	State      string      `json:"state"`
	AcquiredAt time.Time   `json:"acquired_at"`
	ExpiresAt  time.Time   `json:"expires_at"`
	RenewedAt  *time.Time  `json:"renewed_at,omitempty"`
	EndedAt    *time.Time  `json:"ended_at,omitempty"`
}

type TapV1LeaseListEnvelope struct {
	V                   int          `json:"v"`
	Kind                string       `json:"kind"`
	InstallationLineage string       `json:"installation_lineage"`
	AuthorityGrade      string       `json:"authority_grade"`
	Leases              []TapV1Lease `json:"leases"`
	NextCursor          string       `json:"next_cursor,omitempty"`
	HasMore             bool         `json:"has_more"`
	AsOf                WorkAsOf     `json:"as_of"`
	Redactions          []string     `json:"redactions"`
}

func (s *tapServer) handleV1LeaseList(w http.ResponseWriter, r *http.Request, ident tapIdentity, tapCfg TapConfig) {
	params, err := parseTapV1Query(r.URL.RawQuery, "resource", compatTaskKey, "limit", "cursor")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	resource := strings.TrimSpace(params["resource"])
	if resource != "" {
		if err := checkLeaseResource(resource); err != nil {
			writeTapV1Error(w, err)
			return
		}
	}
	task, err := parseTapV1TaskFilter(params[compatTaskKey])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	limit, err := parseTapV1Limit(params["limit"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	now := s.now().UTC()
	lineage, err := s.v1ResolveLineage()
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bounds, err := s.v1ListCursorBounds(lineage)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	scope := s.v1CursorScope(ident, tapCfg, cursorStreamLeases, "resource_asc",
		v1FilterHash("resource="+resource, compatTaskKV+task))

	var afterResource string
	if curTok := strings.TrimSpace(params["cursor"]); curTok != "" {
		payload, oerr := s.openTapV1Cursor(curTok, scope, bounds, now)
		if oerr != nil {
			writeTapV1Error(w, oerr)
			return
		}
		if err := checkLeaseResource(payload.LastKey); err != nil {
			writeTapV1QMPError(w, qmpErr(qmpCursorInvalid, map[string]any{"field": "cursor"},
				"cursor is malformed or invalid for leases"))
			return
		}
		afterResource = payload.LastKey
	}

	records, err := listLeases()
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	items := make([]TapV1Lease, 0, len(records))
	rawResources := make([]string, 0, len(records))
	for _, rec := range records {
		if resource != "" && rec.Resource != resource {
			continue
		}
		if task != "" && rec.Holder.Task != task {
			continue
		}
		if afterResource != "" && rec.Resource <= afterResource {
			continue
		}
		state := rec.State
		endedAt := rec.EndedAt
		if state == leaseHeld && !rec.heldAt(now) {
			state = leaseExpired
			exp := rec.ExpiresAt.UTC()
			endedAt = &exp
		}
		cleanResource, _ := scrubV1String(rec.Resource)
		items = append(items, TapV1Lease{
			V:          rec.V,
			ID:         rec.ID,
			Resource:   cleanResource,
			Holder:     rec.Holder,
			Fencing:    rec.Fencing,
			State:      state,
			AcquiredAt: rec.AcquiredAt.UTC(),
			ExpiresAt:  rec.ExpiresAt.UTC(),
			RenewedAt:  rec.RenewedAt,
			EndedAt:    endedAt,
		})
		rawResources = append(rawResources, rec.Resource)
	}

	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
		rawResources = rawResources[:limit]
	}
	var nextCursor string
	if hasMore && len(rawResources) > 0 {
		// Seal raw rec.Resource inside the confidential AEAD cursor so valid
		// lease resources whose display name was scrubbed still paginate cleanly.
		tok, _, serr := s.sealTapV1Cursor(scope, bounds, 0, rawResources[len(rawResources)-1], now)
		if serr != nil {
			writeTapV1Error(w, serr)
			return
		}
		nextCursor = tok
	}

	writeTapV1JSON(w, http.StatusOK, TapV1LeaseListEnvelope{
		V:                   qmpVersion,
		Kind:                tapV1EnvelopeKindLeaseList,
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		Leases:              items,
		NextCursor:          nextCursor,
		HasMore:             hasMore,
		AsOf: WorkAsOf{
			Store:         "leases",
			Position:      nil,
			Quality:       WorkSnapshotBestEffort,
			ObservedAt:    now,
			Authoritative: false,
			Uncertainty:   nil,
		},
		Redactions: []string{"host_paths", "operator_free_text", "tap_tokens"},
	})
}

type TapV1Obligation struct {
	ObligationID  string `json:"obligation_id"`
	Kind          string `json:"kind"`
	State         string `json:"state"`
	Task          string `json:"bead"` // compat: phase B (#434)
	CommandDigest string `json:"command_digest"`
	Class         *int   `json:"class,omitempty"`
	Critical      bool   `json:"critical"`
	ReviewURL     string `json:"review_url,omitempty"`
}

type TapV1ObligationListEnvelope struct {
	V                   int               `json:"v"`
	Kind                string            `json:"kind"`
	InstallationLineage string            `json:"installation_lineage"`
	AuthorityGrade      string            `json:"authority_grade"`
	Provenance          string            `json:"provenance"`
	Obligations         []TapV1Obligation `json:"obligations"`
	NextCursor          string            `json:"next_cursor,omitempty"`
	HasMore             bool              `json:"has_more"`
	AsOf                WorkAsOf          `json:"as_of"`
	Redactions          []string          `json:"redactions"`
}

func (s *tapServer) handleV1ObligationList(w http.ResponseWriter, r *http.Request, ident tapIdentity, tapCfg TapConfig) {
	params, err := parseTapV1Query(r.URL.RawQuery, compatTaskKey, "limit", "cursor")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	task, err := parseTapV1TaskFilter(params[compatTaskKey])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	limit, err := parseTapV1Limit(params["limit"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	now := s.now().UTC()
	lineage, err := s.v1ResolveLineage()
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bounds, err := s.v1ListCursorBounds(lineage)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	scope := s.v1CursorScope(ident, tapCfg, cursorStreamObligations, "obligation_id_asc", v1FilterHash(compatTaskKV+task))

	var afterID string
	if curTok := strings.TrimSpace(params["cursor"]); curTok != "" {
		payload, oerr := s.openTapV1Cursor(curTok, scope, bounds, now)
		if oerr != nil {
			writeTapV1Error(w, oerr)
			return
		}
		if !strings.HasPrefix(payload.LastKey, "obl-") || len(payload.LastKey) != 16 {
			writeTapV1QMPError(w, qmpErr(qmpCursorInvalid, map[string]any{"field": "cursor"},
				"cursor is malformed or invalid for obligations"))
			return
		}
		afterID = payload.LastKey
	}

	items := make([]TapV1Obligation, 0)
	if s.inbox != nil && s.inbox.active != nil {
		active, aerr := s.inbox.active()
		if aerr != nil {
			writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "active task state unavailable"))
			return
		}
		reviewURL := s.v1ResolveInboxURL()
		for _, b := range active {
			if task != "" && b.ID != task {
				continue
			}
			cmd := pendingCommand(b.Notes)
			if cmd == "" {
				continue
			}
			cmdDigest := "sha256:" + sha256Hex([]byte(cmd))
			oblID := legacyObligationID(lineage, b.ID, cmdDigest)
			if afterID != "" && oblID <= afterID {
				continue
			}
			var classPtr *int
			if _, cn := extractNoteClass(b.Notes); cn >= 0 {
				classPtr = inboxIntPtr(cn)
			}
			items = append(items, TapV1Obligation{
				ObligationID:  oblID,
				Kind:          "human_command",
				State:         "pending",
				Task:          b.ID,
				CommandDigest: cmdDigest,
				Class:         classPtr,
				Critical:      extractNoteCritical(b.Notes),
				ReviewURL:     reviewURL,
			})
		}
		sort.Slice(items, func(i, j int) bool {
			return items[i].ObligationID < items[j].ObligationID
		})
	}

	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	var nextCursor string
	if hasMore && len(items) > 0 {
		tok, _, serr := s.sealTapV1Cursor(scope, bounds, 0, items[len(items)-1].ObligationID, now)
		if serr != nil {
			writeTapV1Error(w, serr)
			return
		}
		nextCursor = tok
	}

	writeTapV1JSON(w, http.StatusOK, TapV1ObligationListEnvelope{
		V:                   qmpVersion,
		Kind:                tapV1EnvelopeKindOblList,
		InstallationLineage: lineage,
		AuthorityGrade:      WorkAuthorityLocalStore,
		Provenance:          tapV1ProvenanceLegacyNotes,
		Obligations:         items,
		NextCursor:          nextCursor,
		HasMore:             hasMore,
		AsOf: WorkAsOf{
			Store:         "legacy_notes",
			Position:      nil,
			Quality:       WorkSnapshotBestEffort,
			ObservedAt:    now,
			Authoritative: false,
			Uncertainty:   nil,
		},
		Redactions: []string{"host_paths", "operator_free_text", "tap_tokens"},
	})
}

// v1RegisteredRoutes returns the exact /v1 route list, all read-only. The
// retired write routes (/confirm, /answer, POST /runs and
// POST /runs/{id}/cancel) are never registered.
func (s *tapServer) v1RegisteredRoutes(_ TapConfig) []string {
	return []string{
		"GET /v1/runs",
		"GET /v1/runs/{id}",
		"GET /v1/events",
		"GET /v1/decisions",
		"GET /v1/decisions/{id}",
		"GET /v1/signals",
		"GET /v1/leases",
		"GET /v1/obligations",
	}
}
