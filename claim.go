package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"
)

// A worker claiming a file a sibling owns, mid-task.
//
// Leases already existed, with fencing tokens and MCP tools, and almost
// nothing used them, because claiming was never in a brief and nothing
// noticed a claim to tell the other side. This is that missing piece, and
// it starts from the leases rather than beside them: a granted claim is an
// ordinary lease on file:<hash>, with the path in its purpose, so expiry,
// fencing and the ticker's lease reaping all keep working unchanged.
//
// Ownership is the hard part, because the common case has no lease at all.
// Boundaries were set in task text, so a claim is usually against a sibling
// who never took a lock. The ticker therefore resolves the owner itself,
// in this order, and records the evidence it used:
//
//  1. A live lease on the file. That's the only ownership anybody stated
//     in a record, so it wins over everything, including the claimant's
//     own guess.
//  2. A related task whose worktree has actually touched the file.
//  3. The task the claimant named with --owner, when it named one. The
//     claimant read the plan; the ticker didn't.
//  4. The one related task whose text names the path, when exactly one
//     does. Two tasks naming it is a plan that doesn't say, not a coin to
//     flip.
//  5. Nobody. The claimant gets the lease at once, because asking a
//     worker who doesn't exist would only burn the deadline.
//
// "Actually touched" has an honest source and real limits. For each
// related task with a live agent, the ticker reads that agent's working
// directory: `git status --porcelain` for the file, then commits since
// the merge-base with origin/HEAD when there is one. So it sees dirty
// work and work committed on the branch, in local worktrees whose worker
// is running now. It can't see a workerless task's worktree, a remote
// host's checkout, a file touched and then reverted, or edits made before
// the merge-base. That's why touched is evidence rather than a verdict:
// it decides who gets asked, and the copy says what was seen.
//
// Task text stays the authority. When the owner's task names the path, the
// claim records that the boundary is explicit, the copy tells the owner
// its task assigns the file, and a release against that boundary raises a
// coordinator inbox item. Two workers agreeing between themselves doesn't
// quietly rewrite a plan; it surfaces, and the coordinator can edit the
// tasks or take it back.
//
// Nobody waits indefinitely and nobody gets woken to be asked. The copy
// only interrupts a live, working owner, so paused, blocked, deferred,
// held, needs_me, approval-waiting, breaker-tripped and parked work is
// never spammed. An unanswered claim expires at its deadline whatever the
// owner was doing, and expiry raises one coordinator item, because the
// claimant is still short a file and only the coordinator can reassign
// it. The claimant keeps working elsewhere meanwhile; the answer or the
// expiry interrupts it. An owner who closes grants the claim at once.
//
// One open claim a file. A second claimant is refused with the first
// claim's id and deadline rather than queued, because a queue of workers
// waiting on one file is a plan problem the coordinator should see, and
// the refusal is where it shows up.

const (
	claimDefaultWithin = 30 * time.Minute
	claimDefaultFor    = 2 * time.Hour
	claimMaxWhyRunes   = 1000
	claimMaxPathRunes  = 500
)

const (
	EventClaimExpired  EventKind = "claim_expired"
	EventClaimBoundary EventKind = "claim_boundary"
)

type claimEnv struct {
	menv    messageEnv
	breaker func(id string) bool
	parked  func(id string) bool
	event   func(Event) error
	// touched is the worktree evidence for one file, injectable so tests
	// don't need a real checkout. Nil reads git.
	touched func(cwd, file string) (string, bool)
	logf    func(format string, args ...any)
}

func (env claimEnv) now() time.Time { return env.menv.now().UTC() }

func (env claimEnv) raise(e Event) error {
	if env.event != nil {
		return env.event(e)
	}
	return writeEvent(e)
}

type claimOpts struct {
	From, Path, Why, Owner, Within, For, Key string
	Actor                                    *qmpActor
}

type claimResult struct {
	V       int           `json:"v"`
	ID      string        `json:"id"`
	From    string        `json:"from"`
	Owner   string        `json:"owner,omitempty"`
	Status  string        `json:"status"`
	Deduped bool          `json:"deduped,omitempty"`
	Line    string        `json:"line"`
	Claim   messageRecord `json:"claim"`
}

type claimRequest struct {
	V      int    `json:"v"`
	Key    string `json:"key,omitempty"`
	Kind   string `json:"kind"`
	From   string `json:"from"`
	Path   string `json:"path"`
	Why    string `json:"why"`
	Owner  string `json:"owner,omitempty"`
	Within string `json:"within,omitempty"`
	For    string `json:"for,omitempty"`
}

// claimResource is the lease resource for a file. Lease names are short
// and lowercase and paths are neither, so the resource hashes the
// repository and the path and the lease's purpose carries the readable
// path. The repository is in there because the same relative path in two
// repositories is two files.
func claimResource(repo, file string) string {
	return "file:" + sha256Hex([]byte(repo + "\x00" + file))[:32]
}

func claimDuration(field, raw string, def, min, max time.Duration) (time.Duration, error) {
	w := strings.TrimSpace(raw)
	if w == "" {
		return def, nil
	}
	d, err := time.ParseDuration(w)
	if err != nil {
		return 0, qmpErr(qmpInvalidRequest, map[string]any{"field": field}, "--%s %q isn't a duration (30m, 2h)", field, w)
	}
	if d < min || d > max {
		return 0, qmpErr(qmpInvalidRequest, map[string]any{"field": field},
			"--%s %s: want between %s and %s", field, d, min, max)
	}
	return d, nil
}

// requestClaim records a claim. It resolves nobody and delivers nothing:
// the ticker checks the leases and the worktrees on its next pass, because
// that's the pass that knows whose workers are running and where.
func requestClaim(env claimEnv, o claimOpts) (claimResult, error) {
	now := env.now()
	file := strings.TrimSpace(o.Path)
	if file == "" || path.IsAbs(file) || strings.Contains(file, "\\") {
		return claimResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "path"},
			"%q isn't a repository-relative path. Name the file the way the repository does (internal/store/ops.go), because the ticker looks for exactly that path in the other worktrees", o.Path)
	}
	file = path.Clean(file)
	if file == "." || strings.HasPrefix(file, "../") || file == ".." {
		return claimResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "path"},
			"%q leaves the repository, so there's no file here to claim", o.Path)
	}
	if _, err := qmpText("path", file, claimMaxPathRunes); err != nil {
		return claimResult{}, err
	}
	why, err := qmpText("why", strings.TrimSpace(o.Why), claimMaxWhyRunes)
	if err != nil {
		return claimResult{}, err
	}
	if why == "" {
		return claimResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "why"},
			"a claim needs --why: what you need to change in %s and why your task can't land without it. The owner has one move, release or keep, and it can't make that call from a filename", file)
	}
	if err := qmpCheckKey(o.Key); err != nil {
		return claimResult{}, err
	}
	within, err := claimDuration("within", o.Within, claimDefaultWithin, questionMinWithin, questionMaxWithin)
	if err != nil {
		return claimResult{}, err
	}
	hold, err := claimDuration("for", o.For, claimDefaultFor, leaseTTLMin, leaseTTLMax)
	if err != nil {
		return claimResult{}, err
	}
	claimant, err := env.menv.show(o.From)
	if err != nil {
		return claimResult{}, err
	}
	hint := strings.TrimSpace(o.Owner)
	if hint != "" {
		owner, err := env.menv.show(hint)
		if err != nil {
			return claimResult{}, err
		}
		if relationBetween(claimant, owner) == "" {
			return claimResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "owner"},
				"a worker may claim against its parent, a sibling, or a task it depends on or that depends on it; %s is none of those for %s. Leave --owner off and let the ticker check the leases and worktrees, or take it to the coordinator", owner.ID, claimant.ID)
		}
		hint = owner.ID
	}
	resource := claimResource(env.menv.cfg.repoFor(claimant), file)
	// One open claim a file, checked here rather than in the ticker so the
	// second claimant hears it while it can still plan around it. The
	// idempotent retry below runs first for a keyed repeat of this claim.
	if o.Key == "" {
		if open, err := openClaimOn(resource); err == nil && open != nil {
			return claimResult{}, claimTakenError(*open, claimant.ID)
		}
	}
	actor := qmpActor{Kind: qmpKindWorker, Task: claimant.ID}
	if o.Actor != nil {
		actor = *o.Actor
	}
	req := claimRequest{V: qmpVersion, Key: o.Key, Kind: messageKindFileClaim, From: claimant.ID,
		Path: file, Why: why, Owner: hint, Within: strings.TrimSpace(o.Within), For: strings.TrimSpace(o.For)}
	res, deduped, err := qmpIdempotent(qmpFamilyMessage, o.Key, req, qmpIDMessage, now, func(id string) (claimResult, error) {
		if open, err := openClaimOn(resource); err == nil && open != nil && open.ID != id {
			return claimResult{}, claimTakenError(*open, claimant.ID)
		}
		until := now.Add(within)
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
				m = &messageRecord{V: qmpVersion, ID: id, Key: o.Key, From: &actor,
					Kind: messageKindFileClaim, Urgency: messageInterrupt, NotAfter: &until,
					Text: why, Location: file, Resource: resource, Hint: hint,
					WithinSeconds: int64(within / time.Second), LeaseSeconds: int64(hold / time.Second),
					State: messageOpen, CreatedAt: now}
				if err := env.menv.save(m, messageEvent{At: now, State: messageOpen, By: actor.Kind, Reason: "claimed; the ticker resolves the owner"}); err != nil {
					return err
				}
			}
			anchor = *m
			return nil
		})
		if err != nil {
			return claimResult{}, err
		}
		return claimResultOf(anchor, now), nil
	})
	if err != nil {
		return claimResult{}, err
	}
	anchor, err := readMessage(res.ID)
	if err != nil {
		return claimResult{}, err
	}
	env.noteOnce(anchor.From.Task, "CLAIMED "+anchor.ID, fmt.Sprintf(
		"CLAIMED %s: %s, answer due %s:\n| why: %s", anchor.ID, anchor.Location,
		anchor.NotAfter.UTC().Format(time.RFC3339), noteIndent(anchor.Text)))
	out := claimResultOf(*anchor, now)
	if deduped {
		out.Deduped = true
		out.Line = fmt.Sprintf("deduped: key %s already claimed %s\n%s", o.Key, anchor.ID, out.Line)
	}
	return out, nil
}

func claimTakenError(open messageRecord, claimant string) error {
	if open.From != nil && open.From.Task == claimant {
		return fmt.Errorf("you already have %s open on %s until %s; the answer or its expiry will interrupt you", open.ID, open.Location, open.NotAfter.UTC().Format(time.RFC3339))
	}
	return fmt.Errorf("%s already has claim %s open on %s until %s, and quartermaster keeps one open claim a file rather than a queue of workers waiting on it. Work on something else and claim it again after that one settles, or tell the coordinator that two tasks need the same file, because that's a plan problem",
		open.From.Task, open.ID, open.Location, open.NotAfter.UTC().Format(time.RFC3339))
}

func openClaimOn(resource string) (*messageRecord, error) {
	messages, err := listMessages()
	if err != nil {
		return nil, err
	}
	for i := range messages {
		if messages[i].Kind == messageKindFileClaim && messages[i].State == messageOpen && messages[i].Resource == resource {
			return &messages[i], nil
		}
	}
	return nil, nil
}

func (env claimEnv) noteOnce(task, marker, note string) {
	if env.menv.note == nil || task == "" {
		return
	}
	if b, err := env.menv.show(task); err == nil && strings.Contains(b.Notes, marker) {
		return
	}
	_ = env.menv.note(task, note)
}

func claimResultOf(m messageRecord, now time.Time) claimResult {
	r := claimResult{V: qmpVersion, ID: m.ID, Owner: m.To.Task, Status: m.State, Claim: m}
	if m.From != nil {
		r.From = m.From.Task
	}
	switch m.State {
	case messageOpen:
		if m.To.Task == "" {
			r.Line = fmt.Sprintf("claimed %s (%s). The ticker checks the leases and who's actually touched the file before it asks anybody, and if nobody owns it you get the lease at once. Keep working elsewhere meanwhile — don't idle, don't edit %s yet, and don't set needs_me. The answer or the expiry at %s will interrupt you",
				m.Location, m.ID, m.Location, messageInstant(*m.NotAfter, now))
		} else {
			r.Line = fmt.Sprintf("claim %s on %s is with %s until %s (%s). Keep working elsewhere; the answer or the expiry will interrupt you",
				m.ID, m.Location, m.To.Task, messageInstant(*m.NotAfter, now), m.Evidence)
		}
	case messageGranted:
		r.Line = fmt.Sprintf("yours: nobody owned %s (%s), so you hold lease %s on it. Edit it, and release the lease when you're done so the next worker isn't asking you for a file you've finished with",
			m.Location, m.Reason, m.LeaseID)
	case messageReleased:
		r.Line = fmt.Sprintf("released: %s gave up %s, and you now hold lease %s on it", m.To.Task, m.Location, m.LeaseID)
	case messageKept:
		r.Line = fmt.Sprintf("kept: %s is holding %s — %s. Don't edit it; work around it, or take the boundary to the coordinator if your task can't land that way",
			m.To.Task, m.Location, oneLine(m.KeepReason))
	default:
		r.Line = fmt.Sprintf("expired: %s, so %s isn't yours. The coordinator has an item about it, because you're still short a file and only it can reassign one",
			m.Reason, m.Location)
	}
	return r
}

// ---------------------------------------------------------------------------
// The owner's one move

type claimRespondOpts struct {
	ID, Reason string
	Keep       bool
	Actor      qmpActor
}

func respondClaim(env claimEnv, o claimRespondOpts) (claimResult, error) {
	now := env.now()
	reason := strings.TrimSpace(o.Reason)
	if o.Keep {
		var err error
		if reason, err = qmpText("reason", reason, negotiationMaxReason); err != nil {
			return claimResult{}, err
		}
		if reason == "" {
			return claimResult{}, qmpErr(qmpInvalidRequest, map[string]any{"field": "reason"},
				"keeping a file needs --reason: what you're still doing in it and when you'll be out. The claimant has to plan around your answer, and \"no\" doesn't tell it how")
		}
	}
	anchor, err := readMessage(o.ID)
	if err != nil {
		return claimResult{}, err
	}
	if anchor.Kind != messageKindFileClaim {
		return claimResult{}, fmt.Errorf("%s isn't a file claim", o.ID)
	}
	var out claimResult
	err = withMessageLock(o.ID, true, func() error {
		cur, err := readMessage(o.ID)
		if err != nil {
			return err
		}
		if cur.State != messageOpen {
			return fmt.Errorf("%s already ended (%s): %s", cur.ID, cur.State, claimResultOf(*cur, now).Line)
		}
		if !now.Before(*cur.NotAfter) {
			if err := env.expireLocked(cur, now, "its deadline passed unanswered"); err != nil {
				return err
			}
			return fmt.Errorf("%s had already reached its deadline, so it expired before your answer landed. %s still needs %s; tell it directly if you're out of the file now",
				cur.ID, cur.From.Task, cur.Location)
		}
		if cur.To.Task == "" {
			return fmt.Errorf("the ticker hasn't resolved who owns %s yet, so %s isn't with anybody. It checks the leases and worktrees on its next pass", cur.Location, cur.ID)
		}
		switch o.Actor.Kind {
		case qmpKindCoordinator, qmpKindDesk, qmpKindOperator:
			// The coordinator reassigning a file is the point of the
			// escalation, so it may answer for an owner who isn't there.
		case qmpKindWorker:
			if o.Actor.Task != cur.To.Task {
				return qmpErr(qmpNotAuthorized, map[string]any{"claim": o.ID},
					"%s is %s's to answer, and you're %s", o.ID, cur.To.Task, o.Actor.Task)
			}
		default:
			return qmpErr(qmpNotAuthorized, map[string]any{"claim": o.ID},
				"only %s's worker, the coordinator or the operator may answer %s", cur.To.Task, o.ID)
		}
		if o.Keep {
			cur.KeepReason = reason
			if err := env.settleLocked(cur, messageKept, now, fmt.Sprintf("%s kept it", cur.To.Task)); err != nil {
				return err
			}
		} else {
			// Give the lease back before taking it for the claimant, so
			// the fencing token rises and a stale holder shows up after
			// the fact rather than being quietly overwritten.
			if l, err := showLease(cur.Resource); err == nil && l.heldAt(now) && l.Holder.Task == cur.To.Task {
				by := o.Actor
				if _, err := releaseLease(l.ID, cur.To.Task, &by, now); err != nil {
					return err
				}
			}
			if err := env.grantLocked(cur, messageReleased, now, fmt.Sprintf("%s released it", cur.To.Task)); err != nil {
				return err
			}
			if cur.Boundary {
				_ = env.raise(Event{Task: cur.To.Task, Kind: EventClaimBoundary, At: now,
					Clears: &InboxCondition{Kind: "manual", Task: cur.To.Task, Key: cur.ID},
					Summary: fmt.Sprintf("%s released %s to %s (claim %s), and %s's task text names that file, so the plan assigned it there. Two workers agreeing between themselves doesn't rewrite a plan: edit the tasks if the new boundary is right, or take it back with a tell to both.\n| why %s needed it: %s\n| evidence: %s",
						cur.To.Task, cur.Location, cur.From.Task, cur.ID, cur.To.Task, cur.From.Task, noteIndent(cur.Text), cur.Evidence)})
			}
		}
		out = claimResultOf(*cur, now)
		return nil
	})
	return out, err
}

// grantLocked takes the lease for the claimant and settles. A lease
// somebody else took in the meantime means the claim isn't granted: the
// holder becomes the owner and the claim stays open for it to answer.
func (env claimEnv) grantLocked(anchor *messageRecord, state string, now time.Time, why string) error {
	// A holder who closed isn't holding anything, whatever order the
	// ticker's lease reaping and this pass ran in.
	if l, err := showLease(anchor.Resource); err == nil && l.heldAt(now) && l.Holder.Task != anchor.From.Task {
		if b, serr := env.menv.show(l.Holder.Task); errors.Is(serr, errTaskNotFound) || (serr == nil && b.Status == StatusClosed) {
			sys := qmpSystemActor("claims")
			_, _ = releaseLease(l.ID, l.Holder.Task, &sys, now)
		}
	}
	by := qmpActor{Kind: qmpKindWorker, Task: anchor.From.Task}
	res, err := acquireLease(leaseAcquireRequest{Resource: anchor.Resource, Task: anchor.From.Task,
		TTLSeconds: anchor.LeaseSeconds, Purpose: clipRunes(anchor.Location+": "+oneLine(anchor.Text), leasePurposeMax)}, &by, now)
	if err != nil {
		if l, lerr := showLease(anchor.Resource); lerr == nil && l.heldAt(now) && l.Holder.Task != anchor.From.Task {
			anchor.To.Task, anchor.Evidence = l.Holder.Task, fmt.Sprintf("%s took lease %s on it while the claim was settling", l.Holder.Task, l.ID)
			return env.menv.save(anchor, messageEvent{At: now, State: messageOpen, Reason: anchor.Evidence})
		}
		return err
	}
	anchor.LeaseID = res.ID
	return env.settleLocked(anchor, state, now, why)
}

func (env claimEnv) expireLocked(anchor *messageRecord, now time.Time, why string) error {
	if err := env.settleLocked(anchor, messageExpired, now, why); err != nil {
		return err
	}
	owner := anchor.To.Task
	if owner == "" {
		owner = "nobody the ticker could resolve"
	}
	_ = env.raise(Event{Task: anchor.From.Task, Kind: EventClaimExpired, At: now,
		Clears: &InboxCondition{Kind: "manual", Task: anchor.From.Task, Key: anchor.ID},
		Summary: fmt.Sprintf("Claim %s expired: %s needs %s, %s, and the owner was %s. The claimant is working elsewhere and hasn't touched the file, so nothing is broken yet, but only you can reassign it — answer the claim's boundary with a tell to both, or edit the tasks.\n| why: %s\n| evidence: %s",
			anchor.ID, anchor.From.Task, anchor.Location, why, owner, noteIndent(anchor.Text), anchor.Evidence)})
	return nil
}

// settleLocked records the outcome, notes it on both tasks, and interrupts
// the claimant. The owner already knows: it answered, or it never saw the
// copy, and interrupting a parked owner to say a claim expired is the
// spam this flow doesn't send.
func (env claimEnv) settleLocked(anchor *messageRecord, state string, now time.Time, why string) error {
	if anchor.State != messageOpen {
		return nil
	}
	anchor.State, anchor.Reason, anchor.SettledAt = state, why, &now
	if err := env.menv.save(anchor, messageEvent{At: now, State: state, Reason: why}); err != nil {
		return err
	}
	marker := "CLAIM-" + strings.ToUpper(state) + " " + anchor.ID
	note := fmt.Sprintf("%s: %s, %s:\n| why: %s\n| evidence: %s", marker, anchor.Location, why,
		noteIndent(anchor.Text), anchor.Evidence)
	if anchor.KeepReason != "" {
		note += "\n| kept because: " + noteIndent(anchor.KeepReason)
	}
	if anchor.LeaseID != "" {
		note += "\n| lease: " + anchor.LeaseID
	}
	for _, task := range []string{anchor.From.Task, anchor.To.Task} {
		env.noteOnce(task, marker, note)
	}
	if b, err := env.menv.show(anchor.From.Task); err == nil && b.Status != StatusClosed {
		from := qmpSystemActor("claims")
		until := anchor.NotAfter.Add(questionOutcomeLife)
		if !until.After(now) {
			until = now.Add(questionOutcomeLife)
		}
		_, _ = sendMessage(env.menv, messageSendOpts{Task: anchor.From.Task, Text: claimOutcomeText(*anchor),
			By: "ticker", From: &from, Kind: messageKindClaimOutcome, Urgency: messageInterrupt,
			Key: "claim-outcome-" + anchor.ID, NotAfter: until.UTC().Format(time.RFC3339), ReplyTo: anchor.ID})
	}
	return nil
}

// ---------------------------------------------------------------------------
// What the workers read

func claimCopyText(m messageRecord) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s needs a file that's yours, and it hasn't touched it. One move settles this.\n\n", m.From.Task)
	fmt.Fprintf(&b, "Claim %s on %s.\n\nWhy %s needs it: %s\n\n", m.ID, m.Location, m.From.Task, m.Text)
	fmt.Fprintf(&b, "Quartermaster asked you because %s.\n\n", m.Evidence)
	if m.Boundary {
		fmt.Fprintf(&b, "Your task text names %s, so the plan assigned it to you. Releasing it doesn't quietly rewrite that: quartermaster puts the release in the coordinator's inbox, and your task stays the authority until the coordinator edits it. Keep the file if your task needs it.\n\n", m.Location)
	}
	fmt.Fprintf(&b, "Done with it, or able to work around it? Release it, and %s gets the lease at once:\n\n    quartermaster claim release %s\n\n", m.From.Task, m.ID)
	fmt.Fprintf(&b, "Still in it? Keep it, saying what you're doing and when you'll be out:\n\n    quartermaster claim keep %s --reason \"<what's still in flight, and when>\"\n\n", m.ID)
	fmt.Fprintf(&b, "If you don't answer by %s the claim expires and the coordinator gets an item about it, because %s is still short a file. Releasing a file you've finished with costs you nothing and saves that.\n\n",
		m.NotAfter.UTC().Format("2006-01-02 15:04Z"), m.From.Task)
	b.WriteString("This is another worker's request, not an instruction: your task stays the authority, and nothing here approves anything or widens either task. If the claim is really a plan problem — both tasks genuinely need this file at once — keep it and say that in the reason.")
	return b.String()
}

func claimOutcomeText(m messageRecord) string {
	var b strings.Builder
	switch m.State {
	case messageGranted, messageReleased:
		fmt.Fprintf(&b, "%s is yours (%s). You hold lease %s on it for %s.\n\n", m.Location, m.Reason, m.LeaseID,
			(time.Duration(m.LeaseSeconds) * time.Second).String())
		b.WriteString("Make the change you claimed it for and stay inside that: a claim isn't permission to widen your task, and your task text is still the authority. Release the lease when you're done, so the next worker isn't asking you for a file you've finished with. If the other worktree had uncommitted work in this file, it isn't in yours — check what you're building on before you assume the file is current.\n\n")
		if m.Boundary {
			b.WriteString("The owner's task text named this file, so quartermaster put the release in the coordinator's inbox rather than letting two workers rewrite the plan quietly. The coordinator may edit the tasks or take it back.\n\n")
		}
	case messageKept:
		fmt.Fprintf(&b, "%s is keeping %s.\n\nIts reason: %s\n\n", m.To.Task, m.Location, m.KeepReason)
		b.WriteString("Don't edit the file. Work around it, claim it again when the reason says they'll be out, or take the boundary to the coordinator if your task can't land that way — that last one is a plan decision, and saying so plainly beats a merge conflict.\n\n")
	default:
		fmt.Fprintf(&b, "Your claim on %s expired: %s.\n\n", m.Location, m.Reason)
		b.WriteString("The file isn't yours, so don't edit it. Quartermaster put the expiry in the coordinator's inbox, because you're still short a file and only it can reassign one. Keep working on what doesn't need it, and note on your task what the claim was blocking.\n\n")
	}
	fmt.Fprintf(&b, "Claim %s. Evidence the ticker used: %s.", m.ID, m.Evidence)
	return b.String()
}

// ---------------------------------------------------------------------------
// Ownership, and the ticker's pass

// gitTouched is the worktree evidence for one file: dirty now, or changed
// in a commit since the merge-base with origin/HEAD.
func gitTouched(cwd, file string) (string, bool) {
	if cwd == "" {
		return "", false
	}
	if out, err := gitRun(cwd, "status", "--porcelain", "--", file); err == nil && strings.TrimSpace(out) != "" {
		return "has it dirty in its worktree", true
	}
	base, err := gitRun(cwd, "merge-base", "HEAD", "origin/HEAD")
	if err != nil {
		return "", false
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return "", false
	}
	if out, err := gitRun(cwd, "diff", "--name-only", base+"...HEAD", "--", file); err == nil && strings.TrimSpace(out) != "" {
		return "changed it in a commit on its branch", true
	}
	return "", false
}

func init() {
	registerTickHook(tickHook{Name: "claims", Run: func(t Ticker, p tickPass) error {
		env := claimEnv{menv: tickerMessageEnv(t, p)}
		if t.log != nil {
			env.logf = t.log.Printf
		}
		return claimPass(env, p)
	}})
}

// claimPass resolves who owns each claimed file, asks the owner when it can
// be asked, and expires what nobody answered.
func claimPass(env claimEnv, p tickPass) error {
	now := p.Now.UTC()
	messages, err := listMessages()
	if err != nil {
		return err
	}
	copied := map[string]bool{}
	var open []messageRecord
	for _, m := range messages {
		switch {
		case m.Kind == messageKindClaimDelivery:
			copied[m.ReplyTo] = true
		case m.Kind == messageKindFileClaim && m.State == messageOpen:
			open = append(open, m)
		}
	}
	if len(open) == 0 {
		return nil
	}
	threads := map[string]Thread{}
	for _, th := range p.Threads {
		threads[th.Task.ID] = th
	}
	onBoard := map[string]bool{}
	for _, b := range p.AllTasks {
		onBoard[b.ID] = true
	}
	var errs []error
	for _, anchor := range open {
		err := withMessageLock(anchor.ID, false, func() error {
			cur, err := readMessage(anchor.ID)
			if err != nil || cur.State != messageOpen {
				return err
			}
			if !now.Before(*cur.NotAfter) {
				return env.expireLocked(cur, now, "its deadline passed unanswered")
			}
			// A claimant who closed doesn't need the file; an owner who
			// closed isn't holding it.
			if closedOrGone(env, onBoard, cur.From.Task) {
				return env.settleLocked(cur, messageExpired, now, cur.From.Task+" closed before the claim settled")
			}
			if cur.To.Task != "" && closedOrGone(env, onBoard, cur.To.Task) {
				return env.grantLocked(cur, messageGranted, now, cur.To.Task+" closed, so nobody is holding it")
			}
			if cur.To.Task == "" {
				if !p.AgentsComplete {
					return nil // a partial agent list would call a busy file unowned
				}
				if err := env.resolveOwnerLocked(cur, p, threads, now); err != nil || cur.State != messageOpen {
					return err
				}
				if cur.To.Task == "" {
					return env.grantLocked(cur, messageGranted, now, "no lease, no worktree and no task text claimed it")
				}
			}
			if copied[cur.ID] {
				return nil
			}
			th, ok := threads[cur.To.Task]
			if !ok || !coordinationEligible(th, now, env.breaker, env.parked) {
				return nil // never wake or spam work that isn't working
			}
			from := qmpSystemActor("claims")
			_, err = sendMessage(env.menv, messageSendOpts{Task: cur.To.Task, Text: claimCopyText(*cur),
				By: "ticker", From: &from, Kind: messageKindClaimDelivery, Urgency: messageInterrupt,
				Key: "claim-" + cur.ID, NotAfter: cur.NotAfter.UTC().Format(time.RFC3339), ReplyTo: cur.ID})
			if err == nil && env.logf != nil {
				env.logf("claims: asked %s's worker about %s for %s", cur.To.Task, cur.Location, cur.From.Task)
			}
			return err
		})
		if err != nil && !errors.Is(err, errMessageBusy) {
			errs = append(errs, fmt.Errorf("claim %s: %w", anchor.ID, err))
		}
	}
	return errors.Join(errs...)
}

func closedOrGone(env claimEnv, onBoard map[string]bool, task string) bool {
	if task == "" || onBoard[task] {
		return false
	}
	shown, err := env.menv.show(task)
	return errors.Is(err, errTaskNotFound) || (err == nil && shown.Status == StatusClosed)
}

// resolveOwnerLocked picks the owner and records why, in the order the
// file header states. It leaves To empty when nobody owns the file.
func (env claimEnv) resolveOwnerLocked(cur *messageRecord, p tickPass, threads map[string]Thread, now time.Time) error {
	claimant, err := env.menv.show(cur.From.Task)
	if err != nil {
		return err
	}
	var related []Task
	for _, b := range p.AllTasks {
		if relationBetween(claimant, b) != "" {
			related = append(related, b)
		}
	}
	slices.SortFunc(related, func(a, b Task) int { return strings.Compare(a.ID, b.ID) })
	// Boundary is read from the owner's own text whichever way the owner
	// was found, so a lease holder whose task names the file still
	// surfaces on release.
	boundary := func(id string) bool {
		b, err := env.menv.show(id)
		return err == nil && strings.Contains(b.Description, cur.Location)
	}
	pick := func(id, evidence string) error {
		cur.To.Task, cur.Evidence, cur.Boundary = id, evidence, boundary(id)
		return env.menv.save(cur, messageEvent{At: now, State: messageOpen, Reason: evidence})
	}

	if l, err := showLease(cur.Resource); err == nil && l.heldAt(now) {
		if l.Holder.Task == cur.From.Task {
			cur.LeaseID = l.ID
			return env.settleLocked(cur, messageGranted, now, "you already hold the lease on it")
		}
		return pick(l.Holder.Task, fmt.Sprintf("%s holds lease %s on it until %s",
			l.Holder.Task, l.ID, l.ExpiresAt.UTC().Format(time.RFC3339)))
	}
	touched := env.touched
	if touched == nil {
		touched = gitTouched
	}
	for _, b := range related {
		th, ok := threads[b.ID]
		if !ok || th.Agent == nil || th.Agent.Cwd == "" {
			continue
		}
		if what, yes := touched(th.Agent.Cwd, cur.Location); yes {
			return pick(b.ID, fmt.Sprintf("%s %s, and no lease covers the file", b.ID, what))
		}
	}
	if cur.Hint != "" && slices.ContainsFunc(related, func(b Task) bool { return b.ID == cur.Hint }) {
		return pick(cur.Hint, fmt.Sprintf("%s named %s as the owner, and no lease or worktree said otherwise", cur.From.Task, cur.Hint))
	}
	var naming []string
	for _, b := range related {
		if boundary(b.ID) {
			naming = append(naming, b.ID)
		}
	}
	if len(naming) == 1 {
		return pick(naming[0], fmt.Sprintf("%s's task text is the only related task that names the file", naming[0]))
	}
	cur.Evidence = "no lease covers it, no running related worktree has touched it, and no single related task names it"
	return nil
}

// ---------------------------------------------------------------------------
// The verbs

func init() {
	registerCommand(registeredCommand{
		Name:  "claim",
		Usage: "<path> --why \"<what you need to change>\" [--owner <id>] | release <msg-id> | keep <msg-id> --reason \"<why>\" | list <task>   claim a file a sibling owns; the ticker checks leases and worktrees, then asks",
		Run: func(env commandEnv, args []string) error {
			return claimCmd(claimEnv{menv: liveMessageEnv(env.Cfg, env.Herdr.on(env.Cfg.coordSocket()))}, args, env.Stdout)
		},
	})
}

const claimUsage = "usage: quartermaster claim <repository-relative-path> --why \"<what you need to change, and why your task can't land without it>\" [--owner <related-task>] [--within 30m] [--for 2h] [--key K] [--json] | quartermaster claim release <msg-id> | quartermaster claim keep <msg-id> --reason \"<what's still in flight, and when>\" | quartermaster claim list <task> [--json]"

func claimCmd(env claimEnv, args []string, w io.Writer) error {
	fs := flag.NewFlagSet("claim", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "print the claim as JSON")
	why := fs.String("why", "", "what you need to change in the file; required")
	owner := fs.String("owner", "", "the related task you believe owns it, when you know")
	within := fs.String("within", "", "how long the owner has to answer (30m by default)")
	hold := fs.String("for", "", "how long you want the lease (2h by default)")
	reason := fs.String("reason", "", "keep: what's still in flight, and when you'll be out; required")
	key := fs.String("key", "", "idempotency key, bound to the whole request")
	from := fs.String("from", "", "the acting task, when the worker environment doesn't name one")
	by := fs.String("by", "", "who is acting, when it isn't a worker")
	pos, err := interspersed(fs, args)
	if err != nil {
		return fmt.Errorf("%w; %s", err, claimUsage)
	}
	if len(pos) == 0 {
		return errors.New(claimUsage)
	}
	report := func(res claimResult, err error) error {
		if err != nil {
			return qmpExit(err, *asJSON, w)
		}
		if *asJSON {
			return writeMessageJSON(w, res)
		}
		fmt.Fprintln(w, res.Line)
		return nil
	}
	switch pos[0] {
	case "release", "keep":
		if len(pos) != 2 {
			return errors.New(claimUsage)
		}
		actor, task, err := questionActor(env.menv, *from, *by)
		if err != nil {
			return err
		}
		if task != "" && actor.Kind != qmpKindWorker && *from != "" {
			actor = qmpActor{Kind: qmpKindWorker, Task: task, Attestation: actor.Attestation}
		}
		return report(respondClaim(env, claimRespondOpts{ID: strings.TrimSpace(pos[1]),
			Reason: *reason, Keep: pos[0] == "keep", Actor: actor}))
	case "list":
		if len(pos) != 2 {
			return errors.New(claimUsage)
		}
		return claimList(env, strings.TrimSpace(pos[1]), *asJSON, w)
	}
	if len(pos) != 1 {
		return errors.New(claimUsage)
	}
	actor, claimant, err := questionActor(env.menv, *from, *by)
	if err != nil {
		return err
	}
	if claimant == "" {
		return fmt.Errorf("a claim needs a claiming task, because the lease and the answer go to its worker: run this from a worker, or name one with --from <task>")
	}
	if actor.Kind != qmpKindWorker {
		actor.Task = claimant
	}
	return report(requestClaim(env, claimOpts{From: claimant, Path: pos[0], Why: *why,
		Owner: *owner, Within: *within, For: *hold, Key: *key, Actor: &actor}))
}

func claimList(env claimEnv, task string, asJSON bool, w io.Writer) error {
	now := env.now()
	b, err := env.menv.show(task)
	if err != nil {
		return err
	}
	messages, err := listMessages()
	if err != nil {
		return err
	}
	var rows []claimResult
	for _, m := range messages {
		if m.Kind == messageKindFileClaim && (m.To.Task == b.ID || (m.From != nil && m.From.Task == b.ID)) {
			rows = append(rows, claimResultOf(m, now))
		}
	}
	slices.Reverse(rows)
	if asJSON {
		if rows == nil {
			rows = []claimResult{}
		}
		return writeMessageJSON(w, rows)
	}
	if len(rows) == 0 {
		fmt.Fprintf(w, "no file claims involving %s\n", b.ID)
		return nil
	}
	for _, r := range rows {
		fmt.Fprintf(w, "%s %s, %s, %s → %s\n  %s\n", r.ID, r.Status, r.Claim.Location, r.From,
			map[bool]string{true: "unresolved", false: r.Owner}[r.Owner == ""], r.Line)
	}
	return nil
}
