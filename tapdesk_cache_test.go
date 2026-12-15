package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func gunzipBody(t *testing.T, body []byte) []byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gr.Close()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gunzip ReadAll: %v", err)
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
	base := s.getOrBuildInboxBase(context.Background(), now)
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

	// Weak ETag match (RFC 9110) also yields 304 for authorized viewer.
	recWeak304 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, tapGuardHeaders(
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

	// Gzipped /desk HTML (multi-member RFC 1952) decompresses cleanly to full document.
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
					gr, err := gzip.NewReader(bytes.NewReader(raw))
					if err != nil {
						errCh <- err
						return
					}
					raw, err = io.ReadAll(gr)
					_ = gr.Close()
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
					gr, err := gzip.NewReader(bytes.NewReader(raw))
					if err != nil {
						errCh <- err
						return
					}
					raw, err = io.ReadAll(gr)
					_ = gr.Close()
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
