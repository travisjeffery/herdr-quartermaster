package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testLocateLineage = "inst-local-00000000000000a1"

// questionLocator is the legacy decision id GET /v1/decisions reports for
// bead id's live question in f.
func questionLocator(t *testing.T, f *fakeBoard, id string) string {
	t.Helper()
	for _, b := range f.beads {
		if b.ID == id {
			q, ok := parseTappableNeedsMeQuestion(b.Notes)
			if !ok {
				t.Fatalf("%s has no live question", id)
			}
			return legacyDecisionID(testLocateLineage, "question", id, q.Hash)
		}
	}
	t.Fatalf("no bead %s", id)
	return ""
}

func liveQuestionHash(t *testing.T, f *fakeBoard, id string) string {
	t.Helper()
	for _, b := range f.beads {
		if b.ID == id {
			q, ok := parseTappableNeedsMeQuestion(b.Notes)
			if !ok {
				t.Fatalf("%s has no live question", id)
			}
			return q.Hash
		}
	}
	t.Fatalf("no bead %s", id)
	return ""
}

func editBead(f *fakeBoard, id string, do func(*Bead)) {
	for i := range f.beads {
		if f.beads[i].ID == id {
			do(&f.beads[i])
		}
	}
}

// openLocated is `board --decision` over f, interactive, at t0.
func openLocated(t *testing.T, f *fakeBoard, sn *SnoozeState, locator string) (*board, error) {
	t.Helper()
	env := wireExtendedFakeEnv(f, f.env(), sn)
	return openDecisionBoard(Config{Repo: "/r"}, env, locator, true, func() (string, error) { return testLocateLineage, nil }, func() time.Time { return t0 })
}

// assertInert fails when opening or navigating did anything but move the
// cursor: a write, an answer view, a picked option, a pending answer or a
// question asked.
func assertInert(t *testing.T, f *fakeBoard, m *board) {
	t.Helper()
	if len(f.calls) != 0 {
		t.Fatalf("locating wrote: %v", f.calls)
	}
	if m == nil {
		return
	}
	if m.ans != nil || m.ask != nil || m.pendingOpt != 0 || m.pendingOptBead != "" || len(m.pendingAnswers) != 0 || m.handoff != nil || m.quit {
		t.Fatalf("locating selected or opened something: ans=%+v ask=%+v pendingOpt=%d/%s pending=%v", m.ans, m.ask, m.pendingOpt, m.pendingOptBead, m.pendingAnswers)
	}
}

func TestDecisionLocatorRefusesBeforeReadingAnything(t *testing.T) {
	f := queueFixtureFleet()
	valid := questionLocator(t, f, "bk-decide")
	cases := []struct {
		name        string
		locator     string
		interactive bool
		want        string
	}{
		{"empty", "", true, "opaque dec-<12 hex> id"},
		{"bead id", "bk-decide", true, "opaque dec-<12 hex> id"},
		{"upper case", strings.ToUpper(valid), true, "opaque dec-<12 hex> id"},
		{"too long", valid + "0", true, "opaque dec-<12 hex> id"},
		{"trailing newline", valid + "\n", true, "opaque dec-<12 hex> id"},
		{"tap path", "/tap/" + valid, true, "opaque dec-<12 hex> id"},
		{"headless", valid, false, "interactive terminal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			read := 0
			tripped := func(what string) { read++; t.Errorf("read %s before refusing", what) }
			env := boardEnv{
				beads:   func() ([]Bead, error) { tripped("beads"); return nil, nil },
				agents:  func() ([]Agent, error) { tripped("agents"); return nil, nil },
				local:   func() (TickerState, []InboxItem) { tripped("local"); return TickerState{}, nil },
				snoozes: func() SnoozeState { tripped("snoozes"); return SnoozeState{} },
			}
			m, err := openDecisionBoard(Config{}, env, tc.locator, tc.interactive, func() (string, error) {
				tripped("lineage")
				return testLocateLineage, nil
			}, func() time.Time { return t0 })
			if err == nil || m != nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing opened") {
				t.Fatalf("openDecisionBoard(%q, interactive=%v) = %v, %v; want refusal mentioning %q", tc.locator, tc.interactive, m, err, tc.want)
			}
			if read != 0 {
				t.Fatalf("%d reads before refusing", read)
			}
		})
	}
	if m, err := liveDecisionBoard(Config{}, Herdr{}, ""); m != nil || err != nil {
		t.Fatalf("no locator must leave the board unchanged, got %v, %v", m, err)
	}
}

func TestDecisionLocatorOpensNumberedQuestionWithNothingSelected(t *testing.T) {
	f := queueFixtureFleet()
	locator := questionLocator(t, f, "bk-decide")
	hash := liveQuestionHash(t, f, "bk-decide")
	if strings.Contains(locator, "bk-decide") || strings.Contains(locator, hash) {
		t.Fatalf("locator %q carries the bead or the hash", locator)
	}

	m, err := openLocated(t, f, nil, locator)
	if err != nil {
		t.Fatal(err)
	}
	if m.view != viewQueue || !m.queueHome || queueSelID(m) != "bk-decide" {
		t.Fatalf("view=%v home=%v sel=%s, want the queue on bk-decide", m.view, m.queueHome, queueSelID(m))
	}
	if top := m.queue[0].row.bead.ID; top == "bk-decide" {
		t.Fatalf("fixture should put a more urgent item first, got %s", top)
	}
	if m.located == nil || m.located.bead != "bk-decide" || m.located.hash != hash {
		t.Fatalf("located = %+v", m.located)
	}
	if !strings.Contains(m.status, "located for review only; nothing is selected or sent") {
		t.Fatalf("status = %q", m.status)
	}
	assertInert(t, f, m)
	// The wide split preview shows the question itself, read from the bead.
	if out := renderBoard(m, 150, 40); !strings.Contains(out, "close it?") {
		t.Fatalf("wide queue preview does not show the located question:\n%s", out)
	}
	assertInert(t, f, m)

	// Picking is the board's own two-step confirm; cancelling changes nothing.
	press(t, m, "1")
	if m.ask == nil || m.pendingOptBead != "bk-decide" || m.pendingOpt != 1 {
		t.Fatalf("1 should ask to confirm option 1 on bk-decide: ask=%+v pending=%d/%s", m.ask, m.pendingOpt, m.pendingOptBead)
	}
	press(t, m, "n")
	if len(f.calls) != 0 || m.pendingOpt != 0 || m.located == nil {
		t.Fatalf("cancel wrote or dropped the pin: calls=%v pending=%d located=%+v", f.calls, m.pendingOpt, m.located)
	}

	// Confirming answers the question as it reads now, through the usual path.
	press(t, m, "2", "y")
	want := fmt.Sprintf("answer-needs-me bk-decide choice=2 text=\"\" expect=%s", hash)
	if !slices.Equal(f.calls, []string{want}) {
		t.Fatalf("calls = %v, want [%s]", f.calls, want)
	}
	if m.located != nil || strings.Contains(m.status, "no longer located") {
		t.Fatalf("an answer from this board should drop the pin quietly: located=%+v status=%q", m.located, m.status)
	}
}

func TestDecisionLocatorOpensFreeTextQuestion(t *testing.T) {
	f := queueFixtureFleet()
	locator := questionLocator(t, f, "bk-free")
	hash := liveQuestionHash(t, f, "bk-free")

	m, err := openLocated(t, f, nil, locator)
	if err != nil {
		t.Fatal(err)
	}
	if queueSelID(m) != "bk-free" {
		t.Fatalf("sel = %s, want bk-free", queueSelID(m))
	}
	assertInert(t, f, m)

	// A digit on a free-text question picks nothing.
	press(t, m, "1")
	assertInert(t, f, m)

	// Typed text is entered here and confirmed here; Esc abandons it.
	press(t, m, "t")
	typeText(t, m, "Ops Console")
	press(t, m, "\x1b")
	assertInert(t, f, m)

	press(t, m, "t")
	typeText(t, m, "Ops Console")
	press(t, m, "\r")
	if m.ask == nil || !strings.Contains(m.ask.prompt, "custom text") || len(f.calls) != 0 {
		t.Fatalf("free text should ask to confirm before sending: ask=%+v calls=%v", m.ask, f.calls)
	}
	press(t, m, "y")
	want := fmt.Sprintf("answer-needs-me bk-free choice=%s text=%q expect=%s", tapChoiceFreeText, "Ops Console", hash)
	if !slices.Equal(f.calls, []string{want}) {
		t.Fatalf("calls = %v, want [%s]", f.calls, want)
	}
}

func TestDecisionLocatorRefusesWhatItDoesNotNameExactly(t *testing.T) {
	type setup func(t *testing.T, f *fakeBoard) string
	fromNotes := func(id string) setup {
		return func(t *testing.T, f *fakeBoard) string { return questionLocator(t, f, id) }
	}
	cases := []struct {
		name string
		loc  setup
		edit func(f *fakeBoard)
		want string
	}{
		{
			name: "unknown",
			loc:  func(*testing.T, *fakeBoard) string { return "dec-0123456789ab" },
			want: "not pending as linked",
		},
		{
			name: "another installation",
			loc: func(t *testing.T, f *fakeBoard) string {
				return legacyDecisionID("inst-local-00000000000000b2", "question", "bk-decide", liveQuestionHash(t, f, "bk-decide"))
			},
			want: "not pending as linked",
		},
		{
			name: "edited question",
			loc:  fromNotes("bk-decide"),
			edit: func(f *fakeBoard) {
				editBead(f, "bk-decide", func(b *Bead) { b.Notes = strings.Replace(b.Notes, "close it?", "close it now?", 1) })
			},
			want: "not pending as linked",
		},
		{
			name: "options changed",
			loc:  fromNotes("bk-decide"),
			edit: func(f *fakeBoard) {
				editBead(f, "bk-decide", func(b *Bead) { b.Notes = strings.Replace(b.Notes, "2. Keep PR open", "2. Keep PR open and rebase", 1) })
			},
			want: "not pending as linked",
		},
		{
			name: "answered",
			loc:  fromNotes("bk-decide"),
			edit: func(f *fakeBoard) {
				editBead(f, "bk-decide", func(b *Bead) {
					b.Status = StatusInProgress
					b.Notes += "\nNEEDS_ME ANSWERED: 1 Close PR and bead by TJ via board"
				})
			},
			want: "not pending as linked",
		},
		{
			name: "back in progress without a note",
			loc:  fromNotes("bk-decide"),
			edit: func(f *fakeBoard) {
				editBead(f, "bk-decide", func(b *Bead) { b.Status = StatusInProgress })
			},
			want: "not pending as linked",
		},
		{
			name: "worker working again",
			loc:  fromNotes("bk-decide"),
			edit: func(f *fakeBoard) {
				f.agents = append(f.agents, Agent{Name: "bk-decide", Kind: "pi", Status: "working", PaneID: "w1:p9"})
			},
			want: "working again",
		},
		{
			name: "question and approval prompt on one bead",
			loc: func(t *testing.T, f *fakeBoard) string {
				editBead(f, "bk-prompt", func(b *Bead) {
					b.Status = StatusNeedsMe
					b.Notes = "QUESTION: Rotate the key? Recommendation: 1 — due.\nOPTIONS:\n1. Rotate\n2. Wait\nCLASS: 3 — routine"
				})
				return questionLocator(t, f, "bk-prompt")
			},
			want: "approval prompt",
		},
		{
			name: "approval prompt locator",
			loc: func(t *testing.T, f *fakeBoard) string {
				return legacyDecisionID(testLocateLineage, "approval_prompt", "bk-prompt", f.prompts["bk-prompt"].Hash)
			},
			want: "not pending as linked",
		},
		{
			name: "RUN command asked after the question",
			loc:  fromNotes("bk-decide"),
			edit: func(f *fakeBoard) {
				editBead(f, "bk-decide", func(b *Bead) { b.Notes += "\nRUN: gh pr close 40\nwhy: needs your token" })
			},
			want: "nothing opened",
		},
		{
			name: "RUN command paired with the question",
			loc:  fromNotes("bk-decide"),
			edit: func(f *fakeBoard) {
				editBead(f, "bk-decide", func(b *Bead) { b.Notes = "RUN: gh auth refresh\n" + b.Notes })
			},
			want: "RUN: command is pending",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := queueFixtureFleet()
			locator := tc.loc(t, f)
			if tc.edit != nil {
				tc.edit(f)
			}
			m, err := openLocated(t, f, nil, locator)
			if err == nil || m != nil {
				t.Fatalf("opened %v; want a refusal", m)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing opened") {
				t.Fatalf("err = %v, want it to mention %q and nothing opened", err, tc.want)
			}
			assertInert(t, f, nil)
		})
	}
}

// An identical question asked again after an answer has the same content
// hash, so its locator names the live re-ask. That is still only navigation:
// nothing is selected, and answering uses the board's own confirm.
func TestDecisionLocatorIdenticalReaskIsNavigationOnly(t *testing.T) {
	f := queueFixtureFleet()
	locator := questionLocator(t, f, "bk-decide")
	editBead(f, "bk-decide", func(b *Bead) {
		q := b.Notes
		b.Notes = q + "\nNEEDS_ME ANSWERED: 2 Keep PR open by TJ via board\nfollow-up: the PR picked up a new commit\n" + q
	})
	m, err := openLocated(t, f, nil, locator)
	if err != nil {
		t.Fatal(err)
	}
	if queueSelID(m) != "bk-decide" {
		t.Fatalf("sel = %s", queueSelID(m))
	}
	assertInert(t, f, m)
}

func TestDecisionLocatorShowsASnoozedQuestion(t *testing.T) {
	f := queueFixtureFleet()
	sn := &SnoozeState{Version: 1, Beads: map[string]SnoozeEntry{
		"bk-snoozed": {Until: t0.Add(4 * time.Hour), CreatedAt: t0.Add(-time.Hour)},
	}}
	m, err := openLocated(t, f, sn, questionLocator(t, f, "bk-snoozed"))
	if err != nil {
		t.Fatal(err)
	}
	if !m.queueShowSnoozed || queueSelID(m) != "bk-snoozed" {
		t.Fatalf("snoozed target not shown: showSnoozed=%v sel=%s", m.queueShowSnoozed, queueSelID(m))
	}
	assertInert(t, f, m)
	if _, still := sn.Beads["bk-snoozed"]; !still {
		t.Fatal("locating cleared the snooze")
	}
}

func TestDecisionLocatorReleasesWhenTheQuestionChanges(t *testing.T) {
	f := queueFixtureFleet()
	m, err := openLocated(t, f, nil, questionLocator(t, f, "bk-decide"))
	if err != nil {
		t.Fatal(err)
	}
	// An unchanged reload keeps it.
	drive(t, m, []cmd{m.loadBeads()})
	if m.located == nil || !strings.Contains(m.status, "located for review only") {
		t.Fatalf("unchanged reload dropped the pin: located=%+v status=%q", m.located, m.status)
	}
	// The worker re-asks with different options: the locator no longer names
	// what the board shows, and the board says so instead of following it.
	editBead(f, "bk-decide", func(b *Bead) { b.Notes = strings.Replace(b.Notes, "2. Keep PR open", "2. Rebase and keep", 1) })
	drive(t, m, []cmd{m.loadBeads()})
	if m.located != nil || !strings.Contains(m.status, "changed or is no longer pending on bk-decide") {
		t.Fatalf("changed question kept the pin: located=%+v status=%q", m.located, m.status)
	}
	assertInert(t, f, m)
}

// The locator is the id GET /v1/decisions already reports for a question, so
// every question it lists from the bead's notes opens on that exact bead. A
// decision that exists only as a structured card is listed but refused. The
// HTTP side gives the host, loopback and a raw locator nothing.
func TestDecisionLocatorMatchesV1AndGrantsNothingOverHTTP(t *testing.T) {
	state := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", state)
	f := queueFixtureFleet()
	f.beads = append(f.beads, Bead{
		ID: "bk-card", Title: "Card-only decision", Status: StatusNeedsMe, Priority: 2, UpdatedAt: t0.Add(-5 * time.Minute),
		Notes: "Waiting on the structured card.",
	})
	if err := os.MkdirAll(tapBeadCardDir("bk-card"), 0o700); err != nil {
		t.Fatal(err)
	}
	card := `{"version":1,"bead":"bk-card","question":"Pick a rollout window?","options":[{"number":1,"label":"Tonight"},{"number":2,"label":"Tomorrow"}]}`
	if err := os.WriteFile(filepath.Join(tapBeadCardDir("bk-card"), "question.json"), []byte(card), 0o600); err != nil {
		t.Fatal(err)
	}
	// The worker at an approval prompt is read over herdr; leave it out here.
	var active []Bead
	for _, b := range f.beads {
		if b.ID != "bk-prompt" && b.ID != "bk-work" {
			active = append(active, b)
		}
	}
	inbox := &tapInboxEnv{
		active: func() ([]Bead, error) { return slices.Clone(active), nil },
		agents: func() ([]Agent, error) { return nil, nil },
	}
	s := newTestV1Server(t, []string{testV1PeerDevice}, inbox)
	s.v1Lineage = testLocateLineage
	s.now = func() time.Time { return t0 }

	decs, err := s.collectV1DecisionsReadOnly(testLocateLineage, t0)
	if err != nil {
		t.Fatal(err)
	}
	var located []string
	for _, d := range decs {
		if d.DecisionKind != "question" {
			continue
		}
		if d.Bead == "bk-card" {
			if m, err := openLocated(t, f, nil, d.DecisionID); err == nil || m != nil || !strings.Contains(err.Error(), "not pending as linked") {
				t.Fatalf("card-only %s opened %v, %v; want a refusal", d.DecisionID, m, err)
			}
			assertInert(t, f, nil)
			located = append(located, "refused:"+d.Bead)
			continue
		}
		m, err := openLocated(t, f, nil, d.DecisionID)
		if err != nil {
			t.Fatalf("%s (%s): %v", d.DecisionID, d.Bead, err)
		}
		if queueSelID(m) != d.Bead {
			t.Fatalf("%s opened on %s, /v1 says %s", d.DecisionID, queueSelID(m), d.Bead)
		}
		assertInert(t, f, m)
		located = append(located, d.Bead)
	}
	slices.Sort(located)
	if want := []string{"bk-crit", "bk-decide", "bk-free", "bk-snoozed", "refused:bk-card"}; !slices.Equal(located, want) {
		t.Fatalf("located %v, want %v", located, want)
	}

	locator := questionLocator(t, f, "bk-decide")
	for _, tc := range []struct{ name, method, path, addr string }{
		{"host /v1 decision", http.MethodGet, "/v1/decisions/" + locator, testV1HostAddr},
		{"loopback /v1 decision", http.MethodGet, "/v1/decisions/" + locator, "127.0.0.1:49152"},
		{"host inbox", http.MethodGet, "/inbox", testV1HostAddr},
		{"host tap with a locator", http.MethodGet, "/tap/" + locator, testV1HostAddr},
		{"peer tap with a locator", http.MethodPost, "/tap/" + locator, testV1PeerAddr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := v1Request(s, tc.method, tc.path, tc.addr, nil)
			if rec.Code == http.StatusOK || rec.Code/100 == 3 {
				t.Fatalf("%s %s from %s = %d, want a refusal", tc.method, tc.path, tc.addr, rec.Code)
			}
			body := rec.Body.String()
			for _, leak := range []string{"bk-decide", "close it?", "Close PR and bead"} {
				if strings.Contains(body, leak) {
					t.Fatalf("refusal leaked %q: %s", leak, body)
				}
			}
		})
	}
	if _, err := os.Stat(tapUsedPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a locator spent or recorded a tap nonce: %v", err)
	}
}
