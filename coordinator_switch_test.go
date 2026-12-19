package main

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

type coordinatorSwitchFake struct {
	old         Agent
	gone        bool
	pre         coordinatorExecStatus
	events      []string
	handoffs    []string
	handoffErr  error
	delegations []Delegation
	layer       string
}

func (f *coordinatorSwitchFake) env() coordinatorCLIEnv {
	return coordinatorCLIEnv{
		agents: func() ([]Agent, error) {
			if f.gone {
				return nil, nil
			}
			return []Agent{f.old}, nil
		},
		closePane: func(pane string) error {
			f.events = append(f.events, "close:"+pane)
			f.gone = true
			return nil
		},
		ensureExec: func(Config) (coordinatorExecStatus, error) {
			f.events = append(f.events, "ensure")
			return coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 4242}, nil
		},
		execStatus: func() (coordinatorExecStatus, error) {
			if slices.Contains(f.events, "ensure") {
				return coordinatorExecStatus{Alive: true, Phase: execPhaseIdle, PID: 4242}, nil
			}
			return f.pre, nil
		},
		delegations: func() ([]Delegation, error) { return f.delegations, nil },
		handoff: func(reason string) (CoordinatorHandoffResult, error) {
			f.events = append(f.events, "handoff")
			f.handoffs = append(f.handoffs, reason)
			if f.handoffErr != nil {
				return CoordinatorHandoffResult{}, f.handoffErr
			}
			return CoordinatorHandoffResult{Task: "handoff-1"}, nil
		},
		getenv: func(k string) string {
			if k == layerEnv {
				return f.layer
			}
			return ""
		},
		now:  time.Now,
		poll: time.Millisecond,
	}
}

func coordinatorSwitchFixture(t *testing.T) *coordinatorSwitchFake {
	t.Helper()
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	oldWait, oldPoll := layer2GoneWait, layer2GonePoll
	layer2GoneWait, layer2GonePoll = time.Second, time.Millisecond
	t.Cleanup(func() { layer2GoneWait, layer2GonePoll = oldWait, oldPoll })
	parked := make([]Delegation, 54)
	for i := range parked {
		parked[i].State = DelegationParked
	}
	return &coordinatorSwitchFake{
		old: Agent{
			Name: "quartermaster", Kind: "claude", Status: "idle",
			PaneID: "w1:p1", Cwd: coordinatorHome(),
		},
		pre:         coordinatorExecStatus{Phase: execPhaseNone},
		delegations: parked,
		layer:       layerDesk,
	}
}

func TestCoordinatorRestartSwitchesHerdrLayer2ToPiRPC(t *testing.T) {
	f := coordinatorSwitchFixture(t)
	// Parked delegations are reported and durable; they are not work in flight.
	f.pre.ActiveDelegations = 54
	var out bytes.Buffer
	err := coordinatorSubCmd(rpcDelegatedConfig(), f.env(), []string{"restart"}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"handoff", "close:w1:p1", "ensure"}; !slices.Equal(f.events, want) {
		t.Fatalf("events = %v, want %v", f.events, want)
	}
	if len(f.handoffs) != 1 || !strings.Contains(f.handoffs[0], "pi-rpc") {
		t.Fatalf("handoffs = %v, want one pi-rpc switch handoff", f.handoffs)
	}
	if got := out.String(); !strings.Contains(got, "switched Layer 2") || !strings.Contains(got, "pi-rpc") || !strings.Contains(got, "handoff-1") {
		t.Fatalf("out = %q, want a switch receipt naming the handoff task", got)
	}
}

func TestCoordinatorRestartSwitchRefusesUnsafeStates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*coordinatorSwitchFake)
		args   []string
		want   string
	}{
		{name: "working", mutate: func(f *coordinatorSwitchFake) { f.old.Status = "working" }, want: "still working"},
		{name: "unknown status", mutate: func(f *coordinatorSwitchFake) { f.old.Status = "" }, want: "not at rest"},
		{name: "wrong home", mutate: func(f *coordinatorSwitchFake) { f.old.Cwd = "/tmp/not-the-coordinator" }, want: "not the coordinator home"},
		{name: "no directory", mutate: func(f *coordinatorSwitchFake) { f.old.Cwd = "" }, want: "not the coordinator home"},
		{name: "no pane", mutate: func(f *coordinatorSwitchFake) { f.old.PaneID = "" }, want: "no pane"},
		{name: "queued delegation", mutate: func(f *coordinatorSwitchFake) {
			f.delegations = []Delegation{{State: DelegationQueued}}
		}, want: "queued or running delegation"},
		{name: "running delegation", mutate: func(f *coordinatorSwitchFake) {
			f.delegations = []Delegation{{State: DelegationRunning}}
		}, want: "queued or running delegation"},
		{name: "pending supervisor work", mutate: func(f *coordinatorSwitchFake) {
			f.pre.Alive = true
			f.pre.Pending = 1
		}, want: "not idle"},
		{name: "busy supervisor", mutate: func(f *coordinatorSwitchFake) {
			f.pre.Alive = true
			f.pre.Busy = true
		}, want: "not idle"},
		{name: "layer 2 caller", mutate: func(f *coordinatorSwitchFake) { f.layer = layerExec }, want: "operator control"},
		{name: "fresh is a second step", args: []string{"restart", "--fresh"}, want: "without --fresh"},
		{name: "bad arg", args: []string{"restart", "--force"}, want: "usage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := coordinatorSwitchFixture(t)
			if tc.mutate != nil {
				tc.mutate(f)
			}
			args := tc.args
			if len(args) == 0 {
				args = []string{"restart"}
			}
			err := coordinatorSubCmd(rpcDelegatedConfig(), f.env(), args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
			if len(f.events) != 0 {
				t.Fatalf("events = %v, want no handoff, close, or start", f.events)
			}
		})
	}
}

func TestCoordinatorRestartSwitchStopsWhenHandoffFails(t *testing.T) {
	f := coordinatorSwitchFixture(t)
	f.handoffErr = errors.New("store unavailable")
	err := coordinatorSubCmd(rpcDelegatedConfig(), f.env(), []string{"restart"}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "record coordinator handoff") || !strings.Contains(err.Error(), "store unavailable") {
		t.Fatalf("err = %v, want wrapped handoff failure", err)
	}
	if want := []string{"handoff"}; !slices.Equal(f.events, want) {
		t.Fatalf("events = %v, want only the failed handoff", f.events)
	}
}
