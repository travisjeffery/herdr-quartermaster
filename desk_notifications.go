package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Browser notifications for an open desk tab.
//
// GET /desk/notifications.json?since=<seq> turns everything the durable
// notification feed recorded after the page's cursor into at most one
// card, using the same words and the same coalescing as the desktop
// (notice.go). The page decides only whether to show it: a focused desk
// doesn't need a card about what is already on screen.
//
// This is deliberately not GET /events. That endpoint authenticates a
// tailnet device and refuses the host machine itself, which is exactly
// where a desktop browser sits, and it hands out the raw feed. Here the
// desk's own session is the credential, and the answer is one sanitized
// card plus a cursor.
//
// What it can't do is reach a closed tab. There is no service worker and
// no push service behind this, so nothing wakes a browser that isn't
// running the page; the desktop route and the digest cover that case, and
// docs/notifications.md says what real web push would take.

type deskNotificationCard struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	Urgent bool   `json:"urgent,omitempty"` // work can't move without the operator
	Task   string `json:"task,omitempty"`   // where a click should land, when one task is the point
}

type deskNotificationsView struct {
	Version      int                   `json:"version"`
	LatestSeq    uint64                `json:"latest_seq"`
	Quiet        bool                  `json:"quiet,omitempty"`
	Notification *deskNotificationCard `json:"notification,omitempty"`
}

// deskNotificationItems projects feed events into notice items. A decision
// batch becomes one needs-you line in the batch's own words, and an empty
// batch becomes nothing: on the desktop that card proves the machinery is
// alive, but a browser tab the operator left open doesn't need the proof.
func deskNotificationItems(events []NotifyFeedEvent, cfg DesktopConfig) []noticeItem {
	var out []noticeItem
	for _, ev := range events {
		if ev.Event == decisionBatchEvent {
			if strings.HasPrefix(ev.Body, "Nothing is waiting on you") {
				continue
			}
			out = append(out, noticeItem{Reason: "needs_me", Summary: ev.Body})
			continue
		}
		for _, it := range ev.Items {
			if !noticeNotifiable(it.Reason, cfg) {
				continue
			}
			// Blocked items keep generic wording on every route, whatever
			// a summary happens to hold.
			summary := it.Summary
			if it.Reason == "blocked" || it.Reason == "worker_blocked" {
				summary = ""
			}
			out = append(out, noticeItem{Task: it.Task, Reason: it.Reason, Summary: summary, PR: it.PR, Stop: it.Stop})
		}
	}
	return out
}

// deskNotificationsSince is the pure projection, so the cursor, quiet
// hours and coalescing rules are testable without a server. A baseline ask
// (no cursor at all) is a page asking where the feed stands, not a request
// to replay it: turning notifications on shouldn't announce last night. A
// cursor of zero is different, and real — it's what a page holds when it
// turned notifications on before anything had ever been recorded.
// Private desktop mode keeps its promise here too: the browser only gets
// the fixed attention wording for the events that mode covers, with no
// count, title, PR, question or task. Turning browser notifications on
// can't quietly undo a privacy setting made in config.
func deskNotificationsSince(feed notifyFeedFile, since uint64, baseline bool, cfg DesktopConfig, private bool, now time.Time) deskNotificationsView {
	v := deskNotificationsView{Version: 1, LatestSeq: feed.LatestSeq, Quiet: cfg.quietAt(now)}
	if baseline || since >= feed.LatestSeq {
		return v
	}
	var events []NotifyFeedEvent
	for _, ev := range feed.Events {
		if ev.Seq > since {
			events = append(events, ev)
		}
	}
	if private {
		for _, ev := range events {
			for _, it := range ev.Items {
				if it.Reason == "needs_me" || it.Reason == "worker_blocked" || it.Reason == "blocked" {
					v.Notification = &deskNotificationCard{Title: "Quartermaster Desk", Body: "Attention requested. Open your authenticated Desk to review.", Urgent: it.Reason != "blocked"}
					return v
				}
			}
			if ev.Event == decisionBatchEvent && !strings.HasPrefix(ev.Body, "Nothing is waiting on you") {
				v.Notification = &deskNotificationCard{Title: "Quartermaster Desk", Body: "Attention requested. Open your authenticated Desk to review.", Urgent: true}
				return v
			}
		}
		return v
	}
	items := dedupeNoticeItems(deskNotificationItems(events, cfg))
	n, ok := formatNotice(items, cfg)
	if !ok {
		return v
	}
	card := &deskNotificationCard{Title: n.Title, Body: n.Body, Urgent: n.Sticky}
	if isValidDeskTaskID(n.Task) {
		card.Task = n.Task
	}
	v.Notification = card
	return v
}

func (s *tapServer) handleDeskNotifications(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk notifications are read-only (GET only)")
		return
	}
	var since uint64
	_, hasSince := r.URL.Query()["since"]
	if raw := r.URL.Query().Get("since"); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeTapJSONError(w, http.StatusBadRequest, "since must be a notification sequence number")
			return
		}
		since = n
	}
	feed, err := loadNotifyFeed()
	if err != nil {
		s.logf("tap: load desk notifications: %v", err)
		writeTapJSONError(w, http.StatusInternalServerError, "could not read notifications")
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(deskNotificationsSince(feed, since, !hasSince, s.fullCfg.Desktop, s.fullCfg.Notify.PrivateDesktop, s.now())); err != nil {
		writeTapJSONError(w, http.StatusInternalServerError, "could not read notifications")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
