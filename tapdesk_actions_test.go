package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func newDeskActionServer(t *testing.T, cfg Config) *tapServer {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())
	return newTestDeskTapServer(t, cfg, "iphone181", nil)
}

func postDeskAction(t *testing.T, s *tapServer, body string, h http.Header) (int, deskAction, string) {
	t.Helper()
	rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/actions", strings.NewReader(body), h, tapPhoneAddr)
	var a deskAction
	_ = json.Unmarshal(rec.Body.Bytes(), &a)
	return rec.Code, a, rec.Body.String()
}

func TestDeskActionsRefuseWhatTheyDoNotTake(t *testing.T) {
	cfg := defaultConfig()
	cfg.Autonomy.Max = 6
	s := newDeskActionServer(t, cfg)
	for _, tc := range []struct {
		name string
		body string
		h    http.Header
		want int
	}{
		{"cross-origin", `{"verb":"AUTONOMY_OFF","key":"k1"}`, tapGuardHeaders("Origin", "https://evil.example", "Content-Type", "application/json", tapDeskCSRFHeader, tapDeskCSRFValue), http.StatusForbidden},
		{"no CSRF header", `{"verb":"AUTONOMY_OFF","key":"k1"}`, tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/json"), http.StatusForbidden},
		{"form body", `verb=AUTONOMY_OFF`, tapGuardHeaders("Origin", tapGuardName, "Content-Type", "application/x-www-form-urlencoded", tapDeskCSRFHeader, tapDeskCSRFValue), http.StatusUnsupportedMediaType},
		{"unknown field", `{"verb":"AUTONOMY_OFF","key":"k1","by":"coordinator"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"unknown verb", `{"verb":"CLOSE","target":"t-ab12","key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"answer is not an action", `{"verb":"ANSWER","target":"t-ab12","key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"no key", `{"verb":"AUTONOMY_OFF"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"bad key", `{"verb":"AUTONOMY_OFF","key":"../x"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"merge without target", `{"verb":"MERGE","key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"merge odd target", `{"verb":"MERGE","target":"https://evil.example/x","key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"stop layer 2", `{"verb":"STOP","target":"` + layer2Target + `","key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"unknown argument", `{"verb":"STOP","target":"t-ab12","args":{"class":"9"},"key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"target where none is taken", `{"verb":"AUTONOMY_OFF","target":"t-ab12","key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"task without title", `{"verb":"CREATE_TASK","args":{"title":"  "},"key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"task in unknown repo", `{"verb":"CREATE_TASK","args":{"title":"x","repo":"nope"},"key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"level above max", `{"verb":"SET_LEVEL","args":{"level":"7"},"key":"k1"}`, deskMutationHeaders(), http.StatusForbidden},
		{"level 9", `{"verb":"SET_LEVEL","args":{"level":"9","lease":"1h"},"key":"k1"}`, deskMutationHeaders(), http.StatusForbidden},
		{"level 8 without lease", `{"verb":"SET_LEVEL","args":{"level":"8"},"key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"level 8 odd lease", `{"verb":"SET_LEVEL","args":{"level":"8","lease":"30d"},"key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"lease below 8", `{"verb":"SET_LEVEL","args":{"level":"3","lease":"1h"},"key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
		{"level not a number", `{"verb":"SET_LEVEL","args":{"level":"03"},"key":"k1"}`, deskMutationHeaders(), http.StatusBadRequest},
	} {
		if code, _, body := postDeskAction(t, s, tc.body, tc.h); code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, code, body, tc.want)
		}
	}
	if autonomyStopped() {
		t.Fatal("a refused request turned autonomy off")
	}
	// A remote device has no passkey challenge to ask for.
	rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/actions/assertion/options", strings.NewReader(`{"verb":"AUTONOMY_OFF","key":"k1"}`), deskMutationHeaders(), tapPhoneAddr)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("remote assertion options = %d", rec.Code)
	}
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/actions/act-000000000000000000000000", nil, nil, tapPhoneAddr); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown action = %d", rec.Code)
	}
}

func TestDeskActionsQueueJobsAndActImmediately(t *testing.T) {
	cfg := defaultConfig()
	cfg.Autonomy.Max = 6
	s := newDeskActionServer(t, cfg)

	// A merge is a job, submitted as the operator.
	code, a, body := postDeskAction(t, s, `{"verb":"MERGE","target":"t-ab12","args":{"why":"green"},"key":"m1"}`, deskMutationHeaders())
	if code != http.StatusAccepted || a.State != JobStateQueued || a.Job == "" || a.ID != a.Job || a.Done {
		t.Fatalf("merge = %d %s", code, body)
	}
	spec, _, err := loadJob(a.Job)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Request.By != cfg.operatorName() || spec.Request.Verb != JobVerbMerge || spec.Request.Why != "green (via desk)" || spec.Key != "desk-m1" {
		t.Fatalf("job request = %+v key %q", spec.Request, spec.Key)
	}
	// The same key is the same job.
	if code, again, _ := postDeskAction(t, s, `{"verb":"MERGE","target":"t-ab12","args":{"why":"green"},"key":"m1"}`, deskMutationHeaders()); code != http.StatusAccepted || again.ID != a.ID || !again.Deduped {
		t.Fatalf("resubmit = %d %+v", code, again)
	}
	if code, _, _ := postDeskAction(t, s, `{"verb":"MERGE","target":"t-other","key":"m1"}`, deskMutationHeaders()); code != http.StatusConflict {
		t.Fatalf("key reused for another merge = %d", code)
	}
	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/actions/"+a.ID, nil, nil, tapPhoneAddr)
	var read deskAction
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &read) != nil || read.State != JobStateQueued || read.Verb != JobVerbMerge {
		t.Fatalf("GET merge action = %d %s", rec.Code, rec.Body.String())
	}

	// Autonomy off and on, and the global level, take effect at once.
	code, off, body := postDeskAction(t, s, `{"verb":"AUTONOMY_OFF","key":"off1"}`, deskMutationHeaders())
	if code != http.StatusOK || off.State != JobStateDone || !autonomyStopped() || !deskActionSyncIDRE.MatchString(off.ID) {
		t.Fatalf("autonomy off = %d %s", code, body)
	}
	if code, again, _ := postDeskAction(t, s, `{"verb":"AUTONOMY_OFF","key":"off1"}`, deskMutationHeaders()); code != http.StatusOK || again.ID != off.ID || !again.Deduped {
		t.Fatalf("autonomy off again = %d %+v", code, again)
	}
	// The same key with other arguments is another action, refused.
	if code, _, _ := postDeskAction(t, s, `{"verb":"SET_LEVEL","args":{"level":"5"},"key":"same"}`, deskMutationHeaders()); code != http.StatusOK {
		t.Fatal("set level with a fresh key failed")
	}
	if code, _, body := postDeskAction(t, s, `{"verb":"SET_LEVEL","args":{"level":"3"},"key":"same"}`, deskMutationHeaders()); code != http.StatusConflict {
		t.Fatalf("key reused with other arguments = %d %s", code, body)
	}
	if code, _, body := postDeskAction(t, s, `{"verb":"AUTONOMY_ON","key":"on1"}`, deskMutationHeaders()); code != http.StatusOK || autonomyStopped() {
		t.Fatalf("autonomy on = %d %s", code, body)
	}
	code, lvl, body := postDeskAction(t, s, `{"verb":"SET_LEVEL","args":{"level":"5"},"key":"lvl1"}`, deskMutationHeaders())
	st, _ := loadAutonomy()
	if code != http.StatusOK || lvl.State != JobStateDone || st.Level == nil || *st.Level != 5 {
		t.Fatalf("set level = %d %s, state %+v", code, body, st.Level)
	}
	if code, lease, body := postDeskAction(t, s, `{"verb":"SET_LEVEL","args":{"level":"8","lease":"1h"},"key":"lvl2"}`, deskMutationHeaders()); code != http.StatusOK || lease.State != JobStateDone {
		t.Fatalf("level 8 lease = %d %s", code, body)
	}
	rec = doDeskReq(s, http.MethodGet, tapGuardName+"/desk/actions/"+off.ID, nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"AUTONOMY_OFF"`) {
		t.Fatalf("GET immediate action = %d %s", rec.Code, rec.Body.String())
	}
}

// In a self-host passkey session every action needs a fresh assertion bound
// to exactly that action.
func TestDeskActionsNeedAPasskeyAssertionBoundToTheAction(t *testing.T) {
	s, _ := newTestWebAuthnServer(t, TapConfig{Enabled: true, TLS: true, SelfHostWebAuthn: true, Devices: []string{"phone"}}, promptEnv{cfg: Config{Operator: "operator"}}, &tapInboxEnv{})
	s.fullCfg.Autonomy.Max = 6
	va := newVirtualAuthenticator(t, coseAlgES256)
	_ = enrollPasskeyViaHTTP(t, s, va, "Desk-Key")
	cookie := loginPasskeyViaHTTP(t, s, va, 1)
	headers := func() http.Header {
		h := selfHostSameOriginHeaders()
		h.Set("Content-Type", "application/json")
		h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
		return h
	}
	post := func(path string, body any) (int, string) {
		raw, _ := json.Marshal(body)
		rec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+path, bytes.NewReader(raw), headers(), testWebAuthnSelfAddr, cookie)
		return rec.Code, rec.Body.String()
	}
	action := map[string]any{"verb": "AUTONOMY_OFF", "key": "off-1"}
	if code, body := post("/desk/actions", action); code != http.StatusForbidden || autonomyStopped() {
		t.Fatalf("bare session = %d %s", code, body)
	}
	assertFor := func(body map[string]any, count uint32) map[string]any {
		t.Helper()
		code, raw := post("/desk/actions/assertion/options", body)
		if code != http.StatusOK {
			t.Fatalf("assertion options = %d %s", code, raw)
		}
		var opt struct {
			ChallengeID string `json:"challenge_id"`
			PublicKey   struct {
				Challenge string `json:"challenge"`
				RPID      string `json:"rpId"`
			} `json:"publicKey"`
		}
		if err := json.Unmarshal([]byte(raw), &opt); err != nil {
			t.Fatal(err)
		}
		as := va.makeAssertion(t, opt.PublicKey.Challenge, testAssertOpts{rpID: opt.PublicKey.RPID, origin: testWebAuthnOrigin, flags: webAuthnFlagUP | webAuthnFlagUV, signCount: count})
		out := map[string]any{"webauthn_challenge_id": opt.ChallengeID, "webauthn_assertion": as}
		return out
	}
	// An assertion for one action does not carry another.
	proof := assertFor(action, 2)
	other := map[string]any{"verb": "AUTONOMY_ON", "key": "off-1"}
	for k, v := range proof {
		other[k] = v
	}
	if code, body := post("/desk/actions", other); code != http.StatusForbidden {
		t.Fatalf("assertion for another action = %d %s", code, body)
	}
	proof = assertFor(action, 3)
	signed := map[string]any{"verb": "AUTONOMY_OFF", "key": "off-1"}
	for k, v := range proof {
		signed[k] = v
	}
	if code, body := post("/desk/actions", signed); code != http.StatusOK || !autonomyStopped() || !strings.Contains(body, `"done"`) {
		t.Fatalf("signed action = %d %s", code, body)
	}
	if code, _ := post("/desk/actions", signed); code != http.StatusForbidden {
		t.Fatalf("replayed assertion = %d", code)
	}
}

// An immediate action's key is durable: a retry with the same key after the
// web server restarts returns the first outcome and does not act again; the
// same key with other arguments is still a conflict, and an interrupted
// first attempt is refused rather than repeated.
func TestDeskActionKeysSurviveARestart(t *testing.T) {
	cfg := defaultConfig()
	cfg.Autonomy.Max = 6
	s := newDeskActionServer(t, cfg)
	created := 0
	create := func(o TaskCreateOpts) (Task, error) {
		created++
		return Task{ID: fmt.Sprintf("t-new%d", created), Title: o.Title}, nil
	}
	s.deskCreateTask = create
	body := `{"verb":"CREATE_TASK","args":{"title":"Write the runbook"},"key":"ct1"}`
	code, first, raw := postDeskAction(t, s, body, deskMutationHeaders())
	if code != http.StatusOK || first.Task != "t-new1" || created != 1 {
		t.Fatalf("create = %d %s created=%d", code, raw, created)
	}
	code, off, raw := postDeskAction(t, s, `{"verb":"AUTONOMY_OFF","key":"off1"}`, deskMutationHeaders())
	if code != http.StatusOK || !autonomyStopped() {
		t.Fatalf("autonomy off = %d %s", code, raw)
	}
	if err := setAutonomyStopped(false, time.Now()); err != nil {
		t.Fatal(err)
	}

	// A new server on the same store: nothing in memory.
	s2 := newTestDeskTapServer(t, cfg, "iphone181", nil)
	s2.deskCreateTask = create
	code, again, raw := postDeskAction(t, s2, body, deskMutationHeaders())
	if code != http.StatusOK || !again.Deduped || again.ID != first.ID || again.Task != "t-new1" || created != 1 {
		t.Fatalf("create retried after restart = %d %s created=%d", code, raw, created)
	}
	code, again, raw = postDeskAction(t, s2, `{"verb":"AUTONOMY_OFF","key":"off1"}`, deskMutationHeaders())
	if code != http.StatusOK || !again.Deduped || again.ID != off.ID || autonomyStopped() {
		t.Fatalf("autonomy off retried after restart = %d %s stopped=%v", code, raw, autonomyStopped())
	}
	if code, _, raw := postDeskAction(t, s2, `{"verb":"CREATE_TASK","args":{"title":"Something else"},"key":"ct1"}`, deskMutationHeaders()); code != http.StatusConflict || created != 1 {
		t.Fatalf("key reused with other arguments after restart = %d %s", code, raw)
	}
	// After a restart the action is readable by ID again once retried.
	if rec := doDeskReq(s2, http.MethodGet, tapGuardName+"/desk/actions/"+first.ID, nil, nil, tapPhoneAddr); rec.Code != http.StatusOK {
		t.Fatalf("GET after the retry = %d", rec.Code)
	}

	// A first attempt that stopped between acting and recording its outcome
	// leaves the key pending; a retry is refused, not repeated.
	v, status, msg := validateDeskAction(cfg, deskActionRequest{Verb: "CREATE_TASK", Args: map[string]string{"title": "Half done"}, Key: "ct2"})
	if status != 0 {
		t.Fatal(msg)
	}
	id := deskActionSyncIDPrefix + sha256HexString(v.Key + "\x00" + v.Digest)[:24]
	if err := writeQMPKey(qmpKeyRecord{V: qmpVersion, Family: deskActionKeyFamily, Key: "ct2", RequestDigest: v.Digest, ID: id, State: qmpKeyPending, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := postDeskAction(t, s2, `{"verb":"CREATE_TASK","args":{"title":"Half done"},"key":"ct2"}`, deskMutationHeaders()); code != http.StatusConflict || created != 1 || !strings.Contains(raw, "interrupted") {
		t.Fatalf("interrupted key retried = %d %s created=%d", code, raw, created)
	}
}
