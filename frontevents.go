package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Front events are the delegated front session's inbox (coordinator_mode =
// "delegated"). The background coordinator keeps working <state>/inbox as in
// direct mode; the front session hears only what needs the operator — a
// human-gated decision — and how the work it delegated ended. One JSON file
// per event under <state>/front/events/, archived to done/ like the inbox,
// and never written in direct mode.

type FrontEventKind string

const (
	// FrontDecisionNeeded escalates a human-gated inbox item: an approval
	// prompt the background coordinator has not resolved, a needs_me
	// question it may not answer (RUN:, CRITICAL:, above the dial, or
	// missing evidence), or a safety alert.
	FrontDecisionNeeded FrontEventKind = "decision_needed"
	// FrontDelegationDone and FrontDelegationFailed report the terminal
	// state of a delegation the front session handed the background
	// coordinator.
	FrontDelegationDone   FrontEventKind = "delegation_done"
	FrontDelegationFailed FrontEventKind = "delegation_failed"
)

// Why a decision_needed item is the operator's, not the background
// coordinator's.
const (
	frontReasonPrompt            = "approval_prompt"
	frontReasonClassifierDenial  = "classifier_denial"
	frontReasonAgentBlocked      = "agent_blocked"
	frontReasonRunCommand        = "run_command"
	frontReasonCritical          = "critical"
	frontReasonUnstructured      = "unstructured"
	frontReasonNoRecommendation  = "no_recommendation"
	frontReasonNoClass           = "no_class"
	frontReasonAboveStanding     = "above_standing"
	frontReasonAboveDial         = "above_dial"
	frontReasonBreakerTripped    = string(EventBreaker)
	frontReasonLeaseExpired      = string(EventLeaseExpired)
	frontReasonUnsafeAutoMerge   = string(EventUnsafeAutoMerge)
	frontClassifierDenialClass   = 9
	frontEventsDirName           = "events"
	frontRoutedFile              = "routed.json"
	frontEventFileSuffix         = ".json"
	frontEventSlugFallback       = "fleet"
	frontEventMaxDelegationIDLen = 64
)

// FrontTapLink is one signed one-time answer link (tap.go). Option is the
// option number, 0 for the free-text link.
type FrontTapLink struct {
	Option  int       `json:"option,omitempty"`
	Label   string    `json:"label"`
	URL     string    `json:"url"`
	Expires time.Time `json:"expires"`
}

// FrontEventSource is the inbox item a decision_needed escalates.
type FrontEventSource struct {
	File string    `json:"file"`
	Kind EventKind `json:"kind"`
	At   time.Time `json:"at"`
}

// FrontEvent is one front inbox item. Pointer fields are null when unknown:
// a question with no CLASS line has no class, not class 0.
type FrontEvent struct {
	Kind FrontEventKind `json:"kind"`
	Bead string         `json:"bead,omitempty"`
	// Class is the impact class of what answering releases, when known.
	Class *int `json:"class,omitempty"`
	// Question is what the operator is asked: the needs_me question, the
	// approval prompt's own lines, the RUN: command, or the safety alert;
	// for a delegation, the goal it was given.
	Question       string                `json:"question,omitempty"`
	Options        []InboxQuestionOption `json:"options,omitempty"`
	Recommendation *int                  `json:"recommendation,omitempty"`
	// ExpectHash names the prompt or question instance an answer must
	// match: quartermaster answer <bead> <choice> --expect <hash> (with
	// --question for a needs_me question).
	ExpectHash string         `json:"expect_hash,omitempty"`
	TapLinks   []FrontTapLink `json:"tap_links,omitempty"`
	// Reason is why a decision is human-gated (frontReason*).
	Reason       string   `json:"reason,omitempty"`
	DelegationID string   `json:"delegation_id,omitempty"`
	Beads        []string `json:"beads,omitempty"`
	Evidence     []string `json:"evidence,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	// Source is the inbox item a decision_needed escalates; nil otherwise.
	Source *FrontEventSource `json:"source,omitempty"`
	// At is when the event reached the front inbox: the front session's
	// wakeup watermark, so it is never the (older) time of its source.
	At time.Time `json:"at"`
	// Clears is the observation that keeps a decision_needed actionable,
	// the same InboxCondition as its source inbox item; delegation results
	// stay until acknowledged (manual).
	Clears *InboxCondition `json:"clears,omitempty"`
}

// FrontEventItem is a pending front event and its file name.
type FrontEventItem struct {
	FrontEvent
	File string `json:"-"`
}

func frontStateDir() string  { return filepath.Join(stateDir(), "front") }
func frontEventsDir() string { return filepath.Join(frontStateDir(), frontEventsDirName) }
func frontEventsDoneDir() string {
	return filepath.Join(frontEventsDir(), "done")
}
func frontRoutedPath() string { return filepath.Join(frontStateDir(), frontRoutedFile) }

func knownFrontEventKind(k FrontEventKind) bool {
	switch k {
	case FrontDecisionNeeded, FrontDelegationDone, FrontDelegationFailed:
		return true
	}
	return false
}

var frontSlugUnsafe = regexp.MustCompile(`[^a-z0-9_-]+`)

// frontEventSlug names an event's subject in its file name: the bead's agent
// name, else the delegation, else the fleet. Never a path separator.
func frontEventSlug(e FrontEvent) string {
	raw := frontEventSlugFallback
	switch {
	case e.Bead != "":
		raw = agentName(e.Bead)
	case e.DelegationID != "":
		raw = e.DelegationID
	}
	s := strings.Trim(frontSlugUnsafe.ReplaceAllString(strings.ToLower(raw), "-"), "-")
	if s == "" {
		return frontEventSlugFallback
	}
	return s
}

func frontEventFileName(e FrontEvent) string {
	return fmt.Sprintf("%d-%s-%s%s", e.At.UnixNano(), frontEventSlug(e), e.Kind, frontEventFileSuffix)
}

func validateFrontEvent(e FrontEvent) error {
	if !knownFrontEventKind(e.Kind) {
		return fmt.Errorf("unknown front event kind %q", e.Kind)
	}
	if e.At.IsZero() || e.At.UnixNano() <= 0 {
		return errors.New("front event needs a time")
	}
	switch e.Kind {
	case FrontDecisionNeeded:
		if e.Bead == "" && e.Source == nil {
			return errors.New("decision_needed needs a bead or a source inbox item")
		}
	case FrontDelegationDone, FrontDelegationFailed:
		if e.DelegationID == "" || len(e.DelegationID) > frontEventMaxDelegationIDLen || strings.ContainsAny(e.DelegationID, "/\\\x00 \t\r\n") {
			return fmt.Errorf("%s needs a delegation id without spaces or path separators (at most %d chars)", e.Kind, frontEventMaxDelegationIDLen)
		}
	}
	if e.Clears != nil && e.Clears.Bead != e.Bead {
		return errors.New("front event clears a different bead than it names")
	}
	return nil
}

// writeFrontEvent stores e atomically and returns its file name. A file
// already holding that name moves e one nanosecond later rather than
// overwrite it, so each event keeps its own watermark.
func writeFrontEvent(e FrontEvent) (string, error) {
	if e.Clears == nil {
		e.Clears = &InboxCondition{Kind: "manual", Bead: e.Bead}
	}
	if err := validateFrontEvent(e); err != nil {
		return "", err
	}
	if err := rpcPrivateDir(frontStateDir()); err != nil {
		return "", err
	}
	if err := rpcPrivateDir(frontEventsDir()); err != nil {
		return "", err
	}
	for range 1000 {
		name := frontEventFileName(e)
		_, errPending := os.Lstat(filepath.Join(frontEventsDir(), name))
		_, errDone := os.Lstat(filepath.Join(frontEventsDoneDir(), name))
		if errors.Is(errPending, fs.ErrNotExist) && errors.Is(errDone, fs.ErrNotExist) {
			return name, rpcSave(filepath.Join(frontEventsDir(), name), e)
		}
		e.At = e.At.Add(time.Nanosecond)
	}
	return "", errors.New("front events: no free file name")
}

// readFrontEvents lists the pending front events, oldest first. A missing
// directory is an empty inbox: reading never creates it.
func readFrontEvents() ([]FrontEventItem, error) {
	entries, err := os.ReadDir(frontEventsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []FrontEventItem
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), frontEventFileSuffix) {
			continue
		}
		var it FrontEventItem
		if rpcLoad(filepath.Join(frontEventsDir(), entry.Name()), &it.FrontEvent) != nil || !knownFrontEventKind(it.Kind) {
			continue
		}
		it.File = entry.Name()
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].File < items[j].File })
	return items, nil
}

// frontEventsDoneFiles archives exactly the named pending files to done/.
func frontEventsDoneFiles(files []string) (int, error) {
	for _, file := range files {
		if file == "" || file == "." || filepath.Base(file) != file || !strings.HasSuffix(file, frontEventFileSuffix) {
			return 0, fmt.Errorf("invalid front event filename %q", file)
		}
	}
	if len(files) == 0 {
		return 0, nil
	}
	if err := rpcPrivateDir(frontEventsDoneDir()); err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, file := range files {
		err := os.Rename(filepath.Join(frontEventsDir(), file), filepath.Join(frontEventsDoneDir(), file))
		switch {
		case err == nil:
			n++
		case !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}

// frontEventExists reports an exact durable front event (pending or done)
// whose watermark is cursor: the front session's acknowledgement must name a
// real event, never a bare cursor.
func frontEventExists(cursor string, at time.Time) bool {
	for _, dir := range []string{frontEventsDir(), frontEventsDoneDir()} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasPrefix(entry.Name(), cursor+"-") || !strings.HasSuffix(entry.Name(), frontEventFileSuffix) {
				continue
			}
			var e FrontEvent
			if rpcLoad(filepath.Join(dir, entry.Name()), &e) == nil && e.At.Equal(at) && entry.Name() == frontEventFileName(e) {
				return true
			}
		}
	}
	return false
}

// frontRouted maps each inbox file already escalated to the front event it
// became, so an item is escalated once however long it stays in the inbox.
// Entries leave once their inbox item does: an archived item never returns.
type frontRouted struct {
	Version int               `json:"version"`
	Routed  map[string]string `json:"routed"`
}

func loadFrontRouted() (frontRouted, error) {
	r := frontRouted{Version: 1, Routed: map[string]string{}}
	err := rpcLoad(frontRoutedPath(), &r)
	if errors.Is(err, fs.ErrNotExist) {
		return frontRouted{Version: 1, Routed: map[string]string{}}, nil
	}
	if err != nil {
		return r, err
	}
	if r.Routed == nil {
		r.Routed = map[string]string{}
	}
	return r, nil
}

// frontVerdict is what escalation decides for one inbox item this tick.
type frontVerdict int

const (
	frontSkip  frontVerdict = iota // the background coordinator's, or not a decision
	frontWait                      // human-gated once its grace ends
	frontRoute                     // the operator's now
)

// frontDecisionFor decides whether an inbox item is a human-gated decision,
// and if so builds its decision_needed event (without At). th is the item's
// thread as observed this tick, nil when it has none.
func frontDecisionFor(cfg Config, it InboxItem, th *Thread, now time.Time) (FrontEvent, frontVerdict) {
	c := it.Clears
	if c == nil {
		c = defaultInboxCondition(it.Event)
	}
	clears := *c
	e := FrontEvent{
		Kind:    FrontDecisionNeeded,
		Bead:    it.Bead,
		Summary: it.Summary,
		Source:  &FrontEventSource{File: it.File, Kind: it.Kind, At: it.At},
		Clears:  &clears,
	}
	switch it.Kind {
	case EventBreaker, EventLeaseExpired, EventUnsafeAutoMerge:
		// Safety alerts are the operator's whatever the dial says.
		e.Reason, e.Question = string(it.Kind), it.Summary
		return e, frontRoute
	case EventNeedsYou:
	default:
		return e, frontSkip
	}
	if th == nil || th.Bead.ID != it.Bead {
		return e, frontSkip // not observed this tick: nothing to show
	}
	switch c.Kind {
	case "prompt":
		return frontPromptDecision(cfg, e, it, *th, now)
	case "agent_blocked":
		if th.Agent == nil || th.Agent.Status != "blocked" || th.AgentUnknown {
			return e, frontSkip
		}
		if now.Sub(it.At) < cfg.escalatePromptAfter() {
			return e, frontWait
		}
		e.Reason = frontReasonAgentBlocked
		e.Question = "The worker is blocked at a prompt quartermaster cannot read; look at its pane."
		return e, frontRoute
	case "needs_me":
		return frontNeedsMeDecision(cfg, e, *th)
	}
	return e, frontSkip // legacy needs_you items name no resource
}

func frontPromptDecision(cfg Config, e FrontEvent, it InboxItem, th Thread, now time.Time) (FrontEvent, frontVerdict) {
	p := th.Prompt
	if p == nil || th.Agent == nil || th.Agent.Status != "blocked" || (e.Clears.Key != "" && p.Hash != e.Clears.Key) {
		return e, frontSkip // resolved or replaced: reconciliation archives it
	}
	e.Question = promptQuestionText(*p)
	e.Options = questionOptions(p.Options)
	e.ExpectHash = p.Hash
	if p.Countdown != "" {
		// A classifier denial is class 9: only the operator answers it,
		// and it denies itself when the countdown ends.
		class := frontClassifierDenialClass
		e.Class, e.Reason = &class, frontReasonClassifierDenial
		return e, frontRoute
	}
	if now.Sub(it.At) < cfg.escalatePromptAfter() {
		return e, frontWait // the background coordinator may answer it within the dial
	}
	e.Reason = frontReasonPrompt
	return e, frontRoute
}

func frontNeedsMeDecision(cfg Config, e FrontEvent, th Thread) (FrontEvent, frontVerdict) {
	if th.Bead.Status != StatusNeedsMe || answered(th) {
		return e, frontSkip
	}
	if e.Clears.Key != "" && e.Clears.Key != asked(th.Bead) {
		return e, frontSkip // a newer question has its own inbox item
	}
	reason, gated := needsMeHumanGated(cfg, th.Bead)
	if !gated {
		return e, frontSkip
	}
	e.Reason = reason
	if cmd := runCommand(th); cmd != "" {
		e.Question = "RUN: " + cmd
		return e, frontRoute
	}
	if q, ok := liveTapQuestion(th); ok {
		e.Question = strings.Join(q.Lines, "\n")
		e.Options = questionOptions(q.Options)
		e.Recommendation = q.recommendation()
		e.ExpectHash = q.Hash
		if q.ClassN >= 0 {
			class := q.ClassN
			e.Class = &class
		}
		return e, frontRoute
	}
	e.Question = activeQuestionText(th.Bead.Notes)
	return e, frontRoute
}

// needsMeHumanGated reports whether a needs_me bead's question is the
// operator's alone: what `quartermaster answer --by coordinator` refuses (a
// RUN: command, no structured question, CRITICAL:, no CLASS, a class above
// the standing maximum or the bead's level) and a question with no
// recommendation, which is missing the evidence a coordinator would decide on.
func needsMeHumanGated(cfg Config, b Bead) (string, bool) {
	if hasPendingRun(b.Notes) {
		return frontReasonRunCommand, true
	}
	q, ok := parseNeedsMeQuestion(b.Notes)
	switch {
	case !ok:
		return frontReasonUnstructured, true
	case q.isCritical():
		return frontReasonCritical, true
	case q.ClassN < 0:
		return frontReasonNoClass, true
	case q.recommendation() == nil:
		return frontReasonNoRecommendation, true
	case q.ClassN > maxStanding:
		return frontReasonAboveStanding, true
	}
	if lvl, _ := cfg.beadLevel(b, autonomyStopped()); q.ClassN > lvl {
		return frontReasonAboveDial, true
	}
	return "", false
}

// frontClearKey identifies the resource a decision is about, so two inbox
// items for one question escalate once. Unkeyed conditions never match.
func frontClearKey(c *InboxCondition) string {
	if c == nil || c.Key == "" {
		return ""
	}
	return c.Kind + "\x00" + c.Bead + "\x00" + c.Key
}

// routeFrontEvents escalates each human-gated inbox item to the front inbox
// once, stamped now. tap mints answer links for a routed decision (nil:
// none). It returns the files it wrote.
func routeFrontEvents(cfg Config, threads []Thread, items []InboxItem, now time.Time, tap func(Thread, FrontEvent) []FrontTapLink) ([]string, error) {
	routed, err := loadFrontRouted()
	if err != nil {
		return nil, err
	}
	changed := routed.prune(items)
	open, err := openFrontDecisions()
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*Thread, len(threads))
	for i := range threads {
		byID[threads[i].Bead.ID] = &threads[i]
	}
	var wrote []string
	var errs []error
	for _, it := range items {
		if _, done := routed.Routed[it.File]; done {
			continue
		}
		e, verdict := frontDecisionFor(cfg, it, byID[it.Bead], now)
		if verdict != frontRoute {
			continue
		}
		if file, dup := open[frontClearKey(e.Clears)]; dup && file != "" {
			routed.Routed[it.File], changed = file, true
			continue
		}
		if th := byID[it.Bead]; tap != nil && th != nil && e.ExpectHash != "" {
			e.TapLinks = tap(*th, e)
		}
		e.At = now
		file, err := writeFrontEvent(e)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		wrote = append(wrote, file)
		routed.Routed[it.File], changed = file, true
		if k := frontClearKey(e.Clears); k != "" {
			open[k] = file
		}
	}
	if changed {
		errs = append(errs, routed.save())
	}
	return wrote, errors.Join(errs...)
}

// prune forgets inbox files no longer in the inbox, reporting a change.
func (r *frontRouted) prune(items []InboxItem) bool {
	present := make(map[string]bool, len(items))
	for _, it := range items {
		present[it.File] = true
	}
	changed := false
	for file := range r.Routed {
		if !present[file] {
			delete(r.Routed, file)
			changed = true
		}
	}
	return changed
}

func (r frontRouted) save() error {
	if err := rpcPrivateDir(frontStateDir()); err != nil {
		return err
	}
	return rpcSave(frontRoutedPath(), r)
}

// openFrontDecisions maps each pending keyed decision to its file.
func openFrontDecisions() (map[string]string, error) {
	pending, err := readFrontEvents()
	if err != nil {
		return nil, err
	}
	open := map[string]string{}
	for _, p := range pending {
		if k := frontClearKey(p.Clears); p.Kind == FrontDecisionNeeded && k != "" {
			open[k] = p.File
		}
	}
	return open, nil
}

// reconcileFrontEvents archives decision_needed items whose cause is gone,
// by the inbox's own rules (inboxObsolete): a tap, the board, quartermaster
// answer or a job resolving the question resolves its front item too.
// Delegation results wait to be acknowledged.
func reconcileFrontEvents(threads []Thread, show func(string) (Bead, error)) (int, error) {
	items, err := readFrontEvents()
	if err != nil || len(items) == 0 {
		return 0, err
	}
	var asInbox []InboxItem
	for _, it := range items {
		if it.Kind != FrontDecisionNeeded || it.Clears == nil {
			continue
		}
		ev := Event{Bead: it.Bead, Summary: it.Summary, At: it.At, Clears: it.Clears}
		if it.Source != nil {
			ev.Kind, ev.At = it.Source.Kind, it.Source.At
		}
		asInbox = append(asInbox, InboxItem{Event: ev, File: it.File})
	}
	return frontEventsDoneFiles(obsoleteInboxFiles(asInbox, threads, show))
}

// frontTapLinks mints answer links for a routed decision when [tap] is on:
// one per option, plus free text for a needs_me question. Prompt links bind
// the prompt's hash, question links the question's (tap.go).
func frontTapLinks(cfg Config, th Thread, e FrontEvent, now time.Time, logf func(string, ...any)) []FrontTapLink {
	if !cfg.Tap.Enabled || e.ExpectHash == "" {
		return nil
	}
	secret, err := tapSecret()
	if err != nil {
		logf("front tap: %v", err)
		return nil
	}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil {
		logf("front tap: %v", err)
		return nil
	}
	var links []tapLink
	switch {
	case th.Prompt != nil && th.Prompt.Hash == e.ExpectHash:
		if e.Reason == frontReasonClassifierDenial {
			return nil // class 9: answered deliberately, never by a stray tap
		}
		links, err = mintTapLinks(secret, base, th.Bead.ID, *th.Prompt, now)
	default:
		q, ok := liveTapQuestion(th)
		if !ok || q.Hash != e.ExpectHash {
			return nil
		}
		links, err = mintQuestionTapLinks(secret, base, th.Bead.ID, q, now)
		if err == nil {
			var ft tapLink
			if ft, err = mintQuestionFreeTextTapLink(secret, base, th.Bead.ID, q, now); err == nil {
				links = append(links, ft)
			}
		}
	}
	if err != nil {
		logf("front tap: %v", err)
		return nil
	}
	out := make([]FrontTapLink, 0, len(links))
	for _, l := range links {
		out = append(out, FrontTapLink{Option: l.Option.Number, Label: l.Option.Label, URL: l.URL, Expires: l.Exp})
	}
	return out
}
