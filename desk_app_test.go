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

// A toast has to be reachable and bounded. The old container ignored taps
// entirely and shrink-wrapped its contents, so a long message came out
// narrow and tall, sat over the next decision, and could not be dismissed;
// the manager's behaviour over time is covered in desk_app_test.mjs.
func TestDeskToastsAreDismissibleAndBounded(t *testing.T) {
	for _, want := range []string{
		// The container carries the width; only the toast takes taps.
		".toasts { position: fixed; left: 50%; top: 50px;",
		"width: min(640px, calc(100vw - 24px))",
		".toast { pointer-events: auto;",
		// A long error scrolls inside its own box, with the dismiss button
		// outside that text and big enough for a thumb.
		".toast-text {",
		"max-height: min(320px, calc(var(--app-height, 100dvh) * .38))",
		"overflow-y: auto; overscroll-behavior: contain;",
		".toast-x { min-width: 40px; min-height: 40px; }",
		".visually-hidden {",
	} {
		if !strings.Contains(deskAppCSS, want) {
			t.Errorf("desk.css missing %q", want)
		}
	}
	// The live regions ship in the shell: a region inserted along with its
	// text is not reliably announced, and a cleared decision shows nothing
	// else for a screen reader to notice.
	for _, want := range []string{
		`id="desk-announce" role="status" aria-live="polite"`,
		`id="desk-alert" role="alert"`,
	} {
		if !strings.Contains(deskAppHTML, want) {
			t.Errorf("desk.html missing %q", want)
		}
	}
	if strings.Contains(deskAppJS, "children.length > 4") {
		t.Error("desk_app.js stacks toasts again; one at a time is the rule")
	}
}
