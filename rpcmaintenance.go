package main

// Maintenance is explicit and offline. Never unlink the lease/reservation or
// touch adopted/TUI checkouts, saved sessions, receipts, parking or inboxes.
import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type RPCRetentionConfig struct {
	EventBytes int64 `toml:"event_bytes"` // 0 disables retention; no scheduled work
}

const rpcRetentionGap = "quartermaster_retention_gap"
const rpcRetentionReserve = 512

type rpcLogGap struct {
	Type    string `json:"type"`
	Bytes   int64  `json:"removed_bytes"`
	Records int64  `json:"removed_records"`
}

type rpcMaintenanceReport struct {
	Operation string   `json:"operation"`
	Task      string   `json:"bead"` // compat: phase B (#434)
	Applied   bool     `json:"applied"`
	Change    bool     `json:"change"` // would change (preview), or did change (apply)
	Before    int64    `json:"before_bytes,omitempty"`
	After     int64    `json:"after_bytes,omitempty"`
	Removed   int64    `json:"removed_records,omitempty"`
	Worktree  string   `json:"worktree,omitempty"`
	Head      string   `json:"head,omitempty"`
	Branch    string   `json:"branch,omitempty"`       // the branch actually checked out, which a worker may have renamed
	Proof     string   `json:"proof,omitempty"`        // why the head counts as merged, in plain words
	Build     []string `json:"build_output,omitempty"` // ignored build-output directories removal will take with it
	NoSession bool     `json:"no_session,omitempty"`   // no conversation ever existed; the first start died before any prompt
	Message   string   `json:"message"`
}

type rpcCleanupRecord struct {
	Task   string    `json:"bead"` // compat: phase B (#434)
	Cwd    string    `json:"cwd"`
	Repo   string    `json:"repo"`
	Head   string    `json:"head"`
	Branch string    `json:"branch,omitempty"`
	Phase  string    `json:"phase"` // intent or removed; both fence resume
	At     time.Time `json:"at"`
}

func rpcCleanupPath(id string) string { return filepath.Join(rpcDir(id), "cleanup.json") }

func rpcCleanupBarrier(id string) error {
	if _, err := os.Lstat(rpcCleanupPath(id)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("worktree cleanup recorded or unreadable; inspect cleanup.json and restore the recorded checkout before explicitly clearing the cleanup checkpoint; no resume attempted")
	}
	return nil
}

// Require canonical paths: neither a symlinked root nor a symlinked artifact
// can turn maintenance into removal of another worker's evidence.
func rpcMaintenancePath(path string, dir bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("noncanonical maintenance path: %s", path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if real != path {
		return fmt.Errorf("symlinked maintenance path: %s", path)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if dir && !fi.IsDir() || !dir && !fi.Mode().IsRegular() {
		return fmt.Errorf("unexpected maintenance artifact: %s", path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !dir && ok && st.Nlink != 1 {
		return fmt.Errorf("hard-linked maintenance artifact: %s", path)
	}
	return nil
}

// rpcMaintenanceArtifacts proves the three files every identity check reads
// are present and canonical. A missing one can't be worked around: nothing
// else says whose checkout this is.
func rpcMaintenanceArtifacts(id string) error {
	for _, name := range []string{"worker.json", "lease", "status.json"} {
		if err := rpcMaintenancePath(filepath.Join(rpcDir(id), name), false); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("the worker's %s is missing, so its identity can't be proved; the checkout stays for inspection", name)
			}
			return err
		}
	}
	return nil
}

// rpcMaintenanceIdentity is the one identity proof maintenance and the
// guidance that points at it share, so a closed notice or a refused resolve
// can't recommend a cleanup the command was always going to refuse. The
// caller that deletes anything also holds the lease and proves the owner
// gone; this covers the saved files themselves.
//
// A saved session has to match, with one exception that isn't a weakening:
// a worker whose first start died before any prompt has no session because
// no conversation ever existed, and rpcUnpromptedFirstStart proves that
// negative from the empty receipts, the absent or empty session file, and a
// complete event log with no turn in it. Requiring a session file there
// stranded a clean, merged checkout forever, with no supported way to remove
// it, in defence of a conversation there was nothing to resume. Anything
// short of that proof -- a receipt, a turn, a fork, a rotated or mismatched
// session, a pruned log -- keeps refusing, because then a conversation may
// exist and its absence is itself the thing to inspect. noSession reports
// the proven case so previews and retention can treat it honestly.
func rpcMaintenanceIdentity(id string, w rpcWorker, st rpcStatus) (noSession bool, err error) {
	if err := rpcMaintenanceArtifacts(id); err != nil {
		return false, err
	}
	if w.Fork != nil && (st.SessionID != w.Fork.SessionID || st.SessionFile != w.Fork.SessionFile) {
		return false, errors.New("fork session identity mismatch; preserve worker and inspect fork-status")
	}
	if err := rpcMaintenanceSavedSession(id, w, st); err != nil {
		if !rpcNoConversation(id, w, st) {
			return false, err
		}
		noSession = true
	}
	if err := rpcMaintenanceReceipts(id); err != nil {
		return false, err
	}
	return noSession, nil
}

func rpcMaintenanceSavedSession(id string, w rpcWorker, st rpcStatus) error {
	if st.SessionID == "" || !inside(st.SessionFile, filepath.Join(rpcDir(id), "sessions")) {
		return errors.New("the saved native session identity is unavailable, and the receipts and event log don't prove no conversation ever existed; the checkout stays for inspection")
	}
	if err := rpcMaintenancePath(st.SessionFile, false); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return errors.New("the saved session file is missing, and the receipts and event log don't prove no conversation ever existed; the checkout stays for inspection")
		}
		return err
	}
	return rpcMaintenanceSession(st, w.Cwd)
}

// rpcNoConversation is the deletion-grade form of the resume proof. Resume
// only risks starting fresh, so its helper reads what it finds; cleanup
// removes a checkout, so the evidence first has to be the worker's own --
// canonical, regular files, because a symlinked event log pointing at
// /dev/null would otherwise satisfy "no turn" perfectly, and a FIFO would
// hang the ticker while it composed a notice. The log then has to hold
// startup and nothing else: the resume helper rejects turn starts, but a
// damaged log can carry a message_end or a tool_execution_end with its start
// records gone, and those are positive evidence a conversation happened.
// Unknown record types refuse too. A future pi that emits something new at
// startup keeps its checkout until someone teaches this list, which is the
// safe direction for a deletion.
func rpcNoConversation(id string, w rpcWorker, st rpcStatus) bool {
	for _, a := range []struct {
		path string
		dir  bool
	}{
		{filepath.Join(rpcDir(id), "sessions"), true},
		{filepath.Join(rpcDir(id), "requests"), true},
		{filepath.Join(rpcDir(id), "events.jsonl"), false},
	} {
		if rpcMaintenancePath(a.path, a.dir) != nil {
			return false
		}
	}
	if st.SessionFile != "" {
		if _, err := os.Lstat(st.SessionFile); err == nil {
			if rpcMaintenancePath(st.SessionFile, false) != nil {
				return false
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	// The resume helper doesn't look at these, but each one is a run that
	// happened: a finished run's timestamp, a session a rotation replaced,
	// work the supervisor was tracking when it last saved.
	if !st.RunEnded.IsZero() || st.RotatedFrom != "" || st.Current != "" || st.Activity != "" {
		return false
	}
	// The supervisor persists "working" when it admits a request and
	// "blocked" for a dialog or a stranded steer, so either phase beside
	// empty receipts is evidence that doesn't agree with itself.
	switch st.Phase {
	case "starting", "idle", "stopped", "parked":
	default:
		return false
	}
	return rpcUnpromptedFirstStart(id, w, st) && rpcEventsOnlyStartup(id)
}

func rpcEventsOnlyStartup(id string) bool {
	f, err := os.Open(filepath.Join(rpcDir(id), "events.jsonl"))
	if err != nil {
		return false
	}
	defer f.Close()
	startup := true
	err = readRPCLog(f, func(raw []byte) error {
		var rec rpcRecord
		var probe struct {
			Oversized *int `json:"quartermaster_oversized"`
		}
		if json.Unmarshal(raw, &rec) != nil || json.Unmarshal(raw, &probe) != nil || probe.Oversized != nil {
			// An oversized stub keeps the type and drops the payload, so a
			// queue_update full of steering would decode as an empty queue.
			startup = false
			return nil
		}
		switch rec.Type {
		case "extension_error", "session_start":
		case "extension_ui_request":
			// Extensions paint status and widgets at startup, and they also
			// ask questions mid-turn. A dialog, and the quartermaster.ask
			// status a guarded tool call sets, are evidence of work.
			switch rec.Method {
			case "setWidget", "setTitle", "notify":
			case "setStatus":
				if rec.StatusKey == "quartermaster.ask" {
					startup = false
				}
			default:
				startup = false
			}
		case "response":
			// get_state is the only command startup sends, and its payload
			// has to agree that nothing is happening: a streaming, compacting
			// or queued worker, or one already holding messages, is a
			// conversation whatever the rest of the log says. Missing fields
			// refuse, because an incomplete answer proves nothing.
			var state struct {
				Streaming  *bool `json:"isStreaming"`
				Compacting *bool `json:"isCompacting"`
				Pending    *int  `json:"pendingMessageCount"`
				Messages   *int  `json:"messageCount"`
			}
			if rec.Command != "get_state" || !rec.Success || json.Unmarshal(rec.Data, &state) != nil ||
				state.Streaming == nil || state.Compacting == nil || state.Pending == nil || state.Messages == nil ||
				*state.Streaming || *state.Compacting || *state.Pending != 0 || *state.Messages != 0 {
				startup = false
			}
		case "queue_update":
			// An empty queue can be startup noise; anything queued was
			// said to this worker.
			var queue struct {
				Steering []json.RawMessage `json:"steering"`
				FollowUp []json.RawMessage `json:"followUp"`
			}
			if json.Unmarshal(raw, &queue) != nil || len(queue.Steering) > 0 || len(queue.FollowUp) > 0 {
				startup = false
			}
		default:
			startup = false
		}
		return nil
	})
	return startup && errors.Is(err, io.EOF)
}

func rpcMaintenanceLock(id string) (*os.File, rpcWorker, bool, error) {
	var w rpcWorker
	if !rpcIDRE.MatchString(id) {
		return nil, w, false, errors.New("invalid task id")
	}
	if err := rpcMaintenanceArtifacts(id); err != nil {
		return nil, w, false, err
	}
	// Open the existing inode, never create or replace it (also in dry runs).
	lease, err := os.OpenFile(filepath.Join(rpcDir(id), "lease"), os.O_RDWR, 0)
	if err != nil {
		return nil, w, false, err
	}
	fail := func(err error) (*os.File, rpcWorker, bool, error) { lease.Close(); return nil, w, false, err }
	if err = syscall.Flock(int(lease.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fail(fmt.Errorf("the worker is still running (its session lease is held); stop it with quartermaster rpc stop %s first", id))
	}
	if err = rpcLoad(filepath.Join(rpcDir(id), "worker.json"), &w); err != nil {
		return fail(err)
	}
	if w.Task != id || w.Adoption != nil || w.Handoff != nil || w.Cwd != filepath.Join(rpcDir(id), "worktree") || w.Branch == "" {
		return fail(errors.New("not a native-dispatch worktree (adopted, handoff, TUI and worktree-free reservations are preserved); maintenance requires a native-dispatch reservation"))
	}
	if w.Fork != nil && !w.Fork.Ready {
		return fail(errors.New("incomplete fork reservation; preserve worker and inspect fork-status"))
	}
	var st rpcStatus
	if err = rpcLoad(filepath.Join(rpcDir(id), "status.json"), &st); err != nil {
		return fail(err)
	}
	if st.Task != id {
		return fail(errors.New("saved status belongs to another task; preserve worker and inspect status"))
	}
	if err = rpcOwnerGone(st); err != nil {
		return fail(err)
	}
	noSession, err := rpcMaintenanceIdentity(id, w, st)
	if err != nil {
		return fail(err)
	}
	return lease, w, noSession, nil
}

// rpcOwnerGone says whether the saved status proves nobody owns the worker
// any more. The caller that deletes anything also holds the session lease,
// which the supervisor and its pi child both inherit, so a free lease is the
// load-bearing proof; this check adds the recorded processes and refuses the
// states that need a human instead. A worker that stopped cleanly qualifies,
// and so does one whose supervisor and pi are simply gone -- its saved phase
// still says idle or working, no control socket answers, and `rpc stop` can
// never reach it, which used to leave its worktree with no cleanup path at
// all short of resuming it just to stop it. Failed, errored, mid-stop and
// unknown phases stay refused.
func rpcOwnerGone(st rpcStatus) error {
	if st.Error != "" {
		return fmt.Errorf("saved status carries an error (%s); preserve worker and inspect status", shortTitle(st.Error, 120))
	}
	if processAlive(st.PID) || processAlive(st.ChildPID) {
		return fmt.Errorf("a recorded supervisor or pi process is still alive (or its PID was reused); stop it with quartermaster rpc stop %s, or inspect status", st.Task)
	}
	switch st.Phase {
	case "stopped":
		if st.ChildPID != 0 {
			return errors.New("stopped status still records a pi process; preserve worker and inspect status")
		}
		return nil
	case "idle", "working", "starting", "blocked", "parked":
		if st.GracefulStopRequested {
			return errors.New("a graceful stop was requested but never confirmed; preserve worker and inspect status")
		}
		return nil
	default:
		return fmt.Errorf("saved phase %q doesn't prove the owner is gone; preserve worker and inspect status", st.Phase)
	}
}

// rpcDisconnected is the gone-but-never-stopped case above: worth naming in
// guidance, because telling the operator to run `rpc stop` first would send
// them at a socket nobody listens on.
func rpcDisconnected(st rpcStatus) bool {
	return st.Phase != "stopped" && rpcOwnerGone(st) == nil
}

func rpcMaintenanceSession(st rpcStatus, cwd string) error {
	f, err := os.Open(st.SessionFile)
	if err != nil {
		return err
	}
	defer f.Close()
	line, err := bufio.NewReaderSize(f, 64<<10).ReadSlice('\n')
	if err != nil {
		return fmt.Errorf("saved session header: %w", err)
	}
	var header struct {
		Type    string
		Version int
		ID      string
		Cwd     string
	}
	if json.Unmarshal(line, &header) != nil || header.Type != "session" || header.Version != 3 || header.ID != st.SessionID || header.Cwd != cwd {
		return errors.New("saved session header does not match reservation/status")
	}
	return nil
}

func rpcMaintenanceReceipts(id string) error {
	dir := filepath.Join(rpcDir(id), "requests")
	if err := rpcMaintenancePath(dir, true); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			return errors.New("unexpected request artifact; preserve reconciliation evidence")
		}
		path := filepath.Join(dir, e.Name())
		if err := rpcMaintenancePath(path, false); err != nil {
			return err
		}
		var r rpcReceipt
		if err := rpcLoad(path, &r); err != nil {
			return err
		}
		if (r.State != "accepted" && r.State != "rejected") || r.ID+".json" != e.Name() || r.Hash == "" || r.Response.Type != "response" || r.Response.ID != r.ID || r.Response.Command == "" || (r.State == "accepted") != r.Response.Success {
			return errors.New("incomplete request receipt; preserve reconciliation evidence")
		}
	}
	return nil
}

// Responses and extension dialogs/errors are always protected, even if a
// future protocol adds a response kind this version doesn't understand.
func rpcProtectedEvent(typ string) bool {
	return typ == "response" || typ == "extension_ui_request" || typ == "extension_error"
}

func rpcWalkRetention(f *os.File, fn func([]byte, string) error) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	err := readRPCLog(f, func(raw []byte) error {
		var record struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &record) != nil || record.Type == "" {
			return errors.New("malformed event log; preserve for investigation")
		}
		return fn(raw, record.Type)
	})
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err // partial records are not permission to discard evidence
}

// Two streaming passes, bounded by one protocol record. An atomic replacement
// includes the gap record, so a crash cannot publish pruned data without its gap.
// The caller holds the worker lease throughout both passes and publication.
func rpcRetainEvents(id string, limit int64, apply bool, recheck func() error) (rpcMaintenanceReport, error) {
	r := rpcMaintenanceReport{Operation: "retain", Task: id, Message: "sessions, receipts, diagnostics and protected response/dialog events retained"}
	if limit < 1024 {
		return r, errors.New("event retention disabled or invalid; set [rpc_retention] event_bytes or --max-bytes to at least 1024")
	}
	path := filepath.Join(rpcDir(id), "events.jsonl")
	if err := rpcMaintenancePath(path, false); err != nil {
		return r, err
	}
	f, err := os.Open(path)
	if err != nil {
		return r, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return r, err
	}
	r.Before, r.After = fi.Size(), fi.Size()
	var protected, disposable int64
	gap := rpcLogGap{Type: rpcRetentionGap}
	err = rpcWalkRetention(f, func(raw []byte, typ string) error {
		switch {
		case typ == rpcRetentionGap:
			var old rpcLogGap
			if json.Unmarshal(raw, &old) != nil || old.Bytes < 0 || old.Records < 0 {
				return errors.New("invalid retention checkpoint")
			}
			gap.Bytes += old.Bytes
			gap.Records += old.Records
		case rpcProtectedEvent(typ):
			protected += int64(len(raw) + 1)
		default:
			disposable += int64(len(raw) + 1)
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	if r.Before <= limit {
		return r, nil
	}
	budget := limit - protected - rpcRetentionReserve
	if budget < 0 {
		return r, errors.New("protected response/dialog evidence exceeds retention budget; increase it, no evidence removed")
	}
	var tmp *os.File
	if apply {
		tmp, err = os.CreateTemp(filepath.Dir(path), ".retention-*")
		if err != nil {
			return r, err
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		// Reserve a fixed-width first line, filled before publication.
		if _, err = tmp.Write(bytes.Repeat([]byte(" "), rpcRetentionReserve)); err != nil {
			return r, err
		}
	}
	r.After = rpcRetentionReserve
	err = rpcWalkRetention(f, func(raw []byte, typ string) error {
		if typ == rpcRetentionGap {
			return nil
		}
		n := int64(len(raw) + 1)
		keep := rpcProtectedEvent(typ)
		if !keep {
			keep = disposable <= budget
			disposable -= n
		}
		if !keep {
			gap.Bytes += n
			gap.Records++
			r.Removed++
			return nil
		}
		r.After += n
		if tmp != nil {
			_, err := tmp.Write(append(raw, '\n'))
			return err
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	r.Change = true
	if tmp == nil {
		return r, nil
	}
	line, err := json.Marshal(gap)
	if err != nil || len(line) >= rpcRetentionReserve {
		return r, errors.New("retention checkpoint exceeds reserved size")
	}
	line = append(line, bytes.Repeat([]byte(" "), rpcRetentionReserve-1-len(line))...)
	line = append(line, '\n')
	if _, err = tmp.WriteAt(line, 0); err != nil {
		return r, err
	}
	if err = tmp.Sync(); err != nil {
		return r, err
	}
	if err = tmp.Close(); err != nil {
		return r, err
	}
	if recheck != nil {
		if err = recheck(); err != nil {
			return r, err
		}
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return r, err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return r, err
	}
	defer dir.Close()
	if err = dir.Sync(); err != nil {
		return r, err
	}
	r.Applied = true
	return r, nil
}

// rpcCleanupMerged proves a worktree head landed, and says how in plain
// words. The proof never mentions the branch name: workers push a neutral
// remote branch more often than not, and the old lookup by the local branch
// name found no pull request for exactly the worktrees that were done, while
// a squash merge had already broken ancestry. What counts instead:
//
//   - the head itself is in the configured base or in origin's copy of it
//     (a fetch moves only the second, so checking the local branch alone made
//     "fetch and retry" advice that could not work), or
//   - GitHub has a merged pull request whose head is this exact commit, and
//     that pull request's merge commit is in one of those two refs.
//
// A pull request that merely contains the commit, or merged at a different
// head, proves nothing about the commits after it. Lookup errors fail closed,
// except GitHub not knowing the commit at all, which is itself the answer:
// the head was never pushed there.
func rpcCleanupMerged(repo, head, base string, github bool) (string, error) {
	if base == "" || strings.HasPrefix(base, "-") {
		return "", errors.New("invalid configured base branch; no cleanup")
	}
	if !rpcFullSHA(head) {
		return "", fmt.Errorf("worktree head %q isn't a full commit SHA; no cleanup", head)
	}
	// The configured base is one name for every repository, and some of
	// them call it master. Dispatch already resolves that per repository
	// (resolveRPCBaseRef, following origin/HEAD), so cleanup judges a
	// worktree against the same base it was cut from, local and origin's.
	_, base = resolveRPCBaseRef(repo, base)
	refs := []string{base}
	if !strings.HasPrefix(base, "origin/") {
		refs = append(refs, "origin/"+base)
	}
	inBase := func(sha string) string {
		if !rpcFullSHA(sha) {
			return ""
		}
		for _, ref := range refs {
			if _, err := gitRun(repo, "--no-optional-locks", "merge-base", "--is-ancestor", sha, ref); err == nil {
				return ref
			}
		}
		return ""
	}
	if ref := inBase(head); ref != "" {
		return fmt.Sprintf("head %s is in %s", short(head), ref), nil
	}
	where := strings.Join(refs, " or ")
	if !github {
		return "", fmt.Errorf("head %s isn't in %s, and this repository doesn't use GitHub, so there's no merged pull request to prove it landed", short(head), where)
	}
	out, err := (GH{repo: repo}).run("api", "repos/{owner}/{repo}/commits/"+head+"/pulls?per_page=100")
	if err != nil {
		if strings.Contains(err.Error(), "No commit found") {
			return "", fmt.Errorf("head %s isn't in %s and GitHub has never seen it, so its commits look unpushed", short(head), where)
		}
		return "", fmt.Errorf("couldn't ask GitHub whether head %s merged: %w", short(head), err)
	}
	var prs []struct {
		Number   int     `json:"number"`
		State    string  `json:"state"`
		MergedAt *string `json:"merged_at"`
		Merge    string  `json:"merge_commit_sha"`
		Head     struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"head"`
	}
	if err = json.Unmarshal(out, &prs); err != nil {
		return "", fmt.Errorf("couldn't read GitHub's answer for head %s: %w", short(head), err)
	}
	var unmerged, notInBase string
	for _, pr := range prs {
		if pr.Head.SHA != head {
			continue // contains the commit, but later work may sit on top of it
		}
		if pr.MergedAt == nil || *pr.MergedAt == "" || pr.Merge == "" {
			unmerged = fmt.Sprintf("PR #%d has this exact head but hasn't merged", pr.Number)
			continue
		}
		if ref := inBase(pr.Merge); ref != "" {
			remote := ""
			if pr.Head.Ref != "" {
				remote = fmt.Sprintf(" (pushed as %s)", pr.Head.Ref)
			}
			return fmt.Sprintf("PR #%d merged at this exact head%s; its merge commit %s is in %s", pr.Number, remote, short(pr.Merge), ref), nil
		}
		notInBase = fmt.Sprintf("PR #%d merged at this exact head, but its merge commit %s isn't in %s yet; fetch the repository, then retry", pr.Number, short(pr.Merge), where)
	}
	if notInBase != "" {
		return "", errors.New(notInBase)
	}
	if unmerged != "" {
		return "", errors.New(unmerged)
	}
	return "", fmt.Errorf("head %s isn't in %s and no merged pull request has it as its head", short(head), where)
}

func rpcFullSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Helpers are injectable for crash-window tests, not configurable command hooks.
type rpcCleanupEnv struct {
	git     func(string, ...string) (string, error)
	merged  func(string, string, string) (string, error)
	recheck func() error
}

// rpcBuildDirs are directory names a build or a tool cache regenerates.
// The list is deliberately short and evidence-based: it exists because
// `target/` and `node_modules/` are most of the disk a retained worktree
// holds, and refusing every ignored file made cleanup useless for exactly
// the biggest checkouts. Anything ignored that isn't under one of these
// still keeps the worktree, and the preview names every directory removal
// will take, so the operator can see the call before making it.
var rpcBuildDirs = map[string]bool{
	"node_modules": true, "target": true, "dist": true, "build": true,
	".gradle": true, "__pycache__": true, ".ruff_cache": true,
	".pytest_cache": true, ".mypy_cache": true, ".next": true, ".turbo": true,
	"generated-src": true,
}

// rpcBuildOutputDir is the build-output directory an ignored path sits
// under, "" when it doesn't sit under one. A file merely called `dist`
// isn't build output, and only the provider cache under `.terraform` and
// the scratch space under `.wrangler` qualify -- the rest of those two can
// hold local state somebody would miss.
func rpcBuildOutputDir(path string) string {
	segs := strings.Split(strings.TrimSuffix(path, "/"), "/")
	for i, seg := range segs {
		if i == len(segs)-1 {
			break // the file itself, not a directory over it
		}
		if rpcBuildDirs[seg] {
			return strings.Join(segs[:i+1], "/") + "/"
		}
		if (seg == ".terraform" && segs[i+1] == "providers" || seg == ".wrangler" && segs[i+1] == "tmp") && i+2 < len(segs) {
			return strings.Join(segs[:i+2], "/") + "/"
		}
	}
	return ""
}

func rpcPathExamples(paths []string) string {
	if len(paths) <= 3 {
		return strings.Join(paths, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(paths[:3], ", "), len(paths)-3)
}

// rpcCheckoutClean reads `git status --porcelain=v1 -z` output and decides
// whether a checkout holds anything a person could lose. Uncommitted
// tracked changes and untracked files always keep it -- git's own non-force
// removal would refuse those anyway, which is a second lock on the same
// door. Ignored files keep it too, unless every one of them sits under known
// build output, in which case the directories come back for the preview to
// name. The ignored count rides along so a recheck can tell that something
// was still writing to the tree.
func rpcCheckoutClean(status string) (build []string, ignored int, err error) {
	var tracked, untracked, kept []string
	seen := map[string]bool{}
	fields := strings.Split(status, "\x00")
	for i := 0; i < len(fields); i++ {
		entry := fields[i]
		if len(entry) < 4 {
			continue
		}
		code, path := entry[:2], entry[3:]
		if strings.ContainsAny(code, "RC") {
			i++ // -z puts a rename's source in the next field
		}
		switch code {
		case "!!":
			ignored++
			if dir := rpcBuildOutputDir(path); dir == "" {
				kept = append(kept, path)
			} else if !seen[dir] {
				seen[dir] = true
				build = append(build, dir)
			}
		case "??":
			untracked = append(untracked, path)
		default:
			tracked = append(tracked, path)
		}
	}
	slices.Sort(build)
	var why []string
	if len(tracked) > 0 {
		why = append(why, fmt.Sprintf("uncommitted changes in %d tracked file(s) (%s)", len(tracked), rpcPathExamples(tracked)))
	}
	if len(untracked) > 0 {
		why = append(why, fmt.Sprintf("%d untracked file(s) (%s)", len(untracked), rpcPathExamples(untracked)))
	}
	if len(kept) > 0 {
		why = append(why, fmt.Sprintf("%d ignored file(s) that aren't known build output (%s)", len(kept), rpcPathExamples(kept)))
	}
	if len(why) > 0 {
		return build, ignored, errors.New(strings.Join(why, "; ") + "; the checkout stays")
	}
	return build, ignored, nil
}

// rpcCleanupCheckoutState is everything about the checkout itself that
// cleanup proves locally, before it asks whether the tree is clean or the
// head landed.
type rpcCleanupCheckoutState struct {
	repo   string
	saved  rpcCleanupRecord
	branch string
	head   string
	absent bool // a checkpointed removal whose directory and registration are both gone
	gone   bool // no checkpoint, and neither directory nor registration remains
	git    func(string, ...string) (string, error)
}

// rpcCleanupCheckout proves the configured repository, the cleanup
// checkpoint, and the linked checkout's registration, branch and head. The
// guidance runs it too, so a restored checkout after a completed cleanup, a
// detached head, a locked registration or a head that moved since an
// interrupted intent gets the reason it stays instead of a command that
// would only refuse it. The tree's cleanliness and the merge stay out: the
// first can mean walking a huge ignored tree and the second can mean asking
// GitHub, and neither belongs in a ticker notice. The guidance makes both
// conditional in words instead.
func rpcCleanupCheckout(cfg Config, b Task, w rpcWorker, env rpcCleanupEnv) (rpcCleanupCheckoutState, error) {
	var c rpcCleanupCheckoutState
	if cfg.BaseBranch == "" || strings.HasPrefix(cfg.BaseBranch, "-") {
		return c, errors.New("the configured base branch isn't valid, so cleanup can't prove the head landed")
	}
	if _, ok := cfg.repoName(b); !ok {
		return c, errors.New("its repository label isn't in the configuration, so cleanup can't find the repository it belongs to")
	}
	c.repo = cfg.repoFor(b)
	// The configured repository is the operator's own path and may well be a
	// symlink to another disk; resolve it rather than refuse every worker
	// in that repository. The worktree itself stays strictly canonical
	// below, because that's the path removal will act on.
	if real, err := filepath.EvalSymlinks(c.repo); err == nil {
		c.repo = real
	}
	if err := rpcMaintenancePath(c.repo, true); err != nil {
		return c, err
	}
	checkpoint := rpcCleanupPath(b.ID)
	if _, lerr := os.Lstat(checkpoint); lerr == nil {
		if err := rpcMaintenancePath(checkpoint, false); err != nil {
			return c, err
		}
		if err := rpcLoad(checkpoint, &c.saved); err != nil {
			return c, err
		}
		if c.saved.Task != b.ID || c.saved.Cwd != w.Cwd || c.saved.Repo != c.repo || c.saved.Head == "" || (c.saved.Phase != "intent" && c.saved.Phase != "removed") {
			return c, errors.New("cleanup checkpoint mismatch")
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return c, lerr
	}
	c.git = func(dir string, args ...string) (string, error) {
		s, e := env.git(dir, append([]string{"--no-optional-locks"}, args...)...)
		return strings.TrimSpace(s), e
	}
	_, statErr := os.Lstat(w.Cwd)
	if errors.Is(statErr, os.ErrNotExist) {
		// Git may have finished before the completion checkpoint was saved,
		// and a directory can also disappear on its own. Either way the
		// registration decides whether this is done or interrupted, so it
		// gets checked with or without a checkpoint. Never prune other
		// registrations or infer success from absence alone.
		listed, err := env.git(c.repo, "worktree", "list", "--porcelain", "-z")
		if err != nil {
			return c, err
		}
		for _, field := range strings.Split(listed, "\x00") {
			if field == "worktree "+w.Cwd {
				return c, errors.New("checkout absent but still registered; interrupted git removal requires inspection")
			}
		}
		if c.saved.Head == "" {
			c.gone = true
			return c, nil
		}
		c.absent, c.head, c.branch = true, c.saved.Head, c.saved.Branch
		return c, nil
	}
	if statErr != nil {
		return c, statErr
	}
	if c.saved.Phase == "removed" {
		return c, errors.New("worktree exists after completed cleanup; inspect restored checkout before changing checkpoint")
	}
	if err := rpcMaintenancePath(w.Cwd, true); err != nil {
		return c, err
	}
	if err := rpcMaintenancePath(filepath.Join(w.Cwd, ".git"), false); err != nil {
		return c, errors.New("not a native linked checkout")
	}
	common, err := c.git(c.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return c, err
	}
	// One call for the rest: this runs in the ticker when a task leaves, and
	// six subprocesses per closure on a slow repository would delay
	// everything behind it.
	out, err := c.git(w.Cwd, "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-toplevel", "HEAD", "--symbolic-full-name", "HEAD")
	lines := strings.Split(out, "\n")
	if err != nil || len(lines) != 4 {
		return c, errors.New("the native checkout couldn't be read as a git worktree; the checkout stays")
	}
	if lines[0] != common {
		return c, errors.New("worktree repository mismatch")
	}
	if lines[1] != w.Cwd {
		return c, errors.New("worktree top-level mismatch")
	}
	listed, err := env.git(c.repo, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return c, err
	}
	registered := false
	for _, entry := range strings.Split(listed, "\x00\x00") {
		fields := strings.Split(entry, "\x00")
		if len(fields) == 0 || fields[0] != "worktree "+w.Cwd {
			continue
		}
		registered = true
		for _, field := range fields {
			if field == "locked" || strings.HasPrefix(field, "locked ") || field == "prunable" || strings.HasPrefix(field, "prunable ") {
				return c, errors.New("locked or prunable checkout; inspect before cleanup")
			}
		}
	}
	if !registered {
		return c, errors.New("native checkout is not registered")
	}
	// The checked-out branch needn't be the one dispatch created. Workers
	// routinely rename it to the neutral name they push, and refusing that
	// kept most finished worktrees: what makes removal safe is the clean
	// tree and the exact head, and git's removal deletes no branch either
	// way. A detached head still stays, because then the worktree's own
	// reflog may be the only place some commit is named.
	branch, ok := strings.CutPrefix(lines[3], "refs/heads/")
	if !ok || branch == "" {
		return c, errors.New("the worktree is on a detached head, so its own reflog may be the only place some commit is named; the checkout stays")
	}
	c.branch = branch
	head := lines[2]
	// Hidden index flags refuse cleanup even on a tree that looks clean,
	// because they are exactly how a local edit stops showing up. The
	// guidance has to know that before it names the command, so the check
	// lives here rather than with the cleanliness walk.
	flags, err := env.git(w.Cwd, "--no-optional-locks", "ls-files", "-v", "-s", "-z")
	if err != nil {
		return c, err
	}
	for _, file := range strings.Split(flags, "\x00") {
		if len(file) > 0 && (file[0] == 'S' || file[0] >= 'a' && file[0] <= 'z') {
			return c, errors.New("hidden git index flags (skip-worktree or assume-unchanged) can hide local edits; the checkout stays")
		}
		// An initialized submodule makes git's non-force removal refuse at
		// the very end, after the intent checkpoint is written. Naming it
		// here keeps the preview honest and resume unfenced.
		if meta, path, ok := strings.Cut(file, "\t"); ok && strings.Contains(meta, " 160000 ") {
			if _, err := os.Lstat(filepath.Join(w.Cwd, path, ".git")); err == nil {
				return c, fmt.Errorf("the checkout has an initialized submodule at %s, which git won't remove without force; the checkout stays", path)
			}
		}
	}
	if c.saved.Head != "" && c.saved.Head != head {
		return c, errors.New("worktree head changed since interrupted cleanup")
	}
	c.head = head
	return c, nil
}

func rpcRemoveWorktree(cfg Config, b Task, w rpcWorker, apply bool, env rpcCleanupEnv) (rpcMaintenanceReport, error) {
	r := rpcMaintenanceReport{Operation: "cleanup", Task: b.ID, Worktree: w.Cwd, Message: "branch, reservation, saved sessions, receipts and logs retained"}
	if b.Status != StatusClosed {
		return r, errors.New("active task; cleanup requires a closed task (no force override)")
	}
	c, err := rpcCleanupCheckout(cfg, b, w, env)
	if err != nil {
		return r, err
	}
	repo, saved, branch, git := c.repo, c.saved, c.branch, c.git
	checkpoint := rpcCleanupPath(b.ID)
	if c.gone {
		return r, fs.ErrNotExist
	}
	if c.absent {
		r.Head, r.Branch = saved.Head, saved.Branch
		r.Message += "; removal already completed"
		r.Change = saved.Phase != "removed"
		if apply && r.Change {
			saved.Phase = "removed"
			if err = rpcSave(checkpoint, saved); err != nil {
				return r, err
			}
			r.Applied = true
		}
		return r, nil
	}
	r.Branch = branch
	cleanCheckout := func() ([]string, int, error) {
		// env.git directly, not the trimming helper: -z entries can start
		// with a space that means something, and paths arrive unquoted.
		status, err := env.git(w.Cwd, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored", "--ignore-submodules=none")
		if err != nil {
			return nil, 0, err
		}
		build, ignored, err := rpcCheckoutClean(status)
		if err != nil {
			return build, ignored, err
		}
		flags, err := env.git(w.Cwd, "--no-optional-locks", "ls-files", "-v", "-z")
		if err != nil {
			return nil, 0, err
		}
		for _, file := range strings.Split(flags, "\x00") {
			if len(file) > 0 && (file[0] == 'S' || file[0] >= 'a' && file[0] <= 'z') {
				return nil, 0, errors.New("hidden git index flags (skip-worktree or assume-unchanged) can hide local edits; the checkout stays")
			}
		}
		return build, ignored, nil
	}
	build, ignored, err := cleanCheckout()
	if err != nil {
		return r, err
	}
	r.Build = build
	head := c.head
	proof, err := env.merged(repo, head, cfg.BaseBranch)
	if err != nil {
		return r, err
	}
	r.Proof = proof
	r.Head = head
	r.Change = true
	if !apply {
		return r, nil
	}
	saved = rpcCleanupRecord{Task: b.ID, Cwd: w.Cwd, Repo: repo, Head: head, Branch: branch, Phase: "intent", At: time.Now().UTC()}
	if err = rpcSave(checkpoint, saved); err != nil {
		return r, err
	}
	// The merge lookup can be slow. Revalidate after it and the intent write,
	// immediately before removal. This is not a lock against arbitrary editors
	// or detached processes: operators must stop those writers separately.
	if env.recheck != nil {
		if err = env.recheck(); err != nil {
			return r, err
		}
	}
	if again, count, err := cleanCheckout(); err != nil || count != ignored || !slices.Equal(again, build) {
		if err != nil {
			return r, fmt.Errorf("worktree changed during cleanup (%v); intent retained, no removal", err)
		}
		return r, errors.New("worktree changed during cleanup (its build output grew or shrank, so something may still be writing to it); intent retained, no removal")
	}
	selected, err := git(w.Cwd, "rev-parse", "HEAD")
	if err != nil || selected != head {
		return r, errors.New("worktree head changed during cleanup")
	}
	// The full ref, the same form the preview read: --short turns a branch
	// that shares its name with a tag into heads/<name>, which would fail
	// this check after the intent checkpoint was already written.
	selected, err = git(w.Cwd, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil || selected != "refs/heads/"+branch {
		return r, errors.New("worktree branch changed during cleanup")
	}
	if _, err = env.git(repo, "worktree", "remove", "--", w.Cwd); err != nil {
		return r, err
	}
	saved.Phase = "removed"
	if err = rpcSave(checkpoint, saved); err != nil {
		return r, err
	}
	r.Applied = true
	return r, nil
}

func rpcMaintenanceCmd(cfg Config, pos []string, by string, apply bool, limit int64, out io.Writer) error {
	if len(pos) != 2 || (pos[0] != "retain" && pos[0] != "cleanup") {
		return errors.New("usage: rpc retain|cleanup <task> [--yes] [--max-bytes N], or rpc cleanup --all [--yes] [--json]")
	}
	report, err := rpcMaintenanceOne(cfg, pos[0], pos[1], by, apply, limit)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}

// rpcMaintenanceOne is the whole guarded operation for one worker, so the
// --all pass can reuse it per worktree instead of growing a second, weaker
// set of checks. A report that comes back with Change set alongside an error
// means the preview proved the work safe and the apply itself failed; an
// error without one is a refusal, and its text is the plain reason.
func rpcMaintenanceOne(cfg Config, op, id, by string, apply bool, limit int64) (rpcMaintenanceReport, error) {
	var none rpcMaintenanceReport
	lease, w, noSession, err := rpcMaintenanceLock(id)
	if err != nil {
		return none, err
	}
	defer lease.Close()
	b, err := (Tasks{}).Show(id)
	if err != nil {
		return none, err
	}
	if b.ID != id {
		return none, errors.New("task identity mismatch")
	}
	if b.Status != StatusClosed {
		return none, fmt.Errorf("active task (%s); maintenance requires a closed task (no force override)", b.Status)
	}
	if op == "cleanup" && limit != 0 {
		return none, errors.New("--max-bytes is only for rpc retain")
	}
	if op == "retain" && noSession {
		// The complete event log is part of the proof that no conversation
		// ever existed. Pruning it would leave a gap, a gap proves nothing,
		// and the checkout would be stranded by the very command that was
		// meant to bound its disk use. The log is startup records only, so
		// there is nothing worth reclaiming anyway.
		return none, errors.New("no saved session ever existed for this worker, and its complete event log is part of the proof; retention would prune that proof away, so the log stays as it is")
	}
	if limit == 0 {
		limit = cfg.RPCRetention.EventBytes
	}
	recheck := func() error {
		latest, err := (Tasks{}).Show(b.ID)
		if err != nil {
			return err
		}
		if _, ok := cfg.repoName(latest); !ok || latest.ID != b.ID || latest.Status != StatusClosed || cfg.repoFor(latest) != cfg.repoFor(b) {
			return errors.New("task changed during maintenance; no removal")
		}
		if apply && !cfg.isOperator(by) {
			if breakerTripped(latest.ID) {
				return fmt.Errorf("%w: a circuit breaker tripped during maintenance", errBreaker)
			}
		}
		b = latest
		return nil
	}
	compute := func(apply bool) (rpcMaintenanceReport, error) {
		if op == "retain" {
			return rpcRetainEvents(b.ID, limit, apply, recheck)
		}
		report, err := rpcRemoveWorktree(cfg, b, w, apply, rpcCleanupEnv{git: gitRun, merged: func(repo, head, base string) (string, error) {
			return rpcCleanupMerged(repo, head, base, cfg.repoUsesGitHub(repo))
		}, recheck: recheck})
		if noSession {
			report.NoSession = true
			report.Message = strings.Replace(report.Message,
				"branch, reservation, saved sessions, receipts and logs retained",
				"branch, reservation, receipts and logs retained; no saved session ever existed, because its first start died before any prompt", 1)
		}
		return report, err
	}
	// Refusals and no-ops are not actions. Preview under the same lease before
	// the breaker check; note an outcome only after a real change.
	report, err := compute(false)
	if err != nil {
		return none, err
	}
	if apply && report.Change {
		if err = recheck(); err != nil {
			return report, err
		}
		auto, err := cfg.enforce(b, "resolve", by)
		if err != nil {
			return report, err
		}
		applied, err := compute(true)
		if err != nil {
			return report, err
		}
		report = applied
		if auto != "" && report.Applied {
			if err = (Tasks{}).Note(b.ID, auto+" completed offline RPC "+op+"; sessions/receipts/reservation retained"); err != nil {
				return report, fmt.Errorf("maintenance completed but outcome note failed: %w", err)
			}
		}
	}
	return report, nil
}
