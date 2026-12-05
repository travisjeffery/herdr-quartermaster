package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Decisions: a needs_me question as a record.
//
// A question a worker asks (card ask, which pi's ask_user calls) or writes
// as a QUESTION:/OPTIONS:/CLASS: or free-text note becomes a record under
// <state>/decisions/<bead>/<dec-id>/: decision.json (the folded current
// object, written by atomic rename), events.jsonl (fsynced transitions) and,
// once answered, claim.json (created exclusively: the one answer). Asks and
// answers on a bead serialize on <state>/decisions/<bead>.lock, held from
// reading the bead through the note an answer projects, so two answers never
// both see the question open.
//
// Identity is assigned, not read off a rendering: the id holds while what an
// answer would authorize (auth_digest: options, class, critical, binding,
// free text) is unchanged, and rev counts edits to everything else
// (text_digest). legacy_hash is today's 8-hex hash of the rendered note for
// the current rev, accepted as an --expect alias only while that rev is
// current, so every link minted before records existed keeps working for its
// natural life.
//
// Liveness is the record's state. Notes a thread writes after its question
// no longer close it or change its identity; only a later QUESTION/OPTIONS
// block (a new ask), an answer, expiry, withdrawal, or the bead leaving
// needs_me does. A record is bound to the bead's note history by its anchor
// (the notes it was asked or adopted at): notes rewritten under it make it
// stale, and what the notes now ask supersedes it.
//
// The notes a record projects stay byte-identical to today's question and
// answer notes, so every reader that still parses notes reads them as
// before.

const (
	decisionKindQuestion = "question"

	decisionStateOpen       = "open"
	decisionStateAnswered   = "answered"
	decisionStateSuperseded = "superseded"
	decisionStateExpired    = "expired"
	decisionStateWithdrawn  = "withdrawn"

	// free_text: whether an answer may be words instead of (or beside) an
	// option. A question without options takes only words.
	decisionFreeTextAllowed = "allowed"
	decisionFreeTextOnly    = "only"

	// Where a record came from.
	decisionSourceCard     = "card"      // card ask (and pi's ask_user)
	decisionSourceNote     = "note"      // an adopted QUESTION:/OPTIONS: note
	decisionSourceFreeText = "free_text" // an adopted free-text question

	// What an ask did.
	decisionOutcomeOpened     = "opened"
	decisionOutcomeDeduped    = "deduped"
	decisionOutcomeRevised    = "revised"
	decisionOutcomeSuperseded = "superseded"

	// Rules the system acts by, recorded on its transitions.
	decisionRuleAdoption    = "legacy_adoption"
	decisionRuleNotesMoved  = "notes_rewritten"
	decisionRuleClosedNotes = "closed_in_notes"
	decisionRuleExpiresAt   = "expires_at"
	decisionRuleBeadClosed  = "bead_closed"
	decisionRuleResumed     = "resumed_after_needs_me"
	decisionRuleReprojected = "reprojected"
)

// decisionWithdrawGrace is how long after a question reached the bead the
// ticker waits before it reads the bead leaving needs_me as the worker
// moving on: long enough that a pass reading beads from before the ask
// cannot withdraw it.
const decisionWithdrawGrace = 30 * time.Second

var (
	decisionOptionIDRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,23}$`)
	decisionExpectRE   = regexp.MustCompile(`^(dec-[0-9a-f]{12})@([1-9][0-9]{0,8})$`)
	legacyHashRE       = regexp.MustCompile(`^[0-9a-f]{8}$`)
)

// decisionNow is the decisions' clock; tests replace it. The control host's
// clock decides every deadline.
var decisionNow = time.Now

// decisionGetenv is the environment an actor is stamped from; tests replace it.
var decisionGetenv = os.Getenv

// decisionStoreRemote reports whether this process runs on a worker host,
// reaching Beads through the desktop's proxy (docs/design/worker-hosts.md
// §5): its state directory is not the desktop's, so a decision recorded or
// claimed here would not be the one the desktop's taps, board and
// coordinator answer. There, card ask writes only the note (the desktop
// records the question when it reads it) and record-backed answers are
// refused: one store is the authority. Tests replace it.
var decisionStoreRemote = func() bool {
	for _, k := range []string{"QM_BEADS_TARGET", "QM_BEADS_KEY"} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(home, ".config", "qm-worker", "beads-key"))
	return err == nil
}

// errDecisionsElsewhere refuses a record-backed step on a worker host.
func errDecisionsElsewhere(bead string) error {
	return decisionErr(qmpErr(qmpNotAuthorized, map[string]any{"bead": bead},
		"this host reaches beads through the desktop's proxy; %s's question is recorded and answered on the desktop, so do it there", bead))
}

// decisionOption is one option: id is frozen for the decision's life (the
// asker's, or o1..on), n is its display ordinal.
type decisionOption struct {
	ID          string `json:"id"`
	N           int    `json:"n"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Class       *int   `json:"class,omitempty"`
}

type decisionRecommendation struct {
	Option    string `json:"option"`
	Rationale string `json:"rationale,omitempty"`
}

// decisionBinding is what an answer authorizes beyond the words: a plan
// digest on a target, valid until a time.
type decisionBinding struct {
	Kind       string     `json:"kind"`
	Target     string     `json:"target,omitempty"`
	Digest     string     `json:"digest,omitempty"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
}

// decisionLegacy is the current rev as today's note parsers read it: the
// question lines and the CLASS text, so a record answers with exactly the
// summary, choices and hash a parsed note would.
type decisionLegacy struct {
	Lines  []string `json:"lines"`
	Class  string   `json:"class,omitempty"`
	ClassN int      `json:"class_n"`
}

// decisionAnchor binds a record to the bead's note history: the notes, as
// non-empty trimmed lines, it was asked or adopted at. Notes only grow, so
// the record holds while those lines stay the notes' prefix.
type decisionAnchor struct {
	Lines  int    `json:"lines"`
	Digest string `json:"digest"`
}

type decisionRevision struct {
	Rev        int       `json:"rev"`
	LegacyHash string    `json:"legacy_hash"`
	TextDigest string    `json:"text_digest"`
	At         time.Time `json:"at"`
}

// decisionAnswer is the one answer, as claimed.
type decisionAnswer struct {
	Rev           int       `json:"rev"`
	Option        string    `json:"option,omitempty"`
	N             int       `json:"n,omitempty"`
	Label         string    `json:"label,omitempty"`
	Text          string    `json:"text,omitempty"`
	By            qmpActor  `json:"by"`
	Via           string    `json:"via"`
	At            time.Time `json:"at"`
	Key           string    `json:"key,omitempty"`
	RequestDigest string    `json:"request_digest,omitempty"`
	LegacyHash    string    `json:"legacy_hash"`
	// What the answer projects, kept so the ticker can finish a projection
	// a crash interrupted: the NEEDS_ME ANSWERED note, its journal class,
	// and the worker's prompt.
	Note         string `json:"note"`
	JournalText  string `json:"journal_text"`
	JournalClass int    `json:"journal_class"`
	Prompt       string `json:"prompt,omitempty"`
}

// decisionRecord is a needs_me question.
type decisionRecord struct {
	V  int    `json:"v"`
	ID string `json:"id"`
	// Seq orders the bead's records: one more than the highest before it.
	Seq            int                     `json:"seq,omitempty"`
	Rev            int                     `json:"rev"`
	Kind           string                  `json:"kind"`
	Bead           string                  `json:"bead"`
	Run            string                  `json:"run,omitempty"`
	Source         string                  `json:"source,omitempty"`
	AskedBy        *qmpActor               `json:"asked_by,omitempty"`
	State          string                  `json:"state"`
	Critical       bool                    `json:"critical"`
	Class          *int                    `json:"class"`
	ClassReason    string                  `json:"class_reason,omitempty"`
	Question       string                  `json:"question"`
	Details        string                  `json:"details,omitempty"`
	Options        []decisionOption        `json:"options"`
	Recommendation *decisionRecommendation `json:"recommendation,omitempty"`
	FreeText       string                  `json:"free_text"`
	Binding        *decisionBinding        `json:"binding,omitempty"`
	Evidence       *CardEvidence           `json:"evidence,omitempty"`
	Supersedes     string                  `json:"supersedes,omitempty"`
	SupersededBy   string                  `json:"superseded_by,omitempty"`
	ExpiresAt      *time.Time              `json:"expires_at,omitempty"`
	AuthDigest     string                  `json:"auth_digest"`
	TextDigest     string                  `json:"text_digest"`
	LegacyHash     string                  `json:"legacy_hash"`
	Legacy         decisionLegacy          `json:"legacy"`
	Revisions      []decisionRevision      `json:"revisions,omitempty"`
	Raised         int                     `json:"raised"`
	CreatedAt      time.Time               `json:"created_at"`
	RevisedAt      *time.Time              `json:"revised_at,omitempty"`
	ClosedAt       *time.Time              `json:"closed_at,omitempty"`
	ClosedBy       *qmpActor               `json:"closed_by,omitempty"`
	Reason         string                  `json:"reason,omitempty"`
	// The note the current rev projects (card asks); adopted records were
	// already on the bead.
	Note           string         `json:"note,omitempty"`
	Anchor         decisionAnchor `json:"anchor"`
	ProjectedRev   int            `json:"projected_rev"`
	ProjectedState string         `json:"projected_state,omitempty"`
	ProjectedAt    *time.Time     `json:"projected_at,omitempty"`
	Projection     *decisionSteps `json:"projection,omitempty"`
	// PriorNotes anchors the notes the current rev was asked over, before
	// its note: a rev whose note never landed is only projected while the
	// bead has not moved on from them.
	PriorNotes decisionAnchor `json:"prior_notes,omitempty"`
	// FencedBy names the record that opened on the bead before this one's
	// projection finished: what was left of it (status, prompt) was
	// dropped, so it never acts on the newer question's wait.
	FencedBy string          `json:"fenced_by,omitempty"`
	Answer   *decisionAnswer `json:"answer"`
}

// decisionEvent is one line of a decision's events.jsonl.
type decisionEvent struct {
	V            int       `json:"v"`
	At           time.Time `json:"at"`
	Kind         string    `json:"kind"`
	Rev          int       `json:"rev,omitempty"`
	By           *qmpActor `json:"by,omitempty"`
	Option       string    `json:"option,omitempty"`
	Supersedes   string    `json:"supersedes,omitempty"`
	SupersededBy string    `json:"superseded_by,omitempty"`
	Raised       int       `json:"raised,omitempty"`
	Rule         string    `json:"rule,omitempty"`
	Reason       string    `json:"reason,omitempty"`
}

// decisionClaim is claim.json: the answer that won.
type decisionClaim struct {
	V        int            `json:"v"`
	Decision string         `json:"decision"`
	Answer   decisionAnswer `json:"answer"`
}

// ---------------------------------------------------------------------------
// The record's views

// question is the record's current rev as a parsed note: the summary,
// choices, CLASS and hash a reader of today's notes sees.
func (r decisionRecord) question() NeedsMeQuestion {
	q := NeedsMeQuestion{Lines: slices.Clone(r.Legacy.Lines), Class: r.Legacy.Class, ClassN: r.Legacy.ClassN, Hash: r.LegacyHash}
	for _, o := range r.Options {
		q.Options = append(q.Options, PromptOption{Number: o.N, Label: o.Label})
	}
	return q
}

// ref is the record's current rev as an --expect value.
func (r decisionRecord) ref() string { return r.ID + "@" + strconv.Itoa(r.Rev) }

// projected reports whether the record's current rev and state have reached
// the bead.
func (r decisionRecord) projected() bool {
	return r.ProjectedRev == r.Rev && r.ProjectedState == r.State
}

// needsTick reports whether the ticker has work on the record: it is open
// (to expire, withdraw or adopt past), or a projection is unfinished.
func (r decisionRecord) needsTick() bool {
	return r.State == decisionStateOpen || !r.projected() || r.auditPending()
}

// auditPending reports whether a closed record still owes its audit: an
// answer its needs_me journal line and attested decision.answered event, an
// expiry, withdrawal or supersession its event. Bead effects may have been
// fenced; the audit is always finished.
func (r decisionRecord) auditPending() bool {
	switch r.State {
	case decisionStateAnswered:
		return r.Answer != nil && r.Answer.Note != "" && (!r.stepDone(decisionStepJournal) || !r.stepDone(decisionStepEvent))
	case decisionStateExpired, decisionStateWithdrawn, decisionStateSuperseded:
		return !r.stepDone(decisionStepEvent)
	}
	return false
}

// expired reports whether an open record is past its deadline.
func (r decisionRecord) expired(now time.Time) bool {
	return r.ExpiresAt != nil && !now.Before(*r.ExpiresAt)
}

// option resolves an answer's choice, an option id or its ordinal, against
// the current rev.
func (r decisionRecord) option(choice string) (decisionOption, error) {
	choice = strings.TrimSpace(choice)
	for _, o := range r.Options {
		if o.ID == choice || strconv.Itoa(o.N) == choice {
			return o, nil
		}
	}
	listed := make([]map[string]any, 0, len(r.Options))
	for _, o := range r.Options {
		listed = append(listed, map[string]any{"id": o.ID, "n": o.N, "label": o.Label})
	}
	details := map[string]any{"decision": r.ID, "rev": r.Rev, "options": listed}
	if len(r.Options) == 0 {
		return decisionOption{}, decisionErr(qmpErr(qmpInvalidOption, details, "no option %s; this question has no options (use free text)", choice))
	}
	return decisionOption{}, decisionErr(qmpErr(qmpInvalidOption, details, "no option %s; the question has %d (%s)", choice, len(r.Options), r.question().Choices()))
}

// anchorFit is how a read of the bead's notes relates to a record's anchor.
type anchorFit int

const (
	// anchorHolds: the anchor's lines are the notes' prefix.
	anchorHolds anchorFit = iota
	// anchorBehind: the notes are shorter than the anchor. Under the
	// bead's lock (a fresh read) that is a rewrite; a read-only view over
	// a snapshot that may predate the record concludes nothing from it.
	anchorBehind
	// anchorRewritten: the notes no longer start with the anchor's lines.
	anchorRewritten
)

// fit places notes against a. The zero anchor (a record written without
// one) holds everywhere.
func (a decisionAnchor) fit(notes string) anchorFit {
	if a.Lines == 0 && a.Digest == "" {
		return anchorHolds
	}
	lines := noteLines(notes)
	if len(lines) < a.Lines {
		return anchorBehind
	}
	if anchorDigest(lines[:a.Lines]) != a.Digest {
		return anchorRewritten
	}
	return anchorHolds
}

// holds reports whether a's notes are still the prefix of notes.
func (a decisionAnchor) holds(notes string) bool { return a.fit(notes) == anchorHolds }

// tailAction is what the notes written after an open record's anchor
// mean for it.
type tailAction int

const (
	// tailHolds: nothing new is asked or answered; the record stands,
	// whatever else was written (a preview, a status line).
	tailHolds tailAction = iota
	// tailNewAsk: a later QUESTION/OPTIONS block, a QUESTION: line in
	// words, or a CRITICAL: escalation asks something else: a new ask.
	tailNewAsk
	// tailClosed: an answer or close was written past the record by a
	// path that bypassed it: the record is history.
	tailClosed
)

// closesWait reports whether a note written past a record ends the bead's
// wait on it: an answer boundary, a decision's close marker, or a RUN:
// command (the thread moved on to a human-only step, as main reads it). The
// note saying an answer's worker was not prompted is about that earlier
// answer, never a close of what was asked after it.
func closesWait(l string) bool {
	if strings.HasPrefix(l, "the tap answer above was recorded") {
		return false
	}
	return isAnswerBoundaryLine(l) || isQuestionCloseLine(l) || strings.HasPrefix(l, "RUN:")
}

// recordTail reads only the notes after r's anchor. A record whose note has
// not reached the bead yet, or that has no anchor, holds.
func recordTail(r decisionRecord, notes string) (tailAction, NeedsMeQuestion, bool) {
	if r.ProjectedRev < r.Rev || r.Anchor.Lines == 0 {
		return tailHolds, NeedsMeQuestion{}, false
	}
	lines := noteLines(notes)
	if r.Anchor.Lines > len(lines) {
		return tailHolds, NeedsMeQuestion{}, false
	}
	after := lines[r.Anchor.Lines:]
	if slices.ContainsFunc(after, closesWait) {
		return tailClosed, NeedsMeQuestion{}, false
	}
	if ps, ok := parseNeedsMeQuestion(notes); ok {
		if ps.Hash != r.LegacyHash {
			return tailNewAsk, ps, true
		}
		return tailHolds, NeedsMeQuestion{}, false
	}
	// A QUESTION: line, or a CRITICAL: escalation, written past the record
	// asks anew in words: read as a free-text question, it supersedes the
	// record (and an escalation marks the new one critical).
	if slices.ContainsFunc(after, func(l string) bool {
		return strings.HasPrefix(l, "QUESTION:") || strings.HasPrefix(l, "CRITICAL:")
	}) {
		if q, ok := parseFreeTextNeedsMeQuestion(notes); ok && q.Hash != r.LegacyHash {
			return tailNewAsk, q, false
		}
	}
	return tailHolds, NeedsMeQuestion{}, false
}

func noteAnchor(notes string) decisionAnchor {
	lines := noteLines(notes)
	return decisionAnchor{Lines: len(lines), Digest: anchorDigest(lines)}
}

func anchorDigest(lines []string) string {
	return sha256Hex([]byte(strings.Join(lines, "\n")))
}

// ---------------------------------------------------------------------------
// Digests

func normText(s string) string { return strings.Join(strings.Fields(s), " ") }

func digestOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("decisions: digest: %v", err)) // only plain data reaches here
	}
	return "sha256:" + sha256Hex(b)
}

// decisionAuthDigest covers what an answer would authorize.
func decisionAuthDigest(r decisionRecord) string {
	type opt struct {
		ID    string `json:"id"`
		Label string `json:"label"`
		Class *int   `json:"class"`
	}
	var opts []opt
	for _, o := range r.Options {
		opts = append(opts, opt{o.ID, normText(o.Label), o.Class})
	}
	return digestOf(struct {
		Options  []opt            `json:"options"`
		Class    *int             `json:"class"`
		Critical bool             `json:"critical"`
		Binding  *decisionBinding `json:"binding"`
		FreeText string           `json:"free_text"`
	}{opts, r.Class, r.Critical, r.Binding, r.FreeText})
}

// decisionTextDigest covers the words and evidence around it: a change here
// is a revision of the same decision.
func decisionTextDigest(r decisionRecord) string {
	var descs, lines []string
	for _, o := range r.Options {
		descs = append(descs, normText(o.Description))
	}
	for _, l := range r.Legacy.Lines {
		lines = append(lines, normText(l))
	}
	var rec *decisionRecommendation
	if r.Recommendation != nil {
		rec = &decisionRecommendation{Option: r.Recommendation.Option, Rationale: normText(r.Recommendation.Rationale)}
	}
	var exp string
	if r.ExpiresAt != nil {
		exp = r.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return digestOf(struct {
		Question     string                  `json:"question"`
		Details      string                  `json:"details"`
		ClassReason  string                  `json:"class_reason"`
		Rec          *decisionRecommendation `json:"recommendation"`
		Descriptions []string                `json:"descriptions"`
		Evidence     *CardEvidence           `json:"evidence"`
		Lines        []string                `json:"lines"`
		ClassText    string                  `json:"class_text"`
		ExpiresAt    string                  `json:"expires_at"`
	}{normText(r.Question), normText(r.Details), normText(r.ClassReason), rec, descs, r.Evidence, lines, normText(r.Legacy.Class), exp})
}

func (r *decisionRecord) seal(now time.Time) {
	r.AuthDigest = decisionAuthDigest(*r)
	r.TextDigest = decisionTextDigest(*r)
	r.Revisions = append(r.Revisions, decisionRevision{Rev: r.Rev, LegacyHash: r.LegacyHash, TextDigest: r.TextDigest, At: now})
}

// legacyHashOf reports the rev whose legacy hash is h, 0 when none is.
func (r decisionRecord) legacyRev(h string) int {
	for _, v := range slices.Backward(r.Revisions) {
		if v.LegacyHash == h {
			return v.Rev
		}
	}
	if r.LegacyHash == h {
		return r.Rev
	}
	return 0
}

// ---------------------------------------------------------------------------
// Store

func decisionsDir() string { return filepath.Join(stateDir(), "decisions") }

func decisionBeadDir(bead string) (string, error) {
	if !beadName.MatchString(bead) {
		return "", fmt.Errorf("invalid bead id %q", bead)
	}
	return filepath.Join(decisionsDir(), bead), nil
}

func decisionFile(bead, id, name string) string {
	return filepath.Join(decisionsDir(), bead, id, name)
}

func decisionMarkerPath(bead string) string {
	return filepath.Join(decisionsDir(), bead, "active.json")
}

// decisionLocks queues this process's goroutines on a bead before they take
// its flock.
var decisionLocks sync.Map

// withDecisionLock runs fn holding the bead's decision lock, which
// serializes asks, answers, adoption and the ticker's transitions on bead
// across goroutines and processes.
func withDecisionLock(bead string, fn func() error) error {
	if _, err := decisionBeadDir(bead); err != nil {
		return err
	}
	path := filepath.Join(decisionsDir(), bead+".lock")
	m, _ := decisionLocks.LoadOrStore(path, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	return withFlock(decisionsDir(), path, fn)
}

// readDecision loads one record. An open record whose claim exists is read
// as answered: the claim, not the folded object, is what makes it so.
func readDecision(bead, id string) (*decisionRecord, error) {
	if !qmpValidID(qmpIDDecision, id) || !beadName.MatchString(bead) {
		return nil, fs.ErrNotExist
	}
	b, err := os.ReadFile(decisionFile(bead, id, "decision.json"))
	if err != nil {
		return nil, err
	}
	var r decisionRecord
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("decision %s on %s is unreadable: %w", id, bead, err)
	}
	if r.ID != id || r.Bead != bead {
		return nil, fmt.Errorf("decision %s on %s is unreadable: it names %s on %s", id, bead, r.ID, r.Bead)
	}
	if err := qmpCheckVersion(r.V); err != nil {
		return nil, fmt.Errorf("decision %s on %s: %w", id, bead, err)
	}
	if r.State == decisionStateOpen {
		if c, err := readDecisionClaim(bead, id); err == nil {
			a := c.Answer
			r.State, r.Answer = decisionStateAnswered, &a
			if r.ClosedAt == nil {
				at := a.At
				r.ClosedAt = &at
			}
		}
	}
	return &r, nil
}

func readDecisionClaim(bead, id string) (*decisionClaim, error) {
	b, err := os.ReadFile(decisionFile(bead, id, "claim.json"))
	if err != nil {
		return nil, err
	}
	var c decisionClaim
	if err := json.Unmarshal(b, &c); err != nil || c.Decision != id {
		return nil, fmt.Errorf("the claim on decision %s is unreadable", id)
	}
	return &c, nil
}

// listDecisions is every readable record on bead, oldest first.
func listDecisions(bead string) ([]decisionRecord, error) {
	dir, err := decisionBeadDir(bead)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []decisionRecord
	for _, e := range entries {
		if !e.IsDir() || !qmpValidID(qmpIDDecision, e.Name()) {
			continue
		}
		r, err := readDecision(bead, e.Name())
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue // reserved, not yet written
			}
			return nil, err
		}
		out = append(out, *r)
	}
	slices.SortStableFunc(out, func(a, b decisionRecord) int {
		if a.Seq != b.Seq {
			return a.Seq - b.Seq
		}
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// decisionBeads is every bead with a decisions directory, sorted.
func decisionBeads() ([]string, error) {
	entries, err := os.ReadDir(decisionsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && beadName.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out, nil
}

// findDecision finds a record by id on any bead.
func findDecision(id string) (*decisionRecord, error) {
	if !qmpValidID(qmpIDDecision, id) {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "id"}, "%q is not a decision id (dec- and 12 hex)", id)
	}
	beads, err := decisionBeads()
	if err != nil {
		return nil, err
	}
	for _, bead := range beads {
		r, err := readDecision(bead, id)
		if err == nil {
			return r, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return nil, qmpErr(qmpNotFound, map[string]any{"decision": id}, "no decision %s; list them with `quartermaster decision list --all`", id)
}

// openDecision is the bead's open record, nil when it has none.
func openDecision(recs []decisionRecord) *decisionRecord {
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].State == decisionStateOpen {
			r := recs[i]
			return &r
		}
	}
	return nil
}

// saveDecision writes r's folded object and refreshes the bead's marker.
func saveDecision(r *decisionRecord) error {
	r.V = qmpVersion
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := writeAtomicPrivate(decisionFile(r.Bead, r.ID, "decision.json"), append(b, '\n')); err != nil {
		return err
	}
	return refreshDecisionMarker(r.Bead)
}

func appendDecisionEvent(r decisionRecord, ev decisionEvent) error {
	ev.V = qmpVersion
	if ev.At.IsZero() {
		ev.At = decisionNow()
	}
	ev.At = ev.At.UTC()
	return appendPrivateJSONL(decisionFile(r.Bead, r.ID, "events.jsonl"), ev)
}

// refreshDecisionMarker keeps active.json listing the bead's records the
// ticker has work on, so a pass reads those and not every record ever kept.
func refreshDecisionMarker(bead string) error {
	recs, err := listDecisions(bead)
	if err != nil {
		return err
	}
	var ids []string
	for _, r := range recs {
		if r.needsTick() {
			ids = append(ids, r.ID)
		}
	}
	path := decisionMarkerPath(bead)
	if len(ids) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(struct {
		V   int      `json:"v"`
		IDs []string `json:"ids"`
	}{qmpVersion, ids})
	if err != nil {
		return err
	}
	return writeAtomicPrivate(path, append(b, '\n'))
}

// reserveDecision mints an id, reserves its directory, and gives r its id
// and the bead's next seq.
func reserveDecision(r *decisionRecord) error {
	recs, err := listDecisions(r.Bead)
	if err != nil {
		return err
	}
	id, err := reserveDecisionID(r.Bead)
	if err != nil {
		return err
	}
	r.ID, r.Seq = id, 1
	for _, x := range recs {
		r.Seq = max(r.Seq, x.Seq+1)
	}
	return nil
}

// reserveDecisionID mints an id and reserves its directory.
func reserveDecisionID(bead string) (string, error) {
	dir, err := decisionBeadDir(bead)
	if err != nil {
		return "", err
	}
	if err := ensurePrivateDir(decisionsDir()); err != nil {
		return "", err
	}
	if err := ensurePrivateDir(dir); err != nil {
		return "", err
	}
	for range 8 {
		id, err := qmpNewID(qmpIDDecision)
		if err != nil {
			return "", err
		}
		err = os.Mkdir(filepath.Join(dir, id), 0o700)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", errors.New("could not reserve a decision id")
}

// ---------------------------------------------------------------------------
// Errors

// legacyAmbiguous reports whether r's current hash also named another rev
// of r, or any other decision on its bead. Two questions can render alike
// (the same words over a different binding, or the same question asked
// again), so such a hash cannot say which one an operator read, and a
// confirmation for one must never land on the other.
func legacyAmbiguous(recs []decisionRecord, r decisionRecord) bool {
	for _, x := range recs {
		for _, v := range x.Revisions {
			if v.LegacyHash == r.LegacyHash && (x.ID != r.ID || v.Rev != r.Rev) {
				return true
			}
		}
	}
	return false
}

func ambiguousLegacyErr(r decisionRecord) error {
	return decisionErr(qmpErr(qmpDecisionRevised, map[string]any{
		"decision": r.ID, "bead": r.Bead, "current_rev": r.Rev, "legacy_hash": r.LegacyHash, "ambiguous": true, "authorization_changed": false,
	}, "%s's question [%s] reads like an earlier question on the bead, so its hash cannot say which one was read; answer it by id: quartermaster answer %s <option> --question --expect %s",
		r.Bead, r.LegacyHash, r.Bead, r.ref()))
}

// decisionErr gives a protocol error its CLI exit status wherever it
// surfaces (main exits with an exitError's code); its text is the error's.
func decisionErr(qe *qmpError) error { return &exitError{code: qe.ExitCode(), err: qe} }

func answerDetails(a *decisionAnswer) map[string]any {
	if a == nil {
		return nil
	}
	return map[string]any{"option": a.Option, "n": a.N, "label": a.Label, "rev": a.Rev, "by": a.By.Kind, "via": a.Via, "at": a.At}
}

func alreadyAnsweredErr(r decisionRecord) error {
	a := r.Answer
	what := "free text"
	if a != nil && a.Option != "" {
		what = fmt.Sprintf("%s (%d %s)", a.Option, a.N, a.Label)
	}
	via := ""
	if a != nil {
		via = " via " + a.Via
	}
	return decisionErr(qmpErr(qmpAlreadyAnswered, map[string]any{"decision": r.ID, "bead": r.Bead, "answer": answerDetails(a)},
		"%s's question %s was already answered: %s%s; adopt that answer", r.Bead, r.ID, what, via))
}

func decisionNotOpenErr(r decisionRecord) error {
	details := map[string]any{"decision": r.ID, "bead": r.Bead, "state": r.State}
	switch r.State {
	case decisionStateAnswered:
		return alreadyAnsweredErr(r)
	case decisionStateExpired:
		return decisionExpiredErr(r)
	case decisionStateSuperseded:
		details["superseded_by"] = r.SupersededBy
		return decisionErr(qmpErr(qmpDecisionNotOpen, details,
			"%s's question %s was superseded by %s; read that one and answer it", r.Bead, r.ID, r.SupersededBy))
	}
	return decisionErr(qmpErr(qmpDecisionNotOpen, details, "%s's question %s is %s; there is nothing to answer", r.Bead, r.ID, r.State))
}

func decisionRevisedErr(r decisionRecord, rev int, msg string) error {
	if msg == "" {
		msg = fmt.Sprintf("%s's question was revised after you read it (rev %d -> %d). Read it again and answer rev %d.", r.Bead, rev, r.Rev, r.Rev)
	}
	return decisionErr(qmpErr(qmpDecisionRevised, map[string]any{
		"decision": r.ID, "bead": r.Bead, "current_rev": r.Rev, "legacy_hash": r.LegacyHash, "authorization_changed": false,
	}, "%s", msg))
}

func decisionExpiredErr(r decisionRecord) error {
	at := ""
	if r.ExpiresAt != nil {
		at = r.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return decisionErr(qmpErr(qmpDecisionExpired, map[string]any{"decision": r.ID, "bead": r.Bead, "expires_at": at},
		"%s's question %s expired at %s with no answer; nothing was chosen, and its asker re-asks if it is still wanted", r.Bead, r.ID, at))
}

// ---------------------------------------------------------------------------
// Building records

// legacyClassReason is a CLASS line's reason: "7 — production rollout"
// gives "production rollout".
func legacyClassReason(class string) string {
	s := strings.TrimSpace(class)
	if s == "" || s[0] < '0' || s[0] > '9' {
		return s
	}
	s = strings.TrimLeft(s[1:], " ")
	for _, sep := range []string{"—", "–", "-", ":"} {
		if rest, ok := strings.CutPrefix(s, sep); ok {
			return strings.TrimSpace(rest)
		}
	}
	return strings.TrimSpace(s)
}

// decisionFromLegacy is the record a question note already on the bead
// becomes, asked (as far as anyone can tell) by the bead's worker.
func decisionFromLegacy(b Bead, q NeedsMeQuestion, structured bool, now time.Time) decisionRecord {
	asker := qmpActor{Kind: qmpKindWorker, Bead: b.ID, Attestation: qmpAttestation{Level: qmpAttestSystem, Rule: decisionRuleAdoption}}
	r := decisionRecord{
		V: qmpVersion, Rev: 1, Kind: decisionKindQuestion, Bead: b.ID, Source: decisionSourceFreeText,
		AskedBy: &asker, State: decisionStateOpen, Critical: q.isCritical(), ClassReason: legacyClassReason(q.Class),
		FreeText: decisionFreeTextOnly, LegacyHash: q.Hash, Raised: 1, CreatedAt: now,
		Legacy: decisionLegacy{Lines: slices.Clone(q.Lines), Class: q.Class, ClassN: q.ClassN},
		Anchor: noteAnchor(b.Notes), ProjectedRev: 1, ProjectedState: decisionStateOpen, ProjectedAt: &now,
	}
	if q.ClassN >= 0 {
		c := q.ClassN
		r.Class = &c
	}
	var rest []string
	for _, l := range q.Lines {
		if strings.HasPrefix(l, "CRITICAL:") {
			continue
		}
		if r.Question == "" {
			r.Question = l
			continue
		}
		rest = append(rest, l)
	}
	r.Details = strings.Join(rest, "\n")
	if structured {
		r.Source, r.FreeText = decisionSourceNote, decisionFreeTextAllowed
		for _, o := range q.Options {
			r.Options = append(r.Options, decisionOption{ID: "o" + strconv.Itoa(o.Number), N: o.Number, Label: o.Label})
		}
		if n := q.recommendation(); n != nil {
			r.Recommendation = &decisionRecommendation{Option: "o" + strconv.Itoa(*n)}
		}
	}
	r.seal(now)
	return r
}

// decisionAskSpec is one card ask on its way to a record.
type decisionAskSpec struct {
	Card      QuestionCard
	Note      string          // the note it projects
	Legacy    NeedsMeQuestion // that note, parsed
	Binding   *decisionBinding
	ExpiresAt *time.Time
	Asker     qmpActor
}

func decisionFromCard(s decisionAskSpec, now time.Time) decisionRecord {
	card := s.Card
	class := card.Class
	asker := s.Asker
	r := decisionRecord{
		V: qmpVersion, Rev: 1, Kind: decisionKindQuestion, Bead: card.Bead, Source: decisionSourceCard,
		AskedBy: &asker, State: decisionStateOpen, Critical: card.Critical, Class: &class, ClassReason: card.ClassReason,
		Question: card.Question, Details: card.Details, FreeText: decisionFreeTextAllowed, Binding: s.Binding,
		Evidence: card.Evidence, ExpiresAt: s.ExpiresAt, LegacyHash: s.Legacy.Hash, Raised: 1, CreatedAt: now, Note: s.Note,
		Legacy: decisionLegacy{Lines: slices.Clone(s.Legacy.Lines), Class: s.Legacy.Class, ClassN: s.Legacy.ClassN},
	}
	for _, o := range card.Options {
		r.Options = append(r.Options, decisionOption{ID: o.ID, N: o.Number, Label: o.Label, Description: o.Description, Class: o.Class})
	}
	if rec := card.Recommendation; rec != nil && rec.Option >= 1 && rec.Option <= len(card.Options) {
		r.Recommendation = &decisionRecommendation{Option: card.Options[rec.Option-1].ID, Rationale: rec.Rationale}
	}
	r.seal(now)
	return r
}

// mayReplace reports whether a may revise or supersede r: its asker, the
// coordinator or the operator.
func (r decisionRecord) mayReplace(a qmpActor) bool {
	if a.Kind == qmpKindOperator || a.Kind == qmpKindCoordinator || r.AskedBy == nil {
		return true
	}
	return sameAsker(*r.AskedBy, a)
}

func sameAsker(x, y qmpActor) bool {
	return x.Kind == y.Kind && x.Bead == y.Bead && x.Name == y.Name
}

func actorLabel(a *qmpActor) string {
	if a == nil {
		return "someone"
	}
	switch {
	case a.Kind == qmpKindWorker && a.Bead != "":
		return a.Bead + "'s worker"
	case a.Name != "":
		return a.Name
	}
	return a.Kind
}

// supersede closes old in favor of next (not yet saved), both in memory.
func supersede(old, next *decisionRecord, by qmpActor, rule string, now time.Time) {
	old.State, old.SupersededBy, old.ClosedAt = decisionStateSuperseded, next.ID, &now
	b := by
	old.ClosedBy = &b
	old.Reason = rule
	// Supersession projects no note of its own: the next question's note
	// is the bead moving on.
	old.ProjectedRev, old.ProjectedState = old.Rev, decisionStateSuperseded
	next.Supersedes = old.ID
}

// ---------------------------------------------------------------------------
// Asking

// decisionAskResult is what an ask did.
type decisionAskResult struct {
	Outcome  string
	Decision decisionRecord
	Previous *decisionRecord // the record a supersession closed
	Warning  string
}

// askDecisionLocked applies the ask table to a card ask on b, with the
// bead's lock held and b freshly read, and saves the records it changed. A
// new or revised rev is saved unprojected: the caller projects it (note,
// status, journal). env lets an earlier answer still being recorded land
// its note before a new question's.
func askDecisionLocked(env decisionBeadEnv, b Bead, s decisionAskSpec, now time.Time) (decisionAskResult, error) {
	recs, err := listDecisions(b.ID)
	if err != nil {
		return decisionAskResult{}, err
	}
	next := decisionFromCard(s, now)
	next.PriorNotes = noteAnchor(b.Notes)
	open := openDecision(recs)
	if open != nil && open.Anchor.holds(b.Notes) {
		// What the notes say past the open record decides what this ask
		// meets: a question already answered or closed in them is no
		// longer open, and a newer block written there is the record now.
		if open, _, err = settleOpenLocked(b, open, now); err != nil {
			return decisionAskResult{}, err
		}
	}
	opened := func() error {
		if err := reserveDecision(&next); err != nil {
			return err
		}
		if err := fenceForSuccessorLocked(env, b.ID, next.ID, true, now); err != nil {
			return err
		}
		// The fence may have landed an earlier answer's note: the new
		// question is asked over the notes as they are now.
		if env.show != nil {
			fresh, err := env.show(b.ID)
			if err != nil {
				return err
			}
			next.PriorNotes = noteAnchor(fresh.Notes)
		}
		return nil
	}
	if open != nil && !open.Anchor.holds(b.Notes) {
		// The notes (read under the lock) were rewritten under it: it no
		// longer describes this bead, whoever asked it.
		if err := opened(); err != nil {
			return decisionAskResult{}, err
		}
		supersede(open, &next, qmpSystemActor(decisionRuleNotesMoved), decisionRuleNotesMoved, now)
		if err := saveSuperseded(open, &next, now); err != nil {
			return decisionAskResult{}, err
		}
		return decisionAskResult{Outcome: decisionOutcomeSuperseded, Decision: next, Previous: open,
			Warning: "this replaced an open question whose notes were rewritten; links the operator holds for it now refuse"}, nil
	}
	if open == nil {
		if err := opened(); err != nil {
			return decisionAskResult{}, err
		}
		if err := saveDecision(&next); err != nil {
			return decisionAskResult{}, err
		}
		if err := appendDecisionEvent(next, decisionEvent{At: now, Kind: decisionOutcomeOpened, Rev: 1, By: next.AskedBy}); err != nil {
			return decisionAskResult{}, err
		}
		return decisionAskResult{Outcome: decisionOutcomeOpened, Decision: next}, nil
	}
	if open.AuthDigest == next.AuthDigest && open.TextDigest == next.TextDigest {
		open.Raised++
		if err := saveDecision(open); err != nil {
			return decisionAskResult{}, err
		}
		if err := appendDecisionEvent(*open, decisionEvent{At: now, Kind: decisionOutcomeDeduped, Rev: open.Rev, By: &s.Asker, Raised: open.Raised}); err != nil {
			return decisionAskResult{}, err
		}
		return decisionAskResult{Outcome: decisionOutcomeDeduped, Decision: *open}, nil
	}
	if !open.mayReplace(s.Asker) {
		return decisionAskResult{}, decisionErr(qmpErr(qmpDecisionAlreadyOpen, map[string]any{
			"decision": open.ID, "rev": open.Rev, "bead": b.ID, "asked_by": open.AskedBy,
		}, "%s already has an open question (%s, asked by %s); leave it, or ask the coordinator to replace it", b.ID, open.ref(), actorLabel(open.AskedBy)))
	}
	const warn = "this replaced an open question; links the operator holds for it now refuse"
	if open.AuthDigest == next.AuthDigest {
		revised := reviseWith(*open, next, now)
		revised.Note, revised.PriorNotes = s.Note, next.PriorNotes
		if err := saveDecision(&revised); err != nil {
			return decisionAskResult{}, err
		}
		if err := appendDecisionEvent(revised, decisionEvent{At: now, Kind: decisionOutcomeRevised, Rev: revised.Rev, By: &s.Asker}); err != nil {
			return decisionAskResult{}, err
		}
		return decisionAskResult{Outcome: decisionOutcomeRevised, Decision: revised, Warning: warn}, nil
	}
	if err := opened(); err != nil {
		return decisionAskResult{}, err
	}
	supersede(open, &next, s.Asker, decisionOutcomeSuperseded, now)
	if err := saveSuperseded(open, &next, now); err != nil {
		return decisionAskResult{}, err
	}
	return decisionAskResult{Outcome: decisionOutcomeSuperseded, Decision: next, Previous: open, Warning: warn}, nil
}

// fenceForSuccessorLocked readies a bead for a new record (successor): an
// earlier record whose projection is unfinished (an answer claimed while
// its note failed, an expiry whose note failed) must never act on the new
// question's wait. When the new question's note is still to be written
// (writeNotes: a card ask), the earlier note lands first, so the bead's
// history stays in order; a failure there refuses the ask. What is left
// (setting the status, prompting the worker) is dropped; the journal keeps
// an answer.
func fenceForSuccessorLocked(env decisionBeadEnv, bead, successor string, writeNotes bool, now time.Time) error {
	recs, err := listDecisions(bead)
	if err != nil {
		return err
	}
	for i := range recs {
		r := &recs[i]
		if r.State == decisionStateOpen || r.projected() || r.ID == successor {
			continue
		}
		if note := pendingCloseNote(*r); writeNotes && note != "" && env.note != nil && env.show != nil && !r.stepDone(decisionStepNote) {
			// Only onto a bead still waiting on that earlier question,
			// read now: over a question written straight to the notes, a
			// RUN: command or an answer by another path, it is dropped.
			b, err := env.show(bead)
			if err != nil {
				return err
			}
			if stillWaitingOn(*r, b) {
				if err := r.doStep(decisionStepNote, func() error { return env.note(bead, note) }); err != nil {
					return fmt.Errorf("%s's earlier question %s is still being recorded on the bead (%v); ask again once it lands", bead, r.ID, err)
				}
			}
		}
		r.FencedBy = successor
		if err := markProjected(r, now); err != nil {
			return err
		}
		// The audit is not a bead effect: it is attempted now and, if the
		// journal or the event sink is down, kept pending (auditPending)
		// for the ticker to retry; it never touches the newer wait.
		_ = finishAudit(r, now)
		_ = appendDecisionEvent(*r, decisionEvent{At: now, Kind: "fenced", Rev: r.Rev, SupersededBy: successor})
	}
	return nil
}

// pendingCloseNote is the note an unfinished terminal record still owes the
// bead.
func pendingCloseNote(r decisionRecord) string {
	switch r.State {
	case decisionStateAnswered:
		if r.Answer != nil {
			return r.Answer.Note
		}
	case decisionStateExpired:
		return expiryNote(r)
	case decisionStateWithdrawn:
		if r.ClosedBy != nil {
			return withdrawalNote(r, *r.ClosedBy, r.Reason)
		}
	}
	return ""
}

// reviseWith is open at its next rev, carrying next's words: same id, same
// options and authorization, new text.
func reviseWith(open, next decisionRecord, now time.Time) decisionRecord {
	r := open
	r.Rev++
	r.Question, r.Details, r.ClassReason = next.Question, next.Details, next.ClassReason
	r.Recommendation, r.Evidence, r.ExpiresAt = next.Recommendation, next.Evidence, next.ExpiresAt
	r.Legacy, r.LegacyHash = next.Legacy, next.LegacyHash
	for i := range r.Options {
		if i < len(next.Options) {
			r.Options[i].Description = next.Options[i].Description
		}
	}
	r.RevisedAt = &now
	r.Revisions = slices.Clone(open.Revisions)
	r.seal(now)
	return r
}

func saveSuperseded(old, next *decisionRecord, now time.Time) error {
	if err := saveDecision(next); err != nil {
		return err
	}
	if err := saveDecision(old); err != nil {
		return err
	}
	if err := appendDecisionEvent(*old, decisionEvent{At: now, Kind: decisionStateSuperseded, Rev: old.Rev, By: old.ClosedBy, SupersededBy: next.ID, Rule: old.Reason}); err != nil {
		return err
	}
	if err := appendDecisionEvent(*next, decisionEvent{At: now, Kind: decisionOutcomeOpened, Rev: next.Rev, By: next.AskedBy, Supersedes: old.ID}); err != nil {
		return err
	}
	_ = finishAudit(old, now) // kept pending and retried by the ticker if the sink is down
	return nil
}

// ---------------------------------------------------------------------------
// Adoption: the record-first question lookup

// stillWaitingOn reports whether b, read under the bead's lock, still waits
// on r: needs_me, r's anchor holds, and nothing written past it (apart from
// r's own projected note and its delivery diagnostic) closes the wait or
// asks anew. A terminal effect of r (its note, the status, a prompt) is
// only taken while this holds, so it can never land on a newer wait: a
// question written straight to the notes and not yet adopted, a RUN:
// command, or an answer by another path.
func stillWaitingOn(r decisionRecord, b Bead) bool {
	if b.Status != StatusNeedsMe || r.Anchor.Lines == 0 || r.Anchor.fit(b.Notes) != anchorHolds {
		return false
	}
	lines := noteLines(b.Notes)
	own := map[string]int{}
	if r.stepDone(decisionStepNote) {
		for _, l := range noteLines(pendingCloseNote(r)) {
			own[l]++
		}
	}
	kept := slices.Clone(lines[:r.Anchor.Lines])
	for _, l := range lines[r.Anchor.Lines:] {
		if own[l] > 0 {
			own[l]--
			continue
		}
		kept = append(kept, l)
	}
	open := r
	open.State, open.ProjectedRev = decisionStateOpen, r.Rev
	act, _, _ := recordTail(open, strings.Join(kept, "\n"))
	return act == tailHolds
}

// notesMovedSinceAsk reports whether, for a rev whose note has not fully
// reached the bead, anything other than housekeeping (and its own note, if
// that landed) was written since it was asked, or the notes were rewritten:
// the asker's moment has passed, and the rev is withdrawn, not projected
// over what came after.
func notesMovedSinceAsk(r decisionRecord, notes string) bool {
	p := r.PriorNotes
	if p.Lines == 0 && p.Digest == "" {
		return false
	}
	lines := noteLines(notes)
	if len(lines) < p.Lines || anchorDigest(lines[:p.Lines]) != p.Digest {
		return true
	}
	extra := lines[p.Lines:]
	if r.stepDone(decisionStepNote) {
		mine := noteLines(r.Note)
		if len(extra) < len(mine) || !slices.Equal(extra[:len(mine)], mine) {
			return true
		}
		extra = extra[len(mine):]
	}
	return slices.ContainsFunc(extra, func(l string) bool { return !isNonAnswerHousekeepingNote(l) })
}

// withdrawUnprojected withdraws an open rev whose note never landed before
// the bead moved on: no note, no status.
func withdrawUnprojected(r *decisionRecord, now time.Time) error {
	return closeOpenDecisionLocked(decisionBeadEnv{}, r, decisionStateWithdrawn, qmpSystemActor(decisionRuleNotesMoved),
		"the bead moved on before the question reached it", "", "", now)
}

// settleOpenLocked applies the notes written after an anchored open record
// to it: it holds; a later block or QUESTION: line is a new ask (the
// revised or superseding record is returned); or an answer or close
// written past it withdraws it (closed is true, and nil is returned).
func settleOpenLocked(b Bead, open *decisionRecord, now time.Time) (rec *decisionRecord, closed bool, err error) {
	if open.ProjectedRev < open.Rev && notesMovedSinceAsk(*open, b.Notes) {
		err = withdrawUnprojected(open, now)
		return nil, err == nil, err
	}
	switch act, q, structured := recordTail(*open, b.Notes); act {
	case tailNewAsk:
		rec, err = adoptLocked(b, open, q, structured, now)
		return rec, false, err
	case tailClosed:
		err = closeOpenDecisionLocked(decisionBeadEnv{}, open, decisionStateWithdrawn, qmpSystemActor(decisionRuleClosedNotes),
			"the notes record an answer or close past it", "", "", now)
		return nil, err == nil, err
	}
	return open, false, nil
}

// liveQuestionLocked is b's live question as a record, with the bead's lock
// held: its open record, adopting the question its notes ask when it has
// none. Of the notes written after an open record, a later QUESTION/OPTIONS
// block or QUESTION: line is a new ask (revising or superseding it), and an
// answer or close written by a path that bypassed the record withdraws it;
// any other note leaves it as it is. Nil when b is not needs_me, waits on a
// RUN: command, or asks nothing.
func liveQuestionLocked(b Bead, now time.Time) (*decisionRecord, error) {
	if b.Status != StatusNeedsMe || pendingCommand(b.Notes) != "" {
		return nil, nil
	}
	recs, err := listDecisions(b.ID)
	if err != nil {
		return nil, err
	}
	open := openDecision(recs)
	// b is read under the lock, so it is the bead now: notes that no longer
	// start with the record's anchor (shorter or different) were rewritten.
	if open != nil && open.Anchor.holds(b.Notes) {
		settled, closed, err := settleOpenLocked(b, open, now)
		if err != nil || !closed {
			return settled, err
		}
		if recs, err = listDecisions(b.ID); err != nil {
			return nil, err
		}
		open = nil
	}
	ps, structured := parseNeedsMeQuestion(b.Notes)
	q, ok := ps, structured
	if !ok {
		q, ok = parseFreeTextNeedsMeQuestion(b.Notes)
	}
	if !ok {
		return nil, nil
	}
	// An answer (or other close) claimed this very question and has not yet
	// reached the bead: it stands, and no second record opens for it.
	if n := len(recs); n > 0 {
		last := recs[n-1]
		if last.State != decisionStateOpen && !last.projected() && last.LegacyHash == q.Hash && last.Anchor.holds(b.Notes) {
			return &last, nil
		}
	}
	return adoptLocked(b, open, q, structured, now)
}

// adoptLocked records the question b's notes ask: a revision of prev when
// it authorizes the same, else a new record superseding prev (if any).
func adoptLocked(b Bead, prev *decisionRecord, q NeedsMeQuestion, structured bool, now time.Time) (*decisionRecord, error) {
	next := decisionFromLegacy(b, q, structured, now)
	if prev != nil && prev.Anchor.holds(b.Notes) && prev.AuthDigest == next.AuthDigest {
		r := reviseWith(*prev, next, now)
		r.Note = ""
		r.Anchor = next.Anchor
		r.ProjectedRev, r.ProjectedState, r.ProjectedAt = r.Rev, decisionStateOpen, &now
		if err := saveDecision(&r); err != nil {
			return nil, err
		}
		if err := appendDecisionEvent(r, decisionEvent{At: now, Kind: decisionOutcomeRevised, Rev: r.Rev, Rule: decisionRuleAdoption}); err != nil {
			return nil, err
		}
		return &r, nil
	}
	if err := reserveDecision(&next); err != nil {
		return nil, err
	}
	// The question being adopted is already on the bead: an earlier
	// record's unfinished note would land after it, so none is written.
	if err := fenceForSuccessorLocked(decisionBeadEnv{}, b.ID, next.ID, false, now); err != nil {
		return nil, err
	}
	if prev != nil {
		rule := decisionRuleAdoption
		if !prev.Anchor.holds(b.Notes) {
			rule = decisionRuleNotesMoved
		}
		supersede(prev, &next, qmpSystemActor(rule), rule, now)
		if err := saveSuperseded(prev, &next, now); err != nil {
			return nil, err
		}
		return &next, nil
	}
	if err := saveDecision(&next); err != nil {
		return nil, err
	}
	if err := appendDecisionEvent(next, decisionEvent{At: now, Kind: decisionOutcomeOpened, Rev: 1, By: next.AskedBy, Rule: decisionRuleAdoption}); err != nil {
		return nil, err
	}
	return &next, nil
}

// liveQuestionRecord takes the bead's lock, reads the bead under it, and
// returns that read and liveQuestionLocked on it: what is adopted is
// always what the bead says now, never a snapshot an ask overtook.
func liveQuestionRecord(show func(string) (Bead, error), id string) (Bead, *decisionRecord, error) {
	var (
		b   Bead
		rec *decisionRecord
	)
	err := withDecisionLock(id, func() error {
		var err error
		if b, err = show(id); err != nil {
			return err
		}
		rec, err = liveQuestionLocked(b, decisionNow())
		return err
	})
	return b, rec, err
}

// questionDecisionView is b's live question read record-first, writing
// nothing: the open record's view, or what the notes ask when there is no
// record yet (the next locked read or the ticker adopts it). It is the
// lookup every reader of questions moves onto.
func questionDecisionView(b Bead) (NeedsMeQuestion, *decisionRecord, bool) {
	if b.Status != StatusNeedsMe || pendingCommand(b.Notes) != "" {
		return NeedsMeQuestion{}, nil, false
	}
	if recs, err := listDecisions(b.ID); err == nil {
		if open := openDecision(recs); open != nil && open.Anchor.fit(b.Notes) != anchorRewritten {
			if act, _, _ := recordTail(*open, b.Notes); act == tailHolds {
				if open.expired(decisionNow()) {
					return NeedsMeQuestion{}, open, false // past its deadline: nothing to answer
				}
				return open.question(), open, true
			}
		}
	}
	q, ok := parseTappableNeedsMeQuestion(b.Notes)
	return q, nil, ok
}

// liveDecisionQuestion is liveTapQuestion read record-first.
func liveDecisionQuestion(t Thread) (NeedsMeQuestion, *decisionRecord, bool) {
	if t.Bead.Status != StatusNeedsMe || answered(t) || runCommand(t) != "" {
		return NeedsMeQuestion{}, nil, false
	}
	return questionDecisionView(t.Bead)
}

// ---------------------------------------------------------------------------
// Answering

// parseDecisionExpect reads an --expect value: dec-<id>@<rev>, or the 8-hex
// legacy hash of a question's current rev.
func parseDecisionExpect(expect string) (id string, rev int, legacy string, err error) {
	expect = strings.TrimSpace(expect)
	if m := decisionExpectRE.FindStringSubmatch(expect); m != nil {
		rev, _ = strconv.Atoi(m[2])
		return m[1], rev, "", nil
	}
	if legacyHashRE.MatchString(expect) {
		return "", 0, expect, nil
	}
	return "", 0, "", decisionErr(qmpErr(qmpInvalidRequest, map[string]any{"field": "expect"},
		"--expect %q is neither dec-<id>@<rev> nor an 8-hex question hash", expect))
}

// resolveAnswerLocked finds the record an answer to b names by expect, with
// the bead's lock held and b freshly read, and refuses in the protocol's
// order: no such decision; not open (an answered one reports the answer
// that won); an old rev; past its deadline. A bead no longer waiting on the
// question refuses as it always has.
func resolveAnswerLocked(b Bead, expect string, now time.Time) (*decisionRecord, error) {
	id, rev, legacy, err := parseDecisionExpect(expect)
	if err != nil {
		return nil, err
	}
	live, err := liveQuestionLocked(b, now)
	if err != nil {
		return nil, err
	}
	res := answerResolution{b: b, live: live, now: now}
	if id != "" {
		return res.byID(id, rev)
	}
	return res.byLegacy(legacy)
}

// answerResolution is one answer's view of its bead, fresh under the lock:
// the bead and its live question record.
type answerResolution struct {
	b    Bead
	live *decisionRecord
	now  time.Time
}

// gone is the refusal when the bead no longer waits on a question.
func (a answerResolution) gone() error {
	if a.b.Status != StatusNeedsMe {
		return fmt.Errorf("the question is gone: %s is %s, not needs_me", a.b.ID, a.b.Status)
	}
	return fmt.Errorf("the question is gone: %s no longer has a live question", a.b.ID)
}

// open checks an open record's deadline and that the bead still waits on it.
func (a answerResolution) open(r *decisionRecord) (*decisionRecord, error) {
	if r.expired(a.now) {
		return nil, decisionExpiredErr(*r)
	}
	if a.live == nil || a.live.ID != r.ID {
		return nil, a.gone()
	}
	return r, nil
}

// byID resolves dec-<id>@<rev>.
func (a answerResolution) byID(id string, rev int) (*decisionRecord, error) {
	r, err := readDecision(a.b.ID, id)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, decisionErr(qmpErr(qmpNotFound, map[string]any{"decision": id, "bead": a.b.ID},
			"%s has no decision %s; read its question with `quartermaster decision show %s`", a.b.ID, id, a.b.ID))
	}
	if err != nil {
		return nil, err
	}
	if r.State != decisionStateOpen {
		return nil, decisionNotOpenErr(*r)
	}
	if rev != r.Rev {
		return nil, decisionRevisedErr(*r, rev, "")
	}
	return a.open(r)
}

// byLegacy resolves an 8-hex hash: only the current rev of the open
// question matches; any other hash is refused with what the bead asks now,
// or, when it asks nothing, with what became of the question it named.
func (a answerResolution) byLegacy(legacy string) (*decisionRecord, error) {
	live := a.live
	recs, err := listDecisions(a.b.ID)
	if err != nil {
		return nil, err
	}
	if live != nil && live.LegacyHash == legacy {
		if live.State != decisionStateOpen {
			return nil, decisionNotOpenErr(*live)
		}
		if legacyAmbiguous(recs, *live) {
			return nil, ambiguousLegacyErr(*live)
		}
		return a.open(live)
	}
	if live != nil && live.State == decisionStateOpen {
		q := live.question()
		changed := fmt.Sprintf("the question changed: %s now asks [%s] %s, not [%s]", a.b.ID, q.Hash, q.Summary(), legacy)
		if len(q.Options) > 0 {
			changed = fmt.Sprintf("the question changed: %s now asks [%s] %s (%s), not [%s]", a.b.ID, q.Hash, q.Summary(), q.Choices(), legacy)
		}
		if rev := live.legacyRev(legacy); rev > 0 {
			return nil, decisionRevisedErr(*live, rev, changed)
		}
		for _, r := range slices.Backward(recs) {
			if r.State == decisionStateSuperseded && r.legacyRev(legacy) > 0 {
				return nil, decisionErr(qmpErr(qmpDecisionNotOpen, map[string]any{
					"decision": r.ID, "bead": a.b.ID, "state": r.State, "superseded_by": r.SupersededBy, "current": live.ref(),
				}, "%s (%s was superseded by %s)", changed, r.ID, r.SupersededBy))
			}
		}
		return nil, errors.New(changed)
	}
	for _, r := range slices.Backward(recs) {
		if r.State != decisionStateOpen && r.legacyRev(legacy) > 0 {
			return nil, decisionNotOpenErr(r)
		}
	}
	if live != nil {
		return nil, decisionNotOpenErr(*live)
	}
	return nil, a.gone()
}

// claimDecisionLocked makes a the answer to r, with the bead's lock held:
// claim.json is linked into place exclusively, so of any number of racing
// answers exactly one claims. A loser gets already_answered naming the
// winner; the same key and request again gets the winner back with
// deduped true. On success r is answered and saved.
func claimDecisionLocked(r *decisionRecord, a decisionAnswer) (winner *decisionAnswer, deduped bool, err error) {
	dir := filepath.Dir(decisionFile(r.Bead, r.ID, "decision.json"))
	if err := ensurePrivateDir(dir); err != nil {
		return nil, false, err
	}
	b, err := json.MarshalIndent(decisionClaim{V: qmpVersion, Decision: r.ID, Answer: a}, "", "  ")
	if err != nil {
		return nil, false, err
	}
	tmp, err := os.CreateTemp(dir, ".claim-*")
	if err != nil {
		return nil, false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	_, werr := tmp.Write(append(b, '\n'))
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return nil, false, werr
	}
	claim := decisionFile(r.Bead, r.ID, "claim.json")
	if err := os.Link(tmpName, claim); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return nil, false, err
		}
		c, rerr := readDecisionClaim(r.Bead, r.ID)
		if rerr != nil {
			return nil, false, rerr
		}
		if a.Key != "" && c.Answer.Key == a.Key && c.Answer.RequestDigest == a.RequestDigest {
			return &c.Answer, true, nil
		}
		lost := *r
		lost.State, lost.Answer = decisionStateAnswered, &c.Answer
		return nil, false, alreadyAnsweredErr(lost)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	at := a.At
	r.State, r.Answer, r.ClosedAt = decisionStateAnswered, &a, &at
	by := a.By
	r.ClosedBy = &by
	if err := saveDecision(r); err != nil {
		// The claim stands; the ticker folds it in on its next pass.
		return &a, false, nil
	}
	_ = appendDecisionEvent(*r, decisionEvent{At: a.At, Kind: decisionStateAnswered, Rev: a.Rev, By: &by, Option: a.Option})
	return &a, false, nil
}

// markProjected records that r's current rev and state reached the bead.
func markProjected(r *decisionRecord, now time.Time) error {
	r.ProjectedRev, r.ProjectedState, r.ProjectedAt = r.Rev, r.State, &now
	return saveDecision(r)
}

// Projection steps, logged on the record as each one lands, so a retry of
// an interrupted projection (the ticker's, or the asker's own re-ask)
// continues where it stopped and never repeats a note.
const (
	decisionStepNote    = "note"
	decisionStepStatus  = "status"
	decisionStepJournal = "journal"
	decisionStepEvent   = "event"
)

// decisionSteps are the projection steps done for one transition (a rev
// and state); a new transition starts with none.
type decisionSteps struct {
	For  string   `json:"for"`
	Done []string `json:"done"`
}

func (r decisionRecord) transitionKey() string { return fmt.Sprintf("%d/%s", r.Rev, r.State) }

func (r decisionRecord) stepDone(step string) bool {
	p := r.Projection
	return p != nil && p.For == r.transitionKey() && slices.Contains(p.Done, step)
}

// doStep runs fn unless step is already done for r's current transition,
// and records it as done once fn succeeds.
func (r *decisionRecord) doStep(step string, fn func() error) error {
	if r.stepDone(step) {
		return nil
	}
	if err := fn(); err != nil {
		return err
	}
	if r.Projection == nil || r.Projection.For != r.transitionKey() {
		r.Projection = &decisionSteps{For: r.transitionKey()}
	}
	r.Projection.Done = append(r.Projection.Done, step)
	return saveDecision(r)
}

// decisionQMPEvent is r's transition as a protocol event.
func decisionQMPEvent(r decisionRecord, kind string, now time.Time, data map[string]any) qmpEvent {
	b, _ := json.Marshal(data)
	return qmpEvent{
		Kind: kind, At: now, Audience: []string{"desk", "device"},
		Subject: qmpSubject{Bead: r.Bead, Run: r.Run, Decision: r.ID},
		Data:    b,
		Text:    fmt.Sprintf("%s: %s", r.Bead, shortTitle(r.question().Summary(), 100)),
	}
}

// ---------------------------------------------------------------------------
// Withdrawal and expiry

// decisionBeadEnv is how the decision transitions reach a bead.
type decisionBeadEnv struct {
	show      func(id string) (Bead, error)
	note      func(id, text string) error
	setStatus func(id, status string) error
	// tell prompts the bead's worker when it is at rest; nil or an error
	// leaves the note as the only word.
	tell func(bead, text string) error
}

// closeOpenDecisionLocked moves an open record to a terminal state other
// than answered (expired, withdrawn), projects its note (when note is not
// "") and, when the bead still waits on it, hands the bead back to its
// worker: in_progress, and a prompt when tell is set. Nothing is chosen.
func closeOpenDecisionLocked(env decisionBeadEnv, r *decisionRecord, state string, by qmpActor, reason, note, prompt string, now time.Time) error {
	r.State, r.ClosedAt, r.Reason = state, &now, reason
	b := by
	r.ClosedBy = &b
	if note == "" {
		r.ProjectedRev, r.ProjectedState, r.ProjectedAt = r.Rev, state, &now
	}
	if err := saveDecision(r); err != nil {
		return err
	}
	_ = appendDecisionEvent(*r, decisionEvent{At: now, Kind: state, Rev: r.Rev, By: &b, Rule: by.Attestation.Rule, Reason: reason})
	_ = finishAudit(r, now) // kept pending and retried by the ticker if the sink is down
	if note == "" {
		return nil
	}
	return projectClose(env, r, note, prompt, now)
}

// projectClose writes an expiry or withdrawal note and returns a bead still
// waiting on the question to its worker.
func projectClose(env decisionBeadEnv, r *decisionRecord, note, prompt string, now time.Time) error {
	// Read the bead now, under the lock: an expiry or withdrawal note, the
	// status and a prompt only go to a bead still waiting on this question.
	// Over a newer question, a RUN: command or an answer by another path
	// the close is recorded and nothing on the bead changes.
	if env.note == nil || env.show == nil {
		return fenceMovedOn(r, now)
	}
	b, err := env.show(r.Bead)
	if err != nil {
		return err
	}
	if !stillWaitingOn(*r, b) {
		return fenceMovedOn(r, now)
	}
	if err := r.doStep(decisionStepNote, func() error {
		if err := env.note(r.Bead, note); err != nil {
			return fmt.Errorf("decision %s is %s, but noting %s failed: %w", r.ID, r.State, r.Bead, err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.doStep(decisionStepStatus, func() error {
		if env.setStatus == nil {
			return nil
		}
		if err := env.setStatus(r.Bead, StatusInProgress); err != nil {
			return fmt.Errorf("decision %s is %s and noted, but returning %s to in_progress failed: %w", r.ID, r.State, r.Bead, err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := markProjected(r, now); err != nil {
		return err
	}
	if env.tell != nil && prompt != "" {
		_ = env.tell(r.Bead, prompt)
	}
	return nil
}

func expiryNote(r decisionRecord) string {
	at := ""
	if r.ExpiresAt != nil {
		at = r.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("DECISION EXPIRED: %s [%s] (%s) expired at %s with no answer; nothing was chosen. Ask again if it is still wanted.", shortTitle(r.question().Summary(), 80), r.LegacyHash, r.ref(), at)
}

func withdrawalNote(r decisionRecord, by qmpActor, reason string) string {
	return fmt.Sprintf("DECISION WITHDRAWN: %s [%s] (%s) by %s: %s", shortTitle(r.question().Summary(), 80), r.LegacyHash, r.ref(), actorLabel(&by), oneLine(reason))
}

// expireDecisionLocked expires an open record past its deadline. Expiry
// never selects an option.
func expireDecisionLocked(env decisionBeadEnv, r *decisionRecord, now time.Time) error {
	prompt := fmt.Sprintf("Your needs_me question on %s (%s) expired at %s with no answer; nothing was chosen. The bead is back to in_progress: ask again if it is still wanted, or carry on without it.",
		r.Bead, shortTitle(r.question().Summary(), 80), r.ExpiresAt.UTC().Format(time.RFC3339))
	return closeOpenDecisionLocked(env, r, decisionStateExpired, qmpSystemActor(decisionRuleExpiresAt), "", expiryNote(*r), prompt, now)
}

// withdrawDecision is `decision withdraw`: the asker (or the coordinator,
// or the operator) takes an open question back. ctxBead is the bead the
// invoking process works for (QUARTERMASTER_BEAD), "" outside a worker: a
// worker may withdraw only its own bead's questions, whatever --by it
// claims, so an attribution never stands in for the context it runs in.
func withdrawDecision(env decisionBeadEnv, id string, by qmpActor, ctxBead, reason string, now time.Time) (decisionRecord, error) {
	if decisionStoreRemote() {
		return decisionRecord{}, errDecisionsElsewhere(ctxBead)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return decisionRecord{}, decisionErr(qmpErr(qmpInvalidRequest, map[string]any{"field": "reason"}, "--reason is required: say why the question is withdrawn"))
	}
	if _, err := qmpText("reason", reason, 2000); err != nil {
		qe, _ := asQMPError(err)
		return decisionRecord{}, decisionErr(qe)
	}
	found, err := findDecision(id)
	if err != nil {
		if qe, ok := asQMPError(err); ok {
			return decisionRecord{}, decisionErr(qe)
		}
		return decisionRecord{}, err
	}
	var out decisionRecord
	err = withDecisionLock(found.Bead, func() error {
		r, err := readDecision(found.Bead, id)
		if err != nil {
			return err
		}
		if r.State != decisionStateOpen {
			return decisionNotOpenErr(*r)
		}
		if ctxBead != "" && r.Bead != ctxBead {
			return decisionErr(qmpErr(qmpNotAuthorized, map[string]any{"decision": r.ID, "bead": r.Bead, "caller_bead": ctxBead},
				"this process works for %s, and %s is %s's question; a worker may withdraw only its own bead's questions", ctxBead, r.ref(), r.Bead))
		}
		if !r.mayReplace(by) {
			return decisionErr(qmpErr(qmpNotAuthorized, map[string]any{"decision": r.ID, "asked_by": r.AskedBy},
				"%s was asked by %s; only its asker, the coordinator or the operator may withdraw it", r.ref(), actorLabel(r.AskedBy)))
		}
		if err := closeOpenDecisionLocked(env, r, decisionStateWithdrawn, by, reason, withdrawalNote(*r, by, reason), "", now); err != nil {
			out = *r
			return err
		}
		out = *r
		return nil
	})
	return out, err
}

// ---------------------------------------------------------------------------
// The ticker's pass

// decisionTickEnv is what a pass gives the decisions hook.
type decisionTickEnv struct {
	decisionBeadEnv
	now   time.Time
	beads []Bead // the beads the pass read
	logf  func(format string, args ...any)
}

func init() {
	registerTickHook(tickHook{Name: "decisions", Run: func(t Ticker, p tickPass) error {
		return decisionTick(tickerDecisionEnv(t, p))
	}})
}

func tickerDecisionEnv(t Ticker, p tickPass) decisionTickEnv {
	agents := map[string]*Agent{}
	for _, th := range p.Threads {
		if th.Agent != nil {
			agents[th.Bead.ID] = th.Agent
		}
	}
	env := decisionTickEnv{now: p.Now, beads: p.AllBeads, logf: t.log.Printf}
	env.show, env.note, env.setStatus = t.beads.Show, t.beads.Note, t.beads.SetStatus
	env.tell = func(bead, text string) error {
		a := agents[bead]
		if a == nil || !agentReady(a) {
			return errors.New("its worker is not at rest")
		}
		_, err := promptPiAgent(t.herdr, *a, text)
		return err
	}
	return env
}

// decisionTick is the decisions' share of a pass: adopt the questions
// needs_me beads ask without a record, then for each record with work
// finish an interrupted projection, expire what is past its deadline, and
// withdraw what its bead moved on from. Errors are per bead and logged; one
// bead never stops the rest.
func decisionTick(env decisionTickEnv) error {
	now := env.now
	if now.IsZero() {
		now = decisionNow()
	}
	logf := env.logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	byID := map[string]Bead{}
	var errs []error
	for _, b := range env.beads {
		byID[b.ID] = b
		if b.Status != StatusNeedsMe || !beadName.MatchString(b.ID) || decisionAdopted(b) {
			continue
		}
		if _, ok := parseTappableNeedsMeQuestion(b.Notes); !ok || env.show == nil {
			continue
		}
		// The pass's read only picks the bead; what is adopted is read
		// again under the bead's lock.
		if _, _, err := liveQuestionRecord(env.show, b.ID); err != nil {
			errs = append(errs, fmt.Errorf("adopting %s's question: %w", b.ID, err))
		}
	}
	marked, err := filepath.Glob(filepath.Join(decisionsDir(), "*", "active.json"))
	if err != nil {
		return err
	}
	for _, m := range marked {
		bead := filepath.Base(filepath.Dir(m))
		if !beadName.MatchString(bead) {
			continue
		}
		b, seen := byID[bead]
		if err := withDecisionLock(bead, func() error { return tickBeadLocked(env, bead, b, seen, now) }); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", bead, err))
		}
	}
	for _, e := range errs {
		logf("decisions: %v", e)
	}
	return errors.Join(errs...)
}

// decisionAdopted reports, without taking the lock, whether b's question
// already has its open record and nothing new to adopt.
func decisionAdopted(b Bead) bool {
	recs, err := listDecisions(b.ID)
	if err != nil {
		return false
	}
	open := openDecision(recs)
	if open == nil || open.Anchor.fit(b.Notes) == anchorRewritten {
		return false
	}
	act, _, _ := recordTail(*open, b.Notes)
	return act == tailHolds
}

func tickBeadLocked(env decisionTickEnv, bead string, b Bead, seen bool, now time.Time) error {
	recs, err := listDecisions(bead)
	if err != nil {
		return err
	}
	var errs []error
	latest := ""
	if n := len(recs); n > 0 {
		latest = recs[n-1].ID
	}
	for i := range recs {
		r := &recs[i]
		if !r.needsTick() {
			continue
		}
		switch {
		case r.State == decisionStateOpen && r.ProjectedRev < r.Rev:
			errs = append(errs, projectOpenNote(env.decisionBeadEnv, r, b.Notes, now))
		case r.State == decisionStateOpen && r.expired(now):
			errs = append(errs, expireDecisionLocked(env.decisionBeadEnv, r, now))
		case r.State == decisionStateOpen:
			errs = append(errs, maybeWithdrawLocked(env, r, b, seen, now))
		case !r.projected() && r.ID != latest:
			// A newer question opened before this one's projection
			// finished: what is left never acts on the newer wait.
			errs = append(errs, fenceForSuccessorLocked(decisionBeadEnv{}, bead, latest, false, now))
		case !r.projected() && r.State == decisionStateAnswered:
			errs = append(errs, projectAnswerLocked(env.decisionBeadEnv, r, now))
		case !r.projected() && pendingCloseNote(*r) != "":
			errs = append(errs, projectClose(env.decisionBeadEnv, r, pendingCloseNote(*r), "", now))
		case !r.projected():
			errs = append(errs, markProjected(r, now))
		}
		if fresh, err := readDecision(bead, r.ID); err == nil && fresh.projected() && fresh.auditPending() {
			errs = append(errs, finishAudit(fresh, now))
		}
	}
	return errors.Join(errs...)
}

// maybeWithdrawLocked withdraws an open record whose bead closed or went
// back to work (answered in its pane, or by a path that bypassed the
// record), once a fresh read confirms it and the grace has passed.
func maybeWithdrawLocked(env decisionTickEnv, r *decisionRecord, b Bead, seen bool, now time.Time) error {
	if seen && b.Status == StatusNeedsMe {
		return nil
	}
	if r.ProjectedAt != nil && now.Sub(*r.ProjectedAt) < decisionWithdrawGrace {
		return nil
	}
	if env.show == nil {
		return nil
	}
	fresh, err := env.show(r.Bead)
	if err != nil {
		if errors.Is(err, errBeadNotFound) {
			return closeOpenDecisionLocked(env.decisionBeadEnv, r, decisionStateWithdrawn, qmpSystemActor(decisionRuleBeadClosed), "the bead is gone", "", "", now)
		}
		return err
	}
	switch fresh.Status {
	case StatusNeedsMe:
		return nil
	case StatusClosed:
		return closeOpenDecisionLocked(env.decisionBeadEnv, r, decisionStateWithdrawn, qmpSystemActor(decisionRuleBeadClosed), "the bead closed", "", "", now)
	}
	return closeOpenDecisionLocked(env.decisionBeadEnv, r, decisionStateWithdrawn, qmpSystemActor(decisionRuleResumed), "the bead went back to "+fresh.Status, "", "", now)
}

// projectOpenNote puts an open record's current rev on the bead: its note,
// needs_me, and the ask in the journal, each step logged on the record so
// a retry continues where a failure stopped and never writes the note
// twice. card ask does this itself; the ticker finishes one a failure
// interrupted. prior is the bead's notes before the note, the anchor's
// fallback when the bead cannot be re-read.
func projectOpenNote(env decisionBeadEnv, r *decisionRecord, prior string, now time.Time) error {
	if r.Note == "" {
		return markProjected(r, now)
	}
	if env.note == nil {
		return errors.New("this process cannot note the bead")
	}
	if env.show != nil {
		// The asker's moment may have passed: never raise a question over
		// what the bead went on to (a RUN:, another question, an answer).
		b, err := env.show(r.Bead)
		if err != nil {
			return err
		}
		if notesMovedSinceAsk(*r, b.Notes) {
			return withdrawUnprojected(r, now)
		}
		prior = b.Notes // with the note already in it when that step landed
	}
	fallback := strings.TrimPrefix(prior+"\n"+r.Note, "\n")
	if r.stepDone(decisionStepNote) {
		fallback = prior
	}
	if err := r.doStep(decisionStepNote, func() error {
		if err := env.note(r.Bead, r.Note); err != nil {
			return fmt.Errorf("question card written, but noting %s failed: %w", r.Bead, err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.doStep(decisionStepStatus, func() error {
		if env.setStatus == nil {
			return nil
		}
		if err := env.setStatus(r.Bead, StatusNeedsMe); err != nil {
			return fmt.Errorf("question card written, but setting %s to needs_me failed: %w", r.Bead, err)
		}
		return nil
	}); err != nil {
		return err
	}
	r.Anchor = noteAnchor(fallback)
	if env.show != nil {
		if b, err := env.show(r.Bead); err == nil {
			r.Anchor = noteAnchor(b.Notes)
		}
	}
	class := -1
	if r.Class != nil {
		class = *r.Class
	}
	if err := r.doStep(decisionStepJournal, func() error {
		jText := fmt.Sprintf("ask [%s] C%d: %s", r.LegacyHash, class, shortTitle(r.Question, 120))
		if err := appendJournal(journalRecord{At: now.UTC(), Kind: journalCard, Bead: r.Bead, Class: class, Action: "ask", Pass: true, Text: jText}); err != nil {
			return fmt.Errorf("question card written, but journaling failed: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	kind := qmpEventDecisionOpened
	if r.Rev > 1 {
		kind = qmpEventDecisionRevised
	}
	if err := r.doStep(decisionStepEvent, func() error {
		_, err := qmpEmit(decisionQMPEvent(*r, kind, now, map[string]any{"rev": r.Rev, "class": r.Class, "critical": r.Critical, "legacy_hash": r.LegacyHash}))
		return err
	}); err != nil {
		return fmt.Errorf("question card written, but journaling its event failed: %w", err)
	}
	return markProjected(r, now)
}

// projectAnswerSteps puts a claimed answer on the bead: its note,
// in_progress, its journal line, and the decision.answered event carrying
// the attestation, each step logged on the record so a retry continues
// where a failure stopped and never writes a second answer note. The claim
// already made it the answer: a failure here is reported and the ticker
// finishes the rest. The answer paths call it right after claiming; the
// ticker for one a failure interrupted.
func projectAnswerSteps(env decisionBeadEnv, r *decisionRecord, now time.Time) error {
	a := r.Answer
	if a == nil || a.Note == "" {
		return markProjected(r, now)
	}
	if env.note == nil {
		return errors.New("this process cannot note the bead")
	}
	if err := r.doStep(decisionStepNote, func() error {
		if err := env.note(r.Bead, a.Note); err != nil {
			return fmt.Errorf("noting the answer on %s failed: %w (the answer is claimed as %s and the ticker finishes recording it)", r.Bead, err, r.ref())
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.doStep(decisionStepStatus, func() error {
		if env.setStatus == nil {
			return errors.New("the answer is noted but this process cannot set bead status")
		}
		if err := env.setStatus(r.Bead, StatusInProgress); err != nil {
			return fmt.Errorf("the answer is noted on %s but returning it to in_progress failed: %w", r.Bead, err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.doStep(decisionStepJournal, func() error {
		if err := appendJournal(journalRecord{At: now.UTC(), Kind: journalNeedsMe, Bead: r.Bead, Class: a.JournalClass, Text: a.JournalText}); err != nil {
			return fmt.Errorf("answered, but journaling it failed: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.doStep(decisionStepEvent, func() error {
		if _, err := qmpEmit(decisionAnsweredEvent(*r, now)); err != nil {
			return fmt.Errorf("answered, but journaling its attestation failed: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	return markProjected(r, now)
}

// finishAudit writes a closed record's audit, each step logged, so a
// failure is retried by the ticker until it lands: an answer's needs_me
// journal line and attested decision.answered event, or an expiry's,
// withdrawal's or supersession's event.
func finishAudit(r *decisionRecord, now time.Time) error {
	var kind string
	data := map[string]any{"rev": r.Rev}
	switch r.State {
	case decisionStateAnswered:
		return finishAnswerAudit(r, now)
	case decisionStateExpired:
		kind = qmpEventDecisionExpired
	case decisionStateWithdrawn:
		kind = qmpEventDecisionWithdrawn
	case decisionStateSuperseded:
		kind, data["superseded_by"] = qmpEventDecisionSuperseded, r.SupersededBy
	default:
		return nil
	}
	if r.ClosedBy != nil {
		data["by"], data["rule"] = r.ClosedBy.Kind, r.ClosedBy.Attestation.Rule
	}
	if err := r.doStep(decisionStepEvent, func() error {
		_, err := qmpEmit(decisionQMPEvent(*r, kind, now, data))
		return err
	}); err != nil {
		return fmt.Errorf("decision %s: journaling its %s event failed (retried): %w", r.ID, r.State, err)
	}
	return nil
}

// finishAnswerAudit writes an answered record's audit (the needs_me journal
// line, then the attested decision.answered event), each step logged.
func finishAnswerAudit(r *decisionRecord, now time.Time) error {
	a := r.Answer
	if r.State != decisionStateAnswered || a == nil || a.Note == "" {
		return nil
	}
	if err := r.doStep(decisionStepJournal, func() error {
		return appendJournal(journalRecord{At: now.UTC(), Kind: journalNeedsMe, Bead: r.Bead, Class: a.JournalClass, Text: a.JournalText})
	}); err != nil {
		return fmt.Errorf("decision %s: journaling the answer failed (retried): %w", r.ID, err)
	}
	if err := r.doStep(decisionStepEvent, func() error {
		_, err := qmpEmit(decisionAnsweredEvent(*r, now))
		return err
	}); err != nil {
		return fmt.Errorf("decision %s: journaling the answer's attestation failed (retried): %w", r.ID, err)
	}
	return nil
}

// fenceMovedOn drops what is left of r's bead effects because the bead no
// longer waits on it (stillWaitingOn), keeping its audit.
func fenceMovedOn(r *decisionRecord, now time.Time) error {
	r.FencedBy = "notes"
	if err := markProjected(r, now); err != nil {
		return err
	}
	_ = appendDecisionEvent(*r, decisionEvent{At: now, Kind: "fenced", Rev: r.Rev, Reason: "the bead no longer waits on it"})
	return finishAudit(r, now)
}

// projectAnswerLocked is the ticker finishing an answer's projection, then
// prompting the worker with it (the answer path prompts its own).
func projectAnswerLocked(env decisionBeadEnv, r *decisionRecord, now time.Time) error {
	// Read the bead now, under the lock: an answer whose note never landed
	// is only put on a bead still waiting on its question. A question
	// written since (adopted or not), a RUN: command, or an answer by
	// another path keeps its wait; this answer keeps its claim and audit.
	if env.show == nil {
		return fenceMovedOn(r, now)
	}
	b, err := env.show(r.Bead)
	if err != nil {
		return err
	}
	if !stillWaitingOn(*r, b) {
		return fenceMovedOn(r, now)
	}
	if err := projectAnswerSteps(env, r, now); err != nil {
		return err
	}
	if a := r.Answer; a != nil && env.tell != nil && a.Prompt != "" {
		if err := env.tell(r.Bead, a.Prompt); err != nil && env.note != nil {
			_ = env.note(r.Bead, "the tap answer above was recorded but the worker was not prompted ("+err.Error()+"); prompt it with the answer")
		}
	}
	return nil
}

// decisionAnsweredEvent is the answered transition, carrying the answer's
// attestation: what stands behind who answered.
func decisionAnsweredEvent(r decisionRecord, now time.Time) qmpEvent {
	a := r.Answer
	data := map[string]any{"rev": r.Rev}
	if a != nil {
		data = map[string]any{"rev": a.Rev, "option": a.Option, "n": a.N, "via": a.Via, "by": a.By, "attestation": a.By.Attestation, "legacy_hash": a.LegacyHash, "free_text": a.Text != ""}
	}
	return decisionQMPEvent(r, qmpEventDecisionAnswered, now, data)
}
