package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Tailnet Desk Web UI: a bookmarkable, mobile-first web view (/desk, with
// authenticated /inbox -> /desk redirects) and JSON snapshot (/desk.json and
// legacy /inbox.json) served on Quartermaster's existing Tailscale-bound tap
// server (tap.go). Every route enforces the exact same fail-closed auth guard
// (tailnet IP + `tailscale whois` + [tap] devices allowlist), GET never
// mutates state, and every actionable tap/approval routes through confirm+POST
// with signed one-time nonces.

const (
	tapKindPlan           = "plan"
	tapKindDistill        = "distill"
	inboxMaxMilestones    = 8
	inboxSSRInitialWindow = 40
	planPostMaxBytes      = 32 * 1024
)

// tapInboxEnv supplies the read-only live sources rendered on /desk,
// /desk.json, and /inbox.json. Tests replace it with deterministic fakes.
type tapInboxEnv struct {
	active                    func() ([]Bead, error)
	nonClosed                 func() ([]Bead, error)
	deriveActiveFromNonClosed bool
	closed                    func() ([]Bead, error)
	inbox                     func() ([]InboxItem, error)
	agents                    func() ([]Agent, error)
	loadState                 func() TickerState
	loadSnooze                func() SnoozeState
	listDelegations           func() ([]Delegation, error)
	workerRuntime             func(th Thread, snap Snapshot, now time.Time) inboxWorkerRuntime
	distill                   *distillEnv
	showTask                  func(ctx context.Context, id string) (tapTaskRecord, error)
	resolveTasks              func(ctx context.Context, ids []string) (map[string]deskResolvedTask, error)
	addTaskNote               func(ctx context.Context, id, actor, body string) error
	cardReader                func(ctx context.Context) *inboxCardReader
}

func liveTapInboxEnv(cfg Config, h Herdr) *tapInboxEnv {
	bd := Beads{}
	hh := h.on(cfg.coordSocket())
	dEnv := liveDistillEnv(cfg)
	return &tapInboxEnv{
		active:                    bd.Active,
		nonClosed:                 bd.NonClosed,
		deriveActiveFromNonClosed: true,
		closed: func() ([]Bead, error) {
			return bd.list("--status", StatusClosed, "--brief")
		},
		inbox: readInbox,
		agents: func() ([]Agent, error) {
			agents, _, err := hh.observedAgents()
			return agents, err
		},
		loadState: func() TickerState {
			st := loadState()
			loadVerifyStateInto(&st)
			return st
		},
		loadSnooze:      loadSnoozeState,
		listDelegations: ListDelegations,
		workerRuntime:   inspectWorkerRuntime,
		distill:         &dEnv,
		showTask: func(ctx context.Context, id string) (tapTaskRecord, error) {
			return liveShowTaskRecord(ctx, cfg, id)
		},
		resolveTasks: func(ctx context.Context, ids []string) (map[string]deskResolvedTask, error) {
			return liveResolveTasks(ctx, cfg, ids)
		},
		addTaskNote: func(ctx context.Context, id, actor, body string) error {
			return liveAddTaskNote(ctx, cfg, id, actor, body)
		},
	}
}

// Structured card schema stored under <state dir>/cards/<bead>/question.json
// and <state dir>/cards/<bead>/milestones.jsonl. Missing or malformed files
// fall back cleanly to bd notes and never break /inbox.

type tapQuestionCard struct {
	Version        int                    `json:"version"`
	Bead           string                 `json:"bead"`
	CreatedAt      string                 `json:"created_at,omitempty"`
	Hash           string                 `json:"hash,omitempty"`
	Question       string                 `json:"question"`
	Details        string                 `json:"details,omitempty"`
	Critical       bool                   `json:"critical,omitempty"`
	Class          *int                   `json:"class,omitempty"`
	ClassReason    string                 `json:"class_reason,omitempty"`
	Recommendation *tapCardRecommendation `json:"recommendation,omitempty"`
	Options        []tapCardOption        `json:"options,omitempty"`
	Evidence       *tapCardEvidence       `json:"evidence,omitempty"`
}

type tapCardRecommendation struct {
	Option    int    `json:"option"`
	Rationale string `json:"rationale,omitempty"`
}

type tapCardOption struct {
	Number      int    `json:"number"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Class       *int   `json:"class,omitempty"`
}

type tapCardEvidence struct {
	PRURL        string          `json:"pr_url,omitempty"`
	PlanDigest   string          `json:"plan_digest,omitempty"`
	RunURLs      []string        `json:"run_urls,omitempty"`
	CostEstimate string          `json:"cost_estimate,omitempty"`
	IaC          *tapIaCEvidence `json:"iac,omitempty"`
	Links        []tapCardLink   `json:"links,omitempty"`
}

type tapIaCEvidence struct {
	Tool    string `json:"tool,omitempty"`
	Target  string `json:"target,omitempty"`
	Create  int    `json:"create"`
	Update  int    `json:"update"`
	Replace int    `json:"replace"`
	Delete  int    `json:"delete"`
	Summary string `json:"summary,omitempty"`
	Excerpt string `json:"excerpt,omitempty"`
}

type tapCardLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type tapMilestoneCard struct {
	Version  int            `json:"version"`
	At       string         `json:"at,omitempty"`
	Bead     string         `json:"bead,omitempty"`
	Phase    string         `json:"phase,omitempty"`
	Status   string         `json:"status,omitempty"`
	Summary  string         `json:"summary"`
	Evidence map[string]any `json:"evidence,omitempty"`
}

func tapCardsDir() string             { return filepath.Join(stateDir(), "cards") }
func tapBeadCardDir(id string) string { return filepath.Join(tapCardsDir(), id) }

func normalizeTapQuestionCard(id string, card tapQuestionCard) (*tapQuestionCard, bool) {
	if card.Version != 0 && card.Version != 1 {
		return nil, false
	}
	if card.Bead != "" && card.Bead != id {
		return nil, false
	}
	if strings.TrimSpace(card.Question) == "" {
		return nil, false
	}
	if card.Class != nil && (*card.Class < 0 || *card.Class > 9) {
		card.Class = nil
	}
	for i := range card.Options {
		if card.Options[i].Class != nil && (*card.Options[i].Class < 0 || *card.Options[i].Class > 9) {
			card.Options[i].Class = nil
		}
	}
	return &card, true
}

func loadQuestionCardFromPG(rt *pgRuntime, id string) (*tapQuestionCard, bool) {
	sc, found, gerr := rt.ops.GetQuestionCard(context.Background(), id)
	if gerr != nil || !found {
		return nil, false
	}
	card, cerr := storeConvert[tapQuestionCard](sc)
	if cerr != nil {
		return nil, false
	}
	return normalizeTapQuestionCard(id, card)
}

func cloneTapCardRecommendation(rec *tapCardRecommendation) *tapCardRecommendation {
	if rec == nil {
		return nil
	}
	cp := *rec
	return &cp
}

func cloneTapQuestionCard(card *tapQuestionCard) *tapQuestionCard {
	if card == nil {
		return nil
	}
	cp := *card
	if card.Class != nil {
		v := *card.Class
		cp.Class = &v
	}
	cp.Recommendation = cloneTapCardRecommendation(card.Recommendation)
	if len(card.Options) > 0 {
		cp.Options = make([]tapCardOption, len(card.Options))
		for i, opt := range card.Options {
			cpOpt := opt
			if opt.Class != nil {
				v := *opt.Class
				cpOpt.Class = &v
			}
			cp.Options[i] = cpOpt
		}
	}
	if card.Evidence != nil {
		ev := *card.Evidence
		if len(card.Evidence.RunURLs) > 0 {
			ev.RunURLs = slices.Clone(card.Evidence.RunURLs)
		}
		if len(card.Evidence.Links) > 0 {
			ev.Links = slices.Clone(card.Evidence.Links)
		}
		if card.Evidence.IaC != nil {
			iac := *card.Evidence.IaC
			ev.IaC = &iac
		}
		cp.Evidence = &ev
	}
	return &cp
}

func loadQuestionCardFromFile(path, id string) (*tapQuestionCard, bool) {
	card, ok := questionCardFileCache.getOrLoad(path, func(cleanPath string, _ int64) (*tapQuestionCard, bool) {
		b, err := os.ReadFile(cleanPath)
		if err != nil {
			return nil, false
		}
		var parsed tapQuestionCard
		if err := json.Unmarshal(b, &parsed); err != nil {
			return nil, false
		}
		return normalizeTapQuestionCard(id, parsed)
	})
	if !ok || card == nil {
		return nil, false
	}
	return cloneTapQuestionCard(card), true
}

func loadQuestionCard(id string) (*tapQuestionCard, bool) {
	if !beadName.MatchString(id) {
		return nil, false
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, false
	} else if ok {
		return loadQuestionCardFromPG(rt, id)
	}
	return loadQuestionCardFromFile(filepath.Join(tapBeadCardDir(id), "question.json"), id)
}

func loadMilestonesFromPG(rt *pgRuntime, id string, limit int) []tapMilestoneCard {
	list, lerr := rt.ops.ListMilestones(context.Background(), id)
	if lerr != nil || len(list) == 0 {
		return nil
	}
	var out []tapMilestoneCard
	for _, sm := range list {
		m, cerr := storeConvert[tapMilestoneCard](sm)
		if cerr != nil {
			continue
		}
		if m.Version != 0 && m.Version != 1 {
			continue
		}
		if m.Bead != "" && m.Bead != id {
			continue
		}
		if strings.TrimSpace(m.Summary) == "" && strings.TrimSpace(m.Phase) == "" {
			continue
		}
		out = append(out, m)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func loadMilestonesFromFile(path, id string, limit int) []tapMilestoneCard {
	all, ok := milestonesFileCache.getOrLoad(path, func(cleanPath string, _ int64) ([]tapMilestoneCard, bool) {
		b, err := os.ReadFile(cleanPath)
		if err != nil {
			return nil, false
		}
		var out []tapMilestoneCard
		for _, line := range bytes.Split(b, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			var m tapMilestoneCard
			if err := json.Unmarshal(line, &m); err != nil {
				continue
			}
			if m.Version != 0 && m.Version != 1 {
				continue
			}
			if m.Bead != "" && m.Bead != id {
				continue
			}
			if strings.TrimSpace(m.Summary) == "" && strings.TrimSpace(m.Phase) == "" {
				continue
			}
			out = append(out, m)
		}
		return out, true
	})
	if !ok || len(all) == 0 {
		return nil
	}
	if limit > 0 && len(all) > limit {
		start := len(all) - limit
		return all[start:len(all):len(all)]
	}
	return all[:len(all):len(all)]
}

func loadMilestones(id string, limit int) []tapMilestoneCard {
	if !beadName.MatchString(id) {
		return nil
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil
	} else if ok {
		return loadMilestonesFromPG(rt, id, limit)
	}
	return loadMilestonesFromFile(filepath.Join(tapBeadCardDir(id), "milestones.jsonl"), id, limit)
}

func isSafeHTTPURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// planTapClaims binds a one-time plan approval confirmation form POST to one
// exact checked plan digest, its bead, the authenticated Tailscale device, an
// expiry and a one-time nonce.
type planTapClaims struct {
	Kind   string
	Digest string
	Bead   string
	Device string
	Exp    time.Time
	Nonce  string
}

func (c planTapClaims) payload() string {
	return strings.Join([]string{c.Kind, c.Digest, c.Bead, c.Device, strconv.FormatInt(c.Exp.Unix(), 10), c.Nonce}, "|")
}

func mintPlanTapToken(secret []byte, digest, bead, device string, now time.Time) (string, planTapClaims, error) {
	for _, f := range []string{digest, bead, device} {
		if f == "" || strings.Contains(f, "|") {
			return "", planTapClaims{}, fmt.Errorf("plan approval field %q is not usable", f)
		}
	}
	var n [8]byte
	if _, err := rand.Read(n[:]); err != nil {
		return "", planTapClaims{}, err
	}
	c := planTapClaims{
		Kind:   tapKindPlan,
		Digest: digest,
		Bead:   bead,
		Device: device,
		Exp:    now.Add(tapTTL),
		Nonce:  hex.EncodeToString(n[:]),
	}
	p := c.payload()
	return base64.RawURLEncoding.EncodeToString([]byte(p)) + "." + tapSign(secret, p), c, nil
}

func parsePlanTapToken(secret []byte, token string, now time.Time) (planTapClaims, error) {
	enc, sig, ok := strings.Cut(token, ".")
	if !ok {
		return planTapClaims{}, errors.New("not a plan approval token")
	}
	p, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return planTapClaims{}, errors.New("not a plan approval token")
	}
	if !hmac.Equal([]byte(sig), []byte(tapSign(secret, string(p)))) {
		return planTapClaims{}, errors.New("this plan approval token's signature does not check out")
	}
	f := strings.Split(string(p), "|")
	if len(f) != 6 || f[0] != tapKindPlan || f[1] == "" || f[2] == "" || f[3] == "" || f[5] == "" {
		return planTapClaims{}, errors.New("not a plan approval token")
	}
	exp, err := strconv.ParseInt(f[4], 10, 64)
	if err != nil {
		return planTapClaims{}, errors.New("not a plan approval token")
	}
	c := planTapClaims{
		Kind:   f[0],
		Digest: f[1],
		Bead:   f[2],
		Device: f[3],
		Exp:    time.Unix(exp, 0),
		Nonce:  f[5],
	}
	if now.After(c.Exp) {
		return c, errTapExpired
	}
	return c, nil
}

// distillTapClaims binds a one-time distill approve/dismiss confirmation form
// POST to one exact proposal ID, action ("approve" or "dismiss"), action
// payload hash, authenticated Tailscale device, expiry, and one-time nonce.
type distillTapClaims struct {
	Kind       string
	ProposalID string
	Action     string
	ActionHash string
	Device     string
	Exp        time.Time
	Nonce      string
}

func (c distillTapClaims) payload() string {
	return strings.Join([]string{c.Kind, c.ProposalID, c.Action, c.ActionHash, c.Device, strconv.FormatInt(c.Exp.Unix(), 10), c.Nonce}, "|")
}

func mintDistillTapToken(secret []byte, proposalID, action, actionHash, device string, now time.Time) (string, distillTapClaims, error) {
	if action != "approve" && action != "dismiss" {
		return "", distillTapClaims{}, fmt.Errorf("distill tap action %q is not usable", action)
	}
	for _, f := range []string{proposalID, action, actionHash, device} {
		if f == "" || strings.Contains(f, "|") {
			return "", distillTapClaims{}, fmt.Errorf("distill tap field %q is not usable", f)
		}
	}
	var n [8]byte
	if _, err := rand.Read(n[:]); err != nil {
		return "", distillTapClaims{}, err
	}
	c := distillTapClaims{
		Kind:       tapKindDistill,
		ProposalID: proposalID,
		Action:     action,
		ActionHash: actionHash,
		Device:     device,
		Exp:        now.Add(tapTTL),
		Nonce:      hex.EncodeToString(n[:]),
	}
	p := c.payload()
	return base64.RawURLEncoding.EncodeToString([]byte(p)) + "." + tapSign(secret, p), c, nil
}

func parseDistillTapToken(secret []byte, token string, now time.Time) (distillTapClaims, error) {
	enc, sig, ok := strings.Cut(token, ".")
	if !ok {
		return distillTapClaims{}, errors.New("not a proposal action token")
	}
	p, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return distillTapClaims{}, errors.New("not a proposal action token")
	}
	if !hmac.Equal([]byte(sig), []byte(tapSign(secret, string(p)))) {
		return distillTapClaims{}, errors.New("this proposal action token's signature does not check out")
	}
	f := strings.Split(string(p), "|")
	if len(f) != 7 || f[0] != tapKindDistill || f[1] == "" || (f[2] != "approve" && f[2] != "dismiss") || f[3] == "" || f[4] == "" || f[6] == "" {
		return distillTapClaims{}, errors.New("not a proposal action token")
	}
	exp, err := strconv.ParseInt(f[5], 10, 64)
	if err != nil {
		return distillTapClaims{}, errors.New("not a proposal action token")
	}
	c := distillTapClaims{
		Kind:       f[0],
		ProposalID: f[1],
		Action:     f[2],
		ActionHash: f[3],
		Device:     f[4],
		Exp:        time.Unix(exp, 0),
		Nonce:      f[6],
	}
	if now.After(c.Exp) {
		return c, errTapExpired
	}
	return c, nil
}

// View/JSON models for GET /desk, GET /desk.json, and legacy GET /inbox.json.

type inboxSnapshot struct {
	Version         int                    `json:"version"`
	GeneratedAt     time.Time              `json:"generated_at"`
	Viewer          inboxViewer            `json:"viewer"`
	Counts          inboxCounts            `json:"counts"`
	Warnings        []string               `json:"warnings,omitempty"`
	Prompts         []inboxPrompt          `json:"prompts"`
	Questions       []inboxQuestion        `json:"questions"`
	ParkedQuestions []inboxQuestion        `json:"parked_questions,omitempty"`
	Plans           []inboxPlan            `json:"plans"`
	Proposals       []inboxDistillProposal `json:"proposals"`
	ReadyToMerge    []inboxReadyPR         `json:"ready_to_merge"`
	Delegations     []inboxDelegation      `json:"delegations,omitempty"`
	HandoffResults  []inboxHandoffResult   `json:"handoff_results,omitempty"`
	InProgress      []inboxInProgressItem  `json:"in_progress,omitempty"`
	StaleTriage     []inboxStaleTriageItem `json:"stale_triage,omitempty"`
	Fleet           []inboxFleetThread     `json:"fleet,omitempty"`
	FleetCounts     inboxFleetCounts       `json:"fleet_counts,omitempty"`
	Desk            *inboxDeskSummary      `json:"desk,omitempty"`
	Autonomy        *inboxAutonomyCatalog  `json:"autonomy,omitempty"`
	TaskIndex       *inboxTaskLinkIndex    `json:"task_index,omitempty"`

	ParkedSummary string       `json:"-"`
	CSPNonce      string       `json:"-"`
	MetaCSP       string       `json:"-"`
	InlineCSS     template.CSS `json:"-"`
	InlineJS      template.JS  `json:"-"`
	DefaultTab    string       `json:"-"`
}

type inboxViewer struct {
	As           string `json:"as"`
	Device       string `json:"device"`
	User         string `json:"user,omitempty"`
	SelfHost     bool   `json:"self_host,omitempty"`
	PasskeyLabel string `json:"passkey_label,omitempty"`
}

type inboxCounts struct {
	Prompts         int `json:"prompts"`
	Questions       int `json:"questions"`
	ParkedQuestions int `json:"parked_questions,omitempty"`
	Plans           int `json:"plans"`
	Proposals       int `json:"proposals"`
	ReadyToMerge    int `json:"ready_to_merge"`
}

func (c inboxCounts) Total() int {
	return c.Prompts + c.Questions + c.Plans + c.Proposals + c.ReadyToMerge
}

type inboxDistillProposal struct {
	ID            string   `json:"id"`
	Kind          string   `json:"kind"`
	Class         int      `json:"class"`
	Signal        string   `json:"signal"`
	Summary       string   `json:"summary"`
	Occurrences   int      `json:"occurrences"`
	SourceBeads   []string `json:"source_beads,omitempty"`
	Evidence      []string `json:"evidence,omitempty"`
	ActionPreview string   `json:"action_preview"`
	AllowCommand  string   `json:"allow_command,omitempty"`
	ApprovePath   string   `json:"approve_path"`
	ApproveURL    string   `json:"approve_url"`
	DismissPath   string   `json:"dismiss_path"`
	DismissURL    string   `json:"dismiss_url"`
}

type inboxPrompt struct {
	Bead        string              `json:"bead"`
	Title       string              `json:"title"`
	Priority    int                 `json:"priority"`
	UpdatedAt   time.Time           `json:"updated_at,omitempty"`
	Age         string              `json:"age,omitempty"`
	OpenAge     string              `json:"open_age,omitempty"`
	Level       string              `json:"level,omitempty"`
	AgentKind   string              `json:"agent_kind,omitempty"`
	AgentStatus string              `json:"agent_status,omitempty"`
	Hash        string              `json:"hash"`
	Summary     string              `json:"summary"`
	Lines       []string            `json:"lines"`
	Countdown   string              `json:"countdown,omitempty"`
	Expires     time.Time           `json:"expires"`
	Options     []inboxPromptOption `json:"options"`

	effectiveAt time.Time `json:"-"`
}

type inboxPromptOption struct {
	Number   int    `json:"number"`
	Label    string `json:"label"`
	Selected bool   `json:"selected,omitempty"`
	Path     string `json:"path"`
	URL      string `json:"url"`
}

type inboxQuestion struct {
	Bead           string                 `json:"bead"`
	Title          string                 `json:"title"`
	Priority       int                    `json:"priority"`
	UpdatedAt      time.Time              `json:"updated_at,omitempty"`
	Age            string                 `json:"age,omitempty"`
	OpenAge        string                 `json:"open_age,omitempty"`
	Level          string                 `json:"level,omitempty"`
	Autonomy       *inboxTaskAutonomy     `json:"autonomy,omitempty"`
	Repo           string                 `json:"repo,omitempty"`
	PRNumber       int                    `json:"pr_number,omitempty"`
	PRURL          string                 `json:"pr_url,omitempty"`
	Kind           string                 `json:"kind"` // "structured", "options", "run", "free_text"
	Tappable       bool                   `json:"tappable"`
	Critical       bool                   `json:"critical,omitempty"`
	Parked         bool                   `json:"parked,omitempty"`
	ParkedReason   string                 `json:"parked_reason,omitempty"`
	SnoozedUntil   *time.Time             `json:"snoozed_until,omitempty"`
	Class          *int                   `json:"class,omitempty"`
	ClassText      string                 `json:"class_text,omitempty"`
	Question       string                 `json:"question"`
	Details        string                 `json:"details,omitempty"`
	RunCommand     string                 `json:"run_command,omitempty"`
	Lines          []string               `json:"lines,omitempty"`
	Recommendation *tapCardRecommendation `json:"recommendation,omitempty"`
	Options        []inboxQuestionOption  `json:"options,omitempty"`
	FreeText       *inboxFreeTextLink     `json:"free_text,omitempty"`
	Expires        *time.Time             `json:"expires,omitempty"`
	Evidence       *inboxEvidence         `json:"evidence,omitempty"`
	Milestones     []tapMilestoneCard     `json:"milestones,omitempty"`

	parkedKind  string    `json:"-"`
	effectiveAt time.Time `json:"-"`
}

type inboxFreeTextLink struct {
	Path     string `json:"path"`
	URL      string `json:"url"`
	MaxChars int    `json:"max_chars"`
}

type inboxQuestionOption struct {
	Number      int    `json:"number"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Class       *int   `json:"class,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
	Path        string `json:"path,omitempty"`
	URL         string `json:"url,omitempty"`
}

type inboxEvidence struct {
	PRURL           string          `json:"pr_url,omitempty"`
	PlanDigest      string          `json:"plan_digest,omitempty"`
	PlanApprovePath string          `json:"plan_approve_path,omitempty"`
	RunURLs         []string        `json:"run_urls,omitempty"`
	CostEstimate    string          `json:"cost_estimate,omitempty"`
	IaC             *tapIaCEvidence `json:"iac,omitempty"`
	Links           []tapCardLink   `json:"links,omitempty"`
}

func (e *inboxEvidence) empty() bool {
	return e == nil || (e.PRURL == "" && e.PlanDigest == "" && len(e.RunURLs) == 0 && e.CostEstimate == "" && e.IaC == nil && len(e.Links) == 0)
}

type inboxPlan struct {
	Bead        string          `json:"bead"`
	Title       string          `json:"title,omitempty"`
	Level       string          `json:"level,omitempty"`
	Digest      string          `json:"digest"`
	ShortDigest string          `json:"short_digest"`
	Status      string          `json:"status"` // "waiting", "needs_me", "expired"
	Why         string          `json:"why,omitempty"`
	State       string          `json:"state"`
	Class       int             `json:"class"`
	UpdatedAt   time.Time       `json:"updated_at"`
	Steps       []inboxPlanStep `json:"steps"`
	ApprovePath string          `json:"approve_path"`
	ApproveURL  string          `json:"approve_url"`
}

type inboxPlanStep struct {
	Number int               `json:"number"`
	Op     string            `json:"op"`
	Target string            `json:"target,omitempty"`
	Text   string            `json:"text,omitempty"`
	Class  int               `json:"class"`
	Why    string            `json:"why,omitempty"`
	IaC    *inboxPlanStepIaC `json:"iac,omitempty"`
}

type inboxPlanStepIaC struct {
	Tool    string         `json:"tool,omitempty"`
	Target  string         `json:"target,omitempty"`
	Create  int            `json:"create"`
	Update  int            `json:"update"`
	Replace int            `json:"replace"`
	Delete  int            `json:"delete"`
	Counts  map[string]int `json:"counts,omitempty"`
	Summary string         `json:"summary"`
	Blocked []string       `json:"blocked,omitempty"`
}

type inboxReadyPR struct {
	Bead           string             `json:"bead"`
	Title          string             `json:"title"`
	Level          string             `json:"level,omitempty"`
	Autonomy       *inboxTaskAutonomy `json:"autonomy,omitempty"`
	MergeClass     int                `json:"merge_class"`
	PRNumber       int                `json:"pr_number"`
	PRTitle        string             `json:"pr_title,omitempty"`
	PRURL          string             `json:"pr_url"`
	HeadSHA        string             `json:"head_sha"`
	ShortSHA       string             `json:"short_sha"`
	ChecksSummary  string             `json:"checks_summary,omitempty"`
	ChecksPassing  int                `json:"checks_passing"`
	ChecksPending  int                `json:"checks_pending"`
	ChecksFailing  []string           `json:"checks_failing,omitempty"`
	ReviewState    string             `json:"review_state"`
	ReviewDecision string             `json:"review_decision,omitempty"`
	AutoMerge      bool               `json:"auto_merge,omitempty"`
}

func (s *tapServer) linkURL(path string) string {
	if s.base != "" {
		return s.base + path
	}
	return path
}

func (s *tapServer) redirectToDesk(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, false); !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuse(w, http.StatusMethodNotAllowed, "", "only GET is allowed here")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	http.Redirect(w, r, "/desk", http.StatusFound)
}

func (s *tapServer) handleRoot(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, false); !ok {
		return
	}
	if r.URL.Path != "/" {
		tapPage(w, http.StatusNotFound, "Nothing here", "No page exists at this path.")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuse(w, http.StatusMethodNotAllowed, "", "only GET is allowed here")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	http.Redirect(w, r, "/desk", http.StatusFound)
}

func (s *tapServer) handleInboxRedirect(w http.ResponseWriter, r *http.Request) {
	s.redirectToDesk(w, r)
}

func (s *tapServer) handleInboxSubpath(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/inbox/" {
		s.redirectToDesk(w, r)
		return
	}
	if _, ok := s.requireDeskAuth(w, r, false); !ok {
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	tapPage(w, http.StatusNotFound, "Nothing here", "No page exists at this path.")
}

func (s *tapServer) handleDesk(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, false)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuse(w, http.StatusMethodNotAllowed, "", "desk is read-only (GET only)")
		return
	}
	ensureTapStaticAssets()
	base, err := s.getOrBuildInboxBase(r.Context(), s.now())
	if err != nil {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", tapReferrerPolicy)
		if errors.Is(err, context.DeadlineExceeded) {
			tapPage(w, http.StatusGatewayTimeout, "Desk timeout", "Timed out building the desk view.")
			return
		}
		if errors.Is(err, context.Canceled) {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		s.logf("tap: build desk snapshot: %v", err)
		tapPage(w, http.StatusInternalServerError, "Desk error", "Could not render the desk page.")
		return
	}
	wantGzip := acceptsGzip(r)

	hdrBytes, bodyBytes, hit := base.getCachedHTMLParts(ident.SelfHost)
	if !hit {
		var (
			hdrErr error
			err    error
			hdrWG  sync.WaitGroup
		)
		hdrWG.Add(1)
		go func() {
			defer hdrWG.Done()
			hdrBytes, hdrErr = base.getOrBuildHTMLHeader(ident.SelfHost)
		}()
		bodyBytes, err = base.getOrBuildHTMLBody()
		hdrWG.Wait()
		if hdrErr != nil {
			s.logf("tap: render desk header: %v", hdrErr)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", tapReferrerPolicy)
			tapPage(w, http.StatusInternalServerError, "Desk error", "Could not render the desk page.")
			return
		}
		if err != nil {
			s.logf("tap: render desk body: %v", err)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", tapReferrerPolicy)
			tapPage(w, http.StatusInternalServerError, "Desk error", "Could not render the desk page.")
			return
		}
	}

	nonce := newTapCSPNonce()
	metaCSP := tapInboxMetaCSP(nonce)
	headPrefix := buildDeskHeadPrefix(base, nonce, metaCSP)
	footerAndScript := buildDeskFooterAndScriptOpen(base, ident, nonce)

	rawParts := [6][]byte{
		headPrefix,
		tapInboxCSSRaw,
		hdrBytes,
		bodyBytes,
		footerAndScript,
		tapInboxJSTailRaw,
	}

	gzBody, totalLen, gzErr := prepareDeskHTMLResponse(r.Method, wantGzip, rawParts)
	if gzErr != nil {
		s.logf("tap: compress desk page: %v", gzErr)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", tapReferrerPolicy)
		tapPage(w, http.StatusInternalServerError, "Desk error", "Could not render the desk page.")
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	w.Header().Set("Vary", "Accept-Encoding")
	if wantGzip {
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("Content-Length", strconv.Itoa(totalLen))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		if wantGzip {
			_, _ = w.Write(gzBody)
		} else {
			for _, p := range rawParts {
				if len(p) > 0 {
					_, _ = w.Write(p)
				}
			}
		}
	}
}

func (s *tapServer) handleInboxJSON(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "snapshot JSON is read-only (GET only)")
		return
	}
	base, err := s.getOrBuildInboxBase(r.Context(), s.now())
	if err != nil {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", tapReferrerPolicy)
		if errors.Is(err, context.DeadlineExceeded) {
			s.refuseJSON(w, http.StatusGatewayTimeout, "", "timed out building snapshot JSON")
			return
		}
		if errors.Is(err, context.Canceled) {
			s.refuseJSON(w, http.StatusServiceUnavailable, "", "request canceled")
			return
		}
		s.logf("tap: build desk.json snapshot: %v", err)
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not build snapshot JSON")
		return
	}
	wantGzip := acceptsGzip(r)
	etag, payload, err := base.getOrBuildJSONWire(s, ident, wantGzip)
	if err != nil {
		s.logf("tap: encode desk.json: %v", err)
		s.refuseJSON(w, http.StatusInternalServerError, "", "could not encode snapshot JSON")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	w.Header().Set("Vary", "Accept-Encoding")
	w.Header().Set("ETag", etag)
	if etagMatchesIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if wantGzip {
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(payload)
	}
}

func (s *tapServer) handleInboxPlan(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, false)
	if !ok {
		return
	}
	var ref string
	switch {
	case strings.HasPrefix(r.URL.Path, "/desk/plan/"):
		ref = strings.TrimPrefix(r.URL.Path, "/desk/plan/")
	case strings.HasPrefix(r.URL.Path, "/inbox/plan/"):
		ref = strings.TrimPrefix(r.URL.Path, "/inbox/plan/")
	}
	if ref == "" || strings.Contains(ref, "/") {
		s.refuse(w, http.StatusNotFound, "", "plan digest is missing")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.confirmPlan(w, ref, ident)
	case http.MethodPost:
		// Same-origin before the form is read or the nonce spent.
		if !s.requireSameOriginPost(w, r, "") {
			return
		}
		s.approvePlanPost(w, r, ref, ident)
	default:
		s.refuse(w, http.StatusMethodNotAllowed, "", "plan approval is GET to review, POST to approve")
	}
}

func (s *tapServer) confirmPlan(w http.ResponseWriter, ref string, ident tapIdentity) {
	now := s.now()
	p, digest, err := loadPlan(ref)
	if err != nil {
		s.refuse(w, http.StatusNotFound, "", err.Error())
		return
	}
	events, err := readPlanEvents(digest)
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, p.Bead, err.Error())
		return
	}
	var b Bead
	if s.env.show != nil {
		if shown, serr := s.env.show(p.Bead); serr == nil {
			b = shown
		}
	}
	item, pending, reason := s.describePlan(p, digest, events, b, now)
	if !pending {
		s.refuse(w, http.StatusConflict, p.Bead, fmt.Sprintf("plan %s is not awaiting approval (%s)", short(digest), reason))
		return
	}
	tok, claims, err := mintPlanTapToken(s.secret, digest, p.Bead, ident.Device, now)
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, p.Bead, "could not mint approval token: "+err.Error())
		return
	}
	nonce := newTapCSPNonce()
	var webAuthnJS template.JS
	if ident.SelfHost {
		webAuthnJS = template.JS(tapWebAuthnEmbeddedJS)
	}
	var buf bytes.Buffer
	data := struct {
		Plan       inboxPlan
		Token      string
		Operator   string
		Device     string
		Expires    time.Time
		SelfHost   bool
		CSPNonce   string
		MetaCSP    string
		WebAuthnJS template.JS
	}{
		Plan: item, Token: tok, Operator: s.fullCfg.operatorName(), Device: ident.Device, Expires: claims.Exp,
		SelfHost: ident.SelfHost, CSPNonce: nonce, MetaCSP: tapConfirmMetaCSP(nonce), WebAuthnJS: webAuthnJS,
	}
	if err := tapPlanConfirmTmpl.Execute(&buf, data); err != nil {
		s.logf("tap: render plan confirm: %v", err)
		tapPage(w, http.StatusInternalServerError, "Plan error", "Could not render plan confirmation page.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	_, _ = w.Write(buf.Bytes())
}

func (s *tapServer) approvePlanPost(w http.ResponseWriter, r *http.Request, ref string, ident tapIdentity) {
	// Under authoritative_v2, legacy HTML POST /inbox/plan/<digest> must fail
	// closed before spending any nonce or writing plan approvals directly to
	// the local plan store outside ApplyWait.
	if s.fullCfg.isAuthoritativeV2() || s.env.cfg.isAuthoritativeV2() || s.v1Authority != nil {
		tapCfg, cerr := s.currentTapConfig()
		if cerr != nil {
			s.refuse(w, http.StatusServiceUnavailable, "", "tap policy unavailable")
			return
		}
		if !tapCfg.isExclusiveNonAgentDevice(ident.Device) {
			s.refuse(w, http.StatusForbidden, "", "shared remote device requires separate-custody operator proof via authoritative ingress")
			return
		}
		s.refuse(w, http.StatusServiceUnavailable, "", "legacy HTML plan approvals are disabled under authoritative_v2; use single-authority ApplyWait ingress")
		return
	}
	now := s.now()
	r.Body = http.MaxBytesReader(w, r.Body, planPostMaxBytes)
	if err := r.ParseForm(); err != nil {
		s.refuse(w, http.StatusBadRequest, "", "could not read approval form: "+err.Error())
		return
	}
	secret, serr := s.currentTapSecret()
	if serr != nil {
		s.logf("tap: secret check failed: %v", serr)
		s.refuse(w, http.StatusForbidden, "", "tap secret is unavailable or revoked")
		return
	}
	token := strings.TrimSpace(r.FormValue("token"))
	claims, err := parsePlanTapToken(secret, token, now)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errTapExpired) {
			status = http.StatusGone
		}
		s.refuse(w, status, claims.Bead, err.Error())
		return
	}
	p, digest, err := loadPlan(ref)
	if err != nil {
		s.refuse(w, http.StatusNotFound, claims.Bead, err.Error())
		return
	}
	if claims.Digest != digest || claims.Bead != p.Bead {
		s.refuse(w, http.StatusBadRequest, p.Bead, "approval token does not match this plan")
		return
	}
	if !strings.EqualFold(claims.Device, ident.Device) {
		s.refuse(w, http.StatusForbidden, p.Bead, fmt.Sprintf("approval token was minted for device %s, not %s", claims.Device, ident.Device))
		return
	}
	// Re-apply live revocation before spending the nonce (see answer).
	if reason, ok := s.recheckLiveTapIdentity(ident); !ok {
		s.refuse(w, http.StatusForbidden, p.Bead, reason)
		return
	}
	// Hard wall: every self-host plan approval POST requires a fresh
	// target-bound WebAuthn assertion before spending any nonce.
	var approvedBy *tapPasskey
	if ident.SelfHost {
		target := webAuthnApprovalTarget{
			Kind:   tapKindPlan,
			Task:   p.Bead,
			Ref:    digest,
			Action: "approve",
		}
		pk, ok := s.verifySelfHostApprovalAssertion(w, r, ident, p.Bead, target)
		if !ok {
			return
		}
		approvedBy = &pk
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	replay, err := s.consume(claims.Nonce, claims.Exp, now)
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, p.Bead, "the approval could not be recorded: "+err.Error())
		return
	}
	if replay {
		s.refuse(w, http.StatusConflict, p.Bead, "this plan approval token was already used")
		return
	}
	events, err := readPlanEvents(digest)
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, p.Bead, err.Error())
		return
	}
	var b Bead
	if s.env.show != nil {
		if shown, serr := s.env.show(p.Bead); serr == nil {
			b = shown
		}
	}
	if _, pending, reason := s.describePlan(p, digest, events, b, now); !pending {
		s.refuse(w, http.StatusConflict, p.Bead, fmt.Sprintf("plan %s is no longer awaiting approval (%s)", short(digest), reason))
		return
	}
	via := formatTapVia(ident, approvedBy)
	show := s.env.show
	if show == nil {
		show = func(string) (Bead, error) { return Bead{ID: p.Bead}, nil }
	}
	op := s.fullCfg.operatorName()
	msg, err := approvePlan(s.fullCfg, show, digest, op, approvalTTL, via, now)
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, p.Bead, "plan approval failed: "+err.Error())
		return
	}
	s.invalidateInboxCache()
	s.logf("tap: %s", strings.TrimSpace(msg))
	var buf bytes.Buffer
	data := struct {
		Digest   string
		Short    string
		Bead     string
		Operator string
		Device   string
		Message  string
	}{Digest: digest, Short: short(digest), Bead: p.Bead, Operator: op, Device: ident.Device, Message: strings.TrimSpace(msg)}
	if err := tapPlanApprovedTmpl.Execute(&buf, data); err != nil {
		tapPage(w, http.StatusOK, "Plan approved", strings.TrimSpace(msg))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

func (s *tapServer) distillEnvForTap() distillEnv {
	var env distillEnv
	if s.inbox != nil && s.inbox.distill != nil {
		env = *s.inbox.distill
	} else {
		env = liveDistillEnv(s.fullCfg)
	}
	if env.cfg.Repo == "" && env.cfg.Operator == "" {
		env.cfg = s.fullCfg
	}
	if env.now == nil {
		env.now = s.now
	}
	return env
}

func (s *tapServer) handleInboxDistill(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, false)
	if !ok {
		return
	}
	if !s.fullCfg.Distill.enabled() {
		s.refuse(w, http.StatusForbidden, "", "distill is disabled in config.toml")
		return
	}
	var rest string
	switch {
	case strings.HasPrefix(r.URL.Path, "/desk/distill/"):
		rest = strings.TrimPrefix(r.URL.Path, "/desk/distill/")
	case strings.HasPrefix(r.URL.Path, "/inbox/distill/"):
		rest = strings.TrimPrefix(r.URL.Path, "/inbox/distill/")
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || !distillIDRE.MatchString(parts[0]) || (parts[1] != "approve" && parts[1] != "dismiss") {
		s.refuse(w, http.StatusNotFound, "", "invalid proposal action path")
		return
	}
	id, action := parts[0], parts[1]
	switch r.Method {
	case http.MethodGet:
		s.confirmDistill(w, id, action, ident)
	case http.MethodPost:
		// Same-origin before the form is read or the nonce spent.
		if !s.requireSameOriginPost(w, r, "") {
			return
		}
		s.executeDistillPost(w, r, id, action, ident)
	default:
		s.refuse(w, http.StatusMethodNotAllowed, "", "proposal review is GET to confirm, POST to apply")
	}
}

func (s *tapServer) confirmDistill(w http.ResponseWriter, id, action string, ident tapIdentity) {
	now := s.now()
	store, _, err := loadDistillStore()
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, "", "could not read proposals: "+err.Error())
		return
	}
	idx, err := resolveDistillProposalIndex(store.Proposals, id)
	if err != nil {
		s.refuse(w, http.StatusNotFound, "", err.Error())
		return
	}
	p := store.Proposals[idx]
	if p.Status != distillStatusPending {
		s.refuse(w, http.StatusConflict, "", fmt.Sprintf("proposal %s is not pending (%s)", p.ID, p.Status))
		return
	}
	canApplyCfg := false
	applyNote := ""
	if action == "approve" && p.Kind == distillKindVerifierAllow {
		dEnv := s.distillEnvForTap()
		canApplyCfg, applyNote = verifierAllowConfigEligible(dEnv.cfgPath())
	}
	tok, claims, err := mintDistillTapToken(s.secret, p.ID, action, distillTapBindingHash(p, canApplyCfg), ident.Device, now)
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, "", "could not mint proposal token: "+err.Error())
		return
	}
	nonce := newTapCSPNonce()
	var webAuthnJS template.JS
	if ident.SelfHost {
		webAuthnJS = template.JS(tapWebAuthnEmbeddedJS)
	}
	var buf bytes.Buffer
	data := struct {
		Proposal      inboxDistillProposal
		Action        string
		Token         string
		Operator      string
		Device        string
		Expires       time.Time
		MaxReason     int
		CanApplyCfg   bool
		ApplyNote     string
		VerifierAllow bool
		SelfHost      bool
		CSPNonce      string
		MetaCSP       string
		WebAuthnJS    template.JS
	}{
		Proposal:      s.buildDistillInboxItem(p),
		Action:        action,
		Token:         tok,
		Operator:      s.fullCfg.operatorName(),
		Device:        ident.Device,
		Expires:       claims.Exp,
		MaxReason:     distillMaxReasonRunes,
		CanApplyCfg:   canApplyCfg,
		ApplyNote:     applyNote,
		VerifierAllow: p.Kind == distillKindVerifierAllow,
		SelfHost:      ident.SelfHost,
		CSPNonce:      nonce,
		MetaCSP:       tapConfirmMetaCSP(nonce),
		WebAuthnJS:    webAuthnJS,
	}
	if err := tapDistillConfirmTmpl.Execute(&buf, data); err != nil {
		s.logf("tap: render distill confirm: %v", err)
		tapPage(w, http.StatusInternalServerError, "Proposal error", "Could not render proposal confirmation page.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	_, _ = w.Write(buf.Bytes())
}

func (s *tapServer) executeDistillPost(w http.ResponseWriter, r *http.Request, id, action string, ident tapIdentity) {
	// Align legacy HTML distill/verifier_allow approvals with shared-device
	// custody under authoritative_v2 before spending any nonce or mutating state.
	if s.fullCfg.isAuthoritativeV2() || s.env.cfg.isAuthoritativeV2() || s.v1Authority != nil {
		tapCfg, cerr := s.currentTapConfig()
		if cerr != nil {
			s.refuse(w, http.StatusServiceUnavailable, "", "tap policy unavailable")
			return
		}
		if !tapCfg.isExclusiveNonAgentDevice(ident.Device) {
			s.refuse(w, http.StatusForbidden, "", "shared remote device requires separate-custody operator proof via authoritative ingress")
			return
		}
	}
	now := s.now()
	r.Body = http.MaxBytesReader(w, r.Body, planPostMaxBytes)
	if err := r.ParseForm(); err != nil {
		s.refuse(w, http.StatusBadRequest, "", "could not read proposal form: "+err.Error())
		return
	}
	secret, serr := s.currentTapSecret()
	if serr != nil {
		s.logf("tap: secret check failed: %v", serr)
		s.refuse(w, http.StatusForbidden, "", "tap secret is unavailable or revoked")
		return
	}
	token := strings.TrimSpace(r.PostFormValue("token"))
	claims, err := parseDistillTapToken(secret, token, now)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errTapExpired) {
			status = http.StatusGone
		}
		s.refuse(w, status, "", err.Error())
		return
	}
	if claims.ProposalID != id || claims.Action != action {
		s.refuse(w, http.StatusBadRequest, "", "proposal token does not match this proposal or action")
		return
	}
	if !strings.EqualFold(claims.Device, ident.Device) {
		s.refuse(w, http.StatusForbidden, "", fmt.Sprintf("proposal token was minted for device %s, not %s", claims.Device, ident.Device))
		return
	}
	reason := strings.TrimSpace(r.PostFormValue("reason"))
	if action == "dismiss" && utf8.RuneCountInString(reason) > distillMaxReasonRunes {
		s.refuse(w, http.StatusBadRequest, "", fmt.Sprintf("dismiss reason exceeds %d characters (token was not spent)", distillMaxReasonRunes))
		return
	}
	// Re-apply live revocation before spending the nonce (see answer).
	if why, ok := s.recheckLiveTapIdentity(ident); !ok {
		s.refuse(w, http.StatusForbidden, "", why)
		return
	}
	// Hard wall: every self-host distill approve/dismiss POST requires a fresh
	// target-bound WebAuthn assertion before spending any nonce.
	var approvedBy *tapPasskey
	if ident.SelfHost {
		textHash := ""
		if action == "dismiss" {
			textHash = sha256HexIfNonEmpty(reason)
		}
		target := webAuthnApprovalTarget{
			Kind:     tapKindDistill,
			Task:     claims.ProposalID,
			Ref:      claims.ActionHash,
			Action:   action,
			TextHash: textHash,
		}
		pk, ok := s.verifySelfHostApprovalAssertion(w, r, ident, "", target)
		if !ok {
			return
		}
		approvedBy = &pk
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	replay, err := s.consume(claims.Nonce, claims.Exp, now)
	if err != nil {
		s.refuse(w, http.StatusInternalServerError, "", "the proposal action could not be recorded: "+err.Error())
		return
	}
	if replay {
		s.refuse(w, http.StatusConflict, "", "this proposal action token was already used")
		return
	}

	dEnv := s.distillEnvForTap()
	op := s.fullCfg.operatorName()
	via := formatTapVia(ident, approvedBy)

	var title, message string
	if action == "approve" {
		res, err := distillApproveChecked(dEnv, id, op, via, false, claims.ActionHash)
		if err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, errDistillChanged):
				status = http.StatusConflict
			case strings.Contains(err.Error(), "not found"):
				status = http.StatusNotFound
			}
			s.refuse(w, status, "", "proposal approval failed: "+err.Error())
			return
		}
		title = "Proposal " + res.Proposal.ID + " approved"
		message = strings.TrimSpace(res.Message)
	} else {
		dismissed, err := distillDismissChecked(dEnv, id, reason, op, via, claims.ActionHash)
		if err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, errDistillChanged):
				status = http.StatusConflict
			case strings.Contains(err.Error(), "not found"):
				status = http.StatusNotFound
			}
			s.refuse(w, status, "", "proposal dismissal failed: "+err.Error())
			return
		}
		title = "Proposal " + dismissed.ID + " dismissed"
		message = "Dismissed " + dismissed.ID
		if dismissed.DismissReason != "" {
			message += " (" + dismissed.DismissReason + ")"
		}
	}
	s.invalidateInboxCache()
	s.logf("tap: %s", message)
	var buf bytes.Buffer
	data := struct {
		Title    string
		ID       string
		Operator string
		Device   string
		Message  string
	}{Title: title, ID: id, Operator: op, Device: ident.Device, Message: message}
	if err := tapDistillResultTmpl.Execute(&buf, data); err != nil {
		tapPage(w, http.StatusOK, title, message)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

func (s *tapServer) buildDistillInboxItem(p DistillProposal) inboxDistillProposal {
	approvePath := "/desk/distill/" + p.ID + "/approve"
	dismissPath := "/desk/distill/" + p.ID + "/dismiss"
	return inboxDistillProposal{
		ID:            p.ID,
		Kind:          p.Kind,
		Class:         p.Class,
		Signal:        p.Signal,
		Summary:       p.Summary,
		Occurrences:   p.Occurrences,
		SourceBeads:   slices.Clone(p.SourceBeads),
		Evidence:      slices.Clone(p.Evidence),
		ActionPreview: distillActionPreview(p),
		AllowCommand:  p.Action.AllowCommand,
		ApprovePath:   approvePath,
		ApproveURL:    s.linkURL(approvePath),
		DismissPath:   dismissPath,
		DismissURL:    s.linkURL(dismissPath),
	}
}

func (s *tapServer) collectPendingDistillProposals() ([]inboxDistillProposal, error) {
	if !s.fullCfg.Distill.enabled() {
		return []inboxDistillProposal{}, nil
	}
	pending, err := loadPendingDistillProposals()
	if err != nil {
		return []inboxDistillProposal{}, err
	}
	out := make([]inboxDistillProposal, 0, len(pending))
	for _, p := range pending {
		out = append(out, s.buildDistillInboxItem(p))
	}
	return out, nil
}

// buildInbox gathers all live queues without mutating any state.
func (s *tapServer) buildInbox(ctx context.Context, ident tapIdentity, now time.Time) inboxSnapshot {
	base, err := s.getOrBuildInboxBase(ctx, now)
	if err != nil || base == nil {
		return inboxSnapshot{
			Version:     1,
			GeneratedAt: now,
			Viewer: inboxViewer{
				As:           s.fullCfg.operatorName(),
				Device:       ident.Device,
				User:         ident.User,
				SelfHost:     ident.SelfHost,
				PasskeyLabel: ident.PasskeyLabel,
			},
			Prompts:      []inboxPrompt{},
			Questions:    []inboxQuestion{},
			Plans:        []inboxPlan{},
			Proposals:    []inboxDistillProposal{},
			ReadyToMerge: []inboxReadyPR{},
		}
	}
	return s.applyInboxViewer(base, ident)
}

func (s *tapServer) buildInboxBase(ctx context.Context, now time.Time, gen uint64, stateRoot string, stateStamp deskLocalStateStamp) *cachedInboxBase {
	snap := inboxSnapshot{
		Version:     1,
		GeneratedAt: now,
		Viewer: inboxViewer{
			As: s.fullCfg.operatorName(),
		},
		Prompts:      []inboxPrompt{},
		Questions:    []inboxQuestion{},
		Plans:        []inboxPlan{},
		Proposals:    []inboxDistillProposal{},
		ReadyToMerge: []inboxReadyPR{},
	}

	// Fetch independent data sources concurrently to minimize cold-build latency.
	var (
		active        []Bead
		nonClosed     []Bead
		derivedActive bool
		activeWarn    string
		closedBeads   []Bead
		inboxItems    []InboxItem
		agentsList    []Agent
		agentsErr     error
		st            TickerState
		snoozes       SnoozeState
		deskEvs       []DeskEventItem
		deskEvsErr    error
		auto          autonomySnapshot
		proposals     []inboxDistillProposal
		proposalsErr  error
		rawDlgs       []Delegation
		rawDlgsErr    error
		deskSummary   inboxDeskSummary
		planDigests   []string
		planDigestErr error
		cardReader    *inboxCardReader
	)

	var (
		fetchWG       sync.WaitGroup
		fetchPanicMu  sync.Mutex
		fetchPanicVal any
		fetchPanicked bool
	)
	runFetch := func(fn func()) {
		fetchWG.Add(1)
		go func() {
			defer fetchWG.Done()
			defer func() {
				if r := recover(); r != nil {
					fetchPanicMu.Lock()
					if !fetchPanicked {
						fetchPanicked = true
						fetchPanicVal = r
					}
					fetchPanicMu.Unlock()
				}
			}()
			fn()
		}()
	}

	if s.inbox != nil {
		if s.inbox.loadState != nil {
			runFetch(func() { st = s.inbox.loadState() })
		}
		if s.inbox.loadSnooze != nil {
			runFetch(func() { snoozes = s.inbox.loadSnooze() })
		} else {
			runFetch(func() { snoozes = loadSnoozeState() })
		}
		if s.inbox.deriveActiveFromNonClosed && s.inbox.nonClosed != nil {
			runFetch(func() {
				nc, err := s.inbox.nonClosed()
				if err == nil {
					nonClosed = nc
					derivedActive = true
					for _, b := range nc {
						if isActiveStatus(b.Status) {
							active = append(active, b)
						}
					}
				} else if s.inbox.active != nil {
					var aerr error
					active, aerr = s.inbox.active()
					if aerr != nil {
						activeWarn = "active beads unavailable: " + aerr.Error()
					}
				} else {
					activeWarn = "active beads unavailable: " + err.Error()
				}
			})
		} else {
			if s.inbox.active != nil {
				runFetch(func() {
					var err error
					active, err = s.inbox.active()
					if err != nil {
						activeWarn = "active beads unavailable: " + err.Error()
					}
				})
			}
			if s.inbox.nonClosed != nil {
				runFetch(func() {
					if nc, err := s.inbox.nonClosed(); err == nil {
						nonClosed = nc
					}
				})
			}
		}
		if s.inbox.closed != nil {
			runFetch(func() {
				if cl, err := s.inbox.closed(); err == nil {
					closedBeads = cl
				}
			})
		}
		if s.inbox.inbox != nil {
			runFetch(func() {
				if items, err := s.inbox.inbox(); err == nil {
					inboxItems = items
				}
			})
		}
		if s.inbox.agents != nil {
			runFetch(func() {
				agentsList, agentsErr = s.inbox.agents()
			})
		}
	}

	runFetch(func() { deskEvs, deskEvsErr = readDeskEvents() })
	runFetch(func() { auto = loadAutonomySnapshot(now) })
	runFetch(func() { proposals, proposalsErr = s.collectPendingDistillProposals() })
	runFetch(func() {
		listFn := ListDelegations
		if s.inbox != nil && s.inbox.listDelegations != nil {
			listFn = s.inbox.listDelegations
		}
		rawDlgs, rawDlgsErr = listFn()
	})
	runFetch(func() { deskSummary = s.deskStatusNow(ctx) })
	runFetch(func() { planDigests, planDigestErr = listPlanDigests() })
	runFetch(func() {
		if s.inbox != nil && s.inbox.cardReader != nil {
			cardReader = s.inbox.cardReader(ctx)
		} else {
			cardReader = newInboxCardReader(ctx)
		}
	})

	fetchWG.Wait()
	if fetchPanicked {
		panic(fetchPanicVal)
	}
	if ctx.Err() != nil {
		return nil
	}

	if activeWarn != "" {
		snap.Warnings = append(snap.Warnings, activeWarn)
	}
	byName := make(map[string]Agent, len(agentsList))
	if agentsErr != nil {
		snap.Warnings = append(snap.Warnings, "agent list unavailable: "+agentsErr.Error())
	} else {
		for _, a := range agentsList {
			if a.Name != "" {
				byName[a.Name] = a
			}
		}
	}

	activeByID := make(map[string]Bead, len(active))
	for _, b := range active {
		if b.Status == StatusClosed {
			continue
		}
		activeByID[b.ID] = b
		if _, ok := byName[agentName(b.ID)]; !ok && s.env.agent != nil {
			if host := beadHost(b); host != "" && host != localHost {
				if a, err := s.env.agent(host, agentName(b.ID)); err == nil && a != nil {
					byName[agentName(b.ID)] = *a
				}
			}
		}
	}

	// Collect pending checked plans first so question cards referencing a
	// pending plan digest can link straight to its confirm page.
	plans := s.collectPendingPlansFromDigests(planDigests, planDigestErr, activeByID, now)
	pendingPlans := make(map[string]string, len(plans)*2)
	for _, pl := range plans {
		pendingPlans[pl.Digest] = pl.ApprovePath
		pendingPlans[pl.ShortDigest] = pl.ApprovePath
	}
	snap.Plans = plans

	plansByBead := pendingPlansByBead(plans)
	layer2Blocked := collectLayer2BlockedBeads(deskEvs)

	var staleSource []Bead
	if derivedActive {
		staleSource = dedupeBeads(nonClosed)
	} else {
		staleSource = dedupeBeads(active, nonClosed)
	}
	live := make(map[string]bool, len(staleSource))
	for i := range staleSource {
		if staleSource[i].Status != StatusClosed && staleSource[i].ID != "" {
			live[staleSource[i].ID] = true
		}
	}
	children := openChildCounts(staleSource)
	progress := computeChildProgressForParents(live, staleSource, closedBeads)
	autonomyRemote := buildInboxAutonomyCatalog(s.fullCfg, auto, false)
	autonomySelf := buildInboxAutonomyCatalog(s.fullCfg, auto, true)
	snap.Autonomy = autonomyRemote

	runtimeFn := inspectWorkerRuntime
	if s.inbox != nil && s.inbox.workerRuntime != nil {
		runtimeFn = s.inbox.workerRuntime
	}

	type activeRowResult struct {
		ok         bool
		beadID     string
		repo       string
		pr         *PR
		hasPrompt  bool
		prompt     inboxPrompt
		hasQ       bool
		parkedQ    bool
		parkedKind string
		question   inboxQuestion
		hasReady   bool
		ready      inboxReadyPR
		hasIP      bool
		ip         inboxInProgressItem
		fleet      inboxFleetThread
		grp        Group
	}

	results := make([]activeRowResult, len(active))
	var staleItems []inboxStaleTriageItem

	var workWG sync.WaitGroup
	workWG.Add(1)
	go func() {
		defer workWG.Done()
		staleItems = buildInboxStaleTriageItems(
			collectStaleTriagePrepared(s.fullCfg, staleSource, live, children, auto, byName, st, inboxItems, progress, now, staleAge),
		)
	}()

	processActiveIdx := func(i int) {
		b := active[i]
		if b.Status == StatusClosed {
			return
		}
		var res activeRowResult
		res.ok = true
		res.beadID = b.ID

		th := threadForAtRaw(s.fullCfg, st, b, byName, now, auto)
		if n := children[b.ID]; n > 0 {
			th.OpenChildren = n
			th = th.derive()
		}
		var prog *ChildProgress
		if p, ok := progress[b.ID]; ok && p.Total > 0 {
			cp := p
			prog = &cp
		}
		taskAuto := buildInboxTaskAutonomyWithCards(s.fullCfg, th, auto, plansByBead[b.ID], layer2Blocked[b.ID], deskEvsErr != nil, now, cardReader)
		if th.Agent != nil && th.Agent.Status == "blocked" {
			if p := s.readLivePrompt(b, th.Agent); p != nil {
				if item, ok := s.buildPromptItem(th, *p, now); ok {
					res.hasPrompt = true
					res.prompt = item
				}
			}
		}

		needQuestion := b.Status == StatusNeedsMe && !answered(th)
		msLimit := inboxRowMaxMilestones
		if needQuestion && inboxMaxMilestones > msLimit {
			msLimit = inboxMaxMilestones
		}
		rawMilestones := cardReader.loadMilestones(b.ID, msLimit)

		if needQuestion {
			qItem := s.buildQuestionItemWithCards(th, pendingPlans, now, cardReader, rawMilestones)
			qItem.Autonomy = taskAuto
			if parked, kind, until := classifyNeedsYou(s.fullCfg, th, snoozes, now); parked {
				qItem.Parked = true
				qItem.parkedKind = kind
				qItem.ParkedReason = formatParkedReason(kind, until, b.UpdatedAt, now)
				if !until.IsZero() {
					u := until
					qItem.SnoozedUntil = &u
				}
				res.parkedQ = true
				res.parkedKind = kind
			}
			res.hasQ = true
			res.question = qItem
		}
		if classify(th) == GroupReady && th.PR != nil {
			readyItem := s.buildReadyPRItem(th)
			readyItem.Autonomy = taskAuto
			res.hasReady = true
			res.ready = readyItem
		}
		rowDetails := buildInboxRowDetailsWithRuntimeAndMilestones(th, runtimeFn(th, st.Threads[b.ID], now), rawMilestones)
		res.repo = rowDetails.Repo
		if th.PR != nil {
			prCopy := *th.PR
			res.pr = &prCopy
		}
		if b.Status == StatusInProgress {
			ipItem := buildInboxInProgressItemWithDetails(th, prog, rowDetails, now)
			ipItem.Autonomy = taskAuto
			res.hasIP = true
			res.ip = ipItem
		}
		fleetItem, grp := buildInboxFleetThreadWithDetails(th, prog, rowDetails, now)
		fleetItem.Autonomy = taskAuto
		res.fleet = fleetItem
		res.grp = grp
		results[i] = res
	}

	if len(active) >= 8 {
		workers := min(8, runtime.GOMAXPROCS(0))
		if workers < 2 {
			workers = 2
		}
		chunk := (len(active) + workers - 1) / workers
		for w := 0; w < workers; w++ {
			lo := w * chunk
			if lo >= len(active) {
				break
			}
			hi := min(len(active), lo+chunk)
			workWG.Add(1)
			go func(start, end int) {
				defer workWG.Done()
				for idx := start; idx < end; idx++ {
					processActiveIdx(idx)
				}
			}(lo, hi)
		}
	} else {
		for i := range active {
			processActiveIdx(i)
		}
	}
	workWG.Wait()

	repoByBead := make(map[string]string, len(active))
	prByBead := make(map[string]PR, len(active))
	snap.Fleet = make([]inboxFleetThread, 0, len(active))
	parkedSnoozed, parkedDormant := 0, 0
	for i := range results {
		r := &results[i]
		if !r.ok {
			continue
		}
		if r.hasPrompt {
			snap.Prompts = append(snap.Prompts, r.prompt)
		}
		if r.hasQ {
			if r.parkedQ {
				if r.parkedKind == parkedReasonSnoozed {
					parkedSnoozed++
				} else {
					parkedDormant++
				}
				snap.ParkedQuestions = append(snap.ParkedQuestions, r.question)
			} else {
				snap.Questions = append(snap.Questions, r.question)
			}
		}
		if r.hasReady {
			snap.ReadyToMerge = append(snap.ReadyToMerge, r.ready)
		}
		if r.repo != "" {
			repoByBead[r.beadID] = r.repo
		}
		if r.pr != nil {
			prByBead[r.beadID] = *r.pr
		}
		if r.hasIP {
			snap.InProgress = append(snap.InProgress, r.ip)
		}
		snap.Fleet = append(snap.Fleet, r.fleet)
		recordFleetCount(&snap.FleetCounts, r.grp)
	}
	sortInboxInProgress(snap.InProgress)
	sortInboxFleet(snap.Fleet)
	snap.StaleTriage = staleItems
	snap.FleetCounts.InProgress = len(snap.InProgress)
	snap.FleetCounts.StaleTriage = len(snap.StaleTriage)

	sort.SliceStable(snap.Prompts, func(i, j int) bool {
		a, b := snap.Prompts[i], snap.Prompts[j]
		return compareNeedsYouKeys(
			needsYouSortKey{Priority: a.Priority, At: a.effectiveAt, Class: -1, ID: a.Bead},
			needsYouSortKey{Priority: b.Priority, At: b.effectiveAt, Class: -1, ID: b.Bead},
		) < 0
	})
	sortQuestions := func(qs []inboxQuestion, separateSnoozed bool) {
		sort.SliceStable(qs, func(i, j int) bool {
			qi, qj := qs[i], qs[j]
			if separateSnoozed && (qi.parkedKind == parkedReasonSnoozed) != (qj.parkedKind == parkedReasonSnoozed) {
				return qi.parkedKind != parkedReasonSnoozed
			}
			ci, cj := -1, -1
			if qi.Class != nil {
				ci = *qi.Class
			}
			if qj.Class != nil {
				cj = *qj.Class
			}
			return compareNeedsYouKeys(
				needsYouSortKey{Critical: qi.Critical, Priority: qi.Priority, At: qi.effectiveAt, Class: ci, ID: qi.Bead},
				needsYouSortKey{Critical: qj.Critical, Priority: qj.Priority, At: qj.effectiveAt, Class: cj, ID: qj.Bead},
			) < 0
		})
	}
	sortQuestions(snap.Questions, false)
	sortQuestions(snap.ParkedQuestions, true)
	sort.Slice(snap.ReadyToMerge, func(i, j int) bool {
		return snap.ReadyToMerge[i].Bead < snap.ReadyToMerge[j].Bead
	})

	if proposalsErr != nil {
		snap.Warnings = append(snap.Warnings, "distill proposals unavailable: "+proposalsErr.Error())
	} else {
		snap.Proposals = proposals
	}

	if rawDlgsErr != nil {
		snap.Warnings = append(snap.Warnings, "delegations unavailable: "+rawDlgsErr.Error())
	} else {
		dlgs, activeD, parkedD, recentD := projectInboxDelegations(rawDlgs, deskEvs)
		enrichDelegationContext(dlgs, repoByBead, prByBead)
		snap.Delegations = dlgs
		snap.FleetCounts.ActiveDelegations = activeD
		snap.FleetCounts.ParkedDelegations = parkedD
		snap.FleetCounts.RecentDelegations = recentD
	}
	snap.HandoffResults = collectInboxHandoffResults(deskEvs, snap.Delegations)
	snap.TaskIndex = buildInboxTaskLinkIndex(staleSource, closedBeads, snap.Delegations)

	snap.Desk = &deskSummary

	snap.Counts = inboxCounts{
		Prompts:         len(snap.Prompts),
		Questions:       len(snap.Questions),
		ParkedQuestions: len(snap.ParkedQuestions),
		Plans:           len(snap.Plans),
		Proposals:       len(snap.Proposals),
		ReadyToMerge:    len(snap.ReadyToMerge),
	}
	if len(snap.ParkedQuestions) > 0 {
		snap.ParkedSummary = formatParkedBreakdown(parkedSnoozed, parkedDormant)
	}
	snap.DefaultTab = "inbox"
	if snap.Counts.Total() == 0 && snap.Desk != nil && snap.Desk.Alive {
		snap.DefaultTab = "desk"
	}
	return &cachedInboxBase{
		gen:            gen,
		builtAt:        now,
		stateRoot:      stateRoot,
		stateStamp:     stateStamp,
		snap:           snap,
		autonomyRemote: autonomyRemote,
		autonomySelf:   autonomySelf,
	}
}

func (s *tapServer) readLivePrompt(b Bead, a *Agent) *ApprovalPrompt {
	if a == nil {
		return nil
	}
	host := beadHost(b)
	if host == "" {
		host = localHost
	}
	p, err := readAgentPrompt(s.env, host, a)
	if err != nil {
		return nil
	}
	return &p
}

func (s *tapServer) buildPromptItem(th Thread, p ApprovalPrompt, now time.Time) (inboxPrompt, bool) {
	links, err := mintTapLinks(s.secret, "", th.Bead.ID, p, now)
	if err != nil || len(links) == 0 {
		return inboxPrompt{}, false
	}
	opts := make([]inboxPromptOption, 0, len(links))
	for _, l := range links {
		opts = append(opts, inboxPromptOption{
			Number:   l.Option.Number,
			Label:    l.Option.Label,
			Selected: l.Option.Selected,
			Path:     l.URL,
			URL:      s.linkURL(l.URL),
		})
	}
	ages := computeBeadAges(th.Bead, now)
	item := inboxPrompt{
		Bead:        th.Bead.ID,
		Title:       th.Bead.Title,
		Priority:    th.Bead.Priority,
		UpdatedAt:   th.Bead.UpdatedAt,
		Age:         ages.Waiting,
		OpenAge:     ages.Open,
		Level:       th.Level,
		Hash:        p.Hash,
		Summary:     p.Summary(),
		Lines:       slices.Clone(p.Lines),
		Countdown:   p.Countdown,
		Expires:     links[0].Exp,
		Options:     opts,
		effectiveAt: effectiveBeadTime(th.Bead),
	}
	if th.Agent != nil {
		item.AgentKind = th.Agent.Kind
		item.AgentStatus = th.Agent.Status
	}
	return item, true
}

func (s *tapServer) buildQuestionItem(th Thread, pendingPlans map[string]string, now time.Time) (item inboxQuestion) {
	return s.buildQuestionItemWithCards(th, pendingPlans, now, nil, loadMilestones(th.Bead.ID, inboxMaxMilestones))
}

func (s *tapServer) buildQuestionItemWithCards(th Thread, pendingPlans map[string]string, now time.Time, cards *inboxCardReader, milestones []tapMilestoneCard) (item inboxQuestion) {
	b := th.Bead
	ages := computeBeadAges(b, now)
	item = inboxQuestion{
		Bead:        b.ID,
		Title:       b.Title,
		Priority:    b.Priority,
		UpdatedAt:   b.UpdatedAt,
		Age:         ages.Waiting,
		OpenAge:     ages.Open,
		Level:       th.Level,
		Milestones:  milestones,
		effectiveAt: effectiveBeadTime(b),
	}
	defer func() {
		item.Repo = questionRepoName(th, item.Evidence)
		if item.Evidence != nil && isSafeHTTPURL(item.Evidence.PRURL) {
			item.PRURL = item.Evidence.PRURL
			item.PRNumber = extractPRNumberFromURL(item.Evidence.PRURL)
		}
		if item.PRURL == "" && th.PR != nil && isSafeHTTPURL(th.PR.URL) {
			item.PRURL = th.PR.URL
		}
		if item.PRNumber == 0 && th.PR != nil && th.PR.Number > 0 {
			item.PRNumber = th.PR.Number
		}
	}()

	// 1. RUN: commands take precedence and stay strictly read-only.
	if cmd := pendingCommand(b.Notes); cmd != "" {
		item.Kind = "run"
		item.RunCommand = cmd
		notes := substantiveWaitingNotes(b.Notes)
		if n := waitingNotes(notes); n > 0 {
			item.Lines = notes[len(notes)-n:]
		}
		if reason := pendingCommandReason(b.Notes); reason != "" {
			item.Question = reason
		} else {
			item.Question = "Command waiting for you to run"
			for _, l := range item.Lines {
				if !strings.HasPrefix(l, "RUN:") && !isClassLine(l) {
					item.Question = l
					break
				}
			}
		}
		item.Critical = extractNoteCritical(b.Notes)
		if text, cn := extractNoteClass(b.Notes); cn >= 0 {
			item.Class = inboxIntPtr(cn)
			item.ClassText = text
		}
		if ev := buildNoteEvidence(b.Notes, pendingPlans); !ev.empty() {
			item.Evidence = ev
		}
		return item
	}

	// 2. Check for a live QUESTION:/OPTIONS: block in bd notes.
	q, hasLiveOpts := parseNeedsMeQuestion(b.Notes)
	card, hasCard := cards.loadQuestionCard(b.ID)

	if hasLiveOpts {
		// Structured card applies when it matches the live question hash (or
		// carries no hash and matches the option count).
		cardMatches := hasCard && (card.Hash == "" || card.Hash == q.Hash)
		links, err := mintQuestionTapLinks(s.secret, "", b.ID, q, now)
		if err == nil && len(links) == len(q.Options) {
			exp := links[0].Exp
			item.Expires = &exp
			item.Tappable = true
		}
		if ft, err := mintQuestionFreeTextTapLink(s.secret, "", b.ID, q, now); err == nil {
			item.FreeText = &inboxFreeTextLink{
				Path:     ft.URL,
				URL:      s.linkURL(ft.URL),
				MaxChars: tapMaxFreeTextRunes,
			}
			if item.Expires == nil {
				exp := ft.Exp
				item.Expires = &exp
			}
			item.Tappable = true
		}

		if cardMatches {
			item.Kind = "structured"
			item.Question = card.Question
			item.Details = card.Details
			item.Critical = card.Critical || (len(q.Lines) > 0 && strings.HasPrefix(q.Lines[0], "CRITICAL:"))
			if card.Class != nil {
				item.Class = inboxIntPtr(*card.Class)
				item.ClassText = formatClassText(*card.Class, card.ClassReason)
			} else if q.ClassN >= 0 {
				item.Class = inboxIntPtr(q.ClassN)
				item.ClassText = q.Class
			}
			item.Recommendation = cloneTapCardRecommendation(card.Recommendation)
			if item.Recommendation == nil {
				item.Recommendation = extractNoteRecommendation(q.Lines)
			}
			cardOpts := make(map[int]tapCardOption, len(card.Options))
			for _, co := range card.Options {
				cardOpts[co.Number] = co
			}
			for i, o := range q.Options {
				opt := inboxQuestionOption{
					Number: o.Number,
					Label:  o.Label,
				}
				if co, ok := cardOpts[o.Number]; ok {
					if strings.TrimSpace(co.Label) != "" {
						opt.Label = co.Label
					}
					opt.Description = co.Description
					if co.Class != nil {
						opt.Class = inboxIntPtr(*co.Class)
					}
				}
				if item.Recommendation != nil && item.Recommendation.Option == o.Number {
					opt.Recommended = true
				}
				if item.Tappable && i < len(links) {
					opt.Path = links[i].URL
					opt.URL = s.linkURL(links[i].URL)
				}
				item.Options = append(item.Options, opt)
			}
			item.Evidence = mergeEvidence(card.Evidence, b.Notes, pendingPlans)
			return item
		}

		// Standard OPTIONS: question from bd notes (or fallback when card is
		// missing, malformed, or stale).
		item.Kind = "options"
		item.Lines = slices.Clone(q.Lines)
		item.Question = q.Summary()
		if len(q.Lines) > 0 {
			item.Question = strings.TrimSpace(strings.TrimPrefix(q.Lines[0], "CRITICAL:"))
			if len(q.Lines) > 1 {
				item.Details = strings.Join(q.Lines[1:], "\n")
			}
		}
		item.Critical = len(q.Lines) > 0 && strings.HasPrefix(q.Lines[0], "CRITICAL:")
		if q.ClassN >= 0 {
			item.Class = inboxIntPtr(q.ClassN)
			item.ClassText = q.Class
		}
		item.Recommendation = extractNoteRecommendation(q.Lines)
		for i, o := range q.Options {
			opt := inboxQuestionOption{
				Number: o.Number,
				Label:  o.Label,
			}
			if item.Recommendation != nil && item.Recommendation.Option == o.Number {
				opt.Recommended = true
			}
			if item.Tappable && i < len(links) {
				opt.Path = links[i].URL
				opt.URL = s.linkURL(links[i].URL)
			}
			item.Options = append(item.Options, opt)
		}
		if ev := buildNoteEvidence(b.Notes, pendingPlans); !ev.empty() {
			item.Evidence = ev
		}
		return item
	}

	// 3. No live OPTIONS: block in bd notes. If a fresh structured card exists
	// for this active needs_me bead (and wasn't already answered in notes),
	// render its rich card read-only (never minting tap links that would fail
	// beadQuestion's live-note check).
	if hasCard && (card.Hash == "" || !questionCardAnswered(b.Notes, card.Hash)) {
		item.Kind = "structured"
		item.Question = card.Question
		item.Details = card.Details
		item.Critical = card.Critical || extractNoteCritical(b.Notes)
		if card.Class != nil {
			item.Class = inboxIntPtr(*card.Class)
			item.ClassText = formatClassText(*card.Class, card.ClassReason)
		} else if text, cn := extractNoteClass(b.Notes); cn >= 0 {
			item.Class = inboxIntPtr(cn)
			item.ClassText = text
		}
		item.Recommendation = cloneTapCardRecommendation(card.Recommendation)
		for _, co := range card.Options {
			opt := inboxQuestionOption{
				Number:      co.Number,
				Label:       co.Label,
				Description: co.Description,
			}
			if co.Class != nil {
				opt.Class = inboxIntPtr(*co.Class)
			}
			if item.Recommendation != nil && item.Recommendation.Option == co.Number {
				opt.Recommended = true
			}
			item.Options = append(item.Options, opt)
		}
		item.Evidence = mergeEvidence(card.Evidence, b.Notes, pendingPlans)
		return item
	}

	// 4. Free-text needs_me note: tappable via free-text confirm page when a
	// live question is present; read-only fallback when the bead has no note text.
	item.Kind = "free_text"
	if fq, ok := parseFreeTextNeedsMeQuestion(b.Notes); ok {
		if ft, err := mintQuestionFreeTextTapLink(s.secret, "", b.ID, fq, now); err == nil {
			exp := ft.Exp
			item.Expires = &exp
			item.Tappable = true
			item.FreeText = &inboxFreeTextLink{
				Path:     ft.URL,
				URL:      s.linkURL(ft.URL),
				MaxChars: tapMaxFreeTextRunes,
			}
		}
	}
	notes := substantiveWaitingNotes(b.Notes)
	if n := waitingNotes(notes); n > 0 {
		item.Lines = notes[len(notes)-n:]
	}
	if active := strings.TrimSpace(activeQuestionText(b.Notes)); active != "" {
		item.Question = active
	} else if len(item.Lines) > 0 {
		item.Question = item.Lines[len(item.Lines)-1]
	} else {
		item.Question = "(needs_me — no note text recorded)"
	}
	item.Critical = extractNoteCritical(b.Notes)
	if text, cn := extractNoteClass(b.Notes); cn >= 0 {
		item.Class = inboxIntPtr(cn)
		item.ClassText = text
	}
	if ev := buildNoteEvidence(b.Notes, pendingPlans); !ev.empty() {
		item.Evidence = ev
	}
	return item
}

func (s *tapServer) buildReadyPRItem(th Thread) inboxReadyPR {
	pr := th.PR
	class, _ := s.fullCfg.actionClass(th.Bead, "merge", "", "")
	if m := prURL.FindStringSubmatch(pr.URL); m != nil {
		_, name, _ := strings.Cut(m[1], "/")
		class = max(class, s.fullCfg.Autonomy.MergeClass[name])
	}
	safeURL := ""
	if isSafeHTTPURL(pr.URL) {
		safeURL = pr.URL
	}
	return inboxReadyPR{
		Bead:           th.Bead.ID,
		Title:          th.Bead.Title,
		Level:          th.Level,
		MergeClass:     class,
		PRNumber:       pr.Number,
		PRTitle:        pr.Title,
		PRURL:          safeURL,
		HeadSHA:        pr.HeadSHA,
		ShortSHA:       short(pr.HeadSHA),
		ChecksSummary:  checkSummary(th.Checks),
		ChecksPassing:  th.Checks.Passing,
		ChecksPending:  th.Checks.Pending,
		ChecksFailing:  slices.Clone(th.Checks.Failing),
		ReviewState:    approval(pr),
		ReviewDecision: pr.ReviewDecision,
		AutoMerge:      pr.AutoMerge != nil,
	}
}

func (s *tapServer) collectPendingPlans(activeByID map[string]Bead, now time.Time) []inboxPlan {
	digests, err := listPlanDigests()
	return s.collectPendingPlansFromDigests(digests, err, activeByID, now)
}

func (s *tapServer) collectPendingPlansFromDigests(digests []string, err error, activeByID map[string]Bead, now time.Time) []inboxPlan {
	if err != nil {
		s.logf("tap: list plans: %v", err)
		return []inboxPlan{}
	}
	if len(digests) == 0 {
		return []inboxPlan{}
	}
	out := []inboxPlan{}
	for _, digestRef := range digests {
		p, digest, err := loadPlan(digestRef)
		if err != nil {
			continue
		}
		events, err := readPlanEvents(digest)
		if err != nil || len(events) == 0 {
			continue
		}
		b, known := activeByID[p.Bead]
		if !known && s.env.show != nil {
			if shown, serr := s.env.show(p.Bead); serr == nil {
				b = shown
			}
		}
		item, pending, _ := s.describePlan(p, digest, events, b, now)
		if pending {
			out = append(out, item)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Class != out[j].Class {
			return out[i].Class > out[j].Class
		}
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].Digest < out[j].Digest
	})
	return out
}

// describePlan classifies a stored plan's approval state at now, returning
// pending=true when it is waiting for operator approval (needs_me, expired, or
// checked with pass == false, and neither done/failed nor belonging to a
// closed bead).
func (s *tapServer) describePlan(p Plan, digest string, events []planEvent, b Bead, now time.Time) (inboxPlan, bool, string) {
	if len(events) == 0 {
		return inboxPlan{}, false, "plan has not been checked"
	}
	if b.Status == StatusClosed {
		return inboxPlan{}, false, p.Bead + " is closed"
	}
	status, why, pending, reason := planPendingStatus(events, now)
	if !pending {
		return inboxPlan{}, false, reason
	}

	if b.ID == "" {
		b.ID = p.Bead
	}
	steps := make([]inboxPlanStep, 0, len(p.Steps))
	topClass := 0
	for i, st := range p.Steps {
		c, stepWhy := s.fullCfg.stepClass(b, st)
		topClass = max(topClass, c)
		ps := inboxPlanStep{
			Number: i + 1,
			Op:     st.Op,
			Target: st.Target,
			Text:   st.Text,
			Class:  c,
			Why:    stepWhy,
		}
		if st.Op == "iac.apply" {
			ps.IaC = readPlanStepIaC(st)
		}
		steps = append(steps, ps)
	}
	// If the latest recorded event carried a higher class, don't under-report.
	lastEv := events[len(events)-1]
	if lastEv.Class > topClass {
		topClass = lastEv.Class
	}
	level := ""
	if b.Title != "" || b.Status != "" {
		level = s.fullCfg.beadMark(b)
	}
	approvePath := "/desk/plan/" + digest
	return inboxPlan{
		Bead:        p.Bead,
		Title:       b.Title,
		Level:       level,
		Digest:      digest,
		ShortDigest: short(digest),
		Status:      status,
		Why:         why,
		State:       planStateFor(s.fullCfg, events, digest, now),
		Class:       topClass,
		UpdatedAt:   lastEv.At,
		Steps:       steps,
		ApprovePath: approvePath,
		ApproveURL:  s.linkURL(approvePath),
	}, true, ""
}

func planPendingStatus(events []planEvent, now time.Time) (status, why string, pending bool, notPendingReason string) {
	if runEv, hasRun := lastRun(events); hasRun {
		switch runEv.Kind {
		case planDone:
			return "", "", false, "already done"
		case planFailed:
			return "", "", false, "run failed"
		case planNeedsMe, planExpired:
			if a, ok := liveApproval(events, now); ok && !a.At.Before(runEv.At) {
				return "", "", false, fmt.Sprintf("already approved by %s until %s", a.By, a.Expires.Format("15:04"))
			}
			return runEv.Kind, runEv.Why, true, ""
		default:
			return "", "", false, "run is in progress"
		}
	}
	if a, ok := liveApproval(events, now); ok {
		return "", "", false, fmt.Sprintf("already approved by %s until %s", a.By, a.Expires.Format("15:04"))
	}
	for _, e := range slices.Backward(events) {
		switch e.Kind {
		case planApproved:
			return planExpired, fmt.Sprintf("approval by %s expired at %s", e.By, e.Expires.Format("15:04")), true, ""
		case planChecked:
			if !e.Pass {
				return "waiting", e.Why, true, ""
			}
			return "", "", false, "passed check"
		}
	}
	return "", "", false, "not checked"
}

func readPlanStepIaC(st Step) *inboxPlanStepIaC {
	path := st.Args["preview"]
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	pc, err := checkPlan(data)
	if err != nil {
		return nil
	}
	_, stack, _ := strings.Cut(st.Target, ":")
	out := &inboxPlanStepIaC{
		Tool:    pc.Format,
		Target:  stack,
		Create:  pc.Counts["create"],
		Update:  pc.Counts["update"],
		Replace: pc.Counts["replace"],
		Delete:  pc.Counts["delete"] + pc.Counts["discard"],
		Counts:  pc.Counts,
		Summary: counts(pc),
	}
	for _, bl := range pc.Blocked {
		line := fmt.Sprintf("%s %s %s", bl.Op, orDash(bl.Type), bl.Name)
		if bl.Stateful {
			line += " (stateful)"
		}
		out.Blocked = append(out.Blocked, line)
	}
	return out
}

// Note parsing helpers for non-structured needs_me notes.

var (
	noteRecRe        = regexp.MustCompile(`(?i)\brecommendation:\s*(\d+)(?:\s*[—:-]\s*(.+))?`)
	notePlanDigestRe = regexp.MustCompile(`\b(?:plan\s+(?:approve|resume|status)\s+|digest[:\s]+)([0-9a-f]{8,64})\b`)
	noteGateEqRe     = regexp.MustCompile(`(?i)\b(create|update|replace|delete|destroy)\s*=\s*(\d+)\b`)
	noteGateNumOpRe  = regexp.MustCompile(`(?i)\b(\d+)\s+(create|update|replace|delete|destroy)s?\b`)
	noteGateOpNumRe  = regexp.MustCompile(`(?i)\b(create|update|replace|delete|destroy)\s+(\d+)\b`)
	noteRunURLRe     = regexp.MustCompile(`https?://[A-Za-z0-9.-]+(?::\d+)?/[\w.-]+/[\w.-]+/actions/runs/\d+\b(?:/(?:job|jobs|attempts)/\d+\b)*(?:/(?:\?[^\s<>"'\x60,;#]*)?|\?[^\s<>"'\x60,;#]*)?(?:#[^\s<>"'\x60,;]*)?`)
)

func extractNoteClass(notes string) (string, int) {
	lines := noteLines(notes)
	for i := len(lines) - 1; i >= 0; i-- {
		if text, n, ok := parseClassLine(lines[i]); ok && n >= 0 {
			return text, n
		}
	}
	return "", -1
}

func substantiveWaitingNotes(notes string) []string {
	after := linesAfterAnswer(noteLines(notes))
	var out []string
	for _, l := range after {
		if isNonAnswerHousekeepingNote(l) {
			continue
		}
		out = append(out, l)
	}
	return out
}

func extractNoteCritical(notes string) bool {
	if strings.HasPrefix(strings.TrimSpace(activeQuestionText(notes)), "CRITICAL:") {
		return true
	}
	lines := substantiveWaitingNotes(notes)
	start := max(0, len(lines)-waitingNotes(lines)-2)
	for i := len(lines) - 1; i >= start; i-- {
		if strings.HasPrefix(lines[i], "CRITICAL:") {
			return true
		}
	}
	return false
}

func extractNoteRecommendation(lines []string) *tapCardRecommendation {
	for _, l := range lines {
		if m := noteRecRe.FindStringSubmatch(l); m != nil {
			n, err := strconv.Atoi(m[1])
			if err == nil && n > 0 {
				return &tapCardRecommendation{
					Option:    n,
					Rationale: strings.TrimSpace(m[2]),
				}
			}
		}
	}
	return nil
}

func detectPlanDigest(notes string) string {
	lines := noteLines(notes)
	for i := len(lines) - 1; i >= 0; i-- {
		if m := notePlanDigestRe.FindStringSubmatch(lines[i]); m != nil {
			return m[1]
		}
	}
	return ""
}

func detectGateCounts(notes string) *tapIaCEvidence {
	lines := noteLines(notes)
	start := max(0, len(lines)-12)
	chunk := strings.Join(lines[start:], "\n")
	var ev tapIaCEvidence
	found := false
	add := func(op string, n int) {
		found = true
		switch strings.ToLower(op) {
		case "create":
			ev.Create = n
		case "update":
			ev.Update = n
		case "replace":
			ev.Replace = n
		case "delete", "destroy":
			ev.Delete = n
		}
	}
	for _, m := range noteGateEqRe.FindAllStringSubmatch(chunk, -1) {
		if n, err := strconv.Atoi(m[2]); err == nil {
			add(m[1], n)
		}
	}
	if !found {
		for _, m := range noteGateNumOpRe.FindAllStringSubmatch(chunk, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil {
				add(m[2], n)
			}
		}
	}
	if !found {
		for _, m := range noteGateOpNumRe.FindAllStringSubmatch(chunk, -1) {
			if n, err := strconv.Atoi(m[2]); err == nil {
				add(m[1], n)
			}
		}
	}
	if !found {
		return nil
	}
	ev.Summary = fmt.Sprintf("%d create, %d update, %d replace, %d delete", ev.Create, ev.Update, ev.Replace, ev.Delete)
	return &ev
}

func questionCardAnswered(notes, hash string) bool {
	if hash == "" {
		return false
	}
	needle := "[" + hash + "]"
	for _, l := range noteLines(notes) {
		if strings.HasPrefix(l, "NEEDS_ME ANSWERED:") && strings.Contains(l, needle) {
			return true
		}
	}
	return false
}

var unbalancedCloseDelims = map[byte]byte{
	')': '(',
	']': '[',
	'}': '{',
	'>': '<',
}

func trimTrailingRunURLPunct(s string) (string, bool) {
	if trimmed := strings.TrimSpace(s); trimmed != s {
		return trimmed, true
	}
	last := s[len(s)-1]
	if open, isClose := unbalancedCloseDelims[last]; isClose {
		if strings.Count(s, string(last)) > strings.Count(s, string(open)) {
			return s[:len(s)-1], true
		}
		return s, false
	}
	r, size := utf8.DecodeLastRuneInString(s)
	if strings.ContainsRune(".,;:!?#\"'`…”’»·", r) {
		return s[:len(s)-size], true
	}
	return s, false
}

// normalizeRunURL trims surrounding whitespace, wrapping delimiters, and
// trailing prose punctuation from a CI run URL so links from notes or card
// evidence do not break or duplicate on punctuation variants.
func normalizeRunURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if stripped := strings.TrimLeft(s, "<([{\"'`"); stripped != s {
		low := strings.ToLower(stripped)
		if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
			s = stripped
		}
	}
	for len(s) > 0 {
		next, changed := trimTrailingRunURLPunct(s)
		if !changed {
			break
		}
		s = next
	}
	if s == "" {
		return ""
	}
	if u, err := url.Parse(s); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.RawQuery == "" && u.Fragment == "" && len(u.Path) > 1 {
		s = strings.TrimRight(s, "/")
	}
	return s
}

func runURLDedupeKey(clean string) string {
	u, err := url.Parse(clean)
	if err != nil {
		return clean
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	if u.Path == "" {
		u.Path = "/"
	} else if len(u.Path) > 1 {
		u.Path = strings.TrimRight(u.Path, "/")
	}
	return u.String()
}

func cleanRunURLs(groups ...[]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, group := range groups {
		for _, raw := range group {
			u := normalizeRunURL(raw)
			if u == "" {
				continue
			}
			key := runURLDedupeKey(u)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, u)
		}
	}
	return out
}

func mergeSafeRunURLs(groups ...[]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, group := range groups {
		for _, raw := range group {
			u := normalizeRunURL(raw)
			if !isSafeHTTPURL(u) {
				continue
			}
			key := runURLDedupeKey(u)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, u)
		}
	}
	return out
}

func extractNoteRunURLs(notes string) []string {
	return mergeSafeRunURLs(noteRunURLRe.FindAllString(notes, -1))
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func extractActionsRunParts(segs []string) (runID, jobID, attemptID string) {
	for i := 0; i+2 < len(segs); i++ {
		if segs[i] != "actions" || segs[i+1] != "runs" {
			continue
		}
		if !isASCIIDigits(segs[i+2]) {
			return "", "", ""
		}
		runID = segs[i+2]
		for j := i + 3; j+1 < len(segs); j++ {
			if (segs[j] == "job" || segs[j] == "jobs") && isASCIIDigits(segs[j+1]) {
				jobID = segs[j+1]
			} else if segs[j] == "attempts" && isASCIIDigits(segs[j+1]) {
				attemptID = segs[j+1]
			}
		}
		return runID, jobID, attemptID
	}
	return "", "", ""
}

// extractCIRunLabel returns a clear external-link label (without the trailing
// arrow) for GitHub Actions /actions/runs/<id> (and optional /job/<id> or
// /attempts/<n>) URLs, or "" when a generic fallback label ("CI run" /
// "CI run #<n>") should be used.
func extractCIRunLabel(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	runID, jobID, attemptID := extractActionsRunParts(strings.Split(strings.Trim(u.Path, "/"), "/"))
	switch {
	case runID == "":
		return ""
	case jobID != "":
		return fmt.Sprintf("CI run %s · job %s", runID, jobID)
	case attemptID != "":
		return fmt.Sprintf("CI run %s · attempt %s", runID, attemptID)
	default:
		return "CI run " + runID
	}
}

func inboxRunLinks(urls []string) []tapCardLink {
	if len(urls) == 0 {
		return nil
	}
	out := make([]tapCardLink, len(urls))
	fallbackCount := 0
	for i, u := range urls {
		lbl := extractCIRunLabel(u)
		if lbl == "" {
			fallbackCount++
		}
		out[i] = tapCardLink{Label: lbl, URL: u}
	}
	fallbackNum := 0
	for i := range out {
		if out[i].Label == "" {
			if fallbackCount > 1 {
				fallbackNum++
				out[i].Label = fmt.Sprintf("CI run #%d", fallbackNum)
			} else {
				out[i].Label = "CI run"
			}
		}
	}
	return out
}

func buildNoteEvidence(notes string, pendingPlans map[string]string) *inboxEvidence {
	ev := &inboxEvidence{}
	if prs := NotedPRs(notes); len(prs) > 0 {
		last := prs[len(prs)-1]
		if isSafeHTTPURL(last) {
			ev.PRURL = last
		}
	}
	if runs := extractNoteRunURLs(notes); len(runs) > 0 {
		ev.RunURLs = runs
	}
	if d := detectPlanDigest(notes); d != "" {
		ev.PlanDigest = d
		if path := resolvePendingPlanPath(d, pendingPlans); path != "" {
			ev.PlanApprovePath = path
		}
	}
	if iac := detectGateCounts(notes); iac != nil {
		ev.IaC = iac
	}
	return ev
}

func mergeEvidence(cardEv *tapCardEvidence, notes string, pendingPlans map[string]string) *inboxEvidence {
	ev := buildNoteEvidence(notes, pendingPlans)
	if cardEv == nil {
		if ev.empty() {
			return nil
		}
		return ev
	}
	if isSafeHTTPURL(cardEv.PRURL) {
		ev.PRURL = strings.TrimSpace(cardEv.PRURL)
	}
	if cardEv.PlanDigest != "" {
		ev.PlanDigest = cardEv.PlanDigest
		ev.PlanApprovePath = resolvePendingPlanPath(cardEv.PlanDigest, pendingPlans)
	}
	if cardEv.CostEstimate != "" {
		ev.CostEstimate = cardEv.CostEstimate
	}
	ev.RunURLs = mergeSafeRunURLs(cardEv.RunURLs, ev.RunURLs)
	for _, l := range cardEv.Links {
		if isSafeHTTPURL(l.URL) {
			cleanLinkURL := strings.TrimSpace(l.URL)
			ev.Links = append(ev.Links, tapCardLink{Label: cmp.Or(strings.TrimSpace(l.Label), cleanLinkURL), URL: cleanLinkURL})
		}
	}
	if cardEv.IaC != nil {
		cp := *cardEv.IaC
		if cp.Summary == "" {
			cp.Summary = fmt.Sprintf("%d create, %d update, %d replace, %d delete", cp.Create, cp.Update, cp.Replace, cp.Delete)
		}
		ev.IaC = &cp
	}
	if ev.empty() {
		return nil
	}
	return ev
}

func resolvePendingPlanPath(digest string, pendingPlans map[string]string) string {
	if path, ok := pendingPlans[digest]; ok {
		return path
	}
	if len(digest) >= 8 {
		for k, path := range pendingPlans {
			if strings.HasPrefix(k, digest) {
				return path
			}
		}
	}
	return ""
}

func formatClassText(n int, reason string) string {
	if reason != "" {
		return fmt.Sprintf("%d — %s", n, reason)
	}
	return strconv.Itoa(n)
}

func inboxIntPtr(v int) *int { return &v }

var tapInboxFuncs = template.FuncMap{
	"joinLines": func(lines []string) string { return strings.Join(lines, "\n") },
	"classBadge": func(c *int, text string) string {
		if c == nil {
			return ""
		}
		num := strconv.Itoa(*c)
		reason := strings.TrimSpace(text)
		if rest, ok := strings.CutPrefix(reason, num); ok {
			reason = strings.TrimSpace(strings.TrimLeft(rest, "—-:· "))
		}
		if reason != "" {
			return fmt.Sprintf("C%d — %s", *c, reason)
		}
		return "C" + num
	},
	"classNum": func(c *int) string {
		if c == nil {
			return ""
		}
		return fmt.Sprintf("C%d", *c)
	},
	"classTone": func(c *int, critical bool) string {
		if critical {
			return "crit"
		}
		if c == nil {
			return "neutral"
		}
		switch {
		case *c >= 8:
			return "crit"
		case *c == 7:
			return "high"
		case *c >= 4:
			return "med"
		default:
			return "low"
		}
	},
	"planClassTone": func(c int) string {
		switch {
		case c >= 8:
			return "crit"
		case c == 7:
			return "high"
		case c >= 4:
			return "med"
		default:
			return "low"
		}
	},
	"shortDigest": short,
	"fmtTime": func(v any) string {
		switch t := v.(type) {
		case time.Time:
			if t.IsZero() {
				return ""
			}
			return t.Local().Format("15:04")
		case *time.Time:
			if t == nil || t.IsZero() {
				return ""
			}
			return t.Local().Format("15:04")
		default:
			return ""
		}
	},
	"fmtStamp": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Local().Format("2006-01-02 15:04:05 MST")
	},
	"milestoneTone": func(status string) string {
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "ok":
			return "ok"
		case "warn":
			return "warn"
		case "blocked":
			return "crit"
		default:
			return "info"
		}
	},
	"delegationTone": delegationBadgeTone,
	"fleetGroupTone": fleetGroupBadgeTone,
	"stageTone":      stageBadgeTone,
	"triageTone":     triageSignalTone,
	"ageTitle": func(waitAge, openAge string) string {
		if waitAge != "" && openAge != "" && waitAge != openAge {
			return "Waiting " + waitAge + " · open " + openAge
		}
		if waitAge != "" {
			return "Age " + waitAge
		}
		return ""
	},
	"shortID":           shortDisplayID,
	"runLinks":          inboxRunLinks,
	"delegationAskBead": delegationAskBead,
	"joinComma":         func(vals []string) string { return strings.Join(vals, ",") },
	"rowDetailsFor":     rowDetailsFor,
	"autonomyBadgeFor":  autonomyBadgeFor,
	"autonomyJSON":      encodeAutonomyJSONAttr,
	"workerModelLabel":  formatWorkerModelBadge,
	"quotaWaitTone":     quotaWaitBadgeTone,
	"canCloseBead": func(id string) bool {
		return id != "" && id != layer2Target && isValidDeskAutonomyBeadID(id)
	},
	"taskPath": deskTaskPath,
	"totalDelegations": func(c inboxFleetCounts) int {
		return c.ActiveDelegations + c.ParkedDelegations + c.RecentDelegations
	},
	"ssrDelegations": func(list []inboxDelegation) []inboxDelegation {
		if len(list) > inboxSSRInitialWindow {
			return list[:inboxSSRInitialWindow]
		}
		return list
	},
	"ssrInProgress": func(list []inboxInProgressItem) []inboxInProgressItem {
		if len(list) > inboxSSRInitialWindow {
			return list[:inboxSSRInitialWindow]
		}
		return list
	},
	"ssrStaleTriage": func(list []inboxStaleTriageItem) []inboxStaleTriageItem {
		if len(list) > inboxSSRInitialWindow {
			return list[:inboxSSRInitialWindow]
		}
		return list
	},
	"ssrFleet": func(list []inboxFleetThread) []inboxFleetThread {
		if len(list) > inboxSSRInitialWindow {
			return list[:inboxSSRInitialWindow]
		}
		return list
	},
	"ssrShown": func(n int) int {
		if n > inboxSSRInitialWindow {
			return inboxSSRInitialWindow
		}
		return n
	},
	"ssrRemaining": func(n int) int {
		if n > inboxSSRInitialWindow {
			return n - inboxSSRInitialWindow
		}
		return 0
	},
}

var tapInboxHeaderTmpl = template.Must(template.New("inbox-header").Funcs(tapInboxFuncs).Parse(`<header class="app-header">
  <div class="header-inner">
    <div class="top">
      <div class="brand">
        <button type="button" id="qm-sidebar-toggle" class="btn btn-sm sidebar-toggle" aria-expanded="false" aria-controls="qm-sidebar" aria-label="Toggle workspace sections sidebar" title="Toggle sections sidebar ([)">
          <span class="sidebar-toggle-icon" aria-hidden="true">☰</span>
          <span class="sidebar-toggle-label">Sections</span>
          <span id="qm-sidebar-toggle-badge" class="sidebar-toggle-badge{{if eq .Counts.Total 0}} hidden{{end}}" data-needs-you-count="{{.Counts.Total}}" aria-label="{{.Counts.Total}} {{if eq .Counts.Total 1}}item{{else}}items{{end}} needing attention">{{.Counts.Total}}</span>
        </button>
        <span id="qm-desk-dot" class="brand-dot{{if and .Desk .Desk.Alive}}{{if gt .Desk.UncertainInputs 0}} warn{{else if .Desk.Busy}} busy{{else}} live{{end}}{{end}}"></span>
        <h1>Quartermaster Desk</h1>
      </div>
      <div class="controls">
        <div class="layout-seg" role="group" aria-label="Workspace layout">
          <button type="button" class="layout-btn active" data-layout-mode="split" aria-pressed="true">Split</button>
          <button type="button" class="layout-btn" data-layout-mode="chat" aria-pressed="false">Chat</button>
          <button type="button" class="layout-btn" data-layout-mode="inbox" aria-pressed="false">Inbox</button>
        </div>
        <a class="btn" href="/desk">Refresh</a>
        {{if .Viewer.SelfHost}}<button type="button" id="qm-lock-btn" class="btn" title="Lock this passkey session immediately">Lock</button>{{end}}
        <label class="toggle"><input type="checkbox" id="qm-autorefresh"> Auto (30s)</label>
      </div>
    </div>
  </div>
</header>`))

var tapInboxSidebarTmpl = template.Must(template.New("inbox-sidebar").Funcs(tapInboxFuncs).Parse(`<div id="qm-sidebar-backdrop" class="qm-sidebar-backdrop" aria-hidden="true" hidden></div>
<aside id="qm-sidebar" class="qm-sidebar" aria-label="Workspace navigation">
  <div class="qm-sidebar-head">
    <span class="qm-sidebar-title">Sections</span>
    <button type="button" id="qm-sidebar-close" class="btn btn-xs qm-sidebar-close" aria-label="Close workspace sections sidebar" title="Close sidebar (Esc)">✕</button>
  </div>
  <nav id="qm-sidebar-nav" class="qm-sidebar-nav" aria-label="Workspace sections">
    <div class="qm-sidebar-group">
      <div class="qm-sidebar-group-label">Desk</div>
      <a id="qm-desk-pill" class="pill desk-pill qm-nav-item{{if and .Desk .Desk.Alive}}{{if gt .Desk.UncertainInputs 0}} warn{{else}} live{{end}}{{end}}" href="#desk" data-nav-section="desk"><span class="qm-nav-label">Desk</span><span id="qm-desk-pill-state" class="n">{{if and .Desk .Desk.Alive}}{{if gt .Desk.UncertainInputs 0}}Uncertain{{else if .Desk.Busy}}Streaming{{else}}Live{{end}}{{else}}Offline{{end}}</span></a>
    </div>
    <div class="qm-sidebar-group">
      <div class="qm-sidebar-group-label">Needs You</div>
      <a id="qm-prompts-pill" class="pill qm-nav-item{{if gt .Counts.Prompts 0}} has{{end}}" href="#prompts" data-nav-section="prompts"><span class="qm-nav-label">Prompts</span><span id="qm-prompts-count" class="n">{{.Counts.Prompts}}</span></a>
      <a id="qm-questions-pill" class="pill qm-nav-item{{if gt .Counts.Questions 0}} has{{end}}" href="#questions" data-nav-section="questions"><span class="qm-nav-label">Questions</span><span id="qm-questions-count" class="n">{{.Counts.Questions}}</span></a>
      <a id="qm-parked-pill" class="pill qm-nav-item{{if eq .Counts.ParkedQuestions 0}} hidden{{end}}" href="#parked" data-nav-section="parked"><span class="qm-nav-label">Parked</span><span id="qm-parked-count" class="n">{{.Counts.ParkedQuestions}}</span></a>
      <a id="qm-plans-pill" class="pill qm-nav-item{{if gt .Counts.Plans 0}} has{{end}}" href="#plans" data-nav-section="plans"><span class="qm-nav-label">Plans</span><span id="qm-plans-count" class="n">{{.Counts.Plans}}</span></a>
      <a id="qm-proposals-pill" class="pill qm-nav-item{{if gt .Counts.Proposals 0}} has{{end}}" href="#proposals" data-nav-section="proposals"><span class="qm-nav-label">Proposals</span><span id="qm-proposals-count" class="n">{{.Counts.Proposals}}</span></a>
      <a id="qm-ready-pill" class="pill qm-nav-item{{if gt .Counts.ReadyToMerge 0}} has{{end}}" href="#ready" data-nav-section="ready"><span class="qm-nav-label">Ready to Merge</span><span id="qm-ready-count" class="n">{{.Counts.ReadyToMerge}}</span></a>
    </div>
    <div class="qm-sidebar-group">
      <div class="qm-sidebar-group-label">Fleet &amp; Work</div>
      <a id="qm-in-progress-pill" class="pill qm-nav-item{{if gt .FleetCounts.InProgress 0}} has{{end}}" href="#in-progress" data-nav-section="in-progress"><span class="qm-nav-label">In Progress</span><span id="qm-in-progress-count" class="n">{{.FleetCounts.InProgress}}</span></a>
      <a id="qm-stale-pill" class="pill qm-nav-item{{if gt .FleetCounts.StaleTriage 0}} has-warn{{end}}" href="#stale-triage" data-nav-section="stale-triage"><span class="qm-nav-label">Stale / Triage</span><span id="qm-stale-count" class="n">{{.FleetCounts.StaleTriage}}</span></a>
      <a id="qm-delegations-pill" class="pill qm-nav-item{{if or (gt .FleetCounts.ActiveDelegations 0) (gt (len .HandoffResults) 0)}} has{{end}}" href="#delegations" data-nav-section="delegations"><span class="qm-nav-label">Delegations</span><span id="qm-delegations-count" class="n">{{totalDelegations .FleetCounts}}</span></a>
      <a id="qm-fleet-pill" class="pill qm-nav-item{{if gt .FleetCounts.Working 0}} has{{end}}" href="#fleet" data-nav-section="fleet"><span class="qm-nav-label">Fleet</span><span id="qm-fleet-count" class="n">{{.FleetCounts.TotalThreads}}</span></a>
    </div>
  </nav>
</aside>`))

var tapInboxBodyTmpl = template.Must(template.New("inbox-body").Funcs(tapInboxFuncs).Parse(`{{template "body_top" .}}{{template "body_questions" .}}{{template "body_mid" .}}{{template "body_delegations" .}}{{template "body_in_progress" .}}{{template "body_stale_triage" .}}{{template "body_fleet" .}}{{define "body_top"}}  <section id="desk" class="pane pane-desk" aria-label="Streaming desk chat">
    <div id="desk-panel" class="desk-panel">
      <div class="desk-head">
        <div class="desk-head-left">
          <h2>Desk Chat</h2>
          <span id="desk-status-tag" class="tag{{if and .Desk .Desk.Alive}}{{if gt .Desk.UncertainInputs 0}} warn{{else if .Desk.Busy}} med{{else}} ok{{end}}{{end}}">{{if and .Desk .Desk.Alive}}{{if .Desk.Busy}}Streaming{{else}}Live{{end}}{{else}}Offline (opt-in){{end}}</span>
          <span id="desk-session-tag" class="tag mono{{if or (not .Desk) (eq .Desk.SessionID "")}} hidden{{end}}">{{if and .Desk .Desk.SessionID}}session {{shortID .Desk.SessionID}}{{end}}</span>
        </div>
        <div class="desk-head-actions">
          <div class="desk-seg" role="group" aria-label="Assistant message format">
            <button type="button" id="desk-format-md-btn" class="desk-seg-btn active" data-desk-format="markdown" aria-pressed="true" title="Render assistant replies as Markdown">Markdown</button>
            <button type="button" id="desk-format-raw-btn" class="desk-seg-btn" data-desk-format="raw" aria-pressed="false" title="Show raw plain-text assistant replies">Raw</button>
          </div>
          <div class="desk-seg" role="group" aria-label="Assistant activity visibility">
            <button type="button" id="desk-activity-responses-btn" class="desk-seg-btn active" data-desk-activity="responses" aria-pressed="true" title="Show only assistant responses (default; hide thinking and tool activity)">Responses</button>
            <button type="button" id="desk-activity-all-btn" class="desk-seg-btn" data-desk-activity="all" aria-pressed="false" title="Show thinking, tool activity, and assistant responses">All</button>
          </div>
          <button type="button" id="desk-follow-btn" class="desk-toggle-btn active" data-desk-follow="on" data-desk-follow-state="following" aria-pressed="true" title="Auto-follow latest messages is on (click to disable)">Follow</button>
          <button type="button" id="desk-rotate-btn" class="btn btn-sm" title="Rotate model context between settled turns without clearing timeline" disabled>New context</button>
          <button type="button" id="desk-reconnect-btn" class="btn btn-sm" title="Reload snapshot and reconnect event stream">Sync</button>
        </div>
      </div>
      <div class="desk-wall-note">
        <span>Render-only stream &amp; chat input · Decision cards require explicit card confirmation</span>
      </div>
      <div id="desk-banners" class="desk-banners">{{if or (not .Desk) (not .Desk.Alive)}}<div class="desk-banner offline"><div class="desk-banner-title"><span>Background desk daemon is offline (opt-in)</span></div><div class="desk-banner-body">Needs You decision cards and Delegations &amp; Fleet remain fully active. Start the opt-in daemon with <code>quartermaster desk daemon start</code> to enable live streaming chat. Any unsent draft stays saved locally in this browser.</div></div>{{end}}</div>
      <div class="desk-timeline-wrap">
        <div id="desk-timeline" class="desk-timeline" role="log" aria-live="polite" aria-relevant="additions text">
          <div class="desk-empty">{{if and .Desk .Desk.Alive}}Connecting to desk stream…{{else}}No desk chat history yet.{{end}}</div>
        </div>
        <button type="button" id="desk-jump-latest" class="btn btn-sm btn-primary jump-latest hidden">Jump to latest</button>
      </div>
      <form id="desk-composer" class="desk-composer" autocomplete="off">
        <div id="desk-attachments-preview" class="composer-attachments hidden" aria-label="Pending image attachments"></div>
        <div class="composer-row">
          <input type="file" id="desk-attach-input" class="composer-attach-input" accept="image/png,image/jpeg,image/webp,image/gif" multiple aria-label="Attach images">
          <button type="button" id="desk-attach-btn" class="btn composer-attach" title="Attach image (PNG, JPEG, WebP, GIF · max 4 · 5 MiB each)" aria-label="Attach image">+ Image</button>
          <textarea id="desk-input" class="composer-input" rows="2" placeholder="Message desk… (paste/drop images · Cmd/Ctrl+Enter to send)" aria-label="Message desk"></textarea>
          <button type="submit" id="desk-send-btn" class="btn btn-primary composer-send" disabled>Send</button>
        </div>
        <div class="composer-status">
          <span id="desk-composer-status"></span>
          <span id="desk-draft-meta"></span>
        </div>
      </form>
    </div>
  </section>

  <div class="pane pane-inbox">
{{range .Warnings}}
<div class="warn-banner">{{.}}</div>
{{end}}

{{if eq .Counts.Total 0}}
<div class="empty-all">All caught up — no active approval prompts, questions, pending plans, distill proposals, or ready-to-merge PRs right now.{{if gt .Counts.ParkedQuestions 0}} ({{.Counts.ParkedQuestions}} parked / dormant below.){{end}}</div>
{{end}}

<section id="prompts">
  <div class="sec-head"><h2>Approval Prompts ({{.Counts.Prompts}})</h2></div>
  {{if eq (len .Prompts) 0}}
    <div class="sec-empty">No workers blocked at a parsed approval prompt.</div>
  {{end}}
  {{range .Prompts}}
  <article class="card{{if .Countdown}} crit{{end}}">
    <div class="card-meta">
      {{template "taskBadgeLink" .Bead}}
      <span class="tag prio-tag">P{{.Priority}}</span>
      {{if .Age}}<span class="tag age-tag"{{if ageTitle .Age .OpenAge}} title="{{ageTitle .Age .OpenAge}}"{{end}}>{{.Age}}</span>{{end}}
      {{if .Level}}<span class="tag">{{.Level}}</span>{{end}}
      {{if .AgentKind}}<span class="tag">{{.AgentKind}} {{.AgentStatus}}</span>{{end}}
      <span class="tag">[{{.Hash}}]</span>
      {{if .Countdown}}<span class="tag crit">auto-deny in {{.Countdown}}</span>{{end}}
    </div>
    {{if .Title}}<div class="card-title">{{.Title}}</div>{{end}}
    <pre>{{joinLines .Lines}}</pre>
    <div class="opts">
      {{range .Options}}
      <a class="opt-btn" href="{{.Path}}">
        <span class="opt-top">{{.Number}}. {{.Label}}</span>
      </a>
      {{end}}
    </div>
    <div class="hint">Tapping opens a live re-read confirm page before answering (one-time links expire {{fmtTime .Expires}}).</div>
  </article>
  {{end}}
</section>
{{end}}{{define "body_questions"}}
<section id="questions">
  <div class="sec-head"><h2>Needs-Me Questions &amp; Cards{{if gt .Counts.ParkedQuestions 0}} — Active{{end}} ({{.Counts.Questions}})</h2></div>
  <div id="questions-filter" class="sec-filter-host" data-filter-section="questions"></div>
  <div id="questions-list">
  {{if eq (len .Questions) 0}}
    <div class="sec-empty">No active beads waiting on a human decision or command.</div>
  {{end}}
  {{range .Questions}}{{template "questionCard" .}}{{end}}
  </div>
  {{if gt .Counts.ParkedQuestions 0}}
  <details id="parked" class="parked-box">
    <summary>Parked / Dormant ({{.ParkedSummary}})</summary>
    {{range .ParkedQuestions}}{{template "questionCard" .}}{{end}}
  </details>
  {{end}}
</section>
{{end}}{{define "questionCard"}}
  {{$tone := classTone .Class .Critical}}
  <article class="card{{if eq $tone "crit"}} crit{{else if eq $tone "high"}} high{{end}}{{if .Parked}} parked{{end}}" data-question-bead="{{.Bead}}" data-filter-item="1" data-filter-id="{{.Bead}}" data-filter-bead="{{.Bead}}" data-filter-title="{{.Title}}" data-filter-subtitle="{{.Question}}"{{if .Repo}} data-filter-repo="{{.Repo}}"{{end}} data-filter-status="needs_me" data-filter-group="needs you"{{if .Kind}} data-filter-kind="{{.Kind}}"{{end}}{{if .Level}} data-filter-level="{{.Level}}"{{end}}{{if .PRURL}} data-filter-pr-url="{{.PRURL}}"{{end}}{{if gt .PRNumber 0}} data-filter-pr-number="{{.PRNumber}}"{{end}}{{if .Parked}} data-filter-parked="1"{{end}}>
    <div class="card-meta">
      {{template "taskBadgeLink" .Bead}}
      <span class="tag prio-tag">P{{.Priority}}</span>
      {{if .Age}}<span class="tag age-tag"{{if ageTitle .Age .OpenAge}} title="{{ageTitle .Age .OpenAge}}"{{end}}>{{.Age}}</span>{{end}}
      {{template "autonomyBadge" (autonomyBadgeFor "questions" .Bead .Level .Autonomy)}}
      {{if .Parked}}<span class="tag">{{if .ParkedReason}}{{.ParkedReason}}{{else}}parked{{end}}</span>{{end}}
      {{if .Critical}}<span class="tag crit">CRITICAL</span>{{end}}
      {{if .Class}}<span class="tag {{$tone}}">{{classBadge .Class .ClassText}}</span>{{end}}
      {{if eq .Kind "run"}}<span class="tag warn">RUN</span>
      {{else if eq .Kind "structured"}}<span class="tag med">card</span>
      {{else if eq .Kind "options"}}<span class="tag med">options</span>
      {{else if .Tappable}}<span class="tag med">free text</span>
      {{else}}<span class="tag">read-only</span>{{end}}
      <span class="row-head-actions">
        <button type="button" class="btn btn-xs row-ask-btn" data-ask-bead="{{.Bead}}" aria-label="Ask desk about {{.Bead}}">Ask</button>
        {{if canCloseBead .Bead}}<button type="button" class="btn btn-xs row-close-btn" data-close-bead="{{.Bead}}" data-close-section="questions" aria-expanded="false" aria-label="Close {{.Bead}}">Close</button>{{end}}
      </span>
    </div>
    {{if .Title}}<div class="card-title">{{.Title}}</div>{{end}}
    <div class="details">{{.Question}}</div>
    {{if .Details}}<div class="details">{{.Details}}</div>{{end}}

    {{if .RunCommand}}
    <div class="run-box">
      <pre id="run-{{.Bead}}">{{.RunCommand}}</pre>
      <div class="actions">
        <button type="button" class="btn copy-btn" data-copy="{{.RunCommand}}">Copy command</button>
      </div>
    </div>
    {{end}}

    {{if .Recommendation}}
    <div class="rec">
      <strong>Recommendation: Option {{.Recommendation.Option}}</strong>
      {{if .Recommendation.Rationale}}{{.Recommendation.Rationale}}{{end}}
    </div>
    {{end}}

    {{if .Evidence}}
    <div class="ev-card">
      {{if .Evidence.IaC}}
      <div class="ev-title">
        <span>IaC Preview{{if .Evidence.IaC.Tool}} · {{.Evidence.IaC.Tool}}{{end}}{{if .Evidence.IaC.Target}} ({{.Evidence.IaC.Target}}){{end}}</span>
        {{if .Evidence.IaC.Summary}}<span class="tag">{{.Evidence.IaC.Summary}}</span>{{end}}
      </div>
      <div class="iac-counts">
        <span class="iac-pill iac-c">+{{.Evidence.IaC.Create}} create</span>
        <span class="iac-pill iac-u">~{{.Evidence.IaC.Update}} update</span>
        <span class="iac-pill iac-r">↻{{.Evidence.IaC.Replace}} replace</span>
        <span class="iac-pill iac-d">-{{.Evidence.IaC.Delete}} delete</span>
      </div>
      {{if .Evidence.IaC.Excerpt}}<pre>{{.Evidence.IaC.Excerpt}}</pre>{{end}}
      {{end}}

      {{if .Evidence.CostEstimate}}
      <div class="card-sub"><strong>Cost estimate:</strong> {{.Evidence.CostEstimate}}</div>
      {{end}}

      {{if .Evidence.PlanDigest}}
      <div class="card-sub">
        <strong>Plan digest:</strong> <code>{{shortDigest .Evidence.PlanDigest}}</code>
        {{if .Evidence.PlanApprovePath}} · <a href="{{.Evidence.PlanApprovePath}}">Review &amp; approve plan →</a>{{end}}
      </div>
      {{end}}

      {{if or .Evidence.PRURL (gt (len .Evidence.RunURLs) 0) (gt (len .Evidence.Links) 0)}}
      <div class="ev-links" aria-label="External evidence links">
        {{if .Evidence.PRURL}}<a class="ev-link" href="{{.Evidence.PRURL}}" target="_blank" rel="noopener noreferrer">Open PR ↗</a>{{end}}
        {{range runLinks .Evidence.RunURLs}}<a class="ev-link ev-link-run" href="{{.URL}}" target="_blank" rel="noopener noreferrer">{{.Label}} ↗</a>{{end}}
        {{range .Evidence.Links}}<a class="ev-link" href="{{.URL}}" target="_blank" rel="noopener noreferrer">{{.Label}} ↗</a>{{end}}
      </div>
      {{end}}
    </div>
    {{end}}

    {{if gt (len .Options) 0}}
    <div class="opts">
      {{range .Options}}
        {{if .Path}}
        <a class="opt-btn{{if .Recommended}} rec-opt{{end}}" href="{{.Path}}">
          <span class="opt-top">
            <span>{{.Number}}. {{.Label}}</span>
            {{if .Recommended}}<span class="tag med">Recommended</span>{{end}}
            {{if .Class}}<span class="tag {{classTone .Class false}}">{{classNum .Class}}</span>{{end}}
          </span>
          {{if .Description}}<span class="opt-desc">{{.Description}}</span>{{end}}
        </a>
        {{else}}
        <div class="opt-btn readonly{{if .Recommended}} rec-opt{{end}}">
          <span class="opt-top">
            <span>{{.Number}}. {{.Label}}</span>
            {{if .Recommended}}<span class="tag med">Recommended</span>{{end}}
            {{if .Class}}<span class="tag {{classTone .Class false}}">{{classNum .Class}}</span>{{end}}
          </span>
          {{if .Description}}<span class="opt-desc">{{.Description}}</span>{{end}}
        </div>
        {{end}}
      {{end}}
      {{if .FreeText}}
      <a class="opt-btn" href="{{.FreeText.Path}}">
        <span class="opt-top">Answer with free text…</span>
        <span class="opt-desc">Write prose instead of or alongside an option (up to {{.FreeText.MaxChars}} chars)</span>
      </a>
      {{end}}
    </div>
    {{if .Expires}}
    <div class="hint">Tapping opens a live re-read confirm page with an optional free-text field (one-time links expire {{fmtTime .Expires}}).</div>
    {{else}}
    <div class="hint">Read-only card (no live OPTIONS note on bead for one-time tap links).</div>
    {{end}}
    {{else if eq .Kind "free_text"}}
    {{if gt (len .Lines) 1}}<pre>{{joinLines .Lines}}</pre>{{end}}
    {{if .FreeText}}
    <div class="actions">
      <a class="btn btn-primary" href="{{.FreeText.Path}}">Answer with free text →</a>
    </div>
    <div class="hint">Opens a live re-read confirm page with a free-text field (up to {{.FreeText.MaxChars}} chars; one-time link expires {{fmtTime .Expires}}).</div>
    {{else}}
    <div class="hint">Read-only needs_me note — reply via coordinator or worker terminal.</div>
    {{end}}
    {{end}}

    {{if gt (len .Milestones) 0}}
    <div class="milestones">
      <div class="ms-title">Recent Milestones</div>
      <ul class="ms-list">
        {{range .Milestones}}
        <li class="ms-item">
          <span class="ms-dot {{milestoneTone .Status}}"></span>
          {{if .Phase}}<strong>{{.Phase}}</strong>{{end}}
          <span>{{.Summary}}</span>
          {{if .At}}<span class="card-sub ms-at">{{.At}}</span>{{end}}
        </li>
        {{end}}
      </ul>
    </div>
    {{end}}
  </article>
{{end}}{{define "body_mid"}}

<section id="plans">
  <div class="sec-head"><h2>Pending Checked Plans ({{.Counts.Plans}})</h2></div>
  {{if eq (len .Plans) 0}}
    <div class="sec-empty">No checked execution plans awaiting {{.Viewer.As}} approval.</div>
  {{end}}
  {{range .Plans}}
  {{$tone := planClassTone .Class}}
  <article class="card{{if eq $tone "crit"}} crit{{else if eq $tone "high"}} high{{end}}">
    <div class="card-meta">
      {{template "taskBadgeLink" .Bead}}
      {{if .Level}}<span class="tag">{{.Level}}</span>{{end}}
      <span class="tag {{$tone}}">C{{.Class}}</span>
      <span class="tag warn">{{.Status}}</span>
      <span class="tag">{{.ShortDigest}}</span>
    </div>
    {{if .Title}}<div class="card-title">{{.Title}}</div>{{end}}
    {{if .Why}}<div class="card-sub">{{.Why}}</div>{{end}}
    <ul class="steps">
      {{range .Steps}}
      <li class="step">
        <div class="step-head">
          <span>{{.Number}}. {{.Op}}</span>
          {{if .Target}}<span>{{.Target}}</span>{{end}}
          <span class="tag {{planClassTone .Class}}">C{{.Class}}</span>
        </div>
        {{if .Text}}<pre>{{.Text}}</pre>{{end}}
        {{if .Why}}<div class="step-why">{{.Why}}</div>{{end}}
        {{if .IaC}}
        <div class="iac-counts">
          <span class="iac-pill iac-c">+{{.IaC.Create}} create</span>
          <span class="iac-pill iac-u">~{{.IaC.Update}} update</span>
          <span class="iac-pill iac-r">↻{{.IaC.Replace}} replace</span>
          <span class="iac-pill iac-d">-{{.IaC.Delete}} delete</span>
        </div>
        {{if gt (len .IaC.Blocked) 0}}<pre>{{joinLines .IaC.Blocked}}</pre>{{end}}
        {{end}}
      </li>
      {{end}}
    </ul>
    <div class="actions">
      <a class="btn btn-primary" href="{{.ApprovePath}}">Review &amp; Approve Plan →</a>
    </div>
  </article>
  {{end}}
</section>

<section id="proposals">
  <div class="sec-head"><h2>Distill Proposals ({{.Counts.Proposals}})</h2></div>
  {{if eq (len .Proposals) 0}}
    <div class="sec-empty">No pending post-mortem distillation proposals.</div>
  {{end}}
  {{range .Proposals}}
  {{$tone := planClassTone .Class}}
  <article class="card{{if eq $tone "crit"}} crit{{else if eq $tone "high"}} high{{end}}">
    <div class="card-meta">
      <span class="bead">{{.ID}}</span>
      <span class="tag">{{.Kind}}</span>
      <span class="tag {{$tone}}">C{{.Class}}{{if eq .Kind "verifier_allow"}} · operator-only{{end}}</span>
      <span class="tag">{{.Occurrences}}x</span>
      {{if .Signal}}<span class="tag">{{.Signal}}</span>{{end}}
    </div>
    <div class="card-title">{{.Summary}}</div>
    {{if gt (len .SourceBeads) 0}}
    <div class="card-sub">Sources: {{range $i, $b := .SourceBeads}}{{if $i}}, {{end}}{{if taskPath $b}}<a class="task-id-link task-id-code-link" href="{{taskPath $b}}" data-task-link="{{$b}}"><code>{{$b}}</code></a>{{else}}<code>{{$b}}</code>{{end}}{{end}}</div>
    {{end}}
    <pre>{{.ActionPreview}}</pre>
    {{if gt (len .Evidence) 0}}
    <div class="ev-card">
      <div class="ev-title"><span>Evidence</span></div>
      <pre>{{joinLines .Evidence}}</pre>
    </div>
    {{end}}
    <div class="actions">
      <a class="btn btn-primary" href="{{.ApprovePath}}">Review &amp; Approve →</a>
      <a class="btn" href="{{.DismissPath}}">Dismiss</a>
    </div>
  </article>
  {{end}}
</section>

<section id="ready">
  <div class="sec-head"><h2>Ready-to-Merge PRs ({{.Counts.ReadyToMerge}})</h2></div>
  {{if eq (len .ReadyToMerge) 0}}
    <div class="sec-empty">No PRs currently in ready-to-merge state.</div>
  {{end}}
  {{range .ReadyToMerge}}
  <article class="card" data-ready-bead="{{.Bead}}">
    <div class="card-meta">
      {{template "taskBadgeLink" .Bead}}
      {{template "autonomyBadge" (autonomyBadgeFor "ready" .Bead .Level .Autonomy)}}
      <span class="tag med">merge C{{.MergeClass}}</span>
      <span class="tag ok">{{.ReviewState}}</span>
      {{if .AutoMerge}}<span class="tag">auto-merge on</span>{{end}}
      <span class="row-head-actions">
        <button type="button" class="btn btn-xs row-ask-btn" data-ask-bead="{{.Bead}}" aria-label="Ask desk about {{.Bead}}">Ask</button>
      </span>
    </div>
    <div class="card-title">PR #{{.PRNumber}}{{if .PRTitle}}: {{.PRTitle}}{{else if .Title}}: {{.Title}}{{end}}</div>
    <div class="card-sub">
      Head <code>{{.ShortSHA}}</code>{{if .ChecksSummary}} · {{.ChecksSummary}}{{end}}
    </div>
    <div class="actions">
      <button type="button" class="btn btn-primary ready-merge-btn" data-ready-merge-bead="{{.Bead}}" data-ready-merge-pr="{{.PRNumber}}" aria-label="Ask Desk to merge or roll out PR #{{.PRNumber}} for {{.Bead}}">Ask Desk to merge / roll out</button>
      {{if .PRURL}}<a class="btn" href="{{.PRURL}}" target="_blank" rel="noopener noreferrer">Open on GitHub ↗</a>{{end}}
    </div>
  </article>
  {{end}}
</section>
  </div>

  <aside class="pane pane-fleet" aria-label="Delegations and fleet status">
{{end}}{{define "body_delegations"}}    <section id="delegations">
      <div class="sec-head">
        <h2>Delegations (<span id="delegations-head-count">{{totalDelegations .FleetCounts}}</span>)</h2>
      </div>
      <div id="delegations-summary" class="fleet-summary{{if eq (totalDelegations .FleetCounts) 0}} hidden{{end}}" data-active-count="{{.FleetCounts.ActiveDelegations}}">
        {{if gt (totalDelegations .FleetCounts) 0}}
        <span class="tag med">Active {{.FleetCounts.ActiveDelegations}}</span>
        <span class="tag warn">Parked {{.FleetCounts.ParkedDelegations}}</span>
        <span class="tag">Recent {{.FleetCounts.RecentDelegations}}</span>
        {{end}}
      </div>
      <div id="delegations-pending" class="delegations-pending{{if eq (len .HandoffResults) 0}} hidden{{end}}" role="region" aria-label="Pending delegation results">{{if gt (len .HandoffResults) 0}}<div class="delegations-pending-head"><div class="delegations-pending-title"><span>Pending delegation results</span><span id="delegations-pending-count" class="tag warn delegations-pending-badge" data-pending-count="{{len .HandoffResults}}">{{len .HandoffResults}}</span></div><button type="button" class="btn btn-xs delegations-ack-all-btn" data-desk-ack-all="1" aria-label="Acknowledge all {{len .HandoffResults}} pending delegation results"{{if or (not $.Desk) (not $.Desk.Alive)}} disabled{{end}}>Ack all</button></div><div class="handoff-list delegations-pending-list">{{range $i, $r := .HandoffResults}}<div class="handoff-row" data-handoff-id="{{$r.ID}}" data-handoff-kind="{{$r.Kind}}" data-handoff-state="{{$r.State}}"{{if $r.Bead}} data-handoff-bead="{{$r.Bead}}"{{end}}><div class="handoff-body"><div class="handoff-meta"><span class="tag{{if $r.Tone}} {{$r.Tone}}{{end}}">{{$r.State}}</span>{{if $r.Bead}}{{if taskPath $r.Bead}}<a class="tag mono task-id-link" href="{{taskPath $r.Bead}}" data-task-link="{{$r.Bead}}">{{$r.Bead}}</a>{{else}}<span class="tag mono">{{$r.Bead}}</span>{{end}}{{end}}<span class="handoff-id mono">{{$r.ID}}</span></div>{{if $r.Title}}<div class="handoff-title">{{$r.Title}}</div>{{end}}{{if or $r.Summary $r.Error}}<div class="handoff-summary-wrap"><div id="delegations-pending-summary-{{$i}}" class="handoff-summary-body">{{if $r.Summary}}<div class="handoff-summary handoff-summary-clamped">{{$r.Summary}}</div>{{end}}{{if $r.Error}}<div class="handoff-summary handoff-error err handoff-summary-clamped">{{$r.Error}}</div>{{end}}</div><button type="button" class="handoff-expand-btn" data-handoff-expand="{{$r.ID}}" aria-expanded="false" aria-controls="delegations-pending-summary-{{$i}}" aria-label="Expand summary for {{$r.ID}}">Show more</button></div>{{end}}</div><button type="button" class="btn btn-sm handoff-ack-btn" data-desk-ack="{{$r.ID}}" aria-label="Acknowledge {{$r.ID}}"{{if or (not $.Desk) (not $.Desk.Alive)}} disabled{{end}}>Ack</button></div>{{end}}</div>{{end}}</div>
      <div id="delegations-filter" class="sec-filter-host" data-filter-section="delegations"></div>
      <div id="delegations-list" data-total-count="{{len .Delegations}}">
      {{if eq (len .Delegations) 0}}
        <div class="sec-empty">No active, parked, or recent delegations.</div>
      {{end}}
      {{range ssrDelegations .Delegations}}
      {{$askBead := delegationAskBead .}}
      <article class="fleet-row" data-delegation-id="{{.ID}}" data-delegation-state="{{if .Canceled}}canceled{{else}}{{.State}}{{end}}"{{if .Bead}} data-delegation-bead="{{.Bead}}"{{end}}{{if .NeedsAck}} data-delegation-needs-ack="1"{{end}} data-filter-item="1" data-filter-id="{{.ID}}"{{if .Bead}} data-filter-bead="{{.Bead}}"{{end}}{{if gt (len .Beads) 0}} data-filter-beads="{{joinComma .Beads}}"{{end}} data-filter-title="{{.Goal}}"{{if .Summary}} data-filter-subtitle="{{.Summary}}"{{else if .Error}} data-filter-subtitle="{{.Error}}"{{end}}{{if .Repo}} data-filter-repo="{{.Repo}}"{{end}}{{if gt .PRNumber 0}} data-filter-pr-number="{{.PRNumber}}"{{end}}{{if .PRURL}} data-filter-pr-url="{{.PRURL}}"{{end}} data-filter-status="{{if .Canceled}}canceled{{else}}{{.State}}{{end}}"{{if .NeedsAck}} data-filter-needs-ack="1"{{end}}{{if .Canceled}} data-filter-canceled="1"{{end}}>
        <div class="fleet-row-head">
          <span class="bead">{{.ID}}</span>
          <span class="tag {{delegationTone .State .Canceled}}">{{if .Canceled}}canceled{{else}}{{.State}}{{end}}</span>
          {{if .Bead}}{{if taskPath .Bead}}<a class="tag mono task-id-link" href="{{taskPath .Bead}}" data-task-link="{{.Bead}}">{{.Bead}}</a>{{else}}<span class="tag mono">{{.Bead}}</span>{{end}}{{end}}
          {{if .NeedsAck}}<span class="tag warn dlg-unacked-tag">unacked</span>{{end}}
          {{if $askBead}}
          <span class="row-head-actions">
            <button type="button" class="btn btn-xs row-ask-btn" data-ask-bead="{{$askBead}}" aria-label="Ask desk about {{$askBead}}">Ask</button>
          </span>
          {{end}}
        </div>
        <div class="dlg-goal">{{.Goal}}</div>
        {{if .Summary}}<div class="dlg-summary">{{.Summary}}</div>{{end}}
        {{if .Error}}<div class="dlg-summary dlg-error">{{.Error}}</div>{{end}}
        <div class="fleet-row-sub">
          <span>Updated {{fmtTime .UpdatedAt}}</span>
          {{if gt (len .Beads) 0}}<span>Beads: {{range $i, $bid := .Beads}}{{if $i}}, {{end}}{{if taskPath $bid}}<a class="task-id-link mono" href="{{taskPath $bid}}" data-task-link="{{$bid}}">{{$bid}}</a>{{else}}{{$bid}}{{end}}{{end}}</span>{{end}}
        </div>
        {{if .NeedsAck}}
        <div class="actions">
          <button type="button" class="btn btn-sm" data-desk-ack="{{.ID}}">Ack result</button>
        </div>
        {{end}}
      </article>
      {{end}}
      {{$remDlg := ssrRemaining (len .Delegations)}}{{if gt $remDlg 0}}
      <div class="list-window-more" data-window-more="delegations" data-window-shown="{{ssrShown (len .Delegations)}}" data-window-total="{{len .Delegations}}">
        <span class="list-window-status">Showing {{ssrShown (len .Delegations)}} of {{len .Delegations}}</span>
        <button type="button" class="btn btn-sm list-window-btn" data-window-expand="delegations">Show more ({{$remDlg}} remaining)</button>
      </div>
      {{end}}
      </div>
    </section>
{{end}}{{define "body_in_progress"}}
    <section id="in-progress">
      <div class="sec-head">
        <h2>In Progress (<span id="in-progress-head-count">{{.FleetCounts.InProgress}}</span>)</h2>
      </div>
      <div id="in-progress-filter" class="sec-filter-host" data-filter-section="in-progress"></div>
      <div id="in-progress-list" data-total-count="{{len .InProgress}}">
      {{if eq (len .InProgress) 0}}
        <div class="sec-empty">No beads currently in progress.</div>
      {{end}}
      {{range $i, $it := ssrInProgress .InProgress}}
      {{$det := rowDetailsFor "in-progress" $i .}}
      <article class="fleet-row vis-card" data-vis-bead="{{.Bead}}" data-expand-section="in-progress" data-expand-bead="{{.Bead}}" data-filter-item="1" data-filter-id="{{.Bead}}" data-filter-bead="{{.Bead}}" data-filter-title="{{.Title}}"{{if .Repo}} data-filter-repo="{{.Repo}}"{{end}}{{if .Stage}} data-filter-stage="{{.Stage}}"{{end}} data-filter-status="{{.Status}}"{{if .Group}} data-filter-group="{{.Group}}"{{end}}{{if .AgentKind}} data-filter-agent-kind="{{.AgentKind}}"{{end}}{{if .AgentStatus}} data-filter-agent-status="{{.AgentStatus}}"{{end}}{{if gt .PRNumber 0}} data-filter-pr-number="{{.PRNumber}}"{{end}}{{if .PRURL}} data-filter-pr-url="{{.PRURL}}"{{end}}{{if .Checks}} data-filter-checks="{{.Checks}}"{{end}}{{if .ReviewState}} data-filter-review-state="{{.ReviewState}}"{{end}}{{if .Level}} data-filter-level="{{.Level}}"{{end}}>
        <div class="fleet-row-head">
          {{template "taskBadgeLink" .Bead}}
          <span class="tag prio-tag">P{{.Priority}}</span>
          {{if .ChildProgress}}<span class="tag med mono">{{.ChildProgress.Label}}</span>{{else if .Stage}}<span class="tag {{stageTone .Stage}}">{{.Stage}}</span>{{end}}
          {{if .Age}}<span class="tag age-tag"{{if ageTitle .Age .OpenAge}} title="{{ageTitle .Age .OpenAge}}"{{end}}>{{.Age}}</span>{{end}}
          {{if .AgentKind}}<span class="tag">{{.AgentKind}} {{.AgentStatus}}</span>{{end}}
          {{$modelLbl := workerModelLabel .WorkerProvider .WorkerModel}}{{if $modelLbl}}<span class="tag mono worker-model-tag" title="Active worker model">{{$modelLbl}}</span>{{end}}
          {{if .QuotaWait}}<span class="tag {{quotaWaitTone .QuotaWait}} worker-quota-tag"{{if .QuotaWait.Reason}} title="{{.QuotaWait.Reason}}"{{end}}>{{.QuotaWait.Label}}</span>{{end}}
          <span class="row-head-actions">
            <button type="button" class="btn btn-xs row-ask-btn" data-ask-bead="{{.Bead}}" aria-label="Ask desk about {{.Bead}}">Ask</button>
            <button type="button" class="btn btn-xs row-nudge-btn" data-nudge-bead="{{.Bead}}"{{if .QuotaWait}} data-nudge-wait="{{.QuotaWait.Label}}"{{end}} aria-label="Nudge worker for {{.Bead}} via Desk">Nudge</button>
            <button type="button" class="btn btn-xs row-expand-btn" data-expand-section="in-progress" data-expand-bead="{{.Bead}}" aria-expanded="false" aria-controls="{{$det.DomID}}" aria-label="Toggle details for {{.Bead}}">Details ▾</button>
          </span>
        </div>
        {{if .Title}}<div class="fleet-row-title">{{.Title}}</div>{{end}}
        {{if .ChildProgress}}
        <div class="vis-prog">
          <span class="vis-prog-label mono">{{.ChildProgress.Label}} done</span>
          <span class="vis-bar" role="progressbar" aria-valuenow="{{.ChildProgress.Done}}" aria-valuemin="0" aria-valuemax="{{.ChildProgress.Total}}" aria-label="Child task progress {{.ChildProgress.Label}}">
            <span class="vis-bar-fill w-{{.ChildProgress.WidthBucket}}"></span>
          </span>
        </div>
        {{end}}
        <div class="fleet-row-sub">
          {{template "autonomyBadge" (autonomyBadgeFor "in-progress" .Bead .Level .Autonomy)}}
          {{if gt .PRNumber 0}}
            {{if .PRURL}}<a href="{{.PRURL}}" target="_blank" rel="noopener noreferrer">PR #{{.PRNumber}} ↗</a>{{else}}<span>PR #{{.PRNumber}}</span>{{end}}
          {{end}}
          {{if .Checks}}<span>{{.Checks}}</span>{{end}}
          {{if .ReviewState}}<span>{{.ReviewState}}</span>{{end}}
        </div>
        {{template "rowDetails" $det}}
      </article>
      {{end}}
      {{$remIP := ssrRemaining (len .InProgress)}}{{if gt $remIP 0}}
      <div class="list-window-more" data-window-more="in-progress" data-window-shown="{{ssrShown (len .InProgress)}}" data-window-total="{{len .InProgress}}">
        <span class="list-window-status">Showing {{ssrShown (len .InProgress)}} of {{len .InProgress}}</span>
        <button type="button" class="btn btn-sm list-window-btn" data-window-expand="in-progress">Show more ({{$remIP}} remaining)</button>
      </div>
      {{end}}
      </div>
    </section>
{{end}}{{define "body_stale_triage"}}
    <section id="stale-triage">
      <div class="sec-head">
        <h2>Stale / Triage (<span id="stale-triage-head-count">{{.FleetCounts.StaleTriage}}</span>)</h2>
      </div>
      <div id="stale-triage-list" data-total-count="{{len .StaleTriage}}">
      {{if eq (len .StaleTriage) 0}}
        <div class="sec-empty">No items open or waiting longer than 7 days.</div>
      {{end}}
      {{range ssrStaleTriage .StaleTriage}}
      <article class="fleet-row vis-card triage-card" data-triage-bead="{{.Bead}}" data-triage-signal="{{.Signal}}"{{if .Reason}} data-triage-reason="{{.Reason}}"{{end}}>
        <div class="fleet-row-head">
          {{template "taskBadgeLink" .Bead}}
          <span class="tag prio-tag">P{{.Priority}}</span>
          <span class="tag {{triageTone .Signal}}">{{.Signal}}</span>
          {{if .Age}}<span class="tag age-tag"{{if ageTitle .Age .OpenAge}} title="{{ageTitle .Age .OpenAge}}"{{end}}>{{.Age}}</span>{{end}}
          {{if .Group}}<span class="tag">{{.Group}}</span>{{end}}
          {{if canCloseBead .Bead}}
          <span class="row-head-actions">
            <button type="button" class="btn btn-xs row-close-btn" data-close-bead="{{.Bead}}" data-close-section="stale-triage" data-close-signal="{{.Signal}}"{{if .Reason}} data-close-reason="{{.Reason}}"{{end}} aria-expanded="false" aria-label="Close {{.Bead}}">Close</button>
          </span>
          {{end}}
        </div>
        {{if .Title}}<div class="fleet-row-title">{{.Title}}</div>{{end}}
        <div class="fleet-row-sub">
          {{if .Reason}}<span>{{.Reason}}</span>{{end}}
          {{if gt .PRNumber 0}}
            {{if .PRURL}}<a href="{{.PRURL}}" target="_blank" rel="noopener noreferrer">PR #{{.PRNumber}} ↗</a>{{else}}<span>PR #{{.PRNumber}}</span>{{end}}
          {{end}}
        </div>
      </article>
      {{end}}
      {{$remStale := ssrRemaining (len .StaleTriage)}}{{if gt $remStale 0}}
      <div class="list-window-more" data-window-more="stale-triage" data-window-shown="{{ssrShown (len .StaleTriage)}}" data-window-total="{{len .StaleTriage}}">
        <span class="list-window-status">Showing {{ssrShown (len .StaleTriage)}} of {{len .StaleTriage}}</span>
        <button type="button" class="btn btn-sm list-window-btn" data-window-expand="stale-triage">Show more ({{$remStale}} remaining)</button>
      </div>
      {{end}}
      </div>
    </section>
{{end}}{{define "body_fleet"}}
    <section id="fleet">
      <div class="sec-head">
        <h2>Fleet Threads (<span id="fleet-head-count">{{.FleetCounts.TotalThreads}}</span>)</h2>
      </div>
      <div id="fleet-summary" class="fleet-summary{{if eq .FleetCounts.TotalThreads 0}} hidden{{end}}">
        {{if gt .FleetCounts.TotalThreads 0}}
        {{if gt .FleetCounts.Waiting 0}}<span class="tag high">Waiting {{.FleetCounts.Waiting}}</span>{{end}}
        {{if gt .FleetCounts.Working 0}}<span class="tag med">Working {{.FleetCounts.Working}}</span>{{end}}
        {{if gt .FleetCounts.Ready 0}}<span class="tag ok">Ready {{.FleetCounts.Ready}}</span>{{end}}
        {{if gt .FleetCounts.Failing 0}}<span class="tag crit">Failing {{.FleetCounts.Failing}}</span>{{end}}
        {{if gt .FleetCounts.Review 0}}<span class="tag med">Review {{.FleetCounts.Review}}</span>{{end}}
        {{if gt .FleetCounts.Blocked 0}}<span class="tag crit">Blocked {{.FleetCounts.Blocked}}</span>{{end}}
        {{if gt .FleetCounts.Queued 0}}<span class="tag">Queued {{.FleetCounts.Queued}}</span>{{end}}
        {{end}}
      </div>
      <div id="fleet-filter" class="sec-filter-host" data-filter-section="fleet"></div>
      <div id="fleet-list" data-total-count="{{len .Fleet}}">
      {{if eq (len .Fleet) 0}}
        <div class="sec-empty">No active fleet threads.</div>
      {{end}}
      {{range $i, $it := ssrFleet .Fleet}}
      {{$det := rowDetailsFor "fleet" $i .}}
      <article class="fleet-row" data-fleet-bead="{{.Bead}}" data-expand-section="fleet" data-expand-bead="{{.Bead}}" data-filter-item="1" data-filter-id="{{.Bead}}" data-filter-bead="{{.Bead}}" data-filter-title="{{.Title}}"{{if .Repo}} data-filter-repo="{{.Repo}}"{{end}}{{if .Stage}} data-filter-stage="{{.Stage}}"{{end}} data-filter-status="{{.Status}}"{{if .Group}} data-filter-group="{{.Group}}"{{end}}{{if .StateKind}} data-filter-state-kind="{{.StateKind}}"{{end}}{{if .Waiting}} data-filter-waiting="{{.Waiting}}"{{end}}{{if .Gate}} data-filter-gate="{{.Gate}}"{{end}}{{if .AgentKind}} data-filter-agent-kind="{{.AgentKind}}"{{end}}{{if .AgentStatus}} data-filter-agent-status="{{.AgentStatus}}"{{end}}{{if gt .PRNumber 0}} data-filter-pr-number="{{.PRNumber}}"{{end}}{{if .PRURL}} data-filter-pr-url="{{.PRURL}}"{{end}}{{if .Checks}} data-filter-checks="{{.Checks}}"{{end}}{{if .ReviewState}} data-filter-review-state="{{.ReviewState}}"{{end}}{{if .Level}} data-filter-level="{{.Level}}"{{end}}>
        <div class="fleet-row-head">
          {{template "taskBadgeLink" .Bead}}
          <span class="tag {{fleetGroupTone .Group}}">{{.Group}}</span>
          {{if .ChildProgress}}<span class="tag med mono">{{.ChildProgress.Label}}</span>{{else if .Stage}}<span class="tag {{stageTone .Stage}}">{{.Stage}}</span>{{end}}
          {{if .Age}}<span class="tag age-tag">{{.Age}}</span>{{end}}
          {{if .AgentKind}}<span class="tag">{{.AgentKind}} {{.AgentStatus}}</span>{{end}}
          {{$modelLbl := workerModelLabel .WorkerProvider .WorkerModel}}{{if $modelLbl}}<span class="tag mono worker-model-tag" title="Active worker model">{{$modelLbl}}</span>{{end}}
          {{if .QuotaWait}}<span class="tag {{quotaWaitTone .QuotaWait}} worker-quota-tag"{{if .QuotaWait.Reason}} title="{{.QuotaWait.Reason}}"{{end}}>{{.QuotaWait.Label}}</span>{{end}}
          {{if .Stale}}<span class="tag warn">stale</span>{{end}}
          <span class="row-head-actions">
            <button type="button" class="btn btn-xs row-ask-btn" data-ask-bead="{{.Bead}}" aria-label="Ask desk about {{.Bead}}">Ask</button>
            <button type="button" class="btn btn-xs row-nudge-btn" data-nudge-bead="{{.Bead}}"{{if .QuotaWait}} data-nudge-wait="{{.QuotaWait.Label}}"{{end}} aria-label="Nudge worker for {{.Bead}} via Desk">Nudge</button>
            <button type="button" class="btn btn-xs row-expand-btn" data-expand-section="fleet" data-expand-bead="{{.Bead}}" aria-expanded="false" aria-controls="{{$det.DomID}}" aria-label="Toggle details for {{.Bead}}">Details ▾</button>
          </span>
        </div>
        {{if .Title}}<div class="fleet-row-title">{{.Title}}</div>{{end}}
        {{if .ChildProgress}}
        <div class="vis-prog">
          <span class="vis-prog-label mono">{{.ChildProgress.Label}} done</span>
          <span class="vis-bar" role="progressbar" aria-valuenow="{{.ChildProgress.Done}}" aria-valuemin="0" aria-valuemax="{{.ChildProgress.Total}}" aria-label="Child task progress {{.ChildProgress.Label}}">
            <span class="vis-bar-fill w-{{.ChildProgress.WidthBucket}}"></span>
          </span>
        </div>
        {{end}}
        <div class="fleet-row-sub">
          {{template "autonomyBadge" (autonomyBadgeFor "fleet" .Bead .Level .Autonomy)}}
          {{if gt .PRNumber 0}}
            {{if .PRURL}}<a href="{{.PRURL}}" target="_blank" rel="noopener noreferrer">PR #{{.PRNumber}} ↗</a>{{else}}<span>PR #{{.PRNumber}}</span>{{end}}
          {{end}}
          {{if .Checks}}<span>{{.Checks}}</span>{{end}}
          {{if .ReviewState}}<span>{{.ReviewState}}</span>{{end}}
        </div>
        {{template "rowDetails" $det}}
      </article>
      {{end}}
      {{$remFleet := ssrRemaining (len .Fleet)}}{{if gt $remFleet 0}}
      <div class="list-window-more" data-window-more="fleet" data-window-shown="{{ssrShown (len .Fleet)}}" data-window-total="{{len .Fleet}}">
        <span class="list-window-status">Showing {{ssrShown (len .Fleet)}} of {{len .Fleet}}</span>
        <button type="button" class="btn btn-sm list-window-btn" data-window-expand="fleet">Show more ({{$remFleet}} remaining)</button>
      </div>
      {{end}}
      </div>
    </section>
  </aside>
</main>

{{end}}{{define "taskBadgeLink"}}
{{- if taskPath .}}<a class="bead task-id-link" href="{{taskPath .}}" data-task-link="{{.}}" title="Open task {{.}}">{{.}}</a>{{else}}<span class="bead">{{.}}</span>{{end -}}
{{end}}
{{define "autonomyBadge"}}
{{- if .HasBadge}}<button type="button" class="{{.Class}}" data-autonomy-bead="{{.Bead}}" data-autonomy-section="{{.Section}}"{{if .CtxJSON}} data-autonomy-ctx="{{.CtxJSON}}"{{end}} aria-haspopup="dialog" aria-expanded="false" aria-label="Autonomy {{.Label}} for {{.Bead}} — click to adjust"><span class="autonomy-badge-text">{{.Label}}</span><span class="autonomy-caret" aria-hidden="true">▾</span></button>{{end -}}
{{end}}
{{define "rowDetails"}}
    <div id="{{.DomID}}" class="row-details hidden" data-row-details="1">
      {{$detModel := workerModelLabel .WorkerProvider .WorkerModel}}
      {{if or .WorkerSummary $detModel .QuotaWait}}
      <div class="row-detail-block">
        <div class="row-detail-label">Worker</div>
        {{if .WorkerSummary}}<div class="row-detail-text">{{.WorkerSummary}}</div>{{end}}
        {{if or $detModel .QuotaWait}}
        <div class="row-detail-pr">
          {{if $detModel}}<span class="tag mono worker-model-tag">{{$detModel}}</span>{{end}}
          {{if .QuotaWait}}<span class="tag {{quotaWaitTone .QuotaWait}} worker-quota-tag">{{.QuotaWait.Label}}</span>{{if .QuotaWait.Reason}}<span class="row-detail-text">{{.QuotaWait.Reason}}</span>{{end}}{{end}}
        </div>
        {{end}}
      </div>
      {{end}}
      {{if or .PRChecks .Checks (gt .PRNumber 0)}}
      <div class="row-detail-block">
        <div class="row-detail-label">PR &amp; Checks</div>
        <div class="row-detail-pr">
          {{if gt .PRNumber 0}}
            {{if .PRURL}}<a href="{{.PRURL}}" target="_blank" rel="noopener noreferrer">PR #{{.PRNumber}} ↗</a>{{else}}<span>PR #{{.PRNumber}}</span>{{end}}
          {{end}}
          {{if .PRChecks}}
            {{if .PRChecks.State}}<span class="tag">{{.PRChecks.State}}</span>{{end}}
            {{if .PRChecks.Draft}}<span class="tag">draft</span>{{end}}
            {{if .PRChecks.ReviewState}}<span class="tag">{{.PRChecks.ReviewState}}</span>{{end}}
            {{if .PRChecks.AutoMerge}}<span class="tag">auto-merge</span>{{end}}
            {{if .PRChecks.Summary}}<span class="row-detail-text">{{.PRChecks.Summary}}</span>{{end}}
          {{else if .Checks}}
            <span class="row-detail-text">{{.Checks}}</span>
          {{end}}
        </div>
      </div>
      {{end}}
      {{if gt (len .Milestones) 0}}
      <div class="row-detail-block">
        <div class="row-detail-label">Recent Milestones</div>
        <ul class="row-detail-list">
          {{range .Milestones}}
          <li class="ms-item">
            <span class="ms-dot {{milestoneTone .Status}}"></span>
            {{if .Phase}}<strong>{{.Phase}}</strong>{{end}}
            <span>{{.Summary}}</span>
            {{if .At}}<span class="card-sub ms-at">{{.At}}</span>{{end}}
          </li>
          {{end}}
        </ul>
      </div>
      {{end}}
      {{if gt (len .RecentNotes) 0}}
      <div class="row-detail-block">
        <div class="row-detail-label">Recent Notes</div>
        <ul class="row-detail-list row-notes-list">
          {{range .RecentNotes}}
          <li class="row-note-item">{{.}}</li>
          {{end}}
        </ul>
      </div>
      {{end}}
      {{if not .HasDetails}}
      <div class="row-detail-empty">No recent milestones, notes, worker status, or PR checks recorded.</div>
      {{end}}
    </div>
{{end}}`))

var tapPlanConfirmTmpl = template.Must(template.New("plan-confirm").Funcs(tapInboxFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="{{.MetaCSP}}">
<title>Approve plan {{.Plan.ShortDigest}}?</title>
<style nonce="{{.CSPNonce}}">
body{font-family:system-ui,-apple-system,sans-serif;margin:1.2em auto;max-width:46rem;padding:0 12px;line-height:1.45}
.meta{display:flex;gap:8px;flex-wrap:wrap;margin:8px 0 12px;font-size:.86rem}
.tag{padding:2px 8px;border-radius:6px;background:#eef2f6;font-weight:700}
.tag.crit{background:#ffebe9;color:#cf222e}
.tag.high{background:#fff1e5;color:#bc4c00}
pre{white-space:pre-wrap;word-break:break-word;background:#f4f4f4;padding:.8em;border-radius:.5em}
.step{border:1px solid #d0d7de;border-radius:8px;padding:10px;margin:8px 0}
.iac{display:flex;gap:8px;flex-wrap:wrap;margin-top:6px;font-family:ui-monospace,monospace;font-size:.82rem;font-weight:700}
button{font-size:1.1em;font-weight:700;padding:.8em 1.2em;width:100%;border-radius:10px;border:none;background:#0969da;color:#fff;cursor:pointer;margin-top:12px}
.wa-note,.wa-status{font-size:.9em;color:#59636e;margin:.55em 0}
.wa-status.err{color:#cf222e}
@media (prefers-color-scheme:dark){body{background:#0d1117;color:#e6edf3}.tag{background:#21262d;color:#e6edf3}.tag.crit{background:#3d1418;color:#f85149}.tag.high{background:#3b200c;color:#f0883e}pre{background:#161b22;color:#e6edf3}.step{border-color:#30363d}a{color:#58a6ff}.wa-note,.wa-status{color:#8b949e}.wa-status.err{color:#f85149}}
</style>
</head>
<body>
<h1>Approve plan {{.Plan.ShortDigest}}?</h1>
<div class="meta">
  <span class="tag">{{.Plan.Bead}}</span>
  <span class="tag {{planClassTone .Plan.Class}}">C{{.Plan.Class}}</span>
  <span class="tag">{{.Plan.Status}}</span>
</div>
{{if .Plan.Title}}<p><strong>{{.Plan.Title}}</strong></p>{{end}}
{{if .Plan.Why}}<p>{{.Plan.Why}}</p>{{end}}
<p><strong>Full digest:</strong> <code>{{.Plan.Digest}}</code></p>
{{range .Plan.Steps}}
<div class="step">
  <div><strong>{{.Number}}. {{.Op}}</strong> {{.Target}} <span class="tag {{planClassTone .Class}}">C{{.Class}}</span></div>
  {{if .Text}}<pre>{{.Text}}</pre>{{end}}
  {{if .Why}}<div>{{.Why}}</div>{{end}}
  {{if .IaC}}
  <div class="iac">
    <span>+{{.IaC.Create}} create</span>
    <span>~{{.IaC.Update}} update</span>
    <span>↻{{.IaC.Replace}} replace</span>
    <span>-{{.IaC.Delete}} delete</span>
  </div>
  {{if gt (len .IaC.Blocked) 0}}<pre>{{joinLines .IaC.Blocked}}</pre>{{end}}
  {{end}}
</div>
{{end}}
<form method="post" action="/desk/plan/{{.Plan.Digest}}"{{if .SelfHost}} data-webauthn-approval="plan" data-webauthn-digest="{{.Plan.Digest}}"{{end}}>
  <input type="hidden" name="token" value="{{.Token}}">
  {{if .SelfHost}}<input type="hidden" name="webauthn_challenge_id"><input type="hidden" name="webauthn_assertion">{{end}}
  <button type="submit">Approve plan {{.Plan.ShortDigest}} as {{.Operator}} (1h)</button>
</form>
{{if .SelfHost}}<p class="wa-note">Self-host passkey gate: approving requires a fresh passkey verification bound to plan digest {{.Plan.ShortDigest}}.</p><div id="webauthn-status" class="wa-status" role="status" aria-live="polite"></div>{{end}}
<p>You are approving as {{.Operator}} from {{.Device}} (confirmation token expires {{fmtTime .Expires}}). Anything else: close this page.</p>
<p><a href="/desk">Back to Desk</a></p>
{{if .SelfHost}}<script nonce="{{.CSPNonce}}">{{.WebAuthnJS}}</script>{{end}}
</body>
</html>`))

var tapPlanApprovedTmpl = template.Must(template.New("plan-approved").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Plan {{.Short}} approved</title>
<style>
body{font-family:system-ui,-apple-system,sans-serif;margin:1.2em auto;max-width:44rem;padding:0 12px;line-height:1.45}
pre{white-space:pre-wrap;word-break:break-word;background:#f4f4f4;padding:.8em;border-radius:.5em}
@media (prefers-color-scheme:dark){body{background:#0d1117;color:#e6edf3}pre{background:#161b22;color:#e6edf3}a{color:#58a6ff}}
</style>
</head>
<body>
<h1>Plan {{.Short}} approved</h1>
<pre>{{.Message}}</pre>
<p>Approved as {{.Operator}} from {{.Device}}.</p>
<p><a href="/desk">Back to Desk</a></p>
</body>
</html>`))

var tapDistillConfirmTmpl = template.Must(template.New("distill-confirm").Funcs(tapInboxFuncs).Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="{{.MetaCSP}}">
<title>{{if eq .Action "approve"}}Approve{{else}}Dismiss{{end}} proposal {{.Proposal.ID}}?</title>
<style nonce="{{.CSPNonce}}">
body{font-family:system-ui,-apple-system,sans-serif;margin:1.2em auto;max-width:46rem;padding:0 12px;line-height:1.45}
.meta{display:flex;gap:8px;flex-wrap:wrap;margin:8px 0 12px;font-size:.86rem}
.tag{padding:2px 8px;border-radius:6px;background:#eef2f6;font-weight:700}
.tag.crit{background:#ffebe9;color:#cf222e}
.tag.high{background:#fff1e5;color:#bc4c00}
.warn{background:#ffebe9;color:#cf222e;border:1px solid #cf222e;border-radius:8px;padding:10px 12px;margin:10px 0;font-size:.9rem}
.note{background:#fff8c5;color:#9a6700;border:1px solid #d4a72c;border-radius:8px;padding:10px 12px;margin:10px 0;font-size:.9rem}
pre{white-space:pre-wrap;word-break:break-word;background:#f4f4f4;padding:.8em;border-radius:.5em}
input[type="text"]{width:100%;font-size:1rem;padding:.6em;border:1px solid #c9d1d9;border-radius:.5em;box-sizing:border-box}
button{font-size:1.1em;font-weight:700;padding:.8em 1.2em;width:100%;border-radius:10px;border:none;background:#0969da;color:#fff;cursor:pointer;margin-top:12px}
button.danger{background:#cf222e}
button.secondary{background:#59636e}
.wa-note,.wa-status{font-size:.9em;color:#59636e;margin:.55em 0}
.wa-status.err{color:#cf222e}
@media (prefers-color-scheme:dark){body{background:#0d1117;color:#e6edf3}.tag{background:#21262d;color:#e6edf3}.tag.crit{background:#3d1418;color:#f85149}.tag.high{background:#3b200c;color:#f0883e}.warn{background:#3d1418;color:#f85149;border-color:#f85149}.note{background:#33260b;color:#d29922;border-color:#d29922}pre{background:#161b22;color:#e6edf3}input[type="text"]{background:#0d1117;color:#e6edf3;border-color:#30363d}a{color:#58a6ff}.wa-note,.wa-status{color:#8b949e}.wa-status.err{color:#f85149}}
</style>
</head>
<body>
<h1>{{if eq .Action "approve"}}Approve{{else}}Dismiss{{end}} proposal {{.Proposal.ID}}?</h1>
<div class="meta">
  <span class="tag">{{.Proposal.Kind}}</span>
  <span class="tag {{planClassTone .Proposal.Class}}">C{{.Proposal.Class}}</span>
  <span class="tag">{{.Proposal.Occurrences}}x</span>
  {{if .Proposal.Signal}}<span class="tag">{{.Proposal.Signal}}</span>{{end}}
</div>
<p><strong>{{.Proposal.Summary}}</strong></p>
{{if gt (len .Proposal.SourceBeads) 0}}
<p><strong>Source beads:</strong> {{range $i, $b := .Proposal.SourceBeads}}{{if $i}}, {{end}}<code>{{$b}}</code>{{end}}</p>
{{end}}
{{if and (eq .Action "approve") .VerifierAllow}}
<div class="warn"><strong>Class 9 — Operator-only policy change:</strong> Approving adds <code>{{.Proposal.AllowCommand}}</code> to <code>[verifier] allow_commands</code>.</div>
{{if not .CanApplyCfg}}
<div class="note"><strong>Snippet-only approval:</strong> {{.ApplyNote}}. Confirming will record approval and show the TOML snippet without modifying <code>config.toml</code>.</div>
{{end}}
{{end}}
<p><strong>Action:</strong></p>
<pre>{{.Proposal.ActionPreview}}</pre>
{{if gt (len .Proposal.Evidence) 0}}
<p><strong>Evidence:</strong></p>
<pre>{{joinLines .Proposal.Evidence}}</pre>
{{end}}
<form method="post" action="/desk/distill/{{.Proposal.ID}}/{{.Action}}"{{if .SelfHost}} data-webauthn-approval="distill" data-webauthn-proposal-id="{{.Proposal.ID}}" data-webauthn-action="{{.Action}}"{{end}}>
  <input type="hidden" name="token" value="{{.Token}}">
  {{if .SelfHost}}<input type="hidden" name="webauthn_challenge_id"><input type="hidden" name="webauthn_assertion">{{end}}
  {{if eq .Action "dismiss"}}
  <p><label for="dismiss-reason"><strong>Optional reason</strong> (max {{.MaxReason}} chars):</label><br>
  <input id="dismiss-reason" type="text" name="reason" maxlength="{{.MaxReason}}" placeholder="Why dismiss this proposal?"></p>
  <button type="submit" class="secondary">Dismiss {{.Proposal.ID}} permanently as {{.Operator}}</button>
  {{else if .VerifierAllow}}
  <button type="submit" class="danger">{{if .CanApplyCfg}}Add {{.Proposal.AllowCommand}} to config.toml as {{.Operator}} (C9){{else}}Approve snippet for {{.Proposal.AllowCommand}} as {{.Operator}} (C9){{end}}</button>
  {{else}}
  <button type="submit">Approve &amp; apply {{.Proposal.ID}} as {{.Operator}}</button>
  {{end}}
</form>
{{if .SelfHost}}<p class="wa-note">Self-host passkey gate: submitting requires a fresh passkey verification bound to proposal {{.Proposal.ID}} ({{.Action}}).</p><div id="webauthn-status" class="wa-status" role="status" aria-live="polite"></div>{{end}}
<p>You are acting as {{.Operator}} from {{.Device}} (one-time confirmation token expires {{fmtTime .Expires}}). Anything else: close this page.</p>
<p><a href="/desk">Back to Desk</a></p>
{{if .SelfHost}}<script nonce="{{.CSPNonce}}">{{.WebAuthnJS}}</script>{{end}}
</body>
</html>`))

var tapDistillResultTmpl = template.Must(template.New("distill-result").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
body{font-family:system-ui,-apple-system,sans-serif;margin:1.2em auto;max-width:44rem;padding:0 12px;line-height:1.45}
pre{white-space:pre-wrap;word-break:break-word;background:#f4f4f4;padding:.8em;border-radius:.5em}
@media (prefers-color-scheme:dark){body{background:#0d1117;color:#e6edf3}pre{background:#161b22;color:#e6edf3}a{color:#58a6ff}}
</style>
</head>
<body>
<h1>{{.Title}}</h1>
<pre>{{.Message}}</pre>
<p>Recorded as {{.Operator}} from {{.Device}}.</p>
<p><a href="/desk">Back to Desk</a></p>
</body>
</html>`))
