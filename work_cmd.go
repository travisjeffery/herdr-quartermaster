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

// `quartermaster work`: unified run inspection (`get|list|wait`), bounded
// submission (`submit` for goals and single-target STATUS), and pre-admission
// cancellation (`cancel`) over the existing delegation and job stores
// (workrun.go, worksubmit.go).
//
// Read-only `work get|list|wait` and permanently refused invocations stay
// allowlisted in main.go before migrateDirs() so they never rename or symlink
// legacy directories and work on repo-less hosts without mutating state, while
// enabled writes (`submit`, `cancel`) exit the bypass to run through main.go's
// post-migration path, preserving layer2OperatorFence and leaving
// `quartermaster run -- <tool>` untouched.

const workWaitDefaultTimeout = 10 * time.Minute

func init() {
	registerCommand(registeredCommand{
		Name:  "work",
		Usage: "get|list|wait|submit|cancel ...   unified run inspection, bounded submit, and pre-admission cancel (quartermaster work help)",
		Run:   func(env commandEnv, args []string) error { return workCmd(liveWorkCmdEnv(env), args) },
	})
}

const workUsage = `usage:
  quartermaster work get <id> [--json]
  quartermaster work list [--task B] [--state S] [--kind goal|verb] [--active] [--limit N] [--json]
  quartermaster work wait <id> [--timeout D] [--json]
  quartermaster work submit --kind goal --goal "<text>" [--task B] --key K [--correlation T] [--json]
  quartermaster work submit --kind verb --verb STATUS --target <task|pr-url> [--why "<text>"] --key K [--correlation T] [--json]
  quartermaster work submit --file <json|-> [--json]
  quartermaster work cancel <id> [--target-kind run] --key K [--reason "<text>"] [--correlation T] [--json]
  quartermaster work cancel --file <json|-> [--json]

Unified local run interface over the delegation (goal) and job (verb) stores.
Accepts canonical run IDs (run-g-<12hex>, run-v-<64hex>) or exact bare legacy
IDs (dlg-<12hex>, <64hex>); short hex prefixes exit 10 (invalid_request).

work submit admits only bounded goals and single-target STATUS proposals with a
mandatory scoped idempotency key (--key / idempotency_key). HOLD/RESUME/STOP
remain on dedicated existing commands; CLOSE/MERGE/DISPATCH return exit 15
(unsupported_authority). work cancel supports pre-admission queued runs only.

work wait preserves --wait exit codes:
  0  done
  3  blocked
  4  needs_tj
  5  canceled
  6  timeout (run continues; JSON includes "timed_out": true)
  10-15  protocol errors (10 invalid_request, 11 not_found, 12 conflict, 14 not_authorized, 15 unavailable/unsupported_authority)

Verb ANSWER, arbitrary argv/shell passthrough, and caller-supplied actor/by
fields are unconditionally refused. Tool shims remain on ` + "`quartermaster run -- <tool>`" + `.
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

// isEnabledWorkWriteSubcommand reports whether sub is an enabled local CLI
// write subcommand that must exit the pre-migration read-only bypass.
func isEnabledWorkWriteSubcommand(sub string) bool {
	switch sub {
	case "submit", "cancel":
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
	if strings.EqualFold(sub, JobVerbAnswer) || workArgsMentionAnswer(rest) {
		return true
	}
	return workArgsMentionForbiddenExecOrArgv(rest)
}

// isDisabledWorkWriteSubcommand reports whether sub is a write subcommand
// still disabled on `quartermaster work`.
func isDisabledWorkWriteSubcommand(sub string) bool {
	switch sub {
	case "reply", "amend", "request-authorization":
		return true
	default:
		return false
	}
}

// isReadOnlyWorkBypass reports whether argv is a `quartermaster work`
// invocation that performs zero writes and must bypass migrateDirs() and repo
// requirements in main.go:
//   - bare `work`, help queries, and allowlisted read-only subcommands
//     (`get`, `list`, `wait`, `help`, `-h`, `--help`);
//   - permanently forbidden invocations (`answer`, `run`, `exec`, `sh`, `bash`,
//     `--`, `--argv`, `--verb ANSWER|EXEC`, or caller-supplied privilege flags
//     such as `--by`/`--actor`);
//   - disabled write subcommands and unknown subcommands, which fail closed
//     with exit 10 without mutating disk state.
//
// Enabled write subcommands (`submit`, `cancel`) explicitly return false before
// the unknown-subcommand fallback so they run through main.go's post-migration
// path.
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
	if len(rest) == 1 && (rest[0] == "help" || rest[0] == "-h" || rest[0] == "--help") {
		return true
	}
	if isForbiddenWorkSubcommand(sub, rest) {
		return true
	}
	if _, _, ok := findDisallowedPrivilegeFlag(rest); ok {
		return true
	}
	if isEnabledWorkWriteSubcommand(sub) {
		return false
	}
	if isDisabledWorkWriteSubcommand(sub) {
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
	Cfg       Config
	Ctx       context.Context
	StateDir  string
	InboxURL  string
	Getenv    func(string) string
	Stdin     io.Reader
	Stdout    io.Writer
	Now       func() time.Time
	Poll      time.Duration
	Authorize func(caller WorkCaller, op, family string) error
}

func liveWorkCmdEnv(env commandEnv) workCmdEnv {
	return workCmdEnv{
		Cfg:    env.Cfg,
		Getenv: env.Getenv,
		Stdin:  env.Stdin,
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
		if task := workerTaskEnv(e.getenv); task != "" {
			if !taskName.MatchString(task) {
				return WorkRunOptions{}, qmpErr(qmpNotAuthorized,
					map[string]any{"reason": compatInvalidWorkerTaskEnv},
					"invalid QUARTERMASTER_TASK in environment")
			}
			opts.TaskScope = task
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

func isWorkValueTakingFlag(name string) bool {
	switch name {
	case "--goal", "-goal", "--why", "-why", "--reason", "-reason", "--key", "-key",
		"--correlation", "-correlation", "--task", "-task", compatTaskFlag, compatTaskFlagShort, "--target", "-target",
		"--file", "-file", "--kind", "-kind", "--target-kind", "-target-kind",
		"--timeout", "-timeout", "--limit", "-limit", "--state", "-state":
		return true
	default:
		return false
	}
}

func findDisallowedPrivilegeFlag(args []string) (field, reason string, ok bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		name, _, hasVal := strings.Cut(a, "=")
		switch name {
		case "--by", "-by":
			return "by", "actor_is_channel_derived", true
		case "--actor", "-actor":
			return "actor", "actor_is_channel_derived", true
		case "--as", "-as":
			return "as", "actor_is_channel_derived", true
		case "--on-behalf-of", "-on-behalf-of":
			return "on_behalf_of", "actor_is_channel_derived", true
		case "--scope", "-scope":
			return "scope", "forbidden_privilege_field", true
		case "--class-override", "-class-override":
			return "class_override", "forbidden_privilege_field", true
		case "--nonce", "-nonce":
			return "nonce", "forbidden_privilege_field", true
		case "--model", "-model":
			return "model", "forbidden_privilege_field", true
		case "--profile", "-profile":
			return "profile", "forbidden_privilege_field", true
		default:
			if !hasVal && isWorkValueTakingFlag(name) && i+1 < len(args) {
				i++
			}
		}
	}
	return "", "", false
}

func workArgsMentionForbiddenExecOrArgv(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return true
		}
		name, val, hasVal := strings.Cut(a, "=")
		switch name {
		case "--argv", "-argv", "--args", "-args", "--shell", "-shell", "--cmd", "-cmd", "--command", "-command":
			return true
		case "--verb", "-verb":
			if !hasVal {
				if i+1 < len(args) {
					i++
					val = args[i]
				} else {
					continue
				}
			}
			switch strings.ToUpper(strings.TrimSpace(val)) {
			case "EXEC", "RUN", "SH", "BASH":
				return true
			}
		default:
			if !hasVal && isWorkValueTakingFlag(name) && i+1 < len(args) {
				i++
			}
		}
	}
	return false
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
	case "submit":
		return workSubmitCmd(e, rest)
	case "cancel":
		return workCancelCmd(e, rest)
	default:
		return workRefuseSubcommand(e, sub, rest)
	}
}

func workRefuseSubcommand(e workCmdEnv, sub string, rest []string) error {
	allArgs := append([]string{sub}, rest...)
	asJSON := workWantsJSON(allArgs)
	allowed := []string{"get", "list", "wait", "submit", "cancel"}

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
			"work %s is not available on `quartermaster work` (allowed: get, list, wait, submit, cancel)", sub),
			asJSON, e.Stdout)
	}
	return qmpExit(qmpErr(qmpInvalidRequest,
		map[string]any{"subcommand": sub, "allowed": allowed},
		"unknown work subcommand %q (allowed: get, list, wait, submit, cancel)", sub),
		asJSON, e.Stdout)
}

func workRejectDisallowedArgs(e workCmdEnv, args []string) error {
	if slices.Contains(args, "--") {
		return workFail(e, args, nil, true, qmpErr(qmpInvalidRequest,
			map[string]any{"reason": "arbitrary_argv_forbidden"},
			"arbitrary argv passthrough (`--`) is forbidden on `quartermaster work`; tool shims remain on `quartermaster run -- <tool>`"))
	}
	if field, reason, ok := findDisallowedPrivilegeFlag(args); ok {
		return workFail(e, args, nil, true, qmpErr(qmpInvalidRequest,
			map[string]any{"field": field, "reason": reason},
			"--%s is not accepted on `quartermaster work`; caller identity and authority are derived by the backend", field))
	}
	if workArgsMentionAnswer(args) {
		return workFail(e, args, nil, true, qmpErr(qmpInvalidRequest,
			map[string]any{"field": "verb", "verb": JobVerbAnswer, "reason": "answer_forbidden", "redirect_operation": "decision.answer"},
			"verb ANSWER is forbidden on `quartermaster work`; use decision.answer (`quartermaster answer`)"))
	}
	if workArgsMentionForbiddenExecOrArgv(args) {
		return workFail(e, args, nil, true, qmpErr(qmpInvalidRequest,
			map[string]any{"reason": "arbitrary_argv_forbidden"},
			"arbitrary argv or shell execution is forbidden on `quartermaster work`; tool shims remain on `quartermaster run -- <tool>`"))
	}
	return nil
}

func readWorkRequestInput(e workCmdEnv, filePath string) ([]byte, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "file"}, "--file requires a file path or '-' for stdin")
	}
	var r io.Reader
	if filePath == "-" {
		r = e.Stdin
		if r == nil {
			r = os.Stdin
		}
	} else {
		f, err := os.Open(filePath)
		if err != nil {
			return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "file"}, "could not open request file: %v", err)
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, workRequestMaxBytes+1))
	if err != nil {
		return nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "file"}, "could not read request input: %v", err)
	}
	if len(b) > workRequestMaxBytes {
		return nil, qmpErr(qmpInvalidRequest,
			map[string]any{"reason": "payload_too_large", "max_bytes": workRequestMaxBytes},
			"request exceeds maximum size of %d bytes", workRequestMaxBytes)
	}
	return b, nil
}

func workSubmitCmd(e workCmdEnv, args []string) error {
	if len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		_, err := fmt.Fprint(e.Stdout, workUsage)
		return err
	}
	if err := workRejectDisallowedArgs(e, args); err != nil {
		return err
	}
	fs := flag.NewFlagSet("work submit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fileFlag := fs.String("file", "", "JSON request envelope file or '-' for stdin")
	kindFlag := fs.String("kind", "", "run kind (goal or verb)")
	goalFlag := fs.String("goal", "", "bounded goal text (for --kind goal)")
	taskFlag := taskFlag(fs, "optional focus task id (for --kind goal)")
	verbFlag := fs.String("verb", "", "verb name (for --kind verb; only STATUS is admitted)")
	targetFlag := fs.String("target", "", "single target task id or PR URL (for --verb STATUS)")
	whyFlag := fs.String("why", "", "optional audit reason (for --kind verb)")
	keyFlag := fs.String("key", "", "mandatory client idempotency key")
	corrFlag := fs.String("correlation", "", "optional correlation tag")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, herr := fmt.Fprint(e.Stdout, workUsage)
		return herr
	}
	if err != nil {
		return workFail(e, args, asJSON, true, qmpErr(qmpInvalidRequest, nil, "work submit: %v", err))
	}
	if len(pos) != 0 {
		return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest, nil,
			"unexpected positional arguments on work submit; use flags or --file <json|->"))
	}

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	caller, err := DeriveWorkCaller(e.Cfg, e.getenv)
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	opts := WorkWriteOptions{
		StateDir:  e.StateDir,
		Now:       e.Now,
		Caller:    caller,
		Authorize: e.Authorize,
	}
	if err := checkWorkCallerBaseAuth(caller, WorkOpRunSubmit, workWriteNow(opts)); err != nil {
		return workFail(e, args, asJSON, false, err)
	}

	var req WorkSubmitRequest
	if set["file"] {
		for _, conflict := range []string{"kind", "goal", taskKey, compatTaskKey, "verb", "target", "why", "key", "correlation"} {
			if set[conflict] {
				return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest,
					map[string]any{"field": conflict, "reason": "conflicting_input_flags"},
					"--%s cannot be combined with --file", conflict))
			}
		}
		raw, rerr := readWorkRequestInput(e, *fileFlag)
		if rerr != nil {
			return workFail(e, args, asJSON, false, rerr)
		}
		req, err = DecodeWorkSubmitRequestJSON(raw)
		if err != nil {
			return workFail(e, args, asJSON, false, err)
		}
	} else {
		kind := strings.TrimSpace(*kindFlag)
		if kind == WorkRunKindGoal {
			for _, bad := range []string{"verb", "target", "why"} {
				if set[bad] {
					return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest,
						map[string]any{"field": bad, "reason": "unknown_field"},
						"--%s is not valid for --kind goal", bad))
				}
			}
		} else if kind == WorkRunKindVerb {
			for _, bad := range []string{"goal", taskKey, compatTaskKey} {
				if set[bad] {
					return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest,
						map[string]any{"field": bad, "reason": "unknown_field"},
						"--%s is not valid for --kind verb", bad))
				}
			}
		}
		req = WorkSubmitRequest{
			V:              qmpVersion,
			Op:             WorkOpRunSubmit,
			IdempotencyKey: *keyFlag,
			CorrelationTag: *corrFlag,
			Kind:           kind,
			Goal:           *goalFlag,
			Task:           *taskFlag,
			Verb:           *verbFlag,
			Target:         *targetFlag,
			Why:            *whyFlag,
		}
	}

	env, err := SubmitWorkRun(req, opts)
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	if *asJSON {
		return printJSON(e.Stdout, env)
	}
	_, err = io.WriteString(e.Stdout, formatWorkAdmission(env))
	return err
}

func workCancelCmd(e workCmdEnv, args []string) error {
	if len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		_, err := fmt.Fprint(e.Stdout, workUsage)
		return err
	}
	if err := workRejectDisallowedArgs(e, args); err != nil {
		return err
	}
	fs := flag.NewFlagSet("work cancel", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fileFlag := fs.String("file", "", "JSON request envelope file or '-' for stdin")
	targetKindFlag := fs.String("target-kind", WorkCancelTargetRun, "cancel target kind (run)")
	keyFlag := fs.String("key", "", "mandatory client idempotency key")
	reasonFlag := fs.String("reason", "", "optional cancellation reason")
	corrFlag := fs.String("correlation", "", "optional correlation tag")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, herr := fmt.Fprint(e.Stdout, workUsage)
		return herr
	}
	if err != nil {
		return workFail(e, args, asJSON, true, qmpErr(qmpInvalidRequest, nil, "work cancel: %v", err))
	}

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	caller, err := DeriveWorkCaller(e.Cfg, e.getenv)
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	opts := WorkWriteOptions{
		StateDir:  e.StateDir,
		Now:       e.Now,
		Caller:    caller,
		Authorize: e.Authorize,
	}
	if err := checkWorkCallerBaseAuth(caller, WorkOpRunCancel, workWriteNow(opts)); err != nil {
		return workFail(e, args, asJSON, false, err)
	}

	var req WorkCancelRequest
	if set["file"] {
		if len(pos) != 0 {
			return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest,
				map[string]any{"reason": "conflicting_input_flags"},
				"positional target id cannot be combined with --file"))
		}
		for _, conflict := range []string{"target-kind", "key", "reason", "correlation"} {
			if set[conflict] {
				return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest,
					map[string]any{"field": conflict, "reason": "conflicting_input_flags"},
					"--%s cannot be combined with --file", conflict))
			}
		}
		raw, rerr := readWorkRequestInput(e, *fileFlag)
		if rerr != nil {
			return workFail(e, args, asJSON, false, rerr)
		}
		req, err = DecodeWorkCancelRequestJSON(raw)
		if err != nil {
			return workFail(e, args, asJSON, false, err)
		}
	} else {
		if len(pos) != 1 {
			return workFail(e, args, asJSON, false, qmpErr(qmpInvalidRequest, nil,
				"usage: quartermaster work cancel <id> [--target-kind run] --key K [--reason \"...\"] [--json]"))
		}
		req = WorkCancelRequest{
			V:              qmpVersion,
			Op:             WorkOpRunCancel,
			IdempotencyKey: *keyFlag,
			CorrelationTag: *corrFlag,
			TargetKind:     *targetKindFlag,
			TargetID:       pos[0],
			Reason:         *reasonFlag,
		}
	}

	env, err := CancelWorkRun(req, opts)
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	if *asJSON {
		return printJSON(e.Stdout, env)
	}
	_, err = io.WriteString(e.Stdout, formatWorkAdmission(env))
	return err
}

func formatWorkAdmission(env WorkAdmissionEnvelope) string {
	a := env.Admission
	kindLabel := a.RunKind
	if a.RunKind == WorkRunKindVerb && a.Verb != "" {
		kindLabel += ":" + a.Verb
	}
	dedup := ""
	if a.Deduped {
		dedup = " (deduped)"
	}
	return fmt.Sprintf("%s  %s  %s  key=%s  accepted_at=%s%s\n",
		a.RunID, kindLabel, a.Status, a.IdempotencyKey, a.AcceptedAt.UTC().Format(time.RFC3339), dedup)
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
	taskFlag := taskFlag(fs, "filter by task id")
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
			"usage: quartermaster work list [--task B] [--state S] [--kind goal|verb] [--active] [--limit N] [--json]"))
	}
	opts, err := e.runOptions()
	if err != nil {
		return workFail(e, args, asJSON, false, err)
	}
	list, err := ListRuns(WorkRunListFilter{
		Kind:       *kindFlag,
		State:      *stateFlag,
		ActiveOnly: *activeFlag,
		Task:       *taskFlag,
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
		orDash(r.Task),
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
	fmt.Fprintf(&b, "%s  %s  %s  task=%s  bead=%s  authority=%s\n",
		r.RunID, formatWorkKindLabel(r), formatWorkStateLabel(r), orDash(r.Task), orDash(r.Task), r.AuthorityGrade)
	if r.LegacyRef != nil {
		aliasNote := ""
		if r.LegacyRef.AliasUsed {
			aliasNote = " (alias used)"
		}
		fmt.Fprintf(&b, "  legacy: %s/%s%s\n", r.LegacyRef.Store, r.LegacyRef.ID, aliasNote)
	}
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
