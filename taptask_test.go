package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func newTestDeskTasksServer(t *testing.T, records map[string]tapTaskRecord, inbox *tapInboxEnv) (*tapServer, *sync.Mutex, map[string][]string) {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	t.Setenv("QUARTERMASTER_STORE", "")
	t.Setenv("QUARTERMASTER_PG_URL", "")
	t.Setenv("QUARTERMASTER_STORE_PG_URL", "")

	cfg := Config{
		Operator: "operator",
		Tap:      TapConfig{Enabled: true, Devices: []string{"phone"}},
	}
	if inbox == nil {
		inbox = &tapInboxEnv{}
	}
	s, err := newTapServerWithConfig(cfg, promptEnv{cfg: cfg}, inbox)
	if err != nil {
		t.Fatalf("newTapServerWithConfig: %v", err)
	}
	s.base = tapGuardName
	s.whois = func(ip string) (tapIdentity, error) {
		return tapIdentity{Device: "phone", User: "operator@example.test"}, nil
	}
	s.selfIdentity = func() (tapSelfIdentity, error) {
		return tapSelfIdentity{IPs: []net.IP{net.ParseIP("100.64.0.1")}, Device: "workstation"}, nil
	}
	s.tapPolicy = func() (TapConfig, error) { return cfg.Tap, nil }
	s.now = func() time.Time { return time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC) }

	var mu sync.Mutex
	notesAdded := map[string][]string{}
	s.deskTasks = &tapTaskEnv{
		show: func(_ context.Context, id string) (tapTaskRecord, error) {
			mu.Lock()
			defer mu.Unlock()
			rec, ok := records[id]
			if !ok {
				return tapTaskRecord{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
			}
			return rec, nil
		},
		listAll: func(_ context.Context) ([]Bead, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]Bead, 0, len(records))
			for _, rec := range records {
				out = append(out, rec.Bead)
			}
			return out, nil
		},
		addNote: func(_ context.Context, id, actor, body string) error {
			mu.Lock()
			defer mu.Unlock()
			rec, ok := records[id]
			if !ok {
				return fmt.Errorf("%w: %s", errBeadNotFound, id)
			}
			notesAdded[id] = append(notesAdded[id], body)
			if rec.Bead.Notes == "" {
				rec.Bead.Notes = body
			} else {
				rec.Bead.Notes += "\n" + body
			}
			rec.StructuredNotes = append(rec.StructuredNotes, store.TaskNote{
				TaskID:    id,
				Seq:       len(rec.StructuredNotes) + 1,
				Actor:     actor,
				Body:      body,
				CreatedAt: s.now(),
			})
			records[id] = rec
			return nil
		},
	}
	return s, &mu, notesAdded
}

func deskMutationHeaders() http.Header {
	h := http.Header{}
	h.Set("Origin", tapGuardName)
	h.Set("Sec-Fetch-Site", "same-origin")
	h.Set("Sec-Fetch-Dest", "empty")
	h.Set("Content-Type", "application/json")
	h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
	return h
}

func TestTapDeskTaskDetailPageAndJSONFullParity(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(15 * time.Minute)
	secretBearer := "Bearer sk_live_secret_token_value_123456"
	secretTap := "/tap/abcdef123456.987654fedcba"

	parentBead := Bead{
		ID:        "demo-k9m2",
		Title:     "Parent epic for task detail page",
		Status:    StatusInProgress,
		Priority:  1,
		Type:      "epic",
		CreatedAt: now.Add(-48 * time.Hour),
		UpdatedAt: now.Add(-2 * time.Hour),
	}
	blockerBead := Bead{
		ID:        "dep-blk1",
		Title:     "Upstream schema migration",
		Status:    StatusOpen,
		Priority:  1,
		CreatedAt: now.Add(-24 * time.Hour),
		UpdatedAt: now.Add(-3 * time.Hour),
	}
	childOpen := Bead{
		ID:        "demo-k9m2.1.1",
		Title:     "Subtask still open",
		Status:    StatusInProgress,
		Priority:  2,
		Parent:    "demo-k9m2.1",
		CreatedAt: now.Add(-5 * time.Hour),
		UpdatedAt: now.Add(-1 * time.Hour),
	}
	childClosed := Bead{
		ID:          "demo-k9m2.1.2",
		Title:       "Subtask completed",
		Status:      StatusClosed,
		Priority:    2,
		Parent:      "demo-k9m2.1",
		CreatedAt:   now.Add(-6 * time.Hour),
		UpdatedAt:   now.Add(-2 * time.Hour),
		ClosedAt:    now.Add(-2 * time.Hour),
		CloseReason: "Done and verified",
	}
	downstreamBead := Bead{
		ID:        "dep-down1",
		Title:     "Downstream rollout",
		Status:    StatusBlocked,
		Priority:  2,
		CreatedAt: now.Add(-4 * time.Hour),
		UpdatedAt: now.Add(-1 * time.Hour),
		Dependencies: []Dependency{
			{DependsOn: "demo-k9m2.1", Type: store.DepBlocks},
		},
	}
	relatedBead := Bead{
		ID:        "t-vwxyz",
		Title:     "All-letter task reference",
		Status:    StatusOpen,
		Priority:  3,
		CreatedAt: now.Add(-3 * time.Hour),
		UpdatedAt: now.Add(-30 * time.Minute),
	}
	closedBead := Bead{
		ID:          "old-closed1",
		Title:       "Historical closed task",
		Status:      StatusClosed,
		Priority:    3,
		CreatedAt:   now.Add(-96 * time.Hour),
		UpdatedAt:   now.Add(-72 * time.Hour),
		ClosedAt:    now.Add(-72 * time.Hour),
		CloseReason: "Shipped in PR #40 (" + secretBearer + ")",
	}
	targetBead := Bead{
		ID:          "demo-k9m2.1",
		Title:       "Implement task detail page and safe ID links",
		Status:      StatusNeedsMe,
		Priority:    1,
		Type:        "feature",
		Assignee:    "worker-1",
		Parent:      "demo-k9m2",
		Labels:      []string{"repo:example-repo", "review:required"},
		CreatedAt:   now.Add(-12 * time.Hour),
		UpdatedAt:   now.Add(-10 * time.Minute),
		Description: "## Overview\n\nBuilds detail view referencing `t-vwxyz` and avoids " + secretBearer + " and " + secretTap + ".",
		Notes: strings.Join([]string{
			"PR: https://github.com/example/repo/pull/42",
			"Investigated `dep-blk1` and secret " + secretBearer,
			"QUESTION: Proceed with staged rollout? Recommendation: 1 — verified cleanly",
			"OPTIONS:",
			"1. Proceed with staged rollout",
			"2. Hold until tomorrow",
			"CLASS: 6 — non-prod rollout",
		}, "\n"),
		Dependencies: []Dependency{
			{DependsOn: "dep-blk1", Type: store.DepBlocks},
			{DependsOn: "t-vwxyz", Type: store.DepRelated},
		},
	}

	records := map[string]tapTaskRecord{
		parentBead.ID:     {Bead: parentBead},
		blockerBead.ID:    {Bead: blockerBead},
		childOpen.ID:      {Bead: childOpen},
		childClosed.ID:    {Bead: childClosed},
		downstreamBead.ID: {Bead: downstreamBead},
		relatedBead.ID:    {Bead: relatedBead},
		closedBead.ID:     {Bead: closedBead},
		targetBead.ID: {
			Bead:               targetBead,
			Design:             "### Design\n\nKeep routes modular alongside `demo-k9m2`.",
			AcceptanceCriteria: "- Renders full show parity\n- Links `t-vwxyz` safely",
			StructuredNotes: []store.TaskNote{
				{TaskID: targetBead.ID, Seq: 1, Actor: "worker-1", Body: "PR: https://github.com/example/repo/pull/42", CreatedAt: now.Add(-3 * time.Hour)},
				{TaskID: targetBead.ID, Seq: 2, Actor: "worker-1", Body: "Checked `dep-blk1` without leaking " + secretBearer, CreatedAt: now.Add(-1 * time.Hour)},
			},
		},
	}

	pr := PR{
		Number:         42,
		Title:          "Add task detail page",
		URL:            "https://github.com/example/repo/pull/42",
		State:          "OPEN",
		HeadSHA:        "1234567890abcdef1234567890abcdef12345678",
		MergeState:     "CLEAN",
		ReviewDecision: "APPROVED",
		Checks: []Check{
			{Name: "unit-tests", State: "COMPLETED", Conclusion: "SUCCESS"},
			{Name: "lint", State: "COMPLETED", Conclusion: "SUCCESS"},
		},
	}
	dlg := Delegation{
		ID:        "dlg-aabbccddeeff",
		Goal:      "Build /desk/tasks/<id> UI",
		Bead:      "demo-k9m2.1",
		State:     DelegationRunning,
		Summary:   "Implementing tests",
		CreatedAt: now.Add(-2 * time.Hour),
		UpdatedAt: now.Add(-5 * time.Minute),
	}

	inbox := &tapInboxEnv{
		nonClosed: func() ([]Bead, error) {
			return []Bead{parentBead, blockerBead, childOpen, downstreamBead, relatedBead, targetBead}, nil
		},
		closed: func() ([]Bead, error) {
			return []Bead{childClosed, closedBead}, nil
		},
		agents: func() ([]Agent, error) {
			return []Agent{{
				Name:    agentName(targetBead.ID),
				Kind:    "pi",
				Status:  "running",
				Backend: "rpc",
			}}, nil
		},
		loadState: func() TickerState {
			return TickerState{
				PRs: map[string]PR{targetBead.ID: pr},
			}
		},
		listDelegations: func() ([]Delegation, error) {
			return []Delegation{dlg}, nil
		},
		workerRuntime: func(th Thread, _ Snapshot, _ time.Time) inboxWorkerRuntime {
			if th.Bead.ID == targetBead.ID {
				return inboxWorkerRuntime{
					Provider: "openai",
					Model:    "gpt-5.4",
					QuotaWait: &inboxWorkerQuotaWait{
						Kind:   "rate_limit",
						Label:  "rate limit · 15m",
						Reason: "provider cooldown",
						Until:  &resetAt,
					},
				}
			}
			return inboxWorkerRuntime{}
		},
	}

	s, _, _ := newTestDeskTasksServer(t, records, inbox)

	// 1. GET /desk/tasks/demo-k9m2.1.json returns full show parity with redacted secrets and API CSP.
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/tasks/demo-k9m2.1.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk/tasks/demo-k9m2.1.json = %d %s", jsonRec.Code, jsonRec.Body.String())
	}
	assertDeskSecurityHeaders(t, "GET /desk/tasks/demo-k9m2.1.json", jsonRec.Header())
	if ct := jsonRec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("JSON Content-Type = %q", ct)
	}
	if strings.Contains(jsonRec.Body.String(), secretBearer) || strings.Contains(jsonRec.Body.String(), secretTap) {
		t.Fatal("task detail JSON leaked raw secret or tap token")
	}

	var snap deskTaskDetailSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal task detail JSON: %v", err)
	}
	if snap.Task.ID != "demo-k9m2.1" || snap.Task.Title != targetBead.Title || snap.Task.Status != StatusNeedsMe {
		t.Fatalf("unexpected task header: %+v", snap.Task)
	}
	if snap.Task.Priority != 1 || snap.Task.Type != "feature" || snap.Task.Assignee != "worker-1" {
		t.Fatalf("unexpected task metadata: %+v", snap.Task)
	}
	if snap.Task.Design == "" || snap.Task.AcceptanceCriteria == "" {
		t.Fatalf("missing design or acceptance_criteria: %+v", snap.Task)
	}
	if snap.Task.ChildProgress == nil || snap.Task.ChildProgress.Done != 1 || snap.Task.ChildProgress.Total != 2 {
		t.Fatalf("unexpected child_progress: %+v", snap.Task.ChildProgress)
	}
	if snap.Relations.Parent == nil || snap.Relations.Parent.ID != "demo-k9m2" || snap.Relations.Parent.Path != "/desk/tasks/demo-k9m2" {
		t.Fatalf("unexpected parent relation: %+v", snap.Relations.Parent)
	}
	if len(snap.Relations.Children) != 2 || len(snap.Relations.BlockedBy) != 1 || snap.Relations.BlockedBy[0].ID != "dep-blk1" {
		t.Fatalf("unexpected children/blocked_by: %+v", snap.Relations)
	}
	if len(snap.Relations.Blocks) != 1 || snap.Relations.Blocks[0].ID != "dep-down1" {
		t.Fatalf("unexpected blocks relation: %+v", snap.Relations.Blocks)
	}
	if len(snap.Relations.Related) != 1 || snap.Relations.Related[0].ID != "t-vwxyz" {
		t.Fatalf("unexpected related relation: %+v", snap.Relations.Related)
	}
	if !snap.Execution.HasWorker || snap.Execution.WorkerProvider != "openai" || snap.Execution.WorkerModel != "gpt-5.4" || snap.Execution.QuotaWait == nil {
		t.Fatalf("unexpected execution state: %+v", snap.Execution)
	}
	if len(snap.Execution.PRs) != 1 || snap.Execution.PRs[0].Number != 42 || snap.Execution.PRs[0].ShortSHA != "1234567890" {
		t.Fatalf("unexpected PR state: %+v", snap.Execution.PRs)
	}
	if len(snap.Delegations) != 1 || snap.Delegations[0].ID != dlg.ID {
		t.Fatalf("unexpected delegations: %+v", snap.Delegations)
	}
	if snap.Question == nil || len(snap.Question.Options) != 2 || !snap.Question.Tappable {
		t.Fatalf("expected active tappable Needs You question: %+v", snap.Question)
	}
	if snap.AutonomyCatalog == nil || snap.Autonomy == nil || !snap.CanClose || !snap.CanAddNote {
		t.Fatalf("expected autonomy + controls enabled: auto=%+v canClose=%v canAddNote=%v", snap.Autonomy, snap.CanClose, snap.CanAddNote)
	}
	if len(snap.Notes) != 2 {
		t.Fatalf("expected 2 structured notes, got %d", len(snap.Notes))
	}

	// 2. GET /desk/tasks/demo-k9m2.1 renders strict nonce-CSP HTML with full parity & controls.
	htmlRec1 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/tasks/demo-k9m2.1", nil, nil, tapPhoneAddr)
	if htmlRec1.Code != http.StatusOK {
		t.Fatalf("GET /desk/tasks/demo-k9m2.1 = %d %s", htmlRec1.Code, htmlRec1.Body.String())
	}
	assertStrictHTMLNonceCSP(t, "GET /desk/tasks/demo-k9m2.1", htmlRec1)

	htmlRec2 := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/tasks/demo-k9m2.1", nil, nil, tapPhoneAddr)
	nonceRe := regexp.MustCompile(`script-src 'nonce-([^']+)'`)
	n1 := nonceRe.FindStringSubmatch(html.UnescapeString(htmlRec1.Body.String()))
	n2 := nonceRe.FindStringSubmatch(html.UnescapeString(htmlRec2.Body.String()))
	if n1 == nil || n2 == nil || n1[1] == n2[1] {
		t.Fatalf("expected unique per-request CSP nonces, got %v vs %v", n1, n2)
	}

	body := htmlRec1.Body.String()
	for _, want := range []string{
		`href="/desk#activity">← Back to Activity</a>`,
		`data-copy="demo-k9m2.1"`,
		`href="/desk?ask=demo-k9m2.1"`,
		`href="/desk?ask=demo-k9m2.1&amp;action=nudge"`,
		`data-close-bead="demo-k9m2.1"`,
		`data-autonomy-bead="demo-k9m2.1"`,
		`id="task-format-md-btn"`,
		`id="task-format-raw-btn"`,
		`id="task-add-note-form"`,
		`href="/desk/tasks/demo-k9m2"`,
		`href="/desk/tasks/demo-k9m2.1.1"`,
		`href="/desk/tasks/dep-blk1"`,
		`href="/desk/tasks/dep-down1"`,
		`href="/desk/tasks/t-vwxyz"`,
		`openai/gpt-5.4`,
		`rate limit · 15m`,
		`https://github.com/example/repo/pull/42`,
		`1234567890`,
		`Proceed with staged rollout`,
		`dlg-aabbccddeeff`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /desk/tasks/demo-k9m2.1 HTML missing %q", want)
		}
	}
	for _, forbidden := range []string{secretBearer, secretTap, `style="`, `onclick="`, `onload="`, `onerror="`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("GET /desk/tasks/demo-k9m2.1 HTML leaked forbidden content %q", forbidden)
		}
	}

	// 3. HEAD returns 200 with empty body on both HTML and JSON.
	for _, p := range []string{"/desk/tasks/demo-k9m2.1", "/desk/tasks/demo-k9m2.1.json"} {
		rec := doDeskReq(s, http.MethodHead, tapGuardName+p, nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
			t.Fatalf("HEAD %s = %d len=%d, want 200 empty body", p, rec.Code, rec.Body.Len())
		}
	}

	// 4. Closed task omits Close button & Nudge button and redacts close reason.
	closedJSON := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/tasks/old-closed1.json", nil, nil, tapPhoneAddr)
	if closedJSON.Code != http.StatusOK {
		t.Fatalf("GET closed JSON = %d", closedJSON.Code)
	}
	var cSnap deskTaskDetailSnapshot
	if err := json.Unmarshal(closedJSON.Body.Bytes(), &cSnap); err != nil {
		t.Fatal(err)
	}
	if cSnap.CanClose || cSnap.Execution.HasWorker || strings.Contains(cSnap.Task.CloseReason, secretBearer) {
		t.Fatalf("unexpected closed task snapshot: canClose=%v hasWorker=%v reason=%q", cSnap.CanClose, cSnap.Execution.HasWorker, cSnap.Task.CloseReason)
	}
	closedHTML := doDeskReq(s, http.MethodGet, tapGuardName+"/desk/tasks/old-closed1", nil, nil, tapPhoneAddr)
	if closedHTML.Code != http.StatusOK {
		t.Fatalf("GET closed HTML = %d", closedHTML.Code)
	}
	if strings.Contains(closedHTML.Body.String(), `id="task-close-btn"`) || strings.Contains(closedHTML.Body.String(), `id="task-nudge-link"`) {
		t.Errorf("closed task without worker must hide Close and Nudge buttons")
	}
}

func TestTapDeskTaskDetailInvalidAndUnknownIDs404(t *testing.T) {
	records := map[string]tapTaskRecord{
		"task-ab12": {Bead: Bead{ID: "task-ab12", Title: "Real task", Status: StatusOpen}},
	}
	s, _, _ := newTestDeskTasksServer(t, records, nil)

	html404Paths := []string{
		"/desk/tasks",
		"/desk/tasks/",
		"/desk/tasks/task-missing",
		"/desk/tasks/t-vwxyz",
		"/desk/tasks/demo-k9m2.99",
		"/desk/tasks/task-ab12.",
		"/desk/tasks/task-ab12..1",
		"/desk/tasks/global",
		"/desk/tasks/..%2Fetc%2Fpasswd",
		"/desk/tasks/%74ask-ab12",
		"/desk/tasks/%3Cscript%3Ealert(1)%3C%2Fscript%3E",
		"/desk/tasks/task-ab12/extra",
		"/desk/tasks/task-ab12/../other",
		"/desk/tasks//task-ab12",
	}
	for _, p := range html404Paths {
		rec := doDeskReq(s, http.MethodGet, tapGuardName+p, nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, rec.Code)
			continue
		}
		tapGuardDeniesFraming(t, "GET "+p, rec)
		if strings.Contains(rec.Body.String(), "<script>alert(1)") {
			t.Errorf("GET %s reflected unescaped script tag", p)
		}
	}

	json404Paths := []string{
		"/desk/tasks/.json",
		"/desk/tasks/task-missing.json",
		"/desk/tasks/task-ab12..1.json",
		"/desk/tasks/global.json",
		"/desk/tasks/..%2Fetc%2Fpasswd.json",
		"/desk/tasks/%74ask-ab12.json",
		"/desk/tasks/task-ab12/unknown.json",
	}
	for _, p := range json404Paths {
		rec := doDeskReq(s, http.MethodGet, tapGuardName+p, nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, rec.Code)
			continue
		}
		assertDeskSecurityHeaders(t, "GET "+p, rec.Header())
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("GET %s Content-Type = %q, want application/json", p, ct)
		}
	}

	// Non-GET/HEAD methods return 405.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/desk/tasks/task-ab12"},
		{http.MethodDelete, "/desk/tasks/task-ab12.json"},
		{http.MethodGet, "/desk/tasks/resolve"},
	} {
		rec := doDeskReq(s, tc.method, tapGuardName+tc.path, nil, nil, tapPhoneAddr)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", tc.method, tc.path, rec.Code)
		}
	}
}

func TestTapDeskTasksResolveEndpoint(t *testing.T) {
	secret := "Bearer ghp_1234567890abcdef1234567890abcdef1234"
	records := map[string]tapTaskRecord{
		"task-ab12":   {Bead: Bead{ID: "task-ab12", Title: "Active task " + secret, Status: StatusInProgress}},
		"t-vwxyz":     {Bead: Bead{ID: "t-vwxyz", Title: "All-letter task", Status: StatusOpen}},
		"demo-k9m2.1": {Bead: Bead{ID: "demo-k9m2.1", Title: "Dotted child task", Status: StatusNeedsMe}},
		"old-closed1": {Bead: Bead{ID: "old-closed1", Title: "Historical closed task", Status: StatusClosed}},
	}
	s, _, _ := newTestDeskTasksServer(t, records, nil)

	// 1. Mixed real tasks (including all-letter, dotted child, and closed) + non-task lookalikes.
	reqBody, _ := json.Marshal(map[string]any{
		"ids": []string{
			"task-ab12",
			"t-vwxyz",
			"demo-k9m2.1",
			"old-closed1",
			"t-vwxyz", // duplicate
			"t-shirt",
			"us-east-2",
			"pi-rpc",
			"dry-run",
			"utf-8",
		},
	})
	rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/tasks/resolve", bytes.NewReader(reqBody), deskMutationHeaders(), tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /desk/tasks/resolve = %d %s", rec.Code, rec.Body.String())
	}
	assertDeskSecurityHeaders(t, "POST /desk/tasks/resolve", rec.Header())
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatal("POST /desk/tasks/resolve leaked secret in title")
	}

	var resp deskTasksResolveResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal resolve response: %v", err)
	}
	if !resp.OK || len(resp.Tasks) != 4 {
		t.Fatalf("expected exactly 4 resolved real tasks, got %+v", resp.Tasks)
	}
	for _, wantID := range []string{"task-ab12", "t-vwxyz", "demo-k9m2.1", "old-closed1"} {
		hit, ok := resp.Tasks[wantID]
		if !ok || hit.ID != wantID || hit.Path != "/desk/tasks/"+wantID {
			t.Errorf("missing or malformed resolved task %q: %+v", wantID, hit)
		}
	}
	for _, lookalike := range []string{"t-shirt", "us-east-2", "pi-rpc", "dry-run", "utf-8"} {
		if _, leaked := resp.Tasks[lookalike]; leaked {
			t.Errorf("false positive resolved lookalike %q", lookalike)
		}
	}

	// 2. Empty batch returns 200 with empty map.
	emptyRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/tasks/resolve", strings.NewReader(`{"ids":[]}`), deskMutationHeaders(), tapPhoneAddr)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty resolve = %d %s", emptyRec.Code, emptyRec.Body.String())
	}

	// 3. Oversized batch (> 64), invalid IDs, unknown fields rejected with 400.
	over := make([]string, deskResolveMaxBatch+1)
	for i := range over {
		over[i] = fmt.Sprintf("task-%03d", i)
	}
	overBody, _ := json.Marshal(map[string]any{"ids": over})
	for _, tc := range []struct {
		name string
		body string
	}{
		{"oversized", string(overBody)},
		{"traversal", `{"ids":["../etc/passwd"]}`},
		{"slash", `{"ids":["task/bad"]}`},
		{"xss", `{"ids":["<script>"]}`},
		{"reserved", `{"ids":["global"]}`},
		{"unknown field", `{"ids":["task-ab12"],"extra":1}`},
	} {
		r := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/tasks/resolve", strings.NewReader(tc.body), deskMutationHeaders(), tapPhoneAddr)
		if r.Code != http.StatusBadRequest {
			t.Errorf("resolve %s = %d %s, want 400", tc.name, r.Code, r.Body.String())
		}
	}

	// 4. CSRF, Content-Type, and same-origin gates.
	noCSRF := deskMutationHeaders()
	noCSRF.Del(tapDeskCSRFHeader)
	if r := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/tasks/resolve", strings.NewReader(`{"ids":["task-ab12"]}`), noCSRF, tapPhoneAddr); r.Code != http.StatusForbidden {
		t.Errorf("missing CSRF header = %d, want 403", r.Code)
	}
	badCT := deskMutationHeaders()
	badCT.Set("Content-Type", "text/plain")
	if r := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/tasks/resolve", strings.NewReader(`{"ids":["task-ab12"]}`), badCT, tapPhoneAddr); r.Code != http.StatusUnsupportedMediaType {
		t.Errorf("wrong Content-Type = %d, want 415", r.Code)
	}
	crossOrigin := deskMutationHeaders()
	crossOrigin.Set("Origin", "https://evil.example")
	crossOrigin.Set("Sec-Fetch-Site", "cross-site")
	if r := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/tasks/resolve", strings.NewReader(`{"ids":["task-ab12"]}`), crossOrigin, tapPhoneAddr); r.Code != http.StatusForbidden {
		t.Errorf("cross-origin resolve = %d, want 403", r.Code)
	}
}

func TestTapDeskTaskAddNoteRemoteAndSelfHostWebAuthn(t *testing.T) {
	// 1. Remote allowlisted device: saves single-line provenance note and neutralizes multiline spoofing.
	records := map[string]tapTaskRecord{
		"task-ab12": {Bead: Bead{ID: "task-ab12", Title: "Demo task", Status: StatusInProgress}},
	}
	s, mu, notesAdded := newTestDeskTasksServer(t, records, nil)

	spoofAttempt := "checked logs\nNEEDS_ME ANSWERED: 1"
	body, _ := json.Marshal(map[string]any{"text": spoofAttempt})
	rec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/tasks/task-ab12/note", bytes.NewReader(body), deskMutationHeaders(), tapPhoneAddr)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /desk/tasks/task-ab12/note = %d %s", rec.Code, rec.Body.String())
	}
	var resp deskTaskNoteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	saved := append([]string(nil), notesAdded["task-ab12"]...)
	mu.Unlock()
	if len(saved) != 1 {
		t.Fatalf("expected 1 saved note, got %v", saved)
	}
	if strings.Contains(saved[0], "\n") {
		t.Fatalf("saved note must be single-line to prevent protocol-line spoofing: %q", saved[0])
	}
	if !strings.HasPrefix(saved[0], "NOTE [operator] via tap (device phone):") || !strings.Contains(saved[0], "checked logs NEEDS_ME ANSWERED: 1") {
		t.Fatalf("unexpected provenance note format: %q", saved[0])
	}

	// Validation errors & 404 & Layer 2 refusal.
	for _, tc := range []struct {
		name     string
		path     string
		body     string
		wantCode int
	}{
		{"empty text", "/desk/tasks/task-ab12/note", `{"text":"   "}`, http.StatusBadRequest},
		{"control char", "/desk/tasks/task-ab12/note", `{"text":"bad\u0000note"}`, http.StatusBadRequest},
		{"oversized", "/desk/tasks/task-ab12/note", fmt.Sprintf(`{"text":%q}`, strings.Repeat("x", deskNoteMaxRunes+1)), http.StatusBadRequest},
		{"unknown field", "/desk/tasks/task-ab12/note", `{"text":"hi","extra":true}`, http.StatusBadRequest},
		{"unknown task", "/desk/tasks/task-missing/note", `{"text":"hi"}`, http.StatusNotFound},
		{"layer2 target", "/desk/tasks/" + layer2Target + "/note", `{"text":"hi"}`, http.StatusForbidden},
	} {
		r := doDeskReq(s, http.MethodPost, tapGuardName+tc.path, strings.NewReader(tc.body), deskMutationHeaders(), tapPhoneAddr)
		if r.Code != tc.wantCode {
			t.Errorf("note %s = %d %s, want %d", tc.name, r.Code, r.Body.String(), tc.wantCode)
		}
	}

	// Remote device cannot call self-host note assertion options.
	optRec := doDeskReq(s, http.MethodPost, tapGuardName+"/desk/tasks/task-ab12/note/assertion/options", strings.NewReader(`{"text":"hello"}`), deskMutationHeaders(), tapPhoneAddr)
	if optRec.Code != http.StatusForbidden {
		t.Fatalf("remote note assertion options = %d, want 403", optRec.Code)
	}

	// 2. Self-host WebAuthn passkey gate: bare cookie refused 403; fresh target-bound assertion succeeds; tamper/replay refused.
	var waMu sync.Mutex
	waNotes := []string{}
	waRecords := map[string]tapTaskRecord{
		"task-wa1": {Bead: Bead{ID: "task-wa1", Title: "WebAuthn task", Status: StatusOpen}},
	}
	waSrv, _ := newTestWebAuthnServer(t, TapConfig{
		Enabled:          true,
		TLS:              true,
		SelfHostWebAuthn: true,
		Devices:          []string{"phone"},
	}, promptEnv{cfg: Config{Operator: "operator"}}, &tapInboxEnv{})
	waSrv.deskTasks = &tapTaskEnv{
		show: func(_ context.Context, id string) (tapTaskRecord, error) {
			rec, ok := waRecords[id]
			if !ok {
				return tapTaskRecord{}, fmt.Errorf("%w: %s", errBeadNotFound, id)
			}
			return rec, nil
		},
		addNote: func(_ context.Context, id, actor, text string) error {
			waMu.Lock()
			defer waMu.Unlock()
			waNotes = append(waNotes, text)
			return nil
		},
	}

	va := newVirtualAuthenticator(t, coseAlgES256)
	_ = enrollPasskeyViaHTTP(t, waSrv, va, "Desk-Key")
	cookie := loginPasskeyViaHTTP(t, waSrv, va, 1)

	waHeaders := func() http.Header {
		h := selfHostSameOriginHeaders()
		h.Set("Content-Type", "application/json")
		h.Set(tapDeskCSRFHeader, tapDeskCSRFValue)
		return h
	}

	// Bare cookie refused with 403.
	bareRec := doWebAuthnReq(waSrv, http.MethodPost, testWebAuthnOrigin+"/desk/tasks/task-wa1/note", strings.NewReader(`{"text":"bare cookie note"}`), waHeaders(), testWebAuthnSelfAddr, cookie)
	if bareRec.Code != http.StatusForbidden || len(waNotes) != 0 {
		t.Fatalf("bare cookie POST note = %d notes=%d, want 403 and 0", bareRec.Code, len(waNotes))
	}

	// Mint target-bound challenge for exact note text.
	optWRec := doWebAuthnReq(waSrv, http.MethodPost, testWebAuthnOrigin+"/desk/tasks/task-wa1/note/assertion/options", strings.NewReader(`{"text":"verified self-host note"}`), waHeaders(), testWebAuthnSelfAddr, cookie)
	if optWRec.Code != http.StatusOK {
		t.Fatalf("POST note/assertion/options = %d %s", optWRec.Code, optWRec.Body.String())
	}
	var optResp struct {
		ChallengeID string `json:"challenge_id"`
		PublicKey   struct {
			Challenge string `json:"challenge"`
			RPID      string `json:"rpId"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(optWRec.Body.Bytes(), &optResp); err != nil {
		t.Fatal(err)
	}

	as := va.makeAssertion(t, optResp.PublicKey.Challenge, testAssertOpts{
		rpID:      optResp.PublicKey.RPID,
		origin:    testWebAuthnOrigin,
		flags:     webAuthnFlagUP | webAuthnFlagUV,
		signCount: 2,
	})

	// Tampered text against minted challenge is refused (and consumes/fails challenge).
	tamperBody, _ := json.Marshal(map[string]any{
		"text":                  "different text",
		"webauthn_challenge_id": optResp.ChallengeID,
		"webauthn_assertion":    as,
	})
	tamperRec := doWebAuthnReq(waSrv, http.MethodPost, testWebAuthnOrigin+"/desk/tasks/task-wa1/note", bytes.NewReader(tamperBody), waHeaders(), testWebAuthnSelfAddr, cookie)
	if tamperRec.Code != http.StatusForbidden || len(waNotes) != 0 {
		t.Fatalf("tampered note text = %d notes=%d, want 403 and 0", tamperRec.Code, len(waNotes))
	}

	// Mint fresh challenge and submit exact matching text -> succeeds with passkey provenance!
	optWRec2 := doWebAuthnReq(waSrv, http.MethodPost, testWebAuthnOrigin+"/desk/tasks/task-wa1/note/assertion/options", strings.NewReader(`{"text":"verified self-host note"}`), waHeaders(), testWebAuthnSelfAddr, cookie)
	if optWRec2.Code != http.StatusOK {
		t.Fatalf("second POST note/assertion/options = %d", optWRec2.Code)
	}
	if err := json.Unmarshal(optWRec2.Body.Bytes(), &optResp); err != nil {
		t.Fatal(err)
	}
	as2 := va.makeAssertion(t, optResp.PublicKey.Challenge, testAssertOpts{
		rpID:      optResp.PublicKey.RPID,
		origin:    testWebAuthnOrigin,
		flags:     webAuthnFlagUP | webAuthnFlagUV,
		signCount: 3,
	})
	okBody, _ := json.Marshal(map[string]any{
		"text":                  "verified self-host note",
		"webauthn_challenge_id": optResp.ChallengeID,
		"webauthn_assertion":    as2,
	})
	okRec := doWebAuthnReq(waSrv, http.MethodPost, testWebAuthnOrigin+"/desk/tasks/task-wa1/note", bytes.NewReader(okBody), waHeaders(), testWebAuthnSelfAddr, cookie)
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid self-host POST note = %d %s", okRec.Code, okRec.Body.String())
	}
	if len(waNotes) != 1 || !strings.Contains(waNotes[0], "Desk-Key") || !strings.Contains(waNotes[0], "verified self-host note") {
		t.Fatalf("unexpected self-host saved notes: %v", waNotes)
	}

	// Replaying the spent challenge is refused 403.
	replayRec := doWebAuthnReq(waSrv, http.MethodPost, testWebAuthnOrigin+"/desk/tasks/task-wa1/note", bytes.NewReader(okBody), waHeaders(), testWebAuthnSelfAddr, cookie)
	if replayRec.Code != http.StatusForbidden || len(waNotes) != 1 {
		t.Fatalf("replayed note challenge = %d notes=%d, want 403 and 1", replayRec.Code, len(waNotes))
	}
}

func TestTapDeskDashboardTaskLinksAndTaskIndex(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	ipBead := Bead{
		ID:        "task-ab12",
		Title:     "In-progress feature",
		Status:    StatusInProgress,
		Priority:  1,
		CreatedAt: now.Add(-2 * time.Hour),
		UpdatedAt: now.Add(-10 * time.Minute),
	}
	qBead := Bead{
		ID:        "t-vwxyz",
		Title:     "All-letter waiting question",
		Status:    StatusNeedsMe,
		Priority:  1,
		CreatedAt: now.Add(-4 * time.Hour),
		UpdatedAt: now.Add(-20 * time.Minute),
		Notes:     "QUESTION: Ship now?\nOPTIONS:\n1. Yes\n2. Later\nCLASS: 4 — main",
	}
	readyBead := Bead{
		ID:        "demo-k9m2.1",
		Title:     "Ready PR task",
		Status:    StatusInProgress,
		Priority:  2,
		CreatedAt: now.Add(-6 * time.Hour),
		UpdatedAt: now.Add(-30 * time.Minute),
		Notes:     "PR: https://github.com/example/repo/pull/77",
	}
	staleBead := Bead{
		ID:        "stale-99ab",
		Title:     "Old untouched task",
		Status:    StatusOpen,
		Priority:  3,
		CreatedAt: now.Add(-14 * 24 * time.Hour),
		UpdatedAt: now.Add(-14 * 24 * time.Hour),
	}
	closedBead := Bead{
		ID:        "old-closed1",
		Title:     "Older closed task",
		Status:    StatusClosed,
		Priority:  2,
		CreatedAt: now.Add(-30 * 24 * time.Hour),
		UpdatedAt: now.Add(-20 * 24 * time.Hour),
		ClosedAt:  now.Add(-20 * 24 * time.Hour),
	}

	readySHA := "abcdef1234567890abcdef1234567890abcdef12"
	readyReview := Review{State: "APPROVED", SubmittedAt: now.Add(-5 * time.Minute), CanPush: true}
	readyReview.Author.Login = "reviewer"
	readyReview.Commit.OID = readySHA
	readyPR := PR{
		Number:         77,
		Title:          "Ready to merge PR",
		URL:            "https://github.com/example/repo/pull/77",
		State:          "OPEN",
		HeadSHA:        readySHA,
		DetailsFresh:   true,
		MergeState:     "CLEAN",
		ReviewDecision: "APPROVED",
		Checks:         []Check{{Name: "ci", Status: "COMPLETED", Conclusion: "SUCCESS"}},
		Policy:         &MergePolicy{Allowed: true},
		Gate: &MergeGate{
			Head:    readySHA,
			Viewer:  "author",
			Author:  "author",
			Reviews: []Review{readyReview},
			At:      now,
		},
	}
	dlg := Delegation{
		ID:        "dlg-112233445566",
		Goal:      "Track active work",
		Bead:      "task-ab12",
		Beads:     []string{"task-ab12", "demo-k9m2.1"},
		State:     DelegationRunning,
		CreatedAt: now.Add(-1 * time.Hour),
		UpdatedAt: now.Add(-5 * time.Minute),
	}

	inbox := &tapInboxEnv{
		deriveActiveFromNonClosed: true,
		nonClosed: func() ([]Bead, error) {
			return []Bead{ipBead, qBead, readyBead, staleBead}, nil
		},
		closed: func() ([]Bead, error) {
			return []Bead{closedBead}, nil
		},
		loadState: func() TickerState {
			return TickerState{PRs: map[string]PR{readyBead.ID: readyPR}}
		},
		listDelegations: func() ([]Delegation, error) {
			return []Delegation{dlg}, nil
		},
	}

	s, _, _ := newTestDeskTasksServer(t, nil, inbox)
	s.fullCfg.Autonomy.Level = 4
	s.fullCfg.Autonomy.Max = 7
	jsonRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk.json", nil, nil, tapPhoneAddr)
	if jsonRec.Code != http.StatusOK {
		t.Fatalf("GET /desk.json = %d %s", jsonRec.Code, jsonRec.Body.String())
	}
	var snap inboxSnapshot
	if err := json.Unmarshal(jsonRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.TaskIndex == nil {
		t.Fatal("expected non-nil task_index in /desk.json")
	}
	knownMap := map[string]bool{}
	for _, id := range snap.TaskIndex.KnownIDs {
		knownMap[id] = true
	}
	for _, want := range []string{"task-ab12", "t-vwxyz", "demo-k9m2.1", "stale-99ab", "old-closed1"} {
		if !knownMap[want] {
			t.Errorf("task_index.known_ids missing %q: %v", want, snap.TaskIndex.KnownIDs)
		}
	}

	// 2. /desk SSR HTML embeds data-task-index and renders clickable /desk/tasks/<id> links across all 6 dashboard sections.
	htmlRec := doDeskReq(s, http.MethodGet, tapGuardName+"/desk", nil, nil, tapPhoneAddr)
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /desk = %d", htmlRec.Code)
	}
	body := htmlRec.Body.String()
	if !strings.Contains(body, `data-task-index="`) {
		t.Errorf("GET /desk missing data-task-index bootstrap attribute")
	}

	for _, tc := range []struct {
		marker string
		wantID string
	}{
		{`<section id="questions">`, "t-vwxyz"},
		{`<section id="ready">`, "demo-k9m2.1"},
		{`<section id="delegations">`, "task-ab12"},
		{`<section id="in-progress">`, "task-ab12"},
		{`<section id="stale-triage">`, "stale-99ab"},
		{`<section id="fleet">`, "task-ab12"},
	} {
		scope := strings.Split(tc.marker, `"`)[1]
		sec := activityTestSection(t, s, scope)
		foundLink := false
		sec.walkAll(func(n *parsedHTMLNode) {
			if n.Tag == "a" && n.Attrs["href"] == "/desk/tasks/"+tc.wantID {
				foundLink = true
			}
		})
		if !foundLink {
			t.Errorf("section %s missing clickable task link /desk/tasks/%s", tc.marker, tc.wantID)
		}
	}
}

func TestTapDeskTaskLinksUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "task_links_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/task_links_test.mjs failed: %v\n%s", err, string(out))
	}
}

func TestTapDeskTaskDetailUnitSuite(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	cmd := exec.Command(nodeBin, "--test", filepath.Join("web", "inbox", "task_detail_test.mjs"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("web/inbox/task_detail_test.mjs failed: %v\n%s", err, string(out))
	}
}
