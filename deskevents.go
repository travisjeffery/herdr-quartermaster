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

// Desk events are the delegated desk session's inbox (coordinator_mode =
// "delegated"). The background coordinator keeps working <state>/inbox as in
// direct mode; the desk session hears only what needs the operator — a
// human-gated decision — and how the work it delegated ended. One JSON file
// per event under <state>/desk/events/, archived to done/ like the inbox,
// and never written in direct mode.

type DeskEventKind string

const (
	// DeskDecisionNeeded escalates a human-gated inbox item: an approval
	// prompt the background coordinator has not resolved, a needs_me
	// question it may not answer (RUN:, CRITICAL:, above the dial, or
	// missing evidence), or a safety alert.
	DeskDecisionNeeded DeskEventKind = "decision_needed"
	// DeskDelegationDone and DeskDelegationFailed report the terminal
	// state of a delegation the desk session handed the background
	// coordinator.
	DeskDelegationDone   DeskEventKind = "delegation_done"
	DeskDelegationFailed DeskEventKind = "delegation_failed"
)

// Why a decision_needed item is the operator's, not the background
// coordinator's.
const (
	deskReasonPrompt            = "approval_prompt"
	deskReasonClassifierDenial  = "classifier_denial"
	deskReasonAgentBlocked      = "agent_blocked"
	deskReasonRunCommand        = "run_command"
	deskReasonCritical          = "critical"
	deskReasonUnstructured      = "unstructured"
	deskReasonNoRecommendation  = "no_recommendation"
	deskReasonNoClass           = "no_class"
	deskReasonAboveStanding     = "above_standing"
	deskReasonAboveDial         = "above_dial"
	deskReasonBreakerTripped    = string(EventBreaker)
	deskReasonLeaseExpired      = string(EventLeaseExpired)
	deskReasonUnsafeAutoMerge   = string(EventUnsafeAutoMerge)
	deskClassifierDenialClass   = 9
	deskEventsDirName           = "events"
	deskRoutedFile              = "routed.json"
	deskEventFileSuffix         = ".json"
	deskEventSlugFallback       = "fleet"
	deskEventMaxDelegationIDLen = 64
)

// DeskTapLink is one signed one-time answer link (tap.go). Option is the
// option number, 0 for the free-text link.
type DeskTapLink struct {
	Option  int       `json:"option,omitempty"`
	Label   string    `json:"label"`
	URL     string    `json:"url"`
	Expires time.Time `json:"expires"`
}

// DeskEventSource is the inbox item a decision_needed escalates.
type DeskEventSource struct {
	File string    `json:"file"`
	Kind EventKind `json:"kind"`
	At   time.Time `json:"at"`
}

// DeskEvent is one desk inbox item. Pointer fields are null when unknown:
// a question with no CLASS line has no class, not class 0.
type DeskEvent struct {
	Kind DeskEventKind `json:"kind"`
	Bead string        `json:"bead,omitempty"`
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
	ExpectHash string        `json:"expect_hash,omitempty"`
	TapLinks   []DeskTapLink `json:"tap_links,omitempty"`
	// Reason is why a decision is human-gated (deskReason*).
	Reason       string   `json:"reason,omitempty"`
	DelegationID string   `json:"delegation_id,omitempty"`
	Beads        []string `json:"beads,omitempty"`
	Evidence     []string `json:"evidence,omitempty"`
	Summary      string   `json:"summary,omitempty"`
	// Source is the inbox item a decision_needed escalates; nil otherwise.
	Source *DeskEventSource `json:"source,omitempty"`
	// At is when the event reached the desk inbox: the desk session's
	// wakeup watermark, so it is never the (older) time of its source.
	At time.Time `json:"at"`
	// Clears is the observation that keeps a decision_needed actionable,
	// the same InboxCondition as its source inbox item; delegation results
	// stay until acknowledged (manual).
	Clears *InboxCondition `json:"clears,omitempty"`
}

// DeskEventItem is a pending desk event and its file name.
type DeskEventItem struct {
	DeskEvent
	File string `json:"-"`
}

func deskStateDir() string  { return filepath.Join(stateDir(), "desk") }
func deskEventsDir() string { return filepath.Join(deskStateDir(), deskEventsDirName) }
func deskEventsDoneDir() string {
	return filepath.Join(deskEventsDir(), "done")
}
func deskRoutedPath() string { return filepath.Join(deskStateDir(), deskRoutedFile) }

func knownDeskEventKind(k DeskEventKind) bool {
	switch k {
	case DeskDecisionNeeded, DeskDelegationDone, DeskDelegationFailed:
		return true
	}
	return false
}

var deskSlugUnsafe = regexp.MustCompile(`[^a-z0-9_-]+`)

// deskEventSlug names an event's subject in its file name: the bead's agent
// name, else the delegation, else the fleet. Never a path separator.
func deskEventSlug(e DeskEvent) string {
	raw := deskEventSlugFallback
	switch {
	case e.Bead != "":
		raw = agentName(e.Bead)
	case e.DelegationID != "":
		raw = e.DelegationID
	}
	s := strings.Trim(deskSlugUnsafe.ReplaceAllString(strings.ToLower(raw), "-"), "-")
	if s == "" {
		return deskEventSlugFallback
	}
	return s
}

func deskEventFileName(e DeskEvent) string {
	return fmt.Sprintf("%d-%s-%s%s", e.At.UnixNano(), deskEventSlug(e), e.Kind, deskEventFileSuffix)
}

func validateDeskEvent(e DeskEvent) error {
	if !knownDeskEventKind(e.Kind) {
		return fmt.Errorf("unknown desk event kind %q", e.Kind)
	}
	if e.At.IsZero() || e.At.UnixNano() <= 0 {
		return errors.New("desk event needs a time")
	}
	switch e.Kind {
	case DeskDecisionNeeded:
		if e.Bead == "" && e.Source == nil {
			return errors.New("decision_needed needs a bead or a source inbox item")
		}
	case DeskDelegationDone, DeskDelegationFailed:
		if e.DelegationID == "" || len(e.DelegationID) > deskEventMaxDelegationIDLen || strings.ContainsAny(e.DelegationID, "/\\\x00 \t\r\n") {
			return fmt.Errorf("%s needs a delegation id without spaces or path separators (at most %d chars)", e.Kind, deskEventMaxDelegationIDLen)
		}
	}
	if e.Clears != nil && e.Clears.Bead != e.Bead {
		return errors.New("desk event clears a different bead than it names")
	}
	return nil
}

// writeDeskEvent stores e atomically and returns its file name. A file
// already holding that name moves e one nanosecond later rather than
// overwrite it, so each event keeps its own watermark.
func writeDeskEvent(e DeskEvent) (string, error) {
	if e.Clears == nil {
		e.Clears = &InboxCondition{Kind: "manual", Bead: e.Bead}
	}
	if err := validateDeskEvent(e); err != nil {
		return "", err
	}
	if err := rpcPrivateDir(deskStateDir()); err != nil {
		return "", err
	}
	if err := rpcPrivateDir(deskEventsDir()); err != nil {
		return "", err
	}
	for range 1000 {
		name := deskEventFileName(e)
		_, errPending := os.Lstat(filepath.Join(deskEventsDir(), name))
		_, errDone := os.Lstat(filepath.Join(deskEventsDoneDir(), name))
		if errors.Is(errPending, fs.ErrNotExist) && errors.Is(errDone, fs.ErrNotExist) {
			return name, rpcSave(filepath.Join(deskEventsDir(), name), e)
		}
		e.At = e.At.Add(time.Nanosecond)
	}
	return "", errors.New("desk events: no free file name")
}

// readDeskEvents lists the pending desk events, oldest first. A missing
// directory is an empty inbox: reading never creates it.
func readDeskEvents() ([]DeskEventItem, error) {
	entries, err := os.ReadDir(deskEventsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []DeskEventItem
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), deskEventFileSuffix) {
			continue
		}
		var it DeskEventItem
		if rpcLoad(filepath.Join(deskEventsDir(), entry.Name()), &it.DeskEvent) != nil || !knownDeskEventKind(it.Kind) {
			continue
		}
		it.File = entry.Name()
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].File < items[j].File })
	return items, nil
}

// deskEventsDoneFiles archives exactly the named pending files to done/.
func deskEventsDoneFiles(files []string) (int, error) {
	for _, file := range files {
		if file == "" || file == "." || filepath.Base(file) != file || !strings.HasSuffix(file, deskEventFileSuffix) {
			return 0, fmt.Errorf("invalid desk event filename %q", file)
		}
	}
	if len(files) == 0 {
		return 0, nil
	}
	if err := rpcPrivateDir(deskEventsDoneDir()); err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, file := range files {
		err := os.Rename(filepath.Join(deskEventsDir(), file), filepath.Join(deskEventsDoneDir(), file))
		switch {
		case err == nil:
			n++
		case !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}

// deskEventExists reports an exact durable desk event (pending or done)
// whose watermark is cursor: the desk session's acknowledgement must name a
// real event, never a bare cursor.
func deskEventExists(cursor string, at time.Time) bool {
	for _, dir := range []string{deskEventsDir(), deskEventsDoneDir()} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasPrefix(entry.Name(), cursor+"-") || !strings.HasSuffix(entry.Name(), deskEventFileSuffix) {
				continue
			}
			var e DeskEvent
			if rpcLoad(filepath.Join(dir, entry.Name()), &e) == nil && e.At.Equal(at) && entry.Name() == deskEventFileName(e) {
				return true
			}
		}
	}
	return false
}

// deskRouted maps each inbox file already escalated to the desk event it
// became, so an item is escalated once however long it stays in the inbox.
// Entries leave once their inbox item does: an archived item never returns.
type deskRouted struct {
	Version int               `json:"version"`
	Routed  map[string]string `json:"routed"`
}

func loadDeskRouted() (deskRouted, error) {
	r := deskRouted{Version: 1, Routed: map[string]string{}}
	err := rpcLoad(deskRoutedPath(), &r)
	if errors.Is(err, fs.ErrNotExist) {
		return deskRouted{Version: 1, Routed: map[string]string{}}, nil
	}
	if err != nil {
		return r, err
	}
	if r.Routed == nil {
		r.Routed = map[string]string{}
	}
	return r, nil
}

// deskVerdict is what escalation decides for one inbox item this tick.
type deskVerdict int

const (
	deskSkip  deskVerdict = iota // the background coordinator's, or not a decision
	deskWait                     // human-gated once its grace ends
	deskRoute                    // the operator's now
)

// deskDecisionFor decides whether an inbox item is a human-gated decision,
// and if so builds its decision_needed event (without At). th is the item's
// thread as observed this tick, nil when it has none.
func deskDecisionFor(cfg Config, it InboxItem, th *Thread, now time.Time) (DeskEvent, deskVerdict) {
	c := it.Clears
	if c == nil {
		c = defaultInboxCondition(it.Event)
	}
	clears := *c
	e := DeskEvent{
		Kind:    DeskDecisionNeeded,
		Bead:    it.Bead,
		Summary: it.Summary,
		Source:  &DeskEventSource{File: it.File, Kind: it.Kind, At: it.At},
		Clears:  &clears,
	}
	switch it.Kind {
	case EventBreaker, EventLeaseExpired, EventUnsafeAutoMerge:
		// Safety alerts are the operator's whatever the dial says.
		e.Reason, e.Question = string(it.Kind), it.Summary
		return e, deskRoute
	case EventNeedsYou:
	default:
		return e, deskSkip
	}
	if th == nil || th.Bead.ID != it.Bead {
		return e, deskSkip // not observed this tick: nothing to show
	}
	switch c.Kind {
	case "prompt":
		return deskPromptDecision(cfg, e, it, *th, now)
	case "agent_blocked":
		if th.Agent == nil || th.Agent.Status != "blocked" || th.AgentUnknown {
			return e, deskSkip
		}
		if now.Sub(it.At) < cfg.escalatePromptAfter() {
			return e, deskWait
		}
		e.Reason = deskReasonAgentBlocked
		e.Question = "The worker is blocked at a prompt quartermaster cannot read; look at its pane."
		return e, deskRoute
	case "needs_me":
		return deskNeedsMeDecision(cfg, e, *th)
	}
	return e, deskSkip // legacy needs_you items name no resource
}

func deskPromptDecision(cfg Config, e DeskEvent, it InboxItem, th Thread, now time.Time) (DeskEvent, deskVerdict) {
	p := th.Prompt
	if p == nil || th.Agent == nil || th.Agent.Status != "blocked" || (e.Clears.Key != "" && p.Hash != e.Clears.Key) {
		return e, deskSkip // resolved or replaced: reconciliation archives it
	}
	e.Question = promptQuestionText(*p)
	e.Options = questionOptions(p.Options)
	e.ExpectHash = p.Hash
	if p.Countdown != "" {
		// A classifier denial is class 9: only the operator answers it,
		// and it denies itself when the countdown ends.
		class := deskClassifierDenialClass
		e.Class, e.Reason = &class, deskReasonClassifierDenial
		return e, deskRoute
	}
	if now.Sub(it.At) < cfg.escalatePromptAfter() {
		return e, deskWait // the background coordinator may answer it within the dial
	}
	e.Reason = deskReasonPrompt
	return e, deskRoute
}

func deskNeedsMeDecision(cfg Config, e DeskEvent, th Thread) (DeskEvent, deskVerdict) {
	if th.Bead.Status != StatusNeedsMe || answered(th) {
		return e, deskSkip
	}
	if e.Clears.Key != "" && e.Clears.Key != asked(th.Bead) {
		return e, deskSkip // a newer question has its own inbox item
	}
	reason, gated := needsMeHumanGated(cfg, th.Bead)
	if !gated {
		return e, deskSkip
	}
	e.Reason = reason
	if cmd := runCommand(th); cmd != "" {
		e.Question = "RUN: " + cmd
		return e, deskRoute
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
		return e, deskRoute
	}
	e.Question = activeQuestionText(th.Bead.Notes)
	return e, deskRoute
}

// needsMeHumanGated reports whether a needs_me bead's question is the
// operator's alone: what `quartermaster answer --by coordinator` refuses (a
// RUN: command, no structured question, CRITICAL:, no CLASS, a class above
// the standing maximum or the bead's level) and a question with no
// recommendation, which is missing the evidence a coordinator would decide on.
func needsMeHumanGated(cfg Config, b Bead) (string, bool) {
	if hasPendingRun(b.Notes) {
		return deskReasonRunCommand, true
	}
	q, ok := parseNeedsMeQuestion(b.Notes)
	switch {
	case !ok:
		return deskReasonUnstructured, true
	case q.isCritical():
		return deskReasonCritical, true
	case q.ClassN < 0:
		return deskReasonNoClass, true
	case q.recommendation() == nil:
		return deskReasonNoRecommendation, true
	case q.ClassN > maxStanding:
		return deskReasonAboveStanding, true
	}
	if lvl, _ := cfg.beadLevel(b, autonomyStopped()); q.ClassN > lvl {
		return deskReasonAboveDial, true
	}
	return "", false
}

// deskClearKey identifies the resource a decision is about, so two inbox
// items for one question escalate once. Unkeyed conditions never match.
func deskClearKey(c *InboxCondition) string {
	if c == nil || c.Key == "" {
		return ""
	}
	return c.Kind + "\x00" + c.Bead + "\x00" + c.Key
}

// routeDeskEvents escalates each human-gated inbox item to the desk inbox
// once, stamped now. tap mints answer links for a routed decision (nil:
// none). It returns the files it wrote.
func routeDeskEvents(cfg Config, threads []Thread, items []InboxItem, now time.Time, tap func(Thread, DeskEvent) []DeskTapLink) ([]string, error) {
	routed, err := loadDeskRouted()
	if err != nil {
		return nil, err
	}
	changed := routed.prune(items)
	open, err := openDeskDecisions()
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
		e, verdict := deskDecisionFor(cfg, it, byID[it.Bead], now)
		if verdict != deskRoute {
			continue
		}
		if file, dup := open[deskClearKey(e.Clears)]; dup && file != "" {
			routed.Routed[it.File], changed = file, true
			continue
		}
		if th := byID[it.Bead]; tap != nil && th != nil && e.ExpectHash != "" {
			e.TapLinks = tap(*th, e)
		}
		e.At = now
		file, err := writeDeskEvent(e)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		wrote = append(wrote, file)
		routed.Routed[it.File], changed = file, true
		if k := deskClearKey(e.Clears); k != "" {
			open[k] = file
		}
	}
	if changed {
		errs = append(errs, routed.save())
	}
	return wrote, errors.Join(errs...)
}

// prune forgets inbox files no longer in the inbox, reporting a change.
func (r *deskRouted) prune(items []InboxItem) bool {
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

func (r deskRouted) save() error {
	if err := rpcPrivateDir(deskStateDir()); err != nil {
		return err
	}
	return rpcSave(deskRoutedPath(), r)
}

// openDeskDecisions maps each pending keyed decision to its file.
func openDeskDecisions() (map[string]string, error) {
	pending, err := readDeskEvents()
	if err != nil {
		return nil, err
	}
	open := map[string]string{}
	for _, p := range pending {
		if k := deskClearKey(p.Clears); p.Kind == DeskDecisionNeeded && k != "" {
			open[k] = p.File
		}
	}
	return open, nil
}

// reconcileDeskEvents archives decision_needed items whose cause is gone,
// by the inbox's own rules (inboxObsolete): a tap, the board, quartermaster
// answer or a job resolving the question resolves its desk item too.
// Delegation results wait to be acknowledged.
func reconcileDeskEvents(threads []Thread, show func(string) (Bead, error)) (int, error) {
	items, err := readDeskEvents()
	if err != nil || len(items) == 0 {
		return 0, err
	}
	var asInbox []InboxItem
	for _, it := range items {
		if it.Kind != DeskDecisionNeeded || it.Clears == nil {
			continue
		}
		ev := Event{Bead: it.Bead, Summary: it.Summary, At: it.At, Clears: it.Clears}
		if it.Source != nil {
			ev.Kind, ev.At = it.Source.Kind, it.Source.At
		}
		asInbox = append(asInbox, InboxItem{Event: ev, File: it.File})
	}
	return deskEventsDoneFiles(obsoleteInboxFiles(asInbox, threads, show))
}

// deskTapLinks mints answer links for a routed decision when [tap] is on:
// one per option, plus free text for a needs_me question. Prompt links bind
// the prompt's hash, question links the question's (tap.go).
func deskTapLinks(cfg Config, th Thread, e DeskEvent, now time.Time, logf func(string, ...any)) []DeskTapLink {
	if !cfg.Tap.Enabled || e.ExpectHash == "" {
		return nil
	}
	secret, err := tapSecret()
	if err != nil {
		logf("desk tap: %v", err)
		return nil
	}
	base, err := tapBaseURL(cfg.Tap)
	if err != nil {
		logf("desk tap: %v", err)
		return nil
	}
	var links []tapLink
	switch {
	case th.Prompt != nil && th.Prompt.Hash == e.ExpectHash:
		if e.Reason == deskReasonClassifierDenial {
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
		logf("desk tap: %v", err)
		return nil
	}
	out := make([]DeskTapLink, 0, len(links))
	for _, l := range links {
		out = append(out, DeskTapLink{Option: l.Option.Number, Label: l.Option.Label, URL: l.URL, Expires: l.Exp})
	}
	return out
}
