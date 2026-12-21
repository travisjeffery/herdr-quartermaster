package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// One correction addressed to a plan, rather than N tells.
//
// The sibling digest (siblingdigest.go) carries news sideways between
// workers, and a tell corrects one worker. Neither fits the moment the
// coordinator learns the plan's shared premise was wrong: telling each
// running worker by hand reaches exactly the workers who happen to be
// running, and the worker dispatched tomorrow — the one most likely to
// build against the old premise, because its task was written before the
// correction — never hears it at all.
//
// A broadcast is therefore a durable record addressed to a plan task, not
// a snapshot of recipients. The anchor is a typed message of kind
// plan_broadcast that is never queued for delivery itself, and each
// worker's copy is a broadcast_delivery naming the anchors it carries.
// The ticker resolves who's on the plan on every pass, so a task added to
// the plan later picks up whatever is still current, and a worker
// dispatched later finds the current broadcasts in its brief
// (broadcastBriefSection, wired into workerBrief). Coverage is read back
// from the delivery records rather than kept in a cursor somewhere else,
// which is what makes "what has this task missed" a question the records
// answer on their own.
//
// How long a broadcast stays current is the sender's call, bounded. The
// default is a week, because a correction still true after a week belongs
// in the task text, and thirty days is the ceiling for the same reason.
// A newer broadcast can supersede an older one, and the coordinator or
// the operator can withdraw one outright; either way a copy still waiting
// in the queue is canceled rather than delivered, and the next pass
// re-queues whatever remains current. Expiry needs no pass of its own,
// since currency is a question asked at delivery time.
//
// The labelling is deliberately the opposite grade from a digest. A
// broadcast comes from the coordinator or the operator, so it's a
// correction to act on, not a sibling's say-so — but task text is still
// the authority, and both the message header and the text say the task
// wins a conflict and the worker should say so plainly. The broadcast is
// also written onto the plan task as a note. That note is the durable,
// human-readable copy: a reviewer can see what the plan was told and
// when, a worker whose brief capped the older broadcasts has somewhere
// to read them, and the correction doesn't live only in message records
// nobody browses.
//
// Nothing here waits for an acknowledgement, and nothing blocks on a
// recipient. A plan where nobody is running, nobody returns and the
// broadcast expires is a complete outcome, not a stuck one.

const (
	// broadcastDefaultLife is how long a broadcast stays current when
	// the sender doesn't say. A week covers a plan's ordinary churn —
	// tasks dispatched a few days later, a worker parked over a weekend
	// — without letting a stale correction greet work that has moved on.
	broadcastDefaultLife = 7 * 24 * time.Hour
	// broadcastMaxLife caps what a sender can ask for. A correction that
	// has to hold for a month is a change to the plan, and the plan's
	// task text is where that lives.
	broadcastMaxLife = 30 * 24 * time.Hour
	// broadcastMaxTextRunes caps one correction. It rides in briefs, so
	// it's held far tighter than an ordinary tell: a broadcast is the
	// correction and what it invalidates, not the reasoning behind it.
	broadcastMaxTextRunes = 2000
	// broadcastMaxCarried bounds how many broadcasts one delivery or one
	// brief section prints in full. Anything older is named as a count
	// with a pointer at the plan task's notes, where every broadcast is
	// written anyway. The omitted ones still count as covered, because
	// the worker was told they exist and where they are; dripping them
	// out as later interrupts would be the spam this bound exists to
	// prevent.
	broadcastMaxCarried = 8
)

// broadcastEnv is what broadcasting uses, so tests can stand in for the
// task store and the transports. The message environment carries the
// clock, the config, task shows and notes, and delivery.
type broadcastEnv struct {
	menv    messageEnv
	list    func() ([]Task, error) // every non-closed task
	breaker func(id string) bool
	parked  func(id string) bool
	logf    func(format string, args ...any)
}

func liveBroadcastEnv(cfg Config, h Herdr) broadcastEnv {
	return broadcastEnv{menv: liveMessageEnv(cfg, h), list: Tasks{}.NonClosed}
}

func (env broadcastEnv) now() time.Time { return env.menv.now().UTC() }

// ---------------------------------------------------------------------------
// The plan

// planMembers is every task a broadcast to plan can reach among all: the
// plan task itself and its descendants, however deep. Parent edges are
// the plan's structure; a blocks edge to a task outside the plan doesn't
// pull that task in, because depending on the plan's output isn't being
// on the plan, and the digest already tells a dependent when its
// dependency moves.
func planMembers(plan string, all []Task) map[string]bool {
	children := map[string][]string{}
	for _, b := range all {
		for _, p := range b.parentIDs() {
			children[p] = append(children[p], b.ID)
		}
	}
	members := map[string]bool{plan: true}
	queue := []string{plan}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, child := range children[id] {
			if !members[child] {
				members[child] = true
				queue = append(queue, child)
			}
		}
	}
	return members
}

// planAncestors is task and every task above it among all, nearest first:
// the plans whose broadcasts reach it. A parent that has closed and left
// the list still counts as a plan, since its broadcasts are the ones in
// question; the walk just can't climb past a task it can't see.
func planAncestors(task string, all []Task) []string {
	byID := map[string]Task{}
	for _, b := range all {
		byID[b.ID] = b
	}
	var out []string
	seen := map[string]bool{}
	queue := []string{task}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		if b, ok := byID[id]; ok {
			queue = append(queue, b.parentIDs()...)
		}
	}
	return out
}

// broadcastCurrent reports whether anchor still reaches its plan at now.
// Currency is asked at delivery time rather than maintained by a pass,
// so an expiry needs nobody to notice it.
func broadcastCurrent(m messageRecord, now time.Time) bool {
	return m.Kind == messageKindPlanBroadcast && m.State == messageCurrent &&
		m.NotAfter != nil && now.Before(*m.NotAfter)
}

// currentBroadcasts is every anchor still current at now, oldest first.
func currentBroadcasts(messages []messageRecord, now time.Time) []messageRecord {
	var out []messageRecord
	for _, m := range messages {
		if broadcastCurrent(m, now) {
			out = append(out, m)
		}
	}
	return out
}

// broadcastCoverage is which broadcasts each task has already had, read
// from the delivery records. A queued copy counts, because a second copy
// of the same correction is spam however the first one lands, and so do
// unknown delivery and failure, which must not be retried blind. An
// expired or canceled copy doesn't: nobody saw it, and the broadcast
// pass re-queues whatever is still current.
func broadcastCoverage(messages []messageRecord) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, m := range messages {
		if m.Kind != messageKindBroadcastDelivery {
			continue
		}
		switch m.State {
		case messageQueued, messageDelivered, messageDeliveryUnknown, messageFailed:
		default:
			continue
		}
		if out[m.To.Task] == nil {
			out[m.To.Task] = map[string]bool{}
		}
		for _, id := range m.Broadcasts {
			out[m.To.Task][id] = true
		}
	}
	return out
}

// unseenBroadcasts is the current broadcasts addressed to plans in
// plans that covered doesn't already account for, oldest first.
func unseenBroadcasts(current []messageRecord, plans map[string]bool, covered map[string]bool) []messageRecord {
	var out []messageRecord
	for _, m := range current {
		if plans[m.To.Task] && !covered[m.ID] {
			out = append(out, m)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Sending

// broadcastRequest is what a broadcast's key is bound to. NotAfter is what
// the sender asked for, empty for the default life, so a retry of the
// exact command resolves to the same request instead of conflicting with
// a deadline computed from a later clock.
type broadcastRequest struct {
	V          int      `json:"v"`
	Key        string   `json:"key,omitempty"`
	Kind       string   `json:"kind"`
	Plan       string   `json:"plan"`
	Text       string   `json:"text"`
	NotAfter   string   `json:"not_after,omitempty"`
	Supersedes []string `json:"supersedes,omitempty"`
}

// broadcastOpts is one broadcast as the CLI asks for it.
type broadcastOpts struct {
	Plan, Text, Key, NotAfter, By string
	Supersedes                    []string
}

// broadcastResult is what the verb reports, and what its key replays.
type broadcastResult struct {
	V         int           `json:"v"`
	ID        string        `json:"id"`
	Plan      string        `json:"plan"`
	Status    string        `json:"status"`
	Deduped   bool          `json:"deduped,omitempty"`
	Line      string        `json:"line"`
	Broadcast messageRecord `json:"broadcast"`
}

// broadcastActor is who is broadcasting, refused unless it's the
// coordinator, the desk or the operator. Workers have their own verbs —
// a typed tell to a related task, and FINDING:/INTERFACE: notes the
// digest carries — and those are framed as information on purpose. A
// worker that could broadcast could label its own say-so as a
// coordinator's correction, which is exactly the grade distinction the
// headers exist to keep.
func broadcastActor(env messageEnv, by, verb string) (qmpActor, error) {
	if strings.TrimSpace(by) == "" {
		by = "coordinator"
	}
	actor := qmpLocalActor(env.cfg, env.getenv, by, qmpViaCLI, env.tty)
	switch actor.Kind {
	case qmpKindCoordinator, qmpKindDesk, qmpKindOperator:
		return actor, nil
	case qmpKindWorker:
		return qmpActor{}, qmpErr(qmpNotAuthorized, map[string]any{"from": messageFrom(&actor)},
			"a worker can't %s: a broadcast is a coordinator's or the operator's correction, and its header says so. Tell a related task directly, or mark a note line FINDING: or INTERFACE: and the ticker digests it to the plan", verb)
	}
	return qmpActor{}, qmpErr(qmpNotAuthorized, map[string]any{"from": messageFrom(&actor)},
		"only the coordinator, the desk or the operator may %s, not %s", verb, messageFrom(&actor))
}

// sendBroadcast records one correction addressed to a plan. It delivers
// nothing itself: the ticker resolves who's on the plan on its next pass
// and steers the running workers, which is also what coalesces two
// broadcasts sent a minute apart into one interrupt per worker.
func sendBroadcast(env broadcastEnv, o broadcastOpts) (broadcastResult, error) {
	now := env.now()
	actor, err := broadcastActor(env.menv, o.By, "broadcast to a plan")
	if err != nil {
		return broadcastResult{}, err
	}
	text, err := qmpText("text", strings.TrimSpace(o.Text), broadcastMaxTextRunes)
	if err != nil {
		return broadcastResult{}, err
	}
	if text == "" {
		return broadcastResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "text"}, "nothing to broadcast")
	}
	if err := qmpCheckKey(o.Key); err != nil {
		return broadcastResult{}, err
	}
	var notAfter time.Time
	if strings.TrimSpace(o.NotAfter) != "" {
		if notAfter, err = qmpParseTime("not_after", o.NotAfter); err != nil {
			return broadcastResult{}, err
		}
		switch {
		case !now.Before(notAfter):
			return broadcastResult{}, qmpErr(qmpMessageExpired, map[string]any{"not_after": notAfter, "now": now},
				"--not-after %s has already passed (it is %s); nothing was broadcast", notAfter.Format(time.RFC3339), now.Format(time.RFC3339))
		case notAfter.After(now.Add(broadcastMaxLife)):
			return broadcastResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "not_after"},
				"--not-after %s is more than %s out; a correction that has to hold that long is a change to the plan, so put it in the plan's task text and broadcast a pointer at it", notAfter.Format(time.RFC3339), broadcastMaxLife)
		}
	}
	plan, err := env.menv.show(o.Plan)
	if err != nil {
		return broadcastResult{}, err
	}
	if plan.Status == StatusClosed {
		return broadcastResult{}, fmt.Errorf("%s is closed, so its plan has nobody left to correct; broadcast to a task that's still open", plan.ID)
	}
	supersedes := slices.Clone(o.Supersedes)
	slices.Sort(supersedes)
	supersedes = slices.Compact(supersedes)
	req := broadcastRequest{V: qmpVersion, Key: o.Key, Kind: messageKindPlanBroadcast, Plan: plan.ID,
		Text: text, NotAfter: strings.TrimSpace(o.NotAfter), Supersedes: supersedes}
	res, deduped, err := qmpIdempotent(qmpFamilyMessage, o.Key, req, qmpIDMessage, now, func(id string) (broadcastResult, error) {
		until := notAfter
		if until.IsZero() {
			until = now.Add(broadcastDefaultLife)
		}
		return env.recordBroadcast(id, plan, req, actor, until, now)
	})
	if err != nil {
		return broadcastResult{}, err
	}
	// The note on the plan is ensured outside the idempotent step, so a
	// retry after a crash between the record and the note still writes
	// it, and a deduped retry doesn't write it twice.
	anchor, err := readMessage(res.ID)
	if err != nil {
		return broadcastResult{}, err
	}
	if err := env.ensureBroadcastNote(*anchor); err != nil {
		return broadcastResult{}, fmt.Errorf("%s is recorded and current, but its note on %s couldn't be written: %w", anchor.ID, plan.ID, err)
	}
	out := broadcastResultOf(*anchor, now)
	if deduped {
		out.Deduped = true
		out.Line = fmt.Sprintf("deduped: key %s already broadcast %s to %s\n%s", o.Key, anchor.ID, plan.ID, out.Line)
	}
	return out, nil
}

// recordBroadcast writes the anchor under its lock and supersedes what it
// replaces. It's idempotent per id, as qmpIdempotent needs: a retry
// after a crash finds the anchor and finishes the superseding.
func (env broadcastEnv) recordBroadcast(id string, plan Task, req broadcastRequest, actor qmpActor, until, now time.Time) (broadcastResult, error) {
	// What it supersedes is checked before anything is written, so a bad
	// id refuses the whole broadcast rather than leaving a correction
	// current beside the one it was meant to replace.
	for _, old := range req.Supersedes {
		m, err := readMessage(old)
		if err != nil {
			return broadcastResult{}, err
		}
		if m.Kind != messageKindPlanBroadcast {
			return broadcastResult{}, fmt.Errorf("%s is a %s, not a plan broadcast; --supersedes names broadcasts", old, orDash(m.Kind))
		}
		if m.To.Task != plan.ID {
			return broadcastResult{}, fmt.Errorf("%s was broadcast to %s, not %s; a broadcast supersedes only its own plan's", old, m.To.Task, plan.ID)
		}
		if m.State == messageSuperseded && m.SupersededBy != id {
			return broadcastResult{}, fmt.Errorf("%s was already superseded by %s; supersede that one instead", old, m.SupersededBy)
		}
		if m.State == messageWithdrawn {
			return broadcastResult{}, fmt.Errorf("%s was withdrawn, so there's nothing to supersede", old)
		}
	}
	var anchor messageRecord
	err := withMessageLock(id, true, func() error {
		m, err := readMessage(id)
		if qe, ok := asQMPError(err); ok && qe.Code == qmpNotFound {
			m, err = nil, nil
		}
		if err != nil {
			return err
		}
		if m == nil {
			m = &messageRecord{V: qmpVersion, ID: id, Key: req.Key, To: messageTo{Task: plan.ID}, From: &actor,
				Kind: messageKindPlanBroadcast, Urgency: messageInterrupt, NotAfter: &until, Text: req.Text,
				State: messageCurrent, CreatedAt: now, Supersedes: req.Supersedes}
			if err := env.menv.save(m, messageEvent{At: now, State: messageCurrent, By: actor.Kind}); err != nil {
				return err
			}
		}
		anchor = *m
		return nil
	})
	if err != nil {
		return broadcastResult{}, err
	}
	for _, old := range req.Supersedes {
		if err := env.retireBroadcast(old, messageSuperseded, id, actor, now, "superseded by "+id); err != nil {
			return broadcastResult{}, err
		}
	}
	return broadcastResultOf(anchor, now), nil
}

// retireBroadcast moves an anchor to superseded or withdrawn under its
// lock. Retiring one already in that state, by the same successor, is a
// no-op, which is what makes a retried broadcast safe.
func (env broadcastEnv) retireBroadcast(id, state, by string, actor qmpActor, now time.Time, reason string) error {
	return withMessageLock(id, true, func() error {
		m, err := readMessage(id)
		if err != nil {
			return err
		}
		if m.State == state && (state != messageSuperseded || m.SupersededBy == by) {
			return nil
		}
		m.State, m.Reason = state, reason
		if state == messageSuperseded {
			m.SupersededBy = by
		} else {
			m.CanceledBy = &actor
		}
		return env.menv.save(m, messageEvent{At: now, State: state, Reason: reason, By: actor.Kind})
	})
}

// withdrawBroadcast takes a broadcast back. Any coordinator may, not only
// the one that sent it, because coordinators rotate and a correction
// nobody stands behind shouldn't outlive the session that wrote it.
// Workers who already read it can't unread it, so withdrawing stops
// everyone else and says so.
func withdrawBroadcast(env broadcastEnv, id, by, reason string) (messageRecord, bool, error) {
	now := env.now()
	actor, err := broadcastActor(env.menv, by, "withdraw a broadcast")
	if err != nil {
		return messageRecord{}, false, err
	}
	m, err := readMessage(id)
	if err != nil {
		return messageRecord{}, false, err
	}
	if m.Kind != messageKindPlanBroadcast {
		return messageRecord{}, false, fmt.Errorf("%s isn't a plan broadcast; quartermaster message cancel %s withdraws a queued message", id, id)
	}
	if m.State == messageWithdrawn {
		return *m, true, nil
	}
	if m.State == messageSuperseded {
		return messageRecord{}, false, fmt.Errorf("%s was already superseded by %s; withdraw that one if the correction itself is wrong", id, m.SupersededBy)
	}
	if strings.TrimSpace(reason) == "" {
		reason = "withdrawn by " + messageFrom(&actor)
	}
	if err := env.retireBroadcast(id, messageWithdrawn, "", actor, now, reason); err != nil {
		return messageRecord{}, false, err
	}
	// The plan's notes carry the broadcast, so they carry its withdrawal
	// too; a reviewer reading only the notes shouldn't act on it.
	if env.menv.note != nil {
		_ = env.menv.note(m.To.Task, fmt.Sprintf("BROADCAST WITHDRAWN %s: %s", id, oneLine(reason)))
	}
	out, err := readMessage(id)
	if err != nil {
		return messageRecord{}, false, err
	}
	return *out, false, nil
}

// ensureBroadcastNote writes the broadcast onto its plan task once. The
// text's lines are prefixed, because a correction quoting a FINDING:
// line shouldn't be digested to the plan as if the plan had noted one.
func (env broadcastEnv) ensureBroadcastNote(anchor messageRecord) error {
	if env.menv.note == nil {
		return nil
	}
	if plan, err := env.menv.show(anchor.To.Task); err == nil && strings.Contains(plan.Notes, "BROADCAST "+anchor.ID) {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "BROADCAST %s from %s, current until %s", anchor.ID, messageFrom(anchor.From), anchor.NotAfter.UTC().Format(time.RFC3339))
	if len(anchor.Supersedes) > 0 {
		fmt.Fprintf(&b, ", superseding %s", strings.Join(anchor.Supersedes, ", "))
	}
	b.WriteString(":")
	for line := range strings.SplitSeq(anchor.Text, "\n") {
		b.WriteString("\n| " + line)
	}
	return env.menv.note(anchor.To.Task, b.String())
}

func broadcastResultOf(m messageRecord, now time.Time) broadcastResult {
	r := broadcastResult{V: qmpVersion, ID: m.ID, Plan: m.To.Task, Status: m.State, Broadcast: m}
	switch {
	case broadcastCurrent(m, now):
		r.Line = fmt.Sprintf("broadcast %s to %s, current until %s; the ticker steers the plan's running workers on its next pass, a worker dispatched later finds it in its brief, and a task that joins the plan later picks it up while it's current. It's noted on %s, and nobody has to acknowledge it",
			m.ID, m.To.Task, messageInstant(*m.NotAfter, now), m.To.Task)
		if len(m.Supersedes) > 0 {
			r.Line += fmt.Sprintf("\nIt supersedes %s, whose undelivered copies are canceled rather than delivered.", strings.Join(m.Supersedes, ", "))
		}
	case m.State == messageCurrent:
		r.Status = messageExpired
		r.Line = fmt.Sprintf("expired: %s to %s stopped being current at %s", m.ID, m.To.Task, m.NotAfter.UTC().Format(time.RFC3339))
	case m.State == messageSuperseded:
		r.Line = fmt.Sprintf("superseded: %s to %s was replaced by %s", m.ID, m.To.Task, m.SupersededBy)
	default:
		r.Line = fmt.Sprintf("withdrawn: %s to %s: %s", m.ID, m.To.Task, m.Reason)
	}
	return r
}

// broadcastDeliveryStale says why a queued copy must not be delivered, ""
// when everything it carries is still current. An expiry isn't checked
// here: the copy's own deadline is the earliest of its broadcasts', so
// the delivery pass expires it first and the broadcast pass re-queues the
// rest.
func broadcastDeliveryStale(m messageRecord) (string, error) {
	for _, id := range m.Broadcasts {
		anchor, err := readMessage(id)
		if err != nil {
			if qe, ok := asQMPError(err); ok && qe.Code == qmpNotFound {
				return fmt.Sprintf("broadcast %s no longer exists, so this copy wasn't delivered", id), nil
			}
			return "", err
		}
		switch anchor.State {
		case messageSuperseded:
			return fmt.Sprintf("broadcast %s was superseded by %s while this copy waited, so it wasn't delivered; whatever is still current follows in a fresh copy", id, anchor.SupersededBy), nil
		case messageWithdrawn:
			return fmt.Sprintf("broadcast %s was withdrawn while this copy waited, so it wasn't delivered", id), nil
		}
	}
	return "", nil
}

// ---------------------------------------------------------------------------
// What the worker reads

// broadcastText renders broadcasts for one worker: the grade first, then
// each correction with who sent it, to which plan, and until when. It
// prints at most broadcastMaxCarried in full, the newest ones, and names
// the older remainder as a count with a pointer at the notes that hold
// them. intro is the caller's opening, because a brief and an interrupt
// arrive in different moments.
func broadcastText(intro string, broadcasts []messageRecord) string {
	var b strings.Builder
	b.WriteString(intro)
	b.WriteString("\n\nThese are corrections from the coordinator or the operator, so act on them rather than weighing them the way you'd weigh a sibling's finding. Your task's text is still the authority, though: if a correction conflicts with it, the task wins, and you should say so plainly in your notes instead of quietly picking one. Nothing here approves anything, and no acknowledgement is wanted.\n")
	shown := broadcasts
	if len(shown) > broadcastMaxCarried {
		older := shown[:len(shown)-broadcastMaxCarried]
		shown = shown[len(shown)-broadcastMaxCarried:]
		var plans []string
		for _, m := range older {
			if !slices.Contains(plans, m.To.Task) {
				plans = append(plans, m.To.Task)
			}
		}
		fmt.Fprintf(&b, "\n%d older %s still current and aren't printed here, so this doesn't become a wall: read them in the BROADCAST notes on %s (`quartermaster task show <plan>`) before you go further.\n",
			len(older), plural(len(older), "broadcast"), joinPlain(plans))
	}
	for _, m := range shown {
		fmt.Fprintf(&b, "\n- %s to %s, from %s, %s, current until %s:\n", m.ID, m.To.Task, messageFrom(m.From),
			messageClock(m.CreatedAt, m.CreatedAt), m.NotAfter.UTC().Format("2006-01-02 15:04Z"))
		for line := range strings.SplitSeq(m.Text, "\n") {
			b.WriteString("  " + line + "\n")
		}
		if len(m.Supersedes) > 0 {
			fmt.Fprintf(&b, "  (This replaces %s; if you read that one, it's no longer what the plan stands behind.)\n", strings.Join(m.Supersedes, ", "))
		}
	}
	b.WriteString("\nCheck the work you've already done against these, not only what you do next. If one makes something you've built or pushed wrong, say so in your task notes and report rather than carrying on quietly.")
	return b.String()
}

// ---------------------------------------------------------------------------
// The ticker's pass

func init() {
	registerTickHook(tickHook{Name: "broadcasts", Run: func(t Ticker, p tickPass) error {
		env := broadcastEnv{menv: tickerMessageEnv(t, p)}
		if t.log != nil {
			env.logf = t.log.Printf
		}
		return broadcastPass(env, p)
	}})
}

// broadcastEligible is whether a thread's worker can take a broadcast
// copy now. It keeps the digest's choice, for the digest's reason and one
// more: the anchor is durable, so queueing a copy early would buy nothing
// and would throw away the interrupt, since the delivery pass never
// steers on its own. A paused, blocked, deferred, held, needs_me,
// approval-waiting, breaker-tripped or parked task therefore gets
// nothing queued, and it picks the broadcast up when it returns to work,
// with interrupt urgency, if the broadcast is still current then.
func (env broadcastEnv) broadcastEligible(th Thread, now time.Time) bool {
	return coordinationEligible(th, now, env.breaker, env.parked)
}

// coordinationEligible is that check itself, shared by the flows that
// queue a copy only once a worker is live and working (broadcasts here,
// questions in question.go).
func coordinationEligible(th Thread, now time.Time, breaker, parked func(string) bool) bool {
	if breaker == nil {
		breaker = breakerTripped
	}
	if parked == nil {
		parked = rpcParked
	}
	b := th.Task
	return th.Agent != nil && th.Agent.Status != "blocked" && th.Prompt == nil && !th.HeldWake &&
		b.Status == StatusInProgress &&
		(b.DeferUntil == nil || !b.DeferUntil.After(now)) &&
		!b.HasLabel("hold") && !breaker(b.ID) && !parked(b.ID)
}

// broadcastPass is one ticker pass over the current broadcasts: resolve
// who's on each plan now, and give every eligible worker one copy of
// everything it hasn't seen. One worker failing doesn't stop the rest.
func broadcastPass(env broadcastEnv, p tickPass) error {
	now := p.Now.UTC()
	messages, err := listMessages()
	if err != nil {
		return err
	}
	current := currentBroadcasts(messages, now)
	if len(current) == 0 {
		return nil
	}
	covered := broadcastCoverage(messages)
	// Membership is resolved once per plan the current broadcasts name,
	// from the tasks this pass already listed.
	members := map[string]map[string]bool{}
	for _, m := range current {
		if members[m.To.Task] == nil {
			members[m.To.Task] = planMembers(m.To.Task, p.AllTasks)
		}
	}
	var errs []error
	for _, th := range p.Threads {
		if !env.broadcastEligible(th, now) {
			continue
		}
		plans := map[string]bool{}
		for plan, set := range members {
			if set[th.Task.ID] {
				plans[plan] = true
			}
		}
		unseen := unseenBroadcasts(current, plans, covered[th.Task.ID])
		if len(unseen) == 0 {
			continue
		}
		if err := env.deliverBroadcasts(th.Task, unseen, false); err != nil {
			errs = append(errs, fmt.Errorf("%s: broadcast: %w", th.Task.ID, err))
			continue
		}
		if env.logf != nil {
			env.logf("broadcasts: sent %s's worker %d current broadcast(s) it hadn't seen", th.Task.ID, len(unseen))
		}
	}
	return errors.Join(errs...)
}

// deliverBroadcasts queues one copy of unseen for b's worker with
// interrupt urgency, so a running pi turn is steered at its next
// tool-call boundary and anything that can't be steered waits outside the
// agent for its next rest. The copy's deadline is the earliest of its
// broadcasts': if that one expires while the copy waits, the copy expires
// with it and the next pass re-queues the rest, rather than a worker
// reading a correction past the date its sender stood behind.
func (env broadcastEnv) deliverBroadcasts(b Task, unseen []messageRecord, late bool) error {
	ids := make([]string, len(unseen))
	var lateIDs []string
	until := *unseen[0].NotAfter
	for i, m := range unseen {
		ids[i] = m.ID
		if m.NotAfter.Before(until) {
			until = *m.NotAfter
		}
		if late || (!b.CreatedAt.IsZero() && b.CreatedAt.After(m.CreatedAt)) {
			lateIDs = append(lateIDs, m.ID)
		}
	}
	intro := fmt.Sprintf("Your plan was corrected while you're working on %s.", b.ID)
	if len(unseen) > 1 {
		intro = fmt.Sprintf("Your plan has %d corrections you haven't seen, collected into this one message rather than %d interrupts.", len(unseen), len(unseen))
	}
	from := qmpSystemActor("broadcasts")
	_, err := sendMessage(env.menv, messageSendOpts{
		Task: b.ID, Text: broadcastText(intro, unseen), By: "ticker", From: &from,
		Kind: messageKindBroadcastDelivery, Urgency: messageInterrupt,
		Key: broadcastDeliveryKey(b.ID, ids, until), NotAfter: until.UTC().Format(time.RFC3339),
		Broadcasts: ids, LateBroadcasts: lateIDs,
	})
	return err
}

// broadcastDeliveryKey binds one copy to its recipient, its broadcasts and
// its deadline. A ticker that dies between sending and the next pass
// retries into the queue's dedupe, while a copy re-queued after an expiry
// or a supersede carries a different set and so a different key. A copy
// someone canceled by hand keeps its key, which is deliberate: the
// ticker doesn't override that decision on the next pass.
func broadcastDeliveryKey(task string, ids []string, until time.Time) string {
	parts := append([]string{task, until.UTC().Format(time.RFC3339Nano)}, ids...)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "broadcast-" + hex.EncodeToString(sum[:16])
}

// ---------------------------------------------------------------------------
// The brief

// liveBroadcastBriefSection is broadcastBriefSection against the real
// stores, for the brief renderers.
func liveBroadcastBriefSection(cfg Config, b Task, preview bool) string {
	return broadcastBriefSection(broadcastEnv{menv: liveMessageEnv(cfg, newHerdr()), list: Tasks{}.NonClosed}, b, preview)
}

// broadcastBriefSection is the current broadcasts a dispatched worker's
// first prompt carries, "" when its plan has none. This is the late
// joiner the whole flow exists for: a task written before the correction
// and dispatched after it would otherwise build against the old premise
// with nobody having told it otherwise.
//
// The section prints every current broadcast whether or not a copy was
// already recorded, so a dispatch that fails after rendering its brief
// still briefs the next worker in full. What the recording buys is that
// the ticker doesn't then interrupt that worker with the same correction
// a minute into its first turn. A preview records nothing, since
// `quartermaster brief` writes nothing at all.
//
// It's best effort throughout. A brief that couldn't read the message
// store is still a brief, and the ticker delivers the broadcasts on its
// next pass instead.
func broadcastBriefSection(env broadcastEnv, b Task, preview bool) string {
	now := env.now()
	messages, err := listMessages()
	if err != nil {
		return ""
	}
	current := currentBroadcasts(messages, now)
	if len(current) == 0 || env.list == nil {
		return ""
	}
	all, err := env.list()
	if err != nil {
		return ""
	}
	// The task being dispatched may not be in the list as it stands (its
	// status is moving), so it goes in as the caller has it.
	found := false
	for i := range all {
		if all[i].ID == b.ID {
			all[i], found = b, true
		}
	}
	if !found {
		all = append(all, b)
	}
	plans := map[string]bool{}
	for _, plan := range planAncestors(b.ID, all) {
		plans[plan] = true
	}
	mine := unseenBroadcasts(current, plans, nil)
	if len(mine) == 0 {
		return ""
	}
	intro := "Corrections to your plan, sent before you started:"
	section := "\n\n" + broadcastText(intro, mine) + "\n"
	if !preview {
		unseen := unseenBroadcasts(current, plans, broadcastCoverage(messages)[b.ID])
		if len(unseen) > 0 {
			env.recordBriefDelivery(b, unseen, section, now)
		}
	}
	return section
}

// recordBriefDelivery records that b's brief carried unseen, so the
// ticker leaves that worker alone and the metrics can tell a late joiner
// from a worker who was running. A failure here is not worth failing a
// dispatch over: the worst it costs is one duplicate interrupt.
func (env broadcastEnv) recordBriefDelivery(b Task, unseen []messageRecord, section string, now time.Time) {
	ids := make([]string, len(unseen))
	until := *unseen[0].NotAfter
	for i, m := range unseen {
		ids[i] = m.ID
		if m.NotAfter.Before(until) {
			until = *m.NotAfter
		}
	}
	id, err := qmpNewID(qmpIDMessage)
	if err != nil {
		return
	}
	from := qmpSystemActor("broadcasts")
	delivered := now
	m := messageRecord{V: qmpVersion, ID: id, To: messageTo{Task: b.ID}, From: &from,
		Kind: messageKindBroadcastDelivery, Urgency: messageInterrupt, NotAfter: &until,
		Text: strings.TrimSpace(section), State: messageDelivered, CreatedAt: now,
		DeliveredAt: &delivered, Transport: messageViaBrief,
		Broadcasts: ids, LateBroadcasts: slices.Clone(ids)}
	_ = withMessageLock(id, true, func() error {
		return env.menv.save(&m, messageEvent{At: now, State: messageDelivered, Transport: messageViaBrief})
	})
}

// ---------------------------------------------------------------------------
// The verbs

func init() {
	registerCommand(registeredCommand{
		Name:  "broadcast",
		Usage: "<plan-task> <correction> [--key K] [--not-after RFC3339] [--supersedes msg-id] | withdraw <msg-id> | list <plan-task>   one correction to a whole plan; running workers are steered and a worker dispatched later finds it in its brief",
		Run: func(env commandEnv, args []string) error {
			if len(args) > 0 && args[0] != "withdraw" && args[0] != "list" {
				if err := taskOwnershipFence(env.Getenv, "broadcast", args[0]); err != nil {
					return err
				}
			}
			return broadcastCmd(liveBroadcastEnv(env.Cfg, env.Herdr.on(env.Cfg.coordSocket())), args, env.Stdout)
		},
	})
}

const broadcastUsage = "usage: quartermaster broadcast <plan-task> \"<the correction, and what it invalidates>\" [--key K] [--not-after RFC3339] [--supersedes msg-id]... [--by WHO] [--json] | quartermaster broadcast withdraw <msg-id> [--reason R] [--by WHO] [--json] | quartermaster broadcast list <plan-task> [--json]"

func broadcastCmd(env broadcastEnv, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("broadcast", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "print the broadcast as JSON")
	by := fs.String("by", "coordinator", "who is broadcasting; the coordinator, the desk or the operator")
	key := fs.String("key", "", "idempotency key, bound to the whole request")
	notAfter := fs.String("not-after", "", "when the broadcast stops being current (RFC 3339); a week by default, thirty days at most")
	reason := fs.String("reason", "", "withdraw: why the correction is being taken back")
	var supersedes stringSliceFlag
	fs.Var(&supersedes, "supersedes", "a broadcast this one replaces; repeatable")
	pos, err := interspersed(fs, args)
	if err != nil {
		return fmt.Errorf("%w; %s", err, broadcastUsage)
	}
	switch {
	case len(pos) == 2 && pos[0] == "withdraw":
		m, already, err := withdrawBroadcast(env, strings.TrimSpace(pos[1]), *by, *reason)
		if err != nil {
			return qmpExit(err, *asJSON, w)
		}
		if *asJSON {
			return writeMessageJSON(w, m)
		}
		if already {
			fmt.Fprintf(w, "%s was already withdrawn\n", m.ID)
			return nil
		}
		fmt.Fprintf(w, "withdrew %s to %s; copies still waiting are canceled and no later worker will see it, though a worker who already read it can't unread it — broadcast the correction to it if that matters\n", m.ID, m.To.Task)
		return nil
	case len(pos) == 2 && pos[0] == "list":
		return broadcastList(env, strings.TrimSpace(pos[1]), *asJSON, w)
	case len(pos) == 2:
		res, err := sendBroadcast(env, broadcastOpts{Plan: pos[0], Text: pos[1], Key: *key,
			NotAfter: *notAfter, By: *by, Supersedes: supersedes})
		if err != nil {
			return qmpExit(err, *asJSON, w)
		}
		if *asJSON {
			return writeMessageJSON(w, res)
		}
		fmt.Fprintln(w, res.Line)
		return nil
	}
	return errors.New(broadcastUsage)
}

// broadcastList is a plan's broadcasts and where each one stands, with how
// many workers have had it. The counts come from the delivery records, so
// they can't drift from what was actually delivered.
func broadcastList(env broadcastEnv, plan string, asJSON bool, w io.Writer) error {
	now := env.now()
	b, err := env.menv.show(plan)
	if err != nil {
		return err
	}
	messages, err := listMessages()
	if err != nil {
		return err
	}
	delivered := map[string]int{}
	late := map[string]int{}
	waiting := map[string]int{}
	for _, m := range messages {
		if m.Kind != messageKindBroadcastDelivery {
			continue
		}
		for _, id := range m.Broadcasts {
			switch m.State {
			case messageDelivered:
				delivered[id]++
			case messageQueued:
				waiting[id]++
			}
		}
		if m.State == messageDelivered {
			for _, id := range m.LateBroadcasts {
				late[id]++
			}
		}
	}
	type row struct {
		Broadcast messageRecord `json:"broadcast"`
		Status    string        `json:"status"`
		Delivered int           `json:"delivered"`
		Late      int           `json:"late_joiner_deliveries"`
		Waiting   int           `json:"waiting"`
	}
	var rows []row
	for _, m := range messages {
		if m.Kind == messageKindPlanBroadcast && m.To.Task == b.ID {
			rows = append(rows, row{m, broadcastResultOf(m, now).Status, delivered[m.ID], late[m.ID], waiting[m.ID]})
		}
	}
	if asJSON {
		if rows == nil {
			rows = []row{}
		}
		return writeMessageJSON(w, rows)
	}
	if len(rows) == 0 {
		fmt.Fprintf(w, "no broadcasts to %s\n", b.ID)
		return nil
	}
	for _, r := range rows {
		fmt.Fprintf(w, "%s %s, from %s, until %s; delivered to %d (%d late %s), %d waiting\n  %s\n",
			r.Broadcast.ID, r.Status, messageFrom(r.Broadcast.From),
			r.Broadcast.NotAfter.UTC().Format(time.RFC3339), r.Delivered, r.Late, plural(r.Late, "joiner"),
			r.Waiting, clipRunes(oneLine(r.Broadcast.Text), siblingExcerptRunes))
	}
	return nil
}
