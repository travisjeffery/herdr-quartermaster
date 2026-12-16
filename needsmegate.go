package main

import "fmt"

// The one rule for whether a needs_me question may be answered by someone
// other than the operator — a coordinator or the inbox runner — within the
// autonomy dial. The inbox runner uses it to pick questions it may answer;
// the delegated desk uses it to decide which questions are the operator's
// alone. Both see the same question the same way.

const (
	needsMeGateRunCommand       = "run_command"
	needsMeGateNotStructured    = "not_structured"
	needsMeGateCritical         = "critical"
	needsMeGatePasskey          = "passkey_required"
	needsMeGateNoRecommendation = "no_recommendation"
	needsMeGateNoClass          = "no_class"
	needsMeGateAboveMaxClass    = "above_max_class"
	needsMeGateAboveLevel       = "above_level"
)

// needsMeGate is a question that passed: structured, not critical, with a
// recommendation, and a CLASS within maxClass and the bead's level.
type needsMeGate struct {
	Question NeedsMeQuestion
	Rec      int
	Level    int
	MaxClass int
}

// evaluateNeedsMeGate checks b's live question, in this order: an unanswered
// RUN: command, no structured QUESTION/OPTIONS block, a CRITICAL: line, no
// recommendation, no CLASS line, a class above maxClass, a class above b's
// effective level. A question that fails returns nil, the failed check's
// reason (needsMeGate*) and a detail such as "C6 > max 5". The caller decides
// that b is needs_me at all.
func evaluateNeedsMeGate(cfg Config, b Bead, maxClass int) (*needsMeGate, string, string) {
	if hasPendingRun(b.Notes) {
		return nil, needsMeGateRunCommand, ""
	}
	q, ok := parseNeedsMeQuestion(b.Notes)
	if !ok {
		return nil, needsMeGateNotStructured, ""
	}
	if err := q.checkAnswerProof(b.ID, "", "", nil); err != nil {
		return nil, needsMeGatePasskey, err.Error()
	}
	if q.isCritical() {
		return nil, needsMeGateCritical, ""
	}
	rec := q.recommendation()
	if rec == nil {
		return nil, needsMeGateNoRecommendation, ""
	}
	if q.ClassN < 0 {
		return nil, needsMeGateNoClass, ""
	}
	if q.ClassN > maxClass {
		return nil, needsMeGateAboveMaxClass, fmt.Sprintf("C%d > max %d", q.ClassN, maxClass)
	}
	lvl, _ := cfg.beadLevel(b, autonomyStopped())
	if q.ClassN > lvl {
		return nil, needsMeGateAboveLevel, fmt.Sprintf("C%d > L%d", q.ClassN, lvl)
	}
	return &needsMeGate{Question: q, Rec: *rec, Level: lvl, MaxClass: maxClass}, "", ""
}
