package main

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The ticker's side of the delegated background coordinator,
// quartermaster-exec (coordinator_exec.go), when it runs on pi-rpc: each
// pass the ticker
//   - wakes it for inbox changes over coordinator-exec.sock's inbox op, one
//     coalesced cursor at a time, and advances its own watermark only from
//     the acknowledgement the supervisor returns;
//   - hands it any queued delegation it holds no receipt for;
//   - watches that it stays up, telling the desk session once per outage
//     when it is down while work waits, and restarting it with backoff when
//     a restart hook is set.
//
// Direct mode and the herdr exec backend never reach any of it, and their
// nudges (nudgeCoordinator, nudgeDesk) are unchanged.

// EventCoordinatorExecDown is the inbox notice of a quartermaster-exec
// outage. The desk decision_needed raised for the outage names it as its
// source.
const EventCoordinatorExecDown EventKind = "coordinator_exec_down"

const (
	// execDownGrace is how long quartermaster-exec stays down, with work
	// waiting, before the desk hears. Starting and stopping pass well
	// within it, and so does a restart that brings it back.
	execDownGrace = time.Minute
	// execStableAfter is how long quartermaster-exec must stay up again
	// before its outage is over: the outage's notices are archived and its
	// restart budget renewed. Until then a crash loop stays one outage.
	execStableAfter = 10 * time.Minute
	// Restarts, when enabled, wait execRestartBase after the first,
	// doubling up to execRestartCap, and stop after execRestartLimit in one
	// outage rather than feed a crash loop.
	execRestartBase  = 30 * time.Second
	execRestartCap   = 10 * time.Minute
	execRestartLimit = 5
)

// Why quartermaster-exec is not up, from its socket and exec.json.
const (
	execCauseFailed       = "failed"       // exec.json: pi or the supervisor failed
	execCauseCrashed      = "crashed"      // exec.json says it runs; its supervisor is gone
	execCauseStopped      = "stopped"      // stopped on request
	execCauseNotStarted   = "not_started"  // no exec.json: never started here
	execCauseUnresponsive = "unresponsive" // its supervisor runs but does not answer
	execCauseStarting     = "starting"
	execCauseStopping     = "stopping"
	execCauseRotationHeld = "rotation_held"
	execCauseUnknown      = "unknown" // exec.json is unreadable
)

// ExecWakeState is the ticker's record of quartermaster-exec. It is nil
// unless coordinator_mode is delegated with the pi-rpc exec backend, so
// state.json is unchanged otherwise. It never shares the coordinator's
// (TickerState.LastNudge) or the desk session's (DeskWakeState) watermark.
type ExecWakeState struct {
	// LastNudge is the newest inbox cursor quartermaster-exec has
	// acknowledged: pi accepted a [quartermaster.inbox] notice through it.
	LastNudge time.Time `json:"last_nudge"`
	// Outage is the current outage; nil once quartermaster-exec has been up
	// for execStableAfter.
	Outage *ExecOutage `json:"outage,omitempty"`
	// UnverifiedAck is the last acknowledgement that named no durable inbox
	// event, logged once rather than every pass.
	UnverifiedAck string `json:"unverified_ack,omitempty"`
}

// ExecOutage is one quartermaster-exec outage: from when the ticker first
// found it down until it has stayed up again for execStableAfter.
type ExecOutage struct {
	Since time.Time `json:"since"`
	// DownSince starts the current down stretch; zero while it is up.
	DownSince time.Time `json:"down_since,omitzero"`
	// Up is when it came back; zero while it is down.
	Up time.Time `json:"up,omitzero"`
	// Cause and Detail are the latest reason it is down (execCause*).
	Cause  string `json:"cause"`
	Detail string `json:"detail,omitempty"`
	// Relapses counts how often it came back and went down again.
	Relapses     int       `json:"relapses,omitempty"`
	Restarts     int       `json:"restarts,omitempty"`
	NextRestart  time.Time `json:"next_restart,omitzero"`
	RestartError string    `json:"restart_error,omitempty"`
	// Notified records that the desk heard of this outage, through
	// DeskFile and its source inbox notice InboxFile.
	Notified  bool      `json:"notified,omitempty"`
	InboxFile string    `json:"inbox_file,omitempty"`
	InboxAt   time.Time `json:"inbox_at,omitzero"`
	DeskFile  string    `json:"desk_file,omitempty"`
}

// execHealth is one look at quartermaster-exec.
type execHealth struct {
	Up         bool
	Cause      string
	Detail     string
	PID        int
	Generation string
	// Active is the open delegations; -1 when they could not be read.
	Active int
}

// restartable reports a quartermaster-exec that died, not one stopped on
// purpose, never started, or whose supervisor still holds the lease.
func (h execHealth) restartable() bool {
	return h.Cause == execCauseFailed || h.Cause == execCauseCrashed
}

// coordinatorExecWatchEnv is how the ticker reaches quartermaster-exec;
// tests replace parts of it.
type coordinatorExecWatchEnv struct {
	probe   func() execHealth
	notify  func(through string) (ack string, queued bool, err error)
	enqueue func(Delegation) (coordinatorExecReply, error)
	// restart starts a dead supervisor again, detached, and returns once it
	// is launched; the next pass sees whether it came up. nil leaves
	// restarts off, and the watch only reports. The live environment has
	// none until the coordinator CLI has a serve entry point and a setting
	// to turn it on.
	restart func() error
}

func (t Ticker) coordinatorExecEnv() coordinatorExecWatchEnv {
	var env coordinatorExecWatchEnv
	if t.execEnv != nil {
		env = *t.execEnv
	}
	if env.probe == nil {
		env.probe = probeCoordinatorExec
	}
	if env.notify == nil {
		env.notify = notifyCoordinatorExecInbox
	}
	if env.enqueue == nil {
		env.enqueue = enqueueCoordinatorExecDelegation
	}
	return env
}

// superviseCoordinatorExec is the ticker's quartermaster-exec pass. It does
// nothing unless coordinator_mode is delegated and Layer 2 runs on pi-rpc.
func (t Ticker) superviseCoordinatorExec(st *TickerState, now time.Time) {
	if !t.cfg.delegated() || t.cfg.execBackend() != rpcBackend {
		return
	}
	if st.Exec == nil {
		st.Exec = &ExecWakeState{}
	}
	env := t.coordinatorExecEnv()
	h := env.probe()
	items, err := readInbox()
	if err != nil {
		t.log.Printf("quartermaster-exec inbox: %v", err)
	}
	t.watchCoordinatorExec(st.Exec, env, h, items, now)
	if !h.Up {
		return // inbox and delegations wait, durably, for it to come back
	}
	t.handOverQueuedDelegations(env, h)
	if err == nil && t.cfg.Nudge {
		t.wakeCoordinatorExec(st.Exec, env, items, now)
	}
}

// wakeCoordinatorExec hands quartermaster-exec the newest pending inbox
// cursor, as nudgeCoordinator does a direct-mode coordinator (and only when
// nudge is on): every item the headless inbox runner is not set to take,
// the human-gated ones included, since Layer 2 gets the first look at an
// approval prompt or needs_me question before the desk hears of it. The
// supervisor coalesces and tells pi once per cursor; the watermark advances
// only on its acknowledgement.
func (t Ticker) wakeCoordinatorExec(w *ExecWakeState, env coordinatorExecWatchEnv, items []InboxItem, now time.Time) {
	if probeInboxRunnerLocked() {
		// The headless inbox runner is working the inbox: wake Layer 2
		// once it is done, rather than have both act on the same items.
		return
	}
	latest := w.LastNudge
	for _, e := range items {
		if !t.coordinatorExecWakesFor(e) {
			continue
		}
		if e.At.After(latest) && !e.At.After(now) {
			latest = e.At
		}
	}
	if !latest.After(w.LastNudge) {
		return
	}
	ack, _, err := env.notify(fmt.Sprintf("%019d", latest.UnixNano()))
	if err != nil {
		t.log.Printf("quartermaster-exec inbox retained: %v", err)
		return
	}
	switch {
	case ack == "":
	case acceptCoordinatorExecAck(w, ack, now):
		w.UnverifiedAck = ""
	case ack != w.UnverifiedAck:
		w.UnverifiedAck = ack
		t.log.Printf("quartermaster-exec inbox: unverified acknowledgement %q retained", ack)
	}
}

// coordinatorExecWakesFor reports an inbox item that is quartermaster-exec's
// to hear of: neither the inbox runner's (when it suppresses the nudge) nor
// the notice of quartermaster-exec's own outage, which is the desk's.
func (t Ticker) coordinatorExecWakesFor(e InboxItem) bool {
	return e.Kind != EventCoordinatorExecDown && !t.cfg.suppressInteractiveNudgeFor(e)
}

// acceptCoordinatorExecAck advances w to ack, the newest cursor pi accepted,
// only when it names an exact durable inbox event (pending or archived) and
// is no later than now. It reports whether ack is acceptable: an ack at or
// behind the watermark is, and changes nothing.
func acceptCoordinatorExecAck(w *ExecWakeState, ack string, now time.Time) bool {
	if !execInboxCursorRE.MatchString(ack) {
		return false
	}
	ns, err := strconv.ParseInt(ack, 10, 64)
	if err != nil || ns <= 0 {
		return false
	}
	at := time.Unix(0, ns)
	if !at.After(w.LastNudge) {
		return true
	}
	if at.After(now) || !coordinatorEventExists(ack, at) {
		return false
	}
	w.LastNudge = at
	return true
}

// handOverQueuedDelegations gives the live supervisor each queued
// delegation it holds no receipt for, oldest first: one whose hand-over
// never landed (a crash between storing it and enqueueing it, or a
// timeout). The supervisor dedupes, so nothing is delivered twice.
func (t Ticker) handOverQueuedDelegations(env coordinatorExecWatchEnv, h execHealth) {
	if h.Active == 0 {
		return
	}
	active, err := ActiveDelegations()
	if err != nil {
		t.log.Printf("quartermaster-exec delegations: %v", err)
		return
	}
	slices.Reverse(active) // ActiveDelegations lists newest first
	for _, d := range active {
		if d.State != DelegationQueued {
			continue
		}
		if _, err := loadCoordinatorExecReceipt(d.ID); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if _, err := env.enqueue(d); err != nil {
			t.log.Printf("quartermaster-exec: hand over delegation %s: %v", d.ID, err)
			return
		}
		t.log.Printf("quartermaster-exec: handed over queued delegation %s", d.ID)
	}
}

// watchCoordinatorExec tracks quartermaster-exec's outages. While it is down
// it is restarted when the environment can, and the desk hears once per
// outage, as soon as work waits on it and it has been down execDownGrace or
// died again after coming back. An outage ends, archiving its notices, once
// it has stayed up execStableAfter.
func (t Ticker) watchCoordinatorExec(w *ExecWakeState, env coordinatorExecWatchEnv, h execHealth, items []InboxItem, now time.Time) {
	o := w.Outage
	if h.Up {
		if o == nil {
			if o = adoptReportedCoordinatorExecOutage(now); o == nil {
				return
			}
			w.Outage = o
		}
		if o.Up.IsZero() {
			o.Up, o.DownSince = now, time.Time{}
			t.log.Printf("quartermaster-exec is up again (down since %s)", o.Since.Format(time.RFC3339))
		}
		if now.Sub(o.Up) >= execStableAfter {
			t.endCoordinatorExecOutage(w)
		}
		return
	}
	switch {
	case o == nil:
		o = &ExecOutage{Since: now, DownSince: now}
		w.Outage = o
		t.log.Printf("quartermaster-exec %s", coordinatorExecDownPhrase(h))
	case o.DownSince.IsZero():
		o.DownSince, o.Up = now, time.Time{}
		o.Relapses++
		t.log.Printf("quartermaster-exec %s again", coordinatorExecDownPhrase(h))
	}
	o.Cause, o.Detail = h.Cause, h.Detail
	t.restartCoordinatorExec(o, env, h, now)
	if o.Notified {
		return
	}
	if now.Sub(o.DownSince) < execDownGrace && (o.Relapses == 0 || !h.restartable()) {
		return
	}
	inbox, delegations := t.coordinatorExecBacklog(h, items)
	if inbox == 0 && delegations == 0 {
		return
	}
	t.reportCoordinatorExecOutage(o, h, items, inbox, delegations, now)
}

// adoptReportedCoordinatorExecOutage is an outage the desk still has
// pending from before the ticker lost its state, so that its notices are
// archived once quartermaster-exec has stayed up; nil when there is none.
func adoptReportedCoordinatorExecOutage(now time.Time) *ExecOutage {
	file, src, ok := pendingCoordinatorExecOutage()
	if !ok {
		return nil
	}
	o := &ExecOutage{Since: now, Notified: true, DeskFile: file}
	if src != nil {
		o.InboxFile, o.InboxAt = src.File, src.At
	}
	return o
}

// restartCoordinatorExec restarts a dead quartermaster-exec when a restart
// hook is set, at most execRestartLimit times an outage, backing off
// between attempts.
func (t Ticker) restartCoordinatorExec(o *ExecOutage, env coordinatorExecWatchEnv, h execHealth, now time.Time) {
	if env.restart == nil || !h.restartable() || o.Restarts >= execRestartLimit || now.Before(o.NextRestart) {
		return
	}
	o.Restarts++
	o.NextRestart = now.Add(execRestartBackoff(o.Restarts))
	if err := env.restart(); err != nil {
		o.RestartError = err.Error()
		t.log.Printf("quartermaster-exec restart %d of %d: %v", o.Restarts, execRestartLimit, err)
		return
	}
	o.RestartError = ""
	t.log.Printf("quartermaster-exec restarted (%d of %d)", o.Restarts, execRestartLimit)
}

// execRestartBackoff is the wait after the n-th restart of an outage.
func execRestartBackoff(n int) time.Duration {
	d := execRestartBase
	for range max(n-1, 0) {
		if d >= execRestartCap {
			break
		}
		d *= 2
	}
	return min(d, execRestartCap)
}

// coordinatorExecBacklog is the work waiting on quartermaster-exec: pending
// inbox items it would be woken for, less its own outage notices, and open
// delegations.
func (t Ticker) coordinatorExecBacklog(h execHealth, items []InboxItem) (inbox, delegations int) {
	for _, e := range items {
		if t.coordinatorExecWakesFor(e) {
			inbox++
		}
	}
	return inbox, max(h.Active, 0)
}

// reportCoordinatorExecOutage tells the desk of an outage: an inbox notice,
// and a decision_needed naming it as its source. A pending decision from
// an earlier pass (whose state was lost) is adopted instead, so there is
// never more than one; a notice written on a pass whose desk event failed
// is reused.
func (t Ticker) reportCoordinatorExecOutage(o *ExecOutage, h execHealth, items []InboxItem, inbox, delegations int, now time.Time) {
	if file, src, ok := pendingCoordinatorExecOutage(); ok {
		o.DeskFile, o.Notified = file, true
		if o.InboxFile == "" && src != nil {
			o.InboxFile, o.InboxAt = src.File, src.At
		}
		return
	}
	text := coordinatorExecOutageText(o, h, inbox, delegations)
	if o.InboxFile == "" || !slices.ContainsFunc(items, func(it InboxItem) bool { return it.File == o.InboxFile }) {
		e := Event{Kind: EventCoordinatorExecDown, Summary: text, At: now}
		if err := writeEvent(e); err != nil {
			t.log.Printf("quartermaster-exec outage notice: %v", err)
			return
		}
		o.InboxFile, o.InboxAt = inboxEventFileName(e), e.At
	}
	question := text + " Nothing works the inbox or the delegations until it runs again: start it with `quartermaster coordinator`."
	if h.Cause == execCauseRotationHeld {
		question = text + " Inspect coordinator status, the request size and the provider before choosing coordinator restart or restart --fresh."
	}
	if o.Restarts > 0 {
		question += fmt.Sprintf(" quartermaster has restarted it %d time(s) this outage", o.Restarts)
		if o.Restarts >= execRestartLimit {
			question += " and stopped trying"
		}
		question += "."
	}
	d := DeskEvent{
		Kind:     DeskDecisionNeeded,
		Key:      deskDecisionKey(string(EventCoordinatorExecDown), "", strconv.FormatInt(o.Since.UnixNano(), 10)),
		Reason:   string(EventCoordinatorExecDown),
		Question: question,
		Summary:  "quartermaster-exec " + coordinatorExecDownPhrase(h),
		Evidence: coordinatorExecOutageEvidence(o, h),
		Source:   &DeskEventSource{File: o.InboxFile, Kind: EventCoordinatorExecDown, At: o.InboxAt},
		At:       now,
	}
	file, err := writeDeskEvent(d)
	if err != nil {
		t.log.Printf("quartermaster-exec outage desk event: %v", err)
		return
	}
	o.DeskFile, o.Notified = file, true
	t.log.Printf("desk inbox: escalated %s (quartermaster-exec %s)", file, h.Cause)
}

// pendingCoordinatorExecOutage finds a quartermaster-exec outage decision
// still pending in the desk inbox.
func pendingCoordinatorExecOutage() (file string, src *DeskEventSource, ok bool) {
	pending, err := readDeskEvents()
	if err != nil {
		return "", nil, false
	}
	for _, p := range pending {
		if p.Kind == DeskDecisionNeeded && p.Reason == string(EventCoordinatorExecDown) {
			return p.File, p.Source, true
		}
	}
	return "", nil, false
}

// endCoordinatorExecOutage archives the outage's notices and forgets it.
// A failed archive keeps the outage, to retry on the next pass.
func (t Ticker) endCoordinatorExecOutage(w *ExecWakeState) {
	o := w.Outage
	if o.DeskFile != "" {
		if _, err := deskEventsDoneFiles([]string{o.DeskFile}); err != nil {
			t.log.Printf("quartermaster-exec outage desk event: %v", err)
			return
		}
	}
	if o.InboxFile != "" {
		if _, err := inboxDoneFiles([]string{o.InboxFile}); err != nil {
			t.log.Printf("quartermaster-exec outage notice: %v", err)
			return
		}
	}
	w.Outage = nil
	t.log.Printf("quartermaster-exec has stayed up %s: the outage since %s is over", execStableAfter, o.Since.Format(time.RFC3339))
}

// coordinatorExecDownPhrase says what is wrong with quartermaster-exec.
func coordinatorExecDownPhrase(h execHealth) string {
	detail := ""
	if h.Detail != "" {
		detail = ": " + oneLine(h.Detail)
	}
	switch h.Cause {
	case execCauseRotationHeld:
		return "paused session recovery" + detail
	case execCauseFailed:
		return "failed" + detail
	case execCauseCrashed:
		return fmt.Sprintf("crashed: its supervisor (pid %d) is gone", h.PID)
	case execCauseStopped:
		return "is stopped"
	case execCauseNotStarted:
		return "has not been started"
	case execCauseUnresponsive:
		return fmt.Sprintf("is not answering on its control socket, though its supervisor (pid %d) runs", h.PID)
	case execCauseStarting:
		return "has not finished starting"
	case execCauseStopping:
		return "is stopping"
	}
	return "is in an unknown state" + detail
}

func coordinatorExecOutageText(o *ExecOutage, h execHealth, inbox, delegations int) string {
	var waiting []string
	if inbox > 0 {
		waiting = append(waiting, fmt.Sprintf("%d inbox item(s)", inbox))
	}
	if delegations > 0 {
		waiting = append(waiting, fmt.Sprintf("%d open delegation(s)", delegations))
	}
	return fmt.Sprintf("quartermaster-exec, the background coordinator, %s (down since %s); %s wait on it.",
		coordinatorExecDownPhrase(h), o.Since.UTC().Format(time.RFC3339), strings.Join(waiting, " and "))
}

func coordinatorExecOutageEvidence(o *ExecOutage, h execHealth) []string {
	ev := []string{"cause: " + h.Cause}
	if h.PID > 0 {
		ev = append(ev, fmt.Sprintf("supervisor pid: %d", h.PID))
	}
	if h.Generation != "" {
		ev = append(ev, "generation: "+h.Generation)
	}
	if h.Detail != "" {
		ev = append(ev, "error: "+oneLine(h.Detail))
	}
	if o.Restarts > 0 {
		ev = append(ev, fmt.Sprintf("restarts: %d of %d", o.Restarts, execRestartLimit))
	}
	if o.RestartError != "" {
		ev = append(ev, "last restart: "+oneLine(o.RestartError))
	}
	return append(ev, "exec.json: "+coordinatorExecMetaPath(), "transcript: "+coordinatorExecTranscriptPath())
}

// probeCoordinatorExec looks at quartermaster-exec: up when its supervisor
// answers status and is not stopping; otherwise why not, from exec.json.
func probeCoordinatorExec() execHealth {
	if r, err := coordinatorExecCall(coordinatorExecRequest{Op: "status"}); err == nil && r.Status != nil {
		st := r.Status
		if st.RotationHold != "" {
			return execHealth{Cause: execCauseRotationHeld, Detail: st.RotationHold, PID: st.PID, Active: st.ActiveDelegations}
		}
		if st.Alive {
			return execHealth{Up: true, PID: st.PID, Active: st.ActiveDelegations}
		}
		return execHealth{Cause: execCauseStopping, PID: st.PID, Active: st.ActiveDelegations}
	}
	h := execHealth{Active: -1}
	if active, err := ActiveDelegations(); err == nil {
		h.Active = len(active)
	}
	m, err := loadCoordinatorExecMeta()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		h.Cause = execCauseNotStarted
		return h
	case err != nil:
		h.Cause, h.Detail = execCauseUnknown, err.Error()
		return h
	case m.Backend != "" && m.Backend != rpcBackend:
		h.Cause = execCauseNotStarted // what exec.json describes is not a pi-rpc supervisor
		return h
	}
	h.PID, h.Generation, h.Detail = m.PID, m.Generation, m.Error
	if m.Rotation != nil && m.Rotation.Result == "failed" {
		h.Cause = execCauseRotationHeld
		return h
	}
	live := sameProcess(m.PID, m.PIDStart)
	switch m.Phase {
	case execPhaseFailed:
		h.Cause = execCauseFailed
	case execPhaseStopped:
		h.Cause = execCauseStopped
	case execPhaseStarting:
		h.Cause = execCauseStarting
	case execPhaseStopping:
		h.Cause = execCauseStopping
	default:
		h.Cause = execCauseUnresponsive
	}
	if !live && (m.Phase == execPhaseStarting || m.Phase == execPhaseStopping || m.Phase == execPhaseIdle || m.Phase == execPhaseBusy) {
		h.Cause = execCauseCrashed
	}
	return h
}
