package main

// What a closed native worker leaves behind, and the explicit pass that
// cleans up the ones that are provably done. The single-worktree guards in
// rpcmaintenance.go do all the proving; this file only classifies a
// reservation well enough to give honest guidance, and walks the retained
// worktrees applying those same guards one at a time.
import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// rpcReservation is what the saved files say a task's native worker was.
// Reading it proves nothing safe to delete -- rpcMaintenanceLock does that
// under the lease -- but it is enough to stop pointing people at commands
// that were never going to work.
type rpcReservation struct {
	worker   rpcWorker
	status   rpcStatus
	statusOK bool
	// native is a native-dispatch (or completed-fork) reservation whose
	// worktree is the private rpc/<task>/worktree cleanup knows how to judge.
	native bool
	// worktreeFree is a role reservation, a reviewer say, that never had a
	// worktree at all.
	worktreeFree bool
	// excluded says why maintenance won't touch this one, when it won't.
	excluded string
	exists   bool // the native worktree is still on disk
}

func rpcReservationFor(id string) (rpcReservation, bool) {
	var r rpcReservation
	if !rpcExists(id) || rpcLoad(filepath.Join(rpcDir(id), "worker.json"), &r.worker) != nil || r.worker.Task != id {
		return r, false
	}
	r.statusOK = rpcLoad(filepath.Join(rpcDir(id), "status.json"), &r.status) == nil && r.status.Task == id
	_, err := os.Lstat(filepath.Join(rpcDir(id), "worktree"))
	r.exists = err == nil
	w := r.worker
	switch {
	case w.Adoption != nil || w.Handoff != nil:
		r.excluded = "its checkout came from an adopted or handed-off session, so rpc cleanup doesn't touch it"
	case w.Fork != nil && !w.Fork.Ready:
		r.excluded = "its fork never finished preparing, so rpc cleanup doesn't touch it"
	case w.Cwd == filepath.Join(rpcDir(id), "worktree") && w.Branch != "":
		r.native = true
	case w.Branch == "":
		r.worktreeFree = true
	default:
		r.excluded = fmt.Sprintf("its checkout at %s wasn't created as a native dispatch, so rpc cleanup doesn't touch it", w.Cwd)
	}
	return r, true
}

// live reports a recorded supervisor or pi process that still exists. The
// lease is the real proof and cleanup takes it; this only decides whether
// guidance should mention `rpc stop`, and a reused PID erring toward "still
// running" is the safe direction for a sentence.
func (r rpcReservation) live() bool {
	return r.statusOK && (processAlive(r.status.PID) || processAlive(r.status.ChildPID))
}

// rpcStoppable reports a supervisor `rpc stop` can actually reach. A live pi
// child under a dead supervisor still holds the lease, but there's no socket
// to stop it through, and a recorded PID can belong to somebody else by now,
// so the socket answering is the proof. Dialling and hanging up is harmless:
// the supervisor's handler reads no request and returns.
// A variable only so tests can answer from a short path: their temporary
// directories run longer than a unix socket address allows.
var rpcDialControl = func(path string) (net.Conn, error) {
	return net.DialTimeout("unix", path, 250*time.Millisecond)
}

func rpcStoppable(id string, r rpcReservation) bool {
	if !r.statusOK || !processAlive(r.status.PID) {
		return false
	}
	c, err := rpcDialControl(rpcSocket(id))
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// rpcStateRetention answers the question "retained on purpose" used to leave
// hanging. No schedule expires this state and no command deletes it --
// `rpc retain` can at most bound an eligible worker's event log -- so saying
// that plainly beats letting the operator assume some expiry will eventually
// take it.
const rpcStateRetention = "its rpc state (the reservation, any saved session, receipts and logs) is retained on purpose, with no automatic expiry and no command that deletes it -- cleanup only ever removes the worktree"

// rpcCleanupAdvice is the sentence a closed notice or a refused resolve
// should carry for a native worker, and whether there's anything to remove.
// It names a command only when that command can actually do the job: a
// reviewer with no worktree gets no command, a worker whose supervisor is
// already gone isn't told to stop a socket nobody listens on, and a checkout
// cleanup would refuse gets the reason it stays instead. Those checks are
// the command's own (rpcMaintenanceIdentity and rpcCleanupCheckout, plus the
// breaker the printed command would run into), not second copies that can
// drift from it. What stays conditional is the tree itself -- clean and
// merged by exact head -- and the sentence says so.
func rpcCleanupAdvice(cfg Config, b Task, r rpcReservation) (advice string, removable bool) {
	advice, removable, _ = rpcCleanupAdviceState(cfg, b, r)
	return advice, removable
}

func rpcCleanupAdviceState(cfg Config, b Task, r rpcReservation) (advice string, removable, inspect bool) {
	advice, removable, inspect = rpcWorktreeAdvice(cfg, b, r)
	return advice + "; " + rpcStateRetention, removable, inspect
}

func rpcWorktreeAdvice(cfg Config, b Task, r rpcReservation) (advice string, removable, inspect bool) {
	id := b.ID
	breaker := breakerTripped(id)
	// `rpc stop` goes through the same gate as cleanup, so a tripped breaker
	// refuses it too, and guidance mustn't offer either command.
	stoppable := !breaker && rpcStoppable(id, r)
	retained := func(reason string) (string, bool, bool) {
		if stoppable {
			return fmt.Sprintf("its native worker is still running; `quartermaster rpc stop %s` stops it, but its worktree is retained for inspection: %s", id, reason), false, true
		}
		return "its native worktree is retained for inspection: " + reason, false, true
	}
	switch {
	case r.worktreeFree:
		return "it had no native worktree, so there's nothing to clean up", false, false
	case r.excluded != "":
		return r.excluded, false, false
	case !r.exists:
		// Gone isn't always done: an interrupted removal can leave the
		// registration behind, and a checkpoint that doesn't match needs a
		// person either way. No checkpoint at all is the plain case.
		if _, err := rpcCleanupCheckout(cfg, b, r.worker, rpcCleanupEnv{git: gitRun}); err != nil {
			return "its native worktree is gone, but its cleanup state is retained for inspection: " + err.Error(), false, true
		}
		return "its native worktree is already removed", false, false
	case !r.statusOK:
		return retained("the saved status is missing or unreadable")
	}
	noSession, err := rpcMaintenanceIdentity(id, r.worker, r.status)
	if err != nil {
		return retained(err.Error())
	}
	// A saved error survives an ordinary stop, so a live worker carrying one
	// must not be promised stop-then-cleanup.
	if r.status.Error != "" {
		return retained(rpcOwnerGone(r.status).Error())
	}
	if breaker {
		// The command as printed runs as the coordinator, and the gate
		// refuses automated steps while the breaker is tripped.
		return retained(fmt.Sprintf("the task's circuit breaker is tripped, so automated steps are paused; the operator resets it with `quartermaster breaker reset %s`", id))
	}
	if _, err := rpcCleanupCheckout(cfg, b, r.worker, rpcCleanupEnv{git: gitRun}); err != nil {
		return retained(err.Error())
	}
	if stoppable {
		return fmt.Sprintf("its native worker is still running; `quartermaster rpc stop %s` stops it, then `quartermaster rpc cleanup %s --yes` removes the worktree if it's clean and merged", id, id), true, false
	}
	if r.live() {
		return retained("a recorded supervisor or pi process is still alive, but no control socket answers, so there's nothing `rpc stop` can reach")
	}
	if err := rpcOwnerGone(r.status); err != nil {
		return retained(err.Error())
	}
	if !rpcLeaseFree(id) {
		return retained("its session lease is still held, even though the recorded processes are gone")
	}
	prefix := ""
	if rpcDisconnected(r.status) {
		prefix = "its supervisor is already gone, so no stop is needed; "
	}
	if noSession {
		prefix += "its first start died before any prompt, so no saved session ever existed and there's no conversation to resume; "
	}
	return fmt.Sprintf("%s`quartermaster rpc cleanup %s --yes` removes its native worktree if it's clean and merged (drop --yes to preview, --all for every retained worktree)", prefix, id), true, false
}

// rpcClosedSuffix is the closed inbox item's ending for a native worker.
// The ticker never runs maintenance itself, and it mustn't suggest resolve
// here: resolve has refused every native reservation since they existed,
// which is how the operator ended up with a notice per task and no way to
// act on any of them.
func rpcClosedSuffix(cfg Config, b Task) (string, bool) {
	r, ok := rpcReservationFor(b.ID)
	if !ok {
		if rpcExists(b.ID) {
			return "; its rpc reservation couldn't be read, so its state is retained for inspection; " + rpcStateRetention, true
		}
		return "", false
	}
	advice, _ := rpcCleanupAdvice(cfg, b, r)
	return "; " + advice, true
}

// rpcResolveNative answers `resolve` for a task that ran as a native worker.
// Resolve still never runs maintenance -- that stays an explicit, previewable
// command -- but it stops dead-ending: nothing-to-remove cases succeed with
// the reason, and a worktree that is really there gets the exact commands
// that remove it, including after `rpc stop` and when there's no supervisor
// left to stop. --force doesn't override any of it.
func rpcResolveNative(cfg Config, id string) (string, error, bool) {
	r, ok := rpcReservationFor(id)
	if !ok {
		if rpcExists(id) {
			return "", fmt.Errorf("%s has an rpc reservation that couldn't be read; its state is retained for inspection; %s (docs/pi-rpc-maintenance.md)", id, rpcStateRetention), true
		}
		return "", nil, false
	}
	b, err := Tasks{}.Show(id)
	if err != nil {
		return "", err, true
	}
	if b.Status != StatusClosed {
		return "", fmt.Errorf("%s is %s; native cleanup requires a closed task, and --force doesn't override that; %s", id, b.Status, rpcStateRetention), true
	}
	advice, removable, inspect := rpcCleanupAdviceState(cfg, b, r)
	if !removable {
		if inspect || r.exists && !r.worktreeFree {
			return "", fmt.Errorf("%s: %s (docs/pi-rpc-maintenance.md)", id, advice), true
		}
		return "nothing to remove: " + advice, nil, true
	}
	return "", fmt.Errorf("%s: resolve never runs native maintenance, but %s", id, advice), true
}

// One retained worktree in the --all report. Every item carries either the
// proof that made it eligible or the plain reason it stays; a cleanup that
// can't explain itself shouldn't delete.
type rpcCleanupItem struct {
	Task      string   `json:"task"`
	Worktree  string   `json:"worktree"`
	Status    string   `json:"status"` // eligible, removed, kept or failed
	Bytes     int64    `json:"bytes"`
	Head      string   `json:"head,omitempty"`
	Branch    string   `json:"branch,omitempty"`
	Proof     string   `json:"proof,omitempty"`
	Build     []string `json:"build_output,omitempty"`
	NoSession bool     `json:"no_session,omitempty"` // no conversation ever existed
	Reason    string   `json:"reason,omitempty"`
}

type rpcCleanupAllReport struct {
	Applied      bool             `json:"applied"`
	Scanned      int              `json:"scanned"`
	Eligible     int              `json:"eligible"`
	Removed      int              `json:"removed"`
	Kept         int              `json:"kept"`
	Failed       int              `json:"failed,omitempty"`
	Bytes        int64            `json:"bytes"` // eligible (preview) or removed (apply)
	KeptBytes    int64            `json:"kept_bytes"`
	Items        []rpcCleanupItem `json:"items"`
	RetainedNote string           `json:"retained"`
}

const rpcCleanupRetained = "branches, reservations, saved sessions, receipts and logs stay; only the worktree directories go"

// rpcCleanupAll previews, and with apply removes, every retained native
// worktree the single-task guards prove safe. Active tasks are skipped by
// status before any guard or git command runs in their checkout, so a worker that's
// mid-task -- or a sibling agent in a worktree of its own, which this never
// enumerates at all -- can't be touched. The rest go through
// rpcMaintenanceOne unchanged: lease, gone owner, closed task, clean tree,
// merged by exact head or ancestry, recheck, git's non-force removal.
func rpcCleanupAll(cfg Config, by string, apply bool) (rpcCleanupAllReport, error) {
	report := rpcCleanupAllReport{Applied: apply, RetainedNote: rpcCleanupRetained}
	entries, err := os.ReadDir(rpcRoot())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return report, nil
		}
		return report, err
	}
	var ids []string
	for _, e := range entries {
		if !e.IsDir() || !rpcIDRE.MatchString(e.Name()) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(rpcDir(e.Name()), "worktree")); err == nil {
			ids = append(ids, e.Name())
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		item := rpcCleanupItem{Task: id, Worktree: filepath.Join(rpcDir(id), "worktree"), Status: "kept"}
		item.Bytes = rpcWorktreeBytes(item.Worktree)
		keep := func(reason string) { item.Reason = reason }
		r, ok := rpcReservationFor(id)
		switch {
		case !ok:
			keep("no readable rpc reservation next to the worktree, so nothing says whose it is")
		case !r.native:
			advice, _ := rpcCleanupAdvice(cfg, Task{ID: id}, r)
			keep(advice)
		default:
			b, err := Tasks{}.Show(id)
			switch {
			case err != nil:
				keep("the task couldn't be read from the store: " + err.Error())
			case b.Status != StatusClosed:
				keep(fmt.Sprintf("task is %s; active worktrees are never cleaned up", b.Status))
			case !cfg.isOperator(by) && breakerTripped(id):
				// The apply gate would refuse this one, so the preview
				// shouldn't promise it.
				keep(fmt.Sprintf("the task's circuit breaker is tripped, so automated steps are paused; the operator resets it with `quartermaster breaker reset %s`", id))
			default:
				one, err := rpcMaintenanceOne(cfg, "cleanup", id, by, apply, 0)
				item.Head, item.Branch, item.Proof, item.Build, item.NoSession = one.Head, one.Branch, one.Proof, one.Build, one.NoSession
				switch {
				case err != nil && one.Change && !one.Applied:
					item.Status, item.Reason = "failed", err.Error()
				case err != nil && one.Applied:
					item.Status, item.Reason = "removed", err.Error()
				case err != nil:
					keep(err.Error())
				case !one.Change:
					keep(one.Message)
				case apply:
					item.Status = "removed"
				default:
					item.Status = "eligible"
				}
			}
		}
		report.Items = append(report.Items, item)
	}
	report.Scanned = len(report.Items)
	for _, item := range report.Items {
		switch item.Status {
		case "eligible":
			report.Eligible++
			report.Bytes += item.Bytes
		case "removed":
			report.Removed++
			report.Bytes += item.Bytes
		case "failed":
			report.Failed++
			report.KeptBytes += item.Bytes
		default:
			report.Kept++
			report.KeptBytes += item.Bytes
		}
	}
	return report, nil
}

// rpcWorktreeBytes is the disk a worktree actually holds: allocated blocks,
// hard links counted once within the tree. Errors shrink the number rather
// than fail the pass, since the size is for the operator's judgement and
// never part of a safety check.
func rpcWorktreeBytes(root string) int64 {
	var total int64
	seen := map[[2]uint64]bool{}
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			if st.Nlink > 1 && !fi.IsDir() {
				key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
				if seen[key] {
					return nil
				}
				seen[key] = true
			}
			total += st.Blocks * 512
			return nil
		}
		if !fi.IsDir() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func rpcHumanBytes(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	v, i := float64(n), 0
	for v >= 1024 && i < len(units)-1 {
		v, i = v/1024, i+1
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

func rpcCleanupAllCmd(cfg Config, by string, apply, jsonOut bool, out io.Writer) error {
	report, err := rpcCleanupAll(cfg, by, apply)
	if err != nil {
		return err
	}
	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		rpcCleanupAllText(report, out)
	}
	if report.Failed > 0 {
		return fmt.Errorf("%d removal(s) failed after their preview proved them safe; see the report above", report.Failed)
	}
	return nil
}

func rpcCleanupAllText(r rpcCleanupAllReport, out io.Writer) {
	if r.Scanned == 0 {
		fmt.Fprintln(out, "no retained native worktrees")
		return
	}
	verb, count := "eligible", r.Eligible
	if r.Applied {
		verb, count = "removed", r.Removed
	}
	fmt.Fprintf(out, "%d retained native worktree(s): %d %s (%s), %d kept (%s)", r.Scanned, count, verb, rpcHumanBytes(r.Bytes), r.Kept+r.Failed, rpcHumanBytes(r.KeptBytes))
	if r.Failed > 0 {
		fmt.Fprintf(out, ", %d failed", r.Failed)
	}
	fmt.Fprintln(out)
	section := func(title, status string) {
		var items []rpcCleanupItem
		for _, item := range r.Items {
			if item.Status == status {
				items = append(items, item)
			}
		}
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(out, "\n%s:\n", title)
		for _, item := range items {
			fmt.Fprintf(out, "  %s  %s\n", item.Task, rpcHumanBytes(item.Bytes))
			if item.Proof != "" {
				fmt.Fprintf(out, "      %s\n", item.Proof)
			}
			if item.NoSession {
				fmt.Fprintln(out, "      no saved session ever existed: its first start died before any prompt, so there's no conversation to resume")
			}
			if len(item.Build) > 0 {
				fmt.Fprintf(out, "      build output that goes with it: %s\n", strings.Join(item.Build, ", "))
			}
			if item.Reason != "" {
				fmt.Fprintf(out, "      %s\n", item.Reason)
			}
		}
	}
	if r.Applied {
		section("Removed", "removed")
	} else {
		section("Eligible", "eligible")
	}
	section("Failed", "failed")
	section("Kept, and why", "kept")
	fmt.Fprintf(out, "\n%s.\n", rpcCleanupRetained)
	if !r.Applied && r.Eligible > 0 {
		fmt.Fprintln(out, "dry run: nothing was removed. `quartermaster rpc cleanup --all --yes` removes the eligible ones, rechecking each one as it goes.")
	}
}

// rpcExtractAll pulls cleanup's own --all out of the arguments before the
// shared flags parse. It belongs to this one subcommand, and putting it in
// the shared set would advertise it on every command's help.
func rpcExtractAll(args []string) (rest []string, all bool) {
	for _, a := range args {
		if a == "--all" || a == "-all" {
			all = true
			continue
		}
		rest = append(rest, a)
	}
	return rest, all
}
