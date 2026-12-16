package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the authenticated HTML endpoint, cache and detail return link on
// an isolated snapshot. The optional browser only sees these fixture pages.
func TestGoalSearchDesk(t *testing.T) {
	b := searchFixture()
	records := map[string]tapTaskRecord{}
	for _, bead := range b.activity.beads {
		records[bead.ID] = tapTaskRecord{Bead: bead}
	}
	s, _, _ := newTestDeskTasksServer(t, records, nil)
	const origin = "https://desk.example.test"
	s.base = origin
	useFixture := func(b *cachedInboxBase) {
		b.gen, b.builtAt = s.inboxCache.gen, s.now()
		b.stateRoot, b.stateStamp = s.inboxCache.localStateStamp()
		s.inboxCache.entry = b
	}
	useFixture(b)
	get := func(path string) string {
		t.Helper()
		resp := doDeskReq(s, http.MethodGet, origin+path, nil, nil, tapPhoneAddr)
		if resp.Code != http.StatusOK || resp.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("GET %s: %d", path, resp.Code)
		}
		return resp.Body.String()
	}
	all := get("/desk")
	if !strings.Contains(all, `data-activity-find`) || strings.Contains(all, `data-goal-row="guide-ash7"`) {
		t.Fatal("incorrect first Activity page")
	}
	for _, q := range []string{"guide-ash7", origin + "/desk/tasks/guide-ash7", "Cedar grove"} {
		body := get("/desk?q=" + url.QueryEscape(q))
		if !strings.Contains(body, `href="/tap/synthetic-second"`) || !strings.Contains(body, "Choose the cover illustration") {
			t.Fatalf("missing card for %q", q)
		}
	}
	if strings.Contains(get("/desk"), `href="/tap/synthetic-second"`) {
		t.Fatal("search polluted default HTML cache")
	}
	if dir := os.Getenv("GOAL_PREVIEW_DIR"); dir != "" {
		pages := map[string]string{"/desk": all}
		for _, query := range []string{
			"q=ash7", "q=guide-ash7", "q=Cedar+grove", "q=cover+illustration",
			"q=proof-ash7", "q=proof-ash7&state=closed",
			"q=https://desk.example.test/desk/tasks/guide-ash7",
			"q=https://other.example.test/desk/tasks/guide-ash7",
			"q=typeset&attention=1&state=blocked&goal=id:guide&order=created-asc",
			"q=typeset&attention=1&state=blocked&goal=id:guide&order=created-asc&page=2",
		} {
			v, err := url.ParseQuery(query)
			if err != nil {
				t.Fatal(err)
			}
			v.Set("find", "1")
			path := "/desk?" + v.Encode()
			pages[path] = get(path)
			if v.Get("page") == "2" {
				path = "/desk/tasks/guide-33?" + v.Encode()
				pages[path] = get(path)
			}
		}
		pages["/desk?order=created-asc&scope=parked"] = get("/desk?order=created-asc&scope=parked")
		// A second snapshot exercises simultaneous decisions without putting
		// any minted links or pane captures into the preview files.
		decisions := searchFixture()
		decisions.snap.Plans = []inboxPlan{
			sampleSearchPlan("shared", strings.Repeat("a", 64), "Inspect margins"),
			sampleSearchPlan("shared", strings.Repeat("b", 64), "Check pagination"),
		}
		decisions.snap.Prompts = []inboxPrompt{{
			Bead: "shared", Lines: []string{"User: transcript-canary", "echo command-canary"},
			Summary: "User: transcript-canary: echo command-canary",
			Options: []inboxPromptOption{{Number: 1, Label: "Continue with sample", Path: "/tap/synthetic-continue"}},
		}}
		decisions.snap.Counts.Plans, decisions.snap.Counts.Prompts = 2, 1
		// Both tasks have the same marked question. Only one has plans.
		// Replace every generated destination with a task-specific stub.
		tasks := map[string]Bead{}
		decisions.snap.Questions = nil
		for i, b := range decisions.activity.beads {
			if b.ID != "guide-ash7" && b.ID != "shared" {
				continue
			}
			task, q := markedSearchQuestion(t, b.ID, "1")
			b.Status, b.Notes = task.Status, task.Notes
			tasks[b.ID], decisions.activity.beads[i] = b, b
			prefix := "/tap/synthetic-" + b.ID
			q.Options[0].Path, q.Options[0].URL = prefix+"-first", ""
			q.Options[1].Path, q.Options[1].URL = prefix+"-second", ""
			q.FreeText.Path, q.FreeText.URL = prefix+"-text", ""
			decisions.snap.Questions = append(decisions.snap.Questions, q)
		}
		decisions.snap.Counts.Questions = len(decisions.snap.Questions)
		goalPlanMarks(tasks, decisions.snap.Plans, decisions.activity.history)
		goalDecisionMarks(tasks, decisions.snap, nil, &inboxCardReader{}, decisions.activity.history)
		useFixture(decisions)
		for _, q := range []string{"Decision", "Plan decision", short(decisions.snap.Plans[1].Digest), "Continue with sample", "transcript-canary", "command-canary"} {
			path := "/desk?find=1&q=" + url.QueryEscape(q)
			pages[path] = get(path)
		}
		raw, err := json.Marshal(pages)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "search.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s.whois = func(string) (tapIdentity, error) { return tapIdentity{Device: "not-authorized"}, nil }
	resp := doDeskReq(s, http.MethodGet, origin+"/desk?q=guide-ash7", nil, nil, tapPhoneAddr)
	if resp.Code == 200 || strings.Contains(resp.Body.String(), "Choose the cover illustration") {
		t.Fatal("search must not bypass authorization")
	}
}
