package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

type suspendAuthorityHarness struct {
	engine       *waitauthority.Engine
	store        *waitauthority.MemoryStore
	witness      *waitauthority.InMemoryWitness
	clock        *waitauthority.FixedClock
	choicePriv   ed25519.PrivateKey
	cmdPriv      ed25519.PrivateKey
	installID    string
	choiceChanID string
	cmdChanID    string
}

func newSuspendAuthorityHarness(t *testing.T, now time.Time, beadID string) *suspendAuthorityHarness {
	t.Helper()
	choicePub, choicePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cmdPub, cmdPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	installID := "inst-suspend-00000001"
	choiceChan := "op-choice-key-1"
	cmdChan := "op-cmd-key-1"
	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID: installID,
		HistoryLineage: installID,
		Epoch:          1,
		Mode:           waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:     waitauthority.ProtocolVersion,
		FenceTerm:      1,
		CommitPos:      1,
		Barrier:        waitauthority.BarrierActive,
	})
	snap.Beads[beadID] = &waitauthority.BeadRecord{
		BeadID:      beadID,
		Kind:        waitauthority.BeadKindTask,
		Incarnation: 1,
		Status:      waitauthority.BeadStatusNeedsMe,
	}
	store := waitauthority.NewMemoryStore(snap)
	witness, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatal(err)
	}
	clock := waitauthority.NewFixedClock(now)
	custody := waitauthority.CustodyConfig{
		MechanismAConfigured: true,
		MechanismAKeys: map[string]waitauthority.PinnedOperatorKey{
			choiceChan: {
				OperatorChannelID: choiceChan,
				Algorithm:         "ed25519",
				Scope:             waitauthority.ScopeHumanChoice,
				PublicKey:         choicePub,
			},
			cmdChan: {
				OperatorChannelID: cmdChan,
				Algorithm:         "ed25519",
				Scope:             waitauthority.ScopeHumanCommandReport,
				PublicKey:         cmdPub,
			},
		},
	}
	eng, err := waitauthority.NewEngine(waitauthority.EngineConfig{Custody: custody}, store, witness, clock)
	if err != nil {
		t.Fatal(err)
	}
	return &suspendAuthorityHarness{
		engine:       eng,
		store:        store,
		witness:      witness,
		clock:        clock,
		choicePriv:   choicePriv,
		cmdPriv:      cmdPriv,
		installID:    installID,
		choiceChanID: choiceChan,
		cmdChanID:    cmdChan,
	}
}

func (h *suspendAuthorityHarness) now() time.Time {
	t, _ := h.clock.Now()
	return t
}

func (h *suspendAuthorityHarness) operatorIngress(channelID string) waitauthority.IngressContext {
	return waitauthority.IngressContext{
		Authenticated:              true,
		PrincipalID:                "operator",
		LookupEntitled:             true,
		OperatorDiagnosticEntitled: true,
		HasRichReadGrant:           true,
		IngressMechanism:           waitauthority.MechOperatorSigner,
		OperatorChannelID:          channelID,
	}
}

func (h *suspendAuthorityHarness) publishDecision(t *testing.T, beadID, decID string, rev int, authDigest string, humanOnly, critical bool, class int, useTTL *int64) *waitauthority.DecisionRecord {
	t.Helper()
	dec, perr := h.engine.PublishDecision(context.Background(), waitauthority.PublishDecisionRequest{
		FenceTerm:       1,
		Ingress:         h.operatorIngress(h.choiceChanID),
		DecisionID:      decID,
		Rev:             rev,
		BeadID:          beadID,
		TargetRef:       "run-a-00112233445566778899aabbccddeeff",
		AuthDigest:      authDigest,
		AllowedTextMode: "comment_only",
		HumanOnly:       humanOnly,
		Critical:        critical,
		Class:           class,
		UseTTLSeconds:   useTTL,
	})
	if perr != nil {
		t.Fatalf("PublishDecision(%s@%d): %v", decID, rev, perr)
	}
	return dec
}

func (h *suspendAuthorityHarness) answerDecisionAsOperator(t *testing.T, dec *waitauthority.DecisionRecord, choiceTag, optionID string, comment *string) *waitauthority.ReceiptRecord {
	t.Helper()
	ingress := h.operatorIngress(h.choiceChanID)
	optPtr := &optionID
	commentPresent := comment != nil && strings.TrimSpace(*comment) != ""
	var commentDigest *string
	if commentPresent {
		d := waitauthority.SHA256Digest([]byte(*comment))
		commentDigest = &d
	}
	chg, perr := h.engine.IssueChallenge(context.Background(), waitauthority.IssueChallengeRequest{
		FenceTerm:            1,
		Ingress:              ingress,
		Scope:                waitauthority.ScopeHumanChoice,
		DecisionID:           dec.DecisionID,
		Rev:                  dec.Rev,
		Disposition:          "answer",
		ChoiceTag:            choiceTag,
		OptionIDOrTextDigest: optPtr,
		CommentPresent:       commentPresent,
		CommentText:          comment,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge(%s@%d): %v", dec.DecisionID, dec.Rev, perr)
	}
	preimage, perr := (waitauthority.HumanChoiceSigningInput{
		AuthDigest:           dec.AuthDigest,
		BeadID:               dec.BeadID,
		BeadIncarnation:      int64(dec.BeadIncarnation),
		ChallengeID:          chg.ChallengeID,
		ChoiceTag:            choiceTag,
		CommentDigest:        commentDigest,
		CommentPresent:       commentPresent,
		ConfirmNonce:         chg.Nonce,
		DecisionID:           dec.DecisionID,
		Disposition:          "answer",
		ExpiresAt:            chg.ExpiresAt.UTC().Format(time.RFC3339),
		HistoryLineage:       h.installID,
		InstallationID:       h.installID,
		IssuedAt:             chg.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID:    h.choiceChanID,
		OptionIDOrTextDigest: optPtr,
		Rev:                  int64(dec.Rev),
		TargetRef:            dec.TargetRef,
	}).ValidateAndBuildPreimage()
	if perr != nil {
		t.Fatalf("ValidateAndBuildPreimage: %v", perr)
	}
	sig := ed25519.Sign(h.choicePriv, preimage)
	resp, perr := h.engine.CommitHumanChoice(context.Background(), waitauthority.CommitHumanChoiceRequest{
		FenceTerm:      1,
		Ingress:        ingress,
		DecisionID:     dec.DecisionID,
		Rev:            dec.Rev,
		ChallengeID:    chg.ChallengeID,
		ConfirmNonce:   chg.Nonce,
		Disposition:    "answer",
		ChoiceTag:      choiceTag,
		OptionID:       optPtr,
		CommentPresent: commentPresent,
		CommentText:    comment,
		OperatorProof: &waitauthority.OperatorProof{
			OperatorChannelID: h.choiceChanID,
			Algorithm:         "ed25519",
			Signature:         sig,
		},
	})
	if perr != nil {
		t.Fatalf("CommitHumanChoice(%s@%d): %v", dec.DecisionID, dec.Rev, perr)
	}
	return resp.Receipt
}

func (h *suspendAuthorityHarness) registerAndResolveObligation(t *testing.T, beadID, oblID, cmdDigest, outcomeDigest string, resolve bool) *waitauthority.ObligationRecord {
	t.Helper()
	obl, perr := h.engine.RegisterObligation(context.Background(), waitauthority.RegisterObligationRequest{
		FenceTerm:     1,
		Ingress:       h.operatorIngress(h.cmdChanID),
		ObligationID:  oblID,
		BeadID:        beadID,
		Issuer:        "worker",
		TargetRef:     "run-a-00112233445566778899aabbccddeeff",
		CommandDigest: cmdDigest,
	})
	if perr != nil {
		t.Fatalf("RegisterObligation: %v", perr)
	}
	if !resolve {
		return obl
	}
	ingress := h.operatorIngress(h.cmdChanID)
	reportedAt := h.now().UTC()
	chg, perr := h.engine.IssueChallenge(context.Background(), waitauthority.IssueChallengeRequest{
		FenceTerm:             1,
		Ingress:               ingress,
		Scope:                 waitauthority.ScopeHumanCommandReport,
		ObligationID:          obl.ObligationID,
		ObligationVersion:     obl.Version,
		CommandDisposition:    "resolved",
		ReportedOutcomeDigest: outcomeDigest,
		HumanReportedAt:       &reportedAt,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge(command_report): %v", perr)
	}
	preimage, perr := (waitauthority.HumanCommandReportSigningInput{
		BeadID:                obl.BeadID,
		BeadIncarnation:       int64(obl.BeadIncarnation),
		ChallengeID:           chg.ChallengeID,
		CommandDigest:         obl.CommandDigest,
		ConfirmNonce:          chg.Nonce,
		Disposition:           "resolved",
		ExpiresAt:             chg.ExpiresAt.UTC().Format(time.RFC3339),
		HistoryLineage:        h.installID,
		HumanReportedAt:       reportedAt.Format(time.RFC3339),
		InstallationID:        h.installID,
		IssuedAt:              chg.IssuedAt.UTC().Format(time.RFC3339),
		ObligationID:          obl.ObligationID,
		ObligationVersion:     int64(obl.Version),
		OperatorChannelID:     h.cmdChanID,
		ReportedOutcomeDigest: outcomeDigest,
	}).ValidateAndBuildPreimage()
	if perr != nil {
		t.Fatalf("HumanCommandReportSigningInput: %v", perr)
	}
	sig := ed25519.Sign(h.cmdPriv, preimage)
	resp, perr := h.engine.CommitCommandReport(context.Background(), waitauthority.CommitCommandReportRequest{
		FenceTerm:             1,
		Ingress:               ingress,
		ObligationID:          obl.ObligationID,
		ChallengeID:           chg.ChallengeID,
		ConfirmNonce:          chg.Nonce,
		Disposition:           "resolved",
		ReportedOutcomeDigest: outcomeDigest,
		HumanReportedAt:       reportedAt,
		OperatorProof: &waitauthority.OperatorProof{
			OperatorChannelID: h.cmdChanID,
			Algorithm:         "ed25519",
			Signature:         sig,
		},
	})
	if perr != nil {
		t.Fatalf("CommitCommandReport: %v", perr)
	}
	return resp.Obligation
}

func countRPCEvents(t *testing.T, id string) (prompts, starts, settled int) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(rpcDir(id), "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var rec rpcRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		switch rec.Type {
		case "response":
			if rec.Command == "prompt" && rec.Success {
				prompts++
			}
		case "agent_start":
			starts++
		case "agent_settled":
			settled++
		}
	}
	return prompts, starts, settled
}

func TestRPCSuspendAndResumeWithV2AuthReceipt(t *testing.T) {
	launch := fixtureSupervisor(t)
	cmd1 := launch()

	baseNow := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	auth := newSuspendAuthorityHarness(t, baseNow, "b-1")
	ttl := int64(3600)
	authDigest := waitauthority.SHA256Digest([]byte("canonical-decision-terms-v1-deploy"))
	dec := auth.publishDecision(t, "b-1", "dec-111122223333", 1, authDigest, true, true, 8, &ttl)

	qNotes := "CRITICAL: Production rollout gate\nQUESTION: Proceed with canary rollout? Recommendation: 1 — verified staging\nOPTIONS:\n1. Roll out canary\n2. Hold rollout\nCLASS: 8 — production change"
	qParsed, ok := parseNeedsMeQuestion(qNotes)
	if !ok {
		t.Fatal("fixture question did not parse")
	}

	var beadMu sync.Mutex
	bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: qNotes}

	var launched []*exec.Cmd
	env := rpcSuspendEnv{
		Cfg: Config{Operator: "alice"},
		Show: func(id string) (Bead, error) {
			beadMu.Lock()
			defer beadMu.Unlock()
			if id != bead.ID {
				return Bead{}, fmt.Errorf("unknown bead %s", id)
			}
			return bead, nil
		},
		Start: func(id string) error {
			if id != "b-1" {
				return fmt.Errorf("unexpected bead %s", id)
			}
			launched = append(launched, launch())
			return nil
		},
		Now:               auth.now,
		Timeout:           5 * time.Second,
		AuthoritySnapshot: func() *waitauthority.StateSnapshot { return auth.store.Snapshot() },
	}

	beforeStatus, err := rpcClient("b-1", rpcRequest{Op: "status"})
	if err != nil {
		t.Fatal(err)
	}
	origSessionID := beforeStatus.Status.SessionID
	origSessionFile := beforeStatus.Status.SessionFile
	origPID := beforeStatus.Status.PID

	// Snapshot session & worker files to prove zero mutation across suspend.
	origSessionBytes, err := os.ReadFile(origSessionFile)
	if err != nil {
		t.Fatal(err)
	}
	origWorkerBytes, err := os.ReadFile(filepath.Join(rpcDir("b-1"), "worker.json"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Hibernate worker at needs_me wait boundary.
	rec, err := rpcSuspend(env, "b-1")
	if err != nil {
		t.Fatalf("rpcSuspend failed: %v", err)
	}
	if err := cmd1.Wait(); err != nil {
		t.Fatalf("supervisor exit after suspend: %v", err)
	}

	// Verify hibernation metadata JSON fields cleanly persisted with 0600 perms.
	fi, err := os.Stat(rpcSuspendPath("b-1"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatalf("suspend.json perms = %o, want 0600", fi.Mode().Perm())
	}
	rawSuspend, err := os.ReadFile(rpcSuspendPath("b-1"))
	if err != nil {
		t.Fatal(err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawSuspend, &rawMap); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"session_path", "bead_id", "wait_question_hash", "suspended_at"} {
		if _, exists := rawMap[key]; !exists {
			t.Fatalf("suspend.json missing required key %q: %s", key, rawSuspend)
		}
	}
	if rec.State != rpcSuspendStateSuspended || rec.BeadID != "b-1" || rec.SessionID != origSessionID ||
		rec.SessionPath != origSessionFile || rec.WaitQuestionHash != authDigest || !rec.SuspendedAt.Equal(baseNow) ||
		rec.DecisionID != dec.DecisionID || rec.DecisionRev != dec.Rev || rec.QuestionHash != qParsed.Hash ||
		!rec.Critical || !rec.HumanOnly || rec.ClassN != 8 {
		t.Fatalf("unexpected suspend record: %+v", rec)
	}

	// Verify process slot & session lease are freed.
	if !rpcLeaseFree("b-1") {
		t.Fatal("session lease still held after hibernation")
	}
	if _, err := rpcClient("b-1", rpcRequest{Op: "status"}); err == nil {
		t.Fatal("supervisor socket still reachable after hibernation")
	}

	// Verify rpc status CLI reports suspended (not disconnected/error).
	var statusBuf bytes.Buffer
	if err := rpcCmd(Config{}, []string{"status", "b-1"}, "", &statusBuf); err != nil {
		t.Fatalf("rpc status failed: %v", err)
	}
	var statusReply rpcReply
	if err := json.Unmarshal(statusBuf.Bytes(), &statusReply); err != nil {
		t.Fatal(err)
	}
	if !statusReply.OK || statusReply.Status == nil || statusReply.Status.Phase != "suspended" ||
		statusReply.Status.Error != "" || statusReply.Status.Suspended == nil ||
		statusReply.Status.Suspended.WaitQuestionHash != authDigest ||
		statusReply.Status.Suspended.SessionPath != origSessionFile {
		t.Fatalf("unexpected suspended status reply: %+v", statusReply)
	}

	// Verify session file, worker.json, and bead notes/status were NOT mutated.
	if got, _ := os.ReadFile(origSessionFile); !bytes.Equal(got, origSessionBytes) {
		t.Fatal("session file modified during suspend")
	}
	if got, _ := os.ReadFile(filepath.Join(rpcDir("b-1"), "worker.json")); !bytes.Equal(got, origWorkerBytes) {
		t.Fatal("worker.json modified during suspend")
	}
	if bead.Status != StatusNeedsMe || bead.Notes != qNotes {
		t.Fatal("bead state mutated during suspend")
	}
	if _, err := os.Stat(filepath.Join(stateDir(), "bd.log")); !os.IsNotExist(err) {
		t.Fatal("suspend unexpectedly invoked bd CLI")
	}

	// Idempotent re-suspend while already hibernated succeeds cleanly.
	rec2, err := rpcSuspend(env, "b-1")
	if err != nil || rec2.WaitQuestionHash != rec.WaitQuestionHash {
		t.Fatalf("idempotent rpcSuspend: rec=%+v err=%v", rec2, err)
	}

	// Wake before any receipt arrives MUST fail closed and keep worker stopped.
	if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil {
		t.Fatal("wake succeeded with no answer receipt")
	}
	if !rpcLeaseFree("b-1") {
		t.Fatal("failed wake started supervisor")
	}

	// 2. Operator signs and commits V2-Auth receipt, and drops it into inbox/receipts/.
	auth.clock.Set(baseNow.Add(2 * time.Minute))
	comment := "Proceed with canary in us-east-1"
	receipt := auth.answerDecisionAsOperator(t, dec, "option_with_comment", "opt-1", &comment)
	rcptFile, err := rpcWriteInboxReceipt(env.receiptsDir(), rpcInboxReceiptEnvelope{
		Kind:    "decision_receipt",
		BeadID:  "b-1",
		Receipt: receipt,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wake from inbox: resumes exact saved session and delivers receipt context ONCE.
	resumed, woke, err := rpcWakeFromInbox(env, "b-1")
	if err != nil {
		t.Fatalf("rpcWakeFromInbox failed: %v", err)
	}
	if !woke || resumed.State != rpcSuspendStateResumed || resumed.ReceiptID != receipt.ReceiptID || resumed.ResumeRequestID == "" {
		t.Fatalf("unexpected wake outcome: woke=%v rec=%+v", woke, resumed)
	}
	// Verify inbox receipt file was archived cleanly to inbox/receipts/done/.
	if _, err := os.Stat(filepath.Join(env.receiptsDir(), "done", rcptFile)); err != nil {
		t.Fatalf("inbox receipt not archived: %v", err)
	}

	afterStatus, err := rpcClient("b-1", rpcRequest{Op: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if afterStatus.Status.SessionID != origSessionID || afterStatus.Status.SessionFile != origSessionFile {
		t.Fatalf("resumed different session: got (%s, %s), want (%s, %s)", afterStatus.Status.SessionID, afterStatus.Status.SessionFile, origSessionID, origSessionFile)
	}
	if afterStatus.Status.PID == origPID {
		t.Fatal("supervisor PID did not change across suspend/resume")
	}
	waitRPC(t, func() bool {
		_, _, settled := countRPCEvents(t, "b-1")
		return settled == 1
	})
	prompts, starts, settled := countRPCEvents(t, "b-1")
	if prompts != 1 || starts != 1 || settled != 1 {
		t.Fatalf("expected exactly 1 prompt/start/settled, got prompts=%d starts=%d settled=%d", prompts, starts, settled)
	}

	// 3. Re-delivering the exact same receipt MUST be a zero-duplicate no-op.
	resumedAgain, wokeAgain, err := rpcWakeWithReceipt(env, "b-1", rpcWaitReceipt{
		Source:           "inbox_receipt",
		BeadID:           "b-1",
		AuthorityReceipt: receipt,
	})
	if err != nil {
		t.Fatalf("duplicate wake returned error instead of idempotent no-op: %v", err)
	}
	if wokeAgain || resumedAgain.ResumeRequestID != resumed.ResumeRequestID {
		t.Fatalf("duplicate wake re-triggered delivery: woke=%v rec=%+v", wokeAgain, resumedAgain)
	}
	if _, wokeInboxAgain, err := rpcWakeFromInbox(env, "b-1"); err != nil || wokeInboxAgain {
		t.Fatalf("repeat inbox wake: woke=%v err=%v", wokeInboxAgain, err)
	}
	prompts, starts, settled = countRPCEvents(t, "b-1")
	if prompts != 1 || starts != 1 || settled != 1 {
		t.Fatalf("duplicate delivery occurred: prompts=%d starts=%d settled=%d", prompts, starts, settled)
	}
	if len(launched) != 1 {
		t.Fatalf("expected 1 supervisor relaunch, got %d", len(launched))
	}
}

func TestRPCSuspendPreservesGatesAndRefusesUnreadyWorkers(t *testing.T) {
	t.Run("refuses-non-needs-me-and-empty-wait", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		_ = launch()
		for _, tc := range []struct {
			name string
			bead Bead
		}{
			{"in_progress", Bead{ID: "b-1", Status: StatusInProgress, Notes: "working"}},
			{"open", Bead{ID: "b-1", Status: StatusOpen, Notes: "QUESTION: X?\nOPTIONS:\n1. A\n2. B"}},
			{"closed", Bead{ID: "b-1", Status: StatusClosed, Notes: "done"}},
			{"blocked", Bead{ID: "b-1", Status: StatusBlocked, Notes: "waiting on dep"}},
			{"empty-needs-me", Bead{ID: "b-1", Status: StatusNeedsMe, Notes: ""}},
		} {
			env := rpcSuspendEnv{
				Show:    func(string) (Bead, error) { return tc.bead, nil },
				Timeout: time.Second,
			}
			if _, err := rpcSuspend(env, "b-1"); err == nil {
				t.Fatalf("%s: expected suspend refusal", tc.name)
			}
			if _, ok, _ := rpcLoadSuspend("b-1"); ok {
				t.Fatalf("%s: left unexpected suspend.json", tc.name)
			}
			if rpcLeaseFree("b-1") {
				t.Fatalf("%s: stopped running worker on refusal", tc.name)
			}
		}
	})

	t.Run("refuses-busy-streaming-and-unsettled-receipt", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		_ = launch()
		bead := Bead{
			ID:     "b-1",
			Status: StatusNeedsMe,
			Notes:  "QUESTION: Proceed?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 5 — dev",
		}
		env := rpcSuspendEnv{
			Show:    func(string) (Bead, error) { return bead, nil },
			Timeout: time.Second,
		}
		// Start a held turn -> worker is working, not at rest.
		if _, err := rpcClient("b-1", rpcRequest{Op: "prompt", ID: "busy-turn", Text: "hold"}); err != nil {
			t.Fatal(err)
		}
		if _, err := rpcSuspend(env, "b-1"); err == nil {
			t.Fatal("suspended a working worker")
		}
		if _, ok, _ := rpcLoadSuspend("b-1"); ok {
			t.Fatal("busy refusal left suspend.json")
		}
		// Cancel turn back to idle, then inject an unsettled intent receipt.
		if _, err := rpcClient("b-1", rpcRequest{Op: "cancel"}); err != nil {
			t.Fatal(err)
		}
		waitRPC(t, func() bool {
			r, _ := rpcClient("b-1", rpcRequest{Op: "status"})
			return r.Status != nil && r.Status.Phase == "idle"
		})
		intentPath := filepath.Join(rpcDir("b-1"), "requests", "uncertain.json")
		if err := writeTestJSON(intentPath, rpcReceipt{ID: "uncertain", State: "intent", Hash: "abc"}); err != nil {
			t.Fatal(err)
		}
		if _, err := rpcSuspend(env, "b-1"); err == nil || !strings.Contains(err.Error(), "unsettled") {
			t.Fatalf("expected unsettled receipt refusal, got %v", err)
		}
		_ = os.Remove(intentPath)
	})

	t.Run("refuses-pi-streaming-rolls-back-suspending-intent", func(t *testing.T) {
		t.Setenv("QM_RPC_STATE", `{"isStreaming":true}`)
		launch := fixtureSupervisor(t)
		_ = launch()
		bead := Bead{
			ID:     "b-1",
			Status: StatusNeedsMe,
			Notes:  "QUESTION: Proceed?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 5 — dev",
		}
		env := rpcSuspendEnv{
			Show:    func(string) (Bead, error) { return bead, nil },
			Timeout: time.Second,
		}
		if _, err := rpcSuspend(env, "b-1"); err == nil {
			t.Fatal("suspended while pi reported isStreaming=true")
		}
		if _, ok, _ := rpcLoadSuspend("b-1"); ok {
			t.Fatal("refused graceful stop did not roll back suspending intent")
		}
		if rpcLeaseFree("b-1") {
			t.Fatal("worker stopped after streaming refusal")
		}
	})

	t.Run("preserves-run-critical-question-hash-and-parked-barrier", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		parkBody := []byte(`{"reason":"explicit human activation required"}`)
		if err := os.WriteFile(rpcParkPath("b-1"), parkBody, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := launch()
		notes := "CRITICAL: Production secret rotation\nRUN: aws sso login --profile prod\nQUESTION: Rotate primary key now? Recommendation: 1 — scheduled window\nOPTIONS:\n1. Rotate now\n2. Defer\nCLASS: 8 — production secret"
		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: notes}
		wantQ, ok := parseNeedsMeQuestion(notes)
		if !ok {
			t.Fatal("expected structured question to parse")
		}
		wantAsked := asked(bead)
		env := rpcSuspendEnv{
			Cfg:     Config{Operator: "alice"},
			Show:    func(string) (Bead, error) { return bead, nil },
			Timeout: 5 * time.Second,
		}
		rec, err := rpcSuspend(env, "b-1")
		if err != nil {
			t.Fatalf("rpcSuspend parked+RUN+CRITICAL failed: %v", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if !rec.Critical || !rec.HumanOnly || !rec.PendingRun || rec.RunCommand != "aws sso login --profile prod" ||
			rec.QuestionHash != wantQ.Hash || rec.AskedHash != wantAsked || rec.ClassN != 8 {
			t.Fatalf("did not preserve gate metadata: %+v", rec)
		}
		// Parking marker must remain intact byte-for-byte.
		if got, err := os.ReadFile(rpcParkPath("b-1")); err != nil || !bytes.Equal(got, parkBody) {
			t.Fatalf("parking marker altered or dropped: err=%v got=%q", err, got)
		}
		// Even after RUN: and QUESTION: are answered, parked barrier MUST refuse auto-wake without deleting parked.
		bead.Status = StatusInProgress
		bead.Notes = notes + "\nRAN: aws sso login --profile prod → logged in\nNEEDS_ME ANSWERED: 1 Rotate now [" + wantQ.Hash + "] by alice via tap"
		if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil || !strings.Contains(err.Error(), "parked") {
			t.Fatalf("expected parked barrier refusal, got %v", err)
		}
		if got, err := os.ReadFile(rpcParkPath("b-1")); err != nil || !bytes.Equal(got, parkBody) {
			t.Fatalf("wake attempt modified parking marker: err=%v got=%q", err, got)
		}
		if !rpcLeaseFree("b-1") {
			t.Fatal("parked worker was started during refused wake")
		}
	})
}

func TestRPCWakeV2AuthReceiptSecurityRules(t *testing.T) {
	launch := fixtureSupervisor(t)
	cmd := launch()
	baseNow := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
	auth := newSuspendAuthorityHarness(t, baseNow, "b-1")
	ttl := int64(600)
	authDigest := waitauthority.SHA256Digest([]byte("v2-security-matrix-terms"))
	dec := auth.publishDecision(t, "b-1", "dec-aaaa1111bbbb", 1, authDigest, true, true, 8, &ttl)

	qNotes := "CRITICAL: High-risk action\nQUESTION: Approve action?\nOPTIONS:\n1. Approve\n2. Deny\nCLASS: 8 — production"
	qParsed, _ := parseNeedsMeQuestion(qNotes)
	bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: qNotes}

	env := rpcSuspendEnv{
		Cfg:               Config{Operator: "alice"},
		Show:              func(string) (Bead, error) { return bead, nil },
		Start:             func(string) error { launch(); return nil },
		Now:               auth.now,
		Timeout:           5 * time.Second,
		AuthoritySnapshot: func() *waitauthority.StateSnapshot { return auth.store.Snapshot() },
	}
	susp, err := rpcSuspend(env, "b-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	// Commit real operator receipt so snapshot has an answered decision, then test every security refusal.
	auth.clock.Set(baseNow.Add(1 * time.Minute))
	goodReceipt := auth.answerDecisionAsOperator(t, dec, "option", "opt-1", nil)
	useUntil := *goodReceipt.UseUntil

	strPtr := func(s string) *string { return &s }

	cases := []struct {
		name    string
		setup   func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time)
		wantErr string
	}{
		{
			name: "downgrade-prose-receipt-for-v2-decision",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				b := Bead{ID: "b-1", Status: StatusInProgress, Notes: qNotes + "\nNEEDS_ME ANSWERED: 1 Approve [" + qParsed.Hash + "] by alice via tap"}
				return b, auth.store.Snapshot(), rpcWaitReceipt{
					Source:     "journal",
					BeadID:     "b-1",
					AnswerText: "NEEDS_ME ANSWERED: 1 Approve [" + qParsed.Hash + "] by alice via tap",
				}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "requires an authoritative receipt record",
		},
		{
			name: "wrong-bead-id",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.BeadID = "b-other"
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "does not match suspended bead",
		},
		{
			name: "wrong-bead-incarnation",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.BeadIncarnation = 2
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "bead incarnation",
		},
		{
			name: "wrong-decision-rev-aba-no-aliasing",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.Rev = 2
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "does not match suspended wait",
		},
		{
			name: "wrong-auth-digest",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.AuthDigest = waitauthority.SHA256Digest([]byte("different-terms"))
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "auth_digest",
		},
		{
			name: "supersede-disposition-refused",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.Disposition = "supersede"
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "not an answered wait resolution",
		},
		{
			name: "withdraw-disposition-refused",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.Disposition = "withdraw"
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "not an answered wait resolution",
		},
		{
			name: "expired-at-exact-equality",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: goodReceipt}, useUntil
			},
			wantErr: "expired",
		},
		{
			name: "expired-after-use-until",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: goodReceipt}, useUntil.Add(time.Second)
			},
			wantErr: "expired",
		},
		{
			name: "invalid-choice-tag",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.ChoiceTag = "custom_bypass"
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "unsupported choice_tag",
		},
		{
			name: "option-with-stray-comment",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.CommentPresent = true
				bad.CommentText = strPtr("injected")
				return bead, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "forbids comment",
		},
		{
			name: "agent-dial-auto-refused-on-human-only-critical",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.AuthMode = waitauthority.AuthModeDialAuto
				bad.Chooser = waitauthority.Actor{
					Kind:        "coordinator",
					Name:        "coord",
					Attestation: waitauthority.Attestation{Level: waitauthority.AttestAgent, Via: waitauthority.ViaApplyWait},
				}
				return bead, nil, rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "requires human operator receipt",
		},
		{
			name: "claimed-attestation-refused",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				bad := *goodReceipt
				bad.AuthMode = waitauthority.AuthModeHumanReceipt
				bad.Chooser = waitauthority.Actor{
					Kind:        "human",
					Name:        "alice",
					Attestation: waitauthority.Attestation{Level: waitauthority.AttestClaimed, Via: waitauthority.ViaCLI},
				}
				return bead, nil, rpcWaitReceipt{AuthorityReceipt: &bad}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "untrusted attestation",
		},
		{
			name: "pending-run-on-bead-blocks-even-with-valid-receipt",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				b := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: qNotes + "\nRUN: aws sso login --profile prod"}
				return b, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: goodReceipt}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "unresolved RUN: obligation",
		},
		{
			name: "pending-authority-obligation-blocks-even-with-valid-receipt",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				snap := auth.store.Snapshot()
				snap.Obligations["obl-000011112222"] = &waitauthority.ObligationRecord{
					ObligationID:    "obl-000011112222",
					Version:         1,
					BeadID:          "b-1",
					BeadIncarnation: 1,
					Kind:            "run_command",
					State:           waitauthority.ObligationPending,
					CommandDigest:   waitauthority.SHA256Digest([]byte("aws sso login")),
				}
				return bead, snap, rpcWaitReceipt{AuthorityReceipt: goodReceipt}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "pending obligation",
		},
		{
			name: "intervening-open-decision-blocks-resume",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				snap := auth.store.Snapshot()
				snap.Decisions[waitauthority.DecisionKey("dec-999988887777", 1)] = &waitauthority.DecisionRecord{
					DecisionID:      "dec-999988887777",
					Rev:             1,
					BeadID:          "b-1",
					BeadIncarnation: 1,
					State:           waitauthority.DecisionOpen,
					AuthDigest:      waitauthority.SHA256Digest([]byte("new-open-wait")),
				}
				return bead, snap, rpcWaitReceipt{AuthorityReceipt: goodReceipt}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "intervening open decision",
		},
		{
			name: "stopped-barrier-fails-closed",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				snap := auth.store.Snapshot()
				snap.Meta.Barrier = waitauthority.BarrierStopped
				return bead, snap, rpcWaitReceipt{AuthorityReceipt: goodReceipt}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "authority barrier is stopped",
		},
		{
			name: "closed-bead-refused",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				b := Bead{ID: "b-1", Status: StatusClosed, Notes: qNotes}
				return b, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: goodReceipt}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "bead b-1 is closed",
		},
		{
			name: "newer-unanswered-question-on-bead-refused",
			setup: func() (Bead, *waitauthority.StateSnapshot, rpcWaitReceipt, time.Time) {
				b := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: qNotes + "\nNEEDS_ME ANSWERED: 1 Approve [" + qParsed.Hash + "] by alice via tap\nQUESTION: Follow-up gate?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 6 — staging"}
				return b, auth.store.Snapshot(), rpcWaitReceipt{AuthorityReceipt: goodReceipt}, baseNow.Add(2 * time.Minute)
			},
			wantErr: "newer unanswered question",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, snap, rcpt, now := tc.setup()
			if _, err := rpcValidateWaitReceipt(env, *susp, b, snap, rcpt, now); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
	if !rpcLeaseFree("b-1") {
		t.Fatal("security refusals must never start the worker")
	}
}

func TestRPCSuspendRunCommandObligationLifecycle(t *testing.T) {
	t.Run("v2-authority-obligation", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		cmd := launch()
		baseNow := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
		auth := newSuspendAuthorityHarness(t, baseNow, "b-1")
		cmdDigest := waitauthority.SHA256Digest([]byte("aws sso login --profile prod"))
		outcomeDigest := waitauthority.SHA256Digest([]byte("sso login succeeded"))
		_ = auth.registerAndResolveObligation(t, "b-1", "obl-aabbccddeeff", cmdDigest, outcomeDigest, false)

		notes := "CRITICAL: SSO session expired\nRUN: aws sso login --profile prod\nNeed fresh credentials before preview"
		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: notes}
		env := rpcSuspendEnv{
			Cfg:               Config{Operator: "alice"},
			Show:              func(string) (Bead, error) { return bead, nil },
			Start:             func(string) error { launch(); return nil },
			Now:               auth.now,
			Timeout:           5 * time.Second,
			AuthoritySnapshot: func() *waitauthority.StateSnapshot { return auth.store.Snapshot() },
		}

		rec, err := rpcSuspend(env, "b-1")
		if err != nil {
			t.Fatalf("rpcSuspend RUN obligation failed: %v", err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if rec.WaitKind != rpcWaitKindRunCommand || !rec.PendingRun || !rec.Critical || !rec.HumanOnly ||
			rec.RunCommand != "aws sso login --profile prod" || len(rec.ObligationIDs) != 1 || rec.ObligationIDs[0] != "obl-aabbccddeeff" {
			t.Fatalf("unexpected RUN suspend record: %+v", rec)
		}

		// Still pending -> wake MUST fail closed.
		if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil {
			t.Fatal("woke worker while RUN obligation still pending")
		}

		// Resolve obligation via Mechanism A operator signer, but keep RUN: pending on bead notes -> MUST still refuse.
		auth.clock.Set(baseNow.Add(time.Minute))
		// Resolve the already-registered obligation via IssueChallenge + CommitCommandReport.
		ingress := auth.operatorIngress(auth.cmdChanID)
		reportedAt := auth.now().UTC()
		chg, perr := auth.engine.IssueChallenge(context.Background(), waitauthority.IssueChallengeRequest{
			FenceTerm:             1,
			Ingress:               ingress,
			Scope:                 waitauthority.ScopeHumanCommandReport,
			ObligationID:          "obl-aabbccddeeff",
			ObligationVersion:     1,
			CommandDisposition:    "resolved",
			ReportedOutcomeDigest: outcomeDigest,
			HumanReportedAt:       &reportedAt,
		})
		if perr != nil {
			t.Fatal(perr)
		}
		pre, perr := (waitauthority.HumanCommandReportSigningInput{
			BeadID:                "b-1",
			BeadIncarnation:       1,
			ChallengeID:           chg.ChallengeID,
			CommandDigest:         cmdDigest,
			ConfirmNonce:          chg.Nonce,
			Disposition:           "resolved",
			ExpiresAt:             chg.ExpiresAt.UTC().Format(time.RFC3339),
			HistoryLineage:        auth.installID,
			HumanReportedAt:       reportedAt.Format(time.RFC3339),
			InstallationID:        auth.installID,
			IssuedAt:              chg.IssuedAt.UTC().Format(time.RFC3339),
			ObligationID:          "obl-aabbccddeeff",
			ObligationVersion:     1,
			OperatorChannelID:     auth.cmdChanID,
			ReportedOutcomeDigest: outcomeDigest,
		}).ValidateAndBuildPreimage()
		if perr != nil {
			t.Fatal(perr)
		}
		sig := ed25519.Sign(auth.cmdPriv, pre)
		if _, perr := auth.engine.CommitCommandReport(context.Background(), waitauthority.CommitCommandReportRequest{
			FenceTerm:             1,
			Ingress:               ingress,
			ObligationID:          "obl-aabbccddeeff",
			ObligationVersion:     1,
			ChallengeID:           chg.ChallengeID,
			ConfirmNonce:          chg.Nonce,
			Disposition:           "resolved",
			ReportedOutcomeDigest: outcomeDigest,
			HumanReportedAt:       reportedAt,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: auth.cmdChanID,
				Algorithm:         "ed25519",
				Signature:         sig,
			},
		}); perr != nil {
			t.Fatal(perr)
		}

		// Bead still has unresolved RUN: note -> refuse!
		if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil || !strings.Contains(err.Error(), "RUN:") {
			t.Fatalf("expected RUN: note refusal, got %v", err)
		}

		// Record RAN: on bead and move to in_progress -> wake succeeds once!
		bead.Status = StatusInProgress
		bead.Notes = notes + "\nRAN: aws sso login --profile prod → sso login succeeded"
		resumed, woke, err := rpcWakeFromInbox(env, "b-1")
		if err != nil || !woke || resumed.State != rpcSuspendStateResumed {
			t.Fatalf("wake after resolved obligation failed: woke=%v rec=%+v err=%v", woke, resumed, err)
		}
		waitRPC(t, func() bool {
			_, _, settled := countRPCEvents(t, "b-1")
			return settled == 1
		})
	})

	t.Run("legacy-run-command-and-anti-bypass", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		cmd := launch()
		notes := "RUN: make login\nNeed interactive auth"
		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: notes}
		env := rpcSuspendEnv{
			Cfg:     Config{Operator: "alice"},
			Show:    func(string) (Bead, error) { return bead, nil },
			Start:   func(string) error { launch(); return nil },
			Timeout: 5 * time.Second,
		}
		rec, err := rpcSuspend(env, "b-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if rec.WaitKind != rpcWaitKindRunCommand || !rec.PendingRun || rec.RunCommand != "make login" {
			t.Fatalf("unexpected legacy RUN record: %+v", rec)
		}
		// Flipping status to in_progress WITHOUT RAN: MUST refuse!
		bead.Status = StatusInProgress
		if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil {
			t.Fatal("woke RUN: bead without RAN: completion")
		}
		// Recording RAN: wakes cleanly ONCE.
		bead.Notes = notes + "\nRAN: make login → authenticated"
		resumed, woke, err := rpcWakeFromInbox(env, "b-1")
		if err != nil || !woke || resumed.State != rpcSuspendStateResumed {
			t.Fatalf("legacy RUN wake failed: woke=%v rec=%+v err=%v", woke, resumed, err)
		}
		waitRPC(t, func() bool {
			_, _, settled := countRPCEvents(t, "b-1")
			return settled == 1
		})
		// Second wake is zero-duplicate no-op.
		if _, woke2, err := rpcWakeFromInbox(env, "b-1"); err != nil || woke2 {
			t.Fatalf("repeat legacy RUN wake: woke=%v err=%v", woke2, err)
		}
		if prompts, _, _ := countRPCEvents(t, "b-1"); prompts != 1 {
			t.Fatalf("expected 1 prompt, got %d", prompts)
		}
	})
}

func TestRPCSuspendLegacyNeedsMeAndAntiSpoofing(t *testing.T) {
	launch := fixtureSupervisor(t)
	cmd := launch()
	qNotes := "CRITICAL: Delete old index\nQUESTION: Drop legacy index? Recommendation: 1 — unused\nOPTIONS:\n1. Drop it\n2. Keep it\nCLASS: 8 — destructive"
	q, ok := parseNeedsMeQuestion(qNotes)
	if !ok {
		t.Fatal("question did not parse")
	}
	bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: qNotes}
	env := rpcSuspendEnv{
		Cfg:     Config{Operator: "alice"},
		Show:    func(string) (Bead, error) { return bead, nil },
		Start:   func(string) error { launch(); return nil },
		Timeout: 5 * time.Second,
	}
	rec, err := rpcSuspend(env, "b-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if rec.WaitQuestionHash != q.Hash || !rec.Critical || !rec.HumanOnly {
		t.Fatalf("unexpected legacy critical suspend record: %+v", rec)
	}

	// Spoofed coordinator note mentioning operator name MUST be rejected on CRITICAL wait!
	bead.Status = StatusInProgress
	spoof := fmt.Sprintf("NEEDS_ME ANSWERED: 1 Drop it [%s] by coordinator via job deadbeef — approved by alice", q.Hash)
	bead.Notes = qNotes + "\n" + spoof
	if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil || !strings.Contains(err.Error(), "direct operator answer") {
		t.Fatalf("expected spoofed answer refusal, got %v", err)
	}

	// Wrong question hash MUST be rejected.
	wrongHash := "NEEDS_ME ANSWERED: 1 Drop it [deadbeef] by alice via tap"
	bead.Notes = qNotes + "\n" + wrongHash
	if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil || !strings.Contains(err.Error(), "wait_question_hash") {
		t.Fatalf("expected wrong-hash refusal, got %v", err)
	}

	// Real direct operator answer via inbox receipt file wakes exact saved session ONCE.
	realAnswer := fmt.Sprintf("NEEDS_ME ANSWERED: 2 Keep it [%s] by alice via tap (device phone)", q.Hash)
	bead.Notes = qNotes + "\n" + realAnswer
	if _, err := rpcWriteInboxReceipt(env.receiptsDir(), rpcInboxReceiptEnvelope{
		Kind:             "needs_me_answered",
		BeadID:           "b-1",
		WaitQuestionHash: q.Hash,
		AnswerText:       realAnswer,
	}); err != nil {
		t.Fatal(err)
	}
	resumed, woke, err := rpcWakeFromInbox(env, "b-1")
	if err != nil || !woke || resumed.State != rpcSuspendStateResumed {
		t.Fatalf("real operator wake failed: woke=%v rec=%+v err=%v", woke, resumed, err)
	}
	waitRPC(t, func() bool {
		_, _, settled := countRPCEvents(t, "b-1")
		return settled == 1
	})
	if prompts, _, _ := countRPCEvents(t, "b-1"); prompts != 1 {
		t.Fatalf("expected 1 prompt, got %d", prompts)
	}
}

func TestRPCWakeCrashRecoveryAndMultiCycleZeroDuplicate(t *testing.T) {
	launch := fixtureSupervisor(t)
	cmd1 := launch()

	baseNow := time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC)
	auth := newSuspendAuthorityHarness(t, baseNow, "b-1")
	ttl := int64(3600)

	// --- Cycle 1: Crash after prompt accepted BEFORE suspend.json marks resumed ---
	dig1 := waitauthority.SHA256Digest([]byte("cycle-1-question"))
	dec1 := auth.publishDecision(t, "b-1", "dec-101010101010", 1, dig1, false, false, 4, &ttl)
	q1Notes := "QUESTION: Cycle 1 choice?\nOPTIONS:\n1. A\n2. B\nCLASS: 4 — merge"
	bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: q1Notes}

	env := rpcSuspendEnv{
		Cfg:               Config{Operator: "alice"},
		Show:              func(string) (Bead, error) { return bead, nil },
		Start:             func(string) error { launch(); return nil },
		Now:               auth.now,
		Timeout:           5 * time.Second,
		AuthoritySnapshot: func() *waitauthority.StateSnapshot { return auth.store.Snapshot() },
	}
	rec1, err := rpcSuspend(env, "b-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd1.Wait(); err != nil {
		t.Fatal(err)
	}

	auth.clock.Set(baseNow.Add(time.Minute))
	rcpt1 := auth.answerDecisionAsOperator(t, dec1, "option", "opt-1", nil)
	resumed1, woke1, err := rpcWakeFromInbox(env, "b-1")
	if err != nil || !woke1 {
		t.Fatalf("cycle 1 wake: woke=%v err=%v", woke1, err)
	}
	waitRPC(t, func() bool {
		_, _, settled := countRPCEvents(t, "b-1")
		return settled == 1
	})

	// Simulate crash before suspend.json transitioned from resuming -> resumed:
	// revert suspend.json to resuming while requests/<reqID>.json is already accepted.
	crashed := *resumed1
	crashed.State = rpcSuspendStateResuming
	crashed.ResumedAt = time.Time{}
	if err := rpcSave(rpcSuspendPath("b-1"), crashed); err != nil {
		t.Fatal(err)
	}

	recovered, wokeRec, err := rpcWakeFromInbox(env, "b-1")
	if err != nil || !wokeRec || recovered.State != rpcSuspendStateResumed {
		t.Fatalf("crash recovery failed: woke=%v rec=%+v err=%v", wokeRec, recovered, err)
	}
	// MUST reconcile accepted receipt without sending a second prompt!
	if prompts, starts, settled := countRPCEvents(t, "b-1"); prompts != 1 || starts != 1 || settled != 1 {
		t.Fatalf("crash recovery duplicated delivery: prompts=%d starts=%d settled=%d", prompts, starts, settled)
	}

	// --- Cycle 2: Worker hits a SECOND needs_me wait, hibernates again, wakes on Receipt 2 ---
	auth.clock.Set(baseNow.Add(5 * time.Minute))
	dig2 := waitauthority.SHA256Digest([]byte("cycle-2-question"))
	dec2 := auth.publishDecision(t, "b-1", "dec-202020202020", 1, dig2, false, false, 4, &ttl)
	bead.Status = StatusNeedsMe
	bead.Notes = q1Notes + "\nNEEDS_ME ANSWERED: 1 A by alice\nQUESTION: Cycle 2 choice?\nOPTIONS:\n1. C\n2. D\nCLASS: 4 — merge"

	rec2, err := rpcSuspend(env, "b-1")
	if err != nil {
		t.Fatalf("cycle 2 suspend failed: %v", err)
	}
	if rec2.SessionPath != rec1.SessionPath || rec2.SessionID != rec1.SessionID || rec2.WaitQuestionHash != dig2 {
		t.Fatalf("cycle 2 suspend lost saved session identity: %+v", rec2)
	}
	if !rpcLeaseFree("b-1") {
		t.Fatal("cycle 2 lease not released")
	}

	// Stale Receipt 1 from Cycle 1 MUST NOT wake Cycle 2!
	if _, _, err := rpcWakeWithReceipt(env, "b-1", rpcWaitReceipt{AuthorityReceipt: rcpt1}); err == nil {
		t.Fatal("stale receipt from cycle 1 woke cycle 2")
	}

	// Answer Cycle 2 -> wake resumes exact same saved session for the 2nd prompt total.
	auth.clock.Set(baseNow.Add(6 * time.Minute))
	_ = auth.answerDecisionAsOperator(t, dec2, "option", "opt-2", nil)
	resumed2, woke2, err := rpcWakeFromInbox(env, "b-1")
	if err != nil || !woke2 || resumed2.State != rpcSuspendStateResumed {
		t.Fatalf("cycle 2 wake failed: woke=%v rec=%+v err=%v", woke2, resumed2, err)
	}
	waitRPC(t, func() bool {
		_, _, settled := countRPCEvents(t, "b-1")
		return settled == 2
	})
	stFinal, err := rpcClient("b-1", rpcRequest{Op: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if stFinal.Status.SessionID != rec1.SessionID || stFinal.Status.SessionFile != rec1.SessionPath {
		t.Fatalf("multi-cycle session drifted: got (%s, %s), want (%s, %s)", stFinal.Status.SessionID, stFinal.Status.SessionFile, rec1.SessionID, rec1.SessionPath)
	}
	if prompts, starts, settled := countRPCEvents(t, "b-1"); prompts != 2 || starts != 2 || settled != 2 {
		t.Fatalf("expected exactly 2 total prompts across 2 cycles, got prompts=%d starts=%d settled=%d", prompts, starts, settled)
	}

	// Simulate ambiguous intent receipt during resuming -> MUST fail closed without replaying!
	crashedIntent := *resumed2
	crashedIntent.State = rpcSuspendStateResuming
	crashedIntent.ResumedAt = time.Time{}
	if err := rpcSave(rpcSuspendPath("b-1"), crashedIntent); err != nil {
		t.Fatal(err)
	}
	reqPath := filepath.Join(rpcDir("b-1"), "requests", resumed2.ResumeRequestID+".json")
	var reqRec rpcReceipt
	if err := rpcLoad(reqPath, &reqRec); err != nil {
		t.Fatal(err)
	}
	reqRec.State = "intent"
	if err := rpcSave(reqPath, reqRec); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil || !strings.Contains(err.Error(), "intent") {
		t.Fatalf("expected fail-closed refusal on ambiguous intent receipt, got %v", err)
	}
	if prompts, _, _ := countRPCEvents(t, "b-1"); prompts != 2 {
		t.Fatalf("ambiguous intent triggered replay: prompts=%d", prompts)
	}
}

func TestRPCSuspendTimeoutPreservesOwnerAndFailsClosed(t *testing.T) {
	launch := fixtureSupervisor(t)
	release := filepath.Join(stateDir(), "release-suspend-eof")
	t.Setenv("QM_RPC_EOF_RELEASE", release)
	cmd := launch()
	defer func() { _ = os.WriteFile(release, nil, 0600) }()

	bead := Bead{
		ID:     "b-1",
		Status: StatusNeedsMe,
		Notes:  "QUESTION: Wait for timeout test?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 5 — dev",
	}
	env := rpcSuspendEnv{
		Show:    func(string) (Bead, error) { return bead, nil },
		Timeout: 60 * time.Millisecond,
	}
	st, err := rpcClient("b-1", rpcRequest{Op: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rpcSuspend(env, "b-1"); err == nil || !strings.Contains(err.Error(), "no forced termination") {
		t.Fatalf("expected timeout without forced kill, got %v", err)
	}
	if !processAlive(st.Status.ChildPID) || !processAlive(st.Status.PID) {
		t.Fatal("suspend timeout killed live supervisor or child")
	}
	if rpcLeaseFree("b-1") {
		t.Fatal("suspend timeout lost lease")
	}
	susp, ok, err := rpcLoadSuspend("b-1")
	if err != nil || !ok || susp.State != rpcSuspendStateSuspending {
		t.Fatalf("expected suspending state retained after timeout, got ok=%v rec=%+v err=%v", ok, susp, err)
	}
	// Release child EOF cleanly.
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	// Incomplete suspending state refuses serve and wake fail-closed.
	if err := rpcServe(Config{}, "b-1"); err == nil || !strings.Contains(err.Error(), "hibernation did not complete") {
		t.Fatalf("rpcServe allowed incomplete suspending state: %v", err)
	}
}

func TestRPCSuspendAndWakeSweepAndCLI(t *testing.T) {
	launch := fixtureSupervisor(t)
	cmd := launch()
	qNotes := "QUESTION: Sweep choice?\nOPTIONS:\n1. Go\n2. Stop\nCLASS: 4 — merge"
	q, ok := parseNeedsMeQuestion(qNotes)
	if !ok {
		t.Fatal("question did not parse")
	}
	bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: qNotes}
	env := rpcSuspendEnv{
		Cfg:     Config{Operator: "alice"},
		Show:    func(string) (Bead, error) { return bead, nil },
		Start:   func(string) error { launch(); return nil },
		Timeout: 5 * time.Second,
	}

	suspended, errs := rpcSuspendEligible(env)
	if len(errs) != 0 || len(suspended) != 1 || suspended[0] != "b-1" {
		t.Fatalf("rpcSuspendEligible: suspended=%v errs=%v", suspended, errs)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	// CLI suspend-status reports suspended record & free lease.
	var inspectBuf bytes.Buffer
	if err := rpcCmd(Config{}, []string{"suspend-status", "b-1"}, "", &inspectBuf); err != nil {
		t.Fatalf("rpc suspend-status failed: %v", err)
	}
	var insp rpcSuspendInspection
	if err := json.Unmarshal(inspectBuf.Bytes(), &insp); err != nil {
		t.Fatal(err)
	}
	if !insp.Exists || !insp.LeaseFree || insp.Record == nil || insp.Record.State != rpcSuspendStateSuspended || insp.Record.WaitQuestionHash != q.Hash {
		t.Fatalf("unexpected suspend-status output: %+v", insp)
	}

	// Answer the question and sweep wake.
	bead.Status = StatusInProgress
	bead.Notes = qNotes + "\nNEEDS_ME ANSWERED: 1 Go [" + q.Hash + "] by alice via tap"
	woke, wakeErrs := rpcWakeEligible(env)
	if len(wakeErrs) != 0 || len(woke) != 1 || woke[0] != "b-1" {
		t.Fatalf("rpcWakeEligible: woke=%v errs=%v", woke, wakeErrs)
	}
	waitRPC(t, func() bool {
		_, _, settled := countRPCEvents(t, "b-1")
		return settled == 1
	})

	// Second wake sweep is a zero-duplicate no-op.
	woke2, wakeErrs2 := rpcWakeEligible(env)
	if len(wakeErrs2) != 0 || len(woke2) != 0 {
		t.Fatalf("repeat rpcWakeEligible: woke=%v errs=%v", woke2, wakeErrs2)
	}
	if prompts, _, _ := countRPCEvents(t, "b-1"); prompts != 1 {
		t.Fatalf("sweep duplicated prompt: prompts=%d", prompts)
	}
}

func TestRPCWakeAutonomousV2AuthAndEventLogAndAbandonedObligation(t *testing.T) {
	t.Run("autonomous-v2-dial-auto-receipt-via-event-log", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		cmd := launch()
		baseNow := time.Date(2026, 12, 7, 14, 0, 0, 0, time.UTC)
		auth := newSuspendAuthorityHarness(t, baseNow, "b-1")
		ttl := int64(1800)
		dig := waitauthority.SHA256Digest([]byte("auto-eligible-class-4-decision"))
		dec := auth.publishDecision(t, "b-1", "dec-444455556666", 1, dig, false, false, 4, &ttl)
		qNotes := "QUESTION: Merge verified PR? Recommendation: 1 — green checks\nOPTIONS:\n1. Merge\n2. Hold\nCLASS: 4 — merge"
		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: qNotes}

		var evLog []qmpEvent
		env := rpcSuspendEnv{
			Cfg:               Config{Operator: "alice"},
			Show:              func(string) (Bead, error) { return bead, nil },
			Start:             func(string) error { launch(); return nil },
			Now:               auth.now,
			Timeout:           5 * time.Second,
			AuthoritySnapshot: func() *waitauthority.StateSnapshot { return auth.store.Snapshot() },
			ReadDecisionEvents: func(beadID string) ([]qmpEvent, error) {
				return evLog, nil
			},
		}
		rec, err := rpcSuspend(env, "b-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if rec.HumanOnly || rec.Critical || rec.ClassN != 4 {
			t.Fatalf("expected non-human-only class-4 wait, got %+v", rec)
		}

		// Commit autonomous agent receipt through waitauthority.Engine.CommitAgentChoice.
		auth.clock.Set(baseNow.Add(30 * time.Second))
		rcpt, perr := auth.engine.CommitAgentChoice(context.Background(), waitauthority.CommitAgentChoiceRequest{
			FenceTerm:     1,
			Ingress:       auth.operatorIngress(auth.choiceChanID),
			DecisionID:    dec.DecisionID,
			Rev:           dec.Rev,
			OptionID:      "opt-1",
			AgentName:     "coordinator",
			StatedClass:   4,
			AutonomyLevel: 5,
		})
		if perr != nil {
			t.Fatalf("CommitAgentChoice failed: %v", perr)
		}
		rawRcpt, _ := json.Marshal(rcpt)
		evLog = []qmpEvent{{
			V:       qmpVersion,
			ID:      "evt-1",
			Kind:    qmpEventDecisionAnswered,
			At:      auth.now(),
			Subject: qmpSubject{Bead: "b-1", Decision: dec.DecisionID},
			Data:    rawRcpt,
		}}

		// Also verify event-log delivery works when AuthoritySnapshot is nil (pure event-log receipt).
		envNoSnap := env
		envNoSnap.AuthoritySnapshot = nil
		resumed, woke, err := rpcWakeFromInbox(envNoSnap, "b-1")
		if err != nil || !woke || resumed.State != rpcSuspendStateResumed || resumed.ReceiptID != rcpt.ReceiptID {
			t.Fatalf("autonomous V2 wake via event log failed: woke=%v rec=%+v err=%v", woke, resumed, err)
		}
		waitRPC(t, func() bool {
			_, _, settled := countRPCEvents(t, "b-1")
			return settled == 1
		})
	})

	t.Run("abandoned-obligation-refuses-wake", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		cmd := launch()
		baseNow := time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC)
		auth := newSuspendAuthorityHarness(t, baseNow, "b-1")
		cmdDigest := waitauthority.SHA256Digest([]byte("terraform apply"))
		outcomeDigest := waitauthority.SHA256Digest([]byte("operator abandoned"))
		_ = auth.registerAndResolveObligation(t, "b-1", "obl-1234567890ab", cmdDigest, outcomeDigest, false)

		notes := "RUN: terraform apply\nRequires manual apply"
		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: notes}
		env := rpcSuspendEnv{
			Cfg:               Config{Operator: "alice"},
			Show:              func(string) (Bead, error) { return bead, nil },
			Start:             func(string) error { launch(); return nil },
			Now:               auth.now,
			Timeout:           5 * time.Second,
			AuthoritySnapshot: func() *waitauthority.StateSnapshot { return auth.store.Snapshot() },
		}
		if _, err := rpcSuspend(env, "b-1"); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}

		// Commit abandoned (NOT resolved) command report.
		auth.clock.Set(baseNow.Add(time.Minute))
		ingress := auth.operatorIngress(auth.cmdChanID)
		reportedAt := auth.now().UTC()
		chg, perr := auth.engine.IssueChallenge(context.Background(), waitauthority.IssueChallengeRequest{
			FenceTerm:             1,
			Ingress:               ingress,
			Scope:                 waitauthority.ScopeHumanCommandReport,
			ObligationID:          "obl-1234567890ab",
			ObligationVersion:     1,
			CommandDisposition:    "abandoned",
			ReportedOutcomeDigest: outcomeDigest,
			HumanReportedAt:       &reportedAt,
		})
		if perr != nil {
			t.Fatal(perr)
		}
		pre, perr := (waitauthority.HumanCommandReportSigningInput{
			BeadID:                "b-1",
			BeadIncarnation:       1,
			ChallengeID:           chg.ChallengeID,
			CommandDigest:         cmdDigest,
			ConfirmNonce:          chg.Nonce,
			Disposition:           "abandoned",
			ExpiresAt:             chg.ExpiresAt.UTC().Format(time.RFC3339),
			HistoryLineage:        auth.installID,
			HumanReportedAt:       reportedAt.Format(time.RFC3339),
			InstallationID:        auth.installID,
			IssuedAt:              chg.IssuedAt.UTC().Format(time.RFC3339),
			ObligationID:          "obl-1234567890ab",
			ObligationVersion:     1,
			OperatorChannelID:     auth.cmdChanID,
			ReportedOutcomeDigest: outcomeDigest,
		}).ValidateAndBuildPreimage()
		if perr != nil {
			t.Fatal(perr)
		}
		sig := ed25519.Sign(auth.cmdPriv, pre)
		if _, perr := auth.engine.CommitCommandReport(context.Background(), waitauthority.CommitCommandReportRequest{
			FenceTerm:             1,
			Ingress:               ingress,
			ObligationID:          "obl-1234567890ab",
			ObligationVersion:     1,
			ChallengeID:           chg.ChallengeID,
			ConfirmNonce:          chg.Nonce,
			Disposition:           "abandoned",
			ReportedOutcomeDigest: outcomeDigest,
			HumanReportedAt:       reportedAt,
			OperatorProof: &waitauthority.OperatorProof{
				OperatorChannelID: auth.cmdChanID,
				Algorithm:         "ed25519",
				Signature:         sig,
			},
		}); perr != nil {
			t.Fatal(perr)
		}
		bead.Status = StatusInProgress
		bead.Notes = notes + "\nRAN: terraform apply → abandoned"
		if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil || !strings.Contains(err.Error(), "not resolved") {
			t.Fatalf("expected abandoned obligation refusal, got %v", err)
		}
		if !rpcLeaseFree("b-1") {
			t.Fatal("abandoned obligation started worker")
		}
	})

	t.Run("concurrent-wake-single-delivery", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		cmd := launch()
		qNotes := "QUESTION: Concurrent wake?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 4 — merge"
		q, _ := parseNeedsMeQuestion(qNotes)
		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: qNotes}
		var startMu sync.Mutex
		starts := 0
		env := rpcSuspendEnv{
			Cfg:  Config{Operator: "alice"},
			Show: func(string) (Bead, error) { return bead, nil },
			Start: func(string) error {
				startMu.Lock()
				starts++
				startMu.Unlock()
				launch()
				return nil
			},
			Timeout: 5 * time.Second,
		}
		if _, err := rpcSuspend(env, "b-1"); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		bead.Status = StatusInProgress
		bead.Notes = qNotes + "\nNEEDS_ME ANSWERED: 1 Yes [" + q.Hash + "] by alice via tap"

		const callers = 4
		var wg sync.WaitGroup
		var wokeCount int
		var mu sync.Mutex
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, woke, err := rpcWakeFromInbox(env, "b-1")
				if err == nil && woke {
					mu.Lock()
					wokeCount++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if wokeCount != 1 {
			t.Fatalf("expected exactly 1 concurrent wake winner, got %d", wokeCount)
		}
		waitRPC(t, func() bool {
			_, _, settled := countRPCEvents(t, "b-1")
			return settled == 1
		})
		if prompts, _, settled := countRPCEvents(t, "b-1"); prompts != 1 || settled != 1 {
			t.Fatalf("concurrent wake duplicated delivery: prompts=%d settled=%d", prompts, settled)
		}
		startMu.Lock()
		gotStarts := starts
		startMu.Unlock()
		if gotStarts != 1 {
			t.Fatalf("expected 1 supervisor start under concurrent wake, got %d", gotStarts)
		}
	})
}

// TestRPCSuspendNoEscalationSource verifies structurally that rpcsuspend.go
// never escalates to process Kill/Signal, CommandContext, WaitDelay, or kill
// timers.
func TestRPCSuspendNoEscalationSource(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "rpcsuspend.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var violation error
	ast.Inspect(file, func(n ast.Node) bool {
		if violation != nil {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pos := fset.Position(sel.Pos())
		switch sel.Sel.Name {
		case "Kill", "Signal", "CommandContext", "WaitDelay", "FindProcess",
			"SYS_KILL", "SYS_TKILL", "SYS_TGKILL", "Syscall", "RawSyscall",
			"NewTimer", "AfterFunc", "After", "NewTicker", "Tick", "WithTimeout", "WithDeadline":
			violation = fmt.Errorf("%s:%d must not escalate via %s", pos.Filename, pos.Line, sel.Sel.Name)
			return false
		}
		return true
	})
	if violation != nil {
		t.Fatal(violation)
	}
}

func TestRPCSuspendReviewRegressions(t *testing.T) {
	t.Run("expired-snapshot-receipt-cannot-be-bypassed-by-tampered-inbox-copy", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		cmd := launch()
		baseNow := time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)
		auth := newSuspendAuthorityHarness(t, baseNow, "b-1")
		ttl := int64(300)
		dig := waitauthority.SHA256Digest([]byte("expiry-bypass-test"))
		dec := auth.publishDecision(t, "b-1", "dec-121212121212", 1, dig, true, true, 8, &ttl)
		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: "CRITICAL: Prod\nQUESTION: Ship?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 8 — prod"}
		env := rpcSuspendEnv{
			Cfg:               Config{Operator: "alice"},
			Show:              func(string) (Bead, error) { return bead, nil },
			Start:             func(string) error { launch(); return nil },
			Now:               auth.now,
			Timeout:           5 * time.Second,
			AuthoritySnapshot: func() *waitauthority.StateSnapshot { return auth.store.Snapshot() },
		}
		if _, err := rpcSuspend(env, "b-1"); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}

		// Commit valid receipt with UseUntil = baseNow + 6m, then advance clock past expiry.
		auth.clock.Set(baseNow.Add(time.Minute))
		rcpt := auth.answerDecisionAsOperator(t, dec, "option", "opt-1", nil)
		auth.clock.Set(rcpt.UseUntil.Add(time.Second))

		// Drop tampered copies in inbox/receipts/: one with nil UseUntil, one with future UseUntil.
		nilCopy := *rcpt
		nilCopy.UseUntil = nil
		if _, err := rpcWriteInboxReceipt(env.receiptsDir(), rpcInboxReceiptEnvelope{Kind: "decision_receipt", BeadID: "b-1", Receipt: &nilCopy}); err != nil {
			t.Fatal(err)
		}
		futureCopy := *rcpt
		future := rcpt.UseUntil.Add(time.Hour)
		futureCopy.UseUntil = &future
		if _, err := rpcWriteInboxReceipt(env.receiptsDir(), rpcInboxReceiptEnvelope{Kind: "decision_receipt", BeadID: "b-1", Receipt: &futureCopy}); err != nil {
			t.Fatal(err)
		}

		if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil || !strings.Contains(err.Error(), "expired") {
			t.Fatalf("tampered inbox copy bypassed expired snapshot receipt: %v", err)
		}
		if _, _, err := rpcWakeWithReceipt(env, "b-1", rpcWaitReceipt{AuthorityReceipt: &nilCopy}); err == nil || !strings.Contains(err.Error(), "does not match authoritative snapshot") {
			t.Fatalf("nil UseUntil copy matched snapshot: %v", err)
		}
		if _, _, err := rpcWakeWithReceipt(env, "b-1", rpcWaitReceipt{AuthorityReceipt: &futureCopy}); err == nil || !strings.Contains(err.Error(), "does not match authoritative snapshot") {
			t.Fatalf("future UseUntil copy matched snapshot: %v", err)
		}
		if !rpcLeaseFree("b-1") {
			t.Fatal("expired receipt woke worker")
		}
	})

	t.Run("repeated-identical-run-and-question-cycles-and-stale-journal-isolation", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		cmd := launch()
		now := time.Date(2026, 12, 7, 17, 0, 0, 0, time.UTC)
		notes := "RUN: make login\nNeed interactive login"
		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: notes}
		var journal []journalRecord
		env := rpcSuspendEnv{
			Cfg:         Config{Operator: "alice"},
			Show:        func(string) (Bead, error) { return bead, nil },
			Start:       func(string) error { launch(); return nil },
			Now:         func() time.Time { return now },
			Timeout:     5 * time.Second,
			ReadJournal: func(time.Time) ([]journalRecord, error) { return journal, nil },
		}

		// Cycle 1: suspend RUN: make login, record RAN:, wake -> 1 prompt.
		rec1, err := rpcSuspend(env, "b-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
		bead.Status = StatusInProgress
		bead.Notes = notes + "\nRAN: make login → ok"
		resumed1, woke1, err := rpcWakeFromInbox(env, "b-1")
		if err != nil || !woke1 {
			t.Fatalf("cycle 1 wake: woke=%v err=%v", woke1, err)
		}
		waitRPC(t, func() bool {
			_, _, settled := countRPCEvents(t, "b-1")
			return settled == 1
		})

		// Cycle 2: identical RUN: make login suspended again!
		now = now.Add(2 * time.Minute)
		bead.Status = StatusNeedsMe
		bead.Notes += "\nRUN: make login\nNeed interactive login"
		rec2, err := rpcSuspend(env, "b-1")
		if err != nil {
			t.Fatalf("cycle 2 suspend: %v", err)
		}
		if rec2.StopGeneration == rec1.StopGeneration {
			t.Fatal("cycle 2 reused cycle 1 stop generation")
		}
		// Flipping status without a NEW RAN: after WaitNoteLineCount MUST refuse (Cycle 1 RAN: must not satisfy Cycle 2).
		bead.Status = StatusInProgress
		if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil {
			t.Fatal("stale cycle 1 RAN: satisfied cycle 2")
		}
		// Identical RAN: line appended after Cycle 2 wait -> MUST mint a NEW wake request ID and deliver prompt #2!
		now = now.Add(time.Minute)
		bead.Notes += "\nRAN: make login → ok"
		resumed2, woke2, err := rpcWakeFromInbox(env, "b-1")
		if err != nil || !woke2 {
			t.Fatalf("cycle 2 wake failed: woke=%v err=%v", woke2, err)
		}
		if resumed2.ResumeRequestID == resumed1.ResumeRequestID {
			t.Fatalf("cycle 2 collided with cycle 1 request id %s", resumed2.ResumeRequestID)
		}
		waitRPC(t, func() bool {
			_, _, settled := countRPCEvents(t, "b-1")
			return settled == 2
		})
		if prompts, _, settled := countRPCEvents(t, "b-1"); prompts != 2 || settled != 2 {
			t.Fatalf("cycle 2 skipped delivery: prompts=%d settled=%d", prompts, settled)
		}

		// Cycle 3 (QUESTION): test pre-existing request receipt refusal + stale journal/inbox isolation.
		qNotes := "CRITICAL: Rotate key\nQUESTION: Rotate now?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 8 — prod"
		q, _ := parseNeedsMeQuestion(qNotes)
		cycle1Ans := fmt.Sprintf("NEEDS_ME ANSWERED: 1 Yes [%s] by alice via tap", q.Hash)
		// Record an old pre-suspension operator answer in journal AND earlier in notes.
		journal = append(journal, journalRecord{At: now, Kind: journalNeedsMe, Bead: "b-1", Text: cycle1Ans})
		now = now.Add(2 * time.Minute)
		bead.Status = StatusNeedsMe
		bead.Notes = bead.Notes + "\n" + qNotes + "\n" + cycle1Ans + "\n" + qNotes
		rec3, err := rpcSuspend(env, "b-1")
		if err != nil {
			t.Fatalf("cycle 3 suspend: %v", err)
		}

		// Stale journal + earlier Cycle 1 note MUST NOT wake Cycle 3 when bead has only a non-operator spoof after Cycle 3!
		now = now.Add(time.Minute)
		bead.Status = StatusInProgress
		spoof := fmt.Sprintf("NEEDS_ME ANSWERED: 1 Yes [%s] by coordinator via job 9999 — approved by alice", q.Hash)
		bead.Notes = bead.Notes + "\n" + spoof
		// Also drop a conflicting inbox file with the old operator answer -> MUST be refused because live bead note does not corroborate it!
		if _, err := rpcWriteInboxReceipt(env.receiptsDir(), rpcInboxReceiptEnvelope{
			Kind:             "needs_me_answered",
			BeadID:           "b-1",
			WaitQuestionHash: q.Hash,
			AnswerText:       cycle1Ans,
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil {
			t.Fatal("stale journal or uncorroborated inbox file bypassed cycle 3 CRITICAL gate")
		}

		// Even with a valid operator answer on live bead, a pre-existing request receipt before suspended -> resuming MUST fail closed!
		realCycle3 := fmt.Sprintf("NEEDS_ME ANSWERED: 2 No [%s] by alice via tap", q.Hash)
		bead.Notes = bead.Notes + "\n" + realCycle3
		expectedHash := fmt.Sprintf("%x", rpcSum256("legacy|b-1|"+rec3.StopGeneration+"|"+q.Hash+"|"+realCycle3))
		expectedReqID := rpcWakeRequestID("b-1", rec3.StopGeneration, q.Hash, "ans-"+expectedHash[:16])
		preExistPath := filepath.Join(rpcDir("b-1"), "requests", expectedReqID+".json")
		if err := writeTestJSON(preExistPath, rpcReceipt{ID: expectedReqID, Operation: "prompt", State: "accepted", Hash: "already-there"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := rpcWakeFromInbox(env, "b-1"); err == nil || !strings.Contains(err.Error(), "pre-existing wake prompt receipt") {
			t.Fatalf("expected pre-existing receipt refusal on suspended -> resuming, got %v", err)
		}
		_ = os.Remove(preExistPath)

		// Now wake Cycle 3 cleanly -> delivers prompt #3!
		if _, woke3, err := rpcWakeFromInbox(env, "b-1"); err != nil || !woke3 {
			t.Fatalf("cycle 3 clean wake failed: woke=%v err=%v", woke3, err)
		}
		waitRPC(t, func() bool {
			_, _, settled := countRPCEvents(t, "b-1")
			return settled == 3
		})
	})

	t.Run("rpcResume-serializes-and-refuses-suspended-and-resuming", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		cmd := launch()
		qNotes := "QUESTION: Ship?\nOPTIONS:\n1. Yes\n2. No\nCLASS: 4 — merge"
		q, _ := parseNeedsMeQuestion(qNotes)
		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: qNotes}
		env := rpcSuspendEnv{
			Cfg:     Config{Operator: "alice"},
			Show:    func(string) (Bead, error) { return bead, nil },
			Start:   func(string) error { launch(); return nil },
			Timeout: 5 * time.Second,
		}
		susp, err := rpcSuspend(env, "b-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}

		// Write fixture bd returning in_progress JSON array so rpcResume reaches its suspend guard even when bead left needs_me.
		bdScript := "#!/bin/sh\nprintf '%s\\n' '[{\"id\":\"b-1\",\"status\":\"in_progress\",\"notes\":\"done\"}]'\n"
		if err := os.WriteFile(filepath.Join(stateDir(), "bin", "bd"), []byte(bdScript), 0700); err != nil {
			t.Fatal(err)
		}

		// 1. Suspended state -> rpcResume MUST refuse and direct to rpc wake (never leaving suspend.json stuck while live).
		if _, err := rpcResume(Config{Operator: "alice"}, "b-1", "alice"); err == nil || !strings.Contains(err.Error(), "rpc wake") {
			t.Fatalf("expected rpcResume refusal while suspended, got %v", err)
		}
		if !rpcLeaseFree("b-1") {
			t.Fatal("rpcResume started supervisor while suspended")
		}

		// 2. Resuming state -> rpcResume MUST refuse.
		resuming := *susp
		resuming.State = rpcSuspendStateResuming
		resuming.ReceiptID = "ans-1"
		resuming.ResumeRequestID = "wake-1"
		if err := rpcSave(rpcSuspendPath("b-1"), resuming); err != nil {
			t.Fatal(err)
		}
		if _, err := rpcResume(Config{Operator: "alice"}, "b-1", "alice"); err == nil || !strings.Contains(err.Error(), "wake/resume already in progress") {
			t.Fatalf("expected rpcResume refusal while resuming, got %v", err)
		}

		// 3. Held suspend.lock -> rpcResume MUST fail on lock serialization.
		lock, err := rpcAcquireSuspendLock("b-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rpcResume(Config{Operator: "alice"}, "b-1", "alice"); err == nil || !strings.Contains(err.Error(), "suspend/wake operation in progress") {
			_ = lock.Close()
			t.Fatalf("expected rpcResume lock refusal, got %v", err)
		}
		_ = lock.Close()

		// 4. Verify rpc status does NOT report "suspended" when GracefulStopRequested is false.
		if err := rpcSave(rpcSuspendPath("b-1"), *susp); err != nil {
			t.Fatal(err)
		}
		var saved rpcStatus
		if err := rpcLoad(filepath.Join(rpcDir("b-1"), "status.json"), &saved); err != nil {
			t.Fatal(err)
		}
		saved.GracefulStopRequested = false
		if err := rpcSave(filepath.Join(rpcDir("b-1"), "status.json"), saved); err != nil {
			t.Fatal(err)
		}
		var statusBuf bytes.Buffer
		if err := rpcCmd(Config{}, []string{"status", "b-1"}, "", &statusBuf); err != nil {
			t.Fatal(err)
		}
		var stReply rpcReply
		if err := json.Unmarshal(statusBuf.Bytes(), &stReply); err != nil {
			t.Fatal(err)
		}
		if stReply.Status.Phase == "suspended" {
			t.Fatalf("rpc status reported suspended without GracefulStopRequested=true: %+v", stReply.Status)
		}
		_ = q
	})

	t.Run("multi-obligation-branch-a-requires-snapshot-and-legacy-refuses-unbound-authority-receipt", func(t *testing.T) {
		launch := fixtureSupervisor(t)
		cmd := launch()
		baseNow := time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
		auth := newSuspendAuthorityHarness(t, baseNow, "b-1")
		ttl := int64(600)
		dig := waitauthority.SHA256Digest([]byte("multi-obl-decision"))
		dec := auth.publishDecision(t, "b-1", "dec-343434343434", 1, dig, true, true, 8, &ttl)
		cmdDig1 := waitauthority.SHA256Digest([]byte("cmd-1"))
		cmdDig2 := waitauthority.SHA256Digest([]byte("cmd-2"))
		outDig1 := waitauthority.SHA256Digest([]byte("out-1"))
		outDig2 := waitauthority.SHA256Digest([]byte("out-2"))
		_ = auth.registerAndResolveObligation(t, "b-1", "obl-111111111111", cmdDig1, outDig1, false)
		_ = auth.registerAndResolveObligation(t, "b-1", "obl-222222222222", cmdDig2, outDig2, false)

		bead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: "CRITICAL: Two commands\nRUN: cmd-1\nRUN: cmd-2"}
		env := rpcSuspendEnv{
			Cfg:               Config{Operator: "alice"},
			Show:              func(string) (Bead, error) { return bead, nil },
			Start:             func(string) error { launch(); return nil },
			Now:               auth.now,
			Timeout:           5 * time.Second,
			AuthoritySnapshot: func() *waitauthority.StateSnapshot { return auth.store.Snapshot() },
		}
		susp, err := rpcSuspend(env, "b-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if len(susp.ObligationIDs) != 2 {
			t.Fatalf("expected 2 tracked obligations, got %v", susp.ObligationIDs)
		}

		// With snap==nil, supplying decision receipt + only 1 resolved obligation MUST fail closed!
		opt1 := "opt-1"
		fakeDecRcpt := &waitauthority.ReceiptRecord{
			ReceiptID:          "rcpt-111122223333",
			InstallationID:     auth.installID,
			HistoryLineage:     auth.installID,
			Epoch:              1,
			DecisionID:         dec.DecisionID,
			Rev:                dec.Rev,
			BeadID:             "b-1",
			BeadIncarnation:    1,
			TargetRef:          dec.TargetRef,
			AuthDigest:         dig,
			Disposition:        "answer",
			ChoiceTag:          "option",
			OptionID:           &opt1,
			OptionOrTextDigest: &opt1,
			AuthMode:           waitauthority.AuthModeHumanReceipt,
			Chooser: waitauthority.Actor{
				Kind:        "human",
				Name:        "alice",
				Attestation: waitauthority.Attestation{Level: waitauthority.AttestOperatorCapability, Via: waitauthority.ViaOperatorSigner},
			},
		}
		resolvedOne := &waitauthority.ObligationRecord{
			ObligationID:          "obl-111111111111",
			Version:               1,
			BeadID:                "b-1",
			BeadIncarnation:       1,
			State:                 waitauthority.ObligationResolved,
			CommandDigest:         cmdDig1,
			ReportedOutcomeDigest: outDig1,
			Reporter: &waitauthority.Actor{
				Kind:        "human",
				Name:        "alice",
				Attestation: waitauthority.Attestation{Level: waitauthority.AttestOperatorCapability, Via: waitauthority.ViaOperatorSigner},
			},
		}
		cleanBead := Bead{ID: "b-1", Status: StatusInProgress, Notes: "RAN: cmd-1 → ok"}
		if _, err := rpcValidateWaitReceipt(env, *susp, cleanBead, nil, rpcWaitReceipt{
			AuthorityReceipt:    fakeDecRcpt,
			AuthorityObligation: resolvedOne,
		}, baseNow.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "multi-obligation wait") {
			t.Fatalf("multi-obligation wait bypassed with 1 obligation under snap==nil: %v", err)
		}

		// Legacy Branch C MUST refuse unbound AuthorityReceipt (even with StatusNeedsMe + answer boundary).
		legacySusp := *susp
		legacySusp.DecisionID = ""
		legacySusp.DecisionRev = 0
		legacySusp.AuthDigest = ""
		legacySusp.ObligationIDs = nil
		legacySusp.PendingRun = false
		legacySusp.WaitKind = rpcWaitKindQuestion
		legacySusp.WaitQuestionHash = "deadbeef"
		forgedLegacyRcpt := *fakeDecRcpt
		forgedLegacyRcpt.AuthDigest = "deadbeef"
		needsMeBoundaryBead := Bead{ID: "b-1", Status: StatusNeedsMe, Notes: "CRITICAL: Prod\nDONE: filler"}
		if _, err := rpcValidateWaitReceipt(env, legacySusp, needsMeBoundaryBead, nil, rpcWaitReceipt{
			AuthorityReceipt: &forgedLegacyRcpt,
		}, baseNow.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "unbound authority receipt") {
			t.Fatalf("legacy wait accepted unbound AuthorityReceipt: %v", err)
		}

		// Non-blocking checks: snap.Meta lineage/epoch drift on obligation-only wait, empty TargetRef,
		// dial_auto with non-option ChoiceTag, AuthModeLegacyParkedAnswer on V2-Auth, and exact archive token matching.
		oblSusp := *susp
		oblSusp.DecisionID = ""
		oblSusp.DecisionRev = 0
		oblSusp.AuthDigest = ""
		oblSusp.WaitKind = rpcWaitKindRunCommand
		oblSusp.ObligationIDs = []string{"obl-111111111111"}
		driftedSnap := auth.store.Snapshot()
		driftedSnap.Meta.Epoch = 99
		if _, err := rpcValidateWaitReceipt(env, oblSusp, cleanBead, driftedSnap, rpcWaitReceipt{}, baseNow.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "authority epoch") {
			t.Fatalf("expected epoch drift refusal on obligation wait, got %v", err)
		}

		// Tampered caller-supplied AuthorityObligation MUST be rejected even when snap != nil has the resolved obligation.
		tamperedSnap := auth.store.Snapshot()
		tamperedSnap.Obligations["obl-111111111111"].State = waitauthority.ObligationResolved
		tamperedSnap.Obligations["obl-111111111111"].ReportedOutcomeDigest = outDig1
		tamperedSnap.Obligations["obl-111111111111"].Reporter = resolvedOne.Reporter
		delete(tamperedSnap.Obligations, "obl-222222222222")
		delete(tamperedSnap.Decisions, waitauthority.DecisionKey(dec.DecisionID, dec.Rev))
		tamperedObl := *resolvedOne
		tamperedObl.ReportedOutcomeDigest = waitauthority.SHA256Digest([]byte("tampered-outcome"))
		if _, err := rpcValidateWaitReceipt(env, oblSusp, cleanBead, tamperedSnap, rpcWaitReceipt{AuthorityObligation: &tamperedObl}, baseNow.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "does not match authoritative snapshot") {
			t.Fatalf("tampered caller obligation ignored under snap!=nil: %v", err)
		}

		// Selected option ActionClass > AutonomyLevelCeiling forces requireHuman on V2-Auth decision receipt.
		ceilSnap := auth.store.Snapshot()
		delete(ceilSnap.Obligations, "obl-111111111111")
		delete(ceilSnap.Obligations, "obl-222222222222")
		ceilDec := ceilSnap.Decisions[waitauthority.DecisionKey(dec.DecisionID, dec.Rev)]
		ceilDec.State = waitauthority.DecisionAnswered
		ceilDec.HumanOnly = false
		ceilDec.Critical = false
		ceilDec.Class = 3
		ceilDec.Terms = &waitauthority.DecisionTermsV1{
			Policy:         waitauthority.PolicyV1{AutonomyLevelCeiling: 4},
			ClassAndCounts: waitauthority.ClassAndCountsV1{StatedClass: 3, ComputedFloorClass: 3},
			Options: []waitauthority.DecisionOptionV1{
				{OptionID: "opt-1", Ordinal: 1, Label: "High risk", ActionKind: "apply", ActionClass: 6},
			},
		}
		agentOptRcpt := *fakeDecRcpt
		agentOptRcpt.ReceiptID = "rcpt-555566667777"
		agentOptRcpt.AuthMode = waitauthority.AuthModeDialAuto
		agentOptRcpt.Chooser = waitauthority.Actor{
			Kind:        "coordinator",
			Name:        "coord",
			Attestation: waitauthority.Attestation{Level: waitauthority.AttestAgent, Via: waitauthority.ViaApplyWait},
		}
		ceilDec.ReceiptID = agentOptRcpt.ReceiptID
		ceilSnap.Receipts[agentOptRcpt.ReceiptID] = &agentOptRcpt
		nonHumanDecSusp := *susp
		nonHumanDecSusp.HumanOnly = false
		nonHumanDecSusp.Critical = false
		nonHumanDecSusp.ClassN = 3
		nonHumanDecSusp.ObligationIDs = nil
		if _, err := rpcValidateV2AuthReceipt(nonHumanDecSusp, ceilSnap, &agentOptRcpt, baseNow.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "requires human operator receipt") {
			t.Fatalf("option ActionClass > AutonomyLevelCeiling did not force human-only check: %v", err)
		}

		emptyTarget := *fakeDecRcpt
		emptyTarget.TargetRef = ""
		if _, err := rpcValidateV2AuthReceipt(*susp, nil, &emptyTarget, baseNow.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "target_ref") {
			t.Fatalf("empty target_ref wildcarded bound target_ref: %v", err)
		}

		nonHumanSusp := *susp
		nonHumanSusp.HumanOnly = false
		nonHumanSusp.Critical = false
		nonHumanSusp.ClassN = 4
		comment := "extra"
		commentDig := waitauthority.SHA256Digest([]byte(comment))
		dialComment := *fakeDecRcpt
		dialComment.AuthMode = waitauthority.AuthModeDialAuto
		dialComment.ChoiceTag = "option_with_comment"
		dialComment.CommentPresent = true
		dialComment.CommentText = &comment
		dialComment.CommentDigest = &commentDig
		dialComment.Chooser.Attestation.Level = waitauthority.AttestAgent
		if _, err := rpcValidateV2AuthReceipt(nonHumanSusp, nil, &dialComment, baseNow.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "dial_auto auth_mode requires choice_tag=option") {
			t.Fatalf("dial_auto accepted non-option choice_tag: %v", err)
		}

		legacyMode := *fakeDecRcpt
		legacyMode.AuthMode = waitauthority.AuthModeLegacyParkedAnswer
		if _, err := rpcValidateV2AuthReceipt(nonHumanSusp, nil, &legacyMode, baseNow.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "unacceptable auth_mode") {
			t.Fatalf("V2-Auth accepted legacy_parked_answer auth_mode: %v", err)
		}

		// Exact obligation token matching in rpcArchiveMatchingInboxReceipts (obl-1@1 must NOT match obl-1@10).
		archiveDir := filepath.Join(t.TempDir(), "receipts")
		f1, err := rpcWriteInboxReceipt(archiveDir, rpcInboxReceiptEnvelope{
			Kind:   "obligation_receipt",
			BeadID: "b-1",
			Obligation: &waitauthority.ObligationRecord{
				ObligationID: "obl-111111111111",
				Version:      1,
				BeadID:       "b-1",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		f10, err := rpcWriteInboxReceipt(archiveDir, rpcInboxReceiptEnvelope{
			Kind:   "obligation_receipt",
			BeadID: "b-1",
			Obligation: &waitauthority.ObligationRecord{
				ObligationID: "obl-111111111111",
				Version:      10,
				BeadID:       "b-1",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		rpcArchiveMatchingInboxReceipts(archiveDir, oblSusp, rpcVerifiedReceipt{ReceiptID: "obl-111111111111@10"})
		if _, err := os.Stat(filepath.Join(archiveDir, "done", f10)); err != nil {
			t.Fatalf("expected obl@10 archived, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(archiveDir, f1)); err != nil {
			t.Fatalf("substring collision mistakenly archived obl@1: %v", err)
		}
	})
}

func rpcSum256(s string) [32]byte {
	var out [32]byte
	h := waitauthority.SHA256Digest([]byte(s))
	raw, _ := strings.CutPrefix(h, "sha256:")
	for i := 0; i < 32 && 2*i+1 < len(raw); i++ {
		var b byte
		_, _ = fmt.Sscanf(raw[2*i:2*i+2], "%02x", &b)
		out[i] = b
	}
	return out
}
