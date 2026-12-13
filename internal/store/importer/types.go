package importer

import (
	"context"
	"errors"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

var (
	// ErrActiveWriter indicates one or more legacy writers (ticker, executor,
	// headless leases, inbox runner) are still active against the legacy state dir.
	ErrActiveWriter = errors.New("legacy writer still active; stop writers or pass --from-snapshot")
	// ErrSourceMutated indicates the legacy Dolt/Beads or state-dir snapshot
	// changed between the pre-read fingerprint and pre-commit verification.
	ErrSourceMutated = errors.New("legacy source mutated during import")
	// ErrTargetNotEmpty indicates the target PostgreSQL database already holds
	// imported or live rows and cannot accept a one-shot import.
	ErrTargetNotEmpty = errors.New("target PostgreSQL store is not empty")
	// ErrParityMismatch indicates one or more 3-tier parity certification checks
	// failed between the legacy source and PostgreSQL target.
	ErrParityMismatch = errors.New("import parity certification failed")
	// ErrKeyHygiene indicates a signing or cursor encryption key violates D9
	// isolation (e.g. located inside PGDATA).
	ErrKeyHygiene = errors.New("secret key hygiene violation")
	// ErrNoVerifiedImportBaseline indicates PostgreSQL has no verified
	// qm_core.store_import_runs record to compare against.
	ErrNoVerifiedImportBaseline = errors.New("no verified import baseline in qm_core.store_import_runs")
	// ErrBaselineMismatch indicates the supplied legacy source or store identity
	// does not match the verified import baseline in qm_core.store_import_runs.
	ErrBaselineMismatch = errors.New("legacy source does not match verified import baseline")
	// ErrPostCutoverDivergence indicates one or more non-allowlisted domains
	// diverged in PostgreSQL relative to the verified import baseline.
	ErrPostCutoverDivergence = errors.New("post-cutover divergence detected in PostgreSQL")
)

// Options configures one execution of Import (normal, --dry-run, or --verify-only).
type Options struct {
	// FromBeads is the legacy .beads directory path (optional when BeadsReader is set).
	FromBeads string
	// FromState is the legacy Quartermaster state directory path.
	FromState string
	// FromSnapshot disables live-writer quiescence checks because the source is
	// an offline filesystem/Dolt snapshot rather than live directories.
	FromSnapshot bool
	// DryRun stages the full import and executes 3-tier parity certification
	// inside a PostgreSQL transaction, then rolls back leaving zero rows committed.
	DryRun bool
	// VerifyOnly performs read-only 3-tier parity verification against an already
	// imported PostgreSQL database without writing any rows.
	VerifyOnly bool

	// InstallationID and HistoryLineage identify the PostgreSQL store in
	// qm_core.store_identity when creating it (and are verified when already set).
	InstallationID string
	HistoryLineage string

	// ExpectedPGData is checked alongside db.Durability().DataDirectory to enforce
	// D9 key hygiene (tap/secret and events/cursor.key must live outside PGDATA).
	ExpectedPGData string
	// CursorKeyPath and TapSecretPath override the default paths under FromState.
	CursorKeyPath string
	TapSecretPath string

	// BeadsReader optionally overrides the default read-only bd CLI reader
	// (e.g. a direct server-mode Dolt SQL reader or a test fixture reader).
	BeadsReader BeadsReader

	// Now overrides the clock for deterministic timestamps (defaults to time.Now).
	Now func() time.Time

	// BeforeCommitHook is an optional test hook invoked after staging and before
	// the final source-fingerprint re-check and commit, enabling deterministic
	// mid-import mutation tests.
	BeforeCommitHook func(ctx context.Context) error
}

// BeadsReader reads legacy task graph, ready set, memories, and optional
// single-authority state from Dolt/Beads in strictly read-only mode.
type BeadsReader interface {
	Read(ctx context.Context) (BeadsData, error)
	Fingerprint(ctx context.Context) (BeadsFingerprint, error)
}

// FileDigest captures immutable fingerprint attributes of one legacy file.
type FileDigest struct {
	RelPath   string `json:"rel_path"`
	Size      int64  `json:"size"`
	MtimeNano int64  `json:"mtime_nano"`
	SHA256    string `json:"sha256"`
}

// BeadsFingerprint captures the integrity fingerprint of the legacy Dolt/Beads store.
type BeadsFingerprint struct {
	BeadsDir    string       `json:"beads_dir,omitempty"`
	DoltHead    string       `json:"dolt_head,omitempty"`
	DoltWorking string       `json:"dolt_working,omitempty"`
	Files       []FileDigest `json:"files,omitempty"`
	Digest      string       `json:"digest"`
}

// StateFingerprint captures the integrity fingerprint of the legacy state dir.
type StateFingerprint struct {
	StateDir  string       `json:"state_dir,omitempty"`
	FileCount int          `json:"file_count"`
	Files     []FileDigest `json:"files,omitempty"`
	Digest    string       `json:"digest"`
}

// LegacyAuthorityCommit mirrors one row of legacy wait_authority_commits.
type LegacyAuthorityCommit struct {
	InstallationID string    `json:"installation_id"`
	CommitPos      uint64    `json:"commit_pos"`
	FenceTerm      uint64    `json:"fence_term"`
	StateRoot      string    `json:"state_root"`
	CommittedAt    time.Time `json:"committed_at"`
}

// AuthorityData holds optional server-mode Dolt wait_authority tables.
type AuthorityData struct {
	Snapshot *waitauthority.StateSnapshot `json:"snapshot,omitempty"`
	Commits  []LegacyAuthorityCommit      `json:"commits,omitempty"`
}

// BeadsData holds the full task graph, ready set, memories, and optional
// wait-authority data read from legacy Dolt/Beads.
type BeadsData struct {
	BackendMode string         `json:"backend_mode"`
	Tasks       []store.Task   `json:"tasks"`
	ReadyIDs    []string       `json:"ready_ids"`
	Memories    []store.Memory `json:"memories"`
	Authority   *AuthorityData `json:"authority,omitempty"`
}

// LegacyDelegation bundles a delegation spec and its append-only event log.
type LegacyDelegation struct {
	Spec   store.DelegationSpec    `json:"spec"`
	Events []store.DelegationEvent `json:"events"`
}

// LegacyJob bundles a coordinator job spec and its append-only event log.
type LegacyJob struct {
	Spec   store.JobSpec    `json:"spec"`
	Events []store.JobEvent `json:"events"`
}

// LegacyInboxItem holds one active or archived inbox item from inbox/ or inbox/done/.
type LegacyInboxItem struct {
	Item       store.InboxItem `json:"item"`
	Archived   bool            `json:"archived"`
	ArchivedAt *time.Time      `json:"archived_at,omitempty"`
}

// LegacyDeskEvent holds one active or archived desk event from desk/events/ or desk/events/done/.
type LegacyDeskEvent struct {
	Item       store.DeskEventItem `json:"item"`
	Archived   bool                `json:"archived"`
	ArchivedAt *time.Time          `json:"archived_at,omitempty"`
}

// LegacyWorkerMessage bundles a worker message and its event log.
type LegacyWorkerMessage struct {
	Message store.WorkerMessage        `json:"message"`
	Events  []store.WorkerMessageEvent `json:"events"`
}

// LegacyLease bundles a resource lease directory (lease.json, fence, events.jsonl).
type LegacyLease struct {
	Resource string                     `json:"resource"`
	Lease    *store.ResourceLease       `json:"lease,omitempty"`
	Fencing  int64                      `json:"fencing"`
	Events   []store.ResourceLeaseEvent `json:"events,omitempty"`
}

// LegacyPlan bundles an execution plan and its event log.
type LegacyPlan struct {
	Digest string              `json:"digest"`
	Plan   store.ExecutionPlan `json:"plan"`
	Events []store.PlanEvent   `json:"events,omitempty"`
}

// LegacyWorkflow bundles a workflow spec and its event log.
type LegacyWorkflow struct {
	Spec   store.WorkflowSpec    `json:"spec"`
	Events []store.WorkflowEvent `json:"events,omitempty"`
}

// StateData holds every operational domain read from the legacy state directory.
// Secret key material (tap/secret, events/cursor.key) is never loaded into StateData.
type StateData struct {
	Events          []store.ProtocolEvent        `json:"events,omitempty"`
	EventMeta       *store.EventLogMeta          `json:"event_meta,omitempty"`
	Delegations     []LegacyDelegation           `json:"delegations,omitempty"`
	Jobs            []LegacyJob                  `json:"jobs,omitempty"`
	JobClaims       []store.JobClaim             `json:"job_claims,omitempty"`
	TaskHolds       []store.TaskHold             `json:"task_holds,omitempty"`
	IdempotencyKeys []store.IdempotencyKeyRecord `json:"idempotency_keys,omitempty"`
	ReviewLoops     []store.ReviewLoopState      `json:"review_loops,omitempty"`
	Verify          store.VerifyState            `json:"verify,omitempty"`
	HasVerify       bool                         `json:"has_verify,omitempty"`
	Distill         store.DistillState           `json:"distill,omitempty"`
	HasDistill      bool                         `json:"has_distill,omitempty"`
	Friction        []store.FrictionRecord       `json:"friction,omitempty"`
	Ticker          store.TickerState            `json:"ticker,omitempty"`
	HasTicker       bool                         `json:"has_ticker,omitempty"`
	Heartbeat       *store.TickerHeartbeat       `json:"heartbeat,omitempty"`
	Inbox           []LegacyInboxItem            `json:"inbox,omitempty"`
	DeskEvents      []LegacyDeskEvent            `json:"desk_events,omitempty"`
	DeskEscalations *store.DeskEscalations       `json:"desk_escalations,omitempty"`
	DeskCursor      *store.DeskCursor            `json:"desk_cursor,omitempty"`
	OutboxMessages  []store.OutboxMessage        `json:"outbox_messages,omitempty"`
	OutboxLedger    *store.OutboxLedger          `json:"outbox_ledger,omitempty"`
	Autonomy        *store.AutonomyState         `json:"autonomy,omitempty"`
	AutonomyStopped bool                         `json:"autonomy_stopped,omitempty"`
	AutonomyStopAt  *time.Time                   `json:"autonomy_stopped_at,omitempty"`
	Journal         []store.JournalRecord        `json:"journal,omitempty"`
	QuestionCards   []store.QuestionCard         `json:"question_cards,omitempty"`
	Milestones      []store.MilestoneRecord      `json:"milestones,omitempty"`
	Messages        []LegacyWorkerMessage        `json:"messages,omitempty"`
	Signals         []store.SignalRecord         `json:"signals,omitempty"`
	Leases          []LegacyLease                `json:"leases,omitempty"`
	Watches         []store.Watch                `json:"watches,omitempty"`
	HasWatches      bool                         `json:"has_watches,omitempty"`
	Timers          []store.Timer                `json:"timers,omitempty"`
	Schedules       *store.ScheduleState         `json:"schedules,omitempty"`
	Snoozes         *store.SnoozeState           `json:"snoozes,omitempty"`
	SourceHealth    *store.SourceHealthState     `json:"source_health,omitempty"`
	Plans           []LegacyPlan                 `json:"plans,omitempty"`
	Workflows       []LegacyWorkflow             `json:"workflows,omitempty"`
	Councils        []store.CouncilState         `json:"councils,omitempty"`
	TapUsedNonces   map[string]int64             `json:"tap_used_nonces,omitempty"`
	NotifyStatus    *store.NotifyStatusFile      `json:"notify_status,omitempty"`
	DesktopJournal  *store.DesktopJournal        `json:"desktop_journal,omitempty"`
	InboxRunner     *store.InboxRunnerState      `json:"inbox_runner,omitempty"`
	DigestState     *store.DigestState           `json:"digest_state,omitempty"`
	Layer2Decisions []store.Layer2Decision       `json:"layer2_decisions,omitempty"`
}

// DanglingReference records a historical reference to a purged or missing task
// (or job) encountered during import rather than silently dropping it.
type DanglingReference struct {
	Table       string `json:"table"`
	RecordID    string `json:"record_id"`
	Column      string `json:"column"`
	MissingID   string `json:"missing_id"`
	Disposition string `json:"disposition"` // "nulled_fk", "skipped_missing_task", "skipped_missing_job", "skipped_self_dep", "kept_in_meta_json"
}

// DedupedReviewRound records a pre-reset duplicate review round collapsed so
// qm_core.review_rounds satisfies UNIQUE (task_id, round) and UNIQUE (task_id, head_sha).
type DedupedReviewRound struct {
	TaskID  string `json:"task_id"`
	Round   int    `json:"round"`
	HeadSHA string `json:"head_sha"`
	Reason  string `json:"reason"`
}

// KeyHygieneReport documents D9 isolation verification for tap/secret and events/cursor.key.
type KeyHygieneReport struct {
	OK                     bool     `json:"ok"`
	PGData                 string   `json:"pgdata,omitempty"`
	TapSecretPath          string   `json:"tap_secret_path,omitempty"`
	TapSecretExists        bool     `json:"tap_secret_exists"`
	TapSecretOutsidePGData bool     `json:"tap_secret_outside_pgdata"`
	CursorKeyPath          string   `json:"cursor_key_path,omitempty"`
	CursorKeyExists        bool     `json:"cursor_key_exists"`
	CursorKeyOutsidePGData bool     `json:"cursor_key_outside_pgdata"`
	ExcludedKeyFiles       []string `json:"excluded_key_files,omitempty"`
}

// ImportReport is the machine-readable certification report emitted by Import.
type ImportReport struct {
	OK                     bool                 `json:"ok"`
	Mode                   string               `json:"mode"` // "import", "dry-run", "verify-only"
	Committed              bool                 `json:"committed"`
	Verified               bool                 `json:"verified"`
	SourceBackend          string               `json:"source_backend"`
	BeadsFingerprint       BeadsFingerprint     `json:"beads_fingerprint"`
	StateFingerprint       StateFingerprint     `json:"state_fingerprint"`
	InstallationID         string               `json:"installation_id"`
	HistoryLineage         string               `json:"history_lineage"`
	SchemaEpoch            int64                `json:"schema_epoch"`
	EventLogEpoch          string               `json:"event_log_epoch,omitempty"`
	TableCounts            map[string]int       `json:"table_counts"`
	TargetTableCounts      map[string]int       `json:"target_table_counts,omitempty"`
	ParityHashes           map[string]string    `json:"parity_hashes"`
	TargetParityHashes     map[string]string    `json:"target_parity_hashes,omitempty"`
	ReadyTaskCount         int                  `json:"ready_task_count"`
	ReadyTasksParity       bool                 `json:"ready_tasks_parity"`
	StateRootSource        string               `json:"state_root_source,omitempty"`
	StateRootTarget        string               `json:"state_root_target,omitempty"`
	StateRootParity        bool                 `json:"state_root_parity"`
	CommitChainCount       int                  `json:"commit_chain_count"`
	CommitChainValid       bool                 `json:"commit_chain_valid"`
	NormalizedLegacyClosed []string             `json:"normalized_legacy_closed,omitempty"`
	SynthesizedAuthTasks   []string             `json:"synthesized_authority_tasks,omitempty"`
	DedupedReviewRounds    []DedupedReviewRound `json:"deduped_review_rounds,omitempty"`
	DanglingReferences     []DanglingReference  `json:"dangling_references,omitempty"`
	KeyHygiene             KeyHygieneReport     `json:"key_hygiene"`
	ParityFailures         []string             `json:"parity_failures,omitempty"`
	StartedAt              time.Time            `json:"started_at"`
	CompletedAt            time.Time            `json:"completed_at"`
}

// ExportOptions configures ExportLegacy (`quartermaster store export-legacy`).
type ExportOptions struct {
	OutDir string
	// Since filters exported tasks, notes, and memories to those created or updated
	// at or after Since. When zero and All is false, ExportLegacy uses the latest
	// verified store_import_runs.completed_at (or exports all rows if none exists).
	Since time.Time
	// All exports every task, note, label, dependency, and memory regardless of
	// store_import_runs.completed_at.
	All bool
	// FromBeads optionally points at the legacy .beads import baseline so
	// ExportLegacy can diff baseline tasks and memories against PostgreSQL to
	// emit exact removals (including closed-task label/dependency removals) and
	// memory tombstones for keys absent in PostgreSQL.
	FromBeads string
	// BeadsReader optionally overrides the read-only legacy baseline reader used
	// when diffing against the import baseline.
	BeadsReader BeadsReader
	// BDBin optionally overrides the legacy `bd` executable used to read
	// FromBeads (defaults to "bd").
	BDBin string
	// Now overrides the clock for manifest timestamps (defaults to time.Now).
	Now func() time.Time
}

// ExportedTask is one full-state JSONL record written to tasks.jsonl by ExportLegacy.
// Clearable fields are serialized unconditionally so empty strings, empty
// slices, and cleared timestamps are preserved verbatim.
type ExportedTask struct {
	ID                 string             `json:"id"`
	Title              string             `json:"title"`
	Description        string             `json:"description"`
	Design             string             `json:"design"`
	AcceptanceCriteria string             `json:"acceptance_criteria"`
	Status             string             `json:"status"`
	Priority           int                `json:"priority"`
	Type               string             `json:"issue_type"`
	Assignee           string             `json:"assignee"`
	Parent             string             `json:"parent"`
	Labels             []string           `json:"labels"`
	Dependencies       []store.Dependency `json:"dependencies"`
	DeferUntil         *time.Time         `json:"defer_until"`
	Pinned             bool               `json:"pinned"`
	CloseReason        string             `json:"close_reason,omitempty"`
	ClosedAt           *time.Time         `json:"closed_at,omitempty"`
	Incarnation        int                `json:"incarnation,omitempty"`
	CloseAdmissions    int                `json:"close_admissions,omitempty"`
	LastCloseEvalState string             `json:"last_close_eval_state,omitempty"`
	CreatedAt          time.Time          `json:"created_at"`
	UpdatedAt          time.Time          `json:"updated_at"`
}

// ExportedMemory is one JSONL record written to memories.jsonl by ExportLegacy.
// Active memories carry Deleted=false; keys present in the import baseline but
// absent in PostgreSQL are emitted as tombstones with Deleted=true.
type ExportedMemory struct {
	Key       string    `json:"key"`
	Value     string    `json:"value,omitempty"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
	Deleted   bool      `json:"deleted,omitempty"`
}

// ExportedClosedTask records one closed task's authority metadata in the
// fail-closed manifest section of manifest.json.
type ExportedClosedTask struct {
	ID                      string     `json:"id"`
	CloseReason             string     `json:"close_reason,omitempty"`
	ClosedAt                *time.Time `json:"closed_at,omitempty"`
	Incarnation             int        `json:"incarnation"`
	CloseAdmissions         int        `json:"close_admissions"`
	LastCloseEvalState      string     `json:"last_close_eval_state,omitempty"`
	CloseMode               string     `json:"close_mode,omitempty"`
	VerifierStatus          string     `json:"verifier_status,omitempty"`
	AlreadyClosedInBaseline bool       `json:"already_closed_in_baseline,omitempty"`
}

// ExportFileDigest records one generated file inside an export-legacy bundle.
type ExportFileDigest struct {
	Name   string `json:"name"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// ExportReport is the manifest and CLI output of ExportLegacy.
type ExportReport struct {
	OK                 bool                 `json:"ok"`
	OutDir             string               `json:"out_dir"`
	InstallationID     string               `json:"installation_id,omitempty"`
	HistoryLineage     string               `json:"history_lineage,omitempty"`
	SchemaEpoch        int64                `json:"schema_epoch,omitempty"`
	Since              *time.Time           `json:"since,omitempty"`
	SinceSource        string               `json:"since_source"` // "flag", "latest_import_run", "all"
	ExportedAt         time.Time            `json:"exported_at"`
	TaskCount          int                  `json:"task_count"`
	NoteCount          int                  `json:"note_count"`
	LabelCount         int                  `json:"label_count"`
	DepCount           int                  `json:"dep_count"`
	MemoryCount        int                  `json:"memory_count"`
	MemoryTombstones   []string             `json:"memory_tombstones,omitempty"`
	ClosedTasks        []string             `json:"closed_tasks,omitempty"`
	ClosedTaskManifest []ExportedClosedTask `json:"closed_task_manifest,omitempty"`
	Files              []ExportFileDigest   `json:"files"`
}

// DivergenceOptions configures a strictly read-only post-cutover divergence
// inspection comparing live PostgreSQL rows against the verified import baseline.
type DivergenceOptions struct {
	// FromBeads is the frozen legacy .beads directory path (optional when
	// BeadsReader is supplied or the verified import contained no tasks/memories).
	FromBeads string
	// FromState is the frozen legacy Quartermaster state directory path.
	FromState string
	// FromSnapshot permits comparing against an offline copy of the frozen
	// legacy snapshot whose file mtimes may differ from the original import
	// fingerprints while still requiring exact table-count and canonical
	// parity-hash equality against qm_core.store_import_runs.
	FromSnapshot bool
	// BeadsReader optionally overrides the default read-only legacy reader.
	BeadsReader BeadsReader
	// BDBin optionally overrides the legacy `bd` executable used for FromBeads.
	BDBin string
	// ScrubBeadsEnv strips ambient BEADS_* and BD_* environment variables when
	// invoking legacy `bd --readonly` (used when --from-beads is explicit).
	ScrubBeadsEnv bool
	// AllowDomains lists additional divergence domain names to treat as
	// allowlisted noise (reported separately from substantive divergence).
	// Unknown domain names fail closed with store.ErrInvalidInput.
	AllowDomains []string
	// NoDefaultAllowlist disables the built-in health/heartbeat noise allowlist
	// (source_health, ticker_heartbeat) so only AllowDomains are allowlisted.
	NoDefaultAllowlist bool
	// Now overrides the report evaluation clock (defaults to time.Now).
	Now func() time.Time
}

// ImportBaselineInfo summarizes the verified qm_core.store_import_runs record
// and the integrity checks proving the legacy source matches it.
type ImportBaselineInfo struct {
	ImportRunID            int64     `json:"import_run_id"`
	InstallationID         string    `json:"installation_id"`
	HistoryLineage         string    `json:"history_lineage"`
	ImportSchemaEpoch      int64     `json:"import_schema_epoch"`
	CurrentSchemaEpoch     int64     `json:"current_schema_epoch"`
	StartedAt              time.Time `json:"started_at"`
	CompletedAt            time.Time `json:"completed_at"`
	ExpectedBeadsDigest    string    `json:"expected_beads_digest"`
	ObservedBeadsDigest    string    `json:"observed_beads_digest"`
	BeadsFingerprintMatch  bool      `json:"beads_fingerprint_match"`
	ExpectedStateDigest    string    `json:"expected_state_digest"`
	ObservedStateDigest    string    `json:"observed_state_digest"`
	StateFingerprintMatch  bool      `json:"state_fingerprint_match"`
	BaselineParityVerified bool      `json:"baseline_parity_verified"`
}

// DomainDivergence reports row-level creates, updates, and deletes in one
// PostgreSQL domain relative to the verified import baseline.
type DomainDivergence struct {
	Domain       string   `json:"domain"`
	Table        string   `json:"table"`
	Allowlisted  bool     `json:"allowlisted,omitempty"`
	NoiseDefault bool     `json:"noise_default,omitempty"`
	Diverged     bool     `json:"diverged"`
	BaselineRows int      `json:"baseline_rows"`
	CurrentRows  int      `json:"current_rows"`
	CreatedCount int      `json:"created_count"`
	UpdatedCount int      `json:"updated_count"`
	DeletedCount int      `json:"deleted_count"`
	Created      []string `json:"created,omitempty"`
	Updated      []string `json:"updated,omitempty"`
	Deleted      []string `json:"deleted,omitempty"`
}

// DivergenceSummary rolls up domain and row change totals separately for
// substantive operational domains and allowlisted health/heartbeat noise domains.
type DivergenceSummary struct {
	TotalDomains             int      `json:"total_domains"`
	UnchangedDomains         int      `json:"unchanged_domains"`
	SubstantiveDivergedCount int      `json:"substantive_diverged_count"`
	AllowlistedDivergedCount int      `json:"allowlisted_diverged_count"`
	SubstantiveDivergedNames []string `json:"substantive_diverged_names,omitempty"`
	AllowlistedDivergedNames []string `json:"allowlisted_diverged_names,omitempty"`
	SubstantiveRowsCreated   int      `json:"substantive_rows_created"`
	SubstantiveRowsUpdated   int      `json:"substantive_rows_updated"`
	SubstantiveRowsDeleted   int      `json:"substantive_rows_deleted"`
	AllowlistedRowsCreated   int      `json:"allowlisted_rows_created"`
	AllowlistedRowsUpdated   int      `json:"allowlisted_rows_updated"`
	AllowlistedRowsDeleted   int      `json:"allowlisted_rows_deleted"`
}

// DivergenceReport is the machine-readable output of DetectDivergence.
type DivergenceReport struct {
	// OK is true when the verified import baseline matched and zero
	// non-allowlisted (substantive) domains diverged in PostgreSQL.
	OK                  bool               `json:"ok"`
	HasSubstantiveDrift bool               `json:"has_substantive_drift"`
	HasAllowlistedNoise bool               `json:"has_allowlisted_noise"`
	CheckedAt           time.Time          `json:"checked_at"`
	Role                string             `json:"role,omitempty"`
	Baseline            ImportBaselineInfo `json:"baseline"`
	Allowlist           []string           `json:"allowlist"`
	Summary             DivergenceSummary  `json:"summary"`
	// SubstantiveDomains contains every non-allowlisted domain with divergence.
	SubstantiveDomains []DomainDivergence `json:"substantive_domains,omitempty"`
	// AllowlistedDomains contains every allowlisted health/heartbeat noise domain
	// with divergence, reported separately from SubstantiveDomains.
	AllowlistedDomains []DomainDivergence `json:"allowlisted_domains,omitempty"`
	// Domains lists every inspected domain in deterministic order.
	Domains []DomainDivergence `json:"domains"`
}
