package store

import "time"

// Operational wire DTOs aligned with existing state-dir JSON/JSONL records so
// legacy and Postgres OpsStore implementations share identical JSON shapes.

// ---------------------------------------------------------------------------
// Ticker state, snapshots, PRs, orphan/blocker/wake state

type TickerIntervals struct {
	Tick   time.Duration `json:"tick"`
	GH     time.Duration `json:"gh"`
	Verify time.Duration `json:"verify"`
}

type TickerHeartbeat struct {
	LastTick  time.Time        `json:"last_tick"`
	Intervals *TickerIntervals `json:"intervals,omitempty"`
}

type CIRerunSnapshot struct {
	Key                 string    `json:"key,omitempty"`
	Reruns              int       `json:"reruns,omitempty"`
	LastFingerprint     string    `json:"last_fingerprint,omitempty"`
	LastRerunAt         time.Time `json:"last_rerun_at,omitempty"`
	PendingRerun        bool      `json:"pending_rerun,omitempty"`
	WaitingCompletion   bool      `json:"waiting_completion,omitempty"`
	SurfacedFingerprint string    `json:"surfaced_fingerprint,omitempty"`
}

type TickerSnapshot struct {
	Group               int               `json:"group"`
	AgentStatus         string            `json:"agent_status"`
	AgentSeq            int64             `json:"agent_seq"`
	ReadySince          time.Time         `json:"ready_since"`
	PRNumber            int               `json:"pr_number"`
	PRState             string            `json:"pr_state"`
	InboxPRKey          string            `json:"inbox_pr_key,omitempty"`
	Failing             []string          `json:"failing"`
	Reviews             int               `json:"reviews"`
	BotReviews          int               `json:"bot_reviews"`
	ReviewsSplit        bool              `json:"reviews_split"`
	Runs                map[string]string `json:"runs,omitempty"`
	Pending             []string          `json:"pending_prompts"`
	NeedsMe             bool              `json:"needs_me"`
	Unprompted          bool              `json:"unprompted,omitempty"`
	ReadyKey            string            `json:"ready_key,omitempty"`
	GreenKey            string            `json:"green_key,omitempty"`
	GreenTracked        bool              `json:"green_tracked,omitempty"`
	ReviewReadyKey      string            `json:"review_ready_key,omitempty"`
	ReviewReadyTracked  bool              `json:"review_ready_tracked,omitempty"`
	ReviewReadyAt       time.Time         `json:"review_ready_at,omitempty"`
	ReviewReadyReviews  int               `json:"review_ready_reviews,omitempty"`
	ReviewReadyReviewed bool              `json:"review_ready_reviewed,omitempty"`
	ReviewBumpKey       string            `json:"review_bump_key,omitempty"`
	Merged              []string          `json:"merged,omitempty"`
	MergedTracked       bool              `json:"merged_tracked,omitempty"`
	AutoMerge           string            `json:"auto_merge,omitempty"`
	UnsafeAutoKey       string            `json:"unsafe_auto_key,omitempty"`
	PromptHash          string            `json:"prompt_hash,omitempty"`
	PromptPending       string            `json:"prompt_pending,omitempty"`
	PromptSince         time.Time         `json:"prompt_since,omitempty"`
	PromptLastSeen      time.Time         `json:"prompt_last_seen,omitempty"`
	TurnID              string            `json:"turn_id,omitempty"`
	StallRetries        int               `json:"stall_retries,omitempty"`
	StallTurnID         string            `json:"stall_turn_id,omitempty"`
	StallNextAt         time.Time         `json:"stall_next_at,omitempty"`
	StallError          string            `json:"stall_error,omitempty"`
	StallEscalated      bool              `json:"stall_escalated,omitempty"`
	CIRerun             *CIRerunSnapshot  `json:"ci_rerun,omitempty"`
	Relaunch            bool              `json:"relaunch,omitempty"`
	Auto                int               `json:"auto,omitempty"`
	Asked               string            `json:"asked,omitempty"`
}

type CommitRef struct {
	OID string `json:"oid"`
}

type AutoMerge struct {
	Method string `json:"mergeMethod"`
}

type CheckSnapshot struct {
	Name         string `json:"name"`
	Context      string `json:"context"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	State        string `json:"state"`
	DetailsURL   string `json:"detailsUrl,omitempty"`
	TargetURL    string `json:"targetUrl,omitempty"`
	WorkflowName string `json:"workflowName,omitempty"`
	Description  string `json:"description,omitempty"`
	CompletedAt  string `json:"completedAt,omitempty"`
	StartedAt    string `json:"startedAt,omitempty"`
}

type ReviewAuthor struct {
	Login string `json:"login"`
}

type ReviewCommit struct {
	OID string `json:"oid"`
}

type ReviewSnapshot struct {
	Author      ReviewAuthor `json:"author"`
	State       string       `json:"state"`
	SubmittedAt time.Time    `json:"submittedAt"`
	Commit      ReviewCommit `json:"commit"`
	Bot         bool         `json:"bot,omitempty"`
	CanPush     bool         `json:"authorCanPushToRepository"`
}

type MergeGate struct {
	Head          string           `json:"head"`
	Viewer        string           `json:"viewer"`
	Author        string           `json:"author"`
	Reviews       []ReviewSnapshot `json:"reviews"`
	MoreReviews   bool             `json:"more_reviews,omitempty"`
	ReviewProblem string           `json:"review_problem,omitempty"`
	OpenThreads   int              `json:"open_threads"`
	MoreThreads   bool             `json:"more_threads,omitempty"`
	At            time.Time        `json:"at"`
}

type PRSnapshot struct {
	Number         int              `json:"number"`
	Title          string           `json:"title"`
	URL            string           `json:"url"`
	Head           string           `json:"headRefName"`
	State          string           `json:"state"`
	IsDraft        bool             `json:"isDraft"`
	ReviewDecision string           `json:"reviewDecision"`
	HeadSHA        string           `json:"headRefOid"`
	MergeCommit    *CommitRef       `json:"mergeCommit,omitempty"`
	MergeState     string           `json:"mergeStateStatus"`
	Mergeable      string           `json:"mergeable,omitempty"`
	Checks         []CheckSnapshot  `json:"statusCheckRollup"`
	Reviews        []ReviewSnapshot `json:"reviews"`
	MergedAt       time.Time        `json:"mergedAt"`
	AutoMerge      *AutoMerge       `json:"autoMergeRequest"`
	Gate           *MergeGate       `json:"gate,omitempty"`
	DetailsFresh   bool             `json:"details_fresh,omitempty"`
}

type OrphanMark struct {
	Key    string    `json:"key"`
	Action string    `json:"action"`
	At     time.Time `json:"at"`
	Error  string    `json:"error,omitempty"`
}

type BlockerMark struct {
	Action string    `json:"action"`
	At     time.Time `json:"at"`
	Detail string    `json:"detail,omitempty"`
}

type DeferredBlocker struct {
	Kind        string      `json:"kind"`
	Key         string      `json:"key"`
	BeadID      string      `json:"bead_id,omitempty"`
	BeadTitle   string      `json:"bead_title,omitempty"`
	UpstreamPRs []string    `json:"upstream_prs,omitempty"`
	PR          *PRSnapshot `json:"pr,omitempty"`
}

type TaskBlockerState struct {
	LiveDeps        []string               `json:"live_deps,omitempty"`
	OpenPRs         []string               `json:"open_prs,omitempty"`
	Cleared         map[string]BlockerMark `json:"cleared,omitempty"`
	HeldLocks       map[string]string      `json:"held_locks,omitempty"`
	DeferredCleared []DeferredBlocker      `json:"deferred_cleared,omitempty"`
}

type BlockerState struct {
	Initialized bool                        `json:"initialized,omitempty"`
	LiveBeads   []string                    `json:"live_beads,omitempty"`
	OpenPRs     []string                    `json:"open_prs,omitempty"`
	Beads       map[string]TaskBlockerState `json:"beads,omitempty"`
}

type DeskWakeState struct {
	LastNudge time.Time `json:"last_nudge"`
	Ready     time.Time `json:"ready"`
	Seq       int64     `json:"seq"`
}

type ExecOutage struct {
	Since        time.Time `json:"since"`
	DownSince    time.Time `json:"down_since,omitzero"`
	Up           time.Time `json:"up,omitzero"`
	Cause        string    `json:"cause"`
	Detail       string    `json:"detail,omitempty"`
	Relapses     int       `json:"relapses,omitempty"`
	Restarts     int       `json:"restarts,omitempty"`
	NextRestart  time.Time `json:"next_restart,omitzero"`
	RestartError string    `json:"restart_error,omitempty"`
	Notified     bool      `json:"notified,omitempty"`
	InboxFile    string    `json:"inbox_file,omitempty"`
	InboxAt      time.Time `json:"inbox_at,omitzero"`
	DeskFile     string    `json:"desk_file,omitempty"`
}

type ExecWakeState struct {
	LastNudge     time.Time   `json:"last_nudge"`
	Outage        *ExecOutage `json:"outage,omitempty"`
	UnverifiedAck string      `json:"unverified_ack,omitempty"`
}

type TickerState struct {
	Threads           map[string]TickerSnapshot `json:"threads"`
	LastTick          time.Time                 `json:"last_tick"`
	LastGH            time.Time                 `json:"last_gh"`
	LastGHAttempt     time.Time                 `json:"last_gh_attempt,omitempty"`
	LastLinear        time.Time                 `json:"last_linear,omitempty"`
	LastLinearAttempt time.Time                 `json:"last_linear_attempt,omitempty"`
	PRs               map[string]PRSnapshot     `json:"prs"`
	MergedPRs         map[string][]PRSnapshot   `json:"merged_prs,omitempty"`
	Runs              map[string][]ActionRun    `json:"runs"`
	RunBackoff        map[string]RunBackoff     `json:"run_backoff,omitempty"`
	Noted             map[string]PRSnapshot     `json:"noted_prs,omitempty"`
	LastNudge         time.Time                 `json:"last_nudge"`
	Login             string                    `json:"login"`
	CoordReady        time.Time                 `json:"coord_ready"`
	CoordSeq          int64                     `json:"coord_seq"`
	GHFailingFor      time.Time                 `json:"gh_failing_since"`
	GHFailingIn       []string                  `json:"gh_failing_in"`
	LastVerify        time.Time                 `json:"last_verify"`
	Verified          map[string]VerifyMark     `json:"verified,omitempty"`
	VerifyRepos       map[string]VerifyRepo     `json:"verify_repos,omitempty"`
	LastOrphanFinish  time.Time                 `json:"last_orphan_finish,omitempty"`
	Orphans           map[string]OrphanMark     `json:"orphans,omitempty"`
	Blockers          BlockerState              `json:"blockers,omitempty"`
	GHLeft            int                       `json:"gh_left"`
	GHLeftAt          time.Time                 `json:"gh_left_at"`
	Intervals         *TickerIntervals          `json:"intervals,omitempty"`
	Desk              *DeskWakeState            `json:"desk,omitempty"`
	Exec              *ExecWakeState            `json:"exec,omitempty"`
}

// ---------------------------------------------------------------------------
// Inbox & Desk events

type InboxCondition struct {
	Kind string `json:"kind"`
	Bead string `json:"bead,omitempty"`
	Key  string `json:"key,omitempty"`
}

type InboxEvent struct {
	Bead    string          `json:"bead"`
	Kind    string          `json:"kind"`
	Summary string          `json:"summary"`
	At      time.Time       `json:"at"`
	Clears  *InboxCondition `json:"clears,omitempty"`
}

type InboxItem struct {
	InboxEvent
	ID string `json:"-"` // filename in legacy inbox/ or row key in Postgres
}

const (
	DeskKindDecisionNeeded   = "decision_needed"
	DeskKindDelegationDone   = "delegation_done"
	DeskKindDelegationFailed = "delegation_failed"
)

type InboxQuestionOption struct {
	N     int    `json:"n"`
	Label string `json:"label"`
}

type DeskTapLink struct {
	Option  int       `json:"option,omitempty"`
	Label   string    `json:"label"`
	URL     string    `json:"url"`
	Expires time.Time `json:"expires"`
}

type DeskEventSource struct {
	File string    `json:"file"`
	Kind string    `json:"kind"`
	At   time.Time `json:"at"`
}

type DeskEvent struct {
	Kind           string                `json:"kind"`
	Bead           string                `json:"bead,omitempty"`
	Target         string                `json:"target,omitempty"`
	Class          *int                  `json:"class,omitempty"`
	Question       string                `json:"question,omitempty"`
	Options        []InboxQuestionOption `json:"options,omitempty"`
	Recommendation *int                  `json:"recommendation,omitempty"`
	ExpectHash     string                `json:"expect_hash,omitempty"`
	TapLinks       []DeskTapLink         `json:"tap_links,omitempty"`
	Reason         string                `json:"reason,omitempty"`
	Key            string                `json:"key,omitempty"`
	DelegationID   string                `json:"delegation_id,omitempty"`
	Beads          []string              `json:"beads,omitempty"`
	Evidence       []string              `json:"evidence,omitempty"`
	Summary        string                `json:"summary,omitempty"`
	Source         *DeskEventSource      `json:"source,omitempty"`
	At             time.Time             `json:"at"`
	Clears         *InboxCondition       `json:"clears,omitempty"`
}

type DeskEventItem struct {
	DeskEvent
	ID string `json:"-"`
}

type DeskCursor struct {
	Version int   `json:"version"`
	Last    int64 `json:"last_unix_nano"`
}

type DeskEscalations struct {
	Version int                  `json:"version"`
	Seen    map[string]time.Time `json:"seen"`
	Routed  map[string]string    `json:"routed"`
}

// ---------------------------------------------------------------------------
// Outbox & Outbox Ledger

const (
	OutboxKindBrief    = "brief"
	OutboxKindAutonomy = "autonomy"
	OutboxHostLocal    = "local"
)

type OutboxMessage struct {
	Host  string `json:"host"`
	Agent string `json:"agent"`
	Kind  string `json:"kind"` // brief or autonomy
	Body  string `json:"body"`
}

type OutboxEntry struct {
	ItemID             string    `json:"item_id"`
	LastReportedStatus string    `json:"last_reported_status"`
	FirstReportedAt    time.Time `json:"first_reported_at"`
	LastReportedAt     time.Time `json:"last_reported_at"`
	DayCount           int       `json:"day_count"`
	ContentHash        string    `json:"content_hash"`
}

type OutboxSurfaceState struct {
	Cursor    string                 `json:"cursor,omitempty"`
	UpdatedAt time.Time              `json:"updated_at,omitzero"`
	Entries   map[string]OutboxEntry `json:"entries"`
}

type OutboxLedger struct {
	Version  int                           `json:"version"`
	Channels map[string]OutboxSurfaceState `json:"channels"`
}

// ---------------------------------------------------------------------------
// Autonomy & Journal

type AutonomyLease struct {
	Level int       `json:"level"`
	Until time.Time `json:"until"`
	Prev  *int      `json:"prev,omitempty"`
}

type AutonomyBreaker struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

type AutonomyState struct {
	Level    *int                       `json:"level,omitempty"`
	Leases   map[string]AutonomyLease   `json:"leases,omitempty"`
	Breakers map[string]AutonomyBreaker `json:"breakers,omitempty"`
}

type JournalRecord struct {
	At              time.Time `json:"at"`
	Kind            string    `json:"kind"`
	Bead            string    `json:"bead,omitempty"`
	Class           int       `json:"class"`
	Action          string    `json:"action,omitempty"`
	Amount          string    `json:"amount,omitempty"`
	Pass            bool      `json:"pass,omitempty"`
	Text            string    `json:"text,omitempty"`
	VerifierContext string    `json:"verifier_context,omitempty"`
}

// ---------------------------------------------------------------------------
// Cards & Milestones

type CardRecommendation struct {
	Option    int    `json:"option"`
	Rationale string `json:"rationale,omitempty"`
}

type CardOption struct {
	Number      int    `json:"number"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Class       *int   `json:"class,omitempty"`
}

type CardIACEvidence struct {
	Tool    string `json:"tool,omitempty"`
	Target  string `json:"target,omitempty"`
	Create  int    `json:"create"`
	Update  int    `json:"update"`
	Replace int    `json:"replace"`
	Delete  int    `json:"delete"`
	Summary string `json:"summary,omitempty"`
	Excerpt string `json:"excerpt,omitempty"`
}

type CardLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type CardEvidence struct {
	PRURL        string           `json:"pr_url,omitempty"`
	PlanDigest   string           `json:"plan_digest,omitempty"`
	RunURLs      []string         `json:"run_urls,omitempty"`
	CostEstimate string           `json:"cost_estimate,omitempty"`
	IAC          *CardIACEvidence `json:"iac,omitempty"`
	Links        []CardLink       `json:"links,omitempty"`
}

type QuestionCard struct {
	PasskeyRevision string              `json:"passkey_revision,omitempty"`
	Version         int                 `json:"version"`
	Bead            string              `json:"bead"`
	CreatedAt       time.Time           `json:"created_at"`
	Hash            string              `json:"hash"`
	Question        string              `json:"question"`
	Details         string              `json:"details,omitempty"`
	Critical        bool                `json:"critical"`
	Class           int                 `json:"class"`
	ClassReason     string              `json:"class_reason,omitempty"`
	Recommendation  *CardRecommendation `json:"recommendation,omitempty"`
	Options         []CardOption        `json:"options"`
	Evidence        *CardEvidence       `json:"evidence,omitempty"`
}

type MilestoneEvidence struct {
	PRURL      string     `json:"pr_url,omitempty"`
	RunURL     string     `json:"run_url,omitempty"`
	SHA        string     `json:"sha,omitempty"`
	PlanDigest string     `json:"plan_digest,omitempty"`
	Links      []CardLink `json:"links,omitempty"`
}

type MilestoneRecord struct {
	Version  int                `json:"version"`
	At       time.Time          `json:"at"`
	Bead     string             `json:"bead"`
	Phase    string             `json:"phase"`
	Status   string             `json:"status"`
	Summary  string             `json:"summary"`
	Evidence *MilestoneEvidence `json:"evidence,omitempty"`
}

// ---------------------------------------------------------------------------
// Actors, Messages, Signals, Leases

type Attestation struct {
	Level        string   `json:"level"`
	Via          string   `json:"via,omitempty"`
	Device       string   `json:"device,omitempty"`
	Nonce        string   `json:"nonce,omitempty"`
	ShownRev     int      `json:"shown_rev,omitempty"`
	Layer        string   `json:"layer,omitempty"`
	TTY          *bool    `json:"tty,omitempty"`
	Harness      []string `json:"harness,omitempty"`
	Pane         string   `json:"pane,omitempty"`
	Relayed      bool     `json:"relayed"`
	Role         string   `json:"role,omitempty"`
	LevelChecked *int     `json:"level_checked,omitempty"`
	ClassChecked *int     `json:"class_checked,omitempty"`
	AutoNote     string   `json:"auto_note,omitempty"`
	Rule         string   `json:"rule,omitempty"`
}

type Actor struct {
	Kind        string      `json:"kind"`
	Name        string      `json:"name,omitempty"`
	Bead        string      `json:"bead,omitempty"`
	Claim       string      `json:"claim,omitempty"`
	Attestation Attestation `json:"attestation"`
}

type WorkerMessageTo struct {
	Bead string `json:"bead"`
}

type WorkerMessageAttempt struct {
	At        time.Time `json:"at"`
	Transport string    `json:"transport"`
}

type WorkerMessage struct {
	V               int                   `json:"v"`
	ID              string                `json:"id"`
	Key             string                `json:"key,omitempty"`
	To              WorkerMessageTo       `json:"to"`
	From            *Actor                `json:"from,omitempty"`
	Urgency         string                `json:"urgency"`
	NotAfter        *time.Time            `json:"not_after,omitempty"`
	FactsValidUntil *time.Time            `json:"facts_valid_until,omitempty"`
	Text            string                `json:"text"`
	State           string                `json:"state"`
	CreatedAt       time.Time             `json:"created_at,omitzero"`
	UpdatedAt       time.Time             `json:"updated_at,omitzero"`
	DeliveredAt     *time.Time            `json:"delivered_at,omitempty"`
	Transport       string                `json:"transport,omitempty"`
	Receipt         string                `json:"receipt,omitempty"`
	QueuedInAgent   bool                  `json:"queued_in_agent,omitempty"`
	Degraded        string                `json:"degraded,omitempty"`
	Reason          string                `json:"reason,omitempty"`
	CanceledBy      *Actor                `json:"canceled_by,omitempty"`
	Attempt         *WorkerMessageAttempt `json:"attempt,omitempty"`
}

type WorkerMessageEvent struct {
	At        time.Time `json:"at"`
	State     string    `json:"state"`
	Transport string    `json:"transport,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	By        string    `json:"by,omitempty"`
}

type SignalEvidence struct {
	Kind string `json:"kind"`
	URL  string `json:"url,omitempty"`
	SHA  string `json:"sha,omitempty"`
}

type SignalRecord struct {
	V         int              `json:"v"`
	ID        string           `json:"id"`
	Bead      string           `json:"bead"`
	Name      string           `json:"name"`
	Value     string           `json:"value"`
	Seq       int64            `json:"seq"`
	Source    string           `json:"source"`
	By        *Actor           `json:"by,omitempty"`
	Evidence  []SignalEvidence `json:"evidence,omitempty"`
	Note      string           `json:"note,omitempty"`
	ExpiresAt *time.Time       `json:"expires_at,omitempty"`
	At        time.Time        `json:"at"`
}

type LeaseHolder struct {
	Bead string `json:"bead"`
}

type ResourceLease struct {
	V                  int         `json:"v"`
	ID                 string      `json:"id"`
	Resource           string      `json:"resource"`
	Holder             LeaseHolder `json:"holder"`
	Purpose            string      `json:"purpose,omitempty"`
	Fencing            int64       `json:"fencing"`
	State              string      `json:"state"`
	TTLSeconds         int64       `json:"ttl_seconds,omitempty"`
	AcquiredAt         time.Time   `json:"acquired_at"`
	ExpiresAt          time.Time   `json:"expires_at"`
	RenewedAt          *time.Time  `json:"renewed_at,omitempty"`
	EndedAt            *time.Time  `json:"ended_at,omitempty"`
	EndReason          string      `json:"end_reason,omitempty"`
	By                 *Actor      `json:"by,omitempty"`
	HolderSeenAt       *time.Time  `json:"holder_seen_at,omitempty"`
	HolderMissingSince *time.Time  `json:"holder_missing_since,omitempty"`
}

type ResourceLeaseEvent struct {
	V         int        `json:"v"`
	At        time.Time  `json:"at"`
	Event     string     `json:"event"`
	Lease     string     `json:"lease"`
	Resource  string     `json:"resource"`
	Holder    string     `json:"holder"`
	Fencing   int64      `json:"fencing"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	By        *Actor     `json:"by,omitempty"`
}

// ---------------------------------------------------------------------------
// Watches, Timers, Schedules, Snoozes, Source Health

type GHReleaseWatchParams struct {
	Repo  string `json:"repo"`
	After string `json:"after,omitempty"`
	Match string `json:"match,omitempty"`
}

type GHPRWatchParams struct {
	Repo            string `json:"repo"`
	PR              int    `json:"pr"`
	Expect          string `json:"expect,omitempty"`
	HeadChangedFrom string `json:"head_changed_from,omitempty"`
}

type GHRunWatchParams struct {
	Repo   string `json:"repo"`
	RunID  int64  `json:"run_id"`
	Expect string `json:"expect"`
}

type HTTPWatchParams struct {
	URL            string `json:"url"`
	ExpectStatus   string `json:"expect_status"`
	ExpectJSON     string `json:"expect_json,omitempty"`
	ExpectContains string `json:"expect_contains,omitempty"`
}

type CmdWatchParams struct {
	Cmd          string   `json:"cmd"`
	Args         []string `json:"args,omitempty"`
	ExpectExit   int      `json:"expect_exit"`
	ExpectStdout string   `json:"expect_stdout,omitempty"`
	Timeout      string   `json:"timeout,omitempty"`
}

type SignalWatchParams struct {
	Bead     string   `json:"bead"`
	Name     string   `json:"name"`
	Values   []string `json:"values,omitempty"`
	AfterSeq int64    `json:"after_seq"`
}

type LeaseWatchParams struct {
	Resource string `json:"resource"`
}

type WatchParams struct {
	GHRelease *GHReleaseWatchParams `json:"gh_release,omitempty"`
	GHPR      *GHPRWatchParams      `json:"gh_pr,omitempty"`
	GHRun     *GHRunWatchParams     `json:"gh_run,omitempty"`
	HTTP      *HTTPWatchParams      `json:"http,omitempty"`
	Cmd       *CmdWatchParams       `json:"cmd,omitempty"`
	Signal    *SignalWatchParams    `json:"signal,omitempty"`
	Lease     *LeaseWatchParams     `json:"lease,omitempty"`
}

type Watch struct {
	ID                string      `json:"id"`
	Bead              string      `json:"bead"`
	Kind              string      `json:"kind"`
	Label             string      `json:"label"`
	Params            WatchParams `json:"params"`
	Every             string      `json:"every"`
	CreatedAt         time.Time   `json:"created_at"`
	ExpiresAt         *time.Time  `json:"expires_at,omitempty"`
	OnTrigger         string      `json:"on_trigger"`
	Status            string      `json:"status"`
	LastChecked       *time.Time  `json:"last_checked,omitempty"`
	NextCheck         time.Time   `json:"next_check"`
	LastError         string      `json:"last_error,omitempty"`
	ConsecutiveErrors int         `json:"consecutive_errors,omitempty"`
	TriggeredAt       *time.Time  `json:"triggered_at,omitempty"`
	Evidence          string      `json:"evidence,omitempty"`
}

type Timer struct {
	V          int        `json:"v"`
	ID         string     `json:"id"`
	Bead       string     `json:"bead"`
	DueAt      time.Time  `json:"due_at"`
	CreatedAt  time.Time  `json:"created_at"`
	CreatedBy  string     `json:"created_by"`
	Reason     string     `json:"reason"`
	Status     string     `json:"status"`
	FiredAt    *time.Time `json:"fired_at,omitempty"`
	CanceledAt *time.Time `json:"canceled_at,omitempty"`
}

type ScheduleStateEntry struct {
	Spec        string    `json:"spec,omitempty"`
	LastFiredAt time.Time `json:"last_fired_at,omitempty"`
	LastBeadID  string    `json:"last_bead_id,omitempty"`
	LastOutcome string    `json:"last_outcome,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	NextDueAt   time.Time `json:"next_due_at,omitempty"`
}

type ScheduleState struct {
	Version   int                           `json:"version"`
	Schedules map[string]ScheduleStateEntry `json:"schedules"`
}

type SnoozeEntry struct {
	Until       time.Time `json:"until"`
	CreatedAt   time.Time `json:"created_at"`
	BeadUpdated time.Time `json:"bead_updated,omitempty"`
	Asked       string    `json:"asked,omitempty"`
	Reason      string    `json:"reason,omitempty"`
}

type SnoozeState struct {
	Version int                    `json:"version"`
	Beads   map[string]SnoozeEntry `json:"beads"`
}

const (
	SourceStateHealthy  = "healthy"
	SourceStateDegraded = "degraded"
	SourceStateStale    = "stale"
)

type SourceHealth struct {
	Source              string     `json:"source"`
	State               string     `json:"state"`
	LastOKAt            *time.Time `json:"last_ok_at,omitempty"`
	LastErrorAt         *time.Time `json:"last_error_at,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	BookmarkFrozen      bool       `json:"bookmark_frozen"`
}

type SourceHealthState struct {
	Version int                     `json:"version"`
	Sources map[string]SourceHealth `json:"sources"`
}

// ---------------------------------------------------------------------------
// Plans, Workflows, Councils

type PlanAuthorityBinding struct {
	BeadIncarnation  int       `json:"bead_incarnation,omitempty"`
	ChildInstanceID  string    `json:"child_instance_id,omitempty"`
	ChildInstanceIDs []string  `json:"child_instance_ids,omitempty"`
	DecisionID       string    `json:"decision_id,omitempty"`
	DecisionRev      int       `json:"decision_rev,omitempty"`
	ReceiptID        string    `json:"receipt_id,omitempty"`
	TargetID         string    `json:"target_id,omitempty"`
	Attempt          int       `json:"attempt,omitempty"`
	SlotID           string    `json:"slot_id,omitempty"`
	SlotIDs          []string  `json:"slot_ids,omitempty"`
	IntentKey        string    `json:"intent_key,omitempty"`
	IntentKeys       []string  `json:"intent_keys,omitempty"`
	UseUntil         time.Time `json:"use_until,omitzero"`
	Standalone       bool      `json:"standalone,omitempty"`
	StandaloneProof  string    `json:"standalone_proof,omitempty"`
}

type PlanStep struct {
	Op     string            `json:"op"`
	Target string            `json:"target,omitempty"`
	Args   map[string]string `json:"args,omitempty"`
	Pre    map[string]string `json:"pre,omitempty"`
	Text   string            `json:"text,omitempty"`
	Class  int               `json:"class,omitempty"`
}

type ExecutionPlan struct {
	Bead      string                `json:"bead"`
	Actor     string                `json:"actor,omitempty"`
	Source    string                `json:"source,omitempty"`
	Authority *PlanAuthorityBinding `json:"authority,omitempty"`
	Steps     []PlanStep            `json:"steps"`
}

// Digest returns the lowercase SHA-256 hex digest of p's canonical JSON,
// matching root plan.go:Plan.digest().
func (p ExecutionPlan) Digest() (string, error) {
	return CanonicalSHA256(p)
}

type PlanEvent struct {
	At       time.Time `json:"at"`
	Kind     string    `json:"kind"`
	Class    int       `json:"class"`
	Level    int       `json:"level"`
	Pass     bool      `json:"pass,omitempty"`
	Why      string    `json:"why,omitempty"`
	By       string    `json:"by,omitempty"`
	Expires  time.Time `json:"expires,omitzero"`
	Step     int       `json:"step,omitempty"`
	Attempt  int       `json:"attempt,omitempty"`
	Result   string    `json:"result,omitempty"`
	Evidence string    `json:"evidence,omitempty"`
}

type WorkflowStep struct {
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`
	Class       int       `json:"class,omitempty"`
	Plan        *PlanStep `json:"plan,omitempty"`
	Preview     string    `json:"preview,omitempty"`
	Target      string    `json:"target,omitempty"`
	Expect      string    `json:"expect,omitempty"`
	Action      string    `json:"action,omitempty"`
	AlwaysAsk   bool      `json:"always_ask,omitempty"`
	Question    string    `json:"question,omitempty"`
	ClassReason string    `json:"class_reason,omitempty"`
	GateStep    string    `json:"gate_step,omitempty"`
	For         string    `json:"for,omitempty"`
	WaitKind    string    `json:"wait_kind,omitempty"`
	PRURL       string    `json:"pr_url,omitempty"`
	RunURL      string    `json:"run_url,omitempty"`
	HeadSHA     string    `json:"head_sha,omitempty"`
	Optional    bool      `json:"optional,omitempty"`
	Phase       string    `json:"phase,omitempty"`
	Status      string    `json:"status,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	VerifyKind  string    `json:"verify_kind,omitempty"`
}

type WorkflowSpec struct {
	Version  int               `json:"version"`
	ID       string            `json:"id,omitempty"`
	Bead     string            `json:"bead"`
	Template string            `json:"template,omitempty"`
	Vars     map[string]string `json:"vars,omitempty"`
	Created  time.Time         `json:"created_at,omitzero"`
	Digest   string            `json:"digest,omitempty"`
	Steps    []WorkflowStep    `json:"steps"`
}

// ComputeDigest hashes the immutable definition of s (excluding runtime ID,
// Created, and Digest), matching root workflow.go:WorkflowSpec.digest().
func (s WorkflowSpec) ComputeDigest() (string, error) {
	body := struct {
		Version  int               `json:"version"`
		Bead     string            `json:"bead"`
		Template string            `json:"template,omitempty"`
		Vars     map[string]string `json:"vars,omitempty"`
		Steps    []WorkflowStep    `json:"steps"`
	}{
		Version:  s.Version,
		Bead:     s.Bead,
		Template: s.Template,
		Vars:     s.Vars,
		Steps:    s.Steps,
	}
	return CanonicalSHA256(body)
}

type WorkflowEvent struct {
	At         time.Time `json:"at"`
	Kind       string    `json:"kind"`
	Step       int       `json:"step,omitempty"`
	StepName   string    `json:"step_name,omitempty"`
	Class      int       `json:"class,omitempty"`
	Level      int       `json:"level,omitempty"`
	By         string    `json:"by,omitempty"`
	Digest     string    `json:"digest,omitempty"`
	PlanDigest string    `json:"plan_digest,omitempty"`
	CardHash   string    `json:"card_hash,omitempty"`
	Expires    time.Time `json:"expires,omitzero"`
	Summary    string    `json:"summary,omitempty"`
	Evidence   string    `json:"evidence,omitempty"`
	Why        string    `json:"why,omitempty"`
}

type CouncilMemberRun struct {
	Role           string    `json:"role"`
	Label          string    `json:"label"`
	HelperBead     string    `json:"helper_bead,omitempty"`
	ArtifactPath   string    `json:"artifact_path,omitempty"`
	ChairInputPath string    `json:"chair_input_path,omitempty"`
	Status         string    `json:"status"`
	StartedAt      time.Time `json:"started_at,omitzero"`
	SubmittedAt    time.Time `json:"submitted_at,omitzero"`
	Error          string    `json:"error,omitempty"`
}

type CouncilChairRun struct {
	Role          string    `json:"role"`
	HelperBead    string    `json:"helper_bead,omitempty"`
	SynthesisPath string    `json:"synthesis_path,omitempty"`
	Status        string    `json:"status"`
	StartedAt     time.Time `json:"started_at,omitzero"`
	SubmittedAt   time.Time `json:"submitted_at,omitzero"`
	Error         string    `json:"error,omitempty"`
}

type CouncilState struct {
	Version             int                `json:"version"`
	Bead                string             `json:"bead"`
	Panel               string             `json:"panel,omitempty"`
	Phase               string             `json:"phase"`
	Anonymize           bool               `json:"anonymize"`
	AutoCleanup         bool               `json:"auto_cleanup"`
	MinQuorum           int                `json:"min_quorum"`
	TimeoutMinutes      int                `json:"timeout_minutes"`
	StartedAt           time.Time          `json:"started_at"`
	Deadline            time.Time          `json:"deadline"`
	ChairStartedAt      time.Time          `json:"chair_started_at,omitzero"`
	CompletedAt         time.Time          `json:"completed_at,omitzero"`
	UpdatedAt           time.Time          `json:"updated_at"`
	StartedBy           string             `json:"started_by,omitempty"`
	FailureReason       string             `json:"failure_reason,omitempty"`
	TargetNoted         bool               `json:"target_noted,omitempty"`
	DoneEventEmitted    bool               `json:"done_event_emitted,omitempty"`
	Members             []CouncilMemberRun `json:"members,omitempty"`
	Chair               CouncilChairRun    `json:"chair"`
	PendingResolveBeads []string           `json:"pending_resolve_beads,omitempty"`
}

// ---------------------------------------------------------------------------
// Notify, Desktop, Inbox Runner, Digest, Layer 2 Decisions

// NotifyEnvelope is the sanitized wire payload for outbound notifications and
// notify.* protocol events.
type NotifyEnvelope struct {
	Version  int               `json:"version"`
	Event    string            `json:"event"`
	At       string            `json:"at"`
	Title    string            `json:"title"`
	Body     string            `json:"body"`
	InboxURL string            `json:"inbox_url,omitempty"`
	Items    []NotifyItem      `json:"items,omitempty"`
	Runner   *NotifyRunnerInfo `json:"runner,omitempty"`
}

// NotifyItem summarizes one sanitized ticker milestone or blocker item inside
// a NotifyEnvelope.
type NotifyItem struct {
	Bead    string `json:"bead,omitempty"`
	Reason  string `json:"reason"`
	Summary string `json:"summary,omitempty"`
	PR      string `json:"pr,omitempty"`
	Class   *int   `json:"class,omitempty"`
}

type NotifyRunnerInfo struct {
	ExitStatus string   `json:"exit_status"`
	Acked      int      `json:"acked"`
	Eligible   int      `json:"eligible"`
	Kinds      []string `json:"kinds,omitempty"`
	DurationMs int64    `json:"duration_ms"`
}

type NotifyPendingItem struct {
	Key     string    `json:"key"`
	Bead    string    `json:"bead,omitempty"`
	Reason  string    `json:"reason"`
	Summary string    `json:"summary,omitempty"`
	PR      string    `json:"pr,omitempty"`
	Class   *int      `json:"class,omitempty"`
	At      time.Time `json:"at"`
}

type NotifyPendingRunner struct {
	Title  string           `json:"title"`
	Body   string           `json:"body"`
	Runner NotifyRunnerInfo `json:"runner"`
	At     time.Time        `json:"at"`
}

type NotifySinkState struct {
	LastAttemptAt time.Time             `json:"last_attempt_at,omitempty"`
	LastSuccessAt time.Time             `json:"last_success_at,omitempty"`
	LastState     string                `json:"last_state,omitempty"`
	LastError     string                `json:"last_error,omitempty"`
	TotalSent     int                   `json:"total_sent"`
	TotalFailed   int                   `json:"total_failed"`
	PendingItems  []NotifyPendingItem   `json:"pending_items,omitempty"`
	PendingRunner []NotifyPendingRunner `json:"pending_runner,omitempty"`
}

type NotifyEpisode struct {
	Bead       string    `json:"bead,omitempty"`
	Reason     string    `json:"reason"`
	PromptHash string    `json:"prompt_hash,omitempty"`
	Detected   time.Time `json:"detected"`
	Active     bool      `json:"active"`
	Ended      time.Time `json:"ended,omitempty"`
}

type NotifyStatusFile struct {
	Version  int                        `json:"version"`
	Sinks    map[string]NotifySinkState `json:"sinks"`
	Episodes map[string]NotifyEpisode   `json:"episodes,omitempty"`
}

type DesktopReceipt struct {
	Bead       string    `json:"bead,omitempty"`
	Reason     string    `json:"reason"`
	PromptHash string    `json:"prompt_hash,omitempty"`
	Summary    string    `json:"summary,omitempty"`
	Detected   time.Time `json:"detected"`
	Active     bool      `json:"active"`
	Ended      time.Time `json:"ended,omitempty"`
	State      string    `json:"state"`
	Attempts   int       `json:"attempts"`
	LastTry    time.Time `json:"last_attempt,omitempty"`
	NextTry    time.Time `json:"next_attempt,omitempty"`
	Result     string    `json:"result,omitempty"`
}

type DesktopJournal struct {
	Version int                       `json:"version"`
	LastTry time.Time                 `json:"last_attempt,omitempty"`
	Items   map[string]DesktopReceipt `json:"items"`
}

type InboxRunnerAttempt struct {
	Count     int       `json:"count"`
	LastAt    time.Time `json:"last_at"`
	LastKind  string    `json:"last_kind,omitempty"`
	LastBead  string    `json:"last_bead,omitempty"`
	LastError string    `json:"last_error,omitempty"`
}

type InboxRunnerState struct {
	Version        int                           `json:"version"`
	LastRunAt      time.Time                     `json:"last_run_at,omitempty"`
	LastFinishedAt time.Time                     `json:"last_finished_at,omitempty"`
	LastExitStatus string                        `json:"last_exit_status,omitempty"`
	LastExitCode   *int                          `json:"last_exit_code,omitempty"`
	LastDurationMs int64                         `json:"last_duration_ms,omitempty"`
	LastFiles      []string                      `json:"last_files,omitempty"`
	LastAcked      int                           `json:"last_acked"`
	LastError      string                        `json:"last_error,omitempty"`
	LastOutput     string                        `json:"last_output,omitempty"`
	LastCheckAt    time.Time                     `json:"last_check_at,omitempty"`
	LastSkipReason string                        `json:"last_skip_reason,omitempty"`
	Attempts       map[string]InboxRunnerAttempt `json:"attempts"`
	CoordPane      string                        `json:"coord_pane,omitempty"`
	CoordSeq       int64                         `json:"coord_seq,omitempty"`
	CoordIdleSince time.Time                     `json:"coord_idle_since,omitempty"`
}

type DigestPR struct {
	Number         int       `json:"number"`
	URL            string    `json:"url"`
	State          string    `json:"state"`
	IsDraft        bool      `json:"isDraft,omitempty"`
	ReviewDecision string    `json:"reviewDecision,omitempty"`
	HeadSHA        string    `json:"headRefOid,omitempty"`
	MergeState     string    `json:"mergeStateStatus,omitempty"`
	Mergeable      string    `json:"mergeable,omitempty"`
	MergedAt       time.Time `json:"mergedAt,omitzero"`
	Checks         string    `json:"checks,omitempty"`
}

type DigestState struct {
	At                time.Time           `json:"at"`
	Beads             map[string]int      `json:"beads"`
	PRs               map[string]DigestPR `json:"prs"`
	Auto              map[string]int      `json:"auto,omitempty"`
	PreSurfaceCleared map[string]bool     `json:"presurface_cleared,omitempty"`
}

type Layer2Dialog struct {
	Method  string   `json:"method"`
	Title   string   `json:"title"`
	Message string   `json:"message,omitempty"`
	Options []string `json:"options,omitempty"`
}

type Layer2Answer struct {
	Choice    int       `json:"choice,omitempty"`
	Label     string    `json:"label,omitempty"`
	Text      string    `json:"text,omitempty"`
	By        string    `json:"by"`
	Via       string    `json:"via,omitempty"`
	At        time.Time `json:"at"`
	Expires   time.Time `json:"expires"`
	Announced time.Time `json:"announced,omitzero"`
	Used      time.Time `json:"used,omitzero"`
}

type Layer2Decision struct {
	Hash         string        `json:"hash"`
	Dialog       Layer2Dialog  `json:"dialog"`
	RaisedAt     time.Time     `json:"raised_at"`
	LastRaisedAt time.Time     `json:"last_raised_at"`
	Raised       int           `json:"raised"`
	Answer       *Layer2Answer `json:"answer,omitempty"`
}
