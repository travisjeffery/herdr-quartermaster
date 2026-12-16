package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// activity_web.go serves the Desk's read-only Sessions panel: a JSON
// snapshot of every harness session's state (GET /desk/activity/sessions)
// and a Server-Sent Events stream that pushes a fresh snapshot when the
// feed changes (GET /desk/activity/sessions/stream), woken by the
// activity_events insert notification under Postgres and by a short poll
// otherwise. Both sit behind the same desk authentication as every other
// /desk API, and the stream re-checks it on every wake.

//go:embed web/inbox/activity_sessions.js
var activitySessionsJS string

//go:embed web/inbox/activity_sessions.css
var activitySessionsCSS string

// activitySessionsDoc is the JSON the panel reads.
type activitySessionsDoc struct {
	GeneratedAt time.Time         `json:"generated_at"`
	Live        bool              `json:"live"`
	Sessions    []ActivitySession `json:"sessions"`
	Error       string            `json:"error,omitempty"`
}

var (
	// activitySSEPoll is how often the stream re-reads without a live wakeup;
	// activitySSERefresh refreshes ages even when nothing changed.
	activitySSEPoll     = 3 * time.Second
	activitySSERefresh  = 30 * time.Second
	activitySSELifetime = 10 * time.Minute
	activitySSEKeep     = 25 * time.Second
)

func (s *tapServer) activitySessionsDoc(ctx context.Context, live bool) activitySessionsDoc {
	now := s.now().UTC()
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	doc := activitySessionsDoc{GeneratedAt: now, Live: live, Sessions: []ActivitySession{}}
	sessions, err := loadActivitySessions(rctx, now, activitySessionsWindow, activityStaleAfter)
	if err != nil {
		s.logf("tap: activity sessions: %v", err)
		doc.Error = "activity feed unavailable"
		return doc
	}
	if sessions != nil {
		doc.Sessions = sessions
	}
	return doc
}

func (s *tapServer) handleActivitySessions(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "activity sessions are read-only (GET only)")
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s.activitySessionsDoc(r.Context(), false)); err != nil {
		writeTapJSONError(w, http.StatusInternalServerError, "could not encode activity sessions")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *tapServer) handleActivitySessionsStream(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "activity sessions stream is read-only (GET only)")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.refuseJSON(w, http.StatusInternalServerError, "", "streaming is not supported")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), activitySSELifetime)
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, "retry: 5000\n\n")
	flusher.Flush()

	var last []byte
	lastSent := time.Time{}
	send := func(live bool) bool {
		doc := s.activitySessionsDoc(ctx, live)
		// Compare content, not the clock: ages tick every second.
		cmp := doc
		cmp.GeneratedAt = time.Time{}
		cmp.Sessions = make([]ActivitySession, len(doc.Sessions))
		for i, ss := range doc.Sessions {
			ss.AgeSeconds = 0
			cmp.Sessions[i] = ss
		}
		b, err := json.Marshal(cmp)
		if err != nil {
			return false
		}
		if bytes.Equal(b, last) && time.Since(lastSent) < activitySSERefresh {
			return true
		}
		out, err := json.Marshal(doc)
		if err != nil {
			return false
		}
		last, lastSent = b, time.Now()
		if _, err := fmt.Fprintf(w, "event: sessions\ndata: %s\n\n", out); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	wake, live := activityWake(ctx)
	if !send(live) {
		return
	}
	keep := time.NewTicker(activitySSEKeep)
	defer keep.Stop()
	poll := time.NewTicker(activitySSEPoll)
	defer poll.Stop()
	checked := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-keep.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
			continue
		case <-wake:
		case <-poll.C:
			// A live wakeup makes polling a slow refresh of ages only.
			if live && time.Since(checked) < activitySSERefresh {
				continue
			}
		}
		checked = time.Now()
		// Revocation ends the stream at once, with nothing more written.
		if _, _, ok := s.authenticateDesk(r); !ok {
			return
		}
		wake, live = activityWake(ctx)
		if !send(live) {
			return
		}
	}
}
