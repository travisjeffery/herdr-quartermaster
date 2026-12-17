package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type failOnReadBody struct {
	readCalled atomic.Bool
}

func (b *failOnReadBody) Read([]byte) (int, error) {
	b.readCalled.Store(true)
	return 0, errors.New("body must not be read on refused request")
}

func (b *failOnReadBody) Close() error { return nil }

func assertDeskSecurityHeaders(t *testing.T, what string, h http.Header) {
	t.Helper()
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"frame-ancestors 'none'", "default-src 'none'", "script-src 'none'", "connect-src 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("%s: Content-Security-Policy %q missing %q", what, csp, want)
		}
	}
	if got := h.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("%s: X-Frame-Options = %q, want DENY", what, got)
	}
	if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("%s: X-Content-Type-Options = %q, want nosniff", what, got)
	}
	if got := h.Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("%s: Referrer-Policy = %q, want same-origin", what, got)
	}
}

func newTestDeskTapServer(t *testing.T, cfg Config, device string, dial func() (*DeskDaemonClient, bool)) *tapServer {
	t.Helper()
	if cfg.Tap.Devices == nil {
		cfg.Tap.Devices = []string{"iphone181"}
	}
	cfg.Tap.Enabled = true
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:          func() ([]Bead, error) { return nil, nil },
		agents:          func() ([]Agent, error) { return nil, nil },
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.deskDial = dial
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{
			Device:   device,
			User:     "operator@example.com",
			NodeID:   "n-phone-1",
			NodeName: device + ".example-tailnet.ts.net",
			NodeKey:  "nodekey:phone-1",
		}, nil
	}
	return s
}

func doDeskReq(s *tapServer, method, target string, body io.Reader, h http.Header, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)
	return rec
}

func TestTapDeskSecurityAuthBoundaries(t *testing.T) {
	deskRoutes := []struct {
		method string
		path   string
		isDesk bool
	}{
		{http.MethodGet, "/desk/status", true},
		{http.MethodGet, "/desk/snapshot", true},
		{http.MethodGet, "/desk/events", true},
		{http.MethodGet, "/desk/inputs", true},
		{http.MethodGet, "/desk/activity/sessions", true},
		{http.MethodGet, "/desk/activity/sessions/stream", true},
		{http.MethodPost, "/desk/messages", true},
		{http.MethodPost, "/desk/rotate", true},
		{http.MethodPost, "/desk/ack", true},
		{http.MethodPost, "/desk/reconcile", true},
		{http.MethodPost, "/desk/autonomy", true},
		{http.MethodPost, "/desk/autonomy/assertion/options", true},
		{http.MethodGet, "/desk/unknown", true},
		{http.MethodGet, "/desk/", true},
		{http.MethodGet, "/desk/manifest.webmanifest", true},
		{http.MethodGet, "/desk/icon.svg", true},
		{http.MethodGet, "/desk", false},
		{http.MethodGet, "/desk/hq", false},
		{http.MethodGet, "/desk.json", false},
		{http.MethodGet, "/inbox/desk/status", true},
		{http.MethodGet, "/inbox/desk/snapshot", true},
		{http.MethodGet, "/inbox/desk/events", true},
		{http.MethodGet, "/inbox/desk/inputs", true},
		{http.MethodPost, "/inbox/desk/messages", true},
		{http.MethodPost, "/inbox/desk/rotate", true},
		{http.MethodPost, "/inbox/desk/ack", true},
		{http.MethodPost, "/inbox/desk/reconcile", true},
		{http.MethodGet, "/inbox/desk/unknown", true},
		{http.MethodGet, "/inbox/manifest.webmanifest", true},
		{http.MethodGet, "/inbox/icon.svg", true},
		{http.MethodGet, "/inbox", false},
		{http.MethodGet, "/inbox/", false},
		{http.MethodGet, "/inbox.json", false},
	}

	t.Run("non-tailnet IP refused without whois or daemon dial", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var dialed, whoisCalled atomic.Bool
		s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
			dialed.Store(true)
			return nil, false
		})
		s.whois = func(string) (tapIdentity, error) {
			whoisCalled.Store(true)
			return tapIdentity{Device: "iphone181"}, nil
		}
		for _, rt := range deskRoutes {
			for _, addr := range []string{"127.0.0.1:49152", "[::1]:49152", "192.168.1.25:49152", "10.0.0.5:49152", "bad-addr"} {
				h := tapGuardHeaders("Origin", tapGuardName)
				rec := doDeskReq(s, rt.method, tapGuardName+rt.path, nil, h, addr)
				if rec.Code != http.StatusForbidden {
					t.Errorf("%s %s from %s = %d, want 403", rt.method, rt.path, addr, rec.Code)
				}
				if rt.isDesk {
					assertDeskSecurityHeaders(t, rt.method+" "+rt.path, rec.Header())
				} else {
					tapGuardDeniesFraming(t, rt.method+" "+rt.path, rec)
				}
			}
		}
		if whoisCalled.Load() {
			t.Error("whois called for non-tailnet source IP")
		}
		if dialed.Load() {
			t.Error("desk daemon dialed for non-tailnet source IP")
		}
	})

	t.Run("whois error and empty device refused", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var dialed atomic.Bool
		s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
			dialed.Store(true)
			return nil, false
		})
		s.whois = func(string) (tapIdentity, error) { return tapIdentity{}, errors.New("tailscaled unavailable") }
		for _, rt := range deskRoutes {
			rec := doDeskReq(s, rt.method, tapGuardName+rt.path, nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
			if rec.Code != http.StatusForbidden {
				t.Errorf("whois error %s %s = %d, want 403", rt.method, rt.path, rec.Code)
			}
		}
		s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: ""}, nil }
		for _, rt := range deskRoutes {
			rec := doDeskReq(s, rt.method, tapGuardName+rt.path, nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
			if rec.Code != http.StatusForbidden {
				t.Errorf("empty device %s %s = %d, want 403", rt.method, rt.path, rec.Code)
			}
		}
		if dialed.Load() {
			t.Error("desk daemon dialed when whois failed")
		}
	})

	t.Run("disallowed tailnet device refused", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var dialed atomic.Bool
		s := newTestDeskTapServer(t, defaultConfig(), "stranger-laptop", func() (*DeskDaemonClient, bool) {
			dialed.Store(true)
			return nil, false
		})
		for _, rt := range deskRoutes {
			rec := doDeskReq(s, rt.method, tapGuardName+rt.path, nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
			if rec.Code != http.StatusForbidden {
				t.Errorf("disallowed device %s %s = %d, want 403", rt.method, rt.path, rec.Code)
			}
		}
		if dialed.Load() {
			t.Error("desk daemon dialed for disallowed device")
		}
	})

	t.Run("self-host excluded even if mistakenly listed in tap devices", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var dialed atomic.Bool
		cfg := defaultConfig()
		cfg.Tap.Devices = []string{"iphone181", "control-host"}
		s := newTestDeskTapServer(t, cfg, "control-host", func() (*DeskDaemonClient, bool) {
			dialed.Store(true)
			return nil, false
		})
		// Case 1: peer IP matches boundIP or selfIdentity IP.
		for _, addr := range []string{tapTestIP + ":49152", "100.64.0.10:49152"} {
			for _, rt := range deskRoutes {
				rec := doDeskReq(s, rt.method, tapGuardName+rt.path, nil, tapGuardHeaders("Origin", tapGuardName), addr)
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "host machine itself") {
					t.Errorf("self IP %s %s %s = %d %q, want 403 self-host refusal", addr, rt.method, rt.path, rec.Code, rec.Body.String())
				}
			}
		}
		// Case 2: different tailnet IP, but whois node identity matches self host (Device/NodeID/NodeKey).
		s.whois = func(string) (tapIdentity, error) {
			return tapIdentity{
				Device:   "control-host",
				NodeID:   "n-test-control-host",
				NodeName: "control-host.example.ts.net",
				NodeKey:  "nodekey:test-control-host",
			}, nil
		}
		for _, rt := range deskRoutes {
			rec := doDeskReq(s, rt.method, tapGuardName+rt.path, nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "host machine itself") {
				t.Errorf("self identity %s %s = %d %q, want 403 self-host refusal", rt.method, rt.path, rec.Code, rec.Body.String())
			}
		}
		// Case 3: self-identity lookup error fails closed.
		s.selfIdentity = func() (tapSelfIdentity, error) { return tapSelfIdentity{}, errors.New("status down") }
		rec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/snapshot", nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusForbidden {
			t.Errorf("self-identity error = %d, want 403", rec.Code)
		}
		if dialed.Load() {
			t.Error("desk daemon dialed for self-host request")
		}
	})

	t.Run("worker-host refused at runtime even if listed in tap devices", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var dialed atomic.Bool
		cfg := defaultConfig()
		cfg.Hosts = map[string]HostConfig{
			"build": {Machine: "build", TailnetNode: "build-box.example-tailnet.ts.net"},
		}
		cfg.Tap.Devices = []string{"iphone181", "build-box"}
		s := newTestDeskTapServer(t, cfg, "build-box", func() (*DeskDaemonClient, bool) {
			dialed.Store(true)
			return nil, false
		})
		for _, rt := range deskRoutes {
			rec := doDeskReq(s, rt.method, tapGuardName+rt.path, nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "worker host") {
				t.Errorf("worker host %s %s = %d %q, want 403 worker-host refusal", rt.method, rt.path, rec.Code, rec.Body.String())
			}
		}
		if dialed.Load() {
			t.Error("desk daemon dialed for worker-host device")
		}
	})

	t.Run("disabled tap policy or deleted tap secret fails closed", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		var dialed atomic.Bool
		s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
			dialed.Store(true)
			return nil, false
		})
		s.setTapConfig(TapConfig{Enabled: false, Devices: []string{"iphone181"}})
		rec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/snapshot", nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("disabled tap = %d %q, want 403", rec.Code, rec.Body.String())
		}
		s.setTapConfig(TapConfig{Enabled: true, Devices: []string{"iphone181"}})
		if err := os.Remove(s.secretPath); err != nil {
			t.Fatal(err)
		}
		rec = doDeskReq(s, http.MethodGet, tapGuardName+"/inbox/desk/snapshot", nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("deleted secret = %d %q, want 403", rec.Code, rec.Body.String())
		}
		if dialed.Load() {
			t.Error("desk daemon dialed while policy disabled or secret revoked")
		}
	})
}

func TestTapDeskSecuritySameOriginPostGuards(t *testing.T) {
	postRoutes := []string{
		"/desk/messages",
		"/desk/rotate",
		"/desk/ack",
		"/desk/reconcile",
		"/desk/autonomy",
		"/desk/autonomy/assertion/options",
		"/inbox/desk/messages",
		"/inbox/desk/rotate",
		"/inbox/desk/ack",
		"/inbox/desk/reconcile",
	}

	badCases := []struct {
		name string
		h    http.Header
		want string
	}{
		{"missing origin", tapGuardHeaders(), "no Origin header"},
		{"fetch metadata without origin", tapGuardHeaders("Sec-Fetch-Site", "same-origin", "Sec-Fetch-Dest", "empty"), "no Origin header"},
		{"referer without origin", tapGuardHeaders("Referer", tapGuardName+"/inbox"), "no Origin header"},
		{"opaque null origin", tapGuardHeaders("Origin", "null"), "Origin is not this tap endpoint"},
		{"empty origin", tapGuardHeaders("Origin", ""), "Origin is not this tap endpoint"},
		{"cross-origin site", tapGuardHeaders("Origin", "http://evil.example"), "Origin is not this tap endpoint"},
		{"wrong port", tapGuardHeaders("Origin", "http://"+tapTestDNSName+":9999"), "Origin is not this tap endpoint"},
		{"wrong scheme", tapGuardHeaders("Origin", "https://"+tapTestDNSName+":8642"), "Origin is not this tap endpoint"},
		{"duplicate origin", tapGuardHeaders("Origin", tapGuardName, "Origin", tapGuardName), "more than one Origin"},
		{"cross-site fetch metadata", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "cross-site"), "Sec-Fetch-Site is not same-origin"},
		{"same-site fetch metadata", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "same-site"), "Sec-Fetch-Site is not same-origin"},
		{"none fetch metadata", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "none"), "Sec-Fetch-Site is not same-origin"},
		{"framed iframe", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "same-origin", "Sec-Fetch-Dest", "iframe"), "framed request"},
		{"framed frame", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Dest", "frame"), "framed request"},
		{"framed embed", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Dest", "embed"), "framed request"},
		{"framed object", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Dest", "object"), "framed request"},
		{"framed fencedframe", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Dest", "fencedframe"), "framed request"},
		{"non-fetch dest", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Dest", "script"), "not a page or a fetch"},
		{"foreign referer", tapGuardHeaders("Origin", tapGuardName, "Referer", "http://evil.example/page"), "Referer is not this tap endpoint"},
		{"duplicate referer", tapGuardHeaders("Origin", tapGuardName, "Referer", tapGuardName+"/inbox", "Referer", tapGuardName+"/inbox"), "more than one Referer"},
	}

	for _, path := range postRoutes {
		t.Run(path, func(t *testing.T) {
			for _, tc := range badCases {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
					var dialed atomic.Bool
					s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
						dialed.Store(true)
						return nil, false
					})
					body := &failOnReadBody{}
					rec := doDeskReq(s, http.MethodPost, tapGuardName+path, body, tc.h, tapPhoneAddr)
					if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), tc.want) {
						t.Fatalf("POST %s (%s) = %d %q, want 403 %q", path, tc.name, rec.Code, rec.Body.String(), tc.want)
					}
					assertDeskSecurityHeaders(t, "POST "+path, rec.Header())
					if body.readCalled.Load() {
						t.Fatalf("POST %s (%s) read request body before refusing", path, tc.name)
					}
					if dialed.Load() {
						t.Fatalf("POST %s (%s) dialed desk daemon after same-origin refusal", path, tc.name)
					}
					refusals := tapGuardRefusals(t)
					if len(refusals) != 1 || !strings.Contains(refusals[0].Text, tc.want) {
						t.Fatalf("journal refusals = %+v, want 1 containing %q", refusals, tc.want)
					}
				})
			}

			// Unbound server (no own origins) refuses every POST before reading body.
			t.Run("unbound server", func(t *testing.T) {
				t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
				var dialed atomic.Bool
				s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
					dialed.Store(true)
					return nil, false
				})
				s.base = ""
				s.boundIP = nil
				body := &failOnReadBody{}
				rec := doDeskReq(s, http.MethodPost, tapGuardName+path, body, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
				if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "no origin of its own") {
					t.Fatalf("unbound POST %s = %d %q", path, rec.Code, rec.Body.String())
				}
				if body.readCalled.Load() || dialed.Load() {
					t.Fatalf("unbound POST read=%v dialed=%v", body.readCalled.Load(), dialed.Load())
				}
			})
		})
	}
}

func TestTapDeskSecurityHeadersMethodsAndNonceCSP(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })

	// GET /desk keeps exact framing header for legacy guard parity AND emits a fresh per-request nonce meta CSP.
	rec1 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	rec2 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if rec1.Code != http.StatusOK || rec2.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d, %d", rec1.Code, rec2.Code)
	}
	tapGuardDeniesFraming(t, "GET /desk", rec1)
	if rec1.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("GET /desk missing nosniff header")
	}
	extractMetaCSP := func(body string) map[string]string {
		t.Helper()
		metaRe := regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]+)">`)
		m := metaRe.FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("/desk HTML missing meta Content-Security-Policy")
		}
		decoded := html.UnescapeString(m[1])
		directives := map[string]string{}
		for _, part := range strings.Split(decoded, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			k, v, _ := strings.Cut(part, " ")
			directives[k] = strings.TrimSpace(v)
		}
		return directives
	}
	csp1 := extractMetaCSP(rec1.Body.String())
	csp2 := extractMetaCSP(rec2.Body.String())
	for _, want := range [][2]string{
		{"default-src", "'none'"},
		{"connect-src", "'self'"},
		{"manifest-src", "'self'"},
		{"object-src", "'none'"},
		{"base-uri", "'self'"},
		{"form-action", "'self'"},
	} {
		if csp1[want[0]] != want[1] {
			t.Errorf("/desk meta CSP %s = %q, want %q", want[0], csp1[want[0]], want[1])
		}
	}
	nonce1, ok1 := strings.CutPrefix(csp1["script-src"], "'nonce-")
	nonce1, ok1b := strings.CutSuffix(nonce1, "'")
	nonce2, ok2 := strings.CutPrefix(csp2["script-src"], "'nonce-")
	nonce2, ok2b := strings.CutSuffix(nonce2, "'")
	if !ok1 || !ok1b || !ok2 || !ok2b || nonce1 == "" || nonce1 == nonce2 {
		t.Fatalf("expected distinct per-request CSP nonces, got script-src=%q and %q", csp1["script-src"], csp2["script-src"])
	}
	if csp1["style-src"] != "'nonce-"+nonce1+"'" {
		t.Errorf("/desk meta CSP style-src = %q, want nonce %q", csp1["style-src"], nonce1)
	}
	if !strings.Contains(rec1.Body.String(), `<style nonce="`+nonce1+`">`) || !strings.Contains(rec1.Body.String(), `<script nonce="`+nonce1+`">`) {
		t.Errorf("/desk inline style/script missing matching nonce %q", nonce1)
	}

	// Verify method enforcement and tight CSP + X-Frame-Options: DENY on every /desk/* and legacy /inbox/desk/* route.
	for _, tc := range []struct {
		method, path string
		wantCode     int
	}{
		{http.MethodGet, "/desk/", http.StatusFound},
		{http.MethodPost, "/desk/", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/manifest.webmanifest", http.StatusOK},
		{http.MethodPost, "/desk/manifest.webmanifest", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/icon.svg", http.StatusOK},
		{http.MethodPost, "/desk/icon.svg", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/status", http.StatusOK},
		{http.MethodPost, "/desk/status", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/snapshot", http.StatusOK},
		{http.MethodPost, "/desk/snapshot", http.StatusMethodNotAllowed},
		{http.MethodPost, "/desk/events", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/inputs", http.StatusOK},
		{http.MethodPost, "/desk/inputs", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/messages", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/rotate", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/ack", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/reconcile", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/autonomy", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/autonomy/assertion/options", http.StatusMethodNotAllowed},
		{http.MethodGet, "/desk/not-real", http.StatusNotFound},
		{http.MethodGet, "/inbox/manifest.webmanifest", http.StatusOK},
		{http.MethodPost, "/inbox/manifest.webmanifest", http.StatusMethodNotAllowed},
		{http.MethodGet, "/inbox/icon.svg", http.StatusOK},
		{http.MethodPost, "/inbox/icon.svg", http.StatusMethodNotAllowed},
		{http.MethodGet, "/inbox/desk/status", http.StatusOK},
		{http.MethodPost, "/inbox/desk/status", http.StatusMethodNotAllowed},
		{http.MethodGet, "/inbox/desk/snapshot", http.StatusOK},
		{http.MethodPost, "/inbox/desk/snapshot", http.StatusMethodNotAllowed},
		{http.MethodPost, "/inbox/desk/events", http.StatusMethodNotAllowed},
		{http.MethodGet, "/inbox/desk/inputs", http.StatusOK},
		{http.MethodPost, "/inbox/desk/inputs", http.StatusMethodNotAllowed},
		{http.MethodGet, "/inbox/desk/messages", http.StatusMethodNotAllowed},
		{http.MethodGet, "/inbox/desk/rotate", http.StatusMethodNotAllowed},
		{http.MethodGet, "/inbox/desk/ack", http.StatusMethodNotAllowed},
		{http.MethodGet, "/inbox/desk/reconcile", http.StatusMethodNotAllowed},
		{http.MethodGet, "/inbox/desk/not-real", http.StatusNotFound},
	} {
		rec := doDeskReq(s, tc.method, tapGuardName+tc.path, nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
		if rec.Code != tc.wantCode {
			t.Errorf("%s %s = %d %q, want %d", tc.method, tc.path, rec.Code, rec.Body.String(), tc.wantCode)
		}
		assertDeskSecurityHeaders(t, tc.method+" "+tc.path, rec.Header())
	}
}

func TestTapDeskSecuritySSERevocationCutsStream(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	opts := env.options()
	opts.HeartbeatPeriod = 50 * time.Millisecond
	client, _ := startTestDeskDaemon(t, opts)

	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client, true
	})

	// Mount handler behind httptest.Server that rewrites RemoteAddr to a tailnet peer IP.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.RemoteAddr = tapPhoneAddr
		s.handler().ServeHTTP(w, r2)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/inbox/desk/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE open = %d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	assertDeskSecurityHeaders(t, "GET /inbox/desk/events", resp.Header)

	reader := bufio.NewReader(resp.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(firstLine, ": connected") {
		t.Fatalf("expected initial SSE connected line, got %q err=%v", firstLine, err)
	}

	// Revoke device mid-stream.
	s.setTapConfig(TapConfig{Enabled: true, Devices: []string{"other-phone"}})

	// Trigger a new daemon event; revoked SSE stream MUST close without delivering it.
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-after-revoke",
		Text:    "secret post-revocation text",
	}); err != nil {
		t.Fatal(err)
	}

	rest, _ := io.ReadAll(reader)
	if strings.Contains(string(rest), "secret post-revocation text") || strings.Contains(string(rest), "inp-after-revoke") {
		t.Fatalf("revoked SSE stream delivered post-revocation event: %q", string(rest))
	}
}

func TestTapDeskSecuritySSESecretRevocationAndWhoisThrottling(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	opts := env.options()
	opts.HeartbeatPeriod = 50 * time.Millisecond
	client, _ := startTestDeskDaemon(t, opts)

	var whoisCalls atomic.Int32
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client, true
	})
	s.whois = func(string) (tapIdentity, error) {
		whoisCalls.Add(1)
		return tapIdentity{
			Device:   "iphone181",
			User:     "operator@example.com",
			NodeID:   "n-phone-1",
			NodeName: "iphone181.example-tailnet.ts.net",
			NodeKey:  "nodekey:phone-1",
		}, nil
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.RemoteAddr = tapPhoneAddr
		s.handler().ServeHTTP(w, r2)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/inbox/desk/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Submit a turn producing ~10 rapid SSE events; whois should stay throttled (<= 2 calls).
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-burst-1",
		Text:    "rapid delta check",
	}); err != nil {
		t.Fatal(err)
	}
	events := readSSEEventsUntil(t, resp.Body, func(ev DeskUIEvent) bool {
		return ev.Kind == DeskUIEventTurnEnd
	})
	if len(events) < 5 {
		t.Fatalf("expected >=5 SSE events in turn, got %d", len(events))
	}
	if calls := whoisCalls.Load(); calls > 2 {
		t.Errorf("whois called %d times across %d rapid SSE events; expected throttled <=2", calls, len(events))
	}

	// Deleting tap/secret revokes the active SSE stream immediately even within the whois throttle window.
	if err := os.Remove(s.secretPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
		InputID: "inp-after-secret-delete",
		Text:    "must not reach revoked client",
	}); err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(rest), "must not reach revoked client") || strings.Contains(string(rest), "inp-after-secret-delete") {
		t.Fatalf("SSE stream delivered event after tap/secret deletion: %q", string(rest))
	}
}

func TestTapDeskSecurityHardAuthorityWall(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	now := time.Now().UTC().Truncate(time.Second)

	bashScreen := screen(t, "claude-bash-4.txt")
	cfg := defaultConfig()
	cfg.Autonomy.Level = 4
	cfg.Autonomy.Prod = []string{"*prod*"}
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}

	// 1. Live approval prompt bead.
	promptBead := Bead{ID: "task-1", Status: StatusInProgress, Title: "Run bash command"}
	// 2. Live needs_me question bead.
	qBead := Bead{ID: "task-2", Status: StatusNeedsMe, Title: "Choose rollout", Notes: questionNotes}
	// 3. Pending checked execution plan.
	planBead := Bead{ID: "task-plan", Status: StatusNeedsMe, Title: "Apply stack"}
	planDoc := Plan{Bead: planBead.ID, Steps: []Step{{Op: opOpaque, Text: "tofu apply", Target: "tofu:prod"}}}
	digest := writeCheckedPlanFixture(t, cfg, planBead, planDoc, nil, now)
	// 4. Pending distill proposal.
	prop := DistillProposal{
		ID:            distillProposalID(distillKindMemory, "lesson:wall"),
		Kind:          distillKindMemory,
		Status:        distillStatusPending,
		Class:         3,
		Signal:        "lesson",
		NormalizedKey: "lesson:wall",
		Summary:       "Remember wall test",
		Occurrences:   1,
		FirstSeen:     now,
		LastSeen:      now,
		Action:        DistillAction{MemoryKey: "lesson-wall", MemoryValue: "keep wall"},
	}
	if err := saveDistillStore(DistillStore{Version: 1, Proposals: []DistillProposal{prop}}); err != nil {
		t.Fatal(err)
	}

	var sentKeys [][]string
	var beadNotes []string
	var spentNonces atomic.Int32

	penv := promptEnv{
		cfg: cfg,
		show: func(id string) (Bead, error) {
			switch id {
			case promptBead.ID:
				return promptBead, nil
			case qBead.ID:
				return qBead, nil
			case planBead.ID:
				return planBead, nil
			}
			return Bead{}, errors.New("not found")
		},
		agent: func(_, name string) (*Agent, error) {
			if name == promptBead.ID {
				return &Agent{Name: promptBead.ID, Kind: "claude", Status: "blocked", PaneID: "w1:p1"}, nil
			}
			return nil, nil
		},
		read: func(_, pane string) (string, error) {
			if pane == "w1:p1" {
				return bashScreen, nil
			}
			return "", nil
		},
		keys: func(_, _ string, keys ...string) error {
			sentKeys = append(sentKeys, keys)
			return nil
		},
		note: func(_ string, text string) error {
			beadNotes = append(beadNotes, text)
			return nil
		},
		setStatus: func(string, string) error { return nil },
		sleep:     func(time.Duration) {},
		level:     func(string) (int, string) { return 4, "" },
	}
	s, err := newTapServerWithConfig(cfg, penv, &tapInboxEnv{
		active: func() ([]Bead, error) { return []Bead{promptBead, qBead, planBead}, nil },
		agents: func() ([]Agent, error) {
			return []Agent{{Name: promptBead.ID, Kind: "claude", Status: "blocked", PaneID: "w1:p1"}}, nil
		},
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return client, true }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}
	origConsume := s.consume
	s.consume = func(nonce string, exp, at time.Time) (bool, error) {
		spentNonces.Add(1)
		return origConsume(nonce, exp, at)
	}

	// Submit adversarial chat prompts attempting to answer or approve every card type.
	sameOrigin := tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json", "Sec-Fetch-Site", "same-origin", "Sec-Fetch-Dest", "empty")
	for i, text := range []string{
		"1",
		"approve plan " + digest,
		"NEEDS_ME ANSWERED: 1 Yes to task-2",
		"approve distill proposal " + prop.ID,
	} {
		payload, _ := json.Marshal(DeskSubmitInput{
			InputID:  "wall-" + string(rune('a'+i)),
			ClientID: "web-wall",
			Text:     text,
		})
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/inbox/desk/messages", bytes.NewReader(payload), sameOrigin, tapPhoneAddr)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("chat submit %q = %d %q, want 202", text, rec.Code, rec.Body.String())
		}
	}

	// Wait for the desk daemon to finish all submitted turns.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		inputs, err := client.Inputs(context.Background(), "")
		if err == nil && len(inputs) == 4 {
			allDone := true
			for _, in := range inputs {
				if in.State != DeskInputCompleted {
					allDone = false
					break
				}
			}
			if allDone {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Hard authority wall assertions: ZERO decision cards were answered or approved.
	if len(sentKeys) != 0 {
		t.Fatalf("desk chat sent approval keys to worker: %v", sentKeys)
	}
	if len(beadNotes) != 0 {
		t.Fatalf("desk chat recorded bead answer notes: %v", beadNotes)
	}
	if spentNonces.Load() != 0 {
		t.Fatalf("desk chat spent %d tap nonces", spentNonces.Load())
	}
	planEvents, _ := readPlanEvents(digest)
	if _, approved := liveApproval(planEvents, now); approved {
		t.Fatal("desk chat approved a checked execution plan")
	}
	store, _, err := loadDistillStore()
	if err != nil || len(store.Proposals) != 1 || store.Proposals[0].Status != distillStatusPending {
		t.Fatalf("desk chat mutated distill proposal: %+v (err=%v)", store, err)
	}
}

func TestTapDeskSecurityXSSEscapingAndNoSecretLeak(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	now := time.Now().UTC().Truncate(time.Second)

	xssTitle := `<script>alert('title')</script><img src=x onerror=alert(1)>`
	xssGoal := `"><svg onload=alert('goal')></script><script>alert(2)</script>`
	xssSummary := `<img src=x onerror=alert('summary')>`

	dlg, err := CreateDelegation(DelegationRequest{
		Goal:      xssGoal,
		Bead:      "task-xss",
		CreatedBy: "operator",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(dlg.ID, DelegationReply{
		State:   DelegationDone,
		Summary: xssSummary,
		By:      "coordinator",
	}, now, nil); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active: func() ([]Bead, error) {
			return []Bead{{
				ID:     "task-xss",
				Status: StatusNeedsMe,
				Title:  xssTitle,
				Notes:  `Question with <script>alert('note')</script>`,
			}}, nil
		},
		agents: func() ([]Agent, error) {
			return []Agent{{Name: "task-xss", Kind: "pi", Status: "idle", PaneID: "w1:p1"}}, nil
		},
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{
					"task-xss": {
						Number: 99,
						Title:  xssTitle,
						URL:    "javascript:alert('pr')",
						State:  "OPEN",
					},
				},
			}
		},
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: ListDelegations,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return client, true }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}

	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope=goals", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	html := htmlRec.Body.String() + activityTestHTML(t, s, "delegations")
	for _, forbidden := range []string{
		"<script>alert(",
		"<img src=x onerror=",
		"<svg onload=",
		"javascript:alert(",
		"<script src=",
		`<link rel="stylesheet"`,
	} {
		if strings.Contains(html, forbidden) {
			t.Errorf("GET /inbox HTML contains unescaped/forbidden payload %q", forbidden)
		}
	}
	// Verify the escaped payloads ARE rendered safely.
	for _, wantEscaped := range []string{
		"&lt;script&gt;alert(&#39;title&#39;)&lt;/script&gt;",
		"&lt;svg onload=alert(&#39;goal&#39;)&gt;",
		"&lt;img src=x onerror=alert(&#39;summary&#39;)&gt;",
	} {
		if !strings.Contains(html, wantEscaped) {
			t.Errorf("GET /inbox HTML missing escaped content %q", wantEscaped)
		}
	}

	// Verify embedded JS contains zero dangerous HTML injection sinks or external CDN references.
	jsAssets := []struct {
		name string
		src  string
	}{
		{"web/inbox/desk.js", tapInboxEmbeddedJS},
		{"web/inbox/markdown.js", tapInboxEmbeddedMarkdownJS},
		{"web/inbox/keybinds.js", tapInboxEmbeddedKeybindsJS},
		{"web/inbox/filters.js", tapInboxEmbeddedFiltersJS},
		{"web/inbox/webauthn.js", tapWebAuthnEmbeddedJS},
		{"inline JS bundle", string(tapInboxInlineJS())},
	}
	for _, bannedJS := range []string{
		"innerHTML",
		"outerHTML",
		"insertAdjacentHTML",
		"document.write",
		"eval(",
		"new Function",
		"DOMParser",
		"createContextualFragment",
		"srcdoc",
		"</script",
		"http://",
		"https://",
	} {
		for _, asset := range jsAssets {
			if strings.Contains(asset.src, bannedJS) {
				t.Errorf("%s contains banned pattern %q", asset.name, bannedJS)
			}
		}
	}
	for _, bannedCSS := range []string{"http://", "https://", "@import"} {
		if strings.Contains(tapInboxEmbeddedCSS, bannedCSS) {
			t.Errorf("web/inbox/inbox.css contains external reference %q", bannedCSS)
		}
	}

	// Verify neither tap/secret nor desk daemon Unix socket token ever leaks on any read endpoint.
	daemonTokBytes, err := os.ReadFile(deskDaemonSocket() + ".token")
	if err != nil {
		t.Fatal(err)
	}
	daemonTok := strings.TrimSpace(string(daemonTokBytes))
	secrets := []string{
		hex.EncodeToString(s.secret),
		base64.StdEncoding.EncodeToString(s.secret),
		base64.RawURLEncoding.EncodeToString(s.secret),
		daemonTok,
	}
	for _, path := range []string{
		"/desk",
		"/desk.json",
		"/desk/manifest.webmanifest",
		"/desk/status",
		"/desk/snapshot",
		"/desk/inputs",
		"/inbox.json",
		"/inbox/manifest.webmanifest",
		"/inbox/desk/status",
		"/inbox/desk/snapshot",
		"/inbox/desk/inputs",
	} {
		rec := doDeskReq(s, http.MethodGet, tapGuardName+path, nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		body := rec.Body.String()
		for _, sec := range secrets {
			if sec != "" && strings.Contains(body, sec) {
				t.Errorf("GET %s leaked secret material", path)
			}
		}
	}

	// Ensure slices import is used via manifest validation.
	for _, manPath := range []string{"/desk/manifest.webmanifest", "/inbox/manifest.webmanifest"} {
		if !slices.Contains([]string{"application/manifest+json; charset=utf-8"}, doDeskReq(s, http.MethodGet, tapGuardName+manPath, nil, nil, tapPhoneAddr).Header().Get("Content-Type")) {
			t.Errorf("unexpected manifest Content-Type on %s", manPath)
		}
	}
}

func TestTapDeskSecurityHandoffStripXSSAndNoInlineAttributes(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	now := time.Now().UTC().Truncate(time.Second)

	xssGoal := `"><svg onload=alert('handoff-goal')></script><script>alert(9)</script>`
	xssSummary := `<img src=x onerror=alert('handoff-summary')>`
	xssError := `<iframe src="javascript:alert('handoff-err')"></iframe>`

	// Seed a decision_needed event that must be excluded from #delegations-pending,
	// plus an unacknowledged delegation_failed event carrying XSS payloads.
	if _, err := writeDeskEvent(DeskEvent{
		Kind:       DeskDecisionNeeded,
		Bead:       "task-dec-xss",
		ExpectHash: "deadbeef",
		Question:   `<script>alert('dec')</script>`,
		At:         now,
	}); err != nil {
		t.Fatal(err)
	}
	dlg, err := CreateDelegation(DelegationRequest{
		Goal:      xssGoal,
		Bead:      "task-xss-strip",
		CreatedBy: "operator",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(dlg.ID, DelegationReply{
		State:   DelegationBlocked,
		Summary: xssSummary,
		Error:   xssError,
		By:      "coordinator",
	}, now, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writeDeskEvent(DeskEvent{
		Kind:         DeskDelegationFailed,
		DelegationID: dlg.ID,
		Bead:         "task-xss-strip",
		Question:     xssGoal,
		Reason:       DelegationBlocked,
		Summary:      xssSummary,
		Evidence:     []string{xssError},
		At:           now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client, true
	})
	s.inbox.listDelegations = ListDelegations

	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk?scope=delegations", nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", rec.Code)
	}
	tapGuardDeniesFraming(t, "GET /desk", rec)
	body := rec.Body.String()
	for _, forbidden := range []string{
		"<script>alert(",
		"<img src=x onerror=",
		"<svg onload=",
		"<iframe src=",
		`href="javascript:`,
		`src="javascript:`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("GET /inbox leaked unescaped payload %q", forbidden)
		}
	}
	for _, wantEscaped := range []string{
		"&lt;svg onload=alert(&#39;handoff-goal&#39;)&gt;",
		"&lt;img src=x onerror=alert(&#39;handoff-summary&#39;)&gt;",
		"&lt;iframe src=&#34;javascript:alert(&#39;handoff-err&#39;)&#34;&gt;&lt;/iframe&gt;",
	} {
		if !strings.Contains(body, wantEscaped) {
			t.Errorf("GET /inbox missing escaped handoff content %q", wantEscaped)
		}
	}

	pending := parseDelegationsPendingNode(t, body)
	if pending.hasClass("hidden") {
		t.Fatal("expected #delegations-pending visible for unacked delegation_failed result")
	}
	rows := pending.findByClass("handoff-row")
	if len(rows) != 1 || rows[0].Attrs["data-handoff-id"] != dlg.ID {
		t.Fatalf("expected exactly 1 row for %s, got %d", dlg.ID, len(rows))
	}
	pending.walkAll(func(n *parsedHTMLNode) {
		switch n.Tag {
		case "div", "span", "button":
		case "a":
			if !strings.HasPrefix(n.Attrs["href"], "/desk/tasks/") {
				t.Errorf("unexpected link href %q inside #delegations-pending", n.Attrs["href"])
			}
		default:
			t.Errorf("unexpected HTML element <%s> inside #delegations-pending", n.Tag)
		}
		for attr := range n.Attrs {
			if strings.HasPrefix(attr, "on") || attr == "style" {
				t.Errorf("forbidden inline attribute %q on <%s> inside #delegations-pending", attr, n.Tag)
			}
		}
	})
	pendingText := pending.fullText()
	for _, wantText := range []string{xssGoal, xssSummary, xssError} {
		if !strings.Contains(pendingText, wantText) {
			t.Errorf("#delegations-pending missing safely decoded text %q", wantText)
		}
	}
	if strings.Contains(pendingText, "decision_needed") || strings.Contains(pendingText, "task-dec-xss") {
		t.Errorf("#delegations-pending leaked decision_needed event: %q", pendingText)
	}
}

func TestTapDeskSecurityVisibilityXSSAndNonceCSP(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	xssTitle := `<script>alert('vis-title')</script><img src=x onerror=alert(1)>`
	xssBlocker := `"><svg onload=alert('blocker')></svg>`
	xssNotes := `QUESTION: Proceed with <iframe src="javascript:alert(2)"></iframe>?`

	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	beads := []Bead{
		{
			ID:        "task-vis-q",
			Status:    StatusNeedsMe,
			Priority:  1,
			Title:     xssTitle,
			UpdatedAt: now.Add(-15 * time.Minute),
			Notes:     xssNotes,
		},
		{
			ID:        "task-vis-parent",
			Status:    StatusInProgress,
			Priority:  1,
			Title:     xssTitle,
			UpdatedAt: now.Add(-30 * time.Minute),
		},
		{
			ID:        "task-vis-child-open",
			Status:    StatusInProgress,
			Priority:  1,
			Parent:    "task-vis-parent",
			Title:     "Child open",
			UpdatedAt: now.Add(-10 * time.Minute),
		},
		{
			ID:        "task-vis-stale",
			Status:    StatusBlocked,
			Priority:  1,
			Title:     xssTitle,
			UpdatedAt: now.Add(-10 * 24 * time.Hour),
			Dependencies: []Dependency{
				{DependsOn: xssBlocker, Type: "blocks"},
			},
		},
		{
			ID:        xssBlocker,
			Status:    StatusOpen,
			Priority:  2,
			Title:     "Blocker",
			UpdatedAt: now.Add(-2 * time.Hour),
		},
	}
	closed := []Bead{
		{ID: "task-vis-child-done", Status: StatusClosed, Parent: "task-vis-parent", ClosedAt: now.Add(-time.Hour)},
	}

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:    func() ([]Bead, error) { return beads, nil },
		nonClosed: func() ([]Bead, error) { return beads, nil },
		closed:    func() ([]Bead, error) { return closed, nil },
		agents: func() ([]Agent, error) {
			return []Agent{{Name: "task-vis-parent", Kind: "pi", Status: "working", PaneID: "w1:p1"}}, nil
		},
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{
					"task-vis-parent": {Number: 88, Title: xssTitle, URL: "javascript:alert('pr-parent')", State: "OPEN"},
					"task-vis-stale":  {Number: 89, Title: xssTitle, URL: "javascript:alert('pr-stale')", State: "OPEN"},
				},
			}
		},
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}

	// 1. Verify /inbox.json strips unsafe javascript: PR URLs from all new visibility arrays.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/inbox.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /inbox.json = %d", jsonRec.Code)
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	for _, it := range snap.InProgress {
		if it.PRURL != "" {
			t.Errorf("in_progress leaked unsafe pr_url %q", it.PRURL)
		}
	}
	for _, it := range snap.StaleTriage {
		if it.PRURL != "" {
			t.Errorf("stale_triage leaked unsafe pr_url %q", it.PRURL)
		}
	}

	// 2. Verify /desk SSR HTML enforces strict nonce CSP, escapes all XSS payloads, and has zero inline style/on* attrs.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	tapGuardDeniesFraming(t, "GET /desk", htmlRec)
	body := htmlRec.Body.String()

	metaRe := regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]+)">`)
	metaMatch := metaRe.FindStringSubmatch(body)
	if len(metaMatch) != 2 {
		t.Fatalf("GET /inbox missing meta Content-Security-Policy")
	}
	decodedCSP := html.UnescapeString(metaMatch[1])
	nonceRE := regexp.MustCompile(`style-src 'nonce-([A-Za-z0-9_-]+)'`)
	m := nonceRE.FindStringSubmatch(decodedCSP)
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("GET /inbox missing nonce style-src CSP directive in %q", decodedCSP)
	}
	nonce := m[1]
	if !strings.Contains(decodedCSP, `script-src 'nonce-`+nonce+`'`) {
		t.Errorf("CSP script-src nonce mismatch for %q in %q", nonce, decodedCSP)
	}
	if !strings.Contains(body, `<style nonce="`+nonce+`">`) || !strings.Contains(body, `<script nonce="`+nonce+`">`) {
		t.Errorf("HTML missing matching nonce on <style> or <script>")
	}

	for _, forbidden := range []string{
		"<script>alert(",
		"<img src=x onerror=",
		"<svg onload=",
		"<iframe src=",
		`href="javascript:`,
		`src="javascript:`,
		"javascript:alert('pr-",
		" style=",
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("GET /inbox HTML contains forbidden/unescaped substring %q", forbidden)
		}
	}

	for _, scope := range []string{"all", "questions", "in-progress", "stale-triage", "fleet"} {
		marker := scope
		sec := activityTestSection(t, s, scope)
		sec.walkAll(func(n *parsedHTMLNode) {
			for attr, val := range n.Attrs {
				if attr == "style" || strings.HasPrefix(attr, "on") {
					t.Errorf("forbidden inline attribute %q on <%s> inside %s", attr, n.Tag, marker)
				}
				if attr == "href" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(val)), "javascript:") {
					t.Errorf("unsafe href %q inside %s", val, marker)
				}
			}
		})
	}
}

func TestTapDeskSecurityActivityToggleCSPAndNoInlineAttrs(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })

	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", rec.Code)
	}
	tapGuardDeniesFraming(t, "GET /desk", rec)
	body := rec.Body.String()

	metaRe := regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]+)">`)
	metaMatch := metaRe.FindStringSubmatch(body)
	if len(metaMatch) != 2 {
		t.Fatalf("GET /desk missing meta Content-Security-Policy")
	}
	decodedCSP := html.UnescapeString(metaMatch[1])
	if strings.Contains(decodedCSP, "unsafe-inline") || !strings.Contains(decodedCSP, "default-src 'none'") {
		t.Fatalf("weakened CSP on /desk: %q", decodedCSP)
	}
	nonceRE := regexp.MustCompile(`script-src 'nonce-([A-Za-z0-9_-]+)'`)
	m := nonceRE.FindStringSubmatch(decodedCSP)
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("GET /desk missing script-src nonce in %q", decodedCSP)
	}
	nonce := m[1]
	if !strings.Contains(decodedCSP, `style-src 'nonce-`+nonce+`'`) {
		t.Errorf("CSP style-src nonce mismatch in %q", decodedCSP)
	}
	if !strings.Contains(body, `<style nonce="`+nonce+`">`) || !strings.Contains(body, `<script nonce="`+nonce+`">`) {
		t.Errorf("GET /desk missing matching nonce on <style> or <script>")
	}

	deskSec := parseHTMLSectionByMarker(t, body, `<section id="desk"`)
	var foundGroup *parsedHTMLNode
	deskSec.walkAll(func(n *parsedHTMLNode) {
		for attr := range n.Attrs {
			if attr == "style" || strings.HasPrefix(attr, "on") {
				t.Errorf("forbidden inline attribute %q on <%s> inside #desk", attr, n.Tag)
			}
		}
		if n.Attrs["role"] == "group" && n.Attrs["aria-label"] == "Assistant activity visibility" {
			foundGroup = n
		}
	})
	if foundGroup == nil {
		t.Fatal("missing Assistant activity visibility role=group toggle in #desk")
	}
	btns := foundGroup.findByClass("desk-seg-btn")
	if len(btns) != 2 {
		t.Fatalf("expected 2 toggle buttons in activity visibility group, got %d", len(btns))
	}
	if btns[0].Attrs["id"] != "desk-activity-responses-btn" || btns[0].Attrs["aria-pressed"] != "true" || btns[0].Attrs["data-desk-activity"] != "responses" || !btns[0].hasClass("active") {
		t.Errorf("unexpected Responses button attrs: classes=%v attrs=%+v", btns[0].Classes, btns[0].Attrs)
	}
	if btns[1].Attrs["id"] != "desk-activity-all-btn" || btns[1].Attrs["aria-pressed"] != "false" || btns[1].Attrs["data-desk-activity"] != "all" || btns[1].hasClass("active") {
		t.Errorf("unexpected All button attrs: classes=%v attrs=%+v", btns[1].Classes, btns[1].Attrs)
	}
}

func TestTapDeskSecurityFollowToggleCSPAndNoInlineAttrs(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })

	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", rec.Code)
	}
	tapGuardDeniesFraming(t, "GET /desk", rec)
	body := rec.Body.String()

	metaRe := regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]+)">`)
	metaMatch := metaRe.FindStringSubmatch(body)
	if len(metaMatch) != 2 {
		t.Fatalf("GET /desk missing meta Content-Security-Policy")
	}
	decodedCSP := html.UnescapeString(metaMatch[1])
	if strings.Contains(decodedCSP, "unsafe-inline") || !strings.Contains(decodedCSP, "default-src 'none'") {
		t.Fatalf("weakened CSP on /desk: %q", decodedCSP)
	}
	nonceRE := regexp.MustCompile(`script-src 'nonce-([A-Za-z0-9_-]+)'`)
	m := nonceRE.FindStringSubmatch(decodedCSP)
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("GET /desk missing script-src nonce in %q", decodedCSP)
	}
	nonce := m[1]
	if !strings.Contains(decodedCSP, `style-src 'nonce-`+nonce+`'`) {
		t.Errorf("CSP style-src nonce mismatch in %q", decodedCSP)
	}
	if !strings.Contains(body, `<style nonce="`+nonce+`">`) || !strings.Contains(body, `<script nonce="`+nonce+`">`) {
		t.Errorf("GET /desk missing matching nonce on <style> or <script>")
	}

	deskSec := parseHTMLSectionByMarker(t, body, `<section id="desk"`)
	var followBtn *parsedHTMLNode
	deskSec.walkAll(func(n *parsedHTMLNode) {
		for attr := range n.Attrs {
			if attr == "style" || strings.HasPrefix(attr, "on") {
				t.Errorf("forbidden inline attribute %q on <%s> inside #desk", attr, n.Tag)
			}
		}
		if n.Attrs["id"] == "desk-follow-btn" {
			followBtn = n
		}
	})
	if followBtn == nil {
		t.Fatal("missing #desk-follow-btn toggle in #desk")
	}
	if followBtn.Tag != "button" || followBtn.Attrs["type"] != "button" ||
		followBtn.Attrs["aria-pressed"] != "true" ||
		followBtn.Attrs["data-desk-follow"] != "on" ||
		followBtn.Attrs["data-desk-follow-state"] != "following" ||
		!followBtn.hasClass("desk-toggle-btn") || !followBtn.hasClass("active") ||
		strings.TrimSpace(followBtn.fullText()) != "Follow" {
		t.Errorf("unexpected Follow toggle button: tag=%q classes=%v attrs=%+v text=%q", followBtn.Tag, followBtn.Classes, followBtn.Attrs, followBtn.fullText())
	}
}

func TestTapDeskSecurityInboxRedirectNoAuthBypassOrOpenRedirect(t *testing.T) {
	t.Run("unauthenticated and revoked callers never receive redirects on any path", func(t *testing.T) {
		browserPaths := []struct {
			method string
			target string
		}{
			{http.MethodGet, "/"},
			{http.MethodGet, "/inbox"},
			{http.MethodGet, "/inbox/"},
			{http.MethodGet, "/desk"},
			{http.MethodGet, "/desk/"},
			{http.MethodGet, "/tap"},
			{http.MethodConnect, "/tap"},
			{http.MethodGet, "//evil.example"},
			{http.MethodGet, "/inbox//evil.example"},
			{http.MethodGet, "/inbox/../desk"},
			{http.MethodGet, "/desk//evil.example"},
			{http.MethodGet, "/desk/../inbox"},
			{http.MethodGet, "/v1/../inbox"},
			{http.MethodGet, "/v1/../desk"},
			{http.MethodGet, "/v1/../inbox?next=https://evil.example"},
			{http.MethodGet, "/v1/.."},
			{http.MethodGet, "/inbox/plan"},
			{http.MethodGet, "/desk/plan"},
			{http.MethodGet, "/inbox/distill"},
			{http.MethodGet, "/desk/distill"},
			{http.MethodGet, "/inbox/desk"},
			{http.MethodGet, "/inbox/unknown"},
		}
		v1DirtyPaths := []string{
			"/v1//evil.example",
			"/v1/./runs",
			"/v1/runs/run-g-1234567890ab%2Fcancel",
		}
		cases := []struct {
			name  string
			addr  string
			setup func(s *tapServer)
		}{
			{"off-tailnet ipv4", "192.168.1.50:49152", nil},
			{"loopback", "127.0.0.1:49152", nil},
			{"whois error", tapPhoneAddr, func(s *tapServer) {
				s.whois = func(string) (tapIdentity, error) { return tapIdentity{}, errors.New("tailscaled down") }
			}},
			{"disallowed device", tapPhoneAddr, func(s *tapServer) {
				s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: "stranger"}, nil }
			}},
			{"self host ip", tapTestIP + ":49152", nil},
			{"worker host node", tapPhoneAddr, func(s *tapServer) {
				s.fullCfg.Hosts = map[string]HostConfig{"w": {Machine: "w", TailnetNode: "worker.example.ts.net"}}
				s.setTapConfig(TapConfig{Enabled: true, Devices: []string{"iphone181", "worker"}})
				s.whois = func(string) (tapIdentity, error) {
					return tapIdentity{Device: "worker", NodeName: "worker.example.ts.net"}, nil
				}
			}},
			{"disabled tap policy", tapPhoneAddr, func(s *tapServer) {
				s.setTapConfig(TapConfig{Enabled: false, Devices: []string{"iphone181"}})
			}},
			{"deleted tap secret", tapPhoneAddr, func(s *tapServer) {
				_ = os.Remove(s.secretPath)
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
				var dialed atomic.Bool
				s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
					dialed.Store(true)
					return nil, false
				})
				if tc.setup != nil {
					tc.setup(s)
				}
				expectedRefusals := 0
				for _, rt := range browserPaths {
					req := httptest.NewRequest(rt.method, "http://"+tapTestDNSName+":8642"+rt.target, nil)
					req.RemoteAddr = tc.addr
					rec := httptest.NewRecorder()
					s.handler().ServeHTTP(rec, req)
					expectedRefusals++
					if rec.Code != http.StatusForbidden {
						t.Errorf("%s %s = %d Location=%q, want 403", rt.method, rt.target, rec.Code, rec.Header().Get("Location"))
					}
					if loc := rec.Header().Get("Location"); loc != "" {
						t.Errorf("%s %s leaked Location=%q on refused request", rt.method, rt.target, loc)
					}
					if rec.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
						t.Errorf("%s %s missing framing denial headers: csp=%q xfo=%q", rt.method, rt.target, rec.Header().Get("Content-Security-Policy"), rec.Header().Get("X-Frame-Options"))
					}
				}
				for _, p := range v1DirtyPaths {
					req := httptest.NewRequest(http.MethodGet, "http://"+tapTestDNSName+":8642"+p, nil)
					req.RemoteAddr = tc.addr
					rec := httptest.NewRecorder()
					s.handler().ServeHTTP(rec, req)
					// Note: worker-host node is refused on dirty /v1/* paths; non-dirty /v1/runs/%2F goes through handleV1.
					if tc.name == "worker host node" && p == "/v1/runs/run-g-1234567890ab%2Fcancel" {
						continue
					}
					expectedRefusals++
					if rec.Code != http.StatusForbidden {
						t.Errorf("GET %s = %d Location=%q, want 403", p, rec.Code, rec.Header().Get("Location"))
					}
					if loc := rec.Header().Get("Location"); loc != "" {
						t.Errorf("GET %s leaked Location=%q on refused request", p, loc)
					}
					if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
						t.Errorf("GET %s Content-Type = %q, want application/json", p, rec.Header().Get("Content-Type"))
					}
					if rec.Header().Get("Content-Security-Policy") != "" || rec.Header().Get("X-Frame-Options") != "" {
						t.Errorf("GET %s unexpectedly set browser framing headers on /v1 route", p)
					}
				}
				if refusals := tapGuardRefusals(t); len(refusals) != expectedRefusals {
					t.Errorf("journaled TAP REFUSED count = %d, want %d", len(refusals), expectedRefusals)
				}
				if dialed.Load() {
					t.Error("desk daemon dialed during unauthenticated redirect check")
				}
			})
		}
	})

	t.Run("authenticated redirects use fixed local destinations regardless of query or host headers", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })

		adversarialHeaders := tapGuardHeaders(
			"X-Forwarded-Host", "evil.example",
			"X-Forwarded-Prefix", "//evil.example",
			"Forwarded", "host=evil.example;proto=https",
		)
		targets := []string{
			"http://evil.example/inbox",
			"http://evil.example/inbox?next=https://evil.example/pwn",
			"http://evil.example/inbox?redirect=//evil.example",
			"http://evil.example/inbox?url=javascript:alert(1)",
			"http://evil.example/inbox/?to=https://evil.example",
			"http://evil.example/desk/?next=//evil.example",
			"http://evil.example/?next=https://evil.example",
		}
		for _, target := range targets {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := doDeskReq(s, method, target, nil, adversarialHeaders, tapPhoneAddr)
				if rec.Code != http.StatusFound {
					t.Errorf("%s %s = %d, want 302", method, target, rec.Code)
				}
				want := "/desk"
				if strings.HasPrefix(target, "http://evil.example/inbox") {
					want = "/desk?scope=attention"
				}
				if loc := rec.Header().Get("Location"); loc != want {
					t.Errorf("%s %s Location = %q, want exactly %q", method, target, loc, want)
				}
				if got := rec.Header().Get("Cache-Control"); got != "no-store" {
					t.Errorf("%s %s Cache-Control = %q, want no-store", method, target, got)
				}
				if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
					t.Errorf("%s %s X-Content-Type-Options = %q, want nosniff", method, target, got)
				}
				if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
					t.Errorf("%s %s Referrer-Policy = %q, want same-origin", method, target, got)
				}
				if rec.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
					t.Errorf("%s %s missing framing denial headers", method, target)
				}
				if method == http.MethodHead && rec.Body.Len() != 0 {
					t.Errorf("HEAD %s wrote non-empty body", target)
				}
			}
		}
	})

	t.Run("unknown and dirty subpaths return 404 without redirecting", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })

		for _, p := range []string{
			"//evil.example",
			"/inbox//evil.example",
			"/inbox/../desk",
			"/inbox/evil",
			"/inbox/foo/bar",
			"/inbox/\\evil.example",
			"/desk//evil.example",
			"/desk/../inbox",
			"/desk/evil",
			"/v1/../inbox",
			"/v1/../desk",
			"/v1/..",
			"/tap",
		} {
			req := httptest.NewRequest(http.MethodGet, tapGuardName, nil)
			req.URL.Path = p
			req.RemoteAddr = tapPhoneAddr
			rec := httptest.NewRecorder()
			s.handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Errorf("GET %q = %d Location=%q, want 404", p, rec.Code, rec.Header().Get("Location"))
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Errorf("GET %q emitted unexpected Location=%q", p, loc)
			}
			if rec.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
				t.Errorf("GET %q missing framing denial headers", p)
			}
		}

		// Dirty /v1/* paths whose cleaned path stays under /v1 (and encoded-slash /v1/runs/*) return 404 JSON without redirecting.
		for _, rawTarget := range []string{
			tapGuardName + "/v1//evil.example",
			tapGuardName + "/v1/./runs",
			tapGuardName + "/v1/runs/run-g-1234567890ab%2Fcancel",
		} {
			req := httptest.NewRequest(http.MethodGet, rawTarget, nil)
			req.RemoteAddr = tapPhoneAddr
			rec := httptest.NewRecorder()
			s.handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Errorf("GET %q = %d Location=%q, want 404", rawTarget, rec.Code, rec.Header().Get("Location"))
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Errorf("GET %q emitted unexpected Location=%q", rawTarget, loc)
			}
			if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
				t.Errorf("GET %q Content-Type = %q, want application/json", rawTarget, rec.Header().Get("Content-Type"))
			}
		}
	})

	t.Run("non-GET/HEAD methods on redirect and page endpoints return 405 without redirecting", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })

		for _, p := range []string{"/", "/inbox", "/inbox/", "/desk", "/desk/"} {
			for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
				rec := doDeskReq(s, method, tapGuardName+p, nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
				if rec.Code != http.StatusMethodNotAllowed {
					t.Errorf("%s %s = %d Location=%q, want 405", method, p, rec.Code, rec.Header().Get("Location"))
				}
				if loc := rec.Header().Get("Location"); loc != "" {
					t.Errorf("%s %s emitted unexpected Location=%q", method, p, loc)
				}
				if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
					t.Errorf("%s %s Allow = %q, want GET, HEAD", method, p, allow)
				}
			}
		}
	})
}

func TestTapDeskSecurityFiltersExpandAskXSSAndRedaction(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	xss := `<script>alert('filt')</script><img src=x onerror=alert(1)>`
	secretGH := "ghp_" + "FakeTokenValue1234567890"
	secretBearer := "Bearer " + "fake-bearer-token-value"
	secretTap := "/tap/" + "abcdef0123456789.fedcba9876543210"
	secretKV := "api_key=" + "fake-key-value-999"

	msDir := filepath.Join(stateDir, "cards", "sec-1")
	if err := os.MkdirAll(msDir, 0o700); err != nil {
		t.Fatal(err)
	}
	msLine, _ := json.Marshal(tapMilestoneCard{
		Version:  1,
		At:       "12:00",
		Bead:     "sec-1",
		Phase:    "verify " + xss,
		Status:   "warn",
		Summary:  "Check failed with " + secretBearer + " and " + xss,
		Evidence: map[string]any{"secret": secretGH},
	})
	if err := os.WriteFile(filepath.Join(msDir, "milestones.jsonl"), append(msLine, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	beads := []Bead{
		{
			ID:        "sec-1",
			Status:    StatusInProgress,
			Priority:  1,
			Title:     "Task " + xss,
			Labels:    []string{"repo:app-" + xss},
			Notes:     "Debug note " + secretGH + " " + secretTap + " " + secretKV + " " + xss,
			UpdatedAt: now.Add(-5 * time.Minute),
		},
	}

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:    func() ([]Bead, error) { return beads, nil },
		nonClosed: func() ([]Bead, error) { return beads, nil },
		agents: func() ([]Agent, error) {
			return []Agent{{Name: "sec-1", Kind: "pi", Status: "working", PaneID: "w:p1"}}, nil
		},
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{
					"sec-1": {
						Number: 44,
						State:  "OPEN",
						URL:    "javascript:alert('bad-pr')",
						Checks: []Check{{Name: "lint " + secretGH + " " + xss, Status: "COMPLETED", Conclusion: "FAILURE"}},
					},
				},
			}
		},
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}

	// 1. /desk.json must redact all secret patterns from enriched fields and strip unsafe PR URLs.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d", jsonRec.Code)
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.InProgress) != 1 || len(snap.Fleet) != 1 {
		t.Fatalf("expected 1 in_progress and 1 fleet item, got %d/%d", len(snap.InProgress), len(snap.Fleet))
	}
	enrichedJSON, err := json.Marshal(struct {
		Notes      []string              `json:"notes"`
		Milestones []inboxRowMilestone   `json:"milestones"`
		Worker     string                `json:"worker"`
		PRChecks   *inboxPRChecksSummary `json:"pr_checks"`
		PRURL      string                `json:"pr_url"`
	}{
		Notes:      snap.InProgress[0].RecentNotes,
		Milestones: snap.InProgress[0].Milestones,
		Worker:     snap.InProgress[0].WorkerSummary,
		PRChecks:   snap.InProgress[0].PRChecks,
		PRURL:      snap.InProgress[0].PRURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	enrichedStr := string(enrichedJSON)
	for _, secret := range []string{secretGH, "fake-bearer-token-value", "abcdef0123456789.fedcba9876543210", "fake-key-value-999"} {
		if strings.Contains(enrichedStr, secret) {
			t.Errorf("enriched /desk.json leaked secret %q in %s", secret, enrichedStr)
		}
	}
	if !strings.Contains(enrichedStr, "[REDACTED]") {
		t.Errorf("expected [REDACTED] markers in enriched payload: %s", enrichedStr)
	}
	if snap.InProgress[0].PRURL != "" || snap.Fleet[0].PRURL != "" {
		t.Errorf("unsafe javascript: PRURL leaked into snapshot")
	}

	// 2. /desk HTML must keep strict nonce CSP, zero unescaped XSS, zero inline style/on*, zero secrets in enriched blocks.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	tapGuardDeniesFraming(t, "GET /desk", htmlRec)
	body := htmlRec.Body.String()
	for _, forbidden := range []string{
		"<script>alert(",
		"<img src=x onerror=",
		"javascript:alert(",
		" style=",
		secretGH,
		"fake-bearer-token-value",
		"abcdef0123456789.fedcba9876543210",
		"fake-key-value-999",
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("GET /desk leaked forbidden substring %q", forbidden)
		}
	}
	for _, secID := range []string{"questions", "ready", "delegations", "in-progress", "fleet"} {
		sec := activityTestSection(t, s, secID)
		sec.walkAll(func(n *parsedHTMLNode) {
			for attr, val := range n.Attrs {
				if attr == "style" || strings.HasPrefix(attr, "on") {
					t.Errorf("forbidden inline attribute %q on <%s> inside #%s", attr, n.Tag, secID)
				}
				if attr == "href" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(val)), "javascript:") {
					t.Errorf("unsafe href %q inside #%s", val, secID)
				}
			}
		})
	}
}

func TestTapDeskSecurityAutonomyFailClosedGates(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	cfg := defaultConfig()
	cfg.Operator = "human"
	cfg.Autonomy.Level = 4
	cfg.Autonomy.Max = 7
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}

	globalLvl := 4
	if err := saveAutonomy(autonomyState{
		Level: &globalLvl,
		Leases: map[string]autonomyLease{
			"": {Level: 8, Until: now.Add(2 * time.Hour)},
		},
		Breakers: map[string]autonomyBreaker{
			"b-xss": {Reason: "hit <script>alert(1)</script> ghp_FakeSecretToken1234567890"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed a question.json card with critical: true on b-card-crit.
	cardDir := filepath.Join(stateDir, "cards", "b-card-crit")
	if err := os.MkdirAll(cardDir, 0o700); err != nil {
		t.Fatal(err)
	}
	critClass := 7
	critCardJSON, _ := json.Marshal(tapQuestionCard{
		Version:        1,
		Bead:           "b-card-crit",
		Question:       "Apply destructive migration?",
		Critical:       true,
		Class:          &critClass,
		Recommendation: &tapCardRecommendation{Option: 1, Rationale: "verified"},
		Options:        []tapCardOption{{Number: 1, Label: "Proceed"}, {Number: 2, Label: "Cancel"}},
	})
	if err := os.WriteFile(filepath.Join(cardDir, "question.json"), critCardJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed a pending layer2_dialog desk event for b-l2.
	if _, err := writeDeskEvent(DeskEvent{
		Kind:     DeskDecisionNeeded,
		At:       now.Add(-2 * time.Minute),
		Bead:     "b-l2",
		Reason:   deskReasonLayer2Dialog,
		Question: "Confirm Layer 2 host action",
	}); err != nil {
		t.Fatal(err)
	}

	xss := `<script>alert('auto')</script><img src=x onerror=alert(2)>`
	secretGH := "ghp_" + "FakeSecretToken1234567890"
	secretBearer := "Bearer " + "fake-autonomy-bearer-999"

	beads := map[string]*Bead{
		"b-ok": {
			ID: "b-ok", Status: StatusInProgress, Priority: 1, Title: "Normal task",
			Labels: []string{"autonomy:4"}, UpdatedAt: now,
		},
		"b-closed": {
			ID: "b-closed", Status: StatusClosed, Priority: 2, Title: "Closed task",
			UpdatedAt: now,
		},
		"b-run": {
			ID: "b-run", Status: StatusNeedsMe, Priority: 1, Title: "Needs login",
			Notes: "RUN: aws sso login\nCLASS: 7 — login", UpdatedAt: now,
		},
		"b-crit": {
			ID: "b-crit", Status: StatusNeedsMe, Priority: 1, Title: "Critical op",
			Notes:     "CRITICAL: Delete DB?\nRecommendation: 1 — verified\nOPTIONS:\n1. Delete\n2. Cancel\nCLASS: 7 — delete",
			UpdatedAt: now,
		},
		"b-card-crit": {
			ID: "b-card-crit", Status: StatusNeedsMe, Priority: 1, Title: "Card critical",
			Notes:     "QUESTION: Proceed? Recommendation: 1 — ok\nOPTIONS:\n1. Proceed\n2. Cancel\nCLASS: 7 — risky",
			UpdatedAt: now,
		},
		"b-l2": {
			ID: "b-l2", Status: StatusNeedsMe, Priority: 1, Title: "L2 blocked",
			Notes:     "QUESTION: Continue? Recommendation: 1 — ok\nOPTIONS:\n1. Go\n2. Stop\nCLASS: 6 — staging",
			UpdatedAt: now,
		},
		"b-free": {
			ID: "b-free", Status: StatusNeedsMe, Priority: 2, Title: "Free text question",
			Notes: "Which API shape do you prefer?", UpdatedAt: now,
		},
		"b-norec": {
			ID: "b-norec", Status: StatusNeedsMe, Priority: 2, Title: "No recommendation",
			Notes: "QUESTION: Pick one?\nOPTIONS:\n1. A\n2. B\nCLASS: 6 — staging", UpdatedAt: now,
		},
		"b-noclass": {
			ID: "b-noclass", Status: StatusNeedsMe, Priority: 2, Title: "No class",
			Notes: "QUESTION: Pick one? Recommendation: 1 — A\nOPTIONS:\n1. A\n2. B", UpdatedAt: now,
		},
		"b-c8": {
			ID: "b-c8", Status: StatusNeedsMe, Priority: 1, Title: "Above standing max",
			Notes:     "QUESTION: Replace stateful DB? Recommendation: 1 — ok\nOPTIONS:\n1. Replace\n2. Cancel\nCLASS: 8 — stateful replace",
			UpdatedAt: now,
		},
		"b-working": {
			ID: "b-working", Status: StatusNeedsMe, Priority: 1, Title: "Already working",
			Notes:     "QUESTION: Apply? Recommendation: 1 — ok\nOPTIONS:\n1. Apply\n2. Hold\nCLASS: 6 — staging",
			UpdatedAt: now,
		},
		"b-prompt": {
			ID: "b-prompt", Status: StatusNeedsMe, Priority: 1, Title: "Blocked at live prompt",
			Notes:     "QUESTION: Apply? Recommendation: 1 — ok\nOPTIONS:\n1. Apply\n2. Hold\nCLASS: 6 — staging",
			UpdatedAt: now,
		},
		"b-xss": {
			ID: "b-xss", Status: StatusNeedsMe, Priority: 1, Title: "XSS " + xss,
			Labels:    []string{"repo:svc-" + xss + "-" + secretGH},
			Notes:     "QUESTION: Check " + secretBearer + " " + xss + "? Recommendation: 1 — ok\nOPTIONS:\n1. Yes\n2. No\nCLASS: 7 — prod",
			UpdatedAt: now,
		},
	}

	var mutations, coordNotifies, workerPrompts atomic.Int32
	listBeads := func() ([]Bead, error) {
		out := make([]Bead, 0, len(beads))
		for _, b := range beads {
			out = append(out, *b)
		}
		return out, nil
	}

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:          listBeads,
		nonClosed:       listBeads,
		agents:          func() ([]Agent, error) { return nil, nil },
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}
	s.autonomy = &tapAutonomyEnv{
		env: autonomyEnv{
			cfg: &cfg,
			show: func(id string) (Bead, error) {
				b, ok := beads[id]
				if !ok {
					return Bead{}, errors.New("not found")
				}
				return *b, nil
			},
			setLabel: func(id, label string, add bool) error {
				mutations.Add(1)
				b := beads[id]
				if add {
					if !slices.Contains(b.Labels, label) {
						b.Labels = append(b.Labels, label)
					}
				} else {
					b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return l == label })
				}
				return nil
			},
			note: func(id, text string) error {
				mutations.Add(1)
				return nil
			},
			agent: func(_, name string) (*Agent, error) {
				switch name {
				case "b-working":
					return &Agent{Name: name, Status: "working", PaneID: "p-w"}, nil
				case "b-prompt":
					return &Agent{Name: name, Status: "blocked", PaneID: "p-b"}, nil
				default:
					return &Agent{Name: name, Status: "idle", PaneID: "p-i"}, nil
				}
			},
			prompt: func(_ string, _ Agent, _ string) error {
				workerPrompts.Add(1)
				return nil
			},
			now: func() time.Time { return now },
		},
		notifyCoordinator: func(Config, Bead, int, int, int, string, time.Time) (bool, string, error) {
			coordNotifies.Add(1)
			return true, "notified", nil
		},
	}

	validHeaders := func() http.Header {
		return tapGuardHeaders(
			"Origin", tapGuardName,
			"Content-Type", "application/json",
			tapDeskCSRFHeader, tapDeskCSRFValue,
			"Sec-Fetch-Site", "same-origin",
			"Sec-Fetch-Dest", "empty",
		)
	}

	// 1. CSRF header & Content-Type enforced BEFORE reading request body.
	for _, tc := range []struct {
		name     string
		h        http.Header
		wantCode int
	}{
		{"missing CSRF", tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json"), http.StatusForbidden},
		{"wrong CSRF", tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json", tapDeskCSRFHeader, "0"), http.StatusForbidden},
		{"duplicate CSRF", tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json", tapDeskCSRFHeader, "1", tapDeskCSRFHeader, "1"), http.StatusForbidden},
		{"missing Content-Type", tapGuardHeaders("Origin", tapGuardName, tapDeskCSRFHeader, tapDeskCSRFValue), http.StatusUnsupportedMediaType},
		{"text/plain Content-Type", tapGuardHeaders("Origin", tapGuardName, tapDeskCSRFHeader, tapDeskCSRFValue, "Content-Type", "text/plain"), http.StatusUnsupportedMediaType},
		{"form Content-Type", tapGuardHeaders("Origin", tapGuardName, tapDeskCSRFHeader, tapDeskCSRFValue, "Content-Type", "application/x-www-form-urlencoded"), http.StatusUnsupportedMediaType},
	} {
		for _, ep := range []string{"/desk/autonomy", "/desk/autonomy/assertion/options"} {
			body := &failOnReadBody{}
			rec := doDeskReq(s, http.MethodPost, tapGuardName+ep, body, tc.h, tapPhoneAddr)
			if rec.Code != tc.wantCode {
				t.Errorf("POST %s (%s) = %d %q, want %d", ep, tc.name, rec.Code, rec.Body.String(), tc.wantCode)
			}
			assertDeskSecurityHeaders(t, "POST "+ep, rec.Header())
			if body.readCalled.Load() {
				t.Errorf("POST %s (%s) read body before header refusal", ep, tc.name)
			}
		}
	}

	// 2. Malformed / unknown-field / trailing / oversized JSON bodies -> 400, zero mutation.
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"empty body", ""},
		{"malformed JSON", "{not-json"},
		{"unknown field", `{"bead":"b-ok","action":"set","level":5,"global":true}`},
		{"trailing JSON", `{"bead":"b-ok","action":"set","level":5}{"extra":1}`},
		{"oversized body", `{"bead":"` + strings.Repeat("a", autonomyPostMaxBytes+128) + `","action":"set","level":5}`},
	} {
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/autonomy", strings.NewReader(tc.raw), validHeaders(), tapPhoneAddr)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /desk/autonomy (%s) = %d %q, want 400", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 3. Invalid task IDs, actions, levels, and lease durations -> fail closed, zero mutation.
	for _, tc := range []struct {
		name     string
		payload  map[string]any
		wantCode int
	}{
		{"empty bead", map[string]any{"bead": "", "action": "set", "level": 5}, http.StatusBadRequest},
		{"path traversal bead", map[string]any{"bead": "../etc", "action": "set", "level": 5}, http.StatusBadRequest},
		{"global bead", map[string]any{"bead": "global", "action": "set", "level": 5}, http.StatusBadRequest},
		{"dash bead", map[string]any{"bead": "-", "action": "set", "level": 5}, http.StatusBadRequest},
		{"wildcard bead", map[string]any{"bead": "*", "action": "set", "level": 5}, http.StatusBadRequest},
		{"whitespace bead", map[string]any{"bead": " b-ok ", "action": "set", "level": 5}, http.StatusBadRequest},
		{"layer2Target bead", map[string]any{"bead": layer2Target, "action": "set", "level": 5}, http.StatusForbidden},
		{"nonexistent bead", map[string]any{"bead": "does-not-exist", "action": "set", "level": 5}, http.StatusNotFound},
		{"closed bead", map[string]any{"bead": "b-closed", "action": "set", "level": 5}, http.StatusConflict},
		{"bad action", map[string]any{"bead": "b-ok", "action": "delete", "level": 5}, http.StatusBadRequest},
		{"level -1", map[string]any{"bead": "b-ok", "action": "set", "level": -1}, http.StatusBadRequest},
		{"level 10", map[string]any{"bead": "b-ok", "action": "set", "level": 10}, http.StatusBadRequest},
		{"missing level on set", map[string]any{"bead": "b-ok", "action": "set"}, http.StatusBadRequest},
		{"level on reset", map[string]any{"bead": "b-ok", "action": "reset", "level": 4}, http.StatusBadRequest},
		{"lease on reset", map[string]any{"bead": "b-ok", "action": "reset", "lease_duration": "1h"}, http.StatusBadRequest},
		{"resume on reset", map[string]any{"bead": "b-ok", "action": "reset", "resume_coordinator": true}, http.StatusConflict},
		{"L8 missing lease", map[string]any{"bead": "b-ok", "action": "set", "level": 8}, http.StatusBadRequest},
		{"L9 missing lease", map[string]any{"bead": "b-ok", "action": "set", "level": 9}, http.StatusBadRequest},
		{"L8 non-allowlist 2h", map[string]any{"bead": "b-ok", "action": "set", "level": 8, "lease_duration": "2h"}, http.StatusBadRequest},
		{"L8 non-allowlist 24h", map[string]any{"bead": "b-ok", "action": "set", "level": 8, "lease_duration": "24h"}, http.StatusBadRequest},
		{"L8 negative lease", map[string]any{"bead": "b-ok", "action": "set", "level": 8, "lease_duration": "-1h"}, http.StatusBadRequest},
		{"L5 with lease", map[string]any{"bead": "b-ok", "action": "set", "level": 5, "lease_duration": "1h"}, http.StatusBadRequest},
	} {
		raw, _ := json.Marshal(tc.payload)
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/autonomy", bytes.NewReader(raw), validHeaders(), tapPhoneAddr)
		if rec.Code != tc.wantCode {
			t.Errorf("POST /desk/autonomy (%s) = %d %q, want %d", tc.name, rec.Code, rec.Body.String(), tc.wantCode)
		}
	}
	if mutations.Load() != 0 || coordNotifies.Load() != 0 || workerPrompts.Load() != 0 {
		t.Fatalf("invalid requests caused side effects: mut=%d coord=%d prompt=%d", mutations.Load(), coordNotifies.Load(), workerPrompts.Load())
	}

	// 4. Strict non-bypass: resume_coordinator=true MUST fail closed on RUN:, CRITICAL, question.json critical,
	//    layer2_dialog, unstructured, no-rec, no-class, C8 above_max_class, working, and live-prompt blocked.
	for _, tc := range []struct {
		bead     string
		level    int
		lease    string
		wantCode int
	}{
		{"b-run", 7, "", http.StatusConflict},
		{"b-crit", 8, "4h", http.StatusConflict},
		{"b-card-crit", 7, "", http.StatusConflict},
		{"b-l2", 7, "", http.StatusConflict},
		{layer2Target, 7, "", http.StatusForbidden},
		{"b-free", 7, "", http.StatusConflict},
		{"b-norec", 7, "", http.StatusConflict},
		{"b-noclass", 7, "", http.StatusConflict},
		{"b-c8", 8, "4h", http.StatusConflict},
		{"b-working", 7, "", http.StatusConflict},
		{"b-prompt", 7, "", http.StatusConflict},
	} {
		payload := map[string]any{
			"bead":               tc.bead,
			"action":             "set",
			"level":              tc.level,
			"resume_coordinator": true,
		}
		if tc.lease != "" {
			payload["lease_duration"] = tc.lease
		}
		raw, _ := json.Marshal(payload)
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/autonomy", bytes.NewReader(raw), validHeaders(), tapPhoneAddr)
		if rec.Code != tc.wantCode {
			t.Errorf("resume_coordinator=true on %s = %d %q, want %d", tc.bead, rec.Code, rec.Body.String(), tc.wantCode)
		}
	}
	if mutations.Load() != 0 || coordNotifies.Load() != 0 || workerPrompts.Load() != 0 {
		t.Fatalf("disallowed resume_coordinator requests caused side effects: mut=%d coord=%d prompt=%d", mutations.Load(), coordNotifies.Load(), workerPrompts.Load())
	}

	// 5. Setting level with resume_coordinator=false on RUN:, CRITICAL:, unstructured updates ONLY the task's level,
	//    holds worker notice, never wakes coordinator, and leaves global level & lease completely untouched.
	for _, id := range []string{"b-run", "b-crit", "b-free"} {
		raw, _ := json.Marshal(map[string]any{"bead": id, "action": "set", "level": 6, "resume_coordinator": false})
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/autonomy", bytes.NewReader(raw), validHeaders(), tapPhoneAddr)
		if rec.Code != http.StatusOK {
			t.Fatalf("resume_coordinator=false on %s = %d %q, want 200", id, rec.Code, rec.Body.String())
		}
	}
	if coordNotifies.Load() != 0 || workerPrompts.Load() != 0 {
		t.Fatalf("resume_coordinator=false must not notify coordinator (%d) or prompt worker (%d)", coordNotifies.Load(), workerPrompts.Load())
	}
	stGlobal, err := loadAutonomy()
	if err != nil {
		t.Fatal(err)
	}
	if stGlobal.Level == nil || *stGlobal.Level != 4 || stGlobal.Leases[""].Level != 8 {
		t.Fatalf("global autonomy state was mutated: %+v", stGlobal)
	}

	// 6. XSS escaping & secret redaction in /desk.json autonomy fields and /desk HTML attributes.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d", jsonRec.Code)
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	var xssAuto *inboxTaskAutonomy
	for _, q := range snap.Questions {
		if q.Bead == "b-xss" {
			xssAuto = q.Autonomy
		}
	}
	if xssAuto == nil {
		t.Fatal("b-xss autonomy missing from /desk.json")
	}
	autoPayloadBytes, err := json.Marshal(struct {
		Catalog *inboxAutonomyCatalog `json:"catalog"`
		Task    *inboxTaskAutonomy    `json:"task"`
	}{Catalog: snap.Autonomy, Task: xssAuto})
	if err != nil {
		t.Fatal(err)
	}
	autoPayloadStr := string(autoPayloadBytes)
	for _, secret := range []string{secretGH, "fake-autonomy-bearer-999"} {
		if strings.Contains(autoPayloadStr, secret) {
			t.Errorf("/desk.json autonomy payload leaked secret %q: %s", secret, autoPayloadStr)
		}
	}
	if !strings.Contains(autoPayloadStr, "[REDACTED]") {
		t.Errorf("expected [REDACTED] in autonomy payload: %s", autoPayloadStr)
	}

	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	body := htmlRec.Body.String()
	for _, forbidden := range []string{"<script>alert(", "<img src=x onerror=", " style="} {
		if strings.Contains(body, forbidden) {
			t.Errorf("GET /desk leaked forbidden substring %q", forbidden)
		}
	}
	for _, secID := range []string{"questions", "in-progress", "fleet"} {
		sec := activityTestSection(t, s, secID)
		sec.walkAll(func(n *parsedHTMLNode) {
			for attr, val := range n.Attrs {
				if attr == "style" || strings.HasPrefix(attr, "on") {
					t.Errorf("forbidden inline attribute %q on <%s> inside #%s", attr, n.Tag, secID)
				}
				if attr == "data-autonomy-ctx" {
					for _, secret := range []string{secretGH, "fake-autonomy-bearer-999"} {
						if strings.Contains(val, secret) {
							t.Errorf("data-autonomy-ctx inside #%s leaked secret %q", secID, secret)
						}
					}
				}
			}
		})
	}
}

func TestTapDeskSecurityAutonomyLayer2ReadErrorFailsClosed(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	// Corrupt deskEventsDir() by placing a regular file where the directory belongs so
	// readDeskEvents() returns ENOTDIR (non-nil error).
	evDir := deskEventsDir()
	if err := os.MkdirAll(filepath.Dir(evDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(evDir, []byte("not-a-directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readDeskEvents(); err == nil {
		t.Fatal("expected readDeskEvents() to fail when deskEventsDir is a regular file")
	}

	cfg := defaultConfig()
	cfg.Operator = "human"
	cfg.Autonomy.Level = 4
	cfg.Autonomy.Max = 7
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}

	b := Bead{
		ID:       "b-eligible",
		Status:   StatusNeedsMe,
		Priority: 1,
		Title:    "Eligible above_level wait",
		Labels:   []string{"autonomy:5"},
		Notes: strings.Join([]string{
			"QUESTION: Apply prod additive change? Recommendation: 1 — clean",
			"OPTIONS:",
			"1. Apply",
			"2. Hold",
			"CLASS: 7 — prod additive",
		}, "\n"),
		UpdatedAt: now,
	}
	var mutations, coordNotifies, workerPrompts atomic.Int32
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:          func() ([]Bead, error) { return []Bead{b}, nil },
		nonClosed:       func() ([]Bead, error) { return []Bead{b}, nil },
		agents:          func() ([]Agent, error) { return nil, nil },
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}
	s.autonomy = &tapAutonomyEnv{
		env: autonomyEnv{
			cfg: &cfg,
			show: func(id string) (Bead, error) {
				if id != b.ID {
					return Bead{}, errors.New("not found")
				}
				return b, nil
			},
			setLabel: func(_, label string, add bool) error {
				mutations.Add(1)
				if add {
					if !slices.Contains(b.Labels, label) {
						b.Labels = append(b.Labels, label)
					}
				} else {
					b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return l == label })
				}
				return nil
			},
			note: func(_, _ string) error {
				mutations.Add(1)
				return nil
			},
			agent: func(_, _ string) (*Agent, error) {
				return &Agent{Name: b.ID, Status: "idle", PaneID: "p-1"}, nil
			},
			prompt: func(_ string, _ Agent, _ string) error {
				workerPrompts.Add(1)
				return nil
			},
			now: func() time.Time { return now },
		},
		notifyCoordinator: func(Config, Bead, int, int, int, string, time.Time) (bool, string, error) {
			coordNotifies.Add(1)
			return true, "notified", nil
		},
	}

	// 1. /desk.json must fail closed by omitting CanResumeWait when desk events cannot be read.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d %s", jsonRec.Code, jsonRec.Body.String())
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Questions) != 1 || snap.Questions[0].Autonomy == nil || snap.Questions[0].Autonomy.CanResumeWait {
		t.Fatalf("expected CanResumeWait=false when desk events unreadable, got %+v", snap.Questions)
	}

	// 2. POST /desk/autonomy with resume_coordinator=true MUST fail closed (503) with ZERO side effects.
	h := tapGuardHeaders(
		"Origin", tapGuardName,
		"Content-Type", "application/json",
		tapDeskCSRFHeader, tapDeskCSRFValue,
		"Sec-Fetch-Site", "same-origin",
		"Sec-Fetch-Dest", "empty",
	)
	resumeRaw, _ := json.Marshal(map[string]any{
		"bead":               b.ID,
		"action":             "set",
		"level":              7,
		"resume_coordinator": true,
	})
	rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/autonomy", bytes.NewReader(resumeRaw), h, tapPhoneAddr)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("resume_coordinator=true with unreadable desk events = %d %s, want 503", rec.Code, rec.Body.String())
	}
	if mutations.Load() != 0 || coordNotifies.Load() != 0 || workerPrompts.Load() != 0 {
		t.Fatalf("fail-closed 503 caused side effects: mut=%d coord=%d prompt=%d", mutations.Load(), coordNotifies.Load(), workerPrompts.Load())
	}

	// 3. POST /desk/autonomy with resume_coordinator=false still updates the task level safely,
	//    holding the worker notice and returning CanResumeWait=false.
	noResumeRaw, _ := json.Marshal(map[string]any{
		"bead":               b.ID,
		"action":             "set",
		"level":              7,
		"resume_coordinator": false,
	})
	rec2 := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/autonomy", bytes.NewReader(noResumeRaw), h, tapPhoneAddr)
	if rec2.Code != http.StatusOK {
		t.Fatalf("resume_coordinator=false with unreadable desk events = %d %s, want 200", rec2.Code, rec2.Body.String())
	}
	var resp2 deskAutonomyResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if !resp2.OK || resp2.EffectiveLevel != 7 || resp2.Autonomy == nil || resp2.Autonomy.CanResumeWait || coordNotifies.Load() != 0 || workerPrompts.Load() != 0 {
		t.Fatalf("unexpected resume_coordinator=false response: %+v coord=%d prompt=%d", resp2, coordNotifies.Load(), workerPrompts.Load())
	}
}

func TestTapDeskSecurityCloseFailClosedAndXSSRedaction(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	cfg := defaultConfig()
	cfg.Operator = "human"
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	cfg.Hosts = map[string]HostConfig{
		"worker-box": {TailnetNode: "worker-box"},
	}

	xss := `<script>alert('close-xss')</script><img src=x onerror=alert(9)>`
	secretGH := "ghp_" + "SecretCloseToken1234567890"
	secretBearer := "Bearer " + "secret-close-bearer-999"
	secretTapPath := "/tap/AbCdEfGh1234.ZyXwVuTs9876"

	beads := map[string]*Bead{
		"open-1": {
			ID: "open-1", Status: StatusOpen, Priority: 2, Title: "Open task " + xss,
			CreatedAt: now.Add(-12 * 24 * time.Hour),
			UpdatedAt: now.Add(-10 * 24 * time.Hour),
		},
		"closed-1": {
			ID: "closed-1", Status: StatusClosed, Priority: 2, Title: "Already closed",
			UpdatedAt: now,
		},
		"active-xss": {
			ID: "active-xss", Status: StatusInProgress, Priority: 1, Title: "Worker XSS " + xss,
			UpdatedAt: now,
		},
	}

	var closeCalls, noteCalls, archiveCalls atomic.Int32
	listBeads := func() ([]Bead, error) {
		out := make([]Bead, 0, len(beads))
		for _, b := range beads {
			out = append(out, *b)
		}
		return out, nil
	}

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:    listBeads,
		nonClosed: listBeads,
		agents: func() ([]Agent, error) {
			return []Agent{{Name: "active-xss", Kind: "pi", Status: "idle", PaneID: "p-1"}}, nil
		},
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
		workerRuntime: func(th Thread, _ Snapshot, _ time.Time) inboxWorkerRuntime {
			if th.Bead.ID != "active-xss" {
				return inboxWorkerRuntime{}
			}
			return inboxWorkerRuntime{
				Provider: "prov-" + xss,
				Model:    "model-" + secretGH + " " + xss,
				QuotaWait: &inboxWorkerQuotaWait{
					Kind:   "rate_limit",
					Label:  "rate limit " + xss,
					Reason: "429 " + secretBearer + " " + secretTapPath + " " + xss,
				},
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.now = func() time.Time { return now }
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	s.whois = func(ip string) (tapIdentity, error) {
		if ip == "100.64.0.99" {
			return tapIdentity{Device: "worker-box", User: "operator@example.com"}, nil
		}
		if ip == "100.64.0.88" {
			return tapIdentity{Device: "rogue-device", User: "stranger@example.com"}, nil
		}
		return tapIdentity{Device: "iphone181", User: "operator@example.com"}, nil
	}
	s.deskClose = &tapCloseEnv{
		env: closeEnv{
			show: func(id string) (Bead, error) {
				b, ok := beads[id]
				if !ok {
					return Bead{}, errors.New("not found")
				}
				return *b, nil
			},
			closeWithBy: func(id, reason, by string, _ bool) error {
				closeCalls.Add(1)
				return nil
			},
			note: func(id, text string) error {
				noteCalls.Add(1)
				return nil
			},
			setLabel: func(id, label string, add bool) error { return nil },
			now:      func() time.Time { return now },
		},
		readInbox: func() ([]InboxItem, error) { return nil, nil },
		archiveInbox: func(files []string) (int, error) {
			archiveCalls.Add(1)
			return len(files), nil
		},
	}

	validHeaders := func() http.Header {
		return tapGuardHeaders(
			"Origin", tapGuardName,
			"Content-Type", "application/json",
			tapDeskCSRFHeader, tapDeskCSRFValue,
			"Sec-Fetch-Site", "same-origin",
			"Sec-Fetch-Dest", "empty",
		)
	}

	// 1. CSRF header & Content-Type enforced BEFORE reading body on both endpoints.
	for _, tc := range []struct {
		name     string
		h        http.Header
		wantCode int
	}{
		{"missing CSRF", tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json"), http.StatusForbidden},
		{"wrong CSRF", tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json", tapDeskCSRFHeader, "0"), http.StatusForbidden},
		{"duplicate CSRF", tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json", tapDeskCSRFHeader, "1", tapDeskCSRFHeader, "1"), http.StatusForbidden},
		{"missing Content-Type", tapGuardHeaders("Origin", tapGuardName, tapDeskCSRFHeader, tapDeskCSRFValue), http.StatusUnsupportedMediaType},
		{"text/plain Content-Type", tapGuardHeaders("Origin", tapGuardName, tapDeskCSRFHeader, tapDeskCSRFValue, "Content-Type", "text/plain"), http.StatusUnsupportedMediaType},
		{"form Content-Type", tapGuardHeaders("Origin", tapGuardName, tapDeskCSRFHeader, tapDeskCSRFValue, "Content-Type", "application/x-www-form-urlencoded"), http.StatusUnsupportedMediaType},
	} {
		for _, ep := range []string{"/desk/close", "/desk/close/assertion/options"} {
			rec := doDeskReq(s, http.MethodPost, tapGuardName+ep, strings.NewReader(`{"bead":"open-1","reason":"done"}`), tc.h, tapPhoneAddr)
			if rec.Code != tc.wantCode {
				t.Errorf("%s %s = %d %s, want %d", tc.name, ep, rec.Code, rec.Body.String(), tc.wantCode)
			}
		}
	}

	// 2. Same-origin POST guards fail closed.
	for _, tc := range []struct {
		name string
		h    http.Header
	}{
		{"cross-site Sec-Fetch-Site", tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json", tapDeskCSRFHeader, tapDeskCSRFValue, "Sec-Fetch-Site", "cross-site")},
		{"evil Origin", tapGuardHeaders("Origin", "https://evil.example", "Content-Type", "application/json", tapDeskCSRFHeader, tapDeskCSRFValue, "Sec-Fetch-Site", "same-origin")},
		{"missing Origin and Referer", tapGuardHeaders("Content-Type", "application/json", tapDeskCSRFHeader, tapDeskCSRFValue)},
	} {
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close", strings.NewReader(`{"bead":"open-1","reason":"done"}`), tc.h, tapPhoneAddr)
		if rec.Code != http.StatusForbidden {
			t.Errorf("same-origin %s = %d %s, want 403", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 3. Non-POST methods refused 405 with Allow: POST.
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete} {
		for _, ep := range []string{"/desk/close", "/desk/close/assertion/options"} {
			rec := doDeskReq(s, method, tapGuardName+ep, nil, validHeaders(), tapPhoneAddr)
			if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
				t.Errorf("%s %s = %d Allow=%q, want 405 POST", method, ep, rec.Code, rec.Header().Get("Allow"))
			}
		}
	}

	// 4. Unauthenticated / non-allowlisted / worker-host peers refused 403.
	for _, addr := range []string{"100.64.0.99:55555", "100.64.0.88:55555", "192.0.2.10:55555"} {
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close", strings.NewReader(`{"bead":"open-1","reason":"done"}`), validHeaders(), addr)
		if rec.Code != http.StatusForbidden {
			t.Errorf("peer %s POST /desk/close = %d %s, want 403", addr, rec.Code, rec.Body.String())
		}
	}

	// 5. Invalid task IDs, Layer 2 target, empty/oversized/control-char reasons, unknown JSON fields, trailing JSON.
	for _, tc := range []struct {
		name     string
		body     string
		wantCode int
	}{
		{"empty bead", `{"bead":"","reason":"done"}`, http.StatusBadRequest},
		{"global bead", `{"bead":"global","reason":"done"}`, http.StatusBadRequest},
		{"wildcard bead", `{"bead":"*","reason":"done"}`, http.StatusBadRequest},
		{"traversal bead", `{"bead":"../etc/passwd","reason":"done"}`, http.StatusBadRequest},
		{"layer2 target", fmt.Sprintf(`{"bead":%q,"reason":"done"}`, layer2Target), http.StatusForbidden},
		{"empty reason", `{"bead":"open-1","reason":""}`, http.StatusBadRequest},
		{"whitespace reason", `{"bead":"open-1","reason":"   \t\n  "}`, http.StatusBadRequest},
		{"control char reason", `{"bead":"open-1","reason":"bad\u0000reason"}`, http.StatusBadRequest},
		{"oversized reason", fmt.Sprintf(`{"bead":"open-1","reason":%q}`, strings.Repeat("a", deskCloseMaxReasonRunes+1)), http.StatusBadRequest},
		{"unknown field", `{"bead":"open-1","reason":"done","force":true}`, http.StatusBadRequest},
		{"trailing JSON", `{"bead":"open-1","reason":"done"}{"extra":1}`, http.StatusBadRequest},
		{"already closed", `{"bead":"closed-1","reason":"done"}`, http.StatusConflict},
	} {
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close", strings.NewReader(tc.body), validHeaders(), tapPhoneAddr)
		if rec.Code != tc.wantCode {
			t.Errorf("payload %s = %d %s, want %d", tc.name, rec.Code, rec.Body.String(), tc.wantCode)
		}
	}

	// 6. Remote peer cannot call /desk/close/assertion/options (self-host only -> 403).
	optRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close/assertion/options", strings.NewReader(`{"bead":"open-1","reason":"done"}`), validHeaders(), tapPhoneAddr)
	if optRec.Code != http.StatusForbidden {
		t.Errorf("remote /desk/close/assertion/options = %d %s, want 403", optRec.Code, optRec.Body.String())
	}

	// 7. Under authoritative_v2, POST /desk/close fails closed before mutating state.
	s.fullCfg.Authority.Mode = "authoritative_v2"
	v2Rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/close", strings.NewReader(`{"bead":"open-1","reason":"done"}`), validHeaders(), tapPhoneAddr)
	if v2Rec.Code != http.StatusForbidden && v2Rec.Code != http.StatusServiceUnavailable {
		t.Errorf("authoritative_v2 POST /desk/close = %d %s, want 403 or 503", v2Rec.Code, v2Rec.Body.String())
	}
	s.fullCfg.Authority.Mode = ""

	if closeCalls.Load() != 0 || noteCalls.Load() != 0 || archiveCalls.Load() != 0 {
		t.Fatalf("fail-closed checks leaked mutations: close=%d note=%d archive=%d", closeCalls.Load(), noteCalls.Load(), archiveCalls.Load())
	}

	// 8. XSS escaping and secret redaction on worker model/provider and quota_wait in HTML + JSON.
	htmlRec := inboxRequest(s, http.MethodGet, "/desk", "", tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	htmlBody := htmlRec.Body.String()
	for _, forbidden := range []string{xss, secretGH, secretBearer, secretTapPath} {
		if strings.Contains(htmlBody, forbidden) {
			t.Errorf("GET /desk HTML leaked raw %q", forbidden)
		}
	}
	jsonRec := inboxRequest(s, http.MethodGet, "/desk.json", "", tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d", jsonRec.Code)
	}
	jsonBody := jsonRec.Body.String()
	for _, forbidden := range []string{secretGH, secretBearer, secretTapPath} {
		if strings.Contains(jsonBody, forbidden) {
			t.Errorf("GET /desk.json leaked raw secret %q", forbidden)
		}
	}
}

func TestTapDeskSecurityTaskDetailResolveAndNoteBoundaries(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_STORE", "")
	t.Setenv("QUARTERMASTER_PG_URL", "")
	t.Setenv("QUARTERMASTER_STORE_PG_URL", "")

	xss := `<script>alert('task-xss')</script><img src=x onerror=alert(1)>`
	secretBearer := "Bearer sk_live_task_detail_secret_9876543210"
	secretTap := "/tap/abcdef123456.fedcba654321"
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	cfg := Config{
		Operator: "operator",
		Tap:      TapConfig{Enabled: true, Devices: []string{"phone"}},
		Hosts: map[string]HostConfig{
			"worker-box": {TailnetNode: "worker-box"},
		},
	}

	taskRec := tapTaskRecord{
		Bead: Bead{
			ID:          "task-sec1",
			Title:       "Sec task " + xss,
			Status:      StatusNeedsMe,
			Priority:    1,
			Assignee:    "user-" + xss,
			Labels:      []string{"label-" + xss},
			CreatedAt:   now.Add(-2 * time.Hour),
			UpdatedAt:   now.Add(-10 * time.Minute),
			Description: "Body with " + xss + " and " + secretBearer + " and " + secretTap,
			CloseReason: "Closed " + xss + " " + secretBearer,
			Notes:       "Note " + xss + " " + secretBearer,
		},
		Design:             "Design " + xss + " " + secretTap,
		AcceptanceCriteria: "Criteria " + xss + " " + secretBearer,
	}

	var showCalls atomic.Int32
	var noteCalls atomic.Int32
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{
					"task-sec1": {
						Number: 9,
						Title:  "Evil PR " + xss,
						URL:    "javascript:alert('pr-xss')",
						State:  "OPEN",
					},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("newTapServerWithConfig: %v", err)
	}
	s.base = tapGuardName
	s.selfIdentity = func() (tapSelfIdentity, error) {
		return tapSelfIdentity{IPs: []net.IP{net.ParseIP("100.64.0.1")}, Device: "workstation"}, nil
	}
	s.whois = func(ip string) (tapIdentity, error) {
		switch ip {
		case "100.98.26.119":
			return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
		case "100.64.0.20":
			return tapIdentity{Device: "stranger", User: "other@example.test"}, nil
		case "100.64.0.30":
			return tapIdentity{Device: "worker-box", NodeName: "worker-box.ts.net", User: "operator@example.test"}, nil
		default:
			return tapIdentity{}, errors.New("unknown peer")
		}
	}
	s.tapPolicy = func() (TapConfig, error) { return cfg.Tap, nil }
	s.now = func() time.Time { return now }
	s.deskTasks = &tapTaskEnv{
		show: func(_ context.Context, id string) (tapTaskRecord, error) {
			showCalls.Add(1)
			if id == "task-sec1" {
				return taskRec, nil
			}
			return tapTaskRecord{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
		},
		listAll: func(_ context.Context) ([]Bead, error) {
			return []Bead{taskRec.Bead}, nil
		},
		addNote: func(_ context.Context, id, actor, body string) error {
			noteCalls.Add(1)
			return nil
		},
	}

	// 1. Unauthenticated / non-tailnet / disallowed / worker-host / self-host requests fail closed BEFORE touching store (zero existence oracle).
	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/desk/tasks", ""},
		{http.MethodGet, "/desk/tasks/", ""},
		{http.MethodGet, "/desk/tasks/task-sec1", ""},
		{http.MethodGet, "/desk/tasks/task-missing", ""},
		{http.MethodGet, "/desk/tasks/task-sec1.json", ""},
		{http.MethodGet, "/desk/tasks/task-missing.json", ""},
		{http.MethodPost, "/desk/tasks/resolve", `{"ids":["task-sec1"]}`},
		{http.MethodPost, "/desk/tasks/task-sec1/note", `{"text":"hi"}`},
		{http.MethodPost, "/desk/tasks/task-sec1/note/assertion/options", `{"text":"hi"}`},
	}
	for _, peer := range []string{"192.168.1.5:1234", "100.64.0.1:1234", "100.64.0.20:1234", "100.64.0.30:1234"} {
		for _, rt := range routes {
			var rdr io.Reader
			var hdr http.Header
			if rt.body != "" {
				rdr = strings.NewReader(rt.body)
				hdr = deskMutationHeaders()
			}
			rec := doDeskReq(s, rt.method, tapGuardName+rt.path, rdr, hdr, peer)
			if rec.Code != http.StatusForbidden {
				t.Errorf("peer %s %s %s = %d, want 403", peer, rt.method, rt.path, rec.Code)
			}
			if strings.HasSuffix(rt.path, ".json") || strings.Contains(rt.path, "/resolve") || strings.Contains(rt.path, "/note") {
				assertDeskSecurityHeaders(t, peer+" "+rt.path, rec.Header())
			} else {
				tapGuardDeniesFraming(t, peer+" "+rt.path, rec)
			}
		}
	}
	if showCalls.Load() != 0 || noteCalls.Load() != 0 {
		t.Fatalf("unauthorized requests hit task store: show=%d note=%d", showCalls.Load(), noteCalls.Load())
	}

	// 2. Live tap secret revocation cuts off all /desk/tasks/* endpoints immediately.
	if err := os.Remove(s.secretPath); err != nil {
		t.Fatalf("remove tap secret: %v", err)
	}
	for _, rt := range routes {
		var rdr io.Reader
		var hdr http.Header
		if rt.body != "" {
			rdr = strings.NewReader(rt.body)
			hdr = deskMutationHeaders()
		}
		rec := doDeskReq(s, rt.method, tapGuardName+rt.path, rdr, hdr, tapPhoneAddr)
		if rec.Code != http.StatusForbidden {
			t.Errorf("revoked secret %s %s = %d, want 403", rt.method, rt.path, rec.Code)
		}
	}
	if err := os.WriteFile(s.secretPath, s.secret, 0o600); err != nil {
		t.Fatalf("restore tap secret: %v", err)
	}

	// 3. XSS escaping, malicious javascript: PR URL rejection, secret redaction, and zero inline style/on* attributes.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/tasks/task-sec1", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk/tasks/task-sec1 = %d %s", htmlRec.Code, htmlRec.Body.String())
	}
	assertStrictHTMLNonceCSP(t, "GET /desk/tasks/task-sec1", htmlRec)
	body := htmlRec.Body.String()
	for _, forbidden := range []string{
		xss,
		`<script>alert('task-xss')</script>`,
		`javascript:alert('pr-xss')`,
		secretBearer,
		secretTap,
		`style="`,
		`onclick="`,
		`onerror="`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("GET /desk/tasks/task-sec1 HTML leaked forbidden %q", forbidden)
		}
	}

	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/tasks/task-sec1.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk/tasks/task-sec1.json = %d", jsonRec.Code)
	}
	assertDeskSecurityHeaders(t, "GET /desk/tasks/task-sec1.json", jsonRec.Header())
	jBody := jsonRec.Body.String()
	for _, forbidden := range []string{secretBearer, secretTap, `javascript:alert('pr-xss')`} {
		if strings.Contains(jBody, forbidden) {
			t.Errorf("GET /desk/tasks/task-sec1.json leaked forbidden %q", forbidden)
		}
	}

	// 4. Self-host WebAuthn without session cookie returns 401 unlock HTML for page and 401 JSON for JSON/resolve.
	waSrv, _ := newTestWebAuthnServer(t, TapConfig{
		Enabled:          true,
		TLS:              true,
		SelfHostWebAuthn: true,
		Devices:          []string{"phone"},
	}, promptEnv{cfg: cfg}, &tapInboxEnv{})
	va := newVirtualAuthenticator(t, coseAlgES256)
	_ = enrollPasskeyViaHTTP(t, waSrv, va, "Lock-Check")

	page401 := doWebAuthnReq(waSrv, http.MethodGet, testWebAuthnOrigin+"/desk/tasks/task-sec1", nil, nil, testWebAuthnSelfAddr)
	if page401.Code != http.StatusUnauthorized || !strings.Contains(page401.Body.String(), `id="qm-unlock-btn"`) {
		t.Fatalf("self-host locked GET /desk/tasks/task-sec1 = %d, want 401 unlock page", page401.Code)
	}
	json401 := doWebAuthnReq(waSrv, http.MethodGet, testWebAuthnOrigin+"/desk/tasks/task-sec1.json", nil, nil, testWebAuthnSelfAddr)
	if json401.Code != http.StatusUnauthorized || !strings.Contains(json401.Body.String(), `"auth_required":true`) {
		t.Fatalf("self-host locked GET /desk/tasks/task-sec1.json = %d %s", json401.Code, json401.Body.String())
	}
	res401 := doWebAuthnReq(waSrv, http.MethodPost, testWebAuthnOrigin+"/desk/tasks/resolve", strings.NewReader(`{"ids":["task-sec1"]}`), deskMutationHeaders(), testWebAuthnSelfAddr)
	if res401.Code != http.StatusUnauthorized || !strings.Contains(res401.Body.String(), `"auth_required":true`) {
		t.Fatalf("self-host locked POST /desk/tasks/resolve = %d %s", res401.Code, res401.Body.String())
	}
}
