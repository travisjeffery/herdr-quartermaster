package main

import (
	"fmt"
	"io"
	"time"
)

const coordinatorSwitchHandoffReason = "switch to pi-rpc"

// recordCoordinatorSwitchHandoff captures the current task state before a
// transport switch. The new supervisor reads it through the normal first
// prompt and context, so no task state is tied to the outgoing pane.
func recordCoordinatorSwitchHandoff(cfg Config, h Herdr, reason string) (CoordinatorHandoffResult, error) {
	notes := "The background coordinator is moving from this Herdr session to the pi-rpc supervisor at the operator's request. This is a transport change only: continue from live task state and context, with desk clients unchanged."
	return recordCoordinatorHandoff(cfg, liveCoordinatorHandoffEnv(cfg, h), notes, reason)
}

// switchCoordinatorToPiRPCCmd migrates Layer 2 when the loaded config now
// selects pi-rpc but a Herdr coordinator pane still holds Layer 2's name.
// It reports whether that situation applied. The migration is deliberately
// narrower than a restart: it only closes a locally listed pane whose
// directory proves it is this coordinator, only while that pane and the
// supervisor side are idle, and only after recording a handoff. Any
// unproven state refuses before a pane is closed.
func switchCoordinatorToPiRPCCmd(cfg Config, env coordinatorCLIEnv, args []string, out io.Writer) (bool, error) {
	if !cfg.Delegated() || cfg.claudeLayer2() || cfg.execBackend() != rpcBackend || env.agents == nil {
		return false, nil
	}
	agents, err := env.agents()
	if err != nil {
		return true, fmt.Errorf("cannot verify the old Layer 2 before switching to pi-rpc: %w", err)
	}
	old, ok := localCoordinatorPane(cfg, agents)
	if !ok {
		return false, nil
	}

	fresh := false
	for _, arg := range args {
		if arg != "--fresh" {
			return true, fmt.Errorf("usage: quartermaster coordinator restart [--fresh]")
		}
		fresh = true
	}
	if fresh {
		return true, fmt.Errorf("switch Layer 2 to pi-rpc without --fresh first; starting a fresh supervisor session is a second restart")
	}
	if env.getenv(layerEnv) == layerExec || env.getenv(layerEnvLegacy) == layerExec {
		return true, fmt.Errorf("switching Layer 2 to pi-rpc is an operator control; run it from Layer 1, an ops lane, or a plain shell")
	}
	if old.PaneID == "" {
		return true, fmt.Errorf("Layer 2 %q has no pane id; refusing to switch without an exact pane to close", old.Name)
	}
	home := coordinatorHome()
	if old.Cwd == "" || !sameDir(old.Cwd, home) {
		return true, fmt.Errorf("Layer 2 %q runs in %q, not the coordinator home %s; refusing to close it", old.Name, old.Cwd, home)
	}
	switch {
	case old.Status == "working":
		return true, fmt.Errorf("Layer 2 %q is still working; wait for its turn to finish, hand off, then switch to pi-rpc", old.Name)
	case !agentReady(&old):
		return true, fmt.Errorf("Layer 2 %q is not at rest (status %q); refusing to switch to pi-rpc", old.Name, old.Status)
	}
	if env.execStatus == nil || env.handoff == nil || env.closePane == nil || env.ensureExec == nil || env.delegations == nil {
		return true, fmt.Errorf("cannot verify and start the pi-rpc supervisor; refusing to switch Layer 2")
	}
	// Parked delegations have already reported durable progress, so they can
	// remain for the new supervisor and desk to surface. Queued or running
	// delegations may still belong to the outgoing Layer 2's turn.
	delegations, err := env.delegations()
	if err != nil {
		return true, fmt.Errorf("read delegations before switching Layer 2: %w", err)
	}
	unsettled := 0
	for _, d := range delegations {
		if d.State == DelegationQueued || d.State == DelegationRunning {
			unsettled++
		}
	}
	if unsettled > 0 {
		return true, fmt.Errorf("Layer 2 has %d queued or running delegation(s); refusing to switch to pi-rpc until they settle", unsettled)
	}
	pre, err := env.execStatus()
	if err != nil {
		return true, fmt.Errorf("read pi-rpc supervisor status before switching Layer 2: %w", err)
	}
	if pre.Busy || pre.Pending > 0 || pre.InFlight != "" {
		return true, fmt.Errorf("the pi-rpc supervisor is not idle (busy=%v pending=%d in_flight=%q); refusing to switch Layer 2", pre.Busy, pre.Pending, pre.InFlight)
	}

	handoff, err := env.handoff(coordinatorSwitchHandoffReason)
	if err != nil {
		return true, fmt.Errorf("record coordinator handoff before switching to pi-rpc: %w", err)
	}
	if err := env.closePane(old.PaneID); err != nil {
		return true, fmt.Errorf("close old Layer 2 pane %s: %w", old.PaneID, err)
	}
	if err := waitCoordinatorPaneGone(cfg, env, old.PaneID); err != nil {
		return true, err
	}
	post, err := env.ensureExec(cfg)
	if err != nil {
		return true, fmt.Errorf("old Layer 2 pane %s is closed, but starting the pi-rpc supervisor failed: %w; run quartermaster coordinator to retry", old.PaneID, err)
	}
	if !post.Alive {
		return true, fmt.Errorf("old Layer 2 pane %s is closed, but the pi-rpc supervisor is not alive; run quartermaster coordinator to retry", old.PaneID)
	}
	agents, err = env.agents()
	if err != nil {
		return true, fmt.Errorf("pi-rpc supervisor is alive, but verifying that the old Layer 2 stayed closed failed: %w", err)
	}
	if _, stillThere := localCoordinatorPane(cfg, agents); stillThere {
		return true, fmt.Errorf("pi-rpc supervisor is alive, but a Herdr pane again holds Layer 2's name %q; stop one coordinator before continuing", cfg.CoordinatorName)
	}

	fmt.Fprintf(out, "switched Layer 2 from herdr pane %q (%s) to pi-rpc; supervisor alive (pid %d); handoff recorded as %s\n", old.Name, old.PaneID, post.PID, handoff.Bead)
	return true, nil
}

func localCoordinatorPane(cfg Config, agents []Agent) (Agent, bool) {
	for _, a := range agents {
		if a.Name != cfg.CoordinatorName {
			continue
		}
		if a.Host != "" && a.Host != localHost {
			continue
		}
		return a, true
	}
	return Agent{}, false
}

func waitCoordinatorPaneGone(cfg Config, env coordinatorCLIEnv, pane string) error {
	now := env.now
	if now == nil {
		now = time.Now
	}
	deadline := now().Add(layer2GoneWait)
	for {
		agents, err := env.agents()
		if err != nil {
			return fmt.Errorf("old Layer 2 pane %s was closed, but confirming it is gone failed: %w; the pi-rpc supervisor was not started", pane, err)
		}
		if _, stillThere := localCoordinatorPane(cfg, agents); !stillThere {
			return nil
		}
		if !now().Before(deadline) {
			return fmt.Errorf("old Layer 2 pane %s did not close; the pi-rpc supervisor was not started", pane)
		}
		timer := time.NewTimer(layer2GonePoll)
		<-timer.C
	}
}
