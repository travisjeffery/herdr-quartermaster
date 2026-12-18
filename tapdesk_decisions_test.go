package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// newDecisionDeskServer is a desk with one needs_me question open on
// backend-ab12, whose worker is idle.
func newDecisionDeskServer(t *testing.T) (*tapServer, *fakeQuestion, *time.Time) {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	f := newFakeQuestion("idle")
	f.bead.Title = "Roll out the change"
	cfg := Config{}
	cfg.Tap.Enabled = true
	cfg.Tap.Devices = []string{"iphone181"}
	penv := f.env()
	penv.cfg = cfg
	s, err := newTapServerWithConfig(cfg, penv, &tapInboxEnv{
		active:          func() ([]Bead, error) { return []Bead{f.bead}, nil },
		agents:          func() ([]Agent, error) { return []Agent{*f.agent}, nil },
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.base = tapGuardName
	s.boundIP = net.ParseIP(tapTestIP)
	s.whois = func(string) (tapIdentity, error) {
		return tapIdentity{Device: "iphone181", User: "operator@example.com", NodeID: "n-phone-1", NodeName: "iphone181.example-tailnet.ts.net", NodeKey: "nodekey:phone-1"}, nil
	}
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	return s, f, &now
}

func deskSnapshotOf(t *testing.T, s *tapServer, path string) (inboxSnapshot, string, string) {
	t.Helper()
	rec := doDeskReq(s, http.MethodGet, tapGuardName+path, nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	return snap, rec.Header().Get("ETag"), rec.Body.String()
}

func openQuestionAction(t *testing.T, snap inboxSnapshot) CatchupAction {
	t.Helper()
	if snap.Catchup != nil {
		for _, a := range snap.Catchup.Actions {
			if a.Task == "backend-ab12" {
				return a
			}
		}
	}
	t.Fatalf("no action for backend-ab12 in %+v", snap.Catchup)
	return CatchupAction{}
}

func TestDeskSnapshotWithoutLinksKeepsItsETag(t *testing.T) {
	s, _, now := newDecisionDeskServer(t)

	snap, etag, body := deskSnapshotOf(t, s, "/desk.json?links=0")
	if strings.Contains(body, "/tap/") {
		t.Fatalf("the desk page's snapshot carries a signed link: %s", body)
	}
	a := openQuestionAction(t, snap)
	q, _ := parseNeedsMeQuestion(questionNotes)
	if a.ID != legacyDecisionID(decisionLineage(), "question", "backend-ab12", q.Hash) || a.Hash != q.Hash || a.Subject != q.Hash {
		t.Fatalf("question action identity = id %q hash %q subject %q", a.ID, a.Hash, a.Subject)
	}
	if len(a.Choices) != 2 || !a.Choices[0].Linkable || a.Choices[0].Path != "" || !a.FreeText || a.FreeTextPath != "" || !a.Expires.IsZero() {
		t.Fatalf("question action without links = %+v", a)
	}

	// Rebuilt a second later, nothing changed: the same ETag, and a 304.
	*now = now.Add(time.Second)
	s.invalidateInboxCache()
	_, again, _ := deskSnapshotOf(t, s, "/desk.json?links=0")
	if again != etag || etag == "" {
		t.Fatalf("ETag changed across a rebuild with an open decision: %s then %s", etag, again)
	}
	s.invalidateInboxCache()
	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json?links=0", nil, http.Header{"If-None-Match": {etag}}, tapPhoneAddr)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional GET = %d", rec.Code)
	}

	// The snapshot with links still has them, and still differs per mint.
	linked, linkedTag, linkedBody := deskSnapshotOf(t, s, "/desk.json")
	if !strings.Contains(linkedBody, "/tap/") || openQuestionAction(t, linked).Choices[0].Path == "" || linkedTag == etag {
		t.Fatalf("the snapshot with links lost them: %s", linkedBody)
	}
	if _, _, inbox := deskSnapshotOf(t, s, "/inbox.json?links=0"); !strings.Contains(inbox, "/tap/") {
		t.Fatal("/inbox.json dropped its links")
	}
}

func TestDeskDecisionLinkMintsOneAnswerFromTheLiveDecision(t *testing.T) {
	s, f, _ := newDecisionDeskServer(t)
	snap, _, _ := deskSnapshotOf(t, s, "/desk.json?links=0")
	id := openQuestionAction(t, snap).ID
	q, _ := parseNeedsMeQuestion(questionNotes)

	good := func() http.Header {
		return tapGuardHeaders(
			"Origin", tapGuardName,
			"Content-Type", "application/json",
			tapDeskCSRFHeader, tapDeskCSRFValue,
			"Sec-Fetch-Site", "same-origin",
			"Sec-Fetch-Dest", "empty",
		)
	}
	post := func(id, body string, h http.Header) (int, map[string]any) {
		t.Helper()
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/decisions/"+id+"/link", bytes.NewReader([]byte(body)), h, tapPhoneAddr)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	for _, tc := range []struct {
		name string
		id   string
		body string
		h    http.Header
		want int
	}{
		{"cross-origin", id, `{"choice":"2"}`, tapGuardHeaders("Origin", "https://evil.example", "Content-Type", "application/json", tapDeskCSRFHeader, tapDeskCSRFValue), http.StatusForbidden},
		{"no CSRF header", id, `{"choice":"2"}`, tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json"), http.StatusForbidden},
		{"form body", id, `choice=2`, tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/x-www-form-urlencoded", tapDeskCSRFHeader, tapDeskCSRFValue), http.StatusUnsupportedMediaType},
		{"unknown field", id, `{"choice":"2","path":"/tap/x"}`, good(), http.StatusBadRequest},
		{"no choice", id, `{}`, good(), http.StatusBadRequest},
		{"unknown decision", "dec-000000000000", `{"choice":"2"}`, good(), http.StatusNotFound},
		{"malformed ID", "dec-xyz", `{"choice":"2"}`, good(), http.StatusNotFound},
		{"not an option", id, `{"choice":"9"}`, good(), http.StatusBadRequest},
		{"not a number", id, `{"choice":"approve"}`, good(), http.StatusBadRequest},
	} {
		if code, out := post(tc.id, tc.body, tc.h); code != tc.want {
			t.Errorf("%s: %d %v, want %d", tc.name, code, out, tc.want)
		}
	}
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/decisions/"+id+"/link", nil, nil, tapPhoneAddr); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d", rec.Code)
	}

	// The chosen answer, exactly.
	code, out := post(id, `{"choice":"2"}`, good())
	path, _ := out["path"].(string)
	if code != http.StatusOK || !strings.HasPrefix(path, "/tap/") {
		t.Fatalf("mint = %d %v", code, out)
	}
	claims, err := parseTapToken(s.secret, strings.TrimPrefix(path, "/tap/"), s.now())
	if err != nil || claims.Kind != tapKindQuestion || claims.Bead != "backend-ab12" || claims.Hash != q.Hash || claims.Choice != "2" {
		t.Fatalf("minted claims = %+v, %v", claims, err)
	}
	if code, out := post(id, `{"choice":"text"}`, good()); code != http.StatusOK || !strings.HasPrefix(out["path"].(string), "/tap/") {
		t.Fatalf("free text mint = %d %v", code, out)
	}
	if len(f.notes) != 0 || f.bead.Status != StatusNeedsMe {
		t.Fatalf("minting answered something: %q %s", f.notes, f.bead.Status)
	}

	// The snapshot still lists it, but the live question was answered.
	f.bead.Status = StatusInProgress
	if code, out := post(id, `{"choice":"2"}`, good()); code != http.StatusConflict {
		t.Fatalf("mint for an answered question = %d %v", code, out)
	}
	// And once the snapshot is rebuilt, the decision is gone.
	s.invalidateInboxCache()
	if code, out := post(id, `{"choice":"2"}`, good()); code != http.StatusNotFound {
		t.Fatalf("mint for a decision no longer open = %d %v", code, out)
	}
	// A changed question has a new ID; the old one mints nothing.
	f.bead.Status = StatusNeedsMe
	f.bead.Notes = strings.Replace(questionNotes, "Ship to all regions", "Ship to every region", 1)
	s.invalidateInboxCache()
	if code, out := post(id, `{"choice":"2"}`, good()); code != http.StatusNotFound {
		t.Fatalf("mint for an edited question = %d %v", code, out)
	}
}

// Every list that can carry a signed link loses it in the viewer's copy,
// parked questions included, and the shared snapshot keeps its own.
func TestStripSignedAnswerLinksCoversEveryListWithoutWritingThrough(t *testing.T) {
	exp := time.Now()
	q := inboxQuestion{Bead: "t-a", Options: []inboxQuestionOption{{Number: 1, Path: "/tap/x1", URL: "https://h/tap/x1"}}, FreeText: &inboxFreeTextLink{Path: "/tap/xt", URL: "https://h/tap/xt"}, Expires: &exp}
	base := inboxSnapshot{
		Prompts:         []inboxPrompt{{Bead: "t-p", Expires: exp, Options: []inboxPromptOption{{Number: 1, Path: "/tap/p1", URL: "https://h/tap/p1"}}}},
		Questions:       []inboxQuestion{q},
		ParkedQuestions: []inboxQuestion{q},
		Catchup: &Catchup{Actions: []CatchupAction{
			{ID: "dec-aaaaaaaaaaaa", Task: "t-a", Kind: "decide", Path: "/tap/xt", FreeTextPath: "/tap/xt", Expires: exp, Choices: []CatchupChoice{{Number: "1", Path: "/tap/x1"}}},
			{ID: "dec-bbbbbbbbbbbb", Task: "t-b", Kind: "plan", Path: "/desk/plan/abc"},
		}},
	}
	before, _ := json.Marshal(base)
	view := base
	stripSignedAnswerLinks(&view)
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), "/tap/") {
		t.Fatalf("a signed link survived: %s", raw)
	}
	if !strings.Contains(string(raw), "/desk/plan/abc") {
		t.Fatalf("an unsigned answer route was dropped: %s", raw)
	}
	if after, _ := json.Marshal(base); string(after) != string(before) {
		t.Fatalf("stripping wrote through to the shared snapshot:\n%s\n%s", before, after)
	}
}
