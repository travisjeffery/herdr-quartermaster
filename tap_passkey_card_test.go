package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPasskeyCardPolicyIsPerRevision(t *testing.T) {
	in, err := parseQuestionCardInput([]byte(`{"question":"Choose a color","options":[{"label":"Red"},{"label":"Blue","description":"Sky sample","class":0}],"class":0,"require_passkey":true}`))
	if err != nil {
		t.Fatal(err)
	}
	card, note, err := buildQuestionCard(Config{}, "task-test", in, "", "", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	q, ok := parseTappableNeedsMeQuestion(note)
	if !ok || !strings.HasPrefix(q.Hash, tapPasskeyHashPrefix) || q.Hash != card.Hash || !strings.Contains(q.String(), "Option 2 context: C0 Sky sample") {
		t.Fatal("required revision missing from live question")
	}
	in.RequirePasskey = false
	legacy, _, err := buildQuestionCard(Config{}, "task-test", in, "", "", "", time.Now())
	if err != nil || len(legacy.Hash) != 8 || legacy.PasskeyRevision != "" {
		t.Fatal("ordinary card did not retain legacy revision")
	}
	peer := tapIdentity{Device: "phone", NodeID: "test-node"}
	for _, target := range []webAuthnApprovalTarget{{Kind: "question", Ref: legacy.Hash}, {Kind: "plan", Ref: card.Hash}, {Kind: "distill", Ref: card.Hash}} {
		target.RequestNonce = "test-request"
		if _, err := target.bindApprovalCaller(peer); err == nil {
			t.Fatalf("unexpected remote assertion purpose for %s", target.Kind)
		}
	}
}

func TestPasskeyCardMetadataNotQuestionProse(t *testing.T) {
	const marker = "Tap passkey revision: 0123456789abcdef0123456789abcdef"
	for _, title := range []string{marker, "Tap passkey revision: explain the change"} {
		for _, suffix := range []string{"", "\nOPTIONS:\n1. Red\n2. Blue\nCLASS: 0"} {
			q, ok := parseTappableNeedsMeQuestion("QUESTION: " + title + suffix)
			if !ok || q.requiresPasskey() || len(q.Hash) != 8 {
				t.Fatal("ordinary title forced passkey policy")
			}
		}
	}
	for _, line := range []string{"Tap passkey revision: prose", "Details: " + marker, marker + " extra"} {
		q, ok := parseNeedsMeQuestion("QUESTION: Sample\n" + line + "\nOPTIONS:\n1. Red\n2. Blue")
		if !ok || q.requiresPasskey() {
			t.Fatal("ordinary context forced passkey policy")
		}
	}
}

func TestPasskeyCardNonAttestingAnswers(t *testing.T) {
	h := newJobTestHarness(t, 5)
	in, err := parseQuestionCardInput([]byte(`{"question":"Which sample?","options":[{"label":"Red"},{"label":"Blue"}],"class":6,"recommendation":{"option":1},"require_passkey":true}`))
	if err != nil {
		t.Fatal(err)
	}
	card, note, err := buildQuestionCard(h.cfg, "task-test", in, "", "", "", h.now)
	if err != nil {
		t.Fatal(err)
	}
	b := Bead{ID: card.Bead, Status: StatusNeedsMe, Notes: note}
	h.beads[b.ID] = b
	env := h.env().Prompt
	for _, by := range []string{h.cfg.operatorName(), "inbox-runner"} {
		if _, err := answerNeedsMeBy(env, b.ID, "1", "", card.Hash, by, "cli", "test", 0); !errors.Is(err, errCardPasskeyRequired) {
			t.Fatalf("%s: expected passkey requirement, got %v", by, err)
		}
	}
	if _, err := answerNeedsMeText(env, b.ID, tapChoiceFreeText, "Blue", card.Hash, "board", boardQuestionNotes); !errors.Is(err, errCardPasskeyRequired) {
		t.Fatalf("Board: expected passkey requirement, got %v", err)
	}
	if gate, why, _ := evaluateNeedsMeGate(h.cfg, b, 5); gate != nil || why != needsMeGatePasskey {
		t.Fatal("marked question eligible for unattended answer")
	}
	snap := autonomySnapshot{}
	if wait := evaluateTaskAutonomyWait(h.cfg, b, snap, false); wait.CanResume || wait.Reason != needsMeGatePasskey {
		t.Fatal("Desk projection offered a resume for a marked wait")
	}
	server := &tapServer{fullCfg: h.cfg}
	if _, why, code := server.verifyResumeEligibilityLocked(autonomyEnv{}, b, snap, validatedDeskAutonomy{}, h.now); code != http.StatusConflict || why != errCardPasskeyRequired.Error() {
		t.Fatalf("marked wait resume validation: %d %s", code, why)
	}
	j, err := submitJob(JobRequest{Verb: JobVerbAnswer, Target: b.ID, Choice: "1", By: h.cfg.operatorName(), Class: -1}, "test-choice", h.now)
	if err != nil {
		t.Fatal(err)
	}
	processPendingJobs(context.Background(), h.env())
	spec, events, err := loadJob(j.Job)
	if err != nil {
		t.Fatal(err)
	}
	view := reconstructJob(spec, events, h.now)
	if view.State != JobStateBlocked || view.Why != errCardPasskeyRequired.Error() || view.Attempts != 0 {
		t.Fatal("non-attesting job did not stop before intent")
	}
	if h.beads[b.ID].Notes != note || h.beads[b.ID].Status != StatusNeedsMe || h.noteCalls != 0 || h.tellCalls != 0 {
		t.Fatal("non-attesting path changed the marked question")
	}
	unsupported := h.cfg
	unsupported.Authority.Mode = WorkAuthorityV2
	if _, _, err := buildQuestionCard(unsupported, b.ID, in, "", "", "", h.now); err == nil {
		t.Fatal("marked card should be unavailable in authoritative mode")
	}
}

// The server, whois identities, card, clock, and enrolled authenticator are
// isolated fixtures. No tailnet, browser session or physical key is used.
func TestRemotePasskeyCard(t *testing.T) {
	const phone = "100.64.0.2:55555"
	for _, tc := range []struct {
		name string
		want int
	}{
		{"accepted", 200}, {"unavailable after commit", 200}, {"new note after commit", 200},
		{"no assertion", 403}, {"different choice", 403},
		{"different text", 403}, {"another link", 403}, {"another device", 403},
		{"expired challenge", 403}, {"reissued card", 409}, {"commit conflict", 409}, {"revoked key", 403},
		{"removed device", 403}, {"no UV", 403}, {"no TLS", 403}, {"authoritative mode", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWebAuthnTapFixture(t)
			s, clock := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true}, f.env(), nil)
			peer, err := s.whois("100.64.0.2")
			if err != nil {
				t.Fatal(err)
			}
			s.cfg.Devices = []string{peer.Device}
			va := newVirtualAuthenticator(t, coseAlgES256)
			key := enrollPasskeyViaHTTP(t, s, va, "test passkey")
			// Remote confirmation doesn't enable or borrow a local unlock.
			s.cfg.SelfHostWebAuthn = false
			issue := func() QuestionCard {
				t.Helper()
				err := cardAskCmd(s.fullCfg, cardEnv{show: s.env.show, note: s.env.note, setStatus: s.env.setStatus, now: s.now}, []string{f.bead.ID, "--question", "Which test color?", "--option", "Red", "--option", "Blue", "--class", "0", "--require-passkey"}, nil, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				card, err := readQuestionCard(f.bead.ID)
				if err != nil {
					t.Fatal(err)
				}
				return card
			}
			card := issue()
			// Exercise the same conditional writer the real bd-backed tap uses,
			// including a storage revision conflict after verification.
			f.bead.answerRevision = "1"
			db := &fakeRunBD{task: &f.bead, revision: 1, note: s.env.note}
			if tc.name == "commit conflict" {
				db.beforeUpdate = func(string) { db.revision++ }
			}
			notifications := 0
			committed := false
			show := s.env.show
			s.env.show = func(id string) (Bead, error) {
				if committed && tc.name == "unavailable after commit" {
					return Bead{}, errors.New("fixture unavailable")
				}
				return show(id)
			}
			s.env.commitAnswer = func(b Bead, note string) error {
				if err := commitBDQuestion(db.run, b, note); err != nil {
					return err
				}
				committed = true
				if tc.name == "new note after commit" {
					return s.env.note(b.ID, "New observation")
				}
				return nil
			}
			s.env.agent = func(string, string) (*Agent, error) { return &Agent{Status: "idle"}, nil }
			s.env.tell = func(string, *Agent, string) error { notifications++; return nil }
			link := func() string {
				t.Helper()
				token, _, err := mintTapTokenKind(s.secret, tapKindQuestion, card.Bead, card.Hash, tapChoiceFreeText, s.now())
				if err != nil {
					t.Fatal(err)
				}
				return token
			}
			token := link()
			confirm := doWebAuthnReq(s, "GET", testWebAuthnOrigin+"/tap/"+token, nil, nil, phone)
			if confirm.Code != 200 || !strings.Contains(confirm.Body.String(), "Per-choice passkey") || !strings.Contains(confirm.Body.String(), `data-passkey-card`) || !strings.Contains(confirm.Body.String(), "Answer 2. Blue") {
				t.Fatal("missing exact-choice passkey form")
			}
			assertStrictHTMLNonceCSP(t, "phone confirmation", confirm)
			raw, _ := json.Marshal(map[string]string{"kind": "tap", "token": token, "choice": "2", "text": "line one\nline two\n"})
			rec := doWebAuthnReq(s, "POST", testWebAuthnOrigin+"/desk/auth/assertion/options", bytes.NewReader(raw), selfHostSameOriginHeaders(), phone)
			var options struct {
				ID        string                                             `json:"challenge_id"`
				PublicKey struct{ Challenge, RPID, UserVerification string } `json:"publicKey"`
			}
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &options) != nil || options.ID == "" || options.PublicKey.UserVerification != "required" || len(rec.Result().Cookies()) != 0 {
				t.Fatalf("invalid phone options: HTTP %d", rec.Code)
			}
			flags := byte(webAuthnFlagUP | webAuthnFlagUV)
			if tc.name == "no UV" {
				flags = webAuthnFlagUP
			}
			assertion, err := json.Marshal(va.makeAssertion(t, options.PublicKey.Challenge, testAssertOpts{rpID: options.PublicKey.RPID, origin: testWebAuthnOrigin, flags: flags}))
			if err != nil {
				t.Fatal(err)
			}
			origin, addr := testWebAuthnOrigin, phone
			form := url.Values{"choice": {"2"}, "text": {"line one\r\nline two\r\n"}, "webauthn_challenge_id": {options.ID}, "webauthn_assertion": {string(assertion)}}
			switch tc.name {
			case "no assertion":
				// The optional display cache is not the assurance policy.
				if err := clearQuestionCard(card.Bead); err != nil {
					t.Fatal(err)
				}
				form = url.Values{"choice": {"2"}}
			case "different choice":
				form.Set("choice", "1")
			case "different text":
				form.Set("text", "new text")
			case "another link":
				token = link()
			case "another device":
				other, _ := s.whois("100.64.0.3")
				s.cfg.Devices = append(s.cfg.Devices, other.Device)
				addr = "100.64.0.3:55555"
			case "expired challenge":
				clock.Add(int64(tapWebAuthnChallengeTTL/time.Second) + 1)
			case "reissued card":
				if next := issue(); next.Hash == card.Hash {
					t.Fatal("reissue retained old revision")
				}
			case "revoked key":
				if _, err := revokeTapPasskey(key, s.now()); err != nil {
					t.Fatal(err)
				}
			case "removed device":
				s.cfg.Devices = nil
			case "no TLS":
				origin = strings.Replace(origin, "https:", "http:", 1)
			case "authoritative mode":
				s.fullCfg.Authority.Mode = WorkAuthorityV2
			}
			headers := http.Header{"Origin": {origin}, "Content-Type": {"application/x-www-form-urlencoded"}, "Sec-Fetch-Site": {"same-origin"}}
			var page string
			post := func() int {
				rec := doWebAuthnReq(s, "POST", origin+"/tap/"+token, strings.NewReader(form.Encode()), headers, addr)
				page = rec.Body.String()
				return rec.Code
			}
			spends := 0
			consume := s.consume
			s.consume = func(n string, exp, now time.Time) (bool, error) { spends++; return consume(n, exp, now) }
			if got := post(); got != tc.want {
				t.Fatalf("submit = %d, want %d", got, tc.want)
			}
			if tc.want != 200 {
				wantSpends := 0
				if tc.name == "commit conflict" {
					wantSpends = 1
				} // valid assertion, but no answer committed
				if spends != wantSpends || f.bead.Status != StatusNeedsMe || strings.Contains(f.bead.Notes, "NEEDS_ME ANSWERED:") {
					t.Fatal("unverified submission spent link or recorded answer")
				}
				if tc.name == "different text" {
					form.Set("text", "line one\r\nline two\r\n")
					if post() != http.StatusForbidden || spends != 0 {
						t.Fatal("already consumed challenge accepted on still-live card")
					}
				}
				return
			}
			wantNotifies := 1
			if tc.name != "accepted" {
				wantNotifies = 0
				for _, want := range []string{"Answered", "2 Blue", card.Hash, "answer journaled", "worker not prompted"} {
					if !strings.Contains(page, want) {
						t.Errorf("committed response missing %q", want)
					}
				}
				if strings.Contains(page, "bead is in_progress") {
					t.Error("claimed current task state after failed recheck")
				}
			}
			for _, part := range []string{"NEEDS_ME ANSWERED: 2 Blue", "[" + card.Hash + "]", peer.Device, "verified passkey sha256:" + sha256HexString(key)[:24], "line one\nline two"} {
				if !strings.Contains(f.bead.Notes, part) {
					t.Errorf("missing accepted answer evidence %q", part)
				}
			}
			if strings.Contains(f.bead.Notes, key) || strings.Contains(f.bead.Notes, token) || strings.Contains(f.bead.Notes, string(assertion)) {
				t.Fatal("audit contains credential or bearer material")
			}
			if post() < 400 || spends != 1 || strings.Count(f.bead.Notes, "NEEDS_ME ANSWERED:") != 1 {
				t.Fatal("duplicate submission not refused")
			}
			recs, err := readJournal(time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			answers := 0
			for _, rec := range recs {
				if rec.Kind == journalNeedsMe && rec.Bead == card.Bead {
					answers++
					if !strings.HasPrefix(rec.Text, "NEEDS_ME ANSWERED: 2 Blue") || !strings.Contains(rec.Text, card.Hash) || !strings.Contains(rec.Text, "verified passkey sha256:"+sha256HexString(key)[:24]) || !strings.HasSuffix(rec.Text, "line one\nline two") || !strings.Contains(f.bead.Notes, rec.Text) {
						t.Fatal("journal does not identify the exact committed choice")
					}
				}
			}
			if answers != 1 || notifications != wantNotifies {
				t.Fatalf("answer records=%d notifications=%d; want 1, %d", answers, notifications, wantNotifies)
			}
		})
	}
}
