package main

import (
	"testing"
	"time"
)

// One predicate decides who may answer a needs_me question: the delegated
// desk leaves to the background coordinator exactly the questions the gate
// passes, and keeps the rest for the operator with the gate's reason.
func TestNeedsMeGateDecidesTheDesk(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	cfg := delegatedConfig() // standing level 4
	cfg.Gates.Mode = gateModeStrict
	// The desk keeps for the operator what no one else may answer at the
	// standing maximum.
	maxClass := maxStanding
	cases := []struct {
		name   string
		notes  string
		reason string
		detail string
	}{
		{"within the dial", structuredQuestion(2, true, false), "", ""},
		{"at the dial", structuredQuestion(4, true, false), "", ""},
		{"run command", "RUN: aws sso login", needsMeGateRunCommand, ""},
		{"run beside a question", structuredQuestion(2, true, false) + "RUN: make deploy\n", needsMeGateRunCommand, ""},
		{"free text", "QUESTION: what should the banner say?", needsMeGateNotStructured, ""},
		{"critical", structuredQuestion(2, true, true), needsMeGateCritical, ""},
		{"no recommendation", structuredQuestion(2, false, false), needsMeGateNoRecommendation, ""},
		{"no recommendation nor class", structuredQuestion(-1, false, false), needsMeGateNoRecommendation, ""},
		{"no class", structuredQuestion(-1, true, false), needsMeGateNoClass, ""},
		{"above the dial", structuredQuestion(5, true, false), needsMeGateAboveLevel, "C5 > L4"},
		{"above the max class", structuredQuestion(8, true, false), needsMeGateAboveMaxClass, "C8 > max 7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: tc.notes}
			g, reason, detail := evaluateNeedsMeGate(cfg, b, maxClass)
			if reason != tc.reason || detail != tc.detail || (g == nil) != (tc.reason != "") {
				t.Fatalf("evaluateNeedsMeGate = %+v, %q, %q; want %q, %q", g, reason, detail, tc.reason, tc.detail)
			}

			// The desk.
			th := needsMeThread(b.ID, b.Notes)
			deskCfg := cfg
			cands, observed := deskLiveDecisions(deskCfg, &th, SnoozeState{}, t0.Add(time.Minute))
			if !observed || len(cands) != 1 {
				t.Fatalf("desk decisions = %+v (observed %v)", cands, observed)
			}
			c := cands[0]
			if tc.reason != "" && (c.event.Reason != tc.reason || c.after != 0) {
				t.Fatalf("desk = %q after %v; want %q at once", c.event.Reason, c.after, tc.reason)
			}
			if tc.reason == "" && (c.event.Reason != deskReasonDeadline || c.after != deskCfg.escalateNeedsMeAfter()) {
				t.Fatalf("desk = %q after %v; want the deadline", c.event.Reason, c.after)
			}
		})
	}
}
