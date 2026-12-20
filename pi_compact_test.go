package main

import (
	"testing"
	"time"
)

func TestPiCompactBudget(t *testing.T) {
	for in, want := range map[int]int{0: defaultPiCompactAtTokens, -1: 0, 90000: 90000} {
		if got := piCompactBudget(in); got != want {
			t.Errorf("piCompactBudget(%d) = %d, want %d", in, got, want)
		}
	}
	for v, ok := range map[int]bool{0: true, -5: true, minPiCompactAtTokens: true, minPiCompactAtTokens - 1: false, 1<<24 + 1: false} {
		if err := validateCompactAt("[desk]", v); (err == nil) != ok {
			t.Errorf("validateCompactAt(%d) = %v", v, err)
		}
	}
}

func TestPiCompactorDue(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var off *piCompactor
	if off.due(1<<20, now) || (&piCompactor{}).due(1<<20, now) {
		t.Fatal("disabled compactor fired")
	}
	c := &piCompactor{budget: 100000}
	if c.due(99999, now) || !c.due(100000, now) {
		t.Fatal("budget threshold wrong")
	}
	c.lastAt, c.lastAfter = now, 70000
	if c.due(500000, now.Add(piCompactCooldown-time.Second)) {
		t.Fatal("fired inside the cooldown")
	}
	// A floor of 70k raises the threshold to 140k.
	later := now.Add(piCompactCooldown)
	if c.due(139999, later) || !c.due(140000, later) {
		t.Fatal("floor-adjusted threshold wrong")
	}
}
