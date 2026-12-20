package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
	"github.com/travisjeffery/herdr-quartermaster/internal/protocol"
	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Execution plans (docs/design/execution-plan.md): a plan is a list of typed
// operations a worker proposes, checked against the stop lines before
// anything runs. This file is the IR, its digest and the check; executor.go
// runs approved plans. Approval, automated or by the operator, binds to the
// plan's digest and expires, so a new head or a new preview needs a new one.

// PlanAuthorityBinding binds a derived execution plan immutably to its
// authoritative ApplyWait parent receipt, target occurrence, attempt, slot(s),
// non-reusable child_instance_id, and finite use_until deadline.
type PlanAuthorityBinding struct {
	TaskIncarnation  int       `json:"bead_incarnation,omitempty"` // compat: phase B (#434)
	ChildInstanceID  string    `json:"child_instance_id,omitempty"`
	ChildInstanceIDs []string  `json:"child_instance_ids,omitempty"`
	DecisionID       string    `json:"decision_id,omitempty"`
	DecisionRev      int       `json:"decision_rev,omitempty"`
	ReceiptID        string    `json:"receipt_id,omitempty"`
	TargetID         string    `json:"target_id,omitempty"`
	Attempt          int       `json:"attempt,omitempty"`
	SlotID           string    `json:"slot_id,omitempty"`
	SlotIDs          []string  `json:"slot_ids,omitempty"`
	IntentKey        string    `json:"intent_key,omitempty"`
	IntentKeys       []string  `json:"intent_keys,omitempty"`
	UseUntil         time.Time `json:"use_until,omitzero"`
	Standalone       bool      `json:"standalone,omitempty"`
	StandaloneProof  string    `json:"standalone_proof,omitempty"`
}

// A Plan is what a worker proposes and quartermaster checks and approves.
type Plan struct {
	Task      string                `json:"bead"`                // compat: phase B (#434); the task it serves
	Actor     string                `json:"actor,omitempty"`     // worker or coordinator, and its pane
	Source    string                `json:"source,omitempty"`    // how it arrived: shim, mcp, hook, cli
	Authority *PlanAuthorityBinding `json:"authority,omitempty"` // authoritative H1 parent receipt & slot lineage
	Steps     []Step                `json:"steps"`
}

type Step struct {
	Op     string            `json:"op"`               // a name from the op table: "github.pr.merge"
	Target string            `json:"target,omitempty"` // canonical: "github:owner/repo#55", "pulumi:org/proj/stack"
	Args   map[string]string `json:"args,omitempty"`   // op-specific, already expanded
	Pre    map[string]string `json:"pre,omitempty"`    // must still hold when the step runs: head_sha, plan_digest, rev
	Text   string            `json:"text,omitempty"`   // for an opaque step, the exact argv or tool call
	// Class is a legacy impact class the proposer stated. It stays in the
	// plan because the digest covers it; 8 or above reads as the proposer
	// asking for the operator.
	Class int `json:"class,omitempty"`
}

// opSpec is one row of the op table.
type opSpec struct {
	action string   // what kind of step it is, for the journal
	pre    []string // preconditions the step must carry
}

const opOpaque = "opaque"

// ops is the op table. An op not in it is opaque, and stops.
var ops = map[string]opSpec{
	"github.pr.merge":     {action: "merge", pre: []string{"head_sha"}},
	"github.pr.automerge": {action: "merge", pre: []string{"head_sha"}},
	"iac.apply":           {action: "apply"}, // pre.rev, from the shim; the executor binds the preview's digests
	opOpaque:              {},
}

// approvalTTL is how long an approval lasts without --for (E6).
const approvalTTL = time.Hour

var (
	githubTarget = regexp.MustCompile(`^github:([\w.-]+)/([\w.-]+)#([1-9][0-9]*)$`)
	fullSHA      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	errPlan      = errors.New("plan")
	// errPlanWaiting is a plan that checked cleanly and waits for the
	// operator, as opposed to one that couldn't be checked at all.
	errPlanWaiting = errors.New("waiting for the operator")
)

// parsePlan reads a plan, checks its shape and normalizes it: an iac.apply
// with a preview gets the preview's digest as pre.plan_digest, so approving
// the plan approves that preview and no other. A plan_digest already there
// must match the file.
func parsePlan(data []byte) (Plan, error) {
	var p Plan
	data, _ = compatjson.Normalize(data, &p)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("%w: not a plan: %v", errPlan, err)
	}
	if p.Task == "" {
		return p, fmt.Errorf("%w: no task", errPlan)
	}
	if len(p.Steps) == 0 {
		return p, fmt.Errorf("%w: no steps", errPlan)
	}
	for i := range p.Steps {
		s := &p.Steps[i]
		bad := func(format string, a ...any) error {
			return fmt.Errorf("%w: step %d (%s): %s", errPlan, i+1, s.Op, fmt.Sprintf(format, a...))
		}
		if s.Op == "" {
			return p, bad("no op")
		}
		s.Op = canonicalPlanOp(s.Op) // readers take either spelling; the stored plan carries the new one
		if s.Op == opTaskClose || strings.EqualFold(s.Op, "close") {
			return p, protocol.NewDelegatedCloseDisabledError(protocol.TaskStatusOpen)
		}
		if s.Class < 0 || s.Class > 9 {
			return p, bad("class must be 0-9")
		}
		spec, known := ops[s.Op]
		if !known {
			continue // opaque: classified 9, not refused
		}
		for _, k := range spec.pre {
			if s.Pre[k] == "" {
				return p, bad("needs pre.%s", k)
			}
		}
		switch s.Op {
		case "github.pr.merge", "github.pr.automerge":
			if !githubTarget.MatchString(s.Target) {
				return p, bad("target must be github:owner/repo#N, not %q", s.Target)
			}
			if !fullSHA.MatchString(s.Pre["head_sha"]) {
				return p, bad("pre.head_sha must be a full 40-character commit SHA")
			}
		case "iac.apply":
			if tool, stack, _ := strings.Cut(s.Target, ":"); (tool != "pulumi" && tool != "tofu") || stack == "" {
				return p, bad("target must be pulumi:<stack> or tofu:<name>, not %q", s.Target)
			}
			if rev := s.Pre["rev"]; rev != "" && !fullSHA.MatchString(rev) {
				return p, bad("pre.rev must be a full 40-character commit SHA")
			}
			if path := s.Args["preview"]; path != "" {
				b, err := os.ReadFile(path)
				if err != nil {
					return p, bad("preview: %v", err)
				}
				d := sha256Hex(b)
				if have := s.Pre["plan_digest"]; have != "" && have != d {
					return p, bad("pre.plan_digest %s doesn't match the preview, which is %s", short(have), short(d))
				}
				if s.Pre == nil {
					s.Pre = map[string]string{}
				}
				s.Pre["plan_digest"] = d
			}
		case opOpaque:
			if s.Text == "" {
				return p, bad("an opaque step needs text: the exact argv or tool call")
			}
		}
	}
	return p, nil
}

// canonical is p as JSON with every object's keys sorted and no HTML
// escaping, so the digest depends only on what the plan says.
func (p Plan) canonical() ([]byte, error) {
	// The digest view, not the stored plan: ops go back to the spelling
	// every plan stored before B2 was digested under, the way the keys do
	// below. An approval binds to this digest, so switching the writer to
	// task.hold must not orphan one granted for the same plan.
	p.Steps = slices.Clone(p.Steps)
	for i := range p.Steps {
		p.Steps[i].Op = oldWireValue(p.Steps[i].Op)
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	// The digest names the plan, so it hashes the old keys only: a plan
	// stored before B1, under both names in B1, or under the new name now
	// all keep the same digest.
	b = compatjson.OldViewOf(b, p)
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// digest is the SHA-256 of p's canonical JSON, in hex.
func (p Plan) digest() (string, error) {
	b, err := p.canonical()
	if err != nil {
		return "", err
	}
	return sha256Hex(b), nil
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// short is a digest as status lines show it.
func short(d string) string { return d[:min(12, len(d))] }

// stepStop is why a step stops for the operator, "" when it is routine, and
// a plain description either way. A merge is routine here because the
// executor reads current-head approval, threads, ownership and checks from
// GitHub itself before it merges; whether merging was called for at all is
// the task's and profile's business, in words. An apply is routine only
// with a preview that parses, matches the counts the worker expected, and
// contains no delete, replace or unknown operation. Anything opaque stops.
func (c Config) stepStop(s Step) (stop, why string) {
	if s.Class >= 8 {
		_, why = c.opStop(s)
		return "the proposer marked this step as needing the operator", why
	}
	return c.opStop(s)
}

func (c Config) opStop(s Step) (string, string) {
	switch s.Op {
	case "github.pr.merge", "github.pr.automerge":
		return "", "merge at " + short(s.Pre["head_sha"]) + ", readiness read from GitHub at merge time"
	case "iac.apply":
		tool, stack, _ := strings.Cut(s.Target, ":")
		path := s.Args["preview"]
		if path == "" {
			return "an apply with no preview", "apply with no preview, so nothing to check"
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "an apply whose preview can't be read", "preview: " + err.Error()
		}
		pc, err := checkPlan(data)
		if err != nil {
			return "an apply whose preview can't be read", "preview: " + err.Error()
		}
		if pc.Format != tool {
			pc.Problems = append(pc.Problems, fmt.Sprintf("the preview is %s output, the target %s", pc.Format, tool))
		}
		e := s.Args["expect"]
		if e != "" {
			want, err := parseExpect(e)
			if err != nil {
				return "an apply with unreadable expected counts", "expect: " + err.Error()
			}
			pc.expect(want)
		}
		// The selectors the step carries (AWS_PROFILE, KUBECONFIG, ...) choose
		// what it reaches too, so a production pattern matching one of them
		// makes it production in the description.
		var env map[string]string
		_ = json.Unmarshal([]byte(s.Args["env"]), &env)
		maps.DeleteFunc(env, func(k, _ string) bool { return !slices.Contains(iacEnv, k) })
		pc.classify(c.Targets, stack)
		for _, k := range sortedKeys(env) {
			if matchesTarget(env[k], c.Targets.Prod) {
				pc.classify(c.Targets, env[k])
				break
			}
		}
		pc.Target = stack
		why := "apply on " + targetWord(pc) + ", preview " + counts(pc)
		if len(env) > 0 {
			var kv []string
			for _, k := range sortedKeys(env) {
				kv = append(kv, k+"="+env[k])
			}
			why += " (with " + strings.Join(kv, ", ") + ")"
		}
		switch {
		case len(pc.Problems) > 0:
			return "an apply whose preview doesn't hold up", why + "; " + strings.Join(pc.Problems, "; ")
		case !pc.ok():
			return "a delete, replace or unknown operation", why + "; the preview deletes, replaces, or does something unknown"
		case e == "":
			return "an apply with no expected counts", why + "; no expected counts, so nothing says this is the change the worker meant"
		}
		return "", why + ", as expected"
	case opOpaque:
		return "an opaque step quartermaster can't check", "opaque"
	}
	return "an unknown operation", "unknown op, so opaque"
}

// planStop is the first step of p that stops for the operator, "" when the
// whole plan is routine.
func (c Config) planStop(p Plan) string {
	for i, s := range p.Steps {
		if stop, why := c.stepStop(s); stop != "" {
			return fmt.Sprintf("step %d (%s): %s — %s", i+1, s.Op, stop, why)
		}
	}
	return ""
}

// counts is a preview's changes, as "create 1, update 2".
func counts(pc PlanCheck) string {
	var out []string
	for _, op := range sortedKeys(pc.Counts) {
		if !slices.Contains(planQuiet, op) {
			out = append(out, fmt.Sprintf("%s %d", op, pc.Counts[op]))
		}
	}
	if len(out) == 0 {
		return "no changes"
	}
	return strings.Join(out, ", ")
}

// planEvent is one line of a plan's events.jsonl. checked and approved come
// from plan check and approve; the executor (executor.go) adds intent and
// outcome around every step, then one of the ends.
type planEvent struct {
	At   time.Time `json:"at"`
	Kind string    `json:"kind"`
	// Class and Level are dial-era fields; new events write -1.
	Class int  `json:"class"`
	Level int  `json:"level"`
	Pass  bool `json:"pass,omitempty"`
	// Why is what failed a check, or why a plan ended as it did.
	Why     string    `json:"why,omitempty"`
	By      string    `json:"by,omitempty"` // quartermaster or the operator; old events say dial
	Expires time.Time `json:"expires,omitzero"`
	// Step (1-based) and Attempt are an intent's or an outcome's.
	Step    int `json:"step,omitempty"`
	Attempt int `json:"attempt,omitempty"`
	// Result is an outcome's: ok, failed or unknown (it may have happened).
	Result   string `json:"result,omitempty"`
	Evidence string `json:"evidence,omitempty"`
}

const (
	planChecked  = "checked"
	planApproved = "approved"
	planIntent   = "intent"
	planOutcome  = "outcome"
	// planRerun starts a new run of a plan whose last run failed: a shim
	// resubmits the same merge once its checks pass. Only the events after
	// the latest rerun are the run's.
	planRerun = "rerun"
	// The ends. done and failed are final; a plan stopped at needs_me or
	// expired continues with plan resume once the operator approves it.
	planDone    = "done"
	planFailed  = "failed"
	planNeedsMe = "needs_me"
	planExpired = "expired"
)

const (
	resultOK      = "ok"
	resultFailed  = "failed"
	resultUnknown = "unknown"
)

func plansDir() string             { return filepath.Join(stateDir(), "plans") }
func planDir(digest string) string { return filepath.Join(plansDir(), digest) }

// storePlan writes p under its digest. The file is immutable: the digest
// names its content, so one already there is left alone.
func storePlan(p Plan, digest string) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		sp, cerr := storeConvert[store.ExecutionPlan](p)
		if cerr != nil {
			return cerr
		}
		return rt.ops.SavePlan(context.Background(), digest, sp)
	}
	path := filepath.Join(planDir(digest), "plan.json")
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, append(b, '\n'))
}

// appendPlanEvent adds e to digest's event log and syncs it, so an approval
// that was reported survives a crash.
func appendPlanEvent(digest string, e planEvent) error {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return err
	} else if ok {
		se, cerr := storeConvert[store.PlanEvent](e)
		if cerr != nil {
			return cerr
		}
		return rt.ops.AppendPlanEvent(context.Background(), digest, se)
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(planDir(digest), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(planDir(digest), "events.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func readPlanEvents(digest string) ([]planEvent, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		list, lerr := rt.ops.ListPlanEvents(context.Background(), digest)
		if lerr != nil {
			return nil, lerr
		}
		if len(list) == 0 {
			return nil, nil
		}
		return storeConvert[[]planEvent](list)
	}
	b, err := os.ReadFile(filepath.Join(planDir(digest), "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []planEvent
	for _, line := range bytes.Split(b, []byte("\n")) {
		var e planEvent
		if json.Unmarshal(line, &e) == nil && e.Kind != "" {
			out = append(out, e)
		}
	}
	return out, nil
}

// loadPlan finds a stored plan by its digest or a unique prefix of 8 or more.
func listPlanDigests() ([]string, error) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, err
	} else if ok {
		return rt.ops.ListPlanDigests(context.Background())
	}
	entries, err := os.ReadDir(plansDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var digests []string
	for _, e := range entries {
		if e.IsDir() && len(e.Name()) >= 8 {
			digests = append(digests, e.Name())
		}
	}
	return digests, nil
}

func loadPlan(ref string) (Plan, string, error) {
	if len(ref) < 8 {
		return Plan{}, "", fmt.Errorf("%w: give at least 8 characters of the digest", errPlan)
	}
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return Plan{}, "", err
	} else if ok {
		digests, lerr := rt.ops.ListPlanDigests(context.Background())
		if lerr != nil {
			return Plan{}, "", lerr
		}
		var found []string
		for _, d := range digests {
			if strings.HasPrefix(d, ref) {
				found = append(found, d)
			}
		}
		switch len(found) {
		case 0:
			return Plan{}, "", fmt.Errorf("%w: no checked plan %s; run quartermaster plan check first", errPlan, ref)
		case 1:
		default:
			return Plan{}, "", fmt.Errorf("%w: %s names %d plans; give more of the digest", errPlan, ref, len(found))
		}
		sp, exists, gerr := rt.ops.GetPlan(context.Background(), found[0])
		if gerr != nil {
			return Plan{}, "", gerr
		}
		if !exists {
			return Plan{}, "", fmt.Errorf("%w: no checked plan %s; run quartermaster plan check first", errPlan, ref)
		}
		p, cerr := storeConvert[Plan](sp)
		if cerr != nil {
			return Plan{}, "", cerr
		}
		if d, err := p.digest(); err != nil || d != found[0] {
			return Plan{}, "", fmt.Errorf("%w: %s/plan.json doesn't hash to its name", errPlan, short(found[0]))
		}
		return p, found[0], nil
	}
	entries, err := os.ReadDir(plansDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Plan{}, "", err
	}
	var found []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), ref) {
			found = append(found, e.Name())
		}
	}
	switch len(found) {
	case 0:
		return Plan{}, "", fmt.Errorf("%w: no checked plan %s; run quartermaster plan check first", errPlan, ref)
	case 1:
	default:
		return Plan{}, "", fmt.Errorf("%w: %s names %d plans; give more of the digest", errPlan, ref, len(found))
	}
	b, err := os.ReadFile(filepath.Join(planDir(found[0]), "plan.json"))
	if err != nil {
		return Plan{}, "", err
	}
	var p Plan
	b, _ = compatjson.Normalize(b, &p)
	if err := json.Unmarshal(b, &p); err != nil {
		return Plan{}, "", err
	}
	// The directory name is only a claim; the content is the plan.
	if d, err := p.digest(); err != nil || d != found[0] {
		return Plan{}, "", fmt.Errorf("%w: %s/plan.json doesn't hash to its name", errPlan, short(found[0]))
	}
	return p, found[0], nil
}

// liveApproval is the live approval in events at now, if any: the latest one that
// hasn't expired.
func liveApproval(events []planEvent, now time.Time) (planEvent, bool) {
	for _, e := range slices.Backward(events) {
		if e.Kind == planApproved && now.Before(e.Expires) {
			return e, true
		}
	}
	return planEvent{}, false
}

const planUsage = "usage: quartermaster plan check <file|-> | approve <digest> --by <operator> [--for D] | status <digest> | run <file|-> | resume <digest>"

// planCmd is `quartermaster plan`. check stores a plan under its digest and
// approves it when every step is routine; a step that crosses a stop line
// exits nonzero, naming the digest the operator approves. approve is for
// the operator. status shows a plan and its approval.
func planCmd(cfg Config, show func(string) (Task, error), pos []string, by string, ttl time.Duration, stdin io.Reader, w io.Writer) error {
	if len(pos) != 2 {
		return errors.New(planUsage)
	}
	if ttl <= 0 {
		ttl = approvalTTL
	}
	now := time.Now()
	switch pos[0] {
	case "check":
		data, err := readPlanArg(pos[1], stdin)
		if err != nil {
			return err
		}
		p, err := parsePlan(data)
		if err != nil {
			return err
		}
		return checkPlanFor(cfg, show, p, now, w)
	case "approve":
		out, err := approvePlan(cfg, show, pos[1], by, ttl, "", now)
		if out != "" {
			fmt.Fprint(w, out)
		}
		return err
	case "run":
		data, err := readPlanArg(pos[1], stdin)
		if err != nil {
			return err
		}
		return planRun(data, w)
	case "resume":
		return planResume(pos[1], w)
	case "status":
		p, digest, err := loadPlan(pos[1])
		if err != nil {
			return err
		}
		events, err := readPlanEvents(digest)
		if err != nil {
			return err
		}
		b, err := show(p.Task)
		if err != nil {
			return err
		}
		fmt.Fprint(w, renderPlan(cfg, b, p, digest))
		fmt.Fprintln(w, planStateFor(cfg, events, digest, now))
		return nil
	}
	return errors.New(planUsage)
}

// approvePlan records the operator's approval of a checked execution plan under digest
// (or a unique prefix of 8+), appending the approved event and journaling the
// decision. via, when set (for example "tap (device iphone181)"), records the
// approval transport and device identity in both the event evidence and the
// journal.
func approvePlan(cfg Config, show func(string) (Task, error), ref, by string, ttl time.Duration, via string, now time.Time) (string, error) {
	if !cfg.isOperator(by) {
		op := cfg.operatorName()
		return "", fmt.Errorf("plan approve is for the operator (--by %s); a routine plan approves itself with plan check", op)
	}
	if ttl <= 0 {
		ttl = approvalTTL
	}
	p, digest, err := loadPlan(ref)
	if err != nil {
		return "", err
	}
	if p.Authority != nil && (p.Authority.ReceiptID != "" || p.Authority.TargetID != "" || p.Authority.ChildInstanceID != "") {
		return "", protocol.NewError(protocol.CodeNotAuthorized, map[string]any{
			"reason": "manual_digest_approve_forbidden_for_derived_plan",
		}, "Manual digest-only plan approve is forbidden for authoritative derived plan %s; obtain fresh bound ApplyWait receipt authority.", short(digest))
	}
	e := planEvent{At: now, Kind: planApproved, Class: -1, Level: -1, Pass: true, By: by, Expires: now.Add(ttl)}
	if via != "" {
		e.Evidence = "via " + via
	}
	if err := appendPlanEvent(digest, e); err != nil {
		return "", err
	}
	noteDecisionAnswered(decisionOutcome{Kind: decisionKindPlan, Task: p.Task, Subject: digest, Question: fmt.Sprintf("plan for %s (%d step(s))", p.Task, len(p.Steps)), Answer: "approved", By: by, Via: via})
	var sb strings.Builder
	fmt.Fprintf(&sb, "plan %s (%s) approved by %s", short(digest), p.Task, by)
	if via != "" {
		fmt.Fprintf(&sb, " via %s", via)
	}
	fmt.Fprintf(&sb, " until %s\n", e.Expires.Format("15:04"))
	if events, _ := readPlanEvents(digest); unfinished(events) || slices.ContainsFunc(events, func(e planEvent) bool { return e.Kind == planNeedsMe || e.Kind == planExpired }) {
		if s := planRunStateFor(cfg, events, digest); !strings.HasPrefix(s, "done") && !strings.HasPrefix(s, "failed") {
			fmt.Fprintf(&sb, "its run stopped; continue it: quartermaster plan resume %s\n", digest)
		}
	}
	text := "plan " + short(digest) + " approved by " + by
	if via != "" {
		text += " via " + via
	}
	if err := appendJournal(journalRecord{At: now, Kind: journalCheck, Task: p.Task, Class: -1, Action: "plan", Pass: true, Text: text}); err != nil {
		return sb.String(), err
	}
	return sb.String(), nil
}

func readPlanArg(arg string, stdin io.Reader) ([]byte, error) {
	if arg == "-" {
		return io.ReadAll(stdin)
	}
	return os.ReadFile(arg)
}

// checkPlanFor is plan check on a parsed plan.
func checkPlanFor(cfg Config, show func(string) (Task, error), p Plan, now time.Time, w io.Writer) error {
	digest, err := p.digest()
	if err != nil {
		return err
	}
	b, err := show(p.Task)
	if err != nil {
		return err
	}
	stop := cfg.planStop(p)
	var fail error
	switch {
	case b.Status == StatusClosed:
		fail = fmt.Errorf("%w: %s is closed", errPlanWaiting, b.ID)
	case stop != "":
		fail = fmt.Errorf("%w: plan %s crosses a stop line: %s", errPlanWaiting, short(digest), stop)
	default:
		if br, tripped := breakerFor(b.ID); tripped {
			fail = fmt.Errorf("%w: %w: automated steps on %s are paused (%s)", errPlanWaiting, errBreaker, b.ID, br.Reason)
		}
	}
	if err := storePlan(p, digest); err != nil {
		return err
	}
	e := planEvent{At: now, Kind: planChecked, Class: -1, Level: -1, Pass: fail == nil}
	if fail != nil {
		e.Why = fail.Error()
	}
	errs := []error{appendPlanEvent(digest, e)}
	if fail == nil {
		errs = append(errs, appendPlanEvent(digest, planEvent{At: now, Kind: planApproved, Class: -1, Level: -1, Pass: true, By: "quartermaster", Expires: now.Add(approvalTTL)}))
	}
	rec := journalRecord{At: now, Kind: journalCheck, Task: b.ID, Class: -1, Action: "plan", Pass: fail == nil, Text: "plan " + short(digest)}
	if fail != nil {
		rec.Text = fail.Error()
	}
	errs = append(errs, appendJournal(rec))
	if err := errors.Join(errs...); err != nil {
		return errors.Join(fail, err)
	}
	fmt.Fprint(w, renderPlan(cfg, b, p, digest))
	if fail != nil {
		if recs, rerr := readJournal(now.Add(-journalWindow)); rerr == nil && failedRun(recs, b.ID) {
			fail = errors.Join(fail, tripBreaker(b.ID, fmt.Sprintf("%d failed checks in a row", breakerRun), now))
		}
		op := cfg.operatorName()
		fmt.Fprintf(w, "waiting for %s: quartermaster plan approve %s --by %s\n", op, digest, op)
		return fail
	}
	fmt.Fprintf(w, "approved: every step is routine; the approval lasts until %s\n", now.Add(approvalTTL).Format("15:04"))
	return nil
}

// renderPlan is p, step by step, saying which steps stop and why.
func renderPlan(cfg Config, b Task, p Plan, digest string) string {
	var sb strings.Builder
	var lines []string
	routine := true
	for i, s := range p.Steps {
		stop, why := cfg.stepStop(s)
		what := s.Target
		if s.Op == opOpaque || s.Text != "" && what == "" {
			what = strconv.Quote(s.Text)
		}
		verdict := "routine"
		if stop != "" {
			routine = false
			verdict = "stops for " + cfg.operatorName() + ": " + stop
		}
		lines = append(lines, fmt.Sprintf("  %d. %s %s: %s (%s)", i+1, s.Op, what, verdict, why))
	}
	word := "routine"
	if !routine {
		word = "needs " + cfg.operatorName()
	}
	fmt.Fprintf(&sb, "plan %s for %s: %s, %d step(s)\n", short(digest), p.Task, word, len(p.Steps))
	for _, l := range lines {
		sb.WriteString(l + "\n")
	}
	fmt.Fprintf(&sb, "digest %s\n", digest)
	return sb.String()
}

// planState is where a plan stands at now: how its run ended or where it
// is, else where its approval stands.
func planState(events []planEvent, digest string, now time.Time) string {
	return planStateFor(Config{}, events, digest, now)
}

func planStateFor(cfg Config, events []planEvent, digest string, now time.Time) string {
	if s := planRunStateFor(cfg, events, digest); s != "" {
		return s
	}
	if a, ok := liveApproval(events, now); ok {
		return fmt.Sprintf("approved by %s until %s", a.By, a.Expires.Format("15:04"))
	}
	op := cfg.operatorName()
	for _, e := range slices.Backward(events) {
		switch e.Kind {
		case planApproved:
			return fmt.Sprintf("expired: approved by %s until %s; check it again, or quartermaster plan approve %s --by %s", e.By, e.Expires.Format("15:04"), digest, op)
		case planChecked:
			return fmt.Sprintf("waiting for %s (%s): quartermaster plan approve %s --by %s", op, e.Why, digest, op)
		}
	}
	return "not checked: quartermaster plan check <file>"
}

// `quartermaster plan`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "plan", documented: true, Run: func(env commandEnv, args []string) error {
		cfg := env.Cfg
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		return planCmd(cfg, Tasks{}.Show, pos, *g.by, *g.forFlag, os.Stdin, os.Stdout)
	}})
}
