package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// overrideRemoteAddrListener wraps a real TCP listener so end-to-end tests can
// exercise actual sockets, first-byte protocol peeking, TLS handshakes, and
// plaintext redirects with controlled Tailnet peer IP addresses.
type overrideRemoteAddrListener struct {
	net.Listener
	remoteAddr func() net.Addr
}

func (l *overrideRemoteAddrListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &overrideRemoteAddrConn{Conn: c, remote: l.remoteAddr()}, nil
}

type overrideRemoteAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c *overrideRemoteAddrConn) RemoteAddr() net.Addr { return c.remote }

type tapTLSRedirectTestHarness struct {
	srv      *tapServer
	mux      *tapTLSRedirectMux
	httpsSrv *http.Server
	addr     string
	domain   string
	port     int
	certPool *x509.CertPool
	peerIP   *atomic.Value // string IP for incoming test connections
	dialed   *atomic.Bool
}

func newTapTLSRedirectTestHarness(t *testing.T, tapCfg TapConfig, opts tapTLSRedirectOptions) *tapTLSRedirectTestHarness {
	t.Helper()
	tapCfg.Enabled = true
	tapCfg.TLS = true
	s, _ := newTestWebAuthnServer(t, tapCfg, promptEnv{}, nil)
	var dialed atomic.Bool
	s.deskDial = func() (*DeskDaemonClient, bool) {
		dialed.Store(true)
		return nil, false
	}

	rawTCP, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := rawTCP.Addr().(*net.TCPAddr).Port
	domain := tapTestDNSName
	s.tlsDomain = domain
	s.base = tapHTTPSBaseFor(domain, port)

	now := time.Now().UTC()
	cPEM, kPEM, leaf := generateTestCertPair(t, domain, 901, now.Add(-time.Hour), now.Add(48*time.Hour))
	certPair, _, err := parseAndValidateTapCert(cPEM, kPEM, domain, now)
	if err != nil {
		rawTCP.Close()
		t.Fatal(err)
	}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{*certPair},
	}

	var peerIP atomic.Value
	peerIP.Store("100.64.0.2")
	wrappedRaw := &overrideRemoteAddrListener{
		Listener: rawTCP,
		remoteAddr: func() net.Addr {
			ipStr := peerIP.Load().(string)
			return &net.TCPAddr{IP: net.ParseIP(ipStr), Port: 49152}
		},
	}

	mux := newTapTLSRedirectMux(wrappedRaw, s.tlsRedirectHandler(), nil, opts)
	tlsLn := tls.NewListener(mux.tlsListener(), tlsCfg)
	httpsSrv := &http.Server{
		Handler:           s.handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = httpsSrv.Serve(tlsLn) }()

	t.Cleanup(func() {
		_ = mux.Close()
		_ = httpsSrv.Close()
		select {
		case <-mux.doneCh():
		case <-time.After(3 * time.Second):
			t.Error("tapTLSRedirectMux did not shut down cleanly within 3s")
		}
	})

	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	return &tapTLSRedirectTestHarness{
		srv:      s,
		mux:      mux,
		httpsSrv: httpsSrv,
		addr:     rawTCP.Addr().String(),
		domain:   domain,
		port:     port,
		certPool: pool,
		peerIP:   &peerIP,
		dialed:   &dialed,
	}
}

func (h *tapTLSRedirectTestHarness) httpsClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				ServerName: h.domain,
				RootCAs:    h.certPool,
				MinVersion: tls.VersionTLS12,
			},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, h.addr)
			},
		},
	}
}

func sendRawHTTP(t *testing.T, addr, rawReq string) (*http.Response, string, string, bool) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write raw request: %v", err)
	}
	var rawWire strings.Builder
	br := bufio.NewReader(io.TeeReader(conn, &rawWire))
	method := "GET"
	if sp := strings.IndexByte(rawReq, ' '); sp > 0 {
		method = rawReq[:sp]
	}
	fakeReq := &http.Request{Method: method}
	resp, err := http.ReadResponse(br, fakeReq)
	if err != nil {
		t.Fatalf("read HTTP response for %q: %v", strings.Split(rawReq, "\r\n")[0], err)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	// Verify server closed connection after response (Connection: close).
	_, peekErr := br.Peek(1)
	closedByPeer := peekErr != nil
	return resp, string(bodyBytes), rawWire.String(), closedByPeer
}

func assertPlaintextConnectionClose(t *testing.T, what string, resp *http.Response, rawWire string, closed bool) {
	t.Helper()
	headerBlock, _, _ := strings.Cut(rawWire, "\r\n\r\n")
	hasConnClose := false
	for _, line := range strings.Split(headerBlock, "\r\n") {
		if strings.EqualFold(strings.TrimSpace(line), "Connection: close") {
			hasConnClose = true
			break
		}
	}
	if !resp.Close || !hasConnClose || !closed {
		t.Errorf("%s: expected wire Connection: close and closed socket; resp.Close=%v hasConnClose=%v closed=%v headers=%q", what, resp.Close, hasConnClose, closed, headerBlock)
	}
}

func TestTapTLSRedirectAllowlistedPeerAndHostileHeaders(t *testing.T) {
	h := newTapTLSRedirectTestHarness(t, TapConfig{
		Devices: []string{"iphone181"},
	}, tapTLSRedirectOptions{})
	wantBase := fmt.Sprintf("https://%s:%d", h.domain, h.port)

	cases := []struct {
		name     string
		method   string
		reqURI   string
		hostHdr  string
		extraHdr string
		wantLoc  string
	}{
		{
			name:    "GET root with canonical host",
			method:  "GET",
			reqURI:  "/",
			hostHdr: fmt.Sprintf("%s:%d", h.domain, h.port),
			wantLoc: wantBase + "/",
		},
		{
			name:    "GET /desk with hostile Host and forwarded headers",
			method:  "GET",
			reqURI:  "/desk",
			hostHdr: "evil.example:9999",
			extraHdr: "X-Forwarded-Host: evil.example\r\n" +
				"X-Forwarded-Proto: http\r\n" +
				"X-Forwarded-Prefix: //evil.example\r\n" +
				"Forwarded: host=evil.example;proto=https\r\n" +
				"Cookie: __Host-qm_desk_session=should-be-ignored\r\n",
			wantLoc: wantBase + "/desk",
		},
		{
			name:     "HEAD /desk with hostile headers returns empty body",
			method:   "HEAD",
			reqURI:   "/desk",
			hostHdr:  "evil.example",
			extraHdr: "X-Forwarded-Host: evil.example\r\n",
			wantLoc:  wantBase + "/desk",
		},
		{
			name:    "GET /desk with safe query string preserves path and query on canonical base",
			method:  "GET",
			reqURI:  "/desk?tab=inbox&filter=active",
			hostHdr: "evil.example",
			wantLoc: wantBase + "/desk?tab=inbox&filter=active",
		},
		{
			name:    "GET proxy-form absolute URI ignores untrusted host",
			method:  "GET",
			reqURI:  "http://evil.example/desk",
			hostHdr: "evil.example",
			wantLoc: wantBase + "/desk",
		},
		{
			name:    "GET tap link path redirects to canonical HTTPS",
			method:  "GET",
			reqURI:  "/tap/abcDEF_123-456.sig_789",
			hostHdr: "100.64.1.2:8642",
			wantLoc: wantBase + "/tap/abcDEF_123-456.sig_789",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: %s\r\nConnection: keep-alive\r\n%s\r\n", tc.method, tc.reqURI, tc.hostHdr, tc.extraHdr)
			resp, body, rawWire, closed := sendRawHTTP(t, h.addr, raw)
			if resp.StatusCode != http.StatusTemporaryRedirect {
				t.Fatalf("status = %d body=%q, want 307", resp.StatusCode, body)
			}
			if got := resp.Header.Get("Location"); got != tc.wantLoc {
				t.Fatalf("Location = %q, want %q", got, tc.wantLoc)
			}
			assertPlaintextConnectionClose(t, tc.name, resp, rawWire, closed)
			if hsts := resp.Header.Get("Strict-Transport-Security"); hsts != "" {
				t.Fatalf("plaintext redirect must not emit HSTS, got %q", hsts)
			}
			if sc := resp.Header.Get("Set-Cookie"); sc != "" {
				t.Fatalf("plaintext redirect must not set cookies, got %q", sc)
			}
			if resp.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", resp.Header.Get("Cache-Control"))
			}
			if resp.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
				t.Fatalf("missing framing denial headers: csp=%q xfo=%q", resp.Header.Get("Content-Security-Policy"), resp.Header.Get("X-Frame-Options"))
			}
			if tc.method == "HEAD" && len(body) != 0 {
				t.Fatalf("HEAD response wrote non-empty body: %q", body)
			}
		})
	}

	if h.dialed.Load() {
		t.Fatal("plaintext redirect handler dialed desk daemon")
	}
}

func TestTapTLSRedirectSelfHostWebAuthnGate(t *testing.T) {
	t.Run("self_host_webauthn=false refuses self-host even if mistakenly in devices", func(t *testing.T) {
		h := newTapTLSRedirectTestHarness(t, TapConfig{
			Devices:          []string{"iphone181", "workstation"},
			SelfHostWebAuthn: false,
		}, tapTLSRedirectOptions{})
		h.peerIP.Store(testWebAuthnSelfIP)

		raw := fmt.Sprintf("GET /desk HTTP/1.1\r\nHost: %s:%d\r\n\r\n", h.domain, h.port)
		resp, body, rawWire, closed := sendRawHTTP(t, h.addr, raw)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d body=%q, want 403", resp.StatusCode, body)
		}
		if loc := resp.Header.Get("Location"); loc != "" {
			t.Fatalf("refused self-host leaked Location=%q", loc)
		}
		assertPlaintextConnectionClose(t, "self_host_webauthn=false", resp, rawWire, closed)
	})

	t.Run("self_host_webauthn=true gates redirect on enrolled active passkey and revokes live", func(t *testing.T) {
		// Devices intentionally empty to match valid self-host-only WebAuthn config.
		h := newTapTLSRedirectTestHarness(t, TapConfig{
			SelfHostWebAuthn: true,
		}, tapTLSRedirectOptions{})
		h.peerIP.Store(testWebAuthnSelfIP)
		wantLoc := fmt.Sprintf("https://%s:%d/desk", h.domain, h.port)

		// 1. Zero enrolled passkeys -> 403 without Location.
		raw := fmt.Sprintf("GET /desk HTTP/1.1\r\nHost: %s:%d\r\n\r\n", h.domain, h.port)
		resp, body, rawWire, closed := sendRawHTTP(t, h.addr, raw)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("0 passkeys status = %d body=%q, want 403", resp.StatusCode, body)
		}
		if loc := resp.Header.Get("Location"); loc != "" {
			t.Fatalf("0 passkeys leaked Location=%q", loc)
		}
		assertPlaintextConnectionClose(t, "self-host 0 passkeys", resp, rawWire, closed)

		// 2. Enroll an active passkey -> self-host plaintext GET /desk redirects to canonical HTTPS /desk.
		va := newVirtualAuthenticator(t, coseAlgES256)
		origBase := h.srv.base
		h.srv.base = testWebAuthnOrigin
		credID := enrollPasskeyViaHTTP(t, h.srv, va, "Workstation Passkey")
		h.srv.base = origBase

		resp, body, rawWire, closed = sendRawHTTP(t, h.addr, "GET /desk HTTP/1.1\r\nHost: evil.example\r\nX-Forwarded-Host: evil.example\r\n\r\n")
		if resp.StatusCode != http.StatusTemporaryRedirect {
			t.Fatalf("enrolled self-host GET /desk = %d body=%q, want 307", resp.StatusCode, body)
		}
		if got := resp.Header.Get("Location"); got != wantLoc {
			t.Fatalf("enrolled self-host Location = %q, want %q", got, wantLoc)
		}
		assertPlaintextConnectionClose(t, "enrolled self-host GET /desk", resp, rawWire, closed)
		if hsts := resp.Header.Get("Strict-Transport-Security"); hsts != "" {
			t.Fatalf("plaintext redirect must not emit HSTS, got %q", hsts)
		}

		// 3. Even with enrolled passkey, headless routes stay 403 without Location on self-host.
		for _, path := range []string{"/v1/runs", "/tap-links/task-1", "/events"} {
			rHeadless, _, _, _ := sendRawHTTP(t, h.addr, fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s:%d\r\n\r\n", path, h.domain, h.port))
			if rHeadless.StatusCode != http.StatusForbidden {
				t.Errorf("self-host GET %s = %d, want 403", path, rHeadless.StatusCode)
			}
			if loc := rHeadless.Header.Get("Location"); loc != "" {
				t.Errorf("self-host GET %s leaked Location=%q", path, loc)
			}
		}

		// 4. Plaintext POST from enrolled self-host returns 426 without Location.
		rPost, _, _, _ := sendRawHTTP(t, h.addr, fmt.Sprintf("POST /desk/messages HTTP/1.1\r\nHost: %s:%d\r\nContent-Length: 4\r\n\r\ntest", h.domain, h.port))
		if rPost.StatusCode != http.StatusUpgradeRequired {
			t.Fatalf("self-host POST /desk/messages = %d, want 426", rPost.StatusCode)
		}
		if loc := rPost.Header.Get("Location"); loc != "" {
			t.Fatalf("self-host POST leaked Location=%q", loc)
		}

		// 5. Toggling self_host_webauthn=false live immediately restores 403 without Location.
		h.srv.setTapConfig(TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: false})
		rDisabled, _, _, _ := sendRawHTTP(t, h.addr, raw)
		if rDisabled.StatusCode != http.StatusForbidden {
			t.Fatalf("live disabled self_host_webauthn GET /desk = %d, want 403", rDisabled.StatusCode)
		}
		if loc := rDisabled.Header.Get("Location"); loc != "" {
			t.Fatalf("live disabled self_host_webauthn leaked Location=%q", loc)
		}
		h.srv.setTapConfig(TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true})

		// 6. Revoking the passkey immediately restores 403 without Location.
		if _, err := revokeTapPasskey(credID, h.srv.now()); err != nil {
			t.Fatalf("revokeTapPasskey: %v", err)
		}
		rRevoked, _, _, _ := sendRawHTTP(t, h.addr, raw)
		if rRevoked.StatusCode != http.StatusForbidden {
			t.Fatalf("revoked passkey GET /desk = %d, want 403", rRevoked.StatusCode)
		}
		if loc := rRevoked.Header.Get("Location"); loc != "" {
			t.Fatalf("revoked passkey leaked Location=%q", loc)
		}

		if h.dialed.Load() {
			t.Fatal("plaintext redirect handler dialed desk daemon")
		}
	})
}

func TestTapTLSRedirectUnauthorizedAndRevokedPeersRefused(t *testing.T) {
	cases := []struct {
		name  string
		ip    string
		setup func(h *tapTLSRedirectTestHarness)
	}{
		{name: "loopback ipv4", ip: "127.0.0.1"},
		{name: "loopback ipv6", ip: "::1"},
		{name: "lan ipv4", ip: "192.168.1.42"},
		{name: "private 10/8 ipv4", ip: "10.0.0.9"},
		{name: "non-allowlisted tailnet peer", ip: "100.64.0.99"},
		{
			name: "whois error fails closed",
			ip:   "100.64.0.2",
			setup: func(h *tapTLSRedirectTestHarness) {
				h.srv.whois = func(string) (tapIdentity, error) {
					return tapIdentity{}, errors.New("tailscaled unreachable")
				}
			},
		},
		{
			name: "self-identity lookup error fails closed",
			ip:   "100.64.0.2",
			setup: func(h *tapTLSRedirectTestHarness) {
				h.srv.selfIdentity = func() (tapSelfIdentity, error) {
					return tapSelfIdentity{}, errors.New("status down")
				}
			},
		},
		{
			name: "whois returning self node identity refused",
			ip:   "100.64.0.2",
			setup: func(h *tapTLSRedirectTestHarness) {
				h.srv.setTapConfig(TapConfig{Enabled: true, TLS: true, Devices: []string{"iphone181", "workstation"}})
				h.srv.whois = func(string) (tapIdentity, error) {
					return tapIdentity{
						Device:   "workstation",
						NodeID:   "n-self-1",
						NodeName: tapTestDNSName,
						NodeKey:  "nodekey:self-1",
					}, nil
				}
			},
		},
		{
			name: "worker host node refused even if listed in devices",
			ip:   "100.64.0.2",
			setup: func(h *tapTLSRedirectTestHarness) {
				h.srv.fullCfg.Hosts = map[string]HostConfig{
					"build": {Machine: "build", TailnetNode: "build-box.example-tailnet.ts.net"},
				}
				h.srv.setTapConfig(TapConfig{Enabled: true, TLS: true, Devices: []string{"iphone181", "build-box"}})
				h.srv.whois = func(string) (tapIdentity, error) {
					return tapIdentity{Device: "build-box", NodeName: "build-box.example-tailnet.ts.net"}, nil
				}
			},
		},
		{
			name: "device removed live from policy",
			ip:   "100.64.0.2",
			setup: func(h *tapTLSRedirectTestHarness) {
				h.srv.setTapConfig(TapConfig{Enabled: true, TLS: true, Devices: []string{"other-phone"}})
			},
		},
		{
			name: "tap disabled live",
			ip:   "100.64.0.2",
			setup: func(h *tapTLSRedirectTestHarness) {
				h.srv.setTapConfig(TapConfig{Enabled: false, TLS: true, Devices: []string{"iphone181"}})
			},
		},
		{
			name: "tap secret deleted",
			ip:   "100.64.0.2",
			setup: func(h *tapTLSRedirectTestHarness) {
				if err := os.Remove(h.srv.secretPath); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTapTLSRedirectTestHarness(t, TapConfig{
				Devices: []string{"iphone181"},
			}, tapTLSRedirectOptions{})
			h.peerIP.Store(tc.ip)
			var whoisCalled atomic.Bool
			origWhois := h.srv.whois
			h.srv.whois = func(ip string) (tapIdentity, error) {
				whoisCalled.Store(true)
				return origWhois(ip)
			}
			if tc.setup != nil {
				tc.setup(h)
			}

			for _, reqLine := range []string{
				"GET / HTTP/1.1",
				"GET /desk HTTP/1.1",
				"HEAD /desk HTTP/1.1",
				"POST /desk/messages HTTP/1.1",
				"GET /v1/runs HTTP/1.1",
			} {
				raw := fmt.Sprintf("%s\r\nHost: %s:%d\r\n\r\n", reqLine, h.domain, h.port)
				resp, body, rawWire, closed := sendRawHTTP(t, h.addr, raw)
				if resp.StatusCode != http.StatusForbidden {
					t.Errorf("%s: status = %d body=%q, want 403", reqLine, resp.StatusCode, body)
				}
				if loc := resp.Header.Get("Location"); loc != "" {
					t.Errorf("%s: leaked Location=%q", reqLine, loc)
				}
				if hsts := resp.Header.Get("Strict-Transport-Security"); hsts != "" {
					t.Errorf("%s: plaintext refusal emitted HSTS=%q", reqLine, hsts)
				}
				assertPlaintextConnectionClose(t, reqLine, resp, rawWire, closed)
			}

			if !isTailnetIP(net.ParseIP(tc.ip)) && whoisCalled.Load() {
				t.Errorf("whois called for non-tailnet peer %s", tc.ip)
			}
			if h.dialed.Load() {
				t.Error("desk daemon dialed during unauthorized plaintext request")
			}
			if refusals := tapGuardRefusals(t); len(refusals) == 0 {
				t.Error("expected journaled TAP REFUSED entry for unauthorized plaintext peer")
			}
		})
	}
}

func TestTapTLSRedirectRejectsNonGETMethodsAndV1PathsWithoutReadingBody(t *testing.T) {
	t.Run("unit test confirms request body is never read on refused POST or v1", func(t *testing.T) {
		s, _ := newTestWebAuthnServer(t, TapConfig{
			Enabled: true,
			TLS:     true,
			Devices: []string{"iphone181"},
		}, promptEnv{}, nil)
		var dialed atomic.Bool
		s.deskDial = func() (*DeskDaemonClient, bool) {
			dialed.Store(true)
			return nil, false
		}
		handler := s.tlsRedirectHandler()

		cases := []struct {
			method string
			target string
		}{
			{http.MethodPost, "http://evil.example/desk/messages"},
			{http.MethodPost, "http://evil.example/desk/rotate"},
			{http.MethodPost, "http://evil.example/tap/fake.token"},
			{http.MethodPut, "http://evil.example/desk"},
			{http.MethodPatch, "http://evil.example/desk"},
			{http.MethodDelete, "http://evil.example/desk"},
			{http.MethodOptions, "http://evil.example/desk"},
			{http.MethodGet, "http://evil.example/v1"},
			{http.MethodGet, "http://evil.example/v1/runs"},
			{http.MethodHead, "http://evil.example/v1/runs"},
			{http.MethodPost, "http://evil.example/v1/runs"},
			{http.MethodGet, "http://evil.example/v1/events"},
			{http.MethodGet, "http://evil.example/v1//runs"},
			{http.MethodGet, "http://evil.example/v1/../desk"},
			{http.MethodGet, "http://evil.example/desk/../v1/runs"},
			{http.MethodGet, "http://evil.example/v1%2fruns"},
		}
		for _, tc := range cases {
			body := &failOnReadBody{}
			req := httptest.NewRequest(tc.method, tc.target, body)
			req.RemoteAddr = "100.64.0.2:49152"
			req.Header.Set("Cookie", "__Host-qm_desk_session=secret")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusUpgradeRequired {
				t.Errorf("%s %s = %d body=%q, want 426", tc.method, tc.target, rec.Code, rec.Body.String())
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Errorf("%s %s leaked Location=%q", tc.method, tc.target, loc)
			}
			if rec.Header().Get("Upgrade") == "" {
				t.Errorf("%s %s missing Upgrade header on 426", tc.method, tc.target)
			}
			if rec.Header().Get("Connection") != "close" {
				t.Errorf("%s %s Connection = %q, want close", tc.method, tc.target, rec.Header().Get("Connection"))
			}
			if rec.Header().Get("Strict-Transport-Security") != "" {
				t.Errorf("%s %s emitted HSTS on plaintext", tc.method, tc.target)
			}
			if body.readCalled.Load() {
				t.Errorf("%s %s read request body on refused plaintext request", tc.method, tc.target)
			}
		}
		if dialed.Load() {
			t.Fatal("desk daemon dialed during refused plaintext requests")
		}
	})

	t.Run("end-to-end TCP POST /desk/messages and GET /v1/runs return 426 without Location", func(t *testing.T) {
		h := newTapTLSRedirectTestHarness(t, TapConfig{
			Devices: []string{"iphone181"},
		}, tapTLSRedirectOptions{})

		rawPost := fmt.Sprintf("POST /desk/messages HTTP/1.1\r\nHost: %s:%d\r\nContent-Type: application/json\r\nContent-Length: 17\r\nCookie: __Host-qm_desk_session=abc\r\n\r\n{\"text\":\"secret\"}", h.domain, h.port)
		resp, _, rawWire, closed := sendRawHTTP(t, h.addr, rawPost)
		if resp.StatusCode != http.StatusUpgradeRequired {
			t.Fatalf("POST /desk/messages = %d, want 426", resp.StatusCode)
		}
		if loc := resp.Header.Get("Location"); loc != "" {
			t.Fatalf("POST /desk/messages leaked Location=%q", loc)
		}
		assertPlaintextConnectionClose(t, "POST /desk/messages", resp, rawWire, closed)

		rawV1 := fmt.Sprintf("GET /v1/runs HTTP/1.1\r\nHost: %s:%d\r\n\r\n", h.domain, h.port)
		respV1, _, rawWireV1, closedV1 := sendRawHTTP(t, h.addr, rawV1)
		if respV1.StatusCode != http.StatusUpgradeRequired {
			t.Fatalf("GET /v1/runs = %d, want 426", respV1.StatusCode)
		}
		if loc := respV1.Header.Get("Location"); loc != "" {
			t.Fatalf("GET /v1/runs leaked Location=%q", loc)
		}
		assertPlaintextConnectionClose(t, "GET /v1/runs", respV1, rawWireV1, closedV1)
		if h.dialed.Load() {
			t.Fatal("desk daemon dialed during plaintext POST/v1")
		}
	})
}

func TestTapTLSRedirectBlocksOpenRedirectsAndControlChars(t *testing.T) {
	h := newTapTLSRedirectTestHarness(t, TapConfig{
		Devices: []string{"iphone181"},
	}, tapTLSRedirectOptions{})

	rawTargets := []string{
		"//evil.example",
		"//evil.example/desk",
		"///evil.example",
		"/\\evil.example",
		"/%5cevil.example",
		"/%5Cevil.example",
		"/%2f%2fevil.example",
		"/desk//evil.example",
		"/desk/../inbox",
		"/desk/./foo",
		"/desk/%2e%2e/evil",
		"/desk%0d%0aLocation:%20https://evil.example",
		"/desk%00evil",
		"/desk%7fevil",
		"/desk?next=%0d%0aSet-Cookie:a=1",
		"/desk?next=%00",
		"/desk?next=%7f",
		"/desk?next=\\evil.example",
		"/desk\x00",
		"http://evil.example//pwn",
		"http://user:pass@evil.example/desk",
		"ftp://evil.example/desk",
		"javascript:alert(1)",
		"*",
	}

	for _, target := range rawTargets {
		t.Run(target, func(t *testing.T) {
			raw := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: evil.example\r\n\r\n", target)
			resp, _, rawWire, closed := sendRawHTTP(t, h.addr, raw)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("GET %q = %d Location=%q, want 400", target, resp.StatusCode, resp.Header.Get("Location"))
			}
			if loc := resp.Header.Get("Location"); loc != "" {
				t.Fatalf("GET %q emitted Location=%q on blocked payload", target, loc)
			}
			if hsts := resp.Header.Get("Strict-Transport-Security"); hsts != "" {
				t.Fatalf("GET %q emitted HSTS on plaintext", target)
			}
			assertPlaintextConnectionClose(t, target, resp, rawWire, closed)
		})
	}
}

func TestTapTLSRedirectSlowPeersDoNotBlockAndCleanUpOnShutdown(t *testing.T) {
	opts := tapTLSRedirectOptions{
		peekTimeout:        250 * time.Millisecond,
		readHeaderTimeout:  250 * time.Millisecond,
		readTimeout:        250 * time.Millisecond,
		writeTimeout:       250 * time.Millisecond,
		maxConcurrentPeeks: 16,
		maxConcurrentPlain: 16,
	}
	h := newTapTLSRedirectTestHarness(t, TapConfig{
		Devices: []string{"iphone181"},
	}, opts)

	// Open several stalled connections: half send 0 bytes (stalled in peek),
	// half send a single plaintext byte 'G' and stall in header read.
	var stalled []net.Conn
	defer func() {
		for _, c := range stalled {
			_ = c.Close()
		}
	}()
	for i := 0; i < 6; i++ {
		c, err := net.DialTimeout("tcp", h.addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial stalled %d: %v", i, err)
		}
		if i%2 == 1 {
			if _, err := c.Write([]byte("G")); err != nil {
				t.Fatalf("write partial byte %d: %v", i, err)
			}
		}
		stalled = append(stalled, c)
	}

	// Concurrent valid HTTPS and valid plaintext HTTP requests MUST complete
	// promptly while stalled peers sit open.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	wantLoc := fmt.Sprintf("https://%s:%d/desk", h.domain, h.port)

	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			client := h.httpsClient()
			resp, err := client.Get(fmt.Sprintf("https://%s:%d/desk", h.domain, h.port))
			if err != nil {
				errCh <- fmt.Errorf("HTTPS GET /desk while stalled: %w", err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("HTTPS GET /desk status = %d, want 200", resp.StatusCode)
				return
			}
			if got := resp.Header.Get("Strict-Transport-Security"); got != tapHSTSHeaderValue {
				errCh <- fmt.Errorf("HTTPS HSTS = %q, want %q", got, tapHSTSHeaderValue)
			}
		}()
		go func() {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", h.addr, 2*time.Second)
			if err != nil {
				errCh <- fmt.Errorf("HTTP dial while stalled: %w", err)
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err := io.WriteString(conn, "GET /desk HTTP/1.1\r\nHost: evil.example\r\n\r\n"); err != nil {
				errCh <- fmt.Errorf("HTTP write while stalled: %w", err)
				return
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
			if err != nil {
				errCh <- fmt.Errorf("HTTP read while stalled: %w", err)
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != wantLoc {
				errCh <- fmt.Errorf("HTTP redirect = %d Location=%q, want 307 %q", resp.StatusCode, resp.Header.Get("Location"), wantLoc)
			}
		}()
	}

	doneReq := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneReq)
	}()
	select {
	case <-doneReq:
	case <-time.After(3 * time.Second):
		t.Fatal("stalled TCP clients blocked concurrent HTTPS/HTTP requests")
	}
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Open a fresh stalled connection and verify Close() interrupts it and
	// cleans up all mux goroutines promptly (before timeout even needs to fire).
	stalled2, err := net.DialTimeout("tcp", h.addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer stalled2.Close()

	if err := h.mux.Close(); err != nil {
		t.Fatalf("mux.Close: %v", err)
	}
	select {
	case <-h.mux.doneCh():
	case <-time.After(2 * time.Second):
		t.Fatal("mux goroutines did not exit cleanly after Close()")
	}
}

func TestTapTLSRedirectHSTSOnlyOnHTTPSAndOmittedWhenTLSDisabled(t *testing.T) {
	t.Run("valid TLS 1.2+ HTTPS works and emits exact HSTS without includeSubDomains or preload", func(t *testing.T) {
		h := newTapTLSRedirectTestHarness(t, TapConfig{
			Devices: []string{"iphone181"},
		}, tapTLSRedirectOptions{})

		// TLS 1.1 is still rejected (MinVersion TLS 1.2 preserved).
		conn11, err := tls.Dial("tcp", h.addr, &tls.Config{
			ServerName: h.domain,
			RootCAs:    h.certPool,
			MaxVersion: tls.VersionTLS11,
		})
		if err == nil {
			conn11.Close()
			t.Fatal("TLS 1.1 handshake succeeded, want rejection")
		}

		// Valid TLS 1.2+ GET /desk returns 200 and exact HSTS.
		client := h.httpsClient()
		resp, err := client.Get(fmt.Sprintf("https://%s:%d/desk", h.domain, h.port))
		if err != nil {
			t.Fatalf("HTTPS GET /desk: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("HTTPS GET /desk = %d, want 200", resp.StatusCode)
		}
		if resp.TLS == nil || resp.TLS.Version < tls.VersionTLS12 {
			t.Fatalf("unexpected TLS state: %+v", resp.TLS)
		}
		gotHSTS := resp.Header.Get("Strict-Transport-Security")
		if gotHSTS != "max-age=31536000" {
			t.Fatalf("HTTPS Strict-Transport-Security = %q, want %q", gotHSTS, "max-age=31536000")
		}
		if strings.Contains(strings.ToLower(gotHSTS), "includesubdomains") || strings.Contains(strings.ToLower(gotHSTS), "preload") {
			t.Fatalf("HSTS must not include includeSubDomains or preload: %q", gotHSTS)
		}
	})

	t.Run("tls=false omits HSTS completely", func(t *testing.T) {
		s, _ := newTestWebAuthnServer(t, TapConfig{
			Enabled: true,
			TLS:     false,
			Devices: []string{"iphone181"},
		}, promptEnv{}, nil)

		req := httptest.NewRequest(http.MethodGet, tapGuardName+"/desk", nil)
		req.RemoteAddr = "100.64.0.2:49152"
		rec := httptest.NewRecorder()
		s.handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("tls=false GET /desk = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
			t.Fatalf("tls=false emitted Strict-Transport-Security=%q, want empty", got)
		}

		// Even if a synthetic request carries r.TLS != nil when s.tlsEnabled is false, HSTS is still omitted.
		reqTLS := httptest.NewRequest(http.MethodGet, "https://"+tapTestDNSName+":8642/desk", nil)
		reqTLS.RemoteAddr = "100.64.0.2:49152"
		reqTLS.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
		recTLS := httptest.NewRecorder()
		s.handler().ServeHTTP(recTLS, reqTLS)
		if got := recTLS.Header().Get("Strict-Transport-Security"); got != "" {
			t.Fatalf("s.tlsEnabled=false emitted Strict-Transport-Security=%q, want empty", got)
		}
	})

	t.Run("startTapServerWithConfig tls=true enforces same-port loopback 403 on HTTP and HSTS on HTTPS", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())
		domain := tapTestDNSName
		now := time.Now().UTC()
		cPEM, kPEM, leaf := generateTestCertPair(t, domain, 909, now.Add(-time.Hour), now.Add(48*time.Hour))

		oldIP, oldDomains, oldFetch := tapOwnIP, tapOwnCertDomains, tapFetchTailscaleCert
		t.Cleanup(func() {
			tapOwnIP = oldIP
			tapOwnCertDomains = oldDomains
			tapFetchTailscaleCert = oldFetch
		})
		tapOwnIP = func() (string, error) { return "127.0.0.1", nil }
		tapOwnCertDomains = func() ([]string, error) { return []string{domain}, nil }
		tapFetchTailscaleCert = func(context.Context, string) ([]byte, []byte, error) { return cPEM, kPEM, nil }

		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := probe.Addr().(*net.TCPAddr).Port
		probe.Close()

		cfg := Config{Tap: TapConfig{Enabled: true, Port: port, Devices: []string{"iphone181"}, TLS: true}}
		ln, err := startTapServerWithConfig(cfg, promptEnv{cfg: cfg}, nil, nil)
		if err != nil {
			t.Fatalf("startTapServerWithConfig(tls=true): %v", err)
		}
		defer ln.Close()

		// Plaintext HTTP from loopback on same port -> 403 without Location and without HSTS.
		plainResp, _, plainWire, closed := sendRawHTTP(t, ln.Addr().String(), fmt.Sprintf("GET /desk HTTP/1.1\r\nHost: %s:%d\r\n\r\n", domain, port))
		if plainResp.StatusCode != http.StatusForbidden {
			t.Fatalf("loopback plaintext GET /desk = %d, want 403", plainResp.StatusCode)
		}
		if loc := plainResp.Header.Get("Location"); loc != "" {
			t.Fatalf("loopback plaintext leaked Location=%q", loc)
		}
		if hsts := plainResp.Header.Get("Strict-Transport-Security"); hsts != "" {
			t.Fatalf("loopback plaintext emitted HSTS=%q", hsts)
		}
		assertPlaintextConnectionClose(t, "loopback plaintext", plainResp, plainWire, closed)

		// Valid TLS 1.2+ HTTPS from loopback on same port -> 403 WITH exact HSTS.
		pool := x509.NewCertPool()
		pool.AddCert(leaf)
		client := &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					ServerName: domain,
					RootCAs:    pool,
					MinVersion: tls.VersionTLS12,
				},
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, ln.Addr().String())
				},
			},
		}
		tlsResp, err := client.Get(fmt.Sprintf("https://%s:%d/desk", domain, port))
		if err != nil {
			t.Fatalf("HTTPS GET /desk: %v", err)
		}
		tlsResp.Body.Close()
		if tlsResp.StatusCode != http.StatusForbidden {
			t.Fatalf("loopback HTTPS GET /desk = %d, want 403", tlsResp.StatusCode)
		}
		if got := tlsResp.Header.Get("Strict-Transport-Security"); got != "max-age=31536000" {
			t.Fatalf("HTTPS Strict-Transport-Security = %q, want %q", got, "max-age=31536000")
		}
	})
}

func TestTapTLSRedirectPort443CanonicalBase(t *testing.T) {
	s, _ := newTestWebAuthnServer(t, TapConfig{
		Enabled: true,
		TLS:     true,
		Port:    443,
		Devices: []string{"iphone181"},
	}, promptEnv{}, nil)
	s.base = tapHTTPSBaseFor(tapTestDNSName, 443)

	req := httptest.NewRequest(http.MethodGet, "http://evil.example/desk", nil)
	req.RemoteAddr = "100.64.0.2:49152"
	req.Header.Set("X-Forwarded-Host", "evil.example")
	rec := httptest.NewRecorder()
	s.tlsRedirectHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d body=%q, want 307", rec.Code, rec.Body.String())
	}
	want := "https://" + tapTestDNSName + "/desk"
	if got := rec.Header().Get("Location"); got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

func TestTapTLSRedirectHTTP10WithoutHostAndHTTPSKeepAlivePastPeekTimeout(t *testing.T) {
	opts := tapTLSRedirectOptions{
		peekTimeout:        80 * time.Millisecond,
		readHeaderTimeout:  250 * time.Millisecond,
		readTimeout:        250 * time.Millisecond,
		writeTimeout:       250 * time.Millisecond,
		maxConcurrentPeeks: 8,
		maxConcurrentPlain: 4,
	}
	h := newTapTLSRedirectTestHarness(t, TapConfig{
		Devices: []string{"iphone181"},
	}, opts)

	// HTTP/1.0 request without any Host header still redirects to canonical HTTPS base
	// and closes the connection (HTTP/1.0 closes by default without needing Connection: close).
	wantLoc := fmt.Sprintf("https://%s:%d/desk", h.domain, h.port)
	resp, _, _, closed := sendRawHTTP(t, h.addr, "GET /desk HTTP/1.0\r\n\r\n")
	if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != wantLoc {
		t.Fatalf("HTTP/1.0 GET /desk = %d Location=%q, want 307 %q", resp.StatusCode, resp.Header.Get("Location"), wantLoc)
	}
	if !resp.Close || !closed {
		t.Fatalf("HTTP/1.0 GET /desk expected closed connection; resp.Close=%v closed=%v", resp.Close, closed)
	}

	// HTTPS keep-alive connection MUST survive beyond peekTimeout (peek deadline cleared on handoff).
	client := h.httpsClient()
	defer client.CloseIdleConnections()
	for i := 0; i < 2; i++ {
		if i == 1 {
			time.Sleep(150 * time.Millisecond)
		}
		r, err := client.Get(fmt.Sprintf("https://%s:%d/desk", h.domain, h.port))
		if err != nil {
			t.Fatalf("HTTPS keep-alive request %d: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("HTTPS keep-alive request %d status = %d, want 200", i, r.StatusCode)
		}
		if got := r.Header.Get("Strict-Transport-Security"); got != tapHSTSHeaderValue {
			t.Fatalf("HTTPS keep-alive request %d HSTS = %q, want %q", i, got, tapHSTSHeaderValue)
		}
	}

	// Saturate plainSem with stalled plaintext peers; HTTPS must remain unaffected,
	// and plaintext redirects must recover once readHeaderTimeout reaps stalled peers.
	var stalledPlain []net.Conn
	defer func() {
		for _, c := range stalledPlain {
			_ = c.Close()
		}
	}()
	for i := 0; i < opts.maxConcurrentPlain+2; i++ {
		c, err := net.DialTimeout("tcp", h.addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial stalled plain %d: %v", i, err)
		}
		_, _ = c.Write([]byte("G"))
		stalledPlain = append(stalledPlain, c)
	}

	rHTTPS, err := client.Get(fmt.Sprintf("https://%s:%d/desk", h.domain, h.port))
	if err != nil {
		t.Fatalf("HTTPS during plaintext saturation: %v", err)
	}
	rHTTPS.Body.Close()
	if rHTTPS.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS during plaintext saturation = %d, want 200", rHTTPS.StatusCode)
	}

	// Wait past readHeaderTimeout so stalled plaintext connections are reaped and plainSem recovers.
	time.Sleep(400 * time.Millisecond)
	respAfter, _, rawAfter, closedAfter := sendRawHTTP(t, h.addr, "GET /desk HTTP/1.1\r\nHost: evil.example\r\n\r\n")
	if respAfter.StatusCode != http.StatusTemporaryRedirect || respAfter.Header.Get("Location") != wantLoc {
		t.Fatalf("HTTP redirect after recovery = %d Location=%q, want 307 %q", respAfter.StatusCode, respAfter.Header.Get("Location"), wantLoc)
	}
	assertPlaintextConnectionClose(t, "HTTP redirect after recovery", respAfter, rawAfter, closedAfter)
}
