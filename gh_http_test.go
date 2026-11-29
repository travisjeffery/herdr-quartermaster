package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestGHHTTPClient(t *testing.T, srv *httptest.Server, tokFn func(context.Context, string, bool) (string, error)) *ghHTTPClient {
	t.Helper()
	c := newGHHTTPClient()
	c.client = srv.Client()
	c.restBaseOverride = srv.URL
	c.graphqlURLOverride = srv.URL + "/graphql"
	c.retryDelay = 0
	if tokFn == nil {
		tokFn = func(context.Context, string, bool) (string, error) {
			return "test-token-value", nil
		}
	}
	c.tokenSource = tokFn
	return c
}

func TestGHHTTPClientAllHotPathsOverHTTP2(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	var sawHTTP2 atomic.Bool
	var graphqlCalls atomic.Int32
	var restCalls atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			sawHTTP2.Store(true)
		}
		restCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"user-v1"`)
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4999")
		w.Header().Set("X-RateLimit-Resource", "core")
		_, _ = io.WriteString(w, `{"login":"octocat"}`)
	})

	mux.HandleFunc("/repos/acme/app/pulls/42/reviews", func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			sawHTTP2.Store(true)
		}
		restCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			w.Header().Set("ETag", `"rev-p2"`)
			_, _ = io.WriteString(w, `[{"user":{"login":"review-bot[bot]","type":"Bot"}}]`)
			return
		}
		w.Header().Set("ETag", `"rev-p1"`)
		w.Header().Set("Link", fmt.Sprintf(`<https://%s/repos/acme/app/pulls/42/reviews?per_page=100&page=2>; rel="next"`, r.Host))
		_, _ = io.WriteString(w, `[{"user":{"login":"alice","type":"User"}}]`)
	})

	mux.HandleFunc("/repos/acme/app/actions/runs/9001", func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			sawHTTP2.Store(true)
		}
		restCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"run-9001"`)
		_, _ = io.WriteString(w, `{
			"id":9001,
			"status":"completed",
			"conclusion":"failure",
			"run_attempt":2,
			"name":"Deploy",
			"html_url":"https://github.com/acme/app/actions/runs/9001",
			"display_title":"Deploy main",
			"created_at":"2026-11-29T11:30:00Z"
		}`)
	})

	mux.HandleFunc("/repos/acme/app/actions/runs/9001/jobs", func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			sawHTTP2.Store(true)
		}
		restCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = io.WriteString(w, `{"jobs":[{"id":202,"name":"deploy","status":"completed","conclusion":"failure","html_url":"https://github.com/acme/app/actions/runs/9001/job/202"}]}`)
			return
		}
		w.Header().Set("Link", fmt.Sprintf(`<https://%s/repos/acme/app/actions/runs/9001/jobs?per_page=100&page=2>; rel="next"`, r.Host))
		_, _ = io.WriteString(w, `{"jobs":[{"id":201,"name":"build","status":"completed","conclusion":"success","html_url":"https://github.com/acme/app/actions/runs/9001/job/201"}]}`)
	})

	mux.HandleFunc("/repos/acme/app/check-runs/202/annotations", func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			sawHTTP2.Store(true)
		}
		restCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"title":"Runner","message":"runner lost communication","annotation_level":"failure"}]`)
	})

	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			sawHTTP2.Store(true)
		}
		graphqlCalls.Add(1)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4850")
		w.Header().Set("X-RateLimit-Resource", "graphql")

		switch {
		case strings.Contains(req.Query, "rateLimit"):
			_, _ = io.WriteString(w, `{"data":{"rateLimit":{"limit":5000,"cost":1,"remaining":4850,"resetAt":"2026-11-29T13:00:00Z"}}}`)
		case strings.Contains(req.Query, "search(type: ISSUE"):
			_, _ = io.WriteString(w, `{"data":{"search":{"nodes":[
				{"number":42,"title":"Add HTTP client","url":"https://github.com/acme/app/pull/42","headRefName":"topic/task-1","state":"OPEN","isDraft":false,"mergedAt":null,"headRefOid":"sha42","mergeCommit":null}
			]}}}`)
		case strings.Contains(req.Query, "reviews(first: 100, after: $after)"):
			_, _ = io.WriteString(w, `{"data":{"repository":{"pullRequest":{"reviews":{
				"pageInfo":{"hasNextPage":false,"endCursor":""},
				"nodes":[{"author":{"__typename":"Bot","login":"review-bot"},"state":"COMMENTED","submittedAt":"2026-11-29T11:10:00Z","commit":{"oid":"sha42"}}]
			}}}}}`)
		case strings.Contains(req.Query, "contexts(first: 100, after: $after)"):
			_, _ = io.WriteString(w, `{"data":{"repository":{"pullRequest":{"commits":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{
				"pageInfo":{"hasNextPage":false,"endCursor":""},
				"nodes":[{"__typename":"StatusContext","context":"external/lint","state":"SUCCESS","targetUrl":"https://ci.example/1","description":"ok","createdAt":"2026-11-29T11:05:00Z"}]
			}}}}]}}}}}`)
		case strings.Contains(req.Query, "statusCheckRollup"):
			_, _ = io.WriteString(w, `{"data":{"repository":{"pullRequest":{
				"number":42,"title":"Add HTTP client","url":"https://github.com/acme/app/pull/42",
				"headRefName":"topic/task-1","state":"OPEN","isDraft":false,"mergedAt":null,"headRefOid":"sha42",
				"mergeCommit":null,"reviewDecision":"APPROVED","mergeStateStatus":"CLEAN","mergeable":"MERGEABLE",
				"autoMergeRequest":{"mergeMethod":"SQUASH"},
				"reviews":{
					"pageInfo":{"hasNextPage":true,"endCursor":"rev-c1"},
					"nodes":[
						{"author":{"__typename":"User","login":"alice"},"state":"APPROVED","submittedAt":"2026-11-29T11:00:00Z","commit":{"oid":"sha42"}},
						{"author":null,"state":"COMMENTED","submittedAt":"2026-11-29T11:01:00Z","commit":{"oid":"sha42"}}
					]
				},
				"commits":{"nodes":[{"commit":{"statusCheckRollup":{"contexts":{
					"pageInfo":{"hasNextPage":true,"endCursor":"chk-c1"},
					"nodes":[
						{"__typename":"CheckRun","name":"test","status":"COMPLETED","conclusion":"SUCCESS","detailsUrl":"https://github.com/acme/app/actions/runs/9001/job/201","startedAt":"2026-11-29T11:00:00Z","completedAt":"2026-11-29T11:02:00Z","checkSuite":{"workflowRun":{"workflow":{"name":"CI"}}}}
					]
				}}}}]}
			}}}}`)
		case strings.Contains(req.Query, "viewer { login }"):
			_, _ = io.WriteString(w, `{"data":{
				"viewer":{"login":"octocat"},
				"p0":{"pullRequest":{
					"headRefOid":"sha42",
					"author":{"login":"octocat"},
					"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[
						{"author":{"login":"alice"},"authorCanPushToRepository":true,"state":"APPROVED","submittedAt":"2026-11-29T11:00:00Z","commit":{"oid":"sha42"}}
					]},
					"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"isResolved":true}]}
				}},
				"p1":null
			},"errors":[{"type":"NOT_FOUND","path":["p1"],"message":"Could not resolve"}]}`)
		case strings.Contains(req.Query, "p0: repository"):
			_, _ = io.WriteString(w, `{"data":{
				"p0":{"pullRequest":{"number":99,"title":"Linked PR","url":"https://github.com/acme/other/pull/99","headRefName":"topic/x","state":"MERGED","isDraft":false,"mergedAt":"2026-11-28T10:00:00Z","headRefOid":"sha99","mergeCommit":{"oid":"merge99"}}},
				"p1":null
			},"errors":[{"type":"NOT_FOUND","path":["p1"]}]}`)
		default:
			// Lightweight View(url, false)
			_, _ = io.WriteString(w, `{"data":{"repository":{"pullRequest":{
				"number":42,"title":"Add HTTP client","url":"https://github.com/acme/app/pull/42",
				"headRefName":"topic/task-1","state":"OPEN","isDraft":false,"mergedAt":null,"headRefOid":"sha42","mergeCommit":null
			}}}}`)
		}
	})

	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	repoDir := initTestGitRepo(t, "git@github.com:acme/app.git")
	hc := newTestGHHTTPClient(t, srv, nil)
	gh := GH{repo: repoDir, http: hc}

	// Login
	if got := gh.Login(); got != "octocat" {
		t.Fatalf("Login() = %q, want octocat", got)
	}

	// RateLimit + GraphQLLeft
	rl, err := gh.RateLimit()
	if err != nil {
		t.Fatalf("RateLimit: %v", err)
	}
	if rl.Remaining != 4850 || rl.Limit != 5000 || rl.Cost != 1 {
		t.Fatalf("RateLimit = %+v", rl)
	}
	left, err := gh.GraphQLLeft()
	if err != nil || left != 4850 {
		t.Fatalf("GraphQLLeft() = %d, %v; want 4850", left, err)
	}

	// Mine
	mine, err := gh.Mine()
	if err != nil {
		t.Fatalf("Mine: %v", err)
	}
	if len(mine) != 1 || mine[0].Number != 42 || mine[0].Head != "topic/task-1" {
		t.Fatalf("Mine() = %+v", mine)
	}

	// View (lightweight)
	light, err := gh.View("https://github.com/acme/app/pull/42", false)
	if err != nil || light.Number != 42 || light.HeadSHA != "sha42" {
		t.Fatalf("View(false) = %+v, %v", light, err)
	}

	// View (full detail + pagination + bot __typename + CheckRun & StatusContext)
	full, err := gh.View("https://github.com/acme/app/pull/42", true)
	if err != nil {
		t.Fatalf("View(true): %v", err)
	}
	if !full.botReviewsResolved {
		t.Fatal("expected View(true) over GraphQL to set botReviewsResolved")
	}
	if full.ReviewDecision != "APPROVED" || full.MergeState != "CLEAN" || full.Mergeable != "MERGEABLE" {
		t.Fatalf("unexpected detail fields: %+v", full)
	}
	if full.AutoMerge == nil || full.AutoMerge.Method != "SQUASH" {
		t.Fatalf("AutoMerge = %+v", full.AutoMerge)
	}
	if len(full.Reviews) != 3 {
		t.Fatalf("want 3 paginated reviews, got %+v", full.Reviews)
	}
	if full.Reviews[0].Bot || full.Reviews[1].Bot || !full.Reviews[2].Bot || full.Reviews[2].Author.Login != "review-bot" {
		t.Fatalf("bot classification mismatch: %+v", full.Reviews)
	}
	if len(full.Checks) != 2 {
		t.Fatalf("want 2 paginated checks, got %+v", full.Checks)
	}
	if full.Checks[0].Name != "test" || full.Checks[0].WorkflowName != "CI" || full.Checks[1].Context != "external/lint" || full.Checks[1].State != "SUCCESS" {
		t.Fatalf("checks mismatch: %+v", full.Checks)
	}

	// MarkBotReviews (REST paginated)
	manualPR := PR{
		URL: "https://github.com/acme/app/pull/42",
		Reviews: []Review{
			{Author: struct {
				Login string `json:"login"`
			}{Login: "alice"}},
			{Author: struct {
				Login string `json:"login"`
			}{Login: "review-bot"}},
		},
	}
	if err := gh.MarkBotReviews(&manualPR); err != nil {
		t.Fatalf("MarkBotReviews: %v", err)
	}
	if manualPR.Reviews[0].Bot || !manualPR.Reviews[1].Bot {
		t.Fatalf("MarkBotReviews bot flags wrong: %+v", manualPR.Reviews)
	}

	// Gates (with partial error on p1)
	gates, err := gh.Gates([]PR{
		{URL: "https://github.com/acme/app/pull/42"},
		{URL: "https://github.com/acme/gone/pull/1"},
	}, now)
	if err != nil {
		t.Fatalf("Gates: %v", err)
	}
	g, ok := gates["https://github.com/acme/app/pull/42"]
	if !ok || g.Head != "sha42" || g.Viewer != "octocat" || g.OpenThreads != 0 || len(g.Reviews) != 1 || !g.Reviews[0].CanPush {
		t.Fatalf("Gates[42] = %+v (ok=%v)", g, ok)
	}
	if _, exists := gates["https://github.com/acme/gone/pull/1"]; exists {
		t.Fatal("errored alias p1 must be omitted from Gates")
	}

	// Lookup (Noted backend with partial error)
	noted, err := gh.Lookup([]string{
		"https://github.com/acme/other/pull/99",
		"https://github.com/acme/gone/pull/1",
	})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if len(noted) != 1 || noted["https://github.com/acme/other/pull/99"].State != "MERGED" || noted["https://github.com/acme/other/pull/99"].mergedSHA() != "merge99" {
		t.Fatalf("Lookup = %+v", noted)
	}

	// RunView, RunDetail, CheckRunAnnotations
	run, err := gh.RunView("acme/app", "9001")
	if err != nil {
		t.Fatalf("RunView: %v", err)
	}
	if run.ID != 9001 || run.Status != "completed" || run.Conclusion != "failure" || run.Workflow != "Deploy" || run.Title != "Deploy main" || run.Repo != "acme/app" {
		t.Fatalf("RunView = %+v", run)
	}
	detail, err := gh.RunDetail("acme/app", "9001")
	if err != nil {
		t.Fatalf("RunDetail: %v", err)
	}
	if detail.ID != 9001 || detail.Attempt != 2 || len(detail.Jobs) != 2 || detail.Jobs[1].ID != 202 {
		t.Fatalf("RunDetail = %+v", detail)
	}
	anns, err := gh.CheckRunAnnotations("acme/app", 202)
	if err != nil || len(anns) != 1 || !strings.Contains(anns[0].Message, "lost communication") {
		t.Fatalf("CheckRunAnnotations = %+v, %v", anns, err)
	}

	if !sawHTTP2.Load() {
		t.Fatal("expected HTTP/2 transport to negotiate ProtoMajor == 2")
	}
	if graphqlCalls.Load() == 0 || restCalls.Load() == 0 {
		t.Fatalf("expected both GraphQL and REST calls, got graphql=%d rest=%d", graphqlCalls.Load(), restCalls.Load())
	}
}

func TestGHHTTPETag304Caching(t *testing.T) {
	t.Parallel()
	var runReqCount atomic.Int32
	var run304Count atomic.Int32
	var reviewReqCount atomic.Int32
	var review304Count atomic.Int32
	var runVersion atomic.Int32
	runVersion.Store(1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app/actions/runs/555":
			runReqCount.Add(1)
			v := runVersion.Load()
			switch v {
			case 1:
				if r.Header.Get("If-None-Match") == `"run-v1"` {
					run304Count.Add(1)
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"run-v1"`)
				_, _ = io.WriteString(w, `{"id":555,"status":"in_progress","conclusion":"","name":"CI","html_url":"https://github.com/acme/app/actions/runs/555","display_title":"v1","created_at":"2026-11-29T10:00:00Z"}`)
			case 2:
				if r.Header.Get("If-None-Match") == `"run-v2"` {
					run304Count.Add(1)
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"run-v2"`)
				_, _ = io.WriteString(w, `{"id":555,"status":"completed","conclusion":"success","name":"CI","html_url":"https://github.com/acme/app/actions/runs/555","display_title":"v2","created_at":"2026-11-29T10:00:00Z"}`)
			case 3:
				http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			}
		case "/repos/acme/app/pulls/7/reviews":
			reviewReqCount.Add(1)
			if r.URL.Query().Get("page") == "2" {
				if r.Header.Get("If-None-Match") == `"rev-p2"` {
					review304Count.Add(1)
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"rev-p2"`)
				_, _ = io.WriteString(w, `[{"user":{"login":"bot-two[bot]","type":"Bot"}}]`)
				return
			}
			if r.Header.Get("If-None-Match") == `"rev-p1"` {
				review304Count.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"rev-p1"`)
			w.Header().Set("Link", fmt.Sprintf(`<http://%s/repos/acme/app/pulls/7/reviews?per_page=100&page=2>; rel="next"`, r.Host))
			_, _ = io.WriteString(w, `[{"user":{"login":"bot-one[bot]","type":"Bot"}}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	hc := newTestGHHTTPClient(t, srv, nil)
	gh := GH{http: hc}

	// First RunView populates ETag v1; second gets 304 and serves cached body.
	r1, err := gh.RunView("acme/app", "555")
	if err != nil || r1.Status != "in_progress" || r1.Title != "v1" {
		t.Fatalf("first RunView = %+v, %v", r1, err)
	}
	r2, err := gh.RunView("acme/app", "555")
	if err != nil || r2.Status != "in_progress" || r2.Title != "v1" {
		t.Fatalf("cached RunView = %+v, %v", r2, err)
	}
	if run304Count.Load() != 1 {
		t.Fatalf("expected 1 304 hit, got %d", run304Count.Load())
	}

	// Version update invalidates old ETag and stores v2.
	runVersion.Store(2)
	r3, err := gh.RunView("acme/app", "555")
	if err != nil || r3.Status != "completed" || r3.Conclusion != "success" {
		t.Fatalf("updated RunView = %+v, %v", r3, err)
	}

	// 404 evicts cache entry and returns HTTP 404 error.
	runVersion.Store(3)
	if _, err := gh.RunView("acme/app", "555"); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("expected HTTP 404 error, got %v", err)
	}
	hc.mu.Lock()
	remainingRunETags := 0
	for k := range hc.etags {
		if strings.Contains(k, "/actions/runs/555") {
			remainingRunETags++
		}
	}
	hc.mu.Unlock()
	if remainingRunETags != 0 {
		t.Fatalf("expected 404 to evict cached ETag, still have %d", remainingRunETags)
	}

	// Multi-page REST reviews cache both pages and preserve Link nextURL on 304.
	mkPR := func() PR {
		return PR{
			URL: "https://github.com/acme/app/pull/7",
			Reviews: []Review{
				{Author: struct {
					Login string `json:"login"`
				}{Login: "bot-one"}},
				{Author: struct {
					Login string `json:"login"`
				}{Login: "bot-two"}},
				{Author: struct {
					Login string `json:"login"`
				}{Login: "human"}},
			},
		}
	}
	pr1 := mkPR()
	if err := gh.MarkBotReviews(&pr1); err != nil {
		t.Fatalf("first MarkBotReviews: %v", err)
	}
	pr2 := mkPR()
	if err := gh.MarkBotReviews(&pr2); err != nil {
		t.Fatalf("cached MarkBotReviews: %v", err)
	}
	if !pr2.Reviews[0].Bot || !pr2.Reviews[1].Bot || pr2.Reviews[2].Bot {
		t.Fatalf("cached MarkBotReviews mismatch: %+v", pr2.Reviews)
	}
	if reviewReqCount.Load() != 4 || review304Count.Load() != 2 {
		t.Fatalf("expected 4 paginated review requests with 2 304s, got req=%d 304=%d", reviewReqCount.Load(), review304Count.Load())
	}
}

func TestGHHTTP401TokenRefreshAndSingleflight(t *testing.T) {
	t.Parallel()
	var tokenFetches atomic.Int32
	var forceRefreshes atomic.Int32
	var reqCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		auth := r.Header.Get("Authorization")
		if auth == "Bearer expired-token-1" {
			http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
			return
		}
		if auth != "Bearer fresh-token-2" {
			http.Error(w, `{"message":"unexpected token"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"login":"refreshed-user"}`)
	}))
	defer srv.Close()

	hc := newTestGHHTTPClient(t, srv, func(_ context.Context, _ string, force bool) (string, error) {
		n := tokenFetches.Add(1)
		if force {
			forceRefreshes.Add(1)
			return "fresh-token-2", nil
		}
		if n == 1 {
			return "expired-token-1", nil
		}
		return "fresh-token-2", nil
	})
	gh := GH{http: hc}

	if login := gh.Login(); login != "refreshed-user" {
		t.Fatalf("Login after 401 refresh = %q, want refreshed-user", login)
	}
	if forceRefreshes.Load() != 1 || reqCount.Load() != 2 {
		t.Fatalf("expected 1 forced refresh and 2 HTTP requests, got refresh=%d req=%d", forceRefreshes.Load(), reqCount.Load())
	}

	// Singleflight check: concurrent cold callers share one token resolution.
	var coldCalls atomic.Int32
	gate := make(chan struct{})
	sfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"login":"concurrent-user"}`)
	}))
	defer sfSrv.Close()
	sfClient := newTestGHHTTPClient(t, sfSrv, func(_ context.Context, _ string, _ bool) (string, error) {
		coldCalls.Add(1)
		<-gate
		return "shared-token", nil
	})
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if login, err := sfClient.Login(context.Background(), ghDefaultHost); err != nil || login != "concurrent-user" {
				t.Errorf("concurrent Login = %q, %v", login, err)
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()
	if coldCalls.Load() != 1 {
		t.Fatalf("expected singleflight token fetch count 1, got %d", coldCalls.Load())
	}
}

func TestGHHTTPRateLimitHandling(t *testing.T) {
	t.Parallel()
	mode := "primary"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "primary":
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "1796000000")
			w.Header().Set("X-RateLimit-Resource", "core")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"API rate limit exceeded"}`)
		case "secondary":
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"message":"You have exceeded a secondary rate limit"}`)
		case "graphql":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":null,"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded for user"}]}`)
		}
	}))
	defer srv.Close()

	hc := newTestGHHTTPClient(t, srv, nil)
	gh := GH{http: hc}

	// Primary 403 rate limit
	_, err := gh.RunView("acme/app", "1")
	var rlErr *ghRateLimitError
	if !errors.As(err, &rlErr) || rlErr.StatusCode != 403 || rlErr.Secondary || rlErr.ResetAt.Unix() != 1796000000 {
		t.Fatalf("primary rate limit err = %T (%v)", err, err)
	}
	if snap, ok := hc.LastRateLimit(ghDefaultHost, "core"); !ok || snap.Remaining != 0 || snap.Limit != 5000 {
		t.Fatalf("LastRateLimit(core) = %+v, ok=%v", snap, ok)
	}

	// Secondary 429 rate limit with Retry-After
	mode = "secondary"
	_, err = gh.RunView("acme/app", "2")
	rlErr = nil
	if !errors.As(err, &rlErr) || rlErr.StatusCode != 429 || !rlErr.Secondary || rlErr.RetryAfter != 45*time.Second {
		t.Fatalf("secondary rate limit err = %T (%v)", err, err)
	}

	// GraphQL RATE_LIMITED with empty data
	mode = "graphql"
	_, err = gh.RateLimit()
	rlErr = nil
	if !errors.As(err, &rlErr) || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("graphql rate limit err = %T (%v)", err, err)
	}
}

func TestGHHTTPZeroTokenLeakage(t *testing.T) {
	t.Parallel()
	for _, secret := range []string{"ghp_SuperSecretTokenValue9876543210XYZ", "opaque-custom-secret-value-9876"} {
		t.Run(secret[:10], func(t *testing.T) {
			status := http.StatusInternalServerError

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				if r.URL.Path == "/graphql" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"errors":[{"message":"failed with auth %s and raw %s"}]}`, auth, secret)
					return
				}
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, `{"message":"echoed %s and %s"}`, auth, secret)
			}))
			defer srv.Close()

			hc := newTestGHHTTPClient(t, srv, func(_ context.Context, _ string, _ bool) (string, error) {
				return secret, nil
			})
			gh := GH{http: hc}

			checkClean := func(label string, err error) {
				t.Helper()
				if err == nil {
					t.Fatalf("%s: expected error, got nil", label)
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("%s: token leaked into error: %s", label, err.Error())
				}
				if !strings.Contains(err.Error(), "[REDACTED]") {
					t.Fatalf("%s: expected [REDACTED] marker in error: %s", label, err.Error())
				}
			}

			status = http.StatusInternalServerError
			_, err := gh.RunView("acme/app", "1")
			checkClean("REST 500", err)

			status = http.StatusUnauthorized
			_, err = gh.RunView("acme/app", "2")
			checkClean("REST 401", err)

			status = http.StatusTooManyRequests
			_, err = gh.RunView("acme/app", "3")
			checkClean("REST 429", err)

			_, err = gh.RateLimit()
			checkClean("GraphQL error", err)
		})
	}
}

func TestGHHTTPBatchingPartialFallbackAndTickerParallelPolling(t *testing.T) {
	t.Parallel()
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var batchMineCalls atomic.Int32
	var singleMineCalls atomic.Int32
	var batchViewCalls atomic.Int32
	var singleViewCalls atomic.Int32
	var restReviewCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		if r.URL.Path == "/user" {
			_, _ = io.WriteString(w, `{"login":"alice"}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/reviews") {
			restReviewCalls.Add(1)
			_, _ = io.WriteString(w, `[]`)
			return
		}
		if r.URL.Path != "/graphql" {
			http.NotFound(w, r)
			return
		}

		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(req.Query, "r0: search("):
			batchMineCalls.Add(1)
			// Simulate HTTP 504 on chunk containing repo-09 to prove per-repo fallback.
			if strings.Contains(req.Query, "repo:acme/repo-09") {
				w.WriteHeader(http.StatusGatewayTimeout)
				_, _ = io.WriteString(w, "504 Gateway Timeout")
				return
			}
			// Simulate partial alias error on repo-05 while siblings succeed.
			data := map[string]any{}
			var gqlErrs []map[string]any
			for i := range ghMineBatch {
				alias := fmt.Sprintf("r%d", i)
				idx := strings.Index(req.Query, alias+": search(")
				if idx < 0 {
					continue
				}
				segment := req.Query[idx:]
				if end := strings.Index(segment, "}"); end > 0 {
					segment = segment[:end]
				}
				var repoName string
				for n := range 10 {
					cand := fmt.Sprintf("repo-%02d", n)
					if strings.Contains(segment, "acme/"+cand) {
						repoName = cand
						break
					}
				}
				if repoName == "repo-05" {
					data[alias] = nil
					gqlErrs = append(gqlErrs, map[string]any{"path": []any{alias}, "message": "temporary alias error"})
					continue
				}
				num := 100
				_, _ = fmt.Sscanf(repoName, "repo-%d", &num)
				data[alias] = map[string]any{
					"nodes": []map[string]any{{
						"number":      num + 1,
						"title":       "PR for " + repoName,
						"url":         fmt.Sprintf("https://github.com/acme/%s/pull/%d", repoName, num+1),
						"headRefName": fmt.Sprintf("topic/task-%02d-work", num),
						"state":       "OPEN",
						"isDraft":     false,
						"headRefOid":  fmt.Sprintf("sha-%02d", num),
					}},
				}
			}
			resp := map[string]any{"data": data}
			if len(gqlErrs) > 0 {
				resp["errors"] = gqlErrs
			}
			_ = json.NewEncoder(w).Encode(resp)

		case strings.Contains(req.Query, "search(type: ISSUE, query: $q"):
			singleMineCalls.Add(1)
			sq, _ := req.Variables["q"].(string)
			if strings.Contains(sq, "acme/repo-09") {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"message":"repo-09 down"}`)
				return
			}
			var num int
			var repoName string
			for n := range 10 {
				cand := fmt.Sprintf("repo-%02d", n)
				if strings.Contains(sq, "acme/"+cand) {
					num = n
					repoName = cand
					break
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"search": map[string]any{
						"nodes": []map[string]any{{
							"number":      num + 1,
							"title":       "PR for " + repoName,
							"url":         fmt.Sprintf("https://github.com/acme/%s/pull/%d", repoName, num+1),
							"headRefName": fmt.Sprintf("topic/task-%02d-work", num),
							"state":       "OPEN",
							"isDraft":     false,
							"headRefOid":  fmt.Sprintf("sha-%02d", num),
						}},
					},
				},
			})

		case strings.Contains(req.Query, "p0: repository") && strings.Contains(req.Query, "statusCheckRollup"):
			batchViewCalls.Add(1)
			data := map[string]any{}
			for i := range ghViewDetailBatch {
				alias := fmt.Sprintf("p%d", i)
				idx := strings.Index(req.Query, alias+": repository(")
				if idx < 0 {
					continue
				}
				segment := req.Query[idx:]
				if end := strings.Index(segment, "reviews("); end > 0 {
					segment = segment[:end]
				}
				for n := range 10 {
					cand := fmt.Sprintf("repo-%02d", n)
					if strings.Contains(segment, fmt.Sprintf("%q", cand)) {
						data[alias] = map[string]any{
							"pullRequest": map[string]any{
								"number":           n + 1,
								"title":            "PR for " + cand,
								"url":              fmt.Sprintf("https://github.com/acme/%s/pull/%d", cand, n+1),
								"headRefName":      fmt.Sprintf("topic/task-%02d-work", n),
								"state":            "OPEN",
								"isDraft":          false,
								"headRefOid":       fmt.Sprintf("sha-%02d", n),
								"reviewDecision":   "REVIEW_REQUIRED",
								"mergeStateStatus": "BLOCKED",
								"mergeable":        "MERGEABLE",
								"reviews": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
									"nodes": []map[string]any{{
										"author":      map[string]any{"__typename": "Bot", "login": "code-bot"},
										"state":       "COMMENTED",
										"submittedAt": "2026-11-29T10:00:00Z",
										"commit":      map[string]any{"oid": fmt.Sprintf("sha-%02d", n)},
									}},
								},
								"commits": map[string]any{"nodes": []map[string]any{{
									"commit": map[string]any{"statusCheckRollup": map[string]any{"contexts": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
										"nodes": []map[string]any{{
											"__typename": "CheckRun",
											"name":       "ci",
											"status":     "COMPLETED",
											"conclusion": "SUCCESS",
										}},
									}}},
								}}},
							},
						}
						break
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})

		case strings.Contains(req.Query, "statusCheckRollup"):
			singleViewCalls.Add(1)
			name, _ := req.Variables["name"].(string)
			numFloat, _ := req.Variables["number"].(float64)
			num := int(numFloat)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"number":           num,
							"title":            "PR for " + name,
							"url":              fmt.Sprintf("https://github.com/acme/%s/pull/%d", name, num),
							"headRefName":      fmt.Sprintf("topic/task-%02d-work", num-1),
							"state":            "OPEN",
							"isDraft":          false,
							"headRefOid":       fmt.Sprintf("sha-%02d", num-1),
							"reviewDecision":   "REVIEW_REQUIRED",
							"mergeStateStatus": "BLOCKED",
							"mergeable":        "MERGEABLE",
							"reviews":          map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							"commits": map[string]any{"nodes": []map[string]any{{
								"commit": map[string]any{"statusCheckRollup": map[string]any{"contexts": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": false},
									"nodes":    []map[string]any{{"__typename": "CheckRun", "name": "ci", "status": "COMPLETED", "conclusion": "SUCCESS"}},
								}}},
							}}},
						},
					},
				},
			})

		case strings.Contains(req.Query, "viewer { login }"):
			// Gates query for review-required candidates
			data := map[string]any{"viewer": map[string]any{"login": "alice"}}
			for i := range 10 {
				alias := fmt.Sprintf("p%d", i)
				idx := strings.Index(req.Query, alias+": repository(")
				if idx < 0 {
					continue
				}
				segment := req.Query[idx:]
				if end := strings.Index(segment, "reviews("); end > 0 {
					segment = segment[:end]
				}
				for n := range 10 {
					cand := fmt.Sprintf("repo-%02d", n)
					if strings.Contains(segment, fmt.Sprintf("%q", cand)) {
						data[alias] = map[string]any{
							"pullRequest": map[string]any{
								"headRefOid":    fmt.Sprintf("sha-%02d", n),
								"author":        map[string]any{"login": "alice"},
								"reviews":       map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"reviewThreads": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							},
						}
						break
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}
	}))
	defer srv.Close()

	cfg := defaultConfig()
	cfg.BranchPrefix = "topic/"
	cfg.Repos = map[string]string{}
	var ghRepos []string
	var active []Bead
	for n := range 10 {
		name := fmt.Sprintf("repo-%02d", n)
		dir := initTestGitRepo(t, fmt.Sprintf("git@github.com:acme/%s.git", name))
		if n == 0 {
			cfg.Repo = dir
		}
		cfg.Repos[name] = dir
		ghRepos = append(ghRepos, dir)
		active = append(active, Bead{
			ID:     fmt.Sprintf("task-%02d", n),
			Title:  "Work " + name,
			Status: StatusInProgress,
			Labels: []string{"repo:" + name},
		})
	}

	hc := newTestGHHTTPClient(t, srv, nil)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	tk := Ticker{
		cfg: cfg,
		gh:  GH{repo: cfg.Repo, http: hc},
		log: log.New(io.Discard, "", 0),
		now: func() time.Time { return now },
	}
	st := TickerState{Threads: map[string]Snapshot{}, PRs: map[string]PR{}}

	tk.refreshPRsFor(&st, active, ghRepos)

	// repo-09 failed, while repo-00..repo-08 (including repo-05 via alias retry
	// and repo-08 via 504 chunk fallback) succeeded.
	if len(st.GHFailingIn) != 1 || st.GHFailingIn[0] != cfg.Repos["repo-09"] {
		t.Fatalf("GHFailingIn = %v, want only repo-09", st.GHFailingIn)
	}
	if len(st.PRs) != 9 {
		t.Fatalf("expected 9 detailed PRs, got %d", len(st.PRs))
	}
	for n := range 9 {
		id := fmt.Sprintf("task-%02d", n)
		pr, ok := st.PRs[id]
		if !ok || !pr.DetailsFresh || pr.Gate == nil {
			t.Fatalf("PR for %s missing fresh detail/gate: %+v", id, pr)
		}
		if len(pr.Reviews) > 0 && !pr.Reviews[0].Bot {
			t.Fatalf("PR for %s expected GraphQL bot flag on review: %+v", id, pr.Reviews)
		}
	}
	if restReviewCalls.Load() != 0 {
		t.Fatalf("expected 0 redundant REST MarkBotReviews calls, got %d", restReviewCalls.Load())
	}
	if batchMineCalls.Load() != 5 {
		t.Fatalf("expected 5 batched Mine queries for 10 repos (2*5), got %d", batchMineCalls.Load())
	}
	if singleMineCalls.Load() != 3 {
		t.Fatalf("expected 3 single-repo Mine fallbacks (repo-05 + chunk5's repo-08 & repo-09), got %d", singleMineCalls.Load())
	}
	if batchViewCalls.Load() != 2 || singleViewCalls.Load() != 0 {
		t.Fatalf("expected 2 batched View queries for 9 PRs (5+4), got batch=%d single=%d", batchViewCalls.Load(), singleViewCalls.Load())
	}
	if maxInFlight.Load() < 2 || maxInFlight.Load() > ghHTTPParallel {
		t.Fatalf("max concurrent requests = %d, want between 2 and %d", maxInFlight.Load(), ghHTTPParallel)
	}
}

func TestGHHTTPEnterpriseHostsAndRemoteParsing(t *testing.T) {
	c := newGHHTTPClient()
	if got := c.restBaseURL("github.com"); got != "https://api.github.com" {
		t.Fatalf("github.com REST = %q", got)
	}
	if got := c.graphqlURL("ssh.github.com"); got != "https://api.github.com/graphql" {
		t.Fatalf("ssh.github.com GraphQL = %q", got)
	}
	if got := c.restBaseURL("acme.ghe.com"); got != "https://api.acme.ghe.com" {
		t.Fatalf("ghe REST = %q", got)
	}
	if got := c.graphqlURL("acme.ghe.com"); got != "https://api.acme.ghe.com/graphql" {
		t.Fatalf("ghe GraphQL = %q", got)
	}
	if got := c.restBaseURL("git.example.internal"); got != "https://git.example.internal/api/v3" {
		t.Fatalf("ghes REST = %q", got)
	}
	if got := c.graphqlURL("git.example.internal"); got != "https://git.example.internal/api/graphql" {
		t.Fatalf("ghes GraphQL = %q", got)
	}

	// Remote parsing & gh-resolved preference
	cfgOut := strings.Join([]string{
		"remote.origin.url git@github.com:forkuser/app.git",
		"remote.upstream.url ssh://git@ssh.github.com:443/acme/app.git",
		"remote.upstream.gh-resolved base",
	}, "\n")
	ref, ok := selectGitHubRemote(cfgOut, "")
	if !ok || ref.Host != "github.com" || ref.Owner != "acme" || ref.Name != "app" {
		t.Fatalf("selectGitHubRemote = %+v, ok=%v", ref, ok)
	}

	// Enterprise PR URL parsing
	t.Setenv("GH_HOST", "git.example.internal")
	if pr, ok := parseGHPRURL("https://git.example.internal/team/service/pull/77", ""); !ok || pr.Host != "git.example.internal" || pr.Owner != "team" || pr.Name != "service" || pr.Number != 77 {
		t.Fatalf("parseGHPRURL enterprise = %+v, ok=%v", pr, ok)
	}
	if _, ok := parseGHPRURL("https://gitlab.com/team/service/pull/77", ""); ok {
		t.Fatal("parseGHPRURL must reject non-GitHub host gitlab.com")
	}

	// Env token precedence
	t.Setenv("GH_TOKEN", "gh-tok")
	t.Setenv("GITHUB_TOKEN", "github-tok")
	t.Setenv("GH_ENTERPRISE_TOKEN", "ghe-tok")
	t.Setenv("GITHUB_ENTERPRISE_TOKEN", "github-ghe-tok")
	if got := envGHToken("github.com"); got != "gh-tok" {
		t.Fatalf("envGHToken(github.com) = %q, want gh-tok", got)
	}
	if got := envGHToken("acme.ghe.com"); got != "ghe-tok" {
		t.Fatalf("envGHToken(acme.ghe.com) = %q, want ghe-tok", got)
	}
}

func TestGHTransportSelectionAndCLIFallback(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())

	t.Run("explicit cli env forces CLI fallback", func(t *testing.T) {
		t.Setenv(ghTransportEnv, "cli")
		t.Setenv("GH_TOKEN", "tok")
		if hc := (GH{}).httpClient(); hc != nil {
			t.Fatal("expected nil httpClient when QUARTERMASTER_GH_TRANSPORT=cli")
		}
	})

	t.Run("explicit http env forces HTTP transport", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\necho stub\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		t.Setenv(ghTransportEnv, "http")
		if hc := (GH{}).httpClient(); hc == nil {
			t.Fatal("expected non-nil httpClient when QUARTERMASTER_GH_TRANSPORT=http")
		}
	})

	t.Run("auto mode falls back to CLI when PATH has custom gh stub script", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\necho stub\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		t.Setenv(ghTransportEnv, "")
		t.Setenv("GH_TOKEN", "tok-present-in-host-env")
		if hc := (GH{}).httpClient(); hc != nil {
			t.Fatal("expected auto mode to fall back to CLI for custom gh stub script")
		}
	})

	t.Run("auto mode uses HTTP when gh is compiled binary behind quartermaster shim", func(t *testing.T) {
		shims, err := writeShims("/usr/local/bin/quartermaster")
		if err != nil {
			t.Fatal(err)
		}
		realDir := t.TempDir()
		// Minimal non-shebang binary placeholder (ELF magic bytes).
		if err := os.WriteFile(filepath.Join(realDir, "gh"), []byte("\x7fELFmock"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shims+string(os.PathListSeparator)+realDir)
		t.Setenv(ghTransportEnv, "")
		if hc := (GH{}).httpClient(); hc == nil {
			t.Fatal("expected auto mode to choose direct HTTP when real gh is compiled binary behind shim")
		}
	})
}

func TestRunsBackoffDedupAndOpenBeadRetention(t *testing.T) {
	t.Parallel()
	const base = "https://github.com/acme/app/actions/runs/"
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	t.Run("failed runs back off exponentially and reset on rerun", func(t *testing.T) {
		b := Bead{ID: "task-1", Notes: "Run: " + base + "100"}
		state := "failed"
		calls := 0
		view := func(repo, id string) (Run, error) {
			calls++
			if state == "failed" {
				return Run{ID: 100, Repo: repo, URL: base + id, Status: "completed", Conclusion: "failure", Workflow: "Deploy"}, nil
			}
			return Run{ID: 100, Repo: repo, URL: base + id, Status: "in_progress", Conclusion: "", Workflow: "Deploy"}, nil
		}

		// Initial discovery: polled once, scheduled next poll in +2m (PollCount=1).
		runs, bo := nextRunsAt(nil, nil, []Bead{b}, t0, view, func(string, ...any) {})
		if calls != 1 || len(runs[b.ID]) != 1 || runs[b.ID][0].PollCount != 1 || !runs[b.ID][0].NextPollAt.Equal(t0.Add(2*time.Minute)) {
			t.Fatalf("tick 0: calls=%d runs=%+v", calls, runs[b.ID])
		}

		// +1m: skipped (backoff active)
		runs, bo = nextRunsAt(runs, bo, []Bead{b}, t0.Add(time.Minute), view, func(string, ...any) {})
		if calls != 1 {
			t.Fatalf("+1m should skip failed run, calls=%d", calls)
		}

		// +2m: polled (still failed -> PollCount=2, +4m backoff -> t0+6m)
		runs, bo = nextRunsAt(runs, bo, []Bead{b}, t0.Add(2*time.Minute), view, func(string, ...any) {})
		if calls != 2 || runs[b.ID][0].PollCount != 2 || !runs[b.ID][0].NextPollAt.Equal(t0.Add(6*time.Minute)) {
			t.Fatalf("+2m: calls=%d runs=%+v", calls, runs[b.ID])
		}

		// +5m: skipped
		runs, bo = nextRunsAt(runs, bo, []Bead{b}, t0.Add(5*time.Minute), view, func(string, ...any) {})
		if calls != 2 {
			t.Fatalf("+5m should skip failed run, calls=%d", calls)
		}

		// +6m -> PollCount=3 (+8m -> t0+14m); +14m -> PollCount=4 (+15m cap -> t0+29m); +29m -> still capped at +15m
		runs, bo = nextRunsAt(runs, bo, []Bead{b}, t0.Add(6*time.Minute), view, func(string, ...any) {})
		if calls != 3 || !runs[b.ID][0].NextPollAt.Equal(t0.Add(14*time.Minute)) {
			t.Fatalf("+6m: calls=%d runs=%+v", calls, runs[b.ID])
		}
		runs, bo = nextRunsAt(runs, bo, []Bead{b}, t0.Add(14*time.Minute), view, func(string, ...any) {})
		if calls != 4 || !runs[b.ID][0].NextPollAt.Equal(t0.Add(29*time.Minute)) {
			t.Fatalf("+14m: calls=%d runs=%+v", calls, runs[b.ID])
		}
		runs, bo = nextRunsAt(runs, bo, []Bead{b}, t0.Add(29*time.Minute), view, func(string, ...any) {})
		if calls != 5 || !runs[b.ID][0].NextPollAt.Equal(t0.Add(44*time.Minute)) {
			t.Fatalf("+29m cap: calls=%d runs=%+v", calls, runs[b.ID])
		}

		// Rerun starts: detected at next due poll and resets backoff immediately.
		state = "in_progress"
		runs, bo = nextRunsAt(runs, bo, []Bead{b}, t0.Add(44*time.Minute), view, func(string, ...any) {})
		if calls != 6 || runs[b.ID][0].Status != "in_progress" || runs[b.ID][0].PollCount != 0 || !runs[b.ID][0].NextPollAt.IsZero() {
			t.Fatalf("rerun reset: calls=%d runs=%+v", calls, runs[b.ID])
		}
		// Subsequent tick polls in-progress run immediately again.
		runs, _ = nextRunsAt(runs, bo, []Bead{b}, t0.Add(45*time.Minute), view, func(string, ...any) {})
		if calls != 7 {
			t.Fatalf("in_progress run should poll every tick, calls=%d", calls)
		}
	})

	t.Run("erroring uncached runs back off, 410 marks gone, and shared URLs dedup", func(t *testing.T) {
		b1 := Bead{ID: "task-a", Notes: "Run: " + base + "200\nRun: " + base + "300"}
		b2 := Bead{ID: "task-b", Notes: "Run: " + base + "200"}
		var mu sync.Mutex
		counts := map[string]int{}
		errMode := true
		view := func(repo, id string) (Run, error) {
			mu.Lock()
			counts[id]++
			mu.Unlock()
			if id == "300" {
				return Run{}, errors.New("gh http GET: HTTP 410: Gone")
			}
			if errMode {
				return Run{}, errors.New("gh http GET: HTTP 500: Internal Server Error")
			}
			return Run{ID: 200, Repo: repo, URL: base + id, Status: "completed", Conclusion: "success"}, nil
		}

		runs, bo := nextRunsAt(nil, nil, []Bead{b1, b2}, t0, view, func(string, ...any) {})
		if counts["200"] != 1 {
			t.Fatalf("shared run 200 should be deduplicated to 1 call, got %d", counts["200"])
		}
		if len(runs["task-a"]) != 1 || runs["task-a"][0].Conclusion != runGone {
			t.Fatalf("HTTP 410 run 300 should be marked gone, got %+v", runs["task-a"])
		}
		if len(bo) != 1 || bo[runBackoffKey("acme/app", "200")].PollCount != 1 {
			t.Fatalf("expected backoff entry for erroring run 200, got %+v", bo)
		}

		// +1m: run 200 is backed off, run 300 is gone -> 0 API calls.
		runs, bo = nextRunsAt(runs, bo, []Bead{b1, b2}, t0.Add(time.Minute), view, func(string, ...any) {})
		if counts["200"] != 1 || counts["300"] != 1 {
			t.Fatalf("+1m expected 0 new calls, got counts=%+v", counts)
		}

		// +2m: run 200 succeeds and clears backoff for both beads.
		errMode = false
		runs, bo = nextRunsAt(runs, bo, []Bead{b1, b2}, t0.Add(2*time.Minute), view, func(string, ...any) {})
		if counts["200"] != 2 || len(bo) != 0 {
			t.Fatalf("+2m recovery: counts=%+v bo=%+v", counts, bo)
		}
		if len(runs["task-b"]) != 1 || runs["task-b"][0].Conclusion != "success" {
			t.Fatalf("task-b should receive deduplicated run 200 result, got %+v", runs["task-b"])
		}
	})

	t.Run("refreshRunsFor preserves open-bead gone runs while non-closed and prunes closed beads", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		}))
		defer srv.Close()

		hc := newTestGHHTTPClient(t, srv, nil)
		tk := Ticker{
			gh:  GH{http: hc},
			log: log.New(io.Discard, "", 0),
			now: func() time.Time { return t0 },
		}
		openBead := Bead{ID: "task-open", Status: StatusOpen, Notes: "Run: " + base + "777"}
		activeBead := Bead{ID: "task-active", Status: StatusInProgress, Notes: "Run: " + base + "888"}
		st := TickerState{
			Runs: map[string][]Run{
				openBead.ID: {{ID: 777, Repo: "acme/app", URL: base + "777", Status: "completed", Conclusion: runGone}},
				"closed-1":  {{ID: 999, Repo: "acme/app", URL: base + "999", Status: "completed", Conclusion: runGone}},
			},
			RunBackoff: map[string]RunBackoff{
				runBackoffKey("acme/app", "888"): {PollCount: 1, NextPollAt: t0.Add(-time.Minute)},
			},
		}

		tk.refreshRunsFor(&st, []Bead{activeBead}, []Bead{openBead, activeBead})

		if _, ok := st.Runs[openBead.ID]; !ok {
			t.Fatal("open bead's gone run must be preserved across refreshRunsFor")
		}
		if _, ok := st.Runs["closed-1"]; ok {
			t.Fatal("closed bead's run should be pruned from st.Runs")
		}
		if got := st.Runs[activeBead.ID]; len(got) != 1 || got[0].Conclusion != runGone {
			t.Fatalf("active bead 404 run should be recorded gone, got %+v", got)
		}
		if len(st.RunBackoff) != 0 {
			t.Fatalf("expected active bead's recovered/gone run backoff to clear, got %+v", st.RunBackoff)
		}
		if !slices.Equal([]string{st.Runs[openBead.ID][0].Conclusion}, []string{runGone}) {
			t.Fatalf("unexpected open bead run state: %+v", st.Runs[openBead.ID])
		}
	})
}
