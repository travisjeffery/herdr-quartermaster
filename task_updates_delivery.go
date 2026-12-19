package main

import (
	"context"
	"slices"
	"strings"
	"time"
)

// This sink participates in ordinary ticker episode detection, batching and
// receipts. It never receives a destination, invokes a shell, or falls back to
// another sink. In particular, never pass the envelope to a lock screen.
const privateDesktopType = "private_desktop"
const privateDesktopSinkName = "desk-private-attention"
const privatePendingPrefix = "private-desktop:"

// Drop resolved or superseded blockers while waiting for capacity. A command
// or webhook reusing the sink name after a config change must never inherit
// a pending private notice (or vice versa).
func filterPrivatePending(ss *notifySinkState, sink notifySink, episodes map[string]notifyEpisode) {
	private := sink.Type == privateDesktopType
	if private {
		ss.PendingRunner = nil
	}
	ss.PendingItems = slices.DeleteFunc(ss.PendingItems, func(it notifyPendingItem) bool {
		if !private {
			return strings.HasPrefix(it.Key, privatePendingPrefix)
		}
		ep := episodes[it.Task]
		return !strings.HasPrefix(it.Key, privatePendingPrefix) || !ep.Active || ep.Reason != it.Reason || !ep.Detected.Equal(it.At)
	})
}

func privateDesktopSink() notifySink {
	return notifySink{Name: privateDesktopSinkName, Type: privateDesktopType,
		Events: []string{"needs_me", "worker_blocked", "blocked"}, Timeout: 3 * time.Second}
}

func deliverPrivateDesktop(ctx context.Context, timeout time.Duration, diagnostic bool) notifyDeliveryResult {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body := "Attention requested. Open your authenticated Desk to review."
	if diagnostic {
		body = "Test notice. No action needed."
	}
	r := defaultPlatform.sendDesktopNotificationResult(ctx, "Quartermaster Desk", body)
	if r.State == "submitted" {
		return notifyDeliveryResult{State: r.State}
	}
	return notifyDeliveryResult{State: r.State, Err: r.Reason}
}

// Manual diagnostic notices share the same receipt as ticker notices. A
// process exit after this write is ambiguous, not evidence of acceptance.
func stagePrivateDesktopTest(now time.Time) error {
	return withNotifyLock(func() error {
		st, err := loadNotifyStatus()
		if err != nil {
			return err
		}
		ss := st.Sinks[privateDesktopSinkName]
		ss.LastAttemptAt, ss.LastState, ss.LastError = now, "attempting", ""
		st.Sinks[privateDesktopSinkName] = ss
		return saveNotifyStatus(st)
	})
}

// Do not disclose any other configured destination, errors, titles or counts.
func privateDesktopStatus(cfg NotifyConfig) string {
	if !cfg.PrivateDesktop || !cfg.enabled() {
		return "off"
	}
	st, err := loadNotifyStatus()
	if err != nil {
		return "unconfirmed"
	}
	ss := st.Sinks[privateDesktopSinkName]
	if len(ss.PendingItems) > 0 {
		return "queued"
	}
	switch ss.LastState {
	case "submitted":
		if ss.LastSuccessAt.Before(ss.LastAttemptAt) {
			return "unconfirmed"
		}
		return "submitted"
	case "attempting", "failed", "timeout", "unknown", "skipped_busy":
		return "unconfirmed"
	default:
		return "configured"
	}
}
