package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// `quartermaster desk events` is the desk session's cursor read over its
// inbox. A desk wakeup carries only a watermark. Rather than re-read the
// whole desk view (`quartermaster context --view desk`, tens of kilobytes
// once many decisions wait), the desk session reads the pending desk events
// stamped after the cursor it last read through, oldest first, and keeps
// the next_since it is handed for its next read.
//
// Each decision is the desk view's own item for it, answer and ack hints
// included. Each delegation result is joined to its delegation as it stands
// now: the current summary, and the typed result, amends folded in, that
// `quartermaster desk status <id> --json` shows. The read writes nothing:
// not the desk cursor, not the ticker's wake watermark, not an
// acknowledgement. The desk session still acknowledges with `quartermaster
// desk ack`.
//
// --limit bounds a page, and a page ends only between distinct stamps,
// since the next read starts after the last stamp listed. Events stored
// before stamps were monotonic can share one: a page that would split
// them ends before their stamp, and when they alone are more than the
// limit it lists them all.

const (
	deskReadDefaultLimit = 20
	deskReadMaxLimit     = 500
	// deskReadGoalMax bounds a delegation's goal in the read: the desk
	// session wrote it, and `quartermaster desk status <id>` has it whole.
	deskReadGoalMax = 240
	deskReadUsage   = "usage: quartermaster desk events [--since <stamp>] [--limit N] [--json]"
)

// deskReadStampRE is a cursor as the desk session passes it back: a desk
// event stamp (nanoseconds, 19 digits, as next_since prints it), or 0 for
// everything pending.
var deskReadStampRE = regexp.MustCompile(`^[0-9]{1,19}$`)

func init() {
	registerSubcommand(cmdParentDesk, registeredCommand{
		Name:  "events",
		Usage: "[--since <stamp>] [--limit N] [--json]",
		Run:   deskEventsCmd,
	})
}

// deskReadDoc is what `quartermaster desk events --json` prints.
type deskReadDoc struct {
	V int `json:"v"`
	// Since is the cursor read after. NextSince is the cursor to read after
	// next: the last event listed when HasMore (every pending event sharing
	// its stamp is listed too), else the newest stamp the desk inbox has
	// issued. Nothing is ever stamped at or below a stamp already issued,
	// and an event archived before it was read is done, so moving past one
	// skips nothing the desk session still has to see.
	Since     string `json:"since"`
	NextSince string `json:"next_since"`
	HasMore   bool   `json:"has_more"`
	// PendingTotal counts every pending desk event, listed or not.
	PendingTotal       int              `json:"pending_total"`
	Events             []deskReadEvent  `json:"events"`
	PreSurfaceResolved []PreSurfaceNote `json:"presurface_resolved,omitempty"`
}

// deskReadEvent is one pending desk event in the read. ID is what `desk
// ack` takes for it; Stamp is its watermark, the cursor format the desk
// wakeup carries.
type deskReadEvent struct {
	ID         string              `json:"id"`
	Stamp      string              `json:"stamp"`
	Kind       DeskEventKind       `json:"kind"`
	At         time.Time           `json:"at"`
	Decision   *deskDecisionView   `json:"decision,omitempty"`
	Delegation *deskReadDelegation `json:"delegation,omitempty"`
}

// deskReadDelegation is a delegation result joined to its delegation as it
// stands now. Result is its typed result, as the delegation folds it from
// its log (the reply's, with any amend applied): what `desk status <id>
// --json` shows. Unreadable marks a delegation that could not be read: the
// fields are then as the result recorded them.
type deskReadDelegation struct {
	ID         string     `json:"id"`
	State      string     `json:"state"`
	Bead       string     `json:"bead,omitempty"`
	Goal       string     `json:"goal,omitempty"`
	Summary    string     `json:"summary,omitempty"`
	Beads      []string   `json:"beads,omitempty"`
	Error      string     `json:"error,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at,omitzero"`
	Result     *RunResult `json:"result,omitempty"`
	Unreadable bool       `json:"unreadable,omitempty"`
	Ack        string     `json:"ack"`
}

// deskStamp prints a desk event stamp as the cursor the desk wakeup and
// next_since carry: nanoseconds, zero-padded to 19 digits.
func deskStamp(ns int64) string { return fmt.Sprintf("%019d", ns) }

// parseDeskStamp reads a --since cursor.
func parseDeskStamp(s string) (int64, error) {
	s = strings.TrimSpace(s)
	ns, err := strconv.ParseInt(s, 10, 64)
	if !deskReadStampRE.MatchString(s) || err != nil || ns < 0 {
		return 0, qmpErr(qmpInvalidRequest, map[string]any{"field": "since"},
			"--since %q is not a desk event stamp: pass the next_since of your last read (19 digits), or 0 for everything pending", s)
	}
	return ns, nil
}

// deskEventsCmd is `quartermaster desk events`.
func deskEventsCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("desk events", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	since := fs.String("since", "0", "list the pending desk events stamped after this cursor (next_since of the last read; 0 for everything pending)")
	limit := fs.Int("limit", deskReadDefaultLimit, fmt.Sprintf("list at most this many (1-%d), unless more share one stamp", deskReadMaxLimit))
	jsonFlag := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	asJSON := *jsonFlag
	switch {
	case errors.Is(err, flag.ErrHelp):
		_, err := fmt.Fprintln(env.Stdout, deskReadUsage)
		return err
	case err != nil:
		// The parse stopped at the bad flag, maybe before --json.
		return qmpExit(qmpErr(qmpInvalidRequest, nil, "%v (%s)", err, deskReadUsage), flagArgsAskJSON(fs, args), env.Stdout)
	case len(pos) > 0:
		return qmpExit(qmpErr(qmpInvalidRequest, nil, "desk events takes no arguments, got %q (%s)", pos, deskReadUsage), asJSON, env.Stdout)
	case *limit < 1 || *limit > deskReadMaxLimit:
		return qmpExit(qmpErr(qmpInvalidRequest, map[string]any{"field": "limit", "max": deskReadMaxLimit},
			"--limit %d: want 1 to %d", *limit, deskReadMaxLimit), asJSON, env.Stdout)
	}
	after, err := parseDeskStamp(*since)
	if err != nil {
		return qmpExit(err, asJSON, env.Stdout)
	}
	now := time.Now()
	doc, err := readDeskDeltaWith(env.Cfg, after, *limit, livePreSurfaceChecker(env.Cfg, loadState(), nil), now)
	if err != nil {
		return fmt.Errorf("desk inbox: %w", err)
	}
	if asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(doc)
	}
	_, err = io.WriteString(env.Stdout, renderDeskDelta(doc, now))
	return err
}

// flagArgsAskJSON reports whether args set fs's --json to true, reading
// them as fs does: the last --json wins, --json=<v> takes any value
// strconv.ParseBool does, and the argument after a flag that takes a value
// is that value, as the one after -- is a positional one (interspersed). It
// is for a parse error's envelope, where the parse stopped at the bad flag
// and may never have reached --json.
func flagArgsAskJSON(fs *flag.FlagSet, args []string) bool {
	want := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			i++
			continue
		}
		if len(a) < 2 || a[0] != '-' {
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimPrefix(a[1:], "-"), "=")
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			if name != "json" {
				continue
			}
			if !hasVal {
				want = true
			} else if b, err := strconv.ParseBool(val); err == nil {
				want = b
			}
			continue
		}
		if !hasVal {
			i++ // its value
		}
	}
	return want
}

// readDeskDelta is the read: the pending desk events stamped after `after`,
// oldest first, a page of at most limit of them (deskReadPageEnd).
func readDeskDelta(cfg Config, after int64, limit int) (deskReadDoc, error) {
	return readDeskDeltaWith(cfg, after, limit, nil, time.Now())
}

// readDeskDeltaWith is readDeskDelta with an optional read-only pre-surface
// live re-checker and explicit clock. It never mutates the state directory.
func readDeskDeltaWith(cfg Config, after int64, limit int, checker *PreSurfaceChecker, now time.Time) (deskReadDoc, error) {
	return readDeskDeltaAgainst(cfg, after, limit, checker, now, func() (*OutboxLedger, error) {
		l, err := loadOutboxLedger()
		return &l, err
	})
}

// readDeskDeltaAgainst is readDeskDeltaWith classified against the outbox
// ledger snapshot ledger returns. It asks only when the page has a decision
// to classify; when the ledger cannot be read, every decision is listed
// withheld rather than announced as new.
func readDeskDeltaAgainst(cfg Config, after int64, limit int, checker *PreSurfaceChecker, now time.Time, ledger func() (*OutboxLedger, error)) (deskReadDoc, error) {
	items, pending, issued, err := pendingDeskEventsAfter(after)
	if err != nil {
		return deskReadDoc{}, err
	}
	doc := deskReadDoc{V: qmpVersion, Since: deskStamp(after), PendingTotal: pending, Events: []deskReadEvent{}}
	next := max(after, issued)
	if n := deskReadPageEnd(items, limit); n < len(items) {
		items, doc.HasMore = items[:n], true
		next = items[n-1].At.UnixNano()
	}
	doc.NextSince = deskStamp(next)

	// Each decision is exactly the desk view's item for it.
	var decisions []DeskEventItem
	for _, it := range items {
		if it.Kind == DeskDecisionNeeded {
			decisions = append(decisions, it)
		}
	}
	views, resolvedNotes, resolvedIDs := buildDeskReadDecisions(cfg, decisions, checker, now, ledger)
	doc.PreSurfaceResolved = resolvedNotes
	for _, it := range items {
		id := deskEventID(it.File)
		if it.Kind == DeskDecisionNeeded && resolvedIDs[id] {
			continue
		}
		e := deskReadEvent{ID: id, Stamp: deskStamp(it.At.UnixNano()), Kind: it.Kind, At: it.At}
		switch {
		case it.Kind == DeskDecisionNeeded:
			if v, ok := views[e.ID]; ok {
				e.Decision = &v
			}
		case deskDelegationResult(it.Kind):
			d := joinDeskDelegation(it.DeskEvent)
			e.Delegation = &d
		}
		doc.Events = append(doc.Events, e)
	}
	return doc, nil
}

func buildDeskReadDecisions(cfg Config, decisions []DeskEventItem, checker *PreSurfaceChecker, now time.Time, ledgerFn func() (*OutboxLedger, error)) (map[string]deskDecisionView, []PreSurfaceNote, map[string]bool) {
	views := map[string]deskDecisionView{}
	resolvedIDs := map[string]bool{}
	if len(decisions) == 0 {
		return views, nil, resolvedIDs
	}
	ledger, ledgerErr := ledgerFn()
	// Annotate only once the desk surface has a ledger: a fresh install reads
	// every decision unannotated (in full), which is what new would show.
	var ledgerPtr *OutboxLedger
	if ledger != nil && (len(ledger.Channels[OutboxSurfaceDesk].Entries) > 0 || len(ledger.Channels[outboxIntentChannel(OutboxSurfaceDesk)].Entries) > 0) {
		ledgerPtr = ledger
	}
	ctxDoc := buildDeskContext(cfg, deskContextInput{
		events:     decisions,
		ledger:     ledgerPtr,
		preSurface: checker,
		now:        now,
	})
	if ledgerErr != nil {
		withholdDeskAnnouncements(ctxDoc.NeedsYourDecision)
	}
	for _, v := range ctxDoc.NeedsYourDecision {
		views[v.ID] = v
	}
	for _, n := range ctxDoc.PreSurfaceResolved {
		resolvedIDs[n.ItemID] = true
	}
	return views, ctxDoc.PreSurfaceResolved, resolvedIDs
}

// deliverDeskDelta reads the desk delta and delivers it as a two-phase outbox
// pass (outbox_intent.go): delivery intents for the decisions it announces
// in full are recorded before deliver runs, and the desk surface's outbox
// ledger entries and delivery cursor only after deliver succeeds. Decisions
// whose earlier delivery is unconfirmed come back held, never in full.
func deliverDeskDelta(cfg Config, after int64, limit int, checker *PreSurfaceChecker, now time.Time, deliver func(deskReadDoc) error) (deskReadDoc, error) {
	if now.IsZero() {
		now = time.Now()
	}
	for attempt := 1; ; attempt++ {
		ledger, err := loadOutboxLedger()
		if err != nil {
			return deskReadDoc{}, fmt.Errorf("outbox ledger: %w", err)
		}
		doc, err := readDeskDeltaAgainst(cfg, after, limit, checker, now, func() (*OutboxLedger, error) { return &ledger, nil })
		if err != nil {
			return deskReadDoc{}, err
		}
		holdDeskCursorBeforeHeld(&doc)
		var decisions []deskDecisionView
		for _, e := range doc.Events {
			if e.Decision != nil {
				decisions = append(decisions, *e.Decision)
			}
		}
		_, err = outboxPass{
			Surface: OutboxSurfaceDesk, Candidates: deskDecisionOutboxCandidates(decisions), Cursor: doc.NextSince,
			Now: now, Basis: &ledger,
		}.run(func() error { return deliver(doc) })
		if errors.Is(err, errOutboxStale) && attempt < outboxRenderAttempts {
			continue
		}
		if err != nil {
			return deskReadDoc{}, err
		}
		return doc, nil
	}
}

// holdDeskCursorBeforeHeld keeps a delta's cursor from moving past its first
// held decision, so a reader resuming from the cursor reads it again (held,
// collapsed) until it is settled, and in full once it is released for
// redelivery. Events after it are re-read as reminders, never re-announced.
func holdDeskCursorBeforeHeld(doc *deskReadDoc) {
	for i, e := range doc.Events {
		if e.Decision == nil || e.Decision.OutboxDelta != OutboxDeltaHeld {
			continue
		}
		next := doc.Since
		for j := i - 1; j >= 0; j-- {
			if doc.Events[j].Stamp < e.Stamp {
				next = doc.Events[j].Stamp
				break
			}
		}
		doc.NextSince, doc.HasMore = next, true
		return
	}
}

// deskReadPageEnd is how many of items, oldest first, one page lists: at
// most limit, ending only between distinct stamps, since the next read
// starts after the last stamp listed. A page that would split the events
// sharing a stamp ends before that stamp, or, when they fill it from its
// first event, runs on through them.
func deskReadPageEnd(items []DeskEventItem, limit int) int {
	if len(items) <= limit {
		return len(items)
	}
	stamp := func(i int) int64 { return items[i].At.UnixNano() }
	cut := stamp(limit) // the first event the page leaves out
	n := limit
	for n > 0 && stamp(n-1) == cut {
		n--
	}
	if n > 0 {
		return n
	}
	for n = limit; n < len(items) && stamp(n) == cut; n++ {
	}
	return n
}

// pendingDeskEventsAfter lists the pending desk events stamped after
// `after`, oldest first, with how many are pending in all and the newest
// stamp the desk inbox has issued. It lists them holding the desk cursor
// lock, as the ticker's wakeup does (pendingDeskWake): no event is being
// stored meanwhile, so every event stored later is stamped after each one
// listed and after the newest stamp issued. With no desk inbox it lists
// nothing and creates nothing.
func pendingDeskEventsAfter(after int64) (out []DeskEventItem, pending int, issued int64, err error) {
	pg, pgErr := runtimeStoreIsPostgres()
	if pgErr != nil {
		return nil, 0, 0, pgErr
	}
	if !pg {
		if _, err := os.Lstat(deskEventsDir()); errors.Is(err, fs.ErrNotExist) {
			return nil, 0, 0, nil
		}
	}
	err = withDeskCursorLock(func() error {
		items, err := readDeskEvents()
		if err != nil {
			return err
		}
		pending = len(items)
		if last := loadDeskCursor(); !last.IsZero() {
			issued = last.UnixNano()
		}
		for _, it := range items {
			ns := it.At.UnixNano()
			issued = max(issued, ns)
			if ns > after {
				out = append(out, it)
			}
		}
		return nil
	})
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := out[i].At.UnixNano(), out[j].At.UnixNano(); a != b {
			return a < b
		}
		return out[i].File < out[j].File
	})
	return out, pending, issued, err
}

// joinDeskDelegation joins a delegation result to its delegation as it
// stands now, its typed result as the delegation folds it. A delegation
// that can't be read keeps the result's own record, as the desk view does.
func joinDeskDelegation(e DeskEvent) deskReadDelegation {
	j := deskReadDelegation{ID: e.DelegationID, Ack: deskAckHint(e.DelegationID)}
	if d, err := GetDelegation(e.DelegationID); err == nil {
		j.State, j.Bead, j.Goal, j.Summary = deskDelegationOutcome(d), d.Bead, d.Goal, d.Summary
		j.Beads, j.Error, j.UpdatedAt, j.Result = d.Beads, d.Error, d.UpdatedAt, d.Result
	} else {
		j.State, j.Bead, j.Goal, j.Summary = e.Reason, e.Bead, e.Question, e.Summary
		j.Beads, j.UpdatedAt, j.Unreadable = e.Beads, e.At, true
		if len(e.Evidence) > 0 {
			j.Error = e.Evidence[0]
		}
	}
	j.Goal = strings.ToValidUTF8(shortTitle(j.Goal, deskReadGoalMax), "")
	return j
}

// renderDeskDelta renders the read for a person: each event as the desk
// view shows it, then the cursor for the next read.
func renderDeskDelta(doc deskReadDoc, now time.Time) string {
	var b strings.Builder
	if len(doc.Events) == 0 {
		fmt.Fprintf(&b, "Nothing new in the desk inbox since %s.\n", doc.Since)
	}
	for _, e := range doc.Events {
		switch {
		case e.Decision != nil:
			writeDeskDecisionOrRepeat(&b, *e.Decision, now)
		case e.Delegation != nil:
			d := e.Delegation
			writeDeskDelegation(&b, deskDelegationView{ID: d.ID, State: d.State, Bead: d.Bead, Goal: d.Goal, Summary: d.Summary,
				Beads: d.Beads, Error: d.Error, UpdatedAt: d.UpdatedAt, Result: string(e.Kind), Ack: d.Ack}, now)
		}
	}
	for _, n := range doc.PreSurfaceResolved {
		writePreSurfaceNote(&b, n)
	}
	fmt.Fprintf(&b, "\n%d pending in the desk inbox · next_since %s", doc.PendingTotal, doc.NextSince)
	if doc.HasMore {
		fmt.Fprintf(&b, " · more: quartermaster desk events --since %s", doc.NextSince)
	}
	b.WriteString("\n")
	return b.String()
}
