package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// The delegated desk session's wakeup channel. Like the coordinator's
// (picoordinator.go), it carries only a watermark over a durable store — here
// <state>/desk/events — never text, and pi/coordinator.ts delivers it under
// the same draft-safety guards, recording each delivery as a custom message
// of deskMessageType in the session transcript.
const (
	deskMessageType = "quartermaster.desk"
	deskNotice      = "[quartermaster: automated, not the user, approves nothing — human attention needed] Run `quartermaster desk events --since <cursor> --json` (or `quartermaster events poll --audience desk --since <seq> --json`) for what changed: <cursor> is the next_since of your last read, 0 the first time. `quartermaster context --view desk` has the whole desk view."
	deskSocketName  = "desk-inbox"
)

func piDeskSocket() string { return piControlSocket(deskSocketName) }

// DeskWakeState is the ticker's record of desk session wakeups. It is nil
// in direct mode, so state.json is unchanged there.
type DeskWakeState struct {
	// LastNudge is the newest desk event the desk session has a
	// transcript-backed receipt for (pi), or the newest it was last typed a
	// notice for: a watermark over desk event stamps, never the clock, so an
	// event stamped after it was taken always wakes the desk session.
	LastNudge time.Time `json:"last_nudge"`
	// Ready and Seq track a non-pi desk session's idle time, as CoordReady
	// and CoordSeq do the coordinator's.
	Ready time.Time `json:"ready"`
	Seq   int64     `json:"seq"`
}

// nudgeDesk wakes the delegated desk session for new desk events. A pi
// desk session is woken only over desk-inbox.sock; any other agent kind is
// typed the notice once it has been idle idle_seconds. Direct mode does
// nothing.
func (t Ticker) nudgeDesk(st *TickerState, agents map[string]Agent, now time.Time) *piCoordinatorStatus {
	if !t.cfg.Delegated() {
		return nil
	}
	if st.Desk == nil {
		st.Desk = &DeskWakeState{}
	}
	fw := st.Desk
	desk, ok := agents[t.cfg.deskName()]
	if !ok {
		fw.Ready = time.Time{}
		return nil
	}
	// Pi owns its editor/UI readiness. Never infer an empty draft from an
	// idle process, and never fall back to terminal input for a pi.
	if desk.Session.Agent == "pi" || (desk.Session.Agent == "" && t.cfg.deskAgent() == "pi") {
		if t.cfg.Nudge {
			return t.nudgePiDesk(fw, desk, now)
		}
		return nil
	}
	if !agentReady(&desk) {
		fw.Ready = time.Time{}
	} else if fw.Ready.IsZero() || desk.Seq != fw.Seq {
		fw.Ready = now
	}
	fw.Seq = desk.Seq
	if !t.cfg.Nudge || fw.Ready.IsZero() || now.Sub(fw.Ready) < t.cfg.idle() {
		return nil
	}
	fresh, err := pendingDeskWake(fw.LastNudge, now)
	if err != nil {
		t.log.Printf("desk inbox: %v", err)
		return nil
	}
	if len(fresh) == 0 {
		return nil
	}
	if err := t.herdr.Prompt(desk.PaneID, deskNotice); err != nil {
		t.log.Printf("desk nudge: %v", err)
		return nil
	}
	fw.LastNudge = deskWatermark(fw.LastNudge, fresh)
	fw.Ready = time.Time{}
	return nil
}

// nudgePiDesk hands a live local pi desk session the newest pending desk
// event's watermark and advances only on a verified, transcript-backed
// receipt, exactly as nudgePiCoordinator does for the coordinator inbox.
func (t Ticker) nudgePiDesk(fw *DeskWakeState, desk Agent, now time.Time) *piCoordinatorStatus {
	if !isLocalPi(&desk) || desk.Session.Kind != "path" || !filepath.IsAbs(desk.Session.Value) {
		// Unknown identity is not permission to type into a terminal.
		return nil
	}
	fresh, err := pendingDeskWake(fw.LastNudge, now)
	if err != nil {
		t.log.Printf("desk inbox: %v", err)
		return nil
	}
	latest := deskWatermark(fw.LastNudge, fresh)
	c, ok := piControlFor(deskSocketName)
	if !ok {
		return nil
	} // events remain in the durable desk inbox, even across restart
	// A status request does not enqueue a message or start a model turn.
	req := piRequest{Op: "inbox_status", Session: desk.Session.Value}
	if latest.After(fw.LastNudge) && !latest.After(now) {
		req.Op, req.Through = "inbox", fmt.Sprintf("%019d", latest.UnixNano())
	}
	res, err := c.call(req)
	if err != nil {
		t.log.Printf("desk inbox retained: %v", err)
		return nil
	}
	if res.Session != desk.Session.Value {
		t.log.Printf("desk inbox: session mismatch")
		return nil
	}
	status := piCoordinatorStatusFromResponse(res)
	if len(res.Ack) != 19 {
		return status
	}
	ns, err := strconv.ParseInt(res.Ack, 10, 64)
	if err != nil {
		return status
	}
	ack := time.Unix(0, ns)
	if !ack.After(fw.LastNudge) {
		return status
	}
	// Require an exact durable desk event (pending or done), a nonfuture
	// watermark, and the receipt in the authenticated response's exact
	// session. Never trust a bare cursor, a maximum timestamp, or acceptance.
	if ns <= 0 || fmt.Sprintf("%019d", ns) != res.Ack || ack.After(now) ||
		!deskEventExists(res.Ack, ack) || !piReceiptExists(desk.Session.Value, deskMessageType, res.Ack) {
		t.log.Printf("desk inbox: unverified acknowledgement retained")
		return status
	}
	fw.LastNudge = ack
	fw.Ready = time.Time{}
	return status
}

// piReceiptExists reports a complete custom_message line of customType in a
// pi session transcript, addressed to that session and watermark: the
// delivery receipt pi/coordinator.ts records for a channel.
func piReceiptExists(session, customType, cursor string) bool {
	f, err := os.Open(session)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	// Snapshot the append-only file's length. Bound individual records and
	// require a complete line; partial writes must not certify persistence.
	scan := bufio.NewScanner(io.LimitReader(f, fi.Size()))
	scan.Buffer(make([]byte, 4096), 16<<20)
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i], nil
		}
		return 0, nil, nil
	})
	for scan.Scan() {
		var e struct {
			Type       string `json:"type"`
			CustomType string `json:"customType"`
			Details    struct {
				Session string `json:"session"`
				Through string `json:"through"`
			} `json:"details"`
		}
		if json.Unmarshal(scan.Bytes(), &e) == nil && e.Type == "custom_message" &&
			e.CustomType == customType && e.Details.Session == session && e.Details.Through == cursor {
			return true
		}
	}
	return false
}

// syncDeskEvents is the ticker's desk inbox pass. Delegated mode records
// the result of every finished delegation whose terminal hook never
// completed, escalates what this tick's threads (and safety alerts) leave
// waiting on the operator, then archives decisions whose cause is gone.
// Direct mode only
// retires decisions a delegated run left behind (reconcileDeskEventsFor):
// it routes nothing and wakes nobody, and with no desk state it touches
// nothing.
func (t Ticker) syncDeskEvents(threads []Thread, now time.Time) {
	if !t.cfg.Delegated() {
		if n, err := reconcileDeskEventsFor(t.cfg, threads, t.beads.Show); err != nil {
			t.log.Printf("desk inbox (direct mode): %v", err)
		} else if n > 0 {
			t.log.Printf("desk inbox (direct mode): retired %d stale decisions", n)
		}
		return
	}
	results, err := notifyDelegationResults(now)
	if err != nil {
		t.log.Printf("desk inbox: delegation results: %v", err)
	}
	for _, f := range results {
		t.log.Printf("desk inbox: recorded %s", f)
	}
	items, err := readInbox()
	if err != nil {
		t.log.Printf("desk inbox: %v", err)
		return
	}
	in := deskRouteInput{
		threads: threads,
		alerts:  deskAlertItems(items, now),
		snoozes: loadSnoozeState(),
		show:    t.beads.Show,
		tap: func(th Thread, e DeskEvent) []DeskTapLink {
			return deskTapLinks(t.cfg, th, e, now, t.log.Printf)
		},
	}
	wrote, err := routeDeskEvents(t.cfg, in, now)
	if err != nil {
		t.log.Printf("desk inbox: %v", err)
	}
	for _, f := range wrote {
		t.log.Printf("desk inbox: escalated %s", f)
	}
	if _, err := reconcileDeskEventsFor(t.cfg, threads, t.beads.Show); err != nil {
		t.log.Printf("desk inbox reconciliation: %v", err)
	}
}

// notifyDelegationResults runs the desk inbox's terminal hook
// (emitDeskDelegationEvent) for every finished delegation not yet notified
// (NotifyDelegation): one whose replying process died after the terminal
// append, or before recording the hook ran, one whose hook failed, or one
// canceled outside `coordinator reply`. The hook finds a result already
// written, so each delegation ends with exactly one. It returns the result
// files it wrote; the ticker's nudge wakes the desk session for them.
func notifyDelegationResults(now time.Time) ([]string, error) {
	all, err := ListDelegations()
	if err != nil {
		return nil, err
	}
	var wrote []string
	var errs []error
	for _, d := range all {
		if !d.Terminal || d.Notified {
			continue
		}
		_, _, err := NotifyDelegation(d.ID, func(fd Delegation) error {
			e, written, err := emitDeskDelegationEvent(fd, now)
			if written {
				wrote = append(wrote, deskEventFileName(e))
			}
			return err
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return wrote, errors.Join(errs...)
}

// wakeDeskSession tells a live local pi desk session, over desk-inbox.sock,
// that the desk inbox holds an event through at. It only raises the
// extension's pending watermark: delivery keeps every draft-safety guard,
// and the ticker's nudgeDesk still advances its own watermark only from a
// transcript-backed receipt. Best effort: the event is durable, and the
// ticker wakes the desk session for it on its next pass whatever happens
// here. Any other agent kind waits for the ticker, which types only into an
// idle pane. It reports whether the desk session took the wakeup.
func wakeDeskSession(cfg Config, agents []Agent, at time.Time) bool {
	if !cfg.Delegated() || at.IsZero() {
		return false
	}
	var desk *Agent
	for i := range agents {
		if agents[i].Name == cfg.deskName() {
			desk = &agents[i]
			break
		}
	}
	if desk == nil || !isLocalPi(desk) || desk.Session.Kind != "path" || !filepath.IsAbs(desk.Session.Value) {
		return false
	}
	c, ok := piControlFor(deskSocketName)
	if !ok {
		return false
	}
	res, err := c.call(piRequest{Op: "inbox", Session: desk.Session.Value, Through: fmt.Sprintf("%019d", at.UnixNano())})
	return err == nil && res.Session == desk.Session.Value
}
