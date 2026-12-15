package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gunzipSingleMember decompresses a strictly single-member RFC 1952 gzip
// payload. Disabling Multistream and asserting zero unread trailing bytes
// matches Chromium/Brave decoding, which stops at Z_STREAM_END of member #1.
func gunzipSingleMember(body []byte) ([]byte, error) {
	br := bytes.NewReader(body)
	gr, err := gzip.NewReader(br)
	if err != nil {
		return nil, fmt.Errorf("gzip.NewReader: %w", err)
	}
	gr.Multistream(false)
	out, readErr := io.ReadAll(gr)
	closeErr := gr.Close()
	if readErr != nil {
		return nil, fmt.Errorf("gunzip ReadAll (single member): %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("gunzip Close: %w", closeErr)
	}
	if rem := br.Len(); rem != 0 {
		return nil, fmt.Errorf("gzip payload contains %d unread trailing bytes after first RFC 1952 member (total=%d decoded=%d)", rem, len(body), len(out))
	}
	return out, nil
}

func gunzipBody(t *testing.T, body []byte) []byte {
	t.Helper()
	out, err := gunzipSingleMember(body)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func extractDeskCSPNonces(t *testing.T, htmlBody string) (metaNonce, styleNonce, scriptNonce string) {
	t.Helper()
	reMeta := regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]+)"`)
	reMetaNonce := regexp.MustCompile(`'nonce-([A-Za-z0-9+/=_-]+)'`)
	reStyle := regexp.MustCompile(`<style nonce="([A-Za-z0-9+/=_-]+)">`)
	reScript := regexp.MustCompile(`<script nonce="([A-Za-z0-9+/=_-]+)">`)
	mTag := reMeta.FindStringSubmatch(htmlBody)
	var m1 []string
	if mTag != nil {
		m1 = reMetaNonce.FindStringSubmatch(html.UnescapeString(mTag[1]))
	}
	m2 := reStyle.FindStringSubmatch(htmlBody)
	m3 := reScript.FindStringSubmatch(htmlBody)
	if m1 == nil || m2 == nil || m3 == nil {
		t.Fatalf("missing CSP nonces in HTML (meta=%v style=%v script=%v)", m1 != nil, m2 != nil, m3 != nil)
	}
	return m1[1], m2[1], m3[1]
}

func newDeskCacheTestServer(t *testing.T, devices []string, inbox *tapInboxEnv, whois func(string) (tapIdentity, error)) (*tapServer, *atomic.Pointer[time.Time]) {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_STORE", "")
	t.Setenv("QUARTERMASTER_PG_URL", "")
	t.Setenv("QUARTERMASTER_STORE_PG_URL", "")

	cfg := Config{
		Operator: "operator",
		Autonomy: AutonomyConfig{Level: 2, Max: 7},
		Tap: TapConfig{
			Enabled: true,
			Devices: devices,
		},
	}
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, inbox)
	if err != nil {
		t.Fatalf("newTapServerWithConfig: %v", err)
	}
	s.base = tapGuardName
	s.whois = whois
	s.selfIdentity = func() (tapSelfIdentity, error) {
		return tapSelfIdentity{IPs: []net.IP{net.ParseIP("100.64.0.1")}, Device: "workstation"}, nil
	}
	s.tapPolicy = func() (TapConfig, error) { return cfg.Tap, nil }
	clk := &atomic.Pointer[time.Time]{}
	baseNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	clk.Store(&baseNow)
	s.now = func() time.Time { return *clk.Load() }
	return s, clk
}

func TestTapDeskCacheViewerIsolationAndFreshNonces(t *testing.T) {
	var nonClosedCalls atomic.Int64
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	beads := []Bead{
		{ID: "work-101", Title: "Cache viewer isolation check", Status: StatusInProgress, Priority: 1, UpdatedAt: now.Add(-time.Hour)},
		{ID: "work-102", Title: "Needs review decision", Status: StatusNeedsMe, Priority: 2, Notes: "QUESTION: Ship?\nOPTIONS: 1. Yes\nCLASS: 2", UpdatedAt: now.Add(-2 * time.Hour)},
	}
	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			nonClosedCalls.Add(1)
			return beads, nil
		},
		closed:    func() ([]Bead, error) { return nil, nil },
		agents:    func() ([]Agent, error) { return nil, nil },
		loadState: func() TickerState { return TickerState{} },
	}
	whois := func(ip string) (tapIdentity, error) {
		switch ip {
		case "100.64.1.10":
			return tapIdentity{Device: "phone-a", User: "alice@example.test"}, nil
		case "100.64.1.20":
			return tapIdentity{Device: "phone-b", User: "bob@example.test"}, nil
		default:
			return tapIdentity{}, fmt.Errorf("unknown peer %s", ip)
		}
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone-a", "phone-b"}, inbox, whois)

	// Viewer A warms the snapshot cache via /desk.json (gzip).
	recA := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.1.10:50001")
	if recA.Code != http.StatusOK {
		t.Fatalf("viewer A /desk.json = %d, want 200", recA.Code)
	}
	if recA.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("viewer A Content-Encoding = %q, want gzip", recA.Header().Get("Content-Encoding"))
	}
	etagA := recA.Header().Get("ETag")
	if etagA == "" {
		t.Fatal("viewer A missing ETag")
	}
	var snapA inboxSnapshot
	if err := json.Unmarshal(gunzipBody(t, recA.Body.Bytes()), &snapA); err != nil {
		t.Fatalf("unmarshal viewer A: %v", err)
	}
	if snapA.Viewer.Device != "phone-a" || snapA.Viewer.User != "alice@example.test" || snapA.Viewer.SelfHost {
		t.Fatalf("viewer A identity mismatch: %+v", snapA.Viewer)
	}

	// Viewer B hits the warm snapshot cache with Viewer A's ETag: MUST NOT get 304 and MUST see viewer B's own identity.
	recB := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
		"If-None-Match", etagA,
	), "100.64.1.20:50002")
	if recB.Code != http.StatusOK {
		t.Fatalf("viewer B with viewer A ETag = %d, want 200 (never 304 across viewers)", recB.Code)
	}
	etagB := recB.Header().Get("ETag")
	if etagB == "" || etagB == etagA {
		t.Fatalf("viewer B ETag = %q must differ from viewer A ETag = %q", etagB, etagA)
	}
	var snapB inboxSnapshot
	if err := json.Unmarshal(gunzipBody(t, recB.Body.Bytes()), &snapB); err != nil {
		t.Fatalf("unmarshal viewer B: %v", err)
	}
	if snapB.Viewer.Device != "phone-b" || snapB.Viewer.User != "bob@example.test" {
		t.Fatalf("viewer B leaked viewer A identity: %+v", snapB.Viewer)
	}

	// Also verify self-host overlay isolates Viewer.SelfHost, PasskeyLabel, and Autonomy.SelfHost
	// without rebuilding the cached base snapshot.
	base, err := s.getOrBuildInboxBase(context.Background(), now)
	if err != nil {
		t.Fatalf("getOrBuildInboxBase: %v", err)
	}
	selfSnap := s.applyInboxViewer(base, tapIdentity{
		Device:       "workstation",
		User:         "owner@example.test",
		SelfHost:     true,
		PasskeyLabel: "Security Key",
	})
	remoteSnap := s.applyInboxViewer(base, tapIdentity{
		Device: "phone-a",
		User:   "alice@example.test",
	})
	if !selfSnap.Viewer.SelfHost || selfSnap.Viewer.PasskeyLabel != "Security Key" || selfSnap.Autonomy == nil || !selfSnap.Autonomy.SelfHost {
		t.Fatalf("self-host overlay missing expected flags: viewer=%+v autonomy=%+v", selfSnap.Viewer, selfSnap.Autonomy)
	}
	if remoteSnap.Viewer.SelfHost || remoteSnap.Viewer.PasskeyLabel != "" || remoteSnap.Autonomy == nil || remoteSnap.Autonomy.SelfHost {
		t.Fatalf("remote overlay polluted by self-host flags: viewer=%+v autonomy=%+v", remoteSnap.Viewer, remoteSnap.Autonomy)
	}

	// Base snapshot should have been built exactly once across all warm viewer requests.
	if got := nonClosedCalls.Load(); got != 1 {
		t.Fatalf("nonClosed called %d times, want 1 (warm base shared across viewers)", got)
	}

	// Warm GET /desk HTML for Viewer A and Viewer B must carry isolated viewer footers
	// and brand-new per-request CSP nonces on every response.
	seenNonces := map[string]bool{}
	for i, tc := range []struct {
		addr   string
		device string
		gzip   bool
	}{
		{"100.64.1.10:50011", "phone-a", true},
		{"100.64.1.10:50012", "phone-a", true},
		{"100.64.1.20:50013", "phone-b", true},
		{"100.64.1.20:50014", "phone-b", false},
	} {
		var hdrs http.Header
		if tc.gzip {
			hdrs = tapGuardHeaders("Accept-Encoding", "gzip")
		}
		rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, hdrs, tc.addr)
		if rec.Code != http.StatusOK {
			t.Fatalf("req %d GET /desk = %d, want 200", i, rec.Code)
		}
		var htmlStr string
		if tc.gzip {
			if rec.Header().Get("Content-Encoding") != "gzip" {
				t.Fatalf("req %d missing gzip Content-Encoding", i)
			}
			htmlStr = string(gunzipBody(t, rec.Body.Bytes()))
		} else {
			if rec.Header().Get("Content-Encoding") != "" {
				t.Fatalf("req %d unexpected Content-Encoding %q", i, rec.Header().Get("Content-Encoding"))
			}
			htmlStr = rec.Body.String()
		}
		if !strings.Contains(htmlStr, "from "+tc.device) {
			t.Fatalf("req %d HTML missing viewer device %q", i, tc.device)
		}
		other := "phone-b"
		if tc.device == "phone-b" {
			other = "phone-a"
		}
		if strings.Contains(htmlStr, "from "+other) {
			t.Fatalf("req %d HTML leaked other viewer %q", i, other)
		}
		metaN, styleN, scriptN := extractDeskCSPNonces(t, htmlStr)
		if metaN != styleN || styleN != scriptN {
			t.Fatalf("req %d mismatched nonces within response: meta=%q style=%q script=%q", i, metaN, styleN, scriptN)
		}
		if seenNonces[metaN] {
			t.Fatalf("req %d reused CSP nonce %q across requests", i, metaN)
		}
		seenNonces[metaN] = true
	}
	if got := nonClosedCalls.Load(); got != 1 {
		t.Fatalf("nonClosed called %d times after warm HTML requests, want 1", got)
	}
}

func TestTapDeskCacheAuthBeforeCacheAnd304(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	var allowedMu sync.RWMutex
	allowedDevices := []string{"phone"}

	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			return []Bead{{ID: "work-201", Title: "Active task", Status: StatusInProgress, UpdatedAt: now}}, nil
		},
		closed:    func() ([]Bead, error) { return nil, nil },
		agents:    func() ([]Agent, error) { return nil, nil },
		loadState: func() TickerState { return TickerState{} },
	}
	whois := func(ip string) (tapIdentity, error) {
		switch ip {
		case "100.64.2.10":
			return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
		case "100.64.2.99":
			return tapIdentity{Device: "stranger", User: "stranger@example.test"}, nil
		default:
			return tapIdentity{}, fmt.Errorf("unknown peer %s", ip)
		}
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)
	s.tapPolicy = func() (TapConfig, error) {
		allowedMu.RLock()
		defer allowedMu.RUnlock()
		return TapConfig{Enabled: true, Devices: append([]string(nil), allowedDevices...)}, nil
	}

	// Warm /desk and /desk.json as authorized phone and capture ETag.
	warmHTML := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.2.10:50001")
	if warmHTML.Code != http.StatusOK {
		t.Fatalf("warm /desk = %d, want 200", warmHTML.Code)
	}
	warmJSON := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.2.10:50001")
	if warmJSON.Code != http.StatusOK {
		t.Fatalf("warm /desk.json = %d, want 200", warmJSON.Code)
	}
	etag := warmJSON.Header().Get("ETag")
	if etag == "" {
		t.Fatal("warm /desk.json missing ETag")
	}

	// Authorized conditional GET returns 304 with required security headers.
	rec304 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
		"If-None-Match", etag,
	), "100.64.2.10:50001")
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("authorized If-None-Match = %d, want 304", rec304.Code)
	}
	if rec304.Body.Len() != 0 {
		t.Fatalf("304 response body len = %d, want 0", rec304.Body.Len())
	}
	for hdr, want := range map[string]string{
		"Cache-Control":          "no-store",
		"X-Frame-Options":        "DENY",
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        tapReferrerPolicy,
		"Vary":                   "Accept-Encoding",
		"ETag":                   etag,
	} {
		if got := rec304.Header().Get(hdr); got != want {
			t.Errorf("304 header %s = %q, want %q", hdr, got, want)
		}
	}

	// Weak ETag match (RFC 9110) on the matching representation also yields 304 for authorized viewer.
	recWeak304 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
		"If-None-Match", "W/"+etag,
	), "100.64.2.10:50001")
	if recWeak304.Code != http.StatusNotModified {
		t.Fatalf("authorized weak If-None-Match = %d, want 304", recWeak304.Code)
	}

	// Non-tailnet peer sending the cached ETag MUST fail closed with 403 (never 304).
	recNonTailnet := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
		"If-None-Match", etag,
	), "192.0.2.55:50002")
	if recNonTailnet.Code != http.StatusForbidden {
		t.Fatalf("non-tailnet with cached ETag = %d, want 403", recNonTailnet.Code)
	}

	// Non-allowlisted tailnet device sending cached ETag MUST fail closed with 403.
	recStranger := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
		"If-None-Match", etag,
	), "100.64.2.99:50003")
	if recStranger.Code != http.StatusForbidden {
		t.Fatalf("non-allowlisted device with cached ETag = %d, want 403", recStranger.Code)
	}

	// Live device revocation MUST immediately reject both /desk and /desk.json (even with cached ETag).
	allowedMu.Lock()
	allowedDevices = nil
	allowedMu.Unlock()

	recRevokedJSON := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
		"If-None-Match", etag,
	), "100.64.2.10:50004")
	if recRevokedJSON.Code != http.StatusForbidden {
		t.Fatalf("revoked device /desk.json with ETag = %d, want 403", recRevokedJSON.Code)
	}
	recRevokedHTML := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
	), "100.64.2.10:50004")
	if recRevokedHTML.Code != http.StatusForbidden {
		t.Fatalf("revoked device /desk = %d, want 403", recRevokedHTML.Code)
	}
}

func TestTapDeskCacheGzipNegotiationAndCompactJSON(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			return []Bead{{ID: "work-301", Title: "Compression check", Status: StatusInProgress, UpdatedAt: now}}, nil
		},
		closed:    func() ([]Bead, error) { return nil, nil },
		agents:    func() ([]Agent, error) { return nil, nil },
		loadState: func() TickerState { return TickerState{} },
	}
	whois := func(string) (tapIdentity, error) {
		return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)

	// Explicit gzip;q=0 must serve uncompressed bytes with Vary: Accept-Encoding.
	recRaw := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip;q=0",
	), "100.64.3.10:50001")
	if recRaw.Code != http.StatusOK {
		t.Fatalf("raw /desk.json = %d, want 200", recRaw.Code)
	}
	if recRaw.Header().Get("Content-Encoding") != "" {
		t.Fatalf("gzip;q=0 returned Content-Encoding %q", recRaw.Header().Get("Content-Encoding"))
	}
	if recRaw.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want Accept-Encoding", recRaw.Header().Get("Vary"))
	}
	if bytes.Contains(recRaw.Body.Bytes(), []byte("\n  ")) {
		t.Fatal("/desk.json body still contains pretty-print indentation")
	}

	// Gzipped /desk.json decompresses identically to uncompressed JSON.
	recGz := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "br, gzip;q=0.8",
	), "100.64.3.10:50001")
	if recGz.Code != http.StatusOK || recGz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip /desk.json = %d ce=%q", recGz.Code, recGz.Header().Get("Content-Encoding"))
	}
	if !bytes.Equal(gunzipBody(t, recGz.Body.Bytes()), recRaw.Body.Bytes()) {
		t.Fatal("gunzipped /desk.json differs from uncompressed /desk.json")
	}
	if recGz.Body.Len() >= recRaw.Body.Len() {
		t.Errorf("expected gzip JSON (%d) to be smaller than raw (%d)", recGz.Body.Len(), recRaw.Body.Len())
	}

	// Gzipped /desk HTML (single-member RFC 1952) decompresses cleanly to full document.
	recHTMLGz := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
	), "100.64.3.10:50001")
	if recHTMLGz.Code != http.StatusOK || recHTMLGz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip /desk = %d ce=%q", recHTMLGz.Code, recHTMLGz.Header().Get("Content-Encoding"))
	}
	plainHTML := string(gunzipBody(t, recHTMLGz.Body.Bytes()))
	if !strings.HasPrefix(plainHTML, "<!DOCTYPE html>") || !strings.HasSuffix(plainHTML, "</html>") {
		t.Fatalf("decompressed HTML missing document envelope (len=%d)", len(plainHTML))
	}
	if !strings.Contains(plainHTML, "work-301") {
		t.Fatal("decompressed HTML missing expected bead work-301")
	}
}

type failingWriter struct {
	failAfter int
	written   int
	err       error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.written+len(p) > w.failAfter {
		return 0, w.err
	}
	w.written += len(p)
	return len(p), nil
}

type panickingWriter struct{}

func (panickingWriter) Write([]byte) (int, error) {
	panic("injected gzip writer panic")
}

func TestTapDeskSingleMemberGzipCompatibility(t *testing.T) {
	// Self-check: verify the single-member decoder catches concatenated multi-member gzip.
	m1, err := gzipBytesFast([]byte("<!DOCTYPE html><head></head>"))
	if err != nil {
		t.Fatalf("gzipBytesFast m1: %v", err)
	}
	m2, err := gzipBytesFast([]byte("<body>content</body></html>"))
	if err != nil {
		t.Fatalf("gzipBytesFast m2: %v", err)
	}
	concat := append(append([]byte(nil), m1...), m2...)
	if _, err := gunzipSingleMember(concat); err == nil {
		t.Fatal("gunzipSingleMember unexpectedly accepted concatenated 2-member gzip")
	}

	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	beads := []Bead{
		{
			ID:        "work-1001",
			Title:     "Single-member gzip question check",
			Status:    StatusNeedsMe,
			Priority:  1,
			Notes:     "QUESTION: Proceed?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 2",
			UpdatedAt: now.Add(-15 * time.Minute),
		},
		{
			ID:        "work-1002",
			Title:     "Single-member gzip active task",
			Status:    StatusInProgress,
			Priority:  1,
			UpdatedAt: now.Add(-30 * time.Minute),
		},
		{
			ID:        "work-1003",
			Title:     "Single-member gzip stale task",
			Status:    StatusOpen,
			Priority:  3,
			UpdatedAt: now.Add(-14 * 24 * time.Hour),
		},
	}
	dlgs := []Delegation{
		{
			ID:        "dlg-100000000001",
			State:     "working",
			Goal:      "Single-member gzip delegation goal",
			UpdatedAt: now.Add(-5 * time.Minute),
		},
	}
	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed:                 func() ([]Bead, error) { return beads, nil },
		closed:                    func() ([]Bead, error) { return nil, nil },
		agents:                    func() ([]Agent, error) { return nil, nil },
		loadState:                 func() TickerState { return TickerState{} },
		listDelegations:           func() ([]Delegation, error) { return dlgs, nil },
	}
	whois := func(string) (tapIdentity, error) {
		return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)

	// Gzipped GET /desk (attempt 0 = cold cache miss, attempt 1 = warm cache hit)
	// MUST emit strictly 1 RFC 1952 gzip member containing the entire document.
	decodedAttempts := make([]string, 0, 2)
	gzNonces := make([]string, 0, 2)
	var lastGzBodyLen int
	for attempt := 0; attempt < 2; attempt++ {
		recGz := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, tapGuardHeaders(
			"Accept-Encoding", "gzip, deflate, br",
		), "100.64.12.10:50002")
		if recGz.Code != http.StatusOK {
			t.Fatalf("attempt %d gzip GET /desk = %d, want 200", attempt, recGz.Code)
		}
		if recGz.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("attempt %d Content-Encoding = %q, want gzip", attempt, recGz.Header().Get("Content-Encoding"))
		}
		if recGz.Header().Get("Vary") != "Accept-Encoding" {
			t.Fatalf("attempt %d Vary = %q, want Accept-Encoding", attempt, recGz.Header().Get("Vary"))
		}
		if recGz.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("attempt %d Cache-Control = %q, want no-store", attempt, recGz.Header().Get("Cache-Control"))
		}
		if gotCL := recGz.Header().Get("Content-Length"); gotCL != strconv.Itoa(recGz.Body.Len()) {
			t.Fatalf("attempt %d gzip GET /desk Content-Length = %q, want %d", attempt, gotCL, recGz.Body.Len())
		}

		// Explicitly decode with Multistream(false) and assert 0 unread trailing bytes on bytes.Reader.
		br := bytes.NewReader(recGz.Body.Bytes())
		gz, err := gzip.NewReader(br)
		if err != nil {
			t.Fatalf("attempt %d gzip.NewReader: %v", attempt, err)
		}
		gz.Multistream(false)
		decoded, readErr := io.ReadAll(gz)
		closeErr := gz.Close()
		if readErr != nil {
			t.Fatalf("attempt %d single-member ReadAll: %v", attempt, readErr)
		}
		if closeErr != nil {
			t.Fatalf("attempt %d single-member Close: %v", attempt, closeErr)
		}
		if br.Len() != 0 {
			t.Fatalf("attempt %d /desk gzip has %d unread trailing bytes after member #1 (multi-member stream breaks Chromium/Brave)", attempt, br.Len())
		}

		plainHTML := string(decoded)
		if !strings.HasPrefix(plainHTML, "<!DOCTYPE html>") || !strings.HasSuffix(plainHTML, "</html>") {
			t.Fatalf("attempt %d decoded HTML missing document envelope (len=%d)", attempt, len(plainHTML))
		}
		cssSample := strings.TrimSpace(string(tapInboxInlineCSS()))
		if len(cssSample) > 64 {
			cssSample = cssSample[:64]
		}
		jsSample := strings.TrimSpace(string(tapInboxInlineJS()))
		if len(jsSample) > 64 {
			jsSample = jsSample[:64]
		}
		for _, want := range []string{
			cssSample,
			"</style>\n</head>\n<body>",
			`<main id="qm-shell"`,
			`id="desk"`,
			"work-1001",
			"dlg-100000000001",
			"work-1002",
			"work-1003",
			`id="fleet"`,
			"</main>",
			`<footer class="app-footer">`,
			"from phone",
			jsSample,
			"</script>\n</body>\n</html>",
		} {
			if !strings.Contains(plainHTML, want) {
				t.Errorf("attempt %d decoded single-member /desk HTML missing %q", attempt, want)
			}
		}

		gzNonce, styleN, scriptN := extractDeskCSPNonces(t, plainHTML)
		if gzNonce != styleN || styleN != scriptN {
			t.Fatalf("attempt %d mismatched CSP nonces: meta=%q style=%q script=%q", attempt, gzNonce, styleN, scriptN)
		}
		decodedAttempts = append(decodedAttempts, plainHTML)
		gzNonces = append(gzNonces, gzNonce)
		lastGzBodyLen = recGz.Body.Len()
	}

	// Uncompressed GET /desk on the same warm base snapshot must match both cold and warm gzip payloads
	// byte-for-byte once the fresh per-request CSP nonce is normalized.
	recRaw := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip;q=0",
	), "100.64.12.10:50001")
	if recRaw.Code != http.StatusOK || recRaw.Header().Get("Content-Encoding") != "" {
		t.Fatalf("identity GET /desk = %d ce=%q", recRaw.Code, recRaw.Header().Get("Content-Encoding"))
	}
	if gotCL := recRaw.Header().Get("Content-Length"); gotCL != strconv.Itoa(recRaw.Body.Len()) {
		t.Fatalf("identity GET /desk Content-Length = %q, want %d", gotCL, recRaw.Body.Len())
	}
	rawHTML := recRaw.Body.String()
	rawNonce, _, _ := extractDeskCSPNonces(t, rawHTML)
	if lastGzBodyLen >= recRaw.Body.Len() {
		t.Fatalf("gzip /desk (%d) not smaller than uncompressed (%d)", lastGzBodyLen, recRaw.Body.Len())
	}
	for i, plainHTML := range decodedAttempts {
		if strings.ReplaceAll(plainHTML, gzNonces[i], "NONCE") != strings.ReplaceAll(rawHTML, rawNonce, "NONCE") {
			t.Fatalf("attempt %d decoded single-member gzip HTML diverged from uncompressed GET /desk", i)
		}
	}

	// HEAD /desk with Accept-Encoding: gzip must return accurate gzipped Content-Length and empty body.
	recHeadGz := doDeskReq(s, http.MethodHead, tapGuardName+"/desk", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
	), "100.64.12.10:50003")
	if recHeadGz.Code != http.StatusOK {
		t.Fatalf("HEAD /desk (gzip) = %d, want 200", recHeadGz.Code)
	}
	if recHeadGz.Body.Len() != 0 {
		t.Fatalf("HEAD /desk (gzip) body len = %d, want 0", recHeadGz.Body.Len())
	}
	if recHeadGz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("HEAD /desk (gzip) Content-Encoding = %q, want gzip", recHeadGz.Header().Get("Content-Encoding"))
	}
	if recHeadGz.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("HEAD /desk (gzip) Vary = %q, want Accept-Encoding", recHeadGz.Header().Get("Vary"))
	}
	headCL, err := strconv.Atoi(recHeadGz.Header().Get("Content-Length"))
	if err != nil || headCL <= 0 {
		t.Fatalf("HEAD /desk (gzip) invalid Content-Length = %q (err=%v)", recHeadGz.Header().Get("Content-Length"), err)
	}
	if headCL >= recRaw.Body.Len() {
		t.Fatalf("HEAD /desk (gzip) Content-Length = %d must be smaller than uncompressed %d", headCL, recRaw.Body.Len())
	}
	diff := headCL - lastGzBodyLen
	if diff < 0 {
		diff = -diff
	}
	if diff > 64 {
		t.Fatalf("HEAD /desk (gzip) Content-Length = %d drifted by %d bytes from GET gzipped length %d", headCL, diff, lastGzBodyLen)
	}

	// Verify exact byte-for-byte parity between gzipPartsLenFast (HEAD) and gzipPartsFast (GET) on identical 6 HTML parts.
	base, err := s.getOrBuildInboxBase(context.Background(), now)
	if err != nil {
		t.Fatalf("getOrBuildInboxBase: %v", err)
	}
	hdrBytes, bodyBytes, ok := base.getCachedHTMLParts(false)
	if !ok {
		t.Fatal("expected warm cached HTML parts")
	}
	ident := tapIdentity{Device: "phone", User: "operator@example.test"}
	fixedNonce := "fixed-nonce-exact-len22"
	sameParts := [6][]byte{
		buildDeskHeadPrefix(base, fixedNonce, tapInboxMetaCSP(fixedNonce)),
		tapInboxCSSRaw,
		hdrBytes,
		bodyBytes,
		buildDeskFooterAndScriptOpen(base, ident, fixedNonce),
		tapInboxJSTailRaw,
	}
	getBytes, getLen, err := prepareDeskHTMLResponse(http.MethodGet, true, sameParts)
	if err != nil {
		t.Fatalf("prepareDeskHTMLResponse GET: %v", err)
	}
	headBytes, exactHeadLen, err := prepareDeskHTMLResponse(http.MethodHead, true, sameParts)
	if err != nil {
		t.Fatalf("prepareDeskHTMLResponse HEAD: %v", err)
	}
	if headBytes != nil {
		t.Fatalf("prepareDeskHTMLResponse HEAD returned non-nil body buffer (%d bytes)", len(headBytes))
	}
	if exactHeadLen != getLen || getLen != len(getBytes) {
		t.Fatalf("HEAD gzipped Content-Length %d != GET gzipped length %d (buf=%d)", exactHeadLen, getLen, len(getBytes))
	}
	if _, err := gunzipSingleMember(getBytes); err != nil {
		t.Fatalf("prepareDeskHTMLResponse GET single-member check: %v", err)
	}

	// HEAD /desk without gzip must return exact uncompressed Content-Length and empty body.
	recHeadRaw := doDeskReq(s, http.MethodHead, tapGuardName+"/desk", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip;q=0",
	), "100.64.12.10:50004")
	if recHeadRaw.Code != http.StatusOK || recHeadRaw.Body.Len() != 0 || recHeadRaw.Header().Get("Content-Encoding") != "" {
		t.Fatalf("HEAD /desk (identity) = %d body=%d ce=%q", recHeadRaw.Code, recHeadRaw.Body.Len(), recHeadRaw.Header().Get("Content-Encoding"))
	}
	if gotCL := recHeadRaw.Header().Get("Content-Length"); gotCL != strconv.Itoa(recRaw.Body.Len()) {
		t.Fatalf("HEAD /desk (identity) Content-Length = %q, want %d", gotCL, recRaw.Body.Len())
	}

	// Both /desk.json and /inbox.json with Accept-Encoding: gzip must emit strictly 1 RFC 1952 gzip member
	// and accurate HEAD Content-Length matching GET gzipped body length.
	recRawJSON := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip;q=0",
	), "100.64.12.10:50005")
	if recRawJSON.Code != http.StatusOK {
		t.Fatalf("identity GET /desk.json = %d", recRawJSON.Code)
	}
	for _, endpoint := range []string{"/desk.json", "/inbox.json"} {
		recGzJSON := doDeskReq(s, http.MethodGet, tapGuardName+endpoint, nil, tapGuardHeaders(
			"Accept-Encoding", "gzip",
		), "100.64.12.10:50006")
		if recGzJSON.Code != http.StatusOK || recGzJSON.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("GET %s = %d ce=%q", endpoint, recGzJSON.Code, recGzJSON.Header().Get("Content-Encoding"))
		}
		if gotCL := recGzJSON.Header().Get("Content-Length"); gotCL != strconv.Itoa(recGzJSON.Body.Len()) {
			t.Fatalf("GET %s Content-Length = %q, want %d", endpoint, gotCL, recGzJSON.Body.Len())
		}
		brJSON := bytes.NewReader(recGzJSON.Body.Bytes())
		gzJSON, err := gzip.NewReader(brJSON)
		if err != nil {
			t.Fatalf("GET %s gzip.NewReader: %v", endpoint, err)
		}
		gzJSON.Multistream(false)
		decodedJSON, readErr := io.ReadAll(gzJSON)
		closeErr := gzJSON.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("GET %s single-member decode err=(%v, %v)", endpoint, readErr, closeErr)
		}
		if brJSON.Len() != 0 {
			t.Fatalf("GET %s gzip has %d unread trailing bytes after member #1", endpoint, brJSON.Len())
		}
		if !bytes.Equal(decodedJSON, recRawJSON.Body.Bytes()) {
			t.Fatalf("GET %s decoded single-member gzip JSON differs from uncompressed JSON", endpoint)
		}

		recHeadJSON := doDeskReq(s, http.MethodHead, tapGuardName+endpoint, nil, tapGuardHeaders(
			"Accept-Encoding", "gzip",
		), "100.64.12.10:50007")
		if recHeadJSON.Code != http.StatusOK || recHeadJSON.Body.Len() != 0 {
			t.Fatalf("HEAD %s = %d body=%d, want 200 empty", endpoint, recHeadJSON.Code, recHeadJSON.Body.Len())
		}
		if recHeadJSON.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("HEAD %s Content-Encoding = %q, want gzip", endpoint, recHeadJSON.Header().Get("Content-Encoding"))
		}
		if gotCL := recHeadJSON.Header().Get("Content-Length"); gotCL != strconv.Itoa(recGzJSON.Body.Len()) {
			t.Fatalf("HEAD %s Content-Length = %q, want %d", endpoint, gotCL, recGzJSON.Body.Len())
		}
		if recHeadJSON.Header().Get("ETag") != recGzJSON.Header().Get("ETag") {
			t.Fatalf("HEAD %s ETag = %q, want %q", endpoint, recHeadJSON.Header().Get("ETag"), recGzJSON.Header().Get("ETag"))
		}
	}

	// Pooled gzip.Writer error, panic, and empty-parts safety.
	injectedErr := errors.New("disk full")
	if err := writeGzipPartsFast(&failingWriter{failAfter: 8, err: injectedErr}, []byte("hello world"), []byte("more data")); !errors.Is(err, injectedErr) {
		t.Fatalf("writeGzipPartsFast failingWriter err = %v, want %v", err, injectedErr)
	}
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic from panickingWriter")
			}
		}()
		_ = writeGzipPartsFast(panickingWriter{}, []byte("trigger panic"))
	}()
	afterGz, err := gzipPartsFast(nil, []byte("recovered "), []byte{}, []byte("cleanly"))
	if err != nil {
		t.Fatalf("gzipPartsFast after error/panic: %v", err)
	}
	if got := string(gunzipBody(t, afterGz)); got != "recovered cleanly" {
		t.Fatalf("post-recovery single-member gunzip = %q, want %q", got, "recovered cleanly")
	}
	emptyGz, err := gzipPartsFast(nil, []byte{})
	if err != nil {
		t.Fatalf("gzipPartsFast empty: %v", err)
	}
	emptyLen, err := gzipPartsLenFast(nil, []byte{})
	if err != nil {
		t.Fatalf("gzipPartsLenFast empty: %v", err)
	}
	if emptyLen != len(emptyGz) {
		t.Fatalf("empty gzipPartsLenFast = %d, want %d", emptyLen, len(emptyGz))
	}
	if got := gunzipBody(t, emptyGz); len(got) != 0 {
		t.Fatalf("empty single-member gunzip len = %d, want 0", len(got))
	}
}

func TestTapDeskCacheMutationInvalidation(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	beadsByID := map[string]Bead{
		"work-401": {
			ID:        "work-401",
			Title:     "Stale item to close",
			Status:    StatusOpen,
			Priority:  2,
			UpdatedAt: now.Add(-14 * 24 * time.Hour),
		},
		"work-402": {
			ID:        "work-402",
			Title:     "In-progress item for autonomy & notes",
			Status:    StatusInProgress,
			Priority:  1,
			UpdatedAt: now.Add(-time.Hour),
		},
	}

	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			mu.Lock()
			defer mu.Unlock()
			var out []Bead
			for _, b := range beadsByID {
				if b.Status != StatusClosed {
					out = append(out, b)
				}
			}
			return out, nil
		},
		closed:    func() ([]Bead, error) { return nil, nil },
		agents:    func() ([]Agent, error) { return nil, nil },
		loadState: func() TickerState { return TickerState{} },
	}
	whois := func(string) (tapIdentity, error) {
		return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)

	s.deskClose = &tapCloseEnv{
		env: closeEnv{
			show: func(id string) (Bead, error) {
				mu.Lock()
				defer mu.Unlock()
				b, ok := beadsByID[id]
				if !ok {
					return Bead{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
				}
				return b, nil
			},
			close: func(id, reason string) error {
				mu.Lock()
				defer mu.Unlock()
				b, ok := beadsByID[id]
				if !ok {
					return fmt.Errorf("%w: %s", errBeadNotFound, id)
				}
				b.Status = StatusClosed
				beadsByID[id] = b
				return nil
			},
			note: func(id, text string) error {
				mu.Lock()
				defer mu.Unlock()
				b := beadsByID[id]
				if b.Notes == "" {
					b.Notes = text
				} else {
					b.Notes += "\n" + text
				}
				beadsByID[id] = b
				return nil
			},
			setLabel: func(id, lbl string, on bool) error { return nil },
			record:   func(journalRecord) error { return nil },
			now:      func() time.Time { return now },
		},
		readInbox:    func() ([]InboxItem, error) { return nil, nil },
		archiveInbox: func([]string) (int, error) { return 0, nil },
		clearSnooze:  func(string) error { return nil },
	}
	s.autonomy = &tapAutonomyEnv{
		env: autonomyEnv{
			cfg: &s.fullCfg,
			show: func(id string) (Bead, error) {
				mu.Lock()
				defer mu.Unlock()
				b, ok := beadsByID[id]
				if !ok {
					return Bead{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
				}
				return b, nil
			},
			setLabel: func(id, lbl string, on bool) error {
				mu.Lock()
				defer mu.Unlock()
				b := beadsByID[id]
				if on {
					b.Labels = append(b.Labels, lbl)
				} else {
					var kept []string
					for _, existing := range b.Labels {
						if existing != lbl {
							kept = append(kept, existing)
						}
					}
					b.Labels = kept
				}
				beadsByID[id] = b
				return nil
			},
			note: func(id, text string) error {
				mu.Lock()
				defer mu.Unlock()
				b := beadsByID[id]
				if b.Notes == "" {
					b.Notes = text
				} else {
					b.Notes += "\n" + text
				}
				beadsByID[id] = b
				return nil
			},
			now: func() time.Time { return now },
		},
	}
	s.deskTasks = &tapTaskEnv{
		show: func(_ context.Context, id string) (tapTaskRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			b, ok := beadsByID[id]
			if !ok {
				return tapTaskRecord{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
			}
			return tapTaskRecord{Bead: b}, nil
		},
		listAll: func(_ context.Context) ([]Bead, error) {
			mu.Lock()
			defer mu.Unlock()
			var out []Bead
			for _, b := range beadsByID {
				out = append(out, b)
			}
			return out, nil
		},
		addNote: func(_ context.Context, id, _, body string) error {
			mu.Lock()
			defer mu.Unlock()
			b, ok := beadsByID[id]
			if !ok {
				return fmt.Errorf("%w: %s", errBeadNotFound, id)
			}
			if b.Notes == "" {
				b.Notes = body
			} else {
				b.Notes += "\n" + body
			}
			beadsByID[id] = b
			return nil
		},
	}

	fetchSnap := func(prevETag string) (int, string, inboxSnapshot) {
		hdrs := tapGuardHeaders("Accept-Encoding", "gzip")
		if prevETag != "" {
			hdrs.Set("If-None-Match", prevETag)
		}
		rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, hdrs, "100.64.4.10:50001")
		var snap inboxSnapshot
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(gunzipBody(t, rec.Body.Bytes()), &snap); err != nil {
				t.Fatalf("unmarshal /desk.json: %v", err)
			}
		}
		return rec.Code, rec.Header().Get("ETag"), snap
	}

	// 1. Warm cache and confirm baseline contains both beads.
	code, etag0, snap0 := fetchSnap("")
	if code != http.StatusOK || len(snap0.StaleTriage) != 1 || len(snap0.InProgress) != 1 {
		t.Fatalf("baseline code=%d stale=%d ip=%d", code, len(snap0.StaleTriage), len(snap0.InProgress))
	}

	// 2. POST /desk/close must synchronously invalidate cache at the SAME clock tick.
	closeBody, _ := json.Marshal(deskCloseRequest{Bead: "work-401", Reason: "completed elsewhere"})
	closeRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close", bytes.NewReader(closeBody), tapGuardHeaders(
		"Content-Type", "application/json",
		"Origin", tapGuardName,
		tapDeskCSRFHeader, tapDeskCSRFValue,
	), "100.64.4.10:50001")
	if closeRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/close = %d %s", closeRec.Code, closeRec.Body.String())
	}
	code, etag1, snap1 := fetchSnap(etag0)
	if code != http.StatusOK {
		t.Fatalf("after POST /desk/close, GET /desk.json with stale ETag = %d, want 200", code)
	}
	if etag1 == etag0 || len(snap1.StaleTriage) != 0 {
		t.Fatalf("after POST /desk/close, stale=%d etag changed=%v", len(snap1.StaleTriage), etag1 != etag0)
	}

	// 3. POST /desk/autonomy must synchronously invalidate cache at the SAME clock tick.
	lvl := 4
	autoBody, _ := json.Marshal(deskAutonomyRequest{Bead: "work-402", Action: "set", Level: &lvl})
	autoRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/autonomy", bytes.NewReader(autoBody), tapGuardHeaders(
		"Content-Type", "application/json",
		"Origin", tapGuardName,
		tapDeskCSRFHeader, tapDeskCSRFValue,
	), "100.64.4.10:50001")
	if autoRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/autonomy = %d %s", autoRec.Code, autoRec.Body.String())
	}
	code, etag2, snap2 := fetchSnap(etag1)
	if code != http.StatusOK {
		t.Fatalf("after POST /desk/autonomy, GET /desk.json with stale ETag = %d, want 200", code)
	}
	if etag2 == etag1 || len(snap2.InProgress) != 1 || snap2.InProgress[0].Autonomy == nil || snap2.InProgress[0].Autonomy.EffectiveLevel != 4 {
		t.Fatalf("after POST /desk/autonomy, expected level 4 immediately; got %+v", snap2.InProgress)
	}

	// 4. POST /desk/tasks/<id>/note must synchronously invalidate cache at the SAME clock tick.
	noteBody, _ := json.Marshal(deskTaskNoteRequest{Text: "Verified deployment metric"})
	noteRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/tasks/work-402/note", bytes.NewReader(noteBody), tapGuardHeaders(
		"Content-Type", "application/json",
		"Origin", tapGuardName,
		tapDeskCSRFHeader, tapDeskCSRFValue,
	), "100.64.4.10:50001")
	if noteRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/tasks/work-402/note = %d %s", noteRec.Code, noteRec.Body.String())
	}
	code, etag3, snap3 := fetchSnap(etag2)
	if code != http.StatusOK {
		t.Fatalf("after POST /desk/tasks/work-402/note, GET /desk.json with stale ETag = %d, want 200", code)
	}
	if etag3 == etag2 || len(snap3.InProgress) != 1 || !strings.Contains(strings.Join(snap3.InProgress[0].RecentNotes, "\n"), "Verified deployment metric") {
		t.Fatalf("after POST /desk/tasks/work-402/note, expected note immediately; got %+v", snap3.InProgress[0].RecentNotes)
	}
}

func TestTapDeskCacheTTLExpiryAndStatFileFreshness(t *testing.T) {
	var nonClosedCalls atomic.Int64
	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			n := nonClosedCalls.Add(1)
			return []Bead{{ID: "work-501", Title: fmt.Sprintf("Build #%d", n), Status: StatusInProgress}}, nil
		},
		closed:    func() ([]Bead, error) { return nil, nil },
		agents:    func() ([]Agent, error) { return nil, nil },
		loadState: func() TickerState { return TickerState{} },
	}
	whois := func(string) (tapIdentity, error) {
		return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
	}
	s, clk := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)

	// Cold build #1.
	r1 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, "100.64.5.10:50001")
	if r1.Code != http.StatusOK || nonClosedCalls.Load() != 1 {
		t.Fatalf("r1 code=%d calls=%d", r1.Code, nonClosedCalls.Load())
	}

	// Within TTL (1s later): cache hit.
	t1 := clk.Load().Add(1 * time.Second)
	clk.Store(&t1)
	r2 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, "100.64.5.10:50001")
	if r2.Code != http.StatusOK || nonClosedCalls.Load() != 1 {
		t.Fatalf("r2 within TTL code=%d calls=%d, want 1", r2.Code, nonClosedCalls.Load())
	}

	// Out-of-band disk write to autonomy.json at the SAME timestamp invalidates via localStateStamp.
	if err := os.WriteFile(filepath.Join(stateDir(), "autonomy.json"), []byte(`{"level":5}`), 0o600); err != nil {
		t.Fatalf("write autonomy.json: %v", err)
	}
	r3 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, "100.64.5.10:50001")
	if r3.Code != http.StatusOK || nonClosedCalls.Load() != 2 {
		t.Fatalf("r3 after out-of-band file write code=%d calls=%d, want 2", r3.Code, nonClosedCalls.Load())
	}

	// Past TTL (4s later): rebuilds fresh snapshot.
	t2 := clk.Load().Add(tapInboxCacheTTL + time.Second)
	clk.Store(&t2)
	r4 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, "100.64.5.10:50001")
	if r4.Code != http.StatusOK || nonClosedCalls.Load() != 3 {
		t.Fatalf("r4 after TTL expiry code=%d calls=%d, want 3", r4.Code, nonClosedCalls.Load())
	}

	// Verify statFileCache keys on (path, mtime, size) and enforces maxSize cap.
	fc := newStatFileCache[string](4)
	tmp := t.TempDir()
	p := filepath.Join(tmp, "sample.txt")
	if err := os.WriteFile(p, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	var loads int
	loader := func(cleanPath string, _ int64) (string, bool) {
		loads++
		b, err := os.ReadFile(cleanPath)
		return string(b), err == nil
	}
	v1, ok := fc.getOrLoad(p, loader)
	if !ok || v1 != "v1" || loads != 1 {
		t.Fatalf("statFileCache cold = (%q, %v, loads=%d)", v1, ok, loads)
	}
	v1Again, ok := fc.getOrLoad(p, loader)
	if !ok || v1Again != "v1" || loads != 1 {
		t.Fatalf("statFileCache warm = (%q, %v, loads=%d), want loads=1", v1Again, ok, loads)
	}
	if err := os.WriteFile(p, []byte("v2-longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	v2, ok := fc.getOrLoad(p, loader)
	if !ok || v2 != "v2-longer" || loads != 2 {
		t.Fatalf("statFileCache after rewrite = (%q, %v, loads=%d), want v2-longer loads=2", v2, ok, loads)
	}
	for i := 0; i < 10; i++ {
		fp := filepath.Join(tmp, fmt.Sprintf("f-%d.txt", i))
		_ = os.WriteFile(fp, []byte("x"), 0o600)
		_, _ = fc.getOrLoad(fp, loader)
	}
	fc.mu.Lock()
	nEntries := len(fc.entries)
	fc.mu.Unlock()
	if nEntries > 4 {
		t.Fatalf("statFileCache grew to %d entries, want <= 4", nEntries)
	}
}

func TestTapDeskCacheSingleflightAndConcurrentRace(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	var nonClosedCalls atomic.Int64
	gate := make(chan struct{})
	var closeGateOnce sync.Once

	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			if nonClosedCalls.Add(1) == 1 {
				<-gate
			}
			return []Bead{
				{ID: "work-601", Title: "Concurrent task", Status: StatusInProgress, UpdatedAt: now},
			}, nil
		},
		closed:    func() ([]Bead, error) { return nil, nil },
		agents:    func() ([]Agent, error) { return nil, nil },
		loadState: func() TickerState { return TickerState{} },
	}
	whois := func(ip string) (tapIdentity, error) {
		if strings.HasSuffix(ip, ".10") {
			return tapIdentity{Device: "phone-a", User: "alice@example.test"}, nil
		}
		return tapIdentity{Device: "phone-b", User: "bob@example.test"}, nil
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone-a", "phone-b"}, inbox, whois)

	// Launch 12 simultaneous cold requests: singleflight must coalesce them into 1 buildInbox call.
	const workers = 12
	var wg sync.WaitGroup
	var noncesMu sync.Mutex
	seenNonces := make(map[string]bool)
	errCh := make(chan error, workers*2)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			addr := "100.64.6.10:51000"
			wantDev := "phone-a"
			if idx%2 == 1 {
				addr = "100.64.6.20:51001"
				wantDev = "phone-b"
			}
			var hdrs http.Header
			if idx%3 != 0 {
				hdrs = tapGuardHeaders("Accept-Encoding", "gzip")
			}
			if idx%2 == 0 {
				rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, hdrs, addr)
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("worker %d /desk.json status=%d", idx, rec.Code)
					return
				}
				raw := rec.Body.Bytes()
				if rec.Header().Get("Content-Encoding") == "gzip" {
					var err error
					raw, err = gunzipSingleMember(raw)
					if err != nil {
						errCh <- err
						return
					}
				}
				var snap inboxSnapshot
				if err := json.Unmarshal(raw, &snap); err != nil {
					errCh <- err
					return
				}
				if snap.Viewer.Device != wantDev {
					errCh <- fmt.Errorf("worker %d leaked device %q, want %q", idx, snap.Viewer.Device, wantDev)
				}
			} else {
				rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, hdrs, addr)
				if rec.Code != http.StatusOK {
					errCh <- fmt.Errorf("worker %d /desk status=%d", idx, rec.Code)
					return
				}
				raw := rec.Body.Bytes()
				if rec.Header().Get("Content-Encoding") == "gzip" {
					var err error
					raw, err = gunzipSingleMember(raw)
					if err != nil {
						errCh <- err
						return
					}
				}
				htmlStr := string(raw)
				if !strings.Contains(htmlStr, "from "+wantDev) {
					errCh <- fmt.Errorf("worker %d HTML missing device %q", idx, wantDev)
					return
				}
				reStyle := regexp.MustCompile(`<style nonce="([A-Za-z0-9+/=_-]+)">`)
				m := reStyle.FindStringSubmatch(htmlStr)
				if m == nil {
					errCh <- fmt.Errorf("worker %d HTML missing style nonce", idx)
					return
				}
				noncesMu.Lock()
				if seenNonces[m[1]] {
					errCh <- fmt.Errorf("worker %d duplicate nonce %q", idx, m[1])
				}
				seenNonces[m[1]] = true
				noncesMu.Unlock()
			}
		}(i)
	}

	time.Sleep(25 * time.Millisecond)
	closeGateOnce.Do(func() { close(gate) })
	wg.Wait()

	// Exercise concurrent invalidation + reads under -race.
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.invalidateInboxCache()
		}()
		go func(idx int) {
			defer wg.Done()
			path := "/desk.json"
			if idx%2 == 1 {
				path = "/desk"
			}
			rec := doDeskReq(s, http.MethodGet, tapGuardName+path, nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.6.10:51000")
			if rec.Code != http.StatusOK {
				errCh <- fmt.Errorf("race read %s = %d", path, rec.Code)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if calls := nonClosedCalls.Load(); calls > 10 {
		t.Fatalf("unexpected nonClosed call count %d", calls)
	}
}

func TestTapDeskSSRBoundedWindowPreservesCountsAndJSON(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	const n = 55
	beads := make([]Bead, 0, n*2)
	for i := 1; i <= n; i++ {
		beads = append(beads, Bead{
			ID:        fmt.Sprintf("work-%03d", i),
			Title:     fmt.Sprintf("Active task %03d", i),
			Status:    StatusInProgress,
			Priority:  2,
			UpdatedAt: now.Add(-time.Duration(i) * time.Minute),
		})
		beads = append(beads, Bead{
			ID:        fmt.Sprintf("stale-%03d", i),
			Title:     fmt.Sprintf("Stale task %03d", i),
			Status:    StatusOpen,
			Priority:  3,
			UpdatedAt: now.Add(-time.Duration(10+i) * 24 * time.Hour),
		})
	}
	dlgs := make([]Delegation, 0, n)
	for i := 1; i <= n; i++ {
		dlgs = append(dlgs, Delegation{
			ID:        fmt.Sprintf("dlg-%012d", i),
			State:     "working",
			Goal:      fmt.Sprintf("Goal %03d", i),
			UpdatedAt: now.Add(-time.Duration(i) * time.Minute),
		})
	}
	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed:                 func() ([]Bead, error) { return beads, nil },
		closed:                    func() ([]Bead, error) { return nil, nil },
		agents:                    func() ([]Agent, error) { return nil, nil },
		loadState:                 func() TickerState { return TickerState{} },
		listDelegations:           func() ([]Delegation, error) { return dlgs, nil },
	}
	whois := func(string) (tapIdentity, error) {
		return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)

	recHTML := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.7.10:50001")
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", recHTML.Code)
	}
	htmlStr := string(gunzipBody(t, recHTML.Body.Bytes()))
	for _, want := range []string{
		`id="in-progress-head-count">55<`,
		`id="stale-triage-head-count">55<`,
		`id="delegations-head-count">55<`,
		`id="fleet-head-count">55<`,
		`data-window-more="in-progress" data-window-shown="40" data-window-total="55"`,
		`data-window-more="stale-triage" data-window-shown="40" data-window-total="55"`,
		`data-window-more="delegations" data-window-shown="40" data-window-total="55"`,
		`data-window-more="fleet" data-window-shown="40" data-window-total="55"`,
		`Show more (15 remaining)`,
	} {
		if !strings.Contains(htmlStr, want) {
			t.Errorf("SSR HTML missing %q", want)
		}
	}
	if got := strings.Count(htmlStr, `data-vis-bead="`); got != inboxSSRInitialWindow {
		t.Errorf("SSR rendered %d in-progress cards, want %d", got, inboxSSRInitialWindow)
	}
	if got := strings.Count(htmlStr, `data-triage-bead="`); got != inboxSSRInitialWindow {
		t.Errorf("SSR rendered %d stale-triage cards, want %d", got, inboxSSRInitialWindow)
	}
	if got := strings.Count(htmlStr, `data-fleet-bead="`); got != inboxSSRInitialWindow {
		t.Errorf("SSR rendered %d fleet cards, want %d", got, inboxSSRInitialWindow)
	}

	recJSON := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.7.10:50001")
	if recJSON.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d", recJSON.Code)
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(gunzipBody(t, recJSON.Body.Bytes()), &snap); err != nil {
		t.Fatalf("unmarshal /desk.json: %v", err)
	}
	if len(snap.InProgress) != n || len(snap.StaleTriage) != n || len(snap.Delegations) != n || len(snap.Fleet) != n {
		t.Fatalf("JSON dropped items: ip=%d stale=%d dlg=%d fleet=%d, want %d each",
			len(snap.InProgress), len(snap.StaleTriage), len(snap.Delegations), len(snap.Fleet), n)
	}
}

func TestRedactSourceSecretsPreFilterEquivalence(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		mustHide  string
		unchanged bool
	}{
		{name: "clean text", input: "Build passed on main branch", unchanged: true},
		{name: "pem block", input: "err -----BEGIN RSA PRIVATE KEY-----\nabc123\n-----END RSA PRIVATE KEY-----", mustHide: "abc123"},
		{name: "auth header", input: "Authorization: Bearer supersecretvalue123", mustHide: "supersecretvalue123"},
		{name: "cookie header", input: "Set-Cookie: session=topsecretcookie", mustHide: "topsecretcookie"},
		{name: "bearer lowercase", input: "failed with bearer mytoken999", mustHide: "mytoken999"},
		{name: "url userinfo", input: "https://user:myurlpass@example.com/repo", mustHide: "myurlpass"},
		{name: "url secret query", input: "https://example.com/hook?api_key=qsecret123&ok=1", mustHide: "qsecret123"},
		{name: "github token", input: "token ghp_1234567890abcdef", mustHide: "ghp_1234567890abcdef"},
		{name: "aws key", input: "found AKIAIOSFODNN7EXAMPLE in log", mustHide: "AKIAIOSFODNN7EXAMPLE"},
		{name: "jwt", input: "jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature123", mustHide: "signature123"},
		{name: "kv secret", input: "client_secret=myclientsecret99", mustHide: "myclientsecret99"},
		{name: "cli flag", input: "cmd --password=myclipass", mustHide: "myclipass"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redactSourceSecrets(tc.input)
			if tc.unchanged {
				if got != tc.input {
					t.Fatalf("got %q, want unchanged %q", got, tc.input)
				}
				return
			}
			if strings.Contains(got, tc.mustHide) {
				t.Fatalf("secret %q leaked in %q", tc.mustHide, got)
			}
			if !strings.Contains(got, "[REDACTED]") {
				t.Fatalf("expected [REDACTED] marker in %q", got)
			}
		})
	}
	tapGot := redactDeskFullText("visit /tap/abcdefghij1234.klmnopqrst5678 now")
	if strings.Contains(tapGot, "abcdefghij1234") || !strings.Contains(tapGot, "/tap/[REDACTED]") {
		t.Fatalf("redactDeskFullText leaked tap path: %q", tapGot)
	}
}

func TestTapDeskETagEncodingQualification(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			return []Bead{{ID: "work-601", Title: "ETag encoding check", Status: StatusInProgress, UpdatedAt: now}}, nil
		},
		closed:    func() ([]Bead, error) { return nil, nil },
		agents:    func() ([]Agent, error) { return nil, nil },
		loadState: func() TickerState { return TickerState{} },
	}
	whois := func(string) (tapIdentity, error) {
		return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)

	recGz := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.8.10:50001")
	if recGz.Code != http.StatusOK || recGz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip /desk.json = %d ce=%q", recGz.Code, recGz.Header().Get("Content-Encoding"))
	}
	etagGz := recGz.Header().Get("ETag")
	if !strings.HasSuffix(etagGz, `-gzip"`) {
		t.Fatalf("gzip ETag = %q, want -gzip suffix", etagGz)
	}

	recRaw := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip;q=0"), "100.64.8.10:50001")
	if recRaw.Code != http.StatusOK || recRaw.Header().Get("Content-Encoding") != "" {
		t.Fatalf("identity /desk.json = %d ce=%q", recRaw.Code, recRaw.Header().Get("Content-Encoding"))
	}
	etagRaw := recRaw.Header().Get("ETag")
	if etagRaw == "" || etagRaw == etagGz || strings.HasSuffix(etagRaw, `-gzip"`) {
		t.Fatalf("identity ETag = %q must differ from gzip ETag = %q", etagRaw, etagGz)
	}

	// Cross-encoding If-None-Match MUST NOT return 304 (RFC 9110 §8.8.3.3).
	recRawWithGzETag := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip;q=0",
		"If-None-Match", etagGz,
	), "100.64.8.10:50001")
	if recRawWithGzETag.Code != http.StatusOK || recRawWithGzETag.Header().Get("ETag") != etagRaw {
		t.Fatalf("identity req with gzip ETag = %d etag=%q, want 200 etag=%q", recRawWithGzETag.Code, recRawWithGzETag.Header().Get("ETag"), etagRaw)
	}

	recGzWithRawETag := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
		"If-None-Match", etagRaw,
	), "100.64.8.10:50001")
	if recGzWithRawETag.Code != http.StatusOK || recGzWithRawETag.Header().Get("ETag") != etagGz {
		t.Fatalf("gzip req with identity ETag = %d etag=%q, want 200 etag=%q", recGzWithRawETag.Code, recGzWithRawETag.Header().Get("ETag"), etagGz)
	}

	// Same-encoding If-None-Match returns 304 for both identity and gzip.
	recRaw304 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip;q=0",
		"If-None-Match", etagRaw,
	), "100.64.8.10:50001")
	if recRaw304.Code != http.StatusNotModified || recRaw304.Header().Get("ETag") != etagRaw {
		t.Fatalf("identity req with identity ETag = %d etag=%q, want 304", recRaw304.Code, recRaw304.Header().Get("ETag"))
	}

	recGz304 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
		"Accept-Encoding", "gzip",
		"If-None-Match", etagGz,
	), "100.64.8.10:50001")
	if recGz304.Code != http.StatusNotModified || recGz304.Header().Get("ETag") != etagGz {
		t.Fatalf("gzip req with gzip ETag = %d etag=%q, want 304", recGz304.Code, recGz304.Header().Get("ETag"))
	}
}

func TestTapDeskQuestionCardCacheNoRaceOrMutation(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	const beadID = "work-701"
	const rawRationale = "Proceed using token ghp_1234567890abcdef and Authorization: Bearer supersecret999"
	const rawOptDesc = "Uses client_secret=optionsecret123 during verification"

	bead := Bead{
		ID:        beadID,
		Title:     "Approve release step",
		Status:    StatusNeedsMe,
		Priority:  1,
		Notes:     "QUESTION: Proceed with rollout?\nOPTIONS:\n1. Proceed\n2. Hold\nCLASS: 5 — rollout",
		CreatedAt: now.Add(-2 * time.Hour),
		UpdatedAt: now.Add(-10 * time.Minute),
	}

	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed:                 func() ([]Bead, error) { return []Bead{bead}, nil },
		closed:                    func() ([]Bead, error) { return nil, nil },
		agents:                    func() ([]Agent, error) { return nil, nil },
		loadState:                 func() TickerState { return TickerState{} },
	}
	whois := func(string) (tapIdentity, error) {
		return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)
	s.deskTasks = &tapTaskEnv{
		show: func(_ context.Context, id string) (tapTaskRecord, error) {
			if id != beadID {
				return tapTaskRecord{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
			}
			return tapTaskRecord{Bead: bead}, nil
		},
		listAll: func(_ context.Context) ([]Bead, error) { return []Bead{bead}, nil },
	}

	// Seed a file-backed question.json with secret-like text in Recommendation and Options.
	cardDir := tapBeadCardDir(beadID)
	if err := os.MkdirAll(cardDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cardPath := filepath.Join(cardDir, "question.json")
	cls5 := 5
	cardJSON, err := json.Marshal(tapQuestionCard{
		Version:  1,
		Bead:     beadID,
		Question: "Proceed with release?",
		Class:    &cls5,
		Recommendation: &tapCardRecommendation{
			Option:    1,
			Rationale: rawRationale,
		},
		Options: []tapCardOption{
			{Number: 1, Label: "Proceed", Description: rawOptDesc, Class: &cls5},
			{Number: 2, Label: "Hold"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cardPath, cardJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	// Pre-warm questionCardFileCache before hammering concurrently.
	initialCard, ok := loadQuestionCardFromFile(cardPath, beadID)
	if !ok || initialCard == nil || initialCard.Recommendation == nil || initialCard.Recommendation.Rationale != rawRationale {
		t.Fatalf("initial cached card unexpected: %+v", initialCard)
	}

	// Hammer GET /desk, GET /desk.json, GET /desk/tasks/<id>, and GET /desk/tasks/<id>.json
	// concurrently while invalidating the inbox cache so buildQuestionItemWithCards and
	// redactInboxQuestion execute concurrently against the same file-backed card.
	const workers = 18
	var wg sync.WaitGroup
	errCh := make(chan error, workers*8)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for iter := 0; iter < 6; iter++ {
				switch (idx + iter) % 4 {
				case 0:
					s.invalidateInboxCache()
					rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.9.10:50001")
					if rec.Code != http.StatusOK {
						errCh <- fmt.Errorf("GET /desk = %d", rec.Code)
						return
					}
				case 1:
					rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.9.10:50002")
					if rec.Code != http.StatusOK {
						errCh <- fmt.Errorf("GET /desk.json = %d", rec.Code)
						return
					}
				case 2:
					rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/tasks/"+beadID, nil, nil, "100.64.9.10:50003")
					if rec.Code != http.StatusOK {
						errCh <- fmt.Errorf("GET /desk/tasks/%s = %d", beadID, rec.Code)
						return
					}
					body := rec.Body.String()
					if strings.Contains(body, "ghp_1234567890abcdef") || strings.Contains(body, "supersecret999") || strings.Contains(body, "optionsecret123") {
						errCh <- fmt.Errorf("GET /desk/tasks/%s leaked unredacted secret", beadID)
						return
					}
				case 3:
					rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/tasks/"+beadID+".json", nil, nil, "100.64.9.10:50004")
					if rec.Code != http.StatusOK {
						errCh <- fmt.Errorf("GET /desk/tasks/%s.json = %d", beadID, rec.Code)
						return
					}
					body := rec.Body.String()
					if strings.Contains(body, "ghp_1234567890abcdef") || strings.Contains(body, "supersecret999") || strings.Contains(body, "optionsecret123") {
						errCh <- fmt.Errorf("GET /desk/tasks/%s.json leaked unredacted secret", beadID)
						return
					}
					if !strings.Contains(body, "[REDACTED]") {
						errCh <- fmt.Errorf("GET /desk/tasks/%s.json missing [REDACTED] marker", beadID)
						return
					}
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for cerr := range errCh {
		t.Error(cerr)
	}

	// Verify the cached questionCardFileCache entry was NEVER mutated in place.
	afterCard, ok := loadQuestionCardFromFile(cardPath, beadID)
	if !ok || afterCard == nil || afterCard.Recommendation == nil {
		t.Fatalf("cached card missing after concurrent reads: %+v", afterCard)
	}
	if afterCard.Recommendation.Rationale != rawRationale {
		t.Fatalf("cached card Recommendation.Rationale mutated in place: got %q, want %q", afterCard.Recommendation.Rationale, rawRationale)
	}
	if len(afterCard.Options) == 0 || afterCard.Options[0].Description != rawOptDesc {
		t.Fatalf("cached card Options[0].Description mutated in place: got %+v", afterCard.Options)
	}
}

func doDeskReqWithCtx(ctx context.Context, s *tapServer, method, target string, hdrs http.Header, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, target, nil)
	req.RemoteAddr = remoteAddr
	for k, vals := range hdrs {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)
	return rec
}

func TestTapDeskSingleflightLeaderCancelDoesNotPoisonCache(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	const beadID = "work-801"

	// Real Unix socket listener standing in for the live desk daemon status RPC,
	// blocking until the test releases the gate AFTER Client A cancels r.Context().
	sockDir, err := os.MkdirTemp("", "qm-desk-sf-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "d.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	deskEntered := make(chan struct{}, 4)
	cardsEntered := make(chan struct{}, 4)
	nonClosedEntered := make(chan struct{}, 4)
	releaseGate := make(chan struct{})
	var deskSrvWG sync.WaitGroup
	deskSrvWG.Add(1)
	go func() {
		defer deskSrvWG.Done()
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				_, _ = bufio.NewReader(c).ReadBytes('\n')
				select {
				case deskEntered <- struct{}{}:
				default:
				}
				<-releaseGate
				reply := DeskDaemonReply{
					OK: true,
					Status: &DeskDaemonStatus{
						Alive:     true,
						Phase:     "ready",
						SessionID: "sess-live-801",
					},
				}
				b, _ := json.Marshal(reply)
				_, _ = c.Write(append(b, '\n'))
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		deskSrvWG.Wait()
	})

	var nonClosedCalls atomic.Int64
	var cardsSawCanceled atomic.Bool
	bead := Bead{
		ID:        beadID,
		Title:     "Verify canary rollout",
		Status:    StatusNeedsMe,
		Priority:  1,
		Notes:     "QUESTION: Deploy canary?\nOPTIONS:\n1. Yes\n2. Hold\nCLASS: 5 — rollout",
		CreatedAt: now.Add(-time.Hour),
		UpdatedAt: now.Add(-5 * time.Minute),
	}
	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			if nonClosedCalls.Add(1) == 1 {
				nonClosedEntered <- struct{}{}
				<-releaseGate
			}
			return []Bead{bead}, nil
		},
		closed:    func() ([]Bead, error) { return nil, nil },
		agents:    func() ([]Agent, error) { return nil, nil },
		loadState: func() TickerState { return TickerState{} },
		cardReader: func(ctx context.Context) *inboxCardReader {
			cardsEntered <- struct{}{}
			<-releaseGate
			if ctx.Err() != nil {
				cardsSawCanceled.Store(true)
				return &inboxCardReader{pgEnabled: true, pgErr: ctx.Err()}
			}
			return &inboxCardReader{
				pgEnabled: true,
				questionFn: func(id string) (*tapQuestionCard, bool) {
					if id != beadID {
						return nil, false
					}
					return &tapQuestionCard{
						Version:  1,
						Bead:     beadID,
						Question: "Deploy canary?",
						Options:  []tapCardOption{{Number: 1, Label: "Yes"}, {Number: 2, Label: "Hold"}},
					}, true
				},
				milestonesFn: func(id string, limit int) []tapMilestoneCard {
					if id != beadID {
						return nil
					}
					return []tapMilestoneCard{{
						Version: 1,
						At:      now.Add(-2 * time.Minute).Format(time.RFC3339),
						Bead:    beadID,
						Phase:   "verify",
						Status:  "ok",
						Summary: "Canary checks passed",
					}}
				},
			}
		},
	}
	whois := func(string) (tapIdentity, error) {
		return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
	}
	s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)
	s.deskDial = func() (*DeskDaemonClient, bool) {
		return NewDeskDaemonClient(sockPath, "test-token"), true
	}

	// Client A triggers the cold build with a cancellable request context.
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	clientADone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		clientADone <- doDeskReqWithCtx(ctxA, s, http.MethodGet, tapGuardName+"/desk.json", tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.10.10:50001")
	}()

	// Wait until the shared build is actively running across nonClosed, deskStatusNow, and cardReader.
	for _, ch := range []chan struct{}{nonClosedEntered, deskEntered, cardsEntered} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for cold build fetches to start")
		}
	}

	// Client B arrives mid-build and coalesces onto the same singleflight call.
	clientBDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		clientBDone <- doDeskReqWithCtx(context.Background(), s, http.MethodGet, tapGuardName+"/desk.json", tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.10.10:50002")
	}()
	time.Sleep(25 * time.Millisecond)

	// Cancel Client A's request context mid-cold-build; Client A must unblock promptly.
	cancelA()
	select {
	case recA := <-clientADone:
		if recA.Code == http.StatusOK {
			t.Fatalf("canceled leader Client A unexpectedly got 200 OK")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled leader Client A did not unblock promptly")
	}

	// Release the build gate so the decoupled shared build completes cleanly.
	close(releaseGate)

	var recB *httptest.ResponseRecorder
	select {
	case recB = <-clientBDone:
	case <-time.After(3 * time.Second):
		t.Fatal("coalesced Client B did not complete")
	}
	if cardsSawCanceled.Load() {
		t.Fatal("shared build context was canceled when leader Client A disconnected")
	}

	assertIntactSnapshot := func(label string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d %s, want 200", label, rec.Code, rec.Body.String())
		}
		var snap inboxSnapshot
		if err := json.Unmarshal(gunzipBody(t, rec.Body.Bytes()), &snap); err != nil {
			t.Fatalf("%s unmarshal: %v", label, err)
		}
		if !snap.Desk.Alive || snap.Desk.Phase != "ready" || snap.Desk.SessionID != "sess-live-801" {
			t.Fatalf("%s degraded desk status = %+v, want alive ready sess-live-801", label, snap.Desk)
		}
		if len(snap.Questions) != 1 || snap.Questions[0].Kind != "structured" || snap.Questions[0].Question != "Deploy canary?" {
			t.Fatalf("%s missing structured PG question card: %+v", label, snap.Questions)
		}
		if len(snap.Questions[0].Milestones) != 1 || snap.Questions[0].Milestones[0].Summary != "Canary checks passed" {
			t.Fatalf("%s missing PG milestones: %+v", label, snap.Questions[0].Milestones)
		}
	}

	assertIntactSnapshot("coalesced Client B", recB)

	// Subsequent Client C hits the warm 3s cache and sees the same complete non-degraded snapshot.
	recC := doDeskReqWithCtx(context.Background(), s, http.MethodGet, tapGuardName+"/desk.json", tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.10.10:50003")
	assertIntactSnapshot("subsequent Client C", recC)
	if got := nonClosedCalls.Load(); got != 1 {
		t.Fatalf("nonClosed called %d times, want 1 (shared cache populated by decoupled build)", got)
	}
}

func TestTapDeskSingleflightPanicAndTimeoutRecovery(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	t.Run("panic unblocks waiters and allows subsequent builds", func(t *testing.T) {
		var calls atomic.Int64
		entered := make(chan struct{}, 1)
		releasePanic := make(chan struct{})
		inbox := &tapInboxEnv{
			deriveActiveFromNonClosed: true,
			nonClosed: func() ([]Bead, error) {
				if calls.Add(1) == 1 {
					entered <- struct{}{}
					<-releasePanic
					panic("injected build failure")
				}
				return []Bead{{ID: "work-901", Title: "Recovered build", Status: StatusInProgress, UpdatedAt: now}}, nil
			},
			closed:    func() ([]Bead, error) { return nil, nil },
			agents:    func() ([]Agent, error) { return nil, nil },
			loadState: func() TickerState { return TickerState{} },
		}
		whois := func(string) (tapIdentity, error) {
			return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
		}
		s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)

		resA := make(chan int, 1)
		resB := make(chan int, 1)
		go func() {
			rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.11.10:50001")
			resA <- rec.Code
		}()
		<-entered
		go func() {
			rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.11.10:50002")
			resB <- rec.Code
		}()
		time.Sleep(25 * time.Millisecond)
		close(releasePanic)

		for label, ch := range map[string]chan int{"leader A": resA, "waiter B": resB} {
			select {
			case code := <-ch:
				if code != http.StatusInternalServerError {
					t.Fatalf("%s got status %d, want 500 on recovered build panic", label, code)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s deadlocked after build panic", label)
			}
		}

		// Subsequent request must run cleanly without deadlock or stale inflight state.
		recC := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.11.10:50003")
		if recC.Code != http.StatusOK {
			t.Fatalf("post-panic request = %d %s, want 200", recC.Code, recC.Body.String())
		}
		var snap inboxSnapshot
		if err := json.Unmarshal(gunzipBody(t, recC.Body.Bytes()), &snap); err != nil {
			t.Fatalf("unmarshal post-panic snapshot: %v", err)
		}
		if len(snap.InProgress) != 1 || snap.InProgress[0].Bead != "work-901" {
			t.Fatalf("post-panic snapshot = %+v, want work-901", snap.InProgress)
		}
	})

	t.Run("build timeout is never cached", func(t *testing.T) {
		var calls atomic.Int64
		inbox := &tapInboxEnv{
			deriveActiveFromNonClosed: true,
			nonClosed: func() ([]Bead, error) {
				if calls.Add(1) == 1 {
					time.Sleep(90 * time.Millisecond)
				}
				return []Bead{{ID: "work-902", Title: "Fresh after timeout", Status: StatusInProgress, UpdatedAt: now}}, nil
			},
			closed:    func() ([]Bead, error) { return nil, nil },
			agents:    func() ([]Agent, error) { return nil, nil },
			loadState: func() TickerState { return TickerState{} },
		}
		whois := func(string) (tapIdentity, error) {
			return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
		}
		s, _ := newDeskCacheTestServer(t, []string{"phone"}, inbox, whois)
		s.inboxCache.buildTimeout = 35 * time.Millisecond

		rec1 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.11.20:50001")
		if rec1.Code != http.StatusGatewayTimeout {
			t.Fatalf("timed-out build status = %d, want 504", rec1.Code)
		}

		// Increase budget and verify the timed-out build was NOT cached.
		s.inboxCache.mu.Lock()
		s.inboxCache.buildTimeout = 5 * time.Second
		cachedEntry := s.inboxCache.entry
		s.inboxCache.mu.Unlock()
		if cachedEntry != nil {
			t.Fatal("timed-out build must not be stored in cache")
		}

		rec2 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders("Accept-Encoding", "gzip"), "100.64.11.20:50002")
		if rec2.Code != http.StatusOK {
			t.Fatalf("post-timeout request = %d %s, want 200", rec2.Code, rec2.Body.String())
		}
		if calls.Load() != 2 {
			t.Fatalf("nonClosed calls = %d, want 2", calls.Load())
		}
	})
}

func TestTapDeskAckSyncCacheInvalidationAndAuthInvariants(t *testing.T) {
	t.Run("same-tick cache invalidation on single and batch ack", func(t *testing.T) {
		env := newFakeDeskDaemonEnv(t)
		client, _ := startTestDeskDaemon(t, env.options())
		now := time.Now().UTC().Truncate(time.Second)

		seedPending := func(goal, bead, summary string, offset time.Duration) Delegation {
			d, err := CreateDelegation(DelegationRequest{
				Goal:      goal,
				Bead:      bead,
				CreatedBy: "operator",
			}, now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ReplyDelegation(d.ID, DelegationReply{
				State:   DelegationDone,
				Summary: summary,
				By:      "coordinator",
			}, now, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := writeDeskEvent(DeskEvent{
				Kind:         DeskDelegationDone,
				DelegationID: d.ID,
				Bead:         bead,
				Question:     goal,
				Reason:       DelegationDone,
				Summary:      summary,
				At:           now.Add(offset),
			}); err != nil {
				t.Fatal(err)
			}
			return d
		}

		d1 := seedPending("Audit cache invalidation 1", "task-ack-1", "Summary 1", time.Second)
		d2 := seedPending("Audit cache invalidation 2", "task-ack-2", "Summary 2", 2*time.Second)
		d3 := seedPending("Audit cache invalidation 3", "task-ack-3", "Summary 3", 3*time.Second)

		s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
			return client, true
		})
		s.inbox.listDelegations = ListDelegations
		fixed := now.Add(10 * time.Second)
		s.now = func() time.Time { return fixed }

		fetchJSON := func(prevETag string) (int, string, inboxSnapshot) {
			hdrs := tapGuardHeaders("Accept-Encoding", "gzip")
			if prevETag != "" {
				hdrs.Set("If-None-Match", prevETag)
			}
			rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, hdrs, tapPhoneAddr)
			var snap inboxSnapshot
			if rec.Code == http.StatusOK {
				if err := json.Unmarshal(gunzipBody(t, rec.Body.Bytes()), &snap); err != nil {
					t.Fatalf("unmarshal /desk.json: %v", err)
				}
			}
			return rec.Code, rec.Header().Get("ETag"), snap
		}

		// 1. Warm cache at fixed clock tick: 3 pending results in /desk.json and SSR #delegations-pending.
		code0, etag0, snap0 := fetchJSON("")
		if code0 != http.StatusOK || len(snap0.HandoffResults) != 3 {
			t.Fatalf("baseline code=%d handoff_results=%d, want 3", code0, len(snap0.HandoffResults))
		}
		html0 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
		if html0.Code != http.StatusOK {
			t.Fatalf("baseline GET /desk = %d", html0.Code)
		}
		p0 := parseDelegationsPendingNode(t, html0.Body.String())
		if p0.hasClass("hidden") || len(p0.findByClass("handoff-row")) != 3 {
			t.Fatalf("baseline #delegations-pending hidden=%v rows=%d, want visible 3", p0.hasClass("hidden"), len(p0.findByClass("handoff-row")))
		}

		// 2. Cross-origin / missing-origin CSRF POST /desk/ack must fail 403 without mutating state.
		badBody, _ := json.Marshal(map[string]any{"ids": []string{d1.ID}})
		badRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/ack", bytes.NewReader(badBody), tapGuardHeaders(
			"Content-Type", "application/json",
			"Origin", "https://evil.example",
		), tapPhoneAddr)
		if badRec.Code != http.StatusForbidden {
			t.Fatalf("cross-origin POST /desk/ack = %d, want 403", badRec.Code)
		}

		// 3. Single Ack synchronously invalidates cache at the SAME clock tick.
		if rec, reply := postDeskJSON(t, s, "/desk/ack", map[string]any{"ids": []string{d1.ID}}); rec.Code != http.StatusOK || !reply.OK {
			t.Fatalf("POST /desk/ack (single) = %d %+v", rec.Code, reply)
		}
		code1, etag1, snap1 := fetchJSON(etag0)
		if code1 != http.StatusOK || etag1 == etag0 || len(snap1.HandoffResults) != 2 {
			t.Fatalf("after single ack: code=%d etagChanged=%v results=%d, want 200 changed 2", code1, etag1 != etag0, len(snap1.HandoffResults))
		}
		html1 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
		p1 := parseDelegationsPendingNode(t, html1.Body.String())
		if p1.hasClass("hidden") || len(p1.findByClass("handoff-row")) != 2 {
			t.Fatalf("after single ack: #delegations-pending hidden=%v rows=%d, want visible 2", p1.hasClass("hidden"), len(p1.findByClass("handoff-row")))
		}

		// 4. Batch Ack all synchronously invalidates cache at the SAME clock tick and hides #delegations-pending.
		if rec, reply := postDeskJSON(t, s, "/desk/ack", map[string]any{"ids": []string{d2.ID, d3.ID}}); rec.Code != http.StatusOK || !reply.OK {
			t.Fatalf("POST /desk/ack (batch) = %d %+v", rec.Code, reply)
		}
		code2, etag2, snap2 := fetchJSON(etag1)
		if code2 != http.StatusOK || etag2 == etag1 || len(snap2.HandoffResults) != 0 {
			t.Fatalf("after batch ack: code=%d etagChanged=%v results=%d, want 200 changed 0", code2, etag2 != etag1, len(snap2.HandoffResults))
		}
		html2 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
		p2 := parseDelegationsPendingNode(t, html2.Body.String())
		if !p2.hasClass("hidden") || len(p2.findByClass("handoff-row")) != 0 {
			t.Fatalf("after batch ack: #delegations-pending hidden=%v rows=%d, want hidden 0", p2.hasClass("hidden"), len(p2.findByClass("handoff-row")))
		}
	})

	t.Run("self-host WebAuthn session and CSRF invariants on POST /desk/ack", func(t *testing.T) {
		s, _ := newTestWebAuthnServer(t, TapConfig{
			Enabled:                    true,
			TLS:                        true,
			SelfHostWebAuthn:           true,
			SelfHostWebAuthnSessionTTL: "1h",
			Devices:                    []string{"iphone181"},
		}, promptEnv{}, nil)
		env := newFakeDeskDaemonEnv(t)
		client, _ := startTestDeskDaemon(t, env.options())
		now := time.Now().UTC().Truncate(time.Second)

		d, err := CreateDelegation(DelegationRequest{
			Goal:      "Self-host ack check",
			Bead:      "task-self-ack",
			CreatedBy: "operator",
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ReplyDelegation(d.ID, DelegationReply{
			State:   DelegationDone,
			Summary: "Ready for self-host ack",
			By:      "coordinator",
		}, now, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := writeDeskEvent(DeskEvent{
			Kind:         DeskDelegationDone,
			DelegationID: d.ID,
			Bead:         "task-self-ack",
			Question:     "Self-host ack check",
			Reason:       DelegationDone,
			Summary:      "Ready for self-host ack",
			At:           now.Add(time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		s.deskDial = func() (*DeskDaemonClient, bool) { return client, true }
		s.inbox.listDelegations = ListDelegations

		va := newVirtualAuthenticator(t, coseAlgES256)
		enrollPasskeyViaHTTP(t, s, va, "HostPasskey")

		payload, _ := json.Marshal(map[string]any{"ids": []string{d.ID}})

		// 1. Unauthenticated self-host POST /desk/ack -> 401.
		unauthRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/ack", bytes.NewReader(payload), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
		if unauthRec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated self-host POST /desk/ack = %d, want 401", unauthRec.Code)
		}

		// 2. Authenticate with passkey and warm cache.
		cookie := loginPasskeyViaHTTP(t, s, va, 0)
		warmRec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk.json", nil, nil, testWebAuthnSelfAddr, cookie)
		if warmRec.Code != http.StatusOK {
			t.Fatalf("authenticated GET /desk.json = %d", warmRec.Code)
		}
		var warmSnap inboxSnapshot
		if err := json.Unmarshal(warmRec.Body.Bytes(), &warmSnap); err != nil {
			t.Fatal(err)
		}
		if len(warmSnap.HandoffResults) != 1 {
			t.Fatalf("expected 1 unacked handoff result before ack, got %d", len(warmSnap.HandoffResults))
		}

		// 3. Authenticated self-host POST /desk/ack with cross-site Origin -> 403 CSRF block.
		badHeaders := http.Header{
			"Content-Type":   {"application/json"},
			"Origin":         {"https://evil.example"},
			"Sec-Fetch-Site": {"cross-site"},
		}
		csrfRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/ack", bytes.NewReader(payload), badHeaders, testWebAuthnSelfAddr, cookie)
		if csrfRec.Code != http.StatusForbidden {
			t.Fatalf("cross-site authenticated POST /desk/ack = %d, want 403", csrfRec.Code)
		}

		// 4. Authenticated same-origin POST /desk/ack -> 200 + immediate cache invalidation.
		okRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/ack", bytes.NewReader(payload), selfHostSameOriginHeaders(), testWebAuthnSelfAddr, cookie)
		if okRec.Code != http.StatusOK {
			t.Fatalf("authenticated same-origin POST /desk/ack = %d %s", okRec.Code, okRec.Body.String())
		}
		afterRec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk.json", nil, nil, testWebAuthnSelfAddr, cookie)
		if afterRec.Code != http.StatusOK {
			t.Fatalf("post-ack GET /desk.json = %d", afterRec.Code)
		}
		var afterSnap inboxSnapshot
		if err := json.Unmarshal(afterRec.Body.Bytes(), &afterSnap); err != nil {
			t.Fatal(err)
		}
		if len(afterSnap.HandoffResults) != 0 {
			t.Fatalf("expected 0 handoff results immediately after self-host ack, got %d", len(afterSnap.HandoffResults))
		}
	})
}
