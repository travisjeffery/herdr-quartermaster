// Code generated for GitHub issue 434, step B1. DO NOT EDIT by hand
// beyond adding or removing a type: every type here writes its renamed
// JSON keys under both names and reads either (see internal/compatjson).

package main

import "github.com/travisjeffery/herdr-quartermaster/internal/compatjson"

func (v AutoresearchManifest) MarshalJSON() ([]byte, error) {
	type plain AutoresearchManifest
	return compatjson.Marshal(plain(v))
}

func (v *AutoresearchManifest) UnmarshalJSON(data []byte) error {
	type plain AutoresearchManifest
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v BlockerState) MarshalJSON() ([]byte, error) {
	type plain BlockerState
	return compatjson.Marshal(plain(v))
}

func (v *BlockerState) UnmarshalJSON(data []byte) error {
	type plain BlockerState
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v BudgetClock) MarshalJSON() ([]byte, error) {
	type plain BudgetClock
	return compatjson.Marshal(plain(v))
}

func (v *BudgetClock) UnmarshalJSON(data []byte) error {
	type plain BudgetClock
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v CoordinatorHandoff) MarshalJSON() ([]byte, error) {
	type plain CoordinatorHandoff
	return compatjson.Marshal(plain(v))
}

func (v *CoordinatorHandoff) UnmarshalJSON(data []byte) error {
	type plain CoordinatorHandoff
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v CoordinatorHandoffResult) MarshalJSON() ([]byte, error) {
	type plain CoordinatorHandoffResult
	return compatjson.Marshal(plain(v))
}

func (v *CoordinatorHandoffResult) UnmarshalJSON(data []byte) error {
	type plain CoordinatorHandoffResult
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v DeferredBlocker) MarshalJSON() ([]byte, error) {
	type plain DeferredBlocker
	return compatjson.Marshal(plain(v))
}

func (v *DeferredBlocker) UnmarshalJSON(data []byte) error {
	type plain DeferredBlocker
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v Delegation) MarshalJSON() ([]byte, error) {
	type plain Delegation
	return compatjson.Marshal(plain(v))
}

func (v *Delegation) UnmarshalJSON(data []byte) error {
	type plain Delegation
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v DelegationEvent) MarshalJSON() ([]byte, error) {
	type plain DelegationEvent
	return compatjson.Marshal(plain(v))
}

func (v *DelegationEvent) UnmarshalJSON(data []byte) error {
	type plain DelegationEvent
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v DelegationSpec) MarshalJSON() ([]byte, error) {
	type plain DelegationSpec
	return compatjson.Marshal(plain(v))
}

func (v *DelegationSpec) UnmarshalJSON(data []byte) error {
	type plain DelegationSpec
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v DelegationWaitClock) MarshalJSON() ([]byte, error) {
	type plain DelegationWaitClock
	return compatjson.Marshal(plain(v))
}

func (v *DelegationWaitClock) UnmarshalJSON(data []byte) error {
	type plain DelegationWaitClock
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v DeskEvent) MarshalJSON() ([]byte, error) {
	type plain DeskEvent
	return compatjson.Marshal(plain(v))
}

func (v *DeskEvent) UnmarshalJSON(data []byte) error {
	type plain DeskEvent
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v Event) MarshalJSON() ([]byte, error) {
	type plain Event
	return compatjson.Marshal(plain(v))
}

func (v *Event) UnmarshalJSON(data []byte) error {
	type plain Event
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v FrictionRecord) MarshalJSON() ([]byte, error) {
	type plain FrictionRecord
	return compatjson.Marshal(plain(v))
}

func (v *FrictionRecord) UnmarshalJSON(data []byte) error {
	type plain FrictionRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v HandoffInboxItem) MarshalJSON() ([]byte, error) {
	type plain HandoffInboxItem
	return compatjson.Marshal(plain(v))
}

func (v *HandoffInboxItem) UnmarshalJSON(data []byte) error {
	type plain HandoffInboxItem
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v HandoffNeedsMe) MarshalJSON() ([]byte, error) {
	type plain HandoffNeedsMe
	return compatjson.Marshal(plain(v))
}

func (v *HandoffNeedsMe) UnmarshalJSON(data []byte) error {
	type plain HandoffNeedsMe
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v HandoffPR) MarshalJSON() ([]byte, error) {
	type plain HandoffPR
	return compatjson.Marshal(plain(v))
}

func (v *HandoffPR) UnmarshalJSON(data []byte) error {
	type plain HandoffPR
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v HandoffSchedule) MarshalJSON() ([]byte, error) {
	type plain HandoffSchedule
	return compatjson.Marshal(plain(v))
}

func (v *HandoffSchedule) UnmarshalJSON(data []byte) error {
	type plain HandoffSchedule
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v HandoffWorker) MarshalJSON() ([]byte, error) {
	type plain HandoffWorker
	return compatjson.Marshal(plain(v))
}

func (v *HandoffWorker) UnmarshalJSON(data []byte) error {
	type plain HandoffWorker
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v HandoffWorktree) MarshalJSON() ([]byte, error) {
	type plain HandoffWorktree
	return compatjson.Marshal(plain(v))
}

func (v *HandoffWorktree) UnmarshalJSON(data []byte) error {
	type plain HandoffWorktree
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v InboxCondition) MarshalJSON() ([]byte, error) {
	type plain InboxCondition
	return compatjson.Marshal(plain(v))
}

func (v *InboxCondition) UnmarshalJSON(data []byte) error {
	type plain InboxCondition
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v InboxQuestion) MarshalJSON() ([]byte, error) {
	type plain InboxQuestion
	return compatjson.Marshal(plain(v))
}

func (v *InboxQuestion) UnmarshalJSON(data []byte) error {
	type plain InboxQuestion
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v JobView) MarshalJSON() ([]byte, error) {
	type plain JobView
	return compatjson.Marshal(plain(v))
}

func (v *JobView) UnmarshalJSON(data []byte) error {
	type plain JobView
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v MilestoneRecord) MarshalJSON() ([]byte, error) {
	type plain MilestoneRecord
	return compatjson.Marshal(plain(v))
}

func (v *MilestoneRecord) UnmarshalJSON(data []byte) error {
	type plain MilestoneRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v NotifyItem) MarshalJSON() ([]byte, error) {
	type plain NotifyItem
	return compatjson.Marshal(plain(v))
}

func (v *NotifyItem) UnmarshalJSON(data []byte) error {
	type plain NotifyItem
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v PreSurfaceNote) MarshalJSON() ([]byte, error) {
	type plain PreSurfaceNote
	return compatjson.Marshal(plain(v))
}

func (v *PreSurfaceNote) UnmarshalJSON(data []byte) error {
	type plain PreSurfaceNote
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v PreSurfaceResolution) MarshalJSON() ([]byte, error) {
	type plain PreSurfaceResolution
	return compatjson.Marshal(plain(v))
}

func (v *PreSurfaceResolution) UnmarshalJSON(data []byte) error {
	type plain PreSurfaceResolution
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v QMStatus) MarshalJSON() ([]byte, error) {
	type plain QMStatus
	return compatjson.Marshal(plain(v))
}

func (v *QMStatus) UnmarshalJSON(data []byte) error {
	type plain QMStatus
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v QuestionCard) MarshalJSON() ([]byte, error) {
	type plain QuestionCard
	return compatjson.Marshal(plain(v))
}

func (v *QuestionCard) UnmarshalJSON(data []byte) error {
	type plain QuestionCard
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v ResourceLockConflict) MarshalJSON() ([]byte, error) {
	type plain ResourceLockConflict
	return compatjson.Marshal(plain(v))
}

func (v *ResourceLockConflict) UnmarshalJSON(data []byte) error {
	type plain ResourceLockConflict
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v ReviewLoopState) MarshalJSON() ([]byte, error) {
	type plain ReviewLoopState
	return compatjson.Marshal(plain(v))
}

func (v *ReviewLoopState) UnmarshalJSON(data []byte) error {
	type plain ReviewLoopState
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v ReviewRequestResult) MarshalJSON() ([]byte, error) {
	type plain ReviewRequestResult
	return compatjson.Marshal(plain(v))
}

func (v *ReviewRequestResult) UnmarshalJSON(data []byte) error {
	type plain ReviewRequestResult
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v ReviewRound) MarshalJSON() ([]byte, error) {
	type plain ReviewRound
	return compatjson.Marshal(plain(v))
}

func (v *ReviewRound) UnmarshalJSON(data []byte) error {
	type plain ReviewRound
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v RolloutChainResult) MarshalJSON() ([]byte, error) {
	type plain RolloutChainResult
	return compatjson.Marshal(plain(v))
}

func (v *RolloutChainResult) UnmarshalJSON(data []byte) error {
	type plain RolloutChainResult
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v ScheduleRunResult) MarshalJSON() ([]byte, error) {
	type plain ScheduleRunResult
	return compatjson.Marshal(plain(v))
}

func (v *ScheduleRunResult) UnmarshalJSON(data []byte) error {
	type plain ScheduleRunResult
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v ScheduleStateEntry) MarshalJSON() ([]byte, error) {
	type plain ScheduleStateEntry
	return compatjson.Marshal(plain(v))
}

func (v *ScheduleStateEntry) UnmarshalJSON(data []byte) error {
	type plain ScheduleStateEntry
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v ScheduleSummary) MarshalJSON() ([]byte, error) {
	type plain ScheduleSummary
	return compatjson.Marshal(plain(v))
}

func (v *ScheduleSummary) UnmarshalJSON(data []byte) error {
	type plain ScheduleSummary
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v ShiftHandoff) MarshalJSON() ([]byte, error) {
	type plain ShiftHandoff
	return compatjson.Marshal(plain(v))
}

func (v *ShiftHandoff) UnmarshalJSON(data []byte) error {
	type plain ShiftHandoff
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v ShiftReviewSummary) MarshalJSON() ([]byte, error) {
	type plain ShiftReviewSummary
	return compatjson.Marshal(plain(v))
}

func (v *ShiftReviewSummary) UnmarshalJSON(data []byte) error {
	type plain ShiftReviewSummary
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v SignalWatchParams) MarshalJSON() ([]byte, error) {
	type plain SignalWatchParams
	return compatjson.Marshal(plain(v))
}

func (v *SignalWatchParams) UnmarshalJSON(data []byte) error {
	type plain SignalWatchParams
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v SnoozeEntry) MarshalJSON() ([]byte, error) {
	type plain SnoozeEntry
	return compatjson.Marshal(plain(v))
}

func (v *SnoozeEntry) UnmarshalJSON(data []byte) error {
	type plain SnoozeEntry
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v SnoozeState) MarshalJSON() ([]byte, error) {
	type plain SnoozeState
	return compatjson.Marshal(plain(v))
}

func (v *SnoozeState) UnmarshalJSON(data []byte) error {
	type plain SnoozeState
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v TapV1DecisionEnvelope) MarshalJSON() ([]byte, error) {
	type plain TapV1DecisionEnvelope
	return compatjson.Marshal(plain(v))
}

func (v *TapV1DecisionEnvelope) UnmarshalJSON(data []byte) error {
	type plain TapV1DecisionEnvelope
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v TapV1EventSubject) MarshalJSON() ([]byte, error) {
	type plain TapV1EventSubject
	return compatjson.Marshal(plain(v))
}

func (v *TapV1EventSubject) UnmarshalJSON(data []byte) error {
	type plain TapV1EventSubject
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v TapV1Obligation) MarshalJSON() ([]byte, error) {
	type plain TapV1Obligation
	return compatjson.Marshal(plain(v))
}

func (v *TapV1Obligation) UnmarshalJSON(data []byte) error {
	type plain TapV1Obligation
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v TapV1Signal) MarshalJSON() ([]byte, error) {
	type plain TapV1Signal
	return compatjson.Marshal(plain(v))
}

func (v *TapV1Signal) UnmarshalJSON(data []byte) error {
	type plain TapV1Signal
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v Thread) MarshalJSON() ([]byte, error) {
	type plain Thread
	return compatjson.Marshal(plain(v))
}

func (v *Thread) UnmarshalJSON(data []byte) error {
	type plain Thread
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v Timer) MarshalJSON() ([]byte, error) {
	type plain Timer
	return compatjson.Marshal(plain(v))
}

func (v *Timer) UnmarshalJSON(data []byte) error {
	type plain Timer
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v Watch) MarshalJSON() ([]byte, error) {
	type plain Watch
	return compatjson.Marshal(plain(v))
}

func (v *Watch) UnmarshalJSON(data []byte) error {
	type plain Watch
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v WorkCloseProof) MarshalJSON() ([]byte, error) {
	type plain WorkCloseProof
	return compatjson.Marshal(plain(v))
}

func (v *WorkCloseProof) UnmarshalJSON(data []byte) error {
	type plain WorkCloseProof
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v WorkEffectEvidence) MarshalJSON() ([]byte, error) {
	type plain WorkEffectEvidence
	return compatjson.Marshal(plain(v))
}

func (v *WorkEffectEvidence) UnmarshalJSON(data []byte) error {
	type plain WorkEffectEvidence
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v WorkResultEnvelope) MarshalJSON() ([]byte, error) {
	type plain WorkResultEnvelope
	return compatjson.Marshal(plain(v))
}

func (v *WorkResultEnvelope) UnmarshalJSON(data []byte) error {
	type plain WorkResultEnvelope
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v WorkRunEnvelope) MarshalJSON() ([]byte, error) {
	type plain WorkRunEnvelope
	return compatjson.Marshal(plain(v))
}

func (v *WorkRunEnvelope) UnmarshalJSON(data []byte) error {
	type plain WorkRunEnvelope
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v boardData) MarshalJSON() ([]byte, error) {
	type plain boardData
	return compatjson.Marshal(plain(v))
}

func (v *boardData) UnmarshalJSON(data []byte) error {
	type plain boardData
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v cardView) MarshalJSON() ([]byte, error) {
	type plain cardView
	return compatjson.Marshal(plain(v))
}

func (v *cardView) UnmarshalJSON(data []byte) error {
	type plain cardView
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v contextInboxItem) MarshalJSON() ([]byte, error) {
	type plain contextInboxItem
	return compatjson.Marshal(plain(v))
}

func (v *contextInboxItem) UnmarshalJSON(data []byte) error {
	type plain contextInboxItem
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v coordinatorExecRequest) MarshalJSON() ([]byte, error) {
	type plain coordinatorExecRequest
	return compatjson.Marshal(plain(v))
}

func (v *coordinatorExecRequest) UnmarshalJSON(data []byte) error {
	type plain coordinatorExecRequest
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v delegationCheck) MarshalJSON() ([]byte, error) {
	type plain delegationCheck
	return compatjson.Marshal(plain(v))
}

func (v *delegationCheck) UnmarshalJSON(data []byte) error {
	type plain delegationCheck
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v deskAutonomyResponse) MarshalJSON() ([]byte, error) {
	type plain deskAutonomyResponse
	return compatjson.Marshal(plain(v))
}

func (v *deskAutonomyResponse) UnmarshalJSON(data []byte) error {
	type plain deskAutonomyResponse
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v deskCloseResponse) MarshalJSON() ([]byte, error) {
	type plain deskCloseResponse
	return compatjson.Marshal(plain(v))
}

func (v *deskCloseResponse) UnmarshalJSON(data []byte) error {
	type plain deskCloseResponse
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v deskDecisionView) MarshalJSON() ([]byte, error) {
	type plain deskDecisionView
	return compatjson.Marshal(plain(v))
}

func (v *deskDecisionView) UnmarshalJSON(data []byte) error {
	type plain deskDecisionView
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v deskDelegationView) MarshalJSON() ([]byte, error) {
	type plain deskDelegationView
	return compatjson.Marshal(plain(v))
}

func (v *deskDelegationView) UnmarshalJSON(data []byte) error {
	type plain deskDelegationView
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v deskFleetGroup) MarshalJSON() ([]byte, error) {
	type plain deskFleetGroup
	return compatjson.Marshal(plain(v))
}

func (v *deskFleetGroup) UnmarshalJSON(data []byte) error {
	type plain deskFleetGroup
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v deskReadDelegation) MarshalJSON() ([]byte, error) {
	type plain deskReadDelegation
	return compatjson.Marshal(plain(v))
}

func (v *deskReadDelegation) UnmarshalJSON(data []byte) error {
	type plain deskReadDelegation
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v deskTaskNoteResponse) MarshalJSON() ([]byte, error) {
	type plain deskTaskNoteResponse
	return compatjson.Marshal(plain(v))
}

func (v *deskTaskNoteResponse) UnmarshalJSON(data []byte) error {
	type plain deskTaskNoteResponse
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v desktopReceipt) MarshalJSON() ([]byte, error) {
	type plain desktopReceipt
	return compatjson.Marshal(plain(v))
}

func (v *desktopReceipt) UnmarshalJSON(data []byte) error {
	type plain desktopReceipt
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v digestItemJSON) MarshalJSON() ([]byte, error) {
	type plain digestItemJSON
	return compatjson.Marshal(plain(v))
}

func (v *digestItemJSON) UnmarshalJSON(data []byte) error {
	type plain digestItemJSON
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v digestState) MarshalJSON() ([]byte, error) {
	type plain digestState
	return compatjson.Marshal(plain(v))
}

func (v *digestState) UnmarshalJSON(data []byte) error {
	type plain digestState
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v headlessEnrollment) MarshalJSON() ([]byte, error) {
	type plain headlessEnrollment
	return compatjson.Marshal(plain(v))
}

func (v *headlessEnrollment) UnmarshalJSON(data []byte) error {
	type plain headlessEnrollment
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v headlessEvent) MarshalJSON() ([]byte, error) {
	type plain headlessEvent
	return compatjson.Marshal(plain(v))
}

func (v *headlessEvent) UnmarshalJSON(data []byte) error {
	type plain headlessEvent
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v headlessReport) MarshalJSON() ([]byte, error) {
	type plain headlessReport
	return compatjson.Marshal(plain(v))
}

func (v *headlessReport) UnmarshalJSON(data []byte) error {
	type plain headlessReport
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v inboxDelegation) MarshalJSON() ([]byte, error) {
	type plain inboxDelegation
	return compatjson.Marshal(plain(v))
}

func (v *inboxDelegation) UnmarshalJSON(data []byte) error {
	type plain inboxDelegation
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v inboxFleetThread) MarshalJSON() ([]byte, error) {
	type plain inboxFleetThread
	return compatjson.Marshal(plain(v))
}

func (v *inboxFleetThread) UnmarshalJSON(data []byte) error {
	type plain inboxFleetThread
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v inboxHandoffResult) MarshalJSON() ([]byte, error) {
	type plain inboxHandoffResult
	return compatjson.Marshal(plain(v))
}

func (v *inboxHandoffResult) UnmarshalJSON(data []byte) error {
	type plain inboxHandoffResult
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v inboxInProgressItem) MarshalJSON() ([]byte, error) {
	type plain inboxInProgressItem
	return compatjson.Marshal(plain(v))
}

func (v *inboxInProgressItem) UnmarshalJSON(data []byte) error {
	type plain inboxInProgressItem
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v inboxPlan) MarshalJSON() ([]byte, error) {
	type plain inboxPlan
	return compatjson.Marshal(plain(v))
}

func (v *inboxPlan) UnmarshalJSON(data []byte) error {
	type plain inboxPlan
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v inboxPrompt) MarshalJSON() ([]byte, error) {
	type plain inboxPrompt
	return compatjson.Marshal(plain(v))
}

func (v *inboxPrompt) UnmarshalJSON(data []byte) error {
	type plain inboxPrompt
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v inboxQuestion) MarshalJSON() ([]byte, error) {
	type plain inboxQuestion
	return compatjson.Marshal(plain(v))
}

func (v *inboxQuestion) UnmarshalJSON(data []byte) error {
	type plain inboxQuestion
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v inboxReadyPR) MarshalJSON() ([]byte, error) {
	type plain inboxReadyPR
	return compatjson.Marshal(plain(v))
}

func (v *inboxReadyPR) UnmarshalJSON(data []byte) error {
	type plain inboxReadyPR
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v inboxStaleTriageItem) MarshalJSON() ([]byte, error) {
	type plain inboxStaleTriageItem
	return compatjson.Marshal(plain(v))
}

func (v *inboxStaleTriageItem) UnmarshalJSON(data []byte) error {
	type plain inboxStaleTriageItem
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v jobClaimRecord) MarshalJSON() ([]byte, error) {
	type plain jobClaimRecord
	return compatjson.Marshal(plain(v))
}

func (v *jobClaimRecord) UnmarshalJSON(data []byte) error {
	type plain jobClaimRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v jobEvent) MarshalJSON() ([]byte, error) {
	type plain jobEvent
	return compatjson.Marshal(plain(v))
}

func (v *jobEvent) UnmarshalJSON(data []byte) error {
	type plain jobEvent
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v jobHoldRecord) MarshalJSON() ([]byte, error) {
	type plain jobHoldRecord
	return compatjson.Marshal(plain(v))
}

func (v *jobHoldRecord) UnmarshalJSON(data []byte) error {
	type plain jobHoldRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v journalRecord) MarshalJSON() ([]byte, error) {
	type plain journalRecord
	return compatjson.Marshal(plain(v))
}

func (v *journalRecord) UnmarshalJSON(data []byte) error {
	type plain journalRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v leaseAcquireRequest) MarshalJSON() ([]byte, error) {
	type plain leaseAcquireRequest
	return compatjson.Marshal(plain(v))
}

func (v *leaseAcquireRequest) UnmarshalJSON(data []byte) error {
	type plain leaseAcquireRequest
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v leaseHolder) MarshalJSON() ([]byte, error) {
	type plain leaseHolder
	return compatjson.Marshal(plain(v))
}

func (v *leaseHolder) UnmarshalJSON(data []byte) error {
	type plain leaseHolder
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v mcpDecisionEnvelope) MarshalJSON() ([]byte, error) {
	type plain mcpDecisionEnvelope
	return compatjson.Marshal(plain(v))
}

func (v *mcpDecisionEnvelope) UnmarshalJSON(data []byte) error {
	type plain mcpDecisionEnvelope
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v mcpObligationView) MarshalJSON() ([]byte, error) {
	type plain mcpObligationView
	return compatjson.Marshal(plain(v))
}

func (v *mcpObligationView) UnmarshalJSON(data []byte) error {
	type plain mcpObligationView
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v messageTo) MarshalJSON() ([]byte, error) {
	type plain messageTo
	return compatjson.Marshal(plain(v))
}

func (v *messageTo) UnmarshalJSON(data []byte) error {
	type plain messageTo
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v notifyEpisode) MarshalJSON() ([]byte, error) {
	type plain notifyEpisode
	return compatjson.Marshal(plain(v))
}

func (v *notifyEpisode) UnmarshalJSON(data []byte) error {
	type plain notifyEpisode
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v notifyPendingItem) MarshalJSON() ([]byte, error) {
	type plain notifyPendingItem
	return compatjson.Marshal(plain(v))
}

func (v *notifyPendingItem) UnmarshalJSON(data []byte) error {
	type plain notifyPendingItem
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v qmpActor) MarshalJSON() ([]byte, error) {
	type plain qmpActor
	return compatjson.Marshal(plain(v))
}

func (v *qmpActor) UnmarshalJSON(data []byte) error {
	type plain qmpActor
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v qmpSubject) MarshalJSON() ([]byte, error) {
	type plain qmpSubject
	return compatjson.Marshal(plain(v))
}

func (v *qmpSubject) UnmarshalJSON(data []byte) error {
	type plain qmpSubject
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rolloutChainStatusRow) MarshalJSON() ([]byte, error) {
	type plain rolloutChainStatusRow
	return compatjson.Marshal(plain(v))
}

func (v *rolloutChainStatusRow) UnmarshalJSON(data []byte) error {
	type plain rolloutChainStatusRow
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcAdoption) MarshalJSON() ([]byte, error) {
	type plain rpcAdoption
	return compatjson.Marshal(plain(v))
}

func (v *rpcAdoption) UnmarshalJSON(data []byte) error {
	type plain rpcAdoption
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcAuthorityRecordShape) MarshalJSON() ([]byte, error) {
	type plain rpcAuthorityRecordShape
	return compatjson.Marshal(plain(v))
}

func (v *rpcAuthorityRecordShape) UnmarshalJSON(data []byte) error {
	type plain rpcAuthorityRecordShape
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcCleanupRecord) MarshalJSON() ([]byte, error) {
	type plain rpcCleanupRecord
	return compatjson.Marshal(plain(v))
}

func (v *rpcCleanupRecord) UnmarshalJSON(data []byte) error {
	type plain rpcCleanupRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcInboxReceiptEnvelope) MarshalJSON() ([]byte, error) {
	type plain rpcInboxReceiptEnvelope
	return compatjson.Marshal(plain(v))
}

func (v *rpcInboxReceiptEnvelope) UnmarshalJSON(data []byte) error {
	type plain rpcInboxReceiptEnvelope
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcMaintenanceReport) MarshalJSON() ([]byte, error) {
	type plain rpcMaintenanceReport
	return compatjson.Marshal(plain(v))
}

func (v *rpcMaintenanceReport) UnmarshalJSON(data []byte) error {
	type plain rpcMaintenanceReport
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcStatus) MarshalJSON() ([]byte, error) {
	type plain rpcStatus
	return compatjson.Marshal(plain(v))
}

func (v *rpcStatus) UnmarshalJSON(data []byte) error {
	type plain rpcStatus
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcSuspendInspection) MarshalJSON() ([]byte, error) {
	type plain rpcSuspendInspection
	return compatjson.Marshal(plain(v))
}

func (v *rpcSuspendInspection) UnmarshalJSON(data []byte) error {
	type plain rpcSuspendInspection
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcSuspendRecord) MarshalJSON() ([]byte, error) {
	type plain rpcSuspendRecord
	return compatjson.Marshal(plain(v))
}

func (v *rpcSuspendRecord) UnmarshalJSON(data []byte) error {
	type plain rpcSuspendRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcWaitReceipt) MarshalJSON() ([]byte, error) {
	type plain rpcWaitReceipt
	return compatjson.Marshal(plain(v))
}

func (v *rpcWaitReceipt) UnmarshalJSON(data []byte) error {
	type plain rpcWaitReceipt
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v rpcWorker) MarshalJSON() ([]byte, error) {
	type plain rpcWorker
	return compatjson.Marshal(plain(v))
}

func (v *rpcWorker) UnmarshalJSON(data []byte) error {
	type plain rpcWorker
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v signalEmitRequest) MarshalJSON() ([]byte, error) {
	type plain signalEmitRequest
	return compatjson.Marshal(plain(v))
}

func (v *signalEmitRequest) UnmarshalJSON(data []byte) error {
	type plain signalEmitRequest
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v signalRecord) MarshalJSON() ([]byte, error) {
	type plain signalRecord
	return compatjson.Marshal(plain(v))
}

func (v *signalRecord) UnmarshalJSON(data []byte) error {
	type plain signalRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v snoozeRow) MarshalJSON() ([]byte, error) {
	type plain snoozeRow
	return compatjson.Marshal(plain(v))
}

func (v *snoozeRow) UnmarshalJSON(data []byte) error {
	type plain snoozeRow
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v tapLinksResponse) MarshalJSON() ([]byte, error) {
	type plain tapLinksResponse
	return compatjson.Marshal(plain(v))
}

func (v *tapLinksResponse) UnmarshalJSON(data []byte) error {
	type plain tapLinksResponse
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v tapMilestoneCard) MarshalJSON() ([]byte, error) {
	type plain tapMilestoneCard
	return compatjson.Marshal(plain(v))
}

func (v *tapMilestoneCard) UnmarshalJSON(data []byte) error {
	type plain tapMilestoneCard
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v tapQuestionCard) MarshalJSON() ([]byte, error) {
	type plain tapQuestionCard
	return compatjson.Marshal(plain(v))
}

func (v *tapQuestionCard) UnmarshalJSON(data []byte) error {
	type plain tapQuestionCard
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v tellResult) MarshalJSON() ([]byte, error) {
	type plain tellResult
	return compatjson.Marshal(plain(v))
}

func (v *tellResult) UnmarshalJSON(data []byte) error {
	type plain tellResult
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v workKeyRecord) MarshalJSON() ([]byte, error) {
	type plain workKeyRecord
	return compatjson.Marshal(plain(v))
}

func (v *workKeyRecord) UnmarshalJSON(data []byte) error {
	type plain workKeyRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v RunResult) MarshalJSON() ([]byte, error) {
	type plain RunResult
	return compatjson.Marshal(plain(v))
}

func (v *RunResult) UnmarshalJSON(data []byte) error {
	type plain RunResult
	return compatjson.Unmarshal(data, (*plain)(v))
}

// Plan has no UnmarshalJSON: parsePlan decodes it strictly, and a custom
// unmarshaler would make that decoder lenient. Its readers normalize the
// new keys onto the old ones first (compatjson.Normalize).
func (v Plan) MarshalJSON() ([]byte, error) {
	type plain Plan
	return compatjson.Marshal(plain(v))
}

// PlanAuthorityBinding is decoded only inside a strict plan; see Plan.
func (v PlanAuthorityBinding) MarshalJSON() ([]byte, error) {
	type plain PlanAuthorityBinding
	return compatjson.Marshal(plain(v))
}

// questionCardInput is decoded strictly; its reader normalizes first, so it has no UnmarshalJSON.
func (v questionCardInput) MarshalJSON() ([]byte, error) {
	type plain questionCardInput
	return compatjson.Marshal(plain(v))
}

// milestoneInput is decoded strictly; its reader normalizes first, so it has no UnmarshalJSON.
func (v milestoneInput) MarshalJSON() ([]byte, error) {
	type plain milestoneInput
	return compatjson.Marshal(plain(v))
}

// deskAutonomyAssertionOptionsRequest is decoded strictly; its reader normalizes first, so it has no UnmarshalJSON.
func (v deskAutonomyAssertionOptionsRequest) MarshalJSON() ([]byte, error) {
	type plain deskAutonomyAssertionOptionsRequest
	return compatjson.Marshal(plain(v))
}

// deskAutonomyRequest is decoded strictly; its reader normalizes first, so it has no UnmarshalJSON.
func (v deskAutonomyRequest) MarshalJSON() ([]byte, error) {
	type plain deskAutonomyRequest
	return compatjson.Marshal(plain(v))
}

// deskCloseAssertionOptionsRequest is decoded strictly; its reader normalizes first, so it has no UnmarshalJSON.
func (v deskCloseAssertionOptionsRequest) MarshalJSON() ([]byte, error) {
	type plain deskCloseAssertionOptionsRequest
	return compatjson.Marshal(plain(v))
}

// deskCloseRequest is decoded strictly; its reader normalizes first, so it has no UnmarshalJSON.
func (v deskCloseRequest) MarshalJSON() ([]byte, error) {
	type plain deskCloseRequest
	return compatjson.Marshal(plain(v))
}
