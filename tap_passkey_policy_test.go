package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Under the default passkey_per_decision ("critical"), an unlocked self-host
// session answers routine decisions on its own, and every high-impact kind
// still demands a fresh target-bound assertion.
func TestSessionPasskeyCriticalPolicy(t *testing.T) {
	f := newWebAuthnTapFixture(t)
	s, _ := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true, Devices: []string{"iphone181"}}, f.env(), nil)
	if s.passkeyEveryDecision() {
		t.Fatal("the default policy asks for a passkey on every decision")
	}
	distillOn := true
	s.fullCfg.Distill.Enabled = &distillOn
	va := newVirtualAuthenticator(t, coseAlgES256)
	enrollPasskeyViaHTTP(t, s, va, "Desk-Key")
	cookie := loginPasskeyViaHTTP(t, s, va, 1)
	form := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Origin": {testWebAuthnOrigin}, "Sec-Fetch-Site": {"same-origin"}, "Sec-Fetch-Dest": {"document"}}
	post := func(path string, v url.Values) int {
		t.Helper()
		return doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+path, strings.NewReader(v.Encode()), form, testWebAuthnSelfAddr, cookie).Code
	}
	setBead := func(b Bead) { f.mu.Lock(); f.bead = b; f.mu.Unlock() }

	// 1. Approval prompt: an ordinary answer is session-only; a standing
	// grant ("don't ask again") is class 9 and still signs.
	p := f.prompt
	if !promptChoiceIsHigh(p, "2") || promptChoiceIsHigh(p, "1") {
		t.Fatalf("prompt classification: option 1 %q, option 2 %q", p.Options[0].Label, p.Options[1].Label)
	}
	tok2, _, _ := mintTapToken(s.secret, "task-1", p.Hash, "2", s.now())
	if code := post("/tap/"+tok2, url.Values{}); code != http.StatusForbidden || f.answered() {
		t.Fatalf("standing grant without assertion = %d answered=%v", code, f.answered())
	}
	conf := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/tap/"+tok2, nil, nil, testWebAuthnSelfAddr, cookie)
	if !strings.Contains(conf.Body.String(), `data-webauthn-approval="tap"`) {
		t.Fatal("the standing grant's confirm page does not ask for the passkey")
	}
	tok1, _, _ := mintTapToken(s.secret, "task-1", p.Hash, "1", s.now())
	conf = doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/tap/"+tok1, nil, nil, testWebAuthnSelfAddr, cookie)
	if strings.Contains(conf.Body.String(), `data-webauthn-approval="tap"`) {
		t.Fatal("an ordinary prompt answer's confirm page still asks for the passkey")
	}
	if code := post("/tap/"+tok1, url.Values{}); code != http.StatusOK || !f.answered() {
		t.Fatalf("ordinary prompt answer with the session only = %d answered=%v", code, f.answered())
	}
	if note := f.lastNote(); !strings.Contains(note, "PROMPT ANSWERED: 1") {
		t.Fatalf("answer note = %q", note)
	}

	// 2. Questions: ordinary is session-only; CRITICAL and class 8 sign.
	question := func(id, notes string) (string, NeedsMeQuestion) {
		setBead(Bead{ID: id, Status: StatusNeedsMe, Notes: notes})
		q, ok := parseNeedsMeQuestion(notes)
		if !ok {
			t.Fatalf("%s does not parse", id)
		}
		tok, _, err := mintTapTokenKind(s.secret, tapKindQuestion, id, q.Hash, "1", s.now())
		if err != nil {
			t.Fatal(err)
		}
		return tok, q
	}
	for name, notes := range map[string]string{
		"critical": "QUESTION: CRITICAL: Drop the table?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 4 — data",
		"class 8":  "QUESTION: Rotate the root key?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 8 — credentials",
		"class 9":  "QUESTION: Change the policy?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 9 — settings",
	} {
		tok, _ := question("task-"+strings.ReplaceAll(name, " ", ""), notes)
		if code := post("/tap/"+tok, url.Values{}); code != http.StatusForbidden {
			t.Errorf("%s question without assertion = %d, want 403", name, code)
		}
	}
	tok, _ := question("task-q", "QUESTION: Ship now?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 4 — main")
	// A supplied assertion is verified even where none is needed.
	if code := post("/tap/"+tok, url.Values{"webauthn_challenge_id": {"bogus"}, "webauthn_assertion": {"{}"}}); code != http.StatusForbidden {
		t.Fatalf("bogus assertion on an ordinary question = %d, want 403", code)
	}
	if code := post("/tap/"+tok, url.Values{}); code != http.StatusOK {
		t.Fatalf("ordinary question with the session only = %d", code)
	}

	// 3. Plans: class 8 and above sign.
	planFor := func(bead string, class int) (string, string) {
		setBead(Bead{ID: bead, Status: StatusNeedsMe})
		plan := Plan{Bead: bead, Steps: []Step{{Op: "github.pr.merge", Target: "github:acme/app#1", Pre: map[string]string{"head_sha": strings.Repeat("a", 40)}, Class: class}}}
		digest, err := plan.digest()
		if err != nil {
			t.Fatal(err)
		}
		if err := storePlan(plan, digest); err != nil {
			t.Fatal(err)
		}
		if err := appendPlanEvent(digest, planEvent{Kind: planChecked, At: s.now(), Class: class, Pass: false, Why: "exceeds level"}); err != nil {
			t.Fatal(err)
		}
		page := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/plan/"+digest, nil, nil, testWebAuthnSelfAddr, cookie)
		m := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
		if m == nil {
			t.Fatalf("plan page: %d %s", page.Code, page.Body.String())
		}
		return digest, m[1]
	}
	digest, ptok := planFor("task-hp", 9)
	if code := post("/desk/plan/"+digest, url.Values{"token": {ptok}}); code != http.StatusForbidden {
		t.Fatalf("class 9 plan without assertion = %d, want 403", code)
	}
	digest, ptok = planFor("task-lp", 5)
	if code := post("/desk/plan/"+digest, url.Values{"token": {ptok}}); code != http.StatusOK {
		t.Fatalf("class 5 plan with the session only = %d", code)
	}

	// 4. Distill proposals: class 8 and above sign.
	dStore := DistillStore{Version: distillSchemaVersion, Proposals: []DistillProposal{
		{ID: "dp-aaaaaaaaaaaa", Kind: distillKindMemory, Status: distillStatusPending, Class: 3, Summary: "low", Action: DistillAction{MemoryKey: "k1", MemoryValue: "v1"}},
		{ID: "dp-bbbbbbbbbbbb", Kind: distillKindMemory, Status: distillStatusPending, Class: 9, Summary: "high", Action: DistillAction{MemoryKey: "k2", MemoryValue: "v2"}},
	}}
	if err := saveDistillStore(dStore); err != nil {
		t.Fatal(err)
	}
	dtok := func(id string) string {
		page := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/distill/"+id+"/dismiss", nil, nil, testWebAuthnSelfAddr, cookie)
		m := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
		if m == nil {
			t.Fatalf("distill page: %d", page.Code)
		}
		return m[1]
	}
	if code := post("/desk/distill/dp-bbbbbbbbbbbb/dismiss", url.Values{"token": {dtok("dp-bbbbbbbbbbbb")}, "reason": {"no"}}); code != http.StatusForbidden {
		t.Fatalf("class 9 proposal without assertion = %d, want 403", code)
	}
	if code := post("/desk/distill/dp-aaaaaaaaaaaa/dismiss", url.Values{"token": {dtok("dp-aaaaaaaaaaaa")}, "reason": {"no"}}); code != http.StatusOK {
		t.Fatalf("class 3 proposal with the session only = %d", code)
	}

	// 5. JSON desk mutations.
	jsonHeaders := func() http.Header {
		h := selfHostSameOriginHeaders()
		h.Set("Content-Type", "application/json")
		h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
		return h
	}
	postJSON := func(path string, body any) (int, string) {
		raw, _ := json.Marshal(body)
		rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+path, bytes.NewReader(raw), jsonHeaders(), testWebAuthnSelfAddr, cookie)
		return rec.Code, rec.Body.String()
	}
	setBead(Bead{ID: "task-1", Status: StatusInProgress})
	s.fullCfg.Autonomy.Max = 7
	levelBead := &Bead{ID: "task-1", Status: StatusInProgress}
	s.autonomy = &tapAutonomyEnv{
		env: autonomyEnv{
			cfg:  &s.fullCfg,
			show: func(string) (Bead, error) { return *levelBead, nil },
			setLabel: func(_, label string, add bool) error {
				if add {
					levelBead.Labels = append(levelBead.Labels, label)
				}
				return nil
			},
			note:  func(string, string) error { return nil },
			agent: func(_, _ string) (*Agent, error) { return nil, nil },
			now:   s.now,
		},
		notifyCoordinator: func(Config, Bead, int, int, int, string, time.Time) (bool, string, error) { return true, "", nil },
	}
	// The page asks first; the server says whether a passkey is needed.
	if code, body := postJSON("/desk/autonomy/assertion/options", map[string]any{"bead": "task-1", "action": "set", "level": 5}); code != http.StatusOK || !strings.Contains(body, `"needs_passkey":false`) {
		t.Fatalf("autonomy L5 options = %d %s", code, body)
	}
	if code, body := postJSON("/desk/autonomy", map[string]any{"bead": "task-1", "action": "set", "level": 5}); code != http.StatusOK {
		t.Fatalf("autonomy L5 with the session only = %d %s", code, body)
	}
	if code, body := postJSON("/desk/autonomy/assertion/options", map[string]any{"bead": "task-1", "action": "set", "level": 8, "lease_duration": "1h"}); code != http.StatusOK || !strings.Contains(body, "challenge_id") {
		t.Fatalf("autonomy L8 options = %d %s", code, body)
	}
	if code, _ := postJSON("/desk/autonomy", map[string]any{"bead": "task-1", "action": "set", "level": 8, "lease_duration": "1h"}); code != http.StatusForbidden {
		t.Fatalf("autonomy L8 lease without assertion = %d, want 403", code)
	}
	if code, _ := postJSON("/desk/close", map[string]any{"bead": "task-1", "reason": "done"}); code != http.StatusForbidden {
		t.Fatalf("close without assertion = %d, want 403", code)
	}
	for _, verb := range []string{"AUTONOMY_OFF", "AUTONOMY_ON"} {
		if code, _ := postJSON("/desk/actions", map[string]any{"verb": verb, "key": "k-" + verb}); code != http.StatusForbidden {
			t.Errorf("%s without assertion = %d, want 403", verb, code)
		}
	}
	if code, _ := postJSON("/desk/actions", map[string]any{"verb": "MERGE", "target": "task-1", "key": "k-merge"}); code != http.StatusForbidden {
		t.Fatalf("MERGE without assertion = %d, want 403", code)
	}
	if code, _ := postJSON("/desk/actions", map[string]any{"verb": "SET_LEVEL", "args": map[string]string{"level": "3"}, "key": "k-lvl"}); code != http.StatusForbidden {
		t.Fatalf("SET_LEVEL without assertion = %d, want 403", code)
	}
	if code, body := postJSON("/desk/actions", map[string]any{"verb": "HOLD", "target": "task-1", "key": "k-hold"}); code != http.StatusAccepted {
		t.Fatalf("HOLD with the session only = %d %s", code, body)
	}

	// A note is session-only.
	var saved []string
	s.deskTasks = &tapTaskEnv{
		show: func(_ context.Context, id string) (tapTaskRecord, error) {
			return tapTaskRecord{Bead: Bead{ID: id, Title: "t", Status: StatusOpen}}, nil
		},
		addNote: func(_ context.Context, _, _, text string) error { saved = append(saved, text); return nil },
	}
	if code, body := postJSON("/desk/tasks/task-1/note/assertion/options", map[string]any{"text": "hello"}); code != http.StatusOK || !strings.Contains(body, `"needs_passkey":false`) {
		t.Fatalf("note options = %d %s", code, body)
	}
	if code, body := postJSON("/desk/tasks/task-1/note", map[string]any{"text": "hello"}); code != http.StatusOK || len(saved) != 1 {
		t.Fatalf("note with the session only = %d %s", code, body)
	}

	// 6. A locked session is refused whatever the policy.
	logout := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/logout", strings.NewReader("{}"), jsonHeaders(), testWebAuthnSelfAddr, cookie)
	if logout.Code >= 300 {
		t.Fatalf("logout = %d", logout.Code)
	}
	if code, _ := postJSON("/desk/autonomy", map[string]any{"bead": "task-1", "action": "set", "level": 4}); code != http.StatusUnauthorized && code != http.StatusForbidden {
		t.Fatalf("locked session autonomy = %d, want refused", code)
	}
	tok, _ = question("task-q2", "QUESTION: Ship later?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 4 — main")
	if code := post("/tap/"+tok, url.Values{}); code == http.StatusOK {
		t.Fatalf("locked session answered a question: %d", code)
	}
}

// "all" restores a fresh assertion on every self-host decision.
func TestSessionPasskeyAllPolicy(t *testing.T) {
	f := newWebAuthnTapFixture(t)
	s, _ := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true, PasskeyPerDecision: "all", Devices: []string{"iphone181"}}, f.env(), nil)
	va := newVirtualAuthenticator(t, coseAlgES256)
	enrollPasskeyViaHTTP(t, s, va, "Desk-Key")
	cookie := loginPasskeyViaHTTP(t, s, va, 1)
	tok1, _, _ := mintTapToken(s.secret, "task-1", f.prompt.Hash, "1", s.now())
	form := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Origin": {testWebAuthnOrigin}, "Sec-Fetch-Site": {"same-origin"}, "Sec-Fetch-Dest": {"document"}}
	if rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/tap/"+tok1, strings.NewReader(""), form, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusForbidden || f.answered() {
		t.Fatalf("ordinary answer under all without assertion = %d", rec.Code)
	}
	h := selfHostSameOriginHeaders()
	h.Set("Content-Type", "application/json")
	h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
	rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/autonomy/assertion/options", strings.NewReader(`{"bead":"task-1","action":"set","level":5}`), h, testWebAuthnSelfAddr, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "challenge_id") {
		t.Fatalf("options under all = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPasskeyPerDecisionConfigValidation(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "all": true, "critical": true, "session": true, "none": false, "Session": false} {
		cfg := defaultConfig()
		cfg.Tap.PasskeyPerDecision = v
		if err := cfg.validateTap(); (err == nil) != ok {
			t.Errorf("%q: %v", v, err)
		}
	}
}

func TestPasskeyPolicyClassifiesFromEverySignal(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	parse := func(notes string) (Bead, NeedsMeQuestion) {
		q, ok := parseNeedsMeQuestion(notes)
		if !ok {
			t.Fatalf("does not parse: %q", notes)
		}
		return Bead{ID: "task-c", Notes: notes}, q
	}
	for name, tc := range map[string]struct {
		notes string
		high  bool
	}{
		"ordinary":                {"QUESTION: Ship?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 4 — main", false},
		"no class at all":         {"QUESTION: Ship?\nOPTIONS:\n1. Yes\n2. No", true},
		"class 8 line":            {"QUESTION: Ship?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 8 — prod", true},
		"critical in question":    {"QUESTION: CRITICAL: Ship?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 4 — main", true},
		"active class note above": {"CLASS: 9 — settings\nQUESTION: Ship?\nOPTIONS:\n1. Yes\n2. No", true},
	} {
		b, q := parse(tc.notes)
		if got := questionIsHigh(b, q); got != tc.high {
			t.Errorf("%s: high = %v, want %v", name, got, tc.high)
		}
	}
	p := ApprovalPrompt{Hash: "h", Options: []PromptOption{{Number: 1, Label: "Yes"}, {Number: 2, Label: "No"}}}
	if promptChoiceIsHigh(p, "1") {
		t.Error("an ordinary prompt answer is high")
	}
	p.Countdown = "auto-approves in 30s"
	if !promptChoiceIsHigh(p, "1") {
		t.Error("a countdown prompt is not high")
	}
	if !promptChoiceIsHigh(ApprovalPrompt{Options: p.Options}, "x") {
		t.Error("an unknown choice is not high")
	}
	if !autonomyChangeIsHigh(8, "1h") || !autonomyChangeIsHigh(3, "1h") || autonomyChangeIsHigh(7, "") {
		t.Error("autonomy classification")
	}
}

// A value a live reload did not validate reads as "all", never as the
// looser default.
func TestPasskeyPolicyUnknownValueReadsAsAll(t *testing.T) {
	f := newWebAuthnTapFixture(t)
	for v, every := range map[string]bool{"": false, "critical": false, "session": false, "all": true, "All": true, "crtical": true, "sesion": true} {
		s, _ := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true, Devices: []string{"iphone181"}}, f.env(), nil)
		s.cfg.PasskeyPerDecision = v
		s.fullCfg.Tap.PasskeyPerDecision = v
		if got := s.passkeyEveryDecision(); got != every {
			t.Errorf("%q: every = %v, want %v", v, got, every)
		}
	}
}

// Under "session", the unlocked session is the only passkey asked for: every
// kind that "critical" keeps behind a fresh assertion goes through on the
// session alone. A --require-passkey card still needs its own assertion, a
// supplied assertion is still verified, and a locked session is refused.
func TestSessionPasskeySessionPolicy(t *testing.T) {
	f := newWebAuthnTapFixture(t)
	s, _ := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true, PasskeyPerDecision: "session", Devices: []string{"iphone181"}}, f.env(), nil)
	if s.passkeyEveryDecision() || s.passkeyMode() != passkeyPerDecisionSession {
		t.Fatalf("mode = %q", s.passkeyMode())
	}
	if s.selfHostNeedsAssertion(tapIdentity{SelfHost: true}, true) {
		t.Fatal("session mode needs an assertion for a high decision")
	}
	if !s.selfHostMustVerify(tapIdentity{SelfHost: true}, func() bool { return false }, true) {
		t.Fatal("session mode skips verifying a supplied assertion")
	}
	distillOn := true
	s.fullCfg.Distill.Enabled = &distillOn
	va := newVirtualAuthenticator(t, coseAlgES256)
	enrollPasskeyViaHTTP(t, s, va, "Desk-Key")
	cookie := loginPasskeyViaHTTP(t, s, va, 1)
	form := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Origin": {testWebAuthnOrigin}, "Sec-Fetch-Site": {"same-origin"}, "Sec-Fetch-Dest": {"document"}}
	post := func(path string, v url.Values) int {
		t.Helper()
		return doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+path, strings.NewReader(v.Encode()), form, testWebAuthnSelfAddr, cookie).Code
	}
	setBead := func(b Bead) { f.mu.Lock(); f.bead = b; f.mu.Unlock() }

	// 1. A standing prompt grant (class 9) goes through on the session.
	tok2, _, _ := mintTapToken(s.secret, "task-1", f.prompt.Hash, "2", s.now())
	conf := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/tap/"+tok2, nil, nil, testWebAuthnSelfAddr, cookie)
	if strings.Contains(conf.Body.String(), `data-webauthn-approval="tap"`) {
		t.Fatal("the standing grant's confirm page asks for a passkey under session")
	}
	if code := post("/tap/"+tok2, url.Values{}); code != http.StatusOK || !f.answered() {
		t.Fatalf("standing grant with the session only = %d answered=%v", code, f.answered())
	}

	// 2. CRITICAL and class 8/9 questions go through; a bogus supplied
	// assertion is still refused.
	question := func(id, notes string) string {
		setBead(Bead{ID: id, Status: StatusNeedsMe, Notes: notes})
		q, ok := parseNeedsMeQuestion(notes)
		if !ok {
			t.Fatalf("%s does not parse", id)
		}
		tok, _, err := mintTapTokenKind(s.secret, tapKindQuestion, id, q.Hash, "1", s.now())
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	tok := question("task-bogus", "QUESTION: CRITICAL: Drop it?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 9 — data")
	if code := post("/tap/"+tok, url.Values{"webauthn_challenge_id": {"bogus"}, "webauthn_assertion": {"{}"}}); code != http.StatusForbidden {
		t.Fatalf("bogus assertion under session = %d, want 403", code)
	}
	for name, notes := range map[string]string{
		"critical": "QUESTION: CRITICAL: Drop the table?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 4 — data",
		"class 8":  "QUESTION: Rotate the root key?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 8 — credentials",
		"class 9":  "QUESTION: Change the policy?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 9 — settings",
	} {
		tok := question("task-"+strings.ReplaceAll(name, " ", ""), notes)
		if code := post("/tap/"+tok, url.Values{}); code != http.StatusOK {
			t.Errorf("%s question with the session only = %d, want 200", name, code)
		}
	}

	// 3. A --require-passkey card still demands its own assertion.
	in, err := parseQuestionCardInput([]byte(`{"question":"Which sample?","options":[{"label":"Red"},{"label":"Blue"}],"class":2,"require_passkey":true}`))
	if err != nil {
		t.Fatal(err)
	}
	card, note, err := buildQuestionCard(s.fullCfg, "task-card", in, "", "", "", s.now())
	if err != nil {
		t.Fatal(err)
	}
	setBead(Bead{ID: "task-card", Status: StatusNeedsMe, Notes: note})
	ctok, _, err := mintTapTokenKind(s.secret, tapKindQuestion, "task-card", card.Hash, "1", s.now())
	if err != nil {
		t.Fatal(err)
	}
	if code := post("/tap/"+ctok, url.Values{}); code != http.StatusForbidden {
		t.Fatalf("require-passkey card without assertion under session = %d, want 403", code)
	}

	// 4. A class 9 plan and a class 9 distill proposal go through.
	setBead(Bead{ID: "task-hp", Status: StatusNeedsMe})
	plan := Plan{Bead: "task-hp", Steps: []Step{{Op: "github.pr.merge", Target: "github:acme/app#1", Pre: map[string]string{"head_sha": strings.Repeat("a", 40)}, Class: 9}}}
	digest, err := plan.digest()
	if err != nil {
		t.Fatal(err)
	}
	if err := storePlan(plan, digest); err != nil {
		t.Fatal(err)
	}
	if err := appendPlanEvent(digest, planEvent{Kind: planChecked, At: s.now(), Class: 9, Pass: false, Why: "exceeds level"}); err != nil {
		t.Fatal(err)
	}
	page := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/plan/"+digest, nil, nil, testWebAuthnSelfAddr, cookie)
	m := regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if m == nil {
		t.Fatalf("plan page: %d", page.Code)
	}
	if code := post("/desk/plan/"+digest, url.Values{"token": {m[1]}}); code != http.StatusOK {
		t.Fatalf("class 9 plan with the session only = %d", code)
	}
	if err := saveDistillStore(DistillStore{Version: distillSchemaVersion, Proposals: []DistillProposal{
		{ID: "dp-bbbbbbbbbbbb", Kind: distillKindMemory, Status: distillStatusPending, Class: 9, Summary: "high", Action: DistillAction{MemoryKey: "k2", MemoryValue: "v2"}},
	}}); err != nil {
		t.Fatal(err)
	}
	page = doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/distill/dp-bbbbbbbbbbbb/dismiss", nil, nil, testWebAuthnSelfAddr, cookie)
	m = regexp.MustCompile(`name="token" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if m == nil {
		t.Fatalf("distill page: %d", page.Code)
	}
	if code := post("/desk/distill/dp-bbbbbbbbbbbb/dismiss", url.Values{"token": {m[1]}, "reason": {"no"}}); code != http.StatusOK {
		t.Fatalf("class 9 proposal with the session only = %d", code)
	}

	// 5. JSON desk mutations: level 8 with a lease, the gated
	// /desk/actions verbs and close.
	jsonHeaders := func() http.Header {
		h := selfHostSameOriginHeaders()
		h.Set("Content-Type", "application/json")
		h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
		return h
	}
	postJSON := func(path string, body any) (int, string) {
		raw, _ := json.Marshal(body)
		rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+path, bytes.NewReader(raw), jsonHeaders(), testWebAuthnSelfAddr, cookie)
		return rec.Code, rec.Body.String()
	}
	setBead(Bead{ID: "task-1", Status: StatusInProgress})
	s.fullCfg.Autonomy.Max = 9
	levelBead := &Bead{ID: "task-1", Status: StatusInProgress}
	s.autonomy = &tapAutonomyEnv{
		env: autonomyEnv{
			cfg:  &s.fullCfg,
			show: func(string) (Bead, error) { return *levelBead, nil },
			setLabel: func(_, label string, add bool) error {
				if add {
					levelBead.Labels = append(levelBead.Labels, label)
				}
				return nil
			},
			note:  func(string, string) error { return nil },
			agent: func(_, _ string) (*Agent, error) { return nil, nil },
			now:   s.now,
		},
		notifyCoordinator: func(Config, Bead, int, int, int, string, time.Time) (bool, string, error) { return true, "", nil },
	}
	if code, body := postJSON("/desk/autonomy/assertion/options", map[string]any{"bead": "task-1", "action": "set", "level": 8, "lease_duration": "1h"}); code != http.StatusOK || !strings.Contains(body, `"needs_passkey":false`) {
		t.Fatalf("autonomy L8 options under session = %d %s", code, body)
	}
	if code, body := postJSON("/desk/autonomy", map[string]any{"bead": "task-1", "action": "set", "level": 8, "lease_duration": "1h"}); code != http.StatusOK {
		t.Fatalf("autonomy L8 lease with the session only = %d %s", code, body)
	}
	for _, req := range []map[string]any{
		{"verb": "MERGE", "target": "task-1", "key": "k-merge"},
		{"verb": "SET_LEVEL", "args": map[string]string{"level": "3"}, "key": "k-lvl"},
		{"verb": "AUTONOMY_OFF", "key": "k-off"},
		{"verb": "AUTONOMY_ON", "key": "k-on"},
	} {
		if code, body := postJSON("/desk/actions/assertion/options", req); code != http.StatusOK || !strings.Contains(body, `"needs_passkey":false`) {
			t.Errorf("%s options under session = %d %s", req["verb"], code, body)
		}
		want := http.StatusOK
		if req["verb"] == "MERGE" {
			want = http.StatusAccepted // queued as a job
		}
		if code, body := postJSON("/desk/actions", req); code != want {
			t.Errorf("%s with the session only = %d %s, want %d", req["verb"], code, body, want)
		}
	}
	closed := ""
	s.deskClose = &tapCloseEnv{
		env: closeEnv{
			show: func(id string) (Bead, error) {
				if id != "task-1" || closed != "" {
					return Bead{ID: id, Status: StatusClosed}, nil
				}
				return Bead{ID: id, Status: StatusInProgress}, nil
			},
			closeWithBy: func(id, reason, by string, _ bool) error { closed = reason; return nil },
			note:        func(string, string) error { return nil },
		},
		readInbox:    func() ([]InboxItem, error) { return nil, nil },
		archiveInbox: func([]string) (int, error) { return 0, nil },
		clearSnooze:  func(string) error { return nil },
	}
	if code, _ := postJSON("/desk/close", map[string]any{"bead": "task-1", "reason": "done", "webauthn_challenge_id": "bogus", "webauthn_assertion": map[string]any{}}); code != http.StatusForbidden && code != http.StatusBadRequest {
		t.Fatalf("close with a bogus assertion under session = %d, want refused", code)
	}
	if code, body := postJSON("/desk/close/assertion/options", map[string]any{"bead": "task-1", "reason": "done"}); code != http.StatusOK || !strings.Contains(body, `"needs_passkey":false`) {
		t.Fatalf("close options under session = %d %s", code, body)
	}
	if code, body := postJSON("/desk/close", map[string]any{"bead": "task-1", "reason": "done"}); code != http.StatusOK || closed != "done" {
		t.Fatalf("close with the session only = %d %s closed=%q", code, body, closed)
	}

	// 6. A locked session is refused.
	logout := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/logout", strings.NewReader("{}"), jsonHeaders(), testWebAuthnSelfAddr, cookie)
	if logout.Code >= 300 {
		t.Fatalf("logout = %d", logout.Code)
	}
	closed = ""
	if code, _ := postJSON("/desk/close", map[string]any{"bead": "task-1", "reason": "again"}); (code != http.StatusUnauthorized && code != http.StatusForbidden) || closed != "" {
		t.Fatalf("locked session close = %d closed=%q, want refused", code, closed)
	}
	tok = question("task-q2", "QUESTION: CRITICAL: Ship later?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 9 — main")
	if code := post("/tap/"+tok, url.Values{}); code == http.StatusOK {
		t.Fatalf("locked session answered a question: %d", code)
	}
}
