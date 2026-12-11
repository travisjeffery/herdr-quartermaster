package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// Desk and digest deliveries reach sinks that offer no idempotency key and
// no receipt to read back: the coordinator's stdout, a desktop notification,
// a Slack webhook or chat.postMessage. Delivering first and recording the
// ledger after left a window: a process that died between the two delivered
// the same item again on the next pass. Recording after cannot close that
// window and recording before cannot tell a delivery that happened from one
// that did not, so a pass runs in two phases instead:
//
//  1. Under the ledger lock, an intent for every item the payload announces
//     (new or changed: the full question, not "still waiting") is committed
//     to the ledger before deliver runs.
//  2. When deliver returns nil, one atomic save advances the ledger entries
//     and removes the pass's intents: the receipt. A definite delivery error
//     removes the intents (nothing was delivered; the next pass retries). An
//     error marked outboxDeliveryUnknown, a crash, or a failed receipt save
//     leaves them in place.
//
// An intent no live pass owns is a delivery whose outcome is unknown. The
// next pass classifies its item OutboxDeltaHeld: it is listed collapsed with
// "delivery unconfirmed", never announced in full again, and never recorded
// as delivered. It stays held until its content changes (a new effect), it
// stops being pending on a full render, a qualified destination's own
// receipts settle it (outboxReceiptSource), or the operator reconciles it
// with `quartermaster outbox reconcile`. Pending or unknown is never
// delivered, and an acknowledged delivery is never silently dropped.
//
// Each destination settles its own deliveries on its own delivery channel
// ("desk", "digest/stdout", "digest/desktop", "digest/slack"), so one
// destination succeeding and another failing is settled per destination.
// Intents live in the outbox ledger itself, as entries of a reserved
// companion channel per delivery channel ("intent:desk", ...), so the
// receipt and the ledger advance are one Postgres transaction (or one file
// rename) and no schema or store interface changes. docs/store-outbox-
// delivery.md describes the model and encoding.

const (
	// outboxIntentChannelPrefix reserves the ledger channels that hold
	// delivery intents; no delivery surface may start with it.
	outboxIntentChannelPrefix = "intent:"
	// outboxEventIDPrefix marks a candidate that is a one-off event (a digest
	// change line) rather than a standing item. A held event intent outlives
	// full renders, since an event never stops being pending by itself.
	outboxEventIDPrefix = "event:"
	// outboxIntentPruneGrace keeps a full render from pruning a concurrent
	// pass's in-flight intent for an item the render does not list.
	outboxIntentPruneGrace = 15 * time.Minute
	// outboxReceiptGrace keeps receiver evidence from settling an intent a
	// live pass may still be delivering.
	outboxReceiptGrace = 30 * time.Second

	outboxEffectIDVersion = "outbox-effect/v1"

	// journalOutbox records an operator reconciliation of a held delivery.
	journalOutbox = "outbox"
)

var (
	// errOutboxStale means the payload was classified against a ledger
	// snapshot that has since changed in a way that would announce an item
	// twice or skip one: nothing was delivered or recorded. Re-render
	// against a fresh snapshot and retry.
	errOutboxStale = errors.New("outbox ledger changed since the payload was rendered")
	// errOutboxSuperseded means a pass whose inputs are newer than this
	// pass's has since recorded a different state for an item: delivering
	// this payload could announce stale content and then the newer content
	// again. Nothing was delivered or recorded. Do not re-render from the
	// same inputs; read them again.
	errOutboxSuperseded = errors.New("a newer pass recorded a different state for an item")
	// errOutboxHeld means a payload rendered without a basis would announce
	// an item whose earlier delivery is unconfirmed: nothing was delivered.
	errOutboxHeld = errors.New("outbox delivery held for reconciliation")
	// errOutboxDeliveryUnknown marks a deliver error after which the sink
	// may or may not have the payload (a timeout after sending, a partial
	// multi-target delivery). The pass's intents stay held.
	errOutboxDeliveryUnknown = errors.New("outbox delivery outcome unknown")
)

// outboxUnknownError wraps a deliver error whose outcome is unknown while
// keeping its message.
type outboxUnknownError struct{ err error }

func (e outboxUnknownError) Error() string { return e.err.Error() }
func (e outboxUnknownError) Unwrap() []error {
	return []error{e.err, errOutboxDeliveryUnknown}
}

// outboxDeliveryUnknown marks err as a delivery that may have reached the
// sink. nil stays nil.
func outboxDeliveryUnknown(err error) error {
	if err == nil || errors.Is(err, errOutboxDeliveryUnknown) {
		return err
	}
	return outboxUnknownError{err: err}
}

// outboxRetryError names the items behind errOutboxStale or errOutboxHeld.
type outboxRetryError struct {
	kind    error
	surface string
	items   []string
}

func (e *outboxRetryError) Error() string {
	return fmt.Sprintf("%s: %s %s", e.kind, e.surface, strings.Join(e.items, ", "))
}
func (e *outboxRetryError) Unwrap() error { return e.kind }

// OutboxIntent is a durable record, committed before an external delivery,
// that one pass is about to announce one effect on a surface.
type OutboxIntent struct {
	Surface     string    `json:"surface"`
	ItemID      string    `json:"item_id"`
	Status      string    `json:"status"`
	ContentHash string    `json:"content_hash"`
	RecordedAt  time.Time `json:"recorded_at"`
}

// EffectID is this occurrence's stable effect identity: a resend of the same
// intent has the same ID, and the same content announced again later (a
// change back) is a new effect with a new ID.
func (in OutboxIntent) EffectID() string {
	return outboxEffectID(in.Surface, in.ItemID, in.Status, in.ContentHash, in.RecordedAt)
}

// key is the intent's ledger key: the item and its effect, so an item can
// hold several unconfirmed deliveries at once.
func (in OutboxIntent) key() string {
	return in.ItemID + outboxIntentKeySep + in.EffectID()[:outboxIntentKeySuffixLen]
}

const (
	outboxIntentKeySep       = "#"
	outboxIntentKeySuffixLen = 16
)

// outboxIntentItem is the item an intent key belongs to.
func outboxIntentItem(key string) string {
	n := len(key) - outboxIntentKeySuffixLen - len(outboxIntentKeySep)
	if n > 0 && key[n:n+len(outboxIntentKeySep)] == outboxIntentKeySep && isLowerHex(key[n+len(outboxIntentKeySep):]) {
		return key[:n]
	}
	return key
}

func isLowerHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return s != ""
}

func (in OutboxIntent) matches(cand OutboxCandidate) bool {
	return in.Status == cand.Status && in.ContentHash == cand.ContentHash
}

func (in OutboxIntent) sameRecord(o OutboxIntent) bool {
	return in.ItemID == o.ItemID && in.Status == o.Status && in.ContentHash == o.ContentHash &&
		outboxIntentTime(in.RecordedAt).Equal(outboxIntentTime(o.RecordedAt))
}

// outboxEffectID is the stable identity of one logical delivery: announcing
// (status, contentHash) for itemID on channel, first at occurred (the intent's
// recorded time, which is also the receipted entry's first-reported time).
func outboxEffectID(channel, itemID, status, contentHash string, occurred time.Time) string {
	return sha256Hex([]byte(strings.Join([]string{outboxEffectIDVersion, channel, itemID, status, contentHash,
		outboxIntentTime(occurred).Format(time.RFC3339Nano)}, "\x00")))
}

func outboxIntentChannel(surface string) string { return outboxIntentChannelPrefix + surface }

func isOutboxIntentChannel(channel string) bool {
	return strings.HasPrefix(channel, outboxIntentChannelPrefix)
}

func isOutboxEventID(itemID string) bool { return strings.HasPrefix(itemID, outboxEventIDPrefix) }

// outboxIntentTime is t at the precision both backends keep (Postgres
// timestamptz is microseconds), in UTC.
func outboxIntentTime(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

func (in OutboxIntent) entry() OutboxEntry {
	at := outboxIntentTime(in.RecordedAt)
	return OutboxEntry{
		ItemID:             in.ItemID,
		LastReportedStatus: in.Status,
		FirstReportedAt:    at,
		LastReportedAt:     at,
		DayCount:           1,
		ContentHash:        in.ContentHash,
	}
}

func outboxIntentFromEntry(surface, key string, e OutboxEntry) OutboxIntent {
	return OutboxIntent{
		Surface:     surface,
		ItemID:      outboxIntentItem(key),
		Status:      e.LastReportedStatus,
		ContentHash: e.ContentHash,
		RecordedAt:  outboxIntentTime(e.FirstReportedAt),
	}
}

// outboxIntentsFor is every unconfirmed delivery recorded for itemID on
// surface, oldest first.
func outboxIntentsFor(l OutboxLedger, surface, itemID string) []OutboxIntent {
	return slices.DeleteFunc(outboxIntents(l, surface), func(in OutboxIntent) bool { return in.ItemID != itemID })
}

// outboxIntentFor is the newest intent recorded for itemID on surface, if
// any.
func outboxIntentFor(l OutboxLedger, surface, itemID string) (OutboxIntent, bool) {
	ins := outboxIntentsFor(l, surface, itemID)
	if len(ins) == 0 {
		return OutboxIntent{}, false
	}
	return ins[len(ins)-1], true
}

// outboxIntentRecord is the stored intent at in's key, if it is still there.
func outboxIntentRecord(l OutboxLedger, in OutboxIntent) (OutboxIntent, bool) {
	key := in.key()
	e, ok := l.Channels[outboxIntentChannel(in.Surface)].Entries[key]
	if !ok {
		return OutboxIntent{}, false
	}
	return outboxIntentFromEntry(in.Surface, key, e), true
}

// outboxIntents lists surface's intents, oldest first.
func outboxIntents(l OutboxLedger, surface string) []OutboxIntent {
	ch := l.Channels[outboxIntentChannel(surface)]
	out := make([]OutboxIntent, 0, len(ch.Entries))
	for key, e := range ch.Entries {
		out = append(out, outboxIntentFromEntry(surface, key, e))
	}
	slices.SortFunc(out, func(a, b OutboxIntent) int {
		if c := a.RecordedAt.Compare(b.RecordedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ItemID, b.ItemID)
	})
	return out
}

func putOutboxIntent(l *OutboxLedger, in OutboxIntent, now time.Time) {
	l.normalize()
	key := outboxIntentChannel(in.Surface)
	ch := l.Channels[key]
	if ch.Entries == nil {
		ch.Entries = map[string]OutboxEntry{}
	}
	ch.Entries[in.key()] = in.entry()
	ch.UpdatedAt = outboxIntentTime(now)
	l.Channels[key] = ch
}

// deleteOutboxIntent removes the stored intent at in's key, and the intent
// channel once it is empty, so a ledger without intents is byte-identical to
// one that never had any.
func deleteOutboxIntent(l *OutboxLedger, in OutboxIntent) bool {
	key := outboxIntentChannel(in.Surface)
	ch, ok := l.Channels[key]
	if !ok {
		return false
	}
	if _, ok := ch.Entries[in.key()]; !ok {
		return false
	}
	delete(ch.Entries, in.key())
	if len(ch.Entries) == 0 {
		delete(l.Channels, key)
	} else {
		l.Channels[key] = ch
	}
	return true
}

// clearOlderOutboxIntents drops itemID's unconfirmed deliveries recorded
// before a delivery of it that is now confirmed: the sink has that later
// one, so whether the earlier ones arrived no longer matters.
func clearOlderOutboxIntents(l *OutboxLedger, surface, itemID string, confirmed time.Time) {
	for _, in := range outboxIntentsFor(*l, surface, itemID) {
		if in.RecordedAt.Before(confirmed) {
			deleteOutboxIntent(l, in)
		}
	}
}

// removeOwnedOutboxIntents removes the intents a pass recorded, unless a
// later pass has since replaced one (different content or recorded time). It
// returns the items whose intent was still the pass's own: only those may be
// recorded as delivered by it.
func removeOwnedOutboxIntents(l *OutboxLedger, surface string, owned []OutboxIntent) map[string]bool {
	removed := map[string]bool{}
	for _, in := range owned {
		in.Surface = surface
		if cur, ok := outboxIntentRecord(*l, in); ok && cur.sameRecord(in) && deleteOutboxIntent(l, in) {
			removed[in.ItemID] = true
		}
	}
	return removed
}

// pruneVanishedOutboxIntents drops, on a full render, held intents for items
// that are no longer pending: their delivery outcome no longer matters.
// Event intents and intents recorded within outboxIntentPruneGrace (a
// concurrent pass may still be delivering) stay.
func pruneVanishedOutboxIntents(l *OutboxLedger, surface string, active map[string]bool, now time.Time) {
	for _, in := range outboxIntents(*l, surface) {
		if active[in.ItemID] || isOutboxEventID(in.ItemID) {
			continue
		}
		if !now.IsZero() && now.Sub(in.RecordedAt) < outboxIntentPruneGrace {
			continue
		}
		deleteOutboxIntent(l, in)
	}
}

func outboxAnnounces(delta string) bool {
	return delta == OutboxDeltaNew || delta == OutboxDeltaChanged
}

// outboxDeltaCollapsed reports whether a delta renders as a quiet one-line
// reminder rather than the full item.
func outboxDeltaCollapsed(delta string) bool {
	return delta == OutboxDeltaRepeat || delta == OutboxDeltaHeld || delta == OutboxDeltaWithheld
}

// outboxHeldWaiting is the collapsed line's wait text for a held item.
func outboxHeldWaiting(days int) string {
	return fmt.Sprintf("delivery unconfirmed (held, day %d; see quartermaster outbox held)", max(1, days))
}

// outboxDeliveryFaultHook, when set (tests only), runs at each stage of a
// two-phase delivery: "intent-committed", "delivered", "commit-before-save"
// and "commit-saved".
var outboxDeliveryFaultHook func(stage string)

func outboxFault(stage string) {
	if outboxDeliveryFaultHook != nil {
		outboxDeliveryFaultHook(stage)
	}
}

// outboxPass is one two-phase delivery of a rendered payload on one surface.
type outboxPass struct {
	Surface       string
	Candidates    []OutboxCandidate
	Cursor        string
	ReplaceActive bool
	Now           time.Time
	// Basis is the ledger snapshot the payload was classified and rendered
	// against: candidates new or changed in it are the ones the payload
	// announces in full. Nil means the payload announces every candidate
	// that is not a repeat when the intents are recorded.
	Basis *OutboxLedger
	// SeedFrom, when set, is the channel Surface starts from the first time
	// it is used (seedOutboxChannel); the basis must be seeded the same way.
	SeedFrom string
}

// outboxPassResult is what a pass recorded.
type outboxPassResult struct {
	// Intents are the effects the pass announced; after a successful pass
	// they are receipted, after an unknown outcome they are held.
	Intents []OutboxIntent
}

// run records the pass's intents, delivers, and then records the receipt
// (or releases the intents on a definite delivery error). See the comment at
// the top of this file.
func (p outboxPass) run(deliver func() error) (outboxPassResult, error) {
	return p.runEffects(func([]OutboxIntent) error { return deliver() })
}

// runEffects is run with deliver told the effects (and so the stable effect
// IDs) the payload announces, for a destination that records them.
func (p outboxPass) runEffects(deliver func([]OutboxIntent) error) (outboxPassResult, error) {
	now := p.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = outboxIntentTime(now)
	var res outboxPassResult
	err := withOutboxLedgerLock(func() error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		l.normalize()
		seeded := p.SeedFrom != "" && seedOutboxChannel(&l, p.Surface, p.SeedFrom, now)
		intents, err := p.classify(l, now)
		if err != nil {
			return err
		}
		res.Intents = intents
		if len(intents) == 0 && !seeded {
			return nil
		}
		for _, in := range intents {
			// Added beside any held intent for the item, never over it: that
			// earlier delivery stays unconfirmed until settled.
			putOutboxIntent(&l, in, now)
		}
		return saveOutboxLedgerLocked(l)
	})
	if err != nil {
		return outboxPassResult{}, err
	}
	outboxFault("intent-committed")
	if derr := deliver(slices.Clone(res.Intents)); derr != nil {
		if errors.Is(derr, errOutboxDeliveryUnknown) {
			return res, derr
		}
		if rerr := releaseOutboxIntents(p.Surface, res.Intents); rerr != nil {
			return res, errors.Join(derr, fmt.Errorf("release outbox intents (left held): %w", rerr))
		}
		return res, derr
	}
	outboxFault("delivered")
	err = withOutboxLedgerLock(func() error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		l.normalize()
		if p.SeedFrom != "" {
			seedOutboxChannel(&l, p.Surface, p.SeedFrom, now)
		}
		// Only an intent still this pass's own is its receipt: one a newer
		// pass superseded meanwhile is that pass's to settle.
		owned := removeOwnedOutboxIntents(&l, p.Surface, res.Intents)
		for id := range owned {
			clearOlderOutboxIntents(&l, p.Surface, id, now)
		}
		applyOutboxCommit(&l, p.Surface, p.Candidates, func(id string) bool { return owned[id] }, p.Cursor, p.ReplaceActive, now)
		outboxFault("commit-before-save")
		return saveOutboxLedgerLocked(l)
	})
	if err != nil {
		return res, fmt.Errorf("delivered, but recording the receipt failed (held for reconciliation): %w", err)
	}
	outboxFault("commit-saved")
	return res, nil
}

// outboxItemState is what the ledger says about one item on one channel: its
// receipted report and its intent, the two things its classification reads.
type outboxItemState struct {
	entry    OutboxEntry
	hasEntry bool
	intents  []OutboxIntent
}

func outboxItemStateOf(l OutboxLedger, surface, itemID string) outboxItemState {
	var st outboxItemState
	st.entry, st.hasEntry = l.Channels[surface].Entries[itemID]
	st.intents = outboxIntentsFor(l, surface, itemID)
	return st
}

// sameAs reports whether two states classify a candidate alike: the same
// receipted content and the same intents. Repeat bookkeeping (last reported,
// day count) does not matter.
func (a outboxItemState) sameAs(b outboxItemState) bool {
	if a.hasEntry != b.hasEntry || len(a.intents) != len(b.intents) {
		return false
	}
	if a.hasEntry && (a.entry.LastReportedStatus != b.entry.LastReportedStatus || a.entry.ContentHash != b.entry.ContentHash) {
		return false
	}
	for i := range a.intents {
		if !a.intents[i].sameRecord(b.intents[i]) {
			return false
		}
	}
	return true
}

// newerThan reports whether s holds, from after now, content other than
// cand's: a pass that read its inputs later than this one reported or
// attempted it (even as a repeat), so cand may be stale.
func (s outboxItemState) newerThan(cand OutboxCandidate, now time.Time) bool {
	if s.hasEntry && s.entry.LastReportedAt.After(now) &&
		(s.entry.LastReportedStatus != cand.Status || s.entry.ContentHash != cand.ContentHash) {
		return true
	}
	return slices.ContainsFunc(s.intents, func(in OutboxIntent) bool { return in.RecordedAt.After(now) && !in.matches(cand) })
}

// classify checks that the ledger still says, for every candidate, what the
// payload was classified against (the basis), and returns the intents to
// record for the candidates it announces. It refuses, recording nothing, when
// an item's state changed since the render (errOutboxStale: re-render), or
// when a pass with newer inputs recorded other content for it
// (errOutboxSuperseded: re-read the inputs).
func (p outboxPass) classify(fresh OutboxLedger, now time.Time) ([]OutboxIntent, error) {
	var intents []OutboxIntent
	var stale, superseded, held []string
	recordedAt := outboxIntentTime(now)
	for _, cand := range p.Candidates {
		if cand.ItemID == "" {
			continue
		}
		f := evaluateOutboxCandidate(fresh, p.Surface, cand, now)
		fs := outboxItemStateOf(fresh, p.Surface, cand.ItemID)
		if p.Basis == nil {
			switch {
			case fs.newerThan(cand, now):
				superseded = append(superseded, cand.ItemID)
			case f.Delta == OutboxDeltaHeld:
				held = append(held, cand.ItemID)
			case outboxAnnounces(f.Delta):
				intents = append(intents, OutboxIntent{Surface: p.Surface, ItemID: cand.ItemID, Status: cand.Status, ContentHash: cand.ContentHash, RecordedAt: recordedAt})
			}
			continue
		}
		// A classification reads only the item's entry and intent, so with
		// both unchanged since the render the payload classified it as the
		// ledger does now.
		// A record newer than this pass's inputs means they are stale, whether
		// it landed before the basis was read or after.
		bs := outboxItemStateOf(*p.Basis, p.Surface, cand.ItemID)
		switch {
		case fs.newerThan(cand, now):
			superseded = append(superseded, cand.ItemID)
		case !bs.sameAs(fs):
			stale = append(stale, cand.ItemID)
		case outboxAnnounces(f.Delta):
			intents = append(intents, OutboxIntent{Surface: p.Surface, ItemID: cand.ItemID, Status: cand.Status, ContentHash: cand.ContentHash, RecordedAt: recordedAt})
		}
	}
	if len(superseded) > 0 {
		return nil, &outboxRetryError{kind: errOutboxSuperseded, surface: p.Surface, items: superseded}
	}
	if len(stale) > 0 {
		return nil, &outboxRetryError{kind: errOutboxStale, surface: p.Surface, items: stale}
	}
	if len(held) > 0 {
		return nil, &outboxRetryError{kind: errOutboxHeld, surface: p.Surface, items: held}
	}
	return intents, nil
}

// seedOutboxChannel starts channel, the first time it is used, from a copy of
// from's entries and cursor (or empty when from does not exist either), so a
// destination given its own channel does not announce again everything its
// shared predecessor already reported. It reports whether it created
// channel. A seeded channel is saved even when the pass then fails, so it is
// seeded exactly once.
func seedOutboxChannel(l *OutboxLedger, channel, from string, now time.Time) bool {
	l.normalize()
	if _, ok := l.Channels[channel]; ok {
		return false
	}
	src := l.Channels[from]
	entries := make(map[string]OutboxEntry, len(src.Entries))
	for k, v := range src.Entries {
		entries[k] = v
	}
	l.Channels[channel] = OutboxSurfaceState{Cursor: src.Cursor, UpdatedAt: now, Entries: entries}
	return true
}

// seededOutboxView is l with channel seeded from from, as a pass with
// SeedFrom will see it: the basis a payload for channel is rendered from.
func seededOutboxView(l OutboxLedger, channel, from string, now time.Time) OutboxLedger {
	l.normalize()
	if _, ok := l.Channels[channel]; ok || from == "" {
		return l
	}
	view := OutboxLedger{Version: l.Version, Channels: make(map[string]OutboxSurfaceState, len(l.Channels)+1)}
	for k, v := range l.Channels {
		view.Channels[k] = v
	}
	seedOutboxChannel(&view, channel, from, now)
	return view
}

// outboxReceiptSource is a qualified destination: one that keeps durable
// receiver-side evidence of the effect IDs it received. OutboxReceipts
// reports, for each effect ID it can vouch for, true when it has received
// that effect, and false only when it has not and would drop a late arrival
// of the original send (it deduplicates by effect ID, or has fenced the ID).
// An ID it cannot vouch for is omitted and stays held. A destination without
// one (the desk view's reader, desktop notifications, Slack) is unqualified:
// only the operator settles its held deliveries.
type outboxReceiptSource interface {
	OutboxReceipts(effectIDs []string) (map[string]bool, error)
}

// reconcileOutboxReceipts settles surface's held deliveries from a qualified
// destination's evidence: a received effect is recorded as delivered, one
// the destination vouches it does not have is released for the next pass to
// send once, and anything else stays held. The destination is asked outside
// the ledger lock; an intent that changed meanwhile is left alone. Run it
// before loading the basis a payload is rendered from.
func reconcileOutboxReceipts(surface string, src outboxReceiptSource, now time.Time) (received, released int, err error) {
	if src == nil {
		return 0, 0, nil
	}
	l, err := loadOutboxLedger()
	if err != nil {
		return 0, 0, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = outboxIntentTime(now)
	// An intent younger than the grace may belong to a pass still delivering.
	held := slices.DeleteFunc(outboxIntents(l, surface), func(in OutboxIntent) bool { return now.Sub(in.RecordedAt) < outboxReceiptGrace })
	if len(held) == 0 {
		return 0, 0, nil
	}
	ids := make([]string, len(held))
	for i, in := range held {
		ids[i] = in.EffectID()
	}
	got, err := src.OutboxReceipts(ids)
	if err != nil {
		return 0, 0, err
	}
	err = withOutboxLedgerLock(func() error {
		cur, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		cur.normalize()
		received, released = applyOutboxReceipts(&cur, surface, held, got, now)
		if received+released == 0 {
			return nil
		}
		return saveOutboxLedgerLocked(cur)
	})
	if err != nil {
		return 0, 0, err
	}
	if received+released > 0 {
		_ = appendJournal(journalRecord{At: now, Kind: journalOutbox, Class: -1, Action: "receiver evidence",
			Text: fmt.Sprintf("%s: %d received, %d released for one resend", surface, received, released)})
	}
	return received, released, nil
}

// applyOutboxReceipts settles, in l, each held intent the destination vouched
// for and that is still the same record.
func applyOutboxReceipts(l *OutboxLedger, surface string, held []OutboxIntent, got map[string]bool, now time.Time) (received, released int) {
	for _, in := range held {
		has, vouched := got[in.EffectID()]
		if live, ok := outboxIntentRecord(*l, in); !vouched || !ok || !live.sameRecord(in) {
			continue
		}
		if !has {
			releaseOutboxForRedelivery(l, in)
			released++
			continue
		}
		deleteOutboxIntent(l, in)
		clearOlderOutboxIntents(l, surface, in.ItemID, in.RecordedAt)
		received++
		recordOutboxIntentDelivered(l, in, now)
	}
	return received, released
}

// recordOutboxIntentDelivered records in's effect as reported on its channel,
// first reported when the intent was recorded.
func recordOutboxIntentDelivered(l *OutboxLedger, in OutboxIntent, now time.Time) {
	ch := l.Channels[in.Surface]
	if ch.Entries == nil {
		ch.Entries = map[string]OutboxEntry{}
	}
	e := in.entry()
	e.LastReportedAt = now
	e.DayCount = outboxDayCount(e.FirstReportedAt, now, 1)
	ch.Entries[in.ItemID] = e
	ch.UpdatedAt = now
	l.Channels[in.Surface] = ch
}

// releaseOutboxIntents undoes a pass's intents after its delivery definitely
// failed. Any other unconfirmed delivery of the same item stays held.
func releaseOutboxIntents(surface string, owned []OutboxIntent) error {
	if len(owned) == 0 {
		return nil
	}
	return withOutboxLedgerLock(func() error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		l.normalize()
		if len(removeOwnedOutboxIntents(&l, surface, owned)) == 0 {
			return nil
		}
		return saveOutboxLedgerLocked(l)
	})
}

// releaseOutboxForRedelivery drops in's held intent so the next pass
// announces its content in full: when the receipted entry already has that
// content (a change back after an unconfirmed delivery of other content),
// the entry goes too, or the next pass would read a reminder.
func releaseOutboxForRedelivery(l *OutboxLedger, in OutboxIntent) {
	deleteOutboxIntent(l, in)
	ch := l.Channels[in.Surface]
	if e, ok := ch.Entries[in.ItemID]; ok && e.LastReportedStatus == in.Status && e.ContentHash == in.ContentHash {
		delete(ch.Entries, in.ItemID)
		l.Channels[in.Surface] = ch
	}
}

// applyOutboxCommit advances surface's entries and delivery cursor in l.
// announced reports which candidates the delivered payload announced in
// full; only those, and unchanged repeats, are recorded as reported. A held
// candidate, or one the payload did not announce, keeps whatever entry it
// had. When replaceActive is true (a full render), entries and held intents
// of items not among candidates are pruned; when false (a partial paged
// delta), candidates merge into existing entries and the cursor advances
// monotonically.
func applyOutboxCommit(l *OutboxLedger, surface string, candidates []OutboxCandidate, announced func(string) bool, cursor string, replaceActive bool, now time.Time) OutboxSurfaceState {
	l.normalize()
	prev := l.Channels[surface]
	nextEntries := map[string]OutboxEntry{}
	for k, v := range prev.Entries {
		// A full render prunes entries for items it does not list, but never
		// one a pass with newer inputs recorded meanwhile.
		if !replaceActive || v.LastReportedAt.After(now) {
			nextEntries[k] = v
		}
	}
	active := make(map[string]bool, len(candidates))
	for _, cand := range candidates {
		if cand.ItemID == "" {
			continue
		}
		active[cand.ItemID] = true
		eval := evaluateOutboxCandidate(*l, surface, cand, now)
		pe, hasPrev := prev.Entries[cand.ItemID]
		newer := hasPrev && pe.LastReportedAt.After(now)
		switch {
		case outboxAnnounces(eval.Delta) && announced(cand.ItemID):
			// This pass's own receipt: no newer pass announced the item, or
			// its intent would have replaced this one. Kept even if the clock
			// stepped back past the previous record.
			// FirstReportedAt stays this pass's time (it names the effect);
			// only LastReportedAt keeps the newer record's.
			e := eval.NextEntry
			if newer {
				e.LastReportedAt = pe.LastReportedAt
			}
			nextEntries[cand.ItemID] = e
		case newer:
			nextEntries[cand.ItemID] = pe // a newer pass's record stands
		case eval.Delta == OutboxDeltaRepeat:
			nextEntries[cand.ItemID] = eval.NextEntry
		case hasPrev:
			nextEntries[cand.ItemID] = pe
		}
	}
	if replaceActive {
		pruneVanishedOutboxIntents(l, surface, active, now)
	}
	nextCursor := prev.Cursor
	if cursor != "" && (nextCursor == "" || cursor > nextCursor) {
		nextCursor = cursor
	}
	updated := OutboxSurfaceState{
		Cursor:    nextCursor,
		UpdatedAt: now,
		Entries:   nextEntries,
	}
	l.Channels[surface] = updated
	return updated
}

// Outbox delivery states for the read-only receipt interface.
const (
	// OutboxDeliveryDelivered is a receipted effect: its delivery returned
	// nil and the ledger records it as the item's last report.
	OutboxDeliveryDelivered = "delivered"
	// OutboxDeliveryHeld is an intent without a receipt: the delivery may or
	// may not have reached the sink. It is never treated as delivered.
	OutboxDeliveryHeld = "held"
)

// OutboxEvidenceSenderLedger labels a delivered record: the sender's own
// ledger says its delivery call returned nil (or a receiver or the operator
// later settled it, which the journal records). It is evidence of what this
// process saw, kept in the same store as everything else, not independent
// proof of what reached a sink.
const OutboxEvidenceSenderLedger = "sender_ledger"

// OutboxDeliveryRecord is one effect's delivery state on a delivery channel
// (a surface, or a surface's destination such as "digest/slack"): the
// read-only receipt interface restore and recovery checks build on.
type OutboxDeliveryRecord struct {
	Surface     string    `json:"surface"`
	ItemID      string    `json:"item_id"`
	Status      string    `json:"status"`
	ContentHash string    `json:"content_hash"`
	EffectID    string    `json:"effect_id"`
	State       string    `json:"state"`
	Evidence    string    `json:"evidence,omitempty"`
	At          time.Time `json:"at"`
}

// Digest destinations each settle their own deliveries.
const (
	OutboxDestStdout  = "stdout"
	OutboxDestDesktop = "desktop"
	OutboxDestSlack   = "slack"
)

// outboxDigestChannel is the delivery channel for one digest destination.
func outboxDigestChannel(dest string) string { return OutboxSurfaceDigest + "/" + dest }

// outboxDeliveryChannels are the channels that make external deliveries
// (and so can hold one), in display order.
var outboxDeliveryChannels = []string{
	OutboxSurfaceDesk,
	outboxDigestChannel(OutboxDestStdout), outboxDigestChannel(OutboxDestDesktop), outboxDigestChannel(OutboxDestSlack),
}

// outboxChannelMatches reports whether channel is filter: equal to it, or
// one of its destinations ("digest" matches "digest/slack"). "" matches all.
func outboxChannelMatches(channel, filter string) bool {
	return filter == "" || channel == filter || strings.HasPrefix(channel, filter+"/")
}

// outboxDeliveryRecords lists l's receipted and held effects on surface (all
// surfaces when surface is ""), sorted by surface, item and state. It reads
// only l.
func outboxDeliveryRecords(l OutboxLedger, surface string) []OutboxDeliveryRecord {
	var out []OutboxDeliveryRecord
	for ch, st := range l.Channels {
		// Only channels that deliver have receipts; the digest's render
		// channel records what digest.md showed.
		if !slices.Contains(outboxDeliveryChannels, ch) || !outboxChannelMatches(ch, surface) {
			continue
		}
		for id, e := range st.Entries {
			if e.ItemID == "" {
				e.ItemID = id
			}
			out = append(out, OutboxDeliveryRecord{
				Surface: ch, ItemID: e.ItemID, Status: e.LastReportedStatus, ContentHash: e.ContentHash,
				EffectID: outboxEffectID(ch, e.ItemID, e.LastReportedStatus, e.ContentHash, e.FirstReportedAt),
				State:    OutboxDeliveryDelivered, Evidence: OutboxEvidenceSenderLedger, At: e.FirstReportedAt,
			})
		}
	}
	for ch := range l.Channels {
		s, ok := strings.CutPrefix(ch, outboxIntentChannelPrefix)
		if !ok || !outboxChannelMatches(s, surface) {
			continue
		}
		for _, in := range outboxIntents(l, s) {
			out = append(out, OutboxDeliveryRecord{
				Surface: s, ItemID: in.ItemID, Status: in.Status, ContentHash: in.ContentHash,
				EffectID: in.EffectID(), State: OutboxDeliveryHeld, At: in.RecordedAt,
			})
		}
	}
	slices.SortFunc(out, func(a, b OutboxDeliveryRecord) int {
		return cmpStrings(a.Surface, b.Surface, a.ItemID, b.ItemID, a.State, b.State)
	})
	return out
}

func cmpStrings(pairs ...string) int {
	for i := 0; i+1 < len(pairs); i += 2 {
		if c := strings.Compare(pairs[i], pairs[i+1]); c != 0 {
			return c
		}
	}
	return 0
}

// listOutboxDeliveries loads the ledger read-only and lists its effects on
// surface and its destinations ("" for all).
func listOutboxDeliveries(surface string) ([]OutboxDeliveryRecord, error) {
	l, err := loadOutboxLedger()
	if err != nil {
		return nil, err
	}
	return outboxDeliveryRecords(l, surface), nil
}

// listOutboxHeld is the held (unconfirmed) effects on surface ("" for all).
func listOutboxHeld(surface string) ([]OutboxDeliveryRecord, error) {
	recs, err := listOutboxDeliveries(surface)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(recs, func(r OutboxDeliveryRecord) bool { return r.State != OutboxDeliveryHeld }), nil
}

// Reconciliation outcomes for a held delivery.
const (
	// outboxReconcileDelivered: the operator confirms the payload arrived;
	// the held effect is recorded as reported at its intent time.
	outboxReconcileDelivered = "delivered"
	// outboxReconcileRedeliver: the operator confirms it did not arrive; the
	// intent is dropped and the next pass announces the item in full.
	outboxReconcileRedeliver = "redeliver"
)

// reconcileOutboxIntent settles itemID's held delivery on surface, the one
// whose effect ID starts with effectPrefix when the item holds several. An
// event (a digest change line) cannot be redelivered: it is recomputed only
// until the digest's baseline moves, so it can only be confirmed.
func reconcileOutboxIntent(surface, itemID, outcome, effectPrefix string, now time.Time) (OutboxIntent, error) {
	if !slices.Contains(outboxDeliveryChannels, surface) {
		return OutboxIntent{}, fmt.Errorf("outbox reconcile: %q: want one of %s", surface, strings.Join(outboxDeliveryChannels, ", "))
	}
	if outcome != outboxReconcileDelivered && outcome != outboxReconcileRedeliver {
		return OutboxIntent{}, fmt.Errorf("outbox reconcile: outcome %q: want --delivered or --redeliver", outcome)
	}
	if outcome == outboxReconcileRedeliver && isOutboxEventID(itemID) {
		return OutboxIntent{}, fmt.Errorf("outbox reconcile: %s is a change line, which can't be sent again; its text is in `quartermaster outbox held`; confirm it with --delivered", itemID)
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = outboxIntentTime(now)
	var got OutboxIntent
	err := withOutboxLedgerLock(func() error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		l.normalize()
		in, err := pickOutboxIntent(l, surface, itemID, effectPrefix)
		if err != nil {
			return err
		}
		if now.Sub(in.RecordedAt) < outboxReceiptGrace {
			return fmt.Errorf("outbox reconcile: %s on %s was recorded %s ago and may still be delivering; try again shortly", itemID, surface, now.Sub(in.RecordedAt).Round(time.Second))
		}
		got = in
		if outcome == outboxReconcileDelivered {
			deleteOutboxIntent(&l, in)
			clearOlderOutboxIntents(&l, surface, itemID, in.RecordedAt)
			recordOutboxIntentDelivered(&l, in, now)
		} else {
			releaseOutboxForRedelivery(&l, in)
		}
		return saveOutboxLedgerLocked(l)
	})
	if err != nil {
		return OutboxIntent{}, err
	}
	_ = appendJournal(journalRecord{At: now, Kind: journalOutbox, Class: -1, Action: "reconcile " + outcome,
		Text: fmt.Sprintf("%s %s effect %s", surface, itemID, got.EffectID())})
	return got, nil
}

// pickOutboxIntent is the one held delivery of itemID on surface that
// reconciliation settles: the only one, or the one whose effect ID starts
// with effectPrefix.
func pickOutboxIntent(l OutboxLedger, surface, itemID, effectPrefix string) (OutboxIntent, error) {
	ins := outboxIntentsFor(l, surface, itemID)
	if len(ins) == 0 {
		return OutboxIntent{}, fmt.Errorf("outbox reconcile: no held delivery for %s on %s", itemID, surface)
	}
	if effectPrefix != "" {
		ins = slices.DeleteFunc(ins, func(in OutboxIntent) bool { return !strings.HasPrefix(in.EffectID(), effectPrefix) })
		if len(ins) == 0 {
			return OutboxIntent{}, fmt.Errorf("outbox reconcile: %s on %s holds no delivery with effect %s: list it again with `quartermaster outbox held`", itemID, surface, effectPrefix)
		}
	}
	if len(ins) > 1 {
		return OutboxIntent{}, fmt.Errorf("outbox reconcile: %s on %s holds %d deliveries; pick one with --effect (quartermaster outbox held)", itemID, surface, len(ins))
	}
	return ins[0], nil
}

func init() {
	registerCommand(registeredCommand{
		Name:  "outbox",
		Usage: "held [--surface S] [--json] | reconcile <desk|digest/DEST> <item-id> --delivered|--redeliver [--effect E]",
		Run:   outboxCmd,
	})
}

const outboxUsage = "usage: quartermaster outbox held [--surface desk|digest|digest/DEST] [--json]\n       quartermaster outbox reconcile <desk|digest/stdout|digest/desktop|digest/slack> <item-id> --delivered|--redeliver [--effect E]"

func outboxCmd(env commandEnv, args []string) error {
	if len(args) == 0 {
		return errors.New(outboxUsage)
	}
	switch args[0] {
	case "held":
		return outboxHeldCmd(env, args[1:])
	case "reconcile":
		return outboxReconcileCmd(env, args[1:])
	}
	return fmt.Errorf("unknown outbox command %q\n%s", args[0], outboxUsage)
}

func outboxHeldCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("outbox held", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	surface := fs.String("surface", "", "desk, digest, or a digest destination")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return errors.New(outboxUsage)
	}
	if *surface != "" && *surface != OutboxSurfaceDigest && !slices.Contains(outboxDeliveryChannels, *surface) {
		return fmt.Errorf("outbox held: --surface %q: want digest or one of %s", *surface, strings.Join(outboxDeliveryChannels, ", "))
	}
	held, err := listOutboxHeld(*surface)
	if err != nil {
		return err
	}
	if *asJSON {
		if held == nil {
			held = []OutboxDeliveryRecord{}
		}
		b, err := json.MarshalIndent(held, "", "  ")
		if err != nil {
			return err
		}
		_, err = env.Stdout.Write(append(b, '\n'))
		return err
	}
	if len(held) == 0 {
		_, err := io.WriteString(env.Stdout, "No held outbox deliveries.\n")
		return err
	}
	tw := tabwriter.NewWriter(env.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SURFACE\tITEM\tEFFECT\tSINCE\tSTATUS")
	for _, r := range held {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Surface, r.ItemID, r.EffectID[:12], r.At.Format(time.RFC3339), oneLine(r.Status))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err = io.WriteString(env.Stdout, "\nEach may or may not have reached its sink. Settle one with\n`quartermaster outbox reconcile <surface> <item> --delivered` (it arrived) or `--redeliver` (it did not);\nadd `--effect <EFFECT>` to settle it only if it is still that delivery.\n")
	return err
}

func outboxReconcileCmd(env commandEnv, args []string) error {
	fs := flag.NewFlagSet("outbox reconcile", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	delivered := fs.Bool("delivered", false, "the held delivery arrived")
	redeliver := fs.Bool("redeliver", false, "the held delivery did not arrive; announce it again")
	effect := fs.String("effect", "", "settle it only if its effect id starts with this")
	// Flags may come before, between or after the positionals; after "--"
	// everything is positional, so an item id may start with "-".
	var pos []string
	for len(args) > 0 {
		if args[0] == "--" {
			pos = append(pos, args[1:]...)
			break
		}
		if strings.HasPrefix(args[0], "-") {
			n := 1
			if (args[0] == "--effect" || args[0] == "-effect") && len(args) > 1 {
				n = 2
			}
			if err := fs.Parse(args[:n]); err != nil {
				return errors.New(outboxUsage)
			}
			args = args[n-1:]
		} else {
			pos = append(pos, args[0])
		}
		args = args[1:]
	}
	if len(pos) != 2 || *delivered == *redeliver {
		return errors.New(outboxUsage)
	}
	// Whether a notification reached the operator is the operator's to say.
	if layer2Caller(env.Getenv) {
		return fmt.Errorf("%w: `quartermaster outbox reconcile` settles whether a delivery reached %s; leave it to them", errLayer2Operator, env.Cfg.operatorName())
	}
	outcome := outboxReconcileDelivered
	if *redeliver {
		outcome = outboxReconcileRedeliver
	}
	in, err := reconcileOutboxIntent(pos[0], pos[1], outcome, *effect, time.Time{})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(env.Stdout, "%s %s: %s (effect %s)\n", in.Surface, in.ItemID, outboxReconcileResult(outcome, in.Surface), in.EffectID()[:16])
	return err
}

// outboxReconcileResult says what a reconciliation did.
func outboxReconcileResult(outcome, surface string) string {
	switch {
	case outcome == outboxReconcileDelivered:
		return "recorded as delivered"
	case surface == OutboxSurfaceDesk:
		return "released; the next desk view announces it again (a desk delta does not go back past its cursor)"
	}
	return "released; the next pass announces it again"
}
