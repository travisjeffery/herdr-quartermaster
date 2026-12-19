package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/protocol"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

func mergePlan(task string) string {
	return `{"bead": "` + task + `", "steps": [{"op": "github.pr.merge", "target": "github:acme/app#55", "pre": {"head_sha": "` + sha + `"}}]}`
}

func mustParse(t *testing.T, s string) Plan {
	t.Helper()
	p, err := parsePlan([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustDigest(t *testing.T, p Plan) string {
	t.Helper()
	d, err := p.digest()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// copyPreview puts a gate fixture where a step can name it.
func copyPreview(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, readPlan(t, name), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPlanDigestStable(t *testing.T) {
	a := mustParse(t, mergePlan("b-1"))
	// The same plan with its keys in another order and other spacing.
	b := mustParse(t, `{"steps":[{"pre":{"head_sha":"`+sha+`"},"target":"github:acme/app#55","op":"github.pr.merge"}],"bead":"b-1"}`)
	da, db := mustDigest(t, a), mustDigest(t, b)
	if da != db {
		t.Errorf("key order changed the digest: %s vs %s", da, db)
	}
	// Pinned, so a change to the canonical form is a deliberate one: it voids
	// every stored approval.
	canon, _ := a.canonical()
	if string(canon) != `{"bead":"b-1","steps":[{"op":"github.pr.merge","pre":{"head_sha":"`+sha+`"},"target":"github:acme/app#55"}]}` {
		t.Errorf("canonical form: %s", canon)
	}
	if want := "17d872b25513168a56d45a35880fef76798d198210ad63725ba7564157342291"; da != want {
		t.Errorf("digest %s, pinned %s", da, want)
	}
	// Empty maps and missing ones are the same plan.
	c := a
	c.Steps = []Step{a.Steps[0]}
	c.Steps[0].Args = map[string]string{}
	if mustDigest(t, c) != da {
		t.Error("an empty args map changed the digest")
	}
	// A new head is a new plan.
	d := mustParse(t, strings.Replace(mergePlan("b-1"), sha, strings.Repeat("f", 40), 1))
	if mustDigest(t, d) == da {
		t.Error("a new head_sha kept the digest")
	}
	// No HTML escaping: < in text hashes as itself.
	o := mustParse(t, `{"bead":"b-1","steps":[{"op":"opaque","text":"echo <x> && y"}]}`)
	if canon, _ := o.canonical(); !strings.Contains(string(canon), "<x> && y") {
		t.Errorf("escaped: %s", canon)
	}
}

func TestPlanDigestBindsPreview(t *testing.T) {
	path := copyPreview(t, "tofu-update.json")
	plan := `{"bead":"b-1","steps":[{"op":"iac.apply","target":"tofu:org/app/staging","args":{"preview":"` + path + `"}}]}`
	p := mustParse(t, plan)
	want := sha256Hex(readPlan(t, "tofu-update.json"))
	if got := p.Steps[0].Pre["plan_digest"]; got != want {
		t.Errorf("plan_digest %q, want the preview's %q", got, want)
	}
	before := mustDigest(t, p)
	// The same path with other content is another plan.
	if err := os.WriteFile(path, readPlan(t, "pulumi-update.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if mustDigest(t, mustParse(t, plan)) == before {
		t.Error("a changed preview kept the digest")
	}
	// A plan_digest that doesn't match its preview is refused.
	stale := strings.Replace(plan, `"args"`, `"pre":{"plan_digest":"`+want+`"},"args"`, 1)
	if _, err := parsePlan([]byte(stale)); err == nil || !strings.Contains(err.Error(), "doesn't match") {
		t.Errorf("stale plan_digest: %v", err)
	}
}

func TestParsePlanRefuses(t *testing.T) {
	for _, tc := range []struct{ name, plan, want string }{
		{"not json", `{`, "not a plan"},
		{"unknown field", `{"bead":"b-1","steps":[{"op":"opaque","text":"x"}],"class":1}`, "unknown field"},
		{"no task", `{"steps":[{"op":"opaque","text":"x"}]}`, "no task"},
		{"no steps", `{"bead":"b-1","steps":[]}`, "no steps"},
		{"no op", `{"bead":"b-1","steps":[{}]}`, "no op"},
		{"class 10", `{"bead":"b-1","steps":[{"op":"opaque","text":"x","class":10}]}`, "0-9"},
		{"no head", `{"bead":"b-1","steps":[{"op":"github.pr.merge","target":"github:a/b#1"}]}`, "pre.head_sha"},
		{"short head", `{"bead":"b-1","steps":[{"op":"github.pr.automerge","target":"github:a/b#1","pre":{"head_sha":"abc1234"}}]}`, "40-character"},
		{"bad pr target", `{"bead":"b-1","steps":[{"op":"github.pr.merge","target":"a/b#1","pre":{"head_sha":"` + sha + `"}}]}`, "github:owner/repo#N"},
		{"bad iac target", `{"bead":"b-1","steps":[{"op":"iac.apply","target":"helm:x"}]}`, "pulumi:<stack>"},
		{"missing preview", `{"bead":"b-1","steps":[{"op":"iac.apply","target":"tofu:x","args":{"preview":"/nonexistent/p.json"}}]}`, "preview"},
		{"opaque without text", `{"bead":"b-1","steps":[{"op":"opaque"}]}`, "needs text"},
	} {
		if _, err := parsePlan([]byte(tc.plan)); !errors.Is(err, errPlan) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	// An unknown op is not refused at parse: it stops for the operator.
	if _, err := parsePlan([]byte(`{"bead":"b-1","steps":[{"op":"helm.upgrade"}]}`)); err != nil {
		t.Errorf("unknown op: %v", err)
	}
}

func TestStepStop(t *testing.T) {
	cfg := defaultConfig()
	cfg.Targets.Prod = []string{"*prod*"}
	cfg.Targets.Dev = []string{"dev"}
	tofu, pulumi := copyPreview(t, "tofu-update.json"), copyPreview(t, "pulumi-update.json")
	replace := copyPreview(t, "pulumi-replace.json")
	apply := func(target, preview, expect string) Step {
		s := Step{Op: "iac.apply", Target: target, Args: map[string]string{"preview": preview}}
		if expect != "" {
			s.Args["expect"] = expect
		}
		return s
	}
	merge := func(op, repo string) Step {
		return Step{Op: op, Target: "github:acme/" + repo + "#5", Pre: map[string]string{"head_sha": sha}}
	}
	for _, tc := range []struct {
		name      string
		s         Step
		stop, why string
	}{
		{"merge", merge("github.pr.merge", "app"), "", "readiness read from GitHub"},
		{"automerge", merge("github.pr.automerge", "app"), "", "merge"},
		{"proposer marked it", Step{Op: "github.pr.merge", Target: "github:acme/app#5", Pre: map[string]string{"head_sha": sha}, Class: 8}, "proposer marked", "merge"},
		{"apply in dev", apply("tofu:org/app/dev", tofu, "create=1,update=1"), "", "dev, preview create 1, update 1, as expected"},
		{"apply in prod, clean", apply("tofu:org/app/prod", tofu, "create=1,update=1"), "", "production"},
		{"no expected counts", apply("tofu:org/app/dev", tofu, ""), "no expected counts", "nothing says this is the change"},
		{"apply not as expected", apply("pulumi:org/app/staging", pulumi, "create=2"), "doesn't hold up", "expected"},
		{"preview from the other tool", apply("pulumi:org/app/staging", tofu, ""), "doesn't hold up", "the preview is tofu output"},
		{"stateful replace", apply("pulumi:org/app/prod", replace, "create-replacement=1,delete=1,delete-replaced=1,replace=1,update=1"), "delete, replace or unknown", "production"},
		{"no preview", Step{Op: "iac.apply", Target: "tofu:org/app/staging"}, "no preview", "nothing to check"},
		{"opaque", Step{Op: "opaque", Text: "gh api -X DELETE repos/a/b"}, "opaque step", "opaque"},
		{"unknown op", Step{Op: "helm.upgrade", Target: "x"}, "unknown operation", "opaque"},
	} {
		stop, why := cfg.stepStop(tc.s)
		if (tc.stop == "") != (stop == "") || !strings.Contains(stop, tc.stop) || !strings.Contains(why, tc.why) {
			t.Errorf("%s: stop %q (%s), want %q (%s)", tc.name, stop, why, tc.stop, tc.why)
		}
	}
}

// planCLI runs plan subcommands against one task in a fresh state dir.
type planCLI struct {
	t    *testing.T
	cfg  Config
	task Task
}

func newPlanCLI(t *testing.T, labels ...string) *planCLI {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	return &planCLI{t: t, cfg: defaultConfig(), task: Task{ID: "b-1", Status: StatusInProgress, Labels: labels}}
}

func (c *planCLI) run(by string, ttl time.Duration, args ...string) (string, error) {
	var out strings.Builder
	show := func(id string) (Task, error) {
		if id != c.task.ID {
			return Task{}, errors.New("no task " + id)
		}
		return c.task, nil
	}
	err := planCmd(c.cfg, show, args, by, ttl, nil, &out)
	return out.String(), err
}

func (c *planCLI) file(plan string) string {
	path := filepath.Join(c.t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte(plan), 0o644); err != nil {
		c.t.Fatal(err)
	}
	return path
}

func TestPlanCheckRoutineAndStopLines(t *testing.T) {
	// A merge is routine whatever dial-era labels the task carries: the
	// executor reads readiness from GitHub itself before merging.
	c := newPlanCLI(t, "autonomy:0", "supervised")
	out, err := c.run("worker", 0, "check", c.file(mergePlan("b-1")))
	if err != nil {
		t.Fatalf("merge: %v\n%s", err, out)
	}
	if !strings.Contains(out, "routine") || !strings.Contains(out, "approved: every step is routine") {
		t.Errorf("output:\n%s", out)
	}
	// One stopping step stops the plan, and the check names the digest.
	two := `{"bead":"b-1","steps":[` + strings.TrimSuffix(strings.SplitN(mergePlan("b-1"), `"steps": [`, 2)[1], "]}") + `,{"op":"opaque","text":"kubectl delete ns x"}]}`
	out, err = c.run("worker", 0, "check", c.file(two))
	if !errors.Is(err, errPlanWaiting) || !strings.Contains(err.Error(), "crosses a stop line") {
		t.Errorf("merge + opaque: %v", err)
	}
	digest := mustDigest(t, mustParse(t, two))
	if !strings.Contains(out, "quartermaster plan approve "+digest+" --by human") {
		t.Errorf("a stopping check names the digest to approve:\n%s", out)
	}
	// A closed task approves nothing.
	c.task.Status = StatusClosed
	if _, err := c.run("worker", 0, "check", c.file(mergePlan("b-1"))); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("closed: %v", err)
	}
}

func TestPlanCheckJournalsAndStores(t *testing.T) {
	c := newPlanCLI(t)
	if _, err := c.run("worker", 0, "check", c.file(mergePlan("b-1"))); err != nil {
		t.Fatal(err)
	}
	digest := mustDigest(t, mustParse(t, mergePlan("b-1")))
	recs, err := readJournal(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].Kind != journalCheck || recs[0].Action != "plan" || !recs[0].Pass || recs[0].Class != -1 || !strings.Contains(recs[0].Text, short(digest)) {
		t.Errorf("journal %+v", recs)
	}
	events, err := readPlanEvents(digest)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Kind != planChecked || events[1].Kind != planApproved || events[1].By != "quartermaster" {
		t.Fatalf("events %+v", events)
	}
	if ttl := events[1].Expires.Sub(events[1].At); ttl != approvalTTL {
		t.Errorf("routine approval lasts %v, want %v", ttl, approvalTTL)
	}
	// Stored under its digest, and found again by a prefix.
	p, d, err := loadPlan(digest[:10])
	if err != nil || d != digest || p.Task != "b-1" {
		t.Errorf("loadPlan: %v %s %+v", err, d, p)
	}
	// A plan file edited after it was stored no longer loads.
	path := filepath.Join(planDir(digest), "plan.json")
	b, _ := os.ReadFile(path)
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), "#55", "#56", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadPlan(digest); err == nil || !strings.Contains(err.Error(), "doesn't hash") {
		t.Errorf("tampered plan: %v", err)
	}
}

func TestPlanApproveAndStatus(t *testing.T) {
	answers := captureDecisionAnswers(t)
	c := newPlanCLI(t)
	plan := `{"bead":"b-1","steps":[{"op":"opaque","text":"kubectl delete ns x"}]}`
	digest := mustDigest(t, mustParse(t, plan))
	// Approving needs a checked plan.
	if _, err := c.run("TJ", 0, "approve", digest); err == nil || !strings.Contains(err.Error(), "plan check first") {
		t.Errorf("unchecked: %v", err)
	}
	if _, err := c.run("worker", 0, "check", c.file(plan)); err == nil {
		t.Fatal("opaque plan passed")
	}
	out, err := c.run("worker", 0, "status", digest[:12])
	if err != nil || !strings.Contains(out, "waiting for human") || !strings.Contains(out, "1. opaque") {
		t.Errorf("status before approval: %v\n%s", err, out)
	}
	// Only TJ approves.
	for _, by := range []string{"coordinator", "worker"} {
		if _, err := c.run(by, 0, "approve", digest); err == nil {
			t.Errorf("approve by %s: %v", by, err)
		}
	}
	if _, err := c.run("TJ", 0, "approve", "abc"); err == nil || !strings.Contains(err.Error(), "8 characters") {
		t.Errorf("short ref: %v", err)
	}
	out, err = c.run("TJ", 30*time.Minute, "approve", digest[:8])
	if err != nil || !strings.Contains(out, "approved by TJ") {
		t.Fatalf("approve: %v %s", err, out)
	}
	wantDecisionAnswer(t, *answers, decisionOutcome{Kind: decisionKindPlan, Task: "b-1", Subject: digest, Answer: "approved", By: "TJ"})
	if len(*answers) != 1 {
		t.Fatalf("refused approvals recorded answers: %+v", *answers)
	}
	out, err = c.run("worker", 0, "status", digest)
	if err != nil || !strings.Contains(out, "approved by TJ until") {
		t.Errorf("status after approval: %v\n%s", err, out)
	}
	// The approval expires.
	events, _ := readPlanEvents(digest)
	a, ok := liveApproval(events, time.Now())
	if !ok || a.Expires.Sub(a.At) != 30*time.Minute {
		t.Fatalf("live approval %+v %v", a, ok)
	}
	if _, ok := liveApproval(events, time.Now().Add(31*time.Minute)); ok {
		t.Error("an approval outlived --for")
	}
	if s := planState(events, digest, time.Now().Add(2*time.Hour)); !strings.HasPrefix(s, "expired") {
		t.Errorf("state after expiry: %s", s)
	}
	if s := planState(nil, digest, time.Now()); !strings.HasPrefix(s, "not checked") {
		t.Errorf("no events: %s", s)
	}
}

func TestV2AuthC_PlanMaterializationAndManualDigestApproveRefused(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	useUntil := base.Add(time.Hour) // 11:00Z

	// 1. parsePlan unconditionally refuses bead.close op with 503 unsupported_authority.
	_, err := parsePlan([]byte(`{"bead":"work-0142","steps":[{"op":"bead.close","target":"work-0142"}]}`))
	var perr *protocol.ProtocolError
	if !errors.As(err, &perr) || perr.Code != protocol.CodeUnsupportedAuthority {
		t.Fatalf("parsePlan(bead.close) expected 503 unsupported_authority, got %v", err)
	}

	// 2. A plan carrying an authoritative parent binding is still never
	// approved by digest alone.
	step := Step{Op: "github.pr.merge", Target: "github:example/service-api#88", Pre: map[string]string{"head_sha": sha}}
	good := Plan{
		Task: "work-0142",
		Authority: &PlanAuthorityBinding{
			TaskIncarnation: 1,
			ChildInstanceID: "child-plan-1",
			DecisionID:      "dec-3e4f5a6b7c8d",
			DecisionRev:     1,
			ReceiptID:       "rcpt-88aa77bb66cc",
			TargetID:        "run-a-db0bcc462b37a6a927fb128447c5c8c2",
			Attempt:         1,
			SlotID:          "slot-1",
			UseUntil:        useUntil,
		},
		Steps: []Step{step},
	}

	// 3. Manual digest-only `plan approve` on an authoritative derived plan MUST refuse!
	dig, err := good.digest()
	if err != nil {
		t.Fatal(err)
	}
	if err := storePlan(good, dig); err != nil {
		t.Fatal(err)
	}
	_, err = approvePlan(defaultConfig(), func(string) (Task, error) {
		return Task{ID: "work-0142", Status: StatusInProgress}, nil
	}, dig, "TJ", time.Hour, "", base)
	if !errors.As(err, &perr) || perr.Code != protocol.CodeNotAuthorized {
		t.Fatalf("manual digest approve on derived plan expected 403 not_authorized, got %v", err)
	}
}
