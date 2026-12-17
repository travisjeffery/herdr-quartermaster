package main

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestDeskHQServesNonceLockedShell(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	s := newTestDeskTapServer(t, defaultConfig(), "iphone181", nil)

	rec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/hq", nil, nil, tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /desk/hq = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	tapGuardDeniesFraming(t, "GET /desk/hq", rec)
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
	for _, want := range []string{"window.qmHQ", "window.qmBacklogDecision", "qmBindTapConfirmation", "prepareRequestOptions", `id="view-decide"`, `id="view-work"`, `id="view-updates"`, "Viewing from iphone181"} {
		if !strings.Contains(body, want) {
			t.Errorf("/desk/hq missing %q", want)
		}
	}
	// The shell carries no task data: everything comes from /desk.json.
	if regexp.MustCompile(`/tap/[A-Za-z0-9_-]{16,}`).MatchString(body) {
		t.Error("/desk/hq shell embeds a signed decision link")
	}

	if rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/hq", nil, tapGuardHeaders("Origin", tapGuardName), tapPhoneAddr); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /desk/hq = %d, want 405", rec.Code)
	}
}
