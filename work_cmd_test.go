package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func clearWorkTestEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"QUARTERMASTER_STATE_DIR", "FLATCIRCLE_STATE_DIR", "KELPIE_STATE_DIR", "SHEPHERD_STATE_DIR",
		"QUARTERMASTER_CONFIG_DIR", "FLATCIRCLE_CONFIG_DIR", "KELPIE_CONFIG_DIR", "SHEPHERD_CONFIG_DIR",
		"XDG_CONFIG_HOME", "XDG_STATE_HOME",
		"QUARTERMASTER_BEAD", "QUARTERMASTER_ROLE",
		layerEnv, layerEnvLegacy,
	} {
		t.Setenv(k, "")
	}
}

func workTestEnv(stateDir string, extraEnv map[string]string) (workCmdEnv, *bytes.Buffer) {
	var buf bytes.Buffer
	return workCmdEnv{
		StateDir: stateDir,
		Now:      func() time.Time { return testUnifiedNow },
		Poll:     5 * time.Millisecond,
		Stdout:   &buf,
		Getenv: func(k string) string {
			if extraEnv == nil {
				return ""
			}
			return extraEnv[k]
		},
	}, &buf
}

func decodeJSONError(t *testing.T, raw []byte) qmpErrorEnvelope {
	t.Helper()
	var env qmpErrorEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(raw), &env); err != nil {
		t.Fatalf("decode error JSON %q: %v", string(raw), err)
	}
	if env.V != qmpVersion || env.Error == nil {
		t.Fatalf("invalid error envelope: %+v", env)
	}
	return env
}

func assertExitCode(t *testing.T, err error, want int) {
	t.Helper()
	if want == 0 {
		if err != nil {
			t.Fatalf("got err %v, want exit 0", err)
		}
		return
	}
	var ee *exitError
	if !errors.As(err, &ee) {
		t.Fatalf("got err %#v, want *exitError(%d)", err, want)
	}
	if ee.code != want {
		t.Fatalf("exit code = %d (err=%v), want %d", ee.code, err, want)
	}
}

func TestWorkBypassPredicate(t *testing.T) {
	// Explicit separation between read-only subcommands, enabled write
	// subcommands, disabled write subcommands, and permanently forbidden invocations.
	for _, sub := range []string{"get", "list", "wait", "help", "-h", "--help"} {
		if !isReadOnlyWorkSubcommand(sub) {
			t.Errorf("isReadOnlyWorkSubcommand(%q) = false, want true", sub)
		}
	}
	for _, sub := range []string{"submit", "cancel", "reply", "amend", "request-authorization", "answer", "run", "exec", "--", "unknown"} {
		if isReadOnlyWorkSubcommand(sub) {
			t.Errorf("isReadOnlyWorkSubcommand(%q) = true, want false", sub)
		}
	}
	for _, sub := range []string{"submit", "cancel"} {
		if !isEnabledWorkWriteSubcommand(sub) {
			t.Errorf("isEnabledWorkWriteSubcommand(%q) = false, want true", sub)
		}
		if isDisabledWorkWriteSubcommand(sub) {
			t.Errorf("isDisabledWorkWriteSubcommand(%q) = true, want false", sub)
		}
	}
	for _, sub := range []string{"reply", "amend", "request-authorization"} {
		if !isDisabledWorkWriteSubcommand(sub) {
			t.Errorf("isDisabledWorkWriteSubcommand(%q) = false, want true", sub)
		}
	}
	for _, sub := range []string{"get", "list", "wait", "help", "submit", "cancel", "answer", "run", "exec", "--"} {
		if isDisabledWorkWriteSubcommand(sub) {
			t.Errorf("isDisabledWorkWriteSubcommand(%q) = true, want false", sub)
		}
	}
	for _, tc := range []struct {
		sub  string
		rest []string
		want bool
	}{
		{"answer", []string{"work-0142", "1"}, true},
		{"ANSWER", nil, true},
		{"submit", []string{"--kind", "verb", "--verb", "ANSWER"}, true},
		{"submit", []string{"--verb=answer"}, true},
		{"submit", []string{"--kind", "verb", "--verb", "EXEC", "--argv", "gh pr merge 88"}, true},
		{"submit", []string{"--kind", "goal", "--args", "ls"}, true},
		{"run", []string{"--", "gh", "--version"}, true},
		{"exec", []string{"ls"}, true},
		{"--", []string{"ls"}, true},
		{"submit", []string{"--kind", "goal", "--", "ls"}, true},
		{"submit", []string{"--kind", "goal", "--goal", "answer"}, false},
		{"submit", []string{"--kind", "goal", "--goal", "--argv", "--key", "k1"}, false},
		{"submit", []string{"--kind", "goal", "--goal", "--by", "--key", "k1"}, false},
		{"get", []string{testGoalParkedCanonical}, false},
	} {
		if got := isForbiddenWorkSubcommand(tc.sub, tc.rest); got != tc.want {
			t.Errorf("isForbiddenWorkSubcommand(%q, %q) = %v, want %v", tc.sub, tc.rest, got, tc.want)
		}
	}

	// All inert `work` invocations (read-only, help, permanently forbidden,
	// privilege-flag-carrying, disabled writes, and unknown subcommands)
	// stay before migrateDirs() so legacy directories are never mutated.
	allow := [][]string{
		{"work"},
		{"work", "help"},
		{"work", "--help"},
		{"work", "-h"},
		{"work", "get", testGoalParkedCanonical},
		{"work", "get", testGoalParkedNativeID, "--json"},
		{"work", "get", "--help"},
		{"work", "list"},
		{"work", "list", "--json", "--bead", "work-0142"},
		{"work", "wait", testGoalDoneCanonical, "--timeout", "10ms", "--json"},
		{"work", "submit", "--help"},
		{"work", "cancel", "--help"},
		{"work", "submit", "--kind", "verb", "--verb", "ANSWER", "--target", "work-0142", "--json"},
		{"work", "submit", "--kind", "verb", "--verb", "EXEC", "--argv", "ls", "--json"},
		{"work", "submit", "--by", "alice", "--json"},
		{"work", "cancel", testGoalParkedCanonical, "--by=operator", "--json"},
		{"work", "answer", "work-0142", "1"},
		{"work", "reply", testGoalParkedCanonical},
		{"work", "amend", testGoalParkedCanonical},
		{"work", "request-authorization"},
		{"work", "run", "--", "gh", "--version"},
		{"work", "exec", "ls"},
		{"work", "--", "ls"},
		{"work", "--json", "get", testGoalParkedCanonical},
		{"work", "unknown"},
	}
	for _, args := range allow {
		if !isReadOnlyWorkBypass(args) {
			t.Errorf("isReadOnlyWorkBypass(%q) = false, want true", args)
		}
	}

	// Enabled write subcommands and non-`work` commands exit the read-only bypass.
	deny := [][]string{
		nil,
		{},
		{"work", "submit", "--kind", "goal", "--goal", "hi", "--key", "k1"},
		{"work", "submit", "--kind", "goal", "--goal", "--by", "--key", "k1"},
		{"work", "submit", "--kind", "verb", "--verb", "STATUS", "--target", "work-0142", "--key", "k2"},
		{"work", "submit", "--file", "-"},
		{"work", "cancel", testGoalParkedCanonical, "--key", "k3"},
		{"run", "--", "gh", "--version"},
		{"job", "status", testVerbParkedMergeNativeID},
		{"desk", "status"},
		{"coordinator", "status"},
		{"dispatch", "work-0142"},
		{"gate", "plan"},
		{"bd-proxy", "--host", "h1"},
		{"configure"},
	}
	for _, args := range deny {
		if isReadOnlyWorkBypass(args) {
			t.Errorf("isReadOnlyWorkBypass(%q) = true, want false", args)
		}
	}
}

func TestWorkWantsJSON(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"get", testGoalDoneCanonical}, false},
		{[]string{"get", testGoalDoneCanonical, "--json"}, true},
		{[]string{"get", testGoalDoneCanonical, "-json"}, true},
		{[]string{"get", testGoalDoneCanonical, "--json=true"}, true},
		{[]string{"get", testGoalDoneCanonical, "--json=True"}, true},
		{[]string{"get", testGoalDoneCanonical, "--json=TRUE"}, true},
		{[]string{"get", testGoalDoneCanonical, "--json=t"}, true},
		{[]string{"get", testGoalDoneCanonical, "--json=T"}, true},
		{[]string{"get", testGoalDoneCanonical, "--json=1"}, true},
		{[]string{"get", testGoalDoneCanonical, "-json=True"}, true},
		{[]string{"get", testGoalDoneCanonical, "--json=false"}, false},
		{[]string{"get", testGoalDoneCanonical, "--json=False"}, false},
		{[]string{"get", testGoalDoneCanonical, "--json=f"}, false},
		{[]string{"get", testGoalDoneCanonical, "--json=0"}, false},
		{[]string{"get", testGoalDoneCanonical, "--json=True", "--json=f"}, false},
		{[]string{"get", testGoalDoneCanonical, "--json=False", "--json=T"}, true},
		{[]string{"get", testGoalDoneCanonical, "--json=bogus"}, false},
		{[]string{"get", "--", "--json=True"}, false},
	}
	for _, tc := range cases {
		if got := workWantsJSON(tc.args); got != tc.want {
			t.Errorf("workWantsJSON(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}

	// Pre-parse error with mixed-case --json=True emits valid JSON error envelope.
	env, buf := workTestEnv(testUnifiedStateDir, nil)
	err := workCmd(env, []string{"get", "--unknown-flag", "--json=True"})
	assertExitCode(t, err, qmpExitInvalid)
	if qe := decodeJSONError(t, buf.Bytes()); qe.Error.Code != qmpInvalidRequest {
		t.Fatalf("--json=True pre-parse error = %+v, want invalid_request", qe.Error)
	}
}

func TestWorkCmdGet(t *testing.T) {
	t.Run("canonical and exact bare legacy IDs", func(t *testing.T) {
		for _, tc := range []struct {
			arg       string
			wantCanon string
			wantKind  string
			wantAlias bool
		}{
			{testGoalParkedCanonical, testGoalParkedCanonical, WorkRunKindGoal, false},
			{testGoalParkedNativeID, testGoalParkedCanonical, WorkRunKindGoal, true},
			{testVerbParkedMergeCanonical, testVerbParkedMergeCanonical, WorkRunKindVerb, false},
			{testVerbParkedMergeNativeID, testVerbParkedMergeCanonical, WorkRunKindVerb, true},
		} {
			env, buf := workTestEnv(testUnifiedStateDir, nil)
			if err := workCmd(env, []string{"get", tc.arg, "--json"}); err != nil {
				t.Fatalf("work get %s --json: %v", tc.arg, err)
			}
			var got WorkRunEnvelope
			if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &got); err != nil {
				t.Fatalf("decode %s: %v\nraw=%s", tc.arg, err, buf.String())
			}
			if got.V != qmpVersion || got.Kind != WorkEnvelopeKindRun || got.RunID != tc.wantCanon || got.RunKind != tc.wantKind {
				t.Fatalf("got envelope (%d, %q, %q, %q)", got.V, got.Kind, got.RunID, got.RunKind)
			}
			if got.LegacyRef.AliasUsed != tc.wantAlias {
				t.Fatalf("alias_used = %v, want %v", got.LegacyRef.AliasUsed, tc.wantAlias)
			}
			if got.AuthorityGrade != WorkAuthorityLocalStore || got.AsOf.Authoritative {
				t.Fatalf("authority_grade=%q authoritative=%v", got.AuthorityGrade, got.AsOf.Authoritative)
			}
		}
	})

	t.Run("human text output scrubs tap tokens", func(t *testing.T) {
		env, buf := workTestEnv(testUnifiedStateDir, nil)
		if err := workCmd(env, []string{"get", testGoalDoneCanonical}); err != nil {
			t.Fatalf("work get text: %v", err)
		}
		out := buf.String()
		if !strings.Contains(out, testGoalDoneCanonical) || !strings.Contains(out, "done") {
			t.Fatalf("unexpected text output:\n%s", out)
		}
		if strings.Contains(out, "/tap/") {
			t.Fatalf("text output leaked /tap/ token:\n%s", out)
		}
	})

	t.Run("short hex prefixes and malformed IDs exit 10", func(t *testing.T) {
		for _, bad := range []string{"7263c2", "dlg-9a1b2c", "run-g-9a1b2c", "run-v-7263c2ad", "run-a-01234567"} {
			env, buf := workTestEnv(testUnifiedStateDir, nil)
			err := workCmd(env, []string{"get", bad, "--json"})
			assertExitCode(t, err, qmpExitInvalid)
			qe := decodeJSONError(t, buf.Bytes())
			if qe.Error.Code != qmpInvalidRequest || qe.Error.Details["field"] != "run_id" || qe.Error.Details["reason"] != "prefix_disallowed" {
				t.Fatalf("short prefix %q err=%+v", bad, qe.Error)
			}
		}

		for _, badArgs := range [][]string{
			{"get", "--json"},
			{"get", testGoalDoneCanonical, testGoalParkedCanonical, "--json"},
			{"get", " " + testGoalDoneCanonical, "--json"},
			{"get", "RUN-G-9a1b2c3d4e5f", "--json"},
			{"get", "--unknown-flag", testGoalDoneCanonical, "--json"},
		} {
			env, buf := workTestEnv(testUnifiedStateDir, nil)
			err := workCmd(env, badArgs)
			assertExitCode(t, err, qmpExitInvalid)
			qe := decodeJSONError(t, buf.Bytes())
			if qe.Error.Code != qmpInvalidRequest {
				t.Fatalf("bad args %q code=%q, want invalid_request", badArgs, qe.Error.Code)
			}
		}
	})

	t.Run("missing and reserved run-a-* IDs exit 11", func(t *testing.T) {
		for _, id := range []string{"run-g-000000000000", testReservedCanonical} {
			env, buf := workTestEnv(testUnifiedStateDir, nil)
			err := workCmd(env, []string{"get", id, "--json"})
			assertExitCode(t, err, qmpExitNotFound)
			qe := decodeJSONError(t, buf.Bytes())
			if qe.Error.Code != qmpNotFound {
				t.Fatalf("%q code=%q, want not_found", id, qe.Error.Code)
			}
		}
	})

	t.Run("corrupt record exits 15 with corrupt_record code", func(t *testing.T) {
		corruptDir := filepath.Join(testUnifiedCorruptDir, "delegation-torn-jsonl")
		env, buf := workTestEnv(corruptDir, nil)
		err := workCmd(env, []string{"get", "run-g-aaaaaaaaaaaa", "--json"})
		assertExitCode(t, err, qmpExitUnavailable)
		qe := decodeJSONError(t, buf.Bytes())
		if qe.Error.Code != qmpUnavailable || qe.Error.Details["code"] != WorkUncertaintyCorruptRecord {
			t.Fatalf("corrupt get err = %+v, want unavailable + corrupt_record", qe.Error)
		}
	})
}

func TestWorkCmdList(t *testing.T) {
	t.Run("lists both stores with local_best_effort and supports filters", func(t *testing.T) {
		env, buf := workTestEnv(testUnifiedStateDir, nil)
		if err := workCmd(env, []string{"list", "--json"}); err != nil {
			t.Fatalf("work list --json: %v", err)
		}
		var got WorkRunListEnvelope
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &got); err != nil {
			t.Fatalf("decode list JSON: %v", err)
		}
		if got.V != qmpVersion || got.Kind != WorkEnvelopeKindRunList || got.SnapshotQuality != WorkSnapshotBestEffort {
			t.Fatalf("list header = (%d, %q, %q)", got.V, got.Kind, got.SnapshotQuality)
		}
		if got.AuthorityGrade != WorkAuthorityLocalStore || got.AsOf.Authoritative || len(got.Runs) != 7 {
			t.Fatalf("list runs=%d auth=%q authoritative=%v", len(got.Runs), got.AuthorityGrade, got.AsOf.Authoritative)
		}

		// Filtered list: kind=goal, active, limit=1.
		env2, buf2 := workTestEnv(testUnifiedStateDir, nil)
		if err := workCmd(env2, []string{"list", "--kind", "goal", "--active", "--limit", "1", "--json"}); err != nil {
			t.Fatalf("filtered list: %v", err)
		}
		var filtered WorkRunListEnvelope
		if err := json.Unmarshal(bytes.TrimSpace(buf2.Bytes()), &filtered); err != nil {
			t.Fatalf("decode filtered: %v", err)
		}
		if len(filtered.Runs) != 1 || filtered.Runs[0].RunID != testGoalParkedCanonical {
			t.Fatalf("filtered runs = %+v, want [%s]", filtered.Runs, testGoalParkedCanonical)
		}
	})

	t.Run("empty state dir returns empty array and text message", func(t *testing.T) {
		empty := filepath.Join(t.TempDir(), "does-not-exist")
		env, buf := workTestEnv(empty, nil)
		if err := workCmd(env, []string{"list", "--json"}); err != nil {
			t.Fatalf("empty list --json: %v", err)
		}
		var got WorkRunListEnvelope
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &got); err != nil {
			t.Fatalf("decode empty list: %v", err)
		}
		if got.Runs == nil || len(got.Runs) != 0 || got.SnapshotQuality != WorkSnapshotBestEffort {
			t.Fatalf("empty list = %+v", got)
		}
		if _, err := os.Stat(empty); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing state dir was created: %v", err)
		}

		envTxt, bufTxt := workTestEnv(empty, nil)
		if err := workCmd(envTxt, []string{"list"}); err != nil {
			t.Fatalf("empty list text: %v", err)
		}
		if strings.TrimSpace(bufTxt.String()) != "no runs" {
			t.Fatalf("empty list text = %q, want no runs", bufTxt.String())
		}
	})

	t.Run("invalid filters exit 10 and corrupt store exits 15", func(t *testing.T) {
		for _, args := range [][]string{
			{"list", "--kind", "bogus", "--json"},
			{"list", "--state", "bogus", "--json"},
			{"list", "--limit", "-1", "--json"},
			{"list", "unexpected-positional", "--json"},
		} {
			env, buf := workTestEnv(testUnifiedStateDir, nil)
			err := workCmd(env, args)
			assertExitCode(t, err, qmpExitInvalid)
			qe := decodeJSONError(t, buf.Bytes())
			if qe.Error.Code != qmpInvalidRequest {
				t.Fatalf("%q code=%q, want invalid_request", args, qe.Error.Code)
			}
		}

		corruptDir := filepath.Join(testUnifiedCorruptDir, "job-bad-digest")
		env, buf := workTestEnv(corruptDir, nil)
		err := workCmd(env, []string{"list", "--json"})
		assertExitCode(t, err, qmpExitUnavailable)
		qe := decodeJSONError(t, buf.Bytes())
		if qe.Error.Code != qmpUnavailable || qe.Error.Details["code"] != WorkUncertaintyCorruptRecord {
			t.Fatalf("corrupt list err = %+v, want unavailable + corrupt_record", qe.Error)
		}
	})
}

func TestWorkCmdWaitExitCodes(t *testing.T) {
	t.Run("done(0), canceled(5), timeout(6), blocked(3), needs_tj(4)", func(t *testing.T) {
		// 0: done (goal)
		env, buf := workTestEnv(testUnifiedStateDir, nil)
		err := workCmd(env, []string{"wait", testGoalDoneCanonical, "--json"})
		assertExitCode(t, err, 0)
		var out WorkRunWaitEnvelope
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &out); err != nil {
			t.Fatalf("decode done wait: %v", err)
		}
		if out.TimedOut || out.State != DelegationDone || !out.Terminal {
			t.Fatalf("done wait = %+v", out)
		}

		// 5: canceled (verb via exact legacy 64-hex)
		env, buf = workTestEnv(testUnifiedStateDir, nil)
		err = workCmd(env, []string{"wait", testVerbCanceledNativeID, "--json"})
		assertExitCode(t, err, delegationExitCanceled)
		out = WorkRunWaitEnvelope{}
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &out); err != nil {
			t.Fatalf("decode canceled wait: %v", err)
		}
		if out.TimedOut || !out.Canceled || out.RunID != testVerbCanceledCanonical || !out.LegacyRef.AliasUsed {
			t.Fatalf("canceled wait = %+v", out)
		}

		// 6: timeout (non-terminal parked goal)
		env, buf = workTestEnv(testUnifiedStateDir, nil)
		err = workCmd(env, []string{"wait", testGoalParkedCanonical, "--timeout", "20ms", "--json"})
		assertExitCode(t, err, delegationExitTimeout)
		var ee *exitError
		if errors.As(err, &ee) && ee.err != nil {
			t.Fatalf("work wait --json timeout must keep stderr quiet (ee.err=nil), got %v", ee.err)
		}
		out = WorkRunWaitEnvelope{}
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &out); err != nil {
			t.Fatalf("decode timeout wait: %v", err)
		}
		if !out.TimedOut || out.Terminal || out.State != DelegationParked {
			t.Fatalf("timeout wait = %+v", out)
		}

		// 3: blocked (non-canceled) and 4: needs_tj
		for _, tc := range []struct {
			name     string
			event    string
			wantCode int
			wantSt   string
		}{
			{"blocked", `{"at":"2026-12-06T02:20:00Z","state":"blocked","summary":"blocked"}`, delegationExitBlocked, DelegationBlocked},
			{"needs_tj", `{"at":"2026-12-06T02:20:00Z","state":"needs_tj","summary":"needs decision"}`, delegationExitNeedsTJ, DelegationNeedsTJ},
		} {
			state := t.TempDir()
			copyFixtureTree(t, testUnifiedStateDir, state)
			evPath := filepath.Join(state, "delegations", testGoalParkedNativeID, "events.jsonl")
			f, ferr := os.OpenFile(evPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if ferr != nil {
				t.Fatal(ferr)
			}
			if _, werr := f.WriteString(tc.event + "\n"); werr != nil {
				t.Fatal(werr)
			}
			if cerr := f.Close(); cerr != nil {
				t.Fatal(cerr)
			}

			wenv, wbuf := workTestEnv(state, nil)
			werr := workCmd(wenv, []string{"wait", testGoalParkedCanonical, "--json"})
			assertExitCode(t, werr, tc.wantCode)
			var wout WorkRunWaitEnvelope
			if uerr := json.Unmarshal(bytes.TrimSpace(wbuf.Bytes()), &wout); uerr != nil {
				t.Fatalf("%s decode: %v", tc.name, uerr)
			}
			if wout.TimedOut || !wout.Terminal || wout.State != tc.wantSt {
				t.Fatalf("%s wait = %+v", tc.name, wout)
			}
		}
	})

	t.Run("protocol error exits 10, 11, 15", func(t *testing.T) {
		for _, args := range [][]string{
			{"wait", "7263c2", "--json"},
			{"wait", testGoalParkedCanonical, "--timeout", "0s", "--json"},
			{"wait", testGoalParkedCanonical, "--timeout", "-1s", "--json"},
			{"wait", testGoalParkedCanonical, "--timeout", "notaduration", "--json"},
			{"wait", "--json"},
		} {
			env, buf := workTestEnv(testUnifiedStateDir, nil)
			err := workCmd(env, args)
			assertExitCode(t, err, qmpExitInvalid)
			qe := decodeJSONError(t, buf.Bytes())
			if qe.Error.Code != qmpInvalidRequest {
				t.Fatalf("%q code=%q, want invalid_request", args, qe.Error.Code)
			}
		}

		env, buf := workTestEnv(testUnifiedStateDir, nil)
		err := workCmd(env, []string{"wait", testReservedCanonical, "--json"})
		assertExitCode(t, err, qmpExitNotFound)
		if qe := decodeJSONError(t, buf.Bytes()); qe.Error.Code != qmpNotFound {
			t.Fatalf("reserved wait code=%q, want not_found", qe.Error.Code)
		}

		corruptDir := filepath.Join(testUnifiedCorruptDir, "job-torn-jsonl")
		env, buf = workTestEnv(corruptDir, nil)
		err = workCmd(env, []string{"wait", testCorruptJobCanonical, "--json"})
		assertExitCode(t, err, qmpExitUnavailable)
		if qe := decodeJSONError(t, buf.Bytes()); qe.Error.Code != qmpUnavailable || qe.Error.Details["code"] != WorkUncertaintyCorruptRecord {
			t.Fatalf("corrupt wait err = %+v", qe.Error)
		}
	})
}

func TestWorkCmdRefusesWritesAnswerAndArbitraryArgv(t *testing.T) {
	cases := []struct {
		name           string
		args           []string
		wantExit       int
		wantCode       qmpCode
		wantReason     string
		wantRedirectOp string
	}{
		{"submit goal missing key", []string{"submit", "--kind", "goal", "--goal", "do thing", "--json"}, qmpExitInvalid, qmpInvalidRequest, "", ""},
		{"submit goal mentioning word answer without key", []string{"submit", "--kind", "goal", "--goal", "answer", "--json"}, qmpExitInvalid, qmpInvalidRequest, "", ""},
		{"submit verb close", []string{"submit", "--kind", "verb", "--verb", "CLOSE", "--target", "work-0142", "--key", "k-close", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "", ""},
		{"submit verb merge", []string{"submit", "--kind", "verb", "--verb", "MERGE", "--target", "work-0142", "--key", "k-merge", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "", ""},
		{"submit verb dispatch", []string{"submit", "--kind", "verb", "--verb", "DISPATCH", "--target", "work-0142", "--key", "k-disp", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "", ""},
		{"submit verb hold held", []string{"submit", "--kind", "verb", "--verb", "HOLD", "--target", "work-0142", "--key", "k-hold", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "verb_held_on_existing_command", ""},
		{"submit verb resume held", []string{"submit", "--kind", "verb", "--verb", "RESUME", "--target", "work-0142", "--key", "k-res", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "verb_held_on_existing_command", ""},
		{"submit verb stop held", []string{"submit", "--kind", "verb", "--verb", "STOP", "--target", "work-0142", "--key", "k-stop", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "verb_held_on_existing_command", ""},
		{"cancel missing key", []string{"cancel", testGoalParkedCanonical, "--json"}, qmpExitInvalid, qmpInvalidRequest, "", ""},
		{"reply", []string{"reply", testGoalParkedCanonical, "--json"}, qmpExitInvalid, qmpInvalidRequest, "write_subcommand_disabled", ""},
		{"amend", []string{"amend", testGoalDoneCanonical, "--json"}, qmpExitInvalid, qmpInvalidRequest, "write_subcommand_disabled", ""},
		{"request-authorization", []string{"request-authorization", "--json"}, qmpExitInvalid, qmpInvalidRequest, "write_subcommand_disabled", ""},
		{"answer subcommand", []string{"answer", "work-0142", "1", "--json"}, qmpExitInvalid, qmpInvalidRequest, "answer_forbidden", "decision.answer"},
		{"submit verb ANSWER", []string{"submit", "--kind", "verb", "--verb", "ANSWER", "--target", "work-0142", "--choice", "1", "--key", "k1", "--json"}, qmpExitInvalid, qmpInvalidRequest, "answer_forbidden", "decision.answer"},
		{"submit --verb=answer", []string{"submit", "--verb=answer", "--json"}, qmpExitInvalid, qmpInvalidRequest, "answer_forbidden", "decision.answer"},
		{"submit verb EXEC argv", []string{"submit", "--kind", "verb", "--verb", "EXEC", "--argv", "gh pr merge 88", "--json"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
		{"run shim attempt", []string{"run", "--json", "--", "gh", "pr", "merge", "1"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
		{"exec subcommand", []string{"exec", "ls", "--json"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
		{"bare separator", []string{"--", "ls"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
		{"get separator", []string{"get", "--json", "--", "ls"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
		{"list separator", []string{"list", "--json", "--", "sh", "-c", "id"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
		{"wait separator", []string{"wait", testGoalDoneCanonical, "--json", "--", "echo", "hi"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
		{"spoofed --by on get", []string{"get", testGoalDoneCanonical, "--by", "coordinator", "--json"}, qmpExitInvalid, qmpInvalidRequest, "actor_is_channel_derived", ""},
		{"spoofed --actor on list", []string{"list", "--actor=operator", "--json"}, qmpExitInvalid, qmpInvalidRequest, "actor_is_channel_derived", ""},
		{"spoofed -by on wait", []string{"wait", testGoalDoneCanonical, "-by", "human", "--json"}, qmpExitInvalid, qmpInvalidRequest, "actor_is_channel_derived", ""},
		{"spoofed --by on submit", []string{"submit", "--kind", "goal", "--goal", "hi", "--key", "k1", "--by", "operator", "--json"}, qmpExitInvalid, qmpInvalidRequest, "actor_is_channel_derived", ""},
		{"spoofed --actor on cancel", []string{"cancel", testGoalParkedCanonical, "--key", "k1", "--actor", "operator", "--json"}, qmpExitInvalid, qmpInvalidRequest, "actor_is_channel_derived", ""},
		{"unknown subcommand", []string{"frobnicate", "--json"}, qmpExitInvalid, qmpInvalidRequest, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, buf := workTestEnv(testUnifiedStateDir, nil)
			err := workCmd(env, tc.args)
			assertExitCode(t, err, tc.wantExit)
			if workWantsJSON(tc.args) {
				qe := decodeJSONError(t, buf.Bytes())
				if qe.Error.Code != tc.wantCode {
					t.Fatalf("code=%q, want %q", qe.Error.Code, tc.wantCode)
				}
				if tc.wantReason != "" && qe.Error.Details["reason"] != tc.wantReason {
					t.Fatalf("details=%#v, want reason=%q", qe.Error.Details, tc.wantReason)
				}
				if tc.wantRedirectOp != "" && qe.Error.Details["redirect_operation"] != tc.wantRedirectOp {
					t.Fatalf("details=%#v, want redirect_operation=%q", qe.Error.Details, tc.wantRedirectOp)
				}
			}
		})
	}
}

func TestWorkCmdWorkerTaskScope(t *testing.T) {
	// Worker assigned to work-0143 can read its own run with agent projection,
	// gets uniform not_found for foreign task work-0142, and sees only work-0143 in list.
	workerEnv := map[string]string{"QUARTERMASTER_BEAD": "work-0143"}

	env, buf := workTestEnv(testUnifiedStateDir, workerEnv)
	if err := workCmd(env, []string{"get", testGoalDoneCanonical, "--json"}); err != nil {
		t.Fatalf("worker own-task get: %v", err)
	}
	var own WorkRunEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &own); err != nil {
		t.Fatalf("decode own: %v", err)
	}
	if !slices.Contains(own.Redactions, "operator_free_text") || !slices.Contains(own.Redactions, "host_paths") {
		t.Fatalf("worker projection redactions = %v, want operator_free_text + host_paths", own.Redactions)
	}

	// Foreign task returns uniform not_found (exit 11).
	env, buf = workTestEnv(testUnifiedStateDir, workerEnv)
	err := workCmd(env, []string{"get", testGoalParkedCanonical, "--json"})
	assertExitCode(t, err, qmpExitNotFound)
	if qe := decodeJSONError(t, buf.Bytes()); qe.Error.Code != qmpNotFound {
		t.Fatalf("foreign task err = %+v, want not_found", qe.Error)
	}

	// List returns only work-0143 runs (2 runs in fixture).
	env, buf = workTestEnv(testUnifiedStateDir, workerEnv)
	if err := workCmd(env, []string{"list", "--json"}); err != nil {
		t.Fatalf("worker list: %v", err)
	}
	var list WorkRunListEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &list); err != nil {
		t.Fatalf("decode worker list: %v", err)
	}
	if len(list.Runs) != 2 {
		t.Fatalf("worker list count = %d, want 2", len(list.Runs))
	}
	for _, r := range list.Runs {
		if r.Task != "work-0143" {
			t.Fatalf("worker list leaked foreign task %q", r.Task)
		}
	}

	// Invalid QUARTERMASTER_BEAD fails closed with exit 14 (not_authorized) before touching storage.
	env, buf = workTestEnv(testUnifiedStateDir, map[string]string{"QUARTERMASTER_BEAD": "../escape"})
	err = workCmd(env, []string{"get", testGoalDoneCanonical, "--json"})
	assertExitCode(t, err, qmpExitNotPermitted)
	if qe := decodeJSONError(t, buf.Bytes()); qe.Error.Code != qmpNotAuthorized {
		t.Fatalf("invalid worker task err = %+v, want not_authorized", qe.Error)
	}
}

func TestWorkCmdLayer2OperatorFenceInProcess(t *testing.T) {
	clearWorkTestEnv(t)
	root := t.TempDir()
	cfgDir := filepath.Join(root, "config")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	copyFixtureTree(t, testUnifiedStateDir, stateDir)
	// Intentionally omit repo = ... so we also verify custom operator loading on repo-less hosts.
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("operator = \"alice\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_CONFIG_DIR", cfgDir)
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)

	cases := [][]string{
		{"work", "get", testGoalDoneCanonical, "--by", "alice"},
		{"work", "get", testGoalDoneCanonical, "--by=operator", "--json"},
		{"work", "list", "--by", "human", "--json"},
		{"work", "wait", testGoalDoneCanonical, "-by", "TJ", "--json"},
		{"work", "submit", "--by", "alice", "--json"},
		{"work", "cancel", testGoalParkedCanonical, "--by=operator", "--json"},
		{"work", "help", "--by", "human", "--json"},
		{"work", "--by", "alice", "--json"},
	}
	for _, layerKey := range []string{layerEnv, layerEnvLegacy} {
		t.Run(layerKey, func(t *testing.T) {
			t.Setenv(layerEnv, "")
			t.Setenv(layerEnvLegacy, "")
			t.Setenv(layerKey, layerExec)
			for _, args := range cases {
				var err error
				out := captureStdout(t, func() {
					err = run(args)
				})
				if !errors.Is(err, errLayer2Operator) {
					t.Errorf("run(%q) = %v, want errLayer2Operator", args, err)
					continue
				}
				assertExitCode(t, err, qmpExitNotPermitted)
				if workWantsJSON(args[1:]) {
					qe := decodeJSONError(t, []byte(out))
					if qe.Error.Code != qmpNotAuthorized {
						t.Errorf("run(%q) JSON code = %q, want not_authorized", args, qe.Error.Code)
					}
				}
			}
			// Without --by, Layer 2 can still read fleet runs.
			out := captureStdout(t, func() {
				if err := run([]string{"work", "get", testGoalDoneCanonical, "--json"}); err != nil {
					t.Fatalf("Layer 2 work get without --by: %v", err)
				}
			})
			var got WorkRunEnvelope
			if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &got); err != nil || got.RunID != testGoalDoneCanonical {
				t.Fatalf("Layer 2 work get output = %q (%v)", out, err)
			}
		})
	}
}

func TestWorkCmdHelpAndRegistry(t *testing.T) {
	if !slices.ContainsFunc(registeredCommands(), func(s string) bool {
		return strings.HasPrefix(s, "quartermaster work ")
	}) {
		t.Fatalf("work not listed in registeredCommands: %v", registeredCommands())
	}
	env, buf := workTestEnv(testUnifiedStateDir, nil)
	for _, args := range [][]string{nil, {"help"}, {"--help"}, {"-h"}, {"get", "--help"}, {"list", "--help"}, {"wait", "--help"}} {
		buf.Reset()
		if err := workCmd(env, args); err != nil {
			t.Fatalf("workCmd(%q): %v", args, err)
		}
		if !strings.Contains(buf.String(), "quartermaster work") {
			t.Fatalf("workCmd(%q) output missing usage: %q", args, buf.String())
		}
	}
}

// buildTestQuartermasterBinary compiles the package binary once into t.TempDir()
// for end-to-end subprocess integration tests.
func buildTestQuartermasterBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "quartermaster")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func cleanSubprocessEnv(home, pathOverride string, extra ...string) []string {
	dropPrefix := []string{
		"QUARTERMASTER_", "FLATCIRCLE_", "KELPIE_", "SHEPHERD_",
		"XDG_CONFIG_HOME=", "XDG_STATE_HOME=", "BEADS_DIR=", "BEADS_ACTOR=", "HOME=", "PATH=",
	}
	var env []string
	for _, kv := range os.Environ() {
		skip := false
		for _, p := range dropPrefix {
			if strings.HasPrefix(kv, p) {
				skip = true
				break
			}
		}
		if !skip {
			env = append(env, kv)
		}
	}
	env = append(env, "HOME="+home)
	if pathOverride != "" {
		env = append(env, "PATH="+pathOverride)
	} else {
		env = append(env, "PATH="+os.Getenv("PATH"))
	}
	env = append(env, extra...)
	return env
}

func runSubprocess(t *testing.T, bin, cwd string, env []string, args ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = cwd
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("exec %q: %v", args, err)
		}
		code = exitErr.ExitCode()
	}
	return outBuf.String(), errBuf.String(), code
}

func setupLegacyHome(t *testing.T, readOnly bool) (homeDir, nonGitCwd string) {
	t.Helper()
	homeDir = t.TempDir()
	nonGitCwd = t.TempDir()
	cfgLegacy := filepath.Join(homeDir, ".config", "flatcircle")
	stateLegacy := filepath.Join(homeDir, ".local", "state", "flatcircle")
	if err := os.MkdirAll(cfgLegacy, 0o700); err != nil {
		t.Fatal(err)
	}
	// Legacy config with custom operator and intentionally NO repo.
	if err := os.WriteFile(filepath.Join(cfgLegacy, "config.toml"), []byte("operator = \"alice\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	copyFixtureTree(t, testUnifiedStateDir, stateLegacy)
	if readOnly {
		chmodTreeReadOnly(t, homeDir)
	}
	return homeDir, nonGitCwd
}

// End-to-end integration test verifying:
//   - quartermaster work get|list|wait --json against BOTH read-only (0500/0400)
//     and writable (0700) legacy-layout directories without a git repo produces
//     zero directory renames, symlinks, or created/modified files;
//   - layer2OperatorFence is strictly enforced on the pre-migration bypass path;
//   - quartermaster run -- gh ... shim path remains untouched;
//   - corrupt_record surfaces explicitly with exit 15.
func TestWorkCLIIntegrationReadOnlyLegacyNoRepo(t *testing.T) {
	bin := buildTestQuartermasterBinary(t)

	for _, mode := range []struct {
		name     string
		readOnly bool
	}{
		{"read-only 0500/0400 legacy layout", true},
		{"writable 0700 legacy layout (proves migrateDirs never runs)", false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			home, cwd := setupLegacyHome(t, mode.readOnly)
			before := captureInertTreeSnapshot(t, home)
			baseEnv := cleanSubprocessEnv(home, "")

			// 1. work get canonical
			out, errOut, code := runSubprocess(t, bin, cwd, baseEnv, "work", "get", testGoalParkedCanonical, "--json")
			if code != 0 || errOut != "" {
				t.Fatalf("work get canonical: code=%d stderr=%q stdout=%q", code, errOut, out)
			}
			var got WorkRunEnvelope
			if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &got); err != nil || got.RunID != testGoalParkedCanonical || got.LegacyRef.AliasUsed {
				t.Fatalf("work get canonical decoded=%+v err=%v", got, err)
			}

			// 2. work get exact bare legacy delegation and 64-hex job
			out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, "work", "get", testGoalParkedNativeID, "--json")
			if code != 0 || errOut != "" {
				t.Fatalf("work get legacy dlg: code=%d stderr=%q", code, errOut)
			}
			got = WorkRunEnvelope{}
			if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &got); err != nil || got.RunID != testGoalParkedCanonical || !got.LegacyRef.AliasUsed {
				t.Fatalf("work get legacy dlg decoded=%+v err=%v", got, err)
			}

			out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, "work", "get", testVerbParkedMergeNativeID, "--json")
			if code != 0 || errOut != "" {
				t.Fatalf("work get legacy job: code=%d stderr=%q", code, errOut)
			}
			got = WorkRunEnvelope{}
			if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &got); err != nil || got.RunID != testVerbParkedMergeCanonical || !got.LegacyRef.AliasUsed {
				t.Fatalf("work get legacy job decoded=%+v err=%v", got, err)
			}

			// 3. short hex prefix rejected with exit 10
			out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, "work", "get", "7263c2", "--json")
			if code != qmpExitInvalid || errOut != "" {
				t.Fatalf("short prefix: code=%d stderr=%q stdout=%q", code, errOut, out)
			}
			qe := decodeJSONError(t, []byte(out))
			if qe.Error.Code != qmpInvalidRequest || qe.Error.Details["reason"] != "prefix_disallowed" {
				t.Fatalf("short prefix error = %+v", qe.Error)
			}

			// 4. work list --json
			out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, "work", "list", "--json")
			if code != 0 || errOut != "" {
				t.Fatalf("work list: code=%d stderr=%q", code, errOut)
			}
			var list WorkRunListEnvelope
			if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &list); err != nil || list.SnapshotQuality != WorkSnapshotBestEffort || len(list.Runs) != 7 {
				t.Fatalf("work list decoded=(quality=%q len=%d) err=%v", list.SnapshotQuality, len(list.Runs), err)
			}

			// 5. work wait: done (0), canceled (5), timeout (6)
			out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, "work", "wait", testGoalDoneCanonical, "--json")
			if code != 0 || errOut != "" {
				t.Fatalf("work wait done: code=%d stderr=%q", code, errOut)
			}
			var waitOut WorkRunWaitEnvelope
			if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &waitOut); err != nil || waitOut.TimedOut || waitOut.State != DelegationDone {
				t.Fatalf("work wait done = %+v (%v)", waitOut, err)
			}

			out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, "work", "wait", testVerbCanceledCanonical, "--json")
			if code != delegationExitCanceled || errOut != "" {
				t.Fatalf("work wait canceled: code=%d stderr=%q", code, errOut)
			}

			out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, "work", "wait", testGoalParkedCanonical, "--timeout", "25ms", "--json")
			if code != delegationExitTimeout || errOut != "" {
				t.Fatalf("work wait timeout: code=%d stderr=%q stdout=%q", code, errOut, out)
			}
			waitOut = WorkRunWaitEnvelope{}
			if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &waitOut); err != nil || !waitOut.TimedOut || waitOut.State != DelegationParked {
				t.Fatalf("work wait timeout = %+v (%v)", waitOut, err)
			}

			// 6. bare work / work help / --help / -h stay inert with empty stderr
			for _, helpArgs := range [][]string{
				{"work"},
				{"work", "help"},
				{"work", "--help"},
				{"work", "-h"},
			} {
				out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, helpArgs...)
				if code != 0 || errOut != "" || !strings.Contains(out, "quartermaster work") {
					t.Fatalf("%q: code=%d stderr=%q stdout=%q", helpArgs, code, errOut, out)
				}
			}

			// 7. disabled write/ANSWER/argv/unknown subcommands stay inert with exit 10 and empty stderr
			for _, tc := range []struct {
				args       []string
				wantReason string
				wantRedir  string
			}{
				{[]string{"work", "reply", testGoalParkedCanonical, "--json"}, "write_subcommand_disabled", ""},
				{[]string{"work", "amend", testGoalDoneCanonical, "--json"}, "write_subcommand_disabled", ""},
				{[]string{"work", "request-authorization", "--json"}, "write_subcommand_disabled", ""},
				{[]string{"work", "submit", "--kind", "verb", "--verb", "ANSWER", "--target", "work-0142", "--json"}, "answer_forbidden", "decision.answer"},
				{[]string{"work", "submit", "--kind", "verb", "--verb", "EXEC", "--argv", "ls", "--json"}, "arbitrary_argv_forbidden", ""},
				{[]string{"work", "answer", "work-0142", "1", "--json"}, "answer_forbidden", "decision.answer"},
				{[]string{"work", "run", "--json", "--", "gh", "pr", "merge", "1"}, "arbitrary_argv_forbidden", ""},
				{[]string{"work", "exec", "ls", "--json"}, "arbitrary_argv_forbidden", ""},
				{[]string{"work", "get", "--json", "--", "ls"}, "arbitrary_argv_forbidden", ""},
				{[]string{"work", "frobnicate", "--json"}, "", ""},
			} {
				out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, tc.args...)
				if code != qmpExitInvalid || errOut != "" {
					t.Fatalf("%q: code=%d stderr=%q stdout=%q", tc.args, code, errOut, out)
				}
				qe = decodeJSONError(t, []byte(out))
				if qe.Error.Code != qmpInvalidRequest {
					t.Fatalf("%q error = %+v, want invalid_request", tc.args, qe.Error)
				}
				if tc.wantReason != "" && qe.Error.Details["reason"] != tc.wantReason {
					t.Fatalf("%q error = %+v, want reason=%q", tc.args, qe.Error, tc.wantReason)
				}
				if tc.wantRedir != "" && qe.Error.Details["redirect_operation"] != tc.wantRedir {
					t.Fatalf("%q error = %+v, want redirect_operation=%q", tc.args, qe.Error, tc.wantRedir)
				}
			}
			out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, "work", "--", "ls")
			if code != qmpExitInvalid || out != "" || !strings.Contains(errOut, "invalid_request") {
				t.Fatalf("work -- ls: code=%d stdout=%q stderr=%q", code, out, errOut)
			}

			// 8. layer2OperatorFence enforced on bypass path for BOTH read-only and refused work subcommands
			execEnv := cleanSubprocessEnv(home, "", layerEnv+"="+layerExec)
			for _, fencedArgs := range [][]string{
				{"work", "get", testGoalDoneCanonical, "--by", "alice", "--json"},
				{"work", "submit", "--by", "alice", "--json"},
				{"work", "submit", "--by", "operator", "--json"},
				{"work", "help", "--by", "alice", "--json"},
			} {
				out, errOut, code = runSubprocess(t, bin, cwd, execEnv, fencedArgs...)
				if code != qmpExitNotPermitted || errOut != "" {
					t.Fatalf("layer2 fence %q: code=%d stderr=%q stdout=%q", fencedArgs, code, errOut, out)
				}
				qe = decodeJSONError(t, []byte(out))
				if qe.Error.Code != qmpNotAuthorized || qe.Error.Details["reason"] != "layer2_operator_fence" {
					t.Fatalf("layer2 fence %q JSON error = %+v", fencedArgs, qe.Error)
				}
			}

			for _, fencedPlain := range [][]string{
				{"work", "list", "--by=operator"},
				{"work", "submit", "--by", "operator"},
			} {
				out, errOut, code = runSubprocess(t, bin, cwd, execEnv, fencedPlain...)
				if code != qmpExitNotPermitted || out != "" || !strings.Contains(errOut, "Layer 2") {
					t.Fatalf("layer2 fence plain %q: code=%d stdout=%q stderr=%q", fencedPlain, code, out, errOut)
				}
			}

			// 9. Verify zero directory renames, symlinks, or file mutations anywhere under $HOME.
			for _, absent := range []string{
				filepath.Join(home, ".config", "quartermaster"),
				filepath.Join(home, ".local", "state", "quartermaster"),
			} {
				if _, err := os.Lstat(absent); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected migrated path %s: err=%v", absent, err)
				}
			}
			after := captureInertTreeSnapshot(t, home)
			if !slices.Equal(before, after) {
				t.Fatalf("legacy tree mutated during read-only work commands!\nbefore=%+v\nafter=%+v", before, after)
			}
		})
	}

	t.Run("quartermaster run -- gh shim path untouched", func(t *testing.T) {
		home := t.TempDir()
		cwd := t.TempDir()
		fakeBin := t.TempDir()
		stubPath := filepath.Join(fakeBin, "gh")
		if err := os.WriteFile(stubPath, []byte("#!/bin/sh\nprintf 'stub-gh:%s\\n' \"$*\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		env := cleanSubprocessEnv(home, fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, errOut, code := runSubprocess(t, bin, cwd, env, "run", "--", "gh", "--version")
		if code != 0 || errOut != "" || strings.TrimSpace(out) != "stub-gh:--version" {
			t.Fatalf("quartermaster run -- gh --version: code=%d stdout=%q stderr=%q", code, out, errOut)
		}
	})

	t.Run("corrupt_record surfaces explicitly via subprocess", func(t *testing.T) {
		home := t.TempDir()
		cwd := t.TempDir()
		corruptAbs, err := filepath.Abs(filepath.Join(testUnifiedCorruptDir, "delegation-torn-jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		env := cleanSubprocessEnv(home, "", "QUARTERMASTER_STATE_DIR="+corruptAbs)
		for _, args := range [][]string{
			{"work", "get", "run-g-aaaaaaaaaaaa", "--json"},
			{"work", "list", "--json"},
			{"work", "wait", "run-g-aaaaaaaaaaaa", "--timeout", "20ms", "--json"},
		} {
			out, errOut, code := runSubprocess(t, bin, cwd, env, args...)
			if code != qmpExitUnavailable || errOut != "" {
				t.Fatalf("%q: code=%d stderr=%q stdout=%q", args, code, errOut, out)
			}
			qe := decodeJSONError(t, []byte(out))
			if qe.Error.Code != qmpUnavailable || qe.Error.Details["code"] != WorkUncertaintyCorruptRecord {
				t.Fatalf("%q error = %+v", args, qe.Error)
			}
		}
	})

	t.Run("missing state and config dirs on read-only home remain untouched", func(t *testing.T) {
		home := t.TempDir()
		cwd := t.TempDir()
		chmodTreeReadOnly(t, home)
		before := captureInertTreeSnapshot(t, home)
		env := cleanSubprocessEnv(home, "")

		out, errOut, code := runSubprocess(t, bin, cwd, env, "work", "list", "--json")
		if code != 0 || errOut != "" {
			t.Fatalf("empty home work list: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		var list WorkRunListEnvelope
		if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &list); err != nil || len(list.Runs) != 0 || list.SnapshotQuality != WorkSnapshotBestEffort {
			t.Fatalf("empty home list = %+v (%v)", list, err)
		}

		out, errOut, code = runSubprocess(t, bin, cwd, env, "work", "get", testGoalParkedCanonical, "--json")
		if code != qmpExitNotFound || errOut != "" {
			t.Fatalf("empty home work get: code=%d stderr=%q stdout=%q", code, errOut, out)
		}

		after := captureInertTreeSnapshot(t, home)
		if !slices.Equal(before, after) {
			t.Fatalf("empty read-only home mutated:\nbefore=%+v\nafter=%+v", before, after)
		}
	})

	t.Run("invalid config fails closed and still enforces layer2 fence", func(t *testing.T) {
		home := t.TempDir()
		cwd := t.TempDir()
		cfgDir := filepath.Join(home, ".config", "quartermaster")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("operator = \"alice\"\ngh_seconds = -5\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Layer 2 --by alice still hits fence (exit 14) even when another config field is invalid.
		execEnv := cleanSubprocessEnv(home, "", layerEnv+"="+layerExec)
		out, errOut, code := runSubprocess(t, bin, cwd, execEnv, "work", "get", testGoalDoneCanonical, "--by", "alice", "--json")
		if code != qmpExitNotPermitted || errOut != "" {
			t.Fatalf("invalid config layer2 fence: code=%d stderr=%q stdout=%q", code, errOut, out)
		}

		// Otherwise fails closed with exit 15 (unavailable) without leaking host config path.
		baseEnv := cleanSubprocessEnv(home, "")
		out, errOut, code = runSubprocess(t, bin, cwd, baseEnv, "work", "list", "--json")
		if code != qmpExitUnavailable || errOut != "" {
			t.Fatalf("invalid config list: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		if strings.Contains(out, home) {
			t.Fatalf("invalid config error leaked host path %q: %s", home, out)
		}
		qe := decodeJSONError(t, []byte(out))
		if qe.Error.Code != qmpUnavailable || qe.Error.Details["reason"] != "invalid_config" {
			t.Fatalf("invalid config error = %+v", qe.Error)
		}
	})

	t.Run("refused subcommands, ANSWER, arbitrary argv, and unsupported verbs leave state untouched", func(t *testing.T) {
		home := t.TempDir()
		cwd := t.TempDir()
		state := filepath.Join(home, ".local", "state", "quartermaster")
		copyFixtureTree(t, testUnifiedStateDir, state)
		before := captureInertTreeSnapshot(t, state)
		env := cleanSubprocessEnv(home, "")

		for _, tc := range []struct {
			args       []string
			wantExit   int
			wantCode   qmpCode
			wantReason string
			wantRedir  string
		}{
			{[]string{"work", "reply", testGoalParkedCanonical, "--json"}, qmpExitInvalid, qmpInvalidRequest, "write_subcommand_disabled", ""},
			{[]string{"work", "amend", testGoalDoneCanonical, "--json"}, qmpExitInvalid, qmpInvalidRequest, "write_subcommand_disabled", ""},
			{[]string{"work", "submit", "--kind", "verb", "--verb", "ANSWER", "--target", "work-0142", "--choice", "1", "--key", "k1", "--json"}, qmpExitInvalid, qmpInvalidRequest, "answer_forbidden", "decision.answer"},
			{[]string{"work", "submit", "--kind", "verb", "--verb", "EXEC", "--argv", "gh pr merge 88", "--json"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
			{[]string{"work", "submit", "--kind", "verb", "--verb", "CLOSE", "--target", "work-0142", "--key", "k2", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "", ""},
			{[]string{"work", "submit", "--kind", "verb", "--verb", "MERGE", "--target", "work-0142", "--key", "k3", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "", ""},
			{[]string{"work", "submit", "--kind", "verb", "--verb", "DISPATCH", "--target", "work-0142", "--key", "k4", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "", ""},
			{[]string{"work", "submit", "--kind", "verb", "--verb", "HOLD", "--target", "work-0142", "--key", "k5", "--json"}, qmpExitUnavailable, qmpUnsupportedAuthority, "verb_held_on_existing_command", ""},
			{[]string{"work", "answer", "work-0142", "1", "--json"}, qmpExitInvalid, qmpInvalidRequest, "answer_forbidden", "decision.answer"},
			{[]string{"work", "run", "--json", "--", "gh", "pr", "merge", "1"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
			{[]string{"work", "get", "--json", "--", "ls"}, qmpExitInvalid, qmpInvalidRequest, "arbitrary_argv_forbidden", ""},
		} {
			out, errOut, code := runSubprocess(t, bin, cwd, env, tc.args...)
			if code != tc.wantExit || errOut != "" {
				t.Fatalf("%q: code=%d stderr=%q stdout=%q", tc.args, code, errOut, out)
			}
			qe := decodeJSONError(t, []byte(out))
			if qe.Error.Code != tc.wantCode {
				t.Fatalf("%q error = %+v, want code=%q", tc.args, qe.Error, tc.wantCode)
			}
			if tc.wantReason != "" && qe.Error.Details["reason"] != tc.wantReason {
				t.Fatalf("%q error = %+v, want reason=%q", tc.args, qe.Error, tc.wantReason)
			}
			if tc.wantRedir != "" && qe.Error.Details["redirect_operation"] != tc.wantRedir {
				t.Fatalf("%q error = %+v, want redirect_operation=%q", tc.args, qe.Error, tc.wantRedir)
			}
		}

		after := captureInertTreeSnapshot(t, state)
		if !slices.Equal(before, after) {
			t.Fatalf("refused work invocations mutated state:\nbefore=%+v\nafter=%+v", before, after)
		}
	})

	t.Run("work submit and work cancel end-to-end via CLI flags and --file", func(t *testing.T) {
		home := t.TempDir()
		cwd := t.TempDir()
		env := cleanSubprocessEnv(home, "")

		// 1. Submit goal via CLI flags, replay identical, reject conflicting key.
		out, errOut, code := runSubprocess(t, bin, cwd, env,
			"work", "submit", "--kind", "goal", "--bead", "work-0301", "--goal", "Verify release checks.", "--key", "cli-goal-1", "--json")
		if code != 0 || errOut != "" {
			t.Fatalf("work submit goal: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		var goalAdm WorkAdmissionEnvelope
		if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &goalAdm); err != nil {
			t.Fatalf("decode goal admission: %v (%s)", err, out)
		}
		if goalAdm.Kind != WorkEnvelopeKindAdmission || goalAdm.Op != WorkOpRunSubmit ||
			goalAdm.Admission.Status != WorkAdmissionStatusAccepted || goalAdm.Admission.Deduped ||
			!strings.HasPrefix(goalAdm.Admission.RunID, "run-g-") {
			t.Fatalf("unexpected goal admission: %+v", goalAdm)
		}

		// Replay identical returns immutable original accepted_at + deduped=true.
		out, errOut, code = runSubprocess(t, bin, cwd, env,
			"work", "submit", "--kind", "goal", "--bead", "work-0301", "--goal", "Verify release checks.", "--key", "cli-goal-1", "--json")
		if code != 0 || errOut != "" {
			t.Fatalf("work submit goal replay: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		var goalReplay WorkAdmissionEnvelope
		if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &goalReplay); err != nil {
			t.Fatalf("decode goal replay: %v", err)
		}
		if !goalReplay.Admission.Deduped || goalReplay.Admission.RunID != goalAdm.Admission.RunID ||
			!goalReplay.Admission.AcceptedAt.Equal(goalAdm.Admission.AcceptedAt) {
			t.Fatalf("goal replay mismatch: got %+v want id=%q at=%v", goalReplay.Admission, goalAdm.Admission.RunID, goalAdm.Admission.AcceptedAt)
		}

		// Conflicting payload on same key -> exit 12 key_conflict with zero run_id leak.
		out, errOut, code = runSubprocess(t, bin, cwd, env,
			"work", "submit", "--kind", "goal", "--bead", "work-0302", "--goal", "Different goal.", "--key", "cli-goal-1", "--json")
		if code != qmpExitConflict || errOut != "" {
			t.Fatalf("work submit conflict: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		if strings.Contains(out, goalAdm.Admission.RunID) || strings.Contains(out, goalAdm.Admission.LegacyRef.ID) {
			t.Fatalf("conflict response leaked run_id: %s", out)
		}
		if qe := decodeJSONError(t, []byte(out)); qe.Error.Code != qmpKeyConflict {
			t.Fatalf("conflict code = %q, want key_conflict", qe.Error.Code)
		}

		// 2. Submit single-target STATUS via --file <json>.
		reqFile := filepath.Join(t.TempDir(), "status-req.json")
		if err := os.WriteFile(reqFile, []byte(`{"v":1,"op":"run.submit","idempotency_key":"cli-status-1","payload":{"kind":"verb","verb":"STATUS","target":"work-0301","why":"cli check"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		out, errOut, code = runSubprocess(t, bin, cwd, env, "work", "submit", "--file", reqFile, "--json")
		if code != 0 || errOut != "" {
			t.Fatalf("work submit --file status: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		var statusAdm WorkAdmissionEnvelope
		if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &statusAdm); err != nil {
			t.Fatalf("decode status admission: %v", err)
		}
		if statusAdm.Admission.RunKind != WorkRunKindVerb || statusAdm.Admission.Verb != JobVerbStatus || !strings.HasPrefix(statusAdm.Admission.RunID, "run-v-") {
			t.Fatalf("unexpected status admission: %+v", statusAdm)
		}

		// Reject duplicate JSON key in --file with exit 10.
		dupFile := filepath.Join(t.TempDir(), "dup-req.json")
		if err := os.WriteFile(dupFile, []byte(`{"v":1,"op":"run.submit","idempotency_key":"k-dup","payload":{"kind":"verb","verb":"STATUS","verb":"CLOSE","target":"work-0301"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		out, errOut, code = runSubprocess(t, bin, cwd, env, "work", "submit", "--file", dupFile, "--json")
		if code != qmpExitInvalid || errOut != "" {
			t.Fatalf("duplicate key file: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		if qe := decodeJSONError(t, []byte(out)); qe.Error.Code != qmpInvalidRequest || qe.Error.Details["reason"] != "duplicate_key" {
			t.Fatalf("duplicate key error = %+v", qe.Error)
		}

		// 3. Cancel queued goal via CLI flags, verify work get sees canceled=true, verify events poll sees run.created + run.finished.
		out, errOut, code = runSubprocess(t, bin, cwd, env,
			"work", "cancel", goalAdm.Admission.RunID, "--key", "cli-cancel-1", "--reason", "operator withdrew", "--json")
		if code != 0 || errOut != "" {
			t.Fatalf("work cancel: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		var cancelAdm WorkAdmissionEnvelope
		if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &cancelAdm); err != nil {
			t.Fatalf("decode cancel admission: %v", err)
		}
		if cancelAdm.Op != WorkOpRunCancel || cancelAdm.Admission.Status != WorkAdmissionStatusCanceled || cancelAdm.Admission.Deduped {
			t.Fatalf("unexpected cancel admission: %+v", cancelAdm)
		}

		out, errOut, code = runSubprocess(t, bin, cwd, env, "work", "get", goalAdm.Admission.RunID, "--json")
		if code != 0 || errOut != "" {
			t.Fatalf("work get after cancel: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		var obs WorkRunEnvelope
		if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &obs); err != nil {
			t.Fatalf("decode obs: %v", err)
		}
		if obs.State != DelegationBlocked || !obs.Canceled || !obs.Terminal {
			t.Fatalf("obs after cancel = (state=%q canceled=%v terminal=%v)", obs.State, obs.Canceled, obs.Terminal)
		}

		// Write minimal repo config so `events poll` (which requires repo in main.go)
		// can inspect the exact events emitted by the repo-less work submit/cancel calls.
		cfgDir := filepath.Join(home, ".config", "quartermaster")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("repo = \""+cwd+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, errOut, code = runSubprocess(t, bin, cwd, env, "events", "poll", "--since", "0", "--json")
		if code != 0 || errOut != "" {
			t.Fatalf("events poll: code=%d stderr=%q stdout=%q", code, errOut, out)
		}
		var evResp EventPollResponse
		if err := json.Unmarshal(bytes.TrimSpace([]byte(out)), &evResp); err != nil {
			t.Fatalf("decode events poll: %v", err)
		}
		var created, finished int
		for _, ev := range evResp.Events {
			if ev.Kind == qmpEventRunCreated {
				created++
			}
			if ev.Kind == qmpEventRunFinished {
				finished++
			}
		}
		if created != 2 || finished != 1 {
			t.Fatalf("events poll counts created=%d finished=%d, want 2 and 1", created, finished)
		}
	})
}
