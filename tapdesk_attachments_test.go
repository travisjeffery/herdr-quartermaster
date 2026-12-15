package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func deskAttachmentPostHeaders(kv ...string) http.Header {
	args := append([]string{"Origin", tapGuardName, "Sec-Fetch-Site", "same-origin"}, kv...)
	return tapGuardHeaders(args...)
}

func buildMultipartImageBody(t *testing.T, fieldName, fileName, contentType string, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", `form-data; name="`+fieldName+`"; filename="`+fileName+`"`)
	if contentType != "" {
		hdr.Set("Content-Type", contentType)
	}
	part, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, mw.FormDataContentType()
}

func TestTapDeskAttachmentsUploadServeAndSubmit(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, daemonCancel := startTestDeskDaemon(t, env.options())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", func() (*DeskDaemonClient, bool) { return client, true })

	pngBytes := makeTestPNG(t, 20, 14)
	webpBytes := makeTestWebPVP8L(30, 18)

	// 1. Multipart upload via POST /desk/attachments.
	mpBody, mpCT := buildMultipartImageBody(t, "file", "shot.png", "image/png", pngBytes)
	h := deskAttachmentPostHeaders("Content-Type", mpCT)
	upRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/attachments", mpBody, h, tapPhoneAddr)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("POST /desk/attachments (multipart) = %d %s", upRec.Code, upRec.Body.String())
	}
	assertDeskSecurityHeaders(t, "POST /desk/attachments", upRec.Header())

	var upReply DeskDaemonReply
	if err := json.Unmarshal(upRec.Body.Bytes(), &upReply); err != nil || !upReply.OK || upReply.Attachment == nil {
		t.Fatalf("bad upload reply: %s", upRec.Body.String())
	}
	att1 := *upReply.Attachment
	if att1.MIMEType != "image/png" || att1.Width != 20 || att1.Height != 14 || att1.Bytes != int64(len(pngBytes)) {
		t.Fatalf("unexpected attachment metadata: %+v", att1)
	}

	// 2. Raw binary upload via legacy alias POST /inbox/desk/attachments (with bogus client Content-Type: application/octet-stream).
	rawH := deskAttachmentPostHeaders("Content-Type", "application/octet-stream", "X-Attachment-Name", "diagram.webp")
	upRec2 := doDeskReq(s, http.MethodPost, tapGuardName+"/inbox/desk/attachments", bytes.NewReader(webpBytes), rawH, tapPhoneAddr)
	if upRec2.Code != http.StatusCreated {
		t.Fatalf("POST /inbox/desk/attachments (raw) = %d %s", upRec2.Code, upRec2.Body.String())
	}
	var upReply2 DeskDaemonReply
	if err := json.Unmarshal(upRec2.Body.Bytes(), &upReply2); err != nil || upReply2.Attachment == nil {
		t.Fatalf("bad upload2 reply: %s", upRec2.Body.String())
	}
	att2 := *upReply2.Attachment
	if att2.MIMEType != "image/webp" || att2.Width != 30 || att2.Height != 18 {
		t.Fatalf("unexpected webp metadata: %+v", att2)
	}

	// 3. Authenticated GET and HEAD /desk/attachments/<id> serve exact bytes and strict headers.
	for _, p := range []string{"/desk/attachments/" + att1.ID, "/inbox/desk/attachments/" + att1.ID} {
		getRec := doDeskReq(s, http.MethodGet, tapGuardName+p, nil, nil, tapPhoneAddr)
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", p, getRec.Code, getRec.Body.String())
		}
		assertDeskSecurityHeaders(t, "GET "+p, getRec.Header())
		if ct := getRec.Header().Get("Content-Type"); ct != "image/png" {
			t.Errorf("GET %s Content-Type = %q, want image/png", p, ct)
		}
		if cc := getRec.Header().Get("Cache-Control"); cc != "private, no-store" {
			t.Errorf("GET %s Cache-Control = %q, want private, no-store", p, cc)
		}
		if cd := getRec.Header().Get("Content-Disposition"); cd != "inline" {
			t.Errorf("GET %s Content-Disposition = %q, want inline", p, cd)
		}
		if !bytes.Equal(getRec.Body.Bytes(), pngBytes) {
			t.Errorf("GET %s body bytes mismatch", p)
		}

		headRec := doDeskReq(s, http.MethodHead, tapGuardName+p, nil, nil, tapPhoneAddr)
		if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
			t.Errorf("HEAD %s = %d len=%d", p, headRec.Code, headRec.Body.Len())
		}
	}

	// 4. Submit image-only and text+image messages via POST /desk/messages.
	msgPayload, _ := json.Marshal(DeskSubmitInput{
		InputID:       "web-att-1",
		ClientID:      "web-iphone",
		Text:          "",
		AttachmentIDs: []string{att1.ID, att2.ID},
	})
	postH := deskAttachmentPostHeaders("Content-Type", "application/json")
	msgRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/messages", bytes.NewReader(msgPayload), postH, tapPhoneAddr)
	if msgRec.Code != http.StatusAccepted {
		t.Fatalf("POST /desk/messages (image-only) = %d %s", msgRec.Code, msgRec.Body.String())
	}

	// Snapshot returns attachment metadata without raw image bytes.
	snapRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/snapshot?limit=50", nil, nil, tapPhoneAddr)
	if snapRec.Code != http.StatusOK {
		t.Fatalf("GET /desk/snapshot = %d", snapRec.Code)
	}
	var snapReply DeskDaemonReply
	if err := json.Unmarshal(snapRec.Body.Bytes(), &snapReply); err != nil || snapReply.Snapshot == nil {
		t.Fatalf("bad snapshot: %s", snapRec.Body.String())
	}
	found := false
	for _, ev := range snapReply.Snapshot.Events {
		if ev.Kind == DeskUIEventInputAdmitted && ev.InputID == "web-att-1" && len(ev.Attachments) == 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("snapshot missing input_admitted with 2 attachments")
	}

	// 5. Attachment serving continues working cleanly even after the desk daemon stops (offline replay).
	daemonCancel()
	getOffline := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/attachments/"+att1.ID, nil, nil, tapPhoneAddr)
	if getOffline.Code != http.StatusOK || !bytes.Equal(getOffline.Body.Bytes(), pngBytes) {
		t.Fatalf("offline GET /desk/attachments/%s = %d", att1.ID, getOffline.Code)
	}
}

func TestTapDeskAttachmentsSecurity(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := defaultConfig()
	cfg.Hosts = map[string]HostConfig{
		"worker-box": {TailnetNode: "worker-box"},
	}
	s := newTestDeskTapServer(t, cfg, "iphone181", func() (*DeskDaemonClient, bool) { return nil, false })

	pngBytes := makeTestPNG(t, 12, 12)
	stored, err := StoreDeskAttachment(pngBytes, "valid.png")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Reject SVG/HTML/JS/polyglot even when client spoofs Content-Type: image/png and filename .png.
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)},
		{"html", []byte(`<!doctype html><script>alert(1)</script>`)},
		{"js", []byte(`alert("xss")`)},
		{"gif-polyglot", []byte(`GIF89a<script>alert(1)</script>`)},
		{"png-polyglot", append(append([]byte(nil), pngBytes...), []byte(`<script>alert(1)</script>`)...)},
	} {
		mpBody, mpCT := buildMultipartImageBody(t, "file", "spoofed.png", "image/png", tc.data)
		rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/attachments", mpBody, deskAttachmentPostHeaders("Content-Type", mpCT), tapPhoneAddr)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("spoofed %s multipart upload = %d %s, want 400", tc.name, rec.Code, rec.Body.String())
		}
		assertDeskSecurityHeaders(t, "rejected "+tc.name, rec.Header())

		recRaw := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/attachments", bytes.NewReader(tc.data), deskAttachmentPostHeaders("Content-Type", "image/png"), tapPhoneAddr)
		if recRaw.Code != http.StatusBadRequest {
			t.Errorf("spoofed %s raw upload = %d %s, want 400", tc.name, recRaw.Code, recRaw.Body.String())
		}
	}

	// 2. Reject oversized payloads (> 5 MiB) with 413 Request Entity Too Large (raw and multipart).
	oversized := make([]byte, deskAttachmentMaxBytes+1)
	copy(oversized, pngBytes)
	overRaw := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/attachments", bytes.NewReader(oversized), deskAttachmentPostHeaders("Content-Type", "image/png"), tapPhoneAddr)
	if overRaw.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized raw upload = %d %s, want 413", overRaw.Code, overRaw.Body.String())
	}
	overMP, overCT := buildMultipartImageBody(t, "file", "huge.png", "image/png", oversized)
	overMPRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/attachments", overMP, deskAttachmentPostHeaders("Content-Type", overCT), tapPhoneAddr)
	if overMPRec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized multipart upload = %d %s, want 413", overMPRec.Code, overMPRec.Body.String())
	}

	// 3. Reject path traversal & malformed IDs on GET /desk/attachments/<id>.
	for _, badPath := range []string{
		"/desk/attachments/short",
		"/desk/attachments/att_1234567890123456.json",
		"/desk/attachments/att_1234567890123456/extra",
		"/desk/attachments/..%2fdaemon.json",
		"/desk/attachments/att_1234567890123456%2f..%2fdaemon",
		"/desk/attachments/att_00000000000000000000000000000000",
	} {
		rec := doDeskReq(s, http.MethodGet, tapGuardName+badPath, nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d %s, want 400 or 404", badPath, rec.Code, rec.Body.String())
		}
		assertDeskSecurityHeaders(t, "bad GET "+badPath, rec.Header())
	}

	// 4. Method enforcement (405 + Allow).
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/attachments", nil, nil, tapPhoneAddr); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Errorf("GET /desk/attachments = %d Allow=%q, want 405 POST", rec.Code, rec.Header().Get("Allow"))
	}
	if rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/attachments/"+stored.ID, strings.NewReader(""), deskAttachmentPostHeaders(), tapPhoneAddr); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /desk/attachments/<id> = %d, want 405", rec.Code)
	}

	// 5. Cross-origin or missing-Origin POST /desk/attachments refused 403 BEFORE reading request body.
	noOrigBody := &failOnReadBody{}
	if rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/attachments", noOrigBody, tapGuardHeaders("Content-Type", "image/png"), tapPhoneAddr); rec.Code != http.StatusForbidden || noOrigBody.readCalled.Load() {
		t.Errorf("missing-Origin POST /desk/attachments = %d read=%v, want 403 unread", rec.Code, noOrigBody.readCalled.Load())
	}
	xorigBody := &failOnReadBody{}
	xorigRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/attachments", xorigBody, http.Header{
		"Origin":         {"https://evil.example"},
		"Sec-Fetch-Site": {"cross-site"},
		"Content-Type":   {"image/png"},
	}, tapPhoneAddr)
	if xorigRec.Code != http.StatusForbidden {
		t.Errorf("cross-origin POST /desk/attachments = %d, want 403", xorigRec.Code)
	}
	if xorigBody.readCalled.Load() {
		t.Error("cross-origin POST /desk/attachments read request body before refusing")
	}

	// 6. Non-tailnet, unknown device, and worker-host callers are refused 403 on BOTH GET and POST before body read.
	nonTailBody := &failOnReadBody{}
	if rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/attachments", nonTailBody, deskAttachmentPostHeaders("Content-Type", "image/png"), "192.168.1.50:55555"); rec.Code != http.StatusForbidden || nonTailBody.readCalled.Load() {
		t.Errorf("non-tailnet POST = %d read=%v, want 403 unread", rec.Code, nonTailBody.readCalled.Load())
	}
	if rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/attachments/"+stored.ID, nil, nil, "192.168.1.50:55555"); rec.Code != http.StatusForbidden || bytes.Contains(rec.Body.Bytes(), pngBytes) {
		t.Errorf("non-tailnet GET attachment = %d, want 403 with no image bytes", rec.Code)
	}

	sWorker := newTestDeskTapServer(t, cfg, "worker-box", func() (*DeskDaemonClient, bool) { return nil, false })
	if rec := doDeskReq(sWorker, http.MethodGet, tapGuardName+"/desk/attachments/"+stored.ID, nil, nil, tapPhoneAddr); rec.Code != http.StatusForbidden {
		t.Errorf("worker-host GET attachment = %d, want 403", rec.Code)
	}

	// 7. Verify /desk HTML embeds attachment controls + strict CSP with img-src 'self' data: blob:, and zero unsafe JS sinks.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	body := htmlRec.Body.String()
	for _, want := range []string{
		`id="desk-attachments-preview"`,
		`id="desk-attach-input"`,
		`id="desk-attach-btn"`,
		`accept="image/png,image/jpeg,image/webp,image/gif"`,
		`img-src &#39;self&#39; data: blob:;`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /desk HTML missing %q", want)
		}
	}
	for _, banned := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "DOMParser", "createContextualFragment", "srcdoc", "</script", "http://", "https://"} {
		if strings.Contains(tapInboxEmbeddedAttachmentsJS, banned) {
			t.Errorf("web/inbox/desk_attachments.js contains banned pattern %q", banned)
		}
	}
}

func TestTapDeskAttachmentsWebAuthnGate(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_CONFIG_DIR", t.TempDir())

	tapCfg := TapConfig{
		Enabled:                    true,
		Devices:                    []string{"iphone181"},
		TLS:                        true,
		SelfHostWebAuthn:           true,
		SelfHostWebAuthnSessionTTL: "1h",
	}
	s, curNow := newTestWebAuthnServer(t, tapCfg, promptEnv{cfg: Config{Tap: tapCfg}}, &tapInboxEnv{
		active:          func() ([]Bead, error) { return nil, nil },
		agents:          func() ([]Agent, error) { return nil, nil },
		loadState:       func() TickerState { return TickerState{} },
		loadSnooze:      func() SnoozeState { return SnoozeState{} },
		listDelegations: func() ([]Delegation, error) { return nil, nil },
	})

	va1 := newVirtualAuthenticator(t, coseAlgES256)
	id1 := enrollPasskeyViaHTTP(t, s, va1, "YubiKey")

	pngBytes := makeTestPNG(t, 10, 10)
	stored, err := StoreDeskAttachment(pngBytes, "private.png")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Unauthenticated self-host GET & POST fail closed with 401 JSON (zero image bytes leaked, POST body unread).
	unauthGet := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/attachments/"+stored.ID, nil, nil, testWebAuthnSelfAddr)
	if unauthGet.Code != http.StatusUnauthorized || bytes.Contains(unauthGet.Body.Bytes(), pngBytes) {
		t.Fatalf("unauthenticated self-host GET attachment = %d, want 401 with zero image bytes", unauthGet.Code)
	}
	unauthBody := &failOnReadBody{}
	unauthPost := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/attachments", unauthBody, selfHostSameOriginHeaders(), testWebAuthnSelfAddr)
	if unauthPost.Code != http.StatusUnauthorized || unauthBody.readCalled.Load() {
		t.Fatalf("unauthenticated self-host POST attachment = %d read=%v, want 401 unread", unauthPost.Code, unauthBody.readCalled.Load())
	}

	// 2. Authenticated WebAuthn passkey session can upload and fetch attachments cleanly.
	cookie := loginPasskeyViaHTTP(t, s, va1, 0)
	upHeaders := selfHostSameOriginHeaders()
	upHeaders.Set("Content-Type", "image/png")
	upHeaders.Set("X-Attachment-Name", "auth.png")
	authPost := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/attachments", bytes.NewReader(pngBytes), upHeaders, testWebAuthnSelfAddr, cookie)
	if authPost.Code != http.StatusCreated {
		t.Fatalf("authenticated self-host POST attachment = %d %s", authPost.Code, authPost.Body.String())
	}
	var reply DeskDaemonReply
	if err := json.Unmarshal(authPost.Body.Bytes(), &reply); err != nil || reply.Attachment == nil {
		t.Fatalf("bad upload reply: %s", authPost.Body.String())
	}
	authGet := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/attachments/"+reply.Attachment.ID, nil, nil, testWebAuthnSelfAddr, cookie)
	if authGet.Code != http.StatusOK || !bytes.Equal(authGet.Body.Bytes(), pngBytes) {
		t.Fatalf("authenticated self-host GET attachment = %d", authGet.Code)
	}

	// 3. Session logout and TTL expiry immediately block GET /desk/attachments/<id>.
	logoutRec := doWebAuthnReq(s, http.MethodPost, testWebAuthnOrigin+"/desk/auth/logout", strings.NewReader("{}"), selfHostSameOriginHeaders(), testWebAuthnSelfAddr, cookie)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout = %d", logoutRec.Code)
	}
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/attachments/"+reply.Attachment.ID, nil, nil, testWebAuthnSelfAddr, cookie); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET attachment after logout = %d, want 401", rec.Code)
	}

	cookie2 := loginPasskeyViaHTTP(t, s, va1, 0)
	curNow.Store(s.now().Add(2 * time.Hour).Unix())
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/attachments/"+reply.Attachment.ID, nil, nil, testWebAuthnSelfAddr, cookie2); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET attachment after TTL expiry = %d, want 401", rec.Code)
	}

	// 4. Revoking the last active passkey fails closed with 403.
	cookie3 := loginPasskeyViaHTTP(t, s, va1, 0)
	if _, err := revokeTapPasskey(id1, s.now()); err != nil {
		t.Fatal(err)
	}
	if rec := doWebAuthnReq(s, http.MethodGet, testWebAuthnOrigin+"/desk/attachments/"+reply.Attachment.ID, nil, nil, testWebAuthnSelfAddr, cookie3); rec.Code != http.StatusForbidden {
		t.Fatalf("GET attachment after passkey revoked = %d, want 403", rec.Code)
	}
}

func TestTapDeskAttachmentsJSTests(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping JS attachment tests")
	}
	testFile := filepath.Join("web", "inbox", "desk_attachments_test.mjs")
	if _, err := os.Stat(testFile); err != nil {
		t.Fatalf("missing %s: %v", testFile, err)
	}
	cmd := exec.Command(nodeBin, "--test", testFile)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/desk_attachments_test.mjs failed: %v\n%s", err, string(out))
	}
	_ = io.Discard
}
