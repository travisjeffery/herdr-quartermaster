package store

import (
	"context"
	"time"
)

// TickerOps persists ticker snapshots and lightweight tick heartbeats.
type TickerOps interface {
	LoadTickerState(ctx context.Context) (TickerState, error)
	SaveTickerState(ctx context.Context, st TickerState) error
	LoadTickerHeartbeat(ctx context.Context) (TickerHeartbeat, bool, error)
	SaveTickerHeartbeat(ctx context.Context, hb TickerHeartbeat) error
}

// InboxOps persists coordinator inbox items and their archived history.
type InboxOps interface {
	WriteInboxEvent(ctx context.Context, ev InboxEvent) (string, error)
	ListInbox(ctx context.Context) ([]InboxItem, error)
	ArchiveInbox(ctx context.Context, ids []string) (int, error)
	ListArchivedInbox(ctx context.Context, since time.Time) ([]InboxItem, error)
}

// DeskOps persists desk events, monotonic desk cursors, and escalation state.
type DeskOps interface {
	WriteDeskEvent(ctx context.Context, ev DeskEvent) (DeskEvent, string, error)
	ListDeskEvents(ctx context.Context) ([]DeskEventItem, error)
	ArchiveDeskEvents(ctx context.Context, ids []string) (int, error)
	LoadDeskEscalations(ctx context.Context) (DeskEscalations, error)
	SaveDeskEscalations(ctx context.Context, esc DeskEscalations) error
	LoadDeskCursor(ctx context.Context) (DeskCursor, error)
	SaveDeskCursor(ctx context.Context, cur DeskCursor) error
}

// OutboxOps persists queued worker briefs/autonomy notices and delivery ledgers.
type OutboxOps interface {
	QueueOutbox(ctx context.Context, msg OutboxMessage) error
	ListOutbox(ctx context.Context, host string) ([]OutboxMessage, error)
	ConsumeOutbox(ctx context.Context, host, agent, kind string) (OutboxMessage, bool, error)
	ClearOutbox(ctx context.Context, agent string) error
	MoveOutbox(ctx context.Context, fromAgent, toAgent string) error
	LoadOutboxLedger(ctx context.Context) (OutboxLedger, error)
	SaveOutboxLedger(ctx context.Context, ledger OutboxLedger) error
	WithOutboxLedgerLock(ctx context.Context, fn func(*OutboxLedger) (dirty bool, err error)) error
}

// AutonomyOps persists global/per-task autonomy overrides, leases, breakers,
// and the emergency stop flag.
type AutonomyOps interface {
	LoadAutonomy(ctx context.Context) (AutonomyState, bool, error)
	SaveAutonomy(ctx context.Context, st AutonomyState) error
	IsAutonomyStopped(ctx context.Context) (bool, error)
	SetAutonomyStopped(ctx context.Context, stopped bool, at time.Time) error
}

// JournalOps appends and reads audit journal entries.
type JournalOps interface {
	AppendJournal(ctx context.Context, rec JournalRecord) error
	ReadJournal(ctx context.Context, since time.Time) ([]JournalRecord, error)
}

// CardOps persists structured question cards and task milestones.
type CardOps interface {
	GetQuestionCard(ctx context.Context, taskID string) (QuestionCard, bool, error)
	SaveQuestionCard(ctx context.Context, card QuestionCard) error
	ClearQuestionCard(ctx context.Context, taskID string) error
	ListQuestionCards(ctx context.Context) ([]QuestionCard, error)
	AppendMilestone(ctx context.Context, rec MilestoneRecord) error
	ListMilestones(ctx context.Context, taskID string) ([]MilestoneRecord, error)
}

// MessageOps persists worker messages and their delivery event logs.
type MessageOps interface {
	SaveMessage(ctx context.Context, msg WorkerMessage) error
	GetMessage(ctx context.Context, id string) (WorkerMessage, bool, error)
	ListMessages(ctx context.Context) ([]WorkerMessage, error)
	AppendMessageEvent(ctx context.Context, id string, ev WorkerMessageEvent) error
	ListMessageEvents(ctx context.Context, id string) ([]WorkerMessageEvent, error)
}

// SignalOps persists sequenced per-(task, name) signals.
type SignalOps interface {
	AppendSignal(ctx context.Context, rec SignalRecord) (SignalRecord, error)
	ListSignals(ctx context.Context, taskID, name string) ([]SignalRecord, error)
	LatestSignal(ctx context.Context, taskID, name string) (SignalRecord, bool, error)
}

// LeaseOps persists resource leases, monotonic fencing counters, and lease history.
type LeaseOps interface {
	GetLease(ctx context.Context, resource string) (*ResourceLease, error)
	SaveLease(ctx context.Context, lease ResourceLease) error
	ListLeases(ctx context.Context) ([]ResourceLease, error)
	ReadLeaseFence(ctx context.Context, resource string) (int64, error)
	// NextLeaseFence increments and persists the monotonic fencing counter; callers must hold WithLeaseLock.
	NextLeaseFence(ctx context.Context, resource string) (int64, error)
	AppendLeaseEvent(ctx context.Context, resource string, ev ResourceLeaseEvent) error
	ListLeaseEvents(ctx context.Context, resource string) ([]ResourceLeaseEvent, error)
	WithLeaseLock(ctx context.Context, resource string, fn func() error) error
}

// WatchOps persists polling/reactive watches.
type WatchOps interface {
	LoadWatches(ctx context.Context) ([]Watch, error)
	SaveWatches(ctx context.Context, watches []Watch) error
	WithWatchesLock(ctx context.Context, fn func() error) error
}

// TimerOps persists one-shot wake timers.
type TimerOps interface {
	GetTimer(ctx context.Context, id string) (Timer, bool, error)
	SaveTimer(ctx context.Context, t Timer) error
	ListTimers(ctx context.Context) ([]Timer, error)
	DeleteTimer(ctx context.Context, id string) error
	WithTimersLock(ctx context.Context, fn func() error) error
}

// ScheduleOps persists recurring schedule run state.
type ScheduleOps interface {
	LoadScheduleState(ctx context.Context) (ScheduleState, error)
	SaveScheduleState(ctx context.Context, st ScheduleState) error
	WithScheduleLock(ctx context.Context, fn func(*ScheduleState) (dirty bool, err error)) error
}

// SnoozeOps persists temporary needs_me snooze entries.
type SnoozeOps interface {
	LoadSnoozeState(ctx context.Context) (SnoozeState, error)
	SaveSnoozeState(ctx context.Context, st SnoozeState) error
	MutateSnoozeState(ctx context.Context, now time.Time, fn func(*SnoozeState) error) error
}

// SourceHealthOps persists degraded-source probe health.
type SourceHealthOps interface {
	LoadSourceHealth(ctx context.Context) (SourceHealthState, error)
	SaveSourceHealth(ctx context.Context, st SourceHealthState) error
	UpdateSourceHealth(ctx context.Context, fn func(*SourceHealthState) (dirty bool, err error)) error
}

// PlanOps persists execution plans and their step event logs.
type PlanOps interface {
	SavePlan(ctx context.Context, digest string, plan ExecutionPlan) error
	GetPlan(ctx context.Context, digest string) (ExecutionPlan, bool, error)
	ListPlanDigests(ctx context.Context) ([]string, error)
	AppendPlanEvent(ctx context.Context, digest string, ev PlanEvent) error
	ListPlanEvents(ctx context.Context, digest string) ([]PlanEvent, error)
}

// WorkflowOps persists workflow specs and their append-only event logs.
type WorkflowOps interface {
	SaveWorkflow(ctx context.Context, spec WorkflowSpec) error
	GetWorkflow(ctx context.Context, id string) (WorkflowSpec, bool, error)
	ListWorkflows(ctx context.Context) ([]WorkflowSpec, error)
	AppendWorkflowEvent(ctx context.Context, id string, ev WorkflowEvent) error
	ListWorkflowEvents(ctx context.Context, id string) ([]WorkflowEvent, error)
}

// CouncilOps persists multi-agent council states.
type CouncilOps interface {
	SaveCouncil(ctx context.Context, st CouncilState) error
	GetCouncil(ctx context.Context, id string) (CouncilState, bool, error)
	ListCouncils(ctx context.Context) ([]CouncilState, error)
}

// TapNonceOps enforces single-use replay protection for signed tap tokens.
// Cryptographic signing keys remain strictly outside the store (local 0600 files).
type TapNonceOps interface {
	ConsumeTapNonce(ctx context.Context, nonce string, expiresAt, now time.Time) (alreadySpent bool, err error)
}

// NotifyOps persists webhook/command notification delivery status.
type NotifyOps interface {
	LoadNotifyStatus(ctx context.Context) (NotifyStatusFile, error)
	SaveNotifyStatus(ctx context.Context, st NotifyStatusFile) error
	WithNotifyLock(ctx context.Context, fn func() error) error
}

// DesktopOps persists desktop notification receipts.
type DesktopOps interface {
	LoadDesktopJournal(ctx context.Context) (DesktopJournal, error)
	SaveDesktopJournal(ctx context.Context, j DesktopJournal) error
	WithDesktopLock(ctx context.Context, fn func() error) error
}

// InboxRunnerOps persists headless inbox runner state and attempt counters.
type InboxRunnerOps interface {
	LoadInboxRunnerState(ctx context.Context) (InboxRunnerState, error)
	SaveInboxRunnerState(ctx context.Context, st InboxRunnerState) error
}

// DigestOps persists last-delivered digest snapshots.
type DigestOps interface {
	LoadDigestState(ctx context.Context) (DigestState, bool, error)
	SaveDigestState(ctx context.Context, st DigestState) error
}

// Layer2DecisionOps persists pending/answered background coordinator dialogs.
type Layer2DecisionOps interface {
	GetLayer2Decision(ctx context.Context, hash string) (Layer2Decision, bool, error)
	SaveLayer2Decision(ctx context.Context, d Layer2Decision) error
	ListLayer2Decisions(ctx context.Context) ([]Layer2Decision, error)
	DeleteLayer2Decision(ctx context.Context, hash string) error
}

// OpsStore aggregates all operational Quartermaster persistence slices.
type OpsStore interface {
	TickerOps
	InboxOps
	DeskOps
	OutboxOps
	AutonomyOps
	JournalOps
	CardOps
	MessageOps
	SignalOps
	LeaseOps
	WatchOps
	TimerOps
	ScheduleOps
	SnoozeOps
	SourceHealthOps
	PlanOps
	WorkflowOps
	CouncilOps
	TapNonceOps
	NotifyOps
	DesktopOps
	InboxRunnerOps
	DigestOps
	Layer2DecisionOps
}
