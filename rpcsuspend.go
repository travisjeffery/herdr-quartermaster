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

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

const (
	rpcSuspendVersion = 1

	rpcSuspendStateSuspending = "suspending"
	rpcSuspendStateSuspended  = "suspended"
	rpcSuspendStateResuming   = "resuming"
	rpcSuspendStateResumed    = "resumed"

	rpcWaitKindDecisionV2   = "decision_v2"
	rpcWaitKindQuestion     = "question"
	rpcWaitKindFreeText     = "free_text"
	rpcWaitKindRunCommand   = "run_command"
	rpcWaitKindUnstructured = "unstructured"

	rpcDefaultSuspendTimeout = 5 * time.Second
)

// rpcSuspendRecord persists hibernation metadata for a headless pi-rpc worker
// stopped at a needs_me wait boundary. It never mutates bead status, bead
// notes, RUN: obligations, parking barriers, or authority records.
type rpcSuspendRecord struct {
	Version int    `json:"version"`
	State   string `json:"state"`

	BeadID           string    `json:"bead_id"`
	SessionID        string    `json:"session_id"`
	SessionPath      string    `json:"session_path"`
	WaitQuestionHash string    `json:"wait_question_hash"`
	SuspendedAt      time.Time `json:"suspended_at"`

	AskedHash         string   `json:"asked_hash,omitempty"`
	QuestionHash      string   `json:"question_hash,omitempty"`
	WaitKind          string   `json:"wait_kind"`
	Critical          bool     `json:"critical,omitempty"`
	HumanOnly         bool     `json:"human_only,omitempty"`
	ClassN            int      `json:"class_n"`
	PendingRun        bool     `json:"pending_run,omitempty"`
	RunCommand        string   `json:"run_command,omitempty"`
	ObligationIDs     []string `json:"obligation_ids,omitempty"`
	BeadIncarnation   int      `json:"bead_incarnation,omitempty"`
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
	Bead      string            `json:"bead"`
	Exists    bool              `json:"exists"`
	LeaseFree bool              `json:"lease_free"`
	Record    *rpcSuspendRecord `json:"record,omitempty"`
}

// rpcInboxReceiptEnvelope is the typed JSON envelope for answered decision or
// obligation resolution receipts dropped into inbox/receipts/.
type rpcInboxReceiptEnvelope struct {
	Kind       string                          `json:"kind,omitempty"`
	BeadID     string                          `json:"bead_id,omitempty"`
	Receipt    *waitauthority.ReceiptRecord    `json:"receipt,omitempty"`
	Obligation *waitauthority.ObligationRecord `json:"obligation,omitempty"`

	// Legacy Beads-only fields (never accepted for V2-Auth DecisionID waits).
	WaitQuestionHash string    `json:"wait_question_hash,omitempty"`
	ReceiptID        string    `json:"receipt_id,omitempty"`
	AnswerText       string    `json:"answer_text,omitempty"`
	Actor            string    `json:"actor,omitempty"`
	Via              string    `json:"via,omitempty"`
	RanLine          string    `json:"ran_line,omitempty"`
	AcceptedAt       time.Time `json:"accepted_at,omitempty"`
}

// rpcWaitReceipt normalizes a candidate wait-resolution receipt from an
// authoritative snapshot, inbox receipt file, sequenced event log, journal, or
// bead note before strict validation.
type rpcWaitReceipt struct {
	Source              string                          `json:"source,omitempty"`
	File                string                          `json:"file,omitempty"`
	AuthorityReceipt    *waitauthority.ReceiptRecord    `json:"receipt,omitempty"`
	AuthorityObligation *waitauthority.ObligationRecord `json:"obligation,omitempty"`

	BeadID           string    `json:"bead_id,omitempty"`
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
	PendingRun       bool
	RunCommand       string
	ObligationIDs    []string
	BeadIncarnation  int
	DecisionID       string
	DecisionRev      int
	AuthDigest       string
	TargetRef        string
	InstallationID   string
	HistoryLineage   string
	Epoch            uint64
}

// rpcSuspendEnv holds read-only and lifecycle dependencies for hibernation and
// receipt-driven wake. It intentionally exposes no bead-mutation callbacks so
// suspend/resume cannot drop, clear, or alter human gates or RUN: obligations.
type rpcSuspendEnv struct {
	Cfg                Config
	Show               func(id string) (Bead, error)
	Start              func(id string) error
	Now                func() time.Time
	Timeout            time.Duration
	AuthoritySnapshot  func() *waitauthority.StateSnapshot
	InboxReceiptsDir   string
	ReadJournal        func(since time.Time) ([]journalRecord, error)
	ReadDecisionEvents func(beadID string) ([]qmpEvent, error)
}

func defaultRPCSuspendEnv(cfg Config) rpcSuspendEnv {
	return rpcSuspendEnv{
		Cfg:                cfg,
		Show:               (Beads{}).Show,
		Start:              rpcStart,
		Now:                time.Now,
		Timeout:            rpcDefaultSuspendTimeout,
		ReadJournal:        readJournal,
		ReadDecisionEvents: readDecisionAnsweredEvents,
	}
}

// readDecisionAnsweredEvents returns the decision.answered events about
// beadID, in seq order. Only those are read from the log, not all of it.
func readDecisionAnsweredEvents(beadID string) ([]qmpEvent, error) {
	snap, err := readEventLogSnapshotMatching(0, EventFilter{Kinds: []string{qmpEventDecisionAnswered}, Bead: beadID}, false, 0)
	if err != nil {
		return nil, err
	}
	// An empty beadID is no filter to EventFilter; here it means events
	// about no bead, as it always has.
	return slices.DeleteFunc(snap.Events, func(ev qmpEvent) bool { return ev.Subject.Bead != beadID }), nil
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

func (e rpcSuspendEnv) showBead(id string) (Bead, error) {
	if e.Show != nil {
		return e.Show(id)
	}
	return (Beads{}).Show(id)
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

func (e rpcSuspendEnv) authoritySnap() *waitauthority.StateSnapshot {
	if e.AuthoritySnapshot != nil {
		return e.AuthoritySnapshot()
	}
	return nil
}

func rpcSuspendPath(id string) string     { return filepath.Join(rpcDir(id), "suspend.json") }
func rpcSuspendLockPath(id string) string { return filepath.Join(rpcDir(id), "suspend.lock") }

func rpcLoadSuspend(id string) (rpcSuspendRecord, bool, error) {
	if !rpcIDRE.MatchString(id) {
		return rpcSuspendRecord{}, false, errors.New("invalid bead id")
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
		return nil, errors.New("invalid bead id")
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
		return rpcSuspendInspection{}, errors.New("invalid bead id")
	}
	rec, ok, err := rpcLoadSuspend(id)
	if err != nil {
		return rpcSuspendInspection{}, err
	}
	out := rpcSuspendInspection{
		Bead:      id,
		Exists:    ok,
		LeaseFree: rpcLeaseFree(id),
	}
	if ok {
		out.Record = &rec
	}
	return out, nil
}

// rpcWriteInboxReceipt atomically writes a typed receipt envelope to dir
// (creating it with 0700 permissions if absent) and returns its filename.
func rpcWriteInboxReceipt(dir string, env rpcInboxReceiptEnvelope) (string, error) {
	if err := rpcPrivateDir(dir); err != nil {
		return "", err
	}
	name := "rcpt-" + rpcID() + ".json"
	if err := rpcSave(filepath.Join(dir, name), env); err != nil {
		return "", err
	}
	return name, nil
}

func rpcValidateSuspendedIdentity(id string, susp rpcSuspendRecord, prev rpcStatus) error {
	if susp.Version != rpcSuspendVersion || susp.BeadID != id || susp.SessionID == "" || susp.SessionPath == "" || susp.WaitQuestionHash == "" || susp.StopGeneration == "" {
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

// rpcExtractWaitBoundary inspects a live needs_me bead and optional authority
// snapshot to derive an immutable wait fingerprint without mutating any state.
func rpcExtractWaitBoundary(b Bead, snap *waitauthority.StateSnapshot) (rpcWaitBoundary, error) {
	if b.Status != StatusNeedsMe {
		return rpcWaitBoundary{}, fmt.Errorf("bead %s is %s, not needs_me; hibernation requires a needs_me wait boundary", b.ID, b.Status)
	}

	var (
		openDec     *waitauthority.DecisionRecord
		pendingObls []string
		beadInc     int
		instID      string
		lineage     string
		epoch       uint64
	)

	if snap != nil {
		if snap.Meta.Barrier != waitauthority.BarrierActive {
			return rpcWaitBoundary{}, fmt.Errorf("authority barrier is %s; refusing hibernation fail-closed", snap.Meta.Barrier)
		}
		instID = snap.Meta.InstallationID
		lineage = snap.Meta.HistoryLineage
		epoch = snap.Meta.Epoch
		if br, ok := snap.Beads[b.ID]; ok {
			if !waitauthority.IsActiveStatus(br.Status) {
				return rpcWaitBoundary{}, fmt.Errorf("authority bead %s is %s, not active", b.ID, br.Status)
			}
			beadInc = br.Incarnation
		}
		for _, dec := range snap.Decisions {
			if dec.BeadID == b.ID && dec.State == waitauthority.DecisionOpen {
				if openDec != nil {
					return rpcWaitBoundary{}, fmt.Errorf("multiple open authority decisions on %s (%s@%d and %s@%d); refusing ambiguous hibernation", b.ID, openDec.DecisionID, openDec.Rev, dec.DecisionID, dec.Rev)
				}
				openDec = dec
			}
		}
		if openDec != nil {
			if openDec.AuthDigest == "" {
				return rpcWaitBoundary{}, fmt.Errorf("open authority decision %s@%d has empty auth_digest", openDec.DecisionID, openDec.Rev)
			}
			if openDec.BeadIncarnation > 0 {
				beadInc = openDec.BeadIncarnation
			}
		}
		pendingObls = snap.PendingObligationsForBead(b.ID)
		if openDec == nil && len(pendingObls) == 0 && snap.Meta.Mode == waitauthority.AuthorityGradeAuthoritativeV2 {
			return rpcWaitBoundary{}, fmt.Errorf("authority snapshot in %s mode has no open decision or pending obligation for %s; refusing legacy downgrade", snap.Meta.Mode, b.ID)
		}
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
	pendingRun := pendingRunNote || len(pendingObls) > 0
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
	if hasStruct {
		critical = qStruct.isCritical()
		classN = qStruct.ClassN
	} else if hasFree {
		critical = qFree.isCritical()
		classN = qFree.ClassN
	}
	for _, l := range afterLines {
		if strings.HasPrefix(l, "CRITICAL:") {
			critical = true
		}
		if _, cn, ok := parseClassLine(l); ok && classN < 0 && cn >= 0 {
			classN = cn
		}
	}

	var (
		decisionID  string
		decisionRev int
		authDigest  string
		targetRef   string
		decHuman    bool
	)
	if openDec != nil {
		decisionID = openDec.DecisionID
		decisionRev = openDec.Rev
		authDigest = openDec.AuthDigest
		targetRef = openDec.TargetRef
		if openDec.Critical || (openDec.Terms != nil && openDec.Terms.Policy.Critical) {
			critical = true
		}
		effClass := openDec.Class
		if openDec.Terms != nil {
			effClass = max(effClass, int(openDec.Terms.ClassAndCounts.StatedClass), int(openDec.Terms.ClassAndCounts.ComputedFloorClass))
			if openDec.Terms.Policy.HumanOnly || openDec.Terms.Policy.Critical || openDec.Terms.ActorBinding.ChannelScope == "operator_only" {
				decHuman = true
			}
		}
		if effClass > classN {
			classN = effClass
		}
		if openDec.HumanOnly || openDec.Critical || effClass > maxStanding {
			decHuman = true
		}
	}

	humanOnly := decHuman || critical || pendingRun || classN < 0 || classN > maxStanding || (openDec == nil && !hasStruct)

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
	case openDec != nil:
		waitKind = rpcWaitKindDecisionV2
		waitQuestionHash = openDec.AuthDigest
	case pendingRun:
		waitKind = rpcWaitKindRunCommand
		if askedHash != "" {
			waitQuestionHash = askedHash
		} else if len(pendingObls) > 0 && snap != nil {
			h := sha256.New()
			for _, oid := range pendingObls {
				_, _ = h.Write([]byte(oid))
				_, _ = h.Write([]byte{0})
				if obl, ok := snap.Obligations[oid]; ok {
					_, _ = h.Write([]byte(obl.CommandDigest))
				}
				_, _ = h.Write([]byte{'\n'})
			}
			waitQuestionHash = hex.EncodeToString(h.Sum(nil))[:16]
		}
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
		return rpcWaitBoundary{}, fmt.Errorf("needs_me bead %s has no identifiable wait question, decision, or RUN: obligation", b.ID)
	}

	return rpcWaitBoundary{
		WaitQuestionHash: waitQuestionHash,
		AskedHash:        askedHash,
		QuestionHash:     questionHash,
		WaitKind:         waitKind,
		Critical:         critical,
		HumanOnly:        humanOnly,
		ClassN:           classN,
		PendingRun:       pendingRun,
		RunCommand:       runCmd,
		ObligationIDs:    pendingObls,
		BeadIncarnation:  beadInc,
		DecisionID:       decisionID,
		DecisionRev:      decisionRev,
		AuthDigest:       authDigest,
		TargetRef:        targetRef,
		InstallationID:   instID,
		HistoryLineage:   lineage,
		Epoch:            epoch,
	}, nil
}

// rpcSuspend hibernates an idle headless pi-rpc worker once its bead is in
// needs_me and its turn is at rest. It writes durable hibernation metadata,
// shuts down the pi-rpc supervisor/child via guarded graceful stop without
// force-killing, and verifies the process lease is released.
func rpcSuspend(env rpcSuspendEnv, id string) (*rpcSuspendRecord, error) {
	if !rpcIDRE.MatchString(id) {
		return nil, errors.New("invalid bead id")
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

	b, err := env.showBead(id)
	if err != nil {
		return nil, err
	}
	wb, err := rpcExtractWaitBoundary(b, env.authoritySnap())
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
		BeadID:            id,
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
		PendingRun:        wb.PendingRun,
		RunCommand:        wb.RunCommand,
		ObligationIDs:     wb.ObligationIDs,
		BeadIncarnation:   wb.BeadIncarnation,
		WaitNoteLineCount: len(noteLines(b.Notes)),
		DecisionID:        wb.DecisionID,
		DecisionRev:       wb.DecisionRev,
		AuthDigest:        wb.AuthDigest,
		TargetRef:         wb.TargetRef,
		InstallationID:    wb.InstallationID,
		HistoryLineage:    wb.HistoryLineage,
		Epoch:             wb.Epoch,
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

func rpcWakeRequestID(beadID, stopGeneration, waitHash, receiptID string) string {
	sum := sha256.Sum256([]byte(beadID + "\x00" + stopGeneration + "\x00" + waitHash + "\x00" + receiptID))
	return "wake-" + hex.EncodeToString(sum[:])[:24]
}

func rpcPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func rpcTimePtrEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.UTC().Equal(b.UTC())
}

func rpcActorPtrEqual(a, b *waitauthority.Actor) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func rpcValidateV2AuthReceipt(
	susp rpcSuspendRecord,
	snap *waitauthority.StateSnapshot,
	ar *waitauthority.ReceiptRecord,
	now time.Time,
) (rpcVerifiedReceipt, error) {
	if ar == nil {
		return rpcVerifiedReceipt{}, errors.New("missing authoritative wait receipt")
	}
	if strings.TrimSpace(ar.ReceiptID) == "" {
		return rpcVerifiedReceipt{}, errors.New("authority receipt missing receipt_id")
	}
	if ar.BeadID != susp.BeadID {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt bead %q does not match suspended bead %q", ar.BeadID, susp.BeadID)
	}
	if susp.BeadIncarnation > 0 && ar.BeadIncarnation != susp.BeadIncarnation {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt bead incarnation %d does not match suspended incarnation %d", ar.BeadIncarnation, susp.BeadIncarnation)
	}
	if susp.InstallationID != "" && ar.InstallationID != susp.InstallationID {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt installation_id %q does not match suspended %q", ar.InstallationID, susp.InstallationID)
	}
	if susp.HistoryLineage != "" && ar.HistoryLineage != susp.HistoryLineage {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt history_lineage %q does not match suspended %q", ar.HistoryLineage, susp.HistoryLineage)
	}
	if susp.Epoch > 0 && ar.Epoch != susp.Epoch {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt epoch %d does not match suspended epoch %d", ar.Epoch, susp.Epoch)
	}
	if susp.DecisionID != "" {
		if ar.DecisionID != susp.DecisionID || ar.Rev != susp.DecisionRev {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt decision %s@%d does not match suspended wait %s@%d", ar.DecisionID, ar.Rev, susp.DecisionID, susp.DecisionRev)
		}
	}
	if susp.AuthDigest != "" {
		if ar.AuthDigest == "" || ar.AuthDigest != susp.AuthDigest {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt auth_digest %q does not match suspended %q", ar.AuthDigest, susp.AuthDigest)
		}
	} else if susp.WaitQuestionHash != "" && ar.AuthDigest != susp.WaitQuestionHash {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt auth_digest %q does not match suspended wait_question_hash %q", ar.AuthDigest, susp.WaitQuestionHash)
	}
	if susp.TargetRef != "" && ar.TargetRef != susp.TargetRef {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt target_ref %q does not match suspended %q", ar.TargetRef, susp.TargetRef)
	}
	if ar.Disposition != "answer" && ar.Disposition != "workflow_approve" {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s disposition %q is not an answered wait resolution", ar.ReceiptID, ar.Disposition)
	}
	// Strict expiry inequality (now < use_until); equality at expiry is refused.
	if ar.UseUntil != nil && !now.Before(*ar.UseUntil) {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s expired at %s", ar.ReceiptID, ar.UseUntil.UTC().Format(time.RFC3339))
	}

	// Closed choice_tag and payload pairing checks.
	switch ar.ChoiceTag {
	case "option":
		if ar.OptionID == nil || !waitauthority.ValidateOptionID(*ar.OptionID) {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s choice_tag=option requires valid option_id", ar.ReceiptID)
		}
		if ar.OptionOrTextDigest == nil || *ar.OptionOrTextDigest != *ar.OptionID {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s option_id_or_text_digest mismatch", ar.ReceiptID)
		}
		if ar.CommentPresent || (ar.CommentText != nil && *ar.CommentText != "") || ar.CommentDigest != nil {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s choice_tag=option forbids comment fields", ar.ReceiptID)
		}
	case "option_with_comment":
		if ar.OptionID == nil || !waitauthority.ValidateOptionID(*ar.OptionID) {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s choice_tag=option_with_comment requires valid option_id", ar.ReceiptID)
		}
		if ar.OptionOrTextDigest == nil || *ar.OptionOrTextDigest != *ar.OptionID {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s option_id_or_text_digest mismatch", ar.ReceiptID)
		}
		if !ar.CommentPresent || ar.CommentText == nil || strings.TrimSpace(*ar.CommentText) == "" {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s choice_tag=option_with_comment requires non-blank comment", ar.ReceiptID)
		}
		if ar.CommentDigest == nil || *ar.CommentDigest != waitauthority.SHA256Digest([]byte(*ar.CommentText)) {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s comment_digest does not match comment_text", ar.ReceiptID)
		}
	case "free_text":
		if ar.OptionID != nil {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s choice_tag=free_text forbids option_id", ar.ReceiptID)
		}
		if ar.CommentPresent || (ar.CommentText != nil && *ar.CommentText != "") || ar.CommentDigest != nil {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s choice_tag=free_text forbids comment fields", ar.ReceiptID)
		}
		if ar.OptionOrTextDigest == nil || !waitauthority.ValidateSHA256Digest(*ar.OptionOrTextDigest) {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s choice_tag=free_text requires sha256 option_id_or_text_digest", ar.ReceiptID)
		}
	default:
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s has unsupported choice_tag %q", ar.ReceiptID, ar.ChoiceTag)
	}

	requireHuman := susp.HumanOnly || susp.Critical || susp.ClassN > maxStanding || susp.ClassN < 0

	if snap != nil {
		dec, ok := snap.Decisions[waitauthority.DecisionKey(ar.DecisionID, ar.Rev)]
		if !ok {
			return rpcVerifiedReceipt{}, fmt.Errorf("decision %s@%d absent from authority snapshot", ar.DecisionID, ar.Rev)
		}
		if dec.BeadID != susp.BeadID {
			return rpcVerifiedReceipt{}, fmt.Errorf("authority decision %s@%d belongs to %s, not %s", ar.DecisionID, ar.Rev, dec.BeadID, susp.BeadID)
		}
		if dec.State != waitauthority.DecisionAnswered {
			return rpcVerifiedReceipt{}, fmt.Errorf("authority decision %s@%d is %s, not answered", ar.DecisionID, ar.Rev, dec.State)
		}
		if dec.ReceiptID != ar.ReceiptID {
			return rpcVerifiedReceipt{}, fmt.Errorf("authority decision %s@%d bound to receipt %q, not %q", ar.DecisionID, ar.Rev, dec.ReceiptID, ar.ReceiptID)
		}
		if dec.AuthDigest != ar.AuthDigest {
			return rpcVerifiedReceipt{}, fmt.Errorf("authority decision %s@%d auth_digest mismatch", ar.DecisionID, ar.Rev)
		}
		stored, ok := snap.Receipts[ar.ReceiptID]
		if !ok {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s absent from authority snapshot", ar.ReceiptID)
		}
		if stored.ReceiptID != ar.ReceiptID ||
			stored.InstallationID != ar.InstallationID ||
			stored.HistoryLineage != ar.HistoryLineage ||
			stored.Epoch != ar.Epoch ||
			stored.DecisionID != ar.DecisionID ||
			stored.Rev != ar.Rev ||
			stored.BeadID != ar.BeadID ||
			stored.BeadIncarnation != ar.BeadIncarnation ||
			stored.TargetRef != ar.TargetRef ||
			stored.AuthDigest != ar.AuthDigest ||
			stored.Disposition != ar.Disposition ||
			stored.ChoiceTag != ar.ChoiceTag ||
			!rpcPtrEqual(stored.OptionID, ar.OptionID) ||
			!rpcPtrEqual(stored.OptionOrTextDigest, ar.OptionOrTextDigest) ||
			stored.CommentPresent != ar.CommentPresent ||
			!rpcPtrEqual(stored.CommentText, ar.CommentText) ||
			!rpcPtrEqual(stored.CommentDigest, ar.CommentDigest) ||
			!rpcTimePtrEqual(stored.UseUntil, ar.UseUntil) ||
			stored.AuthMode != ar.AuthMode ||
			stored.Chooser != ar.Chooser {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s does not match authoritative snapshot record", ar.ReceiptID)
		}
		if stored.UseUntil != nil && !now.Before(*stored.UseUntil) {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s expired at %s", ar.ReceiptID, stored.UseUntil.UTC().Format(time.RFC3339))
		}

		// Defense-in-depth text mode, option membership, and human-only checks.
		switch dec.AllowedTextMode {
		case "none":
			if ar.ChoiceTag == "free_text" || ar.ChoiceTag == "option_with_comment" {
				return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s violates decision allowed_text_mode=none", ar.ReceiptID)
			}
		case "comment_only":
			if ar.ChoiceTag == "free_text" {
				return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s violates decision allowed_text_mode=comment_only", ar.ReceiptID)
			}
		case "free_text_only":
			if ar.ChoiceTag != "free_text" {
				return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s violates decision allowed_text_mode=free_text_only", ar.ReceiptID)
			}
		}
		if dec.Terms != nil && (ar.ChoiceTag == "option" || ar.ChoiceTag == "option_with_comment") {
			found := false
			for i := range dec.Terms.Options {
				if dec.Terms.Options[i].OptionID == *ar.OptionID {
					if dec.Terms.Options[i].ActionKind == "close" {
						return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s option %q has forbidden close action", ar.ReceiptID, *ar.OptionID)
					}
					if dec.Terms.Options[i].ActionClass > maxStanding || dec.Terms.Options[i].ActionClass > dec.Terms.Policy.AutonomyLevelCeiling {
						requireHuman = true
					}
					found = true
					break
				}
			}
			if !found {
				return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s option %q is not defined on decision %s@%d", ar.ReceiptID, *ar.OptionID, ar.DecisionID, ar.Rev)
			}
		}
		if dec.HumanOnly || dec.Critical || dec.Class > maxStanding ||
			(dec.Terms != nil && (dec.Terms.Policy.HumanOnly || dec.Terms.Policy.Critical ||
				dec.Terms.ActorBinding.ChannelScope == "operator_only" ||
				dec.Terms.ClassAndCounts.StatedClass > maxStanding ||
				dec.Terms.ClassAndCounts.ComputedFloorClass > maxStanding)) {
			requireHuman = true
		}
	}

	if strings.TrimSpace(ar.Chooser.Name) == "" {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s missing chooser name", ar.ReceiptID)
	}
	switch ar.Chooser.Attestation.Level {
	case waitauthority.AttestClaimed, waitauthority.AttestUnknown, "":
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s has untrusted attestation level %q", ar.ReceiptID, ar.Chooser.Attestation.Level)
	}
	if ar.AuthMode == waitauthority.AuthModeDialAuto && ar.ChoiceTag != "option" {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s dial_auto auth_mode requires choice_tag=option, got %q", ar.ReceiptID, ar.ChoiceTag)
	}
	if requireHuman {
		switch ar.AuthMode {
		case waitauthority.AuthModeHumanReceipt, waitauthority.AuthModeOperatorAttested:
		default:
			return rpcVerifiedReceipt{}, fmt.Errorf("human-only/critical wait requires human operator receipt, got auth_mode=%q", ar.AuthMode)
		}
		switch ar.Chooser.Attestation.Level {
		case waitauthority.AttestOperatorCapability, waitauthority.AttestDevice:
		default:
			return rpcVerifiedReceipt{}, fmt.Errorf("human-only/critical wait requires operator/device attestation, got %q", ar.Chooser.Attestation.Level)
		}
	} else {
		switch ar.AuthMode {
		case waitauthority.AuthModeHumanReceipt, waitauthority.AuthModeOperatorAttested, waitauthority.AuthModeDialAuto:
		default:
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s has unacceptable auth_mode %q", ar.ReceiptID, ar.AuthMode)
		}
		switch ar.Chooser.Attestation.Level {
		case waitauthority.AttestOperatorCapability, waitauthority.AttestDevice, waitauthority.AttestAgent, waitauthority.AttestSystem:
		default:
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt %s has unacceptable attestation level %q", ar.ReceiptID, ar.Chooser.Attestation.Level)
		}
	}

	hashInput := fmt.Sprintf("v2|%s|%s|%d|%s|%d|%s|%s|%s|%s|%s|%s",
		ar.InstallationID, ar.HistoryLineage, ar.Epoch,
		ar.DecisionID, ar.Rev, ar.AuthDigest, ar.ReceiptID,
		ar.Disposition, ar.ChoiceTag,
		rpcDeref(ar.OptionOrTextDigest), rpcDeref(ar.CommentDigest))
	rcptHash := fmt.Sprintf("%x", sha256.Sum256([]byte(hashInput)))
	reqID := rpcWakeRequestID(susp.BeadID, susp.StopGeneration, susp.WaitQuestionHash, ar.ReceiptID)

	var b strings.Builder
	b.WriteString("[quartermaster: wait receipt resumed saved session]\n")
	fmt.Fprintf(&b, "Decision: %s@%d (auth_digest: %s)\n", ar.DecisionID, ar.Rev, ar.AuthDigest)
	fmt.Fprintf(&b, "Receipt: %s (disposition: %s, auth_mode: %s, chooser: %s [%s/%s])\n",
		ar.ReceiptID, ar.Disposition, ar.AuthMode, ar.Chooser.Name, ar.Chooser.Attestation.Level, ar.Chooser.Attestation.Via)
	switch ar.ChoiceTag {
	case "option":
		fmt.Fprintf(&b, "Choice (option): %s\n", *ar.OptionID)
	case "option_with_comment":
		fmt.Fprintf(&b, "Choice (option_with_comment): %s\nComment: %s\n", *ar.OptionID, *ar.CommentText)
	case "free_text":
		fmt.Fprintf(&b, "Choice (free_text): digest %s\n", *ar.OptionOrTextDigest)
	}
	if ar.UseUntil != nil {
		fmt.Fprintf(&b, "Use-Until: %s\n", ar.UseUntil.UTC().Format(time.RFC3339))
	}
	b.WriteString("Your saved session was resumed from a needs_me wait boundary without replaying prior turns. Inspect your bead and workspace state, verify any remaining gates or obligations, and continue with this receipt.")

	return rpcVerifiedReceipt{
		ReceiptID:   ar.ReceiptID,
		ReceiptHash: rcptHash,
		RequestID:   reqID,
		PromptText:  b.String(),
	}, nil
}

func rpcDeref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func rpcValidateObligationResolution(susp rpcSuspendRecord, obl *waitauthority.ObligationRecord) error {
	if obl == nil {
		return errors.New("missing obligation record")
	}
	if obl.BeadID != susp.BeadID {
		return fmt.Errorf("obligation %s belongs to %s, not %s", obl.ObligationID, obl.BeadID, susp.BeadID)
	}
	if susp.BeadIncarnation > 0 && obl.BeadIncarnation != susp.BeadIncarnation {
		return fmt.Errorf("obligation %s bead incarnation %d does not match suspended %d", obl.ObligationID, obl.BeadIncarnation, susp.BeadIncarnation)
	}
	if obl.State != waitauthority.ObligationResolved {
		return fmt.Errorf("obligation %s is %s, not resolved", obl.ObligationID, obl.State)
	}
	if obl.Reporter == nil || strings.TrimSpace(obl.Reporter.Name) == "" || obl.Reporter.Attestation.Level != waitauthority.AttestOperatorCapability {
		return fmt.Errorf("obligation %s lacks operator capability provenance", obl.ObligationID)
	}
	if strings.TrimSpace(obl.ReportedOutcomeDigest) == "" {
		return fmt.Errorf("obligation %s missing reported_outcome_digest", obl.ObligationID)
	}
	return nil
}

func rpcObligationMatchesSnapshot(stored, submitted *waitauthority.ObligationRecord) bool {
	if stored == nil || submitted == nil {
		return false
	}
	return stored.ObligationID == submitted.ObligationID &&
		stored.Version == submitted.Version &&
		stored.BeadID == submitted.BeadID &&
		stored.BeadIncarnation == submitted.BeadIncarnation &&
		stored.Kind == submitted.Kind &&
		stored.State == submitted.State &&
		stored.CommandDigest == submitted.CommandDigest &&
		stored.ReportedOutcomeDigest == submitted.ReportedOutcomeDigest &&
		rpcActorPtrEqual(stored.Reporter, submitted.Reporter)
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
// wait record, live bead state, and optional authority snapshot.
func rpcValidateWaitReceipt(
	env rpcSuspendEnv,
	susp rpcSuspendRecord,
	liveBead Bead,
	snap *waitauthority.StateSnapshot,
	rcpt rpcWaitReceipt,
	now time.Time,
) (rpcVerifiedReceipt, error) {
	if susp.Version != rpcSuspendVersion || !rpcIDRE.MatchString(susp.BeadID) || susp.SessionID == "" || susp.SessionPath == "" || susp.WaitQuestionHash == "" || susp.StopGeneration == "" {
		return rpcVerifiedReceipt{}, errors.New("invalid or incomplete suspend record")
	}
	if liveBead.ID != susp.BeadID {
		return rpcVerifiedReceipt{}, fmt.Errorf("live bead %q does not match suspended bead %q", liveBead.ID, susp.BeadID)
	}
	if liveBead.Status == StatusClosed {
		return rpcVerifiedReceipt{}, fmt.Errorf("bead %s is closed; refusing to wake suspended worker", liveBead.ID)
	}
	if liveBead.Status == StatusBlocked {
		return rpcVerifiedReceipt{}, fmt.Errorf("bead %s is blocked; refusing to wake suspended worker", liveBead.ID)
	}
	if liveBead.Status != StatusInProgress && liveBead.Status != StatusNeedsMe {
		return rpcVerifiedReceipt{}, fmt.Errorf("bead %s has status %s; refusing to wake suspended worker", liveBead.ID, liveBead.Status)
	}
	if rpcParked(susp.BeadID) {
		return rpcVerifiedReceipt{}, errors.New("worker is parked; preserve parking barrier and activate explicitly")
	}
	// Never bypass or drop a pending RUN: command obligation.
	if hasPendingRun(liveBead.Notes) {
		return rpcVerifiedReceipt{}, fmt.Errorf("bead %s still has an unresolved RUN: obligation; refusing resume", liveBead.ID)
	}

	// Verify authority snapshot invariants whenever a snapshot is available.
	if snap != nil {
		if snap.Meta.Barrier != waitauthority.BarrierActive {
			return rpcVerifiedReceipt{}, fmt.Errorf("authority barrier is %s; refusing resume fail-closed", snap.Meta.Barrier)
		}
		if susp.InstallationID != "" && snap.Meta.InstallationID != susp.InstallationID {
			return rpcVerifiedReceipt{}, fmt.Errorf("authority installation_id %q does not match suspended %q", snap.Meta.InstallationID, susp.InstallationID)
		}
		if susp.HistoryLineage != "" && snap.Meta.HistoryLineage != susp.HistoryLineage {
			return rpcVerifiedReceipt{}, fmt.Errorf("authority history_lineage %q does not match suspended %q", snap.Meta.HistoryLineage, susp.HistoryLineage)
		}
		if susp.Epoch > 0 && snap.Meta.Epoch != susp.Epoch {
			return rpcVerifiedReceipt{}, fmt.Errorf("authority epoch %d does not match suspended epoch %d", snap.Meta.Epoch, susp.Epoch)
		}
		if br, ok := snap.Beads[susp.BeadID]; ok {
			if !waitauthority.IsActiveStatus(br.Status) {
				return rpcVerifiedReceipt{}, fmt.Errorf("authority bead %s is %s; refusing resume", susp.BeadID, br.Status)
			}
			if susp.BeadIncarnation > 0 && br.Incarnation != susp.BeadIncarnation {
				return rpcVerifiedReceipt{}, fmt.Errorf("authority bead incarnation changed (%d != %d); refusing resume", br.Incarnation, susp.BeadIncarnation)
			}
			if len(br.Holds) > 0 {
				return rpcVerifiedReceipt{}, fmt.Errorf("authority bead %s has active hold(s); refusing resume", susp.BeadID)
			}
		}
		if pending := snap.PendingObligationsForBead(susp.BeadID); len(pending) > 0 {
			return rpcVerifiedReceipt{}, fmt.Errorf("authority bead %s still has pending obligation(s): %s", susp.BeadID, strings.Join(pending, ", "))
		}
		for _, dec := range snap.Decisions {
			if dec.BeadID == susp.BeadID && dec.State == waitauthority.DecisionOpen {
				return rpcVerifiedReceipt{}, fmt.Errorf("intervening open decision %s@%d exists on %s; refusing resume", dec.DecisionID, dec.Rev, susp.BeadID)
			}
		}
		for _, oid := range susp.ObligationIDs {
			obl, ok := snap.Obligations[oid]
			if !ok {
				return rpcVerifiedReceipt{}, fmt.Errorf("suspended obligation %s missing from authority snapshot", oid)
			}
			if err := rpcValidateObligationResolution(susp, obl); err != nil {
				return rpcVerifiedReceipt{}, err
			}
		}
	}

	// Detect any newer unanswered question on the bead that supersedes this wait.
	if liveQ, ok := parseTappableNeedsMeQuestion(liveBead.Notes); ok {
		if susp.DecisionID == "" {
			return rpcVerifiedReceipt{}, fmt.Errorf("bead %s still has an unanswered question [%s]; refusing resume", liveBead.ID, liveQ.Hash)
		}
		if liveQ.Hash != susp.QuestionHash {
			return rpcVerifiedReceipt{}, fmt.Errorf("bead %s has newer unanswered question [%s] superseding [%s]", liveBead.ID, liveQ.Hash, susp.QuestionHash)
		}
	}

	// Branch A: V2-Auth decision wait strictly requires an authoritative ReceiptRecord.
	if susp.DecisionID != "" {
		if rcpt.AuthorityReceipt == nil {
			return rpcVerifiedReceipt{}, fmt.Errorf("V2-Auth decision wait %s@%d requires an authoritative receipt record (legacy prose receipts refused)", susp.DecisionID, susp.DecisionRev)
		}
		verified, err := rpcValidateV2AuthReceipt(susp, snap, rcpt.AuthorityReceipt, now)
		if err != nil {
			return rpcVerifiedReceipt{}, err
		}
		// If the wait also tracked obligations without an attached snapshot,
		// require a live snapshot for multi-obligation waits and exact match for single-obligation waits.
		if snap == nil && len(susp.ObligationIDs) > 0 {
			if len(susp.ObligationIDs) > 1 {
				return rpcVerifiedReceipt{}, fmt.Errorf("multi-obligation wait (%d obligations) requires a live authority snapshot to verify all obligations are resolved", len(susp.ObligationIDs))
			}
			if rcpt.AuthorityObligation == nil || rcpt.AuthorityObligation.ObligationID != susp.ObligationIDs[0] {
				return rpcVerifiedReceipt{}, errors.New("suspended obligation resolution required alongside decision receipt")
			}
			if err := rpcValidateObligationResolution(susp, rcpt.AuthorityObligation); err != nil {
				return rpcVerifiedReceipt{}, err
			}
		}
		if snap != nil && rcpt.AuthorityObligation != nil {
			if !slices.Contains(susp.ObligationIDs, rcpt.AuthorityObligation.ObligationID) {
				return rpcVerifiedReceipt{}, fmt.Errorf("obligation receipt %q is not bound to suspended wait", rcpt.AuthorityObligation.ObligationID)
			}
			if !rpcObligationMatchesSnapshot(snap.Obligations[rcpt.AuthorityObligation.ObligationID], rcpt.AuthorityObligation) {
				return rpcVerifiedReceipt{}, fmt.Errorf("obligation receipt %s does not match authoritative snapshot record", rcpt.AuthorityObligation.ObligationID)
			}
		}
		verified.Source = rcpt.Source
		verified.File = rcpt.File
		return verified, nil
	}

	// Branch B: RUN: command obligation wait (without a V2 decision).
	if susp.WaitKind == rpcWaitKindRunCommand {
		// If a structured question was also paired with RUN:, require a verified
		// operator/valid answer recorded after the wait as well (never bypass paired gates).
		if susp.QuestionHash != "" {
			if !rpcNotesHaveValidPairedAnswer(env.Cfg, liveBead.Notes, susp.QuestionHash, susp.WaitNoteLineCount, susp.HumanOnly || susp.Critical || susp.ClassN > maxStanding || susp.ClassN < 0) {
				return rpcVerifiedReceipt{}, fmt.Errorf("paired question [%s] on %s lacks a verified answer", susp.QuestionHash, liveBead.ID)
			}
		}
		if len(susp.ObligationIDs) > 0 {
			var resolved []*waitauthority.ObligationRecord
			if snap != nil {
				if rcpt.AuthorityObligation != nil {
					if !slices.Contains(susp.ObligationIDs, rcpt.AuthorityObligation.ObligationID) {
						return rpcVerifiedReceipt{}, fmt.Errorf("obligation receipt %q is not bound to suspended wait", rcpt.AuthorityObligation.ObligationID)
					}
					if !rpcObligationMatchesSnapshot(snap.Obligations[rcpt.AuthorityObligation.ObligationID], rcpt.AuthorityObligation) {
						return rpcVerifiedReceipt{}, fmt.Errorf("obligation receipt %s does not match authoritative snapshot record", rcpt.AuthorityObligation.ObligationID)
					}
				}
				for _, oid := range susp.ObligationIDs {
					resolved = append(resolved, snap.Obligations[oid])
				}
			} else {
				if len(susp.ObligationIDs) > 1 {
					return rpcVerifiedReceipt{}, fmt.Errorf("multi-obligation wait (%d obligations) requires a live authority snapshot to verify all obligations are resolved", len(susp.ObligationIDs))
				}
				if rcpt.AuthorityObligation == nil {
					return rpcVerifiedReceipt{}, errors.New("V2-Auth obligation wait requires resolved obligation record")
				}
				if rcpt.AuthorityObligation.ObligationID != susp.ObligationIDs[0] {
					return rpcVerifiedReceipt{}, fmt.Errorf("obligation receipt %q does not match suspended obligation(s)", rcpt.AuthorityObligation.ObligationID)
				}
				if err := rpcValidateObligationResolution(susp, rcpt.AuthorityObligation); err != nil {
					return rpcVerifiedReceipt{}, err
				}
				resolved = append(resolved, rcpt.AuthorityObligation)
			}
			var idParts []string
			var hashBuf strings.Builder
			var prompt strings.Builder
			prompt.WriteString("[quartermaster: wait receipt resumed saved session]\n")
			for _, obl := range resolved {
				idParts = append(idParts, fmt.Sprintf("%s@%d", obl.ObligationID, obl.Version))
				fmt.Fprintf(&hashBuf, "obl|%s|%d|%s|%s|%s\n", obl.ObligationID, obl.Version, obl.CommandDigest, obl.ReportedOutcomeDigest, obl.Reporter.Name)
				fmt.Fprintf(&prompt, "Obligation: %s@%d (kind: %s, state: resolved)\nCommand-Digest: %s\nOutcome-Digest: %s\nReporter: %s [%s/%s]\n",
					obl.ObligationID, obl.Version, obl.Kind, obl.CommandDigest, obl.ReportedOutcomeDigest,
					obl.Reporter.Name, obl.Reporter.Attestation.Level, obl.Reporter.Attestation.Via)
			}
			prompt.WriteString("Your saved session was resumed from a needs_me wait boundary without replaying prior turns. Inspect your bead and workspace state and continue with this verified obligation resolution.")
			receiptID := strings.Join(idParts, ",")
			rcptHash := fmt.Sprintf("%x", sha256.Sum256([]byte(hashBuf.String())))
			return rpcVerifiedReceipt{
				ReceiptID:   receiptID,
				ReceiptHash: rcptHash,
				RequestID:   rpcWakeRequestID(susp.BeadID, susp.StopGeneration, susp.WaitQuestionHash, receiptID),
				PromptText:  prompt.String(),
				Source:      rcpt.Source,
				File:        rcpt.File,
			}, nil
		}

		// Legacy Beads-only RUN: wait requires in_progress + RAN: recorded after this wait.
		if liveBead.Status != StatusInProgress {
			return rpcVerifiedReceipt{}, fmt.Errorf("legacy RUN: wait requires bead %s to be in_progress, got %s", liveBead.ID, liveBead.Status)
		}
		ranLine, ok := rpcFindMatchingRanLine(liveBead.Notes, susp.RunCommand, susp.WaitNoteLineCount)
		if !ok {
			return rpcVerifiedReceipt{}, fmt.Errorf("bead %s has no RAN: completion note after wait for RUN: %q", liveBead.ID, susp.RunCommand)
		}
		if rcpt.RanLine != "" && strings.TrimSpace(rcpt.RanLine) != ranLine {
			return rpcVerifiedReceipt{}, fmt.Errorf("receipt RAN: line does not match bead note")
		}
		rcptHash := fmt.Sprintf("%x", sha256.Sum256([]byte("ran|"+susp.BeadID+"|"+susp.StopGeneration+"|"+susp.WaitQuestionHash+"|"+ranLine)))
		receiptID := "ran-" + rcptHash[:16]
		prompt := fmt.Sprintf("[quartermaster: wait receipt resumed saved session]\nWait-Hash: %s\nCommand: %s\nReceipt: %s\nYour saved session was resumed from a needs_me wait boundary without replaying prior turns. Inspect your bead and workspace state and continue with this recorded command result.",
			susp.WaitQuestionHash, susp.RunCommand, ranLine)
		return rpcVerifiedReceipt{
			ReceiptID:   receiptID,
			ReceiptHash: rcptHash,
			RequestID:   rpcWakeRequestID(susp.BeadID, susp.StopGeneration, susp.WaitQuestionHash, receiptID),
			PromptText:  prompt,
			Source:      rcpt.Source,
			File:        rcpt.File,
		}, nil
	}

	// Branch C: Legacy non-V2 question wait. Never accept an unbound V2-Auth
	// ReceiptRecord for a wait that was not bound to an authority decision.
	if rcpt.AuthorityReceipt != nil {
		return rpcVerifiedReceipt{}, errors.New("legacy non-V2 wait cannot be satisfied by an unbound authority receipt record")
	}

	if liveBead.Status != StatusInProgress {
		return rpcVerifiedReceipt{}, fmt.Errorf("legacy question wait requires bead %s to be in_progress, got %s", liveBead.ID, liveBead.Status)
	}
	if rcpt.BeadID != "" && rcpt.BeadID != susp.BeadID {
		return rpcVerifiedReceipt{}, fmt.Errorf("receipt bead %q does not match suspended bead %q", rcpt.BeadID, susp.BeadID)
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
	// Corroborate against the live answer line recorded on liveBead.Notes strictly
	// after this wait boundary so stale/spoofed inbox or journal files cannot
	// override live bead state or bypass CRITICAL: / operator gates.
	corroboratedLine, ok := rpcFindLegacyAnswerLineAfterWait(liveBead.Notes, susp.WaitQuestionHash, susp.WaitNoteLineCount)
	if !ok {
		return rpcVerifiedReceipt{}, fmt.Errorf("live bead %s has no NEEDS_ME ANSWERED: note matching [%s] recorded after wait", liveBead.ID, susp.WaitQuestionHash)
	}
	if corroboratedLine != answerText {
		return rpcVerifiedReceipt{}, fmt.Errorf("answer receipt does not match live bead answer recorded after wait [%s]", susp.WaitQuestionHash)
	}
	requireHuman := susp.HumanOnly || susp.Critical || susp.ClassN > maxStanding || susp.ClassN < 0 ||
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

	rcptHash := fmt.Sprintf("%x", sha256.Sum256([]byte("legacy|"+susp.BeadID+"|"+susp.StopGeneration+"|"+susp.WaitQuestionHash+"|"+answerText)))
	receiptID := strings.TrimSpace(rcpt.ReceiptID)
	if receiptID == "" {
		receiptID = "ans-" + rcptHash[:16]
	}
	prompt := fmt.Sprintf("[quartermaster: wait receipt resumed saved session]\nWait-Hash: %s\nReceipt: %s\nYour saved session was resumed from a needs_me wait boundary without replaying prior turns. Inspect your bead and workspace state and continue with this recorded answer.",
		susp.WaitQuestionHash, answerText)
	return rpcVerifiedReceipt{
		ReceiptID:   receiptID,
		ReceiptHash: rcptHash,
		RequestID:   rpcWakeRequestID(susp.BeadID, susp.StopGeneration, susp.WaitQuestionHash, receiptID),
		PromptText:  prompt,
		Source:      rcpt.Source,
		File:        rcpt.File,
	}, nil
}

// rpcParseInboxReceiptBytes parses a receipt file dropped into inbox/receipts/.
// It supports rpcInboxReceiptEnvelope, raw waitauthority.ReceiptRecord, raw
// waitauthority.ObligationRecord, and qmpEvent (decision.answered).
func rpcParseInboxReceiptBytes(file string, raw []byte) (rpcWaitReceipt, bool) {
	var env rpcInboxReceiptEnvelope
	if json.Unmarshal(raw, &env) == nil && (env.Receipt != nil || env.Obligation != nil || env.AnswerText != "" || env.RanLine != "") {
		switch env.Kind {
		case "", "decision_receipt", "obligation_receipt", qmpEventDecisionAnswered, "needs_me_answered", "run_completed":
		default:
			return rpcWaitReceipt{}, false
		}
		return rpcWaitReceipt{
			Source:              "inbox_receipt",
			File:                file,
			AuthorityReceipt:    env.Receipt,
			AuthorityObligation: env.Obligation,
			BeadID:              env.BeadID,
			WaitQuestionHash:    env.WaitQuestionHash,
			ReceiptID:           env.ReceiptID,
			AnswerText:          env.AnswerText,
			Actor:               env.Actor,
			Via:                 env.Via,
			RanLine:             env.RanLine,
			AcceptedAt:          env.AcceptedAt,
		}, true
	}

	var ar waitauthority.ReceiptRecord
	if json.Unmarshal(raw, &ar) == nil && ar.ReceiptID != "" && ar.DecisionID != "" {
		return rpcWaitReceipt{
			Source:           "inbox_receipt",
			File:             file,
			BeadID:           ar.BeadID,
			AuthorityReceipt: &ar,
		}, true
	}

	var obl waitauthority.ObligationRecord
	if json.Unmarshal(raw, &obl) == nil && obl.ObligationID != "" && obl.BeadID != "" {
		return rpcWaitReceipt{
			Source:              "inbox_receipt",
			File:                file,
			BeadID:              obl.BeadID,
			AuthorityObligation: &obl,
		}, true
	}

	var ev qmpEvent
	if json.Unmarshal(raw, &ev) == nil && ev.Kind == qmpEventDecisionAnswered && len(ev.Data) > 0 {
		if parsed, ok := rpcParseInboxReceiptBytes(file, ev.Data); ok {
			if parsed.BeadID == "" {
				parsed.BeadID = ev.Subject.Bead
			}
			parsed.Source = "inbox_event"
			return parsed, true
		}
	}

	return rpcWaitReceipt{}, false
}

func rpcReceiptTargetsWait(susp rpcSuspendRecord, cand rpcWaitReceipt) bool {
	if cand.AuthorityReceipt != nil {
		return cand.AuthorityReceipt.BeadID == susp.BeadID || (susp.DecisionID != "" && cand.AuthorityReceipt.DecisionID == susp.DecisionID)
	}
	if cand.AuthorityObligation != nil {
		return cand.AuthorityObligation.BeadID == susp.BeadID || slices.Contains(susp.ObligationIDs, cand.AuthorityObligation.ObligationID)
	}
	if cand.BeadID != "" && cand.BeadID != susp.BeadID {
		return false
	}
	return cand.BeadID == susp.BeadID || (cand.WaitQuestionHash != "" && cand.WaitQuestionHash == susp.WaitQuestionHash)
}

// rpcFindMatchingReceipt scans authoritative snapshot, inbox/receipts/,
// decision.answered event-log entries, and (for non-V2 waits only) journal and
// bead notes to find a verified answered receipt matching susp.
func rpcFindMatchingReceipt(
	env rpcSuspendEnv,
	susp rpcSuspendRecord,
	liveBead Bead,
	snap *waitauthority.StateSnapshot,
	now time.Time,
) (rpcWaitReceipt, rpcVerifiedReceipt, bool, error) {
	var candidates []rpcWaitReceipt

	// 1. Authoritative snapshot (highest precedence).
	if snap != nil {
		if susp.DecisionID != "" {
			if dec, ok := snap.Decisions[waitauthority.DecisionKey(susp.DecisionID, susp.DecisionRev)]; ok && dec.ReceiptID != "" {
				if ar, ok := snap.Receipts[dec.ReceiptID]; ok {
					arCopy := *ar
					candidates = append(candidates, rpcWaitReceipt{
						Source:           "authority_snapshot",
						BeadID:           arCopy.BeadID,
						AuthorityReceipt: &arCopy,
					})
				}
			}
		} else if susp.WaitKind == rpcWaitKindRunCommand && len(susp.ObligationIDs) > 0 {
			if obl, ok := snap.Obligations[susp.ObligationIDs[0]]; ok {
				oblCopy := *obl
				candidates = append(candidates, rpcWaitReceipt{
					Source:              "authority_snapshot",
					BeadID:              oblCopy.BeadID,
					AuthorityObligation: &oblCopy,
				})
			}
		}
	}

	// 2. Typed inbox receipt drop directory (inbox/receipts/*.json).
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

	// 3. Sequenced event log decision.answered events carrying receipt payloads.
	if env.ReadDecisionEvents != nil {
		if evs, err := env.ReadDecisionEvents(susp.BeadID); err == nil {
			for _, ev := range slices.Backward(evs) {
				if ev.Kind != qmpEventDecisionAnswered || len(ev.Data) == 0 {
					continue
				}
				if cand, ok := rpcParseInboxReceiptBytes("", ev.Data); ok {
					cand.Source = "event_log"
					if cand.BeadID == "" {
						cand.BeadID = ev.Subject.Bead
					}
					if rpcReceiptTargetsWait(susp, cand) {
						candidates = append(candidates, cand)
					}
				}
			}
		}
	}

	// 4. Legacy bead notes and post-suspension journalNeedsMe (ONLY for non-V2 waits).
	if susp.DecisionID == "" {
		if susp.WaitKind == rpcWaitKindRunCommand && len(susp.ObligationIDs) == 0 {
			if ranLine, ok := rpcFindMatchingRanLine(liveBead.Notes, susp.RunCommand, susp.WaitNoteLineCount); ok {
				candidates = append(candidates, rpcWaitReceipt{
					Source:           "bead_note",
					BeadID:           susp.BeadID,
					WaitQuestionHash: susp.WaitQuestionHash,
					RanLine:          ranLine,
				})
			}
		} else if susp.WaitKind != rpcWaitKindRunCommand {
			// Scan live bead notes recorded strictly after this wait first, then post-suspension journal entries.
			if ansLine, ok := rpcFindLegacyAnswerLineAfterWait(liveBead.Notes, susp.WaitQuestionHash, susp.WaitNoteLineCount); ok {
				candidates = append(candidates, rpcWaitReceipt{
					Source:     "bead_note",
					BeadID:     susp.BeadID,
					AnswerText: ansLine,
				})
			} else {
				lines := noteLines(liveBead.Notes)
				start := min(susp.WaitNoteLineCount, len(lines))
				for i := len(lines) - 1; i >= start; i-- {
					if strings.HasPrefix(lines[i], "NEEDS_ME ANSWERED:") {
						candidates = append(candidates, rpcWaitReceipt{
							Source:     "bead_note",
							BeadID:     susp.BeadID,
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
						if r.Kind == journalNeedsMe && r.Bead == susp.BeadID && strings.HasPrefix(strings.TrimSpace(r.Text), "NEEDS_ME ANSWERED:") {
							candidates = append(candidates, rpcWaitReceipt{
								Source:     "journal",
								BeadID:     r.Bead,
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
		verified, err := rpcValidateWaitReceipt(env, susp, liveBead, snap, cand, now)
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
// for this bead) into inbox/receipts/done/ without touching unrelated files.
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
		switch {
		case cand.AuthorityReceipt != nil:
			matched = cand.AuthorityReceipt.BeadID == susp.BeadID && cand.AuthorityReceipt.ReceiptID == verified.ReceiptID
		case cand.AuthorityObligation != nil:
			wantToken := fmt.Sprintf("%s@%d", cand.AuthorityObligation.ObligationID, cand.AuthorityObligation.Version)
			matched = cand.AuthorityObligation.BeadID == susp.BeadID && slices.Contains(strings.Split(verified.ReceiptID, ","), wantToken)
		case cand.BeadID == susp.BeadID && cand.ReceiptID != "":
			matched = cand.ReceiptID == verified.ReceiptID
		}
		if matched {
			_ = rpcArchiveInboxReceipt(dir, e.Name())
		}
	}
}

// rpcWakeWithReceipt validates rcpt against the suspended wait boundary, wakes
// the exact saved pi-rpc session, and delivers the receipt context once with
// deterministic request-id deduplication.
//
// Returns (record, woke, err). When the exact receipt was already delivered and
// recorded as resumed, it returns (record, false, nil) with zero duplicate
// delivery.
func rpcWakeWithReceipt(env rpcSuspendEnv, id string, rcpt rpcWaitReceipt) (*rpcSuspendRecord, bool, error) {
	if !rpcIDRE.MatchString(id) {
		return nil, false, errors.New("invalid bead id")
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

	liveBead, err := env.showBead(id)
	if err != nil {
		return nil, false, err
	}
	snap := env.authoritySnap()
	now := env.now().UTC()

	verified, err := rpcValidateWaitReceipt(env, susp, liveBead, snap, rcpt, now)
	if err != nil {
		return nil, false, err
	}
	return rpcExecuteWakeLocked(env, id, susp, verified)
}

// rpcWakeFromInbox scans the authoritative snapshot, inbox/receipts/, event
// log, and (for legacy waits) journal/bead notes for a matching answered
// receipt and wakes the suspended pi-rpc worker once.
func rpcWakeFromInbox(env rpcSuspendEnv, id string) (*rpcSuspendRecord, bool, error) {
	if !rpcIDRE.MatchString(id) {
		return nil, false, errors.New("invalid bead id")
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

	liveBead, err := env.showBead(id)
	if err != nil {
		return nil, false, err
	}
	snap := env.authoritySnap()
	now := env.now().UTC()

	_, verified, found, rejectErr := rpcFindMatchingReceipt(env, susp, liveBead, snap, now)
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
		if saved.Bead != id || saved.Phase != "stopped" || saved.ChildPID != 0 || !saved.GracefulStopRequested ||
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

// rpcSuspendEligible hibernates all live, idle pi-rpc workers whose beads are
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
		b, err := env.showBead(id)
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
// matching answered receipt available in the authority snapshot, inbox
// receipts, event log, or (for legacy waits) journal/bead notes.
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
		liveBead, err := env.showBead(id)
		if err != nil {
			errs[id] = err
			continue
		}
		snap := env.authoritySnap()
		_, _, found, rejectErr := rpcFindMatchingReceipt(env, susp, liveBead, snap, env.now().UTC())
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
