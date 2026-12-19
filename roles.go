package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
)

const (
	roleImplementer  = "implementer"
	roleReviewer     = "reviewer"
	roleInvestigator = "investigator"
	roleRollout      = "rollout"

	roleLabel           = "role:"
	rolloutTargetLabel  = "rollout-target:"
	reviewRequiredLabel = "review:required"

	effortLow     = "low"
	effortMedium  = "medium"
	effortHigh    = "high"
	effortInherit = "inherit"
)

var (
	builtinRoleOrder = []string{
		roleImplementer,
		roleReviewer,
		roleInvestigator,
		roleRollout,
		roleAutoresearch,
	}
	validBriefTemplates = []string{
		roleImplementer,
		roleReviewer,
		roleInvestigator,
		roleRollout,
		roleAutoresearch,
	}
	roleNameRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	thinkingTokenRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	rolloutTargetRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)
)

// RoleConfig is one [roles.<name>] table in config.toml. It overrides a
// built-in preset (implementer, reviewer, investigator, rollout) or defines a
// custom worker role.
type RoleConfig struct {
	// Worktree controls whether dispatch creates a git worktree and branch.
	// Unset defaults to true for implementer and custom roles, false for
	// built-in reviewer, investigator, and rollout presets.
	Worktree *bool `toml:"worktree"`
	// Agent optionally overrides the worker agent kind
	// (claude, codex, muse, pi, agy, or auto).
	Agent string `toml:"agent"`
	// Model optionally overrides the model flag (--model) passed to the
	// worker CLI.
	Model string `toml:"model"`
	// Thinking optionally overrides the thinking/effort flag passed to the
	// worker CLI (--thinking for pi, --effort for claude/agy,
	// --reasoning-effort for muse, --config model_reasoning_effort=... for codex).
	// Set to "inherit" to clear a role's calibrated default and defer to
	// [agents.<kind>] args or the CLI's own default.
	Thinking string `toml:"thinking"`
	// Effort is an alias for Thinking; set at most one of effort or thinking.
	Effort string `toml:"effort"`
	// Args appends extra CLI arguments to the worker launch args.
	Args []string `toml:"args"`
	// ExcludeTools appends tool names or patterns to pi's --exclude-tools
	// comma list without dropping base [agents.pi] exclusions.
	ExcludeTools []string `toml:"exclude_tools"`
	// Brief selects the brief template: "implementer", "reviewer",
	// "investigator", or "rollout". Defaults to the role name if built-in,
	// else "implementer".
	Brief string `toml:"brief"`
	// Instructions is inline text appended to the role brief.
	Instructions string `toml:"instructions"`
	// InstructionsFile is a file path (~-expanded) whose contents are
	// appended to the role brief.
	InstructionsFile string `toml:"instructions_file"`
}

// EffectiveRole is the resolved configuration for a worker role after merging
// built-in defaults and [roles.<name>] overrides.
type EffectiveRole struct {
	Name             string   `json:"name"`
	Worktree         bool     `json:"worktree"`
	Agent            string   `json:"agent,omitempty"`
	Model            string   `json:"model,omitempty"`
	Thinking         string   `json:"thinking,omitempty"`
	Args             []string `json:"args,omitempty"`
	ExcludeTools     []string `json:"exclude_tools,omitempty"`
	Brief            string   `json:"brief"`
	Instructions     string   `json:"instructions,omitempty"`
	InstructionsFile string   `json:"instructions_file,omitempty"`
	Custom           bool     `json:"custom"`
	Configured       bool     `json:"configured,omitempty"`
}

func isBuiltinRole(name string) bool {
	return slices.Contains(builtinRoleOrder, name)
}

func isValidBriefTemplate(name string) bool {
	return slices.Contains(validBriefTemplates, name)
}

func hasRoleToken(name string, tokens ...string) bool {
	if name == "" {
		return false
	}
	parts := strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' })
	for _, part := range parts {
		if slices.Contains(tokens, part) {
			return true
		}
	}
	return false
}

// defaultRoleThinking returns the calibrated default thinking/effort preset for
// a role when [roles.<name>] sets neither thinking nor effort:
//   - high for reviewer, autoresearch, [review] security_role, and security-* roles
//   - medium for investigator
//   - low for rollout and mechanical/housekeeping roles (housekeeping, chore, cleanup)
//   - "" for implementer and generic custom roles (inherits agent/router default)
func defaultRoleThinking(name, brief, securityRole string) string {
	if name != "" && (name == securityRole || hasRoleToken(name, "security")) {
		return effortHigh
	}
	switch brief {
	case roleReviewer, roleAutoresearch:
		return effortHigh
	case roleInvestigator:
		return effortMedium
	case roleRollout:
		return effortLow
	}
	if hasRoleToken(name, "housekeeping", "chore", "cleanup") {
		return effortLow
	}
	return ""
}

// resolveThinkingPair extracts the effective thinking/effort value from a
// thinking/effort alias pair. "inherit" marks the pair as explicitly set to ""
// so callers clear any built-in preset and defer to agent/CLI defaults.
func resolveThinkingPair(thinking, effort string) (val string, set bool) {
	raw := thinking
	if effort != "" {
		raw = effort
	}
	if raw == "" {
		return "", false
	}
	if raw == effortInherit {
		return "", true
	}
	return raw, true
}

// validateThinkingPair validates an optional thinking/effort alias pair,
// failing closed when both fields are set, when the token is malformed, or when
// kind is "pi" and the level is outside piThinkingLevels (excluding "inherit").
func validateThinkingPair(scope, kind, thinkingField, thinking, effortField, effort string) (val string, set bool, err error) {
	if thinking != "" && effort != "" {
		return "", false, fmt.Errorf("%s set at most one of %s or %s", scope, thinkingField, effortField)
	}
	field := thinkingField
	raw := thinking
	if effort != "" {
		field = effortField
		raw = effort
	}
	if raw == "" {
		return "", false, nil
	}
	if raw == effortInherit {
		return "", true, nil
	}
	if !thinkingTokenRE.MatchString(raw) {
		return "", false, fmt.Errorf("%s invalid %s %q (want lowercase letters, digits, '-' or '_')", scope, field, raw)
	}
	if kind == "pi" && !isValidPiThinkingLevel(raw) {
		return "", false, fmt.Errorf("%s invalid pi %s level %q (want %s or %s)", scope, field, raw, strings.Join(piThinkingLevels, ", "), effortInherit)
	}
	return raw, true, nil
}

func builtinRolePreset(name string) EffectiveRole {
	switch name {
	case roleReviewer:
		return EffectiveRole{Name: roleReviewer, Worktree: false, Thinking: effortHigh, Brief: roleReviewer}
	case roleInvestigator:
		return EffectiveRole{Name: roleInvestigator, Worktree: false, Thinking: effortMedium, Brief: roleInvestigator}
	case roleRollout:
		return EffectiveRole{Name: roleRollout, Worktree: false, Thinking: effortLow, Brief: roleRollout}
	case roleAutoresearch:
		return EffectiveRole{Name: roleAutoresearch, Worktree: true, Agent: "pi", Thinking: effortHigh, Brief: roleAutoresearch}
	default:
		return EffectiveRole{Name: roleImplementer, Worktree: true, Brief: roleImplementer}
	}
}

func validateRoleConfig(name string, r RoleConfig) error {
	if !roleNameRE.MatchString(name) {
		return fmt.Errorf("[roles.%s] invalid role name (must match ^[a-z0-9][a-z0-9_-]*$)", name)
	}
	if r.Agent != "" && r.Agent != "auto" && !validKinds[r.Agent] {
		return fmt.Errorf("[roles.%s] unknown agent %q (%s)", name, r.Agent, kindList("auto"))
	}
	if r.Brief != "" && !isValidBriefTemplate(r.Brief) {
		return fmt.Errorf("[roles.%s] unknown brief %q (want %s)", name, r.Brief, strings.Join(validBriefTemplates, ", "))
	}
	if r.Model != "" && (strings.TrimSpace(r.Model) != r.Model || strings.ContainsAny(r.Model, " \t\r\n")) {
		return fmt.Errorf("[roles.%s] invalid model %q (must not contain whitespace)", name, r.Model)
	}
	effAgent := r.Agent
	if effAgent == "" && isBuiltinRole(name) {
		effAgent = builtinRolePreset(name).Agent
	}
	if _, _, err := validateThinkingPair(fmt.Sprintf("[roles.%s]", name), effAgent, "thinking", r.Thinking, "effort", r.Effort); err != nil {
		return err
	}
	for _, tool := range r.ExcludeTools {
		if tool == "" || strings.TrimSpace(tool) != tool || strings.ContainsAny(tool, ", \t\r\n") {
			return fmt.Errorf("[roles.%s] invalid exclude_tools entry %q (want one tool name or pattern without commas or whitespace)", name, tool)
		}
	}
	if r.InstructionsFile != "" && strings.TrimSpace(r.InstructionsFile) == "" {
		return fmt.Errorf("[roles.%s] instructions_file must not be whitespace-only", name)
	}
	return nil
}

// validateRoles fails closed on invalid [roles.<name>] settings at config load.
func (c Config) validateRoles() error {
	for _, name := range slices.Sorted(maps.Keys(c.Roles)) {
		if err := validateRoleConfig(name, c.Roles[name]); err != nil {
			return err
		}
	}
	return nil
}

// roleNames lists all available roles: built-in presets in canonical order,
// followed by any custom configured roles sorted alphabetically.
func (c Config) roleNames() []string {
	out := slices.Clone(builtinRoleOrder)
	for _, name := range slices.Sorted(maps.Keys(c.Roles)) {
		if !isBuiltinRole(name) {
			out = append(out, name)
		}
	}
	return out
}

func dedupeStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// resolveRole returns the effective role for name, failing closed when name is
// invalid, unknown, or misconfigured. Empty name selects the default
// implementer role.
func (c Config) resolveRole(name string) (EffectiveRole, error) {
	if name == "" {
		name = roleImplementer
	}
	if !roleNameRE.MatchString(name) {
		return EffectiveRole{}, fmt.Errorf("invalid role name %q (must match ^[a-z0-9][a-z0-9_-]*$)", name)
	}
	rc, configured := c.Roles[name]
	builtin := isBuiltinRole(name)
	if !builtin && !configured {
		return EffectiveRole{}, fmt.Errorf("unknown role %q (available: %s; run `quartermaster roles` to inspect presets)", name, strings.Join(c.roleNames(), ", "))
	}
	if configured {
		if err := validateRoleConfig(name, rc); err != nil {
			return EffectiveRole{}, err
		}
	}
	var eff EffectiveRole
	if builtin {
		eff = builtinRolePreset(name)
	} else {
		eff = EffectiveRole{
			Name:     name,
			Worktree: true,
			Brief:    roleImplementer,
			Custom:   true,
		}
	}
	eff.Configured = configured
	thinkingSet := false
	if configured {
		if rc.Worktree != nil {
			eff.Worktree = *rc.Worktree
		}
		if rc.Agent != "" {
			eff.Agent = rc.Agent
		}
		if rc.Model != "" {
			eff.Model = rc.Model
		}
		if len(rc.Args) > 0 {
			eff.Args = slices.Clone(rc.Args)
		}
		if len(rc.ExcludeTools) > 0 {
			eff.ExcludeTools = dedupeStrings(rc.ExcludeTools)
		}
		if rc.Brief != "" {
			eff.Brief = rc.Brief
		}
		if rc.Instructions != "" {
			eff.Instructions = rc.Instructions
		}
		if rc.InstructionsFile != "" {
			eff.InstructionsFile = expandHome(rc.InstructionsFile)
		}
		if rc.Thinking != "" && rc.Effort != "" {
			return EffectiveRole{}, fmt.Errorf("[roles.%s] set at most one of thinking or effort", eff.Name)
		}
		if val, set := resolveThinkingPair(rc.Thinking, rc.Effort); set {
			eff.Thinking = val
			thinkingSet = true
		}
	}
	if !thinkingSet {
		eff.Thinking = defaultRoleThinking(eff.Name, eff.Brief, c.Review.effectiveSecurityRole())
	}
	return eff, nil
}

// effectiveRoles returns every built-in and custom configured role in stable order.
func (c Config) effectiveRoles() []EffectiveRole {
	names := c.roleNames()
	out := make([]EffectiveRole, 0, len(names))
	for _, name := range names {
		if eff, err := c.resolveRole(name); err == nil {
			out = append(out, eff)
		}
	}
	return out
}

// taskRole returns the single role:<name> label on b, "" if none is present,
// or an error if b carries an empty or multiple distinct role:* labels.
func taskRole(b Task) (string, error) {
	var found []string
	for _, l := range b.Labels {
		name, ok := strings.CutPrefix(l, roleLabel)
		if !ok {
			continue
		}
		if name == "" {
			return "", fmt.Errorf("%s has an empty %s label", b.ID, roleLabel)
		}
		if !slices.Contains(found, name) {
			found = append(found, name)
		}
	}
	if len(found) > 1 {
		return "", fmt.Errorf("%s has multiple role labels (%s); keep only one", b.ID, strings.Join(found, ", "))
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return "", nil
}

// resolveRoleForTask resolves a task's role with precedence:
// explicit (--role flag) > role:<name> task label > "implementer".
// Fails closed if the task carries multiple role:* labels or if the selected
// role is invalid/unknown.
func (c Config) resolveRoleForTask(b Task, explicit string) (EffectiveRole, error) {
	labelRole, err := taskRole(b)
	if err != nil {
		return EffectiveRole{}, err
	}
	name := explicit
	if name == "" {
		name = labelRole
	}
	if name == "" {
		name = roleImplementer
	}
	eff, err := c.resolveRole(name)
	if err != nil {
		return EffectiveRole{}, err
	}
	return eff, nil
}

// setRoleLabel persists role:<name> on the task for non-default roles and
// removes any conflicting role:* labels. For the default implementer role,
// existing role:* labels are removed and no role:implementer label is added.
func setRoleLabel(bd Tasks, b Task, name string) error {
	for _, l := range b.Labels {
		r, ok := strings.CutPrefix(l, roleLabel)
		if !ok {
			continue
		}
		if r != name {
			if err := bd.SetLabel(b.ID, l, false); err != nil {
				return err
			}
		}
	}
	if name == "" || name == roleImplementer || b.HasLabel(roleLabel+name) {
		return nil
	}
	return bd.SetLabel(b.ID, roleLabel+name, true)
}

// roleTag renders a concise role tag for context output when a task carries a
// non-default role label; returns "" for default implementer tasks.
func roleTag(cfg Config, b Task) string {
	role, err := cfg.resolveRoleForTask(b, "")
	if err != nil || role.Name == roleImplementer {
		return ""
	}
	return " [role:" + role.Name + "]"
}

// validateRolloutTarget verifies that target is a safe, non-empty environment
// or stack token without whitespace.
func validateRolloutTarget(target string) error {
	if target == "" || strings.TrimSpace(target) != target || !rolloutTargetRE.MatchString(target) {
		return fmt.Errorf("invalid rollout target %q (want letters, digits, '.', '_', ':', '/', or '-' with no whitespace)", target)
	}
	return nil
}

// rolloutTarget returns the single rollout-target:<target> label on b, "" if
// none is present, or an error if b carries an empty, invalid, or multiple
// distinct rollout-target:* labels.
func rolloutTarget(b Task) (string, error) {
	var found []string
	for _, l := range b.Labels {
		target, ok := strings.CutPrefix(l, rolloutTargetLabel)
		if !ok {
			continue
		}
		if target == "" {
			return "", fmt.Errorf("%s has an empty %s label", b.ID, rolloutTargetLabel)
		}
		if err := validateRolloutTarget(target); err != nil {
			return "", fmt.Errorf("%s: %w", b.ID, err)
		}
		if !slices.Contains(found, target) {
			found = append(found, target)
		}
	}
	if len(found) > 1 {
		return "", fmt.Errorf("%s has multiple rollout target labels (%s); keep only one", b.ID, strings.Join(found, ", "))
	}
	if len(found) == 1 {
		return found[0], nil
	}
	return "", nil
}

// setRolloutTargetLabel persists rollout-target:<target> on b, removing any
// conflicting rollout-target:* labels. Empty target removes existing labels.
func setRolloutTargetLabel(bd Tasks, b Task, target string) error {
	if target != "" {
		if err := validateRolloutTarget(target); err != nil {
			return err
		}
	}
	for _, l := range b.Labels {
		cur, ok := strings.CutPrefix(l, rolloutTargetLabel)
		if !ok {
			continue
		}
		if cur != target {
			if err := bd.SetLabel(b.ID, l, false); err != nil {
				return err
			}
		}
	}
	if target == "" || b.HasLabel(rolloutTargetLabel+target) {
		return nil
	}
	return bd.SetLabel(b.ID, rolloutTargetLabel+target, true)
}

// rolloutTargetTag renders a concise target tag for context output when a task
// carries a valid rollout-target:<target> label.
func rolloutTargetTag(b Task) string {
	target, err := rolloutTarget(b)
	if err != nil || target == "" {
		return ""
	}
	return " [target:" + target + "]"
}

// unknownRoles surfaces invalid or duplicate role:* or rollout-target:* labels
// as context warnings.
func unknownRoles(cfg Config, threads []Thread, taskLists ...[]Task) []string {
	tasks := make([]Task, 0, len(threads))
	for _, t := range threads {
		tasks = append(tasks, t.Task)
	}
	for _, l := range taskLists {
		tasks = append(tasks, l...)
	}
	seenRole := map[string]bool{}
	seenTarget := map[string]bool{}
	var out []string
	for _, b := range tasks {
		if !seenRole[b.ID] {
			if _, err := cfg.resolveRoleForTask(b, ""); err != nil {
				seenRole[b.ID] = true
				out = append(out, err.Error()+".")
			}
		}
		if !seenTarget[b.ID] {
			if _, err := rolloutTarget(b); err != nil {
				seenTarget[b.ID] = true
				out = append(out, err.Error()+".")
			}
		}
	}
	return out
}

// workerArgs builds a worker's launch argv by starting from [agents.<kind>]
// args (and optional bypass args), applying role overrides (model, thinking,
// extra args, pi exclude_tools), and appending trailing subcommands such as
// resumeArgs.
func (c Config) workerArgs(kind string, role EffectiveRole, extra ...string) []string {
	args := applyRoleArgs(kind, c.agentArgs(kind), role)
	return append(args, extra...)
}

// applyRoleArgs merges role-level model, thinking, extra args, and pi
// exclude_tools onto base CLI args without mutating base.
func applyRoleArgs(kind string, base []string, role EffectiveRole) []string {
	args := slices.Clone(base)
	if role.Model != "" {
		args = setModelArg(kind, args, role.Model)
	}
	if role.Thinking != "" {
		args = setThinkingArg(kind, args, role.Thinking)
	}
	if len(role.Args) > 0 {
		args = append(args, role.Args...)
	}
	if kind == "pi" && len(role.ExcludeTools) > 0 {
		args = mergePiExcludeTools(args, role.ExcludeTools)
	}
	return args
}

// replaceFlagValue replaces any existing occurrences of names (as "--flag val"
// or "--flag=val") at the first occurrence with replacement, or appends
// replacement if none existed.
func replaceFlagValue(args []string, names []string, replacement []string) []string {
	match := func(tok string) (exact bool, eq bool) {
		for _, n := range names {
			if tok == n {
				return true, false
			}
			if strings.HasPrefix(tok, n+"=") {
				return false, true
			}
		}
		return false, false
	}
	out := make([]string, 0, len(args)+len(replacement))
	inserted := false
	for i := 0; i < len(args); i++ {
		exact, eq := match(args[i])
		if !exact && !eq {
			out = append(out, args[i])
			continue
		}
		if exact && i+1 < len(args) {
			i++
		}
		if !inserted {
			out = append(out, replacement...)
			inserted = true
		}
	}
	if !inserted {
		out = append(out, replacement...)
	}
	return out
}

func setModelArg(kind string, args []string, model string) []string {
	flags := []string{"--model"}
	if kind == "codex" {
		flags = []string{"--model", "-m"}
	}
	return replaceFlagValue(args, flags, []string{"--model", model})
}

func setThinkingArg(kind string, args []string, thinking string) []string {
	switch kind {
	case "pi":
		return replaceFlagValue(args, []string{"--thinking"}, []string{"--thinking", thinking})
	case "claude", "agy":
		return replaceFlagValue(args, []string{"--effort"}, []string{"--effort", thinking})
	case "muse":
		return replaceFlagValue(args, []string{"--reasoning-effort", "--effort"}, []string{"--reasoning-effort", thinking})
	case "codex":
		return setCodexReasoningEffort(args, thinking)
	default:
		return args
	}
}

func setCodexReasoningEffort(args []string, thinking string) []string {
	const prefix = "model_reasoning_effort="
	out := make([]string, 0, len(args)+2)
	inserted := false
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if (tok == "-c" || tok == "--config") && i+1 < len(args) && strings.HasPrefix(args[i+1], prefix) {
			if !inserted {
				out = append(out, "--config", prefix+thinking)
				inserted = true
			}
			i++
			continue
		}
		if rest, ok := strings.CutPrefix(tok, "--config="); ok && strings.HasPrefix(rest, prefix) {
			if !inserted {
				out = append(out, "--config", prefix+thinking)
				inserted = true
			}
			continue
		}
		if rest, ok := strings.CutPrefix(tok, "-c="); ok && strings.HasPrefix(rest, prefix) {
			if !inserted {
				out = append(out, "--config", prefix+thinking)
				inserted = true
			}
			continue
		}
		out = append(out, tok)
	}
	if !inserted {
		out = append(out, "--config", prefix+thinking)
	}
	return out
}

// mergePiExcludeTools merges extra into any existing --exclude-tools / -xt
// comma list in args, preserving base exclusions and order without duplicates.
func mergePiExcludeTools(args []string, extra []string) []string {
	var collected []string
	addList := func(raw string) {
		for _, item := range strings.Split(raw, ",") {
			if item = strings.TrimSpace(item); item != "" {
				collected = append(collected, item)
			}
		}
	}
	firstIdx := -1
	out := make([]string, 0, len(args)+2)
	for i := 0; i < len(args); i++ {
		tok := args[i]
		switch {
		case tok == "--exclude-tools" || tok == "-xt":
			if firstIdx < 0 {
				firstIdx = len(out)
				out = append(out, "--exclude-tools", "")
			}
			if i+1 < len(args) {
				addList(args[i+1])
				i++
			}
		case strings.HasPrefix(tok, "--exclude-tools="):
			if firstIdx < 0 {
				firstIdx = len(out)
				out = append(out, "--exclude-tools", "")
			}
			addList(strings.TrimPrefix(tok, "--exclude-tools="))
		case strings.HasPrefix(tok, "-xt="):
			if firstIdx < 0 {
				firstIdx = len(out)
				out = append(out, "--exclude-tools", "")
			}
			addList(strings.TrimPrefix(tok, "-xt="))
		default:
			out = append(out, tok)
		}
	}
	collected = append(collected, extra...)
	merged := dedupeStrings(collected)
	if len(merged) == 0 {
		if firstIdx >= 0 {
			return append(out[:firstIdx], out[firstIdx+2:]...)
		}
		return out
	}
	joined := strings.Join(merged, ",")
	if firstIdx >= 0 {
		out[firstIdx+1] = joined
		return out
	}
	return append(out, "--exclude-tools", joined)
}

// rolesStateDir is the parent directory for isolated worktree = false role
// working directories (<state>/roles/<task>).
func rolesStateDir() string { return filepath.Join(stateDir(), "roles") }

// roleDir returns the validated isolated working directory path for task id.
func roleDir(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) || strings.ContainsRune(id, 0) {
		return "", fmt.Errorf("invalid task id %q for role directory", id)
	}
	base := filepath.Clean(rolesStateDir())
	dir := filepath.Join(base, id)
	if filepath.Dir(dir) != base {
		return "", fmt.Errorf("invalid task id %q for role directory", id)
	}
	return dir, nil
}

// ensureRoleDir creates <state>/roles/<task> with private mode 0700.
func ensureRoleDir(id string) (string, error) {
	dir, err := roleDir(id)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// hasRoleDir reports whether <state>/roles/<task> exists as a real directory.
func hasRoleDir(id string) (string, bool) {
	dir, err := roleDir(id)
	if err != nil {
		return "", false
	}
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		return "", false
	}
	return dir, true
}

// removeRoleDir removes <state>/roles/<task> if present. Returns existed=false
// when the directory was already absent.
func removeRoleDir(id string) (string, bool, error) {
	dir, err := roleDir(id)
	if err != nil {
		return "", false, err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return dir, false, nil
		}
		return dir, false, err
	}
	if !fi.IsDir() {
		return dir, false, fmt.Errorf("refusing to remove non-directory role path %s", dir)
	}
	if filepath.Dir(filepath.Clean(dir)) != filepath.Clean(rolesStateDir()) {
		return dir, false, fmt.Errorf("refusing to remove path outside roles dir: %s", dir)
	}
	if err := os.RemoveAll(dir); err != nil {
		return dir, true, err
	}
	return dir, true, nil
}

// loadRoleInstructions loads and combines a role's inline instructions and
// instructions_file. Fails closed if an explicitly configured instructions_file
// cannot be read.
func loadRoleInstructions(role EffectiveRole) (string, error) {
	var parts []string
	if s := strings.TrimSpace(role.Instructions); s != "" {
		parts = append(parts, s)
	}
	if role.InstructionsFile != "" {
		p := expandHome(role.InstructionsFile)
		b, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("role %s instructions_file %s: %w", role.Name, p, err)
		}
		if s := strings.TrimSpace(string(b)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// briefForRole builds the initial worker prompt for role. For the default
// implementer role with worktree=true and no role-specific instructions, it
// returns the exact existing brief() output for full backward compatibility.
func briefForRole(cfg Config, b Task, role EffectiveRole, branch, workdir, repoRef, linear, globalInstructions, roleInstructions string) string {
	return briefForRoleWithForge(cfg, b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, true)
}

func briefForRoleWithForge(cfg Config, b Task, role EffectiveRole, branch, workdir, repoRef, linear, globalInstructions, roleInstructions string, useGitHub bool) string {
	briefKind := role.Brief
	switch briefKind {
	case roleReviewer:
		return reviewerBrief(cfg, b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, useGitHub)
	case roleInvestigator:
		return investigatorBrief(cfg, b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, useGitHub)
	case roleRollout:
		return rolloutBrief(cfg, b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, useGitHub)
	case roleAutoresearch:
		return autoresearchBrief(cfg, b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, useGitHub)
	default:
		return implementerBrief(cfg, b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, useGitHub)
	}
}

func implementerBrief(cfg Config, b Task, role EffectiveRole, branch, workdir, repoRef, linear, globalInstructions, roleInstructions string, useGitHub bool) string {
	var out string
	if role.Worktree {
		out = briefWithForge(cfg, b, branch, workdir, linear, globalInstructions, useGitHub)
	} else {
		// Implementer brief template explicitly configured with worktree = false.
		base := briefWithForge(cfg, b, branch, workdir, linear, globalInstructions, useGitHub)
		oldLine := fmt.Sprintf("It is already claimed for you. Worktree %s on branch %s.\n", workdir, branch)
		newLine := fmt.Sprintf("It is already claimed for you. Role: %s (worktree disabled). Working directory: %s (isolated role directory; no git worktree or branch was created).\n", role.Name, workdir)
		if repoRef != "" {
			newLine += fmt.Sprintf("Configured repository (read-only reference; do not dirty the main checkout): %s.\n", repoRef)
		}
		out = strings.Replace(base, oldLine, newLine, 1)
	}
	return appendRoleInstructions(out, role.Name, roleInstructions)
}

// roleBriefData is what the role brief templates (prompts/briefs) read.
type roleBriefData struct {
	Label, RoleName, ID, Title string
	Workdir, Branch, RepoRef   string
	Linear, Target, Kind       string
	CloseExample               string
	ExpectEnv, Authority       string
	RunningLabel               string
	Worktree, UseGitHub        bool
}

// roleBrief renders the role's brief template (prompts/briefs/<kind>.md) and
// appends the standing and role instructions.
func roleBrief(cfg Config, kind, label, closeExample string, b Task, role EffectiveRole, branch, workdir, repoRef, linear, globalInstructions, roleInstructions string, useGitHub bool) string {
	target, _ := rolloutTarget(b)
	if kind != roleRollout {
		target = ""
	}
	var s strings.Builder
	s.WriteString(renderPrompt(kind+".md", roleBriefData{
		Label: label, RoleName: role.Name, ID: b.ID, Title: b.Title,
		Workdir: workdir, Branch: branch, RepoRef: repoRef,
		Linear: linear, Target: target, Kind: kind,
		CloseExample: closeExample,
		ExpectEnv:    expectEnv, Authority: cfg.authorityBrief(b, kind, useGitHub),
		RunningLabel: autoresearchRunningLabel,
		Worktree:     role.Worktree, UseGitHub: useGitHub,
	}))
	appendInstructions(&s, role.Name, globalInstructions, roleInstructions)
	return s.String()
}

func appendInstructions(s *strings.Builder, roleName, globalInstructions, roleInstructions string) {
	if strings.TrimSpace(globalInstructions) != "" {
		s.WriteString("\nStanding instructions:\n")
		s.WriteString(strings.TrimSpace(globalInstructions))
		s.WriteString("\n")
	}
	if strings.TrimSpace(roleInstructions) != "" {
		fmt.Fprintf(s, "\nRole instructions (%s):\n%s\n", roleName, strings.TrimSpace(roleInstructions))
	}
}

func appendRoleInstructions(base, roleName, roleInstructions string) string {
	if strings.TrimSpace(roleInstructions) == "" {
		return base
	}
	return base + fmt.Sprintf("\nRole instructions (%s):\n%s\n", roleName, strings.TrimSpace(roleInstructions))
}

func reviewerBrief(cfg Config, b Task, role EffectiveRole, branch, workdir, repoRef, linear, globalInstructions, roleInstructions string, useGitHub bool) string {
	return roleBrief(cfg, roleReviewer, "reviewer", "<head SHA reviewed, verdict, and evidence>", b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, useGitHub)
}

func investigatorBrief(cfg Config, b Task, role EffectiveRole, branch, workdir, repoRef, linear, globalInstructions, roleInstructions string, useGitHub bool) string {
	return roleBrief(cfg, roleInvestigator, "investigator", "<root cause or findings summary and evidence>", b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, useGitHub)
}

func rolloutBrief(cfg Config, b Task, role EffectiveRole, branch, workdir, repoRef, linear, globalInstructions, roleInstructions string, useGitHub bool) string {
	return roleBrief(cfg, roleRollout, "rollout", "<what rolled out and how live health and acceptance criteria were verified>", b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, useGitHub)
}

func autoresearchBrief(cfg Config, b Task, role EffectiveRole, branch, workdir, repoRef, linear, globalInstructions, roleInstructions string, useGitHub bool) string {
	return roleBrief(cfg, roleAutoresearch, "autoresearch", "", b, role, branch, workdir, repoRef, linear, globalInstructions, roleInstructions, useGitHub)
}

// rolesCmd implements `quartermaster roles [--json]`: read-only view of all
// built-in and configured roles with their effective settings.
func rolesCmd(cfg Config, pos []string, asJSON bool, out io.Writer) error {
	if len(pos) > 0 {
		return errors.New("usage: quartermaster roles [--json]")
	}
	roles := cfg.effectiveRoles()
	if asJSON {
		b, err := json.MarshalIndent(roles, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "%s\n", b)
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ROLE\tWORKTREE\tAGENT\tMODEL\tTHINKING\tBRIEF\tEXCLUDE_TOOLS\tCUSTOM")
	for _, r := range roles {
		exclude := "-"
		if len(r.ExcludeTools) > 0 {
			exclude = strings.Join(r.ExcludeTools, ",")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Name,
			strconv.FormatBool(r.Worktree),
			orDash(r.Agent),
			orDash(r.Model),
			orDash(r.Thinking),
			r.Brief,
			exclude,
			strconv.FormatBool(r.Custom),
		)
	}
	return tw.Flush()
}
