package main

import (
	"context"
	"sync"
	"testing"
	"time"
)

// Exercise ticker dispatch (non-nil wait group) rather than the synchronous
// diagnostic path. Each pass reloads the durable state from scratch.
func TestTaskUpdatesBusyDispatch(t *testing.T) {
	for _, tc := range []struct {
		name              string
		resolve, postgres bool
	}{
		{name: "retry"}, {name: "resolved", resolve: true}, {name: "postgres", postgres: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, _ := setupNotifyTestEnv(t)
			id := "demo-review"
			if tc.postgres {
				e := newAuthorityWitnessTestEnv(t)
				cfg = e.cfg
				id = e.create(t, "Synthetic blocker")
			}
			cfg.Notify = NotifyConfig{PrivateDesktop: true}
			cfg.Desktop.Enabled = boolPtr(false)
			prev, sem := defaultPlatform, notifySem
			t.Cleanup(func() { defaultPlatform, notifySem = prev, sem })
			calls := 0
			defaultPlatform = platformEnv{goos: "linux", lookPath: func(string) (string, error) { return "fixture", nil }, runNotify: func(context.Context, string, ...string) desktopResult {
				calls++
				if got := privateDesktopStatus(cfg.Notify); got != "unconfirmed" {
					t.Errorf("during attempt: %s", got)
				}
				return desktopResult{State: "submitted"}
			}}
			notifySem = make(chan struct{}, notifyMaxConcurrent)
			for range cap(notifySem) {
				notifySem <- struct{}{}
			}
			now := time.Now().UTC()
			threads := []Thread{{Bead: Bead{ID: id, Status: StatusNeedsMe, Notes: "QUESTION: synthetic private text"}}}
			tick := func() notifySinkState {
				t.Helper()
				var wg sync.WaitGroup
				err := reconcileNotifyWith(context.Background(), cfg, notifyEnv{}, threads, nil, now, &wg)
				wg.Wait()
				if err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Minute)
				st, err := loadNotifyStatus()
				if err != nil {
					t.Fatal(err)
				}
				return st.Sinks[privateDesktopSinkName]
			}
			for range 2 {
				ss := tick()
				if len(ss.PendingItems) != 1 || ss.PendingItems[0].Summary != "" || !ss.LastAttemptAt.IsZero() || ss.TotalFailed != 0 || calls != 0 || privateDesktopStatus(cfg.Notify) != "queued" {
					t.Fatalf("capacity loss: %+v, calls=%d", ss, calls)
				}
			}
			// An unrelated inbox runner must not dispatch the pending alert.
			if err := dispatchNotifyInboxRunner(context.Background(), cfg, notifyEnv{}, "synthetic", "synthetic", NotifyRunnerInfo{Acked: 1}, now); err != nil {
				t.Fatal(err)
			}
			if calls != 0 {
				t.Fatal("runner drained ticker queue")
			}
			notifySem = make(chan struct{}, notifyMaxConcurrent) // process restart
			want := 1
			if tc.resolve {
				threads[0].Bead.Status = StatusInProgress
				want = 0
			}
			for range 2 {
				ss := tick()
				if calls != want || ss.TotalSent != want || len(ss.PendingItems) != 0 || len(notifySem) != 0 {
					t.Fatalf("restart: calls=%d, slots=%d, receipt=%+v", calls, len(notifySem), ss)
				}
			}
		})
	}
}

func TestTaskUpdatesInterruptedAttempt(t *testing.T) {
	cfg, _, _ := setupNotifyTestEnv(t)
	cfg.Notify = NotifyConfig{PrivateDesktop: true}
	cfg.Desktop.Enabled = boolPtr(false)
	previous := time.Now().UTC().Add(-time.Hour)
	if err := recordNotifyOutcome(privateDesktopSinkName, previous, previous, notifyDeliveryResult{State: "submitted"}); err != nil {
		t.Fatal(err)
	}
	if privateDesktopStatus(cfg.Notify) != "submitted" {
		t.Fatal("missing initial success")
	}
	// Save intent, then simulate loss of the process before the result.
	now := previous.Add(time.Minute)
	id := "demo-review"
	if err := withNotifyLock(func() error {
		st, err := loadNotifyStatus()
		if err != nil {
			return err
		}
		st.Episodes[id] = notifyEpisode{Active: true, Reason: "blocked", Bead: id, Detected: now}
		ss := st.Sinks[privateDesktopSinkName]
		ss.PendingItems = []notifyPendingItem{{Key: privatePendingPrefix + "episode:demo-review:blocked", Bead: id, Reason: "blocked", At: now}}
		st.Sinks[privateDesktopSinkName] = ss
		jobs, err := stageDueNotifyJobs(&st, configuredNotifySinks(cfg), now, false)
		if err == nil && len(jobs) != 1 {
			t.Errorf("staged jobs: %d", len(jobs))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	prev := defaultPlatform
	t.Cleanup(func() { defaultPlatform = prev })
	defaultPlatform = platformEnv{goos: "linux", lookPath: func(string) (string, error) { t.Error("ambiguous intent was replayed"); return "", context.Canceled }}
	if err := reconcileNotifyWith(context.Background(), cfg, notifyEnv{}, []Thread{{Bead: Bead{ID: id, Status: StatusBlocked}}}, nil, now.Add(time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	st, err := loadNotifyStatus()
	if err != nil {
		t.Fatal(err)
	}
	ss := st.Sinks[privateDesktopSinkName]
	if ss.LastState != "attempting" || !ss.LastAttemptAt.Equal(now) || !ss.LastSuccessAt.Equal(previous) || len(ss.PendingItems) > 0 || privateDesktopStatus(cfg.Notify) != "unconfirmed" {
		t.Fatalf("stale success after interruption: %+v", ss)
	}
}

func TestTaskUpdatesPrivateQueueOwnership(t *testing.T) {
	ss := notifySinkState{PendingItems: []notifyPendingItem{{Key: privatePendingPrefix + "episode:demo:blocked"}, {Key: "ordinary"}}}
	filterPrivatePending(&ss, notifySink{Name: privateDesktopSinkName, Type: "webhook"}, nil)
	if len(ss.PendingItems) != 1 || ss.PendingItems[0].Key != "ordinary" {
		t.Fatal("reused sink inherited a private notice")
	}

	// The private sink keeps only notices for the episode that is still active.
	detected := time.Now().UTC().Truncate(time.Second)
	episodes := map[string]notifyEpisode{
		"current":    {Active: true, Reason: "blocked", Detected: detected},
		"superseded": {Active: true, Reason: "blocked", Detected: detected.Add(time.Minute)},
		"reason":     {Active: true, Reason: "needs_me", Detected: detected},
		"resolved":   {Active: false, Reason: "blocked", Detected: detected},
	}
	ss = notifySinkState{PendingRunner: []notifyPendingRunner{{Title: "runner"}}}
	for _, bead := range []string{"current", "superseded", "reason", "resolved", "missing"} {
		ss.PendingItems = append(ss.PendingItems, notifyPendingItem{Key: privatePendingPrefix + "episode:" + bead + ":blocked", Bead: bead, Reason: "blocked", At: detected})
	}
	ss.PendingItems = append(ss.PendingItems, notifyPendingItem{Key: "episode:current:blocked", Bead: "current", Reason: "blocked", At: detected})
	filterPrivatePending(&ss, privateDesktopSink(), episodes)
	if len(ss.PendingRunner) != 0 || len(ss.PendingItems) != 1 || ss.PendingItems[0].Bead != "current" || ss.PendingItems[0].Key != privatePendingPrefix+"episode:current:blocked" {
		t.Fatalf("private queue: %+v", ss)
	}
}

func TestTaskUpdatesSaveFailureReleasesCapacity(t *testing.T) {
	setupNotifyTestEnv(t)
	// An invalid year deterministically fails encoding without a real adapter.
	st, err := loadNotifyStatus()
	if err != nil {
		t.Fatal(err)
	}
	sink := notifySink{Name: "fixture", Type: "command"}
	st.Sinks[sink.Name] = notifySinkState{PendingItems: []notifyPendingItem{{Key: "ordinary"}}}
	before := len(notifySem)
	jobs, err := stageDueNotifyJobs(&st, []notifySink{sink}, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), true)
	if err == nil || len(jobs) != 0 || len(notifySem) != before {
		t.Fatalf("save failure: jobs=%d slots=%d err=%v", len(jobs), len(notifySem), err)
	}
}

func TestTaskUpdatesMilestoneOutcomes(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		outcome, status, agent, want, later string
		urgent                              bool
	}{
		{"blocked", StatusInProgress, "", "Apply: blocker reported; current block not confirmed", "", false},
		{"blocked", StatusBlocked, "", "Apply: blocker reported; task or worker currently blocked", "", true},
		{"blocked", StatusInProgress, "blocked", "Apply: blocker reported; task or worker currently blocked", "", true},
		{"blocked", StatusBlocked, "", "Apply: earlier blocker reported", "ok", false},
		// A repeated blocker supersedes the earlier report; only one is current.
		{"blocked", StatusBlocked, "", "Apply: earlier blocker reported", "blocked", false},
		{"blocked", StatusClosed, "", "Apply: earlier blocker reported", "", false},
		{"warn", StatusInProgress, "", "Apply: warning reported", "", false},
		{"info", StatusInProgress, "", "Apply: update reported", "", false},
		{"ok", StatusInProgress, "", "Change applied", "", false},
	} {
		b := &cachedInboxBase{}
		b.activity.beads = []Bead{{ID: "demo", Status: tc.status}}
		ms := []inboxRowMilestone{{At: now.Add(-time.Minute).Format(time.RFC3339Nano), Phase: "applied", Status: tc.outcome}}
		if tc.later != "" {
			ms = append(ms, inboxRowMilestone{At: now.Format(time.RFC3339Nano), Phase: "applied", Status: tc.later})
		}
		b.snap.Fleet = []inboxFleetThread{{Bead: "demo", AgentStatus: tc.agent, Milestones: ms}}
		v := projectTaskUpdates(b, notifyFeedFile{}, now)
		if len(v.Updates) != len(ms) {
			t.Fatalf("missing milestone: %+v", v)
		}
		if u := v.Updates[len(ms)-1]; u.Change != tc.want || u.Urgent != tc.urgent {
			t.Errorf("case %+v got %+v", tc, u)
		}
	}
}
