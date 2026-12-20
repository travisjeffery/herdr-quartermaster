package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Corrections, proposed rather than applied.
//
// When the operator overrides a recommendation or turns an approach down,
// the lesson used to survive only if somebody hand-wrote it into a memory,
// and `memory set` gave the desk no way to ask first. `memory propose`
// records the lesson in the operator's words as a pending proposal: it
// reaches no worker's prime and no memory search, a desk turn lists it as
// waiting (desk_settled.go), and one command from the operator keeps it or
// drops it. Distill already works this way, proposing the exact command in
// a note; this is the same rule with somewhere durable to put the proposal.
//
// Proposing deduplicates against what is already known, because a correction
// restated three times in three wordings is worse than one nobody kept: the
// memories, the proposals still pending, and the ones the operator dropped,
// which shouldn't come back in slightly different words.

// memoryProposalDedupLimit bounds the proposals a new one is compared
// against. Memories are compared whole; proposals only grow.
const memoryProposalDedupLimit = 500

// memoryOptions are the shared flags `quartermaster memory` reads beyond
// --json.
type memoryOptions struct {
	by     string
	reason string
	force  bool
	since  string
}

// memoryDuplicate is what a proposed lesson repeats.
type memoryDuplicate struct {
	// What names it for the reader: a memory key, or a proposal and its state.
	What  string `json:"what"`
	Value string `json:"value"`
	// SameKey says the key itself is taken, whatever the words say.
	SameKey bool `json:"same_key,omitempty"`
}

// memoryProposalTerms are a lesson's terms for comparison: the search terms,
// with a trailing plural taken off, so "merge pull requests on Fridays" and
// "merging a pull request on a Friday" still meet in the middle. It is
// deliberately not a stemmer. Near enough to catch a restatement, and the
// caller can always --force a lesson that only looks like one.
func memoryProposalTerms(text string) map[string]bool {
	out := map[string]bool{}
	for _, t := range memoryTerms(text) {
		if len(t) > 3 && strings.HasSuffix(t, "s") && !strings.HasSuffix(t, "ss") {
			t = strings.TrimSuffix(t, "s")
		}
		out[t] = true
	}
	return out
}

// memoryLessonsAlike reports whether two lessons say near enough the same
// thing to be one lesson: the same words outright, or most of the shorter
// one's terms appearing in the other. A contradiction counts, on purpose.
// "Always merge on Fridays" against "never merge on Fridays" is exactly the
// case where the desk should be shown the memory it is about to contradict,
// and propose a replacement under that key if the operator meant it.
func memoryLessonsAlike(a, b string) bool {
	na, nb := strings.Join(memoryWords(a), " "), strings.Join(memoryWords(b), " ")
	if na == "" || nb == "" {
		return false
	}
	if na == nb || strings.Contains(na, nb) || strings.Contains(nb, na) {
		return true
	}
	ta, tb := memoryProposalTerms(a), memoryProposalTerms(b)
	if len(ta) == 0 || len(tb) == 0 {
		return false
	}
	shared := 0
	for t := range ta {
		if tb[t] {
			shared++
		}
	}
	shorter := min(len(ta), len(tb))
	containment := float64(shared) / float64(shorter)
	// A three-term lesson restated in other words shares two of them
	// ("never merge on a Friday", "don't merge on Fridays"), so short
	// lessons get the looser bound their length leaves them.
	return (shared >= 2 && containment >= 0.8) || (shared >= 5 && containment >= 0.7) ||
		(shorter <= 3 && shared >= 2 && containment >= 0.66)
}

// findMemoryDuplicate returns what key/value repeats, if anything. A taken
// key comes first, because accepting would overwrite that memory whatever
// the words say; then a memory that already says it, then a proposal still
// waiting, then one the operator dropped.
func findMemoryDuplicate(key, value string, mems []store.Memory, proposals []store.MemoryProposal) (memoryDuplicate, bool) {
	for _, m := range mems {
		if m.Key == key {
			return memoryDuplicate{What: fmt.Sprintf("the memory %q", m.Key), Value: m.Value, SameKey: true}, true
		}
	}
	for _, m := range mems {
		if memoryLessonsAlike(value, m.Value) {
			return memoryDuplicate{What: fmt.Sprintf("the memory %q", m.Key), Value: m.Value}, true
		}
	}
	for _, status := range []string{store.MemoryProposalPending, store.MemoryProposalDropped} {
		for _, p := range proposals {
			if p.Status != status {
				continue
			}
			if p.Key == key && status == store.MemoryProposalPending {
				return memoryDuplicate{What: fmt.Sprintf("the pending proposal %s (%q)", p.ID, p.Key), Value: p.Value, SameKey: true}, true
			}
			if memoryLessonsAlike(value, p.Value) {
				what := fmt.Sprintf("the pending proposal %s (%q)", p.ID, p.Key)
				if status == store.MemoryProposalDropped {
					what = fmt.Sprintf("the proposal %s (%q), which the operator dropped", p.ID, p.Key)
				}
				return memoryDuplicate{What: what, Value: p.Value}, true
			}
		}
	}
	return memoryDuplicate{}, false
}

type memoryProposalOutput struct {
	Proposed  bool                  `json:"proposed"`
	Proposal  *store.MemoryProposal `json:"proposal,omitempty"`
	Duplicate *memoryDuplicate      `json:"duplicate,omitempty"`
	Accept    string                `json:"accept,omitempty"`
	Drop      string                `json:"drop,omitempty"`
}

func (r taskRun) memoryAcceptCommand(id string) string {
	return fmt.Sprintf("quartermaster memory accept %s --by %s", id, r.cfg.operatorName())
}

func (r taskRun) memoryDropCommand(id string) string {
	return fmt.Sprintf("quartermaster memory drop %s --by %s", id, r.cfg.operatorName())
}

// proposeMemory is `memory propose`: it records a pending proposal unless
// the lesson is already known, and it writes no memory either way.
func (r taskRun) proposeMemory(key, value string, opts memoryOptions) error {
	if err := r.writable(); err != nil {
		return err
	}
	key, value = strings.TrimSpace(key), strings.TrimSpace(value)
	if key == "" || value == "" || strings.ContainsAny(key, " \t\n") {
		return fmt.Errorf("%w: a memory proposal needs a one-word key and a lesson", store.ErrInvalidInput)
	}
	if len(key) > 200 || len(value) > 8000 {
		return fmt.Errorf("%w: a memory proposal's key is at most 200 bytes and its lesson 8000", store.ErrInvalidInput)
	}
	mems, err := r.ts.ListMemories(r.ctx)
	if err != nil {
		return err
	}
	proposals, err := r.ts.ListMemoryProposals(r.ctx, "", memoryProposalDedupLimit)
	if err != nil {
		return err
	}
	if dup, ok := findMemoryDuplicate(key, value, mems, proposals); ok && !opts.force {
		if r.json {
			return r.writeJSON(memoryProposalOutput{Duplicate: &dup})
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Not proposed: %s already covers this.\n  %s\n", dup.What, dup.Value)
		if dup.SameKey {
			b.WriteString("If the correction replaces it, propose it again with --force and tell the operator the accept would overwrite that memory. Otherwise pick another key.\n")
		} else {
			b.WriteString("If this really is a different lesson, or it contradicts that one and the operator meant it, propose it again with --force (under the same key when it replaces it).\n")
		}
		_, err := io.WriteString(r.out, b.String())
		return err
	}
	p, err := r.ts.ProposeMemory(r.ctx, store.MemoryProposal{
		Key: key, Value: value, Reason: sanitizeDesktopLine(opts.reason, 500), ProposedBy: r.actor,
	})
	if err != nil {
		return err
	}
	replaces := slices.ContainsFunc(mems, func(m store.Memory) bool { return m.Key == key })
	if r.json {
		return r.writeJSON(memoryProposalOutput{Proposed: true, Proposal: &p, Accept: r.memoryAcceptCommand(p.ID), Drop: r.memoryDropCommand(p.ID)})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Proposed %s. Nothing is stored as a memory yet.\n  %s: %s\n", p.ID, p.Key, p.Value)
	if p.Reason != "" {
		fmt.Fprintf(&b, "  because: %s\n", p.Reason)
	}
	if replaces {
		fmt.Fprintf(&b, "  Accepting it would replace the memory %q already stored.\n", key)
	}
	fmt.Fprintf(&b, "Show the operator the lesson in their words and let them call it:\n  keep it: %s\n  drop it: %s\n",
		r.memoryAcceptCommand(p.ID), r.memoryDropCommand(p.ID))
	_, err = io.WriteString(r.out, b.String())
	return err
}

// memoryProposals lists the proposals waiting on the operator, oldest first.
func (r taskRun) memoryProposals() error {
	proposals, err := r.ts.ListMemoryProposals(r.ctx, store.MemoryProposalPending, memoryProposalDedupLimit)
	if err != nil {
		return err
	}
	slices.Reverse(proposals) // the store lists newest first
	if r.json {
		if proposals == nil {
			proposals = []store.MemoryProposal{}
		}
		return r.writeJSON(proposals)
	}
	if len(proposals) == 0 {
		_, err := io.WriteString(r.out, "No memory proposals are waiting.\n")
		return err
	}
	var b strings.Builder
	for _, p := range proposals {
		fmt.Fprintf(&b, "%s · %s: %s\n", p.ID, p.Key, p.Value)
		if p.Reason != "" {
			fmt.Fprintf(&b, "  because: %s\n", p.Reason)
		}
		fmt.Fprintf(&b, "  keep it: %s\n  drop it: %s\n", r.memoryAcceptCommand(p.ID), r.memoryDropCommand(p.ID))
	}
	_, err = io.WriteString(r.out, b.String())
	return err
}

// resolveMemoryProposal is `memory accept|drop`. It is the operator's call
// and nobody else's, which is the whole point of proposing: the desk relays
// the operator's answer the way it relays a decision, and the Layer 2 fence
// already refuses --by <operator> to the background coordinator.
func (r taskRun) resolveMemoryProposal(id string, accept bool, opts memoryOptions) error {
	if err := r.writable(); err != nil {
		return err
	}
	verb := "drop"
	if accept {
		verb = "accept"
	}
	if !r.cfg.isOperator(opts.by) {
		return fmt.Errorf("memory %s is the operator's call (--by %s): a proposal stays pending until they say so, and nothing is stored in the meantime", verb, r.cfg.operatorName())
	}
	if r.getenv != nil && workerTaskEnv(r.getenv) != "" {
		// A worker naming the operator is not the desk relaying their
		// answer: the operator never talks to a worker directly, so its
		// environment naming a task is enough to refuse. The desk and the
		// operator's own terminal carry no task.
		return fmt.Errorf("memory %s is the operator's call, and a worker on %s cannot make it for them; leave the proposal pending", verb, workerTaskEnv(r.getenv))
	}
	p, err := r.ts.ResolveMemoryProposal(r.ctx, id, accept, opts.by)
	if err != nil {
		return err
	}
	if r.json {
		return r.writeJSON(p)
	}
	if accept {
		return r.ok("Kept %s: %s", p.Key, p.Value)
	}
	return r.ok("Dropped %s (%s). The same correction won't be proposed again in other words", p.ID, p.Key)
}
