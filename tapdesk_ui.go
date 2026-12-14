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

// Embedded Web UI and PWA assets served on the Tailnet-authenticated /inbox
// server with zero external CDN, font, script, or stylesheet dependencies.

//go:embed web/inbox/inbox.css
var tapInboxEmbeddedCSS string

//go:embed web/inbox/markdown.js
var tapInboxEmbeddedMarkdownJS string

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
// in /inbox HTML <head>. Framing denial (frame-ancestors 'none' and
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
	return template.JS(tapInboxEmbeddedMarkdownJS + "\n" + tapInboxEmbeddedJS)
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

type inboxFleetThread struct {
	Bead        string `json:"bead"`
	Title       string `json:"title"`
	Status      string `json:"status"`
	Group       string `json:"group"`
	StateKind   string `json:"state_kind"`
	Waiting     string `json:"waiting,omitempty"`
	Gate        string `json:"gate,omitempty"`
	Level       string `json:"level,omitempty"`
	AgentKind   string `json:"agent_kind,omitempty"`
	AgentStatus string `json:"agent_status,omitempty"`
	PRNumber    int    `json:"pr_number,omitempty"`
	PRURL       string `json:"pr_url,omitempty"`
	Checks      string `json:"checks,omitempty"`
	ReviewState string `json:"review_state,omitempty"`
	RollingOut  bool   `json:"rolling_out,omitempty"`
	Stale       bool   `json:"stale,omitempty"`

	groupRank int `json:"-"`
}

type inboxFleetCounts struct {
	ActiveDelegations int `json:"active_delegations,omitempty"`
	ParkedDelegations int `json:"parked_delegations,omitempty"`
	RecentDelegations int `json:"recent_delegations,omitempty"`
	Working           int `json:"working,omitempty"`
	Waiting           int `json:"waiting,omitempty"`
	Ready             int `json:"ready,omitempty"`
	Failing           int `json:"failing,omitempty"`
	Review            int `json:"review,omitempty"`
	Blocked           int `json:"blocked,omitempty"`
	Queued            int `json:"queued,omitempty"`
	TotalThreads      int `json:"total_threads,omitempty"`
}

func (s *tapServer) collectInboxDelegations() ([]inboxDelegation, int, int, int, error) {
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
	if deskEvs, derr := readDeskEvents(); derr == nil {
		for _, e := range deskEvs {
			if deskDelegationResult(e.Kind) && e.DelegationID != "" {
				unackedResults[e.DelegationID] = true
			}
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
	ds := th.derived()
	grp := ds.group()
	item := inboxFleetThread{
		Bead:       th.Bead.ID,
		Title:      th.Bead.Title,
		Status:     th.Bead.Status,
		Group:      sectionName(grp),
		StateKind:  string(ds.Kind),
		Waiting:    string(ds.Waiting),
		Gate:       string(ds.Gate),
		Level:      th.Level,
		RollingOut: ds.RollingOut,
		Stale:      ds.stale(now),
		groupRank:  fleetGroupRank(grp),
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
