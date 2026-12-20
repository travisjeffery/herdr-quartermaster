package main

import (
	"fmt"
	"slices"
	"strings"
)

// The digest a person reads, as opposed to the one --json and the outbox
// carry. How much it says is a decision, not an accident of how much
// happened (docs/design/task-authority.md, "How much the digest says"):
//
//   - What needs the operator comes first and in full. A question the
//     digest capped away would be a question nobody answers.
//   - An outcome or an exception gets its own line with its reason: a
//     merge, a red PR, a task newly blocked, a close the verifier could
//     not check, a question retired without an answer, tasks expiring.
//   - Routine work gets a count and a short list of titles. Closed tasks
//     are titles rather than a paragraph each, automatic steps behind
//     those closes and Quartermaster's own bookkeeping are a count, and a
//     section with more healthy rows than anyone reads shows its
//     exceptions and counts the rest.
//
// Nothing here decides what happened. Digest.ChangeItems and the sections
// keep every event and every task, --json prints them whole, and the
// outbox keys a delivery on each full line, so folding in this file can
// never lose an event or send one twice.

// headline is the digest in one line of counts. What needs the operator is
// always there, zero included, because that zero is the point; the rest
// appear only when there are some, so a quiet digest does not open with
// eight zeros.
func (d Digest) headline() string {
	active, parked, _, _ := d.needsYouSplit()
	need := fmt.Sprintf("%d need you", len(active))
	if len(parked) > 0 {
		need = fmt.Sprintf("%d need you (%d parked)", len(active), len(parked))
	}
	parts := []string{need}
	for _, c := range []struct {
		n    int
		what string
	}{
		{d.count(SecWaiting), "waiting"},
		{d.count(SecBlocked), "blocked"},
		{d.count(SecInProgress), "in progress"},
		{d.count(SecMerged), "merged"},
		{d.count(SecRollingOut), "rolling out"},
		{d.count(SecReady), "next"},
		{d.count(SecBacklog), "backlog"},
		{d.stale(), "stale"},
		{len(d.Expiring), "expiring"},
	} {
		if c.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", c.n, c.what))
		}
	}
	return strings.Join(parts, " · ")
}

// stepsWithoutYou is how many automatic steps this digest covers, counted
// from the changes rather than from Auto so a step the outbox already
// delivered is not announced again as a number.
func (d Digest) stepsWithoutYou() int {
	n := 0
	for _, c := range d.ChangeItems {
		if c.Kind == "auto" || c.Kind == "attested" {
			n++
		}
	}
	return n
}

// quiet is the line that tells a quiet digest from a broken one: whether
// anything needed the operator, and how much ran without them.
func (d Digest) quiet() string {
	active, parked, _, _ := d.needsYouSplit()
	s := "nothing needed you"
	switch {
	case len(active) > 0 && len(parked) > 0:
		s = fmt.Sprintf("%d need you (%d parked)", len(active), len(parked))
	case len(active) > 0:
		s = fmt.Sprintf("%d need you", len(active))
	case len(parked) > 0:
		s = fmt.Sprintf("nothing active needed you (%d parked)", len(parked))
	}
	if n := d.stepsWithoutYou(); n > 0 {
		return s + fmt.Sprintf("; %d %s without you", n, plural(n, "step"))
	}
	return s + "; no steps without you"
}

// changeTitle is a task as a human line names it: the title first, because
// that is what the operator recognizes, and the id after it to act on.
func changeTitle(c digestChange) string {
	switch {
	case c.Title != "" && c.Task != "":
		return fmt.Sprintf("%s (%s)", shortTitle(c.Title, 80), c.Task)
	case c.Title != "":
		return shortTitle(c.Title, 80)
	default:
		return c.Task
	}
}

// prChangeLine is a PR change as an outcome: what happened to which PR,
// and the work it belongs to.
func prChangeLine(label string, c digestChange) string {
	ref := c.Detail
	if ref == "" {
		ref = c.Text
	}
	if t := changeTitle(c); t != "" {
		return fmt.Sprintf("%s: %s — %s", label, ref, t)
	}
	return fmt.Sprintf("%s: %s", label, ref)
}

// stepWords is an automatic step's note shortened to what was done. Notes
// are written "<what> — <evidence>", and the evidence is most of the
// length: a real digest carried landing notes over a thousand characters
// each. The note itself stays on the task and in the journal.
func stepWords(note string) string {
	what, _, _ := strings.Cut(note, " — ")
	if len(what) < 40 {
		// A terse opening ("HOLD: parked by coordinator") says little
		// without what follows it.
		what = note
	}
	// The plain-notes headline does the rest: a sentence or two, with the
	// hashes, paths and delegation ids nobody reads taken out.
	head, _ := headline(what)
	return head
}

// humanChanges is what changed, folded for a person. top caps each group;
// expand gives closed tasks a title per line, which digest.md has room for
// and a notification does not. The second result says whether anything was
// folded or capped, so the file can point at the full detail only when
// there is more to see.
//
// A task that started needing the operator isn't here either, when the
// needs-you list above already says it in full; saying it twice is how a
// digest gets long without getting clearer. One that arrived parked does
// get a line, because titles under Parked are capped and it would
// otherwise trigger a notification that never mentions it.
func (d Digest) humanChanges(top int, expand bool) ([]string, bool) {
	byKind := map[string][]digestChange{}
	for _, c := range d.ChangeItems {
		byKind[c.Kind] = append(byKind[c.Kind], c)
	}
	var lines []string
	folded := false
	// group shows one kind a line each, up to top, and counts the rest.
	group := func(kind, more string, line func(digestChange) string) {
		items := byKind[kind]
		for _, c := range items[:min(top, len(items))] {
			lines = append(lines, line(c))
		}
		if n := len(items) - top; n > 0 {
			folded = true
			lines = append(lines, fmt.Sprintf("…and %d more %s", n, more))
		}
	}

	active, _, _, _ := d.needsYouSplit()
	activeIDs := map[string]bool{}
	for _, it := range active {
		activeIDs[it.Task.ID] = true
	}
	var parkedNew []digestChange
	for _, c := range byKind["needs_you"] {
		if !activeIDs[c.Task] {
			parkedNew = append(parkedNew, c)
		}
	}
	for _, c := range parkedNew[:min(top, len(parkedNew))] {
		lines = append(lines, "Needs you, parked: "+changeTitle(c))
	}
	if n := len(parkedNew) - top; n > 0 {
		folded = true
		lines = append(lines, fmt.Sprintf("…and %d more parked questions", n))
	}

	// What went wrong, or stopped moving, first.
	group("checks_failing", "with checks failing", func(c digestChange) string { return prChangeLine("Checks failing", c) })
	group("conflicts", "with conflicts", func(c digestChange) string { return prChangeLine("Conflicts", c) })
	group("changes_requested", "with changes requested", func(c digestChange) string { return prChangeLine("Changes requested", c) })
	group("pr_closed", "PRs closed without merging", func(c digestChange) string { return prChangeLine("PR closed without merging", c) })
	group("blocked", "newly blocked", func(c digestChange) string { return "Blocked: " + changeTitle(c) })
	group("attested", "closed on attestation", func(c digestChange) string {
		return shortTitle(fmt.Sprintf("%s %s", changeTitle(c), c.Detail), 220)
	})
	group("retired", "questions retired without an answer", func(c digestChange) string {
		if c.Detail != "" {
			return shortTitle(c.Detail, 220)
		}
		return shortTitle("Retired: "+c.Text, 220)
	})
	for _, kind := range []string{"expired", "on_notice"} {
		for _, c := range byKind[kind] {
			// Each is already one plain line for however many tasks it
			// covers (backlog.go).
			lines = append(lines, capitalize(c.Text))
		}
	}

	// Then what changed what's live, and what finished.
	group("merged", "merged", func(c digestChange) string {
		ref := c.Detail
		if ref == "" {
			ref = c.Text
		}
		if c.Title != "" {
			return fmt.Sprintf("Merged %s — %s", ref, changeTitle(c))
		}
		return "Merged " + ref
	})
	if closed := byKind["closed"]; len(closed) > 0 {
		closedLines, f := closedChangeLines(closed, top, expand)
		lines = append(lines, closedLines...)
		folded = folded || f
	}

	// Progress that isn't an outcome yet is one line, however many PRs it
	// covers: a green check is a step toward a merge, and the merge will
	// get its own line when it happens.
	for _, p := range []struct{ kind, label string }{{"checks_green", "Checks green"}, {"approved", "Approved"}} {
		items := byKind[p.kind]
		if len(items) == 0 {
			continue
		}
		refs := make([]string, 0, min(top, len(items)))
		for _, c := range items[:min(top, len(items))] {
			refs = append(refs, c.Detail)
		}
		line := fmt.Sprintf("%s: %d %s (%s", p.label, len(items), plural(len(items), "PR"), strings.Join(refs, ", "))
		if n := len(items) - len(refs); n > 0 {
			folded = true
			line += fmt.Sprintf(" and %d more", n)
		}
		lines = append(lines, line+")")
	}

	// Last, the steps agents took without the operator that no outcome
	// above already covers.
	closedIDs := map[string]bool{}
	for _, c := range byKind["closed"] {
		closedIDs[c.Task] = true
	}
	for _, b := range d.Expired {
		if b.Status == StatusClosed {
			closedIDs[b.ID] = true
		}
	}
	var steps []digestChange
	bookkeeping, behind := 0, 0
	for _, c := range byKind["auto"] {
		switch {
		case c.Routine:
			bookkeeping++
		case closedIDs[c.Task]:
			// The close is the outcome; the landing note behind it is
			// evidence, and it lives on the task.
			behind++
		default:
			steps = append(steps, c)
		}
	}
	for _, c := range steps[:min(top, len(steps))] {
		lines = append(lines, fmt.Sprintf("%s: %s", changeTitle(c), stepWords(c.Detail)))
	}
	if n := len(steps) - top; n > 0 {
		folded = true
		lines = append(lines, fmt.Sprintf("…and %d more %s on open tasks", n, plural(n, "step")))
	}
	if n := bookkeeping + behind; n > 0 {
		folded = true
		var what []string
		if behind > 0 {
			what = append(what, fmt.Sprintf("%d behind the closes above", behind))
		}
		if bookkeeping > 0 {
			what = append(what, fmt.Sprintf("%d bookkeeping (dispatches, stops, review requests)", bookkeeping))
		}
		lines = append(lines, fmt.Sprintf("%d more %s without you need no reading: %s",
			n, plural(n, "step"), strings.Join(what, ", ")))
	}
	return lines, folded
}

// closedChangeLines is the work that finished. A few closes keep their
// reason, because that is the outcome; many become a count and titles,
// because a day that closes eight hundred tasks and a day that closes
// sixteen should not differ by eight hundred lines.
func closedChangeLines(closed []digestChange, top int, expand bool) ([]string, bool) {
	if len(closed) <= 3 {
		var lines []string
		for _, c := range closed {
			line := "Closed: " + changeTitle(c)
			if c.Detail != "" {
				line += " — " + shortTitle(c.Detail, 120)
			}
			lines = append(lines, line)
		}
		return lines, false
	}
	shown := min(len(closed), digestClosedTitles)
	if !expand {
		shown = min(len(closed), top)
	}
	head := fmt.Sprintf("Closed %d tasks", len(closed))
	if !expand {
		titles := make([]string, 0, shown)
		for _, c := range closed[:shown] {
			titles = append(titles, shortTitle(c.Title, 60))
		}
		s := head + ": " + strings.Join(titles, "; ")
		if n := len(closed) - shown; n > 0 {
			s += fmt.Sprintf("; and %d more", n)
		}
		return []string{s}, true
	}
	lines := []string{head + ":"}
	for _, c := range closed[:shown] {
		lines = append(lines, "  - "+changeTitle(c))
	}
	if n := len(closed) - shown; n > 0 {
		lines = append(lines, fmt.Sprintf("  - and %d more", n))
	}
	return lines, true
}

// digestSectionView is how much of one section a person sees.
type digestSectionView struct {
	items []DigestItem
	// omitted is the line standing for the rest, "" when the section is
	// whole or when the headline's count already says everything there is.
	omitted string
	// note is a line the section carries whatever it lists: the backlog's
	// expiry notice, today.
	note string
}

func staleItems(items []DigestItem) []DigestItem {
	var out []DigestItem
	for _, it := range items {
		if it.Stale {
			out = append(out, it)
		}
	}
	return out
}

// omittedWords stands for the items a section didn't list, and says whether
// any of them was stale — the one thing about them that could matter.
func omittedWords(all, shown []DigestItem, what string) string {
	n := len(all) - len(shown)
	if n <= 0 {
		return ""
	}
	seen := map[string]bool{}
	for _, it := range shown {
		seen[it.Task.ID] = true
	}
	stale := 0
	for _, it := range all {
		if !seen[it.Task.ID] && it.Stale {
			stale++
		}
	}
	s := fmt.Sprintf("and %d more %s", n, what)
	if stale > 0 {
		return s + fmt.Sprintf(", %d of them stale", stale)
	}
	return s + ", none of them stale"
}

// waitingRank puts the PRs that want attention ahead of the ones simply
// waiting, so a capped list drops the healthy end.
func waitingRank(it DigestItem) int {
	switch {
	case it.State.Gate == GateFailing:
		return 0
	case it.PR != nil && (it.PR.Mergeable == "CONFLICTING" || it.PR.ReviewDecision == "CHANGES_REQUESTED"):
		return 1
	case it.State.Gate == GateReady:
		return 2
	case it.Stale:
		return 3
	}
	return 4
}

// sectionView decides one section. A section small enough to read shows
// whole, because a snapshot of eight running tasks is useful; a section
// with a hundred and fifty shows the stale ones and counts the rest,
// because the same list an hour later would be the same list. The backlog
// never lists titles — ready work is the curated end of it, and expiry is
// the only backlog fact with a deadline.
func (d Digest) sectionView(sec Section) digestSectionView {
	items := d.Sections[sec]
	switch sec {
	case SecWaiting, SecRollingOut:
		// Delivery and rollout are what's changing what's live, and there
		// are rarely many. Past the cap the exceptions come first.
		if len(items) <= digestGroupTop {
			return digestSectionView{items: items}
		}
		ranked := slices.Clone(items)
		slices.SortStableFunc(ranked, func(a, b DigestItem) int { return waitingRank(a) - waitingRank(b) })
		shown := ranked[:digestGroupTop]
		what := "waiting on review or merge"
		if sec == SecRollingOut {
			what = "rolling out"
		}
		return digestSectionView{items: shown, omitted: omittedWords(items, shown, what)}
	case SecInProgress:
		if len(items) <= digestSmallList {
			return digestSectionView{items: items}
		}
		shown := staleItems(items)
		if len(shown) == 0 {
			return digestSectionView{}
		}
		shown = shown[:min(digestGroupTop, len(shown))]
		return digestSectionView{items: shown, omitted: omittedWords(items, shown, "in progress")}
	case SecBlocked, SecMerged:
		what := "blocked"
		if sec == SecMerged {
			what = "merged and closing up"
		}
		if len(items) <= digestReadyTop {
			return digestSectionView{items: items}
		}
		shown := staleItems(items)
		shown = shown[:min(digestGroupTop, len(shown))]
		if len(shown) == 0 {
			// The headline already counted them, and none is stale:
			// there is nothing in this section to read.
			return digestSectionView{}
		}
		return digestSectionView{items: shown, omitted: omittedWords(items, shown, what)}
	case SecReady:
		shown := items[:min(digestReadyTop, len(items))]
		v := digestSectionView{items: shown}
		if n := len(items) - len(shown); n > 0 {
			v.omitted = fmt.Sprintf("and %d more ready", n)
		}
		return v
	case SecBacklog:
		if len(d.Expiring) == 0 {
			return digestSectionView{}
		}
		n := len(d.Expiring)
		return digestSectionView{note: fmt.Sprintf("_%d %s on notice: the first %s; `quartermaster backlog` lists them._",
			n, plural(n, "task"), expiryWords(d.Expiring[0].ExpiresAt, d.At))}
	}
	return digestSectionView{items: items}
}

// detailPointer says where the full record is, for a digest that folded
// something. It names views that can be asked again — the report for this
// window, the board and the task list for open work — rather than a digest
// re-run, which would cover a different window.
func (d Digest) detailPointer() string {
	parts := []string{}
	if !d.Since.IsZero() {
		hours := max(1, int(d.At.Sub(d.Since).Hours())+1)
		parts = append(parts, fmt.Sprintf("`quartermaster report --since %dh` for every close and step in this window", hours))
	}
	parts = append(parts,
		"the board or `quartermaster task list` for every open task",
		"`quartermaster task show <id>` for a task's own notes",
		"`--json` on a digest run for the same facts as data")
	return "_Full detail: " + strings.Join(parts, ", ") + "._"
}

func renderDigest(d Digest) string {
	var s strings.Builder
	fmt.Fprintf(&s, "# Tasks digest: %s\n\n%s (%d open)\n", d.At.Format("2006-01-02 15:04 MST"), d.headline(), d.Total)
	for _, w := range d.Warnings {
		fmt.Fprintf(&s, "\n> WARNING: %s\n", w)
	}
	writeItem := func(it DigestItem) {
		fmt.Fprintf(&s, "- %s\n", itemLine(it, d.At))
		if detail := itemDetail(it); detail != "" {
			fmt.Fprintf(&s, "  - %s\n", detail)
		}
	}

	active, parked, _, _ := d.needsYouSplit()
	changes, folded := d.humanChanges(digestGroupTop, true)
	switch {
	case d.Since.IsZero() && len(d.ChangeItems) == 0:
		s.WriteString("\nFirst digest, so there's nothing to compare with yet.\n")
	case len(active) == 0 && len(changes) == 0 && len(d.HeldChanges) == 0:
		if len(parked) > 0 {
			s.WriteString("\nNothing active needs you, and nothing changed since the last digest.\n")
		} else {
			s.WriteString("\nNothing needs you, and nothing changed since the last digest.\n")
		}
	}

	folded = writeDigestNeedsYou(&s, d, writeItem) || folded
	if len(changes) > 0 {
		fmt.Fprintf(&s, "\n## Changed since the last digest (%d)\n\n", len(d.ChangeItems))
		for _, c := range changes {
			if strings.HasPrefix(c, "  - ") {
				s.WriteString(c + "\n")
				continue
			}
			fmt.Fprintf(&s, "- %s\n", c)
		}
	}
	folded = writeDigestHeldChanges(&s, d.HeldChanges) || folded
	writeDigestPreSurfaceResolved(&s, d.PreSurfaceResolved)

	for _, sec := range []Section{SecWaiting, SecRollingOut, SecBlocked, SecInProgress, SecMerged, SecReady, SecBacklog} {
		v := d.sectionView(sec)
		if len(v.items) == 0 && v.note == "" && v.omitted == "" {
			// An empty section, or one whose count in the headline is all
			// there is to say, doesn't get a heading.
			if len(d.Sections[sec]) > 0 {
				folded = true
			}
			continue
		}
		fmt.Fprintf(&s, "\n## %s (%d)\n\n", sec, len(d.Sections[sec]))
		if v.note != "" {
			s.WriteString(v.note + "\n")
			if len(v.items) > 0 {
				s.WriteString("\n")
			}
		}
		for _, it := range v.items {
			writeItem(it)
		}
		if v.omitted != "" {
			folded = true
			fmt.Fprintf(&s, "- _%s_\n", v.omitted)
		}
	}
	if d.Backups != "" {
		fmt.Fprintf(&s, "\n_Backups: %s._\n", d.Backups)
	}
	if folded {
		s.WriteString("\n" + d.detailPointer() + "\n")
	}
	return s.String()
}

func splitNeedsYouByOutbox(active []DigestItem) (prominent, repeating []DigestItem) {
	for _, it := range active {
		if outboxDeltaCollapsed(it.OutboxDelta) {
			repeating = append(repeating, it)
		} else {
			prominent = append(prominent, it)
		}
	}
	return prominent, repeating
}

// writeDigestHeldChanges lists deliveries an interrupted run may or may not
// have sent. They are a failure, so they keep their lines; the cap and the
// shortening are there because a held line is a full event line, landing
// notes included.
func writeDigestHeldChanges(s *strings.Builder, held []string) bool {
	if len(held) == 0 {
		return false
	}
	fmt.Fprintf(s, "\n## Delivery unconfirmed, held (%d)\n\n", len(held))
	s.WriteString("_An interrupted delivery may or may not have sent these; they are not sent again. Settle them with `quartermaster outbox held`._\n\n")
	for _, c := range held[:min(digestGroupTop, len(held))] {
		fmt.Fprintf(s, "- %s\n", shortTitle(c, 220))
	}
	if n := len(held) - digestGroupTop; n > 0 {
		fmt.Fprintf(s, "- _and %d more held_\n", n)
		return true
	}
	return false
}

func writeDigestPreSurfaceResolved(s *strings.Builder, notes []PreSurfaceNote) {
	if len(notes) == 0 {
		return
	}
	fmt.Fprintf(s, "\n## Cleared on live re-check (%d)\n\n", len(notes))
	for _, n := range notes[:min(digestGroupTop, len(notes))] {
		label := n.Task
		if label == "" {
			label = n.ItemID
		}
		fmt.Fprintf(s, "- **%s**: cleared before surfacing — %s\n", label, n.Evidence)
	}
	if n := len(notes) - digestGroupTop; n > 0 {
		fmt.Fprintf(s, "- _and %d more cleared_\n", n)
	}
}

// writeDigestNeedsYou is the one list the digest never caps: every question
// that is new or changed appears in full, however many there are. Questions
// already announced collapse to a line each, and parked ones to titles,
// because the operator has already decided not to answer those now.
func writeDigestNeedsYou(s *strings.Builder, d Digest, writeItem func(DigestItem)) bool {
	active, parked, snoozed, dormant := d.needsYouSplit()
	if len(active) == 0 && len(parked) == 0 {
		return false
	}
	folded := false
	prominent, repeating := splitNeedsYouByOutbox(active)
	if len(parked) > 0 {
		fmt.Fprintf(s, "\n## Needs you — Active (%d)\n\n", len(active))
	} else {
		fmt.Fprintf(s, "\n## %s (%d)\n\n", SecNeedsYou, len(active))
	}
	if len(active) == 0 {
		s.WriteString("_None active._\n")
	}
	for _, it := range prominent {
		writeItem(it)
	}
	if len(repeating) > 0 {
		if len(prominent) > 0 {
			s.WriteString("\n")
		}
		fmt.Fprintf(s, "### Still waiting (%d)\n\n", len(repeating))
		for _, it := range repeating[:min(digestGroupTop, len(repeating))] {
			fmt.Fprintf(s, "- **%s** P%d %s · %s\n", it.Task.ID, it.Task.Priority, shortTitle(it.Task.Title, 90), stillWaitingWords(it))
		}
		if n := len(repeating) - digestGroupTop; n > 0 {
			folded = true
			fmt.Fprintf(s, "- _and %d more still waiting; the board's Decision Queue (`Q`) has them all_\n", n)
		}
	}
	if len(parked) > 0 {
		fmt.Fprintf(s, "\n### Parked / Dormant (%s)\n\n", formatParkedBreakdown(snoozed, dormant))
		for _, it := range parked[:min(digestReadyTop, len(parked))] {
			fmt.Fprintf(s, "- %s\n", itemLine(it, d.At))
		}
		if n := len(parked) - digestReadyTop; n > 0 {
			folded = true
			fmt.Fprintf(s, "- _and %d more parked_\n", n)
		}
	}
	return folded
}

func stillWaitingWords(it DigestItem) string {
	if it.StillWaiting != "" {
		return it.StillWaiting
	}
	return fmt.Sprintf("still waiting, day %d", max(1, it.DayCount))
}

// summary is the notification. It follows the file's order and its folding,
// with top capping each list: what needs the operator, then what changed as
// outcomes and counts. It used to carry the first few full event lines
// whatever they were, which meant a landing note of a thousand characters
// could be most of a Slack message and the failures behind it never showed.
func (d Digest) summary(top int) (string, string) {
	title := "Tasks: " + d.headline()
	body := []string{d.quiet()}
	for _, w := range d.Warnings {
		body = append(body, "", "WARNING: "+w)
	}
	needs, parked, _, _ := d.needsYouSplit()
	prominent, repeating := splitNeedsYouByOutbox(needs)
	if len(prominent) > 0 {
		body = append(body, "", "Needs you:")
		for _, it := range prominent[:min(top, len(prominent))] {
			line := fmt.Sprintf("%s P%d %s", it.Task.ID, it.Task.Priority, shortTitle(it.Task.Title, 70))
			if it.Stale {
				line += " (stale " + ago(it.Task.UpdatedAt, d.At) + ")"
			}
			body = append(body, line)
		}
		if n := len(prominent) - top; n > 0 {
			body = append(body, fmt.Sprintf("…and %d more", n))
		}
	}
	if len(repeating) > 0 {
		body = append(body, "", "Still waiting:")
		for _, it := range repeating[:min(top, len(repeating))] {
			body = append(body, fmt.Sprintf("%s P%d %s (%s)", it.Task.ID, it.Task.Priority, shortTitle(it.Task.Title, 70), stillWaitingWords(it)))
		}
		if n := len(repeating) - top; n > 0 {
			body = append(body, fmt.Sprintf("…and %d more", n))
		}
	}
	if len(parked) > 0 {
		body = append(body, fmt.Sprintf("(%d parked / dormant)", len(parked)))
	}
	if changes, _ := d.humanChanges(top, false); len(changes) > 0 {
		body = append(body, "", "Changed:")
		body = append(body, changes...)
	}
	if len(d.HeldChanges) > 0 {
		body = append(body, fmt.Sprintf("(%d %s from an interrupted delivery held unconfirmed: quartermaster outbox held)",
			len(d.HeldChanges), plural(len(d.HeldChanges), "change")))
	}
	return title, strings.Join(body, "\n")
}

// worthNotifying is whether a digest should interrupt. Something waiting on
// the operator always should, and so should any outcome, failure or step
// an agent decided on its own. Quartermaster's own bookkeeping on its own
// shouldn't: a dispatch and a review request are the machinery working,
// and the digest file still records them. A digest with nothing to report
// isn't sent at all, which the delivery model already supported.
func (d Digest) worthNotifying() bool {
	// A backup exception interrupts once, when it appears or changes.
	// It then stays at the top of every digest until a run fixes it,
	// which is loud enough without an hourly repeat of the same line.
	if d.backupWarningChanged {
		return true
	}
	if active, _, _, _ := d.needsYouSplit(); len(active) > 0 {
		return true
	}
	// Held deliveries don't trigger one on their own: they stay held until
	// someone reconciles them, and an hourly reminder of the same held
	// line is exactly the noise this trims. The file lists them every run.
	for _, c := range d.ChangeItems {
		if !c.Routine {
			return true
		}
	}
	return false
}
