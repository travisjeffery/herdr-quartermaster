package main

import (
	"context"
	"time"
)

// This sink participates in ordinary ticker episode detection, batching and
// receipts. It never receives a destination, invokes a shell, or falls back to
// another sink. In particular, never pass the envelope to a lock screen.
const privateDesktopType = "private_desktop"
const privateDesktopSinkName = "desk-private-attention"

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

// Do not disclose any other configured destination, errors, titles or counts.
func privateDesktopStatus(cfg NotifyConfig) string {
	if !cfg.PrivateDesktop || !cfg.enabled() {
		return "off"
	}
	st, err := loadNotifyStatus()
	if err != nil {
		return "unconfirmed"
	}
	switch st.Sinks[privateDesktopSinkName].LastState {
	case "submitted":
		return "submitted"
	case "failed", "timeout", "unknown", "skipped_busy":
		return "unconfirmed"
	default:
		return "configured"
	}
}
