package protocol

import (
	"encoding/json"
	"net/http"
	"testing"
)

// The delegated CLOSE refusal keeps its wire form: ordered details, with
// effects_disposition only in the Go-side details map.
func TestDelegatedCloseRefusalWire(t *testing.T) {
	perr := RefuseDelegatedClose("work-0142", "", BeadStatusInProgress)
	if perr.Code != CodeUnsupportedAuthority || perr.HTTPStatus() != http.StatusServiceUnavailable || perr.ExitCode() != ExitUnavailable || perr.Retryable {
		t.Fatalf("refusal = %+v", perr)
	}
	if perr.Details["effects_disposition"] != "disabled" || perr.Details["task_state"] != "in_progress" {
		t.Fatalf("details = %+v", perr.Details)
	}
	raw, err := json.Marshal(perr.Envelope())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"v":1,"error":{"code":"unsupported_authority","message":"Delegated CLOSE is unconditionally disabled under V2-Auth (D1 Option 2). Close via standalone verifier close (` + "`quartermaster close --by worker|coordinator`" + `) or, where separate-custody operator capability is provisioned, direct Path 1 operator evaluation.","retryable":false,"details":{"verb":"CLOSE","reason":"delegated_close_disabled","required_stage":"V2-Auth","required_gate":"D1","exempt_admissions":0,"close_admissions":0,"task_state":"in_progress"}}}`
	if string(raw) != want {
		t.Fatalf("wire =\n%s\nwant\n%s", raw, want)
	}

	closed := RefuseDelegatedClose("work-0142", "run-v-abc", BeadStatusClosed)
	if closed.Code != CodeInvalidTransition || closed.Details["reason"] != "already_closed_by_other_attempt" {
		t.Fatalf("closed refusal = %+v", closed)
	}
	if open := RefuseDelegatedClose("work-0142", "run-v-abc", ""); open.Code != CodeUnsupportedAuthority || open.Details["task_state"] != "open" {
		t.Fatalf("default task state refusal = %+v", open)
	}
}

func TestCloseWriterRefusals(t *testing.T) {
	for writer, want := range map[string]Code{"verify": CodeUnsupportedAuthority, "orphanfinish": CodeNotAuthorized, "ticker": CodeNotAuthorized, "bd_close": CodeNotAuthorized} {
		if got := RefuseExcludedCloseWriter(writer); got.Code != want || got.Details["writer"] != writer || got.Details["close_admissions"] != 0 {
			t.Fatalf("%s: %+v", writer, got)
		}
	}
	for writer, want := range map[string]Code{"reviewloop": CodeUnsupportedAuthority, "council": CodeUnsupportedAuthority, "verify": CodeNotAuthorized} {
		if got := RefuseHelperClose(writer); got.Code != want {
			t.Fatalf("helper %s: %+v", writer, got)
		}
	}
}

func TestDigestsAndIDs(t *testing.T) {
	if got := SHA256Digest([]byte("")); got != "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("SHA256Digest = %s", got)
	}
	if CriteriaDigest(nil) != "" {
		t.Fatal("CriteriaDigest(nil) != \"\"")
	}
	want := SHA256Digest([]byte("c1\x00" + SHA256Digest([]byte("a")) + "\x00a\nc2\x00" + SHA256Digest([]byte("b")) + "\x00b\n"))
	if got := CriteriaDigest([]string{"a", "b"}); got != want || !ValidateSHA256Digest(got) {
		t.Fatalf("CriteriaDigest = %s, want %s", got, want)
	}
	if !ValidateDecisionID("dec-0123456789ab") || ValidateDecisionID("dec-0123") {
		t.Fatal("ValidateDecisionID")
	}
	if !ValidateRunID("run-g-0123456789ab") || ValidateRunID("run-x-1") {
		t.Fatal("ValidateRunID")
	}
	if _, err := ParseRFC3339UTC("2026-12-18T10:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseRFC3339UTC("2026-12-18T10:00:00+01:00"); err == nil {
		t.Fatal("ParseRFC3339UTC accepted an offset")
	}
}
