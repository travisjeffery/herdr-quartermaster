package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const rpcBackend = "pi-rpc"

// rpcInterruptedError is the error a supervisor leaves when pi or the
// supervisor itself dies outside an explicit stop. It says nothing about
// a conversation existing, which the unprompted-first-start proof relies
// on telling apart from a dialog error (rpcfirststart.go).
const rpcInterruptedError = "pi/supervisor interrupted; inspect events/stderr; resume restores saved conversation, not in-flight work"

var rpcIDRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,79}$`)

func rpcRoot() string            { return filepath.Join(stateDir(), "rpc") }
func rpcDir(id string) string    { return filepath.Join(rpcRoot(), id) }
func rpcSocket(id string) string { return filepath.Join(rpcDir(id), "control.sock") }
func rpcPrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("not a private directory: %s", dir)
	}
	return os.Chmod(dir, 0700)
}
func rpcSave(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".rpc-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func rpcLoad(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// openCleanAppendJSONL opens a JSONL log for appending after trimming any
// unterminated trailing partial record left by a mid-write crash so new appends
// never fuse onto a torn fragment.
func openCleanAppendJSONL(path string, perm os.FileMode) (*os.File, error) {
	if err := trimUnterminatedJSONLTail(path); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, perm)
}

func trimUnterminatedJSONLTail(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	size := fi.Size()
	if size == 0 {
		return nil
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}

	const chunkSize int64 = 64 << 10
	buf := make([]byte, chunkSize)
	cut := int64(0)
	for pos := size; pos > 0; {
		n := min(pos, chunkSize)
		pos -= n
		if _, err := f.ReadAt(buf[:n], pos); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if idx := bytes.LastIndexByte(buf[:n], '\n'); idx >= 0 {
			cut = pos + int64(idx) + 1
			break
		}
	}
	if err := f.Truncate(cut); err != nil {
		return err
	}
	return f.Sync()
}
func rpcID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

// Each record is a backend reservation, including when stopped. Dispatching
// the same task through Herdr must not open a second writer to its worktree.
type rpcWorker struct {
	Task   string   `json:"bead"` // compat: phase B (#434)
	Cwd    string   `json:"cwd"`
	Branch string   `json:"branch"`
	Args   []string `json:"args"`
	// Role is the worker's role, which its pi learns as QUARTERMASTER_ROLE
	// (as a pane worker does) for the router's seat; "" is an implementer.
	Role     string       `json:"role,omitempty"`
	Adoption *rpcAdoption `json:"adoption,omitempty"`
	Handoff  *rpcHandoff  `json:"handoff,omitempty"`
	Fork     *rpcFork     `json:"fork,omitempty"`
}
type rpcStatus struct {
	Task        string    `json:"bead"` // compat: phase B (#434)
	Phase       string    `json:"phase"`
	PID         int       `json:"supervisor_pid"`
	ChildPID    int       `json:"pi_pid"`
	SessionID   string    `json:"session_id"`
	SessionFile string    `json:"session_file"`
	Seq         int64     `json:"seq"`
	Error       string    `json:"error,omitempty"`
	Updated     time.Time `json:"updated"`
	RunStarted  time.Time `json:"run_started,omitempty"`
	RunEnded    time.Time `json:"run_ended,omitempty"`
	Activity    string    `json:"activity,omitempty"`
	ActivityAt  time.Time `json:"activity_at,omitempty"`
	Current     string    `json:"current,omitempty"`
	Provider    string    `json:"provider,omitempty"`
	Model       string    `json:"model,omitempty"`

	Steering              bool               `json:"steering,omitempty"`
	CoordinatorFence      bool               `json:"coordinator_fence,omitempty"`
	GracefulStop          bool               `json:"graceful_stop,omitempty"`
	Generation            string             `json:"generation,omitempty"`
	GracefulStopRequested bool               `json:"graceful_stop_requested,omitempty"`
	Suspended             *rpcSuspendSummary `json:"suspended,omitempty"`
	// Rotations counts fresh sessions the supervisor started in place of
	// continuing one past the context budget (rpcrotation.go), and
	// RotatedFrom is the session the last one replaced. A resume reads
	// them: an adopted, handed-off or forked worker's saved session is
	// legitimately not the one its reservation names any more.
	Rotations   int    `json:"rotations,omitempty"`
	RotatedFrom string `json:"rotated_from,omitempty"`
	// Unprompted marks a session a resume started fresh because the
	// worker's first start died before any prompt reached it
	// (rpcfirststart.go). The worker has no brief yet, so resume sends
	// one; the first admitted prompt or turn clears the mark.
	Unprompted bool `json:"unprompted,omitempty"`
}
type rpcReceipt struct {
	Operation     string    `json:"operation,omitempty"`
	ID            string    `json:"id"`
	Hash          string    `json:"hash"`
	State         string    `json:"state"` // intent/accepted/rejected; intent remains ambiguous after death
	Response      rpcRecord `json:"response"`
	PreviousPhase string    `json:"previous_phase,omitempty"`
	Epoch         int64     `json:"epoch,omitempty"`
}
type rpcRequest struct {
	Op       string           `json:"op"`
	ID       string           `json:"id,omitempty"`
	Text     string           `json:"text,omitempty"`
	Owner    string           `json:"owner,omitempty"` // headless epoch, checked at final admission
	Expected *rpcStopIdentity `json:"expected,omitempty"`
}
type rpcReply struct {
	OK      bool        `json:"ok"`
	Error   string      `json:"error,omitempty"`
	Status  *rpcStatus  `json:"status,omitempty"`
	Receipt *rpcReceipt `json:"receipt,omitempty"`
}

func rpcExists(id string) bool {
	if !rpcIDRE.MatchString(id) {
		return false
	}
	_, err := os.Stat(filepath.Join(rpcDir(id), "worker.json"))
	return err == nil
}
func rpcLease(id string) (*os.File, error) {
	if !rpcIDRE.MatchString(id) {
		return nil, errors.New("invalid task id")
	}
	if err := rpcPrivateDir(rpcRoot()); err != nil {
		return nil, err
	}
	if err := rpcPrivateDir(rpcDir(id)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(rpcDir(id), "lease"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s already has a supervisor or pi holding its session lease", id)
	}
	return f, nil
}
func rpcClient(id string, req rpcRequest) (rpcReply, error) {
	if !rpcIDRE.MatchString(id) {
		return rpcReply{}, errors.New("invalid task id")
	}
	c, err := net.DialTimeout("unix", rpcSocket(id), time.Second)
	if err != nil {
		return rpcReply{}, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(rpcCommandTimeout + 3*time.Second))
	if err = json.NewEncoder(c).Encode(req); err != nil {
		return rpcReply{}, err
	}
	var r rpcReply
	err = json.NewDecoder(io.LimitReader(c, 1<<20)).Decode(&r)
	if err == nil && !r.OK {
		err = errors.New(r.Error)
	}
	return r, err
}

// rpcSupervisor lives until explicitly stopped or its pi child dies. Client
// disconnects do not cancel accepted work. The socket is 0600 inside 0700;
// like the existing pi control channel this is NOT a same-user sandbox.
type rpcSupervisor struct {
	worker            rpcWorker
	mu                sync.Mutex
	status            rpcStatus
	proc              *rpcProcess
	log               *os.File
	promptMu          sync.Mutex
	stop              chan struct{}
	stopOnce          sync.Once
	viewTools         map[string]string // bounded, metadata only; never a viewer queue
	viewToolsOverflow bool
	stopping          bool // monotonic admission barrier, independent of pi lifecycle events
	steeringQueued    bool
	steeringInFlight  bool
	steeringQueueSeen bool
	// cfg and contextBudget drive the fresh-session rotation past the
	// [workers] budget (rpcrotation.go); 0 turns it off. rotationRetryAt
	// holds a failed rotation off for its cooldown, and lastReport is the
	// text of the last turn-ending assistant message this supervisor saw,
	// the handoff's progress note. The funcs are test seams (nil: live).
	cfg             Config
	contextBudget   int
	rotationRetryAt time.Time
	lastReport      string
	rotationTask    func(id string) (Task, EffectiveRole, error)
	rotationEnv     func() shiftEnv
	armRotation     func(oldID string) error
	noteTask        func(id, text string) error
}

func (s *rpcSupervisor) saveLocked() error {
	s.status.Updated = time.Now()
	return rpcSave(filepath.Join(rpcDir(s.worker.Task), "status.json"), s.status)
}
func (s *rpcSupervisor) phaseLocked(phase string) {
	if !s.stopping {
		s.status.Phase = phase
	}
}
func (s *rpcSupervisor) event(raw []byte, rec rpcRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	// Keep the original top-level pi shape for existing readers. The private
	// log adds receipt time; old records remain valid with unknown timestamps.
	stamp, _ := json.Marshal(struct {
		At time.Time `json:"at"`
	}{now})
	logged := append([]byte(`{"_quartermaster":`), stamp...)
	logged = append(logged, ',')
	logged = append(logged, raw[1:]...)
	if _, err := s.log.Write(append(logged, '\n')); err != nil {
		return err
	}
	viewSave := s.observeView(raw, rec, now)
	switch rec.Type {
	case "agent_start":
		if s.status.Error == "" {
			s.phaseLocked("working")
		}
		s.status.Unprompted = false
		s.status.Seq++
	case "agent_settled":
		if s.status.Phase != "blocked" {
			s.phaseLocked("idle")
		}
		s.status.Seq++
	case "message_end":
		// The turn's report, kept bounded for the handoff a rotation past
		// the context budget writes (rpcrotation.go).
		if r := piAssistantReport(rec.Message); r != "" {
			s.lastReport = r
		}
	case "queue_update":
		var queue struct {
			Steering *[]json.RawMessage `json:"steering"`
		}
		if json.Unmarshal(raw, &queue) == nil && queue.Steering != nil {
			s.steeringQueued = len(*queue.Steering) > 0
			s.steeringQueueSeen = true
		}
	case "response":
		if rec.Command == "get_state" && rec.Success {
			var st struct {
				SessionID   string `json:"sessionId"`
				SessionFile string `json:"sessionFile"`
			}
			// Only establish the first identity here. Callers validate later
			// responses without overwriting saved identity or turning a refused
			// read-only lifecycle preflight into transport shutdown.
			if json.Unmarshal(rec.Data, &st) == nil && st.SessionID != "" && s.status.SessionID == "" {
				s.status.SessionID = st.SessionID
				s.status.SessionFile = st.SessionFile
			}
		}
		// Persist late prompt responses even after the request/client timed out.
		if (rec.Command == "prompt" || rec.Command == "steer") && rpcIDRE.MatchString(rec.ID) {
			path := filepath.Join(rpcDir(s.worker.Task), "requests", rec.ID+".json")
			var receipt rpcReceipt
			if err := rpcLoad(path, &receipt); err != nil {
				return err
			}
			if receipt.operation() != rec.Command {
				return errors.New("pi response does not match the recorded message operation")
			}
			receipt.Response = rec
			receipt.State = "rejected"
			if rec.Success {
				receipt.State = "accepted"
			}
			var disposition struct {
				Disposition string `json:"disposition"`
			}
			_ = json.Unmarshal(rec.Data, &disposition)
			if rec.Command == "steer" {
				s.steeringInFlight = false
				if rec.Success && disposition.Disposition == "queued" && !s.steeringQueueSeen {
					s.steeringQueued = true // fail closed if queue events were absent
				}
			}
			if (!rec.Success || disposition.Disposition == "handled") && receipt.Epoch == s.status.Seq && s.status.Error == "" {
				s.phaseLocked(receipt.PreviousPhase)
			}
			if err := rpcSave(path, receipt); err != nil {
				return err
			}
		}
	case "extension_ui_request":
		if rec.Method == "setStatus" && rec.StatusKey == "quartermaster.ask" {
			if rec.StatusText != "" {
				s.phaseLocked("blocked")
			} else if s.status.Error == "" {
				s.phaseLocked("working")
			}
		}
		switch rec.Method {
		case "confirm", "select", "input", "editor":
			// No blanket yes, no unattended dialog approval API. The existing
			// configured ask gates still use prompt/answer and its breaker check.
			s.phaseLocked("blocked")
			s.status.Error = "Unsupported RPC extension dialog: " + rec.Title + ". Stop this worker; resolve the request explicitly before resuming. See events.jsonl."
			go s.blockDialog(rec)
		}
	}
	// A last-moment steer must not hitch a ride on an unrelated later tell
	// or ticker delivery. Only explicit queue cancellation clears this latch.
	if !s.stopping && s.status.Phase == "idle" && (s.steeringQueued || s.steeringInFlight) && s.status.Error == "" {
		s.status.Error = rpcStrandedSteering
		s.phaseLocked("blocked")
	}
	// Persist on boundaries, not every token. events.jsonl remains continuously
	// drained regardless of how slowly a client reads it.
	if viewSave || rec.Type == "queue_update" || rec.Type == "agent_start" || rec.Type == "agent_settled" || rec.Type == "response" || rec.Type == "extension_ui_request" {
		return s.saveLocked()
	}
	return nil
}
func (s *rpcSupervisor) blockDialog(rec rpcRecord) {
	// Wait until startRPC has published the process pointer.
	s.mu.Lock()
	p := s.proc
	if p == nil || s.stopping {
		s.mu.Unlock()
		return
	} // startup/stopping dialog remains unanswered (fail closed)
	_ = p.write(map[string]any{"type": "extension_ui_response", "id": rec.ID, "cancelled": true})
	s.mu.Unlock()
	// Unblock the UI first, then drain every already-admitted prompt before
	// clearing/aborting. New prompts see the latched error and cannot enter.
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	s.mu.Lock()
	stopping := s.stopping
	s.mu.Unlock()
	if stopping {
		return
	}
	_, _ = p.call("block-"+rpcID(), "clear_queue", nil, rpcCommandTimeout)
	_, _ = p.call("block-"+rpcID(), "abort", nil, rpcCommandTimeout)
	bd := Tasks{actor: "quartermaster"}
	_ = bd.Note(s.worker.Task, "RPC worker needs a human: unsupported extension dialog "+rec.Method+": "+rec.Title+". Inspect quartermaster rpc events "+s.worker.Task+"; stop before an explicit TUI fallback. No approval was granted.")
	_ = bd.SetStatus(s.worker.Task, StatusNeedsMe)
}
func (s *rpcSupervisor) handle(req rpcRequest) rpcReply {
	fail := func(err error) rpcReply { return rpcReply{Error: err.Error()} }
	switch req.Op {
	case "status":
		s.mu.Lock()
		st := s.status
		stopping := s.stopping
		s.mu.Unlock()
		if rpcParked(s.worker.Task) && !stopping {
			st.Phase = "parked"
		}
		return rpcReply{OK: true, Status: &st}
	case "receipt":
		if !rpcIDRE.MatchString(req.ID) {
			return fail(errors.New("invalid request id"))
		}
		var r rpcReceipt
		if err := rpcLoad(filepath.Join(rpcDir(s.worker.Task), "requests", req.ID+".json"), &r); err != nil {
			return fail(err)
		}
		return rpcReply{OK: true, Receipt: &r}
	case "prompt", "steer":
		return s.submit(req)
	case "activate":
		s.promptMu.Lock()
		defer s.promptMu.Unlock()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.stopping || s.status.Error != "" || s.status.Phase != "idle" || (s.worker.Adoption == nil && s.worker.Handoff == nil && s.worker.Fork == nil) {
			return fail(errors.New("only an idle, healthy adopted, handed-off or forked worker can leave parking"))
		}
		b, err := (Tasks{}).Show(s.worker.Task)
		if err != nil {
			return fail(err)
		}
		if b.Status != StatusInProgress {
			return fail(errors.New("resolve the task blocker explicitly first; migration never grants approval"))
		}
		if err := os.Remove(rpcParkPath(s.worker.Task)); err != nil {
			return fail(err)
		}
		return rpcReply{OK: true}
	case "cancel":
		// No new follow-up may slip between clear_queue and abort, which
		// would otherwise let pi continue it after the abort.
		s.promptMu.Lock()
		defer s.promptMu.Unlock()
		s.mu.Lock()
		stopping := s.stopping
		uncertainSteer := s.steeringInFlight
		s.mu.Unlock()
		if stopping {
			return fail(errors.New("worker stopping; cancellation cannot interrupt graceful shutdown"))
		}
		if _, err := s.proc.call(rpcID(), "clear_queue", nil, rpcCommandTimeout); err != nil {
			return fail(err)
		}
		if _, err := s.proc.call(rpcID(), "abort", nil, rpcCommandTimeout); err != nil {
			return fail(err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if uncertainSteer || s.steeringInFlight {
			// A timed-out asynchronous input handler can queue after clear_queue.
			// Abort is not proof that this handler stopped. Reconcile its receipt,
			// then explicitly cancel again; never admit later automatic work.
			if s.status.Error == "" {
				s.status.Error = rpcStrandedSteering
			}
			s.phaseLocked("blocked")
			if err := s.saveLocked(); err != nil {
				return fail(err)
			}
			return fail(errors.New("steering acceptance overlapped cancellation; reconcile receipt, then explicitly cancel again before continuing"))
		}
		s.steeringQueued = false
		if s.status.Error == rpcStrandedSteering {
			s.status.Error = ""
			s.phaseLocked("idle")
		}
		if err := s.saveLocked(); err != nil {
			return fail(err)
		}
		return rpcReply{OK: true}
	case "stop-graceful":
		return s.stopGraceful(req)
	case "stop":
		s.mu.Lock()
		s.stopping = true
		s.status.Phase = "stopping"
		_ = s.saveLocked()
		s.mu.Unlock()
		// Finish an admitted submission before acknowledging stop. Later
		// submissions fail against the barrier even if pi emits idle.
		s.promptMu.Lock()
		defer s.promptMu.Unlock()
		s.stopOnce.Do(func() { close(s.stop) })
		return rpcReply{OK: true}
	}
	return fail(errors.New("unknown RPC supervisor operation"))
}
func rpcServe(cfg Config, id string) error {
	lease, err := rpcLease(id)
	if err != nil {
		return err
	}
	defer lease.Close()
	if err := rpcCleanupBarrier(id); err != nil {
		return err
	}
	var w rpcWorker
	if err = rpcLoad(filepath.Join(rpcDir(id), "worker.json"), &w); err != nil {
		return err
	}
	if err := validateRPCAgentEnv(cfg.Agents["pi"].Env); err != nil {
		return err
	}
	if w.Adoption != nil {
		if w.Adoption.GuardEnv != "" && w.Adoption.GuardEnv != adoptionGuardEnv(append(os.Environ(), cfg.Agents["pi"].Env...)) {
			return errors.New("adoption guard environment changed; refusing launch")
		}
		if !w.Adoption.Ready {
			return errors.New("adoption prepared but not verified; use rpc adopt after old owner exits")
		}
		if !w.Adoption.Completed {
			b, err := (Tasks{}).Show(id)
			if err != nil {
				return err
			}
			if err := adoptionValidate(cfg.herdrOn(newHerdr(), localHost), b, w); err != nil {
				return err
			}
		}
		if err := adoptionPrefix(w.Adoption); err != nil {
			return err
		}
	}
	if w.Handoff != nil {
		a := &w.Handoff.Checkpoint
		if !a.Ready {
			return errors.New("handoff prepared but not verified; use rpc handoff after source exits")
		}
		if a.GuardEnv != adoptionGuardEnv(append(os.Environ(), cfg.Agents["pi"].Env...)) {
			return errors.New("handoff guard environment changed")
		}
		if !a.Completed {
			b, err := (Tasks{}).Show(id)
			if err != nil {
				return err
			}
			if err := handoffValidate(cfg.herdrOn(newHerdr(), localHost), b, w); err != nil {
				return err
			}
		}
	}
	if w.Fork != nil && !w.Fork.Ready {
		return errors.New("fork preparation incomplete; inspect fork-status, never replay")
	}
	prev, err := rpcPreviousStatus(id)
	// A first start that died before pi answered get_state has no session
	// identity to resume, but also no conversation to lose when the
	// receipts and the event log prove no prompt ever reached it
	// (rpcfirststart.go). Every other missing identity keeps refusing.
	recovered := false
	if err != nil {
		if !errors.Is(err, errRPCNoSessionIdentity) || !rpcUnpromptedFirstStart(id, w, prev) {
			return err
		}
		recovered = true
	}
	if w.Fork != nil {
		if err := rpcForkValidate(w, prev); err != nil {
			return err
		}
	}
	if prev.GracefulStopRequested {
		if prev.Phase != "stopped" {
			return errors.New("graceful stop has no confirmed terminal checkpoint; preserve reservation and inspect")
		}
		if err := rpcSettledReceipts(id); err != nil {
			return fmt.Errorf("resume refused: %w", err)
		}
	}
	if err := rpcValidateSuspendForServe(id, prev); err != nil {
		return err
	}
	if w.Handoff != nil && prev.SessionFile == "" {
		prev.SessionFile, err = handoffSeed(w)
		if err != nil {
			return err
		}
		prev.SessionID = id
	}
	if w.Adoption != nil && prev.SessionFile == "" {
		if err := adoptionPrefix(w.Adoption); err != nil {
			return err
		}
		prev.SessionID, prev.SessionFile = w.Adoption.SessionID, w.Adoption.SessionFile
	}
	if prev.ChildPID > 0 && processAlive(prev.ChildPID) {
		return fmt.Errorf("previous pi PID %d may still own the session; refusing resume", prev.ChildPID)
	}
	log, err := openCleanAppendJSONL(filepath.Join(rpcDir(id), "events.jsonl"), 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	stderr, err := os.OpenFile(filepath.Join(rpcDir(id), "stderr.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer stderr.Close()
	s := &rpcSupervisor{worker: w, status: rpcStatus{Steering: true, CoordinatorFence: true, GracefulStop: true, Generation: rpcID(), Task: id, Phase: "starting", PID: os.Getpid(), Seq: prev.Seq + 1, SessionID: prev.SessionID, SessionFile: prev.SessionFile}, log: log, stop: make(chan struct{})}
	s.cfg, s.contextBudget = cfg, cfg.Workers.contextBudget()
	s.status.RunStarted, s.status.RunEnded = prev.RunStarted, prev.RunEnded
	s.status.Activity, s.status.ActivityAt = prev.Activity, prev.ActivityAt
	s.status.Provider, s.status.Model = prev.Provider, prev.Model
	s.status.Rotations, s.status.RotatedFrom = prev.Rotations, prev.RotatedFrom
	if err = rpcPrivateDir(filepath.Join(rpcDir(id), "requests")); err != nil {
		return err
	}
	args := append([]string(nil), w.Args...)
	for _, arg := range w.Args {
		if arg == "--quartermaster-control" {
			if _, err := piExtensionFile(); err != nil {
				return err
			}
			if err := cfg.writePiControlConfig(); err != nil {
				return err
			}
		}
	}
	// pi buffers a session until its first assistant response, so a session
	// no prompt ever reached has no file to resume — one a rotation started,
	// or the worker's very first when startup timed out and the late
	// get_state answer still named the phantom file. Each needs its own
	// proof nothing is being lost: the pending handoff brief naming the
	// rotated session, or empty receipts and a complete event log with no
	// turn in it for a first start (rpcfirststart.go). With that proof the
	// same session id starts fresh, and an empty file pi did create goes,
	// since it can hold no transcript and pi may choke scanning it. Any
	// other missing or empty file refuses, as it always has.
	unusedRotation := false
	if prev.SessionFile != "" {
		fi, statErr := os.Stat(prev.SessionFile)
		empty := statErr == nil && fi.Mode().IsRegular() && fi.Size() == 0
		switch {
		case statErr == nil && !empty:
		case (errors.Is(statErr, fs.ErrNotExist) || empty) && rpcUnusedRotation(id, prev):
			unusedRotation = true
		case (errors.Is(statErr, fs.ErrNotExist) || empty) && rpcUnpromptedFirstStart(id, w, prev):
			recovered = true
		case empty:
			return fmt.Errorf("saved pi session unavailable: %s is empty, and the receipts or events show a conversation may have existed", prev.SessionFile)
		default:
			return fmt.Errorf("saved pi session unavailable: %w", statErr)
		}
		if empty && (unusedRotation || recovered) {
			if err = os.Remove(prev.SessionFile); err != nil {
				return err
			}
		}
	}
	s.status.Unprompted = recovered
	if unusedRotation || (recovered && prev.SessionFile != "") {
		args = append(args, "--session-id", prev.SessionID, "--session-dir", filepath.Dir(prev.SessionFile))
		prev.SessionFile, s.status.SessionFile = "", ""
	} else if prev.SessionFile != "" {
		args = append(args, "--session", prev.SessionFile)
	} else {
		args = append(args, "--session-id", id, "--session-dir", filepath.Join(rpcDir(id), "sessions"))
	}
	if err = rpcPrivateDir(filepath.Join(rpcDir(id), "sessions")); err != nil {
		return err
	}
	cmd := exec.Command("pi", args...)
	cmd.Dir = w.Cwd
	cmd.Env = rpcWorkerEnv(cfg, id)
	if w.Role != "" && w.Role != roleImplementer && !slices.ContainsFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, "QUARTERMASTER_ROLE=") }) {
		cmd.Env = append(cmd.Env, "QUARTERMASTER_ROLE="+w.Role)
	}
	if w.Adoption != nil || w.Handoff != nil || w.Fork != nil {
		cmd.Env = append(cmd.Env, "QUARTERMASTER_RPC_PARK_FILE="+rpcParkPath(id))
	}
	if w.Handoff != nil {
		cmd.Env = append(cmd.Env, "QUARTERMASTER_RPC_HANDOFF_FILE="+filepath.Join(rpcDir(id), "worker.json"))
	}
	if prev.Rotations > 0 {
		// The saved session is a rotated one: the guard must not demand the
		// seeded migration handoff the session it replaced carried.
		cmd.Env = append(cmd.Env, "QUARTERMASTER_RPC_ROTATED=1")
	}
	// Persist the launch intent before a child can create a session. If we
	// die before get_state, the next launch refuses to guess its identity.
	if err := s.saveLocked(); err != nil {
		return err
	}
	s.mu.Lock()
	p, err := startRPC(cmd, lease, stderr, s.event)
	s.proc = p
	if err == nil {
		s.status.ChildPID = p.cmd.Process.Pid
		err = s.saveLocked()
	}
	s.mu.Unlock()
	if err != nil {
		if p != nil {
			p.stop()
			<-p.exited
			<-p.drained
		}
		return err
	}
	defer func() { p.stop(); <-p.exited; <-p.drained }()
	// Ready only after pi identifies the real session. Never invent a path.
	initial, err := p.call(rpcID(), "get_state", nil, rpcStartupStateTimeout)
	if err != nil {
		return fmt.Errorf("%w; no prompt was sent, so a later resume can start this worker fresh", err)
	}
	var identity struct {
		SessionID   string `json:"sessionId"`
		SessionFile string `json:"sessionFile"`
	}
	if err := json.Unmarshal(initial.Data, &identity); err != nil {
		return err
	}
	if identity.SessionID == "" || identity.SessionFile == "" || (prev.SessionFile != "" && (identity.SessionID != prev.SessionID || identity.SessionFile != prev.SessionFile)) ||
		((unusedRotation || recovered) && prev.SessionID != "" && identity.SessionID != prev.SessionID) ||
		(recovered && prev.SessionID == "" && identity.SessionID != id) {
		return errors.New("pi did not confirm the exact persistent session identity")
	}
	if unusedRotation || recovered {
		// pi named the fresh file itself. The event handler won't record it
		// when a session id was already saved, so take the identity from
		// the answer this launch validated.
		s.mu.Lock()
		s.status.SessionID, s.status.SessionFile = identity.SessionID, identity.SessionFile
		s.mu.Unlock()
		if unusedRotation {
			rpcRepointRotationPending(id, identity.SessionID, identity.SessionFile)
		}
	}
	// The explicitly loaded guard must be alive before any managed prompt.
	// Transport-only fixtures omit this flag; dispatch always supplies it.
	for _, arg := range w.Args {
		if arg == "--quartermaster-control" {
			c, ok := piControlFor(agentName(id))
			if !ok {
				return errors.New("pi guard control socket did not start; refusing prompts")
			}
			ping, err := c.call(piRequest{Op: "ping"})
			if err != nil {
				return fmt.Errorf("pi guard not ready: %w", err)
			}
			if w.Handoff != nil && prev.Rotations == 0 && (!ping.Idle || ping.HandoffHash != fmt.Sprintf("%x", sha256.Sum256([]byte(w.Handoff.Context)))) {
				return errors.New("pi did not confirm the parked handoff context")
			}
		}
	}
	s.mu.Lock()
	if s.status.SessionID == "" || s.status.SessionFile == "" {
		s.mu.Unlock()
		return errors.New("pi did not identify its persistent session")
	}
	if prev.SessionFile != "" && (s.status.SessionID != prev.SessionID || s.status.SessionFile != prev.SessionFile) {
		s.mu.Unlock()
		return errors.New("resumed pi returned a different session identity")
	}
	if w.Adoption != nil && prev.Rotations == 0 && (s.status.SessionID != w.Adoption.SessionID || s.status.SessionFile != w.Adoption.SessionFile) {
		s.mu.Unlock()
		return errors.New("adopted pi returned a different session identity")
	}
	if w.Adoption != nil && !w.Adoption.Completed {
		if err = adoptionPrefix(w.Adoption); err != nil {
			s.mu.Unlock()
			return err
		}
		w.Adoption.Completed = true
		if err = rpcSave(filepath.Join(rpcDir(id), "worker.json"), w); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	if w.Handoff != nil && !w.Handoff.Checkpoint.Completed {
		if s.status.SessionID != id || !strings.HasPrefix(s.status.SessionFile, filepath.Join(rpcDir(id), "sessions")+string(os.PathSeparator)) {
			s.mu.Unlock()
			return errors.New("fresh handoff returned an unexpected session identity")
		}
		w.Handoff.Checkpoint.Completed = true
		if err = rpcSave(filepath.Join(rpcDir(id), "worker.json"), w); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	if s.status.Phase == "starting" {
		s.status.Phase = "idle"
	}
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	_ = os.Remove(rpcSocket(id)) // lease proves nobody else can own this endpoint
	l, err := net.Listen("unix", rpcSocket(id))
	if err != nil {
		return err
	}
	defer l.Close()
	defer os.Remove(rpcSocket(id))
	if err = os.Chmod(rpcSocket(id), 0600); err != nil {
		return err
	}
	go func() {
		slots := make(chan struct{}, 16)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
			default:
				c.Close()
				continue
			}
			go func() {
				defer func() { <-slots; c.Close() }()
				_ = c.SetDeadline(time.Now().Add(rpcCommandTimeout + 5*time.Second))
				var req rpcRequest
				if err := json.NewDecoder(io.LimitReader(c, 2<<20)).Decode(&req); err != nil {
					return
				}
				_ = json.NewEncoder(c).Encode(s.handle(req))
			}()
		}
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	select {
	case <-s.stop:
	case <-signals:
	case <-p.done:
	}
	s.mu.Lock()
	s.stopping = true
	s.status.Phase = "stopping"
	_ = s.saveLocked()
	s.mu.Unlock()
	p.stop()
	<-p.exited
	<-p.drained
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Phase = "stopped"
	s.status.ChildPID = 0
	s.status.Current = ""
	if !s.status.RunStarted.IsZero() && s.status.RunEnded.IsZero() {
		s.status.RunEnded = time.Now()
	}
	select {
	case <-s.stop:
	default:
		s.status.Phase = "failed"
		s.status.Error = rpcInterruptedError
	}
	return s.saveLocked()
}

// errRPCNoSessionIdentity is the one previous-status failure a resume may
// recover from, and only with the unprompted-first-start proof
// (rpcfirststart.go). Corrupt or missing status never qualifies.
var errRPCNoSessionIdentity = errors.New("prior launch has no confirmed session identity; inspect events/sessions and repair metadata explicitly before resuming")

// Absence is a first launch only when no launch artifacts exist. Neither
// corrupt/missing status nor a crash before get_state authorizes a new
// session on its own; the supervisor adds the one fenced exception.
func rpcPreviousStatus(id string) (rpcStatus, error) {
	var prev rpcStatus
	err := rpcLoad(filepath.Join(rpcDir(id), "status.json"), &prev)
	if err == nil {
		if prev.SessionID == "" || prev.SessionFile == "" {
			return prev, errRPCNoSessionIdentity
		}
		return prev, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return prev, fmt.Errorf("cannot read saved session identity: %w", err)
	}
	for _, name := range []string{"events.jsonl", "sessions", "requests", "suspend.json"} {
		_, err := os.Stat(filepath.Join(rpcDir(id), name))
		if err == nil {
			return prev, errors.New("saved session status missing but launch artifacts exist; refusing to create another session")
		}
		if !errors.Is(err, os.ErrNotExist) {
			return prev, err
		}
	}
	return prev, nil
}

func processAlive(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	// An orphan can remain a zombie until init reaps it, but cannot write
	// a session. On systems without /proc retain the conservative PID check.
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		if end := strings.LastIndex(string(b), ") "); end >= 0 && len(b) > end+2 && b[end+2] == 'Z' {
			return false
		}
	}
	return true
}

// rpcProtectedEnvKey identifies Quartermaster-managed runtime, layer, and
// harness identity variables that must never be inherited from a parent
// coordinator/pane or overridden via [agents.pi] env.
func rpcProtectedEnvKey(k string) bool {
	return strings.HasPrefix(k, "HERDR_") ||
		strings.HasPrefix(k, "PI_SESSION_") ||
		k == "PI_MODEL" ||
		k == "PI_PROVIDER" ||
		k == "PI_REASONING_LEVEL" ||
		isConfigEnvName(k) ||
		isTaskEnvName(k) ||
		k == "QUARTERMASTER_ROLE" ||
		k == "QUARTERMASTER_AUTORESEARCH_MANIFEST" ||
		k == "QUARTERMASTER_EXEC_SOCKET" ||
		k == "QUARTERMASTER_RPC" ||
		k == "QUARTERMASTER_RPC_PARK_FILE" ||
		k == "QUARTERMASTER_RPC_HANDOFF_FILE" ||
		k == deskLaneEnv ||
		k == "QUARTERMASTER_STATE_DIR" ||
		k == layerEnv ||
		k == layerEnvLegacy
}

// validateRPCAgentEnv rejects malformed or protected [agents.pi] env overrides
// before adoption, handoff, dispatch, resume, or supervisor launch.
func validateRPCAgentEnv(env []string) error {
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || !envNameRE.MatchString(k) {
			return fmt.Errorf("invalid [agents.pi] env entry %q", kv)
		}
		if rpcProtectedEnvKey(k) {
			return fmt.Errorf("[agents.pi] env cannot override protected variable %s", k)
		}
	}
	return nil
}

// Preserve the same Tasks attribution and executor shims as TUI workers.
// Clear inherited pane/session identity, so neither pi nor tools attribute
// this worker to the coordinator's terminal or session, and the coordinator
// layer a delegated Layer 2 dispatching it runs under: a worker is no layer.
func rpcWorkerEnv(cfg Config, id string) []string {
	backend, backendErr := cfg.resolvedStoreBackend(os.Getenv)
	pg := backendErr == nil && backend == storeBackendPG
	omitTasksDir := pg || backendErr != nil
	env := []string{}
	indexByKey := map[string]int{}
	setEnv := func(k, kv string) {
		if idx, exists := indexByKey[k]; exists {
			env[idx] = kv
			return
		}
		indexByKey[k] = len(env)
		env = append(env, kv)
	}
	// The directory is held aside and written back below under both
	// spellings, so a worker inherits one that arrived under either name and
	// inherits none at all under Postgres.
	inherited := tasksDirEnvIn(os.Environ())
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || rpcProtectedEnvKey(k) {
			continue
		}
		setEnv(k, kv)
	}
	for _, kv := range cfg.Agents["pi"].Env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || rpcProtectedEnvKey(k) {
			continue
		}
		setEnv(k, kv)
	}
	env = append(env, actorEnvAssigns("pi")...)
	env = append(env, taskEnvAssigns(id)...)
	env = append(env, "QUARTERMASTER_RPC=1", "QUARTERMASTER_STATE_DIR="+stateDir())
	if manifestPath, ok := hasAutoresearchManifest(id); ok {
		env = append(env, "QUARTERMASTER_ROLE="+roleAutoresearch, "QUARTERMASTER_AUTORESEARCH_MANIFEST="+manifestPath)
	}
	if dir := cfg.TasksDir; !omitTasksDir {
		if dir == "" {
			dir = inherited
		}
		if dir != "" {
			env = append(env, tasksDirEnvAssigns(dir)...)
		}
	}
	if execOpen(id) {
		env = append(env, "QUARTERMASTER_EXEC_SOCKET="+taskSocket(id))
		if qm, err := shimBinary(); err == nil {
			if dir, err := writeShims(qm); err == nil {
				env = prependPathEnv(env, dir)
			}
		}
	}
	return env
}
