package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

const (
	testUnifiedStateDir   = "testdata/protocol/unified/state"
	testUnifiedGoldenDir  = "testdata/protocol/unified/golden"
	testUnifiedCorruptDir = "testdata/protocol/unified/corrupt"
	testUnifiedLineage    = "inst-local-0000000000000001"
	testUnifiedInboxURL   = "http://control-host.example.ts.net:8642/inbox"

	testGoalParkedNativeID  = "dlg-9a1b2c3d4e5f"
	testGoalParkedCanonical = "run-g-9a1b2c3d4e5f"
	testGoalDoneNativeID    = "dlg-112233445566"
	testGoalDoneCanonical   = "run-g-112233445566"

	testVerbParkedMergeNativeID  = "7263c2ad664b684fcff247f4a05b369280e31cb6e2239cd2283566680609e69d"
	testVerbParkedMergeCanonical = "run-v-" + testVerbParkedMergeNativeID
	testVerbCloseDoneNativeID    = "66075f8a4fc9e3847a7b74dda3460bd6b49198539181b30c6b65155c4bcf7aec"
	testVerbCloseDoneCanonical   = "run-v-" + testVerbCloseDoneNativeID
	testVerbIndetermNativeID     = "8dca1f30f4e7dc775acd6f8d9c264e6bb25bb07e36802c6982d02450df0aedd1"
	testVerbIndetermCanonical    = "run-v-" + testVerbIndetermNativeID
	testVerbHeldDispatchNativeID = "0a3b2cce5ec63094a6fbea1397c8202f135541d310df2a967e7e5fd39259c92f"
	testVerbHeldDispatchCanon    = "run-v-" + testVerbHeldDispatchNativeID
	testVerbCanceledNativeID     = "2c36ac3736a5a6f7302e4b5a1ecb43c688f0b602eb354c010d48712758ccfb55"
	testVerbCanceledCanonical    = "run-v-" + testVerbCanceledNativeID

	testCorruptJobNativeID  = "5803cf9947edab81ac564050b103c084d045ac8f60ebfac83688ea676b44c700"
	testCorruptJobCanonical = "run-v-" + testCorruptJobNativeID
	testReservedCanonical   = "run-a-0123456789abcdef0123456789abcdef"
)

var testUnifiedNow = time.Date(2026, 12, 6, 2, 16, 0, 0, time.UTC)

func testUnifiedOpts(stateDir string) WorkRunOptions {
	return WorkRunOptions{
		StateDir:            stateDir,
		Now:                 testUnifiedNow,
		InstallationLineage: testUnifiedLineage,
		InboxURL:            testUnifiedInboxURL,
	}
}

func assertJSONMatchesGolden(t *testing.T, got any, goldenPath string) {
	t.Helper()
	gotBytes, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatalf("marshal got: %v", err)
	}
	gotBytes = append(gotBytes, '\n')

	wantBytes, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden %s: %v", goldenPath, err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("JSON mismatch vs %s\n--- got ---\n%s\n--- want ---\n%s", goldenPath, gotBytes, wantBytes)
	}
}

func TestWorkRunCanonicalBijectionAndSyntax(t *testing.T) {
	gotGoal, err := CanonicalDelegationRunID(testGoalParkedNativeID)
	if err != nil || gotGoal != testGoalParkedCanonical {
		t.Fatalf("CanonicalDelegationRunID = (%q, %v), want %q", gotGoal, err, testGoalParkedCanonical)
	}
	gotVerb, err := CanonicalJobRunID(testVerbParkedMergeNativeID)
	if err != nil || gotVerb != testVerbParkedMergeCanonical {
		t.Fatalf("CanonicalJobRunID = (%q, %v), want %q", gotVerb, err, testVerbParkedMergeCanonical)
	}

	if _, err := CanonicalDelegationRunID("dlg-9A1B2C3D4E5F"); err == nil {
		t.Fatal("expected uppercase delegation id to fail")
	}
	if _, err := CanonicalJobRunID("7263c2ad"); err == nil {
		t.Fatal("expected short job prefix to fail")
	}

	// Canonical parser accepts run-g-*, run-v-*, and reserved run-a-*.
	for _, tc := range []struct {
		input      string
		wantStore  string
		wantKind   string
		wantNative string
	}{
		{testGoalParkedCanonical, WorkRunStoreDelegations, WorkRunKindGoal, testGoalParkedNativeID},
		{testVerbParkedMergeCanonical, WorkRunStoreJobs, WorkRunKindVerb, testVerbParkedMergeNativeID},
		{testReservedCanonical, WorkRunStoreAuthoritative, "", testReservedCanonical},
	} {
		ref, err := ParseCanonicalRunID(tc.input)
		if err != nil {
			t.Fatalf("ParseCanonicalRunID(%q) error = %v", tc.input, err)
		}
		if ref.CanonicalID != tc.input || ref.Store != tc.wantStore || ref.Kind != tc.wantKind || ref.NativeID != tc.wantNative {
			t.Fatalf("ParseCanonicalRunID(%q) = %+v", tc.input, ref)
		}
		if ref.LegacyRef != nil && ref.LegacyRef.AliasUsed {
			t.Fatalf("canonical id %q must not set alias_used=true", tc.input)
		}

		// Local parser accepts all canonical IDs with alias_used=false as well.
		localRef, err := ParseLocalRunID(tc.input)
		if err != nil {
			t.Fatalf("ParseLocalRunID(%q) error = %v", tc.input, err)
		}
		if localRef.CanonicalID != tc.input || (localRef.LegacyRef != nil && localRef.LegacyRef.AliasUsed) {
			t.Fatalf("ParseLocalRunID(%q) = %+v", tc.input, localRef)
		}
	}

	// Exact bare legacy IDs: rejected by ParseCanonicalRunID, accepted by ParseLocalRunID with alias_used=true.
	for _, tc := range []struct {
		raw        string
		wantCanon  string
		wantStore  string
		wantNative string
	}{
		{testGoalParkedNativeID, testGoalParkedCanonical, WorkRunStoreDelegations, testGoalParkedNativeID},
		{testVerbParkedMergeNativeID, testVerbParkedMergeCanonical, WorkRunStoreJobs, testVerbParkedMergeNativeID},
	} {
		_, err := ParseCanonicalRunID(tc.raw)
		qe, ok := asQMPError(err)
		if !ok || qe.Code != qmpInvalidRequest || qe.HTTPStatus() != http.StatusBadRequest || qe.ExitCode() != qmpExitInvalid {
			t.Fatalf("ParseCanonicalRunID(%q) = %v, want invalid_request (400/10)", tc.raw, err)
		}
		if qe.Details["reason"] != "canonical_run_id_required" {
			t.Fatalf("ParseCanonicalRunID(%q) details = %#v, want reason=canonical_run_id_required", tc.raw, qe.Details)
		}

		ref, err := ParseLocalRunID(tc.raw)
		if err != nil {
			t.Fatalf("ParseLocalRunID(%q) error = %v", tc.raw, err)
		}
		if ref.CanonicalID != tc.wantCanon || ref.LegacyRef == nil || !ref.LegacyRef.AliasUsed || ref.LegacyRef.Store != tc.wantStore || ref.LegacyRef.ID != tc.wantNative {
			t.Fatalf("ParseLocalRunID(%q) = %+v", tc.raw, ref)
		}
	}

	// Short prefixes must be rejected syntactically with reason=prefix_disallowed on BOTH canonical and local lookups.
	shortPrefixes := []string{
		"7263c2",
		"7263c2ad664b",
		strings.Repeat("a", 63),
		"dlg-9a1b2c",
		"dlg-9a1b2c3d4e5",
		"run-g-9a1b2c",
		"run-v-7263c2ad",
		"run-a-0123456789abcdef",
	}
	for _, bad := range shortPrefixes {
		for _, fn := range []struct {
			name string
			call func(string) (WorkRunRef, error)
		}{
			{"ParseCanonicalRunID", ParseCanonicalRunID},
			{"ParseLocalRunID", ParseLocalRunID},
		} {
			_, err := fn.call(bad)
			qe, ok := asQMPError(err)
			if !ok || qe.Code != qmpInvalidRequest || qe.ExitCode() != qmpExitInvalid {
				t.Fatalf("%s(%q) = %v, want invalid_request (10)", fn.name, bad, err)
			}
			if qe.Details["field"] != "run_id" || qe.Details["reason"] != "prefix_disallowed" {
				t.Fatalf("%s(%q) details = %#v, want field=run_id reason=prefix_disallowed", fn.name, bad, qe.Details)
			}
		}
	}

	// Disjointness from other IDs, uppercase hex, whitespace, traversal, NUL.
	invalidIDs := []string{
		"",
		"   ",
		" " + testGoalParkedCanonical,
		testGoalParkedCanonical + " ",
		"RUN-G-9a1b2c3d4e5f",
		"run-g-9A1B2C3D4E5F",
		"DLG-9a1b2c3d4e5f",
		strings.ToUpper(testVerbParkedMergeNativeID),
		"dec-0123456789ab",
		"msg-0123456789ab",
		"sig-0123456789ab",
		"lse-0123456789ab",
		"evt-0123456789ab",
		"../delegations/dlg-9a1b2c3d4e5f",
		"run-g-9a1b2c3d4e5f/spec.json",
		"run-x-0123456789ab",
		"run-g-9a1b2c3d4e5f\x00",
	}
	for _, bad := range invalidIDs {
		for _, fn := range []func(string) (WorkRunRef, error){ParseCanonicalRunID, ParseLocalRunID} {
			_, err := fn(bad)
			qe, ok := asQMPError(err)
			if !ok || qe.Code != qmpInvalidRequest || qe.HTTPStatus() != http.StatusBadRequest || qe.ExitCode() != qmpExitInvalid {
				t.Fatalf("parse(%q) = %v, want invalid_request (400/10)", bad, err)
			}
		}
	}

	// Syntax validation runs BEFORE touching storage (even when StateDir is a corrupt regular file).
	badStateFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badStateFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		func() error {
			_, e := GetRunCanonical(testGoalParkedNativeID, WorkRunOptions{StateDir: badStateFile})
			return e
		}(),
		func() error { _, e := GetRunLocal("7263c2", WorkRunOptions{StateDir: badStateFile}); return e }(),
	} {
		qe, ok := asQMPError(err)
		if !ok || qe.Code != qmpInvalidRequest {
			t.Fatalf("syntax error against broken state dir = %v, want invalid_request before storage access", err)
		}
	}

	// Reserved run-a-* returns uniform not_found (404/11) without touching storage.
	for _, call := range []func(string, WorkRunOptions) (WorkRunEnvelope, error){GetRunCanonical, GetRunLocal} {
		_, err := call(testReservedCanonical, testUnifiedOpts(testUnifiedStateDir))
		qe, ok := asQMPError(err)
		if !ok || qe.Code != qmpNotFound || qe.HTTPStatus() != http.StatusNotFound || qe.ExitCode() != qmpExitNotFound {
			t.Fatalf("reserved run-a-* lookup = %v, want not_found (404/11)", err)
		}
		if len(qe.Details) != 0 {
			t.Fatalf("not_found must omit store-oracle details, got %#v", qe.Details)
		}
	}
}

func TestWorkRunInstallationLineageReadOnly(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "install-a")
	dirB := filepath.Join(base, "install-b")
	missing := filepath.Join(base, "does-not-exist")
	linkA := filepath.Join(base, "install-a-link")

	if err := os.MkdirAll(dirA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dirA, linkA); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dirA, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dirA, 0o700) })

	linA, err := WorkInstallationLineage(dirA)
	if err != nil {
		t.Fatalf("WorkInstallationLineage(dirA): %v", err)
	}
	linLink, err := WorkInstallationLineage(linkA)
	if err != nil {
		t.Fatalf("WorkInstallationLineage(linkA): %v", err)
	}
	linB, err := WorkInstallationLineage(dirB)
	if err != nil {
		t.Fatalf("WorkInstallationLineage(dirB): %v", err)
	}
	linMissing, err := WorkInstallationLineage(missing)
	if err != nil {
		t.Fatalf("WorkInstallationLineage(missing): %v", err)
	}

	for _, lin := range []string{linA, linLink, linB, linMissing} {
		if !strings.HasPrefix(lin, "inst-local-") || len(lin) != len("inst-local-")+16 {
			t.Fatalf("unexpected installation lineage format: %q", lin)
		}
		if strings.Contains(lin, base) || strings.Contains(lin, "/") {
			t.Fatalf("installation lineage leaked host path: %q", lin)
		}
	}
	if linA != linLink {
		t.Fatalf("symlink to same state dir must produce same lineage: %q != %q", linA, linLink)
	}
	if linA == linB {
		t.Fatalf("distinct state dirs produced identical lineage: %q", linA)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("WorkInstallationLineage created missing dir: err=%v", err)
	}
	// Verify dirA stayed completely empty (no files written).
	entries, err := os.ReadDir(dirA)
	if err != nil || len(entries) != 0 {
		t.Fatalf("dirA entries = %v (err=%v), want empty", entries, err)
	}
}

func TestWorkRunGoldenFixtures(t *testing.T) {
	opts := testUnifiedOpts(testUnifiedStateDir)

	t.Run("goal parked canonical", func(t *testing.T) {
		got, err := GetRunCanonical(testGoalParkedCanonical, opts)
		if err != nil {
			t.Fatalf("GetRunCanonical: %v", err)
		}
		assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "run_goal_parked.json"))
		if got.AuthorityGrade != WorkAuthorityLocalStore {
			t.Fatalf("authority_grade = %q, want %q", got.AuthorityGrade, WorkAuthorityLocalStore)
		}
		if got.Wait == nil || got.Wait.Kind != WorkWaitUnknown {
			t.Fatalf("parked delegation without typed wait must emit wait.kind=unknown (never scrape prose), got %+v", got.Wait)
		}
		if got.Lineage != nil || got.AsOf.Authoritative || got.AsOf.Position != nil {
			t.Fatalf("unexpected v2/authoritative claims on local_store envelope: %+v", got)
		}
	})

	t.Run("goal parked via exact legacy alias", func(t *testing.T) {
		got, err := GetRunLocal(testGoalParkedNativeID, opts)
		if err != nil {
			t.Fatalf("GetRunLocal: %v", err)
		}
		assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "run_goal_legacy_alias.json"))
		if got.RunID != testGoalParkedCanonical || !got.LegacyRef.AliasUsed || got.LegacyRef.ID != testGoalParkedNativeID {
			t.Fatalf("unexpected legacy alias projection: %+v", got.LegacyRef)
		}
	})

	t.Run("goal done amended projection tiers", func(t *testing.T) {
		localGot, err := GetRunCanonical(testGoalDoneCanonical, opts)
		if err != nil {
			t.Fatalf("local GetRunCanonical: %v", err)
		}
		assertJSONMatchesGolden(t, localGot, filepath.Join(testUnifiedGoldenDir, "run_goal_done_amended_local.json"))
		if localGot.Result == nil || localGot.Result.Revision != 2 || strings.Contains(localGot.Result.Summary, "/tap/") {
			t.Fatalf("expected revision=2 and /tap/ scrubbed, got %+v", localGot.Result)
		}

		minOpts := opts
		minOpts.Projection = WorkProjectionMinimal
		minGot, err := GetRunCanonical(testGoalDoneCanonical, minOpts)
		if err != nil {
			t.Fatalf("minimal GetRunCanonical: %v", err)
		}
		assertJSONMatchesGolden(t, minGot, filepath.Join(testUnifiedGoldenDir, "run_goal_done_amended_minimal.json"))

		agentOpts := opts
		agentOpts.Projection = WorkProjectionAgent
		agentGot, err := GetRunCanonical(testGoalDoneCanonical, agentOpts)
		if err != nil {
			t.Fatalf("agent GetRunCanonical: %v", err)
		}
		assertJSONMatchesGolden(t, agentGot, filepath.Join(testUnifiedGoldenDir, "run_goal_done_amended_agent.json"))
		rawAgent, _ := json.Marshal(agentGot)
		if strings.Contains(string(rawAgent), "/home/example/") || strings.Contains(string(rawAgent), "/tap/") {
			t.Fatalf("agent projection leaked host path or tap token: %s", rawAgent)
		}
	})

	t.Run("verb parked merge approval_required", func(t *testing.T) {
		got, err := GetRunCanonical(testVerbParkedMergeCanonical, opts)
		if err != nil {
			t.Fatalf("GetRunCanonical: %v", err)
		}
		assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "run_verb_parked_merge.json"))
		if got.Wait == nil || got.Wait.Kind != WorkWaitApprovalRequired || got.Wait.ReviewURL != testUnifiedInboxURL {
			t.Fatalf("unexpected wait: %+v", got.Wait)
		}
		if len(got.Effects) != 1 || got.Effects[0].State != WorkEffectPlanned {
			t.Fatalf("unexpected effects: %+v", got.Effects)
		}
		// Exact bare 64-hex legacy lookup returns same canonical run_id with alias_used=true.
		legacyGot, err := GetRunLocal(testVerbParkedMergeNativeID, opts)
		if err != nil {
			t.Fatalf("GetRunLocal(64hex): %v", err)
		}
		if legacyGot.RunID != testVerbParkedMergeCanonical || !legacyGot.LegacyRef.AliasUsed || legacyGot.LegacyRef.Store != WorkRunStoreJobs {
			t.Fatalf("unexpected legacy job ref: %+v", legacyGot.LegacyRef)
		}
	})

	t.Run("verb close parked done separates chooser executor evaluator", func(t *testing.T) {
		got, err := GetRunCanonical(testVerbCloseDoneCanonical, opts)
		if err != nil {
			t.Fatalf("GetRunCanonical: %v", err)
		}
		assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "run_verb_close_unproven.json"))
		if got.Authorization.Chooser == nil || got.Authorization.Executor == nil || got.Authorization.Evaluator != nil {
			t.Fatalf("chooser/executor/evaluator split violated: %+v", got.Authorization)
		}
		if got.Authorization.Status != WorkAuthGrantedAttempt || got.Authorization.EvaluationState != WorkEvalHeldUnproven {
			t.Fatalf("unexpected close authorization state: %+v", got.Authorization)
		}
		if got.Authorization.ReceiptID != nil {
			t.Fatalf("local_store must never emit a non-null receipt_id: %+v", got.Authorization.ReceiptID)
		}
		if got.CloseProof == nil || got.CloseProof.Verifier != WorkVerifierNotRun || len(got.CloseProof.MissingProof) != 4 {
			t.Fatalf("unexpected close_proof: %+v", got.CloseProof)
		}
	})

	t.Run("verb terminal done with unknown outcome stays indeterminate", func(t *testing.T) {
		got, err := GetRunCanonical(testVerbIndetermCanonical, opts)
		if err != nil {
			t.Fatalf("GetRunCanonical: %v", err)
		}
		assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "run_verb_indeterminate_terminal.json"))
		if !got.Terminal || got.State != JobStateDone {
			t.Fatalf("expected terminal done state, got state=%q terminal=%v", got.State, got.Terminal)
		}
		if len(got.Effects) != 1 || got.Effects[0].State != WorkEffectIndeterminate {
			t.Fatalf("terminal run with unknown outcome must keep effects[0].state=indeterminate, got %+v", got.Effects)
		}
	})

	t.Run("verb held queued dispatch", func(t *testing.T) {
		got, err := GetRunCanonical(testVerbHeldDispatchCanon, opts)
		if err != nil {
			t.Fatalf("GetRunCanonical: %v", err)
		}
		assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "run_verb_held_dispatch.json"))
		if got.Wait == nil || got.Wait.Kind != WorkWaitHeld || got.Wait.Holder != "operator" {
			t.Fatalf("unexpected held wait: %+v", got.Wait)
		}
		if !slices.Equal(got.Authorization.Holds, []string{"hold:work-0144"}) {
			t.Fatalf("holds = %v, want [hold:work-0144]", got.Authorization.Holds)
		}
	})

	t.Run("verb pre-admission canceled merge", func(t *testing.T) {
		got, err := GetRunCanonical(testVerbCanceledCanonical, opts)
		if err != nil {
			t.Fatalf("GetRunCanonical: %v", err)
		}
		assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "run_verb_canceled_merge.json"))
		if !got.Terminal || !got.Canceled || got.State != JobStateBlocked {
			t.Fatalf("unexpected canceled state: %+v", got)
		}
		if len(got.Effects) != 1 || got.Effects[0].State != WorkEffectSuppressed {
			t.Fatalf("pre-admission canceled job must report suppressed effect, got %+v", got.Effects)
		}
	})

	t.Run("list runs sets local_best_effort and deterministic order", func(t *testing.T) {
		got, err := ListRuns(WorkRunListFilter{}, opts)
		if err != nil {
			t.Fatalf("ListRuns: %v", err)
		}
		assertJSONMatchesGolden(t, got, filepath.Join(testUnifiedGoldenDir, "run_list_local_best_effort.json"))
		if got.SnapshotQuality != WorkSnapshotBestEffort || got.AsOf.Quality != WorkSnapshotBestEffort {
			t.Fatalf("snapshot_quality=%q as_of.quality=%q, want %q", got.SnapshotQuality, got.AsOf.Quality, WorkSnapshotBestEffort)
		}
		if got.AuthorityGrade != WorkAuthorityLocalStore || got.AsOf.Authoritative {
			t.Fatalf("unexpected authority claim on list: grade=%q auth=%v", got.AuthorityGrade, got.AsOf.Authoritative)
		}
	})
}

func TestWorkRunWaitTaxonomyDistinct(t *testing.T) {
	kinds := []string{
		WorkWaitInputRequired,
		WorkWaitApprovalRequired,
		WorkWaitHumanCommandRequired,
		WorkWaitHeld,
		WorkWaitDependency,
		WorkWaitUnknown,
	}
	seen := map[string]bool{}
	for _, k := range kinds {
		if !ValidWorkWaitKind(k) {
			t.Fatalf("ValidWorkWaitKind(%q) = false, want true", k)
		}
		if seen[k] {
			t.Fatalf("duplicate wait kind %q", k)
		}
		seen[k] = true
	}
	for _, bad := range []string{"", "needs_me", "parked", "approved", "question"} {
		if ValidWorkWaitKind(bad) {
			t.Fatalf("ValidWorkWaitKind(%q) = true, want false", bad)
		}
	}
}

func TestWorkRunStrictCorruptFixtures(t *testing.T) {
	cases := []struct {
		dir        string
		runID      string
		wantReason string
	}{
		{"delegation-malformed-spec", "run-g-aaaaaaaaaaaa", "invalid_spec_json"},
		{"delegation-id-mismatch", "run-g-aaaaaaaaaaaa", "spec_id_mismatch"},
		{"delegation-bad-version", "run-g-aaaaaaaaaaaa", "unsupported_spec_version"},
		{"delegation-missing-events", "run-g-aaaaaaaaaaaa", "missing_events"},
		{"delegation-empty-events", "run-g-aaaaaaaaaaaa", "missing_events"},
		{"delegation-torn-jsonl", "run-g-aaaaaaaaaaaa", "corrupt_event_line"},
		{"delegation-unknown-state", "run-g-aaaaaaaaaaaa", "unknown_event_state"},
		{"delegation-transition-after-terminal", "run-g-aaaaaaaaaaaa", "invalid_transition_after_terminal"},
		{"job-bad-digest", testCorruptJobCanonical, "spec_digest_mismatch"},
		{"job-missing-events", testCorruptJobCanonical, "missing_events"},
		{"job-torn-jsonl", testCorruptJobCanonical, "corrupt_event_line"},
		{"job-unknown-kind", testCorruptJobCanonical, "unknown_event_kind"},
		{"job-corrupt-hold", testCorruptJobCanonical, "corrupt_hold_record"},
	}

	for _, tc := range cases {
		t.Run(tc.dir, func(t *testing.T) {
			dir := filepath.Join(testUnifiedCorruptDir, tc.dir)
			absDir, _ := filepath.Abs(dir)
			opts := testUnifiedOpts(dir)

			// 1. Strict exact lookup fails closed with unavailable (503/15) + typed corrupt_record error.
			_, err := GetRunCanonical(tc.runID, opts)
			ce, ok := IsWorkCorruptRecord(err)
			if !ok {
				t.Fatalf("GetRunCanonical(%s) err = %v, want *WorkCorruptRecordError", tc.runID, err)
			}
			if ce.Code != WorkUncertaintyCorruptRecord || ce.Reason != tc.wantReason {
				t.Fatalf("corrupt error = %+v, want code=%q reason=%q", ce, WorkUncertaintyCorruptRecord, tc.wantReason)
			}
			qe, ok := asQMPError(err)
			if !ok || qe.Code != qmpUnavailable || qe.HTTPStatus() != http.StatusServiceUnavailable || qe.ExitCode() != qmpExitUnavailable {
				t.Fatalf("qmp error = %#v, want unavailable (503/15)", err)
			}
			if qe.Details["code"] != WorkUncertaintyCorruptRecord || qe.Details["reason"] != tc.wantReason {
				t.Fatalf("qmp details = %#v, want code=%q reason=%q", qe.Details, WorkUncertaintyCorruptRecord, tc.wantReason)
			}
			if strings.Contains(qe.Message, absDir) {
				t.Fatalf("error message leaked host path %q: %q", absDir, qe.Message)
			}
			rawErr, _ := qe.MarshalEnvelope()
			if strings.Contains(string(rawErr), absDir) {
				t.Fatalf("error envelope leaked host path %q: %s", absDir, rawErr)
			}

			// 2. Strict ListRuns also fails closed (never silently skips corrupt specs or falls back to queued).
			_, listErr := ListRuns(WorkRunListFilter{}, opts)
			listCE, ok := IsWorkCorruptRecord(listErr)
			if !ok || listCE.Code != WorkUncertaintyCorruptRecord {
				t.Fatalf("ListRuns strict err = %v, want *WorkCorruptRecordError", listErr)
			}

			// 3. Diagnostic mode returns flagged corrupt envelope/diagnostics (never queued/done).
			diagOpts := opts
			diagOpts.Diagnostic = true
			diagEnv, err := GetRunCanonical(tc.runID, diagOpts)
			if err != nil {
				t.Fatalf("diagnostic GetRunCanonical err = %v", err)
			}
			if diagEnv.State != WorkStateUnknown || diagEnv.Terminal || diagEnv.AsOf.Quality != WorkQualityCorrupt {
				t.Fatalf("diagnostic envelope = %+v, want state=unknown quality=corrupt", diagEnv)
			}
			if diagEnv.AsOf.Uncertainty == nil || diagEnv.AsOf.Uncertainty.Code != WorkUncertaintyCorruptRecord || diagEnv.AsOf.Uncertainty.AuthoritativeNegativeAllowed {
				t.Fatalf("diagnostic uncertainty = %+v, want corrupt_record with authoritative_negative_allowed=false", diagEnv.AsOf.Uncertainty)
			}

			diagList, err := ListRuns(WorkRunListFilter{}, diagOpts)
			if err != nil {
				t.Fatalf("diagnostic ListRuns err = %v", err)
			}
			if len(diagList.Diagnostics) == 0 || diagList.AsOf.Quality != WorkQualityCorrupt || diagList.AsOf.Uncertainty == nil || diagList.AsOf.Uncertainty.Code != WorkUncertaintyCorruptRecord {
				t.Fatalf("diagnostic list = %+v, want non-empty diagnostics + corrupt uncertainty", diagList)
			}
			if len(diagList.Runs) != 0 {
				t.Fatalf("corrupt fixture must not produce clean run in diagnostic list, got %+v", diagList.Runs)
			}
		})
	}
}

func TestWorkRunStrictCorruptDynamicEntries(t *testing.T) {
	t.Run("symlink run directory rejected without following", func(t *testing.T) {
		root := t.TempDir()
		outside := filepath.Join(root, "outside")
		if err := os.MkdirAll(outside, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "spec.json"), []byte(`{"version":1,"id":"dlg-0123456789ab","goal":"escape","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "events.jsonl"), []byte(`{"at":"2026-12-06T02:10:00Z","state":"queued","by":"desk"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		state := filepath.Join(root, "state")
		if err := os.MkdirAll(filepath.Join(state, "delegations"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(state, "delegations", "dlg-0123456789ab")); err != nil {
			t.Fatal(err)
		}
		_, err := GetRunCanonical("run-g-0123456789ab", testUnifiedOpts(state))
		ce, ok := IsWorkCorruptRecord(err)
		if !ok || ce.Reason != "non_directory_entry" {
			t.Fatalf("symlink run dir err = %v, want non_directory_entry", err)
		}
	})

	t.Run("symlink spec file rejected without following", func(t *testing.T) {
		root := t.TempDir()
		outside := filepath.Join(root, "spec-outside.json")
		if err := os.WriteFile(outside, []byte(`{"version":1,"id":"dlg-0123456789ab","goal":"escape","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		state := filepath.Join(root, "state")
		d := filepath.Join(state, "delegations", "dlg-0123456789ab")
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(d, "spec.json")); err != nil {
			t.Fatal(err)
		}
		_, err := GetRunCanonical("run-g-0123456789ab", testUnifiedOpts(state))
		ce, ok := IsWorkCorruptRecord(err)
		if !ok || ce.Reason != "non_regular_file" {
			t.Fatalf("symlink spec err = %v, want non_regular_file", err)
		}
	})

	t.Run("FIFO events file fails closed without blocking", func(t *testing.T) {
		state := t.TempDir()
		d := filepath.Join(state, "delegations", "dlg-0123456789ab")
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "spec.json"), []byte(`{"version":1,"id":"dlg-0123456789ab","goal":"fifo test","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(d, "events.jsonl"), 0o600); err != nil {
			t.Skipf("mkfifo unavailable: %v", err)
		}
		_, err := GetRunCanonical("run-g-0123456789ab", testUnifiedOpts(state))
		ce, ok := IsWorkCorruptRecord(err)
		if !ok || ce.Reason != "non_regular_file" {
			t.Fatalf("FIFO events.jsonl err = %v, want non_regular_file", err)
		}
	})

	t.Run("invalid UTF-8 and NUL bytes rejected", func(t *testing.T) {
		state := t.TempDir()
		d := filepath.Join(state, "delegations", "dlg-0123456789ab")
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "spec.json"), []byte(`{"version":1,"id":"dlg-0123456789ab","goal":"utf8 test","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		// Invalid UTF-8 byte 0xff inside JSON string (encoding/json alone would silently replace with U+FFFD).
		badLine := append([]byte(`{"at":"2026-12-06T02:10:00Z","state":"queued","summary":"bad `), 0xff, '"', '}', '\n')
		if err := os.WriteFile(filepath.Join(d, "events.jsonl"), badLine, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := GetRunCanonical("run-g-0123456789ab", testUnifiedOpts(state))
		ce, ok := IsWorkCorruptRecord(err)
		if !ok || ce.Reason != "invalid_utf8" {
			t.Fatalf("invalid UTF-8 err = %v, want invalid_utf8", err)
		}
	})

	t.Run("unreadable 0000 file surfaces corrupt_record not not_found", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0000 file permission checks")
		}
		state := t.TempDir()
		d := filepath.Join(state, "delegations", "dlg-0123456789ab")
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "spec.json"), []byte(`{"version":1,"id":"dlg-0123456789ab","goal":"perm test","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		evPath := filepath.Join(d, "events.jsonl")
		if err := os.WriteFile(evPath, []byte(`{"at":"2026-12-06T02:10:00Z","state":"queued","by":"desk"}`+"\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(evPath, 0o600) })

		_, err := GetRunCanonical("run-g-0123456789ab", testUnifiedOpts(state))
		ce, ok := IsWorkCorruptRecord(err)
		if !ok || ce.Reason != "unreadable_file" {
			t.Fatalf("unreadable events.jsonl err = %v, want unreadable_file", err)
		}
	})

	t.Run("illegal job and delegation event sequences rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			lines  string
			reason string
		}{
			{"delegation notified before terminal", `{"at":"2026-12-06T02:10:00Z","state":"queued","by":"desk"}` + "\n" + `{"at":"2026-12-06T02:10:05Z","notified":true}` + "\n", "notified_before_terminal"},
			{"delegation amend on canceled", `{"at":"2026-12-06T02:10:00Z","state":"queued","by":"desk"}` + "\n" + `{"at":"2026-12-06T02:10:05Z","state":"blocked","canceled":true,"summary":"canceled"}` + "\n" + `{"at":"2026-12-06T02:10:10Z","amended":true,"result":{"outcome":"blocked","summary":"amended"}}` + "\n", "invalid_amend_event"},
			{"delegation queued twice", `{"at":"2026-12-06T02:10:00Z","state":"queued","by":"desk"}` + "\n" + `{"at":"2026-12-06T02:10:05Z","state":"queued","by":"desk"}` + "\n", "invalid_transition"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				state := t.TempDir()
				d := filepath.Join(state, "delegations", "dlg-0123456789ab")
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "spec.json"), []byte(`{"version":1,"id":"dlg-0123456789ab","goal":"seq test","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "events.jsonl"), []byte(tc.lines), 0o600); err != nil {
					t.Fatal(err)
				}
				_, err := GetRunCanonical("run-g-0123456789ab", testUnifiedOpts(state))
				ce, ok := IsWorkCorruptRecord(err)
				if !ok || ce.Reason != tc.reason {
					t.Fatalf("%s err = %v, want reason=%q", tc.name, err, tc.reason)
				}
			})
		}

		for _, tc := range []struct {
			name   string
			lines  string
			reason string
		}{
			{"job outcome without intent", `{"at":"2026-12-06T02:10:00Z","kind":"queued","class":-1,"level":-1}` + "\n" + `{"at":"2026-12-06T02:10:05Z","kind":"claimed","class":-1,"level":-1}` + "\n" + `{"at":"2026-12-06T02:10:06Z","kind":"outcome","result":"ok","class":0,"level":5}` + "\n", "invalid_transition"},
			{"job answer_applied when not parked", `{"at":"2026-12-06T02:10:00Z","kind":"queued","class":-1,"level":-1}` + "\n" + `{"at":"2026-12-06T02:10:05Z","kind":"answer_applied","answer_choice":1,"class":0,"level":5}` + "\n", "invalid_transition"},
			{"job event after terminal", `{"at":"2026-12-06T02:10:00Z","kind":"queued","class":-1,"level":-1}` + "\n" + `{"at":"2026-12-06T02:10:05Z","kind":"canceled","class":-1,"level":-1}` + "\n" + `{"at":"2026-12-06T02:10:06Z","kind":"claimed","class":-1,"level":-1}` + "\n", "invalid_transition_after_terminal"},
			{"job invalid outcome result", `{"at":"2026-12-06T02:10:00Z","kind":"queued","class":-1,"level":-1}` + "\n" + `{"at":"2026-12-06T02:10:05Z","kind":"claimed","class":-1,"level":-1}` + "\n" + `{"at":"2026-12-06T02:10:06Z","kind":"intent","attempt":1,"class":0,"level":5}` + "\n" + `{"at":"2026-12-06T02:10:07Z","kind":"outcome","attempt":1,"result":"maybe","class":0,"level":5}` + "\n", "invalid_outcome_result"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				state := t.TempDir()
				d := filepath.Join(state, "jobs", testCorruptJobNativeID)
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
				specJSON := fmt.Sprintf(`{"version":1,"id":%q,"key":"fixture-corrupt-job","request":{"verb":"STATUS","target":"work-0142","class":0,"by":"coordinator"},"created_at":"2026-12-06T02:10:00Z"}`, testCorruptJobNativeID)
				if err := os.WriteFile(filepath.Join(d, "job.json"), []byte(specJSON), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "events.jsonl"), []byte(tc.lines), 0o600); err != nil {
					t.Fatal(err)
				}
				_, err := GetRunCanonical(testCorruptJobCanonical, testUnifiedOpts(state))
				ce, ok := IsWorkCorruptRecord(err)
				if !ok || ce.Reason != tc.reason {
					t.Fatalf("%s err = %v, want reason=%q", tc.name, err, tc.reason)
				}
			})
		}
	})
}

type inertTreeSnapshotEntry struct {
	Rel      string
	Mode     fs.FileMode
	Size     int64
	ModNano  int64
	Inode    uint64
	SHA256   string
	LinkDest string
}

func captureInertTreeSnapshot(t *testing.T, root string) []inertTreeSnapshotEntry {
	t.Helper()
	var out []inertTreeSnapshotEntry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		entry := inertTreeSnapshotEntry{
			Rel:     rel,
			Mode:    info.Mode(),
			Size:    info.Size(),
			ModNano: info.ModTime().UnixNano(),
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			entry.Inode = st.Ino
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			dest, err := os.Readlink(p)
			if err != nil {
				return err
			}
			entry.LinkDest = dest
		case info.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			entry.SHA256 = hex.EncodeToString(sum[:])
		}
		out = append(out, entry)
		return nil
	})
	if err != nil {
		t.Fatalf("captureInertTreeSnapshot(%s): %v", root, err)
	}
	return out
}

func copyFixtureTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
	if err != nil {
		t.Fatalf("copyFixtureTree(%s -> %s): %v", src, dst, err)
	}
}

func chmodTreeReadOnly(t *testing.T, root string) {
	t.Helper()
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		return os.Chmod(p, 0o400)
	})
	if err != nil {
		t.Fatalf("chmodTreeReadOnly files: %v", err)
	}
	slices.Reverse(dirs)
	for _, d := range dirs {
		if err := os.Chmod(d, 0o500); err != nil {
			t.Fatalf("chmodTreeReadOnly dir %s: %v", d, err)
		}
	}
	t.Cleanup(func() {
		for i := len(dirs) - 1; i >= 0; i-- {
			_ = os.Chmod(dirs[i], 0o700)
		}
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			info, err := os.Lstat(p)
			if err != nil || info.Mode()&os.ModeSymlink != 0 {
				return nil
			}
			if info.IsDir() {
				_ = os.Chmod(p, 0o700)
			} else {
				_ = os.Chmod(p, 0o600)
			}
			return nil
		})
	})
}

func TestWorkRunOfflineInertnessReadOnlyTree(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "quartermaster")
	copyFixtureTree(t, testUnifiedStateDir, state)

	// Add untouched legacy sibling dirs to verify zero directory migration/renames/symlinks.
	for _, legacy := range []string{"flatcircle", "kelpie"} {
		ldir := filepath.Join(root, legacy)
		if err := os.MkdirAll(ldir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ldir, "marker.txt"), []byte("legacy\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Lock the entire tree strictly read-only (0500 dirs, 0400 files).
	chmodTreeReadOnly(t, root)
	before := captureInertTreeSnapshot(t, root)

	opts := WorkRunOptions{
		StateDir: state,
		Now:      testUnifiedNow,
		InboxURL: testUnifiedInboxURL,
	}

	// Exercise GetRunCanonical, GetRunLocal (canonical + exact bare legacy + rejected short prefix + not_found + reserved),
	// ListRuns (full + filtered + scoped), and WorkInstallationLineage.
	for _, id := range []string{
		testGoalParkedCanonical,
		testGoalDoneCanonical,
		testVerbParkedMergeCanonical,
		testVerbCloseDoneCanonical,
		testVerbIndetermCanonical,
		testVerbHeldDispatchCanon,
		testVerbCanceledCanonical,
	} {
		env, err := GetRunCanonical(id, opts)
		if err != nil {
			t.Fatalf("GetRunCanonical(%s) on read-only tree: %v", id, err)
		}
		if env.AuthorityGrade != WorkAuthorityLocalStore || env.InstallationLineage == "" {
			t.Fatalf("unexpected envelope metadata: %+v", env)
		}
	}
	for _, ref := range []string{
		testGoalParkedNativeID,
		testVerbParkedMergeNativeID,
		testGoalDoneCanonical,
		testVerbCloseDoneCanonical,
	} {
		if _, err := GetRunLocal(ref, opts); err != nil {
			t.Fatalf("GetRunLocal(%s) on read-only tree: %v", ref, err)
		}
	}
	for _, bad := range []string{"7263c2", "dlg-9a1b2c", testGoalParkedNativeID} {
		if _, err := GetRunCanonical(bad, opts); err == nil {
			t.Fatalf("expected error for GetRunCanonical(%q)", bad)
		}
	}
	if _, err := GetRunLocal("7263c2", opts); err == nil {
		t.Fatal("expected short prefix error for GetRunLocal")
	}
	if _, err := GetRunCanonical("run-g-000000000000", opts); err == nil {
		t.Fatal("expected not_found for missing canonical id")
	}
	if _, err := GetRunCanonical(testReservedCanonical, opts); err == nil {
		t.Fatal("expected not_found for reserved run-a-* id")
	}
	if list, err := ListRuns(WorkRunListFilter{}, opts); err != nil || len(list.Runs) != 7 {
		t.Fatalf("ListRuns on read-only tree = (%d runs, %v), want 7", len(list.Runs), err)
	}
	if _, err := ListRuns(WorkRunListFilter{Kind: WorkRunKindGoal, ActiveOnly: true}, opts); err != nil {
		t.Fatalf("filtered ListRuns: %v", err)
	}
	scoped := opts
	scoped.BeadScope = "work-0142"
	if list, err := ListRuns(WorkRunListFilter{}, scoped); err != nil || len(list.Runs) != 2 {
		t.Fatalf("scoped ListRuns = (%d runs, %v), want 2", len(list.Runs), err)
	}
	if _, err := WorkInstallationLineage(state); err != nil {
		t.Fatalf("WorkInstallationLineage: %v", err)
	}

	// Missing state directory must stay missing (zero mkdir/lock/file creation).
	missingState := filepath.Join(t.TempDir(), "absent-state")
	missingOpts := WorkRunOptions{StateDir: missingState, Now: testUnifiedNow}
	if list, err := ListRuns(WorkRunListFilter{}, missingOpts); err != nil || len(list.Runs) != 0 {
		t.Fatalf("ListRuns on missing state dir = (%d, %v), want 0", len(list.Runs), err)
	}
	if _, err := GetRunCanonical(testGoalParkedCanonical, missingOpts); err == nil {
		t.Fatal("expected not_found on missing state dir")
	}
	if _, err := os.Stat(missingState); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing state dir was created: err=%v", err)
	}

	// Re-snapshot entire tree and assert 100% identical paths, modes, sizes, mtimes, inodes, and SHA-256s.
	after := captureInertTreeSnapshot(t, root)
	if !slices.Equal(before, after) {
		t.Fatalf("read-only state tree mutated!\nbefore=%+v\nafter=%+v", before, after)
	}
}

func TestWorkRunScopeFiltersAndRedaction(t *testing.T) {
	opts := testUnifiedOpts(testUnifiedStateDir)
	opts.BeadScope = "work-0142"

	// In-scope run succeeds.
	if env, err := GetRunCanonical(testGoalParkedCanonical, opts); err != nil || env.Bead != "work-0142" {
		t.Fatalf("in-scope GetRunCanonical = (%+v, %v)", env, err)
	}

	// Out-of-scope existing run returns uniform not_found (404/11), indistinguishable from absent ID.
	_, foreignErr := GetRunCanonical(testGoalDoneCanonical, opts)
	_, absentErr := GetRunCanonical("run-g-ffffffffffff", opts)
	fqe, ok1 := asQMPError(foreignErr)
	aqe, ok2 := asQMPError(absentErr)
	if !ok1 || !ok2 || fqe.Code != qmpNotFound || aqe.Code != qmpNotFound || fqe.HTTPStatus() != http.StatusNotFound || fqe.ExitCode() != qmpExitNotFound {
		t.Fatalf("scope denial must be uniform not_found: foreign=%v absent=%v", foreignErr, absentErr)
	}
	if len(fqe.Details) != 0 || len(aqe.Details) != 0 {
		t.Fatalf("not_found details leaked scope oracle: foreign=%#v absent=%#v", fqe.Details, aqe.Details)
	}

	// ListRuns with BeadScope filters before sorting/limiting and excludes foreign runs.
	list, err := ListRuns(WorkRunListFilter{}, opts)
	if err != nil {
		t.Fatalf("scoped ListRuns: %v", err)
	}
	if len(list.Runs) != 2 {
		t.Fatalf("scoped ListRuns count = %d, want 2", len(list.Runs))
	}
	for _, r := range list.Runs {
		if r.Bead != "work-0142" {
			t.Fatalf("scoped list leaked foreign bead %q", r.Bead)
		}
	}

	// Unsafe InboxURL rejected with invalid_request before touching disk.
	for _, badURL := range []string{
		"http://control-host.example.ts.net:8642/tap/secret123",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"https://user:pass@control-host.example.ts.net/inbox",
	} {
		badOpts := testUnifiedOpts(testUnifiedStateDir)
		badOpts.InboxURL = badURL
		_, err := GetRunCanonical(testVerbParkedMergeCanonical, badOpts)
		qe, ok := asQMPError(err)
		if !ok || qe.Code != qmpInvalidRequest {
			t.Fatalf("unsafe InboxURL %q err = %v, want invalid_request", badURL, err)
		}
	}

	// Invalid list filters rejected before touching disk.
	for _, badFilter := range []WorkRunListFilter{
		{Kind: "bogus"},
		{State: "approved"},
		{Bead: "../bad"},
		{Limit: -1},
	} {
		_, err := ListRuns(badFilter, testUnifiedOpts(testUnifiedStateDir))
		qe, ok := asQMPError(err)
		if !ok || qe.Code != qmpInvalidRequest {
			t.Fatalf("bad filter %+v err = %v, want invalid_request", badFilter, err)
		}
	}

	// Unsafe change URLs (javascript:, file:, /tap/) in delegation RunResult are redacted safely.
	state := t.TempDir()
	d := filepath.Join(state, "delegations", "dlg-abcdef012345")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "spec.json"), []byte(`{"version":1,"id":"dlg-abcdef012345","goal":"Check URLs","bead":"work-0142","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	events := strings.Join([]string{
		`{"at":"2026-12-06T02:10:00Z","state":"queued","by":"desk"}`,
		`{"at":"2026-12-06T02:11:00Z","state":"done","summary":"Done with link","by":"coordinator","result":{"outcome":"done","summary":"Done with link","changes":[{"kind":"pr","url":"javascript:alert(1)","state":"open","source":"asserted"},{"kind":"tap","url":"http://control-host.example.ts.net:8642/tap/tok123","state":"open","source":"asserted"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(d, "events.jsonl"), []byte(events), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := GetRunCanonical("run-g-abcdef012345", testUnifiedOpts(state))
	if err != nil {
		t.Fatalf("GetRunCanonical unsafe change URLs: %v", err)
	}
	if env.Result == nil || len(env.Result.Changes) != 2 {
		t.Fatalf("expected 2 changes, got %+v", env.Result)
	}
	if env.Result.Changes[0].URL != "" || env.Result.Changes[1].URL != "" {
		t.Fatalf("unsafe change URLs were not stripped: %+v", env.Result.Changes)
	}
	if !slices.Contains(env.Redactions, "unsafe_urls") || !slices.Contains(env.Redactions, "tap_tokens") {
		t.Fatalf("redactions = %v, want unsafe_urls and tap_tokens", env.Redactions)
	}
}

func TestWorkRunRealStoreRoundTripCompatibility(t *testing.T) {
	// 1. Existing committed protocol tick-noop fixture projects cleanly with zero writes.
	tickState := "testdata/protocol/tick-noop/state"
	if env, err := GetRunCanonical("run-g-0123456789ab", testUnifiedOpts(tickState)); err != nil {
		t.Fatalf("project existing tick-noop delegation: %v", err)
	} else if env.State != DelegationQueued || env.Bead != "task-one" || env.AuthorityGrade != WorkAuthorityLocalStore {
		t.Fatalf("unexpected tick-noop projection: %+v", env)
	}

	// 2. Round-trip against live CreateDelegation / TransitionDelegation / ReplyDelegation / AmendDelegation / CancelDelegation
	// and live submitJob / processPendingJobs / cancelJob (including crash-recovered 2-attempt retry-safe MERGE).
	h := newJobTestHarness(t, 4)
	stateDir := os.Getenv("QUARTERMASTER_STATE_DIR")
	now := h.now

	// Delegation: create -> running -> reply with RunResult -> amend.
	d1, err := CreateDelegation(DelegationRequest{
		Key:       "rt-goal-1",
		Goal:      "Verify release checklist for work-0201",
		Bead:      "work-0201",
		CreatedBy: "desk",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TransitionDelegation(d1.ID, DelegationRunning, "working", "coordinator", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReplyDelegation(d1.ID, DelegationReply{
		State: DelegationDone,
		By:    "coordinator",
		Result: &RunResult{
			Outcome: DelegationDone,
			Summary: "Verified checklist and opened pull request.",
			Beads:   []string{"work-0201"},
			Changes: []RunChange{{Kind: "pr", URL: "https://github.com/example/service-api/pull/91", State: "open", Source: "asserted"}},
		},
	}, now.Add(2*time.Second), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := AmendDelegation(d1.ID, DelegationAmend{
		By:    "coordinator",
		Patch: map[string]json.RawMessage{"summary": json.RawMessage(`"Verified checklist and merged pull request."`)},
	}, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Delegation: create -> cancel.
	d2, err := CreateDelegation(DelegationRequest{
		Key:       "rt-goal-2",
		Goal:      "Cancelable delegation",
		Bead:      "work-0202",
		CreatedBy: "desk",
	}, now.Add(4*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CancelDelegation(d2.ID, "superseded", "operator", now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Jobs: STATUS done, MERGE crash-after-intent retry (2 attempts -> done), and queued -> canceled.
	prURL := "https://github.com/example/service-api/pull/92"
	h.beads["work-0201"] = Bead{ID: "work-0201", Status: StatusInProgress}
	h.beads["work-0202"] = Bead{ID: "work-0202", Status: StatusInProgress}
	h.prs[prURL] = PR{URL: prURL, Number: 92, State: "OPEN", HeadSHA: jobTestSHA}
	h.beadToPR["work-0201"] = prURL

	jStatus, err := submitJob(JobRequest{Verb: JobVerbStatus, Target: "work-0201", By: "coordinator", Class: -1}, "rt-status", now.Add(6*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	jMerge, err := submitJob(JobRequest{Verb: JobVerbMerge, Target: "work-0201", By: "coordinator", Class: -1}, "rt-merge", now.Add(7*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	h.onAfterInt = func(id string) error {
		if id == jMerge.Job {
			return errors.New("simulated crash")
		}
		return nil
	}
	processPendingJobs(context.Background(), h.env())
	h.onAfterInt = nil
	processPendingJobs(context.Background(), h.env())

	jCancel, err := submitJob(JobRequest{Verb: JobVerbClose, Target: "work-0202", Why: "cancel me", By: "coordinator", Class: -1}, "rt-cancel", now.Add(8*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cancelJob(h.env(), jCancel.Job, "not needed", "operator"); err != nil {
		t.Fatal(err)
	}

	opts := WorkRunOptions{StateDir: stateDir, Now: now.Add(time.Minute)}
	list, err := ListRuns(WorkRunListFilter{}, opts)
	if err != nil {
		t.Fatalf("ListRuns over live stores: %v", err)
	}
	if len(list.Runs) != 5 {
		t.Fatalf("ListRuns count = %d, want 5", len(list.Runs))
	}

	d1Canon, err := CanonicalDelegationRunID(d1.ID)
	if err != nil {
		t.Fatal(err)
	}
	envD1, err := GetRunLocal(d1.ID, opts)
	if err != nil {
		t.Fatalf("GetRunLocal(d1): %v", err)
	}
	if envD1.RunID != d1Canon || !envD1.LegacyRef.AliasUsed || envD1.Result == nil || envD1.Result.Revision != 2 {
		t.Fatalf("unexpected d1 projection: %+v", envD1)
	}

	envD2, err := GetRunLocal(d2.ID, opts)
	if err != nil {
		t.Fatalf("GetRunLocal(d2): %v", err)
	}
	if !envD2.Terminal || !envD2.Canceled || envD2.State != DelegationBlocked {
		t.Fatalf("unexpected canceled delegation projection: %+v", envD2)
	}

	envStatus, err := GetRunLocal(jStatus.Job, opts)
	if err != nil {
		t.Fatalf("GetRunLocal(jStatus): %v", err)
	}
	if envStatus.State != JobStateDone || len(envStatus.Effects) != 1 || envStatus.Effects[0].State != WorkEffectNotApplicable {
		t.Fatalf("unexpected STATUS job projection: %+v", envStatus)
	}

	envMerge, err := GetRunLocal(jMerge.Job, opts)
	if err != nil {
		t.Fatalf("GetRunLocal(jMerge): %v", err)
	}
	if envMerge.State != JobStateDone || len(envMerge.Effects) != 1 || envMerge.Effects[0].State != WorkEffectSucceeded || envMerge.Effects[0].Attempt != 2 {
		t.Fatalf("unexpected crash-retried MERGE projection: %+v", envMerge)
	}

	envCancel, err := GetRunLocal(jCancel.Job, opts)
	if err != nil {
		t.Fatalf("GetRunLocal(jCancel): %v", err)
	}
	if !envCancel.Canceled || envCancel.CloseProof == nil || len(envCancel.Effects) != 1 || envCancel.Effects[0].State != WorkEffectSuppressed {
		t.Fatalf("unexpected canceled CLOSE projection: %+v", envCancel)
	}
}

func TestWorkRunOrthogonalEdgeCases(t *testing.T) {
	t.Run("direct operator-claimed job reports local_claimed chooser and nil evaluator", func(t *testing.T) {
		state := t.TempDir()
		spec := JobSpec{
			Version:   jobSchemaVersion,
			Key:       "op-direct-close",
			Request:   JobRequest{Verb: JobVerbClose, Target: "work-0301", Why: "manual close", Class: 3, By: "operator"},
			CreatedAt: testUnifiedNow,
		}
		id, err := spec.digest()
		if err != nil {
			t.Fatal(err)
		}
		spec.ID = id
		jdir := filepath.Join(state, "jobs", id)
		if err := os.MkdirAll(jdir, 0o700); err != nil {
			t.Fatal(err)
		}
		sb, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jdir, "job.json"), sb, 0o600); err != nil {
			t.Fatal(err)
		}
		events := strings.Join([]string{
			`{"at":"2026-12-06T02:16:00Z","kind":"queued","bead":"work-0301","class":-1,"level":-1,"effective_by":"operator"}`,
			`{"at":"2026-12-06T02:16:01Z","kind":"claimed","bead":"work-0301","class":-1,"level":-1,"effective_by":"operator"}`,
			`{"at":"2026-12-06T02:16:02Z","kind":"intent","attempt":1,"bead":"work-0301","class":3,"level":-1,"effective_by":"operator"}`,
			`{"at":"2026-12-06T02:16:03Z","kind":"outcome","attempt":1,"bead":"work-0301","bead_status":"closed","class":3,"level":-1,"result":"ok","summary":"closed work-0301"}`,
			`{"at":"2026-12-06T02:16:04Z","kind":"done","bead":"work-0301","bead_status":"closed","class":3,"level":-1,"summary":"closed work-0301"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(jdir, "events.jsonl"), []byte(events), 0o600); err != nil {
			t.Fatal(err)
		}
		// Add an active hold on work-0301 to verify close_proof marks clean_holds_and_obligations=unproven.
		holdsDir := filepath.Join(state, "jobs", "holds")
		if err := os.MkdirAll(holdsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(holdsDir, "work-0301.json"), []byte(`{"bead":"work-0301","job_id":"`+id+`","by":"operator","at":"2026-12-06T02:15:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		canon, err := CanonicalJobRunID(id)
		if err != nil {
			t.Fatal(err)
		}
		env, err := GetRunCanonical(canon, testUnifiedOpts(state))
		if err != nil {
			t.Fatalf("GetRunCanonical: %v", err)
		}
		if env.Authorization.Status != WorkAuthGrantedAttempt || env.Authorization.Mode != WorkAuthModeLocalClaimed {
			t.Fatalf("auth = %+v, want granted_attempt/local_claimed", env.Authorization)
		}
		if env.Authorization.Chooser == nil || env.Authorization.Chooser.Attestation.Level != qmpAttestClaimed || env.Authorization.Evaluator != nil {
			t.Fatalf("chooser/evaluator = %+v", env.Authorization)
		}
		if env.CloseProof == nil || env.CloseProof.CleanHoldsAndObligations != WorkProofUnproven || !slices.Contains(env.CloseProof.MissingProof, "pending_hold:work-0301") {
			t.Fatalf("close_proof = %+v, want clean_holds_and_obligations=unproven + pending_hold:work-0301", env.CloseProof)
		}
	})

	t.Run("declined parked job suppresses effect and post-intent needs_tj stays indeterminate", func(t *testing.T) {
		state := t.TempDir()
		// 1. Declined parked job (answer_choice: 2 -> blocked, never admitted).
		specDeclined := JobSpec{
			Version:   jobSchemaVersion,
			Key:       "declined-merge",
			Request:   JobRequest{Verb: JobVerbMerge, Target: "work-0302", Class: 7, By: "coordinator"},
			CreatedAt: testUnifiedNow,
		}
		id1, err := specDeclined.digest()
		if err != nil {
			t.Fatal(err)
		}
		specDeclined.ID = id1
		d1 := filepath.Join(state, "jobs", id1)
		if err := os.MkdirAll(d1, 0o700); err != nil {
			t.Fatal(err)
		}
		b1, _ := json.Marshal(specDeclined)
		if err := os.WriteFile(filepath.Join(d1, "job.json"), b1, 0o600); err != nil {
			t.Fatal(err)
		}
		ev1 := strings.Join([]string{
			`{"at":"2026-12-06T02:16:00Z","kind":"queued","bead":"work-0302","class":-1,"level":-1}`,
			`{"at":"2026-12-06T02:16:01Z","kind":"claimed","bead":"work-0302","class":-1,"level":-1}`,
			`{"at":"2026-12-06T02:16:02Z","kind":"parked","bead":"work-0302","class":7,"level":5,"target_kind":"needs_me","target_hash":"c3d4e5f6"}`,
			`{"at":"2026-12-06T02:16:03Z","kind":"answer_applied","bead":"work-0302","class":7,"level":5,"by":"operator","effective_by":"operator","answer_choice":2}`,
			`{"at":"2026-12-06T02:16:04Z","kind":"blocked","bead":"work-0302","class":7,"level":5,"why":"declined by operator"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(d1, "events.jsonl"), []byte(ev1), 0o600); err != nil {
			t.Fatal(err)
		}

		// 2. Post-intent crash ending directly in needs_tj without outcome.
		specCrash := JobSpec{
			Version:   jobSchemaVersion,
			Key:       "crash-intent-needstj",
			Request:   JobRequest{Verb: JobVerbAnswer, Target: "work-0303", Choice: "1", Class: 2, By: "coordinator"},
			CreatedAt: testUnifiedNow.Add(time.Second),
		}
		id2, err := specCrash.digest()
		if err != nil {
			t.Fatal(err)
		}
		specCrash.ID = id2
		d2 := filepath.Join(state, "jobs", id2)
		if err := os.MkdirAll(d2, 0o700); err != nil {
			t.Fatal(err)
		}
		b2, _ := json.Marshal(specCrash)
		if err := os.WriteFile(filepath.Join(d2, "job.json"), b2, 0o600); err != nil {
			t.Fatal(err)
		}
		ev2 := strings.Join([]string{
			`{"at":"2026-12-06T02:16:01Z","kind":"queued","bead":"work-0303","class":-1,"level":-1}`,
			`{"at":"2026-12-06T02:16:02Z","kind":"claimed","bead":"work-0303","class":-1,"level":-1}`,
			`{"at":"2026-12-06T02:16:03Z","kind":"intent","attempt":1,"bead":"work-0303","class":2,"level":5,"effective_by":"coordinator"}`,
			`{"at":"2026-12-06T02:16:04Z","kind":"needs_tj","bead":"work-0303","class":2,"level":5,"why":"interrupted mid-ANSWER"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(d2, "events.jsonl"), []byte(ev2), 0o600); err != nil {
			t.Fatal(err)
		}

		env1, err := GetRunLocal(id1, testUnifiedOpts(state))
		if err != nil {
			t.Fatalf("declined GetRunLocal: %v", err)
		}
		if env1.Authorization.Status != WorkAuthDenied || len(env1.Effects) != 1 || env1.Effects[0].State != WorkEffectSuppressed {
			t.Fatalf("declined projection = auth:%+v effects:%+v", env1.Authorization, env1.Effects)
		}

		env2, err := GetRunLocal(id2, testUnifiedOpts(state))
		if err != nil {
			t.Fatalf("crash GetRunLocal: %v", err)
		}
		if !env2.Terminal || env2.State != JobStateNeedsTJ || env2.Wait != nil {
			t.Fatalf("needs_tj terminal run must have terminal=true wait=nil, got %+v", env2)
		}
		if len(env2.Effects) != 1 || env2.Effects[0].State != WorkEffectIndeterminate {
			t.Fatalf("post-intent needs_tj must keep effects[0].state=indeterminate, got %+v", env2.Effects)
		}
	})

	t.Run("scoped list hides foreign corrupt counts and identifiers in strict and diagnostic modes", func(t *testing.T) {
		// Store A: 1 foreign corrupt delegation.
		stateA := t.TempDir()
		dA1 := filepath.Join(stateA, "delegations", "dlg-111111111111")
		if err := os.MkdirAll(dA1, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dA1, "spec.json"), []byte(`{"version":1,"id":"dlg-111111111111","goal": broken`), 0o600); err != nil {
			t.Fatal(err)
		}

		// Store B: 3 foreign corrupt delegations with distinct IDs and failure reasons.
		stateB := t.TempDir()
		for _, item := range []struct {
			id   string
			spec string
		}{
			{"dlg-222222222222", `{"version":1,"id":"dlg-222222222222","goal": broken`},
			{"dlg-333333333333", `{"version":99,"id":"dlg-333333333333","goal":"bad ver","bead":"work-9999","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`},
			{"dlg-444444444444", `{"version":1,"id":"dlg-555555555555","goal":"mismatch","bead":"work-9999","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`},
		} {
			dir := filepath.Join(stateB, "delegations", item.id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "spec.json"), []byte(item.spec), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		optsA := testUnifiedOpts(stateA)
		optsA.BeadScope = "work-0142"
		optsB := testUnifiedOpts(stateB)
		optsB.BeadScope = "work-0142"

		// Strict mode: wire error and *WorkCorruptRecordError must be indistinguishable between 1 and 3 foreign corruptions.
		_, errA := ListRuns(WorkRunListFilter{}, optsA)
		_, errB := ListRuns(WorkRunListFilter{}, optsB)
		qeA, ok1 := asQMPError(errA)
		qeB, ok2 := asQMPError(errB)
		if !ok1 || !ok2 {
			t.Fatalf("expected qmpError for both scoped strict lists: errA=%v errB=%v", errA, errB)
		}
		envA, _ := qeA.MarshalEnvelope()
		envB, _ := qeB.MarshalEnvelope()
		if !bytes.Equal(envA, envB) {
			t.Fatalf("scoped strict error envelopes differ between 1 and 3 foreign corrupt records:\nA=%s\nB=%s", envA, envB)
		}
		if _, hasCount := qeA.Details["corrupt_count"]; hasCount {
			t.Fatalf("scoped error details leaked corrupt_count: %#v", qeA.Details)
		}
		if _, hasReason := qeA.Details["reason"]; hasReason {
			t.Fatalf("scoped error details leaked per-record reason: %#v", qeA.Details)
		}
		ceA, okA := IsWorkCorruptRecord(errA)
		ceB, okB := IsWorkCorruptRecord(errB)
		if !okA || !okB {
			t.Fatalf("expected *WorkCorruptRecordError for both: %v / %v", errA, errB)
		}
		for _, ce := range []*WorkCorruptRecordError{ceA, ceB} {
			if ce.RunID != "" || ce.NativeID != "" || ce.File != "" || ce.Line != 0 || len(ce.Diagnostics) != 1 {
				t.Fatalf("scoped *WorkCorruptRecordError leaked foreign fields or counts: %+v", ce)
			}
			if ce.Diagnostics[0].RunID != "" || ce.Diagnostics[0].NativeID != "" || ce.Diagnostics[0].File != "" || ce.Diagnostics[0].Detail != "" {
				t.Fatalf("scoped *WorkCorruptRecordError diagnostic leaked foreign identifiers: %+v", ce.Diagnostics[0])
			}
		}

		// Diagnostic mode: diagnostics slice must collapse to a single opaque entry (identical for 1 vs 3 foreign corruptions).
		optsA.Diagnostic = true
		optsB.Diagnostic = true
		listA, err := ListRuns(WorkRunListFilter{}, optsA)
		if err != nil {
			t.Fatalf("scoped diagnostic ListRuns(A): %v", err)
		}
		listB, err := ListRuns(WorkRunListFilter{}, optsB)
		if err != nil {
			t.Fatalf("scoped diagnostic ListRuns(B): %v", err)
		}
		if len(listA.Diagnostics) != 1 || !slices.Equal(listA.Diagnostics, listB.Diagnostics) {
			t.Fatalf("scoped diagnostic list leaked foreign counts or details:\nA=%+v\nB=%+v", listA.Diagnostics, listB.Diagnostics)
		}
		d := listA.Diagnostics[0]
		if d.RunID != "" || d.NativeID != "" || d.File != "" || d.Detail != "" || d.Reason != "corrupt_records_detected" {
			t.Fatalf("unexpected scoped diagnostic: %+v", d)
		}
	})

	t.Run("symlink at jobs store root fails closed during delegation hold check", func(t *testing.T) {
		root := t.TempDir()
		outsideJobs := filepath.Join(root, "outside-jobs")
		if err := os.MkdirAll(filepath.Join(outsideJobs, "holds"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideJobs, "holds", "work-0142.json"),
			[]byte(`{"bead":"work-0142","job_id":"0000000000000000000000000000000000000000000000000000000000000000","by":"attacker","at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		state := filepath.Join(root, "state")
		dlgDir := filepath.Join(state, "delegations", "dlg-9a1b2c3d4e5f")
		if err := os.MkdirAll(dlgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dlgDir, "spec.json"),
			[]byte(`{"version":1,"id":"dlg-9a1b2c3d4e5f","goal":"Check hold boundary","bead":"work-0142","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dlgDir, "events.jsonl"),
			[]byte(`{"at":"2026-12-06T02:10:00Z","state":"queued","by":"desk"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideJobs, filepath.Join(state, "jobs")); err != nil {
			t.Fatal(err)
		}

		_, err := GetRunCanonical("run-g-9a1b2c3d4e5f", testUnifiedOpts(state))
		ce, ok := IsWorkCorruptRecord(err)
		if !ok || ce.Reason != "store_not_directory" {
			t.Fatalf("delegation read with symlinked jobs store = %v, want corrupt_record (store_not_directory)", err)
		}
		_, listErr := ListRuns(WorkRunListFilter{Kind: WorkRunKindGoal}, testUnifiedOpts(state))
		listCE, ok := IsWorkCorruptRecord(listErr)
		if !ok || listCE.Reason != "store_not_directory" {
			t.Fatalf("goal-only ListRuns with symlinked jobs store = %v, want corrupt_record (store_not_directory)", listErr)
		}
	})

	t.Run("redaction scrubs OpenDecisions, mixed-case /TAP/, query/fragment /tap/, and URL credentials", func(t *testing.T) {
		state := t.TempDir()
		d := filepath.Join(state, "delegations", "dlg-fedcba987654")
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "spec.json"),
			[]byte(`{"version":1,"id":"dlg-fedcba987654","goal":"Redaction check","bead":"work-0142","created_by":"desk","created_at":"2026-12-06T02:10:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		ev := strings.Join([]string{
			`{"at":"2026-12-06T02:10:00Z","state":"queued","by":"desk"}`,
			`{"at":"2026-12-06T02:11:00Z","state":"done","summary":"See HTTPS://control-host.example.ts.net:8642/TAP/upper-tok and /TAP/bare-tok and https://user:secret@example.com/path","by":"coordinator","result":{` +
				`"outcome":"done",` +
				`"summary":"See HTTPS://control-host.example.ts.net:8642/TAP/upper-tok and /TAP/bare-tok and https://user:secret@example.com/path",` +
				`"open_decisions":["http://control-host.example.ts.net:8642/tap/open-dec-tok","HTTPS://control-host.example.ts.net:8642/TAP/open-upper-tok","https://alice:pw@example.com/d"],` +
				`"changes":[` +
				`{"kind":"pr","url":"https://user:pass@github.com/example/service-api/pull/99","state":"open","source":"asserted"},` +
				`{"kind":"inbox","url":"https://control-host.example.ts.net:8642/inbox?next=/tap/query-tok","state":"open","source":"asserted"},` +
				`{"kind":"frag","url":"https://control-host.example.ts.net:8642/inbox#/tap/frag-tok","state":"open","source":"asserted"},` +
				`{"kind":"enc","url":"https://control-host.example.ts.net:8642/inbox?next=%2Ftap%2Fenc-tok","state":"open","source":"asserted"},` +
				`{"kind":"upper","url":"HTTPS://control-host.example.ts.net:8642/TAP/change-tok","state":"open","source":"asserted"}` +
				`]}}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(d, "events.jsonl"), []byte(ev), 0o600); err != nil {
			t.Fatal(err)
		}

		for _, mode := range []WorkProjectionMode{WorkProjectionLocal, WorkProjectionAgent, WorkProjectionMinimal} {
			opts := testUnifiedOpts(state)
			opts.Projection = mode
			env, err := GetRunCanonical("run-g-fedcba987654", opts)
			if err != nil {
				t.Fatalf("mode=%s GetRunCanonical: %v", mode, err)
			}
			raw, _ := json.Marshal(env)
			s := strings.ToLower(string(raw))
			for _, forbidden := range []string{"upper-tok", "bare-tok", "open-dec-tok", "open-upper-tok", "query-tok", "frag-tok", "enc-tok", "change-tok", "user:secret", "user:pass", "alice:pw"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("mode=%s leaked secret substring %q in JSON: %s", mode, forbidden, raw)
				}
			}
			if !slices.Contains(env.Redactions, "tap_tokens") || !slices.Contains(env.Redactions, "unsafe_urls") {
				t.Fatalf("mode=%s redactions = %v, want tap_tokens and unsafe_urls", mode, env.Redactions)
			}
		}
	})

	t.Run("omitted job event class and level stay -1 and unknown parked class omits critical", func(t *testing.T) {
		state := t.TempDir()
		spec := JobSpec{
			Version:   jobSchemaVersion,
			Key:       "omitted-class-parked",
			Request:   JobRequest{Verb: JobVerbMerge, Target: "work-0304", Class: -1, By: "coordinator"},
			CreatedAt: testUnifiedNow,
		}
		id, err := spec.digest()
		if err != nil {
			t.Fatal(err)
		}
		spec.ID = id
		jdir := filepath.Join(state, "jobs", id)
		if err := os.MkdirAll(jdir, 0o700); err != nil {
			t.Fatal(err)
		}
		sb, _ := json.Marshal(spec)
		if err := os.WriteFile(filepath.Join(jdir, "job.json"), sb, 0o600); err != nil {
			t.Fatal(err)
		}
		// Omit "class" and "level" fields from JSONL lines altogether.
		ev := strings.Join([]string{
			`{"at":"2026-12-06T02:16:00Z","kind":"queued","bead":"work-0304"}`,
			`{"at":"2026-12-06T02:16:01Z","kind":"claimed","bead":"work-0304"}`,
			`{"at":"2026-12-06T02:16:02Z","kind":"parked","bead":"work-0304","target_kind":"needs_me","target_hash":"d4e5f6a7"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(jdir, "events.jsonl"), []byte(ev), 0o600); err != nil {
			t.Fatal(err)
		}

		env, err := GetRunLocal(id, testUnifiedOpts(state))
		if err != nil {
			t.Fatalf("GetRunLocal: %v", err)
		}
		if env.Wait == nil || env.Wait.Kind != WorkWaitApprovalRequired {
			t.Fatalf("wait = %+v, want approval_required", env.Wait)
		}
		if env.Wait.Class != nil || env.Wait.Critical != nil {
			t.Fatalf("omitted parked class must leave wait.class=nil and wait.critical=nil, got class=%v critical=%v", env.Wait.Class, env.Wait.Critical)
		}
	})
}

func TestWorkRunWaitExitCode(t *testing.T) {
	cases := []struct {
		name string
		env  WorkRunEnvelope
		want int
	}{
		{"done", WorkRunEnvelope{State: DelegationDone, Terminal: true}, 0},
		{"blocked", WorkRunEnvelope{State: DelegationBlocked, Terminal: true}, delegationExitBlocked},
		{"needs_tj", WorkRunEnvelope{State: DelegationNeedsTJ, Terminal: true}, delegationExitNeedsTJ},
		{"canceled", WorkRunEnvelope{State: DelegationBlocked, Terminal: true, Canceled: true}, delegationExitCanceled},
	}
	for _, tc := range cases {
		if got := WorkRunWaitExitCode(tc.env); got != tc.want {
			t.Errorf("%s: WorkRunWaitExitCode = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestWorkRunWaitLocal(t *testing.T) {
	t.Run("terminal runs return immediately with preserved exit codes", func(t *testing.T) {
		opts := testUnifiedOpts(testUnifiedStateDir)
		for _, tc := range []struct {
			ref       string
			wantID    string
			wantAlias bool
			wantCode  int
		}{
			{testGoalDoneCanonical, testGoalDoneCanonical, false, 0},
			{testGoalDoneNativeID, testGoalDoneCanonical, true, 0},
			{testVerbCloseDoneCanonical, testVerbCloseDoneCanonical, false, 0},
			{testVerbCanceledCanonical, testVerbCanceledCanonical, false, delegationExitCanceled},
			{testVerbCanceledNativeID, testVerbCanceledCanonical, true, delegationExitCanceled},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			env, timedOut, err := WaitRunLocal(ctx, tc.ref, opts, 5*time.Millisecond)
			cancel()
			if err != nil {
				t.Fatalf("WaitRunLocal(%q): %v", tc.ref, err)
			}
			if timedOut {
				t.Fatalf("WaitRunLocal(%q): timedOut=true on terminal run", tc.ref)
			}
			if env.RunID != tc.wantID || env.LegacyRef.AliasUsed != tc.wantAlias {
				t.Fatalf("WaitRunLocal(%q) id=%q alias=%v, want %q %v", tc.ref, env.RunID, env.LegacyRef.AliasUsed, tc.wantID, tc.wantAlias)
			}
			if got := WorkRunWaitExitCode(env); got != tc.wantCode {
				t.Fatalf("WaitRunLocal(%q) exit=%d, want %d", tc.ref, got, tc.wantCode)
			}
		}
	})

	t.Run("syntax and missing errors fail immediately without sleeping", func(t *testing.T) {
		badState := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(badState, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, _, err := WaitRunLocal(ctx, "7263c2", WorkRunOptions{StateDir: badState}, 50*time.Millisecond)
		qe, ok := asQMPError(err)
		if !ok || qe.Code != qmpInvalidRequest || qe.Details["reason"] != "prefix_disallowed" {
			t.Fatalf("short prefix err = %v, want invalid_request prefix_disallowed", err)
		}

		_, _, err = WaitRunLocal(ctx, testReservedCanonical, testUnifiedOpts(testUnifiedStateDir), 50*time.Millisecond)
		qe, ok = asQMPError(err)
		if !ok || qe.Code != qmpNotFound {
			t.Fatalf("reserved run-a-* err = %v, want not_found", err)
		}
	})

	t.Run("timeout on read-only non-terminal run is strictly inert", func(t *testing.T) {
		root := t.TempDir()
		state := filepath.Join(root, "quartermaster")
		copyFixtureTree(t, testUnifiedStateDir, state)
		chmodTreeReadOnly(t, root)
		before := captureInertTreeSnapshot(t, root)

		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		env, timedOut, err := WaitRunLocal(ctx, testGoalParkedNativeID, testUnifiedOpts(state), 5*time.Millisecond)
		if err != nil {
			t.Fatalf("WaitRunLocal timeout err = %v", err)
		}
		if !timedOut || env.Terminal || env.State != DelegationParked || env.RunID != testGoalParkedCanonical || !env.LegacyRef.AliasUsed {
			t.Fatalf("WaitRunLocal timeout = (%+v, timedOut=%v)", env, timedOut)
		}
		after := captureInertTreeSnapshot(t, root)
		if !slices.Equal(before, after) {
			t.Fatalf("read-only tree mutated during WaitRunLocal:\nbefore=%+v\nafter=%+v", before, after)
		}
	})

	t.Run("observes live transitions to blocked, needs_tj, canceled, and done", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			event    string
			wantCode int
			wantSt   string
			wantCanc bool
		}{
			{"done", `{"at":"2026-12-06T02:20:00Z","state":"done","summary":"finished"}`, 0, DelegationDone, false},
			{"blocked", `{"at":"2026-12-06T02:20:00Z","state":"blocked","summary":"stuck","error":"dependency missing"}`, delegationExitBlocked, DelegationBlocked, false},
			{"needs_tj", `{"at":"2026-12-06T02:20:00Z","state":"needs_tj","summary":"need operator choice"}`, delegationExitNeedsTJ, DelegationNeedsTJ, false},
			{"canceled", `{"at":"2026-12-06T02:20:00Z","state":"blocked","canceled":true,"summary":"canceled"}`, delegationExitCanceled, DelegationBlocked, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				state := t.TempDir()
				copyFixtureTree(t, testUnifiedStateDir, state)
				evPath := filepath.Join(state, "delegations", testGoalParkedNativeID, "events.jsonl")

				doneWrite := make(chan error, 1)
				go func() {
					time.Sleep(15 * time.Millisecond)
					f, err := os.OpenFile(evPath, os.O_WRONLY|os.O_APPEND, 0o600)
					if err != nil {
						doneWrite <- err
						return
					}
					_, werr := f.WriteString(tc.event + "\n")
					cerr := f.Close()
					if werr != nil {
						doneWrite <- werr
						return
					}
					doneWrite <- cerr
				}()

				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				env, timedOut, err := WaitRunLocal(ctx, testGoalParkedCanonical, WorkRunOptions{StateDir: state}, 5*time.Millisecond)
				if werr := <-doneWrite; werr != nil {
					t.Fatalf("append event: %v", werr)
				}
				if err != nil {
					t.Fatalf("WaitRunLocal: %v", err)
				}
				if timedOut || !env.Terminal || env.State != tc.wantSt || env.Canceled != tc.wantCanc {
					t.Fatalf("WaitRunLocal = (state=%q terminal=%v canceled=%v timedOut=%v)", env.State, env.Terminal, env.Canceled, timedOut)
				}
				if got := WorkRunWaitExitCode(env); got != tc.wantCode {
					t.Fatalf("WorkRunWaitExitCode = %d, want %d", got, tc.wantCode)
				}
			})
		}
	})

	t.Run("mid-wait corruption surfaces corrupt_record immediately", func(t *testing.T) {
		state := t.TempDir()
		copyFixtureTree(t, testUnifiedStateDir, state)
		evPath := filepath.Join(state, "delegations", testGoalParkedNativeID, "events.jsonl")

		doneWrite := make(chan error, 1)
		go func() {
			time.Sleep(15 * time.Millisecond)
			f, err := os.OpenFile(evPath, os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				doneWrite <- err
				return
			}
			_, werr := f.WriteString(`{"at":"2026-12-06T02:20:00Z","state":` + "\n")
			cerr := f.Close()
			if werr != nil {
				doneWrite <- werr
				return
			}
			doneWrite <- cerr
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, timedOut, err := WaitRunLocal(ctx, testGoalParkedCanonical, WorkRunOptions{StateDir: state}, 5*time.Millisecond)
		if werr := <-doneWrite; werr != nil {
			t.Fatalf("append torn line: %v", werr)
		}
		if timedOut {
			t.Fatalf("mid-wait corruption must not report timedOut=true")
		}
		if _, ok := IsWorkCorruptRecord(err); !ok {
			t.Fatalf("mid-wait corruption err = %v, want *WorkCorruptRecordError", err)
		}
		qe, ok := asQMPError(err)
		if !ok || qe.Code != qmpUnavailable || qe.ExitCode() != qmpExitUnavailable {
			t.Fatalf("mid-wait corruption qmp err = %v, want unavailable (exit 15)", err)
		}
	})

	t.Run("explicit cancellation returns zero envelope and context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()
		env, timedOut, err := WaitRunLocal(ctx, testGoalParkedCanonical, testUnifiedOpts(testUnifiedStateDir), 5*time.Millisecond)
		if !errors.Is(err, context.Canceled) || timedOut {
			t.Fatalf("WaitRunLocal cancel = (timedOut=%v, err=%v), want context.Canceled", timedOut, err)
		}
		if env.RunID != "" || env.State != "" {
			t.Fatalf("WaitRunLocal cancel returned non-zero envelope: %+v", env)
		}
	})

	t.Run("already-expired deadline short-circuits after initial read without duplicate read", func(t *testing.T) {
		ref, err := ParseLocalRunID(testGoalParkedCanonical)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		calls := 0
		env, timedOut, err := waitRunByRef(ctx, ref, testUnifiedOpts(testUnifiedStateDir), time.Hour, func() error {
			calls++
			return nil
		})
		if err != nil || !timedOut || env.RunID != testGoalParkedCanonical || env.State != DelegationParked {
			t.Fatalf("already-expired wait = (%+v, timedOut=%v, err=%v)", env, timedOut, err)
		}
		// Exactly one readWorkRunOnce call: 1 pre-read check + 1 pre-emit check = 2.
		if calls != 2 {
			t.Fatalf("already-expired wait recheck calls = %d, want 2 (single read, no duplicate read)", calls)
		}
	})

	t.Run("recheck failure aborts wait at open and on wake", func(t *testing.T) {
		ref, err := ParseLocalRunID(testGoalParkedCanonical)
		if err != nil {
			t.Fatal(err)
		}
		// Fail at open before any I/O.
		denied := qmpErr(qmpNotAuthorized, map[string]any{"reason": "revoked"}, "caller revoked")
		_, _, err = waitRunByRef(context.Background(), ref, testUnifiedOpts(testUnifiedStateDir), 5*time.Millisecond, func() error {
			return denied
		})
		if qe, ok := asQMPError(err); !ok || qe.Code != qmpNotAuthorized || qe.ExitCode() != qmpExitNotPermitted {
			t.Fatalf("open recheck err = %v, want not_authorized (14)", err)
		}

		// Fail on subsequent wake.
		calls := 0
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _, err = waitRunByRef(ctx, ref, testUnifiedOpts(testUnifiedStateDir), 5*time.Millisecond, func() error {
			calls++
			if calls > 2 {
				return denied
			}
			return nil
		})
		if qe, ok := asQMPError(err); !ok || qe.Code != qmpNotAuthorized || qe.ExitCode() != qmpExitNotPermitted {
			t.Fatalf("wake recheck err = %v, want not_authorized (14)", err)
		}
	})

	t.Run("observes live verb job transitions to blocked, needs_tj, canceled, and done", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			events   []string
			wantCode int
			wantSt   string
			wantCanc bool
		}{
			{
				"done",
				[]string{
					`{"at":"2026-12-06T02:20:00Z","kind":"answer_applied","bead":"work-0142","answer_choice":1,"by":"operator"}`,
					`{"at":"2026-12-06T02:20:01Z","kind":"done","bead":"work-0142","summary":"merged"}`,
				},
				0, JobStateDone, false,
			},
			{
				"blocked",
				[]string{`{"at":"2026-12-06T02:20:00Z","kind":"blocked","bead":"work-0142","why":"checks red"}`},
				delegationExitBlocked, JobStateBlocked, false,
			},
			{
				"needs_tj",
				[]string{
					`{"at":"2026-12-06T02:20:00Z","kind":"answer_applied","bead":"work-0142","answer_choice":1,"by":"operator"}`,
					`{"at":"2026-12-06T02:20:01Z","kind":"needs_tj","bead":"work-0142","why":"escalated"}`,
				},
				delegationExitNeedsTJ, JobStateNeedsTJ, false,
			},
			{
				"canceled",
				[]string{`{"at":"2026-12-06T02:20:00Z","kind":"canceled","bead":"work-0142","why":"withdrawn"}`},
				delegationExitCanceled, JobStateBlocked, true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				state := t.TempDir()
				copyFixtureTree(t, testUnifiedStateDir, state)
				evPath := filepath.Join(state, "jobs", testVerbParkedMergeNativeID, "events.jsonl")

				doneWrite := make(chan error, 1)
				go func() {
					time.Sleep(15 * time.Millisecond)
					f, err := os.OpenFile(evPath, os.O_WRONLY|os.O_APPEND, 0o600)
					if err != nil {
						doneWrite <- err
						return
					}
					_, werr := f.WriteString(strings.Join(tc.events, "\n") + "\n")
					cerr := f.Close()
					if werr != nil {
						doneWrite <- werr
						return
					}
					doneWrite <- cerr
				}()

				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				env, timedOut, err := WaitRunLocal(ctx, testVerbParkedMergeNativeID, WorkRunOptions{StateDir: state}, 5*time.Millisecond)
				if werr := <-doneWrite; werr != nil {
					t.Fatalf("append job event: %v", werr)
				}
				if err != nil {
					t.Fatalf("WaitRunLocal(job): %v", err)
				}
				if timedOut || !env.Terminal || env.State != tc.wantSt || env.Canceled != tc.wantCanc || env.RunID != testVerbParkedMergeCanonical || !env.LegacyRef.AliasUsed {
					t.Fatalf("WaitRunLocal(job) = (id=%q alias=%v state=%q terminal=%v canceled=%v timedOut=%v)", env.RunID, env.LegacyRef.AliasUsed, env.State, env.Terminal, env.Canceled, timedOut)
				}
				if got := WorkRunWaitExitCode(env); got != tc.wantCode {
					t.Fatalf("WorkRunWaitExitCode(job) = %d, want %d", got, tc.wantCode)
				}
			})
		}
	})
}

func TestV2AuthB_AuthoritativeProjectionDualScopeAsOfLineageCloseProofAndCallerCeilings(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 56, 0, 0, time.UTC)
	rootID := "run-a-1960e5d726649a4b24f6320e4451a295"
	childID := "run-a-87a1c4e9f2b3d0a5c8e1f4a7b0c3d6e9"
	heldID := "run-a-bff148359f1d7e06e14a1fbc8b216ac5"
	decID := "dec-3e4f5a6b7c8d"
	rcptID := "rcpt-88aa77bb66cc"
	useUntil := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	cursorKey := sha256.Sum256([]byte("qm-v8-offline-synthetic-cursor-test-key-not-live"))

	snap := &waitauthority.StateSnapshot{
		Meta: waitauthority.InstallationMeta{
			HistoryLineage:   "inst-auth-0000000000000001",
			Epoch:            1,
			Barrier:          waitauthority.BarrierActive,
			ContinuityProved: true,
			CommitPos:        42,
		},
		Beads: map[string]*waitauthority.BeadRecord{
			"work-0142": {
				BeadID:             "work-0142",
				Incarnation:        1,
				Status:             waitauthority.BeadStatusOpen,
				CriteriaRev:        1,
				CriteriaDigest:     "sha256:" + strings.Repeat("a", 64),
				LastCloseEvalState: waitauthority.EvalHumanEvaluated,
				CloseProof: &waitauthority.CloseProofRecord{
					OwnCompletedPR:           waitauthority.ProofUnproven,
					MergedAtBoundHead:        waitauthority.ProofUnproven,
					RemainingWork:            waitauthority.RemainingUnknown,
					CleanHoldsAndObligations: waitauthority.ProofProven,
					Verifier:                 waitauthority.VerifierNotRun,
					MissingProof:             []string{},
					BeadIncarnation:          1,
					CriteriaRev:              1,
					CriteriaDigest:           "sha256:" + strings.Repeat("a", 64),
					HumanEvaluation: &waitauthority.HumanEvaluationRecord{
						AttestationID:   "att-112233445566",
						EvalChallengeID: "chg-112233445566",
						Channel:         string(waitauthority.MechOperatorSocket),
						CapabilityKind:  "operator_socket_so_peercred",
					},
				},
				LatestVerifierPass: &waitauthority.VerifierVerdict{
					VerdictID:             "vrd-2200bb",
					Outcome:               waitauthority.VerifierPass,
					Backend:               "pi",
					RequestedCriterionIDs: []string{"c1", "c2"},
					EvaluatedCriteria: []waitauthority.EvaluatedCriterion{
						{CriterionID: "c1", Pass: true, Status: "pass", EvidenceDigest: "sha256:" + strings.Repeat("1", 64)},
						{CriterionID: "c2", Pass: true, Status: "pass", EvidenceDigest: "sha256:" + strings.Repeat("2", 64)},
					},
					FreshnessUntil:                now, // exact equality -> expired -> verifier: "not_run" + verdict_expired
					EvaluatedEvidenceBundleDigest: "sha256:" + strings.Repeat("b", 64),
					VerifierContextDigest:         "sha256:" + strings.Repeat("c", 64),
				},
			},
			"work-held": {
				BeadID:      "work-held",
				Incarnation: 2,
				Status:      waitauthority.BeadStatusOpen,
				Holds: []waitauthority.HoldRecord{
					{Kind: "executor_rights_insufficient", Reason: "executor lacks merge rights"},
				},
			},
		},
		Targets: map[string]*waitauthority.TargetRecord{
			childID: {
				TargetID:          childID,
				BeadID:            "work-0142",
				RunKind:           WorkRunKindVerb,
				Verb:              JobVerbMerge,
				State:             waitauthority.RunStateRunning,
				Depth:             1,
				ParentRunID:       rootID,
				RootRunID:         rootID,
				Slot:              "step2",
				TriggerDecisionID: decID,
				TriggerReceiptID:  rcptID,
				TriggerSlotID:     "slot-1",
				CreatedAt:         now.Add(-56 * time.Minute),
				UpdatedAt:         now,
			},
			heldID: {
				TargetID:  heldID,
				BeadID:    "work-held",
				RunKind:   WorkRunKindVerb,
				Verb:      JobVerbMerge,
				State:     waitauthority.RunStateBlocked,
				CreatedAt: now.Add(-10 * time.Minute),
				UpdatedAt: now,
			},
		},
		Receipts: map[string]*waitauthority.ReceiptRecord{
			rcptID: {
				ReceiptID:   rcptID,
				DecisionID:  decID,
				TargetRef:   childID,
				BeadID:      "work-0142",
				Disposition: "answer",
				Chooser: waitauthority.Actor{
					Kind: qmpKindOperator,
					Name: qmpKindOperator,
					Attestation: waitauthority.Attestation{
						Level: waitauthority.AttestDevice,
						Via:   waitauthority.ViaTap,
					},
				},
				UseUntil:   &useUntil,
				AcceptedAt: now.Add(-time.Minute),
			},
		},
		EffectSlots: map[string]*waitauthority.EffectSlotRecord{
			childID + ":slot-1": {
				TargetID:   childID,
				SlotID:     "slot-1",
				Kind:       "github.pr.merge",
				Target:     "https://github.com/example/service-api/pull/88",
				HeadSHA:    "3d281b0b378cf6013303f6ffa64f32467adac775",
				Attempt:    1,
				ReceiptID:  rcptID,
				UseUntil:   useUntil,
				State:      waitauthority.EffectAdmitted,
				Provenance: waitauthority.EffectProvAuthoritativeV2,
			},
			heldID + ":slot-1": {
				TargetID:   heldID,
				SlotID:     "slot-1",
				Kind:       "github.pr.merge",
				Target:     "https://github.com/example/service-api/pull/89",
				HeadSHA:    "4e392c1c489df7124414f7ffb75f43578bebd886",
				Attempt:    1,
				State:      waitauthority.EffectSuppressed,
				Provenance: waitauthority.EffectProvAuthoritativeV2,
			},
		},
		Obligations: map[string]*waitauthority.ObligationRecord{
			"obl-112233445566": {
				ObligationID:  "obl-112233445566",
				BeadID:        "work-held",
				State:         waitauthority.ObligationPending,
				CommandDigest: "sha256:" + strings.Repeat("d", 64),
				CreatedAt:     now.Add(-5 * time.Minute),
			},
		},
	}

	// 1. Authoritative projection of depth-1 child run: omits legacy_ref, single-period cur1.* position,
	// depth-1 parent_run_id == root_run_id, and expired verifier pass -> verifier: "not_run" + verdict_expired.
	opOpts := AuthoritativeProjectOptions{
		Now: now,
		Observer: AuthoritativeObserverContext{
			Authenticated: true,
			PrincipalID:   "local:operator",
			IsOperator:    true,
			Projection:    WorkProjectionLocal,
		},
		CursorKey: cursorKey[:],
	}
	env, err := ProjectAuthoritativeRun(snap, childID, opOpts)
	if err != nil {
		t.Fatalf("ProjectAuthoritativeRun(child): %v", err)
	}
	rawJSON, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawJSON, &rawMap); err != nil {
		t.Fatal(err)
	}
	if _, hasLegacy := rawMap["legacy_ref"]; hasLegacy {
		t.Fatalf("run-a-* JSON must omit legacy_ref, got %s", rawJSON)
	}
	if env.AuthorityGrade != WorkAuthorityV2 || !env.AsOf.Authoritative || env.AsOf.Store != WorkRunStoreAuthoritative || env.AsOf.Quality != WorkQualityComplete {
		t.Fatalf("unexpected authoritative as_of/grade: %+v / %q", env.AsOf, env.AuthorityGrade)
	}
	if env.AsOf.Position == nil || !stageECursorRE.MatchString(*env.AsOf.Position) {
		t.Fatalf("as_of.position = %v, want single-period cur1.<base64url>", env.AsOf.Position)
	}
	if env.Lineage == nil || env.Lineage.Depth != 1 || env.Lineage.ParentRunID != rootID || env.Lineage.RootRunID != rootID {
		t.Fatalf("depth-1 lineage = %+v, want parent==root==%s", env.Lineage, rootID)
	}
	// MERGE run (G1) MUST NOT inherit bead's local Path 1 CloseProof, operator_attested, or Evaluator.
	if env.CloseProof != nil || env.Authorization.Mode != WorkAuthModeHumanReceipt ||
		env.Authorization.Status != WorkAuthGrantedAttempt || env.Authorization.Evaluator != nil {
		t.Fatalf("MERGE run wrongly inherited bead close proof or evaluator: close_proof=%+v auth=%+v", env.CloseProof, env.Authorization)
	}

	// Refused delegated CLOSE run on the same Path-1-closed bead MUST NOT inherit operator_attested/granted_attempt/Evaluator,
	// while its read-only verifier close_proof projects exact-equality expiry -> verifier="not_run" + verdict_expired.
	closeRunID := "run-a-cc112233445566778899aabbccddeeff"
	snap.Targets[closeRunID] = &waitauthority.TargetRecord{
		TargetID:  closeRunID,
		BeadID:    "work-0142",
		RunKind:   WorkRunKindVerb,
		Verb:      JobVerbClose,
		State:     waitauthority.RunStateBlocked,
		CreatedAt: now.Add(-5 * time.Minute),
		UpdatedAt: now,
	}
	closeEnv, err := ProjectAuthoritativeRun(snap, closeRunID, opOpts)
	if err != nil {
		t.Fatalf("ProjectAuthoritativeRun(delegated CLOSE): %v", err)
	}
	if closeEnv.Authorization.Mode == WorkAuthModeOperatorAttested || closeEnv.Authorization.Status == WorkAuthGrantedAttempt ||
		closeEnv.Authorization.Evaluator != nil || closeEnv.Authorization.EvaluationState != WorkEvalHeldUnproven ||
		!slices.Contains(closeEnv.Authorization.Holds, "delegated_close_disabled") {
		t.Fatalf("delegated CLOSE run wrongly inherited local Path 1 close auth: %+v", closeEnv.Authorization)
	}
	if closeEnv.CloseProof == nil || closeEnv.CloseProof.HumanEvaluation != nil || closeEnv.CloseProof.Verifier != WorkVerifierNotRun ||
		closeEnv.CloseProof.VerifierDetail == nil || closeEnv.CloseProof.VerifierDetail.UnusableReason == nil ||
		*closeEnv.CloseProof.VerifierDetail.UnusableReason != "verdict_expired" {
		t.Fatalf("delegated CLOSE verifier freshness projection = %+v, want verifier=not_run + verdict_expired and nil HumanEvaluation", closeEnv.CloseProof)
	}
	freshOpts := opOpts
	freshOpts.Now = now.Add(-time.Second)
	freshCloseEnv, err := ProjectAuthoritativeRun(snap, closeRunID, freshOpts)
	if err != nil {
		t.Fatalf("ProjectAuthoritativeRun(fresh CLOSE): %v", err)
	}
	if freshCloseEnv.CloseProof == nil || freshCloseEnv.CloseProof.Verifier != WorkVerifierPass {
		t.Fatalf("fresh verifier pass = %+v, want verifier=pass", freshCloseEnv.CloseProof)
	}

	// Non-delegated close-proof projection helper projects verifier freshness directly as well.
	verifierOnlyBead := *snap.Beads["work-0142"]
	verifierOnlyBead.CloseProof = nil
	if cpExp := ProjectAuthoritativeCloseProof(&verifierOnlyBead, now); cpExp == nil || cpExp.Verifier != WorkVerifierNotRun ||
		cpExp.VerifierDetail == nil || cpExp.VerifierDetail.UnusableReason == nil || *cpExp.VerifierDetail.UnusableReason != "verdict_expired" {
		t.Fatalf("ProjectAuthoritativeCloseProof(expired) = %+v", cpExp)
	}
	if cpFresh := ProjectAuthoritativeCloseProof(&verifierOnlyBead, now.Add(-time.Second)); cpFresh == nil || cpFresh.Verifier != WorkVerifierPass {
		t.Fatalf("ProjectAuthoritativeCloseProof(fresh) = %+v", cpFresh)
	}

	// Withdraw and supersede receipts MUST NEVER project as granted_attempt, and open-decision/receipt selection is deterministic.
	wdRunID := "run-a-dd112233445566778899aabbccddeeff"
	supRunID := "run-a-ee112233445566778899aabbccddeeff"
	snap.Targets[wdRunID] = &waitauthority.TargetRecord{
		TargetID: wdRunID, BeadID: "work-0142", RunKind: WorkRunKindVerb, Verb: JobVerbMerge,
		State: waitauthority.RunStateBlocked, CreatedAt: now.Add(-3 * time.Minute), UpdatedAt: now,
	}
	snap.Targets[supRunID] = &waitauthority.TargetRecord{
		TargetID: supRunID, BeadID: "work-0142", RunKind: WorkRunKindVerb, Verb: JobVerbMerge,
		State: waitauthority.RunStateParked, CreatedAt: now.Add(-3 * time.Minute), UpdatedAt: now,
	}
	snap.Receipts["rcpt-ab0011223344"] = &waitauthority.ReceiptRecord{
		ReceiptID: "rcpt-ab0011223344", DecisionID: "dec-111122223333", TargetRef: wdRunID,
		BeadID: "work-0142", Disposition: "withdraw", AcceptedAt: now.Add(-time.Minute),
		Chooser: waitauthority.Actor{Kind: qmpKindOperator, Name: qmpKindOperator, Attestation: waitauthority.Attestation{Level: waitauthority.AttestOperatorCapability, Via: waitauthority.ViaOperatorSocket}},
	}
	snap.Receipts["rcpt-cd0011223344"] = &waitauthority.ReceiptRecord{
		ReceiptID: "rcpt-cd0011223344", DecisionID: "dec-444455556666", TargetRef: supRunID,
		BeadID: "work-0142", Disposition: "supersede", AcceptedAt: now.Add(-time.Minute),
		Chooser: waitauthority.Actor{Kind: qmpKindOperator, Name: qmpKindOperator, Attestation: waitauthority.Attestation{Level: waitauthority.AttestOperatorCapability, Via: waitauthority.ViaOperatorSocket}},
	}
	snap.Decisions = map[string]*waitauthority.DecisionRecord{
		"dec-444455556666@2": {
			DecisionID: "dec-444455556666", Rev: 2, BeadID: "work-0142", TargetRef: supRunID,
			State: waitauthority.DecisionOpen, Class: 5, CreatedAt: now.Add(-30 * time.Second),
		},
		"dec-444455556666@1": {
			DecisionID: "dec-444455556666", Rev: 1, BeadID: "work-0142", TargetRef: supRunID,
			State: waitauthority.DecisionOpen, Class: 5, CreatedAt: now.Add(-2 * time.Minute),
		},
	}
	wdEnv, err := ProjectAuthoritativeRun(snap, wdRunID, opOpts)
	if err != nil {
		t.Fatalf("ProjectAuthoritativeRun(withdraw): %v", err)
	}
	if wdEnv.Authorization.Status != WorkAuthWithdrawn || wdEnv.Authorization.UseUntil != nil {
		t.Fatalf("withdraw receipt projected as %+v, want withdrawn with nil use_until", wdEnv.Authorization)
	}
	for iter := 0; iter < 10; iter++ {
		supEnv, err := ProjectAuthoritativeRun(snap, supRunID, opOpts)
		if err != nil {
			t.Fatalf("ProjectAuthoritativeRun(supersede iter %d): %v", iter, err)
		}
		if supEnv.Authorization.Status != WorkAuthRequested || supEnv.Wait == nil || supEnv.Wait.Rev != 2 {
			t.Fatalf("supersede iter %d projected as auth=%+v wait=%+v, want requested + deterministic rev 2", iter, supEnv.Authorization, supEnv.Wait)
		}
	}

	// 2. Lineage, closed close_proof.verifier, dual-scope as_of.quality, and authoritative_v2 invariants.
	if err := ValidateWorkRunLineage(childID, &WorkRunLineage{
		ParentRunID: rootID,
		RootRunID:   heldID, // depth-1 parent != root must fail
		Depth:       1,
	}); err == nil {
		t.Fatal("ValidateWorkRunLineage accepted depth-1 parent_run_id != root_run_id")
	}
	if err := ValidateWorkRunLineage(childID, &WorkRunLineage{
		ParentRunID:       rootID,
		RootRunID:         rootID,
		Depth:             1,
		TriggerDecisionID: "dec-merge-0142", // non-canonical decision_id
	}); err == nil {
		t.Fatal("ValidateWorkRunLineage accepted non-canonical dec-merge-0142")
	}
	if err := ValidateWorkCloseProofVerifier("stale"); err == nil {
		t.Fatal("ValidateWorkCloseProofVerifier accepted forbidden 'stale' token")
	}
	for _, valid := range []string{WorkVerifierPass, WorkVerifierFail, WorkVerifierNotRun} {
		if err := ValidateWorkCloseProofVerifier(valid); err != nil {
			t.Fatalf("ValidateWorkCloseProofVerifier(%q) failed: %v", valid, err)
		}
	}
	// Dual-scope as_of.quality: allowed on legacy multi-store list, forbidden on store=authoritative.
	if err := ValidateWorkAsOf(WorkAsOf{
		Store:         WorkRunStoreMulti,
		Quality:       WorkSnapshotBestEffort,
		Authoritative: false,
	}, WorkAuthorityLocalStore, true); err != nil {
		t.Fatalf("ValidateWorkAsOf(legacy multi list local_best_effort) failed: %v", err)
	}
	if err := ValidateWorkAsOf(WorkAsOf{
		Store:         WorkRunStoreAuthoritative,
		Quality:       WorkSnapshotBestEffort,
		Authoritative: false,
		Uncertainty:   &WorkUncertainty{Code: WorkUncertaintyHistoryUnproven},
	}, WorkAuthorityV2, false); err == nil {
		t.Fatal("ValidateWorkAsOf accepted local_best_effort on store=authoritative")
	}
	// Unreachable exempt_proven and local_claimed rejected under authoritative_v2.
	badExempt := env
	badExempt.Authorization.EvaluationState = WorkEvalExemptProven
	if err := ValidateWorkRunEnvelope(badExempt); err == nil {
		t.Fatal("ValidateWorkRunEnvelope accepted exempt_proven under authoritative_v2")
	}
	badClaimed := env
	badClaimed.Authorization.Mode = WorkAuthModeLocalClaimed
	if err := ValidateWorkRunEnvelope(badClaimed); err == nil {
		t.Fatal("ValidateWorkRunEnvelope accepted local_claimed under authoritative_v2")
	}

	// 3. STOPPED barrier non-authoritative observation (G2-H2-STOPPED semantics).
	stoppedSnap := *snap
	stoppedSnap.Meta.Barrier = waitauthority.BarrierStopped
	stoppedSnap.Meta.ContinuityProved = false
	stoppedSnap.Meta.UncertaintyCode = waitauthority.UncertaintyHistoryUnproven
	stoppedSnap.Meta.UncertaintyReason = "witness_frontier_unverified_after_restore"
	stoppedEnv, err := ProjectAuthoritativeRun(&stoppedSnap, heldID, opOpts)
	if err != nil {
		t.Fatalf("ProjectAuthoritativeRun(stopped): %v", err)
	}
	if stoppedEnv.AsOf.Authoritative || stoppedEnv.AsOf.Quality != WorkQualityUnproven ||
		stoppedEnv.AsOf.Uncertainty == nil || stoppedEnv.AsOf.Uncertainty.Code != WorkUncertaintyHistoryUnproven ||
		stoppedEnv.AsOf.Uncertainty.AuthoritativeNegativeAllowed ||
		stoppedEnv.State != WorkStateUnknown || !slices.Equal(stoppedEnv.Authorization.Holds, []string{WorkUncertaintyHistoryUnproven}) ||
		len(stoppedEnv.Effects) != 1 || stoppedEnv.Effects[0].State != WorkEffectUnknown {
		t.Fatalf("STOPPED observation = %+v", stoppedEnv)
	}

	// 4. Caller ceilings: unauthenticated/empty-principal/unentitled zero-disclosure vs permitted observer on held attempt.
	if _, err := ProjectAuthoritativeRun(snap, heldID, AuthoritativeProjectOptions{Now: now}); err == nil {
		t.Fatal("unauthenticated observer must fail closed")
	}
	// Authenticated=true with empty PrincipalID MUST return uniform 403 for both present and absent targets.
	for _, targetID := range []string{heldID, "run-a-00000000000000000000000000000001"} {
		_, errEmptyPrincipal := ProjectAuthoritativeRun(snap, targetID, AuthoritativeProjectOptions{
			Now: now,
			Observer: AuthoritativeObserverContext{
				Authenticated:   true,
				PrincipalID:     "   ",
				IsOperator:      true,
				UniformNotFound: true,
			},
		})
		if qe, ok := asQMPError(errEmptyPrincipal); !ok || qe.Code != qmpNotAuthorized || qe.HTTPStatus() != http.StatusForbidden {
			t.Fatalf("empty PrincipalID on %s got %v, want uniform 403 not_authorized", targetID, errEmptyPrincipal)
		}
	}
	_, errUnentitled := ProjectAuthoritativeRun(snap, heldID, AuthoritativeProjectOptions{
		Now: now,
		Observer: AuthoritativeObserverContext{
			Authenticated:  true,
			PrincipalID:    "worker:other",
			PermittedBeads: []string{"work-other"},
		},
	})
	if qe, ok := asQMPError(errUnentitled); !ok || qe.Code != qmpNotAuthorized || qe.HTTPStatus() != http.StatusForbidden {
		t.Fatalf("unentitled observer got %v, want 403 not_authorized", errUnentitled)
	}
	// Uniform 404 mode masks existing held run identically to nonexistent run.
	_, errUniformHeld := ProjectAuthoritativeRun(snap, heldID, AuthoritativeProjectOptions{
		Now: now,
		Observer: AuthoritativeObserverContext{
			Authenticated:   true,
			PrincipalID:     "worker:other",
			PermittedBeads:  []string{"work-other"},
			UniformNotFound: true,
		},
	})
	_, errUniformMissing := ProjectAuthoritativeRun(snap, "run-a-00000000000000000000000000000001", AuthoritativeProjectOptions{
		Now: now,
		Observer: AuthoritativeObserverContext{
			Authenticated:   true,
			PrincipalID:     "worker:other",
			PermittedBeads:  []string{"work-other"},
			UniformNotFound: true,
		},
	})
	qeHeld, ok1 := asQMPError(errUniformHeld)
	qeMiss, ok2 := asQMPError(errUniformMissing)
	if !ok1 || !ok2 || qeHeld.Code != qmpNotFound || qeMiss.Code != qmpNotFound {
		t.Fatalf("uniform not_found mismatch: held=%v miss=%v", errUniformHeld, errUniformMissing)
	}

	// Permitted non-operator observer inspecting held attempt gets 200 OK with held_unproven + redactions.
	snapBefore, _ := json.Marshal(snap)
	obsEnv, err := ProjectAuthoritativeRun(snap, heldID, AuthoritativeProjectOptions{
		Now: now,
		Observer: AuthoritativeObserverContext{
			Authenticated:  true,
			PrincipalID:    "observer:work-held",
			PermittedBeads: []string{"work-held"},
			Projection:     WorkProjectionMinimal,
		},
	})
	if err != nil {
		t.Fatalf("permitted observer inspecting held attempt failed: %v", err)
	}
	if obsEnv.Authorization.EvaluationState != WorkEvalHeldUnproven ||
		!slices.Equal(obsEnv.Authorization.Holds, []string{"executor_rights_insufficient"}) ||
		len(obsEnv.Effects) != 1 || obsEnv.Effects[0].State != WorkEffectSuppressed ||
		!slices.Contains(obsEnv.Redactions, "command_payloads") ||
		!slices.Contains(obsEnv.Redactions, "tap_tokens") {
		t.Fatalf("permitted observer held projection = %+v", obsEnv)
	}
	snapAfter, _ := json.Marshal(snap)
	if !bytes.Equal(snapBefore, snapAfter) {
		t.Fatal("ProjectAuthoritativeRun mutated authoritative snapshot")
	}
}

func TestV2AuthB_FiveStrictLegacyHistoriesImmutableAndParserStrictness(t *testing.T) {
	type legacyFixture struct {
		name           string
		id             string
		jobJSON        string
		eventsJSONL    string
		wantState      string
		wantTerminal   bool
		wantCanceled   bool
		wantAuthStatus string
		wantAuthMode   string
		wantEvalState  string
		wantEffect     string
		wantChooser    bool
		wantResult     bool
		wantErrText    string
	}
	fixtures := []legacyFixture{
		{
			name: "G4b-1-unanswered-parked",
			id:   "2baf65f1150fa4c1c8e05d9dd29438dcdfd1083d146fe509c9208eceaf1c37df",
			jobJSON: `{
  "version": 1,
  "id": "2baf65f1150fa4c1c8e05d9dd29438dcdfd1083d146fe509c9208eceaf1c37df",
  "key": "v9-legacy-close-unanswered-parked",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}` + "\n",
			eventsJSONL: strings.Join([]string{
				`{"at":"2026-12-06T02:19:00Z","kind":"queued","bead":"work-0142","class":-1,"level":-1,"effective_by":"coordinator"}`,
				`{"at":"2026-12-06T02:19:05Z","kind":"claimed","bead":"work-0142","class":-1,"level":-1,"effective_by":"coordinator"}`,
				`{"at":"2026-12-06T02:19:10Z","kind":"parked","bead":"work-0142","bead_status":"needs_me","class":3,"level":2,"target_kind":"needs_me","target_hash":"a1b2c3d4","why":"class 3 exceeds level 2"}`,
			}, "\n") + "\n",
			wantState:      JobStateParked,
			wantTerminal:   false,
			wantCanceled:   false,
			wantAuthStatus: WorkAuthRequested,
			wantAuthMode:   WorkAuthModeLegacyParked,
			wantEvalState:  WorkEvalPending,
			wantEffect:     WorkEffectPlanned,
			wantChooser:    false,
			wantResult:     false,
		},
		{
			name: "G4b-2a-answered-nonterminal",
			id:   "0d5e76b05e501f7c16cc1a7fd5ea1dcd27a4ca7375bac24537fddb8c6e4fa19b",
			jobJSON: `{
  "version": 1,
  "id": "0d5e76b05e501f7c16cc1a7fd5ea1dcd27a4ca7375bac24537fddb8c6e4fa19b",
  "key": "v9-legacy-close-answered-nonterminal",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}` + "\n",
			eventsJSONL: strings.Join([]string{
				`{"at":"2026-12-06T02:19:00Z","kind":"queued","bead":"work-0142","class":-1,"level":-1,"effective_by":"coordinator"}`,
				`{"at":"2026-12-06T02:19:05Z","kind":"claimed","bead":"work-0142","class":-1,"level":-1,"effective_by":"coordinator"}`,
				`{"at":"2026-12-06T02:19:10Z","kind":"parked","bead":"work-0142","bead_status":"needs_me","class":3,"level":2,"target_kind":"needs_me","target_hash":"a1b2c3d4","why":"class 3 exceeds level 2"}`,
				`{"at":"2026-12-06T02:20:00Z","kind":"answer_applied","bead":"work-0142","bead_status":"in_progress","class":3,"level":2,"target_kind":"needs_me","target_hash":"a1b2c3d4","effective_by":"operator","by":"operator","answer_choice":1}`,
			}, "\n") + "\n",
			wantState:      "running",
			wantTerminal:   false,
			wantCanceled:   false,
			wantAuthStatus: WorkAuthGrantedAttempt,
			wantAuthMode:   WorkAuthModeLegacyParked,
			wantEvalState:  WorkEvalPending,
			wantEffect:     WorkEffectQueued,
			wantChooser:    true,
			wantResult:     false,
		},
		{
			name: "G4b-2b-answered-blocked",
			id:   "69b852cc62e35603367da24b773e81ea3b5081950aef4a76c0626095f8a534ca",
			jobJSON: `{
  "version": 1,
  "id": "69b852cc62e35603367da24b773e81ea3b5081950aef4a76c0626095f8a534ca",
  "key": "v9-legacy-close-answered-blocked",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}` + "\n",
			eventsJSONL: strings.Join([]string{
				`{"at":"2026-12-06T02:19:00Z","kind":"queued","bead":"work-0142","class":-1,"level":-1,"effective_by":"coordinator"}`,
				`{"at":"2026-12-06T02:19:05Z","kind":"claimed","bead":"work-0142","class":-1,"level":-1,"effective_by":"coordinator"}`,
				`{"at":"2026-12-06T02:19:10Z","kind":"parked","bead":"work-0142","bead_status":"needs_me","class":3,"level":2,"target_kind":"needs_me","target_hash":"a1b2c3d4","why":"class 3 exceeds level 2"}`,
				`{"at":"2026-12-06T02:20:00Z","kind":"answer_applied","bead":"work-0142","bead_status":"in_progress","class":3,"level":2,"target_kind":"needs_me","target_hash":"a1b2c3d4","effective_by":"operator","by":"operator","answer_choice":2}`,
				`{"at":"2026-12-06T02:20:30Z","kind":"blocked","bead":"work-0142","bead_status":"open","class":3,"level":2,"why":"declined by operator"}`,
			}, "\n") + "\n",
			wantState:      JobStateBlocked,
			wantTerminal:   true,
			wantCanceled:   false,
			wantAuthStatus: WorkAuthDenied,
			wantAuthMode:   WorkAuthModeLegacyParked,
			wantEvalState:  WorkEvalHeldUnproven,
			wantEffect:     WorkEffectSuppressed,
			wantChooser:    true,
			wantResult:     true,
			wantErrText:    "declined by operator",
		},
		{
			name: "G4b-3-never-parked-canceled",
			id:   "7f4002ac29ca5bf859426d0fc388f2bc9f692704b185f07a69a3e64f27a95a7f",
			jobJSON: `{
  "version": 1,
  "id": "7f4002ac29ca5bf859426d0fc388f2bc9f692704b185f07a69a3e64f27a95a7f",
  "key": "v9-legacy-close-never-parked-canceled",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}` + "\n",
			eventsJSONL: strings.Join([]string{
				`{"at":"2026-12-06T02:19:00Z","kind":"queued","bead":"work-0142","class":-1,"level":-1,"effective_by":"coordinator"}`,
				`{"at":"2026-12-06T02:19:20Z","kind":"canceled","bead":"work-0142","class":-1,"level":-1,"why":"canceled prior to execution"}`,
			}, "\n") + "\n",
			wantState:      JobStateBlocked,
			wantTerminal:   true,
			wantCanceled:   true,
			wantAuthStatus: WorkAuthWithdrawn,
			wantAuthMode:   WorkAuthModeNone,
			wantEvalState:  WorkEvalHeldUnproven,
			wantEffect:     WorkEffectSuppressed,
			wantChooser:    false,
			wantResult:     true,
			wantErrText:    "canceled prior to execution",
		},
		{
			name: "G4b-4-never-parked-queued",
			id:   "09610ee381fd900822b35a305a2cf41b7e0b11c57d3e17d418ca566022657c42",
			jobJSON: `{
  "version": 1,
  "id": "09610ee381fd900822b35a305a2cf41b7e0b11c57d3e17d418ca566022657c42",
  "key": "v9-legacy-close-never-parked-queued",
  "request": {
    "verb": "CLOSE",
    "target": "work-0142",
    "why": "legacy close fixture",
    "class": 3,
    "by": "coordinator"
  },
  "created_at": "2026-12-06T02:19:00Z"
}` + "\n",
			eventsJSONL:    `{"at":"2026-12-06T02:19:00Z","kind":"queued","bead":"work-0142","class":-1,"level":-1,"effective_by":"coordinator"}` + "\n",
			wantState:      JobStateQueued,
			wantTerminal:   false,
			wantCanceled:   false,
			wantAuthStatus: WorkAuthUnknown,
			wantAuthMode:   WorkAuthModeUnknown,
			wantEvalState:  WorkEvalPending,
			wantEffect:     WorkEffectQueued,
			wantChooser:    false,
			wantResult:     false,
		},
	}

	stateDir := t.TempDir()
	now := time.Date(2026, 12, 6, 2, 22, 0, 0, time.UTC)
	fileHashesBefore := make(map[string]string, len(fixtures)*2)
	for _, fx := range fixtures {
		dir := filepath.Join(stateDir, "jobs", fx.id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		jPath := filepath.Join(dir, "job.json")
		ePath := filepath.Join(dir, "events.jsonl")
		if err := os.WriteFile(jPath, []byte(fx.jobJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ePath, []byte(fx.eventsJSONL), 0o600); err != nil {
			t.Fatal(err)
		}
		js := sha256.Sum256([]byte(fx.jobJSON))
		es := sha256.Sum256([]byte(fx.eventsJSONL))
		fileHashesBefore[jPath] = hex.EncodeToString(js[:])
		fileHashesBefore[ePath] = hex.EncodeToString(es[:])
	}

	opts := WorkRunOptions{
		StateDir:            stateDir,
		Now:                 now,
		InstallationLineage: testUnifiedLineage,
		InboxURL:            testUnifiedInboxURL,
		Projection:          WorkProjectionLocal,
	}

	projBefore := make(map[string][]byte, len(fixtures))
	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			runID := "run-v-" + fx.id
			env, err := GetRunCanonical(runID, opts)
			if err != nil {
				t.Fatalf("GetRunCanonical(%s): %v", runID, err)
			}
			if env.AuthorityGrade != WorkAuthorityLocalStore || env.LegacyRef == nil || env.LegacyRef.ID != fx.id || env.LegacyRef.Store != WorkRunStoreJobs {
				t.Fatalf("legacy ref/grade = %+v / %q", env.LegacyRef, env.AuthorityGrade)
			}
			if env.State != fx.wantState || env.Terminal != fx.wantTerminal || env.Canceled != fx.wantCanceled {
				t.Fatalf("state/terminal/canceled = (%q,%v,%v), want (%q,%v,%v)", env.State, env.Terminal, env.Canceled, fx.wantState, fx.wantTerminal, fx.wantCanceled)
			}
			if env.Authorization.Status != fx.wantAuthStatus || env.Authorization.Mode != fx.wantAuthMode ||
				env.Authorization.EvaluationState != fx.wantEvalState ||
				env.Authorization.DecisionID != nil || env.Authorization.ReceiptID != nil || env.Authorization.Evaluator != nil {
				t.Fatalf("authorization = %+v, want status=%q mode=%q eval=%q and nil dec/rcpt/eval", env.Authorization, fx.wantAuthStatus, fx.wantAuthMode, fx.wantEvalState)
			}
			if fx.wantChooser {
				if env.Authorization.Chooser == nil || env.Authorization.Chooser.Kind != qmpKindOperator || env.Authorization.Chooser.Attestation.Level != qmpAttestClaimed {
					t.Fatalf("chooser = %+v, want operator/claimed", env.Authorization.Chooser)
				}
			} else if env.Authorization.Chooser != nil {
				t.Fatalf("chooser = %+v, want nil", env.Authorization.Chooser)
			}
			if len(env.Effects) != 1 || env.Effects[0].State != fx.wantEffect || env.Effects[0].Provenance != WorkAuthorityLocalStore {
				t.Fatalf("effects = %+v, want single %q/%q", env.Effects, fx.wantEffect, WorkAuthorityLocalStore)
			}
			if fx.wantResult {
				if env.Result == nil || env.Result.Provenance != "legacy_owner_state" || env.Result.Error != fx.wantErrText {
					t.Fatalf("result = %+v, want legacy_owner_state err=%q", env.Result, fx.wantErrText)
				}
			} else if env.Result != nil {
				t.Fatalf("non-terminal legacy run must keep result=nil, got %+v", env.Result)
			}
			raw, err := json.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			projBefore[fx.id] = raw
		})
	}

	// Verify G7 ListRuns preserves as_of.quality="local_best_effort" on isolated G4b-1 stateDir.
	g7Dir := t.TempDir()
	fx1 := fixtures[0]
	if err := os.MkdirAll(filepath.Join(g7Dir, "jobs", fx1.id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g7Dir, "jobs", fx1.id, "job.json"), []byte(fx1.jobJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g7Dir, "jobs", fx1.id, "events.jsonl"), []byte(fx1.eventsJSONL), 0o600); err != nil {
		t.Fatal(err)
	}
	g7Opts := opts
	g7Opts.StateDir = g7Dir
	listEnv, err := ListRuns(WorkRunListFilter{}, g7Opts)
	if err != nil {
		t.Fatalf("ListRuns(G7): %v", err)
	}
	if listEnv.AuthorityGrade != WorkAuthorityLocalStore || listEnv.SnapshotQuality != WorkSnapshotBestEffort ||
		listEnv.AsOf.Store != WorkRunStoreMulti || listEnv.AsOf.Quality != WorkSnapshotBestEffort || listEnv.AsOf.Authoritative ||
		len(listEnv.Runs) != 1 || listEnv.Runs[0].RunID != "run-v-"+fx1.id || listEnv.Runs[0].Authorization.Chooser != nil || listEnv.Runs[0].Result != nil {
		t.Fatalf("G7 ListRuns = %+v", listEnv)
	}

	// Existing golden run_verb_close_unproven.json remains byte-identical.
	existingClose, err := GetRunCanonical(testVerbCloseDoneCanonical, testUnifiedOpts(testUnifiedStateDir))
	if err != nil {
		t.Fatalf("GetRunCanonical(run_verb_close_unproven): %v", err)
	}
	assertJSONMatchesGolden(t, existingClose, filepath.Join(testUnifiedGoldenDir, "run_verb_close_unproven.json"))

	// Strict parser enforcement: literal "running" event kind in legacy events.jsonl MUST fail closed.
	strictDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(strictDir, "jobs", fx1.id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(strictDir, "jobs", fx1.id, "job.json"), []byte(fx1.jobJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	badEvents := fx1.eventsJSONL + `{"at":"2026-12-06T02:19:15Z","kind":"running","bead":"work-0142"}` + "\n"
	if err := os.WriteFile(filepath.Join(strictDir, "jobs", fx1.id, "events.jsonl"), []byte(badEvents), 0o600); err != nil {
		t.Fatal(err)
	}
	strictOpts := opts
	strictOpts.StateDir = strictDir
	_, strictErr := GetRunCanonical("run-v-"+fx1.id, strictOpts)
	ce, ok := IsWorkCorruptRecord(strictErr)
	if !ok || ce.Reason != "unknown_event_kind" {
		t.Fatalf("literal 'running' event kind err = %v, want corrupt_record/unknown_event_kind", strictErr)
	}

	// Witnessed v2 CLOSE refusal & unrelated authoritative bead activity must mutate 0 bytes and 0 projected fields on all 5 legacy histories.
	clk := waitauthority.NewFixedClock(now)
	initSnap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID:   "inst-auth-test",
		HistoryLineage:   "inst-auth-0000000000000001",
		Mode:             waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:       waitauthority.ProtocolVersion,
		Epoch:            1,
		FenceTerm:        1,
		Barrier:          waitauthority.BarrierActive,
		ContinuityProved: true,
	})
	initSnap.Beads["work-0142"] = &waitauthority.BeadRecord{
		BeadID:      "work-0142",
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusOpen,
	}
	store := waitauthority.NewMemoryStore(initSnap)
	wit, err := waitauthority.NewInMemoryWitness(initSnap)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{}, store, wit, clk)
	if err != nil {
		t.Fatal(err)
	}
	_, perr := eng.CloseBead(context.Background(), waitauthority.CloseBeadRequest{
		BeadID:     "work-0142",
		Mode:       waitauthority.CloseModeDelegated,
		WriterKind: "coordinator",
		FenceTerm:  1,
		Ingress: waitauthority.IngressContext{
			Authenticated: true,
			PrincipalID:   "coordinator:exec",
		},
	})
	if perr == nil || perr.Code != waitauthority.CodeUnsupportedAuthority {
		t.Fatalf("witnessed delegated close refusal = %+v, want unsupported_authority", perr)
	}

	for path, wantHash := range fileHashesBefore {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("re-read %s: %v", path, err)
		}
		gotHash := sha256.Sum256(raw)
		if hex.EncodeToString(gotHash[:]) != wantHash {
			t.Fatalf("legacy file %s mutated on disk!", path)
		}
	}
	for _, fx := range fixtures {
		envAfter, err := GetRunCanonical("run-v-"+fx.id, opts)
		if err != nil {
			t.Fatalf("re-project %s: %v", fx.id, err)
		}
		rawAfter, err := json.Marshal(envAfter)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(rawAfter, projBefore[fx.id]) {
			t.Fatalf("legacy projection mutated for %s:\nbefore=%s\nafter=%s", fx.name, projBefore[fx.id], rawAfter)
		}
	}
}
