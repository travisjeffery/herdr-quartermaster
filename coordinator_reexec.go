package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The supervisor's own restart. `coordinator restart` gives Layer 2 a new pi
// session inside the running supervisor, which goes on running the build it
// started with: after an install replaced bin/quartermaster, it stays on the
// old one. A reexec request replaces the supervisor itself:
//  1. it stops as a stop request does: no new requests, pi's stdin closed and
//     pi waited for (it finishes a running turn first), the task
//     coordinators closed, finished answers applied. Receipts and the inbox
//     cursor stay on disk, as they do across any restart;
//  2. it then execs the binary the request named as `coordinator
//     serve-exec`, in the same process: the same pid, session and cgroup, so
//     nothing that watches it loses it. The lease is close-on-exec, so the new
//     image takes it afresh;
//  3. the new build starts a generation as any restart does: it resumes the
//     saved session, rebuilds the delivery queue from the receipts (adopting
//     queued delegations no one handed over) and sends the recovery notice
//     for the delegations still open.
//
// An exec that fails returns, and the supervisor serves on with the build it
// had, saying why in exec.json's reexec_error.

// execReexec ends a generation whose supervisor is to exec binary next.
type execReexec struct {
	binary, generation string
	build              *binaryBuild
}

func (r *execReexec) Error() string { return "quartermaster-exec: reexec onto " + r.binary }

// replaceCoordinatorExecImage replaces this process with bin; it returns
// only when that failed. Tests replace it, returning nil for an exec that
// worked: the next generation then runs in-process, as the new image would.
var replaceCoordinatorExecImage = func(bin string, argv, env []string) error {
	return syscall.Exec(bin, argv, env)
}

// replace execs the new binary, after a line in the transcript saying so. It
// returns the reason the supervisor still runs, or nil from a test's exec.
func (r *execReexec) replace() error {
	if err := checkReexecBinary(r.binary); err != nil {
		return fmt.Errorf("reexec onto %s failed, so the supervisor serves on with build %s: %w", r.binary, r.build.short(), err)
	}
	if f, err := openCoordinatorExecTranscript(); err == nil {
		_ = json.NewEncoder(f).Encode(map[string]any{"type": "quartermaster_reexec", "binary": r.binary, "from_generation": r.generation, "from_build": r.build, "at": time.Now().UTC()})
		_ = f.Close()
	}
	argv := append([]string{r.binary}, coordinatorExecServeArgv()...)
	if err := replaceCoordinatorExecImage(r.binary, argv, os.Environ()); err != nil {
		return fmt.Errorf("reexec onto %s failed, so the supervisor serves on with build %s: %w", r.binary, r.build.short(), err)
	}
	return nil
}

// checkReexecBinary refuses what can't be exec'd: a relative path, or a file
// that is missing, not regular or not executable.
func checkReexecBinary(bin string) error {
	if bin == "" || !filepath.IsAbs(bin) {
		return fmt.Errorf("reexec needs the absolute path of a quartermaster binary, not %q", bin)
	}
	fi, err := os.Stat(bin)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not an executable file", bin)
	}
	return nil
}

// requestReexec is the reexec operation: stop as stop does, then exec
// req.Binary. It refuses a stale generation and a supervisor already
// stopping or rotating its session.
func (s *coordinatorExec) requestReexec(req coordinatorExecRequest) coordinatorExecReply {
	fail := func(err error) coordinatorExecReply { return coordinatorExecReply{Error: err.Error()} }
	if err := checkReexecBinary(req.Binary); err != nil {
		return fail(err)
	}
	s.mu.Lock()
	if req.Generation != "" && req.Generation != s.meta.Generation {
		s.mu.Unlock()
		return fail(fmt.Errorf("generation %s is no longer running (now %s); inspect status before retrying", req.Generation, s.meta.Generation))
	}
	if s.stopping {
		s.mu.Unlock()
		return fail(errors.New("quartermaster-exec is already stopping or restarting its session"))
	}
	s.stopping, s.reexec = true, req.Binary
	s.meta.Phase = execPhaseStopping
	err := s.saveLocked()
	st := s.meta.status()
	st.Busy, st.Pending = s.busy, len(s.queue)
	s.mu.Unlock()
	s.stopOnce.Do(func() { close(s.stop) })
	if err != nil {
		return fail(err)
	}
	return coordinatorExecReply{OK: true, Status: &st}
}

// ---------------------------------------------------------------------------
// quartermaster coordinator restart --supervisor

const coordinatorSupervisorRestartUsage = "usage: quartermaster coordinator restart --supervisor [--wait 10m] [--json]"

// coordinatorSupervisorRestartWait is how long restart --supervisor waits for
// the supervisor to come back by default: pi finishes a running turn first.
const coordinatorSupervisorRestartWait = 10 * time.Minute

// Ways restart --supervisor brought quartermaster-exec onto the installed
// build.
const (
	supervisorRestartReexec    = "reexec"     // the supervisor exec'd it in place
	supervisorRestartStopStart = "stop_start" // a supervisor from before reexec: stopped, then started
	supervisorRestartStart     = "start"      // none ran: started
)

// supervisorRestart is what restart --supervisor did.
type supervisorRestart struct {
	Method         string `json:"method"`
	Binary         string `json:"binary"`
	FromPID        int    `json:"from_pid,omitempty"`
	FromGeneration string `json:"from_generation,omitempty"`
	FromBuild      string `json:"from_build,omitempty"`
	PID            int    `json:"pid,omitempty"`
	Generation     string `json:"generation,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	// Resumed says the new generation resumed the session the old one ran.
	Resumed bool `json:"resumed"`
	// Queued and Open are the delegations waiting for delivery and still
	// open, before and after.
	QueuedBefore int       `json:"queued_before"`
	OpenBefore   int       `json:"open_before"`
	Queued       int       `json:"queued"`
	Open         int       `json:"open"`
	Build        unitBuild `json:"build"`
	// Pending says the restart was requested but had not finished when the
	// wait ran out: it finishes on its own.
	Pending bool `json:"pending,omitempty"`
}

func (r supervisorRestart) String() string {
	if r.Pending {
		return fmt.Sprintf("quartermaster-exec (pid %d) is restarting onto the installed build: pi is finishing its running turn, and the supervisor comes back by itself when it ends", r.FromPID)
	}
	var b strings.Builder
	switch r.Method {
	case supervisorRestartStart:
		fmt.Fprintf(&b, "quartermaster-exec was not running; started it on build %s (pid %d)", r.Build.Running.short(), r.PID)
	case supervisorRestartStopStart:
		fmt.Fprintf(&b, "quartermaster-exec restarted onto build %s: stopped pid %d (build %s), started pid %d", r.Build.Running.short(), r.FromPID, r.FromBuild, r.PID)
	default:
		fmt.Fprintf(&b, "quartermaster-exec restarted onto build %s in place (pid %d, was build %s)", r.Build.Running.short(), r.PID, r.FromBuild)
	}
	switch {
	case r.Resumed:
		fmt.Fprintf(&b, "; session %s resumed", r.SessionID)
	case r.SessionID != "":
		fmt.Fprintf(&b, "; session %s", r.SessionID)
	}
	fmt.Fprintf(&b, "; %d delegation(s) queued, %d open (before: %d queued, %d open)", r.Queued, r.Open, r.QueuedBefore, r.OpenBefore)
	return b.String()
}

// restartCoordinatorSupervisorCmd is `quartermaster coordinator restart
// --supervisor`: quartermaster-exec itself, onto the installed binary.
func restartCoordinatorSupervisorCmd(cfg Config, env coordinatorCLIEnv, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("coordinator restart --supervisor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Bool("supervisor", true, "restart the supervisor process itself, onto the installed binary")
	wait := fs.Duration("wait", coordinatorSupervisorRestartWait, "how long to wait for it to come back")
	jsonOut := fs.Bool("json", false, "emit JSON")
	pos, err := interspersed(fs, args)
	if err != nil || len(pos) > 0 || *wait <= 0 {
		return errors.New(coordinatorSupervisorRestartUsage)
	}
	getenv := env.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	switch {
	case cfg.claudeLayer2():
		return errors.New("Layer 2 is a Claude Code session in a herdr pane, not a supervisor process: `quartermaster coordinator restart` resumes it on the new build")
	case !cfg.Delegated() || cfg.execBackend() != rpcBackend:
		return errors.New("restart --supervisor requires delegated pi-rpc: there is no quartermaster-exec supervisor otherwise")
	case getenv(layerEnv) == layerExec || getenv(layerEnvLegacy) == layerExec:
		return errors.New("restart is an operator control, not a Layer 2 command")
	}
	progress := out
	if *jsonOut {
		progress = os.Stderr
	}
	res, err := restartCoordinatorSupervisor(*wait, func(line string) { fmt.Fprintln(progress, line) })
	if *jsonOut && (err == nil || res.Method != "") {
		if werr := writeJSONLine(out, res); werr != nil {
			return werr
		}
	} else if err == nil {
		fmt.Fprintln(out, res)
	}
	return err
}

// restartCoordinatorSupervisor brings quartermaster-exec onto the installed
// binary and waits up to wait for it to answer again, running it: a reexec in
// place, or a stop and a start for a supervisor from before reexec, or a
// start when none runs. It confirms that the supervisor that answers runs
// the installed build. say reports progress.
func restartCoordinatorSupervisor(wait time.Duration, say func(string)) (supervisorRestart, error) {
	var res supervisorRestart
	bin, err := installedQuartermasterPath()
	if err != nil {
		return res, fmt.Errorf("find the installed quartermaster binary: %w", err)
	}
	if err := checkReexecBinary(bin); err != nil {
		return res, err
	}
	res.Binary = bin
	before, err := coordinatorExecStatusNow()
	if err != nil {
		return res, err
	}
	res.FromPID, res.FromGeneration, res.FromBuild = before.PID, before.Generation, before.Build.short()
	res.QueuedBefore, res.OpenBefore = before.Pending, before.ActiveDelegations
	if r := before.Rotation; !before.Alive && r != nil && (r.Result == "failed" || r.Result == "starting") {
		return res, fmt.Errorf("a session restart is unfinished (%s); settle it with `quartermaster coordinator restart` first (see `quartermaster coordinator status`)", r.Result)
	}
	if !before.Alive {
		res.Method = supervisorRestartStart
		say("quartermaster-exec is not running; starting it on the installed build")
		if _, err := startCoordinatorExecWith(bin, coordinatorExecServeArgv(), coordinatorExecStartWait); err != nil {
			return res, err
		}
		return awaitSupervisorRestart(res, before, time.Now().Add(wait))
	}
	_, err = coordinatorExecCall(coordinatorExecRequest{Op: "reexec", Binary: bin, Generation: before.Generation})
	switch {
	case err == nil:
		res.Method = supervisorRestartReexec
		if before.Busy {
			say(fmt.Sprintf("quartermaster-exec (pid %d) restarts once pi finishes its running turn", before.PID))
		}
	case strings.Contains(err.Error(), `unknown operation "reexec"`):
		// A supervisor built before reexec: stop it, then start the
		// installed build. Its receipts carry the queue over, as in place.
		res.Method = supervisorRestartStopStart
		say(fmt.Sprintf("quartermaster-exec (pid %d, build %s) predates in-place restarts: stopping it (pi finishes its running turn first), then starting the installed build", before.PID, before.Build.short()))
		if err := stopCoordinatorExec(wait); err != nil {
			return res, fmt.Errorf("%w; once it has stopped, `quartermaster coordinator restart --supervisor` starts the installed build", err)
		}
		if _, err := startCoordinatorExecWith(bin, coordinatorExecServeArgv(), coordinatorExecStartWait); err != nil {
			return res, err
		}
	default:
		return res, err
	}
	return awaitSupervisorRestart(res, before, time.Now().Add(wait))
}

// awaitSupervisorRestart waits until a generation other than before's
// answers, and checks it runs the installed build.
func awaitSupervisorRestart(res supervisorRestart, before coordinatorExecStatus, deadline time.Time) (supervisorRestart, error) {
	for {
		st, err := coordinatorExecStatusNow()
		if err == nil && st.Alive && st.Generation != "" && st.Generation != before.Generation {
			res.PID, res.Generation, res.SessionID = st.PID, st.Generation, st.SessionID
			res.Resumed = before.SessionID != "" && st.SessionID == before.SessionID
			res.Queued, res.Open = st.Pending, st.ActiveDelegations
			res.Build = checkProcessBuild(st.PID, loadInstalledBinary(), st.Build)
			switch {
			case st.ReexecError != "":
				return res, errors.New(st.ReexecError)
			case res.Build.stale():
				return res, fmt.Errorf("quartermaster-exec (pid %d) answers again, but %s", st.PID, res.Build.Detail)
			}
			return res, nil
		}
		if err == nil && st.Generation != before.Generation && st.Phase == execPhaseFailed {
			return res, fmt.Errorf("quartermaster-exec failed to start: %s (see `quartermaster coordinator status`)", st.Error)
		}
		// The supervisor exec.json names is gone without answering: the new
		// image exited before it got going (a config it refused, say).
		// Nothing will bring it back by itself.
		if m, merr := loadCoordinatorExecMeta(); err == nil && !st.Alive && merr == nil && m.PID > 0 && !sameProcess(m.PID, m.PIDStart) {
			return res, fmt.Errorf("quartermaster-exec (pid %d) exited during its restart without coming back; see %s and `quartermaster coordinator status`, then start it with `quartermaster coordinator restart --supervisor`", m.PID, filepath.Join(coordinatorExecDir(), "supervisor.log"))
		}
		if time.Now().After(deadline) {
			if res.Method == supervisorRestartReexec {
				res.Pending = true
				return res, fmt.Errorf("%s; it has not answered yet, so check `quartermaster coordinator status` later", res)
			}
			return res, errors.New("quartermaster-exec did not answer again in time; see `quartermaster coordinator status`")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
