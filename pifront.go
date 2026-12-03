package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// The delegated front session's wakeup channel. Like the coordinator's
// (picoordinator.go), it carries only a watermark over a durable store — here
// <state>/front/events — never text, and pi/coordinator.ts delivers it under
// the same draft-safety guards, recording each delivery as a custom message
// of frontMessageType in the session transcript.
const (
	frontMessageType = "quartermaster.front"
	frontNotice      = "[quartermaster: human attention needed] Run `quartermaster context --view front`."
	frontSocketName  = "front-inbox"
)

func piFrontSocket() string { return piControlSocket(frontSocketName) }

// FrontWakeState is the ticker's record of front session wakeups. It is nil
// in direct mode, so state.json is unchanged there.
type FrontWakeState struct {
	// LastNudge is the newest front event the front session has a
	// transcript-backed receipt for (pi), or when it was last typed a notice.
	LastNudge time.Time `json:"last_nudge"`
	// Ready and Seq track a non-pi front session's idle time, as CoordReady
	// and CoordSeq do the coordinator's.
	Ready time.Time `json:"ready"`
	Seq   int64     `json:"seq"`
}

// nudgeFront wakes the delegated front session for new front events. A pi
// front session is woken only over front-inbox.sock; any other agent kind is
// typed the notice once it has been idle idle_seconds. Direct mode does
// nothing.
func (t Ticker) nudgeFront(st *TickerState, agents map[string]Agent, now time.Time) *piCoordinatorStatus {
	if !t.cfg.delegated() {
		return nil
	}
	if st.Front == nil {
		st.Front = &FrontWakeState{}
	}
	fw := st.Front
	front, ok := agents[t.cfg.frontName()]
	if !ok {
		fw.Ready = time.Time{}
		return nil
	}
	// Pi owns its editor/UI readiness. Never infer an empty draft from an
	// idle process, and never fall back to terminal input for a pi.
	if front.Session.Agent == "pi" || (front.Session.Agent == "" && t.cfg.frontAgent() == "pi") {
		if t.cfg.Nudge {
			return t.nudgePiFront(fw, front, now)
		}
		return nil
	}
	if !agentReady(&front) {
		fw.Ready = time.Time{}
	} else if fw.Ready.IsZero() || front.Seq != fw.Seq {
		fw.Ready = now
	}
	fw.Seq = front.Seq
	if !t.cfg.Nudge || fw.Ready.IsZero() || now.Sub(fw.Ready) < t.cfg.idle() {
		return nil
	}
	items, err := readFrontEvents()
	if err != nil {
		t.log.Printf("front inbox: %v", err)
		return nil
	}
	fresh := 0
	for _, e := range items {
		if e.At.After(fw.LastNudge) && !e.At.After(now) {
			fresh++
		}
	}
	if fresh == 0 {
		return nil
	}
	if err := t.herdr.Prompt(front.PaneID, frontNotice); err != nil {
		t.log.Printf("front nudge: %v", err)
		return nil
	}
	fw.LastNudge = now
	fw.Ready = time.Time{}
	return nil
}

// nudgePiFront hands a live local pi front session the newest pending front
// event's watermark and advances only on a verified, transcript-backed
// receipt, exactly as nudgePiCoordinator does for the coordinator inbox.
func (t Ticker) nudgePiFront(fw *FrontWakeState, front Agent, now time.Time) *piCoordinatorStatus {
	if !isLocalPi(&front) || front.Session.Kind != "path" || !filepath.IsAbs(front.Session.Value) {
		// Unknown identity is not permission to type into a terminal.
		return nil
	}
	items, err := readFrontEvents()
	if err != nil {
		t.log.Printf("front inbox: %v", err)
		return nil
	}
	latest := fw.LastNudge
	for _, e := range items {
		if e.At.After(latest) && !e.At.After(now) {
			latest = e.At
		}
	}
	c, ok := piControlFor(frontSocketName)
	if !ok {
		return nil
	} // events remain in the durable front inbox, even across restart
	// A status request does not enqueue a message or start a model turn.
	req := piRequest{Op: "inbox_status", Session: front.Session.Value}
	if latest.After(fw.LastNudge) && !latest.After(now) {
		req.Op, req.Through = "inbox", fmt.Sprintf("%019d", latest.UnixNano())
	}
	res, err := c.call(req)
	if err != nil {
		t.log.Printf("front inbox retained: %v", err)
		return nil
	}
	if res.Session != front.Session.Value {
		t.log.Printf("front inbox: session mismatch")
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
	// Require an exact durable front event (pending or done), a nonfuture
	// watermark, and the receipt in the authenticated response's exact
	// session. Never trust a bare cursor, a maximum timestamp, or acceptance.
	if ns <= 0 || fmt.Sprintf("%019d", ns) != res.Ack || ack.After(now) ||
		!frontEventExists(res.Ack, ack) || !piReceiptExists(front.Session.Value, frontMessageType, res.Ack) {
		t.log.Printf("front inbox: unverified acknowledgement retained")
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

// syncFrontEvents is the ticker's delegated-mode front inbox pass: escalate
// new human-gated inbox items, then archive decisions whose cause is gone.
func (t Ticker) syncFrontEvents(threads []Thread, now time.Time) {
	if !t.cfg.delegated() {
		return
	}
	items, err := readInbox()
	if err != nil {
		t.log.Printf("front inbox: %v", err)
		return
	}
	tap := func(th Thread, e FrontEvent) []FrontTapLink {
		return frontTapLinks(t.cfg, th, e, now, t.log.Printf)
	}
	wrote, err := routeFrontEvents(t.cfg, threads, items, now, tap)
	if err != nil {
		t.log.Printf("front inbox: %v", err)
	}
	for _, f := range wrote {
		t.log.Printf("front inbox: escalated %s", f)
	}
	if _, err := reconcileFrontEvents(threads, t.beads.Show); err != nil {
		t.log.Printf("front inbox reconciliation: %v", err)
	}
}
