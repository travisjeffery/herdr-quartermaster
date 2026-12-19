package main

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const tapPhoneAddr = "100.98.26.119:49152" // any tailnet address; whois is faked

// Deterministic synthetic control-host self-identity for go test runs so legacy
// tap tests do not shell out to host tailscale while production binaries keep
// fail-closed tailscaleSelfIdentity(). Individual FC-2 tests override
// s.selfIdentity or tapOwnIdentity directly.
func init() {
	tapOwnIdentity = func() (tapSelfIdentity, error) {
		return tapSelfIdentity{
			Device:   "control-host",
			HostName: "control-host",
			NodeName: "control-host.example.ts.net",
			NodeID:   "n-test-control-host",
			NodeKey:  "nodekey:test-control-host",
			IPs:      []net.IP{net.ParseIP("100.64.0.10")},
		}, nil
	}
}

// testTapServer builds a tap server over a fake pane, with whois reporting
// device. The nonce store and journal are the real ones, in a temp state dir.
func testTapServer(t *testing.T, f *fakePane, device string) *tapServer {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s, err := newTapServer(TapConfig{Enabled: true, Devices: []string{"iphone181"}}, f.env())
	if err != nil {
		t.Fatal(err)
	}
	s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: device, User: "tj@"}, nil }
	return s
}

func tapRequest(s *tapServer, method, token, remoteAddr string) (int, string) {
	return tapFormRequest(s, method, token, nil, remoteAddr)
}

func tapFormRequest(s *tapServer, method, token string, form url.Values, remoteAddr string) (int, string) {
	rec := httptest.NewRecorder()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, "/tap/"+token, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if method == http.MethodPost {
		req.Header.Set("Origin", tapTestSameOrigin(s))
	}
	req.RemoteAddr = remoteAddr
	s.handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// tapTestBoundIP is the tailnet address a test server is taken to listen on
// when a test never set one: the synthetic self address of the init above,
// so a peer on it was already refused as the host itself.
const tapTestBoundIP = "100.64.0.10"

// tapTestSameOrigin is the Origin a browser sends when it posts a form from
// a page s served: the first of s's own origins (tapbrowserguard.go). A test
// server built with newTapServer never bound a listener and so has no origin
// of its own; it gets the one startTapServer would have given it, on
// tapTestBoundIP. Tests of the guard itself set literal headers instead.
func tapTestSameOrigin(s *tapServer) string {
	if s.base == "" && s.boundIP == nil {
		s.boundIP = net.ParseIP(tapTestBoundIP)
	}
	return s.tapBrowserOrigins()[0]
}

func tapTokenFor(t *testing.T, s *tapServer, p ApprovalPrompt, choice string) string {
	t.Helper()
	tok, _, err := mintTapToken(s.secret, "backend-ab12", p.Hash, choice, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func testTapOwnIP(t *testing.T) {
	t.Helper()
	old := tapOwnIP
	tapOwnIP = func() (string, error) { return "100.78.70.17", nil }
	t.Cleanup(func() { tapOwnIP = old })
}

// testTapOwnDNSName fakes this machine's MagicDNS lookup for one test.
func testTapOwnDNSName(t *testing.T, name string, err error) {
	t.Helper()
	old := tapOwnDNSName
	tapOwnDNSName = func() (string, error) { return name, err }
	t.Cleanup(func() { tapOwnDNSName = old })
}

// Example MagicDNS name and tailnet address for tests of the link host.
const (
	tapTestDNSName = "host.example-tailnet.ts.net"
	tapTestIP      = "100.64.1.2"
)

func TestParseTailscaleDNSName(t *testing.T) {
	for _, tc := range []struct {
		name, json, want, err string
	}{
		{"magicdns on", `{"Self":{"DNSName":"host.example-tailnet.ts.net."},"CurrentTailnet":{"MagicDNSEnabled":true}}`, tapTestDNSName, ""},
		{"uppercase and spaces", `{"Self":{"DNSName":" Host.Example-Tailnet.TS.net. "},"CurrentTailnet":{"MagicDNSEnabled":true}}`, tapTestDNSName, ""},
		{"no trailing dot", `{"Self":{"DNSName":"host.example-tailnet.ts.net"}}`, tapTestDNSName, ""},
		{"older tailscaled without CurrentTailnet", `{"Self":{"DNSName":"host.example-tailnet.ts.net."}}`, tapTestDNSName, ""},
		{"magicdns off", `{"Self":{"DNSName":"host.example-tailnet.ts.net."},"CurrentTailnet":{"MagicDNSEnabled":false}}`, "", "MagicDNS is off"},
		{"empty name", `{"Self":{"DNSName":""},"CurrentTailnet":{"MagicDNSEnabled":true}}`, "", "no DNSName"},
		{"only a dot", `{"Self":{"DNSName":"."},"CurrentTailnet":{"MagicDNSEnabled":true}}`, "", "no DNSName"},
		{"missing name", `{"Self":{},"CurrentTailnet":{"MagicDNSEnabled":true}}`, "", "no DNSName"},
		{"missing self", `{"CurrentTailnet":{"MagicDNSEnabled":true}}`, "", "no Self"},
		{"single label", `{"Self":{"DNSName":"host."}}`, "", "not a hostname"},
		{"ip literal", `{"Self":{"DNSName":"100.64.1.2"}}`, "", "not a hostname"},
		{"url injection", `{"Self":{"DNSName":"evil.example/x?y=host.example-tailnet.ts.net."}}`, "", "not a hostname"},
		{"port injection", `{"Self":{"DNSName":"host.example-tailnet.ts.net:1"}}`, "", "not a hostname"},
		{"userinfo injection", `{"Self":{"DNSName":"a@host.example-tailnet.ts.net"}}`, "", "not a hostname"},
		{"hyphen edge", `{"Self":{"DNSName":"-host.example-tailnet.ts.net"}}`, "", "not a hostname"},
		{"empty label", `{"Self":{"DNSName":"host..ts.net"}}`, "", "not a hostname"},
		{"not json", `nope`, "", "tailscale status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseTailscaleDNSName([]byte(tc.json))
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || got != "" {
					t.Fatalf("= %q, %v; want error containing %q", got, err, tc.err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("= %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// Tap links, the Web Inbox URL and the base a tap server hands out name
// the MagicDNS host, and fall back to the tailnet address without one.
func TestTapURLsUseMagicDNSNameWithIPFallback(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	testTapOwnIP(t)
	tapOwnIP = func() (string, error) { return tapTestIP, nil }
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	cfg := Config{Tap: TapConfig{Enabled: true, Devices: []string{"iphone181"}}}
	f := &fakePane{screens: []string{bash}}
	for _, tc := range []struct {
		name     string
		dnsName  string
		dnsErr   error
		wantBase string
	}{
		{"magicdns name", tapTestDNSName, nil, "http://" + tapTestDNSName + ":8642"},
		{"magicdns unavailable", "", errors.New("MagicDNS is off for this tailnet"), "http://" + tapTestIP + ":8642"},
		{"empty name", "", nil, "http://" + tapTestIP + ":8642"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testTapOwnDNSName(t, tc.dnsName, tc.dnsErr)
			if got, err := tapBaseURL(cfg.Tap); err != nil || got != tc.wantBase {
				t.Errorf("tapBaseURL = %q, %v; want %q", got, err, tc.wantBase)
			}
			if got := tapBaseFor(tapTestIP, 8642); got != tc.wantBase {
				t.Errorf("tapBaseFor = %q, want %q", got, tc.wantBase)
			}
			if got, err := tapDeskURL(cfg); err != nil || got != tc.wantBase+"/desk" {
				t.Errorf("tapDeskURL = %q, %v; want %q", got, err, tc.wantBase+"/desk")
			}
			if got, err := tapInboxURL(cfg); err != nil || got != tc.wantBase+"/inbox" {
				t.Errorf("tapInboxURL = %q, %v; want %q", got, err, tc.wantBase+"/inbox")
			}
			out, err := tapLinksText(cfg, f.env(), "backend-ab12", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(out, tc.wantBase+"/tap/"); got != len(p.Options) {
				t.Errorf("%d links on %s for %d options:\n%s", got, tc.wantBase, len(p.Options), out)
			}
			tk := Ticker{cfg: cfg, log: log.New(io.Discard, "", 0)}
			if suffix := tk.tapEventSuffix(Thread{Task: Task{ID: "backend-ab12"}, Prompt: &p}); strings.Count(suffix, tc.wantBase+"/tap/") != len(p.Options) {
				t.Errorf("event suffix = %q, want links on %s", suffix, tc.wantBase)
			}
		})
	}
	// A MagicDNS name never stands in for a missing tailnet address: no
	// address, no listener and no links.
	testTapOwnDNSName(t, tapTestDNSName, nil)
	tapOwnIP = func() (string, error) { return "", errors.New("tailscale is down") }
	if got, err := tapBaseURL(cfg.Tap); err == nil {
		t.Errorf("tapBaseURL without a tailnet address = %q", got)
	}
	if got, err := tapDeskURL(cfg); err == nil {
		t.Errorf("tapDeskURL without a tailnet address = %q", got)
	}
	if got, err := tapInboxURL(cfg); err == nil {
		t.Errorf("tapInboxURL without a tailnet address = %q", got)
	}
}

// The host is not part of a tap link's signature: a link minted on the
// tailnet address before links named the MagicDNS host still reviews and
// answers, and so does one on the name, whichever host the request carries.
// The answer is posted from the confirm page it was reviewed on, so it
// carries that page's origin: a listener bound on the tailnet address with
// the MagicDNS name as its base owns both.
func TestTapLinkWorksOnNameAndIPHost(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	const ipBase, nameBase = "http://" + tapTestIP + ":8642", "http://" + tapTestDNSName + ":8642"
	for _, tc := range []struct{ name, minted, reviewed, answered string }{
		{"pre-change IP link on the IP", ipBase, ipBase, ipBase},
		{"pre-change IP link on the name", ipBase, nameBase, nameBase},
		{"name link on the name", nameBase, nameBase, nameBase},
		{"name link on the IP", nameBase, ipBase, ipBase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
			s := testTapServer(t, f, "iphone181")
			s.base, s.boundIP = nameBase, net.ParseIP(tapTestIP)
			links, err := mintTapLinks(s.secret, tc.minted, "backend-ab12", p, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			link := links[0].URL
			if !strings.HasPrefix(link, tc.minted+"/tap/") {
				t.Fatalf("minted %q, want it on %s", link, tc.minted)
			}
			path := strings.TrimPrefix(link, tc.minted)
			do := func(method, base string) (int, string) {
				req := httptest.NewRequest(method, base+path, nil)
				if method == http.MethodPost {
					req.Header.Set("Origin", base)
				}
				req.RemoteAddr = tapPhoneAddr
				rec := httptest.NewRecorder()
				s.handler().ServeHTTP(rec, req)
				return rec.Code, rec.Body.String()
			}
			if code, body := do(http.MethodGet, tc.reviewed); code != http.StatusOK || !strings.Contains(body, "Answer 1. Yes") {
				t.Fatalf("confirm on %s = %d %q", tc.reviewed, code, body)
			}
			if code, body := do(http.MethodPost, tc.answered); code != http.StatusOK || !strings.Contains(body, "Answered") {
				t.Fatalf("answer on %s = %d %q", tc.answered, code, body)
			}
			if len(f.sent) != 1 || !slices.Equal(f.sent[0], []string{"1"}) {
				t.Fatalf("sent %q", f.sent)
			}
		})
	}
}

func TestTapTokenRoundTrip(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	now := time.Now()
	tok, minted, err := mintTapToken(secret, "backend-ab12", "abcd1234", "2", now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseTapToken(secret, tok, now)
	if err != nil || got.Task != "backend-ab12" || got.Hash != "abcd1234" || got.Choice != "2" || got.Nonce != minted.Nonce {
		t.Fatalf("claims = %+v, err %v", got, err)
	}
	if _, err := parseTapToken(secret, tok, now.Add(tapTTL+time.Second)); !errors.Is(err, errTapExpired) {
		t.Errorf("expired: err = %v", err)
	}
	if _, err := parseTapToken([]byte("another-secret-0123456789abcdef"), tok, now); err == nil {
		t.Error("a link signed with another secret parsed")
	}
	if _, err := parseTapToken(secret, tok+"x", now); err == nil {
		t.Error("a tampered link parsed")
	}
	if _, err := parseTapToken(secret, "not-a-link", now); err == nil {
		t.Error("garbage parsed as a tap link")
	}
	// A link names exactly one prompt instance: another hash needs another link.
	other, _, _ := mintTapToken(secret, "backend-ab12", "ffff9999", "2", now)
	if other == tok {
		t.Error("links for different prompts collided")
	}
}

func TestTapAnswersPromptEndToEnd(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	tok := tapTokenFor(t, s, p, "1")

	// The tap target first shows the actual command; opening it answers nothing,
	// and tool approval prompts never gain a free-text input.
	code, body := tapRequest(s, http.MethodGet, tok, tapPhoneAddr)
	// The command is the agent's screen text, so it arrives HTML-escaped.
	if code != http.StatusOK || !strings.Contains(body, "mkdir -p out2 &amp;&amp; touch out2/hello.txt") || !strings.Contains(body, "Answer 1. Yes") || !strings.Contains(body, `href="/desk">Back to Desk</a>`) {
		t.Fatalf("confirm page = %d %q", code, body)
	}
	if strings.Contains(body, "<textarea") {
		t.Fatalf("approval prompt confirm page unexpectedly rendered a textarea:\n%s", body)
	}
	if len(f.sent) != 0 {
		t.Fatalf("a GET sent keys: %q", f.sent)
	}

	code, body = tapRequest(s, http.MethodPost, tok, tapPhoneAddr)
	if code != http.StatusOK || !strings.Contains(body, "Answered") || !strings.Contains(body, `href="/desk">Back to Desk</a>`) {
		t.Fatalf("answer = %d %q", code, body)
	}
	if len(f.sent) != 1 || !slices.Equal(f.sent[0], []string{"1"}) {
		t.Fatalf("sent %q", f.sent)
	}
	want := "PROMPT ANSWERED: 1 Yes to Bash command: Create out2 directory and touch hello.txt [" + p.Hash + "] by human via tap (device iphone181)"
	if !slices.Equal(f.notes, []string{want}) {
		t.Fatalf("notes = %q", f.notes)
	}
	recs, err := readJournal(time.Time{})
	if err != nil || len(recs) != 1 || recs[0].Kind != journalPrompt || recs[0].Text != want {
		t.Fatalf("journal = %+v, err %v", recs, err)
	}
}

func TestTapPromptRejectsFreeTextBeforeSpend(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	tok := tapTokenFor(t, s, p, "1")

	if code, body := tapFormRequest(s, http.MethodPost, tok, url.Values{"text": {"extra note"}}, tapPhoneAddr); code != http.StatusBadRequest || !strings.Contains(body, "do not accept free text") {
		t.Fatalf("prompt free text = %d %q", code, body)
	}
	if len(f.sent) != 0 || len(f.notes) != 0 {
		t.Fatalf("refused free text on prompt acted: sent %q notes %q", f.sent, f.notes)
	}
	// Nonce was not spent: a normal tap still answers the prompt.
	if code, body := tapRequest(s, http.MethodPost, tok, tapPhoneAddr); code != http.StatusOK || !strings.Contains(body, "Answered") {
		t.Fatalf("normal tap after refusal = %d %q", code, body)
	}
}

func TestTapStalePromptRefused(t *testing.T) {
	bash, _ := parsePrompt(screen(t, "claude-bash-4.txt"))
	for name, current := range map[string]string{
		"changed":          "claude-write-3.txt", // a different prompt is showing now
		"already answered": "claude-idle.txt",    // the prompt is gone entirely
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePane{screens: []string{screen(t, current)}}
			s := testTapServer(t, f, "iphone181")
			tok := tapTokenFor(t, s, bash, "1")
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				code, body := tapRequest(s, method, tok, tapPhoneAddr)
				if code != http.StatusConflict || !strings.Contains(body, "Not answered") {
					t.Fatalf("%s = %d %q", method, code, body)
				}
			}
			if len(f.sent) != 0 || len(f.notes) != 0 {
				t.Fatalf("a stale tap changed something: sent %q, notes %q", f.sent, f.notes)
			}
			recs, err := readJournal(time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			var refused []journalRecord
			for _, r := range recs {
				if r.Kind == journalTap && strings.HasPrefix(r.Text, "TAP REFUSED:") && r.Task == "backend-ab12" {
					refused = append(refused, r)
				}
			}
			if len(refused) == 0 {
				t.Fatalf("no refusal journalled: %+v", recs)
			}
		})
	}
}

func TestTapReplayRefused(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	tok := tapTokenFor(t, s, p, "1")
	if code, _ := tapRequest(s, http.MethodPost, tok, tapPhoneAddr); code != http.StatusOK {
		t.Fatalf("first tap = %d", code)
	}
	code, body := tapRequest(s, http.MethodPost, tok, tapPhoneAddr)
	if code != http.StatusConflict || !strings.Contains(body, "already used") {
		t.Fatalf("replay = %d %q", code, body)
	}
	if len(f.sent) != 1 || len(f.notes) != 1 {
		t.Fatalf("the replay acted again: sent %q, notes %q", f.sent, f.notes)
	}
}

func TestTapWrongDeviceRefused(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	// This machine itself: a worker that read the link out of the inbox and
	// curled it is the wrong device.
	s := testTapServer(t, f, "desktop")
	tok := tapTokenFor(t, s, p, "1")
	code, body := tapRequest(s, http.MethodPost, tok, "100.78.70.17:49152")
	if code != http.StatusForbidden || !strings.Contains(body, "device desktop is not allowed") {
		t.Fatalf("wrong device = %d %q", code, body)
	}
	if len(f.sent) != 0 || len(f.notes) != 0 {
		t.Fatalf("a wrong-device tap changed something: sent %q, notes %q", f.sent, f.notes)
	}
	// The refusal did not spend the link: TJ's phone can still use it.
	s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: "iphone181"}, nil }
	if code, body := tapRequest(s, http.MethodPost, tok, tapPhoneAddr); code != http.StatusOK {
		t.Fatalf("tap after a refused one = %d %q", code, body)
	}
}

func TestTapOffTailnetRefused(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
	s := testTapServer(t, f, "iphone181")
	asked := false
	s.whois = func(string) (tapIdentity, error) { asked = true; return tapIdentity{Device: "iphone181"}, nil }
	tok := tapTokenFor(t, s, p, "1")
	for _, addr := range []string{"192.168.4.8:49152", "127.0.0.1:49152"} {
		if code, _ := tapRequest(s, http.MethodPost, tok, addr); code != http.StatusForbidden {
			t.Errorf("tap from %s = %d, want 403", addr, code)
		}
	}
	if asked {
		t.Error("whois ran for a non-tailnet source")
	}
	if len(f.sent) != 0 {
		t.Fatalf("an off-tailnet tap sent keys: %q", f.sent)
	}
}

func TestTapDisabledByDefault(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	testTapOwnIP(t)
	if defaultConfig().Tap.Enabled {
		t.Fatal("taps are on in the default config")
	}
	f := &fakePane{screens: []string{screen(t, "claude-bash-4.txt")}}
	if _, err := tapLinksText(Config{}, f.env(), "backend-ab12", time.Now()); err == nil || !strings.Contains(err.Error(), "taps are off") {
		t.Errorf("links while off: err = %v", err)
	}
	if _, err := startTapServer(TapConfig{}, f.env(), nil); err == nil {
		t.Error("the tap server started while off")
	}
	// Enabled without a device allowlist fails closed.
	on := Config{Tap: TapConfig{Enabled: true}}
	if err := on.validateTap(); err == nil || !strings.Contains(err.Error(), "devices") {
		t.Errorf("validateTap without devices: err = %v", err)
	}
	if _, err := tapLinksText(on, f.env(), "backend-ab12", time.Now()); err == nil {
		t.Error("links minted without a device allowlist")
	}
	// No tailnet address, no listener and no links.
	tapOwnIP = func() (string, error) { return "", errors.New("tailscale is down") }
	on.Tap.Devices = []string{"iphone181"}
	if _, err := startTapServer(on.Tap, f.env(), nil); err == nil {
		t.Error("the tap server started without a tailnet address")
	}
	if _, err := tapLinksText(on, f.env(), "backend-ab12", time.Now()); err == nil {
		t.Error("links minted without a tailnet address")
	}
}

func TestTapLinksAndEventSuffix(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	testTapOwnIP(t)
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)
	cfg := Config{Tap: TapConfig{Enabled: true, Devices: []string{"iphone181"}}}
	f := &fakePane{screens: []string{bash}}

	out, err := tapLinksText(cfg, f.env(), "backend-ab12", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(out, "http://100.78.70.17:8642/tap/"); got != len(p.Options) {
		t.Fatalf("%d links for %d options:\n%s", got, len(p.Options), out)
	}
	for _, want := range []string{"[" + p.Hash + "]", "mkdir -p out2", "1 Yes — ", "4 No — "} {
		if !strings.Contains(out, want) {
			t.Errorf("links lack %q:\n%s", want, out)
		}
	}
	// Every minted link parses back to its own option of this prompt.
	secret, err := tapSecret()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(out, "\n") {
		if i := strings.Index(line, "/tap/"); i >= 0 {
			c, err := parseTapToken(secret, strings.TrimSpace(line[i+5:]), time.Now())
			if err != nil || c.Task != "backend-ab12" || c.Hash != p.Hash {
				t.Errorf("link in %q: claims %+v, err %v", line, c, err)
			}
		}
	}

	// The ticker appends the same links to the prompt's inbox event — and
	// nothing when taps are off or the prompt could not be parsed, which is
	// where muse workers stand today.
	tk := Ticker{cfg: cfg, log: log.New(io.Discard, "", 0)}
	th := Thread{Task: Task{ID: "backend-ab12"}, Prompt: &p}
	suffix := tk.tapEventSuffix(th)
	if strings.Count(suffix, "/tap/") != len(p.Options) || !strings.Contains(suffix, "tap to answer as human") {
		t.Errorf("event suffix = %q", suffix)
	}
	tk.cfg.Tap.Enabled = false
	if got := tk.tapEventSuffix(th); got != "" {
		t.Errorf("suffix while off = %q", got)
	}
	tk.cfg.Tap.Enabled = true
	th.Prompt = nil
	if got := tk.tapEventSuffix(th); got != "" {
		t.Errorf("suffix without a parsed prompt = %q", got)
	}
}

func TestTapStartServerBindsOnlyTheTailnetAddress(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	testTapOwnIP(t)
	tapOwnIP = func() (string, error) { return "100.64.0.99", nil }
	// 100.64.0.99 is in the tailnet range but not assigned here, so binding
	// must fail rather than fall back to another interface.
	f := &fakePane{screens: []string{screen(t, "claude-bash-4.txt")}}
	if ln, err := startTapServer(TapConfig{Enabled: true, Devices: []string{"iphone181"}}, f.env(), nil); err == nil {
		ln.Close()
		t.Fatal("the server bound an address this machine does not own")
	}
	tapOwnIP = func() (string, error) { return "127.0.0.1", nil }
	// A MagicDNS name changes only the host links carry, never the bind.
	testTapOwnDNSName(t, tapTestDNSName, nil)
	ln, err := startTapServer(TapConfig{Enabled: true, Port: 0, Devices: []string{"iphone181"}}, f.env(), nil)
	// Port 0 takes the default port, so this binds 127.0.0.1:8642 in the test
	// only because tapOwnIP is faked; the point is it binds exactly that.
	if err != nil {
		t.Skipf("cannot bind the default tap port here: %v", err)
	}
	defer ln.Close()
	if got := ln.Addr().String(); got != "127.0.0.1:8642" {
		t.Errorf("listener = %s", got)
	}
}

func TestTailscaleLocalAPIAndCLIFallback(t *testing.T) {
	sock := socketPath(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/localapi/v0/whois":
				addr := r.URL.Query().Get("addr")
				if addr == "100.98.26.119" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"Node":{"Name":"phone-1.example.ts.net."},"UserProfile":{"LoginName":"alice@example.com"}}`))
					return
				}
				http.Error(w, "no node", http.StatusNotFound)
			case "/localapi/v0/status":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"TailscaleIPs":["fd7a:115c:a1e0::1","100.77.88.99"],"Self":{"DNSName":"host.example-tailnet.ts.net."},"CurrentTailnet":{"MagicDNSEnabled":true}}`))
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	oldPaths := tailscaleSocketPaths
	tailscaleSocketPaths = []string{sock}
	t.Cleanup(func() { tailscaleSocketPaths = oldPaths })

	// Put a failing tailscale binary on PATH so we prove LocalAPI makes zero CLI spawns.
	binDir := t.TempDir()
	failScript := "#!/bin/sh\necho 'CLI should not run' >&2\nexit 99\n"
	if err := os.WriteFile(filepath.Join(binDir, "tailscale"), []byte(failScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	id, err := tailscaleWhois("100.98.26.119")
	if err != nil || id.Device != "phone-1" || id.User != "alice@example.com" {
		t.Fatalf("LocalAPI whois = %+v, err=%v", id, err)
	}
	ip, err := tailscaleIPv4()
	if err != nil || ip != "100.77.88.99" {
		t.Fatalf("LocalAPI ip = %q, err=%v", ip, err)
	}
	if name, err := tailscaleDNSName(); err != nil || name != tapTestDNSName {
		t.Fatalf("LocalAPI DNS name = %q, err=%v", name, err)
	}
	// Non-200 from live LocalAPI fails closed without invoking CLI.
	if _, err := tailscaleWhois("100.99.99.99"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("LocalAPI 404 err = %v, want HTTP 404", err)
	}

	// When socket is absent, fall back transparently to tailscale CLI.
	tailscaleSocketPaths = []string{filepath.Join(t.TempDir(), "missing.sock")}
	cliScript := `#!/bin/sh
case "$1" in
  whois) echo '{"Node":{"Name":"cli-phone.example.ts.net."},"UserProfile":{"LoginName":"bob@example.com"}}' ;;
  ip) echo '100.64.1.2' ;;
  status) [ "$2 $3" = "--json --peers=false" ] || exit 2; echo '{"Self":{"DNSName":"cli-host.example-tailnet.ts.net."},"CurrentTailnet":{"MagicDNSEnabled":true}}' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "tailscale"), []byte(cliScript), 0o700); err != nil {
		t.Fatal(err)
	}
	idCLI, err := tailscaleWhois("100.64.1.9")
	if err != nil || idCLI.Device != "cli-phone" || idCLI.User != "bob@example.com" {
		t.Fatalf("CLI fallback whois = %+v, err=%v", idCLI, err)
	}
	ipCLI, err := tailscaleIPv4()
	if err != nil || ipCLI != "100.64.1.2" {
		t.Fatalf("CLI fallback ip = %q, err=%v", ipCLI, err)
	}
	if name, err := tailscaleDNSName(); err != nil || name != "cli-host.example-tailnet.ts.net" {
		t.Fatalf("CLI fallback DNS name = %q, err=%v", name, err)
	}
}

func TestV2AuthB_FC2SelfHostExcludedBothV1AndLegacyTap(t *testing.T) {
	bash := screen(t, "claude-bash-4.txt")
	p, _ := parsePrompt(bash)

	cases := []struct {
		name       string
		remoteAddr string
		boundIP    net.IP
		selfFn     func() (tapSelfIdentity, error)
		whoisFn    func(string) (tapIdentity, error)
		devices    []string
		headers    map[string]string
	}{
		{
			name:       "matches boundIP",
			remoteAddr: "100.78.70.17:49152",
			boundIP:    net.ParseIP("100.78.70.17"),
			selfFn: func() (tapSelfIdentity, error) {
				return tapSelfIdentity{Device: "control-host", IPs: []net.IP{net.ParseIP("100.78.70.17")}}, nil
			},
			whoisFn: func(string) (tapIdentity, error) { return tapIdentity{Device: "iphone181"}, nil },
			devices: []string{"iphone181", "control-host"},
		},
		{
			name:       "matches selfIdentity IP with nil boundIP",
			remoteAddr: "100.78.70.17:49152",
			selfFn: func() (tapSelfIdentity, error) {
				return tapSelfIdentity{Device: "control-host", IPs: []net.IP{net.ParseIP("100.78.70.17")}}, nil
			},
			whoisFn: func(string) (tapIdentity, error) { return tapIdentity{Device: "iphone181"}, nil },
			devices: []string{"iphone181"},
		},
		{
			name:       "matches self node identity even if erroneously allowlisted",
			remoteAddr: "100.98.26.119:49152",
			selfFn: func() (tapSelfIdentity, error) {
				return tapSelfIdentity{
					Device:   "control-host",
					HostName: "control-host",
					NodeName: "control-host.example.ts.net",
					NodeID:   "n-self-1",
					NodeKey:  "nodekey:self1",
					IPs:      []net.IP{net.ParseIP("100.78.70.17")},
				}, nil
			},
			whoisFn: func(string) (tapIdentity, error) {
				return tapIdentity{Device: "control-host", NodeID: "n-self-1", NodeKey: "nodekey:self1"}, nil
			},
			devices: []string{"control-host", "iphone181"},
		},
		{
			name:       "unresolved selfIdentity fails closed",
			remoteAddr: "100.98.26.119:49152",
			selfFn:     func() (tapSelfIdentity, error) { return tapSelfIdentity{}, errors.New("tailscale down") },
			whoisFn:    func(string) (tapIdentity, error) { return tapIdentity{Device: "iphone181"}, nil },
			devices:    []string{"iphone181"},
		},
		{
			name:       "spoofed forwarded headers cannot bypass self-host deny",
			remoteAddr: "100.78.70.17:49152",
			selfFn: func() (tapSelfIdentity, error) {
				return tapSelfIdentity{Device: "control-host", IPs: []net.IP{net.ParseIP("100.78.70.17")}}, nil
			},
			whoisFn: func(string) (tapIdentity, error) { return tapIdentity{Device: "iphone181"}, nil },
			devices: []string{"iphone181"},
			headers: map[string]string{
				"X-Forwarded-For": "100.98.26.119",
				"X-Real-IP":       "100.98.26.119",
				"Forwarded":       "for=100.98.26.119",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakePane{screens: []string{bash, screen(t, "claude-idle.txt")}}
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			s, err := newTapServer(TapConfig{Enabled: true, Devices: tc.devices}, f.env())
			if err != nil {
				t.Fatal(err)
			}
			s.boundIP = tc.boundIP
			s.selfIdentity = tc.selfFn
			s.whois = tc.whoisFn
			tok := tapTokenFor(t, s, p, "1")

			// 1. Legacy HTML /tap/* GET and POST MUST refuse 403 + TAP REFUSED: without spending nonce.
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(method, "/tap/"+tok, nil)
				req.RemoteAddr = tc.remoteAddr
				for k, v := range tc.headers {
					req.Header.Set(k, v)
				}
				s.handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("legacy /tap/ %s = %d %q, want 403", method, rec.Code, rec.Body.String())
				}
			}

			// 2. /v1/* MUST ALSO refuse 403 + TAP REFUSED:.
			for _, path := range []string{"/v1/runs", "/v1/decisions/dec-3e4f5a6b7c8d"} {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.RemoteAddr = tc.remoteAddr
				for k, v := range tc.headers {
					req.Header.Set(k, v)
				}
				s.handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("v1 %s = %d %q, want 403", path, rec.Code, rec.Body.String())
				}
			}

			if len(f.sent) != 0 || len(f.notes) != 0 {
				t.Fatalf("self-host request mutated worker/task state: sent=%v notes=%v", f.sent, f.notes)
			}
			recs, err := readJournal(time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			refusedCount := 0
			for _, r := range recs {
				if r.Kind == journalTap && strings.HasPrefix(r.Text, "TAP REFUSED:") {
					refusedCount++
				}
			}
			if refusedCount < 4 {
				t.Fatalf("expected >= 4 TAP REFUSED journal entries across /tap/* and /v1/*, got %d: %+v", refusedCount, recs)
			}
		})
	}
}
