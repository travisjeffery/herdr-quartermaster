package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Phase A of GitHub issue 434 renamed bead to task in prose and Go
// identifiers only. These are the names it kept because they are persisted
// or cross a process boundary; B1 added the new names beside them
// (compat_b1_test.go) and issue 447 did the same for the config keys and the
// environment (compat_config_test.go), dropping none of these. A change here
// breaks a running install or the agents and scripts talking to it.

func TestCompatWireConstantsUnchanged(t *testing.T) {
	for got, want := range map[string]string{
		compatEnvTask:               "QUARTERMASTER_BEAD",
		compatEnvTaskAssign:         "QUARTERMASTER_BEAD=",
		compatEnvTasksDir:           "BEADS_DIR",
		compatEnvTasksDirAssign:     "BEADS_DIR=",
		compatEnvTasksActor:         "BEADS_ACTOR",
		compatEnvTasksActorAssign:   "BEADS_ACTOR=",
		compatEnvTasksActorPi:       "BEADS_ACTOR=pi",
		compatEnvTasksActorVerifier: "BEADS_ACTOR=verifier",
		envTasksDir:                 "QUARTERMASTER_TASKS_DIR",
		envTasksDirAssign:           "QUARTERMASTER_TASKS_DIR=",
		envActor:                    "QUARTERMASTER_ACTOR",
		envActorAssign:              "QUARTERMASTER_ACTOR=",
		tasksDirKey:                 "tasks_dir",
		compatTasksDirKey:           "beads_dir",
		allowedTasksKey:             "allowed_tasks",
		compatAllowedKey:            "allowed_beads",
		compatEnvTasksPrefix:        "BEADS_",
		compatTaskKey:               "bead",
		compatTasksKey:              "beads",
		compatTaskFlag:              "--bead",
		compatTaskFlagShort:         "-bead",
		compatTasksDirName:          ".beads",
		compatEventTaskClosed:       "bead_closed",
		compatReasonTaskClosed:      "bead-closed",
		compatOpTaskClose:           "bead.close",
		compatOpTaskHold:            "bead.hold",
		compatOpTaskResume:          "bead.resume",
		compatKindTaskNote:          "bead_note",
		compatScopeOwnTask:          "own_bead",
		compatTaskScope:             "bead_scope",
		compatOutsideTaskScope:      "outside_bead_scope",
		compatInvalidWorkerTaskEnv:  "invalid_worker_bead_env",
		compatInvalidSpecTask:       "invalid_spec_bead",
		compatTaskKV:                "bead=",
		compatTaskKVLine:            "bead=%s\n",
		compatTaskStatusKVLine:      "bead_status=%s\n",
	} {
		if got != want {
			t.Errorf("compat name %q changed; want %q", got, want)
		}
	}
}

func TestCompatWireKeysUnchanged(t *testing.T) {
	cases := []struct {
		v     any
		field string
		tag   string
		key   string
	}{
		{Event{}, "Task", "json", "bead"},
		{Thread{}, "Task", "json", "Bead"},
		{Delegation{}, "Task", "json", "bead"},
		{Delegation{}, "Tasks", "json", "beads"},
		{DeskEvent{}, "Task", "json", "bead"},
		{DeskEvent{}, "Tasks", "json", "beads"},
		{Plan{}, "Task", "json", "bead"},
		{Timer{}, "Task", "json", "bead"},
		{Watch{}, "Task", "json", "bead"},
		{QMStatus{}, "Task", "json", "bead"},
		{QMStatus{}, "TaskStatus", "json", "bead_status"},
		{JobView{}, "TaskStatus", "json", "bead_status"},
		{ReviewLoopState{}, "ReviewerTask", "json", "reviewer_bead"},
		{ReviewLoopState{}, "PendingResolveTasks", "json", "pending_resolve_beads"},
		{ScheduleStateEntry{}, "LastTaskID", "json", "last_bead_id"},
		{SnoozeState{}, "Tasks", "json", "beads"},
		{RunResult{}, "Tasks", "json", "beads"},
		{rpcWorker{}, "Task", "json", "bead"},
		{rpcStatus{}, "Task", "json", "bead"},
		{signalRecord{}, "Task", "json", "bead"},
		{journalRecord{}, "Task", "json", "bead"},
		{boardData{}, "Tasks", "json", "beads"},
		{boardData{}, "TasksAt", "json", "beads_at"},
		// Both TOML spellings, pinned together: the current key on the field
		// everything reads, the old one on the field reconcileConfigNames
		// folds in and clears. Losing either one breaks a config somebody
		// already has, and swapping them would make the old name the one an
		// encoded config writes.
		{Config{}, "TasksDir", "toml", "tasks_dir"},
		{Config{}, "LegacyTasksDir", "toml", "beads_dir"},
		{TapRemoteRunPolicy{}, "AllowedTasks", "toml", "allowed_tasks"},
		{TapRemoteRunPolicy{}, "LegacyAllowedTasks", "toml", "allowed_beads"},
		{store.Task{}, "TaskKind", "json", "bead_kind"},
		{store.Delegation{}, "Tasks", "json", "beads"},
		{store.EventSubject{}, "Task", "json", "bead"},
		{store.JobEvent{}, "TaskStatus", "json", "bead_status"},
		{store.SnoozeEntry{}, "TaskUpdated", "json", "bead_updated"},
	}
	for _, c := range cases {
		typ := reflect.TypeOf(c.v)
		f, ok := typ.FieldByName(c.field)
		if !ok {
			t.Errorf("%s has no field %s", typ, c.field)
			continue
		}
		if got, _, _ := strings.Cut(f.Tag.Get(c.tag), ","); got != c.key {
			t.Errorf("%s.%s %s key = %q, want %q", typ, c.field, c.tag, got, c.key)
		}
	}
	// Thread's field had no tag before the rename, so its key was its Go
	// name. The tag still says Bead, which is what the reader keys off, and
	// the writer names it Task since B2.
	b, err := json.Marshal(Thread{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"Task":`) || strings.Contains(string(b), `"Bead":`) {
		t.Errorf("Thread JSON should carry only the new key: %s", b)
	}
}

func TestCompatFlagNamesInHelp(t *testing.T) {
	cmdRegistryConfig(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"desk", "ask", "-h"}, "  -task string\n"},
		{[]string{"coordinator", "reply", "-h"}, "  -tasks string\n"},
		{[]string{"events", "poll", "-h"}, "--task B"},
	} {
		out := captureCmdOutput(t, c.args)
		if !strings.Contains(out, c.want) {
			t.Errorf("quartermaster %s: no %q in\n%s", strings.Join(c.args, " "), c.want, out)
		}
		// The old flags keep working (compat_b1_test.go) and leave the help.
		if strings.Contains(out, "-bead") {
			t.Errorf("quartermaster %s: the old flag is still in the help:\n%s", strings.Join(c.args, " "), out)
		}
	}
}
