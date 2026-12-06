package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// `quartermaster work`: strictly read-only unified run inspection over the
// existing delegation and job stores (workrun.go).
//
// Read-only `work get|list|wait` invocations are allowlisted in main.go before
// migrateDirs() so they never rename or symlink legacy directories and work on
// repo-less hosts without mutating state, while strictly enforcing
// layer2OperatorFence and leaving `quartermaster run -- <tool>` untouched.

const workWaitDefaultTimeout = 10 * time.Minute

func init() {
	registerCommand(registeredCommand{
		Name:  "work",
		Usage: "get|list|wait ...   read-only unified run inspection (quartermaster work help)",
		Run:   func(env commandEnv, args []string) error { return workCmd(liveWorkCmdEnv(env), args) },
	})
}

const workUsage = `usage:
  quartermaster work get <id> [--json]
  quartermaster work list [--bead B] [--state S] [--kind goal|verb] [--active] [--limit N] [--json]
  quartermaster work wait <id> [--timeout D] [--json]

Strictly read-only unified inspection over the delegation (goal) and job (verb)
stores. Accepts canonical run IDs (run-g-<12hex>, run-v-<64hex>) or exact bare
legacy IDs (dlg-<12hex>, <64hex>); short hex prefixes exit 10 (invalid_request).

work wait preserves --wait exit codes:
  0  done
  3  blocked
  4  needs_tj
  5  canceled
  6  timeout (run continues; JSON includes "timed_out": true)
  10-15  protocol errors (10 invalid_request, 11 not_found, 14 not_authorized, 15 unavailable/corrupt_record)

Write subcommands, ANSWER, and arbitrary argv passthrough are refused.
Tool shims remain on ` + "`quartermaster run -- <tool>`" + `.
`

// isWorkInvocation reports whether argv invokes `quartermaster work ...`.
func isWorkInvocation(args []string) bool {
	return len(args) > 0 && args[0] == "work"
}

// isReadOnlyWorkSubcommand reports whether sub is one of the explicitly
// allowlisted strictly inert read-only `quartermaster work` subcommands.
func isReadOnlyWorkSubcommand(sub string) bool {
	switch sub {
	case "get", "list", "wait", "help", "-h", "--help":
		return true
	default:
		return false
	}
}

// isForbiddenWorkSubcommand reports whether sub/rest is permanently refused on
// `quartermaster work` (arbitrary argv/shell execution or verb ANSWER).
func isForbiddenWorkSubcommand(sub string, rest []string) bool {
	switch sub {
	case "--", "run", "exec", "sh", "bash":
		return true
	}
	if slices.Contains(rest, "--") {
		return true
	}
	return strings.EqualFold(sub, JobVerbAnswer) || workArgsMentionAnswer(rest)
}

// isDisabledWorkWriteSubcommand reports whether sub is a write subcommand
// intentionally disabled in the read-only CLI stage. A later write stage
// removes only the write subcommands it enables so those fall through to
// main.go's normal post-migration path while read-only and permanently
// forbidden invocations remain strictly inert.
func isDisabledWorkWriteSubcommand(sub string) bool {
	switch sub {
	case "submit", "cancel", "reply", "amend", "request-authorization":
		return true
	default:
		return false
	}
}

// isReadOnlyWorkBypass reports whether argv is a `quartermaster work`
// invocation that performs zero writes and must bypass migrateDirs() and repo
// requirements in main.go:
//   - bare `work` and allowlisted read-only subcommands (`get`, `list`,
//     `wait`, `help`, `-h`, `--help`);
//   - permanently forbidden invocations (`answer`, `run`, `exec`, `sh`, `bash`,
//     `--`, or args carrying `--` / `ANSWER`);
//   - write subcommands disabled in read-only mode and unknown subcommands,
//     which fail closed with exit 10 without mutating disk state.
func isReadOnlyWorkBypass(args []string) bool {
	if !isWorkInvocation(args) {
		return false
	}
	if len(args) == 1 {
		return true
	}
	sub, rest := args[1], args[2:]
	if isReadOnlyWorkSubcommand(sub) {
		return true
	}
	if isForbiddenWorkSubcommand(sub, rest) || isDisabledWorkWriteSubcommand(sub) {
		return true
	}
	// Unknown `work` subcommands are refused immediately with invalid_request
	// and never mutate legacy directories.
	return true
}

// runReadOnlyWorkBypass executes an allowlisted read-only `work get|list|wait`
// invocation without calling migrateDirs() and without requiring a configured
// repository, while strictly preserving layer2OperatorFence.
func runReadOnlyWorkBypass(args []string) error {
	asJSON := workWantsJSON(args[1:])
	cfg, err := loadConfig()
	if err != nil && !errors.Is(err, errNoRepo) {
		if ferr := layer2OperatorFence(cfg, os.Getenv, args); ferr != nil {
			return workFenceExit(ferr, asJSON, os.Stdout)
		}
		return qmpExit(qmpErr(qmpUnavailable, map[string]any{"reason": "invalid_config"},
			"configuration file could not be loaded"), asJSON, os.Stdout)
	}
	if err := layer2OperatorFence(cfg, os.Getenv, args); err != nil {
		return workFenceExit(err, asJSON, os.Stdout)
	}
	env := liveWorkCmdEnv(commandEnv{
		Cfg:    cfg,
		Name:   "work",
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Getenv: os.Getenv,
	})
	return workCmd(env, args[1:])
}

type workFencedError struct {
	fence error
	qmp   *qmpError
}

func (e *workFencedError) Error() string   { return e.fence.Error() }
func (e *workFencedError) Unwrap() []error { return []error{e.fence, e.qmp} }

type workWrappedExitError struct {
	exit  *exitError
	cause error
}

func (e *workWrappedExitError) Error() string   { return e.cause.Error() }
func (e *workWrappedExitError) Unwrap() []error { return []error{e.exit, e.cause} }

// workFenceExit preserves errLayer2Operator for errors.Is, maps the refusal to
// qmpNotAuthorized (exit 14), and emits pure JSON on stdout when asJSON is set.
func workFenceExit(fenceErr error, asJSON bool, w io.Writer) error {
	qe := qmpErr(qmpNotAuthorized, map[string]any{"reason": "layer2_operator_fence"}, "%s", fenceErr.Error())
	cause := &workFencedError{fence: fenceErr, qmp: qe}
	if asJSON && w != nil {
		b, merr := qe.MarshalEnvelope()
		if merr != nil {
			return errors.Join(cause, merr)
		}
		if _, werr := w.Write(append(b, '\n')); werr != nil {
			return errors.Join(cause, werr)
		}
		return &workWrappedExitError{exit: &exitError{code: qe.ExitCode()}, cause: cause}
	}
	return &workWrappedExitError{exit: &exitError{code: qe.ExitCode(), err: fenceErr}, cause: cause}
}

type workCmdEnv struct {
	Cfg      Config
	Ctx      context.Context
	StateDir string
	InboxURL string
	Getenv   func(string) string
	Stdout   io.Writer
	Now      func() time.Time
	Poll     time.Duration
}

func liveWorkCmdEnv(env commandEnv) workCmdEnv {
	return workCmdEnv{
		Cfg:    env.Cfg,
		Getenv: env.Getenv,
		Stdout: env.Stdout,
		Poll:   delegationDefaultPoll,
	}
}

func (e workCmdEnv) getenv(k string) string {
	if e.Getenv == nil {
		return ""
	}
	return e.Getenv(k)
}

func (e workCmdEnv) runOptions() (WorkRunOptions, error) {
	opts := WorkRunOptions{
		StateDir:   e.StateDir,
		Projection: WorkProjectionLocal,
		InboxURL:   e.InboxURL,
	}
	if e.Now != nil {
		opts.Now = e.Now().UTC()
	}
	layer := strings.TrimSpace(e.getenv(layerEnv))
	if layer == "" {
		layer = strings.TrimSpace(e.getenv(layerEnvLegacy))
	}
	if !layer2Caller(e.getenv) && layer != layerDesk {
		if bead := strings.TrimSpace(e.getenv("QUARTERMASTER_BEAD")); bead != "" {
			if !beadName.MatchString(bead) {
				return WorkRunOptions{}, qmpErr(qmpNotAuthorized,
					map[string]any{"reason": "invalid_worker_bead_env"},
					"invalid QUARTERMASTER_BEAD in environment")
			}
			opts.BeadScope = bead
			opts.Projection = WorkProjectionAgent
		}
	}
	return opts, nil
}

func workWantsJSON(args []string) bool {
	want := false
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--json" || a == "-json" {
			want = true
			continue
		}
		name, val, hasVal := strings.Cut(a, "=")
		if hasVal && (name == "--json" || name == "-json") {
			if b, err := strconv.ParseBool(val); err == nil {
				want = b
			}
		}
	}
	return want
}

func findDisallowedActorFlag(args []string) (string, bool) {
	for _, a := range args {
		if a == "--" {
			break
		}
		name, _, _ := strings.Cut(a, "=")
		switch name {
		case "--by", "-by":
			return "by", true
		case "--actor", "-actor":
			return "actor", true
		}
	}
	return "", false
}

func workArgsMentionAnswer(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		name, val, hasVal := strings.Cut(a, "=")
		if name == "--verb" || name == "-verb" {
			if !hasVal {
				if i+1 < len(args) {
					i++
					val = args[i]
				} else {
					continue
				}
			}
			if strings.EqualFold(strings.TrimSpace(val), JobVerbAnswer) {
				return true
			}
			continue
		}
		if strings.HasPrefix(a, "-") && !hasVal && a != "--json" && a != "-json" && a != "--active" && a != "-active" {
			// Skip the value argument of another flag (e.g. --goal answer).
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			continue
		}
		if strings.EqualFold(strings.TrimSpace(a), JobVerbAnswer) {
			return true
		}
	}
	return false
}

func workFail(e workCmdEnv, args []string, asJSON *bool, parseFailed bool, err error) error {
	j := false
	if !parseFailed && asJSON != nil {
		j = *asJSON
	} else {
		j = workWantsJSON(args)
	}
	return qmpExit(err, j, e.Stdout)
}

func workCmd(e workCmdEnv, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, workUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "get":
		return workGetCmd(e, rest)
	case "list":
		return workListCmd(e, rest)
	case "wait":
		return workWaitCmd(e, rest)
	default:
		return workRefuseSubcommand(e, sub, rest)
	}
}

func workRefuseSubcommand(e workCmdEnv, sub string, rest []string) error {
	allArgs := append([]string{sub}, rest...)
	asJSON := workWantsJSON(allArgs)
	allowed := []string{"get", "list", "wait"}

	switch sub {
	case "--", "run", "exec", "sh", "bash":
		return qmpExit(qmpErr(qmpInvalidRequest,
			map[string]any{"subcommand": sub, "reason": "arbitrary_argv_forbidden", "allowed": allowed},
			"arbitrary argv or shell execution is forbidden on `quartermaster work`; tool shims remain on `quartermaster run -- <tool>`"),
			asJSON, e.Stdout)
	}
	if slices.Contains(rest, "--") {
		return qmpExit(qmpErr(qmpInvalidRequest,
			map[string]any{"subcommand": sub, "reason": "arbitrary_argv_forbidden", "allowed": allowed},
			"arbitrary argv passthrough (`--`) is forbidden on `quartermaster work`; tool shims remain on `quartermaster run -- <tool>`"),
			asJSON, e.Stdout)
	}
	if strings.EqualFold(sub, JobVerbAnswer) || workArgsMentionAnswer(rest) {
		return qmpExit(qmpErr(qmpInvalidRequest,
			map[string]any{"field": "verb", "verb": JobVerbAnswer, "reason": "answer_forbidden", "redirect_operation": "decision.answer"},
			"verb ANSWER is forbidden on `quartermaster work`; use decision.answer (`quartermaster answer`)"),
			asJSON, e.Stdout)
	}
	if isDisabledWorkWriteSubcommand(sub) {
		return qmpExit(qmpErr(qmpInvalidRequest,
			map[string]any{"subcommand": sub, "reason": "write_subcommand_disabled", "allowed": allowed},
			"work %s is not available in read-only mode (allowed: get, list, wait)", sub),
			asJSON, e.Stdout)
	}
	return qmpExit(qmpErr(qmpInvalidRequest,
		map[string]any{"subcommand": sub, "allowed": allowed},
		"unknown work subcommand %q (allowed: get, list, wait)", sub),
		asJSON, e.Stdout)
}

func workRejectDisallowedArgs(e workCmdEnv, args []string) error {
	if slices.Contains(args, "--") {
		return workFail(e, args, nil, true, qmpErr(qmpInvalidRequest,
			map[string]any{"reason": "arbitrary_argv_forbidden"},
			"arbitrary argv passthrough (`--`) is forbidden on `quartermaster work`; tool shims remain on `quartermaster run -- <tool>`"))
	}
	if field, ok := findDisallowedActorFlag(args); ok {
		return workFail(e, args, nil, true, qmpErr(qmpInvalidRequest,
			map[string]any{"field": field, "reason": "actor_is_channel_derived"},
			"--%s is not accepted on `quartermaster work`; caller identity is derived from the environment", field))
	}
	return nil
}

func workGetCmd(e workCmdEnv, args []string) error {
	if len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		_, err := fmt.Fprint(e.Stdout, workUsage)
		return err
	}
	if err := workRejectDisallowedArgs(e, args); err != nil {
		return err
	}
	fs := flag.NewFlagSet("work get", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, herr := fmt.Fprint(e.Stdout, workUsage)
		return herr
	}
	if err != nil {
		return workFail(e, args, asJSON, true, qmpErr(qmpInvalidRequest, nil, "work get: %v", err))
	}
	if len(pos) != 1 {
		return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest, nil,
			"usage: quartermaster work get <id> [--json]"))
	}
	opts, err := e.runOptions()
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	env, err := GetRunLocal(pos[0], opts)
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	if *asJSON {
		return printJSON(e.Stdout, env)
	}
	_, err = io.WriteString(e.Stdout, formatWorkRunDetail(env))
	return err
}

func workListCmd(e workCmdEnv, args []string) error {
	if len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		_, err := fmt.Fprint(e.Stdout, workUsage)
		return err
	}
	if err := workRejectDisallowedArgs(e, args); err != nil {
		return err
	}
	fs := flag.NewFlagSet("work list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	beadFlag := fs.String("bead", "", "filter by bead id")
	stateFlag := fs.String("state", "", "filter by run state")
	kindFlag := fs.String("kind", "", "filter by run kind (goal or verb)")
	activeFlag := fs.Bool("active", false, "only non-terminal runs")
	limitFlag := fs.Int("limit", 0, "maximum number of runs to return (0 = all)")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, herr := fmt.Fprint(e.Stdout, workUsage)
		return herr
	}
	if err != nil {
		return workFail(e, args, asJSON, true, qmpErr(qmpInvalidRequest, nil, "work list: %v", err))
	}
	if len(pos) != 0 {
		return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest, nil,
			"usage: quartermaster work list [--bead B] [--state S] [--kind goal|verb] [--active] [--limit N] [--json]"))
	}
	opts, err := e.runOptions()
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	list, err := ListRuns(WorkRunListFilter{
		Kind:       *kindFlag,
		State:      *stateFlag,
		ActiveOnly: *activeFlag,
		Bead:       *beadFlag,
		Limit:      *limitFlag,
	}, opts)
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	if *asJSON {
		return printJSON(e.Stdout, list)
	}
	if len(list.Runs) == 0 {
		_, err = fmt.Fprintln(e.Stdout, "no runs")
		return err
	}
	for _, r := range list.Runs {
		if _, err := fmt.Fprintln(e.Stdout, formatWorkRunLine(r)); err != nil {
			return err
		}
	}
	return nil
}

func workWaitCmd(e workCmdEnv, args []string) error {
	if len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		_, err := fmt.Fprint(e.Stdout, workUsage)
		return err
	}
	if err := workRejectDisallowedArgs(e, args); err != nil {
		return err
	}
	fs := flag.NewFlagSet("work wait", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeout := fs.Duration("timeout", workWaitDefaultTimeout, "how long to wait before exiting 6")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, herr := fmt.Fprint(e.Stdout, workUsage)
		return herr
	}
	if err != nil {
		return workFail(e, args, asJSON, true, qmpErr(qmpInvalidRequest, nil, "work wait: %v", err))
	}
	if len(pos) != 1 {
		return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest, nil,
			"usage: quartermaster work wait <id> [--timeout D] [--json]"))
	}
	if *timeout <= 0 {
		return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "timeout"}, "--timeout must be positive"))
	}
	opts, err := e.runOptions()
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}

	parentCtx := e.Ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, *timeout)
	defer cancel()
	env, timedOut, err := WaitRunLocal(ctx, pos[0], opts, e.Poll)
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	if *asJSON {
		if werr := printJSON(e.Stdout, WorkRunWaitEnvelope{WorkRunEnvelope: env, TimedOut: timedOut}); werr != nil {
			return werr
		}
		if timedOut {
			return &exitError{code: delegationExitTimeout}
		}
		if code := WorkRunWaitExitCode(env); code != 0 {
			return &exitError{code: code}
		}
		return nil
	}
	if _, werr := io.WriteString(e.Stdout, formatWorkRunDetail(env)); werr != nil {
		return werr
	}
	if timedOut {
		return &exitError{
			code: delegationExitTimeout,
			err:  fmt.Errorf("%s is still %s after %s (timed out; run continues)", env.RunID, env.State, *timeout),
		}
	}
	if code := WorkRunWaitExitCode(env); code != 0 {
		return &exitError{code: code}
	}
	return nil
}

func formatWorkKindLabel(r WorkRunEnvelope) string {
	if r.RunKind == WorkRunKindVerb && r.Verb != "" {
		return r.RunKind + ":" + r.Verb
	}
	return r.RunKind
}

func formatWorkStateLabel(r WorkRunEnvelope) string {
	if r.Canceled {
		return r.State + " (canceled)"
	}
	return r.State
}

func formatWorkRunLine(r WorkRunEnvelope) string {
	parts := []string{
		r.RunID,
		formatWorkKindLabel(r),
		formatWorkStateLabel(r),
		orDash(r.Bead),
	}
	if r.Wait != nil {
		parts = append(parts, "wait="+r.Wait.Kind)
	}
	if r.UpdatedAt != nil {
		parts = append(parts, r.UpdatedAt.UTC().Format(time.RFC3339))
	}
	if r.Result != nil && r.Result.Summary != "" {
		parts = append(parts, plainText(r.Result.Summary, 100))
	}
	return strings.Join(parts, "  ")
}

func formatWorkRunDetail(r WorkRunEnvelope) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s  %s  bead=%s  authority=%s\n",
		r.RunID, formatWorkKindLabel(r), formatWorkStateLabel(r), orDash(r.Bead), r.AuthorityGrade)
	aliasNote := ""
	if r.LegacyRef.AliasUsed {
		aliasNote = " (alias used)"
	}
	fmt.Fprintf(&b, "  legacy: %s/%s%s\n", r.LegacyRef.Store, r.LegacyRef.ID, aliasNote)
	var stamps []string
	if r.CreatedAt != nil {
		stamps = append(stamps, "created="+r.CreatedAt.UTC().Format(time.RFC3339))
	}
	if r.UpdatedAt != nil {
		stamps = append(stamps, "updated="+r.UpdatedAt.UTC().Format(time.RFC3339))
	}
	if r.FinishedAt != nil {
		stamps = append(stamps, "finished="+r.FinishedAt.UTC().Format(time.RFC3339))
	}
	if len(stamps) > 0 {
		fmt.Fprintf(&b, "  %s\n", strings.Join(stamps, "  "))
	}
	if r.Wait != nil {
		var wparts []string
		wparts = append(wparts, r.Wait.Kind)
		if r.Wait.DecisionID != "" {
			wparts = append(wparts, "decision="+plainText(r.Wait.DecisionID, 64))
		}
		if r.Wait.Holder != "" {
			wparts = append(wparts, "holder="+plainText(r.Wait.Holder, 64))
		}
		if r.Wait.Class != nil {
			wparts = append(wparts, fmt.Sprintf("class=%d", *r.Wait.Class))
		}
		if r.Wait.Critical != nil && *r.Wait.Critical {
			wparts = append(wparts, "critical")
		}
		if r.Wait.ReviewURL != "" {
			wparts = append(wparts, "review="+plainText(r.Wait.ReviewURL, 160))
		}
		fmt.Fprintf(&b, "  wait: %s\n", strings.Join(wparts, "  "))
	}
	authLine := fmt.Sprintf("status=%s  mode=%s  eval=%s", r.Authorization.Status, r.Authorization.Mode, r.Authorization.EvaluationState)
	if len(r.Authorization.Holds) > 0 {
		authLine += "  holds=" + strings.Join(r.Authorization.Holds, ",")
	}
	fmt.Fprintf(&b, "  auth: %s\n", authLine)
	for _, ef := range r.Effects {
		line := fmt.Sprintf("%s  state=%s", ef.Kind, ef.State)
		if ef.Target != "" {
			line += "  target=" + plainText(ef.Target, 120)
		}
		if ef.Head != "" {
			line += "  head=" + plainText(ef.Head, 40)
		}
		fmt.Fprintf(&b, "  effect %s: %s\n", ef.SlotID, line)
	}
	if r.CloseProof != nil {
		fmt.Fprintf(&b, "  close_proof: owned_pr=%s  merged_head=%s  remaining=%s  clean=%s  verifier=%s\n",
			r.CloseProof.OwnCompletedPR, r.CloseProof.MergedAtBoundHead, r.CloseProof.RemainingWork,
			r.CloseProof.CleanHoldsAndObligations, r.CloseProof.Verifier)
	}
	if r.Result != nil {
		fmt.Fprintf(&b, "  result: outcome=%s  provenance=%s  rev=%d\n", r.Result.Outcome, r.Result.Provenance, r.Result.Revision)
		if r.Result.Summary != "" {
			fmt.Fprintf(&b, "  summary: %s\n", plainText(r.Result.Summary, 240))
		}
		if r.Result.Error != "" {
			fmt.Fprintf(&b, "  error: %s\n", plainText(r.Result.Error, 240))
		}
	}
	fmt.Fprintf(&b, "  as_of: store=%s  quality=%s  authoritative=%t\n", r.AsOf.Store, r.AsOf.Quality, r.AsOf.Authoritative)
	return b.String()
}
