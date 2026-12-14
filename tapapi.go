package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/BurntSushi/toml"
	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitconsumer"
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
		if err := validateTapTLSAndWebAuthn(raw.Tap); err != nil {
			return TapConfig{}, err
		}
		if err := validateTapRemoteRuns(raw.Tap); err != nil {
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
	cfg.V1RemoteRunAllowedVerbs = slices.Clone(cfg.V1RemoteRunAllowedVerbs)
	if len(cfg.V1RemoteRunPolicies) > 0 {
		policies := make([]TapRemoteRunPolicy, len(cfg.V1RemoteRunPolicies))
		for i, p := range cfg.V1RemoteRunPolicies {
			p.AllowedVerbs = slices.Clone(p.AllowedVerbs)
			p.CancelTargetKinds = slices.Clone(p.CancelTargetKinds)
			p.AllowedBeads = slices.Clone(p.AllowedBeads)
			policies[i] = p
		}
		cfg.V1RemoteRunPolicies = policies
	}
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
		switch r.Method {
		case http.MethodGet:
			s.handleV1RunList(w, r, ident, tapCfg)
		case http.MethodPost:
			// In default T2a mode (V1RemoteRunsEnabled == false), POST /v1/runs
			// remains literally route-absent (405 Method Not Allowed, Allow: GET).
			if !tapCfg.V1RemoteRunsEnabled {
				writeTapV1MethodNotAllowed(w)
				return
			}
			s.handleV1RunSubmit(w, r, ident, tapCfg)
		default:
			if tapCfg.V1RemoteRunsEnabled {
				writeTapV1MethodNotAllowedAllow(w, "GET, POST")
			} else {
				writeTapV1MethodNotAllowed(w)
			}
		}

	case strings.HasPrefix(path, "/v1/runs/"):
		rest := strings.TrimPrefix(path, "/v1/runs/")
		if rest == "" || hasEncodedSlash {
			writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
			return
		}
		if strings.Contains(rest, "/") {
			// In default T2a mode (V1RemoteRunsEnabled == false),
			// POST /v1/runs/{id}/cancel remains literally unregistered (404 Not Found).
			if !tapCfg.V1RemoteRunsEnabled {
				writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
				return
			}
			id, sub, ok := strings.Cut(rest, "/")
			if !ok || id == "" || strings.Contains(sub, "/") {
				writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
				return
			}
			switch sub {
			case "cancel":
				if r.Method != http.MethodPost {
					writeTapV1MethodNotAllowedAllow(w, http.MethodPost)
					return
				}
				s.handleV1RunCancel(w, r, id, ident, tapCfg)
			default:
				writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
			}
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
			// In default T2a mode (V1DecisionAnswerEnabled == false), BOTH
			// POST /v1/decisions/{id}/confirm and POST /v1/decisions/{id}/answer
			// are literally unregistered and return 404 Not Found.
			if !tapCfg.V1DecisionAnswerEnabled {
				writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
				return
			}
			id, sub, ok := strings.Cut(rest, "/")
			if !ok || id == "" || strings.Contains(sub, "/") {
				writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
				return
			}
			switch sub {
			case "confirm":
				if r.Method != http.MethodPost {
					writeTapV1MethodNotAllowedAllow(w, http.MethodPost)
					return
				}
				s.handleV1DecisionConfirm(w, r, id, ident, tapCfg)
			case "answer":
				if r.Method != http.MethodPost {
					writeTapV1MethodNotAllowedAllow(w, http.MethodPost)
					return
				}
				s.handleV1DecisionAnswer(w, r, id, ident, tapCfg)
			default:
				writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "endpoint not found"))
			}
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

func parseTapV1BeadFilter(raw string) (string, error) {
	b := strings.TrimSpace(raw)
	if b == "" {
		return "", nil
	}
	if !beadName.MatchString(b) {
		return "", qmpErr(qmpInvalidRequest, map[string]any{"field": "bead"}, "invalid bead id")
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
			scrubV1FieldPtr(&ev.BeadStatus, &redacted)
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

	if ref.Store == WorkRunStoreAuthoritative && s.v1Authority != nil {
		s.handleV1AuthoritativeRunGet(w, r, ref, waitDur, hasWait, ident, tapCfg)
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
	params, err := parseTapV1Query(r.URL.RawQuery, "bead", "state", "kind", "active", "limit", "cursor")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bead, err := parseTapV1BeadFilter(params["bead"])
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
		Bead:       bead,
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
		"bead="+filter.Bead,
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
	Bead       string `json:"bead,omitempty"`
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
			Bead:       ev.Subject.Bead,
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
	params, err := parseTapV1Query(r.URL.RawQuery, "cursor", "kinds", "audience", "bead", "limit", "wait")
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
		Bead:      strings.TrimSpace(params["bead"]),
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
	Bead                       string                `json:"bead"`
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

func legacyDecisionID(lineage, decisionKind, bead, targetHash string) string {
	sum := sha256Hex([]byte("qm-legacy-decision-v1\x00" + lineage + "\x00" + decisionKind + "\x00" + bead + "\x00" + targetHash))
	return qmpIDDecision + "-" + sum[:12]
}

func legacyObligationID(lineage, bead, cmdDigest string) string {
	sum := sha256Hex([]byte("qm-legacy-obligation-v1\x00" + lineage + "\x00" + bead + "\x00" + cmdDigest))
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
					Bead:                b.ID,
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
	b Bead,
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
		Bead:                b.ID,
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
	params, err := parseTapV1Query(r.URL.RawQuery, "bead", "state", "limit", "cursor")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bead, err := parseTapV1BeadFilter(params["bead"])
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
		v1FilterHash("bead="+bead, "state="+state))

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
		if bead != "" && d.Bead != bead {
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
	if tapCfg.V1DecisionAnswerEnabled {
		s.handleV1DecisionGetT2b(w, r, id, ident, tapCfg)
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
	Bead      string           `json:"bead"`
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
	params, err := parseTapV1Query(r.URL.RawQuery, "bead", "limit", "cursor")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bead, err := parseTapV1BeadFilter(params["bead"])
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
	scope := s.v1CursorScope(ident, tapCfg, cursorStreamSignals, "addr_asc", v1FilterHash("bead="+bead))

	var (
		hasAfter  bool
		afterBead string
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
		afterBead = b
		afterName = n
	}

	records, err := listSignals(bead)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	items := make([]TapV1Signal, 0, len(records))
	for _, rec := range records {
		if hasAfter && cmp.Or(strings.Compare(rec.Bead, afterBead), strings.Compare(rec.Name, afterName)) <= 0 {
			continue
		}
		items = append(items, TapV1Signal{
			V:         rec.V,
			ID:        rec.ID,
			Bead:      rec.Bead,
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
		tok, _, serr := s.sealTapV1Cursor(scope, bounds, 0, last.Bead+"/"+last.Name, now)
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
	params, err := parseTapV1Query(r.URL.RawQuery, "resource", "bead", "limit", "cursor")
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
	bead, err := parseTapV1BeadFilter(params["bead"])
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
		v1FilterHash("resource="+resource, "bead="+bead))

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
		if bead != "" && rec.Holder.Bead != bead {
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
	Bead          string `json:"bead"`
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
	params, err := parseTapV1Query(r.URL.RawQuery, "bead", "limit", "cursor")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bead, err := parseTapV1BeadFilter(params["bead"])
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
	scope := s.v1CursorScope(ident, tapCfg, cursorStreamObligations, "obligation_id_asc", v1FilterHash("bead="+bead))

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
			if bead != "" && b.ID != bead {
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
				Bead:          b.ID,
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

// ---------------------------------------------------------------------------
// Opt-in T2b reconciled two-token decision confirmation & answer protocol
// (Literally route-absent in default T2a mode)

const (
	tapV1PresentationTTL        = 15 * time.Minute
	tapV1ActionConfirmTTL       = 5 * time.Minute
	tapV1PresentationPruneGrace = 15 * time.Minute
	tapV1PresentationMaxEntries = 4096
	tapV1AnswerIdemRetention    = 24 * time.Hour
	tapV1AnswerIdemMaxEntries   = 4096
)

type v1PresentationNonce struct {
	Token      string
	Lineage    string
	DecisionID string
	Rev        int
	AuthDigest string
	DeviceID   string
	IssuedAt   time.Time
	ExpiresAt  time.Time
}

type v1ChallengePresentationBinding struct {
	PresentationNonce     string
	DecisionID            string
	Rev                   int
	DeviceID              string
	PresentationExpiresAt time.Time
	ActionExpiresAt       time.Time
}

type v1T2bIdemRecord struct {
	RequestDigest     string
	AuthBindingDigest string
	PresentationNonce string
	ChallengeID       string
	ConfirmNonce      string
	Status            int
	Body              json.RawMessage
	RecordedAt        time.Time
}

type tapV1ConfirmResponse struct {
	V                          int        `json:"v"`
	Kind                       string     `json:"kind"`
	DecisionID                 string     `json:"decision_id"`
	Rev                        int        `json:"rev"`
	ChallengeID                string     `json:"challenge_id"`
	ConfirmNonce               string     `json:"confirm_nonce"`
	ActionIssuedAt             time.Time  `json:"action_issued_at"`
	ActionExpiresAt            time.Time  `json:"action_expires_at"`
	PresentationNonceExpiresAt *time.Time `json:"presentation_nonce_expires_at,omitempty"`
	ChoiceTag                  string     `json:"choice_tag"`
	OptionIDOrTextDigest       *string    `json:"option_id_or_text_digest"`
	CommentPresent             bool       `json:"comment_present"`
	CommentDigest              *string    `json:"comment_digest"`
}

func writeTapV1MethodNotAllowedAllow(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	qe := &qmpError{
		Code:      qmpInvalidRequest,
		Message:   fmt.Sprintf("method not allowed (want %s)", allow),
		Retryable: false,
	}
	writeTapV1JSON(w, http.StatusMethodNotAllowed, qmpErrorEnvelope{V: qmpVersion, Error: qe})
}

// v1RegisteredRoutes returns the exact route list registered for tapCfg.
// Used to verify literal T2a route absence of /confirm, /answer, POST /runs,
// and POST /runs/{id}/cancel.
func (s *tapServer) v1RegisteredRoutes(tapCfg TapConfig) []string {
	routes := []string{
		"GET /v1/runs",
		"GET /v1/runs/{id}",
		"GET /v1/events",
		"GET /v1/decisions",
		"GET /v1/decisions/{id}",
		"GET /v1/signals",
		"GET /v1/leases",
		"GET /v1/obligations",
	}
	if tapCfg.V1DecisionAnswerEnabled {
		routes = append(routes,
			"POST /v1/decisions/{id}/confirm",
			"POST /v1/decisions/{id}/answer",
		)
	}
	if tapCfg.V1RemoteRunsEnabled {
		routes = append(routes,
			"POST /v1/runs",
			"POST /v1/runs/{id}/cancel",
		)
	}
	return routes
}

func (s *tapServer) v1AuthoritativeDecision(ctx context.Context, id string) (*waitauthority.StateSnapshot, *waitauthority.DecisionRecord, *qmpError) {
	if s.v1Authority == nil {
		return nil, nil, qmpErr(qmpUnsupportedAuthority, map[string]any{
			"reason":             "authoritative_v2_required",
			"required_authority": WorkAuthorityV2,
		}, "T2b decision answering requires single-authority ApplyWait storage")
	}
	snap := s.v1Authority.Store().Snapshot()
	if snap == nil {
		return nil, nil, qmpErr(qmpUnavailable, nil, "authoritative decision store unavailable")
	}
	if snap.Meta.Barrier != waitauthority.BarrierActive || !snap.Meta.ContinuityProved {
		return nil, nil, qmpErrFromAuthority(waitauthority.NewStoppedBarrierError())
	}
	var best *waitauthority.DecisionRecord
	for _, d := range snap.Decisions {
		if d == nil || d.DecisionID != id {
			continue
		}
		if best == nil || d.Rev > best.Rev {
			best = d
		}
	}
	if best == nil {
		return snap, nil, qmpErr(qmpNotFound, nil, "decision %s not found", id)
	}
	return snap, best, nil
}

func (s *tapServer) handleV1DecisionGetT2b(w http.ResponseWriter, r *http.Request, id string, ident tapIdentity, _ TapConfig) {
	snap, dec, qerr := s.v1AuthoritativeDecision(r.Context(), id)
	if qerr != nil {
		writeTapV1QMPError(w, qerr)
		return
	}
	now := s.now().UTC()
	if dec.State != waitauthority.DecisionOpen {
		writeTapV1QMPError(w, qmpErr(qmpDecisionNotOpen, map[string]any{
			"decision_id": dec.DecisionID,
			"rev":         dec.Rev,
			"state":       string(dec.State),
		}, "decision %s@%d is %s, not open", dec.DecisionID, dec.Rev, dec.State))
		return
	}
	if dec.ExpiresAt != nil && !waitauthority.IsBeforeCutoff(now, *dec.ExpiresAt) {
		writeTapV1QMPError(w, qmpErr(qmpDecisionExpired, map[string]any{
			"decision_id": dec.DecisionID,
			"rev":         dec.Rev,
		}, "decision %s@%d has expired", dec.DecisionID, dec.Rev))
		return
	}

	pExp := now.Add(tapV1PresentationTTL)
	if dec.ExpiresAt != nil && dec.ExpiresAt.Before(pExp) {
		pExp = dec.ExpiresAt.UTC()
	}
	var rb [16]byte
	if _, err := rand.Read(rb[:]); err != nil {
		writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "could not mint presentation nonce"))
		return
	}
	deviceID := normalizeTapDeviceID(ident.Device)
	pToken := "pnonce-" + hex.EncodeToString(rb[:])
	rec := v1PresentationNonce{
		Token:      pToken,
		Lineage:    snap.Meta.HistoryLineage,
		DecisionID: dec.DecisionID,
		Rev:        dec.Rev,
		AuthDigest: dec.AuthDigest,
		DeviceID:   deviceID,
		IssuedAt:   now,
		ExpiresAt:  pExp,
	}
	s.v1T2bMu.Lock()
	if s.v1Presentations == nil {
		s.v1Presentations = map[string]v1PresentationNonce{}
	}
	s.pruneExpiredPresentationsLocked(now, "")
	s.v1Presentations[pToken] = rec
	s.v1T2bMu.Unlock()

	opts := []TapV1DecisionOption{}
	if dec.Terms != nil {
		for _, o := range dec.Terms.Options {
			c := int(o.ActionClass)
			isRec := dec.Terms.Recommendation != nil && dec.Terms.Recommendation.OptionID == o.OptionID
			opts = append(opts, TapV1DecisionOption{
				OptionID:    o.OptionID,
				Number:      int(o.Ordinal),
				Class:       &c,
				Recommended: isRec,
			})
		}
	}
	classVal := dec.Class
	writeTapV1JSON(w, http.StatusOK, TapV1DecisionEnvelope{
		V:                          qmpVersion,
		Kind:                       tapV1EnvelopeKindDecision,
		DecisionID:                 dec.DecisionID,
		InstallationLineage:        snap.Meta.HistoryLineage,
		AuthorityGrade:             WorkAuthorityV2,
		Provenance:                 WorkAuthorityV2,
		DecisionKind:               "decision",
		State:                      string(dec.State),
		Rev:                        dec.Rev,
		Bead:                       dec.BeadID,
		WaitKind:                   WorkWaitApprovalRequired,
		Class:                      &classVal,
		Critical:                   dec.Critical,
		AuthDigest:                 dec.AuthDigest,
		ExpiresAt:                  dec.ExpiresAt,
		PresentationNonce:          pToken,
		PresentationNonceExpiresAt: &pExp,
		ReviewURL:                  s.v1ResolveInboxURL(),
		AnswerableViaV1:            true,
		Options:                    opts,
		AsOf: WorkAsOf{
			Store:         WorkRunStoreAuthoritative,
			Position:      nil,
			Quality:       WorkQualityComplete,
			ObservedAt:    now,
			Authoritative: true,
			Uncertainty:   nil,
		},
		Redactions: []string{"host_paths", "tap_tokens"},
	})
}

func readTapV1ClosedJSONBody(r *http.Request) (map[string]any, error) {
	if r.Body == nil {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "empty_body"}, "request body is required")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, workRequestMaxBytes+1))
	if err != nil {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "invalid_json"}, "could not read request body")
	}
	if len(raw) > workRequestMaxBytes {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"reason": "request_too_large"}, "request body exceeds maximum size")
	}
	return parseStrictWorkJSONObject(raw)
}

func optionalNullableStringField(obj map[string]any, key string) (string, bool, error) {
	raw, exists := obj[key]
	if !exists || raw == nil {
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", false, qmpErr(qmpInvalidRequest, map[string]any{"field": key}, "%s must be a string", key)
	}
	return s, true, nil
}

func parseTapV1ChoiceFields(obj map[string]any) (choiceTag string, optID *string, freeText *string, optOrTextDigest *string, commentPresent bool, commentText *string, err error) {
	choiceTag, err = requireStringField(obj, "choice_tag", "")
	if err != nil {
		return "", nil, nil, nil, false, nil, err
	}
	optStr, _, err := optionalNullableStringField(obj, "option_id")
	if err != nil {
		return "", nil, nil, nil, false, nil, err
	}
	textStr, _, err := optionalNullableStringField(obj, "text")
	if err != nil {
		return "", nil, nil, nil, false, nil, err
	}
	commentRaw, hasCommentKey, err := optionalNullableStringField(obj, "comment")
	if err != nil {
		return "", nil, nil, nil, false, nil, err
	}
	commentStr := ""
	if hasCommentKey {
		commentStr = waitauthority.FormNormalizeCRLF(commentRaw)
	}

	switch choiceTag {
	case "option":
		if optStr == "" || textStr != "" || (hasCommentKey && commentStr != "") {
			return "", nil, nil, nil, false, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "choice_tag"}, "choice_tag=option requires option_id and forbids text/comment")
		}
		o := optStr
		return choiceTag, &o, nil, &o, false, nil, nil
	case "option_with_comment":
		if optStr == "" || textStr != "" || !hasCommentKey || commentStr == "" {
			return "", nil, nil, nil, false, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "choice_tag"}, "choice_tag=option_with_comment requires option_id and non-empty comment")
		}
		o := optStr
		c := commentStr
		return choiceTag, &o, nil, &o, true, &c, nil
	case "free_text":
		if optStr != "" || textStr == "" || (hasCommentKey && commentStr != "") {
			return "", nil, nil, nil, false, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "choice_tag"}, "choice_tag=free_text requires non-empty text and forbids option_id/comment")
		}
		norm := waitauthority.FormNormalizeCRLF(textStr)
		d := waitauthority.SHA256Digest([]byte(norm))
		return choiceTag, nil, &norm, &d, false, nil, nil
	default:
		return "", nil, nil, nil, false, nil, qmpErr(qmpInvalidRequest, map[string]any{
			"field":   "choice_tag",
			"allowed": []string{"option", "option_with_comment", "free_text"},
		}, "unsupported T2b choice_tag %q (RAN:, supersede, withdraw, cancel, and close are forbidden on T2b)", choiceTag)
	}
}

func (s *tapServer) pruneExpiredPresentationsLocked(now time.Time, keepToken string) {
	// Retain expired entries through a brief grace window so unrelated GET or
	// confirm calls do not prematurely convert a Tier (c) 410 nonce_expired
	// into 403 presentation_nonce_invalid, while bounding long-running memory.
	for tok, rec := range s.v1Presentations {
		if tok == keepToken {
			continue
		}
		if !waitauthority.IsBeforeCutoff(now, rec.ExpiresAt.Add(tapV1PresentationPruneGrace)) {
			delete(s.v1Presentations, tok)
		}
	}
	if len(s.v1Presentations) > tapV1PresentationMaxEntries {
		for tok, rec := range s.v1Presentations {
			if tok == keepToken {
				continue
			}
			if !waitauthority.IsBeforeCutoff(now, rec.ExpiresAt) {
				delete(s.v1Presentations, tok)
			}
		}
	}
}

func (s *tapServer) pruneExpiredChallengeMetaLocked(now time.Time, keepChallengeID string) {
	for chgID, rec := range s.v1ChallengeMeta {
		if chgID == keepChallengeID {
			continue
		}
		cutoff := rec.ActionExpiresAt
		if rec.PresentationExpiresAt.After(cutoff) {
			cutoff = rec.PresentationExpiresAt
		}
		if !waitauthority.IsBeforeCutoff(now, cutoff.Add(tapV1PresentationPruneGrace)) {
			delete(s.v1ChallengeMeta, chgID)
		}
	}
	if len(s.v1ChallengeMeta) > tapV1PresentationMaxEntries {
		for chgID, rec := range s.v1ChallengeMeta {
			if chgID == keepChallengeID {
				continue
			}
			cutoff := rec.ActionExpiresAt
			if rec.PresentationExpiresAt.After(cutoff) {
				cutoff = rec.PresentationExpiresAt
			}
			if !waitauthority.IsBeforeCutoff(now, cutoff) {
				delete(s.v1ChallengeMeta, chgID)
			}
		}
	}
}

func (s *tapServer) pruneExpiredAnswerIdemLocked(now time.Time) {
	for k, rec := range s.v1AnswerIdem {
		if !rec.RecordedAt.IsZero() && !waitauthority.IsBeforeCutoff(now, rec.RecordedAt.Add(tapV1AnswerIdemRetention)) {
			delete(s.v1AnswerIdem, k)
		}
	}
	if len(s.v1AnswerIdem) <= tapV1AnswerIdemMaxEntries {
		return
	}
	type idemEntry struct {
		key        string
		recordedAt time.Time
	}
	entries := make([]idemEntry, 0, len(s.v1AnswerIdem))
	for k, rec := range s.v1AnswerIdem {
		entries = append(entries, idemEntry{key: k, recordedAt: rec.RecordedAt})
	}
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].recordedAt.Equal(entries[j].recordedAt) {
			return entries[i].recordedAt.Before(entries[j].recordedAt)
		}
		return entries[i].key < entries[j].key
	})
	excess := len(entries) - tapV1AnswerIdemMaxEntries
	for i := 0; i < excess; i++ {
		delete(s.v1AnswerIdem, entries[i].key)
	}
}

func (s *tapServer) lookupPresentationNonce(token string, now time.Time) (v1PresentationNonce, bool) {
	s.v1T2bMu.Lock()
	defer s.v1T2bMu.Unlock()
	if s.v1Presentations == nil {
		return v1PresentationNonce{}, false
	}
	s.pruneExpiredPresentationsLocked(now, token)
	rec, ok := s.v1Presentations[token]
	return rec, ok
}

func (s *tapServer) recordChallengeBinding(chgID string, binding v1ChallengePresentationBinding, now time.Time) {
	s.v1T2bMu.Lock()
	defer s.v1T2bMu.Unlock()
	if s.v1ChallengeMeta == nil {
		s.v1ChallengeMeta = map[string]v1ChallengePresentationBinding{}
	}
	s.pruneExpiredChallengeMetaLocked(now, chgID)
	s.v1ChallengeMeta[chgID] = binding
}

func (s *tapServer) lookupChallengeBinding(chgID string, now time.Time) (v1ChallengePresentationBinding, bool) {
	s.v1T2bMu.Lock()
	defer s.v1T2bMu.Unlock()
	if s.v1ChallengeMeta == nil {
		return v1ChallengePresentationBinding{}, false
	}
	s.pruneExpiredChallengeMetaLocked(now, chgID)
	rec, ok := s.v1ChallengeMeta[chgID]
	return rec, ok
}

// writeTapV1T2bRefusal enforces Tier (b) wire redaction on T2b refusals:
// non-Tier-(c) callers (shared devices and Mechanism A signed-only carriers)
// receive ONLY the generic sanitized 403 not_authorized envelope.
func writeTapV1T2bRefusal(w http.ResponseWriter, tierC bool, detailed *qmpError, internalReason string) {
	if tierC {
		writeTapV1QMPError(w, detailed)
		return
	}
	writeTapV1QMPError(w, qmpErrFromAuthority(waitauthority.GenericNotAuthorizedError(internalReason)))
}

func (s *tapServer) handleV1DecisionConfirm(w http.ResponseWriter, r *http.Request, id string, ident tapIdentity, tapCfg TapConfig) {
	if _, err := parseTapV1Query(r.URL.RawQuery); err != nil {
		writeTapV1Error(w, err)
		return
	}
	if !qmpValidID(qmpIDDecision, id) {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "decision_id", "reason": "invalid_format"},
			"invalid decision_id syntax (want dec-<12 lowercase hex>)"))
		return
	}
	if s.v1Authority == nil {
		writeTapV1QMPError(w, qmpErr(qmpUnsupportedAuthority, map[string]any{
			"reason":             "authoritative_v2_required",
			"required_authority": WorkAuthorityV2,
		}, "T2b decision confirmation requires single-authority ApplyWait storage"))
		return
	}
	obj, err := readTapV1ClosedJSONBody(r)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	// Reject forbidden non-answer operations explicitly before general unknown-field errors.
	for _, k := range []string{"disposition", "verb", "obligation_id", "successor_terms_manifest", "reason", "close_mode"} {
		if _, exists := obj[k]; exists {
			writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{
				"field":  k,
				"reason": "t2b_answer_only",
			}, "T2b endpoints accept decision answer choices only; %q is forbidden", k))
			return
		}
	}
	if err := checkAllowedObjectFields(obj, "confirm", []string{
		"v", "expect_rev", "presentation_nonce", "choice_tag", "option_id", "text", "comment", "operator_channel_id",
	}); err != nil {
		writeTapV1Error(w, err)
		return
	}
	vVal, ok := obj["v"]
	if !ok {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "v"}, `missing required "v"`))
		return
	}
	vInt, err := parseStrictJSONInt(vVal, "v")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	if err := qmpCheckVersion(vInt); err != nil {
		writeTapV1Error(w, err)
		return
	}
	revVal, ok := obj["expect_rev"]
	if !ok {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "expect_rev"}, `missing required "expect_rev"`))
		return
	}
	expectRev, err := parseStrictJSONInt(revVal, "expect_rev")
	if err != nil || expectRev < 1 {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "expect_rev"}, "expect_rev must be an integer >= 1"))
		return
	}
	pNonce, err := requireStringField(obj, "presentation_nonce", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	opChannelID, err := optionalStringField(obj, "operator_channel_id", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	choiceTag, _, _, optOrTextDigest, commentPresent, commentText, err := parseTapV1ChoiceFields(obj)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	deviceID := normalizeTapDeviceID(ident.Device)
	isExclusive := tapCfg.isExclusiveNonAgentDevice(deviceID)
	tierC := isExclusive && opChannelID == ""
	ingress := waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "tap:" + deviceID,
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: tierC,
		IngressMechanism:           waitauthority.MechTap,
		OperatorChannelID:          deviceID,
		RemoteDeviceID:             deviceID,
		RemoteTailnetWhoisMatched:  true,
		RemoteFC2SelfHostExcluded:  true,
	}
	if opChannelID != "" {
		ingress.IngressMechanism = waitauthority.MechOperatorSigner
		ingress.OperatorChannelID = opChannelID
		ingress.OperatorDiagnosticEntitled = false
	}

	// Pre-lookup shared-device enforcement: a shared remote allowlisted device
	// without Mechanism A channel selection fails BEFORE lookup (G8f-1).
	if !isExclusive && opChannelID == "" {
		_, perr := s.v1Authority.IssueChallenge(r.Context(), waitauthority.IssueChallengeRequest{
			FenceTerm:            s.v1FenceTerm,
			Ingress:              ingress,
			Scope:                waitauthority.ScopeHumanChoice,
			DecisionID:           id,
			Rev:                  expectRev,
			Disposition:          "answer",
			ChoiceTag:            choiceTag,
			OptionIDOrTextDigest: optOrTextDigest,
			CommentPresent:       commentPresent,
			CommentText:          commentText,
			DeviceID:             deviceID,
		})
		writeTapV1QMPError(w, qmpErrFromAuthority(perr))
		return
	}

	now := s.now().UTC()
	pRec, found := s.lookupPresentationNonce(pNonce, now)
	if !found || pRec.DecisionID != id || pRec.DeviceID != deviceID {
		writeTapV1T2bRefusal(w, tierC, qmpErr(qmpNotAuthorized, map[string]any{
			"operation_scope": string(waitauthority.ScopeHumanChoice),
			"reason":          "presentation_nonce_invalid",
		}, "presentation_nonce is invalid or does not match this device and decision"), "presentation_nonce_invalid")
		return
	}
	if !waitauthority.IsBeforeCutoff(now, pRec.ExpiresAt) {
		writeTapV1T2bRefusal(w, tierC, qmpErr(qmpNonceExpired, map[string]any{
			"operation_scope":               string(waitauthority.ScopeHumanChoice),
			"expired_token":                 "presentation_nonce",
			"decision_id":                   id,
			"rev":                           pRec.Rev,
			"presentation_nonce_expires_at": pRec.ExpiresAt.UTC().Format(time.RFC3339),
			"checked_at":                    now.Format(time.RFC3339),
		}, "presentation_nonce expired at %s", pRec.ExpiresAt.UTC().Format(time.RFC3339)), "presentation_nonce_expired")
		return
	}
	if pRec.Rev != expectRev {
		writeTapV1T2bRefusal(w, tierC, qmpErr(qmpDecisionRevised, map[string]any{
			"decision_id":           id,
			"expect_rev":            expectRev,
			"current_rev":           pRec.Rev,
			"authorization_changed": false,
		}, "decision %s revision mismatch (expected %d, presentation is rev %d)", id, expectRev, pRec.Rev), "presentation_nonce_rev_mismatch")
		return
	}

	pExp := pRec.ExpiresAt.UTC()
	chg, perr := s.v1Authority.IssueChallenge(r.Context(), waitauthority.IssueChallengeRequest{
		FenceTerm:             s.v1FenceTerm,
		Ingress:               ingress,
		Scope:                 waitauthority.ScopeHumanChoice,
		DecisionID:            id,
		Rev:                   expectRev,
		Disposition:           "answer",
		ChoiceTag:             choiceTag,
		OptionIDOrTextDigest:  optOrTextDigest,
		CommentPresent:        commentPresent,
		CommentText:           commentText,
		DeviceID:              deviceID,
		PresentationNonce:     pNonce,
		PresentationExpiresAt: &pExp,
	})
	if perr != nil {
		writeTapV1QMPError(w, qmpErrFromAuthority(perr))
		return
	}
	s.recordChallengeBinding(chg.ChallengeID, v1ChallengePresentationBinding{
		PresentationNonce:     pNonce,
		DecisionID:            id,
		Rev:                   expectRev,
		DeviceID:              deviceID,
		PresentationExpiresAt: pExp,
		ActionExpiresAt:       chg.ExpiresAt.UTC(),
	}, now)
	writeTapV1JSON(w, http.StatusOK, tapV1ConfirmResponse{
		V:                          qmpVersion,
		Kind:                       "decision_confirm",
		DecisionID:                 chg.DecisionID,
		Rev:                        chg.Rev,
		ChallengeID:                chg.ChallengeID,
		ConfirmNonce:               chg.Nonce,
		ActionIssuedAt:             chg.IssuedAt.UTC(),
		ActionExpiresAt:            chg.ExpiresAt.UTC(),
		PresentationNonceExpiresAt: &pExp,
		ChoiceTag:                  chg.ChoiceTag,
		OptionIDOrTextDigest:       chg.OptionOrTextDigest,
		CommentPresent:             chg.CommentPresent,
		CommentDigest:              chg.CommentDigest,
	})
}

func parseTapV1OperatorProof(raw any) (*waitauthority.OperatorProof, error) {
	if raw == nil {
		return nil, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok || obj == nil {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "operator_proof"}, "operator_proof must be a JSON object")
	}
	if err := checkAllowedObjectFields(obj, "operator_proof", []string{
		"operator_channel_id", "algorithm", "signature_base64", "signature_hex", "claimed_scope",
	}); err != nil {
		return nil, err
	}
	chID, err := requireStringField(obj, "operator_channel_id", "operator_proof")
	if err != nil {
		return nil, err
	}
	alg, err := optionalStringField(obj, "algorithm", "operator_proof")
	if err != nil {
		return nil, err
	}
	if alg == "" {
		alg = "ed25519"
	}
	sigB64, err := optionalStringField(obj, "signature_base64", "operator_proof")
	if err != nil {
		return nil, err
	}
	sigHex, err := optionalStringField(obj, "signature_hex", "operator_proof")
	if err != nil {
		return nil, err
	}
	claimedScope, err := optionalStringField(obj, "claimed_scope", "operator_proof")
	if err != nil {
		return nil, err
	}
	var sig []byte
	switch {
	case sigB64 != "" && sigHex != "":
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "operator_proof"}, "supply exactly one of signature_base64 or signature_hex")
	case sigB64 != "":
		sig, err = base64.StdEncoding.DecodeString(sigB64)
		if err != nil {
			sig, err = base64.RawURLEncoding.DecodeString(sigB64)
		}
		if err != nil {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "operator_proof.signature_base64"}, "invalid base64 signature")
		}
	case sigHex != "":
		sig, err = hex.DecodeString(sigHex)
		if err != nil {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "operator_proof.signature_hex"}, "invalid hex signature")
		}
	default:
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "operator_proof"}, "operator_proof requires signature_base64 or signature_hex")
	}
	return &waitauthority.OperatorProof{
		OperatorChannelID: chID,
		Algorithm:         alg,
		Signature:         sig,
		ClaimedScope:      waitauthority.CapabilityScope(claimedScope),
	}, nil
}

func (s *tapServer) handleV1DecisionAnswer(w http.ResponseWriter, r *http.Request, id string, ident tapIdentity, tapCfg TapConfig) {
	if _, err := parseTapV1Query(r.URL.RawQuery); err != nil {
		writeTapV1Error(w, err)
		return
	}
	if !qmpValidID(qmpIDDecision, id) {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "decision_id", "reason": "invalid_format"},
			"invalid decision_id syntax (want dec-<12 lowercase hex>)"))
		return
	}
	if s.v1Authority == nil {
		writeTapV1QMPError(w, qmpErr(qmpUnsupportedAuthority, map[string]any{
			"reason":             "authoritative_v2_required",
			"required_authority": WorkAuthorityV2,
		}, "T2b decision answering requires single-authority ApplyWait storage"))
		return
	}
	obj, err := readTapV1ClosedJSONBody(r)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	for _, k := range []string{"disposition", "verb", "obligation_id", "successor_terms_manifest", "reason", "close_mode"} {
		if _, exists := obj[k]; exists {
			writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{
				"field":  k,
				"reason": "t2b_answer_only",
			}, "T2b endpoints accept decision answer choices only; %q is forbidden", k))
			return
		}
	}
	if err := checkAllowedObjectFields(obj, "answer", []string{
		"v", "idempotency_key", "expect_rev", "presentation_nonce", "challenge_id", "confirm_nonce",
		"choice_tag", "option_id", "text", "comment", "operator_proof",
	}); err != nil {
		writeTapV1Error(w, err)
		return
	}
	vVal, ok := obj["v"]
	if !ok {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "v"}, `missing required "v"`))
		return
	}
	vInt, err := parseStrictJSONInt(vVal, "v")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	if err := qmpCheckVersion(vInt); err != nil {
		writeTapV1Error(w, err)
		return
	}
	idemKey, err := requireStringField(obj, "idempotency_key", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	idemKey, err = validateWorkClientKey("idempotency_key", idemKey, true)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	revVal, ok := obj["expect_rev"]
	if !ok {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "expect_rev"}, `missing required "expect_rev"`))
		return
	}
	expectRev, err := parseStrictJSONInt(revVal, "expect_rev")
	if err != nil || expectRev < 1 {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "expect_rev"}, "expect_rev must be an integer >= 1"))
		return
	}
	pNonce, err := requireStringField(obj, "presentation_nonce", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	chgID, err := requireStringField(obj, "challenge_id", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	confirmNonce, err := requireStringField(obj, "confirm_nonce", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	choiceTag, optID, freeText, _, commentPresent, commentText, err := parseTapV1ChoiceFields(obj)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	opProof, err := parseTapV1OperatorProof(obj["operator_proof"])
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	deviceID := normalizeTapDeviceID(ident.Device)
	isExclusive := tapCfg.isExclusiveNonAgentDevice(deviceID)
	tierC := isExclusive && opProof == nil
	ingress := waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "tap:" + deviceID,
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: tierC,
		IngressMechanism:           waitauthority.MechTap,
		OperatorChannelID:          deviceID,
		RemoteDeviceID:             deviceID,
		RemoteTailnetWhoisMatched:  true,
		RemoteFC2SelfHostExcluded:  true,
	}
	if opProof != nil {
		ingress.IngressMechanism = waitauthority.MechOperatorSigner
		ingress.OperatorChannelID = opProof.OperatorChannelID
		ingress.OperatorDiagnosticEntitled = false
	}

	// Pre-lookup shared-device enforcement (G8f-1): shared remote allowlisted
	// devices lacking Mechanism A proof fail closed at ApplyWait BEFORE any
	// protected lookup (protected_lookups == 0).
	if !isExclusive && opProof == nil {
		_, perr := s.v1Authority.CommitHumanChoice(r.Context(), waitauthority.CommitHumanChoiceRequest{
			FenceTerm:      s.v1FenceTerm,
			Ingress:        ingress,
			DecisionID:     id,
			Rev:            expectRev,
			ChallengeID:    chgID,
			ConfirmNonce:   confirmNonce,
			Disposition:    "answer",
			ChoiceTag:      choiceTag,
			OptionID:       optID,
			FreeText:       freeText,
			CommentPresent: commentPresent,
			CommentText:    commentText,
		})
		writeTapV1QMPError(w, qmpErrFromAuthority(perr))
		return
	}

	// Serialize concurrent T2b answer commits & retries so duplicate retries
	// never race into CommitHumanChoice and idempotency storage is atomic.
	s.v1AnswerCommitMu.Lock()
	defer s.v1AnswerCommitMu.Unlock()

	// Enforce live authority snapshot, active barrier, proved restore
	// continuity, monotonic time, and active FenceTerm STRICTLY BEFORE serving
	// any cached idempotency replay or conflict response (v17 §§5.4, 8.1).
	now := s.now().UTC()
	snap := s.v1Authority.Store().Snapshot()
	if snap == nil {
		writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "authoritative state snapshot unavailable"))
		return
	}
	if snap.Meta.Barrier != waitauthority.BarrierActive || !snap.Meta.ContinuityProved {
		writeTapV1QMPError(w, qmpErrFromAuthority(waitauthority.NewStoppedBarrierError()))
		return
	}
	if !snap.Meta.LastTimeHighWater.IsZero() && now.Before(snap.Meta.LastTimeHighWater) {
		writeTapV1QMPError(w, qmpErrFromAuthority(waitauthority.NewStoppedBarrierError()))
		return
	}
	if snap.Meta.FenceTerm > 0 && s.v1FenceTerm != snap.Meta.FenceTerm {
		writeTapV1QMPError(w, qmpErr(qmpInvalidTransition, map[string]any{
			"reason":             "stale_fence_term",
			"request_fence_term": s.v1FenceTerm,
			"active_fence_term":  snap.Meta.FenceTerm,
		}, "external fence term %d does not match active authority fence term %d", s.v1FenceTerm, snap.Meta.FenceTerm))
		return
	}

	lineage, _ := s.v1ResolveLineage()
	if snap.Meta.HistoryLineage != "" {
		lineage = snap.Meta.HistoryLineage
	}
	idemPrincipal := "tap:" + deviceID
	var opChannelID, proofDigest string
	if opProof != nil {
		opChannelID = opProof.OperatorChannelID
		idemPrincipal = "tap:" + deviceID + ":op:" + opChannelID
		pd, pderr := workCanonicalPayloadDigest(struct {
			OperatorChannelID string `json:"operator_channel_id"`
			Algorithm         string `json:"algorithm"`
			ClaimedScope      string `json:"claimed_scope"`
			SignatureHex      string `json:"signature_hex"`
		}{
			OperatorChannelID: opProof.OperatorChannelID,
			Algorithm:         opProof.Algorithm,
			ClaimedScope:      string(opProof.ClaimedScope),
			SignatureHex:      hex.EncodeToString(opProof.Signature),
		})
		if pderr != nil {
			writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "could not hash operator proof"))
			return
		}
		proofDigest = pd
	}
	authBindingDigest, aerr := workCanonicalPayloadDigest(struct {
		PresentationNonce string `json:"presentation_nonce"`
		ChallengeID       string `json:"challenge_id"`
		ConfirmNonce      string `json:"confirm_nonce"`
		OperatorChannelID string `json:"operator_channel_id"`
		ProofDigest       string `json:"proof_digest"`
	}{
		PresentationNonce: pNonce,
		ChallengeID:       chgID,
		ConfirmNonce:      confirmNonce,
		OperatorChannelID: opChannelID,
		ProofDigest:       proofDigest,
	})
	if aerr != nil {
		writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "could not hash request auth binding"))
		return
	}
	reqDigest, derr := workCanonicalPayloadDigest(struct {
		DecisionID        string  `json:"decision_id"`
		ExpectRev         int     `json:"expect_rev"`
		PresentationNonce string  `json:"presentation_nonce"`
		ChallengeID       string  `json:"challenge_id"`
		ConfirmNonce      string  `json:"confirm_nonce"`
		ChoiceTag         string  `json:"choice_tag"`
		OptionID          *string `json:"option_id"`
		FreeText          *string `json:"free_text"`
		CommentPresent    bool    `json:"comment_present"`
		CommentText       *string `json:"comment_text"`
		OperatorChannelID string  `json:"operator_channel_id"`
		ProofDigest       string  `json:"proof_digest"`
	}{
		DecisionID:        id,
		ExpectRev:         expectRev,
		PresentationNonce: pNonce,
		ChallengeID:       chgID,
		ConfirmNonce:      confirmNonce,
		ChoiceTag:         choiceTag,
		OptionID:          optID,
		FreeText:          freeText,
		CommentPresent:    commentPresent,
		CommentText:       commentText,
		OperatorChannelID: opChannelID,
		ProofDigest:       proofDigest,
	})
	if derr != nil {
		writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "could not hash request payload"))
		return
	}

	idemHash := waitauthority.HashIdempotencyKey(lineage, idemPrincipal, qmpFamilyDecisionAnswer, idemKey)
	s.v1T2bMu.Lock()
	s.pruneExpiredAnswerIdemLocked(now)
	existing, hasIdem := s.v1AnswerIdem[idemHash]
	s.v1T2bMu.Unlock()
	if hasIdem {
		// Replay ONLY when every field — including the exact server-minted
		// presentation_nonce, confirm_nonce, challenge_id, and (for Mechanism A)
		// the exact verified operator_proof signature — matches bit-for-bit.
		if existing.RequestDigest == reqDigest && existing.AuthBindingDigest == authBindingDigest {
			writeTapV1Headers(w, "application/json; charset=utf-8")
			w.WriteHeader(existing.Status)
			_, _ = w.Write(existing.Body)
			return
		}
		// Shared devices and Mechanism A Tier (b) carriers NEVER receive 409
		// key_conflict or cached 200 on mismatched/forged proofs or nonces.
		if !tierC {
			writeTapV1QMPError(w, qmpErrFromAuthority(waitauthority.GenericNotAuthorizedError("idempotency_conflict_or_unverified_retry")))
			return
		}
		// On exclusive Tier (c) devices, bogus nonces cannot probe idempotency keys.
		if existing.PresentationNonce != pNonce || (existing.ChallengeID == chgID && existing.ConfirmNonce != confirmNonce) {
			writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
				"operation_scope": string(waitauthority.ScopeHumanChoice),
				"reason":          "operator_proof_payload_mismatch",
			}, "presentation_nonce or confirm_nonce does not match original request"))
			return
		}
		writeTapV1QMPError(w, qmpErr(qmpKeyConflict, map[string]any{
			"family": qmpFamilyDecisionAnswer,
			"key":    idemKey,
		}, "idempotency_key %q was already used for a different decision answer request", idemKey))
		return
	}

	pRec, found := s.lookupPresentationNonce(pNonce, now)
	if !found || pRec.DecisionID != id || pRec.DeviceID != deviceID {
		writeTapV1T2bRefusal(w, tierC, qmpErr(qmpNotAuthorized, map[string]any{
			"operation_scope": string(waitauthority.ScopeHumanChoice),
			"reason":          "presentation_nonce_invalid",
		}, "presentation_nonce is invalid or does not match this device and decision"), "presentation_nonce_invalid")
		return
	}
	if pRec.Rev != expectRev {
		writeTapV1T2bRefusal(w, tierC, qmpErr(qmpDecisionRevised, map[string]any{
			"decision_id":           id,
			"expect_rev":            expectRev,
			"current_rev":           pRec.Rev,
			"authorization_changed": false,
		}, "decision %s revision mismatch (expected %d, presentation is rev %d)", id, expectRev, pRec.Rev), "presentation_nonce_rev_mismatch")
		return
	}
	chgMeta, hasChgMeta := s.lookupChallengeBinding(chgID, now)
	if !hasChgMeta || chgMeta.PresentationNonce != pNonce || chgMeta.DecisionID != id || chgMeta.Rev != expectRev || chgMeta.DeviceID != deviceID {
		writeTapV1T2bRefusal(w, tierC, qmpErr(qmpNotAuthorized, map[string]any{
			"operation_scope": string(waitauthority.ScopeHumanChoice),
			"reason":          "presentation_nonce_invalid",
		}, "presentation_nonce does not match challenge %s", chgID), "challenge_presentation_mismatch")
		return
	}

	// Enforce 15m presentation_nonce cutoff BEFORE CommitHumanChoice on BOTH
	// MechTap and MechOperatorSigner whenever the 5m action challenge itself
	// has not yet expired (ApplyWait only checks PresentationExpiresAt for
	// MechTap, so Mechanism A must enforce it pre-commit too). When the 5m
	// action challenge has already expired, delegate to ApplyWait so it reports
	// action_confirm_nonce expiry (Tier c) or sanitized 403 (Tier b) with 0 commits.
	if waitauthority.IsBeforeCutoff(now, chgMeta.ActionExpiresAt) && !waitauthority.IsBeforeCutoff(now, pRec.ExpiresAt) {
		writeTapV1T2bRefusal(w, tierC, qmpErr(qmpNonceExpired, map[string]any{
			"operation_scope":               string(waitauthority.ScopeHumanChoice),
			"expired_token":                 "presentation_nonce",
			"decision_id":                   id,
			"rev":                           expectRev,
			"presentation_nonce_expires_at": pRec.ExpiresAt.UTC().Format(time.RFC3339),
			"checked_at":                    now.Format(time.RFC3339),
		}, "presentation_nonce expired at %s", pRec.ExpiresAt.UTC().Format(time.RFC3339)), "presentation_nonce_expired")
		return
	}

	resp, perr := s.v1Authority.CommitHumanChoice(r.Context(), waitauthority.CommitHumanChoiceRequest{
		FenceTerm:      s.v1FenceTerm,
		Ingress:        ingress,
		DecisionID:     id,
		Rev:            expectRev,
		ChallengeID:    chgID,
		ConfirmNonce:   confirmNonce,
		Disposition:    "answer",
		ChoiceTag:      choiceTag,
		OptionID:       optID,
		FreeText:       freeText,
		CommentPresent: commentPresent,
		CommentText:    commentText,
		OperatorProof:  opProof,
	})
	if perr != nil {
		writeTapV1QMPError(w, qmpErrFromAuthority(perr))
		return
	}

	payload := resp.WireResponse
	if payload == nil {
		payload = resp.StoredRecord
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "could not encode answer response"))
		return
	}
	s.v1T2bMu.Lock()
	if s.v1AnswerIdem == nil {
		s.v1AnswerIdem = map[string]v1T2bIdemRecord{}
	}
	s.v1AnswerIdem[idemHash] = v1T2bIdemRecord{
		RequestDigest:     reqDigest,
		AuthBindingDigest: authBindingDigest,
		PresentationNonce: pNonce,
		ChallengeID:       chgID,
		ConfirmNonce:      confirmNonce,
		Status:            http.StatusOK,
		Body:              append([]byte(nil), buf.Bytes()...),
		RecordedAt:        now,
	}
	s.pruneExpiredAnswerIdemLocked(now)
	s.v1T2bMu.Unlock()

	writeTapV1Headers(w, "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// ---------------------------------------------------------------------------
// Opt-in T3 bounded remote Tailnet run submission & H3 object-specific cancel
// (Literally route-absent in default T2a mode behind explicit D9 config gate)

var (
	tapV1HeadSHA40RE    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	tapV1RepoSlugRE     = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
	tapV1MergePRShortRE = regexp.MustCompile(`^([A-Za-z0-9._-]+/[A-Za-z0-9._-]+)#([1-9][0-9]*)$`)
	v1T3StateStore      sync.Map // weak.Pointer[tapServer] -> *v1T3ServerState
	tapV1T3KeyLocksMu   sync.Mutex
	tapV1T3KeyLocks     = map[string]*tapV1T3KeyLockEntry{}
)

type tapV1T3KeyLockEntry struct {
	mu   sync.Mutex
	refs int
}

func validateTapV1MergeTarget(target, repo string, pr int) bool {
	if !tapV1RepoSlugRE.MatchString(repo) || pr <= 0 || strings.Contains(repo, "..") {
		return false
	}
	if m := tapV1MergePRShortRE.FindStringSubmatch(target); m != nil {
		return m[1] == repo && m[2] == strconv.Itoa(pr)
	}
	if m := workSinglePRURLRE.FindStringSubmatch(target); m != nil {
		return m[1]+"/"+m[2] == repo && m[3] == strconv.Itoa(pr)
	}
	return false
}

// tapV1HeadObserver is a trusted server-side observer that queries the live
// external head SHA for a MERGE target (never populated from remote request input).
type tapV1HeadObserver func(ctx context.Context, bead, repo string, pr int, targetID string) (string, error)

type v1T3ServerState struct {
	mu           sync.Mutex
	sinks        map[string]waitconsumer.ConditionalSink
	headObserver tapV1HeadObserver
}

func (s *tapServer) v1T3State() *v1T3ServerState {
	wp := weak.Make(s)
	if v, ok := v1T3StateStore.Load(wp); ok {
		return v.(*v1T3ServerState)
	}
	st := &v1T3ServerState{}
	actual, loaded := v1T3StateStore.LoadOrStore(wp, st)
	if !loaded {
		runtime.AddCleanup(s, func(k weak.Pointer[tapServer]) {
			v1T3StateStore.Delete(k)
		}, wp)
	}
	return actual.(*v1T3ServerState)
}

func (s *tapServer) setV1T3Sink(verb string, sink waitconsumer.ConditionalSink) {
	upper := strings.ToUpper(strings.TrimSpace(verb))
	st := s.v1T3State()
	st.mu.Lock()
	if st.sinks == nil {
		st.sinks = make(map[string]waitconsumer.ConditionalSink)
	}
	if sink == nil {
		delete(st.sinks, upper)
	} else {
		st.sinks[upper] = sink
	}
	st.mu.Unlock()
}

func (s *tapServer) setV1T3HeadObserver(obs tapV1HeadObserver) {
	st := s.v1T3State()
	st.mu.Lock()
	st.headObserver = obs
	st.mu.Unlock()
}

func (st *v1T3ServerState) sinkFor(verb string) waitconsumer.ConditionalSink {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sinks == nil {
		return nil
	}
	return st.sinks[strings.ToUpper(strings.TrimSpace(verb))]
}

func (st *v1T3ServerState) headObserverFor() tapV1HeadObserver {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.headObserver
}

// Durable hashed T3 idempotency records stored under <state>/keys/t3/<hash>.json
// via atomic write-fsync-rename so replays and key_conflict checks survive server
// restarts and never depend on ephemeral in-memory caches.
type tapV1T3KeyRecord struct {
	V             int                              `json:"v"`
	Lineage       string                           `json:"lineage"`
	PrincipalID   string                           `json:"principal_id"`
	Family        string                           `json:"family"`
	Key           string                           `json:"key"`
	RequestDigest string                           `json:"request_digest"`
	Envelope      *waitauthority.AdmissionEnvelope `json:"envelope,omitempty"`
	RunID         string                           `json:"run_id,omitempty"`
	TargetKind    string                           `json:"target_kind,omitempty"`
	TargetID      string                           `json:"target_id,omitempty"`
	SlotID        string                           `json:"slot_id,omitempty"`
	CancelID      string                           `json:"cancel_id,omitempty"`
	Disposition   string                           `json:"disposition,omitempty"`
	AcceptedAt    time.Time                        `json:"accepted_at"`
}

func tapV1T3KeysDir(stateRoot string) string {
	return filepath.Join(stateRoot, "keys", "t3")
}

func tapV1T3KeyPath(stateRoot, keyHash string) string {
	return filepath.Join(tapV1T3KeysDir(stateRoot), keyHash+".json")
}

// Durable frozen target manifests persisted under
// <state>/keys/t3/targets/<run_id>.json on admitted queued MERGE/DISPATCH
// runs so receipt-backed admission binds every frozen field (target, repo, pr,
// head_sha, method, base_ref, checked_plan_digest, role, workspace_mode,
// effect_kind, slot_id) before any headObserver or sink execution.
type tapV1T3TargetManifest struct {
	V                 int    `json:"v"`
	Lineage           string `json:"lineage"`
	RunID             string `json:"run_id"`
	Verb              string `json:"verb"`
	EffectKind        string `json:"effect_kind"`
	Bead              string `json:"bead"`
	BeadIncarnation   int    `json:"bead_incarnation"`
	SlotID            string `json:"slot_id,omitempty"`
	Target            string `json:"target"`
	Repo              string `json:"repo,omitempty"`
	PRNumber          int    `json:"pr,omitempty"`
	HeadSHA           string `json:"head_sha,omitempty"`
	MergeMethod       string `json:"method,omitempty"`
	BaseRef           string `json:"base_ref,omitempty"`
	CheckedPlanDigest string `json:"checked_plan_digest,omitempty"`
	Role              string `json:"role,omitempty"`
	WorkspaceMode     string `json:"workspace_mode,omitempty"`
}

func tapV1T3TargetsDir(stateRoot string) string {
	return filepath.Join(tapV1T3KeysDir(stateRoot), "targets")
}

func tapV1T3TargetPath(stateRoot, runID string) string {
	return filepath.Join(tapV1T3TargetsDir(stateRoot), runID+".json")
}

func withTapV1T3MemLock(lockKey string, fn func()) {
	tapV1T3KeyLocksMu.Lock()
	entry := tapV1T3KeyLocks[lockKey]
	if entry == nil {
		entry = &tapV1T3KeyLockEntry{}
		tapV1T3KeyLocks[lockKey] = entry
	}
	entry.refs++
	tapV1T3KeyLocksMu.Unlock()

	entry.mu.Lock()
	defer func() {
		entry.mu.Unlock()
		tapV1T3KeyLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 && tapV1T3KeyLocks[lockKey] == entry {
			delete(tapV1T3KeyLocks, lockKey)
		}
		tapV1T3KeyLocksMu.Unlock()
	}()
	fn()
}

// withTapV1T3KeyMemLock serializes in-process concurrent requests sharing the
// exact scoped idempotency hash without holding any server-wide lock across I/O
// and without creating files on refused requests.
func withTapV1T3KeyMemLock(stateRoot, keyHash string, fn func()) {
	withTapV1T3MemLock(filepath.Join(tapV1T3KeysDir(stateRoot), keyHash+".lock"), fn)
}

// withTapV1T3RunCancelMemLock serializes concurrent H3 cancellations targeting
// the same runID so a target_kind=run cancel advancing tr.CancelGen cannot race
// past a sibling effect_slot/pending_submission/message_delivery cancel's
// pre-tx expected_stamp check. Lock hierarchy is strictly run-cancel -> key.
func withTapV1T3RunCancelMemLock(stateRoot, runID string, fn func()) {
	withTapV1T3MemLock(filepath.Join(tapV1T3TargetsDir(stateRoot), runID+".cancel.lock"), fn)
}

func tapV1T3TargetExists(stateRoot, runID string) (bool, error) {
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return false, err
	} else if pg {
		srec, gerr := rt.runs.GetIdempotencyKey(context.Background(), "t3-target", runID)
		if gerr != nil {
			return false, gerr
		}
		return srec != nil, nil
	}
	_, err := os.Stat(tapV1T3TargetPath(stateRoot, runID))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func readTapV1T3TargetManifest(stateRoot, lineage, runID string) (*tapV1T3TargetManifest, error) {
	if !waitauthority.ValidateRunID(runID) {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "target_run_id"}, "invalid canonical run_id %q", runID)
	}
	var b []byte
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return nil, qmpErr(qmpUnavailable, map[string]any{"reason": "target_manifest_unreadable"}, "frozen target manifest could not be read")
	} else if pg {
		srec, gerr := rt.runs.GetIdempotencyKey(context.Background(), "t3-target", runID)
		if gerr != nil {
			return nil, qmpErr(qmpUnavailable, map[string]any{"reason": "target_manifest_unreadable"}, "frozen target manifest could not be read")
		}
		if srec == nil {
			return nil, nil
		}
		b = srec.Result
	} else {
		var rerr error
		b, rerr = os.ReadFile(tapV1T3TargetPath(stateRoot, runID))
		if errors.Is(rerr, fs.ErrNotExist) {
			return nil, nil
		}
		if rerr != nil {
			return nil, qmpErr(qmpUnavailable, map[string]any{"reason": "target_manifest_unreadable"}, "frozen target manifest could not be read")
		}
	}
	var rec tapV1T3TargetManifest
	if json.Unmarshal(b, &rec) != nil ||
		rec.V != qmpVersion ||
		rec.Lineage != lineage ||
		rec.RunID != runID ||
		rec.Verb == "" ||
		rec.EffectKind == "" ||
		rec.Target == "" {
		return nil, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "frozen target manifest for %s is corrupt", runID)
	}
	return &rec, nil
}

func writeTapV1T3TargetManifest(stateRoot string, rec tapV1T3TargetManifest) error {
	if !waitauthority.ValidateRunID(rec.RunID) {
		return qmpErr(qmpInvalidRequest, map[string]any{"field": "run_id"}, "invalid canonical run_id %q", rec.RunID)
	}
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return err
	} else if pg {
		b, merr := json.MarshalIndent(rec, "", "  ")
		if merr != nil {
			return merr
		}
		return rt.runs.PutIdempotencyKey(context.Background(), store.IdempotencyKeyRecord{
			V:             rec.V,
			Family:        "t3-target",
			Key:           rec.RunID,
			RequestDigest: sha256Hex(b),
			ID:            rec.RunID,
			State:         store.IdempotencyKeyDone,
			Result:        json.RawMessage(b),
		})
	}
	dir := tapV1T3TargetsDir(stateRoot)
	lockPath := filepath.Join(dir, rec.RunID+".lock")
	return withFlock(dir, lockPath, func() error {
		b, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			return err
		}
		return writeAtomicPrivate(tapV1T3TargetPath(stateRoot, rec.RunID), append(b, '\n'))
	})
}

func readTapV1T3KeyRecord(stateRoot, keyHash, lineage, principalID, family, key string) (*tapV1T3KeyRecord, error) {
	var b []byte
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return nil, qmpErr(qmpUnavailable, map[string]any{"reason": "key_store_unreadable"}, "idempotency record could not be read")
	} else if pg {
		srec, gerr := rt.runs.GetIdempotencyKey(context.Background(), "t3", keyHash)
		if gerr != nil {
			return nil, qmpErr(qmpUnavailable, map[string]any{"reason": "key_store_unreadable"}, "idempotency record could not be read")
		}
		if srec == nil {
			return nil, nil
		}
		b = srec.Result
	} else {
		var rerr error
		b, rerr = os.ReadFile(tapV1T3KeyPath(stateRoot, keyHash))
		if errors.Is(rerr, fs.ErrNotExist) {
			return nil, nil
		}
		if rerr != nil {
			return nil, qmpErr(qmpUnavailable, map[string]any{"reason": "key_store_unreadable"}, "idempotency record could not be read")
		}
	}
	var rec tapV1T3KeyRecord
	if json.Unmarshal(b, &rec) != nil ||
		rec.V != qmpVersion ||
		rec.Lineage != lineage ||
		rec.PrincipalID != principalID ||
		rec.Family != family ||
		rec.Key != key ||
		rec.RequestDigest == "" {
		return nil, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "idempotency record for key %q is corrupt", key)
	}
	if family == WorkOpRunSubmit && rec.Envelope == nil {
		return nil, qmpErr(qmpUnavailable, map[string]any{"reason": WorkUncertaintyCorruptRecord}, "idempotency record for key %q is missing its admission envelope", key)
	}
	return &rec, nil
}

func writeTapV1T3KeyRecord(stateRoot, keyHash string, rec tapV1T3KeyRecord) error {
	if rt, pg, err := openWorkRuntimePG(stateRoot); err != nil {
		return err
	} else if pg {
		b, merr := json.MarshalIndent(rec, "", "  ")
		if merr != nil {
			return merr
		}
		return rt.runs.PutIdempotencyKey(context.Background(), store.IdempotencyKeyRecord{
			V:             rec.V,
			Family:        "t3",
			Key:           keyHash,
			RequestDigest: rec.RequestDigest,
			ID:            keyHash,
			State:         store.IdempotencyKeyDone,
			Result:        json.RawMessage(b),
			CreatedAt:     rec.AcceptedAt,
		})
	}
	dir := tapV1T3KeysDir(stateRoot)
	lockPath := filepath.Join(dir, keyHash+".lock")
	return withFlock(dir, lockPath, func() error {
		b, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			return err
		}
		return writeAtomicPrivate(tapV1T3KeyPath(stateRoot, keyHash), append(b, '\n'))
	})
}

type tapServerAuthorityClock struct {
	now func() time.Time
}

func (c tapServerAuthorityClock) Now() (time.Time, bool) {
	if c.now != nil {
		return c.now().UTC(), true
	}
	return time.Now().UTC(), true
}

func v1T3PrincipalID(deviceID string) string {
	return "t3:" + normalizeTapDeviceID(deviceID)
}

func v1T3AuthorityIngress(principalID string) waitauthority.IngressContext {
	return waitauthority.IngressContext{
		Authenticated:  true,
		PrincipalID:    principalID,
		LookupEntitled: true,
	}
}

func canonicalT3RequestDigest(payload map[string]any) (string, error) {
	canon, err := waitauthority.CanonicalJSONUTF8(payload)
	if err != nil {
		if qe, ok := asQMPError(err); ok {
			return "", qe
		}
		return "", qmpErr(qmpInvalidRequest, nil, "could not canonicalize request: %v", err)
	}
	return waitauthority.SHA256Digest(canon), nil
}

// requireV1T3Auth enforces pre-lookup Tailnet exclusive non-agent custody,
// explicit per-device T3 policy membership, and live revocation status BEFORE
// any request body decoding or protected storage lookup.
func (s *tapServer) requireV1T3Auth(w http.ResponseWriter, ident tapIdentity, tapCfg TapConfig, op string) (TapRemoteRunPolicy, string, bool) {
	deviceID := normalizeTapDeviceID(ident.Device)
	revGen := strings.TrimSpace(s.v1RevocationGeneration(ident.Device, tapCfg))
	if revGen == "" || strings.EqualFold(revGen, "revoked") {
		s.journalRefusal("", fmt.Sprintf("revoked device %q denied on %s", deviceID, op))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "device_revoked",
		}, "device authorization has been revoked"))
		return TapRemoteRunPolicy{}, "", false
	}
	if !tapCfg.isExclusiveNonAgentDevice(deviceID) {
		s.journalRefusal("", fmt.Sprintf("shared remote device %q denied on %s", deviceID, op))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "shared_device_not_permitted",
		}, "remote run operations require an exclusive non-agent operator device"))
		return TapRemoteRunPolicy{}, "", false
	}
	policy, ok := tapCfg.v1RemoteRunPolicy(deviceID)
	if !ok {
		s.journalRefusal("", fmt.Sprintf("device %q lacks T3 remote run policy for %s", deviceID, op))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "device_rights_ceiling_exceeded",
		}, "device is not authorized for remote run operations"))
		return TapRemoteRunPolicy{}, "", false
	}
	return policy, v1T3PrincipalID(deviceID), true
}

func (s *tapServer) checkV1T3AuthorityReady(now time.Time) (*waitauthority.StateSnapshot, *qmpError) {
	if s.v1Authority == nil {
		return nil, qmpErr(qmpUnsupportedAuthority, map[string]any{
			"reason":             "authoritative_v2_required",
			"required_authority": WorkAuthorityV2,
		}, "remote run operations require single-authority ApplyWait storage")
	}
	snap := s.v1Authority.Store().Snapshot()
	if snap == nil {
		return nil, qmpErr(qmpUnavailable, nil, "authoritative state snapshot unavailable")
	}
	if snap.Meta.Barrier != waitauthority.BarrierActive || !snap.Meta.ContinuityProved {
		return nil, qmpErrFromAuthority(waitauthority.NewStoppedBarrierError())
	}
	if !snap.Meta.LastTimeHighWater.IsZero() && now.Before(snap.Meta.LastTimeHighWater) {
		return nil, qmpErrFromAuthority(waitauthority.NewStoppedBarrierError())
	}
	if snap.Meta.FenceTerm > 0 && s.v1FenceTerm != snap.Meta.FenceTerm {
		return nil, qmpErr(qmpInvalidTransition, map[string]any{
			"reason": "stale_fence_term",
		}, "stale authority fence term")
	}
	return snap, nil
}

// handleV1AuthoritativeRunGet projects a single run-a-* from ApplyWait
// read-only under WorkProjectionMinimal when s.v1Authority is wired.
func (s *tapServer) handleV1AuthoritativeRunGet(w http.ResponseWriter, r *http.Request, ref WorkRunRef, waitDur time.Duration, hasWait bool, ident tapIdentity, tapCfg TapConfig) {
	deviceID := normalizeTapDeviceID(ident.Device)
	revGen := strings.TrimSpace(s.v1RevocationGeneration(ident.Device, tapCfg))
	if revGen == "" || strings.EqualFold(revGen, "revoked") {
		s.journalRefusal("", fmt.Sprintf("revoked device %q denied on GET /v1/runs/%s", deviceID, ref.CanonicalID))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "device_revoked",
		}, "device authorization has been revoked"))
		return
	}
	policy, hasPolicy := tapCfg.v1RemoteRunPolicy(deviceID)
	projectOnce := func(now time.Time) (WorkRunEnvelope, error) {
		snap := s.v1Authority.Store().Snapshot()
		if snap == nil {
			return WorkRunEnvelope{}, qmpErr(qmpUnavailable, nil, "authoritative state snapshot unavailable")
		}
		if snap.Meta.Barrier != waitauthority.BarrierActive || !snap.Meta.ContinuityProved {
			return WorkRunEnvelope{}, qmpErrFromAuthority(waitauthority.NewStoppedBarrierError())
		}
		if !snap.Meta.LastTimeHighWater.IsZero() && now.UTC().Before(snap.Meta.LastTimeHighWater) {
			return WorkRunEnvelope{}, qmpErrFromAuthority(waitauthority.NewStoppedBarrierError())
		}
		obs := AuthoritativeObserverContext{
			Authenticated:   true,
			PrincipalID:     v1T3PrincipalID(deviceID),
			IsOperator:      false,
			UniformNotFound: true,
			Projection:      WorkProjectionMinimal,
		}
		if hasPolicy && len(policy.AllowedBeads) > 0 {
			obs.PermittedBeads = policy.AllowedBeads
		} else {
			obs.AllowedRunIDs = []string{ref.CanonicalID}
		}
		env, err := ProjectAuthoritativeRun(snap, ref.CanonicalID, AuthoritativeProjectOptions{
			Now:       now.UTC(),
			Observer:  obs,
			CursorKey: s.v1CursorKey,
		})
		if err != nil {
			return WorkRunEnvelope{}, err
		}
		sanitizeV1RunEnvelope(&env)
		return env, nil
	}

	if !hasWait {
		env, err := projectOnce(s.now())
		if err != nil {
			writeTapV1Error(w, err)
			return
		}
		writeTapV1JSON(w, http.StatusOK, env)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), waitDur)
	defer cancel()
	recheck := s.v1ThrottledRecheckAuthFor(r, ident.Device, revGen)
	ticker := time.NewTicker(s.v1PollInterval())
	defer ticker.Stop()

	var (
		env      WorkRunEnvelope
		timedOut bool
		err      error
	)
	for {
		env, err = projectOnce(s.now())
		if err != nil || env.Terminal {
			break
		}
		select {
		case <-ctx.Done():
			if r.Context().Err() != nil {
				return
			}
			timedOut = true
			env, err = projectOnce(s.now())
		case <-ticker.C:
			if rerr := recheck(); rerr != nil {
				writeTapV1Error(w, rerr)
				return
			}
			continue
		}
		break
	}
	if err != nil {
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
	if reason, ok := s.authenticateV1For(r, ident.Device, revGen); !ok {
		s.journalRefusal("", reason)
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, nil, "%s", reason))
		return
	}
	env.AsOf.ObservedAt = s.now().UTC()
	writeTapV1JSON(w, http.StatusOK, WorkRunWaitEnvelope{
		WorkRunEnvelope: env,
		TimedOut:        timedOut,
	})
}

// ---------------------------------------------------------------------------
// POST /v1/runs (T3 bounded remote Tailnet run submission)

func (s *tapServer) handleV1RunSubmit(w http.ResponseWriter, r *http.Request, ident tapIdentity, tapCfg TapConfig) {
	policy, principalID, ok := s.requireV1T3Auth(w, ident, tapCfg, WorkOpRunSubmit)
	if !ok {
		return
	}
	if _, err := parseTapV1Query(r.URL.RawQuery); err != nil {
		writeTapV1Error(w, err)
		return
	}
	obj, err := readTapV1ClosedJSONBody(r)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	vVal, hasV := obj["v"]
	if !hasV {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "v"}, `missing required "v"`))
		return
	}
	vInt, err := parseStrictJSONInt(vVal, "v")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	if err := qmpCheckVersion(vInt); err != nil {
		writeTapV1Error(w, err)
		return
	}
	kind, err := requireStringField(obj, "kind", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	switch strings.TrimSpace(kind) {
	case WorkRunKindGoal:
		if kind != WorkRunKindGoal {
			writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "kind"}, "kind must not contain surrounding whitespace"))
			return
		}
		s.handleV1RunSubmitGoal(w, r, obj, policy, principalID)
	case WorkRunKindVerb:
		if kind != WorkRunKindVerb {
			writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "kind"}, "kind must not contain surrounding whitespace"))
			return
		}
		s.handleV1RunSubmitVerb(w, r, obj, policy, principalID, tapCfg)
	default:
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{
			"field":   "kind",
			"allowed": []string{WorkRunKindGoal, WorkRunKindVerb},
		}, "unsupported run kind %q (want goal or verb)", kind))
	}
}

func (s *tapServer) handleV1RunSubmitGoal(w http.ResponseWriter, r *http.Request, obj map[string]any, policy TapRemoteRunPolicy, principalID string) {
	// Enforce device goal ceiling BEFORE any field/storage inspection.
	if !policy.AllowGoal {
		s.journalRefusal("", fmt.Sprintf("device %q denied goal submission by policy", policy.Device))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "device_rights_ceiling_exceeded",
		}, "device is not authorized to submit goal runs"))
		return
	}
	if err := checkAllowedObjectFields(obj, "run", []string{
		"v", "idempotency_key", "correlation_tag", "kind", "goal", "bead", "parent_run_id",
	}); err != nil {
		writeTapV1Error(w, err)
		return
	}
	idemKey, err := requireStringField(obj, "idempotency_key", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	idemKey, err = validateWorkClientKey("idempotency_key", idemKey, true)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	corr, err := optionalStringField(obj, "correlation_tag", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	if _, err := validateWorkClientKey("correlation_tag", corr, false); err != nil {
		writeTapV1Error(w, err)
		return
	}
	goalRaw, err := requireStringField(obj, "goal", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	goal, err := qmpText("goal", strings.TrimSpace(goalRaw), delegationMaxTextRunes)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	if goal == "" {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "goal"}, "goal is required"))
		return
	}
	beadRaw, err := optionalStringField(obj, "bead", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bead, err := validateWorkBeadID("bead", beadRaw)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	parentRunID, err := optionalStringField(obj, "parent_run_id", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	if parentRunID != "" && !waitauthority.ValidateRunID(parentRunID) {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{
			"field":  "parent_run_id",
			"reason": "invalid_format",
		}, "parent_run_id must be a canonical run_id"))
		return
	}

	// Enforce bead rights ceiling BEFORE any protected lookup.
	if !policy.allowsBead(bead) {
		s.journalRefusal("", fmt.Sprintf("device %q denied goal submission outside allowed beads", policy.Device))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "device_rights_ceiling_exceeded",
		}, "device is not authorized to submit runs for this bead"))
		return
	}

	reqDigest, err := canonicalT3RequestDigest(map[string]any{
		"bead":          bead,
		"goal":          goal,
		"kind":          WorkRunKindGoal,
		"parent_run_id": parentRunID,
	})
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	now := s.now().UTC()
	snapPre, qerr := s.checkV1T3AuthorityReady(now)
	if qerr != nil {
		writeTapV1QMPError(w, qerr)
		return
	}
	stateRoot := s.v1ResolveStateDir()
	keyHash := waitauthority.HashIdempotencyKey(snapPre.Meta.HistoryLineage, principalID, WorkOpRunSubmit, idemKey)

	withTapV1T3KeyMemLock(stateRoot, keyHash, func() {
		now = s.now().UTC()
		snap, qerr := s.checkV1T3AuthorityReady(now)
		if qerr != nil {
			writeTapV1QMPError(w, qerr)
			return
		}
		diskRec, rerr := readTapV1T3KeyRecord(stateRoot, keyHash, snap.Meta.HistoryLineage, principalID, WorkOpRunSubmit, idemKey)
		if rerr != nil {
			writeTapV1Error(w, rerr)
			return
		}
		if diskRec != nil && diskRec.RequestDigest != reqDigest {
			writeTapV1QMPError(w, qmpErr(qmpKeyConflict, map[string]any{
				"idempotency_key": idemKey,
				"operation":       WorkOpRunSubmit,
			}, "idempotency_key %q was already used with a different canonical payload", idemKey))
			return
		}
		if parentRunID != "" && len(policy.AllowedBeads) > 0 {
			if parent, ok := snap.Targets[parentRunID]; ok && !policy.allowsBead(parent.BeadID) {
				writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "parent run %q not found", parentRunID))
				return
			}
		}

		env, perr := s.v1Authority.SubmitRun(r.Context(), waitauthority.SubmitRunRequest{
			FenceTerm:      s.v1FenceTerm,
			Ingress:        v1T3AuthorityIngress(principalID),
			IdempotencyKey: idemKey,
			RunKind:        WorkRunKindGoal,
			BeadID:         bead,
			ParentRunID:    parentRunID,
			RequestDigest:  reqDigest,
		})
		if perr != nil {
			writeTapV1QMPError(w, qmpErrFromAuthority(perr))
			return
		}
		writeTapV1JSON(w, http.StatusOK, env)
	})
}

func (s *tapServer) handleV1RunSubmitVerb(w http.ResponseWriter, r *http.Request, obj map[string]any, policy TapRemoteRunPolicy, principalID string, tapCfg TapConfig) {
	verbRaw, err := requireStringField(obj, "verb", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	// Permanently refuse ANSWER (redirecting to decision.answer) and arbitrary
	// shell/argv verbs BEFORE closed-field checks or verb gates.
	if err := checkForbiddenVerbSyntax(verbRaw); err != nil {
		writeTapV1Error(w, err)
		return
	}
	trimmedVerb := strings.TrimSpace(verbRaw)
	// Unconditionally refuse delegated CLOSE (including padded variants) under D1 Option 2.
	if strings.EqualFold(trimmedVerb, JobVerbClose) {
		s.handleV1RunSubmitVerbClose(w, obj, policy)
		return
	}
	if verbRaw != trimmedVerb || trimmedVerb == "" {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{
			"field":  "verb",
			"reason": "invalid_verb",
		}, "verb must be a non-empty, unpadded allowed verb"))
		return
	}
	upperVerb := strings.ToUpper(trimmedVerb)
	switch upperVerb {
	case JobVerbMerge, JobVerbDispatch:
		s.handleV1RunSubmitVerbEffect(w, r, obj, upperVerb, policy, principalID, tapCfg)
	case JobVerbStatus, JobVerbHold, JobVerbResume, JobVerbStop:
		writeTapV1QMPError(w, qmpErr(qmpUnsupportedAuthority, map[string]any{
			"verb":   upperVerb,
			"reason": "verb_not_supported_on_remote_runs",
		}, "verb %s is not supported on remote /v1/runs", upperVerb))
	default:
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{
			"field":  "verb",
			"reason": "invalid_verb",
		}, "unsupported run verb %q", verbRaw))
	}
}

func (s *tapServer) handleV1RunSubmitVerbClose(w http.ResponseWriter, obj map[string]any, policy TapRemoteRunPolicy) {
	if err := checkAllowedObjectFields(obj, "run", []string{
		"v", "idempotency_key", "correlation_tag", "kind", "verb",
		"bead", "target", "why",
	}); err != nil {
		writeTapV1Error(w, err)
		return
	}
	if rawKey, exists := obj["idempotency_key"]; exists && rawKey != nil {
		ks, ok := rawKey.(string)
		if !ok {
			writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{"field": "idempotency_key"}, "idempotency_key must be a string"))
			return
		}
		if strings.TrimSpace(ks) != "" {
			if _, err := validateWorkClientKey("idempotency_key", ks, true); err != nil {
				writeTapV1Error(w, err)
				return
			}
		}
	}
	corr, err := optionalStringField(obj, "correlation_tag", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	if _, err := validateWorkClientKey("correlation_tag", corr, false); err != nil {
		writeTapV1Error(w, err)
		return
	}
	beadRaw, err := optionalStringField(obj, "bead", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	bead, err := validateWorkBeadID("bead", beadRaw)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	targetRaw, err := optionalStringField(obj, "target", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	whyRaw, err := optionalStringField(obj, "why", "")
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	if _, err := qmpText("why", strings.TrimSpace(whyRaw), delegationMaxTextRunes); err != nil {
		writeTapV1Error(w, err)
		return
	}
	beadRef := bead
	if beadRef == "" && beadName.MatchString(strings.TrimSpace(targetRaw)) {
		beadRef = strings.TrimSpace(targetRaw)
	}
	if len(policy.AllowedBeads) > 0 && !policy.allowsBead(beadRef) {
		s.journalRefusal("", fmt.Sprintf("device %q denied CLOSE outside allowed beads", policy.Device))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "device_rights_ceiling_exceeded",
		}, "device is not authorized for this bead"))
		return
	}
	taskState := waitauthority.BeadStatusOpen
	if s.v1Authority != nil {
		snap := s.v1Authority.Store().Snapshot()
		if snap == nil {
			writeTapV1QMPError(w, qmpErr(qmpUnavailable, nil, "authoritative state snapshot unavailable"))
			return
		}
		if snap.Meta.Barrier != waitauthority.BarrierActive || !snap.Meta.ContinuityProved {
			writeTapV1QMPError(w, qmpErrFromAuthority(waitauthority.NewStoppedBarrierError()))
			return
		}
		if !snap.Meta.LastTimeHighWater.IsZero() && s.now().UTC().Before(snap.Meta.LastTimeHighWater) {
			writeTapV1QMPError(w, qmpErrFromAuthority(waitauthority.NewStoppedBarrierError()))
			return
		}
		if beadRef != "" {
			if b, ok := snap.Beads[beadRef]; ok && b != nil && b.Status != "" {
				taskState = b.Status
			}
		}
	}
	writeTapV1QMPError(w, qmpErrFromAuthority(waitauthority.NewDelegatedCloseDisabledError(taskState)))
}

type parsedTapV1EffectSubmit struct {
	IdempotencyKey    string
	CorrelationTag    string
	Verb              string
	EffectKind        string
	Bead              string
	BeadIncarnation   int
	ParentRunID       string
	TargetRunID       string
	ReceiptID         string
	SlotID            string
	ChildInstanceID   string
	IntentKey         string
	Attempt           int
	Target            string
	Repo              string
	PRNumber          int
	HeadSHA           string
	MergeMethod       string
	BaseRef           string
	CheckedPlanDigest string
	Role              string
	WorkspaceMode     string
	Why               string
}

func parseTapV1EffectManifest(obj map[string]any, verb string) (parsedTapV1EffectSubmit, error) {
	var allowed []string
	if verb == JobVerbMerge {
		allowed = []string{
			"v", "idempotency_key", "correlation_tag", "kind", "verb",
			"bead", "bead_incarnation", "parent_run_id", "target_run_id", "receipt_id",
			"slot_id", "child_instance_id", "intent_key", "attempt",
			"target", "repo", "pr", "head_sha",
			"method", "base_ref", "checked_plan_digest", "why",
		}
	} else {
		allowed = []string{
			"v", "idempotency_key", "correlation_tag", "kind", "verb",
			"bead", "bead_incarnation", "parent_run_id", "target_run_id", "receipt_id",
			"slot_id", "child_instance_id", "intent_key", "attempt",
			"target", "role", "workspace_mode", "why",
		}
	}
	if err := checkAllowedObjectFields(obj, "run", allowed); err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	idemKey, err := requireStringField(obj, "idempotency_key", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	idemKey, err = validateWorkClientKey("idempotency_key", idemKey, true)
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	corr, err := optionalStringField(obj, "correlation_tag", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if _, err := validateWorkClientKey("correlation_tag", corr, false); err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	beadRaw, err := requireStringField(obj, "bead", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	bead, err := validateWorkBeadID("bead", beadRaw)
	if err != nil || bead == "" {
		if err != nil {
			return parsedTapV1EffectSubmit{}, err
		}
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "bead"}, "bead is required")
	}
	rawInc, hasInc := obj["bead_incarnation"]
	if !hasInc {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{
			"field":  "bead_incarnation",
			"reason": "late_bound_bead_identity",
		}, "bead_incarnation is required")
	}
	beadInc, err := parseStrictJSONInt(rawInc, "bead_incarnation")
	if err != nil || beadInc < 1 {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{
			"field":  "bead_incarnation",
			"reason": "late_bound_bead_identity",
		}, "bead_incarnation must be an integer >= 1")
	}
	slotID, err := requireStringField(obj, "slot_id", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if !waitauthority.ValidateIdentifier(slotID) {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "slot_id"}, "invalid slot_id %q", slotID)
	}
	parentRunID, err := optionalStringField(obj, "parent_run_id", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if parentRunID != "" && !waitauthority.ValidateRunID(parentRunID) {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "parent_run_id", "reason": "invalid_format"}, "parent_run_id must be a canonical run_id")
	}
	targetRunID, err := optionalStringField(obj, "target_run_id", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if targetRunID != "" && (!waitauthority.ValidateRunID(targetRunID) || !strings.HasPrefix(targetRunID, "run-a-")) {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "target_run_id", "reason": "invalid_format"}, "target_run_id must be a canonical authoritative run-a-* id")
	}
	receiptID, err := optionalStringField(obj, "receipt_id", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if receiptID != "" {
		if !waitauthority.ValidateReceiptID(receiptID) {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "receipt_id", "reason": "invalid_format"}, "receipt_id must match ^rcpt-[0-9a-f]{12}$")
		}
		if targetRunID == "" {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "target_run_id", "reason": "missing_target_run_id"}, "receipt_id requires canonical target_run_id")
		}
	} else if targetRunID != "" {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "target_run_id", "reason": "target_run_id_requires_receipt_id"}, "target_run_id requires receipt_id")
	}
	childInstanceID, err := optionalStringField(obj, "child_instance_id", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if childInstanceID != "" && !waitauthority.ValidateIdentifier(childInstanceID) {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "child_instance_id"}, "invalid child_instance_id")
	}
	intentKey, err := optionalStringField(obj, "intent_key", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if intentKey != "" && !waitauthority.ValidateIdentifier(intentKey) {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "intent_key"}, "invalid intent_key")
	}
	attempt := 0
	if rawAtt, hasAtt := obj["attempt"]; hasAtt {
		a, aerr := parseStrictJSONInt(rawAtt, "attempt")
		if aerr != nil || a < 1 {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "attempt"}, "attempt must be an integer >= 1")
		}
		attempt = a
	}
	whyRaw, err := optionalStringField(obj, "why", "")
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	why, err := qmpText("why", strings.TrimSpace(whyRaw), delegationMaxTextRunes)
	if err != nil {
		return parsedTapV1EffectSubmit{}, err
	}

	out := parsedTapV1EffectSubmit{
		IdempotencyKey:  idemKey,
		CorrelationTag:  corr,
		Verb:            verb,
		Bead:            bead,
		BeadIncarnation: beadInc,
		ParentRunID:     parentRunID,
		TargetRunID:     targetRunID,
		ReceiptID:       receiptID,
		SlotID:          slotID,
		ChildInstanceID: childInstanceID,
		IntentKey:       intentKey,
		Attempt:         attempt,
		Why:             why,
	}

	if verb == JobVerbMerge {
		out.EffectKind = "github.pr.merge"
		if out.Target, err = requireStringField(obj, "target", ""); err != nil {
			return parsedTapV1EffectSubmit{}, err
		}
		if out.Repo, err = requireStringField(obj, "repo", ""); err != nil {
			return parsedTapV1EffectSubmit{}, err
		}
		if !tapV1RepoSlugRE.MatchString(out.Repo) || strings.Contains(out.Repo, "..") {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "repo", "reason": "late_bound_merge_preconditions"}, "MERGE requires pre-bound owner/repo")
		}
		rawPR, hasPR := obj["pr"]
		if !hasPR {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "pr", "reason": "late_bound_merge_preconditions"}, "MERGE requires positive pr number")
		}
		prNum, perr := parseStrictJSONInt(rawPR, "pr")
		if perr != nil || prNum <= 0 {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "pr", "reason": "late_bound_merge_preconditions"}, "pr must be a positive integer")
		}
		out.PRNumber = prNum
		if !validateTapV1MergeTarget(out.Target, out.Repo, out.PRNumber) {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "target", "reason": "late_bound_merge_target"}, "MERGE target must match repo#pr or https://github.com/repo/pull/pr")
		}
		if out.HeadSHA, err = requireStringField(obj, "head_sha", ""); err != nil {
			return parsedTapV1EffectSubmit{}, err
		}
		if !tapV1HeadSHA40RE.MatchString(out.HeadSHA) {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "head_sha", "reason": "late_bound_merge_target"}, "head_sha must be a full 40-char lowercase hex SHA")
		}
		if out.MergeMethod, err = requireStringField(obj, "method", ""); err != nil {
			return parsedTapV1EffectSubmit{}, err
		}
		if out.MergeMethod != "squash" && out.MergeMethod != "merge" && out.MergeMethod != "rebase" {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "method", "reason": "unsupported_merge_method"}, "method must be squash, merge, or rebase")
		}
		if out.BaseRef, err = requireStringField(obj, "base_ref", ""); err != nil {
			return parsedTapV1EffectSubmit{}, err
		}
		if strings.TrimSpace(out.BaseRef) == "" || !waitauthority.ValidateTargetRef(out.BaseRef) {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "base_ref", "reason": "late_bound_merge_preconditions"}, "base_ref is required")
		}
		if out.CheckedPlanDigest, err = requireStringField(obj, "checked_plan_digest", ""); err != nil {
			return parsedTapV1EffectSubmit{}, err
		}
		if !waitauthority.ValidateSHA256Digest(out.CheckedPlanDigest) {
			return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "checked_plan_digest", "reason": "late_bound_preview_digest"}, "checked_plan_digest must match ^sha256:[0-9a-f]{64}$")
		}
		return out, nil
	}

	out.EffectKind = "worker.dispatch"
	if out.Target, err = optionalStringField(obj, "target", ""); err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if strings.TrimSpace(out.Target) == "" {
		out.Target = out.Bead
	} else if !waitauthority.ValidateTargetRef(out.Target) {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "target"}, "invalid dispatch target")
	}
	if out.Role, err = requireStringField(obj, "role", ""); err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if !waitauthority.ValidateIdentifier(out.Role) {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "role", "reason": "late_bound_dispatch_binding"}, "role is required")
	}
	if out.WorkspaceMode, err = requireStringField(obj, "workspace_mode", ""); err != nil {
		return parsedTapV1EffectSubmit{}, err
	}
	if !waitauthority.ValidateIdentifier(out.WorkspaceMode) {
		return parsedTapV1EffectSubmit{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "workspace_mode", "reason": "late_bound_dispatch_binding"}, "workspace_mode is required")
	}
	return out, nil
}

func validateV1T3BeadBinding(snap *waitauthority.StateSnapshot, beadID string, manifestInc int) *qmpError {
	beadRec, ok := snap.Beads[beadID]
	if !ok || beadRec == nil {
		if manifestInc != 1 {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":                "bead_incarnation_drifted",
				"expected_incarnation":  1,
				"submitted_incarnation": manifestInc,
			}, "bead %s incarnation 1 does not match manifest incarnation %d", beadID, manifestInc)
		}
		return nil
	}
	if beadRec.Incarnation != manifestInc {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason":                "bead_incarnation_drifted",
			"expected_incarnation":  beadRec.Incarnation,
			"submitted_incarnation": manifestInc,
		}, "bead %s incarnation %d does not match manifest incarnation %d", beadID, beadRec.Incarnation, manifestInc)
	}
	if !waitauthority.IsActiveStatus(beadRec.Status) {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason":     "bead_not_active",
			"task_state": string(beadRec.Status),
		}, "bead %s is in non-active status %q", beadID, beadRec.Status)
	}
	return nil
}

// precheckV1T3BeadGates enforces pending/intervening RUN: obligations, active
// holds, and open decisions on beadID before any head observer invocation.
func precheckV1T3BeadGates(snap *waitauthority.StateSnapshot, rcpt *waitauthority.ReceiptRecord, beadID string) *qmpError {
	if beadID == "" {
		return nil
	}
	oblIDs := make([]string, 0, len(snap.Obligations))
	for id, obl := range snap.Obligations {
		if obl != nil && obl.BeadID == beadID {
			oblIDs = append(oblIDs, id)
		}
	}
	slices.Sort(oblIDs)
	for _, id := range oblIDs {
		obl := snap.Obligations[id]
		if obl.State == waitauthority.ObligationPending {
			return qmpErr(qmpPendingObligation, map[string]any{
				"obligation_id": obl.ObligationID,
			}, "pending RUN: obligation %s bars derived effect admission", obl.ObligationID)
		}
		if (obl.CreatedCommitPos > 0 && rcpt.CommitPos > 0 && obl.CreatedCommitPos > rcpt.CommitPos) ||
			obl.CreatedAt.After(rcpt.AcceptedAt) {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":        "intervening_obligation_invalidated_receipt",
				"obligation_id": obl.ObligationID,
				"receipt_id":    rcpt.ReceiptID,
			}, "intervening RUN: obligation %s registered after receipt %s permanently invalidated derived effect admission", obl.ObligationID, rcpt.ReceiptID)
		}
	}
	if beadRec, ok := snap.Beads[beadID]; ok && beadRec != nil && len(beadRec.Holds) > 0 {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason": "hold_present",
		}, "active hold bars derived effect admission")
	}
	decKeys := make([]string, 0, len(snap.Decisions))
	for k, openDec := range snap.Decisions {
		if openDec != nil && openDec.BeadID == beadID && openDec.State == waitauthority.DecisionOpen {
			decKeys = append(decKeys, k)
		}
	}
	slices.Sort(decKeys)
	if len(decKeys) > 0 {
		openDec := snap.Decisions[decKeys[0]]
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason":           "open_decision_present",
			"open_decision_id": openDec.DecisionID,
			"open_rev":         openDec.Rev,
			"receipt_id":       rcpt.ReceiptID,
		}, "intervening OPEN decision %s@%d on bead %s bars derived effect admission", openDec.DecisionID, openDec.Rev, beadID)
	}
	return nil
}

// validateV1T3FrozenManifestAndSlot binds client-supplied target, repo, pr,
// effect_kind, head_sha, method, base_ref, checked_plan_digest, role,
// workspace_mode, and slot_id against both the persisted frozen target manifest
// and any pre-planned EffectSlotRecord BEFORE invoking headObserver or
// consumer.AdmitAndExecute.
func validateV1T3FrozenManifestAndSlot(frozenTarget *tapV1T3TargetManifest, tr *waitauthority.TargetRecord, exSlot *waitauthority.EffectSlotRecord, parsed parsedTapV1EffectSubmit, verb string) *qmpError {
	if tr.Slot != "" && tr.Slot != parsed.SlotID {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason":        "target_slot_mismatch",
			"target_id":     tr.TargetID,
			"expected_slot": tr.Slot,
			"slot_id":       parsed.SlotID,
		}, "manifest slot_id %q does not match target bound slot %q", parsed.SlotID, tr.Slot)
	}
	if exSlot != nil {
		if exSlot.Target != "" && exSlot.Target != parsed.Target {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":          "slot_target_mismatch",
				"slot_id":         parsed.SlotID,
				"expected_target": exSlot.Target,
				"target":          parsed.Target,
			}, "manifest target %q does not match pre-planned slot target %q", parsed.Target, exSlot.Target)
		}
		if exSlot.Kind != "" && exSlot.Kind != parsed.EffectKind {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":        "slot_kind_mismatch",
				"slot_id":       parsed.SlotID,
				"expected_kind": exSlot.Kind,
				"kind":          parsed.EffectKind,
			}, "manifest effect kind %q does not match pre-planned slot kind %q", parsed.EffectKind, exSlot.Kind)
		}
		if verb == JobVerbMerge && exSlot.HeadSHA != "" && exSlot.HeadSHA != parsed.HeadSHA {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":   "head_sha_drifted",
				"expected": exSlot.HeadSHA,
				"current":  parsed.HeadSHA,
			}, "manifest head_sha %s does not match pre-planned slot head %s", parsed.HeadSHA, exSlot.HeadSHA)
		}
	}
	if frozenTarget != nil {
		if !strings.EqualFold(frozenTarget.Verb, verb) {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":      "target_verb_mismatch",
				"target_id":   tr.TargetID,
				"target_verb": frozenTarget.Verb,
				"verb":        verb,
			}, "target %s frozen manifest is bound to verb %s, not %s", tr.TargetID, frozenTarget.Verb, verb)
		}
		if frozenTarget.EffectKind != parsed.EffectKind {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":        "target_effect_kind_mismatch",
				"expected_kind": frozenTarget.EffectKind,
				"kind":          parsed.EffectKind,
			}, "manifest effect kind %q does not match frozen target kind %q", parsed.EffectKind, frozenTarget.EffectKind)
		}
		if frozenTarget.Bead != "" && frozenTarget.Bead != parsed.Bead {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":      "target_bead_mismatch",
				"target_id":   tr.TargetID,
				"target_bead": frozenTarget.Bead,
			}, "target %s frozen manifest belongs to bead %s, not %s", tr.TargetID, frozenTarget.Bead, parsed.Bead)
		}
		if frozenTarget.SlotID != "" && frozenTarget.SlotID != parsed.SlotID {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":        "target_slot_mismatch",
				"expected_slot": frozenTarget.SlotID,
				"slot_id":       parsed.SlotID,
			}, "manifest slot_id %q does not match frozen target slot %q", parsed.SlotID, frozenTarget.SlotID)
		}
		if frozenTarget.Target != parsed.Target {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":          "target_manifest_mismatch",
				"field":           "target",
				"expected_target": frozenTarget.Target,
				"target":          parsed.Target,
			}, "manifest target %q does not match frozen target %q", parsed.Target, frozenTarget.Target)
		}
		if verb == JobVerbMerge {
			if frozenTarget.Repo != parsed.Repo || frozenTarget.PRNumber != parsed.PRNumber ||
				frozenTarget.MergeMethod != parsed.MergeMethod || frozenTarget.BaseRef != parsed.BaseRef {
				return qmpErr(qmpInvalidTransition, map[string]any{
					"reason":    "target_manifest_mismatch",
					"target_id": tr.TargetID,
				}, "MERGE manifest coordinates do not match frozen target %s", tr.TargetID)
			}
			if frozenTarget.HeadSHA != parsed.HeadSHA {
				return qmpErr(qmpInvalidTransition, map[string]any{
					"reason":   "head_sha_drifted",
					"expected": frozenTarget.HeadSHA,
					"current":  parsed.HeadSHA,
				}, "manifest head_sha %s does not match frozen target head %s", parsed.HeadSHA, frozenTarget.HeadSHA)
			}
			if frozenTarget.CheckedPlanDigest != parsed.CheckedPlanDigest {
				return qmpErr(qmpInvalidTransition, map[string]any{
					"reason":   "checked_plan_digest_mismatch",
					"expected": frozenTarget.CheckedPlanDigest,
					"current":  parsed.CheckedPlanDigest,
				}, "manifest checked_plan_digest %q does not match frozen target digest %q", parsed.CheckedPlanDigest, frozenTarget.CheckedPlanDigest)
			}
		} else {
			if frozenTarget.Role != parsed.Role || frozenTarget.WorkspaceMode != parsed.WorkspaceMode {
				return qmpErr(qmpInvalidTransition, map[string]any{
					"reason":    "target_manifest_mismatch",
					"target_id": tr.TargetID,
				}, "DISPATCH manifest role/workspace_mode does not match frozen target %s", tr.TargetID)
			}
		}
		return nil
	}
	// Fail closed for MERGE when neither a persisted frozen target manifest nor
	// a pre-planned EffectSlotRecord binds the external repo/pr target.
	if verb == JobVerbMerge && (exSlot == nil || exSlot.Target == "") {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason":    "unbound_target_manifest",
			"target_id": tr.TargetID,
		}, "MERGE target %s lacks a bound frozen target manifest or pre-planned slot target", tr.TargetID)
	}
	return nil
}

// precheckV1T3ReceiptBinding verifies target state, bead incarnation, attempt,
// positive receipt, finite use_until cutoff, target_ref binding, checked
// preview digest, bead gates (RUN:/holds/open decisions), option action_kind,
// and slot allowlist BEFORE any trusted server-side head observer or
// ObserveTargetHead call so an expired, declined, stale, blocked, or
// cross-target receipt can never poison target.HeadDrifted.
func precheckV1T3ReceiptBinding(snap *waitauthority.StateSnapshot, tr *waitauthority.TargetRecord, rcpt *waitauthority.ReceiptRecord, parsed parsedTapV1EffectSubmit, verb string, now time.Time) *qmpError {
	if tr.Canceled || tr.Terminal {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason": "target_canceled_or_terminal",
		}, "target %s is canceled or terminal", tr.TargetID)
	}
	if rcpt.BeadIncarnation != parsed.BeadIncarnation || (tr.BeadIncarnation > 0 && tr.BeadIncarnation != rcpt.BeadIncarnation) {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason": "bead_incarnation_drifted",
		}, "receipt %s bead incarnation %d does not match target/manifest", rcpt.ReceiptID, rcpt.BeadIncarnation)
	}
	if parsed.Attempt > 0 && parsed.Attempt != tr.Attempt {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason": "target_attempt_mismatch",
		}, "attempt %d does not match bound target attempt %d", parsed.Attempt, tr.Attempt)
	}
	if tr.CheckedPreviewDigest != "" && parsed.CheckedPlanDigest != tr.CheckedPreviewDigest {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason":   "checked_plan_digest_mismatch",
			"expected": tr.CheckedPreviewDigest,
			"current":  parsed.CheckedPlanDigest,
		}, "manifest checked_plan_digest %q does not match target bound preview digest %q", parsed.CheckedPlanDigest, tr.CheckedPreviewDigest)
	}
	if rcpt.Disposition != "answer" && rcpt.Disposition != "workflow_approve" {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason": "non_positive_receipt",
		}, "receipt %s disposition %q cannot authorize effect admission", rcpt.ReceiptID, rcpt.Disposition)
	}
	if rcpt.UseUntil == nil {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason": "missing_finite_use_until",
		}, "receipt %s lacks finite use_until cutoff", rcpt.ReceiptID)
	}
	if !waitauthority.IsBeforeCutoff(now, *rcpt.UseUntil) {
		return qmpErr(qmpDecisionExpired, map[string]any{
			"reason":     "use_until_cutoff_reached",
			"receipt_id": rcpt.ReceiptID,
			"use_until":  rcpt.UseUntil.UTC().Format(time.RFC3339),
			"checked_at": now.Format(time.RFC3339),
			"admissions": 0,
		}, "receipt %s use_until %s reached at %s", rcpt.ReceiptID, rcpt.UseUntil.UTC().Format(time.RFC3339), now.Format(time.RFC3339))
	}
	if gerr := precheckV1T3BeadGates(snap, rcpt, parsed.Bead); gerr != nil {
		return gerr
	}
	if rcpt.ChoiceTag == "free_text" || rcpt.OptionID == nil {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason":     "free_text_forbids_effect_admission",
			"receipt_id": rcpt.ReceiptID,
		}, "receipt %s cannot authorize derived effect admission", rcpt.ReceiptID)
	}
	dec := snap.Decisions[waitauthority.DecisionKey(rcpt.DecisionID, rcpt.Rev)]
	if dec == nil {
		return qmpErr(qmpNotFound, map[string]any{
			"reason":      "decision_not_found",
			"decision_id": rcpt.DecisionID,
			"rev":         rcpt.Rev,
			"receipt_id":  rcpt.ReceiptID,
		}, "decision %s@%d for receipt %s not found", rcpt.DecisionID, rcpt.Rev, rcpt.ReceiptID)
	}
	if dec.State != waitauthority.DecisionAnswered {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason":         "decision_not_answered",
			"decision_id":    dec.DecisionID,
			"rev":            dec.Rev,
			"decision_state": string(dec.State),
			"receipt_id":     rcpt.ReceiptID,
		}, "decision %s@%d is in state %q, not answered", dec.DecisionID, dec.Rev, dec.State)
	}
	if dec.TargetAttempt > 0 && dec.TargetAttempt != tr.Attempt {
		return qmpErr(qmpInvalidTransition, map[string]any{
			"reason":         "target_attempt_mismatch",
			"bound_attempt":  dec.TargetAttempt,
			"target_attempt": tr.Attempt,
			"receipt_id":     rcpt.ReceiptID,
		}, "target attempt %d does not match receipt-bound decision attempt %d", tr.Attempt, dec.TargetAttempt)
	}
	boundRefs := []string{rcpt.TargetRef, dec.TargetRef, dec.OwnedByTargetID}
	if dec.Terms != nil {
		boundRefs = append(boundRefs, dec.Terms.TargetBinding.TargetRef)
	}
	for _, ref := range boundRefs {
		if ref != "" && ref != tr.TargetID && ref != tr.RunID {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":      "target_ref_mismatch",
				"receipt_ref": ref,
				"target_id":   tr.TargetID,
				"receipt_id":  rcpt.ReceiptID,
			}, "target %s does not match bound target_ref %s for receipt %s", tr.TargetID, ref, rcpt.ReceiptID)
		}
	}
	if dec.Terms != nil {
		if dec.Terms.TargetBinding.TargetAttempt > 0 && int(dec.Terms.TargetBinding.TargetAttempt) != tr.Attempt {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":         "target_attempt_mismatch",
				"bound_attempt":  dec.Terms.TargetBinding.TargetAttempt,
				"target_attempt": tr.Attempt,
				"receipt_id":     rcpt.ReceiptID,
			}, "target attempt %d does not match manifest bound attempt %d", tr.Attempt, dec.Terms.TargetBinding.TargetAttempt)
		}
		if verb == JobVerbMerge && dec.Terms.TargetBinding.TargetHeadSHA != nil && *dec.Terms.TargetBinding.TargetHeadSHA != "" {
			frozenHead := *dec.Terms.TargetBinding.TargetHeadSHA
			if parsed.HeadSHA != frozenHead || (tr.HeadSHA != "" && tr.HeadSHA != frozenHead) {
				return qmpErr(qmpInvalidTransition, map[string]any{
					"reason":   "head_sha_drifted",
					"expected": frozenHead,
					"current":  parsed.HeadSHA,
				}, "manifest head_sha %s does not match decision bound head %s", parsed.HeadSHA, frozenHead)
			}
		}
		if dec.Terms.TargetBinding.CheckedPreviewDigest != nil && *dec.Terms.TargetBinding.CheckedPreviewDigest != "" {
			expectedDigest := *dec.Terms.TargetBinding.CheckedPreviewDigest
			if parsed.CheckedPlanDigest != expectedDigest {
				return qmpErr(qmpInvalidTransition, map[string]any{
					"reason":      "checked_plan_digest_mismatch",
					"expected":    expectedDigest,
					"current":     parsed.CheckedPlanDigest,
					"decision_id": dec.DecisionID,
					"rev":         dec.Rev,
				}, "manifest checked_plan_digest %q does not match decision bound preview digest %q", parsed.CheckedPlanDigest, expectedDigest)
			}
		}
		var matched *waitauthority.DecisionOptionV1
		for i := range dec.Terms.Options {
			if dec.Terms.Options[i].OptionID == *rcpt.OptionID {
				matched = &dec.Terms.Options[i]
				break
			}
		}
		if matched == nil {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":     "receipt_option_not_in_terms",
				"receipt_id": rcpt.ReceiptID,
				"option_id":  *rcpt.OptionID,
			}, "receipt %s option %q is not defined in decision terms", rcpt.ReceiptID, *rcpt.OptionID)
		}
		switch matched.ActionKind {
		case "proceed", "merge", "dispatch":
		default:
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":      "option_forbids_effect_admission",
				"receipt_id":  rcpt.ReceiptID,
				"option_id":   matched.OptionID,
				"action_kind": matched.ActionKind,
			}, "receipt %s option %q (%s) does not authorize derived effect admission", rcpt.ReceiptID, matched.OptionID, matched.ActionKind)
		}
		if (verb == JobVerbMerge && matched.ActionKind == "dispatch") || (verb == JobVerbDispatch && matched.ActionKind == "merge") {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":      "option_verb_mismatch",
				"receipt_id":  rcpt.ReceiptID,
				"action_kind": matched.ActionKind,
				"verb":        verb,
			}, "receipt %s option action_kind %q cannot authorize verb %s", rcpt.ReceiptID, matched.ActionKind, verb)
		}
		if !slices.Contains(matched.EffectSlotIDs, parsed.SlotID) {
			return qmpErr(qmpInvalidTransition, map[string]any{
				"reason":     "slot_not_authorized_by_receipt",
				"receipt_id": rcpt.ReceiptID,
				"option_id":  matched.OptionID,
				"slot_id":    parsed.SlotID,
			}, "effect slot %q is not authorized by receipt %s option %q", parsed.SlotID, rcpt.ReceiptID, matched.OptionID)
		}
	}
	return nil
}

func (s *tapServer) handleV1RunSubmitVerbEffect(w http.ResponseWriter, r *http.Request, obj map[string]any, verb string, policy TapRemoteRunPolicy, principalID string, tapCfg TapConfig) {
	// Per-device rights ceiling checked BEFORE server-wide authority gate
	// (strict auth-before-authority ordering).
	if !policy.allowsVerb(verb) {
		s.journalRefusal("", fmt.Sprintf("device %q denied %s by device rights ceiling", policy.Device, verb))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "device_rights_ceiling_exceeded",
			"verb":   verb,
		}, "device rights ceiling does not permit verb %s", verb))
		return
	}
	// D9 Option 1 server gate: finite single-target verbs must be individually opted in.
	if !tapCfg.v1RemoteVerbAllowed(verb) {
		writeTapV1QMPError(w, qmpErr(qmpUnsupportedAuthority, map[string]any{
			"verb":          verb,
			"reason":        "remote_verb_not_enabled",
			"required_gate": "D9",
		}, "remote verb %s is not enabled under D9 policy", verb))
		return
	}
	parsed, err := parseTapV1EffectManifest(obj, verb)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}
	// Enforce bead ceiling BEFORE any protected lookup.
	if !policy.allowsBead(parsed.Bead) {
		s.journalRefusal("", fmt.Sprintf("device %q denied %s outside allowed beads", policy.Device, verb))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "device_rights_ceiling_exceeded",
			"verb":   verb,
		}, "device is not authorized to submit %s for this bead", verb))
		return
	}

	reqDigest, err := canonicalT3RequestDigest(map[string]any{
		"attempt":             parsed.Attempt,
		"base_ref":            parsed.BaseRef,
		"bead":                parsed.Bead,
		"bead_incarnation":    parsed.BeadIncarnation,
		"checked_plan_digest": parsed.CheckedPlanDigest,
		"child_instance_id":   parsed.ChildInstanceID,
		"head_sha":            parsed.HeadSHA,
		"intent_key":          parsed.IntentKey,
		"kind":                WorkRunKindVerb,
		"method":              parsed.MergeMethod,
		"parent_run_id":       parsed.ParentRunID,
		"pr":                  parsed.PRNumber,
		"receipt_id":          parsed.ReceiptID,
		"repo":                parsed.Repo,
		"role":                parsed.Role,
		"slot_id":             parsed.SlotID,
		"target":              parsed.Target,
		"target_run_id":       parsed.TargetRunID,
		"verb":                verb,
		"why":                 parsed.Why,
		"workspace_mode":      parsed.WorkspaceMode,
	})
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	now := s.now().UTC()
	snapPre, qerr := s.checkV1T3AuthorityReady(now)
	if qerr != nil {
		writeTapV1QMPError(w, qerr)
		return
	}
	stateRoot := s.v1ResolveStateDir()
	keyHash := waitauthority.HashIdempotencyKey(snapPre.Meta.HistoryLineage, principalID, WorkOpRunSubmit, parsed.IdempotencyKey)

	// Per-key serialization (never holding any server-wide lock across external
	// sink I/O so urgent cancel calls on other runs never block).
	withTapV1T3KeyMemLock(stateRoot, keyHash, func() {
		now = s.now().UTC()
		snap, qerr := s.checkV1T3AuthorityReady(now)
		if qerr != nil {
			writeTapV1QMPError(w, qerr)
			return
		}
		lineage := snap.Meta.HistoryLineage
		diskRec, rerr := readTapV1T3KeyRecord(stateRoot, keyHash, lineage, principalID, WorkOpRunSubmit, parsed.IdempotencyKey)
		if rerr != nil {
			writeTapV1Error(w, rerr)
			return
		}
		if diskRec != nil {
			if diskRec.RequestDigest != reqDigest {
				writeTapV1QMPError(w, qmpErr(qmpKeyConflict, map[string]any{
					"idempotency_key": parsed.IdempotencyKey,
					"operation":       WorkOpRunSubmit,
				}, "idempotency_key %q was already used with a different canonical payload", parsed.IdempotencyKey))
				return
			}
			replay := *diskRec.Envelope
			replay.Admission.Deduped = true
			writeTapV1JSON(w, http.StatusOK, replay)
			return
		}

		st := s.v1T3State()
		sink := st.sinkFor(verb)
		existingSubmit, hasSubmit := snap.Idempotency[keyHash]
		if hasSubmit && existingSubmit.RequestDigest != reqDigest {
			writeTapV1QMPError(w, qmpErr(qmpKeyConflict, map[string]any{
				"idempotency_key": parsed.IdempotencyKey,
				"operation":       WorkOpRunSubmit,
			}, "idempotency_key %q was already used with a different canonical payload", parsed.IdempotencyKey))
			return
		}

		// Validate manifest bead_incarnation and active bead status on ALL fresh
		// verb submissions (both queued and receipt-backed) before branching.
		if !hasSubmit {
			if berr := validateV1T3BeadBinding(snap, parsed.Bead, parsed.BeadIncarnation); berr != nil {
				writeTapV1QMPError(w, berr)
				return
			}
		}

		if parsed.ReceiptID == "" {
			// Queued single-target verb run requires a qualified fenceable conditional sink.
			if sink == nil || !sink.Capabilities().QualifiedFenceable() {
				writeTapV1QMPError(w, qmpErr(qmpUnsupportedAuthority, map[string]any{
					"verb":    verb,
					"slot_id": parsed.SlotID,
					"state":   string(waitauthority.EffectDisabled),
					"reason":  "unfenceable_sink_disabled",
				}, "verb %s sink lacks a qualifying conditional interlock; effect remains disabled", verb))
				return
			}
			if parsed.ParentRunID != "" && len(policy.AllowedBeads) > 0 {
				if parent, ok := snap.Targets[parsed.ParentRunID]; ok && !policy.allowsBead(parent.BeadID) {
					writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "parent run %q not found", parsed.ParentRunID))
					return
				}
			}
			env, perr := s.v1Authority.SubmitRun(r.Context(), waitauthority.SubmitRunRequest{
				FenceTerm:      s.v1FenceTerm,
				Ingress:        v1T3AuthorityIngress(principalID),
				IdempotencyKey: parsed.IdempotencyKey,
				RunKind:        WorkRunKindVerb,
				Verb:           verb,
				BeadID:         parsed.Bead,
				ParentRunID:    parsed.ParentRunID,
				Slot:           parsed.SlotID,
				HeadSHA:        parsed.HeadSHA,
				RequestDigest:  reqDigest,
			})
			if perr != nil {
				writeTapV1QMPError(w, qmpErrFromAuthority(perr))
				return
			}
			needWriteTarget := !env.Admission.Deduped
			if !needWriteTarget {
				if exists, serr := tapV1T3TargetExists(stateRoot, env.Admission.RunID); serr == nil && !exists {
					needWriteTarget = true
				}
			}
			if needWriteTarget {
				if werr := writeTapV1T3TargetManifest(stateRoot, tapV1T3TargetManifest{
					V:                 qmpVersion,
					Lineage:           lineage,
					RunID:             env.Admission.RunID,
					Verb:              verb,
					EffectKind:        parsed.EffectKind,
					Bead:              parsed.Bead,
					BeadIncarnation:   parsed.BeadIncarnation,
					SlotID:            parsed.SlotID,
					Target:            parsed.Target,
					Repo:              parsed.Repo,
					PRNumber:          parsed.PRNumber,
					HeadSHA:           parsed.HeadSHA,
					MergeMethod:       parsed.MergeMethod,
					BaseRef:           parsed.BaseRef,
					CheckedPlanDigest: parsed.CheckedPlanDigest,
					Role:              parsed.Role,
					WorkspaceMode:     parsed.WorkspaceMode,
				}); werr != nil {
					writeTapV1QMPError(w, qmpErr(qmpUnavailable, map[string]any{"reason": "target_manifest_unwritable"}, "could not persist frozen target manifest"))
					return
				}
			}
			writeTapV1JSON(w, http.StatusOK, env)
			return
		}

		// Receipt-backed derived effect admission: strictly validate target,
		// frozen target manifest, pre-planned slot, receipt, decision, preview
		// digest, bead gates, option, slot, and bound head BEFORE invoking any
		// trusted head observer or consumer.AdmitAndExecute.
		tr, hasTarget := snap.Targets[parsed.TargetRunID]
		if !hasTarget || tr == nil || !policy.allowsBead(tr.BeadID) {
			writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "target %q not found", parsed.TargetRunID))
			return
		}
		if tr.BeadID != parsed.Bead {
			writeTapV1QMPError(w, qmpErr(qmpInvalidTransition, map[string]any{
				"reason":      "target_bead_mismatch",
				"target_id":   tr.TargetID,
				"target_bead": tr.BeadID,
			}, "target %s does not belong to bead %s", tr.TargetID, parsed.Bead))
			return
		}
		if tr.Verb != "" && !strings.EqualFold(tr.Verb, verb) {
			writeTapV1QMPError(w, qmpErr(qmpInvalidTransition, map[string]any{
				"reason":      "target_verb_mismatch",
				"target_id":   tr.TargetID,
				"target_verb": tr.Verb,
				"verb":        verb,
			}, "target %s is bound to verb %s, not %s", tr.TargetID, tr.Verb, verb))
			return
		}
		if verb == JobVerbMerge && tr.HeadSHA != "" && parsed.HeadSHA != tr.HeadSHA {
			writeTapV1QMPError(w, qmpErr(qmpInvalidTransition, map[string]any{
				"reason":   "head_sha_drifted",
				"expected": tr.HeadSHA,
				"current":  parsed.HeadSHA,
			}, "manifest head_sha %s does not match target bound head %s", parsed.HeadSHA, tr.HeadSHA))
			return
		}
		rcpt, hasRcpt := snap.Receipts[parsed.ReceiptID]
		if !hasRcpt || rcpt == nil || !policy.allowsBead(rcpt.BeadID) {
			writeTapV1QMPError(w, qmpErr(qmpNotFound, nil, "receipt %q not found", parsed.ReceiptID))
			return
		}
		if rcpt.BeadID != parsed.Bead {
			writeTapV1QMPError(w, qmpErr(qmpInvalidTransition, map[string]any{
				"reason":       "receipt_bead_mismatch",
				"receipt_id":   rcpt.ReceiptID,
				"receipt_bead": rcpt.BeadID,
			}, "receipt %s does not belong to bead %s", rcpt.ReceiptID, parsed.Bead))
			return
		}
		if rerr := precheckV1T3ReceiptBinding(snap, tr, rcpt, parsed, verb, now); rerr != nil {
			writeTapV1QMPError(w, rerr)
			return
		}
		frozenTarget, terr := readTapV1T3TargetManifest(stateRoot, lineage, tr.RunID)
		if terr != nil {
			writeTapV1Error(w, terr)
			return
		}
		exSlot := snap.EffectSlots[waitauthority.EffectSlotKey(tr.TargetID, parsed.SlotID)]
		if ferr := validateV1T3FrozenManifestAndSlot(frozenTarget, tr, exSlot, parsed, verb); ferr != nil {
			writeTapV1QMPError(w, ferr)
			return
		}

		// Source live head observation ONLY from a trusted server-side observer
		// using verified frozen target coordinates (never unverified client
		// request fields), and only when the sink is qualified and the slot is
		// eligible (excluding EffectDisabled and Invalidated slots).
		var observedHead string
		slotEligible := true
		if exSlot != nil {
			if exSlot.Invalidated {
				slotEligible = false
			} else {
				switch exSlot.State {
				case waitauthority.EffectPlanned, waitauthority.EffectQueued:
				default:
					slotEligible = false
				}
			}
		}
		if verb == JobVerbMerge && !tr.HeadDrifted && slotEligible && sink != nil && sink.Capabilities().QualifiedFenceable() {
			if obs := st.headObserverFor(); obs != nil {
				obsRepo, obsPR := parsed.Repo, parsed.PRNumber
				if frozenTarget != nil {
					obsRepo, obsPR = frozenTarget.Repo, frozenTarget.PRNumber
				}
				liveHead, obsErr := obs(r.Context(), parsed.Bead, obsRepo, obsPR, parsed.TargetRunID)
				if obsErr != nil {
					writeTapV1QMPError(w, qmpErr(qmpUnavailable, map[string]any{
						"reason": "head_observation_unavailable",
					}, "could not observe live head for %s#%d", obsRepo, obsPR))
					return
				}
				if liveHead != "" {
					if !tapV1HeadSHA40RE.MatchString(liveHead) {
						writeTapV1QMPError(w, qmpErr(qmpUnavailable, map[string]any{
							"reason": "invalid_observed_head",
						}, "trusted head observer returned invalid SHA"))
						return
					}
					observedHead = liveHead
				}
			}
		}

		attempt := parsed.Attempt
		if attempt == 0 {
			attempt = tr.Attempt
		}
		childID := parsed.ChildInstanceID
		if childID == "" {
			childID = "chi-" + keyHash[:12]
		}
		intentKey := parsed.IntentKey
		if intentKey == "" {
			intentKey = "ik-" + keyHash[:16]
		}
		var useUntil time.Time
		if rcpt.UseUntil != nil {
			useUntil = rcpt.UseUntil.UTC()
		}
		manifest := waitconsumer.EffectManifest{
			BeadID:          parsed.Bead,
			BeadIncarnation: parsed.BeadIncarnation,
			TargetID:        parsed.TargetRunID,
			Verb:            verb,
			Kind:            parsed.EffectKind,
			Target:          parsed.Target,
			Repo:            parsed.Repo,
			PRNumber:        parsed.PRNumber,
			HeadSHA:         parsed.HeadSHA,
			BaseRef:         parsed.BaseRef,
			MergeMethod:     parsed.MergeMethod,
			TargetRole:      parsed.Role,
			WorkspaceMode:   parsed.WorkspaceMode,
			PreviewDigest:   parsed.CheckedPlanDigest,
			SlotID:          parsed.SlotID,
			ChildInstanceID: childID,
			DecisionID:      rcpt.DecisionID,
			DecisionRev:     rcpt.Rev,
			ReceiptID:       parsed.ReceiptID,
			Attempt:         attempt,
			UseUntil:        useUntil,
			IntentKey:       intentKey,
		}
		if sink == nil {
			sink = &waitconsumer.UnfenceableSink{}
		}
		consumer := waitconsumer.NewConsumer(s.v1Authority, s.v1FenceTerm, tapServerAuthorityClock{now: s.now})
		_, perr := consumer.AdmitAndExecute(r.Context(), waitconsumer.ExecuteRequest{
			Ingress:         v1T3AuthorityIngress(principalID),
			Manifest:        manifest,
			ObservedHeadSHA: observedHead,
		}, sink)
		if perr != nil {
			writeTapV1QMPError(w, qmpErrFromAuthority(perr))
			return
		}

		admitted := waitauthority.AdmissionEnvelope{
			V:              qmpVersion,
			Kind:           WorkEnvelopeKindAdmission,
			Op:             WorkOpRunSubmit,
			AuthorityGrade: waitauthority.AuthorityGradeAuthoritativeV2,
			Admission: waitauthority.AdmissionBody{
				Status:         WorkAdmissionStatusAccepted,
				RunID:          parsed.TargetRunID,
				RunKind:        WorkRunKindVerb,
				IdempotencyKey: parsed.IdempotencyKey,
				AcceptedAt:     now.Format(time.RFC3339),
				Deduped:        false,
			},
		}
		admCopy := admitted
		if werr := writeTapV1T3KeyRecord(stateRoot, keyHash, tapV1T3KeyRecord{
			V:             qmpVersion,
			Lineage:       lineage,
			PrincipalID:   principalID,
			Family:        WorkOpRunSubmit,
			Key:           parsed.IdempotencyKey,
			RequestDigest: reqDigest,
			Envelope:      &admCopy,
			AcceptedAt:    now,
		}); werr != nil {
			writeTapV1QMPError(w, qmpErr(qmpUnavailable, map[string]any{"reason": "key_store_unwritable"}, "could not persist idempotency record"))
			return
		}
		writeTapV1JSON(w, http.StatusOK, admitted)
	})
}

// ---------------------------------------------------------------------------
// POST /v1/runs/{id}/cancel (T3 H3 object-specific cancellation)

type parsedTapV1CancelRequest struct {
	IdempotencyKey string
	CorrelationTag string
	TargetKind     waitauthority.ObjectKind
	TargetID       string
	SlotID         string
	ExpectedStamp  string
	Reason         string
}

func parseTapV1CancelRequest(r *http.Request, runID string, policy TapRemoteRunPolicy) (parsedTapV1CancelRequest, error) {
	obj, err := readTapV1ClosedJSONBody(r)
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	if err := checkAllowedObjectFields(obj, "cancel", []string{
		"v", "idempotency_key", "correlation_tag", "target_kind", "target_id", "slot_id", "expected_stamp", "reason",
	}); err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	vVal, hasV := obj["v"]
	if !hasV {
		return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "v"}, `missing required "v"`)
	}
	vInt, err := parseStrictJSONInt(vVal, "v")
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	if err := qmpCheckVersion(vInt); err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	idemKey, err := requireStringField(obj, "idempotency_key", "")
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	idemKey, err = validateWorkClientKey("idempotency_key", idemKey, true)
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	corr, err := optionalStringField(obj, "correlation_tag", "")
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	if _, err := validateWorkClientKey("correlation_tag", corr, false); err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	rawKind, err := optionalStringField(obj, "target_kind", "")
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	kindStr := strings.TrimSpace(rawKind)
	if kindStr == "" {
		kindStr = WorkCancelTargetRun
	}
	switch strings.ToLower(kindStr) {
	case "answer", "receipt", "human_answer", "obligation", "run_obligation":
		return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{
			"field":  "target_kind",
			"reason": "no_cancel_human_answer_verb",
		}, "there is no verb to cancel a committed human answer, receipt, or RUN: obligation")
	case WorkCancelTargetDecisionPresentation:
		return parsedTapV1CancelRequest{}, qmpErr(qmpNotAuthorized, map[string]any{
			"field":  "target_kind",
			"reason": "device_cannot_cancel_decision_presentation",
		}, "remote devices cannot cancel or withdraw decision presentations")
	}
	var objKind waitauthority.ObjectKind
	switch kindStr {
	case WorkCancelTargetRun:
		objKind = waitauthority.ObjectRun
	case WorkCancelTargetEffectSlot:
		objKind = waitauthority.ObjectEffectSlot
	case WorkCancelTargetPendingSubmission:
		objKind = waitauthority.ObjectSubmission
	case WorkCancelTargetMessageDelivery:
		objKind = waitauthority.ObjectMessageDelivery
	default:
		return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{
			"field":   "target_kind",
			"allowed": []string{WorkCancelTargetRun, WorkCancelTargetEffectSlot, WorkCancelTargetPendingSubmission, WorkCancelTargetMessageDelivery},
		}, "unsupported cancel target_kind %q", kindStr)
	}
	// Enforce device target_kind rights ceiling BEFORE any protected lookup.
	if !policy.allowsCancelTargetKind(kindStr) {
		return parsedTapV1CancelRequest{}, qmpErr(qmpNotAuthorized, map[string]any{
			"reason":      "device_rights_ceiling_exceeded",
			"target_kind": kindStr,
		}, "device rights ceiling does not permit canceling %s", kindStr)
	}

	targetID, err := optionalStringField(obj, "target_id", "")
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	slotID, err := optionalStringField(obj, "slot_id", "")
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	switch objKind {
	case waitauthority.ObjectRun:
		if targetID == "" {
			targetID = runID
		} else if targetID != runID {
			return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{
				"field":  "target_id",
				"reason": "target_id_path_mismatch",
			}, "target_id %q does not match path run_id %q", targetID, runID)
		}
		if slotID != "" {
			return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "slot_id"}, "slot_id is only valid for target_kind=effect_slot")
		}
	case waitauthority.ObjectEffectSlot:
		if targetID == "" {
			targetID = runID
		} else if targetID != runID {
			return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{
				"field":  "target_id",
				"reason": "target_id_path_mismatch",
			}, "target_id %q does not match path run_id %q", targetID, runID)
		}
		if slotID == "" || !waitauthority.ValidateIdentifier(slotID) {
			return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{
				"field":  "slot_id",
				"reason": "missing_effect_slot_id",
			}, "target_kind=effect_slot requires a valid slot_id")
		}
	case waitauthority.ObjectSubmission, waitauthority.ObjectMessageDelivery:
		if targetID == "" || !waitauthority.ValidateIdentifier(targetID) {
			return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "target_id"}, "target_kind=%s requires explicit target_id", kindStr)
		}
		if slotID != "" {
			return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "slot_id"}, "slot_id is only valid for target_kind=effect_slot")
		}
	}

	expectedStamp, err := optionalStringField(obj, "expected_stamp", "")
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	if expectedStamp != "" && !waitauthority.ValidateTargetRef(expectedStamp) {
		return parsedTapV1CancelRequest{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "expected_stamp"}, "invalid expected_stamp")
	}
	reasonRaw, err := optionalStringField(obj, "reason", "")
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	reason, err := qmpText("reason", strings.TrimSpace(reasonRaw), delegationMaxTextRunes)
	if err != nil {
		return parsedTapV1CancelRequest{}, err
	}
	if reason == "" {
		reason = "canceled"
	}

	return parsedTapV1CancelRequest{
		IdempotencyKey: idemKey,
		CorrelationTag: corr,
		TargetKind:     objKind,
		TargetID:       targetID,
		SlotID:         slotID,
		ExpectedStamp:  expectedStamp,
		Reason:         reason,
	}, nil
}

func checkV1T3CancelScope(snap *waitauthority.StateSnapshot, runID string, parsed parsedTapV1CancelRequest, policy TapRemoteRunPolicy, principalID string) (*waitauthority.TargetRecord, *qmpError) {
	tr, ok := snap.Targets[runID]
	if !ok || tr == nil {
		return nil, qmpErr(qmpNotFound, nil, "run %s not found", runID)
	}
	if !policy.allowsBead(tr.BeadID) {
		return nil, qmpErr(qmpNotFound, nil, "run %s not found", runID)
	}
	if policy.CancelOwnOnly {
		owned := false
		for _, sub := range snap.Submissions {
			if sub != nil && sub.TargetID == runID && sub.PrincipalID == principalID {
				owned = true
				break
			}
		}
		if !owned {
			return nil, qmpErr(qmpNotFound, nil, "run %s not found", runID)
		}
	}
	switch parsed.TargetKind {
	case waitauthority.ObjectSubmission:
		sub, ok := snap.Submissions[parsed.TargetID]
		if !ok || sub == nil || sub.TargetID != runID || (policy.CancelOwnOnly && sub.PrincipalID != principalID) {
			return nil, qmpErr(qmpNotFound, nil, "submission %q not found", parsed.TargetID)
		}
	case waitauthority.ObjectMessageDelivery:
		del, ok := snap.Deliveries[parsed.TargetID]
		if !ok || del == nil || del.TargetID != runID {
			return nil, qmpErr(qmpNotFound, nil, "delivery %q not found", parsed.TargetID)
		}
	}
	return tr, nil
}

func (s *tapServer) handleV1RunCancel(w http.ResponseWriter, r *http.Request, runID string, ident tapIdentity, tapCfg TapConfig) {
	policy, principalID, ok := s.requireV1T3Auth(w, ident, tapCfg, WorkOpRunCancel)
	if !ok {
		return
	}
	if !policy.AllowCancel {
		s.journalRefusal("", fmt.Sprintf("device %q denied run.cancel by policy", policy.Device))
		writeTapV1QMPError(w, qmpErr(qmpNotAuthorized, map[string]any{
			"reason": "device_rights_ceiling_exceeded",
		}, "device is not authorized to cancel runs"))
		return
	}
	if _, err := parseTapV1Query(r.URL.RawQuery); err != nil {
		writeTapV1Error(w, err)
		return
	}
	if !waitauthority.ValidateRunID(runID) {
		writeTapV1QMPError(w, qmpErr(qmpInvalidRequest, map[string]any{
			"field":  "run_id",
			"reason": "invalid_format",
		}, "invalid canonical run_id %q", runID))
		return
	}
	if !strings.HasPrefix(runID, "run-a-") {
		writeTapV1QMPError(w, qmpErr(qmpUnsupportedAuthority, map[string]any{
			"run_id":             runID,
			"reason":             "legacy_store_read_only",
			"required_authority": WorkAuthorityV2,
		}, "remote cancel operates on authoritative run-a-* targets only; legacy stores are immutable"))
		return
	}

	parsed, err := parseTapV1CancelRequest(r, runID, policy)
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	fullDigest, err := canonicalT3RequestDigest(map[string]any{
		"expected_stamp": parsed.ExpectedStamp,
		"reason":         parsed.Reason,
		"run_id":         runID,
		"slot_id":        parsed.SlotID,
		"target_id":      parsed.TargetID,
		"target_kind":    string(parsed.TargetKind),
	})
	if err != nil {
		writeTapV1Error(w, err)
		return
	}

	now := s.now().UTC()
	snapPre, qerr := s.checkV1T3AuthorityReady(now)
	if qerr != nil {
		writeTapV1QMPError(w, qerr)
		return
	}
	stateRoot := s.v1ResolveStateDir()
	unifiedKeyHash := waitauthority.HashIdempotencyKey(snapPre.Meta.HistoryLineage, principalID, WorkOpRunCancel, parsed.IdempotencyKey)

	withTapV1T3RunCancelMemLock(stateRoot, runID, func() {
		withTapV1T3KeyMemLock(stateRoot, unifiedKeyHash, func() {
			now = s.now().UTC()
			snap, qerr := s.checkV1T3AuthorityReady(now)
			if qerr != nil {
				writeTapV1QMPError(w, qerr)
				return
			}
			tr, scopeErr := checkV1T3CancelScope(snap, runID, parsed, policy, principalID)
			if scopeErr != nil {
				writeTapV1QMPError(w, scopeErr)
				return
			}

			lineage := snap.Meta.HistoryLineage
			diskRec, rerr := readTapV1T3KeyRecord(stateRoot, unifiedKeyHash, lineage, principalID, WorkOpRunCancel, parsed.IdempotencyKey)
			if rerr != nil {
				writeTapV1Error(w, rerr)
				return
			}
			if diskRec != nil && diskRec.RequestDigest != fullDigest {
				writeTapV1QMPError(w, qmpErr(qmpKeyConflict, map[string]any{
					"idempotency_key": parsed.IdempotencyKey,
					"operation":       WorkOpRunCancel,
				}, "idempotency_key %q was already used with a different cancel payload", parsed.IdempotencyKey))
				return
			}

			// Check all 4 object.cancel.<kind> buckets in ApplyWait's idempotency
			// store so reusing an idempotency_key while switching target_kind
			// always fails 409 key_conflict even without a prior HTTP T3 record.
			allCancelKinds := []waitauthority.ObjectKind{
				waitauthority.ObjectRun,
				waitauthority.ObjectEffectSlot,
				waitauthority.ObjectSubmission,
				waitauthority.ObjectMessageDelivery,
			}
			for _, kind := range allCancelKinds {
				if kind == parsed.TargetKind {
					continue
				}
				otherHash := waitauthority.HashIdempotencyKey(lineage, principalID, "object.cancel."+string(kind), parsed.IdempotencyKey)
				if _, hasOther := snap.Idempotency[otherHash]; hasOther {
					writeTapV1QMPError(w, qmpErr(qmpKeyConflict, map[string]any{
						"idempotency_key": parsed.IdempotencyKey,
						"operation":       WorkOpRunCancel,
					}, "idempotency_key %q was already used for a different cancel target_kind", parsed.IdempotencyKey))
					return
				}
			}

			sameKindHash := waitauthority.HashIdempotencyKey(lineage, principalID, "object.cancel."+string(parsed.TargetKind), parsed.IdempotencyKey)
			existingSnap, hasSameKind := snap.Idempotency[sameKindHash]
			engineDigest := waitauthority.SHA256Digest([]byte(string(parsed.TargetKind) + ":" + parsed.TargetID + ":" + parsed.SlotID))
			if hasSameKind && existingSnap.RequestDigest != engineDigest {
				writeTapV1QMPError(w, qmpErr(qmpKeyConflict, map[string]any{
					"idempotency_key": parsed.IdempotencyKey,
					"operation":       WorkOpRunCancel,
				}, "idempotency_key %q was already used with a different cancel target", parsed.IdempotencyKey))
				return
			}

			isExactReplay := (diskRec != nil && diskRec.RequestDigest == fullDigest && hasSameKind) ||
				(diskRec == nil && hasSameKind && existingSnap.RequestDigest == engineDigest)

			// Enforce non-empty expected_stamp uniformly across ALL FOUR target
			// kinds (run, effect_slot, pending_submission, message_delivery) on
			// non-replay requests.
			expectedStamp := parsed.ExpectedStamp
			if !isExactReplay && expectedStamp != "" {
				gotStamp := fmt.Sprintf("cancel_gen:%d", tr.CancelGen)
				if expectedStamp != gotStamp && expectedStamp != tr.RunID {
					writeTapV1QMPError(w, qmpErr(qmpInvalidTransition, map[string]any{
						"reason":         "expected_stamp_mismatch",
						"expected_stamp": expectedStamp,
						"actual_stamp":   gotStamp,
					}, "cancel target %q refused: expected stamp %q does not match %q", runID, expectedStamp, gotStamp))
					return
				}
			}
			if isExactReplay {
				// Verified exact-key replay: bypass live cancel_gen comparison since
				// the winning cancel already advanced cancel_gen.
				expectedStamp = ""
			}

			consumer := waitconsumer.NewConsumer(s.v1Authority, s.v1FenceTerm, tapServerAuthorityClock{now: s.now})
			rec, perr := consumer.CancelObject(r.Context(), waitconsumer.CancelRequest{
				Ingress:        v1T3AuthorityIngress(principalID),
				TargetKind:     parsed.TargetKind,
				TargetID:       parsed.TargetID,
				SlotID:         parsed.SlotID,
				BeadID:         tr.BeadID,
				ExpectedStamp:  expectedStamp,
				Reason:         parsed.Reason,
				IdempotencyKey: parsed.IdempotencyKey,
			})
			if perr != nil {
				writeTapV1QMPError(w, qmpErrFromAuthority(perr))
				return
			}

			if diskRec == nil {
				if werr := writeTapV1T3KeyRecord(stateRoot, unifiedKeyHash, tapV1T3KeyRecord{
					V:             qmpVersion,
					Lineage:       lineage,
					PrincipalID:   principalID,
					Family:        WorkOpRunCancel,
					Key:           parsed.IdempotencyKey,
					RequestDigest: fullDigest,
					RunID:         runID,
					TargetKind:    string(rec.TargetKind),
					TargetID:      rec.TargetID,
					SlotID:        parsed.SlotID,
					CancelID:      rec.CancelID,
					Disposition:   rec.Disposition,
					AcceptedAt:    rec.CreatedAt.UTC(),
				}); werr != nil {
					writeTapV1QMPError(w, qmpErr(qmpUnavailable, map[string]any{"reason": "key_store_unwritable"}, "could not persist cancel idempotency record"))
					return
				}
			}

			admStatus := WorkAdmissionStatusCanceled
			if rec.Disposition == "delivery_unknown" {
				admStatus = WorkAdmissionStatusIndeterminate
			}
			wireTargetKind := string(rec.TargetKind)
			if rec.TargetKind == waitauthority.ObjectSubmission {
				wireTargetKind = WorkCancelTargetPendingSubmission
			}
			writeTapV1JSON(w, http.StatusOK, WorkAdmissionEnvelope{
				V:              qmpVersion,
				Kind:           WorkEnvelopeKindAdmission,
				Op:             WorkOpRunCancel,
				AuthorityGrade: WorkAuthorityV2,
				Admission: WorkAdmission{
					Status:         admStatus,
					RunID:          runID,
					RunKind:        tr.RunKind,
					Verb:           tr.Verb,
					IdempotencyKey: parsed.IdempotencyKey,
					AcceptedAt:     rec.CreatedAt.UTC(),
					Deduped:        isExactReplay,
				},
				Cancel: &WorkCancelDisposition{
					CancelID:    rec.CancelID,
					TargetKind:  wireTargetKind,
					TargetID:    rec.TargetID,
					SlotID:      parsed.SlotID,
					Disposition: rec.Disposition,
				},
			})
		})
	})
}
