package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

// First-class chained implement -> rollout-to-target workflow.
//
// An implementer task can attach a dependent worktree-free role:rollout task
// carrying a rollout-target:<target> label and a `blocks` dependency on the
// implementer task (either via `quartermaster dispatch <task> --rollout-target
// <target>` or `quartermaster rollout chain <task> --target <target>`).
//
// Crucially, the rollout task shares the implementer's parent (if any) rather
// than being parented under the implementer task itself, so the implementer
// has OpenChildren == 0, transitions to merged when its PR merges, and closes
// cleanly — which immediately unblocks the rollout task.
//
// Dispatching a targeted role:rollout task (manually, via ticker auto-dispatch
// on unblock, or via inbox-runner) enforces:
//   max(dispatchClass(b), cfg.Autonomy.targetClass(target))
// so a configured [autonomy] dev target is Class 5 (auto-dispatches at L5+),
// other non-prod targets are Class 6 (L6+), and production or unmatched
// targets fail closed at Class 7 (L7+).

var errRolloutChain = errors.New("rollout chain")

// dispatchAutonomyClass computes the impact class for dispatching task b with
// role. The base dispatch class is 3 (classHousekeeping) when b carries next or
// a schedule:<name> label, and 5 (classUnselectedDispatch) otherwise. A
// role:rollout task carrying rollout-target:<target> takes at least the
// target's rollout class (5 for configured [autonomy] dev, 6 for other
// non-prod, 7 for prod or when prod patterns are unset).
func (c Config) dispatchAutonomyClass(b Task, role EffectiveRole) (int, string, error) {
	base := dispatchClass(b)
	target, err := rolloutTarget(b)
	if err != nil {
		return 0, "", err
	}
	if role.Name == roleRollout && target != "" {
		return max(base, c.Autonomy.targetClass(target)), target, nil
	}
	return base, target, nil
}

// enforceDispatch enforces the autonomy dial and hourly budget for dispatching
// task b with role.
func (c Config) enforceDispatch(b Task, role EffectiveRole, by string) (string, error) {
	cls, target, err := c.dispatchAutonomyClass(b, role)
	if err != nil {
		return "", err
	}
	if c.isOperator(by) {
		return "", nil
	}
	what := "dispatch"
	if role.Name == roleRollout && target != "" {
		what = fmt.Sprintf("rollout dispatch (%s)", target)
	}
	prefix, _, err := c.enforceAtClass(b, "dispatch", what, cls, by)
	return prefix, err
}

// enforceRolloutDispatch enforces the target-aware autonomy dial and budget for
// dispatching a chained role:rollout task targeting target.
func (c Config) enforceRolloutDispatch(b Task, target, by string) (string, int, error) {
	if err := validateRolloutTarget(target); err != nil {
		return "", 0, err
	}
	cls := max(dispatchClass(b), c.Autonomy.targetClass(target))
	if c.isOperator(by) {
		return "", cls, nil
	}
	what := fmt.Sprintf("chained rollout dispatch (%s)", target)
	return c.enforceAtClass(b, "dispatch", what, cls, by)
}

func (c Config) enforceAtClass(b Task, action, what string, class int, by string) (string, int, error) {
	if c.isOperator(by) {
		return "", class, nil
	}
	now := time.Now()
	lvl, why, state, stopped, stateErr := c.taskAutonomy(b, now)
	var schedAllow string
	prefix, err := c.allow(b.ID, by, what, class, lvl, why)
	if err != nil {
		// Only grant schedule allow_actions when the effective class was not
		// elevated above the action's base class (e.g. a rollout target or
		// autoresearch spend elevating "dispatch" above class 3).
		if baseClass, known := actionClasses[action]; known && class <= baseClass {
			if name, ok := c.scheduleAllowsAction(b, action, class, state, stopped, stateErr); ok {
				schedAllow = name
				prefix = fmt.Sprintf("AUTO: [%s L%d C%d] [schedule:%s allow_actions]", by, lvl, class, name)
				err = nil
			} else if why == "" {
				if extraWhy := c.scheduleAllowDenyReason(b, action, class, state, stopped, stateErr); extraWhy != "" {
					_, err = c.allow(b.ID, by, what, class, lvl, extraWhy)
				}
			}
		}
		if err != nil {
			return "", class, err
		}
	}
	recs, err := readJournal(now.Add(-budgetWindow))
	if err != nil {
		return "", class, err
	}
	if spent := budgetSpent(c.Autonomy.Budget, recs, b.ID, class, action); spent != "" {
		op := c.operatorName()
		return "", class, fmt.Errorf("%w: %s; ask %s, and on their go rerun with --by %s", errNotAutonomous, spent, op, op)
	}
	text := "by " + by
	if schedAllow != "" {
		text = fmt.Sprintf("by %s (schedule:%s allow_actions)", by, schedAllow)
	}
	if err := appendJournal(journalRecord{At: now, Kind: journalCheck, Task: b.ID, Class: class, Action: action, Pass: true, Text: text}); err != nil {
		return "", class, err
	}
	return prefix, class, nil
}

// isChainedRolloutTask reports whether b resolves cleanly to role:rollout and
// carries a valid rollout-target:<target> label.
func isChainedRolloutTask(cfg Config, b Task) (string, bool, error) {
	role, err := cfg.resolveRoleForTask(b, "")
	if err != nil {
		return "", false, err
	}
	if role.Name != roleRollout {
		return "", false, nil
	}
	target, err := rolloutTarget(b)
	if err != nil {
		return "", false, err
	}
	if target == "" {
		return "", false, nil
	}
	return target, true, nil
}

// RolloutChainOpts configures creating or reusing a dependent role:rollout task
// blocked on an implementer task.
type RolloutChainOpts struct {
	Target     string
	Title      string
	Acceptance []string
	By         string
	// SkipEnforce skips the class-3 task-creation autonomy check when the
	// caller already enforced and journaled a higher/matching check (e.g.
	// `dispatch --rollout-target`).
	SkipEnforce bool
}

// RolloutChainResult describes the chained implement -> rollout task pair.
type RolloutChainResult struct {
	ImplTask    string `json:"impl_bead"`    // compat: phase B (#434)
	RolloutTask string `json:"rollout_bead"` // compat: phase B (#434)
	Target      string `json:"target"`
	TargetClass int    `json:"target_class"`
	Created     bool   `json:"created"`
	Message     string `json:"message"`
}

type rolloutChainEnv struct {
	show       func(id string) (Task, error)
	nonClosed  func() ([]Task, error)
	createTask func(opts TaskCreateOpts) (Task, error)
	note       func(id, text string) error
	enforce    func(b Task, action, by string) (string, error)
}

func liveRolloutChainEnv(cfg Config) rolloutChainEnv {
	bd := Tasks{}
	return rolloutChainEnv{
		show:       bd.Show,
		nonClosed:  bd.NonClosed,
		createTask: bd.Create,
		note:       bd.Note,
		enforce: func(b Task, action, by string) (string, error) {
			// Creating a chained rollout task is Class 3 task-state housekeeping
			// on the implementer task; the rollout task itself is gated at its
			// target's class when dispatched.
			prefix, _, err := cfg.enforceAtClass(b, action, "rollout chain", classHousekeeping, by)
			return prefix, err
		},
	}
}

func taskBlockedBy(b Task, depID string) bool {
	for _, d := range b.Dependencies {
		if d.Type == "blocks" && d.DependsOn == depID {
			return true
		}
	}
	return false
}

// findChainedRollout returns an existing non-closed role:rollout task blocked
// by implID for target, if one already exists.
func findChainedRollout(cfg Config, all []Task, implID, target string) (Task, bool) {
	for _, b := range all {
		if b.Status == StatusClosed || b.ID == implID {
			continue
		}
		if !taskBlockedBy(b, implID) {
			continue
		}
		t, ok, err := isChainedRolloutTask(cfg, b)
		if err == nil && ok && t == target {
			return b, true
		}
	}
	return Task{}, false
}

// chainRolloutTask idempotently attaches a worktree-free role:rollout task
// targeting opts.Target and blocked on implID.
func chainRolloutTask(cfg Config, env rolloutChainEnv, implID string, opts RolloutChainOpts) (RolloutChainResult, error) {
	target := strings.TrimSpace(opts.Target)
	if err := validateRolloutTarget(target); err != nil {
		return RolloutChainResult{}, fmt.Errorf("%w: %v", errRolloutChain, err)
	}
	if env.show == nil {
		return RolloutChainResult{}, fmt.Errorf("%w: task lookup unavailable", errRolloutChain)
	}
	impl, err := env.show(implID)
	if err != nil {
		return RolloutChainResult{}, err
	}
	if impl.Status == StatusClosed {
		return RolloutChainResult{}, fmt.Errorf("%w: %s is already closed", errRolloutChain, implID)
	}
	if role, err := cfg.resolveRoleForTask(impl, ""); err != nil {
		return RolloutChainResult{}, err
	} else if role.Name != roleImplementer {
		return RolloutChainResult{}, fmt.Errorf("%w: %s has role %q; rollout chaining attaches to an implementer task", errRolloutChain, implID, role.Name)
	}

	targetCls := max(classUnselectedDispatch, cfg.Autonomy.targetClass(target))
	if env.nonClosed != nil {
		if all, err := env.nonClosed(); err == nil {
			if existing, ok := findChainedRollout(cfg, all, implID, target); ok {
				return RolloutChainResult{
					ImplTask:    implID,
					RolloutTask: existing.ID,
					Target:      target,
					TargetClass: targetCls,
					Created:     false,
					Message:     fmt.Sprintf("reused existing chained rollout task %s for %s (target %s, class %d)", existing.ID, implID, target, targetCls),
				}, nil
			}
		}
	}

	by := strings.TrimSpace(opts.By)
	if by == "" {
		by = "coordinator"
	}
	if !opts.SkipEnforce && env.enforce != nil && !cfg.isOperator(by) {
		if _, err := env.enforce(impl, "dispatch", by); err != nil {
			return RolloutChainResult{}, err
		}
	}
	if env.createTask == nil {
		return RolloutChainResult{}, fmt.Errorf("%w: task creation unavailable", errRolloutChain)
	}

	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = fmt.Sprintf("Rollout %s to %s", shortTitle(impl.Title, 48), target)
	}
	labels := []string{roleLabel + roleRollout, rolloutTargetLabel + target}
	if repoName, ok := cfg.repoName(impl); ok && repoName != "" {
		labels = append(labels, repoLabel+repoName)
	}
	// Parent under impl.Parent (sibling) rather than impl.ID so impl keeps
	// OpenChildren == 0 and closes cleanly when its PR merges.
	created, err := env.createTask(TaskCreateOpts{
		Title:       title,
		Type:        "task",
		Priority:    impl.Priority,
		Parent:      impl.Parent,
		Labels:      labels,
		BlockedBy:   []string{impl.ID},
		Description: buildChainedRolloutDescription(impl, target, opts.Acceptance),
	})
	if err != nil {
		return RolloutChainResult{}, fmt.Errorf("create chained rollout task for %s: %w", implID, err)
	}

	if env.note != nil {
		_ = env.note(impl.ID, fmt.Sprintf("CHAINED ROLLOUT: %s (role:rollout, target=%s, class=%d) blocked on %s; auto-dispatches once %s closes within the autonomy dial",
			created.ID, target, targetCls, impl.ID, impl.ID))
	}
	return RolloutChainResult{
		ImplTask:    impl.ID,
		RolloutTask: created.ID,
		Target:      target,
		TargetClass: targetCls,
		Created:     true,
		Message:     fmt.Sprintf("chained rollout task %s (target %s, class %d) blocked on %s", created.ID, target, targetCls, impl.ID),
	}, nil
}

func buildChainedRolloutDescription(impl Task, target string, extraAcceptance []string) string {
	var s strings.Builder
	fmt.Fprintf(&s, "Post-merge rollout and live verification for upstream implementer task `%s` (%s) targeting `%s`.\n\n", impl.ID, impl.Title, target)
	s.WriteString("## Steps\n\n")
	fmt.Fprintf(&s, "1. Confirm `%s` merged and inspect its merged PR / commit SHA from task notes.\n", impl.ID)
	s.WriteString("2. Add the `rolling-out` label and record all post-merge build/deploy workflow run URLs in `quartermaster task note`.\n")
	fmt.Fprintf(&s, "3. Run `quartermaster autonomy check <this-task> --action rollout --target %s` (and `quartermaster gate plan --target %s` for any IaC preview) before applying or deploying.\n", target, target)
	fmt.Fprintf(&s, "4. Verify live health and behavior on `%s` against the acceptance criteria below, then close via `quartermaster close`.\n\n", target)
	s.WriteString("## Acceptance\n\n")
	if len(extraAcceptance) > 0 {
		for _, a := range extraAcceptance {
			if a = strings.TrimSpace(a); a != "" {
				fmt.Fprintf(&s, "- %s\n", a)
			}
		}
	} else {
		fmt.Fprintf(&s, "- Upstream change from `%s` is merged and rolled out to `%s`\n", impl.ID, target)
		s.WriteString("- Post-merge build and deploy workflow run(s) completed green with run URL(s) noted\n")
		fmt.Fprintf(&s, "- Live verification on `%s` passed with observed evidence recorded before closing\n", target)
	}
	return s.String()
}

// rolloutChainStatusRow summarizes one chained rollout task for CLI status.
type rolloutChainStatusRow struct {
	Task        string   `json:"bead"` // compat: phase B (#434)
	Status      string   `json:"status"`
	Target      string   `json:"target"`
	TargetClass int      `json:"target_class"`
	Level       int      `json:"level"`
	AutoAllowed bool     `json:"auto_allowed"`
	BlockedBy   []string `json:"blocked_by,omitempty"`
	Title       string   `json:"title"`
}

func buildRolloutStatus(cfg Config, all []Task, filterID string) []rolloutChainStatusRow {
	nonClosed := make(map[string]bool, len(all))
	for _, b := range all {
		if b.Status != StatusClosed {
			nonClosed[b.ID] = true
		}
	}
	stopped := autonomyStopped()
	var rows []rolloutChainStatusRow
	for _, b := range all {
		if b.Status == StatusClosed {
			continue
		}
		target, ok, err := isChainedRolloutTask(cfg, b)
		if err != nil || !ok {
			continue
		}
		var blockers []string
		for _, d := range b.Dependencies {
			if d.Type == "blocks" && d.DependsOn != "" && nonClosed[d.DependsOn] && !slices.Contains(blockers, d.DependsOn) {
				blockers = append(blockers, d.DependsOn)
			}
		}
		sort.Strings(blockers)
		if filterID != "" && b.ID != filterID && !taskBlockedBy(b, filterID) {
			continue
		}
		cls := max(dispatchClass(b), cfg.Autonomy.targetClass(target))
		lvl, _ := cfg.taskLevel(b, stopped)
		rows = append(rows, rolloutChainStatusRow{
			Task:        b.ID,
			Status:      b.Status,
			Target:      target,
			TargetClass: cls,
			Level:       lvl,
			AutoAllowed: cls <= lvl,
			BlockedBy:   blockers,
			Title:       b.Title,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Task < rows[j].Task })
	return rows
}

const rolloutUsage = `usage:
  quartermaster rollout chain <impl-task> --target <env|stack> [--title "..."] [--acceptance "..."]... [--by WHO] [--json]
  quartermaster rollout status [<task>] [--json]`

func rolloutCmd(cfg Config, env rolloutChainEnv, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(rolloutUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "chain":
		fs := flag.NewFlagSet("rollout chain", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		target := fs.String("target", "", "rollout target environment or stack (e.g. dev, latest, staging)")
		title := fs.String("title", "", "optional custom rollout task title")
		var acceptance stringListFlag
		fs.Var(&acceptance, "acceptance", "custom acceptance criterion (repeatable)")
		by := fs.String("by", "coordinator", "who decided (coordinator, inbox-runner, human)")
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, rolloutUsage)
		}
		if len(pos) != 1 || *target == "" {
			return errors.New(rolloutUsage)
		}
		res, err := chainRolloutTask(cfg, env, pos[0], RolloutChainOpts{
			Target:     *target,
			Title:      *title,
			Acceptance: acceptance,
			By:         *by,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return writePrettyJSON(out, res)
		}
		fmt.Fprintln(out, res.Message)
		return nil

	case "status":
		fs := flag.NewFlagSet("rollout status", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		asJSON := fs.Bool("json", false, "emit JSON output")
		pos, err := interspersed(fs, rest)
		if err != nil {
			return fmt.Errorf("%v\n%s", err, rolloutUsage)
		}
		if len(pos) > 1 {
			return errors.New(rolloutUsage)
		}
		if env.nonClosed == nil {
			return fmt.Errorf("%w: task list unavailable", errRolloutChain)
		}
		all, err := env.nonClosed()
		if err != nil {
			return err
		}
		filter := ""
		if len(pos) == 1 {
			filter = pos[0]
		}
		rows := buildRolloutStatus(cfg, all, filter)
		if *asJSON {
			if rows == nil {
				rows = []rolloutChainStatusRow{}
			}
			return writePrettyJSON(out, rows)
		}
		if len(rows) == 0 {
			fmt.Fprintln(out, "(no chained rollout tasks)")
			return nil
		}
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TASK\tSTATUS\tTARGET\tCLASS\tLEVEL\tAUTO\tBLOCKED_BY\tTITLE")
		for _, r := range rows {
			auto := "no"
			if r.AutoAllowed {
				auto = "yes"
			}
			blk := "-"
			if len(r.BlockedBy) > 0 {
				blk = strings.Join(r.BlockedBy, ",")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\tC%d\tL%d\t%s\t%s\t%s\n",
				r.Task, r.Status, r.Target, r.TargetClass, r.Level, auto, blk, shortTitle(r.Title, 50))
		}
		return tw.Flush()

	default:
		return fmt.Errorf("unknown rollout command %q\n%s", sub, rolloutUsage)
	}
}

// `quartermaster rollout`, documented in main.go's usage text.
func init() {
	registerCommand(registeredCommand{Name: "rollout", documented: true, Run: func(env commandEnv, args []string) error {
		return rolloutCmd(env.Cfg, liveRolloutChainEnv(env.Cfg), args, env.Stdout)
	}})
}
