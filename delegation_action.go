package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

// This routing marker can only exclude a delegation from model delivery.
// Neither it, the RPC token, nor anything Desk can send constitutes consent.
const actionCreator = "desk-action"

// The only supported operation is a review. No general verb, argv or release
// runner. Keep the immutable goal descriptive; never parse it into an action.
type delegationAction struct {
	Action     string `json:"action"`
	Target     string `json:"target"`
	Revision   string `json:"revision"`
	Supersedes string `json:"supersedes,omitempty"`
}

var reviewTarget = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}/[a-z0-9][a-z0-9_.-]{0,99}#[1-9][0-9]{0,9}$`)
var reviewHead = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (a delegationAction) valid() bool {
	return a.Action == "approve" && reviewTarget.MatchString(a.Target) && !strings.Contains(a.Target, "..") &&
		reviewHead.MatchString(a.Revision) && a.Revision != strings.Repeat("0", 40) &&
		(a.Supersedes == "" || validDelegationID(a.Supersedes) == nil)
}

func (a delegationAction) goal() string {
	g := fmt.Sprintf("Supervisor only; do not execute or replay: review %s %s at %s", a.Action, a.Target, a.Revision)
	if a.Supersedes != "" {
		g += "; supersedes " + a.Supersedes
	}
	return g
}

func (a delegationAction) matches(d Delegation) bool {
	return a.valid() && d.CreatedBy == actionCreator && d.Key != "" && d.Task == "" && d.Goal == a.goal()
}

// deskActionCmd reserves a keyed request, not an approval. Only the creator
// submits it; even a lost RPC reply is a status lookup, not a second attempt.
func deskActionCmd(cfg Config, env coordinatorCLIEnv, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("desk action", flag.ContinueOnError)
	var keys, old stringListFlag
	fs.Var(&keys, "key", "stable request key (required)")
	fs.Var(&old, "supersedes", "withdraw this queued delegation first")
	pos, err := interspersed(fs, args)
	if err != nil {
		return err
	}
	const usage = "usage: quartermaster desk action approve owner/repo#N <full-head-sha> --key K [--supersedes <dlg-id>]"
	if len(pos) != 3 || len(keys) != 1 || !delegationKeyRE.MatchString(keys[0]) || len(old) > 1 {
		return errors.New(usage)
	}
	a := delegationAction{Action: pos[0], Target: pos[1], Revision: pos[2]}
	if len(old) == 1 {
		if old[0] == "" {
			return errors.New(usage)
		}
		a.Supersedes = old[0]
	}
	if !a.valid() {
		return errors.New(usage)
	}
	caller, err := DeriveWorkCaller(cfg, env.getenv)
	if err != nil {
		return err
	}
	if !cfg.Delegated() || cfg.execBackend() != rpcBackend || layer2Caller(env.getenv) || caller.TaskScope != "" {
		return errors.New("desk action requires a delegated pi-rpc desk or local CLI")
	}
	if err := checkWorkCallerBaseAuth(caller, WorkOpRunSubmit, env.now()); err != nil {
		return err
	}
	d, err := CreateDelegation(DelegationRequest{Key: keys[0], Goal: a.goal(), CreatedBy: actionCreator}, env.now())
	if err != nil {
		return err
	}
	if !a.matches(d) {
		return errDelegationKeyConflict
	}
	if d.Deduped {
		_, err = fmt.Fprintln(out, delegationOutcomeLine(d))
		return err
	}
	if a.Supersedes != "" {
		// Reuse the scoped, queued-only cancellation gate. Two competing
		// replacements cannot both win. Never reopen the old request.
		_, err := CancelWorkRun(WorkCancelRequest{V: qmpVersion, TargetKind: WorkCancelTargetRun,
			TargetID: a.Supersedes, IdempotencyKey: "replace-" + d.ID, Reason: "superseded by " + d.ID},
			WorkWriteOptions{Caller: caller, Now: env.now})
		if err != nil {
			_, _, stopErr := cancelDelegationIfQueued(d.ID, "supersession refused", caller.ActorName, env.now())
			return errors.Join(fmt.Errorf("%s not submitted: %w", d.ID, err), stopErr)
		}
	}
	_, err = coordinatorExecCall(coordinatorExecRequest{Op: "enqueue_action", DelegationID: d.ID, Action: &a})
	if err != nil {
		if errors.Is(err, errCoordinatorExecDown) {
			// No connection was made. Never leave this for a later start.
			_, _, stopErr := cancelDelegationIfQueued(d.ID, "Layer 2 unavailable", caller.ActorName, env.now())
			err = errors.Join(err, stopErr)
		}
		return fmt.Errorf("%s: %w; do not retry; check quartermaster desk status %s", d.ID, err, d.ID)
	}
	_, err = fmt.Fprintf(out, "%s recorded; check quartermaster desk status %s (not confirmation of approval)\n", d.ID, d.ID)
	return err
}

// One authenticated grant is for one immutable delegation. Current must
// independently resolve the target, head, acting identity and policy, including
// skill and autonomy gates. Approve must condition the write on that same
// snapshot and return positive evidence of exactly that review. There is no
// such authenticated review adapter today; only offline tests supply one.
type reviewBinding struct {
	ID               string
	Scope            delegationAction
	Identity, Policy string
}

type reviewGrant struct {
	Binding reviewBinding
	Expires time.Time
}

type reviewGate struct {
	Binding                              reviewBinding
	Allowed, CredentialsReady, HumanOnly bool
}

type reviewAuthority interface {
	VerifyOperatorGrant(id string) (reviewGrant, error)
	Current(id string, scope delegationAction) (reviewGate, error)
	Approve(reviewGrant) (reviewBinding, error)
}

const missingReviewAuthority = "no authenticated single-use review grant verifier and conditional review runner; no action taken"
const uncertainReview = "review outcome unknown; inspect the exact review before proceeding; do not retry"

// A dedicated supervisor path: no main turn, task lane, model prompt or
// restart replay. The connection handler already belongs to s.wg.
func (s *coordinatorExec) enqueueAction(req coordinatorExecRequest, d Delegation) coordinatorExecReply {
	if req.Op != "enqueue_action" || req.Action == nil || !req.Action.matches(d) || req.Goal != "" || req.Task != "" {
		return coordinatorExecReply{Error: "invalid scoped delegation"}
	}
	a := *req.Action
	if a.Supersedes != "" {
		prior, err := GetDelegation(a.Supersedes)
		if err != nil || !prior.Canceled || prior.Summary != "superseded by "+d.ID {
			return coordinatorExecReply{Error: "prior delegation not superseded"}
		}
	}
	// Surface a missing adapter in the initial response, not after a wake.
	if s.opts.Reviews == nil {
		if err := s.finishAction(d.ID, DelegationBlocked, missingReviewAuthority); err != nil {
			return coordinatorExecReply{Error: err.Error()}
		}
		return coordinatorExecReply{Error: missingReviewAuthority}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping || d.State != DelegationQueued {
		return coordinatorExecReply{Error: "supervisor stopping or delegation no longer queued"}
	}
	if s.actions[d.ID] {
		return coordinatorExecReply{OK: true, Deduped: true}
	}
	if len(s.actions) >= coordinatorExecMaxConns {
		return coordinatorExecReply{Error: "too many scoped requests in preflight"}
	}
	if s.actions == nil {
		s.actions = make(map[string]bool)
	}
	s.actions[d.ID] = true
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if err := s.runAction(d.ID, a); err != nil && !errors.Is(err, errDelegationTerminal) {
			s.noteError("action "+d.ID, err)
		}
		s.mu.Lock()
		delete(s.actions, d.ID)
		s.mu.Unlock()
	}()
	return coordinatorExecReply{OK: true}
}

func (s *coordinatorExec) finishAction(id, state, summary string) error {
	_, err := ReplyDelegation(id, DelegationReply{State: state, Summary: summary, By: coordinatorExecActor, actionResult: true}, time.Time{}, s.opts.OnTerminal)
	return err
}

func (s *coordinatorExec) runAction(id string, a delegationAction) error {
	block := func(summary string) error { return s.finishAction(id, DelegationBlocked, summary) }
	d, err := GetDelegation(id)
	if err != nil || d.State != DelegationQueued || !a.matches(d) {
		return err
	}
	auth := s.opts.Reviews
	if auth == nil {
		return block(missingReviewAuthority)
	}
	grant, err := auth.VerifyOperatorGrant(id)
	b := grant.Binding
	if err != nil || b.ID != id || b.Scope != a || strings.TrimSpace(b.Identity) == "" || strings.TrimSpace(b.Policy) == "" || !time.Now().Before(grant.Expires) {
		return block("missing, expired or mismatched authenticated review consent")
	}
	gate, err := auth.Current(id, a)
	if err != nil || gate.Binding != b || !gate.Allowed || !gate.CredentialsReady || gate.HumanOnly {
		return block("review scope, identity or policy changed or a mandatory review gate did not pass")
	}
	// Re-read after slow checks. The queued -> running CAS and work cancel
	// take the same lock. Running is the durable single-use point, even if
	// the process dies before writing a result. Never retry after this line.
	strict, err := GetRunLocal(id, WorkRunOptions{})
	if err != nil || strict.State != DelegationQueued {
		return err
	}
	select {
	case <-s.stop:
		return block("supervisor stopping before review commit")
	default:
	}
	d, won, err := TransitionDelegationIf(id, DelegationQueued, DelegationRunning, "review committed for execution; do not retry", coordinatorExecActor, time.Time{})
	if err != nil || !won {
		return err
	}
	if !a.matches(d) || !time.Now().Before(grant.Expires) {
		return block("review scope changed or consent expired before commit")
	}
	ack, err := auth.Approve(grant)
	if err != nil || ack != b {
		return block(uncertainReview)
	}
	return s.finishAction(id, DelegationDone, "approved review for "+a.Target+" at "+a.Revision)
}
