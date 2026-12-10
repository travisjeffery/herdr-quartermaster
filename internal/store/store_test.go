package store_test

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func TestTaskAndDependencyWireParity(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 30, 0, 0, time.UTC)

	// Verify list-style {depends_on_id, type} and show-style {id, dependency_type}
	// both decode into store.Dependency identically to beads.go.
	raw := `{
		"id": "task-101.2",
		"title": "Wire parity check",
		"notes": "line one\nline two",
		"description": "detailed body",
		"created_at": "2026-05-01T12:30:00Z",
		"status": "in_progress",
		"priority": 1,
		"issue_type": "task",
		"assignee": "worker-a",
		"labels": ["next", "review:required"],
		"parent": "task-101",
		"updated_at": "2026-05-01T12:30:00Z",
		"closed_at": "0001-01-01T00:00:00Z",
		"close_reason": "",
		"dependencies": [
			{"depends_on_id": "task-100", "type": "blocks"},
			{"id": "task-101", "dependency_type": "parent-child"},
			{"id": "task-99", "dependency_type": "parent-child"}
		]
	}`

	var task store.Task
	if err := json.Unmarshal([]byte(raw), &task); err != nil {
		t.Fatalf("unmarshal task: %v", err)
	}
	if task.ID != "task-101.2" || task.Type != "task" || task.Priority != 1 || !task.CreatedAt.Equal(now) {
		t.Fatalf("unexpected decoded task core fields: %+v", task)
	}
	if !task.HasLabel(store.LabelNext) || task.HasLabel("missing") {
		t.Fatalf("unexpected HasLabel results for %v", task.Labels)
	}
	if len(task.Dependencies) != 3 {
		t.Fatalf("got %d dependencies, want 3", len(task.Dependencies))
	}
	if task.Dependencies[0].DependsOn != "task-100" || task.Dependencies[0].Type != store.DepBlocks {
		t.Fatalf("unexpected dep[0]: %+v", task.Dependencies[0])
	}
	if task.Dependencies[1].DependsOn != "task-101" || task.Dependencies[1].Type != store.DepParentChild {
		t.Fatalf("unexpected dep[1]: %+v", task.Dependencies[1])
	}
	parents := task.ParentIDs()
	if len(parents) != 2 || parents[0] != "task-101" || parents[1] != "task-99" {
		t.Fatalf("unexpected ParentIDs: %v", parents)
	}

	// Re-marshal and verify extended zero fields are omitted so wire shape matches legacy Bead.
	encoded, err := json.Marshal(task)
	if err != nil {
		t.Fatalf("marshal task: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(encoded, &doc); err != nil {
		t.Fatalf("unmarshal encoded map: %v", err)
	}
	for _, wantKey := range []string{"id", "title", "notes", "description", "status", "priority", "issue_type", "assignee", "labels", "parent", "dependencies"} {
		if _, ok := doc[wantKey]; !ok {
			t.Errorf("missing expected wire JSON key %q", wantKey)
		}
	}
	for _, omitKey := range []string{"design", "acceptance_criteria", "bead_kind", "incarnation", "wait_gen", "close_admissions", "defer_until"} {
		if _, ok := doc[omitKey]; ok {
			t.Errorf("expected zero extended key %q to be omitted", omitKey)
		}
	}
}

func TestSplitAndFormatTaskNotesRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"single", "PR: https://github.com/owner/repo/pull/12"},
		{"multiline", "first note\nQUESTION: pick one\nOPTIONS:\n1. A\n2. B\nCLASS: 2"},
		{"blank_and_trailing", "alpha\n\nbeta\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notes := store.SplitLegacyNotes("task-7", tc.raw)
			got := store.FormatTaskNotes(notes)
			if got != tc.raw {
				t.Fatalf("round-trip mismatch:\n got: %q\nwant: %q", got, tc.raw)
			}
			for i, n := range notes {
				if n.Seq != i+1 || n.TaskID != "task-7" {
					t.Fatalf("unexpected note metadata at %d: %+v", i, n)
				}
			}
		})
	}
}

func TestEventCursorSecurityOrderAndConfidentiality(t *testing.T) {
	key := make([]byte, store.CursorKeyBytes)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	filter, err := (store.EventFilter{Kinds: []string{"run.*"}, Bead: "task-1"}).Validate()
	if err != nil {
		t.Fatalf("validate filter: %v", err)
	}
	scope := store.CursorScope{
		PrincipalID:   "device:handheld-1",
		RevocationGen: "gen-1",
		Audience:      "device",
		Bead:          "task-1",
		Projection:    "minimal",
		StreamKind:    store.CursorStreamEvents,
		Sort:          "seq_asc",
		FilterHash:    filter.FilterHash(),
	}
	bounds := store.EventBounds{
		Lineage:   "lin-aaaa1111",
		Epoch:     "ep-bbbb2222",
		FloorSeq:  10,
		HighWater: 50,
	}

	tok, exp, err := store.SealEventCursor(key, scope, bounds, 25, "ev-001122334455", now, 5*time.Minute, time.Time{})
	if err != nil {
		t.Fatalf("seal cursor: %v", err)
	}
	if !strings.HasPrefix(tok, store.CursorPrefix) {
		t.Fatalf("expected %q prefix, got %q", store.CursorPrefix, tok)
	}
	if !exp.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("unexpected expiry %v", exp)
	}

	// Happy path open.
	payload, err := store.OpenEventCursor(key, tok, scope, bounds, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("open valid cursor: %v", err)
	}
	if payload.LastPos != 25 || payload.LastKey != "ev-001122334455" {
		t.Fatalf("unexpected payload: %+v", payload)
	}

	// Security Step 2 MUST precede Step 3 & Step 4:
	// Even when the cursor is expired AND has a different filter/epoch, a foreign
	// principal or revoked caller MUST receive ErrUnauthorized (not ErrCursorExpired).
	foreignScope := scope
	foreignScope.PrincipalID = "device:other-device"
	foreignScope.FilterHash = "different-filter"
	movedBounds := bounds
	movedBounds.Epoch = "ep-changed"
	_, err = store.OpenEventCursor(key, tok, foreignScope, movedBounds, now.Add(24*time.Hour))
	if !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("cross-principal expired cursor error = %v, want ErrUnauthorized", err)
	}

	revokedScope := scope
	revokedScope.RevocationGen = "gen-2"
	_, err = store.OpenEventCursor(key, tok, revokedScope, movedBounds, now.Add(24*time.Hour))
	if !errors.Is(err, store.ErrUnauthorized) {
		t.Fatalf("revoked caller error = %v, want ErrUnauthorized", err)
	}

	// Security Step 3: mismatched filter for same authorized principal -> ErrCursorInvalid.
	wrongFilter := scope
	wrongFilter.FilterHash = "other-hash"
	_, err = store.OpenEventCursor(key, tok, wrongFilter, bounds, now.Add(time.Minute))
	if !errors.Is(err, store.ErrCursorInvalid) {
		t.Fatalf("filter mismatch error = %v, want ErrCursorInvalid", err)
	}

	// Security Step 4: exact expiry timestamp, moved epoch, or evicted floor -> ErrCursorExpired.
	_, err = store.OpenEventCursor(key, tok, scope, bounds, exp)
	if !errors.Is(err, store.ErrCursorExpired) {
		t.Fatalf("expired cursor error = %v, want ErrCursorExpired", err)
	}
	evictedBounds := bounds
	evictedBounds.FloorSeq = 30
	_, err = store.OpenEventCursor(key, tok, scope, evictedBounds, now.Add(time.Minute))
	if !errors.Is(err, store.ErrCursorExpired) {
		t.Fatalf("evicted floor cursor error = %v, want ErrCursorExpired", err)
	}

	// Tampered token -> ErrCursorInvalid.
	_, err = store.OpenEventCursor(key, tok+"x", scope, bounds, now.Add(time.Minute))
	if !errors.Is(err, store.ErrCursorInvalid) {
		t.Fatalf("tampered cursor error = %v, want ErrCursorInvalid", err)
	}

	// Verify ScopedEvent never serializes global seq into JSON.
	se := store.ToScopedEvent(store.ProtocolEvent{
		V:       1,
		Seq:     42,
		ID:      "ev-1",
		Kind:    store.EventKindRunCreated,
		At:      now,
		Subject: store.EventSubject{Bead: "task-1"},
	})
	if se.Seq() != 42 {
		t.Fatalf("ScopedEvent.Seq() = %d, want 42", se.Seq())
	}
	sb, err := json.Marshal(se)
	if err != nil {
		t.Fatalf("marshal scoped event: %v", err)
	}
	var sdoc map[string]any
	if err := json.Unmarshal(sb, &sdoc); err != nil {
		t.Fatalf("unmarshal scoped event map: %v", err)
	}
	if _, leaked := sdoc["seq"]; leaked {
		t.Fatalf("ScopedEvent leaked global seq into JSON: %s", sb)
	}
}

func TestFrictionSanitizationAndFingerprint(t *testing.T) {
	raw := "curl -H 'Authorization: Bearer secret-abc123456789' https://user:pass@example.com/api?token=xyz failed with ghp_1234567890abcdef and \x1b[31mred\x1b[0m"
	clean, redacted := store.SanitizeFrictionText(raw)
	if !redacted {
		t.Fatalf("expected redaction to be reported")
	}
	for _, forbidden := range []string{"secret-abc123456789", "user:pass", "token=xyz", "ghp_1234567890abcdef", "\x1b["} {
		if strings.Contains(clean, forbidden) {
			t.Fatalf("sanitized text leaked %q: %q", forbidden, clean)
		}
	}

	// Pure-secret summary must fail closed.
	_, _, err := store.PrepareFrictionRecord(store.FrictionInput{
		Category: store.FrictionCategoryTooling,
		Summary:  "ghp_1234567890abcdef1234",
	})
	if !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for pure-secret summary, got %v", err)
	}

	rec1, _, err := store.PrepareFrictionRecord(store.FrictionInput{
		Category: store.FrictionCategoryTooling,
		Summary:  "go test timed out on PR #42 at 2026-06-01T10:00:00Z",
		Bead:     "task-12",
		Source:   "cli",
	})
	if err != nil {
		t.Fatalf("prepare rec1: %v", err)
	}
	rec2, _, err := store.PrepareFrictionRecord(store.FrictionInput{
		Category: store.FrictionCategoryTooling,
		Summary:  "go test timed out on PR #99 at 2026-06-02T11:00:00Z",
		Bead:     "task-88",
		Source:   "cli",
	})
	if err != nil {
		t.Fatalf("prepare rec2: %v", err)
	}
	if !strings.HasPrefix(rec1.Fingerprint, "fr-") || len(rec1.Fingerprint) != 15 {
		t.Fatalf("unexpected fingerprint format: %q", rec1.Fingerprint)
	}
	if rec1.Fingerprint != rec2.Fingerprint {
		t.Fatalf("expected equivalent patterns to share fingerprint: %q vs %q", rec1.Fingerprint, rec2.Fingerprint)
	}
}

func TestFoldDelegationAndReconstructJob(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	spec := store.DelegationSpec{
		Version:   store.DelegationSchemaVersion,
		ID:        "dlg-0123456789ab",
		Goal:      "Ship interfaces",
		Bead:      "task-5",
		CreatedBy: "desk",
		CreatedAt: t0,
	}
	res := &store.RunResult{
		Outcome: store.RunStateDone,
		Summary: "All checks green",
		Beads:   []string{"task-5"},
	}
	amended := &store.RunResult{
		Outcome: store.RunStateDone,
		Summary: "All checks green (amended)",
		Beads:   []string{"task-5", "task-6"},
	}
	events := []store.DelegationEvent{
		{At: t0, State: store.RunStateQueued, By: "desk"},
		{At: t0.Add(time.Minute), State: store.RunStateRunning, By: "coord"},
		{At: t0.Add(2 * time.Minute), State: store.RunStateDone, Summary: res.Summary, Beads: res.Beads, By: "coord", Result: res},
		// Stray post-terminal state transition must be ignored.
		{At: t0.Add(3 * time.Minute), State: store.RunStateRunning, By: "broken"},
		// Valid post-terminal amend and notified markers must apply.
		{At: t0.Add(4 * time.Minute), Amended: true, Result: amended, By: "coord"},
		{At: t0.Add(5 * time.Minute), Notified: true},
	}
	d := store.FoldDelegation(spec, events)
	if !d.Terminal || d.State != store.RunStateDone || !d.Notified {
		t.Fatalf("unexpected folded delegation: %+v", d)
	}
	if d.Summary != "All checks green (amended)" || len(d.Beads) != 2 {
		t.Fatalf("expected amended result, got summary=%q beads=%v", d.Summary, d.Beads)
	}
	if d.FinishedAt == nil || !d.FinishedAt.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("FinishedAt should remain original finish time, got %v", d.FinishedAt)
	}

	// Verify JobSpecDigest determinism and ReconstructJob folding.
	js := store.JobSpec{
		Version: store.JobSchemaVersion,
		Key:     "merge-task-5",
		Request: store.JobRequest{
			Verb:   store.JobVerbMerge,
			Target: "task-5",
			Class:  4,
			By:     "coord",
		},
		CreatedAt: t0,
	}
	id1, err := store.JobSpecDigest(js)
	if err != nil {
		t.Fatalf("JobSpecDigest: %v", err)
	}
	js.CreatedAt = t0.Add(time.Hour)
	id2, err := store.JobSpecDigest(js)
	if err != nil {
		t.Fatalf("JobSpecDigest 2: %v", err)
	}
	if id1 != id2 || !store.JobIDRE.MatchString(id1) {
		t.Fatalf("JobSpecDigest must exclude CreatedAt and yield 64-hex: %q vs %q", id1, id2)
	}
	js.ID = id1
	view := store.ReconstructJob(js, []store.JobEvent{
		{At: t0, Kind: store.JobEventQueued, Bead: "task-5", Class: -1, Level: -1},
		{At: t0.Add(time.Second), Kind: store.JobEventClaimed, Class: 4, Level: 5},
		{At: t0.Add(2 * time.Second), Kind: store.JobEventDone, Summary: "merged", Class: 4, Level: 5},
	})
	if !view.Terminal || view.State != store.RunStateDone || view.QMStatus == nil || view.QMStatus.State != store.RunStateDone {
		t.Fatalf("unexpected reconstructed JobView: %+v", view)
	}
}

func TestCanonicalJSONDeterminism(t *testing.T) {
	a := map[string]any{"b": 2, "a": "<tag>&ok", "nested": map[string]any{"z": true, "y": nil}}
	b := map[string]any{"nested": map[string]any{"y": nil, "z": true}, "a": "<tag>&ok", "b": 2}
	ha, err := store.CanonicalSHA256(a)
	if err != nil {
		t.Fatalf("CanonicalSHA256(a): %v", err)
	}
	hb, err := store.CanonicalSHA256(b)
	if err != nil {
		t.Fatalf("CanonicalSHA256(b): %v", err)
	}
	if ha != hb {
		t.Fatalf("canonical digests differ: %s vs %s", ha, hb)
	}
	raw, err := store.CanonicalJSON(a)
	if err != nil {
		t.Fatalf("CanonicalJSON(a): %v", err)
	}
	if !strings.Contains(string(raw), `"<tag>&ok"`) {
		t.Fatalf("CanonicalJSON unexpectedly HTML-escaped output: %s", raw)
	}
}
