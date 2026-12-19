package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// GET /desk/stream: the one stream that tells the desk page something
// changed.
//
// It tails the sequenced event log (task.*, run.*, notify.* and decision.*
// kinds) from its high-water mark at connect and writes a small `change`
// frame for each burst. A frame is a hint to refetch, never data to render:
// it carries the log position, the kinds seen and the task IDs they were
// about, and nothing else. There is no cursor to resume from. A page that
// reconnects refetches its snapshot and tails from the new high-water mark,
// so a frame missed while disconnected costs nothing.
//
// Task changes reach the log through the task tables' own triggers on the
// Postgres store (migration 0012). On the file store the log holds no task.*
// events; the stream still carries what the log has, and the page keeps
// polling at its usual rate for the rest.
//
// Authentication and lifetime are the activity sessions stream's: desk auth
// at open, again before anything is written (so a revoked device or a locked
// session ends the stream with nothing more sent) and a bounded lifetime.
// A quiet stream sends a `ping` event, not a comment: the page cannot see
// comments, and it needs to tell a quiet stream from a dead connection.

var (
	deskStreamLifetime = 10 * time.Minute
	// deskStreamKeep is the longest the stream stays silent: a wait that
	// finds nothing ends in a ping.
	deskStreamKeep = 25 * time.Second
	// deskStreamFilePoll is how often a waiting stream re-reads the file
	// store's log, which has no cross-process wakeup. An append in this
	// process wakes the wait at once.
	deskStreamFilePoll = time.Second
	// deskStreamCoalesce is how long a first event waits for the rest of
	// its burst (a close is a status change, a note and a label) before
	// one frame goes out for all of them.
	deskStreamCoalesce = 250 * time.Millisecond
)

const (
	// deskStreamPage bounds one read of the log; deskStreamMaxPages bounds
	// how many reads one frame gathers.
	deskStreamPage     = 200
	deskStreamMaxPages = 5
	// A frame names at most this many kinds and tasks; More says a list
	// was cut.
	deskStreamMaxKinds = 16
	deskStreamMaxTasks = 64
)

// deskStreamKinds are the event kinds that can change what the desk shows.
var deskStreamKinds = []string{"task.*", "run.*", "notify.*", "decision.*"}

// deskChangeFrame is the data of one `change` frame: identifiers only.
type deskChangeFrame struct {
	// Seq is the log position the frame covers up to.
	Seq   int64    `json:"seq"`
	Kinds []string `json:"kinds"`
	Tasks []string `json:"tasks"`
	// More is set when the frame stands for more than it lists: a list was
	// cut, the burst was larger than one frame gathers, or the log was
	// replaced under the stream. The page then refreshes everything.
	More bool `json:"more,omitempty"`
}

func (f *deskChangeFrame) add(events []qmpEvent) {
	for _, ev := range events {
		if !slices.Contains(f.Kinds, ev.Kind) {
			if len(f.Kinds) < deskStreamMaxKinds {
				f.Kinds = append(f.Kinds, ev.Kind)
			} else {
				f.More = true
			}
		}
		id := ev.Subject.Task
		if id == "" || !isValidDeskTaskID(id) || slices.Contains(f.Tasks, id) {
			continue
		}
		if len(f.Tasks) < deskStreamMaxTasks {
			f.Tasks = append(f.Tasks, id)
		} else {
			f.More = true
		}
	}
}

func (s *tapServer) handleDeskStream(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "the desk stream is read-only (GET only)")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.refuseJSON(w, http.StatusInternalServerError, "", "streaming is not supported")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), deskStreamLifetime)
	defer cancel()

	// The high-water mark before the headers go out: a page that fetches its
	// snapshot once the stream is open has seen everything up to here.
	var since int64
	bounds, err := readEventLogBounds()
	if err != nil {
		s.logf("tap: desk stream: read event log: %v", err)
		s.refuseJSON(w, http.StatusServiceUnavailable, "", "the event log is unavailable")
		return
	}
	since = bounds.LatestSeq
	// The page refetches its snapshot when the stream opens. What it gets
	// must not predate the position the stream starts from.
	s.invalidateInboxCache()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, "retry: 5000\n\n")
	flusher.Flush()

	filter := EventFilter{Kinds: deskStreamKinds}
	for {
		resp, err := deskStreamWait(ctx, EventPollRequest{Since: since, Filter: filter, Limit: deskStreamPage}, deskStreamKeep)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// The log could not be read (the store is restarting): end the
			// stream. The page falls back to polling and reconnects.
			s.logf("tap: desk stream: %v", err)
			return
		}
		frame := deskChangeFrame{Kinds: []string{}, Tasks: []string{}}
		frame.add(resp.Events)
		changed := len(resp.Events) > 0
		if resp.Truncated {
			// The stream's position is past the end of the log: the log was
			// replaced (a restore). Everything may have changed.
			since, changed, frame.More = resp.LatestSeq, true, true
		} else if resp.NextSince > since {
			since = resp.NextSince
		}
		if changed {
			// Let the rest of the burst land, then gather it.
			select {
			case <-ctx.Done():
				return
			case <-time.After(deskStreamCoalesce):
			}
			more := resp.HasMore
			for page := 1; page < deskStreamMaxPages; page++ {
				next, perr := pollEventLog(EventPollRequest{Since: since, Filter: filter, Limit: deskStreamPage})
				if perr != nil {
					s.logf("tap: desk stream: %v", perr)
					return
				}
				frame.add(next.Events)
				if next.NextSince > since {
					since = next.NextSince
				}
				if more = next.HasMore; !more {
					break
				}
			}
			if more {
				// More than one frame gathers: the next wait picks the rest
				// up at once, and this frame says it is not the whole story.
				frame.More = true
			}
		}
		// Revocation ends the stream at once, with nothing more written.
		if _, _, ok := s.authenticateDesk(r); !ok {
			return
		}
		if !changed {
			if _, err := fmt.Fprint(w, "event: ping\ndata: {}\n\n"); err != nil {
				return
			}
			flusher.Flush()
			continue
		}
		frame.Seq = since
		out, err := json.Marshal(frame)
		if err != nil {
			return
		}
		// Before the frame, not after: the page refetches on the frame, and
		// the snapshot cache it would hit was built before this change.
		s.invalidateInboxCache()
		if _, err := fmt.Fprintf(w, "event: change\ndata: %s\n\n", out); err != nil {
			return
		}
		flusher.Flush()
	}
}

// deskStreamWait returns the events after req.Since once there are any, or an
// empty response when timeout passes with none. On the Postgres store it is
// the log's own LISTEN-driven wait. On the file store that wait re-reads the
// whole log every few milliseconds, which is fine for a short CLI wait and
// not for a stream that lives for minutes, so this one sleeps on the
// in-process wakeup and re-reads only once a second otherwise.
func deskStreamWait(ctx context.Context, req EventPollRequest, timeout time.Duration) (EventPollResponse, error) {
	if _, ok, err := openRuntimePG(ctx); err != nil {
		return EventPollResponse{}, err
	} else if ok {
		resp, _, err := waitEventLog(ctx, req, timeout, nil)
		return resp, err
	}
	deadline := time.Now().Add(timeout)
	dir := eventsDir()
	for {
		// Subscribe before reading, so an append between the two is seen.
		wake := eventLogWakeChan(dir)
		resp, err := pollEventLog(req)
		if err != nil || len(resp.Events) > 0 || resp.Truncated {
			return resp, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return resp, nil
		}
		timer := time.NewTimer(min(remaining, deskStreamFilePoll))
		select {
		case <-ctx.Done():
			timer.Stop()
			return resp, nil
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// ---------------------------------------------------------------------------
// Retention of task.* events.

const (
	// taskEventRetention is how long task.* events stay in the log. They are
	// a window onto recent change for whoever is watching; the task tables
	// are the record.
	taskEventRetention = 30 * 24 * time.Hour
	taskEventPruneEach = time.Hour
)

func init() {
	registerTickHook(tickHook{Name: "events.prune-task", Run: taskEventPruneTickHook})
}

// taskEventLastPrune is when the tick hook last pruned (unix nanoseconds).
var taskEventLastPrune atomic.Int64

// taskEventPruneTickHook drops task.* events past retention at most once an
// hour, on the Postgres store only: the file store's log holds none and has
// its own bounded retention. floor_seq does not move, so no cursor expires.
func taskEventPruneTickHook(t Ticker, p tickPass) error {
	last := taskEventLastPrune.Load()
	if last != 0 && p.Now.Sub(time.Unix(0, last)) < taskEventPruneEach {
		return nil
	}
	if !taskEventLastPrune.CompareAndSwap(last, p.Now.UnixNano()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	n, err := pruneTaskEvents(ctx, p.Now.Add(-taskEventRetention))
	if err != nil {
		return fmt.Errorf("prune task events: %w", err)
	}
	if n > 0 && t.log != nil {
		t.log.Printf("events: pruned %d task event(s) older than %s", n, taskEventRetention)
	}
	return nil
}

// pruneTaskEvents deletes task.* events created before cutoff and returns how
// many went. It is a no-op without a local Postgres runtime.
func pruneTaskEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	rt, ok, err := openRuntimePG(ctx)
	if err != nil {
		return 0, err
	}
	if !ok || rt.remote {
		return 0, nil
	}
	var n int64
	if err := rt.appDB.Pool().QueryRow(ctx, `SELECT qm_core.prune_task_events($1)`, cutoff.UTC()).Scan(&n); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42883" {
			// The store predates migration 0012: nothing to prune yet.
			return 0, fmt.Errorf("the store has no task event log yet; run `%s store migrate`", toolName)
		}
		return 0, err
	}
	return n, nil
}
