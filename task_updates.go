package main

import (
	"cmp"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed web/inbox/task_updates.js
var taskUpdatesJS string

//go:embed web/inbox/task_updates.css
var taskUpdatesCSS string

const taskUpdateLaneLimit = 12

type taskUpdate struct {
	ID     string    `json:"id"`
	Task   string    `json:"task"`
	Change string    `json:"change"`
	Urgent bool      `json:"urgent,omitempty"`
	At     time.Time `json:"at"`
}

type taskUpdatesView struct {
	Version int          `json:"version"`
	Scope   string       `json:"scope"`
	Desktop string       `json:"desktop"`
	Updates []taskUpdate `json:"updates"`
	Limited bool         `json:"limited,omitempty"`
	Partial bool         `json:"partial,omitempty"`
}

// Only typed changes get UI copy. No automatic notes, turns, titles, question
// text, evidence URLs or prompt contents are inputs to the rendered summary.
var taskUpdateFeedLabels = map[string]string{
	"needs_me": "Decision requested", "blocked": "Task blocked", "worker_blocked": "Worker waiting for approval",
	"pr_green": "Checks passed", "pr_ready": "PR ready to merge", "pr_merged": "PR merged",
}
var taskUpdatePhases = map[string]string{
	"pr_opened": "PR opened", "merged": "Merge reported", "applied": "Change applied", "verified": "Verification reported",
	"implemented": "Implementation reported", "tested": "Testing reported", "deployed": "Deployment reported", "progress": "Progress reported",
}

func updateFingerprint(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:12])
}

// Pure read projection: Desk's existing task membership, bounded milestone
// summaries and closed_at facts, plus the existing sequenced notification ring.
// No separate event store, status inference from updated_at, or detail reads.
func projectTaskUpdates(base *cachedInboxBase, feed notifyFeedFile, now time.Time) taskUpdatesView {
	v := taskUpdatesView{Version: 1, Updates: []taskUpdate{}, Partial: len(base.snap.Warnings) > 0}
	visible := map[string]string{}
	workerBlocked := map[string]bool{}
	seen := map[string]bool{}
	cut := now.Add(-24 * time.Hour)
	add := func(u taskUpdate) {
		if !u.At.After(cut) || u.At.After(now) || seen[u.ID] {
			return
		}
		seen[u.ID] = true
		u.At = u.At.UTC()
		v.Updates = append(v.Updates, u)
	}
	for _, b := range base.activity.beads {
		if !isValidDeskTaskID(b.ID) || strings.HasSuffix(b.ID, ".json") {
			continue
		}
		visible[b.ID] = b.Status
		if b.Status == StatusClosed && !b.ClosedAt.IsZero() {
			add(taskUpdate{ID: updateFingerprint("close", b.ID, b.ClosedAt.UTC().Format(time.RFC3339Nano)), Task: b.ID, Change: "Task completed", At: b.ClosedAt})
		}
	}
	for _, row := range base.snap.Fleet {
		if _, ok := visible[row.Bead]; !ok {
			continue
		}
		workerBlocked[row.Bead] = row.AgentStatus == "blocked"
		for _, m := range row.Milestones {
			label := taskUpdatePhases[m.Phase]
			if label == "" {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, m.At)
			if err != nil {
				continue
			}
			if m.Status == "warn" || m.Status == "blocked" {
				label += " (" + m.Status + ")"
			}
			add(taskUpdate{ID: updateFingerprint("milestone", row.Bead, m.At, m.Phase, m.Status, m.Summary), Task: row.Bead, Change: label, At: at})
		}
	}
	// Only the most recent still-current urgent episode per task belongs in the
	// attention bucket. Re-observations and answered/closed tasks aren't to-dos.
	urgentSeen := map[string]bool{}
	for i := len(feed.Events) - 1; i >= 0; i-- {
		e := feed.Events[i]
		if taskUpdateFeedLabels[e.Event] == "" || e.Seq == 0 {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, e.At)
		if err != nil || !at.After(cut) || at.After(now) {
			continue
		}
		for _, item := range e.Items {
			status, ok := visible[item.Bead]
			label := taskUpdateFeedLabels[item.Reason]
			if !ok || label == "" {
				continue
			}
			urgent := true
			switch item.Reason {
			case "needs_me":
				if status != StatusNeedsMe {
					continue
				}
			case "blocked":
				if status != StatusBlocked {
					continue
				}
			case "worker_blocked":
				if status == StatusClosed || !workerBlocked[item.Bead] {
					continue
				}
			default:
				urgent = false
			}
			if urgent && urgentSeen[item.Bead] {
				continue
			}
			if urgent {
				urgentSeen[item.Bead] = true
			}
			seq := strconv.FormatUint(e.Seq, 10)
			add(taskUpdate{ID: updateFingerprint("feed", seq, e.At, item.Bead, item.Reason), Task: item.Bead, Change: label, At: at, Urgent: urgent})
		}
	}
	slices.SortFunc(v.Updates, func(a, b taskUpdate) int {
		if c := b.At.Compare(a.At); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	counts := map[bool]int{}
	v.Updates = slices.DeleteFunc(v.Updates, func(u taskUpdate) bool {
		counts[u.Urgent]++
		if counts[u.Urgent] > taskUpdateLaneLimit {
			v.Limited = true
			return true
		}
		return false
	})
	return v
}

// Called only after the normal /desk.json authentication, method check and
// visible snapshot build. Read markers in browser storage are per installation
// and viewer; never put their identifiers or task content in storage keys.
func (s *tapServer) writeTaskUpdates(w http.ResponseWriter, r *http.Request, ident tapIdentity, base *cachedInboxBase) {
	feed, err := taskUpdatesFeed(r.Context(), base)
	view := projectTaskUpdates(base, feed, s.now())
	view.Partial = view.Partial || err != nil
	mac := hmac.New(sha256.New, s.secret)
	fmt.Fprintf(mac, "desk-task-updates-v1\x00%s\x00%s\x00%s", ident.Device, ident.User, ident.PasskeyID)
	view.Scope = hex.EncodeToString(mac.Sum(nil)[:16])
	view.Desktop = privateDesktopStatus(s.fullCfg.Notify)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", tapReferrerPolicy)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(view)
	}
}
