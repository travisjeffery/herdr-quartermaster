package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Code as orchestrator ([desk] route_inputs, on by default).
//
// Some desk inputs have exactly one correct handling, and a model call on
// the desk's context costs seconds. The desk daemon's input admission hands
// each text input to this router first. It answers four exact commands in
// code and sends everything else to the model unchanged:
//
//	status                          the desk view (`quartermaster context --view desk`)
//	ack <id> [<id>...]              acknowledge relayed results or alerts
//	answer <task> <n>               answer the task's live card with option n
//	close <task> --reason <text>    close the task through the guarded close
//
// The grammar is exact: one line, no attachments, no reply reference, a
// known verb and nothing else. A message starting with "/" is pi's (a
// command or template) and is never routed. A bare "2" or "yes" goes to the
// model, since it may answer the model's own question. Before routing, each
// command is resolved against live state: every ack id names a pending
// event, the task has exactly one live card that option n answers, and the
// close is well formed. A miss goes to the model, which can explain it.
//
// The router reuses the paths the desk model already takes; it adds no
// authority of its own. answer, close and status run the very `quartermaster`
// command the desk guide tells the model to run (deskAnswerHint's shape, by
// the operator), in the desk model's environment and working directory, so
// every fence still applies: task ownership, authoritative_v2, a card's
// passkey requirement (checkAnswerProof), closeBead's guards. ack goes
// through the daemon's own ack op, as the Web UI's ack button does. Under
// authoritative_v2 answer and close go to the model, and so does close
// when [tap] self_host_webauthn makes the Web UI's close need a passkey.
//
// It routes only while the desk is idle: no turn, nothing in flight,
// queued or being steered, and no rotation or pump step under way (the
// admission lock is free). While a routed command runs it holds the pump as
// an in-flight input, so the timeline keeps one turn at a time and later
// inputs keep their order. The input is recorded in flight before anything
// runs: a daemon that dies mid-command leaves it uncertain for explicit
// reconciliation, never re-run.
//
// The timeline gets a turn like any other: the operator's message, then a
// turn whose id starts with "code-", whose assistant message is the
// command's output, from provider "quartermaster" and model "no model call",
// with reason "handled_without_model" on its turn events. The exchange joins
// the disposable sessions' carried exchanges, so a follow-up to it resolves.

const (
	deskRouteTurnPrefix = "code-"
	deskRouteReason     = "handled_without_model"
	deskRouteProvider   = "quartermaster"
	deskRouteModel      = "no model call"

	// deskRouteTimeout bounds one routed command; past it the outcome is
	// unknown and the input is held as uncertain.
	deskRouteTimeout = 2 * time.Minute
	// deskRouteAckMax bounds the ids one ack names.
	deskRouteAckMax = 16
)

type deskRouteKind string

const (
	deskRouteStatus deskRouteKind = "status"
	deskRouteAck    deskRouteKind = "ack"
	deskRouteAnswer deskRouteKind = "answer"
	deskRouteClose  deskRouteKind = "close"
)

// deskRoute is one input the router matched: a quartermaster command line
// (Args) to run, or, for ack, the ids to acknowledge.
type deskRoute struct {
	Kind   deskRouteKind
	Args   []string
	IDs    []string
	Target string // answer: the task (or Layer 2) the card is on
	Choice int    // answer: the option number
}

// deskRouter holds what routing needs from the configuration.
type deskRouter struct {
	operator string
	// authoritative sends answer and close to the model: under
	// authoritative_v2 neither has a direct path.
	authoritative bool
	// closePasskey sends close to the model: with [tap]
	// self_host_webauthn the Web UI's close needs a fresh passkey, and a
	// typed close is no reason to make one cheaper.
	closePasskey bool
	// run runs `quartermaster <args>` as the desk model's tool calls do and
	// returns its combined output; a non-nil error is a failed command.
	run func(ctx context.Context, args []string) (string, error)
	// events reads the pending desk events; nil reads the desk inbox.
	events func() ([]DeskEventItem, error)
}

// withRouter applies [desk] route_inputs. It runs commands with the
// options' environment and directory, the desk model's own.
func (o deskDaemonOptions) withRouter(cfg Config) deskDaemonOptions {
	if !cfg.Desk.routeInputs() {
		return o
	}
	env, dir := slices.Clone(o.Env), o.Dir
	o.Router = &deskRouter{
		operator:      cfg.operatorName(),
		authoritative: cfg.isAuthoritativeV2(),
		closePasskey:  cfg.Tap.SelfHostWebAuthn,
		run: func(ctx context.Context, args []string) (string, error) {
			return runDeskRouteCommand(ctx, env, dir, args)
		},
	}
	return o
}

func runDeskRouteCommand(ctx context.Context, env []string, dir string, args []string) (string, error) {
	bin, err := shimBinary()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env, cmd.Dir = env, dir
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

var (
	deskRouteCloseRE  = regexp.MustCompile(`(?i)^close\s+(\S+)\s+--reason(?:\s+|=)(.*)$`)
	deskRouteChoiceRE = regexp.MustCompile(`^[1-9][0-9]?$`)
)

// parseDeskRoute matches text against the router's grammar, before any
// state is read.
func parseDeskRoute(text string) (deskRoute, bool) {
	t := strings.TrimSpace(text)
	if t == "" || strings.ContainsAny(t, "\r\n") || strings.HasPrefix(t, "/") {
		return deskRoute{}, false
	}
	fields := strings.Fields(t)
	switch strings.ToLower(fields[0]) {
	case "status", "status?":
		if len(fields) == 1 {
			return deskRoute{Kind: deskRouteStatus, Args: []string{"context", "--view", contextViewDesk}}, true
		}
	case "ack":
		ids := fields[1:]
		if len(ids) == 0 || len(ids) > deskRouteAckMax {
			return deskRoute{}, false
		}
		for _, id := range ids {
			if strings.HasPrefix(id, "-") || strings.ContainsAny(id, "/\\\x00") {
				return deskRoute{}, false
			}
		}
		return deskRoute{Kind: deskRouteAck, IDs: slices.Clone(ids)}, true
	case "answer":
		if len(fields) != 3 || !deskRouteChoiceRE.MatchString(fields[2]) {
			return deskRoute{}, false
		}
		target := fields[1]
		if target != layer2Target && !isValidDeskAutonomyBeadID(target) {
			return deskRoute{}, false
		}
		n, _ := strconv.Atoi(fields[2])
		return deskRoute{Kind: deskRouteAnswer, Target: target, Choice: n}, true
	case "close":
		m := deskRouteCloseRE.FindStringSubmatch(t)
		if m == nil {
			return deskRoute{}, false
		}
		reason, ok := unquoteDeskRouteReason(m[2])
		if !ok {
			return deskRoute{}, false
		}
		v, _, errMsg := validateDeskCloseParams(m[1], reason)
		if errMsg != "" {
			return deskRoute{}, false
		}
		return deskRoute{Kind: deskRouteClose, Target: v.Bead, Args: []string{"close", v.Bead, "--reason", v.Reason}}, true
	}
	return deskRoute{}, false
}

// unquoteDeskRouteReason takes a close reason as typed: bare, or wrapped
// whole in one pair of matching quotes. A quote that opens and does not
// close at the end (`"done" --by worker`) is not a reason this grammar
// knows.
func unquoteDeskRouteReason(raw string) (string, bool) {
	r := strings.TrimSpace(raw)
	if r == "" {
		return "", false
	}
	for _, q := range []string{`"`, `'`} {
		if !strings.HasPrefix(r, q) {
			continue
		}
		inner, ok := strings.CutSuffix(r[1:], q)
		if !ok || strings.Contains(inner, q) || strings.TrimSpace(inner) == "" {
			return "", false
		}
		return inner, true
	}
	return r, true
}

func (r *deskRouter) readEvents() ([]DeskEventItem, error) {
	if r.events != nil {
		return r.events()
	}
	return readDeskEvents()
}

// resolve checks a parsed route against live state and fills in what it
// runs; false sends the input to the model.
func (r *deskRouter) resolve(rt deskRoute) (deskRoute, bool) {
	switch rt.Kind {
	case deskRouteStatus:
		return rt, true
	case deskRouteAck:
		items, err := r.readEvents()
		if err != nil {
			return deskRoute{}, false
		}
		for _, id := range rt.IDs {
			if _, err := matchDeskAck(id, items); err != nil {
				return deskRoute{}, false
			}
		}
		return rt, true
	case deskRouteClose:
		if r.authoritative || r.closePasskey {
			return deskRoute{}, false
		}
		rt.Args = append(slices.Clone(rt.Args), "--by", r.operator)
		return rt, true
	case deskRouteAnswer:
		if r.authoritative {
			return deskRoute{}, false
		}
		items, err := r.readEvents()
		if err != nil {
			return deskRoute{}, false
		}
		var args []string
		for _, it := range items {
			if it.Kind != DeskDecisionNeeded || (it.Bead != rt.Target && it.Target != rt.Target) {
				continue
			}
			a := r.answerArgs(it.DeskEvent, rt.Choice)
			if a == nil {
				continue
			}
			if args != nil && !slices.Equal(args, a) {
				return deskRoute{}, false // two live cards: which one is meant?
			}
			args = a
		}
		if args == nil {
			return deskRoute{}, false
		}
		rt.Args = args
		return rt, true
	}
	return deskRoute{}, false
}

// answerArgs is the answer command for option n of decision e, the one
// deskAnswerHint shows the desk model, or nil when n does not answer e
// with a choice alone: no instance hash, no such option, a RUN: command, a
// free-text question, or a decision the operator settles some other way.
func (r *deskRouter) answerArgs(e DeskEvent, n int) []string {
	if e.ExpectHash == "" || !slices.ContainsFunc(e.Options, func(o InboxQuestionOption) bool { return o.N == n }) {
		return nil
	}
	choice := strconv.Itoa(n)
	switch kind := deskDecisionKind(e); {
	case kind == layer2DecisionKind && e.Target != "":
		return []string{"answer", e.Target, choice, "--expect", e.ExpectHash, "--by", r.operator}
	case kind == "prompt" && e.Bead != "":
		args := []string{"answer", e.Bead, choice, "--expect", e.ExpectHash}
		if e.Class != nil {
			args = append(args, "--class", strconv.Itoa(*e.Class))
		}
		return append(args, "--by", r.operator)
	case kind == "needs_me" && e.Bead != "" && !strings.HasPrefix(e.Question, "RUN: "):
		return []string{"answer", e.Bead, choice, "--question", "--expect", e.ExpectHash, "--by", r.operator}
	}
	return nil
}

// routeIdleLocked reports a desk with no turn, nothing in flight, queued or
// being steered: an input routed now is the only thing happening. Caller
// holds mu.
func (s *deskDaemon) routeIdleLocked() bool {
	return !s.stopping && !s.busy && !s.compacting &&
		s.inflightInputID == "" && s.inflightRPC == "" && s.activeInputID == "" &&
		len(s.inputQueue) == 0 && s.steer.inputID == ""
}

// admitRouted is input admission's one call into the router. When text is
// a command the router answers and the desk is idle, it records the input
// in flight, starts the command and reports true; otherwise it changes
// nothing and the input takes the ordinary path to the model. A reply
// (replying) is about the message it quotes, whatever its text, so it is
// never a command. Caller holds inputMu, has checked the input is new and
// the daemon is not stopping.
func (s *deskDaemon) admitRouted(inputID, clientID, text, hash, mode string, attachments []DeskAttachmentRef, replying bool) (DeskInputRecord, bool) {
	r := s.opts.Router
	if r == nil || len(attachments) > 0 || replying {
		return DeskInputRecord{}, false
	}
	rt, ok := parseDeskRoute(text)
	if !ok {
		return DeskInputRecord{}, false
	}
	s.mu.Lock()
	idle := s.routeIdleLocked()
	s.mu.Unlock()
	if !idle {
		return DeskInputRecord{}, false
	}
	if rt, ok = r.resolve(rt); !ok {
		return DeskInputRecord{}, false
	}

	// The deliverer holds admission from taking an input off the queue
	// until that input is in flight, and a rotation holds it throughout,
	// so with admission held an empty queue means nothing is on its way to
	// the model. The caller already holds inputMu, which comes after
	// admission, so only try, briefly: an idle pump step lets go at once,
	// and one waiting on inputMu never will, so the input goes to the model.
	if !s.tryAdmission() {
		return DeskInputRecord{}, false
	}
	defer s.admission.Unlock()
	s.mu.Lock()
	if !s.routeIdleLocked() {
		s.mu.Unlock()
		return DeskInputRecord{}, false
	}
	now := time.Now().UTC()
	rec := DeskInputRecord{
		InputID:       inputID,
		ClientID:      clientID,
		Text:          text,
		PayloadSHA256: hash,
		Mode:          mode,
		State:         DeskInputInFlight,
		Generation:    s.meta.Generation,
		SessionID:     s.meta.SessionID,
		AdmittedAt:    now,
		UpdatedAt:     now,
	}
	if err := saveDeskInput(rec); err != nil {
		s.mu.Unlock()
		return DeskInputRecord{}, false
	}
	s.inflightInputID = rec.InputID
	s.wg.Add(1)
	s.mu.Unlock()

	boundedText, trunc := rpcViewBound(text)
	if _, err := s.stream.Append(DeskUIEvent{
		Kind:        DeskUIEventInputAdmitted,
		Generation:  rec.Generation,
		SessionID:   rec.SessionID,
		InputID:     rec.InputID,
		ClientID:    rec.ClientID,
		InputState:  DeskInputAdmitted,
		PayloadHash: rec.PayloadSHA256,
		Role:        "user",
		Text:        boundedText,
		Truncated:   trunc,
	}); err != nil {
		// Undo as the ordinary admission does, and let it try.
		_ = os.Remove(deskDaemonInputPath(rec.InputID))
		s.mu.Lock()
		s.inflightInputID = ""
		s.mu.Unlock()
		s.wg.Done()
		return DeskInputRecord{}, false
	}
	turnID := deskRouteTurnPrefix + rpcID()[:12]
	_, _ = s.stream.Append(DeskUIEvent{
		Kind:        DeskUIEventInputState,
		Generation:  rec.Generation,
		SessionID:   rec.SessionID,
		TurnID:      turnID,
		InputID:     rec.InputID,
		ClientID:    rec.ClientID,
		InputState:  DeskInputInFlight,
		PayloadHash: rec.PayloadSHA256,
		Reason:      deskRouteReason,
	})
	go s.runRoute(rec, rt, turnID)
	return rec, true
}

// tryAdmission takes the admission lock without blocking on it, trying a
// few times over about 5 ms.
func (s *deskDaemon) tryAdmission() bool {
	for i := range 5 {
		if s.admission.TryLock() {
			return true
		}
		if i < 4 {
			time.Sleep(time.Millisecond)
		}
	}
	return false
}

// runRoute runs a routed command, records its output as the turn's reply,
// completes the input and releases the pump.
func (s *deskDaemon) runRoute(rec DeskInputRecord, rt deskRoute, turnID string) {
	defer s.wg.Done()
	ctx, cancel := context.WithTimeout(context.Background(), deskRouteTimeout)
	defer cancel()
	go func() {
		select {
		case <-s.stop:
			cancel()
		case <-ctx.Done():
		}
	}()

	_, _ = s.stream.Append(DeskUIEvent{
		Kind:       DeskUIEventTurnStart,
		Generation: rec.Generation,
		SessionID:  rec.SessionID,
		TurnID:     turnID,
		InputID:    rec.InputID,
		Reason:     deskRouteReason,
		Provider:   deskRouteProvider,
		Model:      deskRouteModel,
	})
	reply, failed, unknown := s.execRoute(ctx, rt)

	s.inputMu.Lock()
	defer s.inputMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if unknown != nil {
		s.holdRouteUncertainLocked(rec.InputID, turnID, unknown, now)
	} else {
		bounded, trunc := rpcViewBound(reply)
		_, _ = s.stream.Append(DeskUIEvent{
			Kind:       DeskUIEventAssistantMessage,
			Generation: rec.Generation,
			SessionID:  rec.SessionID,
			TurnID:     turnID,
			InputID:    rec.InputID,
			Role:       "assistant",
			Text:       bounded,
			Error:      failed,
			Truncated:  trunc,
			Reason:     deskRouteReason,
			Provider:   deskRouteProvider,
			Model:      deskRouteModel,
		})
		s.completeInputLocked(rec.InputID, turnID, now)
		s.noteRoutedExchangeLocked(rec.InputID, reply, now)
	}
	_, _ = s.stream.Append(DeskUIEvent{
		Kind:       DeskUIEventTurnEnd,
		Generation: rec.Generation,
		SessionID:  rec.SessionID,
		TurnID:     turnID,
		InputID:    rec.InputID,
		Reason:     deskRouteReason,
	})
	if s.inflightInputID == rec.InputID {
		s.inflightInputID = ""
	}
	s.signal()
}

// execRoute runs rt. It returns the reply and whether the command failed,
// or a non-nil unknown when it was cut off and its outcome is unknown.
func (s *deskDaemon) execRoute(ctx context.Context, rt deskRoute) (reply string, failed bool, unknown error) {
	if rt.Kind == deskRouteAck {
		res := s.handle(DeskDaemonRequest{Op: "ack", IDs: rt.IDs})
		if !res.OK {
			return res.Error, true, nil
		}
		return formatDeskRouteAcks(res.Acks), false, nil
	}
	out, err := s.opts.Router.run(ctx, rt.Args)
	if cerr := ctx.Err(); cerr != nil {
		return "", false, fmt.Errorf("routed command %q cut off (%w); its outcome is unknown", strings.Join(rt.Args[:min(2, len(rt.Args))], " "), cerr)
	}
	reply = strings.TrimSpace(out)
	if err != nil {
		var exitErr *exec.ExitError
		if reply == "" || !errors.As(err, &exitErr) {
			reply = strings.TrimSpace(reply + "\n" + err.Error())
		}
		return reply, true, nil
	}
	if reply == "" {
		reply = "done"
	}
	return reply, false, nil
}

// formatDeskRouteAcks is `quartermaster desk ack`'s output for acks.
func formatDeskRouteAcks(acks []deskAck) string {
	var lines []string
	for _, a := range acks {
		if a.Already {
			lines = append(lines, a.ID+": already acknowledged")
			continue
		}
		kinds := make([]string, len(a.Kinds))
		for i, k := range a.Kinds {
			kinds[i] = string(k)
		}
		lines = append(lines, "acknowledged "+a.ID+" ("+strings.Join(kinds, ", ")+")")
	}
	return strings.Join(lines, "\n")
}

// holdRouteUncertainLocked holds a routed input whose command was cut off
// for explicit reconciliation, as a prompt whose delivery is unknown is.
// Caller holds inputMu and mu.
func (s *deskDaemon) holdRouteUncertainLocked(inputID, turnID string, cause error, now time.Time) {
	rec, err := loadDeskInput(inputID)
	if err != nil || rec.State != DeskInputInFlight {
		return
	}
	rec.State = DeskInputUncertain
	rec.TurnID = turnID
	rec.UncertainAt, rec.UpdatedAt = now, now
	rec.Error = cause.Error()
	if saveDeskInput(rec) != nil {
		return
	}
	_, _ = s.stream.Append(DeskUIEvent{
		Kind:        DeskUIEventInputState,
		Generation:  rec.Generation,
		SessionID:   rec.SessionID,
		TurnID:      turnID,
		InputID:     rec.InputID,
		ClientID:    rec.ClientID,
		InputState:  DeskInputUncertain,
		PayloadHash: rec.PayloadSHA256,
		Error:       true,
		Notice:      rpcViewRedact(rec.Error),
		Reason:      deskRouteReason,
	})
}

// noteRoutedExchangeLocked carries a routed exchange into the next fresh
// model session as noteExchangeLocked does a model turn's. No model turn
// runs while a routed one does, so the running turn's reply is empty; it
// is kept regardless. Caller holds inputMu and mu.
func (s *deskDaemon) noteRoutedExchangeLocked(inputID, reply string, now time.Time) {
	running := s.disposable.reply
	s.disposable.reply = reply
	s.noteExchangeLocked([]string{inputID}, now)
	s.disposable.reply = running
}
