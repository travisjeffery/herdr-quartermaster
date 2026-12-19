package main

// The one rule for whether a needs_me question may be answered without the
// operator — by the coordinator, or by a decision deadline taking the
// worker's recommendation. It is a short list of refusals, not a permission
// calculation: a RUN: command, an unstructured question, a passkey card, a
// CRITICAL: line, a stop line, no recommendation, or a tripped circuit
// breaker. Everything else is routine, and the answerer still has to judge
// the evidence for itself.

const (
	needsMeGateRunCommand       = "run_command"
	needsMeGateNotStructured    = "not_structured"
	needsMeGateCritical         = "critical"
	needsMeGatePasskey          = "passkey_required"
	needsMeGateNoRecommendation = "no_recommendation"
	needsMeGateStopLine         = "stop_line"
	needsMeGateBreaker          = "circuit_breaker"
)

// needsMeGate is a question that passed.
type needsMeGate struct {
	Question NeedsMeQuestion
	Rec      int
}

// evaluateNeedsMeGate checks b's live question. A question that fails
// returns nil, the failed check's reason (needsMeGate*) and a detail in
// plain words, such as the stop line it crosses. The stop-line check reads
// the worker's STOP: marker and the conservative text screen, so a deadline
// never auto-takes a recommendation on a question that merely forgot the
// marker.
func evaluateNeedsMeGate(b Task) (*needsMeGate, string, string) {
	if hasPendingRun(b.Notes) {
		return nil, needsMeGateRunCommand, ""
	}
	q, ok := parseNeedsMeQuestion(b.Notes)
	if !ok {
		return nil, needsMeGateNotStructured, ""
	}
	if q.requiresPasskey() {
		return nil, needsMeGatePasskey, errCardPasskeyRequired.Error()
	}
	if q.isCritical() {
		return nil, needsMeGateCritical, q.declaredStop()
	}
	if stop := q.stopReason(); stop != "" {
		return nil, needsMeGateStopLine, stop
	}
	rec := q.recommendation()
	if rec == nil {
		return nil, needsMeGateNoRecommendation, ""
	}
	if br, tripped := breakerFor(b.ID); tripped {
		return nil, needsMeGateBreaker, br.Reason
	}
	return &needsMeGate{Question: q, Rec: *rec}, "", ""
}
