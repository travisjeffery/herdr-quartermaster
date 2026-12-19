package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	rpcSuspendVersion = 1

	rpcSuspendStateSuspending = "suspending"
	rpcSuspendStateSuspended  = "suspended"
	rpcSuspendStateResuming   = "resuming"
	rpcSuspendStateResumed    = "resumed"

	rpcWaitKindQuestion     = "question"
	rpcWaitKindFreeText     = "free_text"
	rpcWaitKindRunCommand   = "run_command"
	rpcWaitKindUnstructured = "unstructured"

	rpcDefaultSuspendTimeout = 5 * time.Second
)

// rpcSuspendRecord persists hibernation metadata for a headless pi-rpc worker
// stopped at a needs_me wait boundary. It never mutates task status, task
// notes, RUN: obligations, parking barriers, or authority records.
type rpcSuspendRecord struct {
	Version int    `json:"version"`
	State   string `json:"state"`

	TaskID           string    `json:"bead_id"` // compat: phase B (#434)
	SessionID        string    `json:"session_id"`
	SessionPath      string    `json:"session_path"`
	WaitQuestionHash string    `json:"wait_question_hash"`
	SuspendedAt      time.Time `json:"suspended_at"`

	AskedHash         string   `json:"asked_hash,omitempty"`
	QuestionHash      string   `json:"question_hash,omitempty"`
	WaitKind          string   `json:"wait_kind"`
	Critical          bool     `json:"critical,omitempty"`
	HumanOnly         bool     `json:"human_only,omitempty"`
	ClassN            int      `json:"class_n"` // dial-era waits only
	Stop              string   `json:"stop,omitempty"`
	PendingRun        bool     `json:"pending_run,omitempty"`
	RunCommand        string   `json:"run_command,omitempty"`
	ObligationIDs     []string `json:"obligation_ids,omitempty"`
	TaskIncarnation   int      `json:"bead_incarnation,omitempty"` // compat: phase B (#434)
	WaitNoteLineCount int      `json:"wait_note_line_count,omitempty"`

	DecisionID     string `json:"decision_id,omitempty"`
	DecisionRev    int    `json:"decision_rev,omitempty"`
	AuthDigest     string `json:"auth_digest,omitempty"`
	TargetRef      string `json:"target_ref,omitempty"`
	InstallationID string `json:"installation_id,omitempty"`
	HistoryLineage string `json:"history_lineage,omitempty"`
	Epoch          uint64 `json:"epoch,omitempty"`

	StopGeneration string    `json:"stop_generation"`
	StopSeq        int64     `json:"stop_seq"`
	StoppedAt      time.Time `json:"stopped_at,omitempty"`

	ResumedAt       time.Time `json:"resumed_at,omitempty"`
	ResumeRequestID string    `json:"resume_request_id,omitempty"`
	ReceiptID       string    `json:"receipt_id,omitempty"`
	ReceiptHash     string    `json:"receipt_hash,omitempty"`
	ResumeGen       string    `json:"resume_generation,omitempty"`
	LastError       string    `json:"last_error,omitempty"`
}

// rpcSuspendSummary is a compact read-only projection attached to rpcStatus
// when reporting a suspended worker.
type rpcSuspendSummary struct {
	State            string    `json:"state"`
	SessionPath      string    `json:"session_path"`
	WaitQuestionHash string    `json:"wait_question_hash"`
	WaitKind         string    `json:"wait_kind"`
	SuspendedAt      time.Time `json:"suspended_at"`
	DecisionID       string    `json:"decision_id,omitempty"`
	DecisionRev      int       `json:"decision_rev,omitempty"`
	Critical         bool      `json:"critical,omitempty"`
	HumanOnly        bool      `json:"human_only,omitempty"`
	PendingRun       bool      `json:"pending_run,omitempty"`
}

func (r rpcSuspendRecord) summary() *rpcSuspendSummary {
	return &rpcSuspendSummary{
		State:            r.State,
		SessionPath:      r.SessionPath,
		WaitQuestionHash: r.WaitQuestionHash,
		WaitKind:         r.WaitKind,
		SuspendedAt:      r.SuspendedAt,
		DecisionID:       r.DecisionID,
		DecisionRev:      r.DecisionRev,
		Critical:         r.Critical,
		HumanOnly:        r.HumanOnly,
		PendingRun:       r.PendingRun,
	}
}

// rpcSuspendInspection reports the durable hibernation record alongside live
// lease state for read-only CLI inspection.
type rpcSuspendInspection struct {
	Task      string            `json:"bead"` // compat: phase B (#434)
	Exists    bool              `json:"exists"`
	LeaseFree bool              `json:"lease_free"`
	Record    *rpcSuspendRecord `json:"record,omitempty"`
}

// rpcInboxReceiptEnvelope is the typed JSON envelope for answered decision or
// obligation resolution receipts dropped into inbox/receipts/.
type rpcInboxReceiptEnvelope struct {
	Kind   string `json:"kind,omitempty"`
	TaskID string `json:"bead_id,omitempty"` // compat: phase B (#434)
	// Receipt and Obligation held receipt records of the retired
	// authoritative_v2 authority. They are only detected, so a file carrying
	// one is refused rather than read as a legacy receipt.
	Receipt    json.RawMessage `json:"receipt,omitempty"`
	Obligation json.RawMessage `json:"obligation,omitempty"`

	// Legacy Tasks-only fields (never accepted for V2-Auth DecisionID waits).
	WaitQuestionHash string    `json:"wait_question_hash,omitempty"`
	ReceiptID        string    `json:"receipt_id,omitempty"`
	AnswerText       string    `json:"answer_text,omitempty"`
	Actor            string    `json:"actor,omitempty"`
	Via              string    `json:"via,omitempty"`
	RanLine          string    `json:"ran_line,omitempty"`
	AcceptedAt       time.Time `json:"accepted_at,omitempty"`
}

// rpcWaitReceipt normalizes a candidate wait-resolution receipt from an
// inbox receipt file, sequenced event log, journal, or task note before
// strict validation.
type rpcWaitReceipt struct {
	Source string `json:"source,omitempty"`
	File   string `json:"file,omitempty"`
	// AuthorityRecord marks a receipt or obligation record of the retired
	// authoritative_v2 authority, which no wait accepts.
	AuthorityRecord bool   `json:"-"`
	authorityTaskID string `json:"-"`

	TaskID           string    `json:"bead_id,omitempty"` // compat: phase B (#434)
	WaitQuestionHash string    `json:"wait_question_hash,omitempty"`
	ReceiptID        string    `json:"receipt_id,omitempty"`
	AnswerText       string    `json:"answer_text,omitempty"`
	Actor            string    `json:"actor,omitempty"`
	Via              string    `json:"via,omitempty"`
	RanLine          string    `json:"ran_line,omitempty"`
	AcceptedAt       time.Time `json:"accepted_at,omitempty"`
}

type rpcVerifiedReceipt struct {
	ReceiptID   string
	ReceiptHash string
	RequestID   string
	PromptText  string
	Source      string
	File        string
}

type rpcWaitBoundary struct {
	WaitQuestionHash string
	AskedHash        string
	QuestionHash     string
	WaitKind         string
	Critical         bool
	HumanOnly        bool
	ClassN           int
	Stop             string
	PendingRun       bool
	RunCommand       string
}

// rpcSuspendEnv holds read-only and lifecycle dependencies for hibernation and
// receipt-driven wake. It intentionally exposes no task-mutation callbacks so
// suspend/resume cannot drop, clear, or alter human gates or RUN: obligations.
type rpcSuspendEnv struct {
	Cfg                Config
	Show               func(id string) (Task, error)
	Start              func(id string) error
	Now                func() time.Time
	Timeout            time.Duration
	InboxReceiptsDir   string
	ReadJournal        func(since time.Time) ([]journalRecord, error)
	ReadDecisionEvents func(taskID string) ([]qmpEvent, error)
}

func defaultRPCSuspendEnv(cfg Config) rpcSuspendEnv {
	return rpcSuspendEnv{
		Cfg:                cfg,
		Show:               (Tasks{}).Show,
		Start:              rpcStart,
		Now:                time.Now,
		Timeout:            rpcDefaultSuspendTimeout,
		ReadJournal:        readJournal,
		ReadDecisionEvents: readDecisionAnsweredEvents,
	}
}

// readDecisionAnsweredEvents returns the decision.answered events about
// taskID, in seq order. Only those are read from the log, not all of it.
func readDecisionAnsweredEvents(taskID string) ([]qmpEvent, error) {
	snap, err := readEventLogSnapshotMatching(0, EventFilter{Kinds: []string{qmpEventDecisionAnswered}, Task: taskID}, false, 0)
	if err != nil {
		return nil, err
	}
	// An empty taskID is no filter to EventFilter; here it means events
	// about no task, as it always has.
	return slices.DeleteFunc(snap.Events, func(ev qmpEvent) bool { return ev.Subject.Task != taskID }), nil
}

func (e rpcSuspendEnv) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e rpcSuspendEnv) timeout() time.Duration {
	if e.Timeout > 0 {
		return e.Timeout
	}
	return rpcDefaultSuspendTimeout
}

func (e rpcSuspendEnv) showTask(id string) (Task, error) {
	if e.Show != nil {
		return e.Show(id)
	}
	return (Tasks{}).Show(id)
}

func (e rpcSuspendEnv) startSupervisor(id string) error {
	if e.Start != nil {
		return e.Start(id)
	}
	return rpcStart(id)
}

func (e rpcSuspendEnv) receiptsDir() string {
	if e.InboxReceiptsDir != "" {
		return e.InboxReceiptsDir
	}
	return filepath.Join(inboxDir(), "receipts")
}

func rpcSuspendPath(id string) string     { return filepath.Join(rpcDir(id), "suspend.json") }
func rpcSuspendLockPath(id string) string { return filepath.Join(rpcDir(id), "suspend.lock") }

func rpcLoadSuspend(id string) (rpcSuspendRecord, bool, error) {
	if !rpcIDRE.MatchString(id) {
		return rpcSuspendRecord{}, false, errors.New("invalid task id")
	}
	var rec rpcSuspendRecord
	err := rpcLoad(rpcSuspendPath(id), &rec)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return rpcSuspendRecord{}, false, nil
		}
		return rpcSuspendRecord{}, false, fmt.Errorf("read suspend metadata: %w", err)
	}
	return rec, true, nil
}

func rpcAcquireSuspendLock(id string) (*os.File, error) {
	if !rpcIDRE.MatchString(id) {
		return nil, errors.New("invalid task id")
	}
	if err := rpcPrivateDir(rpcDir(id)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(rpcSuspendLockPath(id), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("%s already has a suspend/wake operation in progress", id)
	}
	return f, nil
}

func rpcLeaseFree(id string) bool {
	if !rpcIDRE.MatchString(id) {
		return false
	}
	f, err := os.OpenFile(filepath.Join(rpcDir(id), "lease"), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false
	}
	return true
}

func rpcSuspendStatus(id string) (rpcSuspendInspection, error) {
	if !rpcIDRE.MatchString(id) {
		return rpcSuspendInspection{}, errors.New("invalid task id")
	}
	rec, ok, err := rpcLoadSuspend(id)
	if err != nil {
		return rpcSuspendInspection{}, err
	}
	out := rpcSuspendInspection{
		Task:      id,
		Exists:    ok,
		LeaseFree: rpcLeaseFree(id),
	}
	if ok {
		out.Record = &rec
	}
	return out, nil
}

func rpcValidateSuspendedIdentity(id string, susp rpcSuspendRecord, prev rpcStatus) error {
	if susp.Version != rpcSuspendVersion || susp.TaskID != id || susp.SessionID == "" || susp.SessionPath == "" || susp.WaitQuestionHash == "" || susp.StopGeneration == "" {
		return errors.New("corrupt or incomplete suspend metadata; inspect suspend.json before resuming")
	}
	if prev.SessionID != susp.SessionID || prev.SessionFile != susp.SessionPath {
		return errors.New("saved status session identity does not match suspend metadata; refusing resume")
	}
	if err := rpcSettledReceipts(id); err != nil {
		return fmt.Errorf("suspended worker has unsettled request receipts: %w", err)
	}
	return nil
}

// rpcValidateSuspendForServe enforces hibernation invariants when rpcServe
// launches or resumes a saved pi-rpc session.
func rpcValidateSuspendForServe(id string, prev rpcStatus) error {
	susp, ok, err := rpcLoadSuspend(id)
	if err != nil {
		return fmt.Errorf("cannot verify suspend metadata: %w", err)
	}
	if !ok {
		return nil
	}
	switch susp.State {
	case rpcSuspendStateSuspending:
		return errors.New("hibernation did not complete; inspect suspend.json and status.json before resuming")
	case rpcSuspendStateSuspended:
		if prev.Phase != "stopped" || !prev.GracefulStopRequested {
			return errors.New("suspended worker lacks confirmed graceful-stop checkpoint; inspect status.json before resuming")
		}
		return rpcValidateSuspendedIdentity(id, susp, prev)
	case rpcSuspendStateResuming:
		if susp.ReceiptID == "" || susp.ResumeRequestID == "" {
			return errors.New("corrupt or incomplete resuming metadata; inspect suspend.json before resuming")
		}
		if prev.Phase == "stopped" && !prev.GracefulStopRequested {
			return errors.New("resuming worker lacks confirmed graceful-stop checkpoint; inspect status.json before resuming")
		}
		if prev.Phase != "stopped" && prev.Phase != "failed" {
			return fmt.Errorf("resuming worker has unexpected saved phase %q; inspect status.json before resuming", prev.Phase)
		}
		return rpcValidateSuspendedIdentity(id, susp, prev)
	case rpcSuspendStateResumed:
		return nil
	default:
		return fmt.Errorf("unknown suspend state %q; inspect suspend.json before resuming", susp.State)
	}
}

// rpcExtractWaitBoundary inspects a live needs_me task to derive an
// immutable wait fingerprint without mutating any state.
func rpcExtractWaitBoundary(b Task) (rpcWaitBoundary, error) {
	if b.Status != StatusNeedsMe {
		return rpcWaitBoundary{}, fmt.Errorf("task %s is %s, not needs_me; hibernation requires a needs_me wait boundary", b.ID, b.Status)
	}

	afterLines := linesAfterAnswer(noteLines(b.Notes))
	activeText := strings.TrimSpace(activeQuestionText(b.Notes))
	askedHash := ""
	if activeText != "" {
		askedHash = asked(b)
	}

	qStruct, hasStruct := parseNeedsMeQuestion(b.Notes)
	qFree := NeedsMeQuestion{ClassN: -1}
	hasFree := false
	if !hasStruct && !hasPendingRun(b.Notes) {
		qFree, hasFree = parseFreeTextNeedsMeQuestion(b.Notes)
	}

	pendingRunNote := hasPendingRun(b.Notes)
	pendingRun := pendingRunNote
	runCmd := pendingCommand(b.Notes)
	if runCmd == "" && pendingRunNote {
		for i := len(afterLines) - 1; i >= 0; i-- {
			if cmd, ok := strings.CutPrefix(afterLines[i], "RUN:"); ok {
				runCmd = strings.TrimSpace(cmd)
				break
			}
		}
	}

	critical := false
	classN := -1
	stop := ""
	if hasStruct {
		critical, classN, stop = qStruct.isCritical(), qStruct.ClassN, qStruct.stopReason()
	} else if hasFree {
		critical, classN, stop = qFree.isCritical(), qFree.ClassN, qFree.stopReason()
	}
	for _, l := range afterLines {
		if strings.HasPrefix(l, "CRITICAL:") {
			critical = true
		}
		if _, cn, ok := parseClassLine(l); ok && classN < 0 && cn >= 0 {
			classN = cn
		}
		if why, ok := parseStopLine(l); ok && stop == "" {
			stop = why
		}
	}
	if classN >= 8 && stop == "" {
		stop = "a stop line (parked under the old dial)"
	}

	// A structured routine question can be answered by the coordinator, so
	// its wait doesn't need the operator's own receipt. Everything else does.
	humanOnly := critical || pendingRun || stop != "" || !hasStruct

	var (
		waitKind         string
		waitQuestionHash string
		questionHash     string
	)
	if hasStruct {
		questionHash = qStruct.Hash
	} else if hasFree {
		questionHash = qFree.Hash
	}

	switch {
	case pendingRun:
		waitKind = rpcWaitKindRunCommand
		waitQuestionHash = askedHash
	case hasStruct:
		waitKind = rpcWaitKindQuestion
		waitQuestionHash = qStruct.Hash
	case hasFree:
		waitKind = rpcWaitKindFreeText
		waitQuestionHash = qFree.Hash
	case askedHash != "":
		waitKind = rpcWaitKindUnstructured
		waitQuestionHash = askedHash
	}

	if waitQuestionHash == "" {
		return rpcWaitBoundary{}, fmt.Errorf("needs_me task %s has no identifiable wait question, decision, or RUN: obligation", b.ID)
	}

	return rpcWaitBoundary{
		WaitQuestionHash: waitQuestionHash,
		AskedHash:        askedHash,
		QuestionHash:     questionHash,
		WaitKind:         waitKind,
		Critical:         critical,
		HumanOnly:        humanOnly,
		ClassN:           classN,
		Stop:             stop,
		PendingRun:       pendingRun,
		RunCommand:       runCmd,
	}, nil
}

// rpcSuspend hibernates an idle headless pi-rpc worker once its task is in
// needs_me and its turn is at rest. It writes durable hibernation metadata,
// shuts down the pi-rpc supervisor/child via guarded graceful stop without
// force-killing, and verifies the process lease is released.
func rpcSuspend(env rpcSuspendEnv, id string) (*rpcSuspendRecord, error) {
	if !rpcIDRE.MatchString(id) {
		return nil, errors.New("invalid task id")
	}
	if !rpcExists(id) {
		return nil, errors.New("no native RPC worker reservation")
	}
	if err := rpcCleanupBarrier(id); err != nil {
		return nil, err
	}
	lock, err := rpcAcquireSuspendLock(id)
	if err != nil {
		return nil, err
	}
	defer lock.Close()

	b, err := env.showTask(id)
	if err != nil {
		return nil, err
	}
	wb, err := rpcExtractWaitBoundary(b)
	if err != nil {
		return nil, err
	}

	existing, hasExisting, err := rpcLoadSuspend(id)
	if err != nil {
		return nil, err
	}
	var priorRecord *rpcSuspendRecord
	if hasExisting {
		switch existing.State {
		case rpcSuspendStateSuspending:
			return nil, errors.New("hibernation already in progress or interrupted; inspect suspend.json and status.json")
		case rpcSuspendStateResuming:
			return nil, errors.New("wake/resume in progress or interrupted; reconcile suspend.json before hibernating")
		case rpcSuspendStateSuspended:
			if !rpcLeaseFree(id) {
				return nil, errors.New("worker lease is still held despite suspended record; inspect status")
			}
			var saved rpcStatus
			if err := rpcLoad(filepath.Join(rpcDir(id), "status.json"), &saved); err != nil {
				return nil, err
			}
			if saved.Phase == "stopped" && saved.ChildPID == 0 && saved.SessionID == existing.SessionID && saved.SessionFile == existing.SessionPath && existing.WaitQuestionHash == wb.WaitQuestionHash {
				return &existing, nil
			}
			return nil, fmt.Errorf("worker already suspended for wait [%s], not [%s]", existing.WaitQuestionHash, wb.WaitQuestionHash)
		case rpcSuspendStateResumed:
			copied := existing
			priorRecord = &copied
		default:
			return nil, fmt.Errorf("unknown suspend state %q; inspect suspend.json", existing.State)
		}
	}

	r, err := rpcClient(id, rpcRequest{Op: "status"})
	if err != nil {
		return nil, fmt.Errorf("supervisor unreachable; cannot hibernate: %w", err)
	}
	if r.Status == nil || !r.Status.GracefulStop || r.Status.Generation == "" {
		return nil, errors.New("legacy supervisor: no guarded graceful-stop capability; refusing hibernation without forced stop")
	}
	st := *r.Status
	if st.Error != "" || (st.Phase != "idle" && st.Phase != "parked") || st.SessionID == "" || st.SessionFile == "" || st.ChildPID <= 0 {
		return nil, fmt.Errorf("worker is not idle at rest (phase=%q error=%q); refusing hibernation", st.Phase, st.Error)
	}
	if err := rpcSettledReceipts(id); err != nil {
		return nil, fmt.Errorf("unsettled request receipts; refusing hibernation: %w", err)
	}

	selection := rpcStopSelection(st, st.Phase == "parked")
	now := env.now().UTC()
	rec := rpcSuspendRecord{
		Version:           rpcSuspendVersion,
		State:             rpcSuspendStateSuspending,
		TaskID:            id,
		SessionID:         st.SessionID,
		SessionPath:       st.SessionFile,
		WaitQuestionHash:  wb.WaitQuestionHash,
		SuspendedAt:       now,
		AskedHash:         wb.AskedHash,
		QuestionHash:      wb.QuestionHash,
		WaitKind:          wb.WaitKind,
		Critical:          wb.Critical,
		HumanOnly:         wb.HumanOnly,
		ClassN:            wb.ClassN,
		Stop:              wb.Stop,
		PendingRun:        wb.PendingRun,
		RunCommand:        wb.RunCommand,
		WaitNoteLineCount: len(noteLines(b.Notes)),
		StopGeneration:    st.Generation,
		StopSeq:           st.Seq,
	}
	if err := rpcSave(rpcSuspendPath(id), rec); err != nil {
		return nil, err
	}

	if err := rpcSendGracefulStop(id, selection); err != nil {
		// If the live supervisor confirms the same generation refused shutdown
		// without latching stopping, roll back the unacted suspending intent.
		if probe, probeErr := rpcClient(id, rpcRequest{Op: "status"}); probeErr == nil && probe.Status != nil &&
			probe.Status.Generation == st.Generation && !probe.Status.GracefulStopRequested && probe.Status.Phase != "stopping" {
			if priorRecord != nil {
				_ = rpcSave(rpcSuspendPath(id), *priorRecord)
			} else {
				_ = os.Remove(rpcSuspendPath(id))
			}
		} else {
			rec.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), rec)
		}
		return nil, err
	}

	deadline := time.Now().Add(env.timeout())
	for {
		if _, released, stopErr := rpcConfirmStopped(id, st); released {
			if stopErr != nil {
				rec.LastError = stopErr.Error()
				_ = rpcSave(rpcSuspendPath(id), rec)
				return nil, stopErr
			}
			rec.State = rpcSuspendStateSuspended
			rec.StoppedAt = env.now().UTC()
			rec.LastError = ""
			if err := rpcSave(rpcSuspendPath(id), rec); err != nil {
				return nil, err
			}
			return &rec, nil
		}
		if !time.Now().Before(deadline) {
			err := fmt.Errorf("hibernation graceful stop not confirmed within %s; no forced termination: supervisor/child retain ownership while alive", env.timeout())
			rec.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), rec)
			return nil, err
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func rpcWakeRequestID(taskID, stopGeneration, waitHash, receiptID string) string {
	sum := sha256.Sum256([]byte(taskID + "\x00" + stopGeneration + "\x00" + waitHash + "\x00" + receiptID))
	return "wake-" + hex.EncodeToString(sum[:])[:24]
}

func rpcFindMatchingRanLine(notes, runCommand string, minLine int) (string, bool) {
	lines := noteLines(notes)
	if minLine > len(lines) {
		return "", false
	}
	lastRunIdx := -1
	for i, l := range lines {
		if cmd, ok := strings.CutPrefix(l, "RUN:"); ok {
			if runCommand == "" || strings.TrimSpace(cmd) == strings.TrimSpace(runCommand) {
				lastRunIdx = i
			}
		}
	}
	if runCommand != "" && lastRunIdx < 0 {
		return "", false
	}
	start := minLine
	if lastRunIdx >= 0 && lastRunIdx+1 > start {
		start = lastRunIdx + 1
	}
	if start >= len(lines) {
		return "", false
	}
	for i := len(lines) - 1; i >= start; i-- {
		if strings.HasPrefix(lines[i], "RAN:") && strings.TrimSpace(strings.TrimPrefix(lines[i], "RAN:")) != "" {
			return lines[i], true
		}
	}
	return "", false
}

func rpcHasLegacyAnswerActor(line, hash string) bool {
	if hash == "" {
		return false
	}
	needle := "[" + hash + "] by "
	_, after, ok := strings.Cut(line, needle)
	if !ok {
		return false
	}
	fields := strings.Fields(after)
	return len(fields) >= 3 && fields[0] != "" && fields[1] == "via" && fields[2] != ""
}

// rpcFindLegacyAnswerLineAfterWait returns the latest NEEDS_ME ANSWERED: line
// recorded on notes for hash strictly after minLine (and after the last
// QUESTION:/OPTIONS: block when minLine == 0).
func rpcFindLegacyAnswerLineAfterWait(notes, hash string, minLine int) (string, bool) {
	if hash == "" {
		return "", false
	}
	lines := noteLines(notes)
	if minLine > len(lines) {
		return "", false
	}
	start := minLine
	if start == 0 {
		for i, l := range lines {
			if strings.HasPrefix(l, "QUESTION:") || l == "OPTIONS:" {
				if i+1 > start {
					start = i + 1
				}
			}
		}
	}
	if start >= len(lines) {
		return "", false
	}
	needle := "[" + hash + "]"
	for i := len(lines) - 1; i >= start; i-- {
		l := lines[i]
		if strings.HasPrefix(l, "NEEDS_ME ANSWERED:") && strings.Contains(l, needle) {
			return l, true
		}
	}
	return "", false
}

func rpcNotesHaveValidPairedAnswer(cfg Config, notes, hash string, minLine int, requireHuman bool) bool {
	l, ok := rpcFindLegacyAnswerLineAfterWait(notes, hash, minLine)
	if !ok {
		return false
	}
	if requireHuman {
		_, ok := cfg.answeredByOperatorActor(l, hash)
		return ok
	}
	if _, isOp := cfg.answeredByOperatorActor(l, hash); isOp || rpcHasLegacyAnswerActor(l, hash) {
		return true
	}
	return false
}

// rpcValidateWaitReceipt verifies a candidate receipt against the suspended
// wait record and live task state.
func rpcValidateWaitReceipt(
	env rpcSuspendEnv,
	susp rpcSuspendRecord,
	liveTask Task,
	rcpt rpcWaitReceipt,
) (rpcVerifiedReceipt, error) {
	if susp.Version != rpcSuspendVersion || !rpcIDRE.MatchString(susp.TaskID) || susp.SessionID == "" || susp.SessionPath == "" || susp.WaitQuestionHash == "" || susp.StopGeneration == "" {
		return rpcVerifiedReceipt{}, errors.New("invalid or incomplete suspend record")
	}
	if liveTask.ID != susp.TaskID {
		return rpcVerifiedReceipt{}, fmt.Errorf("live task %q does not match suspended task %q", liveTask.ID, susp.TaskID)
	}
	if liveTask.Status == StatusClosed {
		return rpcVerifiedReceipt{}, fmt.Errorf("task %s is closed; refusing to wake suspended worker", liveTask.ID)
	}
	if liveTask.Status == StatusBlocked {
		return rpcVerifiedReceipt{}, fmt.Errorf("task %s is blocked; refusing to wake suspended worker", liveTask.ID)
	}
	if liveTask.Status != StatusInProgress && liveTask.Status != StatusNeedsMe {
		return rpcVerifiedReceipt{}, fmt.Errorf("task %s has status %s; refusing to wake suspended worker", liveTask.ID, liveTask.Status)
	}
	if rpcParked(susp.TaskID) {
		return rpcVerifiedReceipt{}, errors.New("worker is parked; preserve parking barrier and activate explicitly")
	}
	// Never bypass or drop a pending RUN: command obligation.
	if hasPendingRun(liveTask.Notes) {
		return rpcVerifiedReceipt{}, fmt.Errorf("task %s still has an unresolved RUN: obligation; refusing resume", liveTask.ID)
	}

	// Detect any newer unanswered question on the task that supersedes this wait.
	if liveQ, ok := parseTappableNeedsMeQuestion(liveTask.Notes); ok {
		if susp.DecisionID == "" {
			return rpcVerifiedReceipt{}, fmt.Errorf("task %s still has an unanswered question [%s]; refusing resume", liveTask.ID, liveQ.Hash)
		}
		if liveQ.Hash != susp.QuestionHash {
			return rpcVerifiedReceipt{}, fmt.Errorf("task %s has newer unanswered question [%s] superseding [%s]", liveTask.ID, liveQ.Hash, susp.QuestionHash)
		}
	}

	// A wait recorded under the retired authoritative_v2 authority (bound to
	// one of its decisions or obligations) can no longer be verified, and no
	// wait accepts one of its receipt records.
	if susp.DecisionID != "" || len(susp.ObligationIDs) > 0 {
		return rpcVerifiedReceipt{}, fmt.Errorf("wait [%s] on %s was bound to the retired authoritative_v2 authority and cannot be resumed from a receipt", susp.WaitQuestionHash, susp.TaskID)
	}
	if rcpt.AuthorityRecord {
		return rpcVerifiedReceipt{}, errors.New("authoritative_v2 receipt records are retired and cannot satisfy a wait")
	}

	// Branch B: RUN: command wait.
	if susp.WaitKind == rpcWaitKindRunCommand {
		// If a structured question was also paired with RUN:, require a verified
		// operator/valid answer recorded after the wait as well (never bypass paired gates).
		if susp.QuestionHash != "" {
			if !rpcNotesHaveValidPairedAnswer(env.Cfg, liveTask.Notes, susp.QuestionHash, susp.WaitNoteLineCount, susp.humanOnly()) {
				return rpcVerifiedReceipt{}, fmt.Errorf("paired question [%s] on %s lacks a verified answer", susp.QuestionHash, liveTask.ID)
			}
		}
		// Legacy Tasks-only RUN: wait requires in_progress + RAN: recorded after this wait.
		if liveTask.Status != StatusInProgress {
			return rpcVerifiedReceipt{}, fmt.Errorf("legacy RUN: wait requires task %s to be in_progress, got %s", liveTask.ID, liveTask.Status)
		}
		ranLine, ok := rpcFindMatchingRanLine(liveTask.Notes, susp.RunCommand, susp.WaitNoteLineCount)
		if !ok {
			return rpcVerifiedReceipt{}, fmt.Errorf("task %s has no RAN: completion note after wait for RUN: %q", liveTask.ID, susp.RunCommand)
		}
		if rcpt.RanLine != "" && strings.TrimSpace(rcpt.RanLine) != ranLine {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt RAN: line does not match task note")
		}
		rcptHash := fmt.Sprintf("%x", sha256.Sum256([]byte("ran|"+susp.TaskID+"|"+susp.StopGeneration+"|"+susp.WaitQuestionHash+"|"+ranLine)))
		receiptID := "ran-" + rcptHash[:16]
		prompt := fmt.Sprintf("[quartermaster: wait receipt resumed saved session]\nWait-Hash: %s\nCommand: %s\nReceipt: %s\nYour saved session was resumed from a needs_me wait boundary without replaying prior turns. Inspect your task and workspace state and continue with this recorded command result.",
			susp.WaitQuestionHash, susp.RunCommand, ranLine)
		return rpcVerifiedReceipt{
			ReceiptID:   receiptID,
			ReceiptHash: rcptHash,
			RequestID:   rpcWakeRequestID(susp.TaskID, susp.StopGeneration, susp.WaitQuestionHash, receiptID),
			PromptText:  prompt,
			Source:      rcpt.Source,
			File:        rcpt.File,
		}, nil
	}

	// Branch C: Legacy question wait.
	if liveTask.Status != StatusInProgress {
		return rpcVerifiedReceipt{}, fmt.Errorf("legacy question wait requires task %s to be in_progress, got %s", liveTask.ID, liveTask.Status)
	}
	if rcpt.TaskID != "" && rcpt.TaskID != susp.TaskID {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt task %q does not match suspended task %q", rcpt.TaskID, susp.TaskID)
	}
	answerText := strings.TrimSpace(rcpt.AnswerText)
	if answerText == "" || !strings.HasPrefix(answerText, "NEEDS_ME ANSWERED:") {
		return rpcVerifiedReceipt{}, errors.New("receipt missing NEEDS_ME ANSWERED: prefix")
	}
	if rcpt.WaitQuestionHash != "" && rcpt.WaitQuestionHash != susp.WaitQuestionHash {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt wait_question_hash %q does not match suspended %q", rcpt.WaitQuestionHash, susp.WaitQuestionHash)
	}
	if !strings.Contains(answerText, "["+susp.WaitQuestionHash+"]") {
		return rpcVerifiedReceipt{}, fmt.Errorf("answer receipt does not reference suspended wait_question_hash [%s]", susp.WaitQuestionHash)
	}
	// Corroborate against the live answer line recorded on liveTask.Notes strictly
	// after this wait boundary so stale/spoofed inbox or journal files cannot
	// override live task state or bypass CRITICAL: / operator gates.
	corroboratedLine, ok := rpcFindLegacyAnswerLineAfterWait(liveTask.Notes, susp.WaitQuestionHash, susp.WaitNoteLineCount)
	if !ok {
		return rpcVerifiedReceipt{}, fmt.Errorf("live task %s has no NEEDS_ME ANSWERED: note matching [%s] recorded after wait", liveTask.ID, susp.WaitQuestionHash)
	}
	if corroboratedLine != answerText {
		return rpcVerifiedReceipt{}, fmt.Errorf("answer receipt does not match live task answer recorded after wait [%s]", susp.WaitQuestionHash)
	}
	requireHuman := susp.humanOnly() ||
		susp.WaitKind == rpcWaitKindFreeText || susp.WaitKind == rpcWaitKindUnstructured
	if requireHuman {
		if _, ok := env.Cfg.answeredByOperatorActor(answerText, susp.WaitQuestionHash); !ok {
			return rpcVerifiedReceipt{}, fmt.Errorf("human-only/critical wait [%s] requires direct operator answer receipt", susp.WaitQuestionHash)
		}
	} else {
		_, isOp := env.Cfg.answeredByOperatorActor(answerText, susp.WaitQuestionHash)
		if !isOp && !rpcHasLegacyAnswerActor(answerText, susp.WaitQuestionHash) {
			return rpcVerifiedReceipt{}, fmt.Errorf("answer receipt for [%s] lacks valid actor/channel attribution", susp.WaitQuestionHash)
		}
	}

	rcptHash := fmt.Sprintf("%x", sha256.Sum256([]byte("legacy|"+susp.TaskID+"|"+susp.StopGeneration+"|"+susp.WaitQuestionHash+"|"+answerText)))
	receiptID := strings.TrimSpace(rcpt.ReceiptID)
	if receiptID == "" {
		receiptID = "ans-" + rcptHash[:16]
	}
	prompt := fmt.Sprintf("[quartermaster: wait receipt resumed saved session]\nWait-Hash: %s\nReceipt: %s\nYour saved session was resumed from a needs_me wait boundary without replaying prior turns. Inspect your task and workspace state and continue with this recorded answer.",
		susp.WaitQuestionHash, answerText)
	return rpcVerifiedReceipt{
		ReceiptID:   receiptID,
		ReceiptHash: rcptHash,
		RequestID:   rpcWakeRequestID(susp.TaskID, susp.StopGeneration, susp.WaitQuestionHash, receiptID),
		PromptText:  prompt,
		Source:      rcpt.Source,
		File:        rcpt.File,
	}, nil
}

// rpcParseInboxReceiptBytes parses a receipt file dropped into inbox/receipts/.
// It supports rpcInboxReceiptEnvelope and qmpEvent (decision.answered), and
// recognises (to refuse) receipt and obligation records of the retired
// authoritative_v2 authority.
func rpcParseInboxReceiptBytes(file string, raw []byte) (rpcWaitReceipt, bool) {
	var env rpcInboxReceiptEnvelope
	if json.Unmarshal(raw, &env) == nil && (rpcRawPresent(env.Receipt) || rpcRawPresent(env.Obligation) || env.AnswerText != "" || env.RanLine != "") {
		switch env.Kind {
		case "", "decision_receipt", "obligation_receipt", qmpEventDecisionAnswered, "needs_me_answered", "run_completed":
		default:
			return rpcWaitReceipt{}, false
		}
		cand := rpcWaitReceipt{
			Source:           "inbox_receipt",
			File:             file,
			TaskID:           env.TaskID,
			WaitQuestionHash: env.WaitQuestionHash,
			ReceiptID:        env.ReceiptID,
			AnswerText:       env.AnswerText,
			Actor:            env.Actor,
			Via:              env.Via,
			RanLine:          env.RanLine,
			AcceptedAt:       env.AcceptedAt,
		}
		if rec, ok := rpcAuthorityRecordIn(env.Receipt, env.Obligation); ok {
			cand.AuthorityRecord = true
			cand.authorityTaskID = rec
		}
		return cand, true
	}

	// A bare receipt or obligation record of the retired authority.
	var rec rpcAuthorityRecordShape
	if json.Unmarshal(raw, &rec) == nil && ((rec.ReceiptID != "" && rec.DecisionID != "") || (rec.ObligationID != "" && rec.TaskID != "")) {
		return rpcWaitReceipt{
			Source:          "inbox_receipt",
			File:            file,
			TaskID:          rec.TaskID,
			AuthorityRecord: true,
			authorityTaskID: rec.TaskID,
		}, true
	}

	var ev qmpEvent
	if json.Unmarshal(raw, &ev) == nil && ev.Kind == qmpEventDecisionAnswered && len(ev.Data) > 0 {
		if parsed, ok := rpcParseInboxReceiptBytes(file, ev.Data); ok {
			if parsed.TaskID == "" {
				parsed.TaskID = ev.Subject.Task
			}
			parsed.Source = "inbox_event"
			return parsed, true
		}
	}

	return rpcWaitReceipt{}, false
}

// rpcAuthorityRecordShape is the identifying part of a receipt or
// obligation record of the retired authoritative_v2 authority.
type rpcAuthorityRecordShape struct {
	ReceiptID    string `json:"receipt_id"`
	DecisionID   string `json:"decision_id"`
	ObligationID string `json:"obligation_id"`
	TaskID       string `json:"bead_id"` // compat: phase B (#434)
}

// rpcRawPresent reports whether a JSON member was present and not null.
func rpcRawPresent(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// rpcAuthorityRecordIn reports whether an envelope's receipt or obligation
// member holds an authority record, and the task it names (the receipt's
// first).
func rpcAuthorityRecordIn(receipt, obligation json.RawMessage) (string, bool) {
	for _, raw := range []json.RawMessage{receipt, obligation} {
		if !rpcRawPresent(raw) {
			continue
		}
		var rec rpcAuthorityRecordShape
		_ = json.Unmarshal(raw, &rec)
		return rec.TaskID, true
	}
	return "", false
}

func rpcReceiptTargetsWait(susp rpcSuspendRecord, cand rpcWaitReceipt) bool {
	if cand.AuthorityRecord {
		return cand.authorityTaskID == susp.TaskID
	}
	if cand.TaskID != "" && cand.TaskID != susp.TaskID {
		return false
	}
	return cand.TaskID == susp.TaskID || (cand.WaitQuestionHash != "" && cand.WaitQuestionHash == susp.WaitQuestionHash)
}

// rpcFindMatchingReceipt scans inbox/receipts/, decision.answered event-log
// entries, and journal and task notes to find a verified answered receipt
// matching susp.
func rpcFindMatchingReceipt(
	env rpcSuspendEnv,
	susp rpcSuspendRecord,
	liveTask Task,
) (rpcWaitReceipt, rpcVerifiedReceipt, bool, error) {
	var candidates []rpcWaitReceipt

	// 1. Typed inbox receipt drop directory (inbox/receipts/*.json).
	if entries, err := os.ReadDir(env.receiptsDir()); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(env.receiptsDir(), e.Name()))
			if err != nil {
				continue
			}
			if cand, ok := rpcParseInboxReceiptBytes(e.Name(), raw); ok && rpcReceiptTargetsWait(susp, cand) {
				candidates = append(candidates, cand)
			}
		}
	}

	// 2. Sequenced event log decision.answered events carrying receipt payloads.
	if env.ReadDecisionEvents != nil {
		if evs, err := env.ReadDecisionEvents(susp.TaskID); err == nil {
			for _, ev := range slices.Backward(evs) {
				if ev.Kind != qmpEventDecisionAnswered || len(ev.Data) == 0 {
					continue
				}
				if cand, ok := rpcParseInboxReceiptBytes("", ev.Data); ok {
					cand.Source = "event_log"
					if cand.TaskID == "" {
						cand.TaskID = ev.Subject.Task
					}
					if rpcReceiptTargetsWait(susp, cand) {
						candidates = append(candidates, cand)
					}
				}
			}
		}
	}

	// 3. Legacy task notes and post-suspension journalNeedsMe (ONLY for non-V2 waits).
	if susp.DecisionID == "" {
		if susp.WaitKind == rpcWaitKindRunCommand && len(susp.ObligationIDs) == 0 {
			if ranLine, ok := rpcFindMatchingRanLine(liveTask.Notes, susp.RunCommand, susp.WaitNoteLineCount); ok {
				candidates = append(candidates, rpcWaitReceipt{
					Source:           kindTaskNote,
					TaskID:           susp.TaskID,
					WaitQuestionHash: susp.WaitQuestionHash,
					RanLine:          ranLine,
				})
			}
		} else if susp.WaitKind != rpcWaitKindRunCommand {
			// Scan live task notes recorded strictly after this wait first, then post-suspension journal entries.
			if ansLine, ok := rpcFindLegacyAnswerLineAfterWait(liveTask.Notes, susp.WaitQuestionHash, susp.WaitNoteLineCount); ok {
				candidates = append(candidates, rpcWaitReceipt{
					Source:     kindTaskNote,
					TaskID:     susp.TaskID,
					AnswerText: ansLine,
				})
			} else {
				lines := noteLines(liveTask.Notes)
				start := min(susp.WaitNoteLineCount, len(lines))
				for i := len(lines) - 1; i >= start; i-- {
					if strings.HasPrefix(lines[i], "NEEDS_ME ANSWERED:") {
						candidates = append(candidates, rpcWaitReceipt{
							Source:     kindTaskNote,
							TaskID:     susp.TaskID,
							AnswerText: lines[i],
						})
					}
				}
			}
			if env.ReadJournal != nil {
				if recs, err := env.ReadJournal(susp.SuspendedAt); err == nil {
					for _, r := range slices.Backward(recs) {
						if !susp.SuspendedAt.IsZero() && r.At.Before(susp.SuspendedAt) {
							continue
						}
						if r.Kind == journalNeedsMe && r.Task == susp.TaskID && strings.HasPrefix(strings.TrimSpace(r.Text), "NEEDS_ME ANSWERED:") {
							candidates = append(candidates, rpcWaitReceipt{
								Source:     "journal",
								TaskID:     r.Task,
								AnswerText: strings.TrimSpace(r.Text),
								AcceptedAt: r.At,
							})
						}
					}
				}
			}
		}
	}

	var firstReject error
	for _, cand := range candidates {
		verified, err := rpcValidateWaitReceipt(env, susp, liveTask, cand)
		if err == nil {
			return cand, verified, true, nil
		}
		if firstReject == nil {
			firstReject = err
		}
	}
	return rpcWaitReceipt{}, rpcVerifiedReceipt{}, false, firstReject
}

func rpcArchiveInboxReceipt(dir, file string) error {
	if file == "" || file == "." || filepath.Base(file) != file {
		return nil
	}
	done := filepath.Join(dir, "done")
	if err := rpcPrivateDir(done); err != nil {
		return err
	}
	err := os.Rename(filepath.Join(dir, file), filepath.Join(done, file))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// rpcArchiveMatchingInboxReceipts archives the consumed inbox receipt file (and
// any duplicate inbox receipt files matching the exact consumed receipt/obligation
// for this task) into inbox/receipts/done/ without touching unrelated files.
func rpcArchiveMatchingInboxReceipts(dir string, susp rpcSuspendRecord, verified rpcVerifiedReceipt) {
	if verified.File != "" {
		_ = rpcArchiveInboxReceipt(dir, verified.File)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		cand, ok := rpcParseInboxReceiptBytes(e.Name(), raw)
		if !ok {
			continue
		}
		matched := false
		if !cand.AuthorityRecord && cand.TaskID == susp.TaskID && cand.ReceiptID != "" {
			matched = cand.ReceiptID == verified.ReceiptID
		}
		if matched {
			_ = rpcArchiveInboxReceipt(dir, e.Name())
		}
	}
}

// rpcWakeFromInbox scans inbox/receipts/, the event log, and journal/task
// notes for a matching answered
// receipt and wakes the suspended pi-rpc worker once.
func rpcWakeFromInbox(env rpcSuspendEnv, id string) (*rpcSuspendRecord, bool, error) {
	if !rpcIDRE.MatchString(id) {
		return nil, false, errors.New("invalid task id")
	}
	if !rpcExists(id) {
		return nil, false, errors.New("no native RPC worker reservation")
	}
	if err := rpcCleanupBarrier(id); err != nil {
		return nil, false, err
	}
	lock, err := rpcAcquireSuspendLock(id)
	if err != nil {
		return nil, false, err
	}
	defer lock.Close()

	susp, ok, err := rpcLoadSuspend(id)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, fmt.Errorf("no suspension record for %s", id)
	}
	if susp.State == rpcSuspendStateSuspending {
		return nil, false, errors.New("hibernation did not complete; inspect suspend.json and status.json before waking")
	}

	liveTask, err := env.showTask(id)
	if err != nil {
		return nil, false, err
	}
	_, verified, found, rejectErr := rpcFindMatchingReceipt(env, susp, liveTask)
	if !found {
		if rejectErr != nil {
			return nil, false, rejectErr
		}
		return nil, false, fmt.Errorf("no matching answered receipt found for suspended wait [%s] on %s", susp.WaitQuestionHash, id)
	}
	return rpcExecuteWakeLocked(env, id, susp, verified)
}

func rpcExecuteWakeLocked(env rpcSuspendEnv, id string, susp rpcSuspendRecord, verified rpcVerifiedReceipt) (*rpcSuspendRecord, bool, error) {
	promptHash := rpcMessageHash("prompt", verified.PromptText)
	reqPath := filepath.Join(rpcDir(id), "requests", verified.RequestID+".json")

	switch susp.State {
	case rpcSuspendStateResumed:
		if susp.ReceiptID == verified.ReceiptID && susp.ResumeRequestID == verified.RequestID && susp.ReceiptHash == verified.ReceiptHash {
			var existing rpcReceipt
			if err := rpcLoad(reqPath, &existing); err != nil || existing.State != "accepted" || existing.Hash != promptHash {
				return nil, false, fmt.Errorf("resumed record for %s lacks matching accepted prompt receipt %s; inspect before retrying", id, verified.RequestID)
			}
			rpcArchiveMatchingInboxReceipts(env.receiptsDir(), susp, verified)
			return &susp, false, nil
		}
		return nil, false, fmt.Errorf("wait [%s] on %s was already resumed by receipt %s; refusing duplicate wake with %s", susp.WaitQuestionHash, id, susp.ReceiptID, verified.ReceiptID)

	case rpcSuspendStateResuming:
		if susp.ReceiptID != verified.ReceiptID || susp.ResumeRequestID != verified.RequestID || susp.ReceiptHash != verified.ReceiptHash {
			return nil, false, fmt.Errorf("wake already in progress for receipt %s; refusing conflicting receipt %s", susp.ReceiptID, verified.ReceiptID)
		}

	case rpcSuspendStateSuspended:
		var saved rpcStatus
		if err := rpcLoad(filepath.Join(rpcDir(id), "status.json"), &saved); err != nil {
			return nil, false, fmt.Errorf("read saved status before wake: %w", err)
		}
		if saved.Task != id || saved.Phase != "stopped" || saved.ChildPID != 0 || !saved.GracefulStopRequested ||
			saved.SessionID != susp.SessionID || saved.SessionFile != susp.SessionPath {
			return nil, false, errors.New("saved status does not match confirmed suspended session identity; refusing wake")
		}
		if err := rpcSettledReceipts(id); err != nil {
			return nil, false, fmt.Errorf("unsettled request receipts before wake: %w", err)
		}
		// Refuse ANY pre-existing request receipt when transitioning out of
		// suspended: each suspend cycle must mint a fresh stop_generation-bound
		// request ID, never colliding with or silently skipping delivery on an
		// earlier cycle's accepted receipt.
		if _, err := os.Stat(reqPath); err == nil {
			return nil, false, fmt.Errorf("pre-existing wake prompt receipt %s found before transitioning out of suspended; inspect receipts before retrying", verified.RequestID)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, false, err
		}

		// Persist resuming intent atomically BEFORE starting supervisor.
		susp.State = rpcSuspendStateResuming
		susp.ReceiptID = verified.ReceiptID
		susp.ReceiptHash = verified.ReceiptHash
		susp.ResumeRequestID = verified.RequestID
		susp.LastError = ""
		if err := rpcSave(rpcSuspendPath(id), susp); err != nil {
			return nil, false, err
		}

	default:
		return nil, false, fmt.Errorf("unknown suspend state %q", susp.State)
	}

	// Start or reconnect the supervisor on the exact saved session.
	reply, err := rpcClient(id, rpcRequest{Op: "status"})
	if err != nil || reply.Status == nil {
		if err := env.startSupervisor(id); err != nil {
			susp.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), susp)
			return nil, false, err
		}
		reply, err = rpcClient(id, rpcRequest{Op: "status"})
		if err != nil || reply.Status == nil {
			if err == nil {
				err = errors.New("supervisor returned empty status after start")
			}
			susp.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), susp)
			return nil, false, err
		}
	}
	st := *reply.Status
	if st.SessionID != susp.SessionID || st.SessionFile != susp.SessionPath {
		err := fmt.Errorf("resumed session identity mismatch: got (%s, %s), want (%s, %s)", st.SessionID, st.SessionFile, susp.SessionID, susp.SessionPath)
		susp.LastError = err.Error()
		_ = rpcSave(rpcSuspendPath(id), susp)
		return nil, false, err
	}
	if st.Error != "" || st.Phase == "stopping" || st.Phase == "blocked" || st.Phase == "parked" || rpcParked(id) {
		err := fmt.Errorf("resumed worker cannot accept receipt prompt (phase=%q error=%q)", st.Phase, st.Error)
		susp.LastError = err.Error()
		_ = rpcSave(rpcSuspendPath(id), susp)
		return nil, false, err
	}

	// Reconcile any existing receipt before sending to guarantee zero duplicate delivery.
	alreadyAccepted := false
	var existing rpcReceipt
	if err := rpcLoad(reqPath, &existing); err == nil {
		if existing.Hash != promptHash || existing.operation() != "prompt" {
			err := fmt.Errorf("wake request %s hash/operation mismatch; refusing replay", verified.RequestID)
			susp.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), susp)
			return nil, false, err
		}
		switch existing.State {
		case "accepted":
			alreadyAccepted = true
		case "intent":
			err := fmt.Errorf("wake prompt %s delivery unknown (intent); inspect receipt/events, never replay", verified.RequestID)
			susp.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), susp)
			return nil, false, err
		case "rejected":
			err := fmt.Errorf("wake prompt %s was rejected; inspect receipt/events before retrying", verified.RequestID)
			susp.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), susp)
			return nil, false, err
		default:
			err := fmt.Errorf("wake prompt %s has unknown receipt state %q", verified.RequestID, existing.State)
			susp.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), susp)
			return nil, false, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		susp.LastError = err.Error()
		_ = rpcSave(rpcSuspendPath(id), susp)
		return nil, false, err
	}

	if !alreadyAccepted {
		if st.Phase != "idle" {
			err := fmt.Errorf("resumed worker is not idle before wake delivery (phase=%q); inspect status before retrying", st.Phase)
			susp.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), susp)
			return nil, false, err
		}
		pr, err := rpcClient(id, rpcRequest{Op: "prompt", ID: verified.RequestID, Text: verified.PromptText})
		if err != nil {
			susp.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), susp)
			return nil, false, fmt.Errorf("deliver wake receipt prompt %s: %w", verified.RequestID, err)
		}
		if pr.Receipt == nil || pr.Receipt.State != "accepted" {
			state := "missing"
			if pr.Receipt != nil {
				state = pr.Receipt.State
			}
			err := fmt.Errorf("wake receipt prompt %s not accepted (state=%s); inspect receipt, never replay", verified.RequestID, state)
			susp.LastError = err.Error()
			_ = rpcSave(rpcSuspendPath(id), susp)
			return nil, false, err
		}
	}

	susp.State = rpcSuspendStateResumed
	susp.ResumedAt = env.now().UTC()
	susp.ResumeGen = st.Generation
	susp.LastError = ""
	if err := rpcSave(rpcSuspendPath(id), susp); err != nil {
		return nil, false, err
	}
	rpcArchiveMatchingInboxReceipts(env.receiptsDir(), susp, verified)
	return &susp, true, nil
}

// rpcSuspendEligible hibernates all live, idle pi-rpc workers whose tasks are
// currently in needs_me at an identifiable wait boundary. Non-needs_me, busy, or
// already-suspended workers are skipped cleanly.
func rpcSuspendEligible(env rpcSuspendEnv) ([]string, map[string]error) {
	entries, err := os.ReadDir(rpcRoot())
	if err != nil {
		return nil, nil
	}
	var suspended []string
	errs := map[string]error{}
	for _, e := range entries {
		if !e.IsDir() || !rpcIDRE.MatchString(e.Name()) {
			continue
		}
		id := e.Name()
		if !rpcExists(id) {
			continue
		}
		if existing, ok, loadErr := rpcLoadSuspend(id); loadErr == nil && ok && existing.State == rpcSuspendStateSuspended && rpcLeaseFree(id) {
			continue
		}
		r, err := rpcClient(id, rpcRequest{Op: "status"})
		if err != nil || r.Status == nil || (r.Status.Phase != "idle" && r.Status.Phase != "parked") || r.Status.Error != "" {
			continue
		}
		b, err := env.showTask(id)
		if err != nil || b.Status != StatusNeedsMe {
			continue
		}
		if _, err := rpcSuspend(env, id); err != nil {
			errs[id] = err
			continue
		}
		suspended = append(suspended, id)
	}
	return suspended, errs
}

// rpcWakeEligible wakes every suspended pi-rpc worker that has a verified
// matching answered receipt in inbox receipts, the event log, or journal/task
// notes.
func rpcWakeEligible(env rpcSuspendEnv) ([]string, map[string]error) {
	entries, err := os.ReadDir(rpcRoot())
	if err != nil {
		return nil, nil
	}
	var woke []string
	errs := map[string]error{}
	for _, e := range entries {
		if !e.IsDir() || !rpcIDRE.MatchString(e.Name()) {
			continue
		}
		id := e.Name()
		if !rpcExists(id) {
			continue
		}
		susp, ok, err := rpcLoadSuspend(id)
		if err != nil {
			errs[id] = err
			continue
		}
		if !ok || (susp.State != rpcSuspendStateSuspended && susp.State != rpcSuspendStateResuming) {
			continue
		}
		liveTask, err := env.showTask(id)
		if err != nil {
			errs[id] = err
			continue
		}
		_, _, found, rejectErr := rpcFindMatchingReceipt(env, susp, liveTask)
		if !found {
			if rejectErr != nil {
				errs[id] = rejectErr
			}
			continue
		}
		_, didWake, err := rpcWakeFromInbox(env, id)
		if err != nil {
			errs[id] = err
			continue
		}
		if didWake {
			woke = append(woke, id)
		}
	}
	return woke, errs
}

// humanOnly is whether this wait needs the operator's own answer. A wait
// suspended before the dial was removed carries a class instead of a stop
// line: 8 or 9, or no class at all on a structured question it recorded as
// human-only, keeps the caution it was suspended with.
func (r rpcSuspendRecord) humanOnly() bool {
	return r.HumanOnly || r.Critical || r.Stop != "" || r.ClassN >= 8
}
