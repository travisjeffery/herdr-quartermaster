package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Decision batches ([decisions] batch_at, off by default).
//
// With batch_at set, a routine needs_me question is held: it shows at once
// on every surface the operator pulls from (catch-up, the desk, the board's
// queue, inbox --questions, context) marked "held until <time>", but it
// raises no desktop alert and no [notify] sink event. At each batch time the
// ticker sends one batch notification per sink instead, with how many
// decisions are waiting, their highest class, and how many steps were
// decided without the operator since the last batch.
//
// A question is held only when every one of these holds (heldDecision):
// the task is needs_me with no live approval prompt; it is a decide or
// question kind, the kinds a decision deadline covers (not CRITICAL, no
// pending RUN: command); it does not require a passkey; and it has a CLASS
// line at or below batch_max_class. Anything else, and every alert that is
// not a needs_me question, pushes as it always has. When in doubt it is not
// held.
//
// The hold is a filter in front of the desktop and notify reconciles
// (decisionBatchPushable), so a held question has no receipt or episode at
// all; the moment it stops qualifying (a CRITICAL: line, a class above the
// limit) it is a new episode and pushes on that pass. A question delivered
// in a batch that still qualifies stays held: it is not pushed one by one
// afterwards.
//
// Times are local wall-clock, in the location of the ticker's clock (the
// injected now, time.Local in production). Each slot is delivered at most
// once per calendar day: a slot is keyed by the date it falls on, so a
// time that does not exist on a daylight-saving day is delivered at the
// instant time.Date normalizes it to (an hour later), and a time that
// happens twice is delivered once. A slot first seen (the feature just
// turned on, or a time just added) is a baseline, not a missed batch; after
// that a time missed while the ticker was down is delivered once on the
// first pass after it, however many were missed. Batch state lives in
// <state>/decisions/batch.json under a lock; delivery is at most once: the
// slot is recorded before anything is sent, so a crash mid-send never
// sends the batch twice.

const (
	// decisionBatchMaxClass is the highest batch_max_class and its default.
	// Class 8 and 9 always push.
	decisionBatchMaxClass = 7
	// decisionBatchEvent is the batch notification's envelope event. It is
	// delivered to every sink subscribed to needs_me, the event the held
	// questions would otherwise have raised.
	decisionBatchEvent       = "decision_batch"
	decisionBatchVersion     = 1
	decisionBatchDayLayout   = "2006-01-02"
	decisionBatchMaxItems    = notifyMaxPendingPerSink
	decisionBatchSendTimeout = 45 * time.Second
)

var decisionBatchTimeRE = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)

func (d DecisionsConfig) batchEnabled() bool { return len(d.BatchAt) > 0 }

func (d DecisionsConfig) batchMaxClass() int {
	if d.BatchMaxClass == nil {
		return decisionBatchMaxClass
	}
	return *d.BatchMaxClass
}

func (d DecisionsConfig) validateBatch() error {
	seen := map[string]bool{}
	for _, at := range d.BatchAt {
		if !decisionBatchTimeRE.MatchString(at) {
			return fmt.Errorf("[decisions] batch_at %q must be a 24-hour local time HH:MM, such as \"07:30\"", at)
		}
		if seen[at] {
			return fmt.Errorf("[decisions] batch_at lists %q twice", at)
		}
		seen[at] = true
	}
	if d.BatchMaxClass != nil && (*d.BatchMaxClass < 0 || *d.BatchMaxClass > decisionBatchMaxClass) {
		return fmt.Errorf("[decisions] batch_max_class %d must be between 0 and %d (class 8 and 9 always push)", *d.BatchMaxClass, decisionBatchMaxClass)
	}
	return nil
}

// decisionBatchHold is a held question: its task, the live question's hash
// and class. Key identifies this asking of it.
type decisionBatchHold struct {
	Key   string
	Task  string
	Hash  string
	Class int
}

// heldDecision is the one rule for whether b's live question waits for a
// batch. approvalPending is a live approval prompt on b's worker, which is
// never held.
func heldDecision(dc DecisionsConfig, b Bead, approvalPending bool) (decisionBatchHold, bool) {
	if !dc.batchEnabled() || b.Status != StatusNeedsMe || approvalPending || b.ID == "" {
		return decisionBatchHold{}, false
	}
	if hasPendingRun(b.Notes) {
		return decisionBatchHold{}, false
	}
	// The same parse the catch-up uses to call it decide or question.
	q, ok := parseNeedsMeQuestion(boardQuestionNotes(b.Notes))
	if !ok {
		q, ok = parseFreeTextNeedsMeQuestion(b.Notes)
	}
	if !ok || q.Hash == "" {
		return decisionBatchHold{}, false
	}
	if q.requiresPasskey() || q.isCritical() {
		return decisionBatchHold{}, false
	}
	// No CLASS line resolves up: it pushes.
	if q.ClassN < 0 || q.ClassN > dc.batchMaxClass() {
		return decisionBatchHold{}, false
	}
	return decisionBatchHold{Key: b.ID + "@" + q.Hash, Task: b.ID, Hash: q.Hash, Class: q.ClassN}, true
}

// threadApprovalPending is a live approval prompt on th's worker.
func threadApprovalPending(th Thread) bool {
	return th.Prompt != nil || (th.Agent != nil && th.Agent.Status == "blocked")
}

// decisionBatchPushable is threads less the held questions: what the
// desktop and notify reconciles see. With batches off it is threads itself.
//
// While the batch state cannot be read or written (decisionBatchBroken), a
// batch could not go out, so nothing is held: every question pushes, and
// the ticker log says why each pass.
func decisionBatchPushable(cfg Config, threads []Thread) []Thread {
	if !cfg.Decisions.batchEnabled() || decisionBatchBroken.Load() {
		return threads
	}
	out := make([]Thread, 0, len(threads))
	for _, th := range threads {
		if _, held := heldDecision(cfg.Decisions, th.Bead, threadApprovalPending(th)); held {
			continue
		}
		out = append(out, th)
	}
	return out
}

// ---- slots ----

func decisionBatchSlotClock(slot string) (int, int, bool) {
	m := decisionBatchTimeRE.FindStringSubmatch(slot)
	if m == nil {
		return 0, 0, false
	}
	h := int(m[1][0]-'0')*10 + int(m[1][1]-'0')
	mi := int(m[2][0]-'0')*10 + int(m[2][1]-'0')
	return h, mi, true
}

// slotOn is slot on the calendar day y-mo-d in loc, and that day's key.
func slotOn(slot string, y int, mo time.Month, d int, loc *time.Location) (time.Time, string) {
	h, mi, _ := decisionBatchSlotClock(slot)
	day := time.Date(y, mo, d, 12, 0, 0, 0, loc).Format(decisionBatchDayLayout)
	return time.Date(y, mo, d, h, mi, 0, 0, loc), day
}

// lastSlotOccurrence is the most recent occurrence of slot at or before now,
// in now's location, and the calendar day it belongs to.
func lastSlotOccurrence(slot string, now time.Time) (time.Time, string) {
	loc := now.Location()
	y, mo, d := now.Date()
	at, day := slotOn(slot, y, mo, d, loc)
	if at.After(now) {
		at, day = slotOn(slot, y, mo, d-1, loc)
	}
	return at, day
}

// nextSlotOccurrence is the first occurrence of slot strictly after now.
func nextSlotOccurrence(slot string, now time.Time) time.Time {
	loc := now.Location()
	y, mo, d := now.Date()
	at, _ := slotOn(slot, y, mo, d, loc)
	if !at.After(now) {
		at, _ = slotOn(slot, y, mo, d+1, loc)
	}
	return at
}

// ---- state ----

// decisionBatchState is <state>/decisions/batch.json.
type decisionBatchState struct {
	Version int `json:"version"`
	// Slots maps each batch_at time to the calendar day (YYYY-MM-DD, local)
	// of its last delivered occurrence, or of its baseline.
	Slots map[string]string `json:"slots"`
	// LastAt is when the last batch was sent.
	LastAt time.Time `json:"last_at,omitzero"`
	// Delivered is each held question (decisionBatchHold.Key) a batch has
	// delivered, and when, while it is still waiting.
	Delivered map[string]time.Time `json:"delivered"`
	// Since is the catch-up cursor at the last batch: what "decided without
	// you since the last batch" counts from.
	Since digestState `json:"since"`
}

func decisionBatchDir() string       { return filepath.Join(stateDir(), "decisions") }
func decisionBatchStatePath() string { return filepath.Join(decisionBatchDir(), "batch.json") }
func decisionBatchLockPath() string  { return filepath.Join(decisionBatchDir(), "batch.lock") }

func (s *decisionBatchState) normalize() {
	if s.Version == 0 {
		s.Version = decisionBatchVersion
	}
	if s.Slots == nil {
		s.Slots = map[string]string{}
	}
	if s.Delivered == nil {
		s.Delivered = map[string]time.Time{}
	}
}

func loadDecisionBatchState() (decisionBatchState, error) {
	var s decisionBatchState
	err := rpcLoad(decisionBatchStatePath(), &s)
	if errors.Is(err, os.ErrNotExist) {
		s.normalize()
		return s, nil
	}
	if err != nil {
		return decisionBatchState{}, fmt.Errorf("decision batch state unreadable; inspect %s: %w", decisionBatchStatePath(), err)
	}
	if s.Version != 0 && s.Version != decisionBatchVersion {
		return decisionBatchState{}, fmt.Errorf("unsupported decision batch state version %d; inspect %s", s.Version, decisionBatchStatePath())
	}
	s.normalize()
	return s, nil
}

func saveDecisionBatchState(s decisionBatchState) error {
	s.normalize()
	if err := rpcPrivateDir(decisionBatchDir()); err != nil {
		return err
	}
	return rpcSave(decisionBatchStatePath(), s)
}

var decisionBatchMu sync.Mutex

// decisionBatchBroken is set while the last batch pass could not read or
// save the batch state; decisionBatchPushable then holds nothing.
var decisionBatchBroken atomic.Bool

// withDecisionBatchLock runs fn holding the batch state's lock: a process
// mutex and an exclusive flock on <state>/decisions/batch.lock.
func withDecisionBatchLock(fn func() error) error {
	decisionBatchMu.Lock()
	defer decisionBatchMu.Unlock()
	if err := rpcPrivateDir(decisionBatchDir()); err != nil {
		return err
	}
	lf, err := os.OpenFile(decisionBatchLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock decision batch state: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// dueSlots lists the slots whose latest occurrence at or before now has not
// been delivered, and records a baseline for a slot seen for the first
// time. It reports whether it changed st.
func (s *decisionBatchState) dueSlots(slots []string, now time.Time) ([]string, bool) {
	var due []string
	changed := false
	for _, slot := range slots {
		_, day := lastSlotOccurrence(slot, now)
		last, ok := s.Slots[slot]
		if !ok {
			s.Slots[slot] = day
			changed = true
			continue
		}
		if day > last {
			due = append(due, slot)
		}
	}
	for slot := range s.Slots {
		if !slices.Contains(slots, slot) {
			delete(s.Slots, slot)
			changed = true
		}
	}
	sort.Strings(due)
	return due, changed
}

// nextBatchAt is when the next batch goes: the earliest undelivered slot
// occurrence, which is in the past when a batch is due on the next pass.
func nextBatchAt(slots []string, st decisionBatchState, now time.Time) time.Time {
	var best time.Time
	for _, slot := range slots {
		if _, _, ok := decisionBatchSlotClock(slot); !ok {
			continue
		}
		cand := nextSlotOccurrence(slot, now)
		if last, ok := st.Slots[slot]; ok {
			if at, day := lastSlotOccurrence(slot, now); day > last {
				cand = at
			}
		}
		if best.IsZero() || cand.Before(best) {
			best = cand
		}
	}
	return best
}

// ---- pull surfaces ----

// decisionBatchView answers "held until when" for the pull surfaces: one
// read of the batch state, no lock, nothing written.
type decisionBatchView struct {
	dc  DecisionsConfig
	st  decisionBatchState
	now time.Time
}

func loadDecisionBatchView(dc DecisionsConfig, now time.Time) decisionBatchView {
	v := decisionBatchView{dc: dc, now: now}
	if !dc.batchEnabled() {
		return v
	}
	st, err := loadDecisionBatchState()
	if err != nil {
		st = decisionBatchState{}
		st.normalize()
	}
	v.st = st
	return v
}

// heldUntil is when b's held question goes out in a batch, or false when it
// is not held (or a batch already delivered it).
func (v decisionBatchView) heldUntil(b Bead, approvalPending bool) (time.Time, bool) {
	h, ok := heldDecision(v.dc, b, approvalPending)
	if !ok {
		return time.Time{}, false
	}
	if _, delivered := v.st.Delivered[h.Key]; delivered {
		return time.Time{}, false
	}
	at := nextBatchAt(v.dc.BatchAt, v.st, v.now)
	if at.IsZero() {
		return time.Time{}, false
	}
	return at.UTC(), true
}

// heldUntilLabel is the short "held until" text the CLI surfaces print.
func heldUntilLabel(at, now time.Time) string {
	local := at.In(now.Location())
	if local.Format(decisionBatchDayLayout) == now.Format(decisionBatchDayLayout) {
		return "held until " + local.Format("15:04")
	}
	return "held until " + local.Format("Jan 2 15:04")
}

// attachDecisionBatchHolds marks each catch-up action whose live question
// is held with when its batch goes. beads are the tasks by ID; an action
// whose hash no longer matches its task's live question is left alone.
func attachDecisionBatchHolds(dc DecisionsConfig, c *Catchup, beads map[string]Bead, approvalPending func(string) bool, now time.Time) {
	if c == nil || !dc.batchEnabled() {
		return
	}
	v := loadDecisionBatchView(dc, now)
	for i := range c.Actions {
		a := &c.Actions[i]
		if a.Kind != decisionKindDecide && a.Kind != decisionKindQuestion {
			continue
		}
		b, ok := beads[a.Task]
		if !ok {
			continue
		}
		pending := approvalPending != nil && approvalPending(a.Task)
		h, ok := heldDecision(dc, b, pending)
		if !ok || (a.Hash != "" && a.Hash != h.Hash) {
			continue
		}
		if at, ok := v.heldUntil(b, pending); ok {
			a.HeldUntil = &at
		}
	}
}

// attachDecisionBatchHoldsFromThreads is attachDecisionBatchHolds over the
// desk's live threads.
func attachDecisionBatchHoldsFromThreads(dc DecisionsConfig, c *Catchup, threads []Thread, now time.Time) {
	if c == nil || !dc.batchEnabled() {
		return
	}
	beads := make(map[string]Bead, len(threads))
	pending := map[string]bool{}
	for _, th := range threads {
		beads[th.Bead.ID] = th.Bead
		pending[th.Bead.ID] = threadApprovalPending(th)
	}
	attachDecisionBatchHolds(dc, c, beads, func(id string) bool { return pending[id] }, now)
}

// attachDecisionBatchHoldsFromDigest is attachDecisionBatchHolds over the
// CLI catch-up's inputs.
func attachDecisionBatchHoldsFromDigest(cfg Config, c *Catchup, in digestInputs, now time.Time) {
	if c == nil || !cfg.Decisions.batchEnabled() {
		return
	}
	beads := make(map[string]Bead, len(in.open))
	for _, b := range in.open {
		beads[b.ID] = b
	}
	pending := func(id string) bool {
		a, ok := in.agents[agentName(id)]
		return ok && a.Status == "blocked"
	}
	attachDecisionBatchHolds(cfg.Decisions, c, beads, pending, now)
}

// ---- the batch ----

// decisionBatchSummary is what one batch says.
type decisionBatchSummary struct {
	Slots []string
	// Waiting is every decision waiting on the operator, held or not, and
	// TopClass their highest class (-1 when none carries one).
	Waiting  int
	TopClass int
	// Held is the questions this batch delivers for the first time.
	Held []decisionBatchItem
	// Decided is the steps taken without the operator since the last batch.
	Decided int
}

type decisionBatchItem struct {
	Hold    decisionBatchHold
	Summary string
}

func (s decisionBatchSummary) message() (string, string) {
	title := "Quartermaster: decision batch " + strings.Join(s.Slots, ", ")
	decided := fmt.Sprintf("%d %s decided without you since the last batch", s.Decided, plural(s.Decided, "step"))
	if s.Waiting == 0 {
		return title, "Nothing is waiting on you; " + decided + "."
	}
	waiting := fmt.Sprintf("%d %s waiting on you", s.Waiting, plural(s.Waiting, "decision"))
	if s.TopClass >= 0 {
		waiting += fmt.Sprintf(", highest class %d", s.TopClass)
	}
	held := fmt.Sprintf("%d new in this batch", len(s.Held))
	return title, waiting + " (" + held + "); " + decided + "."
}

func (s decisionBatchSummary) envelope(now time.Time) NotifyEnvelope {
	title, body := s.message()
	ev := NotifyEnvelope{Version: notifyEnvelopeVersion, Event: decisionBatchEvent, At: now.UTC().Format(time.RFC3339), Title: title, Body: body}
	for i, it := range s.Held {
		if i >= decisionBatchMaxItems {
			break
		}
		c := it.Hold.Class
		ev.Items = append(ev.Items, NotifyItem{Bead: it.Hold.Task, Reason: "needs_me", Summary: it.Summary, Class: &c})
	}
	return sanitizeNotifyEnvelope(ev)
}

// decisionBatchEnv is what a batch pass reads and where it sends.
type decisionBatchEnv struct {
	cfg     Config
	notify  notifyEnv
	ctx     context.Context
	desktop func(title, body string) desktopResult
	snoozes func() SnoozeState
	logf    func(string, ...any)
}

func init() {
	registerTickHook(tickHook{Name: "decisions.batch", Run: decisionBatchTickHook})
}

// decisionBatchTickHook sends the batch when a batch time has come.
func decisionBatchTickHook(t Ticker, p tickPass) error {
	if !t.cfg.Decisions.batchEnabled() {
		return nil
	}
	env := decisionBatchEnv{cfg: t.cfg, desktop: submitDesktopMessage, snoozes: loadSnoozeState}
	if t.notifyEnv != nil {
		env.notify = *t.notifyEnv
	} else {
		env.notify = liveNotifyEnv(t.cfg, nil)
	}
	if t.log != nil {
		env.logf = t.log.Printf
		if env.notify.logf == nil {
			env.notify.logf = t.log.Printf
		}
	}
	env.ctx = t.notifyCtx
	_, err := runDecisionBatch(env, p.Threads, p.AllBeads, p.Now)
	return err
}

// runDecisionBatch records and sends a due batch. It reports whether it
// sent one. The slot and the delivered questions are saved before anything
// is sent.
func runDecisionBatch(env decisionBatchEnv, threads []Thread, all []Bead, now time.Time) (bool, error) {
	dc := env.cfg.Decisions
	if !dc.batchEnabled() {
		return false, nil
	}
	holds := map[string]decisionBatchItem{}
	for _, th := range threads {
		if h, ok := heldDecision(dc, th.Bead, threadApprovalPending(th)); ok {
			holds[h.Key] = decisionBatchItem{Hold: h, Summary: sanitizeDesktopLine(desktopNeedsMeSummary(th), notifyMaxSummaryRunes)}
		}
	}
	var sum *decisionBatchSummary
	err := withDecisionBatchLock(func() error {
		err := runDecisionBatchLocked(env, dc, holds, threads, all, now, &sum)
		decisionBatchBroken.Store(err != nil)
		return err
	})
	if err != nil {
		decisionBatchBroken.Store(true)
		return false, fmt.Errorf("decision batch: %w (holding nothing until the state is readable)", err)
	}
	if sum == nil {
		return false, nil
	}
	return true, sendDecisionBatch(env, *sum, now)
}

// runDecisionBatchLocked is runDecisionBatch's state update under the lock.
// It sets *out to the batch to send, if one is due.
func runDecisionBatchLocked(env decisionBatchEnv, dc DecisionsConfig, holds map[string]decisionBatchItem, threads []Thread, all []Bead, now time.Time, out **decisionBatchSummary) error {
	st, err := loadDecisionBatchState()
	if err != nil {
		return err
	}
	due, changed := st.dueSlots(dc.BatchAt, now)
	for key := range st.Delivered {
		if _, still := holds[key]; !still {
			delete(st.Delivered, key) // answered, withdrawn, or no longer held
			changed = true
		}
	}
	if st.Since.At.IsZero() {
		// First sight: the cursor "decided since the last batch" counts from.
		_, next := decisionBatchCatchup(env, threads, all, digestState{}, now)
		st.Since = next
		changed = true
	}
	if len(due) == 0 {
		if changed {
			return saveDecisionBatchState(st)
		}
		return nil
	}
	c, next := decisionBatchCatchup(env, threads, all, st.Since, now)
	s := decisionBatchSummary{Slots: due, Waiting: len(c.Actions), TopClass: -1, Decided: len(c.Decided)}
	for _, a := range c.Actions {
		s.TopClass = max(s.TopClass, a.Class)
	}
	keys := make([]string, 0, len(holds))
	for key := range holds {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, done := st.Delivered[key]; done {
			continue
		}
		s.Held = append(s.Held, holds[key])
		st.Delivered[key] = now.UTC()
	}
	for _, slot := range due {
		_, day := lastSlotOccurrence(slot, now)
		st.Slots[slot] = day
	}
	st.LastAt = now.UTC()
	st.Since = next
	if err := saveDecisionBatchState(st); err != nil {
		return err // nothing sent without the slot recorded
	}
	*out = &s
	return nil
}

// decisionBatchCatchup is the catch-up snapshot the batch counts from.
func decisionBatchCatchup(env decisionBatchEnv, threads []Thread, all []Bead, prev digestState, now time.Time) (Catchup, digestState) {
	var closed []Bead
	for _, b := range all {
		if b.Status == StatusClosed {
			closed = append(closed, b)
		}
	}
	var snoozes SnoozeState
	if env.snoozes != nil {
		snoozes = env.snoozes()
	}
	return catchupFromThreadsAt(env.cfg, threads, closed, snoozes, prev, now)
}

// sendDecisionBatch sends one batch notification to the desktop (when
// [desktop] alerts on needs_me) and to each [notify] sink subscribed to
// needs_me, and records it in the event feed. Sink cooldowns do not
// defer it: it is the one notification of its time.
func sendDecisionBatch(env decisionBatchEnv, s decisionBatchSummary, now time.Time) error {
	logf := env.logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	title, body := s.message()
	var errs []error
	if env.cfg.Desktop.notifyNeedsMe() && env.desktop != nil {
		if r := env.desktop(title, body); r.State != "submitted" {
			errs = append(errs, fmt.Errorf("desktop batch notification %s (%s)", r.State, r.Reason))
		}
	}
	ev := s.envelope(now)
	inboxURL := resolveSafeTapInboxURL(env.cfg, env.notify)
	if env.cfg.Notify.enabled() {
		var jobs []notifyJob
		for _, sink := range configuredNotifySinks(env.cfg) {
			if sink.subscribes("needs_me") {
				jobs = append(jobs, notifyJob{Sink: sink, Envelope: ev, AttemptAt: now})
			}
		}
		ctx := env.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, cancel := context.WithTimeout(ctx, decisionBatchSendTimeout)
		runStagedNotifyJobs(ctx, env.notify, jobs, inboxURL, nil)
		cancel()
	}
	feed := ev
	feed.InboxURL = inboxURL
	if err := appendNotifyFeedEvents([]NotifyEnvelope{sanitizeNotifyEnvelope(feed)}); err != nil {
		errs = append(errs, fmt.Errorf("decision batch feed: %w", err))
	}
	logf("decision batch %s: %s", strings.Join(s.Slots, ", "), body)
	return errors.Join(errs...)
}

// markQueueHeld sets heldUntil, in now's location, on each board queue item
// whose question is held for a decision batch.
func markQueueHeld(dc DecisionsConfig, items []queueItem, now time.Time) {
	if !dc.batchEnabled() {
		return
	}
	v := loadDecisionBatchView(dc, now)
	for i := range items {
		it := &items[i]
		if it.kind != queueKindQuestion && it.kind != queueKindFreeText {
			continue
		}
		pending := it.row.agent != nil && it.row.agent.Status == "blocked"
		if at, ok := v.heldUntil(it.row.bead, pending); ok {
			it.heldUntil = at.In(now.Location())
		}
	}
}

// markContextHeld sets HeldUntil on each context thread whose question is
// held for a decision batch. threads are the live threads by bead.
func markContextHeld(dc DecisionsConfig, items []contextThread, threads []Thread, now time.Time) {
	if !dc.batchEnabled() {
		return
	}
	byID := make(map[string]Thread, len(threads))
	for _, th := range threads {
		byID[th.Bead.ID] = th
	}
	v := loadDecisionBatchView(dc, now)
	for i := range items {
		th, ok := byID[items[i].Bead]
		if !ok || items[i].Folded {
			continue
		}
		if at, ok := v.heldUntil(th.Bead, threadApprovalPending(th)); ok {
			items[i].HeldUntil = &at
		}
	}
}
