// Code generated for GitHub issue 434, step B1. DO NOT EDIT by hand
// beyond adding or removing a type: every type here writes its renamed
// JSON keys under the new name alone and reads either (see internal/compatjson).

package store

import "github.com/travisjeffery/herdr-quartermaster/internal/compatjson"

// The keys writers use since B2, for the field names an error or a
// changed-field list carries. The old pair in compat_names.go is what a
// reader still accepts.
const (
	taskKey  = "task"
	tasksKey = "tasks"
)

func (v Actor) MarshalJSON() ([]byte, error) {
	type plain Actor
	return compatjson.Marshal(plain(v))
}

func (v *Actor) UnmarshalJSON(data []byte) error {
	type plain Actor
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

func (v DeskEvent) MarshalJSON() ([]byte, error) {
	type plain DeskEvent
	return compatjson.Marshal(plain(v))
}

func (v *DeskEvent) UnmarshalJSON(data []byte) error {
	type plain DeskEvent
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v DesktopReceipt) MarshalJSON() ([]byte, error) {
	type plain DesktopReceipt
	return compatjson.Marshal(plain(v))
}

func (v *DesktopReceipt) UnmarshalJSON(data []byte) error {
	type plain DesktopReceipt
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v DigestState) MarshalJSON() ([]byte, error) {
	type plain DigestState
	return compatjson.Marshal(plain(v))
}

func (v *DigestState) UnmarshalJSON(data []byte) error {
	type plain DigestState
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v EventSubject) MarshalJSON() ([]byte, error) {
	type plain EventSubject
	return compatjson.Marshal(plain(v))
}

func (v *EventSubject) UnmarshalJSON(data []byte) error {
	type plain EventSubject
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

func (v InboxCondition) MarshalJSON() ([]byte, error) {
	type plain InboxCondition
	return compatjson.Marshal(plain(v))
}

func (v *InboxCondition) UnmarshalJSON(data []byte) error {
	type plain InboxCondition
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v InboxEvent) MarshalJSON() ([]byte, error) {
	type plain InboxEvent
	return compatjson.Marshal(plain(v))
}

func (v *InboxEvent) UnmarshalJSON(data []byte) error {
	type plain InboxEvent
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v JobClaim) MarshalJSON() ([]byte, error) {
	type plain JobClaim
	return compatjson.Marshal(plain(v))
}

func (v *JobClaim) UnmarshalJSON(data []byte) error {
	type plain JobClaim
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v JobEvent) MarshalJSON() ([]byte, error) {
	type plain JobEvent
	return compatjson.Marshal(plain(v))
}

func (v *JobEvent) UnmarshalJSON(data []byte) error {
	type plain JobEvent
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

func (v JournalRecord) MarshalJSON() ([]byte, error) {
	type plain JournalRecord
	return compatjson.Marshal(plain(v))
}

func (v *JournalRecord) UnmarshalJSON(data []byte) error {
	type plain JournalRecord
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v LeaseHolder) MarshalJSON() ([]byte, error) {
	type plain LeaseHolder
	return compatjson.Marshal(plain(v))
}

func (v *LeaseHolder) UnmarshalJSON(data []byte) error {
	type plain LeaseHolder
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

func (v NotifyEpisode) MarshalJSON() ([]byte, error) {
	type plain NotifyEpisode
	return compatjson.Marshal(plain(v))
}

func (v *NotifyEpisode) UnmarshalJSON(data []byte) error {
	type plain NotifyEpisode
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

func (v NotifyPendingItem) MarshalJSON() ([]byte, error) {
	type plain NotifyPendingItem
	return compatjson.Marshal(plain(v))
}

func (v *NotifyPendingItem) UnmarshalJSON(data []byte) error {
	type plain NotifyPendingItem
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

func (v ReviewLoopState) MarshalJSON() ([]byte, error) {
	type plain ReviewLoopState
	return compatjson.Marshal(plain(v))
}

func (v *ReviewLoopState) UnmarshalJSON(data []byte) error {
	type plain ReviewLoopState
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

func (v ScheduleStateEntry) MarshalJSON() ([]byte, error) {
	type plain ScheduleStateEntry
	return compatjson.Marshal(plain(v))
}

func (v *ScheduleStateEntry) UnmarshalJSON(data []byte) error {
	type plain ScheduleStateEntry
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v SignalRecord) MarshalJSON() ([]byte, error) {
	type plain SignalRecord
	return compatjson.Marshal(plain(v))
}

func (v *SignalRecord) UnmarshalJSON(data []byte) error {
	type plain SignalRecord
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

func (v Task) MarshalJSON() ([]byte, error) {
	type plain Task
	return compatjson.Marshal(plain(v))
}

func (v *Task) UnmarshalJSON(data []byte) error {
	type plain Task
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v TaskHold) MarshalJSON() ([]byte, error) {
	type plain TaskHold
	return compatjson.Marshal(plain(v))
}

func (v *TaskHold) UnmarshalJSON(data []byte) error {
	type plain TaskHold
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

func (v WorkerMessageTo) MarshalJSON() ([]byte, error) {
	type plain WorkerMessageTo
	return compatjson.Marshal(plain(v))
}

func (v *WorkerMessageTo) UnmarshalJSON(data []byte) error {
	type plain WorkerMessageTo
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

func (v ExecutionPlan) MarshalJSON() ([]byte, error) {
	type plain ExecutionPlan
	return compatjson.Marshal(plain(v))
}

func (v *ExecutionPlan) UnmarshalJSON(data []byte) error {
	type plain ExecutionPlan
	return compatjson.Unmarshal(data, (*plain)(v))
}

func (v PlanAuthorityBinding) MarshalJSON() ([]byte, error) {
	type plain PlanAuthorityBinding
	return compatjson.Marshal(plain(v))
}

func (v *PlanAuthorityBinding) UnmarshalJSON(data []byte) error {
	type plain PlanAuthorityBinding
	return compatjson.Unmarshal(data, (*plain)(v))
}
