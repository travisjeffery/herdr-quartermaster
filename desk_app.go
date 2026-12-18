package main

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/http"
	"strconv"
)

// The desk is the operator's one page: a navigator of what needs them and
// every open task, a focus pane for the selected item with its actions, and
// the conversation with the desk agent. It renders no data server-side: the
// shell loads /desk.json, the task-updates feed, the live sessions stream
// and /desk/tasks/<id>.json, and answers through the same signed decision
// routes, passkey binder and autonomy endpoint as the standalone pages.

//go:embed web/inbox/desk.html
var deskAppHTML string

//go:embed web/inbox/desk.css
var deskAppCSS string

//go:embed web/inbox/desk_model.js
var deskModelJS string

//go:embed web/inbox/desk_chat_model.js
var deskChatModelJS string

//go:embed web/inbox/desk_chat.js
var deskChatJS string

//go:embed web/inbox/desk_app.js
var deskAppJS string

var deskAppTmpl = template.Must(template.New("desk").Parse(deskAppHTML))

func deskAppInlineJS() template.JS {
	// Shared helpers first (Markdown, task links, the autonomy and passkey
	// helpers), then the pure models, the chat pane, and the page itself.
	return template.JS(tapInboxEmbeddedMarkdownJS + "\n" +
		tapInboxEmbeddedTaskLinksJS + "\n" +
		tapInboxEmbeddedAutonomyMenuJS + "\n" +
		tapWebAuthnEmbeddedJS + "\n" +
		deskModelJS + "\n" +
		deskChatModelJS + "\n" +
		deskChatJS + "\n" +
		deskAppJS)
}

func (s *tapServer) handleDeskApp(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, false)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuse(w, http.StatusMethodNotAllowed, "", "the desk page is read-only (GET only)")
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
		InlineCSS:    template.CSS(deskAppCSS),
		InlineJS:     deskAppInlineJS(),
		Device:       ident.Device,
		SelfHost:     ident.SelfHost,
		PasskeyLabel: ident.PasskeyLabel,
	}
	var buf bytes.Buffer
	if err := deskAppTmpl.Execute(&buf, data); err != nil {
		s.logf("tap: render desk: %v", err)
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
			s.logf("tap: gzip desk: %v", err)
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(payload)
	}
}
