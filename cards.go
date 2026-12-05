package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// Structured ask_user and report_milestone cards.
//
// Each bead's active question card lives at <state dir>/cards/<bead>/question.json
// and its append-only milestone log at <state dir>/cards/<bead>/milestones.jsonl.
// Question cards mirror the QUESTION:/OPTIONS:/CLASS: bead-note convention and
// compute their Hash through parseNeedsMeQuestion so approval taps and web views
// share one identity for a live question. Asking one opens (or dedupes,
// revises or supersedes) the bead's decision record (decisions.go), whose
// id, rev and option ids the card carries.

const cardSchemaVersion = 1

type QuestionCard struct {
	Version   int       `json:"version"`
	Bead      string    `json:"bead"`
	CreatedAt time.Time `json:"created_at"`
	Hash      string    `json:"hash"`
	// DecisionID and Rev name the decision record the card asked, and
	// ExpiresAt its deadline when it has one.
	DecisionID string     `json:"decision_id,omitempty"`
	Rev        int        `json:"rev,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	// Binding is the explicit binding the asker gave: rendered in the note
	// with ExpiresAt, so what the operator reads (and the note's hash)
	// names what an answer authorizes and until when.
	Binding        *decisionBinding    `json:"binding,omitempty"`
	Question       string              `json:"question"`
	Details        string              `json:"details,omitempty"`
	Critical       bool                `json:"critical"`
	Class          int                 `json:"class"`
	ClassReason    string              `json:"class_reason,omitempty"`
	Recommendation *CardRecommendation `json:"recommendation,omitempty"`
	Options        []CardOption        `json:"options"`
	Evidence       *CardEvidence       `json:"evidence,omitempty"`
}

type CardRecommendation struct {
	Option    int    `json:"option"`
	Rationale string `json:"rationale,omitempty"`
}

type CardOption struct {
	// ID is the option's frozen id: the asker's (^[a-z][a-z0-9_-]{0,23}$),
	// or o<number> when it gives none.
	ID          string `json:"id,omitempty"`
	Number      int    `json:"number"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Class       *int   `json:"class,omitempty"`
}

type CardEvidence struct {
	PRURL        string           `json:"pr_url,omitempty"`
	PlanDigest   string           `json:"plan_digest,omitempty"`
	RunURLs      []string         `json:"run_urls,omitempty"`
	CostEstimate string           `json:"cost_estimate,omitempty"`
	IAC          *CardIACEvidence `json:"iac,omitempty"`
	Links        []CardLink       `json:"links,omitempty"`
}

type CardIACEvidence struct {
	Tool    string `json:"tool,omitempty"`
	Target  string `json:"target,omitempty"`
	Create  int    `json:"create"`
	Update  int    `json:"update"`
	Replace int    `json:"replace"`
	Delete  int    `json:"delete"`
	Summary string `json:"summary,omitempty"`
	Excerpt string `json:"excerpt,omitempty"`
}

type CardLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type MilestoneRecord struct {
	Version  int                `json:"version"`
	At       time.Time          `json:"at"`
	Bead     string             `json:"bead"`
	Phase    string             `json:"phase"`
	Status   string             `json:"status"`
	Summary  string             `json:"summary"`
	Evidence *MilestoneEvidence `json:"evidence,omitempty"`
}

type MilestoneEvidence struct {
	PRURL      string     `json:"pr_url,omitempty"`
	RunURL     string     `json:"run_url,omitempty"`
	SHA        string     `json:"sha,omitempty"`
	PlanDigest string     `json:"plan_digest,omitempty"`
	Links      []CardLink `json:"links,omitempty"`
}

var validMilestoneStatuses = map[string]bool{
	"info":    true,
	"ok":      true,
	"warn":    true,
	"blocked": true,
}

type cardEnv struct {
	show      func(id string) (Bead, error)
	note      func(id, text string) error
	setStatus func(id, status string) error
	now       func() time.Time
	// getenv is the environment the asker is stamped from (who asked:
	// a bead's worker, the coordinator); nil reads the process's.
	getenv func(string) string
}

func liveCardEnv() cardEnv {
	bd := Beads{}
	return cardEnv{
		show:      bd.Show,
		note:      bd.Note,
		setStatus: bd.SetStatus,
		now:       time.Now,
		getenv:    os.Getenv,
	}
}

func (e cardEnv) env() func(string) string {
	if e.getenv != nil {
		return e.getenv
	}
	return decisionGetenv
}

func (e cardEnv) beadEnv() decisionBeadEnv {
	return decisionBeadEnv{show: e.show, note: e.note, setStatus: e.setStatus}
}

func (e cardEnv) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

func cardsDir() string { return filepath.Join(stateDir(), "cards") }

func beadCardDir(bead string) (string, error) {
	if !beadName.MatchString(bead) {
		return "", fmt.Errorf("invalid bead id %q", bead)
	}
	return filepath.Join(cardsDir(), bead), nil
}

func questionCardPath(bead string) (string, error) {
	dir, err := beadCardDir(bead)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "question.json"), nil
}

func milestonesPath(bead string) (string, error) {
	dir, err := beadCardDir(bead)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "milestones.jsonl"), nil
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

func writeAtomicPrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := ensurePrivateDir(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	if err := writeAtomicMode(path, data, 0o600); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func appendPrivateJSONL(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := ensurePrivateDir(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// readQuestionCard loads a bead's question.json, returning fs.ErrNotExist if absent.
func readQuestionCard(bead string) (QuestionCard, error) {
	p, err := questionCardPath(bead)
	if err != nil {
		return QuestionCard{}, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return QuestionCard{}, err
	}
	var c QuestionCard
	if err := json.Unmarshal(b, &c); err != nil {
		return QuestionCard{}, fmt.Errorf("question card for %s: %w", bead, err)
	}
	if c.Version != cardSchemaVersion {
		return QuestionCard{}, fmt.Errorf("question card for %s: unsupported version %d", bead, c.Version)
	}
	return c, nil
}

// clearQuestionCard removes a bead's active question.json.
func clearQuestionCard(bead string) error {
	p, err := questionCardPath(bead)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// questionCardLive reports whether card still asks bead b's live needs_me
// question. A card with a decision record is live while that record is open
// at the card's rev and the bead waits on it, whatever notes followed it; a
// later QUESTION/OPTIONS block, an answer, or the bead leaving needs_me
// makes it stale. A card without one (asked before records) is live while
// the bead's notes end in its question.
func questionCardLive(card QuestionCard, b Bead) (bool, string) {
	if card.Bead != "" && b.ID != "" && card.Bead != b.ID {
		return false, fmt.Sprintf("card bead %s does not match %s", card.Bead, b.ID)
	}
	if b.Status != StatusNeedsMe {
		return false, fmt.Sprintf("bead is %s, not %s", b.Status, StatusNeedsMe)
	}
	if pendingCommand(b.Notes) != "" {
		return false, "bead is waiting on a RUN command"
	}
	if card.DecisionID != "" {
		if r, err := readDecision(b.ID, card.DecisionID); err == nil {
			switch {
			case r.State != decisionStateOpen:
				return false, fmt.Sprintf("decision %s is %s", r.ID, r.State)
			case r.expired(decisionNow()):
				return false, fmt.Sprintf("decision %s expired at %s", r.ID, r.ExpiresAt.UTC().Format(time.RFC3339))
			case r.LegacyHash != card.Hash:
				return false, fmt.Sprintf("decision %s is at rev %d [%s], not the card's [%s]", r.ID, r.Rev, r.LegacyHash, card.Hash)
			case r.Anchor.fit(b.Notes) != anchorRewritten:
				switch act, q, _ := recordTail(*r, b.Notes); act {
				case tailNewAsk:
					return false, fmt.Sprintf("note question hash [%s] does not match card hash [%s]", q.Hash, card.Hash)
				case tailClosed:
					return false, "the notes record an answer or close past the card's question"
				}
				return true, ""
			}
			// The notes were rewritten under the record: what they ask
			// now decides, as for a card without one.
		}
	}
	q, ok := parseNeedsMeQuestion(b.Notes)
	if !ok {
		return false, "bead notes no longer end in an OPTIONS question"
	}
	if card.Hash == "" || q.Hash != card.Hash {
		return false, fmt.Sprintf("note question hash [%s] does not match card hash [%s]", q.Hash, card.Hash)
	}
	return true, ""
}

// readMilestones reads all valid MilestoneRecord lines for bead.
func readMilestones(bead string) ([]MilestoneRecord, error) {
	p, err := milestonesPath(bead)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []MilestoneRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var m MilestoneRecord
		if json.Unmarshal(line, &m) == nil && m.Version == cardSchemaVersion && m.Phase != "" {
			out = append(out, m)
		}
	}
	return out, sc.Err()
}

// cardIACFromPreview classifies a pulumi/tofu preview file with gate.go and
// returns the structured IaC evidence, the preview's SHA-256 digest, and the
// minimum impact class (never lower than gate plan's classification; problems
// force class 9).
func cardIACFromPreview(a AutonomyConfig, previewPath, target, expect string) (*CardIACEvidence, string, int, PlanCheck, error) {
	data, err := os.ReadFile(previewPath)
	if err != nil {
		return nil, "", 9, PlanCheck{}, fmt.Errorf("iac preview: %w", err)
	}
	pc, err := checkPlan(data)
	if err != nil {
		return nil, "", 9, PlanCheck{}, fmt.Errorf("iac preview: %w", err)
	}
	if expect != "" {
		want, err := parseExpect(expect)
		if err != nil {
			return nil, "", 9, PlanCheck{}, err
		}
		pc.expect(want)
	}
	pc.classify(a, target)
	class := pc.Class
	if len(pc.Problems) > 0 {
		class = 9
	}
	excerpt := strings.TrimSpace(renderPlanCheck(pc))
	if len(excerpt) > 2000 {
		excerpt = excerpt[:2000] + "…"
	}
	iac := &CardIACEvidence{
		Tool:    pc.Format,
		Target:  target,
		Create:  pc.Counts["create"],
		Update:  pc.Counts["update"],
		Replace: pc.Counts["replace"],
		Delete:  pc.Counts["delete"],
		Summary: iacSummaryCounts(pc),
		Excerpt: excerpt,
	}
	return iac, sha256Hex(data), class, pc, nil
}

func iacSummaryCounts(pc PlanCheck) string {
	return fmt.Sprintf("%d create, %d update, %d replace, %d destroy",
		pc.Counts["create"], pc.Counts["update"], pc.Counts["replace"], pc.Counts["delete"])
}

// iacEvidenceMinClass computes a conservative floor from attached CardIACEvidence
// when no preview file was passed, so raw JSON evidence cannot understate class.
func iacEvidenceMinClass(a AutonomyConfig, iac *CardIACEvidence) int {
	if iac == nil {
		return 0
	}
	class := a.targetClass(iac.Target)
	prod := class == 7
	deletes := iac.Delete + iac.Replace
	if deletes > 0 {
		if prod {
			class = max(class, 8)
		} else {
			class = max(class, 7)
		}
		if a.Widespread > 0 && deletes > a.Widespread {
			class = 9
		}
	}
	return class
}

// formatQuestionCardNote formats card into the exact QUESTION:/OPTIONS:/CLASS:
// (and optional CRITICAL:) bead note parsed by tapquestion.go.
func formatQuestionCardNote(card QuestionCard) string {
	var b strings.Builder
	if card.Critical {
		crit := oneLine(card.ClassReason)
		if crit == "" {
			crit = oneLine(card.Question)
		}
		fmt.Fprintf(&b, "CRITICAL: %s\n", crit)
	}
	qLine := oneLine(card.Question)
	if card.Recommendation != nil && card.Recommendation.Option > 0 {
		qLine += fmt.Sprintf(" Recommendation: %d", card.Recommendation.Option)
		if r := oneLine(card.Recommendation.Rationale); r != "" {
			qLine += " — " + r
		}
	}
	fmt.Fprintf(&b, "QUESTION: %s\n", qLine)
	if d := oneLine(card.Details); d != "" {
		fmt.Fprintf(&b, "Details: %s\n", d)
	}
	if ev := formatCardEvidenceLine(card.Evidence); ev != "" {
		fmt.Fprintf(&b, "Evidence: %s\n", ev)
	}
	// An explicit binding and a deadline are part of what is asked: they
	// are rendered, so the operator reads them and the note's hash covers
	// them. A card without either renders exactly as before.
	if bd := card.Binding; bd != nil {
		line := "Binding: " + oneLine(bd.Kind)
		if bd.Digest != "" {
			line += " " + oneLine(bd.Digest)
		}
		if bd.Target != "" {
			line += " on " + oneLine(bd.Target)
		}
		if bd.ValidUntil != nil {
			line += " until " + bd.ValidUntil.UTC().Format(time.RFC3339)
		}
		b.WriteString(line + "\n")
	}
	if card.ExpiresAt != nil {
		fmt.Fprintf(&b, "Expires: %s\n", card.ExpiresAt.UTC().Format(time.RFC3339))
	}
	b.WriteString("OPTIONS:\n")
	for _, o := range card.Options {
		fmt.Fprintf(&b, "%d. %s\n", o.Number, oneLine(o.Label))
	}
	if r := oneLine(card.ClassReason); r != "" {
		fmt.Fprintf(&b, "CLASS: %d — %s", card.Class, r)
	} else {
		fmt.Fprintf(&b, "CLASS: %d", card.Class)
	}
	return b.String()
}

func formatCardEvidenceLine(ev *CardEvidence) string {
	if ev == nil {
		return ""
	}
	var parts []string
	if ev.IAC != nil {
		s := ev.IAC.Summary
		if s == "" {
			s = fmt.Sprintf("%d create, %d update, %d replace, %d destroy", ev.IAC.Create, ev.IAC.Update, ev.IAC.Replace, ev.IAC.Delete)
		}
		label := "IaC"
		if ev.IAC.Tool != "" {
			label = ev.IAC.Tool
		}
		if ev.IAC.Target != "" {
			parts = append(parts, fmt.Sprintf("%s %s (%s)", label, oneLine(ev.IAC.Target), oneLine(s)))
		} else {
			parts = append(parts, fmt.Sprintf("%s (%s)", label, oneLine(s)))
		}
	}
	if ev.PlanDigest != "" {
		parts = append(parts, "plan "+short(ev.PlanDigest))
	}
	if ev.PRURL != "" {
		parts = append(parts, "PR "+oneLine(ev.PRURL))
	}
	if ev.CostEstimate != "" {
		parts = append(parts, "cost "+oneLine(ev.CostEstimate))
	}
	for _, u := range ev.RunURLs {
		if u = oneLine(u); u != "" {
			parts = append(parts, "run "+u)
		}
	}
	return strings.Join(parts, " · ")
}

type questionCardInput struct {
	Version int    `json:"version,omitempty"`
	Bead    string `json:"bead,omitempty"`
	// Key is an idempotency key: the same key and card again returns the
	// first result, the same key with another card is key_conflict.
	Key string `json:"key,omitempty"`
	// ExpiresAt (RFC 3339) is when the question stops being answerable;
	// Binding is what an answer authorizes beyond the words (a plan digest
	// on a target). The decision expires at the earlier of ExpiresAt and
	// Binding.ValidUntil, and expiry never selects an option.
	ExpiresAt      string              `json:"expires_at,omitempty"`
	Binding        *decisionBinding    `json:"binding,omitempty"`
	Question       string              `json:"question"`
	Details        string              `json:"details,omitempty"`
	Critical       bool                `json:"critical,omitempty"`
	Class          *int                `json:"class,omitempty"`
	ClassReason    string              `json:"class_reason,omitempty"`
	Recommendation *CardRecommendation `json:"recommendation,omitempty"`
	Options        []CardOption        `json:"options"`
	Evidence       *CardEvidence       `json:"evidence,omitempty"`
}

func parseQuestionCardInput(data []byte) (questionCardInput, error) {
	var in questionCardInput
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid question card JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return in, errors.New("invalid question card JSON: unexpected trailing data")
	}
	if in.Version != 0 && in.Version != cardSchemaVersion {
		return in, fmt.Errorf("unsupported card version %d (want %d)", in.Version, cardSchemaVersion)
	}
	return in, nil
}

// buildQuestionCard validates input, applies IaC preview/evidence class floors
// (never lowering class), formats the mirrored bead note, and computes its exact
// tapquestion.go hash.
func buildQuestionCard(cfg Config, bead string, in questionCardInput, iacPreviewPath, iacTarget, iacExpect string, now time.Time) (QuestionCard, string, error) {
	if !beadName.MatchString(bead) {
		return QuestionCard{}, "", fmt.Errorf("invalid bead id %q", bead)
	}
	if in.Bead != "" && in.Bead != bead {
		return QuestionCard{}, "", fmt.Errorf("card bead %q does not match %q", in.Bead, bead)
	}
	qText := strings.TrimSpace(in.Question)
	if qText == "" {
		return QuestionCard{}, "", errors.New("question is required")
	}
	if len(in.Options) < 2 || len(in.Options) > maxQuestionOptions {
		return QuestionCard{}, "", fmt.Errorf("options must contain 2-%d items, got %d", maxQuestionOptions, len(in.Options))
	}
	opts := make([]CardOption, len(in.Options))
	ids := map[string]bool{}
	for i, o := range in.Options {
		if id := strings.TrimSpace(o.ID); id != "" {
			if !decisionOptionIDRE.MatchString(id) {
				return QuestionCard{}, "", fmt.Errorf("option %d id %q must match %s", i+1, id, decisionOptionIDRE)
			}
			if id == tapChoiceFreeText {
				return QuestionCard{}, "", fmt.Errorf("option %d id %q is reserved for a free-text answer", i+1, id)
			}
			if ids[id] {
				return QuestionCard{}, "", fmt.Errorf("option id %q is used twice", id)
			}
			ids[id] = true
		}
	}
	allUnnumbered := true
	for _, o := range in.Options {
		if o.Number != 0 {
			allUnnumbered = false
			break
		}
	}
	maxOptClass := -1
	for i, o := range in.Options {
		num := o.Number
		if allUnnumbered {
			num = i + 1
		}
		if num != i+1 {
			return QuestionCard{}, "", fmt.Errorf("option %d must have number %d, got %d", i+1, i+1, num)
		}
		label := oneLine(o.Label)
		if label == "" {
			return QuestionCard{}, "", fmt.Errorf("option %d has an empty label", num)
		}
		if o.Class != nil {
			if *o.Class < 0 || *o.Class > 9 {
				return QuestionCard{}, "", fmt.Errorf("option %d class %d must be 0-9", num, *o.Class)
			}
			maxOptClass = max(maxOptClass, *o.Class)
		}
		id := strings.TrimSpace(o.ID)
		if id == "" {
			id = fmt.Sprintf("o%d", num)
			if ids[id] {
				return QuestionCard{}, "", fmt.Errorf("option %d's default id %q is another option's id; give every option an id", num, id)
			}
			ids[id] = true
		}
		opts[i] = CardOption{
			ID:          id,
			Number:      num,
			Label:       label,
			Description: strings.TrimSpace(o.Description),
			Class:       o.Class,
		}
	}
	var rec *CardRecommendation
	if in.Recommendation != nil {
		if in.Recommendation.Option < 1 || in.Recommendation.Option > len(opts) {
			return QuestionCard{}, "", fmt.Errorf("recommendation option %d out of range 1-%d", in.Recommendation.Option, len(opts))
		}
		rec = &CardRecommendation{
			Option:    in.Recommendation.Option,
			Rationale: strings.TrimSpace(in.Recommendation.Rationale),
		}
	}
	var ev *CardEvidence
	if in.Evidence != nil {
		cp := *in.Evidence
		if cp.IAC != nil {
			iacCopy := *cp.IAC
			if iacCopy.Create < 0 || iacCopy.Update < 0 || iacCopy.Replace < 0 || iacCopy.Delete < 0 {
				return QuestionCard{}, "", errors.New("evidence.iac counts must not be negative")
			}
			cp.IAC = &iacCopy
		}
		for _, l := range cp.Links {
			if strings.TrimSpace(l.Label) == "" || strings.TrimSpace(l.URL) == "" {
				return QuestionCard{}, "", errors.New("evidence.links entries require label and url")
			}
		}
		ev = &cp
	}

	previewClass := -1
	var previewWhy string
	if iacPreviewPath != "" {
		iac, digest, pClass, pc, err := cardIACFromPreview(cfg.Autonomy, iacPreviewPath, iacTarget, iacExpect)
		if err != nil {
			return QuestionCard{}, "", err
		}
		previewClass = pClass
		previewWhy = fmt.Sprintf("%s (%s)", targetWord(pc), counts(pc))
		if ev == nil {
			ev = &CardEvidence{}
		}
		ev.IAC = iac
		if ev.PlanDigest == "" {
			ev.PlanDigest = digest
		}
	} else if ev != nil && ev.IAC != nil {
		previewClass = iacEvidenceMinClass(cfg.Autonomy, ev.IAC)
	}

	if in.Class == nil && previewClass < 0 {
		return QuestionCard{}, "", errors.New("class (0-9) is required")
	}
	class := 0
	if in.Class != nil {
		if *in.Class < 0 || *in.Class > 9 {
			return QuestionCard{}, "", fmt.Errorf("class %d must be 0-9", *in.Class)
		}
		class = *in.Class
	}
	if maxOptClass > class {
		class = maxOptClass
	}
	classReason := strings.TrimSpace(in.ClassReason)
	if previewClass > class {
		class = previewClass
		if classReason == "" && previewWhy != "" {
			classReason = previewWhy
		}
	}

	card := QuestionCard{
		Version:        cardSchemaVersion,
		Bead:           bead,
		CreatedAt:      now.UTC(),
		Question:       qText,
		Details:        strings.TrimSpace(in.Details),
		Critical:       in.Critical || class >= 8,
		Class:          class,
		ClassReason:    classReason,
		Recommendation: rec,
		Options:        opts,
		Evidence:       ev,
	}
	if _, expires, err := cardDecisionTerms(in, card, now); err != nil {
		return QuestionCard{}, "", err
	} else {
		card.ExpiresAt = expires
	}
	if in.Binding != nil {
		b := *in.Binding
		b.Kind, b.Target, b.Digest = strings.TrimSpace(b.Kind), strings.TrimSpace(b.Target), strings.TrimSpace(b.Digest)
		if b.ValidUntil != nil {
			v := b.ValidUntil.UTC()
			b.ValidUntil = &v
		}
		card.Binding = &b
	}
	note := formatQuestionCardNote(card)
	parsed, ok := parseNeedsMeQuestion(note)
	if !ok {
		return QuestionCard{}, "", errors.New("formatted question note failed parseNeedsMeQuestion round-trip")
	}
	if parsed.ClassN != card.Class || len(parsed.Options) != len(card.Options) {
		return QuestionCard{}, "", fmt.Errorf("formatted question note mismatch: class %d vs %d, options %d vs %d", parsed.ClassN, card.Class, len(parsed.Options), len(card.Options))
	}
	card.Hash = parsed.Hash
	return card, note, nil
}

// writeQuestionCard validates, writes question.json atomically, mirrors the
// hash-compatible QUESTION:/OPTIONS:/CLASS: bead note, sets needs_me, and journals it.
func writeQuestionCard(cfg Config, env cardEnv, bead string, in questionCardInput, iacPreviewPath, iacTarget, iacExpect string) (QuestionCard, error) {
	out, err := askQuestionCard(cfg, env, bead, in, iacPreviewPath, iacTarget, iacExpect)
	return out.QuestionCard, err
}

// cardAskOutput is what card ask returns: the card, with its decision's
// id and rev, and what the ask did to the bead's open question.
type cardAskOutput struct {
	QuestionCard
	Outcome    string `json:"outcome"`
	Raised     int    `json:"raised"`
	Supersedes string `json:"supersedes,omitempty"`
	Warning    string `json:"warning,omitempty"`
	// Deduped is set when the same key and card was asked before and this
	// is that ask's result.
	Deduped bool `json:"deduped,omitempty"`
}

// cardDecisionTerms reads the card input's deadline and binding. The
// decision expires at the earlier of expires_at and the binding's
// valid_until; a deadline already past is refused.
func cardDecisionTerms(in questionCardInput, card QuestionCard, now time.Time) (*decisionBinding, *time.Time, error) {
	var expires *time.Time
	if s := strings.TrimSpace(in.ExpiresAt); s != "" {
		t, err := qmpParseTime("expires_at", s)
		if err != nil {
			return nil, nil, err
		}
		expires = &t
	}
	binding := in.Binding
	if binding != nil {
		cp := *binding
		cp.Kind, cp.Target, cp.Digest = strings.TrimSpace(cp.Kind), strings.TrimSpace(cp.Target), strings.TrimSpace(cp.Digest)
		if cp.Kind == "" {
			return nil, nil, errors.New("binding.kind is required (plan, iac_plan, grant ...)")
		}
		if cp.ValidUntil != nil {
			v := cp.ValidUntil.UTC()
			cp.ValidUntil = &v
			if expires == nil || v.Before(*expires) {
				expires = &v
			}
		}
		binding = &cp
	} else if card.Evidence != nil && card.Evidence.PlanDigest != "" {
		// An approval of a checked plan authorizes that plan: a new
		// digest is a new decision, not a rewording.
		target := ""
		if card.Evidence.IAC != nil {
			target = card.Evidence.IAC.Target
		}
		binding = &decisionBinding{Kind: "plan", Target: target, Digest: card.Evidence.PlanDigest}
	}
	if expires != nil && !expires.After(now) {
		return nil, nil, fmt.Errorf("the question would expire at %s, which is not after now (%s)", expires.Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	return binding, expires, nil
}

// askQuestionCard is card ask: it builds the card and its note, then asks
// the bead's decision under the bead's lock. A first ask opens a decision;
// the same card again (after whitespace) dedupes, changing nothing; new
// words with the same options revise it (same id, next rev); new options,
// class or binding supersede it with a new id. Only the asker, the
// coordinator or the operator may revise or supersede: anyone else gets
// decision_already_open. Opening, revising and superseding write
// question.json, the note exactly as before, needs_me, and the journal line.
func askQuestionCard(cfg Config, env cardEnv, bead string, in questionCardInput, iacPreviewPath, iacTarget, iacExpect string) (cardAskOutput, error) {
	if env.show != nil {
		b, err := env.show(bead)
		if err != nil {
			return cardAskOutput{}, err
		}
		if b.Status == StatusClosed {
			return cardAskOutput{}, fmt.Errorf("%s is closed", bead)
		}
	}
	now := env.clock()
	card, note, err := buildQuestionCard(cfg, bead, in, iacPreviewPath, iacTarget, iacExpect, now)
	if err != nil {
		return cardAskOutput{}, err
	}
	if err := qmpCheckKey(in.Key); err != nil {
		return cardAskOutput{}, err
	}
	if decisionStoreRemote() {
		return askQuestionCardNoteOnly(env, card, note, in, now, iacPreviewPath != "")
	}
	legacy, _ := parseNeedsMeQuestion(note) // buildQuestionCard checked it parses
	binding, expires, err := cardDecisionTerms(in, card, now)
	if err != nil {
		return cardAskOutput{}, err
	}
	spec := decisionAskSpec{
		Card: card, Note: note, Legacy: legacy, Binding: binding, ExpiresAt: expires,
		Asker: qmpLocalActor(cfg, env.env(), "", qmpViaCLI, nil),
	}
	ask := func(string) (cardAskOutput, error) { return askQuestionCardLocked(env, spec, now) }
	if in.Key == "" {
		return ask("")
	}
	keyed := in
	keyed.Key = ""
	// What the ask would authorize, as built, not only as typed: a preview
	// regenerated at the same path has a new digest, and so is a different
	// request under the same key (key_conflict), never the old result.
	effective := struct {
		Class     int              `json:"class"`
		Critical  bool             `json:"critical"`
		Evidence  *CardEvidence    `json:"evidence,omitempty"`
		Binding   *decisionBinding `json:"binding,omitempty"`
		ExpiresAt *time.Time       `json:"expires_at,omitempty"`
		Note      string           `json:"note"`
	}{card.Class, card.Critical, card.Evidence, binding, expires, note}
	req := struct {
		Key       string            `json:"key"`
		Bead      string            `json:"bead"`
		Card      questionCardInput `json:"card"`
		Preview   string            `json:"iac_preview,omitempty"`
		Target    string            `json:"iac_target,omitempty"`
		Expect    string            `json:"iac_expect,omitempty"`
		Effective any               `json:"effective"`
	}{in.Key, bead, keyed, iacPreviewPath, iacTarget, iacExpect, effective}
	out, deduped, err := qmpIdempotent(qmpFamilyDecisionAsk, in.Key, req, "", now, ask)
	if deduped {
		out.Deduped, out.Outcome = true, decisionOutcomeDeduped
	}
	return out, err
}

// askQuestionCardNoteOnly is card ask on a worker host: its state
// directory is not the desktop's, so it records no decision of its own
// and writes the question as before (question.json, the note, needs_me,
// the journal line); the desktop records it when it reads the note. A
// deadline or an explicit binding is refused here: the desktop's record
// could not hold either, and an answer there could outlive them.
func askQuestionCardNoteOnly(env cardEnv, card QuestionCard, note string, in questionCardInput, now time.Time, preview bool) (cardAskOutput, error) {
	// Everything is checked before anything is written. The desktop
	// records this question from its note, attributed to the bead's
	// worker, so only that worker may ask it here, and only while the bead
	// waits on nothing the desktop would have to replace without checking
	// who asked it.
	if ctx := strings.TrimSpace(env.env()("QUARTERMASTER_BEAD")); ctx != card.Bead {
		who := "a process that works for no bead"
		if ctx != "" {
			who = "the worker for " + ctx
		}
		return cardAskOutput{}, decisionErr(qmpErr(qmpNotAuthorized, map[string]any{"bead": card.Bead, "caller_bead": ctx},
			"this host reaches beads through the desktop's proxy, where %s cannot ask on %s: only %s's own worker asks there; hand it to the coordinator", who, card.Bead, card.Bead))
	}
	if env.show != nil {
		b, err := env.show(card.Bead)
		if err != nil {
			return cardAskOutput{}, err
		}
		if b.Status == StatusNeedsMe {
			return cardAskOutput{}, decisionErr(qmpErr(qmpDecisionAlreadyOpen, map[string]any{"bead": card.Bead},
				"%s already waits on the operator, and from this host a new question would replace that wait unchecked; wait for its answer, or have the coordinator replace it on the desktop", card.Bead))
		}
	}
	// The note is all the desktop gets: terms it cannot carry losslessly
	// are refused rather than dropped.
	terms := []string{}
	if strings.TrimSpace(in.ExpiresAt) != "" {
		terms = append(terms, "a deadline")
	}
	if in.Binding != nil {
		terms = append(terms, "a binding")
	}
	if preview || (card.Evidence != nil && card.Evidence.PlanDigest != "") {
		terms = append(terms, "a checked plan (its full digest)")
	}
	if slices.ContainsFunc(in.Options, func(o CardOption) bool { return strings.TrimSpace(o.ID) != "" }) {
		terms = append(terms, "option ids")
	}
	if len(terms) > 0 {
		return cardAskOutput{}, decisionErr(qmpErr(qmpInvalidRequest, map[string]any{"bead": card.Bead, "terms": terms},
			"this host reaches beads through the desktop's proxy, and the note it writes cannot carry %s; a question bound to them must be asked where it is answered: hand it to the coordinator", strings.Join(terms, ", ")))
	}
	p, err := questionCardPath(card.Bead)
	if err != nil {
		return cardAskOutput{}, err
	}
	data, err := json.MarshalIndent(card, "", "  ")
	if err != nil {
		return cardAskOutput{}, err
	}
	if err := writeAtomicPrivate(p, append(data, '\n')); err != nil {
		return cardAskOutput{}, err
	}
	out := cardAskOutput{QuestionCard: card, Outcome: "noted",
		Warning: "this host reaches beads through the desktop's proxy: the desktop records the question when it reads the note, so answer it there by its hash"}
	if env.note != nil {
		if err := env.note(card.Bead, note); err != nil {
			return out, fmt.Errorf("question card written, but noting %s failed: %w", card.Bead, err)
		}
	}
	if env.setStatus != nil {
		if err := env.setStatus(card.Bead, StatusNeedsMe); err != nil {
			return out, fmt.Errorf("question card written, but setting %s to needs_me failed: %w", card.Bead, err)
		}
	}
	jText := fmt.Sprintf("ask [%s] C%d: %s", card.Hash, card.Class, shortTitle(card.Question, 120))
	if err := appendJournal(journalRecord{At: now.UTC(), Kind: journalCard, Bead: card.Bead, Class: card.Class, Action: "ask", Pass: true, Text: jText}); err != nil {
		return out, fmt.Errorf("question card written, but journaling failed: %w", err)
	}
	return out, nil
}

func askQuestionCardLocked(env cardEnv, spec decisionAskSpec, now time.Time) (cardAskOutput, error) {
	card := spec.Card
	bead := card.Bead
	var out cardAskOutput
	err := withDecisionLock(bead, func() error {
		b := Bead{ID: bead}
		if env.show != nil {
			var err error
			if b, err = env.show(bead); err != nil {
				return err
			}
		}
		res, err := askDecisionLocked(env.beadEnv(), b, spec, now)
		if err != nil {
			return err
		}
		rec := res.Decision
		card.DecisionID, card.Rev, card.ExpiresAt, card.Hash = rec.ID, rec.Rev, rec.ExpiresAt, rec.LegacyHash
		out = cardAskOutput{QuestionCard: card, Outcome: res.Outcome, Raised: rec.Raised, Warning: res.Warning}
		if res.Previous != nil {
			out.Supersedes = res.Previous.ID
		}
		if res.Outcome == decisionOutcomeDeduped {
			// Nothing else changes: only a projection a failure left
			// unfinished, or a bead that left needs_me under its open
			// question, is put right.
			if rec.ProjectedRev < rec.Rev {
				return projectOpenNote(env.beadEnv(), &rec, b.Notes, now)
			}
			if b.ID != "" && b.Status != StatusNeedsMe && b.Status != "" && env.setStatus != nil {
				if err := env.setStatus(bead, StatusNeedsMe); err != nil {
					return fmt.Errorf("the question is unchanged, but setting %s back to needs_me failed: %w", bead, err)
				}
			}
			return nil
		}
		p, err := questionCardPath(bead)
		if err != nil {
			return err
		}
		data, err := json.MarshalIndent(card, "", "  ")
		if err != nil {
			return err
		}
		if err := writeAtomicPrivate(p, append(data, '\n')); err != nil {
			return err
		}
		return projectOpenNote(env.beadEnv(), &rec, b.Notes, now)
	})
	return out, err
}

type milestoneInput struct {
	Version  int                `json:"version,omitempty"`
	Bead     string             `json:"bead,omitempty"`
	Phase    string             `json:"phase"`
	Status   string             `json:"status,omitempty"`
	Summary  string             `json:"summary"`
	Evidence *MilestoneEvidence `json:"evidence,omitempty"`
}

func parseMilestoneInput(data []byte) (milestoneInput, error) {
	var in milestoneInput
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, fmt.Errorf("invalid milestone JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return in, errors.New("invalid milestone JSON: unexpected trailing data")
	}
	if in.Version != 0 && in.Version != cardSchemaVersion {
		return in, fmt.Errorf("unsupported milestone version %d (want %d)", in.Version, cardSchemaVersion)
	}
	return in, nil
}

// appendMilestone persists a MilestoneRecord to milestones.jsonl, appends a
// concise MILESTONE [<phase>]: <summary> bead note, and records it in journal.jsonl.
func appendMilestone(env cardEnv, bead string, in milestoneInput) (MilestoneRecord, error) {
	if !beadName.MatchString(bead) {
		return MilestoneRecord{}, fmt.Errorf("invalid bead id %q", bead)
	}
	if in.Bead != "" && in.Bead != bead {
		return MilestoneRecord{}, fmt.Errorf("milestone bead %q does not match %q", in.Bead, bead)
	}
	if env.show != nil {
		if _, err := env.show(bead); err != nil {
			return MilestoneRecord{}, err
		}
	}
	phase := oneLine(in.Phase)
	if phase == "" {
		return MilestoneRecord{}, errors.New("milestone phase is required")
	}
	summary := oneLine(in.Summary)
	if summary == "" {
		return MilestoneRecord{}, errors.New("milestone summary is required")
	}
	status := strings.ToLower(strings.TrimSpace(in.Status))
	if status == "" {
		status = "ok"
	}
	if !validMilestoneStatuses[status] {
		return MilestoneRecord{}, fmt.Errorf("invalid milestone status %q (want info, ok, warn or blocked)", status)
	}
	if in.Evidence != nil {
		for _, l := range in.Evidence.Links {
			if strings.TrimSpace(l.Label) == "" || strings.TrimSpace(l.URL) == "" {
				return MilestoneRecord{}, errors.New("milestone evidence.links entries require label and url")
			}
		}
	}
	now := env.clock().UTC()
	rec := MilestoneRecord{
		Version:  cardSchemaVersion,
		At:       now,
		Bead:     bead,
		Phase:    phase,
		Status:   status,
		Summary:  summary,
		Evidence: in.Evidence,
	}
	p, err := milestonesPath(bead)
	if err != nil {
		return MilestoneRecord{}, err
	}
	if err := appendPrivateJSONL(p, rec); err != nil {
		return MilestoneRecord{}, err
	}
	note := fmt.Sprintf("MILESTONE [%s]: %s", phase, summary)
	if env.note != nil {
		if err := env.note(bead, note); err != nil {
			return rec, fmt.Errorf("milestone written, but noting %s failed: %w", bead, err)
		}
	}
	if err := appendJournal(journalRecord{At: now, Kind: journalCard, Bead: bead, Class: -1, Action: "milestone", Pass: true, Text: fmt.Sprintf("milestone [%s] (%s): %s", phase, status, shortTitle(summary, 120))}); err != nil {
		return rec, fmt.Errorf("milestone written, but journaling failed: %w", err)
	}
	return rec, nil
}

type cardView struct {
	Bead        string            `json:"bead"`
	Live        bool              `json:"live"`
	StaleReason string            `json:"stale_reason,omitempty"`
	Question    *QuestionCard     `json:"question,omitempty"`
	Milestones  []MilestoneRecord `json:"milestones,omitempty"`
}

func loadCardView(env cardEnv, bead string) (cardView, error) {
	if !beadName.MatchString(bead) {
		return cardView{}, fmt.Errorf("invalid bead id %q", bead)
	}
	v := cardView{Bead: bead}
	q, qerr := readQuestionCard(bead)
	if qerr != nil && !errors.Is(qerr, fs.ErrNotExist) {
		return v, qerr
	}
	ms, merr := readMilestones(bead)
	if merr != nil {
		return v, merr
	}
	v.Milestones = ms
	if qerr == nil {
		v.Question = &q
		if env.show != nil {
			b, err := env.show(bead)
			if err != nil {
				v.Live = false
				v.StaleReason = "bead unavailable: " + err.Error()
			} else {
				v.Live, v.StaleReason = questionCardLive(q, b)
			}
		}
	}
	return v, nil
}

func listCardBeads() ([]string, error) {
	entries, err := os.ReadDir(cardsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && beadName.MatchString(e.Name()) {
			ids = append(ids, e.Name())
		}
	}
	sort.Strings(ids)
	return ids, nil
}

const cardUsage = "usage: quartermaster card ask <bead> (--file <json|-> | --question Q --option A --option B --class N [...]) | milestone <bead> --phase P --summary S [--status info|ok|warn|blocked] [...] | show <bead> [--json] | list [--json]"

func cardCmd(cfg Config, env cardEnv, args []string, stdin io.Reader, w io.Writer) error {
	if len(args) == 0 {
		return errors.New(cardUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "ask":
		return cardAskCmd(cfg, env, rest, stdin, w)
	case "milestone":
		return cardMilestoneCmd(env, rest, stdin, w)
	case "show":
		return cardShowCmd(env, rest, w)
	case "list":
		return cardListCmd(env, rest, w)
	default:
		return errors.New(cardUsage)
	}
}

func cardAskCmd(cfg Config, env cardEnv, args []string, stdin io.Reader, w io.Writer) error {
	fs := flag.NewFlagSet("card ask", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fileFlag := fs.String("file", "", "JSON question card file (or - for stdin)")
	questionFlag := fs.String("question", "", "short question line")
	detailsFlag := fs.String("details", "", "optional extra context")
	var optionFlags stringSliceFlag
	fs.Var(&optionFlags, "option", "repeatable option label (2-9)")
	classFlag := fs.Int("class", -1, "impact class 0-9")
	classReasonFlag := fs.String("class-reason", "", "reason for class")
	recommendFlag := fs.Int("recommend", 0, "recommended option number (1-based)")
	rationaleFlag := fs.String("rationale", "", "rationale for recommendation")
	criticalFlag := fs.Bool("critical", false, "mark question critical")
	prURLFlag := fs.String("pr-url", "", "PR URL evidence")
	planDigestFlag := fs.String("plan-digest", "", "execution plan digest evidence")
	var runURLFlags stringSliceFlag
	fs.Var(&runURLFlags, "run-url", "repeatable GitHub Actions run URL evidence")
	iacPreviewFlag := fs.String("iac-preview", "", "path to pulumi preview --json or tofu show -json file")
	iacTargetFlag := fs.String("iac-target", "", "IaC target stack or workspace")
	iacExpectFlag := fs.String("iac-expect", "", "expected IaC counts (create=1,update=1)")
	costFlag := fs.String("cost", "", "estimated cost evidence")
	expiresFlag := fs.String("expires-at", "", "RFC 3339 time the question stops being answerable (expiry never chooses)")
	keyFlag := fs.String("key", "", "idempotency key: the same key and card returns the first result")
	jsonOut := fs.Bool("json", false, "output recorded card as JSON")

	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: quartermaster card ask <bead> (--file <json|-> | --question Q --option A --option B --class N [...])")
	}
	bead := pos[0]
	var in questionCardInput
	if *fileFlag != "" {
		data, err := readPlanArg(*fileFlag, stdin)
		if err != nil {
			return err
		}
		in, err = parseQuestionCardInput(data)
		if err != nil {
			return err
		}
	}
	if *questionFlag != "" {
		in.Question = *questionFlag
	}
	if *detailsFlag != "" {
		in.Details = *detailsFlag
	}
	if len(optionFlags) > 0 {
		in.Options = make([]CardOption, len(optionFlags))
		for i, lbl := range optionFlags {
			in.Options[i] = CardOption{Number: i + 1, Label: lbl}
		}
	}
	if *classFlag < -1 || *classFlag > 9 {
		return fmt.Errorf("class %d must be 0-9", *classFlag)
	}
	if *classFlag >= 0 {
		c := *classFlag
		in.Class = &c
	}
	if *classReasonFlag != "" {
		in.ClassReason = *classReasonFlag
	}
	if *recommendFlag > 0 {
		in.Recommendation = &CardRecommendation{Option: *recommendFlag, Rationale: *rationaleFlag}
	} else if *rationaleFlag != "" && in.Recommendation != nil {
		in.Recommendation.Rationale = *rationaleFlag
	}
	if *criticalFlag {
		in.Critical = true
	}
	if *expiresFlag != "" {
		in.ExpiresAt = *expiresFlag
	}
	if *keyFlag != "" {
		in.Key = *keyFlag
	}
	if *prURLFlag != "" || *planDigestFlag != "" || len(runURLFlags) > 0 || *costFlag != "" {
		if in.Evidence == nil {
			in.Evidence = &CardEvidence{}
		}
		if *prURLFlag != "" {
			in.Evidence.PRURL = *prURLFlag
		}
		if *planDigestFlag != "" {
			in.Evidence.PlanDigest = *planDigestFlag
		}
		if len(runURLFlags) > 0 {
			in.Evidence.RunURLs = append(in.Evidence.RunURLs, runURLFlags...)
		}
		if *costFlag != "" {
			in.Evidence.CostEstimate = *costFlag
		}
	}

	out, err := askQuestionCard(cfg, env, bead, in, *iacPreviewFlag, *iacTargetFlag, *iacExpectFlag)
	if err != nil {
		// A protocol refusal (decision_already_open, key_conflict ...)
		// exits with its catalog status; with --json its wire form is
		// what is printed.
		return qmpExit(err, *jsonOut, w)
	}
	if out.Warning != "" && !*jsonOut {
		fmt.Fprintf(w, "warning: %s\n", out.Warning)
	}
	if *jsonOut {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		return enc.Encode(out)
	}
	card := out.QuestionCard
	fmt.Fprintf(w, "card %s [%s] C%d (%d options): %s\n", card.Bead, card.Hash, card.Class, len(card.Options), shortTitle(card.Question, 100))
	if card.DecisionID != "" {
		fmt.Fprintf(w, "decision %s@%d %s; answer with: quartermaster answer %s <option> --question --expect %s@%d\n", card.DecisionID, card.Rev, out.Outcome, card.Bead, card.DecisionID, card.Rev)
	}
	return nil
}

func cardMilestoneCmd(env cardEnv, args []string, stdin io.Reader, w io.Writer) error {
	fs := flag.NewFlagSet("card milestone", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fileFlag := fs.String("file", "", "JSON milestone file (or - for stdin)")
	phaseFlag := fs.String("phase", "", "milestone phase (e.g. pr_opened, merged, verified)")
	summaryFlag := fs.String("summary", "", "one-line milestone summary")
	statusFlag := fs.String("status", "", "milestone status: info, ok, warn, blocked (default ok)")
	prURLFlag := fs.String("pr-url", "", "PR URL evidence")
	runURLFlag := fs.String("run-url", "", "GitHub Actions run URL evidence")
	shaFlag := fs.String("sha", "", "commit SHA evidence")
	planDigestFlag := fs.String("plan-digest", "", "plan digest evidence")
	var linkFlags stringSliceFlag
	fs.Var(&linkFlags, "link", "repeatable label=url evidence link")
	jsonOut := fs.Bool("json", false, "output recorded milestone as JSON")

	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: quartermaster card milestone <bead> --phase P --summary S [--status info|ok|warn|blocked] [--pr-url ...] [--run-url ...] [--sha ...] [--plan-digest ...]")
	}
	bead := pos[0]
	var in milestoneInput
	if *fileFlag != "" {
		data, err := readPlanArg(*fileFlag, stdin)
		if err != nil {
			return err
		}
		in, err = parseMilestoneInput(data)
		if err != nil {
			return err
		}
	}
	if *phaseFlag != "" {
		in.Phase = *phaseFlag
	}
	if *summaryFlag != "" {
		in.Summary = *summaryFlag
	}
	if *statusFlag != "" {
		in.Status = *statusFlag
	}
	if *prURLFlag != "" || *runURLFlag != "" || *shaFlag != "" || *planDigestFlag != "" || len(linkFlags) > 0 {
		if in.Evidence == nil {
			in.Evidence = &MilestoneEvidence{}
		}
		if *prURLFlag != "" {
			in.Evidence.PRURL = *prURLFlag
		}
		if *runURLFlag != "" {
			in.Evidence.RunURL = *runURLFlag
		}
		if *shaFlag != "" {
			in.Evidence.SHA = *shaFlag
		}
		if *planDigestFlag != "" {
			in.Evidence.PlanDigest = *planDigestFlag
		}
		for _, raw := range linkFlags {
			lbl, u, ok := strings.Cut(raw, "=")
			if !ok || strings.TrimSpace(lbl) == "" || strings.TrimSpace(u) == "" {
				return fmt.Errorf("--link %q: want label=url", raw)
			}
			in.Evidence.Links = append(in.Evidence.Links, CardLink{Label: strings.TrimSpace(lbl), URL: strings.TrimSpace(u)})
		}
	}

	rec, err := appendMilestone(env, bead, in)
	if err != nil {
		return err
	}
	if *jsonOut {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		return enc.Encode(rec)
	}
	fmt.Fprintf(w, "milestone %s [%s] (%s): %s\n", rec.Bead, rec.Phase, rec.Status, rec.Summary)
	return nil
}

func cardShowCmd(env cardEnv, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("card show", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "output JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: quartermaster card show <bead> [--json]")
	}
	v, err := loadCardView(env, pos[0])
	if err != nil {
		return err
	}
	if *jsonOut {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	if v.Question == nil && len(v.Milestones) == 0 {
		fmt.Fprintf(w, "no cards for %s\n", v.Bead)
		return nil
	}
	if q := v.Question; q != nil {
		state := "live"
		if !v.Live {
			state = "stale"
			if v.StaleReason != "" {
				state += ": " + v.StaleReason
			}
		}
		crit := ""
		if q.Critical {
			crit = " CRITICAL"
		}
		fmt.Fprintf(w, "question %s [%s] (%s) C%d%s: %s\n", q.Bead, q.Hash, state, q.Class, crit, q.Question)
		if q.DecisionID != "" {
			fmt.Fprintf(w, "  decision: %s@%d\n", q.DecisionID, q.Rev)
		}
		if q.Details != "" {
			fmt.Fprintf(w, "  details: %s\n", q.Details)
		}
		if q.Recommendation != nil {
			fmt.Fprintf(w, "  recommendation: %d", q.Recommendation.Option)
			if q.Recommendation.Rationale != "" {
				fmt.Fprintf(w, " — %s", q.Recommendation.Rationale)
			}
			fmt.Fprintln(w)
		}
		for _, o := range q.Options {
			line := fmt.Sprintf("  %d. %s", o.Number, o.Label)
			if o.ID != "" {
				line += " (" + o.ID + ")"
			}
			if o.Description != "" {
				line += " — " + o.Description
			}
			if o.Class != nil {
				line += fmt.Sprintf(" [C%d]", *o.Class)
			}
			fmt.Fprintln(w, line)
		}
		if ev := formatCardEvidenceLine(q.Evidence); ev != "" {
			fmt.Fprintf(w, "  evidence: %s\n", ev)
		}
	}
	if len(v.Milestones) > 0 {
		fmt.Fprintf(w, "milestones (%d):\n", len(v.Milestones))
		for _, m := range v.Milestones {
			fmt.Fprintf(w, "  - %s [%s] (%s) %s\n", m.At.UTC().Format(time.RFC3339), m.Phase, m.Status, m.Summary)
		}
	}
	return nil
}

func cardListCmd(env cardEnv, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("card list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "output JSON")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return errors.New("usage: quartermaster card list [--json]")
	}
	ids, err := listCardBeads()
	if err != nil {
		return err
	}
	views := make([]cardView, 0, len(ids))
	for _, id := range ids {
		v, err := loadCardView(env, id)
		if err != nil {
			continue
		}
		if v.Question == nil && len(v.Milestones) == 0 {
			continue
		}
		views = append(views, v)
	}
	if *jsonOut {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(views)
	}
	if len(views) == 0 {
		fmt.Fprintln(w, "(no cards)")
		return nil
	}
	for _, v := range views {
		var parts []string
		if v.Question != nil {
			st := "stale"
			if v.Live {
				st = "live"
			}
			parts = append(parts, fmt.Sprintf("question [%s] C%d %s: %s", v.Question.Hash, v.Question.Class, st, shortTitle(v.Question.Question, 60)))
		}
		if len(v.Milestones) > 0 {
			last := v.Milestones[len(v.Milestones)-1]
			parts = append(parts, fmt.Sprintf("%d milestone(s), latest [%s]: %s", len(v.Milestones), last.Phase, shortTitle(last.Summary, 50)))
		}
		fmt.Fprintf(w, "- %s · %s\n", v.Bead, strings.Join(parts, " · "))
	}
	return nil
}

// cardContextLines returns concise card summary lines for a needs_me bead in
// quartermaster context when a live QuestionCard exists.
func cardContextLines(b Bead) string {
	card, err := readQuestionCard(b.ID)
	if err != nil {
		return ""
	}
	if live, _ := questionCardLive(card, b); !live {
		return ""
	}
	var parts []string
	crit := ""
	if card.Critical {
		crit = " CRITICAL"
	}
	parts = append(parts, fmt.Sprintf("C%d%s", card.Class, crit))
	if card.Recommendation != nil {
		parts = append(parts, fmt.Sprintf("rec %d", card.Recommendation.Option))
	}
	if ev := formatCardEvidenceLine(card.Evidence); ev != "" {
		parts = append(parts, ev)
	}
	return fmt.Sprintf("  card: %s\n", strings.Join(parts, " · "))
}
