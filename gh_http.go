package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	ghTransportEnv     = "QUARTERMASTER_GH_TRANSPORT"
	ghDefaultHost      = "github.com"
	ghHTTPTimeout      = 30 * time.Second
	ghTokenTimeout     = 10 * time.Second
	ghMaxResponseBytes = 16 * 1024 * 1024
	ghMaxETagEntries   = 512
	ghRepoCacheTTL     = 5 * time.Minute
	ghMineBatch        = 2
	ghViewDetailBatch  = 5
	ghHTTPParallel     = 10
	ghMaxDetailPages   = 20
	ghMaxRESTPages     = 20
	ghDefaultRetryWait = 250 * time.Millisecond
)

// GHRateLimit captures GitHub's GraphQL or REST rate-limit bucket state.
type GHRateLimit struct {
	Limit     int       `json:"limit"`
	Cost      int       `json:"cost,omitempty"`
	Remaining int       `json:"remaining"`
	ResetAt   time.Time `json:"resetAt"`
}

// ghRepoRef identifies a GitHub repository on a specific host.
type ghRepoRef struct {
	Host  string
	Owner string
	Name  string
}

func (r ghRepoRef) FullName() string {
	return r.Owner + "/" + r.Name
}

// ghPRRef identifies a pull request parsed from its web URL.
type ghPRRef struct {
	Host      string
	Owner     string
	Name      string
	Number    int
	NumberStr string
}

// ghHTTPError represents a non-2xx GitHub HTTP response. Error() always includes
// "HTTP <status>" so callers such as runs.go (HTTP 404 detection) stay aligned
// with gh CLI error matching.
type ghHTTPError struct {
	Method     string
	Path       string
	StatusCode int
	Message    string
}

func (e *ghHTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("gh http %s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("gh http %s %s: HTTP %d", e.Method, e.Path, e.StatusCode)
}

// ghRateLimitError represents a GitHub primary or secondary rate-limit response
// (HTTP 403/429 or GraphQL RATE_LIMITED).
type ghRateLimitError struct {
	StatusCode int
	Message    string
	ResetAt    time.Time
	RetryAfter time.Duration
	Secondary  bool
}

func (e *ghRateLimitError) Error() string {
	kind := "rate limit exceeded"
	if e.Secondary {
		kind = "secondary rate limit exceeded"
	}
	var extra []string
	if e.RetryAfter > 0 {
		extra = append(extra, "retry after "+e.RetryAfter.Round(time.Second).String())
	}
	if !e.ResetAt.IsZero() {
		extra = append(extra, "resets "+e.ResetAt.UTC().Format(time.RFC3339))
	}
	if e.Message != "" {
		extra = append(extra, e.Message)
	}
	status := ""
	if e.StatusCode > 0 {
		status = fmt.Sprintf("HTTP %d: ", e.StatusCode)
	}
	if len(extra) == 0 {
		return fmt.Sprintf("gh http: %s%s", status, kind)
	}
	return fmt.Sprintf("gh http: %s%s (%s)", status, kind, strings.Join(extra, "; "))
}

type ghETagEntry struct {
	etag     string
	body     []byte
	nextURL  string
	lastUsed time.Time
}

type ghTokenCall struct {
	done  chan struct{}
	token string
	err   error
}

type ghCachedRepo struct {
	ref ghRepoRef
	at  time.Time
}

// ghHTTPClient is a zero-dependency Go net/http HTTP/2 client for GitHub's
// GraphQL and REST APIs with token caching/401 refresh, conditional ETag
// caching, and passive rate-limit tracking.
type ghHTTPClient struct {
	client             *http.Client
	restBaseOverride   string
	graphqlURLOverride string
	allowedHost        string
	tokenSource        func(ctx context.Context, host string, forceRefresh bool) (string, error)
	now                func() time.Time
	retryDelay         time.Duration

	mu            sync.Mutex
	tokens        map[string]string
	tokenFetching map[string]*ghTokenCall
	etags         map[string]*ghETagEntry
	rateLimits    map[string]GHRateLimit
	repos         map[string]ghCachedRepo
}

func newGHHTTPClient() *ghHTTPClient {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		MaxConnsPerHost:       16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 25 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   ghHTTPTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			// Never forward credentials across hosts on redirect.
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
	return &ghHTTPClient{
		client:        client,
		retryDelay:    ghDefaultRetryWait,
		tokens:        map[string]string{},
		tokenFetching: map[string]*ghTokenCall{},
		etags:         map[string]*ghETagEntry{},
		rateLimits:    map[string]GHRateLimit{},
		repos:         map[string]ghCachedRepo{},
	}
}

var (
	sharedGHHTTPOnce sync.Once
	sharedGHHTTP     *ghHTTPClient
)

func defaultGHHTTPClient() *ghHTTPClient {
	sharedGHHTTPOnce.Do(func() {
		sharedGHHTTP = newGHHTTPClient()
	})
	return sharedGHHTTP
}

func (c *ghHTTPClient) clock() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

// httpClient selects the direct HTTP/2 client when appropriate, returning nil
// to fall back to the gh CLI (for example when QUARTERMASTER_GH_TRANSPORT=cli
// or when PATH points to a custom non-shim test stub script).
func (g GH) httpClient() *ghHTTPClient {
	if g.http != nil {
		return g.http
	}
	mode := strings.ToLower(strings.TrimSpace(os.Getenv(ghTransportEnv)))
	switch mode {
	case "cli":
		return nil
	case "http":
		return defaultGHHTTPClient()
	}
	if bin, err := realBinary("gh"); err == nil {
		if isCustomGHStubFile(bin) {
			return nil
		}
		return defaultGHHTTPClient()
	}
	// No gh binary on PATH: allow direct HTTP when an explicit token env is set.
	if hasGHTokenEnv() {
		return defaultGHHTTPClient()
	}
	return nil
}

func hasGHTokenEnv() bool {
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

// isCustomGHStubFile reports whether bin is a shell/script test stub rather
// than a compiled gh binary or a standard version-manager wrapper.
func isCustomGHStubFile(bin string) bool {
	f, err := os.Open(bin)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, _ := io.ReadFull(f, buf)
	head := buf[:n]
	if !bytes.HasPrefix(head, []byte("#!")) {
		return false
	}
	// Quartermaster's own shim is already skipped by realBinary, and common
	// version-manager shims (asdf, mise) wrap the real compiled gh binary.
	if bytes.Contains(head, []byte(shimMarker)) {
		return false
	}
	if bytes.Contains(head, []byte("asdf exec")) || bytes.Contains(head, []byte("mise exec")) {
		return false
	}
	return true
}

func normalizeGHHost(host string) string {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" || h == "ssh.github.com" {
		return ghDefaultHost
	}
	return h
}

func isAllowedGitHubHost(host, extraHost string) bool {
	h := normalizeGHHost(host)
	if h == ghDefaultHost || (len(h) > len(".ghe.com") && strings.HasSuffix(h, ".ghe.com")) {
		return true
	}
	if envHost := strings.TrimSpace(os.Getenv("GH_HOST")); envHost != "" && strings.EqualFold(h, normalizeGHHost(envHost)) {
		return true
	}
	if extraHost != "" && strings.EqualFold(h, normalizeGHHost(extraHost)) {
		return true
	}
	return false
}

func (g GH) defaultHost() string {
	if g.http != nil && g.http.allowedHost != "" {
		return normalizeGHHost(g.http.allowedHost)
	}
	if h := strings.TrimSpace(os.Getenv("GH_HOST")); h != "" {
		return normalizeGHHost(h)
	}
	if g.repo != "" {
		if hc := g.httpClient(); hc != nil {
			if ref, err := hc.resolveRepo(g.repo); err == nil && ref.Host != "" {
				return ref.Host
			}
		}
	}
	return ghDefaultHost
}

func (c *ghHTTPClient) restBaseURL(host string) string {
	if c.restBaseOverride != "" {
		return strings.TrimRight(c.restBaseOverride, "/")
	}
	h := normalizeGHHost(host)
	if h == ghDefaultHost {
		return "https://api.github.com"
	}
	if strings.HasSuffix(h, ".ghe.com") {
		return "https://api." + h
	}
	return "https://" + h + "/api/v3"
}

func (c *ghHTTPClient) graphqlURL(host string) string {
	if c.graphqlURLOverride != "" {
		return c.graphqlURLOverride
	}
	h := normalizeGHHost(host)
	if h == ghDefaultHost {
		return "https://api.github.com/graphql"
	}
	if strings.HasSuffix(h, ".ghe.com") {
		return "https://api." + h + "/graphql"
	}
	return "https://" + h + "/api/graphql"
}

var (
	ghOwnerNameRE = regexp.MustCompile(`^[\w.-]+$`)
	ghPRPathRE    = regexp.MustCompile(`^/([\w.-]+)/([\w.-]+)/pull/([1-9][0-9]*)(?:/.*)?$`)
	ghTokenRE     = regexp.MustCompile(`(?i)\b(?:gh[pousr]_[A-Za-z0-9_]{10,}|github_pat_[A-Za-z0-9_]{10,})\b`)
	ghBearerRE    = regexp.MustCompile(`(?i)\b(Bearer|token)\s+[A-Za-z0-9._\-]{8,}`)
)

func sanitizeGHText(s, secret string) string {
	if s == "" {
		return ""
	}
	if secret != "" {
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	s = ghTokenRE.ReplaceAllString(s, "[REDACTED]")
	s = ghBearerRE.ReplaceAllString(s, "$1 [REDACTED]")
	return s
}

func sanitizeGHError(err error, secret string) error {
	if err == nil {
		return nil
	}
	var he *ghHTTPError
	if errors.As(err, &he) {
		cp := *he
		cp.Message = sanitizeGHText(cp.Message, secret)
		return &cp
	}
	var rl *ghRateLimitError
	if errors.As(err, &rl) {
		cp := *rl
		cp.Message = sanitizeGHText(cp.Message, secret)
		return &cp
	}
	orig := err.Error()
	clean := sanitizeGHText(orig, secret)
	if clean == orig {
		return err
	}
	return errors.New(clean)
}

// parseGHPRURL extracts host, owner, repo, and number from a GitHub pull request
// URL (github.com, *.ghe.com, or configured enterprise host).
func parseGHPRURL(raw, extraHost string) (ghPRRef, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ghPRRef{}, false
	}
	host := normalizeGHHost(u.Hostname())
	if !isAllowedGitHubHost(host, extraHost) {
		return ghPRRef{}, false
	}
	m := ghPRPathRE.FindStringSubmatch(u.Path)
	if m == nil {
		return ghPRRef{}, false
	}
	num, err := strconv.Atoi(m[3])
	if err != nil || num <= 0 {
		return ghPRRef{}, false
	}
	return ghPRRef{
		Host:      host,
		Owner:     m[1],
		Name:      m[2],
		Number:    num,
		NumberStr: m[3],
	}, true
}

// parseGitHubRemoteURL extracts host, owner, and repo name from a git remote
// URL (SSH SCP-like or ssh/https/http URL).
func parseGitHubRemoteURL(raw, extraHost string) (ghRepoRef, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ghRepoRef{}, false
	}
	var host, repoPath string
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return ghRepoRef{}, false
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https", "ssh", "git":
			host = u.Hostname()
			repoPath = strings.TrimPrefix(u.Path, "/")
		default:
			return ghRepoRef{}, false
		}
	} else {
		colon := strings.IndexByte(s, ':')
		if colon <= 0 || colon == len(s)-1 {
			return ghRepoRef{}, false
		}
		left := s[:colon]
		if strings.ContainsAny(left, `/\`) {
			return ghRepoRef{}, false
		}
		if at := strings.LastIndexByte(left, '@'); at >= 0 {
			left = left[at+1:]
		}
		host = left
		repoPath = strings.TrimPrefix(s[colon+1:], "/")
	}
	host = normalizeGHHost(host)
	if !isAllowedGitHubHost(host, extraHost) {
		return ghRepoRef{}, false
	}
	repoPath = strings.TrimSuffix(strings.TrimSuffix(repoPath, "/"), ".git")
	owner, name, ok := strings.Cut(repoPath, "/")
	if !ok || strings.Contains(name, "/") || !ghOwnerNameRE.MatchString(owner) || !ghOwnerNameRE.MatchString(name) {
		return ghRepoRef{}, false
	}
	return ghRepoRef{Host: host, Owner: owner, Name: name}, true
}

func parseRepoSpec(spec, defaultHost string) (ghRepoRef, bool) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return ghRepoRef{}, false
	}
	parts := strings.Split(s, "/")
	switch len(parts) {
	case 2:
		if !ghOwnerNameRE.MatchString(parts[0]) || !ghOwnerNameRE.MatchString(parts[1]) {
			return ghRepoRef{}, false
		}
		return ghRepoRef{Host: normalizeGHHost(defaultHost), Owner: parts[0], Name: parts[1]}, true
	case 3:
		host := normalizeGHHost(parts[0])
		if !ghOwnerNameRE.MatchString(parts[1]) || !ghOwnerNameRE.MatchString(parts[2]) {
			return ghRepoRef{}, false
		}
		return ghRepoRef{Host: host, Owner: parts[1], Name: parts[2]}, true
	default:
		return ghRepoRef{}, false
	}
}

// resolveRepo resolves a local repository directory to its GitHub host and
// owner/name, caching results for ghRepoCacheTTL.
func (c *ghHTTPClient) resolveRepo(dir string) (ghRepoRef, error) {
	if envRepo := strings.TrimSpace(os.Getenv("GH_REPO")); envRepo != "" {
		host := cmp.Or(strings.TrimSpace(os.Getenv("GH_HOST")), c.allowedHost, ghDefaultHost)
		if ref, ok := parseRepoSpec(envRepo, host); ok {
			return ref, nil
		}
	}
	key := "."
	if strings.TrimSpace(dir) != "" {
		key = filepath.Clean(expandHome(dir))
	}
	now := c.clock()
	c.mu.Lock()
	if cached, ok := c.repos[key]; ok && now.Sub(cached.at) < ghRepoCacheTTL {
		c.mu.Unlock()
		return cached.ref, nil
	}
	c.mu.Unlock()

	out, err := gitRun(key, "config", "--get-regexp", `^remote\.[^.]+\.(url|gh-resolved)$`)
	if err != nil {
		return ghRepoRef{}, fmt.Errorf("resolve GitHub remote in %s: %w", key, err)
	}
	ref, ok := selectGitHubRemote(out, c.allowedHost)
	if !ok {
		return ghRepoRef{}, fmt.Errorf("no GitHub remote configured in %s", key)
	}
	c.mu.Lock()
	c.repos[key] = ghCachedRepo{ref: ref, at: now}
	c.mu.Unlock()
	return ref, nil
}

// selectGitHubRemote picks the GitHub remote from `git config --get-regexp
// '^remote\.[^.]+\.(url|gh-resolved)$'` output, honoring gh-resolved first,
// then origin, then upstream, then the first sorted GitHub remote.
func selectGitHubRemote(configOut, extraHost string) (ghRepoRef, bool) {
	urls := map[string]string{}
	resolved := map[string]string{}
	for _, line := range strings.Split(configOut, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		rest, ok := strings.CutPrefix(k, "remote.")
		if !ok {
			continue
		}
		switch {
		case strings.HasSuffix(rest, ".url"):
			name := strings.TrimSuffix(rest, ".url")
			urls[name] = strings.TrimSpace(v)
		case strings.HasSuffix(rest, ".gh-resolved"):
			name := strings.TrimSuffix(rest, ".gh-resolved")
			resolved[name] = strings.TrimSpace(v)
		}
	}
	tryRemote := func(name string) (ghRepoRef, bool) {
		raw, ok := urls[name]
		if !ok {
			return ghRepoRef{}, false
		}
		ref, ok := parseGitHubRemoteURL(raw, extraHost)
		if !ok {
			return ghRepoRef{}, false
		}
		if res := resolved[name]; res != "" && res != "base" && strings.Contains(res, "/") {
			if override, ok := parseRepoSpec(res, ref.Host); ok {
				ref.Owner, ref.Name = override.Owner, override.Name
			}
		}
		return ref, true
	}
	var names []string
	for name := range urls {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if resolved[name] != "" {
			if ref, ok := tryRemote(name); ok {
				return ref, true
			}
		}
	}
	for _, preferred := range []string{"origin", "upstream"} {
		if ref, ok := tryRemote(preferred); ok {
			return ref, true
		}
	}
	for _, name := range names {
		if ref, ok := tryRemote(name); ok {
			return ref, true
		}
	}
	return ghRepoRef{}, false
}

func envGHToken(host string) string {
	h := normalizeGHHost(host)
	if h == ghDefaultHost {
		if t := strings.TrimSpace(os.Getenv("GH_TOKEN")); t != "" {
			return t
		}
		return strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	if t := strings.TrimSpace(os.Getenv("GH_ENTERPRISE_TOKEN")); t != "" {
		return t
	}
	return strings.TrimSpace(os.Getenv("GITHUB_ENTERPRISE_TOKEN"))
}

func fetchGHTokenCLI(ctx context.Context, host string) (string, error) {
	bin, err := realBinary("gh")
	if err != nil {
		return "", fmt.Errorf("resolve GitHub auth token: %w", err)
	}
	tctx, cancel := context.WithTimeout(ctx, ghTokenTimeout)
	defer cancel()
	args := []string{"auth", "token"}
	if h := normalizeGHHost(host); h != "" {
		args = append(args, "--hostname", h)
	}
	cmd := exec.CommandContext(tctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := sanitizeGHText(strings.TrimSpace(stderr.String()), "")
		return "", fmt.Errorf("gh auth token (%s): %v: %s", host, err, msg)
	}
	tok := strings.TrimSpace(stdout.String())
	if tok == "" {
		return "", fmt.Errorf("gh auth token (%s): empty token", host)
	}
	return tok, nil
}

// resolveToken resolves a bearer token for host using environment variables,
// then cached one-shot `gh auth token` (deduplicated across concurrent callers).
func (c *ghHTTPClient) resolveToken(ctx context.Context, host string, forceRefresh bool) (string, bool, error) {
	h := normalizeGHHost(host)
	if c.tokenSource != nil {
		c.mu.Lock()
		if !forceRefresh {
			if tok := c.tokens[h]; tok != "" {
				c.mu.Unlock()
				return tok, false, nil
			}
		}
		if call := c.tokenFetching[h]; call != nil {
			c.mu.Unlock()
			select {
			case <-call.done:
				return call.token, false, call.err
			case <-ctx.Done():
				return "", false, ctx.Err()
			}
		}
		call := &ghTokenCall{done: make(chan struct{})}
		c.tokenFetching[h] = call
		c.mu.Unlock()

		tok, err := c.tokenSource(ctx, h, forceRefresh)
		tok = strings.TrimSpace(tok)
		if err == nil && tok == "" {
			err = fmt.Errorf("github auth token for %s is empty", h)
		}
		c.mu.Lock()
		if err == nil {
			c.tokens[h] = tok
		}
		delete(c.tokenFetching, h)
		call.token, call.err = tok, err
		close(call.done)
		c.mu.Unlock()
		return tok, false, sanitizeGHError(err, tok)
	}

	if tok := envGHToken(h); tok != "" {
		return tok, true, nil
	}

	c.mu.Lock()
	if !forceRefresh {
		if tok := c.tokens[h]; tok != "" {
			c.mu.Unlock()
			return tok, false, nil
		}
	}
	if call := c.tokenFetching[h]; call != nil {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.token, false, call.err
		case <-ctx.Done():
			return "", false, ctx.Err()
		}
	}
	call := &ghTokenCall{done: make(chan struct{})}
	c.tokenFetching[h] = call
	c.mu.Unlock()

	tok, err := fetchGHTokenCLI(ctx, h)
	c.mu.Lock()
	if err == nil {
		c.tokens[h] = tok
	}
	delete(c.tokenFetching, h)
	call.token, call.err = tok, err
	close(call.done)
	c.mu.Unlock()
	return tok, false, sanitizeGHError(err, tok)
}

func (c *ghHTTPClient) invalidateToken(host, failedToken string) {
	h := normalizeGHHost(host)
	c.mu.Lock()
	if c.tokens[h] == failedToken {
		delete(c.tokens, h)
	}
	c.mu.Unlock()
}

func (c *ghHTTPClient) etagGet(key string) *ghETagEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.etags[key]
	if !ok {
		return nil
	}
	e.lastUsed = c.clock()
	cp := *e
	cp.body = append([]byte(nil), e.body...)
	return &cp
}

func (c *ghHTTPClient) etagSet(key, etag string, body []byte, nextURL string) {
	if etag == "" {
		return
	}
	now := c.clock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.etags) >= ghMaxETagEntries {
		if _, exists := c.etags[key]; !exists {
			var oldestKey string
			var oldestAt time.Time
			for k, v := range c.etags {
				if oldestKey == "" || v.lastUsed.Before(oldestAt) {
					oldestKey, oldestAt = k, v.lastUsed
				}
			}
			if oldestKey != "" {
				delete(c.etags, oldestKey)
			}
		}
	}
	c.etags[key] = &ghETagEntry{
		etag:     etag,
		body:     append([]byte(nil), body...),
		nextURL:  nextURL,
		lastUsed: now,
	}
}

func (c *ghHTTPClient) etagDelete(key string) {
	c.mu.Lock()
	delete(c.etags, key)
	c.mu.Unlock()
}

func (c *ghHTTPClient) recordRateLimitHeaders(host string, h http.Header) {
	remStr := strings.TrimSpace(h.Get("X-RateLimit-Remaining"))
	if remStr == "" {
		return
	}
	rem, err := strconv.Atoi(remStr)
	if err != nil {
		return
	}
	rl := GHRateLimit{Remaining: rem}
	if lim, err := strconv.Atoi(strings.TrimSpace(h.Get("X-RateLimit-Limit"))); err == nil {
		rl.Limit = lim
	}
	if resetUnix, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil && resetUnix > 0 {
		rl.ResetAt = time.Unix(resetUnix, 0).UTC()
	}
	res := strings.ToLower(strings.TrimSpace(h.Get("X-RateLimit-Resource")))
	if res == "" {
		res = "core"
	}
	c.mu.Lock()
	c.rateLimits[normalizeGHHost(host)+"/"+res] = rl
	c.mu.Unlock()
}

// LastRateLimit returns the most recently observed rate-limit bucket from
// GitHub HTTP response headers for (host, resource).
func (c *ghHTTPClient) LastRateLimit(host, resource string) (GHRateLimit, bool) {
	if resource == "" {
		resource = "core"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	rl, ok := c.rateLimits[normalizeGHHost(host)+"/"+strings.ToLower(resource)]
	return rl, ok
}

func parseLinkNext(header string) string {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		start := strings.IndexByte(part, '<')
		end := strings.IndexByte(part, '>')
		if start >= 0 && end > start+1 {
			return strings.TrimSpace(part[start+1 : end])
		}
	}
	return ""
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

func extractAPIErrorMessage(body []byte) string {
	var payload struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Message) != "" {
		return strings.TrimSpace(payload.Message)
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

func isRateLimitResponse(status int, h http.Header, msg string) (bool, bool) {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return false, false
	}
	low := strings.ToLower(msg)
	if strings.Contains(low, "secondary rate limit") || strings.Contains(low, "abuse detection") {
		return true, true
	}
	if status == http.StatusTooManyRequests {
		return true, strings.TrimSpace(h.Get("Retry-After")) != ""
	}
	if strings.TrimSpace(h.Get("Retry-After")) != "" {
		return true, true
	}
	if strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0" || strings.Contains(low, "rate limit") {
		return true, false
	}
	return false, false
}

func (c *ghHTTPClient) doRequest(ctx context.Context, host, method, rawURL string, reqBody []byte, contentType string, useETag bool) ([]byte, string, error) {
	h := normalizeGHHost(host)
	token, _, err := c.resolveToken(ctx, h, false)
	if err != nil {
		return nil, "", err
	}
	cacheKey := h + "|" + rawURL

	retriedAuth := false
	retriedTransient := false

	for {
		var cached *ghETagEntry
		if useETag && method == http.MethodGet {
			cached = c.etagGet(cacheKey)
		}

		var bodyReader io.Reader
		if len(reqBody) > 0 {
			bodyReader = bytes.NewReader(reqBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if err != nil {
			return nil, "", sanitizeGHError(err, token)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", toolName)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if cached != nil && cached.etag != "" {
			req.Header.Set("If-None-Match", cached.etag)
		}

		resp, err := c.client.Do(req)
		if err != nil {
			return nil, "", sanitizeGHError(fmt.Errorf("gh http %s %s: %w", method, redactedURLPath(rawURL), err), token)
		}

		c.recordRateLimitHeaders(h, resp.Header)

		if resp.StatusCode == http.StatusNotModified && cached != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
			resp.Body.Close()
			return cached.body, cached.nextURL, nil
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, ghMaxResponseBytes+1))
		resp.Body.Close()
		if readErr != nil {
			return nil, "", sanitizeGHError(fmt.Errorf("gh http %s %s: read body: %w", method, redactedURLPath(rawURL), readErr), token)
		}
		if len(body) > ghMaxResponseBytes {
			return nil, "", fmt.Errorf("gh http %s %s: response exceeded %d bytes", method, redactedURLPath(rawURL), ghMaxResponseBytes)
		}

		if resp.StatusCode == http.StatusUnauthorized && !retriedAuth {
			retriedAuth = true
			c.invalidateToken(h, token)
			newTok, _, refreshErr := c.resolveToken(ctx, h, true)
			if refreshErr == nil && newTok != "" && newTok != token {
				token = newTok
				continue
			}
		}

		if (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable) &&
			method == http.MethodGet && !retriedTransient {
			retriedTransient = true
			if c.retryDelay > 0 {
				timer := time.NewTimer(c.retryDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, "", sanitizeGHError(ctx.Err(), token)
				case <-timer.C:
				}
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
				c.etagDelete(cacheKey)
			}
			msg := sanitizeGHText(extractAPIErrorMessage(body), token)
			if isRL, secondary := isRateLimitResponse(resp.StatusCode, resp.Header, msg); isRL {
				rlErr := &ghRateLimitError{
					StatusCode: resp.StatusCode,
					Message:    msg,
					RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), c.clock()),
					Secondary:  secondary,
				}
				if resetUnix, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")), 10, 64); err == nil && resetUnix > 0 {
					rlErr.ResetAt = time.Unix(resetUnix, 0).UTC()
				}
				return nil, "", rlErr
			}
			return nil, "", &ghHTTPError{
				Method:     method,
				Path:       redactedURLPath(rawURL),
				StatusCode: resp.StatusCode,
				Message:    msg,
			}
		}

		nextURL := parseLinkNext(resp.Header.Get("Link"))
		if useETag && method == http.MethodGet {
			if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
				c.etagSet(cacheKey, etag, body, nextURL)
			}
		}
		return body, nextURL, nil
	}
}

func redactedURLPath(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return u.Path
}

func sameOriginURL(baseURL, nextURL string) bool {
	a, err1 := url.Parse(baseURL)
	b, err2 := url.Parse(nextURL)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func (c *ghHTTPClient) restGet(ctx context.Context, host, apiPath string) ([]byte, error) {
	fullURL := c.restBaseURL(host) + "/" + strings.TrimPrefix(apiPath, "/")
	body, _, err := c.doRequest(ctx, host, http.MethodGet, fullURL, nil, "", true)
	return body, err
}

func (c *ghHTTPClient) restGetPaginated(ctx context.Context, host, apiPath string) ([][]byte, error) {
	firstURL := c.restBaseURL(host) + "/" + strings.TrimPrefix(apiPath, "/")
	curURL := firstURL
	var pages [][]byte
	for page := 0; page < ghMaxRESTPages && curURL != ""; page++ {
		body, nextURL, err := c.doRequest(ctx, host, http.MethodGet, curURL, nil, "", true)
		if err != nil {
			return nil, err
		}
		pages = append(pages, body)
		if nextURL == "" {
			break
		}
		if !sameOriginURL(firstURL, nextURL) {
			return nil, fmt.Errorf("gh http: refused cross-origin pagination link")
		}
		curURL = nextURL
	}
	return pages, nil
}

func (c *ghHTTPClient) currentToken(host string) string {
	h := normalizeGHHost(host)
	c.mu.Lock()
	tok := c.tokens[h]
	c.mu.Unlock()
	if tok != "" {
		return tok
	}
	return envGHToken(h)
}

func (c *ghHTTPClient) sanitizeForHost(host, s string) string {
	return sanitizeGHText(s, c.currentToken(host))
}

// GraphQL executes a GitHub GraphQL query over HTTP/2 and preserves partial
// answers (returning body with nil error when resp.Data has at least one key,
// matching GH.graphql semantics).
func (c *ghHTTPClient) GraphQL(ctx context.Context, host, query string, variables map[string]any) ([]byte, error) {
	payload := map[string]any{"query": query}
	if len(variables) > 0 {
		payload["variables"] = variables
	}
	reqBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	body, _, err := c.doRequest(ctx, host, http.MethodPost, c.graphqlURL(host), reqBytes, "application/json", false)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("gh graphql: invalid JSON response: %w", err)
	}
	if len(resp.Errors) > 0 && len(resp.Data) == 0 {
		var msgs []string
		rateLimited := false
		for _, e := range resp.Errors {
			if strings.EqualFold(e.Type, "RATE_LIMITED") || strings.Contains(strings.ToLower(e.Message), "rate limit") {
				rateLimited = true
			}
			if e.Message != "" {
				msgs = append(msgs, e.Message)
			}
		}
		joined := c.sanitizeForHost(host, strings.Join(msgs, "; "))
		if rateLimited {
			return nil, &ghRateLimitError{Message: joined}
		}
		return nil, fmt.Errorf("gh graphql: %s", cmp.Or(joined, "unknown error"))
	}
	return body, nil
}

func (c *ghHTTPClient) Login(ctx context.Context, host string) (string, error) {
	body, err := c.restGet(ctx, host, "/user")
	if err != nil {
		return "", err
	}
	var u struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(body, &u); err != nil {
		return "", err
	}
	return strings.TrimSpace(u.Login), nil
}

func (c *ghHTTPClient) RateLimit(ctx context.Context, host string) (GHRateLimit, error) {
	body, err := c.GraphQL(ctx, host, "query { rateLimit { limit cost remaining resetAt } }", nil)
	if err != nil {
		return GHRateLimit{}, err
	}
	var resp struct {
		Data struct {
			RateLimit *GHRateLimit `json:"rateLimit"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return GHRateLimit{}, err
	}
	if resp.Data.RateLimit == nil {
		return GHRateLimit{}, fmt.Errorf("gh graphql rateLimit: missing data")
	}
	rl := *resp.Data.RateLimit
	c.mu.Lock()
	c.rateLimits[normalizeGHHost(host)+"/graphql"] = rl
	c.mu.Unlock()
	return rl, nil
}

func (c *ghHTTPClient) Mine(ctx context.Context, ref ghRepoRef) ([]PR, error) {
	searchQuery := fmt.Sprintf("repo:%s/%s is:pr author:@me sort:created-desc", ref.Owner, ref.Name)
	q := fmt.Sprintf("query($q: String!) { search(type: ISSUE, query: $q, first: 100) { nodes { ... on PullRequest { %s } } } }", lookupFields)
	body, err := c.GraphQL(ctx, ref.Host, q, map[string]any{"q": searchQuery})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Data struct {
			Search *struct {
				Nodes []PR `json:"nodes"`
			} `json:"search"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, err
	}
	if resp.Data.Search == nil {
		return nil, fmt.Errorf("gh mine %s: missing search data", ref.FullName())
	}
	out := make([]PR, 0, len(resp.Data.Search.Nodes))
	for _, pr := range resp.Data.Search.Nodes {
		if pr.Number != 0 || pr.URL != "" {
			out = append(out, pr)
		}
	}
	return out, nil
}

// MineBatch queries multiple repositories' authored PRs in batched GraphQL
// search queries (up to ghMineBatch repos per request), running chunks
// concurrently up to ghParallel over HTTP/2 and falling back to single-repo
// queries for any chunk or alias that errors.
func (c *ghHTTPClient) MineBatch(ctx context.Context, repos map[string]ghRepoRef) (map[string][]PR, map[string]error) {
	type repoItem struct {
		path string
		ref  ghRepoRef
	}
	byHost := map[string][]repoItem{}
	paths := make([]string, 0, len(repos))
	for p := range repos {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		ref := repos[p]
		byHost[ref.Host] = append(byHost[ref.Host], repoItem{path: p, ref: ref})
	}

	type chunk struct {
		host  string
		items []repoItem
	}
	var chunks []chunk
	for _, host := range sortedKeys(byHost) {
		for part := range slices.Chunk(byHost[host], ghMineBatch) {
			chunks = append(chunks, chunk{host: host, items: part})
		}
	}

	var mu sync.Mutex
	got := make(map[string][]PR, len(repos))
	errs := map[string]error{}

	eachLimit(len(chunks), ghHTTPParallel, func(i int) {
		ch := chunks[i]
		if len(ch.items) == 1 {
			prs, err := c.Mine(ctx, ch.items[0].ref)
			mu.Lock()
			if err != nil {
				errs[ch.items[0].path] = err
			} else {
				got[ch.items[0].path] = prs
			}
			mu.Unlock()
			return
		}
		var q strings.Builder
		aliasPath := make(map[string]string, len(ch.items))
		aliasItem := make(map[string]repoItem, len(ch.items))
		for j, it := range ch.items {
			a := fmt.Sprintf("r%d", j)
			aliasPath[a] = it.path
			aliasItem[a] = it
			sq := fmt.Sprintf("repo:%s/%s is:pr author:@me sort:created-desc", it.ref.Owner, it.ref.Name)
			fmt.Fprintf(&q, `%s: search(type: ISSUE, query: %q, first: 100) { nodes { ... on PullRequest { %s } } } `, a, sq, lookupFields)
		}
		body, err := c.GraphQL(ctx, ch.host, "{ "+q.String()+"}", nil)
		var retry []repoItem
		if err != nil {
			retry = ch.items
		} else {
			parsed, failedAliases, parseErr := parseMineBatch(body, aliasPath)
			if parseErr != nil {
				retry = ch.items
			} else {
				mu.Lock()
				for p, prs := range parsed {
					got[p] = prs
				}
				mu.Unlock()
				for _, a := range failedAliases {
					retry = append(retry, aliasItem[a])
				}
			}
		}
		if len(retry) > 0 {
			eachLimit(len(retry), min(len(retry), ghParallel), func(k int) {
				it := retry[k]
				prs, singleErr := c.Mine(ctx, it.ref)
				mu.Lock()
				if singleErr != nil {
					errs[it.path] = singleErr
				} else {
					got[it.path] = prs
				}
				mu.Unlock()
			})
		}
	})

	return got, errs
}

func parseMineBatch(body []byte, aliasPath map[string]string) (map[string][]PR, []string, error) {
	var resp struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []struct {
			Path []any `json:"path"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, err
	}
	bad := map[string]bool{}
	for _, e := range resp.Errors {
		if len(e.Path) == 0 {
			return nil, nil, fmt.Errorf("gh mine batch: top-level GraphQL error")
		}
		if a, ok := e.Path[0].(string); ok {
			bad[a] = true
		}
	}
	got := map[string][]PR{}
	var failed []string
	for a, p := range aliasPath {
		if bad[a] || len(resp.Data[a]) == 0 || string(bytes.TrimSpace(resp.Data[a])) == "null" {
			failed = append(failed, a)
			continue
		}
		var s struct {
			Nodes []PR `json:"nodes"`
		}
		if err := json.Unmarshal(resp.Data[a], &s); err != nil {
			failed = append(failed, a)
			continue
		}
		prs := make([]PR, 0, len(s.Nodes))
		for _, pr := range s.Nodes {
			if pr.Number != 0 || pr.URL != "" {
				prs = append(prs, pr)
			}
		}
		got[p] = prs
	}
	slices.Sort(failed)
	return got, failed, nil
}

const prDetailGraphQLFields = `number title url headRefName state isDraft mergedAt headRefOid mergeCommit { oid } reviewDecision mergeStateStatus mergeable autoMergeRequest { mergeMethod } reviews(first: 100) { pageInfo { hasNextPage endCursor } nodes { author { __typename login } state submittedAt commit { oid } } } commits(last: 1) { nodes { commit { statusCheckRollup { contexts(first: 100) { pageInfo { hasNextPage endCursor } nodes { __typename ... on CheckRun { name status conclusion detailsUrl startedAt completedAt checkSuite { workflowRun { workflow { name } } } } ... on StatusContext { context state targetUrl description createdAt } } } } } } }`

type ghPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type ghReviewNode struct {
	Author *struct {
		TypeName string `json:"__typename"`
		Login    string `json:"login"`
	} `json:"author"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submittedAt"`
	Commit      *struct {
		OID string `json:"oid"`
	} `json:"commit"`
}

type ghCheckContextNode struct {
	TypeName    string `json:"__typename"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	DetailsURL  string `json:"detailsUrl"`
	StartedAt   string `json:"startedAt"`
	CompletedAt string `json:"completedAt"`
	CheckSuite  *struct {
		WorkflowRun *struct {
			Workflow *struct {
				Name string `json:"name"`
			} `json:"workflow"`
		} `json:"workflowRun"`
	} `json:"checkSuite"`
	Context     string `json:"context"`
	State       string `json:"state"`
	TargetURL   string `json:"targetUrl"`
	Description string `json:"description"`
	CreatedAt   string `json:"createdAt"`
}

type ghPRDetailNode struct {
	Number         int        `json:"number"`
	Title          string     `json:"title"`
	URL            string     `json:"url"`
	Head           string     `json:"headRefName"`
	State          string     `json:"state"`
	IsDraft        bool       `json:"isDraft"`
	MergedAt       time.Time  `json:"mergedAt"`
	HeadSHA        string     `json:"headRefOid"`
	MergeCommit    *CommitRef `json:"mergeCommit"`
	ReviewDecision string     `json:"reviewDecision"`
	MergeState     string     `json:"mergeStateStatus"`
	Mergeable      string     `json:"mergeable"`
	AutoMerge      *AutoMerge `json:"autoMergeRequest"`
	Reviews        *struct {
		PageInfo ghPageInfo      `json:"pageInfo"`
		Nodes    []*ghReviewNode `json:"nodes"`
	} `json:"reviews"`
	Commits *struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					Contexts *struct {
						PageInfo ghPageInfo            `json:"pageInfo"`
						Nodes    []*ghCheckContextNode `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

func convertGHReviews(nodes []*ghReviewNode) []Review {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]Review, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		var r Review
		if n.Author != nil {
			r.Author.Login = n.Author.Login
			r.Bot = n.Author.TypeName == "Bot"
		}
		r.State = n.State
		r.SubmittedAt = n.SubmittedAt
		if n.Commit != nil {
			r.Commit.OID = n.Commit.OID
		}
		out = append(out, r)
	}
	return out
}

func convertGHChecks(nodes []*ghCheckContextNode) []Check {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]Check, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			continue
		}
		if n.TypeName == "StatusContext" || (n.Name == "" && n.Context != "") {
			out = append(out, Check{
				Context:     n.Context,
				State:       n.State,
				TargetURL:   n.TargetURL,
				Description: n.Description,
				StartedAt:   n.CreatedAt,
			})
			continue
		}
		wf := ""
		if n.CheckSuite != nil && n.CheckSuite.WorkflowRun != nil && n.CheckSuite.WorkflowRun.Workflow != nil {
			wf = n.CheckSuite.WorkflowRun.Workflow.Name
		}
		out = append(out, Check{
			Name:         n.Name,
			Status:       n.Status,
			Conclusion:   n.Conclusion,
			DetailsURL:   n.DetailsURL,
			WorkflowName: wf,
			StartedAt:    n.StartedAt,
			CompletedAt:  n.CompletedAt,
		})
	}
	return out
}

func (n *ghPRDetailNode) toPR() (pr PR, reviewsCursor string, checksCursor string) {
	pr = PR{
		Number:         n.Number,
		Title:          n.Title,
		URL:            n.URL,
		Head:           n.Head,
		State:          n.State,
		IsDraft:        n.IsDraft,
		MergedAt:       n.MergedAt,
		HeadSHA:        n.HeadSHA,
		MergeCommit:    n.MergeCommit,
		ReviewDecision: n.ReviewDecision,
		MergeState:     n.MergeState,
		Mergeable:      n.Mergeable,
		AutoMerge:      n.AutoMerge,
	}
	if n.Reviews != nil {
		pr.Reviews = convertGHReviews(n.Reviews.Nodes)
		if n.Reviews.PageInfo.HasNextPage && n.Reviews.PageInfo.EndCursor != "" {
			reviewsCursor = n.Reviews.PageInfo.EndCursor
		} else {
			pr.botReviewsResolved = true
		}
	} else {
		pr.botReviewsResolved = true
	}
	if n.Commits != nil && len(n.Commits.Nodes) > 0 {
		rollup := n.Commits.Nodes[len(n.Commits.Nodes)-1].Commit.StatusCheckRollup
		if rollup != nil && rollup.Contexts != nil {
			pr.Checks = convertGHChecks(rollup.Contexts.Nodes)
			if rollup.Contexts.PageInfo.HasNextPage && rollup.Contexts.PageInfo.EndCursor != "" {
				checksCursor = rollup.Contexts.PageInfo.EndCursor
			}
		}
	}
	return pr, reviewsCursor, checksCursor
}

func (c *ghHTTPClient) fetchRemainingReviews(ctx context.Context, ref ghPRRef, cursor string) ([]Review, error) {
	const q = `query($owner: String!, $name: String!, $number: Int!, $after: String!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { reviews(first: 100, after: $after) { pageInfo { hasNextPage endCursor } nodes { author { __typename login } state submittedAt commit { oid } } } } } }`
	var out []Review
	cur := cursor
	for page := 1; page < ghMaxDetailPages && cur != ""; page++ {
		body, err := c.GraphQL(ctx, ref.Host, q, map[string]any{
			"owner":  ref.Owner,
			"name":   ref.Name,
			"number": ref.Number,
			"after":  cur,
		})
		if err != nil {
			return nil, err
		}
		var resp struct {
			Data struct {
				Repository *struct {
					PullRequest *struct {
						Reviews *struct {
							PageInfo ghPageInfo      `json:"pageInfo"`
							Nodes    []*ghReviewNode `json:"nodes"`
						} `json:"reviews"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, err
		}
		if resp.Data.Repository == nil || resp.Data.Repository.PullRequest == nil || resp.Data.Repository.PullRequest.Reviews == nil {
			return nil, fmt.Errorf("gh pr view %s#%d: missing reviews page", ref.Owner+"/"+ref.Name, ref.Number)
		}
		revs := resp.Data.Repository.PullRequest.Reviews
		out = append(out, convertGHReviews(revs.Nodes)...)
		if !revs.PageInfo.HasNextPage || revs.PageInfo.EndCursor == "" {
			return out, nil
		}
		cur = revs.PageInfo.EndCursor
	}
	return out, nil
}

func (c *ghHTTPClient) fetchRemainingChecks(ctx context.Context, ref ghPRRef, cursor string) ([]Check, error) {
	const q = `query($owner: String!, $name: String!, $number: Int!, $after: String!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { commits(last: 1) { nodes { commit { statusCheckRollup { contexts(first: 100, after: $after) { pageInfo { hasNextPage endCursor } nodes { __typename ... on CheckRun { name status conclusion detailsUrl startedAt completedAt checkSuite { workflowRun { workflow { name } } } } ... on StatusContext { context state targetUrl description createdAt } } } } } } } } } }`
	var out []Check
	cur := cursor
	for page := 1; page < ghMaxDetailPages && cur != ""; page++ {
		body, err := c.GraphQL(ctx, ref.Host, q, map[string]any{
			"owner":  ref.Owner,
			"name":   ref.Name,
			"number": ref.Number,
			"after":  cur,
		})
		if err != nil {
			return nil, err
		}
		var resp struct {
			Data struct {
				Repository *struct {
					PullRequest *struct {
						Commits *struct {
							Nodes []struct {
								Commit struct {
									StatusCheckRollup *struct {
										Contexts *struct {
											PageInfo ghPageInfo            `json:"pageInfo"`
											Nodes    []*ghCheckContextNode `json:"nodes"`
										} `json:"contexts"`
									} `json:"statusCheckRollup"`
								} `json:"commit"`
							} `json:"nodes"`
						} `json:"commits"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, err
		}
		if resp.Data.Repository == nil || resp.Data.Repository.PullRequest == nil || resp.Data.Repository.PullRequest.Commits == nil || len(resp.Data.Repository.PullRequest.Commits.Nodes) == 0 {
			return nil, fmt.Errorf("gh pr view %s#%d: missing check contexts page", ref.Owner+"/"+ref.Name, ref.Number)
		}
		nodes := resp.Data.Repository.PullRequest.Commits.Nodes
		rollup := nodes[len(nodes)-1].Commit.StatusCheckRollup
		if rollup == nil || rollup.Contexts == nil {
			return out, nil
		}
		out = append(out, convertGHChecks(rollup.Contexts.Nodes)...)
		if !rollup.Contexts.PageInfo.HasNextPage || rollup.Contexts.PageInfo.EndCursor == "" {
			return out, nil
		}
		cur = rollup.Contexts.PageInfo.EndCursor
	}
	return out, nil
}

func (c *ghHTTPClient) hydratePRDetail(ctx context.Context, ref ghPRRef, node *ghPRDetailNode) (PR, error) {
	pr, revCursor, chkCursor := node.toPR()
	if revCursor != "" {
		more, err := c.fetchRemainingReviews(ctx, ref, revCursor)
		if err != nil {
			return PR{}, err
		}
		pr.Reviews = append(pr.Reviews, more...)
		pr.botReviewsResolved = true
	}
	if chkCursor != "" {
		more, err := c.fetchRemainingChecks(ctx, ref, chkCursor)
		if err != nil {
			return PR{}, err
		}
		pr.Checks = append(pr.Checks, more...)
	}
	return pr, nil
}

func (c *ghHTTPClient) View(ctx context.Context, ref ghPRRef, detail bool) (PR, error) {
	if !detail {
		q := fmt.Sprintf("query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { %s } } }", lookupFields)
		body, err := c.GraphQL(ctx, ref.Host, q, map[string]any{
			"owner":  ref.Owner,
			"name":   ref.Name,
			"number": ref.Number,
		})
		if err != nil {
			return PR{}, err
		}
		var resp struct {
			Data struct {
				Repository *struct {
					PullRequest *PR `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return PR{}, err
		}
		if resp.Data.Repository == nil || resp.Data.Repository.PullRequest == nil {
			return PR{}, fmt.Errorf("gh pr view %s#%d: not found", ref.Owner+"/"+ref.Name, ref.Number)
		}
		return *resp.Data.Repository.PullRequest, nil
	}

	q := fmt.Sprintf("query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { %s } } }", prDetailGraphQLFields)
	body, err := c.GraphQL(ctx, ref.Host, q, map[string]any{
		"owner":  ref.Owner,
		"name":   ref.Name,
		"number": ref.Number,
	})
	if err != nil {
		return PR{}, err
	}
	var resp struct {
		Data struct {
			Repository *struct {
				PullRequest *ghPRDetailNode `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return PR{}, err
	}
	if resp.Data.Repository == nil || resp.Data.Repository.PullRequest == nil {
		return PR{}, fmt.Errorf("gh pr view %s#%d: not found", ref.Owner+"/"+ref.Name, ref.Number)
	}
	return c.hydratePRDetail(ctx, ref, resp.Data.Repository.PullRequest)
}

// ViewDetails fetches full PR details (including reviews with bot __typename
// and statusCheckRollup) for multiple PR URLs in batched GraphQL queries
// executed concurrently over HTTP/2. If a chunk fails or partially errors,
// missing PRs fall back individually so one failing PR never poisons its batch.
func (c *ghHTTPClient) ViewDetails(ctx context.Context, urls []string) (map[string]PR, map[string]error) {
	type prItem struct {
		url string
		ref ghPRRef
	}
	seen := map[string]bool{}
	byHost := map[string][]prItem{}
	errs := map[string]error{}
	for _, u := range urls {
		if seen[u] {
			continue
		}
		seen[u] = true
		ref, ok := parseGHPRURL(u, c.allowedHost)
		if !ok {
			errs[u] = fmt.Errorf("gh pr view: invalid PR URL %q", u)
			continue
		}
		byHost[ref.Host] = append(byHost[ref.Host], prItem{url: u, ref: ref})
	}

	type chunk struct {
		host  string
		items []prItem
	}
	var chunks []chunk
	for _, host := range sortedKeys(byHost) {
		for part := range slices.Chunk(byHost[host], ghViewDetailBatch) {
			chunks = append(chunks, chunk{host: host, items: part})
		}
	}

	var mu sync.Mutex
	got := make(map[string]PR, len(seen))

	eachLimit(len(chunks), ghHTTPParallel, func(i int) {
		ch := chunks[i]
		if len(ch.items) == 1 {
			pr, err := c.View(ctx, ch.items[0].ref, true)
			mu.Lock()
			if err != nil {
				errs[ch.items[0].url] = err
			} else {
				got[ch.items[0].url] = pr
			}
			mu.Unlock()
			return
		}
		var q strings.Builder
		aliasItem := make(map[string]prItem, len(ch.items))
		for j, it := range ch.items {
			a := fmt.Sprintf("p%d", j)
			aliasItem[a] = it
			fmt.Fprintf(&q, `%s: repository(owner: %q, name: %q) { pullRequest(number: %d) { %s } } `, a, it.ref.Owner, it.ref.Name, it.ref.Number, prDetailGraphQLFields)
		}
		body, err := c.GraphQL(ctx, ch.host, "{ "+q.String()+"}", nil)
		var retry []prItem
		if err != nil {
			retry = ch.items
		} else {
			var resp struct {
				Data   map[string]json.RawMessage `json:"data"`
				Errors []struct {
					Type    string `json:"type"`
					Message string `json:"message"`
					Path    []any  `json:"path"`
				} `json:"errors"`
			}
			if uerr := json.Unmarshal(body, &resp); uerr != nil {
				retry = ch.items
			} else {
				badType := map[string]string{}
				badMsg := map[string]string{}
				topErr := false
				for _, e := range resp.Errors {
					if len(e.Path) == 0 {
						topErr = true
						break
					}
					if a, ok := e.Path[0].(string); ok {
						badType[a] = e.Type
						badMsg[a] = e.Message
					}
				}
				if topErr {
					retry = ch.items
				} else {
					for a, it := range aliasItem {
						if typ, isBad := badType[a]; isBad {
							if strings.EqualFold(typ, "NOT_FOUND") {
								mu.Lock()
								errs[it.url] = fmt.Errorf("gh pr view %s#%d: %s", it.ref.Owner+"/"+it.ref.Name, it.ref.Number, cmp.Or(c.sanitizeForHost(ch.host, badMsg[a]), "not found"))
								mu.Unlock()
								continue
							}
							retry = append(retry, it)
							continue
						}
						raw := resp.Data[a]
						if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
							retry = append(retry, it)
							continue
						}
						var holder struct {
							PullRequest *ghPRDetailNode `json:"pullRequest"`
						}
						if err := json.Unmarshal(raw, &holder); err != nil || holder.PullRequest == nil {
							retry = append(retry, it)
							continue
						}
						pr, herr := c.hydratePRDetail(ctx, it.ref, holder.PullRequest)
						mu.Lock()
						if herr != nil {
							errs[it.url] = herr
						} else {
							got[it.url] = pr
						}
						mu.Unlock()
					}
				}
			}
		}
		if len(retry) > 0 {
			eachLimit(len(retry), min(len(retry), ghParallel), func(k int) {
				it := retry[k]
				pr, singleErr := c.View(ctx, it.ref, true)
				mu.Lock()
				if singleErr != nil {
					errs[it.url] = singleErr
				} else {
					got[it.url] = pr
				}
				mu.Unlock()
			})
		}
	})

	return got, errs
}

func (c *ghHTTPClient) MarkBotReviews(ctx context.Context, pr *PR) error {
	ref, ok := parseGHPRURL(pr.URL, c.allowedHost)
	if len(pr.Reviews) == 0 || !ok {
		return nil
	}
	pages, err := c.restGetPaginated(ctx, ref.Host, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=100", ref.Owner, ref.Name, ref.Number))
	if err != nil {
		return err
	}
	bots := map[string]bool{}
	for _, page := range pages {
		var revs []struct {
			User *struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"user"`
		}
		if err := json.Unmarshal(page, &revs); err != nil {
			return err
		}
		for _, r := range revs {
			if r.User != nil && r.User.Type == "Bot" {
				bots[strings.TrimSuffix(r.User.Login, "[bot]")] = true
			}
		}
	}
	for i := range pr.Reviews {
		pr.Reviews[i].Bot = bots[pr.Reviews[i].Author.Login]
	}
	pr.botReviewsResolved = true
	return nil
}

type ghRESTRun struct {
	ID           int64     `json:"id"`
	Status       string    `json:"status"`
	Conclusion   string    `json:"conclusion"`
	Attempt      int       `json:"run_attempt"`
	Name         string    `json:"name"`
	HTMLURL      string    `json:"html_url"`
	DisplayTitle string    `json:"display_title"`
	CreatedAt    time.Time `json:"created_at"`
}

func (c *ghHTTPClient) RunView(ctx context.Context, host, repo, id string) (Run, error) {
	ref, ok := parseRepoSpec(repo, host)
	if !ok {
		return Run{}, fmt.Errorf("gh run view: invalid repo %q", repo)
	}
	body, err := c.restGet(ctx, ref.Host, fmt.Sprintf("/repos/%s/%s/actions/runs/%s?exclude_pull_requests=true", ref.Owner, ref.Name, url.PathEscape(id)))
	if err != nil {
		return Run{}, err
	}
	var rr ghRESTRun
	if err := json.Unmarshal(body, &rr); err != nil {
		return Run{}, err
	}
	return Run{
		ID:         rr.ID,
		Status:     rr.Status,
		Conclusion: rr.Conclusion,
		Workflow:   rr.Name,
		URL:        rr.HTMLURL,
		Title:      rr.DisplayTitle,
		Repo:       repo,
		CreatedAt:  rr.CreatedAt,
	}, nil
}

func (c *ghHTTPClient) RunDetail(ctx context.Context, host, repo, runID string) (RunDetail, error) {
	ref, ok := parseRepoSpec(repo, host)
	if !ok {
		return RunDetail{}, fmt.Errorf("gh run view: invalid repo %q", repo)
	}
	var (
		runBody  []byte
		runErr   error
		jobPages [][]byte
		jobErr   error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		runBody, runErr = c.restGet(ctx, ref.Host, fmt.Sprintf("/repos/%s/%s/actions/runs/%s?exclude_pull_requests=true", ref.Owner, ref.Name, url.PathEscape(runID)))
	}()
	go func() {
		defer wg.Done()
		jobPages, jobErr = c.restGetPaginated(ctx, ref.Host, fmt.Sprintf("/repos/%s/%s/actions/runs/%s/jobs?per_page=100", ref.Owner, ref.Name, url.PathEscape(runID)))
	}()
	wg.Wait()
	if runErr != nil {
		return RunDetail{}, runErr
	}
	if jobErr != nil {
		return RunDetail{}, jobErr
	}
	var rr ghRESTRun
	if err := json.Unmarshal(runBody, &rr); err != nil {
		return RunDetail{}, err
	}
	var jobs []RunJob
	for _, page := range jobPages {
		var resp struct {
			Jobs []struct {
				ID         int64  `json:"id"`
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				HTMLURL    string `json:"html_url"`
			} `json:"jobs"`
		}
		if err := json.Unmarshal(page, &resp); err != nil {
			return RunDetail{}, err
		}
		for _, j := range resp.Jobs {
			jobs = append(jobs, RunJob{
				ID:         j.ID,
				Name:       j.Name,
				Status:     j.Status,
				Conclusion: j.Conclusion,
				URL:        j.HTMLURL,
			})
		}
	}
	return RunDetail{
		ID:           rr.ID,
		Status:       rr.Status,
		Conclusion:   rr.Conclusion,
		Attempt:      rr.Attempt,
		WorkflowName: rr.Name,
		URL:          rr.HTMLURL,
		Jobs:         jobs,
	}, nil
}

func (c *ghHTTPClient) CheckRunAnnotations(ctx context.Context, host, repo string, jobID int64) ([]CheckAnnotation, error) {
	ref, ok := parseRepoSpec(repo, host)
	if !ok {
		return nil, fmt.Errorf("gh check-run annotations: invalid repo %q", repo)
	}
	pages, err := c.restGetPaginated(ctx, ref.Host, fmt.Sprintf("/repos/%s/%s/check-runs/%d/annotations?per_page=100", ref.Owner, ref.Name, jobID))
	if err != nil {
		return nil, err
	}
	var anns []CheckAnnotation
	for _, page := range pages {
		var batch []CheckAnnotation
		if err := json.Unmarshal(page, &batch); err != nil {
			return nil, err
		}
		anns = append(anns, batch...)
	}
	return anns, nil
}
