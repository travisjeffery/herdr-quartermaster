package importer

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

const (
	autonomyGlobalScope = "*"
	externalDepPrefix   = "external:"
)

var (
	sha1HexRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
	zeroTime  = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
)

type plannedTask struct {
	Task             store.Task
	ParentID         string // validated local parent ID ("" when none or dangling)
	Notes            []store.TaskNote
	Labels           []string
	LocalDeps        []store.Dependency
	ExternalDeps     []store.Dependency
	NeedsLegacyProof bool // closed task not managed by WaitAuthority snapshot
}

type plannedAuthCommit struct {
	InstallationID string
	CommitPos      uint64
	FenceTerm      uint64
	PrevStateRoot  string
	NewStateRoot   string
	Operation      string
	CommittedAt    time.Time
}

type plannedCloseProof struct {
	TaskID         string
	Incarnation    int
	CloseMode      string
	EvalState      string
	CommitPos      uint64
	FenceTerm      uint64
	CriteriaRev    int
	CriteriaDigest string
	VerifierStatus string
	ProofJSON      []byte
}

type plannedReviewLoop struct {
	State store.ReviewLoopState
}

type plannedTicker struct {
	HasState  bool
	Meta      store.TickerState               // Verified/VerifyRepos cleared, unknown-task threads retained
	Snapshots map[string]store.TickerSnapshot // known-task threads
	Heartbeat *store.TickerHeartbeat
}

type plannedAutonomy struct {
	HasRow    bool
	Saved     bool
	Level     *int
	Stopped   bool
	StoppedAt *time.Time
	Leases    map[string]store.AutonomyLease   // keys encoded ("" -> "*")
	Breakers  map[string]store.AutonomyBreaker // keys encoded ("" -> "*")
}

type importPlan struct {
	Now                    time.Time
	SourceBackend          string
	InstallationID         string
	HistoryLineage         string
	ExplicitInstallationID string
	ExplicitHistoryLineage string

	Tasks                  []plannedTask // parent-before-child topological order
	TaskSet                map[string]bool
	ReadyIDs               []string
	Memories               []store.Memory
	NormalizedLegacyClosed []string
	SynthesizedAuthTasks   []string

	// Optional WaitAuthority state
	AuthSnapshot *waitauthority.StateSnapshot
	AuthCommits  []plannedAuthCommit
	AuthProofs   []plannedCloseProof // proofs for both authority & non-authority closed tasks
	StateRoot    string

	// Operational state-dir domains (normalized & FK-safe)
	Events          []store.ProtocolEvent
	SourceEventMeta *store.EventLogMeta
	EventLineage    string
	EventFloorSeq   int64
	EventMaxSeq     int64

	Delegations     []LegacyDelegation
	Jobs            []LegacyJob
	JobClaims       []store.JobClaim
	TaskHolds       []store.TaskHold
	IdempotencyKeys []store.IdempotencyKeyRecord
	ReviewLoops     []plannedReviewLoop
	DedupedRounds   []DedupedReviewRound
	VerifyMarks     map[string]store.VerifyMark
	VerifyRepos     map[string]store.VerifyRepo
	Distill         store.DistillState
	HasDistill      bool
	Friction        []store.FrictionRecord
	Ticker          plannedTicker
	Inbox           []LegacyInboxItem
	DeskEvents      []LegacyDeskEvent
	DeskEscalations *store.DeskEscalations
	DeskCursor      *store.DeskCursor
	OutboxMessages  []store.OutboxMessage
	OutboxLedger    *store.OutboxLedger
	Autonomy        plannedAutonomy
	Journal         []store.JournalRecord
	QuestionCards   []store.QuestionCard
	Milestones      []store.MilestoneRecord
	Messages        []LegacyWorkerMessage
	Signals         []store.SignalRecord
	Leases          []LegacyLease
	Watches         []store.Watch
	Timers          []store.Timer
	Schedules       *store.ScheduleState
	Snoozes         map[string]store.SnoozeEntry
	SourceHealth    map[string]store.SourceHealth
	Plans           []LegacyPlan
	Workflows       []LegacyWorkflow
	Councils        []store.CouncilState
	TapUsedNonces   map[string]int64
	NotifyStatus    *store.NotifyStatusFile
	DesktopJournal  *store.DesktopJournal
	InboxRunner     *store.InboxRunnerState
	DigestState     *store.DigestState
	Layer2Decisions []store.Layer2Decision

	Dangling     []DanglingReference
	TableCounts  map[string]int
	ParityHashes map[string]string
}

func normTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Microsecond)
}

func normTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := normTime(*t)
	return &u
}

func ledgerTime(t time.Time) time.Time {
	if t.IsZero() {
		return zeroTime
	}
	return normTime(t)
}

func mintTag(prefix string, nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b), nil
}

func buildImportPlan(beads BeadsData, state StateData, opts Options, now time.Time) (*importPlan, error) {
	now = normTime(now)
	p := &importPlan{
		Now:           now,
		SourceBackend: beads.BackendMode,
		TaskSet:       map[string]bool{},
		VerifyMarks:   map[string]store.VerifyMark{},
		VerifyRepos:   map[string]store.VerifyRepo{},
		Snoozes:       map[string]store.SnoozeEntry{},
		SourceHealth:  map[string]store.SourceHealth{},
		TapUsedNonces: map[string]int64{},
		TableCounts:   map[string]int{},
		ParityHashes:  map[string]string{},
	}
	if p.SourceBackend == "" {
		p.SourceBackend = "legacy"
	}

	// 1. Prepare WaitAuthority snapshot (if present) and normalize legacy closed beads.
	var authSnap *waitauthority.StateSnapshot
	var preNormRoot string
	if beads.Authority != nil && beads.Authority.Snapshot != nil {
		authSnap = beads.Authority.Snapshot.Clone()
		preNormRoot = waitauthority.ComputeStateRoot(authSnap)
		normIDs := postgres.NormalizeLegacyClosedForImport(authSnap, now)
		p.NormalizedLegacyClosed = append(p.NormalizedLegacyClosed, normIDs...)
		p.AuthSnapshot = authSnap
		p.StateRoot = waitauthority.ComputeStateRoot(authSnap)
	}

	// 2. Resolve qm_core.store_identity InstallationID and HistoryLineage.
	// Cluster identity (store_identity / cluster.json / database comment) is
	// distinct from legacy WaitAuthority installation_id (qm_auth.installations),
	// which is preserved verbatim from authSnap.Meta.
	p.ExplicitInstallationID = strings.TrimSpace(opts.InstallationID)
	p.ExplicitHistoryLineage = strings.TrimSpace(opts.HistoryLineage)
	p.InstallationID = p.ExplicitInstallationID
	if p.InstallationID == "" && authSnap != nil {
		p.InstallationID = strings.TrimSpace(authSnap.Meta.InstallationID)
	}
	if p.InstallationID == "" {
		tag, err := mintTag("qm-import", 6)
		if err != nil {
			return nil, fmt.Errorf("mint installation_id: %w", err)
		}
		p.InstallationID = tag
	}
	p.HistoryLineage = p.ExplicitHistoryLineage
	if p.HistoryLineage == "" && authSnap != nil {
		p.HistoryLineage = strings.TrimSpace(authSnap.Meta.HistoryLineage)
	}
	if p.HistoryLineage == "" && state.EventMeta != nil && strings.TrimSpace(state.EventMeta.Lineage) != "" {
		p.HistoryLineage = strings.TrimSpace(state.EventMeta.Lineage)
	}
	if p.HistoryLineage == "" {
		p.HistoryLineage = "lin-" + p.InstallationID
	}

	// 3. Reconcile Dolt tasks + WaitAuthority beads.
	if err := p.planTasksAndAuthority(beads, preNormRoot); err != nil {
		return nil, err
	}

	// 4. Memories.
	memMap := map[string]store.Memory{}
	for _, m := range beads.Memories {
		k := strings.TrimSpace(m.Key)
		if k == "" {
			continue
		}
		m.Key = k
		m.CreatedAt = normTime(m.CreatedAt)
		m.UpdatedAt = normTime(m.UpdatedAt)
		if m.CreatedAt.IsZero() {
			m.CreatedAt = now
		}
		if m.UpdatedAt.IsZero() {
			m.UpdatedAt = m.CreatedAt
		}
		memMap[k] = m
	}
	for _, k := range slices.Sorted(maps.Keys(memMap)) {
		p.Memories = append(p.Memories, memMap[k])
	}

	// 5. Ready IDs (filtered to imported non-tombstone tasks and ordered canonically).
	readySeen := map[string]bool{}
	taskByID := map[string]store.Task{}
	for _, pt := range p.Tasks {
		taskByID[pt.Task.ID] = pt.Task
	}
	var readyTasks []store.Task
	for _, id := range beads.ReadyIDs {
		id = strings.TrimSpace(id)
		if id == "" || readySeen[id] || !p.TaskSet[id] {
			continue
		}
		readySeen[id] = true
		readyTasks = append(readyTasks, taskByID[id])
	}
	sortReadyTasks(readyTasks)
	for _, rt := range readyTasks {
		p.ReadyIDs = append(p.ReadyIDs, rt.ID)
	}

	// 6. Plan all operational domains from StateData.
	if err := p.planOperational(state); err != nil {
		return nil, err
	}

	// Sort diagnostic slices for deterministic report output.
	sort.Strings(p.NormalizedLegacyClosed)
	p.NormalizedLegacyClosed = slices.Compact(p.NormalizedLegacyClosed)
	sort.Strings(p.SynthesizedAuthTasks)
	sort.Slice(p.DedupedRounds, func(i, j int) bool {
		if p.DedupedRounds[i].TaskID != p.DedupedRounds[j].TaskID {
			return p.DedupedRounds[i].TaskID < p.DedupedRounds[j].TaskID
		}
		if p.DedupedRounds[i].Round != p.DedupedRounds[j].Round {
			return p.DedupedRounds[i].Round < p.DedupedRounds[j].Round
		}
		return p.DedupedRounds[i].HeadSHA < p.DedupedRounds[j].HeadSHA
	})
	sort.Slice(p.Dangling, func(i, j int) bool {
		if p.Dangling[i].Table != p.Dangling[j].Table {
			return p.Dangling[i].Table < p.Dangling[j].Table
		}
		if p.Dangling[i].RecordID != p.Dangling[j].RecordID {
			return p.Dangling[i].RecordID < p.Dangling[j].RecordID
		}
		if p.Dangling[i].Column != p.Dangling[j].Column {
			return p.Dangling[i].Column < p.Dangling[j].Column
		}
		return p.Dangling[i].MissingID < p.Dangling[j].MissingID
	})

	// 7. Compute Tier 1 counts and Tier 2 canonical parity hashes.
	if err := p.computeExpectedParity(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *importPlan) addDangling(table, recordID, column, missingID, disposition string) {
	p.Dangling = append(p.Dangling, DanglingReference{
		Table:       table,
		RecordID:    recordID,
		Column:      column,
		MissingID:   missingID,
		Disposition: disposition,
	})
}

func (p *importPlan) planTasksAndAuthority(beads BeadsData, preNormRoot string) error {
	rawByID := map[string]store.Task{}
	for _, t := range beads.Tasks {
		id := strings.TrimSpace(t.ID)
		if id == "" {
			continue
		}
		status := strings.TrimSpace(strings.ToLower(t.Status))
		if status == "tombstone" {
			p.addDangling("qm_core.tasks", id, "status", id, "skipped_tombstone")
			continue
		}
		if status == "" {
			status = store.StatusOpen
		}
		if !store.IsValidTaskStatus(status) {
			return fmt.Errorf("%w: task %q has unsupported status %q", store.ErrInvalidInput, id, t.Status)
		}
		t.ID = id
		t.Status = status
		if t.Title == "" {
			t.Title = id
		}
		if t.Type == "" {
			t.Type = store.DefaultTaskIssueType
		}
		if t.TaskKind == "" {
			t.TaskKind = store.TaskKindDefault
		}
		if t.Priority < 0 || t.Priority > 4 {
			return fmt.Errorf("%w: task %q priority %d out of range [0, 4]", store.ErrInvalidInput, id, t.Priority)
		}
		if t.Incarnation < 1 {
			t.Incarnation = 1
		}
		t.CreatedAt = normTime(t.CreatedAt)
		if t.CreatedAt.IsZero() {
			t.CreatedAt = p.Now
		}
		t.UpdatedAt = normTime(t.UpdatedAt)
		if t.UpdatedAt.IsZero() {
			t.UpdatedAt = t.CreatedAt
		}
		t.DeferUntil = normTimePtr(t.DeferUntil)
		if t.Status == store.StatusClosed {
			t.ClosedAt = normTime(t.ClosedAt)
		} else {
			t.ClosedAt = time.Time{}
		}
		rawByID[id] = t
	}

	// Reconcile WaitAuthority bead records onto tasks (synthesizing missing rows
	// if authority references a bead absent from Dolt issues).
	authManaged := map[string]bool{}
	if p.AuthSnapshot != nil {
		for _, id := range slices.Sorted(maps.Keys(p.AuthSnapshot.Beads)) {
			b := p.AuthSnapshot.Beads[id]
			if b == nil {
				continue
			}
			authManaged[id] = true
			t, ok := rawByID[id]
			if !ok {
				t = store.Task{
					ID:        id,
					Title:     id,
					Type:      store.DefaultTaskIssueType,
					Priority:  store.DefaultTaskPriority,
					CreatedAt: p.Now,
					UpdatedAt: p.Now,
				}
				p.SynthesizedAuthTasks = append(p.SynthesizedAuthTasks, id)
			}
			t.Status = string(b.Status)
			if b.Kind != "" {
				t.TaskKind = string(b.Kind)
			} else if t.TaskKind == "" {
				t.TaskKind = store.TaskKindDefault
			}
			t.Assignee = b.Assignee
			t.Incarnation = max(1, b.Incarnation)
			t.WaitGen = int64(b.WaitGen)
			t.CriteriaRev = b.CriteriaRev
			t.CriteriaDigest = b.CriteriaDigest
			t.DeliverableDigest = b.DeliverableDigest
			t.EvidenceBundleDigest = b.EvidenceBundleDigest
			t.VerifierContextDigest = b.VerifierContextHash
			t.CloseAdmissions = b.CloseAdmissions
			t.ExemptAdmissions = b.ExemptAdmissions
			t.LastCloseEvalState = string(b.LastCloseEvalState)
			t.CloseReason = b.CloseReason
			if b.ClosedAt != nil && !b.ClosedAt.IsZero() {
				t.ClosedAt = normTime(*b.ClosedAt)
			} else {
				t.ClosedAt = time.Time{}
			}
			rawByID[id] = t
		}
	}

	for id := range rawByID {
		p.TaskSet[id] = true
	}

	// Normalize closed tasks not managed by WaitAuthority, split notes, clean
	// labels/deps, and validate parent links.
	plannedByID := map[string]plannedTask{}
	for _, id := range slices.Sorted(maps.Keys(rawByID)) {
		t := rawByID[id]
		pt := plannedTask{Task: t}

		// Legacy closed tasks outside WaitAuthority need close_admissions >= 1,
		// non-null closed_at, and an explicit import_legacy_closed proof row.
		if t.Status == store.StatusClosed && !authManaged[id] {
			if t.CloseAdmissions <= 0 {
				t.CloseAdmissions = 1
			}
			if t.ClosedAt.IsZero() {
				switch {
				case !t.UpdatedAt.IsZero():
					t.ClosedAt = t.UpdatedAt
				case !t.CreatedAt.IsZero():
					t.ClosedAt = t.CreatedAt
				default:
					t.ClosedAt = p.Now
				}
			}
			t.ClosedAt = normTime(t.ClosedAt)
			pt.Task = t
			pt.NeedsLegacyProof = true
			p.NormalizedLegacyClosed = append(p.NormalizedLegacyClosed, id)

			proofPayload, err := json.Marshal(map[string]any{
				"imported_from":   "legacy_beads",
				"close_mode":      "import_legacy_closed",
				"verifier_status": "not_run",
				"closed_at":       t.ClosedAt.Format(time.RFC3339Nano),
			})
			if err != nil {
				return fmt.Errorf("marshal legacy close proof for %s: %w", id, err)
			}
			evalState := t.LastCloseEvalState
			if evalState == "" {
				evalState = "import_legacy_closed"
			}
			p.AuthProofs = append(p.AuthProofs, plannedCloseProof{
				TaskID:         id,
				Incarnation:    max(1, t.Incarnation),
				CloseMode:      "import_legacy_closed",
				EvalState:      evalState,
				CommitPos:      0,
				FenceTerm:      0,
				CriteriaRev:    t.CriteriaRev,
				CriteriaDigest: t.CriteriaDigest,
				VerifierStatus: "not_run",
				ProofJSON:      proofPayload,
			})
		}

		// Parent validation (resolve parent from t.Parent or parent-child dep).
		parent := strings.TrimSpace(t.Parent)
		if parent == "" {
			for _, d := range t.Dependencies {
				if d.Type == store.DepParentChild && strings.TrimSpace(d.DependsOn) != "" {
					parent = strings.TrimSpace(d.DependsOn)
					break
				}
			}
		}
		if parent != "" {
			if parent == id {
				p.addDangling("qm_core.tasks", id, "parent_id", parent, "nulled_self_parent")
				parent = ""
			} else if !p.TaskSet[parent] {
				p.addDangling("qm_core.tasks", id, "parent_id", parent, "nulled_fk")
				parent = ""
			}
		}
		pt.ParentID = parent
		pt.Task.Parent = parent

		// Notes (byte-for-byte SplitLegacyNotes preserving FormatTaskNotes round-trip).
		if t.Notes != "" {
			notes := store.SplitLegacyNotes(id, t.Notes)
			for i := range notes {
				notes[i].CreatedAt = t.UpdatedAt
			}
			pt.Notes = notes
		}

		// Labels (unique, non-empty, sorted).
		lblSeen := map[string]bool{}
		for _, l := range t.Labels {
			l = strings.TrimSpace(l)
			if l == "" || lblSeen[l] {
				continue
			}
			lblSeen[l] = true
			pt.Labels = append(pt.Labels, l)
		}
		sort.Strings(pt.Labels)
		pt.Task.Labels = pt.Labels

		// Dependencies (local vs external, deduped, reporting dangling targets).
		localSeen := map[string]bool{}
		extSeen := map[string]bool{}
		for _, d := range t.Dependencies {
			depID := strings.TrimSpace(d.DependsOn)
			depType := strings.TrimSpace(d.Type)
			if depID == "" {
				continue
			}
			if depType == "" {
				depType = store.DepBlocks
			}
			if !store.IsValidDepType(depType) {
				p.addDangling("qm_core.task_dependencies", id, "dep_type", depID, "skipped_invalid_dep_type")
				continue
			}
			if d.IsExternal || strings.HasPrefix(depID, externalDepPrefix) {
				key := depType + "|" + depID
				if !extSeen[key] {
					extSeen[key] = true
					pt.ExternalDeps = append(pt.ExternalDeps, store.Dependency{
						DependsOn:  depID,
						Type:       depType,
						IsExternal: true,
					})
				}
				continue
			}
			if depID == id {
				p.addDangling("qm_core.task_dependencies", id, "depends_on_task_id", depID, "skipped_self_dep")
				continue
			}
			if !p.TaskSet[depID] {
				p.addDangling("qm_core.task_dependencies", id, "depends_on_task_id", depID, "skipped_missing_target")
				continue
			}
			key := depType + "|" + depID
			if !localSeen[key] {
				localSeen[key] = true
				pt.LocalDeps = append(pt.LocalDeps, store.Dependency{
					DependsOn: depID,
					Type:      depType,
				})
			}
		}
		sort.Slice(pt.LocalDeps, func(i, j int) bool {
			if pt.LocalDeps[i].Type != pt.LocalDeps[j].Type {
				return pt.LocalDeps[i].Type < pt.LocalDeps[j].Type
			}
			return pt.LocalDeps[i].DependsOn < pt.LocalDeps[j].DependsOn
		})
		sort.Slice(pt.ExternalDeps, func(i, j int) bool {
			if pt.ExternalDeps[i].Type != pt.ExternalDeps[j].Type {
				return pt.ExternalDeps[i].Type < pt.ExternalDeps[j].Type
			}
			return pt.ExternalDeps[i].DependsOn < pt.ExternalDeps[j].DependsOn
		})
		pt.Task.Dependencies = append(slices.Clone(pt.LocalDeps), pt.ExternalDeps...)

		plannedByID[id] = pt
	}

	// Order tasks topologically (parent before child) so INSERTs never hit parent_id FK errors.
	ordered := make([]plannedTask, 0, len(plannedByID))
	visited := map[string]int{} // 0=unvisited, 1=visiting, 2=done
	var visit func(id string)
	visit = func(id string) {
		if visited[id] == 2 {
			return
		}
		visited[id] = 1
		pt := plannedByID[id]
		if pt.ParentID != "" {
			if _, ok := plannedByID[pt.ParentID]; ok {
				if visited[pt.ParentID] == 1 {
					// Break parent cycle cleanly on the caller's back-edge (not the
					// ancestor's edge), so this node inserts with parent_id = NULL
					// before the ancestor that points to it.
					origParent := pt.ParentID
					p.addDangling("qm_core.tasks", id, "parent_id", origParent, "nulled_parent_cycle")
					pt.ParentID = ""
					pt.Task.Parent = ""
					plannedByID[id] = pt
				} else {
					visit(pt.ParentID)
				}
			}
		}
		visited[id] = 2
		ordered = append(ordered, plannedByID[id])
	}
	for _, id := range slices.Sorted(maps.Keys(plannedByID)) {
		visit(id)
	}
	p.Tasks = ordered

	// Plan WaitAuthority close proofs and commit hash chain.
	if p.AuthSnapshot != nil {
		if err := p.planAuthorityProofsAndCommits(beads.Authority, preNormRoot); err != nil {
			return err
		}
	}
	return nil
}

func (p *importPlan) planAuthorityProofsAndCommits(auth *AuthorityData, preNormRoot string) error {
	snap := p.AuthSnapshot
	for _, id := range slices.Sorted(maps.Keys(snap.Beads)) {
		b := snap.Beads[id]
		if b == nil {
			continue
		}
		if b.Status == waitauthority.BeadStatusClosed {
			proofJSON, err := json.Marshal(b.CloseProof)
			if err != nil {
				return fmt.Errorf("marshal close_proof for %s: %w", id, err)
			}
			verifier := "not_run"
			if b.CloseProof != nil {
				switch b.CloseProof.Verifier {
				case waitauthority.VerifierPass, waitauthority.VerifierFail:
					verifier = string(b.CloseProof.Verifier)
				}
			}
			mode := "import_legacy_closed"
			switch {
			case b.Kind == waitauthority.BeadKindInternalReviewHelper || b.Kind == waitauthority.BeadKindInternalCouncilHelper:
				mode = "helper_cleanup"
			case b.LastCloseEvalState == waitauthority.EvalHumanEvaluated:
				mode = "direct_local_operator"
			case b.LastCloseEvalState == waitauthority.EvalVerifierPassed:
				mode = "standalone_verifier_cli"
			}
			p.AuthProofs = append(p.AuthProofs, plannedCloseProof{
				TaskID:         b.BeadID,
				Incarnation:    max(1, b.Incarnation),
				CloseMode:      mode,
				EvalState:      string(b.LastCloseEvalState),
				CommitPos:      snap.Meta.CommitPos,
				FenceTerm:      snap.Meta.FenceTerm,
				CriteriaRev:    b.CriteriaRev,
				CriteriaDigest: b.CriteriaDigest,
				VerifierStatus: verifier,
				ProofJSON:      proofJSON,
			})
		} else if b.CloseProof != nil && b.CloseProof.BeadIncarnation > 0 && b.CloseProof.BeadIncarnation < b.Incarnation {
			// Retain prior-incarnation proof for reopened history without pre-authorizing current incarnation.
			proofJSON, err := json.Marshal(b.CloseProof)
			if err != nil {
				return fmt.Errorf("marshal retained close_proof for %s: %w", id, err)
			}
			verifier := "not_run"
			switch b.CloseProof.Verifier {
			case waitauthority.VerifierPass, waitauthority.VerifierFail:
				verifier = string(b.CloseProof.Verifier)
			}
			p.AuthProofs = append(p.AuthProofs, plannedCloseProof{
				TaskID:         b.BeadID,
				Incarnation:    b.CloseProof.BeadIncarnation,
				CloseMode:      "import_legacy_closed",
				EvalState:      string(b.LastCloseEvalState),
				CommitPos:      snap.Meta.CommitPos,
				FenceTerm:      snap.Meta.FenceTerm,
				CriteriaRev:    b.CriteriaRev,
				CriteriaDigest: b.CriteriaDigest,
				VerifierStatus: verifier,
				ProofJSON:      proofJSON,
			})
		}
	}

	// Build gap-free hash-chained qm_auth.commits from legacy wait_authority_commits.
	if auth != nil && len(auth.Commits) > 0 {
		auditOpByPos := map[uint64]string{}
		for _, a := range snap.Audit {
			if a.Operation != "" {
				auditOpByPos[a.CommitPos] = a.Operation
			}
		}
		commits := slices.Clone(auth.Commits)
		sort.Slice(commits, func(i, j int) bool { return commits[i].CommitPos < commits[j].CommitPos })

		prevRoot := ""
		for i, c := range commits {
			if i > 0 && c.CommitPos != commits[i-1].CommitPos+1 {
				return fmt.Errorf("%w: wait_authority_commits gap between commit_pos %d and %d", store.ErrCorrupt, commits[i-1].CommitPos, c.CommitPos)
			}
			instID := strings.TrimSpace(c.InstallationID)
			if instID == "" {
				instID = snap.Meta.InstallationID
			}
			if instID != snap.Meta.InstallationID {
				return fmt.Errorf("%w: wait_authority_commits installation %q != snapshot %q", store.ErrCorrupt, instID, snap.Meta.InstallationID)
			}
			newRoot := c.StateRoot
			if i == len(commits)-1 && c.CommitPos == snap.Meta.CommitPos && preNormRoot != p.StateRoot && c.StateRoot == preNormRoot {
				newRoot = p.StateRoot
			}
			op := auditOpByPos[c.CommitPos]
			if op == "" {
				if c.CommitPos == 0 {
					op = "seed"
				} else {
					op = "import.commit"
				}
			}
			ts := normTime(c.CommittedAt)
			if ts.IsZero() {
				ts = normTime(snap.Meta.LastTimeHighWater)
			}
			if ts.IsZero() {
				ts = p.Now
			}
			p.AuthCommits = append(p.AuthCommits, plannedAuthCommit{
				InstallationID: instID,
				CommitPos:      c.CommitPos,
				FenceTerm:      c.FenceTerm,
				PrevStateRoot:  prevRoot,
				NewStateRoot:   newRoot,
				Operation:      op,
				CommittedAt:    ts,
			})
			prevRoot = newRoot
		}
	}
	return nil
}

func (p *importPlan) planOperational(state StateData) error {
	// 1. Events & meta
	p.SourceEventMeta = state.EventMeta
	if state.EventMeta != nil {
		p.EventLineage = state.EventMeta.Lineage
		p.EventFloorSeq = state.EventMeta.FloorSeq
	}
	if p.EventLineage == "" {
		p.EventLineage = p.HistoryLineage
	}
	for _, ev := range state.Events {
		ev.At = normTime(ev.At)
		if ev.At.IsZero() {
			ev.At = p.Now
		}
		if ev.Subject.Bead != "" && !p.TaskSet[ev.Subject.Bead] {
			p.addDangling("qm_core.events", fmt.Sprintf("seq:%d", ev.Seq), "task_id", ev.Subject.Bead, "nulled_fk")
		}
		if ev.Seq > p.EventMaxSeq {
			p.EventMaxSeq = ev.Seq
		}
		p.Events = append(p.Events, ev)
	}
	if p.EventFloorSeq < 1 {
		if len(p.Events) > 0 {
			p.EventFloorSeq = p.Events[0].Seq
		} else {
			p.EventFloorSeq = 1
		}
	}

	// 2. Delegations
	for _, d := range state.Delegations {
		d.Spec.CreatedAt = normTime(d.Spec.CreatedAt)
		if d.Spec.CreatedAt.IsZero() {
			d.Spec.CreatedAt = p.Now
		}
		d.Spec.Deadline = normTimePtr(d.Spec.Deadline)
		if d.Spec.Bead != "" && !p.TaskSet[d.Spec.Bead] {
			p.addDangling("qm_core.delegations", d.Spec.ID, "task_id", d.Spec.Bead, "nulled_fk")
			d.Spec.Bead = ""
		}
		for i := range d.Events {
			d.Events[i].At = normTime(d.Events[i].At)
		}
		p.Delegations = append(p.Delegations, d)
	}

	// 3. Jobs, claims, holds
	jobSet := map[string]bool{}
	for _, j := range state.Jobs {
		j.Spec.CreatedAt = normTime(j.Spec.CreatedAt)
		if j.Spec.CreatedAt.IsZero() {
			j.Spec.CreatedAt = p.Now
		}
		for i := range j.Events {
			j.Events[i].At = normTime(j.Events[i].At)
		}
		view := store.ReconstructJob(j.Spec, j.Events)
		if view.Bead != "" && !p.TaskSet[view.Bead] {
			p.addDangling("qm_core.jobs", j.Spec.ID, "task_id", view.Bead, "nulled_fk")
		}
		jobSet[j.Spec.ID] = true
		p.Jobs = append(p.Jobs, j)
	}
	for _, c := range state.JobClaims {
		if !p.TaskSet[c.Bead] {
			p.addDangling("qm_core.job_answer_claims", c.JobID, "task_id", c.Bead, "skipped_missing_task")
			continue
		}
		if !jobSet[c.JobID] {
			p.addDangling("qm_core.job_answer_claims", c.Bead, "job_id", c.JobID, "skipped_missing_job")
			continue
		}
		c.At = normTime(c.At)
		if c.At.IsZero() {
			c.At = p.Now
		}
		p.JobClaims = append(p.JobClaims, c)
	}
	for _, h := range state.TaskHolds {
		if !p.TaskSet[h.Bead] {
			p.addDangling("qm_core.task_holds", h.Bead, "task_id", h.Bead, "skipped_missing_task")
			continue
		}
		if h.JobID != "" && !jobSet[h.JobID] {
			p.addDangling("qm_core.task_holds", h.Bead, "job_id", h.JobID, "nulled_fk")
			h.JobID = ""
		}
		h.At = normTime(h.At)
		if h.At.IsZero() {
			h.At = p.Now
		}
		p.TaskHolds = append(p.TaskHolds, h)
	}

	// 4. Operational idempotency keys
	for _, rec := range state.IdempotencyKeys {
		rec.CreatedAt = normTime(rec.CreatedAt)
		if rec.CreatedAt.IsZero() {
			rec.CreatedAt = p.Now
		}
		rec.DoneAt = normTimePtr(rec.DoneAt)
		p.IdempotencyKeys = append(p.IdempotencyKeys, rec)
	}

	// 5. Review loops & rounds (handle pre-reset duplicate round / head_sha collisions deterministically)
	for _, rl := range state.ReviewLoops {
		if !p.TaskSet[rl.Bead] {
			p.addDangling("qm_core.review_loops", rl.Bead, "task_id", rl.Bead, "skipped_missing_task")
			continue
		}
		if rl.State == "" && rl.CurrentRound == 0 && len(rl.Rounds) == 0 {
			// Legacy review-loops/<id>.json files persisted before round 1 to
			// record an automated-gate skip or initial head notification have an
			// empty state, which violates qm_core.review_loops_state_check.
			p.addDangling("qm_core.review_loops", rl.Bead, "state", "", "skipped_stateless_marker")
			continue
		}
		switch rl.State {
		case store.ReviewStatePending, store.ReviewStateCanMerge, store.ReviewStateChangesRequested, store.ReviewStateEscalated:
		default:
			return fmt.Errorf("%w: review loop %s has invalid state %q (current_round=%d, rounds=%d)",
				store.ErrCorrupt, rl.Bead, rl.State, rl.CurrentRound, len(rl.Rounds))
		}
		if rl.ReviewerBead != "" && !p.TaskSet[rl.ReviewerBead] {
			p.addDangling("qm_core.review_loops", rl.Bead, "reviewer_task_id", rl.ReviewerBead, "nulled_fk")
			rl.ReviewerBead = ""
		}
		rl.EscalatedAt = normTime(rl.EscalatedAt)
		rl.UpdatedAt = normTime(rl.UpdatedAt)
		rl.Rounds = p.normalizeReviewRounds(rl.Bead, rl.CurrentRound, rl.Rounds)
		p.ReviewLoops = append(p.ReviewLoops, plannedReviewLoop{State: rl})
	}

	// 6. Verify marks & repos
	if state.HasVerify {
		for _, id := range slices.Sorted(maps.Keys(state.Verify.Verified)) {
			if !p.TaskSet[id] {
				p.addDangling("qm_core.verify_marks", id, "task_id", id, "skipped_missing_task")
				continue
			}
			m := state.Verify.Verified[id]
			m.Updated = normTime(m.Updated)
			m.FullAt = normTime(m.FullAt)
			m.At = normTime(m.At)
			p.VerifyMarks[id] = m
		}
		for _, slug := range slices.Sorted(maps.Keys(state.Verify.VerifyRepos)) {
			r := state.Verify.VerifyRepos[slug]
			r.Searched = normTime(r.Searched)
			p.VerifyRepos[slug] = r
		}
	}

	// 7. Distill proposals & scan state
	if state.HasDistill {
		p.HasDistill = true
		ds := state.Distill
		ds.LastScanAt = normTime(ds.LastScanAt)
		for i := range ds.Proposals {
			ds.Proposals[i].FirstSeen = normTime(ds.Proposals[i].FirstSeen)
			ds.Proposals[i].LastSeen = normTime(ds.Proposals[i].LastSeen)
			ds.Proposals[i].ApprovedAt = normTime(ds.Proposals[i].ApprovedAt)
			ds.Proposals[i].AppliedAt = normTime(ds.Proposals[i].AppliedAt)
			ds.Proposals[i].DismissedAt = normTime(ds.Proposals[i].DismissedAt)
		}
		store.SortDistillProposals(ds.Proposals)
		p.Distill = ds
	}

	// 8. Friction reports
	for i, f := range state.Friction {
		f.At = normTime(f.At)
		if f.At.IsZero() {
			f.At = p.Now
		}
		if f.Bead != "" && !p.TaskSet[f.Bead] {
			p.addDangling("qm_core.friction_reports", fmt.Sprintf("idx:%d", i), "task_id", f.Bead, "nulled_fk")
			f.Bead = ""
		}
		p.Friction = append(p.Friction, f)
	}

	// 9. Ticker state + heartbeat
	if state.HasTicker || state.Heartbeat != nil {
		p.Ticker.HasState = state.HasTicker
		p.Ticker.Snapshots = map[string]store.TickerSnapshot{}
		if state.HasTicker {
			core := state.Ticker
			core.Verified = nil
			core.VerifyRepos = nil
			core.Threads = map[string]store.TickerSnapshot{}
			for _, id := range slices.Sorted(maps.Keys(state.Ticker.Threads)) {
				snap := state.Ticker.Threads[id]
				if p.TaskSet[id] {
					p.Ticker.Snapshots[id] = snap
				} else {
					core.Threads[id] = snap
					p.addDangling("qm_core.ticker_snapshots", id, "task_id", id, "kept_in_meta_json")
				}
			}
			p.Ticker.Meta = core
		}
		if state.Heartbeat != nil {
			hb := *state.Heartbeat
			hb.LastTick = normTime(hb.LastTick)
			p.Ticker.Heartbeat = &hb
		}
	}

	// 10. Inbox items
	for _, it := range state.Inbox {
		it.Item.At = normTime(it.Item.At)
		if it.Item.At.IsZero() {
			it.Item.At = p.Now
		}
		it.ArchivedAt = normTimePtr(it.ArchivedAt)
		if it.Archived && it.ArchivedAt == nil {
			t := p.Now
			it.ArchivedAt = &t
		}
		if it.Item.Bead != "" && !p.TaskSet[it.Item.Bead] {
			p.addDangling("qm_core.inbox_items", it.Item.ID, "task_id", it.Item.Bead, "nulled_fk")
			it.Item.Bead = ""
		}
		p.Inbox = append(p.Inbox, it)
	}

	// 11. Desk events, escalations, cursor
	for _, de := range state.DeskEvents {
		de.Item.At = normTime(de.Item.At)
		if de.Item.At.IsZero() {
			de.Item.At = p.Now
		}
		de.ArchivedAt = normTimePtr(de.ArchivedAt)
		if de.Archived && de.ArchivedAt == nil {
			t := p.Now
			de.ArchivedAt = &t
		}
		if de.Item.Bead != "" && !p.TaskSet[de.Item.Bead] {
			p.addDangling("qm_core.desk_events", de.Item.ID, "task_id", de.Item.Bead, "nulled_fk")
		}
		p.DeskEvents = append(p.DeskEvents, de)
	}
	p.DeskEscalations = state.DeskEscalations
	p.DeskCursor = state.DeskCursor

	// 12. Outbox messages & ledger
	p.OutboxMessages = slices.Clone(state.OutboxMessages)
	if state.OutboxLedger != nil {
		l := *state.OutboxLedger
		if l.Version == 0 {
			l.Version = 1
		}
		if l.Channels == nil {
			l.Channels = map[string]store.OutboxSurfaceState{}
		}
		p.OutboxLedger = &l
	}

	// 13. Autonomy (preserving "" <-> "*" global scope encoding and -infinity never-saved sentinel)
	if state.Autonomy != nil || state.AutonomyStopped {
		p.Autonomy.HasRow = true
		p.Autonomy.Stopped = state.AutonomyStopped
		p.Autonomy.StoppedAt = normTimePtr(state.AutonomyStopAt)
		p.Autonomy.Leases = map[string]store.AutonomyLease{}
		p.Autonomy.Breakers = map[string]store.AutonomyBreaker{}
		if state.Autonomy != nil {
			p.Autonomy.Saved = true
			if state.Autonomy.Level != nil {
				lv := *state.Autonomy.Level
				p.Autonomy.Level = &lv
			}
			for scope, lease := range state.Autonomy.Leases {
				enc, err := encodeAutonomyScope(scope)
				if err != nil {
					return err
				}
				lease.Until = normTime(lease.Until)
				p.Autonomy.Leases[enc] = lease
			}
			for scope, br := range state.Autonomy.Breakers {
				enc, err := encodeAutonomyScope(scope)
				if err != nil {
					return err
				}
				br.At = normTime(br.At)
				p.Autonomy.Breakers[enc] = br
			}
		}
	}

	// 14. Journal entries
	for i, j := range state.Journal {
		j.At = normTime(j.At)
		if j.Bead != "" && !p.TaskSet[j.Bead] {
			p.addDangling("qm_core.journal_entries", fmt.Sprintf("idx:%d", i), "task_id", j.Bead, "nulled_fk")
			j.Bead = ""
		}
		p.Journal = append(p.Journal, j)
	}

	// 15. Question cards & milestones
	for _, c := range state.QuestionCards {
		if !p.TaskSet[c.Bead] {
			p.addDangling("qm_core.question_cards", c.Bead, "task_id", c.Bead, "skipped_missing_task")
			continue
		}
		c.CreatedAt = normTime(c.CreatedAt)
		p.QuestionCards = append(p.QuestionCards, c)
	}
	for i, m := range state.Milestones {
		if !p.TaskSet[m.Bead] {
			p.addDangling("qm_core.task_milestones", fmt.Sprintf("%s#%d", m.Bead, i), "task_id", m.Bead, "skipped_missing_task")
			continue
		}
		m.At = normTime(m.At)
		if m.At.IsZero() {
			m.At = p.Now
		}
		p.Milestones = append(p.Milestones, m)
	}

	// 16. Worker messages & events
	for _, wm := range state.Messages {
		if wm.Message.To.Bead != "" && !p.TaskSet[wm.Message.To.Bead] {
			p.addDangling("qm_core.worker_messages", wm.Message.ID, "to_task_id", wm.Message.To.Bead, "nulled_fk")
		}
		wm.Message.CreatedAt = normTime(wm.Message.CreatedAt)
		wm.Message.UpdatedAt = normTime(wm.Message.UpdatedAt)
		for i := range wm.Events {
			wm.Events[i].At = normTime(wm.Events[i].At)
		}
		p.Messages = append(p.Messages, wm)
	}

	// 17. Signals
	for _, sig := range state.Signals {
		if !p.TaskSet[sig.Bead] {
			p.addDangling("qm_core.signals", fmt.Sprintf("%s/%s#%d", sig.Bead, sig.Name, sig.Seq), "task_id", sig.Bead, "skipped_missing_task")
			continue
		}
		sig.At = normTime(sig.At)
		if sig.At.IsZero() {
			sig.At = p.Now
		}
		sig.ExpiresAt = normTimePtr(sig.ExpiresAt)
		p.Signals = append(p.Signals, sig)
	}

	// 18. Resource leases & events
	for _, l := range state.Leases {
		if l.Lease != nil {
			cp := *l.Lease
			if cp.Holder.Bead != "" && !p.TaskSet[cp.Holder.Bead] {
				p.addDangling("qm_core.resource_leases", l.Resource, "holder_task_id", cp.Holder.Bead, "nulled_fk")
			}
			cp.AcquiredAt = normTime(cp.AcquiredAt)
			cp.ExpiresAt = normTime(cp.ExpiresAt)
			cp.RenewedAt = normTimePtr(cp.RenewedAt)
			cp.EndedAt = normTimePtr(cp.EndedAt)
			l.Lease = &cp
		}
		for i := range l.Events {
			l.Events[i].At = normTime(l.Events[i].At)
			l.Events[i].ExpiresAt = normTimePtr(l.Events[i].ExpiresAt)
		}
		p.Leases = append(p.Leases, l)
	}

	// 19. Watches
	for _, w := range state.Watches {
		if w.Bead != "" && !p.TaskSet[w.Bead] {
			p.addDangling("qm_core.watches", w.ID, "task_id", w.Bead, "nulled_fk")
		}
		w.CreatedAt = normTime(w.CreatedAt)
		w.NextCheck = normTime(w.NextCheck)
		w.ExpiresAt = normTimePtr(w.ExpiresAt)
		w.LastChecked = normTimePtr(w.LastChecked)
		p.Watches = append(p.Watches, w)
	}

	// 20. Timers
	for _, tm := range state.Timers {
		if tm.Bead != "" && !p.TaskSet[tm.Bead] {
			p.addDangling("qm_core.timers", tm.ID, "task_id", tm.Bead, "nulled_fk")
			tm.Bead = ""
		}
		if tm.V == 0 {
			tm.V = store.ProtocolVersion
		}
		tm.DueAt = normTime(tm.DueAt)
		tm.CreatedAt = normTime(tm.CreatedAt)
		tm.FiredAt = normTimePtr(tm.FiredAt)
		tm.CanceledAt = normTimePtr(tm.CanceledAt)
		p.Timers = append(p.Timers, tm)
	}

	// 21. Schedules
	if state.Schedules != nil {
		sc := store.ScheduleState{
			Version:   state.Schedules.Version,
			Schedules: map[string]store.ScheduleStateEntry{},
		}
		for _, name := range slices.Sorted(maps.Keys(state.Schedules.Schedules)) {
			ent := state.Schedules.Schedules[name]
			if ent.LastBeadID != "" && !p.TaskSet[ent.LastBeadID] {
				p.addDangling("qm_core.schedule_runs", name, "last_task_id", ent.LastBeadID, "nulled_fk")
			}
			ent.LastFiredAt = normTime(ent.LastFiredAt)
			ent.NextDueAt = normTime(ent.NextDueAt)
			sc.Schedules[name] = ent
		}
		p.Schedules = &sc
	}

	// 22. Snoozes
	if state.Snoozes != nil {
		for _, id := range slices.Sorted(maps.Keys(state.Snoozes.Beads)) {
			if !p.TaskSet[id] {
				p.addDangling("qm_core.task_snoozes", id, "task_id", id, "skipped_missing_task")
				continue
			}
			s := state.Snoozes.Beads[id]
			s.Until = normTime(s.Until)
			s.CreatedAt = normTime(s.CreatedAt)
			s.BeadUpdated = normTime(s.BeadUpdated)
			p.Snoozes[id] = s
		}
	}

	// 23. Source health
	if state.SourceHealth != nil {
		for _, src := range slices.Sorted(maps.Keys(state.SourceHealth.Sources)) {
			sh := state.SourceHealth.Sources[src]
			if sh.Source == "" {
				sh.Source = src
			}
			sh.LastOKAt = normTimePtr(sh.LastOKAt)
			sh.LastErrorAt = normTimePtr(sh.LastErrorAt)
			p.SourceHealth[src] = sh
		}
	}

	// 24. Plans
	for _, pl := range state.Plans {
		if pl.Plan.Bead != "" && !p.TaskSet[pl.Plan.Bead] {
			p.addDangling("qm_core.execution_plans", pl.Digest, "task_id", pl.Plan.Bead, "nulled_fk")
		}
		for i := range pl.Events {
			pl.Events[i].At = normTime(pl.Events[i].At)
			pl.Events[i].Expires = normTime(pl.Events[i].Expires)
		}
		p.Plans = append(p.Plans, pl)
	}

	// 25. Workflows
	for _, wf := range state.Workflows {
		if wf.Spec.Bead != "" && !p.TaskSet[wf.Spec.Bead] {
			p.addDangling("qm_core.workflows", wf.Spec.ID, "task_id", wf.Spec.Bead, "nulled_fk")
		}
		wf.Spec.Created = normTime(wf.Spec.Created)
		for i := range wf.Events {
			wf.Events[i].At = normTime(wf.Events[i].At)
		}
		p.Workflows = append(p.Workflows, wf)
	}

	// 26. Councils
	for _, c := range state.Councils {
		if c.Bead != "" && !p.TaskSet[c.Bead] {
			p.addDangling("qm_core.councils", c.Bead, "task_id", c.Bead, "nulled_fk")
		}
		for _, m := range c.Members {
			if m.HelperBead != "" && !p.TaskSet[m.HelperBead] {
				p.addDangling("qm_core.council_members", c.Bead+"/"+m.Role, "helper_task_id", m.HelperBead, "nulled_fk")
			}
		}
		c.StartedAt = normTime(c.StartedAt)
		c.UpdatedAt = normTime(c.UpdatedAt)
		p.Councils = append(p.Councils, c)
	}

	// 27. Tap used nonces (D9: never secret key!)
	for nonce, exp := range state.TapUsedNonces {
		nonce = strings.TrimSpace(nonce)
		if nonce == "" {
			continue
		}
		p.TapUsedNonces[nonce] = exp
	}

	// 28-31. Singletons & Layer-2 decisions
	p.NotifyStatus = state.NotifyStatus
	p.DesktopJournal = state.DesktopJournal
	p.InboxRunner = state.InboxRunner
	if state.DigestState != nil {
		ds := *state.DigestState
		ds.At = normTime(ds.At)
		p.DigestState = &ds
	}
	for _, d := range state.Layer2Decisions {
		d.RaisedAt = normTime(d.RaisedAt)
		d.LastRaisedAt = normTime(d.LastRaisedAt)
		p.Layer2Decisions = append(p.Layer2Decisions, d)
	}
	return nil
}

// targetEventSeq returns the minimum last_value for qm_core.events_seq_seq so
// the next EventStore.Append is strictly monotonic above both retained events
// and any pruned event_log_meta floor_seq / latest_seq watermark.
func (p *importPlan) targetEventSeq() int64 {
	seq := p.EventMaxSeq
	if p.EventFloorSeq-1 > seq {
		seq = p.EventFloorSeq - 1
	}
	if p.SourceEventMeta != nil && p.SourceEventMeta.LatestSeq > seq {
		seq = p.SourceEventMeta.LatestSeq
	}
	return seq
}

// normalizeReviewRounds scopes rounds to the active post-reset cycle, drops
// pre-reset history (so a reset from round 2 back to round 1 cannot retain a
// stale pre-reset round 2 row), collapses any remaining duplicate round numbers
// or head SHAs, and normalizes head SHAs to lowercase 40-char hex so
// qm_core.review_rounds' UNIQUE and CHECK constraints always hold.
func (p *importPlan) normalizeReviewRounds(taskID string, currentRound int, rounds []store.ReviewRound) []store.ReviewRound {
	if len(rounds) == 0 {
		return nil
	}
	activeStart := 0
	for i := 1; i < len(rounds); i++ {
		if rounds[i].Round > 0 && rounds[i-1].Round > 0 && rounds[i].Round <= rounds[i-1].Round {
			activeStart = i
		}
	}
	if currentRound > 0 && len(rounds) > currentRound {
		if tailStart := len(rounds) - currentRound; tailStart > activeStart {
			activeStart = tailStart
		}
	}
	for i := 0; i < activeStart; i++ {
		rd := rounds[i]
		sha := strings.ToLower(strings.TrimSpace(rd.HeadSHA))
		reason := "pre_reset_round"
		if !sha1HexRE.MatchString(sha) {
			sha = rd.HeadSHA
			reason = "invalid_head_sha"
		} else if rd.Round < 1 {
			reason = "invalid_round_number"
		}
		p.DedupedRounds = append(p.DedupedRounds, DedupedReviewRound{
			TaskID:  taskID,
			Round:   rd.Round,
			HeadSHA: sha,
			Reason:  reason,
		})
	}

	seenRound := map[int]bool{}
	seenSHA := map[string]bool{}
	var keptRev []store.ReviewRound
	for i := len(rounds) - 1; i >= activeStart; i-- {
		rd := rounds[i]
		sha := strings.ToLower(strings.TrimSpace(rd.HeadSHA))
		if !sha1HexRE.MatchString(sha) {
			p.DedupedRounds = append(p.DedupedRounds, DedupedReviewRound{
				TaskID:  taskID,
				Round:   rd.Round,
				HeadSHA: rd.HeadSHA,
				Reason:  "invalid_head_sha",
			})
			continue
		}
		if rd.Round < 1 {
			p.DedupedRounds = append(p.DedupedRounds, DedupedReviewRound{
				TaskID:  taskID,
				Round:   rd.Round,
				HeadSHA: sha,
				Reason:  "invalid_round_number",
			})
			continue
		}
		if seenSHA[sha] {
			p.DedupedRounds = append(p.DedupedRounds, DedupedReviewRound{
				TaskID:  taskID,
				Round:   rd.Round,
				HeadSHA: sha,
				Reason:  "duplicate_head_sha_pre_reset",
			})
			continue
		}
		if seenRound[rd.Round] {
			p.DedupedRounds = append(p.DedupedRounds, DedupedReviewRound{
				TaskID:  taskID,
				Round:   rd.Round,
				HeadSHA: sha,
				Reason:  "duplicate_round_pre_reset",
			})
			continue
		}
		seenSHA[sha] = true
		seenRound[rd.Round] = true
		rd.HeadSHA = sha
		rd.RequestedAt = normTime(rd.RequestedAt)
		rd.VerdictAt = normTime(rd.VerdictAt)
		rd.RoutedAt = normTime(rd.RoutedAt)
		keptRev = append(keptRev, rd)
	}
	slices.Reverse(keptRev)
	sort.Slice(keptRev, func(i, j int) bool { return keptRev[i].Round < keptRev[j].Round })
	return keptRev
}

func encodeAutonomyScope(scope string) (string, error) {
	if scope == autonomyGlobalScope {
		return "", fmt.Errorf("%w: autonomy scope %q is reserved", store.ErrInvalidInput, scope)
	}
	if scope == "" {
		return autonomyGlobalScope, nil
	}
	return scope, nil
}
