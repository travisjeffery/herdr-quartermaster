package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// MergeConfig is [merge] in config.toml.
type MergeConfig struct {
	// SelfMergeRepos lists "owner/name" repositories (case-insensitive) where
	// the operator's own PRs may merge without an independent current-head
	// approval, but only while GitHub requires no approving review on the base
	// branch. Every other readiness requirement still applies. Empty (the
	// default) keeps the approval floor everywhere.
	SelfMergeRepos []string `toml:"self_merge_repos"`
}

var (
	ownerNameRE = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
	// selfMergePRURL is anchored: only a canonical PR URL names its repo.
	selfMergePRURL = regexp.MustCompile(`^https://github\.com/([\w.-]+/[\w.-]+)/pull/\d+$`)
)

func (c Config) validateMerge() error {
	for _, r := range c.Merge.SelfMergeRepos {
		if !ownerNameRE.MatchString(r) {
			return fmt.Errorf("[merge] self_merge_repos entry %q is not owner/name", r)
		}
	}
	return nil
}

// selfMergeRepo reports whether the PR at url belongs to a repository listed
// in [merge] self_merge_repos.
func (c Config) selfMergeRepo(url string) bool {
	m := selfMergePRURL.FindStringSubmatch(url)
	if m == nil {
		return false
	}
	for _, r := range c.Merge.SelfMergeRepos {
		if strings.EqualFold(r, m[1]) {
			return true
		}
	}
	return false
}

// MergePolicy records task permission separately from GitHub requirements and
// review evidence. The only waiver of the current-head approval floor is
// SelfMerge, set from the operator's own [merge] self_merge_repos, and
// selfMergeExempt narrows it further to the operator's own PRs on bases where
// GitHub requires no approving review. A task can never lower the floor.
// This is advisory task scoping, not a security boundary against forged notes.
type MergePolicy struct {
	Allowed bool
	Reason  string
	// SelfMerge: the PR's repository is listed in [merge] self_merge_repos.
	SelfMerge bool
}

func mergeTaskPolicy(cfg Config, b Task, pr PR, authorized bool) MergePolicy {
	p := mergeTaskPermission(cfg, b, pr, authorized)
	p.SelfMerge = cfg.selfMergeRepo(pr.URL)
	return p
}

func mergeTaskPermission(cfg Config, b Task, pr PR, authorized bool) MergePolicy {
	if b.ID == "" || b.Status != StatusInProgress {
		return MergePolicy{Reason: "task is not in progress"}
	}
	if !onTaskBranch(cfg.BranchPrefix, pr.Head, b) && !slices.Contains(NotedPRs(b.Notes), pr.URL) {
		return MergePolicy{Reason: "PR is not associated with this task"}
	}
	if !authorized {
		return MergePolicy{Reason: "task merge authorization unavailable"}
	}
	return MergePolicy{Allowed: true}
}

// mergePlanPolicy additionally recognizes a live, explicit approval of this
// exact plan as an answer to an older needs_me hold. It cannot waive blocked
// or closed state, a newer hold, ownership, or any GitHub/review prerequisite.
// The executor alone supplies approval after reading its durable journal.
func mergePlanPolicy(cfg Config, b Task, pr PR, approval planEvent) MergePolicy {
	if b.Status == StatusNeedsMe && cfg.isOperator(approval.By) && !approval.At.Before(b.UpdatedAt) {
		b.Status = StatusInProgress
	}
	return mergeTaskPolicy(cfg, b, pr, true)
}

// tickerMergePolicy is a read-only advisory check. The executor independently
// rechecks the plan's digest approval, level and budget immediately before an
// action. GitHub mergeability never substitutes for that authorization.
func tickerMergePolicy(cfg Config, b Task, pr PR) MergePolicy {
	class, err := cfg.actionClass(b, "merge", "", "")
	if m := prURL.FindStringSubmatch(pr.URL); m != nil {
		_, name, _ := strings.Cut(m[1], "/")
		class = max(class, cfg.Autonomy.MergeClass[name])
	}
	level, _ := cfg.taskLevel(b, autonomyStopped())
	return mergeTaskPolicy(cfg, b, pr, err == nil && level >= class)
}
