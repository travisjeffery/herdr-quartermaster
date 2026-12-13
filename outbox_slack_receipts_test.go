package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

const (
	fakeSlackToken   = "xoxb-fake-inert-test-token"
	fakeSlackChannel = "C01FAKECHAN"
	fakeSlackUser    = "U01FAKEUSER"
	fakeSlackDM      = "D01FAKEDM"
)

type fakeSlackStoredMessage struct {
	Channel  string          `json:"channel"`
	TS       string          `json:"ts"`
	Text     string          `json:"text"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// fakeSlackServer is an inert local httptest implementation of the Slack Web
// API subset used by digest/slack: chat.postMessage, conversations.open, and
// conversations.history. It makes no external calls and uses no real tokens.
type fakeSlackServer struct {
	srv   *httptest.Server
	token string

	mu                  sync.Mutex
	dmByUser            map[string]string
	messages            map[string][]fakeSlackStoredMessage // newest appended last
	nextSeq             int
	postCalls           int
	openCalls           int
	historyCalls        int
	postUnavailable     bool
	postAPIError        string
	postAcceptThenDrop  bool
	postAcceptFatalErr  bool
	postDropBeforeSend  bool
	postGarbled2xx      bool
	openUnavailable     bool
	openAPIError        string
	openNeeded          string
	historyUnavailable  bool
	historyAPIError     string
	historyNeeded       string
	historyEmptyCursor  bool
	historyRepeatCursor bool
	historyPageOverride int
}

func newFakeSlackServer(t *testing.T) *fakeSlackServer {
	t.Helper()
	f := &fakeSlackServer{
		token:    fakeSlackToken,
		dmByUser: map[string]string{fakeSlackUser: fakeSlackDM, "W01FAKEUSER": "D01FAKEWDM"},
		messages: map[string][]fakeSlackStoredMessage{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/chat.postMessage", f.handlePostMessage)
	mux.HandleFunc("/api/conversations.open", f.handleConversationsOpen)
	mux.HandleFunc("/api/conversations.history", f.handleConversationsHistory)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlackServer) apiBaseURL() string { return f.srv.URL + "/api" }

func (f *fakeSlackServer) client(channel string) *slackOutboxClient {
	return newSlackOutboxClient(f.apiBaseURL(), f.token, channel, f.srv.Client())
}

func (f *fakeSlackServer) digestDelivery(channel string, desktop func(title, body string) error) digestDelivery {
	c := f.client(channel)
	return digestDelivery{
		desktop:           desktop,
		slackEffects:      c.PostMessage,
		slackReceipts:     c,
		slackPreSendFence: true,
	}
}

func (f *fakeSlackServer) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_auth"}`)
		return false
	}
	return true
}

func (f *fakeSlackServer) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !f.checkAuth(w, r) {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req struct {
		Channel  string          `json:"channel"`
		Text     string          `json:"text"`
		Metadata json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.postCalls++
	if f.postDropBeforeSend {
		f.mu.Unlock()
		hijackClose(w)
		return
	}
	if f.postUnavailable {
		f.mu.Unlock()
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	if f.postAPIError != "" {
		code := f.postAPIError
		f.mu.Unlock()
		writeJSON(w, map[string]any{"ok": false, "error": code})
		return
	}

	target := req.Channel
	if dm, ok := f.dmByUser[target]; ok {
		target = dm
	}
	var warnings []string
	storedMeta := req.Metadata
	if len(bytes.TrimSpace(storedMeta)) > 0 {
		if len(storedMeta) > slackMetadataMaxBytes {
			// Real Slack posts the message, drops oversized metadata, and warns.
			storedMeta = nil
			warnings = append(warnings, "metadata_too_large")
		}
	}
	f.nextSeq++
	ts := fmt.Sprintf("1734000000.%06d", f.nextSeq)
	f.messages[target] = append(f.messages[target], fakeSlackStoredMessage{
		Channel:  target,
		TS:       ts,
		Text:     req.Text,
		Metadata: storedMeta,
	})
	acceptDrop := f.postAcceptThenDrop
	acceptFatal := f.postAcceptFatalErr
	garbled := f.postGarbled2xx
	f.mu.Unlock()

	if acceptDrop {
		hijackClose(w)
		return
	}
	if acceptFatal {
		writeJSON(w, map[string]any{"ok": false, "error": "fatal_error"})
		return
	}
	if garbled {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>unexpected proxy body</html>")
		return
	}
	resp := map[string]any{"ok": true, "channel": target, "ts": ts}
	if len(warnings) > 0 {
		resp["response_metadata"] = map[string]any{"warnings": warnings}
	}
	writeJSON(w, resp)
}

func (f *fakeSlackServer) handleConversationsOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !f.checkAuth(w, r) {
		return
	}
	var req struct {
		Users string `json:"users"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.openCalls++
	if f.openUnavailable {
		f.mu.Unlock()
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	if f.openAPIError != "" {
		resp := map[string]any{"ok": false, "error": f.openAPIError}
		if f.openNeeded != "" {
			resp["needed"] = f.openNeeded
		}
		f.mu.Unlock()
		writeJSON(w, resp)
		return
	}
	dm, ok := f.dmByUser[req.Users]
	f.mu.Unlock()
	if !ok {
		writeJSON(w, map[string]any{"ok": false, "error": "user_not_found"})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "channel": map[string]any{"id": dm}})
}

func (f *fakeSlackServer) handleConversationsHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !f.checkAuth(w, r) {
		return
	}
	q := r.URL.Query()
	ch := q.Get("channel")
	includeMeta := q.Get("include_all_metadata") == "true"
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = slackHistoryDefaultLimit
	}
	cursor := q.Get("cursor")

	f.mu.Lock()
	f.historyCalls++
	if f.historyUnavailable {
		f.mu.Unlock()
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	if f.historyAPIError != "" {
		resp := map[string]any{"ok": false, "error": f.historyAPIError}
		if f.historyNeeded != "" {
			resp["needed"] = f.historyNeeded
		}
		f.mu.Unlock()
		writeJSON(w, resp)
		return
	}
	if f.historyPageOverride > 0 && limit > f.historyPageOverride {
		limit = f.historyPageOverride
	}
	emptyCursor := f.historyEmptyCursor
	repeatCursor := f.historyRepeatCursor
	// Real Slack rejects U.../W... user IDs on conversations.history.
	if isSlackUserID(ch) {
		f.mu.Unlock()
		writeJSON(w, map[string]any{"ok": false, "error": "channel_not_found"})
		return
	}
	stored := append([]fakeSlackStoredMessage(nil), f.messages[ch]...)
	f.mu.Unlock()

	// Newest first, matching Slack conversations.history.
	newestFirst := make([]fakeSlackStoredMessage, len(stored))
	for i := range stored {
		newestFirst[i] = stored[len(stored)-1-i]
	}
	offset := 0
	if cursor != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(cursor, "page:"))
		if err != nil || n < 0 {
			writeJSON(w, map[string]any{"ok": false, "error": "invalid_cursor"})
			return
		}
		offset = n
	}
	if offset > len(newestFirst) {
		offset = len(newestFirst)
	}
	end := min(len(newestFirst), offset+limit)
	pageMsgs := make([]map[string]any, 0, end-offset)
	for _, m := range newestFirst[offset:end] {
		entry := map[string]any{"type": "message", "ts": m.TS, "text": m.Text}
		if includeMeta && len(m.Metadata) > 0 {
			entry["metadata"] = json.RawMessage(m.Metadata)
		}
		pageMsgs = append(pageMsgs, entry)
	}
	hasMore := end < len(newestFirst)
	nextCursor := ""
	if hasMore {
		nextCursor = fmt.Sprintf("page:%d", end)
		if emptyCursor {
			nextCursor = ""
		} else if repeatCursor && cursor != "" {
			nextCursor = cursor
		}
	}
	resp := map[string]any{
		"ok":       true,
		"messages": pageMsgs,
		"has_more": hasMore,
	}
	if nextCursor != "" {
		resp["response_metadata"] = map[string]any{"next_cursor": nextCursor}
	}
	writeJSON(w, resp)
}

func (f *fakeSlackServer) texts(channel string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	msgs := f.messages[channel]
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Text
	}
	return out
}

func (f *fakeSlackServer) stored(channel string) []fakeSlackStoredMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSlackStoredMessage(nil), f.messages[channel]...)
}

func (f *fakeSlackServer) counts() (posts, opens, histories int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.postCalls, f.openCalls, f.historyCalls
}

func (f *fakeSlackServer) addRawMessage(channel, text string, meta any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextSeq++
	var raw json.RawMessage
	if meta != nil {
		raw, _ = json.Marshal(meta)
	}
	f.messages[channel] = append(f.messages[channel], fakeSlackStoredMessage{
		Channel:  channel,
		TS:       fmt.Sprintf("1734000000.%06d", f.nextSeq),
		Text:     text,
		Metadata: raw,
	})
}

func hijackClose(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	conn, _, err := hj.Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// TestOutboxSlackCrashHelperProcess is a subprocess helper killed with SIGKILL
// at a chosen outbox stage while delivering a digest to the parent test's local
// fake Slack HTTP server.
func TestOutboxSlackCrashHelperProcess(t *testing.T) {
	if os.Getenv("QM_OUTBOX_SLACK_CRASH_HELPER") != "1" {
		t.Skip("helper process for the Slack outbox crash tests")
	}
	os.Setenv("QUARTERMASTER_STATE_DIR", os.Getenv("QM_OUTBOX_SLACK_CRASH_STATE"))
	if c := os.Getenv("QM_OUTBOX_SLACK_CRASH_CONFIG"); c != "" {
		os.Setenv("QUARTERMASTER_CONFIG_DIR", c)
	}
	stage := os.Getenv("QM_OUTBOX_SLACK_CRASH_STAGE")
	apiURL := os.Getenv("QM_OUTBOX_SLACK_CRASH_URL")
	channel := os.Getenv("QM_OUTBOX_SLACK_CRASH_CHANNEL")
	outboxDeliveryFaultHook = func(s string) {
		if s == stage {
			outboxSelfKill()
		}
	}
	sc := newSlackOutboxClient(apiURL, fakeSlackToken, channel, nil)
	deliv := digestDelivery{
		slackEffects:      sc.PostMessage,
		slackReceipts:     sc,
		slackPreSendFence: true,
	}
	err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0, io.Discard)
	t.Fatalf("helper reached the end without crashing at %q (err=%v)", stage, err)
}

func runOutboxSlackCrashHelper(t *testing.T, stateDir, cfgDir, stage, apiURL, channel string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestOutboxSlackCrashHelperProcess$", "-test.count=1")
	env := append(os.Environ(),
		"QM_OUTBOX_SLACK_CRASH_HELPER=1",
		"QM_OUTBOX_SLACK_CRASH_STATE="+stateDir,
		"QM_OUTBOX_SLACK_CRASH_STAGE="+stage,
		"QM_OUTBOX_SLACK_CRASH_URL="+apiURL,
		"QM_OUTBOX_SLACK_CRASH_CHANNEL="+channel,
	)
	if cfgDir != "" {
		env = append(env, "QM_OUTBOX_SLACK_CRASH_CONFIG="+cfgDir)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("helper did not crash: err=%v\n%s", err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("helper exited %v, want killed by SIGKILL\n%s", err, out)
	}
}

func TestOutboxSlackReceiptsSIGKILLMatrix(t *testing.T) {
	t.Run("SIGKILL after send before receipt settles from receiver evidence with no operator step", func(t *testing.T) {
		for _, stage := range []string{"delivered", "commit-before-save"} {
			t.Run(stage, func(t *testing.T) {
				state := filepath.Join(t.TempDir(), "state")
				t.Setenv("QUARTERMASTER_STATE_DIR", state)
				seedDigestBaseline(t)
				fake := newFakeSlackServer(t)

				runOutboxSlackCrashHelper(t, state, "", stage, fake.apiBaseURL(), fakeSlackChannel)

				// Crash left 1 tagged message on fake Slack and 2 held intents in the ledger.
				msgsAfterCrash := fake.stored(fakeSlackChannel)
				if len(msgsAfterCrash) != 1 || !digestAnnounces(msgsAfterCrash[0].Text, "task-ask") {
					t.Fatalf("fake slack after %s crash = %+v, want 1 announcement", stage, msgsAfterCrash)
				}
				var meta slackMessageMetadata
				if err := json.Unmarshal(msgsAfterCrash[0].Metadata, &meta); err != nil {
					t.Fatalf("decode stored metadata: %v", err)
				}
				if meta.EventType != slackOutboxMetadataEventType || meta.EventPayload.Surface != outboxDigestChannel(OutboxDestSlack) || len(meta.EventPayload.EffectIDs) != 2 {
					t.Fatalf("stored metadata = %+v, want 2 effect IDs on digest/slack", meta)
				}
				heldBefore, err := listOutboxHeld(outboxDigestChannel(OutboxDestSlack))
				if err != nil || len(heldBefore) != 2 {
					t.Fatalf("held before reconcile = %+v (err=%v), want 2", heldBefore, err)
				}

				// Subsequent passes settle automatically with NO operator reconcile step.
				deliv := fake.digestDelivery(fakeSlackChannel, nil)
				var buf bytes.Buffer
				for i := 1; i <= 2; i++ {
					if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Duration(i)*time.Hour), &buf); err != nil {
						t.Fatalf("digest pass %d after %s crash: %v", i, stage, err)
					}
				}
				texts := fake.texts(fakeSlackChannel)
				if n := countDigestAnnouncements(texts, "task-ask"); n != 1 {
					t.Fatalf("task-ask announced %d times, want exactly 1:\n%v", n, texts)
				}
				if len(texts) != 3 {
					t.Fatalf("expected 1 announcement + 2 still-waiting reminders, got %d messages:\n%v", len(texts), texts)
				}
				for i := 1; i < len(texts); i++ {
					if strings.Contains(texts[i], "delivery unconfirmed") || strings.Contains(texts[i], "interrupted delivery") {
						t.Fatalf("post-settlement reminder %d still shows held marker:\n%s", i, texts[i])
					}
					if !strings.Contains(texts[i], "Still waiting:") {
						t.Fatalf("post-settlement reminder %d missing Still waiting:\n%s", i, texts[i])
					}
				}
				if md, _ := os.ReadFile(digestPath()); strings.Contains(string(md), "delivery unconfirmed") {
					t.Fatalf("digest.md still shows held marker after settlement:\n%s", md)
				}
				if held, err := listOutboxHeld(""); err != nil || len(held) != 0 {
					t.Fatalf("held after settlement = %+v (err=%v), want none", held, err)
				}
				if _, _, histories := fake.counts(); histories != 1 {
					t.Fatalf("conversations.history calls = %d, want 1 (only when intents were held)", histories)
				}
			})
		}
	})

	t.Run("pre-send SIGKILL releases staged intents and sends once", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)

		runOutboxSlackCrashHelper(t, state, "", "intent-committed", fake.apiBaseURL(), fakeSlackChannel)

		if got := fake.stored(fakeSlackChannel); len(got) != 0 {
			t.Fatalf("pre-send crash sent %d messages, want 0", len(got))
		}
		l, err := loadOutboxLedger()
		if err != nil {
			t.Fatal(err)
		}
		intents := outboxIntents(l, outboxDigestChannel(OutboxDestSlack))
		if len(intents) != 2 || !intents[0].Staged || !intents[1].Staged {
			t.Fatalf("expected 2 staged intents after pre-send crash, got %+v", intents)
		}

		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		for i := 1; i <= 2; i++ {
			if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Duration(i)*time.Hour), &buf); err != nil {
				t.Fatalf("digest pass %d after pre-send crash: %v", i, err)
			}
		}
		texts := fake.texts(fakeSlackChannel)
		if n := countDigestAnnouncements(texts, "task-ask"); n != 1 {
			t.Fatalf("task-ask announced %d times after pre-send crash, want exactly 1:\n%v", n, texts)
		}
		if len(texts) != 2 || !digestAnnounces(texts[0], "task-ask") || !strings.Contains(texts[0], outboxDigestAskLine) {
			t.Fatalf("unexpected Slack messages after pre-send recovery:\n%v", texts)
		}
		if !strings.Contains(texts[1], "Still waiting:") || digestAnnounces(texts[1], "task-ask") {
			t.Fatalf("second post-recovery message should be reminder only:\n%s", texts[1])
		}
		if held, err := listOutboxHeld(""); err != nil || len(held) != 0 {
			t.Fatalf("held after pre-send recovery = %+v (err=%v), want none", held, err)
		}
	})

	t.Run("post-dispatch pre-send SIGKILL stays held because Slack cannot deduplicate late arrivals", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)

		runOutboxSlackCrashHelper(t, state, "", "send-dispatched", fake.apiBaseURL(), fakeSlackChannel)

		if got := fake.stored(fakeSlackChannel); len(got) != 0 {
			t.Fatalf("send-dispatched crash sent %d messages, want 0", len(got))
		}
		l, err := loadOutboxLedger()
		if err != nil {
			t.Fatal(err)
		}
		intents := outboxIntents(l, outboxDigestChannel(OutboxDestSlack))
		if len(intents) != 2 || intents[0].Staged || intents[1].Staged {
			t.Fatalf("expected 2 dispatched (non-staged) intents, got %+v", intents)
		}

		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatalf("digest pass after send-dispatched crash: %v", err)
		}
		texts := fake.texts(fakeSlackChannel)
		if n := countDigestAnnouncements(texts, "task-ask"); n != 0 {
			t.Fatalf("dispatched-but-unseen effect must not auto-resend; announcements=%d\n%v", n, texts)
		}
		if len(texts) != 1 || !strings.Contains(texts[0], "delivery unconfirmed (held") {
			t.Fatalf("expected collapsed held reminder, got:\n%v", texts)
		}
		if held, err := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); err != nil || len(held) != 2 {
			t.Fatalf("expected 2 intents to stay held, got %+v (err=%v)", held, err)
		}
	})

	t.Run("SIGKILL after receipt saved needs no history lookup and sends once", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)

		runOutboxSlackCrashHelper(t, state, "", "commit-saved", fake.apiBaseURL(), fakeSlackChannel)

		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatalf("digest pass after commit-saved: %v", err)
		}
		if _, _, histories := fake.counts(); histories != 0 {
			t.Fatalf("conversations.history called %d times with no held intents, want 0", histories)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 1 {
			t.Fatalf("announcements = %d, want 1", n)
		}
	})
}

// A paused sender blocked before the pre-send dispatch gate is atomically
// fenced when a later pass releases its staged intent: when the paused sender
// resumes it must abort without posting to Slack.
func TestOutboxSlackPreSendFenceBlocksPausedSender(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	seedDigestBaseline(t)
	fake := newFakeSlackServer(t)
	deliv := fake.digestDelivery(fakeSlackChannel, nil)

	paused := make(chan struct{})
	resume := make(chan struct{})
	outboxDeliveryFaultHook = func(stage string) {
		if stage == "intent-committed" {
			outboxDeliveryFaultHook = nil
			close(paused)
			<-resume
		}
	}
	t.Cleanup(func() { outboxDeliveryFaultHook = nil })

	pass1ErrCh := make(chan error, 1)
	go func() {
		var buf bytes.Buffer
		pass1ErrCh <- runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0, &buf)
	}()

	<-paused

	// Pass 2 runs past the grace window, checks fake Slack, fences and releases
	// pass 1's staged intents, and delivers once.
	var buf2 bytes.Buffer
	if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf2); err != nil {
		close(resume)
		t.Fatalf("pass 2 failed: %v", err)
	}

	// Let pass 1 resume; its pre-send dispatch gate must fail with
	// errOutboxIntentFenced and send nothing to Slack.
	close(resume)
	pass1Err := <-pass1ErrCh
	if pass1Err == nil || !strings.Contains(pass1Err.Error(), errOutboxIntentFenced.Error()) {
		t.Fatalf("paused pass 1 err = %v, want %q", pass1Err, errOutboxIntentFenced.Error())
	}

	texts := fake.texts(fakeSlackChannel)
	if n := countDigestAnnouncements(texts, "task-ask"); n != 1 || len(texts) != 1 {
		t.Fatalf("paused sender was not fenced: len=%d announcements=%d\n%v", len(texts), n, texts)
	}
	if held, err := listOutboxHeld(""); err != nil || len(held) != 0 {
		t.Fatalf("held = %+v (err=%v), want none", held, err)
	}
}

// If a staged intent crosses the pre-send dispatch gate while OutboxReceipts
// is in flight outside the ledger lock, applyOutboxReceipts reloads the intent
// under the lock, sees Staged==false, and leaves it held rather than releasing.
func TestOutboxSlackReconcileRespectsConcurrentDispatch(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	ch := outboxDigestChannel(OutboxDestSlack)
	in := OutboxIntent{Surface: ch, ItemID: "item-race", Status: "needs_you", ContentHash: "h1", RecordedAt: t0, Staged: true}
	if err := withOutboxLedgerLock(func() error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		putOutboxIntent(&l, in, t0)
		return saveOutboxLedgerLocked(l)
	}); err != nil {
		t.Fatal(err)
	}

	src := &outboxFixtureReceiver{
		dir:   t.TempDir(),
		vouch: false, // omits absent IDs, matching Slack OutboxReceipts
		during: func() {
			if err := markOutboxIntentsDispatched(ch, []OutboxIntent{in}); err != nil {
				t.Errorf("concurrent dispatch gate failed: %v", err)
			}
		},
	}
	rec, rel, err := reconcileOutboxReceipts(ch, src, t0.Add(time.Hour))
	if err != nil || rec != 0 || rel != 0 {
		t.Fatalf("reconcile after concurrent dispatch = rec=%d rel=%d err=%v, want 0, 0, nil", rec, rel, err)
	}
	held, err := listOutboxHeld(ch)
	if err != nil || len(held) != 1 || held[0].EffectID != in.EffectID() {
		t.Fatalf("concurrently dispatched intent must stay held, got %+v (err=%v)", held, err)
	}

	// Direct outboxPass verifies errOutboxIntentFenced wraps cleanly via errors.Is.
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cand := outboxCrashCandidate("item-direct")
	basis, _ := loadOutboxLedger()
	outboxAtStage(t, "intent-committed", func() {
		if err := withOutboxLedgerLock(func() error {
			l, err := loadOutboxLedger()
			if err != nil {
				return err
			}
			for _, cur := range outboxIntents(l, ch) {
				deleteOutboxIntent(&l, cur)
			}
			return saveOutboxLedgerLocked(l)
		}); err != nil {
			t.Errorf("clear staged intent: %v", err)
		}
	})
	called := false
	_, derr := outboxPass{Surface: ch, Candidates: []OutboxCandidate{cand}, Now: t0, Basis: &basis, PreSendFence: true}.runEffects(func([]OutboxIntent) error {
		called = true
		return nil
	})
	if !errors.Is(derr, errOutboxIntentFenced) || called {
		t.Fatalf("fenced outboxPass: err=%v called=%v, want errOutboxIntentFenced and called=false", derr, called)
	}
}

func TestOutboxSlackUnavailableReceiverStaysHeld(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stage     string
		breakFake func(f *fakeSlackServer)
		fixFake   func(f *fakeSlackServer)
		wantErr   string
	}{
		{
			name:  "post-send crash with HTTP 503 history outage",
			stage: "delivered",
			breakFake: func(f *fakeSlackServer) {
				f.mu.Lock()
				f.historyUnavailable = true
				f.mu.Unlock()
			},
			fixFake: func(f *fakeSlackServer) {
				f.mu.Lock()
				f.historyUnavailable = false
				f.mu.Unlock()
			},
			wantErr: "HTTP 503",
		},
		{
			name:  "post-send crash with missing_scope",
			stage: "delivered",
			breakFake: func(f *fakeSlackServer) {
				f.mu.Lock()
				f.historyAPIError = "missing_scope"
				f.historyNeeded = "channels:history"
				f.mu.Unlock()
			},
			fixFake: func(f *fakeSlackServer) {
				f.mu.Lock()
				f.historyAPIError = ""
				f.historyNeeded = ""
				f.mu.Unlock()
			},
			wantErr: "missing_scope (needed channels:history)",
		},
		{
			name:  "pre-send crash with HTTP 503 history outage stays held until available",
			stage: "intent-committed",
			breakFake: func(f *fakeSlackServer) {
				f.mu.Lock()
				f.historyUnavailable = true
				f.mu.Unlock()
			},
			fixFake: func(f *fakeSlackServer) {
				f.mu.Lock()
				f.historyUnavailable = false
				f.mu.Unlock()
			},
			wantErr: "HTTP 503",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			t.Setenv("QUARTERMASTER_STATE_DIR", state)
			seedDigestBaseline(t)
			fake := newFakeSlackServer(t)

			runOutboxSlackCrashHelper(t, state, "", tc.stage, fake.apiBaseURL(), fakeSlackChannel)
			postsAfterCrash, _, _ := fake.counts()

			tc.breakFake(fake)
			var desktopCalls []string
			deliv := fake.digestDelivery(fakeSlackChannel, func(title, body string) error {
				desktopCalls = append(desktopCalls, title+"\n"+body)
				return nil
			})
			var buf bytes.Buffer
			err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "desktop,slack", false, false, t0.Add(time.Hour), &buf)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("unavailable receiver err = %v, want substring %q", err, tc.wantErr)
			}
			// Desktop still delivered cleanly while Slack stayed held with zero extra posts.
			if len(desktopCalls) != 1 || !digestAnnounces(desktopCalls[0], "task-ask") {
				t.Fatalf("desktop calls during Slack outage = %v, want 1 announcement", desktopCalls)
			}
			if postsNow, _, _ := fake.counts(); postsNow != postsAfterCrash {
				t.Fatalf("slack post count changed during outage: %d -> %d", postsAfterCrash, postsNow)
			}
			if held, err := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); err != nil || len(held) != 2 {
				t.Fatalf("held during outage = %+v (err=%v), want 2", held, err)
			}
			if md, _ := os.ReadFile(digestPath()); !strings.Contains(string(md), "delivery unconfirmed (held") {
				t.Fatalf("digest.md should keep held notice while receiver unavailable:\n%s", md)
			}

			// Once fake Slack recovers, the next pass settles automatically with 1 total announcement.
			tc.fixFake(fake)
			if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "desktop,slack", false, false, t0.Add(2*time.Hour), &buf); err != nil {
				t.Fatalf("digest after receiver recovered: %v", err)
			}
			if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 1 {
				t.Fatalf("slack announcements after recovery = %d, want 1", n)
			}
			if n := countDigestAnnouncements(desktopCalls, "task-ask"); n != 1 {
				t.Fatalf("desktop announcements = %d, want 1", n)
			}
			if held, err := listOutboxHeld(""); err != nil || len(held) != 0 {
				t.Fatalf("held after recovery = %+v (err=%v), want none", held, err)
			}
		})
	}
}

func TestOutboxSlackUnknownTransportOutcomes(t *testing.T) {
	t.Run("connection dropped after Slack accepted settles automatically on next pass", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)
		fake.mu.Lock()
		fake.postAcceptThenDrop = true
		fake.mu.Unlock()

		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0, &buf)
		if err == nil || !strings.Contains(err.Error(), "delivery failed: slack:") {
			t.Fatalf("accept-then-drop err = %v, want slack delivery failure", err)
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 2 {
			t.Fatalf("held after unknown outcome = %+v, want 2", held)
		}
		// Direct PostMessage error carries errOutboxDeliveryUnknown.
		if perr := fake.client(fakeSlackChannel).PostMessage("direct", nil); !errors.Is(perr, errOutboxDeliveryUnknown) {
			t.Fatalf("direct accept-then-drop PostMessage err = %v, want errOutboxDeliveryUnknown", perr)
		}

		fake.mu.Lock()
		fake.postAcceptThenDrop = false
		fake.mu.Unlock()
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatalf("next pass after accept-then-drop: %v", err)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 1 {
			t.Fatalf("announcements = %d, want 1", n)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("held after automatic settlement = %+v, want none", held)
		}
	})

	t.Run("garbled 2xx after Slack accepted settles automatically on next pass", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)
		fake.mu.Lock()
		fake.postGarbled2xx = true
		fake.mu.Unlock()

		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0, &buf)
		if err == nil || !strings.Contains(err.Error(), "delivery failed: slack:") {
			t.Fatalf("garbled 2xx err = %v, want slack delivery failure", err)
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 2 {
			t.Fatalf("held after garbled 2xx = %+v, want 2", held)
		}
		if perr := fake.client(fakeSlackChannel).PostMessage("direct", nil); !errors.Is(perr, errOutboxDeliveryUnknown) {
			t.Fatalf("direct garbled 2xx PostMessage err = %v, want errOutboxDeliveryUnknown", perr)
		}

		fake.mu.Lock()
		fake.postGarbled2xx = false
		fake.mu.Unlock()
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatalf("next pass after garbled 2xx: %v", err)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 1 {
			t.Fatalf("announcements = %d, want 1", n)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("held = %+v, want none", held)
		}
	})

	t.Run("connection dropped before Slack accepted stays held (never guesses false)", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)
		fake.mu.Lock()
		fake.postDropBeforeSend = true
		fake.mu.Unlock()

		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0, &buf)
		if err == nil || !strings.Contains(err.Error(), "delivery failed: slack:") {
			t.Fatalf("drop-before-accept err = %v, want slack delivery failure", err)
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 2 {
			t.Fatalf("held after drop-before-accept = %+v, want 2", held)
		}

		fake.mu.Lock()
		fake.postDropBeforeSend = false
		fake.mu.Unlock()
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatalf("next pass: %v", err)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 0 {
			t.Fatalf("dispatched unknown delivery must stay held, got %d announcements", n)
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 2 {
			t.Fatalf("held = %+v, want 2", held)
		}
	})

	t.Run("fatal_error after Slack accepted is unknown and settles automatically on next pass", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)
		fake.mu.Lock()
		fake.postAcceptFatalErr = true
		fake.mu.Unlock()

		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0, &buf)
		if err == nil || !strings.Contains(err.Error(), "fatal_error") {
			t.Fatalf("fatal_error err = %v, want fatal_error", err)
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 2 {
			t.Fatalf("held after fatal_error = %+v, want 2", held)
		}
		if perr := fake.client(fakeSlackChannel).PostMessage("direct", nil); !errors.Is(perr, errOutboxDeliveryUnknown) {
			t.Fatalf("direct fatal_error PostMessage err = %v, want errOutboxDeliveryUnknown", perr)
		}
		// Empty error code on ok:false is also treated as unknown outcome.
		emptyErrPost := func(string, http.Header, []byte) ([]byte, error) { return []byte(`{"ok":false}`), nil }
		if perr := slackPostMessage(slackAPIBaseURL, fakeSlackToken, fakeSlackChannel, "empty-err", nil, emptyErrPost); !errors.Is(perr, errOutboxDeliveryUnknown) {
			t.Fatalf("empty ok:false error = %v, want errOutboxDeliveryUnknown", perr)
		}

		fake.mu.Lock()
		fake.postAcceptFatalErr = false
		fake.mu.Unlock()
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatalf("next pass after fatal_error: %v", err)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 1 {
			t.Fatalf("announcements = %d, want 1", n)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("held = %+v, want none", held)
		}
	})
}

func TestOutboxSlackReceiptsContract(t *testing.T) {
	t.Run("true only for matching metadata IDs and omits absent IDs", func(t *testing.T) {
		fake := newFakeSlackServer(t)
		inHeld := OutboxIntent{Surface: outboxDigestChannel(OutboxDestSlack), ItemID: "item-1", Status: "needs_you", ContentHash: "h1", RecordedAt: t0}
		inMissing := OutboxIntent{Surface: outboxDigestChannel(OutboxDestSlack), ItemID: "item-2", Status: "needs_you", ContentHash: "h2", RecordedAt: t0}
		inWrongEvent := OutboxIntent{Surface: outboxDigestChannel(OutboxDestSlack), ItemID: "item-3", Status: "needs_you", ContentHash: "h3", RecordedAt: t0}
		inWrongSurface := OutboxIntent{Surface: outboxDigestChannel(OutboxDestSlack), ItemID: "item-4", Status: "needs_you", ContentHash: "h4", RecordedAt: t0}

		sc := fake.client(fakeSlackChannel)
		if err := sc.PostMessage("hello", []OutboxIntent{inHeld}); err != nil {
			t.Fatal(err)
		}
		// Unrelated event_type, wrong surface, and malformed payload must be ignored.
		fake.addRawMessage(fakeSlackChannel, "other-event", map[string]any{
			"event_type":    "other_app_event",
			"event_payload": map[string]any{"surface": outboxDigestChannel(OutboxDestSlack), "effect_ids": []string{inWrongEvent.EffectID()}},
		})
		fake.addRawMessage(fakeSlackChannel, "wrong-surface", map[string]any{
			"event_type":    slackOutboxMetadataEventType,
			"event_payload": map[string]any{"surface": OutboxSurfaceDesk, "effect_ids": []string{inWrongSurface.EffectID()}},
		})
		fake.addRawMessage(fakeSlackChannel, "bad-payload", map[string]any{
			"event_type":    slackOutboxMetadataEventType,
			"event_payload": "not-an-object",
		})

		got, err := sc.OutboxReceipts([]string{inHeld.EffectID(), inMissing.EffectID(), inWrongEvent.EffectID(), inWrongSurface.EffectID()})
		if err != nil {
			t.Fatalf("OutboxReceipts: %v", err)
		}
		if len(got) != 1 || !got[inHeld.EffectID()] {
			t.Fatalf("OutboxReceipts = %+v, want only {%s: true} and all others omitted", got, inHeld.EffectID())
		}
		for _, omitted := range []string{inMissing.EffectID(), inWrongEvent.EffectID(), inWrongSurface.EffectID()} {
			if _, present := got[omitted]; present {
				t.Errorf("effect %s must be omitted, not vouched false", omitted)
			}
		}

		// Empty query performs zero API calls.
		_, _, beforeHist := fake.counts()
		if empty, err := sc.OutboxReceipts(nil); err != nil || len(empty) != 0 {
			t.Fatalf("empty OutboxReceipts = %v, %v", empty, err)
		}
		if _, _, afterHist := fake.counts(); afterHist != beforeHist {
			t.Fatalf("empty OutboxReceipts called conversations.history (%d -> %d)", beforeHist, afterHist)
		}
	})

	t.Run("DM user ID resolves via conversations.open before conversations.history", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)

		runOutboxSlackCrashHelper(t, state, "", "delivered", fake.apiBaseURL(), fakeSlackUser)
		if got := fake.stored(fakeSlackDM); len(got) != 1 {
			t.Fatalf("fake DM channel has %d messages, want 1", len(got))
		}

		// Missing im:write scope on conversations.open fails closed and leaves held.
		fake.mu.Lock()
		fake.openAPIError = "missing_scope"
		fake.openNeeded = "im:write"
		fake.mu.Unlock()
		deliv := fake.digestDelivery(fakeSlackUser, nil)
		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err == nil || !strings.Contains(err.Error(), "conversations.open: missing_scope") {
			t.Fatalf("missing im:write err = %v", err)
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 2 {
			t.Fatalf("held with missing im:write = %+v, want 2", held)
		}

		// With conversations.open succeeding, DM history settles with 1 announcement.
		fake.mu.Lock()
		fake.openAPIError = ""
		fake.openNeeded = ""
		fake.mu.Unlock()
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(2*time.Hour), &buf); err != nil {
			t.Fatalf("DM reconcile failed: %v", err)
		}
		if _, opens, histories := fake.counts(); opens != 2 || histories != 1 {
			t.Fatalf("counts opens=%d histories=%d, want 2 and 1", opens, histories)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackDM), "task-ask"); n != 1 {
			t.Fatalf("DM announcements = %d, want 1", n)
		}
		if held, _ := listOutboxHeld(""); len(held) != 0 {
			t.Fatalf("held = %+v, want none", held)
		}

		// Enterprise Grid W... user ID also resolves via conversations.open, while
		// direct D.../G... conversation IDs skip conversations.open.
		wIntent := OutboxIntent{Surface: outboxDigestChannel(OutboxDestSlack), ItemID: "w-item", Status: "needs_you", ContentHash: "hw", RecordedAt: t0}
		wClient := fake.client("W01FAKEUSER")
		if err := wClient.PostMessage("hi enterprise user", []OutboxIntent{wIntent}); err != nil {
			t.Fatal(err)
		}
		_, opensBefore, _ := fake.counts()
		gotW, err := wClient.OutboxReceipts([]string{wIntent.EffectID()})
		if err != nil || !gotW[wIntent.EffectID()] {
			t.Fatalf("W... OutboxReceipts = %v, %v", gotW, err)
		}
		if _, opensAfter, _ := fake.counts(); opensAfter != opensBefore+1 {
			t.Fatalf("W... should call conversations.open once: %d -> %d", opensBefore, opensAfter)
		}
		dClient := fake.client("D01FAKEWDM")
		gotD, err := dClient.OutboxReceipts([]string{wIntent.EffectID()})
		if err != nil || !gotD[wIntent.EffectID()] {
			t.Fatalf("D... OutboxReceipts = %v, %v", gotD, err)
		}
		if _, opensAfterD, _ := fake.counts(); opensAfterD != opensBefore+1 {
			t.Fatalf("D... should skip conversations.open: %d -> %d", opensBefore+1, opensAfterD)
		}
	})

	t.Run("pagination finds older messages, stops early when found, omits unfound beyond maxPages, and fails closed on bad cursors", func(t *testing.T) {
		fake := newFakeSlackServer(t)
		fake.mu.Lock()
		fake.historyPageOverride = 2
		fake.mu.Unlock()

		oldIntent := OutboxIntent{Surface: outboxDigestChannel(OutboxDestSlack), ItemID: "old", Status: "needs_you", ContentHash: "h-old", RecordedAt: t0}
		recentIntent := OutboxIntent{Surface: outboxDigestChannel(OutboxDestSlack), ItemID: "recent", Status: "needs_you", ContentHash: "h-recent", RecordedAt: t0.Add(time.Minute)}
		sc := fake.client(fakeSlackChannel)
		sc.pageLimit = 2
		sc.maxPages = 5
		if err := sc.PostMessage("first", []OutboxIntent{oldIntent}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 4; i++ {
			fake.addRawMessage(fakeSlackChannel, fmt.Sprintf("noise-%d", i), nil)
		}
		if err := sc.PostMessage("latest", []OutboxIntent{recentIntent}); err != nil {
			t.Fatal(err)
		}
		// 6 messages total, page size 2 -> recentIntent on page 1, oldIntent on page 3.
		got, err := sc.OutboxReceipts([]string{oldIntent.EffectID()})
		if err != nil || !got[oldIntent.EffectID()] {
			t.Fatalf("paginated OutboxReceipts = %v, %v", got, err)
		}
		if _, _, h := fake.counts(); h != 3 {
			t.Fatalf("history pages fetched = %d, want 3", h)
		}

		// Bounded scan (maxPages=2 with 6 messages) omits oldIntent (beyond page 2)
		// without erroring, and preserves page-1 confirmed receipts in a mixed batch.
		scShort := fake.client(fakeSlackChannel)
		scShort.pageLimit = 2
		scShort.maxPages = 2
		gotOld, err := scShort.OutboxReceipts([]string{oldIntent.EffectID()})
		if err != nil || len(gotOld) != 0 {
			t.Fatalf("bounded scan for unfound ID = %v, %v; want empty map and nil error", gotOld, err)
		}
		gotMixed, err := scShort.OutboxReceipts([]string{recentIntent.EffectID(), oldIntent.EffectID()})
		if err != nil || len(gotMixed) != 1 || !gotMixed[recentIntent.EffectID()] {
			t.Fatalf("bounded mixed batch = %v, %v; want only recentIntent=true", gotMixed, err)
		}
		if _, present := gotMixed[oldIntent.EffectID()]; present {
			t.Fatalf("unfound ID beyond maxPages must be omitted, not false: %v", gotMixed)
		}

		// has_more with empty next_cursor fails closed.
		fake.mu.Lock()
		fake.historyEmptyCursor = true
		fake.mu.Unlock()
		if _, err := sc.OutboxReceipts([]string{oldIntent.EffectID()}); err == nil || !strings.Contains(err.Error(), "empty next_cursor") {
			t.Fatalf("empty cursor err = %v", err)
		}
		fake.mu.Lock()
		fake.historyEmptyCursor = false
		fake.historyRepeatCursor = true
		fake.mu.Unlock()
		if _, err := sc.OutboxReceipts([]string{oldIntent.EffectID()}); err == nil || !strings.Contains(err.Error(), "repeated pagination cursor") {
			t.Fatalf("repeated cursor err = %v", err)
		}
	})

	t.Run("within outboxReceiptGrace does not query Slack and stays held", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)

		runOutboxSlackCrashHelper(t, state, "", "delivered", fake.apiBaseURL(), fakeSlackChannel)

		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(10*time.Second), &buf); err != nil {
			t.Fatalf("pass within grace: %v", err)
		}
		if _, _, histories := fake.counts(); histories != 0 {
			t.Fatalf("conversations.history called %d times inside 30s grace, want 0", histories)
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 2 {
			t.Fatalf("held inside grace = %+v, want 2", held)
		}
	})

	t.Run("errors never leak the bearer token", func(t *testing.T) {
		fake := newFakeSlackServer(t)
		fake.mu.Lock()
		fake.historyUnavailable = true
		fake.mu.Unlock()
		sc := fake.client(fakeSlackChannel)
		_, err := sc.OutboxReceipts([]string{"deadbeef"})
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), fakeSlackToken) {
			t.Fatalf("error leaked token: %v", err)
		}
	})
}

// A channel whose history exceeds maxPages*pageLimit (e.g. >2,000 messages in
// production) must still recover pre-send crashes, keep unfound dispatched
// intents held without wedging future Slack digests, and settle confirmed
// page-1 receipts in mixed batches.
func TestOutboxSlackDeepHistoryChannelNeverWedges(t *testing.T) {
	newBoundedDelivery := func(fake *fakeSlackServer) (*slackOutboxClient, digestDelivery) {
		fake.mu.Lock()
		fake.historyPageOverride = 2
		fake.mu.Unlock()
		for i := 0; i < 6; i++ {
			fake.addRawMessage(fakeSlackChannel, fmt.Sprintf("old-history-%d", i), nil)
		}
		sc := fake.client(fakeSlackChannel)
		sc.pageLimit = 2
		sc.maxPages = 2 // scans 4 of 6+ messages -> hits maxPages with has_more=true
		return sc, digestDelivery{
			slackEffects:      sc.PostMessage,
			slackReceipts:     sc,
			slackPreSendFence: true,
		}
	}

	t.Run("pre-send SIGKILL releases and sends once on deep-history channel", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)
		_, deliv := newBoundedDelivery(fake)

		runOutboxSlackCrashHelper(t, state, "", "intent-committed", fake.apiBaseURL(), fakeSlackChannel)

		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatalf("digest after pre-send crash on deep-history channel: %v", err)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 1 {
			t.Fatalf("announcements = %d, want 1", n)
		}
		if held, err := listOutboxHeld(""); err != nil || len(held) != 0 {
			t.Fatalf("held = %+v (err=%v), want none", held, err)
		}
		if got := loadDigestState(); !got.At.Equal(t0.Add(time.Hour)) {
			t.Fatalf("digest state did not advance: %v", got.At)
		}
	})

	t.Run("dispatched-but-unseen send stays held without wedging Slack digest", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "state")
		t.Setenv("QUARTERMASTER_STATE_DIR", state)
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)
		_, deliv := newBoundedDelivery(fake)

		runOutboxSlackCrashHelper(t, state, "", "send-dispatched", fake.apiBaseURL(), fakeSlackChannel)

		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatalf("digest wedged on dispatched-unseen intent in deep-history channel: %v", err)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 0 {
			t.Fatalf("dispatched-unseen intent must not resend: announcements=%d", n)
		}
		if held, err := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); err != nil || len(held) != 2 {
			t.Fatalf("held = %+v (err=%v), want 2", held, err)
		}
		if got := loadDigestState(); !got.At.Equal(t0.Add(time.Hour)) {
			t.Fatalf("digest state did not advance: %v", got.At)
		}
	})

	t.Run("mixed batch settles page-1 confirmed receipt and keeps unfound dispatched intent held", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		fake := newFakeSlackServer(t)
		sc, _ := newBoundedDelivery(fake)

		ch := outboxDigestChannel(OutboxDestSlack)
		confirmed := OutboxIntent{Surface: ch, ItemID: "item-confirmed", Status: "needs_you", ContentHash: "h1", RecordedAt: t0}
		unseen := OutboxIntent{Surface: ch, ItemID: "item-unseen", Status: "needs_you", ContentHash: "h2", RecordedAt: t0}
		if err := sc.PostMessage("delivered earlier", []OutboxIntent{confirmed}); err != nil {
			t.Fatal(err)
		}
		if err := withOutboxLedgerLock(func() error {
			l, err := loadOutboxLedger()
			if err != nil {
				return err
			}
			putOutboxIntent(&l, confirmed, t0)
			putOutboxIntent(&l, unseen, t0)
			return saveOutboxLedgerLocked(l)
		}); err != nil {
			t.Fatal(err)
		}

		rec, rel, err := reconcileOutboxReceipts(ch, sc, t0.Add(time.Hour))
		if err != nil || rec != 1 || rel != 0 {
			t.Fatalf("reconcile mixed batch = rec=%d rel=%d err=%v, want 1, 0, nil", rec, rel, err)
		}
		held, err := listOutboxHeld(ch)
		if err != nil || len(held) != 1 || held[0].ItemID != "item-unseen" {
			t.Fatalf("held after mixed batch = %+v (err=%v), want only item-unseen", held, err)
		}
		l, _ := loadOutboxLedger()
		if _, ok := l.Channels[ch].Entries["item-confirmed"]; !ok {
			t.Fatalf("item-confirmed was not recorded delivered: %+v", l.Channels[ch])
		}
	})
}

func TestOutboxSlackWebhookRemainsUnqualifiedAndMetadataBudget(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	if sc := newSlackOutboxClientFromEnv(env(map[string]string{envSlackWebhook: "https://hooks.slack.test/T/B/x"})); sc != nil {
		t.Fatalf("webhook must remain unqualified, got %+v", sc)
	}
	if sc := newSlackOutboxClientFromEnv(env(map[string]string{
		envSlackWebhook: "https://hooks.slack.test/T/B/x",
		envSlackToken:   fakeSlackToken,
		envSlackChannel: fakeSlackChannel,
	})); sc != nil {
		t.Fatalf("webhook takes precedence over bot token and must remain unqualified, got %+v", sc)
	}
	if sc := newSlackOutboxClientFromEnv(env(map[string]string{envSlackToken: fakeSlackToken})); sc != nil {
		t.Fatalf("token without channel must return nil, got %+v", sc)
	}
	sc := newSlackOutboxClientFromEnv(env(map[string]string{envSlackToken: fakeSlackToken, envSlackChannel: fakeSlackChannel}))
	if sc == nil || sc.token != fakeSlackToken || sc.channel != fakeSlackChannel || sc.apiBaseURL != slackAPIBaseURL {
		t.Fatalf("bot env client = %+v", sc)
	}
	ld := liveDigestDelivery(env(map[string]string{envSlackToken: fakeSlackToken, envSlackChannel: fakeSlackChannel}))
	if ld.slackEffects == nil || ld.slackReceipts == nil || !ld.slackPreSendFence {
		t.Fatalf("liveDigestDelivery did not wire qualified Slack: %+v", ld)
	}
	ldHook := liveDigestDelivery(env(map[string]string{envSlackWebhook: "https://hooks.slack.test/T/B/x"}))
	if ldHook.slackEffects != nil || ldHook.slackReceipts != nil || ldHook.slackPreSendFence || ldHook.slack == nil {
		t.Fatalf("liveDigestDelivery webhook must stay unqualified: %+v", ldHook)
	}

	// Metadata size budget: 50 effects fit within 4,000 bytes; 70 effects exceed
	// 4,000 bytes and omit metadata cleanly rather than sending oversized JSON.
	makeIntents := func(n int) []OutboxIntent {
		out := make([]OutboxIntent, n)
		for i := range n {
			out[i] = OutboxIntent{
				Surface:     outboxDigestChannel(OutboxDestSlack),
				ItemID:      fmt.Sprintf("item-%d", i),
				Status:      "needs_you",
				ContentHash: fmt.Sprintf("hash-%d", i),
				RecordedAt:  t0,
			}
		}
		return out
	}
	fitMeta := slackOutboxMetadata(outboxDigestChannel(OutboxDestSlack), makeIntents(50))
	if fitMeta == nil || len(fitMeta.EventPayload.EffectIDs) != 50 {
		t.Fatalf("50 effects should fit in 4000B Slack metadata, got %+v", fitMeta)
	}
	rawFit, err := json.Marshal(fitMeta)
	if err != nil || len(rawFit) > slackMetadataMaxBytes {
		t.Fatalf("50-effect metadata len=%d (err=%v), want <= %d", len(rawFit), err, slackMetadataMaxBytes)
	}
	if overMeta := slackOutboxMetadata(outboxDigestChannel(OutboxDestSlack), makeIntents(70)); overMeta != nil {
		t.Fatalf("70-effect metadata exceeded 4000B and should return nil, got %+v", overMeta)
	}

	// Oversized effect batch posts cleanly without metadata (no warning/error);
	// a response with ok:true and metadata warnings also returns nil (never resends).
	fake := newFakeSlackServer(t)
	scFake := fake.client(fakeSlackChannel)
	if err := scFake.PostMessage("huge digest", makeIntents(70)); err != nil {
		t.Fatalf("70-effect PostMessage failed: %v", err)
	}
	if stored := fake.stored(fakeSlackChannel); len(stored) != 1 || len(stored[0].Metadata) != 0 {
		t.Fatalf("70-effect PostMessage should omit metadata, got %+v", stored)
	}
	warnPost := func(string, http.Header, []byte) ([]byte, error) {
		return []byte(`{"ok":true,"response_metadata":{"warnings":["metadata_too_large"]}}`), nil
	}
	if err := slackPostMessage(slackAPIBaseURL, fakeSlackToken, fakeSlackChannel, "warn", makeIntents(1), warnPost); err != nil {
		t.Fatalf("ok:true with metadata warning must not fail/resend: %v", err)
	}
}

// TestOutboxSlackReceiptsOnPostgres proves qualified Slack SIGKILL recovery
// (post-send settlement, pre-send release, and unavailable receiver staying
// held) on a private ephemeral Postgres cluster, confirming day_count=2 staged
// rows round-trip through qm_core.outbox_ledger_entries cleanly.
func TestOutboxSlackReceiptsOnPostgres(t *testing.T) {
	closeRuntimeStores()
	t.Cleanup(closeRuntimeStores)

	fx := newEphemeralStoreFixture(t)
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	adminDB, err := postgres.Open(ctx, postgres.Config{
		SocketDir: fx.paths.SocketDir, Port: fx.paths.Port, Database: fx.paths.Database,
		ExpectedInstallationID: initRes.InstallationID, ExpectedPGData: fx.paths.PGData,
	})
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	if _, err := adminDB.Migrate(ctx); err != nil {
		adminDB.Close()
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-slack-outbox"); err != nil {
		adminDB.Close()
		t.Fatalf("EnsureIdentity: %v", err)
	}
	adminDB.Close()

	cfgDir := filepath.Join(fx.root, "qm-cfg")
	beadsDir := filepath.Join(fx.root, "legacy-beads")
	for _, d := range []string{cfgDir, beadsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfgBody := fmt.Sprintf(`repo = %q
beads_dir = %q
operator = "alice"

[store]
backend = "postgres"
data_dir = %q
pgdata = %q
config_dir = %q
backup_dir = %q
socket_dir = %q
database = %q
port = %d
`, fx.root, beadsDir, fx.flags.dataDir, fx.paths.PGData, fx.flags.configDir, fx.flags.backupDir, fx.flags.socketDir, fx.flags.database, fx.flags.port)
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", fx.stateDir)
	t.Setenv(storeBackendEnv, "")
	if _, ok, err := openRuntimePG(ctx); err != nil || !ok {
		t.Fatalf("openRuntimePG: ok=%v err=%v", ok, err)
	}

	t.Run("SIGKILL after send settles from fake Slack on Postgres", func(t *testing.T) {
		resetDigestOutbox(t)
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)

		runOutboxSlackCrashHelper(t, fx.stateDir, cfgDir, "delivered", fake.apiBaseURL(), fakeSlackChannel)

		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err != nil {
			t.Fatalf("digest after PG delivered crash: %v", err)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 1 {
			t.Fatalf("announcements = %d, want 1", n)
		}
		if held, err := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); err != nil || len(held) != 0 {
			t.Fatalf("held = %+v (err=%v), want none", held, err)
		}
		rows := fx.execSQL(t, `SELECT channel || ' ' || item_id FROM qm_core.outbox_ledger_entries WHERE channel LIKE '%slack%' ORDER BY 1`)
		if !strings.Contains(rows, "digest/slack task-ask") || strings.Contains(rows, "intent:digest/slack") {
			t.Fatalf("unexpected PG ledger rows:\n%s", rows)
		}
	})

	t.Run("pre-send SIGKILL persists staged day_count=2 on Postgres and releases once available", func(t *testing.T) {
		resetDigestOutbox(t)
		seedDigestBaseline(t)
		fake := newFakeSlackServer(t)

		runOutboxSlackCrashHelper(t, fx.stateDir, cfgDir, "intent-committed", fake.apiBaseURL(), fakeSlackChannel)

		rows := fx.execSQL(t, `SELECT channel || ' ' || day_count FROM qm_core.outbox_ledger_entries WHERE channel = 'intent:digest/slack' ORDER BY 1`)
		if !strings.Contains(rows, "intent:digest/slack 2") {
			t.Fatalf("expected staged day_count=2 row in Postgres:\n%s", rows)
		}
		// Restore-floor reader sees staged day_count=2 intents with identical
		// EffectIDs, and standalone OutboxReceipts omits absent IDs (never false).
		roDB, err := postgres.Open(ctx, postgres.Config{
			SocketDir: fx.paths.SocketDir, Port: fx.paths.Port, Database: fx.paths.Database,
			ExpectedInstallationID: initRes.InstallationID, ExpectedPGData: fx.paths.PGData,
		})
		if err != nil {
			t.Fatalf("open roDB: %v", err)
		}
		tx, err := roDB.Pool().Begin(ctx)
		if err != nil {
			roDB.Close()
			t.Fatal(err)
		}
		pgRecs, err := postgres.ReadOutboxDeliveryRecords(ctx, tx)
		_ = tx.Rollback(ctx)
		roDB.Close()
		if err != nil || len(pgRecs) != 2 {
			t.Fatalf("ReadOutboxDeliveryRecords = %+v (err=%v), want 2 held records", pgRecs, err)
		}
		standaloneGot, err := fake.client(fakeSlackChannel).OutboxReceipts([]string{pgRecs[0].EffectID, pgRecs[1].EffectID})
		if err != nil || len(standaloneGot) != 0 {
			t.Fatalf("standalone OutboxReceipts on unsent staged rows = %+v (err=%v), want empty (omitted, never false)", standaloneGot, err)
		}
		// Unavailable receiver keeps staged rows held.
		fake.mu.Lock()
		fake.historyUnavailable = true
		fake.mu.Unlock()
		deliv := fake.digestDelivery(fakeSlackChannel, nil)
		var buf bytes.Buffer
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(time.Hour), &buf); err == nil {
			t.Fatal("expected error while fake Slack unavailable")
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 2 {
			t.Fatalf("held during outage = %+v, want 2", held)
		}

		// Recovery releases staged intents and sends once.
		fake.mu.Lock()
		fake.historyUnavailable = false
		fake.mu.Unlock()
		if err := runDigestWith(Config{Repo: "/r"}, outboxDigestEnv(), deliv, "slack", false, false, t0.Add(2*time.Hour), &buf); err != nil {
			t.Fatalf("digest after recovery on PG: %v", err)
		}
		if n := countDigestAnnouncements(fake.texts(fakeSlackChannel), "task-ask"); n != 1 {
			t.Fatalf("announcements = %d, want 1", n)
		}
		if held, _ := listOutboxHeld(outboxDigestChannel(OutboxDestSlack)); len(held) != 0 {
			t.Fatalf("held after recovery = %+v, want none", held)
		}
	})
}
