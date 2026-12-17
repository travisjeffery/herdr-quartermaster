package main

import "fmt"

// One automated gate model. Machine verification always runs: the close
// verifier for every non-operator close, and the automated review loop for
// review:required. Their failures return to the worker through the bounded
// rounds that already existed; a human is reached when verification is
// exhausted, the evidence cannot settle the call, or a step is class 8-9.
//
// The human-approval line is separate. A task with no explicit lower bound
// is raised to humanApprovalFloorClass for approval checks, so routine
// reversible work does not wait for the operator. A task's own autonomy
// level (autonomy:N, supervised, autonomous), the legacy strict inputs
// below, a capped level, a tripped circuit breaker, and autonomy off all
// keep the level exactly as written. Per-step checks such as gate plan,
// budgets, required checks, ownership, and resource locks are unchanged.

const (
	// Legacy [gates] mode values. The field is still parsed so existing
	// configs load: "fast" now names the one automated model, and
	// "strict" is read as an explicit human bound (the dial as written).
	// Neither value changes whether verification runs.
	gateModeFast   = "fast"
	gateModeStrict = "strict"

	// LabelGateStrict is the legacy per-task strict label. It remains an
	// explicit human bound for approval checks; prefer autonomy:N.
	LabelGateStrict = "gate:strict"

	// humanApprovalFloorClass is the highest impact class that proceeds
	// without the operator for a task with no explicit lower bound:
	// production additive/in-place steps (C7). Only C8 and C9 park.
	humanApprovalFloorClass = 7
)

// GatesConfig is the deprecated [gates] section, kept so existing configs
// keep loading. Verification no longer reads it.
type GatesConfig struct {
	// Mode is "fast" or "strict"; see the legacy constants above.
	Mode string `toml:"mode"`
}

func (g GatesConfig) validate() error {
	switch g.Mode {
	case "", gateModeFast, gateModeStrict:
		return nil
	}
	return fmt.Errorf("[gates] mode %q: want %q or %q", g.Mode, gateModeFast, gateModeStrict)
}

// explicitHumanBound reports whether b keeps its written autonomy level for
// approval checks instead of the automated floor: it carries its own level,
// or a legacy strict input says the dial is to be read as written.
func (c Config) explicitHumanBound(b Bead) bool {
	if c.Gates.Mode == gateModeStrict || b.HasLabel(LabelGateStrict) {
		return true
	}
	_, own := ownLevel(b)
	return own
}

// automatedLevel is b's effective level lvl (capped by why) raised to the
// human-approval floor unless an explicit bound applies. It never raises a
// capped level, a task whose circuit breaker has tripped, or any task while
// autonomy is off.
func (c Config) automatedLevel(b Bead, lvl int, why string, s autonomyState, stopped bool) (int, string) {
	if lvl >= humanApprovalFloorClass || why != "" || c.explicitHumanBound(b) || c.autonomyDisabled(stopped) {
		return lvl, why
	}
	if _, tripped := s.Breakers[b.ID]; tripped {
		return lvl, why
	}
	return humanApprovalFloorClass, ""
}
