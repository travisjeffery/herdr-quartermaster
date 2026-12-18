package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// The reply header's time, as the daemon writes it for the model.
func replyClock(at time.Time) string {
	at = at.Local()
	return fmt.Sprintf("%d:%02d", at.Hour(), at.Minute())
}

func wantDeskBadRequest(t *testing.T, what string, err error, contains string) {
	t.Helper()
	var de *DeskDaemonError
	if !errors.As(err, &de) || de.Code != DeskDaemonCodeBadRequest || de.HTTPStatus() != http.StatusBadRequest || !strings.Contains(de.Message, contains) {
		t.Fatalf("%s: err = %v, want bad_request (400) mentioning %q", what, err, contains)
	}
}

// submitDeskReply submits one input and waits until its turn completes.
func submitDeskReply(t *testing.T, client *DeskDaemonClient, in DeskSubmitInput) DeskInputRecord {
	t.Helper()
	if _, _, err := client.Submit(context.Background(), in); err != nil {
		t.Fatalf("submit %s: %v", in.InputID, err)
	}
	return waitDeskInputState(t, client, in.InputID, DeskInputCompleted)
}

func TestDeskReplyResolvesAgainstTimeline(t *testing.T) {
	t0 := time.Date(2026, 3, 4, 14, 32, 0, 0, time.UTC)
	oldReply := "[replying to the desk's message from 14:32 (turn-aaaaaaaaaaaa)]\n> Two things are left:\n\ndo the rollout first"
	events := []DeskUIEvent{
		{Kind: DeskUIEventInputAdmitted, InputID: "web-1", ClientID: "hq-abc", At: t0, Text: "what is left?"},
		{Kind: DeskUIEventTurnStart, TurnID: "turn-aaaaaaaaaaaa", InputID: "web-1", At: t0.Add(time.Second)},
		{Kind: DeskUIEventAssistantTextDelta, TurnID: "turn-aaaaaaaaaaaa", Delta: "Two things"},
		{Kind: DeskUIEventAssistantMessage, TurnID: "turn-aaaaaaaaaaaa", At: t0.Add(2 * time.Second), Text: "[tool call: bash]\nTwo things are left:\n\n1. **rollout** of `api`\n2. the verifier run"},
		{Kind: DeskUIEventInputState, TurnID: "turn-aaaaaaaaaaaa", InputID: "web-1", InputState: DeskInputCompleted},
		{Kind: DeskUIEventTurnEnd, TurnID: "turn-aaaaaaaaaaaa", InputID: "web-1"},
		{Kind: DeskUIEventInputAdmitted, InputID: "handoff-dlg-1-done", ClientID: deskHandoffClientID, At: t0, Text: deskHandoffResultTag + "\nDelegation finished."},
		{Kind: DeskUIEventInputAdmitted, InputID: "web-old", ClientID: "hq-abc", At: t0, Text: oldReply},
		{Kind: DeskUIEventInputAdmitted, InputID: "web-image", ClientID: "hq-abc", At: t0},
		{Kind: DeskUIEventTurnStart, TurnID: "turn-bbbbbbbbbbbb", At: t0.Add(time.Minute)},
		{Kind: DeskUIEventAssistantTextDelta, TurnID: "turn-bbbbbbbbbbbb", Delta: "still "},
		{Kind: DeskUIEventAssistantTextDelta, TurnID: "turn-bbbbbbbbbbbb", Delta: "thinking it through"},
		{Kind: DeskUIEventTurnStart, TurnID: "turn-cccccccccccc", At: t0.Add(2 * time.Minute)},
		{Kind: DeskUIEventTurnStart, TurnID: "turn-dddddddddddd", At: t0},
		{Kind: DeskUIEventAssistantMessage, TurnID: "turn-dddddddddddd", Text: "use Bearer topsecretvalue123456 here"},
	}
	full := "Two things are left:\n\n1. **rollout** of `api`\n2. the verifier run"

	for _, tc := range []struct {
		name  string
		reply DeskReplyTo
		want  DeskReplyRef
	}{
		{"a desk message, whole", DeskReplyTo{TurnID: "turn-aaaaaaaaaaaa"},
			DeskReplyRef{TurnID: "turn-aaaaaaaaaaaa", Who: deskReplyWhoDesk, At: t0.Add(time.Second), Quote: full}},
		{"the selected part", DeskReplyTo{TurnID: "turn-aaaaaaaaaaaa", Quote: "  the verifier run\r\n"},
			DeskReplyRef{TurnID: "turn-aaaaaaaaaaaa", Who: deskReplyWhoDesk, At: t0.Add(time.Second), Quote: "the verifier run"}},
		// Selected from the rendered message: no markup, list numbers gone.
		// The quote is the source's text for those words, not the client's.
		{"a part selected from rendered Markdown", DeskReplyTo{TurnID: "turn-aaaaaaaaaaaa", Quote: "rollout of api"},
			DeskReplyRef{TurnID: "turn-aaaaaaaaaaaa", Who: deskReplyWhoDesk, At: t0.Add(time.Second), Quote: "**rollout** of `api`"}},
		{"a part that is not in the message", DeskReplyTo{TurnID: "turn-aaaaaaaaaaaa", Quote: "ship it without review"},
			DeskReplyRef{TurnID: "turn-aaaaaaaaaaaa", Who: deskReplyWhoDesk, At: t0.Add(time.Second), Quote: full}},
		{"a part with no letters that is not in the message", DeskReplyTo{TurnID: "turn-aaaaaaaaaaaa", Quote: "!!!"},
			DeskReplyRef{TurnID: "turn-aaaaaaaaaaaa", Who: deskReplyWhoDesk, At: t0.Add(time.Second), Quote: full}},
		{"the operator's own message", DeskReplyTo{InputID: "web-1"},
			DeskReplyRef{InputID: "web-1", Who: deskReplyWhoYou, At: t0, Quote: "what is left?"}},
		{"an automated input", DeskReplyTo{InputID: "handoff-dlg-1-done"},
			DeskReplyRef{InputID: "handoff-dlg-1-done", Who: deskReplyWhoSystem, At: t0, Quote: deskHandoffResultTag + "\nDelegation finished."}},
		{"a reply sent with its quote in the text", DeskReplyTo{InputID: "web-old"},
			DeskReplyRef{InputID: "web-old", Who: deskReplyWhoYou, At: t0, Quote: "do the rollout first"}},
		{"a turn still streaming", DeskReplyTo{TurnID: "turn-bbbbbbbbbbbb"},
			DeskReplyRef{TurnID: "turn-bbbbbbbbbbbb", Who: deskReplyWhoDesk, At: t0.Add(time.Minute), Quote: "still thinking it through"}},
		{"the quote stays redacted", DeskReplyTo{TurnID: "turn-dddddddddddd", Quote: "Bearer topsecretvalue123456"},
			DeskReplyRef{TurnID: "turn-dddddddddddd", Who: deskReplyWhoDesk, At: t0, Quote: "[redacted]"}},
	} {
		got, err := resolveDeskReply(events, tc.reply)
		if err != nil || got == nil || *got != tc.want {
			t.Errorf("%s: resolved %+v (%v), want %+v", tc.name, got, err, tc.want)
		}
	}

	for _, tc := range []struct {
		name, contains string
		reply          DeskReplyTo
	}{
		{"an unknown turn", "does not hold", DeskReplyTo{TurnID: "turn-ffffffffffff"}},
		{"an unknown input", "does not hold", DeskReplyTo{InputID: "web-9"}},
		// An input id is not a turn, and a turn id not an input.
		{"an input named as a turn", "does not hold", DeskReplyTo{TurnID: "web-1"}},
		{"a turn named as an input", "does not hold", DeskReplyTo{InputID: "turn-aaaaaaaaaaaa"}},
		{"a turn with nothing said yet", "no text to quote", DeskReplyTo{TurnID: "turn-cccccccccccc"}},
		{"an image-only input", "no text to quote", DeskReplyTo{InputID: "web-image"}},
	} {
		got, err := resolveDeskReply(events, tc.reply)
		if got != nil {
			t.Errorf("%s: resolved %+v, want a refusal", tc.name, got)
		}
		wantDeskBadRequest(t, tc.name, err, tc.contains)
	}

	for _, tc := range []struct {
		name  string
		reply DeskReplyTo
	}{
		{"no id", DeskReplyTo{Quote: "x"}},
		{"both ids", DeskReplyTo{TurnID: "turn-aaaaaaaaaaaa", InputID: "web-1"}},
		{"a malformed id", DeskReplyTo{TurnID: "../turn"}},
		{"an oversized selection", DeskReplyTo{InputID: "web-1", Quote: strings.Repeat("x", deskReplySelectionMaxBytes+1)}},
	} {
		if got, err := validDeskReplyTo(&tc.reply); got != nil || err == nil {
			t.Errorf("%s: validDeskReplyTo = %+v, %v; want a refusal", tc.name, got, err)
		}
	}
	if got, err := validDeskReplyTo(nil); got != nil || err != nil {
		t.Errorf("validDeskReplyTo(nil) = %+v, %v; want no reply", got, err)
	}
}

// A selection made in the rendered message is found by its letters and
// digits, and what is quoted is the stored message's own text: a client
// cannot put words, punctuation or numbers of its own into the quote.
func TestDeskReplyQuoteIsTheSourceText(t *testing.T) {
	for _, tc := range []struct{ name, message, selected, want string }{
		{"a literal part", "Merge is blocked.\nChecks failed.", "Checks failed.", "Checks failed."},
		{"markup the rendering dropped", "Ship **only** the `api` change", "only the api", "**only** the `api`"},
		{"punctuation the client changed", "Do not merge; wait for review.", "Do not merge, wait", "Do not merge; wait"},
		{"a number the client rewrote", "It costs 1.5 hours", "costs 15 hours", "costs 1.5 hours"},
		// The link's address sits between the selected words in the source,
		// so the selection is not found and the whole message is quoted.
		{"a selection across a link's hidden address", "See [the plan](https://example.test/p) first", "the plan first", "See [the plan](https://example.test/p) first"},
		{"non-ASCII words", "Der *Überblick* ist fertig", "Überblick ist", "*Überblick* ist"},
		{"words in another order", "wait for review", "review for wait", "wait for review"},
		{"words that are not there", "wait for review", "merge now", "wait for review"},
		{"no letters or digits", "wait for review", "…!?", "wait for review"},
	} {
		if got := deskReplyQuote(tc.message, tc.selected); got != tc.want {
			t.Errorf("%s: deskReplyQuote(%q, %q) = %q, want %q", tc.name, tc.message, tc.selected, got, tc.want)
		}
	}
}

// The daemon bounds a quote as the Web UI did when it wrote the quote into
// the message (excerpt in web/inbox/desk_chat_model.js).
func TestDeskReplyExcerptBounds(t *testing.T) {
	var lines []string
	for i := range 30 {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	cut := deskReplyExcerpt(strings.Join(lines, "\n"))
	if got := strings.Count(cut, "\n") + 1; got != deskReplyQuoteMaxLines || !strings.HasSuffix(cut, "line 7 …") {
		t.Errorf("long message excerpt = %d lines %q, want %d lines ending in an ellipsis", got, cut, deskReplyQuoteMaxLines)
	}
	words := deskReplyExcerpt(strings.Repeat("word ", 400))
	if n := len([]rune(words)); n > deskReplyQuoteMaxChars+2 || !strings.HasSuffix(words, "word …") {
		t.Errorf("wide message excerpt = %d chars ending %q, want at most %d ending on a whole word", n, words[len(words)-12:], deskReplyQuoteMaxChars+2)
	}
	if got := deskReplyExcerpt(strings.Repeat("é", 700)); len([]rune(got)) != deskReplyQuoteMaxChars+2 || !strings.HasSuffix(got, "é …") {
		t.Errorf("unbroken excerpt = %d chars, want %d and an ellipsis", len([]rune(got)), deskReplyQuoteMaxChars+2)
	}
	for in, want := range map[string]string{
		"short":             "short",
		"a\n\n\n\nb":        "a\n\nb",
		"  a\r\nb\rc  \n\n": "a\nb\nc",
	} {
		if got := deskReplyExcerpt(in); got != want {
			t.Errorf("deskReplyExcerpt(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeskReplyContextForModel(t *testing.T) {
	at := time.Date(2026, 3, 4, 9, 5, 0, 0, time.Local)
	desk := DeskReplyRef{TurnID: "turn-aaaaaaaaaaaa", Who: deskReplyWhoDesk, At: at, Quote: "Two things are left:\n\n1. rollout"}
	wantContext := "[replying to the desk's message from 9:05 (turn-aaaaaaaaaaaa)]\n> Two things are left:\n>\n> 1. rollout"
	if got := desk.context(); got != wantContext {
		t.Errorf("context = %q, want %q", got, wantContext)
	}
	for who, want := range map[string]string{
		deskReplyWhoYou:    "[replying to my message (web-1)]\n> hi",
		deskReplyWhoSystem: "[replying to an automated update (web-1)]\n> hi",
	} {
		if got := (DeskReplyRef{InputID: "web-1", Who: who, Quote: "hi"}).context(); got != want {
			t.Errorf("%s context = %q, want %q", who, got, want)
		}
	}

	rec := DeskInputRecord{Text: "do the rollout first", ReplyTo: &desk}
	if got := rec.modelText(); got != wantContext+"\n\ndo the rollout first" {
		t.Errorf("reply modelText = %q", got)
	}
	if got := (DeskInputRecord{Text: " ", ReplyTo: &desk}).modelText(); got != wantContext {
		t.Errorf("image-only reply modelText = %q, want the context alone", got)
	}
	if got := (DeskInputRecord{Text: " as typed "}).modelText(); got != " as typed " {
		t.Errorf("plain modelText = %q, want the text untouched", got)
	}
}

func TestDeskReplyPayloadHash(t *testing.T) {
	atts := []DeskAttachmentRef{{ID: "att_0123456789abcdef", SHA256: "abc"}}
	if got := deskInputPayloadHashWithReply("hello", nil, nil); got != deskInputPayloadHash("hello") {
		t.Errorf("a text-only input's hash changed: %s", got)
	}
	if got := deskInputPayloadHashWithReply("hello", atts, nil); got != deskInputPayloadHashWithAttachments("hello", atts) {
		t.Errorf("an image input's hash changed: %s", got)
	}
	seen := map[string]string{deskInputPayloadHash("hello"): "no reply"}
	for name, reply := range map[string]DeskReplyTo{
		"a turn":             {TurnID: "turn-a"},
		"another turn":       {TurnID: "turn-b"},
		"an input":           {InputID: "turn-a"},
		"a turn, part of it": {TurnID: "turn-a", Quote: "part"},
		"a turn, other part": {TurnID: "turn-a", Quote: "other"},
	} {
		h := deskInputPayloadHashWithReply("hello", nil, &reply)
		if prev, dup := seen[h]; dup {
			t.Errorf("%s hashes like %s", name, prev)
		}
		seen[h] = name
	}
}

func TestDeskDaemonAdmitsReplyWithQuotedContext(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	ctx := context.Background()

	asked := submitDeskTurn(t, client, "inp-ask", "what is left?")
	if !strings.HasPrefix(asked.TurnID, "turn-") {
		t.Fatalf("first turn id = %q", asked.TurnID)
	}
	if asked.PayloadSHA256 != deskInputPayloadHash("what is left?") || asked.ReplyTo != nil {
		t.Fatalf("plain input = %+v, want the text-only hash and no reply", asked)
	}

	// A reference the timeline does not hold: refused, nothing admitted.
	_, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-dangling", Text: "do the rollout first", ReplyTo: &DeskReplyTo{TurnID: "turn-000000000000"}})
	wantDeskBadRequest(t, "dangling reply", err, "does not hold")
	_, _, err = client.Submit(ctx, DeskSubmitInput{InputID: "inp-dangling", Text: "do the rollout first", ReplyTo: &DeskReplyTo{}})
	wantDeskBadRequest(t, "reply naming nothing", err, "exactly one")
	if _, err := loadDeskInput("inp-dangling"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("refused reply left an input record (%v)", err)
	}

	in := DeskSubmitInput{InputID: "inp-reply", ClientID: "web-1", Text: "do the rollout first", ReplyTo: &DeskReplyTo{TurnID: asked.TurnID}}
	rec, deduped, err := client.Submit(ctx, in)
	if err != nil || deduped {
		t.Fatalf("reply submit = (%+v, %v, %v)", rec, deduped, err)
	}
	if rec.Text != "do the rollout first" || rec.ReplyTo == nil ||
		rec.ReplyTo.TurnID != asked.TurnID || rec.ReplyTo.Who != deskReplyWhoDesk || rec.ReplyTo.Quote != "reply: what is left?" || rec.ReplyTo.At.IsZero() {
		t.Fatalf("reply record = %+v (reply_to %+v), want the typed text and the resolved reference", rec, rec.ReplyTo)
	}
	if rec.PayloadSHA256 == deskInputPayloadHash(in.Text) {
		t.Fatal("the reference is not part of the payload hash")
	}
	waitDeskInputState(t, client, in.InputID, DeskInputCompleted)

	// The model reads the header and quote the page used to write.
	wantPrompt := fmt.Sprintf("[replying to the desk's message from %s (%s)]\n> reply: what is left?\n\ndo the rollout first", replyClock(rec.ReplyTo.At), asked.TurnID)
	prompts := env.promptMessages(t)
	if len(prompts) != 2 || prompts[1] != wantPrompt {
		t.Fatalf("prompts = %q, want the reply as %q", prompts, wantPrompt)
	}

	// The timeline has the typed text and the reference, not the quote in
	// the text.
	snap, err := client.Snapshot(ctx, 500)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(snap.Events, func(ev DeskUIEvent) bool { return ev.Kind == DeskUIEventInputAdmitted && ev.InputID == in.InputID })
	if i < 0 || snap.Events[i].Text != in.Text || snap.Events[i].ReplyTo == nil || *snap.Events[i].ReplyTo != *rec.ReplyTo {
		t.Fatalf("admitted event = %+v, want text %q and reply_to %+v", snap.Events, in.Text, rec.ReplyTo)
	}
	for _, ev := range snap.Events {
		if ev.InputID == in.InputID && ev.Kind != DeskUIEventAssistantMessage && ev.Kind != DeskUIEventAssistantTextDelta &&
			(strings.Contains(ev.Text, "[replying to") || strings.Contains(ev.Notice, "[replying to")) {
			t.Fatalf("%s event carries the expanded prompt: %+v", ev.Kind, ev)
		}
	}

	// An equal retry is the same input; any other reference is a conflict.
	again, deduped, err := client.Submit(ctx, in)
	if err != nil || !deduped || again.State != DeskInputCompleted {
		t.Fatalf("retry = (%+v, %v, %v), want the completed receipt", again, deduped, err)
	}
	if n := len(env.promptMessages(t)); n != 2 {
		t.Fatalf("retry prompted the model again (%d prompts)", n)
	}
	for name, other := range map[string]*DeskReplyTo{
		"no reference":    nil,
		"another message": {InputID: "inp-ask"},
		"a part of it":    {TurnID: asked.TurnID, Quote: "what is"},
		"a dangling one":  {TurnID: "turn-000000000000"},
	} {
		conflict := in
		conflict.ReplyTo = other
		_, _, err := client.Submit(ctx, conflict)
		var de *DeskDaemonError
		if !errors.As(err, &de) || de.Code != DeskDaemonCodeConflict || de.HTTPStatus() != http.StatusConflict {
			t.Fatalf("retry with %s: err = %v, want conflict (409)", name, err)
		}
	}

	// Only the selected part is quoted, when it is part of the message.
	part := submitDeskReply(t, client, DeskSubmitInput{InputID: "inp-part", Text: "that one", ReplyTo: &DeskReplyTo{TurnID: asked.TurnID, Quote: "what is left"}})
	guess := submitDeskReply(t, client, DeskSubmitInput{InputID: "inp-guess", Text: "that one", ReplyTo: &DeskReplyTo{TurnID: asked.TurnID, Quote: "ship it now"}})
	mine := submitDeskReply(t, client, DeskSubmitInput{InputID: "inp-mine", Text: "I meant today", ReplyTo: &DeskReplyTo{InputID: "inp-ask"}})
	if part.ReplyTo.Quote != "what is left" || guess.ReplyTo.Quote != "reply: what is left?" {
		t.Fatalf("quotes = %q and %q, want the selected part and the excerpt", part.ReplyTo.Quote, guess.ReplyTo.Quote)
	}
	prompts = env.promptMessages(t)
	if len(prompts) != 5 {
		t.Fatalf("prompts = %d, want 5", len(prompts))
	}
	if want := fmt.Sprintf("[replying to the desk's message from %s (%s)]\n> what is left\n\nthat one", replyClock(part.ReplyTo.At), asked.TurnID); prompts[2] != want {
		t.Fatalf("partial quote prompt = %q, want %q", prompts[2], want)
	}
	if want := fmt.Sprintf("[replying to my message from %s (inp-ask)]\n> what is left?\n\nI meant today", replyClock(mine.ReplyTo.At)); prompts[4] != want || mine.ReplyTo.Who != deskReplyWhoYou {
		t.Fatalf("reply to my message = %q (%+v), want %q", prompts[4], mine.ReplyTo, want)
	}
	// What the session holds is found again from the record.
	if !deskSessionHasInput(mine.SessionFile, mine.modelText()) || deskSessionHasInput(mine.SessionFile, "never sent") {
		t.Fatal("deskSessionHasInput does not find a reply by what the model was sent")
	}
}

// A reply goes under its own operation, as an image does, so no daemon can
// take the text and drop the reference.
func TestDeskDaemonReplyOperation(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	ctx := context.Background()
	asked := submitDeskTurn(t, client, "inp-ask", "what is left?")
	reply := &DeskReplyTo{TurnID: asked.TurnID}

	for name, req := range map[string]DeskDaemonRequest{
		"a reference under submit":                 {Op: "submit", InputID: "inp-x", Text: "hi", ReplyTo: reply},
		"a reference under submit_with_attachment": {Op: deskSubmitWithAttachmentsOp, InputID: "inp-x", Text: "hi", AttachmentIDs: []string{"att_0123456789abcdef"}, ReplyTo: reply},
		"submit_reply with no reference":           {Op: deskSubmitReplyOp, InputID: "inp-x", Text: "hi"},
	} {
		_, err := client.call(ctx, req)
		wantDeskBadRequest(t, name, err, "submit_reply with a reply_to")
	}
	if _, err := loadDeskInput("inp-x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a mismatched operation admitted an input (%v)", err)
	}
	r, err := client.call(ctx, DeskDaemonRequest{Op: deskSubmitReplyOp, InputID: "inp-ok", Text: "hi", ReplyTo: reply})
	if err != nil || r.Input == nil || r.Input.ReplyTo == nil {
		t.Fatalf("submit_reply = %+v, %v", r, err)
	}
	waitDeskInputState(t, client, "inp-ok", DeskInputCompleted)
	if n := len(env.promptMessages(t)); n != 2 {
		t.Fatalf("prompts = %d, want 2", n)
	}

	// A reply that carries an image, or waits in the queue, is still a reply:
	// one operation, the reference kept, the quoted context sent.
	att, err := StoreDeskAttachment(makeTestPNG(t, 8, 8), "shot.png")
	if err != nil {
		t.Fatal(err)
	}
	withImage, deduped, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-image", Text: "see this", AttachmentIDs: []string{att.ID}, ReplyTo: reply})
	if err != nil || deduped || withImage.ReplyTo == nil || len(withImage.Attachments) != 1 {
		t.Fatalf("reply with an image = %+v, %v, %v", withImage, deduped, err)
	}
	waitDeskInputState(t, client, "inp-image", DeskInputCompleted)
	queued, deduped, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-queued", Text: "and then?", Mode: deskInputModeQueue, ReplyTo: reply})
	if err != nil || deduped || queued.ReplyTo == nil || queued.Mode != deskInputModeQueue {
		t.Fatalf("queued reply = %+v, %v, %v", queued, deduped, err)
	}
	waitDeskInputState(t, client, "inp-queued", DeskInputCompleted)
	prompts := env.promptMessages(t)
	if len(prompts) != 4 {
		t.Fatalf("prompts = %d, want 4", len(prompts))
	}
	for i, typed := range map[int]string{2: "see this", 3: "and then?"} {
		if !strings.HasPrefix(prompts[i], "[replying to the desk's message") || !strings.HasSuffix(prompts[i], "\n\n"+typed) {
			t.Errorf("prompt %d = %q, want the reply context then %q", i, prompts[i], typed)
		}
	}
}

func TestDeskDaemonCarriesReplyWithContext(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, disposableTestOptions(env))

	asked := submitDeskTurn(t, client, "inp-ask", "what is left?")
	st := waitDeskRotatedFrom(t, client, asked.SessionID)

	// The reply runs in a fresh session that holds the turn only as a
	// carried exchange; the next session does not hold it at all.
	reply := submitDeskReply(t, client, DeskSubmitInput{InputID: "inp-reply", ClientID: "web-1", Text: "do the rollout first", ReplyTo: &DeskReplyTo{TurnID: asked.TurnID}})
	if reply.SessionID != st.SessionID {
		t.Fatalf("reply ran in %s, want the fresh session %s", reply.SessionID, st.SessionID)
	}
	expanded := fmt.Sprintf("[replying to the desk's message from %s (%s)]\n> reply: what is left?\n\ndo the rollout first", replyClock(reply.ReplyTo.At), asked.TurnID)
	if got := deskSessionUserTexts(t, st.SessionFile); len(got) != 1 || !strings.HasPrefix(got[0], deskDaemonCarryTag+"\n") || !strings.HasSuffix(got[0], "\n\n"+expanded) {
		t.Fatalf("reply prompt = %q, want the carry then %q", got, expanded)
	}
	if !deskSessionHasInput(st.SessionFile, reply.modelText()) {
		t.Fatal("deskSessionHasInput cannot find the reply behind the carried exchanges")
	}
	st = waitDeskRotatedFrom(t, client, reply.SessionID)

	c, err := loadDeskCarry()
	if err != nil || len(c.Exchanges) != 2 || c.Exchanges[1].Operator != expanded || c.Exchanges[1].Desk != "reply: do the rollout first" {
		t.Fatalf("carry = %+v (%v), want the reply carried as %q", c, err, expanded)
	}

	follow := submitDeskTurn(t, client, "inp-follow", "and after that?")
	users := deskSessionUserTexts(t, st.SessionFile)
	if follow.SessionID != st.SessionID || len(users) != 1 {
		t.Fatalf("follow-up ran in %s with %d user messages, want one in %s", follow.SessionID, len(users), st.SessionID)
	}
	if want := "]\n" + expanded + "\n[desk]\nreply: do the rollout first\n"; !strings.Contains(users[0], want) {
		t.Fatalf("follow-up prompt carried the reply without its context:\n%s", users[0])
	}

	// The timeline still shows what the operator typed.
	rec, err := loadDeskInput("inp-reply")
	if err != nil || rec.Text != "do the rollout first" {
		t.Fatalf("stored reply text = %q (%v)", rec.Text, err)
	}
}

// A delegation handed off from a reply's turn brings its result to a fresh
// session, so the request that result quotes keeps the reply's context.
func TestDeskHandoffRequestKeepsReplyContext(t *testing.T) {
	newFakeDeskDaemonEnv(t)
	rec := DeskInputRecord{
		InputID: "web-2", Text: "ship that one", State: DeskInputAccepted, AdmittedAt: time.Date(2026, 3, 4, 9, 5, 0, 0, time.UTC),
		ReplyTo: &DeskReplyRef{TurnID: "turn-aaaaaaaaaaaa", Who: deskReplyWhoDesk, Quote: "Two fixes are ready."},
	}
	if err := saveDeskInput(rec); err != nil {
		t.Fatal(err)
	}
	h := (&deskDaemon{}).handoffRequestLocked([]string{"web-2"})
	if want := "[replying to the desk's message (turn-aaaaaaaaaaaa)]\n> Two fixes are ready.\n\nship that one"; h.Request != want || !h.At.Equal(rec.AdmittedAt) {
		t.Fatalf("hand-off request = %+v, want %q", h, want)
	}
}

func TestDeskDaemonSteersReplyWithContext(t *testing.T) {
	env, client, count := deskSteerFixture(t)
	ctx := context.Background()
	asked := submitDeskTurn(t, client, "inp-ask", "what is left?")
	if err := os.Remove(env.inTurnPath); err != nil {
		t.Fatal(err)
	}

	if _, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-hold", ClientID: "tui-1", Text: "HOLD long work"}); err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "turn running", func() bool { _, err := os.Stat(env.inTurnPath); return err == nil })
	rec, _, err := client.Submit(ctx, DeskSubmitInput{InputID: "inp-steer", ClientID: "web-1", Text: "also check staging", ReplyTo: &DeskReplyTo{TurnID: asked.TurnID}})
	if err != nil {
		t.Fatal(err)
	}
	waitDeskCondition(t, "steered", func() bool { return count("steer") == 1 })
	if err := os.WriteFile(env.holdPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	held := waitDeskInputState(t, client, "inp-hold", DeskInputCompleted)
	steered := waitDeskInputState(t, client, "inp-steer", DeskInputCompleted)
	if steered.TurnID == "" || steered.TurnID != held.TurnID || count("clear_queue") != 0 {
		t.Fatalf("steered reply turn %q, want the running turn %q and no take-back", steered.TurnID, held.TurnID)
	}
	want := fmt.Sprintf("[replying to the desk's message from %s (%s)]\n> reply: what is left?\n\nalso check staging", replyClock(rec.ReplyTo.At), asked.TurnID)
	for _, logged := range env.readLog(t) {
		if logged["type"] == "steer" && logged["message"] != want {
			t.Fatalf("steered %q, want %q", logged["message"], want)
		}
	}
}

func TestDeskDaemonNeverRoutesAReply(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	f := newFakeDeskRoute("the desk view", nil)
	client, _ := startTestDeskDaemon(t, routedDeskOptions(env, f))

	asked := submitDeskTurn(t, client, "inp-ask", "what is left?")
	// `status` typed as a reply is about the quoted message: the model's.
	reply := submitDeskReply(t, client, DeskSubmitInput{InputID: "inp-reply", ClientID: "web-1", Text: "status", ReplyTo: &DeskReplyTo{TurnID: asked.TurnID}})
	if n := len(f.Calls()); n != 0 {
		t.Fatalf("a reply was routed as a command (%d runs)", n)
	}
	if !strings.HasPrefix(reply.TurnID, "turn-") || reply.SentAt.IsZero() {
		t.Fatalf("reply record = %+v, want a model turn", reply)
	}
	prompts := env.promptMessages(t)
	if want := fmt.Sprintf("[replying to the desk's message from %s (%s)]\n> reply: what is left?\n\nstatus", replyClock(reply.ReplyTo.At), asked.TurnID); len(prompts) != 2 || prompts[1] != want {
		t.Fatalf("prompts = %q, want the reply as %q", prompts, want)
	}

	// The same word with no reference is still the command.
	if _, _, err := client.Submit(context.Background(), DeskSubmitInput{InputID: "inp-status", ClientID: "web-1", Text: "status"}); err != nil {
		t.Fatal(err)
	}
	assertRoutedTurn(t, waitRoutedTurn(t, client, "inp-status"), "the desk view", false)
	if n := len(env.promptMessages(t)); n != 2 || len(f.Calls()) != 1 {
		t.Fatalf("plain status: %d prompts, %d runs; want 2 and 1", n, len(f.Calls()))
	}
}

func TestTapDeskMessagesReplyTo(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) {
		return client, true
	})
	asked := submitDeskTurn(t, client, "web-ask", "what is left?")

	// The page's payload: the text as typed and the message it replies to.
	payload := map[string]any{
		"input_id":  "web-reply",
		"client_id": "hq-abc",
		"text":      "do the rollout first",
		"reply_to":  map[string]any{"turn_id": asked.TurnID, "quote": "what is left"},
	}
	rec, reply := postDeskJSON(t, s, "/desk/messages", payload)
	if rec.Code != http.StatusAccepted || !reply.OK || reply.Input == nil || reply.Input.Text != "do the rollout first" ||
		reply.Input.ReplyTo == nil || reply.Input.ReplyTo.TurnID != asked.TurnID || reply.Input.ReplyTo.Quote != "what is left" {
		t.Fatalf("POST /desk/messages with reply_to = %d %s", rec.Code, rec.Body.String())
	}
	waitForDeskInputState(t, client, "web-reply", DeskInputCompleted)
	if rec, reply := postDeskJSON(t, s, "/desk/messages", payload); rec.Code != http.StatusOK || !reply.Deduped {
		t.Fatalf("equal retry = %d %+v, want 200 deduped", rec.Code, reply)
	}
	payload["reply_to"] = map[string]any{"input_id": "web-ask"}
	if rec, reply := postDeskJSON(t, s, "/desk/messages", payload); rec.Code != http.StatusConflict || reply.Code != DeskDaemonCodeConflict {
		t.Fatalf("retry replying to another message = %d %+v, want 409 conflict", rec.Code, reply)
	}

	for name, replyTo := range map[string]any{
		"an unknown message":  map[string]any{"turn_id": "turn-000000000000"},
		"no message":          map[string]any{},
		"a field it does not": map[string]any{"turn_id": asked.TurnID, "seq": 3},
	} {
		rec, reply := postDeskJSON(t, s, "/desk/messages", map[string]any{"input_id": "web-bad", "text": "hi", "reply_to": replyTo})
		if rec.Code != http.StatusBadRequest || reply.Code != DeskDaemonCodeBadRequest {
			t.Errorf("reply_to naming %s = %d %+v, want 400 bad_request", name, rec.Code, reply)
		}
	}
	if _, err := loadDeskInput("web-bad"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused reply was admitted (%v)", err)
	}
	if n := len(env.promptMessages(t)); n != 2 {
		t.Fatalf("prompts = %d, want 2", n)
	}
}

func TestDeskAttachShowsReplyReference(t *testing.T) {
	m := newDeskAttachModel("tty-client-1", false)
	at := time.Date(2026, 3, 4, 14, 32, 0, 0, time.Local)
	ref := &DeskReplyRef{TurnID: "turn-aaaaaaaaaaaa", Who: deskReplyWhoDesk, At: at, Quote: "Two things are left:\n\n1. rollout"}
	m.ApplySnapshot(DeskDaemonSnapshot{
		StreamID: "dstream-abc123", BaseSeq: 1, LastSeq: 2, Cursor: "dstream-abc123:2",
		Status: DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, StreamID: "dstream-abc123"},
		Events: []DeskUIEvent{
			{Seq: 1, StreamID: "dstream-abc123", At: at, Kind: DeskUIEventInputAdmitted, InputID: "web-1", ClientID: "hq-abc", Text: "plain message"},
			{Seq: 2, StreamID: "dstream-abc123", At: at, Kind: DeskUIEventInputAdmitted, InputID: "web-2", ClientID: "hq-abc", Text: "do the rollout first", ReplyTo: ref},
		},
	})
	got := m.Render(110, 32, at)
	if n := strings.Count(got, "↪ replying to"); n != 1 || !strings.Contains(got, "    ↪ replying to the desk 14:32: Two things are left:") {
		t.Fatalf("timeline shows %d reply references, want one for the reply:\n%s", n, got)
	}
	if strings.Contains(got, "1. rollout") || !strings.Contains(got, "do the rollout first") {
		t.Fatalf("reply renders more than a reference line and its text:\n%s", got)
	}
	// A reply this client's record carries (a snapshot's inputs) reads the same.
	m2 := newDeskAttachModel("tty-client-1", false)
	m2.ApplySnapshot(DeskDaemonSnapshot{
		StreamID: "dstream-abc123", BaseSeq: 1, LastSeq: 0,
		Status: DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle, StreamID: "dstream-abc123"},
		Inputs: []DeskInputRecord{{InputID: "web-3", Text: "and you?", State: DeskInputAdmitted, AdmittedAt: at, ReplyTo: &DeskReplyRef{InputID: "web-2", Who: deskReplyWhoYou, Quote: "do the rollout first"}}},
	})
	if got := m2.Render(110, 32, at); !strings.Contains(got, "↪ replying to you: do the rollout first") {
		t.Fatalf("reply from the input record is not shown:\n%s", got)
	}
}
