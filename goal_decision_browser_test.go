package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Optional real-browser test. Chromium routes requests over an anonymous pipe
// to an httptest recorder. No listener, real identity, OS authenticator,
// enrollment, production data, or saved browser profile is used. Ephemeral
// fixture material is not logged, exported to disk or included in screenshots.
func TestGoalDecisionBrowser(t *testing.T) {
	if os.Getenv("GOAL_DECISION_BROWSER") != "1" {
		t.Skip("set GOAL_DECISION_BROWSER=1 with Chromium and Playwright available")
	}
	for _, size := range []string{"desktop", "mobile", "attention", "attention-mobile", "backlog", "backlog-mobile"} {
		t.Run(size, func(t *testing.T) { runGoalDecisionBrowser(t, size) })
	}
}

func runGoalDecisionBrowser(t *testing.T, size string) {
	f := newWebAuthnTapFixture(t)
	env := f.env()
	env.agent = func(string, string) (*Agent, error) { return nil, nil }
	env.commitAnswer = fixtureAnswerWriter(env)
	// Exercise the existing reporting contract in isolation on either source
	// tree. Only the optional reread AFTER the fixture commits is unavailable.
	if os.Getenv("GOAL_DECISION_POSTCOMMIT_TEST") != "" {
		show := env.show
		env.show = func(id string) (Bead, error) {
			b, err := show(id)
			if b.Status == StatusInProgress && strings.Contains(b.Notes, "NEEDS_ME ANSWERED:") {
				return Bead{}, errors.New("fixture reread unavailable")
			}
			return b, err
		}
	}
	snap := &tapInboxEnv{deriveActiveFromNonClosed: true, agents: func() ([]Agent, error) { return nil, nil }, loadState: func() TickerState { return TickerState{} }, loadSnooze: func() SnoozeState { return SnoozeState{} }, listDelegations: func() ([]Delegation, error) { return nil, nil }}
	s, _ := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, Devices: []string{"iphone181"}}, env, snap)
	s.deskDial = func() (*DeskDaemonClient, bool) { return nil, false }
	now := s.now()
	f.bead = Bead{ID: "sample-choice", Title: "Select the sample cover", Status: StatusNeedsMe, CreatedAt: now.Add(-time.Hour), UpdatedAt: now, Parent: "sample-goal"}
	issue := func(rev string) {
		card := QuestionCard{Version: 1, Bead: f.bead.ID, Question: "Which cover should the sample use?", Details: "Both covers are ready. Choose the one that will appear on the first page.", Recommendation: &CardRecommendation{Option: 2, Rationale: "Clearer at small sizes"}, Class: 0, Options: []CardOption{{Number: 1, Label: "Orchard"}, {Number: 2, Label: "Alpine"}}, PasskeyRevision: rev, CreatedAt: now}
		f.bead.Notes = formatQuestionCardNote(card)
		parsed, ok := parseTappableNeedsMeQuestion(f.bead.Notes)
		if !ok {
			t.Fatal("fixture question not tappable")
		}
		card.Hash = parsed.Hash
		raw, err := json.Marshal(card)
		if err != nil {
			t.Fatal(err)
		}
		writeCardFile(t, card.Bead, "question.json", string(raw))
		f.bead.Status = StatusNeedsMe
		s.invalidateInboxCache()
	}
	issue(strings.Repeat("1", 32))
	snap.nonClosed = func() ([]Bead, error) {
		return []Bead{f.bead, {ID: "sample-legacy", Title: "Review an ordinary question", Status: StatusNeedsMe, UpdatedAt: now, Notes: "QUESTION: Which section?\nOPTIONS:\n1. First\n2. Second\nCLASS: 0"}, {ID: "sample-run", Title: "Inspect the sample", Status: StatusNeedsMe, UpdatedAt: now, Notes: "RUN: inspect-sample --example"}, {ID: "sample-goal", Title: "Prepare the booklet", Status: StatusOpen}}, nil
	}
	plan := Plan{Bead: f.bead.ID, Steps: []Step{{Op: opOpaque, Text: "Inspect the sample proof"}}}
	digest, err := plan.digest()
	if err != nil {
		t.Fatal(err)
	}
	if err = storePlan(plan, digest); err != nil {
		t.Fatal(err)
	}
	if err = appendPlanEvent(digest, planEvent{At: now, Kind: planChecked, Class: 1, Pass: false, Why: "Review the proof separately"}); err != nil {
		t.Fatal(err)
	}
	va := newVirtualAuthenticator(t, coseAlgES256)
	if err := addTapPasskey(tapPasskey{ID: base64.RawURLEncoding.EncodeToString(va.credID), Label: "Test authenticator", COSEAlg: va.alg, COSEPublicKey: base64.RawURLEncoding.EncodeToString(va.cosePub), Algorithm: "ES256", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(va.ecPriv)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "web/inbox/goal_decision_browser.cjs", size)
	cmd.Env = []string{}
	for _, k := range []string{"HOME", "PATH", "TMPDIR", "NODE_PATH", "CHROMIUM", "GOAL_DECISION_ARTIFACT_DIR", "GOAL_DECISION_POSTCOMMIT_TEST"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diag bytes.Buffer
	cmd.Stderr = &diag
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wire := json.NewEncoder(input)
	if err = wire.Encode(map[string]any{"origin": testWebAuthnOrigin, "rp": tapTestDNSName, "id": va.credID, "key": der}); err != nil {
		t.Fatal(err)
	}
	scan := bufio.NewScanner(output)
	scan.Buffer(make([]byte, 4096), 1<<20)
	denied := false
	spends := 0
	consume := s.consume
	s.consume = func(n string, exp, now time.Time) (bool, error) { spends++; return consume(n, exp, now) }
	for scan.Scan() {
		var req struct {
			ID                          int
			Method, Path, Body, Control string
			Headers                     map[string]string
		}
		if err = json.Unmarshal(scan.Bytes(), &req); err != nil {
			t.Fatal("invalid fixture message")
		}
		var result any
		switch req.Control {
		case "reissue":
			issue(strings.Repeat("2", 32))
		case "deny":
			denied = true
		case "allow":
			denied = false
		case "state":
			want := "NEEDS_ME ANSWERED: 2 Alpine"
			if strings.HasSuffix(size, "mobile") && !strings.HasPrefix(size, "backlog") {
				want = "NEEDS_ME ANSWERED: free text to"
			}
			caughtUp := false
			if ws, wsErr := loadCatchupWebState(); wsErr == nil && ws.At.Equal(now) {
				caughtUp = true
			}
			result = map[string]any{"spends": spends, "recorded": strings.Contains(f.bead.Notes, want) && strings.Contains(f.bead.Notes, "Use the captioned sample."), "status": f.bead.Status, "caught_up": caughtUp}
		case "":
			if !strings.HasPrefix(req.Path, "/") || strings.HasPrefix(req.Path, "//") {
				t.Fatal("invalid fixture path")
			}
			h := http.Header{}
			for k, v := range req.Headers {
				h.Set(k, v)
			}
			addr := "100.64.0.2:55555"
			if denied {
				addr = "100.64.0.99:55555"
			}
			resp := doWebAuthnReq(s, req.Method, testWebAuthnOrigin+req.Path, strings.NewReader(req.Body), h, addr)
			headers := map[string]string{}
			for k := range resp.Header() {
				headers[k] = resp.Header().Get(k)
			}
			result = map[string]any{"status": resp.Code, "headers": headers, "body": resp.Body.String()}
		default:
			t.Fatal("unknown fixture control")
		}
		if err = wire.Encode(map[string]any{"id": req.ID, "result": result}); err != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		// A browser diagnostic can contain a request URL. Surface only the
		// harness's fixed step name, never a path, credential or response body.
		step := regexp.MustCompile("(?m)^synthetic browser failed during [a-zA-Z0-9 ()-]{1,90}$").FindString(diag.String())
		t.Fatalf("browser fixture failed: %s (%v)", step, err)
	}
	if err := scan.Err(); err != nil {
		t.Fatal("could not read fixture response")
	}
	if spends != 1 || strings.Count(f.bead.Notes, "NEEDS_ME ANSWERED:") != 1 || !strings.Contains(f.bead.Notes, "verified passkey sha256:") {
		t.Fatal("expected exactly one confirmed passkey answer")
	}
}
