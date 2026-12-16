package waitauthority

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// All fixtures are synthetic. Command strings are never executed.
var (
	boardCmdA = []byte("sample-tool check --mode=old")
	boardCmdB = []byte("sample-tool check --mode=new")
)

const (
	boardTask    = "sample-1"
	boardOblA    = "obl-000000000001"
	boardOblB    = "obl-000000000002"
	boardDecQ    = "dec-000000000001"
	boardChannel = "board-op-1"
)

func boardKey(label string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("board-report-test-key:" + label))
	return ed25519.NewKeyFromSeed(seed[:])
}

type boardChanSpec struct {
	id, principal string
	priv          ed25519.PrivateKey
	enabled       bool
}

func boardPolicyJSON(t *testing.T, gen uint64, chans []boardChanSpec, certifier ed25519.PrivateKey) []byte {
	t.Helper()
	pub := func(k ed25519.PrivateKey) (string, string) {
		p := k.Public().(ed25519.PublicKey)
		return base64.StdEncoding.EncodeToString(p), SHA256Digest(p)
	}
	var cs []map[string]any
	for _, c := range chans {
		k, fp := pub(c.priv)
		cs = append(cs, map[string]any{
			"channel_id": c.id, "principal": c.principal, "ed25519_public_key": k, "fingerprint": fp,
			"not_before": "2026-01-01T00:00:00Z", "not_after": "2027-01-01T00:00:00Z", "enabled": c.enabled,
		})
	}
	doc := map[string]any{
		"profile": BoardReportProfile, "scope": "human_command_report",
		"installation_id": testInstallID, "history_lineage": testInstallID, "generation": gen, "channels": cs,
	}
	if certifier != nil {
		k, fp := pub(certifier)
		doc["import_certifiers"] = []map[string]any{{"certifier_id": "owner-cutover-1", "ed25519_public_key": k, "fingerprint": fp}}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type boardPolicyBox struct {
	mu sync.Mutex
	p  *BoardReportPolicy
}

func (b *boardPolicyBox) BoardReportPolicy(context.Context) (*BoardReportPolicy, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.p == nil {
		return nil, errBoardPolicyDisabled
	}
	return b.p, nil
}

func (b *boardPolicyBox) set(t *testing.T, raw []byte) {
	t.Helper()
	p, err := ParseBoardReportPolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.p = p
	b.mu.Unlock()
}

// boardMemBackend adds core rows and a commit log to MemoryStore.
type boardMemBackend struct {
	*MemoryStore
	mu          sync.Mutex
	core        map[string]BoardCoreView
	commits     map[uint64]BoardCommitEvidence
	cutoverPos  uint64
	cutoverRoot string
	coreReads   atomic.Int64
}

func (b *boardMemBackend) RunBoardTx(ctx context.Context, fn func(StoreTx, BoardPresentationReader) error) error {
	return b.RunTx(ctx, func(tx StoreTx) error { return fn(tx, b) })
}

func (b *boardMemBackend) BoardCoreView(_ context.Context, id string) (BoardCoreView, bool, error) {
	b.coreReads.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.core[id]
	return v, ok, nil
}

func (b *boardMemBackend) BoardCommitAt(_ context.Context, pos uint64) (BoardCommitEvidence, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ev, ok := b.commits[pos]
	return ev, ok, nil
}

func (b *boardMemBackend) BoardCutoverAnchor(context.Context) (uint64, string, error) {
	return b.cutoverPos, b.cutoverRoot, nil
}

func (b *boardMemBackend) setCore(id, status, digest string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v := b.core[id]
	v.Status, v.CoreDigest = status, digest
	b.core[id] = v
}

type recordingWitness struct {
	*InMemoryWitness
	b *boardMemBackend
}

func (w recordingWitness) AppendCommit(ctx context.Context, rec WitnessCommitRecord) (WitnessAttestation, error) {
	att, err := w.InMemoryWitness.AppendCommit(ctx, rec)
	if err == nil {
		w.b.mu.Lock()
		w.b.commits[rec.CommitPos] = BoardCommitEvidence{Operation: rec.Operation, PrevStateRoot: rec.PrevStateRoot, NewStateRoot: rec.NewStateRoot}
		w.b.mu.Unlock()
	}
	return att, err
}

type boardFixture struct {
	t       *testing.T
	ctx     context.Context
	eng     *Engine
	store   *boardMemBackend
	clock   *FixedClock
	policy  *boardPolicyBox
	signer  ed25519.PrivateKey
	verify  *atomic.Int64
	coreDig string
}

var boardT0 = time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

func boardOperator() IngressContext { return tierCOperatorIngress(boardChannel) }

func newBoardFixtureFromSnapshot(t *testing.T, snap *StateSnapshot, withPolicy bool) *boardFixture {
	t.Helper()
	b := &boardMemBackend{MemoryStore: NewMemoryStore(snap), core: map[string]BoardCoreView{}, commits: map[uint64]BoardCommitEvidence{}}
	raw, err := MarshalSnapshotDeterministic(snap)
	if err != nil {
		t.Fatal(err)
	}
	b.cutoverPos, b.cutoverRoot = snap.Meta.CommitPos, SHA256Digest(raw)
	w, err := NewInMemoryWitness(snap)
	if err != nil {
		t.Fatal(err)
	}
	f := &boardFixture{t: t, ctx: context.Background(), store: b, clock: NewFixedClock(boardT0), policy: &boardPolicyBox{},
		signer: boardKey("signer-1"), verify: &atomic.Int64{}, coreDig: SHA256Digest([]byte("core-v1"))}
	cfg := EngineConfig{VerifyCalls: f.verify}
	if withPolicy {
		f.policy.set(t, boardPolicyJSON(t, 4, []boardChanSpec{{boardChannel, "operator", f.signer, true}}, boardKey("certifier-1")))
		cfg.BoardReportPolicy = f.policy
	}
	f.eng, err = NewEngine(cfg, b, recordingWitness{w, b}, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	for id, bead := range snap.Beads {
		b.core[id] = BoardCoreView{Status: string(bead.Status), Incarnation: bead.Incarnation, CoreDigest: f.coreDig}
	}
	return f
}

func boardSeed() *StateSnapshot {
	snap := NewStateSnapshot(InstallationMeta{
		InstallationID: testInstallID, HistoryLineage: testInstallID, Mode: AuthorityGradeAuthoritativeV2,
		MinVersion: ProtocolVersion, Epoch: 1, FenceTerm: 1, Barrier: BarrierActive,
	})
	snap.Beads[boardTask] = defaultTaskBead(boardTask, BeadStatusNeedsMe)
	return snap
}

// newBoardFixture registers command A and publishes its paired choice Q.
func newBoardFixture(t *testing.T, withPolicy bool) *boardFixture {
	t.Helper()
	f := newBoardFixtureFromSnapshot(t, boardSeed(), withPolicy)
	f.register(boardOblA, boardCmdA)
	f.publish(boardDecQ, 1)
	return f
}

func (f *boardFixture) register(id string, cmd []byte) {
	f.t.Helper()
	if _, perr := f.eng.RegisterObligation(f.ctx, RegisterObligationRequest{FenceTerm: 1, Ingress: boardOperator(),
		ObligationID: id, BeadID: boardTask, Issuer: "coordinator", TargetRef: "target-a", CommandDigest: SHA256Digest(cmd)}); perr != nil {
		f.t.Fatalf("register %s: %v", id, perr)
	}
}

func (f *boardFixture) publish(id string, rev int) {
	f.t.Helper()
	if _, perr := f.eng.PublishDecision(f.ctx, PublishDecisionRequest{FenceTerm: 1, Ingress: boardOperator(),
		DecisionID: id, Rev: rev, BeadID: boardTask, TargetRef: "target-a", TargetAttempt: 1,
		AuthDigest: SHA256Digest([]byte("terms")), OwnerActor: "coordinator", AllowedTextMode: "comment_only", HumanOnly: true, Class: 5}); perr != nil {
		f.t.Fatalf("publish %s: %v", id, perr)
	}
}

func (f *boardFixture) arm(obl string, cmd []byte) (*BoardWaitRecord, *ProtocolError) {
	return f.eng.ArmBoardWait(f.ctx, ArmBoardWaitRequest{FenceTerm: 1, Ingress: boardOperator(), TaskID: boardTask,
		ObligationID: obl, ObligationVersion: 1, DecisionID: boardDecQ, DecisionRev: 1, Command: cmd, Actor: "storage-owner"})
}

func (f *boardFixture) mustArm() *BoardWaitRecord {
	f.t.Helper()
	w, perr := f.arm(boardOblA, boardCmdA)
	if perr != nil {
		f.t.Fatalf("arm: %v", perr)
	}
	return w
}

func (f *boardFixture) present(in IngressContext) (*BoardWaitPresentation, *ProtocolError) {
	return f.eng.PresentBoardWait(f.ctx, 1, in, boardOblA, 1)
}

func (f *boardFixture) issue(in IngressContext, sel BoardReportSelection, attempted []byte, outcome, summary string) (*BoardReportChallenge, *ProtocolError) {
	return f.eng.IssueBoardReportChallenge(f.ctx, IssueBoardReportChallengeRequest{FenceTerm: 1, Ingress: in,
		OperatorChannelID: boardChannel, Selection: sel, AttemptedCommand: attempted, Outcome: outcome, Summary: summary,
		HumanReportedAt: f.clock.mustNow().Add(-5 * time.Second)})
}

func (c *FixedClock) mustNow() time.Time { n, _ := c.Now(); return n }

func (f *boardFixture) sign(priv ed25519.PrivateKey, chg *BoardReportChallenge) []byte {
	f.t.Helper()
	pre, perr := chg.SigningInput().ValidateAndBuildPreimage()
	if perr != nil {
		f.t.Fatal(perr)
	}
	return ed25519.Sign(priv, pre)
}

func (f *boardFixture) commit(in IngressContext, chg *BoardReportChallenge, body BoardReportBody, sig []byte) (*CommitBoardReportResponse, *ProtocolError) {
	return f.eng.CommitBoardReport(f.ctx, CommitBoardReportRequest{FenceTerm: 1, Ingress: in, ChallengeID: chg.ChallengeID,
		Body: body, HumanReportedAt: chg.HumanReportedAt, Signature: sig})
}

func (f *boardFixture) presented() BoardReportSelection {
	f.t.Helper()
	p, perr := f.present(boardOperator())
	if perr != nil {
		f.t.Fatalf("present: %v", perr)
	}
	if p.Command != string(boardCmdA) {
		f.t.Fatalf("displayed command %q", p.Command)
	}
	return p.Selection
}

func wantReason(t *testing.T, perr *ProtocolError, reason string) {
	t.Helper()
	if perr == nil {
		t.Fatalf("expected refusal %q, got success", reason)
	}
	if got, _ := perr.Details["reason"].(string); got != reason {
		t.Fatalf("expected reason %q, got %v (%v)", reason, got, perr)
	}
}

func wantCode(t *testing.T, perr *ProtocolError, code Code) {
	t.Helper()
	if perr == nil || perr.Code != code {
		t.Fatalf("expected %s, got %v", code, perr)
	}
}

func TestBoardReportBodyDigestVector(t *testing.T) {
	if got := SHA256Digest(boardCmdA); got != "sha256:b60ebe28bff0b9875712607799600ba6c9da148370035389e55ff22d0b0a0997" {
		t.Fatalf("command A digest %s", got)
	}
	if got := SHA256Digest(boardCmdB); got != "sha256:9c361f4e9bed42881e91418e68b6f0d1217a42f8a60ccd1df29d342ab523f849" {
		t.Fatalf("command B digest %s", got)
	}
	body := BoardReportBody{
		Selection: BoardReportSelection{
			InstallationID: "inst-test", HistoryLineage: "line-test", Epoch: 1, FenceTerm: 3,
			TaskID: "sample-1", Incarnation: 2, Status: "needs_me", WaitRev: 11,
			ObligationID: "obl-000000000001", ObligationVersion: 1, CreatedCommitPos: 7,
			TargetRef: "target-a", AttemptRef: "attempt-a", CommandDigest: SHA256Digest(boardCmdA),
			DecisionID: "dec-000000000001", DecisionRev: 2, Origin: "native",
			OriginAnchor: "sha256:" + strings.Repeat("a", 64),
		},
		AttemptedCommandDigest: SHA256Digest(boardCmdA), PolicyGeneration: 4, Outcome: "failure", Summary: "unknown mode",
	}
	got, err := body.Digest()
	if err != nil || got != "sha256:6b2a79879fb92d360aa7475804c558b21f407072b333b5e6587f89045c613ab4" {
		t.Fatalf("body digest %s, %v", got, err)
	}
}

func TestBoardReportPolicyParsing(t *testing.T) {
	signer := boardKey("signer-1")
	good := boardPolicyJSON(t, 4, []boardChanSpec{{boardChannel, "operator", signer, true}}, nil)
	if _, err := ParseBoardReportPolicy(good); err != nil {
		t.Fatal(err)
	}
	bad := map[string][]byte{
		"unknown member":              []byte(strings.Replace(string(good), `"generation"`, `"wildcard":true,"generation"`, 1)),
		"duplicate":                   []byte(strings.Replace(string(good), `"generation":4`, `"generation":4,"generation":5`, 1)),
		"fingerprint":                 []byte(strings.Replace(string(good), SHA256Digest(signer.Public().(ed25519.PublicKey)), SHA256Digest([]byte("x")), 1)),
		"key reuse":                   boardPolicyJSON(t, 4, []boardChanSpec{{boardChannel, "operator", signer, true}, {"board-op-2", "operator", signer, true}}, nil),
		"certifier reuses report key": boardPolicyJSON(t, 4, []boardChanSpec{{boardChannel, "operator", signer, true}}, signer),
		"generation 0":                boardPolicyJSON(t, 0, []boardChanSpec{{boardChannel, "operator", signer, true}}, nil),
		"wrong scope":                 []byte(strings.Replace(string(good), "human_command_report", "human_choice", 1)),
	}
	for name, raw := range bad {
		if _, err := ParseBoardReportPolicy(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := BoardReportPolicyFile(path).BoardReportPolicy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o620); err != nil {
		t.Fatal(err)
	}
	if _, err := BoardReportPolicyFile(path).BoardReportPolicy(context.Background()); err == nil {
		t.Fatal("group-writable policy accepted")
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := BoardReportPolicyFile(link).BoardReportPolicy(context.Background()); err == nil {
		t.Fatal("symlinked policy accepted")
	}
	if _, err := BoardReportPolicyFile("").BoardReportPolicy(context.Background()); err == nil {
		t.Fatal("empty path accepted")
	}
}

func TestBoardReportDisabledByDefault(t *testing.T) {
	f := newBoardFixture(t, false)
	before := f.store.Snapshot()
	f.store.ResetProtectedLookups()
	sel := BoardReportSelection{ObligationID: boardOblA, ObligationVersion: 1, CommandDigest: SHA256Digest(boardCmdA)}
	_, perr := f.arm(boardOblA, boardCmdA)
	wantCode(t, perr, CodeUnsupportedAuthority)
	_, perr = f.present(boardOperator())
	wantCode(t, perr, CodeUnsupportedAuthority)
	_, perr = f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	wantCode(t, perr, CodeUnsupportedAuthority)
	_, perr = f.eng.CommitBoardReport(f.ctx, CommitBoardReportRequest{FenceTerm: 1, Ingress: boardOperator(), ChallengeID: "chg-000000000001",
		Signature: make([]byte, ed25519.SignatureSize)})
	wantCode(t, perr, CodeUnsupportedAuthority)
	// Unauthenticated or same-UID worker callers get the sanitized refusal first.
	_, perr = f.issue(tierAUnentitledIngress(false), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	assertGenericSanitized403(t, perr)
	_, perr = f.issue(tierAUnentitledIngress(true), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	assertGenericSanitized403(t, perr)
	if f.store.TotalProtectedLookups() != 0 || f.store.coreReads.Load() != 0 || !f.store.Snapshot().Equal(before) {
		t.Fatal("disabled reporting read protected state or changed the store")
	}
	// The design's offline backend without core access is also disabled.
	eng, _, _, _, _ := newTestEngineWithBeads(t, CustodyConfig{}, boardT0, defaultTaskBead(boardTask, BeadStatusNeedsMe))
	eng.boardPolicySource = f.policy
	f.policy.set(t, boardPolicyJSON(t, 4, []boardChanSpec{{boardChannel, "operator", f.signer, true}}, nil))
	if _, perr := eng.ArmBoardWait(f.ctx, ArmBoardWaitRequest{FenceTerm: 1, Ingress: boardOperator(), TaskID: boardTask,
		ObligationID: boardOblA, ObligationVersion: 1, DecisionID: boardDecQ, DecisionRev: 1, Command: boardCmdA}); perr == nil || perr.Code != CodeUnsupportedAuthority {
		t.Fatalf("store without core access: %v", perr)
	}
}

// boardUntouched asserts that nothing outside the report's own rows changed.
func boardUntouched(t *testing.T, before, after *StateSnapshot) {
	t.Helper()
	for name, pair := range map[string][2]any{
		"beads": {before.Beads, after.Beads}, "decisions": {before.Decisions, after.Decisions},
		"receipts": {before.Receipts, after.Receipts}, "targets": {before.Targets, after.Targets},
		"deliveries": {before.Deliveries, after.Deliveries}, "effect_slots": {before.EffectSlots, after.EffectSlots},
		"outbox": {before.Outbox, after.Outbox}, "submissions": {before.Submissions, after.Submissions},
		"challenges": {before.Challenges, after.Challenges}, "direct_closes": {before.DirectCloses, after.DirectCloses},
	} {
		a, _ := json.Marshal(pair[0])
		b, _ := json.Marshal(pair[1])
		if string(a) != string(b) {
			t.Fatalf("report changed %s", name)
		}
	}
}

func TestBoardReportRecordsOutcomeWithoutAnsweringChoice(t *testing.T) {
	for _, outcome := range []string{BoardOutcomeFailure, BoardOutcomeSuccess} {
		t.Run(outcome, func(t *testing.T) {
			f := newBoardFixture(t, true)
			w := f.mustArm()
			if w.Selection.Origin != BoardOriginNative || w.WaitRev != 1 || w.Selection.AttemptRef != "1" {
				t.Fatalf("armed head %+v", w)
			}
			sel := f.presented()
			chg, perr := f.issue(boardOperator(), sel, boardCmdA, outcome, "unknown mode")
			if perr != nil {
				t.Fatal(perr)
			}
			if !chg.ExpiresAt.Equal(chg.IssuedAt.Add(5*time.Minute)) || chg.Body.PolicyGeneration != 4 {
				t.Fatalf("challenge %+v", chg)
			}
			before := f.store.Snapshot()
			auditBefore := len(before.Audit)
			resp, perr := f.commit(boardOperator(), chg, chg.Body, f.sign(f.signer, chg))
			if perr != nil {
				t.Fatal(perr)
			}
			after := f.store.Snapshot()
			boardUntouched(t, before, after)
			obl := after.Obligations[boardOblA]
			if obl.State != ObligationResolved || obl.ReportedOutcomeDigest != chg.BodyDigest || obl.Reporter == nil || obl.Reporter.Name != "operator" {
				t.Fatalf("obligation %+v", obl)
			}
			if resp.Stored.Body.Outcome != outcome || resp.Stored.ExecutionVerified || len(after.BoardReports) != 1 {
				t.Fatalf("report %+v", resp.Stored)
			}
			head := after.BoardWaits[BoardWaitKey(boardOblA, 1)]
			if head.State != BoardWaitReported || head.WaitRev != 2 {
				t.Fatalf("head %+v", head)
			}
			q := after.Decisions[DecisionKey(boardDecQ, 1)]
			if q.State != DecisionOpen || q.ReceiptID != "" || after.Beads[boardTask].Status != BeadStatusNeedsMe ||
				after.Beads[boardTask].ActiveDecisionID != boardDecQ {
				t.Fatalf("choice or status changed: %+v %+v", q, after.Beads[boardTask])
			}
			if n := len(after.Audit) - auditBefore; n != 1 || after.Audit[auditBefore].Operation != OperationBoardReport ||
				after.Audit[auditBefore].Reason != BoardReportProfile {
				t.Fatalf("audit delta %d %+v", n, after.Audit[auditBefore:])
			}
			if !after.BoardChallenges[chg.ChallengeID].Spent || f.verify.Load() != 1 {
				t.Fatal("nonce not spent exactly once")
			}

			// Replay of the same signed submission: spent, not applied again.
			snap := f.store.Snapshot()
			_, perr = f.commit(boardOperator(), chg, chg.Body, f.sign(f.signer, chg))
			wantCode(t, perr, CodeNonceSpent)
			// A fresh challenge cannot replace the recorded result.
			_, perr = f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeSuccess, "retry")
			wantReason(t, perr, "already_reported")
			if !f.store.Snapshot().Equal(snap) {
				t.Fatal("refused replay changed state")
			}
		})
	}
}

func TestBoardReportRefusesTextOnlyAndAmbiguousWaits(t *testing.T) {
	// Text-only: the task carries no structured obligation at all.
	f := newBoardFixtureFromSnapshot(t, boardSeed(), true)
	f.publish(boardDecQ, 1)
	_, perr := f.arm(boardOblA, boardCmdA)
	wantReason(t, perr, "no_verifiable_occurrence")
	if perr.Message != NoVerifiableOccurrenceMessage {
		t.Fatalf("message %q", perr.Message)
	}

	// Two pending commands (even with identical text): no "last RUN wins".
	f = newBoardFixture(t, true)
	f.register(boardOblB, boardCmdA)
	_, perr = f.arm(boardOblA, boardCmdA)
	wantReason(t, perr, "ambiguous_pairing")

	// No open choice.
	f = newBoardFixtureFromSnapshot(t, boardSeed(), true)
	f.register(boardOblA, boardCmdA)
	_, perr = f.arm(boardOblA, boardCmdA)
	wantReason(t, perr, "ambiguous_pairing")

	// Command bytes that do not match the registration.
	f = newBoardFixture(t, true)
	_, perr = f.arm(boardOblA, boardCmdB)
	wantReason(t, perr, "command_bytes_mismatch")
	_, perr = f.arm(boardOblA, []byte("sample-tool\ncheck"))
	wantReason(t, perr, "command_not_displayable")

	// Never re-armed.
	f.mustArm()
	_, perr = f.arm(boardOblA, boardCmdA)
	wantReason(t, perr, "already_armed")
}

func TestBoardReportRefusesImportedOccurrenceWithoutCertificate(t *testing.T) {
	snap := boardSeed()
	snap.Meta.CommitPos = 9
	snap.Beads[boardTask].ActiveDecisionID = boardDecQ
	snap.Obligations[boardOblA] = &ObligationRecord{ObligationID: boardOblA, Version: 1, BeadID: boardTask, BeadIncarnation: 1,
		Kind: "human_command", State: ObligationPending, Issuer: "coordinator", TargetRef: "target-a",
		CommandDigest: SHA256Digest(boardCmdA), CreatedAt: boardT0.Add(-time.Hour), CreatedCommitPos: 7}
	snap.Decisions[DecisionKey(boardDecQ, 1)] = &DecisionRecord{DecisionID: boardDecQ, Rev: 1, BeadID: boardTask, BeadIncarnation: 1,
		TargetRef: "target-a", TargetAttempt: 1, AuthDigest: SHA256Digest([]byte("terms")), State: DecisionOpen,
		CreatedAt: boardT0.Add(-time.Hour), OwnerActor: "coordinator", AllowedTextMode: "comment_only"}
	// Even an audit row copied across the import is not native evidence.
	snap.Audit = append(snap.Audit, AuditEntry{CommitPos: 7, Operation: "obligation.register", ObjectID: boardOblA, Outcome: "pending", RecordedAt: boardT0.Add(-time.Hour)})

	newF := func() *boardFixture { return newBoardFixtureFromSnapshot(t, snap.Clone(), true) }
	f := newF()
	_, perr := f.arm(boardOblA, boardCmdA)
	wantReason(t, perr, "no_verifiable_occurrence")

	certifier := boardKey("certifier-1")
	cert := func(f *boardFixture, mut func(*BoardImportCertificate)) *BoardImportCertificate {
		c := &BoardImportCertificate{
			Profile: BoardImportBindingProfile, CertifierID: "owner-cutover-1", Normalization: "none",
			Source: BoardImportSource{InstallationID: "inst-source", HistoryLineage: "line-source", StateRoot: SHA256Digest([]byte("src")),
				CommitPos: 8, TaskID: boardTask, Incarnation: 1, ObligationID: boardOblA, ObligationVersion: 1, CreatedCommitPos: 7,
				CommandDigest: SHA256Digest(boardCmdA), DecisionID: boardDecQ, DecisionRev: 1},
			Target: BoardImportTarget{InstallationID: testInstallID, HistoryLineage: testInstallID,
				CutoverCommitPos: f.store.cutoverPos, CutoverStateRoot: f.store.cutoverRoot, TaskID: boardTask, Incarnation: 1,
				ObligationID: boardOblA, ObligationVersion: 1, CreatedCommitPos: 7, DecisionID: boardDecQ, DecisionRev: 1},
		}
		if mut != nil {
			mut(c)
		}
		msg, err := c.SigningBytes()
		if err != nil {
			t.Fatal(err)
		}
		c.Signature = ed25519.Sign(certifier, msg)
		return c
	}
	armWith := func(f *boardFixture, c *BoardImportCertificate) (*BoardWaitRecord, *ProtocolError) {
		return f.eng.ArmBoardWait(f.ctx, ArmBoardWaitRequest{FenceTerm: 1, Ingress: boardOperator(), TaskID: boardTask,
			ObligationID: boardOblA, ObligationVersion: 1, DecisionID: boardDecQ, DecisionRev: 1, Command: boardCmdA, ImportCertificate: c})
	}
	for name, mut := range map[string]func(*BoardImportCertificate){
		"cutover root":      func(c *BoardImportCertificate) { c.Target.CutoverStateRoot = SHA256Digest([]byte("other")) },
		"other incarnation": func(c *BoardImportCertificate) { c.Target.Incarnation = 2 },
		"other command":     func(c *BoardImportCertificate) { c.Source.CommandDigest = SHA256Digest(boardCmdB) },
		"normalized":        func(c *BoardImportCertificate) { c.Normalization = "trim" },
		"missing source":    func(c *BoardImportCertificate) { c.Source.CreatedCommitPos = 0 },
	} {
		f := newF()
		_, perr := armWith(f, cert(f, mut))
		wantReason(t, perr, "no_verifiable_occurrence")
		_ = name
	}
	f = newF()
	forged := cert(f, nil)
	forged.Signature = ed25519.Sign(boardKey("not-the-certifier"), []byte("x"))
	_, perr = armWith(f, forged)
	wantReason(t, perr, "no_verifiable_occurrence")

	// One certified binding is accepted and reported on a new target challenge.
	f = newF()
	w, perr := armWith(f, cert(f, nil))
	if perr != nil {
		t.Fatal(perr)
	}
	if w.Selection.Origin != BoardOriginImport || w.ImportSourceKey == "" {
		t.Fatalf("head %+v", w)
	}
	chg, perr := f.issue(boardOperator(), f.presented(), boardCmdA, BoardOutcomeFailure, "unknown mode")
	if perr != nil {
		t.Fatal(perr)
	}
	if _, perr := f.commit(boardOperator(), chg, chg.Body, f.sign(f.signer, chg)); perr != nil {
		t.Fatal(perr)
	}
}

func TestBoardReportRefusesStaleSelections(t *testing.T) {
	cases := map[string]func(f *boardFixture){
		"note edited":  func(f *boardFixture) { f.store.setCore(boardTask, "needs_me", SHA256Digest([]byte("core-v2"))) },
		"status moved": func(f *boardFixture) { f.store.setCore(boardTask, "in_progress", f.coreDig) },
		"reopened incarnation": func(f *boardFixture) {
			f.store.mu.Lock()
			v := f.store.core[boardTask]
			v.Incarnation = 2
			f.store.core[boardTask] = v
			f.store.mu.Unlock()
		},
		"sibling command": func(f *boardFixture) { f.register(boardOblB, boardCmdB) },
		"retired": func(f *boardFixture) {
			if _, perr := f.eng.RetireBoardWait(f.ctx, 1, boardOperator(), boardOblA, 1, "storage-owner"); perr != nil {
				f.t.Fatal(perr)
			}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newBoardFixture(t, true)
			f.mustArm()
			sel := f.presented()
			chg, perr := f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
			if perr != nil {
				t.Fatal(perr)
			}
			mutate(f)
			snap := f.store.Snapshot()
			_, perr = f.commit(boardOperator(), chg, chg.Body, f.sign(f.signer, chg))
			if perr == nil {
				t.Fatal("stale challenge redeemed")
			}
			_, perr = f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
			if perr == nil {
				t.Fatal("stale selection issued")
			}
			after := f.store.Snapshot()
			if !after.Equal(snap) || after.Obligations[boardOblA].State != ObligationPending {
				t.Fatal("refusal changed state")
			}
		})
	}

	// A selection whose wait revision differs is refused even when every other
	// member matches (no rebinding by text).
	f := newBoardFixture(t, true)
	f.mustArm()
	sel := f.presented()
	sel.WaitRev++
	_, perr := f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	wantReason(t, perr, "stale_selection")
}

func TestBoardReportRefusesSubstitutionAndGenericRoutes(t *testing.T) {
	f := newBoardFixture(t, true)
	f.mustArm()
	sel := f.presented()

	// Operator says only B was attempted: no report for A.
	_, perr := f.issue(boardOperator(), sel, boardCmdB, BoardOutcomeSuccess, "worked")
	wantReason(t, perr, "attempted_command_mismatch")
	for _, tc := range []struct{ outcome, summary, reason string }{
		{"", "x", "invalid_outcome"}, {"ok", "x", "invalid_outcome"}, {"resolved", "x", "invalid_outcome"}, {"abandoned", "x", "invalid_outcome"},
		{BoardOutcomeFailure, "  ", "invalid_summary"}, {BoardOutcomeFailure, "line\nline", "invalid_summary"},
		{BoardOutcomeFailure, strings.Repeat("x", 513), "invalid_summary"}, {BoardOutcomeFailure, "rtl‮override", "invalid_summary"},
	} {
		_, perr := f.issue(boardOperator(), sel, boardCmdA, tc.outcome, tc.summary)
		wantReason(t, perr, tc.reason)
	}

	chg, perr := f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	if perr != nil {
		t.Fatal(perr)
	}
	sig := f.sign(f.signer, chg)
	snap := f.store.Snapshot()
	// Modified result with the old signature.
	altered := chg.Body
	altered.Outcome = BoardOutcomeSuccess
	_, perr = f.commit(boardOperator(), chg, altered, sig)
	wantReason(t, perr, "operator_proof_payload_mismatch")
	// Wrong key over the right payload.
	_, perr = f.commit(boardOperator(), chg, chg.Body, f.sign(boardKey("intruder"), chg))
	wantReason(t, perr, "operator_proof_payload_mismatch")
	// Unsigned submission: refused before lookup.
	f.store.ResetProtectedLookups()
	_, perr = f.commit(boardOperator(), chg, chg.Body, nil)
	assertGenericSanitized403(t, perr)
	if f.store.TotalProtectedLookups() != 0 {
		t.Fatal("unsigned submission performed a protected lookup")
	}
	// Generic digest-only command report routes cannot redeem a Board wait.
	_, perr = f.eng.IssueChallenge(f.ctx, IssueChallengeRequest{FenceTerm: 1, Ingress: boardOperator(), Scope: ScopeHumanCommandReport,
		ObligationID: boardOblA, ObligationVersion: 1, CommandDisposition: "resolved", ReportedOutcomeText: "ok"})
	if perr == nil {
		t.Fatal("generic challenge issued for a Board wait")
	}
	_, perr = f.eng.CommitCommandReport(f.ctx, CommitCommandReportRequest{FenceTerm: 1, Ingress: boardOperator(),
		ObligationID: boardOblA, ObligationVersion: 1, ChallengeID: chg.ChallengeID, ConfirmNonce: chg.Nonce,
		Disposition: "resolved", ReportedOutcomeDigest: chg.BodyDigest, HumanReportedAt: chg.HumanReportedAt,
		OperatorProof: &OperatorProof{OperatorChannelID: boardChannel, Algorithm: "ed25519", Signature: sig}})
	if perr == nil {
		t.Fatal("generic report redeemed a Board wait")
	}
	if !f.store.Snapshot().Equal(snap) {
		t.Fatal("refusals changed state")
	}
	// The untouched original still commits.
	if _, perr := f.commit(boardOperator(), chg, chg.Body, sig); perr != nil {
		t.Fatal(perr)
	}
}

func TestBoardReportExpiryRevocationAndPolicyRollback(t *testing.T) {
	f := newBoardFixture(t, true)
	f.mustArm()
	sel := f.presented()
	chg, perr := f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	if perr != nil {
		t.Fatal(perr)
	}
	sig := f.sign(f.signer, chg)
	f.clock.Set(chg.ExpiresAt) // equality is expired
	_, perr = f.commit(boardOperator(), chg, chg.Body, sig)
	wantCode(t, perr, CodeNonceExpired)

	// Revocation (new generation) after issuance fails the old challenge.
	f = newBoardFixture(t, true)
	f.mustArm()
	sel = f.presented()
	chg, perr = f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	if perr != nil {
		t.Fatal(perr)
	}
	sig = f.sign(f.signer, chg)
	f.policy.set(t, boardPolicyJSON(t, 5, []boardChanSpec{{boardChannel, "operator", f.signer, false}}, nil))
	_, perr = f.commit(boardOperator(), chg, chg.Body, sig)
	wantReason(t, perr, "stale_selection")
	// Restoring the older policy file is a rollback once generation 5 is
	// recorded; issue at 5 is refused because the channel is disabled.
	_, perr = f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	assertGenericSanitized403(t, perr)
	f.policy.set(t, boardPolicyJSON(t, 6, []boardChanSpec{{"board-op-2", "operator", boardKey("signer-2"), true}, {boardChannel, "operator", f.signer, true}}, nil))
	chg2, perr := f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	if perr != nil {
		t.Fatal(perr)
	}
	f.policy.set(t, boardPolicyJSON(t, 4, []boardChanSpec{{boardChannel, "operator", f.signer, true}}, nil))
	_, perr = f.commit(boardOperator(), chg2, chg2.Body, f.sign(f.signer, chg2))
	wantReason(t, perr, "policy_generation_rollback")
	_, perr = f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	wantReason(t, perr, "policy_generation_rollback")
	if f.store.Snapshot().Obligations[boardOblA].State != ObligationPending {
		t.Fatal("refused report resolved the obligation")
	}
}

func TestBoardReportConcurrentConflictingSubmissions(t *testing.T) {
	f := newBoardFixture(t, true)
	f.mustArm()
	sel := f.presented()
	fail, perr := f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	if perr != nil {
		t.Fatal(perr)
	}
	ok, perr := f.issue(boardOperator(), sel, boardCmdA, BoardOutcomeSuccess, "passed")
	if perr != nil {
		t.Fatal(perr)
	}
	sigs := map[string][]byte{fail.ChallengeID: f.sign(f.signer, fail), ok.ChallengeID: f.sign(f.signer, ok)}
	var (
		wg   sync.WaitGroup
		wins atomic.Int64
	)
	for i := 0; i < 16; i++ {
		chg := fail
		if i%2 == 1 {
			chg = ok
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, perr := f.commit(boardOperator(), chg, chg.Body, sigs[chg.ChallengeID]); perr == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	after := f.store.Snapshot()
	if wins.Load() != 1 || len(after.BoardReports) != 1 {
		t.Fatalf("wins=%d reports=%d", wins.Load(), len(after.BoardReports))
	}
	var spent int
	for _, c := range after.BoardChallenges {
		if c.Spent {
			spent++
		}
	}
	rep := after.BoardReports[BoardWaitKey(boardOblA, 1)]
	if spent != 1 || !after.BoardChallenges[rep.ChallengeID].Spent {
		t.Fatalf("losing challenge consumed or winner unspent (spent=%d)", spent)
	}
	if after.Decisions[DecisionKey(boardDecQ, 1)].State != DecisionOpen {
		t.Fatal("choice answered")
	}
}

func TestBoardReportUnauthorizedAndCarrierProjection(t *testing.T) {
	f := newBoardFixture(t, true)
	f.mustArm()
	sel := f.presented()
	f.store.ResetProtectedLookups()
	before := f.store.Snapshot()
	shared := tierAUnentitledIngress(true)
	shared.CallerAssertedActor = "operator" // by=operator from a shared UID
	tap := boardOperator()
	tap.IngressMechanism = MechTap
	remote := boardOperator()
	remote.RemoteDeviceID = "phone-1"
	for name, in := range map[string]IngressContext{
		"unauthenticated": tierAUnentitledIngress(false), "shared uid": shared, "tap": tap, "remote device": remote,
	} {
		if _, perr := f.issue(in, sel, boardCmdA, BoardOutcomeFailure, "unknown mode"); perr == nil || perr.Code != CodeNotAuthorized || len(perr.Details) != 0 {
			t.Fatalf("%s: %v", name, perr)
		}
		if _, perr := f.present(in); perr == nil || perr.Code != CodeNotAuthorized {
			t.Fatalf("%s present: %v", name, perr)
		}
		if _, perr := f.eng.ArmBoardWait(f.ctx, ArmBoardWaitRequest{FenceTerm: 1, Ingress: in, TaskID: boardTask, ObligationID: boardOblA,
			ObligationVersion: 1, DecisionID: boardDecQ, DecisionRev: 1, Command: boardCmdA}); perr == nil || perr.Code != CodeNotAuthorized {
			t.Fatalf("%s arm: %v", name, perr)
		}
	}
	// A carrier with no rich-read grant cannot read the selection or arm.
	carrier := tierBCarrierIngress(boardChannel, false)
	if _, perr := f.present(carrier); perr == nil {
		t.Fatal("carrier read the selection")
	}
	if f.store.TotalProtectedLookups() != 0 || !f.store.Snapshot().Equal(before) {
		t.Fatal("unauthorized callers reached protected state")
	}
	// The carrier may relay a signed submission; failures are sanitized and
	// success yields only the minimal acknowledgement.
	chg, perr := f.issue(carrier, sel, boardCmdA, BoardOutcomeFailure, "unknown mode")
	if perr != nil {
		t.Fatal(perr)
	}
	_, perr = f.commit(carrier, chg, chg.Body, f.sign(boardKey("intruder"), chg))
	assertGenericSanitized403(t, perr)
	stale := sel
	stale.WaitRev = 9
	_, perr = f.issue(carrier, stale, boardCmdA, BoardOutcomeFailure, "unknown mode")
	assertGenericSanitized403(t, perr)
	resp, perr := f.commit(carrier, chg, chg.Body, f.sign(f.signer, chg))
	if perr != nil {
		t.Fatal(perr)
	}
	ack, ok := resp.Wire.(MinimalCarrierAckCommandReport)
	if !ok || ack.ObligationID != boardOblA || ack.Status != "accepted" {
		t.Fatalf("carrier wire %#v", resp.Wire)
	}
	raw, _ := json.Marshal(resp.Wire)
	if strings.Contains(string(raw), "summary") || strings.Contains(string(raw), boardDecQ) {
		t.Fatalf("carrier ack leaks report details: %s", raw)
	}
}

func TestBoardReportSnapshotRootStableWithoutBoardState(t *testing.T) {
	snap := boardSeed()
	raw, err := MarshalSnapshotDeterministic(snap)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "board_") {
		t.Fatalf("empty Board state changed the snapshot encoding: %s", raw)
	}
	_ = fmt.Sprint
}
