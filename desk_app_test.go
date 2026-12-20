package main

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestDeskServesNonceLockedShell(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", nil)

	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	tapGuardDeniesFraming(t, "GET /desk", rec)
	body := rec.Body.String()
	m := regexp.MustCompile(`<script nonce="([A-Za-z0-9+/=_-]+)">`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("page has no nonce-carrying script")
	}
	if !strings.Contains(body, "script-src &#39;nonce-"+m[1]+"&#39;") {
		t.Error("page CSP does not allow exactly the script's nonce")
	}
	if n := strings.Count(body, `<script nonce="`+m[1]+`">`); n != 1 || strings.Count(body, "<script") != 1 {
		t.Errorf("want exactly one inline script carrying the CSP nonce, got %d nonce scripts of %d", n, strings.Count(body, "<script"))
	}
	for _, want := range []string{
		"qmDeskModel", "qmDeskChatModel", "window.qmDeskChat", "window.qmDeskApp", "qmBindTapConfirmation", "qmBindMarkedConfirmation", "prepareRequestOptions",
		`id="nav-list"`, `id="focus"`, `id="strip"`, `id="chat-log"`, `id="chat-input"`, `id="palette"`, `id="help"`, "Viewing from iphone181",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/desk missing %q", want)
		}
	}
	// The page asks for nothing by inline style or handler: the CSP allows
	// only its one nonce-carrying script and stylesheet.
	for _, banned := range []string{` style="`, ` onclick="`, ` onload="`} {
		if strings.Contains(body, banned) {
			t.Errorf("/desk shell contains %q, which its CSP would block", banned)
		}
	}
	// DESK_PREVIEW_DIR keeps the rendered shell for a browser check against
	// synthetic data (docs/desk-web-ui.md, "Checking the page in a browser").
	if dir := os.Getenv("DESK_PREVIEW_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "desk.html"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The shell carries no task data: everything comes from /desk.json.
	if regexp.MustCompile(`/tap/[A-Za-z0-9_-]{16,}`).MatchString(body) {
		t.Error("/desk shell embeds a signed decision link")
	}

	if rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk", nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /desk = %d, want 405", rec.Code)
	}

	// The old /desk/hq address redirects to /desk.
	rec = doDeskReq(s, http.MethodGet, tapGuardName+"/desk/hq", nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/desk" {
		t.Errorf("GET /desk/hq = %d Location=%q, want 302 to /desk", rec.Code, rec.Header().Get("Location"))
	}
}

// On a phone the chat pane starts hidden, and a hidden textarea measures
// zero. The composer keeps a usable line no matter what the autosizer saw,
// and the page fits the visual viewport the keyboard leaves behind.
func TestDeskComposerSurvivesHiddenPaneAndKeyboard(t *testing.T) {
	for _, want := range []string{
		"#chat-input { display: block; width: 100%; min-height:",
		"height: var(--app-height, 100dvh)",
		`body[data-keyboard="open"] .tabs`,
		"#chat-input, .filter, .strip input",
	} {
		if !strings.Contains(deskAppCSS, want) {
			t.Errorf("desk.css missing %q", want)
		}
	}
	for _, want := range []string{"getClientRects", "ResizeObserver"} {
		if !strings.Contains(deskChatJS, want) {
			t.Errorf("desk_chat.js missing %q: the autosizer must not measure a hidden pane", want)
		}
	}
	if !strings.Contains(deskAppJS, "visualViewport") || !strings.Contains(deskAppJS, "--app-height") {
		t.Error("desk_app.js does not publish the visual viewport")
	}
}
