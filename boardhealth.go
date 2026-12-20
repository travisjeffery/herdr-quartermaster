package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// Board health: one point-in-time verdict on the machinery the board
// otherwise leaves invisible — the delegated background coordinator
// (Layer 2, quartermaster-exec), the delegations it should be working,
// the pi quota router. The board pins it
// under its title (boardview.go), the ticker flips stalled delegations
// out of "running" and badges the desk session's Herdr row from it
// (ticker.go). Direct mode has no Layer 2 and health does not apply.

// EventDelegationStalled is the inbox notice a board re-nudge files so the
// ticker wakes Layer 2 for a delegation that stalled. Layer 2 hears it
// like any other inbox change (coordinatorExecWakesFor).
const EventDelegationStalled EventKind = "delegation_stalled"

// desktopReasonDelegationStalled is the desktop journal reason for the
// one toast a stalled delegation's flip out of "running" earns.
const desktopReasonDelegationStalled = "delegation_stalled"

// delegationStallAfter is how long an open delegation may show no
// progress (no recorded event) before it counts as stalled. The same
// bound judges a busy Layer 2 that records no new turn.
const delegationStallAfter = 5 * time.Minute

// stallFlipBy records who parked a stalled delegation on its event, so a
// later pass can tell a stall flip (waiting for a re-nudge) from a park
// Layer 2 chose itself.
const stallFlipBy = "ticker"

// Layer 2 health states: what the strip and the desk badge say.
const (
	layer2Up       = "up"
	layer2Down     = "down"
	layer2Errored  = "errored"
	layer2Stalled  = "stalled"
	layer2Starting = "starting"
	layer2Stopping = "stopping"
	layer2Stopped  = "stopped"
	layer2Unknown  = "unknown"
)

type layer2Health struct {
	Applicable bool
	State      string // layer2* above
	Backend    string
	Phase      string // supervisor phase or herdr agent status, when known
	Cause      string // execCause* when down over pi-rpc
	Model      string // the model Layer 2 is configured to run
	LastError  string
	Detail     string
	PID        int
	// Bad is down, errored, stalled or stopped: what the desk row badges.
	Bad bool
}

type routerHealth struct {
	Applicable bool
	Stale      bool // no snapshot, an old snapshot, or a stale chain reading
	Exhausted  bool // every fresh chain reading is at or under its threshold
	Low        bool // some fresh chain reading is at or under its threshold
	// OverBudget: some provider runs out before its window resets at this
	// pace, or is out until it does (quota_budget.go).
	OverBudget bool
	Warnings   []string
}

// stalledDelegation is one open delegation making no progress: running or
// queued with no event for delegationStallAfter, errored on its delivery
// receipt, or already parked by a stall flip and waiting for a re-nudge.
type stalledDelegation struct {
	Delegation Delegation
	Reason     string // concise, and the summary a flip records
	Errored    bool
	Flipped    bool // parked by an earlier stall flip
	Idle       time.Duration
}

type boardHealth struct {
	Applicable bool
	Layer2     layer2Health
	Stalled    []stalledDelegation
	Router     routerHealth
	Breakers   []string // tasks whose circuit breaker has tripped
	At         time.Time
}

// bad reports what the desk row badges: Layer 2 down, errored or stalled,
// or the router exhausted or stale.
func (h boardHealth) bad() bool {
	return h.Applicable && (h.Layer2.Bad || h.Router.Exhausted || h.Router.Stale)
}

// badge is the desk row's health text, or "" when nothing is wrong: the
// badge exists only while something is.
func (h boardHealth) badge() string {
	if !h.bad() {
		return ""
	}
	var parts []string
	if h.Layer2.Bad {
		parts = append(parts, "L2 "+h.Layer2.State)
	}
	if h.Router.Exhausted {
		parts = append(parts, "router exhausted")
	}
	if h.Router.Stale {
		parts = append(parts, "router stale")
	}
	return "⚠ " + strings.Join(parts, " · ")
}

// stripLines is the pinned strip: one line always, a second only when
// there is something to act on (a last error, stalled delegations, or
// router warnings).
func (h boardHealth) stripLines() (main, detail string) {
	if !h.Applicable {
		return "", ""
	}
	var parts []string
	l2 := "Layer 2 " + h.Layer2.State
	if h.Layer2.Model != "" {
		l2 += " · " + h.Layer2.Model
	}
	parts = append(parts, l2)
	if n := len(h.Stalled); n > 0 {
		parts = append(parts, fmt.Sprintf("%d stalled", n))
	}
	if h.Router.Applicable {
		switch {
		case h.Router.Exhausted:
			parts = append(parts, "router exhausted")
		case h.Router.Stale:
			parts = append(parts, "router stale")
		case h.Router.Low:
			parts = append(parts, "router low")
		case h.Router.OverBudget:
			parts = append(parts, "router over budget")
		case len(h.Router.Warnings) > 0:
			parts = append(parts, "router low")
		default:
			parts = append(parts, "router ok")
		}
	}
	if len(h.Breakers) > 0 {
		parts = append(parts, "paused by a circuit breaker: "+strings.Join(h.Breakers, ", "))
	}
	main = strings.Join(parts, " · ")

	var extra []string
	if h.Layer2.LastError != "" {
		extra = append(extra, "last error: "+oneLine(h.Layer2.LastError))
	} else if h.Layer2.Bad && h.Layer2.Detail != "" {
		extra = append(extra, oneLine(h.Layer2.Detail))
	}
	for i, sd := range h.Stalled {
		if i == 3 {
			extra = append(extra, fmt.Sprintf("(+%d more stalled)", len(h.Stalled)-3))
			break
		}
		extra = append(extra, stalledDelegationLabel(sd))
	}
	extra = append(extra, h.Router.Warnings...)
	if len(extra) > 0 {
		detail = "  " + strings.Join(extra, " · ")
	}
	return main, detail
}

func stalledDelegationLabel(sd stalledDelegation) string {
	label := sd.Delegation.ID
	if sd.Delegation.Task != "" {
		label += " (" + sd.Delegation.Task + ")"
	}
	return label + " " + oneLine(sd.Reason)
}

// inspectLine is the H key's full read of Layer 2: state, backend, model,
// last error, and where its record and transcript live.
func (h boardHealth) inspectLine() string {
	if !h.Applicable {
		return "health: direct mode has no Layer 2"
	}
	l2 := h.Layer2
	parts := []string{"Layer 2 " + l2.State}
	if l2.Backend != "" {
		parts = append(parts, l2.Backend)
	}
	if l2.Model != "" {
		parts = append(parts, "model "+l2.Model)
	}
	if l2.Phase != "" {
		parts = append(parts, "phase "+l2.Phase)
	}
	if l2.PID > 0 {
		parts = append(parts, fmt.Sprintf("pid %d", l2.PID))
	}
	if l2.LastError != "" {
		parts = append(parts, "last error: "+oneLine(l2.LastError))
	} else if l2.Detail != "" {
		parts = append(parts, oneLine(l2.Detail))
	}
	if n := len(h.Stalled); n > 0 {
		parts = append(parts, fmt.Sprintf("%d stalled delegation(s)", n))
	}
	parts = append(parts, h.Router.Warnings...)
	if l2.Backend == rpcBackend {
		parts = append(parts, "exec.json: "+coordinatorExecMetaPath(), "transcript: "+coordinatorExecTranscriptPath())
	}
	return strings.Join(parts, " · ")
}

// boardHealthInputs is one gathered look at Layer 2, its delegations, the
// router and the breakers. computeBoardHealth gathers it live; tests build
// it directly.
type boardHealthInputs struct {
	exec          execHealth            // pi-rpc probe (execliveness.go)
	status        coordinatorExecStatus // pi-rpc supervisor status or exec.json
	agents        map[string]Agent      // herdr backend only; nil leaves it unknown
	model         string
	delegations   []Delegation
	receiptErr    map[string]string // delegation id -> delivery error
	quota         *quotaSnapshot    // nil: no readable snapshot
	quotaErr      string
	router        piRouterConfig
	routerApplies bool
	breakers      []string
}

func buildBoardHealth(cfg Config, in boardHealthInputs, now time.Time) boardHealth {
	if !cfg.delegated() {
		return boardHealth{At: now}
	}
	h := boardHealth{Applicable: true, At: now}
	activeLanes := map[string]bool{}
	for _, l := range in.status.TaskCoordinators {
		if l.Busy || l.QuotaWait != "" {
			activeLanes[l.DelegationID] = true
		}
	}
	h.Stalled = findStalledDelegations(in.delegations, in.receiptErr, activeLanes, now)
	h.Layer2 = buildLayer2Health(cfg, in, h.Stalled, now)
	h.Router = buildRouterHealth(in, now)
	h.Breakers = in.breakers
	return h
}

func buildLayer2Health(cfg Config, in boardHealthInputs, stalled []stalledDelegation, now time.Time) layer2Health {
	l2 := layer2Health{Applicable: true, Backend: cfg.execBackend(), Model: in.model}
	stalledRunning := 0
	for _, sd := range stalled {
		if sd.Delegation.State == DelegationRunning {
			stalledRunning++
		}
	}
	if l2.Backend != rpcBackend {
		a, ok := in.agents[cfg.CoordinatorName]
		switch {
		case in.agents == nil:
			l2.State, l2.Detail = layer2Unknown, "herdr backend; not probed here"
		case !ok:
			l2.State, l2.Bad = layer2Down, true
			l2.Detail = "no herdr agent named " + cfg.CoordinatorName
		default:
			l2.Phase = a.Status
			l2.State = layer2Up
			if stalledRunning > 0 && a.Status != "working" {
				l2.State, l2.Bad = layer2Stalled, true
				l2.Detail = fmt.Sprintf("%d running delegation(s) stalled while %s is %s", stalledRunning, cfg.CoordinatorName, a.Status)
			}
		}
		return l2
	}
	ex, st := in.exec, in.status
	l2.Phase, l2.Cause, l2.PID = st.Phase, ex.Cause, ex.PID
	l2.LastError = st.Error
	if l2.LastError == "" && (ex.Cause == execCauseFailed || ex.Cause == execCauseUnknown) {
		l2.LastError = ex.Detail
	}
	switch {
	case ex.Up:
		l2.State = layer2Up
		switch {
		case st.Busy && !st.LastTurnAt.IsZero() && now.Sub(st.LastTurnAt) > delegationStallAfter:
			l2.State, l2.Bad = layer2Stalled, true
			l2.Detail = "busy with no new turn for " + formatClockDuration(now.Sub(st.LastTurnAt).Truncate(time.Minute))
		case stalledRunning > 0:
			l2.State, l2.Bad = layer2Stalled, true
			l2.Detail = fmt.Sprintf("%d running delegation(s) stalled", stalledRunning)
		}
	case ex.Cause == execCauseFailed:
		l2.State, l2.Bad = layer2Errored, true
	case ex.Cause == execCauseStarting:
		l2.State = layer2Starting
	case ex.Cause == execCauseStopping:
		l2.State = layer2Stopping
	case ex.Cause == execCauseStopped:
		l2.State, l2.Bad = layer2Stopped, true
	default:
		l2.State, l2.Bad = layer2Down, true
	}
	if !ex.Up && l2.State != layer2Starting && l2.State != layer2Stopping {
		l2.Detail = coordinatorExecDownPhrase(ex)
	}
	return l2
}

func buildRouterHealth(in boardHealthInputs, now time.Time) routerHealth {
	r := routerHealth{Applicable: in.routerApplies}
	if !r.Applicable {
		return r
	}
	if in.quota == nil {
		r.Stale = true
		w := "router quota stale: no snapshot"
		if in.quotaErr != "" {
			w += " (" + oneLine(in.quotaErr) + ")"
		}
		r.Warnings = append(r.Warnings, w)
		return r
	}
	if in.quota.GeneratedAt.IsZero() || now.Sub(in.quota.GeneratedAt) > quotaMaxAge {
		r.Stale = true
		w := "router quota stale: snapshot has no timestamp"
		if !in.quota.GeneratedAt.IsZero() {
			w = "router quota stale: snapshot " + age(in.quota.GeneratedAt, now) + " old"
		}
		r.Warnings = append(r.Warnings, w)
	}
	chain := routerChainQuotaNames(in.router)
	providers := []struct {
		name string
		p    *quotaSnapshotProvider
	}{
		{"antigravity", in.quota.Antigravity},
		{"claude", in.quota.Claude},
		{"openai", in.quota.OpenAI},
	}
	fresh, low := 0, 0
	for _, pr := range providers {
		if pr.p == nil || !chain[pr.name] {
			continue
		}
		if !pr.p.Fresh || pr.p.HeadroomPct == nil || now.Sub(pr.p.At) > quotaMaxAge {
			r.Stale = true
			r.Warnings = append(r.Warnings, pr.name+" quota stale")
			continue
		}
		fresh++
		if *pr.p.HeadroomPct <= routerThresholdFor(in.router, pr.name) {
			low++
			r.Warnings = append(r.Warnings, fmt.Sprintf("%s quota low: %.0f%% left", pr.name, *pr.p.HeadroomPct))
		}
	}
	// Exhausted means the router has nowhere healthy to go: every fresh
	// reading on the coordinator chain is at or under its threshold.
	r.Exhausted = fresh > 0 && low == fresh
	r.Low = low > 0
	// The budget, for every provider read fresh: one running out before its
	// window resets is worth saying while there is still time to act.
	maxAge := time.Duration(in.router.QuotaMaxAgeSecs) * time.Second
	if maxAge <= 0 {
		maxAge = quotaMaxAge
	}
	if ws := quotaBudgetWarnings(quotaBudgets(in.quota, maxAge, now, time.Local), now, time.Local); len(ws) > 0 {
		r.OverBudget = true
		r.Warnings = append(r.Warnings, ws...)
	}
	return r
}

// routerChainQuotaNames is the quota-snapshot providers the coordinator
// chain can route to, by snapshot name (anthropic -> claude, openai* ->
// openai, as the router itself aliases them).
func routerChainQuotaNames(rc piRouterConfig) map[string]bool {
	out := map[string]bool{}
	for _, m := range rc.CoordinatorModels {
		provider, _, _, ok := parsePiPhysicalModel(m)
		if !ok {
			continue
		}
		switch p := strings.ToLower(provider); {
		case p == "antigravity":
			out["antigravity"] = true
		case p == "anthropic" || p == "claude":
			out["claude"] = true
		case strings.HasPrefix(p, "openai"):
			out["openai"] = true
		}
	}
	return out
}

func routerThresholdFor(rc piRouterConfig, quotaName string) float64 {
	keys := map[string][]string{
		"antigravity": {"antigravity"},
		"claude":      {"claude", "anthropic"},
		"openai":      {"openai", "openai-codex"},
	}[quotaName]
	for _, k := range keys {
		if pc, ok := rc.Providers[k]; ok {
			return pc.ThresholdPct
		}
	}
	return rc.ThresholdPct
}

// findStalledDelegations lists the open delegations making no progress,
// oldest first. A delegation's progress clock is its last recorded event
// (UpdatedAt): deliveries, replies and transitions all move it.
func findStalledDelegations(ds []Delegation, receiptErr map[string]string, activeLanes map[string]bool, now time.Time) []stalledDelegation {
	var out []stalledDelegation
	for _, d := range ds {
		if d.Terminal || activeLanes[d.ID] {
			// A task coordinator visibly working it — or holding it while
			// it waits for a model (quotaresume.go) — is progress the
			// delegation's own event clock can't see. A lane hung inside
			// one long tool call is supervisor liveness, not evidence
			// nobody picked the delegation up.
			continue
		}
		sd := stalledDelegation{Delegation: d, Idle: max(now.Sub(d.UpdatedAt), 0)}
		errText := d.Error
		if errText == "" {
			errText = receiptErr[d.ID]
		}
		switch d.State {
		case DelegationRunning, DelegationQueued:
			switch {
			case errText != "":
				sd.Errored = true
				sd.Reason = "errored: " + shortReason(errText)
			case now.Sub(d.UpdatedAt) > delegationStallAfter:
				sd.Reason = "stalled: no progress for " + formatClockDuration(sd.Idle.Truncate(time.Minute))
			default:
				continue
			}
		case DelegationParked:
			// Only a stall flip waits on the operator here; a park Layer 2
			// chose for its own reasons is ordinary parked work.
			if !isStallFlipSummary(d.Summary) {
				continue
			}
			sd.Flipped = true
			sd.Errored = strings.HasPrefix(d.Summary, "errored:")
			sd.Reason = d.Summary
		default:
			continue
		}
		out = append(out, sd)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Delegation.UpdatedAt.Equal(out[j].Delegation.UpdatedAt) {
			return out[i].Delegation.UpdatedAt.Before(out[j].Delegation.UpdatedAt)
		}
		return out[i].Delegation.ID < out[j].Delegation.ID
	})
	return out
}

func isStallFlipSummary(summary string) bool {
	return strings.HasPrefix(summary, "stalled:") || strings.HasPrefix(summary, "errored:")
}

// shortReason keeps a delegation reason to one concise line.
func shortReason(s string) string {
	s = oneLine(s)
	if r := []rune(s); len(r) > 140 {
		s = string(r[:139]) + "…"
	}
	return s
}

// delegationReceiptErrors reads each open delegation's delivery receipt
// for a live delivery error. An accepted receipt may still carry the
// error text of an earlier refusal, so only a pending or rejected
// receipt's error counts.
func delegationReceiptErrors(ds []Delegation) map[string]string {
	out := map[string]string{}
	for _, d := range ds {
		if d.Terminal {
			continue
		}
		r, err := loadCoordinatorExecReceipt(d.ID)
		if err != nil || r.Error == "" {
			continue
		}
		if r.State == execReceiptPending || r.State == execReceiptRejected {
			out[d.ID] = r.Error
		}
	}
	return out
}

// flipStalledDelegations moves every stalled delegation still in
// "running" to "parked" — waiting on the operator instead of claiming
// work is under way — recording the concise reason as its summary. It
// never finishes a delegation: a stall is a guess, and a re-nudge puts
// it back. The move is checked under the delegation's lock, so a
// delegation Layer 2 just picked up again is left alone. Each flip
// earns exactly one desktop milestone; the journal keeps a repeat list
// from toasting twice, and a parked delegation never flips again.
func flipStalledDelegations(stalled []stalledDelegation, now time.Time, logf func(string, ...any)) []desktopMilestone {
	var out []desktopMilestone
	for _, sd := range stalled {
		d := sd.Delegation
		if d.State != DelegationRunning {
			continue
		}
		flipped, changed, err := TransitionDelegationIf(d.ID, DelegationRunning, DelegationParked, sd.Reason, stallFlipBy, now)
		switch {
		case err != nil:
			if logf != nil {
				logf("delegation %s: parking the stalled delegation: %v", d.ID, err)
			}
			continue
		case !changed:
			continue
		}
		if logf != nil {
			logf("delegation %s parked: %s", d.ID, sd.Reason)
		}
		out = append(out, desktopMilestone{
			Key:     desktopMilestoneKey(desktopReasonDelegationStalled, flipped.Task, flipped.ID+"@"+flipped.UpdatedAt.UTC().Format(time.RFC3339Nano)),
			Task:    flipped.Task,
			Reason:  desktopReasonDelegationStalled,
			Summary: delegationStalledSummary(flipped, sd.Reason),
		})
	}
	return out
}

func delegationStalledSummary(d Delegation, reason string) string {
	// A person reads this card, so it names the work rather than the
	// delegation id the journal keeps.
	what := sanitizeDesktopLine(d.Goal, 80)
	if what == "" || isOnlyRedacted(what) {
		what = d.Task
	}
	text := "Work stopped and was parked: " + strings.TrimPrefix(reason, "stalled: ")
	if what != "" {
		text = what + " — " + strings.ToLower(text[:1]) + text[1:]
	}
	return sanitizeDesktopLine(text, desktopMaxSummaryRunes)
}

// stalledDelegationIDs is the ids a re-nudge acts on.
func stalledDelegationIDs(stalled []stalledDelegation) []string {
	ids := make([]string, 0, len(stalled))
	for _, sd := range stalled {
		ids = append(ids, sd.Delegation.ID)
	}
	return ids
}

// renudgeDelegations hands stalled delegations back to Layer 2: one the
// stall flip parked goes back to running, each is handed to the live
// supervisor when it holds no receipt for it (the supervisor dedupes the
// rest), and one inbox notice naming them all wakes Layer 2 through the
// ticker's ordinary inbox path. A herdr Layer 2 is woken with its usual
// delegations-queued notice instead.
func renudgeDelegations(cfg Config, ids []string, now time.Time) (string, error) {
	if len(ids) == 0 {
		return "", errors.New("no stalled delegations to re-nudge")
	}
	var done, notes []string
	herdrWoken := false
	for _, id := range ids {
		d, err := GetDelegation(id)
		switch {
		case err != nil:
			notes = append(notes, fmt.Sprintf("%s: %v", id, err))
			continue
		case d.Terminal:
			notes = append(notes, id+" already "+d.State)
			continue
		}
		if cfg.execBackend() == rpcBackend {
			if _, err := enqueueCoordinatorExecDelegation(d); err != nil {
				if errors.Is(err, errCoordinatorExecDown) {
					return "", fmt.Errorf("Layer 2 is down; restart it first (H, then R): %w", err)
				}
				// A parked delegation with no receipt cannot be enqueued;
				// the inbox notice below is what brings it back to pi.
				notes = append(notes, id+": "+err.Error())
			}
		} else if !herdrWoken {
			if _, err := notifyHerdrLayer2(cfg); err != nil {
				return "", err
			}
			herdrWoken = true
		}
		if d.State == DelegationParked {
			if _, err := TransitionDelegation(id, DelegationRunning, "re-nudged from the board", "board", now); err != nil {
				notes = append(notes, id+": "+err.Error())
				continue
			}
		}
		done = append(done, id)
	}
	if len(done) == 0 {
		return "", errors.New("nothing re-nudged: " + strings.Join(notes, "; "))
	}
	if cfg.execBackend() == rpcBackend {
		e := Event{
			Kind:    EventDelegationStalled,
			Summary: "Re-nudge stalled delegation(s) " + strings.Join(done, ", ") + ": still open and back to running; pick them up and reply on each.",
			At:      now,
		}
		if err := writeEvent(e); err != nil {
			notes = append(notes, "inbox notice: "+err.Error())
		}
	}
	text := fmt.Sprintf("re-nudged %d delegation(s): %s", len(done), strings.Join(done, ", "))
	if len(notes) > 0 {
		text += " (" + strings.Join(notes, "; ") + ")"
	}
	return text, nil
}

// restartLayer2 uses the same settled-session barrier as the CLI. A
// herdr Layer 2 is an ordinary herdr agent with its own conversation, so
// the board points at `quartermaster coordinator` instead of killing it.
func restartLayer2(cfg Config) (string, error) {
	if !cfg.delegated() {
		return "", errors.New("direct mode has no Layer 2 to restart")
	}
	if cfg.execBackend() != rpcBackend {
		return "", fmt.Errorf("Layer 2 runs as herdr agent %s; restart it with `quartermaster coordinator`", cfg.CoordinatorName)
	}
	var out strings.Builder
	err := restartCoordinatorCmd(cfg, nil, &out)
	return strings.TrimSpace(out.String()), err
}

// computeBoardHealth gathers health live. agents is read only for a
// herdr-backed Layer 2 and may be nil, which leaves it unknown.
func computeBoardHealth(cfg Config, now time.Time, agents map[string]Agent) boardHealth {
	if !cfg.delegated() {
		return boardHealth{At: now}
	}
	in := boardHealthInputs{
		agents:        agents,
		model:         layer2ConfiguredModel(cfg),
		router:        cfg.routerConfig(),
		routerApplies: cfg.execBackend() == rpcBackend || cfg.layer2Kind() == "pi",
	}
	if cfg.execBackend() == rpcBackend {
		in.exec = probeCoordinatorExec()
		if st, err := coordinatorExecStatusNow(); err == nil {
			in.status = st
		}
	}
	if ds, err := ActiveDelegations(); err == nil {
		in.delegations = ds
		if cfg.execBackend() == rpcBackend {
			in.receiptErr = delegationReceiptErrors(ds)
		}
	}
	if snap, err := readQuotaSnapshot(); err == nil {
		in.quota = snap
	} else if !errors.Is(err, fs.ErrNotExist) {
		in.quotaErr = err.Error()
	}
	if breakers, err := loadBreakers(); err == nil {
		in.breakers = slices.Sorted(maps.Keys(breakers))
	}
	return buildBoardHealth(cfg, in, now)
}

// readQuotaSnapshot is the ticker-written quota.json the pi router
// reads; reading it back keeps the board off the live quota probes.
func readQuotaSnapshot() (*quotaSnapshot, error) {
	b, err := os.ReadFile(piQuotaSnapshotPath())
	if err != nil {
		return nil, err
	}
	var snap quotaSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return nil, fmt.Errorf("quota.json: %w", err)
	}
	return &snap, nil
}

// healthAsk is the board's H key: the inspect line for Layer 2, with R
// to restart it (confirmed, like every destructive board action) and n
// to re-nudge its stalled delegations. Any other key closes it, as with
// every ask.
func (m *board) healthAsk() []cmd {
	h := m.data.Health
	if !h.Applicable {
		m.status = "health: direct mode has no Layer 2 (delegated mode only)"
		return nil
	}
	ids := stalledDelegationIDs(h.Stalled)
	prompt := h.inspectLine() + "  —  R restart Layer 2"
	keys := "R"
	if len(ids) > 0 {
		prompt += fmt.Sprintf(" · n re-nudge %d stalled", len(ids))
		keys += "n"
	}
	prompt += " · esc close"
	m.ask = &ask{prompt: prompt, keys: keys, then: func(a string) []cmd {
		switch a {
		case "R":
			if m.env.restartLayer2 == nil {
				m.status = "restarting Layer 2 is unavailable here"
				return nil
			}
			m.ask = confirm("restart Layer 2 (quartermaster-exec)?", func() []cmd {
				return []cmd{func() msg {
					text, err := m.env.restartLayer2()
					return doneMsg{text: text, err: err, reloadLocal: true}
				}}
			})
			return nil
		case "n":
			if m.env.renudgeStalled == nil {
				m.status = "re-nudging delegations is unavailable here"
				return nil
			}
			return []cmd{func() msg {
				text, err := m.env.renudgeStalled(ids)
				return doneMsg{text: text, err: err, reloadLocal: true}
			}}
		}
		return nil
	}}
	return nil
}

// layer2ConfiguredModel is the model Layer 2's coordinator args name,
// or the virtual coordinator model pi-rpc starts it with by default.
func layer2ConfiguredModel(cfg Config) string {
	if cfg.claudeLayer2() {
		if m := piModel(cfg.coordinatorArgs("claude")); m != "" {
			return m
		}
		return "claude"
	}
	if m := piModel(cfg.coordinatorArgs("pi")); m != "" {
		return m
	}
	if cfg.execBackend() == rpcBackend {
		return piCoordinatorVirtualModel
	}
	if cfg.CoordinatorAgent != "" && cfg.CoordinatorAgent != "pi" {
		if m := piModel(cfg.coordinatorArgs(cfg.CoordinatorAgent)); m != "" {
			return m
		}
		return cfg.CoordinatorAgent
	}
	return piCoordinatorVirtualModel
}
