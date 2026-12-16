package waitauthority

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
)

// StateSnapshot holds the complete materialized aggregate state owned by
// ApplyWait for one installation.
type StateSnapshot struct {
	Meta          InstallationMeta               `json:"meta"`
	Beads         map[string]*BeadRecord         `json:"beads"`
	Decisions     map[string]*DecisionRecord     `json:"decisions"`     // keyed by decisionKey(id, rev)
	Receipts      map[string]*ReceiptRecord      `json:"receipts"`      // keyed by receipt_id
	Submissions   map[string]*SubmissionRecord   `json:"submissions"`   // keyed by submission_id
	Targets       map[string]*TargetRecord       `json:"targets"`       // keyed by target_id
	Deliveries    map[string]*DeliveryRecord     `json:"deliveries"`    // keyed by delivery_id
	EffectSlots   map[string]*EffectSlotRecord   `json:"effect_slots"`  // keyed by slotKey(target_id, slot_id) or child_instance_id
	Obligations   map[string]*ObligationRecord   `json:"obligations"`   // keyed by obligation_id
	Challenges    map[string]*ChallengeRecord    `json:"challenges"`    // keyed by challenge_id
	Idempotency   map[string]*IdempotencyRecord  `json:"idempotency"`   // keyed by HashIdempotencyKey(...)
	Cancellations map[string]*CancellationRecord `json:"cancellations"` // keyed by cancel_id
	Audit         []AuditEntry                   `json:"audit"`
	Outbox        map[string]*OutboxRecord       `json:"outbox"`
	// UsedChildInstances enforces global non-reusable child_instance_id uniqueness.
	UsedChildInstances map[string]string `json:"used_child_instances"`
	// DirectCloses holds witness-sealed direct task closes (keyed by
	// DirectCloseKey). omitempty keeps state roots of installations without
	// direct closes byte-identical to earlier releases.
	DirectCloses map[string]*DirectCloseRecord `json:"direct_closes,omitempty"`
	// Board command report state (profile board-report/1). omitempty keeps
	// state roots of installations that never armed a Board wait unchanged.
	BoardWaits      map[string]*BoardWaitRecord      `json:"board_waits,omitempty"`             // keyed by BoardWaitKey
	BoardChallenges map[string]*BoardReportChallenge `json:"board_report_challenges,omitempty"` // keyed by challenge_id
	BoardReports    map[string]*BoardReportRecord    `json:"board_reports,omitempty"`           // keyed by BoardWaitKey
}

func NewStateSnapshot(meta InstallationMeta) *StateSnapshot {
	s := &StateSnapshot{Meta: meta}
	s.ensureMaps()
	return s
}

func (s *StateSnapshot) ensureMaps() {
	if s.Beads == nil {
		s.Beads = make(map[string]*BeadRecord)
	}
	if s.Decisions == nil {
		s.Decisions = make(map[string]*DecisionRecord)
	}
	if s.Receipts == nil {
		s.Receipts = make(map[string]*ReceiptRecord)
	}
	if s.Submissions == nil {
		s.Submissions = make(map[string]*SubmissionRecord)
	}
	if s.Targets == nil {
		s.Targets = make(map[string]*TargetRecord)
	}
	if s.Deliveries == nil {
		s.Deliveries = make(map[string]*DeliveryRecord)
	}
	if s.EffectSlots == nil {
		s.EffectSlots = make(map[string]*EffectSlotRecord)
	}
	if s.Obligations == nil {
		s.Obligations = make(map[string]*ObligationRecord)
	}
	if s.Challenges == nil {
		s.Challenges = make(map[string]*ChallengeRecord)
	}
	if s.Idempotency == nil {
		s.Idempotency = make(map[string]*IdempotencyRecord)
	}
	if s.Cancellations == nil {
		s.Cancellations = make(map[string]*CancellationRecord)
	}
	if s.Outbox == nil {
		s.Outbox = make(map[string]*OutboxRecord)
	}
	if s.UsedChildInstances == nil {
		s.UsedChildInstances = make(map[string]string)
	}
	if s.DirectCloses == nil {
		s.DirectCloses = make(map[string]*DirectCloseRecord)
	}
	if s.BoardWaits == nil {
		s.BoardWaits = make(map[string]*BoardWaitRecord)
	}
	if s.BoardChallenges == nil {
		s.BoardChallenges = make(map[string]*BoardReportChallenge)
	}
	if s.BoardReports == nil {
		s.BoardReports = make(map[string]*BoardReportRecord)
	}
}

// Clone returns a deep copy of s.
func (s *StateSnapshot) Clone() *StateSnapshot {
	if s == nil {
		return nil
	}
	raw, err := json.Marshal(s)
	if err != nil {
		panic(fmt.Sprintf("waitauthority: clone snapshot marshal: %v", err))
	}
	var out StateSnapshot
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(fmt.Sprintf("waitauthority: clone snapshot unmarshal: %v", err))
	}
	out.ensureMaps()
	return &out
}

// Equal reports whether s and other represent byte-identical private storage
// snapshots (including barrier metadata, audit, receipts, challenges, obligations,
// beads, and all counts).
func (s *StateSnapshot) Equal(other *StateSnapshot) bool {
	if s == nil || other == nil {
		return s == other
	}
	a, err1 := marshalNoEscape(s)
	b, err2 := marshalNoEscape(other)
	if err1 != nil || err2 != nil {
		return false
	}
	return string(a) == string(b)
}

func DecisionKey(decisionID string, rev int) string {
	return fmt.Sprintf("%s@%d", decisionID, rev)
}

func EffectSlotKey(targetID, slotID string) string {
	return targetID + "/" + slotID
}

// PendingObligationsForBead returns the sorted list of pending obligation IDs
// belonging to beadID.
func (s *StateSnapshot) PendingObligationsForBead(beadID string) []string {
	var ids []string
	for _, obl := range s.Obligations {
		if obl.BeadID == beadID && obl.State == ObligationPending {
			ids = append(ids, obl.ObligationID)
		}
	}
	slices.Sort(ids)
	return ids
}

// StoreTx provides transactional read/write access inside a single serialized
// ApplyWait transaction, tracking protected_lookups for auth-before-lookup audits.
type StoreTx interface {
	Meta() InstallationMeta
	SetMeta(m InstallationMeta)

	// Protected object reads increment the protected_lookups counter.
	GetBead(beadID string) (*BeadRecord, bool)
	PutBead(b *BeadRecord)

	GetDecision(decisionID string, rev int) (*DecisionRecord, bool)
	PutDecision(d *DecisionRecord)
	ListDecisionsForBead(beadID string) []*DecisionRecord

	GetReceipt(receiptID string) (*ReceiptRecord, bool)
	PutReceipt(r *ReceiptRecord)
	CountReceiptsForDecision(decisionID string, rev int) int

	GetSubmission(submissionID string) (*SubmissionRecord, bool)
	PutSubmission(sub *SubmissionRecord)

	GetTarget(targetID string) (*TargetRecord, bool)
	PutTarget(t *TargetRecord)

	GetDelivery(deliveryID string) (*DeliveryRecord, bool)
	PutDelivery(d *DeliveryRecord)

	GetEffectSlot(targetID, slotID string) (*EffectSlotRecord, bool)
	PutEffectSlot(slot *EffectSlotRecord)
	ListEffectSlotsForBead(beadID string) []*EffectSlotRecord
	ListEffectSlotsForTarget(targetID string) []*EffectSlotRecord
	HasChildInstance(childInstanceID string) bool
	ClaimChildInstance(childInstanceID, slotKey string)

	GetObligation(obligationID string) (*ObligationRecord, bool)
	PutObligation(o *ObligationRecord)
	ListObligationsForBead(beadID string) []*ObligationRecord

	GetChallenge(challengeID string) (*ChallengeRecord, bool)
	PutChallenge(c *ChallengeRecord)

	GetIdempotency(keyHash string) (*IdempotencyRecord, bool)
	PutIdempotency(rec *IdempotencyRecord)

	PutCancellation(c *CancellationRecord)
	AppendAudit(entry AuditEntry)
	PutOutbox(rec *OutboxRecord)

	GetDirectClose(key string) (*DirectCloseRecord, bool)
	PutDirectClose(rec *DirectCloseRecord)

	// Board command report state. Getters return copies.
	GetBoardWait(key string) (*BoardWaitRecord, bool)
	PutBoardWait(rec *BoardWaitRecord)
	ListBoardWaits() []*BoardWaitRecord
	GetBoardChallenge(challengeID string) (*BoardReportChallenge, bool)
	PutBoardChallenge(rec *BoardReportChallenge)
	ListBoardChallenges() []*BoardReportChallenge
	GetBoardReport(key string) (*BoardReportRecord, bool)
	PutBoardReport(rec *BoardReportRecord)
	ListBoardReports() []*BoardReportRecord

	// RecordProtectedLookup increments protected_lookups explicitly when needed.
	RecordProtectedLookup()
	// ProtectedLookups returns the number of protected state lookups performed in this tx.
	ProtectedLookups() int64

	// Snapshot returns the current working snapshot (used for state root & witness redo).
	Snapshot() *StateSnapshot
	// PrevStateRoot returns the full state root of the committed snapshot at tx start.
	PrevStateRoot() string
	// ReplaceSnapshot replaces working state during certified H2/S1 restore replay.
	ReplaceSnapshot(snap *StateSnapshot)
}

// StorageBackend is the single-authority transactional persistence interface
// implemented by both MemoryStore (unit/golden/race tests) and
// PostgresAuthorityStore (dedicated PostgreSQL store integration).
type StorageBackend interface {
	RunTx(ctx context.Context, fn func(tx StoreTx) error) error
	Snapshot() *StateSnapshot
}

// MemoryStore is an in-memory serialized transactional StorageBackend with full
// atomic rollback on error.
type MemoryStore struct {
	mu    sync.Mutex
	state *StateSnapshot
	// totalProtectedLookups tracks cumulative protected lookups for test telemetry.
	totalProtectedLookups atomic.Int64
}

func NewMemoryStore(initial *StateSnapshot) *MemoryStore {
	if initial == nil {
		initial = NewStateSnapshot(InstallationMeta{
			Mode:       AuthorityGradeAuthoritativeV2,
			MinVersion: ProtocolVersion,
			Barrier:    BarrierActive,
		})
	}
	return &MemoryStore{state: initial.Clone()}
}

func (m *MemoryStore) Snapshot() *StateSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.Clone()
}

// TotalProtectedLookups returns total protected lookups executed across all txs.
func (m *MemoryStore) TotalProtectedLookups() int64 {
	return m.totalProtectedLookups.Load()
}

// ResetProtectedLookups resets the cumulative lookup counter for a test case.
func (m *MemoryStore) ResetProtectedLookups() {
	m.totalProtectedLookups.Store(0)
}

// ReplaceStateForFaultInjection simulates an external storage snapshot rollback
// (e.g., restoring snapshot 41 in H2/S1 or H2/S2) outside ApplyWait.
func (m *MemoryStore) ReplaceStateForFaultInjection(snap *StateSnapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = snap.Clone()
}

func (m *MemoryStore) RunTx(_ context.Context, fn func(tx StoreTx) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	working := m.state.Clone()
	tx := NewSealingTx(working)
	defer tx.Finish(false)
	err := fn(tx)
	m.totalProtectedLookups.Add(tx.lookups)
	if err != nil {
		// Roll back: m.state remains untouched!
		return err
	}
	m.state = tx.state
	return tx.Finish(true)
}

// MemTx implements StoreTx over a cloned working StateSnapshot.
type MemTx struct {
	state           *StateSnapshot
	prevRoot        string
	lookups         int64
	replayedCommits []WitnessCommitRecord
	preSealHook     func(ctx context.Context, snap *StateSnapshot) error
}

// NewMemTx wraps an already-cloned working StateSnapshot (used by SQL stores
// that load the aggregate under SELECT ... FOR UPDATE and flush on commit).
func NewMemTx(working *StateSnapshot) *MemTx {
	working.ensureMaps()
	return &MemTx{
		state:    working,
		prevRoot: ComputeStateRoot(working),
	}
}

func (t *MemTx) Meta() InstallationMeta     { return t.state.Meta }
func (t *MemTx) SetMeta(m InstallationMeta) { t.state.Meta = m }
func (t *MemTx) RecordProtectedLookup()     { t.lookups++ }
func (t *MemTx) ProtectedLookups() int64    { return t.lookups }
func (t *MemTx) Snapshot() *StateSnapshot   { return t.state.Clone() }
func (t *MemTx) PrevStateRoot() string      { return t.prevRoot }
func (t *MemTx) ReplaceSnapshot(s *StateSnapshot) {
	t.state = s.Clone()
}

// SetReplayedCommits records the validated witness redo entries replayed inside
// this transaction during H2 restore continuity so SQL backends can apply each
// committed transition and reconstruct a gap-free commit log atomically.
func (t *MemTx) SetReplayedCommits(commits []WitnessCommitRecord) {
	t.replayedCommits = append([]WitnessCommitRecord(nil), commits...)
}

// ReplayedCommits returns a copy of the witness redo entries recorded for this tx.
func (t *MemTx) ReplayedCommits() []WitnessCommitRecord {
	if len(t.replayedCommits) == 0 {
		return nil
	}
	return append([]WitnessCommitRecord(nil), t.replayedCommits...)
}

// SetPreSealHook registers an optional storage-staging callback invoked by
// Engine.sealTxWithWitness after CommitPos advances and BEFORE Witness.AppendCommit.
// Returning an error aborts the transaction cleanly before sealing the witness.
func (t *MemTx) SetPreSealHook(fn func(ctx context.Context, snap *StateSnapshot) error) {
	t.preSealHook = fn
}

// RunPreSeal invokes the registered pre-seal storage staging hook, if any.
func (t *MemTx) RunPreSeal(ctx context.Context) error {
	if t.preSealHook == nil {
		return nil
	}
	return t.preSealHook(ctx, t.Snapshot())
}

func (t *MemTx) GetBead(beadID string) (*BeadRecord, bool) {
	t.lookups++
	b, ok := t.state.Beads[beadID]
	return b, ok
}

func (t *MemTx) PutBead(b *BeadRecord) {
	t.state.Beads[b.BeadID] = b
}

func (t *MemTx) GetDecision(decisionID string, rev int) (*DecisionRecord, bool) {
	t.lookups++
	d, ok := t.state.Decisions[DecisionKey(decisionID, rev)]
	return d, ok
}

func (t *MemTx) PutDecision(d *DecisionRecord) {
	t.state.Decisions[DecisionKey(d.DecisionID, d.Rev)] = d
}

func (t *MemTx) ListDecisionsForBead(beadID string) []*DecisionRecord {
	t.lookups++
	var out []*DecisionRecord
	for _, d := range t.state.Decisions {
		if d.BeadID == beadID {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b *DecisionRecord) int {
		if a.DecisionID != b.DecisionID {
			if a.DecisionID < b.DecisionID {
				return -1
			}
			return 1
		}
		return a.Rev - b.Rev
	})
	return out
}

func (t *MemTx) GetReceipt(receiptID string) (*ReceiptRecord, bool) {
	t.lookups++
	r, ok := t.state.Receipts[receiptID]
	return r, ok
}

func (t *MemTx) PutReceipt(r *ReceiptRecord) {
	t.state.Receipts[r.ReceiptID] = r
}

func (t *MemTx) CountReceiptsForDecision(decisionID string, rev int) int {
	n := 0
	for _, r := range t.state.Receipts {
		if r.DecisionID == decisionID && r.Rev == rev {
			n++
		}
	}
	return n
}

func (t *MemTx) GetSubmission(submissionID string) (*SubmissionRecord, bool) {
	t.lookups++
	sub, ok := t.state.Submissions[submissionID]
	return sub, ok
}

func (t *MemTx) PutSubmission(sub *SubmissionRecord) {
	t.state.Submissions[sub.SubmissionID] = sub
}

func (t *MemTx) GetTarget(targetID string) (*TargetRecord, bool) {
	t.lookups++
	tr, ok := t.state.Targets[targetID]
	return tr, ok
}

func (t *MemTx) PutTarget(tr *TargetRecord) {
	t.state.Targets[tr.TargetID] = tr
}

func (t *MemTx) GetDelivery(deliveryID string) (*DeliveryRecord, bool) {
	t.lookups++
	d, ok := t.state.Deliveries[deliveryID]
	return d, ok
}

func (t *MemTx) PutDelivery(d *DeliveryRecord) {
	t.state.Deliveries[d.DeliveryID] = d
}

func (t *MemTx) GetEffectSlot(targetID, slotID string) (*EffectSlotRecord, bool) {
	t.lookups++
	slot, ok := t.state.EffectSlots[EffectSlotKey(targetID, slotID)]
	return slot, ok
}

func (t *MemTx) PutEffectSlot(slot *EffectSlotRecord) {
	t.state.EffectSlots[EffectSlotKey(slot.TargetID, slot.SlotID)] = slot
}

func (t *MemTx) ListEffectSlotsForBead(beadID string) []*EffectSlotRecord {
	var out []*EffectSlotRecord
	for _, slot := range t.state.EffectSlots {
		if slot.BeadID == beadID {
			out = append(out, slot)
		}
	}
	slices.SortFunc(out, func(a, b *EffectSlotRecord) int {
		ka, kb := EffectSlotKey(a.TargetID, a.SlotID), EffectSlotKey(b.TargetID, b.SlotID)
		if ka < kb {
			return -1
		}
		if ka > kb {
			return 1
		}
		return 0
	})
	return out
}

func (t *MemTx) ListEffectSlotsForTarget(targetID string) []*EffectSlotRecord {
	var out []*EffectSlotRecord
	for _, slot := range t.state.EffectSlots {
		if slot.TargetID == targetID {
			out = append(out, slot)
		}
	}
	slices.SortFunc(out, func(a, b *EffectSlotRecord) int {
		if a.SlotID < b.SlotID {
			return -1
		}
		if a.SlotID > b.SlotID {
			return 1
		}
		return 0
	})
	return out
}

func (t *MemTx) HasChildInstance(childInstanceID string) bool {
	_, ok := t.state.UsedChildInstances[childInstanceID]
	return ok
}

func (t *MemTx) ClaimChildInstance(childInstanceID, slotKey string) {
	t.state.UsedChildInstances[childInstanceID] = slotKey
}

func (t *MemTx) GetObligation(obligationID string) (*ObligationRecord, bool) {
	t.lookups++
	o, ok := t.state.Obligations[obligationID]
	return o, ok
}

func (t *MemTx) PutObligation(o *ObligationRecord) {
	t.state.Obligations[o.ObligationID] = o
}

func (t *MemTx) ListObligationsForBead(beadID string) []*ObligationRecord {
	var out []*ObligationRecord
	for _, o := range t.state.Obligations {
		if o.BeadID == beadID {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(a, b *ObligationRecord) int {
		if a.ObligationID < b.ObligationID {
			return -1
		}
		if a.ObligationID > b.ObligationID {
			return 1
		}
		return 0
	})
	return out
}

func (t *MemTx) GetChallenge(challengeID string) (*ChallengeRecord, bool) {
	t.lookups++
	c, ok := t.state.Challenges[challengeID]
	return c, ok
}

func (t *MemTx) PutChallenge(c *ChallengeRecord) {
	t.state.Challenges[c.ChallengeID] = c
}

func (t *MemTx) GetIdempotency(keyHash string) (*IdempotencyRecord, bool) {
	rec, ok := t.state.Idempotency[keyHash]
	return rec, ok
}

func (t *MemTx) PutIdempotency(rec *IdempotencyRecord) {
	t.state.Idempotency[rec.KeyHash] = rec
}

func (t *MemTx) PutCancellation(c *CancellationRecord) {
	t.state.Cancellations[c.CancelID] = c
}

func (t *MemTx) AppendAudit(entry AuditEntry) {
	t.state.Audit = append(t.state.Audit, entry)
}

func (t *MemTx) PutOutbox(rec *OutboxRecord) {
	t.state.Outbox[rec.OutboxID] = rec
}

func (t *MemTx) GetDirectClose(key string) (*DirectCloseRecord, bool) {
	t.lookups++
	rec, ok := t.state.DirectCloses[key]
	return rec, ok
}

func (t *MemTx) PutDirectClose(rec *DirectCloseRecord) {
	t.state.DirectCloses[DirectCloseKey(rec.TaskID, rec.Incarnation)] = rec
}

func (t *MemTx) GetBoardWait(key string) (*BoardWaitRecord, bool) {
	t.lookups++
	rec, ok := t.state.BoardWaits[key]
	if !ok {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

func (t *MemTx) PutBoardWait(rec *BoardWaitRecord) {
	cp := *rec
	t.state.BoardWaits[rec.Key()] = &cp
}

func (t *MemTx) ListBoardWaits() []*BoardWaitRecord {
	out := make([]*BoardWaitRecord, 0, len(t.state.BoardWaits))
	for _, k := range sortedMapKeys(t.state.BoardWaits) {
		cp := *t.state.BoardWaits[k]
		out = append(out, &cp)
	}
	return out
}

func (t *MemTx) GetBoardChallenge(challengeID string) (*BoardReportChallenge, bool) {
	t.lookups++
	rec, ok := t.state.BoardChallenges[challengeID]
	if !ok {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

func (t *MemTx) PutBoardChallenge(rec *BoardReportChallenge) {
	cp := *rec
	t.state.BoardChallenges[rec.ChallengeID] = &cp
}

func (t *MemTx) ListBoardChallenges() []*BoardReportChallenge {
	out := make([]*BoardReportChallenge, 0, len(t.state.BoardChallenges))
	for _, k := range sortedMapKeys(t.state.BoardChallenges) {
		cp := *t.state.BoardChallenges[k]
		out = append(out, &cp)
	}
	return out
}

func (t *MemTx) GetBoardReport(key string) (*BoardReportRecord, bool) {
	t.lookups++
	rec, ok := t.state.BoardReports[key]
	if !ok {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

func (t *MemTx) PutBoardReport(rec *BoardReportRecord) {
	cp := *rec
	t.state.BoardReports[rec.WaitKey] = &cp
}

func (t *MemTx) ListBoardReports() []*BoardReportRecord {
	out := make([]*BoardReportRecord, 0, len(t.state.BoardReports))
	for _, k := range sortedMapKeys(t.state.BoardReports) {
		cp := *t.state.BoardReports[k]
		out = append(out, &cp)
	}
	return out
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
