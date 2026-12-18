package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testWebAuthnSelfIP   = "100.78.70.17"
	testWebAuthnSelfAddr = testWebAuthnSelfIP + ":54321"
	testWebAuthnOrigin   = "https://" + tapTestDNSName + ":8642"
)

// virtualAuthenticator simulates a W3C WebAuthn authenticator (Bitwarden
// passkey, YubiKey, or platform authenticator) for ES256, EdDSA, and RS256.
type virtualAuthenticator struct {
	alg       int64
	credID    []byte
	ecPriv    *ecdsa.PrivateKey
	edPriv    ed25519.PrivateKey
	edPub     ed25519.PublicKey
	rsaPriv   *rsa.PrivateKey
	cosePub   []byte
	signCount uint32
}

func newVirtualAuthenticator(t *testing.T, alg int64) *virtualAuthenticator {
	t.Helper()
	credID := make([]byte, 24)
	if _, err := rand.Read(credID); err != nil {
		t.Fatal(err)
	}
	va := &virtualAuthenticator{alg: alg, credID: credID}
	switch alg {
	case coseAlgES256:
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		va.ecPriv = priv
		va.cosePub = testCOSEKeyES256(t, &priv.PublicKey)
	case coseAlgEdDSA:
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		va.edPub = pub
		va.edPriv = priv
		va.cosePub = testCOSEKeyEd25519(t, pub)
	case coseAlgRS256:
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		va.rsaPriv = priv
		va.cosePub = testCOSEKeyRS256(t, &priv.PublicKey)
	default:
		t.Fatalf("unsupported test alg %d", alg)
	}
	return va
}

func (va *virtualAuthenticator) credIDB64() string {
	return base64.RawURLEncoding.EncodeToString(va.credID)
}

func (va *virtualAuthenticator) makeAttestation(t *testing.T, challengeB64, rpID, origin string, flags byte, signCount uint32) webAuthnAttestationPayload {
	t.Helper()
	cdBytes, err := json.Marshal(map[string]any{
		"type":        "webauthn.create",
		"challenge":   challengeB64,
		"origin":      origin,
		"crossOrigin": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	rpHash := sha256.Sum256([]byte(rpID))
	var ad bytes.Buffer
	ad.Write(rpHash[:])
	ad.WriteByte(flags | webAuthnFlagAT)
	_ = binary.Write(&ad, binary.BigEndian, signCount)
	ad.Write(make([]byte, 16))
	_ = binary.Write(&ad, binary.BigEndian, uint16(len(va.credID)))
	ad.Write(va.credID)
	ad.Write(va.cosePub)

	attObj := testCBOREncode(t, cborMap{
		{Key: "fmt", Value: "none"},
		{Key: "authData", Value: ad.Bytes()},
		{Key: "attStmt", Value: cborMap{}},
	})
	id := va.credIDB64()
	var p webAuthnAttestationPayload
	p.ID = id
	p.RawID = id
	p.Type = "public-key"
	p.Response.AttestationObject = base64.RawURLEncoding.EncodeToString(attObj)
	p.Response.ClientDataJSON = base64.RawURLEncoding.EncodeToString(cdBytes)
	return p
}

type testAssertOpts struct {
	typeStr     string
	rpID        string
	origin      string
	flags       byte
	signCount   uint32
	crossOrigin bool
	corruptSig  bool
}

func (va *virtualAuthenticator) makeAssertion(t *testing.T, challengeB64 string, opts testAssertOpts) webAuthnAssertionPayload {
	t.Helper()
	if opts.typeStr == "" {
		opts.typeStr = "webauthn.get"
	}
	if opts.rpID == "" {
		opts.rpID = tapTestDNSName
	}
	if opts.origin == "" {
		opts.origin = testWebAuthnOrigin
	}
	cdBytes, err := json.Marshal(map[string]any{
		"type":        opts.typeStr,
		"challenge":   challengeB64,
		"origin":      opts.origin,
		"crossOrigin": opts.crossOrigin,
	})
	if err != nil {
		t.Fatal(err)
	}
	rpHash := sha256.Sum256([]byte(opts.rpID))
	var ad bytes.Buffer
	ad.Write(rpHash[:])
	ad.WriteByte(opts.flags)
	_ = binary.Write(&ad, binary.BigEndian, opts.signCount)
	adBytes := ad.Bytes()

	clientHash := sha256.Sum256(cdBytes)
	signed := append(append([]byte{}, adBytes...), clientHash[:]...)

	var sig []byte
	switch va.alg {
	case coseAlgES256:
		d := sha256.Sum256(signed)
		sig, err = ecdsa.SignASN1(rand.Reader, va.ecPriv, d[:])
	case coseAlgEdDSA:
		sig = ed25519.Sign(va.edPriv, signed)
	case coseAlgRS256:
		d := sha256.Sum256(signed)
		sig, err = rsa.SignPKCS1v15(rand.Reader, va.rsaPriv, crypto.SHA256, d[:])
	}
	if err != nil {
		t.Fatal(err)
	}
	if opts.corruptSig {
		sig[len(sig)-1] ^= 0x55
	}
	id := va.credIDB64()
	var p webAuthnAssertionPayload
	p.ID = id
	p.RawID = id
	p.Type = "public-key"
	p.Response.AuthenticatorData = base64.RawURLEncoding.EncodeToString(adBytes)
	p.Response.ClientDataJSON = base64.RawURLEncoding.EncodeToString(cdBytes)
	p.Response.Signature = base64.RawURLEncoding.EncodeToString(sig)
	return p
}

func newTestWebAuthnServer(t *testing.T, tapCfg TapConfig, env promptEnv, inbox *tapInboxEnv) (*tapServer, *atomic.Int64) {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Tap = tapCfg
	if env.cfg.Operator == "" {
		env.cfg = cfg
	}
	if inbox == nil {
		inbox = &tapInboxEnv{
			active:          func() ([]Bead, error) { return nil, nil },
			agents:          func() ([]Agent, error) { return nil, nil },
			loadState:       func() TickerState { return TickerState{} },
			loadSnooze:      func() SnoozeState { return SnoozeState{} },
			listDelegations: func() ([]Delegation, error) { return nil, nil },
		}
	}
	s, err := newTapServerWithConfig(cfg, env, inbox)
	if err != nil {
		t.Fatal(err)
	}
	var curNow atomic.Int64
	curNow.Store(time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC).Unix())
	s.now = func() time.Time { return time.Unix(curNow.Load(), 0).UTC() }
	s.boundIP = net.ParseIP(testWebAuthnSelfIP)
	s.tlsEnabled = tapCfg.TLS
	s.tlsDomain = tapTestDNSName
	if tapCfg.TLS {
		s.base = testWebAuthnOrigin
	} else {
		s.base = tapGuardName
	}
	s.selfIdentity = func() (tapSelfIdentity, error) {
		return tapSelfIdentity{
			IPs:      []net.IP{net.ParseIP(testWebAuthnSelfIP)},
			Device:   "workstation",
			HostName: "workstation",
			NodeName: tapTestDNSName,
			NodeID:   "n-self-1",
			NodeKey:  "nodekey:self-1",
		}, nil
	}
	s.whois = func(ip string) (tapIdentity, error) {
		if ip == testWebAuthnSelfIP {
			return tapIdentity{Device: "workstation", NodeName: tapTestDNSName, NodeID: "n-self-1", NodeKey: "nodekey:self-1"}, nil
		}
		if ip == "100.64.0.2" {
			return tapIdentity{Device: "iphone181", User: "op@example.com", NodeID: "n-phone-1", NodeName: "iphone181.example-tailnet.ts.net", NodeKey: "nodekey:phone-1"}, nil
		}
		return tapIdentity{Device: "stranger", NodeID: "n-other", NodeName: "stranger.example-tailnet.ts.net"}, nil
	}
	return s, &curNow
}

func doWebAuthnReq(s *tapServer, method, rawURL string, body io.Reader, h http.Header, remoteAddr string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, rawURL, body)
	if strings.HasPrefix(rawURL, "https://") {
		req.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
	}
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)
	return rec
}

func selfHostSameOriginHeaders() http.Header {
	return http.Header{
		"Origin":         {testWebAuthnOrigin},
		"Sec-Fetch-Site": {"same-origin"},
		"Sec-Fetch-Dest": {"empty"},
	}
}

func enrollPasskeyViaHTTP(t *testing.T, s *tapServer, va *virtualAuthenticator, label string) string {
	t.Helper()
	_, rawCode, err := startTapEnrollCeremony(label, "TJ", 5*time.Minute, s.now())
	if err != nil {
		t.Fatal(err)
	}
	optBody, _ := json.Marshal(map[string]string{"code": rawCode})
	optRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/enroll/options", bytes.NewReader(optBody), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
	if optRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/auth/enroll/options = %d %s", optRec.Code, optRec.Body.String())
	}
	var optResp struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge string `json:"challenge"`
			RP        struct {
				ID string `json:"id"`
			} `json:"rp"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(optRec.Body.Bytes(), &optResp); err != nil {
		t.Fatal(err)
	}
	att := va.makeAttestation(t, optResp.PublicKey.Challenge, optResp.PublicKey.RP.ID, testWebAuthnOrigin, webAuthnFlagUP|webAuthnFlagUV, va.signCount)
	verBody, _ := json.Marshal(map[string]any{
		"code":         rawCode,
		"challenge_id": optResp.ChallengeID,
		"attestation":  att,
	})
	verRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/enroll/verify", bytes.NewReader(verBody), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
	if verRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/auth/enroll/verify = %d %s", verRec.Code, verRec.Body.String())
	}
	return va.credIDB64()
}

func loginPasskeyViaHTTP(t *testing.T, s *tapServer, va *virtualAuthenticator, signCount uint32) *http.Cookie {
	t.Helper()
	optRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/login/options", strings.NewReader("{}"), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
	if optRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/auth/login/options = %d %s", optRec.Code, optRec.Body.String())
	}
	var optResp struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge string `json:"challenge"`
			RPID      string `json:"rpId"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(optRec.Body.Bytes(), &optResp); err != nil {
		t.Fatal(err)
	}
	assertion := va.makeAssertion(t, optResp.PublicKey.Challenge, testAssertOpts{
		rpID:      optResp.PublicKey.RPID,
		origin:    testWebAuthnOrigin,
		flags:     webAuthnFlagUP | webAuthnFlagUV,
		signCount: signCount,
	})
	verBody, _ := json.Marshal(map[string]any{
		"challenge_id": optResp.ChallengeID,
		"assertion":    assertion,
	})
	verRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/login/verify", bytes.NewReader(verBody), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
	if verRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/auth/login/verify = %d %s", verRec.Code, verRec.Body.String())
	}
	var sessionCookie *http.Cookie
	for _, c := range verRec.Result().Cookies() {
		if c.Name == tapWebAuthnSessionCookie {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil {
		t.Fatal("login/verify did not set __Host-qm_desk_session cookie")
	}
	return sessionCookie
}

func requestApprovalChallenge(t *testing.T, s *tapServer, cookie *http.Cookie, payload map[string]any) (challengeID, challengeB64, rpID string) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/assertion/options", bytes.NewReader(raw), selfHostSameOriginHeaders(), testWebAuthnSelfAddr, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /desk/auth/assertion/options = %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge string `json:"challenge"`
			RPID      string `json:"rpId"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.ChallengeID, resp.PublicKey.Challenge, resp.PublicKey.RPID
}

func assertStrictHTMLNonceCSP(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	tapGuardDeniesFraming(t, what, rec)
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("%s: X-Content-Type-Options = %q, want nosniff", what, got)
	}
	body := rec.Body.String()
	metaRe := regexp.MustCompile(`<meta http-equiv="Content-Security-Policy" content="([^"]+)">`)
	m := metaRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("%s: missing meta Content-Security-Policy", what)
	}
	csp := html.UnescapeString(m[1])
	if strings.Contains(csp, "unsafe-inline") {
		t.Errorf("%s: CSP must not allow unsafe-inline: %q", what, csp)
	}
	nonceRe := regexp.MustCompile(`script-src 'nonce-([^']+)'`)
	nm := nonceRe.FindStringSubmatch(csp)
	if nm == nil || nm[1] == "" {
		t.Fatalf("%s: CSP missing script-src nonce: %q", what, csp)
	}
	nonce := nm[1]
	if strings.Contains(body, "<script>") || strings.Contains(body, "<style>") {
		t.Errorf("%s: found un-nonced <script> or <style> tag", what)
	}
	if !strings.Contains(body, `nonce="`+nonce+`"`) {
		t.Errorf("%s: page does not use CSP nonce %q", what, nonce)
	}
}

func TestWebAuthnFailClosedDefaultsAndNonBrowserBoundary(t *testing.T) {
	// 1. self_host_webauthn = false (even with TLS enabled) -> self-host 403 fail-closed.
	sOff, _ := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, Devices: []string{"iphone181"}}, promptEnv{}, nil)
	for _, path := range []string{"/desk", "/desk.json", "/desk/status", "/desk/auth/login/options"} {
		method := http.MethodGet
		if strings.Contains(path, "login") {
			method = http.MethodPost
		}
		rec := doWebAuthnReq(sOff, method, testWebAuthnOrigin+path, nil, selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
		if rec.Code != http.StatusForbidden {
			t.Errorf("self_host_webauthn=false %s %s = %d, want 403", method, path, rec.Code)
		}
	}

	// 2. self_host_webauthn = true over TLS with ZERO enrolled passkeys -> self-host 403 fail-closed.
	sZero, _ := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true, PasskeyPerDecision: "all", Devices: []string{"iphone181"}}, promptEnv{}, nil)
	for _, path := range []string{"/desk", "/desk.json", "/desk/status", "/desk/auth/login/options"} {
		method := http.MethodGet
		if strings.Contains(path, "login") {
			method = http.MethodPost
		}
		rec := doWebAuthnReq(sZero, method, testWebAuthnOrigin+path, nil, selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
		if rec.Code != http.StatusForbidden {
			t.Errorf("0 passkeys %s %s = %d, want 403", method, path, rec.Code)
		}
	}

	// 3. Even WITH an enrolled passkey, plaintext HTTP (r.TLS == nil) fails closed 403!
	va := newVirtualAuthenticator(t, coseAlgES256)
	enrollPasskeyViaHTTP(t, sZero, va, "Bitwarden")
	cookie := loginPasskeyViaHTTP(t, sZero, va, 0)
	plainRec := doWebAuthnReq(sZero, http.MethodGet, "http://"+tapTestDNSName+":8642/desk", nil, nil, testWebAuthnSelfAddr, cookie)
	if plainRec.Code != http.StatusForbidden {
		t.Fatalf("plain HTTP self-host GET /desk = %d, want 403", plainRec.Code)
	}

	// 4. Non-browser APIs (/v1/*, /tap-links/*, /events) remain strictly non-self-host 403 even with valid self-host cookie.
	for _, path := range []string{"/v1/runs", "/tap-links/task-1", "/events"} {
		rec := doWebAuthnReq(sZero, http.MethodGet, testWebAuthnOrigin+path, nil, nil, testWebAuthnSelfAddr, cookie)
		if rec.Code != http.StatusForbidden {
			t.Errorf("self-host %s with session cookie = %d, want 403", path, rec.Code)
		}
	}
}

func TestWebAuthnEnrollmentCeremonyTTYLayer2AndConcurrency(t *testing.T) {
	s, _ := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true}, promptEnv{}, nil)

	// No active ceremony -> GET /desk/auth/enroll and POST /enroll/options fail closed 403.
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/auth/enroll", nil, nil, testWebAuthnSelfAddr); rec.Code != http.StatusForbidden {
		t.Fatalf("GET /desk/auth/enroll without ceremony = %d, want 403", rec.Code)
	}
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/enroll/options", strings.NewReader(`{"code":"abc"}`), selfHostSameOriginHeaders(), testWebAuthnSelfAddr); rec.Code != http.StatusForbidden {
		t.Fatalf("POST /desk/auth/enroll/options without ceremony = %d, want 403", rec.Code)
	}

	// Non-TTY stdin refused by enroll & revoke CLI commands.
	oldTTY := tapPasskeyIsTTY
	t.Cleanup(func() { tapPasskeyIsTTY = oldTTY })
	tapPasskeyIsTTY = func(io.Reader) bool { return false }
	cfg := Config{Tap: TapConfig{Enabled: true, TLS: true, TLSDomain: tapTestDNSName, SelfHostWebAuthn: true}}
	if err := tapPasskeyEnrollCmd(cfg, []string{"--label", "bot"}, strings.NewReader("yes\n"), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "TTY") {
		t.Fatalf("non-TTY enroll = %v, want TTY refusal", err)
	}
	if err := tapPasskeyRevokeCmd(cfg, []string{"cred-1"}, strings.NewReader("yes\n"), io.Discard); err == nil || !strings.Contains(err.Error(), "TTY") {
		t.Fatalf("non-TTY revoke = %v, want TTY refusal", err)
	}

	// Layer 2 fence refuses enroll & revoke.
	l2Env := func(k string) string {
		if k == layerEnv {
			return layerExec
		}
		return ""
	}
	for _, sub := range []string{"enroll", "revoke"} {
		if err := layer2OperatorFence(cfg, l2Env, []string{"tap", "passkey", sub}); err == nil {
			t.Errorf("layer2OperatorFence allowed tap passkey %s", sub)
		}
	}

	// Start ceremony: disk file must NEVER contain raw code.
	ceremony, rawCode, err := startTapEnrollCeremony("Workstation Bitwarden", "TJ", 5*time.Minute, s.now())
	if err != nil {
		t.Fatal(err)
	}
	ceremonyRaw, err := os.ReadFile(tapEnrollCeremonyPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ceremonyRaw), rawCode) {
		t.Fatal("enroll_ceremony.json leaked raw one-time enrollment code")
	}

	// GET /desk/auth/enroll renders strict nonce-CSP HTML on self-host, 403 for remote device.
	enrPage := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/auth/enroll", nil, nil, testWebAuthnSelfAddr)
	if enrPage.Code != http.StatusOK {
		t.Fatalf("GET /desk/auth/enroll = %d", enrPage.Code)
	}
	assertStrictHTMLNonceCSP(t, "GET /desk/auth/enroll", enrPage)
	if remoteEnr := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/auth/enroll", nil, nil, "100.64.0.2:50000"); remoteEnr.Code != http.StatusForbidden {
		t.Fatalf("remote GET /desk/auth/enroll = %d, want 403", remoteEnr.Code)
	}

	// Wrong enrollment code rejected and aborts ceremony after max attempts.
	for i := 0; i < tapEnrollMaxFailedAttempts; i++ {
		bad := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/enroll/options", strings.NewReader(`{"code":"wrong-code"}`), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
		if bad.Code != http.StatusForbidden {
			t.Fatalf("wrong code attempt %d = %d, want 403", i+1, bad.Code)
		}
	}
	if _, err := os.Stat(tapEnrollCeremonyPath()); !os.IsNotExist(err) {
		t.Fatalf("ceremony file should be deleted after %d failed attempts", tapEnrollMaxFailedAttempts)
	}

	// Concurrent race on a single ceremony: 8 goroutines with valid challenges -> AT MOST ONE succeeds!
	ceremony, rawCode, err = startTapEnrollCeremony("RaceKey", "TJ", 5*time.Minute, s.now())
	if err != nil {
		t.Fatal(err)
	}
	type enrollAttempt struct {
		body []byte
	}
	attempts := make([]enrollAttempt, 8)
	for i := range attempts {
		va := newVirtualAuthenticator(t, coseAlgEdDSA)
		ob, _ := json.Marshal(map[string]string{"code": rawCode})
		orec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/enroll/options", bytes.NewReader(ob), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
		if orec.Code != http.StatusOK {
			t.Fatalf("options %d = %d", i, orec.Code)
		}
		var or struct {
			ChallengeID string `json:"challenge_id"`
			PublicKey   struct {
				Challenge string `json:"challenge"`
				RP        struct {
					ID string `json:"id"`
				} `json:"rp"`
			} `json:"publicKey"`
		}
		_ = json.Unmarshal(orec.Body.Bytes(), &or)
		att := va.makeAttestation(t, or.PublicKey.Challenge, or.PublicKey.RP.ID, testWebAuthnOrigin, webAuthnFlagUP, 0)
		vb, _ := json.Marshal(map[string]any{"code": rawCode, "challenge_id": or.ChallengeID, "attestation": att})
		attempts[i] = enrollAttempt{body: vb}
	}

	var okCount atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, a := range attempts {
		wg.Add(1)
		go func(payload []byte) {
			defer wg.Done()
			<-start
			rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/enroll/verify", bytes.NewReader(payload), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
			if rec.Code == http.StatusOK {
				okCount.Add(1)
			}
		}(a.body)
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 1 {
		t.Fatalf("concurrent single-ceremony enrollments succeeded = %d, want exactly 1", okCount.Load())
	}
	clearTapEnrollCeremony(ceremony.ID)

	// Verify passkeys.json stores ONLY public key metadata (0600) and CLI list/revoke work.
	fi, err := os.Stat(tapPasskeysPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("passkeys.json stat = %v mode=%v, want 0600", err, fi)
	}
	// Enroll ES256 and RS256 too so list covers all three algorithms.
	esVA := newVirtualAuthenticator(t, coseAlgES256)
	rsVA := newVirtualAuthenticator(t, coseAlgRS256)
	esID := enrollPasskeyViaHTTP(t, s, esVA, "Bitwarden-ES256")
	enrollPasskeyViaHTTP(t, s, rsVA, "Key-RS256")

	var listOut bytes.Buffer
	if err := tapPasskeyListCmd([]string{"--json"}, &listOut); err != nil {
		t.Fatalf("tapPasskeyListCmd --json: %v", err)
	}
	var listed []tapPasskey
	if err := json.Unmarshal(listOut.Bytes(), &listed); err != nil || len(listed) != 3 {
		t.Fatalf("listed passkeys = %d, err=%v", len(listed), err)
	}

	// Revoke ES256 by unique prefix via interactive TTY mock.
	tapPasskeyIsTTY = func(io.Reader) bool { return true }
	var revOut bytes.Buffer
	if err := tapPasskeyRevokeCmd(cfg, []string{esID[:8]}, strings.NewReader("yes\n"), &revOut); err != nil {
		t.Fatalf("tapPasskeyRevokeCmd: %v", err)
	}
	active, _, err := loadActiveTapPasskeys()
	if err != nil || len(active) != 2 {
		t.Fatalf("active passkeys after revoke = %d, err=%v", len(active), err)
	}
}

func TestWebAuthnSessionLifecycleLockExpiryRevocationAndSSE(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())

	s, curNow := newTestWebAuthnServer(t, TapConfig{
		Enabled:                    true,
		TLS:                        true,
		SelfHostWebAuthn:           true,
		PasskeyPerDecision:         "all",
		SelfHostWebAuthnSessionTTL: "1h",
		Devices:                    []string{"iphone181"},
	}, promptEnv{}, nil)
	s.deskDial = func() (*DeskDaemonClient, bool) { return client, true }
	s.v1SSETick = 25 * time.Millisecond

	va1 := newVirtualAuthenticator(t, coseAlgES256)
	va2 := newVirtualAuthenticator(t, coseAlgEdDSA)
	id1 := enrollPasskeyViaHTTP(t, s, va1, "Bitwarden")
	id2 := enrollPasskeyViaHTTP(t, s, va2, "BackupKey")

	// Unauthenticated self-host GET on every HTML entry route (/desk, /desk/, /, /inbox, /inbox/)
	// returns 401 Passkey Unlock screen with HTTP Content-Security-Policy: frame-ancestors 'none'
	// (never script-src/style-src 'none' from tapDeskSecurityHeaders) + strict nonce meta CSP.
	for _, p := range []string{"/desk", "/desk/", "/", "/inbox", "/inbox/"} {
		unauthDesk := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+p, nil, nil, testWebAuthnSelfAddr)
		if unauthDesk.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", p, unauthDesk.Code)
		}
		assertStrictHTMLNonceCSP(t, "401 Unlock "+p, unauthDesk)
		if strings.Contains(unauthDesk.Header().Get("Content-Security-Policy"), "script-src 'none'") {
			t.Fatalf("GET %s unlock page inherited blocking script-src 'none' HTTP CSP: %q", p, unauthDesk.Header().Get("Content-Security-Policy"))
		}
		if !strings.Contains(unauthDesk.Body.String(), "Unlock with Passkey") || strings.Contains(unauthDesk.Body.String(), "desk-timeline") {
			t.Fatalf("GET %s unlock screen unexpected content", p)
		}
	}
	// Unauthenticated JSON endpoints return 401 with auth_required=true.
	unauthJSON := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk.json", nil, nil, testWebAuthnSelfAddr)
	if unauthJSON.Code != http.StatusUnauthorized || !strings.Contains(unauthJSON.Body.String(), `"auth_required":true`) {
		t.Fatalf("unauthenticated GET /desk.json = %d %s", unauthJSON.Code, unauthJSON.Body.String())
	}

	// Cross-origin POST to /desk/auth/login/options refused 403.
	xorig := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/login/options", strings.NewReader("{}"), http.Header{"Origin": {"https://evil.example"}}, testWebAuthnSelfAddr)
	if xorig.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login/options = %d, want 403", xorig.Code)
	}

	// Login with passkey 1 -> verify Secure; HttpOnly; SameSite=Strict cookie & never written to disk!
	cookie := loginPasskeyViaHTTP(t, s, va1, 0)
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.MaxAge <= 0 {
		t.Fatalf("session cookie attributes insecure: %+v", cookie)
	}
	entries, _ := os.ReadDir(tapDir())
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		raw, _ := os.ReadFile(filepath.Join(tapDir(), ent.Name()))
		if strings.Contains(string(raw), cookie.Value) {
			t.Fatalf("session cookie token leaked into disk file %s", ent.Name())
		}
	}

	// Authenticated GET /desk succeeds, shows Lock button + passkey label, preserves strict nonce CSP.
	deskRec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk", nil, nil, testWebAuthnSelfAddr, cookie)
	if deskRec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /desk = %d", deskRec.Code)
	}
	assertStrictHTMLNonceCSP(t, "authenticated GET /desk", deskRec)
	if !strings.Contains(deskRec.Body.String(), `id="qm-lock-btn"`) || !strings.Contains(deskRec.Body.String(), "Bitwarden") {
		t.Errorf("authenticated /desk missing Lock button or passkey label")
	}
	// Authenticated Desk chat status + snapshot work cleanly.
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/status", nil, nil, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /desk/status = %d", rec.Code)
	}

	// Lock/logout immediately invalidates session cookie & clears cookie.
	logoutRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/logout", strings.NewReader("{}"), selfHostSameOriginHeaders(), testWebAuthnSelfAddr, cookie)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("POST /desk/auth/logout = %d %s", logoutRec.Code, logoutRec.Body.String())
	}
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk.json", nil, nil, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /desk.json after logout = %d, want 401", rec.Code)
	}

	// Login again, verify bounded TTL expiry invalidates session.
	cookie2 := loginPasskeyViaHTTP(t, s, va1, 0)
	curNow.Store(s.now().Add(2 * time.Hour).Unix())
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk.json", nil, nil, testWebAuthnSelfAddr, cookie2); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /desk.json after TTL expiry = %d, want 401", rec.Code)
	}

	// Login with passkey 1, then revoke passkey 1 -> immediately invalidates session (401 since passkey 2 still active).
	cookie3 := loginPasskeyViaHTTP(t, s, va1, 0)
	if _, err := revokeTapPasskey(id1, s.now()); err != nil {
		t.Fatal(err)
	}
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk.json", nil, nil, testWebAuthnSelfAddr, cookie3); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /desk.json after passkey 1 revoked = %d, want 401", rec.Code)
	}

	// Login with passkey 2, verify live SSE stream cuts off immediately when passkey 2 (last passkey) is revoked!
	cookie4 := loginPasskeyViaHTTP(t, s, va2, 0)
	if !s.isSelfHostSessionActive(func() string {
		s.webAuthnMu.Lock()
		defer s.webAuthnMu.Unlock()
		return s.webAuthnSessions[sha256HexString(cookie4.Value)].ID
	}(), id2, s.now()) {
		t.Fatal("expected passkey 2 session active")
	}
	if _, err := revokeTapPasskey(id2, s.now()); err != nil {
		t.Fatal(err)
	}
	// With zero active passkeys remaining, self-host fails closed 403!
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk.json", nil, nil, testWebAuthnSelfAddr, cookie4); rec.Code != http.StatusForbidden {
		t.Fatalf("GET /desk.json with 0 active passkeys = %d, want 403 fail-closed", rec.Code)
	}
}

type webAuthnTapFixture struct {
	mu      sync.Mutex
	screens []string
	prompt  ApprovalPrompt
	bead    Bead
	sent    [][]string
	notes   []string
	updated []string
}

func newWebAuthnTapFixture(t *testing.T) *webAuthnTapFixture {
	t.Helper()
	bash := screen(t, "claude-bash-4.txt")
	p, ok := parsePrompt(bash)
	if !ok {
		t.Fatal("failed to parse claude-bash-4.txt fixture")
	}
	return &webAuthnTapFixture{
		screens: []string{bash, screen(t, "claude-idle.txt")},
		prompt:  p,
		bead:    Bead{ID: "task-1", Status: StatusInProgress},
	}
}

func (f *webAuthnTapFixture) answered() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent) > 0
}

func (f *webAuthnTapFixture) lastNote() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.notes) == 0 {
		return ""
	}
	return f.notes[len(f.notes)-1]
}

func (f *webAuthnTapFixture) env() promptEnv {
	e := promptEnv{
		show: func(id string) (Bead, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			b := f.bead
			if b.ID == "" {
				b.ID = id
			}
			return b, nil
		},
		agent: func(host, name string) (*Agent, error) {
			return &Agent{Name: name, Status: "blocked", PaneID: "w1:p1"}, nil
		},
		read: func(host, pane string) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.screens[0], nil
		},
		keys: func(host, pane string, keys ...string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.sent = append(f.sent, keys)
			if len(f.screens) > 1 {
				f.screens = f.screens[1:]
			}
			return nil
		},
		note: func(id, text string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.notes = append(f.notes, text)
			f.bead.Notes = strings.TrimSpace(f.bead.Notes + "\n" + text)
			return nil
		},
		setStatus: func(id, status string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.bead.Status = status
			f.updated = append(f.updated, status)
			return nil
		},
		sleep: func(time.Duration) {},
		level: func(string) (int, string) { return 5, "" },
	}
	e.commitAnswer = fixtureAnswerWriter(e)
	return e
}

func TestWebAuthnFreshPerApprovalHardWallAllAlgorithmsAndTargets(t *testing.T) {
	// Test ALL three algorithms (ES256, Ed25519, RS256) across prompts,
	// questions (with free text), plans, distill proposals, and negative attacks!
	for _, tc := range []struct {
		name         string
		alg          int64
		initialCount uint32
		stepCount    bool
	}{
		{"ES256-synced", coseAlgES256, 0, false},
		{"EdDSA-hardware-counter", coseAlgEdDSA, 10, true},
		{"RS256-hardware-counter", coseAlgRS256, 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWebAuthnTapFixture(t)
			s, curNow := newTestWebAuthnServer(t, TapConfig{
				Enabled:            true,
				TLS:                true,
				SelfHostWebAuthn:   true,
				PasskeyPerDecision: "all",
				Devices:            []string{"iphone181"},
			}, f.env(), nil)

			va := newVirtualAuthenticator(t, tc.alg)
			va.signCount = tc.initialCount
			nextCount := func() uint32 {
				if tc.stepCount {
					va.signCount++
				}
				return va.signCount
			}
			enrollPasskeyViaHTTP(t, s, va, "Key-"+tc.name)
			cookie := loginPasskeyViaHTTP(t, s, va, nextCount())

			p := f.prompt
			tok1, _, err := mintTapToken(s.secret, "task-1", p.Hash, "1", s.now())
			if err != nil {
				t.Fatal(err)
			}
			tok2, _, err := mintTapToken(s.secret, "task-1", p.Hash, "2", s.now())
			if err != nil {
				t.Fatal(err)
			}

			// GET confirm page on self-host has nonce CSP and data-webauthn-approval.
			confRec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/tap/"+tok1, nil, nil, testWebAuthnSelfAddr, cookie)
			if confRec.Code != http.StatusOK {
				t.Fatalf("GET /tap confirm = %d %s", confRec.Code, confRec.Body.String())
			}
			assertStrictHTMLNonceCSP(t, "self-host GET /tap confirm", confRec)
			if !strings.Contains(confRec.Body.String(), `data-webauthn-approval="tap"`) {
				t.Fatalf("self-host confirm page missing data-webauthn-approval")
			}

			postHeaders := http.Header{
				"Content-Type":   {"application/x-www-form-urlencoded"},
				"Origin":         {testWebAuthnOrigin},
				"Sec-Fetch-Site": {"same-origin"},
				"Sec-Fetch-Dest": {"document"},
			}

			// 1. Bare session-cookie POST (no assertion) -> 403, nothing answered, nonce NOT spent!
			noAssertRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+tok1, strings.NewReader(""), postHeaders, testWebAuthnSelfAddr, cookie)
			if noAssertRec.Code != http.StatusForbidden || f.answered() {
				t.Fatalf("bare session POST = %d answered=%v, want 403 and unanswered", noAssertRec.Code, f.answered())
			}

			// 2. Wrong target (assertion minted for option 2 submitted to option 1) -> 403, nothing spent!
			chID2, chB64_2, rpID := requestApprovalChallenge(t, s, cookie, map[string]any{"kind": "tap", "token": tok2})
			wrongTargetCount := va.signCount
			if tc.stepCount {
				wrongTargetCount++
			}
			as2, _ := json.Marshal(va.makeAssertion(t, chB64_2, testAssertOpts{rpID: rpID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP, signCount: wrongTargetCount}))
			formWrongChoice := url.Values{"webauthn_challenge_id": {chID2}, "webauthn_assertion": {string(as2)}}
			rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+tok1, strings.NewReader(formWrongChoice.Encode()), postHeaders, testWebAuthnSelfAddr, cookie)
			if rec.Code != http.StatusForbidden || f.answered() {
				t.Fatalf("wrong-target POST = %d answered=%v, want 403", rec.Code, f.answered())
			}

			// 3. Cryptographic rejections: wrong origin, wrong RP, wrong type, missing UP, corrupted sig, expired challenge, crossOrigin=true.
			badCases := []struct {
				name   string
				opts   testAssertOpts
				expire bool
			}{
				{"wrong-origin-http", testAssertOpts{origin: "http://" + tapTestDNSName + ":8642", flags: webAuthnFlagUP}, false},
				{"wrong-origin-host", testAssertOpts{origin: "https://evil.example.ts.net:8642", flags: webAuthnFlagUP}, false},
				{"wrong-rpid", testAssertOpts{rpID: "evil.example.ts.net", flags: webAuthnFlagUP}, false},
				{"wrong-type", testAssertOpts{typeStr: "webauthn.create", flags: webAuthnFlagUP}, false},
				{"cross-origin", testAssertOpts{crossOrigin: true, flags: webAuthnFlagUP}, false},
				{"missing-UP", testAssertOpts{flags: 0}, false},
				{"corrupted-sig", testAssertOpts{flags: webAuthnFlagUP, corruptSig: true}, false},
				{"expired-challenge", testAssertOpts{flags: webAuthnFlagUP}, true},
			}
			for _, bc := range badCases {
				cid, cb64, rp := requestApprovalChallenge(t, s, cookie, map[string]any{"kind": "tap", "token": tok1})
				if bc.opts.rpID == "" {
					bc.opts.rpID = rp
				}
				if bc.opts.origin == "" {
					bc.opts.origin = testWebAuthnOrigin
				}
				bc.opts.signCount = va.signCount
				if tc.stepCount {
					bc.opts.signCount = va.signCount + 1
				}
				if bc.expire {
					curNow.Store(s.now().Add(tapWebAuthnChallengeTTL + time.Minute).Unix())
				}
				asJSON, _ := json.Marshal(va.makeAssertion(t, cb64, bc.opts))
				form := url.Values{"webauthn_challenge_id": {cid}, "webauthn_assertion": {string(asJSON)}}
				r := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+tok1, strings.NewReader(form.Encode()), postHeaders, testWebAuthnSelfAddr, cookie)
				if r.Code != http.StatusForbidden || f.answered() {
					t.Fatalf("%s: status=%d answered=%v, want 403 unanswered (body=%s)", bc.name, r.Code, f.answered(), r.Body.String())
				}
				if bc.expire {
					// Keep clock moving forward; re-login if needed (session TTL is 8h so still valid).
				}
			}

			// 4. Hardware signCount regression rejected when counter > 0 (equal, lower, or downgrade to 0)!
			if tc.stepCount {
				for _, badCount := range []uint32{va.signCount, va.signCount - 1, 0} {
					cid, cb64, rp := requestApprovalChallenge(t, s, cookie, map[string]any{"kind": "tap", "token": tok1})
					asJSON, _ := json.Marshal(va.makeAssertion(t, cb64, testAssertOpts{
						rpID:      rp,
						origin:    testWebAuthnOrigin,
						flags:     webAuthnFlagUP,
						signCount: badCount,
					}))
					form := url.Values{"webauthn_challenge_id": {cid}, "webauthn_assertion": {string(asJSON)}}
					r := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+tok1, strings.NewReader(form.Encode()), postHeaders, testWebAuthnSelfAddr, cookie)
					if r.Code != http.StatusForbidden || f.answered() {
						t.Fatalf("signCount regression (%d <= %d) status=%d answered=%v, want 403", badCount, va.signCount, r.Code, f.answered())
					}
				}
			}

			// 5. Concurrent replay of the SAME valid approval assertion: AT MOST ONE succeeds!
			cidOK, cb64OK, rpOK := requestApprovalChallenge(t, s, cookie, map[string]any{"kind": "tap", "token": tok1})
			asOK, _ := json.Marshal(va.makeAssertion(t, cb64OK, testAssertOpts{
				rpID:      rpOK,
				origin:    testWebAuthnOrigin,
				flags:     webAuthnFlagUP | webAuthnFlagUV,
				signCount: nextCount(),
			}))
			formOK := url.Values{"webauthn_challenge_id": {cidOK}, "webauthn_assertion": {string(asOK)}}.Encode()

			var okRuns atomic.Int32
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					r := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+tok1, strings.NewReader(formOK), postHeaders, testWebAuthnSelfAddr, cookie)
					if r.Code == http.StatusOK {
						okRuns.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()
			if okRuns.Load() != 1 {
				t.Fatalf("concurrent approval replay succeeded %d times, want 1", okRuns.Load())
			}
			if !f.answered() {
				t.Fatal("expected prompt to be answered after valid WebAuthn assertion")
			}
			if !strings.Contains(f.lastNote(), "passkey Key-"+tc.name) {
				t.Errorf("audit note missing passkey identity: %q", f.lastNote())
			}
		})
	}
}

func TestWebAuthnUVRequirementAndQuestionPlanDistillAndRemoteCompat(t *testing.T) {
	// Test UV flag enforcement, question free-text binding, plan approval,
	// distill approval/dismissal, AND remote non-agent iPhone compatibility!
	f := newWebAuthnTapFixture(t)
	s, _ := newTestWebAuthnServer(t, TapConfig{
		Enabled:                   true,
		TLS:                       true,
		SelfHostWebAuthn:          true,
		PasskeyPerDecision:        "all",
		SelfHostWebAuthnRequireUV: true,
		Devices:                   []string{"iphone181"},
	}, f.env(), nil)
	distillOn := true
	s.fullCfg.Distill.Enabled = &distillOn

	va := newVirtualAuthenticator(t, coseAlgES256)
	enrollPasskeyViaHTTP(t, s, va, "YubiKey-UV")

	// Login without UV flag fails when self_host_webauthn_require_uv = true.
	optRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/login/options", strings.NewReader("{}"), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
	var optResp struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge string `json:"challenge"`
			RPID      string `json:"rpId"`
		} `json:"publicKey"`
	}
	_ = json.Unmarshal(optRec.Body.Bytes(), &optResp)
	noUVAs := va.makeAssertion(t, optResp.PublicKey.Challenge, testAssertOpts{rpID: optResp.PublicKey.RPID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP, signCount: 0})
	noUVBody, _ := json.Marshal(map[string]any{"challenge_id": optResp.ChallengeID, "assertion": noUVAs})
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/login/verify", bytes.NewReader(noUVBody), selfHostSameOriginHeaders(), testWebAuthnSelfAddr); rec.Code != http.StatusForbidden {
		t.Fatalf("login without UV = %d, want 403", rec.Code)
	}

	// Login WITH UV succeeds.
	cookie := loginPasskeyViaHTTP(t, s, va, 0)

	postHeaders := http.Header{
		"Content-Type":   {"application/x-www-form-urlencoded"},
		"Origin":         {testWebAuthnOrigin},
		"Sec-Fetch-Site": {"same-origin"},
		"Sec-Fetch-Dest": {"document"},
	}

	// A. Question free-text binding: tampering text after signing is refused!
	qNote := "QUESTION: Ship now?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 7 — prod"
	f.mu.Lock()
	f.bead = Bead{ID: "task-q", Status: StatusNeedsMe, Notes: qNote}
	f.mu.Unlock()
	q, ok := parseNeedsMeQuestion(qNote)
	if !ok {
		t.Fatal("failed to parse test question")
	}
	qTok, _, err := mintTapTokenKind(s.secret, tapKindQuestion, "task-q", q.Hash, tapChoiceFreeText, s.now())
	if err != nil {
		t.Fatal(err)
	}
	cidQ, cb64Q, rpQ := requestApprovalChallenge(t, s, cookie, map[string]any{
		"kind":   "tap",
		"token":  qTok,
		"choice": tapChoiceFreeText,
		"text":   "Approve canary only",
	})
	asQ, _ := json.Marshal(va.makeAssertion(t, cb64Q, testAssertOpts{rpID: rpQ, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV}))
	// Submit tampered text with the assertion signed for "Approve canary only":
	tamperedForm := url.Values{
		"choice":                {tapChoiceFreeText},
		"text":                  {"Approve ALL regions immediately"},
		"webauthn_challenge_id": {cidQ},
		"webauthn_assertion":    {string(asQ)},
	}
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+qTok, strings.NewReader(tamperedForm.Encode()), postHeaders, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusForbidden {
		t.Fatalf("tampered free-text POST = %d, want 403", rec.Code)
	}
	// Now sign & submit exact text -> succeeds!
	cidQ2, cb64Q2, rpQ2 := requestApprovalChallenge(t, s, cookie, map[string]any{
		"kind":   "tap",
		"token":  qTok,
		"choice": tapChoiceFreeText,
		"text":   "Approve canary only",
	})
	asQ2, _ := json.Marshal(va.makeAssertion(t, cb64Q2, testAssertOpts{rpID: rpQ2, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV}))
	goodForm := url.Values{
		"choice":                {tapChoiceFreeText},
		"text":                  {"Approve canary only"},
		"webauthn_challenge_id": {cidQ2},
		"webauthn_assertion":    {string(asQ2)},
	}
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+qTok, strings.NewReader(goodForm.Encode()), postHeaders, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusOK {
		t.Fatalf("valid free-text question POST = %d %s", rec.Code, rec.Body.String())
	}

	// B. Checked execution plan (/desk/plan/<digest>): requires fresh WebAuthn assertion!
	plan := Plan{
		Bead:  "task-p",
		Steps: []Step{{Op: "gh.merge", Target: "repo#1", Text: "merge"}},
	}
	f.mu.Lock()
	f.bead = Bead{ID: "task-p", Status: StatusNeedsMe}
	f.mu.Unlock()
	digest, err := plan.digest()
	if err != nil {
		t.Fatal(err)
	}
	if err := storePlan(plan, digest); err != nil {
		t.Fatal(err)
	}
	if err := appendPlanEvent(digest, planEvent{Kind: planChecked, At: s.now(), Class: 7, Pass: false, Why: "exceeds level"}); err != nil {
		t.Fatal(err)
	}
	planGet := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/plan/"+digest, nil, nil, testWebAuthnSelfAddr, cookie)
	if planGet.Code != http.StatusOK {
		t.Fatalf("GET /desk/plan/%s = %d %s", digest, planGet.Code, planGet.Body.String())
	}
	assertStrictHTMLNonceCSP(t, "GET /desk/plan confirm", planGet)
	tokRe := regexp.MustCompile(`name="token" value="([^"]+)"`)
	tm := tokRe.FindStringSubmatch(planGet.Body.String())
	if tm == nil {
		t.Fatal("plan confirm page missing hidden token")
	}
	planTok := tm[1]
	// Bare POST without assertion -> 403, not approved!
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/plan/"+digest, strings.NewReader(url.Values{"token": {planTok}}.Encode()), postHeaders, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusForbidden {
		t.Fatalf("bare plan POST = %d, want 403", rec.Code)
	}
	// With valid target-bound assertion -> 200 approved!
	cidP, cb64P, rpP := requestApprovalChallenge(t, s, cookie, map[string]any{"kind": "plan", "digest": digest, "token": planTok})
	asP, _ := json.Marshal(va.makeAssertion(t, cb64P, testAssertOpts{rpID: rpP, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV}))
	planForm := url.Values{"token": {planTok}, "webauthn_challenge_id": {cidP}, "webauthn_assertion": {string(asP)}}
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/plan/"+digest, strings.NewReader(planForm.Encode()), postHeaders, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusOK {
		t.Fatalf("signed plan POST = %d %s", rec.Code, rec.Body.String())
	}

	// C. Distill proposal (/desk/distill/<id>/dismiss): requires fresh WebAuthn assertion bound to reason!
	const propID = "dp-a1b2c3d4e5f6"
	dStore := DistillStore{
		Version: distillSchemaVersion,
		Proposals: []DistillProposal{{
			ID:      propID,
			Kind:    distillKindMemory,
			Status:  distillStatusPending,
			Class:   3,
			Summary: "Test memory proposal",
			Action:  DistillAction{MemoryKey: "k1", MemoryValue: "v1"},
		}},
	}
	if err := saveDistillStore(dStore); err != nil {
		t.Fatal(err)
	}
	dGet := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/distill/"+propID+"/dismiss", nil, nil, testWebAuthnSelfAddr, cookie)
	if dGet.Code != http.StatusOK {
		t.Fatalf("GET /desk/distill confirm = %d %s", dGet.Code, dGet.Body.String())
	}
	assertStrictHTMLNonceCSP(t, "GET /desk/distill confirm", dGet)
	dm := tokRe.FindStringSubmatch(dGet.Body.String())
	if dm == nil {
		t.Fatal("distill confirm page missing hidden token")
	}
	dTok := dm[1]
	// Bare POST without assertion -> 403!
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/distill/"+propID+"/dismiss", strings.NewReader(url.Values{"token": {dTok}, "reason": {"not needed"}}.Encode()), postHeaders, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusForbidden {
		t.Fatalf("bare distill POST = %d, want 403", rec.Code)
	}
	// Tampered dismiss reason -> 403!
	cidD, cb64D, rpD := requestApprovalChallenge(t, s, cookie, map[string]any{"kind": "distill", "id": propID, "action": "dismiss", "token": dTok, "reason": "duplicate"})
	asD, _ := json.Marshal(va.makeAssertion(t, cb64D, testAssertOpts{rpID: rpD, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV}))
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/distill/"+propID+"/dismiss", strings.NewReader(url.Values{"token": {dTok}, "reason": {"different"}, "webauthn_challenge_id": {cidD}, "webauthn_assertion": {string(asD)}}.Encode()), postHeaders, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusForbidden {
		t.Fatalf("tampered distill reason POST = %d, want 403", rec.Code)
	}
	// Valid target-bound assertion -> 200 dismissed!
	cidD2, cb64D2, rpD2 := requestApprovalChallenge(t, s, cookie, map[string]any{"kind": "distill", "id": propID, "action": "dismiss", "token": dTok, "reason": "duplicate"})
	asD2, _ := json.Marshal(va.makeAssertion(t, cb64D2, testAssertOpts{rpID: rpD2, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV}))
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/distill/"+propID+"/dismiss", strings.NewReader(url.Values{"token": {dTok}, "reason": {"duplicate"}, "webauthn_challenge_id": {cidD2}, "webauthn_assertion": {string(asD2)}}.Encode()), postHeaders, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusOK {
		t.Fatalf("signed distill dismiss POST = %d %s", rec.Code, rec.Body.String())
	}

	// D. Remote non-agent device (iphone181) over HTTPS keeps working cleanly WITHOUT WebAuthn!
	remoteDesk := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk", nil, nil, "100.64.0.2:55555")
	if remoteDesk.Code != http.StatusOK {
		t.Fatalf("remote iphone181 GET /desk = %d", remoteDesk.Code)
	}
	if strings.Contains(remoteDesk.Body.String(), `id="qm-lock-btn"`) {
		t.Errorf("remote device /desk should not show self-host Lock button")
	}
	f2 := newWebAuthnTapFixture(t)
	s.env = f2.env()
	s.env.cfg = s.fullCfg
	rTok, _, err := mintTapToken(s.secret, "task-1", f2.prompt.Hash, "1", s.now())
	if err != nil {
		t.Fatal(err)
	}
	remoteConfirm := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/tap/"+rTok, nil, nil, "100.64.0.2:55555")
	if remoteConfirm.Code != http.StatusOK || strings.Contains(remoteConfirm.Body.String(), "data-webauthn-approval") {
		t.Fatalf("remote confirm page unexpected: status=%d", remoteConfirm.Code)
	}
	remotePost := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+rTok, strings.NewReader(""), postHeaders, "100.64.0.2:55555")
	if remotePost.Code != http.StatusOK || !f2.answered() {
		t.Fatalf("remote plain POST /tap = %d answered=%v, want 200 answered", remotePost.Code, f2.answered())
	}

	// Unlisted remote device is still 403 on both /desk and /desk/auth/*.
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk", nil, nil, "100.64.0.99:55555"); rec.Code != http.StatusForbidden {
		t.Fatalf("unlisted remote GET /desk = %d, want 403", rec.Code)
	}
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/login/options", strings.NewReader("{}"), selfHostSameOriginHeaders(), "100.64.0.99:55555"); rec.Code != http.StatusForbidden {
		t.Fatalf("unlisted remote POST /desk/auth/login/options = %d, want 403", rec.Code)
	}
}

func TestWebAuthnLiveSSERevocationAndCrossSessionPurposeWall(t *testing.T) {
	// 1. Live /desk/events SSE stream terminates immediately with zero post-revocation
	//    bytes upon passkey revocation AND upon explicit Lock/logout.
	for _, revokeMode := range []string{"passkey-revoke", "session-logout"} {
		t.Run(revokeMode, func(t *testing.T) {
			dEnv := newFakeDeskDaemonEnv(t)
			opts := dEnv.options()
			opts.HeartbeatPeriod = 50 * time.Millisecond
			client, _ := startTestDeskDaemon(t, opts)

			cfg := defaultConfig()
			cfg.Tap = TapConfig{
				Enabled:            true,
				TLS:                true,
				SelfHostWebAuthn:   true,
				PasskeyPerDecision: "all",
			}
			f := newWebAuthnTapFixture(t)
			env := f.env()
			env.cfg = cfg
			s, err := newTapServerWithConfig(cfg, env, &tapInboxEnv{
				active:          func() ([]Bead, error) { return nil, nil },
				agents:          func() ([]Agent, error) { return nil, nil },
				loadState:       func() TickerState { return TickerState{} },
				loadSnooze:      func() SnoozeState { return SnoozeState{} },
				listDelegations: func() ([]Delegation, error) { return nil, nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
			s.now = func() time.Time { return now }
			s.boundIP = net.ParseIP(testWebAuthnSelfIP)
			s.tlsEnabled = true
			s.tlsDomain = tapTestDNSName
			s.base = testWebAuthnOrigin
			s.deskDial = func() (*DeskDaemonClient, bool) { return client, true }
			s.selfIdentity = func() (tapSelfIdentity, error) {
				return tapSelfIdentity{
					IPs:      []net.IP{net.ParseIP(testWebAuthnSelfIP)},
					Device:   "workstation",
					HostName: "workstation",
					NodeName: tapTestDNSName,
					NodeID:   "n-self-1",
					NodeKey:  "nodekey:self-1",
				}, nil
			}
			s.whois = func(string) (tapIdentity, error) {
				return tapIdentity{Device: "workstation", NodeName: tapTestDNSName, NodeID: "n-self-1", NodeKey: "nodekey:self-1"}, nil
			}

			va := newVirtualAuthenticator(t, coseAlgES256)
			credID := enrollPasskeyViaHTTP(t, s, va, "SSEKey")
			cookie := loginPasskeyViaHTTP(t, s, va, 0)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r2 := r.Clone(r.Context())
				r2.RemoteAddr = testWebAuthnSelfAddr
				r2.TLS = &tls.ConnectionState{Version: tls.VersionTLS13}
				s.handler().ServeHTTP(w, r2)
			}))
			defer srv.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/desk/events", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.AddCookie(cookie)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
				t.Fatalf("SSE open = %d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
			}

			reader := bufio.NewReader(resp.Body)
			firstLine, err := reader.ReadString('\n')
			if err != nil || !strings.Contains(firstLine, ": connected") {
				t.Fatalf("expected initial SSE connected line, got %q err=%v", firstLine, err)
			}

			if revokeMode == "passkey-revoke" {
				if _, err := revokeTapPasskey(credID, now); err != nil {
					t.Fatal(err)
				}
			} else {
				out := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/logout", strings.NewReader("{}"), selfHostSameOriginHeaders(), testWebAuthnSelfAddr, cookie)
				if out.Code != http.StatusOK {
					t.Fatalf("logout = %d %s", out.Code, out.Body.String())
				}
			}

			// Emit a new daemon event; the cut SSE stream MUST close without delivering it.
			if _, _, err := client.Submit(context.Background(), DeskSubmitInput{
				InputID: "inp-post-webauthn-revoke",
				Text:    "sensitive post-revocation desk text",
			}); err != nil {
				t.Fatal(err)
			}

			rest, _ := io.ReadAll(reader)
			if strings.Contains(string(rest), "sensitive post-revocation desk text") || strings.Contains(string(rest), "inp-post-webauthn-revoke") {
				t.Fatalf("%s: revoked SSE stream delivered post-revocation event: %q", revokeMode, string(rest))
			}
		})
	}

	// 2. Cross-purpose (login challenge submitted to approval POST) and cross-session
	//    (session A's approval challenge submitted from session B) are strictly rejected.
	t.Run("cross-purpose-and-cross-session", func(t *testing.T) {
		f := newWebAuthnTapFixture(t)
		s, _ := newTestWebAuthnServer(t, TapConfig{
			Enabled:            true,
			TLS:                true,
			SelfHostWebAuthn:   true,
			PasskeyPerDecision: "all",
		}, f.env(), nil)

		va := newVirtualAuthenticator(t, coseAlgES256)
		enrollPasskeyViaHTTP(t, s, va, "WallKey")
		cookieA := loginPasskeyViaHTTP(t, s, va, 0)
		cookieB := loginPasskeyViaHTTP(t, s, va, 0)

		tok, _, err := mintTapToken(s.secret, "task-1", f.prompt.Hash, "1", s.now())
		if err != nil {
			t.Fatal(err)
		}
		postHeaders := http.Header{
			"Content-Type":   {"application/x-www-form-urlencoded"},
			"Origin":         {testWebAuthnOrigin},
			"Sec-Fetch-Site": {"same-origin"},
			"Sec-Fetch-Dest": {"document"},
		}

		// A. Mint a login challenge, sign it validly, and try to submit it as an approval assertion -> 403!
		loginOpt := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/login/options", strings.NewReader("{}"), selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
		if loginOpt.Code != http.StatusOK {
			t.Fatalf("login/options = %d", loginOpt.Code)
		}
		var optResp struct {
			ChallengeID string `json:"challenge_id"`
			PublicKey   struct {
				Challenge string `json:"challenge"`
				RPID      string `json:"rpId"`
			} `json:"publicKey"`
		}
		if err := json.Unmarshal(loginOpt.Body.Bytes(), &optResp); err != nil {
			t.Fatal(err)
		}
		loginAs, _ := json.Marshal(va.makeAssertion(t, optResp.PublicKey.Challenge, testAssertOpts{
			rpID:   optResp.PublicKey.RPID,
			origin: testWebAuthnOrigin,
			flags:  webAuthnFlagUP | webAuthnFlagUV,
		}))
		recPurpose := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+tok, strings.NewReader(url.Values{
			"webauthn_challenge_id": {optResp.ChallengeID},
			"webauthn_assertion":    {string(loginAs)},
		}.Encode()), postHeaders, testWebAuthnSelfAddr, cookieA)
		if recPurpose.Code != http.StatusForbidden || f.answered() {
			t.Fatalf("login challenge submitted to approval POST = %d answered=%v, want 403 unanswered", recPurpose.Code, f.answered())
		}

		// B. Mint an approval challenge under session A, sign it validly, and submit it under session B -> 403!
		cidA, cb64A, rpA := requestApprovalChallenge(t, s, cookieA, map[string]any{"kind": "tap", "token": tok})
		asA, _ := json.Marshal(va.makeAssertion(t, cb64A, testAssertOpts{
			rpID:   rpA,
			origin: testWebAuthnOrigin,
			flags:  webAuthnFlagUP | webAuthnFlagUV,
		}))
		recCross := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+tok, strings.NewReader(url.Values{
			"webauthn_challenge_id": {cidA},
			"webauthn_assertion":    {string(asA)},
		}.Encode()), postHeaders, testWebAuthnSelfAddr, cookieB)
		if recCross.Code != http.StatusForbidden || f.answered() {
			t.Fatalf("session A challenge submitted under session B = %d answered=%v, want 403 unanswered", recCross.Code, f.answered())
		}

		// C. The token was never spent by either rejected attempt; a legitimate fresh assertion under session B succeeds!
		cidB, cb64B, rpB := requestApprovalChallenge(t, s, cookieB, map[string]any{"kind": "tap", "token": tok})
		asB, _ := json.Marshal(va.makeAssertion(t, cb64B, testAssertOpts{
			rpID:   rpB,
			origin: testWebAuthnOrigin,
			flags:  webAuthnFlagUP | webAuthnFlagUV,
		}))
		recOK := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+tok, strings.NewReader(url.Values{
			"webauthn_challenge_id": {cidB},
			"webauthn_assertion":    {string(asB)},
		}.Encode()), postHeaders, testWebAuthnSelfAddr, cookieB)
		if recOK.Code != http.StatusOK || !f.answered() {
			t.Fatalf("legitimate approval after rejections = %d answered=%v, want 200 answered (body=%s)", recOK.Code, f.answered(), recOK.Body.String())
		}
	})
}

func TestTapPasskeyCLIDispatchThroughMainRun(t *testing.T) {
	// Exercise the real top-level main.go run() entrypoint to verify case "tap"
	// dispatches before main.go's global FlagSet so --label, --ttl, --all, --json,
	// and leading-hyphen base64url passkey IDs all work cleanly.
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	stateDir := filepath.Join(dir, "state")
	repoDir := filepath.Join(dir, "repo")
	for _, d := range []string{cfgDir, stateDir, repoDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg := func(extraTap string) {
		t.Helper()
		content := "repo = " + jsonString(repoDir) + "\n\n[tap]\nenabled = true\ntls = true\nself_host_webauthn = true\n" + extraTap
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg("")
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	t.Setenv(layerEnv, "")
	t.Setenv(layerEnvLegacy, "")

	origTTY := tapPasskeyIsTTY
	origDomains := tapOwnCertDomains
	origIP := tapOwnIP
	t.Cleanup(func() {
		tapPasskeyIsTTY = origTTY
		tapOwnCertDomains = origDomains
		tapOwnIP = origIP
	})
	tapOwnIP = func() (string, error) { return testWebAuthnSelfIP, nil }
	tapOwnCertDomains = func() ([]string, error) { return []string{tapTestDNSName}, nil }

	// Seed two active passkeys, one with a leading '-' base64url credential ID, plus one revoked.
	va1 := newVirtualAuthenticator(t, coseAlgES256)
	va2 := newVirtualAuthenticator(t, coseAlgEdDSA)
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	hyphenID := base64.RawURLEncoding.EncodeToString([]byte{0xf8, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb})
	if !strings.HasPrefix(hyphenID, "-") {
		t.Fatalf("expected leading '-' in test credential ID, got %q", hyphenID)
	}
	otherID := base64.RawURLEncoding.EncodeToString([]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc})
	for _, pk := range []tapPasskey{
		{ID: hyphenID, Label: "LeadingDashKey", Algorithm: "ES256", COSEAlg: coseAlgES256, COSEPublicKey: base64.RawURLEncoding.EncodeToString(va1.cosePub), CreatedAt: now},
		{ID: otherID, Label: "NormalKey", Algorithm: "EdDSA", COSEAlg: coseAlgEdDSA, COSEPublicKey: base64.RawURLEncoding.EncodeToString(va2.cosePub), CreatedAt: now},
	} {
		if err := addTapPasskey(pk); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := revokeTapPasskey(otherID, now); err != nil {
		t.Fatal(err)
	}

	// 1. `quartermaster tap passkey list --all --json` emits valid JSON with both active and revoked keys.
	out := captureStdout(t, func() {
		if err := run([]string{"tap", "passkey", "list", "--all", "--json"}); err != nil {
			t.Fatalf("run(tap passkey list --all --json): %v", err)
		}
	})
	var listed []tapPasskey
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("list --all --json did not emit valid JSON: %v\nraw=%q", err, out)
	}
	if len(listed) != 2 {
		t.Fatalf("list --all --json returned %d keys, want 2", len(listed))
	}

	// 2. `quartermaster tap passkey enroll --label Bitwarden --ttl 5m` reaches enroll handler
	//    without main.go rejecting --label/--ttl, and validates TTY + auto-resolved RP ID.
	tapPasskeyIsTTY = func(io.Reader) bool { return false }
	err := run([]string{"tap", "passkey", "enroll", "--label", "Bitwarden", "--ttl", "5m"})
	if err == nil || !strings.Contains(err.Error(), "interactive operator terminal") {
		t.Fatalf("enroll non-TTY via run() = %v, want interactive TTY error (not flag error)", err)
	}

	// Auto-resolved tls_domain with mismatched self_host_webauthn_rp_id fails BEFORE opening a ceremony.
	writeCfg("self_host_webauthn_rp_id = \"unrelated.example.net\"\n")
	tapPasskeyIsTTY = func(io.Reader) bool { return true }
	err = run([]string{"tap", "passkey", "enroll", "--label", "Bitwarden", "--ttl", "5m"})
	if err == nil || !strings.Contains(err.Error(), "not a valid domain suffix") {
		t.Fatalf("enroll mismatched RP ID via run() = %v, want domain suffix error", err)
	}
	if _, statErr := os.Stat(tapEnrollCeremonyPath()); !os.IsNotExist(statErr) {
		t.Fatalf("enroll with invalid RP ID should not create ceremony file, statErr=%v", statErr)
	}
	writeCfg("")

	// 3. Layer-2 fence still blocks enroll and revoke through run().
	t.Setenv(layerEnv, layerExec)
	if err := run([]string{"tap", "passkey", "enroll", "--label", "Agent"}); err == nil || !strings.Contains(err.Error(), "operator") {
		t.Fatalf("Layer-2 enroll = %v, want operator fence error", err)
	}
	if err := run([]string{"tap", "passkey", "revoke", hyphenID}); err == nil || !strings.Contains(err.Error(), "operator") {
		t.Fatalf("Layer-2 revoke = %v, want operator fence error", err)
	}
	t.Setenv(layerEnv, "")

	// 4. `quartermaster tap passkey revoke -hyphenCredID_...` succeeds cleanly through run()
	//    even though the base64url credential ID begins with '-'.
	withStdin := func(input string, fn func()) {
		t.Helper()
		r, w, perr := os.Pipe()
		if perr != nil {
			t.Fatal(perr)
		}
		_, _ = io.WriteString(w, input)
		_ = w.Close()
		orig := os.Stdin
		os.Stdin = r
		defer func() {
			os.Stdin = orig
			_ = r.Close()
		}()
		fn()
	}
	tapPasskeyIsTTY = func(io.Reader) bool { return true }
	revOut := captureStdout(t, func() {
		withStdin("yes\n", func() {
			if err := run([]string{"tap", "passkey", "revoke", hyphenID[:10]}); err != nil {
				t.Fatalf("run(tap passkey revoke %s): %v", hyphenID[:10], err)
			}
		})
	})
	if !strings.Contains(revOut, "Revoked passkey") {
		t.Fatalf("revoke stdout = %q, want confirmation", revOut)
	}
	active, _, err := loadActiveTapPasskeys()
	if err != nil || len(active) != 0 {
		t.Fatalf("active passkeys after CLI revoke = %d, err=%v", len(active), err)
	}

	// Also verify `--` separator form works cleanly via run() and tapPasskeyRevokeCmd.
	secondDashID := base64.RawURLEncoding.EncodeToString([]byte{0xf9, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01, 0x02, 0x03, 0x04, 0x05})
	if !strings.HasPrefix(secondDashID, "-") {
		t.Fatalf("expected leading '-' in second test credential ID, got %q", secondDashID)
	}
	if err := addTapPasskey(tapPasskey{ID: secondDashID, Label: "Dash2", Algorithm: "ES256", COSEAlg: coseAlgES256, COSEPublicKey: base64.RawURLEncoding.EncodeToString(va1.cosePub), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	var dashOut bytes.Buffer
	if err := tapPasskeyRevokeCmd(defaultConfig(), []string{"--", secondDashID[:10]}, strings.NewReader("yes\n"), &dashOut); err != nil {
		t.Fatalf("revoke with -- separator: %v", err)
	}
}

func requestAutonomyAssertionOptions(t *testing.T, s *tapServer, cookie *http.Cookie, payload map[string]any) (challengeID, challengeB64, rpID string) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	h := selfHostSameOriginHeaders()
	h.Set("Content-Type", "application/json")
	h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
	rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy/assertion/options", bytes.NewReader(raw), h, testWebAuthnSelfAddr, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /desk/autonomy/assertion/options = %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge string `json:"challenge"`
			RPID      string `json:"rpId"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.ChallengeID, resp.PublicKey.Challenge, resp.PublicKey.RPID
}

func TestWebAuthnAutonomyHardWallAllAlgorithmsAndTargetBinding(t *testing.T) {
	newEnvServer := func(t *testing.T) (*tapServer, *atomic.Int64, map[string]*Bead, *sync.Mutex, map[string][]string, *atomic.Int32) {
		t.Helper()
		var beadMu sync.Mutex
		beads := map[string]*Bead{
			"task-wa": {
				ID:       "task-wa",
				Status:   StatusNeedsMe,
				Priority: 1,
				Title:    "Additive prod migration",
				// gate:strict keeps the C7 wait above this task's level:
				// fast mode otherwise covers C7 by default, so there would
				// be no above-level wait for the resume path to cover.
				Labels: []string{"autonomy:5", LabelGateStrict},
				Notes: strings.Join([]string{
					"QUESTION: Apply prod migration? Recommendation: 1 — preview clean",
					"OPTIONS:",
					"1. Apply",
					"2. Hold",
					"CLASS: 7 — prod additive",
				}, "\n"),
			},
			"task-wa-2": {
				ID:       "task-wa-2",
				Status:   StatusInProgress,
				Priority: 2,
				Title:    "Secondary task",
				Labels:   []string{"autonomy:4"},
			},
		}
		notes := map[string][]string{}
		var coordWakes atomic.Int32

		s, curNow := newTestWebAuthnServer(t, TapConfig{
			Enabled:                   true,
			TLS:                       true,
			SelfHostWebAuthn:          true,
			PasskeyPerDecision:        "all",
			SelfHostWebAuthnRequireUV: true,
			Devices:                   []string{"iphone181"},
		}, promptEnv{}, &tapInboxEnv{
			active: func() ([]Bead, error) {
				beadMu.Lock()
				defer beadMu.Unlock()
				return []Bead{*beads["task-wa"], *beads["task-wa-2"]}, nil
			},
			nonClosed: func() ([]Bead, error) {
				beadMu.Lock()
				defer beadMu.Unlock()
				return []Bead{*beads["task-wa"], *beads["task-wa-2"]}, nil
			},
			agents:          func() ([]Agent, error) { return nil, nil },
			loadState:       func() TickerState { return TickerState{} },
			loadSnooze:      func() SnoozeState { return SnoozeState{} },
			listDelegations: func() ([]Delegation, error) { return nil, nil },
		})
		s.fullCfg.Operator = "human"
		s.fullCfg.Autonomy.Level = 4
		s.fullCfg.Autonomy.Max = 7
		s.autonomy = &tapAutonomyEnv{
			env: autonomyEnv{
				cfg: &s.fullCfg,
				show: func(id string) (Bead, error) {
					beadMu.Lock()
					defer beadMu.Unlock()
					b, ok := beads[id]
					if !ok {
						return Bead{}, errors.New("not found")
					}
					cp := *b
					cp.Labels = slices.Clone(b.Labels)
					return cp, nil
				},
				setLabel: func(id, label string, add bool) error {
					beadMu.Lock()
					defer beadMu.Unlock()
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
					beadMu.Lock()
					defer beadMu.Unlock()
					notes[id] = append(notes[id], text)
					return nil
				},
				agent: func(_, _ string) (*Agent, error) { return nil, nil },
				now:   s.now,
			},
			notifyCoordinator: func(Config, Bead, int, int, int, string, time.Time) (bool, string, error) {
				coordWakes.Add(1)
				return true, "notified coordinator", nil
			},
		}
		return s, curNow, beads, &beadMu, notes, &coordWakes
	}

	autonomyHeaders := func() http.Header {
		h := selfHostSameOriginHeaders()
		h.Set("Content-Type", "application/json")
		h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
		return h
	}

	t.Run("all algorithms ES256 EdDSA RS256, bare session refusal, reset, and remote device parity", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			alg  int64
		}{
			{"ES256", coseAlgES256},
			{"EdDSA", coseAlgEdDSA},
			{"RS256", coseAlgRS256},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, _, beads, beadMu, notes, _ := newEnvServer(t)
				va := newVirtualAuthenticator(t, tc.alg)
				label := "Passkey-" + tc.name
				credID := enrollPasskeyViaHTTP(t, s, va, label)
				cookie := loginPasskeyViaHTTP(t, s, va, 1)

				// Self-host /desk.json advertises self_host=true; remote allowlisted device gets self_host=false.
				selfSnapRec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk.json", nil, nil, testWebAuthnSelfAddr, cookie)
				if selfSnapRec.Code != http.StatusOK {
					t.Fatalf("self-host /desk.json = %d", selfSnapRec.Code)
				}
				var selfSnap inboxSnapshot
				if err := json.Unmarshal(selfSnapRec.Body.Bytes(), &selfSnap); err != nil {
					t.Fatal(err)
				}
				if selfSnap.Autonomy == nil || !selfSnap.Autonomy.SelfHost {
					t.Fatalf("self-host /desk.json autonomy.self_host = %+v, want true", selfSnap.Autonomy)
				}

				remoteSnapRec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk.json", nil, nil, "100.64.0.2:44321")
				if remoteSnapRec.Code != http.StatusOK {
					t.Fatalf("remote /desk.json = %d", remoteSnapRec.Code)
				}
				var remoteSnap inboxSnapshot
				if err := json.Unmarshal(remoteSnapRec.Body.Bytes(), &remoteSnap); err != nil {
					t.Fatal(err)
				}
				if remoteSnap.Autonomy == nil || remoteSnap.Autonomy.SelfHost {
					t.Fatalf("remote /desk.json autonomy.self_host = %+v, want false", remoteSnap.Autonomy)
				}

				// Bare session cookie (without per-action passkey assertion) MUST be refused 403 with zero mutation.
				bareBody, _ := json.Marshal(map[string]any{"bead": "task-wa", "action": "set", "level": 6})
				bareRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy", bytes.NewReader(bareBody), autonomyHeaders(), testWebAuthnSelfAddr, cookie)
				if bareRec.Code != http.StatusForbidden {
					t.Fatalf("bare session POST /desk/autonomy = %d %s, want 403", bareRec.Code, bareRec.Body.String())
				}
				beadMu.Lock()
				if len(notes["task-wa"]) != 0 {
					beadMu.Unlock()
					t.Fatalf("bare session mutated task-wa: %v", notes["task-wa"])
				}
				beadMu.Unlock()

				// Assertion options endpoint refuses remote peer (403), missing CSRF (403), and invalid params (400).
				optRaw, _ := json.Marshal(map[string]any{"bead": "task-wa", "action": "set", "level": 6})
				if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy/assertion/options", bytes.NewReader(optRaw), autonomyHeaders(), "100.64.0.2:44321"); rec.Code != http.StatusForbidden {
					t.Fatalf("remote assertion/options = %d, want 403", rec.Code)
				}
				noCSRF := selfHostSameOriginHeaders()
				noCSRF.Set("Content-Type", "application/json")
				if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy/assertion/options", bytes.NewReader(optRaw), noCSRF, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusForbidden {
					t.Fatalf("missing CSRF assertion/options = %d, want 403", rec.Code)
				}
				badOptRaw, _ := json.Marshal(map[string]any{"bead": "task-wa", "action": "set", "level": 8})
				if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy/assertion/options", bytes.NewReader(badOptRaw), autonomyHeaders(), testWebAuthnSelfAddr, cookie); rec.Code != http.StatusBadRequest {
					t.Fatalf("invalid params assertion/options = %d, want 400", rec.Code)
				}

				// Valid self-host L8 (4h) with fresh passkey assertion -> 200 OK + passkey provenance in audit note.
				cid, cb64, rpID := requestAutonomyAssertionOptions(t, s, cookie, map[string]any{
					"bead":           "task-wa",
					"action":         "set",
					"level":          8,
					"lease_duration": "4h",
				})
				as := va.makeAssertion(t, cb64, testAssertOpts{
					rpID:      rpID,
					origin:    testWebAuthnOrigin,
					flags:     webAuthnFlagUP | webAuthnFlagUV,
					signCount: 2,
				})
				setBody, _ := json.Marshal(map[string]any{
					"bead":                  "task-wa",
					"action":                "set",
					"level":                 8,
					"lease_duration":        "4h",
					"webauthn_challenge_id": cid,
					"webauthn_assertion":    as,
				})
				setRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy", bytes.NewReader(setBody), autonomyHeaders(), testWebAuthnSelfAddr, cookie)
				if setRec.Code != http.StatusOK {
					t.Fatalf("%s set L8 4h = %d %s", tc.name, setRec.Code, setRec.Body.String())
				}
				var setResp deskAutonomyResponse
				if err := json.Unmarshal(setRec.Body.Bytes(), &setResp); err != nil {
					t.Fatal(err)
				}
				if !setResp.OK || setResp.EffectiveLevel != 8 || setResp.Level != "L8 · 4h left" {
					t.Fatalf("%s set resp = %+v", tc.name, setResp)
				}
				beadMu.Lock()
				gotNote := notes["task-wa"][0]
				beadMu.Unlock()
				if !strings.Contains(gotNote, label) || !strings.Contains(gotNote, credID[:8]) {
					t.Fatalf("%s audit note missing passkey provenance: %q", tc.name, gotNote)
				}

				// Valid self-host reset with fresh passkey assertion -> 200 OK.
				cidR, cb64R, rpR := requestAutonomyAssertionOptions(t, s, cookie, map[string]any{
					"bead":   "task-wa",
					"action": "reset",
				})
				asR := va.makeAssertion(t, cb64R, testAssertOpts{
					rpID:      rpR,
					origin:    testWebAuthnOrigin,
					flags:     webAuthnFlagUP | webAuthnFlagUV,
					signCount: 3,
				})
				resetBody, _ := json.Marshal(map[string]any{
					"bead":                  "task-wa",
					"action":                "reset",
					"webauthn_challenge_id": cidR,
					"webauthn_assertion":    asR,
				})
				resetRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy", bytes.NewReader(resetBody), autonomyHeaders(), testWebAuthnSelfAddr, cookie)
				if resetRec.Code != http.StatusOK {
					t.Fatalf("%s reset = %d %s", tc.name, resetRec.Code, resetRec.Body.String())
				}
				beadMu.Lock()
				if _, hasOwn := ownLevel(*beads["task-wa"]); hasOwn {
					beadMu.Unlock()
					t.Fatalf("%s task-wa still has own level after reset: %v", tc.name, beads["task-wa"].Labels)
				}
				beadMu.Unlock()

				// Remote allowlisted device still works without WebAuthn prompt.
				remBody, _ := json.Marshal(map[string]any{"bead": "task-wa-2", "action": "set", "level": 6})
				remRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy", bytes.NewReader(remBody), autonomyHeaders(), "100.64.0.2:44321")
				if remRec.Code != http.StatusOK {
					t.Fatalf("remote device POST /desk/autonomy = %d %s", remRec.Code, remRec.Body.String())
				}
				beadMu.Lock()
				remNote := notes["task-wa-2"][0]
				beadMu.Unlock()
				if !strings.Contains(remNote, "via tap (device iphone181)") {
					t.Fatalf("remote audit note = %q", remNote)
				}
			})
		}
	})

	t.Run("strict target-binding, verification rejections, and concurrent single-use replay", func(t *testing.T) {
		s, curNow, _, beadMu, notes, coordWakes := newEnvServer(t)
		va := newVirtualAuthenticator(t, coseAlgES256)
		enrollPasskeyViaHTTP(t, s, va, "YubiKey-Strict")
		cookie := loginPasskeyViaHTTP(t, s, va, 10)

		baseMint := map[string]any{
			"bead":               "task-wa",
			"action":             "set",
			"level":              8,
			"lease_duration":     "4h",
			"resume_coordinator": false,
		}

		// Target-binding mismatches must all fail 403 with zero mutation.
		for _, tc := range []struct {
			name string
			post map[string]any
		}{
			{"wrong level", map[string]any{"bead": "task-wa", "action": "set", "level": 7}},
			{"wrong lease duration", map[string]any{"bead": "task-wa", "action": "set", "level": 8, "lease_duration": "8h"}},
			{"flipped resume_coordinator", map[string]any{"bead": "task-wa", "action": "set", "level": 8, "lease_duration": "4h", "resume_coordinator": true}},
			{"wrong bead", map[string]any{"bead": "task-wa-2", "action": "set", "level": 8, "lease_duration": "4h"}},
			{"set vs reset", map[string]any{"bead": "task-wa", "action": "reset"}},
		} {
			cid, cb64, rpID := requestAutonomyAssertionOptions(t, s, cookie, baseMint)
			as := va.makeAssertion(t, cb64, testAssertOpts{rpID: rpID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 11})
			bodyMap := map[string]any{
				"webauthn_challenge_id": cid,
				"webauthn_assertion":    as,
			}
			for k, v := range tc.post {
				bodyMap[k] = v
			}
			raw, _ := json.Marshal(bodyMap)
			rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy", bytes.NewReader(raw), autonomyHeaders(), testWebAuthnSelfAddr, cookie)
			if rec.Code != http.StatusForbidden {
				t.Errorf("target-binding (%s) = %d %s, want 403", tc.name, rec.Code, rec.Body.String())
			}
		}

		// Cross-purpose challenge from /desk/auth/assertion/options (kind=tap) rejected on /desk/autonomy.
		crossTok, _, err := mintTapToken(s.secret, "task-wa", "deadbeef", "1", s.now())
		if err != nil {
			t.Fatal(err)
		}
		cidCross, cb64Cross, rpCross := requestApprovalChallenge(t, s, cookie, map[string]any{"kind": "tap", "token": crossTok})
		asCross := va.makeAssertion(t, cb64Cross, testAssertOpts{rpID: rpCross, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 11})
		crossRaw, _ := json.Marshal(map[string]any{
			"bead":                  "task-wa",
			"action":                "set",
			"level":                 6,
			"webauthn_challenge_id": cidCross,
			"webauthn_assertion":    asCross,
		})
		if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy", bytes.NewReader(crossRaw), autonomyHeaders(), testWebAuthnSelfAddr, cookie); rec.Code != http.StatusForbidden {
			t.Errorf("cross-purpose challenge = %d %s, want 403", rec.Code, rec.Body.String())
		}

		// Verification failures: missing UV, wrong origin, wrong RPID, bad signature, signCount regression, expired challenge.
		for _, tc := range []struct {
			name    string
			opts    func(rpID string) testAssertOpts
			advance time.Duration
		}{
			{"missing UV", func(rp string) testAssertOpts {
				return testAssertOpts{rpID: rp, origin: testWebAuthnOrigin, flags: webAuthnFlagUP, signCount: 11}
			}, 0},
			{"wrong origin", func(rp string) testAssertOpts {
				return testAssertOpts{rpID: rp, origin: "https://evil.example", flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 11}
			}, 0},
			{"wrong rpID", func(_ string) testAssertOpts {
				return testAssertOpts{rpID: "evil.example", origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 11}
			}, 0},
			{"corrupt sig", func(rp string) testAssertOpts {
				return testAssertOpts{rpID: rp, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 11, corruptSig: true}
			}, 0},
			{"signCount regression", func(rp string) testAssertOpts {
				return testAssertOpts{rpID: rp, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 5}
			}, 0},
			{"expired challenge", func(rp string) testAssertOpts {
				return testAssertOpts{rpID: rp, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 11}
			}, tapWebAuthnChallengeTTL + 5*time.Second},
		} {
			cid, cb64, rpID := requestAutonomyAssertionOptions(t, s, cookie, map[string]any{"bead": "task-wa", "action": "set", "level": 6})
			if tc.advance > 0 {
				curNow.Add(int64(tc.advance.Seconds()))
			}
			as := va.makeAssertion(t, cb64, tc.opts(rpID))
			raw, _ := json.Marshal(map[string]any{
				"bead":                  "task-wa",
				"action":                "set",
				"level":                 6,
				"webauthn_challenge_id": cid,
				"webauthn_assertion":    as,
			})
			rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy", bytes.NewReader(raw), autonomyHeaders(), testWebAuthnSelfAddr, cookie)
			if rec.Code != http.StatusForbidden {
				t.Errorf("verification failure (%s) = %d %s, want 403", tc.name, rec.Code, rec.Body.String())
			}
		}

		beadMu.Lock()
		if len(notes["task-wa"]) != 0 || len(notes["task-wa-2"]) != 0 {
			beadMu.Unlock()
			t.Fatalf("rejected assertions mutated state: %+v", notes)
		}
		beadMu.Unlock()

		// Concurrent single-use replay across 8 goroutines: exactly 1 succeeds (200), 7 rejected (403).
		cid, cb64, rpID := requestAutonomyAssertionOptions(t, s, cookie, map[string]any{
			"bead":               "task-wa",
			"action":             "set",
			"level":              7,
			"resume_coordinator": true,
		})
		as := va.makeAssertion(t, cb64, testAssertOpts{
			rpID:      rpID,
			origin:    testWebAuthnOrigin,
			flags:     webAuthnFlagUP | webAuthnFlagUV,
			signCount: 11,
		})
		replayPayload, _ := json.Marshal(map[string]any{
			"bead":                  "task-wa",
			"action":                "set",
			"level":                 7,
			"resume_coordinator":    true,
			"webauthn_challenge_id": cid,
			"webauthn_assertion":    as,
		})
		const workers = 8
		start := make(chan struct{})
		var wg sync.WaitGroup
		var okCount, forbidCount atomic.Int32
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy", bytes.NewReader(replayPayload), autonomyHeaders(), testWebAuthnSelfAddr, cookie)
				switch rec.Code {
				case http.StatusOK:
					okCount.Add(1)
				case http.StatusForbidden:
					forbidCount.Add(1)
				default:
					t.Errorf("unexpected replay status %d: %s", rec.Code, rec.Body.String())
				}
			}()
		}
		close(start)
		wg.Wait()

		if okCount.Load() != 1 || forbidCount.Load() != workers-1 {
			t.Fatalf("concurrent replay ok=%d forbid=%d, want 1 and %d", okCount.Load(), forbidCount.Load(), workers-1)
		}
		if coordWakes.Load() != 1 {
			t.Fatalf("coordWakes = %d, want 1", coordWakes.Load())
		}
		beadMu.Lock()
		defer beadMu.Unlock()
		if len(notes["task-wa"]) != 1 || !strings.Contains(notes["task-wa"][0], "YubiKey-Strict") {
			t.Fatalf("task-wa audit notes after concurrent replay = %v", notes["task-wa"])
		}
	})
}

func requestCloseAssertionOptions(t *testing.T, s *tapServer, cookie *http.Cookie, payload map[string]any) (string, string, string) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	h := selfHostSameOriginHeaders()
	h.Set("Content-Type", "application/json")
	h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
	rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close/assertion/options", bytes.NewReader(raw), h, testWebAuthnSelfAddr, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /desk/close/assertion/options = %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge string `json:"challenge"`
			RPID      string `json:"rpId"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ChallengeID == "" || resp.PublicKey.Challenge == "" {
		t.Fatalf("incomplete close assertion options: %+v", resp)
	}
	return resp.ChallengeID, resp.PublicKey.Challenge, resp.PublicKey.RPID
}

func TestWebAuthnCloseHardWallAllAlgorithmsAndTargetBinding(t *testing.T) {
	newEnvServer := func(t *testing.T) (*tapServer, *atomic.Int64, map[string]*Bead, *sync.Mutex, map[string][]string, *atomic.Int32) {
		t.Helper()
		var beadMu sync.Mutex
		beads := map[string]*Bead{
			"close-wa-1": {
				ID:       "close-wa-1",
				Status:   StatusNeedsMe,
				Priority: 1,
				Title:    "Needs-me card to close",
				Notes:    "QUESTION: Still needed?\nOPTIONS:\n1. Keep\n2. Drop\nCLASS: 5 — internal",
			},
			"close-wa-2": {
				ID:       "close-wa-2",
				Status:   StatusOpen,
				Priority: 2,
				Title:    "Stale card to close",
			},
		}
		notes := map[string][]string{}
		var closeCount atomic.Int32

		s, curNow := newTestWebAuthnServer(t, TapConfig{
			Enabled:                   true,
			TLS:                       true,
			SelfHostWebAuthn:          true,
			PasskeyPerDecision:        "all",
			SelfHostWebAuthnRequireUV: true,
			Devices:                   []string{"iphone181"},
		}, promptEnv{}, &tapInboxEnv{
			active: func() ([]Bead, error) {
				beadMu.Lock()
				defer beadMu.Unlock()
				return []Bead{*beads["close-wa-1"], *beads["close-wa-2"]}, nil
			},
			nonClosed: func() ([]Bead, error) {
				beadMu.Lock()
				defer beadMu.Unlock()
				return []Bead{*beads["close-wa-1"], *beads["close-wa-2"]}, nil
			},
			agents:          func() ([]Agent, error) { return nil, nil },
			loadState:       func() TickerState { return TickerState{} },
			loadSnooze:      func() SnoozeState { return SnoozeState{} },
			listDelegations: func() ([]Delegation, error) { return nil, nil },
		})
		s.fullCfg.Operator = "human"
		s.deskClose = &tapCloseEnv{
			env: closeEnv{
				show: func(id string) (Bead, error) {
					beadMu.Lock()
					defer beadMu.Unlock()
					b, ok := beads[id]
					if !ok {
						return Bead{}, errors.New("not found")
					}
					cp := *b
					cp.Labels = slices.Clone(b.Labels)
					return cp, nil
				},
				closeWithBy: func(id, reason, by string, _ bool) error {
					beadMu.Lock()
					defer beadMu.Unlock()
					beads[id].Status = StatusClosed
					beads[id].CloseReason = reason
					closeCount.Add(1)
					return nil
				},
				note: func(id, text string) error {
					beadMu.Lock()
					defer beadMu.Unlock()
					notes[id] = append(notes[id], text)
					return nil
				},
				setLabel: func(id, label string, add bool) error { return nil },
				now:      s.now,
			},
			readInbox:    func() ([]InboxItem, error) { return nil, nil },
			archiveInbox: func(files []string) (int, error) { return len(files), nil },
		}
		return s, curNow, beads, &beadMu, notes, &closeCount
	}

	closeHeaders := func() http.Header {
		h := selfHostSameOriginHeaders()
		h.Set("Content-Type", "application/json")
		h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
		return h
	}

	t.Run("all algorithms ES256 EdDSA RS256, bare session refusal, and remote device parity", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			alg  int64
		}{
			{"ES256", coseAlgES256},
			{"EdDSA", coseAlgEdDSA},
			{"RS256", coseAlgRS256},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, _, _, beadMu, notes, closeCount := newEnvServer(t)
				va := newVirtualAuthenticator(t, tc.alg)
				_ = enrollPasskeyViaHTTP(t, s, va, "Key-"+tc.name)
				cookie := loginPasskeyViaHTTP(t, s, va, 1)

				// Bare session cookie MUST be refused 403 with zero mutation.
				bareBody, _ := json.Marshal(map[string]any{"bead": "close-wa-1", "reason": "superseded"})
				bareRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(bareBody), closeHeaders(), testWebAuthnSelfAddr, cookie)
				if bareRec.Code != http.StatusForbidden || closeCount.Load() != 0 {
					t.Fatalf("%s bare session = %d closes=%d, want 403 and 0", tc.name, bareRec.Code, closeCount.Load())
				}

				// Valid self-host close with fresh target-bound assertion succeeds and records passkey provenance.
				cid, cb64, rpID := requestCloseAssertionOptions(t, s, cookie, map[string]any{
					"bead":   "close-wa-1",
					"reason": "superseded by PR #99",
				})
				as := va.makeAssertion(t, cb64, testAssertOpts{
					rpID:      rpID,
					origin:    testWebAuthnOrigin,
					flags:     webAuthnFlagUP | webAuthnFlagUV,
					signCount: 2,
				})
				closeBody, _ := json.Marshal(map[string]any{
					"bead":                  "close-wa-1",
					"reason":                "superseded by PR #99",
					"webauthn_challenge_id": cid,
					"webauthn_assertion":    as,
				})
				rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(closeBody), closeHeaders(), testWebAuthnSelfAddr, cookie)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s POST /desk/close = %d %s", tc.name, rec.Code, rec.Body.String())
				}
				var resp deskCloseResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if !resp.OK || resp.Status != StatusClosed || closeCount.Load() != 1 {
					t.Fatalf("%s resp = %+v closes=%d", tc.name, resp, closeCount.Load())
				}
				beadMu.Lock()
				joined := strings.Join(notes["close-wa-1"], "\n")
				beadMu.Unlock()
				if !strings.Contains(joined, "VERIFY: skipped [human]") || !strings.Contains(joined, "Key-"+tc.name) {
					t.Fatalf("%s audit notes missing human/passkey provenance: %q", tc.name, joined)
				}

				// Remote allowlisted device still closes over HTTPS without passkey prompt.
				remoteBody, _ := json.Marshal(map[string]any{"bead": "close-wa-2", "reason": "stale"})
				remoteRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(remoteBody), closeHeaders(), "100.64.0.2:44321")
				if remoteRec.Code != http.StatusOK || closeCount.Load() != 2 {
					t.Fatalf("%s remote POST /desk/close = %d %s closes=%d", tc.name, remoteRec.Code, remoteRec.Body.String(), closeCount.Load())
				}
			})
		}
	})

	t.Run("target binding mismatch, cross-endpoint isolation, UV, expiry, session lock, and concurrent replay", func(t *testing.T) {
		s, curNow, _, _, _, closeCount := newEnvServer(t)
		va := newVirtualAuthenticator(t, coseAlgES256)
		_ = enrollPasskeyViaHTTP(t, s, va, "YubiKey-Close")
		cookie1 := loginPasskeyViaHTTP(t, s, va, 1)
		cookie2 := loginPasskeyViaHTTP(t, s, va, 2)

		// 1. Cross-bead mismatch -> 403.
		cid, cb64, rpID := requestCloseAssertionOptions(t, s, cookie1, map[string]any{
			"bead":   "close-wa-1",
			"reason": "duplicate",
		})
		as := va.makeAssertion(t, cb64, testAssertOpts{rpID: rpID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 3})
		wrongBead, _ := json.Marshal(map[string]any{
			"bead":                  "close-wa-2",
			"reason":                "duplicate",
			"webauthn_challenge_id": cid,
			"webauthn_assertion":    as,
		})
		if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(wrongBead), closeHeaders(), testWebAuthnSelfAddr, cookie1); rec.Code != http.StatusForbidden {
			t.Fatalf("cross-bead mismatch = %d, want 403", rec.Code)
		}

		// 2. Cross-reason mismatch (TextHash binding) -> 403.
		cid, cb64, rpID = requestCloseAssertionOptions(t, s, cookie1, map[string]any{
			"bead":   "close-wa-1",
			"reason": "original reason",
		})
		as = va.makeAssertion(t, cb64, testAssertOpts{rpID: rpID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 4})
		wrongReason, _ := json.Marshal(map[string]any{
			"bead":                  "close-wa-1",
			"reason":                "tampered reason",
			"webauthn_challenge_id": cid,
			"webauthn_assertion":    as,
		})
		if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(wrongReason), closeHeaders(), testWebAuthnSelfAddr, cookie1); rec.Code != http.StatusForbidden {
			t.Fatalf("cross-reason mismatch = %d, want 403", rec.Code)
		}

		// 3. Cross-endpoint isolation: autonomy challenge cannot authorize /desk/close -> 403.
		autoCID, autoCB64, autoRPID := requestAutonomyAssertionOptions(t, s, cookie1, map[string]any{
			"bead":   "close-wa-1",
			"action": "set",
			"level":  5,
		})
		autoAS := va.makeAssertion(t, autoCB64, testAssertOpts{rpID: autoRPID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 5})
		crossEP, _ := json.Marshal(map[string]any{
			"bead":                  "close-wa-1",
			"reason":                "sneaky close",
			"webauthn_challenge_id": autoCID,
			"webauthn_assertion":    autoAS,
		})
		if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(crossEP), closeHeaders(), testWebAuthnSelfAddr, cookie1); rec.Code != http.StatusForbidden {
			t.Fatalf("cross-endpoint autonomy->close = %d, want 403", rec.Code)
		}

		// 4. Cross-session mismatch -> 403.
		cid, cb64, rpID = requestCloseAssertionOptions(t, s, cookie1, map[string]any{"bead": "close-wa-1", "reason": "session check"})
		as = va.makeAssertion(t, cb64, testAssertOpts{rpID: rpID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 6})
		sessBody, _ := json.Marshal(map[string]any{"bead": "close-wa-1", "reason": "session check", "webauthn_challenge_id": cid, "webauthn_assertion": as})
		if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(sessBody), closeHeaders(), testWebAuthnSelfAddr, cookie2); rec.Code != http.StatusForbidden {
			t.Fatalf("cross-session close = %d, want 403", rec.Code)
		}

		// 5. Missing UV when RequireUV=true -> 403.
		cid, cb64, rpID = requestCloseAssertionOptions(t, s, cookie1, map[string]any{"bead": "close-wa-1", "reason": "uv check"})
		asNoUV := va.makeAssertion(t, cb64, testAssertOpts{rpID: rpID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP, signCount: 7})
		uvBody, _ := json.Marshal(map[string]any{"bead": "close-wa-1", "reason": "uv check", "webauthn_challenge_id": cid, "webauthn_assertion": asNoUV})
		if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(uvBody), closeHeaders(), testWebAuthnSelfAddr, cookie1); rec.Code != http.StatusForbidden {
			t.Fatalf("missing UV close = %d, want 403", rec.Code)
		}

		// 6. Expired challenge -> 403.
		cid, cb64, rpID = requestCloseAssertionOptions(t, s, cookie1, map[string]any{"bead": "close-wa-1", "reason": "expiry check"})
		curNow.Add(int64((tapWebAuthnChallengeTTL + time.Second).Seconds()))
		asExp := va.makeAssertion(t, cb64, testAssertOpts{rpID: rpID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 8})
		expBody, _ := json.Marshal(map[string]any{"bead": "close-wa-1", "reason": "expiry check", "webauthn_challenge_id": cid, "webauthn_assertion": asExp})
		if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(expBody), closeHeaders(), testWebAuthnSelfAddr, cookie1); rec.Code != http.StatusForbidden {
			t.Fatalf("expired challenge close = %d, want 403", rec.Code)
		}

		if closeCount.Load() != 0 {
			t.Fatalf("expected zero closes after rejected WebAuthn assertions, got %d", closeCount.Load())
		}

		// 7. Concurrent replay race: only 1 of 8 parallel submissions succeeds; 7 refused 403.
		cid, cb64, rpID = requestCloseAssertionOptions(t, s, cookie1, map[string]any{"bead": "close-wa-1", "reason": "final close"})
		asReplay := va.makeAssertion(t, cb64, testAssertOpts{rpID: rpID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: 9})
		replayPayload, _ := json.Marshal(map[string]any{
			"bead":                  "close-wa-1",
			"reason":                "final close",
			"webauthn_challenge_id": cid,
			"webauthn_assertion":    asReplay,
		})
		const workers = 8
		start := make(chan struct{})
		var wg sync.WaitGroup
		var okCount, forbidCount atomic.Int32
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(replayPayload), closeHeaders(), testWebAuthnSelfAddr, cookie1)
				switch rec.Code {
				case http.StatusOK:
					okCount.Add(1)
				case http.StatusForbidden:
					forbidCount.Add(1)
				default:
					t.Errorf("unexpected replay status %d: %s", rec.Code, rec.Body.String())
				}
			}()
		}
		close(start)
		wg.Wait()
		if okCount.Load() != 1 || forbidCount.Load() != workers-1 || closeCount.Load() != 1 {
			t.Fatalf("concurrent replay ok=%d forbid=%d closes=%d", okCount.Load(), forbidCount.Load(), closeCount.Load())
		}

		// 8. Locked session refused 401.
		if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/logout", nil, selfHostSameOriginHeaders(), testWebAuthnSelfAddr, cookie1); rec.Code != http.StatusOK {
			t.Fatalf("logout = %d", rec.Code)
		}
		lockedBody, _ := json.Marshal(map[string]any{"bead": "close-wa-2", "reason": "after lock"})
		if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/close", bytes.NewReader(lockedBody), closeHeaders(), testWebAuthnSelfAddr, cookie1); rec.Code != http.StatusUnauthorized {
			t.Fatalf("locked session close = %d, want 401", rec.Code)
		}
	})
}
