package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// memoryProposalHarness runs the memory command against the fake store, as a
// desk with a named operator would.
func memoryProposalHarness(t *testing.T) (*taskHarness, func(opts memoryOptions, pos ...string) (string, error)) {
	t.Helper()
	h := newTaskHarness(storeBackendPG)
	cfg := Config{Operator: "alice"}
	env := h.env(cfg, map[string]string{"QUARTERMASTER_ACTOR": "desk"})
	return h, func(opts memoryOptions, pos ...string) (string, error) {
		h.out.Reset()
		err := memoryCLIWith(cfg, env, pos, false, opts)
		return h.out.String(), err
	}
}

func TestMemoryProposalStoresNothingUntilTheOperatorAccepts(t *testing.T) {
	h, run := memoryProposalHarness(t)
	out, err := run(memoryOptions{reason: "overrode shipping to every region at once"},
		"propose", "rollout-regions", "Prove the alerts in one region before the rest.")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Nothing is stored as a memory yet", "rollout-regions: Prove the alerts",
		"memory accept mp-", "--by alice", "memory drop mp-"} {
		if !strings.Contains(out, want) {
			t.Fatalf("propose output lacks %q:\n%s", want, out)
		}
	}
	if len(h.fs.memories) != 0 || len(h.fs.proposals) != 1 {
		t.Fatalf("proposing stored %v and proposed %v", h.fs.memories, h.fs.proposals)
	}
	id := h.fs.proposals[0].ID
	// No reader of memories can see it.
	if out, _ := run(memoryOptions{}, "search", "alerts", "region"); !strings.Contains(out, "No memories match") {
		t.Fatalf("a pending proposal answered a memory search: %q", out)
	}
	if out, _ := run(memoryOptions{}, "proposals"); !strings.Contains(out, id) || !strings.Contains(out, "overrode shipping") {
		t.Fatalf("proposals list = %q", out)
	}

	// Nobody but the operator settles it, including the desk that proposed it.
	for _, by := range []string{"", "coordinator", "desk", "worker"} {
		if _, err := run(memoryOptions{by: by}, "accept", id); err == nil || !strings.Contains(err.Error(), "operator's call") {
			t.Fatalf("accept --by %q = %v", by, err)
		}
		if _, err := run(memoryOptions{by: by}, "drop", id); err == nil {
			t.Fatalf("drop --by %q worked", by)
		}
	}
	if len(h.fs.memories) != 0 {
		t.Fatalf("a refused accept stored %v", h.fs.memories)
	}

	// One step keeps it, and a second one can't resolve it again.
	if out, err := run(memoryOptions{by: "alice"}, "accept", id); err != nil || !strings.Contains(out, "Kept rollout-regions") {
		t.Fatalf("accept = %q, %v", out, err)
	}
	if m := h.fs.memories["rollout-regions"]; m.Value != "Prove the alerts in one region before the rest." || m.UpdatedBy != "alice" {
		t.Fatalf("accepted memory = %+v", m)
	}
	if _, err := run(memoryOptions{by: "alice"}, "accept", id); err == nil || !strings.Contains(err.Error(), "already accepted") {
		t.Fatalf("a second accept = %v", err)
	}
	if _, err := run(memoryOptions{by: "alice"}, "drop", "mp-missing"); err == nil {
		t.Fatal("dropping a proposal that doesn't exist worked")
	}
	if out, _ := run(memoryOptions{}, "proposals"); !strings.Contains(out, "No memory proposals are waiting") {
		t.Fatalf("proposals after accepting = %q", out)
	}
}

func TestMemoryProposalsDeduplicateInOtherWords(t *testing.T) {
	h, run := memoryProposalHarness(t)
	h.fs.memories["friday-merges"] = store.Memory{Key: "friday-merges",
		Value: "Never merge a pull request on a Friday afternoon."}

	cases := []struct {
		name string
		key  string
		text string
		want string
	}{
		{"a memory in other words", "merging", "Don't merge pull requests on Friday afternoons.", `the memory "friday-merges"`},
		{"a taken key", "friday-merges", "Fridays are for reading, not for shipping anything at all.", "already covers this"},
		{"a contradiction", "ship-often", "Always merge a pull request on a Friday afternoon.", `the memory "friday-merges"`},
	}
	for _, c := range cases {
		out, err := run(memoryOptions{}, "propose", c.key, c.text)
		if err != nil || !strings.Contains(out, "Not proposed") || !strings.Contains(out, c.want) {
			t.Errorf("%s = %q, %v", c.name, out, err)
		}
	}
	if len(h.fs.proposals) != 0 {
		t.Fatalf("duplicates were proposed anyway: %+v", h.fs.proposals)
	}

	// A different lesson goes through, and then holds its own ground while it
	// waits and after the operator drops it.
	if _, err := run(memoryOptions{}, "propose", "rollout-regions", "Prove the alerts in one region before the rest."); err != nil {
		t.Fatal(err)
	}
	id := h.fs.proposals[0].ID
	out, _ := run(memoryOptions{}, "propose", "regions", "Prove alerts in a single region before the rest of them.")
	if !strings.Contains(out, "the pending proposal "+id) {
		t.Fatalf("a pending proposal didn't deduplicate: %q", out)
	}
	if _, err := run(memoryOptions{by: "alice"}, "drop", id); err != nil {
		t.Fatal(err)
	}
	out, _ = run(memoryOptions{}, "propose", "regions", "Prove the alerts in one region before the rest.")
	if !strings.Contains(out, "which the operator dropped") {
		t.Fatalf("a dropped correction came back: %q", out)
	}
	if len(h.fs.proposals) != 1 || len(h.fs.memories) != 1 {
		t.Fatalf("store = %v memories, %+v proposals", h.fs.memories, h.fs.proposals)
	}

	// --force is the way past it, for a correction that really does replace
	// what's stored, and the proposal says the accept would overwrite.
	out, err := run(memoryOptions{force: true, reason: "the operator reversed the Friday rule"},
		"propose", "friday-merges", "Merging on a Friday is fine when the change is small and watched.")
	if err != nil || !strings.Contains(out, "would replace the memory") {
		t.Fatalf("forced replacement = %q, %v", out, err)
	}
	if h.fs.memories["friday-merges"].Value != "Never merge a pull request on a Friday afternoon." {
		t.Fatal("forcing a proposal overwrote the memory before anybody accepted it")
	}
}

func TestMemoryLessonsAlike(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"Never merge a pull request on a Friday afternoon.", "Don't merge pull requests on Friday afternoons.", true},
		{"Prove the alerts in one region before the rest.", "Prove alerts in a single region before the rest of them.", true},
		{"Run the full test suite before merging.", "Run the full test suite before merging, every time.", true},
		{"Never merge a pull request on a Friday afternoon.", "Prove the alerts in one region before the rest.", false},
		{"Ask before deleting a branch somebody else pushed.", "Ask before merging a pull request somebody else opened.", false},
		{"Keep the desk guide short.", "Keep the worker brief short and specific.", false},
	} {
		if got := memoryLessonsAlike(c.a, c.b); got != c.want {
			t.Errorf("alike(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestMemoryProposalJSON(t *testing.T) {
	h := newTaskHarness(storeBackendPG)
	cfg := Config{Operator: "alice"}
	env := h.env(cfg, nil)
	if err := memoryCLIWith(cfg, env, []string{"propose", "k", "a lesson worth keeping"}, true, memoryOptions{}); err != nil {
		t.Fatal(err)
	}
	var got memoryProposalOutput
	if err := json.Unmarshal(h.out.Bytes(), &got); err != nil || !got.Proposed || got.Proposal == nil ||
		!strings.Contains(got.Accept, "--by alice") || got.Drop == "" {
		t.Fatalf("propose --json = %s, %v", h.out.String(), err)
	}
	h.out.Reset()
	if err := memoryCLIWith(cfg, env, []string{"propose", "k2", "a lesson worth keeping"}, true, memoryOptions{}); err != nil {
		t.Fatal(err)
	}
	got = memoryProposalOutput{}
	if err := json.Unmarshal(h.out.Bytes(), &got); err != nil || got.Proposed || got.Duplicate == nil {
		t.Fatalf("duplicate --json = %s, %v", h.out.String(), err)
	}
}

// A worker naming the operator is not the desk relaying an answer.
func TestMemoryProposalWorkerCannotAcceptAsTheOperator(t *testing.T) {
	h, run := memoryProposalHarness(t)
	if _, err := run(memoryOptions{}, "propose", "rollout-regions", "Prove the alerts in one region before the rest."); err != nil {
		t.Fatal(err)
	}
	id := h.fs.proposals[0].ID
	cfg := Config{Operator: "alice"}
	env := h.env(cfg, map[string]string{envTask: "t-1"})
	h.out.Reset()
	if err := memoryCLIWith(cfg, env, []string{"accept", id}, false, memoryOptions{by: "alice"}); err == nil || !strings.Contains(err.Error(), "cannot make it for them") {
		t.Fatalf("worker accept as the operator = %v", err)
	}
	if len(h.fs.memories) != 0 {
		t.Fatalf("a refused worker accept stored %v", h.fs.memories)
	}
}
