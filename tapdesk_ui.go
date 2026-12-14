package main

import (
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"html/template"
	"net/http"
	"net/url"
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

//go:embed web/inbox/keybinds.js
var tapInboxEmbeddedKeybindsJS string

//go:embed web/inbox/filters.js
var tapInboxEmbeddedFiltersJS string

//go:embed web/inbox/autonomy_menu.js
var tapInboxEmbeddedAutonomyMenuJS string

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
		"'; connect-src 'self'; img-src 'self' data:; manifest-src 'self'; font-src 'none'; object-src 'none'; base-uri 'self'; form-action 'self'"
}

func tapInboxInlineCSS() template.CSS {
	return template.CSS(tapInboxEmbeddedCSS)
}

func tapInboxInlineJS() template.JS {
	return template.JS(tapInboxEmbeddedMarkdownJS + "\n" + tapInboxEmbeddedKeybindsJS + "\n" + tapInboxEmbeddedFiltersJS + "\n" + tapInboxEmbeddedAutonomyMenuJS + "\n" + tapInboxEmbeddedJS + "\n" + tapWebAuthnEmbeddedJS)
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
)

var reTapPathSecret = regexp.MustCompile(`/tap/[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)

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
	Repo          string
	WorkerSummary string
	RecentNotes   []string
	Milestones    []inboxRowMilestone
	PRChecks      *inboxPRChecksSummary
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
	Bead          string                `json:"bead"`
	Title         string                `json:"title"`
	Priority      int                   `json:"priority"`
	Status        string                `json:"status"`
	Group         string                `json:"group"`
	StateKind     string                `json:"state_kind"`
	Waiting       string                `json:"waiting,omitempty"`
	Gate          string                `json:"gate,omitempty"`
	Stage         string                `json:"stage,omitempty"`
	Age           string                `json:"age,omitempty"`
	OpenAge       string                `json:"open_age,omitempty"`
	UpdatedAt     time.Time             `json:"updated_at,omitempty"`
	Level         string                `json:"level,omitempty"`
	Autonomy      *inboxTaskAutonomy    `json:"autonomy,omitempty"`
	AgentKind     string                `json:"agent_kind,omitempty"`
	AgentStatus   string                `json:"agent_status,omitempty"`
	PRNumber      int                   `json:"pr_number,omitempty"`
	PRURL         string                `json:"pr_url,omitempty"`
	Checks        string                `json:"checks,omitempty"`
	ReviewState   string                `json:"review_state,omitempty"`
	RollingOut    bool                  `json:"rolling_out,omitempty"`
	Stale         bool                  `json:"stale,omitempty"`
	Repo          string                `json:"repo,omitempty"`
	WorkerSummary string                `json:"worker_summary,omitempty"`
	RecentNotes   []string              `json:"recent_notes,omitempty"`
	Milestones    []inboxRowMilestone   `json:"milestones,omitempty"`
	PRChecks      *inboxPRChecksSummary `json:"pr_checks,omitempty"`
	ChildProgress *ChildProgress        `json:"child_progress,omitempty"`

	groupRank int `json:"-"`
}

type inboxInProgressItem struct {
	Bead          string                `json:"bead"`
	Title         string                `json:"title"`
	Priority      int                   `json:"priority"`
	Status        string                `json:"status"`
	Group         string                `json:"group"`
	Stage         string                `json:"stage,omitempty"`
	Age           string                `json:"age,omitempty"`
	OpenAge       string                `json:"open_age,omitempty"`
	UpdatedAt     time.Time             `json:"updated_at,omitempty"`
	Level         string                `json:"level,omitempty"`
	Autonomy      *inboxTaskAutonomy    `json:"autonomy,omitempty"`
	AgentKind     string                `json:"agent_kind,omitempty"`
	AgentStatus   string                `json:"agent_status,omitempty"`
	PRNumber      int                   `json:"pr_number,omitempty"`
	PRURL         string                `json:"pr_url,omitempty"`
	Checks        string                `json:"checks,omitempty"`
	ReviewState   string                `json:"review_state,omitempty"`
	Repo          string                `json:"repo,omitempty"`
	WorkerSummary string                `json:"worker_summary,omitempty"`
	RecentNotes   []string              `json:"recent_notes,omitempty"`
	Milestones    []inboxRowMilestone   `json:"milestones,omitempty"`
	PRChecks      *inboxPRChecksSummary `json:"pr_checks,omitempty"`
	ChildProgress *ChildProgress        `json:"child_progress,omitempty"`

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
	if len(all) == 0 {
		return nil, 0, 0, 0, nil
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
	return out, len(active), len(parked), len(recent), nil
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
// delegation results (delegation_done / delegation_failed) for the /inbox
// handoff strip, excluding raw decision_needed events that already appear in
// Needs You cards.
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
	s = reTapPathSecret.ReplaceAllString(s, "/tap/[REDACTED]")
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
	raw := loadMilestones(beadID, limit)
	if len(raw) == 0 {
		return nil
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

func buildInboxRowDetails(th Thread) inboxRowDetails {
	return inboxRowDetails{
		Repo:          threadRepoName(th),
		WorkerSummary: buildWorkerSummary(th),
		RecentNotes:   buildRecentNoteSnippets(th.Bead.Notes, inboxRowMaxNotes),
		Milestones:    buildRowMilestones(th.Bead.ID, inboxRowMaxMilestones),
		PRChecks:      buildPRChecksSummary(th),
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
	DomID         string
	WorkerSummary string
	PRNumber      int
	PRURL         string
	Checks        string
	ReviewState   string
	PRChecks      *inboxPRChecksSummary
	Milestones    []inboxRowMilestone
	RecentNotes   []string
	HasDetails    bool
}

func rowDetailsFor(section string, idx int, item any) rowDetailsView {
	v := rowDetailsView{
		DomID: "row-details-" + section + "-" + strconv.Itoa(idx),
	}
	switch it := item.(type) {
	case inboxInProgressItem:
		v.WorkerSummary = it.WorkerSummary
		v.PRNumber = it.PRNumber
		v.PRURL = it.PRURL
		v.Checks = it.Checks
		v.ReviewState = it.ReviewState
		v.PRChecks = it.PRChecks
		v.Milestones = it.Milestones
		v.RecentNotes = it.RecentNotes
	case inboxFleetThread:
		v.WorkerSummary = it.WorkerSummary
		v.PRNumber = it.PRNumber
		v.PRURL = it.PRURL
		v.Checks = it.Checks
		v.ReviewState = it.ReviewState
		v.PRChecks = it.PRChecks
		v.Milestones = it.Milestones
		v.RecentNotes = it.RecentNotes
	}
	v.HasDetails = v.WorkerSummary != "" ||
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
		Bead:          th.Bead.ID,
		Title:         th.Bead.Title,
		Priority:      th.Bead.Priority,
		Status:        th.Bead.Status,
		Group:         sectionName(grp),
		StateKind:     string(ds.Kind),
		Waiting:       string(ds.Waiting),
		Gate:          string(ds.Gate),
		Stage:         stage,
		Age:           ages.Waiting,
		OpenAge:       ages.Open,
		UpdatedAt:     th.Bead.UpdatedAt,
		Level:         th.Level,
		RollingOut:    ds.RollingOut,
		Stale:         ds.stale(now),
		Repo:          details.Repo,
		WorkerSummary: details.WorkerSummary,
		RecentNotes:   slices.Clone(details.RecentNotes),
		Milestones:    slices.Clone(details.Milestones),
		PRChecks:      details.PRChecks,
		ChildProgress: childProg,
		groupRank:     fleetGroupRank(grp),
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
		Bead:          th.Bead.ID,
		Title:         th.Bead.Title,
		Priority:      th.Bead.Priority,
		Status:        th.Bead.Status,
		Group:         sectionName(grp),
		Stage:         stage,
		Age:           ages.Waiting,
		OpenAge:       ages.Open,
		UpdatedAt:     th.Bead.UpdatedAt,
		Level:         th.Level,
		Repo:          details.Repo,
		WorkerSummary: details.WorkerSummary,
		RecentNotes:   slices.Clone(details.RecentNotes),
		Milestones:    slices.Clone(details.Milestones),
		PRChecks:      details.PRChecks,
		ChildProgress: childProg,
		effectiveAt:   effectiveBeadTime(th.Bead),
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
