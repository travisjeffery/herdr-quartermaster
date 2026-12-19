package main

import (
	"slices"
	"strings"
	"time"
)

// The resource graph: two task coordinators conflict when their tasks
// share a resource, and a conflicting one waits, as a second delegation for
// the same task does. A task's resources are its lock:<name> labels and its
// rollout-target:<target>, read from the task. Two tasks in one repository
// do not conflict: their workers use their own worktrees, and dispatch
// still enforces lock:* per worker.

// laneResourceTTL is how long a task's resources are reused before they
// are read again.
const laneResourceTTL = time.Minute

type laneResources struct {
	names []string
	at    time.Time
}

// taskResources reads task's resources from its task. A task that can't be
// read has none: the dispatch check still holds for its workers, and
// failing closed here would leave the task waiting for good.
func taskResources(task string) ([]string, error) {
	b, err := (Tasks{}).Show(task)
	if err != nil {
		return nil, err
	}
	var out []string
	for name := range validTaskResourceLocks(b) {
		out = append(out, "lock:"+name)
	}
	if target, err := rolloutTarget(b); err == nil && target != "" {
		out = append(out, "rollout-target:"+target)
	}
	slices.Sort(out)
	return out, nil
}

// resourcesFor returns tasks' resources, reading those not read in the
// last laneResourceTTL. It runs without s.mu.
func (s *coordinatorExec) resourcesFor(tasks []string) map[string][]string {
	read := s.opts.TaskResources
	if read == nil {
		read = taskResources
	}
	now := time.Now()
	out := map[string][]string{}
	var stale []string
	s.mu.Lock()
	for _, t := range tasks {
		if strings.HasPrefix(t, untaskedLanePrefix) {
			continue // no task, no resources
		}
		if c, ok := s.laneRes[t]; ok && now.Sub(c.at) < laneResourceTTL {
			out[t] = c.names
		} else if !slices.Contains(stale, t) {
			stale = append(stale, t)
		}
	}
	s.mu.Unlock()
	for _, t := range stale {
		names, err := read(t)
		if err != nil {
			names = nil
		}
		out[t] = names
		s.mu.Lock()
		s.laneRes[t] = laneResources{names: names, at: now}
		s.mu.Unlock()
	}
	return out
}

// resourceConflictLocked names a running lane whose task shares one of
// res, and the shared resource, or "" if none does.
func (s *coordinatorExec) resourceConflictLocked(task string, res []string) (owner, shared string) {
	for _, l := range s.lanes {
		if l.task == task {
			continue
		}
		for _, r := range l.resources {
			if slices.ContainsFunc(res, func(x string) bool { return strings.EqualFold(x, r) }) {
				return l.task, r
			}
		}
	}
	return "", ""
}

// waitingTasks are the tasks of queued delegations that have no lane.
func (s *coordinatorExec) waitingTasks() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, id := range s.queue {
		if t := s.queueTask[id]; t != "" && s.lanes[t] == nil && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}
