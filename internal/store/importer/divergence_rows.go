package importer

import "time"

// Canonical row projections shared between baseline builders (from importPlan)
// and PostgreSQL loaders so every domain hashes the exact same field shape.

type divTaskRow struct {
	ID                    string     `json:"id"`
	Title                 string     `json:"title"`
	Description           string     `json:"description"`
	Design                string     `json:"design"`
	AcceptanceCriteria    string     `json:"acceptance_criteria"`
	Status                string     `json:"status"`
	Priority              int        `json:"priority"`
	IssueType             string     `json:"issue_type"`
	BeadKind              string     `json:"bead_kind"`
	Assignee              string     `json:"assignee"`
	ParentID              string     `json:"parent_id"`
	Incarnation           int        `json:"incarnation"`
	WaitGen               int64      `json:"wait_gen"`
	CriteriaRev           int        `json:"criteria_rev"`
	CriteriaDigest        string     `json:"criteria_digest"`
	DeliverableDigest     string     `json:"deliverable_digest"`
	EvidenceBundleDigest  string     `json:"evidence_bundle_digest"`
	VerifierContextDigest string     `json:"verifier_context_digest"`
	DeferUntil            *time.Time `json:"defer_until,omitempty"`
	Pinned                bool       `json:"pinned"`
	Ephemeral             bool       `json:"ephemeral"`
	IsTemplate            bool       `json:"is_template"`
	CloseAdmissions       int        `json:"close_admissions"`
	ExemptAdmissions      int        `json:"exempt_admissions"`
	LastCloseEvalState    string     `json:"last_close_eval_state"`
	CloseReason           string     `json:"close_reason"`
	ClosedAt              *time.Time `json:"closed_at,omitempty"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

type divTaskNoteRow struct {
	TaskID    string    `json:"task_id"`
	Seq       int       `json:"seq"`
	Actor     string    `json:"actor"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

type divTaskLabelRow struct {
	TaskID    string    `json:"task_id"`
	Label     string    `json:"label"`
	CreatedAt time.Time `json:"created_at"`
}

type divTaskDepRow struct {
	TaskID            string    `json:"task_id"`
	DependsOnTaskID   string    `json:"depends_on_task_id"`
	DependsOnExternal string    `json:"depends_on_external"`
	DepType           string    `json:"dep_type"`
	CreatedAt         time.Time `json:"created_at"`
}

type divMemoryRow struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	UpdatedBy string    `json:"updated_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type divEventRow struct {
	Seq        int64     `json:"seq"`
	EventID    string    `json:"event_id"`
	Lineage    string    `json:"lineage"`
	EpochValid bool      `json:"epoch_valid"`
	Kind       string    `json:"kind"`
	Audience   string    `json:"audience"`
	Audiences  []string  `json:"audiences"`
	TaskID     string    `json:"task_id"`
	RunID      string    `json:"run_id"`
	Actor      string    `json:"actor"`
	Payload    any       `json:"payload"`
	CreatedAt  time.Time `json:"created_at"`
}

type divEventMetaRow struct {
	Lineage         string `json:"lineage"`
	EpochValid      bool   `json:"epoch_valid"`
	FloorSeq        int64  `json:"floor_seq"`
	NotifyCount     int64  `json:"notify_count"`
	NotifySyncedSeq int64  `json:"notify_synced_seq"`
}

type divDelegationRow struct {
	ID         string     `json:"id"`
	ClientKey  string     `json:"client_key"`
	Goal       string     `json:"goal"`
	TaskID     string     `json:"task_id"`
	CreatedBy  string     `json:"created_by"`
	State      string     `json:"state"`
	Terminal   bool       `json:"terminal"`
	Canceled   bool       `json:"canceled"`
	Notified   bool       `json:"notified"`
	Summary    string     `json:"summary"`
	Beads      []string   `json:"beads"`
	ErrorText  string     `json:"error_text"`
	Result     any        `json:"result,omitempty"`
	Deadline   *time.Time `json:"deadline,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type divDelegationEventRow struct {
	DelegationID string    `json:"delegation_id"`
	At           time.Time `json:"at"`
	State        string    `json:"state"`
	Canceled     bool      `json:"canceled"`
	Notified     bool      `json:"notified"`
	Amended      bool      `json:"amended"`
	Summary      string    `json:"summary"`
	Beads        []string  `json:"beads"`
	ErrorText    string    `json:"error_text"`
	ByActor      string    `json:"by_actor"`
	Result       any       `json:"result,omitempty"`
}

type divJobRow struct {
	ID         string     `json:"id"`
	ClientKey  string     `json:"client_key"`
	Verb       string     `json:"verb"`
	Target     string     `json:"target"`
	TaskID     string     `json:"task_id"`
	Request    any        `json:"request"`
	State      string     `json:"state"`
	Terminal   bool       `json:"terminal"`
	Canceled   bool       `json:"canceled"`
	Attempts   int        `json:"attempts"`
	Result     any        `json:"result,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

type divJobEventRow struct {
	JobID     string    `json:"job_id"`
	Kind      string    `json:"kind"`
	Payload   any       `json:"payload"`
	CreatedAt time.Time `json:"created_at"`
}

type divJobClaimRow struct {
	ClaimDigest string    `json:"claim_digest"`
	Kind        string    `json:"kind"`
	Hash        string    `json:"hash"`
	JobID       string    `json:"job_id"`
	TaskID      string    `json:"task_id"`
	ClaimedAt   time.Time `json:"claimed_at"`
}

type divTaskHoldRow struct {
	TaskID    string    `json:"task_id"`
	JobID     string    `json:"job_id"`
	Reason    string    `json:"reason"`
	ByActor   string    `json:"by_actor"`
	CreatedAt time.Time `json:"created_at"`
}

type divIdemKeyRow struct {
	Family        string     `json:"family"`
	ClientKey     string     `json:"client_key"`
	Version       int        `json:"version"`
	RequestDigest string     `json:"request_digest"`
	ObjectID      string     `json:"object_id"`
	State         string     `json:"state"`
	Result        any        `json:"result,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	DoneAt        *time.Time `json:"done_at,omitempty"`
}

type divOutboxMsgRow struct {
	Host        string     `json:"host"`
	AgentName   string     `json:"agent_name"`
	Kind        string     `json:"kind"`
	Body        string     `json:"body"`
	Delivered   bool       `json:"delivered"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
}

type divOutboxCursorRow struct {
	Channel   string    `json:"channel"`
	Cursor    string    `json:"cursor"`
	UpdatedAt time.Time `json:"updated_at"`
}

type divOutboxLedgerRow struct {
	Channel            string    `json:"channel"`
	ItemID             string    `json:"item_id"`
	LastReportedStatus string    `json:"last_reported_status"`
	FirstReportedAt    time.Time `json:"first_reported_at"`
	LastReportedAt     time.Time `json:"last_reported_at"`
	DayCount           int       `json:"day_count"`
	ContentHash        string    `json:"content_hash"`
}

type divReviewLoopRow struct {
	TaskID              string     `json:"task_id"`
	ReviewerTaskID      string     `json:"reviewer_task_id"`
	ReviewerRole        string     `json:"reviewer_role"`
	ReviewerSpawned     bool       `json:"reviewer_spawned"`
	SpawnedReviewers    []string   `json:"spawned_reviewers"`
	PendingResolveTasks []string   `json:"pending_resolve_tasks"`
	MaxRounds           int        `json:"max_rounds"`
	State               string     `json:"state"`
	CurrentRound        int        `json:"current_round"`
	LastHeadSHA         string     `json:"last_head_sha"`
	PassedHeadSHA       string     `json:"passed_head_sha"`
	NotifiedHeadSHA     string     `json:"notified_head_sha"`
	SkippedHeadSHA      string     `json:"skipped_head_sha"`
	SkippedGate         string     `json:"skipped_gate"`
	EscalatedAt         *time.Time `json:"escalated_at,omitempty"`
	EscalatedWhy        string     `json:"escalated_why"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

type divReviewRoundRow struct {
	TaskID               string     `json:"task_id"`
	Round                int        `json:"round"`
	HeadSHA              string     `json:"head_sha"`
	PRURL                string     `json:"pr_url"`
	ReviewerTaskID       string     `json:"reviewer_task_id"`
	ReviewerRole         string     `json:"reviewer_role"`
	MatchedSecurityPaths []string   `json:"matched_security_paths"`
	RequestedAt          time.Time  `json:"requested_at"`
	RequestedBy          string     `json:"requested_by"`
	Verdict              string     `json:"verdict"`
	Summary              string     `json:"summary"`
	Findings             any        `json:"findings"`
	LaterItems           []string   `json:"later_items"`
	VerdictAt            *time.Time `json:"verdict_at,omitempty"`
	VerdictBy            string     `json:"verdict_by"`
	RoutedAt             *time.Time `json:"routed_at,omitempty"`
	RouteResult          string     `json:"route_result"`
}

type divVerifyMarkRow struct {
	TaskID          string    `json:"task_id"`
	TaskUpdatedAt   time.Time `json:"task_updated_at"`
	LinearUpdated   string    `json:"linear_updated"`
	PRsFingerprint  string    `json:"prs_fingerprint"`
	MainHeadSHA     string    `json:"main_head_sha"`
	DescriptionSnap string    `json:"description_snap"`
	Inputs          any       `json:"inputs"`
	Evidence        any       `json:"evidence"`
	Line            string    `json:"line"`
	Acted           string    `json:"acted"`
	Rejected        []string  `json:"rejected"`
	RejectedCount   int       `json:"rejected_count"`
	FullAt          time.Time `json:"full_at"`
	CheckedAt       time.Time `json:"checked_at"`
}

type divVerifyRepoRow struct {
	RepoSlug   string    `json:"repo_slug"`
	HeadSHA    string    `json:"head_sha"`
	SearchedAt time.Time `json:"searched_at"`
}

type divDistillProposalRow struct {
	ID               string     `json:"id"`
	Kind             string     `json:"kind"`
	Status           string     `json:"status"`
	Class            int        `json:"class"`
	Signal           string     `json:"signal"`
	NormalizedKey    string     `json:"normalized_key"`
	Summary          string     `json:"summary"`
	Occurrences      int        `json:"occurrences"`
	FirstSeen        time.Time  `json:"first_seen"`
	LastSeen         time.Time  `json:"last_seen"`
	SourceTasks      []string   `json:"source_tasks"`
	Evidence         []string   `json:"evidence"`
	SeenFingerprints []string   `json:"seen_fingerprints"`
	Action           any        `json:"action"`
	ApprovedAt       *time.Time `json:"approved_at,omitempty"`
	ApprovedBy       string     `json:"approved_by"`
	ApprovedVia      string     `json:"approved_via"`
	AppliedAt        *time.Time `json:"applied_at,omitempty"`
	AppliedResult    string     `json:"applied_result"`
	DismissedAt      *time.Time `json:"dismissed_at,omitempty"`
	DismissedBy      string     `json:"dismissed_by"`
	DismissedVia     string     `json:"dismissed_via"`
	DismissReason    string     `json:"dismiss_reason"`
}

type divDistillScanRow struct {
	LastScanAt *time.Time `json:"last_scan_at,omitempty"`
}

type divFrictionRow struct {
	At          time.Time `json:"at"`
	Category    string    `json:"category"`
	Summary     string    `json:"summary"`
	Detail      string    `json:"detail"`
	Tool        string    `json:"tool"`
	TaskID      string    `json:"task_id"`
	Role        string    `json:"role"`
	Source      string    `json:"source"`
	Fingerprint string    `json:"fingerprint"`
}

type divInboxRow struct {
	ID        string    `json:"id"`
	TaskID    string    `json:"task_id"`
	Kind      string    `json:"kind"`
	Summary   string    `json:"summary"`
	Clears    any       `json:"clears,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Archived  bool      `json:"archived"`
}

type divDeskEventRow struct {
	ID           string    `json:"id"`
	Kind         string    `json:"kind"`
	TaskID       string    `json:"task_id"`
	DelegationID string    `json:"delegation_id"`
	Payload      any       `json:"payload"`
	CreatedAt    time.Time `json:"created_at"`
	Archived     bool      `json:"archived"`
}

type divDeskEscalationsRow struct {
	Version int `json:"version"`
	Seen    any `json:"seen"`
	Routed  any `json:"routed"`
}

type divDeskCursorRow struct {
	Version      int   `json:"version"`
	LastUnixNano int64 `json:"last_unix_nano"`
}

type divTickerHeartbeatRow struct {
	LastTick  *time.Time `json:"last_tick,omitempty"`
	Intervals any        `json:"intervals,omitempty"`
}

type divAutonomyConfigRow struct {
	Saved   bool `json:"saved"`
	Level   *int `json:"level,omitempty"`
	Stopped bool `json:"stopped"`
}

type divAutonomyLeaseRow struct {
	Scope     string    `json:"scope"`
	Level     int       `json:"level"`
	UntilAt   time.Time `json:"until_at"`
	PrevLevel *int      `json:"prev_level,omitempty"`
}

type divAutonomyBreakerRow struct {
	Scope  string    `json:"scope"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

type divJournalRow struct {
	At              time.Time `json:"at"`
	Kind            string    `json:"kind"`
	TaskID          string    `json:"task_id"`
	Class           int       `json:"class"`
	Action          string    `json:"action"`
	Amount          string    `json:"amount"`
	Pass            bool      `json:"pass"`
	Text            string    `json:"text"`
	VerifierContext string    `json:"verifier_context"`
}

type divQuestionCardRow struct {
	TaskID      string    `json:"task_id"`
	Version     int       `json:"version"`
	Hash        string    `json:"hash"`
	Question    string    `json:"question"`
	Details     string    `json:"details"`
	Critical    bool      `json:"critical"`
	Class       int       `json:"class"`
	ClassReason string    `json:"class_reason"`
	Card        any       `json:"card"`
	CreatedAt   time.Time `json:"created_at"`
}

type divMilestoneRow struct {
	TaskID   string    `json:"task_id"`
	Version  int       `json:"version"`
	Phase    string    `json:"phase"`
	Status   string    `json:"status"`
	Summary  string    `json:"summary"`
	Evidence any       `json:"evidence,omitempty"`
	At       time.Time `json:"at"`
}

type divWorkerMsgRow struct {
	ID          string     `json:"id"`
	ClientKey   string     `json:"client_key"`
	ToTaskID    string     `json:"to_task_id"`
	Urgency     string     `json:"urgency"`
	State       string     `json:"state"`
	Message     any        `json:"message"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
}

type divWorkerMsgEventRow struct {
	MessageID string    `json:"message_id"`
	At        time.Time `json:"at"`
	State     string    `json:"state"`
	Transport string    `json:"transport"`
	Reason    string    `json:"reason"`
	ByActor   string    `json:"by_actor"`
}

type divSignalRow struct {
	SignalID  string     `json:"signal_id"`
	TaskID    string     `json:"task_id"`
	Name      string     `json:"name"`
	Seq       int64      `json:"seq"`
	Value     string     `json:"value"`
	Source    string     `json:"source"`
	By        any        `json:"by,omitempty"`
	Evidence  any        `json:"evidence"`
	Note      string     `json:"note"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

type divLeaseRow struct {
	Resource     string     `json:"resource"`
	LeaseID      string     `json:"lease_id"`
	HolderTaskID string     `json:"holder_task_id"`
	Fencing      int64      `json:"fencing"`
	State        string     `json:"state"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	Lease        any        `json:"lease,omitempty"`
}

type divLeaseEventRow struct {
	Resource     string    `json:"resource"`
	At           time.Time `json:"at"`
	Event        string    `json:"event"`
	LeaseID      string    `json:"lease_id"`
	HolderTaskID string    `json:"holder_task_id"`
	Fencing      int64     `json:"fencing"`
	Payload      any       `json:"payload"`
}

type divWatchRow struct {
	ID          string    `json:"id"`
	TaskID      string    `json:"task_id"`
	Kind        string    `json:"kind"`
	Status      string    `json:"status"`
	Config      any       `json:"config"`
	NextCheckAt time.Time `json:"next_check_at"`
	CreatedAt   time.Time `json:"created_at"`
}

type divTimerRow struct {
	ID         string     `json:"id"`
	TaskID     string     `json:"task_id"`
	DueAt      time.Time  `json:"due_at"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	FiredAt    *time.Time `json:"fired_at,omitempty"`
	CanceledAt *time.Time `json:"canceled_at,omitempty"`
}

type divScheduleRow struct {
	Name        string     `json:"name"`
	LastEvalAt  *time.Time `json:"last_eval_at,omitempty"`
	LastOutcome string     `json:"last_outcome"`
	LastTaskID  string     `json:"last_task_id"`
	State       any        `json:"state"`
}

type divSnoozeRow struct {
	TaskID        string     `json:"task_id"`
	UntilAt       time.Time  `json:"until_at"`
	CreatedAt     time.Time  `json:"created_at"`
	TaskUpdatedAt *time.Time `json:"task_updated_at,omitempty"`
	AskedHash     string     `json:"asked_hash"`
	Reason        string     `json:"reason"`
}

type divSourceHealthRow struct {
	Source              string     `json:"source"`
	State               string     `json:"state"`
	LastOKAt            *time.Time `json:"last_ok_at,omitempty"`
	LastErrorAt         *time.Time `json:"last_error_at,omitempty"`
	LastError           string     `json:"last_error"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	BookmarkFrozen      bool       `json:"bookmark_frozen"`
}

type divPlanRow struct {
	Digest string `json:"digest"`
	TaskID string `json:"task_id"`
	Actor  string `json:"actor"`
	Source string `json:"source"`
	Plan   any    `json:"plan"`
}

type divPlanEventRow struct {
	Digest  string    `json:"digest"`
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`
	Payload any       `json:"payload"`
}

type divWorkflowRow struct {
	ID        string    `json:"id"`
	TaskID    string    `json:"task_id"`
	Digest    string    `json:"digest"`
	Spec      any       `json:"spec"`
	CreatedAt time.Time `json:"created_at"`
}

type divWorkflowEventRow struct {
	WorkflowID string    `json:"workflow_id"`
	At         time.Time `json:"at"`
	Kind       string    `json:"kind"`
	Payload    any       `json:"payload"`
}

type divCouncilRow struct {
	ID        string    `json:"id"`
	TaskID    string    `json:"task_id"`
	Panel     string    `json:"panel"`
	Phase     string    `json:"phase"`
	State     any       `json:"state"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type divCouncilMemberRow struct {
	CouncilID    string `json:"council_id"`
	Role         string `json:"role"`
	Label        string `json:"label"`
	HelperTaskID string `json:"helper_task_id"`
	Status       string `json:"status"`
	Member       any    `json:"member"`
}

type divTapNonceRow struct {
	Nonce      string    `json:"nonce"`
	ExpiresAt  time.Time `json:"expires_at"`
	ConsumedAt time.Time `json:"consumed_at"`
}

type divVersionJSONRow struct {
	Version int `json:"version"`
	Doc     any `json:"doc"`
}

type divDigestStateRow struct {
	At  *time.Time `json:"at,omitempty"`
	Doc any        `json:"doc"`
}

type divLayer2Row struct {
	Hash         string    `json:"hash"`
	Dialog       any       `json:"dialog"`
	Answer       any       `json:"answer,omitempty"`
	RaisedCount  int       `json:"raised_count"`
	RaisedAt     time.Time `json:"raised_at"`
	LastRaisedAt time.Time `json:"last_raised_at"`
}

type divRestoreBarrierRow struct {
	ID                  string     `json:"id"`
	State               string     `json:"state"`
	Reason              string     `json:"reason"`
	Detail              string     `json:"detail"`
	ObservedIncarnation any        `json:"observed_incarnation"`
	CapStamp            string     `json:"cap_stamp"`
	OriginalConnLimit   int        `json:"original_conn_limit"`
	BoundIncarnation    any        `json:"bound_incarnation,omitempty"`
	FrontierSHA256      string     `json:"frontier_sha256"`
	VerifyReport        any        `json:"verify_report,omitempty"`
	ReleaseReport       any        `json:"release_report,omitempty"`
	OpenedAt            time.Time  `json:"opened_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
	ReleasedAt          *time.Time `json:"released_at,omitempty"`
}

type divTapNonceWindowRow struct {
	BarrierID   string     `json:"barrier_id"`
	WindowStart time.Time  `json:"window_start"`
	WindowEnd   *time.Time `json:"window_end,omitempty"`
	TokenTTL    string     `json:"token_ttl"`
	CreatedAt   time.Time  `json:"created_at"`
}

// WaitAuthority row shapes (qm_auth.*)

type divAuthInstallRow struct {
	InstallationID            string     `json:"installation_id"`
	HistoryLineage            string     `json:"history_lineage"`
	Epoch                     int64      `json:"epoch"`
	Mode                      string     `json:"mode"`
	MinVersion                int        `json:"min_version"`
	FenceTerm                 int64      `json:"fence_term"`
	CommitPos                 int64      `json:"commit_pos"`
	BarrierState              string     `json:"barrier_state"`
	UncertaintyCode           string     `json:"uncertainty_code"`
	UncertaintyReason         string     `json:"uncertainty_reason"`
	ContinuityProved          bool       `json:"continuity_proved"`
	WitnessFenceTermFloor     int64      `json:"witness_fence_term_floor"`
	WitnessTimeHighWaterFloor *time.Time `json:"witness_time_high_water_floor,omitempty"`
	LastTimeHighWater         time.Time  `json:"last_time_high_water"`
	StateRoot                 string     `json:"state_root"`
}

type divAuthCommitRow struct {
	InstallationID string    `json:"installation_id"`
	CommitPos      int64     `json:"commit_pos"`
	FenceTerm      int64     `json:"fence_term"`
	PrevStateRoot  string    `json:"prev_state_root"`
	NewStateRoot   string    `json:"new_state_root"`
	Operation      string    `json:"operation"`
	CommittedAt    time.Time `json:"committed_at"`
}

type divAuthTaskRow struct {
	TaskID               string   `json:"task_id"`
	WriteStamp           string   `json:"write_stamp"`
	RecipientIncarnation int      `json:"recipient_incarnation"`
	RequestedCriteria    any      `json:"requested_criteria"`
	NotedPRs             []string `json:"noted_prs"`
	Holds                any      `json:"holds"`
	ActiveDecisionID     string   `json:"active_decision_id"`
	ConsecutiveFails     int      `json:"consecutive_fails"`
	MaxVerifierRounds    int      `json:"max_verifier_rounds"`
	VerifierFailures     any      `json:"verifier_failures"`
	LatestVerifierPass   any      `json:"latest_verifier_pass,omitempty"`
}

type divAuthDecisionRow struct {
	DecisionID            string     `json:"decision_id"`
	Rev                   int        `json:"rev"`
	TaskID                string     `json:"task_id"`
	TaskIncarnation       int        `json:"task_incarnation"`
	TargetRef             string     `json:"target_ref"`
	TargetAttempt         int        `json:"target_attempt"`
	TargetCancelGen       int64      `json:"target_cancel_gen"`
	AuthDigest            string     `json:"auth_digest"`
	CanonicalTermsHex     string     `json:"canonical_terms_hex"`
	Terms                 any        `json:"terms,omitempty"`
	State                 string     `json:"state"`
	ExpiresAt             *time.Time `json:"expires_at,omitempty"`
	UseTTLSeconds         *int64     `json:"use_ttl_seconds,omitempty"`
	AbsoluteUseUntilCap   *time.Time `json:"absolute_use_until_cap,omitempty"`
	OwnerActor            string     `json:"owner_actor"`
	RecipientID           string     `json:"recipient_id"`
	AllowedTextMode       string     `json:"allowed_text_mode"`
	HumanOnly             bool       `json:"human_only"`
	Critical              bool       `json:"critical"`
	Class                 int        `json:"class"`
	ReceiptID             string     `json:"receipt_id"`
	SupersededByDecision  string     `json:"superseded_by_decision"`
	SupersededByRev       int        `json:"superseded_by_rev"`
	DispositionHoldReason string     `json:"disposition_hold_reason"`
	OwnedByTargetID       string     `json:"owned_by_target_id"`
	CreatedAt             time.Time  `json:"created_at"`
}

type divAuthReceiptRow struct {
	ReceiptID            string     `json:"receipt_id"`
	InstallationID       string     `json:"installation_id"`
	HistoryLineage       string     `json:"history_lineage"`
	Epoch                int64      `json:"epoch"`
	DecisionID           string     `json:"decision_id"`
	Rev                  int        `json:"rev"`
	TaskID               string     `json:"task_id"`
	TaskIncarnation      int        `json:"task_incarnation"`
	TargetRef            string     `json:"target_ref"`
	AuthDigest           string     `json:"auth_digest"`
	Disposition          string     `json:"disposition"`
	ChoiceTag            string     `json:"choice_tag"`
	OptionID             *string    `json:"option_id,omitempty"`
	OptionOrTextDigest   *string    `json:"option_or_text_digest,omitempty"`
	CommentPresent       bool       `json:"comment_present"`
	CommentText          *string    `json:"comment_text,omitempty"`
	CommentDigest        *string    `json:"comment_digest,omitempty"`
	SuccessorTermsDigest *string    `json:"successor_terms_digest,omitempty"`
	ReasonText           *string    `json:"reason_text,omitempty"`
	ReasonDigest         *string    `json:"reason_digest,omitempty"`
	Chooser              any        `json:"chooser"`
	AuthMode             string     `json:"auth_mode"`
	AcceptedAt           time.Time  `json:"accepted_at"`
	UseUntil             *time.Time `json:"use_until,omitempty"`
	CommitPos            int64      `json:"commit_pos"`
}

type divAuthTargetRow struct {
	TargetID             string     `json:"target_id"`
	RunID                string     `json:"run_id"`
	RunKind              string     `json:"run_kind"`
	Verb                 string     `json:"verb"`
	TaskID               string     `json:"task_id"`
	TaskIncarnation      int        `json:"task_incarnation"`
	Attempt              int        `json:"attempt"`
	CancelGen            int64      `json:"cancel_gen"`
	State                string     `json:"state"`
	Terminal             bool       `json:"terminal"`
	Canceled             bool       `json:"canceled"`
	ParentRunID          string     `json:"parent_run_id"`
	RootRunID            string     `json:"root_run_id"`
	Depth                int        `json:"depth"`
	Slot                 string     `json:"slot"`
	TriggerDecisionID    string     `json:"trigger_decision_id"`
	TriggerReceiptID     string     `json:"trigger_receipt_id"`
	TriggerSlotID        string     `json:"trigger_slot_id"`
	HeadSHA              string     `json:"head_sha"`
	HeadDrifted          bool       `json:"head_drifted"`
	EffectManifestDigest string     `json:"effect_manifest_digest"`
	CheckedPreviewDigest string     `json:"checked_preview_digest"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
	FinishedAt           *time.Time `json:"finished_at,omitempty"`
}

type divAuthEffectSlotRow struct {
	TargetID        string    `json:"target_id"`
	SlotID          string    `json:"slot_id"`
	ChildInstanceID string    `json:"child_instance_id"`
	TaskID          string    `json:"task_id"`
	TaskIncarnation int       `json:"task_incarnation"`
	Attempt         int       `json:"attempt"`
	DecisionID      string    `json:"decision_id"`
	DecisionRev     int       `json:"decision_rev"`
	ReceiptID       string    `json:"receipt_id"`
	Kind            string    `json:"kind"`
	Target          string    `json:"target"`
	HeadSHA         string    `json:"head_sha"`
	UseUntil        time.Time `json:"use_until"`
	UseGen          int64     `json:"use_gen"`
	State           string    `json:"state"`
	Provenance      string    `json:"provenance"`
	IntentKey       string    `json:"intent_key"`
	Evidence        *string   `json:"evidence,omitempty"`
	FenceTerm       int64     `json:"fence_term"`
	SinkFenceable   bool      `json:"sink_fenceable"`
	Invalidated     bool      `json:"invalidated"`
	InvalidReason   string    `json:"invalid_reason"`
}

type divAuthUsedChildRow struct {
	ChildInstanceID string `json:"child_instance_id"`
	SlotKey         string `json:"slot_key"`
}

type divAuthObligationRow struct {
	ObligationID          string     `json:"obligation_id"`
	Version               int        `json:"version"`
	TaskID                string     `json:"task_id"`
	TaskIncarnation       int        `json:"task_incarnation"`
	Kind                  string     `json:"kind"`
	State                 string     `json:"state"`
	Issuer                string     `json:"issuer"`
	TargetRef             string     `json:"target_ref"`
	CommandDigest         string     `json:"command_digest"`
	EvidenceRequirement   string     `json:"evidence_requirement"`
	CreatedAt             time.Time  `json:"created_at"`
	CreatedCommitPos      int64      `json:"created_commit_pos"`
	ResolvedAt            *time.Time `json:"resolved_at,omitempty"`
	HumanReportedAt       *time.Time `json:"human_reported_at,omitempty"`
	ReportedOutcomeDigest string     `json:"reported_outcome_digest"`
	Reporter              any        `json:"reporter,omitempty"`
}

type divAuthChallengeRow struct {
	ChallengeID          string     `json:"challenge_id"`
	Scope                string     `json:"scope"`
	Nonce                string     `json:"nonce"`
	ChannelMechanism     string     `json:"channel_mechanism"`
	OperatorChannelID    string     `json:"operator_channel_id"`
	IssuedAt             time.Time  `json:"issued_at"`
	ExpiresAt            time.Time  `json:"expires_at"`
	InstallationID       string     `json:"installation_id"`
	HistoryLineage       string     `json:"history_lineage"`
	TaskID               string     `json:"task_id"`
	TaskIncarnation      int        `json:"task_incarnation"`
	Bindings             any        `json:"bindings"`
	ExpectedSuccessorHex string     `json:"expected_successor_hex"`
	Spent                bool       `json:"spent"`
	SpentAt              *time.Time `json:"spent_at,omitempty"`
	SpentByReceiptID     string     `json:"spent_by_receipt_id"`
	SpentByAttestationID string     `json:"spent_by_attestation_id"`
}

type divAuthSubmissionRow struct {
	SubmissionID    string    `json:"submission_id"`
	TaskID          string    `json:"task_id"`
	DecisionID      string    `json:"decision_id"`
	DecisionRev     int       `json:"decision_rev"`
	TargetID        string    `json:"target_id"`
	PrincipalID     string    `json:"principal_id"`
	IdempotencyHash string    `json:"idempotency_hash"`
	State           string    `json:"state"`
	ReceiptID       string    `json:"receipt_id"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type divAuthDeliveryRow struct {
	DeliveryID           string     `json:"delivery_id"`
	TaskID               string     `json:"task_id"`
	DecisionID           string     `json:"decision_id"`
	ReceiptID            string     `json:"receipt_id"`
	TargetID             string     `json:"target_id"`
	RecipientID          string     `json:"recipient_id"`
	State                string     `json:"state"`
	NotAfter             *time.Time `json:"not_after,omitempty"`
	AckedAt              *time.Time `json:"acked_at,omitempty"`
	ReconciliationMarker string     `json:"reconciliation_marker"`
}

type divAuthCancelRow struct {
	CancelID        string    `json:"cancel_id"`
	TargetKind      string    `json:"target_kind"`
	TargetID        string    `json:"target_id"`
	TaskID          string    `json:"task_id"`
	Incarnation     int       `json:"incarnation"`
	ExpectedStamp   string    `json:"expected_stamp"`
	PrincipalID     string    `json:"principal_id"`
	Reason          string    `json:"reason"`
	IdempotencyHash string    `json:"idempotency_hash"`
	Disposition     string    `json:"disposition"`
	CreatedAt       time.Time `json:"created_at"`
}

type divAuthIdemRow struct {
	KeyHash        string     `json:"key_hash"`
	Lineage        string     `json:"lineage"`
	PrincipalID    string     `json:"principal_id"`
	Family         string     `json:"family"`
	ClientKey      string     `json:"client_key"`
	RequestDigest  string     `json:"request_digest"`
	State          string     `json:"state"`
	RunID          string     `json:"run_id"`
	RunKind        string     `json:"run_kind"`
	Response       any        `json:"response,omitempty"`
	TombstoneState string     `json:"tombstone_state"`
	CreatedAt      time.Time  `json:"created_at"`
	DoneAt         *time.Time `json:"done_at,omitempty"`
}

type divAuthCloseProofRow struct {
	TaskID               string `json:"task_id"`
	TaskIncarnation      int    `json:"task_incarnation"`
	CloseMode            string `json:"close_mode"`
	EvalState            string `json:"eval_state"`
	CommitPos            int64  `json:"commit_pos"`
	FenceTerm            int64  `json:"fence_term"`
	CriteriaRev          int    `json:"criteria_rev"`
	CriteriaDigest       string `json:"criteria_digest"`
	VerifierStatus       string `json:"verifier_status"`
	HelperArtifactSHA256 string `json:"helper_artifact_sha256"`
	Proof                any    `json:"proof"`
}

type divAuthVerdictRow struct {
	VerdictID             string    `json:"verdict_id"`
	TaskID                string    `json:"task_id"`
	TaskIncarnation       int       `json:"task_incarnation"`
	Round                 int       `json:"round"`
	Outcome               string    `json:"outcome"`
	Backend               string    `json:"backend"`
	EvidenceBundleDigest  string    `json:"evidence_bundle_digest"`
	VerifierContextDigest string    `json:"verifier_context_digest"`
	Verdict               any       `json:"verdict"`
	EvaluatedAt           time.Time `json:"evaluated_at"`
	FreshnessUntil        time.Time `json:"freshness_until"`
}

type divAuthAuditRow struct {
	CommitPos  int64     `json:"commit_pos"`
	Operation  string    `json:"operation"`
	Actor      string    `json:"actor"`
	ObjectID   string    `json:"object_id"`
	Outcome    string    `json:"outcome"`
	Reason     string    `json:"reason"`
	RecordedAt time.Time `json:"recorded_at"`
}

type divAuthOutboxRow struct {
	OutboxID  string     `json:"outbox_id"`
	Sink      string     `json:"sink"`
	ObjectID  string     `json:"object_id"`
	Payload   string     `json:"payload"`
	Acked     bool       `json:"acked"`
	AckedAt   *time.Time `json:"acked_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}
