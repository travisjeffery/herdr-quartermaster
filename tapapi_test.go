package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitconsumer"
)

const (
	testV1HostIPv4      = "100.78.70.17"
	testV1HostIPv6      = "fd7a:115c:a1e0::17"
	testV1HostAddr      = testV1HostIPv4 + ":49152"
	testV1HostAddrV6    = "[" + testV1HostIPv6 + "]:49152"
	testV1HostDevice    = "control-host"
	testV1HostNodeName  = "control-host.example.ts.net"
	testV1HostNodeID    = "n-self-0001"
	testV1HostNodeKey   = "nodekey:self0001"
	testV1PeerAddr      = "100.98.26.119:49152"
	testV1Peer2Addr     = "100.98.26.120:49152"
	testV1PeerDevice    = "handheld-1"
	testV1Peer2Device   = "tablet-2"
	testV1PeerNodeID    = "n-peer-0001"
	testV1PeerNodeKey   = "nodekey:peer0001"
	testV1Peer2NodeID   = "n-peer-0002"
	testV1Peer2NodeKey  = "nodekey:peer0002"
	testV1ServerBaseURL = "http://control-host.example.ts.net:8642"
)

func testV1SelfIdentity() tapSelfIdentity {
	return tapSelfIdentity{
		IPs:      []net.IP{net.ParseIP(testV1HostIPv4), net.ParseIP(testV1HostIPv6)},
		Device:   testV1HostDevice,
		HostName: testV1HostDevice,
		NodeName: testV1HostNodeName,
		NodeID:   testV1HostNodeID,
		NodeKey:  testV1HostNodeKey,
	}
}

func newTestV1Server(t *testing.T, devices []string, inbox *tapInboxEnv) *tapServer {
	t.Helper()
	if devices == nil {
		devices = []string{testV1PeerDevice}
	}
	cfg := Config{
		Operator: "operator",
		Tap: TapConfig{
			Enabled: true,
			Devices: devices,
		},
	}
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, inbox)
	if err != nil {
		t.Fatal(err)
	}
	s.base = testV1ServerBaseURL
	s.boundIP = net.ParseIP(testV1HostIPv4)
	s.selfIdentity = func() (tapSelfIdentity, error) { return testV1SelfIdentity(), nil }
	s.whois = func(ip string) (tapIdentity, error) {
		switch ip {
		case "100.98.26.119":
			return tapIdentity{
				Device:   testV1PeerDevice,
				User:     "alice@example.com",
				NodeID:   testV1PeerNodeID,
				NodeName: testV1PeerDevice + ".example.ts.net",
				NodeKey:  testV1PeerNodeKey,
			}, nil
		case "100.98.26.120":
			return tapIdentity{
				Device:   testV1Peer2Device,
				User:     "alice@example.com",
				NodeID:   testV1Peer2NodeID,
				NodeName: testV1Peer2Device + ".example.ts.net",
				NodeKey:  testV1Peer2NodeKey,
			}, nil
		default:
			return tapIdentity{}, fmt.Errorf("unknown tailnet peer %s", ip)
		}
	}
	s.v1WaitPoll = 15 * time.Millisecond
	s.v1SSETick = 25 * time.Millisecond
	return s
}

func runAfter(t *testing.T, delay time.Duration, fn func()) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(delay)
		fn()
	}()
	t.Cleanup(wg.Wait)
}

func v1Request(s *tapServer, method, target, remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.RemoteAddr = remoteAddr
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, req)
	return rec
}

func decodeV1Error(t *testing.T, rec *httptest.ResponseRecorder) qmpErrorEnvelope {
	t.Helper()
	var env qmpErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	if env.V != qmpVersion || env.Error == nil {
		t.Fatalf("invalid qmp error envelope: %s", rec.Body.String())
	}
	return env
}

func readJournalTexts(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(journalPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec journalRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal journal line %q: %v", line, err)
		}
		out = append(out, rec.Text)
	}
	return out
}

func snapshotDirTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel] = fmt.Sprintf("dir:%o", info.Mode().Perm())
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		out[rel] = fmt.Sprintf("file:%o:%d:%s", info.Mode().Perm(), len(data), hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func copyDirTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
	if err != nil {
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
}

func assertNoForbiddenV1Content(t *testing.T, label, body string) {
	t.Helper()
	lower := strings.ToLower(body)
	for _, needle := range []string{
		"/tap/",
		"confirm_nonce",
		"pending_total",
		"latest_seq",
		"corrupt_count",
		"/home/",
		"/users/",
		"/data/worktrees/",
		"tailscaled.sock",
		"herdr.sock",
		"tap/secret",
		"user:secret@",
		"alice:pw@",
	} {
		if strings.Contains(lower, needle) {
			t.Fatalf("%s leaked forbidden substring %q in body:\n%s", label, needle, body)
		}
	}
}

// ---------------------------------------------------------------------------
// TestTapV1Auth: Mandatory fail-closed auth & self-host exclusion matrix

func TestTapV1Auth(t *testing.T) {
	routes := []struct {
		name    string
		method  string
		path    string
		headers map[string]string
	}{
		{"runs list", http.MethodGet, "/v1/runs", nil},
		{"run get", http.MethodGet, "/v1/runs/" + testGoalParkedCanonical, nil},
		{"run get bad syntax", http.MethodGet, "/v1/runs/dlg-9a1b2c3d4e5f", nil},
		{"events poll", http.MethodGet, "/v1/events", nil},
		{"events sse", http.MethodGet, "/v1/events", map[string]string{"Accept": "text/event-stream"}},
		{"decisions list", http.MethodGet, "/v1/decisions", nil},
		{"decision get", http.MethodGet, "/v1/decisions/dec-0123456789ab", nil},
		{"signals list", http.MethodGet, "/v1/signals", nil},
		{"leases list", http.MethodGet, "/v1/leases", nil},
		{"obligations list", http.MethodGet, "/v1/obligations", nil},
		{"held POST runs", http.MethodPost, "/v1/runs", nil},
		{"held POST cancel", http.MethodPost, "/v1/runs/" + testGoalParkedCanonical + "/cancel", nil},
		{"held POST answer", http.MethodPost, "/v1/decisions/dec-0123456789ab/answer", nil},
		{"unknown v1 route", http.MethodGet, "/v1/unknown", nil},
	}

	type authCase struct {
		name        string
		remoteAddr  string
		headers     map[string]string
		setup       func(t *testing.T, s *tapServer)
		wantWhois   bool
		wantNoWhois bool
	}

	cases := []authCase{
		{
			name:        "non-tailnet LAN source",
			remoteAddr:  "192.168.4.8:49152",
			wantNoWhois: true,
		},
		{
			name:        "non-tailnet public source",
			remoteAddr:  "203.0.113.10:49152",
			wantNoWhois: true,
		},
		{
			name:        "loopback IPv4",
			remoteAddr:  "127.0.0.1:49152",
			wantNoWhois: true,
		},
		{
			name:        "loopback IPv6",
			remoteAddr:  "[::1]:49152",
			wantNoWhois: true,
		},
		{
			name:       "spoofed X-Forwarded-For from loopback",
			remoteAddr: "127.0.0.1:49152",
			headers: map[string]string{
				"X-Forwarded-For": "100.98.26.119",
				"X-Real-IP":       "100.98.26.119",
				"Forwarded":       "for=100.98.26.119",
			},
			wantNoWhois: true,
		},
		{
			name:       "spoofed X-Forwarded-For from LAN",
			remoteAddr: "192.168.4.8:49152",
			headers: map[string]string{
				"X-Forwarded-For": "100.98.26.119",
			},
			wantNoWhois: true,
		},
		{
			name:       "failed whois",
			remoteAddr: testV1PeerAddr,
			setup: func(_ *testing.T, s *tapServer) {
				s.whois = func(string) (tapIdentity, error) {
					return tapIdentity{}, errors.New("tailscaled unreachable")
				}
			},
			wantWhois: true,
		},
		{
			name:       "unlisted device",
			remoteAddr: testV1Peer2Addr,
			setup: func(_ *testing.T, s *tapServer) {
				s.setTapConfig(TapConfig{Enabled: true, Devices: []string{testV1PeerDevice}})
			},
			wantWhois: true,
		},
		{
			name:       "revoked device removed from allowlist",
			remoteAddr: testV1PeerAddr,
			setup: func(_ *testing.T, s *tapServer) {
				s.tapPolicy = func() (TapConfig, error) {
					return TapConfig{Enabled: true, Devices: []string{testV1Peer2Device}}, nil
				}
			},
			wantWhois: true,
		},
		{
			name:       "tap disabled in policy",
			remoteAddr: testV1PeerAddr,
			setup: func(_ *testing.T, s *tapServer) {
				s.tapPolicy = func() (TapConfig, error) {
					return TapConfig{Enabled: false, Devices: []string{testV1PeerDevice}}, nil
				}
			},
			wantNoWhois: true,
		},
		{
			name:       "tap secret deleted on disk",
			remoteAddr: testV1PeerAddr,
			setup: func(t *testing.T, s *tapServer) {
				if err := os.Remove(s.secretPath); err != nil {
					t.Fatal(err)
				}
			},
			wantNoWhois: true,
		},
		{
			name:       "explicit self-host IPv4 even if allowlisted",
			remoteAddr: testV1HostAddr,
			headers: map[string]string{
				"X-Forwarded-For": "100.98.26.119",
			},
			setup: func(_ *testing.T, s *tapServer) {
				s.boundIP = nil // exercise selfIdentity IP exclusion directly
				s.setTapConfig(TapConfig{Enabled: true, Devices: []string{testV1PeerDevice, testV1HostDevice}})
				s.whois = func(string) (tapIdentity, error) {
					return tapIdentity{Device: testV1PeerDevice, User: "alice@example.com"}, nil
				}
			},
			wantNoWhois: true,
		},
		{
			name:       "explicit self-host IPv6",
			remoteAddr: testV1HostAddrV6,
			setup: func(_ *testing.T, s *tapServer) {
				s.boundIP = nil
				s.setTapConfig(TapConfig{Enabled: true, Devices: []string{testV1PeerDevice, testV1HostDevice}})
			},
			wantNoWhois: true,
		},
		{
			name:       "explicit self-host IPv4-mapped IPv6",
			remoteAddr: "[::ffff:" + testV1HostIPv4 + "]:49152",
			setup: func(_ *testing.T, s *tapServer) {
				s.boundIP = nil
			},
			wantNoWhois: true,
		},
		{
			name:       "explicit self-host node name even if mistakenly listed in [tap] devices",
			remoteAddr: testV1PeerAddr,
			setup: func(_ *testing.T, s *tapServer) {
				s.setTapConfig(TapConfig{Enabled: true, Devices: []string{testV1HostDevice}})
				s.whois = func(string) (tapIdentity, error) {
					return tapIdentity{Device: testV1HostDevice, User: "alice@example.com"}, nil
				}
			},
			wantWhois: true,
		},
		{
			name:       "explicit self-host node ID match even with aliased short name",
			remoteAddr: testV1PeerAddr,
			setup: func(_ *testing.T, s *tapServer) {
				s.whois = func(string) (tapIdentity, error) {
					return tapIdentity{
						Device: testV1PeerDevice,
						User:   "alice@example.com",
						NodeID: testV1HostNodeID,
					}, nil
				}
			},
			wantWhois: true,
		},
		{
			name:       "explicit self-host node key match even with aliased short name",
			remoteAddr: testV1PeerAddr,
			setup: func(_ *testing.T, s *tapServer) {
				s.whois = func(string) (tapIdentity, error) {
					return tapIdentity{
						Device:  testV1PeerDevice,
						User:    "alice@example.com",
						NodeKey: testV1HostNodeKey,
					}, nil
				}
			},
			wantWhois: true,
		},
		{
			name:       "fail-closed when self identity resolution errors",
			remoteAddr: testV1PeerAddr,
			setup: func(_ *testing.T, s *tapServer) {
				s.selfIdentity = func() (tapSelfIdentity, error) {
					return tapSelfIdentity{}, errors.New("tailscale status unavailable")
				}
			},
			wantNoWhois: true,
		},
		{
			name:       "fail-closed when self identity has no tailnet IPs",
			remoteAddr: testV1PeerAddr,
			setup: func(_ *testing.T, s *tapServer) {
				s.selfIdentity = func() (tapSelfIdentity, error) {
					return tapSelfIdentity{Device: testV1HostDevice}, nil
				}
			},
			wantNoWhois: true,
		},
		{
			name:       "fail-closed when self identity has no node name",
			remoteAddr: testV1PeerAddr,
			setup: func(_ *testing.T, s *tapServer) {
				s.selfIdentity = func() (tapSelfIdentity, error) {
					return tapSelfIdentity{IPs: []net.IP{net.ParseIP(testV1HostIPv4)}}, nil
				}
			},
			wantNoWhois: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			var storageReads atomic.Int32
			inbox := &tapInboxEnv{
				active: func() ([]Bead, error) {
					storageReads.Add(1)
					return nil, nil
				},
				agents: func() ([]Agent, error) {
					storageReads.Add(1)
					return nil, nil
				},
			}
			s := newTestV1Server(t, []string{testV1PeerDevice}, inbox)
			if tc.setup != nil {
				tc.setup(t, s)
			}
			origWhois := s.whois
			var whoisCalls atomic.Int32
			s.whois = func(ip string) (tapIdentity, error) {
				whoisCalls.Add(1)
				return origWhois(ip)
			}

			for _, rt := range routes {
				beforeJournal := len(readJournalTexts(t))
				headers := map[string]string{}
				for k, v := range rt.headers {
					headers[k] = v
				}
				for k, v := range tc.headers {
					headers[k] = v
				}
				rec := v1Request(s, rt.method, rt.path, tc.remoteAddr, headers)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s (%s %s): HTTP %d, want 403; body=%s", rt.name, rt.method, rt.path, rec.Code, rec.Body.String())
				}
				if got := rec.Header().Get("Cache-Control"); got != "no-store" {
					t.Fatalf("%s: Cache-Control = %q, want no-store", rt.name, got)
				}
				env := decodeV1Error(t, rec)
				if env.Error.Code != qmpNotAuthorized {
					t.Fatalf("%s: code = %q, want %q", rt.name, env.Error.Code, qmpNotAuthorized)
				}
				assertNoForbiddenV1Content(t, rt.name, rec.Body.String())

				texts := readJournalTexts(t)
				if len(texts) != beforeJournal+1 {
					t.Fatalf("%s: expected 1 new journal refusal entry, got %d -> %d", rt.name, beforeJournal, len(texts))
				}
				if !strings.HasPrefix(texts[len(texts)-1], "TAP REFUSED: ") {
					t.Fatalf("%s: journal text = %q, want TAP REFUSED: prefix", rt.name, texts[len(texts)-1])
				}
			}

			if storageReads.Load() != 0 {
				t.Fatalf("storage was read %d times on refused requests", storageReads.Load())
			}
			if tc.wantNoWhois && whoisCalls.Load() != 0 {
				t.Fatalf("whois ran %d times when it should have been skipped", whoisCalls.Load())
			}
			if tc.wantWhois && whoisCalls.Load() == 0 {
				t.Fatal("expected whois to run for this auth case")
			}
		})
	}
}

func TestTapV1AuthGoldenSelfHostError(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	rec := v1Request(s, http.MethodGet, "/v1/runs", testV1HostAddr, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("HTTP %d, want 403", rec.Code)
	}
	var got qmpErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "http_v1_error_not_authorized.json"))
}

func TestTapV1AuthParseSelfIdentityAndWhois(t *testing.T) {
	for _, tc := range []struct {
		name       string
		raw        string
		wantDevice string
		wantIPs    int
		wantErr    bool
	}{
		{
			name:       "full self with DNSName IPv4 IPv6 ID Key",
			raw:        `{"TailscaleIPs":["100.78.70.17","fd7a:115c:a1e0::17"],"Self":{"ID":"n123","PublicKey":"nodekey:abc","HostName":"box","DNSName":"control-host.example.ts.net.","TailscaleIPs":["100.78.70.17"]}}`,
			wantDevice: "control-host",
			wantIPs:    2,
		},
		{
			name:       "MagicDNS off falls back to HostName",
			raw:        `{"Self":{"HostName":"control-host","DNSName":"","TailscaleIPs":["100.78.70.17"]}}`,
			wantDevice: "control-host",
			wantIPs:    1,
		},
		{
			name:    "missing Self fails closed",
			raw:     `{"TailscaleIPs":["100.78.70.17"]}`,
			wantErr: true,
		},
		{
			name:    "no tailnet IP fails closed",
			raw:     `{"Self":{"HostName":"control-host","TailscaleIPs":["127.0.0.1"]}}`,
			wantErr: true,
		},
		{
			name:    "no node name fails closed",
			raw:     `{"Self":{"TailscaleIPs":["100.78.70.17"]}}`,
			wantErr: true,
		},
		{
			name:    "malformed JSON fails closed",
			raw:     `{bad`,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseTailscaleSelfIdentity([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got.Device != tc.wantDevice || len(got.IPs) != tc.wantIPs {
				t.Fatalf("got %+v, want device=%q ips=%d", got, tc.wantDevice, tc.wantIPs)
			}
		})
	}

	ident, err := parseTailscaleWhoisJSON("100.98.26.119", []byte(`{"Node":{"Name":"handheld-1.example.ts.net.","StableID":"n-peer-9","Key":"nodekey:xyz"},"UserProfile":{"LoginName":"alice@example.com"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ident.Device != "handheld-1" || ident.NodeID != "n-peer-9" || ident.NodeKey != "nodekey:xyz" || ident.NodeName != "handheld-1.example.ts.net" {
		t.Fatalf("unexpected whois identity: %+v", ident)
	}
}

// ---------------------------------------------------------------------------
// Inertness proof: authenticated GET /v1/* leaves state byte-identical, zero nonces

func TestTapV1InertnessAndZeroNonces(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	copyDirTree(t, testUnifiedStateDir, dir)

	// Seed a structured question card, a signal, a lease, and one sequenced event.
	writeCardFile(t, "work-0142", "question.json", `{
  "version": 1,
  "bead": "work-0142",
  "hash": "deadbeef",
  "question": "Merge /home/alice/repo via http://control-host.example.ts.net:8642/tap/secret-tok?",
  "class": 7,
  "options": [{"number": 1, "label": "Approve", "class": 7}]
}`)
	if _, _, err := emitSignal(signalEmitRequest{
		V: qmpVersion, Bead: "work-0142", Name: "ci", Value: "green", Source: signalAsserted,
		Note: "host path /home/alice/secret and /tap/tok123",
		Evidence: []signalEvidence{
			{Kind: "pr", URL: "https://github.com/example/service-api/pull/88"},
			{Kind: "url", URL: "http://control-host.example.ts.net:8642/tap/evil-sig"},
		},
	}, nil, testUnifiedNow); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLease(leaseAcquireRequest{
		V: qmpVersion, Resource: "iac:staging-west", Bead: "work-0142",
		TTLSeconds: 600, Purpose: "apply /home/alice/stack with /tap/evil-lease",
	}, nil, testUnifiedNow); err != nil {
		t.Fatal(err)
	}

	inbox := &tapInboxEnv{
		active: func() ([]Bead, error) {
			return []Bead{
				{
					ID:     "work-0142",
					Title:  "Deploy service",
					Status: StatusNeedsMe,
					Notes:  "CLASS: 7\nQUESTION: Proceed?\nOPTIONS:\n1. Yes\n2. No\n",
				},
				{
					ID:     "work-0145",
					Title:  "Run migration",
					Status: StatusNeedsMe,
					Notes:  "CLASS: 8\nRUN: kubectl apply -f /home/alice/secret.yaml\n",
				},
			}, nil
		},
	}

	s := newTestV1Server(t, []string{testV1PeerDevice}, inbox)
	s.now = func() time.Time { return testUnifiedNow }
	var consumeCalls atomic.Int32
	s.consume = func(string, time.Time, time.Time) (bool, error) {
		consumeCalls.Add(1)
		return false, nil
	}

	// Capture exact recursive SHA-256 manifest BEFORE any authenticated /v1/* request.
	before := snapshotDirTree(t, dir)

	// Make state tree strictly read-only (0500 dirs / 0400 files) so even an
	// accidental lock/temp file creation fails immediately at the OS level.
	var chmodPaths []string
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		chmodPaths = append(chmodPaths, p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i := len(chmodPaths) - 1; i >= 0; i-- {
		p := chmodPaths[i]
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.IsDir() {
			_ = os.Chmod(p, 0o500)
		} else {
			_ = os.Chmod(p, 0o400)
		}
	}
	t.Cleanup(func() {
		for _, p := range chmodPaths {
			fi, err := os.Lstat(p)
			if err != nil {
				continue
			}
			if fi.IsDir() {
				_ = os.Chmod(p, 0o700)
			} else {
				_ = os.Chmod(p, 0o600)
			}
		}
	})

	// Exercise every authenticated endpoint (success, wait timeout, errors, held routes).
	reqSpecs := []struct {
		method   string
		path     string
		wantCode int
	}{
		{http.MethodGet, "/v1/runs", http.StatusOK},
		{http.MethodGet, "/v1/runs?limit=2", http.StatusOK},
		{http.MethodGet, "/v1/runs/" + testGoalDoneCanonical, http.StatusOK},
		{http.MethodGet, "/v1/runs/" + testGoalParkedCanonical + "?wait=30ms", http.StatusOK},
		{http.MethodGet, "/v1/runs/dlg-9a1b2c3d4e5f", http.StatusBadRequest},
		{http.MethodGet, "/v1/runs/run-g-000000000000", http.StatusNotFound},
		{http.MethodGet, "/v1/events", http.StatusOK},
		{http.MethodGet, "/v1/events?wait=30ms", http.StatusOK},
		{http.MethodGet, "/v1/decisions", http.StatusOK},
		{http.MethodGet, "/v1/decisions/dec-000000000000", http.StatusNotFound},
		{http.MethodGet, "/v1/signals", http.StatusOK},
		{http.MethodGet, "/v1/leases", http.StatusOK},
		{http.MethodGet, "/v1/obligations", http.StatusOK},
		{http.MethodPost, "/v1/runs", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/runs/" + testGoalParkedCanonical + "/cancel", http.StatusNotFound},
		{http.MethodPost, "/v1/decisions/dec-0123456789ab/answer", http.StatusNotFound},
	}

	var firstDecisionID string
	for _, rs := range reqSpecs {
		rec := v1Request(s, rs.method, rs.path, testV1PeerAddr, nil)
		if rec.Code != rs.wantCode {
			t.Fatalf("%s %s: HTTP %d, want %d; body=%s", rs.method, rs.path, rec.Code, rs.wantCode, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: missing Cache-Control: no-store", rs.method, rs.path)
		}
		assertNoForbiddenV1Content(t, rs.method+" "+rs.path, rec.Body.String())
		if rs.path == "/v1/decisions" {
			var dl TapV1DecisionListEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &dl); err != nil {
				t.Fatal(err)
			}
			if len(dl.Decisions) != 1 {
				t.Fatalf("decisions len = %d, want 1", len(dl.Decisions))
			}
			firstDecisionID = dl.Decisions[0].DecisionID
		}
	}
	if firstDecisionID != "" {
		rec := v1Request(s, http.MethodGet, "/v1/decisions/"+firstDecisionID, testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/decisions/%s: HTTP %d, body=%s", firstDecisionID, rec.Code, rec.Body.String())
		}
		assertNoForbiddenV1Content(t, "GET /v1/decisions/{id}", rec.Body.String())
	}

	// Restore perms for walking and compare byte-identical snapshot.
	for _, p := range chmodPaths {
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if fi.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
	}
	// Re-normalize original permissions in comparison (check file set + content hashes).
	after := snapshotDirTree(t, dir)
	if len(before) != len(after) {
		t.Fatalf("file count changed: before=%d after=%d\nbefore=%v\nafter=%v", len(before), len(after), before, after)
	}
	for rel, bv := range before {
		av, ok := after[rel]
		if !ok {
			t.Fatalf("file %s disappeared", rel)
		}
		if strings.HasPrefix(bv, "file:") {
			// Compare size and sha256 (ignore chmod perm bit change from read-only test).
			bParts := strings.SplitN(bv, ":", 4)
			aParts := strings.SplitN(av, ":", 4)
			if bParts[2] != aParts[2] || bParts[3] != aParts[3] {
				t.Fatalf("file %s mutated: before=%s after=%s", rel, bv, av)
			}
		}
	}
	if consumeCalls.Load() != 0 {
		t.Fatalf("consumeTapNonce called %d times on read-only /v1/*", consumeCalls.Load())
	}
	if _, err := os.Stat(tapUsedPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("tap/used.json should not exist, err=%v", err)
	}
}

func TestTapV1InertOnEmptyStateDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	s.now = func() time.Time { return testUnifiedNow }
	before := snapshotDirTree(t, dir)

	for _, path := range []string{"/v1/runs", "/v1/events", "/v1/decisions", "/v1/signals", "/v1/leases", "/v1/obligations"} {
		rec := v1Request(s, http.MethodGet, path, testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s on empty dir = %d; body=%s", path, rec.Code, rec.Body.String())
		}
	}
	after := snapshotDirTree(t, dir)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("empty state dir mutated:\nbefore=%v\nafter=%v", before, after)
	}
}

// ---------------------------------------------------------------------------
// Cross-adapter golden parity with the unified run projector (workrun.go)

func TestTapV1CrossAdapterGoldenParity(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	s.v1StateDir = testUnifiedStateDir
	s.v1Lineage = testUnifiedLineage
	s.v1Inbox = testUnifiedInboxURL
	s.now = func() time.Time { return testUnifiedNow }

	// 1. Exact golden match against the unified minimal golden fixture.
	rec := v1Request(s, http.MethodGet, "/v1/runs/"+testGoalDoneCanonical, testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d; body=%s", testGoalDoneCanonical, rec.Code, rec.Body.String())
	}
	var gotGoalDone WorkRunEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &gotGoalDone); err != nil {
		t.Fatal(err)
	}
	assertJSONMatchesGolden(t, gotGoalDone, filepath.Join(testUnifiedGoldenDir, "run_goal_done_amended_minimal.json"))

	// 2. Exact golden match against the HTTP /v1 parked merge minimal golden fixture.
	rec = v1Request(s, http.MethodGet, "/v1/runs/"+testVerbParkedMergeCanonical, testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d; body=%s", testVerbParkedMergeCanonical, rec.Code, rec.Body.String())
	}
	var gotParkedMerge WorkRunEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &gotParkedMerge); err != nil {
		t.Fatal(err)
	}
	assertJSONMatchesGolden(t, gotParkedMerge, filepath.Join(testUnifiedGoldenDir, "http_v1_run_verb_parked_merge_minimal.json"))

	// 3. Structural equality across ALL 7 unified fixture runs vs workrun.go projector
	//    (exact parity with WorkProjectionMinimal, and canonical-axis parity with CLI local).
	allRunIDs := []string{
		testGoalParkedCanonical,
		testGoalDoneCanonical,
		testVerbParkedMergeCanonical,
		testVerbCloseDoneCanonical,
		testVerbIndetermCanonical,
		testVerbHeldDispatchCanon,
		testVerbCanceledCanonical,
	}
	for _, runID := range allRunIDs {
		rec := v1Request(s, http.MethodGet, "/v1/runs/"+runID, testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/runs/%s = %d; body=%s", runID, rec.Code, rec.Body.String())
		}
		assertNoForbiddenV1Content(t, runID, rec.Body.String())

		var httpEnv WorkRunEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &httpEnv); err != nil {
			t.Fatalf("unmarshal %s: %v", runID, err)
		}

		minOpts := testUnifiedOpts(testUnifiedStateDir)
		minOpts.Projection = WorkProjectionMinimal
		wantMin, err := GetRunCanonical(runID, minOpts)
		if err != nil {
			t.Fatalf("GetRunCanonical(%s): %v", runID, err)
		}
		gotBytes, _ := json.Marshal(httpEnv)
		wantBytes, _ := json.Marshal(wantMin)
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("HTTP vs GetRunCanonical(minimal) mismatch for %s:\ngot:  %s\nwant: %s", runID, gotBytes, wantBytes)
		}

		localEnv, err := GetRunLocal(runID, testUnifiedOpts(testUnifiedStateDir))
		if err != nil {
			t.Fatalf("GetRunLocal(%s): %v", runID, err)
		}
		if httpEnv.RunID != localEnv.RunID ||
			httpEnv.RunKind != localEnv.RunKind ||
			httpEnv.Verb != localEnv.Verb ||
			(httpEnv.LegacyRef == nil) != (localEnv.LegacyRef == nil) ||
			(httpEnv.LegacyRef != nil && *httpEnv.LegacyRef != *localEnv.LegacyRef) ||
			httpEnv.InstallationLineage != localEnv.InstallationLineage ||
			httpEnv.AuthorityGrade != localEnv.AuthorityGrade ||
			httpEnv.State != localEnv.State ||
			httpEnv.Terminal != localEnv.Terminal ||
			httpEnv.Canceled != localEnv.Canceled ||
			httpEnv.Bead != localEnv.Bead ||
			httpEnv.Authorization.Status != localEnv.Authorization.Status ||
			httpEnv.Authorization.Mode != localEnv.Authorization.Mode ||
			httpEnv.Authorization.EvaluationState != localEnv.Authorization.EvaluationState ||
			len(httpEnv.Effects) != len(localEnv.Effects) {
			t.Fatalf("canonical axis mismatch between HTTP and CLI for %s:\nhttp=%+v\nlocal=%+v", runID, httpEnv, localEnv)
		}
	}
}

// ---------------------------------------------------------------------------
// Routing, syntax validation, corrupt record handling, and held routes

func TestTapV1RoutingSyntaxAndCorruptRecords(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	s.v1StateDir = testUnifiedStateDir
	s.v1Lineage = testUnifiedLineage
	s.v1Inbox = testUnifiedInboxURL
	s.now = func() time.Time { return testUnifiedNow }

	// Canonical run_id ONLY on /v1/runs/{run_id}.
	for _, tc := range []struct {
		name       string
		method     string
		path       string
		wantStatus int
		wantCode   qmpCode
		wantReason string
	}{
		{"bare delegation id refused", http.MethodGet, "/v1/runs/" + testGoalParkedNativeID, http.StatusBadRequest, qmpInvalidRequest, "canonical_run_id_required"},
		{"bare 64-hex job id refused", http.MethodGet, "/v1/runs/" + testVerbParkedMergeNativeID, http.StatusBadRequest, qmpInvalidRequest, "canonical_run_id_required"},
		{"short hex prefix refused", http.MethodGet, "/v1/runs/7263c2ad", http.StatusBadRequest, qmpInvalidRequest, "prefix_disallowed"},
		{"short run-g prefix refused", http.MethodGet, "/v1/runs/run-g-9a1b", http.StatusBadRequest, qmpInvalidRequest, "prefix_disallowed"},
		{"garbage run id refused", http.MethodGet, "/v1/runs/not-a-run", http.StatusBadRequest, qmpInvalidRequest, "invalid_format"},
		{"reserved run-a not found", http.MethodGet, "/v1/runs/" + testReservedCanonical, http.StatusNotFound, qmpNotFound, ""},
		{"absent canonical run not found", http.MethodGet, "/v1/runs/run-g-000000000000", http.StatusNotFound, qmpNotFound, ""},
		{"spoofed actor query param refused", http.MethodGet, "/v1/runs?actor=operator", http.StatusBadRequest, qmpInvalidRequest, "unknown_parameter"},
		{"spoofed by query param refused", http.MethodGet, "/v1/runs?by=human", http.StatusBadRequest, qmpInvalidRequest, "unknown_parameter"},
		{"projection escalation param refused", http.MethodGet, "/v1/runs/" + testGoalDoneCanonical + "?projection=local", http.StatusBadRequest, qmpInvalidRequest, "unknown_parameter"},
		{"raw since param refused on /v1/events", http.MethodGet, "/v1/events?since=0", http.StatusBadRequest, qmpInvalidRequest, "unknown_parameter"},
		{"wait > 25s refused", http.MethodGet, "/v1/runs/" + testGoalParkedCanonical + "?wait=26s", http.StatusBadRequest, qmpInvalidRequest, ""},
		{"wait <= 0 refused", http.MethodGet, "/v1/events?wait=0s", http.StatusBadRequest, qmpInvalidRequest, ""},
		{"limit > 100 refused", http.MethodGet, "/v1/runs?limit=101", http.StatusBadRequest, qmpInvalidRequest, ""},
		{"duplicate query param refused", http.MethodGet, "/v1/runs?limit=1&limit=2", http.StatusBadRequest, qmpInvalidRequest, "duplicate_parameter"},
		{"bad decision id syntax refused", http.MethodGet, "/v1/decisions/work-0142", http.StatusBadRequest, qmpInvalidRequest, "invalid_format"},
		{"absent decision id not found", http.MethodGet, "/v1/decisions/dec-000000000000", http.StatusNotFound, qmpNotFound, ""},
		{"held POST /v1/runs -> 405", http.MethodPost, "/v1/runs", http.StatusMethodNotAllowed, qmpInvalidRequest, ""},
		{"held POST /v1/runs/{id}/cancel -> 404", http.MethodPost, "/v1/runs/" + testGoalParkedCanonical + "/cancel", http.StatusNotFound, qmpNotFound, ""},
		{"held POST /v1/decisions/{id}/answer -> 404", http.MethodPost, "/v1/decisions/dec-0123456789ab/answer", http.StatusNotFound, qmpNotFound, ""},
		{"encoded slash rejected", http.MethodGet, "/v1/runs/" + testGoalParkedCanonical + "%2Fcancel", http.StatusNotFound, qmpNotFound, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := v1Request(s, tc.method, tc.path, testV1PeerAddr, nil)
			if rec.Code != tc.wantStatus {
				t.Fatalf("HTTP %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus == http.StatusMethodNotAllowed && rec.Header().Get("Allow") != http.MethodGet {
				t.Fatalf("Allow = %q, want GET", rec.Header().Get("Allow"))
			}
			env := decodeV1Error(t, rec)
			if env.Error.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q", env.Error.Code, tc.wantCode)
			}
			if tc.wantReason != "" && env.Error.Details["reason"] != tc.wantReason {
				t.Fatalf("details = %#v, want reason=%q", env.Error.Details, tc.wantReason)
			}
		})
	}

	// Corrupt backing store -> 503 unavailable with ZERO corrupt_count, file names, or paths.
	s.v1StateDir = filepath.Join(testUnifiedCorruptDir, "job-torn-jsonl")
	for _, path := range []string{"/v1/runs", "/v1/runs/" + testCorruptJobCanonical} {
		rec := v1Request(s, http.MethodGet, path, testV1PeerAddr, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET %s on corrupt store = %d, want 503; body=%s", path, rec.Code, rec.Body.String())
		}
		env := decodeV1Error(t, rec)
		if env.Error.Code != qmpUnavailable || env.Error.Details["code"] != WorkUncertaintyCorruptRecord {
			t.Fatalf("unexpected corrupt error envelope: %s", rec.Body.String())
		}
		assertNoForbiddenV1Content(t, "corrupt "+path, rec.Body.String())
		if _, leaked := env.Error.Details["file"]; leaked {
			t.Fatalf("corrupt error leaked file detail: %#v", env.Error.Details)
		}
	}
	// Syntax error still wins BEFORE storage lookup even on a corrupt store.
	rec := v1Request(s, http.MethodGet, "/v1/runs/dlg-bad", testV1PeerAddr, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("syntax check on corrupt store = %d, want 400", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// Run list pagination & scoped cur1.* cursor semantics

func TestTapV1RunListPaginationAndCursors(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	var clockMu sync.Mutex
	curNow := testUnifiedNow
	s := newTestV1Server(t, []string{testV1PeerDevice, testV1Peer2Device}, nil)
	s.v1StateDir = testUnifiedStateDir
	s.v1Lineage = testUnifiedLineage
	s.v1Inbox = testUnifiedInboxURL
	s.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	// Page through all 7 runs with limit=2.
	var collected []string
	cursor := ""
	var savedCursor string
	for pages := 0; pages < 10; pages++ {
		target := "/v1/runs?limit=2"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		rec := v1Request(s, http.MethodGet, target, testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d: HTTP %d; body=%s", pages, rec.Code, rec.Body.String())
		}
		assertNoForbiddenV1Content(t, fmt.Sprintf("runs page %d", pages), rec.Body.String())
		var page TapV1RunListEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		for _, r := range page.Runs {
			collected = append(collected, r.RunID)
		}
		if pages == 0 {
			savedCursor = page.NextCursor
		}
		if !page.HasMore {
			if page.NextCursor != "" {
				t.Fatalf("final page should not emit next_cursor, got %q", page.NextCursor)
			}
			break
		}
		if !strings.HasPrefix(page.NextCursor, cursorPrefix) {
			t.Fatalf("expected cur1.* cursor, got %q", page.NextCursor)
		}
		cursor = page.NextCursor
	}
	if len(collected) != 7 {
		t.Fatalf("collected %d runs, want 7: %v", len(collected), collected)
	}
	if savedCursor == "" {
		t.Fatal("expected savedCursor from page 0")
	}

	// Filter mismatch -> 400 cursor_invalid.
	rec := v1Request(s, http.MethodGet, "/v1/runs?kind=goal&cursor="+savedCursor, testV1PeerAddr, nil)
	if rec.Code != http.StatusBadRequest || decodeV1Error(t, rec).Error.Code != qmpCursorInvalid {
		t.Fatalf("filter mismatch = %d %s, want 400 cursor_invalid", rec.Code, rec.Body.String())
	}

	// Cross-stream reuse (runs cursor on /v1/events) -> 400 cursor_invalid.
	rec = v1Request(s, http.MethodGet, "/v1/events?cursor="+savedCursor, testV1PeerAddr, nil)
	if rec.Code != http.StatusBadRequest || decodeV1Error(t, rec).Error.Code != qmpCursorInvalid {
		t.Fatalf("cross-stream cursor = %d %s, want 400 cursor_invalid", rec.Code, rec.Body.String())
	}

	// Cross-device (wrong principal scope) -> 403 not_authorized.
	rec = v1Request(s, http.MethodGet, "/v1/runs?limit=2&cursor="+savedCursor, testV1Peer2Addr, nil)
	if rec.Code != http.StatusForbidden || decodeV1Error(t, rec).Error.Code != qmpNotAuthorized {
		t.Fatalf("wrong-device cursor = %d %s, want 403 not_authorized", rec.Code, rec.Body.String())
	}

	// Cursor TTL expiry at exactly +10m (equality expires) -> 410 cursor_expired.
	clockMu.Lock()
	curNow = testUnifiedNow.Add(cursorMaxTTL)
	clockMu.Unlock()
	rec = v1Request(s, http.MethodGet, "/v1/runs?limit=2&cursor="+savedCursor, testV1PeerAddr, nil)
	if rec.Code != http.StatusGone {
		t.Fatalf("expired cursor = %d %s, want 410", rec.Code, rec.Body.String())
	}
	var gotExpired qmpErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &gotExpired); err != nil {
		t.Fatal(err)
	}
	assertJSONMatchesGolden(t, gotExpired, filepath.Join(testUnifiedGoldenDir, "http_v1_error_cursor_expired.json"))

	// Wrong-device STILL gets 403 not_authorized even when cursor is also expired (zero oracle).
	rec = v1Request(s, http.MethodGet, "/v1/runs?limit=2&cursor="+savedCursor, testV1Peer2Addr, nil)
	if rec.Code != http.StatusForbidden || decodeV1Error(t, rec).Error.Code != qmpNotAuthorized {
		t.Fatalf("wrong-device expired cursor = %d %s, want 403 not_authorized", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// GET /v1/events poll, sanitization, cursor expiry/eviction, and long-poll wait

func TestTapV1EventsPollWaitAndCursorSemantics(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)

	var clockMu sync.Mutex
	curNow := testUnifiedNow
	s := newTestV1Server(t, []string{testV1PeerDevice, testV1Peer2Device}, nil)
	s.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	// 1. Poll empty state dir -> returns cursor sealed with in-memory key, zero writes.
	rec := v1Request(s, http.MethodGet, "/v1/events", testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty events poll = %d %s", rec.Code, rec.Body.String())
	}
	var emptyPage TapV1EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyPage); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(emptyPage.NextCursor, cursorPrefix) || len(emptyPage.Events) != 0 {
		t.Fatalf("unexpected empty page: %+v", emptyPage)
	}

	// 2. Append events (bootstraps events/meta.json + events/cursor.key).
	hostileData, _ := json.Marshal(map[string]any{
		"rev":           1,
		"class":         7,
		"review_url":    testV1ServerBaseURL + "/inbox",
		"inbox_url":     testV1ServerBaseURL + "/tap/leak-token",
		"pending_total": 99,
		"latest_seq":    42,
		"note":          "inspect /home/alice/.local/state/quartermaster/tap/secret and /var/run/herdr.sock",
	})
	if _, err := eventLogAppend(qmpEvent{
		Kind:     qmpEventDecisionOpened,
		At:       testUnifiedNow,
		Audience: []string{"desk", "device"},
		Subject:  qmpSubject{Bead: "work-0142", Run: testGoalParkedNativeID, Decision: "dec-3e4f5a6b7c8d"},
		Data:     hostileData,
		Text:     "operator secret free text /home/alice/private",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eventLogAppend(qmpEvent{
		Kind:     qmpEventSignalSet,
		At:       testUnifiedNow.Add(time.Second),
		Audience: []string{"coordinator"},
		Subject:  qmpSubject{Bead: "work-0142", Signal: "sig-112233445566"},
		Data:     json.RawMessage(`{"name":"ci","value":"green"}`),
	}); err != nil {
		t.Fatal(err)
	}

	// Cursor minted before log bootstrap cleanly reports 410 cursor_expired.
	rec = v1Request(s, http.MethodGet, "/v1/events?cursor="+emptyPage.NextCursor, testV1PeerAddr, nil)
	if rec.Code != http.StatusGone || decodeV1Error(t, rec).Error.Code != qmpCursorExpired {
		t.Fatalf("pre-bootstrap cursor = %d %s, want 410 cursor_expired", rec.Code, rec.Body.String())
	}

	// 3. Fresh poll verifies canonical run_id, sanitization, and per-event position round-trip.
	rec = v1Request(s, http.MethodGet, "/v1/events?limit=1", testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("events poll = %d %s", rec.Code, rec.Body.String())
	}
	assertNoForbiddenV1Content(t, "events poll", rec.Body.String())
	var page1 TapV1EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page1); err != nil {
		t.Fatal(err)
	}
	if len(page1.Events) != 1 || !page1.HasMore {
		t.Fatalf("expected 1 event + has_more=true, got %+v", page1)
	}
	ev1 := page1.Events[0]
	if ev1.Subject.RunID != testGoalParkedCanonical {
		t.Fatalf("run_id = %q, want %q", ev1.Subject.RunID, testGoalParkedCanonical)
	}
	if ev1.Source != "decision_owner" || !ev1.Redacted || !strings.HasPrefix(ev1.Position, cursorPrefix) {
		t.Fatalf("unexpected ev1 metadata: %+v", ev1)
	}
	var ev1Data map[string]any
	if err := json.Unmarshal(ev1.Data, &ev1Data); err != nil {
		t.Fatal(err)
	}
	if ev1Data["review_url"] != testV1ServerBaseURL+"/inbox" {
		t.Fatalf("review_url = %v, want safe /inbox", ev1Data["review_url"])
	}
	if _, hasInbox := ev1Data["inbox_url"]; hasInbox {
		t.Fatalf("unsafe /tap/ inbox_url should have been stripped: %#v", ev1Data)
	}
	if _, hasPending := ev1Data["pending_total"]; hasPending {
		t.Fatalf("pending_total should have been stripped: %#v", ev1Data)
	}

	// Round-trip per-event position as ?cursor= to read event 2.
	rec = v1Request(s, http.MethodGet, "/v1/events?limit=1&cursor="+ev1.Position, testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("page2 via position = %d %s", rec.Code, rec.Body.String())
	}
	var page2 TapV1EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page2); err != nil {
		t.Fatal(err)
	}
	if len(page2.Events) != 1 || page2.Events[0].Kind != qmpEventSignalSet || page2.HasMore {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// 4. Retention eviction -> 410 cursor_expired.
	oldMaxBytes, oldMaxArch := eventLogMaxFileBytes, eventLogMaxArchives
	eventLogMaxFileBytes = 256
	eventLogMaxArchives = 1
	t.Cleanup(func() {
		eventLogMaxFileBytes = oldMaxBytes
		eventLogMaxArchives = oldMaxArch
	})
	for i := 0; i < 20; i++ {
		if _, err := eventLogAppend(qmpEvent{
			Kind:     qmpEventSignalSet,
			At:       testUnifiedNow.Add(time.Duration(i+2) * time.Second),
			Audience: []string{"coordinator"},
			Subject:  qmpSubject{Bead: "work-0142"},
			Data:     json.RawMessage(fmt.Sprintf(`{"n":%d,"pad":"%s"}`, i, strings.Repeat("x", 80))),
		}); err != nil {
			t.Fatal(err)
		}
	}
	rec = v1Request(s, http.MethodGet, "/v1/events?cursor="+ev1.Position, testV1PeerAddr, nil)
	if rec.Code != http.StatusGone {
		t.Fatalf("evicted cursor = %d %s, want 410", rec.Code, rec.Body.String())
	}
	if env := decodeV1Error(t, rec); env.Error.Code != qmpCursorExpired || env.Error.Details["resnapshot_required"] != true {
		t.Fatalf("unexpected evicted cursor error: %s", rec.Body.String())
	}

	// 5. Long-poll ?wait= returns timed_out=true when idle, and wakes when event arrives.
	rec = v1Request(s, http.MethodGet, "/v1/events?wait=40ms", testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("idle wait = %d %s", rec.Code, rec.Body.String())
	}
	var idlePage TapV1EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &idlePage); err != nil {
		t.Fatal(err)
	}
	if idlePage.TimedOut == nil || !*idlePage.TimedOut || len(idlePage.Events) != 0 {
		t.Fatalf("expected timed_out=true with 0 events, got %+v", idlePage)
	}

	runAfter(t, 35*time.Millisecond, func() {
		_, _ = eventLogAppend(qmpEvent{
			Kind:     qmpEventLeaseAcquired,
			At:       testUnifiedNow.Add(time.Minute),
			Audience: []string{"coordinator"},
			Subject:  qmpSubject{Bead: "work-0142", Lease: "lse-abcdef123456"},
		})
	})
	rec = v1Request(s, http.MethodGet, "/v1/events?kinds=lease.*&wait=2s", testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("wake wait = %d %s", rec.Code, rec.Body.String())
	}
	var wakePage TapV1EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &wakePage); err != nil {
		t.Fatal(err)
	}
	if wakePage.TimedOut == nil || *wakePage.TimedOut || len(wakePage.Events) != 1 || wakePage.Events[0].Kind != qmpEventLeaseAcquired {
		t.Fatalf("expected immediate lease event, got %+v", wakePage)
	}
}

// ---------------------------------------------------------------------------
// Mid-wait & mid-SSE device revocation (terminates <= 5s + TAP REFUSED:)

func TestTapV1MidWaitRevocation(t *testing.T) {
	t.Run("run wait revoked via live config.toml removal", func(t *testing.T) {
		state := t.TempDir()
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		cfgFile := filepath.Join(t.TempDir(), "config.toml")
		writeCfg := func(devices string) {
			t.Helper()
			tmp := cfgFile + ".tmp"
			content := fmt.Sprintf("[tap]\nenabled = true\ndevices = [%s]\n", devices)
			if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, cfgFile); err != nil {
				t.Fatal(err)
			}
		}
		writeCfg(`"handheld-1"`)

		s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
		s.v1StateDir = testUnifiedStateDir
		s.tapPolicy = liveTapConfigLoader(cfgFile)

		runAfter(t, 50*time.Millisecond, func() {
			writeCfg(`"tablet-2"`) // revoke handheld-1 mid-wait
		})

		start := time.Now()
		rec := v1Request(s, http.MethodGet, "/v1/runs/"+testGoalParkedCanonical+"?wait=5s", testV1PeerAddr, nil)
		elapsed := time.Since(start)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("mid-wait revoked HTTP %d, want 403; body=%s", rec.Code, rec.Body.String())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("revocation took %s, want << 5s", elapsed)
		}
		if env := decodeV1Error(t, rec); env.Error.Code != qmpNotAuthorized {
			t.Fatalf("code = %q, want not_authorized", env.Error.Code)
		}
		texts := readJournalTexts(t)
		if len(texts) == 0 || !strings.HasPrefix(texts[len(texts)-1], "TAP REFUSED: ") {
			t.Fatalf("expected TAP REFUSED: in journal, got %v", texts)
		}
	})

	t.Run("events wait revoked via tap/secret deletion", func(t *testing.T) {
		state := t.TempDir()
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		s := newTestV1Server(t, []string{testV1PeerDevice}, nil)

		runAfter(t, 50*time.Millisecond, func() {
			_ = os.Remove(s.secretPath)
		})

		start := time.Now()
		rec := v1Request(s, http.MethodGet, "/v1/events?wait=5s", testV1PeerAddr, nil)
		elapsed := time.Since(start)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("mid-wait secret deletion HTTP %d, want 403; body=%s", rec.Code, rec.Body.String())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("revocation took %s, want << 5s", elapsed)
		}
		texts := readJournalTexts(t)
		if len(texts) == 0 || !strings.HasPrefix(texts[len(texts)-1], "TAP REFUSED: ") {
			t.Fatalf("expected TAP REFUSED: in journal, got %v", texts)
		}
	})
}

func TestTapV1SSERevocationAndLastEventID(t *testing.T) {
	state := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", state)

	var allowed atomic.Bool
	allowed.Store(true)

	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	s.v1SSETick = 30 * time.Millisecond
	s.tapPolicy = func() (TapConfig, error) {
		if allowed.Load() {
			return TapConfig{Enabled: true, Devices: []string{testV1PeerDevice}}, nil
		}
		return TapConfig{Enabled: true, Devices: []string{testV1Peer2Device}}, nil
	}

	// Wrap handler so RemoteAddr appears as the tailnet peer IP on httptest.NewServer.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.RemoteAddr = testV1PeerAddr
		s.handler().ServeHTTP(w, r2)
	}))
	defer srv.Close()

	// Seed one initial event before opening SSE.
	if _, err := eventLogAppend(qmpEvent{
		Kind:     qmpEventDecisionOpened,
		At:       testUnifiedNow,
		Audience: []string{"desk", "device"},
		Subject:  qmpSubject{Bead: "work-0142", Decision: "dec-111111111111"},
		Text:     "secret /home/alice/file /tap/tok1",
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/events?kinds=decision.*", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("SSE status = %d, body=%s", resp.StatusCode, b)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}

	type sseFrame struct {
		id    string
		event string
		data  string
	}
	frames := make(chan sseFrame, 8)
	streamDone := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		var cur sseFrame
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if cur.id != "" || cur.event != "" || cur.data != "" {
					frames <- cur
					cur = sseFrame{}
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			switch {
			case strings.HasPrefix(line, "id: "):
				cur.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				cur.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.data = strings.TrimPrefix(line, "data: ")
			}
		}
		streamDone <- sc.Err()
	}()

	// Emit a non-matching signal event (must not produce an SSE frame) then a matching decision event.
	if _, err := eventLogAppend(qmpEvent{
		Kind:     qmpEventSignalSet,
		At:       testUnifiedNow.Add(time.Second),
		Audience: []string{"coordinator"},
		Subject:  qmpSubject{Bead: "work-other"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eventLogAppend(qmpEvent{
		Kind:     qmpEventDecisionOpened,
		At:       testUnifiedNow.Add(2 * time.Second),
		Audience: []string{"desk", "device"},
		Subject:  qmpSubject{Bead: "work-0142", Decision: "dec-222222222222"},
		Text:     "must not leak /home/alice/secret /tap/evil",
	}); err != nil {
		t.Fatal(err)
	}

	var gotFrame sseFrame
	select {
	case gotFrame = <-frames:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE wakeup hint")
	}
	if gotFrame.event != "wakeup" || !strings.HasPrefix(gotFrame.id, cursorPrefix) {
		t.Fatalf("unexpected SSE frame: %+v", gotFrame)
	}
	assertNoForbiddenV1Content(t, "SSE frame", gotFrame.data)
	var hint TapV1SSEHint
	if err := json.Unmarshal([]byte(gotFrame.data), &hint); err != nil {
		t.Fatalf("unmarshal SSE hint: %v", err)
	}
	if hint.Kind != tapV1EnvelopeKindSSEHint || hint.EventKind != qmpEventDecisionOpened || hint.Subject.DecisionID != "dec-222222222222" {
		t.Fatalf("unexpected SSE hint: %+v", hint)
	}

	// Revoke device mid-stream, then emit another decision event; stream MUST
	// terminate on the next tick (<= 5s) with ZERO further events delivered.
	revokeAt := time.Now()
	allowed.Store(false)
	if _, err := eventLogAppend(qmpEvent{
		Kind:     qmpEventDecisionOpened,
		At:       testUnifiedNow.Add(3 * time.Second),
		Audience: []string{"desk", "device"},
		Subject:  qmpSubject{Bead: "work-0142", Decision: "dec-333333333333"},
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-streamDone:
		if err != nil {
			t.Fatalf("SSE scanner error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("revoked SSE stream did not terminate promptly (<= 5s)")
	}
	if elapsed := time.Since(revokeAt); elapsed > 2*time.Second {
		t.Fatalf("SSE revocation took %s, want << 5s", elapsed)
	}
	select {
	case leaked := <-frames:
		t.Fatalf("revoked SSE stream emitted post-revocation frame: %+v", leaked)
	default:
	}

	texts := readJournalTexts(t)
	if len(texts) == 0 || !strings.HasPrefix(texts[len(texts)-1], "TAP REFUSED: ") {
		t.Fatalf("expected TAP REFUSED: after mid-SSE revocation, got %v", texts)
	}

	// Re-authorize device and reconnect with Last-Event-ID -> receives dec-333333333333 catch-up!
	allowed.Store(true)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	req2, err := http.NewRequestWithContext(ctx2, http.MethodGet, srv.URL+"/v1/events?kinds=decision.*&wait=200ms", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Accept", "text/event-stream")
	req2.Header.Set("Last-Event-ID", gotFrame.id)
	resp2, err := srv.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("SSE reconnect status = %d, body=%s", resp2.StatusCode, body2)
	}
	if !strings.Contains(string(body2), "dec-333333333333") || strings.Contains(string(body2), "dec-222222222222") {
		t.Fatalf("expected catch-up of dec-333333333333 only, got:\n%s", body2)
	}

	// Expired Last-Event-ID fails BEFORE streaming with 410 cursor_expired JSON.
	s.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	rec := v1Request(s, http.MethodGet, "/v1/events?kinds=decision.*", testV1PeerAddr, map[string]string{
		"Accept":        "text/event-stream",
		"Last-Event-ID": gotFrame.id,
	})
	if rec.Code != http.StatusGone || decodeV1Error(t, rec).Error.Code != qmpCursorExpired {
		t.Fatalf("expired Last-Event-ID = %d %s, want 410 cursor_expired", rec.Code, rec.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Decisions (read-only, zero nonces), Signals, Leases, Obligations & Legacy Compat

func TestTapV1DecisionsSignalsLeasesObligations(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)

	bashPrompt := screen(t, "claude-bash-4.txt")
	fp := &fakePane{screens: []string{bashPrompt}}

	inbox := &tapInboxEnv{
		active: func() ([]Bead, error) {
			return []Bead{
				{
					ID:     "work-0142",
					Title:  "Approve rollout",
					Status: StatusNeedsMe,
					Notes:  "CLASS: 7\nCRITICAL: review carefully\nQUESTION: Ship release?\nRECOMMENDED: 1\nOPTIONS:\n1. Ship\n2. Hold\n",
				},
				{
					ID:     "work-0143",
					Title:  "Run command",
					Status: StatusNeedsMe,
					Notes:  "CLASS: 8\nRUN: sudo /home/alice/bin/migrate --secret-token=xyz\n",
				},
				{
					ID:     "work-0144",
					Title:  "Blocked worker prompt",
					Status: StatusInProgress,
				},
			}, nil
		},
		agents: func() ([]Agent, error) {
			return []Agent{
				{Name: agentName("work-0144"), Status: "blocked", Kind: "claude", PaneID: "w1:p1"},
			}, nil
		},
	}

	s := newTestV1Server(t, []string{testV1PeerDevice}, inbox)
	s.env = fp.env()
	s.v1Lineage = testUnifiedLineage
	s.now = func() time.Time { return testUnifiedNow }

	// Seed 2 signals and 2 leases (1 active, 1 expired).
	for _, sig := range []signalEmitRequest{
		{V: qmpVersion, Bead: "work-0142", Name: "build", Value: "pass", Source: signalAsserted, Note: "secret /home/alice/build"},
		{V: qmpVersion, Bead: "work-0142", Name: "tests", Value: "pass", Source: signalAsserted, Evidence: []signalEvidence{
			{Kind: "run", URL: "https://github.com/example/service-api/actions/runs/1"},
			{Kind: "url", URL: "http://control-host.example.ts.net:8642/tap/bad"},
		}},
	} {
		if _, _, err := emitSignal(sig, nil, testUnifiedNow); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := acquireLease(leaseAcquireRequest{
		V: qmpVersion, Resource: "deploy:api", Bead: "work-0142",
		TTLSeconds: 600, Purpose: "secret purpose /home/alice/deploy",
	}, nil, testUnifiedNow); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireLease(leaseAcquireRequest{
		V: qmpVersion, Resource: "deploy:worker", Bead: "work-0143",
		TTLSeconds: 60, Purpose: "expired lease",
	}, nil, testUnifiedNow.Add(-5*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// 1. Decisions: 2 open (1 question + 1 approval prompt); RUN: excluded; zero confirm_nonce.
	rec := v1Request(s, http.MethodGet, "/v1/decisions?limit=1", testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/decisions = %d %s", rec.Code, rec.Body.String())
	}
	assertNoForbiddenV1Content(t, "decisions page 1", rec.Body.String())
	var dPage1 TapV1DecisionListEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &dPage1); err != nil {
		t.Fatal(err)
	}
	if len(dPage1.Decisions) != 1 || !dPage1.HasMore || !strings.HasPrefix(dPage1.NextCursor, cursorPrefix) {
		t.Fatalf("unexpected decisions page 1: %+v", dPage1)
	}
	rec2 := v1Request(s, http.MethodGet, "/v1/decisions?limit=1&cursor="+dPage1.NextCursor, testV1PeerAddr, nil)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /v1/decisions page 2 = %d %s", rec2.Code, rec2.Body.String())
	}
	var dPage2 TapV1DecisionListEnvelope
	if err := json.Unmarshal(rec2.Body.Bytes(), &dPage2); err != nil {
		t.Fatal(err)
	}
	if len(dPage2.Decisions) != 1 || dPage2.HasMore {
		t.Fatalf("unexpected decisions page 2: %+v", dPage2)
	}

	// GET /v1/decisions/{id} returns exact matching decision with zero nonces and legacy_note_unverified.
	targetDec := dPage1.Decisions[0]
	recGet := v1Request(s, http.MethodGet, "/v1/decisions/"+targetDec.DecisionID, testV1PeerAddr, nil)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /v1/decisions/%s = %d %s", targetDec.DecisionID, recGet.Code, recGet.Body.String())
	}
	assertNoForbiddenV1Content(t, "decision get", recGet.Body.String())
	var gotDec TapV1DecisionEnvelope
	if err := json.Unmarshal(recGet.Body.Bytes(), &gotDec); err != nil {
		t.Fatal(err)
	}
	if gotDec.Provenance != tapV1ProvenanceLegacyNotes || gotDec.AnswerableViaV1 || gotDec.ReviewURL != testV1ServerBaseURL+"/inbox" {
		t.Fatalf("unexpected decision get: %+v", gotDec)
	}

	// 2. Obligations: RUN: command projected ONLY as sha256 digest, never raw command text.
	recObl := v1Request(s, http.MethodGet, "/v1/obligations", testV1PeerAddr, nil)
	if recObl.Code != http.StatusOK {
		t.Fatalf("GET /v1/obligations = %d %s", recObl.Code, recObl.Body.String())
	}
	assertNoForbiddenV1Content(t, "obligations", recObl.Body.String())
	if strings.Contains(recObl.Body.String(), "migrate") || strings.Contains(recObl.Body.String(), "secret-token") {
		t.Fatalf("obligations leaked raw RUN command:\n%s", recObl.Body.String())
	}
	var oblEnv TapV1ObligationListEnvelope
	if err := json.Unmarshal(recObl.Body.Bytes(), &oblEnv); err != nil {
		t.Fatal(err)
	}
	if len(oblEnv.Obligations) != 1 || !strings.HasPrefix(oblEnv.Obligations[0].CommandDigest, "sha256:") || oblEnv.Obligations[0].Bead != "work-0143" {
		t.Fatalf("unexpected obligations: %+v", oblEnv)
	}

	// 3. Signals: omits note, strips /tap/ evidence URL, paginates with cur1.*.
	recSig := v1Request(s, http.MethodGet, "/v1/signals?bead=work-0142&limit=1", testV1PeerAddr, nil)
	if recSig.Code != http.StatusOK {
		t.Fatalf("GET /v1/signals = %d %s", recSig.Code, recSig.Body.String())
	}
	assertNoForbiddenV1Content(t, "signals", recSig.Body.String())
	var sigEnv TapV1SignalListEnvelope
	if err := json.Unmarshal(recSig.Body.Bytes(), &sigEnv); err != nil {
		t.Fatal(err)
	}
	if len(sigEnv.Signals) != 1 || !sigEnv.HasMore || sigEnv.Signals[0].Name != "build" {
		t.Fatalf("unexpected signals page 1: %+v", sigEnv)
	}
	recSig2 := v1Request(s, http.MethodGet, "/v1/signals?bead=work-0142&limit=1&cursor="+sigEnv.NextCursor, testV1PeerAddr, nil)
	if recSig2.Code != http.StatusOK {
		t.Fatalf("GET /v1/signals page 2 = %d %s", recSig2.Code, recSig2.Body.String())
	}
	assertNoForbiddenV1Content(t, "signals page 2", recSig2.Body.String())
	var sigEnv2 TapV1SignalListEnvelope
	if err := json.Unmarshal(recSig2.Body.Bytes(), &sigEnv2); err != nil {
		t.Fatal(err)
	}
	if len(sigEnv2.Signals) != 1 || sigEnv2.HasMore || len(sigEnv2.Signals[0].Evidence) != 1 {
		t.Fatalf("expected 1 safe evidence URL on page 2, got %+v", sigEnv2)
	}

	// 4. Leases: omits purpose, evaluates expired state read-only.
	recLease := v1Request(s, http.MethodGet, "/v1/leases", testV1PeerAddr, nil)
	if recLease.Code != http.StatusOK {
		t.Fatalf("GET /v1/leases = %d %s", recLease.Code, recLease.Body.String())
	}
	assertNoForbiddenV1Content(t, "leases", recLease.Body.String())
	if strings.Contains(recLease.Body.String(), "secret purpose") {
		t.Fatalf("leases leaked purpose text:\n%s", recLease.Body.String())
	}
	var leaseEnv TapV1LeaseListEnvelope
	if err := json.Unmarshal(recLease.Body.Bytes(), &leaseEnv); err != nil {
		t.Fatal(err)
	}
	if len(leaseEnv.Leases) != 2 {
		t.Fatalf("expected 2 leases, got %+v", leaseEnv.Leases)
	}
	states := map[string]string{}
	for _, l := range leaseEnv.Leases {
		states[l.Resource] = l.State
	}
	if states["deploy:api"] != leaseHeld || states["deploy:worker"] != leaseExpired {
		t.Fatalf("unexpected lease states: %v", states)
	}
}

func TestTapV1LegacyRoutesRemainUntouched(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	fp := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := newTestV1Server(t, []string{testV1PeerDevice}, &tapInboxEnv{})
	s.env = fp.env()

	// Legacy /events returns NotifyEventsResponse JSON unchanged.
	recEv := v1Request(s, http.MethodGet, "/events", testV1PeerAddr, nil)
	if recEv.Code != http.StatusOK {
		t.Fatalf("GET /events = %d %s", recEv.Code, recEv.Body.String())
	}
	var nf NotifyEventsResponse
	if err := json.Unmarshal(recEv.Body.Bytes(), &nf); err != nil || nf.Version != notifyFeedVersion {
		t.Fatalf("unexpected legacy /events response: %s", recEv.Body.String())
	}

	// Legacy /inbox.json returns inboxSnapshot unchanged.
	recInbox := v1Request(s, http.MethodGet, "/inbox.json", testV1PeerAddr, nil)
	if recInbox.Code != http.StatusOK {
		t.Fatalf("GET /inbox.json = %d %s", recInbox.Code, recInbox.Body.String())
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(recInbox.Body.Bytes(), &snap); err != nil || snap.Version != 1 {
		t.Fatalf("unexpected legacy /inbox.json response: %s", recInbox.Body.String())
	}

	// Legacy /tap/<token> confirms on GET and answers on POST unchanged.
	tok := tapTokenFor(t, s, p, "1")
	recGet := v1Request(s, http.MethodGet, "/tap/"+tok, testV1PeerAddr, nil)
	if recGet.Code != http.StatusOK || !strings.Contains(recGet.Body.String(), "Answer 1.") {
		t.Fatalf("GET /tap/<tok> = %d %s", recGet.Code, recGet.Body.String())
	}
	recPost := v1Request(s, http.MethodPost, "/tap/"+tok, testV1PeerAddr, map[string]string{"Origin": tapTestSameOrigin(s)})
	if recPost.Code != http.StatusOK {
		t.Fatalf("POST /tap/<tok> = %d %s", recPost.Code, recPost.Body.String())
	}
	if len(fp.sent) != 1 || !slices.Equal(fp.sent[0], []string{"1"}) {
		t.Fatalf("legacy tap did not send expected key, sent=%v", fp.sent)
	}
}

func TestTapV1AuthLocalAPISelfIdentity(t *testing.T) {
	sock := socketPath(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var failStatus atomic.Bool
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/localapi/v0/status" {
				http.NotFound(w, r)
				return
			}
			if failStatus.Load() {
				http.Error(w, "daemon stopping", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"TailscaleIPs":["100.78.70.17","fd7a:115c:a1e0::17"],"Self":{"ID":"n-self-42","PublicKey":"nodekey:self42","HostName":"control-host","DNSName":"control-host.example.ts.net.","TailscaleIPs":["100.78.70.17"]}}`))
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	oldPaths := tailscaleSocketPaths
	tailscaleSocketPaths = []string{sock}
	t.Cleanup(func() { tailscaleSocketPaths = oldPaths })

	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "tailscale"), []byte("#!/bin/sh\nexit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	self, err := tailscaleSelfIdentity()
	if err != nil {
		t.Fatalf("tailscaleSelfIdentity: %v", err)
	}
	if self.Device != "control-host" || self.NodeID != "n-self-42" || self.NodeKey != "nodekey:self42" || len(self.IPs) != 2 {
		t.Fatalf("unexpected self identity: %+v", self)
	}
	if !self.matchesIP(net.ParseIP("100.78.70.17")) || !self.matchesIP(net.ParseIP("fd7a:115c:a1e0::17")) {
		t.Fatalf("self IPs did not match: %+v", self.IPs)
	}

	failStatus.Store(true)
	if _, err := tailscaleSelfIdentity(); err == nil {
		t.Fatal("expected fail-closed error on non-200 LocalAPI status")
	}

	// liveTapConfigLoader fails closed on corrupt/missing config.toml.
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[tap\nbroken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := liveTapConfigLoader(cfgPath)(); err == nil {
		t.Fatal("expected liveTapConfigLoader error on corrupt TOML")
	}
	_ = os.Remove(cfgPath)
	if _, err := liveTapConfigLoader(cfgPath)(); err == nil {
		t.Fatal("expected liveTapConfigLoader error on deleted config.toml")
	}
}

func TestTapV1RunWaitTransitionAndHostPathRedaction(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	copyDirTree(t, testUnifiedStateDir, dir)

	// 1. Add a verb job whose target contains a raw host path -> must be scrubbed.
	req := JobRequest{
		Verb:   JobVerbStatus,
		Target: "/home/alice/secret/repo",
		By:     "coordinator",
	}
	spec := JobSpec{
		Version:   1,
		Key:       "test-host-path-target",
		CreatedAt: testUnifiedNow,
		Request:   req,
	}
	digest, err := spec.digest()
	if err != nil {
		t.Fatal(err)
	}
	spec.ID = digest
	jDir := filepath.Join(dir, "jobs", digest)
	if err := os.MkdirAll(jDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sb, _ := json.Marshal(spec)
	if err := os.WriteFile(filepath.Join(jDir, "job.json"), sb, 0o600); err != nil {
		t.Fatal(err)
	}
	evLine, _ := json.Marshal(jobEvent{At: testUnifiedNow, Kind: jobEventQueued, Class: -1, Level: -1, EffectiveBy: "coordinator"})
	if err := os.WriteFile(filepath.Join(jDir, "events.jsonl"), append(evLine, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	s.now = func() time.Time { return testUnifiedNow }

	rec := v1Request(s, http.MethodGet, "/v1/runs/run-v-"+digest, testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET verb run = %d %s", rec.Code, rec.Body.String())
	}
	assertNoForbiddenV1Content(t, "verb run with host path", rec.Body.String())
	var env WorkRunEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if len(env.Effects) != 1 || env.Effects[0].Target != "[redacted-path]" {
		t.Fatalf("expected redacted host path in effects[0].target, got %+v", env.Effects)
	}

	// 2. GET /v1/runs/{id}?wait=2s returns terminal=true, timed_out=false when run completes mid-wait.
	runAfter(t, 40*time.Millisecond, func() {
		doneLine, _ := json.Marshal(DelegationEvent{
			At:      testUnifiedNow.Add(time.Minute),
			State:   DelegationDone,
			Summary: "completed safely",
		})
		f, err := os.OpenFile(filepath.Join(dir, "delegations", testGoalParkedNativeID, "events.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.Write(append(doneLine, '\n'))
			_ = f.Close()
		}
	})

	recWait := v1Request(s, http.MethodGet, "/v1/runs/"+testGoalParkedCanonical+"?wait=2s", testV1PeerAddr, nil)
	if recWait.Code != http.StatusOK {
		t.Fatalf("GET run wait = %d %s", recWait.Code, recWait.Body.String())
	}
	var waitEnv WorkRunWaitEnvelope
	if err := json.Unmarshal(recWait.Body.Bytes(), &waitEnv); err != nil {
		t.Fatal(err)
	}
	if !waitEnv.Terminal || waitEnv.TimedOut || waitEnv.State != DelegationDone {
		t.Fatalf("expected terminal done with timed_out=false, got %+v", waitEnv)
	}
}

func TestTapV1MidWaitIdentitySwapRevocationGenAndEpochChange(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)
	copyDirTree(t, testUnifiedStateDir, dir)

	var revGen atomic.Value
	revGen.Store("gen-1")
	var peerDev atomic.Value
	peerDev.Store(testV1PeerDevice)

	s := newTestV1Server(t, []string{testV1PeerDevice, testV1Peer2Device}, nil)
	s.v1Lineage = testUnifiedLineage
	s.now = func() time.Time { return testUnifiedNow }
	s.v1RevocationGen = func(string) string { return revGen.Load().(string) }
	s.whois = func(string) (tapIdentity, error) {
		dev := peerDev.Load().(string)
		return tapIdentity{Device: dev, User: "alice@example.com"}, nil
	}

	// Mint a runs cursor under gen-1.
	rec := v1Request(s, http.MethodGet, "/v1/runs?limit=1", testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("runs page = %d %s", rec.Code, rec.Body.String())
	}
	var page TapV1RunListEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}

	// Cursor key is strictly separate from tap/secret.
	if bytes.Equal(s.v1CursorKey, s.secret) {
		t.Fatal("v1CursorKey must be distinct from tap/secret")
	}

	// Bumping revocation generation rejects cursor with 403 not_authorized.
	revGen.Store("gen-2")
	rec = v1Request(s, http.MethodGet, "/v1/runs?limit=1&cursor="+page.NextCursor, testV1PeerAddr, nil)
	if rec.Code != http.StatusForbidden || decodeV1Error(t, rec).Error.Code != qmpNotAuthorized {
		t.Fatalf("revoked generation cursor = %d %s, want 403 not_authorized", rec.Code, rec.Body.String())
	}

	// Restoring gen-1 and changing events/meta.json epoch returns 410 cursor_expired.
	revGen.Store("gen-1")
	if _, err := eventLogAppend(qmpEvent{Kind: qmpEventSignalSet, At: testUnifiedNow, Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142"}}); err != nil {
		t.Fatal(err)
	}
	rec = v1Request(s, http.MethodGet, "/v1/runs?limit=1&cursor="+page.NextCursor, testV1PeerAddr, nil)
	if rec.Code != http.StatusGone || decodeV1Error(t, rec).Error.Code != qmpCursorExpired {
		t.Fatalf("epoch-changed cursor = %d %s, want 410 cursor_expired", rec.Code, rec.Body.String())
	}

	// Mid-wait IP reassignment from handheld-1 to tablet-2 (both allowlisted!) -> 403 + TAP REFUSED:.
	runAfter(t, 45*time.Millisecond, func() {
		peerDev.Store(testV1Peer2Device)
	})
	rec = v1Request(s, http.MethodGet, "/v1/runs/"+testGoalParkedCanonical+"?wait=5s", testV1PeerAddr, nil)
	if rec.Code != http.StatusForbidden || decodeV1Error(t, rec).Error.Code != qmpNotAuthorized {
		t.Fatalf("mid-wait identity swap = %d %s, want 403 not_authorized", rec.Code, rec.Body.String())
	}
	texts := readJournalTexts(t)
	if len(texts) == 0 || !strings.HasPrefix(texts[len(texts)-1], "TAP REFUSED: ") {
		t.Fatalf("expected TAP REFUSED: after identity swap, got %v", texts)
	}
}

func TestTapV1AcceptHeaderNegotiation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestV1Server(t, []string{testV1PeerDevice, testV1Peer2Device}, nil)
	s.now = func() time.Time { return testUnifiedNow }
	if _, err := eventLogAppend(qmpEvent{Kind: qmpEventSignalSet, At: testUnifiedNow, Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142"}}); err != nil {
		t.Fatal(err)
	}

	// q=0 and */* MUST return JSON, not SSE.
	for _, accept := range []string{"text/event-stream;q=0, application/json", "*/*", "application/json"} {
		rec := v1Request(s, http.MethodGet, "/v1/events", testV1PeerAddr, map[string]string{"Accept": accept})
		if rec.Code != http.StatusOK {
			t.Fatalf("Accept=%q -> HTTP %d %s", accept, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("Accept=%q -> Content-Type=%q, want application/json", accept, ct)
		}
	}

	// Grab handheld-1's cursor, then present it from tablet-2 via Last-Event-ID -> 403 JSON before SSE.
	rec := v1Request(s, http.MethodGet, "/v1/events", testV1PeerAddr, nil)
	var page TapV1EventPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	recCross := v1Request(s, http.MethodGet, "/v1/events", testV1Peer2Addr, map[string]string{
		"Accept":        "text/event-stream",
		"Last-Event-ID": page.NextCursor,
	})
	if recCross.Code != http.StatusForbidden || decodeV1Error(t, recCross).Error.Code != qmpNotAuthorized {
		t.Fatalf("cross-device Last-Event-ID = %d %s, want 403 not_authorized", recCross.Code, recCross.Body.String())
	}

	// Tampered Last-Event-ID -> 400 cursor_invalid JSON before SSE.
	recBad := v1Request(s, http.MethodGet, "/v1/events", testV1PeerAddr, map[string]string{
		"Accept":        "text/event-stream",
		"Last-Event-ID": "cur1.not-valid-base64!!!",
	})
	if recBad.Code != http.StatusBadRequest || decodeV1Error(t, recBad).Error.Code != qmpCursorInvalid {
		t.Fatalf("tampered Last-Event-ID = %d %s, want 400 cursor_invalid", recBad.Code, recBad.Body.String())
	}
}

func TestTapV1DecisionReadOnlyGolden(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	inbox := &tapInboxEnv{
		active: func() ([]Bead, error) {
			return []Bead{{
				ID:     "work-0142",
				Title:  "Approve release",
				Status: StatusNeedsMe,
				Notes:  "QUESTION: Proceed with merge?\nRecommendation: 1 — checks passed\nOPTIONS:\n1. Approve\n2. Hold\nCLASS: 7\n",
			}}, nil
		},
	}
	s := newTestV1Server(t, []string{testV1PeerDevice}, inbox)
	s.v1Lineage = testUnifiedLineage
	s.v1Inbox = testUnifiedInboxURL
	s.now = func() time.Time { return testUnifiedNow }

	rec := v1Request(s, http.MethodGet, "/v1/decisions", testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/decisions = %d %s", rec.Code, rec.Body.String())
	}
	var list TapV1DecisionListEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Decisions) != 1 {
		t.Fatalf("expected 1 decision, got %d", len(list.Decisions))
	}
	recGet := v1Request(s, http.MethodGet, "/v1/decisions/"+list.Decisions[0].DecisionID, testV1PeerAddr, nil)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /v1/decisions/{id} = %d %s", recGet.Code, recGet.Body.String())
	}
	var got TapV1DecisionEnvelope
	if err := json.Unmarshal(recGet.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "http_v1_decision_readonly.json"))
}

// ---------------------------------------------------------------------------
// Regression tests for round-1 skeptical review findings

func TestTapV1EventsWaitNoSilentSkipTOCTOU(t *testing.T) {
	t.Run("timeout preserves snapshot cursor before post-wait append", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
		s.now = func() time.Time { return testUnifiedNow }

		if _, err := eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: testUnifiedNow,
			Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000001"},
		}); err != nil {
			t.Fatal(err)
		}

		// Append a matching event right after waitEventLogScoped returns on timeout.
		s.v1AfterEventsWait = func() {
			_, _ = eventLogAppend(qmpEvent{
				Kind: qmpEventSignalSet, At: testUnifiedNow.Add(time.Second),
				Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000002"},
			})
		}

		rec := v1Request(s, http.MethodGet, "/v1/events?wait=30ms", testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("wait timeout = %d %s", rec.Code, rec.Body.String())
		}
		var waitPage TapV1EventPage
		if err := json.Unmarshal(rec.Body.Bytes(), &waitPage); err != nil {
			t.Fatal(err)
		}
		if waitPage.TimedOut == nil || !*waitPage.TimedOut || len(waitPage.Events) != 0 {
			t.Fatalf("expected timed_out=true with 0 events, got %+v", waitPage)
		}

		s.v1AfterEventsWait = nil
		recNext := v1Request(s, http.MethodGet, "/v1/events?cursor="+waitPage.NextCursor, testV1PeerAddr, nil)
		if recNext.Code != http.StatusOK {
			t.Fatalf("follow-up poll = %d %s", recNext.Code, recNext.Body.String())
		}
		var nextPage TapV1EventPage
		if err := json.Unmarshal(recNext.Body.Bytes(), &nextPage); err != nil {
			t.Fatal(err)
		}
		if len(nextPage.Events) != 1 || nextPage.Events[0].Subject.SignalID != "sig-000000000002" {
			t.Fatalf("post-timeout event was skipped; got %+v", nextPage.Events)
		}
	})

	t.Run("wake with has_more=false preserves snapshot cursor before post-wait append", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
		s.now = func() time.Time { return testUnifiedNow }

		if _, err := eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: testUnifiedNow,
			Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000001"},
		}); err != nil {
			t.Fatal(err)
		}

		runAfter(t, 30*time.Millisecond, func() {
			_, _ = eventLogAppend(qmpEvent{
				Kind: qmpEventSignalSet, At: testUnifiedNow.Add(time.Second),
				Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000002"},
			})
		})
		s.v1AfterEventsWait = func() {
			_, _ = eventLogAppend(qmpEvent{
				Kind: qmpEventSignalSet, At: testUnifiedNow.Add(2 * time.Second),
				Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000003"},
			})
		}

		rec := v1Request(s, http.MethodGet, "/v1/events?wait=2s", testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("wait wake = %d %s", rec.Code, rec.Body.String())
		}
		var waitPage TapV1EventPage
		if err := json.Unmarshal(rec.Body.Bytes(), &waitPage); err != nil {
			t.Fatal(err)
		}
		if len(waitPage.Events) != 1 || waitPage.Events[0].Subject.SignalID != "sig-000000000002" || waitPage.HasMore {
			t.Fatalf("unexpected wake page: %+v", waitPage)
		}

		s.v1AfterEventsWait = nil
		recNext := v1Request(s, http.MethodGet, "/v1/events?cursor="+waitPage.NextCursor, testV1PeerAddr, nil)
		if recNext.Code != http.StatusOK {
			t.Fatalf("follow-up poll = %d %s", recNext.Code, recNext.Body.String())
		}
		var nextPage TapV1EventPage
		if err := json.Unmarshal(recNext.Body.Bytes(), &nextPage); err != nil {
			t.Fatal(err)
		}
		if len(nextPage.Events) != 1 || nextPage.Events[0].Subject.SignalID != "sig-000000000003" {
			t.Fatalf("post-wake event was skipped; got %+v", nextPage.Events)
		}
	})

	t.Run("empty-dir bootstrap mid-wait plus post-wait append never skips", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
		s.now = func() time.Time { return testUnifiedNow }

		runAfter(t, 30*time.Millisecond, func() {
			_, _ = eventLogAppend(qmpEvent{
				Kind: qmpEventSignalSet, At: testUnifiedNow,
				Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000011"},
			})
		})
		s.v1AfterEventsWait = func() {
			_, _ = eventLogAppend(qmpEvent{
				Kind: qmpEventSignalSet, At: testUnifiedNow.Add(time.Second),
				Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000012"},
			})
		}

		rec := v1Request(s, http.MethodGet, "/v1/events?wait=2s", testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("bootstrap wait = %d %s", rec.Code, rec.Body.String())
		}
		var waitPage TapV1EventPage
		if err := json.Unmarshal(rec.Body.Bytes(), &waitPage); err != nil {
			t.Fatal(err)
		}
		if len(waitPage.Events) != 1 || waitPage.Events[0].Subject.SignalID != "sig-000000000011" {
			t.Fatalf("unexpected bootstrap wake page: %+v", waitPage)
		}

		s.v1AfterEventsWait = nil
		recNext := v1Request(s, http.MethodGet, "/v1/events?cursor="+waitPage.NextCursor, testV1PeerAddr, nil)
		if recNext.Code != http.StatusOK {
			t.Fatalf("follow-up poll after bootstrap = %d %s", recNext.Code, recNext.Body.String())
		}
		var nextPage TapV1EventPage
		if err := json.Unmarshal(recNext.Body.Bytes(), &nextPage); err != nil {
			t.Fatal(err)
		}
		if len(nextPage.Events) != 1 || nextPage.Events[0].Subject.SignalID != "sig-000000000012" {
			t.Fatalf("post-bootstrap event was skipped; got %+v", nextPage.Events)
		}
	})

	t.Run("empty-dir timeout plus post-wait bootstrap delivers seq 1", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
		s.now = func() time.Time { return testUnifiedNow }

		s.v1AfterEventsWait = func() {
			_, _ = eventLogAppend(qmpEvent{
				Kind: qmpEventSignalSet, At: testUnifiedNow,
				Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000021"},
			})
		}

		rec := v1Request(s, http.MethodGet, "/v1/events?wait=30ms", testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("empty timeout wait = %d %s", rec.Code, rec.Body.String())
		}
		var waitPage TapV1EventPage
		if err := json.Unmarshal(rec.Body.Bytes(), &waitPage); err != nil {
			t.Fatal(err)
		}

		s.v1AfterEventsWait = nil
		recNext := v1Request(s, http.MethodGet, "/v1/events?cursor="+waitPage.NextCursor, testV1PeerAddr, nil)
		if recNext.Code != http.StatusOK {
			t.Fatalf("follow-up poll = %d %s", recNext.Code, recNext.Body.String())
		}
		var nextPage TapV1EventPage
		if err := json.Unmarshal(recNext.Body.Bytes(), &nextPage); err != nil {
			t.Fatal(err)
		}
		if len(nextPage.Events) != 1 || nextPage.Events[0].Subject.SignalID != "sig-000000000021" {
			t.Fatalf("seq 1 after empty timeout was skipped; got %+v", nextPage.Events)
		}
	})
}

func TestTapV1LeasePaginationWithScrubbedResourcePath(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	s.now = func() time.Time { return testUnifiedNow }

	// All three match leaseResourceRE; the first two contain path segments
	// scrubbed by tapV1HostPathRE in JSON display output.
	wantOrder := []string{"deploy:/var/api", "iac:/tmp/stack", "z:final"}
	wantIDs := make([]string, 0, len(wantOrder))
	for _, res := range wantOrder {
		lr, err := acquireLease(leaseAcquireRequest{
			V: qmpVersion, Resource: res, Bead: "work-0142", TTLSeconds: 600,
		}, nil, testUnifiedNow)
		if err != nil {
			t.Fatalf("acquireLease(%q): %v", res, err)
		}
		wantIDs = append(wantIDs, lr.ID)
	}

	var gotIDs []string
	var gotResources []string
	cursor := ""
	for pageNum := 0; pageNum < 5; pageNum++ {
		target := "/v1/leases?limit=1"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		rec := v1Request(s, http.MethodGet, target, testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("lease page %d: HTTP %d; body=%s", pageNum, rec.Code, rec.Body.String())
		}
		assertNoForbiddenV1Content(t, fmt.Sprintf("lease page %d", pageNum), rec.Body.String())
		if strings.Contains(rec.Body.String(), "/var/api") || strings.Contains(rec.Body.String(), "/tmp/stack") {
			t.Fatalf("lease page %d leaked raw path segment:\n%s", pageNum, rec.Body.String())
		}
		var page TapV1LeaseListEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Leases) != 1 {
			t.Fatalf("lease page %d len = %d, want 1", pageNum, len(page.Leases))
		}
		gotIDs = append(gotIDs, page.Leases[0].ID)
		gotResources = append(gotResources, page.Leases[0].Resource)
		if !page.HasMore {
			if page.NextCursor != "" {
				t.Fatalf("final lease page should not emit next_cursor, got %q", page.NextCursor)
			}
			break
		}
		cursor = page.NextCursor
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("paginated lease IDs = %v, want %v", gotIDs, wantIDs)
	}
	wantDisplay := []string{"deploy:[redacted-path]", "iac:[redacted-path]", "z:final"}
	if !slices.Equal(gotResources, wantDisplay) {
		t.Fatalf("displayed lease resources = %v, want %v", gotResources, wantDisplay)
	}
}

func TestTapV1RunEnvelopeScrubsVerifiedAndEffectsHostPaths(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)

	// 1. Goal delegation with host paths in result.verified[].field and .by.
	dlgID := "dlg-abcdef123456"
	dlgCanon := "run-g-abcdef123456"
	dlgDir := filepath.Join(dir, "delegations", dlgID)
	if err := os.MkdirAll(dlgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dlgSpec := DelegationSpec{
		Version:   delegationSchemaVersion,
		ID:        dlgID,
		Bead:      "work-0142",
		Goal:      "Verify deployment artifacts",
		CreatedAt: testUnifiedNow,
	}
	sb, _ := json.Marshal(dlgSpec)
	if err := os.WriteFile(filepath.Join(dlgDir, "spec.json"), sb, 0o600); err != nil {
		t.Fatal(err)
	}
	ev1, _ := json.Marshal(DelegationEvent{At: testUnifiedNow, State: DelegationQueued})
	ev2, _ := json.Marshal(DelegationEvent{
		At:    testUnifiedNow.Add(time.Minute),
		State: DelegationDone,
		Result: &RunResult{
			Outcome: DelegationDone,
			Summary: "verified /home/alice/summary",
			Beads:   []string{"work-0142"},
			Verified: []RunVerification{
				{
					Field: "/home/alice/secret/report.md",
					By:    "/data/worktrees/verifier-host",
					At:    testUnifiedNow.Add(30 * time.Second),
				},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(dlgDir, "events.jsonl"), append(append(ev1, '\n'), append(ev2, '\n')...), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Verb job with host paths in target, head, and evidence fields.
	jobSpec := JobSpec{
		Version:   1,
		Key:       "test-verified-effects-scrub",
		CreatedAt: testUnifiedNow.Add(time.Second),
		Request: JobRequest{
			Verb:   JobVerbMerge,
			Target: "/home/alice/repo",
			By:     "coordinator",
		},
	}
	digest, err := jobSpec.digest()
	if err != nil {
		t.Fatal(err)
	}
	jobSpec.ID = digest
	jobCanon := "run-v-" + digest
	jobDir := filepath.Join(dir, "jobs", digest)
	if err := os.MkdirAll(jobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	jb, _ := json.Marshal(jobSpec)
	if err := os.WriteFile(filepath.Join(jobDir, "job.json"), jb, 0o600); err != nil {
		t.Fatal(err)
	}
	jev1, _ := json.Marshal(jobEvent{At: testUnifiedNow, Kind: jobEventQueued, Class: -1, Level: -1, EffectiveBy: "coordinator"})
	jev2, _ := json.Marshal(jobEvent{At: testUnifiedNow.Add(time.Second), Kind: jobEventClaimed, Class: -1, Level: -1})
	jev3, _ := json.Marshal(jobEvent{At: testUnifiedNow.Add(2 * time.Second), Kind: jobEventIntent, Attempt: 1, Head: "/var/run/herdr.sock", Class: -1, Level: -1})
	jev4, _ := json.Marshal(jobEvent{
		At: testUnifiedNow.Add(3 * time.Second), Kind: jobEventOutcome,
		Result: resultOK, Head: "/Users/alice/head", BeadStatus: "/tmp/bead-status",
		PRState: "/home/alice/pr", Checks: "/data/worktrees/checks", Class: -1, Level: -1,
	})
	jev5, _ := json.Marshal(jobEvent{At: testUnifiedNow.Add(4 * time.Second), Kind: jobEventDone, Class: -1, Level: -1})
	var jBuf bytes.Buffer
	for _, line := range [][]byte{jev1, jev2, jev3, jev4, jev5} {
		jBuf.Write(line)
		jBuf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(jobDir, "events.jsonl"), jBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	s.now = func() time.Time { return testUnifiedNow.Add(time.Minute) }

	// Check GET /v1/runs/{run_id} for both runs AND GET /v1/runs list.
	for _, path := range []string{"/v1/runs/" + dlgCanon, "/v1/runs/" + jobCanon, "/v1/runs"} {
		rec := v1Request(s, http.MethodGet, path, testV1PeerAddr, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		assertNoForbiddenV1Content(t, path, body)
		for _, leaked := range []string{"/tmp/bead-status", "verifier-host", "report.md"} {
			if strings.Contains(body, leaked) {
				t.Fatalf("GET %s leaked %q:\n%s", path, leaked, body)
			}
		}
	}

	recDlg := v1Request(s, http.MethodGet, "/v1/runs/"+dlgCanon, testV1PeerAddr, nil)
	var dlgEnv WorkRunEnvelope
	if err := json.Unmarshal(recDlg.Body.Bytes(), &dlgEnv); err != nil {
		t.Fatal(err)
	}
	if dlgEnv.Result == nil || len(dlgEnv.Result.Verified) != 1 ||
		dlgEnv.Result.Verified[0].Field != "[redacted-path]" || dlgEnv.Result.Verified[0].By != "[redacted-path]" {
		t.Fatalf("expected scrubbed Result.Verified, got %+v", dlgEnv.Result)
	}

	recJob := v1Request(s, http.MethodGet, "/v1/runs/"+jobCanon, testV1PeerAddr, nil)
	var jobEnv WorkRunEnvelope
	if err := json.Unmarshal(recJob.Body.Bytes(), &jobEnv); err != nil {
		t.Fatal(err)
	}
	if len(jobEnv.Effects) != 1 || jobEnv.Effects[0].Target != "[redacted-path]" ||
		jobEnv.Effects[0].Head != "[redacted-path]" || jobEnv.Effects[0].Evidence == nil ||
		jobEnv.Effects[0].Evidence.BeadStatus != "[redacted-path]" ||
		jobEnv.Effects[0].Evidence.PRState != "[redacted-path]" ||
		jobEnv.Effects[0].Evidence.Checks != "[redacted-path]" ||
		jobEnv.Effects[0].Evidence.Head != "[redacted-path]" {
		t.Fatalf("expected scrubbed Effects target/head/evidence, got %+v", jobEnv.Effects)
	}
}

func TestTapV1LongPollRecheckCadenceAndPreEmitRevocation(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	var whoisCalls atomic.Int32
	var allowed atomic.Bool
	allowed.Store(true)

	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	s.v1SSETick = 120 * time.Millisecond
	s.tapPolicy = func() (TapConfig, error) {
		if allowed.Load() {
			return TapConfig{Enabled: true, Devices: []string{testV1PeerDevice}}, nil
		}
		return TapConfig{Enabled: true, Devices: []string{testV1Peer2Device}}, nil
	}
	origWhois := s.whois
	s.whois = func(ip string) (tapIdentity, error) {
		whoisCalls.Add(1)
		return origWhois(ip)
	}

	// 1. 180ms idle wait with 120ms recheck cadence: open + 1 periodic tick + final pre-emit = <= 4 calls (not ~25).
	rec := v1Request(s, http.MethodGet, "/v1/events?wait=180ms", testV1PeerAddr, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("idle wait = %d %s", rec.Code, rec.Body.String())
	}
	if calls := whoisCalls.Load(); calls < 2 || calls > 5 {
		t.Fatalf("expected throttled whois calls in [2,5] during 180ms wait, got %d", calls)
	}

	// 2. Even if revocation occurs immediately before emitting a woke event (inside
	//    the throttle window), the unthrottled pre-emit check rejects with 403 + zero leak.
	runAfter(t, 25*time.Millisecond, func() {
		_, _ = eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: testUnifiedNow,
			Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-secret000001"},
		})
	})
	s.v1AfterEventsWait = func() {
		allowed.Store(false)
	}
	recRevoked := v1Request(s, http.MethodGet, "/v1/events?wait=2s", testV1PeerAddr, nil)
	if recRevoked.Code != http.StatusForbidden {
		t.Fatalf("pre-emit revoked wait = %d, want 403; body=%s", recRevoked.Code, recRevoked.Body.String())
	}
	if strings.Contains(recRevoked.Body.String(), "sig-secret000001") {
		t.Fatalf("pre-emit revoked wait leaked event payload:\n%s", recRevoked.Body.String())
	}
}

func TestTapV1SignalPaginationParentChildAndHyphenBeads(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
	s.now = func() time.Time { return testUnifiedNow }

	// '.' (0x2E) and '-' (0x2D) sort before '/' (0x2F), so naive joined-string
	// filtering ("work-1.1/deploy" <= "work-1/deploy") would drop child and
	// hyphen-extended beads across page boundaries.
	inputs := []struct {
		bead string
		name string
	}{
		{"work-2", "alpha"},
		{"work-1.1", "deploy"},
		{"work-1", "beta"},
		{"work-1-sub", "deploy"},
		{"work-1", "alpha"},
		{"work-1.2", "checks"},
	}
	for _, in := range inputs {
		if _, _, err := emitSignal(signalEmitRequest{
			V: qmpVersion, Bead: in.bead, Name: in.name, Value: "green", Source: signalAsserted,
		}, nil, testUnifiedNow); err != nil {
			t.Fatalf("emitSignal(%s/%s): %v", in.bead, in.name, err)
		}
	}

	// Exact tuple order from listSignals(""):
	// work-1/alpha, work-1/beta, work-1-sub/deploy, work-1.1/deploy, work-1.2/checks, work-2/alpha
	wantOrder := []string{
		"work-1/alpha",
		"work-1/beta",
		"work-1-sub/deploy",
		"work-1.1/deploy",
		"work-1.2/checks",
		"work-2/alpha",
	}

	for _, pageSize := range []int{1, 2} {
		t.Run(fmt.Sprintf("limit=%d", pageSize), func(t *testing.T) {
			var got []string
			cursor := ""
			for pageNum := 0; pageNum < 10; pageNum++ {
				target := fmt.Sprintf("/v1/signals?limit=%d", pageSize)
				if cursor != "" {
					target += "&cursor=" + cursor
				}
				rec := v1Request(s, http.MethodGet, target, testV1PeerAddr, nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("page %d: HTTP %d; body=%s", pageNum, rec.Code, rec.Body.String())
				}
				var page TapV1SignalListEnvelope
				if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
					t.Fatal(err)
				}
				if len(page.Signals) == 0 || len(page.Signals) > pageSize {
					t.Fatalf("page %d len = %d, want 1..%d", pageNum, len(page.Signals), pageSize)
				}
				for _, sig := range page.Signals {
					got = append(got, sig.Bead+"/"+sig.Name)
				}
				if !page.HasMore {
					if page.NextCursor != "" {
						t.Fatalf("final page should not emit next_cursor, got %q", page.NextCursor)
					}
					break
				}
				if page.NextCursor == "" {
					t.Fatalf("page %d has_more=true without next_cursor", pageNum)
				}
				cursor = page.NextCursor
			}
			if !slices.Equal(got, wantOrder) {
				t.Fatalf("paginated signals = %v, want %v", got, wantOrder)
			}
		})
	}

	// Malformed LastKey inside an otherwise valid cursor must fail closed with 400 cursor_invalid.
	lineage, err := s.v1ResolveLineage()
	if err != nil {
		t.Fatal(err)
	}
	bounds, err := s.v1ListCursorBounds(lineage)
	if err != nil {
		t.Fatal(err)
	}
	scope := s.v1CursorScope(tapIdentity{Device: testV1PeerDevice}, s.cfg, cursorStreamSignals, "addr_asc", v1FilterHash("bead="))
	badTok, _, err := s.sealTapV1Cursor(scope, bounds, 0, "../evil/bad name", testUnifiedNow)
	if err != nil {
		t.Fatal(err)
	}
	recBad := v1Request(s, http.MethodGet, "/v1/signals?cursor="+badTok, testV1PeerAddr, nil)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("bad signal LastKey = %d, want 400; body=%s", recBad.Code, recBad.Body.String())
	}
	if env := decodeV1Error(t, recBad); env.Error.Code != qmpCursorInvalid {
		t.Fatalf("code = %q, want cursor_invalid", env.Error.Code)
	}
}

func TestTapV1LongPollErrorChecksRevocationFirst(t *testing.T) {
	t.Run("run wait error after mid-wait revocation inside throttle window returns 403", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_STATE_DIR", dir)

		dlgID := "dlg-beef12345678"
		dlgCanon := "run-g-beef12345678"
		dlgDir := filepath.Join(dir, "delegations", dlgID)
		if err := os.MkdirAll(dlgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		sb, _ := json.Marshal(DelegationSpec{
			Version:   delegationSchemaVersion,
			ID:        dlgID,
			Bead:      "work-0142",
			Goal:      "Wait on active run",
			CreatedAt: testUnifiedNow,
		})
		if err := os.WriteFile(filepath.Join(dlgDir, "spec.json"), sb, 0o600); err != nil {
			t.Fatal(err)
		}
		ev1, _ := json.Marshal(DelegationEvent{At: testUnifiedNow, State: DelegationQueued})
		if err := os.WriteFile(filepath.Join(dlgDir, "events.jsonl"), append(ev1, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}

		var allowed atomic.Bool
		allowed.Store(true)
		s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
		s.v1SSETick = 2 * time.Second // keep revocation inside the throttle window
		s.tapPolicy = func() (TapConfig, error) {
			if allowed.Load() {
				return TapConfig{Enabled: true, Devices: []string{testV1PeerDevice}}, nil
			}
			return TapConfig{Enabled: true, Devices: []string{testV1Peer2Device}}, nil
		}

		runAfter(t, 25*time.Millisecond, func() {
			// Revoke device AND corrupt events.jsonl so waitRunByRef returns 503 inside the 2s throttle window.
			allowed.Store(false)
			_ = os.WriteFile(filepath.Join(dlgDir, "events.jsonl"), []byte("{corrupt\n"), 0o600)
		})

		rec := v1Request(s, http.MethodGet, "/v1/runs/"+dlgCanon+"?wait=2s", testV1PeerAddr, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("revoked run wait error = %d, want 403; body=%s", rec.Code, rec.Body.String())
		}
		if env := decodeV1Error(t, rec); env.Error.Code != qmpNotAuthorized {
			t.Fatalf("code = %q, want not_authorized", env.Error.Code)
		}
		texts := readJournalTexts(t)
		if len(texts) == 0 || !strings.HasPrefix(texts[len(texts)-1], "TAP REFUSED: ") {
			t.Fatalf("expected TAP REFUSED: in journal, got %v", texts)
		}
	})

	t.Run("events wait error after mid-wait revocation inside throttle window returns 403", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("QUARTERMASTER_STATE_DIR", dir)

		if _, err := eventLogAppend(qmpEvent{
			Kind: qmpEventSignalSet, At: testUnifiedNow,
			Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000001"},
		}); err != nil {
			t.Fatal(err)
		}

		var allowed atomic.Bool
		allowed.Store(true)
		s := newTestV1Server(t, []string{testV1PeerDevice}, nil)
		s.now = func() time.Time { return testUnifiedNow }
		s.v1SSETick = 2 * time.Second // keep revocation inside the throttle window
		s.tapPolicy = func() (TapConfig, error) {
			if allowed.Load() {
				return TapConfig{Enabled: true, Devices: []string{testV1PeerDevice}}, nil
			}
			return TapConfig{Enabled: true, Devices: []string{testV1Peer2Device}}, nil
		}

		recInit := v1Request(s, http.MethodGet, "/v1/events", testV1PeerAddr, nil)
		if recInit.Code != http.StatusOK {
			t.Fatalf("init poll = %d %s", recInit.Code, recInit.Body.String())
		}
		var initPage TapV1EventPage
		if err := json.Unmarshal(recInit.Body.Bytes(), &initPage); err != nil {
			t.Fatal(err)
		}

		runAfter(t, 25*time.Millisecond, func() {
			// Revoke device AND bump epoch so waitEventLogScoped returns 410 cursor_expired inside the 2s throttle window.
			allowed.Store(false)
			metaPath := filepath.Join(dir, "events", "meta.json")
			raw, err := os.ReadFile(metaPath)
			if err != nil {
				return
			}
			var meta eventLogMeta
			if err := json.Unmarshal(raw, &meta); err != nil {
				return
			}
			meta.Epoch += "-bumped"
			updated, _ := json.Marshal(meta)
			_ = os.WriteFile(metaPath, updated, 0o600)
			_, _ = eventLogAppend(qmpEvent{
				Kind: qmpEventSignalSet, At: testUnifiedNow.Add(time.Second),
				Audience: []string{"coordinator"}, Subject: qmpSubject{Bead: "work-0142", Signal: "sig-000000000002"},
			})
		})

		rec := v1Request(s, http.MethodGet, "/v1/events?cursor="+initPage.NextCursor+"&wait=2s", testV1PeerAddr, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("revoked events wait error = %d, want 403; body=%s", rec.Code, rec.Body.String())
		}
		if env := decodeV1Error(t, rec); env.Error.Code != qmpNotAuthorized {
			t.Fatalf("code = %q, want not_authorized", env.Error.Code)
		}
		texts := readJournalTexts(t)
		if len(texts) == 0 || !strings.HasPrefix(texts[len(texts)-1], "TAP REFUSED: ") {
			t.Fatalf("expected TAP REFUSED: in journal, got %v", texts)
		}
	})
}

func v1JSONPost(s *tapServer, path, body, remoteAddr string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remoteAddr
	s.handler().ServeHTTP(rec, req)
	return rec
}

func TestV2AuthB_T2aLiteralRouteAbsenceAndZeroNonces(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", dir)

	b := Bead{
		ID:     "work-0142",
		Status: StatusNeedsMe,
		Notes:  "QUESTION: Proceed with rollout? Recommendation: 1 — safe.\nOPTIONS:\n1. Proceed\n2. Hold\nCLASS: 5 — dev rollout",
	}
	inbox := &tapInboxEnv{
		active: func() ([]Bead, error) { return []Bead{b}, nil },
		agents: func() ([]Agent, error) { return nil, nil },
	}
	s := newTestV1Server(t, []string{testV1PeerDevice}, inbox)
	s.now = func() time.Time { return time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC) }

	routes := s.v1RegisteredRoutes(s.cfg)
	for _, r := range routes {
		if strings.Contains(r, "/confirm") || strings.Contains(r, "/answer") || strings.HasPrefix(r, "POST ") {
			t.Fatalf("T2a registered forbidden route %q in %v", r, routes)
		}
	}

	decID := "dec-3e4f5a6b7c8d"
	held := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodPost, "/v1/decisions/" + decID + "/confirm", http.StatusNotFound},
		{http.MethodPost, "/v1/decisions/" + decID + "/answer", http.StatusNotFound},
		{http.MethodPost, "/v1/runs", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/runs/run-a-1960e5d726649a4b24f6320e4451a295/cancel", http.StatusNotFound},
	}
	for _, tc := range held {
		rec := v1Request(s, tc.method, tc.path, testV1PeerAddr, nil)
		if rec.Code != tc.want {
			t.Fatalf("T2a %s %s = %d, want %d; body=%s", tc.method, tc.path, rec.Code, tc.want, rec.Body.String())
		}
		recSelf := v1Request(s, tc.method, tc.path, testV1HostAddr, nil)
		if recSelf.Code != http.StatusForbidden {
			t.Fatalf("T2a self-host %s %s = %d, want 403", tc.method, tc.path, recSelf.Code)
		}
	}

	recList := v1Request(s, http.MethodGet, "/v1/decisions", testV1PeerAddr, nil)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /v1/decisions = %d %s", recList.Code, recList.Body.String())
	}
	var listEnv TapV1DecisionListEnvelope
	if err := json.Unmarshal(recList.Body.Bytes(), &listEnv); err != nil {
		t.Fatal(err)
	}
	if len(listEnv.Decisions) != 1 {
		t.Fatalf("decisions len = %d, want 1", len(listEnv.Decisions))
	}
	gotID := listEnv.Decisions[0].DecisionID
	recGet := v1Request(s, http.MethodGet, "/v1/decisions/"+gotID, testV1PeerAddr, nil)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /v1/decisions/%s = %d %s", gotID, recGet.Code, recGet.Body.String())
	}
	var rawObj map[string]any
	if err := json.Unmarshal(recGet.Body.Bytes(), &rawObj); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"presentation_nonce", "presentation_nonce_expires_at", "challenge_id", "confirm_nonce"} {
		if _, exists := rawObj[forbidden]; exists {
			t.Fatalf("T2a GET /v1/decisions/%s leaked %q: %s", gotID, forbidden, recGet.Body.String())
		}
	}
	if rawObj["answerable_via_v1"] != false {
		t.Fatalf("T2a answerable_via_v1 = %v, want false", rawObj["answerable_via_v1"])
	}
	if len(s.v1Presentations) != 0 {
		t.Fatalf("T2a GET minted %d presentation nonces, want 0", len(s.v1Presentations))
	}
}

func newTestT2bHarness(t *testing.T, now time.Time) (
	*tapServer,
	*waitauthority.Engine,
	*waitauthority.MemoryStore,
	*waitauthority.FixedClock,
	ed25519.PrivateKey,
) {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	meta := waitauthority.InstallationMeta{
		InstallationID:   "inst-auth-1",
		HistoryLineage:   "inst-auth-0000000000000001",
		Epoch:            1,
		Mode:             waitauthority.AuthorityGrade(WorkAuthorityV2),
		MinVersion:       1,
		FenceTerm:        1,
		CommitPos:        1,
		Barrier:          waitauthority.BarrierActive,
		ContinuityProved: true,
	}
	snap := waitauthority.NewStateSnapshot(meta)
	snap.Beads["work-0142"] = &waitauthority.BeadRecord{
		BeadID:      "work-0142",
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusNeedsMe,
	}
	store := waitauthority.NewMemoryStore(snap)
	wit, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatal(err)
	}
	clk := waitauthority.NewFixedClock(now)
	custody := waitauthority.CustodyConfig{
		MechanismAConfigured: true,
		MechanismAKeys: map[string]waitauthority.PinnedOperatorKey{
			"op-key-choice-1": {
				OperatorChannelID: "op-key-choice-1",
				Scope:             waitauthority.ScopeHumanChoice,
				Algorithm:         "ed25519",
				PublicKey:         pub,
				OperatorName:      "operator",
			},
		},
		RemoteDevices: map[string]waitauthority.RemoteDeviceConfig{
			testV1PeerDevice: {
				DeviceID:                  testV1PeerDevice,
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: true,
				AllowedScopes:             []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice},
			},
			testV1Peer2Device: {
				DeviceID:                  testV1Peer2Device,
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: false,
				AllowedScopes:             []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice},
			},
		},
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{Custody: custody}, store, wit, clk)
	if err != nil {
		t.Fatal(err)
	}

	s := newTestV1Server(t, []string{testV1PeerDevice, testV1Peer2Device}, nil)
	s.setTapConfig(TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice, testV1Peer2Device},
		V1DecisionAnswerEnabled:  true,
		ExclusiveNonAgentDevices: []string{testV1PeerDevice},
	})
	s.now = func() time.Time { tNow, _ := clk.Now(); return tNow }
	s.v1Authority = eng
	s.v1FenceTerm = 1
	return s, eng, store, clk, priv
}

func publishTestT2bDecision(t *testing.T, eng *waitauthority.Engine, decID string, rev int, expiresAt time.Time) *waitauthority.DecisionRecord {
	t.Helper()
	terms := &waitauthority.DecisionTermsV1{
		SchemaVersion:        1,
		ManifestKind:         "decision_terms_v1",
		InstallationID:       "inst-auth-1",
		HistoryLineage:       "inst-auth-0000000000000001",
		BeadID:               "work-0142",
		BeadIncarnation:      1,
		SupersedesDecisionID: "dec-000000000001",
		SupersedesRev:        1,
		SuccessorDecisionID:  decID,
		SuccessorRev:         1,
		QuestionKind:         "decision",
		Text:                 "Proceed with deployment?",
		AllowedTextMode:      "comment_only",
		OrderIsPriority:      false,
		Options: []waitauthority.DecisionOptionV1{
			{OptionID: "opt-1", Ordinal: 1, Label: "Proceed", Description: "Go ahead", ActionKind: "proceed", ActionClass: 5, EffectSlotIDs: []string{}},
			{OptionID: "opt-2", Ordinal: 2, Label: "Hold", Description: "Wait", ActionKind: "hold", ActionClass: 2, EffectSlotIDs: []string{}},
		},
		Recommendation: &waitauthority.RecommendationV1{OptionID: "opt-1", Rationale: "All checks green"},
		Reasons:        []string{"ready"},
		ActorBinding:   waitauthority.ActorBindingV1{ChannelScope: "operator_only", OwnerActor: "coordinator"},
		TargetBinding:  waitauthority.TargetBindingV1{TargetKind: "bead", TargetRef: "work-0142", TargetAttempt: 1},
		ClassAndCounts: waitauthority.ClassAndCountsV1{StatedClass: 5, ComputedFloorClass: 5, OptionCount: 2, EffectSlotCount: 0},
		Policy: waitauthority.PolicyV1{
			AutonomyLevelCeiling: 5,
			HumanOnly:            true,
			Critical:             false,
			PolicyDigest:         waitauthority.SHA256Digest([]byte("policy-v1")),
		},
		ObligationBindings: []string{},
	}
	rawTerms, err := json.Marshal(terms)
	if err != nil {
		t.Fatal(err)
	}
	parsedAny, err := waitauthority.StrictParseJSON(rawTerms)
	if err != nil {
		t.Fatal(err)
	}
	canon, err := waitauthority.CanonicalJSONUTF8(parsedAny)
	if err != nil {
		t.Fatal(err)
	}
	dec, perr := eng.PublishDecision(context.Background(), waitauthority.PublishDecisionRequest{
		FenceTerm:           1,
		Ingress:             waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true},
		DecisionID:          decID,
		Rev:                 rev,
		BeadID:              "work-0142",
		TargetRef:           "work-0142",
		TargetAttempt:       1,
		AuthDigest:          waitauthority.SHA256Digest(canon),
		CanonicalTermsBytes: canon,
		Terms:               terms,
		ExpiresAt:           &expiresAt,
		OwnerActor:          "coordinator",
		AllowedTextMode:     "comment_only",
		HumanOnly:           true,
		Class:               5,
	})
	if perr != nil {
		t.Fatalf("PublishDecision(%s@%d): %v", decID, rev, perr)
	}
	return dec
}

func TestV2AuthB_T2bTwoTokenConfirmAnswerSharedDeviceAnd5mExpiry(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	decExp := t0.Add(60 * time.Minute)
	s, eng, store, clk, priv := newTestT2bHarness(t, t0)
	dec1 := publishTestT2bDecision(t, eng, "dec-5c6d7e8f9a0b", 1, decExp)

	recGet := v1Request(s, http.MethodGet, "/v1/decisions/"+dec1.DecisionID, testV1PeerAddr, nil)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET decision = %d %s", recGet.Code, recGet.Body.String())
	}
	var decEnv TapV1DecisionEnvelope
	if err := json.Unmarshal(recGet.Body.Bytes(), &decEnv); err != nil {
		t.Fatal(err)
	}
	if !decEnv.AnswerableViaV1 || decEnv.PresentationNonce == "" || decEnv.PresentationNonceExpiresAt == nil {
		t.Fatalf("GET T2b decision missing presentation_nonce: %+v", decEnv)
	}
	if wantExp := t0.Add(15 * time.Minute); !decEnv.PresentationNonceExpiresAt.Equal(wantExp) {
		t.Fatalf("presentation_nonce_expires_at = %v, want %v", decEnv.PresentationNonceExpiresAt, wantExp)
	}

	snapBefore := store.Snapshot().Clone()
	recSharedConfirm := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/confirm",
		fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option","option_id":"opt-1"}`, decEnv.PresentationNonce),
		testV1Peer2Addr)
	if recSharedConfirm.Code != http.StatusForbidden {
		t.Fatalf("shared device confirm = %d %s, want 403", recSharedConfirm.Code, recSharedConfirm.Body.String())
	}
	sharedErr := decodeV1Error(t, recSharedConfirm)
	if sharedErr.Error.Code != qmpNotAuthorized ||
		sharedErr.Error.Details["reason"] != "shared_device_requires_operator_proof" ||
		sharedErr.Error.Details["exclusive_non_agent_endpoint"] != false ||
		sharedErr.Error.Details["tailnet_whois_matched"] != true ||
		sharedErr.Error.Details["fc2_self_host_excluded"] != true {
		t.Fatalf("shared device error = %+v", sharedErr.Error)
	}
	if _, leaked := sharedErr.Error.Details["decision_id"]; leaked {
		t.Fatalf("shared device refusal leaked decision_id: %+v", sharedErr.Error.Details)
	}
	if !store.Snapshot().Equal(snapBefore) {
		t.Fatalf("shared device refusal mutated store")
	}

	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"spoofed actor on confirm", "/v1/decisions/" + dec1.DecisionID + "/confirm", `{"v":1,"actor":"operator","expect_rev":1,"presentation_nonce":"x","choice_tag":"option","option_id":"opt-1"}`},
		{"spoofed by on answer", "/v1/decisions/" + dec1.DecisionID + "/answer", `{"v":1,"by":"human","idempotency_key":"k1","expect_rev":1,"presentation_nonce":"x","challenge_id":"chg-000000000001","confirm_nonce":"nonce-0123456789abcdef","choice_tag":"option","option_id":"opt-1"}`},
		{"supersede forbidden on T2b", "/v1/decisions/" + dec1.DecisionID + "/confirm", `{"v":1,"disposition":"supersede","expect_rev":1,"presentation_nonce":"x","choice_tag":"option","option_id":"opt-1"}`},
		{"RAN obligation forbidden on T2b", "/v1/decisions/" + dec1.DecisionID + "/answer", `{"v":1,"obligation_id":"obl-112233445566","idempotency_key":"k1","expect_rev":1,"presentation_nonce":"x","challenge_id":"chg-000000000001","confirm_nonce":"nonce-0123456789abcdef","choice_tag":"option","option_id":"opt-1"}`},
		{"CLOSE verb forbidden on T2b", "/v1/decisions/" + dec1.DecisionID + "/answer", `{"v":1,"verb":"CLOSE","idempotency_key":"k1","expect_rev":1,"presentation_nonce":"x","challenge_id":"chg-000000000001","confirm_nonce":"nonce-0123456789abcdef","choice_tag":"option","option_id":"opt-1"}`},
		{"duplicate key rejected", "/v1/decisions/" + dec1.DecisionID + "/confirm", `{"v":1,"v":1,"expect_rev":1,"presentation_nonce":"x","choice_tag":"option","option_id":"opt-1"}`},
	} {
		rec := v1JSONPost(s, tc.path, tc.body, testV1PeerAddr)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s, want 400", tc.name, rec.Code, rec.Body.String())
		}
	}

	recConf := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/confirm",
		fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option_with_comment","option_id":"opt-1","comment":"ship to staging first"}`, decEnv.PresentationNonce),
		testV1PeerAddr)
	if recConf.Code != http.StatusOK {
		t.Fatalf("exclusive confirm = %d %s", recConf.Code, recConf.Body.String())
	}
	var conf tapV1ConfirmResponse
	if err := json.Unmarshal(recConf.Body.Bytes(), &conf); err != nil {
		t.Fatal(err)
	}
	if !conf.ActionExpiresAt.Equal(t0.Add(5 * time.Minute)) {
		t.Fatalf("action_expires_at = %v, want %v", conf.ActionExpiresAt, t0.Add(5*time.Minute))
	}

	recBadComment := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/answer",
		fmt.Sprintf(`{"v":1,"idempotency_key":"ans-bad-comment","expect_rev":1,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"option_with_comment","option_id":"opt-1","comment":"TAMPERED comment"}`,
			decEnv.PresentationNonce, conf.ChallengeID, conf.ConfirmNonce),
		testV1PeerAddr)
	if recBadComment.Code != http.StatusForbidden {
		t.Fatalf("comment mismatch = %d %s, want 403", recBadComment.Code, recBadComment.Body.String())
	}
	if errEnv := decodeV1Error(t, recBadComment); errEnv.Error.Details["reason"] != "operator_proof_payload_mismatch" {
		t.Fatalf("comment mismatch details = %+v", errEnv.Error.Details)
	}

	for _, expTime := range []time.Time{t0.Add(5 * time.Minute), t0.Add(6 * time.Minute)} {
		clk.Set(expTime)
		recExp := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/answer",
			fmt.Sprintf(`{"v":1,"idempotency_key":"ans-exp-%d","expect_rev":1,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"option_with_comment","option_id":"opt-1","comment":"ship to staging first"}`,
				expTime.Minute(), decEnv.PresentationNonce, conf.ChallengeID, conf.ConfirmNonce),
			testV1PeerAddr)
		if recExp.Code != http.StatusGone {
			t.Fatalf("at %v: answer = %d %s, want 410", expTime, recExp.Code, recExp.Body.String())
		}
		errEnv := decodeV1Error(t, recExp)
		if errEnv.Error.Code != qmpNonceExpired || errEnv.Error.Details["expired_token"] != "action_confirm_nonce" || errEnv.Error.Details["decision_state"] != "open" {
			t.Fatalf("at %v: error = %+v, want 410 nonce_expired action_confirm_nonce", expTime, errEnv.Error)
		}
	}
	if len(store.Snapshot().Receipts) != 0 {
		t.Fatalf("expired attempts minted %d receipts, want 0", len(store.Snapshot().Receipts))
	}

	clk.Set(t0.Add(6*time.Minute + 10*time.Second))
	recConf2 := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/confirm",
		fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option_with_comment","option_id":"opt-1","comment":"ship to staging first"}`, decEnv.PresentationNonce),
		testV1PeerAddr)
	if recConf2.Code != http.StatusOK {
		t.Fatalf("confirm2 = %d %s", recConf2.Code, recConf2.Body.String())
	}
	var conf2 tapV1ConfirmResponse
	if err := json.Unmarshal(recConf2.Body.Bytes(), &conf2); err != nil {
		t.Fatal(err)
	}
	if _, perr := eng.RegisterObligation(context.Background(), waitauthority.RegisterObligationRequest{
		FenceTerm:     1,
		Ingress:       waitauthority.IngressContext{Authenticated: true, PrincipalID: "worker:work-0142", LookupEntitled: true},
		ObligationID:  "obl-112233445566",
		BeadID:        "work-0142",
		Issuer:        "worker:work-0142",
		TargetRef:     "work-0142",
		CommandDigest: waitauthority.SHA256Digest([]byte("aws sso login")),
	}); perr != nil {
		t.Fatalf("RegisterObligation: %v", perr)
	}
	recRunBlocked := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/answer",
		fmt.Sprintf(`{"v":1,"idempotency_key":"ans-run-blocked","expect_rev":1,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"option_with_comment","option_id":"opt-1","comment":"ship to staging first"}`,
			decEnv.PresentationNonce, conf2.ChallengeID, conf2.ConfirmNonce),
		testV1PeerAddr)
	if recRunBlocked.Code != http.StatusConflict {
		t.Fatalf("pending RUN answer = %d %s, want 409", recRunBlocked.Code, recRunBlocked.Body.String())
	}
	if errEnv := decodeV1Error(t, recRunBlocked); errEnv.Error.Code != qmpPendingObligation || errEnv.Error.Details["receipt_count"] != float64(0) {
		t.Fatalf("pending RUN error = %+v, want pending_obligation receipt_count=0", errEnv.Error)
	}
	if len(store.Snapshot().Receipts) != 0 {
		t.Fatalf("pending RUN minted receipt")
	}

	s2, eng2, _, clk2, priv2 := newTestT2bHarness(t, t0)
	_ = priv
	dec2 := publishTestT2bDecision(t, eng2, "dec-7a8b9c0d1e2f", 1, decExp)
	recGet2 := v1Request(s2, http.MethodGet, "/v1/decisions/"+dec2.DecisionID, testV1PeerAddr, nil)
	var decEnv2 TapV1DecisionEnvelope
	if err := json.Unmarshal(recGet2.Body.Bytes(), &decEnv2); err != nil {
		t.Fatal(err)
	}
	recConfOK := v1JSONPost(s2, "/v1/decisions/"+dec2.DecisionID+"/confirm",
		fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option_with_comment","option_id":"opt-1","comment":"ship now"}`, decEnv2.PresentationNonce),
		testV1PeerAddr)
	if recConfOK.Code != http.StatusOK {
		t.Fatalf("confirm ok = %d %s", recConfOK.Code, recConfOK.Body.String())
	}
	var confOK tapV1ConfirmResponse
	if err := json.Unmarshal(recConfOK.Body.Bytes(), &confOK); err != nil {
		t.Fatal(err)
	}
	clk2.Set(t0.Add(4*time.Minute + 59*time.Second))
	ansBody := fmt.Sprintf(`{"v":1,"idempotency_key":"ans-ok-1","expect_rev":1,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"option_with_comment","option_id":"opt-1","comment":"ship now"}`,
		decEnv2.PresentationNonce, confOK.ChallengeID, confOK.ConfirmNonce)
	recAns := v1JSONPost(s2, "/v1/decisions/"+dec2.DecisionID+"/answer", ansBody, testV1PeerAddr)
	if recAns.Code != http.StatusOK {
		t.Fatalf("exclusive answer at 4m59s = %d %s", recAns.Code, recAns.Body.String())
	}
	recReplay := v1JSONPost(s2, "/v1/decisions/"+dec2.DecisionID+"/answer", ansBody, testV1PeerAddr)
	if recReplay.Code != http.StatusOK || recReplay.Body.String() != recAns.Body.String() {
		t.Fatalf("idempotent replay = %d, mismatch", recReplay.Code)
	}
	conflictBody := fmt.Sprintf(`{"v":1,"idempotency_key":"ans-ok-1","expect_rev":1,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"option","option_id":"opt-2"}`,
		decEnv2.PresentationNonce, confOK.ChallengeID, confOK.ConfirmNonce)
	recConflict := v1JSONPost(s2, "/v1/decisions/"+dec2.DecisionID+"/answer", conflictBody, testV1PeerAddr)
	if recConflict.Code != http.StatusConflict || decodeV1Error(t, recConflict).Error.Code != qmpKeyConflict {
		t.Fatalf("key conflict = %d %s, want 409 key_conflict", recConflict.Code, recConflict.Body.String())
	}

	s3, eng3, _, clk3, priv3 := newTestT2bHarness(t, t0)
	_ = priv2
	dec3 := publishTestT2bDecision(t, eng3, "dec-9a8b7c6d5e4f", 1, decExp)
	clk3.Set(t0)
	recGet3 := v1Request(s3, http.MethodGet, "/v1/decisions/"+dec3.DecisionID, testV1Peer2Addr, nil)
	if recGet3.Code != http.StatusOK {
		t.Fatalf("shared GET dec3 = %d %s", recGet3.Code, recGet3.Body.String())
	}
	var decEnv3 TapV1DecisionEnvelope
	if err := json.Unmarshal(recGet3.Body.Bytes(), &decEnv3); err != nil {
		t.Fatal(err)
	}
	recConf3 := v1JSONPost(s3, "/v1/decisions/"+dec3.DecisionID+"/confirm",
		fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option","option_id":"opt-1","operator_channel_id":"op-key-choice-1"}`, decEnv3.PresentationNonce),
		testV1Peer2Addr)
	if recConf3.Code != http.StatusOK {
		t.Fatalf("shared Mechanism-A confirm = %d %s", recConf3.Code, recConf3.Body.String())
	}
	var conf3 tapV1ConfirmResponse
	if err := json.Unmarshal(recConf3.Body.Bytes(), &conf3); err != nil {
		t.Fatal(err)
	}
	preimage, err := waitauthority.CanonicalSigningBytes(waitauthority.ScopeHumanChoice, map[string]any{
		"auth_digest":              dec3.AuthDigest,
		"bead_id":                  dec3.BeadID,
		"bead_incarnation":         dec3.BeadIncarnation,
		"challenge_id":             conf3.ChallengeID,
		"choice_tag":               "option",
		"comment_digest":           nil,
		"comment_present":          false,
		"confirm_nonce":            conf3.ConfirmNonce,
		"decision_id":              dec3.DecisionID,
		"disposition":              "answer",
		"expires_at":               conf3.ActionExpiresAt.UTC().Format(time.RFC3339),
		"history_lineage":          "inst-auth-0000000000000001",
		"installation_id":          "inst-auth-1",
		"issued_at":                conf3.ActionIssuedAt.UTC().Format(time.RFC3339),
		"operator_channel_id":      "op-key-choice-1",
		"option_id_or_text_digest": "opt-1",
		"reason_digest":            nil,
		"rev":                      1,
		"successor_terms_digest":   nil,
		"target_ref":               dec3.TargetRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv3, preimage)
	sharedAnsBody := fmt.Sprintf(`{"v":1,"idempotency_key":"ans-shared-a-1","expect_rev":1,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"option","option_id":"opt-1","operator_proof":{"operator_channel_id":"op-key-choice-1","algorithm":"ed25519","signature_base64":%q}}`,
		decEnv3.PresentationNonce, conf3.ChallengeID, conf3.ConfirmNonce, base64.StdEncoding.EncodeToString(sig))
	recSharedAns := v1JSONPost(s3, "/v1/decisions/"+dec3.DecisionID+"/answer", sharedAnsBody, testV1Peer2Addr)
	if recSharedAns.Code != http.StatusOK {
		t.Fatalf("shared Mechanism-A answer = %d %s", recSharedAns.Code, recSharedAns.Body.String())
	}
	var carrierAck map[string]any
	if err := json.Unmarshal(recSharedAns.Body.Bytes(), &carrierAck); err != nil {
		t.Fatal(err)
	}
	if carrierAck["status"] != "accepted" || carrierAck["operation_scope"] != "human_choice" || carrierAck["challenge_id"] != conf3.ChallengeID {
		t.Fatalf("shared Mechanism-A carrier ack = %+v", carrierAck)
	}
	if len(carrierAck) != 8 {
		t.Fatalf("Tier (b) carrier ack key count = %d, want 8: %+v", len(carrierAck), carrierAck)
	}
}

func TestV2AuthB_T2bSecurityRegressions(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	decExp := t0.Add(60 * time.Minute)

	signChoice := func(priv ed25519.PrivateKey, dec *waitauthority.DecisionRecord, conf tapV1ConfirmResponse, chID, optID string) string {
		pre, err := waitauthority.CanonicalSigningBytes(waitauthority.ScopeHumanChoice, map[string]any{
			"auth_digest":              dec.AuthDigest,
			"bead_id":                  dec.BeadID,
			"bead_incarnation":         dec.BeadIncarnation,
			"challenge_id":             conf.ChallengeID,
			"choice_tag":               "option",
			"comment_digest":           nil,
			"comment_present":          false,
			"confirm_nonce":            conf.ConfirmNonce,
			"decision_id":              dec.DecisionID,
			"disposition":              "answer",
			"expires_at":               conf.ActionExpiresAt.UTC().Format(time.RFC3339),
			"history_lineage":          "inst-auth-0000000000000001",
			"installation_id":          "inst-auth-1",
			"issued_at":                conf.ActionIssuedAt.UTC().Format(time.RFC3339),
			"operator_channel_id":      chID,
			"option_id_or_text_digest": optID,
			"reason_digest":            nil,
			"rev":                      dec.Rev,
			"successor_terms_digest":   nil,
			"target_ref":               dec.TargetRef,
		})
		if err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, pre))
	}

	assertPureSanitized403 := func(t *testing.T, label string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: status = %d %s, want 403", label, rec.Code, rec.Body.String())
		}
		env := decodeV1Error(t, rec)
		if env.Error.Code != qmpNotAuthorized || len(env.Error.Details) != 0 {
			t.Fatalf("%s: leaked non-generic 403 details: %+v", label, env.Error)
		}
	}

	t.Run("shared device idempotency forgery, key oracle, and concurrent retries", func(t *testing.T) {
		s, eng, store, clk, priv := newTestT2bHarness(t, t0)
		dec := publishTestT2bDecision(t, eng, "dec-1a2b3c4d5e6f", 1, decExp)
		clk.Set(t0)

		recGet := v1Request(s, http.MethodGet, "/v1/decisions/"+dec.DecisionID, testV1Peer2Addr, nil)
		if recGet.Code != http.StatusOK {
			t.Fatalf("GET = %d %s", recGet.Code, recGet.Body.String())
		}
		var decEnv TapV1DecisionEnvelope
		if err := json.Unmarshal(recGet.Body.Bytes(), &decEnv); err != nil {
			t.Fatal(err)
		}
		recConf := v1JSONPost(s, "/v1/decisions/"+dec.DecisionID+"/confirm",
			fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option","option_id":"opt-1","text":null,"comment":null,"operator_channel_id":"op-key-choice-1"}`, decEnv.PresentationNonce),
			testV1Peer2Addr)
		if recConf.Code != http.StatusOK {
			t.Fatalf("confirm with explicit JSON null text/comment = %d %s", recConf.Code, recConf.Body.String())
		}
		var conf tapV1ConfirmResponse
		if err := json.Unmarshal(recConf.Body.Bytes(), &conf); err != nil {
			t.Fatal(err)
		}
		validSig := signChoice(priv, dec, conf, "op-key-choice-1", "opt-1")
		validBody := fmt.Sprintf(`{"v":1,"idempotency_key":"shared-idem-1","expect_rev":1,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"option","option_id":"opt-1","text":null,"comment":null,"operator_proof":{"operator_channel_id":"op-key-choice-1","algorithm":"ed25519","signature_base64":%q}}`,
			decEnv.PresentationNonce, conf.ChallengeID, conf.ConfirmNonce, validSig)

		// 8 concurrent identical valid retries must serialize cleanly -> 8x identical 200 OK and exactly 1 receipt.
		const workers = 8
		type retryRes struct {
			code int
			body string
		}
		resCh := make(chan retryRes, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec := v1JSONPost(s, "/v1/decisions/"+dec.DecisionID+"/answer", validBody, testV1Peer2Addr)
				resCh <- retryRes{code: rec.Code, body: rec.Body.String()}
			}()
		}
		wg.Wait()
		close(resCh)
		var firstBody string
		count := 0
		for r := range resCh {
			if count == 0 {
				firstBody = r.body
			}
			if r.code != http.StatusOK || r.body != firstBody {
				t.Fatalf("concurrent retry %d = %d %s, want identical 200 OK", count, r.code, r.body)
			}
			count++
		}
		if len(store.Snapshot().Receipts) != 1 {
			t.Fatalf("concurrent retries committed %d receipts, want 1", len(store.Snapshot().Receipts))
		}

		// Co-resident attacker on the same shared device guessing idempotency_key with forged proof + bogus nonces
		// MUST get pure sanitized 403 (NEVER cached 200 OK and NEVER 409 key_conflict).
		forgedSig := base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
		recForgedBogus := v1JSONPost(s, "/v1/decisions/"+dec.DecisionID+"/answer",
			fmt.Sprintf(`{"v":1,"idempotency_key":"shared-idem-1","expect_rev":1,"presentation_nonce":"pnonce-bogus","challenge_id":"chg-000000000000","confirm_nonce":"nonce-bogus-01234567","choice_tag":"option","option_id":"opt-1","operator_proof":{"operator_channel_id":"op-key-choice-1","algorithm":"ed25519","signature_base64":%q}}`, forgedSig),
			testV1Peer2Addr)
		assertPureSanitized403(t, "forged proof + bogus nonces", recForgedBogus)

		// Forged proof even with real challenge/nonces MUST get pure sanitized 403.
		recForgedRealNonce := v1JSONPost(s, "/v1/decisions/"+dec.DecisionID+"/answer",
			fmt.Sprintf(`{"v":1,"idempotency_key":"shared-idem-1","expect_rev":1,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"option","option_id":"opt-1","operator_proof":{"operator_channel_id":"op-key-choice-1","algorithm":"ed25519","signature_base64":%q}}`,
				decEnv.PresentationNonce, conf.ChallengeID, conf.ConfirmNonce, forgedSig),
			testV1Peer2Addr)
		assertPureSanitized403(t, "forged proof + real nonces", recForgedRealNonce)

		// Exact byte-identical valid retry still replays cached 200 OK cleanly.
		recValidReplay := v1JSONPost(s, "/v1/decisions/"+dec.DecisionID+"/answer", validBody, testV1Peer2Addr)
		if recValidReplay.Code != http.StatusOK || recValidReplay.Body.String() != firstBody {
			t.Fatalf("valid replay = %d, want cached 200 OK", recValidReplay.Code)
		}

		// Stale FenceTerm MUST refuse cached idempotency replay with 409 stale_fence_term (NEVER 200 OK).
		origFence := s.v1FenceTerm
		s.v1FenceTerm = origFence + 99
		recStaleFence := v1JSONPost(s, "/v1/decisions/"+dec.DecisionID+"/answer", validBody, testV1Peer2Addr)
		if recStaleFence.Code != http.StatusConflict || decodeV1Error(t, recStaleFence).Error.Details["reason"] != "stale_fence_term" {
			t.Fatalf("stale fence idempotent retry = %d %s, want 409 stale_fence_term", recStaleFence.Code, recStaleFence.Body.String())
		}
		s.v1FenceTerm = origFence

		// STOPPED barrier MUST refuse cached idempotency replay with 503 unavailable (NEVER 200 OK).
		if err := eng.EnterStoppedBarrier(context.Background(), waitauthority.UncertaintyHistoryUnproven, "restore_frontier_unverified"); err != nil {
			t.Fatalf("EnterStoppedBarrier: %v", err)
		}
		recStopped := v1JSONPost(s, "/v1/decisions/"+dec.DecisionID+"/answer", validBody, testV1Peer2Addr)
		if recStopped.Code != http.StatusServiceUnavailable || decodeV1Error(t, recStopped).Error.Code != qmpUnavailable {
			t.Fatalf("STOPPED barrier idempotent retry = %d %s, want 503 unavailable", recStopped.Code, recStopped.Body.String())
		}

		// Idempotency cache pruning bounds memory past the 24h retention window.
		s.v1T2bMu.Lock()
		s.pruneExpiredAnswerIdemLocked(t0.Add(tapV1AnswerIdemRetention))
		idemRemaining := len(s.v1AnswerIdem)
		s.v1T2bMu.Unlock()
		if idemRemaining != 0 {
			t.Fatalf("v1AnswerIdem len = %d after 24h retention cutoff, want 0", idemRemaining)
		}
	})

	t.Run("Mechanism A 15m presentation expiry at t=16m refuses pre-commit and rev mismatch/Tier (b) stay sanitized", func(t *testing.T) {
		s, eng, store, clk, priv := newTestT2bHarness(t, t0)
		dec1 := publishTestT2bDecision(t, eng, "dec-2b3c4d5e6f7a", 1, decExp)
		clk.Set(t0)

		// GET at t=0 -> presentation expires at t+15m.
		recGet := v1Request(s, http.MethodGet, "/v1/decisions/"+dec1.DecisionID, testV1Peer2Addr, nil)
		if recGet.Code != http.StatusOK {
			t.Fatalf("GET t=0 = %d %s", recGet.Code, recGet.Body.String())
		}
		var decEnv TapV1DecisionEnvelope
		if err := json.Unmarshal(recGet.Body.Bytes(), &decEnv); err != nil {
			t.Fatal(err)
		}

		// Shared device with unregistered operator_channel_id gets pure sanitized 403 (never structured details).
		recBadCh := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/confirm",
			fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option","option_id":"opt-1","operator_channel_id":"op-unregistered"}`, decEnv.PresentationNonce),
			testV1Peer2Addr)
		assertPureSanitized403(t, "unregistered channel on shared confirm", recBadCh)

		// Confirm at t=13m -> action challenge expires at t=18m (> presentation expiry t=15m).
		clk.Set(t0.Add(13 * time.Minute))
		recConf := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/confirm",
			fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option","option_id":"opt-1","operator_channel_id":"op-key-choice-1"}`, decEnv.PresentationNonce),
			testV1Peer2Addr)
		if recConf.Code != http.StatusOK {
			t.Fatalf("confirm at t=13m = %d %s", recConf.Code, recConf.Body.String())
		}
		var conf tapV1ConfirmResponse
		if err := json.Unmarshal(recConf.Body.Bytes(), &conf); err != nil {
			t.Fatal(err)
		}

		// Answer at t=16m (after 15m presentation expiry, before 18m action expiry) with valid Mechanism A signature:
		// MUST refuse pre-commit with pure sanitized 403 and 0 receipts committed!
		clk.Set(t0.Add(16 * time.Minute))
		sig16 := signChoice(priv, dec1, conf, "op-key-choice-1", "opt-1")
		recAns16 := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/answer",
			fmt.Sprintf(`{"v":1,"idempotency_key":"ans-t16","expect_rev":1,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"option","option_id":"opt-1","operator_proof":{"operator_channel_id":"op-key-choice-1","algorithm":"ed25519","signature_base64":%q}}`,
				decEnv.PresentationNonce, conf.ChallengeID, conf.ConfirmNonce, sig16),
			testV1Peer2Addr)
		assertPureSanitized403(t, "Mechanism A answer after 15m presentation expiry", recAns16)
		if len(store.Snapshot().Receipts) != 0 {
			t.Fatalf("expired Mechanism A presentation committed %d receipts, want 0", len(store.Snapshot().Receipts))
		}

		// Presentation pruning grace window:
		// 1. At t=16m (1m past 15m expiry, inside grace), an unrelated GET preserves Tier (c) 410 nonce_expired.
		recGetEx0 := v1Request(s, http.MethodGet, "/v1/decisions/"+dec1.DecisionID, testV1PeerAddr, nil)
		if recGetEx0.Code != http.StatusOK {
			t.Fatalf("exclusive GET t=16m = %d %s", recGetEx0.Code, recGetEx0.Body.String())
		}
		var envEx16 TapV1DecisionEnvelope
		if err := json.Unmarshal(recGetEx0.Body.Bytes(), &envEx16); err != nil {
			t.Fatal(err)
		}
		clk.Set(t0.Add(32 * time.Minute)) // envEx16 (exp 31m) is 1m past expiry; t=0 entry (exp 15m) is 17m past expiry (> 15m grace)
		recGet2 := v1Request(s, http.MethodGet, "/v1/decisions/"+dec1.DecisionID, testV1Peer2Addr, nil)
		if recGet2.Code != http.StatusOK {
			t.Fatalf("GET t=32m = %d %s", recGet2.Code, recGet2.Body.String())
		}
		// Unrelated GET at t=32m pruned the t=0 entry (> grace) while keeping envEx16 (inside grace) -> Tier (c) still gets 410 nonce_expired!
		recExExp := v1JSONPost(s, "/v1/decisions/"+dec1.DecisionID+"/confirm",
			fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option","option_id":"opt-1"}`, envEx16.PresentationNonce),
			testV1PeerAddr)
		if recExExp.Code != http.StatusGone || decodeV1Error(t, recExExp).Error.Code != qmpNonceExpired {
			t.Fatalf("Tier (c) confirm inside grace window = %d %s, want 410 nonce_expired", recExExp.Code, recExExp.Body.String())
		}
		// Past grace window for envEx16 (exp 31m + 15m grace = 46m), minting at t=47m prunes envEx16 (and t=0 entry).
		clk.Set(t0.Add(47 * time.Minute))
		if recGet3 := v1Request(s, http.MethodGet, "/v1/decisions/"+dec1.DecisionID, testV1Peer2Addr, nil); recGet3.Code != http.StatusOK {
			t.Fatalf("GET t=47m = %d %s", recGet3.Code, recGet3.Body.String())
		}
		s.v1T2bMu.Lock()
		_, hasT0 := s.v1Presentations[decEnv.PresentationNonce]
		_, hasEx16 := s.v1Presentations[envEx16.PresentationNonce]
		pCount := len(s.v1Presentations)
		s.v1T2bMu.Unlock()
		if hasT0 || hasEx16 || pCount != 2 {
			t.Fatalf("after mint at t=47m: hasT0=%v hasEx16=%v len=%d, want t0 & ex16 pruned and only t=32m (in grace) + t=47m retained", hasT0, hasEx16, pCount)
		}

		// Stale rev-1 presentation_nonce submitted after real rev-1 -> rev-2 supersede MUST fail:
		// Tier (b) shared device gets pure sanitized 403 (never 409 decision_revised leaking current_rev);
		// exclusive device mixing rev-1 presentation_nonce with rev-2 challenge gets 403 with 0 receipts.
		sRev, engRev, storeRev, clkRev, privRev := newTestT2bHarness(t, t0)
		decRev := publishTestT2bDecision(t, engRev, "dec-3c4d5e6f7a8b", 1, decExp)
		clkRev.Set(t0)

		recGetShR1 := v1Request(sRev, http.MethodGet, "/v1/decisions/"+decRev.DecisionID, testV1Peer2Addr, nil)
		if recGetShR1.Code != http.StatusOK {
			t.Fatalf("shared GET rev 1 = %d %s", recGetShR1.Code, recGetShR1.Body.String())
		}
		var envShR1 TapV1DecisionEnvelope
		if err := json.Unmarshal(recGetShR1.Body.Bytes(), &envShR1); err != nil {
			t.Fatal(err)
		}
		recGetExR1 := v1Request(sRev, http.MethodGet, "/v1/decisions/"+decRev.DecisionID, testV1PeerAddr, nil)
		if recGetExR1.Code != http.StatusOK {
			t.Fatalf("exclusive GET rev 1 = %d %s", recGetExR1.Code, recGetExR1.Body.String())
		}
		var envExR1 TapV1DecisionEnvelope
		if err := json.Unmarshal(recGetExR1.Body.Bytes(), &envExR1); err != nil {
			t.Fatal(err)
		}

		// Supersede decRev rev 1 -> rev 2 cleanly via ApplyWait Mechanism A.
		succManifestObj := map[string]any{
			"schema_version":         1,
			"manifest_kind":          "decision_terms_v1",
			"installation_id":        "inst-auth-1",
			"history_lineage":        "inst-auth-0000000000000001",
			"bead_id":                "work-0142",
			"bead_incarnation":       1,
			"supersedes_decision_id": decRev.DecisionID,
			"supersedes_rev":         1,
			"successor_decision_id":  decRev.DecisionID,
			"successor_rev":          2,
			"question_kind":          "decision",
			"text":                   "Revised terms v2",
			"allowed_text_mode":      "option_or_free_text",
			"order_is_priority":      false,
			"options": []any{
				map[string]any{"option_id": "opt-1", "ordinal": 1, "label": "Proceed", "description": "Go ahead", "action_kind": "proceed", "action_class": 5, "effect_slot_ids": []any{}},
			},
			"recommendation":      map[string]any{"option_id": "opt-1", "rationale": "Updated"},
			"reasons":             []any{"updated scope"},
			"actor_binding":       map[string]any{"channel_scope": "operator_only", "owner_actor": "coordinator", "recipient_id": nil},
			"target_binding":      map[string]any{"target_kind": "bead", "target_ref": "work-0142", "target_attempt": 1, "target_head_sha": nil, "checked_preview_digest": nil, "effect_manifest_digest": nil},
			"class_and_counts":    map[string]any{"stated_class": 5, "computed_floor_class": 5, "option_count": 1, "effect_slot_count": 0},
			"deadlines":           map[string]any{"answer_by": decExp.UTC().Format(time.RFC3339), "use_ttl_seconds": nil, "absolute_use_until_cap": nil},
			"policy":              map[string]any{"autonomy_level_ceiling": 5, "human_only": true, "critical": false, "policy_digest": waitauthority.SHA256Digest([]byte("policy-v1"))},
			"obligation_bindings": []any{},
		}
		succCanon, err := waitauthority.CanonicalJSONUTF8(succManifestObj)
		if err != nil {
			t.Fatal(err)
		}
		supReason := "revise scope"
		supIngress := waitauthority.IngressContext{
			Authenticated:     true,
			PrincipalID:       "operator:op-key-choice-1",
			LookupEntitled:    true,
			IngressMechanism:  waitauthority.MechOperatorSigner,
			OperatorChannelID: "op-key-choice-1",
		}
		supChg, perr := engRev.IssueChallenge(context.Background(), waitauthority.IssueChallengeRequest{
			FenceTerm:                      1,
			Ingress:                        supIngress,
			Scope:                          waitauthority.ScopeHumanChoice,
			DecisionID:                     decRev.DecisionID,
			Rev:                            1,
			Disposition:                    "supersede",
			ProposedSuccessorTermsManifest: succCanon,
			ReasonText:                     supReason,
		})
		if perr != nil {
			t.Fatalf("IssueChallenge(supersede): %v", perr)
		}
		supPre, err := waitauthority.CanonicalSigningBytes(waitauthority.ScopeHumanChoice, map[string]any{
			"auth_digest":              decRev.AuthDigest,
			"bead_id":                  decRev.BeadID,
			"bead_incarnation":         decRev.BeadIncarnation,
			"challenge_id":             supChg.ChallengeID,
			"choice_tag":               "none",
			"comment_digest":           nil,
			"comment_present":          false,
			"confirm_nonce":            supChg.Nonce,
			"decision_id":              decRev.DecisionID,
			"disposition":              "supersede",
			"expires_at":               supChg.ExpiresAt.UTC().Format(time.RFC3339),
			"history_lineage":          "inst-auth-0000000000000001",
			"installation_id":          "inst-auth-1",
			"issued_at":                supChg.IssuedAt.UTC().Format(time.RFC3339),
			"operator_channel_id":      "op-key-choice-1",
			"option_id_or_text_digest": nil,
			"reason_digest":            waitauthority.SHA256Digest([]byte(supReason)),
			"rev":                      1,
			"successor_terms_digest":   waitauthority.SHA256Digest(succCanon),
			"target_ref":               decRev.TargetRef,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, perr := engRev.CommitHumanChoice(context.Background(), waitauthority.CommitHumanChoiceRequest{
			FenceTerm:                 1,
			Ingress:                   supIngress,
			DecisionID:                decRev.DecisionID,
			Rev:                       1,
			ChallengeID:               supChg.ChallengeID,
			ConfirmNonce:              supChg.Nonce,
			Disposition:               "supersede",
			ChoiceTag:                 "none",
			SuccessorTermsManifestRaw: succCanon,
			ReasonText:                supReason,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: "op-key-choice-1",
				Algorithm:         "ed25519",
				Signature:         ed25519.Sign(privRev, supPre),
			},
		}); perr != nil {
			t.Fatalf("CommitHumanChoice(supersede): %v", perr)
		}
		receiptsAfterSup := len(storeRev.Snapshot().Receipts)

		// Shared device trying stale rev-1 confirm (either expect_rev=1 or expect_rev=2) gets pure sanitized 403!
		recConfStale1 := v1JSONPost(sRev, "/v1/decisions/"+decRev.DecisionID+"/confirm",
			fmt.Sprintf(`{"v":1,"expect_rev":1,"presentation_nonce":%q,"choice_tag":"option","option_id":"opt-1","operator_channel_id":"op-key-choice-1"}`, envShR1.PresentationNonce),
			testV1Peer2Addr)
		assertPureSanitized403(t, "shared confirm stale expect_rev=1 after supersede", recConfStale1)
		recConfStale2 := v1JSONPost(sRev, "/v1/decisions/"+decRev.DecisionID+"/confirm",
			fmt.Sprintf(`{"v":1,"expect_rev":2,"presentation_nonce":%q,"choice_tag":"option","option_id":"opt-1","operator_channel_id":"op-key-choice-1"}`, envShR1.PresentationNonce),
			testV1Peer2Addr)
		assertPureSanitized403(t, "shared confirm rev-1 presentation on expect_rev=2", recConfStale2)

		// Exclusive device GET rev 2, confirm with explicit null option_id/comment, then try mixing rev-1 presentation_nonce on answer -> 403, 0 new receipts!
		recGetExR2 := v1Request(sRev, http.MethodGet, "/v1/decisions/"+decRev.DecisionID, testV1PeerAddr, nil)
		if recGetExR2.Code != http.StatusOK {
			t.Fatalf("exclusive GET rev 2 = %d %s", recGetExR2.Code, recGetExR2.Body.String())
		}
		var envExR2 TapV1DecisionEnvelope
		if err := json.Unmarshal(recGetExR2.Body.Bytes(), &envExR2); err != nil {
			t.Fatal(err)
		}
		recConfExR2 := v1JSONPost(sRev, "/v1/decisions/"+decRev.DecisionID+"/confirm",
			fmt.Sprintf(`{"v":1,"expect_rev":2,"presentation_nonce":%q,"choice_tag":"free_text","option_id":null,"text":"custom answer","comment":null}`, envExR2.PresentationNonce),
			testV1PeerAddr)
		if recConfExR2.Code != http.StatusOK {
			t.Fatalf("exclusive confirm with option_id=null = %d %s", recConfExR2.Code, recConfExR2.Body.String())
		}
		var confExR2 tapV1ConfirmResponse
		if err := json.Unmarshal(recConfExR2.Body.Bytes(), &confExR2); err != nil {
			t.Fatal(err)
		}
		recMix := v1JSONPost(sRev, "/v1/decisions/"+decRev.DecisionID+"/answer",
			fmt.Sprintf(`{"v":1,"idempotency_key":"mix-pnonce","expect_rev":2,"presentation_nonce":%q,"challenge_id":%q,"confirm_nonce":%q,"choice_tag":"free_text","option_id":null,"text":"custom answer","comment":null}`,
				envExR1.PresentationNonce, confExR2.ChallengeID, confExR2.ConfirmNonce),
			testV1PeerAddr)
		if recMix.Code != http.StatusConflict && recMix.Code != http.StatusForbidden {
			t.Fatalf("stale rev-1 presentation_nonce on rev-2 challenge = %d %s, want 409/403", recMix.Code, recMix.Body.String())
		}
		if len(storeRev.Snapshot().Receipts) != receiptsAfterSup {
			t.Fatalf("stale rev-1 presentation_nonce minted receipt")
		}
	})

	t.Run("mixed-case Tap.Devices normalized in WaitAuthorityCustodyConfig", func(t *testing.T) {
		cfg := Config{
			Operator: "human",
			Tap: TapConfig{
				Enabled:                  true,
				Devices:                  []string{"MyPhone.example.ts.net", "WorkMac"},
				ExclusiveNonAgentDevices: []string{"MYPHONE"},
			},
		}
		cust, err := cfg.WaitAuthorityCustodyConfig()
		if err != nil {
			t.Fatalf("WaitAuthorityCustodyConfig: %v", err)
		}
		if dev, ok := cust.RemoteDevices["myphone"]; !ok || dev.DeviceID != "myphone" || !dev.ExclusiveNonAgentEndpoint {
			t.Fatalf("normalized exclusive device = %+v (ok=%v)", dev, ok)
		}
		if dev, ok := cust.RemoteDevices["workmac"]; !ok || dev.DeviceID != "workmac" || dev.ExclusiveNonAgentEndpoint {
			t.Fatalf("normalized shared device = %+v (ok=%v)", dev, ok)
		}
	})
}

// ---------------------------------------------------------------------------
// Track 2 T3: Bounded remote Tailnet run submission & H3 cancel (D9 gate)

const (
	testT3HeadSHA1    = "1111111111111111111111111111111111111111"
	testT3HeadSHA2    = "2222222222222222222222222222222222222222"
	testT3PlanDigest  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testT3Peer3Addr   = "100.98.26.121:49152"
	testT3Peer3Device = "shared-laptop"
	testT3Lineage1    = "inst-auth-0000000000000001"
	testT3Lineage2    = "inst-auth-0000000000000002"
)

func newTestT3Harness(t *testing.T, now time.Time, lineage string, tapCfg TapConfig, seed ...func(*waitauthority.StateSnapshot)) (
	*tapServer,
	*waitauthority.Engine,
	*waitauthority.MemoryStore,
	*waitauthority.FixedClock,
) {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if lineage == "" {
		lineage = testT3Lineage1
	}
	meta := waitauthority.InstallationMeta{
		InstallationID:   "inst-auth-1",
		HistoryLineage:   lineage,
		Epoch:            1,
		Mode:             waitauthority.AuthorityGrade(WorkAuthorityV2),
		MinVersion:       1,
		FenceTerm:        1,
		CommitPos:        1,
		Barrier:          waitauthority.BarrierActive,
		ContinuityProved: true,
	}
	snap := waitauthority.NewStateSnapshot(meta)
	snap.Beads["work-0142"] = &waitauthority.BeadRecord{
		BeadID:      "work-0142",
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusOpen,
	}
	snap.Beads["work-9999"] = &waitauthority.BeadRecord{
		BeadID:      "work-9999",
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusInProgress,
	}
	for _, fn := range seed {
		if fn != nil {
			fn(snap)
		}
	}
	store := waitauthority.NewMemoryStore(snap)
	wit, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatal(err)
	}
	clk := waitauthority.NewFixedClock(now)

	custody := waitauthority.CustodyConfig{
		RemoteDevices: map[string]waitauthority.RemoteDeviceConfig{
			testV1PeerDevice: {
				DeviceID:                  testV1PeerDevice,
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: true,
				AllowedScopes:             []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice},
			},
			testV1Peer2Device: {
				DeviceID:                  testV1Peer2Device,
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: true,
				AllowedScopes:             []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice},
			},
			testT3Peer3Device: {
				DeviceID:                  testT3Peer3Device,
				OperatorName:              "operator",
				TailnetWhoisMatched:       true,
				FC2SelfHostExcluded:       true,
				ExclusiveNonAgentEndpoint: false,
				AllowedScopes:             []waitauthority.CapabilityScope{waitauthority.ScopeHumanChoice},
			},
		},
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{Custody: custody}, store, wit, clk)
	if err != nil {
		t.Fatal(err)
	}

	s := newTestV1Server(t, tapCfg.Devices, nil)
	baseWhois := s.whois
	s.whois = func(ip string) (tapIdentity, error) {
		if ip == "100.98.26.121" {
			return tapIdentity{
				Device:   testT3Peer3Device,
				NodeName: testT3Peer3Device + ".example.ts.net",
				NodeID:   "n-peer-0003",
				NodeKey:  "nodekey:peer0003",
			}, nil
		}
		return baseWhois(ip)
	}
	s.setTapConfig(tapCfg)
	s.now = func() time.Time { tNow, _ := clk.Now(); return tNow }
	s.v1Authority = eng
	s.v1FenceTerm = 1
	return s, eng, store, clk
}

// issuePositiveReceiptForTarget creates an authoritative positive human receipt
// bound to targetRunID and slotID using exclusive-custody tap attestation so
// T3 effectful MERGE/DISPATCH and H3 cancel tests exercise real ApplyWait state.
func issuePositiveReceiptForTarget(
	t *testing.T,
	eng *waitauthority.Engine,
	beadID, targetRunID, decID, slotID, actionKind string,
	headSHA *string,
	expiresAt, useUntil time.Time,
) *waitauthority.ReceiptRecord {
	t.Helper()
	return issuePositiveReceiptForTargetWithPreview(t, eng, beadID, targetRunID, decID, slotID, actionKind, headSHA, nil, expiresAt, useUntil)
}

func issuePositiveReceiptForTargetWithPreview(
	t *testing.T,
	eng *waitauthority.Engine,
	beadID, targetRunID, decID, slotID, actionKind string,
	headSHA, previewDigest *string,
	expiresAt, useUntil time.Time,
) *waitauthority.ReceiptRecord {
	t.Helper()
	ctx := context.Background()
	expStr := expiresAt.UTC().Format(time.RFC3339)
	capStr := useUntil.UTC().Format(time.RFC3339)
	terms := &waitauthority.DecisionTermsV1{
		SchemaVersion:        1,
		ManifestKind:         "decision_terms_v1",
		InstallationID:       "inst-auth-1",
		HistoryLineage:       eng.Store().Snapshot().Meta.HistoryLineage,
		BeadID:               beadID,
		BeadIncarnation:      1,
		SupersedesDecisionID: "dec-000000000001",
		SupersedesRev:        1,
		SuccessorDecisionID:  decID,
		SuccessorRev:         1,
		QuestionKind:         "decision",
		Text:                 "Approve derived effect?",
		AllowedTextMode:      "comment_only",
		OrderIsPriority:      false,
		Options: []waitauthority.DecisionOptionV1{
			{OptionID: "opt-1", Ordinal: 1, Label: "Approve", Description: "Admit slot", ActionKind: actionKind, ActionClass: 5, EffectSlotIDs: []string{slotID}},
			{OptionID: "opt-2", Ordinal: 2, Label: "Hold", Description: "Decline", ActionKind: "hold", ActionClass: 2, EffectSlotIDs: []string{}},
		},
		Recommendation: &waitauthority.RecommendationV1{OptionID: "opt-1", Rationale: "Ready"},
		Reasons:        []string{"checks green"},
		ActorBinding:   waitauthority.ActorBindingV1{ChannelScope: "operator_only", OwnerActor: "coordinator"},
		TargetBinding:  waitauthority.TargetBindingV1{TargetKind: "run", TargetRef: targetRunID, TargetAttempt: 1, TargetHeadSHA: headSHA, CheckedPreviewDigest: previewDigest},
		ClassAndCounts: waitauthority.ClassAndCountsV1{StatedClass: 5, ComputedFloorClass: 5, OptionCount: 2, EffectSlotCount: 1},
		Deadlines: waitauthority.DeadlinesV1{
			AnswerBy:            &expStr,
			AbsoluteUseUntilCap: &capStr,
		},
		Policy: waitauthority.PolicyV1{
			AutonomyLevelCeiling: 5,
			HumanOnly:            true,
			Critical:             false,
			PolicyDigest:         waitauthority.SHA256Digest([]byte("policy-v1")),
		},
		ObligationBindings: []string{},
	}
	rawTerms, err := json.Marshal(terms)
	if err != nil {
		t.Fatal(err)
	}
	parsedAny, err := waitauthority.StrictParseJSON(rawTerms)
	if err != nil {
		t.Fatal(err)
	}
	canon, err := waitauthority.CanonicalJSONUTF8(parsedAny)
	if err != nil {
		t.Fatal(err)
	}
	_, perr := eng.PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm:           1,
		Ingress:             waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true},
		DecisionID:          decID,
		Rev:                 1,
		BeadID:              beadID,
		TargetRef:           targetRunID,
		TargetAttempt:       1,
		OwnedByTargetID:     targetRunID,
		AuthDigest:          waitauthority.SHA256Digest(canon),
		CanonicalTermsBytes: canon,
		Terms:               terms,
		ExpiresAt:           &expiresAt,
		AbsoluteUseUntilCap: &useUntil,
		OwnerActor:          "coordinator",
		AllowedTextMode:     "comment_only",
		HumanOnly:           true,
		Class:               5,
	})
	if perr != nil {
		t.Fatalf("PublishDecision(%s): %v", decID, perr)
	}
	tapIng := waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "tap:" + testV1PeerDevice,
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		IngressMechanism:           waitauthority.MechTap,
		OperatorChannelID:          testV1PeerDevice,
		RemoteDeviceID:             testV1PeerDevice,
		RemoteTailnetWhoisMatched:  true,
		RemoteFC2SelfHostExcluded:  true,
	}
	opt1 := "opt-1"
	pExp := expiresAt
	chg, perr := eng.IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
		FenceTerm:             1,
		Ingress:               tapIng,
		Scope:                 waitauthority.ScopeHumanChoice,
		DecisionID:            decID,
		Rev:                   1,
		Disposition:           "answer",
		ChoiceTag:             "option",
		OptionIDOrTextDigest:  &opt1,
		DeviceID:              testV1PeerDevice,
		PresentationNonce:     "pnonce-test-1",
		PresentationExpiresAt: &pExp,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge: %v", perr)
	}
	resp, perr := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
		FenceTerm:    1,
		Ingress:      tapIng,
		DecisionID:   decID,
		Rev:          1,
		ChallengeID:  chg.ChallengeID,
		ConfirmNonce: chg.Nonce,
		Disposition:  "answer",
		ChoiceTag:    "option",
		OptionID:     &opt1,
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice: %v", perr)
	}
	return resp.Receipt
}

func TestT3_DefaultOffT2aLiteralRouteAbsenceAndFC2SelfHost(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	s, _, store, _ := newTestT3Harness(t, t0, testT3Lineage1, TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice, testV1Peer2Device},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice},
		V1DecisionAnswerEnabled:  true,  // T2b enabled does NOT open T3
		V1RemoteRunsEnabled:      false, // D9 default-off
		V1RemoteRunAllowedVerbs:  []string{"MERGE", "DISPATCH"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{{
			Device:       testV1PeerDevice,
			AllowGoal:    true,
			AllowedVerbs: []string{"MERGE", "DISPATCH"},
			AllowCancel:  true,
		}},
	})

	routes := s.v1RegisteredRoutes(s.cfg)
	for _, r := range routes {
		if r == "POST /v1/runs" || r == "POST /v1/runs/{id}/cancel" {
			t.Fatalf("default-off T2a registered forbidden T3 route %q in %v", r, routes)
		}
	}

	// Allowlisted peer gets literal 405 on POST /v1/runs and literal 404 on POST /v1/runs/{id}/cancel.
	recSubmit := v1JSONPost(s, "/v1/runs", `{"v":1,"idempotency_key":"k-off","kind":"goal","goal":"blocked","bead":"work-0142"}`, testV1PeerAddr)
	if recSubmit.Code != http.StatusMethodNotAllowed {
		t.Fatalf("T2a default-off POST /v1/runs = %d %s, want 405", recSubmit.Code, recSubmit.Body.String())
	}
	if allow := recSubmit.Header().Get("Allow"); allow != http.MethodGet {
		t.Fatalf("T2a POST /v1/runs Allow = %q, want GET", allow)
	}

	recCancel := v1JSONPost(s, "/v1/runs/run-a-1960e5d726649a4b24f6320e4451a295/cancel", `{"v":1,"idempotency_key":"c-off"}`, testV1PeerAddr)
	if recCancel.Code != http.StatusNotFound {
		t.Fatalf("T2a default-off POST /v1/runs/{id}/cancel = %d %s, want 404", recCancel.Code, recCancel.Body.String())
	}

	// FC-2 self-host exclusion returns 403 + TAP REFUSED: BEFORE route/method handling.
	beforeJournal := len(readJournalTexts(t))
	for _, path := range []string{"/v1/runs", "/v1/runs/run-a-1960e5d726649a4b24f6320e4451a295/cancel"} {
		recSelf := v1JSONPost(s, path, `{}`, testV1HostAddr)
		if recSelf.Code != http.StatusForbidden {
			t.Fatalf("FC-2 self-host POST %s = %d %s, want 403", path, recSelf.Code, recSelf.Body.String())
		}
		if env := decodeV1Error(t, recSelf); env.Error.Code != qmpNotAuthorized {
			t.Fatalf("FC-2 self-host code = %q, want not_authorized", env.Error.Code)
		}
	}
	texts := readJournalTexts(t)
	if len(texts) != beforeJournal+2 {
		t.Fatalf("expected 2 TAP REFUSED journal entries, got %d -> %d", beforeJournal, len(texts))
	}
	for _, entry := range texts[beforeJournal:] {
		if !strings.HasPrefix(entry, "TAP REFUSED: ") {
			t.Fatalf("journal entry = %q, want TAP REFUSED: prefix", entry)
		}
	}
	if len(store.Snapshot().Targets) != 0 {
		t.Fatalf("default-off T2a admitted %d targets, want 0", len(store.Snapshot().Targets))
	}
}

func TestT3_EnabledAuthFC2SelfHostSharedDeviceAndRightsCeiling(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	s, _, store, _ := newTestT3Harness(t, t0, testT3Lineage1, TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice, testV1Peer2Device, testT3Peer3Device},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice, testV1Peer2Device},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{"MERGE"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{
			{
				Device:        testV1PeerDevice,
				AllowGoal:     true,
				AllowedVerbs:  []string{"MERGE"},
				AllowCancel:   true,
				AllowedBeads:  []string{"work-0142"},
				CancelOwnOnly: true,
			},
			{
				Device:      testV1Peer2Device,
				AllowGoal:   true,
				AllowCancel: false, // cancel forbidden
			},
			{
				// Even if runtime config carries a shared device policy, runtime
				// exclusive-custody check must fail closed with 403 + TAP REFUSED:.
				Device:      testT3Peer3Device,
				AllowGoal:   true,
				AllowCancel: true,
			},
		},
	})

	routes := s.v1RegisteredRoutes(s.cfg)
	if !slices.Contains(routes, "POST /v1/runs") || !slices.Contains(routes, "POST /v1/runs/{id}/cancel") {
		t.Fatalf("enabled T3 routes missing POST /v1/runs or cancel: %v", routes)
	}

	// 1. FC-2 self-host exclusion returns 403 + TAP REFUSED: on both T3 endpoints.
	beforeJournal := len(readJournalTexts(t))
	for _, path := range []string{"/v1/runs", "/v1/runs/run-a-1960e5d726649a4b24f6320e4451a295/cancel"} {
		rec := v1JSONPost(s, path, `{"v":1,"idempotency_key":"self-1","kind":"goal","goal":"nope","bead":"work-0142"}`, testV1HostAddr)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("FC-2 self-host POST %s = %d %s, want 403", path, rec.Code, rec.Body.String())
		}
	}
	texts := readJournalTexts(t)
	if len(texts) != beforeJournal+2 || !strings.HasPrefix(texts[len(texts)-1], "TAP REFUSED: ") {
		t.Fatalf("expected TAP REFUSED: entries for FC-2 self-host, got %v", texts)
	}

	// 2. Shared remote device (not in ExclusiveNonAgentDevices) fails 403 + TAP REFUSED: pre-lookup.
	recSharedSub := v1JSONPost(s, "/v1/runs", `{"v":1,"idempotency_key":"shared-1","kind":"goal","goal":"nope","bead":"work-0142"}`, testT3Peer3Addr)
	if recSharedSub.Code != http.StatusForbidden {
		t.Fatalf("shared device POST /v1/runs = %d %s, want 403", recSharedSub.Code, recSharedSub.Body.String())
	}
	if env := decodeV1Error(t, recSharedSub); env.Error.Code != qmpNotAuthorized || env.Error.Details["reason"] != "shared_device_not_permitted" {
		t.Fatalf("shared device submit err = %+v", env.Error)
	}
	recSharedCan := v1JSONPost(s, "/v1/runs/run-a-1960e5d726649a4b24f6320e4451a295/cancel", `{"v":1,"idempotency_key":"shared-c1"}`, testT3Peer3Addr)
	if recSharedCan.Code != http.StatusForbidden {
		t.Fatalf("shared device POST cancel = %d %s, want 403", recSharedCan.Code, recSharedCan.Body.String())
	}

	// 3. Bead rights ceiling: phone-1 is scoped to work-0142 only (denies work-9999 and empty bead pre-lookup).
	for _, body := range []string{
		`{"v":1,"idempotency_key":"bead-foreign","kind":"goal","goal":"outside scope","bead":"work-9999"}`,
		`{"v":1,"idempotency_key":"bead-omitted","kind":"goal","goal":"omitted bead"}`,
	} {
		rec := v1JSONPost(s, "/v1/runs", body, testV1PeerAddr)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("bead ceiling %s = %d %s, want 403", body, rec.Code, rec.Body.String())
		}
		if env := decodeV1Error(t, rec); env.Error.Code != qmpNotAuthorized || env.Error.Details["reason"] != "device_rights_ceiling_exceeded" {
			t.Fatalf("bead ceiling err = %+v", env.Error)
		}
	}

	// 4. CancelOwnOnly & AllowCancel ceiling: peer2 submits a run on work-0142,
	//    peer2 cannot cancel (AllowCancel=false -> 403), and peer1 cannot cancel
	//    peer2's run (CancelOwnOnly=true -> uniform 404).
	recPeer2Sub := v1JSONPost(s, "/v1/runs", `{"v":1,"idempotency_key":"p2-goal-1","kind":"goal","goal":"peer2 work","bead":"work-0142"}`, testV1Peer2Addr)
	if recPeer2Sub.Code != http.StatusOK {
		t.Fatalf("peer2 submit = %d %s", recPeer2Sub.Code, recPeer2Sub.Body.String())
	}
	adm2, err := DecodeWorkAdmissionEnvelopeJSON(recPeer2Sub.Body.Bytes())
	if err != nil {
		t.Fatalf("decode peer2 admission: %v", err)
	}
	recPeer2Cancel := v1JSONPost(s, "/v1/runs/"+adm2.Admission.RunID+"/cancel", `{"v":1,"idempotency_key":"p2-c1"}`, testV1Peer2Addr)
	if recPeer2Cancel.Code != http.StatusForbidden {
		t.Fatalf("peer2 AllowCancel=false = %d %s, want 403", recPeer2Cancel.Code, recPeer2Cancel.Body.String())
	}
	recPeer1OtherCancel := v1JSONPost(s, "/v1/runs/"+adm2.Admission.RunID+"/cancel", `{"v":1,"idempotency_key":"p1-other-c1"}`, testV1PeerAddr)
	if recPeer1OtherCancel.Code != http.StatusNotFound {
		t.Fatalf("peer1 CancelOwnOnly on peer2 run = %d %s, want uniform 404", recPeer1OtherCancel.Code, recPeer1OtherCancel.Body.String())
	}
	if store.Snapshot().Targets[adm2.Admission.RunID].Canceled {
		t.Fatalf("peer2 run was mutated by unauthorized cancel")
	}

	// 5. Exclusive device removed from V1RemoteRunPolicies fails 403 pre-lookup.
	s.setTapConfig(TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice, testV1Peer2Device},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice, testV1Peer2Device},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunPolicies: []TapRemoteRunPolicy{{
			Device:    testV1PeerDevice,
			AllowGoal: true,
		}},
	})
	recNoPol := v1JSONPost(s, "/v1/runs", `{"v":1,"idempotency_key":"p2-nopol","kind":"goal","goal":"denied","bead":"work-0142"}`, testV1Peer2Addr)
	if recNoPol.Code != http.StatusForbidden {
		t.Fatalf("device lacking T3 policy = %d %s, want 403", recNoPol.Code, recNoPol.Body.String())
	}
}

func TestT3_GoalSubmissionG0aG0bReplayKeyConflictRevocationAndScoping(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	baseCfg := TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice, testV1Peer2Device},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice, testV1Peer2Device},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunPolicies: []TapRemoteRunPolicy{
			{Device: testV1PeerDevice, AllowGoal: true, AllowCancel: true},
			{Device: testV1Peer2Device, AllowGoal: true, AllowCancel: true},
		},
	}
	s, _, store, clk := newTestT3Harness(t, t0, testT3Lineage1, baseCfg)

	// 1. Strict closed JSON schema rejections (400 invalid_request / unsupported_version).
	badBodies := []struct {
		name     string
		path     string
		body     string
		wantCode qmpCode
	}{
		{"query params forbidden", "/v1/runs?extra=1", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"x"}`, qmpInvalidRequest},
		{"unknown field", "/v1/runs", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"x","unknown":true}`, qmpInvalidRequest},
		{"duplicate key", "/v1/runs", `{"v":1,"idempotency_key":"k0","idempotency_key":"k1","kind":"goal","goal":"x"}`, qmpInvalidRequest},
		{"spoofed actor", "/v1/runs", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"x","actor":"operator"}`, qmpInvalidRequest},
		{"spoofed by", "/v1/runs", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"x","by":"human"}`, qmpInvalidRequest},
		{"spoofed on_behalf_of", "/v1/runs", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"x","on_behalf_of":"operator"}`, qmpInvalidRequest},
		{"forbidden argv", "/v1/runs", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"x","argv":["sh","-c","id"]}`, qmpInvalidRequest},
		{"forbidden shell", "/v1/runs", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"x","shell":"bash"}`, qmpInvalidRequest},
		{"short non-canonical parent_run_id", "/v1/runs", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"x","parent_run_id":"run-a-1960"}`, qmpInvalidRequest},
		{"missing version", "/v1/runs", `{"idempotency_key":"k0","kind":"goal","goal":"x"}`, qmpInvalidRequest},
		{"unsupported version", "/v1/runs", `{"v":2,"idempotency_key":"k0","kind":"goal","goal":"x"}`, qmpUnsupportedVersion},
		{"missing idempotency_key", "/v1/runs", `{"v":1,"kind":"goal","goal":"x"}`, qmpInvalidRequest},
		{"empty goal", "/v1/runs", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"   "}`, qmpInvalidRequest},
		{"verb field on goal", "/v1/runs", `{"v":1,"idempotency_key":"k0","kind":"goal","goal":"x","verb":"MERGE"}`, qmpInvalidRequest},
	}
	for _, tc := range badBodies {
		rec := v1JSONPost(s, tc.path, tc.body, testV1PeerAddr)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d %s, want 400", tc.name, rec.Code, rec.Body.String())
		}
		if env := decodeV1Error(t, rec); env.Error.Code != tc.wantCode {
			t.Fatalf("%s: code = %q, want %q", tc.name, env.Error.Code, tc.wantCode)
		}
	}
	if len(store.Snapshot().Targets) != 0 {
		t.Fatalf("bad requests mutated store: %d targets", len(store.Snapshot().Targets))
	}

	// 2. G0a first admission (deduped: false) + authoritative GET /v1/runs/{id} observation.
	goalBody := `{"v":1,"idempotency_key":"desk-0142-goal-1","kind":"goal","goal":"Ship bounded remote submit","bead":"work-0142"}`
	recA := v1JSONPost(s, "/v1/runs", goalBody, testV1PeerAddr)
	if recA.Code != http.StatusOK {
		t.Fatalf("G0a POST /v1/runs = %d %s", recA.Code, recA.Body.String())
	}
	admA, err := DecodeWorkAdmissionEnvelopeJSON(recA.Body.Bytes())
	if err != nil {
		t.Fatalf("DecodeWorkAdmissionEnvelopeJSON(G0a): %v\nbody=%s", err, recA.Body.String())
	}
	if admA.Op != WorkOpRunSubmit || admA.AuthorityGrade != WorkAuthorityV2 ||
		admA.Admission.Status != WorkAdmissionStatusAccepted ||
		admA.Admission.RunKind != WorkRunKindGoal ||
		admA.Admission.IdempotencyKey != "desk-0142-goal-1" ||
		admA.Admission.Deduped ||
		!strings.HasPrefix(admA.Admission.RunID, "run-a-") ||
		!admA.Admission.AcceptedAt.Equal(t0) ||
		admA.Admission.LegacyRef != nil {
		t.Fatalf("unexpected G0a admission: %+v", admA)
	}
	if strings.Contains(recA.Body.String(), `"legacy_ref"`) {
		t.Fatalf("run-a-* admission must omit legacy_ref: %s", recA.Body.String())
	}

	recGet := v1Request(s, http.MethodGet, "/v1/runs/"+admA.Admission.RunID, testV1PeerAddr, nil)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /v1/runs/%s = %d %s", admA.Admission.RunID, recGet.Code, recGet.Body.String())
	}
	var runEnv WorkRunEnvelope
	if err := json.Unmarshal(recGet.Body.Bytes(), &runEnv); err != nil {
		t.Fatal(err)
	}
	if runEnv.RunID != admA.Admission.RunID || runEnv.AuthorityGrade != WorkAuthorityV2 || !runEnv.AsOf.Authoritative || runEnv.State != "queued" || runEnv.Bead != "work-0142" {
		t.Fatalf("unexpected authoritative GET run: %+v", runEnv)
	}
	if err := ValidateWorkRunEnvelope(runEnv); err != nil {
		t.Fatalf("ValidateWorkRunEnvelope(GET /v1/runs/%s): %v", admA.Admission.RunID, err)
	}

	// 3. G0b exact-key replay after clock advance returns immutable original RunID & AcceptedAt with deduped: true.
	clk.Set(t0.Add(5 * time.Minute))
	recB := v1JSONPost(s, "/v1/runs", goalBody, testV1PeerAddr)
	if recB.Code != http.StatusOK {
		t.Fatalf("G0b replay = %d %s", recB.Code, recB.Body.String())
	}
	admB, err := DecodeWorkAdmissionEnvelopeJSON(recB.Body.Bytes())
	if err != nil {
		t.Fatalf("DecodeWorkAdmissionEnvelopeJSON(G0b): %v", err)
	}
	if !admB.Admission.Deduped || admB.Admission.RunID != admA.Admission.RunID || !admB.Admission.AcceptedAt.Equal(admA.Admission.AcceptedAt) {
		t.Fatalf("G0b mismatch: A=%+v B=%+v", admA.Admission, admB.Admission)
	}

	// 4. Conflicting payload on same key -> 409 key_conflict (no foreign run_id leaked).
	recConf := v1JSONPost(s, "/v1/runs", `{"v":1,"idempotency_key":"desk-0142-goal-1","kind":"goal","goal":"Different goal text","bead":"work-0142"}`, testV1PeerAddr)
	if recConf.Code != http.StatusConflict {
		t.Fatalf("key conflict = %d %s, want 409", recConf.Code, recConf.Body.String())
	}
	if env := decodeV1Error(t, recConf); env.Error.Code != qmpKeyConflict {
		t.Fatalf("key conflict code = %q, want key_conflict", env.Error.Code)
	}
	if strings.Contains(recConf.Body.String(), admA.Admission.RunID) {
		t.Fatalf("key_conflict leaked existing run_id: %s", recConf.Body.String())
	}

	// 5. Cross-principal isolation: peer2 using the exact same idempotency_key gets its own distinct run_id (deduped: false).
	recPeer2 := v1JSONPost(s, "/v1/runs", goalBody, testV1Peer2Addr)
	if recPeer2.Code != http.StatusOK {
		t.Fatalf("peer2 same-key submit = %d %s", recPeer2.Code, recPeer2.Body.String())
	}
	admPeer2, err := DecodeWorkAdmissionEnvelopeJSON(recPeer2.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if admPeer2.Admission.Deduped || admPeer2.Admission.RunID == admA.Admission.RunID {
		t.Fatalf("cross-principal collision: peer1=%s peer2=%+v", admA.Admission.RunID, admPeer2.Admission)
	}

	// 6. Concurrent identical submissions under -race produce 1 deduped:false and N-1 deduped:true with identical run_id.
	const workers = 8
	type concRes struct {
		runID   string
		deduped bool
		err     error
	}
	results := make(chan concRes, workers)
	var wg sync.WaitGroup
	concBody := `{"v":1,"idempotency_key":"race-goal-1","kind":"goal","goal":"Concurrent replay test","bead":"work-0142"}`
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := v1JSONPost(s, "/v1/runs", concBody, testV1PeerAddr)
			if rec.Code != http.StatusOK {
				results <- concRes{err: fmt.Errorf("status %d: %s", rec.Code, rec.Body.String())}
				return
			}
			adm, derr := DecodeWorkAdmissionEnvelopeJSON(rec.Body.Bytes())
			if derr != nil {
				results <- concRes{err: derr}
				return
			}
			results <- concRes{runID: adm.Admission.RunID, deduped: adm.Admission.Deduped}
		}()
	}
	wg.Wait()
	close(results)
	var (
		firstRunID  string
		freshCount  int
		replayCount int
	)
	for res := range results {
		if res.err != nil {
			t.Fatalf("concurrent worker failed: %v", res.err)
		}
		if firstRunID == "" {
			firstRunID = res.runID
		} else if res.runID != firstRunID {
			t.Fatalf("concurrent run_id divergence: %q vs %q", firstRunID, res.runID)
		}
		if res.deduped {
			replayCount++
		} else {
			freshCount++
		}
	}
	if freshCount != 1 || replayCount != workers-1 {
		t.Fatalf("concurrent counts: fresh=%d replay=%d, want 1/%d", freshCount, replayCount, workers-1)
	}

	// 7. Live auth/revocation/barrier recheck on exact-key replay:
	//    (a) STOPPED barrier refuses replay 503 unavailable.
	stoppedSnap := store.Snapshot()
	stoppedSnap.Meta.Barrier = waitauthority.BarrierStopped
	stoppedSnap.Meta.ContinuityProved = false
	store.ReplaceStateForFaultInjection(stoppedSnap)
	recStopped := v1JSONPost(s, "/v1/runs", goalBody, testV1PeerAddr)
	if recStopped.Code != http.StatusServiceUnavailable {
		t.Fatalf("STOPPED barrier replay = %d %s, want 503", recStopped.Code, recStopped.Body.String())
	}
	if env := decodeV1Error(t, recStopped); env.Error.Code != qmpUnavailable {
		t.Fatalf("STOPPED barrier code = %q, want unavailable", env.Error.Code)
	}
	// Restore active barrier.
	activeSnap := store.Snapshot()
	activeSnap.Meta.Barrier = waitauthority.BarrierActive
	activeSnap.Meta.ContinuityProved = true
	store.ReplaceStateForFaultInjection(activeSnap)

	//    (b) Stale fence term refuses replay 409 stale_fence_term.
	s.v1FenceTerm = 99
	recStaleFence := v1JSONPost(s, "/v1/runs", goalBody, testV1PeerAddr)
	if recStaleFence.Code != http.StatusConflict {
		t.Fatalf("stale fence replay = %d %s, want 409", recStaleFence.Code, recStaleFence.Body.String())
	}
	s.v1FenceTerm = 1

	//    (c) Revocation generation rotation refuses replay 403 not_authorized.
	s.v1RevocationGen = func(string) string { return "revoked" }
	recRevGen := v1JSONPost(s, "/v1/runs", goalBody, testV1PeerAddr)
	if recRevGen.Code != http.StatusForbidden {
		t.Fatalf("revoked generation replay = %d %s, want 403", recRevGen.Code, recRevGen.Body.String())
	}
	s.v1RevocationGen = nil

	//    (d) Removing device from allowlist refuses replay 403 not_authorized.
	revCfg := baseCfg
	revCfg.Devices = []string{testV1Peer2Device}
	revCfg.ExclusiveNonAgentDevices = []string{testV1Peer2Device}
	s.setTapConfig(revCfg)
	recRevDev := v1JSONPost(s, "/v1/runs", goalBody, testV1PeerAddr)
	if recRevDev.Code != http.StatusForbidden {
		t.Fatalf("removed device replay = %d %s, want 403", recRevDev.Code, recRevDev.Body.String())
	}

	//    (e) Disabling D9 gate restores literal 405 on replay.
	offCfg := baseCfg
	offCfg.V1RemoteRunsEnabled = false
	s.setTapConfig(offCfg)
	recOff := v1JSONPost(s, "/v1/runs", goalBody, testV1PeerAddr)
	if recOff.Code != http.StatusMethodNotAllowed {
		t.Fatalf("disabled D9 replay = %d %s, want 405", recOff.Code, recOff.Body.String())
	}

	// 8. Cross-lineage isolation: second installation lineage hashes same key distinctly.
	s2, _, _, _ := newTestT3Harness(t, t0, testT3Lineage2, baseCfg)
	recLin2 := v1JSONPost(s2, "/v1/runs", goalBody, testV1PeerAddr)
	if recLin2.Code != http.StatusOK {
		t.Fatalf("lineage2 submit = %d %s", recLin2.Code, recLin2.Body.String())
	}
	admLin2, err := DecodeWorkAdmissionEnvelopeJSON(recLin2.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if admLin2.Admission.Deduped {
		t.Fatalf("lineage2 must not report deduped=true")
	}
}

func TestT3_DelegatedCloseRefused503AndAnswerArgvRefused400(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	s, _, store, _ := newTestT3Harness(t, t0, testT3Lineage1, TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{"MERGE", "DISPATCH"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{{
			Device:       testV1PeerDevice,
			AllowGoal:    true,
			AllowedVerbs: []string{"MERGE", "DISPATCH"},
			AllowCancel:  true,
		}},
	})

	// 1. Delegated CLOSE unconditionally refused 503 unsupported_authority (G4a parity) across open & in_progress beads and padded variants.
	for _, tc := range []struct {
		name      string
		body      string
		wantState string
	}{
		{"open bead CLOSE", `{"v":1,"idempotency_key":"close-1","kind":"verb","verb":"CLOSE","bead":"work-0142"}`, "open"},
		{"in_progress bead padded close", `{"v":1,"idempotency_key":"close-2","kind":"verb","verb":"  close  ","bead":"work-9999"}`, "in_progress"},
		{"target-only CLOSE", `{"v":1,"idempotency_key":"close-3","kind":"verb","verb":"CLOSE","target":"work-0142","why":"done"}`, "open"},
	} {
		rec := v1JSONPost(s, "/v1/runs", tc.body, testV1PeerAddr)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status = %d %s, want 503", tc.name, rec.Code, rec.Body.String())
		}
		env := decodeV1Error(t, rec)
		if env.Error.Code != qmpUnsupportedAuthority || env.Error.Retryable {
			t.Fatalf("%s: err = %+v, want non-retryable unsupported_authority", tc.name, env.Error)
		}
		if env.Error.Details["verb"] != "CLOSE" ||
			env.Error.Details["reason"] != "delegated_close_disabled" ||
			env.Error.Details["required_stage"] != "V2-Auth" ||
			env.Error.Details["required_gate"] != "D1" ||
			env.Error.Details["exempt_admissions"] != float64(0) ||
			env.Error.Details["close_admissions"] != float64(0) ||
			env.Error.Details["task_state"] != tc.wantState {
			t.Fatalf("%s: unexpected G4a details = %+v", tc.name, env.Error.Details)
		}
	}
	if store.Snapshot().Beads["work-0142"].Status != waitauthority.BeadStatusOpen ||
		store.Snapshot().Beads["work-9999"].Status != waitauthority.BeadStatusInProgress ||
		len(store.Snapshot().Targets) != 0 {
		t.Fatalf("CLOSE refusal mutated beads or targets: %+v", store.Snapshot())
	}

	// Unvalidated extra fields on CLOSE are rejected 400 invalid_request.
	for _, extraBody := range []string{
		`{"v":1,"idempotency_key":"close-extra-1","kind":"verb","verb":"CLOSE","bead":"work-0142","bead_incarnation":"bad"}`,
		`{"v":1,"idempotency_key":"close-extra-2","kind":"verb","verb":"CLOSE","bead":"work-0142","slot_id":"slot-1"}`,
		`{"v":1,"idempotency_key":"close-extra-3","kind":"verb","verb":"CLOSE","bead":"work-0142","receipt_id":"rcpt-1"}`,
	} {
		rec := v1JSONPost(s, "/v1/runs", extraBody, testV1PeerAddr)
		if rec.Code != http.StatusBadRequest || decodeV1Error(t, rec).Error.Details["reason"] != "unknown_field" {
			t.Fatalf("CLOSE extra field %s = %d %s, want 400 unknown_field", extraBody, rec.Code, rec.Body.String())
		}
	}

	// 2. Permanently refuse verb ANSWER with 400 invalid_request and redirect_operation=decision.answer.
	for _, body := range []string{
		`{"v":1,"idempotency_key":"ans-1","kind":"verb","verb":"ANSWER","choice":1}`,
		`{"v":1,"idempotency_key":"ans-2","kind":"verb","verb":"  answer  ","target":"work-0142"}`,
	} {
		rec := v1JSONPost(s, "/v1/runs", body, testV1PeerAddr)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("ANSWER %s: status = %d %s, want 400", body, rec.Code, rec.Body.String())
		}
		env := decodeV1Error(t, rec)
		if env.Error.Code != qmpInvalidRequest || env.Error.Details["redirect_operation"] != "decision.answer" {
			t.Fatalf("ANSWER err = %+v, want invalid_request + redirect_operation=decision.answer", env.Error)
		}
	}

	// 3. Permanently refuse EXEC/RUN/SH/BASH and arbitrary argv/shell with 400 invalid_request.
	for _, body := range []string{
		`{"v":1,"idempotency_key":"exec-1","kind":"verb","verb":"EXEC","target":"work-0142"}`,
		`{"v":1,"idempotency_key":"sh-1","kind":"verb","verb":"SH","target":"work-0142"}`,
		`{"v":1,"idempotency_key":"bash-1","kind":"verb","verb":"BASH","target":"work-0142"}`,
		`{"v":1,"idempotency_key":"argv-1","kind":"verb","verb":"MERGE","argv":["gh","pr","merge"]}`,
		`{"v":1,"idempotency_key":"cmd-1","kind":"verb","verb":"DISPATCH","cmd":"echo hi"}`,
	} {
		rec := v1JSONPost(s, "/v1/runs", body, testV1PeerAddr)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("argv/shell %s: status = %d %s, want 400", body, rec.Code, rec.Body.String())
		}
		env := decodeV1Error(t, rec)
		if env.Error.Code != qmpInvalidRequest || env.Error.Details["reason"] != "arbitrary_argv_forbidden" {
			t.Fatalf("argv/shell err = %+v, want arbitrary_argv_forbidden", env.Error)
		}
	}
}

func TestT3_EffectfulVerbsMergeDispatchConditionalSinkGating(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	// 1. D9 Option 1 goal-first gating: with V1RemoteRunAllowedVerbs empty,
	//    goal succeeds while MERGE and DISPATCH fail 503 remote_verb_not_enabled.
	goalOnlyCfg := TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice, testV1Peer2Device},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice, testV1Peer2Device},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunPolicies: []TapRemoteRunPolicy{
			{Device: testV1PeerDevice, AllowGoal: true, AllowedVerbs: []string{"MERGE", "DISPATCH"}, AllowCancel: true},
			{Device: testV1Peer2Device, AllowGoal: true, AllowedVerbs: []string{"DISPATCH"}, AllowCancel: true},
		},
	}
	s, eng, _, clk := newTestT3Harness(t, t0, testT3Lineage1, goalOnlyCfg)

	recGoal := v1JSONPost(s, "/v1/runs", `{"v":1,"idempotency_key":"g-root","kind":"goal","goal":"Root goal","bead":"work-0142"}`, testV1PeerAddr)
	if recGoal.Code != http.StatusOK {
		t.Fatalf("goal-only stage submit = %d %s", recGoal.Code, recGoal.Body.String())
	}
	rootAdm, err := DecodeWorkAdmissionEnvelopeJSON(recGoal.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}

	mergeQueuedBody := fmt.Sprintf(`{"v":1,"idempotency_key":"m-queued-1","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"parent_run_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-1","why":"checks green"}`,
		rootAdm.Admission.RunID, testT3HeadSHA1, testT3PlanDigest)
	recMergeOff := v1JSONPost(s, "/v1/runs", mergeQueuedBody, testV1PeerAddr)
	if recMergeOff.Code != http.StatusServiceUnavailable {
		t.Fatalf("D9 verb-off MERGE = %d %s, want 503", recMergeOff.Code, recMergeOff.Body.String())
	}
	if env := decodeV1Error(t, recMergeOff); env.Error.Code != qmpUnsupportedAuthority || env.Error.Details["required_gate"] != "D9" {
		t.Fatalf("D9 verb-off MERGE err = %+v", env.Error)
	}
	// Auth-before-authority ordering: peer2 lacks MERGE in its device policy, so
	// even while server-wide D9 V1RemoteRunAllowedVerbs is empty, peer2 gets 403 (not 503).
	recPeer2BeforeD9 := v1JSONPost(s, "/v1/runs", mergeQueuedBody, testV1Peer2Addr)
	if recPeer2BeforeD9.Code != http.StatusForbidden {
		t.Fatalf("peer2 missing MERGE before D9 = %d %s, want 403", recPeer2BeforeD9.Code, recPeer2BeforeD9.Body.String())
	}

	// 2. Enable MERGE & DISPATCH under D9; verify device ceiling (peer2 lacks MERGE -> 403).
	verbsOnCfg := goalOnlyCfg
	verbsOnCfg.V1RemoteRunAllowedVerbs = []string{"MERGE", "DISPATCH"}
	s.setTapConfig(verbsOnCfg)

	recPeer2Merge := v1JSONPost(s, "/v1/runs", mergeQueuedBody, testV1Peer2Addr)
	if recPeer2Merge.Code != http.StatusForbidden {
		t.Fatalf("peer2 missing MERGE ceiling = %d %s, want 403", recPeer2Merge.Code, recPeer2Merge.Body.String())
	}

	// 3. Late-bound / incomplete frozen manifests rejected with 400 invalid_request.
	for _, bad := range []string{
		`{"v":1,"idempotency_key":"m-bad-sha","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":"shortsha","method":"squash","base_ref":"main","checked_plan_digest":"` + testT3PlanDigest + `","slot_id":"slot-1"}`,
		`{"v":1,"idempotency_key":"m-bad-target-pr","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#99","repo":"example/repo","pr":42,"head_sha":"` + testT3HeadSHA1 + `","method":"squash","base_ref":"main","checked_plan_digest":"` + testT3PlanDigest + `","slot_id":"slot-1"}`,
		`{"v":1,"idempotency_key":"m-bad-plan","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":"` + testT3HeadSHA1 + `","method":"squash","base_ref":"main","checked_plan_digest":"not-a-digest","slot_id":"slot-1"}`,
		`{"v":1,"idempotency_key":"d-bad-role","kind":"verb","verb":"DISPATCH","bead":"work-0142","bead_incarnation":1,"workspace_mode":"worktree","slot_id":"slot-2"}`,
	} {
		rec := v1JSONPost(s, "/v1/runs", bad, testV1PeerAddr)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("late-bound manifest %s = %d %s, want 400", bad, rec.Code, rec.Body.String())
		}
	}

	// 4. Unconfigured sink, UnfenceableSink, and RevocableQueueOnly sink ALL fail 503 with 0 sends.
	recNoSink := v1JSONPost(s, "/v1/runs", mergeQueuedBody, testV1PeerAddr)
	if recNoSink.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured MERGE sink = %d %s, want 503", recNoSink.Code, recNoSink.Body.String())
	}
	unfenceable := &waitconsumer.UnfenceableSink{RevocableQueueOnly: true}
	s.setV1T3Sink("MERGE", unfenceable)
	recUnf := v1JSONPost(s, "/v1/runs", mergeQueuedBody, testV1PeerAddr)
	if recUnf.Code != http.StatusServiceUnavailable {
		t.Fatalf("unfenceable MERGE sink = %d %s, want 503", recUnf.Code, recUnf.Body.String())
	}
	if unfenceable.SendCount() != 0 {
		t.Fatalf("unfenceable sink send count = %d, want 0", unfenceable.SendCount())
	}

	// 5. Wire qualified fenceable sinks for MERGE and DISPATCH.
	mergeSink := waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clk)
	dispatchSink := waitconsumer.NewInMemoryConditionalSink(1, "", clk)
	s.setV1T3Sink("MERGE", mergeSink)
	s.setV1T3Sink("DISPATCH", dispatchSink)

	// Queued MERGE run submission admits cleanly (G0a/G0b/key_conflict).
	recMergeQ := v1JSONPost(s, "/v1/runs", mergeQueuedBody, testV1PeerAddr)
	if recMergeQ.Code != http.StatusOK {
		t.Fatalf("queued MERGE submit = %d %s", recMergeQ.Code, recMergeQ.Body.String())
	}
	mergeAdm, err := DecodeWorkAdmissionEnvelopeJSON(recMergeQ.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if mergeAdm.Admission.Deduped || mergeAdm.Admission.RunKind != WorkRunKindVerb {
		t.Fatalf("unexpected queued MERGE admission: %+v", mergeAdm)
	}
	recMergeQReplay := v1JSONPost(s, "/v1/runs", mergeQueuedBody, testV1PeerAddr)
	if recMergeQReplay.Code != http.StatusOK {
		t.Fatalf("queued MERGE replay = %d %s", recMergeQReplay.Code, recMergeQReplay.Body.String())
	}
	mergeReplayAdm, err := DecodeWorkAdmissionEnvelopeJSON(recMergeQReplay.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !mergeReplayAdm.Admission.Deduped || mergeReplayAdm.Admission.RunID != mergeAdm.Admission.RunID {
		t.Fatalf("queued MERGE replay mismatch: %+v", mergeReplayAdm)
	}

	// 6. Issue positive receipt R bound to mergeAdm.Admission.RunID and slot-1,
	//    then execute receipt-backed MERGE through ApplyWait + waitconsumer conditional sink.
	head := testT3HeadSHA1
	rcptMerge := issuePositiveReceiptForTarget(t, eng, "work-0142", mergeAdm.Admission.RunID, "dec-3e4f5a6b7c8d", "slot-1", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))

	mergeExecBody := fmt.Sprintf(`{"v":1,"idempotency_key":"m-exec-1","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-1"}`,
		mergeAdm.Admission.RunID, rcptMerge.ReceiptID, testT3HeadSHA1, testT3PlanDigest)

	// With pending RUN: obligation, admission refuses 409 pending_obligation with 0 sink sends.
	obl, perr := eng.RegisterObligation(context.Background(), waitauthority.RegisterObligationRequest{
		FenceTerm:     1,
		Ingress:       waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true},
		ObligationID:  "obl-112233445566",
		BeadID:        "work-0142",
		CommandDigest: waitauthority.SHA256Digest([]byte("run-cmd")),
	})
	if perr != nil {
		t.Fatalf("RegisterObligation: %v", perr)
	}
	recPendObl := v1JSONPost(s, "/v1/runs", mergeExecBody, testV1PeerAddr)
	if recPendObl.Code != http.StatusConflict {
		t.Fatalf("MERGE with pending RUN: = %d %s, want 409", recPendObl.Code, recPendObl.Body.String())
	}
	if env := decodeV1Error(t, recPendObl); env.Error.Code != qmpPendingObligation {
		t.Fatalf("pending RUN: err = %+v, want pending_obligation", env.Error)
	}
	if mergeSink.SendCount() != 0 {
		t.Fatalf("pending RUN: sent %d times to sink, want 0", mergeSink.SendCount())
	}
	// Clear obligation for next target (fresh target + fresh receipt after obligation removal in clean test harness).
	_ = obl

	// Clean receipt-backed MERGE admission -> 1 sink send, deduped replay -> still 1 send, key conflict -> 409.
	s2, eng2, store2, clk2 := newTestT3Harness(t, t0, testT3Lineage1, verbsOnCfg)
	mergeSink2 := waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clk2)
	dispatchSink2 := waitconsumer.NewInMemoryConditionalSink(1, "", clk2)
	s2.setV1T3Sink("MERGE", mergeSink2)
	s2.setV1T3Sink("DISPATCH", dispatchSink2)

	recM2Q := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"m2-q","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-1"}`, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recM2Q.Code != http.StatusOK {
		t.Fatalf("s2 queued MERGE = %d %s", recM2Q.Code, recM2Q.Body.String())
	}
	m2Adm, _ := DecodeWorkAdmissionEnvelopeJSON(recM2Q.Body.Bytes())
	rcpt2 := issuePositiveReceiptForTarget(t, eng2, "work-0142", m2Adm.Admission.RunID, "dec-4f5a6b7c8d9e", "slot-1", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))

	execM2 := fmt.Sprintf(`{"v":1,"idempotency_key":"m2-exec","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-1"}`,
		m2Adm.Admission.RunID, rcpt2.ReceiptID, testT3HeadSHA1, testT3PlanDigest)
	recExec := v1JSONPost(s2, "/v1/runs", execM2, testV1PeerAddr)
	if recExec.Code != http.StatusOK {
		t.Fatalf("MERGE conditional sink admit = %d %s", recExec.Code, recExec.Body.String())
	}
	execAdm, err := DecodeWorkAdmissionEnvelopeJSON(recExec.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if execAdm.Admission.Deduped || execAdm.Admission.RunID != m2Adm.Admission.RunID || mergeSink2.SendCount() != 1 || mergeSink2.AppliedCount() != 1 {
		t.Fatalf("unexpected MERGE exec result: adm=%+v sends=%d applied=%d", execAdm, mergeSink2.SendCount(), mergeSink2.AppliedCount())
	}
	// Replay exact key -> deduped:true with ZERO extra sink sends!
	clk2.Set(t0.Add(5 * time.Minute))
	recExecReplay := v1JSONPost(s2, "/v1/runs", execM2, testV1PeerAddr)
	if recExecReplay.Code != http.StatusOK {
		t.Fatalf("MERGE exec replay = %d %s", recExecReplay.Code, recExecReplay.Body.String())
	}
	execReplayAdm, _ := DecodeWorkAdmissionEnvelopeJSON(recExecReplay.Body.Bytes())
	if !execReplayAdm.Admission.Deduped || !execReplayAdm.Admission.AcceptedAt.Equal(execAdm.Admission.AcceptedAt) || mergeSink2.SendCount() != 1 {
		t.Fatalf("MERGE exec replay broke idempotency: adm=%+v sends=%d", execReplayAdm, mergeSink2.SendCount())
	}
	// Cross-verb confusion (using MERGE target/receipt on DISPATCH verb) refused 409 target_verb_mismatch with 0 sends.
	recCrossVerb := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"m2-cross-verb","kind":"verb","verb":"DISPATCH","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"role":"worker","workspace_mode":"worktree","slot_id":"slot-1"}`,
		m2Adm.Admission.RunID, rcpt2.ReceiptID), testV1PeerAddr)
	if recCrossVerb.Code != http.StatusConflict || decodeV1Error(t, recCrossVerb).Error.Details["reason"] != "target_verb_mismatch" {
		t.Fatalf("cross-verb confusion = %d %s, want 409 target_verb_mismatch", recCrossVerb.Code, recCrossVerb.Body.String())
	}
	if dispatchSink2.SendCount() != 0 {
		t.Fatalf("cross-verb confusion sent to dispatch sink: %d", dispatchSink2.SendCount())
	}

	// Conflicting payload on same key (including goal reuse of m2-exec!) -> 409 key_conflict, 0 extra sends.
	recExecConf := v1JSONPost(s2, "/v1/runs", `{"v":1,"idempotency_key":"m2-exec","kind":"goal","goal":"conflict","bead":"work-0142"}`, testV1PeerAddr)
	if recExecConf.Code != http.StatusConflict || decodeV1Error(t, recExecConf).Error.Code != qmpKeyConflict {
		t.Fatalf("cross-kind key_conflict = %d %s, want 409 key_conflict", recExecConf.Code, recExecConf.Body.String())
	}

	// 7. DISPATCH conditional sink admission + lost-reply IN_DOUBT (409 effect_indeterminate) + blind retry refused with 0 extra sends!
	recDispQ := v1JSONPost(s2, "/v1/runs", `{"v":1,"idempotency_key":"d2-q","kind":"verb","verb":"DISPATCH","bead":"work-0142","bead_incarnation":1,"role":"worker","workspace_mode":"worktree","slot_id":"slot-disp"}`, testV1PeerAddr)
	if recDispQ.Code != http.StatusOK {
		t.Fatalf("DISPATCH queued submit = %d %s", recDispQ.Code, recDispQ.Body.String())
	}
	d2Adm, _ := DecodeWorkAdmissionEnvelopeJSON(recDispQ.Body.Bytes())
	rcptDisp := issuePositiveReceiptForTarget(t, eng2, "work-0142", d2Adm.Admission.RunID, "dec-5a6b7c8d9e0f", "slot-disp", "dispatch", nil, t0.Add(60*time.Minute), t0.Add(30*time.Minute))

	dispatchSink2.LoseNextReply = true
	dispExec := fmt.Sprintf(`{"v":1,"idempotency_key":"d2-exec","kind":"verb","verb":"DISPATCH","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"role":"worker","workspace_mode":"worktree","slot_id":"slot-disp"}`,
		d2Adm.Admission.RunID, rcptDisp.ReceiptID)
	recIndet := v1JSONPost(s2, "/v1/runs", dispExec, testV1PeerAddr)
	if recIndet.Code != http.StatusConflict || decodeV1Error(t, recIndet).Error.Code != qmpEffectIndeterminate {
		t.Fatalf("lost sink reply = %d %s, want 409 effect_indeterminate", recIndet.Code, recIndet.Body.String())
	}
	if dispatchSink2.SendCount() != 1 {
		t.Fatalf("lost reply send count = %d, want 1", dispatchSink2.SendCount())
	}
	// Blind retry (same key or new key) refuses 409 effect_indeterminate with ZERO additional sends.
	recRetryIndet := v1JSONPost(s2, "/v1/runs", dispExec, testV1PeerAddr)
	if recRetryIndet.Code != http.StatusConflict || decodeV1Error(t, recRetryIndet).Error.Code != qmpEffectIndeterminate {
		t.Fatalf("blind retry of IN_DOUBT = %d %s, want 409 effect_indeterminate", recRetryIndet.Code, recRetryIndet.Body.String())
	}
	if dispatchSink2.SendCount() != 1 {
		t.Fatalf("blind retry of IN_DOUBT sent again: sends=%d, want 1", dispatchSink2.SendCount())
	}

	// 8. Client-supplied observed_head_sha is rejected 400 without tainting HeadDrifted;
	//    invalid/wrong-slot/wrong-target/expired receipts never invoke trusted headObserver;
	//    trusted server-side head drift (H -> H2 -> H) permanently taints target with 0 sends;
	//    exact use_until equality (now == use_until) refuses 410 with 0 sends.
	recM3Q := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"m3-q","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#43","repo":"example/repo","pr":43,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-3"}`, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	m3Adm, _ := DecodeWorkAdmissionEnvelopeJSON(recM3Q.Body.Bytes())
	useUntil3 := t0.Add(20 * time.Minute)
	rcpt3 := issuePositiveReceiptForTarget(t, eng2, "work-0142", m3Adm.Admission.RunID, "dec-6b7c8d9e0f1a", "slot-3", "merge", &head, t0.Add(60*time.Minute), useUntil3)
	beforeSends := mergeSink2.SendCount()

	// Install a trusted server-side head observer that initially reports drifted H2.
	var (
		obsMu    sync.Mutex
		obsHead  = testT3HeadSHA2
		obsCalls int
	)
	s2.setV1T3HeadObserver(func(ctx context.Context, bead, repo string, pr int, targetID string) (string, error) {
		obsMu.Lock()
		defer obsMu.Unlock()
		obsCalls++
		return obsHead, nil
	})

	// (a) Forged client observed_head_sha MUST be rejected 400 unknown_field,
	//     leaving target.HeadDrifted=false and obsCalls=0.
	recForged := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"m3-forged","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#43","repo":"example/repo","pr":43,"head_sha":%q,"observed_head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-3"}`,
		m3Adm.Admission.RunID, rcpt3.ReceiptID, testT3HeadSHA1, testT3HeadSHA2, testT3PlanDigest), testV1PeerAddr)
	if recForged.Code != http.StatusBadRequest || decodeV1Error(t, recForged).Error.Details["reason"] != "unknown_field" {
		t.Fatalf("forged observed_head_sha = %d %s, want 400 unknown_field", recForged.Code, recForged.Body.String())
	}
	if store2.Snapshot().Targets[m3Adm.Admission.RunID].HeadDrifted || obsCalls != 0 {
		t.Fatalf("forged observed_head_sha poisoned target or invoked observer: headDrifted=%v obsCalls=%d",
			store2.Snapshot().Targets[m3Adm.Admission.RunID].HeadDrifted, obsCalls)
	}

	// (b) Wrong-slot or wrong-target receipt MUST fail precheck BEFORE headObserver
	//     and NEVER poison target.HeadDrifted.
	recWrongSlot := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"m3-bad-slot","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#43","repo":"example/repo","pr":43,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-unauthorized"}`,
		m3Adm.Admission.RunID, rcpt3.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recWrongSlot.Code != http.StatusConflict || decodeV1Error(t, recWrongSlot).Error.Details["reason"] != "slot_not_authorized_by_receipt" {
		t.Fatalf("wrong-slot receipt = %d %s, want 409 slot_not_authorized_by_receipt", recWrongSlot.Code, recWrongSlot.Body.String())
	}
	recWrongTargetRcpt := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"m3-bad-rcpt","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#43","repo":"example/repo","pr":43,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-3"}`,
		m3Adm.Admission.RunID, rcptDisp.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recWrongTargetRcpt.Code != http.StatusConflict || decodeV1Error(t, recWrongTargetRcpt).Error.Details["reason"] != "target_ref_mismatch" {
		t.Fatalf("cross-target receipt = %d %s, want 409 target_ref_mismatch", recWrongTargetRcpt.Code, recWrongTargetRcpt.Body.String())
	}
	if store2.Snapshot().Targets[m3Adm.Admission.RunID].HeadDrifted || obsCalls != 0 {
		t.Fatalf("unauthorized receipt poisoned target or invoked observer: headDrifted=%v obsCalls=%d",
			store2.Snapshot().Targets[m3Adm.Admission.RunID].HeadDrifted, obsCalls)
	}

	// (c) Trusted server-side head observer reports H -> H2, then returns H2 -> H:
	//     target is permanently tainted and both refuse 409 head_sha_drifted with 0 sends.
	recDrift := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"m3-drift-1","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#43","repo":"example/repo","pr":43,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-3"}`,
		m3Adm.Admission.RunID, rcpt3.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recDrift.Code != http.StatusConflict || decodeV1Error(t, recDrift).Error.Details["reason"] != "head_sha_drifted" {
		t.Fatalf("trusted head drift = %d %s, want 409 head_sha_drifted", recDrift.Code, recDrift.Body.String())
	}
	if !store2.Snapshot().Targets[m3Adm.Admission.RunID].HeadDrifted || obsCalls != 1 {
		t.Fatalf("trusted head drift did not commit HeadDrifted: headDrifted=%v obsCalls=%d",
			store2.Snapshot().Targets[m3Adm.Admission.RunID].HeadDrifted, obsCalls)
	}
	obsMu.Lock()
	obsHead = testT3HeadSHA1
	obsMu.Unlock()
	recRevert := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"m3-drift-2","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#43","repo":"example/repo","pr":43,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-3"}`,
		m3Adm.Admission.RunID, rcpt3.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recRevert.Code != http.StatusConflict || decodeV1Error(t, recRevert).Error.Details["reason"] != "head_sha_drifted" {
		t.Fatalf("H->H2->H revert = %d %s, want 409 head_sha_drifted", recRevert.Code, recRevert.Body.String())
	}
	// Advance clock to exact use_until equality -> 410 decision_expired (precheck blocks before observer).
	obsBeforeExp := obsCalls
	clk2.Set(useUntil3)
	recExp := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"m3-exp","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#43","repo":"example/repo","pr":43,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-3"}`,
		m3Adm.Admission.RunID, rcpt3.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recExp.Code != http.StatusGone || decodeV1Error(t, recExp).Error.Code != qmpDecisionExpired {
		t.Fatalf("use_until equality = %d %s, want 410 decision_expired", recExp.Code, recExp.Body.String())
	}
	if obsCalls != obsBeforeExp {
		t.Fatalf("expired receipt invoked headObserver: before=%d after=%d", obsBeforeExp, obsCalls)
	}
	if mergeSink2.SendCount() != beforeSends {
		t.Fatalf("drifted/expired MERGE sent to sink: before=%d after=%d", beforeSends, mergeSink2.SendCount())
	}
}

func TestT3_H3ObjectSpecificCancelPreservingReceiptsAndRUN(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	run1 := "run-a-11112222333344445555666677778888"
	s, eng, store, clk := newTestT3Harness(t, t0, testT3Lineage1, TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice, testV1Peer2Device},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice, testV1Peer2Device},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{"MERGE", "DISPATCH"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{
			{
				Device:            testV1PeerDevice,
				AllowGoal:         true,
				AllowedVerbs:      []string{"MERGE", "DISPATCH"},
				AllowCancel:       true,
				CancelTargetKinds: []string{"run", "effect_slot", "pending_submission", "message_delivery"},
			},
			{
				// Default CancelTargetKinds => only "run" and "effect_slot"
				Device:      testV1Peer2Device,
				AllowGoal:   true,
				AllowCancel: true,
			},
		},
	}, func(snap *waitauthority.StateSnapshot) {
		snap.Targets[run1] = &waitauthority.TargetRecord{
			TargetID:        run1,
			RunID:           run1,
			RunKind:         WorkRunKindGoal,
			BeadID:          "work-0142",
			BeadIncarnation: 1,
			Attempt:         1,
			CancelGen:       1,
			State:           waitauthority.RunStateQueued,
			CreatedAt:       t0,
			UpdatedAt:       t0,
		}
		snap.EffectSlots[waitauthority.EffectSlotKey(run1, "slot-planned")] = &waitauthority.EffectSlotRecord{
			SlotID:          "slot-planned",
			TargetID:        run1,
			BeadID:          "work-0142",
			BeadIncarnation: 1,
			Attempt:         1,
			Kind:            "worker.dispatch",
			Target:          "work-0142",
			State:           waitauthority.EffectPlanned,
			Provenance:      waitauthority.EffectProvAuthoritativeV2,
		}
	})
	mergeSink := waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clk)
	dispatchSink := waitconsumer.NewInMemoryConditionalSink(1, "", clk)
	s.setV1T3Sink("MERGE", mergeSink)
	s.setV1T3Sink("DISPATCH", dispatchSink)

	// 1. Canonical run_id syntax, legacy immutability, absent target, and forbidden cancel targets.
	if rec := v1JSONPost(s, "/v1/runs/run-a-1234/cancel", `{"v":1,"idempotency_key":"c-short"}`, testV1PeerAddr); rec.Code != http.StatusBadRequest {
		t.Fatalf("short run_id cancel = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if rec := v1JSONPost(s, "/v1/runs/run-g-0123456789ab/cancel", `{"v":1,"idempotency_key":"c-leg"}`, testV1PeerAddr); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("legacy run-g-* cancel = %d %s, want 503", rec.Code, rec.Body.String())
	}
	if rec := v1JSONPost(s, "/v1/runs/run-a-99999999999999999999999999999999/cancel", `{"v":1,"idempotency_key":"c-abs"}`, testV1PeerAddr); rec.Code != http.StatusNotFound {
		t.Fatalf("absent run_id cancel = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if len(store.Snapshot().Cancellations) != 0 {
		t.Fatalf("absent cancel created %d tombstones, want 0", len(store.Snapshot().Cancellations))
	}

	for _, kind := range []string{"answer", "receipt", "human_answer", "obligation"} {
		rec := v1JSONPost(s, "/v1/runs/"+run1+"/cancel", fmt.Sprintf(`{"v":1,"idempotency_key":"c-forbid-%s","target_kind":%q}`, kind, kind), testV1PeerAddr)
		if rec.Code != http.StatusBadRequest || decodeV1Error(t, rec).Error.Details["reason"] != "no_cancel_human_answer_verb" {
			t.Fatalf("cancel %s = %d %s, want 400 no_cancel_human_answer_verb", kind, rec.Code, rec.Body.String())
		}
	}
	recDecCan := v1JSONPost(s, "/v1/runs/"+run1+"/cancel", `{"v":1,"idempotency_key":"c-dec","target_kind":"decision_presentation"}`, testV1PeerAddr)
	if recDecCan.Code != http.StatusForbidden || decodeV1Error(t, recDecCan).Error.Details["reason"] != "device_cannot_cancel_decision_presentation" {
		t.Fatalf("cancel decision_presentation = %d %s, want 403", recDecCan.Code, recDecCan.Body.String())
	}
	// Peer2 lacks pending_submission in CancelTargetKinds ceiling -> 403 pre-lookup.
	recP2Sub := v1JSONPost(s, "/v1/runs/"+run1+"/cancel", `{"v":1,"idempotency_key":"c-p2-sub","target_kind":"pending_submission","target_id":"sub-1"}`, testV1Peer2Addr)
	if recP2Sub.Code != http.StatusForbidden {
		t.Fatalf("peer2 pending_submission ceiling = %d %s, want 403", recP2Sub.Code, recP2Sub.Body.String())
	}

	// 2. Register a committed receipt R and a pending RUN: obligation on work-0142,
	//    then cancel preventable slot-planned and run1 -> verify BOTH R and RUN: survive!
	rcpt1 := issuePositiveReceiptForTarget(t, eng, "work-0142", run1, "dec-7c8d9e0f1a2b", "slot-planned", "dispatch", nil, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	_, perr := eng.RegisterObligation(context.Background(), waitauthority.RegisterObligationRequest{
		FenceTerm:     1,
		Ingress:       waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true},
		ObligationID:  "obl-223344556677",
		BeadID:        "work-0142",
		CommandDigest: waitauthority.SHA256Digest([]byte("run-before-cancel")),
	})
	if perr != nil {
		t.Fatalf("RegisterObligation: %v", perr)
	}

	// Suppress preventable effect_slot first: slot suppressed, R & RUN: intact!
	recSlotCan := v1JSONPost(s, "/v1/runs/"+run1+"/cancel", `{"v":1,"idempotency_key":"c-slot-1","target_kind":"effect_slot","slot_id":"slot-planned","reason":"stop future slot"}`, testV1PeerAddr)
	if recSlotCan.Code != http.StatusOK {
		t.Fatalf("cancel preventable effect_slot = %d %s", recSlotCan.Code, recSlotCan.Body.String())
	}
	slotAdm, err := DecodeWorkAdmissionEnvelopeJSON(recSlotCan.Body.Bytes())
	if err != nil {
		t.Fatalf("decode slot cancel admission: %v", err)
	}
	if slotAdm.Admission.Status != WorkAdmissionStatusCanceled || slotAdm.Admission.Deduped || slotAdm.Cancel == nil || slotAdm.Cancel.Disposition != "suppressed" || slotAdm.Cancel.SlotID != "slot-planned" {
		t.Fatalf("unexpected slot cancel admission: %+v", slotAdm)
	}
	if got := store.Snapshot().EffectSlots[waitauthority.EffectSlotKey(run1, "slot-planned")]; got.State != waitauthority.EffectSuppressed || !got.Invalidated {
		t.Fatalf("slot-planned not suppressed: %+v", got)
	}
	if _, hasR := store.Snapshot().Receipts[rcpt1.ReceiptID]; !hasR {
		t.Fatalf("cancel erased committed receipt R %s", rcpt1.ReceiptID)
	}
	if store.Snapshot().Obligations["obl-223344556677"].State != waitauthority.ObligationPending {
		t.Fatalf("cancel erased pending RUN: obligation")
	}

	// Wrong expected_stamp on run cancel fails 409 expected_stamp_mismatch.
	recBadStamp := v1JSONPost(s, "/v1/runs/"+run1+"/cancel", `{"v":1,"idempotency_key":"c-run-bad","target_kind":"run","expected_stamp":"cancel_gen:99","reason":"wrong stamp"}`, testV1PeerAddr)
	if recBadStamp.Code != http.StatusConflict || decodeV1Error(t, recBadStamp).Error.Details["reason"] != "expected_stamp_mismatch" {
		t.Fatalf("wrong expected_stamp = %d %s, want 409 expected_stamp_mismatch", recBadStamp.Code, recBadStamp.Body.String())
	}

	// Matching expected_stamp="cancel_gen:1" cancels run1, advances cancel_gen, preserves R & RUN:!
	runCanBody := `{"v":1,"idempotency_key":"c-run-1","target_kind":"run","expected_stamp":"cancel_gen:1","reason":"operator stopped run"}`
	recRunCan := v1JSONPost(s, "/v1/runs/"+run1+"/cancel", runCanBody, testV1PeerAddr)
	if recRunCan.Code != http.StatusOK {
		t.Fatalf("cancel run1 = %d %s", recRunCan.Code, recRunCan.Body.String())
	}
	runCanAdm, err := DecodeWorkAdmissionEnvelopeJSON(recRunCan.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if runCanAdm.Admission.Deduped || runCanAdm.Cancel == nil || runCanAdm.Cancel.Disposition != "target_canceled" {
		t.Fatalf("unexpected run cancel admission: %+v", runCanAdm)
	}
	if tr := store.Snapshot().Targets[run1]; !tr.Canceled || !tr.Terminal || tr.CancelGen != 2 || tr.State != waitauthority.RunStateBlocked {
		t.Fatalf("run1 post-cancel target = %+v", tr)
	}
	// Register a second RUN: obligation AFTER cancel and verify BOTH RUN: obligations + R stay intact!
	if _, perr := eng.RegisterObligation(context.Background(), waitauthority.RegisterObligationRequest{
		FenceTerm:     1,
		Ingress:       waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true},
		ObligationID:  "obl-334455667788",
		BeadID:        "work-0142",
		CommandDigest: waitauthority.SHA256Digest([]byte("run-after-cancel")),
	}); perr != nil {
		t.Fatalf("RegisterObligation(after cancel): %v", perr)
	}
	if _, hasR := store.Snapshot().Receipts[rcpt1.ReceiptID]; !hasR {
		t.Fatalf("run cancel erased committed receipt R %s", rcpt1.ReceiptID)
	}
	if store.Snapshot().Obligations["obl-223344556677"].State != waitauthority.ObligationPending ||
		store.Snapshot().Obligations["obl-334455667788"].State != waitauthority.ObligationPending {
		t.Fatalf("run cancel did not preserve both pending RUN: obligations")
	}

	// Exact-key replay (including same expected_stamp="cancel_gen:1" after CancelGen became 2!) returns deduped:true with immutable AcceptedAt & CancelID!
	clk.Set(t0.Add(3 * time.Minute))
	recRunCanReplay := v1JSONPost(s, "/v1/runs/"+run1+"/cancel", runCanBody, testV1PeerAddr)
	if recRunCanReplay.Code != http.StatusOK {
		t.Fatalf("cancel run1 exact-key replay = %d %s", recRunCanReplay.Code, recRunCanReplay.Body.String())
	}
	runCanReplay, err := DecodeWorkAdmissionEnvelopeJSON(recRunCanReplay.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !runCanReplay.Admission.Deduped || !runCanReplay.Admission.AcceptedAt.Equal(runCanAdm.Admission.AcceptedAt) || runCanReplay.Cancel.CancelID != runCanAdm.Cancel.CancelID {
		t.Fatalf("cancel replay mismatch: orig=%+v replay=%+v", runCanAdm, runCanReplay)
	}
	// Conflicting payload on same cancel key -> 409 key_conflict.
	recRunCanConf := v1JSONPost(s, "/v1/runs/"+run1+"/cancel", `{"v":1,"idempotency_key":"c-run-1","target_kind":"run","expected_stamp":"cancel_gen:1","reason":"different reason"}`, testV1PeerAddr)
	if recRunCanConf.Code != http.StatusConflict || decodeV1Error(t, recRunCanConf).Error.Code != qmpKeyConflict {
		t.Fatalf("cancel key_conflict = %d %s, want 409 key_conflict", recRunCanConf.Code, recRunCanConf.Body.String())
	}

	// 3. Post-admission cancel (409 already_admitted, G3 Block 1 parity!) & IN_DOUBT cancel (409 effect_indeterminate),
	//    plus H3 pending_submission (S) & message_delivery (D) cancellation, all preserving R and RUN:!
	runSD := "run-a-22223333444455556666777788889999"
	sAdmit, engAdmit, storeAdmit, clkAdmit := newTestT3Harness(t, t0, testT3Lineage1, TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{"MERGE", "DISPATCH"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{{
			Device:            testV1PeerDevice,
			AllowGoal:         true,
			AllowedVerbs:      []string{"MERGE", "DISPATCH"},
			AllowCancel:       true,
			CancelTargetKinds: []string{"run", "effect_slot", "pending_submission", "message_delivery"},
		}},
	}, func(snap *waitauthority.StateSnapshot) {
		snap.Targets[runSD] = &waitauthority.TargetRecord{
			TargetID:        runSD,
			RunID:           runSD,
			RunKind:         WorkRunKindGoal,
			BeadID:          "work-9999",
			BeadIncarnation: 1,
			Attempt:         1,
			CancelGen:       1,
			State:           waitauthority.RunStateQueued,
			CreatedAt:       t0,
			UpdatedAt:       t0,
		}
		snap.Submissions["sub-pending-1"] = &waitauthority.SubmissionRecord{
			SubmissionID: "sub-pending-1",
			BeadID:       "work-9999",
			TargetID:     runSD,
			PrincipalID:  "worker:work-9999",
			State:        waitauthority.SubmissionPending,
			CreatedAt:    t0,
			UpdatedAt:    t0,
		}
		snap.Submissions["sub-accepted-1"] = &waitauthority.SubmissionRecord{
			SubmissionID: "sub-accepted-1",
			BeadID:       "work-9999",
			TargetID:     runSD,
			PrincipalID:  "worker:work-9999",
			State:        waitauthority.SubmissionAccepted,
			ReceiptID:    "rcpt-aabbccddeeff",
			CreatedAt:    t0,
			UpdatedAt:    t0,
		}
		snap.Deliveries["del-pending-1"] = &waitauthority.DeliveryRecord{
			DeliveryID:  "del-pending-1",
			BeadID:      "work-9999",
			TargetID:    runSD,
			RecipientID: "worker:work-9999",
			State:       waitauthority.DeliveryPending,
		}
		snap.Deliveries["del-claimed-1"] = &waitauthority.DeliveryRecord{
			DeliveryID:  "del-claimed-1",
			BeadID:      "work-9999",
			TargetID:    runSD,
			RecipientID: "worker:work-9999",
			State:       waitauthority.DeliveryClaimed,
		}
		snap.Deliveries["del-delivered-1"] = &waitauthority.DeliveryRecord{
			DeliveryID:  "del-delivered-1",
			BeadID:      "work-9999",
			TargetID:    runSD,
			RecipientID: "worker:work-9999",
			State:       waitauthority.DeliveryDelivered,
		}
	})
	mSink := waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clkAdmit)
	dSink := waitconsumer.NewInMemoryConditionalSink(1, "", clkAdmit)
	sAdmit.setV1T3Sink("MERGE", mSink)
	sAdmit.setV1T3Sink("DISPATCH", dSink)

	// Submit & admit MERGE slot-1, then register a pending RUN: obligation, then attempt cancel -> 409 already_admitted!
	recMQ := v1JSONPost(sAdmit, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"mq-admit","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-1"}`, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	mAdm, _ := DecodeWorkAdmissionEnvelopeJSON(recMQ.Body.Bytes())
	head := testT3HeadSHA1
	rcptM := issuePositiveReceiptForTarget(t, engAdmit, "work-0142", mAdm.Admission.RunID, "dec-8d9e0f1a2b3c", "slot-1", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	recME := v1JSONPost(sAdmit, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"me-admit","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-1"}`,
		mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recME.Code != http.StatusOK {
		t.Fatalf("admit MERGE slot-1 = %d %s", recME.Code, recME.Body.String())
	}
	if _, perr := engAdmit.RegisterObligation(context.Background(), waitauthority.RegisterObligationRequest{
		FenceTerm:     1,
		Ingress:       waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true},
		ObligationID:  "obl-223344556677",
		BeadID:        "work-0142",
		CommandDigest: waitauthority.SHA256Digest([]byte("post-admit-run")),
	}); perr != nil {
		t.Fatal(perr)
	}

	// Both slot cancel and run cancel return 409 already_admitted with pending_obligations_unchanged and preserve R & RUN:!
	for _, body := range []string{
		`{"v":1,"idempotency_key":"c-post-slot","target_kind":"effect_slot","slot_id":"slot-1"}`,
		`{"v":1,"idempotency_key":"c-post-run","target_kind":"run"}`,
	} {
		recPost := v1JSONPost(sAdmit, "/v1/runs/"+mAdm.Admission.RunID+"/cancel", body, testV1PeerAddr)
		if recPost.Code != http.StatusConflict {
			t.Fatalf("post-admission cancel %s = %d %s, want 409", body, recPost.Code, recPost.Body.String())
		}
		errEnv := decodeV1Error(t, recPost)
		if errEnv.Error.Code != qmpAlreadyAdmitted || errEnv.Error.Details["slot_id"] != "slot-1" || errEnv.Error.Details["receipt_id"] != rcptM.ReceiptID {
			t.Fatalf("post-admission cancel err = %+v", errEnv.Error)
		}
		unchanged, _ := errEnv.Error.Details["pending_obligations_unchanged"].([]any)
		if len(unchanged) != 1 || unchanged[0] != "obl-223344556677" {
			t.Fatalf("pending_obligations_unchanged = %+v, want [obl-223344556677]", errEnv.Error.Details["pending_obligations_unchanged"])
		}
	}
	if _, hasR := storeAdmit.Snapshot().Receipts[rcptM.ReceiptID]; !hasR {
		t.Fatalf("post-admission cancel erased receipt %s", rcptM.ReceiptID)
	}
	if storeAdmit.Snapshot().Obligations["obl-223344556677"].State != waitauthority.ObligationPending {
		t.Fatalf("post-admission cancel erased pending RUN:")
	}

	// 4. IN_DOUBT slot cancel (both slot & run) returns 409 effect_indeterminate!
	recDQ := v1JSONPost(sAdmit, "/v1/runs", `{"v":1,"idempotency_key":"dq-indet","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"role":"worker","workspace_mode":"worktree","slot_id":"slot-ind"}`, testV1PeerAddr)
	dAdm, _ := DecodeWorkAdmissionEnvelopeJSON(recDQ.Body.Bytes())
	rcptD := issuePositiveReceiptForTarget(t, engAdmit, "work-9999", dAdm.Admission.RunID, "dec-9e0f1a2b3c4d", "slot-ind", "dispatch", nil, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	dSink.LoseNextReply = true
	recDE := v1JSONPost(sAdmit, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"de-indet","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"role":"worker","workspace_mode":"worktree","slot_id":"slot-ind"}`,
		dAdm.Admission.RunID, rcptD.ReceiptID), testV1PeerAddr)
	if recDE.Code != http.StatusConflict || decodeV1Error(t, recDE).Error.Code != qmpEffectIndeterminate {
		t.Fatalf("expected IN_DOUBT setup, got %d %s", recDE.Code, recDE.Body.String())
	}
	for _, body := range []string{
		`{"v":1,"idempotency_key":"c-ind-slot","target_kind":"effect_slot","slot_id":"slot-ind"}`,
		`{"v":1,"idempotency_key":"c-ind-run","target_kind":"run"}`,
	} {
		recIndCan := v1JSONPost(sAdmit, "/v1/runs/"+dAdm.Admission.RunID+"/cancel", body, testV1PeerAddr)
		if recIndCan.Code != http.StatusConflict || decodeV1Error(t, recIndCan).Error.Code != qmpEffectIndeterminate {
			t.Fatalf("IN_DOUBT cancel %s = %d %s, want 409 effect_indeterminate", body, recIndCan.Code, recIndCan.Body.String())
		}
	}

	// 5. H3 pending_submission (S) and message_delivery (D) cancellation & in-flight delivery_unknown.
	recSubP := v1JSONPost(sAdmit, "/v1/runs/"+runSD+"/cancel", `{"v":1,"idempotency_key":"c-sub-p","target_kind":"pending_submission","target_id":"sub-pending-1"}`, testV1PeerAddr)
	if recSubP.Code != http.StatusOK {
		t.Fatalf("cancel pending submission = %d %s", recSubP.Code, recSubP.Body.String())
	}
	if adm, err := DecodeWorkAdmissionEnvelopeJSON(recSubP.Body.Bytes()); err != nil || adm.Cancel.Disposition != "canceled" {
		t.Fatalf("pending submission cancel adm = %+v err=%v", adm, err)
	}
	recSubA := v1JSONPost(sAdmit, "/v1/runs/"+runSD+"/cancel", `{"v":1,"idempotency_key":"c-sub-a","target_kind":"pending_submission","target_id":"sub-accepted-1"}`, testV1PeerAddr)
	if recSubA.Code != http.StatusConflict || decodeV1Error(t, recSubA).Error.Details["reason"] != "too_late_decision_committed" {
		t.Fatalf("accepted submission cancel = %d %s, want 409 too_late_decision_committed", recSubA.Code, recSubA.Body.String())
	}
	recDelP := v1JSONPost(sAdmit, "/v1/runs/"+runSD+"/cancel", `{"v":1,"idempotency_key":"c-del-p","target_kind":"message_delivery","target_id":"del-pending-1"}`, testV1PeerAddr)
	if recDelP.Code != http.StatusOK {
		t.Fatalf("cancel pending delivery = %d %s", recDelP.Code, recDelP.Body.String())
	}
	if adm, err := DecodeWorkAdmissionEnvelopeJSON(recDelP.Body.Bytes()); err != nil || adm.Admission.Status != WorkAdmissionStatusCanceled || adm.Cancel.Disposition != "delivery_suppressed" {
		t.Fatalf("pending delivery cancel adm = %+v err=%v", adm, err)
	}
	recDelC := v1JSONPost(sAdmit, "/v1/runs/"+runSD+"/cancel", `{"v":1,"idempotency_key":"c-del-c","target_kind":"message_delivery","target_id":"del-claimed-1"}`, testV1PeerAddr)
	if recDelC.Code != http.StatusOK {
		t.Fatalf("cancel claimed delivery = %d %s", recDelC.Code, recDelC.Body.String())
	}
	if adm, err := DecodeWorkAdmissionEnvelopeJSON(recDelC.Body.Bytes()); err != nil || adm.Admission.Status != WorkAdmissionStatusIndeterminate || adm.Cancel.Disposition != "delivery_unknown" {
		t.Fatalf("claimed delivery cancel must report indeterminate/delivery_unknown, got %+v err=%v", adm, err)
	}
	recDelD := v1JSONPost(sAdmit, "/v1/runs/"+runSD+"/cancel", `{"v":1,"idempotency_key":"c-del-d","target_kind":"message_delivery","target_id":"del-delivered-1"}`, testV1PeerAddr)
	if recDelD.Code != http.StatusConflict || decodeV1Error(t, recDelD).Error.Details["reason"] != "too_late_already_delivered" {
		t.Fatalf("delivered delivery cancel = %d %s, want 409 too_late_already_delivered", recDelD.Code, recDelD.Body.String())
	}
	// Cross-run submission/delivery targeting returns uniform 404 not_found.
	recCross := v1JSONPost(sAdmit, "/v1/runs/"+mAdm.Admission.RunID+"/cancel", `{"v":1,"idempotency_key":"c-cross","target_kind":"pending_submission","target_id":"sub-pending-1"}`, testV1PeerAddr)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("cross-run submission cancel = %d %s, want 404", recCross.Code, recCross.Body.String())
	}
}

func TestT3_QueuedBeadIncarnationAndNonActiveBeadValidation(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	cfg := TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{"MERGE", "DISPATCH"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{{
			Device:       testV1PeerDevice,
			AllowGoal:    true,
			AllowedVerbs: []string{"MERGE", "DISPATCH"},
			AllowCancel:  true,
		}},
	}
	s, eng, store, clk := newTestT3Harness(t, t0, testT3Lineage1, cfg, func(snap *waitauthority.StateSnapshot) {
		snap.Beads["work-0199"] = &waitauthority.BeadRecord{
			BeadID:      "work-0199",
			Kind:        waitauthority.BeadKindTask,
			Incarnation: 1,
			Status:      waitauthority.BeadStatusClosed,
		}
	})
	s.setV1T3Sink("MERGE", waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clk))
	s.setV1T3Sink("DISPATCH", waitconsumer.NewInMemoryConditionalSink(1, "", clk))

	// Reopen work-0142 to bump bead incarnation from 1 -> 2.
	reopened, perr := eng.ReopenBead(context.Background(), waitauthority.ReopenBeadRequest{
		FenceTerm: 1,
		Ingress:   waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true},
		BeadID:    "work-0142",
		NewStatus: waitauthority.BeadStatusOpen,
		Reason:    "reopened for follow-up",
	})
	if perr != nil || reopened.Incarnation != 2 {
		t.Fatalf("ReopenBead = %+v err=%v, want incarnation 2", reopened, perr)
	}

	// 1. Stale bead_incarnation=1 on queued MERGE and DISPATCH fails 409 bead_incarnation_drifted with 0 targets.
	staleMerge := fmt.Sprintf(`{"v":1,"idempotency_key":"stale-m-1","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#44","repo":"example/repo","pr":44,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m1"}`, testT3HeadSHA1, testT3PlanDigest)
	if rec := v1JSONPost(s, "/v1/runs", staleMerge, testV1PeerAddr); rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Details["reason"] != "bead_incarnation_drifted" {
		t.Fatalf("stale queued MERGE = %d %s, want 409 bead_incarnation_drifted", rec.Code, rec.Body.String())
	}
	staleDisp := `{"v":1,"idempotency_key":"stale-d-1","kind":"verb","verb":"DISPATCH","bead":"work-0142","bead_incarnation":1,"role":"worker","workspace_mode":"worktree","slot_id":"slot-d1"}`
	if rec := v1JSONPost(s, "/v1/runs", staleDisp, testV1PeerAddr); rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Details["reason"] != "bead_incarnation_drifted" {
		t.Fatalf("stale queued DISPATCH = %d %s, want 409 bead_incarnation_drifted", rec.Code, rec.Body.String())
	}

	// 2. Closed/non-active bead fails 409 bead_not_active for queued MERGE and DISPATCH.
	closedMerge := fmt.Sprintf(`{"v":1,"idempotency_key":"closed-m-1","kind":"verb","verb":"MERGE","bead":"work-0199","bead_incarnation":1,"target":"example/repo#44","repo":"example/repo","pr":44,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-mc"}`, testT3HeadSHA1, testT3PlanDigest)
	if rec := v1JSONPost(s, "/v1/runs", closedMerge, testV1PeerAddr); rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Details["reason"] != "bead_not_active" {
		t.Fatalf("closed bead queued MERGE = %d %s, want 409 bead_not_active", rec.Code, rec.Body.String())
	}
	closedDisp := `{"v":1,"idempotency_key":"closed-d-1","kind":"verb","verb":"DISPATCH","bead":"work-0199","bead_incarnation":1,"role":"worker","workspace_mode":"worktree","slot_id":"slot-dc"}`
	if rec := v1JSONPost(s, "/v1/runs", closedDisp, testV1PeerAddr); rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Details["reason"] != "bead_not_active" {
		t.Fatalf("closed bead queued DISPATCH = %d %s, want 409 bead_not_active", rec.Code, rec.Body.String())
	}

	// 3. Untracked bead defaults to incarnation 1; submitting incarnation=2 refuses 409 bead_incarnation_drifted.
	badNew := `{"v":1,"idempotency_key":"new-d-bad","kind":"verb","verb":"DISPATCH","bead":"work-7777","bead_incarnation":2,"role":"worker","workspace_mode":"worktree","slot_id":"slot-dn"}`
	if rec := v1JSONPost(s, "/v1/runs", badNew, testV1PeerAddr); rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Details["reason"] != "bead_incarnation_drifted" {
		t.Fatalf("untracked bead inc=2 = %d %s, want 409 bead_incarnation_drifted", rec.Code, rec.Body.String())
	}
	if len(store.Snapshot().Targets) != 0 {
		t.Fatalf("refused queued verb submissions created %d targets, want 0", len(store.Snapshot().Targets))
	}

	// 4. Current bead_incarnation=2 on reopened work-0142 succeeds for both MERGE and DISPATCH.
	okMerge := fmt.Sprintf(`{"v":1,"idempotency_key":"ok-m-2","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":2,"target":"example/repo#44","repo":"example/repo","pr":44,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m2"}`, testT3HeadSHA1, testT3PlanDigest)
	recOKM := v1JSONPost(s, "/v1/runs", okMerge, testV1PeerAddr)
	if recOKM.Code != http.StatusOK {
		t.Fatalf("current inc=2 queued MERGE = %d %s", recOKM.Code, recOKM.Body.String())
	}
	admM, err := DecodeWorkAdmissionEnvelopeJSON(recOKM.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Snapshot().Targets[admM.Admission.RunID]; got == nil || got.BeadIncarnation != 2 {
		t.Fatalf("admitted MERGE target = %+v, want BeadIncarnation=2", got)
	}
	okDisp := `{"v":1,"idempotency_key":"ok-d-2","kind":"verb","verb":"DISPATCH","bead":"work-0142","bead_incarnation":2,"role":"worker","workspace_mode":"worktree","slot_id":"slot-d2"}`
	recOKD := v1JSONPost(s, "/v1/runs", okDisp, testV1PeerAddr)
	if recOKD.Code != http.StatusOK {
		t.Fatalf("current inc=2 queued DISPATCH = %d %s", recOKD.Code, recOKD.Body.String())
	}
	// Exact replay of queued MERGE survives even after bead is reopened again (inc=3).
	if _, perr := eng.ReopenBead(context.Background(), waitauthority.ReopenBeadRequest{
		FenceTerm: 1,
		Ingress:   waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true},
		BeadID:    "work-0142",
		NewStatus: waitauthority.BeadStatusOpen,
		Reason:    "reopened again",
	}); perr != nil {
		t.Fatal(perr)
	}
	recReplayM := v1JSONPost(s, "/v1/runs", okMerge, testV1PeerAddr)
	if recReplayM.Code != http.StatusOK {
		t.Fatalf("replay of admitted queued MERGE after reopen = %d %s", recReplayM.Code, recReplayM.Body.String())
	}
	admMRep, err := DecodeWorkAdmissionEnvelopeJSON(recReplayM.Body.Bytes())
	if err != nil || !admMRep.Admission.Deduped || admMRep.Admission.RunID != admM.Admission.RunID {
		t.Fatalf("replay queued MERGE = %+v err=%v", admMRep, err)
	}
}

func TestT3_H3CancelCrossKindKeyConflictAndExpectedStampAllKinds(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	runA := "run-a-12121212121212121212121212121212"
	runB := "run-a-34343434343434343434343434343434"
	cfg := TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{"MERGE", "DISPATCH"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{{
			Device:            testV1PeerDevice,
			AllowGoal:         true,
			AllowedVerbs:      []string{"MERGE", "DISPATCH"},
			AllowCancel:       true,
			CancelTargetKinds: []string{"run", "effect_slot", "pending_submission", "message_delivery"},
		}},
	}
	s, eng, store, _ := newTestT3Harness(t, t0, testT3Lineage1, cfg, func(snap *waitauthority.StateSnapshot) {
		for _, rid := range []string{runA, runB} {
			snap.Targets[rid] = &waitauthority.TargetRecord{
				TargetID:        rid,
				RunID:           rid,
				RunKind:         WorkRunKindGoal,
				BeadID:          "work-0142",
				BeadIncarnation: 1,
				Attempt:         1,
				CancelGen:       1,
				State:           waitauthority.RunStateQueued,
				CreatedAt:       t0,
				UpdatedAt:       t0,
			}
		}
		snap.EffectSlots[waitauthority.EffectSlotKey(runA, "slot-a")] = &waitauthority.EffectSlotRecord{
			SlotID: "slot-a", TargetID: runA, BeadID: "work-0142", BeadIncarnation: 1,
			Attempt: 1, Kind: "worker.dispatch", Target: "work-0142",
			State: waitauthority.EffectPlanned, Provenance: waitauthority.EffectProvAuthoritativeV2,
		}
		snap.Submissions["sub-a"] = &waitauthority.SubmissionRecord{
			SubmissionID: "sub-a", BeadID: "work-0142", TargetID: runA,
			PrincipalID: v1T3PrincipalID(testV1PeerDevice), State: waitauthority.SubmissionPending,
			CreatedAt: t0, UpdatedAt: t0,
		}
		snap.Deliveries["del-a"] = &waitauthority.DeliveryRecord{
			DeliveryID: "del-a", BeadID: "work-0142", TargetID: runA,
			RecipientID: "worker:work-0142", State: waitauthority.DeliveryPending,
		}
		snap.Deliveries["del-b"] = &waitauthority.DeliveryRecord{
			DeliveryID: "del-b", BeadID: "work-0142", TargetID: runB,
			RecipientID: "worker:work-0142", State: waitauthority.DeliveryPending,
		}
	})

	// 1. Mismatched expected_stamp MUST fail 409 expected_stamp_mismatch on ALL FOUR target kinds with zero mutation!
	for _, tc := range []struct {
		name string
		body string
	}{
		{"effect_slot", `{"v":1,"idempotency_key":"stamp-slot-bad","target_kind":"effect_slot","slot_id":"slot-a","expected_stamp":"cancel_gen:999"}`},
		{"pending_submission", `{"v":1,"idempotency_key":"stamp-sub-bad","target_kind":"pending_submission","target_id":"sub-a","expected_stamp":"cancel_gen:999"}`},
		{"message_delivery", `{"v":1,"idempotency_key":"stamp-del-bad","target_kind":"message_delivery","target_id":"del-a","expected_stamp":"cancel_gen:999"}`},
		{"run", `{"v":1,"idempotency_key":"stamp-run-bad","target_kind":"run","expected_stamp":"cancel_gen:999"}`},
	} {
		rec := v1JSONPost(s, "/v1/runs/"+runA+"/cancel", tc.body, testV1PeerAddr)
		if rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Details["reason"] != "expected_stamp_mismatch" {
			t.Fatalf("mismatched expected_stamp (%s) = %d %s, want 409 expected_stamp_mismatch", tc.name, rec.Code, rec.Body.String())
		}
	}
	snapAfterBad := store.Snapshot()
	if snapAfterBad.EffectSlots[waitauthority.EffectSlotKey(runA, "slot-a")].State != waitauthority.EffectPlanned ||
		snapAfterBad.Submissions["sub-a"].State != waitauthority.SubmissionPending ||
		snapAfterBad.Deliveries["del-a"].State != waitauthority.DeliveryPending ||
		snapAfterBad.Targets[runA].Canceled || snapAfterBad.Targets[runA].CancelGen != 1 {
		t.Fatalf("mismatched expected_stamp mutated objects: slot=%s sub=%s del=%s canceled=%v gen=%d",
			snapAfterBad.EffectSlots[waitauthority.EffectSlotKey(runA, "slot-a")].State,
			snapAfterBad.Submissions["sub-a"].State,
			snapAfterBad.Deliveries["del-a"].State,
			snapAfterBad.Targets[runA].Canceled,
			snapAfterBad.Targets[runA].CancelGen)
	}

	// 2. Cross-kind idempotency_key reuse MUST return 409 key_conflict instead of canceling a second object!
	recSlotOK := v1JSONPost(s, "/v1/runs/"+runA+"/cancel", `{"v":1,"idempotency_key":"ck-1","target_kind":"effect_slot","slot_id":"slot-a","expected_stamp":"cancel_gen:1"}`, testV1PeerAddr)
	if recSlotOK.Code != http.StatusOK {
		t.Fatalf("cancel effect_slot with matching stamp = %d %s", recSlotOK.Code, recSlotOK.Body.String())
	}
	// Switching target_kind from effect_slot -> run with the SAME idempotency_key MUST fail 409 key_conflict.
	recSwitchRun := v1JSONPost(s, "/v1/runs/"+runA+"/cancel", `{"v":1,"idempotency_key":"ck-1","target_kind":"run","expected_stamp":"cancel_gen:1"}`, testV1PeerAddr)
	if recSwitchRun.Code != http.StatusConflict || decodeV1Error(t, recSwitchRun).Error.Code != qmpKeyConflict {
		t.Fatalf("cross-kind effect_slot->run cancel = %d %s, want 409 key_conflict", recSwitchRun.Code, recSwitchRun.Body.String())
	}
	if store.Snapshot().Targets[runA].Canceled {
		t.Fatalf("cross-kind key_conflict canceled runA")
	}

	// Cancel pending_submission with matching stamp, then reuse key for message_delivery -> 409 key_conflict.
	recSubOK := v1JSONPost(s, "/v1/runs/"+runA+"/cancel", `{"v":1,"idempotency_key":"ck-2","target_kind":"pending_submission","target_id":"sub-a","expected_stamp":"cancel_gen:1"}`, testV1PeerAddr)
	if recSubOK.Code != http.StatusOK {
		t.Fatalf("cancel pending_submission with matching stamp = %d %s", recSubOK.Code, recSubOK.Body.String())
	}
	recSwitchDel := v1JSONPost(s, "/v1/runs/"+runA+"/cancel", `{"v":1,"idempotency_key":"ck-2","target_kind":"message_delivery","target_id":"del-a","expected_stamp":"cancel_gen:1"}`, testV1PeerAddr)
	if recSwitchDel.Code != http.StatusConflict || decodeV1Error(t, recSwitchDel).Error.Code != qmpKeyConflict {
		t.Fatalf("cross-kind pending_submission->message_delivery = %d %s, want 409 key_conflict", recSwitchDel.Code, recSwitchDel.Body.String())
	}
	if store.Snapshot().Deliveries["del-a"].State != waitauthority.DeliveryPending {
		t.Fatalf("cross-kind key_conflict mutated del-a: %s", store.Snapshot().Deliveries["del-a"].State)
	}

	// 3. Cross-kind key_conflict MUST ALSO trigger against a key present ONLY in ApplyWait's snap.Idempotency
	//    (no prior HTTP T3 disk file under <state>/keys/t3/).
	if _, perr := eng.CancelObject(context.Background(), waitauthority.CancelObjectRequest{
		FenceTerm:      1,
		Ingress:        v1T3AuthorityIngress(v1T3PrincipalID(testV1PeerDevice)),
		TargetKind:     waitauthority.ObjectMessageDelivery,
		TargetID:       "del-b",
		BeadID:         "work-0142",
		IdempotencyKey: "ck-engine-only",
		Reason:         "direct engine cancel",
	}); perr != nil {
		t.Fatalf("direct Engine.CancelObject: %v", perr)
	}
	recEngineConflict := v1JSONPost(s, "/v1/runs/"+runB+"/cancel", `{"v":1,"idempotency_key":"ck-engine-only","target_kind":"run"}`, testV1PeerAddr)
	if recEngineConflict.Code != http.StatusConflict || decodeV1Error(t, recEngineConflict).Error.Code != qmpKeyConflict {
		t.Fatalf("cross-kind conflict vs engine-only snap.Idempotency = %d %s, want 409 key_conflict", recEngineConflict.Code, recEngineConflict.Body.String())
	}
	if store.Snapshot().Targets[runB].Canceled {
		t.Fatalf("engine-only cross-kind conflict canceled runB")
	}
}

func TestT3_RestartDurableIdempotencyClockRollbackAndNonBlockingSlowSink(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	cfg := TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{"MERGE", "DISPATCH"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{{
			Device:            testV1PeerDevice,
			AllowGoal:         true,
			AllowedVerbs:      []string{"MERGE", "DISPATCH"},
			AllowCancel:       true,
			CancelTargetKinds: []string{"run", "effect_slot", "pending_submission", "message_delivery"},
		}},
	}
	s1, eng, store, clk := newTestT3Harness(t, t0, testT3Lineage1, cfg)
	stateRoot := s1.v1ResolveStateDir()
	s1.v1StateDir = stateRoot
	mergeSink := waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clk)
	dispatchSink := waitconsumer.NewInMemoryConditionalSink(1, "", clk)
	s1.setV1T3Sink("MERGE", mergeSink)
	s1.setV1T3Sink("DISPATCH", dispatchSink)

	// Helper constructing a brand-new tapServer over the SAME stateRoot and ApplyWait Engine
	// (zero shared in-memory T3 maps — simulates process restart).
	newRestartedServer := func() *tapServer {
		srv := newTestV1Server(t, cfg.Devices, nil)
		srv.v1StateDir = stateRoot
		srv.setTapConfig(cfg)
		srv.now = func() time.Time { tNow, _ := clk.Now(); return tNow }
		srv.v1Authority = eng
		srv.v1FenceTerm = 1
		srv.setV1T3Sink("MERGE", mergeSink)
		srv.setV1T3Sink("DISPATCH", dispatchSink)
		return srv
	}

	// 1. Refused requests leave zero files under <state>/keys/t3/.
	if rec := v1JSONPost(s1, "/v1/runs", `{"v":1,"idempotency_key":"bad-refusal","kind":"verb","verb":"CLOSE","bead":"work-0142"}`, testV1PeerAddr); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("refused CLOSE = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(tapV1T3KeysDir(stateRoot)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("refused request created T3 keys dir: err=%v", err)
	}

	// 2. Admit receipt-backed MERGE on s1, then restart into fresh s2 over same stateRoot & Engine.
	recMQ := v1JSONPost(s1, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"mr-q","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#55","repo":"example/repo","pr":55,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-r1"}`, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recMQ.Code != http.StatusOK {
		t.Fatalf("queued MERGE = %d %s", recMQ.Code, recMQ.Body.String())
	}
	mAdm, err := DecodeWorkAdmissionEnvelopeJSON(recMQ.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	head := testT3HeadSHA1
	useUntil := t0.Add(30 * time.Minute)
	rcpt := issuePositiveReceiptForTarget(t, eng, "work-0142", mAdm.Admission.RunID, "dec-a1b2c3d4e5f6", "slot-r1", "merge", &head, t0.Add(60*time.Minute), useUntil)

	mergeExecBody := fmt.Sprintf(`{"v":1,"idempotency_key":"mr-exec-1","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#55","repo":"example/repo","pr":55,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-r1"}`,
		mAdm.Admission.RunID, rcpt.ReceiptID, testT3HeadSHA1, testT3PlanDigest)
	recExec := v1JSONPost(s1, "/v1/runs", mergeExecBody, testV1PeerAddr)
	if recExec.Code != http.StatusOK {
		t.Fatalf("receipt-backed MERGE on s1 = %d %s", recExec.Code, recExec.Body.String())
	}
	origExecAdm, err := DecodeWorkAdmissionEnvelopeJSON(recExec.Body.Bytes())
	if err != nil || origExecAdm.Admission.Deduped {
		t.Fatalf("orig exec admission = %+v err=%v", origExecAdm, err)
	}
	if mergeSink.SendCount() != 1 {
		t.Fatalf("mergeSink SendCount = %d, want 1", mergeSink.SendCount())
	}

	// Restart server AND advance clock past use_until -> exact replay MUST still return 200 G0b deduped:true with 0 extra sends!
	s2 := newRestartedServer()
	clk.Set(useUntil.Add(5 * time.Minute))
	recReplay := v1JSONPost(s2, "/v1/runs", mergeExecBody, testV1PeerAddr)
	if recReplay.Code != http.StatusOK {
		t.Fatalf("post-restart replay of receipt-backed MERGE = %d %s, want 200 deduped", recReplay.Code, recReplay.Body.String())
	}
	repAdm, err := DecodeWorkAdmissionEnvelopeJSON(recReplay.Body.Bytes())
	if err != nil || !repAdm.Admission.Deduped || repAdm.Admission.RunID != origExecAdm.Admission.RunID || !repAdm.Admission.AcceptedAt.Equal(origExecAdm.Admission.AcceptedAt) {
		t.Fatalf("post-restart replay adm = %+v (orig=%+v) err=%v", repAdm, origExecAdm, err)
	}
	if mergeSink.SendCount() != 1 {
		t.Fatalf("post-restart replay resent to sink: SendCount=%d, want 1", mergeSink.SendCount())
	}

	// Reusing that same key with a different payload (kind=goal) on restarted s2 MUST fail 409 key_conflict!
	targetsBefore := len(store.Snapshot().Targets)
	recReuseGoal := v1JSONPost(s2, "/v1/runs", `{"v":1,"idempotency_key":"mr-exec-1","kind":"goal","goal":"Reuse key across kinds","bead":"work-0142"}`, testV1PeerAddr)
	if recReuseGoal.Code != http.StatusConflict || decodeV1Error(t, recReuseGoal).Error.Code != qmpKeyConflict {
		t.Fatalf("post-restart reuse of receipt-backed key for goal = %d %s, want 409 key_conflict", recReuseGoal.Code, recReuseGoal.Body.String())
	}
	if len(store.Snapshot().Targets) != targetsBefore {
		t.Fatalf("conflicting goal reuse created target: before=%d after=%d", targetsBefore, len(store.Snapshot().Targets))
	}

	// 3. Cancel durability across restart: exact replay succeeds deduped:true; changed reason/expected_stamp/target_kind fail 409 key_conflict.
	recGoalC := v1JSONPost(s2, "/v1/runs", `{"v":1,"idempotency_key":"g-cancel-restart","kind":"goal","goal":"Cancelable run","bead":"work-0142"}`, testV1PeerAddr)
	if recGoalC.Code != http.StatusOK {
		t.Fatalf("goal submit for cancel test = %d %s", recGoalC.Code, recGoalC.Body.String())
	}
	gAdm, err := DecodeWorkAdmissionEnvelopeJSON(recGoalC.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	cancelBody := `{"v":1,"idempotency_key":"can-restart-1","target_kind":"run","expected_stamp":"cancel_gen:1","reason":"first reason"}`
	recCan1 := v1JSONPost(s2, "/v1/runs/"+gAdm.Admission.RunID+"/cancel", cancelBody, testV1PeerAddr)
	if recCan1.Code != http.StatusOK {
		t.Fatalf("initial cancel = %d %s", recCan1.Code, recCan1.Body.String())
	}
	origCanAdm, err := DecodeWorkAdmissionEnvelopeJSON(recCan1.Body.Bytes())
	if err != nil || origCanAdm.Admission.Deduped {
		t.Fatalf("orig cancel adm = %+v err=%v", origCanAdm, err)
	}

	s3 := newRestartedServer()
	recCanReplay := v1JSONPost(s3, "/v1/runs/"+gAdm.Admission.RunID+"/cancel", cancelBody, testV1PeerAddr)
	if recCanReplay.Code != http.StatusOK {
		t.Fatalf("post-restart cancel replay = %d %s, want 200", recCanReplay.Code, recCanReplay.Body.String())
	}
	repCanAdm, err := DecodeWorkAdmissionEnvelopeJSON(recCanReplay.Body.Bytes())
	if err != nil || !repCanAdm.Admission.Deduped || repCanAdm.Cancel.CancelID != origCanAdm.Cancel.CancelID || !repCanAdm.Admission.AcceptedAt.Equal(origCanAdm.Admission.AcceptedAt) {
		t.Fatalf("post-restart cancel replay = %+v (orig=%+v) err=%v", repCanAdm, origCanAdm, err)
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"changed reason", `{"v":1,"idempotency_key":"can-restart-1","target_kind":"run","expected_stamp":"cancel_gen:1","reason":"second reason"}`},
		{"changed expected_stamp", `{"v":1,"idempotency_key":"can-restart-1","target_kind":"run","expected_stamp":"cancel_gen:2","reason":"first reason"}`},
		{"switched target_kind", `{"v":1,"idempotency_key":"can-restart-1","target_kind":"effect_slot","slot_id":"slot-x","expected_stamp":"cancel_gen:1","reason":"first reason"}`},
	} {
		rec := v1JSONPost(s3, "/v1/runs/"+gAdm.Admission.RunID+"/cancel", tc.body, testV1PeerAddr)
		if rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Code != qmpKeyConflict {
			t.Fatalf("post-restart cancel conflict (%s) = %d %s, want 409 key_conflict", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 4. Corrupt T3 key record fails closed 503 unavailable (corrupt_record).
	keyHash := waitauthority.HashIdempotencyKey(testT3Lineage1, v1T3PrincipalID(testV1PeerDevice), WorkOpRunSubmit, "mr-exec-1")
	if err := os.WriteFile(tapV1T3KeyPath(stateRoot, keyHash), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	recCorrupt := v1JSONPost(s3, "/v1/runs", mergeExecBody, testV1PeerAddr)
	if recCorrupt.Code != http.StatusServiceUnavailable || decodeV1Error(t, recCorrupt).Error.Details["reason"] != WorkUncertaintyCorruptRecord {
		t.Fatalf("corrupt T3 key record = %d %s, want 503 corrupt_record", recCorrupt.Code, recCorrupt.Body.String())
	}

	// 5. Slow external sink on run A MUST NOT block urgent POST /v1/runs/{runB}/cancel!
	recDispA := v1JSONPost(s3, "/v1/runs", `{"v":1,"idempotency_key":"slow-a-q","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"role":"worker","workspace_mode":"worktree","slot_id":"slot-slow-a"}`, testV1PeerAddr)
	if recDispA.Code != http.StatusOK {
		t.Fatalf("slow-a queued = %d %s", recDispA.Code, recDispA.Body.String())
	}
	admA, _ := DecodeWorkAdmissionEnvelopeJSON(recDispA.Body.Bytes())
	nowCur, _ := clk.Now()
	rcptA := issuePositiveReceiptForTarget(t, eng, "work-9999", admA.Admission.RunID, "dec-f1e2d3c4b5a6", "slot-slow-a", "dispatch", nil, nowCur.Add(60*time.Minute), nowCur.Add(30*time.Minute))

	recGoalB := v1JSONPost(s3, "/v1/runs", `{"v":1,"idempotency_key":"urgent-b-q","kind":"goal","goal":"Urgent cancel target","bead":"work-9999"}`, testV1PeerAddr)
	if recGoalB.Code != http.StatusOK {
		t.Fatalf("urgent-b goal = %d %s", recGoalB.Code, recGoalB.Body.String())
	}
	admB, _ := DecodeWorkAdmissionEnvelopeJSON(recGoalB.Body.Bytes())

	sinkEntered := make(chan struct{})
	sinkRelease := make(chan struct{})
	dispatchSink.BeforeAdmit = func(req waitconsumer.SinkRequest) {
		close(sinkEntered)
		<-sinkRelease
	}
	slowDone := make(chan int, 1)
	go func() {
		body := fmt.Sprintf(`{"v":1,"idempotency_key":"slow-a-exec","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"role":"worker","workspace_mode":"worktree","slot_id":"slot-slow-a"}`,
			admA.Admission.RunID, rcptA.ReceiptID)
		rec := v1JSONPost(s3, "/v1/runs", body, testV1PeerAddr)
		slowDone <- rec.Code
	}()

	select {
	case <-sinkEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow sink to enter BeforeAdmit")
	}

	// While run A is blocked inside dispatchSink.Admit, cancel run B MUST complete immediately!
	cancelDone := make(chan int, 1)
	go func() {
		rec := v1JSONPost(s3, "/v1/runs/"+admB.Admission.RunID+"/cancel", `{"v":1,"idempotency_key":"urgent-cancel-b","target_kind":"run"}`, testV1PeerAddr)
		cancelDone <- rec.Code
	}()
	select {
	case code := <-cancelDone:
		if code != http.StatusOK {
			t.Fatalf("urgent cancel while slow sink blocked = %d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		close(sinkRelease)
		t.Fatal("urgent cancel on run B was blocked by slow sink on run A")
	}
	close(sinkRelease)
	if code := <-slowDone; code != http.StatusOK {
		t.Fatalf("slow sink DISPATCH completion = %d, want 200", code)
	}
	dispatchSink.BeforeAdmit = nil

	// 6. Authoritative GET /v1/runs/run-a-* enforces LastTimeHighWater clock-rollback barrier (503 unavailable).
	highWater := store.Snapshot().Meta.LastTimeHighWater
	if highWater.IsZero() {
		t.Fatal("expected non-zero LastTimeHighWater after commits")
	}
	clk.Set(highWater.Add(-1 * time.Second))
	recGetRollback := v1Request(s3, http.MethodGet, "/v1/runs/"+admB.Admission.RunID, testV1PeerAddr, nil)
	if recGetRollback.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET authoritative run on clock rollback = %d %s, want 503", recGetRollback.Code, recGetRollback.Body.String())
	}
	if env := decodeV1Error(t, recGetRollback); env.Error.Code != qmpUnavailable {
		t.Fatalf("GET clock rollback err = %+v, want unavailable", env.Error)
	}
}

func TestT3_FrozenManifestAndPreplannedSlotBindingWithPreviewDigest(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	altPlanDigest := "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	cfg := TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{"MERGE", "DISPATCH"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{{
			Device:       testV1PeerDevice,
			AllowGoal:    true,
			AllowedVerbs: []string{"MERGE", "DISPATCH"},
			AllowCancel:  true,
		}},
	}

	// Part A: Queued MERGE & DISPATCH persist frozen manifests under
	// <state>/keys/t3/targets/<run_id>.json (zero files on refusals) and
	// reject repo/pr/target/method/base_ref/checked_plan_digest/role/workspace
	// substitution BEFORE invoking headObserver or sink.Admit.
	s, eng, store, clk := newTestT3Harness(t, t0, testT3Lineage1, cfg)
	stateRoot := s.v1ResolveStateDir()
	s.v1StateDir = stateRoot
	mergeSink := waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clk)
	dispatchSink := waitconsumer.NewInMemoryConditionalSink(1, "", clk)
	// Refused queued MERGE (unconfigured sink) must leave zero files in keys/t3/.
	if rec := v1JSONPost(s, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"refused-q","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("refused queued MERGE = %d %s, want 503", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(tapV1T3KeysDir(stateRoot)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("refused queued MERGE created keys/t3 dir: err=%v", err)
	}

	s.setV1T3Sink("MERGE", mergeSink)
	s.setV1T3Sink("DISPATCH", dispatchSink)

	var (
		obsMu    sync.Mutex
		obsCalls int
	)
	s.setV1T3HeadObserver(func(ctx context.Context, bead, repo string, pr int, targetID string) (string, error) {
		obsMu.Lock()
		defer obsMu.Unlock()
		obsCalls++
		return testT3HeadSHA2, nil
	})

	recMQ := v1JSONPost(s, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"fm-mq","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recMQ.Code != http.StatusOK {
		t.Fatalf("queued MERGE = %d %s", recMQ.Code, recMQ.Body.String())
	}
	mAdm, _ := DecodeWorkAdmissionEnvelopeJSON(recMQ.Body.Bytes())
	head := testT3HeadSHA1
	rcptM := issuePositiveReceiptForTarget(t, eng, "work-0142", mAdm.Admission.RunID, "dec-1a2b3c4d5e6f", "slot-m", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))

	// Substituted attacker repo/pr/target, method, base_ref, or checked_plan_digest MUST fail 409 with 0 observer calls, HeadDrifted=false, 0 sink sends.
	for _, tc := range []struct {
		name       string
		body       string
		wantReason string
	}{
		{
			name:       "substituted attacker repo/pr/target URL",
			body:       fmt.Sprintf(`{"v":1,"idempotency_key":"fm-atk-1","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"https://github.com/attacker/other/pull/99","repo":"attacker/other","pr":99,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`, mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, testT3PlanDigest),
			wantReason: "target_manifest_mismatch",
		},
		{
			name:       "substituted merge method",
			body:       fmt.Sprintf(`{"v":1,"idempotency_key":"fm-atk-2","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"rebase","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`, mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, testT3PlanDigest),
			wantReason: "target_manifest_mismatch",
		},
		{
			name:       "substituted base_ref",
			body:       fmt.Sprintf(`{"v":1,"idempotency_key":"fm-atk-3","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"release","checked_plan_digest":%q,"slot_id":"slot-m"}`, mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, testT3PlanDigest),
			wantReason: "target_manifest_mismatch",
		},
		{
			name:       "substituted checked_plan_digest",
			body:       fmt.Sprintf(`{"v":1,"idempotency_key":"fm-atk-4","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`, mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, altPlanDigest),
			wantReason: "checked_plan_digest_mismatch",
		},
	} {
		rec := v1JSONPost(s, "/v1/runs", tc.body, testV1PeerAddr)
		if rec.Code != http.StatusConflict || decodeV1Error(t, rec).Error.Details["reason"] != tc.wantReason {
			t.Fatalf("%s = %d %s, want 409 %s", tc.name, rec.Code, rec.Body.String(), tc.wantReason)
		}
	}
	if obsCalls != 0 || store.Snapshot().Targets[mAdm.Admission.RunID].HeadDrifted || mergeSink.SendCount() != 0 {
		t.Fatalf("manifest mismatch invoked observer/sink or poisoned target: obs=%d headDrifted=%v sends=%d",
			obsCalls, store.Snapshot().Targets[mAdm.Admission.RunID].HeadDrifted, mergeSink.SendCount())
	}

	// Queued DISPATCH also freezes role & workspace_mode and rejects substitution.
	recDQ := v1JSONPost(s, "/v1/runs", `{"v":1,"idempotency_key":"fm-dq","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"role":"worker","workspace_mode":"worktree","slot_id":"slot-d"}`, testV1PeerAddr)
	if recDQ.Code != http.StatusOK {
		t.Fatalf("queued DISPATCH = %d %s", recDQ.Code, recDQ.Body.String())
	}
	dAdm, _ := DecodeWorkAdmissionEnvelopeJSON(recDQ.Body.Bytes())
	rcptD := issuePositiveReceiptForTarget(t, eng, "work-9999", dAdm.Admission.RunID, "dec-2b3c4d5e6f7a", "slot-d", "dispatch", nil, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	recBadDisp := v1JSONPost(s, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"fm-d-atk","kind":"verb","verb":"DISPATCH","bead":"work-9999","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"role":"reviewer","workspace_mode":"worktree","slot_id":"slot-d"}`, dAdm.Admission.RunID, rcptD.ReceiptID), testV1PeerAddr)
	if recBadDisp.Code != http.StatusConflict || decodeV1Error(t, recBadDisp).Error.Details["reason"] != "target_manifest_mismatch" {
		t.Fatalf("substituted DISPATCH role = %d %s, want 409 target_manifest_mismatch", recBadDisp.Code, recBadDisp.Body.String())
	}
	if dispatchSink.SendCount() != 0 {
		t.Fatalf("substituted DISPATCH sent to sink: %d", dispatchSink.SendCount())
	}

	// Corrupt frozen target manifest fails closed 503 corrupt_record with 0 observer/sink calls.
	if err := os.WriteFile(tapV1T3TargetPath(stateRoot, mAdm.Admission.RunID), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	recCorruptTgt := v1JSONPost(s, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"fm-corrupt","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-m"}`, mAdm.Admission.RunID, rcptM.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recCorruptTgt.Code != http.StatusServiceUnavailable || decodeV1Error(t, recCorruptTgt).Error.Details["reason"] != WorkUncertaintyCorruptRecord {
		t.Fatalf("corrupt target manifest = %d %s, want 503 corrupt_record", recCorruptTgt.Code, recCorruptTgt.Body.String())
	}
	if obsCalls != 0 || mergeSink.SendCount() != 0 {
		t.Fatalf("corrupt target manifest invoked observer/sink: obs=%d sends=%d", obsCalls, mergeSink.SendCount())
	}

	// Part B: Pre-planned EffectSlotRecord binding, unbound MERGE fail-closed,
	// EffectDisabled & Invalidated excluded from slotEligible, CheckedPreviewDigest
	// enforcement (target + decision terms), and RUN:/holds/open-decision gates
	// checked BEFORE headObserver.
	runPre := "run-a-aaaa1111bbbb2222cccc3333dddd4444"
	runUnbound := "run-a-bbbb1111cccc2222dddd3333eeee4444"
	runDis := "run-a-cccc1111dddd2222eeee3333ffff4444"
	runInv := "run-a-dddd1111eeee2222ffff3333aaaa4444"
	runPrevTgt := "run-a-eeee1111ffff2222aaaa3333bbbb4444"
	runPrevDec := "run-a-ffff1111aaaa2222bbbb3333cccc4444"
	runGate := "run-a-1111aaaa2222bbbb3333cccc4444dddd"

	s2, eng2, store2, clk2 := newTestT3Harness(t, t0, testT3Lineage1, cfg, func(snap *waitauthority.StateSnapshot) {
		addMergeTarget := func(id, bead, slot, prevDigest string) {
			snap.Targets[id] = &waitauthority.TargetRecord{
				TargetID:             id,
				RunID:                id,
				RunKind:              WorkRunKindVerb,
				Verb:                 JobVerbMerge,
				BeadID:               bead,
				BeadIncarnation:      1,
				Attempt:              1,
				CancelGen:            1,
				State:                waitauthority.RunStateQueued,
				Slot:                 slot,
				HeadSHA:              testT3HeadSHA1,
				CheckedPreviewDigest: prevDigest,
				CreatedAt:            t0,
				UpdatedAt:            t0,
			}
		}
		addMergeTarget(runPre, "work-0142", "", "")
		snap.EffectSlots[waitauthority.EffectSlotKey(runPre, "slot-pre")] = &waitauthority.EffectSlotRecord{
			SlotID: "slot-pre", TargetID: runPre, BeadID: "work-0142", BeadIncarnation: 1, Attempt: 1,
			Kind: "github.pr.merge", Target: "example/repo#42", HeadSHA: testT3HeadSHA1,
			State: waitauthority.EffectPlanned, Provenance: waitauthority.EffectProvAuthoritativeV2,
		}
		snap.EffectSlots[waitauthority.EffectSlotKey(runPre, "slot-kind")] = &waitauthority.EffectSlotRecord{
			SlotID: "slot-kind", TargetID: runPre, BeadID: "work-0142", BeadIncarnation: 1, Attempt: 1,
			Kind: "other.effect", Target: "example/repo#42", HeadSHA: testT3HeadSHA1,
			State: waitauthority.EffectPlanned, Provenance: waitauthority.EffectProvAuthoritativeV2,
		}
		addMergeTarget(runUnbound, "work-0142", "slot-unb", "")
		addMergeTarget(runDis, "work-0142", "slot-dis", "")
		snap.EffectSlots[waitauthority.EffectSlotKey(runDis, "slot-dis")] = &waitauthority.EffectSlotRecord{
			SlotID: "slot-dis", TargetID: runDis, BeadID: "work-0142", BeadIncarnation: 1, Attempt: 1,
			Kind: "github.pr.merge", Target: "example/repo#42", HeadSHA: testT3HeadSHA1,
			State: waitauthority.EffectDisabled, Provenance: waitauthority.EffectProvAuthoritativeV2,
		}
		addMergeTarget(runInv, "work-0142", "slot-inv", "")
		snap.EffectSlots[waitauthority.EffectSlotKey(runInv, "slot-inv")] = &waitauthority.EffectSlotRecord{
			SlotID: "slot-inv", TargetID: runInv, BeadID: "work-0142", BeadIncarnation: 1, Attempt: 1,
			Kind: "github.pr.merge", Target: "example/repo#42", HeadSHA: testT3HeadSHA1,
			State: waitauthority.EffectPlanned, Invalidated: true, Provenance: waitauthority.EffectProvAuthoritativeV2,
		}
		addMergeTarget(runPrevTgt, "work-0142", "slot-pt", testT3PlanDigest)
		snap.EffectSlots[waitauthority.EffectSlotKey(runPrevTgt, "slot-pt")] = &waitauthority.EffectSlotRecord{
			SlotID: "slot-pt", TargetID: runPrevTgt, BeadID: "work-0142", BeadIncarnation: 1, Attempt: 1,
			Kind: "github.pr.merge", Target: "example/repo#42", HeadSHA: testT3HeadSHA1,
			State: waitauthority.EffectPlanned, Provenance: waitauthority.EffectProvAuthoritativeV2,
		}
		addMergeTarget(runPrevDec, "work-0142", "slot-pd", "")
		snap.EffectSlots[waitauthority.EffectSlotKey(runPrevDec, "slot-pd")] = &waitauthority.EffectSlotRecord{
			SlotID: "slot-pd", TargetID: runPrevDec, BeadID: "work-0142", BeadIncarnation: 1, Attempt: 1,
			Kind: "github.pr.merge", Target: "example/repo#42", HeadSHA: testT3HeadSHA1,
			State: waitauthority.EffectPlanned, Provenance: waitauthority.EffectProvAuthoritativeV2,
		}
		addMergeTarget(runGate, "work-9999", "slot-gate", "")
		snap.EffectSlots[waitauthority.EffectSlotKey(runGate, "slot-gate")] = &waitauthority.EffectSlotRecord{
			SlotID: "slot-gate", TargetID: runGate, BeadID: "work-9999", BeadIncarnation: 1, Attempt: 1,
			Kind: "github.pr.merge", Target: "example/repo#42", HeadSHA: testT3HeadSHA1,
			State: waitauthority.EffectPlanned, Provenance: waitauthority.EffectProvAuthoritativeV2,
		}
	})
	mergeSink2 := waitconsumer.NewInMemoryConditionalSink(1, testT3HeadSHA1, clk2)
	s2.setV1T3Sink("MERGE", mergeSink2)

	var (
		obs2Mu    sync.Mutex
		obs2Head  = testT3HeadSHA2
		obs2Calls int
	)
	s2.setV1T3HeadObserver(func(ctx context.Context, bead, repo string, pr int, targetID string) (string, error) {
		obs2Mu.Lock()
		defer obs2Mu.Unlock()
		obs2Calls++
		return obs2Head, nil
	})

	rcptPre := issuePositiveReceiptForTarget(t, eng2, "work-0142", runPre, "dec-3c4d5e6f7a8b", "slot-pre", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	rcptKind := issuePositiveReceiptForTarget(t, eng2, "work-0142", runPre, "dec-4d5e6f7a8b9c", "slot-kind", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	rcptUnb := issuePositiveReceiptForTarget(t, eng2, "work-0142", runUnbound, "dec-5e6f7a8b9c0d", "slot-unb", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	rcptDis := issuePositiveReceiptForTarget(t, eng2, "work-0142", runDis, "dec-6f7a8b9c0d1e", "slot-dis", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	rcptInv := issuePositiveReceiptForTarget(t, eng2, "work-0142", runInv, "dec-7a8b9c0d1e2f", "slot-inv", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	rcptPT := issuePositiveReceiptForTarget(t, eng2, "work-0142", runPrevTgt, "dec-8b9c0d1e2f3a", "slot-pt", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	wantPrev := testT3PlanDigest
	rcptPD := issuePositiveReceiptForTargetWithPreview(t, eng2, "work-0142", runPrevDec, "dec-9c0d1e2f3a4b", "slot-pd", "merge", &head, &wantPrev, t0.Add(60*time.Minute), t0.Add(30*time.Minute))
	rcptGate := issuePositiveReceiptForTarget(t, eng2, "work-9999", runGate, "dec-0d1e2f3a4b5c", "slot-gate", "merge", &head, t0.Add(60*time.Minute), t0.Add(30*time.Minute))

	// 1. Pre-planned slot target mismatch -> 409 slot_target_mismatch (0 observer calls, HeadDrifted=false).
	recSlotTgt := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"pre-tgt","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"attacker/other#99","repo":"attacker/other","pr":99,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-pre"}`, runPre, rcptPre.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recSlotTgt.Code != http.StatusConflict || decodeV1Error(t, recSlotTgt).Error.Details["reason"] != "slot_target_mismatch" {
		t.Fatalf("pre-planned slot target mismatch = %d %s, want 409 slot_target_mismatch", recSlotTgt.Code, recSlotTgt.Body.String())
	}
	// 2. Pre-planned slot effect kind mismatch -> 409 slot_kind_mismatch.
	recSlotKind := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"pre-kind","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-kind"}`, runPre, rcptKind.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recSlotKind.Code != http.StatusConflict || decodeV1Error(t, recSlotKind).Error.Details["reason"] != "slot_kind_mismatch" {
		t.Fatalf("pre-planned slot kind mismatch = %d %s, want 409 slot_kind_mismatch", recSlotKind.Code, recSlotKind.Body.String())
	}
	// 3. Unbound MERGE target (no frozen manifest and no pre-planned slot target) -> 409 unbound_target_manifest.
	recUnb := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"pre-unb","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-unb"}`, runUnbound, rcptUnb.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recUnb.Code != http.StatusConflict || decodeV1Error(t, recUnb).Error.Details["reason"] != "unbound_target_manifest" {
		t.Fatalf("unbound MERGE target = %d %s, want 409 unbound_target_manifest", recUnb.Code, recUnb.Body.String())
	}
	// 4. EffectDisabled and Invalidated slots excluded from slotEligible -> NEVER invoke headObserver or poison HeadDrifted.
	recDis := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"pre-dis","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-dis"}`, runDis, rcptDis.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recDis.Code != http.StatusServiceUnavailable {
		t.Fatalf("EffectDisabled slot = %d %s, want 503", recDis.Code, recDis.Body.String())
	}
	recInv := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"pre-inv","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-inv"}`, runInv, rcptInv.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recInv.Code != http.StatusConflict {
		t.Fatalf("Invalidated slot = %d %s, want 409", recInv.Code, recInv.Body.String())
	}
	// 5. CheckedPreviewDigest mismatch on TargetRecord AND on DecisionTermsV1.TargetBinding -> 409 checked_plan_digest_mismatch.
	recBadPT := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"prev-tgt-bad","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-pt"}`, runPrevTgt, rcptPT.ReceiptID, testT3HeadSHA1, altPlanDigest), testV1PeerAddr)
	if recBadPT.Code != http.StatusConflict || decodeV1Error(t, recBadPT).Error.Details["reason"] != "checked_plan_digest_mismatch" {
		t.Fatalf("target CheckedPreviewDigest mismatch = %d %s, want 409 checked_plan_digest_mismatch", recBadPT.Code, recBadPT.Body.String())
	}
	recBadPD := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"prev-dec-bad","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-pd"}`, runPrevDec, rcptPD.ReceiptID, testT3HeadSHA1, altPlanDigest), testV1PeerAddr)
	if recBadPD.Code != http.StatusConflict || decodeV1Error(t, recBadPD).Error.Details["reason"] != "checked_plan_digest_mismatch" {
		t.Fatalf("decision CheckedPreviewDigest mismatch = %d %s, want 409 checked_plan_digest_mismatch", recBadPD.Code, recBadPD.Body.String())
	}

	// 6. Pending RUN: obligation on work-9999 blocks BEFORE headObserver (0 observer calls, HeadDrifted=false).
	if _, perr := eng2.RegisterObligation(context.Background(), waitauthority.RegisterObligationRequest{
		FenceTerm:     1,
		Ingress:       waitauthority.IngressContext{Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true},
		ObligationID:  "obl-998877665544",
		BeadID:        "work-9999",
		TargetRef:     runGate,
		CommandDigest: waitauthority.SHA256Digest([]byte("go test ./...")),
	}); perr != nil {
		t.Fatal(perr)
	}
	recObl := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"gate-obl","kind":"verb","verb":"MERGE","bead":"work-9999","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-gate"}`, runGate, rcptGate.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recObl.Code != http.StatusConflict || decodeV1Error(t, recObl).Error.Code != qmpPendingObligation {
		t.Fatalf("pending RUN: gate = %d %s, want 409 pending_obligation", recObl.Code, recObl.Body.String())
	}

	if obs2Calls != 0 || mergeSink2.SendCount() != 0 {
		t.Fatalf("blocked prechecks invoked observer/sink: obs=%d sends=%d", obs2Calls, mergeSink2.SendCount())
	}
	for _, rid := range []string{runPre, runUnbound, runDis, runInv, runPrevTgt, runPrevDec, runGate} {
		if store2.Snapshot().Targets[rid].HeadDrifted {
			t.Fatalf("blocked precheck poisoned HeadDrifted on %s", rid)
		}
	}

	// Matching CheckedPreviewDigest + clean headObserver -> succeeds and sends once.
	obs2Mu.Lock()
	obs2Head = testT3HeadSHA1
	obs2Mu.Unlock()
	recGoodPD := v1JSONPost(s2, "/v1/runs", fmt.Sprintf(`{"v":1,"idempotency_key":"prev-dec-ok","kind":"verb","verb":"MERGE","bead":"work-0142","bead_incarnation":1,"target_run_id":%q,"receipt_id":%q,"target":"example/repo#42","repo":"example/repo","pr":42,"head_sha":%q,"method":"squash","base_ref":"main","checked_plan_digest":%q,"slot_id":"slot-pd"}`, runPrevDec, rcptPD.ReceiptID, testT3HeadSHA1, testT3PlanDigest), testV1PeerAddr)
	if recGoodPD.Code != http.StatusOK {
		t.Fatalf("matching CheckedPreviewDigest MERGE = %d %s, want 200", recGoodPD.Code, recGoodPD.Body.String())
	}
	if obs2Calls != 1 || mergeSink2.SendCount() != 1 {
		t.Fatalf("matching MERGE observer/sink counts: obs=%d sends=%d, want 1/1", obs2Calls, mergeSink2.SendCount())
	}
}

func TestT3_ConcurrentCancelSerializationAuthOrderingLiveConfigAndCloseRollback(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	cfg := TapConfig{
		Enabled:                  true,
		Devices:                  []string{testV1PeerDevice, testV1Peer2Device, testT3Peer3Device},
		ExclusiveNonAgentDevices: []string{testV1PeerDevice, testV1Peer2Device},
		V1RemoteRunsEnabled:      true,
		V1RemoteRunAllowedVerbs:  []string{"MERGE", "DISPATCH"},
		V1RemoteRunPolicies: []TapRemoteRunPolicy{
			{
				Device:            testV1PeerDevice,
				AllowGoal:         true,
				AllowedVerbs:      []string{"MERGE", "DISPATCH"},
				AllowCancel:       true,
				CancelTargetKinds: []string{"run", "effect_slot", "pending_submission", "message_delivery"},
			},
			{
				Device:      testV1Peer2Device,
				AllowGoal:   true,
				AllowCancel: false,
			},
		},
	}

	// 1. Auth-before-syntax ordering: unauthorized/shared/no-cancel devices with
	//    invalid query parameters MUST get 403 not_authorized (not 400).
	s, _, store, clk := newTestT3Harness(t, t0, testT3Lineage1, cfg)
	recSharedQuery := v1JSONPost(s, "/v1/runs?bogus=1", `{"v":1,"idempotency_key":"q1","kind":"goal","goal":"x"}`, testT3Peer3Addr)
	if recSharedQuery.Code != http.StatusForbidden {
		t.Fatalf("shared device with invalid query on POST /v1/runs = %d %s, want 403", recSharedQuery.Code, recSharedQuery.Body.String())
	}
	recNoCanQuery := v1JSONPost(s, "/v1/runs/run-a-11111111111111111111111111111111/cancel?bogus=1", `{"v":1,"idempotency_key":"q2"}`, testV1Peer2Addr)
	if recNoCanQuery.Code != http.StatusForbidden {
		t.Fatalf("no-cancel device with invalid query on cancel = %d %s, want 403", recNoCanQuery.Code, recNoCanQuery.Body.String())
	}

	// 2. handleV1RunSubmitVerbClose enforces LastTimeHighWater clock rollback (503 unavailable).
	if recGoal := v1JSONPost(s, "/v1/runs", `{"v":1,"idempotency_key":"g-hw","kind":"goal","goal":"Advance high water","bead":"work-0142"}`, testV1PeerAddr); recGoal.Code != http.StatusOK {
		t.Fatalf("goal submit = %d %s", recGoal.Code, recGoal.Body.String())
	}
	hw := store.Snapshot().Meta.LastTimeHighWater
	clk.Set(hw.Add(-1 * time.Second))
	recCloseRollback := v1JSONPost(s, "/v1/runs", `{"v":1,"idempotency_key":"close-rb","kind":"verb","verb":"CLOSE","bead":"work-0142"}`, testV1PeerAddr)
	if recCloseRollback.Code != http.StatusServiceUnavailable || decodeV1Error(t, recCloseRollback).Error.Code != qmpUnavailable {
		t.Fatalf("CLOSE under clock rollback = %d %s, want 503 unavailable", recCloseRollback.Code, recCloseRollback.Body.String())
	}
	clk.Set(hw.Add(1 * time.Second))

	// 3. liveTapConfigLoader fails closed on invalid live config.toml edits (e.g. duplicate device policies).
	badCfgPath := filepath.Join(t.TempDir(), "config.toml")
	badTOML := `
[tap]
enabled = true
devices = ["peer-phone"]
exclusive_non_agent_devices = ["peer-phone"]
v1_remote_runs_enabled = true

[[tap.v1_remote_run_policies]]
device = "peer-phone"
allow_goal = true

[[tap.v1_remote_run_policies]]
device = "peer-phone"
allow_goal = false
`
	if err := os.WriteFile(badCfgPath, []byte(badTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := liveTapConfigLoader(badCfgPath)(); err == nil {
		t.Fatalf("liveTapConfigLoader accepted duplicate v1_remote_run_policies, want error")
	}

	// 4. Per-runID serialization of concurrent H3 cancels: racing target_kind=run
	//    against a sibling message_delivery cancel with expected_stamp="cancel_gen:1"
	//    MUST preserve strict linearizability (if run wins first, delivery fails 409).
	for iter := range 8 {
		runID := fmt.Sprintf("run-a-%032x", iter+1)
		delID := fmt.Sprintf("del-race-%d", iter)
		sRace, _, storeRace, _ := newTestT3Harness(t, t0, testT3Lineage1, cfg, func(snap *waitauthority.StateSnapshot) {
			snap.Targets[runID] = &waitauthority.TargetRecord{
				TargetID: runID, RunID: runID, RunKind: WorkRunKindGoal,
				BeadID: "work-0142", BeadIncarnation: 1, Attempt: 1, CancelGen: 1,
				State: waitauthority.RunStateQueued, CreatedAt: t0, UpdatedAt: t0,
			}
			snap.Deliveries[delID] = &waitauthority.DeliveryRecord{
				DeliveryID: delID, BeadID: "work-0142", TargetID: runID,
				RecipientID: "worker:work-0142", State: waitauthority.DeliveryPending,
			}
		})
		start := make(chan struct{})
		type res struct {
			kind string
			rec  *httptest.ResponseRecorder
		}
		ch := make(chan res, 2)
		go func(srv *tapServer, rid string) {
			<-start
			rec := v1JSONPost(srv, "/v1/runs/"+rid+"/cancel", `{"v":1,"idempotency_key":"race-run","target_kind":"run","expected_stamp":"cancel_gen:1"}`, testV1PeerAddr)
			ch <- res{kind: "run", rec: rec}
		}(sRace, runID)
		go func(srv *tapServer, rid, did string) {
			<-start
			rec := v1JSONPost(srv, "/v1/runs/"+rid+"/cancel", fmt.Sprintf(`{"v":1,"idempotency_key":"race-del","target_kind":"message_delivery","target_id":%q,"expected_stamp":"cancel_gen:1"}`, did), testV1PeerAddr)
			ch <- res{kind: "del", rec: rec}
		}(sRace, runID, delID)
		close(start)
		r1, r2 := <-ch, <-ch
		var runRes, delRes res
		if r1.kind == "run" {
			runRes, delRes = r1, r2
		} else {
			runRes, delRes = r2, r1
		}
		if runRes.rec.Code != http.StatusOK {
			t.Fatalf("iter %d: run cancel = %d %s, want 200", iter, runRes.rec.Code, runRes.rec.Body.String())
		}
		snapAfter := storeRace.Snapshot()
		if snapAfter.Targets[runID].CancelGen != 2 {
			t.Fatalf("iter %d: CancelGen = %d, want 2", iter, snapAfter.Targets[runID].CancelGen)
		}
		switch delRes.rec.Code {
		case http.StatusOK:
			if snapAfter.Deliveries[delID].State != waitauthority.DeliverySuppressed {
				t.Fatalf("iter %d: delivery returned 200 but state=%s", iter, snapAfter.Deliveries[delID].State)
			}
		case http.StatusConflict:
			reason, _ := decodeV1Error(t, delRes.rec).Error.Details["reason"].(string)
			if reason != "expected_stamp_mismatch" || snapAfter.Deliveries[delID].State != waitauthority.DeliveryPending {
				t.Fatalf("iter %d: delivery conflict reason=%q state=%s, want expected_stamp_mismatch/pending",
					iter, reason, snapAfter.Deliveries[delID].State)
			}
		default:
			t.Fatalf("iter %d: unexpected delivery cancel status = %d %s", iter, delRes.rec.Code, delRes.rec.Body.String())
		}
	}
}
