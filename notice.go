package main

import (
	"fmt"
	"slices"
	"strings"
)

// What a notification says, in one place for the desktop card and the
// browser card.
//
// The ticker already decides when something is new: episodes, milestone
// keys, decision batches and the cooldown all live upstream, and neither
// route re-decides any of it. This file only answers how hard a batch may
// push and what words it uses. Three levels, in plain words:
//
//   - needs you: work cannot move until the operator acts. The card waits
//     until they dismiss it, because someone in another app won't see a
//     card that expires in seconds.
//   - a problem: work stopped or is blocked, but nobody is being asked a
//     question yet. An ordinary card.
//   - done: something finished. A quiet card, unless a PR is ready to
//     merge and may be waiting on a person.
//
// Routine progress isn't here at all. A fleet that pings for every worker
// event gets muted within a day, and the digest and the desk already carry
// the rest.

type noticeItem struct {
	Task    string
	Reason  string
	Summary string // sanitized upstream; empty means generic wording
	PR      string
	Stop    string // the stop line a question crosses, in words
}

func noticeNeedsYou(reason string) bool {
	return reason == "needs_me" || reason == "worker_blocked"
}

func noticeProblem(reason string) bool {
	return reason == "blocked" || reason == desktopReasonDelegationStalled || reason == desktopReasonQuotaPark || reason == desktopReasonModelAuth
}

// noticeNotifiable is what may interrupt a person at all. Checks going
// green isn't in it by default (see DesktopConfig.PRGreen); a desktop
// batch only holds green when the operator turned it back on, and the
// browser route asks this with that same setting.
func noticeNotifiable(reason string, cfg DesktopConfig) bool {
	// Individual kinds govern both routes. The [desktop] master switch
	// doesn't: turning the local daemon off shouldn't silence a browser
	// tab the operator explicitly opted in.
	switch reason {
	case "needs_me", "worker_blocked":
		return desktopBool(cfg.NeedsMe, true)
	case "blocked":
		return desktopBool(cfg.Blocked, true)
	case "pr_merged":
		return desktopBool(cfg.PRMerged, true)
	case "pr_ready":
		return desktopBool(cfg.PRReady, true)
	case notifyReasonTaskDone:
		return desktopBool(cfg.TaskDone, true)
	case desktopReasonQuotaPark, desktopReasonModelAuth:
		return desktopBool(cfg.Quota, true)
	case desktopReasonDelegationStalled, decisionBatchEvent:
		return true
	case "pr_green":
		return desktopBool(cfg.PRGreen, false)
	default:
		return false
	}
}

// dedupeNoticeItems collapses the repeats one piece of work produces.
// Several tasks routinely point at one PR, and each of them records its
// own merge, so the same PR merging twice in one card was ordinary. A
// batch that also holds that PR's earlier green or ready line keeps only
// the furthest state, and a task that closed after its merge was
// announced doesn't announce itself again.
func dedupeNoticeItems(items []noticeItem) []noticeItem {
	mergedPRs, mergedTasks := map[string]bool{}, map[string]bool{}
	for _, it := range items {
		if it.Reason == "pr_merged" {
			if it.PR != "" {
				mergedPRs[it.PR] = true
			}
			mergedTasks[it.Task] = true
		}
	}
	seen := map[string]bool{}
	var out []noticeItem
	for _, it := range items {
		if it.PR != "" && mergedPRs[it.PR] && (it.Reason == "pr_green" || it.Reason == "pr_ready") {
			continue
		}
		if it.Reason == notifyReasonTaskDone && mergedTasks[it.Task] {
			continue
		}
		key := it.Reason + "\x00" + it.Task
		if it.PR != "" {
			key = it.Reason + "\x00pr\x00" + it.PR
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, it)
	}
	return out
}

func sortNoticeItems(items []noticeItem) []noticeItem {
	out := slices.Clone(items)
	slices.SortStableFunc(out, func(a, b noticeItem) int {
		if pa, pb := desktopReasonPriority(a.Reason), desktopReasonPriority(b.Reason); pa != pb {
			return pa - pb
		}
		return strings.Compare(a.Task, b.Task)
	})
	return out
}

// noticeLine is one item in plain words. A blocked worker's command and a
// transcript never appear here: those items arrive with no summary, and
// this keeps them generic. A question's one-line summary appears only
// when the operator left needs_me_summary on, because a notification can
// land on a lock screen.
func noticeLine(it noticeItem, cfg DesktopConfig) string {
	summary := strings.TrimSpace(it.Summary)
	// PR summaries are stored as "<task>: <repo>#N merged -- <title>".
	// The PR names the work better than an internal task id does.
	if it.PR != "" {
		summary = strings.TrimPrefix(summary, it.Task+": ")
	}
	switch it.Reason {
	case "needs_me":
		if !cfg.includeNeedsMeSummary() {
			// The stop line's category is detail too, on a lock screen.
			return "A task is waiting on your decision"
		}
		if summary == "" {
			if it.Stop != "" {
				return "Needs you: " + it.Stop
			}
			return "A task is waiting on your decision"
		}
		if it.Stop != "" {
			return fmt.Sprintf("Needs you (%s): %s", it.Stop, summary)
		}
		return summary
	case "worker_blocked":
		return "A worker is waiting for approval"
	case "blocked":
		return "A task is blocked"
	case desktopReasonQuotaPark, desktopReasonModelAuth:
		if summary != "" {
			return summary
		}
		return "Work is waiting for a model"
	case desktopReasonDelegationStalled:
		if summary != "" {
			return summary
		}
		return "Work stopped and was parked"
	case notifyReasonTaskDone:
		if summary != "" {
			return "Done: " + strings.TrimPrefix(summary, it.Task+": ")
		}
		return "A task finished"
	default:
		return summary
	}
}

func noticeTitle(items []noticeItem) string {
	if len(items) == 1 {
		switch items[0].Reason {
		case "needs_me", "worker_blocked":
			return "Quartermaster needs you"
		case "blocked":
			return "Quartermaster: work is blocked"
		case desktopReasonDelegationStalled:
			return "Quartermaster: work stopped"
		case "pr_merged":
			return "Quartermaster: PR merged"
		case "pr_ready":
			return "Quartermaster: PR ready to merge"
		case "pr_green":
			return "Quartermaster: PR green, awaiting review"
		case notifyReasonTaskDone:
			return "Quartermaster: done"
		}
	}
	needs, problems := 0, 0
	for _, it := range items {
		switch {
		case noticeNeedsYou(it.Reason):
			needs++
		case noticeProblem(it.Reason):
			problems++
		}
	}
	switch {
	case needs == len(items):
		return fmt.Sprintf("Quartermaster needs you (%d)", needs)
	case needs > 0:
		return fmt.Sprintf("Quartermaster needs you, and %d more %s", len(items)-needs, plural(len(items)-needs, "update"))
	case problems > 0 && problems == len(items):
		return fmt.Sprintf("Quartermaster: %d %s stopped", problems, plural(problems, "thing"))
	case problems > 0:
		return fmt.Sprintf("Quartermaster: %d updates, %d stopped", len(items), problems)
	default:
		return fmt.Sprintf("Quartermaster: %d things done", len(items))
	}
}

// formatNotice turns one coalesced batch into one card. An empty batch
// returns false rather than a card that says nothing happened.
func formatNotice(items []noticeItem, cfg DesktopConfig) (desktopNotification, bool) {
	items = sortNoticeItems(dedupeNoticeItems(items))
	if len(items) == 0 {
		return desktopNotification{}, false
	}
	n := desktopNotification{Title: noticeTitle(items), Urgency: "low"}
	var lines []string
	for _, it := range items {
		switch {
		case noticeNeedsYou(it.Reason):
			n.Urgency, n.Sticky = "critical", true
		case noticeProblem(it.Reason) || it.Reason == "pr_ready":
			if n.Urgency == "low" {
				n.Urgency = "normal"
			}
		}
		if line := noticeLine(it, cfg); line != "" && !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	if len(lines) > desktopMaxBodyLines {
		omitted := len(lines) - desktopMaxBodyLines
		lines = append(lines[:desktopMaxBodyLines], fmt.Sprintf("+%d more in the desk", omitted))
	}
	n.Body = strings.Join(lines, "\n")
	for _, it := range items {
		if noticeNeedsYou(it.Reason) && it.Task != "" {
			n.Task = it.Task
			break
		}
	}
	if n.Task == "" && len(items) == 1 {
		n.Task = items[0].Task
	}
	return n, true
}
