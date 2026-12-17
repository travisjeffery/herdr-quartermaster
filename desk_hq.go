package main

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/http"
	"strconv"
)

// Desk HQ is the operator's single page for the three jobs the desk serves:
// deciding what only a human can decide, tracking work through tasks, and
// catching up on what changed. It renders no data server-side: the page
// shell loads /desk.json and the task-updates feed, and answers through the
// same signed decision routes, passkey binder and autonomy endpoint as /desk.

//go:embed web/inbox/hq.html
var deskHQHTML string

//go:embed web/inbox/hq.css
var deskHQCSS string

//go:embed web/inbox/hq.js
var deskHQJS string

//go:embed web/inbox/backlog_decision.js
var backlogDecisionJS string

//go:embed web/inbox/hq_chat.js
var deskHQChatJS string

var deskHQTmpl = template.Must(template.New("hq").Parse(deskHQHTML))

func deskHQInlineJS() template.JS {
	// Shared helpers first: task links, the autonomy passkey helpers, the
	// decision sheet (which binds passkey forms through webauthn.js), then
	// the page itself.
	return template.JS(tapInboxEmbeddedMarkdownJS + "\n" +
		tapInboxEmbeddedTaskLinksJS + "\n" +
		tapInboxEmbeddedAutonomyMenuJS + "\n" +
		backlogDecisionJS + "\n" +
		tapWebAuthnEmbeddedJS + "\n" +
		deskHQChatJS + "\n" +
		deskHQJS)
}

func (s *tapServer) handleDeskHQ(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, false)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuse(w, http.StatusMethodNotAllowed, "", "desk HQ is read-only (GET only)")
		return
	}
	nonce := newTapCSPNonce()
	data := struct {
		CSPNonce     string
		MetaCSP      string
		InlineCSS    template.CSS
		InlineJS     template.JS
		Device       string
		SelfHost     bool
		PasskeyLabel string
	}{
		CSPNonce:     nonce,
		MetaCSP:      tapInboxMetaCSP(nonce),
		InlineCSS:    template.CSS(string(tapInboxInlineCSS()) + "\n" + deskHQCSS),
		InlineJS:     deskHQInlineJS(),
		Device:       ident.Device,
		SelfHost:     ident.SelfHost,
		PasskeyLabel: ident.PasskeyLabel,
	}
	var buf bytes.Buffer
	if err := deskHQTmpl.Execute(&buf, data); err != nil {
		s.logf("tap: render desk hq: %v", err)
		tapPage(w, http.StatusInternalServerError, "Desk error", "Could not render the desk page.")
		return
	}
	payload := buf.Bytes()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	w.Header().Set("Vary", "Accept-Encoding")
	// The shell inlines every script and stylesheet; compress it for phones.
	if acceptsGzip(r) {
		if gz, err := gzipBytesFast(payload); err == nil {
			payload = gz
			w.Header().Set("Content-Encoding", "gzip")
		} else {
			s.logf("tap: gzip desk hq: %v", err)
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(payload)
	}
}
