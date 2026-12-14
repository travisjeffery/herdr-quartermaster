package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func generateTestCertPair(t *testing.T, domain string, serial int64, notBefore, notAfter time.Time) (certPEM, keyPEM []byte, leaf *x509.Certificate) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: domain},
		DNSNames:              []string{domain},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, parsed
}

func TestValidateTapTLSAndWebAuthnConfig(t *testing.T) {
	cases := []struct {
		name    string
		tap     TapConfig
		wantErr string
	}{
		{
			name: "plain http default unchanged",
			tap:  TapConfig{Enabled: true, Devices: []string{"iphone181"}},
		},
		{
			name: "tls enabled with devices",
			tap:  TapConfig{Enabled: true, Devices: []string{"iphone181"}, TLS: true},
		},
		{
			name: "self-host webauthn without remote devices allowed",
			tap: TapConfig{
				Enabled:                    true,
				TLS:                        true,
				TLSDomain:                  "host.example-tailnet.ts.net",
				SelfHostWebAuthn:           true,
				SelfHostWebAuthnRPID:       "example-tailnet.ts.net",
				SelfHostWebAuthnSessionTTL: "4h",
				SelfHostWebAuthnRequireUV:  true,
			},
		},
		{
			name:    "cert file without key file",
			tap:     TapConfig{Enabled: true, Devices: []string{"iphone181"}, TLS: true, TLSCertFile: "/tmp/a.crt"},
			wantErr: "must both be set together",
		},
		{
			name:    "cert pair without tls enabled",
			tap:     TapConfig{Enabled: true, Devices: []string{"iphone181"}, TLSCertFile: "/tmp/a.crt", TLSKeyFile: "/tmp/a.key"},
			wantErr: "require [tap] tls = true",
		},
		{
			name:    "tls_domain without tls enabled",
			tap:     TapConfig{Enabled: true, Devices: []string{"iphone181"}, TLSDomain: "host.example.ts.net"},
			wantErr: "tls_domain requires [tap] tls = true",
		},
		{
			name:    "tls_domain IP literal refused",
			tap:     TapConfig{Enabled: true, Devices: []string{"iphone181"}, TLS: true, TLSDomain: "100.64.0.1"},
			wantErr: "valid fully qualified hostname",
		},
		{
			name:    "self_host_webauthn requires enabled",
			tap:     TapConfig{TLS: true, SelfHostWebAuthn: true},
			wantErr: "self_host_webauthn requires [tap] enabled = true",
		},
		{
			name:    "self_host_webauthn requires tls",
			tap:     TapConfig{Enabled: true, Devices: []string{"iphone181"}, SelfHostWebAuthn: true},
			wantErr: "self_host_webauthn requires [tap] tls = true",
		},
		{
			name:    "rp_id IP literal refused",
			tap:     TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true, SelfHostWebAuthnRPID: "100.64.0.1"},
			wantErr: "valid domain name",
		},
		{
			name:    "rp_id unrelated to tls_domain refused",
			tap:     TapConfig{Enabled: true, TLS: true, TLSDomain: "host.example.ts.net", SelfHostWebAuthn: true, SelfHostWebAuthnRPID: "other.ts.net"},
			wantErr: "not a valid domain suffix",
		},
		{
			name:    "session ttl below minimum refused",
			tap:     TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true, SelfHostWebAuthnSessionTTL: "30s"},
			wantErr: "must be between",
		},
		{
			name:    "session ttl above maximum refused",
			tap:     TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true, SelfHostWebAuthnSessionTTL: "48h"},
			wantErr: "must be between",
		},
		{
			name:    "require_uv without self_host_webauthn refused",
			tap:     TapConfig{Enabled: true, Devices: []string{"iphone181"}, SelfHostWebAuthnRequireUV: true},
			wantErr: "self_host_webauthn_require_uv requires",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := (Config{Tap: tc.tap}).validateTap()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateTap() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateTap() = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestParseTailscaleCertDomains(t *testing.T) {
	data := []byte(`{
		"CertDomains": ["other.example.ts.net.", "Host.Example.ts.net.", "100.64.0.1"],
		"Self": {"DNSName": "host.example.ts.net."},
		"CurrentTailnet": {"MagicDNSEnabled": true}
	}`)
	got, err := parseTailscaleCertDomains(data)
	if err != nil {
		t.Fatalf("parseTailscaleCertDomains: %v", err)
	}
	want := []string{"host.example.ts.net", "other.example.ts.net"}
	if !slices.Equal(got, want) {
		t.Fatalf("domains = %v, want %v", got, want)
	}

	if _, err := parseTailscaleCertDomains([]byte(`{"CertDomains":[],"CurrentTailnet":{"MagicDNSEnabled":true}}`)); err == nil {
		t.Fatal("expected error for empty CertDomains")
	}
	if _, err := parseTailscaleCertDomains([]byte(`{"CertDomains":["host.example.ts.net"],"CurrentTailnet":{"MagicDNSEnabled":false}}`)); err == nil {
		t.Fatal("expected error when MagicDNS is disabled")
	}
}

func TestSplitPEMCertPair(t *testing.T) {
	now := time.Now().UTC()
	cPEM, kPEM, _ := generateTestCertPair(t, tapTestDNSName, 1, now.Add(-time.Hour), now.Add(24*time.Hour))

	// Tailscale LocalAPI returns private key first, followed by cert chain.
	combined := append(append([]byte{}, kPEM...), cPEM...)
	gotC, gotK, err := splitPEMCertPair(combined)
	if err != nil {
		t.Fatalf("splitPEMCertPair(key+cert): %v", err)
	}
	if _, _, err := parseAndValidateTapCert(gotC, gotK, tapTestDNSName, now); err != nil {
		t.Fatalf("parseAndValidateTapCert: %v", err)
	}

	// Missing key fails closed.
	if _, _, err := splitPEMCertPair(cPEM); err == nil {
		t.Fatal("expected error when private key is missing")
	}
	// Missing cert fails closed.
	if _, _, err := splitPEMCertPair(kPEM); err == nil {
		t.Fatal("expected error when certificate is missing")
	}
	// Duplicate private key fails closed.
	dupKey := append(append(append([]byte{}, kPEM...), kPEM...), cPEM...)
	if _, _, err := splitPEMCertPair(dupKey); err == nil {
		t.Fatal("expected error on multiple private keys")
	}
	// Trailing non-PEM garbage fails closed.
	if _, _, err := splitPEMCertPair(append(combined, []byte("junk")...)); err == nil {
		t.Fatal("expected error on trailing non-PEM data")
	}
}

func TestTapHTTPSBaseURLsAndOrigins(t *testing.T) {
	oldIP, oldDomains := tapOwnIP, tapOwnCertDomains
	t.Cleanup(func() {
		tapOwnIP = oldIP
		tapOwnCertDomains = oldDomains
	})
	tapOwnIP = func() (string, error) { return tapTestIP, nil }
	tapOwnCertDomains = func() ([]string, error) { return []string{tapTestDNSName}, nil }

	cfg := Config{Tap: TapConfig{Enabled: true, Devices: []string{"iphone181"}, TLS: true}}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil || base != "https://"+tapTestDNSName+":8642" {
		t.Fatalf("tapBaseURL(tls=true) = %q, %v", base, err)
	}
	deskURL, err := tapDeskURL(cfg)
	if err != nil || deskURL != "https://"+tapTestDNSName+":8642/desk" {
		t.Fatalf("tapDeskURL(tls=true) = %q, %v", deskURL, err)
	}

	// Standard HTTPS port 443 omits :443.
	cfg443 := Config{Tap: TapConfig{Enabled: true, Port: 443, Devices: []string{"iphone181"}, TLS: true}}
	if got, err := tapBaseURL(cfg443.Tap); err != nil || got != "https://"+tapTestDNSName {
		t.Fatalf("tapBaseURL(port 443) = %q, %v", got, err)
	}

	// Fails closed when TLS is enabled and no CertDomains exist (never falls back to IP or HTTP).
	tapOwnCertDomains = func() ([]string, error) { return nil, errors.New("https disabled") }
	if got, err := tapBaseURL(cfg.Tap); err == nil {
		t.Fatalf("tapBaseURL without CertDomains = %q, want error", got)
	}

	// Browser origins under TLS never accept plain http://.
	s := &tapServer{
		base:       "https://" + tapTestDNSName + ":8642",
		boundIP:    net.ParseIP(tapTestIP),
		tlsEnabled: true,
	}
	origins := s.tapBrowserOrigins()
	wantOrigins := []string{"https://" + tapTestDNSName + ":8642", "https://" + tapTestIP + ":8642"}
	if !slices.Equal(origins, wantOrigins) {
		t.Fatalf("tapBrowserOrigins() = %v, want %v", origins, wantOrigins)
	}
	if _, ok := checkTapBrowserPost(http.Header{"Origin": {"http://" + tapTestDNSName + ":8642"}}, origins); ok {
		t.Fatal("plain http:// Origin must be refused on TLS server")
	}
	if _, ok := checkTapBrowserPost(http.Header{"Origin": {"https://" + tapTestDNSName + ":8642"}}, origins); !ok {
		t.Fatal("matching https:// Origin should be allowed on TLS server")
	}
}

func TestTapCertManagerCacheReloadAndFailClosed(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	domain := tapTestDNSName

	// Cert 1: 90-day lifetime.
	c1, k1, _ := generateTestCertPair(t, domain, 101, now.Add(-time.Hour), now.Add(90*24*time.Hour))
	// Cert 2: renewed cert with serial 202.
	c2, k2, _ := generateTestCertPair(t, domain, 202, now.Add(70*24*time.Hour), now.Add(170*24*time.Hour))

	var fetchCalls atomic.Int32
	var curNow atomic.Int64
	curNow.Store(now.Unix())

	mgr := &tapCertManager{
		domain:        domain,
		cacheDir:      filepath.Join(t.TempDir(), "tls"),
		renewInterval: 10 * time.Millisecond,
		renewBefore:   14 * 24 * time.Hour,
		now:           func() time.Time { return time.Unix(curNow.Load(), 0).UTC() },
		logf:          func(string, ...any) {},
		fetch: func(context.Context, string) ([]byte, []byte, error) {
			n := fetchCalls.Add(1)
			if n == 1 {
				return c1, k1, nil
			}
			return c2, k2, nil
		},
	}

	if err := mgr.loadInitial(context.Background()); err != nil {
		t.Fatalf("loadInitial: %v", err)
	}
	if fetchCalls.Load() != 1 {
		t.Fatalf("fetchCalls = %d, want 1", fetchCalls.Load())
	}
	got, err := mgr.GetCertificate(nil)
	if err != nil || got.Leaf.SerialNumber.Int64() != 101 {
		t.Fatalf("initial cert serial = %v, err = %v", got, err)
	}
	// Verify disk cache permissions are 0600.
	certPath, keyPath, _ := mgr.cachePaths()
	for _, p := range []string{certPath, keyPath} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat cached %s: %v", p, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 0600", p, fi.Mode().Perm())
		}
	}

	// Second manager with same cacheDir reuses disk cache without calling fetch.
	mgr2 := &tapCertManager{
		domain:      domain,
		cacheDir:    mgr.cacheDir,
		renewBefore: 14 * 24 * time.Hour,
		now:         mgr.now,
		logf:        func(string, ...any) {},
		fetch: func(context.Context, string) ([]byte, []byte, error) {
			t.Fatal("expected valid cached cert to be reused without calling fetch")
			return nil, nil, nil
		},
	}
	if err := mgr2.loadInitial(context.Background()); err != nil {
		t.Fatalf("mgr2.loadInitial: %v", err)
	}
	if got2, err := mgr2.GetCertificate(nil); err != nil || got2.Leaf.SerialNumber.Int64() != 101 {
		t.Fatalf("cached cert serial = %v, err = %v", got2, err)
	}

	// Advance clock into renewal window (80 days -> 10 days left < 14d threshold): reloadOnce swaps atomically.
	curNow.Store(now.Add(80 * 24 * time.Hour).Unix())
	if err := mgr.reloadOnce(context.Background()); err != nil {
		t.Fatalf("reloadOnce: %v", err)
	}
	if fetchCalls.Load() != 2 {
		t.Fatalf("fetchCalls after renewal = %d, want 2", fetchCalls.Load())
	}
	if gotRenewed, err := mgr.GetCertificate(nil); err != nil || gotRenewed.Leaf.SerialNumber.Int64() != 202 {
		t.Fatalf("renewed cert serial = %v, err = %v", gotRenewed, err)
	}

	// Explicit file mode: fails closed on mismatched domain or expired cert, reloads cleanly when updated.
	dir := t.TempDir()
	crtFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	wrongC, wrongK, _ := generateTestCertPair(t, "wrong.example.ts.net", 303, now.Add(-time.Hour), now.Add(24*time.Hour))
	_ = os.WriteFile(crtFile, wrongC, 0o600)
	_ = os.WriteFile(keyFile, wrongK, 0o600)
	fileMgr := &tapCertManager{
		domain:   domain,
		certFile: crtFile,
		keyFile:  keyFile,
		now:      func() time.Time { return now },
		logf:     func(string, ...any) {},
	}
	if err := fileMgr.loadInitial(context.Background()); err == nil || !strings.Contains(err.Error(), "does not match domain") {
		t.Fatalf("expected hostname mismatch error, got %v", err)
	}
	expC, expK, _ := generateTestCertPair(t, domain, 304, now.Add(-48*time.Hour), now.Add(-time.Hour))
	_ = os.WriteFile(crtFile, expC, 0o600)
	_ = os.WriteFile(keyFile, expK, 0o600)
	if err := fileMgr.loadInitial(context.Background()); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired cert error, got %v", err)
	}
	_ = os.WriteFile(crtFile, c1, 0o600)
	_ = os.WriteFile(keyFile, k1, 0o600)
	if err := fileMgr.loadInitial(context.Background()); err != nil {
		t.Fatalf("fileMgr.loadInitial valid: %v", err)
	}
	// Swap files on disk and reload.
	curNow.Store(now.Add(80 * 24 * time.Hour).Unix())
	fileMgr.now = func() time.Time { return time.Unix(curNow.Load(), 0).UTC() }
	_ = os.WriteFile(crtFile, c2, 0o600)
	_ = os.WriteFile(keyFile, k2, 0o600)
	if err := fileMgr.reloadOnce(context.Background()); err != nil {
		t.Fatalf("fileMgr.reloadOnce: %v", err)
	}
	if swapped, err := fileMgr.GetCertificate(nil); err != nil || swapped.Leaf.SerialNumber.Int64() != 202 {
		t.Fatalf("reloaded file cert = %v, err = %v", swapped, err)
	}
}

func TestTailscaleLocalAPICertFetch(t *testing.T) {
	now := time.Now().UTC()
	domain := tapTestDNSName
	cPEM, kPEM, _ := generateTestCertPair(t, domain, 505, now.Add(-time.Hour), now.Add(24*time.Hour))

	sockDir, err := os.MkdirTemp("/tmp", "qm-ts-sock-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "tailscaled.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var denyCert atomic.Bool
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/localapi/v0/status":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"CertDomains":["` + domain + `"],"Self":{"DNSName":"` + domain + `."},"CurrentTailnet":{"MagicDNSEnabled":true}}`))
		case r.URL.Path == "/localapi/v0/cert/"+domain && r.URL.Query().Get("type") == "pair":
			if denyCert.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("access denied"))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(kPEM)
			_, _ = w.Write(cPEM)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	oldPaths := tailscaleSocketPaths
	tailscaleSocketPaths = []string{sockPath}
	t.Cleanup(func() { tailscaleSocketPaths = oldPaths })

	domains, err := tailscaleCertDomains()
	if err != nil || !slices.Equal(domains, []string{domain}) {
		t.Fatalf("tailscaleCertDomains = %v, %v", domains, err)
	}
	gotC, gotK, err := tailscaleFetchCertPair(context.Background(), domain)
	if err != nil {
		t.Fatalf("tailscaleFetchCertPair: %v", err)
	}
	if _, leaf, err := parseAndValidateTapCert(gotC, gotK, domain, now); err != nil || leaf.SerialNumber.Int64() != 505 {
		t.Fatalf("parsed localapi cert = %v, %v", leaf, err)
	}

	// 403 surfaces actionable TS_PERMIT_CERT_UID guidance.
	denyCert.Store(true)
	if _, _, err := tailscaleFetchCertPair(context.Background(), domain); err == nil || !strings.Contains(err.Error(), "TS_PERMIT_CERT_UID") {
		t.Fatalf("expected TS_PERMIT_CERT_UID hint on 403, got %v", err)
	}
}

func TestStartTapServerTLSAndFailClosed(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())
	domain := tapTestDNSName
	now := time.Now().UTC()
	cPEM, kPEM, leaf := generateTestCertPair(t, domain, 707, now.Add(-time.Hour), now.Add(48*time.Hour))

	oldIP, oldDomains, oldFetch := tapOwnIP, tapOwnCertDomains, tapFetchTailscaleCert
	t.Cleanup(func() {
		tapOwnIP = oldIP
		tapOwnCertDomains = oldDomains
		tapFetchTailscaleCert = oldFetch
	})
	tapOwnIP = func() (string, error) { return "127.0.0.1", nil }
	tapOwnCertDomains = func() ([]string, error) { return []string{domain}, nil }

	// Fail closed when cert fetch fails: never falls back to HTTP.
	tapFetchTailscaleCert = func(context.Context, string) ([]byte, []byte, error) {
		return nil, nil, errors.New("acme unreachable")
	}
	cfg := Config{Tap: TapConfig{Enabled: true, Port: 18642, Devices: []string{"iphone181"}, TLS: true}}
	if ln, err := startTapServerWithConfig(cfg, promptEnv{cfg: cfg}, nil, nil); err == nil {
		ln.Close()
		t.Fatal("startTapServerWithConfig succeeded despite TLS cert failure")
	}

	// Succeeds when cert loads and serves TLS >= 1.2.
	tapFetchTailscaleCert = func(context.Context, string) ([]byte, []byte, error) {
		return cPEM, kPEM, nil
	}
	// Pick a free loopback port so test never collides.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	cfg.Tap.Port = port
	ln, err := startTapServerWithConfig(cfg, promptEnv{cfg: cfg}, nil, nil)
	if err != nil {
		t.Fatalf("startTapServerWithConfig(tls=true): %v", err)
	}
	defer ln.Close()

	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	// TLS 1.1 client must be rejected (MinVersion TLS 1.2).
	conn11, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{
		ServerName: domain,
		RootCAs:    pool,
		MaxVersion: tls.VersionTLS11,
	})
	if err == nil {
		conn11.Close()
		t.Fatal("TLS 1.1 handshake succeeded, want rejection (TLS >= 1.2)")
	}

	// TLS 1.2+ handshake succeeds against the exact MagicDNS SAN.
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				ServerName: domain,
				RootCAs:    pool,
				MinVersion: tls.VersionTLS12,
			},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
			},
		},
	}
	resp, err := client.Get("https://" + domain + "/desk")
	if err != nil {
		t.Fatalf("HTTPS GET /desk: %v", err)
	}
	resp.Body.Close()
	// Loopback peer is non-tailnet -> 403 over valid TLS!
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("HTTPS GET /desk from loopback = %d, want 403", resp.StatusCode)
	}
	if resp.TLS == nil || resp.TLS.Version < tls.VersionTLS12 {
		t.Fatalf("unexpected TLS state: %+v", resp.TLS)
	}
}
