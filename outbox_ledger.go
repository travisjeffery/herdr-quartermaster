package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

const (
	outboxLedgerVersion    = 1
	outboxLedgerFile       = "outbox-ledger.json"
	outboxLedgerLockFile   = "outbox-ledger.lock"
	outboxCursorTimeFormat = "2006-01-02T15:04:05.000000000Z"

	OutboxSurfaceDesk   = "desk"
	OutboxSurfaceDigest = "digest"

	OutboxDeltaNew     = "new"
	OutboxDeltaChanged = "changed"
	OutboxDeltaRepeat  = "repeat"
	// OutboxDeltaHeld is an item whose earlier delivery is unconfirmed
	// (outbox_intent.go): listed collapsed, never announced in full again
	// until reconciled.
	OutboxDeltaHeld = "held"
	// OutboxDeltaWithheld is an item listed collapsed because the ledger
	// could not be read: announcing it in full might repeat an earlier
	// announcement.
	OutboxDeltaWithheld = "withheld"
)

// OutboxEntry tracks what was last confirmed-reported for one item on one
// delivery channel/surface.
type OutboxEntry struct {
	ItemID             string    `json:"item_id"`
	LastReportedStatus string    `json:"last_reported_status"`
	FirstReportedAt    time.Time `json:"first_reported_at"`
	LastReportedAt     time.Time `json:"last_reported_at"`
	DayCount           int       `json:"day_count"`
	ContentHash        string    `json:"content_hash"`
}

// OutboxSurfaceState holds the delivery cursor and per-item ledger entries
// for one delivery surface ("desk" or "digest").
type OutboxSurfaceState struct {
	Cursor    string                 `json:"cursor,omitempty"`
	UpdatedAt time.Time              `json:"updated_at,omitzero"`
	Entries   map[string]OutboxEntry `json:"entries"`
}

// OutboxLedger is persisted atomically under flock at
// <state>/outbox-ledger.json.
type OutboxLedger struct {
	Version  int                           `json:"version"`
	Channels map[string]OutboxSurfaceState `json:"channels"`
}

// OutboxCandidate is the current semantic state of an item about to be
// surfaced on a channel, prior to delta classification or delivery commit.
type OutboxCandidate struct {
	ItemID      string
	Status      string
	ContentHash string
}

// OutboxEvaluation is the read-only delta classification of one candidate
// against a loaded OutboxLedger snapshot.
type OutboxEvaluation struct {
	ItemID       string
	Delta        string // OutboxDeltaNew, OutboxDeltaChanged, OutboxDeltaRepeat, or OutboxDeltaHeld
	DayCount     int    // >= 1
	StillWaiting string // "still waiting, day N" for OutboxDeltaRepeat, "delivery unconfirmed ..." for OutboxDeltaHeld
	NextEntry    OutboxEntry
}

var outboxLedgerMu sync.Mutex

func outboxLedgerPath() string     { return filepath.Join(stateDir(), outboxLedgerFile) }
func outboxLedgerLockPath() string { return filepath.Join(stateDir(), outboxLedgerLockFile) }

func newOutboxLedger() OutboxLedger {
	return OutboxLedger{
		Version:  outboxLedgerVersion,
		Channels: map[string]OutboxSurfaceState{},
	}
}

func (l *OutboxLedger) normalize() {
	if l.Version == 0 {
		l.Version = outboxLedgerVersion
	}
	if l.Channels == nil {
		l.Channels = map[string]OutboxSurfaceState{}
	}
	for k, ch := range l.Channels {
		if ch.Entries == nil {
			ch.Entries = map[string]OutboxEntry{}
			l.Channels[k] = ch
		}
	}
}

// outboxLedgerExists checks read-only whether outbox-ledger.json exists on
// disk without creating directories or lock files.
func outboxLedgerExists() bool {
	if rt, ok, err := openRuntimePG(context.Background()); err == nil && ok {
		l, lerr := rt.ops.LoadOutboxLedger(context.Background())
		return lerr == nil && len(l.Channels) > 0
	} else if err != nil {
		return false
	}
	_, err := os.Lstat(outboxLedgerPath())
	return err == nil
}

// loadOutboxLedger reads <state>/outbox-ledger.json strictly read-only. A
// missing file returns an empty ledger and nil error without creating any
// files or directories.
func loadOutboxLedger() (OutboxLedger, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return newOutboxLedger(), err
	} else if ok {
		sl, lerr := rt.ops.LoadOutboxLedger(context.Background())
		if lerr != nil {
			return newOutboxLedger(), lerr
		}
		l, cerr := storeConvert[OutboxLedger](sl)
		if cerr != nil {
			return newOutboxLedger(), cerr
		}
		l.normalize()
		return l, nil
	}
	b, err := os.ReadFile(outboxLedgerPath())
	if errors.Is(err, fs.ErrNotExist) {
		return newOutboxLedger(), nil
	}
	if err != nil {
		return newOutboxLedger(), err
	}
	var l OutboxLedger
	if err := json.Unmarshal(b, &l); err != nil {
		return newOutboxLedger(), fmt.Errorf("parse %s: %w", outboxLedgerFile, err)
	}
	l.normalize()
	return l, nil
}

// withOutboxLedgerLock serializes in-process and cross-process mutations to
// outbox-ledger.json. Never invoke slow network calls or subprocesses inside fn.
func withOutboxLedgerLock(fn func() error) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		return rt.withAdvisoryLock(context.Background(), "outbox-ledger", fn)
	}
	outboxLedgerMu.Lock()
	defer outboxLedgerMu.Unlock()
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	lf, err := os.OpenFile(outboxLedgerLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := lf.Chmod(0o600); err != nil {
		return err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock %s: %w", outboxLedgerLockFile, err)
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// saveOutboxLedgerLocked atomically writes l to outbox-ledger.json with 0600
// permissions and fsyncs both the temp file and parent directory. Caller holds
// the outbox ledger lock.
func saveOutboxLedgerLocked(l OutboxLedger) error {
	l.normalize()
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sl, cerr := storeConvert[store.OutboxLedger](l)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SaveOutboxLedger(context.Background(), sl)
	}
	path := outboxLedgerPath()
	dir := filepath.Dir(path)
	if len(l.Channels) == 0 {
		return removeOutboxLedgerFile(path)
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(dir, ".outbox-ledger-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// removeOutboxLedgerFile deletes an emptied ledger: an empty ledger is no
// ledger, so a released delivery intent leaves no file behind when there was
// none before it.
func removeOutboxLedgerFile(path string) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// outboxDayCount computes the 1-based waiting day count from firstReported to
// now, clamping monotonically at prevDayCount and at least 1.
func outboxDayCount(firstReported, now time.Time, prevDayCount int) int {
	if firstReported.IsZero() || now.IsZero() {
		return max(1, prevDayCount)
	}
	elapsed := now.Sub(firstReported)
	if elapsed < 0 {
		elapsed = 0
	}
	days := int(elapsed/(24*time.Hour)) + 1
	if days < 1 {
		days = 1
	}
	if prevDayCount > days {
		days = prevDayCount
	}
	return days
}

// outboxContentHash returns a deterministic SHA-256 hex digest of v.
func outboxContentHash(v any) string {
	b, err := canonicalJSON(v)
	if err != nil {
		b, err = json.Marshal(v)
		if err != nil {
			b = []byte(fmt.Sprintf("%#v", v))
		}
	}
	return sha256Hex(b)
}

// evaluateOutboxCandidate classifies cand against ledger for surface at now
// without mutating ledger.
func evaluateOutboxCandidate(ledger OutboxLedger, surface string, cand OutboxCandidate, now time.Time) OutboxEvaluation {
	return evaluateOutboxCandidateIntents(ledger.Channels[surface], outboxIntentsFor(ledger, surface, cand.ItemID), cand, now)
}

// evaluateOutboxCandidateIntents is evaluateOutboxCandidate using pre-indexed
// channel state and item intents, avoiding per-candidate intent channel scans.
func evaluateOutboxCandidateIntents(ch OutboxSurfaceState, intents []OutboxIntent, cand OutboxCandidate, now time.Time) OutboxEvaluation {
	if !now.IsZero() {
		now = now.UTC()
	}
	prev, ok := ch.Entries[cand.ItemID]
	hasIntent := len(intents) > 0
	if i := slices.IndexFunc(intents, func(in OutboxIntent) bool { return in.matches(cand) }); i >= 0 {
		// An earlier pass recorded the intent to announce exactly this and
		// never recorded a receipt: whether it arrived is unknown.
		days := outboxDayCount(intents[i].RecordedAt, now, 1)
		return OutboxEvaluation{
			ItemID:       cand.ItemID,
			Delta:        OutboxDeltaHeld,
			DayCount:     days,
			StillWaiting: outboxHeldWaiting(days),
			NextEntry:    prev,
		}
	}
	// Content back to what was last receipted, after an unconfirmed delivery
	// of other content: the sink may hold that other content last, so this is
	// a change to announce, not a reminder.
	revertedPastHeld := hasIntent && ok && prev.LastReportedStatus == cand.Status && prev.ContentHash == cand.ContentHash
	if !ok {
		return OutboxEvaluation{
			ItemID:   cand.ItemID,
			Delta:    OutboxDeltaNew,
			DayCount: 1,
			NextEntry: OutboxEntry{
				ItemID:             cand.ItemID,
				LastReportedStatus: cand.Status,
				FirstReportedAt:    now,
				LastReportedAt:     now,
				DayCount:           1,
				ContentHash:        cand.ContentHash,
			},
		}
	}
	if prev.LastReportedStatus != cand.Status || prev.ContentHash != cand.ContentHash || revertedPastHeld {
		return OutboxEvaluation{
			ItemID:   cand.ItemID,
			Delta:    OutboxDeltaChanged,
			DayCount: 1,
			NextEntry: OutboxEntry{
				ItemID:             cand.ItemID,
				LastReportedStatus: cand.Status,
				FirstReportedAt:    now,
				LastReportedAt:     now,
				DayCount:           1,
				ContentHash:        cand.ContentHash,
			},
		}
	}
	first := prev.FirstReportedAt
	if first.IsZero() {
		first = prev.LastReportedAt
	}
	if first.IsZero() {
		first = now
	}
	days := outboxDayCount(first, now, prev.DayCount)
	return OutboxEvaluation{
		ItemID:       cand.ItemID,
		Delta:        OutboxDeltaRepeat,
		DayCount:     days,
		StillWaiting: fmt.Sprintf("still waiting, day %d", days),
		NextEntry: OutboxEntry{
			ItemID:             cand.ItemID,
			LastReportedStatus: cand.Status,
			FirstReportedAt:    first,
			LastReportedAt:     now,
			DayCount:           days,
			ContentHash:        cand.ContentHash,
		},
	}
}

// commitOutboxSurface atomically advances surface's entries and delivery cursor
// under lock, for a render that made no external delivery (nothing for an
// intent to protect). Every candidate not held by an unconfirmed delivery is
// recorded as reported. When replaceActive is true (full surface render),
// entries not in candidates are pruned; when false (partial paged delta),
// candidates merge into existing entries and cursor advances monotonically.
func commitOutboxSurface(surface string, candidates []OutboxCandidate, cursor string, replaceActive bool, now time.Time) (OutboxSurfaceState, error) {
	if !now.IsZero() {
		now = outboxIntentTime(now)
	}
	var updated OutboxSurfaceState
	err := withOutboxLedgerLock(func() error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		updated = applyOutboxCommit(&l, surface, candidates, func(string) bool { return true }, cursor, replaceActive, now)
		return saveOutboxLedgerLocked(l)
	})
	return updated, err
}

// deliverAndCommitOutbox delivers a payload that announces every candidate
// not already reported, recording a delivery intent for each before deliver
// runs and the ledger entries and delivery cursor (the receipt) only after
// deliver returns nil. A crash in between leaves the items held rather than
// announced twice; a candidate already held refuses with errOutboxHeld
// before delivering. Callers that render against a ledger snapshot use
// outboxPass with a Basis instead.
func deliverAndCommitOutbox(surface string, candidates []OutboxCandidate, cursor string, replaceActive bool, now time.Time, deliver func() error) error {
	_, err := outboxPass{
		Surface: surface, Candidates: candidates, Cursor: cursor, ReplaceActive: replaceActive, Now: now,
	}.run(deliver)
	return err
}

// digestItemOutboxCandidate builds the deterministic ledger identity and
// content hash for one digest item without wall-clock-relative strings.
func digestItemOutboxCandidate(it DigestItem) OutboxCandidate {
	status := strings.ToLower(strings.ReplaceAll(it.Section.String(), " ", "_"))
	if it.Section == SecNeedsYou {
		if it.Parked {
			status = "parked:" + it.parkedKind
		} else {
			status = "needs_you:" + string(it.State.Waiting)
		}
	}
	type prDigest struct {
		Number         int    `json:"number"`
		URL            string `json:"url"`
		State          string `json:"state"`
		IsDraft        bool   `json:"is_draft"`
		ReviewDecision string `json:"review_decision"`
		HeadSHA        string `json:"head_sha"`
		MergeState     string `json:"merge_state"`
		Mergeable      string `json:"mergeable"`
		Checks         string `json:"checks"`
	}
	var prd *prDigest
	if it.PR != nil {
		prd = &prDigest{
			Number:         it.PR.Number,
			URL:            it.PR.URL,
			State:          it.PR.State,
			IsDraft:        it.PR.IsDraft,
			ReviewDecision: it.PR.ReviewDecision,
			HeadSHA:        it.PR.HeadSHA,
			MergeState:     it.PR.MergeState,
			Mergeable:      it.PR.Mergeable,
			Checks:         it.PR.Checks,
		}
	}
	payload := struct {
		TaskID     string    `json:"bead_id"` // compat: phase B (#434)
		Title      string    `json:"title"`
		Priority   int       `json:"priority"`
		TaskStatus string    `json:"bead_status"` // compat: phase B (#434)
		Section    string    `json:"section"`
		ThreadKind string    `json:"thread_kind"`
		Waiting    string    `json:"waiting"`
		Command    string    `json:"command"`
		Detail     string    `json:"detail"`
		Asked      string    `json:"asked"`
		Parked     bool      `json:"parked"`
		ParkedKind string    `json:"parked_kind"`
		PR         *prDigest `json:"pr,omitempty"`
		OpenPRs    int       `json:"open_prs"`
		Blockers   []string  `json:"blockers,omitempty"`
	}{
		TaskID:     it.Task.ID,
		Title:      it.Task.Title,
		Priority:   it.Task.Priority,
		TaskStatus: it.Task.Status,
		Section:    it.Section.String(),
		ThreadKind: string(it.State.Kind),
		Waiting:    string(it.State.Waiting),
		Command:    it.State.Command,
		Detail:     itemDetail(it),
		Asked:      asked(it.Task),
		Parked:     it.Parked,
		ParkedKind: it.parkedKind,
		PR:         prd,
		OpenPRs:    it.OpenPRs,
		Blockers:   it.Blockers,
	}
	return OutboxCandidate{
		ItemID:      it.Task.ID,
		Status:      status,
		ContentHash: outboxContentHash(payload),
	}
}

// applyDigestOutboxLedger annotates active SecNeedsYou items on d against
// ledger for OutboxSurfaceDigest and returns the candidates to commit after
// confirmed delivery.
func applyDigestOutboxLedger(d *Digest, ledger OutboxLedger, now time.Time) []OutboxCandidate {
	return applyDigestOutboxLedgerOn(d, ledger, OutboxSurfaceDigest, now)
}

// applyDigestOutboxLedgerOn is applyDigestOutboxLedger for one delivery
// channel (the digest's render channel, or one destination's). It writes a
// fresh copy of the needs-you section, so d may share sections with another
// copy annotated for a different channel.
func applyDigestOutboxLedgerOn(d *Digest, ledger OutboxLedger, channel string, now time.Time) []OutboxCandidate {
	items := slices.Clone(d.Sections[SecNeedsYou])
	if len(items) == 0 {
		return nil
	}
	ch := ledger.Channels[channel]
	intentIdx := outboxIntentIndex(ledger, channel)
	var cands []OutboxCandidate
	for i := range items {
		if items[i].Parked {
			continue
		}
		cand := digestItemOutboxCandidate(items[i])
		eval := evaluateOutboxCandidateIntents(ch, intentIdx[cand.ItemID], cand, now)
		items[i].OutboxDelta = eval.Delta
		items[i].DayCount = eval.DayCount
		items[i].StillWaiting = eval.StillWaiting
		cands = append(cands, cand)
	}
	sections := make(map[Section][]DigestItem, len(d.Sections))
	for k, v := range d.Sections {
		sections[k] = v
	}
	sections[SecNeedsYou] = items
	d.Sections = sections
	return cands
}

// digestChangeOutboxCandidate is the ledger identity of one digest change
// line: an event keyed by the line's hash, with the line as its status so a
// held line can be shown after the digest stops recomputing it.
func digestChangeOutboxCandidate(line string) OutboxCandidate {
	h := sha256Hex([]byte(line))
	return OutboxCandidate{ItemID: outboxEventIDPrefix + h[:24], Status: line, ContentHash: h}
}

// applyDigestChangeOutbox classifies d's change lines against ledger and
// returns a candidate per line, to commit after confirmed delivery. A line
// already delivered (its pass recorded the ledger but not the digest state)
// is dropped; one whose delivery is unconfirmed moves to d.HeldChanges, as
// does every other held change line, so it stays visible until reconciled.
func applyDigestChangeOutbox(d *Digest, ledger OutboxLedger, now time.Time) []OutboxCandidate {
	return applyDigestChangeOutboxOn(d, ledger, OutboxSurfaceDigest, now)
}

// applyDigestChangeOutboxOn is applyDigestChangeOutbox for one delivery
// channel.
func applyDigestChangeOutboxOn(d *Digest, ledger OutboxLedger, channel string, now time.Time) []OutboxCandidate {
	var cands []OutboxCandidate
	kept := make([]digestChange, 0, len(d.ChangeItems))
	seen := map[string]bool{}
	ch := ledger.Channels[channel]
	intentIdx := outboxIntentIndex(ledger, channel)
	for _, change := range d.ChangeItems {
		// The candidate keys on the full line, never on how a person was
		// shown it: folding a hundred closes into a count must not make
		// them one event that re-sends whenever the count moves.
		line := change.Line
		cand := digestChangeOutboxCandidate(line)
		if seen[cand.ItemID] {
			continue
		}
		seen[cand.ItemID] = true
		cands = append(cands, cand)
		switch evaluateOutboxCandidateIntents(ch, intentIdx[cand.ItemID], cand, now).Delta {
		case OutboxDeltaHeld:
			d.HeldChanges = append(d.HeldChanges, line)
		case OutboxDeltaRepeat:
		default:
			kept = append(kept, change)
		}
	}
	for _, in := range outboxIntents(ledger, channel) {
		if isOutboxEventID(in.ItemID) && !seen[in.ItemID] {
			d.HeldChanges = append(d.HeldChanges, in.Status)
		}
	}
	d.ChangeItems = kept
	return cands
}

// digestRenderView is l as digest.md is rendered from it: the digest's
// render channel, with every digest destination's held deliveries showing
// as held, so the local file lists what any destination is waiting on, and
// so commitDigestRender never records a held item as reported.
func digestRenderView(l OutboxLedger) OutboxLedger {
	l.normalize()
	view := OutboxLedger{Version: l.Version, Channels: make(map[string]OutboxSurfaceState, len(l.Channels)+1)}
	for k, v := range l.Channels {
		view.Channels[k] = v
	}
	union := OutboxSurfaceState{Entries: map[string]OutboxEntry{}}
	for _, ch := range outboxDeliveryChannels {
		if !outboxChannelMatches(ch, OutboxSurfaceDigest) {
			continue
		}
		for _, in := range outboxIntents(l, ch) {
			in.Surface = OutboxSurfaceDigest
			in.storedKey = ""
			union.Entries[in.key()] = in.entry()
		}
	}
	key := outboxIntentChannel(OutboxSurfaceDigest)
	delete(view.Channels, key)
	if len(union.Entries) > 0 {
		view.Channels[key] = union
	}
	return view
}

func deskDecisionOutboxBaseID(d deskDecisionView) string {
	switch {
	case d.Kind == "alert":
		if d.ID != "" {
			return "alert:" + d.ID
		}
		if d.Task != "" {
			return "alert:" + d.Task
		}
	case d.Kind == layer2DecisionKind || d.Target != "":
		target := d.Target
		if target == "" {
			target = layer2Target
		}
		if d.ExpectHash != "" {
			return d.Kind + ":" + target + ":" + d.ExpectHash
		}
		if d.ID != "" {
			return d.Kind + ":" + d.ID
		}
		return d.Kind + ":" + target
	case d.Task != "":
		return d.Kind + ":" + d.Task
	}
	return d.ID
}

// deskDecisionOutboxCandidates builds stable ledger candidates for one batch
// of desk decisions, disambiguating any duplicate kind+subject keys with d.ID.
func deskDecisionOutboxCandidates(decisions []deskDecisionView) []OutboxCandidate {
	counts := make(map[string]int, len(decisions))
	bases := make([]string, len(decisions))
	for i, d := range decisions {
		b := deskDecisionOutboxBaseID(d)
		bases[i] = b
		counts[b]++
	}
	out := make([]OutboxCandidate, len(decisions))
	for i, d := range decisions {
		id := bases[i]
		if counts[id] > 1 && d.ID != "" {
			id = d.ID
		}
		status := d.Kind
		if d.Reason != "" && d.Reason != d.Kind {
			status += ":" + d.Reason
		}
		payload := struct {
			Task           string                `json:"bead"` // compat: phase B (#434)
			Target         string                `json:"target"`
			Kind           string                `json:"kind"`
			Reason         string                `json:"reason"`
			Stop           string                `json:"stop,omitempty"`
			Question       string                `json:"question"`
			Options        []InboxQuestionOption `json:"options,omitempty"`
			Recommendation *int                  `json:"recommendation,omitempty"`
			ExpectHash     string                `json:"expect_hash"`
			Answer         string                `json:"answer"`
			Summary        string                `json:"summary"`
		}{
			Task:           d.Task,
			Target:         d.Target,
			Kind:           d.Kind,
			Reason:         d.Reason,
			Stop:           d.Stop,
			Question:       d.Question,
			Options:        d.Options,
			Recommendation: d.Recommendation,
			ExpectHash:     d.ExpectHash,
			Answer:         d.Answer,
			Summary:        d.Summary,
		}
		out[i] = OutboxCandidate{
			ItemID:      id,
			Status:      status,
			ContentHash: outboxContentHash(payload),
		}
	}
	return out
}

// applyDeskOutboxLedger annotates decisions against ledger for
// OutboxSurfaceDesk and returns the annotated views plus candidates to commit
// after confirmed delivery.
func applyDeskOutboxLedger(decisions []deskDecisionView, ledger OutboxLedger, now time.Time) ([]deskDecisionView, []OutboxCandidate) {
	if len(decisions) == 0 {
		return decisions, nil
	}
	cands := deskDecisionOutboxCandidates(decisions)
	out := slices.Clone(decisions)
	ch := ledger.Channels[OutboxSurfaceDesk]
	intentIdx := outboxIntentIndex(ledger, OutboxSurfaceDesk)
	for i, cand := range cands {
		eval := evaluateOutboxCandidateIntents(ch, intentIdx[cand.ItemID], cand, now)
		out[i].OutboxDelta = eval.Delta
		out[i].DayCount = eval.DayCount
		out[i].StillWaiting = eval.StillWaiting
	}
	return out, cands
}

// PreSurfaceChecker holds read-only live lookup callbacks used right before
// surfacing pending decisions. Any nil callback or lookup error fails closed
// and keeps the item surfaced intact.
type PreSurfaceChecker struct {
	ShowTask  func(id string) (Task, error)
	LookupPRs func(urls []string) (map[string]DigestPR, int, error)
	LookupRun func(repo, id string) (Run, error)
	BranchPR  map[string]string
	Threads   map[string]Thread
}

// PreSurfaceTarget describes one pending decision candidate about to be
// surfaced on Desk or Digest.
type PreSurfaceTarget struct {
	ItemID     string
	TaskID     string
	Target     string
	Kind       string
	Reason     string
	Stop       string
	Question   string
	Options    []InboxQuestionOption
	ExpectHash string
	HasTapLink bool
	Source     *DeskEventSource
	Clears     *InboxCondition
	Task       *Task
	Waiting    WaitOn
	Command    string
	Agent      string
	Blockers   []string
	PRURLs     []string
	RunURLs    []string
}

// PreSurfaceResolution is the outcome of re-verifying one pending item before
// surfacing it.
type PreSurfaceResolution struct {
	ItemID     string `json:"item_id"`
	Task       string `json:"bead,omitempty"` // compat: phase B (#434)
	Resolved   bool   `json:"resolved"`
	TaskClosed bool   `json:"bead_closed,omitempty"` // compat: phase B (#434)
	Guarded    bool   `json:"guarded,omitempty"`
	GuardKind  string `json:"guard_kind,omitempty"`
	Evidence   string `json:"evidence,omitempty"`
	LookupErr  string `json:"lookup_err,omitempty"`
}

// PreSurfaceNote is the concise factual note surfaced when a non-RUN:,
// non-CRITICAL:, non-human-gate item is cleared on live re-check.
type PreSurfaceNote struct {
	ItemID   string `json:"item_id"`
	Task     string `json:"bead,omitempty"` // compat: phase B (#434)
	Evidence string `json:"evidence"`
}

// livePreSurfaceChecker builds a read-only live re-checker backed by bd and gh.
// When live threads are absent (for example in read-only `desk events`), it
// seeds blocked/prompted thread observations from st.Threads so active worker
// approval prompts still fail closed.
func livePreSurfaceChecker(cfg Config, st TickerState, threads []Thread) *PreSurfaceChecker {
	branch := make(map[string]string, len(st.PRs))
	for id, pr := range st.PRs {
		if pr.URL != "" {
			branch[id] = pr.URL
		}
	}
	thMap := make(map[string]Thread, len(threads))
	for _, th := range threads {
		if th.Task.ID != "" {
			thMap[th.Task.ID] = th
		}
	}
	for id, snap := range st.Threads {
		if _, exists := thMap[id]; exists || id == "" {
			continue
		}
		if snap.AgentStatus != "blocked" && len(snap.Pending) == 0 {
			continue
		}
		th := Thread{Task: Task{ID: id}}
		if snap.AgentStatus != "" {
			th.Agent = &Agent{Name: agentName(id), Status: snap.AgentStatus}
		}
		if len(snap.Pending) > 0 {
			th.Prompt = &ApprovalPrompt{Hash: snap.Pending[len(snap.Pending)-1]}
		}
		thMap[id] = th
	}
	gh := GH{repo: cfg.Repo}
	return &PreSurfaceChecker{
		ShowTask:  Tasks{}.Show,
		LookupPRs: gh.DigestPRs,
		LookupRun: gh.RunView,
		BranchPR:  branch,
		Threads:   thMap,
	}
}

// digestPreSurfaceChecker builds a pre-surface checker from a digestEnv. When
// env.show is nil (e.g. pure unit-test fixtures), it returns nil so re-check
// fails closed without invoking external commands.
func digestPreSurfaceChecker(env digestEnv, in digestInputs) *PreSurfaceChecker {
	if env.show == nil {
		return nil
	}
	thMap := make(map[string]Thread, len(in.open))
	for _, b := range in.open {
		th := threadFor(in.cfg, in.ticker, b, in.agents)
		thMap[b.ID] = th
	}
	return &PreSurfaceChecker{
		ShowTask:  env.show,
		LookupPRs: env.lookup,
		LookupRun: env.lookupRun,
		BranchPR:  in.branch,
		Threads:   thMap,
	}
}

// cachedPreSurfaceChecker memoizes read-only live lookups within one surfacing
// pass so repeated references to the same task, PR, or run avoid duplicate
// subprocess/API calls.
func (c *PreSurfaceChecker) cached() *PreSurfaceChecker {
	if c == nil {
		return nil
	}
	out := &PreSurfaceChecker{
		BranchPR: c.BranchPR,
		Threads:  c.Threads,
	}
	if c.ShowTask != nil {
		type taskRes struct {
			b   Task
			err error
		}
		tasks := map[string]taskRes{}
		out.ShowTask = func(id string) (Task, error) {
			if r, ok := tasks[id]; ok {
				return r.b, r.err
			}
			b, err := c.ShowTask(id)
			tasks[id] = taskRes{b: b, err: err}
			return b, err
		}
	}
	if c.LookupPRs != nil {
		prs := map[string]DigestPR{}
		out.LookupPRs = func(urls []string) (map[string]DigestPR, int, error) {
			var missing []string
			for _, u := range urls {
				if _, ok := prs[u]; !ok {
					missing = append(missing, u)
				}
			}
			queries := 0
			if len(missing) > 0 {
				got, q, err := c.LookupPRs(missing)
				queries = q
				if err != nil {
					return nil, queries, err
				}
				for u, pr := range got {
					prs[u] = pr
				}
			}
			res := make(map[string]DigestPR, len(urls))
			for _, u := range urls {
				if pr, ok := prs[u]; ok {
					res[u] = pr
				}
			}
			return res, queries, nil
		}
	}
	if c.LookupRun != nil {
		type runRes struct {
			r   Run
			err error
		}
		runs := map[string]runRes{}
		out.LookupRun = func(repo, id string) (Run, error) {
			key := repo + "#" + id
			if r, ok := runs[key]; ok {
				return r.r, r.err
			}
			r, err := c.LookupRun(repo, id)
			runs[key] = runRes{r: r, err: err}
			return r, err
		}
	}
	return out
}

var (
	outboxURLRE           = regexp.MustCompile(`https?://\S+`)
	outboxHumanQuestionRE = regexp.MustCompile(`\?|(?i)\bquestion\b|\boptions?\b|\(a\)`)
)

func parseClassNumberInLine(line string) (int, bool) {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < len("CLASS:") || !strings.EqualFold(trimmed[:len("CLASS:")], "CLASS:") {
		return -1, false
	}
	normalized := "CLASS:" + trimmed[len("CLASS:"):]
	_, n, ok := parseClassLine(normalized)
	return n, ok && n >= 0
}

func hasCriticalSignal(notes string) bool {
	if extractNoteCritical(notes) {
		return true
	}
	if q, ok := parseNeedsMeQuestion(notes); ok && (q.isCritical() || q.stopReason() != "") {
		return true
	}
	if q, ok := parseFreeTextNeedsMeQuestion(notes); ok && (q.isCritical() || q.stopReason() != "") {
		return true
	}
	for _, l := range substantiveWaitingNotes(notes) {
		trimmed := strings.TrimSpace(l)
		if len(trimmed) >= len("CRITICAL:") && strings.EqualFold(trimmed[:len("CRITICAL:")], "CRITICAL:") {
			return true
		}
		if n, ok := parseClassNumberInLine(trimmed); ok && n >= 8 {
			return true
		}
		if _, ok := parseStopLine(trimmed); ok {
			return true
		}
	}
	return false
}

func isRunObligationTarget(t PreSurfaceTarget, liveTask *Task, th *Thread) bool {
	if t.Reason == needsMeGateRunCommand || t.Waiting == WaitCommand || strings.TrimSpace(t.Command) != "" {
		return true
	}
	for _, notes := range targetNotes(t, liveTask, th) {
		if hasPendingRun(notes) || pendingCommand(notes) != "" {
			return true
		}
	}
	return false
}

func isCriticalTarget(t PreSurfaceTarget, liveTask *Task, th *Thread) bool {
	if t.Reason == needsMeGateCritical || t.Reason == needsMeGateStopLine || t.Stop != "" {
		return true
	}
	for _, notes := range targetNotes(t, liveTask, th) {
		if hasCriticalSignal(notes) {
			return true
		}
	}
	if (t.Task != nil && isCriticalNeedsMe(*t.Task)) ||
		(liveTask != nil && isCriticalNeedsMe(*liveTask)) ||
		(th != nil && isCriticalNeedsMe(th.Task)) {
		return true
	}
	if t.TaskID == "" {
		return false
	}
	card, ok := loadQuestionCard(t.TaskID)
	if !ok || (!card.Critical && card.stopReason() == "") {
		return false
	}
	notes := ""
	if liveTask != nil {
		notes = liveTask.Notes
	} else if t.Task != nil {
		notes = t.Task.Notes
	}
	return card.Hash == "" || !questionCardAnswered(notes, card.Hash)
}

func isApprovalPromptTarget(t PreSurfaceTarget, th *Thread) bool {
	if t.Kind == "prompt" || t.Kind == "agent_blocked" || t.Waiting == WaitPrompt || t.Agent == "blocked" {
		return true
	}
	if t.Reason == deskReasonPrompt || t.Reason == deskReasonClassifierDenial || t.Reason == deskReasonAgentBlocked {
		return true
	}
	return th != nil && hasActivePrompt(*th)
}

func isHumanGateTarget(t PreSurfaceTarget) bool {
	if t.Kind == layer2DecisionKind || t.Target != "" ||
		t.Reason == deskReasonLayer2GuardAsk || t.Reason == deskReasonLayer2Dialog {
		return true
	}
	if t.Kind == "alert" || t.Source != nil || (t.Clears != nil && t.Clears.Kind == "manual" && t.Kind != "needs_me") {
		return true
	}
	return slices.Contains([]string{
		string(EventBreaker), string(EventUnsafeAutoMerge),
		needsMeGateNotStructured, needsMeGateStopLine, needsMeGateBreaker,
		needsMeGateNoRecommendation, needsMeGatePasskey,
	}, t.Reason)
}

func targetNotes(t PreSurfaceTarget, liveTask *Task, th *Thread) []string {
	var out []string
	if t.Question != "" {
		out = append(out, t.Question)
	}
	if t.Task != nil && t.Task.Notes != "" {
		out = append(out, t.Task.Notes)
	}
	if liveTask != nil && liveTask.Notes != "" {
		out = append(out, liveTask.Notes)
	}
	if th != nil && th.Task.Notes != "" {
		out = append(out, th.Task.Notes)
	}
	return out
}

// preSurfaceHardGuard enforces the fail-closed hard guard: NEVER auto-clear,
// downgrade, or bypass ANY outstanding RUN: obligation, ANY CRITICAL: item,
// ANY active approval prompt, or ANY human gate.
func preSurfaceHardGuard(t PreSurfaceTarget, liveTask *Task, th *Thread) (bool, string) {
	switch {
	case isRunObligationTarget(t, liveTask, th):
		return true, "run_obligation"
	case isCriticalTarget(t, liveTask, th):
		return true, "critical"
	case isApprovalPromptTarget(t, th):
		return true, "approval_prompt"
	case isHumanGateTarget(t):
		return true, "human_gate"
	default:
		return false, ""
	}
}

// hasExplicitQuestionNote reports whether notes contain an active unanswered
// structured or unstructured human question, choice block, or CLASS:/CRITICAL:
// line after the last answer boundary.
func hasExplicitQuestionNote(notes string) bool {
	if _, ok := parseNeedsMeQuestion(notes); ok {
		return true
	}
	for _, l := range substantiveWaitingNotes(notes) {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		upper := strings.ToUpper(trimmed)
		if strings.HasPrefix(upper, "QUESTION:") ||
			strings.HasPrefix(upper, "CRITICAL:") ||
			strings.HasPrefix(upper, "CLASS:") ||
			strings.HasPrefix(upper, "OPTIONS:") ||
			questionOptionRe.MatchString(trimmed) {
			return true
		}
		prose := strings.TrimSpace(outboxURLRE.ReplaceAllString(trimmed, ""))
		if prose != "" && outboxHumanQuestionRE.MatchString(prose) {
			return true
		}
	}
	return false
}

// hasOpenHumanQuestionGate reports whether an open task carries an unanswered
// human decision question/options gate that a merged PR or passing CI check
// must never bypass.
func hasOpenHumanQuestionGate(t PreSurfaceTarget, liveTask Task) bool {
	if t.ExpectHash != "" || len(t.Options) > 0 || t.HasTapLink {
		return true
	}
	if hasExplicitQuestionNote(t.Question) || hasExplicitQuestionNote(liveTask.Notes) {
		return true
	}
	if liveTask.ID != "" {
		if card, ok := loadQuestionCard(liveTask.ID); ok && (card.Hash == "" || !questionCardAnswered(liveTask.Notes, card.Hash)) {
			return true
		}
	}
	return false
}

// evaluatePreSurface re-verifies live read-only task, PR, and Actions run
// state for t right before surfacing. It is strictly fail-closed: any hard
// guard, open human question gate, remaining wait, missing checker, or lookup
// error keeps the item surfaced intact.
func evaluatePreSurface(t PreSurfaceTarget, checker *PreSurfaceChecker) PreSurfaceResolution {
	var th *Thread
	if checker != nil && t.TaskID != "" {
		if found, ok := checker.Threads[t.TaskID]; ok {
			th = &found
		}
	}
	if guarded, kind := preSurfaceHardGuard(t, nil, th); guarded {
		return PreSurfaceResolution{
			ItemID:    t.ItemID,
			Task:      t.TaskID,
			Resolved:  false,
			Guarded:   true,
			GuardKind: kind,
		}
	}
	if checker == nil || t.TaskID == "" || checker.ShowTask == nil {
		return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false}
	}

	liveTask, err := checker.ShowTask(t.TaskID)
	if err != nil {
		return PreSurfaceResolution{
			ItemID:    t.ItemID,
			Task:      t.TaskID,
			Resolved:  false,
			LookupErr: fmt.Sprintf("task %s: %v", t.TaskID, err),
		}
	}
	if liveTask.ID != t.TaskID {
		return PreSurfaceResolution{
			ItemID:    t.ItemID,
			Task:      t.TaskID,
			Resolved:  false,
			LookupErr: fmt.Sprintf("task %s: unexpected live id %q", t.TaskID, liveTask.ID),
		}
	}

	// Re-check hard guards against live task state (e.g. newly added RUN:/CRITICAL:).
	if guarded, kind := preSurfaceHardGuard(t, &liveTask, th); guarded {
		return PreSurfaceResolution{
			ItemID:    t.ItemID,
			Task:      t.TaskID,
			Resolved:  false,
			Guarded:   true,
			GuardKind: kind,
		}
	}

	// 1. Live task already closed.
	if liveTask.Status == StatusClosed {
		evidence := fmt.Sprintf("task %s already closed", liveTask.ID)
		if r := oneLine(liveTask.CloseReason); r != "" {
			evidence += fmt.Sprintf(" (%s)", shortTitle(r, 80))
		}
		return PreSurfaceResolution{
			ItemID:     t.ItemID,
			Task:       t.TaskID,
			Resolved:   true,
			TaskClosed: true,
			Evidence:   evidence,
		}
	}

	// Open task with an unanswered human question/choice gate must never be
	// bypassed by a merged PR or passing CI check.
	if hasOpenHumanQuestionGate(t, liveTask) {
		return PreSurfaceResolution{
			ItemID:    t.ItemID,
			Task:      t.TaskID,
			Resolved:  false,
			Guarded:   true,
			GuardKind: "human_gate",
		}
	}

	// Rolling-out tasks or tasks with open blockers still have remaining waits.
	if liveTask.HasLabel(LabelRollingOut) || len(t.Blockers) > 0 || (th != nil && len(th.Blockers) > 0) {
		return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false}
	}
	if blocked, lookupErr := checkPreSurfaceBlockers(liveTask, checker.ShowTask); blocked || lookupErr != "" {
		return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false, LookupErr: lookupErr}
	}

	prURLs, runURLs := collectPreSurfaceURLs(t, liveTask, checker.BranchPR)
	if len(prURLs) == 0 && len(runURLs) == 0 {
		return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false}
	}

	verifiedRuns, runsOK, runErr := verifyPreSurfaceRuns(runURLs, checker.LookupRun)
	if !runsOK {
		return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false, LookupErr: runErr}
	}
	if len(prURLs) > 0 {
		return verifyPreSurfacePRs(t, prURLs, checker.LookupPRs)
	}
	if len(verifiedRuns) > 0 {
		primary := verifiedRuns[len(verifiedRuns)-1]
		return PreSurfaceResolution{
			ItemID:   t.ItemID,
			Task:     t.TaskID,
			Resolved: true,
			Evidence: fmt.Sprintf("Actions run #%d passed with no remaining wait", primary.ID),
		}
	}
	return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false}
}

func checkPreSurfaceBlockers(liveTask Task, show func(string) (Task, error)) (blocked bool, lookupErr string) {
	for _, dep := range liveTask.Dependencies {
		if dep.Type != "blocks" || dep.DependsOn == "" || dep.DependsOn == liveTask.ID {
			continue
		}
		blk, err := show(dep.DependsOn)
		if err != nil || blk.ID != dep.DependsOn {
			return true, fmt.Sprintf("blocker %s: %v", dep.DependsOn, err)
		}
		if blk.Status != StatusClosed {
			return true, ""
		}
	}
	return false, ""
}

func filterForeignBranchPRs(urls []string, taskID string, branch map[string]string) []string {
	if len(urls) == 0 || len(branch) == 0 {
		return urls
	}
	own := branch[taskID]
	return slices.DeleteFunc(slices.Clone(urls), func(u string) bool {
		if u == own {
			return false
		}
		for id, br := range branch {
			if id != taskID && br == u {
				return true
			}
		}
		return false
	})
}

func collectPreSurfaceURLs(t PreSurfaceTarget, liveTask Task, branch map[string]string) (prURLs, runURLs []string) {
	prURLs = append(prURLs, t.PRURLs...)
	if u := branch[t.TaskID]; u != "" {
		prURLs = append(prURLs, u)
	}
	prURLs = append(prURLs, NotedPRs(liveTask.Notes)...)
	prURLs = append(prURLs, NotedPRs(t.Question)...)
	if t.Task != nil {
		prURLs = append(prURLs, NotedPRs(t.Task.Notes)...)
	}
	prURLs = filterForeignBranchPRs(dedupe(prURLs), t.TaskID, branch)

	runURLs = append(runURLs, t.RunURLs...)
	runURLs = append(runURLs, NotedRuns(liveTask.Notes)...)
	runURLs = append(runURLs, NotedRuns(t.Question)...)
	if t.Task != nil {
		runURLs = append(runURLs, NotedRuns(t.Task.Notes)...)
	}
	runURLs = dedupe(runURLs)
	return prURLs, runURLs
}

func verifyPreSurfaceRuns(runURLs []string, lookupRun func(repo, id string) (Run, error)) ([]Run, bool, string) {
	if len(runURLs) == 0 {
		return nil, true, ""
	}
	if lookupRun == nil {
		return nil, false, ""
	}
	var verified []Run
	for _, u := range runURLs {
		m := runURL.FindStringSubmatch(u)
		if m == nil {
			return nil, false, fmt.Sprintf("run %q: unrecognized Actions run URL", u)
		}
		r, err := lookupRun(m[1], m[2])
		if err != nil {
			return nil, false, fmt.Sprintf("run %s#%s: %v", m[1], m[2], err)
		}
		if r.Status != "completed" || r.Conclusion != "success" {
			return nil, false, ""
		}
		verified = append(verified, r)
	}
	return verified, true, ""
}

// prHasNoRemainingWait uses a strict allowlist (fail-closed): an open PR is
// treated as having no remaining wait only when GitHub positively reports
// passing checks, non-draft, no review blocker, MERGEABLE, and CLEAN/HAS_HOOKS.
func prHasNoRemainingWait(pr DigestPR) bool {
	if pr.State != "OPEN" || pr.Checks != "SUCCESS" || pr.IsDraft {
		return false
	}
	if pr.ReviewDecision != "" && pr.ReviewDecision != "APPROVED" {
		return false
	}
	if pr.Mergeable != "MERGEABLE" {
		return false
	}
	return pr.MergeState == "CLEAN" || pr.MergeState == "HAS_HOOKS"
}

func verifyPreSurfacePRs(t PreSurfaceTarget, prURLs []string, lookupPRs func([]string) (map[string]DigestPR, int, error)) PreSurfaceResolution {
	if lookupPRs == nil {
		return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false}
	}
	prs, _, err := lookupPRs(prURLs)
	if err != nil {
		return PreSurfaceResolution{
			ItemID:    t.ItemID,
			Task:      t.TaskID,
			Resolved:  false,
			LookupErr: fmt.Sprintf("PR lookup: %v", err),
		}
	}
	var settled, openPRs []DigestPR
	for _, u := range prURLs {
		pr, ok := prs[u]
		if !ok || pr.State == "" {
			return PreSurfaceResolution{
				ItemID:    t.ItemID,
				Task:      t.TaskID,
				Resolved:  false,
				LookupErr: fmt.Sprintf("PR %s missing from live lookup", u),
			}
		}
		switch pr.State {
		case "MERGED", "CLOSED":
			settled = append(settled, pr)
		case "OPEN":
			openPRs = append(openPRs, pr)
		default:
			return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false}
		}
	}
	if len(openPRs) == 0 && len(settled) > 0 {
		primary := settled[len(settled)-1]
		evidence := fmt.Sprintf("PR %s already %s", primary.name(), strings.ToLower(primary.State))
		if len(settled) > 1 {
			evidence += fmt.Sprintf(" (%d PRs settled)", len(settled))
		}
		return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: true, Evidence: evidence}
	}
	if len(openPRs) > 0 {
		for _, pr := range openPRs {
			if !prHasNoRemainingWait(pr) {
				return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false}
			}
		}
		primary := openPRs[len(openPRs)-1]
		return PreSurfaceResolution{
			ItemID:   t.ItemID,
			Task:     t.TaskID,
			Resolved: true,
			Evidence: fmt.Sprintf("blocking checks passed on %s with no remaining wait", primary.name()),
		}
	}
	return PreSurfaceResolution{ItemID: t.ItemID, Task: t.TaskID, Resolved: false}
}

func preSurfaceTargetFromDigestItem(it DigestItem, branch map[string]string) PreSurfaceTarget {
	b := it.Task
	var prURLs []string
	if it.PR != nil && it.PR.URL != "" {
		prURLs = append(prURLs, it.PR.URL)
	}
	if u := branch[b.ID]; u != "" {
		prURLs = append(prURLs, u)
	}
	prURLs = filterForeignBranchPRs(dedupe(append(prURLs, NotedPRs(b.Notes)...)), b.ID, branch)
	return PreSurfaceTarget{
		ItemID:   b.ID,
		TaskID:   b.ID,
		Kind:     "needs_me",
		Question: activeQuestionText(b.Notes),
		Task:     &b,
		Waiting:  it.State.Waiting,
		Command:  it.State.Command,
		Agent:    it.Agent,
		Blockers: it.Blockers,
		PRURLs:   prURLs,
		RunURLs:  NotedRuns(b.Notes),
	}
}

func preSurfaceTargetFromDeskDecision(e DeskEventItem, v deskDecisionView) PreSurfaceTarget {
	return PreSurfaceTarget{
		ItemID:     v.ID,
		TaskID:     v.Task,
		Target:     v.Target,
		Kind:       v.Kind,
		Reason:     v.Reason,
		Stop:       v.Stop,
		Question:   v.Question,
		Options:    v.Options,
		ExpectHash: v.ExpectHash,
		HasTapLink: len(v.TapLinks) > 0,
		Source:     e.Source,
		Clears:     e.Clears,
		PRURLs:     NotedPRs(v.Question),
		RunURLs:    NotedRuns(v.Question),
	}
}

func pruneClearedNeedsYouChanges(changes []digestChange, cleared map[string]bool) []digestChange {
	if len(changes) == 0 || len(cleared) == 0 {
		return changes
	}
	out := make([]digestChange, 0, len(changes))
	for _, c := range changes {
		if c.Kind == "needs_you" && cleared[c.Task] {
			continue
		}
		out = append(out, c)
	}
	return out
}

// applyDigestPreSurfaceRecheck re-verifies active SecNeedsYou items on d before
// surfacing. Demonstrably resolved non-guarded items are removed from
// SecNeedsYou, pruned from stale "needs you:" changes, and recorded as concise
// factual notes in d.PreSurfaceResolved. Still-open cleared tasks remain in
// next.Tasks (and next.PreSurfaceCleared) so subsequent digests do not re-page
// every cycle, while a newly appearing real human wait re-surfaces cleanly.
func applyDigestPreSurfaceRecheck(d *Digest, prev digestState, next *digestState, branch map[string]string, checker *PreSurfaceChecker) {
	if checker == nil || len(d.Sections[SecNeedsYou]) == 0 {
		return
	}
	cached := checker.cached()
	items := d.Sections[SecNeedsYou]
	kept := make([]DigestItem, 0, len(items))
	cleared := map[string]bool{}
	for _, it := range items {
		if it.Parked {
			kept = append(kept, it)
			continue
		}
		res := evaluatePreSurface(preSurfaceTargetFromDigestItem(it, branch), cached)
		if !res.Resolved {
			kept = append(kept, it)
			if prev.PreSurfaceCleared[it.Task.ID] && !prev.At.IsZero() {
				text := fmt.Sprintf("%s %s", it.Task.ID, shortTitle(it.Task.Title, 60))
				change := digestChange{Kind: "needs_you", Task: it.Task.ID, Title: it.Task.Title,
					Line: "needs you: " + text, Text: text}
				if !slices.ContainsFunc(d.ChangeItems, func(c digestChange) bool { return c.Line == change.Line }) {
					d.ChangeItems = append(d.ChangeItems, change)
				}
			}
			continue
		}
		cleared[it.Task.ID] = true
		d.PreSurfaceResolved = append(d.PreSurfaceResolved, PreSurfaceNote{
			ItemID:   it.Task.ID,
			Task:     it.Task.ID,
			Evidence: res.Evidence,
		})
		if res.TaskClosed {
			if next != nil {
				delete(next.Tasks, it.Task.ID)
			}
			if d.Total > 0 {
				d.Total--
			}
		} else if next != nil {
			if next.PreSurfaceCleared == nil {
				next.PreSurfaceCleared = map[string]bool{}
			}
			next.PreSurfaceCleared[it.Task.ID] = true
		}
	}
	d.Sections[SecNeedsYou] = kept
	d.ChangeItems = pruneClearedNeedsYouChanges(d.ChangeItems, cleared)
}

// applyDeskPreSurfaceRecheck re-verifies pending desk decisions before
// surfacing. Demonstrably resolved non-guarded items are removed from the
// urgent list and returned as concise factual notes.
func applyDeskPreSurfaceRecheck(events []DeskEventItem, decisions []deskDecisionView, checker *PreSurfaceChecker) ([]deskDecisionView, []PreSurfaceNote) {
	if checker == nil || len(decisions) == 0 {
		return decisions, nil
	}
	cached := checker.cached()
	byID := make(map[string]DeskEventItem, len(events))
	for _, e := range events {
		byID[deskEventID(e.File)] = e
	}
	kept := make([]deskDecisionView, 0, len(decisions))
	var resolved []PreSurfaceNote
	for _, v := range decisions {
		e := byID[v.ID]
		res := evaluatePreSurface(preSurfaceTargetFromDeskDecision(e, v), cached)
		if !res.Resolved {
			kept = append(kept, v)
			continue
		}
		resolved = append(resolved, PreSurfaceNote{
			ItemID:   v.ID,
			Task:     v.Task,
			Evidence: res.Evidence,
		})
	}
	return kept, resolved
}

// digestRenderAnnounced is the candidates d (classified for digest.md)
// reports: active needs-you items new or changed, and every change it
// still covers. A folded count reports the events in it, because the file
// said how many there were and where to read them; leaving them
// unreported would announce them again on the next run.
func digestRenderAnnounced(d Digest) map[string]bool {
	out := map[string]bool{}
	for _, it := range d.Sections[SecNeedsYou] {
		if !it.Parked && outboxAnnounces(it.OutboxDelta) {
			out[digestItemOutboxCandidate(it).ItemID] = true
		}
	}
	for _, c := range d.ChangeItems {
		out[digestChangeOutboxCandidate(c.Line).ItemID] = true
	}
	return out
}

// commitDigestRender records what digest.md reported on the digest's render
// channel, once every requested destination succeeded: repeats advance, and
// an item or change line is recorded as reported only when digest.md showed
// it in full (announced) and no digest destination holds an intent for that
// same content. The render channel, which seeds a destination's channel the
// first time it is used, so never lists an unconfirmed delivery as reported.
func commitDigestRender(candidates []OutboxCandidate, announced map[string]bool, cursor string, now time.Time) error {
	now = outboxIntentTime(now)
	return withOutboxLedgerLock(func() error {
		l, err := loadOutboxLedger()
		if err != nil {
			return err
		}
		heldByItem := map[string][]OutboxIntent{}
		for _, ch := range outboxDeliveryChannels {
			if !outboxChannelMatches(ch, OutboxSurfaceDigest) {
				continue
			}
			for key, e := range l.Channels[outboxIntentChannel(ch)].Entries {
				in := outboxIntentFromEntry(ch, key, e)
				heldByItem[in.ItemID] = append(heldByItem[in.ItemID], in)
			}
		}
		heldSomewhere := map[string]bool{}
		for _, cand := range candidates {
			if slices.ContainsFunc(heldByItem[cand.ItemID], func(in OutboxIntent) bool { return in.matches(cand) }) {
				heldSomewhere[cand.ItemID] = true
			}
		}
		applyOutboxCommit(&l, OutboxSurfaceDigest, candidates, func(id string) bool { return announced[id] && !heldSomewhere[id] }, cursor, true, now)
		return saveOutboxLedgerLocked(l)
	})
}
