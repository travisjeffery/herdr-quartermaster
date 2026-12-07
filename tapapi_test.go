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
	recPost := v1Request(s, http.MethodPost, "/tap/"+tok, testV1PeerAddr, nil)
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
