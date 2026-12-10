package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// ---------------------------------------------------------------------------
// Canonical projection types shared between source plan and Postgres reload
// so Tier 2 SHA-256 parity hashes compare identical normalized shapes.
// ---------------------------------------------------------------------------

type canonTask struct {
	ID                    string             `json:"id"`
	Title                 string             `json:"title"`
	Description           string             `json:"description"`
	Design                string             `json:"design"`
	AcceptanceCriteria    string             `json:"acceptance_criteria"`
	Status                string             `json:"status"`
	Priority              int                `json:"priority"`
	Type                  string             `json:"issue_type"`
	TaskKind              string             `json:"bead_kind"`
	Assignee              string             `json:"assignee"`
	ParentID              string             `json:"parent_id"`
	Incarnation           int                `json:"incarnation"`
	WaitGen               int64              `json:"wait_gen"`
	CriteriaRev           int                `json:"criteria_rev"`
	CriteriaDigest        string             `json:"criteria_digest"`
	DeliverableDigest     string             `json:"deliverable_digest"`
	EvidenceBundleDigest  string             `json:"evidence_bundle_digest"`
	VerifierContextDigest string             `json:"verifier_context_digest"`
	DeferUntil            *time.Time         `json:"defer_until,omitempty"`
	Pinned                bool               `json:"pinned"`
	Ephemeral             bool               `json:"ephemeral"`
	IsTemplate            bool               `json:"is_template"`
	CloseAdmissions       int                `json:"close_admissions"`
	ExemptAdmissions      int                `json:"exempt_admissions"`
	LastCloseEvalState    string             `json:"last_close_eval_state"`
	CloseReason           string             `json:"close_reason"`
	ClosedAt              *time.Time         `json:"closed_at,omitempty"`
	CreatedAt             time.Time          `json:"created_at"`
	UpdatedAt             time.Time          `json:"updated_at"`
	Notes                 []canonNote        `json:"notes"`
	Labels                []string           `json:"labels"`
	Deps                  []store.Dependency `json:"deps"`
}

type canonNote struct {
	Seq   int    `json:"seq"`
	Actor string `json:"actor"`
	Body  string `json:"body"`
}

type canonMemory struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	UpdatedBy string `json:"updated_by"`
}

type canonInboxItem struct {
	ID       string                `json:"id"`
	Bead     string                `json:"bead"`
	Kind     string                `json:"kind"`
	Summary  string                `json:"summary"`
	Clears   *store.InboxCondition `json:"clears,omitempty"`
	At       time.Time             `json:"at"`
	Archived bool                  `json:"archived"`
}

type canonDeskEvent struct {
	ID       string          `json:"id"`
	Event    store.DeskEvent `json:"event"`
	Archived bool            `json:"archived"`
}

type canonAutonomy struct {
	HasRow   bool                             `json:"has_row"`
	Saved    bool                             `json:"saved"`
	Level    *int                             `json:"level,omitempty"`
	Stopped  bool                             `json:"stopped"`
	Leases   map[string]store.AutonomyLease   `json:"leases"`
	Breakers map[string]store.AutonomyBreaker `json:"breakers"`
}

type canonVerify struct {
	Marks map[string]store.VerifyMark `json:"marks"`
	Repos map[string]store.VerifyRepo `json:"repos"`
}

type canonTicker struct {
	HasRow    bool                            `json:"has_row"`
	Meta      store.TickerState               `json:"meta"`
	Snapshots map[string]store.TickerSnapshot `json:"snapshots"`
	Heartbeat *store.TickerHeartbeat          `json:"heartbeat,omitempty"`
}

type canonOutbox struct {
	Messages []store.OutboxMessage `json:"messages"`
	Ledger   *store.OutboxLedger   `json:"ledger,omitempty"`
}

type canonDesk struct {
	Events      []canonDeskEvent       `json:"events"`
	Escalations *store.DeskEscalations `json:"escalations,omitempty"`
	Cursor      *store.DeskCursor      `json:"cursor,omitempty"`
}

type canonSingletons struct {
	NotifyStatus   *store.NotifyStatusFile `json:"notify_status,omitempty"`
	DesktopJournal *store.DesktopJournal   `json:"desktop_journal,omitempty"`
	InboxRunner    *store.InboxRunnerState `json:"inbox_runner,omitempty"`
	DigestState    *store.DigestState      `json:"digest_state,omitempty"`
}

func (p *importPlan) computeExpectedParity() error {
	// Tier 1: Exact row counts per entity class.
	c := p.TableCounts
	var openN, activeN, closedN, notesN, labelsN, depsN int
	for _, pt := range p.Tasks {
		switch pt.Task.Status {
		case store.StatusOpen:
			openN++
		case store.StatusClosed:
			closedN++
		default:
			if store.IsActiveStatus(pt.Task.Status) {
				activeN++
			}
		}
		notesN += len(pt.Notes)
		labelsN += len(pt.Labels)
		depsN += len(pt.LocalDeps) + len(pt.ExternalDeps)
	}
	c["tasks"] = len(p.Tasks)
	c["tasks_open"] = openN
	c["tasks_active"] = activeN
	c["tasks_closed"] = closedN
	c["task_notes"] = notesN
	c["task_labels"] = labelsN
	c["task_dependencies"] = depsN
	c["memories"] = len(p.Memories)
	c["events"] = len(p.Events)
	c["delegations"] = len(p.Delegations)
	dlgEvs := 0
	for _, d := range p.Delegations {
		dlgEvs += len(d.Events)
	}
	c["delegation_events"] = dlgEvs
	c["jobs"] = len(p.Jobs)
	jobEvs := 0
	for _, j := range p.Jobs {
		jobEvs += len(j.Events)
	}
	c["job_events"] = jobEvs
	c["job_answer_claims"] = len(p.JobClaims)
	c["task_holds"] = len(p.TaskHolds)
	c["idempotency_keys"] = len(p.IdempotencyKeys)
	c["review_loops"] = len(p.ReviewLoops)
	roundsN := 0
	for _, rl := range p.ReviewLoops {
		roundsN += len(rl.State.Rounds)
	}
	c["review_rounds"] = roundsN
	c["verify_marks"] = len(p.VerifyMarks)
	c["verify_repos"] = len(p.VerifyRepos)
	c["distill_proposals"] = len(p.Distill.Proposals)
	c["friction_reports"] = len(p.Friction)
	c["ticker_snapshots"] = len(p.Ticker.Snapshots)
	inboxActive, inboxArchived := 0, 0
	for _, it := range p.Inbox {
		if it.Archived {
			inboxArchived++
		} else {
			inboxActive++
		}
	}
	c["inbox_items"] = len(p.Inbox)
	c["inbox_active"] = inboxActive
	c["inbox_archived"] = inboxArchived
	deskActive, deskArchived := 0, 0
	for _, de := range p.DeskEvents {
		if de.Archived {
			deskArchived++
		} else {
			deskActive++
		}
	}
	c["desk_events"] = len(p.DeskEvents)
	c["desk_active"] = deskActive
	c["desk_archived"] = deskArchived
	c["outbox_messages"] = len(p.OutboxMessages)
	outboxCursors, outboxEntries := 0, 0
	if p.OutboxLedger != nil {
		outboxCursors = len(p.OutboxLedger.Channels)
		for _, ch := range p.OutboxLedger.Channels {
			outboxEntries += len(ch.Entries)
		}
	}
	c["outbox_channel_cursors"] = outboxCursors
	c["outbox_ledger_entries"] = outboxEntries
	c["autonomy_leases"] = len(p.Autonomy.Leases)
	c["autonomy_breakers"] = len(p.Autonomy.Breakers)
	c["journal_entries"] = len(p.Journal)
	c["question_cards"] = len(p.QuestionCards)
	c["task_milestones"] = len(p.Milestones)
	c["worker_messages"] = len(p.Messages)
	msgEvs := 0
	for _, m := range p.Messages {
		msgEvs += len(m.Events)
	}
	c["worker_message_events"] = msgEvs
	c["signals"] = len(p.Signals)
	c["resource_leases"] = len(p.Leases)
	leaseEvs := 0
	for _, l := range p.Leases {
		leaseEvs += len(l.Events)
	}
	c["resource_lease_events"] = leaseEvs
	c["watches"] = len(p.Watches)
	c["timers"] = len(p.Timers)
	schedN := 0
	if p.Schedules != nil {
		schedN = len(p.Schedules.Schedules)
	}
	c["schedule_runs"] = schedN
	c["task_snoozes"] = len(p.Snoozes)
	c["source_health"] = len(p.SourceHealth)
	c["execution_plans"] = len(p.Plans)
	planEvs := 0
	for _, pl := range p.Plans {
		planEvs += len(pl.Events)
	}
	c["execution_plan_events"] = planEvs
	c["workflows"] = len(p.Workflows)
	wfEvs := 0
	for _, wf := range p.Workflows {
		wfEvs += len(wf.Events)
	}
	c["workflow_events"] = wfEvs
	c["councils"] = len(p.Councils)
	councilMembers := 0
	for _, cl := range p.Councils {
		councilMembers += len(cl.Members)
	}
	c["council_members"] = councilMembers
	c["tap_used_nonces"] = len(p.TapUsedNonces)
	c["layer2_decisions"] = len(p.Layer2Decisions)
	c["auth_close_proofs"] = len(p.AuthProofs)
	if p.AuthSnapshot != nil {
		c["auth_installations"] = 1
		c["auth_commits"] = len(p.AuthCommits)
		c["auth_task_authority"] = len(p.AuthSnapshot.Beads)
		c["auth_decisions"] = len(p.AuthSnapshot.Decisions)
		c["auth_receipts"] = len(p.AuthSnapshot.Receipts)
		c["auth_targets"] = len(p.AuthSnapshot.Targets)
		c["auth_effect_slots"] = len(p.AuthSnapshot.EffectSlots)
		c["auth_used_child_instances"] = len(p.AuthSnapshot.UsedChildInstances)
		c["auth_obligations"] = len(p.AuthSnapshot.Obligations)
		c["auth_challenges"] = len(p.AuthSnapshot.Challenges)
		c["auth_submissions"] = len(p.AuthSnapshot.Submissions)
		c["auth_deliveries"] = len(p.AuthSnapshot.Deliveries)
		c["auth_cancellations"] = len(p.AuthSnapshot.Cancellations)
		c["auth_idempotency_keys"] = len(p.AuthSnapshot.Idempotency)
		c["auth_outbox"] = len(p.AuthSnapshot.Outbox)
		c["auth_audit_log"] = len(p.AuthSnapshot.Audit)
	} else {
		c["auth_installations"] = 0
		c["auth_commits"] = 0
	}

	// Tier 2: Canonical SHA-256 content hashes per domain.
	h := p.ParityHashes
	setHash := func(domain string, v any) error {
		sum, err := store.CanonicalSHA256(v)
		if err != nil {
			return fmt.Errorf("canonical hash %s: %w", domain, err)
		}
		h[domain] = sum
		return nil
	}

	// Tasks (sorted by ID)
	ctasks := make([]canonTask, 0, len(p.Tasks))
	for _, pt := range p.Tasks {
		t := pt.Task
		var closedAt *time.Time
		if t.Status == store.StatusClosed && !t.ClosedAt.IsZero() {
			u := normTime(t.ClosedAt)
			closedAt = &u
		}
		notes := make([]canonNote, len(pt.Notes))
		for i, n := range pt.Notes {
			notes[i] = canonNote{Seq: n.Seq, Actor: n.Actor, Body: n.Body}
		}
		deps := make([]store.Dependency, 0, len(pt.LocalDeps)+len(pt.ExternalDeps))
		deps = append(deps, pt.LocalDeps...)
		deps = append(deps, pt.ExternalDeps...)
		sortDeps(deps)
		ctasks = append(ctasks, canonTask{
			ID: t.ID, Title: t.Title, Description: t.Description, Design: t.Design,
			AcceptanceCriteria: t.AcceptanceCriteria, Status: t.Status, Priority: t.Priority,
			Type: t.Type, TaskKind: t.TaskKind, Assignee: t.Assignee, ParentID: pt.ParentID,
			Incarnation: t.Incarnation, WaitGen: t.WaitGen, CriteriaRev: t.CriteriaRev,
			CriteriaDigest: t.CriteriaDigest, DeliverableDigest: t.DeliverableDigest,
			EvidenceBundleDigest: t.EvidenceBundleDigest, VerifierContextDigest: t.VerifierContextDigest,
			DeferUntil: normTimePtr(t.DeferUntil), Pinned: t.Pinned, Ephemeral: t.Ephemeral,
			IsTemplate: t.IsTemplate, CloseAdmissions: t.CloseAdmissions, ExemptAdmissions: t.ExemptAdmissions,
			LastCloseEvalState: t.LastCloseEvalState, CloseReason: t.CloseReason, ClosedAt: closedAt,
			CreatedAt: normTime(t.CreatedAt), UpdatedAt: normTime(t.UpdatedAt),
			Notes: notes, Labels: nonNilStrs(pt.Labels), Deps: deps,
		})
	}
	sort.Slice(ctasks, func(i, j int) bool { return ctasks[i].ID < ctasks[j].ID })
	if err := setHash("tasks", ctasks); err != nil {
		return err
	}

	cmems := make([]canonMemory, len(p.Memories))
	for i, m := range p.Memories {
		cmems[i] = canonMemory{Key: m.Key, Value: m.Value, UpdatedBy: m.UpdatedBy}
	}
	if err := setHash("memories", cmems); err != nil {
		return err
	}
	if err := setHash("events", normalizeEventsForHash(p.Events)); err != nil {
		return err
	}
	if err := setHash("delegations", normalizeDelegationsForHash(p.Delegations)); err != nil {
		return err
	}
	if err := setHash("jobs", normalizeJobsForHash(p.Jobs, p.JobClaims, p.TaskHolds)); err != nil {
		return err
	}
	if err := setHash("idempotency_keys", normalizeIdemKeysForHash(p.IdempotencyKeys)); err != nil {
		return err
	}
	reviewLoops := make([]store.ReviewLoopState, len(p.ReviewLoops))
	for i, rl := range p.ReviewLoops {
		reviewLoops[i] = normalizeReviewLoopForHash(rl.State)
	}
	sort.Slice(reviewLoops, func(i, j int) bool { return reviewLoops[i].Bead < reviewLoops[j].Bead })
	if err := setHash("review_loops", reviewLoops); err != nil {
		return err
	}
	if err := setHash("verify", canonVerify{Marks: p.VerifyMarks, Repos: p.VerifyRepos}); err != nil {
		return err
	}
	if err := setHash("distill", normalizeDistillForHash(p.HasDistill, p.Distill)); err != nil {
		return err
	}
	if err := setHash("friction", normalizeFrictionForHash(p.Friction)); err != nil {
		return err
	}
	if err := setHash("ticker", normalizeTickerForHash(p.Ticker)); err != nil {
		return err
	}
	if err := setHash("inbox", normalizeInboxForHash(p.Inbox)); err != nil {
		return err
	}
	if err := setHash("desk", canonDesk{
		Events:      normalizeDeskEventsForHash(p.DeskEvents),
		Escalations: normalizeDeskEscalations(p.DeskEscalations),
		Cursor:      p.DeskCursor,
	}); err != nil {
		return err
	}
	if err := setHash("outbox", canonOutbox{
		Messages: nonNilSlice(p.OutboxMessages),
		Ledger:   normalizeOutboxLedger(p.OutboxLedger),
	}); err != nil {
		return err
	}
	if err := setHash("autonomy", canonAutonomy{
		HasRow:   p.Autonomy.HasRow,
		Saved:    p.Autonomy.Saved,
		Level:    p.Autonomy.Level,
		Stopped:  p.Autonomy.Stopped,
		Leases:   nonNilMap(p.Autonomy.Leases),
		Breakers: nonNilMap(p.Autonomy.Breakers),
	}); err != nil {
		return err
	}
	if err := setHash("journal", nonNilSlice(p.Journal)); err != nil {
		return err
	}
	if err := setHash("cards_milestones", struct {
		Cards      []store.QuestionCard    `json:"cards"`
		Milestones []store.MilestoneRecord `json:"milestones"`
	}{
		Cards:      normalizeQuestionCardsForHash(p.QuestionCards),
		Milestones: normalizeMilestonesForHash(p.Milestones),
	}); err != nil {
		return err
	}
	if err := setHash("worker_messages", normalizeWorkerMessagesForHash(p.Messages)); err != nil {
		return err
	}
	if err := setHash("signals", normalizeSignalsForHash(p.Signals)); err != nil {
		return err
	}
	if err := setHash("resource_leases", normalizeLeasesForHash(p.Leases)); err != nil {
		return err
	}
	if err := setHash("watches_timers", struct {
		Watches []store.Watch `json:"watches"`
		Timers  []store.Timer `json:"timers"`
	}{
		Watches: nonNilSlice(p.Watches),
		Timers:  nonNilSlice(p.Timers),
	}); err != nil {
		return err
	}
	if err := setHash("schedules_snoozes_health", struct {
		Schedules    map[string]store.ScheduleStateEntry `json:"schedules"`
		Snoozes      map[string]store.SnoozeEntry        `json:"snoozes"`
		SourceHealth map[string]store.SourceHealth       `json:"source_health"`
	}{
		Schedules:    schedulesMapOrEmpty(p.Schedules),
		Snoozes:      nonNilMap(p.Snoozes),
		SourceHealth: nonNilMap(p.SourceHealth),
	}); err != nil {
		return err
	}
	if err := setHash("plans_workflows_councils", struct {
		Plans     []LegacyPlan         `json:"plans"`
		Workflows []LegacyWorkflow     `json:"workflows"`
		Councils  []store.CouncilState `json:"councils"`
	}{
		Plans:     nonNilSlice(p.Plans),
		Workflows: nonNilSlice(p.Workflows),
		Councils:  nonNilSlice(p.Councils),
	}); err != nil {
		return err
	}
	if err := setHash("tap_used_nonces", nonNilMap(p.TapUsedNonces)); err != nil {
		return err
	}
	if err := setHash("singletons", canonSingletons{
		NotifyStatus:   p.NotifyStatus,
		DesktopJournal: p.DesktopJournal,
		InboxRunner:    p.InboxRunner,
		DigestState:    p.DigestState,
	}); err != nil {
		return err
	}
	if err := setHash("layer2_decisions", nonNilSlice(p.Layer2Decisions)); err != nil {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// 3-tier parity certification inside a PostgreSQL transaction
// ---------------------------------------------------------------------------

func verifyPlanInTx(ctx context.Context, tx pgx.Tx, plan *importPlan, rep *ImportReport) error {
	var failures []string

	// Tier 1: Row counts
	targetCounts, err := queryTargetCountsTx(ctx, tx, plan.AuthSnapshot != nil)
	if err != nil {
		return err
	}
	rep.TargetTableCounts = targetCounts
	for _, k := range slices.Sorted(maps.Keys(plan.TableCounts)) {
		want := plan.TableCounts[k]
		got := targetCounts[k]
		if got != want {
			failures = append(failures, fmt.Sprintf("tier1 count mismatch for %s: got %d, want %d", k, got, want))
		}
	}

	// Tier 2: Canonical content hashes + WaitAuthority ComputeStateRoot
	targetHashes, err := computeTargetParityHashesTx(ctx, tx)
	if err != nil {
		return err
	}
	rep.TargetParityHashes = targetHashes
	for _, k := range slices.Sorted(maps.Keys(plan.ParityHashes)) {
		want := plan.ParityHashes[k]
		got := targetHashes[k]
		if got != want {
			failures = append(failures, fmt.Sprintf("tier2 canonical SHA-256 mismatch for %s: got %s, want %s", k, got, want))
		}
	}

	if plan.AuthSnapshot != nil {
		loadedSnap, err := loadAuthSnapshotTx(ctx, tx, plan.AuthSnapshot.Meta.InstallationID)
		if err != nil {
			failures = append(failures, fmt.Sprintf("tier2 load wait_authority snapshot: %v", err))
			rep.StateRootParity = false
		} else {
			gotRoot := waitauthority.ComputeStateRoot(loadedSnap)
			rep.StateRootTarget = gotRoot
			rep.StateRootParity = (gotRoot == plan.StateRoot)
			if !rep.StateRootParity {
				failures = append(failures, fmt.Sprintf("tier2 waitauthority ComputeStateRoot mismatch: got %s, want %s", gotRoot, plan.StateRoot))
			}
		}
	} else {
		rep.StateRootParity = true
	}

	// Tier 3: Behavioral & relational invariants
	// 3a. ready_tasks view parity against source ready set
	gotReady, err := queryReadyIDsTx(ctx, tx)
	if err != nil {
		return err
	}
	wantReady := nonNilStrs(plan.ReadyIDs)
	rep.ReadyTasksParity = slices.Equal(gotReady, wantReady)
	if !rep.ReadyTasksParity {
		failures = append(failures, fmt.Sprintf("tier3 ready_tasks mismatch: got %v, want %v", gotReady, wantReady))
	}

	// 3b. Zero closed tasks missing closed_at, close_admissions > 0, or close_proof
	var invalidClosed int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM qm_core.tasks t
		WHERE t.status = 'closed' AND (
			t.closed_at IS NULL
			OR t.close_admissions <= 0
			OR NOT EXISTS (
				SELECT 1 FROM qm_auth.close_proofs p
				WHERE p.task_id = t.id AND p.task_incarnation = t.incarnation
			)
		)`).Scan(&invalidClosed); err != nil {
		return fmt.Errorf("tier3 check closed task invariants: %w", err)
	}
	if invalidClosed > 0 {
		failures = append(failures, fmt.Sprintf("tier3 %d closed tasks lack closed_at, close_admissions>0, or close_proof", invalidClosed))
	}

	// 3c. Zero duplicate (task_id, head_sha) or (task_id, round) in review_rounds
	var dupRounds int
	if err := tx.QueryRow(ctx, `
		SELECT (
			SELECT count(*) FROM (SELECT task_id, head_sha FROM qm_core.review_rounds GROUP BY task_id, head_sha HAVING count(*) > 1) a
		) + (
			SELECT count(*) FROM (SELECT task_id, round FROM qm_core.review_rounds GROUP BY task_id, round HAVING count(*) > 1) b
		)`).Scan(&dupRounds); err != nil {
		return fmt.Errorf("tier3 check duplicate review rounds: %w", err)
	}
	if dupRounds > 0 {
		failures = append(failures, fmt.Sprintf("tier3 found %d duplicate review_rounds groups", dupRounds))
	}

	// 3d. Zero dangling active task FKs across core & operational tables
	danglingSQL := []struct {
		label string
		sql   string
	}{
		{"tasks.parent_id", `SELECT count(*) FROM qm_core.tasks t WHERE t.parent_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM qm_core.tasks p WHERE p.id = t.parent_id)`},
		{"task_dependencies.depends_on_task_id", `SELECT count(*) FROM qm_core.task_dependencies d WHERE d.depends_on_task_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM qm_core.tasks t WHERE t.id = d.depends_on_task_id)`},
		{"review_loops.task_id", `SELECT count(*) FROM qm_core.review_loops r WHERE NOT EXISTS (SELECT 1 FROM qm_core.tasks t WHERE t.id = r.task_id)`},
		{"verify_marks.task_id", `SELECT count(*) FROM qm_core.verify_marks v WHERE NOT EXISTS (SELECT 1 FROM qm_core.tasks t WHERE t.id = v.task_id)`},
		{"question_cards.task_id", `SELECT count(*) FROM qm_core.question_cards q WHERE NOT EXISTS (SELECT 1 FROM qm_core.tasks t WHERE t.id = q.task_id)`},
		{"task_holds.task_id", `SELECT count(*) FROM qm_core.task_holds h WHERE NOT EXISTS (SELECT 1 FROM qm_core.tasks t WHERE t.id = h.task_id)`},
		{"task_snoozes.task_id", `SELECT count(*) FROM qm_core.task_snoozes s WHERE NOT EXISTS (SELECT 1 FROM qm_core.tasks t WHERE t.id = s.task_id)`},
	}
	for _, chk := range danglingSQL {
		var n int
		if err := tx.QueryRow(ctx, chk.sql).Scan(&n); err != nil {
			return fmt.Errorf("tier3 check %s: %w", chk.label, err)
		}
		if n > 0 {
			failures = append(failures, fmt.Sprintf("tier3 %s has %d dangling FK rows", chk.label, n))
		}
	}

	// 3e. WaitAuthority commit chain continuity & installation tip check
	commitChainOK, chainErrs, err := verifyAuthCommitChainTx(ctx, tx, plan)
	if err != nil {
		return err
	}
	rep.CommitChainValid = commitChainOK
	failures = append(failures, chainErrs...)

	// 3f. Store identity schema_epoch bump & event cursor epoch rotation + sequence floor
	var idEpoch int64
	var idInst, idLin string
	if err := tx.QueryRow(ctx, `SELECT installation_id, history_lineage, schema_epoch FROM qm_core.store_identity WHERE id = 1`).
		Scan(&idInst, &idLin, &idEpoch); err != nil {
		failures = append(failures, fmt.Sprintf("tier3 store_identity missing: %v", err))
	} else {
		rep.SchemaEpoch = idEpoch
		rep.InstallationID = idInst
		rep.HistoryLineage = idLin
		if idEpoch < 2 {
			failures = append(failures, fmt.Sprintf("tier3 store_identity.schema_epoch=%d was not bumped (>=2)", idEpoch))
		}
	}
	if len(plan.Events) > 0 || plan.SourceEventMeta != nil {
		var pgEventEpoch string
		if err := tx.QueryRow(ctx, `SELECT epoch FROM qm_core.event_log_meta WHERE id = 1`).Scan(&pgEventEpoch); err != nil {
			failures = append(failures, fmt.Sprintf("tier3 event_log_meta missing: %v", err))
		} else {
			rep.EventLogEpoch = pgEventEpoch
			if plan.SourceEventMeta != nil && plan.SourceEventMeta.Epoch != "" && pgEventEpoch == plan.SourceEventMeta.Epoch {
				failures = append(failures, fmt.Sprintf("tier3 event_log_meta.epoch %q was not rotated past legacy epoch", pgEventEpoch))
			}
		}
		if targetSeq := plan.targetEventSeq(); targetSeq > 0 {
			var lastVal int64
			var isCalled bool
			if err := tx.QueryRow(ctx, `SELECT last_value, is_called FROM qm_core.events_seq_seq`).Scan(&lastVal, &isCalled); err != nil {
				// Fallback via pg_get_serial_sequence if sequence name differs.
				var seqName string
				if serr := tx.QueryRow(ctx, `SELECT pg_get_serial_sequence('qm_core.events', 'seq')`).Scan(&seqName); serr != nil || seqName == "" {
					failures = append(failures, fmt.Sprintf("tier3 events sequence lookup failed: %v", err))
				} else if qerr := tx.QueryRow(ctx, `SELECT last_value, is_called FROM `+seqName).Scan(&lastVal, &isCalled); qerr != nil {
					failures = append(failures, fmt.Sprintf("tier3 events sequence read failed: %v", qerr))
				} else if !isCalled || lastVal < targetSeq {
					failures = append(failures, fmt.Sprintf("tier3 events sequence last_value=%d (called=%v) < target_seq=%d", lastVal, isCalled, targetSeq))
				}
			} else if !isCalled || lastVal < targetSeq {
				failures = append(failures, fmt.Sprintf("tier3 events sequence last_value=%d (called=%v) < target_seq=%d", lastVal, isCalled, targetSeq))
			}
		}
	}

	// 3g. D9 key hygiene confirmation
	if !rep.KeyHygiene.OK {
		failures = append(failures, "tier3 D9 key hygiene check failed")
	}

	rep.ParityFailures = failures
	rep.Verified = len(failures) == 0
	if len(failures) > 0 {
		return fmt.Errorf("%w: %s", ErrParityMismatch, strings.Join(failures, "; "))
	}
	return nil
}

func queryTargetCountsTx(ctx context.Context, tx pgx.Tx, hasAuth bool) (map[string]int, error) {
	queries := map[string]string{
		"tasks":                  `SELECT count(*) FROM qm_core.tasks`,
		"tasks_open":             `SELECT count(*) FROM qm_core.tasks WHERE status = 'open'`,
		"tasks_active":           `SELECT count(*) FROM qm_core.tasks WHERE status IN ('in_progress','needs_me','blocked')`,
		"tasks_closed":           `SELECT count(*) FROM qm_core.tasks WHERE status = 'closed'`,
		"task_notes":             `SELECT count(*) FROM qm_core.task_notes`,
		"task_labels":            `SELECT count(*) FROM qm_core.task_labels`,
		"task_dependencies":      `SELECT count(*) FROM qm_core.task_dependencies`,
		"memories":               `SELECT count(*) FROM qm_core.memories`,
		"events":                 `SELECT count(*) FROM qm_core.events`,
		"delegations":            `SELECT count(*) FROM qm_core.delegations`,
		"delegation_events":      `SELECT count(*) FROM qm_core.delegation_events`,
		"jobs":                   `SELECT count(*) FROM qm_core.jobs`,
		"job_events":             `SELECT count(*) FROM qm_core.job_events`,
		"job_answer_claims":      `SELECT count(*) FROM qm_core.job_answer_claims`,
		"task_holds":             `SELECT count(*) FROM qm_core.task_holds`,
		"idempotency_keys":       `SELECT count(*) FROM qm_core.idempotency_keys`,
		"review_loops":           `SELECT count(*) FROM qm_core.review_loops`,
		"review_rounds":          `SELECT count(*) FROM qm_core.review_rounds`,
		"verify_marks":           `SELECT count(*) FROM qm_core.verify_marks`,
		"verify_repos":           `SELECT count(*) FROM qm_core.verify_repos`,
		"distill_proposals":      `SELECT count(*) FROM qm_core.distill_proposals`,
		"friction_reports":       `SELECT count(*) FROM qm_core.friction_reports`,
		"ticker_snapshots":       `SELECT count(*) FROM qm_core.ticker_snapshots`,
		"inbox_items":            `SELECT count(*) FROM qm_core.inbox_items`,
		"inbox_active":           `SELECT count(*) FROM qm_core.inbox_items WHERE archived_at IS NULL`,
		"inbox_archived":         `SELECT count(*) FROM qm_core.inbox_items WHERE archived_at IS NOT NULL`,
		"desk_events":            `SELECT count(*) FROM qm_core.desk_events`,
		"desk_active":            `SELECT count(*) FROM qm_core.desk_events WHERE archived_at IS NULL`,
		"desk_archived":          `SELECT count(*) FROM qm_core.desk_events WHERE archived_at IS NOT NULL`,
		"outbox_messages":        `SELECT count(*) FROM qm_core.outbox_messages WHERE delivered_at IS NULL`,
		"outbox_channel_cursors": `SELECT count(*) FROM qm_core.outbox_channel_cursors`,
		"outbox_ledger_entries":  `SELECT count(*) FROM qm_core.outbox_ledger_entries`,
		"autonomy_leases":        `SELECT count(*) FROM qm_core.autonomy_leases`,
		"autonomy_breakers":      `SELECT count(*) FROM qm_core.autonomy_breakers`,
		"journal_entries":        `SELECT count(*) FROM qm_core.journal_entries`,
		"question_cards":         `SELECT count(*) FROM qm_core.question_cards`,
		"task_milestones":        `SELECT count(*) FROM qm_core.task_milestones`,
		"worker_messages":        `SELECT count(*) FROM qm_core.worker_messages`,
		"worker_message_events":  `SELECT count(*) FROM qm_core.worker_message_events`,
		"signals":                `SELECT count(*) FROM qm_core.signals`,
		"resource_leases":        `SELECT count(*) FROM qm_core.resource_leases`,
		"resource_lease_events":  `SELECT count(*) FROM qm_core.resource_lease_events`,
		"watches":                `SELECT count(*) FROM qm_core.watches`,
		"timers":                 `SELECT count(*) FROM qm_core.timers`,
		"schedule_runs":          `SELECT count(*) FROM qm_core.schedule_runs`,
		"task_snoozes":           `SELECT count(*) FROM qm_core.task_snoozes`,
		"source_health":          `SELECT count(*) FROM qm_core.source_health`,
		"execution_plans":        `SELECT count(*) FROM qm_core.execution_plans`,
		"execution_plan_events":  `SELECT count(*) FROM qm_core.execution_plan_events`,
		"workflows":              `SELECT count(*) FROM qm_core.workflows`,
		"workflow_events":        `SELECT count(*) FROM qm_core.workflow_events`,
		"councils":               `SELECT count(*) FROM qm_core.councils`,
		"council_members":        `SELECT count(*) FROM qm_core.council_members`,
		"tap_used_nonces":        `SELECT count(*) FROM qm_core.tap_used_nonces`,
		"layer2_decisions":       `SELECT count(*) FROM qm_core.layer2_decisions`,
		"auth_close_proofs":      `SELECT count(*) FROM qm_auth.close_proofs`,
		"auth_installations":     `SELECT count(*) FROM qm_auth.installations`,
		"auth_commits":           `SELECT count(*) FROM qm_auth.commits`,
	}
	if hasAuth {
		queries["auth_task_authority"] = `SELECT count(*) FROM qm_auth.task_authority`
		queries["auth_decisions"] = `SELECT count(*) FROM qm_auth.decisions`
		queries["auth_receipts"] = `SELECT count(*) FROM qm_auth.receipts`
		queries["auth_targets"] = `SELECT count(*) FROM qm_auth.targets`
		queries["auth_effect_slots"] = `SELECT count(*) FROM qm_auth.effect_slots`
		queries["auth_used_child_instances"] = `SELECT count(*) FROM qm_auth.used_child_instances`
		queries["auth_obligations"] = `SELECT count(*) FROM qm_auth.obligations`
		queries["auth_challenges"] = `SELECT count(*) FROM qm_auth.challenges`
		queries["auth_submissions"] = `SELECT count(*) FROM qm_auth.submissions`
		queries["auth_deliveries"] = `SELECT count(*) FROM qm_auth.deliveries`
		queries["auth_cancellations"] = `SELECT count(*) FROM qm_auth.cancellations`
		queries["auth_idempotency_keys"] = `SELECT count(*) FROM qm_auth.idempotency_keys`
		queries["auth_outbox"] = `SELECT count(*) FROM qm_auth.outbox`
		queries["auth_audit_log"] = `SELECT count(*) FROM qm_auth.audit_log`
	}
	out := make(map[string]int, len(queries))
	for _, k := range slices.Sorted(maps.Keys(queries)) {
		var n int
		if err := tx.QueryRow(ctx, queries[k]).Scan(&n); err != nil {
			return nil, fmt.Errorf("count %s: %w", k, err)
		}
		out[k] = n
	}
	return out, nil
}

func queryReadyIDsTx(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM qm_core.ready_tasks ORDER BY priority ASC, created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("query qm_core.ready_tasks: %w", err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func verifyAuthCommitChainTx(ctx context.Context, tx pgx.Tx, plan *importPlan) (bool, []string, error) {
	if plan.AuthSnapshot == nil {
		return true, nil, nil
	}
	instID := plan.AuthSnapshot.Meta.InstallationID
	var instPos int64
	var instRoot string
	if err := tx.QueryRow(ctx, `SELECT commit_pos, state_root FROM qm_auth.installations WHERE installation_id = $1`, instID).
		Scan(&instPos, &instRoot); err != nil {
		return false, []string{fmt.Sprintf("tier3 qm_auth.installations missing %q: %v", instID, err)}, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT commit_pos, fence_term, prev_state_root, new_state_root
		FROM qm_auth.commits WHERE installation_id = $1 ORDER BY commit_pos ASC`, instID)
	if err != nil {
		return false, nil, fmt.Errorf("query qm_auth.commits: %w", err)
	}
	defer rows.Close()
	type crow struct {
		pos  int64
		term int64
		prev string
		next string
	}
	var commits []crow
	for rows.Next() {
		var r crow
		if err := rows.Scan(&r.pos, &r.term, &r.prev, &r.next); err != nil {
			return false, nil, err
		}
		commits = append(commits, r)
	}
	if err := rows.Err(); err != nil {
		return false, nil, err
	}
	var errs []string
	for i := 1; i < len(commits); i++ {
		if commits[i].pos != commits[i-1].pos+1 {
			errs = append(errs, fmt.Sprintf("tier3 qm_auth.commits gap %d -> %d", commits[i-1].pos, commits[i].pos))
		}
		if commits[i].prev != commits[i-1].next {
			errs = append(errs, fmt.Sprintf("tier3 qm_auth.commits hash chain break at pos %d", commits[i].pos))
		}
	}
	if len(commits) > 0 {
		last := commits[len(commits)-1]
		if last.pos != instPos {
			errs = append(errs, fmt.Sprintf("tier3 qm_auth.commits tip pos %d != installation commit_pos %d", last.pos, instPos))
		}
		if last.next != instRoot {
			errs = append(errs, fmt.Sprintf("tier3 qm_auth.commits tip root %s != installation state_root %s", last.next, instRoot))
		}
	}
	return len(errs) == 0, errs, nil
}

// ---------------------------------------------------------------------------
// Tier 2 target reloads from PostgreSQL inside tx
// ---------------------------------------------------------------------------

func computeTargetParityHashesTx(ctx context.Context, tx pgx.Tx) (map[string]string, error) {
	h := map[string]string{}
	setHash := func(domain string, v any) error {
		sum, err := store.CanonicalSHA256(v)
		if err != nil {
			return fmt.Errorf("target canonical hash %s: %w", domain, err)
		}
		h[domain] = sum
		return nil
	}

	// 1. Tasks + notes + labels + deps
	ctasks, err := loadCanonTasksTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("tasks", ctasks); err != nil {
		return nil, err
	}

	// 2. Memories
	cmems, err := loadCanonMemoriesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("memories", cmems); err != nil {
		return nil, err
	}

	// 3. Events
	evs, err := loadEventsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("events", normalizeEventsForHash(evs)); err != nil {
		return nil, err
	}

	// 4. Delegations
	dlgs, err := loadDelegationsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("delegations", normalizeDelegationsForHash(dlgs)); err != nil {
		return nil, err
	}

	// 5. Jobs + claims + holds
	jobs, claims, holds, err := loadJobsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("jobs", normalizeJobsForHash(jobs, claims, holds)); err != nil {
		return nil, err
	}

	// 6. Operational idempotency keys
	idems, err := loadIdemKeysTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("idempotency_keys", normalizeIdemKeysForHash(idems)); err != nil {
		return nil, err
	}

	// 7. Review loops
	rls, err := loadReviewLoopsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("review_loops", rls); err != nil {
		return nil, err
	}

	// 8. Verify
	ver, err := loadVerifyTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("verify", ver); err != nil {
		return nil, err
	}

	// 9. Distill
	hasDistill, dist, err := loadDistillTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("distill", normalizeDistillForHash(hasDistill, dist)); err != nil {
		return nil, err
	}

	// 10. Friction
	fric, err := loadFrictionTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("friction", normalizeFrictionForHash(fric)); err != nil {
		return nil, err
	}

	// 11. Ticker
	tkr, err := loadTickerTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("ticker", tkr); err != nil {
		return nil, err
	}

	// 12. Inbox
	inb, err := loadInboxTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("inbox", inb); err != nil {
		return nil, err
	}

	// 13. Desk
	desk, err := loadDeskTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("desk", desk); err != nil {
		return nil, err
	}

	// 14. Outbox
	ob, err := loadOutboxTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("outbox", ob); err != nil {
		return nil, err
	}

	// 15. Autonomy
	auto, err := loadAutonomyTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("autonomy", auto); err != nil {
		return nil, err
	}

	// 16. Journal
	jrn, err := loadJournalTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("journal", nonNilSlice(jrn)); err != nil {
		return nil, err
	}

	// 17. Cards & milestones
	cards, milestones, err := loadCardsAndMilestonesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("cards_milestones", struct {
		Cards      []store.QuestionCard    `json:"cards"`
		Milestones []store.MilestoneRecord `json:"milestones"`
	}{
		Cards:      normalizeQuestionCardsForHash(cards),
		Milestones: normalizeMilestonesForHash(milestones),
	}); err != nil {
		return nil, err
	}

	// 18. Worker messages
	msgs, err := loadWorkerMessagesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("worker_messages", normalizeWorkerMessagesForHash(msgs)); err != nil {
		return nil, err
	}

	// 19. Signals
	sigs, err := loadSignalsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("signals", normalizeSignalsForHash(sigs)); err != nil {
		return nil, err
	}

	// 20. Resource leases
	leases, err := loadLeasesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("resource_leases", normalizeLeasesForHash(leases)); err != nil {
		return nil, err
	}

	// 21. Watches & timers
	watches, timers, err := loadWatchesAndTimersTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("watches_timers", struct {
		Watches []store.Watch `json:"watches"`
		Timers  []store.Timer `json:"timers"`
	}{
		Watches: nonNilSlice(watches),
		Timers:  nonNilSlice(timers),
	}); err != nil {
		return nil, err
	}

	// 22. Schedules, snoozes, source health
	scheds, snoozes, health, err := loadSchedulesSnoozesHealthTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("schedules_snoozes_health", struct {
		Schedules    map[string]store.ScheduleStateEntry `json:"schedules"`
		Snoozes      map[string]store.SnoozeEntry        `json:"snoozes"`
		SourceHealth map[string]store.SourceHealth       `json:"source_health"`
	}{
		Schedules:    nonNilMap(scheds),
		Snoozes:      nonNilMap(snoozes),
		SourceHealth: nonNilMap(health),
	}); err != nil {
		return nil, err
	}

	// 23. Plans, workflows, councils
	plans, wfs, councils, err := loadPlansWorkflowsCouncilsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("plans_workflows_councils", struct {
		Plans     []LegacyPlan         `json:"plans"`
		Workflows []LegacyWorkflow     `json:"workflows"`
		Councils  []store.CouncilState `json:"councils"`
	}{
		Plans:     nonNilSlice(plans),
		Workflows: nonNilSlice(wfs),
		Councils:  nonNilSlice(councils),
	}); err != nil {
		return nil, err
	}

	// 24. Tap used nonces
	nonces, err := loadTapUsedNoncesTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("tap_used_nonces", nonNilMap(nonces)); err != nil {
		return nil, err
	}

	// 25. Singletons
	sings, err := loadSingletonsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("singletons", sings); err != nil {
		return nil, err
	}

	// 26. Layer-2 decisions
	l2, err := loadLayer2DecisionsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err := setHash("layer2_decisions", nonNilSlice(l2)); err != nil {
		return nil, err
	}
	return h, nil
}

// ---------------------------------------------------------------------------
// Individual PostgreSQL table loaders for Tier 2 parity
// ---------------------------------------------------------------------------

func loadCanonTasksTx(ctx context.Context, tx pgx.Tx) ([]canonTask, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, title, description, design, acceptance_criteria, status, priority,
			issue_type, bead_kind, assignee, COALESCE(parent_id, ''), incarnation, wait_gen,
			criteria_rev, criteria_digest, deliverable_digest, evidence_bundle_digest,
			verifier_context_digest, defer_until, pinned, ephemeral, is_template,
			close_admissions, exempt_admissions, last_close_eval_state, close_reason,
			closed_at, created_at, updated_at
		FROM qm_core.tasks ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []canonTask{}
	idxByID := map[string]int{}
	for rows.Next() {
		var ct canonTask
		var deferUntil, closedAt *time.Time
		if err := rows.Scan(&ct.ID, &ct.Title, &ct.Description, &ct.Design, &ct.AcceptanceCriteria,
			&ct.Status, &ct.Priority, &ct.Type, &ct.TaskKind, &ct.Assignee, &ct.ParentID,
			&ct.Incarnation, &ct.WaitGen, &ct.CriteriaRev, &ct.CriteriaDigest, &ct.DeliverableDigest,
			&ct.EvidenceBundleDigest, &ct.VerifierContextDigest, &deferUntil, &ct.Pinned,
			&ct.Ephemeral, &ct.IsTemplate, &ct.CloseAdmissions, &ct.ExemptAdmissions,
			&ct.LastCloseEvalState, &ct.CloseReason, &closedAt, &ct.CreatedAt, &ct.UpdatedAt); err != nil {
			return nil, err
		}
		ct.DeferUntil = normTimePtr(deferUntil)
		ct.ClosedAt = normTimePtr(closedAt)
		ct.CreatedAt = normTime(ct.CreatedAt)
		ct.UpdatedAt = normTime(ct.UpdatedAt)
		ct.Notes = []canonNote{}
		ct.Labels = []string{}
		ct.Deps = []store.Dependency{}
		idxByID[ct.ID] = len(out)
		out = append(out, ct)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	nrows, err := tx.Query(ctx, `SELECT task_id, seq, actor, body FROM qm_core.task_notes ORDER BY task_id, seq`)
	if err != nil {
		return nil, err
	}
	defer nrows.Close()
	for nrows.Next() {
		var tid string
		var n canonNote
		if err := nrows.Scan(&tid, &n.Seq, &n.Actor, &n.Body); err != nil {
			return nil, err
		}
		if idx, ok := idxByID[tid]; ok {
			out[idx].Notes = append(out[idx].Notes, n)
		}
	}
	if err := nrows.Err(); err != nil {
		return nil, err
	}

	lrows, err := tx.Query(ctx, `SELECT task_id, label FROM qm_core.task_labels ORDER BY task_id, label`)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var tid, lbl string
		if err := lrows.Scan(&tid, &lbl); err != nil {
			return nil, err
		}
		if idx, ok := idxByID[tid]; ok {
			out[idx].Labels = append(out[idx].Labels, lbl)
		}
	}
	if err := lrows.Err(); err != nil {
		return nil, err
	}

	drows, err := tx.Query(ctx, `SELECT task_id, COALESCE(depends_on_task_id, ''), COALESCE(depends_on_external, ''), dep_type FROM qm_core.task_dependencies ORDER BY task_id, id`)
	if err != nil {
		return nil, err
	}
	defer drows.Close()
	for drows.Next() {
		var tid, loc, ext, dtype string
		if err := drows.Scan(&tid, &loc, &ext, &dtype); err != nil {
			return nil, err
		}
		if idx, ok := idxByID[tid]; ok {
			if ext != "" {
				out[idx].Deps = append(out[idx].Deps, store.Dependency{DependsOn: ext, Type: dtype, IsExternal: true})
			} else {
				out[idx].Deps = append(out[idx].Deps, store.Dependency{DependsOn: loc, Type: dtype})
			}
		}
	}
	if err := drows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		sortDeps(out[i].Deps)
	}
	return out, nil
}

func loadCanonMemoriesTx(ctx context.Context, tx pgx.Tx) ([]canonMemory, error) {
	rows, err := tx.Query(ctx, `SELECT key, value, updated_by FROM qm_core.memories ORDER BY key ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []canonMemory{}
	for rows.Next() {
		var m canonMemory
		if err := rows.Scan(&m.Key, &m.Value, &m.UpdatedBy); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func loadEventsTx(ctx context.Context, tx pgx.Tx) ([]store.ProtocolEvent, error) {
	rows, err := tx.Query(ctx, `SELECT seq, payload FROM qm_core.events ORDER BY seq ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.ProtocolEvent{}
	for rows.Next() {
		var seq int64
		var raw []byte
		if err := rows.Scan(&seq, &raw); err != nil {
			return nil, err
		}
		var ev store.ProtocolEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, err
		}
		ev.Seq = seq
		out = append(out, ev)
	}
	return out, rows.Err()
}

func loadDelegationsTx(ctx context.Context, tx pgx.Tx) ([]LegacyDelegation, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, COALESCE(client_key, ''), goal, COALESCE(task_id, ''), created_by, created_at, deadline
		FROM qm_core.delegations ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LegacyDelegation{}
	idxByID := map[string]int{}
	for rows.Next() {
		var s store.DelegationSpec
		var deadline *time.Time
		s.Version = store.DelegationSchemaVersion
		if err := rows.Scan(&s.ID, &s.Key, &s.Goal, &s.Bead, &s.CreatedBy, &s.CreatedAt, &deadline); err != nil {
			return nil, err
		}
		s.CreatedAt = normTime(s.CreatedAt)
		s.Deadline = normTimePtr(deadline)
		idxByID[s.ID] = len(out)
		out = append(out, LegacyDelegation{Spec: s})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	erows, err := tx.Query(ctx, `
		SELECT delegation_id, at, state, canceled, notified, amended, summary, beads, error_text, by_actor, result_json
		FROM qm_core.delegation_events ORDER BY delegation_id, id`)
	if err != nil {
		return nil, err
	}
	defer erows.Close()
	for erows.Next() {
		var id string
		var ev store.DelegationEvent
		var beads []string
		var resRaw []byte
		if err := erows.Scan(&id, &ev.At, &ev.State, &ev.Canceled, &ev.Notified, &ev.Amended,
			&ev.Summary, &beads, &ev.Error, &ev.By, &resRaw); err != nil {
			return nil, err
		}
		ev.At = normTime(ev.At)
		if len(beads) > 0 {
			ev.Beads = beads
		}
		if len(resRaw) > 0 && string(resRaw) != "null" {
			var rr store.RunResult
			if err := json.Unmarshal(resRaw, &rr); err != nil {
				return nil, err
			}
			ev.Result = &rr
		}
		if idx, ok := idxByID[id]; ok {
			out[idx].Events = append(out[idx].Events, ev)
		}
	}
	return out, erows.Err()
}

func loadJobsTx(ctx context.Context, tx pgx.Tx) ([]LegacyJob, []store.JobClaim, []store.TaskHold, error) {
	rows, err := tx.Query(ctx, `SELECT id, client_key, request_json, created_at FROM qm_core.jobs ORDER BY id ASC`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	jobs := []LegacyJob{}
	idxByID := map[string]int{}
	for rows.Next() {
		var spec store.JobSpec
		var reqRaw []byte
		spec.Version = store.JobSchemaVersion
		if err := rows.Scan(&spec.ID, &spec.Key, &reqRaw, &spec.CreatedAt); err != nil {
			return nil, nil, nil, err
		}
		if err := json.Unmarshal(reqRaw, &spec.Request); err != nil {
			return nil, nil, nil, err
		}
		spec.CreatedAt = normTime(spec.CreatedAt)
		idxByID[spec.ID] = len(jobs)
		jobs = append(jobs, LegacyJob{Spec: spec})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	erows, err := tx.Query(ctx, `SELECT job_id, payload FROM qm_core.job_events ORDER BY job_id, id`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer erows.Close()
	for erows.Next() {
		var jid string
		var raw []byte
		if err := erows.Scan(&jid, &raw); err != nil {
			return nil, nil, nil, err
		}
		var ev store.JobEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, nil, nil, err
		}
		ev.At = normTime(ev.At)
		if idx, ok := idxByID[jid]; ok {
			jobs[idx].Events = append(jobs[idx].Events, ev)
		}
	}
	if err := erows.Err(); err != nil {
		return nil, nil, nil, err
	}

	crows, err := tx.Query(ctx, `SELECT kind, hash, job_id, task_id, claimed_at FROM qm_core.job_answer_claims ORDER BY claim_digest ASC`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer crows.Close()
	claims := []store.JobClaim{}
	for crows.Next() {
		var c store.JobClaim
		if err := crows.Scan(&c.Kind, &c.Hash, &c.JobID, &c.Bead, &c.At); err != nil {
			return nil, nil, nil, err
		}
		c.At = normTime(c.At)
		claims = append(claims, c)
	}
	if err := crows.Err(); err != nil {
		return nil, nil, nil, err
	}

	hrows, err := tx.Query(ctx, `SELECT task_id, COALESCE(job_id, ''), reason, by_actor, created_at FROM qm_core.task_holds ORDER BY task_id ASC`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer hrows.Close()
	holds := []store.TaskHold{}
	for hrows.Next() {
		var h store.TaskHold
		if err := hrows.Scan(&h.Bead, &h.JobID, &h.Why, &h.By, &h.At); err != nil {
			return nil, nil, nil, err
		}
		h.At = normTime(h.At)
		holds = append(holds, h)
	}
	return jobs, claims, holds, hrows.Err()
}

func loadIdemKeysTx(ctx context.Context, tx pgx.Tx) ([]store.IdempotencyKeyRecord, error) {
	rows, err := tx.Query(ctx, `
		SELECT family, client_key, version, request_digest, object_id, state, result_json, created_at, done_at
		FROM qm_core.idempotency_keys ORDER BY family, client_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.IdempotencyKeyRecord{}
	for rows.Next() {
		var r store.IdempotencyKeyRecord
		var resRaw []byte
		var doneAt *time.Time
		if err := rows.Scan(&r.Family, &r.Key, &r.V, &r.RequestDigest, &r.ID, &r.State, &resRaw, &r.CreatedAt, &doneAt); err != nil {
			return nil, err
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.DoneAt = normTimePtr(doneAt)
		if len(resRaw) > 0 && string(resRaw) != "null" {
			r.Result = resRaw
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func loadReviewLoopsTx(ctx context.Context, tx pgx.Tx) ([]store.ReviewLoopState, error) {
	rows, err := tx.Query(ctx, `
		SELECT task_id, COALESCE(reviewer_task_id, ''), reviewer_role, reviewer_spawned,
			spawned_reviewers, pending_resolve_tasks, max_rounds, state, current_round,
			last_head_sha, passed_head_sha, notified_head_sha, skipped_head_sha, skipped_gate,
			escalated_at, escalated_why, updated_at
		FROM qm_core.review_loops ORDER BY task_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.ReviewLoopState{}
	idxByID := map[string]int{}
	for rows.Next() {
		var st store.ReviewLoopState
		st.Version = store.ReviewLoopSchemaVersion
		var spawned, pending []string
		var escAt *time.Time
		if err := rows.Scan(&st.Bead, &st.ReviewerBead, &st.ReviewerRole, &st.ReviewerSpawned,
			&spawned, &pending, &st.MaxRounds, &st.State, &st.CurrentRound,
			&st.LastHeadSHA, &st.PassedHeadSHA, &st.NotifiedHeadSHA, &st.SkippedHeadSHA, &st.SkippedGate,
			&escAt, &st.EscalatedWhy, &st.UpdatedAt); err != nil {
			return nil, err
		}
		if len(spawned) > 0 {
			st.SpawnedReviewers = spawned
		}
		if len(pending) > 0 {
			st.PendingResolveBeads = pending
		}
		if escAt != nil {
			st.EscalatedAt = normTime(*escAt)
		}
		st.UpdatedAt = scanZeroTime(st.UpdatedAt)
		idxByID[st.Bead] = len(out)
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rrows, err := tx.Query(ctx, `
		SELECT task_id, round, head_sha, pr_url, reviewer_task_id, reviewer_role,
			matched_security_paths, requested_at, requested_by, verdict, summary,
			findings_json, later_items, verdict_at, verdict_by, routed_at, route_result
		FROM qm_core.review_rounds ORDER BY task_id ASC, round ASC`)
	if err != nil {
		return nil, err
	}
	defer rrows.Close()
	for rrows.Next() {
		var tid string
		var rd store.ReviewRound
		var secPaths, later []string
		var fRaw []byte
		var vAt, rAt *time.Time
		if err := rrows.Scan(&tid, &rd.Round, &rd.HeadSHA, &rd.PRURL, &rd.Reviewer, &rd.ReviewerRole,
			&secPaths, &rd.RequestedAt, &rd.RequestedBy, &rd.Verdict, &rd.Summary,
			&fRaw, &later, &vAt, &rd.VerdictBy, &rAt, &rd.RouteResult); err != nil {
			return nil, err
		}
		if len(secPaths) > 0 {
			rd.MatchedSecurityPaths = secPaths
		}
		if len(later) > 0 {
			rd.Later = later
		}
		if len(fRaw) > 0 {
			var fs []store.ReviewFinding
			if err := json.Unmarshal(fRaw, &fs); err != nil {
				return nil, err
			}
			if len(fs) > 0 {
				rd.Findings = fs
			}
		}
		rd.RequestedAt = scanZeroTime(rd.RequestedAt)
		if vAt != nil {
			rd.VerdictAt = normTime(*vAt)
		}
		if rAt != nil {
			rd.RoutedAt = normTime(*rAt)
		}
		if idx, ok := idxByID[tid]; ok {
			out[idx].Rounds = append(out[idx].Rounds, rd)
		}
	}
	if err := rrows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i] = normalizeReviewLoopForHash(out[i])
	}
	return out, nil
}

func loadVerifyTx(ctx context.Context, tx pgx.Tx) (canonVerify, error) {
	out := canonVerify{
		Marks: map[string]store.VerifyMark{},
		Repos: map[string]store.VerifyRepo{},
	}
	rows, err := tx.Query(ctx, `
		SELECT task_id, task_updated_at, linear_updated, prs_fingerprint, main_head_sha,
			description_snap, inputs_json, evidence_json, line, acted, rejected,
			rejected_count, full_at, checked_at
		FROM qm_core.verify_marks`)
	if err != nil {
		return canonVerify{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id              string
			m               store.VerifyMark
			inRaw, evRaw    []byte
			rejected        []string
			upd, full, chkd time.Time
		)
		if err := rows.Scan(&id, &upd, &m.Linear, &m.PRs, &m.Main, &m.Desc, &inRaw, &evRaw,
			&m.Line, &m.Acted, &rejected, &m.RejectedN, &full, &chkd); err != nil {
			return canonVerify{}, err
		}
		m.Updated, m.FullAt, m.At = scanZeroTime(upd), scanZeroTime(full), scanZeroTime(chkd)
		if len(rejected) > 0 {
			m.Rejected = rejected
		}
		var in struct {
			Refs      []string         `json:"refs,omitempty"`
			Present   []string         `json:"present,omitempty"`
			Gone      []string         `json:"gone,omitempty"`
			FailedRun *store.ActionRun `json:"failed_run,omitempty"`
		}
		if len(inRaw) > 0 {
			if err := json.Unmarshal(inRaw, &in); err != nil {
				return canonVerify{}, err
			}
			m.Refs, m.Present, m.Gone, m.FailedRun = in.Refs, in.Present, in.Gone, in.FailedRun
		}
		if len(evRaw) > 0 {
			if err := json.Unmarshal(evRaw, &m.Evidence); err != nil {
				return canonVerify{}, err
			}
			if len(m.Evidence) == 0 {
				m.Evidence = nil
			}
		}
		out.Marks[id] = m
	}
	if err := rows.Err(); err != nil {
		return canonVerify{}, err
	}
	rrows, err := tx.Query(ctx, `SELECT repo_slug, head_sha, searched_at FROM qm_core.verify_repos`)
	if err != nil {
		return canonVerify{}, err
	}
	defer rrows.Close()
	for rrows.Next() {
		var slug, sha string
		var sr time.Time
		if err := rrows.Scan(&slug, &sha, &sr); err != nil {
			return canonVerify{}, err
		}
		out.Repos[slug] = store.VerifyRepo{Head: sha, Searched: scanZeroTime(sr)}
	}
	return out, rrows.Err()
}

func loadDistillTx(ctx context.Context, tx pgx.Tx) (bool, store.DistillState, error) {
	st := store.DistillState{Version: store.DistillSchemaVersion, Proposals: []store.DistillProposal{}}
	rows, err := tx.Query(ctx, `
		SELECT id, kind, status, class, signal, normalized_key, summary, occurrences, first_seen, last_seen,
			source_tasks, evidence, seen_fingerprints, action_json, approved_at, approved_by, approved_via,
			applied_at, applied_result, dismissed_at, dismissed_by, dismissed_via, dismiss_reason
		FROM qm_core.distill_proposals`)
	if err != nil {
		return false, store.DistillState{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			p                            store.DistillProposal
			first, last                  time.Time
			sources, evidence, fps       []string
			actionRaw                    []byte
			approved, applied, dismissed *time.Time
		)
		if err := rows.Scan(&p.ID, &p.Kind, &p.Status, &p.Class, &p.Signal, &p.NormalizedKey,
			&p.Summary, &p.Occurrences, &first, &last, &sources, &evidence, &fps, &actionRaw,
			&approved, &p.ApprovedBy, &p.ApprovedVia, &applied, &p.AppliedResult,
			&dismissed, &p.DismissedBy, &p.DismissedVia, &p.DismissReason); err != nil {
			return false, store.DistillState{}, err
		}
		p.FirstSeen, p.LastSeen = scanZeroTime(first), scanZeroTime(last)
		if len(sources) > 0 {
			p.SourceBeads = sources
		}
		if len(evidence) > 0 {
			p.Evidence = evidence
		}
		if len(fps) > 0 {
			p.SeenFingerprints = fps
		}
		if err := json.Unmarshal(actionRaw, &p.Action); err != nil {
			return false, store.DistillState{}, err
		}
		if approved != nil {
			p.ApprovedAt = normTime(*approved)
		}
		if applied != nil {
			p.AppliedAt = normTime(*applied)
		}
		if dismissed != nil {
			p.DismissedAt = normTime(*dismissed)
		}
		st.Proposals = append(st.Proposals, p)
	}
	if err := rows.Err(); err != nil {
		return false, store.DistillState{}, err
	}
	store.SortDistillProposals(st.Proposals)
	var scan *time.Time
	err = tx.QueryRow(ctx, `SELECT last_scan_at FROM qm_core.distill_scan_state WHERE id = 1`).Scan(&scan)
	hasScan := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, store.DistillState{}, err
	}
	if scan != nil {
		st.LastScanAt = normTime(*scan)
	}
	return hasScan || len(st.Proposals) > 0, st, nil
}

func loadFrictionTx(ctx context.Context, tx pgx.Tx) ([]store.FrictionRecord, error) {
	rows, err := tx.Query(ctx, `
		SELECT at, category, summary, detail, tool, COALESCE(task_id, ''), role, source, fingerprint
		FROM qm_core.friction_reports ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.FrictionRecord{}
	for rows.Next() {
		r := store.FrictionRecord{Version: store.FrictionSchemaVersion}
		if err := rows.Scan(&r.At, &r.Category, &r.Summary, &r.Detail, &r.Tool, &r.Bead, &r.Role, &r.Source, &r.Fingerprint); err != nil {
			return nil, err
		}
		r.At = normTime(r.At)
		out = append(out, r)
	}
	return out, rows.Err()
}

func loadTickerTx(ctx context.Context, tx pgx.Tx) (canonTicker, error) {
	out := canonTicker{Snapshots: map[string]store.TickerSnapshot{}}
	var (
		hbTick   *time.Time
		hbIntRaw []byte
		stateRaw []byte
	)
	err := tx.QueryRow(ctx, `SELECT last_tick, intervals_json, state_json FROM qm_core.ticker_meta WHERE id = 1`).
		Scan(&hbTick, &hbIntRaw, &stateRaw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return canonTicker{}, err
	}
	if err == nil {
		out.HasRow = true
		if len(stateRaw) > 0 {
			if err := json.Unmarshal(stateRaw, &out.Meta); err != nil {
				return canonTicker{}, err
			}
		}
		if hbTick != nil {
			hb := &store.TickerHeartbeat{LastTick: normTime(*hbTick)}
			if len(hbIntRaw) > 0 && string(hbIntRaw) != "null" {
				var iv store.TickerIntervals
				if err := json.Unmarshal(hbIntRaw, &iv); err != nil {
					return canonTicker{}, err
				}
				hb.Intervals = &iv
			}
			out.Heartbeat = hb
		}
	}
	rows, err := tx.Query(ctx, `SELECT task_id, snapshot_json FROM qm_core.ticker_snapshots`)
	if err != nil {
		return canonTicker{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return canonTicker{}, err
		}
		var ts store.TickerSnapshot
		if err := json.Unmarshal(raw, &ts); err != nil {
			return canonTicker{}, err
		}
		out.Snapshots[id] = ts
	}
	return out, rows.Err()
}

func loadInboxTx(ctx context.Context, tx pgx.Tx) ([]canonInboxItem, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, COALESCE(task_id, ''), kind, summary, clears_json, created_at, archived_at IS NOT NULL
		FROM qm_core.inbox_items ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []canonInboxItem{}
	for rows.Next() {
		var it canonInboxItem
		var clears []byte
		if err := rows.Scan(&it.ID, &it.Bead, &it.Kind, &it.Summary, &clears, &it.At, &it.Archived); err != nil {
			return nil, err
		}
		it.At = normTime(it.At)
		if len(clears) > 0 && string(clears) != "null" {
			var c store.InboxCondition
			if err := json.Unmarshal(clears, &c); err != nil {
				return nil, err
			}
			it.Clears = &c
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func loadDeskTx(ctx context.Context, tx pgx.Tx) (canonDesk, error) {
	out := canonDesk{Events: []canonDeskEvent{}}
	rows, err := tx.Query(ctx, `SELECT id, payload_json, archived_at IS NOT NULL FROM qm_core.desk_events ORDER BY id ASC`)
	if err != nil {
		return canonDesk{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var ce canonDeskEvent
		var raw []byte
		if err := rows.Scan(&ce.ID, &raw, &ce.Archived); err != nil {
			return canonDesk{}, err
		}
		if err := json.Unmarshal(raw, &ce.Event); err != nil {
			return canonDesk{}, err
		}
		ce.Event.At = normTime(ce.Event.At)
		out.Events = append(out.Events, ce)
	}
	if err := rows.Err(); err != nil {
		return canonDesk{}, err
	}

	var esc store.DeskEscalations
	var seenRaw, routedRaw []byte
	err = tx.QueryRow(ctx, `SELECT version, seen_json, routed_json FROM qm_core.desk_escalations WHERE id = 1`).
		Scan(&esc.Version, &seenRaw, &routedRaw)
	if err == nil {
		if err := json.Unmarshal(seenRaw, &esc.Seen); err != nil {
			return canonDesk{}, err
		}
		if err := json.Unmarshal(routedRaw, &esc.Routed); err != nil {
			return canonDesk{}, err
		}
		out.Escalations = normalizeDeskEscalations(&esc)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return canonDesk{}, err
	}

	var cur store.DeskCursor
	err = tx.QueryRow(ctx, `SELECT version, last_unix_nano FROM qm_core.desk_cursors WHERE id = 1`).
		Scan(&cur.Version, &cur.Last)
	if err == nil {
		out.Cursor = &cur
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return canonDesk{}, err
	}
	return out, nil
}

func loadOutboxTx(ctx context.Context, tx pgx.Tx) (canonOutbox, error) {
	out := canonOutbox{Messages: []store.OutboxMessage{}}
	rows, err := tx.Query(ctx, `
		SELECT host, agent_name, kind, body FROM qm_core.outbox_messages
		WHERE delivered_at IS NULL ORDER BY host, agent_name, kind`)
	if err != nil {
		return canonOutbox{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var m store.OutboxMessage
		if err := rows.Scan(&m.Host, &m.Agent, &m.Kind, &m.Body); err != nil {
			return canonOutbox{}, err
		}
		out.Messages = append(out.Messages, m)
	}
	if err := rows.Err(); err != nil {
		return canonOutbox{}, err
	}

	crows, err := tx.Query(ctx, `SELECT channel, cursor, updated_at FROM qm_core.outbox_channel_cursors ORDER BY channel ASC`)
	if err != nil {
		return canonOutbox{}, err
	}
	defer crows.Close()
	channels := map[string]store.OutboxSurfaceState{}
	for crows.Next() {
		var ch, cur string
		var upd time.Time
		if err := crows.Scan(&ch, &cur, &upd); err != nil {
			return canonOutbox{}, err
		}
		channels[ch] = store.OutboxSurfaceState{
			Cursor:    cur,
			UpdatedAt: scanZeroTime(upd),
			Entries:   map[string]store.OutboxEntry{},
		}
	}
	if err := crows.Err(); err != nil {
		return canonOutbox{}, err
	}

	erows, err := tx.Query(ctx, `
		SELECT channel, item_id, last_reported_status, first_reported_at, last_reported_at, day_count, content_hash
		FROM qm_core.outbox_ledger_entries ORDER BY channel, item_id`)
	if err != nil {
		return canonOutbox{}, err
	}
	defer erows.Close()
	for erows.Next() {
		var ch string
		var e store.OutboxEntry
		var first, last time.Time
		if err := erows.Scan(&ch, &e.ItemID, &e.LastReportedStatus, &first, &last, &e.DayCount, &e.ContentHash); err != nil {
			return canonOutbox{}, err
		}
		e.FirstReportedAt = scanZeroTime(first)
		e.LastReportedAt = scanZeroTime(last)
		st, ok := channels[ch]
		if !ok {
			st = store.OutboxSurfaceState{Entries: map[string]store.OutboxEntry{}}
		}
		st.Entries[e.ItemID] = e
		channels[ch] = st
	}
	if err := erows.Err(); err != nil {
		return canonOutbox{}, err
	}
	if len(channels) > 0 {
		out.Ledger = normalizeOutboxLedger(&store.OutboxLedger{Version: 1, Channels: channels})
	}
	return out, nil
}

func loadAutonomyTx(ctx context.Context, tx pgx.Tx) (canonAutonomy, error) {
	out := canonAutonomy{
		Leases:   map[string]store.AutonomyLease{},
		Breakers: map[string]store.AutonomyBreaker{},
	}
	var level *int
	var stopped, saved bool
	err := tx.QueryRow(ctx, `SELECT level, stopped, updated_at > '-infinity'::timestamptz FROM qm_core.autonomy_config WHERE id = 1`).
		Scan(&level, &stopped, &saved)
	if err == nil {
		out.HasRow = true
		out.Saved = saved
		out.Level = level
		out.Stopped = stopped
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return canonAutonomy{}, err
	}

	lrows, err := tx.Query(ctx, `SELECT scope, level, until_at, prev_level FROM qm_core.autonomy_leases`)
	if err != nil {
		return canonAutonomy{}, err
	}
	defer lrows.Close()
	for lrows.Next() {
		var scope string
		var l store.AutonomyLease
		var until time.Time
		if err := lrows.Scan(&scope, &l.Level, &until, &l.Prev); err != nil {
			return canonAutonomy{}, err
		}
		l.Until = scanZeroTime(until)
		out.Leases[scope] = l
	}
	if err := lrows.Err(); err != nil {
		return canonAutonomy{}, err
	}

	brows, err := tx.Query(ctx, `SELECT scope, at, reason FROM qm_core.autonomy_breakers`)
	if err != nil {
		return canonAutonomy{}, err
	}
	defer brows.Close()
	for brows.Next() {
		var scope string
		var b store.AutonomyBreaker
		var at time.Time
		if err := brows.Scan(&scope, &at, &b.Reason); err != nil {
			return canonAutonomy{}, err
		}
		b.At = scanZeroTime(at)
		out.Breakers[scope] = b
	}
	return out, brows.Err()
}

func loadJournalTx(ctx context.Context, tx pgx.Tx) ([]store.JournalRecord, error) {
	rows, err := tx.Query(ctx, `
		SELECT at, kind, COALESCE(task_id, ''), class, action, amount, pass, text, verifier_context
		FROM qm_core.journal_entries ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.JournalRecord{}
	for rows.Next() {
		var j store.JournalRecord
		if err := rows.Scan(&j.At, &j.Kind, &j.Bead, &j.Class, &j.Action, &j.Amount, &j.Pass, &j.Text, &j.VerifierContext); err != nil {
			return nil, err
		}
		j.At = normTime(j.At)
		out = append(out, j)
	}
	return out, rows.Err()
}

func loadCardsAndMilestonesTx(ctx context.Context, tx pgx.Tx) ([]store.QuestionCard, []store.MilestoneRecord, error) {
	rows, err := tx.Query(ctx, `SELECT card_json FROM qm_core.question_cards ORDER BY task_id ASC`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	cards := []store.QuestionCard{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, nil, err
		}
		var c store.QuestionCard
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, nil, err
		}
		c.CreatedAt = normTime(c.CreatedAt)
		cards = append(cards, c)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	mrows, err := tx.Query(ctx, `SELECT task_id, version, phase, status, summary, evidence_json, at FROM qm_core.task_milestones ORDER BY id ASC`)
	if err != nil {
		return nil, nil, err
	}
	defer mrows.Close()
	milestones := []store.MilestoneRecord{}
	for mrows.Next() {
		var m store.MilestoneRecord
		var evRaw []byte
		if err := mrows.Scan(&m.Bead, &m.Version, &m.Phase, &m.Status, &m.Summary, &evRaw, &m.At); err != nil {
			return nil, nil, err
		}
		m.At = normTime(m.At)
		if len(evRaw) > 0 && string(evRaw) != "null" {
			var e store.MilestoneEvidence
			if err := json.Unmarshal(evRaw, &e); err != nil {
				return nil, nil, err
			}
			m.Evidence = &e
		}
		milestones = append(milestones, m)
	}
	return cards, milestones, mrows.Err()
}

func loadWorkerMessagesTx(ctx context.Context, tx pgx.Tx) ([]LegacyWorkerMessage, error) {
	rows, err := tx.Query(ctx, `SELECT id, message_json FROM qm_core.worker_messages ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LegacyWorkerMessage{}
	idxByID := map[string]int{}
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var m store.WorkerMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		m.CreatedAt = normTime(m.CreatedAt)
		m.UpdatedAt = normTime(m.UpdatedAt)
		idxByID[id] = len(out)
		out = append(out, LegacyWorkerMessage{Message: m})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	erows, err := tx.Query(ctx, `SELECT message_id, at, state, transport, reason, by_actor FROM qm_core.worker_message_events ORDER BY message_id, id`)
	if err != nil {
		return nil, err
	}
	defer erows.Close()
	for erows.Next() {
		var id string
		var ev store.WorkerMessageEvent
		if err := erows.Scan(&id, &ev.At, &ev.State, &ev.Transport, &ev.Reason, &ev.By); err != nil {
			return nil, err
		}
		ev.At = scanZeroTime(ev.At)
		if idx, ok := idxByID[id]; ok {
			out[idx].Events = append(out[idx].Events, ev)
		}
	}
	return out, erows.Err()
}

func loadSignalsTx(ctx context.Context, tx pgx.Tx) ([]store.SignalRecord, error) {
	rows, err := tx.Query(ctx, `
		SELECT signal_id, task_id, name, seq, value, source, by_json, evidence_json, note, expires_at, created_at
		FROM qm_core.signals ORDER BY task_id, name, seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.SignalRecord{}
	for rows.Next() {
		var s store.SignalRecord
		var byRaw, evRaw []byte
		var exp *time.Time
		if err := rows.Scan(&s.ID, &s.Bead, &s.Name, &s.Seq, &s.Value, &s.Source, &byRaw, &evRaw, &s.Note, &exp, &s.At); err != nil {
			return nil, err
		}
		s.At = normTime(s.At)
		s.ExpiresAt = normTimePtr(exp)
		if len(byRaw) > 0 && string(byRaw) != "null" {
			var a store.Actor
			if err := json.Unmarshal(byRaw, &a); err != nil {
				return nil, err
			}
			s.By = &a
		}
		if len(evRaw) > 0 {
			var evs []store.SignalEvidence
			if err := json.Unmarshal(evRaw, &evs); err != nil {
				return nil, err
			}
			if len(evs) > 0 {
				s.Evidence = evs
			}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func loadLeasesTx(ctx context.Context, tx pgx.Tx) ([]LegacyLease, error) {
	rows, err := tx.Query(ctx, `SELECT resource, fencing, lease_json FROM qm_core.resource_leases ORDER BY resource ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LegacyLease{}
	idxByRes := map[string]int{}
	for rows.Next() {
		var l LegacyLease
		var raw []byte
		if err := rows.Scan(&l.Resource, &l.Fencing, &raw); err != nil {
			return nil, err
		}
		if len(raw) > 0 && string(raw) != "null" {
			var rl store.ResourceLease
			if err := json.Unmarshal(raw, &rl); err != nil {
				return nil, err
			}
			rl.AcquiredAt = normTime(rl.AcquiredAt)
			rl.ExpiresAt = normTime(rl.ExpiresAt)
			rl.RenewedAt = normTimePtr(rl.RenewedAt)
			rl.EndedAt = normTimePtr(rl.EndedAt)
			l.Lease = &rl
		}
		idxByRes[l.Resource] = len(out)
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	erows, err := tx.Query(ctx, `SELECT resource, payload_json FROM qm_core.resource_lease_events ORDER BY resource, id`)
	if err != nil {
		return nil, err
	}
	defer erows.Close()
	for erows.Next() {
		var res string
		var raw []byte
		if err := erows.Scan(&res, &raw); err != nil {
			return nil, err
		}
		var ev store.ResourceLeaseEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, err
		}
		ev.At = normTime(ev.At)
		ev.ExpiresAt = normTimePtr(ev.ExpiresAt)
		if idx, ok := idxByRes[res]; ok {
			out[idx].Events = append(out[idx].Events, ev)
		}
	}
	return out, erows.Err()
}

func loadWatchesAndTimersTx(ctx context.Context, tx pgx.Tx) ([]store.Watch, []store.Timer, error) {
	rows, err := tx.Query(ctx, `SELECT config_json FROM qm_core.watches ORDER BY id ASC`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	watches := []store.Watch{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, nil, err
		}
		var w store.Watch
		if err := json.Unmarshal(raw, &w); err != nil {
			return nil, nil, err
		}
		w.CreatedAt = normTime(w.CreatedAt)
		w.NextCheck = normTime(w.NextCheck)
		w.ExpiresAt = normTimePtr(w.ExpiresAt)
		w.LastChecked = normTimePtr(w.LastChecked)
		watches = append(watches, w)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	trows, err := tx.Query(ctx, `
		SELECT id, COALESCE(task_id, ''), due_at, status, reason, created_by, created_at, fired_at, canceled_at
		FROM qm_core.timers ORDER BY id ASC`)
	if err != nil {
		return nil, nil, err
	}
	defer trows.Close()
	timers := []store.Timer{}
	for trows.Next() {
		tm := store.Timer{V: store.ProtocolVersion}
		var fired, canceled *time.Time
		if err := trows.Scan(&tm.ID, &tm.Bead, &tm.DueAt, &tm.Status, &tm.Reason, &tm.CreatedBy, &tm.CreatedAt, &fired, &canceled); err != nil {
			return nil, nil, err
		}
		tm.DueAt = scanZeroTime(tm.DueAt)
		tm.CreatedAt = scanZeroTime(tm.CreatedAt)
		tm.FiredAt = normTimePtr(fired)
		tm.CanceledAt = normTimePtr(canceled)
		timers = append(timers, tm)
	}
	return watches, timers, trows.Err()
}

func loadSchedulesSnoozesHealthTx(ctx context.Context, tx pgx.Tx) (map[string]store.ScheduleStateEntry, map[string]store.SnoozeEntry, map[string]store.SourceHealth, error) {
	scheds := map[string]store.ScheduleStateEntry{}
	rows, err := tx.Query(ctx, `SELECT name, state_json FROM qm_core.schedule_runs`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var raw []byte
		if err := rows.Scan(&name, &raw); err != nil {
			return nil, nil, nil, err
		}
		var ent store.ScheduleStateEntry
		if err := json.Unmarshal(raw, &ent); err != nil {
			return nil, nil, nil, err
		}
		ent.LastFiredAt = normTime(ent.LastFiredAt)
		ent.NextDueAt = normTime(ent.NextDueAt)
		scheds[name] = ent
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}

	snoozes := map[string]store.SnoozeEntry{}
	srows, err := tx.Query(ctx, `SELECT task_id, until_at, created_at, task_updated_at, asked_hash, reason FROM qm_core.task_snoozes`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var id string
		var s store.SnoozeEntry
		var bu *time.Time
		if err := srows.Scan(&id, &s.Until, &s.CreatedAt, &bu, &s.Asked, &s.Reason); err != nil {
			return nil, nil, nil, err
		}
		s.Until = scanZeroTime(s.Until)
		s.CreatedAt = scanZeroTime(s.CreatedAt)
		if bu != nil {
			s.BeadUpdated = normTime(*bu)
		}
		snoozes[id] = s
	}
	if err := srows.Err(); err != nil {
		return nil, nil, nil, err
	}

	health := map[string]store.SourceHealth{}
	hrows, err := tx.Query(ctx, `SELECT source, state, last_ok_at, last_error_at, last_error, consecutive_failures, bookmark_frozen FROM qm_core.source_health`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer hrows.Close()
	for hrows.Next() {
		var sh store.SourceHealth
		var okAt, errAt *time.Time
		if err := hrows.Scan(&sh.Source, &sh.State, &okAt, &errAt, &sh.LastError, &sh.ConsecutiveFailures, &sh.BookmarkFrozen); err != nil {
			return nil, nil, nil, err
		}
		sh.LastOKAt = normTimePtr(okAt)
		sh.LastErrorAt = normTimePtr(errAt)
		health[sh.Source] = sh
	}
	return scheds, snoozes, health, hrows.Err()
}

func loadPlansWorkflowsCouncilsTx(ctx context.Context, tx pgx.Tx) ([]LegacyPlan, []LegacyWorkflow, []store.CouncilState, error) {
	prows, err := tx.Query(ctx, `SELECT digest, plan_json FROM qm_core.execution_plans ORDER BY digest ASC`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer prows.Close()
	plans := []LegacyPlan{}
	pidx := map[string]int{}
	for prows.Next() {
		var pl LegacyPlan
		var raw []byte
		if err := prows.Scan(&pl.Digest, &raw); err != nil {
			return nil, nil, nil, err
		}
		if err := json.Unmarshal(raw, &pl.Plan); err != nil {
			return nil, nil, nil, err
		}
		pidx[pl.Digest] = len(plans)
		plans = append(plans, pl)
	}
	if err := prows.Err(); err != nil {
		return nil, nil, nil, err
	}
	perows, err := tx.Query(ctx, `SELECT digest, payload_json FROM qm_core.execution_plan_events ORDER BY digest, id`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer perows.Close()
	for perows.Next() {
		var d string
		var raw []byte
		if err := perows.Scan(&d, &raw); err != nil {
			return nil, nil, nil, err
		}
		var ev store.PlanEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, nil, nil, err
		}
		ev.At = normTime(ev.At)
		ev.Expires = normTime(ev.Expires)
		if idx, ok := pidx[d]; ok {
			plans[idx].Events = append(plans[idx].Events, ev)
		}
	}
	if err := perows.Err(); err != nil {
		return nil, nil, nil, err
	}

	wrows, err := tx.Query(ctx, `SELECT id, spec_json FROM qm_core.workflows ORDER BY id ASC`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer wrows.Close()
	wfs := []LegacyWorkflow{}
	widx := map[string]int{}
	for wrows.Next() {
		var id string
		var raw []byte
		if err := wrows.Scan(&id, &raw); err != nil {
			return nil, nil, nil, err
		}
		var spec store.WorkflowSpec
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, nil, nil, err
		}
		spec.Created = normTime(spec.Created)
		widx[id] = len(wfs)
		wfs = append(wfs, LegacyWorkflow{Spec: spec})
	}
	if err := wrows.Err(); err != nil {
		return nil, nil, nil, err
	}
	werows, err := tx.Query(ctx, `SELECT workflow_id, payload_json FROM qm_core.workflow_events ORDER BY workflow_id, id`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer werows.Close()
	for werows.Next() {
		var id string
		var raw []byte
		if err := werows.Scan(&id, &raw); err != nil {
			return nil, nil, nil, err
		}
		var ev store.WorkflowEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, nil, nil, err
		}
		ev.At = normTime(ev.At)
		if idx, ok := widx[id]; ok {
			wfs[idx].Events = append(wfs[idx].Events, ev)
		}
	}
	if err := werows.Err(); err != nil {
		return nil, nil, nil, err
	}

	crows, err := tx.Query(ctx, `SELECT state_json FROM qm_core.councils ORDER BY id ASC`)
	if err != nil {
		return nil, nil, nil, err
	}
	defer crows.Close()
	councils := []store.CouncilState{}
	for crows.Next() {
		var raw []byte
		if err := crows.Scan(&raw); err != nil {
			return nil, nil, nil, err
		}
		var c store.CouncilState
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, nil, nil, err
		}
		c.StartedAt = normTime(c.StartedAt)
		c.UpdatedAt = normTime(c.UpdatedAt)
		councils = append(councils, c)
	}
	return plans, wfs, councils, crows.Err()
}

func loadTapUsedNoncesTx(ctx context.Context, tx pgx.Tx) (map[string]int64, error) {
	rows, err := tx.Query(ctx, `SELECT nonce, expires_at FROM qm_core.tap_used_nonces`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var nonce string
		var exp time.Time
		if err := rows.Scan(&nonce, &exp); err != nil {
			return nil, err
		}
		out[nonce] = exp.UTC().Unix()
	}
	return out, rows.Err()
}

func loadSingletonsTx(ctx context.Context, tx pgx.Tx) (canonSingletons, error) {
	var out canonSingletons
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT state_json FROM qm_core.notify_deliveries WHERE id = 1`).Scan(&raw); err == nil {
		var st store.NotifyStatusFile
		if err := json.Unmarshal(raw, &st); err != nil {
			return canonSingletons{}, err
		}
		out.NotifyStatus = &st
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return canonSingletons{}, err
	}
	raw = nil
	if err := tx.QueryRow(ctx, `SELECT journal_json FROM qm_core.desktop_notifications WHERE id = 1`).Scan(&raw); err == nil {
		var dj store.DesktopJournal
		if err := json.Unmarshal(raw, &dj); err != nil {
			return canonSingletons{}, err
		}
		out.DesktopJournal = &dj
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return canonSingletons{}, err
	}
	raw = nil
	if err := tx.QueryRow(ctx, `SELECT state_json FROM qm_core.inbox_runner_state WHERE id = 1`).Scan(&raw); err == nil {
		var ir store.InboxRunnerState
		if err := json.Unmarshal(raw, &ir); err != nil {
			return canonSingletons{}, err
		}
		out.InboxRunner = &ir
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return canonSingletons{}, err
	}
	raw = nil
	if err := tx.QueryRow(ctx, `SELECT state_json FROM qm_core.digest_state WHERE id = 1`).Scan(&raw); err == nil {
		var ds store.DigestState
		if err := json.Unmarshal(raw, &ds); err != nil {
			return canonSingletons{}, err
		}
		ds.At = normTime(ds.At)
		out.DigestState = &ds
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return canonSingletons{}, err
	}
	return out, nil
}

func loadLayer2DecisionsTx(ctx context.Context, tx pgx.Tx) ([]store.Layer2Decision, error) {
	rows, err := tx.Query(ctx, `
		SELECT hash, dialog_json, answer_json, raised_count, raised_at, last_raised_at
		FROM qm_core.layer2_decisions ORDER BY raised_at ASC, hash ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []store.Layer2Decision{}
	for rows.Next() {
		var d store.Layer2Decision
		var dlgRaw, ansRaw []byte
		if err := rows.Scan(&d.Hash, &dlgRaw, &ansRaw, &d.Raised, &d.RaisedAt, &d.LastRaisedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(dlgRaw, &d.Dialog); err != nil {
			return nil, err
		}
		if len(ansRaw) > 0 && string(ansRaw) != "null" {
			var a store.Layer2Answer
			if err := json.Unmarshal(ansRaw, &a); err != nil {
				return nil, err
			}
			d.Answer = &a
		}
		d.RaisedAt = scanZeroTime(d.RaisedAt)
		d.LastRaisedAt = scanZeroTime(d.LastRaisedAt)
		out = append(out, d)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// WaitAuthority snapshot loader inside tx (for ComputeStateRoot parity)
// ---------------------------------------------------------------------------

func loadAuthSnapshotTx(ctx context.Context, tx pgx.Tx, installationID string) (*waitauthority.StateSnapshot, error) {
	var (
		m                       waitauthority.InstallationMeta
		mode, barrier, uncCode  string
		epoch, term, pos, floor int64
		floorAt                 *time.Time
		highWater               time.Time
	)
	if err := tx.QueryRow(ctx, `
		SELECT installation_id, history_lineage, epoch, mode, min_version, fence_term, commit_pos,
			barrier_state, uncertainty_code, uncertainty_reason, continuity_proved,
			witness_fence_term_floor, witness_time_high_water_floor, last_time_high_water
		FROM qm_auth.installations WHERE installation_id = $1`, installationID).
		Scan(&m.InstallationID, &m.HistoryLineage, &epoch, &mode, &m.MinVersion,
			&term, &pos, &barrier, &uncCode, &m.UncertaintyReason, &m.ContinuityProved,
			&floor, &floorAt, &highWater); err != nil {
		return nil, err
	}
	m.Epoch, m.FenceTerm, m.CommitPos, m.WitnessFenceTermFloor = uint64(epoch), uint64(term), uint64(pos), uint64(floor)
	m.Mode = waitauthority.AuthorityGrade(mode)
	m.Barrier = waitauthority.BarrierState(barrier)
	m.UncertaintyCode = waitauthority.UncertaintyCode(uncCode)
	if floorAt != nil {
		m.WitnessTimeHighWaterFloor = floorAt.UTC()
	}
	m.LastTimeHighWater = highWater.UTC()
	snap := waitauthority.NewStateSnapshot(m)

	// Beads
	brows, err := tx.Query(ctx, `
		SELECT t.id, t.bead_kind, t.incarnation, t.status, t.wait_gen, t.assignee, t.criteria_rev,
			t.criteria_digest, t.deliverable_digest, t.evidence_bundle_digest, t.verifier_context_digest,
			t.close_admissions, t.exempt_admissions, t.last_close_eval_state, t.close_reason, t.closed_at,
			a.write_stamp, a.recipient_incarnation, a.requested_criteria_json, a.noted_prs, a.holds_json,
			a.active_decision_id, a.consecutive_fails, a.max_verifier_rounds, a.verifier_failures_json,
			a.latest_verifier_pass_json,
			(SELECT p.proof_json FROM qm_auth.close_proofs p WHERE p.task_id = t.id ORDER BY p.id DESC LIMIT 1)
		FROM qm_auth.task_authority a JOIN qm_core.tasks t ON t.id = a.task_id ORDER BY t.id`)
	if err != nil {
		return nil, err
	}
	defer brows.Close()
	for brows.Next() {
		var (
			b                                          waitauthority.BeadRecord
			kind, status, evalState                    string
			waitGen                                    int64
			closedAt                                   *time.Time
			reqCriteria, holds, failures, pass, proofs []byte
			notedPRs                                   []string
		)
		if err := brows.Scan(&b.BeadID, &kind, &b.Incarnation, &status, &waitGen, &b.Assignee, &b.CriteriaRev,
			&b.CriteriaDigest, &b.DeliverableDigest, &b.EvidenceBundleDigest, &b.VerifierContextHash,
			&b.CloseAdmissions, &b.ExemptAdmissions, &evalState, &b.CloseReason, &closedAt,
			&b.WriteStamp, &b.RecipientIncarnation, &reqCriteria, &notedPRs, &holds,
			&b.ActiveDecisionID, &b.ConsecutiveFails, &b.MaxVerifierRounds, &failures, &pass, &proofs); err != nil {
			return nil, err
		}
		b.Kind = waitauthority.BeadKind(kind)
		b.Status = waitauthority.BeadStatus(status)
		b.WaitGen = uint64(waitGen)
		b.LastCloseEvalState = waitauthority.EvaluationState(evalState)
		b.ClosedAt = normTimePtr(closedAt)
		if len(notedPRs) > 0 {
			b.NotedPRs = notedPRs
		}
		for _, pair := range []struct {
			raw []byte
			dst any
		}{
			{reqCriteria, &b.RequestedCriteria},
			{holds, &b.Holds},
			{failures, &b.VerifierFailures},
			{pass, &b.LatestVerifierPass},
			{proofs, &b.CloseProof},
		} {
			if len(pair.raw) > 0 {
				if err := json.Unmarshal(pair.raw, pair.dst); err != nil {
					return nil, err
				}
			}
		}
		rec := b
		snap.Beads[b.BeadID] = &rec
	}
	if err := brows.Err(); err != nil {
		return nil, err
	}

	// Decisions
	drows, err := tx.Query(ctx, `SELECT decision_id, rev, task_id, task_incarnation, target_ref, target_attempt,
		target_cancel_gen, auth_digest, canonical_terms_bytes, terms_json, state, expires_at, use_ttl_seconds,
		absolute_use_until_cap, owner_actor, recipient_id, allowed_text_mode, human_only, critical, class,
		receipt_id, superseded_by_decision, superseded_by_rev, disposition_hold_reason, owned_by_target_id, created_at
		FROM qm_auth.decisions`)
	if err != nil {
		return nil, err
	}
	defer drows.Close()
	for drows.Next() {
		var (
			d               waitauthority.DecisionRecord
			gen             int64
			canon, terms    []byte
			state           string
			expires, absCap *time.Time
			createdAt       time.Time
			ttl             *int64
		)
		if err := drows.Scan(&d.DecisionID, &d.Rev, &d.BeadID, &d.BeadIncarnation, &d.TargetRef, &d.TargetAttempt,
			&gen, &d.AuthDigest, &canon, &terms, &state, &expires, &ttl, &absCap, &d.OwnerActor, &d.RecipientID,
			&d.AllowedTextMode, &d.HumanOnly, &d.Critical, &d.Class, &d.ReceiptID, &d.SupersededByDecision,
			&d.SupersededByRev, &d.DispositionHoldReason, &d.OwnedByTargetID, &createdAt); err != nil {
			return nil, err
		}
		d.TargetCancelGen = uint64(gen)
		if len(canon) > 0 {
			d.CanonicalTermsBytes = canon
		}
		if len(terms) > 0 {
			if err := json.Unmarshal(terms, &d.Terms); err != nil {
				return nil, err
			}
		}
		d.State = waitauthority.DecisionState(state)
		d.ExpiresAt, d.AbsoluteUseUntilCap, d.UseTTLSeconds = normTimePtr(expires), normTimePtr(absCap), ttl
		d.CreatedAt = createdAt.UTC()
		rec := d
		snap.Decisions[waitauthority.DecisionKey(d.DecisionID, d.Rev)] = &rec
	}
	if err := drows.Err(); err != nil {
		return nil, err
	}

	// Receipts
	rrows, err := tx.Query(ctx, `SELECT receipt_id, installation_id, history_lineage, epoch, decision_id, rev,
		task_id, task_incarnation, target_ref, auth_digest, disposition, choice_tag, option_id,
		option_or_text_digest, comment_present, comment_text, comment_digest, successor_terms_digest,
		reason_text, reason_digest, chooser_json, auth_mode, accepted_at, use_until, commit_pos
		FROM qm_auth.receipts`)
	if err != nil {
		return nil, err
	}
	defer rrows.Close()
	for rrows.Next() {
		var (
			r        waitauthority.ReceiptRecord
			ep, cpos int64
			chooser  []byte
			authMode string
			accepted time.Time
			useUntil *time.Time
		)
		if err := rrows.Scan(&r.ReceiptID, &r.InstallationID, &r.HistoryLineage, &ep, &r.DecisionID, &r.Rev,
			&r.BeadID, &r.BeadIncarnation, &r.TargetRef, &r.AuthDigest, &r.Disposition, &r.ChoiceTag, &r.OptionID,
			&r.OptionOrTextDigest, &r.CommentPresent, &r.CommentText, &r.CommentDigest, &r.SuccessorTermsDigest,
			&r.ReasonText, &r.ReasonDigest, &chooser, &authMode, &accepted, &useUntil, &cpos); err != nil {
			return nil, err
		}
		r.Epoch, r.CommitPos = uint64(ep), uint64(cpos)
		if len(chooser) > 0 {
			if err := json.Unmarshal(chooser, &r.Chooser); err != nil {
				return nil, err
			}
		}
		r.AuthMode = waitauthority.AuthMode(authMode)
		r.AcceptedAt, r.UseUntil = accepted.UTC(), normTimePtr(useUntil)
		rec := r
		snap.Receipts[r.ReceiptID] = &rec
	}
	if err := rrows.Err(); err != nil {
		return nil, err
	}

	// Targets
	trows, err := tx.Query(ctx, `SELECT target_id, run_id, run_kind, verb, task_id, task_incarnation, attempt,
		cancel_gen, state, terminal, canceled, parent_run_id, root_run_id, depth, slot, trigger_decision_id,
		trigger_receipt_id, trigger_slot_id, head_sha, head_drifted, effect_manifest_digest,
		checked_preview_digest, created_at, updated_at, finished_at FROM qm_auth.targets`)
	if err != nil {
		return nil, err
	}
	defer trows.Close()
	for trows.Next() {
		var t waitauthority.TargetRecord
		var gen int64
		var state string
		var created, updated time.Time
		var finished *time.Time
		if err := trows.Scan(&t.TargetID, &t.RunID, &t.RunKind, &t.Verb, &t.BeadID, &t.BeadIncarnation, &t.Attempt,
			&gen, &state, &t.Terminal, &t.Canceled, &t.ParentRunID, &t.RootRunID, &t.Depth, &t.Slot,
			&t.TriggerDecisionID, &t.TriggerReceiptID, &t.TriggerSlotID, &t.HeadSHA, &t.HeadDrifted,
			&t.EffectManifestDigest, &t.CheckedPreviewDigest, &created, &updated, &finished); err != nil {
			return nil, err
		}
		t.CancelGen = uint64(gen)
		t.State = waitauthority.RunState(state)
		t.CreatedAt, t.UpdatedAt, t.FinishedAt = created.UTC(), updated.UTC(), normTimePtr(finished)
		rec := t
		snap.Targets[t.TargetID] = &rec
	}
	if err := trows.Err(); err != nil {
		return nil, err
	}

	// Effect slots
	erows, err := tx.Query(ctx, `SELECT target_id, slot_id, child_instance_id, task_id, task_incarnation, attempt,
		decision_id, decision_rev, receipt_id, kind, target, head_sha, use_until, use_gen, state, provenance,
		intent_key, evidence, fence_term, sink_fenceable, invalidated, invalid_reason FROM qm_auth.effect_slots`)
	if err != nil {
		return nil, err
	}
	defer erows.Close()
	for erows.Next() {
		var x waitauthority.EffectSlotRecord
		var useGen, ft int64
		var state, prov string
		var useUntil time.Time
		if err := erows.Scan(&x.TargetID, &x.SlotID, &x.ChildInstanceID, &x.BeadID, &x.BeadIncarnation, &x.Attempt,
			&x.DecisionID, &x.DecisionRev, &x.ReceiptID, &x.Kind, &x.Target, &x.HeadSHA, &useUntil, &useGen,
			&state, &prov, &x.IntentKey, &x.Evidence, &ft, &x.SinkFenceable, &x.Invalidated, &x.InvalidReason); err != nil {
			return nil, err
		}
		if strings.HasPrefix(x.ChildInstanceID, authUnclaimedChildPrefix) {
			x.ChildInstanceID = ""
		}
		x.UseUntil = useUntil.UTC()
		x.UseGen, x.FenceTerm = uint64(useGen), uint64(ft)
		x.State = waitauthority.EffectState(state)
		x.Provenance = waitauthority.EffectProvenance(prov)
		rec := x
		snap.EffectSlots[waitauthority.EffectSlotKey(x.TargetID, x.SlotID)] = &rec
	}
	if err := erows.Err(); err != nil {
		return nil, err
	}

	// Used child instances
	urows, err := tx.Query(ctx, `SELECT child_instance_id, slot_key FROM qm_auth.used_child_instances`)
	if err != nil {
		return nil, err
	}
	defer urows.Close()
	for urows.Next() {
		var cid, sk string
		if err := urows.Scan(&cid, &sk); err != nil {
			return nil, err
		}
		snap.UsedChildInstances[cid] = sk
	}
	if err := urows.Err(); err != nil {
		return nil, err
	}

	// Obligations
	orows, err := tx.Query(ctx, `SELECT obligation_id, version, task_id, task_incarnation, kind, state, issuer,
		target_ref, command_digest, evidence_requirement, created_at, created_commit_pos, resolved_at,
		human_reported_at, reported_outcome_digest, reporter_json FROM qm_auth.obligations`)
	if err != nil {
		return nil, err
	}
	defer orows.Close()
	for orows.Next() {
		var o waitauthority.ObligationRecord
		var state string
		var created time.Time
		var cpos int64
		var resolved, reported *time.Time
		var repRaw []byte
		if err := orows.Scan(&o.ObligationID, &o.Version, &o.BeadID, &o.BeadIncarnation, &o.Kind, &state, &o.Issuer,
			&o.TargetRef, &o.CommandDigest, &o.EvidenceRequirement, &created, &cpos, &resolved, &reported,
			&o.ReportedOutcomeDigest, &repRaw); err != nil {
			return nil, err
		}
		o.State = waitauthority.ObligationState(state)
		o.CreatedAt, o.CreatedCommitPos = created.UTC(), uint64(cpos)
		o.ResolvedAt, o.HumanReportedAt = normTimePtr(resolved), normTimePtr(reported)
		if len(repRaw) > 0 {
			if err := json.Unmarshal(repRaw, &o.Reporter); err != nil {
				return nil, err
			}
		}
		rec := o
		snap.Obligations[o.ObligationID] = &rec
	}
	if err := orows.Err(); err != nil {
		return nil, err
	}

	// Challenges
	chrows, err := tx.Query(ctx, `SELECT challenge_id, scope, nonce, channel_mechanism, operator_channel_id,
		issued_at, expires_at, installation_id, history_lineage, task_id, task_incarnation, bindings_json,
		expected_successor_terms_bytes, spent, spent_at, spent_by_receipt_id, spent_by_attestation_id
		FROM qm_auth.challenges`)
	if err != nil {
		return nil, err
	}
	defer chrows.Close()
	for chrows.Next() {
		var c waitauthority.ChallengeRecord
		var scope, mech string
		var issued, expires time.Time
		var bindingsRaw, succ []byte
		var spentAt *time.Time
		if err := chrows.Scan(&c.ChallengeID, &scope, &c.Nonce, &mech, &c.OperatorChannelID,
			&issued, &expires, &c.InstallationID, &c.HistoryLineage, &c.BeadID, &c.BeadIncarnation,
			&bindingsRaw, &succ, &c.Spent, &spentAt, &c.SpentByReceiptID, &c.SpentByAttestationID); err != nil {
			return nil, err
		}
		c.Scope = waitauthority.CapabilityScope(scope)
		c.ChannelMechanism = waitauthority.ChannelMechanism(mech)
		c.IssuedAt, c.ExpiresAt, c.SpentAt = issued.UTC(), expires.UTC(), normTimePtr(spentAt)
		if len(succ) > 0 {
			c.ExpectedSuccessorTermsBytes = succ
		}
		if len(bindingsRaw) > 0 {
			var b authChallengeBindings
			if err := json.Unmarshal(bindingsRaw, &b); err != nil {
				return nil, err
			}
			c.DecisionID, c.Rev, c.AuthDigest, c.TargetRef = b.DecisionID, b.Rev, b.AuthDigest, b.TargetRef
			c.Disposition, c.ChoiceTag, c.OptionOrTextDigest = b.Disposition, b.ChoiceTag, b.OptionOrTextDigest
			c.CommentPresent, c.CommentDigest = b.CommentPresent, b.CommentDigest
			c.ExpectedSuccessorTermsDigest, c.ExpectedReasonDigest = b.ExpectedSuccessorTermsDigest, b.ExpectedReasonDigest
			c.ObligationID, c.ObligationVersion, c.CommandDigest = b.ObligationID, b.ObligationVersion, b.CommandDigest
			c.ReportedOutcomeDigest, c.HumanReportedAt = b.ReportedOutcomeDigest, b.HumanReportedAt
			c.CriteriaRev, c.CriteriaDigest = b.CriteriaRev, b.CriteriaDigest
			c.EvaluatedDeliverableDigest, c.EvaluatedEvidenceBundleDigest = b.EvaluatedDeliverableDigest, b.EvaluatedEvidenceBundleDigest
			c.PriorFailuresAcknowledged, c.PriorFailuresAcknowledgedDigest = b.PriorFailuresAcknowledged, b.PriorFailuresAcknowledgedDigest
			c.DeviceID, c.PresentationNonce, c.PresentationExpiresAt = b.DeviceID, b.PresentationNonce, b.PresentationExpiresAt
		}
		rec := c
		snap.Challenges[c.ChallengeID] = &rec
	}
	if err := chrows.Err(); err != nil {
		return nil, err
	}

	// Submissions
	srows, err := tx.Query(ctx, `SELECT submission_id, task_id, decision_id, decision_rev, target_id, principal_id,
		idempotency_hash, state, receipt_id, created_at, updated_at FROM qm_auth.submissions`)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var x waitauthority.SubmissionRecord
		var state string
		var created, updated time.Time
		if err := srows.Scan(&x.SubmissionID, &x.BeadID, &x.DecisionID, &x.DecisionRev, &x.TargetID,
			&x.PrincipalID, &x.IdempotencyHash, &state, &x.ReceiptID, &created, &updated); err != nil {
			return nil, err
		}
		x.State = waitauthority.SubmissionState(state)
		x.CreatedAt, x.UpdatedAt = created.UTC(), updated.UTC()
		rec := x
		snap.Submissions[x.SubmissionID] = &rec
	}
	if err := srows.Err(); err != nil {
		return nil, err
	}

	// Deliveries
	dlrows, err := tx.Query(ctx, `SELECT delivery_id, task_id, decision_id, receipt_id, target_id, recipient_id,
		state, not_after, acked_at, reconciliation_marker FROM qm_auth.deliveries`)
	if err != nil {
		return nil, err
	}
	defer dlrows.Close()
	for dlrows.Next() {
		var x waitauthority.DeliveryRecord
		var state string
		var notAfter, acked *time.Time
		if err := dlrows.Scan(&x.DeliveryID, &x.BeadID, &x.DecisionID, &x.ReceiptID, &x.TargetID,
			&x.RecipientID, &state, &notAfter, &acked, &x.ReconciliationMarker); err != nil {
			return nil, err
		}
		x.State = waitauthority.DeliveryState(state)
		x.NotAfter, x.AckedAt = normTimePtr(notAfter), normTimePtr(acked)
		rec := x
		snap.Deliveries[x.DeliveryID] = &rec
	}
	if err := dlrows.Err(); err != nil {
		return nil, err
	}

	// Cancellations
	crows, err := tx.Query(ctx, `SELECT cancel_id, target_kind, target_id, task_id, incarnation, expected_stamp,
		principal_id, reason, idempotency_hash, disposition, created_at FROM qm_auth.cancellations`)
	if err != nil {
		return nil, err
	}
	defer crows.Close()
	for crows.Next() {
		var x waitauthority.CancellationRecord
		var kind string
		var created time.Time
		if err := crows.Scan(&x.CancelID, &kind, &x.TargetID, &x.BeadID, &x.Incarnation, &x.ExpectedStamp,
			&x.PrincipalID, &x.Reason, &x.IdempotencyHash, &x.Disposition, &created); err != nil {
			return nil, err
		}
		x.TargetKind = waitauthority.ObjectKind(kind)
		x.CreatedAt = created.UTC()
		rec := x
		snap.Cancellations[x.CancelID] = &rec
	}
	if err := crows.Err(); err != nil {
		return nil, err
	}

	// Idempotency keys
	irows, err := tx.Query(ctx, `SELECT key_hash, lineage, principal_id, family, client_key, request_digest, state,
		run_id, run_kind, response_json, tombstone_state, created_at FROM qm_auth.idempotency_keys`)
	if err != nil {
		return nil, err
	}
	defer irows.Close()
	for irows.Next() {
		var r waitauthority.IdempotencyRecord
		var state string
		var respRaw []byte
		var created time.Time
		if err := irows.Scan(&r.KeyHash, &r.Lineage, &r.PrincipalID, &r.Operation, &r.ClientKey, &r.RequestDigest,
			&state, &r.RunID, &r.RunKind, &respRaw, &r.TombstoneState, &created); err != nil {
			return nil, err
		}
		r.AcceptedAt = created.UTC()
		r.Tombstone = state == "tombstone"
		if len(respRaw) > 0 {
			var env authIdempotencyEnvelope
			if err := json.Unmarshal(respRaw, &env); err != nil {
				return nil, err
			}
			r.Status = env.Status
			if env.ResponseText != nil {
				r.ResponseJSON = []byte(*env.ResponseText)
			}
		}
		rec := r
		snap.Idempotency[r.KeyHash] = &rec
	}
	if err := irows.Err(); err != nil {
		return nil, err
	}

	// Outbox
	obrows, err := tx.Query(ctx, `SELECT outbox_id, sink, object_id, payload, acked, acked_at, created_at FROM qm_auth.outbox`)
	if err != nil {
		return nil, err
	}
	defer obrows.Close()
	for obrows.Next() {
		var x waitauthority.OutboxRecord
		var acked *time.Time
		var created time.Time
		if err := obrows.Scan(&x.OutboxID, &x.Sink, &x.ObjectID, &x.Payload, &x.Acked, &acked, &created); err != nil {
			return nil, err
		}
		x.AckedAt, x.CreatedAt = normTimePtr(acked), created.UTC()
		rec := x
		snap.Outbox[x.OutboxID] = &rec
	}
	if err := obrows.Err(); err != nil {
		return nil, err
	}

	// Audit log
	arows, err := tx.Query(ctx, `SELECT commit_pos, operation, actor, object_id, outcome, reason, recorded_at FROM qm_auth.audit_log ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer arows.Close()
	for arows.Next() {
		var e waitauthority.AuditEntry
		var cpos int64
		var recAt time.Time
		if err := arows.Scan(&cpos, &e.Operation, &e.Actor, &e.ObjectID, &e.Outcome, &e.Reason, &recAt); err != nil {
			return nil, err
		}
		e.CommitPos, e.RecordedAt = uint64(cpos), recAt.UTC()
		snap.Audit = append(snap.Audit, e)
	}
	return snap, arows.Err()
}

// ---------------------------------------------------------------------------
// Deterministic normalizers shared by Tier 2 source & target hashing
// ---------------------------------------------------------------------------

func scanZeroTime(t time.Time) time.Time {
	u := normTime(t)
	if u.Equal(zeroTime) {
		return time.Time{}
	}
	return u
}

func sortDeps(deps []store.Dependency) {
	sort.Slice(deps, func(i, j int) bool {
		if deps[i].IsExternal != deps[j].IsExternal {
			return !deps[i].IsExternal
		}
		if deps[i].Type != deps[j].Type {
			return deps[i].Type < deps[j].Type
		}
		return deps[i].DependsOn < deps[j].DependsOn
	})
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func nonNilMap[K comparable, V any](m map[K]V) map[K]V {
	if m == nil {
		return map[K]V{}
	}
	return m
}

func normalizeEventsForHash(in []store.ProtocolEvent) []store.ProtocolEvent {
	out := make([]store.ProtocolEvent, len(in))
	for i, ev := range in {
		ev.At = normTime(ev.At)
		if len(ev.Audience) == 0 {
			ev.Audience = nil
		}
		out[i] = ev
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

func normalizeDelegationsForHash(in []LegacyDelegation) []LegacyDelegation {
	out := make([]LegacyDelegation, len(in))
	for i, d := range in {
		d.Spec.Version = store.DelegationSchemaVersion
		d.Spec.CreatedAt = normTime(d.Spec.CreatedAt)
		d.Spec.Deadline = normTimePtr(d.Spec.Deadline)
		// Clear dangling task ID if nulled in Postgres; both sides agree because
		// we normalize spec.Bead using task presence in plan vs Postgres.
		evs := make([]store.DelegationEvent, len(d.Events))
		for j, ev := range d.Events {
			ev.At = normTime(ev.At)
			if len(ev.Beads) == 0 {
				ev.Beads = nil
			}
			evs[j] = ev
		}
		d.Events = evs
		out[i] = d
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Spec.ID < out[j].Spec.ID })
	return out
}

func normalizeJobsForHash(jobs []LegacyJob, claims []store.JobClaim, holds []store.TaskHold) any {
	jout := make([]LegacyJob, len(jobs))
	for i, j := range jobs {
		j.Spec.Version = store.JobSchemaVersion
		j.Spec.CreatedAt = normTime(j.Spec.CreatedAt)
		evs := make([]store.JobEvent, len(j.Events))
		for k, ev := range j.Events {
			ev.At = normTime(ev.At)
			evs[k] = ev
		}
		j.Events = evs
		jout[i] = j
	}
	sort.Slice(jout, func(i, j int) bool { return jout[i].Spec.ID < jout[j].Spec.ID })

	cout := make([]store.JobClaim, len(claims))
	for i, c := range claims {
		c.At = normTime(c.At)
		cout[i] = c
	}
	sort.Slice(cout, func(i, j int) bool {
		ki := store.SHA256Hex([]byte(cout[i].Kind + "|" + cout[i].Bead + "|" + cout[i].Hash))
		kj := store.SHA256Hex([]byte(cout[j].Kind + "|" + cout[j].Bead + "|" + cout[j].Hash))
		return ki < kj
	})

	hout := make([]store.TaskHold, len(holds))
	for i, h := range holds {
		h.At = normTime(h.At)
		hout[i] = h
	}
	sort.Slice(hout, func(i, j int) bool { return hout[i].Bead < hout[j].Bead })

	return struct {
		Jobs   []LegacyJob      `json:"jobs"`
		Claims []store.JobClaim `json:"claims"`
		Holds  []store.TaskHold `json:"holds"`
	}{Jobs: jout, Claims: cout, Holds: hout}
}

func normalizeIdemKeysForHash(in []store.IdempotencyKeyRecord) []store.IdempotencyKeyRecord {
	out := make([]store.IdempotencyKeyRecord, len(in))
	for i, r := range in {
		if r.V == 0 {
			r.V = store.ProtocolVersion
		}
		r.CreatedAt = normTime(r.CreatedAt)
		r.DoneAt = normTimePtr(r.DoneAt)
		out[i] = r
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Family != out[j].Family {
			return out[i].Family < out[j].Family
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func normalizeReviewLoopForHash(st store.ReviewLoopState) store.ReviewLoopState {
	st.Version = store.ReviewLoopSchemaVersion
	if st.MaxRounds < 0 {
		st.MaxRounds = store.DefaultReviewMaxRounds
	}
	st.EscalatedAt = normTime(st.EscalatedAt)
	st.UpdatedAt = normTime(st.UpdatedAt)
	if len(st.SpawnedReviewers) == 0 {
		st.SpawnedReviewers = nil
	}
	if len(st.PendingResolveBeads) == 0 {
		st.PendingResolveBeads = nil
	}
	if len(st.Rounds) == 0 {
		st.Rounds = nil
	} else {
		rds := make([]store.ReviewRound, len(st.Rounds))
		for i, rd := range st.Rounds {
			rd.RequestedAt = normTime(rd.RequestedAt)
			rd.VerdictAt = normTime(rd.VerdictAt)
			rd.RoutedAt = normTime(rd.RoutedAt)
			if len(rd.MatchedSecurityPaths) == 0 {
				rd.MatchedSecurityPaths = nil
			}
			if len(rd.Findings) == 0 {
				rd.Findings = nil
			}
			if len(rd.Later) == 0 {
				rd.Later = nil
			}
			rds[i] = rd
		}
		st.Rounds = rds
	}
	return st
}

func normalizeDistillForHash(has bool, st store.DistillState) any {
	if !has {
		return struct {
			Has bool `json:"has"`
		}{Has: false}
	}
	ps := make([]store.DistillProposal, len(st.Proposals))
	for i, p := range st.Proposals {
		p.FirstSeen = normTime(p.FirstSeen)
		p.LastSeen = normTime(p.LastSeen)
		p.ApprovedAt = normTime(p.ApprovedAt)
		p.AppliedAt = normTime(p.AppliedAt)
		p.DismissedAt = normTime(p.DismissedAt)
		if len(p.SourceBeads) == 0 {
			p.SourceBeads = nil
		}
		if len(p.Evidence) == 0 {
			p.Evidence = nil
		}
		if len(p.SeenFingerprints) == 0 {
			p.SeenFingerprints = nil
		}
		ps[i] = p
	}
	store.SortDistillProposals(ps)
	return struct {
		Has        bool                    `json:"has"`
		LastScanAt time.Time               `json:"last_scan_at"`
		Proposals  []store.DistillProposal `json:"proposals"`
	}{Has: true, LastScanAt: normTime(st.LastScanAt), Proposals: ps}
}

func normalizeFrictionForHash(in []store.FrictionRecord) []store.FrictionRecord {
	out := make([]store.FrictionRecord, len(in))
	for i, f := range in {
		f.Version = store.FrictionSchemaVersion
		f.At = normTime(f.At)
		out[i] = f
	}
	return out
}

func normalizeTickerForHash(t plannedTicker) canonTicker {
	hasRow := t.HasState || t.Heartbeat != nil
	return canonTicker{
		HasRow:    hasRow,
		Meta:      t.Meta,
		Snapshots: nonNilMap(t.Snapshots),
		Heartbeat: t.Heartbeat,
	}
}

func normalizeInboxForHash(in []LegacyInboxItem) []canonInboxItem {
	out := make([]canonInboxItem, len(in))
	for i, it := range in {
		out[i] = canonInboxItem{
			ID: it.Item.ID, Bead: it.Item.Bead, Kind: it.Item.Kind,
			Summary: it.Item.Summary, Clears: it.Item.Clears,
			At: normTime(it.Item.At), Archived: it.Archived,
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func normalizeDeskEventsForHash(in []LegacyDeskEvent) []canonDeskEvent {
	out := make([]canonDeskEvent, len(in))
	for i, de := range in {
		ev := de.Item.DeskEvent
		ev.At = normTime(ev.At)
		out[i] = canonDeskEvent{ID: de.Item.ID, Event: ev, Archived: de.Archived}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func normalizeDeskEscalations(in *store.DeskEscalations) *store.DeskEscalations {
	if in == nil {
		return nil
	}
	cp := &store.DeskEscalations{
		Version: in.Version,
		Seen:    map[string]time.Time{},
		Routed:  map[string]string{},
	}
	if cp.Version == 0 {
		cp.Version = 1
	}
	for k, v := range in.Seen {
		cp.Seen[k] = normTime(v)
	}
	for k, v := range in.Routed {
		cp.Routed[k] = v
	}
	return cp
}

func normalizeOutboxLedger(in *store.OutboxLedger) *store.OutboxLedger {
	if in == nil {
		return nil
	}
	if len(in.Channels) == 0 {
		return nil
	}
	out := &store.OutboxLedger{
		Version:  1,
		Channels: map[string]store.OutboxSurfaceState{},
	}
	for ch, st := range in.Channels {
		ns := store.OutboxSurfaceState{
			Cursor:    st.Cursor,
			UpdatedAt: normTime(st.UpdatedAt),
			Entries:   map[string]store.OutboxEntry{},
		}
		for id, e := range st.Entries {
			e.ItemID = id
			e.FirstReportedAt = normTime(e.FirstReportedAt)
			e.LastReportedAt = normTime(e.LastReportedAt)
			if e.DayCount < 1 {
				e.DayCount = 1
			}
			ns.Entries[id] = e
		}
		out.Channels[ch] = ns
	}
	return out
}

func normalizeQuestionCardsForHash(in []store.QuestionCard) []store.QuestionCard {
	out := make([]store.QuestionCard, len(in))
	for i, c := range in {
		c.CreatedAt = normTime(c.CreatedAt)
		out[i] = c
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bead < out[j].Bead })
	return out
}

func normalizeMilestonesForHash(in []store.MilestoneRecord) []store.MilestoneRecord {
	out := make([]store.MilestoneRecord, len(in))
	for i, m := range in {
		m.At = normTime(m.At)
		out[i] = m
	}
	return out
}

func normalizeWorkerMessagesForHash(in []LegacyWorkerMessage) []LegacyWorkerMessage {
	out := make([]LegacyWorkerMessage, len(in))
	for i, wm := range in {
		wm.Message.CreatedAt = normTime(wm.Message.CreatedAt)
		wm.Message.UpdatedAt = normTime(wm.Message.UpdatedAt)
		evs := make([]store.WorkerMessageEvent, len(wm.Events))
		for j, ev := range wm.Events {
			ev.At = normTime(ev.At)
			evs[j] = ev
		}
		wm.Events = evs
		out[i] = wm
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Message.ID < out[j].Message.ID })
	return out
}

func normalizeSignalsForHash(in []store.SignalRecord) []store.SignalRecord {
	out := make([]store.SignalRecord, len(in))
	for i, s := range in {
		s.V = 0 // qm_core.signals does not store a schema version column
		s.At = normTime(s.At)
		s.ExpiresAt = normTimePtr(s.ExpiresAt)
		if len(s.Evidence) == 0 {
			s.Evidence = nil
		}
		out[i] = s
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bead != out[j].Bead {
			return out[i].Bead < out[j].Bead
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Seq < out[j].Seq
	})
	return out
}

func normalizeLeasesForHash(in []LegacyLease) []LegacyLease {
	out := make([]LegacyLease, len(in))
	for i, l := range in {
		if l.Lease != nil {
			cp := *l.Lease
			cp.AcquiredAt = normTime(cp.AcquiredAt)
			cp.ExpiresAt = normTime(cp.ExpiresAt)
			cp.RenewedAt = normTimePtr(cp.RenewedAt)
			cp.EndedAt = normTimePtr(cp.EndedAt)
			l.Lease = &cp
		}
		evs := make([]store.ResourceLeaseEvent, len(l.Events))
		for j, ev := range l.Events {
			ev.At = normTime(ev.At)
			ev.ExpiresAt = normTimePtr(ev.ExpiresAt)
			evs[j] = ev
		}
		l.Events = evs
		out[i] = l
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Resource < out[j].Resource })
	return out
}

func schedulesMapOrEmpty(s *store.ScheduleState) map[string]store.ScheduleStateEntry {
	if s == nil || s.Schedules == nil {
		return map[string]store.ScheduleStateEntry{}
	}
	return s.Schedules
}
