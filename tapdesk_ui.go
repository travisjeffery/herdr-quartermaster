package main

import (
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"html/template"
	"net/http"
	"slices"
	"sort"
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
	return template.JS(tapInboxEmbeddedMarkdownJS + "\n" + tapInboxEmbeddedKeybindsJS + "\n" + tapInboxEmbeddedJS + "\n" + tapWebAuthnEmbeddedJS)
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

const inboxMaxRecentTerminalDelegations = 12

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
	Bead          string         `json:"bead"`
	Title         string         `json:"title"`
	Priority      int            `json:"priority"`
	Status        string         `json:"status"`
	Group         string         `json:"group"`
	StateKind     string         `json:"state_kind"`
	Waiting       string         `json:"waiting,omitempty"`
	Gate          string         `json:"gate,omitempty"`
	Stage         string         `json:"stage,omitempty"`
	Age           string         `json:"age,omitempty"`
	OpenAge       string         `json:"open_age,omitempty"`
	UpdatedAt     time.Time      `json:"updated_at,omitempty"`
	Level         string         `json:"level,omitempty"`
	AgentKind     string         `json:"agent_kind,omitempty"`
	AgentStatus   string         `json:"agent_status,omitempty"`
	PRNumber      int            `json:"pr_number,omitempty"`
	PRURL         string         `json:"pr_url,omitempty"`
	Checks        string         `json:"checks,omitempty"`
	ReviewState   string         `json:"review_state,omitempty"`
	RollingOut    bool           `json:"rolling_out,omitempty"`
	Stale         bool           `json:"stale,omitempty"`
	ChildProgress *ChildProgress `json:"child_progress,omitempty"`

	groupRank int `json:"-"`
}

type inboxInProgressItem struct {
	Bead          string         `json:"bead"`
	Title         string         `json:"title"`
	Priority      int            `json:"priority"`
	Status        string         `json:"status"`
	Group         string         `json:"group"`
	Stage         string         `json:"stage,omitempty"`
	Age           string         `json:"age,omitempty"`
	OpenAge       string         `json:"open_age,omitempty"`
	UpdatedAt     time.Time      `json:"updated_at,omitempty"`
	Level         string         `json:"level,omitempty"`
	AgentKind     string         `json:"agent_kind,omitempty"`
	AgentStatus   string         `json:"agent_status,omitempty"`
	PRNumber      int            `json:"pr_number,omitempty"`
	PRURL         string         `json:"pr_url,omitempty"`
	Checks        string         `json:"checks,omitempty"`
	ReviewState   string         `json:"review_state,omitempty"`
	ChildProgress *ChildProgress `json:"child_progress,omitempty"`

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

func buildInboxFleetThread(th Thread, now time.Time) (inboxFleetThread, Group) {
	return buildInboxFleetThreadWithProgress(th, nil, now)
}

func buildInboxFleetThreadWithProgress(th Thread, prog *ChildProgress, now time.Time) (inboxFleetThread, Group) {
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
		item.Checks = checkSummary(th.Checks)
		item.ReviewState = approval(th.PR)
	}
	return item, grp
}

func buildInboxInProgressItem(th Thread, prog *ChildProgress, now time.Time) inboxInProgressItem {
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
		item.Checks = checkSummary(th.Checks)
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
