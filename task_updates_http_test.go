package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestTaskUpdatesSnapshotRechecksDeskAccess(t *testing.T) {
	inbox := &tapInboxEnv{deriveActiveFromNonClosed: true, nonClosed: func() ([]Bead, error) {
		return []Bead{{ID: "demo-choice", Status: StatusNeedsMe, Notes: "QUESTION: private prompt"}}, nil
	}, closed: func() ([]Bead, error) { return nil, nil }, agents: func() ([]Agent, error) { return nil, nil }, loadState: func() TickerState { return TickerState{} }}
	allowed := true
	s, clock := newDeskCacheTestServer(t, []string{"phone"}, inbox, func(string) (tapIdentity, error) {
		if allowed {
			return tapIdentity{Device: "phone"}, nil
		}
		return tapIdentity{Device: "other"}, nil
	})
	at := clock.Load().Add(-time.Minute).Format(time.RFC3339Nano)
	if err := appendNotifyFeedEvents([]NotifyEnvelope{{Event: "needs_me", At: at, Items: []NotifyItem{{Bead: "demo-choice", Reason: "needs_me", Summary: "private prompt"}, {Bead: "hidden-task", Reason: "needs_me"}}}}); err != nil {
		t.Fatal(err)
	}
	url := tapGuardName + "/desk.json?view=task-updates"
	get := func() (int, string) {
		r := doDeskReq(s, http.MethodGet, url, nil, nil, "100.64.1.10:50001")
		return r.Code, r.Body.String()
	}
	status, body := get()
	var view taskUpdatesView
	if err := json.Unmarshal([]byte(body), &view); err != nil || status != 200 || len(view.Updates) != 1 || view.Updates[0].Task != "demo-choice" || strings.Contains(body, "hidden-task") || strings.Contains(body, "private prompt") {
		t.Fatalf("incorrect authorized projection: status %d, %s", status, body)
	}
	if r := doDeskReq(s, http.MethodPost, url, nil, nil, "100.64.1.10:50001"); r.Code != 405 {
		t.Fatal("write method accepted", r.Code)
	}
	allowed = false
	if code, body := get(); code != 403 || strings.Contains(body, "demo-choice") || strings.Contains(body, view.Scope) {
		t.Fatalf("denied reconnect reused a projection: %d %s", code, body)
	}
}
