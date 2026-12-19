package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"io"
	"maps"
	"mime"
	"net/http"
	"strings"
	"time"
)

// Human-gated task-scoped autonomy mutation endpoints for /desk:
//   - POST /desk/autonomy
//   - POST /desk/autonomy/assertion/options (self-host WebAuthn challenge mint)
//
// Security invariants:
//   - Tailnet peer auth + live policy/secret revocation + worker-host refusal
//     (requireDeskAuth + recheckLiveTapIdentity).
//   - Strict same-origin POST guard (requireSameOriginPost) AND custom CSRF
//     header (X-Quartermaster-Desk: 1) + application/json Content-Type checked
//     before reading any request body or mutating state.
//   - Hard wall on self-host WebAuthn: bare session cookie is always refused
//     with 403; every self-host autonomy change requires a fresh, single-use,
//     session-bound WebAuthn assertion cryptographically bound to the exact
//     (task, action, level, lease_duration, resume_coordinator) tuple.
//   - Task-scoped only: strictly validates task ID, refuses empty/wildcard/
//     Layer 2 targets, and never modifies global autonomy level or global max.
//   - Safe coordinator resume: resume_coordinator=true is verified server-side
//     against the live task wait and only fires when the wait is strictly an
//     above_level structured non-critical wait whose required class is covered
//     by the new effective level (never bypassing RUN:, CRITICAL, layer2_dialog,
//     or unstructured cards).

const (
	tapDeskCSRFHeader    = "X-Quartermaster-Desk"
	tapDeskCSRFValue     = "1"
	tapKindAutonomy      = "autonomy"
	autonomyPostMaxBytes = 32 * 1024
	autonomyMaxTaskRunes = 128
)

// tapAutonomyEnv supplies the task mutation and coordinator wake hooks used by
// POST /desk/autonomy. Production falls back to liveAutonomyEnv and durable
// inbox+Layer 2 notification; tests inject deterministic fakes.
type tapAutonomyEnv struct {
	env               autonomyEnv
	notifyCoordinator func(cfg Config, b Task, oldLevel, newLevel, reqClass int, via string, now time.Time) (bool, string, error)
}

// inboxAutonomyCatalog carries the single authoritative Levels 0–9 ladder plus
// global dial state for /desk.json and initial SSR rendering.
type inboxAutonomyCatalog struct {
	GlobalLevel    int                 `json:"global_level"`
	GlobalRawLevel int                 `json:"global_raw_level"`
	GlobalCappedBy string              `json:"global_capped_by,omitempty"`
	MaxStanding    int                 `json:"max_standing"`
	ConfigMax      int                 `json:"config_max"`
	Stopped        bool                `json:"stopped,omitempty"`
	SelfHost       bool                `json:"self_host,omitempty"`
	LeaseOptions   []string            `json:"lease_options"`
	DefaultLeases  map[string]string   `json:"default_leases"`
	Levels         []AutonomyLevelSpec `json:"levels"`
}

// inboxTaskAutonomy carries per-task autonomy state and task-aware context for
// every card (#questions, #in-progress, #ready, #fleet).
type inboxTaskAutonomy struct {
	EffectiveLevel int        `json:"effective_level"`
	OwnLevel       *int       `json:"own_level,omitempty"`
	HasOverride    bool       `json:"has_override,omitempty"`
	GlobalLevel    int        `json:"global_level"`
	CappedBy       string     `json:"capped_by,omitempty"`
	Mark           string     `json:"mark"`
	LeaseActive    bool       `json:"lease_active,omitempty"`
	LeaseLevel     int        `json:"lease_level,omitempty"`
	LeaseUntil     *time.Time `json:"lease_until,omitempty"`
	LeaseRemaining string     `json:"lease_remaining,omitempty"`
	LeaseScope     string     `json:"lease_scope,omitempty"`
	Stopped        bool       `json:"stopped,omitempty"`
	BreakerReason  string     `json:"breaker_reason,omitempty"`
	BlockedClass   *int       `json:"blocked_class,omitempty"`
	BlockedReason  string     `json:"blocked_reason,omitempty"`
	BlockedSummary string     `json:"blocked_summary,omitempty"`
	MergeClass     int        `json:"merge_class,omitempty"`
	UnblockLevel   *int       `json:"unblock_level,omitempty"`
	CanResumeWait  bool       `json:"can_resume_wait,omitempty"`
	ResumeClass    *int       `json:"resume_class,omitempty"`
	Repo           string     `json:"repo,omitempty"`
	Status         string     `json:"status,omitempty"`
	Stage          string     `json:"stage,omitempty"`
	PRNumber       int        `json:"pr_number,omitempty"`
	HasPR          bool       `json:"has_pr,omitempty"`
	ReadyToMerge   bool       `json:"ready_to_merge,omitempty"`
	RolloutTarget  string     `json:"rollout_target,omitempty"`
	RolloutClass   int        `json:"rollout_class,omitempty"`
}

type deskAutonomyAssertionOptionsRequest struct {
	Task              string `json:"bead"` // compat: phase B (#434)
	Action            string `json:"action,omitempty"`
	Level             *int   `json:"level,omitempty"`
	LeaseDuration     string `json:"lease_duration,omitempty"`
	ResumeCoordinator bool   `json:"resume_coordinator,omitempty"`
}

type deskAutonomyRequest struct {
	Task                string                    `json:"bead"` // compat: phase B (#434)
	Action              string                    `json:"action,omitempty"`
	Level               *int                      `json:"level,omitempty"`
	LeaseDuration       string                    `json:"lease_duration,omitempty"`
	ResumeCoordinator   bool                      `json:"resume_coordinator,omitempty"`
	WebAuthnChallengeID string                    `json:"webauthn_challenge_id,omitempty"`
	WebAuthnAssertion   *webAuthnAssertionPayload `json:"webauthn_assertion,omitempty"`
}

type deskAutonomyResponse struct {
	OK                  bool               `json:"ok"`
	Task                string             `json:"bead"` // compat: phase B (#434)
	Action              string             `json:"action"`
	Level               string             `json:"level"`
	EffectiveLevel      int                `json:"effective_level"`
	Autonomy            *inboxTaskAutonomy `json:"autonomy"`
	Message             string             `json:"message"`
	CoordinatorNotified bool               `json:"coordinator_notified,omitempty"`
	CoordinatorNote     string             `json:"coordinator_note,omitempty"`
	Warning             string             `json:"warning,omitempty"`
}

type validatedDeskAutonomy struct {
	Task              string
	Action            string // "set" | "reset"
	TargetLevel       int    // 0..9 for set, -1 for reset
	LeaseLabel        string
	LeaseDur          time.Duration
	ResumeCoordinator bool
	Target            webAuthnApprovalTarget
}

type taskAutonomyWait struct {
	Reason      string
	Class       int // -1 when none
	Summary     string
	CanResume   bool
	ResumeClass int // -1 when none
}

func buildInboxAutonomyCatalog(cfg Config, auto autonomySnapshot, selfHost bool) *inboxAutonomyCatalog {
	rawGlobal := cfg.Autonomy.global(auto.state)
	effGlobal, cappedBy := cfg.Autonomy.capped(auto.state, "", rawGlobal, auto.stopped, auto.now)
	if auto.err != nil {
		effGlobal = 0
		cappedBy = "autonomy state unavailable"
	}
	return &inboxAutonomyCatalog{
		GlobalLevel:    effGlobal,
		GlobalRawLevel: rawGlobal,
		GlobalCappedBy: sanitizeDeskSnippet(cappedBy, 120),
		MaxStanding:    maxStanding,
		ConfigMax:      cfg.Autonomy.Max,
		Stopped:        auto.stopped,
		SelfHost:       selfHost,
		LeaseOptions:   autonomyWebLeaseLabels(),
		DefaultLeases: map[string]string{
			"8": autonomyDefaultLeaseLabel(8),
			"9": autonomyDefaultLeaseLabel(9),
		},
		Levels: autonomyLadder(),
	}
}

func formatAutonomyBadgeMark(effectiveLevel int, leaseActive bool, leaseRemaining string) string {
	mark := fmt.Sprintf("L%d", effectiveLevel)
	if leaseActive && strings.TrimSpace(leaseRemaining) != "" {
		return mark + " · " + strings.TrimSpace(leaseRemaining)
	}
	return mark
}

// evaluateNeedsMeGateWithSnap evaluates the canonical needs_me gate rule using
// a pre-loaded autonomySnapshot so batch projections do not re-read disk.
func evaluateNeedsMeGateWithSnap(cfg Config, b Task, maxClass int, auto autonomySnapshot) (*needsMeGate, string, int) {
	if hasPendingRun(b.Notes) || pendingCommand(b.Notes) != "" {
		_, cn := extractNoteClass(b.Notes)
		return nil, needsMeGateRunCommand, cn
	}
	q, ok := parseNeedsMeQuestion(b.Notes)
	if !ok {
		_, cn := extractNoteClass(b.Notes)
		return nil, needsMeGateNotStructured, cn
	}
	if q.requiresPasskey() {
		return nil, needsMeGatePasskey, q.ClassN
	}
	if q.isCritical() || extractNoteCritical(b.Notes) {
		return nil, needsMeGateCritical, q.ClassN
	}
	rec := q.recommendation()
	if rec == nil {
		return nil, needsMeGateNoRecommendation, q.ClassN
	}
	if q.ClassN < 0 {
		return nil, needsMeGateNoClass, -1
	}
	if q.ClassN > maxClass {
		return nil, needsMeGateAboveMaxClass, q.ClassN
	}
	lvl, _ := auto.taskLevel(cfg, b)
	if q.ClassN > lvl {
		return nil, needsMeGateAboveLevel, q.ClassN
	}
	return &needsMeGate{Question: q, Rec: *rec, Level: lvl, MaxClass: maxClass}, "", q.ClassN
}

// matchingQuestionCardForTask loads the task's structured question.json card
// only when it matches the live needs_me wait: a hashed card that has already
// been answered in notes, or whose hash does not match the live OPTIONS: block,
// is treated as stale and ignored (mirroring tapinbox.go and snooze.go).
func matchingQuestionCardForTask(b Task, q NeedsMeQuestion, hasLiveOpts bool) (*tapQuestionCard, bool) {
	return matchingQuestionCardForTaskWithCards(b, q, hasLiveOpts, nil)
}

func matchingQuestionCardForTaskWithCards(b Task, q NeedsMeQuestion, hasLiveOpts bool, cards *inboxCardReader) (*tapQuestionCard, bool) {
	card, ok := cards.loadQuestionCard(b.ID)
	if !ok {
		return nil, false
	}
	if card.Hash != "" {
		if questionCardAnswered(b.Notes, card.Hash) {
			return nil, false
		}
		if hasLiveOpts && card.Hash != q.Hash {
			return nil, false
		}
	}
	return card, true
}

func evaluateTaskAutonomyWait(cfg Config, b Task, auto autonomySnapshot, layer2Blocked bool) taskAutonomyWait {
	return evaluateTaskAutonomyWaitWithCards(cfg, b, auto, layer2Blocked, nil)
}

func evaluateTaskAutonomyWaitWithCards(cfg Config, b Task, auto autonomySnapshot, layer2Blocked bool, cards *inboxCardReader) taskAutonomyWait {
	out := taskAutonomyWait{Class: -1, ResumeClass: -1}
	if b.ID == layer2Target || layer2Blocked {
		out.Reason = deskReasonLayer2Dialog
		return out
	}
	if b.Status != StatusNeedsMe {
		return out
	}
	if hasPendingRun(b.Notes) || pendingCommand(b.Notes) != "" {
		out.Reason = needsMeGateRunCommand
		if _, cn := extractNoteClass(b.Notes); cn >= 0 {
			out.Class = cn
		}
		return out
	}
	q, hasLiveOpts := parseNeedsMeQuestion(b.Notes)
	card, hasCard := matchingQuestionCardForTaskWithCards(b, q, hasLiveOpts, cards)
	if (hasCard && card.Critical) || extractNoteCritical(b.Notes) {
		out.Reason = needsMeGateCritical
		if hasCard && card.Class != nil {
			out.Class = *card.Class
		} else if _, cn := extractNoteClass(b.Notes); cn >= 0 {
			out.Class = cn
		}
		return out
	}
	g, reason, cn := evaluateNeedsMeGateWithSnap(cfg, b, maxStanding, auto)
	if g != nil {
		return out
	}
	out.Reason = reason
	out.Class = cn
	if out.Class < 0 && hasCard && card.Class != nil {
		out.Class = *card.Class
	}
	if hasLiveOpts {
		out.Summary = sanitizeDeskSnippet(q.Summary(), 120)
	} else if hasCard {
		out.Summary = sanitizeDeskSnippet(card.Question, 120)
	}
	if reason == needsMeGateAboveLevel && cn >= 0 {
		effectiveClass := cn
		if hasCard && card.Class != nil && *card.Class > effectiveClass {
			effectiveClass = *card.Class
		}
		if effectiveClass > maxStanding {
			out.Reason = needsMeGateAboveMaxClass
			out.Class = effectiveClass
			return out
		}
		out.Class = effectiveClass
		out.CanResume = true
		out.ResumeClass = effectiveClass
	}
	return out
}

// minUnblockLevel returns the lowest selectable task level (0–9) whose
// resulting effective level reaches >= targetClass under cfg.Autonomy.Max and
// global stop state, or nil if no task-level change can unblock targetClass.
func minUnblockLevel(cfg Config, auto autonomySnapshot, targetClass int) *int {
	if targetClass < 0 || targetClass > 9 {
		return nil
	}
	if auto.stopped && targetClass > stopCap {
		return nil
	}
	if targetClass <= cfg.Autonomy.Max {
		return inboxIntPtr(targetClass)
	}
	// Standing levels <= 7 are capped by cfg.Autonomy.Max; only a leased L8/L9
	// lifts the effective level above cfg.Autonomy.Max.
	if targetClass <= 8 {
		return inboxIntPtr(8)
	}
	return inboxIntPtr(9)
}

func resolvedMergeClassForThread(cfg Config, th Thread) int {
	if th.PR == nil {
		return 0
	}
	cls, _ := cfg.actionClass(th.Task, "merge", "", "")
	if m := prURL.FindStringSubmatch(th.PR.URL); m != nil {
		_, name, _ := strings.Cut(m[1], "/")
		cls = max(cls, cfg.Autonomy.MergeClass[name])
	}
	return cls
}

func populateTaskLeaseInfo(info *inboxTaskAutonomy, cfg Config, auto autonomySnapshot, b Task, hasOwn bool, now time.Time) {
	if auto.err != nil {
		return
	}
	tl, hasTaskLease := auto.state.Leases[b.ID]
	taskLeaseActive := hasTaskLease && now.Before(tl.Until)
	info.HasOverride = hasOwn || taskLeaseActive

	key := ""
	scope := "global"
	if hasOwn {
		key = b.ID
		scope = "task"
	}
	if l, ok := auto.state.Leases[key]; ok && now.Before(l.Until) && info.EffectiveLevel > cfg.Autonomy.Max {
		until := l.Until.UTC()
		info.LeaseActive = true
		info.LeaseLevel = l.Level
		info.LeaseUntil = &until
		info.LeaseRemaining = age(now, l.Until) + " left"
		info.LeaseScope = scope
	}
}

func populateTaskBlockAndUnblock(info *inboxTaskAutonomy, cfg Config, th Thread, auto autonomySnapshot, pendingPlan *inboxPlan, layer2Blocked, deskEventsErr bool, cards *inboxCardReader) {
	if th.Task.Status == StatusNeedsMe && !answered(th) {
		wait := evaluateTaskAutonomyWaitWithCards(cfg, th.Task, auto, layer2Blocked, cards)
		info.BlockedReason = wait.Reason
		info.BlockedSummary = wait.Summary
		if wait.Class >= 0 {
			info.BlockedClass = inboxIntPtr(wait.Class)
		}
		livePromptBlocked := th.Agent != nil && th.Agent.Status == "blocked"
		if wait.CanResume && wait.ResumeClass >= 0 {
			info.UnblockLevel = minUnblockLevel(cfg, auto, wait.ResumeClass)
			if !deskEventsErr && !livePromptBlocked && !(auto.stopped && wait.ResumeClass > stopCap) {
				info.CanResumeWait = true
				info.ResumeClass = inboxIntPtr(wait.ResumeClass)
			}
		} else if wait.Reason == needsMeGateAboveMaxClass && wait.Class >= 0 && wait.Class > info.EffectiveLevel {
			info.UnblockLevel = minUnblockLevel(cfg, auto, wait.Class)
		}
		return
	}
	if layer2Blocked || th.Task.ID == layer2Target {
		info.BlockedReason = deskReasonLayer2Dialog
		return
	}
	if pendingPlan != nil && pendingPlan.Class > info.EffectiveLevel {
		info.BlockedClass = inboxIntPtr(pendingPlan.Class)
		info.BlockedReason = "plan_above_level"
		info.BlockedSummary = sanitizeDeskSnippet("Pending plan "+pendingPlan.ShortDigest, 120)
		info.UnblockLevel = minUnblockLevel(cfg, auto, pendingPlan.Class)
		return
	}
	if info.RolloutClass > 0 && info.RolloutClass > info.EffectiveLevel {
		info.UnblockLevel = minUnblockLevel(cfg, auto, info.RolloutClass)
		return
	}
	if info.MergeClass > 0 && info.MergeClass > info.EffectiveLevel {
		info.UnblockLevel = minUnblockLevel(cfg, auto, info.MergeClass)
	}
}

func buildInboxTaskAutonomy(cfg Config, th Thread, auto autonomySnapshot, pendingPlan *inboxPlan, layer2Blocked, deskEventsErr bool, now time.Time) *inboxTaskAutonomy {
	return buildInboxTaskAutonomyWithCards(cfg, th, auto, pendingPlan, layer2Blocked, deskEventsErr, now, nil)
}

func buildInboxTaskAutonomyWithCards(cfg Config, th Thread, auto autonomySnapshot, pendingPlan *inboxPlan, layer2Blocked, deskEventsErr bool, now time.Time, cards *inboxCardReader) *inboxTaskAutonomy {
	effLvl, cappedBy := auto.taskLevel(cfg, th.Task)
	globalEff, _ := cfg.Autonomy.capped(auto.state, "", cfg.Autonomy.global(auto.state), auto.stopped, now)
	if auto.err != nil {
		globalEff = 0
	}
	info := &inboxTaskAutonomy{
		EffectiveLevel: effLvl,
		GlobalLevel:    globalEff,
		CappedBy:       sanitizeDeskSnippet(cappedBy, 120),
		Stopped:        auto.stopped,
		Repo:           sanitizeDeskSnippet(threadRepoName(th), 80),
		Status:         th.Task.Status,
	}
	if th.Task.Status == StatusInProgress {
		info.Stage = lifecycleStage(th)
	}
	ownLvl, hasOwn := ownLevel(th.Task)
	if hasOwn {
		info.OwnLevel = inboxIntPtr(ownLvl)
	}
	populateTaskLeaseInfo(info, cfg, auto, th.Task, hasOwn, now)
	info.Mark = formatAutonomyBadgeMark(info.EffectiveLevel, info.LeaseActive, info.LeaseRemaining)
	if br, ok := auto.state.Breakers[th.Task.ID]; ok {
		info.BreakerReason = sanitizeDeskSnippet(br.Reason, 120)
	}
	if th.PR != nil {
		info.HasPR = true
		info.PRNumber = th.PR.Number
		info.MergeClass = resolvedMergeClassForThread(cfg, th)
		info.ReadyToMerge = classify(th) == GroupReady
	}
	if target, ok, err := isChainedRolloutTask(cfg, th.Task); err == nil && ok {
		info.RolloutTarget = sanitizeDeskSnippet(target, 80)
		info.RolloutClass = max(dispatchClass(th.Task), cfg.Autonomy.targetClass(target))
	}
	populateTaskBlockAndUnblock(info, cfg, th, auto, pendingPlan, layer2Blocked, deskEventsErr, cards)
	return info
}

func simulateEffectiveLevelAfterSet(cfg Config, s autonomyState, b Task, stopped bool, targetLevel int, leaseDur time.Duration, by string, now time.Time) (int, string) {
	sim := autonomyState{
		Level:    s.Level,
		Leases:   maps.Clone(s.Leases),
		Breakers: maps.Clone(s.Breakers),
	}
	var prev *int
	if p, ok := ownLevel(b); ok {
		prev = &p
	}
	sim.lease(b.ID, targetLevel, leaseDur, prev, now)
	if cfg.isOperator(by) {
		delete(sim.Breakers, b.ID)
	}
	bCopy := b
	bCopy.Labels = withLevel(b.Labels, targetLevel)
	return cfg.effectiveLevel(sim, bCopy, stopped, now)
}

func collectLayer2BlockedTasks(deskEvs []DeskEventItem) map[string]bool {
	out := map[string]bool{}
	for _, e := range deskEvs {
		if e.Reason != deskReasonLayer2Dialog && e.Reason != deskReasonLayer2GuardAsk && e.Target != layer2Target {
			continue
		}
		if e.Task != "" {
			out[e.Task] = true
		}
		if e.Target != "" {
			out[e.Target] = true
		}
	}
	return out
}

func hasPendingLayer2DialogForTask(task string) (bool, error) {
	if task == layer2Target {
		return true, nil
	}
	evs, err := readDeskEvents()
	if err != nil {
		return false, err
	}
	return collectLayer2BlockedTasks(evs)[task], nil
}

func isValidDeskAutonomyTaskID(raw string) bool {
	if raw == "" || raw != strings.TrimSpace(raw) || len(raw) > autonomyMaxTaskRunes {
		return false
	}
	if strings.Contains(raw, "..") || !taskName.MatchString(raw) {
		return false
	}
	switch strings.ToLower(raw) {
	case "global", "-", "*":
		return false
	}
	return true
}

func validateDeskAutonomyParams(rawTask, rawAction string, level *int, rawLease string, resume bool) (validatedDeskAutonomy, int, string) {
	if rawTask == layer2Target {
		return validatedDeskAutonomy{}, http.StatusForbidden, "Layer 2 coordinator dialogs cannot be modified via task autonomy"
	}
	if !isValidDeskAutonomyTaskID(rawTask) {
		return validatedDeskAutonomy{}, http.StatusBadRequest, "invalid task ID"
	}
	action := strings.TrimSpace(rawAction)
	if action == "" {
		action = "set"
	}
	leaseLabel := strings.TrimSpace(rawLease)
	switch action {
	case "reset":
		if level != nil {
			return validatedDeskAutonomy{}, http.StatusBadRequest, "level must be omitted when action is reset"
		}
		if leaseLabel != "" {
			return validatedDeskAutonomy{}, http.StatusBadRequest, "lease_duration must be omitted when action is reset"
		}
		if resume {
			return validatedDeskAutonomy{}, http.StatusConflict, "resume_coordinator is not allowed when resetting autonomy"
		}
		return validatedDeskAutonomy{
			Task:        rawTask,
			Action:      "reset",
			TargetLevel: -1,
			Target: webAuthnApprovalTarget{
				Kind:   tapKindAutonomy,
				Task:   rawTask,
				Action: "reset",
				Ref:    "reset|resume=false",
			},
		}, 0, ""

	case "set":
		if level == nil || *level < 0 || *level > 9 {
			return validatedDeskAutonomy{}, http.StatusBadRequest, "level must be an integer between 0 and 9"
		}
		lvl := *level
		var dur time.Duration
		if lvl >= 8 {
			if leaseLabel == "" {
				return validatedDeskAutonomy{}, http.StatusBadRequest, "lease_duration is required for levels 8 and 9 (allowed: 1h, 4h, 8h)"
			}
			var ok bool
			dur, ok = parseAutonomyWebLeaseDuration(leaseLabel)
			if !ok {
				return validatedDeskAutonomy{}, http.StatusBadRequest, "invalid lease_duration; allowed values are 1h, 4h, 8h"
			}
		} else if leaseLabel != "" {
			return validatedDeskAutonomy{}, http.StatusBadRequest, "lease_duration is only allowed for levels 8 and 9"
		}
		return validatedDeskAutonomy{
			Task:              rawTask,
			Action:            "set",
			TargetLevel:       lvl,
			LeaseLabel:        leaseLabel,
			LeaseDur:          dur,
			ResumeCoordinator: resume,
			Target: webAuthnApprovalTarget{
				Kind:   tapKindAutonomy,
				Task:   rawTask,
				Action: "set",
				Ref:    fmt.Sprintf("level=%d|lease=%s|resume=%t", lvl, leaseLabel, resume),
			},
		}, 0, ""

	default:
		return validatedDeskAutonomy{}, http.StatusBadRequest, "action must be \"set\" or \"reset\""
	}
}

// requireDeskMutationHeaders enforces the custom CSRF header and JSON
// Content-Type before reading request bodies or mutating state.
func (s *tapServer) requireDeskMutationHeaders(w http.ResponseWriter, r *http.Request, task string) bool {
	csrfVals := r.Header.Values(tapDeskCSRFHeader)
	if len(csrfVals) != 1 || strings.TrimSpace(csrfVals[0]) != tapDeskCSRFValue {
		s.refuseJSON(w, http.StatusForbidden, task, "missing or invalid CSRF header ("+tapDeskCSRFHeader+": "+tapDeskCSRFValue+" required)")
		return false
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		s.refuseJSON(w, http.StatusUnsupportedMediaType, task, "Content-Type must be application/json")
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		s.refuseJSON(w, http.StatusUnsupportedMediaType, task, "Content-Type must be application/json")
		return false
	}
	return true
}

func decodeStrictJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return errors.New("request body is empty")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	raw, _ = compatjson.Normalize(raw, dst) // a task under its new name reads as the old key (issue 434, B1)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra struct{}
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func (s *tapServer) verifySelfHostAutonomyAssertion(
	w http.ResponseWriter,
	r *http.Request,
	ident tapIdentity,
	task string,
	target webAuthnApprovalTarget,
	challengeID string,
	assertion *webAuthnAssertionPayload,
) (tapPasskey, bool) {
	if !ident.SelfHost {
		return tapPasskey{}, true
	}
	tapCfg, err := s.currentTapConfig()
	if err != nil || !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		s.refuseJSON(w, http.StatusForbidden, task, "self-host WebAuthn passkey mode is not active")
		return tapPasskey{}, false
	}
	challengeID = strings.TrimSpace(challengeID)
	if challengeID == "" || assertion == nil {
		s.refuseJSON(w, http.StatusForbidden, task, "a fresh WebAuthn passkey assertion is required for self-host autonomy changes")
		return tapPasskey{}, false
	}
	now := s.now()
	ch, err := s.consumeWebAuthnChallenge(challengeID, webAuthnPurposeApproval, ident.SessionID, "", &target, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, task, err.Error())
		return tapPasskey{}, false
	}
	origin, err := s.webAuthnOrigin()
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, task, err.Error())
		return tapPasskey{}, false
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, task, err.Error())
		return tapPasskey{}, false
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, task, "no active operator passkeys enrolled")
		return tapPasskey{}, false
	}
	pk, err := verifyWebAuthnAssertion(*assertion, activePasskeys, ch.Challenge, rpID, origin, tapCfg.SelfHostWebAuthnRequireUV, now)
	if err != nil {
		s.refuseJSON(w, http.StatusForbidden, task, err.Error())
		return tapPasskey{}, false
	}
	return pk, true
}

func (s *tapServer) autonomyEnvForTap() (autonomyEnv, func(Config, Task, int, int, int, string, time.Time) (bool, string, error)) {
	var env autonomyEnv
	notify := liveNotifyCoordinatorForAutonomy
	if s.autonomy != nil {
		env = s.autonomy.env
		if s.autonomy.notifyCoordinator != nil {
			notify = s.autonomy.notifyCoordinator
		}
	} else {
		env = liveAutonomyEnv(s.fullCfg, newHerdr().on(s.fullCfg.coordSocket()))
	}
	env.holdNeedsMeNotice = true
	if env.cfg == nil {
		cfgCopy := s.fullCfg
		env.cfg = &cfgCopy
	}
	if env.now == nil {
		env.now = s.now
	}
	return env, notify
}

func liveNotifyCoordinatorForAutonomy(cfg Config, b Task, oldLevel, newLevel, reqClass int, via string, now time.Time) (bool, string, error) {
	summary := fmt.Sprintf("%s autonomy raised from L%d to L%d (covers C%d) via %s; operator requested coordinator resume", b.ID, oldLevel, newLevel, reqClass, via)
	ev := Event{
		Task:    b.ID,
		Kind:    EventNeedsYou,
		At:      now,
		Summary: summary,
		Clears:  &InboxCondition{Kind: "needs_me", Task: b.ID, Key: asked(b)},
	}
	if err := writeEvent(ev); err != nil {
		return false, "", err
	}
	if cfg.delegated() && cfg.execBackend() == rpcBackend {
		cursor := fmt.Sprintf("%019d", now.UnixNano())
		if _, _, err := notifyCoordinatorExecInbox(cursor); err == nil {
			return true, "notified coordinator", nil
		}
		return true, "queued coordinator inbox event", nil
	}
	return true, "queued coordinator inbox event", nil
}

func refuseReasonForIneligibleResume(reason string) string {
	switch reason {
	case needsMeGateRunCommand:
		return "cannot resume coordinator for a RUN: command — human execution is required"
	case needsMeGatePasskey:
		return errCardPasskeyRequired.Error()
	case needsMeGateCritical:
		return "cannot resume coordinator for a CRITICAL card — explicit human confirmation is required"
	case deskReasonLayer2Dialog:
		return "cannot resume coordinator for a Layer 2 dialog — explicit human confirmation is required"
	case needsMeGateNotStructured:
		return "cannot resume coordinator for an unstructured needs_me card — explicit human answer is required"
	case needsMeGateNoRecommendation:
		return "cannot resume coordinator — question has no recommendation"
	case needsMeGateNoClass:
		return "cannot resume coordinator — question has no impact class"
	case needsMeGateAboveMaxClass:
		return "cannot resume coordinator — question impact class exceeds standing max"
	default:
		return "cannot resume coordinator — task does not have an active above_level wait"
	}
}

// handleInboxDeskAutonomyAssertionOptions mints a fresh single-use WebAuthn
// approval challenge bound to the exact requested autonomy mutation tuple.
func (s *tapServer) handleInboxDeskAutonomyAssertionOptions(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "autonomy assertion options requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	if !s.requireDeskMutationHeaders(w, r, "") {
		return
	}
	if !ident.SelfHost {
		s.refuseJSON(w, http.StatusForbidden, "", "per-action WebAuthn assertions are only used for self-host sessions")
		return
	}
	var req deskAutonomyAssertionOptionsRequest
	if err := decodeStrictJSONBody(w, r, autonomyPostMaxBytes, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid autonomy assertion options payload")
		return
	}
	parsed, status, errMsg := validateDeskAutonomyParams(req.Task, req.Action, req.Level, req.LeaseDuration, req.ResumeCoordinator)
	if errMsg != "" {
		safeTask := ""
		if isValidDeskAutonomyTaskID(req.Task) {
			safeTask = req.Task
		}
		s.refuseJSON(w, status, safeTask, errMsg)
		return
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, parsed.Task, reason)
		return
	}
	if !s.selfHostNeedsAssertion(ident, autonomyChangeIsHigh(parsed.TargetLevel, parsed.LeaseLabel)) {
		writeNoAssertionNeeded(w)
		return
	}
	tapCfg, err := s.currentTapConfig()
	if err != nil || !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		s.refuseJSON(w, http.StatusForbidden, parsed.Task, "self-host WebAuthn mode is not active")
		return
	}
	activePasskeys, _, err := loadActiveTapPasskeys()
	if err != nil || len(activePasskeys) == 0 {
		s.refuseJSON(w, http.StatusForbidden, parsed.Task, "no active operator passkeys are enrolled")
		return
	}
	rpID, err := s.webAuthnRPID(tapCfg)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, parsed.Task, err.Error())
		return
	}
	ch, err := s.mintWebAuthnChallenge(webAuthnPurposeApproval, ident.SessionID, "", &parsed.Target, s.now())
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, parsed.Task, "could not mint autonomy approval challenge")
		return
	}
	writeWebAuthnJSON(w, http.StatusOK, map[string]any{
		"challenge_id": ch.ID,
		"publicKey": map[string]any{
			"challenge":        base64.RawURLEncoding.EncodeToString(ch.Challenge),
			"rpId":             rpID,
			"timeout":          int(tapWebAuthnChallengeTTL.Milliseconds()),
			"userVerification": webAuthnUserVerification(tapCfg.SelfHostWebAuthnRequireUV),
			"allowCredentials": webAuthnAllowCredentials(activePasskeys),
		},
	})
}

func (s *tapServer) verifyResumeEligibilityLocked(aEnv autonomyEnv, b Task, beforeSnap autonomySnapshot, parsed validatedDeskAutonomy, now time.Time) (int, string, int) {
	layer2Blocked, l2Err := hasPendingLayer2DialogForTask(b.ID)
	if l2Err != nil {
		return -1, "cannot verify Layer 2 dialog state — refusing coordinator resume", http.StatusServiceUnavailable
	}
	if aEnv.agent != nil {
		host := taskHost(b)
		if host == "" {
			host = localHost
		}
		if a, err := aEnv.agent(host, agentName(b.ID)); err == nil && a != nil {
			if a.Status == "working" {
				return -1, "cannot resume coordinator — worker is already working", http.StatusConflict
			}
			if a.Status == "blocked" {
				return -1, "cannot resume coordinator — worker is blocked at a live approval prompt", http.StatusConflict
			}
		}
	}
	wait := evaluateTaskAutonomyWait(s.fullCfg, b, beforeSnap, layer2Blocked)
	if !wait.CanResume || wait.ResumeClass < 0 {
		return -1, refuseReasonForIneligibleResume(wait.Reason), http.StatusConflict
	}
	nextLvl, nextCap := simulateEffectiveLevelAfterSet(
		s.fullCfg, beforeSnap.state, b, beforeSnap.stopped,
		parsed.TargetLevel, parsed.LeaseDur, s.fullCfg.operatorName(), now,
	)
	if nextLvl < wait.ResumeClass {
		msg := fmt.Sprintf("new effective level L%d does not cover required class C%d", nextLvl, wait.ResumeClass)
		if nextCap != "" {
			msg += " (capped by " + nextCap + ")"
		}
		return -1, msg, http.StatusConflict
	}
	return wait.ResumeClass, "", 0
}

// handleInboxDeskAutonomy handles human-gated task-scoped autonomy changes from
// the /desk Web UI (POST /desk/autonomy).
func (s *tapServer) handleInboxDeskAutonomy(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "autonomy update requires POST")
		return
	}
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	if !s.requireDeskMutationHeaders(w, r, "") {
		return
	}
	var req deskAutonomyRequest
	if err := decodeStrictJSONBody(w, r, autonomyPostMaxBytes, &req); err != nil {
		s.refuseJSON(w, http.StatusBadRequest, "", "invalid autonomy update payload: "+err.Error())
		return
	}
	parsed, status, errMsg := validateDeskAutonomyParams(req.Task, req.Action, req.Level, req.LeaseDuration, req.ResumeCoordinator)
	if errMsg != "" {
		safeTask := ""
		if isValidDeskAutonomyTaskID(req.Task) {
			safeTask = req.Task
		}
		s.refuseJSON(w, status, safeTask, errMsg)
		return
	}
	if reason, liveOK := s.recheckLiveTapIdentity(ident); !liveOK {
		s.refuseJSON(w, http.StatusForbidden, parsed.Task, reason)
		return
	}
	var approvedBy *tapPasskey
	if s.selfHostMustVerify(ident, func() bool { return autonomyChangeIsHigh(parsed.TargetLevel, parsed.LeaseLabel) }, req.WebAuthnChallengeID != "" || req.WebAuthnAssertion != nil) {
		pk, assertOK := s.verifySelfHostAutonomyAssertion(w, r, ident, parsed.Task, parsed.Target, req.WebAuthnChallengeID, req.WebAuthnAssertion)
		if !assertOK {
			return
		}
		approvedBy = &pk
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	aEnv, notifyFn := s.autonomyEnvForTap()
	b, err := aEnv.show(parsed.Task)
	if err != nil {
		s.refuseJSON(w, http.StatusNotFound, parsed.Task, "task not found: "+parsed.Task)
		return
	}
	if b.Status == StatusClosed {
		s.refuseJSON(w, http.StatusConflict, parsed.Task, parsed.Task+" is closed")
		return
	}

	beforeSnap := loadAutonomySnapshot(now)
	if beforeSnap.err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, parsed.Task, "autonomy state unavailable")
		return
	}
	beforeLvl, _ := beforeSnap.taskLevel(s.fullCfg, b)
	reqClass := -1
	if parsed.ResumeCoordinator {
		var rErr string
		var rStatus int
		reqClass, rErr, rStatus = s.verifyResumeEligibilityLocked(aEnv, b, beforeSnap, parsed, now)
		if rErr != "" {
			s.refuseJSON(w, rStatus, parsed.Task, rErr)
			return
		}
	}

	via := formatTapVia(ident, approvedBy)
	msg, err := setLevelVia(s.fullCfg, aEnv, parsed.Task, parsed.TargetLevel, parsed.LeaseDur, s.fullCfg.operatorName(), via, now)
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, parsed.Task, "could not update task autonomy: "+err.Error())
		return
	}

	updatedTask := b
	updatedTask.Labels = withLevel(b.Labels, parsed.TargetLevel)
	if fresh, ferr := aEnv.show(parsed.Task); ferr == nil {
		updatedTask = fresh
	}
	afterSnap := loadAutonomySnapshot(now)
	th := Thread{Task: updatedTask, Level: afterSnap.taskMark(s.fullCfg, updatedTask)}
	if aEnv.agent != nil {
		host := taskHost(updatedTask)
		if host == "" {
			host = localHost
		}
		if a, aerr := aEnv.agent(host, agentName(updatedTask.ID)); aerr == nil && a != nil {
			th.Agent = a
		}
	}
	if s.inbox != nil && s.inbox.loadState != nil {
		st := s.inbox.loadState()
		if pr, ok := st.PRs[updatedTask.ID]; ok {
			prCopy := pr
			th.PR = &prCopy
		}
	}
	afterL2Blocked, afterL2Err := hasPendingLayer2DialogForTask(updatedTask.ID)
	afterAutonomy := buildInboxTaskAutonomy(s.fullCfg, th, afterSnap, nil, afterL2Blocked, afterL2Err != nil, now)

	resp := deskAutonomyResponse{
		OK:             true,
		Task:           parsed.Task,
		Action:         parsed.Action,
		Level:          afterAutonomy.Mark,
		EffectiveLevel: afterAutonomy.EffectiveLevel,
		Autonomy:       afterAutonomy,
		Message:        strings.TrimSpace(msg),
	}
	if parsed.ResumeCoordinator && notifyFn != nil {
		notified, note, nerr := notifyFn(s.fullCfg, updatedTask, beforeLvl, afterAutonomy.EffectiveLevel, reqClass, via, now)
		if nerr != nil {
			resp.Warning = "autonomy updated, but coordinator notification failed: " + nerr.Error()
		} else {
			resp.CoordinatorNotified = notified
			resp.CoordinatorNote = note
		}
	}
	s.invalidateInboxCache()
	s.logf("tap: %s", resp.Message)
	writeWebAuthnJSON(w, http.StatusOK, resp)
}

func autonomyBadgeLabel(level string, info *inboxTaskAutonomy) string {
	if info != nil && strings.TrimSpace(info.Mark) != "" {
		return info.Mark
	}
	return strings.TrimSpace(level)
}

type autonomyBadgeView struct {
	Section  string
	Task     string
	Level    string
	Label    string
	Class    string
	CtxJSON  string
	HasBadge bool
}

func autonomyBadgeFor(section, task, level string, info *inboxTaskAutonomy) autonomyBadgeView {
	lbl := autonomyBadgeLabel(level, info)
	return autonomyBadgeView{
		Section:  section,
		Task:     task,
		Level:    level,
		Label:    lbl,
		Class:    autonomyBadgeClass(info),
		CtxJSON:  encodeAutonomyJSONAttr(info),
		HasBadge: task != "" && task != layer2Target && lbl != "",
	}
}

func autonomyBadgeClass(info *inboxTaskAutonomy) string {
	cls := "tag autonomy-badge-btn"
	if info == nil {
		return cls
	}
	if info.LeaseActive {
		cls += " warn"
	} else if info.BreakerReason != "" || info.Stopped {
		cls += " crit"
	} else if info.UnblockLevel != nil && *info.UnblockLevel > info.EffectiveLevel {
		cls += " high"
	} else if info.HasOverride {
		cls += " med"
	}
	return cls
}

func encodeAutonomyJSONAttr(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func pendingPlansByTask(plans []inboxPlan) map[string]*inboxPlan {
	if len(plans) == 0 {
		return nil
	}
	out := make(map[string]*inboxPlan, len(plans))
	for i := range plans {
		pl := &plans[i]
		prev, exists := out[pl.Task]
		if !exists || pl.Class > prev.Class {
			out[pl.Task] = pl
		}
	}
	return out
}
