package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Embedded Web UI and PWA assets served on the Tailnet-authenticated /desk
// server (with backwards-compatible /inbox/* asset aliases) and zero external
// CDN, font, script, or stylesheet dependencies.

//go:embed web/inbox/inbox.css
var tapInboxEmbeddedCSS string

//go:embed web/inbox/markdown.js
var tapInboxEmbeddedMarkdownJS string

//go:embed web/inbox/task_links.js
var tapInboxEmbeddedTaskLinksJS string

//go:embed web/inbox/task_detail.js
var tapInboxEmbeddedTaskDetailJS string

//go:embed web/inbox/keybinds.js
var tapInboxEmbeddedKeybindsJS string

//go:embed web/inbox/filters.js
var tapInboxEmbeddedFiltersJS string

//go:embed web/inbox/autonomy_menu.js
var tapInboxEmbeddedAutonomyMenuJS string

//go:embed web/inbox/triage_actions.js
var tapInboxEmbeddedTriageActionsJS string

//go:embed web/inbox/sidebar.js
var tapInboxEmbeddedSidebarJS string

//go:embed web/inbox/desk_attachments.js
var tapInboxEmbeddedAttachmentsJS string

//go:embed web/inbox/desk.js
var tapInboxEmbeddedJS string

//go:embed web/inbox/manifest.webmanifest
var tapInboxManifestBytes []byte

//go:embed web/inbox/icon.svg
var tapInboxIconSVGBytes []byte

func newTapCSPNonce() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "qm-static-fallback"
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// tapInboxMetaCSP builds the strict document Content-Security-Policy embedded
// in /desk HTML <head>. Framing denial (frame-ancestors 'none' and
// X-Frame-Options: DENY) is enforced via the HTTP response headers from
// tapDenyFraming.
func tapInboxMetaCSP(nonce string) string {
	return "default-src 'none'; script-src 'nonce-" + nonce + "'; style-src 'nonce-" + nonce +
		"'; connect-src 'self'; img-src 'self' data: blob:; manifest-src 'self'; font-src 'none'; object-src 'none'; base-uri 'self'; form-action 'self'"
}

var (
	tapInboxInlineCSSOnce    template.CSS
	tapInboxInlineJSOnce     template.JS
	tapTaskDetailInlineJSVal template.JS
)

func init() {
	tapInboxInlineCSSOnce = template.CSS(tapInboxEmbeddedCSS + "\n" + goalCSS + "\n" + activitySessionsCSS + "\n" + goalSearchCSS + "\n" + taskUpdatesCSS)
	tapInboxInlineJSOnce = template.JS(
		goalDecisionJS + "\n" + backlogDecisionJS + "\n" + goalJS + "\n" + activitySessionsJS + "\n" + goalSearchJS + "\n" + tapInboxEmbeddedMarkdownJS + "\n" +
			tapInboxEmbeddedTaskLinksJS + "\n" +
			tapInboxEmbeddedKeybindsJS + "\n" +
			tapInboxEmbeddedFiltersJS + "\n" +
			tapInboxEmbeddedAutonomyMenuJS + "\n" +
			tapInboxEmbeddedTriageActionsJS + "\n" +
			tapInboxEmbeddedSidebarJS + "\n" +
			tapInboxEmbeddedAttachmentsJS + "\n" +
			tapInboxEmbeddedJS + "\n" + taskUpdatesJS + "\n" +
			tapWebAuthnEmbeddedJS,
	)
	tapTaskDetailInlineJSVal = template.JS(
		tapInboxEmbeddedMarkdownJS + "\n" +
			tapInboxEmbeddedTaskLinksJS + "\n" +
			tapInboxEmbeddedAutonomyMenuJS + "\n" +
			tapInboxEmbeddedTriageActionsJS + "\n" +
			tapInboxEmbeddedTaskDetailJS + "\n" +
			tapWebAuthnEmbeddedJS,
	)
}

func tapInboxInlineCSS() template.CSS {
	return tapInboxInlineCSSOnce
}

func tapInboxInlineJS() template.JS {
	return tapInboxInlineJSOnce
}

func tapTaskDetailInlineJS() template.JS {
	return tapTaskDetailInlineJSVal
}

func (s *tapServer) handleInboxManifest(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "manifest is read-only (GET only)")
		return
	}
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(tapInboxManifestBytes)
	}
}

func (s *tapServer) handleInboxIcon(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, false); !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuse(w, http.StatusMethodNotAllowed, "", "icon is read-only (GET only)")
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(tapInboxIconSVGBytes)
	}
}

const (
	inboxMaxRecentTerminalDelegations = 12
	inboxRowMaxMilestones             = 4
	inboxRowMaxNotes                  = 4
	inboxRowNoteMaxRunes              = 180
	inboxRowSummaryMaxRunes           = 200
	inboxRowMaxFailingChecks          = 6
	inboxWorkerSessionTailBytes       = 256 * 1024
	inboxWorkerRPCEventsTailBytes     = 64 * 1024
	inboxWorkerMaxResetDuration       = 7 * 24 * time.Hour
)

var (
	reTapPathSecret  = regexp.MustCompile(`/tap/[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
	reQuotaError     = regexp.MustCompile(`(?i)\b(?:quota|usage[ _-]?limit|spend[ _-]?limit|resource[ _-]?exhausted)\b`)
	reRateLimitError = regexp.MustCompile(`(?i)\b(?:429|529)\b|rate[ _-]?limit|too many requests|overloaded|service unavailable|provider.{0,30}unavailable|cooldown|backoff`)
	reResetDuration  = regexp.MustCompile(`(?i)(?:resets?\s+in|retry\s+(?:in|after)|try\s+again\s+in|wait)\s+([0-9]+(?:\.[0-9]+)?\s*(?:days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)(?:\s+[0-9]+(?:\.[0-9]+)?\s*(?:hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s))*)`)
	reDurationPart   = regexp.MustCompile(`(?i)([0-9]+(?:\.[0-9]+)?)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)`)
)

type inboxWorkerQuotaWait struct {
	Kind   string     `json:"kind,omitempty"`
	Label  string     `json:"label"`
	Reason string     `json:"reason,omitempty"`
	Until  *time.Time `json:"until,omitempty"`
}

type inboxWorkerRuntime struct {
	Provider  string
	Model     string
	QuotaWait *inboxWorkerQuotaWait
}

type inboxRowMilestone struct {
	At      string `json:"at,omitempty"`
	Phase   string `json:"phase,omitempty"`
	Status  string `json:"status,omitempty"`
	Summary string `json:"summary"`
}

type inboxPRChecksSummary struct {
	State       string   `json:"state,omitempty"`
	Draft       bool     `json:"draft,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Passing     int      `json:"passing,omitempty"`
	Pending     int      `json:"pending,omitempty"`
	Failing     []string `json:"failing,omitempty"`
	ReviewState string   `json:"review_state,omitempty"`
	AutoMerge   bool     `json:"auto_merge,omitempty"`
}

type inboxRowDetails struct {
	Repo           string
	WorkerSummary  string
	WorkerProvider string
	WorkerModel    string
	QuotaWait      *inboxWorkerQuotaWait
	RecentNotes    []string
	Milestones     []inboxRowMilestone
	PRChecks       *inboxPRChecksSummary
}

type inboxDeskSummary struct {
	Alive           bool   `json:"alive"`
	Phase           string `json:"phase"`
	Busy            bool   `json:"busy,omitempty"`
	StreamID        string `json:"stream_id,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	PendingInputs   int    `json:"pending_inputs,omitempty"`
	UncertainInputs int    `json:"uncertain_inputs,omitempty"`
}

type inboxDelegation struct {
	ID         string     `json:"id"`
	Key        string     `json:"key,omitempty"`
	Goal       string     `json:"goal"`
	Bead       string     `json:"bead,omitempty"`
	Repo       string     `json:"repo,omitempty"`
	PRNumber   int        `json:"pr_number,omitempty"`
	PRURL      string     `json:"pr_url,omitempty"`
	State      string     `json:"state"`
	Terminal   bool       `json:"terminal,omitempty"`
	Canceled   bool       `json:"canceled,omitempty"`
	Summary    string     `json:"summary,omitempty"`
	Error      string     `json:"error,omitempty"`
	Beads      []string   `json:"beads,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Notified   bool       `json:"notified,omitempty"`
	NeedsAck   bool       `json:"needs_ack,omitempty"`
}

type inboxHandoffResult struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
	Tone    string `json:"tone,omitempty"`
	Bead    string `json:"bead,omitempty"`
	Title   string `json:"title,omitempty"`
	Summary string `json:"summary,omitempty"`
	Error   string `json:"error,omitempty"`
}

type inboxFleetThread struct {
	Bead           string                `json:"bead"`
	Title          string                `json:"title"`
	Priority       int                   `json:"priority"`
	Status         string                `json:"status"`
	Group          string                `json:"group"`
	StateKind      string                `json:"state_kind"`
	Waiting        string                `json:"waiting,omitempty"`
	Gate           string                `json:"gate,omitempty"`
	Stage          string                `json:"stage,omitempty"`
	Age            string                `json:"age,omitempty"`
	OpenAge        string                `json:"open_age,omitempty"`
	UpdatedAt      time.Time             `json:"updated_at,omitempty"`
	Level          string                `json:"level,omitempty"`
	Autonomy       *inboxTaskAutonomy    `json:"autonomy,omitempty"`
	AgentKind      string                `json:"agent_kind,omitempty"`
	AgentStatus    string                `json:"agent_status,omitempty"`
	WorkerProvider string                `json:"worker_provider,omitempty"`
	WorkerModel    string                `json:"worker_model,omitempty"`
	QuotaWait      *inboxWorkerQuotaWait `json:"quota_wait,omitempty"`
	PRNumber       int                   `json:"pr_number,omitempty"`
	PRURL          string                `json:"pr_url,omitempty"`
	Checks         string                `json:"checks,omitempty"`
	ReviewState    string                `json:"review_state,omitempty"`
	RollingOut     bool                  `json:"rolling_out,omitempty"`
	Stale          bool                  `json:"stale,omitempty"`
	Repo           string                `json:"repo,omitempty"`
	WorkerSummary  string                `json:"worker_summary,omitempty"`
	RecentNotes    []string              `json:"recent_notes,omitempty"`
	Milestones     []inboxRowMilestone   `json:"milestones,omitempty"`
	PRChecks       *inboxPRChecksSummary `json:"pr_checks,omitempty"`
	ChildProgress  *ChildProgress        `json:"child_progress,omitempty"`

	groupRank int `json:"-"`
}

type inboxInProgressItem struct {
	Bead           string                `json:"bead"`
	Title          string                `json:"title"`
	Priority       int                   `json:"priority"`
	Status         string                `json:"status"`
	Group          string                `json:"group"`
	Stage          string                `json:"stage,omitempty"`
	Age            string                `json:"age,omitempty"`
	OpenAge        string                `json:"open_age,omitempty"`
	UpdatedAt      time.Time             `json:"updated_at,omitempty"`
	Level          string                `json:"level,omitempty"`
	Autonomy       *inboxTaskAutonomy    `json:"autonomy,omitempty"`
	AgentKind      string                `json:"agent_kind,omitempty"`
	AgentStatus    string                `json:"agent_status,omitempty"`
	WorkerProvider string                `json:"worker_provider,omitempty"`
	WorkerModel    string                `json:"worker_model,omitempty"`
	QuotaWait      *inboxWorkerQuotaWait `json:"quota_wait,omitempty"`
	PRNumber       int                   `json:"pr_number,omitempty"`
	PRURL          string                `json:"pr_url,omitempty"`
	Checks         string                `json:"checks,omitempty"`
	ReviewState    string                `json:"review_state,omitempty"`
	Repo           string                `json:"repo,omitempty"`
	WorkerSummary  string                `json:"worker_summary,omitempty"`
	RecentNotes    []string              `json:"recent_notes,omitempty"`
	Milestones     []inboxRowMilestone   `json:"milestones,omitempty"`
	PRChecks       *inboxPRChecksSummary `json:"pr_checks,omitempty"`
	ChildProgress  *ChildProgress        `json:"child_progress,omitempty"`

	effectiveAt time.Time `json:"-"`
}

type inboxStaleTriageItem struct {
	Bead      string    `json:"bead"`
	Title     string    `json:"title"`
	Priority  int       `json:"priority"`
	Status    string    `json:"status"`
	Group     string    `json:"group,omitempty"`
	Signal    string    `json:"signal"`
	Reason    string    `json:"reason"`
	Age       string    `json:"age"`
	OpenAge   string    `json:"open_age,omitempty"`
	AgeDays   int       `json:"age_days"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
	PRNumber  int       `json:"pr_number,omitempty"`
	PRURL     string    `json:"pr_url,omitempty"`
}

type inboxFleetCounts struct {
	ActiveDelegations int `json:"active_delegations,omitempty"`
	ParkedDelegations int `json:"parked_delegations,omitempty"`
	RecentDelegations int `json:"recent_delegations,omitempty"`
	InProgress        int `json:"in_progress,omitempty"`
	StaleTriage       int `json:"stale_triage,omitempty"`
	Working           int `json:"working,omitempty"`
	Waiting           int `json:"waiting,omitempty"`
	Ready             int `json:"ready,omitempty"`
	Failing           int `json:"failing,omitempty"`
	Review            int `json:"review,omitempty"`
	Blocked           int `json:"blocked,omitempty"`
	Queued            int `json:"queued,omitempty"`
	TotalThreads      int `json:"total_threads,omitempty"`
}

func (s *tapServer) collectInboxDelegations(deskEvs []DeskEventItem) ([]inboxDelegation, int, int, int, error) {
	listFn := ListDelegations
	if s.inbox != nil && s.inbox.listDelegations != nil {
		listFn = s.inbox.listDelegations
	}
	all, err := listFn()
	if err != nil {
		return nil, 0, 0, 0, err
	}
	dlgs, activeD, parkedD, recentD := projectInboxDelegations(all, deskEvs)
	return dlgs, activeD, parkedD, recentD, nil
}

func projectInboxDelegations(all []Delegation, deskEvs []DeskEventItem) ([]inboxDelegation, int, int, int) {
	if len(all) == 0 {
		return nil, 0, 0, 0
	}

	unackedResults := map[string]bool{}
	for _, e := range deskEvs {
		if deskDelegationResult(e.Kind) && e.DelegationID != "" {
			unackedResults[e.DelegationID] = true
		}
	}

	var active, parked, recent []inboxDelegation
	for _, d := range all {
		item := inboxDelegation{
			ID:         d.ID,
			Key:        d.Key,
			Goal:       d.Goal,
			Bead:       d.Bead,
			State:      d.State,
			Terminal:   d.Terminal,
			Canceled:   d.Canceled,
			Summary:    d.Summary,
			Error:      d.Error,
			Beads:      slices.Clone(d.Beads),
			CreatedAt:  d.CreatedAt,
			UpdatedAt:  d.UpdatedAt,
			FinishedAt: d.FinishedAt,
			Notified:   d.Notified,
			NeedsAck:   d.Terminal && unackedResults[d.ID],
		}
		switch {
		case d.State == DelegationParked:
			parked = append(parked, item)
		case !d.Terminal:
			active = append(active, item)
		default:
			if item.NeedsAck || len(recent) < inboxMaxRecentTerminalDelegations {
				recent = append(recent, item)
			}
		}
	}

	out := make([]inboxDelegation, 0, len(active)+len(parked)+len(recent))
	out = append(out, active...)
	out = append(out, parked...)
	out = append(out, recent...)
	return out, len(active), len(parked), len(recent)
}

func delegationResultDisplay(kind DeskEventKind, d *inboxDelegation, reason string) (state, tone string) {
	if d != nil {
		if d.Canceled {
			return "canceled", delegationBadgeTone(d.State, true)
		}
		if st := strings.TrimSpace(d.State); st != "" && delegationTerminal(st) {
			if t := delegationBadgeTone(st, false); t != "" {
				return st, t
			}
			return st, "med"
		}
	}
	if r := strings.TrimSpace(reason); r != "" {
		if strings.EqualFold(r, "canceled") {
			return "canceled", delegationBadgeTone("", true)
		}
		if t := delegationBadgeTone(r, false); t != "" {
			return r, t
		}
		if kind == DeskDelegationDone {
			return r, "ok"
		}
		return r, "crit"
	}
	if kind == DeskDelegationDone {
		return DelegationDone, "ok"
	}
	return "failed", "crit"
}

func delegationResultFallbackTitle(kind DeskEventKind, state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case DelegationDone:
		return "Delegation completed"
	case DelegationBlocked:
		return "Delegation blocked"
	case DelegationNeedsTJ:
		return "Delegation needs decision"
	case "canceled":
		return "Delegation canceled"
	}
	if kind == DeskDelegationDone {
		return "Delegation completed"
	}
	return "Delegation failed"
}

func firstTrimmedText(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func buildInboxHandoffResult(e DeskEventItem, d *inboxDelegation) inboxHandoffResult {
	state, tone := delegationResultDisplay(e.Kind, d, e.Reason)
	var dBead, dGoal, dSummary, dErr string
	if d != nil {
		dBead, dGoal, dSummary, dErr = d.Bead, d.Goal, d.Summary, d.Error
	}
	bead := firstTrimmedText(e.Bead, dBead)
	title := firstTrimmedText(dGoal, e.Question)
	summary := firstTrimmedText(dSummary, e.Summary)
	errText := firstTrimmedText(append([]string{dErr}, e.Evidence...)...)

	if errText == summary {
		errText = ""
	}
	if title == "" {
		switch {
		case summary != "":
			title, summary = summary, ""
		case errText != "":
			title, errText = errText, ""
		default:
			title = delegationResultFallbackTitle(e.Kind, state)
		}
	}
	if summary == title {
		summary = ""
	}
	if errText == title || errText == summary {
		errText = ""
	}
	return inboxHandoffResult{
		ID:      strings.TrimSpace(e.DelegationID),
		Kind:    string(e.Kind),
		State:   state,
		Tone:    tone,
		Bead:    bead,
		Title:   title,
		Summary: summary,
		Error:   errText,
	}
}

// collectInboxHandoffResults projects ONLY actionable unacknowledged
// delegation results (delegation_done / delegation_failed) for the /desk
// #delegations pending results block, excluding raw decision_needed events
// that already appear in Needs You cards.
func collectInboxHandoffResults(deskEvs []DeskEventItem, dlgs []inboxDelegation) []inboxHandoffResult {
	if len(deskEvs) == 0 {
		return nil
	}
	byID := make(map[string]inboxDelegation, len(dlgs))
	for _, d := range dlgs {
		if d.ID != "" {
			byID[d.ID] = d
		}
	}
	seen := make(map[string]bool)
	var out []inboxHandoffResult
	for _, e := range deskEvs {
		if !deskDelegationResult(e.Kind) {
			continue
		}
		id := strings.TrimSpace(e.DelegationID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true

		var d *inboxDelegation
		if found, ok := byID[id]; ok {
			d = &found
		}
		out = append(out, buildInboxHandoffResult(e, d))
	}
	return out
}

func fleetGroupRank(g Group) int {
	switch g {
	case GroupNeedsYou:
		return 0
	case GroupFailing:
		return 1
	case GroupReady:
		return 2
	case GroupRollingOut:
		return 3
	case GroupWorking:
		return 4
	case GroupReview:
		return 5
	case GroupBlocked:
		return 6
	case GroupIdle:
		return 7
	case GroupMerged:
		return 8
	case GroupNoAgent:
		return 9
	case sectionNext:
		return 10
	default:
		return 11
	}
}

func truncateDeskRunes(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	cut := r[:maxRunes]
	for i := len(cut) - 1; i > maxRunes/2; i-- {
		if cut[i] == ' ' {
			cut = cut[:i]
			break
		}
	}
	return strings.TrimRight(string(cut), " ,:;-") + "…"
}

func sanitizeDeskSnippet(raw string, maxRunes int) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	s := redactSourceSecrets(raw)
	if strings.Contains(s, "/tap/") {
		s = reTapPathSecret.ReplaceAllString(s, "/tap/[REDACTED]")
	}
	return truncateDeskRunes(s, maxRunes)
}

func extractPRNumberFromURL(rawURL string) int {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return 0
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return 0
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := 1; i+1 < len(segs); i++ {
		switch strings.ToLower(segs[i]) {
		case "pull", "pulls", "merge_requests":
			if n, err := strconv.Atoi(segs[i+1]); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func threadRepoName(th Thread) string {
	repo := repoShortName(beadRepoLabel(th.Bead))
	if repo == "" && th.PR != nil {
		repo = repoFromPRURL(th.PR.URL)
	}
	if repo == "" && len(th.Merged) > 0 {
		repo = repoFromPRURL(th.Merged[0].URL)
	}
	return sanitizeDeskSnippet(repo, 64)
}

func formatWorkerAgentPart(th Thread) string {
	switch {
	case th.Agent != nil:
		agentPart := strings.TrimSpace(strings.TrimSpace(th.Agent.Kind) + " " + strings.TrimSpace(th.Agent.Status))
		if agentPart == "" {
			agentPart = "worker"
		}
		if b := strings.TrimSpace(th.Agent.Backend); b != "" {
			agentPart += " (" + b + ")"
		}
		if h := strings.TrimSpace(th.Agent.Host); h != "" && h != localHost {
			agentPart += " on " + h
		}
		return agentPart
	case th.AgentUnknown:
		return "worker status unavailable"
	case th.Bead.Status == StatusInProgress || th.Bead.Status == StatusBlocked || th.Bead.Status == StatusNeedsMe:
		return "no active worker"
	default:
		return ""
	}
}

func formatWorkerBlockersPart(ds ThreadState) string {
	if len(ds.Blockers) > 0 {
		limit := min(3, len(ds.Blockers))
		blockers := make([]string, 0, limit)
		for _, bl := range ds.Blockers[:limit] {
			if clean := sanitizeDeskSnippet(bl, 48); clean != "" {
				blockers = append(blockers, clean)
			}
		}
		if len(blockers) > 0 {
			suffix := ""
			if len(ds.Blockers) > limit {
				suffix = "…"
			}
			return "blocked by " + strings.Join(blockers, ", ") + suffix
		}
	}
	if ds.Waiting != "" {
		return "waiting on " + string(ds.Waiting)
	}
	if ds.RollingOut {
		return "rolling out"
	}
	return ""
}

func buildWorkerSummary(th Thread) string {
	var parts []string
	if agentPart := formatWorkerAgentPart(th); agentPart != "" {
		parts = append(parts, agentPart)
	}
	if th.Turn != nil && th.Turn.Failed() {
		turnPart := "last turn " + strings.TrimSpace(th.Turn.StopReason)
		if errText := sanitizeDeskSnippet(th.Turn.Error, 100); errText != "" {
			turnPart += ": " + errText
		}
		parts = append(parts, turnPart)
	}
	if statePart := formatWorkerBlockersPart(th.derived()); statePart != "" {
		parts = append(parts, statePart)
	}
	return sanitizeDeskSnippet(strings.Join(parts, " · "), inboxRowSummaryMaxRunes)
}

func buildRecentNoteSnippets(notes string, limit int) []string {
	lines := noteLines(notes)
	if len(lines) == 0 || limit <= 0 {
		return nil
	}
	var filtered []string
	for _, l := range lines {
		if strings.EqualFold(l, "OPTIONS:") || isNonAnswerHousekeepingNote(l) {
			continue
		}
		if clean := sanitizeDeskSnippet(l, inboxRowNoteMaxRunes); clean != "" {
			filtered = append(filtered, clean)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	if len(filtered) > limit {
		filtered = filtered[len(filtered)-limit:]
	}
	return filtered
}

func buildRowMilestones(beadID string, limit int) []inboxRowMilestone {
	return buildRowMilestonesFromRaw(loadMilestones(beadID, limit), limit)
}

func buildRowMilestonesFromRaw(raw []tapMilestoneCard, limit int) []inboxRowMilestone {
	if len(raw) == 0 {
		return nil
	}
	if limit > 0 && len(raw) > limit {
		raw = raw[len(raw)-limit:]
	}
	out := make([]inboxRowMilestone, 0, len(raw))
	for _, m := range raw {
		summary := sanitizeDeskSnippet(m.Summary, inboxRowNoteMaxRunes)
		phase := sanitizeDeskSnippet(m.Phase, 40)
		if summary == "" && phase == "" {
			continue
		}
		out = append(out, inboxRowMilestone{
			At:      sanitizeDeskSnippet(m.At, 40),
			Phase:   phase,
			Status:  sanitizeDeskSnippet(m.Status, 24),
			Summary: summary,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildPRChecksSummary(th Thread) *inboxPRChecksSummary {
	if th.PR == nil {
		return nil
	}
	summary := sanitizeDeskSnippet(checkSummary(th.Checks), inboxRowSummaryMaxRunes)
	state := strings.ToLower(strings.TrimSpace(th.PR.State))
	reviewState := approval(th.PR)
	var failing []string
	if len(th.Checks.Failing) > 0 {
		limit := min(inboxRowMaxFailingChecks, len(th.Checks.Failing))
		failing = make([]string, 0, limit)
		for _, name := range th.Checks.Failing[:limit] {
			if clean := sanitizeDeskSnippet(name, 80); clean != "" {
				failing = append(failing, clean)
			}
		}
	}
	if state == "" && !th.PR.IsDraft && summary == "" && th.Checks.Passing == 0 && th.Checks.Pending == 0 && len(failing) == 0 && reviewState == "" && th.PR.AutoMerge == nil {
		return nil
	}
	return &inboxPRChecksSummary{
		State:       state,
		Draft:       th.PR.IsDraft,
		Summary:     summary,
		Passing:     th.Checks.Passing,
		Pending:     th.Checks.Pending,
		Failing:     failing,
		ReviewState: reviewState,
		AutoMerge:   th.PR.AutoMerge != nil,
	}
}

func formatWorkerModelBadge(provider, model string) string {
	p := sanitizeDeskSnippet(provider, 48)
	m := sanitizeDeskSnippet(model, 64)
	if p == "" && m == "" {
		return ""
	}
	if p == "" {
		return m
	}
	if m == "" {
		return p
	}
	if strings.HasPrefix(strings.ToLower(m), strings.ToLower(p)+"/") {
		return m
	}
	return p + "/" + m
}

func quotaWaitBadgeTone(qw *inboxWorkerQuotaWait) string {
	if qw == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(qw.Kind)) {
	case "rate_limit", "quota":
		return "high"
	default:
		return "warn"
	}
}

func formatCountdownDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	switch {
	case d < time.Minute:
		secs := int(d.Round(time.Second) / time.Second)
		if secs < 1 {
			secs = 1
		}
		return fmt.Sprintf("%ds", secs)
	case d < time.Hour:
		mins := int(d.Round(time.Minute) / time.Minute)
		if mins < 1 {
			mins = 1
		}
		return fmt.Sprintf("%dm", mins)
	case d < 24*time.Hour:
		hrs := int(d.Round(time.Hour) / time.Hour)
		if hrs < 1 {
			hrs = 1
		}
		return fmt.Sprintf("%dh", hrs)
	default:
		days := int(d / (24 * time.Hour))
		if days < 1 {
			days = 1
		}
		return fmt.Sprintf("%dd", days)
	}
}

func parseQuotaResetDuration(errText string) (time.Duration, bool) {
	m := reResetDuration.FindStringSubmatch(errText)
	if len(m) < 2 {
		return 0, false
	}
	parts := reDurationPart.FindAllStringSubmatch(m[1], 4)
	if len(parts) == 0 {
		return 0, false
	}
	var total time.Duration
	for _, p := range parts {
		if len(p) < 3 {
			continue
		}
		val, err := strconv.ParseFloat(p[1], 64)
		if err != nil || val <= 0 {
			continue
		}
		var unit time.Duration
		switch strings.ToLower(p[2][:1]) {
		case "d":
			unit = 24 * time.Hour
		case "h":
			unit = time.Hour
		case "m":
			unit = time.Minute
		case "s":
			unit = time.Second
		default:
			continue
		}
		total += time.Duration(val * float64(unit))
	}
	if total <= 0 {
		return 0, false
	}
	if total > inboxWorkerMaxResetDuration {
		total = inboxWorkerMaxResetDuration
	}
	return total, true
}

func classifyQuotaWaitError(errText string) (kind, prefix string, ok bool) {
	trimmed := strings.TrimSpace(errText)
	if trimmed == "" {
		return "", "", false
	}
	if reQuotaError.MatchString(trimmed) {
		return "quota", "quota wait", true
	}
	if reRateLimitError.MatchString(trimmed) {
		return "rate_limit", "rate limit", true
	}
	return "", "", false
}

func isVirtualModelProvider(provider string) bool {
	return strings.EqualFold(strings.TrimSpace(provider), "quartermaster")
}

func splitModelRef(ref string) (provider, model string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ""
	}
	p, m, ok := strings.Cut(ref, "/")
	if !ok {
		return "", ref
	}
	return strings.TrimSpace(p), strings.TrimSpace(m)
}

func sanitizeWorkerRuntime(rt inboxWorkerRuntime) inboxWorkerRuntime {
	out := inboxWorkerRuntime{
		Provider: sanitizeDeskSnippet(rt.Provider, 48),
		Model:    sanitizeDeskSnippet(rt.Model, 64),
	}
	if rt.QuotaWait != nil {
		lbl := sanitizeDeskSnippet(rt.QuotaWait.Label, 64)
		if lbl != "" {
			qw := &inboxWorkerQuotaWait{
				Kind:   sanitizeDeskSnippet(rt.QuotaWait.Kind, 24),
				Label:  lbl,
				Reason: sanitizeDeskSnippet(rt.QuotaWait.Reason, 140),
			}
			if rt.QuotaWait.Until != nil && !rt.QuotaWait.Until.IsZero() {
				u := rt.QuotaWait.Until.UTC()
				qw.Until = &u
			}
			out.QuotaWait = qw
		}
	}
	return out
}

type piRouterCooldownMeta struct {
	Until time.Time
	Kind  string
}

type piSessionRuntimeMeta struct {
	lastPhysProvider string
	lastPhysModel    string
	lastVirtProvider string
	lastVirtModel    string
	routerWhy        string
	routerCooldowns  map[string]piRouterCooldownMeta
	lastTurn         *PiTurn
}

func (m *piSessionRuntimeMeta) recordModel(provider, model string) {
	p := strings.TrimSpace(provider)
	mod := strings.TrimSpace(model)
	if p == "" && mod == "" {
		return
	}
	if isVirtualModelProvider(p) {
		m.lastVirtProvider = p
		m.lastVirtModel = mod
		return
	}
	m.lastPhysProvider = p
	m.lastPhysModel = mod
}

func readFileTailReader(rawPath string, maxBytes int64) (*os.File, io.Reader, error) {
	cleanPath := filepath.Clean(strings.TrimSpace(rawPath))
	if !filepath.IsAbs(cleanPath) {
		return nil, nil, fmt.Errorf("non-absolute runtime metadata path")
	}
	f, err := os.Open(cleanPath)
	if err != nil {
		return nil, nil, err
	}
	fi, serr := f.Stat()
	if serr != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("runtime metadata path is not a regular file")
	}
	if fi.Size() > maxBytes {
		if _, kerr := f.Seek(fi.Size()-maxBytes, io.SeekStart); kerr != nil {
			f.Close()
			return nil, nil, kerr
		}
	}
	return f, f, nil
}

func applyPiSessionMetaLine(meta *piSessionRuntimeMeta, line []byte) {
	if len(line) == 0 ||
		(!bytes.Contains(line, []byte(`"assistant"`)) &&
			!bytes.Contains(line, []byte(`"model_change"`)) &&
			!bytes.Contains(line, []byte(`"pi.virtual-model-state"`))) {
		return
	}
	var e struct {
		Type       string    `json:"type"`
		ID         string    `json:"id"`
		Timestamp  time.Time `json:"timestamp"`
		CustomType string    `json:"customType"`
		Provider   string    `json:"provider"`
		ModelID    string    `json:"modelId"`
		Data       struct {
			State struct {
				Model     string `json:"model"`
				Why       string `json:"why"`
				Cooldowns map[string]struct {
					Until string `json:"until"`
					Kind  string `json:"kind"`
				} `json:"cooldowns"`
			} `json:"state"`
		} `json:"data"`
		Message struct {
			Role         string `json:"role"`
			Provider     string `json:"provider"`
			Model        string `json:"model"`
			StopReason   string `json:"stopReason"`
			ErrorMessage string `json:"errorMessage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil {
		return
	}
	switch e.Type {
	case "model_change":
		meta.recordModel(e.Provider, e.ModelID)
	case "message":
		if e.Message.Role != "assistant" {
			return
		}
		meta.recordModel(e.Message.Provider, e.Message.Model)
		switch e.Message.StopReason {
		case "stop", "length", "error", "aborted":
			meta.lastTurn = &PiTurn{
				ID:         e.ID,
				At:         e.Timestamp,
				StopReason: e.Message.StopReason,
				Error:      e.Message.ErrorMessage,
			}
		}
		switch e.Message.StopReason {
		case "stop", "toolUse", "length":
			// A newer healthy assistant response clears any stale all-providers-cooled-down
			// state and removes this provider's stale cooldown entry.
			meta.routerWhy = ""
			if len(meta.routerCooldowns) > 0 {
				if p := strings.ToLower(strings.TrimSpace(e.Message.Provider)); p != "" {
					delete(meta.routerCooldowns, p)
				}
			}
		}
	case "custom":
		if e.CustomType != "pi.virtual-model-state" {
			return
		}
		if rp, rm := splitModelRef(e.Data.State.Model); rp != "" || rm != "" {
			meta.recordModel(rp, rm)
		}
		meta.routerWhy = strings.TrimSpace(e.Data.State.Why)
		if len(e.Data.State.Cooldowns) == 0 {
			meta.routerCooldowns = nil
			return
		}
		cds := make(map[string]piRouterCooldownMeta, len(e.Data.State.Cooldowns))
		for prov, cd := range e.Data.State.Cooldowns {
			if u, perr := time.Parse(time.RFC3339, strings.TrimSpace(cd.Until)); perr == nil {
				cds[strings.ToLower(strings.TrimSpace(prov))] = piRouterCooldownMeta{
					Until: u.UTC(),
					Kind:  strings.ToLower(strings.TrimSpace(cd.Kind)),
				}
			}
		}
		meta.routerCooldowns = cds
	}
}

func readPiSessionRuntimeMeta(path string) piSessionRuntimeMeta {
	if strings.TrimSpace(path) == "" {
		return piSessionRuntimeMeta{}
	}
	meta, _ := piSessionMetaCache.getOrLoad(path, func(cleanPath string, _ int64) (piSessionRuntimeMeta, bool) {
		var out piSessionRuntimeMeta
		f, r, err := readFileTailReader(cleanPath, inboxWorkerSessionTailBytes)
		if err != nil {
			return out, false
		}
		defer f.Close()
		br := bufio.NewReader(r)
		for {
			line, rerr := br.ReadBytes('\n')
			applyPiSessionMetaLine(&out, line)
			if rerr != nil {
				break
			}
		}
		return out, true
	})
	return meta
}

type rpcAutoRetryMeta struct {
	Active      bool
	Ended       bool
	Attempt     int
	MaxAttempts int
	DelayMs     int64
	ErrorMsg    string
	At          time.Time
}

func readRPCLatestAutoRetry(rpcID string) rpcAutoRetryMeta {
	if !rpcIDRE.MatchString(rpcID) {
		return rpcAutoRetryMeta{}
	}
	eventsPath := filepath.Join(rpcDir(rpcID), "events.jsonl")
	meta, _ := rpcAutoRetryCache.getOrLoad(eventsPath, func(cleanPath string, _ int64) (rpcAutoRetryMeta, bool) {
		var out rpcAutoRetryMeta
		f, r, err := readFileTailReader(cleanPath, inboxWorkerRPCEventsTailBytes)
		if err != nil {
			return out, false
		}
		defer f.Close()
		br := bufio.NewReader(r)
		for {
			line, rerr := br.ReadBytes('\n')
			if len(line) > 0 &&
				(bytes.Contains(line, []byte(`"auto_retry_start"`)) ||
					bytes.Contains(line, []byte(`"auto_retry_end"`)) ||
					bytes.Contains(line, []byte(`"agent_settled"`))) {
				var e struct {
					Type         string `json:"type"`
					Attempt      int    `json:"attempt"`
					MaxAttempts  int    `json:"maxAttempts"`
					DelayMs      int64  `json:"delayMs"`
					ErrorMessage string `json:"errorMessage"`
					QM           struct {
						At time.Time `json:"at"`
					} `json:"_quartermaster"`
				}
				if json.Unmarshal(line, &e) == nil {
					switch e.Type {
					case "auto_retry_start":
						out = rpcAutoRetryMeta{
							Active:      true,
							Ended:       false,
							Attempt:     e.Attempt,
							MaxAttempts: e.MaxAttempts,
							DelayMs:     e.DelayMs,
							ErrorMsg:    strings.TrimSpace(e.ErrorMessage),
							At:          e.QM.At,
						}
					case "auto_retry_end", "agent_settled":
						out = rpcAutoRetryMeta{Ended: true}
					}
				}
			}
			if rerr != nil {
				break
			}
		}
		return out, true
	})
	return meta
}

func pickWorkerModel(sessPhysP, sessPhysM, rpcP, rpcM, sessVirtP, sessVirtM string) (string, string) {
	candidates := [][2]string{
		{sessPhysP, sessPhysM},
		{rpcP, rpcM},
		{sessVirtP, sessVirtM},
	}
	for _, c := range candidates {
		if (c[0] != "" || c[1] != "") && !isVirtualModelProvider(c[0]) {
			return c[0], c[1]
		}
	}
	for _, c := range candidates {
		if c[0] != "" || c[1] != "" {
			return c[0], c[1]
		}
	}
	return "", ""
}

func buildActiveAutoRetryQuotaWait(retry rpcAutoRetryMeta, rpcSt rpcStatus, now time.Time) *inboxWorkerQuotaWait {
	kind, prefix, ok := classifyQuotaWaitError(retry.ErrorMsg)
	if !ok {
		kind, prefix = "retry", "retry backoff"
	} else if kind == "quota" {
		prefix = "quota retry"
	}
	var untilPtr *time.Time
	suffix := ""
	if retry.DelayMs > 0 {
		delay := time.Duration(retry.DelayMs) * time.Millisecond
		baseAt := retry.At
		if baseAt.IsZero() {
			baseAt = rpcSt.ActivityAt
		}
		if !baseAt.IsZero() {
			u := baseAt.Add(delay).UTC()
			if u.After(now) {
				untilPtr = &u
				suffix = formatCountdownDuration(u.Sub(now))
			}
		}
		if suffix == "" {
			suffix = formatCountdownDuration(delay)
		}
	}
	label := prefix
	if suffix != "" {
		label += " · " + suffix
	}
	reason := retry.ErrorMsg
	if reason == "" && retry.Attempt > 0 && retry.MaxAttempts > 0 {
		reason = fmt.Sprintf("auto-retry attempt %d/%d", retry.Attempt, retry.MaxAttempts)
	}
	return &inboxWorkerQuotaWait{
		Kind:   kind,
		Label:  label,
		Reason: reason,
		Until:  untilPtr,
	}
}

func buildStallBackoffQuotaWait(snap Snapshot, now time.Time) *inboxWorkerQuotaWait {
	if snap.StallNextAt.IsZero() || !snap.StallNextAt.After(now) {
		return nil
	}
	u := snap.StallNextAt.UTC()
	lbl := "retry backoff"
	if rem := formatCountdownDuration(u.Sub(now)); rem != "" {
		lbl += " · " + rem
	}
	reason := strings.TrimSpace(snap.StallError)
	if reason == "" {
		reason = "retry backoff scheduled"
	}
	return &inboxWorkerQuotaWait{
		Kind:   "backoff",
		Label:  lbl,
		Reason: reason,
		Until:  &u,
	}
}

func buildRouterCooldownQuotaWait(meta piSessionRuntimeMeta, activeProvider string, now time.Time) *inboxWorkerQuotaWait {
	if len(meta.routerCooldowns) == 0 {
		return nil
	}
	if strings.Contains(strings.ToLower(meta.routerWhy), "all-providers-cooled-down") {
		var earliest time.Time
		var earliestProv string
		for prov, cd := range meta.routerCooldowns {
			if cd.Kind != "quota" || !cd.Until.After(now) {
				continue
			}
			if earliest.IsZero() || cd.Until.Before(earliest) || (cd.Until.Equal(earliest) && prov < earliestProv) {
				earliest = cd.Until
				earliestProv = prov
			}
		}
		if !earliest.IsZero() {
			u := earliest.UTC()
			lbl := "quota cooldown"
			if rem := formatCountdownDuration(u.Sub(now)); rem != "" {
				lbl += " · " + rem
			}
			return &inboxWorkerQuotaWait{
				Kind:   "cooldown",
				Label:  lbl,
				Reason: "all routed providers in quota cooldown (earliest: " + earliestProv + ")",
				Until:  &u,
			}
		}
	}
	ap := strings.ToLower(strings.TrimSpace(activeProvider))
	if cd, ok := meta.routerCooldowns[ap]; ok && cd.Kind == "quota" && cd.Until.After(now) {
		u := cd.Until.UTC()
		lbl := "quota cooldown"
		if rem := formatCountdownDuration(u.Sub(now)); rem != "" {
			lbl += " · " + rem
		}
		return &inboxWorkerQuotaWait{
			Kind:   "cooldown",
			Label:  lbl,
			Reason: ap + " provider in quota cooldown",
			Until:  &u,
		}
	}
	return nil
}

func buildTurnQuotaWait(errText string, turnAt, now time.Time) *inboxWorkerQuotaWait {
	kind, prefix, ok := classifyQuotaWaitError(errText)
	if !ok {
		return nil
	}
	var untilPtr *time.Time
	lbl := prefix
	if !turnAt.IsZero() {
		if d, hasDur := parseQuotaResetDuration(errText); hasDur {
			u := turnAt.Add(d).UTC()
			if u.After(now) {
				untilPtr = &u
				if rem := formatCountdownDuration(u.Sub(now)); rem != "" {
					lbl += " · " + rem
				}
			}
		}
	}
	return &inboxWorkerQuotaWait{
		Kind:   kind,
		Label:  lbl,
		Reason: errText,
		Until:  untilPtr,
	}
}

// inspectWorkerRuntime reads strictly live, non-blocking RPC status, pi session
// metadata, and ticker backoff state to project an active worker's model/provider
// and quota/cooldown wait indicator. Never fabricates values when absent.
func inspectWorkerRuntime(th Thread, snap Snapshot, now time.Time) inboxWorkerRuntime {
	if th.Agent == nil {
		if th.Bead.Status == StatusInProgress {
			if qw := buildStallBackoffQuotaWait(snap, now); qw != nil {
				return sanitizeWorkerRuntime(inboxWorkerRuntime{QuotaWait: qw})
			}
		}
		return inboxWorkerRuntime{}
	}

	var rpcSt rpcStatus
	var rpcID string
	if id, ok := rpcAgentID(th.Agent.PaneID); ok {
		rpcID = id
	} else if th.Agent.Backend == rpcBackend && rpcExists(th.Bead.ID) {
		rpcID = th.Bead.ID
	}
	hasRPC := false
	if rpcID != "" {
		statusPath := filepath.Join(rpcDir(rpcID), "status.json")
		if loaded, ok := rpcStatusFileCache.getOrLoad(statusPath, func(cleanPath string, _ int64) (rpcStatus, bool) {
			var st rpcStatus
			if rpcLoad(cleanPath, &st) != nil {
				return st, false
			}
			return st, true
		}); ok {
			rpcSt = loaded
			hasRPC = true
		}
	}

	var sessMeta piSessionRuntimeMeta
	sessPath := piSessionFile(th.Agent)
	if sessPath == "" && hasRPC {
		if sf := strings.TrimSpace(rpcSt.SessionFile); filepath.IsAbs(sf) {
			sessPath = sf
		}
	}
	if sessPath != "" {
		sessMeta = readPiSessionRuntimeMeta(sessPath)
	}

	provider, model := pickWorkerModel(
		sessMeta.lastPhysProvider, sessMeta.lastPhysModel,
		strings.TrimSpace(rpcSt.Provider), strings.TrimSpace(rpcSt.Model),
		sessMeta.lastVirtProvider, sessMeta.lastVirtModel,
	)

	var qw *inboxWorkerQuotaWait
	if hasRPC && (strings.EqualFold(strings.TrimSpace(rpcSt.Current), "auto retry start") ||
		strings.EqualFold(strings.TrimSpace(rpcSt.Activity), "auto retry start")) {
		retry := readRPCLatestAutoRetry(rpcID)
		if retry.Active || (!retry.Ended && strings.EqualFold(strings.TrimSpace(rpcSt.Current), "auto retry start")) {
			qw = buildActiveAutoRetryQuotaWait(retry, rpcSt, now)
		}
	}
	if qw == nil {
		qw = buildStallBackoffQuotaWait(snap, now)
	}
	if qw == nil {
		qw = buildRouterCooldownQuotaWait(sessMeta, provider, now)
	}
	if qw == nil && th.Agent.Status != "working" {
		turn := th.Turn
		if turn == nil {
			turn = sessMeta.lastTurn
		}
		if turn != nil && turn.Failed() {
			qw = buildTurnQuotaWait(turn.Error, turn.At, now)
		}
		if qw == nil && hasRPC && rpcSt.Error != "" {
			qw = buildTurnQuotaWait(rpcSt.Error, rpcSt.Updated, now)
		}
	}

	return sanitizeWorkerRuntime(inboxWorkerRuntime{
		Provider:  provider,
		Model:     model,
		QuotaWait: qw,
	})
}

func buildInboxRowDetails(th Thread) inboxRowDetails {
	return buildInboxRowDetailsWithRuntime(th, inboxWorkerRuntime{})
}

func buildInboxRowDetailsWithRuntime(th Thread, rawRT inboxWorkerRuntime) inboxRowDetails {
	return buildInboxRowDetailsWithRuntimeAndMilestones(th, rawRT, loadMilestones(th.Bead.ID, inboxRowMaxMilestones))
}

func buildInboxRowDetailsWithRuntimeAndMilestones(th Thread, rawRT inboxWorkerRuntime, rawMilestones []tapMilestoneCard) inboxRowDetails {
	rt := sanitizeWorkerRuntime(rawRT)
	return inboxRowDetails{
		Repo:           threadRepoName(th),
		WorkerSummary:  buildWorkerSummary(th),
		WorkerProvider: rt.Provider,
		WorkerModel:    rt.Model,
		QuotaWait:      rt.QuotaWait,
		RecentNotes:    buildRecentNoteSnippets(th.Bead.Notes, inboxRowMaxNotes),
		Milestones:     buildRowMilestonesFromRaw(rawMilestones, inboxRowMaxMilestones),
		PRChecks:       buildPRChecksSummary(th),
	}
}

func delegationAskBead(d inboxDelegation) string {
	if b := strings.TrimSpace(d.Bead); b != "" {
		return b
	}
	for _, b := range d.Beads {
		if trimmed := strings.TrimSpace(b); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func questionRepoName(th Thread, ev *inboxEvidence) string {
	repo := repoShortName(beadRepoLabel(th.Bead))
	if repo == "" && ev != nil && ev.PRURL != "" {
		repo = repoFromPRURL(ev.PRURL)
	}
	if repo == "" && th.PR != nil {
		repo = repoFromPRURL(th.PR.URL)
	}
	return sanitizeDeskSnippet(repo, 64)
}

func enrichDelegationContext(dlgs []inboxDelegation, repoByBead map[string]string, prByBead map[string]PR) {
	if len(dlgs) == 0 {
		return
	}
	for i := range dlgs {
		candidates := make([]string, 0, 1+len(dlgs[i].Beads))
		if dlgs[i].Bead != "" {
			candidates = append(candidates, dlgs[i].Bead)
		}
		candidates = append(candidates, dlgs[i].Beads...)
		for _, bid := range candidates {
			if dlgs[i].Repo == "" && repoByBead[bid] != "" {
				dlgs[i].Repo = repoByBead[bid]
			}
			if dlgs[i].PRNumber == 0 && dlgs[i].PRURL == "" {
				if pr, ok := prByBead[bid]; ok {
					dlgs[i].PRNumber = pr.Number
					if isSafeHTTPURL(pr.URL) {
						dlgs[i].PRURL = pr.URL
					}
				}
			}
		}
	}
}

type rowDetailsView struct {
	DomID          string
	WorkerSummary  string
	WorkerProvider string
	WorkerModel    string
	QuotaWait      *inboxWorkerQuotaWait
	PRNumber       int
	PRURL          string
	Checks         string
	ReviewState    string
	PRChecks       *inboxPRChecksSummary
	Milestones     []inboxRowMilestone
	RecentNotes    []string
	HasDetails     bool
}

func rowDetailsFor(section string, idx int, item any) rowDetailsView {
	v := rowDetailsView{
		DomID: "row-details-" + section + "-" + strconv.Itoa(idx),
	}
	switch it := item.(type) {
	case inboxInProgressItem:
		v.WorkerSummary = it.WorkerSummary
		v.WorkerProvider = it.WorkerProvider
		v.WorkerModel = it.WorkerModel
		v.QuotaWait = it.QuotaWait
		v.PRNumber = it.PRNumber
		v.PRURL = it.PRURL
		v.Checks = it.Checks
		v.ReviewState = it.ReviewState
		v.PRChecks = it.PRChecks
		v.Milestones = it.Milestones
		v.RecentNotes = it.RecentNotes
	case inboxFleetThread:
		v.WorkerSummary = it.WorkerSummary
		v.WorkerProvider = it.WorkerProvider
		v.WorkerModel = it.WorkerModel
		v.QuotaWait = it.QuotaWait
		v.PRNumber = it.PRNumber
		v.PRURL = it.PRURL
		v.Checks = it.Checks
		v.ReviewState = it.ReviewState
		v.PRChecks = it.PRChecks
		v.Milestones = it.Milestones
		v.RecentNotes = it.RecentNotes
	}
	v.HasDetails = v.WorkerSummary != "" ||
		v.WorkerProvider != "" ||
		v.WorkerModel != "" ||
		v.QuotaWait != nil ||
		v.PRChecks != nil ||
		v.Checks != "" ||
		v.PRNumber > 0 ||
		len(v.Milestones) > 0 ||
		len(v.RecentNotes) > 0
	return v
}

func buildInboxFleetThread(th Thread, now time.Time) (inboxFleetThread, Group) {
	return buildInboxFleetThreadWithProgress(th, nil, now)
}

func buildInboxFleetThreadWithProgress(th Thread, prog *ChildProgress, now time.Time) (inboxFleetThread, Group) {
	return buildInboxFleetThreadWithDetails(th, prog, buildInboxRowDetails(th), now)
}

func buildInboxFleetThreadWithDetails(th Thread, prog *ChildProgress, details inboxRowDetails, now time.Time) (inboxFleetThread, Group) {
	ds := th.derived()
	grp := ds.group()
	ages := computeBeadAges(th.Bead, now)
	stage := ""
	var childProg *ChildProgress
	if prog != nil && prog.Total > 0 {
		cp := *prog
		childProg = &cp
	} else if th.Bead.Status == StatusInProgress {
		stage = lifecycleStage(th)
	}
	item := inboxFleetThread{
		Bead:           th.Bead.ID,
		Title:          th.Bead.Title,
		Priority:       th.Bead.Priority,
		Status:         th.Bead.Status,
		Group:          sectionName(grp),
		StateKind:      string(ds.Kind),
		Waiting:        string(ds.Waiting),
		Gate:           string(ds.Gate),
		Stage:          stage,
		Age:            ages.Waiting,
		OpenAge:        ages.Open,
		UpdatedAt:      th.Bead.UpdatedAt,
		Level:          th.Level,
		WorkerProvider: details.WorkerProvider,
		WorkerModel:    details.WorkerModel,
		QuotaWait:      details.QuotaWait,
		RollingOut:     ds.RollingOut,
		Stale:          ds.stale(now),
		Repo:           details.Repo,
		WorkerSummary:  details.WorkerSummary,
		RecentNotes:    slices.Clone(details.RecentNotes),
		Milestones:     slices.Clone(details.Milestones),
		PRChecks:       details.PRChecks,
		ChildProgress:  childProg,
		groupRank:      fleetGroupRank(grp),
	}
	if th.Agent != nil {
		item.AgentKind = th.Agent.Kind
		item.AgentStatus = th.Agent.Status
	}
	if th.PR != nil {
		item.PRNumber = th.PR.Number
		if isSafeHTTPURL(th.PR.URL) {
			item.PRURL = th.PR.URL
		}
		item.Checks = sanitizeDeskSnippet(checkSummary(th.Checks), inboxRowSummaryMaxRunes)
		item.ReviewState = approval(th.PR)
	}
	return item, grp
}

func buildInboxInProgressItem(th Thread, prog *ChildProgress, now time.Time) inboxInProgressItem {
	return buildInboxInProgressItemWithDetails(th, prog, buildInboxRowDetails(th), now)
}

func buildInboxInProgressItemWithDetails(th Thread, prog *ChildProgress, details inboxRowDetails, now time.Time) inboxInProgressItem {
	ds := th.derived()
	grp := ds.group()
	ages := computeBeadAges(th.Bead, now)
	stage := ""
	var childProg *ChildProgress
	if prog != nil && prog.Total > 0 {
		cp := *prog
		childProg = &cp
	} else {
		stage = lifecycleStage(th)
	}
	item := inboxInProgressItem{
		Bead:           th.Bead.ID,
		Title:          th.Bead.Title,
		Priority:       th.Bead.Priority,
		Status:         th.Bead.Status,
		Group:          sectionName(grp),
		Stage:          stage,
		Age:            ages.Waiting,
		OpenAge:        ages.Open,
		UpdatedAt:      th.Bead.UpdatedAt,
		Level:          th.Level,
		WorkerProvider: details.WorkerProvider,
		WorkerModel:    details.WorkerModel,
		QuotaWait:      details.QuotaWait,
		Repo:           details.Repo,
		WorkerSummary:  details.WorkerSummary,
		RecentNotes:    slices.Clone(details.RecentNotes),
		Milestones:     slices.Clone(details.Milestones),
		PRChecks:       details.PRChecks,
		ChildProgress:  childProg,
		effectiveAt:    effectiveBeadTime(th.Bead),
	}
	if th.Agent != nil {
		item.AgentKind = th.Agent.Kind
		item.AgentStatus = th.Agent.Status
	}
	if th.PR != nil {
		item.PRNumber = th.PR.Number
		if isSafeHTTPURL(th.PR.URL) {
			item.PRURL = th.PR.URL
		}
		item.Checks = sanitizeDeskSnippet(checkSummary(th.Checks), inboxRowSummaryMaxRunes)
		item.ReviewState = approval(th.PR)
	}
	return item
}

func sortInboxInProgress(items []inboxInProgressItem) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if pa, pb := normalizePriority(a.Priority), normalizePriority(b.Priority); pa != pb {
			return pa < pb
		}
		if !a.effectiveAt.Equal(b.effectiveAt) {
			if a.effectiveAt.IsZero() {
				return false
			}
			if b.effectiveAt.IsZero() {
				return true
			}
			return a.effectiveAt.After(b.effectiveAt)
		}
		return a.Bead < b.Bead
	})
}

func buildInboxStaleTriageItems(items []StaleTriageItem) []inboxStaleTriageItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]inboxStaleTriageItem, 0, len(items))
	for _, it := range items {
		row := inboxStaleTriageItem{
			Bead:      it.Bead.ID,
			Title:     it.Bead.Title,
			Priority:  it.Bead.Priority,
			Status:    it.Bead.Status,
			Group:     sectionName(it.Group),
			Signal:    it.Signal,
			Reason:    it.Reason,
			Age:       it.Age,
			OpenAge:   it.OpenAge,
			AgeDays:   it.AgeDays,
			UpdatedAt: it.UpdatedAt,
			CreatedAt: it.CreatedAt,
		}
		if it.Thread.PR != nil {
			row.PRNumber = it.Thread.PR.Number
			if isSafeHTTPURL(it.Thread.PR.URL) {
				row.PRURL = it.Thread.PR.URL
			}
		} else if len(it.Thread.Merged) > 0 {
			row.PRNumber = it.Thread.Merged[0].Number
			if isSafeHTTPURL(it.Thread.Merged[0].URL) {
				row.PRURL = it.Thread.Merged[0].URL
			}
		}
		out = append(out, row)
	}
	return out
}

func recordFleetCount(counts *inboxFleetCounts, grp Group) {
	counts.TotalThreads++
	switch grp {
	case GroupNeedsYou:
		counts.Waiting++
	case GroupWorking:
		counts.Working++
	case GroupReady:
		counts.Ready++
	case GroupFailing:
		counts.Failing++
	case GroupReview:
		counts.Review++
	case GroupBlocked:
		counts.Blocked++
	case sectionNext, sectionBacklog:
		counts.Queued++
	}
}

func sortInboxFleet(items []inboxFleetThread) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].groupRank != items[j].groupRank {
			return items[i].groupRank < items[j].groupRank
		}
		return items[i].Bead < items[j].Bead
	})
}

func delegationBadgeTone(state string, canceled bool) string {
	if canceled {
		return "crit"
	}
	switch strings.ToLower(strings.TrimSpace(state)) {
	case DelegationRunning:
		return "med"
	case DelegationParked:
		return "warn"
	case DelegationDone:
		return "ok"
	case DelegationNeedsTJ:
		return "high"
	case DelegationBlocked:
		return "crit"
	default:
		return ""
	}
}

func fleetGroupBadgeTone(group string) string {
	switch strings.ToLower(strings.TrimSpace(group)) {
	case "needs you", "needs_you":
		return "high"
	case "failing", "blocked":
		return "crit"
	case "ready", "merged":
		return "ok"
	case "working", "rolling out", "review":
		return "med"
	default:
		return ""
	}
}

func shortDisplayID(s string) string {
	if len(s) > 14 {
		return s[:14]
	}
	return s
}
