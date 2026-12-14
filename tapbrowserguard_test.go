package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// Synthetic tests of the browser request guards (tapbrowserguard.go): fake
// panes, a fake whois, temp state dirs and invented origins only. They check
// the headers a response carries, not a live browser or frame.

const (
	tapGuardName = "http://" + tapTestDNSName + ":8642" // the base links carry
	tapGuardIP   = "http://" + tapTestIP + ":8642"      // the bound tailnet address
)

// tapGuardHeaders builds request headers from name/value pairs, repeating a
// name when it is given twice.
func tapGuardHeaders(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Add(kv[i], kv[i+1])
	}
	return h
}

// tapGuardCountSpends wraps s's nonce store so a test can see whether a
// request spent anything.
func tapGuardCountSpends(s *tapServer) *int {
	spent := 0
	consume := s.consume
	s.consume = func(nonce string, exp, now time.Time) (bool, error) {
		spent++
		return consume(nonce, exp, now)
	}
	return &spent
}

// tapGuardServer is a prompt tap server bound the way startTapServer binds
// one when MagicDNS is on: the name as its base, the tailnet address as its
// listener.
func tapGuardServer(t *testing.T) (*tapServer, *fakePane, string, *int) {
	t.Helper()
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	s.base, s.boundIP = tapGuardName, net.ParseIP(tapTestIP)
	return s, f, tapTokenFor(t, s, p, "1"), tapGuardCountSpends(s)
}

// tapGuardDo sends method to target (an absolute URL, which sets Host) from
// remoteAddr with exactly the given headers.
func tapGuardDo(s *tapServer, method, target string, form url.Values, h http.Header, remoteAddr string) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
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

// tapGuardDeniesFraming fails t unless rec denies every framing ancestor.
func tapGuardDeniesFraming(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Values("Content-Security-Policy"); !slices.Equal(got, []string{"frame-ancestors 'none'"}) {
		t.Errorf("%s: Content-Security-Policy = %q", what, got)
	}
	if got := rec.Header().Values("X-Frame-Options"); !slices.Equal(got, []string{"DENY"}) {
		t.Errorf("%s: X-Frame-Options = %q", what, got)
	}
}

func tapGuardRefusals(t *testing.T) []journalRecord {
	t.Helper()
	recs, err := readJournal(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var out []journalRecord
	for _, r := range recs {
		if r.Kind == journalTap && strings.HasPrefix(r.Text, "TAP REFUSED: ") {
			out = append(out, r)
		}
	}
	return out
}

// A POST from a page this endpoint served answers, on either of its own
// origins and whether or not the browser adds fetch metadata (it does not,
// over plain HTTP to a tailnet address or name).
func TestTapBrowserGuardSameOriginPostAnswers(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    http.Header
	}{
		{"origin on the name, no fetch metadata", tapGuardHeaders("Origin", tapGuardName)},
		{"origin on the address, no fetch metadata", tapGuardHeaders("Origin", tapGuardIP)},
		{"form submit with full metadata", tapGuardHeaders(
			"Origin", tapGuardName,
			"Sec-Fetch-Site", "same-origin",
			"Sec-Fetch-Mode", "navigate",
			"Sec-Fetch-Dest", "document",
			"Referer", tapGuardName+"/tap/a-link",
		)},
		{"script fetch", tapGuardHeaders("Origin", tapGuardIP, "Sec-Fetch-Site", "same-origin", "Sec-Fetch-Dest", "empty")},
		{"referer on the other own origin", tapGuardHeaders("Origin", tapGuardName, "Referer", tapGuardIP+"/inbox")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, tok, spent := tapGuardServer(t)
			rec := tapGuardDo(s, http.MethodPost, tapGuardName+"/tap/"+tok, nil, tc.h, tapPhoneAddr)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Answered") {
				t.Fatalf("POST = %d %q", rec.Code, rec.Body.String())
			}
			if len(f.sent) != 1 || !slices.Equal(f.sent[0], []string{"1"}) || *spent != 1 {
				t.Fatalf("sent %q, spent %d", f.sent, *spent)
			}
		})
	}
}

// A POST that is not provably from this endpoint's own page is refused before
// anything is spent or answered, and journalled; the same link then still
// answers from the real page.
func TestTapBrowserGuardRefusesWithoutSpending(t *testing.T) {
	for _, tc := range []struct {
		name string
		host string // the request's Host when not this endpoint's name
		h    http.Header
		want string
	}{
		// Missing-header policy: no Origin, no answer, whatever else is sent.
		{"no headers", "", tapGuardHeaders(), "no Origin header"},
		{"fetch metadata without Origin", "", tapGuardHeaders("Sec-Fetch-Site", "same-origin", "Sec-Fetch-Dest", "document"), "no Origin header"},
		{"referer without Origin", "", tapGuardHeaders("Referer", tapGuardName+"/tap/a-link"), "no Origin header"},
		// Cross-origin.
		{"opaque origin", "", tapGuardHeaders("Origin", "null"), "Origin is not this tap endpoint"},
		{"empty origin", "", tapGuardHeaders("Origin", ""), "Origin is not this tap endpoint"},
		{"foreign site", "", tapGuardHeaders("Origin", "http://other.example"), "Origin is not this tap endpoint"},
		{"foreign name on the tap port with a matching Host", "other.example:8642", tapGuardHeaders("Origin", "http://other.example:8642", "Sec-Fetch-Site", "same-origin"), "Origin is not this tap endpoint"},
		{"own name on another port", "", tapGuardHeaders("Origin", "http://"+tapTestDNSName+":8643"), "Origin is not this tap endpoint"},
		{"own name over https", "", tapGuardHeaders("Origin", "https://"+tapTestDNSName+":8642"), "Origin is not this tap endpoint"},
		{"short name links never carry", "", tapGuardHeaders("Origin", "http://host:8642"), "Origin is not this tap endpoint"},
		{"loopback", "", tapGuardHeaders("Origin", "http://127.0.0.1:8642"), "Origin is not this tap endpoint"},
		{"origin with a path", "", tapGuardHeaders("Origin", tapGuardName+"/inbox"), "Origin is not this tap endpoint"},
		// Contradictory metadata.
		{"two origins", "", tapGuardHeaders("Origin", tapGuardName, "Origin", tapGuardName), "more than one Origin"},
		{"cross-site fetch metadata", "", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "cross-site"), "Sec-Fetch-Site is not same-origin"},
		{"same-site fetch metadata", "", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "same-site"), "Sec-Fetch-Site is not same-origin"},
		{"user-initiated fetch metadata", "", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "none"), "Sec-Fetch-Site is not same-origin"},
		{"two fetch sites", "", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "same-origin", "Sec-Fetch-Site", "cross-site"), "Sec-Fetch-Site is not same-origin"},
		{"foreign referer", "", tapGuardHeaders("Origin", tapGuardName, "Referer", "http://other.example/page"), "Referer is not this tap endpoint"},
		{"unreadable referer", "", tapGuardHeaders("Origin", tapGuardName, "Referer", "not a url"), "Referer is not this tap endpoint"},
		{"two referers", "", tapGuardHeaders("Origin", tapGuardName, "Referer", tapGuardName+"/", "Referer", tapGuardName+"/"), "more than one Referer"},
		// Framed.
		{"framed form submit", "", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "same-origin", "Sec-Fetch-Dest", "iframe"), "framed request"},
		{"framed by a frameset", "", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Dest", "frame"), "framed request"},
		{"embedded", "", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Dest", "embed"), "framed request"},
		{"fenced frame", "", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Dest", "fencedframe"), "framed request"},
		{"not a page or fetch", "", tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Dest", "script"), "not a page or a fetch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, tok, spent := tapGuardServer(t)
			target := tapGuardName + "/tap/" + tok
			if tc.host != "" {
				target = "http://" + tc.host + "/tap/" + tok
			}
			rec := tapGuardDo(s, http.MethodPost, target, nil, tc.h, tapPhoneAddr)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Not answered") || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("POST = %d %q, want 403 %q", rec.Code, rec.Body.String(), tc.want)
			}
			if len(f.sent) != 0 || len(f.notes) != 0 || *spent != 0 {
				t.Fatalf("a refused POST acted: sent %q, notes %q, spent %d", f.sent, f.notes, *spent)
			}
			refused := tapGuardRefusals(t)
			if len(refused) != 1 || refused[0].Bead != "backend-ab12" || !strings.Contains(refused[0].Text, tc.want) {
				t.Fatalf("journalled refusals = %+v", refused)
			}
			// The nonce stayed unspent: the real page's POST still answers.
			rec = tapGuardDo(s, http.MethodPost, tapGuardName+"/tap/"+tok, nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
			if rec.Code != http.StatusOK || len(f.sent) != 1 || *spent != 1 {
				t.Fatalf("same-origin POST after the refusal = %d %q, sent %q, spent %d", rec.Code, rec.Body.String(), f.sent, *spent)
			}
		})
	}
}

// A free-text question answer is a POST like any other: a cross-site one
// records nothing and leaves the link for the real page.
func TestTapBrowserGuardQuestionAnswer(t *testing.T) {
	q, _ := parseNeedsMeQuestion(questionNotes)
	f := newFakeQuestion("idle")
	s := testQuestionTapServer(t, f, "iphone181")
	s.base, s.boundIP = tapGuardName, net.ParseIP(tapTestIP)
	spent := tapGuardCountSpends(s)
	tok := questionTokenFor(t, s, q, tapChoiceFreeText)
	form := url.Values{"text": {"hold until the window opens"}}

	rec := tapGuardDo(s, http.MethodPost, tapGuardName+"/tap/"+tok, form, tapGuardHeaders("Origin", "http://other.example"), tapPhoneAddr)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Origin is not this tap endpoint") {
		t.Fatalf("cross-site POST = %d %q", rec.Code, rec.Body.String())
	}
	if len(f.notes) != 0 || len(f.told) != 0 || f.bead.Status != StatusNeedsMe || *spent != 0 {
		t.Fatalf("a refused answer acted: notes %q, told %q, status %s, spent %d", f.notes, f.told, f.bead.Status, *spent)
	}
	rec = tapGuardDo(s, http.MethodPost, tapGuardName+"/tap/"+tok, form, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr)
	if rec.Code != http.StatusOK || len(f.notes) != 1 || !strings.Contains(f.notes[0], "hold until the window opens") || *spent != 1 {
		t.Fatalf("same-origin POST = %d %q, notes %q, spent %d", rec.Code, rec.Body.String(), f.notes, *spent)
	}
}

// Plan approval, an inbox POST, takes the same guard before its token is
// read or spent.
func TestTapBrowserGuardPlanApproval(t *testing.T) {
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
	own := s.base

	// Reviewing is a GET and may arrive cross-site (a link opened from
	// chat); it renders and spends nothing.
	get := tapGuardDo(s, http.MethodGet, own+"/inbox/plan/"+digest, nil, tapGuardHeaders("Sec-Fetch-Site", "cross-site"), tapPhoneAddr)
	if get.Code != http.StatusOK {
		t.Fatalf("GET = %d %q", get.Code, get.Body.String())
	}
	tapGuardDeniesFraming(t, "plan confirm page", get)
	form := url.Values{"token": {extractHiddenToken(t, get.Body.String())}}
	approved := func() bool {
		events, _ := readPlanEvents(digest)
		_, ok := liveApproval(events, now)
		return ok
	}
	for _, prefix := range []string{"/desk", "/inbox"} {
		for name, h := range map[string]http.Header{
			"cross-site": tapGuardHeaders("Origin", "http://other.example"),
			"no origin":  tapGuardHeaders(),
			"framed":     tapGuardHeaders("Origin", own, "Sec-Fetch-Dest", "iframe"),
		} {
			rec := tapGuardDo(s, http.MethodPost, own+prefix+"/plan/"+digest, form, h, tapPhoneAddr)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "nothing was spent") {
				t.Fatalf("%s POST %s/plan = %d %q", name, prefix, rec.Code, rec.Body.String())
			}
			if approved() || *spent != 0 {
				t.Fatalf("%s POST %s/plan approved=%v spent=%d", name, prefix, approved(), *spent)
			}
		}
	}
	rec := tapGuardDo(s, http.MethodPost, own+"/desk/plan/"+digest, form, tapGuardHeaders("Origin", own), tapPhoneAddr)
	if rec.Code != http.StatusOK || !approved() || *spent != 1 {
		t.Fatalf("same-origin POST = %d %q, approved=%v spent=%d", rec.Code, rec.Body.String(), approved(), *spent)
	}
	tapGuardDeniesFraming(t, "plan approved page", rec)
}

// Proposal review, the other inbox POST, takes the same guard before its
// token is read or spent.
func TestTapBrowserGuardProposalReview(t *testing.T) {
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
	own := s.base
	path := own + "/inbox/distill/" + prop.ID + "/approve"

	get := tapGuardDo(s, http.MethodGet, path, nil, nil, tapPhoneAddr)
	if get.Code != http.StatusOK {
		t.Fatalf("GET = %d %q", get.Code, get.Body.String())
	}
	tapGuardDeniesFraming(t, "proposal confirm page", get)
	form := url.Values{"token": {extractHiddenToken(t, get.Body.String())}}
	pending := func() bool {
		store, _, err := loadDistillStore()
		return err == nil && len(store.Proposals) == 1 && store.Proposals[0].Status == distillStatusPending
	}
	for _, prefix := range []string{"/desk", "/inbox"} {
		target := own + prefix + "/distill/" + prop.ID + "/approve"
		for _, tc := range []struct {
			name, want string
			h          http.Header
		}{
			{"cross-site", "Sec-Fetch-Site is not same-origin", tapGuardHeaders("Origin", own, "Sec-Fetch-Site", "cross-site")},
			{"foreign origin", "Origin is not this tap endpoint", tapGuardHeaders("Origin", "http://other.example")},
			{"no origin", "no Origin header", tapGuardHeaders()},
			{"framed", "framed request", tapGuardHeaders("Origin", own, "Sec-Fetch-Dest", "iframe")},
		} {
			rec := tapGuardDo(s, http.MethodPost, target, form, tc.h, tapPhoneAddr)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("%s POST %s = %d %q", tc.name, target, rec.Code, rec.Body.String())
			}
			if !pending() || len(remembered) != 0 || *spent != 0 {
				t.Fatalf("%s POST %s acted: pending=%v remembered=%q spent=%d", tc.name, target, pending(), remembered, *spent)
			}
		}
	}
	rec := tapGuardDo(s, http.MethodPost, own+"/desk/distill/"+prop.ID+"/approve", form, tapGuardHeaders("Origin", own, "Sec-Fetch-Site", "same-origin"), tapPhoneAddr)
	if rec.Code != http.StatusOK || pending() || !slices.Equal(remembered, []string{"lesson-example"}) || *spent != 1 {
		t.Fatalf("same-origin POST = %d %q, pending=%v remembered=%q spent=%d", rec.Code, rec.Body.String(), pending(), remembered, *spent)
	}
	tapGuardDeniesFraming(t, "proposal result page", rec)
}

// The guard comes after the unchanged tailnet identity checks: an
// off-tailnet, self-host or unlisted request is refused for that, with
// same-origin headers or not, and a GET still reviews without spending.
func TestTapBrowserGuardKeepsIdentityChecksAndGETs(t *testing.T) {
	sameOrigin := tapGuardHeaders("Origin", tapGuardName, "Sec-Fetch-Site", "same-origin")
	t.Run("off tailnet and loopback", func(t *testing.T) {
		s, f, tok, spent := tapGuardServer(t)
		asked := false
		s.whois = func(string) (tapIdentity, error) { asked = true; return tapIdentity{Device: "iphone181"}, nil }
		for _, addr := range []string{"127.0.0.1:49152", "[::1]:49152", "192.168.4.8:49152"} {
			rec := tapGuardDo(s, http.MethodPost, tapGuardName+"/tap/"+tok, nil, sameOrigin, addr)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "did not come over the tailnet") {
				t.Fatalf("POST from %s = %d %q", addr, rec.Code, rec.Body.String())
			}
		}
		if asked || len(f.sent) != 0 || *spent != 0 {
			t.Fatalf("asked whois=%v sent %q spent %d", asked, f.sent, *spent)
		}
	})
	t.Run("self host", func(t *testing.T) {
		s, f, tok, spent := tapGuardServer(t)
		for _, addr := range []string{tapTestIP + ":49152", "100.64.0.10:49152"} {
			rec := tapGuardDo(s, http.MethodPost, tapGuardName+"/tap/"+tok, nil, sameOrigin, addr)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "host machine itself") {
				t.Fatalf("POST from %s = %d %q", addr, rec.Code, rec.Body.String())
			}
		}
		if len(f.sent) != 0 || *spent != 0 {
			t.Fatalf("sent %q spent %d", f.sent, *spent)
		}
	})
	t.Run("unlisted device, cross-site", func(t *testing.T) {
		s, f, tok, spent := tapGuardServer(t)
		s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: "laptop"}, nil }
		rec := tapGuardDo(s, http.MethodPost, tapGuardName+"/tap/"+tok, nil, tapGuardHeaders("Origin", "http://other.example"), tapPhoneAddr)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "device laptop is not allowed") {
			t.Fatalf("POST = %d %q", rec.Code, rec.Body.String())
		}
		if len(f.sent) != 0 || *spent != 0 {
			t.Fatalf("sent %q spent %d", f.sent, *spent)
		}
	})
	t.Run("GET from a chat link or another site", func(t *testing.T) {
		s, f, tok, spent := tapGuardServer(t)
		for _, h := range []http.Header{
			nil,
			tapGuardHeaders("Sec-Fetch-Site", "cross-site", "Sec-Fetch-Dest", "document", "Referer", "http://other.example/"),
			tapGuardHeaders("Sec-Fetch-Site", "none"),
		} {
			rec := tapGuardDo(s, http.MethodGet, tapGuardName+"/tap/"+tok, nil, h, tapPhoneAddr)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Answer 1. Yes") {
				t.Fatalf("GET %v = %d %q", h, rec.Code, rec.Body.String())
			}
		}
		if len(f.sent) != 0 || len(f.notes) != 0 || *spent != 0 {
			t.Fatalf("a GET acted: sent %q notes %q spent %d", f.sent, f.notes, *spent)
		}
	})
}

// A server that never bound a listener has no origin of its own, so it
// cannot verify any browser POST and refuses them all.
func TestTapBrowserGuardUnboundServerRefuses(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	spent := tapGuardCountSpends(s)
	if got := s.tapBrowserOrigins(); len(got) != 0 {
		t.Fatalf("unbound origins = %q", got)
	}
	tok := tapTokenFor(t, s, p, "1")
	for _, origin := range []string{tapGuardName, "http://" + tapTestBoundIP + ":8642", "http://example.com"} {
		rec := tapGuardDo(s, http.MethodPost, origin+"/tap/"+tok, nil, tapGuardHeaders("Origin", origin), tapPhoneAddr)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "no origin of its own") {
			t.Fatalf("POST with Origin %s = %d %q", origin, rec.Code, rec.Body.String())
		}
	}
	if len(f.sent) != 0 || *spent != 0 {
		t.Fatalf("sent %q spent %d", f.sent, *spent)
	}
}

// Every legacy route's responses deny framing, whatever the status, so a
// confirm page or the inbox cannot be embedded; /v1/* is left as it was.
func TestTapBrowserGuardDeniesFraming(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash}}
	cfg := defaultConfig()
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"iphone181"}}
	s := newTestInboxServer(t, cfg, f.env(), &tapInboxEnv{
		active:     func() ([]Bead, error) { return nil, nil },
		agents:     func() ([]Agent, error) { return nil, nil },
		loadState:  func() TickerState { return TickerState{} },
		loadSnooze: func() SnoozeState { return SnoozeState{} },
	}, "iphone181")
	tok := tapTokenFor(t, s, p, "1")
	q, _ := parseNeedsMeQuestion(questionNotes)
	fq := newFakeQuestion("idle")
	sq := testQuestionTapServer(t, fq, "iphone181")
	qtok := questionTokenFor(t, sq, q, tapChoiceFreeText)

	for _, tc := range []struct {
		name, method, path, addr string
		srv                      *tapServer
		status                   int
		page                     string
	}{
		{"prompt confirm page", http.MethodGet, "/tap/" + tok, tapPhoneAddr, s, http.StatusOK, "Answer 1. Yes"},
		{"question confirm page", http.MethodGet, "/tap/" + qtok, tapPhoneAddr, sq, http.StatusOK, "<textarea"},
		{"desk", http.MethodGet, "/desk", tapPhoneAddr, s, http.StatusOK, "<html"},
		{"desk json", http.MethodGet, "/desk.json", tapPhoneAddr, s, http.StatusOK, "{"},
		{"inbox redirect", http.MethodGet, "/inbox", tapPhoneAddr, s, http.StatusFound, ""},
		{"inbox json", http.MethodGet, "/inbox.json", tapPhoneAddr, s, http.StatusOK, "{"},
		{"root redirect", http.MethodGet, "/", tapPhoneAddr, s, http.StatusFound, ""},
		{"unknown page", http.MethodGet, "/nowhere", tapPhoneAddr, s, http.StatusNotFound, "Nothing here"},
		{"missing plan", http.MethodGet, "/inbox/plan/0000", tapPhoneAddr, s, http.StatusNotFound, "Not answered"},
		{"bad link", http.MethodGet, "/tap/garbage", tapPhoneAddr, s, http.StatusBadRequest, "Not answered"},
		{"off-tailnet refusal", http.MethodGet, "/inbox", "192.168.4.8:49152", s, http.StatusForbidden, "Not answered"},
		{"refused POST", http.MethodPost, "/tap/" + tok, tapPhoneAddr, s, http.StatusForbidden, "Not answered"},
		{"wrong method", http.MethodPut, "/tap/" + tok, tapPhoneAddr, s, http.StatusMethodNotAllowed, "Not answered"},
		{"tap-links", http.MethodGet, "/tap-links/", tapPhoneAddr, s, http.StatusNotFound, "bead id is required"},
		{"events", http.MethodPost, "/events", tapPhoneAddr, s, http.StatusMethodNotAllowed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := tapGuardDo(tc.srv, tc.method, tc.path, nil, nil, tc.addr)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.page) {
				t.Fatalf("%s %s = %d %q, want %d with %q", tc.method, tc.path, rec.Code, rec.Body.String(), tc.status, tc.page)
			}
			tapGuardDeniesFraming(t, tc.method+" "+tc.path, rec)
		})
	}
	if len(f.sent) != 0 || len(fq.notes) != 0 {
		t.Fatalf("framing checks acted: sent %q notes %q", f.sent, fq.notes)
	}

	// /v1/* is the non-browser qmp/1 protocol: not wrapped, unchanged.
	rec := tapGuardDo(s, http.MethodGet, "/v1/runs", nil, nil, "192.168.4.8:49152")
	if rec.Code != http.StatusForbidden || rec.Header().Get("Content-Security-Policy") != "" || rec.Header().Get("X-Frame-Options") != "" {
		t.Fatalf("/v1/runs = %d with headers %v", rec.Code, rec.Header())
	}
}

func TestTapBrowserOrigins(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s, err := newTapServer(TapConfig{Enabled: true, Devices: []string{"iphone181"}}, promptEnv{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, base, ip string
		port           int
		want           []string
	}{
		{"unbound", "", "", 0, nil},
		{"name base on the address", tapGuardName, tapTestIP, 0, []string{tapGuardName, tapGuardIP}},
		{"address base, MagicDNS off", tapGuardIP, tapTestIP, 0, []string{tapGuardIP}},
		{"custom port from the base", "http://" + tapTestDNSName + ":9000", tapTestIP, 8642, []string{"http://" + tapTestDNSName + ":9000", "http://" + tapTestIP + ":9000"}},
		{"address only, configured port", "", tapTestIP, 9001, []string{"http://" + tapTestIP + ":9001"}},
		{"base without a port", "http://" + tapTestDNSName, tapTestIP, 8642, []string{"http://" + tapTestDNSName + ":80", "http://" + tapTestIP + ":80"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.base, s.boundIP = tc.base, nil
			if tc.ip != "" {
				s.boundIP = net.ParseIP(tc.ip)
			}
			s.setTapConfig(TapConfig{Enabled: true, Devices: []string{"iphone181"}, Port: tc.port})
			if got := s.tapBrowserOrigins(); !slices.Equal(got, tc.want) {
				t.Fatalf("origins = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCanonicalTapOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"http://Host.Example-Tailnet.TS.net:8642": "http://host.example-tailnet.ts.net:8642",
		"HTTP://100.64.1.2:8642":                  "http://100.64.1.2:8642",
		"http://100.64.1.2:8642/":                 "http://100.64.1.2:8642",
		"http://host.example":                     "http://host.example:80",
		"https://host.example":                    "https://host.example:443",
		"http://[fd7a:115c:a1e0::1]:8642":         "http://[fd7a:115c:a1e0::1]:8642",
	} {
		if got, ok := canonicalTapOrigin(raw); !ok || got != want {
			t.Errorf("canonicalTapOrigin(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
	for _, raw := range []string{
		"", "null", "host.example:8642", "//host.example:8642", "ftp://host.example",
		"http://", "http://:8642", "http://host.example:", "http://host.example:0",
		"http://host.example:65536", "http://host.example:08642", "http://host.example:x",
		"http://user@host.example:8642", "http://host.example:8642/inbox",
		"http://host.example:8642?x=1", "http://host.example:8642?", "http://host.example:8642#x", "http://host.example:8642#",
		"mailto:someone@host.example", "file:///etc/hosts",
	} {
		if got, ok := canonicalTapOrigin(raw); ok {
			t.Errorf("canonicalTapOrigin(%q) = %q, want refused", raw, got)
		}
	}
	for raw, want := range map[string]string{
		tapGuardName + "/tap/a-link?x=1": tapGuardName,
		tapGuardIP + "/inbox":            tapGuardIP,
	} {
		if got, ok := tapRefererOrigin(raw); !ok || got != want {
			t.Errorf("tapRefererOrigin(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"not a url", "/inbox", "http://user@host.example/", tapGuardName + "/#frag", tapGuardName + "/inbox#"} {
		if got, ok := tapRefererOrigin(raw); ok {
			t.Errorf("tapRefererOrigin(%q) = %q, want refused", raw, got)
		}
	}
}
