package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// Synthetic live-revocation coverage for the legacy tap and inbox routes:
// the current [tap] policy and signing secret decide every request, and a
// request is authenticated before any opaque token is inspected. All state
// here is invented — a fake pane, a fake whois, two invented secret
// generations and counters wrapped around the nonce store. Secret bytes are
// never printed.

func liveRevokeServer(t *testing.T) (*tapServer, *fakePane, string, *int, *int) {
	t.Helper()
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	whoisCalls := 0
	s.whois = func(string) (tapIdentity, error) {
		whoisCalls++
		return tapIdentity{Device: "iphone181", User: "tj@"}, nil
	}
	spent := tapGuardCountSpends(s)
	tok, _, err := mintTapToken(s.secret, "task-tap", p.Hash, "1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return s, f, tok, spent, &whoisCalls
}

// Removing the device, disabling [tap], emptying the device list or making
// the policy unreadable revokes legacy routes at once — the same live gate
// /v1 uses — with nothing spent and no restart. Restoring the policy lets
// the very same unspent link answer.
func TestTapLivePolicyRevokesLegacyRoutes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		policy    func() (TapConfig, error)
		wantWhois bool // false: the gate stops before whois
	}{
		{"device removed", func() (TapConfig, error) {
			return TapConfig{Enabled: true, Devices: []string{"other-device"}}, nil
		}, true},
		{"taps disabled", func() (TapConfig, error) {
			return TapConfig{Enabled: false, Devices: []string{"iphone181"}}, nil
		}, false},
		{"devices emptied", func() (TapConfig, error) {
			return TapConfig{Enabled: true, Devices: nil}, nil
		}, false},
		{"policy unavailable", func() (TapConfig, error) {
			return TapConfig{}, errors.New("synthetic policy read failure")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, tok, spent, whoisCalls := liveRevokeServer(t)
			s.tapPolicy = tc.policy

			if code, body := tapRequest(s, http.MethodGet, tok, tapPhoneAddr); code != http.StatusForbidden {
				t.Fatalf("GET /tap = %d %q, want 403", code, body)
			}
			if code, body := tapRequest(s, http.MethodPost, tok, tapPhoneAddr); code != http.StatusForbidden {
				t.Fatalf("POST /tap = %d %q, want 403", code, body)
			}
			if rec := inboxRequest(s, http.MethodGet, "/inbox.json", "", tapPhoneAddr); rec.Code != http.StatusForbidden {
				t.Fatalf("GET /inbox.json = %d %q, want 403", rec.Code, rec.Body.String())
			}
			if rec := inboxRequest(s, http.MethodGet, "/events", "", tapPhoneAddr); rec.Code != http.StatusForbidden {
				t.Fatalf("GET /events = %d %q, want 403", rec.Code, rec.Body.String())
			}
			if *spent != 0 || len(f.sent) != 0 || len(f.notes) != 0 {
				t.Fatalf("revoked requests acted: spent=%d sent=%q notes=%q", *spent, f.sent, f.notes)
			}
			if (*whoisCalls > 0) != tc.wantWhois {
				t.Fatalf("whois calls = %d, want any = %v", *whoisCalls, tc.wantWhois)
			}

			s.tapPolicy = nil // current policy again; the link was never spent
			if code, body := tapRequest(s, http.MethodPost, tok, tapPhoneAddr); code != http.StatusOK {
				t.Fatalf("POST /tap after restore = %d %q, want 200", code, body)
			}
			if *spent != 1 || len(f.sent) != 1 {
				t.Fatalf("restored tap: spent=%d sent=%q", *spent, f.sent)
			}
		})
	}
}

// Two invented secret generations: rotating or deleting the on-disk secret
// revokes the loaded generation on the next request, and a server running
// the new generation accepts only its own links.
func TestTapLiveSecretGenerationsRevokeLegacyRoutes(t *testing.T) {
	gen1 := []byte("synthetic-fixture-generation-one")
	gen2 := []byte("synthetic-fixture-generation-two")

	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	spent := tapGuardCountSpends(s)

	writeSecret := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(s.secretPath, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSecret(gen1)
	s.secret = gen1
	tok1, _, err := mintTapToken(gen1, "task-tap", p.Hash, "1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if code, body := tapRequest(s, http.MethodGet, tok1, tapPhoneAddr); code != http.StatusOK {
		t.Fatalf("generation-one GET = %d %q, want 200", code, body)
	}

	// Rotated on disk only: the loaded generation is revoked.
	writeSecret(gen2)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		code, body := tapRequest(s, method, tok1, tapPhoneAddr)
		if code != http.StatusForbidden || !strings.Contains(body, "unavailable or revoked") {
			t.Fatalf("%s after rotation = %d %q, want 403 revoked", method, code, body)
		}
	}
	// Deleted, then truncated: unavailable and inconsistent both fail closed.
	if err := os.Remove(s.secretPath); err != nil {
		t.Fatal(err)
	}
	if code, _ := tapRequest(s, http.MethodGet, tok1, tapPhoneAddr); code != http.StatusForbidden {
		t.Fatalf("GET after secret deletion = %d, want 403", code)
	}
	writeSecret([]byte("short"))
	if code, _ := tapRequest(s, http.MethodGet, tok1, tapPhoneAddr); code != http.StatusForbidden {
		t.Fatalf("GET with truncated secret = %d, want 403", code)
	}
	if *spent != 0 || len(f.sent) != 0 || len(f.notes) != 0 {
		t.Fatalf("revoked secret acted: spent=%d sent=%q notes=%q", *spent, f.sent, f.notes)
	}

	// Generation one current again: the unspent link reviews fine.
	writeSecret(gen1)
	if code, body := tapRequest(s, http.MethodGet, tok1, tapPhoneAddr); code != http.StatusOK {
		t.Fatalf("GET after restoring generation one = %d %q, want 200", code, body)
	}

	// A restart onto generation two: generation-one links no longer
	// verify (a post-auth 400), generation-two links answer.
	writeSecret(gen2)
	s.secret = gen2
	if code, body := tapRequest(s, http.MethodPost, tok1, tapPhoneAddr); code != http.StatusBadRequest {
		t.Fatalf("generation-one POST under generation two = %d %q, want 400", code, body)
	}
	if *spent != 0 {
		t.Fatalf("stale-generation link spent a nonce: %d", *spent)
	}
	tok2, _, err := mintTapToken(gen2, "task-tap", p.Hash, "1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if code, body := tapRequest(s, http.MethodPost, tok2, tapPhoneAddr); code != http.StatusOK {
		t.Fatalf("generation-two POST = %d %q, want 200", code, body)
	}
	if *spent != 1 || len(f.sent) != 1 {
		t.Fatalf("generation-two tap: spent=%d sent=%q", *spent, f.sent)
	}
}

// Authentication precedes token parsing: off-tailnet, unlisted-device and
// self-host peers get the same non-disclosing 403 for valid, expired,
// forged and garbage tokens. Nothing token- or decision-derived reaches
// the response, the journal or the log, and nothing is spent. The same
// tokens still produce their distinct post-auth outcomes from the phone.
func TestTapAuthenticatesBeforeTokenParsing(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	spent := tapGuardCountSpends(s)

	device := "iphone181"
	whoisCalls := 0
	s.whois = func(string) (tapIdentity, error) {
		whoisCalls++
		return tapIdentity{Device: device, User: "tj@"}, nil
	}
	var logs []string
	s.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

	valid, _, err := mintTapToken(s.secret, "task-tap", p.Hash, "1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	expired, _, err := mintTapToken(s.secret, "task-tap", p.Hash, "1", time.Now().Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	forged, _, err := mintTapToken([]byte("synthetic-fixture-generation-zzz"), "task-tap", p.Hash, "1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{
		"valid":   valid,
		"expired": expired,
		"forged":  forged,
		"garbage": "not-a-tap-token",
	}
	hidden := []string{"task-tap", p.Hash, "expired", "signature does not check out", "not a tap link"}

	peers := []struct {
		name, addr, device string
		wantNoWhois        bool
	}{
		{"off-tailnet", "192.168.4.8:49152", "iphone181", true},
		{"loopback", "127.0.0.1:49152", "iphone181", true},
		{"unlisted device", tapPhoneAddr, "desktop", false},
		{"self-host", "100.64.0.10:49152", "iphone181", true}, // synthetic self IP from tap_test.go init
	}
	for _, peer := range peers {
		device = peer.device
		before := whoisCalls
		for tokName, tok := range tokens {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				code, body := tapRequest(s, method, tok, peer.addr)
				if code != http.StatusForbidden {
					t.Fatalf("%s %s %s token = %d %q, want 403", peer.name, method, tokName, code, body)
				}
				for _, h := range hidden {
					if strings.Contains(body, h) {
						t.Fatalf("%s %s %s token: refusal disclosed %q in %q", peer.name, method, tokName, h, body)
					}
				}
			}
		}
		if peer.wantNoWhois && whoisCalls != before {
			t.Fatalf("%s: whois ran %d times, want 0", peer.name, whoisCalls-before)
		}
	}
	if *spent != 0 || len(f.sent) != 0 || len(f.notes) != 0 {
		t.Fatalf("unauthenticated requests acted: spent=%d sent=%q notes=%q", *spent, f.sent, f.notes)
	}
	for _, line := range logs {
		for _, h := range hidden {
			if strings.Contains(line, h) {
				t.Fatalf("log disclosed %q: %q", h, line)
			}
		}
	}
	recs, err := readJournal(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	for _, r := range recs {
		if r.Kind != journalTap || !strings.HasPrefix(r.Text, "TAP REFUSED:") {
			continue
		}
		refused++
		if r.Bead != "" {
			t.Fatalf("pre-auth refusal journalled a bead: %+v", r)
		}
		for _, h := range hidden {
			if strings.Contains(r.Text, h) {
				t.Fatalf("journal disclosed %q: %+v", h, r)
			}
		}
	}
	if refused == 0 {
		t.Fatal("no refusals were journalled")
	}

	// Trusted access still distinguishes tokens after authentication.
	device = "iphone181"
	if code, _ := tapRequest(s, http.MethodGet, expired, tapPhoneAddr); code != http.StatusGone {
		t.Fatalf("phone expired token = %d, want 410", code)
	}
	if code, _ := tapRequest(s, http.MethodGet, forged, tapPhoneAddr); code != http.StatusBadRequest {
		t.Fatalf("phone forged token = %d, want 400", code)
	}
	if code, body := tapRequest(s, http.MethodPost, valid, tapPhoneAddr); code != http.StatusOK {
		t.Fatalf("phone valid token = %d %q, want 200", code, body)
	}
	if *spent != 1 || len(f.sent) != 1 {
		t.Fatalf("phone tap: spent=%d sent=%q", *spent, f.sent)
	}
}

// A revocation landing after the request authenticated but before it acts
// still spends nothing: the state-changing path re-reads live policy at
// the side-effect boundary.
func TestTapRechecksLivePolicyBeforeSpending(t *testing.T) {
	s, f, tok, spent, _ := liveRevokeServer(t)
	calls := 0
	s.tapPolicy = func() (TapConfig, error) {
		calls++
		if calls == 1 { // the entry authentication read
			return TapConfig{Enabled: true, Devices: []string{"iphone181"}}, nil
		}
		return TapConfig{Enabled: true, Devices: []string{"other-device"}}, nil
	}
	code, body := tapRequest(s, http.MethodPost, tok, tapPhoneAddr)
	if code != http.StatusForbidden {
		t.Fatalf("POST revoked mid-request = %d %q, want 403", code, body)
	}
	if calls < 2 {
		t.Fatalf("live policy read %d times, want a re-read before spending", calls)
	}
	if *spent != 0 || len(f.sent) != 0 || len(f.notes) != 0 {
		t.Fatalf("mid-request revocation acted: spent=%d sent=%q notes=%q", *spent, f.sent, f.notes)
	}
}

// Plan approvals take the same live revocation: a device removed (or the
// secret rotated) between the confirm page and its POST approves nothing
// and spends nothing; restored, the same token approves.
func TestTapInboxPlanLiveRevocation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", tmp)
	now := time.Now().UTC().Truncate(time.Second)
	cfg := defaultConfig()
	cfg.Autonomy.Level = 4
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	b := Bead{ID: "task-apply", Status: StatusNeedsMe, Title: "Apply a change"}
	digest := writeCheckedPlanFixture(t, cfg, b, Plan{Bead: b.ID, Steps: []Step{{Op: opOpaque, Text: "echo change"}}}, []planEvent{
		{At: now.Add(-time.Minute), Kind: planNeedsMe, Class: 8, Why: "waiting"},
	}, now)
	s := newTestInboxServer(t, cfg, promptEnv{show: func(string) (Bead, error) { return b, nil }}, &tapInboxEnv{
		active: func() ([]Bead, error) { return []Bead{b}, nil },
	}, "iphone181")
	s.now = func() time.Time { return now }
	spent := tapGuardCountSpends(s)
	approved := func() bool {
		events, _ := readPlanEvents(digest)
		_, ok := liveApproval(events, now)
		return ok
	}

	get := inboxRequest(s, http.MethodGet, "/inbox/plan/"+digest, "", tapPhoneAddr)
	if get.Code != http.StatusOK {
		t.Fatalf("GET confirm = %d %q", get.Code, get.Body.String())
	}
	form := url.Values{"token": {extractHiddenToken(t, get.Body.String())}}.Encode()

	s.tapPolicy = func() (TapConfig, error) {
		return TapConfig{Enabled: true, Devices: []string{"other-device"}}, nil
	}
	if rec := inboxRequest(s, http.MethodPost, "/inbox/plan/"+digest, form, tapPhoneAddr); rec.Code != http.StatusForbidden {
		t.Fatalf("POST with device removed = %d %q, want 403", rec.Code, rec.Body.String())
	}
	s.tapPolicy = nil

	// Rotating the on-disk secret revokes the minted token's generation.
	orig, err := os.ReadFile(s.secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.secretPath, []byte("synthetic-fixture-generation-two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := inboxRequest(s, http.MethodPost, "/inbox/plan/"+digest, form, tapPhoneAddr); rec.Code != http.StatusForbidden {
		t.Fatalf("POST after secret rotation = %d %q, want 403", rec.Code, rec.Body.String())
	}
	if err := os.WriteFile(s.secretPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	if approved() || *spent != 0 {
		t.Fatalf("revoked plan POSTs acted: approved=%v spent=%d", approved(), *spent)
	}

	if rec := inboxRequest(s, http.MethodPost, "/inbox/plan/"+digest, form, tapPhoneAddr); rec.Code != http.StatusOK {
		t.Fatalf("POST after restore = %d %q, want 200", rec.Code, rec.Body.String())
	}
	if !approved() || *spent != 1 {
		t.Fatalf("restored plan POST: approved=%v spent=%d", approved(), *spent)
	}
}

// Proposal review likewise: a device removed between confirm and POST
// applies nothing and spends nothing; restored, the same token applies.
func TestTapInboxDistillLiveRevocation(t *testing.T) {
	_, cfgDir := setupDistillTestDirs(t)
	now := time.Date(2026, 11, 30, 19, 0, 0, 0, time.UTC)
	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	prop := DistillProposal{
		ID:            distillProposalID(distillKindMemory, "lesson:example"),
		Kind:          distillKindMemory,
		Status:        distillStatusPending,
		Class:         3,
		Signal:        "lesson",
		NormalizedKey: "lesson:example",
		Summary:       "Remember an example lesson",
		Occurrences:   1,
		FirstSeen:     now.Add(-time.Hour),
		LastSeen:      now.Add(-time.Hour),
		Action:        DistillAction{MemoryKey: "lesson-example", MemoryValue: "an example lesson"},
	}
	if err := saveDistillStore(DistillStore{Version: 1, Proposals: []DistillProposal{prop}}); err != nil {
		t.Fatal(err)
	}
	var remembered []string
	dEnv := distillEnv{
		cfg:        cfg,
		now:        func() time.Time { return now },
		configPath: func() string { return cfgDir + "/config.toml" },
		remember:   func(key, value string) error { remembered = append(remembered, key); return nil },
		journal:    appendJournal,
	}
	s := newTestInboxServer(t, cfg, promptEnv{cfg: cfg}, &tapInboxEnv{
		active:     func() ([]Bead, error) { return nil, nil },
		agents:     func() ([]Agent, error) { return nil, nil },
		loadState:  func() TickerState { return TickerState{} },
		loadSnooze: func() SnoozeState { return SnoozeState{} },
		distill:    &dEnv,
	}, "iphone181")
	s.now = func() time.Time { return now }
	spent := tapGuardCountSpends(s)
	path := "/inbox/distill/" + prop.ID + "/approve"
	pending := func() bool {
		store, _, err := loadDistillStore()
		return err == nil && len(store.Proposals) == 1 && store.Proposals[0].Status == distillStatusPending
	}

	get := inboxRequest(s, http.MethodGet, path, "", tapPhoneAddr)
	if get.Code != http.StatusOK {
		t.Fatalf("GET confirm = %d %q", get.Code, get.Body.String())
	}
	form := url.Values{"token": {extractHiddenToken(t, get.Body.String())}}.Encode()

	s.tapPolicy = func() (TapConfig, error) {
		return TapConfig{Enabled: true, Devices: []string{"other-device"}}, nil
	}
	if rec := inboxRequest(s, http.MethodPost, path, form, tapPhoneAddr); rec.Code != http.StatusForbidden {
		t.Fatalf("POST with device removed = %d %q, want 403", rec.Code, rec.Body.String())
	}
	if !pending() || len(remembered) != 0 || *spent != 0 {
		t.Fatalf("revoked proposal POST acted: pending=%v remembered=%q spent=%d", pending(), remembered, *spent)
	}

	s.tapPolicy = nil
	if rec := inboxRequest(s, http.MethodPost, path, form, tapPhoneAddr); rec.Code != http.StatusOK {
		t.Fatalf("POST after restore = %d %q, want 200", rec.Code, rec.Body.String())
	}
	if pending() || len(remembered) != 1 || *spent != 1 {
		t.Fatalf("restored proposal POST: pending=%v remembered=%q spent=%d", pending(), remembered, *spent)
	}
}
