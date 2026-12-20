package main

// A native worker's first start, and recovering one that died during it.
//
// pi buffers a fresh session until its first assistant response, so a
// worker whose startup timed out leaves a status.json naming a session
// file that was never written — the late get_state answer still arrives
// while the supervisor drains pi's stdout on the way out, and the event
// handler records the identity it carries. Refusing every later resume
// over that phantom file wedges the task until someone edits state by
// hand, even though nothing was ever said to the worker and there is no
// conversation to lose. The fences here prove that negative from what a
// prompt always leaves behind, so a resume can start the same session id
// fresh; anything short of that proof keeps refusing, as it always has.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// rpcStartupStateTimeout bounds pi's first get_state. A cold pi under load
// regularly needs just over 30s to answer it — every wedged first start in
// the fleet answered between 30.0s and 31.6s, which looks like an internal
// startup wait expiring rather than CPU pressure alone — so the old 30s
// budget failed exactly the starts that were about to succeed. 90s covers
// that wait plus real load; a pi that still hasn't answered by then is
// treated as hung, and the start stays recoverable either way (below).
// A variable only so tests can shrink it.
var rpcStartupStateTimeout = 90 * time.Second

// rpcStartupWait bounds how long starting a supervisor waits for its socket
// to answer. The socket opens after the first get_state and the guard ping,
// so the wait has to clear the get_state budget with room to spare —
// otherwise dispatch gives up on a supervisor that is about to come up,
// which is the same bug one layer out.
func rpcStartupWait() time.Duration {
	return rpcStartupStateTimeout + 15*time.Second
}

// rpcUnpromptedFirstStart reports whether prev is a plain worker whose
// first start died before any prompt reached it, in either of the shapes
// that leaves:
//
//   - status.json names the session pi never wrote (the get_state answer
//     arrived after the timeout, during the shutdown drain), or wrote as
//     an empty file;
//   - status.json has no session identity at all (pi died or hung before
//     answering get_state).
//
// The proof is what a prompt cannot avoid leaving. Quartermaster writes a
// request receipt before it sends any prompt or steer, so an empty
// requests/ means it admitted none; a turn an extension started would
// still put an agent_start in events.jsonl, so a complete event log with
// no turn in it means none ran. A retention gap breaks that completeness
// — retention prunes agent_start and keeps only responses — so a gapped
// log proves nothing and refuses. Adopted, handed-off and forked workers
// carry a session with content, a rotated worker has the pending-brief
// proof in rpcUnusedRotation instead, and a session seeded from a legacy
// pi transcript lives outside this worker's own sessions/ directory; none
// of those is a first start, and none recovers here.
func rpcUnpromptedFirstStart(id string, w rpcWorker, prev rpcStatus) bool {
	if w.Adoption != nil || w.Handoff != nil || w.Fork != nil {
		return false
	}
	if prev.Task != id || prev.Rotations != 0 || !prev.RunStarted.IsZero() || prev.Suspended != nil {
		return false
	}
	// An unprompted worker whose pi later crashed carries the interrupted
	// error, which is about the process, not a conversation. A dialog or
	// steering error is about the session, so it stays with the operator.
	if prev.Error != "" && prev.Error != rpcInterruptedError {
		return false
	}
	if _, err := os.Stat(rpcSuspendPath(id)); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	sessions := filepath.Join(rpcDir(id), "sessions")
	switch {
	case prev.SessionFile == "" && (prev.SessionID == "" || prev.SessionID == id):
		// No file on record is only a first start when status.json is the
		// launch intent the supervisor itself persisted before starting
		// pi — the original start, or a recovery attempt that died again
		// after clearing the phantom file, which has to stay retryable.
		// A status someone trimmed or wrote by hand doesn't qualify.
		if prev.Phase != "starting" || prev.Generation == "" || prev.Seq <= 0 {
			return false
		}
	case prev.SessionID == id && filepath.Dir(prev.SessionFile) == sessions:
	default:
		return false
	}
	// Every prompt or steer leaves a receipt before it is sent, so any
	// entry here — even an intent whose delivery is unknown — is a
	// conversation that may exist. That state stays fail-closed.
	requests, err := os.ReadDir(filepath.Join(rpcDir(id), "requests"))
	if err != nil || len(requests) != 0 {
		return false
	}
	// No session file at all, bar the empty one status.json names. A file
	// with anything in it, or one nobody can account for, is a transcript.
	entries, err := os.ReadDir(sessions)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if prev.SessionFile == "" || e.Name() != filepath.Base(prev.SessionFile) {
			return false
		}
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
			return false
		}
	}
	return rpcEventsShowNoTurn(id)
}

// rpcEventsShowNoTurn reports whether the worker's event log is complete
// and contains no sign a turn ran or a message was admitted. A malformed
// or torn record, a retention gap, or a missing log all answer false:
// damaged evidence isn't permission to assume the conversation was empty.
func rpcEventsShowNoTurn(id string) bool {
	f, err := os.Open(filepath.Join(rpcDir(id), "events.jsonl"))
	if err != nil {
		return false
	}
	defer f.Close()
	turn := errors.New("event log shows a turn")
	err = readRPCLog(f, func(raw []byte) error {
		var rec rpcRecord
		if json.Unmarshal(raw, &rec) != nil || rec.Type == "" {
			return turn
		}
		switch rec.Type {
		case "agent_start", "turn_start", "message_start", rpcRetentionGap:
			return turn
		case "response":
			// get_state is the only command startup sends. Anything else
			// means someone drove this pi further than a first start.
			if rec.Command != "get_state" {
				return turn
			}
		}
		return nil
	})
	return errors.Is(err, io.EOF)
}

// rpcBriefRecoveredWorker finishes the dispatch a dead first start
// interrupted: the worker is up fresh and has never read its brief, so
// resume sends the brief dispatch would have sent, rendered from the task
// as it stands now and the reservation on disk. It returns the line resume
// reports. A task that isn't in_progress, or one on hold, keeps its idle
// worker and says why — starting work on either isn't resume's call.
func rpcBriefRecoveredWorker(cfg Config, b Task) (string, error) {
	id := b.ID
	// Startup can take a while under load; brief the task as it stands
	// now, not as it stood when resume began.
	if fresh, err := (Tasks{}).Show(id); err == nil {
		b = fresh
	}
	if b.Status != StatusInProgress {
		return fmt.Sprintf("started %s fresh — its first start died before any prompt, so it has no brief yet; the task is %s, so no brief was sent", id, b.Status), nil
	}
	if _, held := isJobHeld(id); held {
		return fmt.Sprintf("started %s fresh — its first start died before any prompt, so it has no brief yet; the task is on hold, so no brief was sent", id), nil
	}
	var w rpcWorker
	if err := rpcLoad(filepath.Join(rpcDir(id), "worker.json"), &w); err != nil {
		return fmt.Sprintf("started %s fresh — its first start died before any prompt; reading its reservation to brief it failed (%v), so tell it what to do", id, err), nil
	}
	role, err := cfg.resolveRoleForTask(b, w.Role)
	if err != nil {
		return fmt.Sprintf("started %s fresh — its first start died before any prompt; resolving its role to brief it failed (%v), so tell it what to do", id, err), nil
	}
	roleInstr, err := loadRoleInstructions(role)
	if err != nil {
		return fmt.Sprintf("started %s fresh — its first start died before any prompt; loading its role instructions to brief it failed (%v), so tell it what to do", id, err), nil
	}
	plan := briefPlan{Branch: w.Branch, Workdir: w.Cwd, RPC: true}
	if !role.Worktree {
		plan.RepoRef = cfg.roleRepoRef(b)
	}
	reqID := "brief-" + rpcID()
	if _, err := rpcClient(id, rpcRequest{Op: "prompt", ID: reqID, Text: workerBrief(cfg, b, role, roleInstr, plan)}); err != nil {
		return "", fmt.Errorf("worker started fresh after a first start that never got a prompt; brief request %s may have been delivered: %w", reqID, err)
	}
	return fmt.Sprintf("started %s fresh and sent its brief — its first start died before any prompt, so there was no conversation to resume; request %s", id, reqID), nil
}
