package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// Task coordinators ([delegated] task_coordinators, off by default): the
// supervisor runs a delegation that names a task in its own short pi RPC
// session, a lane, instead of queueing it behind the main coordinator's
// turn. Lanes for different tasks run at once, up to the cap; a second
// delegation for a task waits until that task's lane ends. The main pi keeps
// delegations with no task, the inbox, recovery and answers notices.
// docs/design/coordinator-per-task.md has the measurements and the design.
//
// A lane starts fresh in <exec>/tasks/sessions with the delegation prompt
// and a short brief, and ends when its turn settles. Its delivery uses the
// same receipt as a delegation to the main pi (pending -> intent ->
// accepted or rejected), with the lane's session as provenance, so restart
// reconciliation and the no-replay rule are unchanged. A lane that ends
// with its delegation still open (no reply, a crash) hands it to the main
// pi as a recovery notice, never a second delivery.
//
// A lease file, <exec>/tasks/<hash>.json, records which task a lane owns and
// its pi's PID while it runs. The supervisor holds the exec lease, so leases
// only matter across a restart: a new supervisor refuses to start while a
// lane pi from the last one is still finishing its turn, as it does for the
// main pi, and clears leases whose pi is gone.
//
// Inbox items about a task whose lane is running are steered into that lane
// and left out of the main pi's wake. A steer the lane never used goes to
// the main pi in a notice of its own once the lane ends.

const (
	maxTaskCoordinators    = 100
	coordinatorExecTaskTag = "[quartermaster.task-coordinator]"
	// coordinatorExecResumeTag opens a resumed lane's prompt.
	coordinatorExecResumeTag = "[quartermaster.task-resume]"
)

func coordinatorExecTasksDir() string { return filepath.Join(coordinatorExecDir(), "tasks") }
func coordinatorExecTaskSessionsDir() string {
	return filepath.Join(coordinatorExecTasksDir(), "sessions")
}
func coordinatorExecTaskLeasePath(task string) string {
	return filepath.Join(coordinatorExecTasksDir(), sha256Hex([]byte(task))[:16]+".json")
}

// execTaskLease is tasks/<hash>.json: the lane that owns a task.
type execTaskLease struct {
	Task         string    `json:"task"`
	DelegationID string    `json:"delegation_id"`
	Generation   string    `json:"generation,omitempty"`
	PID          int       `json:"pid,omitempty"`
	PIDStart     string    `json:"pid_start,omitempty"`
	SessionFile  string    `json:"session_file,omitempty"`
	StartedAt    time.Time `json:"started_at"`
}

func saveTaskLease(l execTaskLease) error {
	if err := rpcPrivateDir(coordinatorExecTasksDir()); err != nil {
		return err
	}
	return rpcSave(coordinatorExecTaskLeasePath(l.Task), l)
}

func removeTaskLease(task string) error {
	err := os.Remove(coordinatorExecTaskLeasePath(task))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// clearTaskLeases removes the leases a previous supervisor left behind. It
// refuses, as for the main pi, while a lane pi it started is still running:
// that pi may still act on its task.
func clearTaskLeases() error {
	entries, err := os.ReadDir(coordinatorExecTasksDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(coordinatorExecTasksDir(), e.Name())
		var l execTaskLease
		if err := rpcLoad(path, &l); err == nil && sameProcess(l.PID, l.PIDStart) {
			return fmt.Errorf("%w: the task coordinator for %s (pi pid %d) may still be working it", errCoordinatorExecRunning, l.Task, l.PID)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// execLane is one running task coordinator. Its fields are guarded by the
// supervisor's mu, except proc and sessionFile, set before the lane runs.
type execLane struct {
	task        string
	delegation  string
	reqID       string
	proc        *rpcProcess
	sessionFile string
	started     time.Time
	busy        bool
	answered    bool // pi answered the delegation prompt
	settled     bool // a turn settled
	dialogs     int
	// pending are inbox items routed here and not yet steered; steering are
	// those in the steer in flight, found in pi's queue by steerKey.
	pending   []InboxItem
	steering  []InboxItem
	steerKey  string
	steerSeen bool
	// resume is the parked delegation a resumed lane picks up, and
	// resumeItems the inbox items its prompt carries; nil for a lane that
	// delivers a queued delegation.
	resume      *Delegation
	resumeItems []InboxItem
	// waitingSince is when the lane's work was ready, for its metrics.
	waitingSince time.Time
	// resources are its task's, for the resource graph.
	resources []string
	ended     chan struct{}
	endOnce   bool
	quotaWait string // "waiting for Claude · resumes Dec 23 00:00", while its model is out
}

// endLocked tells the lane's runner the lane is done.
func (l *execLane) endLocked() {
	if !l.endOnce {
		l.endOnce = true
		close(l.ended)
	}
}

// execLaneStatus is one lane as status reports it.
type execLaneStatus struct {
	Task         string    `json:"task"`
	DelegationID string    `json:"delegation_id"`
	PID          int       `json:"pid,omitempty"`
	SessionFile  string    `json:"session_file,omitempty"`
	StartedAt    time.Time `json:"started_at,omitzero"`
	Busy         bool      `json:"busy"`
	Resumed      bool      `json:"resumed,omitempty"`
	Resources    []string  `json:"resources,omitempty"`
	QuotaWait    string    `json:"quota_wait,omitempty"`
}

func (s *coordinatorExec) laneStatusLocked() []execLaneStatus {
	var out []execLaneStatus
	for _, l := range s.lanes {
		st := execLaneStatus{Task: l.task, DelegationID: l.delegation, SessionFile: l.sessionFile, StartedAt: l.started, Busy: l.busy, Resumed: l.resume != nil, Resources: l.resources, QuotaWait: l.quotaWait}
		if l.proc != nil && l.proc.cmd.Process != nil {
			st.PID = l.proc.cmd.Process.Pid
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Task < out[j].Task })
	return out
}

// lanesOn reports whether task coordinators are enabled.
func (s *coordinatorExec) lanesOn() bool { return s.opts.TaskCoordinators > 0 }

// untaskedLanePrefix keys the lane of a delegation that names no task.
const untaskedLanePrefix = "delegation:"

// laneKey is the lane a queued delegation waits for: its task, or, with
// UntaskedLanes, one of its own. "" sends it to the main pi.
func (s *coordinatorExec) laneKey(d Delegation) string {
	if d.Task == "" && s.lanesOn() && s.opts.UntaskedLanes {
		return untaskedLanePrefix + d.ID
	}
	return d.Task
}

// mainQueueIndexLocked is the index of the first queued delegation the main
// pi takes, or -1. With lanes on, a delegation that names a task waits for
// a lane instead.
func (s *coordinatorExec) mainQueueIndexLocked() int {
	for i, id := range s.queue {
		if !s.lanesOn() || s.queueTask[id] == "" {
			return i
		}
	}
	return -1
}

// startLanes starts a lane for each queued delegation whose task has none,
// oldest first, while the cap allows.
func (s *coordinatorExec) startLanes() {
	if !s.lanesOn() {
		return
	}
	for {
		res := s.resourcesFor(s.waitingTasks())
		s.mu.Lock()
		now := time.Now()
		if s.stopping || len(s.lanes) >= s.opts.TaskCoordinators {
			s.mu.Unlock()
			return
		}
		if hold := laterOf(s.queueHold, s.prefsHold, s.laneHold); now.Before(hold) {
			// The main pi's alarm is armed only while it is idle: a lane
			// waiting out a pause needs its own.
			s.laneAlarmLocked(hold)
			s.mu.Unlock()
			return
		}
		idx := slices.IndexFunc(s.queue, func(id string) bool {
			task := s.queueTask[id]
			if task == "" || s.lanes[task] != nil {
				return false
			}
			owner, _ := s.resourceConflictLocked(task, res[task])
			return owner == ""
		})
		if idx < 0 {
			s.mu.Unlock()
			return
		}
		id := s.queue[idx]
		l := &execLane{task: s.queueTask[id], delegation: id, reqID: "delegation-" + id, resources: res[s.queueTask[id]], ended: make(chan struct{})}
		s.queue = slices.Delete(slices.Clone(s.queue), idx, idx+1)
		s.lanes[l.task] = l
		s.mu.Unlock()
		if !s.startLane(l) {
			// A transient failure: the receipt is still pending. Put it back
			// first in line and retry shortly.
			s.mu.Lock()
			delete(s.lanes, l.task)
			s.queue = append([]string{id}, s.queue...)
			s.laneFailures++
			s.laneHold = time.Now().Add(coordinatorExecBackoff(s.laneFailures))
			s.laneAlarmLocked(s.laneHold)
			s.mu.Unlock()
			return
		}
		s.mu.Lock()
		s.laneFailures = 0
		s.mu.Unlock()
	}
}

func laterOf(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}

// laneAlarmLocked wakes the deliverer at at for the lanes.
func (s *coordinatorExec) laneAlarmLocked(at time.Time) {
	d := max(time.Until(at), 0)
	if s.laneTimer == nil {
		s.laneTimer = time.AfterFunc(d, s.signal)
		return
	}
	s.laneTimer.Reset(d)
}

// rewindForReturnedLocked runs as the supervisor stops, its lanes closed:
// inbox items a lane never used would otherwise be lost with the memory
// that holds them, since the cursor already moved past them. It moves the
// acknowledged cursor back before the earliest, so the next start lists
// them again (with any later items, which is harmless).
func (s *coordinatorExec) rewindForReturnedLocked() {
	items := append(slices.Clone(s.returning), s.returned...)
	if len(items) == 0 {
		return
	}
	earliest := slices.MinFunc(items, func(a, b InboxItem) int { return a.At.Compare(b.At) })
	cur := fmt.Sprintf("%019d", earliest.At.UnixNano()-1)
	if cur >= s.meta.InboxThrough {
		return
	}
	if s.meta.InboxThrough > s.meta.InboxPending {
		s.meta.InboxPending = s.meta.InboxThrough
	}
	s.meta.InboxThrough = cur
	s.returned, s.returning = nil, nil
}

// dropLane forgets a lane that never started.
func (s *coordinatorExec) dropLane(l *execLane) {
	s.mu.Lock()
	if s.lanes[l.task] == l {
		delete(s.lanes, l.task)
	}
	s.mu.Unlock()
}

// startLane starts a task coordinator for l's delegation and prompts it,
// recording intent first, as deliver does for the main pi. It reports
// false for a failure worth retrying, the receipt still pending.
func (s *coordinatorExec) startLane(l *execLane) bool {
	id := l.delegation
	r, err := loadCoordinatorExecReceipt(id)
	if errors.Is(err, fs.ErrNotExist) {
		s.dropLane(l)
		return true
	}
	if err != nil {
		s.noteError("delegation-"+id+": read receipt", err)
		return false
	}
	if r.State != execReceiptPending {
		s.dropLane(l)
		return true
	}
	d, err := GetDelegation(id)
	if errors.Is(err, errDelegationNotFound) || (err == nil && d.Terminal) {
		r.State = execReceiptSkipped
		if err != nil {
			r.Error = err.Error()
		} else {
			r.Error = "delegation already " + d.State
		}
		if err := saveCoordinatorExecReceipt(r); err != nil {
			s.noteError("delegation-"+id+": record skip", err)
			return false
		}
		s.dropLane(l)
		return true
	}
	if err != nil {
		s.noteError("delegation-"+id+": read delegation", err)
		return false
	}
	prefs, ok := s.lanePrefs()
	if !ok {
		return false
	}
	s.mu.Lock()
	generation := s.meta.Generation
	s.mu.Unlock()
	now := time.Now().UTC()
	lease := execTaskLease{Task: l.task, DelegationID: id, Generation: generation, StartedAt: now}
	if err := saveTaskLease(lease); err != nil {
		s.noteError("task coordinator for "+l.task+": record lease", err)
		return false
	}
	p, session, err := s.spawnLane(l)
	if err != nil {
		_ = removeTaskLease(l.task)
		s.noteError("task coordinator for "+l.task+": start pi", err)
		return false
	}
	abandon := func(what string, err error) bool {
		stopRPCAndWait(p)
		_ = removeTaskLease(l.task)
		if err != nil {
			s.noteError(what, err)
		}
		return false
	}
	lease.PID = p.cmd.Process.Pid
	lease.PIDStart = processStartTime(lease.PID)
	lease.SessionFile = session
	if err := saveTaskLease(lease); err != nil {
		return abandon("task coordinator for "+l.task+": record lease", err)
	}
	text := coordinatorExecWakeupPrompt(coordinatorExecLanePrompt(d), prefs, time.Now())
	if d.Task == "" {
		text = coordinatorExecWakeupPrompt(coordinatorExecUntaskedLanePrompt(d), prefs, time.Now())
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return abandon("", nil)
	}
	r.SessionFile, r.Lane = session, l.task
	l.waitingSince = r.QueuedAt
	r.State, r.Hash, r.SentAt, r.Generation = execReceiptIntent, sha256Hex([]byte(text)), time.Now().UTC(), generation
	if err := publishDelegationIntent(&r); err != nil {
		s.mu.Unlock()
		return abandon(l.reqID+": record intent", err)
	}
	if r.State == execReceiptSkipped {
		s.mu.Unlock()
		abandon("", nil)
		s.dropLane(l)
		return true
	}
	l.proc, l.sessionFile, l.started = p, session, now
	s.lanesWG.Add(1)
	s.mu.Unlock()
	go s.runLane(l, text)
	return true
}

// lanePrefs reloads the operator preferences for a lane's prompt, failing
// closed as the main pi's wakes do.
func (s *coordinatorExec) lanePrefs() (OperatorPrefs, bool) {
	s.mu.Lock()
	requireCfg := s.opts.RequireOperatorPrefs || s.sawConfig
	s.mu.Unlock()
	prefs, err := reloadOperatorPrefsForRun(time.Now().UTC(), operatorPrefsLoadOpts{
		RequireConfig:                   requireCfg,
		RequireConfigIfPreviouslyLoaded: true,
		SyncCoordinatorDir:              true,
		CoordinatorDir:                  s.opts.Dir,
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.prefsRefusals++
		s.prefsHold = time.Now().Add(coordinatorExecBackoff(s.prefsRefusals))
		s.meta.Error = sanitizeOperatorPrefError(err)
		_ = s.saveLocked()
		return OperatorPrefs{}, false
	}
	if prefs.HasConfig {
		s.sawConfig = true
	}
	return prefs, true
}

// spawnLane starts a lane's pi in a fresh session and asks it which session
// that is.
func (s *coordinatorExec) spawnLane(l *execLane) (*rpcProcess, string, error) {
	args := append(slices.Clone(s.opts.Args), "--mode", "rpc", "--session-dir", coordinatorExecTaskSessionsDir())
	cmd := exec.Command(s.opts.Command[0], append(slices.Clone(s.opts.Command[1:]), args...)...)
	env := s.opts.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Dir = s.opts.Dir
	cmd.Env = append(slices.Clone(env), "QUARTERMASTER_COORDINATOR_TASK="+l.task)
	p, err := startRPC(cmd, nil, s.stderr, s.laneObserver(l))
	if err != nil {
		return nil, "", err
	}
	rec, err := p.call("lane-state-"+rpcID(), "get_state", nil, s.opts.StartTimeout)
	var st struct {
		SessionFile string `json:"sessionFile"`
	}
	if err == nil {
		err = json.Unmarshal(rec.Data, &st)
	}
	if err == nil && st.SessionFile == "" {
		err = errors.New("pi did not identify its session")
	}
	if err != nil {
		stopRPCAndWait(p)
		return nil, "", err
	}
	return p, st.SessionFile, nil
}

func stopRPCAndWait(p *rpcProcess) {
	p.stop()
	<-p.exited
	<-p.drained
}

// runLane prompts the lane and closes it once the turn is over or its pi
// exits.
func (s *coordinatorExec) runLane(l *execLane, text string) {
	defer s.lanesWG.Done()
	if _, err := l.proc.call(l.reqID, "prompt", map[string]any{"message": text, "streamingBehavior": "followUp"}, rpcCommandTimeout); err != nil {
		s.noteError(l.reqID, err)
	}
	select {
	case <-l.ended:
	case <-l.proc.done:
	}
	s.resumeLaneAfterModelDeath(l) // quotaresume.go
	s.closeLane(l)
}

// closeLane ends a lane: it takes back a steer the turn never used, stops
// pi, settles an ambiguous delivery against the lane's session, releases
// the task, and hands a delegation still open to the main pi.
func (s *coordinatorExec) closeLane(l *execLane) {
	p, id := l.proc, l.delegation
	s.mu.Lock()
	// Ended first, so routeInbox and steerLanes no longer pick this lane.
	l.endLocked()
	key, steering := l.steerKey, l.steering
	returned := l.pending
	if l.resume != nil && !l.answered {
		// pi never took the resume prompt, so the items in it go back too.
		returned = append(returned, l.resumeItems...)
	}
	l.pending, l.steering, l.steerKey, l.resumeItems = nil, nil, "", nil
	s.mu.Unlock()
	if key != "" {
		var cleared struct {
			Steering []string `json:"steering"`
		}
		rec, err := p.call("steer-clear-"+rpcID(), "clear_queue", nil, rpcCommandTimeout)
		if err == nil {
			err = json.Unmarshal(rec.Data, &cleared)
		}
		if err != nil || steerListed(cleared.Steering, key) {
			returned = append(steering, returned...)
		}
	}
	stopRPCAndWait(p)

	finalize := false
	r, rerr := loadCoordinatorExecReceipt(id)
	if rerr == nil && r.State == execReceiptIntent && sessionHasDelegation(l.sessionFile, id) {
		r.State, r.Disposition, r.AnsweredAt = execReceiptAccepted, "recovered", time.Now().UTC()
		if err := saveCoordinatorExecReceipt(r); err != nil {
			s.noteError("apply "+id, err)
		} else {
			finalize = !r.Applied
		}
	}
	var handBack *Delegation
	if rerr == nil && (r.State == execReceiptIntent || r.State == execReceiptAccepted) {
		if d, err := GetDelegation(id); err == nil && !d.Terminal && d.State != DelegationParked {
			handBack = &d
		}
	}
	_ = removeTaskLease(l.task)
	ended := time.Now()
	run := newTaskCoordinatorRun(l, ended)
	run.HandedBack = handBack != nil
	if d, err := GetDelegation(id); err == nil {
		run.Outcome = d.State
	}
	if err := appendTaskCoordinatorRun(run); err != nil {
		s.noteError("task coordinator for "+l.task+": record metrics", err)
	}
	s.mu.Lock()
	if s.lanes[l.task] == l {
		delete(s.lanes, l.task)
	}
	s.laneEnded[l.task] = ended
	if finalize {
		s.finalized = append(s.finalized, id)
	}
	s.returned = append(s.returned, returned...)
	if handBack != nil && !slices.ContainsFunc(s.recovery, func(d Delegation) bool { return d.ID == id }) {
		s.recovery = append(s.recovery, *handBack)
	}
	s.mu.Unlock()
	s.signal()
}

// laneObserver is a lane pi's record observer: it stamps the record into the
// supervisor's transcript with the lane's task and follows the turn.
func (s *coordinatorExec) laneObserver(l *execLane) func([]byte, rpcRecord) error {
	return func(raw []byte, rec rpcRecord) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		now := time.Now().UTC()
		if rec.Type != "message_update" && rec.Type != "tool_execution_update" && s.transcript != nil && len(raw) > 1 {
			stamp, _ := json.Marshal(struct {
				At   time.Time `json:"at"`
				Task string    `json:"task"`
			}{now, l.task})
			line := append([]byte(`{"_quartermaster":`), stamp...)
			line = append(line, ',')
			line = append(line, raw[1:]...)
			if _, err := s.transcript.Write(append(line, '\n')); err == nil {
				s.rotateTranscriptLocked()
			}
		}
		switch rec.Type {
		case "agent_start":
			l.busy = true
			s.signal()
		case "agent_settled":
			l.busy, l.settled = false, true
			if l.answered {
				l.endLocked()
			}
		case "queue_update":
			s.observeLaneSteerLocked(l, raw)
		case "response":
			if rec.Command != "prompt" || rec.ID != l.reqID {
				return nil
			}
			var disp struct {
				Disposition string `json:"disposition"`
			}
			_ = json.Unmarshal(rec.Data, &disp)
			if l.resume != nil {
				// Not a delivery: the delegation was delivered before it
				// parked. A refused prompt hands its items to the main pi.
				if !rec.Success {
					s.returned = append(s.returned, l.resumeItems...)
				}
				l.resumeItems = nil
				l.answered = true
				if !rec.Success || disp.Disposition == "handled" || l.settled {
					l.endLocked()
				}
				s.signal()
				return nil
			}
			err := s.delegationAnswerLocked(l.delegation, rec, disp.Disposition, now)
			l.answered = true
			if !rec.Success || disp.Disposition == "handled" || l.settled {
				l.endLocked()
			}
			s.signal()
			return err
		case "extension_ui_request":
			switch rec.Method {
			case "confirm", "select", "input", "editor":
				l.dialogs++
				p, dlg, session := l.proc, layer2DialogOf(raw), l.sessionFile
				s.wg.Add(1)
				go func() {
					defer s.wg.Done()
					resp := s.resolveDialog(rec.ID, session, dlg)
					if p != nil {
						_ = p.write(resp)
					}
					s.mu.Lock()
					l.dialogs--
					s.mu.Unlock()
					s.signal()
				}()
			}
		}
		return nil
	}
}

// observeLaneSteerLocked follows a lane's steering queue as
// observeSteerQueueLocked does the main pi's.
func (s *coordinatorExec) observeLaneSteerLocked(l *execLane, raw []byte) {
	if l.steerKey == "" {
		return
	}
	var q struct {
		Steering []string `json:"steering"`
	}
	if json.Unmarshal(raw, &q) != nil {
		return
	}
	if steerListed(q.Steering, l.steerKey) {
		l.steerSeen = true
		return
	}
	if l.steerSeen {
		l.steering, l.steerKey, l.steerSeen = nil, "", false
		s.signal()
	}
}

// inboxItemKey identifies an inbox item across reads.
func inboxItemKey(it InboxItem) string {
	if it.File != "" {
		return it.File
	}
	return fmt.Sprintf("%019d/%s/%s", it.At.UnixNano(), it.Task, it.Kind)
}

// routeInbox hands each running lane the new inbox items about its task
// and marks them routed, so the main pi's wake leaves them out. With
// ResumeParked, items about a task that has no lane but has a parked
// delegation start a lane that resumes it, carrying them in its prompt.
// Items the inbox can't be read for stay with the main pi.
func (s *coordinatorExec) routeInbox() {
	s.mu.Lock()
	from := max(s.routedThrough, s.meta.InboxThrough)
	through := s.inboxPending
	resume := s.lanesOn() && s.opts.ResumeParked
	if (len(s.lanes) == 0 && !resume) || through <= from {
		s.mu.Unlock()
		return
	}
	read := s.opts.ReadInbox
	if read == nil {
		read = readInbox
	}
	s.mu.Unlock()
	items, err := read()
	if err != nil {
		return
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].At.Before(items[j].At) })
	routable := func(it InboxItem) (string, bool) {
		at := fmt.Sprintf("%019d", it.At.UnixNano())
		return at, at > from && at <= through && it.Task != "" && it.Kind != EventCoordinatorExecDown
	}
	var parked map[string]Delegation
	var res map[string][]string
	if resume {
		parked = s.parkedFor(items, routable)
		if len(parked) > 0 {
			res = s.resourcesFor(slices.Collect(maps.Keys(parked)))
		}
	}
	s.mu.Lock()
	if through <= s.routedThrough {
		s.mu.Unlock()
		return
	}
	now := time.Now()
	var resumes []*execLane
	for _, it := range items {
		at, ok := routable(it)
		if !ok {
			continue
		}
		l := s.lanes[it.Task]
		switch {
		case l == nil:
			d, ok := parked[it.Task]
			if !ok || !s.canResumeLocked(it.Task, now) {
				continue
			}
			if owner, _ := s.resourceConflictLocked(it.Task, res[it.Task]); owner != "" {
				continue
			}
			l = &execLane{task: it.Task, delegation: d.ID, reqID: "resume-" + d.ID + "-" + rpcID(), resume: &d, waitingSince: it.At, resources: res[it.Task], ended: make(chan struct{})}
			s.lanes[l.task] = l
			resumes = append(resumes, l)
			l.resumeItems = append(l.resumeItems, it)
		case slices.Contains(resumes, l):
			l.resumeItems = append(l.resumeItems, it)
		case l.proc == nil || l.endOnce:
			continue
		default:
			l.pending = append(l.pending, it)
		}
		s.routedAway[inboxItemKey(it)] = at
	}
	s.routedThrough = through
	for k, at := range s.routedAway {
		if at <= s.meta.InboxThrough {
			delete(s.routedAway, k)
		}
	}
	s.mu.Unlock()
	for _, l := range resumes {
		s.startResumeLane(l)
	}
}

// resumeCooldown is how long after a task's lane closes before inbox items
// about it may resume it, so a lane whose own last actions raise items
// cannot restart itself in a loop. Items in that window go to the main pi.
// A variable for tests.
var resumeCooldown = time.Minute

// canResumeLocked reports whether a lane may start now to resume a parked
// delegation on task: there is room under the cap, no pause holds lanes
// back, the task's last lane closed long enough ago, and no queued
// delegation is waiting for the task (it takes the next lane itself).
func (s *coordinatorExec) canResumeLocked(task string, now time.Time) bool {
	if s.stopping || len(s.lanes) >= s.opts.TaskCoordinators {
		return false
	}
	if now.Before(laterOf(s.queueHold, s.prefsHold, s.laneHold)) {
		return false
	}
	if ended, ok := s.laneEnded[task]; ok && now.Sub(ended) < resumeCooldown {
		return false
	}
	return !slices.ContainsFunc(s.queue, func(id string) bool { return s.queueTask[id] == task })
}

// parkedFor finds, for each task among the routable items that has no lane,
// its parked delegation, the most recently updated if there are several. It
// reads the delegations only when some item needs one.
func (s *coordinatorExec) parkedFor(items []InboxItem, routable func(InboxItem) (string, bool)) map[string]Delegation {
	want := map[string]bool{}
	s.mu.Lock()
	for _, it := range items {
		if _, ok := routable(it); ok && s.lanes[it.Task] == nil {
			want[it.Task] = true
		}
	}
	s.mu.Unlock()
	if len(want) == 0 {
		return nil
	}
	ds, err := ActiveDelegations()
	if err != nil {
		s.noteError("resume parked delegations: list delegations", err)
		return nil
	}
	out := map[string]Delegation{}
	for _, d := range ds {
		if d.State != DelegationParked || !want[d.Task] {
			continue
		}
		if cur, ok := out[d.Task]; !ok || d.UpdatedAt.After(cur.UpdatedAt) {
			out[d.Task] = d
		}
	}
	return out
}

// startResumeLane starts a task coordinator for l's parked delegation and
// prompts it with the delegation, its last checkpoint and the new items.
// The delegation was delivered before it parked, so there is no receipt to
// move. If the lane can't start, its items go to the main pi.
func (s *coordinatorExec) startResumeLane(l *execLane) {
	fail := func(what string, err error) {
		if err != nil {
			s.noteError(what, err)
		}
		s.mu.Lock()
		if s.lanes[l.task] == l {
			delete(s.lanes, l.task)
		}
		s.returned = append(s.returned, l.resumeItems...)
		l.resumeItems = nil
		if err != nil {
			s.laneFailures++
			s.laneHold = time.Now().Add(coordinatorExecBackoff(s.laneFailures))
			s.laneAlarmLocked(s.laneHold)
		}
		s.mu.Unlock()
		s.signal()
	}
	// An earlier resume in the same pass may have failed and set a pause.
	s.mu.Lock()
	held := time.Now().Before(s.laneHold)
	s.mu.Unlock()
	if held {
		fail("", nil)
		return
	}
	prefs, ok := s.lanePrefs()
	if !ok {
		fail("", nil)
		return
	}
	s.mu.Lock()
	generation := s.meta.Generation
	s.mu.Unlock()
	now := time.Now().UTC()
	lease := execTaskLease{Task: l.task, DelegationID: l.delegation, Generation: generation, StartedAt: now}
	if err := saveTaskLease(lease); err != nil {
		fail("task coordinator for "+l.task+": record lease", err)
		return
	}
	p, session, err := s.spawnLane(l)
	if err != nil {
		_ = removeTaskLease(l.task)
		fail("task coordinator for "+l.task+": start pi", err)
		return
	}
	lease.PID = p.cmd.Process.Pid
	lease.PIDStart = processStartTime(lease.PID)
	lease.SessionFile = session
	if err := saveTaskLease(lease); err != nil {
		stopRPCAndWait(p)
		_ = removeTaskLease(l.task)
		fail("task coordinator for "+l.task+": record lease", err)
		return
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		stopRPCAndWait(p)
		_ = removeTaskLease(l.task)
		fail("", nil)
		return
	}
	text := coordinatorExecWakeupPrompt(coordinatorExecResumePrompt(*l.resume, l.resumeItems), prefs, time.Now())
	l.proc, l.sessionFile, l.started = p, session, now
	s.laneFailures = 0
	s.lanesWG.Add(1)
	s.mu.Unlock()
	go s.runLane(l, text)
}

// steerLanes steers each lane's routed items into its running turn, one
// steer in flight per lane. A steer pi refuses goes to the main pi.
func (s *coordinatorExec) steerLanes() {
	type send struct {
		l          *execLane
		key, text  string
		items      []InboxItem
		proc       *rpcProcess
		reqThrough string
	}
	var sends []send
	s.mu.Lock()
	for _, l := range s.lanes {
		if l.proc == nil || !l.busy || l.endOnce || l.steerKey != "" || l.dialogs > 0 || len(l.pending) == 0 {
			continue
		}
		items := l.pending
		l.pending = nil
		through := fmt.Sprintf("%019d", items[len(items)-1].At.UnixNano())
		text := coordinatorExecInboxDeltaPrompt(through, items, 0)
		key, _, _ := strings.Cut(text, "\n")
		l.steering, l.steerKey, l.steerSeen = items, key, false
		sends = append(sends, send{l: l, key: key, text: text, items: items, proc: l.proc, reqThrough: through})
	}
	s.mu.Unlock()
	for _, x := range sends {
		if _, err := x.proc.call("steer-lane-"+x.reqThrough+"-"+rpcID(), "steer", map[string]any{"message": x.text}, rpcCommandTimeout); err == nil {
			continue
		}
		s.mu.Lock()
		if x.l.steerKey == x.key && !x.l.steerSeen {
			x.l.steering, x.l.steerKey = nil, ""
			s.returned = append(s.returned, x.items...)
		}
		s.mu.Unlock()
		s.signal()
	}
}

// filterRoutedLocked drops the items routed to a lane from a main pi wake,
// counting them.
func (s *coordinatorExec) filterRoutedLocked(items []InboxItem) ([]InboxItem, int) {
	if len(s.routedAway) == 0 {
		return items, 0
	}
	kept := make([]InboxItem, 0, len(items))
	for _, it := range items {
		if _, ok := s.routedAway[inboxItemKey(it)]; !ok {
			kept = append(kept, it)
		}
	}
	return kept, len(items) - len(kept)
}

// laneOwnersLocked is the line a main pi inbox wake carries while lanes
// run, naming the tasks they own.
func (s *coordinatorExec) laneOwnersLocked() string {
	if len(s.lanes) == 0 {
		return ""
	}
	var owned []string
	for _, st := range s.laneStatusLocked() {
		owned = append(owned, st.Task+" ("+st.DelegationID+")")
	}
	return fmt.Sprintf("Task coordinators own %s; leave those tasks to them.\n", strings.Join(owned, ", "))
}

// takeReturnedLocked prepares the notice for inbox items a lane ended
// without using, when there are any and inbox notices are not paused.
func (s *coordinatorExec) takeReturnedLocked(now time.Time) (reqID, text string) {
	if len(s.returned) == 0 || len(s.returning) > 0 || now.Before(s.inboxHold) {
		return "", ""
	}
	items := s.returned
	s.returned = nil
	sort.SliceStable(items, func(i, j int) bool { return items[i].At.Before(items[j].At) })
	s.returning = items
	s.returnSends++
	through := fmt.Sprintf("%019d", items[len(items)-1].At.UnixNano())
	return fmt.Sprintf("returned-%s-%d", s.meta.Generation, s.returnSends), coordinatorExecInboxDeltaPrompt(through, items, 0)
}

// returnedAnswerLocked records pi's answer on a returned-items notice:
// refused, the items wait out the inbox pause and go again.
func (s *coordinatorExec) returnedAnswerLocked(ok bool, now time.Time) {
	items := s.returning
	s.returning = nil
	if ok {
		s.inboxRefusals = 0
		return
	}
	s.returned = append(items, s.returned...)
	s.inboxRefusals++
	s.inboxHold = now.Add(coordinatorExecBackoff(s.inboxRefusals))
}

// coordinatorExecLanePrompt is a lane's prompt: the delegation, as the main
// pi would get it, and a brief on being a task coordinator.
func coordinatorExecLanePrompt(d Delegation) string {
	var b strings.Builder
	b.WriteString(coordinatorExecDelegationPrompt(d))
	fmt.Fprintf(&b, "\n%s You are the task coordinator for %s: a short session for this delegation only, running beside the main background coordinator and other task coordinators.\n", coordinatorExecTaskTag, d.Task)
	b.WriteString("- Act only on this task, its PRs and its workers. Leave every other task to the main coordinator.\n")
	b.WriteString("- Hand implementation, investigation and review to workers (`quartermaster dispatch`, `quartermaster tell`). Keep your own work to deciding, checking and reporting.\n")
	b.WriteString("- This session ends when this turn ends. Reply before then: done, blocked or needs_tj, or `--status parked` with a checkpoint when work goes on without you. The main coordinator follows parked work.\n")
	b.WriteString("- Inbox updates about this task are steered into this turn.\n")
	return b.String()
}

// coordinatorExecResumePrompt is a resumed lane's prompt: the parked
// delegation, its last checkpoint, the inbox items that woke it, and the
// task coordinator brief.
func coordinatorExecResumePrompt(d Delegation, items []InboxItem) string {
	var checkpoint DelegationEvent
	for _, e := range d.Events {
		if e.State == DelegationParked {
			checkpoint = e
		}
	}
	head, _ := compatjson.Marshal(struct {
		DelegationID string    `json:"delegation_id"`
		Task         string    `json:"bead"` // compat: phase B (#434)
		ParkedAt     time.Time `json:"parked_at,omitzero"`
	}{d.ID, d.Task, checkpoint.At})
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", coordinatorExecResumeTag, head)
	fmt.Fprintf(&b, "You are the task coordinator for %s, resumed because inbox items arrived about it: a short session for this task only, running beside the main background coordinator and other task coordinators. Its delegation %s is parked.\n\nGoal:\n%s\n\n", d.Task, d.ID, d.Goal)
	if checkpoint.Summary != "" {
		fmt.Fprintf(&b, "Checkpoint when it parked (%s): %s\n\n", checkpoint.At.UTC().Format(time.RFC3339), checkpoint.Summary)
	}
	if len(items) > 0 {
		through := fmt.Sprintf("%019d", items[len(items)-1].At.UnixNano())
		b.WriteString(coordinatorExecInboxDeltaPrompt(through, items, 0))
		b.WriteString("\n")
	}
	b.WriteString("- Act only on this task, its PRs and its workers. Leave every other task to the main coordinator.\n")
	b.WriteString("- Hand implementation, investigation and review to workers (`quartermaster dispatch`, `quartermaster tell`). Keep your own work to deciding, checking and reporting.\n")
	fmt.Fprintf(&b, "- This session ends when this turn ends. If the work is over, reply once: `quartermaster coordinator reply %s --status done|blocked|needs_tj --summary \"...\"`. If it still waits, leave it parked: no reply.\n", d.ID)
	b.WriteString("- Inbox updates about this task are steered into this turn.\n")
	return b.String()
}

// coordinatorExecUntaskedLanePrompt is the prompt of a lane for a
// delegation that names no task.
func coordinatorExecUntaskedLanePrompt(d Delegation) string {
	var b strings.Builder
	b.WriteString(coordinatorExecDelegationPrompt(d))
	fmt.Fprintf(&b, "\n%s You are a short session for delegation %s only, running beside the main background coordinator and the task coordinators. It names no task.\n", coordinatorExecTaskTag, d.ID)
	b.WriteString("- Do what it asks and no more. If it turns into work on a task, create or find the task and dispatch to it; leave tasks other coordinators own to them.\n")
	b.WriteString("- Hand implementation, investigation and review to workers (`quartermaster dispatch`, `quartermaster tell`). Keep your own work to deciding, checking and reporting.\n")
	b.WriteString("- This session ends when this turn ends. Reply before then: done, blocked or needs_tj, or `--status parked` with a checkpoint when work goes on without you. The main coordinator follows parked work.\n")
	return b.String()
}
