package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestDeeprelDeskHTTPBridge runs an isolated loopback HTTP server mounting the
// real tapServer /inbox/desk/* routes against QUARTERMASTER_STATE_DIR's live
// desk-daemon.sock when QM_DEEPREL_HTTP_BRIDGE=1 is set. During normal `go test`
// runs it returns immediately without touching the network or filesystem.
func TestDeeprelDeskHTTPBridge(t *testing.T) {
	if os.Getenv("QM_DEEPREL_HTTP_BRIDGE") != "1" {
		return
	}

	if stateDir := os.Getenv("QM_DEEPREL_STATE_DIR"); stateDir != "" {
		t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	}
	if configDir := os.Getenv("QM_DEEPREL_CONFIG_DIR"); configDir != "" {
		t.Setenv("QUARTERMASTER_CONFIG_DIR", configDir)
	}
	infoPath := os.Getenv("QM_DEEPREL_BRIDGE_INFO")
	if infoPath == "" {
		t.Fatal("QM_DEEPREL_BRIDGE_INFO is required")
	}
	watchDir := os.Getenv("QM_DEEPREL_WATCH_DIR")

	cfg := defaultConfig()
	cfg.Tap.Enabled = true
	cfg.Tap.Devices = []string{"deeprel-device"}

	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:          func() ([]Task, error) { return nil, nil },
		agents:          func() ([]Agent, error) { return nil, nil },
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("newTapServerWithConfig: %v", err)
	}

	const bridgeOrigin = "http://qm-desk-bridge.example-tailnet.ts.net"
	s.base = bridgeOrigin
	s.boundIP = net.ParseIP("100.64.0.1")
	s.deskDial = DialDeskDaemon
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{
			Device:   "deeprel-device",
			User:     "operator@example.com",
			NodeID:   "n-deeprel-1",
			NodeName: "deeprel-device.example-tailnet.ts.net",
			NodeKey:  "nodekey:deeprel-1",
		}, nil
	}
	s.selfIdentity = func() (tapSelfIdentity, error) {
		return tapSelfIdentity{
			Device:   "qm-host",
			HostName: "qm-host",
			NodeID:   "n-host-1",
			NodeName: "qm-host.example-tailnet.ts.net",
			NodeKey:  "nodekey:host-1",
			IPs:      []net.IP{net.ParseIP("100.64.0.1")},
		}, nil
	}

	inner := s.handler()
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clone := r.Clone(r.Context())
		clone.RemoteAddr = "100.64.0.99:44321"
		clone.Host = "qm-desk-bridge.example-tailnet.ts.net"
		inner.ServeHTTP(w, clone)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer ln.Close()

	srv := &http.Server{
		Handler:           wrapped,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	info := map[string]any{
		"url":    "http://" + ln.Addr().String(),
		"origin": bridgeOrigin,
		"pid":    os.Getpid(),
	}
	raw, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("marshal bridge info: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(infoPath), 0o700); err != nil {
		t.Fatalf("mkdir bridge info dir: %v", err)
	}
	tmp := infoPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		t.Fatalf("write bridge info: %v", err)
	}
	if err := os.Rename(tmp, infoPath); err != nil {
		t.Fatalf("rename bridge info: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Safety net: self-terminate if the sandbox directory disappears or TTL expires.
	maxTTL := time.NewTimer(90 * time.Second)
	defer maxTTL.Stop()
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = srv.Shutdown(shutdownCtx)
			cancel()
			return
		case <-maxTTL.C:
			_ = srv.Close()
			return
		case err := <-errCh:
			if err != nil {
				t.Fatalf("bridge serve error: %v", err)
			}
			return
		case <-tick.C:
			if watchDir != "" {
				if _, err := os.Stat(watchDir); err != nil {
					_ = srv.Close()
					return
				}
			}
		}
	}
}
