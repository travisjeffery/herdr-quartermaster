package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// qmpCatalogWant is the error table of the protocol design, written out
// here independently of qmpCatalog: every code, its HTTP status, CLI exit
// status and whether the same request may succeed later.
var qmpCatalogWant = map[qmpCode]qmpCodeSpec{
	"invalid_request":       {400, 10, false},
	"invalid_result":        {400, 10, false},
	"invalid_option":        {400, 10, false},
	"unsupported_version":   {400, 10, false},
	"not_found":             {404, 11, false},
	"key_conflict":          {409, 12, false},
	"invalid_transition":    {409, 12, false},
	"already_admitted":      {409, 12, false},
	"effect_indeterminate":  {409, 12, false},
	"close_unproven":        {409, 12, false},
	"pending_obligation":    {409, 12, false},
	"decision_already_open": {409, 12, false},
	"decision_revised":      {409, 12, false},
	"decision_not_open":     {409, 12, false},
	"already_answered":      {409, 12, false},
	"nonce_spent":           {409, 12, false},
	"worker_working":        {409, 12, false},
	"lease_held":            {409, 12, true},
	"decision_expired":      {410, 13, false},
	"message_expired":       {410, 13, false},
	"cursor_invalid":        {400, 10, false},
	"cursor_expired":        {410, 13, false},
	"nonce_expired":         {410, 13, false},
	"not_authorized":        {403, 14, false},
	"above_level":           {403, 14, false},
	"unavailable":           {503, 15, true},
	"unsupported_authority": {503, 15, false},
}

func TestQMPErrorCatalog(t *testing.T) {
	codes := slices.Sorted(maps.Keys(qmpCatalog))
	want := slices.Sorted(maps.Keys(qmpCatalogWant))
	if !slices.Equal(codes, want) {
		t.Fatalf("catalog codes = %v\nwant %v", codes, want)
	}
	for _, code := range codes {
		spec := qmpCatalog[code]
		t.Run(string(code), func(t *testing.T) {
			// Exits 0-6 keep today's meanings (1 any error; with --wait 3
			// blocked, 4 needs the operator, 5 canceled, 6 timeout), so
			// a protocol code never uses one.
			if spec.Exit <= 6 {
				t.Fatalf("exit %d collides with an existing exit status (0-6)", spec.Exit)
			}
			if spec.Exit < 10 || spec.Exit > 15 {
				t.Fatalf("exit %d is outside the protocol's 10-15", spec.Exit)
			}
			if spec != qmpCatalogWant[code] {
				t.Fatalf("spec = %+v, want %+v", spec, qmpCatalogWant[code])
			}
			if http.StatusText(spec.HTTP) == "" || spec.HTTP < 400 {
				t.Fatalf("HTTP %d is not an error status", spec.HTTP)
			}
			e := qmpErr(code, map[string]any{"field": "x"}, "act on %s", "this")
			if e.HTTPStatus() != spec.HTTP || e.ExitCode() != spec.Exit || e.Retryable != spec.Retryable {
				t.Fatalf("error = %d/%d/%v, want %+v", e.HTTPStatus(), e.ExitCode(), e.Retryable, spec)
			}
			if e.Error() != string(code)+": act on this" {
				t.Fatalf("Error() = %q", e.Error())
			}
			b, err := e.MarshalEnvelope()
			if err != nil {
				t.Fatal(err)
			}
			var env map[string]json.RawMessage
			if err := json.Unmarshal(b, &env); err != nil {
				t.Fatal(err)
			}
			if got := slices.Sorted(maps.Keys(env)); !slices.Equal(got, []string{"error", "v"}) || string(env["v"]) != "1" {
				t.Fatalf("envelope = %s", b)
			}
			var obj map[string]any
			if err := json.Unmarshal(env["error"], &obj); err != nil {
				t.Fatal(err)
			}
			if got := slices.Sorted(maps.Keys(obj)); !slices.Equal(got, []string{"code", "details", "message", "retryable"}) {
				t.Fatalf("error object keys = %v", got)
			}
			if obj["code"] != string(code) || obj["message"] != "act on this" || obj["retryable"] != spec.Retryable {
				t.Fatalf("error object = %s", env["error"])
			}
			// The CLI: an exit status, with the object on stdout under --json.
			var out bytes.Buffer
			xerr := qmpExit(fmt.Errorf("wrapped: %w", e), true, &out)
			var ee *exitError
			if !errors.As(xerr, &ee) || ee.code != spec.Exit || ee.err != nil {
				t.Fatalf("qmpExit --json = %#v", xerr)
			}
			if strings.TrimSpace(out.String()) != string(b) {
				t.Fatalf("--json printed %q, want %s", out.String(), b)
			}
			xerr = qmpExit(e, false, &out)
			if !errors.As(xerr, &ee) || ee.code != spec.Exit || !errors.Is(xerr, e) {
				t.Fatalf("qmpExit = %#v", xerr)
			}
		})
	}
	// Details are omitted when empty.
	b, _ := qmpErr(qmpNotFound, nil, "no such decision").MarshalEnvelope()
	if string(b) != `{"v":1,"error":{"code":"not_found","message":"no such decision","retryable":false}}` {
		t.Fatalf("no-details envelope = %s", b)
	}
	// An error that is not a protocol error exits 1, as today.
	plain := errors.New("plain")
	if got := qmpExit(plain, true, &bytes.Buffer{}); got != plain {
		t.Fatalf("plain error became %#v", got)
	}
	// A code outside the catalog cannot be built.
	defer func() {
		if recover() == nil {
			t.Fatal("qmpErr accepted a code outside the catalog")
		}
	}()
	qmpErr("made_up", nil, "x")
}

// The design's own example error, byte for byte.
func TestQMPErrorGolden(t *testing.T) {
	e := qmpErr(qmpDecisionRevised, map[string]any{
		"decision": "dec-7f3a9c0b1d2e", "current_rev": 3,
		"changed": []string{"details"}, "authorization_changed": false,
	}, "task-14's question was revised after you read it (rev 2 -> 3). Read it again and answer rev 3.")
	b, err := e.MarshalEnvelope()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/protocol/error_decision_revised.json")
	if err != nil {
		t.Fatal(err)
	}
	var got, exp any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &exp); err != nil {
		t.Fatal(err)
	}
	gb, _ := canonicalJSON(got)
	eb, _ := canonicalJSON(exp)
	if !bytes.Equal(gb, eb) {
		t.Fatalf("got  %s\nwant %s", gb, eb)
	}
}

func qmpCodeOf(err error) qmpCode {
	if qe, ok := asQMPError(err); ok {
		return qe.Code
	}
	return ""
}

func TestQMPVersion(t *testing.T) {
	type req struct {
		V    int    `json:"v"`
		Goal string `json:"goal"`
	}
	var r req
	if err := qmpDecode([]byte(`{"v":1,"goal":"g","added_later":true}`), &r); err != nil || r.Goal != "g" {
		t.Fatalf("v1 with an unknown field: %+v, %v", r, err)
	}
	err := qmpDecode([]byte(`{"v":2,"goal":"g"}`), &r)
	if qmpCodeOf(err) != qmpUnsupportedVersion {
		t.Fatalf("v2: %v", err)
	}
	qe, _ := asQMPError(err)
	if got := fmt.Sprint(qe.Details["supported"]); got != "[1]" {
		t.Fatalf("supported = %s", got)
	}
	for _, raw := range []string{`{"goal":"g"}`, `not json`, `{"v":1,"goal":7}`, `[1]`} {
		if err := qmpDecode([]byte(raw), &r); qmpCodeOf(err) != qmpInvalidRequest {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestQMPText(t *testing.T) {
	if s, err := qmpText("summary", "Opened the PR; nothing merged.", 40); err != nil || s != "Opened the PR; nothing merged." {
		t.Fatalf("%q, %v", s, err)
	}
	for _, bad := range []string{"a\x00b", string([]byte{0xff, 0xfe}), strings.Repeat("é", 41)} {
		_, err := qmpText("summary", bad, 40)
		qe, ok := asQMPError(err)
		if !ok || qe.Code != qmpInvalidRequest || qe.Details["field"] != "summary" {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := qmpText("text", strings.Repeat("x", 100000), 0); err != nil {
		t.Fatalf("uncapped field refused: %v", err)
	}
	at, err := qmpParseTime("not_after", "2027-01-05T13:20:00-05:00")
	if err != nil || !at.Equal(time.Date(2027, 1, 5, 18, 20, 0, 0, time.UTC)) || at.Location() != time.UTC {
		t.Fatalf("%v, %v", at, err)
	}
	if _, err := qmpParseTime("not_after", "tomorrow"); qmpCodeOf(err) != qmpInvalidRequest {
		t.Fatalf("bad time: %v", err)
	}
}

func TestQMPIDs(t *testing.T) {
	seen := map[string]bool{}
	for _, kind := range []string{"dec", "msg", "sig", "lse", "evt"} {
		for range 50 {
			id, err := qmpNewID(kind)
			if err != nil {
				t.Fatal(err)
			}
			if len(id) != len(kind)+1+12 || !strings.HasPrefix(id, kind+"-") || !qmpValidID(kind, id) || !qmpValidID("", id) {
				t.Fatalf("id %q", id)
			}
			if seen[id] {
				t.Fatalf("duplicate id %q", id)
			}
			seen[id] = true
		}
	}
	if _, err := qmpNewID("dlg"); err == nil {
		t.Fatal("minted an id of an unknown kind")
	}
	for _, bad := range []string{"dec-0A1B2C3D4E5F", "dec-0a1b2c3d4e5", "dec-0a1b2c3d4e5f0", "dlg-0a1b2c3d4e5f", "0a1b2c3d4e5f", "dec_0a1b2c3d4e5f"} {
		if qmpValidID("", bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	if qmpValidID("msg", "dec-0a1b2c3d4e5f") {
		t.Fatal("accepted a decision id as a message id")
	}
	restore := qmpRandRead
	qmpRandRead = func(b []byte) (int, error) { return 0, errors.New("no entropy") }
	defer func() { qmpRandRead = restore }()
	if _, err := qmpNewID("dec"); err == nil {
		t.Fatal("minted an id without randomness")
	}
}

// qmpTestReq is a request as a noun would send it.
type qmpTestReq struct {
	V    int    `json:"v"`
	Key  string `json:"key,omitempty"`
	By   string `json:"by,omitempty"`
	At   string `json:"at,omitempty"`
	To   string `json:"to"`
	Text string `json:"text"`
}

type qmpTestResult struct {
	ID    string `json:"id"`
	State string `json:"state"`
	N     int    `json:"n"`
}

func TestQMPKeyDigest(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	now := time.Date(2027, 1, 5, 17, 24, 0, 0, time.UTC)
	var calls atomic.Int32
	send := func(id string) (qmpTestResult, error) {
		n := int(calls.Add(1))
		return qmpTestResult{ID: id, State: "held", N: n}, nil
	}
	req := qmpTestReq{V: 1, Key: "grant-active-0105", By: "coordinator", To: "task-21", Text: "The grant is active until 18:24Z."}

	first, deduped, err := qmpIdempotent(qmpFamilyMessage, req.Key, req, qmpIDMessage, now, send)
	if err != nil || deduped || !qmpValidID(qmpIDMessage, first.ID) || first.N != 1 {
		t.Fatalf("first: %+v, %v, %v", first, deduped, err)
	}
	path := qmpKeyPath(qmpFamilyMessage, req.Key)
	if filepath.Base(path) != sha256Hex([]byte(req.Key))+".json" || filepath.Base(filepath.Dir(path)) != "message" {
		t.Fatalf("key record at %s", path)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key record: %v, %v", fi, err)
	}
	stored, _ := os.ReadFile(path)

	// Same key and request (only who sent it and when differ): the stored
	// result, deduped, and no second side effect.
	again := req
	again.By, again.At = "operator", "2027-01-05T17:30:00Z"
	got, deduped, err := qmpIdempotent(qmpFamilyMessage, again.Key, again, qmpIDMessage, now.Add(time.Minute), send)
	if err != nil || !deduped || got != first || calls.Load() != 1 {
		t.Fatalf("repeat: %+v, deduped=%v, calls=%d, %v", got, deduped, calls.Load(), err)
	}

	// Same key, different request: key_conflict, nothing changes.
	other := req
	other.Text = "The grant has ended."
	_, deduped, err = qmpIdempotent(qmpFamilyMessage, other.Key, other, qmpIDMessage, now, send)
	if qe, ok := asQMPError(err); !ok || qe.Code != qmpKeyConflict || qe.ExitCode() != 12 || qe.Details["id"] != first.ID || deduped {
		t.Fatalf("conflict: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, stored) || calls.Load() != 1 {
		t.Fatalf("a conflict changed the record or ran the request")
	}

	// The key is scoped to its family.
	if _, deduped, err := qmpIdempotent(qmpFamilySignal, req.Key, other, qmpIDSignal, now, send); err != nil || deduped {
		t.Fatalf("same key in another family: %v, %v", deduped, err)
	}

	// Keys failing ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ are refused before
	// anything runs.
	before := calls.Load()
	for _, bad := range []string{"-lead", ".lead", "_lead", "has space", "slash/key", "ünï", strings.Repeat("k", 65), "new\nline", "a:b"} {
		_, _, err := qmpIdempotent(qmpFamilyMessage, bad, req, qmpIDMessage, now, send)
		if qe, ok := asQMPError(err); !ok || qe.Code != qmpInvalidRequest || qe.Details["field"] != "key" || qe.ExitCode() != 10 {
			t.Errorf("key %q: %v", bad, err)
		}
	}
	if calls.Load() != before {
		t.Fatal("an invalid key ran the request")
	}
	for _, good := range []string{"a", "A.b_c-1", "tap-9f2c", strings.Repeat("k", 64), "0..1"} {
		if err := qmpCheckKey(good); err != nil {
			t.Errorf("key %q refused: %v", good, err)
		}
	}

	// No key: no dedupe and no record.
	keysBefore := qmpCountKeyFiles(t, qmpKeysDir())
	for range 2 {
		if _, deduped, err := qmpIdempotent(qmpFamilyMessage, "", req, qmpIDMessage, now, send); err != nil || deduped {
			t.Fatalf("no key: %v, %v", deduped, err)
		}
	}
	if qmpCountKeyFiles(t, qmpKeysDir()) != keysBefore {
		t.Fatal("an unkeyed request wrote a key record")
	}

	if _, _, err := qmpIdempotent(qmpFamilyRun, "k", req, "", now, send); err == nil {
		t.Fatal("run keys belong to their stores, not this index")
	}
}

func qmpCountKeyFiles(t *testing.T, root string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".json") {
			n++
		}
		return nil
	})
	return n
}

func TestQMPKeyDigestIgnoresSenderAndTime(t *testing.T) {
	a, err := qmpRequestDigest(qmpTestReq{V: 1, Key: "k1", By: "worker", At: "x", To: "b", Text: "t"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := qmpRequestDigest(map[string]any{"v": 1, "to": "b", "text": "t", "key": "k2", "by": "human", "at": "y"})
	if a != b || len(a) != 64 {
		t.Fatalf("digests differ: %s %s", a, b)
	}
	c, _ := qmpRequestDigest(qmpTestReq{V: 1, To: "b", Text: "t "})
	if c == a {
		t.Fatal("different text, same digest")
	}
	// Integers past float64's exact range stay distinct.
	type big struct {
		V     int    `json:"v"`
		Fence uint64 `json:"fencing"`
	}
	b1, _ := qmpRequestDigest(big{1, 9007199254740993})
	b2, _ := qmpRequestDigest(big{1, 9007199254740992})
	if b1 == b2 {
		t.Fatal("two integers above 2^53 digest the same")
	}
	// Not escaped for HTML, and key order does not matter.
	h1, _ := qmpRequestDigest(map[string]any{"v": 1, "text": "<a & b>", "to": "x"})
	h2, _ := qmpRequestDigest(json.RawMessage(`{"to":"x","text":"<a & b>","v":1}`))
	if h1 != h2 || h1 != sha256Hex([]byte(`{"text":"<a & b>","to":"x","v":1}`)) {
		t.Fatalf("canonical form: %s %s", h1, h2)
	}
	for _, notObject := range []any{[]int{1}, nil, "s", 3} {
		if _, err := qmpRequestDigest(notObject); err == nil {
			t.Errorf("digested %v, which is not an object", notObject)
		}
	}
}

// A refused request changes nothing, so its key stays free for a corrected
// one.
func TestQMPKeyDigestRefusalLeavesKeyUnbound(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	req := qmpTestReq{V: 1, Key: "answer-1", To: "dec-0a1b2c3d4e5f@1", Text: "o1"}
	_, _, err := qmpIdempotent(qmpFamilyDecisionAnswer, req.Key, req, "", time.Time{}, func(string) (qmpTestResult, error) {
		return qmpTestResult{}, qmpErr(qmpDecisionRevised, map[string]any{"current_rev": 2}, "revised")
	})
	if qmpCodeOf(err) != qmpDecisionRevised {
		t.Fatalf("refusal: %v", err)
	}
	if _, err := os.Stat(qmpKeyPath(qmpFamilyDecisionAnswer, req.Key)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refusal bound the key: %v", err)
	}
	req.To = "dec-0a1b2c3d4e5f@2"
	got, deduped, err := qmpIdempotent(qmpFamilyDecisionAnswer, req.Key, req, "", time.Time{}, func(id string) (qmpTestResult, error) {
		if id != "" {
			t.Errorf("no id kind, got id %q", id)
		}
		return qmpTestResult{State: "answered"}, nil
	})
	if err != nil || deduped || got.State != "answered" {
		t.Fatalf("corrected: %+v, %v, %v", got, deduped, err)
	}
}

// A crash after the binding and before the stored result leaves the key
// pending; the next request with it finishes under the same id.
func TestQMPKeyDigestResumesPending(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	req := qmpTestReq{V: 1, Key: "relay-7", To: "task-3", Text: "go"}
	digest, _ := qmpRequestDigest(req)
	pending := qmpKeyRecord{V: 1, Family: qmpFamilyMessage, Key: req.Key, RequestDigest: digest, ID: "msg-41c0d2a9b7e3", State: qmpKeyPending, CreatedAt: time.Now().UTC()}
	if err := writeQMPKey(pending); err != nil {
		t.Fatal(err)
	}
	var ids []string
	do := func(id string) (qmpTestResult, error) {
		ids = append(ids, id)
		return qmpTestResult{ID: id, State: "delivered"}, nil
	}
	got, deduped, err := qmpIdempotent(qmpFamilyMessage, req.Key, req, qmpIDMessage, time.Time{}, do)
	if err != nil || deduped || got.ID != "msg-41c0d2a9b7e3" || !slices.Equal(ids, []string{"msg-41c0d2a9b7e3"}) {
		t.Fatalf("resume: %+v, %v, %v, %v", got, deduped, err, ids)
	}
	rec, err := readQMPKey(qmpFamilyMessage, req.Key)
	if err != nil || rec.State != qmpKeyDone || rec.DoneAt == nil {
		t.Fatalf("after resume: %+v, %v", rec, err)
	}
	if _, deduped, _ := qmpIdempotent(qmpFamilyMessage, req.Key, req, qmpIDMessage, time.Time{}, do); !deduped || len(ids) != 1 {
		t.Fatal("finished request ran again")
	}
	// A pending request that fails again stays pending (the first attempt
	// may have acted).
	req2 := qmpTestReq{V: 1, Key: "relay-8", To: "task-3", Text: "go"}
	digest2, _ := qmpRequestDigest(req2)
	pending.Key, pending.RequestDigest = req2.Key, digest2
	if err := writeQMPKey(pending); err != nil {
		t.Fatal(err)
	}
	_, _, err = qmpIdempotent(qmpFamilyMessage, req2.Key, req2, qmpIDMessage, time.Time{}, func(string) (qmpTestResult, error) {
		return qmpTestResult{}, qmpErr(qmpUnavailable, nil, "worker socket did not answer")
	})
	if rec, _ := readQMPKey(qmpFamilyMessage, req2.Key); qmpCodeOf(err) != qmpUnavailable || rec == nil || rec.State != qmpKeyPending {
		t.Fatalf("failed resume: %v, %+v", err, rec)
	}
	// A corrupt record is never silently replaced, and is not a protocol
	// error a client would retry: it exits 1 naming the file.
	if err := os.WriteFile(qmpKeyPath(qmpFamilyMessage, req.Key), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = qmpIdempotent(qmpFamilyMessage, req.Key, req, qmpIDMessage, time.Time{}, do)
	if _, isQMP := asQMPError(err); err == nil || isQMP || !strings.Contains(err.Error(), "corrupt") || len(ids) != 1 {
		t.Fatalf("corrupt record: %v", err)
	}
	if b, _ := os.ReadFile(qmpKeyPath(qmpFamilyMessage, req.Key)); string(b) != "{" {
		t.Fatal("a corrupt record was replaced")
	}
}

// Concurrent requests with one key run the side effect once; the rest get
// its result, deduped.
func TestQMPKeyDigestConcurrent(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	req := qmpTestReq{V: 1, Key: "tap-9f2c", To: "dec-0a1b2c3d4e5f@2", Text: "o1"}
	var calls atomic.Int32
	const n = 16
	type outcome struct {
		res     qmpTestResult
		deduped bool
		err     error
	}
	out := make(chan outcome, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, deduped, err := qmpIdempotent(qmpFamilyDecisionAnswer, req.Key, req, "", time.Time{}, func(string) (qmpTestResult, error) {
				calls.Add(1)
				time.Sleep(5 * time.Millisecond)
				return qmpTestResult{State: "answered", N: 1}, nil
			})
			out <- outcome{res, deduped, err}
		}()
	}
	wg.Wait()
	close(out)
	fresh := 0
	for o := range out {
		if o.err != nil || o.res != (qmpTestResult{State: "answered", N: 1}) {
			t.Fatalf("request: %+v, %v", o.res, o.err)
		}
		if !o.deduped {
			fresh++
		}
	}
	if calls.Load() != 1 || fresh != 1 {
		t.Fatalf("side effect ran %d times, %d undeduped", calls.Load(), fresh)
	}
}

func TestQMPLocalActor(t *testing.T) {
	cfg := Config{CoordinatorName: "quartermaster"}
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	yes := true
	cases := []struct {
		name        string
		getenv      func(string) string
		by          string
		kind, level string
		bead        string
		relayed     bool
		harness     []string
	}{
		{"operator shell", env(), "human", qmpKindOperator, qmpAttestClaimed, "", false, nil},
		{"desk relaying the operator", env(layerEnv, layerDesk), "operator", qmpKindOperator, qmpAttestClaimed, "", true, []string{layerEnv}},
		{"worker claiming the operator", env("QUARTERMASTER_BEAD", "task-14", "PI_CODING_AGENT", "true"), "human", qmpKindOperator, qmpAttestClaimed, "", false, []string{"QUARTERMASTER_BEAD", "PI_CODING_AGENT"}},
		{"background coordinator", env(layerEnv, layerExec), "coordinator", qmpKindCoordinator, qmpAttestAgent, "", false, []string{layerEnv}},
		{"legacy exec layer", env(layerEnvLegacy, layerExec), "", qmpKindCoordinator, qmpAttestAgent, "", false, []string{layerEnvLegacy}},
		{"desk on its own", env(layerEnv, layerDesk), "coordinator", qmpKindDesk, qmpAttestAgent, "", false, []string{layerEnv}},
		{"worker", env("QUARTERMASTER_BEAD", "task-14", "QUARTERMASTER_ROLE", "implementer"), "worker", qmpKindWorker, qmpAttestAgent, "task-14", false, []string{"QUARTERMASTER_BEAD", "QUARTERMASTER_ROLE"}},
		{"inbox runner", env(), "inbox-runner", qmpKindInboxRunner, qmpAttestAgent, "", false, nil},
		{"direct coordinator", env(), "coordinator", qmpKindCoordinator, qmpAttestAgent, "", false, nil},
		{"unknown claim", env(), "someone", qmpKindCoordinator, qmpAttestAgent, "", false, nil},
		{"worker claim without a bead", env(), "worker", qmpKindWorker, qmpAttestAgent, "", false, nil},
		// Kinds the CLI never carries are not taken from a claim.
		{"ticker claim", env(), "ticker", qmpKindCoordinator, qmpAttestAgent, "", false, nil},
		{"verifier claim", env(), "verifier", qmpKindCoordinator, qmpAttestAgent, "", false, nil},
		{"desk claim outside the desk", env(), "desk", qmpKindCoordinator, qmpAttestAgent, "", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := qmpLocalActor(cfg, tc.getenv, tc.by, qmpViaCLI, &yes)
			if a.Kind != tc.kind || a.Attestation.Level != tc.level || a.Bead != tc.bead || a.Attestation.Relayed != tc.relayed || a.Claim != strings.TrimSpace(tc.by) {
				t.Fatalf("actor = %+v", a)
			}
			if !slices.Equal(a.Attestation.Harness, tc.harness) || a.Attestation.Via != qmpViaCLI || a.Attestation.TTY == nil || !*a.Attestation.TTY {
				t.Fatalf("attestation = %+v", a.Attestation)
			}
			if !slices.Contains(qmpActorKinds, a.Kind) {
				t.Fatalf("kind %q is not an actor kind", a.Kind)
			}
		})
	}
	a := qmpLocalActor(cfg, env("QUARTERMASTER_ROLE", "implementer", "HERDR_PANE_ID", "w1:p2"), "worker", qmpViaCLI, nil)
	if a.Attestation.Role != "implementer" || a.Attestation.Pane != "w1:p2" || a.Attestation.TTY != nil {
		t.Fatalf("role/pane: %+v", a.Attestation)
	}
	if a := qmpLocalActor(cfg, env(layerEnv, layerExec), "", qmpViaCLI, nil); a.Name != coordinatorExecActor {
		t.Fatalf("exec name = %q", a.Name)
	}
	// Harness variables are recorded by name only, never by value.
	b, _ := json.Marshal(qmpLocalActor(cfg, env("QUARTERMASTER_BEAD", "secret-bead-value"), "human", qmpViaCLI, nil))
	if strings.Contains(string(b), "secret-bead-value") {
		t.Fatalf("a harness variable's value leaked: %s", b)
	}
	sys := qmpSystemActor("decision expired")
	if sys.Kind != qmpKindTicker || sys.Attestation.Level != qmpAttestSystem || sys.Attestation.Rule != "decision expired" {
		t.Fatalf("system actor = %+v", sys)
	}
}

type qmpRecordingSink struct{ events []qmpEvent }

func (s *qmpRecordingSink) Emit(e qmpEvent) error {
	s.events = append(s.events, e)
	return nil
}

func TestQMPEmit(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	at := time.Date(2027, 1, 5, 12, 40, 2, 0, time.FixedZone("EST", -5*3600))
	e, err := qmpEmit(qmpEvent{
		Kind: qmpEventDecisionOpened, At: at, Audience: []string{"desk", "device"},
		Subject: qmpSubject{Bead: "task-14", Decision: "dec-7f3a9c0b1d2e"},
		Data:    json.RawMessage(`{"rev":1,"class":7,"critical":false}`),
		Text:    "task-14: Apply the plan with its riders? (class 7)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if e.V != 1 || !qmpValidID(qmpIDEvent, e.ID) || !e.At.Equal(at) || e.At.Location() != time.UTC || e.Seq != 0 {
		t.Fatalf("stamped event = %+v", e)
	}
	recs, err := readJournal(time.Time{})
	if err != nil || len(recs) != 1 {
		t.Fatalf("journal: %+v, %v", recs, err)
	}
	r := recs[0]
	if r.Kind != journalQMP || r.Action != qmpEventDecisionOpened || r.Bead != "task-14" || r.Class != -1 || !r.At.Equal(at) {
		t.Fatalf("journal record = %+v", r)
	}
	var back qmpEvent
	if err := json.Unmarshal([]byte(r.Text), &back); err != nil || back.ID != e.ID || back.Subject != e.Subject || string(back.Data) != string(e.Data) {
		t.Fatalf("journaled event = %s, %v", r.Text, err)
	}

	sink := &qmpRecordingSink{}
	restore := qmpSetSink(sink)
	if _, err := qmpEmit(qmpEvent{Kind: "message.canceled", Subject: qmpSubject{Message: "msg-41c0d2a9b7e3"}}); err != nil {
		t.Fatal(err)
	}
	restore()
	if len(sink.events) != 1 || sink.events[0].At.IsZero() || sink.events[0].Kind != "message.canceled" {
		t.Fatalf("sink got %+v", sink.events)
	}
	if recs, _ := readJournal(time.Time{}); len(recs) != 1 {
		t.Fatal("a replaced sink still wrote the journal")
	}
	for _, bad := range []string{"", "decision", "Decision.opened", "decision.", ".opened", "decision opened"} {
		if _, err := qmpEmit(qmpEvent{Kind: bad}); err == nil {
			t.Errorf("emitted kind %q", bad)
		}
	}
}

func TestV2AuthB_QMP27CodeCatalogAndAuthorityTranslation(t *testing.T) {
	if len(qmpCatalog) != 27 {
		t.Fatalf("qmpCatalog size = %d, want 27", len(qmpCatalog))
	}
	if len(waitauthority.ErrorCatalog) != 27 {
		t.Fatalf("waitauthority.ErrorCatalog size = %d, want 27", len(waitauthority.ErrorCatalog))
	}
	for code, wspec := range waitauthority.ErrorCatalog {
		qspec, ok := qmpCatalog[qmpCode(code)]
		if !ok {
			t.Fatalf("missing qmpCatalog entry for waitauthority code %q", code)
		}
		if qspec.HTTP != wspec.HTTP || qspec.Exit != wspec.Exit || qspec.Retryable != wspec.Retryable {
			t.Fatalf("code %q spec mismatch: qmp=%+v waitauthority=%+v", code, qspec, wspec)
		}
	}
	pe := waitauthority.NewError(waitauthority.CodePendingObligation, map[string]any{
		"decision_id":   "dec-3e4f5a6b7c8d",
		"receipt_count": 0,
	}, "cannot confirm while pending RUN: obligation exists")
	qe, ok := asQMPError(fmt.Errorf("wrapped: %w", pe))
	if !ok {
		t.Fatalf("asQMPError did not unwrap waitauthority.ProtocolError")
	}
	if qe.Code != qmpPendingObligation || qe.HTTPStatus() != http.StatusConflict || qe.ExitCode() != qmpExitConflict {
		t.Fatalf("translated error = %+v, want pending_obligation 409/12", qe)
	}
	if qe.Details["receipt_count"] != 0 || qe.Details["decision_id"] != "dec-3e4f5a6b7c8d" {
		t.Fatalf("translated details = %+v", qe.Details)
	}
}
