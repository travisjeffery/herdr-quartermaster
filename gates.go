package main

import "fmt"

// Gate mode: how much of quartermaster's verification and approval gating a
// task goes through. Every gate that fast mode skips asks gateStrict, the one
// place the decision is made, so the behavior is easy to audit (grep
// gateStrict) and to remove.
//
// In fast mode (the default), for a task without the gate:strict label:
//   - a worker or coordinator close does not run the read-only verifier
//     (closeBead);
//   - review:required does not auto-start a reviewer or raise review_needed
//     (checkReviewLoopsPass, evaluateReviewItemEligibility);
//   - the autonomy dial passes every step of class fastGateMaxClass or lower
//     whatever the task's level (fastGateLevel, applied wherever the
//     effective level is resolved), so routine steps don't stop for the
//     operator.
//
// Classes above fastGateMaxClass (deletes and replaces, secrets, force
// pushes, unreviewed merges, external messages, settings) keep the dial's
// checks. The autonomy kill
// switch, circuit breakers, budgets, the operator fence, passkeys, CSRF, task
// ownership and lock:* resource locks are unchanged in both modes.

const (
	gateModeFast   = "fast"
	gateModeStrict = "strict"

	// LabelGateStrict opts one task into strict gating in fast mode.
	LabelGateStrict = "gate:strict"

	// fastGateMaxClass is the highest impact class fast mode passes without
	// the dial: production additive/in-place steps (C7). Only C8 and C9 —
	// deletes, secrets, external messages, and irreversible or unknown
	// impact — park for the operator. Reversible work never blocks on the
	// human by default.
	fastGateMaxClass = 7
)

// GatesConfig is [gates].
type GatesConfig struct {
	// Mode is "fast" (the default) or "strict".
	Mode string `toml:"mode"`
}

func (g GatesConfig) validate() error {
	switch g.Mode {
	case "", gateModeFast, gateModeStrict:
		return nil
	}
	return fmt.Errorf("[gates] mode %q: want %q or %q", g.Mode, gateModeFast, gateModeStrict)
}

// gateStrict reports whether b goes through every verification and approval
// gate: [gates] mode = "strict", or b is labelled gate:strict.
func (c Config) gateStrict(b Bead) bool {
	return c.Gates.Mode == gateModeStrict || b.HasLabel(LabelGateStrict)
}

// fastGateLevel is b's effective level lvl (capped by why) raised to
// fastGateMaxClass when fast mode applies to b. It never raises a strict
// task, a task whose circuit breaker has tripped, or any task while autonomy
// is off.
func (c Config) fastGateLevel(b Bead, lvl int, why string, s autonomyState, stopped bool) (int, string) {
	if lvl >= fastGateMaxClass || c.gateStrict(b) || c.autonomyDisabled(stopped) {
		return lvl, why
	}
	if _, tripped := s.Breakers[b.ID]; tripped {
		return lvl, why
	}
	return fastGateMaxClass, ""
}
